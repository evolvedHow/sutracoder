package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// lsTool implements ls_recursive(path) — a depth-limited tree view that prunes
// vendor directories.
type lsTool struct{ e *Engine }

func (t *lsTool) Name() string { return "ls_recursive" }
func (t *lsTool) Description() string {
	return "Show a depth-limited directory tree, pruning vendor directories like node_modules and .git."
}
func (t *lsTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string", "description": "Directory to list; default the workspace root"},
			"depth": map[string]any{"type": "integer", "description": "Max depth to descend; default 4"},
		},
	}
}

func (t *lsTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Path  string `json:"path"`
		Depth int    `json:"depth"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	root := t.e.Root
	if a.Path != "" {
		abs, err := t.e.resolvePath(a.Path)
		if err != nil {
			return Result{Status: StatusFailure, ToolError: err.Error(), Stderr: err.Error()}
		}
		root = abs
	}
	if a.Depth <= 0 {
		a.Depth = 4
	}
	var b strings.Builder
	count := 0
	var walk func(dir, prefix string, depth int)
	walk = func(dir, prefix string, depth int) {
		if depth > a.Depth || count >= limits().LsMaxEntries {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir() != entries[j].IsDir() {
				return entries[i].IsDir()
			}
			return entries[i].Name() < entries[j].Name()
		})
		for i, ent := range entries {
			if count >= limits().LsMaxEntries {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if ent.IsDir() && skipDir(ent.Name()) {
				continue
			}
			last := i == len(entries)-1
			branch := "├── "
			nextPrefix := prefix + "│   "
			if last {
				branch = "└── "
				nextPrefix = prefix + "    "
			}
			if ent.IsDir() {
				fmt.Fprintf(&b, "%s%s%s/\n", prefix, branch, ent.Name())
				count++
				walk(filepath.Join(dir, ent.Name()), nextPrefix, depth+1)
			} else {
				fmt.Fprintf(&b, "%s%s%s\n", prefix, branch, ent.Name())
				count++
			}
		}
	}
	walk(root, "", 1)
	if count >= limits().LsMaxEntries {
		fmt.Fprintf(&b, "…[truncated at %d entries]\n", limits().LsMaxEntries)
	}
	s, tr := truncate(b.String(), t.e.MaxOutputBytes)
	return Result{Status: StatusSuccess, Stdout: s, Truncated: tr}
}

// globTool implements glob(pattern, path?) — find files by name pattern with
// ** support, newest first, pruning vendor directories.
type globTool struct{ e *Engine }

func (t *globTool) Name() string { return "glob" }
func (t *globTool) Description() string {
	return "Find files by glob pattern (supports **, e.g. \"**/*.go\" or \"src/**/test_*.py\"). Returns workspace-relative paths, most recently modified first."
}
func (t *globTool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "Glob pattern relative to path"},
			"path":    map[string]any{"type": "string", "description": "Directory to search; default the workspace root"},
		},
		"required": []string{"pattern"},
	}
}

func (t *globTool) Execute(ctx context.Context, args json.RawMessage) Result {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return failf("invalid arguments", "invalid arguments: %v", err)
	}
	if strings.TrimSpace(a.Pattern) == "" {
		return fail("pattern must not be empty")
	}
	root := t.e.Root
	if a.Path != "" {
		abs, err := t.e.resolvePath(a.Path)
		if err != nil {
			return fail(err.Error())
		}
		root = abs
	}
	re, err := globToRegexp(a.Pattern)
	if err != nil {
		return failf("invalid pattern", "invalid pattern: %v", err)
	}
	// A pattern without a slash matches the base name at any depth, as
	// models usually intend ("*.go" means all Go files).
	baseOnly := !strings.Contains(a.Pattern, "/")
	type hit struct {
		rel string
		mod int64
	}
	var hits []hit
	more := false
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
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
		rel, _ := filepath.Rel(root, path)
		subject := filepath.ToSlash(rel)
		if baseOnly {
			subject = d.Name()
		}
		if !re.MatchString(subject) {
			return nil
		}
		if len(hits) >= limits().GlobMaxResults*4 {
			more = true
			return filepath.SkipAll
		}
		var mod int64
		if info, err := d.Info(); err == nil {
			mod = info.ModTime().UnixNano()
		}
		hits = append(hits, hit{rel: t.e.relPath(path), mod: mod})
		return nil
	})
	if ctx.Err() != nil {
		return Result{Status: StatusInterrupted}
	}
	if walkErr != nil {
		return fail(walkErr.Error())
	}
	if len(hits) == 0 {
		return Result{Status: StatusSuccess, Stdout: "no files match " + a.Pattern}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].mod > hits[j].mod })
	if len(hits) > limits().GlobMaxResults {
		hits = hits[:limits().GlobMaxResults]
		more = true
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.rel)
		b.WriteByte('\n')
	}
	if more {
		fmt.Fprintf(&b, "[more than %d matches; refine the pattern]\n", limits().GlobMaxResults)
	}
	s, tr := truncate(b.String(), t.e.MaxOutputBytes)
	return Result{Status: StatusSuccess, Stdout: s, Truncated: tr || more}
}

// globToRegexp converts a glob with **, *, ?, [..] and {a,b} into an
// anchored regular expression over slash-separated paths.
func globToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	inClass := false
	braces := 0
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if inClass {
			if c == ']' {
				inClass = false
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			inClass = true
			b.WriteByte('[')
		case '{':
			braces++
			b.WriteString("(?:")
		case '}':
			if braces > 0 {
				braces--
				b.WriteString(")")
			} else {
				b.WriteString(`\}`)
			}
		case ',':
			if braces > 0 {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
