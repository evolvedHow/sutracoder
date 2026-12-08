package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// readTool implements read_file(path, start_line?, end_line?) — line-ranged
// reads with a default window so large files cannot blow the context window.
type readTool struct{ e *Engine }

func (t *readTool) Name() string { return "read_file" }
func (t *readTool) Description() string {
	return "Read a text file with line numbers, optionally by 1-based inclusive line range (default: first 2000 lines). Reports the total line count so you can page."
}
func (t *readTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":       map[string]any{"type": "string", "description": "File path relative to the workspace root"},
			"start_line": map[string]any{"type": "integer", "description": "1-based start line (inclusive); default 1"},
			"end_line":   map[string]any{"type": "integer", "description": "1-based end line (inclusive); default start+1999"},
		},
		"required": []string{"path"},
	}
}

func (t *readTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	abs, err := t.e.resolvePath(a.Path)
	if err != nil {
		return fail(err.Error())
	}
	st, err := os.Stat(abs)
	if err != nil {
		return fail(err.Error())
	}
	if st.IsDir() {
		return failf("is a directory", "%s is a directory; use ls_recursive or glob", a.Path)
	}
	f, err := os.Open(abs)
	if err != nil {
		return fail(err.Error())
	}
	defer func() { _ = f.Close() }()

	br := bufio.NewReaderSize(f, 64*1024)
	if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
		return failf("binary file", "%s looks binary (%d bytes); not displayed", a.Path, st.Size())
	}
	if a.StartLine <= 0 {
		a.StartLine = 1
	}
	if a.EndLine <= 0 {
		a.EndLine = a.StartLine + limits().ReadDefaultLines - 1
	}
	if a.EndLine < a.StartLine {
		return failf("invalid range", "end_line %d is before start_line %d", a.EndLine, a.StartLine)
	}

	// Stream line by line: only the requested window is held in memory, and
	// output stops once the byte cap is reached.
	var b strings.Builder
	limit := t.e.MaxOutputBytes
	lineNo, total, nextLine := 0, 0, 0
	clipped := false
	for {
		line, err := br.ReadString('\n')
		if line == "" && err != nil {
			break
		}
		lineNo++
		total = lineNo
		if lineNo >= a.StartLine && lineNo <= a.EndLine && !clipped {
			line = strings.TrimRight(line, "\r\n")
			if len(line) > 2000 {
				line = firstN(line, 2000)
			}
			if limit > 0 && b.Len()+len(line)+8 > limit {
				clipped = true
				nextLine = lineNo
				if b.Len() == 0 {
					// A single oversized line: show what fits.
					fmt.Fprintf(&b, "%6d\t%s\n", lineNo, firstN(line, max(limit-16, 64)))
					nextLine = lineNo + 1
				}
			} else {
				fmt.Fprintf(&b, "%6d\t%s\n", lineNo, line)
			}
		}
		if err == io.EOF {
			break
		}
		if lineNo%4096 == 0 && ctx.Err() != nil {
			return Result{Status: StatusInterrupted}
		}
	}
	if total == 0 {
		return Result{Status: StatusSuccess, Stdout: "(empty file)"}
	}
	if a.StartLine > total {
		return failf("start_line beyond EOF", "start_line %d beyond EOF (%d lines)", a.StartLine, total)
	}
	shownEnd := min(a.EndLine, total)
	switch {
	case clipped:
		fmt.Fprintf(&b, "[output truncated at the size cap; file has %d lines — continue with start_line=%d]\n", total, nextLine)
	case shownEnd < total || a.StartLine > 1:
		fmt.Fprintf(&b, "[lines %d-%d of %d]\n", a.StartLine, shownEnd, total)
	}
	return Result{Status: StatusSuccess, Stdout: b.String(), Truncated: clipped}
}

// writeTool implements write_file(path, content) — creates or overwrites a
// file atomically, creating parent directories as needed.
type writeTool struct{ e *Engine }

func (t *writeTool) Name() string { return "write_file" }
func (t *writeTool) Description() string {
	return "Create or overwrite a file with the given full content. Creates parent directories as needed. Prefer edit_file for changes to existing files."
}
func (t *writeTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "File path relative to the workspace root"},
			"content": map[string]any{"type": "string", "description": "Full file content to write"},
		},
		"required": []string{"path", "content"},
	}
}

func (t *writeTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	abs, err := t.e.resolvePath(a.Path)
	if err != nil {
		return fail(err.Error())
	}
	if st, err := os.Stat(abs); err == nil && st.IsDir() {
		return failf("is a directory", "%s is a directory", a.Path)
	}
	old, existed := readIfExists(abs)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return fail(err.Error())
	}
	t.e.recordOriginal(abs)
	if err := atomicWrite(abs, []byte(a.Content)); err != nil {
		return fail(err.Error())
	}
	verb := "created"
	if existed {
		verb = "overwrote"
	}
	lines := strings.Count(a.Content, "\n")
	if a.Content != "" && !strings.HasSuffix(a.Content, "\n") {
		lines++
	}
	return Result{
		Status: StatusSuccess,
		Stdout: fmt.Sprintf("%s %s (%d lines, %d bytes)", verb, t.e.relPath(abs), lines, len(a.Content)),
		Diff:   diffPreview(old, a.Content),
	}
}

// editTool implements edit_file(path, search_block, replace_block,
// replace_all?) — precise, race-aware replacement. It never blind-writes.
type editTool struct{ e *Engine }

func (t *editTool) Name() string { return "edit_file" }
func (t *editTool) Description() string {
	return "Replace an exact search_block with replace_block in a file. The search block must match exactly once (including whitespace) unless replace_all is true. Read the file first."
}
func (t *editTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":          map[string]any{"type": "string", "description": "File path relative to the workspace root"},
			"search_block":  map[string]any{"type": "string", "description": "Exact text to find (must be unique in the file unless replace_all)"},
			"replace_block": map[string]any{"type": "string", "description": "Replacement text"},
			"replace_all":   map[string]any{"type": "boolean", "description": "Replace every occurrence (default false)"},
		},
		"required": []string{"path", "search_block", "replace_block"},
	}
}

func (t *editTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Path         string `json:"path"`
		SearchBlock  string `json:"search_block"`
		ReplaceBlock string `json:"replace_block"`
		ReplaceAll   bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	abs, err := t.e.resolvePath(a.Path)
	if err != nil {
		return fail(err.Error())
	}
	if a.SearchBlock == "" {
		return failf("empty search_block", "search_block must not be empty; use write_file to create files")
	}
	if a.SearchBlock == a.ReplaceBlock {
		return failf("no-op edit", "search_block and replace_block are identical")
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return fail(err.Error())
	}
	content := string(data)
	search, replace := a.SearchBlock, a.ReplaceBlock
	// Models usually emit LF; tolerate CRLF files transparently.
	if strings.Contains(content, "\r\n") && !strings.Contains(search, "\r\n") {
		search = strings.ReplaceAll(search, "\n", "\r\n")
		replace = strings.ReplaceAll(replace, "\n", "\r\n")
	}
	count := strings.Count(content, search)
	if count == 0 {
		return failf("search_block not found", "search_block not found in %s%s; re-read the file and copy the exact text", a.Path, nearMissHint(content, a.SearchBlock))
	}
	if count > 1 && !a.ReplaceAll {
		return failf("ambiguous search_block",
			"search_block appears %d times in %s; add surrounding lines to make it unique, or set replace_all", count, a.Path)
	}
	n := 1
	if a.ReplaceAll {
		n = -1
	}
	updated := strings.Replace(content, search, replace, n)
	t.e.recordOriginal(abs)
	if err := atomicWrite(abs, []byte(updated)); err != nil {
		return fail(err.Error())
	}
	reps := 1
	if a.ReplaceAll {
		reps = count
	}
	return Result{
		Status: StatusSuccess,
		Stdout: fmt.Sprintf("edited %s (%d replacement%s)", t.e.relPath(abs), reps, plural(reps)),
		Diff:   diffPreview(a.SearchBlock, a.ReplaceBlock),
	}
}

// nearMissHint explains the most common reason an exact match fails.
func nearMissHint(content, search string) string {
	norm := func(s string) string {
		lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
		for i, l := range lines {
			lines[i] = strings.TrimSpace(l)
		}
		return strings.Join(lines, "\n")
	}
	if strings.Contains(norm(content), norm(search)) {
		return " (a match exists if indentation/whitespace is ignored — copy the exact indentation)"
	}
	first := strings.TrimSpace(strings.SplitN(search, "\n", 2)[0])
	if first != "" {
		for i, l := range strings.Split(content, "\n") {
			if strings.Contains(l, first) {
				return fmt.Sprintf(" (its first line appears at line %d; the following lines differ)", i+1)
			}
		}
	}
	return ""
}

// readIfExists returns a file's content and whether it existed.
func readIfExists(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// diffPreview renders a compact -/+ preview of a change for the transcript.
// It trims the common prefix/suffix lines and caps the output.
func diffPreview(oldText, newText string) string {
	const maxLines = 40
	ol := strings.Split(strings.TrimSuffix(oldText, "\n"), "\n")
	nl := strings.Split(strings.TrimSuffix(newText, "\n"), "\n")
	if oldText == "" {
		ol = nil
	}
	p := 0
	for p < len(ol) && p < len(nl) && ol[p] == nl[p] {
		p++
	}
	s := 0
	for s < len(ol)-p && s < len(nl)-p && ol[len(ol)-1-s] == nl[len(nl)-1-s] {
		s++
	}
	var b strings.Builder
	n := 0
	emit := func(prefix, line string) {
		if n == maxLines {
			b.WriteString("  …\n")
		}
		n++
		if n <= maxLines {
			b.WriteString(prefix + firstN(line, 200) + "\n")
		}
	}
	for _, l := range ol[p : len(ol)-s] {
		emit("- ", l)
	}
	for _, l := range nl[p : len(nl)-s] {
		emit("+ ", l)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// atomicWrite writes via a temp file in the same directory then renames, so a
// concurrent reader never observes a partially-written file. The original
// file mode is preserved when the file already exists.
func atomicWrite(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, tempPrefix()+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// plural returns "s" for counts other than one.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
