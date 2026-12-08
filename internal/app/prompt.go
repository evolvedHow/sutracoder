package app

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"sutracoder/internal/branding"
	"sutracoder/internal/config"
	"sutracoder/internal/skills"
)

// InstructionFile is one discovered instruction source.
type InstructionFile struct {
	// Path is the absolute file path.
	Path string
	// Content is the (possibly clipped) file content.
	Content string
}

// discoverInstructions returns instruction files for root: the brand's
// global instruction file (e.g. ~/.config/sutracoder/AGENTS.md), then the
// brand's instruction file names (AGENTS.md, CLAUDE.md) from the nearest
// enclosing git root down to the workspace (so nearer files win by coming
// last), then any configured extra files.
func discoverInstructions(root string, extra []string) []InstructionFile {
	ins := branding.Current().Instructions
	var out []InstructionFile
	seen := map[string]bool{}
	total := 0
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		b, err := os.ReadFile(path)
		if err != nil || len(strings.TrimSpace(string(b))) == 0 {
			return
		}
		seen[path] = true
		content := string(b)
		if ins.MaxFileBytes > 0 && len(content) > ins.MaxFileBytes {
			content = content[:ins.MaxFileBytes] + "\n…[truncated]"
		}
		if ins.MaxTotalBytes > 0 && total+len(content) > ins.MaxTotalBytes {
			return
		}
		total += len(content)
		out = append(out, InstructionFile{Path: path, Content: content})
	}

	if g := config.GlobalDir(); g != "" && ins.GlobalFile != "" {
		add(filepath.Join(g, ins.GlobalFile))
	}
	for _, dir := range projectDirs(root) {
		for _, n := range ins.FileNames {
			p := filepath.Join(dir, n)
			if _, err := os.Stat(p); err == nil {
				add(p)
				break
			}
		}
	}
	home, _ := os.UserHomeDir()
	for _, p := range extra {
		if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		add(p)
	}
	return out
}

// projectDirs lists directories from the nearest enclosing git root (or the
// workspace itself when not in a repo) down to root, root-first. Stopping at
// the nearest repo keeps unrelated parent rule packs (e.g. a home-directory
// repo) out of the prompt; add those via the instructions config instead.
func projectDirs(root string) []string {
	var chain []string
	for dir := root; ; dir = filepath.Dir(dir) {
		chain = append(chain, dir)
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
				chain[i], chain[j] = chain[j], chain[i]
			}
			return chain
		}
		if parent := filepath.Dir(dir); parent == dir {
			return []string{root}
		}
	}
}

// systemPrompt assembles the base prompt, environment facts, and project
// instructions for a new or resumed session.
func (a *App) systemPrompt() string {
	a.mu.Lock()
	base := a.opts.SystemPrompt
	root := a.engine.Root
	extra := a.cfg.Instructions
	model := a.cfg.Model
	shell := a.cfg.Shell
	a.mu.Unlock()

	var b strings.Builder
	b.WriteString(strings.TrimSpace(base))
	b.WriteString("\n\n## Environment\n")
	fmt.Fprintf(&b, "- Workspace root: %s\n", root)
	fmt.Fprintf(&b, "- Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "- Shell for execute_shell: %s\n", filepath.Base(shell))
	fmt.Fprintf(&b, "- Today: %s\n", time.Now().Format("2006-01-02"))
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		b.WriteString("- The workspace is a git repository.\n")
	}
	if model != "" {
		fmt.Fprintf(&b, "- Model: %s\n", model)
	}
	if sec := skills.PromptSection(skills.Discover(root)); sec != "" {
		b.WriteString("\n")
		b.WriteString(sec)
	}
	files := discoverInstructions(root, extra)
	if len(files) > 0 {
		b.WriteString("\n## Project instructions\nThe user's instruction files follow. Obey them; later (more specific) files take precedence over earlier ones.\n")
		for _, f := range files {
			fmt.Fprintf(&b, "\n<instructions path=%q>\n%s\n</instructions>\n", f.Path, strings.TrimSpace(f.Content))
		}
	}
	return b.String()
}

// mentionRe matches @path tokens (not emails: must start the text or follow
// whitespace).
var mentionRe = regexp.MustCompile(`(^|\s)@([\w./~\-]+[\w/])`)

// expandMentions appends the content of @file (or a listing of @dir) for
// every mention that resolves inside the workspace. Unresolvable mentions
// are left untouched.
func (a *App) expandMentions(text string) string {
	matches := mentionRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return text
	}
	root := a.Workspace()
	var blocks []string
	seen := map[string]bool{}
	for _, m := range matches {
		rel := m[2]
		if seen[rel] {
			continue
		}
		seen[rel] = true
		abs := rel
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, rel)
		}
		if r, err := filepath.Rel(root, abs); err != nil || strings.HasPrefix(r, "..") {
			continue
		}
		st, err := os.Stat(abs)
		if err != nil {
			continue
		}
		if st.IsDir() {
			entries, err := os.ReadDir(abs)
			if err != nil {
				continue
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				n := e.Name()
				if e.IsDir() {
					n += "/"
				}
				names = append(names, n)
			}
			sort.Strings(names)
			blocks = append(blocks, fmt.Sprintf("<directory path=%q>\n%s\n</directory>", rel, strings.Join(names, "\n")))
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		content := string(data)
		if strings.IndexByte(content[:min(len(content), 8000)], 0) >= 0 {
			continue // binary
		}
		if maxMention := branding.Current().Instructions.MaxMentionBytes; maxMention > 0 && len(content) > maxMention {
			content = content[:maxMention] + "\n…[truncated; use read_file for the rest]"
		}
		blocks = append(blocks, fmt.Sprintf("<file path=%q>\n%s\n</file>", rel, content))
	}
	if len(blocks) == 0 {
		return text
	}
	return text + "\n\n" + strings.Join(blocks, "\n\n")
}

// CompleteMention returns workspace paths starting with prefix (for @
// completion in the input). Results are capped and directories end in "/".
func (a *App) CompleteMention(prefix string) []string {
	root := a.Workspace()
	dir, base := filepath.Split(prefix)
	entries, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(n), strings.ToLower(base)) {
			continue
		}
		if e.IsDir() {
			n += "/"
		}
		out = append(out, dir+n)
		if len(out) >= 50 {
			break
		}
	}
	return out
}
