# Models and tools

`opera models --provider <id>` exposes public model metadata/capabilities.
OpenRouter, Groq and DeepSeek query their `/models` endpoint using the configured
credential; other providers may use SDK metadata without reading credentials.
Compatible endpoint metadata does not establish model-specific capability or
account entitlement. `/model` offers keyboard selection at idle; `/model <provider>
<model>` is the direct/accessible form. `/thinking` accepts only advertised
reasoning support. A capability flag cannot guarantee that an endpoint or account
accepts a particular request. Unknown OpenAI-compatible contracts are not inferred.

`tools list` exposes the active built-in schemas and cached enabled MCP descriptors
without invoking them. `/tools` inspects the live registry. `tools call <name>
'<JSON>'` is a durable operation with the same policy as model-generated calls.

| Family | Examples | Limits |
| --- | --- | --- |
| Filesystem | read_file, write_file, edit, patch, list_directory, search | Canonical workspace checks, bounded results, operation-bound file previews |
| Process | bash | Tool timeout, cancellation/tree cleanup, conservative mutation policy; use it for mutating Git commands (`commit`, `checkout`, `branch`) and general shell tasks |
| Git (read-only) | git_status, git_diff, git_log, git_show, git_history, git_blame, git_search_history | `git` pack; read-only inspection allowed in `read-only`/`plan`/reviewer and scoped delegation runs; mutating Git tools are not mounted |
| Search | search_text, search_ast, outline, find_files | rg fallback; ast-grep optional and never auto-installed |
| Semantic navigation | definition, references, hover, symbols, callers/callees | Scoped lazy LSP; external server/capabilities required |
| Tasks/children | task_create/refine/start/complete/list, subagent_spawn/list/wait/cancel/plan/review/post/read | Persisted IDs, process-owned children and shared reservation/write limits |
| Session context | session_context_note, session_context_read | `session-context` pack; attributed notes and scoped search/paginated read (max 10 hits / 2,000 tokens / 32 KiB per page) over archived segments |
| Agent skills | skill_catalog/load/resource | Read-only access to the pinned catalog, including the bundled Opera guide |
| MCP | namespaced tools/resources/templates/prompts | Explicit activation/credential references, scoped clients, conservative policy |
| Memory | memory.search/read/list/save/forget | Workspace-isolated durable store; explicit write/forget intent |
| WASM | manifest-provided tools | Explicit module/grant consent, ABI/limits, classified-read host bridge only |

A read tool's wrapper may need to start an external process; process startup has
its own policy boundary where supported by the SDK. Unknown tools and shell/MCP/
WASM effects are serialized. The queue does not establish logical edit isolation
or sandbox arbitrary executables. `doctor` reports missing programs and supported
fallbacks. Inspection never installs programs. See [operations](operations.md) for
large-output archives, filtering and explicit recovery.

Audit-only tools (`task_audit_inventory`, `task_audit_read` and
`task_audit_findings`) appear only in an active audit and its admitted audit
assignments. Findings are available to the root auditor and an authorized
independent reviewer. The captured Y tool registry and checkpoint generation stay
pinned; Opera filters these schemas per run before sending a request and blocks
direct calls that do not match the persisted audit contract.

For multi-step work the default agent can persist a plan, refine dependent
steps, and delegate independent slices to local children. `worker` starts
with a persisted root task. Children share the workspace, so concurrent edits
need separate file scopes and a parent responsible for integration. Resume
reuses task and child IDs. Plan mode and the reviewer inspect and report
without task mutations or delegation.

## Delegation tools

The default work pack includes planning, review and messaging alongside the
four child lifecycle tools. `subagent_plan` records a decision to work locally
or a dependency graph. The scheduler starts independent
assignments after validating the graph and workspace scopes. A parent reviews
each delivery with `subagent_review` using `node_id`, `decision`, `evidence` and
`attempt` (defaults to 1). An acceptance unlocks dependent work. Rejection
requires a reason. Use
`subagent_retry` with a correction to start another attempt, or
`subagent_takeover` to continue the assignment locally. Both use its current
`node_id`, plan `revision` and `attempt`. A revised graph with a fresh ID
is available when changing the assignment itself. Preserve its `task_id`
and update dependencies while keeping other committed nodes intact.

In the current generation, planned `subagent_list` responses lead with the
supervision projection, with current assignments before archived attempts.
`Details` retains the child array or the `children` and `no_progress` object.
Earlier generations retain the legacy block order. After a takeover, use
the parent-owned attempt in this projection to continue locally and submit
`subagent_review` with verified evidence. Three attempts to finish with
the same pending parent work stop the run in a recoverable state. Listing
or waiting for settled children does not reset that count.

Structured child deliveries use exactly four fields. `status` is
`ready_for_review`, `partial` or `blocked`. `summary` is a non-empty string,
and `findings` and `evidence` are arrays of strings. Reviewable results
require an evidence entry. Put checks and blockers in the summary or
evidence. Supervision exposes a safe `delivery_diagnostic` for invalid
results without echoing the returned content.

The parent can abandon an unaccepted assignment only when its plan node was
declared with `optional: true` (`optional` defaults to `false`). Use
`subagent_close` with its current `node_id`, plan `revision`, `attempt` and a
non-empty `reason`. The decision records the parent and reason, is idempotent for that
revision and attempt, and appears as `abandoned` in supervision. It neither
accepts the assignment nor cancels a child run. Active children must settle and
pending or uncertain effects must be reconciled before the assignment closes.
Dependents remain blocked when they require an abandoned prerequisite; revise
the graph or close those dependent assignments explicitly.

Supervision detects two equivalent delegation-tool errors in a row and three
equivalent plan or idempotent review attempts without advancement. It records a
hashed signature and hashed mark of observable progress, and exposes the count,
threshold and preferred recovery action through `subagent_list`,
`sessions supervision` and `/agents`. When a diagnostic is active,
`subagent_list` returns structured details with `children` and `no_progress`;
the diagnostic contains `kind`, `count`, `threshold`, `next_action` and
`available_actions`. Its text also names the threshold and preferred action.
Read-only inspections such as `subagent_list` do not advance the progress mark.
Equivalent scope paths such as `internal`, `./internal` and `internal/` share a
normalized plan signature. Replaying an archived rejection counts as an
idempotent review of that attempt, and stale-review errors are tracked per node.
For a blocked child-owned assignment whose child has settled and has no pending
durable operation or in-doubt effect, the projection reports
`takeover_or_replan`. After two invalid deliveries or two rejected deliveries,
it reports `takeover_preferred_or_change_retry_strategy` under the same
eligibility conditions. Rejected assignments ready for correction report
`request_correction_retry_or_takeover`. A parent-owned rejection must be
replanned with a fresh assignment ID because takeover accepts only child-owned
assignments. Completion guidance uses these projected actions and the same
readiness decision. A running child remains available to monitor, a missing
child record remains available to inspect or replan, and pending effects keep
their reconciliation action. Replanning while a child is
queued, running or waiting for approval does not trigger the equivalent-plan
threshold. Verified completed parent work or an observable assignment/checkpoint
change resets the equivalent-plan count; failed parent operations do not. Stale
diagnostics are suppressed as soon as their progress mark no longer matches
current state. A parent can continue useful sibling and unrelated work while
acting on the diagnostic.

`sessions delegation-events <run-id>` returns the local lifecycle trail without
starting a provider or child run. Events correlate the plan ID and revision,
assignment ID, logical attempt and run ID, and expose only a type and allowlisted
code with sequence metadata. `sessions export <run-id>` includes the same event
projection. The trail records plan decisions, admission, delivery, review,
waits, blocks, retries, transfers, close, recovery and no-progress observations;
it excludes objectives, prompts, child messages, review text, credentials and
process ownership data. Older plans derive events from their persisted attempts
and decisions. Events live in a bounded per-parent record separate from the
mutable plan, so concurrent appenders do not rewrite or contend with the plan.
Malformed rows are skipped with a structural diagnostic that contains no raw
field values. Inspection and export use existing SQLite files read-only and do
not backfill a missing session index. Delegation event inspection accepts
`--event-type`, `--operation-id`, `--after` and `--limit`; `--tool` is rejected.

For independent read-only worktree reviews set `read_scope` to `["."]` and
omit `write_scope`. A directory prefix such as `internal` or `internal/**`
covers the directory and its descendants. File patterns such as
`docs/validation-*.md` match individual `read_file` and path-scoped Git read
requests. Use file, search and read-only Git tools (`git_status`, `git_diff`,
`git_log`, `git_show`, `git_history`, `git_blame`, `git_search_history`) for
scoped reviews; repo-wide Git reads (`git_status`, or `git_diff`/`git_log`/
`git_show`/`git_history`/`git_search_history` without path filters) require
`read_scope` covering `"."`. `bash` has no path-level scope, is hidden from
constrained assignment tool schemas, and is rejected for scoped assignments.

`subagent_post` publishes a finding, decision, blocker or question.
Omit `to` for a tree-wide post or specify a member run ID for private delivery.
`subagent_read` returns up to 32 visible messages. Pass the returned cursor on
the next read to acknowledge that page. Notices appear on the next active request.
Posting never starts a turn, approves operations or changes task status.
The host checks permissions for each member. Direct database writers remain
trusted. Messages are limited to 4 KiB each and the tree to 1 MiB.

## Session context tools

The `session-context` pack registers `session_context_note` (attributed facts
without rule authority, consolidated by revision) and `session_context_read`
(scoped full-text search and paginated segment reads over published archived
prefixes, capped at 10 search results, 2,000 tokens, or 32 KiB per page with
opaque cursors bound to scope, query and revision). The runtime supplies
workspace, session and run identity; model-supplied paths, SQL, session IDs or
arbitrary operation IDs are rejected. Child runs cannot read sibling archives
or root archives without an explicit `ContextReadRootGrant`.

Resumed checkpoints from pre-`session_context_read` or
pre-`session_context_note` tool generations keep their prior generation and
approvals. When `session_context_read` is unavailable or disabled, Opera omits
the archive index and inaccessible `seg_...` IDs from the prompt and avoids
omitting recoverable prefix messages. See
[ADR 013](adr/013-session-context-compaction.md).
