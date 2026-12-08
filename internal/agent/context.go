package agent

import (
	"context"
	"fmt"
	"strings"

	"sutracoder/internal/branding"
	"sutracoder/internal/provider"
)

// contextFillRatio is the fraction of the context window at which
// summarization triggers (brand.yaml agent.compact_ratio).
func contextFillRatio() float64 {
	if r := branding.Current().Agent.CompactRatio; r > 0 && r < 1 {
		return r
	}
	return 0.8
}

// summarizeKeepRecent is the minimum number of most-recent messages kept raw
// when summarizing older history.
func summarizeKeepRecent() int {
	if n := branding.Current().Agent.CompactKeepRecent; n > 0 {
		return n
	}
	return 6
}

// Compact forces summarization of older history now (the /compact command).
// It returns the estimated token counts before and after.
func (l *Loop) Compact(ctx context.Context) (before, after int, err error) {
	before = estimateTokens(l.messages)
	if err := l.manageContext(ctx, true); err != nil {
		return before, before, err
	}
	return before, estimateTokens(l.messages), nil
}

// currentTokens estimates the prompt size: the last provider-measured prompt
// plus a character estimate for messages appended since.
func (l *Loop) currentTokens() int {
	l.mu.Lock()
	measured, base := l.contextTokens, l.estimateBase
	l.mu.Unlock()
	if measured <= 0 || base > len(l.messages) {
		return estimateTokens(l.messages)
	}
	return measured + estimateTokens(l.messages[base:])
}

// manageContext keeps the prompt within the model's window. When the size
// exceeds contextFillRatio of the limit (or force is set), the oldest
// messages are replaced by a single summary. The split point is moved to a
// user/assistant boundary so a tool result is never separated from the
// assistant call that produced it. Summarization failures degrade to dropping
// the oldest messages so the loop never stalls on windowing.
func (l *Loop) manageContext(ctx context.Context, force bool) error {
	l.mu.Lock()
	limit := l.contextLimitLocked()
	reserve := l.limits.MaxOutput
	l.mu.Unlock()
	if reserve <= 0 {
		reserve = 8192
	}
	threshold := int(float64(limit-min(reserve, limit/2)) * contextFillRatio())
	if !force && l.currentTokens() <= threshold {
		return nil
	}
	midEnd := splitPoint(l.messages, summarizeKeepRecent())
	if midEnd <= 1 {
		if force {
			return fmt.Errorf("conversation too short to compact")
		}
		return nil
	}
	older := l.messages[1:midEnd]
	l.emitState(StateCompacting)
	summary, err := l.summarize(ctx, older)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		l.log.Warn("summarization failed; dropping oldest turns instead", "err", err)
		l.messages = append([]provider.Message{l.messages[0]}, l.messages[midEnd:]...)
		l.resetMeasurement()
		l.emit(Event{Kind: EventCompacted, Text: fmt.Sprintf("dropped %d old messages (summary failed: %v)", midEnd-1, err)})
		return nil
	}
	summaryMsg := provider.Message{
		Role:    provider.RoleUser,
		Content: "<context_summary>\n" + summary + "\n</context_summary>\n(Earlier conversation was compacted into the summary above; the most recent turns follow. Continue the task.)",
	}
	l.messages = append([]provider.Message{l.messages[0], summaryMsg}, l.messages[midEnd:]...)
	l.resetMeasurement()
	l.persistMessage(summaryMsg, nil)
	l.emit(Event{Kind: EventCompacted, Text: fmt.Sprintf("compacted %d messages into a summary", midEnd-1)})
	return nil
}

// resetMeasurement invalidates the provider-measured size after rewriting
// history, falling back to estimation until the next response.
func (l *Loop) resetMeasurement() {
	l.mu.Lock()
	l.contextTokens = 0
	l.estimateBase = 0
	l.mu.Unlock()
}

// splitPoint returns the index where the raw tail begins: at least keep
// messages from the end, moved earlier until it lands on a user message (or
// an assistant message) so tool results stay paired with their calls.
func splitPoint(msgs []provider.Message, keep int) int {
	idx := len(msgs) - keep
	for idx > 1 && msgs[idx].Role == provider.RoleTool {
		idx--
	}
	// Prefer a user boundary within reach so the tail starts cleanly.
	for j := idx; j > 1 && idx-j < 8; j-- {
		if msgs[j].Role == provider.RoleUser {
			return j
		}
	}
	if idx > 1 && msgs[idx].Role != provider.RoleTool {
		return idx
	}
	return 0
}

// summarize asks the provider to condense older messages into a running
// summary. It issues a tool-less completion so the model cannot act here.
func (l *Loop) summarize(ctx context.Context, older []provider.Message) (string, error) {
	var transcript strings.Builder
	for _, m := range older {
		switch m.Role {
		case provider.RoleSystem:
			continue
		case provider.RoleUser:
			transcript.WriteString("USER: " + m.Content + "\n\n")
		case provider.RoleAssistant:
			if m.Content != "" {
				transcript.WriteString("ASSISTANT: " + m.Content + "\n\n")
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&transcript, "ASSISTANT called %s %s\n\n", tc.Name, firstLines(tc.Arguments, 10))
			}
		case provider.RoleTool:
			transcript.WriteString("TOOL RESULT: " + firstLines(m.Content, 30) + "\n\n")
		}
	}
	if transcript.Len() == 0 {
		return "", fmt.Errorf("nothing to summarize")
	}
	text := transcript.String()
	// Never let the summary request itself overflow the window.
	if maxChars := l.Stats().ContextLimit * 2; len(text) > maxChars && maxChars > 0 {
		text = "…(earliest part omitted)…\n" + text[len(text)-maxChars:]
	}
	l.mu.Lock()
	prov := l.prov
	l.mu.Unlock()
	req := provider.Request{
		Messages: []provider.Message{
			{Role: provider.RoleSystem, Content: strings.TrimSpace(branding.Current().CompactPrompt)},
			{Role: provider.RoleUser, Content: "Summarize this conversation:\n\n" + text},
		},
		Model:     l.cfg.Model,
		MaxTokens: 2048,
	}
	resp, err := prov.Complete(ctx, req, nil)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.Message.Content) == "" {
		return "", fmt.Errorf("empty summary")
	}
	l.recordUsageNoContext(resp.Usage)
	return resp.Message.Content, nil
}

// recordUsageNoContext adds billing usage without touching the context-fill
// measurement (the summary call has a different prompt).
func (l *Loop) recordUsageNoContext(u provider.Usage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage = l.usage.Add(u)
}

// estimateTokens approximates token count as total characters / 4. This is a
// pre-flight heuristic; authoritative usage comes from provider responses.
func estimateTokens(msgs []provider.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
		for _, tc := range m.ToolCalls {
			total += len(tc.Name) + len(tc.Arguments)
		}
		total += 16 // per-message overhead
	}
	return total / 4
}

// firstLines returns at most n lines of s, for compact summaries.
func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + "\n…"
}
