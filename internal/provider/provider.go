// Package provider defines the normalized LLM provider interface and wire
// types shared by all adapters (OpenAI-compatible, Anthropic, and the fake
// provider used in tests), plus the registry that resolves a provider name
// (built-in preset, models.dev catalog entry, or user-defined table) into a
// connectable Spec.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Message roles understood by the internal conversation model.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolCall is a single tool invocation requested by the assistant.
type ToolCall struct {
	// ID is the provider-assigned identifier correlating the call with its result.
	ID string `json:"id"`
	// Name is the tool name the assistant chose to invoke.
	Name string `json:"name"`
	// Arguments is the raw JSON argument string produced by the model.
	Arguments string `json:"arguments"`
}

// Message is one turn in the normalized conversation model. Assistant
// messages carry ToolCalls; tool-result messages carry ToolCallID and Name.
type Message struct {
	// Role is one of system, user, assistant, or tool.
	Role string
	// Content is the text body of the message.
	Content string
	// ToolCalls is populated on assistant messages that invoke tools.
	ToolCalls []ToolCall
	// ToolCallID correlates a tool-result message with its invocation.
	ToolCallID string
	// Name is the tool name on tool-result messages.
	Name string
	// IsError marks a tool-result message whose tool failed (Anthropic
	// forwards it as is_error; OpenAI-style backends ignore it).
	IsError bool
	// Reasoning holds the model's chain-of-thought for this turn when the
	// backend exposes it (e.g. llama.cpp "reasoning_content", Anthropic
	// "thinking" blocks). It is only sent back to a provider when the request
	// names a ReasoningEcho field (interleaved-thinking models require it).
	Reasoning string
}

// ToolSpec describes a callable tool in the JSON-schema form expected by
// OpenAI-style function calling (Anthropic's adapter reshapes it to
// input_schema).
type ToolSpec struct {
	// Name is the tool name.
	Name string
	// Description is the human/model-facing purpose statement.
	Description string
	// JSONSchema is the JSON Schema object for the tool arguments.
	JSONSchema map[string]any
}

// Usage reports token accounting from a completed provider response.
type Usage struct {
	// PromptTokens counts tokens in the submitted prompt (including cached).
	PromptTokens int
	// CompletionTokens counts tokens in the generated completion.
	CompletionTokens int
	// CacheReadTokens counts prompt tokens served from the provider cache.
	CacheReadTokens int
	// CacheWriteTokens counts prompt tokens written to the provider cache.
	CacheWriteTokens int
}

// Add returns the field-wise sum of two usages.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		PromptTokens:     u.PromptTokens + o.PromptTokens,
		CompletionTokens: u.CompletionTokens + o.CompletionTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
	}
}

// Request is a single completion request handed to a provider.
type Request struct {
	// Messages is the full conversation context for this call.
	Messages []Message
	// Tools lists tools the model may invoke; empty means plain chat.
	Tools []ToolSpec
	// Model overrides the provider's default model when non-empty.
	Model string
	// MaxTokens caps the completion length (0 = adapter default).
	MaxTokens int
	// Temperature controls sampling randomness (0 = provider default).
	Temperature float64
	// ReasoningEcho, when non-empty, names the assistant-message field under
	// which prior chain-of-thought is sent back (e.g. "reasoning_content").
	// Interleaved-thinking models (Kimi, DeepSeek) require it in tool loops.
	ReasoningEcho string
}

// EventType enumerates streaming events emitted during completion.
type EventType int

const (
	// EventTextDelta carries an incremental fragment of assistant text.
	EventTextDelta EventType = iota
	// EventReasoningDelta carries an incremental fragment of the model's
	// chain-of-thought (reasoning/thinking). Streamed live, display-only.
	EventReasoningDelta
	// EventDone is emitted once when the stream finishes successfully.
	EventDone
)

// Event is a single streaming notification.
type Event struct {
	// Type discriminates the event kind.
	Type EventType
	// Text holds the delta payload for EventTextDelta/EventReasoningDelta.
	Text string
}

// Response is the fully-assembled result of a completion request.
type Response struct {
	// Message is the complete assistant message (text and/or tool calls).
	Message Message
	// Usage reports provider-side token accounting.
	Usage Usage
	// StopReason is the provider's reason for stopping ("stop", "tool_use",
	// "length", ...). Empty when the provider omits it.
	StopReason string
}

// Truncated reports whether the completion was cut off by the output limit.
func (r *Response) Truncated() bool {
	return r.StopReason == "length" || r.StopReason == "max_tokens"
}

// StatusError is a non-2xx HTTP response from a provider endpoint. The loop
// uses Code to classify transient (429/5xx) versus fatal (401/403) failures.
type StatusError struct {
	// StatusCode is the HTTP response status code.
	StatusCode int
	// Body is the (truncated) response body for diagnostics.
	Body string
	// Provider names the adapter that produced the error.
	Provider string
	// RetryAfter is the server-requested delay before retrying (0 = none).
	RetryAfter time.Duration
}

// Error implements the error interface with a compact description.
func (e *StatusError) Error() string {
	return fmt.Sprintf("provider %s: HTTP %d: %s", e.Provider, e.StatusCode, e.Body)
}

// IsTransient reports whether the error is worth retrying with backoff
// (rate limits and server-side failures).
func (e *StatusError) IsTransient() bool {
	if e.IsQuota() {
		return false
	}
	return e.StatusCode == 408 || e.StatusCode == 429 || e.StatusCode >= 500
}

// quotaMarkers identify exhausted-credit / billing responses, which some
// providers send as 429 but which no amount of waiting will fix.
var quotaMarkers = []string{
	"insufficient_quota", "usagelimit", "usage limit", "quota exceeded",
	"exceeded your current quota", "billing", "insufficient credit",
	"insufficient balance", "payment required", "credit balance",
}

// IsQuota reports whether the error is an exhausted quota or billing problem
// (HTTP 402, or a 429 whose body names one): permanent, so not retried.
func (e *StatusError) IsQuota() bool {
	if e.StatusCode == 402 {
		return true
	}
	if e.StatusCode != 429 && e.StatusCode != 403 {
		return false
	}
	body := strings.ToLower(e.Body)
	for _, m := range quotaMarkers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

// IsAuth reports whether the error indicates missing or invalid credentials.
func (e *StatusError) IsAuth() bool {
	return e.StatusCode == 401 || e.StatusCode == 403
}

// ErrStreamAborted is returned by onDelta handlers to stop a stream without
// treating the interruption as an error (used by cancellation paths).
var ErrStreamAborted = errors.New("stream aborted")

// ErrStreamStalled is returned when a stream produces no data for longer than
// the idle timeout; it is classified as transient by the loop.
var ErrStreamStalled = errors.New("stream stalled: no data received within idle timeout")

// Provider abstracts one LLM backend capable of streaming tool-calling
// completions.
type Provider interface {
	// Name returns the provider's canonical name (e.g. "marg", "openai").
	Name() string
	// Complete performs one chat completion, emitting streaming text deltas
	// to onDelta (which may be nil) and returning the assembled response.
	Complete(ctx context.Context, req Request, onDelta func(Event) error) (*Response, error)
}

// ModelLister is implemented by providers that can enumerate served models
// (OpenAI-compatible GET /models, Anthropic GET /v1/models).
type ModelLister interface {
	// ListModels returns the model ids the endpoint currently serves.
	ListModels(ctx context.Context) ([]string, error)
}

// sharedTransport is reused by every adapter so keep-alive connections to the
// same endpoint survive across turns (no TLS handshake per request).
var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          32,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: time.Second,
	// Local servers may need minutes to load a model before the first byte.
	ResponseHeaderTimeout: 10 * time.Minute,
}

// defaultHTTPClient is the client adapters use unless a test injects one.
// No overall timeout: streams are bounded by the idle watchdog instead.
var defaultHTTPClient = &http.Client{Transport: sharedTransport}

// StreamIdleTimeout bounds how long a stream may go silent before it is
// aborted as stalled. Exposed so callers (and tests) can tune it.
var StreamIdleTimeout = 5 * time.Minute

// parseRetryAfter interprets a Retry-After header in seconds (HTTP-date form
// is rare for LLM APIs and ignored).
func parseRetryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	var secs int
	if _, err := fmt.Sscanf(v, "%d", &secs); err == nil && secs > 0 && secs < 600 {
		return time.Duration(secs) * time.Second
	}
	return 0
}
