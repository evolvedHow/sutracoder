# White-labelling sutracoder

Everything that makes sutracoder look and behave like *sutracoder* is data in
the [`brand/`](../brand) folder, not Go code: the product name, binary name,
splash screen, colors, env-var prefix, config and data paths, provider presets
and the default provider, prompts, runtime defaults, bundled skills and
bundled slash commands. To ship the same engine under another name, change
that folder.

- [How a brand is delivered](#how-a-brand-is-delivered)
- [The brand folder](#the-brand-folder)
- [brand.yaml](#brandyaml)
- [providers.yaml](#providersyaml)
- [theme.yaml](#themeyaml)
- [Prompts](#prompts)
- [Skills](#skills)
- [Bundled slash commands](#bundled-slash-commands)
- [Shipping a rebranded binary](#shipping-a-rebranded-binary)
- [What a brand cannot change](#what-a-brand-cannot-change)

## How a brand is delivered

The `brand/` folder is embedded into the binary with `go:embed`, so a build
always carries a complete default brand. On top of that, one **override
folder** is overlaid at startup. The first of these that is set wins:

1. `--brand-dir <dir>`
2. `<PREFIX>_BRAND_DIR=<dir>`, where `PREFIX` is the *embedded* brand's env
   prefix (`SUTRACODER_BRAND_DIR` for a stock build)
3. `<config dir>/brand/`, e.g. `~/.config/sutracoder/brand/`, if it exists

An override folder needs only what it changes:

- **YAML files** are merged key by key. A key you set wins; a key you leave out
  keeps the embedded value. Lists replace the embedded list wholesale.
- **Other files** (prompts, the logo file, `skills/`, `commands/`) shadow the
  embedded file at the same path. Bundled skills and commands from both
  layers are offered, and the override wins on a name clash.

So there are two ways to rebrand:

| Approach | How | When |
|---|---|---|
| **Build time** | Edit `brand/` and rebuild. | You ship your own binary. |
| **Runtime** | Point `--brand-dir` at a folder with only your changes. | Same binary, several brands, or trying a brand out. |

A smallest-possible override:

```yaml
# acme/brand.yaml
identity:
  name: acme
  display_name: ACME Code
  author: ACME Corp
splash:
  logo: |
    ▄▀█ █▀▀ █▀▄▀█ █▀▀
    █▀█ █▄▄ █░▀░█ ██▄
```

```sh
sutracoder --brand-dir ./acme --version   # → acme dev
```

Changing `identity.name` alone moves everything derived from it. The binary
name in help text, the `ACME_*` env prefix, `~/.config/acme/`,
`~/.local/share/acme/acme.db`, the `.acme/` project folder, the vault context
and the User-Agent all follow. `/config` shows which brand is active and where
it was loaded from.

## The brand folder

```
brand/
├── embed.go          # go:embed of the files below (don't edit)
├── brand.yaml        # identity, paths, splash, defaults, features
├── providers.yaml    # provider presets, aliases, default provider
├── theme.yaml        # TUI colors
├── prompts/
│   ├── system.md     # base system prompt
│   ├── init.md       # what /init asks for
│   ├── compact.md    # the history summarizer's instructions
│   └── skills.md     # preamble of the skills list
├── skills/
│   └── code-review/SKILL.md
└── commands/
    └── commit.md     # becomes /commit
```

Text values in `brand.yaml` and the prompt files may use placeholders:
`{{name}}`, `{{display_name}}`, `{{binary}}`, `{{author}}`, `{{tagline}}`,
`{{homepage}}`, `{{project_dir}}`, and `{{config_home}}` (the full config
folder path, such as `/home/me/.config/acme`). The logo is not expanded.

## brand.yaml

The embedded [`brand/brand.yaml`](../brand/brand.yaml) is commented line by
line. In summary:

| Section | Keys | Controls |
|---|---|---|
| `identity` | `name`, `display_name`, `binary`, `tagline`, `description`, `author`, `homepage` | How the product names itself. `name` must be lower-case (`a-z 0-9 . _ -`). An empty `display_name` capitalises `name`. |
| `env_prefix` | | Prefix of every env override (`<PREFIX>_PROVIDER`, …). Empty means upper-case `name`. |
| `paths` | `config_dir`, `config_file`, `data_dir`, `project_dir`, `db_file`, `log_file`, `temp_prefix`, `export_prefix` | Folder names under `$XDG_CONFIG_HOME` / `$XDG_DATA_HOME`, the per-project folder, and file names. |
| `splash` | `logo`, `logo_file`, `show_version`, `credit`, `lines`, `placeholder`, `prompt`, `starting` | The opening screen: the wordmark (inline, or a file in the brand folder), the version, the credit line (empty hides it), extra lines, the input placeholder, the prompt marker, and the status text shown before anything connects. |
| `user_agent` | | User-Agent for catalog downloads. |
| `vault_contexts` | | Default webenv vault contexts searched for keys. |
| `defaults` | `mode`, `max_turns`, `max_tokens_budget`, `max_tool_output_bytes`, `shell_timeout_sec`, `context_limit`, `max_output_tokens`, `temperature`, `show_thinking`, `shell`, `instructions` | The defaults the user's `config.toml` starts from. The user's file, env vars and flags still win. |
| `prompts` | `system`, `init`, `compact`, `skills` | Paths of the prompt files. |
| `instructions` | `file_names`, `global_file`, `max_file_bytes`, `max_total_bytes`, `max_mention_bytes` | Which per-directory instruction files are read (`AGENTS.md`, then `CLAUDE.md`), the global one, and size caps. |
| `commands` | `bundled`, `project_dirs`, `global_dirs` | Where markdown slash commands come from. |
| `skills` | `enabled`, `bundled`, `project_dirs`, `global_dirs`, `allow`, `deny`, `max_bytes` | The skills feature ([below](#skills)). |
| `tools` | `read_default_lines`, `grep_max_results`, `glob_max_results`, `ls_max_entries`, `max_checkpoints`, `skip_dirs`, `shell_confirm_patterns` | Tool output caps, the folders searches skip, and extra shell commands that always need confirmation. |
| `agent` | `compact_ratio`, `compact_keep_recent`, `provider_retries` | When history is compacted and how often transient errors are retried. |

The user config stays TOML (`config.toml`); `brand.yaml` sets its defaults.

## providers.yaml

```yaml
default: llamacpp            # provider used when nothing else picks one
aliases:                     # alternate spellings
  claude: anthropic
presets:
  corp:
    kind: openai             # openai | anthropic (wire protocol)
    base_url: https://llm.corp.example/v1
    key_env: [CORP_LLM_KEY]  # env vars / vault keys holding the key
    default_model: corp-coder-large
    local: false             # true: key optional, endpoint probed first
    catalog_id: ""           # models.dev id when it differs from the name
    headers: {}              # values may be env:/vault: references
    no_stream_usage: false
    flavor: ""               # llamacpp | ollama: server-specific probing
    host_env: ""             # env var with host:port replacing base_url
    description: Corp gateway
    hint: "ask in #llm-help" # appended to "cannot reach" errors (local)
  groq:
    disabled: true           # drop an embedded preset
```

In an override, a preset you list **replaces** the embedded preset of the same
name. It isn't merged, so give every field you need. Users can still adjust any
preset with a `[providers.<name>]` table in `config.toml`, and any models.dev
provider works without a preset.

## theme.yaml

Semantic color roles, each an ANSI-256 number (`"212"`) or a hex color
(`"#ff5fd7"`): `logo`, `accent`, `user_text`, `command`, `system`, `dim`,
`error`, `warning`, `success`, `tool_name`, `tool_output`, `code`,
`code_fence`, `reasoning`, `rule`, `status_fg`, `status_bg`, `completion`,
`completion_selected_fg`, `completion_selected_bg`. An override sets only
the roles it changes.

## Prompts

`prompts/system.md` is the base system prompt; at runtime the environment,
the skills list and project instruction files are appended to it. Keep its
tool-use rules: tune the tone and domain, not the protocol. The other prompt
files cover `/init`, history compaction and the skills preamble. Users can
still replace the system prompt per run with `--system-prompt <file>`.

## Skills

Skills follow the Agent Skills layout: a folder with a `SKILL.md` whose YAML
frontmatter has a `name` and a `description`, plus any resource files.

```markdown
---
name: release-notes
description: Draft release notes from merged changes. Use when asked for a changelog or release notes.
---
1. Run `git log --oneline <last-tag>..HEAD` …
```

Only the name and description go into the system prompt. The model calls the
`load_skill` tool to read the full instructions when a request matches, and
can load a resource file with `load_skill name=<skill> file=<path>`. Users
list skills with `/skills` and can force one with `/skill <name> [request]`.

Skills are looked up in this order, and the first skill of a given name wins:

1. `skills.project_dirs` in the workspace (`.sutracoder/skills`, `.claude/skills`, `.agents/skills`)
2. `skills.global_dirs` (`~/.config/sutracoder/skills`, `~/.claude/skills`)
3. the brand's bundled `skills/` (override folder, then embedded) when `skills.bundled` is true

`skills.allow` limits the offer to the listed names, `skills.deny` hides
names, and `skills.enabled: false` turns the feature off, including the
`load_skill` tool.

## Bundled slash commands

Markdown files in the brand's `commands/` folder become slash commands for
every user (`commands/commit.md` → `/commit`), in the same format as user
commands ([user guide §12](USER_GUIDE.md#12-custom-slash-commands)). Project
and user commands of the same name take precedence. Set `commands.bundled:
false` to ship none.

## Shipping a rebranded binary

The brand changes everything a user sees. To also rename the *artifact*:

1. Set `identity.name` (and anything else) in `brand/brand.yaml`.
2. In [`.goreleaser.yaml`](../.goreleaser.yaml), set `project_name` and
   `builds[].binary` to the new name, or build with
   `go build -o acme ./cmd/sutracoder`.
3. Optionally replace the repo's `README.md` and `docs/`.

The Go module path and the `cmd/sutracoder` folder stay as they are. Users
never see them, and leaving them alone keeps rebases onto upstream clean.

## What a brand cannot change

- The tool protocol and built-in tool set (beyond the tool limits above).
- The built-in list of dangerous shell commands. `shell_confirm_patterns` can
  add patterns but can't remove any.
- The secret-resolution rules: keys still come from env vars and the webenv
  vault, never from brand files. Don't put secrets in a brand folder. Header
  values in presets are references (`env:NAME`, `vault:ctx/KEY`).
