# Plan and verify independent work

Choose a few independent assignments with disjoint write scopes. Use bounded read scopes when reviewing a particular claim. Keep shared contracts and integration with one owner. Start ready assignments before waiting, and continue work that has no dependency on them.

Give each child the concrete objective, relevant code paths and decisions, open hypotheses, expected evidence and allowed scope. Fresh children cannot see your conversation. Include the work already done so they can start at the next useful step. Match the brief to the depth the question needs.

Review the current attempt against the requested outcome before accepting it. Check consequential claims against their sources and run the relevant integrated check after combining changes. If the evidence is insufficient, identify the missing check and either narrow the correction or use a different strategy. Consult the current supervision state after interruption or repeated failure.

For planned delegation, use `subagent_plan` with bounded scopes and explicit dependencies. In older sessions that expose direct spawning instead, use the advertised spawn and wait tools and verify the result before relying on it.

## Review, retry, takeover, and close

A child result never releases dependents by itself. Inspect its output and evidence, then apply the transition that matches supervision state:

| Situation | Action |
| --- | --- |
| Complete, verified delivery | Call `subagent_review` with `accept`, the numeric `attempt` (defaults to 1), and evidence tied to that attempt. Acceptance releases newly ready work. |
| Incorrect or incomplete delivery (including a partial delivery on a required assignment in new plans) | Call `subagent_review` with `reject` and a specific reason; resolve remaining work before acceptance. |
| Rejected child needs a bounded correction with the same strategy | Call `subagent_retry` with its stable `node_id`, current plan `revision` and `attempt`, and a concise `correction` limited to 4096 bytes. This preserves the assignment and dependencies, archives the rejected result, and starts a new child run. Do not retry while approvals or uncertain effects remain unresolved. |
| Blocked or rejected assignment needing new ownership or scope | Assume ownership with `subagent_takeover`, or submit a complete revised `subagent_plan` with a fresh ID and the same `task_id` when changing scope or delegating a retry (preserving other committed nodes and dependencies). |
| Optional assignment to abandon | Call `subagent_close` with its stable `node_id`, plan `revision`, current `attempt`, and an explicit `reason`. This records a parent decision without accepting the assignment or canceling a run; dependents remain blocked while their prerequisite is abandoned, so revise the plan or close each dependent explicitly. Close active child work only after it settles, and reconcile pending or uncertain effects first. |

- After two invalid deliveries for the same assignment, consider taking ownership. Use `subagent_takeover` only for a blocked or rejected child-owned assignment whose child has settled without pending or uncertain effects. Supply its stable `node_id`, plan revision, and current attempt from `subagent_list`. Takeover archives and fences the child attempt while preserving dependencies. Finish the work and accept the new attempt with evidence through `subagent_review`. If takeover is unavailable, follow the current supervision action.
- Do not claim a node accepted without current evidence, and do not complete the run while planned nodes remain unreviewed or blocked.
- If acceptance fails because the child delivery has invalid evidence, the parent's review text cannot repair it. Reject the delivery and request a corrected attempt, or take over after rejection when appropriate. Do not retry acceptance of the same delivery unchanged.
- Before retrying task_complete after a failure, inspect the current task criteria and assignment states and resolve the stated blocker.

## Handling stalled progress

- After two equivalent tool errors or three equivalent plans or reviews without advancement, inspect the current supervision state via `subagent_list` and change strategy.
- Repeated equivalent plans do not count while a child is queued, running, or awaiting approval.
- Keep useful siblings and unrelated parent work moving during recovery, and ensure any further retry uses a meaningful strategy change.
