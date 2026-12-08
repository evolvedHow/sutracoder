package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Text tool protocol: for models or chat templates without native function
// calling (common with small local GGUF models), tools are described in the
// system prompt and the model replies with Hermes-style blocks:
//
//	<tool_call>{"name": "read_file", "arguments": {"path": "a.go"}}</tool_call>
//
// Results go back as <tool_response> user messages. The same parser also
// rescues native-mode responses whose server failed to extract the calls.

const (
	toolCallOpen  = "<tool_call>"
	toolCallClose = "</tool_call>"
)

// TextToolProvider wraps a Provider to use the text tool protocol.
type TextToolProvider struct {
	// Inner is the wrapped provider (tools are never passed to it).
	Inner Provider
}

// Name reports the inner provider's name.
func (t *TextToolProvider) Name() string { return t.Inner.Name() }

// ListModels forwards to the inner provider when supported.
func (t *TextToolProvider) ListModels(ctx context.Context) ([]string, error) {
	if ml, ok := t.Inner.(ModelLister); ok {
		return ml.ListModels(ctx)
	}
	return nil, fmt.Errorf("provider %s cannot list models", t.Inner.Name())
}

// Complete rewrites the request into plain chat and parses tool calls back.
func (t *TextToolProvider) Complete(ctx context.Context, req Request, onDelta func(Event) error) (*Response, error) {
	if len(req.Tools) == 0 {
		return t.Inner.Complete(ctx, req, onDelta)
	}
	inner := req
	inner.Tools = nil
	inner.Messages = textToolMessages(req.Messages, req.Tools)
	filter := &toolCallStreamFilter{}
	resp, err := t.Inner.Complete(ctx, inner, func(ev Event) error {
		if onDelta == nil {
			return nil
		}
		if ev.Type == EventTextDelta {
			if s := filter.feed(ev.Text); s != "" {
				return onDelta(Event{Type: EventTextDelta, Text: s})
			}
			return nil
		}
		return onDelta(ev)
	})
	if err != nil {
		return nil, err
	}
	if s := filter.flush(); s != "" && onDelta != nil {
		_ = onDelta(Event{Type: EventTextDelta, Text: s})
	}
	content, calls := ParseTextToolCalls(resp.Message.Content)
	if len(calls) == 0 {
		content, calls = RescueToolCalls(resp.Message.Content, req.Tools)
	}
	resp.Message.Content = content
	resp.Message.ToolCalls = append(resp.Message.ToolCalls, calls...)
	if len(resp.Message.ToolCalls) > 0 && (resp.StopReason == "" || resp.StopReason == "stop") {
		resp.StopReason = "tool_calls"
	}
	return resp, nil
}

// textToolMessages converts a tool-calling conversation into plain chat.
func textToolMessages(msgs []Message, specs []ToolSpec) []Message {
	var sys strings.Builder
	sys.WriteString("\n\n# Tools\n\nYou can call tools. To call one, reply with a block exactly like:\n")
	sys.WriteString(toolCallOpen + `{"name": "<tool name>", "arguments": {<JSON arguments>}}` + toolCallClose + "\n")
	sys.WriteString("You may emit several blocks in one reply. Arguments must be strict JSON. After the blocks, stop and wait: results arrive in <tool_response> messages. Never invent tool results.\n\nAvailable tools:\n")
	for _, s := range specs {
		schema, _ := json.Marshal(s.JSONSchema)
		fmt.Fprintf(&sys, "\n## %s\n%s\nparameters: %s\n", s.Name, s.Description, schema)
	}
	out := make([]Message, 0, len(msgs)+1)
	hasSystem := false
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem:
			m.Content += sys.String()
			hasSystem = true
			out = append(out, m)
		case RoleAssistant:
			var b strings.Builder
			b.WriteString(m.Content)
			for _, tc := range m.ToolCalls {
				args := strings.TrimSpace(tc.Arguments)
				if args == "" || !json.Valid([]byte(args)) {
					args = "{}"
				}
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				fmt.Fprintf(&b, `%s{"name": %q, "arguments": %s}%s`, toolCallOpen, tc.Name, args, toolCallClose)
			}
			out = append(out, Message{Role: RoleAssistant, Content: b.String()})
		case RoleTool:
			block := fmt.Sprintf("<tool_response name=%q>\n%s\n</tool_response>", m.Name, m.Content)
			if n := len(out); n > 0 && out[n-1].Role == RoleUser && strings.HasPrefix(out[n-1].Content, "<tool_response") {
				out[n-1].Content += "\n" + block
			} else {
				out = append(out, Message{Role: RoleUser, Content: block})
			}
		default:
			out = append(out, Message{Role: m.Role, Content: m.Content})
		}
	}
	if !hasSystem {
		out = append([]Message{{Role: RoleSystem, Content: strings.TrimSpace(sys.String())}}, out...)
	}
	return out
}

// fenceRe matches ```json {...} ``` blocks some models use instead of tags.
var fenceRe = regexp.MustCompile("(?s)```(?:json|tool_call)?\\s*(\\{.*?\\})\\s*```")

// ParseTextToolCalls extracts <tool_call> blocks (or, failing that, fenced
// JSON objects shaped like {"name", "arguments"}) from content. It returns
// the remaining visible text and the parsed calls.
func ParseTextToolCalls(content string) (string, []ToolCall) {
	var calls []ToolCall
	var visible strings.Builder
	rest := content
	for {
		i := strings.Index(rest, toolCallOpen)
		if i < 0 {
			visible.WriteString(rest)
			break
		}
		visible.WriteString(rest[:i])
		rest = rest[i+len(toolCallOpen):]
		j := strings.Index(rest, toolCallClose)
		body := rest
		if j >= 0 {
			body = rest[:j]
			rest = rest[j+len(toolCallClose):]
		} else {
			rest = ""
		}
		if tc, ok := decodeToolCall(body, len(calls)); ok {
			calls = append(calls, tc)
		}
	}
	text := visible.String()
	if len(calls) == 0 {
		text = fenceRe.ReplaceAllStringFunc(text, func(m string) string {
			sub := fenceRe.FindStringSubmatch(m)
			if tc, ok := decodeToolCall(sub[1], len(calls)); ok {
				calls = append(calls, tc)
				return ""
			}
			return m
		})
	}
	return strings.TrimSpace(text), calls
}

// decodeToolCall parses {"name": ..., "arguments": {...}|"..."} (also the
// "parameters" spelling some models use).
func decodeToolCall(body string, n int) (ToolCall, bool) {
	var raw struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &raw); err != nil || raw.Name == "" {
		return ToolCall{}, false
	}
	args := raw.Arguments
	if len(args) == 0 {
		args = raw.Parameters
	}
	// Arguments sometimes arrive as a JSON-encoded string.
	var s string
	if json.Unmarshal(args, &s) == nil {
		args = json.RawMessage(s)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return ToolCall{ID: fmt.Sprintf("call_t%d_%s", n, randSuffix()), Name: raw.Name, Arguments: string(args)}, true
}

// RescueToolCalls recovers tool calls that a model wrote as text instead of
// using native function calling: Hermes <tool_call> blocks, or a reply that
// is nothing but JSON call objects (bare, a list, or in a code fence) as
// qwen-coder and similar models emit under Ollama. Bare JSON is accepted only
// when every object names one of specs, so ordinary JSON answers survive.
func RescueToolCalls(content string, specs []ToolSpec) (string, []ToolCall) {
	if strings.Contains(content, toolCallOpen) {
		return ParseTextToolCalls(content)
	}
	known := make(map[string]bool, len(specs))
	for _, sp := range specs {
		known[sp.Name] = true
	}
	body := strings.TrimSpace(content)
	if m := wholeFenceRe.FindStringSubmatch(body); m != nil {
		body = strings.TrimSpace(m[1])
	}
	if body == "" || (body[0] != '{' && body[0] != '[') {
		return rescueFencedCalls(content, known)
	}
	var objs []json.RawMessage
	if body[0] == '[' {
		if json.Unmarshal([]byte(body), &objs) != nil {
			return content, nil
		}
	} else {
		dec := json.NewDecoder(strings.NewReader(body))
		for dec.More() {
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				return content, nil
			}
			objs = append(objs, raw)
		}
	}
	var calls []ToolCall
	for _, o := range objs {
		tc, ok := decodeToolCall(string(o), len(calls))
		if !ok || !known[tc.Name] {
			return content, nil
		}
		calls = append(calls, tc)
	}
	return "", calls
}

// anyFenceRe matches every fenced code block in a reply.
var anyFenceRe = regexp.MustCompile("(?s)```[a-zA-Z_]*[ \\t]*\\n(.*?)```")

// namedCallRe matches "tool_name {json}" or "tool_name({json})" on one line,
// a shape small models use when they half-remember the protocol.
var namedCallRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\(?\s*(\{.*\})\s*\)?\s*;?$`)

// rescueFencedCalls finds calls embedded in a prose reply: inside code
// fences (one or more JSON call objects, or "name {json}" lines) or on lines
// of their own. Every name must be a known tool; the text that held calls is
// removed from the visible reply.
func rescueFencedCalls(content string, known map[string]bool) (string, []ToolCall) {
	var calls []ToolCall
	visible := anyFenceRe.ReplaceAllStringFunc(content, func(block string) string {
		inner := strings.TrimSpace(anyFenceRe.FindStringSubmatch(block)[1])
		found, ok := decodeCallBlock(inner, known, len(calls))
		if !ok {
			return block
		}
		calls = append(calls, found...)
		return ""
	})
	// Outside fences: a JSON call object starting a line (it may span
	// several lines), or a one-line "name {json}" call.
	var kept strings.Builder
	rest := visible
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "{"):
			start := len(visible) - len(rest) + strings.Index(line, "{")
			dec := json.NewDecoder(strings.NewReader(visible[start:]))
			var raw json.RawMessage
			if dec.Decode(&raw) == nil {
				if tc, ok := decodeToolCall(string(raw), len(calls)); ok && known[tc.Name] {
					calls = append(calls, tc)
					rest = strings.TrimLeft(visible[start+int(dec.InputOffset()):], " \t\r")
					rest = strings.TrimPrefix(rest, "\n")
					continue
				}
			}
		case namedCallRe.MatchString(t):
			if found, ok := decodeCallBlock(t, known, len(calls)); ok {
				calls = append(calls, found...)
				rest = next
				continue
			}
		}
		kept.WriteString(line)
		if next != "" || strings.Contains(rest, "\n") {
			kept.WriteString("\n")
		}
		rest = next
	}
	if len(calls) == 0 {
		return content, nil
	}
	return strings.TrimSpace(kept.String()), calls
}

// decodeCallBlock parses text that consists only of tool calls: a sequence
// of JSON call objects, or "name {json}" lines. ok is false unless every
// part is a call to a known tool.
func decodeCallBlock(text string, known map[string]bool, base int) ([]ToolCall, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false
	}
	var out []ToolCall
	if text[0] == '[' {
		var objs []json.RawMessage
		if json.Unmarshal([]byte(text), &objs) != nil {
			return nil, false
		}
		for _, raw := range objs {
			tc, ok := decodeToolCall(string(raw), base+len(out))
			if !ok || !known[tc.Name] {
				return nil, false
			}
			out = append(out, tc)
		}
		return out, len(out) > 0
	}
	if text[0] == '{' {
		dec := json.NewDecoder(strings.NewReader(text))
		for dec.More() {
			var raw json.RawMessage
			if dec.Decode(&raw) != nil {
				return nil, false
			}
			tc, ok := decodeToolCall(string(raw), base+len(out))
			if !ok || !known[tc.Name] {
				return nil, false
			}
			out = append(out, tc)
		}
		return out, len(out) > 0
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := namedCallRe.FindStringSubmatch(line)
		if m == nil || !known[m[1]] || !json.Valid([]byte(m[2])) {
			return nil, false
		}
		out = append(out, ToolCall{ID: fmt.Sprintf("call_t%d_%s", base+len(out), randSuffix()), Name: m[1], Arguments: m[2]})
	}
	return out, len(out) > 0
}

// wholeFenceRe matches a reply that is a single fenced code block.
var wholeFenceRe = regexp.MustCompile("(?s)^```[a-zA-Z_]*\\s*(.*?)\\s*```$")

// toolCallStreamFilter forwards visible text and suppresses everything from
// the first <tool_call> tag on, so raw JSON never flashes in the transcript.
type toolCallStreamFilter struct {
	held    string
	stopped bool
}

func (f *toolCallStreamFilter) feed(delta string) string {
	if f.stopped {
		return ""
	}
	s := f.held + delta
	f.held = ""
	if i := strings.Index(s, toolCallOpen); i >= 0 {
		f.stopped = true
		return s[:i]
	}
	keep := partialSuffix(s, toolCallOpen)
	f.held = s[len(s)-keep:]
	return s[:len(s)-keep]
}

func (f *toolCallStreamFilter) flush() string {
	if f.stopped {
		return ""
	}
	s := f.held
	f.held = ""
	return s
}
