// Package tools implements Sutracoder's tool engine — the "hands" the LLM
// drives to explore, edit, and execute within a workspace. Every tool returns
// a structured Result carrying the SUCCESS/FAILURE status and stdout/stderr/
// returncode the downstream self-improvement engine ingests (see spec §3E).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// Tool execution status values (the interaction-emission contract).
const (
	StatusSuccess     = "SUCCESS"
	StatusFailure     = "FAILURE"
	StatusInterrupted = "INTERRUPTED"
)

// PlanItem is one entry in the agent's live checklist.
type PlanItem struct {
	// Text is the human-readable step description.
	Text string `json:"text"`
	// Status is one of pending, in_progress, done, failed.
	Status string `json:"status"`
}

// Result is the structured outcome of a single tool execution. It doubles as
// the observation fed back to the LLM and the record appended to the JSONL
// interaction log.
type Result struct {
	// Status is SUCCESS, FAILURE, or INTERRUPTED.
	Status string
	// Stdout is the tool's standard output (truncated per MaxOutputBytes).
	Stdout string
	// Stderr carries error detail on failure, or the truncation marker.
	Stderr string
	// ReturnCode is set for process-executing tools (execute_shell).
	ReturnCode *int
	// DurationMS is wall-clock execution time.
	DurationMS int64
	// Truncated reports whether output was clipped by the size cap.
	Truncated bool
	// Tool is the tool name (filled by the Engine).
	Tool string
	// Args is the raw JSON arguments (filled by the Engine).
	Args json.RawMessage
	// ToolError is the recoverable error text on FAILURE (empty on success).
	ToolError string
	// Diff is a compact unified-style preview of a file change (edit/write),
	// for display only; it is not sent to the model.
	Diff string
}

// fail builds a FAILURE result whose model-facing detail is msg.
func fail(msg string) Result {
	return Result{Status: StatusFailure, ToolError: msg, Stderr: msg}
}

// failf builds a FAILURE result with a short error class and detailed stderr.
func failf(class, format string, args ...any) Result {
	return Result{Status: StatusFailure, ToolError: class, Stderr: fmt.Sprintf(format, args...)}
}

// Observation renders the Result as the text block fed back to the LLM. It
// always leads with the status so the model can self-correct on failure.
func (r Result) Observation() string {
	var b strings.Builder
	fmt.Fprintf(&b, "status: %s", r.Status)
	if r.ReturnCode != nil {
		fmt.Fprintf(&b, " (exit %d)", *r.ReturnCode)
	}
	b.WriteString("\n")
	if r.Stdout != "" {
		b.WriteString(r.Stdout)
		if !strings.HasSuffix(r.Stdout, "\n") {
			b.WriteString("\n")
		}
	}
	if r.Stderr != "" {
		b.WriteString("stderr:\n")
		b.WriteString(r.Stderr)
		if !strings.HasSuffix(r.Stderr, "\n") {
			b.WriteString("\n")
		}
	}
	if r.Truncated {
		b.WriteString("[output truncated — narrow the query or page with line ranges]\n")
	}
	return b.String()
}

// Tool is a single callable capability exposed to the LLM.
type Tool interface {
	// Name is the function-calling name (e.g. "read_file").
	Name() string
	// Description is the model-facing purpose statement.
	Description() string
	// JSONSchema returns the argument schema for function calling.
	JSONSchema() map[string]any
	// Execute runs the tool against the given raw JSON arguments.
	Execute(ctx context.Context, args json.RawMessage) Result
}

// readOnlyTools never mutate the workspace, so the loop may run several of
// them concurrently and they never need approval.
var readOnlyTools = map[string]bool{
	"read_file": true, "grep_search": true, "ls_recursive": true, "glob": true,
	"load_skill": true,
}

// IsReadOnly reports whether a tool is side-effect free.
func IsReadOnly(name string) bool { return readOnlyTools[name] }

// Approver is consulted before restricted tools run. It returns true to allow
// the call and must return false promptly when ctx is cancelled. A nil
// Approver denies everything restricted (safe default for headless use).
type Approver func(ctx context.Context, call Call) bool

// Call describes a pending tool invocation for approval prompts.
type Call struct {
	// Tool is the tool name.
	Tool string
	// Args is the raw JSON arguments.
	Args json.RawMessage
	// Summary is a one-line human-readable description for the prompt.
	Summary string
	// Dangerous marks denylist hits: these always prompt and can never be
	// allowed for the whole session.
	Dangerous bool
}

// Engine holds tool configuration (workspace root, limits) and the shared,
// thread-safe mutable state (plan, completion, undo checkpoints).
type Engine struct {
	// Root is the workspace root; all path arguments are confined here.
	Root string
	// MaxOutputBytes caps every tool's stdout+stderr.
	MaxOutputBytes int
	// ShellTimeout bounds execute_shell.
	ShellTimeout time.Duration
	// Shell is the interpreter used for execute_shell ("bash" or "sh").
	Shell string
	// Supervised forces approval for shell/edit/write even in autonomous use.
	Supervised bool
	// Approver gates restricted calls; nil denies them.
	Approver Approver

	mu          sync.Mutex
	plan        []PlanItem
	completed   bool
	summary     string
	tools       map[string]Tool
	order       []string
	checkpoints []checkpoint
}

// checkpoint records the original bytes of every file first touched since it
// was opened (nil = the file did not exist), for /undo.
type checkpoint struct {
	label string
	files map[string][]byte
	order []string
}

// NewEngine builds the Engine with the full default toolset registered and
// returns it. Root may be empty (tools resolve against the process CWD).
func NewEngine(root string) *Engine {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err == nil {
		root = abs
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	e := &Engine{
		Root:           root,
		MaxOutputBytes: 30 * 1024,
		ShellTimeout:   120 * time.Second,
		Shell:          "sh",
		tools:          map[string]Tool{},
	}
	e.register(&lsTool{e})
	e.register(&globTool{e})
	e.register(&grepTool{e})
	e.register(&readTool{e})
	e.register(&writeTool{e})
	e.register(&editTool{e})
	e.register(&shellTool{e})
	e.register(&planTool{e})
	e.register(&completeTool{e})
	return e
}

// Register adds (or replaces) a tool after the defaults, e.g. load_skill.
func (e *Engine) Register(t Tool) { e.register(t) }

func (e *Engine) register(t Tool) {
	if _, dup := e.tools[t.Name()]; !dup {
		e.order = append(e.order, t.Name())
	}
	e.tools[t.Name()] = t
}

// Tool returns the named tool, or nil.
func (e *Engine) Tool(name string) Tool { return e.tools[name] }

// Names returns tool names in registration order.
func (e *Engine) Names() []string {
	out := make([]string, len(e.order))
	copy(out, e.order)
	return out
}

// SetRoot changes the workspace root (idle only).
func (e *Engine) SetRoot(root string) error {
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	st, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", abs)
	}
	e.mu.Lock()
	e.Root = abs
	e.checkpoints = nil
	e.mu.Unlock()
	return nil
}

// Run looks up the named tool and executes it, filling Result metadata and
// enforcing the approval gate for restricted calls. A missing tool or a
// panicking tool yields a FAILURE result (recoverable — the LLM is told).
func (e *Engine) Run(ctx context.Context, name string, args json.RawMessage) (res Result) {
	t := e.tools[name]
	if t == nil {
		return Result{
			Status:    StatusFailure,
			Tool:      name,
			Args:      args,
			ToolError: fmt.Sprintf("unknown tool %q", name),
			Stderr:    fmt.Sprintf("unknown tool %q; available: %s", name, strings.Join(e.Names(), ", ")),
		}
	}
	if gated, dangerous := e.needsApproval(name, args); gated {
		call := Call{Tool: name, Args: args, Summary: summarizeCall(name, args), Dangerous: dangerous}
		if e.Approver == nil || !e.Approver(ctx, call) {
			msg := "execution declined by user"
			if ctx.Err() != nil {
				return Result{Status: StatusInterrupted, Tool: name, Args: args, Stderr: "interrupted before approval"}
			}
			return Result{Status: StatusFailure, Tool: name, Args: args, ToolError: "user declined execution",
				Stderr: msg + "; choose a different approach or ask the user"}
		}
	}
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			res = Result{Status: StatusFailure, ToolError: "tool panicked",
				Stderr: fmt.Sprintf("internal error in %s: %v\n%s", name, r, firstN(string(debug.Stack()), 1500))}
		}
		res.DurationMS = time.Since(start).Milliseconds()
		res.Tool = name
		res.Args = args
		if res.Status == StatusInterrupted && res.Stderr == "" {
			res.Stderr = "interrupted by user"
		}
	}()
	return t.Execute(ctx, args)
}

// needsApproval reports whether a call must be gated, and whether it is a
// dangerous (denylisted) command that may never be session-allowed.
func (e *Engine) needsApproval(name string, args json.RawMessage) (gated, dangerous bool) {
	switch name {
	case "execute_shell":
		var a struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(args, &a)
		if DenylistHit(a.Command) {
			return true, true
		}
		return e.Supervised, false
	case "edit_file", "write_file":
		return e.Supervised, false
	default:
		return false, false
	}
}

// Plan returns a copy of the current checklist.
func (e *Engine) Plan() []PlanItem {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]PlanItem, len(e.plan))
	copy(out, e.plan)
	return out
}

// SetPlan replaces the checklist (invoked by update_plan).
func (e *Engine) SetPlan(items []PlanItem) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.plan = items
}

// Completed reports whether complete_goal has fired during the current run.
func (e *Engine) Completed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.completed
}

// CompletionSummary returns the goal summary from complete_goal.
func (e *Engine) CompletionSummary() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.summary
}

// BeginRun clears the per-run completion flag so a follow-up message after
// complete_goal actually runs (the plan is kept for continuity).
func (e *Engine) BeginRun() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.completed = false
	e.summary = ""
}

// ResetSession clears session state (plan and completion). Undo
// checkpoints survive so /undo still works after /new; they are bounded and
// cleared only when the workspace changes.
func (e *Engine) ResetSession() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.plan = nil
	e.completed = false
	e.summary = ""
}

// Checkpoint opens a new undo point labelled with the user's input. File
// edits made afterwards are reverted together by Undo.
func (e *Engine) Checkpoint(label string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checkpoints = append(e.checkpoints, checkpoint{label: label, files: map[string][]byte{}})
	if len(e.checkpoints) > limits().MaxCheckpoints {
		e.checkpoints = e.checkpoints[len(e.checkpoints)-limits().MaxCheckpoints:]
	}
}

// recordOriginal snapshots abs into the newest checkpoint before its first
// modification in that checkpoint.
func (e *Engine) recordOriginal(abs string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.checkpoints) == 0 {
		return
	}
	cp := &e.checkpoints[len(e.checkpoints)-1]
	if _, seen := cp.files[abs]; seen {
		return
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		data = nil // did not exist (or unreadable): undo deletes it
	}
	cp.files[abs] = data
	cp.order = append(cp.order, abs)
}

// Undo reverts the newest checkpoint that changed files, returning the label
// and the workspace-relative paths restored. Changes made by shell commands
// are not tracked.
func (e *Engine) Undo() (string, []string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(e.checkpoints) > 0 {
		cp := e.checkpoints[len(e.checkpoints)-1]
		e.checkpoints = e.checkpoints[:len(e.checkpoints)-1]
		if len(cp.order) == 0 {
			continue
		}
		var restored []string
		var errs []error
		for i := len(cp.order) - 1; i >= 0; i-- {
			abs := cp.order[i]
			orig := cp.files[abs]
			var err error
			if orig == nil {
				err = os.Remove(abs)
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			} else {
				err = atomicWrite(abs, orig)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			rel, _ := filepath.Rel(e.Root, abs)
			restored = append(restored, rel)
		}
		return cp.label, restored, errors.Join(errs...)
	}
	return "", nil, fmt.Errorf("nothing to undo (only edit_file/write_file changes are tracked)")
}

// summarizeCall renders a one-line human-readable description of a tool
// invocation for the approval prompt.
func summarizeCall(name string, args json.RawMessage) string {
	var a struct {
		Command string `json:"command"`
		Path    string `json:"path"`
	}
	_ = json.Unmarshal(args, &a)
	switch name {
	case "execute_shell":
		return "run shell: " + a.Command
	case "edit_file":
		return "edit file: " + a.Path
	case "write_file":
		return "write file: " + a.Path
	default:
		return name + " " + firstN(string(args), 120)
	}
}

// truncate clips s to maxBytes, returning the clipped text and whether the
// head+tail marker was applied. It keeps a head and tail so paging agents
// retain orientation, and never splits a UTF-8 sequence.
func truncate(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	head := runeFloor(s, maxBytes*2/3)
	tailStart := runeCeil(s, len(s)-(maxBytes-head))
	var b strings.Builder
	b.Grow(maxBytes + 64)
	b.WriteString(s[:head])
	fmt.Fprintf(&b, "\n…[truncated %d bytes]…\n", tailStart-head)
	b.WriteString(s[tailStart:])
	return b.String(), true
}

// runeFloor moves i back to a UTF-8 boundary.
func runeFloor(s string, i int) int {
	for i > 0 && i < len(s) && s[i]&0xC0 == 0x80 {
		i--
	}
	return i
}

// runeCeil moves i forward to a UTF-8 boundary.
func runeCeil(s string, i int) int {
	for i < len(s) && i > 0 && s[i]&0xC0 == 0x80 {
		i++
	}
	return i
}

// firstN returns at most n bytes of s with an ellipsis when clipped.
func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:runeFloor(s, n)] + "…"
}

// resolvePath confines p to the workspace root: relative paths join the root,
// and any escape (via .., an absolute path outside, or a symlink pointing
// outside) is rejected. It returns the absolute confined path.
func (e *Engine) resolvePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.HasPrefix(p, "~") {
		return "", fmt.Errorf("path %q: ~ is not expanded; use a workspace-relative path", p)
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(e.Root, p)
	}
	if !within(e.Root, abs) {
		return "", fmt.Errorf("path %q escapes workspace root %s", p, e.Root)
	}
	// Resolve symlinks on the longest existing prefix so a link inside the
	// workspace cannot redirect writes outside it.
	existing := abs
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	if real, err := filepath.EvalSymlinks(existing); err == nil && !within(e.Root, real) {
		return "", fmt.Errorf("path %q resolves outside workspace root via a symlink", p)
	}
	return abs, nil
}

// within reports whether path is root or below it.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// relPath renders abs relative to the root for compact output.
func (e *Engine) relPath(abs string) string {
	if rel, err := filepath.Rel(e.Root, abs); err == nil {
		return rel
	}
	return abs
}
