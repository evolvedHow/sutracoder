package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"sutracoder/internal/provider"
	"sutracoder/internal/tools"
)

// A follow-up after complete_goal must run, not return immediately.
func TestFollowUpAfterCompleteGoalRuns(t *testing.T) {
	engine := tools.NewEngine(t.TempDir())
	fake := &provider.FakeProvider{Responses: []*provider.Response{
		provider.ScriptedToolCall("c1", "complete_goal", map[string]any{"summary": "first done"}),
		provider.ScriptedText("second answer"),
	}}
	st, _ := newTestStore(t)
	loop := New(testConfig(), fake, engine, st, nil, nil)
	if err := loop.Start(context.Background(), "sys", "first"); err != nil {
		t.Fatal(err)
	}
	if err := loop.Continue(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	if len(fake.Requests) != 2 {
		t.Fatalf("follow-up did not reach the provider: %d requests", len(fake.Requests))
	}
	// The session must remain resumable (not refused as "completed").
	other := New(testConfig(), fake, tools.NewEngine(t.TempDir()), st, nil, nil)
	if err := other.Load(loop.SessionID(), "sys2"); err != nil {
		t.Fatalf("load: %v", err)
	}
	if msgs := other.Messages(); msgs[0].Content != "sys2" {
		t.Fatalf("system prompt not refreshed on load: %q", msgs[0].Content)
	}
}

// Max turns is per run: a session that hit it can keep going.
func TestMaxTurnsIsPerRun(t *testing.T) {
	engine := tools.NewEngine(t.TempDir())
	fake := &provider.FakeProvider{Responses: []*provider.Response{
		provider.ScriptedToolCall("a", "ls_recursive", map[string]any{}),
		provider.ScriptedToolCall("b", "ls_recursive", map[string]any{}),
		provider.ScriptedText("ok"),
	}}
	cfg := testConfig()
	cfg.MaxTurns = 2
	loop := New(cfg, fake, engine, nil, nil, nil)
	if err := loop.Start(context.Background(), "sys", "go"); err == nil {
		t.Fatal("expected limit on first run")
	}
	if err := loop.Continue(context.Background(), "continue"); err != nil {
		t.Fatalf("second run should get a fresh turn budget: %v", err)
	}
}

func TestSanitizeHistoryRepairsInterruptedBatch(t *testing.T) {
	msgs := []provider.Message{
		{Role: provider.RoleSystem, Content: "s"},
		{Role: provider.RoleUser, Content: "u"},
		{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: "1", Name: "a"}, {ID: "2", Name: "b"}}},
		{Role: provider.RoleTool, ToolCallID: "1", Content: "r1"},
		{Role: provider.RoleTool, ToolCallID: "zzz", Content: "orphan"},
		{Role: provider.RoleUser, Content: "next"},
	}
	out := sanitizeHistory(msgs)
	var roles []string
	for _, m := range out {
		roles = append(roles, m.Role+":"+m.ToolCallID)
	}
	got := strings.Join(roles, ",")
	want := "system:,user:,assistant:,tool:1,tool:2,user:"
	if got != want {
		t.Fatalf("sanitized = %s, want %s", got, want)
	}
	if !strings.Contains(out[4].Content, "INTERRUPTED") {
		t.Fatalf("synthetic result = %q", out[4].Content)
	}
}

func TestSplitPointNeverOrphansToolResults(t *testing.T) {
	msgs := []provider.Message{{Role: provider.RoleSystem}, {Role: provider.RoleUser}}
	for i := 0; i < 5; i++ {
		msgs = append(msgs,
			provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: "x"}}},
			provider.Message{Role: provider.RoleTool, ToolCallID: "x"},
			provider.Message{Role: provider.RoleTool, ToolCallID: "y"})
	}
	idx := splitPoint(msgs, 4)
	if idx <= 1 || msgs[idx].Role == provider.RoleTool {
		t.Fatalf("split at %d (%s) would orphan tool results", idx, msgs[idx].Role)
	}
}

// countingProvider returns several read-only calls once, then text.
type countingProvider struct{ calls atomic.Int32 }

func (c *countingProvider) Name() string { return "count" }
func (c *countingProvider) Complete(ctx context.Context, req provider.Request, _ func(provider.Event) error) (*provider.Response, error) {
	if c.calls.Add(1) == 1 {
		return &provider.Response{Message: provider.Message{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{
			{ID: "1", Name: "ls_recursive", Arguments: `{}`},
			{ID: "2", Name: "glob", Arguments: `{"pattern":"*"}`},
			{ID: "3", Name: "grep_search", Arguments: `{"query":"x"}`},
		}}}, nil
	}
	// All three results must be present and in call order.
	var ids []string
	for _, m := range req.Messages {
		if m.Role == provider.RoleTool {
			ids = append(ids, m.ToolCallID)
		}
	}
	if strings.Join(ids, "") != "123" {
		return nil, ErrFatal{context.Canceled}
	}
	return &provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Content: "done"}}, nil
}

func TestParallelReadOnlyToolsKeepOrder(t *testing.T) {
	engine := tools.NewEngine(t.TempDir())
	loop := New(testConfig(), &countingProvider{}, engine, nil, nil, nil)
	if err := loop.Start(context.Background(), "sys", "explore"); err != nil {
		t.Fatalf("parallel batch: %v", err)
	}
}

func TestDoomLoopWarning(t *testing.T) {
	l := &Loop{}
	tc := provider.ToolCall{Name: "read_file", Arguments: `{"path":"a"}`}
	if l.doomLoopWarning(tc) != "" || l.doomLoopWarning(tc) != "" {
		t.Fatal("warning too early")
	}
	if !strings.Contains(l.doomLoopWarning(tc), "3 times") {
		t.Fatal("expected warning on third identical call")
	}
}
