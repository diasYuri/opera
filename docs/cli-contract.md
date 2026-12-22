# CLI and output contract (v1)

F0 introduced `--help`, `--version`, `config [show|paths|schema|get <key>]`,
`doctor`, and `auth <set|status|delete> <reference>`. F1 adds default `opera`/`chat`, `run <prompt>`, `resume <id>`, `onboarding`, OAuth login and explicit effect reconciliation. No arguments start chat on a TTY; headless callers should use run.
Unavailable commands return usage code 2; no placeholder reports execution success.
Flags may appear before or after a command. `--` ends flag parsing.

Flags: `--workspace`, `--user-config`, `--project-config`, `--provider`, `--model`,
`--policy`, `--format`, `--store`, `--set key=value`, `--no-motion[=false]`,
`--accessible[=false]`, `--help`/`-h`, `--version`, user-only `--base-url`, and resume `--approve`/`--deny`.

`doctor` checks the binary's Go version, the published SDK version, executable
presence on PATH (Git, rg, ast-grep, gopls), and whether a model is configured.
It does not run discovered executables, contact providers, validate remote
credentials, read secrets or write local state. Optional missing dependencies
are informational. A toolchain mismatch is an error. A present executable is
not a guarantee of its identity or compatibility; F2 must validate it before use.
The unrelated Unix `sg` command is not accepted as ast-grep.

## Version management

- `update [check|apply]` checks the latest official Opera release; no subcommand
  is equivalent to `check`. `apply` downloads the matching macOS/Linux package,
  verifies SHA-256 and embedded package metadata, then atomically replaces the
  current executable. The caller must have write access to its directory. A new
  process uses the installed version. There is no automatic updater. Checking
  requires GitHub network access and does not change local files.
- `deps [check|update [all|patch|module[@version]...]]` works with Go modules.
  `check` uses `go list -m -u -json all`; `update` uses `go get` and `go mod tidy`.
  The default updates within current major module paths; `patch` limits updates
  to patch versions; explicit selectors can pin an individual target. `go.mod`
  and `go.sum` are restored if an update step fails. No project build or code is
  executed. Major-version source migrations are not automatic.
- Both commands work without loading Opera configuration or provider credentials.
  They emit `versions.opera` and `versions.dependencies` JSONL events respectively.

## Text and JSONL

Text is the default. JSONL uses one complete JSON object per line, no ANSI output,
progress redraws or form prompts. Successful F0 commands emit one result event:

```json
{"schema_version":1,"sequence":1,"type":"config.value","data":{"value":"trusted","source":"default"}}
```

Types: `config.resolved`, `config.value`, `config.paths`, `config.schema`,
`doctor.report`, `auth.status` and `error`. stdout contains result events; stderr
contains error events when JSONL is selected. Help/version remain plain text.
`data` is command-specific. Auth events report presence/action and store kind,
never a secret. Output write failures return 1. Sequence starts at 1 per command.
F1 execution events add timestamps, run/session IDs, durable SDK sequence, text/tool summaries and the normalized SDK payload in `data`. Each invocation ends with an `execution.result` summary containing the checkpoint cursor, state, IDs, exit code and pending approval. This summary is not a newly persisted SDK event.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Command completed; auth status may report a missing reference |
| 1 | Runtime, storage or output failure |
| 2 | Invalid usage/configuration or a missing required prerequisite |
| 3 | Persisted pending approval requiring explicit resume |
| 4 | In-doubt operation requiring explicit reconciliation |
| 130 | Cancelled foreground execution |

Auth set requires non-TTY stdin and accepts at most 65536 bytes after removing
one trailing LF/CRLF. It rejects empty input and never uses a terminal prompt in
F0. Use a secret manager or another trusted stdin source; do not put secrets in
command arguments or shell history. Status reads only the requested reference
and prints presence. Delete requires an explicit reference.

No-TTY approval persists and returns 3 immediately.
Ctrl+C in active chat will cancel the run and return to the editor; idle Ctrl+C
and Ctrl+D on an empty editor will exit. No job is detached from its CLI.

## F3 commands

- `worker <task>` uses the same foreground execution service with a persisted plan.
- `sessions list [offset] [limit]` returns full IDs for the latest run in each session;
  limits are 1–1000. `inspect|export <run-id>` returns versioned, redacted JSON.
- `sessions branch <run-id> [checkpoint-version]` branches a completed checkpoint,
  including archived F3 boundaries. It records source run/version, resets execution
  identities and approvals, and inherits no operation claims. Workspace files remain shared.
- `resume <run-id> [prompt]` explicitly recovers. An optional prompt is accepted for
  a recoverable branch; completed conversations use `run --continue <run-id>`.
- `retry <run-id>` follows the same recovery checks. Completed runs replay their
  durable result; uncertain operations block with code 4 until explicit reconciliation.
- `compact <run-id>` and `/compact` run via an explicit Backstage job on the
  latest completed checkpoint of the main conversation. They preserve at least
  10% of the operational window (minimum 20,000 estimated tokens, i.e.,
  `max(20,000, 10% of operational window)`) of intact recent conversation tail,
  archive the eligible prefix durably before rewriting the checkpoint to
  `[summary marker] + tail`, reuse a valid automatic summary when present, and
  refuse proposals without net input reduction. When no eligible prefix exists,
  they return an informative no-op with zero model inference and no rewrite.
  In `--format=jsonl`, the `session.compacted` event carries `compacted`,
  `no_eligible_prefix`, `reused_summary`, and `resumed_journal` (plus `run_id`,
  `session_id`, `message`, `prefix_count`, `tail_start`, `tail_tokens`,
  `reduced`, `warning`, `checkpoint_version`, and `archive_key` when set).
  Repeat the command to finish an interrupted compaction. Use `sessions branch`
  to work from an earlier checkpoint.
- Chat `/fork` creates a new checkpoint with an empty transcript and a compact
  hidden context seed (bounded to 20,000 estimated tokens). The seed retains the
  parent run, session and checkpoint references; any archived context is copied
  only through the selected parent checkpoint.
- Backstage updates derived rules and task state below 60% without inference
  and starts automatic Context Mode consolidation at 60% of the operational
  window (38,400 on the default 64,000 budget). The main agent and its
  descendants share authorized root rules/context while keeping private child
  projections isolated. Streaming/JSONL runs emit additive `context.warning` and
  `context.usage` events (`schema_version: 1`) when applicable, using a
  monotonic per-command `sequence` counter starting at `1` across additive
  context events (distinct from the durable SDK event sequence carried on
  execution events); standalone `output.WriteWarning`/`output.WriteUsage` calls
  default `sequence` to `1`. Plain-text mode prints sanitized warnings to
  `stderr` (and append-only accessible mode prints them inline without
  color/motion); failed writes of additive warnings or usage events exit with
  code `1` in both text and JSONL modes. See
  [Context Mode architecture](adr/013-session-context-compaction.md).
- Chat adds `/tasks`, `/agents`, `/compact`, `/retry` and `/review [task]`.
  `/review` invokes the read-only reviewer AgentProfile inside the currently
  selected RuntimeMode. `/mode` and `/plan` select RuntimeMode; profile
  instructions do not grant tool permissions. `/steer` is active-only;
  ordinary messages remain ordered follow-ups. Active panels support cancellation.
- Child events carry `parent_run_id`, source `run_id` and its own event sequence.
  Approval results identify agent and task. Parent resume walks its pending children
  and presents the next operation-bound approval without authorizing other operations.

Inspection opens existing stores read-only without constructing a provider or
accessing credentials. It does not backfill a missing session index or create
SQLite sidecars. Legacy F1/F2 IDs had no F3 catalog entries at creation; explicit
resume may index them while performing its durable state transition. Inspection
never schedules work. `sessions branch` uses the writable execution composition
because it creates a new run from a completed checkpoint.

F4 adds `tools`, `mcp`, `extensions` and `memory`; see [extension commands](extensions.md).
Agent Skills discovery and inspection are read-only via `skills list|show|check`; see [Agent Skills](skills.md).
Inspection/configuration emits versioned JSONL event envelopes when requested.
Management actions use durable execution events and the existing exit/approval
contract without requiring a model credential. `doctor` never connects to an
external server; configured-unprobed, disabled-by-build and failure are distinct.

## F5 commands and content contracts

`usage [workspace|run|session|agent|turn]` exposes the durable provider-call ledger;
`/usage` selects the active/previous run tree. `models` exposes SDK metadata and
capabilities. `demo chat|run|worker` executes an explicit offline acceptance scenario
in a temporary workspace without credentials or changes to the user's project.

`sessions events|operations|decisions|output <run-id>` supports `--event-type`,
`--tool`, `--operation-id`, `--after` and `--limit` (1–1000). Full exports include
usage, policy decisions and archived over-budget tool results with redaction.
Event cursors are sequences; operation/decision cursors are offsets.
`sessions supervision <run-id>` exposes state, reason codes, attempt numbers,
evidence availability and the next action without child prompts, private messages
or process ownership data.
`sessions delegation-events <run-id>` returns the sanitized local delegation
lifecycle trail and does not start providers or child runs. It accepts
`--event-type`, `--operation-id`, `--after` and `--limit` to filter the event
type, correlate a plan/node/run identity, page after a durable event sequence
and bound the result to 1–1000 events. `--tool` is rejected because delegation
lifecycle events do not identify a tool call.

`--response-format text|json_object` or `--response-schema <path>` controls generated
model content. JSONL still transports event envelopes independently. Invalid schema,
unsupported capabilities and invalid model content fail explicitly. Validated content
is in `execution.result.data.structured_output`. Resume retains the stored contract.

JSONL chat input is unsupported and returns usage code 2; use `run --format jsonl`.
Append-only chat supports `/multiline`, `/send`, `/cancel-input` and `/quit` as well
as the ordinary application commands. Non-TTY approval exits 3 without reading an
approval answer. See [quickstart](quickstart.md), [usage](usage.md) and
[inspection/recovery](operations.md).

## Composition diagnostics

`doctor` includes the selected component graphs for the default, headless and
inspection profiles. In JSONL, `doctor.report.data.composition` adds those graphs
to the existing report. The graph contains service contracts, capabilities,
tool pack IDs and configuration sources. Resolution does not activate the
graphs. See [composition](composition.md) for the fields and profiles.
