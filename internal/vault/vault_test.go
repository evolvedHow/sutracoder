package vault

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGetUsesV1PathExplicitContextAndCaches(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/secrets/sutracoder/KEY":
			_, _ = w.Write([]byte(`{"value":"v1"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "tok"}
	for i := 0; i < 3; i++ {
		v, err := c.Get(context.Background(), "sutracoder", "KEY")
		if err != nil || v != "v1" {
			t.Fatalf("get = %q %v", v, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cached lookups, server hits = %d", hits.Load())
	}
	if _, err := c.Get(context.Background(), "", "KEY"); err == nil {
		t.Fatal("empty context must be rejected (contexts are explicit)")
	}
	if _, err := c.Get(context.Background(), "default", "KEY"); err == nil {
		t.Fatal("404 must be an error")
	}
}

func TestResolveOrderEnvThenContexts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/secrets/default/B_KEY" {
			_, _ = w.Write([]byte(`{"value":"from-default"}`))
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	defaultOnce = sync.Once{}
	t.Setenv("VAULT_URL", srv.URL)
	t.Setenv("VAULT_TOKEN", "tok")
	t.Setenv("A_KEY", "")
	t.Setenv("B_KEY", "")
	t.Cleanup(func() { defaultOnce = sync.Once{}; defaultClient = nil })

	v, src := Resolve(context.Background(), []string{"A_KEY", "B_KEY"}, []string{"sutracoder", "default"})
	if v != "from-default" || src.String() != "vault default/B_KEY" {
		t.Fatalf("resolve = %q %s", v, src)
	}
	t.Setenv("A_KEY", "env-wins")
	v, src = Resolve(context.Background(), []string{"A_KEY", "B_KEY"}, []string{"sutracoder"})
	if v != "env-wins" || src.Kind != "env" {
		t.Fatalf("env should win: %q %s", v, src)
	}
	if v, err := ResolveRef(context.Background(), "vault:default/B_KEY", nil); err != nil || v != "from-default" {
		t.Fatalf("ref = %q %v", v, err)
	}
	if v, _ := ResolveRef(context.Background(), "env:A_KEY", nil); v != "env-wins" {
		t.Fatalf("env ref = %q", v)
	}
}

func TestParseEnvFile(t *testing.T) {
	content := "# c\nexport VAULT_URL=\"https://x\"\nVAULT_TOKEN='t'\n"
	if parseEnvFile(content, "VAULT_URL") != "https://x" || parseEnvFile(content, "VAULT_TOKEN") != "t" {
		t.Fatal("env file parse")
	}
}
