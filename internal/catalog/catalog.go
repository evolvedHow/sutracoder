// Package catalog reads the models.dev provider/model catalog (the same file
// opencode caches at ~/.cache/opencode/models.json). It gives sutracoder
// per-model context and output limits, PAYG pricing for cost tracking,
// interleaved-reasoning hints, and endpoint/env-var metadata so any
// OpenAI-compatible provider listed there works without hand configuration.
// Everything here is optional: a missing catalog degrades to config values.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"sutracoder/internal/branding"
)

// SourceURL is where Refresh downloads the catalog from.
const SourceURL = "https://models.dev/api.json"

// Model is one catalog model entry, flattened to the fields sutracoder uses.
type Model struct {
	// ID is the provider-scoped model id sent on the wire.
	ID string
	// Name is the human-readable name.
	Name string
	// Reasoning reports whether the model emits chain-of-thought.
	Reasoning bool
	// ToolCall reports native function-calling support.
	ToolCall bool
	// ReasoningField names the assistant field that must echo prior
	// reasoning back in tool loops (interleaved thinking), or "".
	ReasoningField string
	// Context is the context window in tokens (0 = unknown).
	Context int
	// Output is the maximum completion length in tokens (0 = unknown).
	Output int
	// Cost is USD per million tokens.
	Cost Cost
}

// Cost is USD per million tokens for each token class.
type Cost struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// Provider is one catalog provider entry.
type Provider struct {
	// ID is the catalog key (e.g. "deepinfra", "opencode-go").
	ID string
	// Name is the display name.
	Name string
	// API is the OpenAI-compatible base URL when the catalog records one.
	API string
	// Env lists the environment variables that may hold the API key.
	Env []string
	// NPM is the AI-SDK package, used to infer the wire protocol.
	NPM string
	// Models maps model id to its entry.
	Models map[string]Model
}

// Catalog is the parsed catalog.
type Catalog struct {
	// Providers maps provider id to its entry.
	Providers map[string]*Provider
	// Path is the file the catalog was read from.
	Path string
	// ModTime is the file's modification time (staleness hint).
	ModTime time.Time
}

// raw wire shapes -----------------------------------------------------------

type rawModel struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Reasoning   bool            `json:"reasoning"`
	ToolCall    bool            `json:"tool_call"`
	Interleaved json.RawMessage `json:"interleaved"`
	Limit       struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Cost struct {
		Input      float64 `json:"input"`
		Output     float64 `json:"output"`
		CacheRead  float64 `json:"cache_read"`
		CacheWrite float64 `json:"cache_write"`
	} `json:"cost"`
}

type rawProvider struct {
	ID     string              `json:"id"`
	Name   string              `json:"name"`
	API    string              `json:"api"`
	Env    []string            `json:"env"`
	NPM    string              `json:"npm"`
	Models map[string]rawModel `json:"models"`
}

// DefaultPaths returns the candidate catalog files in preference order:
// the brand's own cache (<cache>/<name>/models.json), then opencode's.
func DefaultPaths() []string {
	var out []string
	if dir, err := os.UserCacheDir(); err == nil {
		out = append(out, filepath.Join(dir, branding.Current().Identity.Name, "models.json"), filepath.Join(dir, "opencode", "models.json"))
	}
	return out
}

// Load parses the first readable catalog among paths.
func Load(paths ...string) (*Catalog, error) {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		c, err := parse(f)
		st, _ := f.Stat()
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("parse catalog %s: %w", p, err)
		}
		c.Path = p
		if st != nil {
			c.ModTime = st.ModTime()
		}
		return c, nil
	}
	return nil, fmt.Errorf("no models.dev catalog found (run /models refresh)")
}

func parse(r io.Reader) (*Catalog, error) {
	var raw map[string]rawProvider
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return nil, err
	}
	c := &Catalog{Providers: make(map[string]*Provider, len(raw))}
	for id, rp := range raw {
		p := &Provider{ID: id, Name: rp.Name, API: strings.TrimSuffix(rp.API, "/"), Env: rp.Env, NPM: rp.NPM, Models: make(map[string]Model, len(rp.Models))}
		for mid, rm := range rp.Models {
			if rm.ID == "" {
				rm.ID = mid
			}
			p.Models[mid] = Model{
				ID: rm.ID, Name: rm.Name, Reasoning: rm.Reasoning, ToolCall: rm.ToolCall,
				ReasoningField: interleavedField(rm.Interleaved),
				Context:        rm.Limit.Context, Output: rm.Limit.Output,
				Cost: Cost{Input: rm.Cost.Input, Output: rm.Cost.Output, CacheRead: rm.Cost.CacheRead, CacheWrite: rm.Cost.CacheWrite},
			}
		}
		c.Providers[id] = p
	}
	return c, nil
}

// interleavedField decodes `"interleaved": {"field": "reasoning_content"}`
// (or `true`, meaning the conventional reasoning_content field).
func interleavedField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Field string `json:"field"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Field != "" {
		return obj.Field
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil && b {
		return "reasoning_content"
	}
	return ""
}

// Provider returns the catalog provider by id.
func (c *Catalog) Provider(id string) (*Provider, bool) {
	if c == nil {
		return nil, false
	}
	p, ok := c.Providers[id]
	return p, ok
}

// Lookup finds model metadata: first under the named provider, then (for
// local/proxy providers that re-serve public models) by matching the model id
// or its last path segment across the whole catalog.
func (c *Catalog) Lookup(providerID, modelID string) (Model, bool) {
	if c == nil || modelID == "" {
		return Model{}, false
	}
	if p, ok := c.Providers[providerID]; ok {
		if m, ok := p.Models[modelID]; ok {
			return m, true
		}
	}
	want := strings.ToLower(baseName(modelID))
	// Deterministic scan order so repeated lookups agree.
	ids := make([]string, 0, len(c.Providers))
	for id := range c.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for mid, m := range c.Providers[id].Models {
			if strings.ToLower(baseName(mid)) == want {
				return m, true
			}
		}
	}
	return Model{}, false
}

// ModelIDs returns the sorted model ids of a catalog provider.
func (p *Provider) ModelIDs() []string {
	out := make([]string, 0, len(p.Models))
	for id := range p.Models {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// OpenAICompatible reports whether the provider speaks the OpenAI chat API
// (inferred from its AI-SDK package and presence of a base URL).
func (p *Provider) OpenAICompatible() bool {
	return p.API != "" && !strings.Contains(p.NPM, "anthropic")
}

// Refresh downloads the catalog to dest atomically.
func Refresh(ctx context.Context, dest string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, SourceURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", branding.Current().UserAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download catalog: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download catalog: HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".models-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, 128<<20)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := os.Stat(tmp.Name()); err != nil {
		return err
	}
	// Validate before replacing a good cache with a bad download.
	f, err := os.Open(tmp.Name())
	if err != nil {
		return err
	}
	_, perr := parse(f)
	_ = f.Close()
	if perr != nil {
		return fmt.Errorf("downloaded catalog is invalid: %w", perr)
	}
	return os.Rename(tmp.Name(), dest)
}

// CostUSD prices a usage record with this model's rates.
func (m Model) CostUSD(prompt, completion, cacheRead, cacheWrite int) float64 {
	uncached := prompt - cacheRead - cacheWrite
	if uncached < 0 {
		uncached = 0
	}
	cr := m.Cost.CacheRead
	if cr == 0 {
		cr = m.Cost.Input
	}
	cw := m.Cost.CacheWrite
	if cw == 0 {
		cw = m.Cost.Input
	}
	return (float64(uncached)*m.Cost.Input + float64(cacheRead)*cr + float64(cacheWrite)*cw + float64(completion)*m.Cost.Output) / 1e6
}

func baseName(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}
