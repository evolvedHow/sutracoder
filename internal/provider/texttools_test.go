package provider

import (
	"context"
	"strings"
	"testing"
)

func TestParseTextToolCalls(t *testing.T) {
	content := "Let me look.\n<tool_call>{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}</tool_call>\n<tool_call>{\"name\":\"glob\",\"arguments\":\"{\\\"pattern\\\":\\\"*.go\\\"}\"}</tool_call>"
	text, calls := ParseTextToolCalls(content)
	if text != "Let me look." || len(calls) != 2 {
		t.Fatalf("text=%q calls=%+v", text, calls)
	}
	if calls[0].Name != "read_file" || calls[0].Arguments != `{"path": "a.go"}` || calls[0].ID == "" {
		t.Fatalf("call0 = %+v", calls[0])
	}
	if calls[1].Arguments != `{"pattern":"*.go"}` {
		t.Fatalf("string-encoded arguments not decoded: %q", calls[1].Arguments)
	}
	_, calls = ParseTextToolCalls("```json\n{\"name\": \"ls_recursive\", \"arguments\": {}}\n```")
	if len(calls) != 1 || calls[0].Name != "ls_recursive" {
		t.Fatalf("fenced fallback = %+v", calls)
	}
	_, calls = ParseTextToolCalls("```json\n{\"just\": \"data\"}\n```")
	if len(calls) != 0 {
		t.Fatal("plain JSON must not become a tool call")
	}
}

func TestToolCallStreamFilterHidesBlocks(t *testing.T) {
	f := &toolCallStreamFilter{}
	var out strings.Builder
	for _, d := range []string{"Reading ", "now <tool", "_call>{\"name\":", "\"x\"}</tool_call>"} {
		out.WriteString(f.feed(d))
	}
	out.WriteString(f.flush())
	if out.String() != "Reading now " {
		t.Fatalf("visible = %q", out.String())
	}
}

func TestTextToolProviderRoundTrip(t *testing.T) {
	fake := &FakeProvider{Responses: []*Response{ScriptedText(`<tool_call>{"name":"read_file","arguments":{"path":"x"}}</tool_call>`)}}
	p := &TextToolProvider{Inner: fake}
	req := Request{
		Messages: []Message{
			{Role: RoleSystem, Content: "sys"},
			{Role: RoleUser, Content: "go"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "1", Name: "ls_recursive", Arguments: "{}"}}},
			{Role: RoleTool, ToolCallID: "1", Name: "ls_recursive", Content: "a.go"},
		},
		Tools: []ToolSpec{{Name: "read_file", Description: "read", JSONSchema: map[string]any{"type": "object"}}},
	}
	resp, err := p.Complete(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.StopReason != "tool_calls" {
		t.Fatalf("resp = %+v", resp)
	}
	sent := fake.Requests[0]
	if len(sent.Tools) != 0 {
		t.Fatal("tools must not be sent natively in text mode")
	}
	if !strings.Contains(sent.Messages[0].Content, "## read_file") {
		t.Fatal("tool catalog missing from system prompt")
	}
	if sent.Messages[2].Role != RoleAssistant || !strings.Contains(sent.Messages[2].Content, "<tool_call>") {
		t.Fatalf("assistant call not rendered as text: %+v", sent.Messages[2])
	}
	if sent.Messages[3].Role != RoleUser || !strings.Contains(sent.Messages[3].Content, "<tool_response") {
		t.Fatalf("tool result not rendered as user text: %+v", sent.Messages[3])
	}
}

func TestThinkSplitterSeparatesInlineThinking(t *testing.T) {
	var s thinkSplitter
	var vis, rsn strings.Builder
	for _, d := range []string{"<thi", "nk>plan it", " out</th", "ink>\nAnswer <think> literal"} {
		v, r := s.feed(d)
		vis.WriteString(v)
		rsn.WriteString(r)
	}
	v, r := s.flush()
	vis.WriteString(v)
	rsn.WriteString(r)
	if rsn.String() != "plan it out" || vis.String() != "Answer <think> literal" {
		t.Fatalf("visible=%q reasoning=%q", vis.String(), rsn.String())
	}
}

// TestRescueBareJSONToolCalls covers models (e.g. qwen2.5-coder on Ollama)
// that reply with bare JSON instead of native tool_calls.
func TestRescueBareJSONToolCalls(t *testing.T) {
	specs := []ToolSpec{{Name: "read_file"}, {Name: "grep_search"}}
	cases := []struct {
		name, in string
		want     int
	}{
		{"bare", `{"name": "read_file", "arguments": {"path": "calc.go"}}`, 1},
		{"sequence", "{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}\n{\"name\":\"grep_search\",\"arguments\":{\"query\":\"x\"}}", 2},
		{"list", `[{"name":"read_file","arguments":{"path":"a"}}]`, 1},
		{"fenced", "```json\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a\"}}\n```", 1},
		{"hermes", `<tool_call>{"name":"read_file","arguments":{"path":"a"}}</tool_call>`, 1},
		{"unknown tool stays text", `{"name": "rm_everything", "arguments": {}}`, 0},
		{"plain json answer stays text", `{"status": "ok"}`, 0},
		{"prose stays text", `The add function returns a - b.`, 0},
	}
	for _, c := range cases {
		content, calls := RescueToolCalls(c.in, specs)
		if len(calls) != c.want {
			t.Errorf("%s: got %d calls (content %q)", c.name, len(calls), content)
			continue
		}
		if c.want > 0 && calls[0].Name != "read_file" {
			t.Errorf("%s: first call %q", c.name, calls[0].Name)
		}
		if c.want == 0 && content != c.in {
			t.Errorf("%s: content altered: %q", c.name, content)
		}
	}
}

// TestMayBeTextCall checks the streaming hold heuristic.
func TestMayBeTextCall(t *testing.T) {
	hold := []string{"", "  ", "{", `{"name"`, "[", "<tool", "<tool_call>{", "```", "```js", "```json\n", "```json\n{"}
	release := []string{"The", "Sure, ", "```go\nfunc", "```python", "<b>", "```\nfoo"}
	for _, s := range hold {
		if !mayBeTextCall(s) {
			t.Errorf("should hold %q", s)
		}
	}
	for _, s := range release {
		if mayBeTextCall(s) {
			t.Errorf("should release %q", s)
		}
	}
}

// TestRescueFencedCallsInProse covers calls embedded in prose replies, as
// qwen2.5-coder writes them when it half-remembers the protocol.
func TestRescueFencedCallsInProse(t *testing.T) {
	specs := []ToolSpec{{Name: "execute_shell"}, {Name: "edit_file"}}
	in := "Let's read the file first.\n\n```sh\nexecute_shell {\"command\": \"cat calc.go\"}\n```\n\nThen we fix it."
	content, calls := RescueToolCalls(in, specs)
	if len(calls) != 1 || calls[0].Name != "execute_shell" || calls[0].Arguments != `{"command": "cat calc.go"}` {
		t.Fatalf("calls = %+v", calls)
	}
	if strings.Contains(content, "execute_shell") || !strings.Contains(content, "Then we fix it.") {
		t.Fatalf("content = %q", content)
	}
	in2 := "Here:\n```json\n{\"name\": \"edit_file\", \"arguments\": {\"path\": \"a\"}}\n```\ndone"
	if _, calls := RescueToolCalls(in2, specs); len(calls) != 1 || calls[0].Name != "edit_file" {
		t.Fatalf("fenced json in prose: %+v", calls)
	}
	// Ordinary code samples are left alone.
	code := "Example:\n```go\nfunc add(a, b int) int { return a + b }\n```"
	if out, calls := RescueToolCalls(code, specs); len(calls) != 0 || out != code {
		t.Fatalf("code sample altered: %q %+v", out, calls)
	}
	sh := "Run:\n```sh\ngo test ./...\n```"
	if _, calls := RescueToolCalls(sh, specs); len(calls) != 0 {
		t.Fatalf("plain shell sample became a call: %+v", calls)
	}
}

// TestRescueLineAndMultiObjectCalls covers bare call lines inside prose and
// fences holding several call objects.
func TestRescueLineAndMultiObjectCalls(t *testing.T) {
	specs := []ToolSpec{{Name: "grep_search"}, {Name: "complete_goal"}}
	in := "### Step 3: find it\n\n{\"name\": \"grep_search\", \"arguments\": {\"query\": \"add\"}}\n"
	content, calls := RescueToolCalls(in, specs)
	if len(calls) != 1 || calls[0].Name != "grep_search" || content != "### Step 3: find it" {
		t.Fatalf("line call: %q %+v", content, calls)
	}
	in2 := "```json\n{\"name\": \"complete_goal\", \"arguments\": {\"summary\": \"a\"}}\n\n{\"name\": \"complete_goal\", \"arguments\": {\"summary\": \"b\"}}\n```"
	if _, calls := RescueToolCalls(in2, specs); len(calls) != 2 {
		t.Fatalf("multi-object fence: %+v", calls)
	}
	// A JSON line naming an unknown tool, or ordinary JSON, stays as text.
	in3 := "Config:\n{\"name\": \"server\", \"arguments\": {}}\nand {\"port\": 80}"
	if out, calls := RescueToolCalls(in3, specs); len(calls) != 0 || out != in3 {
		t.Fatalf("non-call JSON altered: %q %+v", out, calls)
	}
}

// TestRescueMultiLineBareCall covers a bare JSON call spread over several
// lines after prose (seen live from qwen2.5-coder in text mode).
func TestRescueMultiLineBareCall(t *testing.T) {
	specs := []ToolSpec{{Name: "read_file"}}
	in := "Let's proceed:\n\n1. Read the file.\n{\"name\": \"read_file\", \"arguments\": {\n    \"path\": \"calc.go\"\n  }}\nThen edit."
	content, calls := RescueToolCalls(in, specs)
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("calls = %+v", calls)
	}
	if strings.Contains(content, "read_file") || !strings.Contains(content, "Then edit.") || !strings.Contains(content, "1. Read the file.") {
		t.Fatalf("content = %q", content)
	}
}

// TestRescueFencedArrayInProse covers a fenced JSON array of calls after
// prose (seen live from qwen2.5-coder).
func TestRescueFencedArrayInProse(t *testing.T) {
	specs := []ToolSpec{{Name: "edit_file"}, {Name: "execute_shell"}}
	in := "Let's proceed.\n```json\n[\n  {\"name\": \"edit_file\", \"arguments\": {\"path\": \"calc.go\"}},\n  {\"name\": \"execute_shell\", \"arguments\": {\"command\": \"go build\"}}\n]\n```"
	content, calls := RescueToolCalls(in, specs)
	if len(calls) != 2 || calls[1].Name != "execute_shell" || content != "Let's proceed." {
		t.Fatalf("content %q calls %+v", content, calls)
	}
}
