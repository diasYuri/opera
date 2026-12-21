# Configuration and local paths

`opera config` shows every effective value and its source. `config get <key>`
inspects one key, `config schema` lists the schema and environment keys, and
`config paths` reports locations. These commands never read the keyring.
`--help`, `--version` and `config schema` also work with invalid configuration or
an unavailable workspace. Headless commands never open an interactive form; `onboarding` is TTY-only.

## Locations

Core settings are stored in `~/.opera/settings.json`; custom providers are
stored in `~/.opera/providers.json`. `opera config paths` reports both
paths. `OPERA_CONFIG_DIR` overrides the directory. Both files must be regular
files in an application directory private to the current user (0700 directory,
0600 file on Unix; current-user-only ACL on Windows). `providers.json` may hold
API keys.

| Platform | Data | Cache |
| --- | --- | --- |
| Linux | `$XDG_DATA_HOME/opera`, otherwise `~/.local/share/opera` | `$XDG_CACHE_HOME/opera`, otherwise `~/.cache/opera` |
| macOS | `~/Library/Application Support/opera` | `~/Library/Caches/opera` |
| Windows | `%LOCALAPPDATA%/opera` | `%LOCALAPPDATA%/Cache/opera` |

If Windows application-data variables are unset, use `~/AppData/Roaming` and
`~/AppData/Local`. `OPERA_CONFIG_DIR`, `OPERA_DATA_DIR` and `OPERA_CACHE_DIR`
override their respective application directories and must be absolute.
Discovery is read-only: paths need not exist until explicitly storing data.

The workspace is the current directory by default. `--workspace` overrides
`OPERA_WORKSPACE`; canonicalization resolves symlinks and requires an existing
directory. Project configuration remains `<canonical-workspace>/.opera/config.toml`.
There is no parent-directory config search. `--user-config` and
`--project-config` select explicit files and require them to exist. Missing
default files are optional. Settings, providers and project files are limited to 1 MiB.
Workspace-specific interactive preferences are stored under
`~/.opera/workspaces/`.

## Precedence, types and trust

Apply defaults, global user `settings.json`, private per-workspace settings,
project TOML, environment, then flags. `settings.json` uses JSON with the same
core keys shown by `config schema`, nested under objects such as `agents`,
`limits` and `ui`. Onboarding writes workspace-specific choices under
`~/.opera/workspaces/<workspace-hash>.json` with private permissions; its
provenance is `user-workspace`. It never writes trust into version-controlled
project configuration. Empty strings
and `false` are explicit values. Each key retains `default`, `user`, `project`,
`environment` or `flag` provenance. Invalid values in any layer are errors even
when a later layer would override them. Unknown keys/tables and incorrect JSON
or TOML types are errors. Parsing errors omit input values so accidentally supplied
secrets do not appear in diagnostics.

Policy order is `read-only < ask < trusted`. Project policy cannot exceed the
user policy (default `trusted`); attempted elevation is an error, not a silent grant.
An invalid project remains invalid even if a flag subsequently selects trusted.
By default, tools can write files and run commands without confirmation.
To review effects, select `/settings` → `policy` → `Ask` in chat or use
`--policy ask` for both execution and resume. Use `read-only` to deny effects.
Saved workspace choices survive model changes. Project `credentials.store` and `base_url` are always
rejected; its selection is user-controlled. This is policy configuration, not
an operating-system sandbox.

Environment names are `OPERA_` plus the uppercase dotted key with dots replaced
by underscores. For example, `agents.max_depth` becomes `OPERA_AGENTS_MAX_DEPTH`.
Only documented environment keys are read. Core settings have no API secret
fields; custom provider credentials are defined separately in the private provider file.

When `search.provider` is empty (the default), Opera enables the provider's
hosted web search for `openai-subscription` (Codex sign-in) and `anthropic`
(Claude sign-in). It uses the active provider's saved login and resolves the
credential only after `web_search` is approved. Other model providers do not
enable external search automatically. Codex sign-in uses the public OpenAI
Responses API `web_search` tool; it does not call ChatGPT's internal `backend-api`
routes. Search availability still depends on the selected model and account
policy. If a project selects the model provider,
set `search.provider = "native"` in user settings to opt in. Set
`search.provider = "disabled"` to turn search off, or choose `"brave"` to use
Brave Search with a separate key.
For Brave, store the key with `opera auth set brave-search.default` or set
`BRAVE_SEARCH_API_KEY`. Project configuration cannot enable external search.
An approved search sends its query to the selected provider's search service;
returned titles and URLs provide citation evidence.

In the interactive chat, configure these choices at `/settings` → `Web search`:
select the search backend, then open `Options` → a provider → `Config options`.
OpenAI, Anthropic and Brave share defaults for maximum results, country and
allowed/excluded domains. OpenAI also supports context size; Brave supports
language and safe-search level. `max_results = 0` and empty values keep the
provider default. A setting fills a search request only when that request does
not specify the control, so an explicit per-search value takes precedence.
These options are stored in private workspace settings; project configuration
cannot set search selection or filters.

Each provider menu also has `Authentication`. Codex uses ChatGPT sign-in; Claude
offers Claude account sign-in or an Anthropic API key; Brave accepts a Brave
Search API key. API keys are masked while entered and stored in the configured
credential store, never in workspace or project settings. Accessible mode does
not accept echoed secrets; use `opera auth set <provider>.<credential_ref>` from
piped stdin instead.

```toml
[search.options.openai-subscription]
context_size = "low"
max_results = 8
country = "BR"
allowed_domains = "openai.com, docs.openai.com"

[search.options.anthropic]
country = "BR"
excluded_domains = "example.invalid"

[search.options.brave]
language = "pt"
safe_search = "moderate"
```

```sh
opera config get policy --policy read-only
opera config get ui.no_motion --no-motion=false
opera config --set agents.max_concurrent=2
opera config --provider openai --model your-model-id --format jsonl
```

`NO_COLOR` is honored by its presence, including an empty value.
`--accessible --no-motion` selects append-only screen-reader input; see [keyboard behavior](accessibility.md).
The interactive `/settings` menu lets you choose the terminal palette. Built-in
choices are `system`, `midnight`, `ocean`, `forest`, `sunset`,
`mono`, `dark` and `light`; System, Midnight, Ocean, Forest, Sunset and Mono
adapt to the terminal background. Dark and Light fix the System variant.
Use Left and Right to cycle through the palette previews. Enter saves
the selection and Esc leaves the previous theme in place. The choice is stored in private per-workspace user
settings and does not change the terminal background. `NO_COLOR` still disables
all color output.

### Chat activity

Use `/activity` or `/settings` → **Activity display** to choose how the
interactive chat presents model and tool activity. `/activity auto` applies a
mode directly. The choice is saved in private per-workspace user settings.

| `ui.activity` | Chat display |
| --- | --- |
| `full` | Thinking, comments, tool calls and responses in the history. Ctrl+O expands tool details. |
| `auto` (default) | Comments and responses stay in the conversation. Live thinking text from the provider replaces `Thinking…` in the conversation. It collapses to `Thought` when the assistant starts replying or using a tool. A one-line reply preview appears in the conversation. Consecutive tool calls share one line, for example `Read one.go · Edited two.go`. Tool status and other operational updates appear above the composer. |
| `hidden` | Responses and essential notices, including errors and approval requests. A generic status indicates a running execution. |

Auto and Hidden classify each response when the SDK completes its message. In
Auto, Ctrl+O opens the activity inspector so you can select a thinking or tool
group. In Hidden, Ctrl+O opens the latest tool's details on demand.
`--no-motion` keeps the live status readable without animation.

Set the same preference in user settings, with `OPERA_UI_ACTIVITY=auto`, or
with `opera chat --set ui.activity=auto`. This setting controls presentation
only. The `thinking` setting controls the model's reasoning level.

## Resource budgets

| Key | Default | Accepted range / meaning |
| --- | --- | --- |
| `agents.max_concurrent` | 4 | 1–32 children at once; bounded shared capacity |
| `agents.max_depth` | 1 | 0–8; zero disables delegation |
| `limits.context_tokens` | 256000 | 1024–2000000; fallback budget when a model's context window is unknown, or explicit cap when configured by the user |
| `limits.output_bytes` | 1048576 | 1024–67108864; per-tool stdout/stderr/result budget |
| `limits.attachment_bytes` | 10485760 | 1024–104857600; per-attachment size, also subject to provider limits |
| `limits.process_timeout` | `2m` | Positive Go duration, at most 24 hours |
| `limits.stream_idle_timeout` | `2m` | Maximum wait for the next provider event in an agent run. Positive Go duration, at most 24 hours |
| `limits.shutdown_timeout` | `10s` | Positive Go duration, at most 24 hours; separate cleanup context |

The stream idle limit starts when the provider opens the stream. Each normalized
event renews the wait for the next event. A silent stream stops with a recoverable
checkpoint. The provider's request deadline and user cancellation still apply.

In interactive chat, `user_question` waits for your answer until you cancel or the run ends. The process timeout still applies to other tools and to questions without an interactive chat. Resuming an aborted question records the missing answer as a failure. Other uncertain effects still require reconciliation.

For Context Mode, Opera resolves the model's real context window from provider metadata/discovery or its built-in model registry and falls back to the default `limits.context_tokens` (256,000) when the model window is unknown. Setting `limits.context_tokens` explicitly caps the operational window to `min(limits.context_tokens, model context window)`. The preventive compaction trigger is 60% of the operational window, distinct from both the input limit (operational window minus reserved output) and the estimated protected tail target of `max(20,000, 10% of operational context window)` (for example, 20,000 on 64k–200k windows, 25,600 on 256k, 40,000 on 400k, and 100,000 on 1M). Disposable digest-verified segment cache files live separately under `$OPERA_DATA_DIR/cache/context-segments` (`0700` dirs, `0600` files) and are reconstructed from durable storage on demand.

The built-in registry was refreshed for releases from September 19 through
December 19, 2026. It records limits by model ID and hosting service where those
limits differ. For example, GPT-6.3 Astra has a 1,050,000-token API window and a
272,000-token default Codex window. The Google API entries use the synchronous
output limit. [OpenAI API](https://developers.openai.com/api/docs/models/gpt-6.3-astra),
[Codex](https://learn.chatgpt.com/docs/models),
[Gemini API](https://aistudio.google.com/docs/models).

The registry uses the published API limits for
[Anthropic](https://platform.claude.com/docs/en/models/overview),
[DeepSeek](https://api-docs.deepseek.com/api/list-models/),
[Mistral](https://docs.mistral.ai/resources/release-notes/2026-12-17-mistral-5-nano-and-flash-public-preview),
[Qwen](https://docs.modelstudio.console.alibabacloud.com/en/model-studio/text-generation-model),
[xAI](https://docs.grok.com/developers/grok-4-7), and
[Z.ai](https://docs.z.ai/guides/llm/glm-5.4). Hosted entries use the
[Groq model list](https://console.groq.com/docs/models) and the
[OpenRouter models API](https://openrouter.ai/api/v1/models).

Limits are validated when loading configuration. F1 enforces process/tool timeout, filesystem output bounds, bounded run turns and an estimated context budget before provider calls. Responses default to at most 4096 output tokens. Attachment and child-agent limits become active with their later-phase capabilities. A requested context budget does not assert that a model
supports that many tokens. Output truncation must be visible; tool metadata and
operation identity must survive truncation. Diagnostic tools never install
dependencies: missing `rg` falls back to filesystem text search in F2, missing
`ast-grep` disables AST search, missing language servers disable semantic
navigation, and missing Git disables Git operations. No fallback bypasses policy.

The core JSON can select a provider defined in `providers.json`:

```json
{
  "provider": "custom:acme",
  "model": "acme-reasoner",
  "policy": "ask",
  "ui": { "theme": "system" }
}
```

The [example](../examples/config.toml) documents project TOML keys. Custom
provider definitions are documented in [custom providers](custom-providers.md).
`credential_ref` continues to name credentials stored in the separate store.

F2 adds `thinking` (`off` by default; `OPERA_THINKING`/`--thinking`) and enforces
`limits.attachment_bytes` within the context budget. Interactive selections are
session-local; use user settings or flags for persistent defaults. `--attach` may
repeat; `context`/`/context` show the loaded instruction and attachment sources.

New runs include delegation by default, subject to the runtime mode, agent
profile and limits below. The agent can keep work local when splitting it adds
little value. See [delegation and recovery](operations.md#delegation-and-recovery).

F3 enforces `agents.max_concurrent` (default 4), `agents.max_depth` (default 1)
and `limits.worker_tokens` (default 0, unlimited). Set a positive value to cap
the durable shared reservation ledger across a parent and descendants: each
provider request reserves estimated input plus its 4096-token output cap,
including compaction. It is a conservative work budget, not billing/accounting.
Child queues are bounded to 16 times concurrency and 64 children per parent.
Cancellation releases queued work and all held slots.

F4/F5 add the user-only `extensions.file` and `accounting.prices_file` paths.
Projects cannot choose them. The former stores external capability consent outside
the workspace; the latter selects an explicitly sourced/dated optional price table.
See [extensions](extensions.md) and [accounting](usage.md). Neither file may contain
literal API credentials. Response schema flags are execution contracts, independent
of `output.format`'s event transport.
