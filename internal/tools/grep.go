package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"sutracoder/internal/branding"
)

// grepTool implements grep_search(query, path?, glob?, ignore_case?) with a
// three-tier fallback: ripgrep → grep → a pure-Go walk so the tool degrades
// gracefully when neither external binary is present. Paths in the output are
// workspace-relative to save tokens.
type grepTool struct{ e *Engine }

func (t *grepTool) Name() string { return "grep_search" }
func (t *grepTool) Description() string {
	return "Search file contents for a regular expression. Returns path:line:text matches (workspace-relative), capped at 200 lines. Respects .gitignore when ripgrep is available."
}
func (t *grepTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":       map[string]any{"type": "string", "description": "Regular expression to search for"},
			"path":        map[string]any{"type": "string", "description": "Directory or file to search; default the workspace root"},
			"glob":        map[string]any{"type": "string", "description": "Optional filename glob filter, e.g. *.go"},
			"ignore_case": map[string]any{"type": "boolean", "description": "Case-insensitive match"},
		},
		"required": []string{"query"},
	}
}

// binaryOnce caches external-binary discovery (LookPath walks $PATH).
var (
	binaryOnce sync.Once
	hasRg      bool
	hasGrep    bool
)

func detectBinaries() {
	binaryOnce.Do(func() {
		_, err := exec.LookPath("rg")
		hasRg = err == nil
		_, err = exec.LookPath("grep")
		hasGrep = err == nil
	})
}

type grepArgs struct {
	Path       string `json:"path"`
	Query      string `json:"query"`
	Glob       string `json:"glob"`
	IgnoreCase bool   `json:"ignore_case"`
}

func (t *grepTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a grepArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	if a.Query == "" {
		return failf("empty query", "query must not be empty")
	}
	target := "."
	if a.Path != "" {
		abs, err := t.e.resolvePath(a.Path)
		if err != nil {
			return fail(err.Error())
		}
		target = t.e.relPath(abs)
	}
	detectBinaries()
	if hasRg {
		if out, ok := t.external(ctx, "rg", t.rgArgs(a, target)); ok {
			return out
		}
	}
	if hasGrep {
		if out, ok := t.external(ctx, "grep", t.grepArgs(a, target)); ok {
			return out
		}
	}
	return t.pureGo(ctx, filepath.Join(t.e.Root, target), a)
}

func (t *grepTool) rgArgs(a grepArgs, target string) []string {
	argv := []string{"--no-heading", "--line-number", "--color", "never", "--max-columns=300", "--max-columns-preview", "--max-count=50"}
	if a.IgnoreCase {
		argv = append(argv, "-i")
	}
	if a.Glob != "" {
		argv = append(argv, "--glob", a.Glob)
	}
	return append(argv, "-e", a.Query, "--", target)
}

func (t *grepTool) grepArgs(a grepArgs, target string) []string {
	argv := []string{"-rnIE", "--color=never", "-m", "50"}
	for _, d := range limits().SkipDirs {
		argv = append(argv, "--exclude-dir="+d)
	}
	if a.IgnoreCase {
		argv = append(argv, "-i")
	}
	if a.Glob != "" {
		argv = append(argv, "--include", a.Glob)
	}
	return append(argv, "-e", a.Query, "--", target)
}

// external runs rg/grep in the workspace root. ok=false means "try the next
// tier" (unexpected failure); exit 1 is "no matches"; exit 2 with a regex
// error is reported to the model.
func (t *grepTool) external(ctx context.Context, bin string, argv []string) (Result, bool) {
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = t.e.Root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return Result{Status: StatusInterrupted}, true
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			switch {
			case ee.ExitCode() == 1:
				return Result{Status: StatusSuccess, Stdout: "no matches"}, true
			case len(out) > 0:
				// Partial results (e.g. unreadable files) are still useful.
			case strings.Contains(stderr.String(), "regex"):
				return failf("invalid regex", "%s", strings.TrimSpace(stderr.String())), true
			default:
				return Result{}, false
			}
		} else {
			return Result{}, false
		}
	}
	return t.finish(string(out)), true
}

// finish caps the result to the grep_max_results limit and the byte budget.
func (t *grepTool) finish(out string) Result {
	lines := strings.SplitAfter(out, "\n")
	more := false
	if len(lines) > limits().GrepMaxResults+1 {
		lines = lines[:limits().GrepMaxResults]
		more = true
	}
	s := strings.TrimPrefix(strings.Join(lines, ""), "./")
	s = strings.ReplaceAll(s, "\n./", "\n")
	if more {
		s += fmt.Sprintf("[more than %d matching lines; narrow the query, path, or glob]\n", limits().GrepMaxResults)
	}
	s, tr := truncate(s, t.e.MaxOutputBytes)
	return Result{Status: StatusSuccess, Stdout: s, Truncated: tr || more}
}

func (t *grepTool) pureGo(ctx context.Context, root string, a grepArgs) Result {
	q := a.Query
	if a.IgnoreCase {
		q = "(?i)" + q
	}
	re, err := regexp.Compile(q)
	if err != nil {
		return failf("invalid regex", "%v", err)
	}
	var b strings.Builder
	matches := 0
	errStop := errors.New("stop")
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if path != root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if a.Glob != "" {
			if ok, _ := filepath.Match(a.Glob, d.Name()); !ok {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		f, oerr := os.Open(path)
		if oerr != nil {
			return nil
		}
		defer func() { _ = f.Close() }()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if strings.IndexByte(line, 0) >= 0 {
				return nil // binary
			}
			if re.MatchString(line) {
				fmt.Fprintf(&b, "%s:%d:%s\n", t.e.relPath(path), lineNo, firstN(line, 300))
				matches++
				if matches > limits().GrepMaxResults {
					return errStop
				}
			}
		}
		return nil
	})
	if ctx.Err() != nil {
		return Result{Status: StatusInterrupted}
	}
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return fail(walkErr.Error())
	}
	if matches == 0 {
		return Result{Status: StatusSuccess, Stdout: "no matches"}
	}
	return t.finish(b.String())
}

// skipDir reports whether a directory name should be pruned from searches
// (brand.yaml tools.skip_dirs).
func skipDir(name string) bool { return branding.Current().Tools.SkipDir(name) }
