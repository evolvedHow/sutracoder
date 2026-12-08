// Package tui implements Sutracoder's Bubble Tea interface in the style of
// opencode / Claude Code: a scrolling transcript (markdown-lite answers,
// collapsible thinking and tool output, colored diffs), a multi-line input
// with history and slash-command / @file completion, an inline approval
// prompt, an optional plan sidebar, and a live status bar with context fill
// and cost. It holds no agent state: everything dynamic comes from the
// Controller and the event bus.
package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"

	"sutracoder/internal/agent"
	"sutracoder/internal/app"
	"sutracoder/internal/branding"
	"sutracoder/internal/tools"
)

// Controller is the surface the TUI calls. app.App implements it; the
// interface keeps the view testable with a stub.
type Controller interface {
	// HandleCommand runs one slash command, returning synchronous feedback
	// and a quit flag.
	HandleCommand(line string) (string, bool)
	// Submit interprets typed input: !shell, interject, continue, or start.
	Submit(text string)
	// Stop cancels the current run (reports whether one was running).
	Stop() bool
	// Shutdown tears the controller down on exit.
	Shutdown()
	// Status returns a snapshot for the status bar.
	Status() app.Status
	// Commands lists slash commands for completion.
	Commands() []app.CommandInfo
	// CompleteMention lists workspace paths for @ completion.
	CompleteMention(prefix string) []string
	// ShowThinking reports whether reasoning is displayed.
	ShowThinking() bool
	// HistoryPath is where prompt history persists ("" = memory only).
	HistoryPath() string
}

// Options configures the TUI.
type Options struct {
	Controller Controller
	Events     <-chan agent.Event
	// Version is stamped onto the startup splash (brand splash.show_version).
	Version string
}

// approvalPrompt is an open confirmation request.
type approvalPrompt struct {
	reply     chan agent.Decision
	summary   string
	dangerous bool
}

// model is the root Bubble Tea model.
type model struct {
	ctrl   Controller
	events <-chan agent.Event

	log     viewport.Model
	input   textarea.Model
	spin    spinner.Model
	history *history
	comp    completion

	width, height int
	ready         bool
	quitting      bool

	version string

	state     agent.State
	running   bool
	runStart  time.Time
	blocks    []*block
	planItems []tools.PlanItem
	// streamOpen marks that the trailing assistant block is receiving deltas.
	streamOpen bool
	// follow pins the transcript to the bottom as new content arrives.
	follow bool
	// approval is the open confirmation prompt, if any.
	approval *approvalPrompt
	// lastCtrlC supports "press ctrl+c again to quit".
	lastCtrlC time.Time
	// dirty marks that the transcript needs re-rendering.
	dirty bool
}

// New builds the initial model with the startup splash seeded.
func New(opts Options) model {
	ta := textarea.New()
	b := branding.Current()
	applyTheme(b.Theme)
	ta.Placeholder = b.Splash.Placeholder
	ta.ShowLineNumbers = false
	ta.Prompt = b.Splash.Prompt
	ta.CharLimit = 0
	ta.MaxHeight = 10
	ta.SetHeight(1)
	ta.FocusedStyle.CursorLine = ta.FocusedStyle.CursorLine.UnsetBackground()
	ta.FocusedStyle.Prompt = promptStyle
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	sp.Style = spinnerStyle

	histPath := ""
	if opts.Controller != nil {
		histPath = opts.Controller.HistoryPath()
	}
	m := model{
		ctrl:    opts.Controller,
		events:  opts.Events,
		state:   agent.StateIdle,
		input:   ta,
		spin:    sp,
		history: loadHistory(histPath),
		version: opts.Version,
		follow:  true,
	}
	m.seedSplash()
	return m
}

// seedSplash adds the brand's logo, version, credit and extra lines.
func (m *model) seedSplash() {
	s := branding.Current().Splash
	lines := strings.Split(branding.Current().Logo, "\n")
	if s.ShowVersion && m.version != "" {
		lines = append(lines, "v"+strings.TrimPrefix(m.version, "v"))
	}
	if s.Credit != "" {
		lines = append(lines, s.Credit)
	}
	lines = append(lines, s.Lines...)
	m.blocks = append(m.blocks, &block{kind: kindSplash, text: strings.Join(lines, "\n")})
}

// Init starts the event listener and the cursor blink.
func (m model) Init() tea.Cmd {
	return tea.Batch(m.waitEvent(), textarea.Blink)
}

// eventsMsg delivers one or more bus events (drained in a batch so a fast
// token stream costs one render per frame, not one per token).
type eventsMsg []agent.Event

type channelClosedMsg struct{}

// waitEvent blocks for the next event, then drains whatever else is queued.
func (m model) waitEvent() tea.Cmd {
	ch := m.events
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return channelClosedMsg{}
		}
		batch := eventsMsg{ev}
		for len(batch) < 512 {
			select {
			case ev, ok := <-ch:
				if !ok {
					return batch
				}
				batch = append(batch, ev)
			default:
				return batch
			}
		}
		return batch
	}
}

// Update is the Bubble Tea update function.
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.ready = true
		m.invalidateAll()
		m.layout()
		return m, nil

	case channelClosedMsg:
		m.addSystem("[event stream ended]")
		m.refresh()
		return m, nil

	case eventsMsg:
		for _, ev := range msg {
			m.applyEvent(ev)
		}
		m.refresh()
		cmds = append(cmds, m.waitEvent())
		if m.running {
			cmds = append(cmds, m.spin.Tick)
		}
		return m, tea.Batch(cmds...)

	case spinner.TickMsg:
		if !m.running {
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case tea.MouseMsg:
		return m, nil

	case tea.KeyMsg:
		if m.approval != nil {
			return m.handleApprovalKey(msg)
		}
		return m.handleKey(msg)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// applyEvent folds one bus event into the transcript state.
func (m *model) applyEvent(ev agent.Event) {
	switch ev.Kind {
	case agent.EventState:
		m.state = ev.State
		switch ev.State {
		case agent.StateThinking, agent.StateStreaming, agent.StateExecuting, agent.StateConnecting, agent.StateCompacting:
			if !m.running {
				m.running = true
				m.runStart = time.Now()
			}
		}
	case agent.EventReasoningDelta:
		if m.ctrl == nil || m.ctrl.ShowThinking() {
			m.reasoningDelta(ev.Text)
		}
	case agent.EventStreamDelta:
		m.closeReasoning()
		m.streamDelta(ev.Text)
	case agent.EventStreamReset:
		m.resetStream()
	case agent.EventAssistantText:
		m.closeReasoning()
		if !m.streamOpen && strings.TrimSpace(ev.Text) != "" {
			m.push(&block{kind: kindAssistant, text: ev.Text})
		}
		m.streamOpen = false
	case agent.EventUserMessage:
		m.push(&block{kind: kindUser, text: ev.Text})
	case agent.EventToolStart:
		m.closeReasoning()
		m.streamOpen = false
		m.push(&block{kind: kindTool, toolID: ev.ToolID, toolName: ev.ToolName, text: toolSummary(ev.ToolName, ev.ToolArgs), pending: true})
	case agent.EventToolEnd:
		m.finishTool(ev)
	case agent.EventPlanUpdated:
		m.planItems = ev.Plan
		m.layout()
	case agent.EventApproval:
		m.approval = &approvalPrompt{reply: ev.Approval.Reply, summary: ev.Approval.Call.Summary, dangerous: ev.Approval.Call.Dangerous}
		m.layout()
	case agent.EventError:
		if ev.Err != nil {
			label := "warning"
			if ev.Fatal {
				label = "error"
			}
			m.push(&block{kind: kindError, text: label + ": " + ev.Err.Error()})
		}
	case agent.EventCompacted:
		m.push(&block{kind: kindNote, text: "⟲ " + ev.Text})
	case agent.EventDone:
		m.closeReasoning()
		m.streamOpen = false
		if ev.Completed {
			m.push(&block{kind: kindNote, text: "✓ goal complete — " + ev.Text})
		}
	case agent.EventRunEnd:
		m.closeReasoning()
		m.streamOpen = false
		if m.running {
			m.push(&block{kind: kindNote, text: fmt.Sprintf("─ %s", time.Since(m.runStart).Round(100*time.Millisecond))})
		}
		m.running = false
		m.state = agent.StateIdle
		if m.approval != nil {
			// The run ended while asking (stopped): the question is moot.
			m.approval = nil
			m.layout()
		}
	case agent.EventSystem:
		m.addSystem(ev.Text)
	case agent.EventClear:
		m.blocks = nil
		m.planItems = nil
		m.streamOpen = false
		m.layout()
	}
}

// handleKey processes keys in normal mode.
func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		if m.running && m.ctrl != nil {
			m.ctrl.Stop()
			m.addSystem("interrupted")
			m.refresh()
			return m, nil
		}
		if m.input.Value() != "" {
			m.input.Reset()
			m.comp.close()
			m.fitInput()
			return m, nil
		}
		if time.Since(m.lastCtrlC) < 2*time.Second {
			return m.quit()
		}
		m.lastCtrlC = time.Now()
		m.addSystem("press ctrl+c again to quit")
		m.refresh()
		return m, nil
	case "ctrl+d":
		if m.input.Value() == "" {
			return m.quit()
		}
	case "esc", "ctrl+s":
		if m.comp.active() {
			m.comp.close()
			m.layout()
			return m, nil
		}
		if m.running && m.ctrl != nil {
			m.ctrl.Stop()
			m.addSystem("interrupted")
			m.refresh()
		}
		return m, nil
	case "ctrl+t":
		m.toggleLatest(kindReasoning)
		m.refresh()
		return m, nil
	case "ctrl+o":
		m.toggleLatest(kindTool)
		m.refresh()
		return m, nil
	case "ctrl+l":
		m.blocks = nil
		m.dirty = true
		m.refresh()
		return m, nil
	case "pgup":
		return m.scroll(func(v *viewport.Model) { v.HalfPageUp() })
	case "pgdown":
		return m.scroll(func(v *viewport.Model) { v.HalfPageDown() })
	case "shift+up":
		return m.scroll(func(v *viewport.Model) { v.ScrollUp(1) })
	case "shift+down":
		return m.scroll(func(v *viewport.Model) { v.ScrollDown(1) })
	case "ctrl+home":
		return m.scroll(func(v *viewport.Model) { v.GotoTop() })
	case "ctrl+end":
		return m.scroll(func(v *viewport.Model) { v.GotoBottom() })
	case "tab":
		if m.comp.active() {
			m.acceptCompletion()
			return m, nil
		}
		return m, nil
	case "up":
		if m.comp.active() {
			m.comp.move(-1)
			return m, nil
		}
		if m.input.Line() == 0 {
			if v, ok := m.history.prev(m.input.Value()); ok {
				m.input.SetValue(v)
				m.fitInput()
			}
			return m, nil
		}
	case "down":
		if m.comp.active() {
			m.comp.move(1)
			return m, nil
		}
		if m.input.Line() == m.input.LineCount()-1 {
			if v, ok := m.history.next(); ok {
				m.input.SetValue(v)
				m.fitInput()
			}
			return m, nil
		}
	case "enter":
		if msg.Paste {
			break
		}
		if m.comp.active() && m.comp.wantsEnter(m.input.Value()) {
			m.acceptCompletion()
			if !strings.HasPrefix(m.input.Value(), "/") || strings.HasSuffix(m.input.Value(), " ") {
				return m, nil
			}
		}
		return m.submitLine()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.fitInput()
	m.updateCompletion()
	return m, cmd
}

// quit shuts the controller down and exits.
func (m model) quit() (tea.Model, tea.Cmd) {
	if m.ctrl != nil {
		m.ctrl.Shutdown()
	}
	m.history.save()
	m.quitting = true
	return m, tea.Quit
}

// scroll applies a viewport movement and reconciles follow mode: scrolling
// up suspends auto-follow; returning to the bottom resumes it.
func (m model) scroll(do func(*viewport.Model)) (tea.Model, tea.Cmd) {
	do(&m.log)
	m.follow = m.log.AtBottom()
	return m, nil
}

// submitLine dispatches the typed line.
func (m model) submitLine() (tea.Model, tea.Cmd) {
	raw := m.input.Value()
	text := strings.TrimSpace(raw)
	if text == "" {
		return m, nil
	}
	m.input.Reset()
	m.comp.close()
	m.fitInput()
	m.history.add(raw)
	m.follow = true

	if strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "//") {
		m.push(&block{kind: kindCommand, text: text})
		if m.ctrl == nil {
			m.refresh()
			return m, nil
		}
		feedback, quit := m.ctrl.HandleCommand(text)
		if quit {
			return m.quit()
		}
		if feedback != "" {
			m.addSystem(feedback)
		}
		m.refresh()
		return m, nil
	}
	if strings.HasPrefix(text, "//") {
		text = text[1:] // escape a literal leading slash
	}
	if strings.HasPrefix(text, "!") {
		m.push(&block{kind: kindCommand, text: text})
	} else {
		m.push(&block{kind: kindUser, text: text})
		if !m.running {
			m.running = true
			m.runStart = time.Now()
			m.state = agent.StateThinking
		}
	}
	if m.ctrl != nil {
		m.ctrl.Submit(text)
	}
	m.refresh()
	return m, m.spin.Tick
}

// handleApprovalKey answers the inline confirmation prompt.
func (m model) handleApprovalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	decide := func(d agent.Decision, label string) (tea.Model, tea.Cmd) {
		m.approval.reply <- d
		m.push(&block{kind: kindNote, text: label + ": " + m.approval.summary})
		m.approval = nil
		m.layout()
		m.refresh()
		return m, nil
	}
	switch msg.String() {
	case "y", "Y", "enter":
		return decide(agent.Allow, "allowed")
	case "a", "A":
		if m.approval.dangerous {
			return decide(agent.Allow, "allowed once (dangerous commands always ask)")
		}
		return decide(agent.AllowSession, "allowed for this session")
	case "n", "N", "esc":
		return decide(agent.Deny, "denied")
	case "ctrl+c":
		m.approval.reply <- agent.Deny
		m.approval = nil
		if m.ctrl != nil {
			m.ctrl.Stop()
		}
		m.layout()
		return m, nil
	}
	return m, nil
}

// ---- input helpers ----

// fitInput grows the textarea with its content (1…8 rows).
func (m *model) fitInput() {
	rows := strings.Count(m.input.Value(), "\n") + 1
	w := max(m.input.Width(), 1)
	for _, line := range strings.Split(m.input.Value(), "\n") {
		rows += len([]rune(line)) / w
	}
	rows = min(max(rows, 1), 8)
	if rows != m.input.Height() {
		m.input.SetHeight(rows)
		m.layout()
	}
}

// updateCompletion recomputes the popup for the current input.
func (m *model) updateCompletion() {
	before := m.comp.active()
	m.comp.update(m.input.Value(), m.ctrl)
	if before != m.comp.active() || m.comp.active() {
		m.layout()
	}
}

// acceptCompletion inserts the selected completion.
func (m *model) acceptCompletion() {
	if v, ok := m.comp.apply(m.input.Value()); ok {
		m.input.SetValue(v)
		m.input.CursorEnd()
		m.fitInput()
	}
	m.comp.close()
	m.updateCompletion()
	m.layout()
}

// toggleLatest flips the expansion of the newest collapsible block of kind.
func (m *model) toggleLatest(k blockKind) {
	for i := len(m.blocks) - 1; i >= 0; i-- {
		b := m.blocks[i]
		if b.kind == k && !b.streaming && b.collapsible() {
			b.open = !b.open
			b.invalidate()
			m.dirty = true
			return
		}
	}
}
