package branding

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedDefault pins the embedded brand to the pre-white-label values,
// so a rebuild without a brand change behaves exactly as before.
func TestEmbeddedDefault(t *testing.T) {
	b, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string][2]string{
		"name":         {b.Identity.Name, "sutracoder"},
		"display_name": {b.Identity.DisplayName, "Sutracoder"},
		"binary":       {b.Identity.Binary, "sutracoder"},
		"env_prefix":   {b.EnvPrefix, "SUTRACODER"},
		"config_dir":   {b.Paths.ConfigDir, "sutracoder"},
		"project_dir":  {b.Paths.ProjectDir, ".sutracoder"},
		"db_file":      {b.Paths.DBFile, "sutracoder.db"},
		"credit":       {b.Splash.Credit, "A claritypath.us product. dev:vish.ganapathy"},
		"default":      {b.Providers.Default, "llamacpp"},
		"alias":        {b.Providers.Aliases["marga"], "marg"},
		"vault":        {strings.Join(b.VaultContexts, ","), "sutracoder,default"},
		"accent":       {b.Theme.Color("accent"), "212"},
		"user_agent":   {b.UserAgent, "sutracoder"},
	}
	for k, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", k, c[0], c[1])
		}
	}
	// The stock logo is a six-line boxed block-letter wordmark.
	if lines := strings.Split(b.Logo, "\n"); len(lines) != 6 ||
		!strings.HasPrefix(lines[0], "╭") || !strings.HasPrefix(lines[5], "╰") ||
		!strings.Contains(lines[2], "▄▀▀ █  █ ▀█▀ █▀▄ ▄▀▄   ▄▀▀ ▄▀▄ █▀▄ █▀▀ █▀▄") {
		t.Errorf("logo drifted: %q", b.Logo)
	}
	if len(b.Providers.Presets) != 18 {
		t.Errorf("presets = %d, want 18", len(b.Providers.Presets))
	}
	if !strings.HasPrefix(b.SystemPrompt, "You are Sutracoder,") {
		t.Errorf("system prompt not expanded: %q", b.SystemPrompt[:40])
	}
	if b.Defaults.MaxTurns != 100 || b.Defaults.MaxToolOutputBytes != 30720 || !b.Defaults.ShowThinking {
		t.Errorf("defaults drifted: %+v", b.Defaults)
	}
	if !b.Tools.SkipDir("node_modules") || b.Tools.GrepMaxResults != 200 {
		t.Errorf("tools drifted: %+v", b.Tools)
	}
	if b.Commands.ProjectDirs[0] != ".sutracoder/commands" {
		t.Errorf("command dir = %q", b.Commands.ProjectDirs[0])
	}
}

// TestOverlay checks that an override folder changes only what it sets,
// derived values follow a renamed identity, and files shadow embedded ones.
func TestOverlay(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("brand.yaml", `
identity:
  name: acme
  author: ACME Corp
splash:
  logo_file: logo.txt
  credit: "by {{author}}"
defaults:
  max_turns: 7
tools:
  shell_confirm_patterns: ['\bterraform\s+destroy\b']
`)
	write("logo.txt", "ACME\n")
	write("prompts/system.md", "I am {{display_name}}.")
	write("providers.yaml", `
default: corp
presets:
  corp:
    kind: openai
    base_url: https://llm.acme.example/v1
  groq:
    disabled: true
`)
	write("theme.yaml", "colors:\n  accent: \"#ff8800\"\n")

	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.Identity.DisplayName != "Acme" || b.EnvPrefix != "ACME" || b.Paths.ProjectDir != ".acme" || b.Paths.DBFile != "acme.db" {
		t.Errorf("derived identity: %+v %q %+v", b.Identity, b.EnvPrefix, b.Paths)
	}
	if b.Logo != "ACME" || b.Splash.Credit != "by ACME Corp" {
		t.Errorf("splash: logo %q credit %q", b.Logo, b.Splash.Credit)
	}
	if b.SystemPrompt != "I am Acme." {
		t.Errorf("system prompt = %q", b.SystemPrompt)
	}
	if b.InitPrompt == "" {
		t.Error("init prompt should fall back to the embedded file")
	}
	if b.Defaults.MaxTurns != 7 || b.Defaults.MaxToolOutputBytes != 30720 || b.Defaults.Mode != "autonomous" {
		t.Errorf("defaults merge: %+v", b.Defaults)
	}
	if b.Providers.Default != "corp" || b.Providers.Presets["corp"].BaseURL == "" {
		t.Errorf("providers: %+v", b.Providers.Default)
	}
	if _, ok := b.Providers.Presets["groq"]; ok {
		t.Error("disabled preset survived")
	}
	if _, ok := b.Providers.Presets["llamacpp"]; !ok {
		t.Error("embedded presets lost")
	}
	if b.Theme.Color("accent") != "#ff8800" || b.Theme.Color("error") != "203" {
		t.Errorf("theme merge: %v", b.Theme.Colors)
	}
	if b.VaultContexts[0] != "acme" {
		t.Errorf("vault contexts = %v", b.VaultContexts)
	}
	if len(b.Tools.ConfirmRegexps()) != 1 || !b.Tools.ConfirmRegexps()[0].MatchString("terraform destroy -auto-approve") {
		t.Error("shell confirm pattern not compiled")
	}
}

// TestInvalid rejects malformed overrides with a pointed error.
func TestInvalid(t *testing.T) {
	cases := map[string]string{
		"brand.yaml":     "identity:\n  name: \"Bad Name\"\n",
		"providers.yaml": "presets:\n  x:\n    kind: grpc\n",
		"theme.yaml":     "colors:\n  accent: pink\n",
	}
	for file, body := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: expected an error", file)
		}
	}
}
