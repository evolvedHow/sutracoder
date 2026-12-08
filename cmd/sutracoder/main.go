// Command sutracoder is a lean, provider-agnostic agentic coding CLI in the
// style of opencode / Claude Code. Its name, splash, paths, env prefix,
// provider presets, prompts, theme, skills and commands come from the
// white-label brand (brand/ embedded, overridable with --brand-dir). It launches into a TUI (or runs one prompt
// headless with -p) and drives a Plan-Act-Observe-Correct loop against any
// OpenAI-compatible or Anthropic endpoint: llama.cpp, Ollama, DeepInfra,
// OpenCode Go, OpenRouter, and more. Providers connect lazily, so the tool
// always starts even when no backend is up.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"sutracoder/internal/agent"
	"sutracoder/internal/app"
	"sutracoder/internal/branding"
	"sutracoder/internal/config"
	"sutracoder/internal/diag"
	"sutracoder/internal/provider"
	"sutracoder/internal/store"
	"sutracoder/internal/tui"
)

// version is the CLI version, stamped by goreleaser.
var version = "dev"

func main() {
	code, err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, branding.Current().Identity.Binary+":", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// flags holds parsed command-line options.
type flags struct {
	config, provider, model, baseURL, mode, workspace string
	brandDir                                          string
	resume, systemPrompt, print                       string
	cont, sessions, version, yes, quiet               bool
}

// brandDirArg returns the --brand-dir value from args without consuming
// them: the brand must be loaded before the other flags' help text (which
// names brand paths and presets) is defined.
func brandDirArg(args []string) string {
	for i, a := range args {
		if a == "--" {
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "brand-dir" {
			continue
		}
		if hasVal {
			return val
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// loadBrand resolves and installs the white-label brand: --brand-dir, then
// <PREFIX>_BRAND_DIR, then <config dir>/brand/, over the embedded default.
func loadBrand(args []string) error {
	dir := branding.ResolveDir(brandDirArg(args))
	if dir == "" {
		return nil
	}
	b, err := branding.Load(dir)
	if err != nil {
		return err
	}
	branding.Set(b)
	return nil
}

func parseFlags() flags {
	var f flags
	b := branding.Current()
	presets := provider.PresetNames()
	flag.StringVar(&f.brandDir, "brand-dir", "", "white-label brand folder overlaid on the built-in brand (env "+b.Env("BRAND_DIR")+")")
	flag.StringVar(&f.config, "config", "", "path to the config file (default "+config.DefaultConfigPath()+")")
	flag.StringVar(&f.provider, "provider", "", "provider: "+strings.Join(presets, ", ")+", or any catalog / [providers.*] name (see /providers)")
	flag.StringVar(&f.model, "model", "", "model id, or provider/model")
	flag.StringVar(&f.model, "m", "", "shorthand for --model")
	flag.StringVar(&f.baseURL, "base-url", "", "override the provider base URL")
	flag.StringVar(&f.mode, "mode", "", "autonomous or supervised")
	flag.StringVar(&f.workspace, "workspace", "", "workspace root (default: config or cwd)")
	flag.StringVar(&f.workspace, "C", "", "shorthand for --workspace")
	flag.StringVar(&f.resume, "resume", "", "resume a session by id (prefix ok)")
	flag.BoolVar(&f.cont, "continue", false, "resume the most recent session")
	flag.BoolVar(&f.cont, "c", false, "shorthand for --continue")
	flag.BoolVar(&f.sessions, "sessions", false, "list recent sessions and exit")
	flag.StringVar(&f.systemPrompt, "system-prompt", "", "path to a system prompt file (overrides the built-in)")
	flag.StringVar(&f.print, "p", "", "headless: run this prompt, print the answer, and exit (\"-\" reads stdin)")
	flag.BoolVar(&f.yes, "yes", false, "headless: auto-approve restricted actions (dangerous!)")
	flag.BoolVar(&f.quiet, "q", false, "headless: hide tool activity on stderr")
	flag.BoolVar(&f.version, "version", false, "print version and exit")
	flag.Usage = func() {
		if d := b.Identity.Description; d != "" {
			fmt.Fprintf(os.Stderr, "%s — %s\n\n", b.Identity.DisplayName, d)
		}
		fmt.Fprintf(os.Stderr, "usage: %s [flags] [goal…]\n\n", b.Identity.Binary)
		flag.PrintDefaults()
	}
	flag.Parse()
	return f
}

func run() (int, error) {
	if err := loadBrand(os.Args[1:]); err != nil {
		return 1, err
	}
	f := parseFlags()
	if f.version {
		fmt.Println(branding.Current().Identity.Binary, version)
		return 0, nil
	}

	cfg, err := config.Load(f.config)
	if err != nil {
		return 1, err
	}
	cfg.ApplyState()
	if f.provider != "" {
		cfg.Provider = config.NormalizeProvider(f.provider)
		cfg.Model = ""
	}
	if f.model != "" {
		cfg.Model = f.model
		if f.provider == "" {
			if prov, model, ok := splitModelFlag(f.model, cfg); ok {
				cfg.Provider, cfg.Model = prov, model
			}
		}
	}
	if f.baseURL != "" {
		cfg.BaseURL = f.baseURL
	}
	if f.mode != "" {
		cfg.Mode = f.mode
	}
	if f.workspace != "" {
		cfg.Workspace = f.workspace
	}
	if err := cfg.Validate(); err != nil {
		return 1, err
	}

	log := diag.NewFileLogger(cfg.LogPath())
	log.Info("starting "+branding.Current().Identity.Name, "version", version, "brand_dir", branding.Current().Dir, "provider", cfg.Provider, "mode", cfg.Mode)

	st, err := store.Open(cfg.DBPath(), cfg.InteractionsDir())
	if err != nil {
		return 1, err
	}
	defer func() { _ = st.Close() }()

	if f.sessions {
		return 0, printSessions(st)
	}
	sysPrompt, err := loadSystemPrompt(f.systemPrompt)
	if err != nil {
		return 1, err
	}

	goal := strings.TrimSpace(strings.Join(flag.Args(), " "))
	resumeID := f.resume
	if f.cont && resumeID == "" {
		if resumeID, err = st.LatestSessionID(); err != nil {
			return 1, err
		}
	}

	if f.print != "" {
		text := f.print
		if text == "-" {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return 1, err
			}
			text = string(b)
		}
		if goal != "" {
			text = strings.TrimSpace(text + "\n\n" + goal)
		}
		controller := app.New(cfg, log, st, app.Options{SystemPrompt: sysPrompt, Headless: true, AutoApprove: f.yes})
		defer controller.Shutdown()
		return runHeadless(controller, resumeID, text, f.quiet), nil
	}

	controller := app.New(cfg, log, st, app.Options{SystemPrompt: sysPrompt})
	p := tea.NewProgram(tui.New(tui.Options{
		Controller: controller,
		Events:     controller.Events(),
		Version:    version,
	}), tea.WithAltScreen())

	// Seed a resume or initial goal; runs are asynchronous and their events
	// buffer until the TUI starts consuming them.
	if resumeID != "" {
		controller.Resume(resumeID)
	} else if goal != "" {
		controller.Submit(goal)
	}
	if _, err := p.Run(); err != nil {
		log.Error("tui exited", "err", err)
	}
	controller.Shutdown()
	return 0, nil
}

// splitModelFlag interprets --model provider/model when the prefix names a
// preset or configured provider (model ids themselves often contain "/").
func splitModelFlag(s string, cfg config.Config) (string, string, bool) {
	i := strings.Index(s, "/")
	if i <= 0 {
		return "", "", false
	}
	prov := config.NormalizeProvider(s[:i])
	if _, ok := cfg.Providers[prov]; ok || isPreset(prov) {
		return prov, s[i+1:], true
	}
	return "", "", false
}

// runHeadless executes one prompt without the TUI: the answer streams to
// stdout, tool activity to stderr. Returns the process exit code.
func runHeadless(c *app.App, resumeID, text string, quiet bool) int {
	if resumeID != "" {
		c.Resume(resumeID)
		if !drain(c, quiet) {
			return 1
		}
	}
	trimmed := strings.TrimSpace(text)
	switch {
	case strings.HasPrefix(trimmed, "//"):
		text = trimmed[1:] // escaped literal slash: send as a message
	case strings.HasPrefix(trimmed, "/"):
		// Slash commands run directly, as in the TUI; a custom-command
		// template starts a run, which is then drained like any prompt.
		out, _ := c.HandleCommand(trimmed)
		if out != "" {
			fmt.Println(out)
		}
		if c.Running() && !drain(c, quiet) {
			return 1
		}
		return 0
	}
	c.Submit(text)
	if !drain(c, quiet) {
		return 1
	}
	return 0
}

// drain prints events until the current run ends; reports success.
func drain(c *app.App, quiet bool) bool {
	ok := true
	midLine := false
	for ev := range c.Events() {
		switch ev.Kind {
		case agent.EventStreamDelta:
			fmt.Print(ev.Text)
			midLine = !strings.HasSuffix(ev.Text, "\n")
		case agent.EventAssistantText:
			if midLine {
				fmt.Println()
				midLine = false
			}
		case agent.EventToolStart:
			if !quiet {
				fmt.Fprintf(os.Stderr, "→ %s %s\n", ev.ToolName, clip(compactJSON(ev.ToolArgs), 120))
			}
		case agent.EventToolEnd:
			if !quiet && ev.Result.Status != "SUCCESS" {
				fmt.Fprintf(os.Stderr, "  ✗ %s: %s\n", ev.Result.Status, clip(failureDetail(ev.Result.Stderr, ev.Result.Stdout), 200))
			}
		case agent.EventError:
			if ev.Err != nil {
				label := "warning:" // transient: the loop retries
				if ev.Fatal {
					label, ok = "error:", false
				}
				fmt.Fprintln(os.Stderr, label, ev.Err)
			}
		case agent.EventSystem:
			if !quiet {
				fmt.Fprintln(os.Stderr, ev.Text)
			}
		case agent.EventApproval:
			// Headless apps never prompt; this is defensive.
			ev.Approval.Reply <- agent.Deny
		case agent.EventRunEnd:
			if midLine {
				fmt.Println()
			}
			var lim agent.ErrLimit
			if ev.Err != nil && !errors.As(ev.Err, &lim) {
				ok = false
			}
			return ok
		}
	}
	return ok
}

// failureDetail picks the most useful one-line reason for a failed tool:
// stderr, else the last non-empty line of stdout (many tools report there).
func failureDetail(stderr, stdout string) string {
	if s := strings.TrimSpace(stderr); s != "" {
		return strings.Join(strings.Fields(s), " ")
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// compactJSON renders tool arguments on one line (models often pretty-print).
func compactJSON(raw []byte) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) == nil {
		return b.String()
	}
	return strings.Join(strings.Fields(string(raw)), " ")
}

// clip truncates s to n bytes with an ellipsis.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func loadSystemPrompt(path string) (string, error) {
	if path == "" {
		return branding.Current().SystemPrompt, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read system prompt: %w", err)
	}
	return string(b), nil
}

func printSessions(st *store.Store) error {
	sessions, err := st.ListSessions(30)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Println("no sessions yet")
		return nil
	}
	fmt.Printf("%-10s  %-10s  %-16s  %s\n", "ID", "STATUS", "CREATED", "GOAL")
	for _, s := range sessions {
		goal := strings.ReplaceAll(s.Goal, "\n", " ")
		if r := []rune(goal); len(r) > 60 {
			goal = string(r[:60]) + "…"
		}
		fmt.Printf("%-10s  %-10s  %-16s  %s\n", s.ID[:min(8, len(s.ID))], s.Status, s.CreatedAt.Format("2006-01-02 15:04"), goal)
	}
	return nil
}

// isPreset reports whether name is a built-in provider.
func isPreset(name string) bool {
	_, ok := provider.Preset(name)
	return ok
}
