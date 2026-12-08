package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"sutracoder/internal/branding"
)

// denylistPatterns are command substrings/regexes that always require human
// confirmation, even in autonomous mode. Matched case-sensitively against the
// whole command line.
var denylistPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(^|[;&|(]\s*)sudo\b`),
	regexp.MustCompile(`\brm\s+(-[a-zA-Z]*\s+)*(/|~|\$HOME)(\s|$|/\*)`),
	regexp.MustCompile(`\brm\s+-[a-zA-Z]*r[a-zA-Z]*f|\brm\s+-[a-zA-Z]*f[a-zA-Z]*r|\brm\s+(-\S+\s+)*--recursive`),
	regexp.MustCompile(`\bmkfs(\.\w+)?\b`),
	regexp.MustCompile(`\bgit\s+push\s+.*(--force|-f\b|--force-with-lease)`),
	regexp.MustCompile(`\bgit\s+(reset\s+--hard|clean\s+-[a-zA-Z]*f)`),
	regexp.MustCompile(`(^|[;&|]\s*)(shutdown|reboot|poweroff|halt)\b`),
	regexp.MustCompile(`\bdd\s+.*of=/dev/`),
	regexp.MustCompile(`:\(\)\s*\{.*\};\s*:`), // fork bomb
	regexp.MustCompile(`\bchmod\s+(-R\s+)?777\s+/`),
	regexp.MustCompile(`>\s*/dev/(sd|nvme|hd)`),
	regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*(sudo\s+)?(sh|bash|zsh)\b`),
}

// DenylistHit reports whether a shell command matches a dangerous pattern
// (built in, or added by brand.yaml tools.shell_confirm_patterns) and
// therefore needs explicit confirmation.
func DenylistHit(command string) bool {
	for _, re := range denylistPatterns {
		if re.MatchString(command) {
			return true
		}
	}
	for _, re := range branding.Current().Tools.ConfirmRegexps() {
		if re.MatchString(command) {
			return true
		}
	}
	return false
}

// cappedBuffer is a concurrency-safe writer that keeps the head and tail of
// the output once maxBytes is exceeded, so a chatty command cannot exhaust
// memory while the final lines (usually the error) survive.
type cappedBuffer struct {
	mu      sync.Mutex
	head    bytes.Buffer
	tail    []byte
	max     int
	dropped int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	headCap := c.max * 2 / 3
	if room := headCap - c.head.Len(); room > 0 {
		k := min(room, len(p))
		c.head.Write(p[:k])
		p = p[k:]
	}
	if len(p) == 0 {
		return n, nil
	}
	tailCap := c.max - headCap
	c.tail = append(c.tail, p...)
	if over := len(c.tail) - tailCap; over > 0 {
		c.dropped += over
		c.tail = append(c.tail[:0], c.tail[over:]...)
	}
	return n, nil
}

// String returns the captured output and whether anything was dropped.
func (c *cappedBuffer) String() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dropped == 0 {
		return c.head.String() + string(c.tail), false
	}
	return fmt.Sprintf("%s\n…[truncated %d bytes]…\n%s", c.head.String(), c.dropped, c.tail), true
}

// RunShell executes command in dir with the engine's interpreter and bounds,
// returning combined output and the exit code. Shared by execute_shell and
// the TUI's !command passthrough.
func (e *Engine) RunShell(ctx context.Context, command string, timeout time.Duration) Result {
	if timeout <= 0 {
		timeout = e.ShellTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell := e.Shell
	if shell == "" {
		shell = "sh"
	}
	cmd := exec.CommandContext(cctx, shell, "-c", command)
	cmd.Dir = e.Root
	cmd.Env = append(os.Environ(),
		"PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0", "TERM=dumb", "NO_COLOR=1",
		"DEBIAN_FRONTEND=noninteractive")
	setProcessGroup(cmd)
	// After the context fires, give pipes a moment to drain, then give up on
	// grandchildren that inherited them.
	cmd.WaitDelay = 2 * time.Second
	out := &cappedBuffer{max: max(e.MaxOutputBytes, 4096)}
	cmd.Stdout = out
	cmd.Stderr = out
	runErr := cmd.Run()

	text, truncated := out.String()
	rc := 0
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			rc = ee.ExitCode()
		} else {
			rc = -1
		}
	}
	switch {
	case ctx.Err() != nil:
		rc = -1
		return Result{Status: StatusInterrupted, Stdout: text, Truncated: truncated, ReturnCode: &rc}
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return Result{Status: StatusFailure, Stdout: text, Truncated: truncated, ReturnCode: &rc,
			ToolError: fmt.Sprintf("command timed out after %s", timeout),
			Stderr:    fmt.Sprintf("command timed out after %s (raise timeout_sec, or run long jobs in the background with output to a file)", timeout)}
	case runErr != nil && rc == -1:
		return Result{Status: StatusFailure, Stdout: text, Truncated: truncated, ReturnCode: &rc,
			ToolError: runErr.Error(), Stderr: runErr.Error()}
	case runErr != nil:
		return Result{Status: StatusFailure, Stdout: text, Truncated: truncated, ReturnCode: &rc,
			ToolError: fmt.Sprintf("exit code %d", rc)}
	}
	if text == "" {
		text = "(no output)"
	}
	return Result{Status: StatusSuccess, Stdout: text, Truncated: truncated, ReturnCode: &rc}
}

// shellTool implements execute_shell(command, timeout_sec?) — runs a command
// in the workspace root under a bounded, cancellable context.
type shellTool struct{ e *Engine }

func (t *shellTool) Name() string { return "execute_shell" }
func (t *shellTool) Description() string {
	return "Run a non-interactive shell command in the workspace root and return combined stdout/stderr and the exit code. Use for builds, tests, git, and package managers. Bounded by a timeout; no stdin."
}
func (t *shellTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":     map[string]any{"type": "string", "description": "The shell command to run"},
			"timeout_sec": map[string]any{"type": "integer", "description": "Optional timeout in seconds (max 1800); default is the configured shell timeout"},
		},
		"required": []string{"command"},
	}
}

// maxShellTimeout bounds model-requested timeouts.
const maxShellTimeout = 30 * time.Minute

func (t *shellTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Command    string `json:"command"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	if strings.TrimSpace(a.Command) == "" {
		return failf("empty command", "command must not be empty")
	}
	timeout := t.e.ShellTimeout
	if a.TimeoutSec > 0 {
		timeout = min(time.Duration(a.TimeoutSec)*time.Second, maxShellTimeout)
	}
	return t.e.RunShell(ctx, a.Command, timeout)
}
