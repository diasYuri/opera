package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDelegationEventsReconstructCorrelatedLifecycleWithoutPrivateContent(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 2)
	plan := DelegationPlan{
		ParentID: "root-run", Revision: 8, Decision: "delegate", Reason: "prompt-secret",
		Nodes: []DelegationNode{
			{
				ID: "retry", Objective: "private-message-secret", Deliverable: "credential-secret", Owner: "child", State: "running",
				ChildID: "retry-run-2", Attempt: 2, Evidence: "private review evidence", Rejected: "private rejection",
				History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid", ChildID: "retry-run-1", Rejected: "private retry reason", RetryRevision: 4, CorrectionContext: "private correction"}},
			},
			{
				ID: "takeover", Objective: "inspect", Deliverable: "report", Owner: "parent", State: "running", Attempt: 2,
				History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "blocked", ChildID: "takeover-run-1", TakeoverRevision: 6, Evidence: "private takeover evidence"}},
			},
			{ID: "accepted", Owner: "parent", State: "accepted", Attempt: 1, Evidence: "private acceptance"},
			{ID: "closed", Owner: "parent", State: "abandoned", Attempt: 1, AbandonReason: "private close reason"},
			{ID: "waiting", Owner: "child", State: "running", ChildID: "waiting-run", Attempt: 1},
			{ID: "blocked", Owner: "child", State: "blocked_dependency", Attempt: 1},
		},
	}
	if err := store.Put(ctx, delegationPlanKind, plan.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "children", "waiting-run", Child{
		ID: "waiting-run", ParentID: plan.ParentID, Name: "private child name", Status: ChildRunning,
		Request: ChildRequest{ParentID: plan.ParentID, Prompt: "private child prompt"}, Error: "credential-secret",
		Outcome: Result{ID: "waiting-run", State: "running", Text: "private child message"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := work.recordDelegationLifecycleEvent(ctx, plan.ParentID, "", "waiting-run", "wait_started", "child_wait", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := work.recordDelegationLifecycleEvent(ctx, plan.ParentID, "", plan.ParentID, "no_progress", "repeated_error", 0, 2, 2); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, plan.ParentID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, event := range events {
		if event.Sequence != uint64(i+1) {
			t.Fatalf("event sequence at %d = %d", i, event.Sequence)
		}
		if event.PlanID != plan.ParentID || event.PlanRevision == 0 || event.PlanRevision > plan.Revision {
			t.Fatalf("event did not correlate to current plan: %+v", event)
		}
		seen[event.Type+":"+event.NodeID+":"+event.RunID] = true
	}
	for _, key := range []string{
		"assignment_admitted:retry:retry-run-2", "assignment_rejected:retry:retry-run-1",
		"assignment_retried:retry:retry-run-1", "assignment_transferred:takeover:takeover-run-1",
		"assignment_accepted:accepted:root-run", "assignment_closed:closed:root-run",
		"assignment_blocked:blocked:root-run", "wait_started:waiting:waiting-run", "no_progress::root-run",
	} {
		if !seen[key] {
			t.Fatalf("missing lifecycle event %q in %+v", key, events)
		}
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{
		"prompt-secret", "private-message-secret", "credential-secret", "private review evidence",
		"private rejection", "private retry reason", "private correction", "private takeover evidence",
		"private acceptance", "private close reason", "private child name", "private child prompt", "private child message",
	} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("lifecycle events exposed %q: %s", private, raw)
		}
	}
}

func TestDelegationTransitionEventsPersistWithPlanState(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	plan := DelegationPlan{
		ParentID: "root-run", Revision: 2, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "review", Owner: "child", State: "queued", ChildID: "review-run", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, plan.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.updateDelegationPlan(ctx, plan.ParentID, func(current *DelegationPlan) error {
		current.Nodes[0].State = "review"
		current.Nodes[0].DeliveryState = "ready_for_review"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := work.updateDelegationPlan(ctx, plan.ParentID, func(current *DelegationPlan) error {
		current.Nodes[0].State = "rejected"
		current.Nodes[0].Rejected = "private reason"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, plan.ParentID)
	if err != nil {
		t.Fatal(err)
	}
	var deliveryReady, rejected bool
	for _, event := range events {
		deliveryReady = deliveryReady || event.Type == "delivery_ready_for_review" && event.NodeID == "review" && event.Attempt == 1 && event.RunID == "review-run"
		rejected = rejected || event.Type == "assignment_rejected" && event.NodeID == "review" && event.Attempt == 1 && event.RunID == "review-run"
	}
	if !deliveryReady || !rejected {
		t.Fatalf("state transitions were not recorded: %+v", events)
	}
}

func TestDelegationEventsAllowlistStoredMetadata(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	plan := DelegationPlan{
		ParentID: "root-run", Revision: 3, Decision: "delegate",
		Nodes:           []DelegationNode{{ID: "review", Owner: "child", State: "running", ChildID: "child-run", Attempt: 1}},
		LifecycleEvents: json.RawMessage(`[{"sequence":90,"plan_id":"prompt-secret","plan_revision":99,"node_id":"private-message-secret","run_id":"credential-secret","type":"no_progress","code":"private event detail","count":2,"threshold":2}]`),
	}
	if err := store.Put(ctx, delegationPlanKind, plan.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, plan.ParentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("unrecognized stored event code was exposed: %+v", events)
	}
	plan.LifecycleEvents = json.RawMessage(`[{"sequence":90,"plan_id":"prompt-secret","plan_revision":99,"node_id":"private-message-secret","run_id":"credential-secret","type":"no_progress","code":"repeated_error","count":2,"threshold":2}]`)
	if err := store.Put(ctx, delegationPlanKind, plan.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	events, err = work.DelegationEvents(ctx, plan.ParentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Sequence != 90 || events[0].PlanID != plan.ParentID || events[0].PlanRevision != plan.Revision || events[0].RunID != plan.ParentID || events[0].NodeID != "" || events[0].Attempt != 0 {
		t.Fatalf("stored event metadata was not sanitized: %+v", events)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"prompt-secret", "private-message-secret", "credential-secret", "private event detail"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("stored lifecycle event exposed %q: %s", private, raw)
		}
	}
}

func TestCompareDelegationMeasurementsUsesControlledOfflineIntervals(t *testing.T) {
	local := DelegationMeasurementScenario{
		Elapsed: 40 * time.Millisecond,
		Assignments: []DelegationMeasurementInterval{
			{NodeID: "a", Attempt: 1, Start: 0, End: 20 * time.Millisecond, InputTokens: 40, OutputTokens: 20, Accepted: true},
			{NodeID: "b", Attempt: 1, Start: 20 * time.Millisecond, End: 40 * time.Millisecond, InputTokens: 40, OutputTokens: 20, Accepted: true},
		},
	}
	delegated := DelegationMeasurementScenario{
		Elapsed: 25 * time.Millisecond, Wait: 5 * time.Millisecond,
		Assignments: []DelegationMeasurementInterval{
			{NodeID: "a", Attempt: 1, Start: 0, End: 20 * time.Millisecond, InputTokens: 50, OutputTokens: 20, Accepted: true},
			{NodeID: "b", Attempt: 1, Start: 0, End: 20 * time.Millisecond, InputTokens: 50, OutputTokens: 20},
			{NodeID: "b", Attempt: 2, Start: 20 * time.Millisecond, End: 22 * time.Millisecond, InputTokens: 10, OutputTokens: 5},
		},
	}
	comparison, err := CompareDelegationMeasurements(local, delegated)
	if err != nil {
		t.Fatal(err)
	}
	if comparison.Local.WorkSpan != 40*time.Millisecond || comparison.Local.Overlap != 0 || comparison.Local.TotalTokens != 120 || comparison.Local.AcceptanceRate != 1 || comparison.Local.Rework != 0 {
		t.Fatalf("local metrics = %+v", comparison.Local)
	}
	if comparison.Delegated.Elapsed != 25*time.Millisecond || comparison.Delegated.Wait != 5*time.Millisecond || comparison.Delegated.Overlap != 20*time.Millisecond || comparison.Delegated.TotalTokens != 155 || comparison.Delegated.AcceptanceRate != 0.5 || comparison.Delegated.Rework != 1 || comparison.Delegated.MaxConcurrent != 2 {
		t.Fatalf("delegated metrics = %+v", comparison.Delegated)
	}
	if comparison.ElapsedDelta != -15*time.Millisecond || comparison.WaitDelta != 5*time.Millisecond || comparison.OverlapDelta != 20*time.Millisecond || comparison.TotalTokensDelta != 35 || comparison.AcceptanceDelta != -0.5 || comparison.ReworkDelta != 1 {
		t.Fatalf("comparison deltas = %+v", comparison)
	}
}
