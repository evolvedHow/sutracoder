package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"sutracoder/internal/agent"
	"sutracoder/internal/app"
	"sutracoder/internal/tools"
)

// stubCtrl is a minimal Controller for view tests.
type stubCtrl struct {
	submitted []string
	commands  []string
	stopped   int
}

func (s *stubCtrl) HandleCommand(line string) (string, bool) {
	s.commands = append(s.commands, line)
	return "ok", line == "/quit"
}
func (s *stubCtrl) Submit(text string) { s.submitted = append(s.submitted, text) }
func (s *stubCtrl) Stop() bool         { s.stopped++; return true }
func (s *stubCtrl) Shutdown()          {}
func (s *stubCtrl) Status() app.Status {
	return app.Status{Provider: "llamacpp", Model: "qwen", ContextTokens: 9000, ContextLimit: 10000}
}
func (s *stubCtrl) Commands() []app.CommandInfo {
	return []app.CommandInfo{{Name: "model", Desc: "switch"}, {Name: "models", Desc: "list"}, {Name: "help", Desc: "help"}}
}
func (s *stubCtrl) CompleteMention(prefix string) []string {
	return []string{"internal/", "internal.go"}
}
func (s *stubCtrl) ShowThinking() bool  { return true }
func (s *stubCtrl) HistoryPath() string { return "" }

func newModel(t *testing.T) (model, *stubCtrl) {
	t.Helper()
	ctrl := &stubCtrl{}
	m := New(Options{Controller: ctrl})
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	return nm.(model), ctrl
}

func plainView(m model) string { return ansi.Strip(m.log.View()) }

func apply(m model, evs ...agent.Event) model {
	nm, _ := m.Update(eventsMsg(evs))
	return nm.(model)
}

func typeText(m model, s string) model {
	for _, r := range s {
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = nm.(model)
	}
	return m
}

func press(m model, k tea.KeyType) model {
	nm, _ := m.Update(tea.KeyMsg{Type: k})
	return nm.(model)
}

func TestStreamingAnswerRendersOnceAndWraps(t *testing.T) {
	m, _ := newModel(t)
	long := strings.Repeat("word ", 40)
	m = apply(m,
		agent.Event{Kind: agent.EventStreamDelta, Text: long},
		agent.Event{Kind: agent.EventAssistantText, Text: long},
	)
	v := plainView(m)
	if strings.Count(v, "word") != 40 {
		t.Fatalf("answer duplicated or lost: %d words", strings.Count(v, "word"))
	}
	for _, line := range strings.Split(v, "\n") {
		if ansi.StringWidth(line) > 80 {
			t.Fatalf("line not wrapped (%d cols): %q", ansi.StringWidth(line), line)
		}
	}
}

func TestReasoningCollapsesWhenAnswerStarts(t *testing.T) {
	m, _ := newModel(t)
	m = apply(m, agent.Event{Kind: agent.EventReasoningDelta, Text: "step one\nstep two"})
	if !strings.Contains(plainView(m), "step two") {
		t.Fatal("live reasoning should be expanded")
	}
	m = apply(m, agent.Event{Kind: agent.EventStreamDelta, Text: "answer"})
	v := plainView(m)
	if strings.Contains(v, "step two") || !strings.Contains(v, "thought for 2 lines") {
		t.Fatalf("reasoning should collapse: %q", v)
	}
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlT})
	if !strings.Contains(plainView(nm.(model)), "step two") {
		t.Fatal("ctrl+t should expand reasoning")
	}
}

func TestParallelToolEventsMatchByID(t *testing.T) {
	m, _ := newModel(t)
	m = apply(m,
		agent.Event{Kind: agent.EventToolStart, ToolID: "a", ToolName: "read_file", ToolArgs: []byte(`{"path":"a.go"}`)},
		agent.Event{Kind: agent.EventToolStart, ToolID: "b", ToolName: "read_file", ToolArgs: []byte(`{"path":"b.go"}`)},
		agent.Event{Kind: agent.EventToolEnd, ToolID: "b", ToolName: "read_file", Result: tools.Result{Status: tools.StatusFailure, Stderr: "b missing"}},
	)
	var a, b *block
	for _, bl := range m.blocks {
		if bl.toolID == "a" {
			a = bl
		}
		if bl.toolID == "b" {
			b = bl
		}
	}
	if a == nil || b == nil || !a.pending || b.pending || b.status != tools.StatusFailure {
		t.Fatalf("tool blocks mismatched: a=%+v b=%+v", a, b)
	}
	if !strings.Contains(plainView(m), "b missing") {
		t.Fatal("failure detail should be visible")
	}
}

func TestDiffPreviewShown(t *testing.T) {
	m, _ := newModel(t)
	m = apply(m,
		agent.Event{Kind: agent.EventToolStart, ToolID: "e", ToolName: "edit_file", ToolArgs: []byte(`{"path":"x.go"}`)},
		agent.Event{Kind: agent.EventToolEnd, ToolID: "e", ToolName: "edit_file", Result: tools.Result{Status: tools.StatusSuccess, Stdout: "edited x.go", Diff: "- old\n+ new"}},
	)
	v := plainView(m)
	if !strings.Contains(v, "- old") || !strings.Contains(v, "+ new") {
		t.Fatalf("diff missing: %q", v)
	}
}

func TestSlashCompletionAndSubmit(t *testing.T) {
	m, ctrl := newModel(t)
	m = typeText(m, "/mod")
	if !m.comp.active() || len(m.comp.items) != 2 {
		t.Fatalf("expected 2 completions, got %+v", m.comp.items)
	}
	m = press(m, tea.KeyTab)
	if m.input.Value() != "/model " {
		t.Fatalf("tab should complete, got %q", m.input.Value())
	}
	m = typeText(m, "qwen")
	m = press(m, tea.KeyEnter)
	if len(ctrl.commands) != 1 || ctrl.commands[0] != "/model qwen" {
		t.Fatalf("commands = %v", ctrl.commands)
	}
}

func TestSubmitGoalAndHistory(t *testing.T) {
	m, ctrl := newModel(t)
	m = typeText(m, "fix the bug")
	m = press(m, tea.KeyEnter)
	if len(ctrl.submitted) != 1 || ctrl.submitted[0] != "fix the bug" {
		t.Fatalf("submitted = %v", ctrl.submitted)
	}
	if m.input.Value() != "" {
		t.Fatal("input should clear")
	}
	m = press(m, tea.KeyUp)
	if m.input.Value() != "fix the bug" {
		t.Fatalf("history up = %q", m.input.Value())
	}
	m = press(m, tea.KeyDown)
	if m.input.Value() != "" {
		t.Fatalf("history down should restore draft, got %q", m.input.Value())
	}
}

func TestAltEnterInsertsNewline(t *testing.T) {
	m, ctrl := newModel(t)
	m = typeText(m, "line one")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter, Alt: true})
	m = typeText(nm.(model), "line two")
	if !strings.Contains(m.input.Value(), "\n") || len(ctrl.submitted) != 0 {
		t.Fatalf("alt+enter should insert a newline, value=%q submitted=%v", m.input.Value(), ctrl.submitted)
	}
}

func TestEscStopsRunAndApprovalAnswers(t *testing.T) {
	m, ctrl := newModel(t)
	m = apply(m, agent.Event{Kind: agent.EventState, State: agent.StateThinking})
	m = press(m, tea.KeyEsc)
	if ctrl.stopped != 1 {
		t.Fatal("esc should stop a running turn")
	}
	reply := make(chan agent.Decision, 1)
	m = apply(m, agent.Event{Kind: agent.EventApproval, Approval: &agent.Approval{Call: tools.Call{Summary: "run shell: make"}, Reply: reply}})
	if !strings.Contains(ansi.Strip(m.View()), "run shell: make") {
		t.Fatal("approval prompt should be visible")
	}
	m = typeText(m, "a")
	if d := <-reply; d != agent.AllowSession {
		t.Fatalf("decision = %v", d)
	}
	if m.approval != nil {
		t.Fatal("prompt should close")
	}
}

func TestRunEndClearsStaleApproval(t *testing.T) {
	m, _ := newModel(t)
	reply := make(chan agent.Decision, 1)
	m = apply(m,
		agent.Event{Kind: agent.EventApproval, Approval: &agent.Approval{Call: tools.Call{Summary: "x"}, Reply: reply}},
		agent.Event{Kind: agent.EventRunEnd},
	)
	if m.approval != nil {
		t.Fatal("run end should dismiss a pending approval")
	}
}

func TestStatusBarShowsContextWarning(t *testing.T) {
	m, _ := newModel(t)
	if !strings.Contains(ansi.Strip(m.statusBar()), "ctx 9.0k/10.0k 90%") {
		t.Fatalf("status bar = %q", ansi.Strip(m.statusBar()))
	}
}

func TestScrollSuspendsFollow(t *testing.T) {
	m, _ := newModel(t)
	for i := 0; i < 100; i++ {
		m = apply(m, agent.Event{Kind: agent.EventSystem, Text: "line"})
	}
	m = press(m, tea.KeyPgUp)
	if m.follow {
		t.Fatal("pgup should suspend follow")
	}
	m = apply(m, agent.Event{Kind: agent.EventSystem, Text: "new"})
	if m.log.AtBottom() {
		t.Fatal("new output must not yank a scrolled-up view")
	}
}

func TestMarkdownCodeFenceAndInlineCode(t *testing.T) {
	lines := renderMarkdown("# Title\nuse `go test`\n```go\nfunc x() {}\n```", 60)
	plain := ansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{"Title", "use go test", "┌─ go", "│ func x() {}", "└─"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("markdown missing %q in %q", want, plain)
		}
	}
}

func TestToolSummary(t *testing.T) {
	cases := map[string]string{
		`{"path":"a.go","start_line":5,"end_line":9}`: "a.go:5-9",
	}
	for args, want := range cases {
		if got := toolSummary("read_file", []byte(args)); got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	}
	if got := toolSummary("execute_shell", []byte(`{"command":"go test ./...\necho hi"}`)); got != "$ go test ./... …" {
		t.Fatalf("shell summary = %q", got)
	}
}

// TestSplashFromBrand checks the opening screen comes from the brand.
func TestSplashFromBrand(t *testing.T) {
	m := New(Options{Version: "1.2.3"})
	if len(m.blocks) == 0 || m.blocks[0].kind != kindSplash {
		t.Fatal("no splash block")
	}
	got := m.blocks[0].text
	for _, want := range []string{"▄▀▀ █  █ ▀█▀ █▀▄ ▄▀▄   ▄▀▀ ▄▀▄ █▀▄ █▀▀ █▀▄", "v1.2.3", "A claritypath.us product. dev:vish.ganapathy"} {
		if !strings.Contains(got, want) {
			t.Errorf("splash %q missing %q", got, want)
		}
	}
	if m.input.Prompt != "› " {
		t.Errorf("prompt = %q", m.input.Prompt)
	}
}
