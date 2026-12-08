// Package branding loads the white-label brand: identity, paths, splash,
// runtime defaults, prompts, provider presets, theme, skills and commands.
//
// The default brand is the repo's brand/ folder, embedded at build time. A
// runtime brand folder (--brand-dir, <PREFIX>_BRAND_DIR, or
// <config dir>/brand/) is overlaid on top: YAML keys it sets win, files it
// provides (prompts, logo, skills, commands) shadow the embedded ones, and
// everything else falls back to the embedded default.
//
// The resolved brand is process-wide and read-only after startup: main calls
// Set once before anything else runs, and every package reads Current().
package branding

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"

	brandassets "sutracoder/brand"
)

// Brand file names inside a brand folder.
const (
	// BrandFile holds identity, paths, splash, defaults and feature settings.
	BrandFile = "brand.yaml"
	// ProvidersFile holds the provider presets.
	ProvidersFile = "providers.yaml"
	// ThemeFile holds the TUI colors.
	ThemeFile = "theme.yaml"
	// OverrideDirName is the brand folder auto-discovered in the config dir.
	OverrideDirName = "brand"
)

// Identity names the product.
type Identity struct {
	// Name is the machine name (lower-case): it seeds binary, env prefix and paths.
	Name string `yaml:"name"`
	// DisplayName is how the product refers to itself ("" = capitalised Name).
	DisplayName string `yaml:"display_name"`
	// Binary is the command name used in usage/help text.
	Binary string `yaml:"binary"`
	// Tagline is a short slogan, available as {{tagline}}.
	Tagline string `yaml:"tagline"`
	// Description is a one-line product description (usage text).
	Description string `yaml:"description"`
	// Author is credited on the splash via {{author}}.
	Author string `yaml:"author"`
	// Homepage is a product URL, available as {{homepage}}.
	Homepage string `yaml:"homepage"`
}

// Paths names the on-disk locations the product uses.
type Paths struct {
	// ConfigDir is the folder name under $XDG_CONFIG_HOME.
	ConfigDir string `yaml:"config_dir"`
	// ConfigFile is the user config file name inside ConfigDir.
	ConfigFile string `yaml:"config_file"`
	// DataDir is the folder name under $XDG_DATA_HOME.
	DataDir string `yaml:"data_dir"`
	// ProjectDir is the per-project folder at a workspace root.
	ProjectDir string `yaml:"project_dir"`
	// DBFile is the SQLite file name inside the data dir.
	DBFile string `yaml:"db_file"`
	// LogFile is the diagnostics log name inside the data dir.
	LogFile string `yaml:"log_file"`
	// TempPrefix prefixes temp files used for atomic writes.
	TempPrefix string `yaml:"temp_prefix"`
	// ExportPrefix prefixes default /export file names.
	ExportPrefix string `yaml:"export_prefix"`
}

// Splash configures the TUI opening screen and input box.
type Splash struct {
	// Logo is the inline wordmark text.
	Logo string `yaml:"logo"`
	// LogoFile is a brand-folder-relative file that replaces Logo when set.
	LogoFile string `yaml:"logo_file"`
	// ShowVersion stamps the version under the logo.
	ShowVersion bool `yaml:"show_version"`
	// Credit is the line under the logo ("" hides it).
	Credit string `yaml:"credit"`
	// Lines are extra splash lines after the credit.
	Lines []string `yaml:"lines"`
	// Placeholder is the empty input box hint.
	Placeholder string `yaml:"placeholder"`
	// Prompt is the input prompt marker.
	Prompt string `yaml:"prompt"`
	// Starting is the status-bar text before anything connects.
	Starting string `yaml:"starting"`
}

// Defaults are the brand's runtime defaults (config.toml keys win).
type Defaults struct {
	// Mode is "autonomous" or "supervised".
	Mode string `yaml:"mode"`
	// MaxTurns caps provider calls per run.
	MaxTurns int `yaml:"max_turns"`
	// MaxTokensBudget caps cumulative tokens per run (0 = unlimited).
	MaxTokensBudget int `yaml:"max_tokens_budget"`
	// MaxToolOutputBytes caps every tool's output.
	MaxToolOutputBytes int `yaml:"max_tool_output_bytes"`
	// ShellTimeoutSec bounds execute_shell.
	ShellTimeoutSec int `yaml:"shell_timeout_sec"`
	// ContextLimit is the context window (0 = auto).
	ContextLimit int `yaml:"context_limit"`
	// MaxOutputTokens caps each completion (0 = auto).
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// Temperature controls sampling (0 = provider default).
	Temperature float64 `yaml:"temperature"`
	// ShowThinking renders streamed reasoning.
	ShowThinking bool `yaml:"show_thinking"`
	// Shell is the execute_shell interpreter ("" = bash on $PATH, else sh).
	Shell string `yaml:"shell"`
	// Instructions are extra instruction files for every session.
	Instructions []string `yaml:"instructions"`
}

// PromptFiles are brand-folder-relative prompt files.
type PromptFiles struct {
	// System is the base system prompt.
	System string `yaml:"system"`
	// Init is the /init request.
	Init string `yaml:"init"`
	// Compact is the history summarizer's system prompt.
	Compact string `yaml:"compact"`
	// Skills is the preamble of the skills section of the system prompt.
	Skills string `yaml:"skills"`
}

// Instructions configures AGENTS.md-style instruction discovery.
type Instructions struct {
	// FileNames are per-directory instruction files, in preference order.
	FileNames []string `yaml:"file_names"`
	// GlobalFile is the instruction file inside the config dir.
	GlobalFile string `yaml:"global_file"`
	// MaxFileBytes clips one instruction file.
	MaxFileBytes int `yaml:"max_file_bytes"`
	// MaxTotalBytes caps all instruction files together.
	MaxTotalBytes int `yaml:"max_total_bytes"`
	// MaxMentionBytes clips an @file attachment.
	MaxMentionBytes int `yaml:"max_mention_bytes"`
}

// SearchDirs configures where markdown commands or skills are found.
type SearchDirs struct {
	// Bundled ships the brand folder's own commands/ or skills/.
	Bundled bool `yaml:"bundled"`
	// ProjectDirs are workspace-relative folders, scanned first.
	ProjectDirs []string `yaml:"project_dirs"`
	// GlobalDirs are absolute or ~-relative folders.
	GlobalDirs []string `yaml:"global_dirs"`
}

// Skills configures Agent Skills discovery.
type Skills struct {
	SearchDirs `yaml:",inline"`
	// Enabled turns the skills feature (load_skill tool, /skills) on.
	Enabled bool `yaml:"enabled"`
	// Allow, when non-empty, limits the offered skills to these names.
	Allow []string `yaml:"allow"`
	// Deny hides these skills.
	Deny []string `yaml:"deny"`
	// MaxBytes clips a loaded SKILL.md or resource file.
	MaxBytes int `yaml:"max_bytes"`
}

// Offered reports whether a skill name passes the allow/deny lists.
func (s Skills) Offered(name string) bool {
	for _, d := range s.Deny {
		if strings.EqualFold(d, name) {
			return false
		}
	}
	if len(s.Allow) == 0 {
		return true
	}
	for _, a := range s.Allow {
		if strings.EqualFold(a, name) {
			return true
		}
	}
	return false
}

// Tools holds tool output caps and safety additions.
type Tools struct {
	// ReadDefaultLines is how many lines read_file returns without a range.
	ReadDefaultLines int `yaml:"read_default_lines"`
	// GrepMaxResults caps grep_search matches.
	GrepMaxResults int `yaml:"grep_max_results"`
	// GlobMaxResults caps glob matches.
	GlobMaxResults int `yaml:"glob_max_results"`
	// LsMaxEntries caps ls_recursive entries.
	LsMaxEntries int `yaml:"ls_max_entries"`
	// MaxCheckpoints bounds undo history.
	MaxCheckpoints int `yaml:"max_checkpoints"`
	// SkipDirs are directory names pruned from searches and trees.
	SkipDirs []string `yaml:"skip_dirs"`
	// ShellConfirmPatterns are extra regexps that force shell confirmation.
	ShellConfirmPatterns []string `yaml:"shell_confirm_patterns"`

	skipSet      map[string]bool
	confirmRegex []*regexp.Regexp
}

// SkipDir reports whether a directory name is pruned from searches.
func (t Tools) SkipDir(name string) bool { return t.skipSet[name] }

// ConfirmRegexps returns the compiled extra shell confirmation patterns.
func (t Tools) ConfirmRegexps() []*regexp.Regexp { return t.confirmRegex }

// Agent holds agent-loop tuning.
type Agent struct {
	// CompactRatio is the context fill fraction that triggers compaction.
	CompactRatio float64 `yaml:"compact_ratio"`
	// CompactKeepRecent is the minimum number of recent messages kept raw.
	CompactKeepRecent int `yaml:"compact_keep_recent"`
	// ProviderRetries bounds transient-error retries per turn.
	ProviderRetries int `yaml:"provider_retries"`
}

// Preset is one built-in provider from providers.yaml.
type Preset struct {
	// Kind is the wire protocol: openai or anthropic.
	Kind string `yaml:"kind"`
	// BaseURL is the API root.
	BaseURL string `yaml:"base_url"`
	// KeyEnv lists env vars / vault keys that may hold the API key.
	KeyEnv []string `yaml:"key_env"`
	// Local marks an endpoint on this machine/LAN (key optional, probed).
	Local bool `yaml:"local"`
	// DefaultModel is used when none is configured ("" = discover).
	DefaultModel string `yaml:"default_model"`
	// CatalogID is the models.dev id when it differs from the name.
	CatalogID string `yaml:"catalog_id"`
	// Headers are extra request headers (values may be secret references).
	Headers map[string]string `yaml:"headers"`
	// NoStreamUsage omits stream_options for backends that reject it.
	NoStreamUsage bool `yaml:"no_stream_usage"`
	// Flavor enables server-specific probing: "llamacpp" or "ollama".
	Flavor string `yaml:"flavor"`
	// HostEnv names an env var holding "host:port" that replaces BaseURL.
	HostEnv string `yaml:"host_env"`
	// Description is a one-line summary for /providers.
	Description string `yaml:"description"`
	// Hint is appended to "cannot reach" errors for local providers.
	Hint string `yaml:"hint"`
	// Disabled drops the preset (used by overrides).
	Disabled bool `yaml:"disabled"`
}

// Providers is the parsed providers.yaml.
type Providers struct {
	// Default is the provider used when nothing else picks one.
	Default string `yaml:"default"`
	// Aliases maps alternate spellings to canonical names.
	Aliases map[string]string `yaml:"aliases"`
	// Presets are the built-in providers by name.
	Presets map[string]Preset `yaml:"presets"`
}

// Theme is the parsed theme.yaml.
type Theme struct {
	// Colors maps a semantic role to an ANSI-256 number or hex color.
	Colors map[string]string `yaml:"colors"`
}

// Color returns the color for role, or "" when unset.
func (t Theme) Color(role string) string { return t.Colors[role] }

// Brand is the fully-resolved brand.
type Brand struct {
	Identity      Identity     `yaml:"identity"`
	EnvPrefix     string       `yaml:"env_prefix"`
	Paths         Paths        `yaml:"paths"`
	Splash        Splash       `yaml:"splash"`
	UserAgent     string       `yaml:"user_agent"`
	VaultContexts []string     `yaml:"vault_contexts"`
	Defaults      Defaults     `yaml:"defaults"`
	Prompts       PromptFiles  `yaml:"prompts"`
	Instructions  Instructions `yaml:"instructions"`
	Commands      SearchDirs   `yaml:"commands"`
	Skills        Skills       `yaml:"skills"`
	Tools         Tools        `yaml:"tools"`
	Agent         Agent        `yaml:"agent"`

	// Providers is the parsed providers.yaml.
	Providers Providers `yaml:"-"`
	// Theme is the parsed theme.yaml.
	Theme Theme `yaml:"-"`

	// SystemPrompt, InitPrompt, CompactPrompt and SkillsPrompt are the
	// loaded, placeholder-expanded prompt texts.
	SystemPrompt  string `yaml:"-"`
	InitPrompt    string `yaml:"-"`
	CompactPrompt string `yaml:"-"`
	SkillsPrompt  string `yaml:"-"`
	// Logo is the resolved splash wordmark.
	Logo string `yaml:"-"`
	// Dir is the runtime override folder ("" = embedded brand only).
	Dir string `yaml:"-"`

	layers []fs.FS // override first, embedded last
}

// Layer is one source of bundled brand files.
type Layer struct {
	// FS is the file system rooted at the brand folder.
	FS fs.FS
	// Label names the layer for display ("embedded" or the folder path).
	Label string
}

// Layers returns the brand file sources, override first.
func (b *Brand) Layers() []Layer {
	out := make([]Layer, 0, len(b.layers))
	for i, l := range b.layers {
		label := "embedded"
		if i == 0 && b.Dir != "" {
			label = b.Dir
		}
		out = append(out, Layer{FS: l, Label: label})
	}
	return out
}

// ReadFile reads a brand-folder-relative file from the first layer that has it.
func (b *Brand) ReadFile(rel string) ([]byte, error) {
	rel = path.Clean(filepath.ToSlash(rel))
	for _, l := range b.layers {
		if data, err := fs.ReadFile(l, rel); err == nil {
			return data, nil
		}
	}
	return nil, fmt.Errorf("brand file %s: %w", rel, fs.ErrNotExist)
}

// Env returns the env var name for key under the brand prefix (KEY → PREFIX_KEY).
func (b *Brand) Env(key string) string { return b.EnvPrefix + "_" + key }

// ConfigHome returns the absolute brand config folder (XDG aware).
func (b *Brand) ConfigHome() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, b.Paths.ConfigDir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", b.Paths.ConfigDir)
}

// DataHome returns the absolute brand data folder (XDG aware).
func (b *Brand) DataHome() string {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, b.Paths.DataDir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return b.Paths.ProjectDir
	}
	return filepath.Join(home, ".local", "share", b.Paths.DataDir)
}

// ExpandDir resolves a configured search folder: "~/" becomes the home dir;
// a relative path is joined to root (pass "" for global folders, where
// relative paths are kept as-is).
func ExpandDir(dir, root string) string {
	if strings.HasPrefix(dir, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, dir[2:])
		}
		return ""
	}
	if root != "" && !filepath.IsAbs(dir) {
		return filepath.Join(root, dir)
	}
	return dir
}

var current atomic.Pointer[Brand]

// Current returns the active brand, loading the embedded default on first use.
func Current() *Brand {
	if b := current.Load(); b != nil {
		return b
	}
	b, err := Load("")
	if err != nil {
		// The embedded brand is part of the build; failing to parse it is a
		// programming error that the package tests catch.
		panic(fmt.Sprintf("embedded brand: %v", err))
	}
	current.CompareAndSwap(nil, b)
	return current.Load()
}

// Set installs b as the active brand. Call it once at startup.
func Set(b *Brand) { current.Store(b) }

// ResolveDir picks the runtime brand folder: the explicit flag value, then
// <PREFIX>_BRAND_DIR (prefix of the embedded brand), then <config
// dir>/brand when it exists. "" means the embedded brand only.
func ResolveDir(flagDir string) string {
	if flagDir != "" {
		return flagDir
	}
	def := Current()
	if v := strings.TrimSpace(os.Getenv(def.Env("BRAND_DIR"))); v != "" {
		return v
	}
	if h := def.ConfigHome(); h != "" {
		p := filepath.Join(h, OverrideDirName)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return ""
}

// Load builds a brand from the embedded default overlaid with dir ("" =
// embedded only).
func Load(dir string) (*Brand, error) {
	var layers []fs.FS
	if dir != "" {
		st, err := os.Stat(dir)
		if err != nil {
			return nil, fmt.Errorf("brand dir: %w", err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("brand dir %s is not a directory", dir)
		}
		layers = append(layers, os.DirFS(dir))
	}
	layers = append(layers, brandassets.FS)
	return load(layers, dir)
}

// load decodes and merges the brand files of layers (override first).
func load(layers []fs.FS, dir string) (*Brand, error) {
	b := &Brand{layers: layers, Dir: dir}
	// Decode the embedded (last) layer first, then each override on top.
	for i := len(layers) - 1; i >= 0; i-- {
		if err := decodeInto(layers[i], BrandFile, b); err != nil {
			return nil, err
		}
		var p Providers
		if err := decodeInto(layers[i], ProvidersFile, &p); err != nil {
			return nil, err
		}
		mergeProviders(&b.Providers, p)
		var t Theme
		if err := decodeInto(layers[i], ThemeFile, &t); err != nil {
			return nil, err
		}
		if b.Theme.Colors == nil {
			b.Theme.Colors = map[string]string{}
		}
		for k, v := range t.Colors {
			b.Theme.Colors[k] = v
		}
	}
	if err := b.finish(); err != nil {
		return nil, err
	}
	return b, nil
}

// decodeInto decodes name from fsys on top of out; a missing file is skipped.
func decodeInto(fsys fs.FS, name string, out any) error {
	data, err := fs.ReadFile(fsys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	if err := yaml.Unmarshal(data, out); err != nil {
		return fmt.Errorf("parse %s: %w", name, err)
	}
	return nil
}

// mergeProviders overlays src on dst: default replaces, aliases merge, a
// preset replaces the one of the same name, and disabled presets are dropped.
func mergeProviders(dst *Providers, src Providers) {
	if src.Default != "" {
		dst.Default = src.Default
	}
	if dst.Aliases == nil {
		dst.Aliases = map[string]string{}
	}
	for k, v := range src.Aliases {
		dst.Aliases[strings.ToLower(k)] = strings.ToLower(v)
	}
	if dst.Presets == nil {
		dst.Presets = map[string]Preset{}
	}
	for name, p := range src.Presets {
		name = strings.ToLower(name)
		if p.Disabled {
			delete(dst.Presets, name)
			continue
		}
		dst.Presets[name] = p
	}
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// finish derives defaults, expands placeholders, loads prompt files and
// validates the result.
func (b *Brand) finish() error {
	id := &b.Identity
	id.Name = strings.TrimSpace(id.Name)
	if !nameRe.MatchString(id.Name) {
		return fmt.Errorf("brand identity.name %q must be lower-case letters, digits, '.', '_' or '-'", id.Name)
	}
	if id.DisplayName == "" {
		id.DisplayName = strings.ToUpper(id.Name[:1]) + id.Name[1:]
	}
	if b.EnvPrefix == "" {
		b.EnvPrefix = strings.ToUpper(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(id.Name, "_"))
	}

	// Identity first (it may reference {{name}}), then everything else.
	r := strings.NewReplacer("{{name}}", id.Name)
	for _, s := range []*string{&id.DisplayName, &id.Binary, &id.Tagline, &id.Description, &id.Author, &id.Homepage} {
		*s = r.Replace(*s)
	}
	if id.Binary == "" {
		id.Binary = id.Name
	}
	p := &b.Paths
	for _, s := range []*string{&p.ConfigDir, &p.ConfigFile, &p.DataDir, &p.ProjectDir, &p.DBFile, &p.LogFile, &p.TempPrefix, &p.ExportPrefix} {
		*s = r.Replace(*s)
	}
	if id.Author == "" && strings.Contains(b.Splash.Credit, "{{author}}") {
		b.Splash.Credit = "" // nobody to credit
	}
	r = b.replacer()
	for _, s := range []*string{&b.Splash.Credit, &b.Splash.Placeholder, &b.Splash.Prompt, &b.Splash.Starting, &b.UserAgent} {
		*s = r.Replace(*s)
	}
	expandAll(r, b.Splash.Lines)
	expandAll(r, b.VaultContexts)
	expandAll(r, b.Commands.ProjectDirs)
	expandAll(r, b.Commands.GlobalDirs)
	expandAll(r, b.Skills.ProjectDirs)
	expandAll(r, b.Skills.GlobalDirs)

	b.Logo = strings.TrimRight(b.Splash.Logo, "\n")
	if b.Splash.LogoFile != "" {
		data, err := b.ReadFile(b.Splash.LogoFile)
		if err != nil {
			return err
		}
		b.Logo = strings.TrimRight(string(data), "\n")
	}
	var err error
	load := func(dst *string, rel, what string) {
		if err != nil || rel == "" {
			return
		}
		var data []byte
		if data, err = b.ReadFile(rel); err != nil {
			err = fmt.Errorf("prompts.%s: %w", what, err)
			return
		}
		*dst = r.Replace(string(data))
	}
	load(&b.SystemPrompt, b.Prompts.System, "system")
	load(&b.InitPrompt, b.Prompts.Init, "init")
	load(&b.CompactPrompt, b.Prompts.Compact, "compact")
	load(&b.SkillsPrompt, b.Prompts.Skills, "skills")
	if err != nil {
		return err
	}

	b.Tools.skipSet = make(map[string]bool, len(b.Tools.SkipDirs))
	for _, d := range b.Tools.SkipDirs {
		b.Tools.skipSet[d] = true
	}
	b.Tools.confirmRegex = nil
	for _, pat := range b.Tools.ShellConfirmPatterns {
		re, cerr := regexp.Compile(pat)
		if cerr != nil {
			return fmt.Errorf("tools.shell_confirm_patterns %q: %w", pat, cerr)
		}
		b.Tools.confirmRegex = append(b.Tools.confirmRegex, re)
	}
	return b.validate()
}

// replacer expands the documented {{placeholders}}.
func (b *Brand) replacer() *strings.Replacer {
	id := b.Identity
	return strings.NewReplacer(
		"{{name}}", id.Name,
		"{{display_name}}", id.DisplayName,
		"{{binary}}", id.Binary,
		"{{author}}", id.Author,
		"{{tagline}}", id.Tagline,
		"{{homepage}}", id.Homepage,
		"{{project_dir}}", b.Paths.ProjectDir,
		"{{config_home}}", b.ConfigHome(),
	)
}

func expandAll(r *strings.Replacer, xs []string) {
	for i := range xs {
		xs[i] = r.Replace(xs[i])
	}
}

// validate checks invariants that would otherwise fail obscurely later.
func (b *Brand) validate() error {
	switch b.Defaults.Mode {
	case "autonomous", "supervised":
	default:
		return fmt.Errorf("brand defaults.mode %q: want autonomous or supervised", b.Defaults.Mode)
	}
	if b.Defaults.MaxTurns <= 0 {
		return fmt.Errorf("brand defaults.max_turns must be positive")
	}
	if b.Providers.Default == "" {
		return fmt.Errorf("providers.yaml: default must name a provider")
	}
	for name, p := range b.Providers.Presets {
		switch p.Kind {
		case "", "openai", "anthropic":
		default:
			return fmt.Errorf("providers.yaml presets.%s: unknown kind %q (want openai or anthropic)", name, p.Kind)
		}
		switch p.Flavor {
		case "", "llamacpp", "ollama":
		default:
			return fmt.Errorf("providers.yaml presets.%s: unknown flavor %q (want llamacpp or ollama)", name, p.Flavor)
		}
	}
	if b.Paths.ConfigDir == "" || b.Paths.DataDir == "" || b.Paths.ConfigFile == "" || b.Paths.DBFile == "" || b.Paths.LogFile == "" {
		return fmt.Errorf("brand paths: config_dir, config_file, data_dir, db_file and log_file must be set")
	}
	if b.SystemPrompt == "" {
		return fmt.Errorf("brand prompts.system is empty")
	}
	for role, c := range b.Theme.Colors {
		if !colorRe.MatchString(c) {
			return fmt.Errorf("theme.yaml colors.%s: %q is not an ANSI-256 number or #rrggbb", role, c)
		}
	}
	return nil
}

var colorRe = regexp.MustCompile(`^(\d{1,3}|#[0-9a-fA-F]{6}|#[0-9a-fA-F]{3})$`)
