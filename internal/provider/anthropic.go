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

// AnthropicConfig configures the Anthropic Messages API adapter.
type AnthropicConfig struct {
	// Name is the canonical provider name (default "anthropic").
	Name string
	// APIKey is sent as the x-api-key header.
	APIKey string
	// BaseURL defaults to https://api.anthropic.com; overridable for proxies.
	BaseURL string
	// Model is the default model when a request does not override it.
	Model string
	// APIVersion pins the anthropic-version header.
	APIVersion string
	// Headers are extra request headers.
	Headers map[string]string
	// DisableCache turns off automatic prompt-caching breakpoints.
	DisableCache bool
	// HTTPClient overrides the default HTTP client (tests inject fakes).
	HTTPClient *http.Client
}

// DefaultAnthropicModel is used when neither config nor request names one.
const DefaultAnthropicModel = "claude-sonnet-5-5"

// AnthropicProvider implements Provider against the Anthropic Messages API.
type AnthropicProvider struct {
	cfg AnthropicConfig
}

// NewAnthropic constructs an Anthropic provider with sane defaults.
func NewAnthropic(cfg AnthropicConfig) *AnthropicProvider {
	if cfg.Name == "" {
		cfg.Name = "anthropic"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.anthropic.com"
	}
	cfg.BaseURL = strings.TrimSuffix(strings.TrimSuffix(cfg.BaseURL, "/"), "/v1")
	if cfg.Model == "" {
		cfg.Model = DefaultAnthropicModel
	}
	if cfg.APIVersion == "" {
		cfg.APIVersion = "2023-06-01"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = defaultHTTPClient
	}
	return &AnthropicProvider{cfg: cfg}
}

// Name returns the provider's canonical name.
func (p *AnthropicProvider) Name() string { return p.cfg.Name }

// anthropicRequest is the wire format for POST /v1/messages.
type anthropicRequest struct {
	Model       string             `json:"model"`
	System      []anthropicBlock   `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	Tools       []anthropicTool    `json:"tools,omitempty"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature *float64           `json:"temperature,omitempty"`
	Stream      bool               `json:"stream"`
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

// cacheControl marks a prompt-caching breakpoint.
type cacheControl struct {
	Type string `json:"type"`
}

var ephemeral = &cacheControl{Type: "ephemeral"}

// anthropicBlock is a typed content block (text, tool_use, tool_result).
type anthropicBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// ToolUseID correlates a tool_result block with its tool_use.
	ToolUseID    string        `json:"tool_use_id,omitempty"`
	Content      string        `json:"content,omitempty"`
	IsError      bool          `json:"is_error,omitempty"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

type anthropicTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"input_schema"`
	CacheControl *cacheControl  `json:"cache_control,omitempty"`
}

// toAnthropic converts the normalized history into Anthropic's block-based
// message list. Consecutive same-role turns are merged (several tool results
// become one user message), as the API expects.
func toAnthropic(msgs []Message) (system string, out []anthropicMessage) {
	appendBlocks := func(role string, blocks ...anthropicBlock) {
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, anthropicMessage{Role: role, Content: blocks})
	}
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem:
			if system == "" {
				system = m.Content
			} else {
				system += "\n\n" + m.Content
			}
		case RoleUser:
			text := m.Content
			if strings.TrimSpace(text) == "" {
				text = "(empty)"
			}
			appendBlocks("user", anthropicBlock{Type: "text", Text: text})
		case RoleAssistant:
			var blocks []anthropicBlock
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := json.RawMessage(tc.Arguments)
				if len(bytes.TrimSpace(input)) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, anthropicBlock{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: input})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: "(no content)"})
			}
			appendBlocks("assistant", blocks...)
		case RoleTool:
			content := m.Content
			if content == "" {
				content = "(no output)"
			}
			appendBlocks("user", anthropicBlock{Type: "tool_result", ToolUseID: m.ToolCallID, Content: content, IsError: m.IsError})
		}
	}
	return system, out
}

// anthropicStreamEvent is one SSE event from the streaming Messages API.
type anthropicStreamEvent struct {
	Type    string          `json:"type"`
	Index   int             `json:"index"`
	Delta   json.RawMessage `json:"delta"`
	Usage   *anthropicUsage `json:"usage"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
	ContentBlock *anthropicBlock `json:"content_block"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// Complete performs one streaming Messages API call.
func (p *AnthropicProvider) Complete(ctx context.Context, req Request, onDelta func(Event) error) (*Response, error) {
	system, wire := toAnthropic(req.Messages)
	model := req.Model
	if model == "" {
		model = p.cfg.Model
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = 8192
	}
	body := anthropicRequest{Model: model, Messages: wire, MaxTokens: maxTokens, Stream: true}
	if system != "" {
		body.System = []anthropicBlock{{Type: "text", Text: system}}
	}
	if req.Temperature > 0 {
		t := req.Temperature
		body.Temperature = &t
	}
	for _, s := range req.Tools {
		body.Tools = append(body.Tools, anthropicTool{Name: s.Name, Description: s.Description, InputSchema: s.JSONSchema})
	}
	if !p.cfg.DisableCache {
		// Three breakpoints: tools+system (stable prefix) and the newest
		// message, so each turn re-reads the whole prior conversation from
		// cache — the single largest PAYG saving for agent loops.
		if n := len(body.Tools); n > 0 {
			body.Tools[n-1].CacheControl = ephemeral
		}
		if len(body.System) > 0 {
			body.System[0].CacheControl = ephemeral
		}
		if n := len(body.Messages); n > 0 {
			last := &body.Messages[n-1]
			if k := len(last.Content); k > 0 {
				last.Content[k-1].CacheControl = ephemeral
			}
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(sctx, http.MethodPost, p.cfg.BaseURL+"/v1/messages", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build anthropic request: %w", err)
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
		text       strings.Builder
		reasoning  strings.Builder
		toolCalls  []ToolCall
		usage      Usage
		finish     string
		curType    string
		curID      string
		curName    string
		curArgs    strings.Builder
		sawPayload bool
		aborted    bool
	)
	deliver := func(ev Event) error {
		if onDelta == nil || aborted {
			return nil
		}
		if err := onDelta(ev); err != nil {
			if errors.Is(err, ErrStreamAborted) {
				aborted = true
				return nil
			}
			return err
		}
		return nil
	}
	flushTool := func() {
		if curType == "tool_use" && curName != "" {
			toolCalls = append(toolCalls, ToolCall{ID: curID, Name: curName, Arguments: curArgs.String()})
		}
		curType, curID, curName = "", "", ""
		curArgs.Reset()
	}
	sse := newSSEReader(resp.Body, cancel)
	defer sse.close()
	for !aborted {
		data, ok := sse.next()
		if !ok {
			break
		}
		var ev anthropicStreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		sawPayload = true
		switch ev.Type {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				u := ev.Message.Usage
				usage.PromptTokens = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
				usage.CacheReadTokens = u.CacheReadInputTokens
				usage.CacheWriteTokens = u.CacheCreationInputTokens
				usage.CompletionTokens = u.OutputTokens
			}
		case "content_block_start":
			if ev.ContentBlock != nil {
				curType = ev.ContentBlock.Type
				curID = ev.ContentBlock.ID
				curName = ev.ContentBlock.Name
				curArgs.Reset()
			}
		case "content_block_delta":
			var d struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
			}
			_ = json.Unmarshal(ev.Delta, &d)
			switch d.Type {
			case "text_delta":
				text.WriteString(d.Text)
				if err := deliver(Event{Type: EventTextDelta, Text: d.Text}); err != nil {
					return nil, err
				}
			case "thinking_delta":
				if d.Thinking != "" {
					reasoning.WriteString(d.Thinking)
					if err := deliver(Event{Type: EventReasoningDelta, Text: d.Thinking}); err != nil {
						return nil, err
					}
				}
			case "input_json_delta":
				curArgs.WriteString(d.PartialJSON)
			}
		case "content_block_stop":
			flushTool()
		case "message_delta":
			var d struct {
				StopReason string `json:"stop_reason"`
			}
			_ = json.Unmarshal(ev.Delta, &d)
			if d.StopReason != "" {
				finish = d.StopReason
			}
			if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
				usage.CompletionTokens = ev.Usage.OutputTokens
			}
		case "error":
			if ev.Error != nil {
				if ev.Error.Type == "overloaded_error" || ev.Error.Type == "api_error" {
					return nil, &StatusError{StatusCode: 529, Body: ev.Error.Message, Provider: p.cfg.Name}
				}
				return nil, fmt.Errorf("provider %s stream error: %s: %s", p.cfg.Name, ev.Error.Type, ev.Error.Message)
			}
		}
	}
	if err := sse.Err(); err != nil && !aborted && ctx.Err() == nil {
		return nil, fmt.Errorf("provider %s stream read: %w", p.cfg.Name, err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	flushTool()
	if !sawPayload {
		return nil, fmt.Errorf("provider %s: empty stream response", p.cfg.Name)
	}
	_ = deliver(Event{Type: EventDone})
	stop := finish
	if stop == "" && len(toolCalls) > 0 {
		stop = "tool_use"
	}
	return &Response{
		Message:    Message{Role: RoleAssistant, Content: text.String(), Reasoning: reasoning.String(), ToolCalls: toolCalls},
		Usage:      usage,
		StopReason: stop,
	}, nil
}

// authorize applies the API key, version, and extra headers.
func (p *AnthropicProvider) authorize(r *http.Request) {
	r.Header.Set("x-api-key", p.cfg.APIKey)
	r.Header.Set("anthropic-version", p.cfg.APIVersion)
	for k, v := range p.cfg.Headers {
		if v != "" {
			r.Header.Set(k, v)
		}
	}
}

// ListModels returns the model ids from GET /v1/models.
func (p *AnthropicProvider) ListModels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/v1/models?limit=1000", nil)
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
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	ids := make([]string, 0, len(payload.Data))
	for _, d := range payload.Data {
		ids = append(ids, d.ID)
	}
	sort.Strings(ids)
	return ids, nil
}
