# sutracoder

A lean, provider-agnostic agentic coding CLI in Go, built in the style of
opencode and Claude Code. It is one static binary (about 13 MB, CGO-free) that
starts instantly. It runs a bounded **Plan → Act → Observe → Correct** loop
against any OpenAI-compatible or Anthropic endpoint, including:

- local servers: llama.cpp, Ollama, the marg proxy
- pay-as-you-go APIs: DeepInfra, OpenCode Go/Zen, OpenRouter, Groq, Together, Fireworks, DeepSeek, Mistral, Gemini, xAI, Cerebras, OpenAI, Anthropic

**New here? Read the [user guide](docs/USER_GUIDE.md).** It covers setup,
every command and key, providers, keys, configuration, sessions, custom
commands, headless use and troubleshooting.

Features:

- **Interactive TUI:**
  - multi-line input
  - `/` command and `@file` completion
  - streaming markdown, collapsible reasoning and tool output, colored diffs
  - plan sidebar and inline approvals
  - live status bar showing context %, cost and mode
- **Headless mode:** `sutracoder -p "…"` for scripts and pipes.
- **Sessions:** stored in SQLite, with `--continue`/`--resume`, `/undo` of file edits, `/compact`, `/export`.
- **Project instructions:** `AGENTS.md` / `CLAUDE.md` are discovered automatically.
- **Custom slash commands:** reuses opencode and Claude Code command folders.
- **Model metadata:** context limits and prices come from the models.dev catalog, the same cache opencode uses.
- **Text tool mode:** for small local models whose chat template ignores native function calling.

## Install

```sh
go build -o ~/.local/bin/sutracoder ./cmd/sutracoder
# or: goreleaser build --snapshot --clean
```

## Usage

```sh
sutracoder                                   # TUI, connects on first use
sutracoder "fix the failing parser test"     # TUI with a seeded goal
sutracoder -m deepinfra/Qwen/Qwen3-Coder-480B-A35B-Instruct-Turbo
sutracoder --provider opencode-go
sutracoder -c                                # continue the latest session
sutracoder --resume 3fa2                     # resume by id prefix
sutracoder --sessions                        # list sessions
sutracoder -p "summarize internal/agent" -q  # headless, answer on stdout
git diff | sutracoder -p - "review this"     # headless from stdin
sutracoder -p "run the tests and fix them" --yes   # auto-approve (careful)
sutracoder -p /providers                     # slash commands work headless too
```

`--model provider/model` selects the provider as well when the prefix names a
preset or a configured provider. Your last provider/model choice is remembered
in `~/.local/share/sutracoder/state.json`.

### Input

| Input | Action |
|-------|--------|
| text + `Enter` | start a goal or continue the session; while a run is in flight, the text is queued for the next turn |
| `Alt+Enter` / `Ctrl+J` | newline |
| `/cmd …` | slash command (`Tab` completes) |
| `@path` | attach a file or directory listing (`Tab` completes) |
| `!cmd` | run a shell command and add its output to the session context |
| `//text` | send a literal message that starts with `/` |
| `↑` / `↓` | input history (persisted) |

### Keys

| Key | Action |
|-----|--------|
| `Esc` / `Ctrl+S` | stop the current run |
| `Ctrl+C` | stop the run, else clear the input, else press twice to quit |
| `Ctrl+D` | quit (on empty input) |
| `Ctrl+T` / `Ctrl+O` | expand or collapse reasoning / tool output |
| `Ctrl+L` | clear the screen (the session is kept) |
| `PgUp` / `PgDn`, `Shift+↑/↓`, `Ctrl+Home/End` | scroll |
| `y` / `a` / `n` | approve once / always for this session / deny |

### Slash commands

| Command | Action |
|---------|--------|
| `/help` | commands and keys |
| `/status` | provider, model, context, cost, session |
| `/connect [prov[/model]]` (`/provider`) | connect or switch provider |
| `/providers` | list providers and whether each key resolves |
| `/model [id \| prov/id]` | show or switch the model |
| `/models [filter \| refresh]` | list served models (`refresh` re-downloads the models.dev catalog) |
| `/toolmode [native\|text]` | choose the tool-calling protocol |
| `/mode [autonomous\|supervised]` | choose the approval mode |
| `/auth` | check that the credential resolves (it is never printed) |
| `/new`, `/clear` | start a fresh session (`/clear` also wipes the screen) |
| `/sessions`, `/resume <id>`, `/continue` | session history |
| `/retry` | re-run the last message |
| `/undo` | revert file edits from the last message |
| `/compact` | summarize older history to free up context |
| `/cost` | token usage and estimated spend |
| `/diff [path]` | `git diff` of the workspace |
| `/export [file]` | write the transcript to markdown |
| `/init` | analyze the repo and write `AGENTS.md` |
| `/instructions` | list the instruction files that were loaded |
| `/workspace [path]` (`/cd`) | show or set the workspace root |
| `/thinking` | show or hide model reasoning |
| `/config` | show the effective configuration |
| `/commands` | list and reload custom commands |
| `/skills`, `/skill <name> [request]` | list skills / run a request with one loaded |
| `/stop`, `/quit` | stop the run / exit |

Commands that change provider, model, mode or session are refused while a run
is in flight.

### Custom commands

Each markdown file becomes a `/name` command. A file at `sub/name.md` becomes
`/sub:name`. In the file body:

- `$ARGUMENTS` is replaced by all the arguments, and `$1`–`$9` by single ones.
- Optional YAML frontmatter can supply a `description:`.

Folders searched, project first:

- `.sutracoder/commands`, `.opencode/command(s)`, `.claude/commands`
- `~/.config/sutracoder/commands`, `~/.config/opencode/command(s)`, `~/.claude/commands`
- the brand's bundled commands (the stock build ships `/commit`)

### Skills

Agent Skills: folders with a `SKILL.md` (YAML `name` + `description`, then
instructions) in `.sutracoder/skills`, `.claude/skills`, `.agents/skills`,
`~/.config/sutracoder/skills`, `~/.claude/skills`, or bundled with the brand.
Only names and descriptions go into the system prompt; the model pulls a
skill's full text with the `load_skill` tool when a request matches. `/skills`
lists them.

### White-labelling

Name, binary name in help, splash/logo, colors, env prefix, config/data paths,
provider presets and default provider, prompts, defaults, skills and commands
all live in YAML and markdown under [`brand/`](brand/), embedded in the binary.
Overlay another brand at runtime with `--brand-dir <dir>` (or
`SUTRACODER_BRAND_DIR`, or `~/.config/sutracoder/brand/`), or edit `brand/`
and rebuild. See [docs/WHITE_LABEL.md](docs/WHITE_LABEL.md).

### Project instructions

These files are added to the system prompt, in order:

1. `~/.config/sutracoder/AGENTS.md`
2. In each directory from the git root down to the workspace: its `AGENTS.md`, or `CLAUDE.md` if there is no `AGENTS.md`
3. Any `instructions = [...]` files listed in the config

Limits are 24 KB per file and 64 KB in total. `/instructions` shows what was
loaded.

## Providers

| Preset | Endpoint | Key |
|--------|----------|-----|
| `llamacpp` (default) | `http://127.0.0.1:8080/v1` | optional `LLAMACPP_API_KEY` |
| `ollama` | `http://127.0.0.1:11434/v1`, or `$OLLAMA_HOST` | none |
| `marg` | `http://127.0.0.1:8010/v1` | `MARG_AUTH_TOKEN` |
| `deepinfra` | `https://api.deepinfra.com/v1/openai` | `DEEPINFRA_API_KEY` |
| `opencode-go` | `https://opencode.ai/inference/go/openai/v1` | `OPENCODE_API_KEY` |
| `opencode` (Zen) | `https://opencode.ai/inference/openai/v1` | `OPENCODE_API_KEY` |
| `openrouter`, `groq`, `together`, `fireworks`, `deepseek`, `mistral`, `gemini`, `xai`, `cerebras`, `ollama-cloud`, `openai` | OpenAI-compatible | `<NAME>_API_KEY` |
| `anthropic` | Messages API with prompt caching | `ANTHROPIC_API_KEY` |

Any provider id in the models.dev catalog also works by name. So does any
`[providers.<name>]` table in your config.

For local providers, sutracoder first probes `/v1/models` and picks a model:

- **llama.cpp router mode:** the model that is currently loaded. Its context
  size comes from the router's `--ctx-size`.
- **Other servers:** the first model listed.

For each model, sutracoder looks up its context window and output limit in the
models.dev catalog (`~/.cache/opencode/models.json` or
`~/.cache/sutracoder/models.json`). The catalog also provides prices, so
`/cost` can report dollars.

### Credentials

Keys are resolved in this order, and are never logged or printed:

1. The environment variable(s) listed for the provider. Local providers check
   only the environment.
2. The webenv vault: `GET $VAULT_URL/v1/secrets/<context>/<KEY>` with
   `Bearer $VAULT_TOKEN`, trying each context in `vault_contexts` (default
   `["sutracoder", "default"]`) in order.
   - `VAULT_URL` and `VAULT_TOKEN` come from the environment or
     `~/docker/stack/.env`.
   - A vault outage is detected once. After that, sutracoder fails fast instead
     of hanging.

The `api_key` and header values in the config accept secret references:
`env:NAME`, `$NAME`, `vault:context/KEY`, or `vault:KEY` (which tries the
configured contexts).

### Small local models: text tool mode

Some llama.cpp chat templates (Hermes-3 and others) silently drop `tools`.
Sutracoder checks for this when it connects or switches model: if llama.cpp's
`/props` reports `chat_template_caps.supports_tools: false`, text mode turns on
automatically. You can also force it with `/toolmode text`, or with
`tool_mode = "text"` on the provider. In text mode, sutracoder:

- describes the tools in the system prompt
- parses Hermes-style `<tool_call>{…}</tool_call>` blocks from the reply

Even in native mode, small models often write their calls as text instead of
using the API. Sutracoder recovers these automatically, but only when the name
is a tool it actually offered, so ordinary code samples and JSON answers are
left alone. It recognizes:

- Hermes `<tool_call>` blocks
- a reply that is nothing but JSON call objects
- calls inside a code fence
- `tool_name {json}` lines

JSON that looks like a call is held back from the screen until it's classified.
If a model writes a `<tool_response>` itself, inventing a result, that text is
dropped and the model is told to make the real call; this happens at most twice
per message.

Keep native mode as the default. With `qwen2.5-coder:7b` on Ollama, native mode
fixed a test bug in 3 of 4 live runs and text mode in 2 of 4. If a model
ignores tools or keeps writing calls as prose, try `/toolmode text`.

## Configuration

`~/.config/sutracoder/config.toml` (precedence: flags > `SUTRACODER_*` env >
file > defaults). See [`config.example.toml`](config.example.toml).

```toml
provider = "llamacpp"
mode     = "autonomous"     # or "supervised"
max_turns = 100             # per run
max_tokens_budget = 0       # cumulative per run; 0 = unlimited
max_tool_output_bytes = 30720
shell_timeout_sec = 120
# context_limit = 0         # 0 = auto (catalog / server); set to override
vault_contexts = ["sutracoder", "default"]
show_thinking = true

[providers.ollama]
base_url = "http://192.168.0.67:11434/v1"

[providers.mymodal]         # any OpenAI-compatible endpoint
base_url = "https://example--serve.modal.run/v1"
model    = "my-model"
headers  = { "Modal-Key" = "vault:mymodal/MODAL_KEY", "Modal-Secret" = "vault:mymodal/MODAL_SECRET" }
context_limit = 32768
```

Data lives in `~/.local/share/sutracoder/`: the SQLite DB, the diagnostics
log, interaction JSONL, `state.json` (last provider and model) and
`history.jsonl` (input history).

## Safety

- **Path confinement:** every tool path resolves inside the workspace. Paths
  that escape through `..`, `~`, absolute paths or symlinks are rejected.
- **Shell denylist:** dangerous commands always prompt, even in autonomous mode.
  Examples: `sudo`, `rm -rf /`, `mkfs`, `dd`, `git push --force`,
  `git reset --hard`, `curl … | sh`, fork bombs.
- **Supervised mode:** also gates `execute_shell`, `write_file` and `edit_file`.
  Answer `a` to allow one tool for the rest of the session.
- **Shell process control:** shell commands run in their own process group, so a
  timeout or Stop kills the whole tree. Output is capped, keeping the head and
  the tail.
- **Undo checkpoints:** each message records the original files it touches, so
  `/undo` can revert them.
- **Run limits:** each run has turn and token limits. A model that makes
  the identical call three times in a row is warned to change approach.

## Interaction emission

Each tool call is appended as one JSON object per line to
`~/.local/share/sutracoder/interactions/<session>.jsonl` (schema 1, see
`requirements/initial_prompt.md` §3E), and mirrored into the SQLite `turns`
table. Writes are fire-and-forget: a failed write never interrupts the agent
loop.

## Development

```sh
go test ./...        # golden loop, tools, providers, app, TUI
go test -race ./...
go vet ./... && gofmt -l .
```

`third_party/clipboard` is a lazy drop-in for `github.com/atotto/clipboard`
(wired in with `replace` in `go.mod`). The upstream package probes `$PATH` at
init, which took about 0.4 s on WSL with `/mnt/c` on the path.

## Documentation

| Document | For |
|---|---|
| [docs/USER_GUIDE.md](docs/USER_GUIDE.md) | using sutracoder: full guide |
| [docs/WHITE_LABEL.md](docs/WHITE_LABEL.md) | rebranding: the `brand/` folder and `--brand-dir` |
| [brand/](brand/) | the stock brand (YAML, prompts, skills, commands) |
| [config.example.toml](config.example.toml) | a commented configuration |
| [AGENTS.md](AGENTS.md) | rules for working on this codebase |
| [requirements/initial_prompt.md](requirements/initial_prompt.md) | the specification of record |

The spec of record is `requirements/initial_prompt.md`.
