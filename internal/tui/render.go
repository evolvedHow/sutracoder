package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"sutracoder/internal/agent"
	"sutracoder/internal/branding"
	"sutracoder/internal/tools"
)

// blockKind discriminates transcript blocks.
type blockKind int

const (
	kindSplash blockKind = iota
	kindUser
	kindCommand
	kindAssistant
	kindReasoning
	kindTool
	kindSystem
	kindNote
	kindError
)

// block is one transcript unit. Rendered lines are cached per width, so a
// streaming token only re-renders the block it lands in.
type block struct {
	kind blockKind
	text string
	// open expands a collapsible block (reasoning, long tool output).
	open bool
	// streaming marks a reasoning block still receiving deltas.
	streaming bool

	// tool fields
	toolID   string
	toolName string
	pending  bool
	status   string
	duration int64
	detail   string // first error line or output preview
	diff     string

	cache  []string
	cacheW int
}

func (b *block) invalidate() { b.cache = nil }

// collapsible reports whether ctrl+t / ctrl+o can toggle the block.
func (b *block) collapsible() bool {
	switch b.kind {
	case kindReasoning:
		return true
	case kindTool:
		return b.diff != "" || b.detail != ""
	}
	return false
}

// ---- transcript mutation ----

func (m *model) push(b *block) {
	m.blocks = append(m.blocks, b)
	m.dirty = true
}

func (m *model) addSystem(text string) {
	m.push(&block{kind: kindSystem, text: text})
}

func (m *model) last() *block {
	if n := len(m.blocks); n > 0 {
		return m.blocks[n-1]
	}
	return nil
}

func (m *model) reasoningDelta(delta string) {
	if b := m.last(); b != nil && b.kind == kindReasoning && b.streaming {
		b.text += delta
		b.invalidate()
	} else {
		m.push(&block{kind: kindReasoning, text: strings.TrimLeft(delta, "\n"), streaming: true})
	}
	m.dirty = true
}

// closeReasoning folds the live reasoning block once the answer begins.
func (m *model) closeReasoning() {
	if b := m.last(); b != nil && b.kind == kindReasoning && b.streaming {
		b.streaming = false
		b.open = false
		b.invalidate()
		m.dirty = true
	}
}

func (m *model) streamDelta(delta string) {
	if b := m.last(); m.streamOpen && b != nil && b.kind == kindAssistant {
		b.text += delta
		b.invalidate()
	} else {
		m.push(&block{kind: kindAssistant, text: strings.TrimLeft(delta, "\n")})
		m.streamOpen = true
	}
	m.dirty = true
}

// resetStream drops partially streamed text before a provider retry.
func (m *model) resetStream() {
	if b := m.last(); m.streamOpen && b != nil && b.kind == kindAssistant {
		m.blocks = m.blocks[:len(m.blocks)-1]
	}
	m.streamOpen = false
	m.dirty = true
}

// finishTool completes the matching pending tool block (by id, else the
// newest pending one with that name).
func (m *model) finishTool(ev agent.Event) {
	var target *block
	for i := len(m.blocks) - 1; i >= 0; i-- {
		b := m.blocks[i]
		if b.kind != kindTool || !b.pending {
			continue
		}
		if (ev.ToolID != "" && b.toolID == ev.ToolID) || (ev.ToolID == "" && b.toolName == ev.ToolName) {
			target = b
			break
		}
	}
	if target == nil {
		target = &block{kind: kindTool, toolName: ev.ToolName, text: toolSummary(ev.ToolName, ev.ToolArgs)}
		m.push(target)
	}
	r := ev.Result
	target.pending = false
	target.status = r.Status
	target.duration = r.DurationMS
	target.diff = r.Diff
	switch {
	case r.Status != tools.StatusSuccess:
		target.detail = strings.TrimSpace(firstNonEmpty(r.Stderr, r.ToolError, r.Stdout))
		if r.Stdout != "" && r.Status == tools.StatusFailure && ev.ToolName == "execute_shell" {
			target.detail = strings.TrimSpace(r.Stdout + "\n" + r.Stderr)
		}
	case ev.ToolName == "execute_shell":
		target.detail = strings.TrimSpace(r.Stdout)
	case ev.ToolName == "complete_goal" || ev.ToolName == "update_plan":
	default:
		target.detail = ""
		target.text += "  " + resultHint(ev.ToolName, r)
	}
	// Failures and diffs are shown expanded by default.
	target.open = r.Status != tools.StatusSuccess || (target.diff != "" && strings.Count(target.diff, "\n") < 12)
	target.invalidate()
	m.dirty = true
}

// resultHint summarizes a successful read-only result in a few words.
func resultHint(name string, r tools.Result) string {
	out := strings.TrimSpace(r.Stdout)
	switch name {
	case "read_file":
		return dimStyle.Render(fmt.Sprintf("(%d lines)", strings.Count(out, "\n")+1))
	case "grep_search", "glob":
		if out == "no matches" || strings.HasPrefix(out, "no files") {
			return dimStyle.Render("(no matches)")
		}
		return dimStyle.Render(fmt.Sprintf("(%d results)", strings.Count(out, "\n")+1))
	case "write_file", "edit_file":
		return dimStyle.Render(out)
	}
	return ""
}

// ---- layout & rendering ----

// sidebarWidth returns the plan sidebar width (0 when hidden).
func (m *model) sidebarWidth() int {
	if len(m.planItems) == 0 || m.width < 100 {
		return 0
	}
	return min(40, m.width/4)
}

// layout sizes the transcript, input, and sidebar for the window.
func (m *model) layout() {
	if !m.ready {
		return
	}
	side := m.sidebarWidth()
	logW := m.width - side
	if side > 0 {
		logW--
	}
	m.input.SetWidth(max(m.width-2, 10))
	reserved := m.input.Height() + 2 // input + status bar + rule
	if m.approval != nil {
		reserved += 5
	}
	if m.comp.active() {
		reserved += m.comp.height()
	}
	h := max(m.height-reserved, 3)
	switch {
	case m.log.Width == 0 && m.log.Height == 0:
		m.log = viewport.New(logW, h)
	case m.log.Width != logW:
		m.invalidateAll()
		fallthrough
	default:
		m.log.Width, m.log.Height = logW, h
	}
	m.dirty = true
	m.refresh()
}

func (m *model) invalidateAll() {
	for _, b := range m.blocks {
		b.invalidate()
	}
	m.dirty = true
}

// refresh re-renders the transcript into the viewport when anything changed.
func (m *model) refresh() {
	if !m.ready || !m.dirty {
		return
	}
	m.dirty = false
	w := max(m.log.Width-1, 10)
	var lines []string
	for i, b := range m.blocks {
		if b.cache == nil || b.cacheW != w {
			b.cache = renderBlock(b, w)
			b.cacheW = w
		}
		if i > 0 && needsGap(m.blocks[i-1], b) {
			lines = append(lines, "")
		}
		lines = append(lines, b.cache...)
	}
	m.log.SetContent(strings.Join(lines, "\n"))
	if m.follow {
		m.log.GotoBottom()
	}
}

// needsGap inserts a blank line between conversational turns.
func needsGap(prev, cur *block) bool {
	switch cur.kind {
	case kindUser, kindCommand:
		return true
	case kindAssistant:
		return prev.kind != kindAssistant
	case kindTool:
		return prev.kind != kindTool
	case kindSystem, kindError:
		return prev.kind == kindAssistant || prev.kind == kindUser
	}
	return false
}

// renderBlock renders one block to display lines at width w.
func renderBlock(b *block, w int) []string {
	switch b.kind {
	case kindSplash:
		return styleLines(strings.Split(b.text, "\n"), splashStyle)
	case kindUser:
		return prefixLines(wrap(b.text, w-2), userBarStyle.Render("▌")+" ", userBarStyle.Render("▌")+" ", userTextStyle)
	case kindCommand:
		return styleLines(wrap(b.text, w), commandStyle)
	case kindAssistant:
		return renderMarkdown(b.text, w)
	case kindReasoning:
		text := strings.TrimSpace(b.text)
		if b.streaming || b.open {
			out := []string{reasoningHeaderStyle.Render("✦ thinking")}
			return append(out, prefixLines(wrap(text, w-2), "  ", "  ", reasoningTextStyle)...)
		}
		n := len(wrap(text, w-2))
		if text == "" {
			n = 0
		}
		return []string{reasoningCollapsedStyle.Render(fmt.Sprintf("▸ thought for %d line%s · ctrl+t", n, plural(n)))}
	case kindTool:
		return renderTool(b, w)
	case kindError:
		return styleLines(wrap(b.text, w), errorStyle)
	case kindNote:
		return styleLines(wrap(b.text, w), dimStyle)
	default:
		return styleLines(wrap(b.text, w), systemStyle)
	}
}

// renderTool renders a tool call line plus optional detail/diff.
func renderTool(b *block, w int) []string {
	icon := toolPendingStyle.Render("◌")
	switch b.status {
	case tools.StatusSuccess:
		icon = toolOKStyle.Render("●")
	case tools.StatusFailure:
		icon = errorStyle.Render("●")
	case tools.StatusInterrupted:
		icon = warnStyle.Render("●")
	}
	head := fmt.Sprintf("%s %s %s", icon, toolNameStyle.Render(b.toolName), b.text)
	if b.duration > 1500 {
		head += dimStyle.Render(fmt.Sprintf(" %.1fs", float64(b.duration)/1000))
	}
	out := []string{ansi.Truncate(head, w, "…")}
	if b.diff == "" && b.detail == "" {
		return out
	}
	body := b.detail
	if b.diff != "" {
		body = b.diff
	}
	lines := strings.Split(body, "\n")
	limit := len(lines)
	if !b.open {
		limit = min(limit, 3)
	}
	if b.open && limit > 60 {
		limit = 60
	}
	for _, l := range lines[:limit] {
		for _, wl := range wrap(l, w-4) {
			out = append(out, "  "+dimStyle.Render("│ ")+diffLineStyle(l).Render(wl))
		}
	}
	if hidden := len(lines) - limit; hidden > 0 {
		out = append(out, "  "+dimStyle.Render(fmt.Sprintf("│ … %d more line%s · ctrl+o", hidden, plural(hidden))))
	}
	return out
}

// diffLineStyle colors +/- preview lines.
func diffLineStyle(l string) lipgloss.Style {
	switch {
	case strings.HasPrefix(l, "+ "):
		return diffAddStyle
	case strings.HasPrefix(l, "- "):
		return diffDelStyle
	}
	return toolOutStyle
}

// renderMarkdown is a deliberately small markdown renderer: fenced code
// blocks, headings, bullets, quotes, and inline `code`. Enough to make
// answers scannable without a heavyweight dependency.
func renderMarkdown(text string, w int) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			lang := strings.TrimPrefix(trimmed, "```")
			if inFence {
				out = append(out, codeFenceStyle.Render("┌─ "+lang))
			} else {
				out = append(out, codeFenceStyle.Render("└─"))
			}
			continue
		}
		if inFence {
			for _, wl := range hardwrap(line, w-2) {
				out = append(out, codeFenceStyle.Render("│ ")+codeStyle.Render(wl))
			}
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "#"):
			h := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			out = append(out, styleLines(wrap(h, w), headingStyle)...)
		case strings.HasPrefix(trimmed, "> "):
			out = append(out, prefixLines(wrap(trimmed[2:], w-2), "┃ ", "┃ ", quoteStyle)...)
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* "):
			indent := strings.Repeat(" ", len(line)-len(strings.TrimLeft(line, " ")))
			first := indent + "• "
			rest := indent + "  "
			out = append(out, prefixLines(wrap(inlineCode(trimmed[2:]), w-len(first)), first, rest, plainStyle)...)
		default:
			out = append(out, wrap(inlineCode(line), w)...)
		}
	}
	return out
}

// inlineCode colors `spans`.
func inlineCode(s string) string {
	if strings.Count(s, "`") < 2 {
		return s
	}
	parts := strings.Split(s, "`")
	var b strings.Builder
	for i, p := range parts {
		switch {
		case i%2 == 1 && i < len(parts)-1:
			b.WriteString(inlineCodeStyle.Render(p))
		case i%2 == 1:
			b.WriteString("`" + p) // unmatched trailing backtick
		default:
			b.WriteString(p)
		}
	}
	return b.String()
}

// wrap word-wraps s (ANSI-aware) to width, preserving explicit newlines.
func wrap(s string, width int) []string {
	width = max(width, 4)
	return strings.Split(ansi.Wrap(s, width, ""), "\n")
}

// hardwrap breaks code lines at width without reflowing words.
func hardwrap(s string, width int) []string {
	width = max(width, 4)
	return strings.Split(ansi.Hardwrap(strings.ReplaceAll(s, "\t", "    "), width, true), "\n")
}

func styleLines(lines []string, st lipgloss.Style) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = st.Render(l)
	}
	return out
}

func prefixLines(lines []string, first, rest string, st lipgloss.Style) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		p := rest
		if i == 0 {
			p = first
		}
		out[i] = p + st.Render(l)
	}
	return out
}

// toolSummary renders a call's key argument compactly ("internal/app.go:10-40").
func toolSummary(name string, raw json.RawMessage) string {
	var a map[string]any
	_ = json.Unmarshal(raw, &a)
	str := func(k string) string {
		if v, ok := a[k].(string); ok {
			return v
		}
		return ""
	}
	num := func(k string) int {
		if v, ok := a[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	switch name {
	case "read_file":
		s := str("path")
		if st, en := num("start_line"), num("end_line"); st > 0 || en > 0 {
			s += fmt.Sprintf(":%d-%d", max(st, 1), en)
		}
		return s
	case "write_file", "edit_file":
		return str("path")
	case "execute_shell":
		return "$ " + firstLineOf(str("command"))
	case "grep_search":
		s := fmt.Sprintf("%q", str("query"))
		if p := str("path"); p != "" {
			s += " in " + p
		}
		if g := str("glob"); g != "" {
			s += " " + g
		}
		return s
	case "glob":
		return str("pattern")
	case "ls_recursive":
		if p := str("path"); p != "" {
			return p
		}
		return "."
	case "update_plan":
		if items, ok := a["items"].([]any); ok {
			return fmt.Sprintf("%d steps", len(items))
		}
	case "complete_goal":
		return ""
	}
	s := string(raw)
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return s
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// ---- view ----

// View renders the full interface.
func (m model) View() string {
	if !m.ready {
		return branding.Current().Splash.Starting
	}
	if m.quitting {
		return ""
	}
	body := m.log.View()
	if side := m.sidebarWidth(); side > 0 {
		body = lipgloss.JoinHorizontal(lipgloss.Top, body, " ", m.renderPlan(side, m.log.Height))
	}
	parts := []string{body}
	if m.approval != nil {
		parts = append(parts, m.renderApproval())
	}
	if m.comp.active() {
		parts = append(parts, m.comp.view(m.width))
	}
	parts = append(parts, ruleStyle.Render(strings.Repeat("─", max(m.width, 1))), m.input.View(), m.statusBar())
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

// renderPlan draws the checklist sidebar.
func (m model) renderPlan(w, h int) string {
	lines := []string{planTitleStyle.Render("Plan")}
	done := 0
	for _, it := range m.planItems {
		box, st := "○", planPendingStyle
		switch it.Status {
		case "in_progress":
			box, st = "◐", planActiveStyle
		case "done":
			box, st = "●", planDoneStyle
			done++
		case "failed":
			box, st = "✗", errorStyle
		}
		for i, l := range wrap(it.Text, w-4) {
			p := box + " "
			if i > 0 {
				p = "  "
			}
			lines = append(lines, st.Render(p+l))
		}
	}
	lines[0] = planTitleStyle.Render(fmt.Sprintf("Plan %d/%d", done, len(m.planItems)))
	if len(lines) > h {
		lines = lines[:h]
	}
	return sidebarStyle.Width(w).Height(h).Render(strings.Join(lines, "\n"))
}

// renderApproval draws the inline confirmation prompt.
func (m model) renderApproval() string {
	title := "Allow this action?"
	st := approvalStyle
	opts := "y allow once · a allow for session · n deny"
	if m.approval.dangerous {
		title = "⚠ Potentially destructive command — allow?"
		st = dangerStyle
		opts = "y allow once · n deny"
	}
	body := title + "\n" + ansi.Truncate(m.approval.summary, max(m.width-6, 10), "…") + "\n" + dimStyle.Render(opts)
	return st.Width(max(m.width-2, 10)).Render(body)
}

// statusBar renders state, model, context fill, cost, and mode.
func (m model) statusBar() string {
	if m.ctrl == nil {
		return statusStyle.Render(" starting")
	}
	s := m.ctrl.Status()
	state := string(m.state)
	if m.running {
		state = m.spin.View() + " " + state
	} else {
		state = "  " + state
	}
	conn := dimStyle.Render("○")
	if s.Connected {
		conn = toolOKStyle.Render("●")
	}
	modelName := s.Model
	if modelName == "" {
		modelName = "auto"
	}
	left := fmt.Sprintf("%s %s %s · %s", state, conn, s.Provider, modelName)
	var right []string
	if s.ContextLimit > 0 && s.ContextTokens > 0 {
		pct := s.ContextTokens * 100 / s.ContextLimit
		ctxText := fmt.Sprintf("ctx %s/%s %d%%", kTok(s.ContextTokens), kTok(s.ContextLimit), pct)
		if pct >= 80 {
			ctxText = warnStyle.Render(ctxText)
		}
		right = append(right, ctxText)
	}
	if s.Priced {
		right = append(right, fmt.Sprintf("$%.4f", s.CostUSD))
	} else if s.Usage.PromptTokens > 0 {
		right = append(right, fmt.Sprintf("%s tok", kTok(s.Usage.PromptTokens+s.Usage.CompletionTokens)))
	}
	if s.Mode == "supervised" {
		right = append(right, "supervised")
	}
	if !m.follow {
		right = append(right, "↓ scrolled")
	}
	r := strings.Join(right, " · ")
	gap := m.width - ansi.StringWidth(left) - ansi.StringWidth(r) - 1
	if gap < 1 {
		left = ansi.Truncate(left, max(m.width-ansi.StringWidth(r)-2, 10), "…")
		gap = max(m.width-ansi.StringWidth(left)-ansi.StringWidth(r)-1, 1)
	}
	return statusStyle.Render(left + strings.Repeat(" ", gap) + r)
}

// kTok renders token counts compactly.
func kTok(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

// Styles. They are built from the brand's theme.yaml by applyTheme.
var (
	splashStyle, userBarStyle, userTextStyle, commandStyle, promptStyle lipgloss.Style
	plainStyle, systemStyle, dimStyle, errorStyle, warnStyle            lipgloss.Style
	toolNameStyle, toolOKStyle, toolPendingStyle, toolOutStyle          lipgloss.Style
	diffAddStyle, diffDelStyle, headingStyle, quoteStyle                lipgloss.Style
	codeStyle, codeFenceStyle, inlineCodeStyle                          lipgloss.Style
	reasoningHeaderStyle, reasoningTextStyle, reasoningCollapsedStyle   lipgloss.Style
	ruleStyle, statusStyle, spinnerStyle, approvalStyle, dangerStyle    lipgloss.Style
	planTitleStyle, planPendingStyle, planActiveStyle, planDoneStyle    lipgloss.Style
	compSelStyle, compStyle, sidebarStyle                               lipgloss.Style
)

func init() { applyTheme(branding.Current().Theme) }

// applyTheme (re)builds every style from the theme's semantic color roles.
func applyTheme(t branding.Theme) {
	c := func(role string) lipgloss.Color { return lipgloss.Color(t.Color(role)) }
	fg := func(role string) lipgloss.Style { return lipgloss.NewStyle().Foreground(c(role)) }

	splashStyle = fg("logo").Bold(true)
	userBarStyle = fg("accent")
	userTextStyle = fg("user_text").Bold(true)
	commandStyle = fg("command")
	promptStyle = fg("accent").Bold(true)
	plainStyle = lipgloss.NewStyle()
	systemStyle = fg("system")
	dimStyle = fg("dim")
	errorStyle = fg("error")
	warnStyle = fg("warning")
	toolNameStyle = fg("tool_name").Bold(true)
	toolOKStyle = fg("success")
	toolPendingStyle = fg("dim")
	toolOutStyle = fg("tool_output")
	diffAddStyle = fg("success")
	diffDelStyle = fg("error")
	headingStyle = fg("accent").Bold(true)
	quoteStyle = fg("tool_output").Italic(true)
	codeStyle = fg("code")
	codeFenceStyle = fg("code_fence")
	inlineCodeStyle = fg("code")
	reasoningHeaderStyle = fg("dim").Italic(true)
	reasoningTextStyle = fg("reasoning").Italic(true)
	reasoningCollapsedStyle = fg("dim")
	ruleStyle = fg("rule")
	statusStyle = fg("status_fg").Background(c("status_bg"))
	spinnerStyle = fg("accent")
	approvalStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(c("warning")).Padding(0, 1)
	dangerStyle = lipgloss.NewStyle().Border(lipgloss.ThickBorder()).BorderForeground(c("error")).Padding(0, 1)
	planTitleStyle = fg("accent").Bold(true)
	planPendingStyle = fg("tool_output")
	planActiveStyle = fg("warning")
	planDoneStyle = fg("success")
	compSelStyle = fg("completion_selected_fg").Background(c("completion_selected_bg"))
	compStyle = fg("completion")
	sidebarStyle = lipgloss.NewStyle().BorderStyle(lipgloss.NormalBorder()).BorderLeft(true).BorderForeground(c("rule")).PaddingLeft(1)
}
