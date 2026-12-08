package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReadReversedRangeIsFailureNotPanic(t *testing.T) {
	e := newTestEngine(t)
	_ = os.WriteFile(filepath.Join(e.Root, "a.txt"), []byte("1\n2\n3\n4\n5\n"), 0o644)
	res := mustRun(t, e, "read_file", map[string]any{"path": "a.txt", "start_line": 4, "end_line": 2})
	if res.Status != StatusFailure || !strings.Contains(res.Stderr, "before start_line") {
		t.Fatalf("expected range failure, got %+v", res)
	}
}

func TestReadReportsPagingAndBinary(t *testing.T) {
	e := newTestEngine(t)
	_ = os.WriteFile(filepath.Join(e.Root, "a.txt"), []byte("1\n2\n3\n4\n5\n"), 0o644)
	res := mustRun(t, e, "read_file", map[string]any{"path": "a.txt", "start_line": 2, "end_line": 3})
	if !strings.Contains(res.Stdout, "[lines 2-3 of 5]") {
		t.Fatalf("missing paging footer: %q", res.Stdout)
	}
	_ = os.WriteFile(filepath.Join(e.Root, "b.bin"), []byte{0x7f, 'E', 0, 1, 2}, 0o644)
	res = mustRun(t, e, "read_file", map[string]any{"path": "b.bin"})
	if res.Status != StatusFailure || res.ToolError != "binary file" {
		t.Fatalf("expected binary refusal, got %+v", res)
	}
}

func TestGlobDoubleStarNewestFirst(t *testing.T) {
	e := newTestEngine(t)
	_ = os.MkdirAll(filepath.Join(e.Root, "a", "b"), 0o755)
	_ = os.MkdirAll(filepath.Join(e.Root, "node_modules", "x"), 0o755)
	_ = os.WriteFile(filepath.Join(e.Root, "a", "old.go"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(e.Root, "a", "b", "new.go"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(e.Root, "node_modules", "x", "skip.go"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(e.Root, "readme.md"), nil, 0o644)
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(e.Root, "a", "old.go"), past, past)

	res := mustRun(t, e, "glob", map[string]any{"pattern": "**/*.go"})
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) != 2 || lines[0] != filepath.Join("a", "b", "new.go") || lines[1] != filepath.Join("a", "old.go") {
		t.Fatalf("glob ** = %q", res.Stdout)
	}
	res = mustRun(t, e, "glob", map[string]any{"pattern": "*.{md,txt}"})
	if strings.TrimSpace(res.Stdout) != "readme.md" {
		t.Fatalf("glob braces = %q", res.Stdout)
	}
}

func TestUndoRestoresEditsAndRemovesCreatedFiles(t *testing.T) {
	e := newTestEngine(t)
	p := filepath.Join(e.Root, "keep.txt")
	_ = os.WriteFile(p, []byte("original\n"), 0o644)
	e.Checkpoint("change things")
	mustRun(t, e, "edit_file", map[string]any{"path": "keep.txt", "search_block": "original", "replace_block": "changed"})
	mustRun(t, e, "edit_file", map[string]any{"path": "keep.txt", "search_block": "changed", "replace_block": "changed twice"})
	mustRun(t, e, "write_file", map[string]any{"path": "new/file.txt", "content": "x"})

	label, restored, err := e.Undo()
	if err != nil || label != "change things" || len(restored) != 2 {
		t.Fatalf("undo = %q %v %v", label, restored, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "original\n" {
		t.Fatalf("keep.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(e.Root, "new", "file.txt")); !os.IsNotExist(err) {
		t.Fatalf("created file should be removed, stat err = %v", err)
	}
	if _, _, err := e.Undo(); err == nil {
		t.Fatal("second undo should report nothing to undo")
	}
}

func TestEditReplaceAllAndNearMissHint(t *testing.T) {
	e := newTestEngine(t)
	_ = os.WriteFile(filepath.Join(e.Root, "f.go"), []byte("\tx := 1\n\tx := 1\n"), 0o644)
	res := mustRun(t, e, "edit_file", map[string]any{"path": "f.go", "search_block": "x := 1", "replace_block": "y := 2", "replace_all": true})
	if res.Status != StatusSuccess || !strings.Contains(res.Stdout, "2 replacements") {
		t.Fatalf("replace_all: %+v", res)
	}
	res = mustRun(t, e, "edit_file", map[string]any{"path": "f.go", "search_block": "y := 2\ny := 2", "replace_block": "z"})
	if res.Status != StatusFailure || !strings.Contains(res.Stderr, "whitespace") {
		t.Fatalf("expected whitespace near-miss hint, got %+v", res)
	}
}

func TestSymlinkEscapeRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	e := newTestEngine(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(e.Root, "link")); err != nil {
		t.Skip(err)
	}
	res := mustRun(t, e, "write_file", map[string]any{"path": "link/pwned.txt", "content": "x"})
	if res.Status != StatusFailure || !strings.Contains(res.Stderr, "symlink") {
		t.Fatalf("expected symlink escape rejection, got %+v", res)
	}
}

func TestShellTimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are unix-only")
	}
	e := newTestEngine(t)
	start := time.Now()
	// The backgrounded sleep inherits stdout; without a group kill Run would
	// block until it exits.
	res := mustRun(t, e, "execute_shell", map[string]any{"command": "sleep 30 & sleep 30", "timeout_sec": 1})
	if res.Status != StatusFailure || !strings.Contains(res.Stderr, "timed out") {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if el := time.Since(start); el > 8*time.Second {
		t.Fatalf("timeout took %s; child processes were not killed", el)
	}
}

func TestShellOutputIsCappedInMemory(t *testing.T) {
	e := newTestEngine(t)
	e.MaxOutputBytes = 4096
	res := mustRun(t, e, "execute_shell", map[string]any{"command": "seq 1 200000; echo TAIL_MARKER"})
	if !res.Truncated || len(res.Stdout) > 8192 || !strings.Contains(res.Stdout, "TAIL_MARKER") {
		t.Fatalf("expected capped output keeping the tail, len=%d truncated=%v", len(res.Stdout), res.Truncated)
	}
}

func TestApproverSeesContextCancellation(t *testing.T) {
	e := newTestEngine(t)
	e.Supervised = true
	ctx, cancel := context.WithCancel(context.Background())
	e.Approver = func(ctx context.Context, _ Call) bool {
		cancel()
		<-ctx.Done()
		return false
	}
	res := e.Run(ctx, "write_file", []byte(`{"path":"x","content":"y"}`))
	if res.Status != StatusInterrupted {
		t.Fatalf("expected interrupted, got %+v", res)
	}
}
