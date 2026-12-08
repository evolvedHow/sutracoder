// Package skills implements Agent Skills: folders holding a SKILL.md whose
// YAML frontmatter names the skill and says when to use it. Skill names and
// descriptions are listed in the system prompt; the model pulls a skill's
// full instructions (and any resource files beside it) on demand with the
// load_skill tool, so unused skills cost only their one-line description.
//
// Skills are discovered from the brand's skills settings (brand.yaml):
// project folders first, then global folders, then the brand's bundled
// skills/ (a runtime brand folder before the embedded one). The first skill
// of a given name wins.
package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"sutracoder/internal/branding"
	"sutracoder/internal/tools"
)

// FileName is the skill entry point inside a skill folder.
const FileName = "SKILL.md"

// ToolName is the function-calling name of the skill loader.
const ToolName = "load_skill"

// maxResources caps the resource files listed for one skill.
const maxResources = 50

// Skill is one discovered skill.
type Skill struct {
	// Name is the skill's identifier (frontmatter name, else folder name).
	Name string
	// Description says what the skill does and when to use it.
	Description string
	// Source is where the skill was found (folder path or "embedded/…").
	Source string

	fsys fs.FS // rooted at the skill folder
}

// frontmatter is the YAML header of a SKILL.md.
type frontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

// source is one folder whose subfolders are skills.
type source struct {
	fsys  fs.FS
	label string
}

// Discover returns the skills offered for a workspace root, sorted by name.
// It returns nil when the brand disables skills.
func Discover(root string) []Skill {
	b := branding.Current()
	cfg := b.Skills
	if !cfg.Enabled {
		return nil
	}
	var sources []source
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			sources = append(sources, source{fsys: os.DirFS(dir), label: dir})
		}
	}
	for _, d := range cfg.ProjectDirs {
		addDir(branding.ExpandDir(d, root))
	}
	for _, d := range cfg.GlobalDirs {
		addDir(branding.ExpandDir(d, ""))
	}
	if cfg.Bundled {
		for _, l := range b.Layers() {
			if sub, err := fs.Sub(l.FS, "skills"); err == nil {
				sources = append(sources, source{fsys: sub, label: path.Join(l.Label, "skills")})
			}
		}
	}

	seen := map[string]bool{}
	var out []Skill
	for _, src := range sources {
		entries, err := fs.ReadDir(src.fsys, ".")
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub, err := fs.Sub(src.fsys, e.Name())
			if err != nil {
				continue
			}
			s, ok := parse(sub, e.Name())
			if !ok || seen[s.Name] || !cfg.Offered(s.Name) {
				continue
			}
			seen[s.Name] = true
			s.Source = path.Join(filepath.ToSlash(src.label), e.Name())
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// parse reads a skill folder's SKILL.md header.
func parse(fsys fs.FS, dirName string) (Skill, bool) {
	data, err := fs.ReadFile(fsys, FileName)
	if err != nil {
		return Skill{}, false
	}
	fm, body := splitFrontmatter(string(data))
	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = dirName
	}
	desc := strings.Join(strings.Fields(fm.Description), " ")
	if desc == "" {
		desc = firstLine(body)
	}
	if desc == "" {
		return Skill{}, false
	}
	return Skill{Name: strings.ToLower(name), Description: desc, fsys: fsys}, true
}

// splitFrontmatter separates a leading --- YAML block from the body. A
// malformed header is treated as absent.
func splitFrontmatter(s string) (frontmatter, string) {
	var fm frontmatter
	if !strings.HasPrefix(s, "---") {
		return fm, s
	}
	rest := s[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fm, s
	}
	if yaml.Unmarshal([]byte(rest[:end]), &fm) != nil {
		return frontmatter{}, s
	}
	body := rest[end+4:]
	if nl := strings.IndexByte(body, '\n'); nl >= 0 {
		body = body[nl+1:]
	} else {
		body = ""
	}
	return fm, body
}

// firstLine returns the first non-heading, non-empty line of s.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			return l
		}
	}
	return ""
}

// Body returns the skill's instructions (SKILL.md without its header),
// clipped to the brand's max_bytes.
func (s Skill) Body() (string, error) {
	data, err := fs.ReadFile(s.fsys, FileName)
	if err != nil {
		return "", err
	}
	_, body := splitFrontmatter(string(data))
	return clip(strings.TrimSpace(body)), nil
}

// Resources lists the other files in the skill folder (slash paths).
func (s Skill) Resources() []string {
	var out []string
	_ = fs.WalkDir(s.fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == FileName {
			return nil
		}
		if len(out) >= maxResources {
			return fs.SkipAll
		}
		out = append(out, p)
		return nil
	})
	return out
}

// ReadResource returns one resource file, confined to the skill folder.
func (s Skill) ReadResource(rel string) (string, error) {
	rel = path.Clean(strings.TrimPrefix(filepath.ToSlash(rel), "./"))
	if !fs.ValidPath(rel) {
		return "", fmt.Errorf("invalid resource path %q (must stay inside the skill)", rel)
	}
	data, err := fs.ReadFile(s.fsys, rel)
	if err != nil {
		return "", err
	}
	return clip(string(data)), nil
}

// clip truncates text to the brand's skills.max_bytes.
func clip(s string) string {
	limit := branding.Current().Skills.MaxBytes
	if limit > 0 && len(s) > limit {
		return s[:limit] + "\n…[truncated]"
	}
	return s
}

// Find returns the skill named name (case-insensitive).
func Find(list []Skill, name string) (Skill, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, s := range list {
		if s.Name == name {
			return s, true
		}
	}
	return Skill{}, false
}

// PromptSection renders the system-prompt block that advertises skills, or
// "" when there are none.
func PromptSection(list []Skill) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(branding.Current().SkillsPrompt))
	b.WriteString("\n\n<available_skills>\n")
	for _, s := range list {
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Description)
	}
	b.WriteString("</available_skills>\n")
	return b.String()
}

// Render formats a loaded skill for the model: instructions plus a list of
// resource files it may load next.
func Render(s Skill) (string, error) {
	body, err := s.Body()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<skill name=%q>\n%s\n</skill>\n", s.Name, body)
	if res := s.Resources(); len(res) > 0 {
		fmt.Fprintf(&b, "\nResource files (load with %s name=%q file=<path>):\n", ToolName, s.Name)
		for _, r := range res {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	return b.String(), nil
}

// Tool is the load_skill tool. List supplies the currently offered skills
// (it is called on every use, so workspace changes are picked up).
type Tool struct {
	// List returns the offered skills.
	List func() []Skill
}

// Name implements tools.Tool.
func (t *Tool) Name() string { return ToolName }

// Description implements tools.Tool.
func (t *Tool) Description() string {
	return "Load a skill's full instructions by name (see the available skills in the system prompt), or one of its resource files with file."
}

// JSONSchema implements tools.Tool.
func (t *Tool) JSONSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "The skill name"},
			"file": map[string]any{"type": "string", "description": "Optional resource file inside the skill folder"},
		},
		"required": []string{"name"},
	}
}

// Execute implements tools.Tool.
func (t *Tool) Execute(_ context.Context, args json.RawMessage) tools.Result {
	var a struct {
		Name string `json:"name"`
		File string `json:"file"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return tools.Result{Status: tools.StatusFailure, ToolError: "invalid arguments", Stderr: err.Error()}
	}
	var list []Skill
	if t.List != nil {
		list = t.List()
	}
	s, ok := Find(list, a.Name)
	if !ok {
		names := make([]string, 0, len(list))
		for _, x := range list {
			names = append(names, x.Name)
		}
		msg := fmt.Sprintf("unknown skill %q; available: %s", a.Name, strings.Join(names, ", "))
		return tools.Result{Status: tools.StatusFailure, ToolError: "unknown skill", Stderr: msg}
	}
	var (
		out string
		err error
	)
	if strings.TrimSpace(a.File) != "" {
		out, err = s.ReadResource(a.File)
	} else {
		out, err = Render(s)
	}
	if err != nil {
		return tools.Result{Status: tools.StatusFailure, ToolError: "read failed", Stderr: err.Error()}
	}
	return tools.Result{Status: tools.StatusSuccess, Stdout: out}
}
