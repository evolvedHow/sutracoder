// Package config loads configuration from the brand's defaults, an optional
// TOML file, and <PREFIX>_* environment variables (PREFIX is the brand's
// env_prefix, SUTRACODER by default). Precedence is flags > env > file >
// last-used state > brand defaults (flags are applied by the caller
// afterward; state via ApplyState).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"sutracoder/internal/branding"
)

// Names of presets in the embedded brand's providers.yaml. Behaviour never
// keys off these names (presets carry a flavor instead); they exist for
// tests and docs. Any other name is valid if it resolves through a preset,
// a [providers.<name>] table, or the models.dev catalog.
const (
	// ProviderLlamaCPP is the embedded default: a local llama.cpp server at
	// http://127.0.0.1:8080/v1 (OpenAI-compatible, no key).
	ProviderLlamaCPP  = "llamacpp"
	ProviderMarg      = "marg"
	ProviderOpenAI    = "openai"
	ProviderAnthropic = "anthropic"
	ProviderOllama    = "ollama"
)

// Agent modes.
const (
	ModeAutonomous = "autonomous"
	ModeSupervised = "supervised"
)

// NormalizeProvider maps a provider alias (providers.yaml aliases) to its
// canonical name.
func NormalizeProvider(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if canon, ok := branding.Current().Providers.Aliases[name]; ok {
		return canon
	}
	return name
}

// ProviderConfig is a [providers.<name>] table. It either overrides a
// built-in preset (e.g. pointing ollama at a LAN host) or defines a new
// OpenAI-compatible or Anthropic endpoint.
type ProviderConfig struct {
	// Kind is the wire protocol: "openai" (default) or "anthropic".
	Kind string `toml:"kind"`
	// BaseURL is the API root (…/v1 for OpenAI-compatible endpoints).
	BaseURL string `toml:"base_url"`
	// APIKeyEnv names the environment variable / vault key holding the key.
	APIKeyEnv string `toml:"api_key_env"`
	// APIKey is a secret reference: "env:NAME", "vault:context/KEY", or
	// "vault:KEY" (searched in vault_contexts). Literal keys are accepted
	// but discouraged.
	APIKey string `toml:"api_key"`
	// Model is the provider's default model.
	Model string `toml:"model"`
	// Headers are extra request headers; values accept the same secret
	// references as APIKey (e.g. Modal-Key = "vault:buddhi/MODAL_KEY").
	Headers map[string]string `toml:"headers"`
	// Local marks an endpoint on this machine/LAN: no key required and a
	// reachability probe runs before connecting.
	Local bool `toml:"local"`
	// ContextLimit overrides the context window for this provider's models.
	ContextLimit int `toml:"context_limit"`
	// MaxOutputTokens overrides the completion cap for this provider.
	MaxOutputTokens int `toml:"max_output_tokens"`
	// NoStreamUsage omits stream_options for backends that reject it.
	NoStreamUsage bool `toml:"no_stream_usage"`
	// ReasoningField echoes prior reasoning under this assistant field.
	ReasoningField string `toml:"reasoning_field"`
	// Models is a static model list shown by /models.
	Models []string `toml:"models"`
	// ToolMode is "native" (default: the API's function calling) or "text"
	// (tools described in the prompt, <tool_call> blocks parsed from the
	// reply) for models/templates without native tool support.
	ToolMode string `toml:"tool_mode"`
	// Flavor enables server-specific probing for a custom endpoint:
	// "llamacpp" (loaded model, context size, template tool support) or
	// "ollama". Presets set it in providers.yaml.
	Flavor string `toml:"flavor"`
}

// Config is the fully-resolved runtime configuration.
type Config struct {
	// Provider is the selected LLM provider name.
	Provider string `toml:"provider"`
	// Model overrides the provider's default model when non-empty.
	Model string `toml:"model"`
	// BaseURL overrides the selected provider's endpoint when non-empty.
	BaseURL string `toml:"base_url"`
	// Mode is "autonomous" or "supervised".
	Mode string `toml:"mode"`
	// MaxTurns caps provider calls per run (one submitted message).
	MaxTurns int `toml:"max_turns"`
	// MaxTokensBudget caps cumulative tokens per run (0 = unlimited).
	MaxTokensBudget int `toml:"max_tokens_budget"`
	// MaxToolOutputBytes caps every tool's output.
	MaxToolOutputBytes int `toml:"max_tool_output_bytes"`
	// ShellTimeoutSec bounds execute_shell.
	ShellTimeoutSec int `toml:"shell_timeout_sec"`
	// ContextLimit is the model's context window in tokens (0 = auto from
	// the catalog / server, falling back to 32k).
	ContextLimit int `toml:"context_limit"`
	// MaxOutputTokens caps each completion (0 = auto, falling back to 8192).
	MaxOutputTokens int `toml:"max_output_tokens"`
	// Temperature controls sampling (0 = provider default).
	Temperature float64 `toml:"temperature"`
	// Workspace is the default workspace root.
	Workspace string `toml:"workspace"`
	// DataDir holds the SQLite DB, diagnostics log, and interaction logs.
	DataDir string `toml:"data_dir"`
	// Shell is the interpreter for execute_shell and !commands.
	Shell string `toml:"shell"`
	// VaultContexts are the webenv vault contexts searched, in order, for
	// provider keys. Contexts are explicit; "default" holds shared values.
	VaultContexts []string `toml:"vault_contexts"`
	// Instructions lists extra instruction files appended to the system
	// prompt (project AGENTS.md / CLAUDE.md are discovered automatically).
	Instructions []string `toml:"instructions"`
	// ShowThinking renders streamed chain-of-thought in the transcript.
	ShowThinking bool `toml:"show_thinking"`
	// Providers holds [providers.<name>] overrides and custom endpoints.
	Providers map[string]ProviderConfig `toml:"providers"`
	// ConfigPath is the resolved path of the loaded config file (empty if none).
	ConfigPath string `toml:"-"`
	// providerPinned records that file/env chose the provider explicitly, so
	// the last-used state must not override it.
	providerPinned bool
}

// Defaults returns the brand's default configuration (brand.yaml defaults
// plus the providers.yaml default provider).
func Defaults() Config {
	b := branding.Current()
	d := b.Defaults
	return Config{
		Provider:           NormalizeProvider(b.Providers.Default),
		Mode:               d.Mode,
		MaxTurns:           d.MaxTurns,
		MaxTokensBudget:    d.MaxTokensBudget,
		MaxToolOutputBytes: d.MaxToolOutputBytes,
		ShellTimeoutSec:    d.ShellTimeoutSec,
		ContextLimit:       d.ContextLimit,
		MaxOutputTokens:    d.MaxOutputTokens,
		Temperature:        d.Temperature,
		Workspace:          ".",
		Shell:              defaultShell(d.Shell),
		VaultContexts:      append([]string(nil), b.VaultContexts...),
		Instructions:       append([]string(nil), d.Instructions...),
		ShowThinking:       d.ShowThinking,
	}
}

// defaultShell returns the brand's shell if set, else prefers bash (what
// models expect) and falls back to sh.
func defaultShell(brandShell string) string {
	if brandShell != "" {
		return brandShell
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "sh"
}

// Load resolves configuration: defaults → TOML file → env. A missing config
// file is not an error. Returns the resolved config and its source path.
func Load(explicitPath string) (Config, error) {
	cfg := Defaults()

	path := explicitPath
	if path == "" {
		if p, err := defaultConfigPath(); err == nil {
			path = p
		}
	}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			md, err := toml.Decode(string(data), &cfg)
			if err != nil {
				return cfg, fmt.Errorf("parse config %s: %w", path, err)
			}
			cfg.ConfigPath = path
			cfg.providerPinned = md.IsDefined("provider")
		} else if explicitPath != "" {
			// An explicitly-requested config that is missing is an error.
			return cfg, fmt.Errorf("read config %s: %w", path, err)
		}
	}

	applyEnv(&cfg)
	cfg.Provider = NormalizeProvider(cfg.Provider)
	normalized := make(map[string]ProviderConfig, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		normalized[NormalizeProvider(name)] = pc
	}
	cfg.Providers = normalized

	if cfg.DataDir == "" {
		cfg.DataDir = defaultDataDir()
	}
	if cfg.Workspace == "" {
		cfg.Workspace = "."
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// applyEnv overlays <PREFIX>_* environment variables onto cfg.
func applyEnv(cfg *Config) {
	b := branding.Current()
	set := func(key string, fn func(string)) {
		if v := strings.TrimSpace(os.Getenv(b.Env(key))); v != "" {
			fn(v)
		}
	}
	setInt := func(key string, dst *int) {
		set(key, func(v string) {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		})
	}
	set("PROVIDER", func(v string) { cfg.Provider = v; cfg.providerPinned = true })
	set("MODEL", func(v string) { cfg.Model = v })
	set("BASE_URL", func(v string) { cfg.BaseURL = v })
	set("MODE", func(v string) { cfg.Mode = v })
	set("WORKSPACE", func(v string) { cfg.Workspace = v })
	set("DATA_DIR", func(v string) { cfg.DataDir = v })
	set("SHELL", func(v string) { cfg.Shell = v })
	setInt("MAX_TURNS", &cfg.MaxTurns)
	setInt("MAX_TOKENS_BUDGET", &cfg.MaxTokensBudget)
	setInt("MAX_TOOL_OUTPUT_BYTES", &cfg.MaxToolOutputBytes)
	setInt("SHELL_TIMEOUT_SEC", &cfg.ShellTimeoutSec)
	setInt("CONTEXT_LIMIT", &cfg.ContextLimit)
	setInt("MAX_OUTPUT_TOKENS", &cfg.MaxOutputTokens)
	set("TEMPERATURE", func(v string) {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			cfg.Temperature = f
		}
	})
}

// Validate checks config invariants. Provider names are resolved lazily at
// connect time (they may come from the catalog), so only syntax is checked.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Provider) == "" {
		return fmt.Errorf("provider must not be empty")
	}
	switch c.Mode {
	case ModeAutonomous, ModeSupervised:
	default:
		return fmt.Errorf("unknown mode %q (want autonomous or supervised)", c.Mode)
	}
	for name, pc := range c.Providers {
		switch pc.Kind {
		case "", "openai", "anthropic":
		default:
			return fmt.Errorf("providers.%s: unknown kind %q (want openai or anthropic)", name, pc.Kind)
		}
		switch pc.Flavor {
		case "", "llamacpp", "ollama":
		default:
			return fmt.Errorf("providers.%s: unknown flavor %q (want llamacpp or ollama)", name, pc.Flavor)
		}
		switch pc.ToolMode {
		case "", "native", "text":
		default:
			return fmt.Errorf("providers.%s: unknown tool_mode %q (want native or text)", name, pc.ToolMode)
		}
	}
	if c.MaxTurns <= 0 {
		return fmt.Errorf("max_turns must be positive")
	}
	return nil
}

// DBPath returns the SQLite database path within the data dir.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, branding.Current().Paths.DBFile) }

// LogPath returns the diagnostics log path within the data dir.
func (c Config) LogPath() string { return filepath.Join(c.DataDir, branding.Current().Paths.LogFile) }

// InteractionsDir returns the JSONL interaction-log directory.
func (c Config) InteractionsDir() string { return filepath.Join(c.DataDir, "interactions") }

// StatePath returns the last-used provider/model state file.
func (c Config) StatePath() string { return filepath.Join(c.DataDir, "state.json") }

// HistoryPath returns the prompt-history file used by the TUI.
func (c Config) HistoryPath() string { return filepath.Join(c.DataDir, "history.jsonl") }

// GlobalDir returns the brand config folder, e.g. ~/.config/sutracoder
// (config file, global AGENTS.md, commands/, skills/, brand/).
func GlobalDir() string { return branding.Current().ConfigHome() }

// DefaultConfigPath returns the user config file path inside GlobalDir.
func DefaultConfigPath() string {
	g := GlobalDir()
	if g == "" {
		return ""
	}
	return filepath.Join(g, branding.Current().Paths.ConfigFile)
}

func defaultConfigPath() (string, error) {
	if p := DefaultConfigPath(); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("no home directory for the config file")
}

func defaultDataDir() string { return branding.Current().DataHome() }

// State is the last-used provider/model, remembered across launches the way
// opencode remembers the recent model.
type State struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ApplyState overlays the remembered provider/model unless config file or
// environment pinned the provider explicitly.
func (c *Config) ApplyState() {
	if c.providerPinned {
		return
	}
	b, err := os.ReadFile(c.StatePath())
	if err != nil {
		return
	}
	var s State
	if json.Unmarshal(b, &s) != nil || s.Provider == "" {
		return
	}
	// Provider and model are remembered as a pair; mixing a remembered
	// provider with a model meant for another would not resolve.
	c.Provider = NormalizeProvider(s.Provider)
	c.Model = s.Model
}

// SaveState persists the current provider/model (best-effort).
func (c Config) SaveState() error {
	if err := os.MkdirAll(c.DataDir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(State{Provider: c.Provider, Model: c.Model})
	if err != nil {
		return err
	}
	tmp := c.StatePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.StatePath())
}
