package provider

import (
	"sort"

	"sutracoder/internal/branding"
)

// Wire protocols.
const (
	KindOpenAI    = "openai"
	KindAnthropic = "anthropic"
)

// Server flavors: presets with a flavor get server-specific probing.
const (
	// FlavorLlamaCPP probes llama-server's /props and router model list for
	// the loaded model, context size and template tool support.
	FlavorLlamaCPP = "llamacpp"
	// FlavorOllama reads Ollama's host:port from the preset's HostEnv.
	FlavorOllama = "ollama"
)

// Spec is a connectable provider description: built-in presets become Specs,
// and config tables / catalog entries are merged into one at connect time.
type Spec struct {
	// Name is the canonical provider name.
	Name string
	// Kind is the wire protocol (KindOpenAI or KindAnthropic).
	Kind string
	// BaseURL is the API root.
	BaseURL string
	// KeyEnv lists env vars (and vault keys) that may hold the API key.
	KeyEnv []string
	// Local marks endpoints on this machine/LAN: the key is optional and a
	// reachability probe runs before connecting.
	Local bool
	// DefaultModel is used when no model is configured ("" = discover from
	// the endpoint's model list).
	DefaultModel string
	// CatalogID is the provider's models.dev id when it differs from Name.
	CatalogID string
	// Headers are extra request headers (values may be secret references).
	Headers map[string]string
	// NoStreamUsage omits stream_options for backends that reject it.
	NoStreamUsage bool
	// Flavor enables server-specific probing: FlavorLlamaCPP or FlavorOllama.
	Flavor string
	// HostEnv names an env var holding "host:port" that replaces BaseURL.
	HostEnv string
	// Hint is appended to "cannot reach" errors for local providers.
	Hint string
	// Description is a one-line summary for /providers.
	Description string
}

// Preset returns the brand's built-in provider (providers.yaml) by canonical
// name. Anything else resolves through a [providers.<name>] config table or
// the models.dev catalog.
func Preset(name string) (Spec, bool) {
	p, ok := branding.Current().Providers.Presets[name]
	if !ok {
		return Spec{}, false
	}
	kind := p.Kind
	if kind == "" {
		kind = KindOpenAI
	}
	var headers map[string]string
	if len(p.Headers) > 0 {
		headers = make(map[string]string, len(p.Headers))
		for k, v := range p.Headers {
			headers[k] = v
		}
	}
	return Spec{
		Name:          name,
		Kind:          kind,
		BaseURL:       p.BaseURL,
		KeyEnv:        append([]string(nil), p.KeyEnv...),
		Local:         p.Local,
		DefaultModel:  p.DefaultModel,
		CatalogID:     p.CatalogID,
		Headers:       headers,
		NoStreamUsage: p.NoStreamUsage,
		Flavor:        p.Flavor,
		HostEnv:       p.HostEnv,
		Hint:          p.Hint,
		Description:   p.Description,
	}, true
}

// PresetNames returns the built-in provider names, sorted.
func PresetNames() []string {
	presets := branding.Current().Providers.Presets
	out := make([]string, 0, len(presets))
	for n := range presets {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// CatalogKey returns the models.dev id used for metadata lookups.
func (s Spec) CatalogKey() string {
	if s.CatalogID != "" {
		return s.CatalogID
	}
	return s.Name
}
