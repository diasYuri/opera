package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
)

func TestSupervisionProjectionExposesOperationalStateWithoutPrivateContent(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 2)
	child := Child{
		ID: "child-run", ParentID: "root-run", Name: "private-child-name", Status: ChildCompleted,
		Request: ChildRequest{ParentID: "root-run", Name: "private-request-name", Prompt: "private child prompt"},
		Outcome: Result{ID: "child-run", State: "completed", Checkpoint: 9, Text: "private result text"},
		attempt: 2, owner: "private-process-owner",
	}
	if err := store.Put(context.Background(), "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "root-run", ParentID: "root-run", Revision: 3,
		Decision: "delegate", Reason: "private free-form plan rationale",
		Nodes: []DelegationNode{{
			ID: "inspect-cli", Objective: "private node objective", Deliverable: "private deliverable",
			Owner: "child", State: "review", ChildID: child.ID, Attempt: 2,
			Evidence: "private acceptance evidence", Rejected: "private rejected text",
		}},
	}
	if err := store.Put(context.Background(), delegationPlanKind, "root-run", plan); err != nil {
		t.Fatal(err)
	}

	view, err := work.Supervision(context.Background(), "root-run")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{
		"private-child-name", "private-request-name", "private child prompt", "private result text",
		"private-process-owner", "private free-form plan rationale", "private node objective",
		"private deliverable", "private acceptance evidence", "private rejected text",
	} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("supervision projection exposed %q: %s", private, raw)
		}
	}
	if view.Plan == nil || view.Plan.Decision != "delegate" || view.Plan.Revision != 3 || view.Plan.State != "review" {
		t.Fatalf("unexpected plan projection: %+v", view.Plan)
	}
	if len(view.Assignments) != 1 {
		t.Fatalf("assignment count = %d", len(view.Assignments))
	}
	if view.Assignments[0].Objective != "" {
		t.Fatal("objective exposed outside interactive view")
	}
	interactive, err := work.InteractiveSupervision(t.Context(), "root-run")
	if err != nil || len(interactive.Assignments) != 1 || interactive.Assignments[0].Objective != plan.Nodes[0].Objective {
		t.Fatalf("missing interactive objective: %v", err)
	}
	assignment := view.Assignments[0]
	if assignment.State != "review" || assignment.AssignmentOwner != "child" || assignment.Reason != "awaiting_parent_review" || assignment.Attempt != 2 || !assignment.Evidence.Available || assignment.NextAction != "inspect_evidence_and_review" {
		t.Fatalf("unexpected assignment projection: %+v", assignment)
	}
}

func TestSupervisionProjectsTakeoverHistoryAndCurrentOwner(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	child := Child{ID: "old-child", ParentID: "root", Status: ChildCompleted, attempt: 1, Outcome: Result{ID: "old-child", State: "completed", Text: "private old result"}}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{ParentID: "root", RootID: "root", Workspace: "/workspace", Revision: 5, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "repair", Owner: "parent", State: "running", Attempt: 2, History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "blocked", ChildID: "old-child", Rejected: "verification missing"}}},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 2 {
		t.Fatalf("takeover projection omitted an archived attempt: %+v", view.Assignments)
	}
	archived, current := view.Assignments[0], view.Assignments[1]
	if archived.NodeID != "repair" || archived.RunID != child.ID || archived.AssignmentOwner != "child" || archived.Attempt != 1 || !archived.Archived || archived.CurrentNodeID != "repair" || archived.CurrentAttempt != 2 {
		t.Fatalf("archived takeover attempt = %+v", archived)
	}
	if current.NodeID != "repair" || current.AssignmentOwner != "parent" || current.Attempt != 2 || current.State != "running" || current.RunID != "" {
		t.Fatalf("current takeover projection = %+v", current)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private old result") || strings.Contains(string(raw), "process-owner") {
		t.Fatalf("takeover projection exposed private execution data: %s", raw)
	}
}

func TestSupervisionShowsAbandonmentAndBlocksRequiredDependents(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	plan := DelegationPlan{
		ParentID: "root", RootID: "root", Workspace: "/workspace", Revision: 3,
		Decision: "delegate",
		Nodes: []DelegationNode{
			{ID: "optional", Owner: "parent", Optional: true, State: "abandoned", AbandonedBy: "root", AbandonReason: "No longer needed", AbandonRevision: 1},
			{ID: "dependent", Owner: "child", State: "pending", DependsOn: []string{"optional"}},
			{ID: "dependent-chain", Owner: "child", State: "pending", DependsOn: []string{"dependent"}},
			{ID: "optional-dependent", Owner: "child", Optional: true, State: "pending", DependsOn: []string{"optional"}},
			{ID: "cycle-one", Owner: "child", State: "pending", DependsOn: []string{"cycle-two"}},
			{ID: "cycle-two", Owner: "child", State: "pending", DependsOn: []string{"cycle-one"}},
		},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 6 {
		t.Fatalf("assignments = %+v", view.Assignments)
	}
	byID := make(map[string]SupervisionAssignment, len(view.Assignments))
	for _, assignment := range view.Assignments {
		byID[assignment.NodeID] = assignment
	}
	closed := byID["optional"]
	if closed.State != "abandoned" || closed.Reason != "assignment_abandoned" || closed.AbandonedBy != "root" || closed.AbandonReason != "No longer needed" || closed.DeliveryState == "accepted" {
		t.Fatalf("abandonment was projected as acceptance or omitted: %+v", closed)
	}
	blocked := byID["dependent"]
	if blocked.State != "blocked_dependency" || blocked.Reason != "required_dependency_abandoned" || blocked.NextAction != "revise_plan" || blocked.DeliveryState != "blocked" {
		t.Fatalf("required dependent was not observably blocked: %+v", blocked)
	}
	chained := byID["dependent-chain"]
	if chained.State != "blocked_dependency" || chained.Reason != "required_dependency_abandoned" || chained.NextAction != "revise_plan" {
		t.Fatalf("transitive dependent was not observably blocked: %+v", chained)
	}
	optionalDependent := byID["optional-dependent"]
	if optionalDependent.State != "blocked_dependency" || optionalDependent.Reason != "required_dependency_abandoned" || optionalDependent.NextAction != "revise_or_close_assignment" {
		t.Fatalf("optional dependent did not expose its close action: %+v", optionalDependent)
	}
	for _, id := range []string{"cycle-one", "cycle-two"} {
		if cycle := byID[id]; cycle.State != "pending" {
			t.Fatalf("unrelated cycle changed state or did not terminate: %+v", cycle)
		}
	}
}

func TestBlockedDependencyHintPreservesRepeatedSteeringDedup(t *testing.T) {
	for _, state := range []string{"rejected", "failed"} {
		for _, optional := range []bool{false, true} {
			name := state + "/required"
			if optional {
				name = state + "/optional"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				store := newDelegationMemoryRecords()
				work := NewWork(store, 2, 1)
				plan := DelegationPlan{
					ParentID: "root", RootID: "root", Workspace: "/workspace", Revision: 2,
					Decision: "delegate",
					Nodes: []DelegationNode{
						{ID: "abandoned", Owner: "parent", Optional: true, State: "abandoned"},
						{ID: "blocked-dependent", Owner: "child", Optional: optional, State: "pending", DependsOn: []string{"abandoned"}},
					},
				}
				if state == "rejected" {
					plan.Nodes = append(plan.Nodes, DelegationNode{ID: "rejected", Owner: "child", State: "rejected", Rejected: "missing verification", Attempt: 1})
				} else {
					child := Child{ID: "failed-child", ParentID: "root", Status: ChildFailed, Outcome: Result{ID: "failed-child", State: "failed", ExitCode: 1}, attempt: 1}
					if err := store.Put(ctx, "children", child.ID, child); err != nil {
						t.Fatal(err)
					}
					plan.Nodes = append(plan.Nodes, DelegationNode{ID: "failed", Owner: "child", ChildID: child.ID, State: "blocked", Rejected: "child did not complete successfully", Attempt: 1})
				}
				if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
					t.Fatal(err)
				}
				a := agent.New(nil, nil)
				decision, err := work.beforeDelegationComplete(ctx, a, "root")
				if err != nil || decision != agent.CompletionContinue {
					t.Fatalf("initial completion decision=%v err=%v", decision, err)
				}
				steering := a.Snapshot().PendingSteering
				if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
					t.Fatalf("completion steering omitted blocked dependency guidance: %+v", steering)
				}
				text := steering[len(steering)-1].Content[0].Text
				if optional {
					if !strings.Contains(text, "Optional assignments blocked-dependent") || !strings.Contains(text, "close each optional assignment") {
						t.Fatalf("optional dependent steering = %q", text)
					}
				} else if !strings.Contains(text, "Required assignments blocked-dependent") || !strings.Contains(text, "Revise the plan to resolve them") || strings.Contains(text, "close each required assignment") {
					t.Fatalf("required dependent steering = %q", text)
				}
				decision, err = work.beforeDelegationComplete(ctx, a, "root")
				if decision != agent.CompletionAllow || err == nil {
					t.Fatalf("repeated completion decision=%v err=%v", decision, err)
				}
			})
		}
	}
}

func TestSupervisionArchivesRejectedDeliveryAndLinksCurrentAttempt(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	for _, child := range []Child{
		{ID: "very-old-run", ParentID: "root-run", Status: ChildFailed, Outcome: Result{State: "failed", ExitCode: 1}, attempt: 1},
		{ID: "rejected-run", ParentID: "root-run", Status: ChildCompleted, Outcome: Result{State: "completed", Text: "rejected private result"}, attempt: 1},
		{ID: "current-run", ParentID: "root-run", Status: ChildCompleted, Outcome: Result{State: "completed", Text: "current private result"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, child); err != nil {
			t.Fatal(err)
		}
	}
	plan := DelegationPlan{
		ParentID: "root-run", RootID: "root-run", Workspace: "/workspace", Revision: 2,
		Decision:        "delegate",
		RejectedHistory: []DelegationNode{{ID: "old-review", TaskID: "task-1", Owner: "child", State: "rejected", ChildID: "rejected-run", Attempt: 2, Rejected: "missing check", SupersededBy: "retry-review", History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "blocked", ChildID: "very-old-run"}}}},
		Nodes:           []DelegationNode{{ID: "retry-review", TaskID: "task-1", Owner: "child", State: "review", ChildID: "current-run", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root-run", plan); err != nil {
		t.Fatal(err)
	}

	view, err := work.Supervision(ctx, "root-run")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 3 {
		t.Fatalf("assignments = %+v, want archived delivery, prior attempt, and current attempt", view.Assignments)
	}
	archived := view.Assignments[0]
	if archived.NodeID != "old-review" || archived.RunID != "rejected-run" || archived.State != "rejected" || archived.RunState != "completed" || archived.DeliveryState != "ready_for_review" || archived.ReviewDecision != "rejected" || !archived.Archived || archived.CurrentNodeID != "retry-review" || archived.CurrentAttempt != 1 {
		t.Fatalf("archived delivery projection = %+v", archived)
	}
	if archived.Legacy || archived.NextAction != "inspect_history_and_current_attempt" {
		t.Fatalf("archived child was projected as a legacy review: %+v", archived)
	}
	prior := view.Assignments[1]
	if prior.NodeID != "old-review" || prior.RunID != "very-old-run" || prior.AssignmentOwner != "child" || prior.Attempt != 1 || !prior.Archived || prior.CurrentNodeID != "retry-review" || prior.CurrentOwner != "child" {
		t.Fatalf("nested archived attempt projection = %+v", prior)
	}
	current := view.Assignments[2]
	if current.NodeID != "retry-review" || current.State != "review" || current.RunState != "completed" || current.DeliveryState != "ready_for_review" || current.Archived {
		t.Fatalf("current attempt projection = %+v", current)
	}
}

func TestSupervisionPrefersTakeoverAfterTwoRejectedDeliveries(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	child := Child{ID: "current-run", ParentID: "root", Status: ChildCompleted, attempt: 1, Outcome: Result{State: "completed"}}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{ParentID: "root", RootID: "root", Workspace: "/workspace", Revision: 8, Decision: "delegate", Nodes: []DelegationNode{{
		ID: "repair", Owner: "child", State: "rejected", ChildID: child.ID, Attempt: 2,
		History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", Rejected: "missing regression evidence"}},
	}}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 2 || view.Assignments[1].Attempt != 2 || view.Assignments[1].NextAction != "takeover_preferred_or_change_retry_strategy" {
		t.Fatalf("repeated rejection did not prefer takeover for the current attempt: %+v", view.Assignments)
	}
}

func TestLegacySupervisionProjectionMapsUncertainOutcomeAndHidesPrompt(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{
		ID: "legacy-child", ParentID: "root-run", Name: "legacy private name", Status: ChildFailed,
		Request: ChildRequest{ParentID: "root-run", Name: "request name", Prompt: "legacy prompt secret"},
		Outcome: Result{ID: "legacy-child", State: "in_doubt", Checkpoint: 4, Text: "private failure text"},
	}
	if err := store.Put(context.Background(), "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(context.Background(), "root-run")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 1 {
		t.Fatalf("assignment count = %d", len(view.Assignments))
	}
	assignment := view.Assignments[0]
	if !assignment.Legacy || assignment.Attempt != 1 || assignment.Reason != "uncertain_effect" || assignment.NextAction != "reconcile_uncertain_effect" || !assignment.Evidence.Available {
		t.Fatalf("legacy in-doubt mapping = %+v", assignment)
	}
	raw, _ := json.Marshal(view)
	for _, private := range []string{"legacy private name", "request name", "legacy prompt secret", "private failure text"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("legacy projection exposed %q: %s", private, raw)
		}
	}
}

func TestSafeEventPayloadRemovesPrivateSubagentArgumentsAndResponses(t *testing.T) {
	private := "private-message-secret"
	cases := []string{
		`{"tool_call":{"id":"call-1","name":"subagent_post","arguments":{"to":"child-b","message":"` + private + `"}}}`,
		`{"tool_result":{"tool_call_id":"call-1","tool_name":"subagent_read","is_error":false,"content":[{"text":"` + private + `"}]}}`,
		`{"message":{"role":"assistant","content":[{"text":"` + private + `"}],"tool_calls":[{"function":{"name":"subagent_plan","arguments":"` + private + `"}}]}}`,
	}
	for _, input := range cases {
		got, names := safeEventPayload(json.RawMessage(input))
		if len(names) == 0 || strings.Contains(string(got), private) || strings.Contains(string(got), "child-b") {
			t.Fatalf("unsafe event payload: names=%v payload=%s", names, got)
		}
		if !json.Valid(got) {
			t.Fatalf("sanitized payload is invalid JSON: %s", got)
		}
		if strings.Contains(input, `"tool_result"`) {
			var projected struct {
				ToolResult struct {
					ToolName string `json:"tool_name"`
				} `json:"tool_result"`
			}
			if err := json.Unmarshal(got, &projected); err != nil || projected.ToolResult.ToolName != "subagent_read" {
				t.Fatalf("sanitized event lost its tool identity: %s (%v)", got, err)
			}
		}
	}
	ordinary := json.RawMessage(`{"tool_call":{"name":"read_file","arguments":{"path":"src/main.go"}}}`)
	got, names := safeEventPayload(ordinary)
	if len(names) != 0 || string(got) != string(ordinary) {
		t.Fatalf("ordinary event changed: names=%v payload=%s", names, got)
	}
}

func TestSafeEventPayloadRemovesRuntimeOwnershipMetadata(t *testing.T) {
	input := json.RawMessage(`{"event":{"owner":"private-process-owner","lease_owner":"private-lease-owner","lease_expires_at":"private-expiry","idempotency_key":"private-run-nonce","value":"preserved"}}`)
	got, names := safeEventPayload(input)
	if len(names) != 0 {
		t.Fatalf("ordinary runtime event was classified as a delegation tool: %v", names)
	}
	for _, private := range []string{"private-process-owner", "private-lease-owner", "private-expiry", "private-run-nonce"} {
		if strings.Contains(string(got), private) {
			t.Fatalf("safe event exposed ownership metadata %q: %s", private, got)
		}
	}
	if !strings.Contains(string(got), `"value":"preserved"`) {
		t.Fatalf("safe event lost ordinary payload data: %s", got)
	}
}

func TestSafeEventEnvelopeKeepsSequenceButDropsDelegationPayloadAndOwnershipHints(t *testing.T) {
	private := "private-event-secret"
	event := agent.EventEnvelope{
		SchemaVersion: 1, EventID: "event-7", Type: agent.EventToolCompleted,
		RunID: "root-run", ToolCallID: "call-7", Sequence: 7,
		CorrelationID: "private-correlation", IdempotencyKey: "private-idempotency",
		Payload: json.RawMessage(`{"tool_result":{"tool_name":"subagent_post","content":[{"text":"` + private + `"}]}}`),
		Error:   &agent.EventError{Message: private, Cause: "private cause"},
	}
	safe, names := safeEventEnvelope(event)
	raw, err := json.Marshal(safe)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || safe.Sequence != 7 || safe.EventID != "event-7" || safe.IdempotencyKey != "" || safe.CorrelationID != "" {
		t.Fatalf("unexpected safe envelope metadata: %+v names=%v", safe, names)
	}
	if strings.Contains(string(raw), private) || strings.Contains(string(raw), "private-idempotency") || strings.Contains(string(raw), "private-correlation") {
		t.Fatalf("safe event exposed private fields: %s", raw)
	}
}

func TestOrdinaryExecutionEventKeepsLegacyJSONShape(t *testing.T) {
	envelope := agent.EventEnvelope{
		SchemaVersion: 1, EventID: "event-1", Type: agent.EventKind("message_delta"),
		RunID: "run-1", Sequence: 4, Payload: json.RawMessage(`{"text_delta":"hello"}`),
	}
	event := executionEvent(envelope, "", "session-1")
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"schema_version", "sequence", "type", "run_id", "session_id", "timestamp", "text", "data"} {
		if _, ok := fields[field]; !ok {
			t.Errorf("legacy event field %q missing from %s", field, raw)
		}
	}
	if _, ok := fields["supervision"]; ok {
		t.Fatalf("ordinary event shape gained supervision data: %s", raw)
	}
}

func TestInspectionSnapshotRedactsDelegationPromptAndPrivateMessages(t *testing.T) {
	private := "private-child-content-secret"
	snapshot := agent.Snapshot{
		IdempotencyKey: "private-snapshot-idempotency",
		Owner:          "private-snapshot-owner",
		LeaseExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		Agent: agent.AgentSnapshot{
			RunNonce:              "private-run-nonce",
			RuntimeViewInstanceID: "private-runtime-instance",
			IdempotencyKey:        "private-agent-idempotency",
			PendingApproval:       &agent.PendingApproval{RuntimeViewID: "private-approval-view"},
			Transcript: []ai.Message{
				{
					Role:      ai.RoleAssistant,
					Content:   []ai.ContentBlock{{Type: ai.ContentText, Text: private}},
					ToolCalls: []ai.ToolCall{{Name: "subagent_spawn", Arguments: json.RawMessage(`{"prompt":"` + private + `"}`)}},
				},
				{
					Role:       ai.RoleToolResult,
					ToolResult: &ai.ToolResult{ToolName: "subagent_read", Content: []ai.ContentBlock{{Type: ai.ContentText, Text: private}}, Details: json.RawMessage(`{"message":"` + private + `"}`)},
				},
				{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "ordinary user request"}}},
			},
		},
		Result: &agent.RunResult{RuntimeViews: []agent.RuntimeViewInfo{{
			ID:             "private-runtime-view",
			Tools:          []agent.ToolOrigin{{Name: "tool", Owner: "private-tool-owner"}},
			ContextSources: []agent.ContextSourceOrigin{{Name: "context", Owner: "private-context-owner"}},
			Hooks:          []agent.HookOrigin{{Index: 0, Owner: "private-hook-owner"}},
		}}},
	}
	inspected := safeInspectionSnapshot(snapshot)
	raw, err := json.Marshal(inspected)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), private) || !strings.Contains(string(raw), "ordinary user request") {
		t.Fatalf("inspection snapshot redaction was incorrect: %s", raw)
	}
	for _, possession := range []string{
		"private-snapshot-idempotency", "private-snapshot-owner", "private-run-nonce",
		"private-agent-idempotency", "private-runtime-instance", "private-approval-view",
		"private-runtime-view", "private-tool-owner", "private-context-owner", "private-hook-owner",
	} {
		if strings.Contains(string(raw), possession) {
			t.Fatalf("inspection snapshot exposed possession metadata %q: %s", possession, raw)
		}
	}
}

func TestInspectedChildKeepsStateButDropsPromptAndOutcomeText(t *testing.T) {
	child := safeInspectedChild(Child{
		ID: "child-run", ParentID: "root-run", Name: "private name", Status: ChildFailed,
		Request: ChildRequest{ParentID: "root-run", Name: "private request", Prompt: "private prompt"},
		Error:   "private error", LegacyResult: json.RawMessage(`{"text":"private result"}`),
		Outcome: Result{ID: "child-run", State: "failed", Text: "private outcome"},
	})
	raw, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != ChildFailed || child.Outcome.State != "failed" {
		t.Fatalf("inspection lost state: %+v", child)
	}
	for _, private := range []string{"private name", "private request", "private prompt", "private error", "private result", "private outcome"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("inspection child exposed %q: %s", private, raw)
		}
	}
}

func TestSupervisionRetryProjectionExcludesProcessOwner(t *testing.T) {
	child := Child{
		ID: "retry-child", Status: ChildInterrupted, retryAt: time.Now().Add(time.Minute),
		Outcome: Result{State: "interrupted"}, owner: "private-owner-token", retryCount: 1,
	}
	assignment := projectLegacyChild(child, time.Now())
	if assignment.Reason != "retry_scheduled" || assignment.NextAction != "wait_for_retry" || assignment.Attempt != 1 {
		t.Fatalf("retry projection = %+v", assignment)
	}
	raw, _ := json.Marshal(assignment)
	if strings.Contains(string(raw), "private-owner-token") || strings.Contains(string(raw), "retry_count") || !strings.Contains(string(raw), `"assignment_owner":"child"`) {
		t.Fatalf("projection exposed ownership data: %s", raw)
	}
}

func TestSupervisionPreservesRequiredRecoveryActionsForDeliveryStates(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name         string
		planState    string
		child        Child
		wantDelivery string
		wantReason   string
		wantAction   string
	}{
		{
			name:         "approval blocked",
			child:        Child{Status: ChildWaitingApproval, Outcome: Result{State: "awaiting_approval", ExitCode: 3}},
			wantDelivery: "blocked", wantReason: "approval_required", wantAction: "resolve_child_approval",
		},
		{
			name:         "uncertain effect",
			child:        Child{Status: ChildFailed, Outcome: Result{State: "in_doubt", ExitCode: 4}},
			wantDelivery: "failure", wantReason: "uncertain_effect", wantAction: "reconcile_uncertain_effect",
		},
		{
			name:         "retry waiting",
			child:        Child{Status: ChildInterrupted, Outcome: Result{State: "interrupted", ExitCode: 130}, retryAt: now.Add(time.Minute)},
			wantDelivery: "blocked", wantReason: "retry_scheduled", wantAction: "wait_for_retry",
		},
		{
			name:         "interrupted without scheduled retry",
			planState:    "running",
			child:        Child{Status: ChildInterrupted, Outcome: Result{State: "interrupted", ExitCode: 130}},
			wantDelivery: "blocked", wantReason: "execution_interrupted", wantAction: "resume_parent_explicitly",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.child.ID = "child"
			state := test.planState
			if state == "" {
				state = "blocked"
			}
			assignment := projectDelegationAssignment(DelegationNode{ID: "task", Owner: "child", State: state}, test.child, true, true, false, now)
			if assignment.DeliveryState != test.wantDelivery || assignment.Reason != test.wantReason || assignment.NextAction != test.wantAction {
				t.Fatalf("recovery projection = %+v, want delivery %q, reason %q, action %q", assignment, test.wantDelivery, test.wantReason, test.wantAction)
			}
		})
	}
}

func TestVersionedReviewWithoutLinkedChildAdvisesRejectOrReplan(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
		Decision: "delegate", Nodes: []DelegationNode{{
			ID: "task", Owner: "child", State: "review", DeliveryState: "ready_for_review", DeliveryContractVersion: 1,
			ChildID: "missing-child", Attempt: 1,
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 1 {
		t.Fatalf("assignments = %+v, want one missing-child assignment", view.Assignments)
	}
	assignment := view.Assignments[0]
	if assignment.DeliveryState != "invalid" || assignment.Reason != "invalid_delivery" || assignment.NextAction != "reject_or_replan" {
		t.Fatalf("missing linked child projection = %+v, want invalid delivery and reject_or_replan", assignment)
	}
	if view.Plan == nil || view.Plan.State != "review" || view.Plan.NextAction != "reject_or_replan" {
		t.Fatalf("missing linked child plan action = %+v, want review and reject_or_replan", view.Plan)
	}
}

func TestPlanStateInvalidDeliveryActionWinsInEitherAssignmentOrder(t *testing.T) {
	for _, test := range []struct {
		name  string
		nodes []DelegationNode
	}{
		{
			name: "ready_first",
			nodes: []DelegationNode{
				{ID: "ready", Owner: "child", State: "review", ChildID: "ready-child"},
				{ID: "invalid", Owner: "child", State: "review", DeliveryState: "ready_for_review", DeliveryContractVersion: 1, ChildID: "missing-child"},
			},
		},
		{
			name: "invalid_first",
			nodes: []DelegationNode{
				{ID: "invalid", Owner: "child", State: "review", DeliveryState: "ready_for_review", DeliveryContractVersion: 1, ChildID: "missing-child"},
				{ID: "ready", Owner: "child", State: "review", ChildID: "ready-child"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := newDelegationMemoryRecords()
			work := NewWork(store, 1, 1)
			child := Child{ID: "ready-child", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "ready-child", State: "completed", Text: "legacy result"}}
			if err := store.Put(ctx, "children", child.ID, child); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{
				Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
				Decision: "delegate", Nodes: test.nodes,
			}
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}
			view, err := work.Supervision(ctx, "root")
			if err != nil {
				t.Fatal(err)
			}
			if view.Plan == nil || view.Plan.State != "review" || view.Plan.NextAction != "reject_or_replan" {
				t.Fatalf("plan action for %s = %+v, want reject_or_replan", test.name, view.Plan)
			}
		})
	}
}

func TestArchivedRejectedAttemptUsesLinkedLegacyChildDeliveryState(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       ChildStatus
		outcomeState string
		contract     uint8
		text         string
		wantDelivery string
		wantEvidence string
	}{
		{name: "failed child", status: ChildFailed, outcomeState: "failed", wantDelivery: "failure", wantEvidence: "execution_outcome"},
		{name: "canceled child", status: ChildCanceled, outcomeState: "canceled", wantDelivery: "canceled", wantEvidence: "run_state"},
		{name: "versioned plain text", status: ChildCompleted, outcomeState: "completed", contract: 1, text: "unstructured legacy text", wantDelivery: "invalid", wantEvidence: "invalid_delivery"},
	} {
		t.Run(test.name, func(t *testing.T) {
			child := Child{ID: "legacy-child", Status: test.status, Outcome: Result{ID: "legacy-child", State: test.outcomeState, Text: test.text}}
			prior := DelegationAttempt{Attempt: 1, Owner: "child", State: "rejected", ChildID: child.ID}
			assignment := projectArchivedAttempt(DelegationNode{ID: "task", DeliveryContractVersion: test.contract}, DelegationNode{}, false, prior, child, true, time.Now())
			if assignment.RunState != string(test.status) || assignment.DeliveryState != test.wantDelivery || assignment.Evidence.Kind != test.wantEvidence || !assignment.Evidence.Available {
				t.Fatalf("archived legacy attempt = %+v, want run %q, delivery %q, and evidence %q", assignment, test.status, test.wantDelivery, test.wantEvidence)
			}
		})
	}
}

func TestArchivedRejectedDeliveryUsesAssignmentContractWhenClassificationIsMissing(t *testing.T) {
	child := Child{ID: "legacy-child", Status: ChildCompleted, Outcome: Result{ID: "legacy-child", State: "completed", Text: "unstructured legacy text"}}
	node := DelegationNode{ID: "rejected", Owner: "child", State: "rejected", ChildID: child.ID, DeliveryContractVersion: 1}
	assignment := projectArchivedRejection(node, child, true, DelegationNode{}, false, SupervisionAssignment{}, time.Now())
	if assignment.RunState != string(ChildCompleted) || assignment.DeliveryState != "invalid" || !assignment.Evidence.Available || assignment.Evidence.Kind != "invalid_delivery" {
		t.Fatalf("archived versioned rejection = %+v, want completed run, invalid delivery, and invalid_delivery evidence", assignment)
	}
}

func TestSupervisionElapsedTracksOnlyCurrentAttempt(t *testing.T) {
	now := time.Now()
	child := Child{ID: "child", Status: ChildRunning, StartedAt: now.Add(-80 * time.Second)}
	running := projectDelegationAssignment(DelegationNode{ID: "read"}, child, true, true, false, now)
	if running.Elapsed == nil || *running.Elapsed != 80*time.Second {
		t.Fatalf("running: %+v", running)
	}
	child.Status = ChildCompleted
	child.FinishedAt = now.Add(-10 * time.Second)
	done := projectLegacyChild(child, now.Add(time.Hour))
	if done.Elapsed == nil || *done.Elapsed != 70*time.Second {
		t.Fatalf("finished: %+v", done)
	}
	if projectLegacyChild(Child{Status: ChildQueued}, now).Elapsed != nil {
		t.Fatal("queued child has a timer")
	}
}
