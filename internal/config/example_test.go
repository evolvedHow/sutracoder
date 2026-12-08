package config

import "testing"

// TestExampleConfigLoads keeps config.example.toml in sync with the schema.
func TestExampleConfigLoads(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := Load("../../config.example.toml")
	if err != nil {
		t.Fatalf("load example: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate example: %v", err)
	}
	if got := cfg.Providers["ollama"].BaseURL; got == "" {
		t.Fatalf("ollama override not parsed")
	}
	if cfg.Providers["llamacpp"].ToolMode != "text" {
		t.Fatalf("tool_mode not parsed")
	}
	if len(cfg.Providers["mymodal"].Headers) != 2 {
		t.Fatalf("headers not parsed")
	}
}
