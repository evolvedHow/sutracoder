package app

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sutracoder/internal/branding"
)

// commandSource is one place markdown commands are read from.
type commandSource struct {
	// fsys is rooted at the commands folder.
	fsys fs.FS
	// label is the folder shown as the command's source.
	label string
}

// commandSources lists custom-command folders from brand.yaml, project first
// so project commands shadow global ones, then the brand's bundled commands
// (a runtime brand folder before the embedded one). The opencode and Claude
// Code locations are in the default list, so existing command libraries
// work unchanged.
func commandSources(root string) []commandSource {
	b := branding.Current()
	var out []commandSource
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		out = append(out, commandSource{fsys: os.DirFS(dir), label: dir})
	}
	for _, d := range b.Commands.ProjectDirs {
		addDir(branding.ExpandDir(d, root))
	}
	for _, d := range b.Commands.GlobalDirs {
		addDir(branding.ExpandDir(d, ""))
	}
	if b.Commands.Bundled {
		for _, l := range b.Layers() {
			if sub, err := fs.Sub(l.FS, "commands"); err == nil {
				out = append(out, commandSource{fsys: sub, label: path.Join(l.Label, "commands")})
			}
		}
	}
	return out
}

// loadCustomCommands reads *.md command files. A file at sub/name.md becomes
// /sub:name. Optional YAML-ish frontmatter supplies `description:`.
func loadCustomCommands(sources []commandSource) []*Command {
	var out []*Command
	seen := map[string]bool{}
	for _, src := range sources {
		var files []string
		_ = fs.WalkDir(src.fsys, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
		for _, rel := range files {
			name := strings.TrimSuffix(rel, ".md")
			name = strings.ToLower(strings.ReplaceAll(name, "/", ":"))
			if seen[name] {
				continue
			}
			data, err := fs.ReadFile(src.fsys, rel)
			if err != nil {
				continue
			}
			desc, body := parseFrontmatter(string(data))
			if strings.TrimSpace(body) == "" {
				continue
			}
			if desc == "" {
				desc = firstLine(strings.TrimSpace(body), 60)
			}
			seen[name] = true
			args := ""
			if strings.Contains(body, "$ARGUMENTS") || argRe.MatchString(body) {
				args = "[args]"
			}
			out = append(out, &Command{Name: name, Desc: desc, Args: args, Template: body, Source: path.Join(filepath.ToSlash(src.label), rel)})
		}
	}
	return out
}

// parseFrontmatter splits a leading --- block and extracts description.
func parseFrontmatter(s string) (desc, body string) {
	if !strings.HasPrefix(s, "---") {
		return "", s
	}
	rest := s[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", s
	}
	for _, line := range strings.Split(rest[:end], "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "description" {
			desc = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	body = rest[end+4:]
	return desc, strings.TrimLeft(body, "\r\n")
}

var argRe = regexp.MustCompile(`\$([1-9])`)

// expandTemplate substitutes $ARGUMENTS and positional $1…$9. When the
// template uses no placeholders, arguments are appended.
func expandTemplate(tmpl, raw string, args []string) string {
	used := strings.Contains(tmpl, "$ARGUMENTS") || argRe.MatchString(tmpl)
	out := strings.ReplaceAll(tmpl, "$ARGUMENTS", raw)
	out = argRe.ReplaceAllStringFunc(out, func(m string) string {
		i := int(m[1] - '1')
		if i < len(args) {
			return args[i]
		}
		return ""
	})
	if !used && strings.TrimSpace(raw) != "" {
		out = strings.TrimRight(out, "\n") + "\n\n" + raw
	}
	return strings.TrimSpace(out)
}
