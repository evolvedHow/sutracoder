package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeProviderAliases(t *testing.T) {
	for in, want := range map[string]string{"marga": ProviderMarg, "llama.cpp": ProviderLlamaCPP, " DeepInfra ": "deepinfra", "claude": ProviderAnthropic} {
		if got := NormalizeProvider(in); got != want {
			t.Errorf("NormalizeProvider(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadProviderTablesAndState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := `
model = "x"
data_dir = "` + filepath.ToSlash(dir) + `"
[providers.ollama]
base_url = "http://192.168.0.67:11434/v1"
[providers.Buddhi]
base_url = "https://m.modal.run/v1"
headers = { Modal-Key = "vault:buddhi/MODAL_KEY" }
tool_mode = "text"
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUTRACODER_PROVIDER", "")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Providers["ollama"].BaseURL == "" || cfg.Providers["buddhi"].Headers["Modal-Key"] == "" || cfg.Providers["buddhi"].ToolMode != "text" {
		t.Fatalf("providers = %+v", cfg.Providers)
	}
	// The file did not pin a provider, so remembered state applies.
	cfg.Provider, cfg.Model = "deepinfra", "m1"
	if err := cfg.SaveState(); err != nil {
		t.Fatal(err)
	}
	again, _ := Load(path)
	again.ApplyState()
	if again.Provider != "deepinfra" || again.Model != "m1" {
		t.Fatalf("state not applied: %s %s", again.Provider, again.Model)
	}
	// A pinned provider ignores state.
	_ = os.WriteFile(path, []byte("provider = \"ollama\"\n"+data), 0o644)
	pinned, _ := Load(path)
	pinned.ApplyState()
	if pinned.Provider != "ollama" {
		t.Fatalf("pinned provider overridden: %s", pinned.Provider)
	}
}

func TestValidateRejectsBadToolMode(t *testing.T) {
	cfg := Defaults()
	cfg.Providers = map[string]ProviderConfig{"x": {ToolMode: "smoke-signals"}}
	if cfg.Validate() == nil {
		t.Fatal("expected validation error")
	}
}
