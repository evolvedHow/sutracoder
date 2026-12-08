package skills

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sutracoder/internal/tools"
)

// writeSkill creates root/<rel>/<name>/SKILL.md with body and extra files.
func writeSkill(t *testing.T, dir, body string, extra map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, content := range extra {
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDiscoverAndLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeSkill(t, filepath.Join(root, ".sutracoder", "skills", "deploy"),
		"---\nname: deploy\ndescription: Ship the app to staging.\n---\n# Deploy\nRun make deploy.\n",
		map[string]string{"scripts/check.sh": "echo ok"})
	// A project skill shadows the bundled code-review skill.
	writeSkill(t, filepath.Join(root, ".claude", "skills", "code-review"),
		"---\ndescription: Project-specific review.\n---\nReview it our way.\n", nil)
	// No description and no body text: not a usable skill.
	writeSkill(t, filepath.Join(root, ".sutracoder", "skills", "empty"), "---\nname: empty\n---\n# Title only\n", nil)

	list := Discover(root)
	var names []string
	for _, s := range list {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "code-review,deploy" {
		t.Fatalf("skills = %v", names)
	}
	cr, _ := Find(list, "code-review")
	if cr.Description != "Project-specific review." {
		t.Errorf("project skill should shadow the bundled one: %+v", cr)
	}

	sec := PromptSection(list)
	if !strings.Contains(sec, "- deploy: Ship the app to staging.") || !strings.Contains(sec, "load_skill") {
		t.Errorf("prompt section = %q", sec)
	}

	tool := &Tool{List: func() []Skill { return list }}
	run := func(args map[string]string) tools.Result {
		raw, _ := json.Marshal(args)
		return tool.Execute(context.Background(), raw)
	}
	res := run(map[string]string{"name": "deploy"})
	if res.Status != tools.StatusSuccess || !strings.Contains(res.Stdout, "Run make deploy.") || !strings.Contains(res.Stdout, "scripts/check.sh") {
		t.Fatalf("load = %+v", res)
	}
	if strings.Contains(res.Stdout, "description:") {
		t.Error("frontmatter leaked into the skill body")
	}
	if res := run(map[string]string{"name": "deploy", "file": "scripts/check.sh"}); res.Stdout != "echo ok" {
		t.Fatalf("resource = %+v", res)
	}
	if res := run(map[string]string{"name": "deploy", "file": "../../etc/passwd"}); res.Status != tools.StatusFailure {
		t.Fatal("resource path escaped the skill folder")
	}
	if res := run(map[string]string{"name": "nope"}); res.Status != tools.StatusFailure || !strings.Contains(res.Stderr, "deploy") {
		t.Fatalf("unknown skill = %+v", res)
	}
}

func TestBundledSkill(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	list := Discover(t.TempDir())
	s, ok := Find(list, "code-review")
	if !ok || !strings.HasPrefix(s.Source, "embedded/") {
		t.Fatalf("bundled skill missing: %+v", list)
	}
	if body, err := s.Body(); err != nil || !strings.Contains(body, "git diff") {
		t.Fatalf("body = %q, %v", body, err)
	}
}
