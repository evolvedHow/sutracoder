package catalog

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

const sample = `{
 "opencode-go": {"id":"opencode-go","name":"OpenCode Go","api":"https://opencode.ai/inference/go/openai/v1/","env":["OPENCODE_API_KEY"],"npm":"@ai-sdk/openai-compatible",
   "models": {"kimi-k2.7-code": {"id":"kimi-k2.7-code","reasoning":true,"tool_call":true,"interleaved":{"field":"reasoning_content"},
      "limit":{"context":262144,"output":262144},"cost":{"input":0.95,"output":4,"cache_read":0.19}}}},
 "anthropic": {"id":"anthropic","env":["ANTHROPIC_API_KEY"],"npm":"@ai-sdk/anthropic","models":{}},
 "deepinfra": {"id":"deepinfra","env":["DEEPINFRA_API_KEY"],"models":{"Qwen/Qwen3-Coder-480B":{"id":"Qwen/Qwen3-Coder-480B","limit":{"context":131072,"output":16384},"interleaved":true}}}
}`

func load(t *testing.T) *Catalog {
	t.Helper()
	p := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(p, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(filepath.Join(t.TempDir(), "missing.json"), p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLoadAndLookup(t *testing.T) {
	c := load(t)
	p, ok := c.Provider("opencode-go")
	if !ok || p.API != "https://opencode.ai/inference/go/openai/v1" || !p.OpenAICompatible() {
		t.Fatalf("provider = %+v", p)
	}
	if a, _ := c.Provider("anthropic"); a.OpenAICompatible() {
		t.Fatal("anthropic has no openai endpoint")
	}
	m, ok := c.Lookup("opencode-go", "kimi-k2.7-code")
	if !ok || m.Context != 262144 || m.ReasoningField != "reasoning_content" {
		t.Fatalf("model = %+v", m)
	}
	// Cross-provider match by base name (local servers re-serving models).
	m, ok = c.Lookup("llamacpp", "Qwen3-Coder-480B")
	if !ok || m.Context != 131072 || m.ReasoningField != "reasoning_content" {
		t.Fatalf("fallback lookup = %+v ok=%v", m, ok)
	}
}

func TestCostUSD(t *testing.T) {
	m := Model{Cost: Cost{Input: 1, Output: 4, CacheRead: 0.1}}
	// 1M prompt of which 500k cached, 100k output.
	got := m.CostUSD(1_000_000, 100_000, 500_000, 0)
	want := 0.5 + 0.05 + 0.4
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("cost = %v want %v", got, want)
	}
}

func TestLoadMissing(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatal("expected error")
	}
}
