package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sutracoder/internal/agent"
	"sutracoder/internal/branding"
	"sutracoder/internal/catalog"
	"sutracoder/internal/config"
	"sutracoder/internal/provider"
	"sutracoder/internal/skills"
	"sutracoder/internal/vault"
)

// Command is one slash command: a built-in handler or a custom prompt
// template loaded from a markdown file.
type Command struct {
	// Name is the command word without the slash.
	Name string
	// Aliases are alternate words.
	Aliases []string
	// Args is a short argument hint for help and completion.
	Args string
	// Desc is the one-line description.
	Desc string
	// IdleOnly commands are refused while a run is active.
	IdleOnly bool
	// Template is the prompt body of a custom command ($ARGUMENTS, $1…$9).
	Template string
	// Source is the file a custom command came from.
	Source string
	run    func(a *App, args []string, raw string) (string, bool)
}

// CommandInfo is the public view of a command for completion menus.
type CommandInfo struct {
	Name   string
	Args   string
	Desc   string
	Custom bool
}

// builtinCommands returns the built-in command table.
func builtinCommands() []*Command {
	return []*Command{
		{Name: "help", Aliases: []string{"h", "?"}, Desc: "show commands and keys", run: (*App).cmdHelp},
		{Name: "status", Desc: "provider, model, context, cost, session", run: func(a *App, _ []string, _ string) (string, bool) { return a.statusText(), false }},
		{Name: "connect", Aliases: []string{"provider"}, Args: "[provider[/model]]", Desc: "connect or switch provider", IdleOnly: true, run: (*App).cmdConnect},
		{Name: "providers", Desc: "list providers and whether their key resolves", run: (*App).cmdProviders},
		{Name: "model", Args: "[id | provider/id]", Desc: "show or switch model", IdleOnly: true, run: (*App).cmdModel},
		{Name: "models", Args: "[filter | refresh]", Desc: "list models served by the provider", run: (*App).cmdModels},
		{Name: "toolmode", Args: "[native|text]", Desc: "tool-calling protocol (text = for models without native tools)", IdleOnly: true, run: (*App).cmdToolMode},
		{Name: "mode", Args: "[autonomous|supervised]", Desc: "approval mode", IdleOnly: true, run: (*App).cmdMode},
		{Name: "auth", Desc: "check the current credential (never prints it)", run: (*App).cmdAuth},
		{Name: "new", Desc: "start a fresh session", IdleOnly: true, run: (*App).cmdNew},
		{Name: "clear", Desc: "clear the screen and start a fresh session", IdleOnly: true, run: (*App).cmdClear},
		{Name: "sessions", Aliases: []string{"history"}, Desc: "list recent sessions", run: (*App).cmdSessions},
		{Name: "resume", Args: "<id>", Desc: "continue a prior session (id prefix ok)", IdleOnly: true, run: (*App).cmdResume},
		{Name: "continue", Desc: "resume the most recent session", IdleOnly: true, run: (*App).cmdContinue},
		{Name: "retry", Desc: "re-run the last message", IdleOnly: true, run: (*App).cmdRetry},
		{Name: "undo", Desc: "revert file edits from the last message", IdleOnly: true, run: (*App).cmdUndo},
		{Name: "compact", Aliases: []string{"summarize"}, Desc: "summarize older history to free context", IdleOnly: true, run: (*App).cmdCompact},
		{Name: "cost", Aliases: []string{"usage"}, Desc: "token usage and estimated spend", run: (*App).cmdCost},
		{Name: "diff", Args: "[path]", Desc: "show git diff of the workspace", run: (*App).cmdDiff},
		{Name: "export", Args: "[file]", Desc: "write the session transcript to markdown", run: (*App).cmdExport},
		{Name: "init", Desc: "analyze the repo and write AGENTS.md", IdleOnly: true, run: (*App).cmdInit},
		{Name: "instructions", Desc: "list loaded AGENTS.md / CLAUDE.md files", run: (*App).cmdInstructions},
		{Name: "workspace", Aliases: []string{"cd"}, Args: "[path]", Desc: "show or set the workspace root", IdleOnly: true, run: (*App).cmdWorkspace},
		{Name: "thinking", Desc: "toggle showing model reasoning", run: (*App).cmdThinking},
		{Name: "config", Desc: "show the effective configuration", run: (*App).cmdConfig},
		{Name: "commands", Desc: "list (and reload) custom commands", run: (*App).cmdCommands},
		{Name: "skills", Desc: "list available skills", run: (*App).cmdSkills},
		{Name: "skill", Args: "<name> [request]", Desc: "run a request with a skill loaded", IdleOnly: true, run: (*App).cmdSkill},
		{Name: "stop", Desc: "stop the current run", run: (*App).cmdStop},
		{Name: "quit", Aliases: []string{"exit", "q"}, Desc: "exit", run: func(*App, []string, string) (string, bool) { return "bye", true }},
	}
}

// commandTable returns built-ins followed by custom commands (built-ins win
// name clashes), loading custom commands on first use.
func (a *App) commandTable() []*Command {
	a.cmdOnce.Do(a.loadCommands)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.commands
}

// loadCommands (re)builds the command table from built-ins and custom
// command directories.
func (a *App) loadCommands() {
	cmds := builtinCommands()
	taken := map[string]bool{}
	for _, c := range cmds {
		taken[c.Name] = true
		for _, al := range c.Aliases {
			taken[al] = true
		}
	}
	for _, c := range loadCustomCommands(commandSources(a.Workspace())) {
		if !taken[c.Name] {
			taken[c.Name] = true
			cmds = append(cmds, c)
		}
	}
	a.mu.Lock()
	a.commands = cmds
	a.mu.Unlock()
}

// Commands returns every command for completion menus.
func (a *App) Commands() []CommandInfo {
	cmds := a.commandTable()
	out := make([]CommandInfo, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, CommandInfo{Name: c.Name, Args: c.Args, Desc: c.Desc, Custom: c.Template != ""})
	}
	return out
}

// HandleCommand executes one slash command. It returns synchronous feedback
// (empty for async commands that report via the event bus) and a quit flag.
func (a *App) HandleCommand(line string) (string, bool) {
	line = strings.TrimSpace(line)
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", false
	}
	word := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	raw := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
	for _, c := range a.commandTable() {
		if c.Name != word && !contains(c.Aliases, word) {
			continue
		}
		if c.IdleOnly && a.Running() {
			return fmt.Sprintf("/%s is unavailable while running — press esc or /stop first", c.Name), false
		}
		if c.Template != "" {
			a.Submit(expandTemplate(c.Template, raw, fields[1:]))
			return "", false
		}
		return c.run(a, fields[1:], raw)
	}
	return fmt.Sprintf("unknown command /%s — try /help", word), false
}

// ---- built-in handlers ----

func (a *App) cmdHelp(_ []string, _ string) (string, bool) {
	var b strings.Builder
	b.WriteString("commands\n")
	for _, c := range a.commandTable() {
		name := "/" + c.Name
		if c.Args != "" {
			name += " " + c.Args
		}
		desc := c.Desc
		if c.Template != "" {
			desc = "(custom) " + desc
		}
		fmt.Fprintf(&b, "  %-30s %s\n", name, desc)
	}
	b.WriteString(`
input
  !<cmd>           run a shell command; its output joins your next message
  @path            attach a file (or directory listing) to your message
  enter send · alt+enter / ctrl+j newline · tab complete · ↑/↓ history

keys
  esc / ctrl+s     stop the current run      ctrl+c   stop, or quit when idle
  ctrl+t           expand/collapse thinking  ctrl+o   expand/collapse tool output
  ctrl+l           clear screen              pgup/pgdn, shift+↑/↓  scroll
  in approvals:    y allow · a allow for session · n deny`)
	return b.String(), false
}

func (a *App) cmdStop(_ []string, _ string) (string, bool) {
	if a.Stop() {
		return "stopping…", false
	}
	return "nothing is running", false
}

// cmdConnect establishes or switches the provider asynchronously and reports
// the outcome through the event bus so the TUI never blocks on the network.
func (a *App) cmdConnect(args []string, _ string) (string, bool) {
	name, model := a.Provider(), ""
	if len(args) > 0 {
		name, model = splitProviderModel(args[0])
	}
	if name == a.Provider() && model == "" {
		model = a.Model() // reconnecting: keep the current model
	}
	a.runBackground(func(ctx context.Context) error {
		a.emit(agent.Event{Kind: agent.EventSystem, Text: "connecting to " + name + "…"})
		return a.connect(ctx, name, model)
	})
	return "", false
}

// splitProviderModel splits "provider/model" when the prefix names a known
// provider; otherwise returns ("", "").
func splitProviderModel(s string) (string, string) {
	i := strings.Index(s, "/")
	if i <= 0 {
		return config.NormalizeProvider(s), ""
	}
	return config.NormalizeProvider(s[:i]), s[i+1:]
}

func (a *App) cmdProviders(_ []string, _ string) (string, bool) {
	cur := a.Provider()
	var b strings.Builder
	b.WriteString("providers (● current · key: env/vault/none needed)\n")
	for _, n := range a.knownProviders(false) {
		spec, pc, err := a.resolveSpec(n)
		if err != nil {
			continue
		}
		mark := " "
		if n == cur {
			mark = "●"
		}
		keyState := "no key needed"
		if !spec.Local || pc.APIKey != "" {
			// Per-provider timeout: one slow lookup must not starve the rest.
			ctx, cancel := context.WithTimeout(a.baseCtx, 3*time.Second)
			_, src, err := a.resolveKey(ctx, spec, pc)
			cancel()
			if err == nil {
				keyState = "key: " + src.String()
			} else {
				keyState = "key missing (" + strings.Join(spec.KeyEnv, "/") + ")"
			}
		}
		fmt.Fprintf(&b, " %s %-13s %-44s %s\n", mark, n, clip(spec.BaseURL, 44), keyState)
	}
	b.WriteString("connect: /connect <name> or /model <name>/<model-id>\nany models.dev provider id also works (e.g. moonshotai, zai); custom endpoints: [providers.<name>] in config.toml")
	return b.String(), false
}

// cmdModel switches the model. "provider/model" switches both when the
// prefix is a provider and the full string is not itself a served model id.
func (a *App) cmdModel(args []string, _ string) (string, bool) {
	if len(args) == 0 {
		return "model: " + a.displayModel() + "  (list with /models)", false
	}
	want := args[0]
	a.mu.Lock()
	served := a.models
	a.mu.Unlock()
	if prov, model := splitProviderModel(want); model != "" && !contains(served, want) {
		if _, _, err := a.resolveSpec(prov); err == nil && prov != a.Provider() {
			a.runBackground(func(ctx context.Context) error { return a.connect(ctx, prov, model) })
			return "switching to " + prov + " · " + model + "…", false
		}
		if prov == a.Provider() {
			want = model
		}
	}
	if err := a.setModel(a.baseCtx, want); err != nil {
		return "✗ " + err.Error(), false
	}
	if len(served) > 0 && !contains(served, want) {
		return "model set to " + want + " (warning: not in the provider's /models list)", false
	}
	return "model set to " + want, false
}

// cmdModels lists served models (or refreshes the catalog).
func (a *App) cmdModels(args []string, _ string) (string, bool) {
	if len(args) > 0 && args[0] == "refresh" {
		go func() {
			dest := catalog.DefaultPaths()[0]
			a.emit(agent.Event{Kind: agent.EventSystem, Text: "downloading models.dev catalog…"})
			if err := catalog.Refresh(a.baseCtx, dest); err != nil {
				a.emit(agent.Event{Kind: agent.EventSystem, Text: "✗ " + err.Error()})
				return
			}
			c, err := catalog.Load(dest)
			a.mu.Lock()
			if err == nil {
				a.cat = c
			}
			a.mu.Unlock()
			a.emit(agent.Event{Kind: agent.EventSystem, Text: "✓ catalog updated: " + dest})
		}()
		return "", false
	}
	filter := ""
	if len(args) > 0 {
		filter = strings.ToLower(args[0])
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.baseCtx, 15*time.Second)
		defer cancel()
		name := a.Provider()
		var ids []string
		var srcErr error
		a.mu.Lock()
		prov := a.prov
		a.mu.Unlock()
		if prov == nil {
			spec, pc, err := a.resolveSpec(name)
			if err == nil {
				prov, err = a.buildProvider(ctx, spec, pc)
			}
			srcErr = err
		}
		if prov != nil {
			ids, srcErr = listModels(ctx, prov)
		}
		source := "endpoint"
		if len(ids) == 0 {
			spec, pc, _ := a.resolveSpec(name)
			ids = pc.Models
			if cp, ok := a.catalogData().Provider(spec.CatalogKey()); ok && len(ids) == 0 {
				ids = cp.ModelIDs()
			}
			source = "catalog"
		} else {
			a.mu.Lock()
			a.models = ids
			a.mu.Unlock()
		}
		var shown []string
		for _, id := range ids {
			if filter == "" || strings.Contains(strings.ToLower(id), filter) {
				shown = append(shown, id)
			}
		}
		if len(shown) == 0 {
			msg := "no models found for " + name
			if srcErr != nil {
				msg += ": " + shortErr(srcErr)
			}
			a.emit(agent.Event{Kind: agent.EventSystem, Text: msg})
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s models (%s, %d", name, source, len(shown))
		if filter != "" {
			fmt.Fprintf(&b, " matching %q", filter)
		}
		b.WriteString(")\n")
		cur := a.Model()
		const maxShown = 80
		for i, id := range shown {
			if i == maxShown {
				fmt.Fprintf(&b, "  … %d more — narrow with /models <filter>\n", len(shown)-maxShown)
				break
			}
			mark := " "
			if id == cur {
				mark = "●"
			}
			extra := ""
			if m, ok := a.catalogData().Lookup(name, id); ok {
				extra = fmt.Sprintf("  ctx %s", kTokens(m.Context))
				if m.Cost.Input > 0 || m.Cost.Output > 0 {
					extra += fmt.Sprintf("  $%.2f/$%.2f per M", m.Cost.Input, m.Cost.Output)
				}
			}
			fmt.Fprintf(&b, " %s %s%s\n", mark, id, extra)
		}
		b.WriteString("switch with /model <id>")
		a.emit(agent.Event{Kind: agent.EventSystem, Text: b.String()})
	}()
	return "", false
}

// cmdToolMode switches between native function calling and the text
// <tool_call> protocol for the current connection.
func (a *App) cmdToolMode(args []string, _ string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(args) == 0 {
		mode := a.toolMode
		if mode == "" {
			mode = "native"
		}
		return "tool mode: " + mode + " (native = API function calling; text = <tool_call> blocks in the prompt, for models whose template ignores tools)", false
	}
	mode := strings.ToLower(args[0])
	if mode != "native" && mode != "text" {
		return "usage: /toolmode <native|text>", false
	}
	if a.rawProv == nil {
		return "connect first (/connect), then set the tool mode — or set tool_mode in [providers." + a.cfg.Provider + "]", false
	}
	a.toolMode = mode
	a.toolModePinned = true
	a.prov = wrapToolMode(a.rawProv, mode)
	if a.loop != nil {
		a.loop.SetProvider(a.prov)
	}
	return "tool mode set to " + mode, false
}

// cmdMode switches between autonomous and supervised.
func (a *App) cmdMode(args []string, _ string) (string, bool) {
	if len(args) == 0 {
		return "mode: " + a.Mode(), false
	}
	mode := strings.ToLower(args[0])
	if mode != config.ModeAutonomous && mode != config.ModeSupervised {
		return "usage: /mode <autonomous|supervised>", false
	}
	a.mu.Lock()
	a.cfg.Mode = mode
	a.engine.Supervised = mode == config.ModeSupervised
	a.sessionAllow = map[string]bool{}
	a.mu.Unlock()
	return "mode set to " + mode, false
}

// cmdAuth reports whether the current provider's credential resolves,
// without ever printing the secret.
func (a *App) cmdAuth(_ []string, _ string) (string, bool) {
	spec, pc, err := a.resolveSpec(a.Provider())
	if err != nil {
		return "✗ " + err.Error(), false
	}
	ctx, cancel := context.WithTimeout(a.baseCtx, 6*time.Second)
	defer cancel()
	_, src, err := a.resolveKey(ctx, spec, pc)
	switch {
	case err != nil:
		return "✗ " + err.Error() + " — /connect will fail", false
	case src.Kind == "":
		return "provider " + spec.Name + " is local; no key needed (optional: " + strings.Join(spec.KeyEnv, "/") + ")", false
	default:
		return "✓ " + spec.Name + " key resolved from " + src.String(), false
	}
}

// cmdNew discards the active session so the next submit starts fresh.
func (a *App) cmdNew(_ []string, _ string) (string, bool) {
	a.resetSession()
	return "new session — type a goal", false
}

// cmdClear clears the transcript and starts fresh.
func (a *App) cmdClear(_ []string, _ string) (string, bool) {
	a.resetSession()
	a.notifyEvent(agent.Event{Kind: agent.EventClear})
	return "", false
}

func (a *App) resetSession() {
	a.mu.Lock()
	a.loop = nil
	a.shellContext = nil
	a.sessionAllow = map[string]bool{}
	a.mu.Unlock()
	a.engine.ResetSession()
	a.notifyEvent(agent.Event{Kind: agent.EventPlanUpdated})
}

// notifyEvent posts an arbitrary event without blocking the caller.
func (a *App) notifyEvent(ev agent.Event) {
	select {
	case a.events <- ev:
	default:
		go a.emit(ev)
	}
}

// cmdSessions lists recent sessions from the store.
func (a *App) cmdSessions(_ []string, _ string) (string, bool) {
	if a.store == nil {
		return "no session store available", false
	}
	sessions, err := a.store.ListSessions(20)
	if err != nil {
		return "list sessions: " + err.Error(), false
	}
	if len(sessions) == 0 {
		return "no sessions yet — submit a goal to create one", false
	}
	var b strings.Builder
	b.WriteString("recent sessions\n")
	cur := a.SessionID()
	for _, s := range sessions {
		mark := " "
		if s.ID == cur {
			mark = "●"
		}
		fmt.Fprintf(&b, " %s %-8s  %-9s  %s  %s\n", mark, short(s.ID), s.Status, s.CreatedAt.Format("01-02 15:04"), firstLine(s.Goal, 60))
	}
	b.WriteString("resume with /resume <id>")
	return b.String(), false
}

func (a *App) cmdResume(args []string, _ string) (string, bool) {
	if len(args) == 0 {
		return "usage: /resume <session-id>  (see /sessions)", false
	}
	a.Resume(args[0])
	return "", false
}

func (a *App) cmdContinue(_ []string, _ string) (string, bool) {
	if a.store == nil {
		return "no session store available", false
	}
	id, err := a.store.LatestSessionID()
	if err != nil {
		return err.Error(), false
	}
	a.Resume(id)
	return "", false
}

func (a *App) cmdRetry(_ []string, _ string) (string, bool) {
	loop := a.currentLoop()
	if loop == nil || !loop.Active() {
		return "nothing to retry", false
	}
	a.runBackground(func(ctx context.Context) error {
		if err := a.ensureConnected(ctx); err != nil {
			return err
		}
		return loop.Retry(ctx)
	})
	return "retrying…", false
}

func (a *App) cmdUndo(_ []string, _ string) (string, bool) {
	label, files, err := a.engine.Undo()
	if err != nil && len(files) == 0 {
		return err.Error(), false
	}
	msg := fmt.Sprintf("reverted %d file(s) changed by %q:\n  %s", len(files), label, strings.Join(files, "\n  "))
	if err != nil {
		msg += "\nsome files could not be restored: " + err.Error()
	}
	if loop := a.currentLoop(); loop != nil && loop.Active() {
		loop.Inject("[note: the user reverted your file changes from the previous request (" + strings.Join(files, ", ") + "). Re-read files before editing them again.]")
	}
	return msg, false
}

func (a *App) cmdCompact(_ []string, _ string) (string, bool) {
	loop := a.currentLoop()
	if loop == nil || !loop.Active() {
		return "nothing to compact", false
	}
	a.runBackground(func(ctx context.Context) error {
		if err := a.ensureConnected(ctx); err != nil {
			return err
		}
		before, after, err := loop.Compact(ctx)
		if err != nil {
			a.emit(agent.Event{Kind: agent.EventSystem, Text: "✗ compact: " + err.Error()})
			return nil
		}
		a.emit(agent.Event{Kind: agent.EventSystem, Text: fmt.Sprintf("context ~%s → ~%s tokens", kTokens(before), kTokens(after))})
		a.emit(agent.Event{Kind: agent.EventState, State: agent.StateIdle})
		return nil
	})
	return "", false
}

func (a *App) cmdCost(_ []string, _ string) (string, bool) {
	s := a.Status()
	u := s.Usage
	var b strings.Builder
	fmt.Fprintf(&b, "session usage (%s · %s)\n", s.Provider, s.Model)
	fmt.Fprintf(&b, "  input   %s tokens (cached read %s, cache write %s)\n", kTokens(u.PromptTokens), kTokens(u.CacheReadTokens), kTokens(u.CacheWriteTokens))
	fmt.Fprintf(&b, "  output  %s tokens\n", kTokens(u.CompletionTokens))
	fmt.Fprintf(&b, "  context %s / %s\n", kTokens(s.ContextTokens), kTokens(s.ContextLimit))
	if s.Priced {
		fmt.Fprintf(&b, "  cost    ≈ $%.4f (models.dev list prices)", s.CostUSD)
	} else {
		b.WriteString("  cost    unknown (no catalog price for this model — local models are free)")
	}
	return b.String(), false
}

func (a *App) cmdDiff(args []string, _ string) (string, bool) {
	target := ""
	if len(args) > 0 {
		target = " -- " + shellQuote(args[0])
	}
	go func() {
		res := a.engine.RunShell(a.baseCtx, "git --no-pager diff --stat"+target+" && echo && git --no-pager diff"+target, 30*time.Second)
		out := strings.TrimSpace(res.Stdout)
		if out == "" || out == "(no output)" {
			out = "no uncommitted changes"
		}
		a.emit(agent.Event{Kind: agent.EventSystem, Text: out})
	}()
	return "", false
}

func (a *App) cmdExport(args []string, _ string) (string, bool) {
	loop := a.currentLoop()
	if loop == nil || !loop.Active() {
		return "nothing to export", false
	}
	path := ""
	if len(args) > 0 {
		path = args[0]
	} else {
		path = fmt.Sprintf("%s%s.md", branding.Current().Paths.ExportPrefix, short(loop.SessionID()))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.Workspace(), path)
	}
	if err := os.WriteFile(path, []byte(transcriptMarkdown(loop.Goal(), loop.Messages())), 0o644); err != nil {
		return "✗ export: " + err.Error(), false
	}
	return "exported to " + path, false
}

// transcriptMarkdown renders a conversation for /export.
func transcriptMarkdown(goal string, msgs []provider.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s session\n\n**Goal:** %s\n\n", branding.Current().Identity.DisplayName, goal)
	for _, m := range msgs {
		switch m.Role {
		case provider.RoleUser:
			fmt.Fprintf(&b, "## User\n\n%s\n\n", m.Content)
		case provider.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "## Assistant\n\n%s\n\n", m.Content)
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "**→ %s** `%s`\n\n", tc.Name, clip(tc.Arguments, 300))
			}
		case provider.RoleTool:
			fmt.Fprintf(&b, "<details><summary>%s result</summary>\n\n```\n%s\n```\n</details>\n\n", m.Name, clip(m.Content, 4000))
		}
	}
	return b.String()
}

func (a *App) cmdInit(_ []string, _ string) (string, bool) {
	a.Submit(branding.Current().InitPrompt)
	return "", false
}

func (a *App) cmdInstructions(_ []string, _ string) (string, bool) {
	a.mu.Lock()
	extra := a.cfg.Instructions
	a.mu.Unlock()
	files := discoverInstructions(a.Workspace(), extra)
	if len(files) == 0 {
		ins := branding.Current().Instructions
		return fmt.Sprintf("no instruction files found (%s in the repo, %s, or `instructions` in config)",
			strings.Join(ins.FileNames, " / "), filepath.Join(config.GlobalDir(), ins.GlobalFile)), false
	}
	var b strings.Builder
	b.WriteString("instruction files in the system prompt (applied to new/resumed sessions)\n")
	for _, f := range files {
		fmt.Fprintf(&b, "  %s (%s)\n", f.Path, kTokens(len(f.Content)/4)+" tok")
	}
	return strings.TrimSuffix(b.String(), "\n"), false
}

// cmdWorkspace shows or sets the workspace root.
func (a *App) cmdWorkspace(args []string, raw string) (string, bool) {
	if len(args) == 0 {
		return "workspace: " + a.Workspace(), false
	}
	path := raw
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(a.Workspace(), path)
	}
	if err := a.engine.SetRoot(path); err != nil {
		return "✗ " + err.Error(), false
	}
	a.mu.Lock()
	a.cfg.Workspace = a.engine.Root
	a.mu.Unlock()
	a.resetSession()
	a.cmdOnce.Do(func() {}) // ensure the lazy loader never overwrites the reload below
	a.loadCommands()        // project commands follow the workspace
	return "workspace set to " + a.Workspace() + " (new session)", false
}

func (a *App) cmdThinking(_ []string, _ string) (string, bool) {
	a.mu.Lock()
	a.cfg.ShowThinking = !a.cfg.ShowThinking
	on := a.cfg.ShowThinking
	a.mu.Unlock()
	if on {
		return "thinking: shown", false
	}
	return "thinking: hidden", false
}

func (a *App) cmdConfig(_ []string, _ string) (string, bool) {
	a.mu.Lock()
	cfg := a.cfg
	lim := a.limits
	a.mu.Unlock()
	path := cfg.ConfigPath
	if path == "" {
		path = configHint(cfg) + " (not present; using defaults)"
	}
	vaultState := "not configured"
	if vault.Default() != nil {
		vaultState = "configured, contexts " + strings.Join(cfg.VaultContexts, ", ")
	}
	brandDir := branding.Current().Dir
	if brandDir == "" {
		brandDir = "embedded"
	}
	return fmt.Sprintf(`brand      %s (%s)
config     %s
data       %s
provider   %s · model %s
limits     context %s · output %s · max_turns/run %d · tool output %d B · shell timeout %ds
shell      %s
vault      %s
custom     %d provider table(s)`,
		branding.Current().Identity.DisplayName, brandDir, path, cfg.DataDir, cfg.Provider, a.displayModel(), kTokens(lim.ContextLimit), kTokens(lim.MaxOutput),
		cfg.MaxTurns, cfg.MaxToolOutputBytes, cfg.ShellTimeoutSec, cfg.Shell, vaultState, len(cfg.Providers)), false
}

func (a *App) cmdCommands(_ []string, _ string) (string, bool) {
	a.loadCommands()
	var b strings.Builder
	n := 0
	for _, c := range a.commandTable() {
		if c.Template == "" {
			continue
		}
		n++
		fmt.Fprintf(&b, "  /%-24s %s  (%s)\n", c.Name, c.Desc, c.Source)
	}
	if n == 0 {
		c := branding.Current().Commands
		dirs := append(append([]string(nil), c.ProjectDirs...), c.GlobalDirs...)
		return fmt.Sprintf("no custom commands. Add markdown files to %s. Use $ARGUMENTS in the body.", strings.Join(dirs, ", ")), false
	}
	return fmt.Sprintf("custom commands (%d, reloaded)\n%s", n, strings.TrimSuffix(b.String(), "\n")), false
}

// cmdSkills lists the skills offered in this workspace.
func (a *App) cmdSkills(_ []string, _ string) (string, bool) {
	sk := branding.Current().Skills
	if !sk.Enabled {
		return "skills are disabled for this build (brand.yaml skills.enabled)", false
	}
	list := a.Skills()
	if len(list) == 0 {
		dirs := append(append([]string(nil), sk.ProjectDirs...), sk.GlobalDirs...)
		return fmt.Sprintf("no skills. Add <name>/%s folders to %s.", skills.FileName, strings.Join(dirs, ", ")), false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "skills (%d) — the agent loads them on demand; /skill <name> forces one\n", len(list))
	for _, s := range list {
		fmt.Fprintf(&b, "  %-22s %s  (%s)\n", s.Name, firstLine(s.Description, 90), s.Source)
	}
	return strings.TrimSuffix(b.String(), "\n"), false
}

// cmdSkill submits a request with the named skill's instructions attached.
func (a *App) cmdSkill(args []string, raw string) (string, bool) {
	if !branding.Current().Skills.Enabled {
		return "skills are disabled for this build (brand.yaml skills.enabled)", false
	}
	if len(args) == 0 {
		return "usage: /skill <name> [request] — see /skills", false
	}
	s, ok := skills.Find(a.Skills(), args[0])
	if !ok {
		return fmt.Sprintf("unknown skill %q — see /skills", args[0]), false
	}
	text, err := skills.Render(s)
	if err != nil {
		return "✗ skill: " + err.Error(), false
	}
	request := strings.TrimSpace(strings.TrimPrefix(raw, args[0]))
	if request == "" {
		request = "Apply this skill to the current workspace."
	}
	a.Submit(fmt.Sprintf("Use the %s skill for this request. Its instructions:\n\n%s\n%s", s.Name, text, request))
	return "", false
}

// statusText renders the /status report.
func (a *App) statusText() string {
	s := a.Status()
	conn := "not connected"
	if s.Connected {
		conn = "connected"
	}
	state := "idle"
	if s.Running {
		state = "running"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "provider  %s (%s)\n", s.Provider, conn)
	fmt.Fprintf(&b, "model     %s\n", a.displayModel())
	fmt.Fprintf(&b, "mode      %s\n", s.Mode)
	fmt.Fprintf(&b, "workspace %s\n", s.Workspace)
	fmt.Fprintf(&b, "state     %s\n", state)
	fmt.Fprintf(&b, "context   %s / %s\n", kTokens(s.ContextTokens), kTokens(s.ContextLimit))
	fmt.Fprintf(&b, "session   %s  turns %d  tokens in %s out %s", short(s.SessionID), s.Turn, kTokens(s.Usage.PromptTokens), kTokens(s.Usage.CompletionTokens))
	if s.Priced {
		fmt.Fprintf(&b, "  ≈ $%.4f", s.CostUSD)
	}
	return b.String()
}

// displayModel returns the model label, falling back to the provider default.
func (a *App) displayModel() string {
	if m := a.Model(); m != "" {
		return m
	}
	return "(auto: chosen on connect)"
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// shellQuote single-quotes s for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
