# Sutracoder — Project Rules

## Stack exception

This project does **not** follow the codebox Python/FastAPI backend defaults.

- **Branding (white-label):** everything user-visible is data in `brand/` (embedded via `go:embed`, loaded by `internal/branding`, overlaid by `--brand-dir` / `<PREFIX>_BRAND_DIR` / `<config dir>/brand/`): identity and binary name, env prefix, config/data/project paths, splash wordmark (plain-text boxed block letters in `splash.logo`; no bitmap logo), theme colors, provider presets and default (`brand/providers.yaml`), prompts (`brand/prompts/`), runtime defaults, tool limits, bundled skills and commands. Never hardcode a product name, path, env var name, color or preset in Go: read `branding.Current()`. The stock brand must reproduce `sutracoder` exactly (`internal/branding` tests pin it). The Go module path stays `sutracoder`. Reference: `docs/WHITE_LABEL.md`.
- **Language:** Go 1.26+ (static binary, CGO-free; `modernc.org/sqlite`). Dependency tree requires a 1.26 toolchain.
- **TUI:** Bubble Tea / Lip Gloss / Bubbles.
- **LLM access:** `net/http` behind a `Provider` interface with two wire adapters (OpenAI-compatible, Anthropic Messages). Providers are data, not code: presets live in `brand/providers.yaml` (llamacpp default, ollama, marg, deepinfra, opencode-go, opencode, openrouter, groq, together, fireworks, deepseek, mistral, gemini, xai, cerebras, ollama-cloud, openai, anthropic); anything else resolves via `[providers.<name>]` config tables or the models.dev catalog. Default provider is **`llamacpp`** at `http://127.0.0.1:8080/v1` (router mode; models discovered from `/v1/models`, no key by default). Add a provider by adding a preset, not a new adapter, unless the wire protocol differs. Server-specific behaviour keys off a preset's `flavor` (llamacpp, ollama), never its name.
- **Package management:** Go modules only — no `uv`, no `pyproject.toml`, no `requirements.txt`.
- **APIs:** CLI + library, not FastAPI endpoints. Each tool and provider adapter still carries full doc comments (Go style).
- **Formatting/linting:** `gofmt` + `go vet` + `golangci-lint` in place of Ruff.

## Secrets

- API keys come from the provider's env vars first (local providers: env only), then the webenv vault: `GET $VAULT_URL/v1/secrets/<context>/<KEY>` with `Bearer $VAULT_TOKEN`, trying contexts `sutracoder` then `default` (config `vault_contexts`; always explicit, no implicit fallback). `VAULT_URL`/`VAULT_TOKEN` come from env or `~/docker/stack/.env`. Config `api_key` / header values are references (`env:NAME`, `vault:ctx/KEY`), never literal secrets. Never hardcode, log, or commit keys.

## Scope

- Spec of record: `requirements/initial_prompt.md`. Change the spec before the code diverges from it.
- User docs: `README.md` (overview) and `docs/USER_GUIDE.md` (full guide). Any change to commands, keys, flags, config keys, brand keys, providers or file locations updates the guide (and `docs/WHITE_LABEL.md` for brand keys) in the same change.
- Headless-first: the `AgentLoop` and its golden tests are the source of truth; the TUI (`internal/tui`) and headless `-p` mode are thin consumers of `app` events. Slash commands live in the `internal/app/commands.go` registry so both surfaces share them.
- Skills follow the Agent Skills format (`<name>/SKILL.md` with `name`/`description` frontmatter), live in `internal/skills`, are advertised in the system prompt and loaded on demand by the read-only `load_skill` tool.
- Startup must stay instant: no network, `$PATH` scans, or catalog parsing at init (see `third_party/clipboard`).

## Unchanged from codebox defaults

- Frontend rules do not apply (no web UI).
- Code lives in `~/codebox`; Zed is the editor; commands run via `zsh`.
