package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"sutracoder/internal/branding"
	"sutracoder/internal/config"
	"sutracoder/internal/provider"
	"sutracoder/internal/store"
	"sutracoder/internal/tools"
)

// ErrFatal wraps a loop-stopping error (auth failure, exhausted retries,
// irrecoverable protocol error). Errors of this class halt the loop rather
// than feeding back to the model.
type ErrFatal struct{ Err error }

// Error implements the error interface.
func (e ErrFatal) Error() string { return e.Err.Error() }

// Unwrap exposes the cause for errors.Is/As.
func (e ErrFatal) Unwrap() error { return e.Err }

// ErrLimit reports that a per-run bound (turns or tokens) stopped the run.
// The session stays valid: the next message continues it.
type ErrLimit struct{ Reason string }

// Error implements the error interface.
func (e ErrLimit) Error() string { return e.Reason }

// maxProviderRetries bounds transient-error retries within one turn.
func maxProviderRetries() int {
	if n := branding.Current().Agent.ProviderRetries; n > 0 {
		return n
	}
	return 4
}

// interruptedObservation is the synthetic result recorded for tool calls that
// never ran (run stopped, or complete_goal ended the batch early). Without it
// the next request would carry an assistant tool_call with no result, which
// every provider rejects.
const interruptedObservation = "status: INTERRUPTED\n(the tool did not run: the previous run was stopped before it executed)\n"

// Limits are model-dependent bounds the controller resolves from the catalog
// or server and hands to the loop.
type Limits struct {
	// ContextLimit is the context window in tokens.
	ContextLimit int
	// MaxOutput caps each completion.
	MaxOutput int
	// ReasoningEcho names the field used to send reasoning back ("" = never).
	ReasoningEcho string
}

// Stats is a snapshot of session accounting for the status bar and /cost.
type Stats struct {
	// Turn is the number of provider calls made in this session.
	Turn int
	// Usage is cumulative token usage for the session.
	Usage provider.Usage
	// ContextTokens is the size of the most recent prompt (context fill).
	ContextTokens int
	// ContextLimit is the active context window.
	ContextLimit int
}

// Loop is a single agent session's execution engine.
type Loop struct {
	cfg    config.Config
	prov   provider.Provider
	engine *tools.Engine
	store  *store.Store
	log    *slog.Logger
	sink   Sink

	// mu guards everything the UI polls and the pendingUser queue.
	mu            sync.Mutex
	sessionID     string
	goal          string
	turn          int
	usage         provider.Usage
	contextTokens int
	limits        Limits
	pendingUser   []string

	// messages is owned by the loop goroutine while a run is active; the
	// controller only touches it (Compact, Retry) while idle.
	messages []provider.Message
	// estimateBase is len(messages) when contextTokens was last measured.
	estimateBase int
	// lastFailed marks that the previous tool interaction failed, so the next
	// one is flagged corrected=true for the downstream engine.
	lastFailed bool
	// recentCalls holds signatures of the latest tool calls (doom-loop guard).
	recentCalls []string
	// fabricationNudges counts corrections sent this run for invented
	// <tool_response> text (bounded so a stubborn model cannot loop).
	fabricationNudges int
	// lastReasoning is the chain-of-thought of the current assistant turn.
	lastReasoning string
}

// New builds a Loop. A nil sink or store is tolerated (events dropped / no
// persistence).
func New(cfg config.Config, prov provider.Provider, engine *tools.Engine, st *store.Store, log *slog.Logger, sink Sink) *Loop {
	if sink == nil {
		sink = noopSink
	}
	if log == nil {
		log = slog.Default()
	}
	l := &Loop{cfg: cfg, prov: prov, engine: engine, store: st, log: log, sink: sink}
	l.limits = Limits{ContextLimit: cfg.ContextLimit, MaxOutput: cfg.MaxOutputTokens}
	return l
}

// SessionID returns the current session identifier.
func (l *Loop) SessionID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessionID
}

// Active reports whether a session exists that can be continued.
func (l *Loop) Active() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessionID != "" || len(l.messages) > 0
}

// SetProvider swaps the provider for subsequent turns. Call only while idle.
func (l *Loop) SetProvider(p provider.Provider) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prov = p
}

// SetModel swaps the requested model for subsequent turns. Call only while idle.
func (l *Loop) SetModel(m string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.Model = m
}

// SetLimits installs model-dependent bounds.
func (l *Loop) SetLimits(lim Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits = lim
}

// SetMode toggles the engine's approval gate (autonomous vs supervised).
func (l *Loop) SetMode(mode string) {
	if l.engine != nil {
		l.engine.Supervised = mode == config.ModeSupervised
	}
}

// Goal returns the current session goal.
func (l *Loop) Goal() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.goal
}

// Stats returns a snapshot of session accounting.
func (l *Loop) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Stats{Turn: l.turn, Usage: l.usage, ContextTokens: l.contextTokens, ContextLimit: l.contextLimitLocked()}
}

// TokensUsed returns cumulative prompt+completion tokens.
func (l *Loop) TokensUsed() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usage.PromptTokens + l.usage.CompletionTokens
}

// Turn returns the number of completed provider calls.
func (l *Loop) Turn() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.turn
}

// Inject queues a user message to be inserted at the next turn boundary.
func (l *Loop) Inject(text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pendingUser = append(l.pendingUser, text)
}

// Messages returns a copy of the live conversation (idle only).
func (l *Loop) Messages() []provider.Message {
	return append([]provider.Message(nil), l.messages...)
}

func (l *Loop) contextLimitLocked() int {
	if l.limits.ContextLimit > 0 {
		return l.limits.ContextLimit
	}
	return 32_000
}

// recordUsage folds one response's usage into the session totals.
func (l *Loop) recordUsage(u provider.Usage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage = l.usage.Add(u)
	if u.PromptTokens > 0 {
		l.contextTokens = u.PromptTokens + u.CompletionTokens
		l.estimateBase = len(l.messages)
	}
}

// Start begins a fresh session for goal and runs the loop to completion, a
// hard limit, a fatal error, or context cancellation.
func (l *Loop) Start(ctx context.Context, systemPrompt, goal string) error {
	l.mu.Lock()
	l.goal = goal
	l.turn = 0
	l.usage = provider.Usage{}
	l.contextTokens = 0
	l.pendingUser = nil
	l.mu.Unlock()
	l.lastFailed = false
	l.recentCalls = nil
	l.messages = []provider.Message{
		{Role: provider.RoleSystem, Content: systemPrompt},
		{Role: provider.RoleUser, Content: goal},
	}
	l.engine.ResetSession()

	if l.store != nil {
		id, err := l.store.NewSession(goal)
		if err != nil {
			return fmt.Errorf("create session: %w", err)
		}
		l.mu.Lock()
		l.sessionID = id
		l.mu.Unlock()
		l.persistMessage(l.messages[0], nil)
		l.persistMessage(l.messages[1], nil)
	}
	return l.run(ctx)
}

// Load reloads a session's conversation without running it, replacing the
// stored system prompt with systemPrompt (instructions may have changed).
func (l *Loop) Load(sessionID, systemPrompt string) error {
	if l.store == nil {
		return fmt.Errorf("cannot resume without a store")
	}
	goal, _, _, err := l.store.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("load session %s: %w", sessionID, err)
	}
	turns, err := l.store.ListTurns(sessionID)
	if err != nil {
		return err
	}
	msgs, usage, calls := rebuildMessages(turns)
	if len(msgs) > 0 && msgs[0].Role == provider.RoleSystem && systemPrompt != "" {
		msgs[0].Content = systemPrompt
	}
	l.messages = sanitizeHistory(msgs)
	l.engine.ResetSession()
	l.mu.Lock()
	l.sessionID = sessionID
	l.goal = goal
	l.turn = calls
	l.usage = usage
	l.contextTokens = 0
	l.mu.Unlock()
	return nil
}

// Resume reloads a session's conversation and continues it. When the stored
// conversation ends on a user message it is answered; otherwise the loop
// waits for the next message.
func (l *Loop) Resume(ctx context.Context, sessionID, systemPrompt string) error {
	if err := l.Load(sessionID, systemPrompt); err != nil {
		return err
	}
	if n := len(l.messages); n > 0 && l.messages[n-1].Role == provider.RoleUser {
		return l.run(ctx)
	}
	l.emitState(StateIdle)
	return nil
}

// Continue appends a follow-up user message to the active session and runs the
// loop again. It reuses the existing conversation so multi-turn REPL sessions
// preserve context. It errors if no session has been started or resumed yet.
func (l *Loop) Continue(ctx context.Context, userInput string) error {
	if !l.Active() {
		return fmt.Errorf("no active session to continue; submit a new goal first")
	}
	m := provider.Message{Role: provider.RoleUser, Content: userInput}
	l.messages = append(l.messages, m)
	l.persistMessage(m, nil)
	return l.run(ctx)
}

// Retry drops everything after the most recent user message and runs again.
func (l *Loop) Retry(ctx context.Context) error {
	for i := len(l.messages) - 1; i > 0; i-- {
		if l.messages[i].Role == provider.RoleUser {
			l.messages = l.messages[:i+1]
			return l.run(ctx)
		}
	}
	return fmt.Errorf("nothing to retry")
}

// run is the bounded Plan-Act-Observe-Correct loop for one submitted message.
// Turn and token bounds apply per run, so a long session never locks up.
func (l *Loop) run(ctx context.Context) (runErr error) {
	l.engine.BeginRun()
	l.lastFailed = false
	l.recentCalls = nil
	l.fabricationNudges = 0
	runTurns := 0
	startTokens := l.TokensUsed()

	defer func() {
		status := "idle"
		var lim ErrLimit
		switch {
		case l.engine.Completed():
			status = "completed"
		case runErr == nil:
		case errors.Is(runErr, context.Canceled):
			status = "stopped"
		case errors.As(runErr, &lim):
			status = "idle"
		default:
			status = "error"
		}
		if id := l.SessionID(); l.store != nil && id != "" {
			if status == "completed" {
				_ = l.store.SetSessionSummary(id, l.engine.CompletionSummary())
			}
			_ = l.store.SetSessionStatus(id, status)
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			l.emitState(StateStopped)
			return err
		}
		if l.engine.Completed() {
			l.emit(Event{Kind: EventDone, Text: l.engine.CompletionSummary(), Completed: true})
			l.emitState(StateIdle)
			return nil
		}
		if runTurns >= l.cfg.MaxTurns {
			err := ErrLimit{fmt.Sprintf("max turns (%d) reached for this run — send a message to continue", l.cfg.MaxTurns)}
			l.emit(Event{Kind: EventError, Err: err})
			l.emitState(StateLimitHit)
			return err
		}
		if b := l.cfg.MaxTokensBudget; b > 0 && l.TokensUsed()-startTokens >= b {
			err := ErrLimit{fmt.Sprintf("token budget (%d) exhausted for this run — send a message to continue", b)}
			l.emit(Event{Kind: EventError, Err: err})
			l.emitState(StateLimitHit)
			return err
		}

		l.flushPendingUser()
		if err := l.manageContext(ctx, false); err != nil {
			l.log.Warn("context management degraded", "err", err)
		}

		done, err := l.runProviderTurn(ctx)
		runTurns++
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				l.emitState(StateStopped)
				return ctx.Err()
			}
			var fatal ErrFatal
			if errors.As(err, &fatal) {
				l.emit(Event{Kind: EventError, Err: err, Fatal: true})
				l.emitState(StateError)
				return err
			}
			// Recoverable: report and continue to next turn.
			l.emit(Event{Kind: EventError, Err: err})
			l.log.Warn("recoverable provider error", "err", err)
			continue
		}
		if done {
			l.mu.Lock()
			pending := len(l.pendingUser) > 0
			l.mu.Unlock()
			if pending {
				// The user typed while the model was answering: deliver it.
				continue
			}
			l.emitState(StateIdle)
			return nil
		}
	}
}

// fabricatedMarker starts text in which a model invents a tool result.
const fabricatedMarker = "<tool_response"

// maxFabricationNudges bounds corrections for invented tool results per run.
const maxFabricationNudges = 2

// fabricationNudge tells the model that tool results come from the harness.
const fabricationNudge = "[harness] You wrote a <tool_response> yourself. Tool results come only from the harness, never from you. To act, emit the tool call and stop; the real result will follow."

// runProviderTurn performs one provider call and executes any returned tools.
// It reports done=true when the assistant produced no tool calls (terminal).
func (l *Loop) runProviderTurn(ctx context.Context) (bool, error) {
	l.emitState(StateThinking)
	resp, err := l.completeWithRetry(ctx)
	if err != nil {
		return false, err
	}
	l.mu.Lock()
	l.turn++
	l.mu.Unlock()

	assistant := resp.Message
	assistant.Role = provider.RoleAssistant
	// Small models sometimes write a <tool_response> themselves, inventing
	// the result of a call. Only the harness produces results: drop the
	// invented text (calls made before it are kept) and correct the model.
	fabricated := false
	if i := strings.Index(assistant.Content, fabricatedMarker); i >= 0 {
		assistant.Content = strings.TrimSpace(assistant.Content[:i])
		fabricated = true
	}
	l.messages = append(l.messages, assistant)
	l.recordUsage(resp.Usage)
	l.lastReasoning = assistant.Reasoning
	l.persistAssistant(assistant, resp.Usage)
	l.emit(Event{Kind: EventAssistantText, Text: assistant.Content, Usage: resp.Usage})

	if len(assistant.ToolCalls) == 0 && fabricated && l.fabricationNudges < maxFabricationNudges {
		l.fabricationNudges++
		nudge := provider.Message{Role: provider.RoleUser, Content: fabricationNudge}
		l.messages = append(l.messages, nudge)
		l.persistMessage(nudge, nil)
		l.emit(Event{Kind: EventSystem, Text: "model invented a tool result; asking it to call the tool instead"})
		return false, nil
	}
	if len(assistant.ToolCalls) == 0 {
		text := assistant.Content
		if resp.Truncated() {
			l.emit(Event{Kind: EventError, Err: fmt.Errorf("response hit the output limit (%d tokens) and was cut off", l.maxOutput())})
		}
		if strings.TrimSpace(text) == "" && strings.TrimSpace(assistant.Reasoning) == "" {
			text = "(the model returned an empty response)"
		}
		l.emit(Event{Kind: EventDone, Text: text})
		return true, nil
	}

	results := l.executeTools(ctx, assistant.ToolCalls, resp.Truncated())
	for i, tc := range assistant.ToolCalls {
		res, ran := results[i], true
		if res.Tool == "" {
			// Never executed (complete_goal ended the batch, or cancelled).
			ran = false
			res = tools.Result{Status: tools.StatusInterrupted, Tool: tc.Name, Stderr: "not executed"}
		}
		obs := res.Observation()
		if !ran {
			obs = interruptedObservation
		}
		if ran && res.Status == tools.StatusFailure && tc.Name != "complete_goal" {
			l.lastFailed = true
		}
		obs += l.doomLoopWarning(tc)
		if l.store != nil && l.SessionID() != "" && ran {
			if err := l.store.Emit(l.buildInteraction(tc, res)); err != nil {
				l.log.Warn("emit interaction", "err", err)
			}
		}
		l.appendToolResult(tc, res, obs)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// executeTools runs a batch of tool calls. Read-only batches run in parallel
// (bounded); anything that mutates runs sequentially in order. Results align
// with calls; a zero Result marks a call that never executed.
func (l *Loop) executeTools(ctx context.Context, calls []provider.ToolCall, truncated bool) []tools.Result {
	results := make([]tools.Result, len(calls))
	parallel := len(calls) > 1
	for _, tc := range calls {
		if !tools.IsReadOnly(tc.Name) {
			parallel = false
			break
		}
	}
	if parallel {
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for i, tc := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				results[i] = l.executeTool(ctx, tc, truncated)
			}()
		}
		wg.Wait()
		l.emitPlan()
		return results
	}
	for i, tc := range calls {
		if ctx.Err() != nil || l.engine.Completed() {
			break
		}
		results[i] = l.executeTool(ctx, tc, truncated)
		if tc.Name == "update_plan" {
			l.emitPlan()
		}
	}
	return results
}

// executeTool runs one tool call, wiring the approval gate and emitting
// start/end events. It returns the structured result.
func (l *Loop) executeTool(ctx context.Context, tc provider.ToolCall, truncated bool) tools.Result {
	l.emitState(StateExecuting)
	args := json.RawMessage(tc.Arguments)
	if len(strings.TrimSpace(tc.Arguments)) == 0 {
		args = json.RawMessage(`{}`)
	}
	l.emit(Event{Kind: EventToolStart, ToolID: tc.ID, ToolName: tc.Name, ToolArgs: args})

	var res tools.Result
	if !json.Valid(args) {
		detail := "malformed JSON arguments: " + firstLines(tc.Arguments, 5)
		if truncated {
			detail = "your response was cut off by the output token limit, so the tool arguments are incomplete JSON. " +
				"Split the work into smaller pieces (e.g. several edit_file calls instead of one large write_file)."
		}
		res = tools.Result{Status: tools.StatusFailure, Tool: tc.Name, Args: args, ToolError: "malformed JSON arguments", Stderr: detail}
	} else {
		res = l.engine.Run(ctx, tc.Name, args)
	}
	l.emit(Event{Kind: EventToolEnd, ToolID: tc.ID, ToolName: tc.Name, ToolArgs: args, Result: res})
	return res
}

// doomLoopWarning appends a nudge when the model repeats the identical call
// three times in a row (a common failure mode of smaller local models).
func (l *Loop) doomLoopWarning(tc provider.ToolCall) string {
	sig := tc.Name + "\x00" + tc.Arguments
	l.recentCalls = append(l.recentCalls, sig)
	if len(l.recentCalls) > 3 {
		l.recentCalls = l.recentCalls[len(l.recentCalls)-3:]
	}
	if len(l.recentCalls) == 3 && l.recentCalls[0] == sig && l.recentCalls[1] == sig {
		return "\n[warning: this exact call has now been made 3 times in a row with the same result. Stop repeating it; take a different approach or explain what is blocking you.]\n"
	}
	return ""
}

// maxOutput returns the effective completion cap.
func (l *Loop) maxOutput() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limits.MaxOutput > 0 {
		return l.limits.MaxOutput
	}
	return 8192
}

// completeWithRetry calls the provider, retrying transient errors with
// jittered exponential backoff (honouring Retry-After). Auth and other
// non-transient errors are fatal.
func (l *Loop) completeWithRetry(ctx context.Context) (*provider.Response, error) {
	l.messages = sanitizeHistory(l.messages)
	l.mu.Lock()
	prov := l.prov
	req := provider.Request{
		Messages:      l.messages,
		Tools:         toolSpecs(l.engine),
		Model:         l.cfg.Model,
		Temperature:   l.cfg.Temperature,
		ReasoningEcho: l.limits.ReasoningEcho,
	}
	l.mu.Unlock()
	req.MaxTokens = l.maxOutput()
	if prov == nil {
		return nil, ErrFatal{fmt.Errorf("no provider connected (use /connect)")}
	}

	var lastErr error
	for attempt := 0; attempt < maxProviderRetries(); attempt++ {
		streamed := false
		resp, err := prov.Complete(ctx, req, func(ev provider.Event) error {
			switch ev.Type {
			case provider.EventTextDelta:
				if !streamed {
					streamed = true
					l.emitState(StateStreaming)
				}
				l.emit(Event{Kind: EventStreamDelta, Text: ev.Text})
			case provider.EventReasoningDelta:
				l.emit(Event{Kind: EventReasoningDelta, Text: ev.Text})
			}
			return nil
		})
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var stErr *provider.StatusError
		var wait time.Duration
		switch {
		case errors.As(err, &stErr):
			if stErr.IsAuth() {
				return nil, ErrFatal{fmt.Errorf("%w — check the API key (/auth)", err)}
			}
			if !stErr.IsTransient() {
				return nil, ErrFatal{err}
			}
			wait = stErr.RetryAfter
		case isTransientNet(err):
		default:
			return nil, ErrFatal{err}
		}
		lastErr = err
		if wait == 0 {
			base := time.Duration(1<<attempt) * time.Second
			wait = base + time.Duration(rand.Int64N(int64(base/2)+1))
		}
		l.log.Warn("transient provider error, backing off", "attempt", attempt+1, "backoff", wait, "err", err)
		l.emit(Event{Kind: EventError, Err: fmt.Errorf("%v — retrying in %s", shortErr(err), wait.Round(time.Second))})
		if streamed {
			l.emit(Event{Kind: EventStreamReset})
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, ErrFatal{fmt.Errorf("provider retries exhausted: %w", lastErr)}
}

// buildInteraction assembles the JSONL emission record for one tool call. The
// assistant's chain-of-thought for this turn (when the backend exposed it) is
// attached so the downstream engine can learn from it.
func (l *Loop) buildInteraction(tc provider.ToolCall, res tools.Result) store.Interaction {
	st := l.Stats()
	return store.Interaction{
		SessionID:        l.SessionID(),
		Turn:             st.Turn,
		Timestamp:        time.Now().UTC(),
		Goal:             l.Goal(),
		Tool:             tc.Name,
		Args:             json.RawMessage(tc.Arguments),
		Status:           res.Status,
		Stdout:           res.Stdout,
		Stderr:           res.Stderr,
		ReturnCode:       res.ReturnCode,
		DurationMS:       res.DurationMS,
		Truncated:        res.Truncated,
		ToolError:        res.ToolError,
		Corrected:        l.lastFailed,
		TokensPrompt:     st.Usage.PromptTokens,
		TokensCompletion: st.Usage.CompletionTokens,
		SessionStatus:    "running",
		Reasoning:        l.lastReasoning,
	}
}

// persistMessage writes a non-tool-result message to the store (best-effort).
func (l *Loop) persistMessage(m provider.Message, it *store.Interaction) {
	id := l.SessionID()
	if l.store == nil || id == "" {
		return
	}
	var tcJSON string
	if len(m.ToolCalls) > 0 {
		if b, err := json.Marshal(m.ToolCalls); err == nil {
			tcJSON = string(b)
		}
	}
	if err := l.store.AppendTurn(id, l.Turn(), m.Role, m.Content, tcJSON, m.ToolCallID, m.Name, m.Reasoning, it); err != nil {
		l.log.Warn("persist message", "err", err)
	}
}

// persistAssistant stores an assistant turn with its token usage.
func (l *Loop) persistAssistant(m provider.Message, u provider.Usage) {
	l.persistMessage(m, &store.Interaction{TokensPrompt: u.PromptTokens, TokensCompletion: u.CompletionTokens})
}

// appendToolResult feeds the observation back into the conversation and
// persists it.
func (l *Loop) appendToolResult(tc provider.ToolCall, res tools.Result, obs string) {
	msg := provider.Message{
		Role: provider.RoleTool, Content: obs, ToolCallID: tc.ID, Name: tc.Name,
		IsError: res.Status == tools.StatusFailure,
	}
	l.messages = append(l.messages, msg)
	l.persistMessage(msg, &store.Interaction{
		Status: res.Status, Stdout: res.Stdout, Stderr: res.Stderr,
		ReturnCode: res.ReturnCode, DurationMS: res.DurationMS, Truncated: res.Truncated,
		ToolError: res.ToolError, Corrected: l.lastFailed,
	})
}

// flushPendingUser injects queued user interjections as user messages.
func (l *Loop) flushPendingUser() {
	l.mu.Lock()
	queued := l.pendingUser
	l.pendingUser = nil
	l.mu.Unlock()
	for _, text := range queued {
		m := provider.Message{Role: provider.RoleUser, Content: text}
		l.messages = append(l.messages, m)
		l.persistMessage(m, nil)
	}
}

func (l *Loop) emit(ev Event)     { l.sink(ev) }
func (l *Loop) emitState(s State) { l.sink(Event{Kind: EventState, State: s}) }
func (l *Loop) emitPlan()         { l.sink(Event{Kind: EventPlanUpdated, Plan: l.engine.Plan()}) }

// toolSpecs converts the engine's registered tools into provider specs.
func toolSpecs(e *tools.Engine) []provider.ToolSpec {
	names := e.Names()
	out := make([]provider.ToolSpec, 0, len(names))
	for _, n := range names {
		t := e.Tool(n)
		out = append(out, provider.ToolSpec{Name: t.Name(), Description: t.Description(), JSONSchema: t.JSONSchema()})
	}
	return out
}

// sanitizeHistory repairs a conversation so every provider accepts it: each
// assistant tool call gets exactly one result (synthesizing an INTERRUPTED
// result for calls that never ran), and orphan tool results are dropped.
// Runs are stopped mid-batch routinely (ctrl+s, complete_goal), so this is
// essential for Continue/Resume.
func sanitizeHistory(msgs []provider.Message) []provider.Message {
	out := make([]provider.Message, 0, len(msgs)+2)
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == provider.RoleTool {
			continue // orphan: its assistant call is handled below
		}
		out = append(out, m)
		if m.Role != provider.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		// Gather the tool results that immediately follow this assistant turn.
		results := map[string]provider.Message{}
		j := i + 1
		for ; j < len(msgs) && msgs[j].Role == provider.RoleTool; j++ {
			if _, dup := results[msgs[j].ToolCallID]; !dup {
				results[msgs[j].ToolCallID] = msgs[j]
			}
		}
		for _, tc := range m.ToolCalls {
			if r, ok := results[tc.ID]; ok {
				out = append(out, r)
			} else {
				out = append(out, provider.Message{Role: provider.RoleTool, ToolCallID: tc.ID, Name: tc.Name, Content: interruptedObservation, IsError: true})
			}
		}
		i = j - 1
	}
	return out
}

// rebuildMessages reconstructs provider messages from persisted turns, plus
// the session's usage totals and provider-call count.
func rebuildMessages(turns []store.Turn) ([]provider.Message, provider.Usage, int) {
	var (
		out   []provider.Message
		usage provider.Usage
		calls int
	)
	for _, t := range turns {
		switch t.Role {
		case provider.RoleTool:
			out = append(out, provider.Message{
				Role: provider.RoleTool, Content: t.Content, ToolCallID: t.ToolCallID, Name: t.ToolName,
				IsError: t.Status == tools.StatusFailure,
			})
		default:
			m := provider.Message{Role: t.Role, Content: t.Content, Reasoning: t.Reasoning}
			if t.ToolCalls != "" {
				_ = json.Unmarshal([]byte(t.ToolCalls), &m.ToolCalls)
			}
			if t.Role == provider.RoleAssistant {
				calls++
				usage.PromptTokens += t.PromptTokens
				usage.CompletionTokens += t.CompletionTokens
			}
			out = append(out, m)
		}
	}
	return out, usage, calls
}

// isTransientNet reports whether a non-StatusError is likely transient (a
// network-level failure worth a retry). Classification uses typed errors, not
// substrings, so server messages that merely mention "timeout" fail fast.
func isTransientNet(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, provider.ErrStreamStalled) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe)
}

// shortErr renders an error on one line, clipped for the transcript.
func shortErr(err error) string {
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
