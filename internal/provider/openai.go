package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// OpenAIConfig configures the OpenAI-compatible chat-completions adapter.
// The same adapter serves llama.cpp, marg, Ollama, DeepInfra, OpenRouter,
// OpenCode Go, Groq and any other /v1/chat/completions endpoint purely by
// varying BaseURL, credentials, and headers.
type OpenAIConfig struct {
	// Name is the canonical provider name reported by Name().
	Name string
	// BaseURL is the API root, e.g. "http://127.0.0.1:8080/v1".
	BaseURL string
	// APIKey is sent as a Bearer token; may be empty for unauthenticated
	// local endpoints such as llama.cpp or Ollama.
	APIKey string
	// Headers are extra request headers (e.g. Modal-Key / Modal-Secret).
	Headers map[string]string
	// DefaultModel is used when a request does not name a model.
	DefaultModel string
	// NoStreamUsage omits stream_options for backends that reject it.
	NoStreamUsage bool
	// HTTPClient overrides the default HTTP client (tests inject fakes).
	HTTPClient *http.Client
}

// OpenAIProvider implements Provider against an OpenAI-compatible
// /chat/completions endpoint with streaming enabled.
type OpenAIProvider struct {
	cfg OpenAIConfig
}

// NewOpenAI constructs an OpenAI-compatible provider.
func NewOpenAI(cfg OpenAIConfig) *OpenAIProvider {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = defaultHTTPClient
	}
	cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	return &OpenAIProvider{cfg: cfg}
}

// Name returns the provider's canonical name.
func (p *OpenAIProvider) Name() string { return p.cfg.Name }

// openAIRequest is the wire format for POST {base}/chat/completions.
type openAIRequest struct {
	Model         string               `json:"model"`
	Messages      []map[string]any     `json:"messages"`
	Tools         []openAITool         `json:"tools,omitempty"`
	MaxTokens     int                  `json:"max_tokens,omitempty"`
	Temperature   *float64             `json:"temperature,omitempty"`
	Stream        bool                 `json:"stream"`
	StreamOptions *openAIStreamOptions `json:"stream_options,omitempty"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

// openAIStreamChunk is one SSE payload from the streaming endpoint, decoded
// directly into typed fields (no intermediate map round-trips).
type openAIStreamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    *int           `json:"index"`
				ID       string         `json:"id"`
				Function openAIFunction `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// toWire converts normalized messages to the OpenAI wire format. Maps are
// used so optional fields (null content, echoed reasoning) can be shaped per
// message without a combinatorial set of structs.
func toWire(msgs []Message, reasoningEcho string) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		wm := map[string]any{"role": m.Role}
		switch m.Role {
		case RoleAssistant:
			if len(m.ToolCalls) > 0 {
				calls := make([]openAIToolCall, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					args := tc.Arguments
					if strings.TrimSpace(args) == "" {
						args = "{}"
					}
					calls = append(calls, openAIToolCall{ID: tc.ID, Type: "function", Function: openAIFunction{Name: tc.Name, Arguments: args}})
				}
				wm["tool_calls"] = calls
				if m.Content == "" {
					wm["content"] = nil
				} else {
					wm["content"] = m.Content
				}
			} else {
				wm["content"] = m.Content
			}
			if reasoningEcho != "" && m.Reasoning != "" {
				wm[reasoningEcho] = m.Reasoning
			}
		case RoleTool:
			wm["content"] = m.Content
			wm["tool_call_id"] = m.ToolCallID
		default:
			wm["content"] = m.Content
		}
		out = append(out, wm)
	}
	return out
}

// wireTools converts normalized tool specs to the OpenAI wire format.
func wireTools(specs []ToolSpec) []openAITool {
	out := make([]openAITool, 0, len(specs))
	for _, s := range specs {
		t := openAITool{Type: "function"}
		t.Function.Name = s.Name
		t.Function.Description = s.Description
		t.Function.Parameters = s.JSONSchema
		out = append(out, t)
	}
	return out
}

// streamToolAssembler incrementally rebuilds tool calls from indexed deltas.
// Backends that omit the index (older Ollama) are handled by treating a new
// id as a new call and an id-less fragment as a continuation of the last.
type streamToolAssembler struct {
	calls map[int]*ToolCall
	order []int
}

func newToolAssembler() *streamToolAssembler {
	return &streamToolAssembler{calls: map[int]*ToolCall{}}
}

func (a *streamToolAssembler) add(index *int, id string, fn openAIFunction) {
	var idx int
	switch {
	case index != nil:
		idx = *index
	case len(a.order) == 0:
		idx = 0
	default:
		last := a.order[len(a.order)-1]
		idx = last
		if id != "" && a.calls[last].ID != "" && a.calls[last].ID != id {
			idx = last + 1
		}
	}
	c, ok := a.calls[idx]
	if !ok {
		c = &ToolCall{}
		a.calls[idx] = c
		a.order = append(a.order, idx)
	}
	if id != "" {
		c.ID = id
	}
	// Most backends send the name once; some repeat it on every fragment.
	if fn.Name != "" && fn.Name != c.Name {
		c.Name += fn.Name
	}
	c.Arguments += fn.Arguments
}

// toolCalls returns the assembled calls in index order, synthesizing ids for
// backends that never send one (the id is required to pair results).
func (a *streamToolAssembler) toolCalls() []ToolCall {
	if len(a.order) == 0 {
		return nil
	}
	idxs := append([]int(nil), a.order...)
	sort.Ints(idxs)
	out := make([]ToolCall, 0, len(idxs))
	for i, idx := range idxs {
		c := *a.calls[idx]
		if c.Name == "" {
			continue
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d_%s", i, randSuffix())
		}
		out = append(out, c)
	}
	return out
}

// Complete performs one streaming chat completion against the configured
// OpenAI-compatible endpoint.
func (p *OpenAIProvider) Complete(ctx context.Context, req Request, onDelta func(Event) error) (*Response, error) {
	body := openAIRequest{
		Model:     req.Model,
		Messages:  toWire(req.Messages, req.ReasoningEcho),
		Tools:     wireTools(req.Tools),
		MaxTokens: req.MaxTokens,
		Stream:    true,
	}
	if body.Model == "" {
		body.Model = p.cfg.DefaultModel
	}
	if body.MaxTokens == 0 {
		body.MaxTokens = 8192
	}
	if req.Temperature > 0 {
		t := req.Temperature
		body.Temperature = &t
	}
	if !p.cfg.NoStreamUsage {
		body.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(sctx, http.MethodPost, p.cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	p.authorize(httpReq)

	resp, err := p.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", p.cfg.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(b)), Provider: p.cfg.Name, RetryAfter: parseRetryAfter(resp.Header)}
	}

	var (
		assembler  = newToolAssembler()
		splitter   thinkSplitter
		text       strings.Builder
		reasoning  strings.Builder
		usage      Usage
		finish     string
		sawPayload bool
		aborted    bool
	)
	// While a reply still looks like it may be a text-encoded tool call,
	// visible deltas are held back so raw JSON never flashes on screen; they
	// are released as soon as the text diverges, or at the end if no call
	// was rescued.
	hold := newCallHold(len(req.Tools) > 0)
	send := func(typ EventType, s string) error {
		if s == "" || onDelta == nil || aborted {
			return nil
		}
		if err := onDelta(Event{Type: typ, Text: s}); err != nil {
			if errors.Is(err, ErrStreamAborted) {
				aborted = true
				return nil
			}
			return err
		}
		return nil
	}
	emit := func(typ EventType, s string) error {
		if s == "" {
			return nil
		}
		if typ == EventTextDelta {
			text.WriteString(s)
			s = hold.feed(s)
			if s == "" {
				return nil
			}
		} else {
			reasoning.WriteString(s)
		}
		if onDelta == nil || aborted {
			return nil
		}
		if err := onDelta(Event{Type: typ, Text: s}); err != nil {
			if errors.Is(err, ErrStreamAborted) {
				aborted = true
				return nil
			}
			return err
		}
		return nil
	}

	sse := newSSEReader(resp.Body, cancel)
	defer sse.close()
	for !aborted {
		data, ok := sse.next()
		if !ok {
			break
		}
		if data == "[DONE]" {
			break
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("provider %s stream error: %s", p.cfg.Name, chunk.Error.Message)
		}
		sawPayload = true
		if chunk.Usage != nil {
			usage.PromptTokens = chunk.Usage.PromptTokens
			usage.CompletionTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.PromptTokensDetails != nil {
				usage.CacheReadTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
		}
		for _, c := range chunk.Choices {
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
			d := c.Delta
			// Reasoning models emit chain-of-thought under reasoning_content
			// (llama.cpp, DeepSeek, Kimi) or reasoning (OpenRouter, Ollama).
			rc := d.ReasoningContent
			if rc == "" {
				rc = d.Reasoning
			}
			if err := emit(EventReasoningDelta, rc); err != nil {
				return nil, err
			}
			if d.Content != "" {
				vis, think := splitter.feed(d.Content)
				if err := emit(EventReasoningDelta, think); err != nil {
					return nil, err
				}
				if err := emit(EventTextDelta, vis); err != nil {
					return nil, err
				}
			}
			for _, tc := range d.ToolCalls {
				assembler.add(tc.Index, tc.ID, tc.Function)
			}
		}
	}
	if err := sse.Err(); err != nil && !aborted && ctx.Err() == nil {
		return nil, fmt.Errorf("provider %s stream read: %w", p.cfg.Name, err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	vis, think := splitter.flush()
	_ = emit(EventReasoningDelta, think)
	_ = emit(EventTextDelta, vis)
	if !sawPayload {
		return nil, fmt.Errorf("provider %s: empty stream response", p.cfg.Name)
	}

	msg := Message{Role: RoleAssistant, Content: text.String(), Reasoning: reasoning.String(), ToolCalls: assembler.toolCalls()}
	if len(msg.ToolCalls) == 0 && len(req.Tools) > 0 {
		// The server's template emitted the calls as text (Hermes tags or
		// bare JSON) without parsing them into tool_calls; rescue them.
		msg.Content, msg.ToolCalls = RescueToolCalls(msg.Content, req.Tools)
	}
	// Anything still held was never shown: display the visible remainder
	// (minus rescued calls), or the whole text if it was not a call.
	if held := hold.release(); held != "" {
		out := held
		if len(msg.ToolCalls) > 0 {
			out = msg.Content
		}
		if err := send(EventTextDelta, out); err != nil {
			return nil, err
		}
	}
	stop := finish
	if stop == "" && len(msg.ToolCalls) > 0 {
		stop = "tool_calls"
	}
	if onDelta != nil && !aborted {
		_ = onDelta(Event{Type: EventDone})
	}
	return &Response{Message: msg, Usage: usage, StopReason: stop}, nil
}

// authorize applies the bearer token and any extra headers.
func (p *OpenAIProvider) authorize(r *http.Request) {
	if p.cfg.APIKey != "" {
		r.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for k, v := range p.cfg.Headers {
		if v != "" {
			r.Header.Set(k, v)
		}
	}
}

// ListModels returns the ids served at GET {base}/models.
func (p *OpenAIProvider) ListModels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	p.authorize(req)
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", p.cfg.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, &StatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(b)), Provider: p.cfg.Name}
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		// Ollama's native shape, in case a base URL points at /api.
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	ids := make([]string, 0, len(payload.Data)+len(payload.Models))
	for _, d := range payload.Data {
		ids = append(ids, d.ID)
	}
	for _, m := range payload.Models {
		ids = append(ids, m.Name)
	}
	sort.Strings(ids)
	return ids, nil
}

// callHold buffers the start of a reply while it could still be a tool call
// written as text ({…}, […], a ```json fence, or <tool_call>).
type callHold struct {
	active bool
	buf    strings.Builder
}

// newCallHold returns a hold that is active only when tools were offered.
func newCallHold(active bool) *callHold { return &callHold{active: active} }

// feed returns the text to display now: "" while holding, the held prefix
// plus s once the reply has diverged from a call shape.
func (h *callHold) feed(s string) string {
	if !h.active {
		return s
	}
	h.buf.WriteString(s)
	if mayBeTextCall(h.buf.String()) {
		return ""
	}
	h.active = false
	out := h.buf.String()
	h.buf.Reset()
	return out
}

// release returns and clears anything still held.
func (h *callHold) release() string {
	out := h.buf.String()
	h.buf.Reset()
	h.active = false
	return out
}

// mayBeTextCall reports whether a reply prefix could still become a
// text-encoded tool call.
func mayBeTextCall(prefix string) bool {
	t := strings.TrimLeft(prefix, " \t\r\n")
	switch {
	case t == "":
		return true
	case t[0] == '{' || t[0] == '[':
		return true
	case strings.HasPrefix(t, toolCallOpen) || strings.HasPrefix(toolCallOpen, t):
		return true
	case strings.HasPrefix(t, "```"):
		nl := strings.IndexByte(t, '\n')
		if nl < 0 {
			lang := strings.TrimSpace(t[3:])
			return lang == "" || strings.HasPrefix("json", lang) || strings.HasPrefix("tool_call", lang)
		}
		rest := strings.TrimLeft(t[nl+1:], " \t\r\n")
		return rest == "" || rest[0] == '{' || rest[0] == '['
	}
	return false
}
