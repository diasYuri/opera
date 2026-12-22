# Policies, inspection and recovery

The default `trusted` policy permits effects within configured limits without prompting.
Select `ask` for per-operation approval or `read-only` to deny effects.
When using `--policy ask` for a single command, pass it again on resume.
None is an OS sandbox. Project configuration cannot raise the user's trust,
redirect credentialed providers or activate external modules silently.

Checkpoints pin the tool generation, including advertised names and schemas.
After a tool is renamed or removed, resume with the earlier runtime or start a
new run; the prior session records remain available for inspection.

Approvals show tool/agent IDs, relevant arguments, local file path/precondition
and a diff when available. A decision applies to one operation. Changed file
content or tool generation invalidates the old review. A deny does not authorize
later operations. Children share one workspace write queue and approval route.
Unknown external commands, MCP and WASM tools are conservatively serialized.
Serialization does not prevent logical conflicts between agents.

```sh
opera sessions list 0 20
opera sessions inspect <run-id> --format jsonl
opera sessions events <run-id> --after 12 --limit 20
opera sessions events <run-id> --event-type tool_completed
opera sessions operations <run-id> --tool write_file
opera sessions operations <run-id> --operation-id <tool-call-id-or-key>
opera sessions decisions <run-id>
opera sessions output <run-id> --operation-id <tool-call-id>
opera sessions export <run-id> --format jsonl
```

Event cursors are durable event sequence numbers. Operation cursors are offsets
in the returned stable operation order. IDs distinguish runs, event sequences,
requests and tool calls. Inspection/export applies structured secret redaction
and text scrubbing; private raw records remain local. Decisions select the durable allow/deny/require-approval policy audit rows,
with redacted arguments and their hash. `--event-type` filters their decision
kind; `--after` is an offset for decisions. Session export includes usage and any archived tool output.
Large tool previews are truncated for context/display, while an over-budget raw
result is archived privately before truncation so explicit output inspection can
recover the diagnostic. Native tools can also impose their own upstream limits.
Session inspection does not schedule agents or start providers/extensions.

## Recover explicitly

```sh
opera resume <run-id> --approve <approval-id>
opera resume <run-id> --deny <approval-id>
opera retry <run-id>
opera reconcile <run-id> <operation-key> 'Observed result and evidence'
opera sessions branch <completed-run-id>
opera compact <completed-run-id>
```

Exit 3 means approval is persisted; resolve its exact ID. Exit 4 means an operation
may have produced an effect without durable confirmation. Inspect the real state,
then reconcile the observed result explicitly. Never retry blindly or treat a
cancel as evidence that an external effect did not happen. Reconciliation records
an observation; it does not execute or undo an effect. Completed operations replay
their known result. Branches reset approvals and operation identities, keep source
provenance and share workspace files. Compaction archives its original boundary.

Cancellation reaches children, queued writers and scoped processes. Cleanup uses
an independent deadline. Abrupt process death can leave a recoverable checkpoint,
an incomplete usage observation or an uncertain operation. After approval handoff,
unexecuted companion tool calls receive an explicit interrupted result; they are
not silently performed. A model must issue any needed fresh call. Failed runtime
reconfiguration preserves the current supported generation; larger transitions
require a new scope. See [extension limits](extensions.md).

## Troubleshooting

| Symptom | Action |
| --- | --- |
| Headless execution exits 2 | Choose provider/model; use `run`, not a form or JSONL chat |
| Pending approval | Resume the displayed run and exact approval ID |
| Workspace already owned | Close its other Opera process; inspect recovery after it exits |
| Changed diff or generation | Restore the original configuration or review a fresh operation; no silent permission migration |
| Exit 4 after cancel/crash | Inspect effects and reconcile by operation key |
| Missing rg/ast-grep/Git/LSP | `doctor` lists availability and explicit fallback; install externally if desired |
| WASM disabled by build | Use the standard feature-tagged build |
| MCP startup failure | Inspect disabled configuration, credential references and server; explicitly refresh/enable |
| Memory degraded | Repair filesystem readiness; fail-open does not swallow writes |
| Model rejects JSON or thinking | Check `models` and the endpoint's actual supported contract |
| Context budget exhausted | Compact or adjust the context limit; never infer that the billing total equals the budget |
| Worker budget exhausted | Check for an explicit `limits.worker_tokens`; unset it or raise it |
| Screen reader noise | Use `--accessible --no-motion`; optionally set `NO_COLOR` |

The snapshot harness-version field is a stable checkpoint compatibility ID, not
the current SDK release. `doctor` and package build metadata report the pinned SDK.

## Delegation and recovery

New chat, run and worker executions use the same delegation scheduler.
Inspect assignments with `opera sessions supervision <run-id>` or `/agents`.
Resuming an older checkpoint preserves the tools available when it was written.
Keep the original build and configuration available if a generation mismatch
prevents recovery.

Supervision reports `run_state` and `delivery_state` separately. A completed run
can still be awaiting review, accepted, or archived after rejection. Archived
deliveries remain in history and include the current node and attempt when a
replacement exists. Repeating the same review is idempotent; a different review
against an archived node points back to its history and current attempt.

New plans require complete deliveries for required assignments. A completed
child with a partial delivery remains available for review. Reject the delivery
and resolve the remaining work before accepting the assignment and releasing
its dependents. Existing plans retain the acceptance rules they were created
with. See [ADR 017](adr/017-audit-coverage.md).

### Deep work

When an execution activates a work contract, its result and
`opera sessions inspect <run-id>` include a `completion` record with criteria,
observed operation IDs and remaining work. `task_criteria` lists the current
revision, decomposes an open criterion into required slices and records
observed evidence. Numbered or bulleted outcomes in a substantial change
become required criteria. A subsequent prompt supplied on resume appears in
the durable instruction history.

Checks are tied to observed operations and the current contents of edited
files. `task_criteria` can record why an original check failed or was
unavailable and compare an observed alternative. A Go test with caching
disabled can demonstrate the same behavior as its original invocation.
Compilation alone leaves native test behavior unverified. An execution
that stalls or exhausts its budget keeps its open criteria and can continue
with `opera resume <run-id>`.

Repository lookup requests can activate a read-only investigation contract.
The root tracks the investigation with `task_list` and checks the workspace
Git status and local diffs. Delegated searches should vary hypotheses and
sources rather than repeating keyword variants. To confirm a target, the root
reads its identifying line and records the observed operation and exact
source fragment in `task_criteria`. A keyword miss or failed read leaves the
investigation incomplete and resumable.

Explicitly broad searches also require full, current reads of every tracked and
non-ignored untracked Git path in the workspace. This demonstrates file coverage,
not that a particular search strategy found every semantic match. Ignored files
are outside that inventory. Binary, symlinked and oversized paths can be
classified twice as exclusions; the result records each path and reason and
marks the coverage criterion partial, never fully verified. Other inaccessible
or truncated files leave coverage open. Classifications are rechecked on resume;
they do not constitute an atomic filesystem snapshot. Untracked
directories in Git status are expanded to individual files before their reads
are checked.

For an audit contract, `task_audit_inventory` lists inventoried Git paths and
`task_audit_read` returns a page of file content with the next byte offset.
Evidence of coverage follows the content version. The audit gate rechecks
the inventory before completion and records added, changed and removed
paths. Revised files need fresh coverage, and assignments in new audit plans
require bounded, read-only scopes. `task_audit_findings` lets the independent
reviewer classify serious claims against observed source or contract reads.
A change to the integrated result invalidates the earlier review.

For a rejected delivery, `subagent_retry` accepts the current plan revision and
attempt with a correction context capped at 4096 bytes. It archives the rejected
run and starts a distinct child run under the same assignment and scopes. The
parent must explicitly accept the current delivery before dependent assignments
are admitted; checkpoint recovery continues to resume through Y in its existing
run.

Recover a stopped process with `opera resume <root-run-id>`. A live owner keeps
the lock. Do not delete lock files. Recoverable interruptions can retry twice
with persisted delays near 1 and 4 seconds. Explicit cancellation stops retries.
Exit 3 requires a decision for the requesting operation. Exit 4 requires
reconciliation of an uncertain effect before resuming. See [ADR 016](adr/016-delegation.md).

## Context Mode archive, cache and rollback

Backstage manages up to two workers per composition with per-session (or
per-child) serialization, bounded fair queues, and graceful drain before
providers and stores close. Durable segment payloads, index pages and manifests
live in SQLite; `$OPERA_DATA_DIR/cache/context-segments` is a disposable
digest-verified cache (`0700`/`0600`) that may be deleted or quota-pruned safely
and is reconstructed on demand without model inference.

`sessions` and manual `compact` preserve legacy dual-read compatibility: old
full-coverage automatic summaries reconstruct the protected recent tail
(`max(20,000, 10% of operational context window)`) from the durable transcript,
and orphan legacy markers without durable archives record `LegacyGap: true`
explicitly. Checkpoints created with a prior bundled `opera` skill digest as
well as pre-builtin checkpoints remain seamlessly forward-resumable; do not
downgrade to a binary unable to read newer checkpoints or manifests. See
[ADR 013](adr/013-session-context-compaction.md).
