package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sutracoder/internal/agent"
	"sutracoder/internal/config"
	"sutracoder/internal/store"
	"sutracoder/internal/tools"
)

// fakeLlama emulates a llama.cpp router: /v1/models with status+args, and a
// chat endpoint that first edits a file, then answers.
func fakeLlama(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"big"},{"id":"small","status":{"value":"loaded","args":["--ctx-size","16384"]}}]}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "small" {
			http.Error(w, "wrong model", 400)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			args, _ := json.Marshal(`{"path":"calc.go","search_block":"a - b","replace_block":"a + b"}`)
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"edit_file","arguments":`+string(args)+`}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1000,"completion_tokens":20}}`+"\n\n")
		} else {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"Fixed."},"finish_reason":"stop"}],"usage":{"prompt_tokens":1200,"completion_tokens":3}}`+"\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &calls
}

func isolatedConfig(t *testing.T) config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("VAULT_URL", "")
	t.Setenv("VAULT_TOKEN", "")
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	cfg.Workspace = t.TempDir()
	cfg.VaultContexts = nil
	return cfg
}

// waitRunEnd consumes events until EventRunEnd, returning everything seen.
func waitRunEnd(t *testing.T, a *App) []agent.Event {
	t.Helper()
	var seen []agent.Event
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-a.Events():
			seen = append(seen, ev)
			if ev.Kind == agent.EventRunEnd {
				return seen
			}
		case <-deadline:
			t.Fatalf("timed out; events: %+v", seen)
		}
	}
}

func TestEndToEndLlamaRouterDiscoveryAndEdit(t *testing.T) {
	srv, calls := fakeLlama(t)
	cfg := isolatedConfig(t)
	cfg.Provider = config.ProviderLlamaCPP
	cfg.BaseURL = srv.URL + "/v1"
	_ = os.WriteFile(filepath.Join(cfg.Workspace, "calc.go"), []byte("func add(a, b int) int { return a - b }\n"), 0o644)
	st, err := store.Open(filepath.Join(cfg.DataDir, "db"), filepath.Join(cfg.DataDir, "i"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := New(cfg, nil, st, Options{SystemPrompt: "sys", Headless: true})
	a.Submit("fix add")
	events := waitRunEnd(t, a)
	for _, ev := range events {
		if ev.Kind == agent.EventRunEnd && ev.Err != nil {
			t.Fatalf("run error: %v", ev.Err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.Workspace, "calc.go")); !strings.Contains(string(got), "a + b") {
		t.Fatalf("file not edited: %s", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d", calls.Load())
	}
	s := a.Status()
	if s.Model != "small" || s.ContextLimit != 16384 {
		t.Fatalf("router discovery: model=%q ctx=%d", s.Model, s.ContextLimit)
	}
	if s.Usage.PromptTokens != 2200 || s.ContextTokens != 1203 {
		t.Fatalf("usage accounting: %+v ctx=%d", s.Usage, s.ContextTokens)
	}
	// /undo reverts the agent's edit.
	out, _ := a.HandleCommand("/undo")
	if got, _ := os.ReadFile(filepath.Join(cfg.Workspace, "calc.go")); !strings.Contains(string(got), "a - b") {
		t.Fatalf("undo failed (%s): %s", out, got)
	}
	// The remembered provider/model persists for the next launch.
	next := cfg
	next.Provider, next.Model = "", ""
	next.ApplyState()
	if next.Provider != config.ProviderLlamaCPP || next.Model != "small" {
		t.Fatalf("state not persisted: %+v", next)
	}
}

func TestResolveSpecPresetsConfigAndOllamaHost(t *testing.T) {
	cfg := isolatedConfig(t)
	cfg.Providers = map[string]config.ProviderConfig{
		"buddhi":    {BaseURL: "https://example.modal.run/v1", Headers: map[string]string{"Modal-Key": "env:TEST_MODAL_KEY"}, Model: "qwen", Local: true},
		"deepinfra": {Model: "my/model"},
	}
	t.Setenv("OLLAMA_HOST", "192.168.0.67")
	t.Setenv("TEST_MODAL_KEY", "secret-modal")
	a := New(cfg, nil, nil, Options{})

	spec, _, err := a.resolveSpec("deepinfra")
	if err != nil || spec.BaseURL != "https://api.deepinfra.com/v1/openai" || spec.DefaultModel != "my/model" {
		t.Fatalf("deepinfra = %+v %v", spec, err)
	}
	spec, _, _ = a.resolveSpec("ollama")
	if spec.BaseURL != "http://192.168.0.67:11434/v1" {
		t.Fatalf("ollama host = %q", spec.BaseURL)
	}
	spec, pc, err := a.resolveSpec("buddhi")
	if err != nil || !spec.Local {
		t.Fatalf("custom provider = %+v %v", spec, err)
	}
	h, err := a.resolveHeaders(context.Background(), spec)
	if err != nil || h["Modal-Key"] != "secret-modal" {
		t.Fatalf("headers = %v %v", h, err)
	}
	if _, err := a.buildProvider(context.Background(), spec, pc); err != nil {
		t.Fatalf("build custom: %v", err)
	}
	if _, _, err := a.resolveSpec("nope-provider"); err == nil {
		t.Fatal("unknown provider should fail")
	}
	t.Setenv("DEEPINFRA_API_KEY", "")
	t.Setenv("DEEPINFRA_TOKEN", "")
	spec, pc, _ = a.resolveSpec("deepinfra")
	if _, _, err := a.resolveKey(context.Background(), spec, pc); err == nil || !strings.Contains(err.Error(), "DEEPINFRA_API_KEY") {
		t.Fatalf("missing key error should name the env var: %v", err)
	}
}

func TestCustomCommandsAndMentions(t *testing.T) {
	cfg := isolatedConfig(t)
	dir := filepath.Join(cfg.Workspace, ".opencode", "command")
	_ = os.MkdirAll(filepath.Join(dir, "git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "review.md"), []byte("---\ndescription: review code\n---\nReview $ARGUMENTS carefully"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "git", "msg.md"), []byte("Write a commit message"), 0o644)
	_ = os.WriteFile(filepath.Join(cfg.Workspace, "notes.txt"), []byte("hello notes"), 0o644)
	a := New(cfg, nil, nil, Options{})

	var names []string
	for _, c := range a.Commands() {
		if c.Custom {
			names = append(names, c.Name+"="+c.Desc)
		}
	}
	// Project commands first, then the brand's bundled ones (brand/commands).
	if strings.Join(names, ",") != "git:msg=Write a commit message,review=review code,commit=draft a commit message for the staged changes" {
		t.Fatalf("custom commands = %v", names)
	}
	if got := expandTemplate("Review $ARGUMENTS carefully", "main.go", []string{"main.go"}); got != "Review main.go carefully" {
		t.Fatalf("template = %q", got)
	}
	if got := expandTemplate("Fix it", "now", []string{"now"}); got != "Fix it\n\nnow" {
		t.Fatalf("append args = %q", got)
	}
	msg := a.expandMentions("summarize @notes.txt and @missing.go, mail me@x.com")
	if !strings.Contains(msg, `<file path="notes.txt">`) || !strings.Contains(msg, "hello notes") || strings.Contains(msg, "missing.go\">") {
		t.Fatalf("mentions = %q", msg)
	}
	if got := a.CompleteMention("no"); len(got) != 1 || got[0] != "notes.txt" {
		t.Fatalf("complete mention = %v", got)
	}
}

func TestInstructionsDiscoveryStopsAtGitRoot(t *testing.T) {
	cfg := isolatedConfig(t)
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	sub := filepath.Join(repo, "pkg")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	_ = os.MkdirAll(sub, 0o755)
	_ = os.WriteFile(filepath.Join(outer, "AGENTS.md"), []byte("OUTER"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("REPO"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "CLAUDE.md"), []byte("IGNORED-SAME-DIR"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("SUB"), 0o644)
	cfg.Workspace = sub
	a := New(cfg, nil, nil, Options{SystemPrompt: "BASE"})
	sp := a.systemPrompt()
	if strings.Contains(sp, "OUTER") || strings.Contains(sp, "IGNORED-SAME-DIR") {
		t.Fatalf("leaked instructions: %s", sp)
	}
	if !strings.Contains(sp, "BASE") || strings.Index(sp, "REPO") > strings.Index(sp, "SUB") || !strings.Contains(sp, "SUB") {
		t.Fatalf("order/presence wrong: %s", sp)
	}
}

func TestApprovalSessionAllowAndCancel(t *testing.T) {
	cfg := isolatedConfig(t)
	a := New(cfg, nil, nil, Options{})
	go func() {
		ev := <-a.Events()
		ev.Approval.Reply <- agent.AllowSession
	}()
	call := toolsCall("write_file", false)
	if !a.approve(context.Background(), call) {
		t.Fatal("first approval should be allowed")
	}
	if !a.approve(context.Background(), call) {
		t.Fatal("session allow should skip the prompt")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if a.approve(ctx, toolsCall("execute_shell", true)) {
		t.Fatal("cancelled approval must deny")
	}
}

func toolsCall(name string, dangerous bool) tools.Call {
	return tools.Call{Tool: name, Summary: name, Dangerous: dangerous}
}

// TestAutoTextToolModeFromTemplateCaps: when llama.cpp reports that the
// model's chat template has no tool support, sutracoder switches to the text
// protocol on its own: no native tools are sent, and <tool_call> replies run.
func TestAutoTextToolModeFromTemplateCaps(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"hermes","status":{"value":"loaded","args":["--ctx-size","8192"]}}]}`))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("model") != "hermes" {
			http.Error(w, "model required", 400)
			return
		}
		_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192},"chat_template_caps":{"supports_tools":false}}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, has := req["tools"]; has {
			http.Error(w, "tools sent to a template without tool support", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var text string
		if calls.Add(1) == 1 {
			text = `<tool_call>{"name": "edit_file", "arguments": {"path": "calc.go", "search_block": "a - b", "replace_block": "a + b"}}</tool_call>`
		} else {
			text = "Fixed."
		}
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})
		_, _ = io.WriteString(w, "data: "+string(chunk)+"\n\ndata: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := isolatedConfig(t)
	cfg.Provider = config.ProviderLlamaCPP
	cfg.BaseURL = srv.URL + "/v1"
	_ = os.WriteFile(filepath.Join(cfg.Workspace, "calc.go"), []byte("func add(a, b int) int { return a - b }\n"), 0o644)
	st, err := store.Open(filepath.Join(cfg.DataDir, "db"), filepath.Join(cfg.DataDir, "i"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := New(cfg, nil, st, Options{SystemPrompt: "sys", Headless: true})
	a.Submit("fix add")
	for _, ev := range waitRunEnd(t, a) {
		if ev.Kind == agent.EventRunEnd && ev.Err != nil {
			t.Fatalf("run error: %v", ev.Err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.Workspace, "calc.go")); !strings.Contains(string(got), "a + b") {
		t.Fatalf("text-mode edit did not run: %s", got)
	}
	if out, _ := a.HandleCommand("/toolmode"); !strings.Contains(out, "tool mode: text") {
		t.Fatalf("tool mode not auto-selected: %s", out)
	}
}

// TestStalePresetDefaultFallsBack: when a provider no longer serves the
// built-in default model, connect picks a served chat model instead of
// failing on the first request (embedding ids are skipped).
func TestStalePresetDefaultFallsBack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"text-embedding-3-small"},{"id":"glm-5.4"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := isolatedConfig(t)
	t.Setenv("OPENCODE_API_KEY", "test-key")
	cfg.Provider = "opencode-go"
	cfg.Providers = map[string]config.ProviderConfig{"opencode-go": {BaseURL: srv.URL + "/v1"}}
	st, err := store.Open(filepath.Join(cfg.DataDir, "db"), filepath.Join(cfg.DataDir, "i"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := New(cfg, nil, st, Options{SystemPrompt: "sys", Headless: true})
	if err := a.connect(context.Background(), "opencode-go", ""); err != nil {
		t.Fatal(err)
	}
	if got := a.Status().Model; got != "glm-5.4" {
		t.Fatalf("model = %q, want served fallback glm-5.4", got)
	}

	// An explicitly configured model is respected even if unlisted.
	cfg2 := cfg
	cfg2.DataDir = t.TempDir()
	cfg2.Providers = map[string]config.ProviderConfig{"opencode-go": {BaseURL: srv.URL + "/v1", Model: "private-model"}}
	b := New(cfg2, nil, st, Options{SystemPrompt: "sys", Headless: true})
	if err := b.connect(context.Background(), "opencode-go", ""); err != nil {
		t.Fatal(err)
	}
	if got := b.Status().Model; got != "private-model" {
		t.Fatalf("configured model replaced: %q", got)
	}
}
