// Package vault resolves API keys from the central webenv Cloudflare Worker
// vault (GET $VAULT_URL/v1/secrets/<context>/<key>, Bearer $VAULT_TOKEN). It
// is used only when a key is absent from the environment. Every secret is
// addressed as context + key; there is no implicit fallback between contexts,
// so callers pass an explicit ordered list (e.g. ["sutracoder", "default"]).
// A vault outage degrades to "not found" quickly and results are cached for
// the process lifetime so repeated /connect calls never re-hit the network.
package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrNotConfigured is returned when VAULT_URL/VAULT_TOKEN are unavailable.
var ErrNotConfigured = errors.New("vault not configured (VAULT_URL/VAULT_TOKEN)")

// Client talks to the webenv vault HTTP API.
type Client struct {
	// BaseURL is the worker URL, e.g. https://webenv.<acct>.workers.dev.
	BaseURL string
	// Token is the bearer token.
	Token string
	// HTTPClient overrides the default client (tests inject fakes).
	HTTPClient *http.Client

	mu    sync.Mutex
	cache map[string]cacheEntry
	// down short-circuits further lookups after a network failure.
	down bool
}

type cacheEntry struct {
	value string
	err   error
}

var (
	defaultOnce   sync.Once
	defaultClient *Client
)

// Default returns the process-wide client built from VAULT_URL/VAULT_TOKEN
// (falling back to ~/docker/stack/.env), or nil when unconfigured.
func Default() *Client {
	defaultOnce.Do(func() { defaultClient = FromEnv() })
	return defaultClient
}

// FromEnv builds a Client from VAULT_URL/VAULT_TOKEN, falling back to parsing
// ~/docker/stack/.env when the variables are unset. Returns nil when
// credentials are unavailable, so callers degrade gracefully.
func FromEnv() *Client {
	base := strings.TrimSpace(os.Getenv("VAULT_URL"))
	token := strings.TrimSpace(os.Getenv("VAULT_TOKEN"))
	if base == "" || token == "" {
		if home, err := os.UserHomeDir(); err == nil {
			if b, rerr := os.ReadFile(filepath.Join(home, "docker", "stack", ".env")); rerr == nil {
				if base == "" {
					base = parseEnvFile(string(b), "VAULT_URL")
				}
				if token == "" {
					token = parseEnvFile(string(b), "VAULT_TOKEN")
				}
			}
		}
	}
	if base == "" || token == "" {
		return nil
	}
	return &Client{
		BaseURL:    strings.TrimSuffix(base, "/"),
		Token:      token,
		HTTPClient: &http.Client{Timeout: 4 * time.Second},
		cache:      map[string]cacheEntry{},
	}
}

// Get retrieves one secret value from an explicit context.
func (c *Client) Get(ctx context.Context, contextName, key string) (string, error) {
	if c == nil {
		return "", ErrNotConfigured
	}
	if contextName == "" {
		return "", fmt.Errorf("vault context required for %s (use \"default\" for shared values)", key)
	}
	ck := contextName + "/" + key
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cacheEntry{}
	}
	if e, ok := c.cache[ck]; ok {
		c.mu.Unlock()
		return e.value, e.err
	}
	if c.down {
		c.mu.Unlock()
		return "", fmt.Errorf("vault unreachable")
	}
	c.mu.Unlock()

	v, netErr, err := c.fetch(ctx, contextName, key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if netErr {
		c.down = true
		return "", err
	}
	c.cache[ck] = cacheEntry{value: v, err: err}
	return v, err
}

// fetch performs the HTTP lookup; netErr reports a transport-level failure.
func (c *Client) fetch(ctx context.Context, contextName, key string) (string, bool, error) {
	u := c.BaseURL + "/v1/secrets/" + url.PathEscape(contextName) + "/" + url.PathEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 4 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("vault request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", false, fmt.Errorf("vault HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var payload struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", false, fmt.Errorf("decode vault response: %w", err)
	}
	if payload.Value == "" {
		return "", false, fmt.Errorf("vault returned empty value for %s/%s", contextName, key)
	}
	return payload.Value, false, nil
}

// Source describes where a resolved secret came from (never its value).
type Source struct {
	// Kind is "env", "vault", or "" when unresolved.
	Kind string
	// Name is the env var or "context/key".
	Name string
}

// String renders the source for status output.
func (s Source) String() string {
	switch s.Kind {
	case "env":
		return "environment $" + s.Name
	case "vault":
		return "vault " + s.Name
	case "config":
		return "config " + s.Name
	default:
		return "unresolved"
	}
}

// Resolve returns the first non-empty value among the environment variables
// envNames, then the vault keys envNames in each of contexts, in order.
func Resolve(ctx context.Context, envNames []string, contexts []string) (string, Source) {
	for _, n := range envNames {
		if n == "" {
			continue
		}
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v, Source{Kind: "env", Name: n}
		}
	}
	c := Default()
	if c == nil {
		return "", Source{}
	}
	for _, cx := range contexts {
		for _, n := range envNames {
			if n == "" {
				continue
			}
			if v, err := c.Get(ctx, cx, n); err == nil {
				return v, Source{Kind: "vault", Name: cx + "/" + n}
			}
		}
	}
	return "", Source{}
}

// ResolveRef resolves a secret reference: "env:NAME", "vault:ctx/KEY",
// "vault:KEY" (searched across contexts), "$NAME", or a literal value.
func ResolveRef(ctx context.Context, ref string, contexts []string) (string, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		return "", nil
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		if v := os.Getenv(name); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("environment variable %s is not set", name)
	case strings.HasPrefix(ref, "$"):
		name := strings.TrimPrefix(ref, "$")
		if v := os.Getenv(name); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("environment variable %s is not set", name)
	case strings.HasPrefix(ref, "vault:"):
		spec := strings.TrimPrefix(ref, "vault:")
		if i := strings.LastIndex(spec, "/"); i > 0 {
			return Default().Get(ctx, spec[:i], spec[i+1:])
		}
		if v, src := Resolve(ctx, []string{spec}, contexts); src.Kind != "" {
			return v, nil
		}
		return "", fmt.Errorf("%s not found in vault contexts %v", spec, contexts)
	default:
		return ref, nil
	}
}

func parseEnvFile(content, key string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "="); i > 0 {
			if strings.TrimSpace(line[:i]) == key {
				return strings.Trim(strings.TrimSpace(line[i+1:]), `"'`)
			}
		}
	}
	return ""
}
