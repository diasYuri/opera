package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/diasYuri/y/pkg/agent"
)

func TestTakeoverPreservesAssignmentIdentityAndFencesPriorAttempt(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}}
	plan := DelegationPlan{
		ParentID: "root",
		Revision: 4,
		Decision: "delegate",
		Nodes: []DelegationNode{
			{ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair", Owner: "child", State: "blocked", ChildID: "child-repair", Attempt: 1, Rejected: "child stopped before verification"},
			{ID: "verify", TaskID: "task-verify", Objective: "Verify the repair", Deliverable: "A verified result", Owner: "child", State: "pending", DependsOn: []string{"repair"}},
		},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child := Child{ID: "child-repair", ParentID: "root", Status: ChildFailed, attempt: 1, Outcome: Result{ID: "child-repair", State: "failed", ExitCode: 1}}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}

	taken, err := work.TakeoverDelegationNode(ctx, "root", "repair", 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	current, ok := delegationNodeByID(taken, "repair")
	if !ok || current.ID != "repair" || current.Owner != "parent" || current.State != "running" || current.Attempt != 2 || current.ChildID != "" {
		t.Fatalf("takeover did not preserve identity and fence the child run: %+v", current)
	}
	if len(current.History) != 1 || current.History[0].ChildID != child.ID || current.History[0].Attempt != 1 || current.History[0].State != "blocked" {
		t.Fatalf("prior execution was not archived: %+v", current.History)
	}
	dependent, _ := delegationNodeByID(taken, "verify")
	if dependent.State != "pending" || dependent.ChildID != "" {
		t.Fatalf("takeover released dependent work without acceptance: %+v", dependent)
	}

	repeated, err := work.TakeoverDelegationNode(ctx, "root", "repair", 4, 1)
	if err != nil || repeated.Revision != taken.Revision || len(repeated.Nodes[0].History) != 1 {
		t.Fatalf("identical takeover was not idempotent: plan=%+v err=%v", repeated, err)
	}

	child.Status = ChildCompleted
	child.Outcome = Result{ID: child.ID, State: "completed", ExitCode: 0, Text: "late result"}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	refreshed, err := work.refreshDelegationChildren(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	current, _ = delegationNodeByID(refreshed, "repair")
	if current.Owner != "parent" || current.Attempt != 2 || current.State != "running" || len(current.History) != 1 {
		t.Fatalf("late prior completion changed the takeover: %+v", current)
	}
	if current.History[0].ChildID != child.ID || current.History[0].State != "blocked" {
		t.Fatalf("late completion rewrote archived history: %+v", current.History[0])
	}
}

func TestTakeoverRejectsForeignAndStaleReferences(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	if _, err := work.TakeoverDelegationNode(ctx, "foreign-parent", "repair", 4, 1); err == nil {
		t.Fatal("foreign parent took over an assignment")
	}
	for _, test := range []struct {
		name     string
		revision uint64
		attempt  uint64
	}{
		{name: "stale plan revision", revision: 3, attempt: 1},
		{name: "stale attempt", revision: 4, attempt: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := work.TakeoverDelegationNode(ctx, "root", "repair", test.revision, test.attempt); err == nil {
				t.Fatal("stale takeover reference was accepted")
			}
			current, err := work.GetDelegationPlan(ctx, "root")
			if err != nil || current.Revision != 4 || current.Nodes[0].Owner != "child" {
				t.Fatalf("stale takeover changed the plan: %+v err=%v", current, err)
			}
		})
	}
	doc, err := store.Get(ctx, delegationPlanKind, "root")
	if err != nil || doc.Version == 0 {
		t.Fatalf("plan record disappeared: %+v err=%v", doc, err)
	}
}

func TestStaleChildReviewCannotAcceptParentTakeover(t *testing.T) {
	work, _, _ := takeoverFixture(t, "blocked", "failed", nil)
	if _, err := work.TakeoverDelegationNode(context.Background(), "root", "repair", 4, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(context.Background(), "root", "repair", "accept", "stale child evidence", 1); err == nil {
		t.Fatal("stale child review accepted the parent attempt")
	}
	plan, err := work.GetDelegationPlan(context.Background(), "root")
	if err != nil || plan.Nodes[0].Owner != "parent" || plan.Nodes[0].State != "running" || plan.Nodes[0].Attempt != 2 {
		t.Fatalf("stale child review changed the current attempt: %+v err=%v", plan, err)
	}
}

func TestRejectedFailedChildCanBeTakenOverAfterReview(t *testing.T) {
	work, _, _ := takeoverFixture(t, "blocked", "failed", nil)
	reviewed, err := work.ReviewDelegationNode(context.Background(), "root", "repair", "reject", "failed child did not verify", 1)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := work.TakeoverDelegationNode(context.Background(), "root", "repair", reviewed.Revision, 1)
	if err != nil {
		t.Fatalf("failed settled child could not be taken over after rejection: %v", err)
	}
	if taken.Nodes[0].Owner != "parent" || taken.Nodes[0].State != "running" || taken.Nodes[0].Attempt != 2 {
		t.Fatalf("failed child takeover state = %+v", taken.Nodes[0])
	}
}

func TestTakeoverReplayChecksRevisionAndSurvivesParentAcceptance(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	if _, err := work.TakeoverDelegationNode(context.Background(), "root", "repair", 4, 1); err != nil {
		t.Fatal(err)
	}
	accepted, err := work.ReviewDelegationNode(ctx, "root", "repair", "accept", "parent verified the repair", 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		revision uint64
		state    string
	}{
		{revision: 4, state: "accepted"},
		{revision: 3},
		{revision: 5},
		{revision: 999},
	} {
		t.Run(fmt.Sprintf("revision_%d", test.revision), func(t *testing.T) {
			assertTakeoverReplay(t, work, store, test.revision, test.state, accepted.Revision)
		})
	}
}

func TestLegacyTakeoverReplayWithoutRecordedRevisionSurvivesAcceptance(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	taken, err := work.TakeoverDelegationNode(ctx, "root", "repair", 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	taken.Nodes[0].History[0].TakeoverRevision = 0
	if err := store.Put(ctx, delegationPlanKind, "root", taken); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Get(ctx, delegationPlanKind, "root")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(doc.Data, []byte(`"takeover_revision"`)) {
		t.Fatalf("legacy takeover fixture unexpectedly contains takeover_revision: %s", doc.Data)
	}

	for _, test := range []struct {
		revision uint64
		state    string
	}{
		{revision: 4, state: "running"},
		{revision: 3},
		{revision: 5},
	} {
		t.Run(fmt.Sprintf("running/revision_%d", test.revision), func(t *testing.T) {
			assertTakeoverReplay(t, work, store, test.revision, test.state, 5)
		})
	}

	accepted, err := work.ReviewDelegationNode(ctx, "root", "repair", "accept", "parent verified the repair", 2)
	if err != nil || accepted.Nodes[0].State != "accepted" {
		t.Fatalf("legacy takeover parent acceptance = %+v err=%v", accepted, err)
	}
	for _, test := range []struct {
		revision uint64
		state    string
	}{
		{revision: 3, state: "accepted"},
		{revision: 4, state: "accepted"},
		{revision: 2},
		{revision: 5},
		{revision: 999},
	} {
		t.Run(fmt.Sprintf("accepted_revision_5/revision_%d", test.revision), func(t *testing.T) {
			assertTakeoverReplay(t, work, store, test.revision, test.state, accepted.Revision)
		})
	}
	accepted.Revision = 6
	if err := store.Put(ctx, delegationPlanKind, "root", accepted); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		revision uint64
		state    string
	}{
		{revision: 4, state: "accepted"},
		{revision: 5, state: "accepted"},
		{revision: 3},
		{revision: 2},
		{revision: 999},
	} {
		t.Run(fmt.Sprintf("accepted_revision_6/revision_%d", test.revision), func(t *testing.T) {
			assertTakeoverReplay(t, work, store, test.revision, test.state, 6)
		})
	}
}

func assertTakeoverReplay(t *testing.T, work *Work, store *delegationMemoryRecords, revision uint64, state string, planRevision uint64) {
	t.Helper()
	before, err := store.Get(context.Background(), delegationPlanKind, "root")
	if err != nil {
		t.Fatal(err)
	}
	plan, replayErr := work.TakeoverDelegationNode(context.Background(), "root", "repair", revision, 1)
	after, err := store.Get(context.Background(), delegationPlanKind, "root")
	if err != nil {
		t.Fatal(err)
	}
	if before.Version != after.Version || !bytes.Equal(before.Data, after.Data) {
		t.Fatalf("takeover replay at revision %d mutated the plan", revision)
	}
	if state == "" {
		if replayErr == nil {
			t.Fatalf("takeover replay accepted out-of-window revision %d", revision)
		}
		return
	}
	if replayErr != nil || plan.Revision != planRevision || plan.Nodes[0].State != state || plan.Nodes[0].Attempt != 2 {
		t.Fatalf("takeover replay at revision %d = %+v err=%v", revision, plan, replayErr)
	}
}

func TestSupersededChildIDsIncludeHistoryOnRejectedParentAssignment(t *testing.T) {
	plan := DelegationPlan{
		RejectedHistory: []DelegationNode{{
			ID: "repair", Owner: "parent", State: "rejected", Attempt: 2,
			History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "blocked", ChildID: "original-child"}},
		}},
		Nodes: []DelegationNode{{
			ID: "repair-replacement", Owner: "child", State: "review", ChildID: "replacement-child",
		}},
	}
	archived := excludedDelegationChildIDs(plan)
	if !archived["original-child"] {
		t.Fatal("original child from nested takeover history was not excluded")
	}
	if archived["replacement-child"] {
		t.Fatal("current replacement child was excluded from final evidence")
	}
}

func TestConcurrentTakeoverIsSingleAndIdempotent(t *testing.T) {
	ctx := context.Background()
	work, _, _ := takeoverFixture(t, "rejected", "completed", nil)
	const callers = 16
	results := make(chan DelegationPlan, callers)
	errorsFound := make(chan error, callers)
	var wait sync.WaitGroup
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			plan, err := work.TakeoverDelegationNode(ctx, "root", "repair", 4, 1)
			if err != nil {
				errorsFound <- err
				return
			}
			results <- plan
		}()
	}
	wait.Wait()
	close(results)
	close(errorsFound)
	for err := range errorsFound {
		t.Errorf("concurrent takeover failed: %v", err)
	}
	var revision uint64
	count := 0
	for plan := range results {
		count++
		if revision == 0 {
			revision = plan.Revision
		}
		if plan.Revision != revision || len(plan.Nodes[0].History) != 1 || plan.Nodes[0].Attempt != 2 {
			t.Errorf("concurrent result differs from the single takeover: %+v", plan)
		}
	}
	if count != callers || revision != 5 {
		t.Fatalf("successful idempotent takeovers=%d revision=%d, want %d at revision 5", count, revision, callers)
	}
}

func TestTakeoverBlocksPendingAndUncertainEffects(t *testing.T) {
	for _, test := range []struct {
		name       string
		state      string
		operations []agent.OperationRecord
	}{
		{name: "pending operation", state: "failed", operations: []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}}},
		{name: "in doubt child", state: "in_doubt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			work, _, _ := takeoverFixture(t, "blocked", test.state, test.operations)
			if _, err := work.TakeoverDelegationNode(context.Background(), "root", "repair", 4, 1); !errors.Is(err, agent.ErrOperationInDoubt) {
				t.Fatalf("uncertain child effect takeover error = %v", err)
			}
			plan, err := work.GetDelegationPlan(context.Background(), "root")
			if err != nil || plan.Revision != 4 || plan.Nodes[0].Owner != "child" {
				t.Fatalf("blocked effect changed assignment: %+v err=%v", plan, err)
			}
		})
	}
}

func TestSupervisionOnlyPrefersTakeoverWhenChildIsEligible(t *testing.T) {
	for _, test := range []struct {
		name         string
		outcome      string
		status       ChildStatus
		operations   []agent.OperationRecord
		missing      bool
		wantAction   string
		wantTakeover bool
	}{
		{
			name:       "pending durable operation",
			outcome:    "failed",
			status:     ChildFailed,
			operations: []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}},
			wantAction: "reconcile_uncertain_effect",
		},
		{name: "missing child record", outcome: "failed", status: ChildFailed, missing: true, wantAction: "review_or_replan"},
		{name: "running child", outcome: "running", status: ChildRunning, wantAction: "monitor_child"},
		{name: "in-doubt child", outcome: "in_doubt", status: ChildFailed, wantAction: "reconcile_uncertain_effect"},
		{name: "eligible settled child", outcome: "failed", status: ChildFailed, wantAction: "takeover_preferred_or_change_retry_strategy", wantTakeover: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			work, store, plan := takeoverFixture(t, "blocked", test.outcome, test.operations)
			child, err := work.child(ctx, plan.Nodes[0].ChildID)
			if err != nil {
				t.Fatal(err)
			}
			child.Status = test.status
			if test.status == ChildRunning {
				child.Outcome = Result{ID: child.ID, State: "running"}
			}
			if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
				t.Fatal(err)
			}
			if test.missing {
				plan.Nodes[0].ChildID = "missing-child"
			}
			plan.Nodes[0].History = []DelegationAttempt{
				{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
				{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
			}
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}
			snapshot, err := work.Supervision(ctx, "root")
			if err != nil {
				t.Fatal(err)
			}
			var current SupervisionAssignment
			for _, assignment := range snapshot.Assignments {
				if assignment.NodeID == "repair" && !assignment.Archived {
					current = assignment
				}
			}
			if current.NextAction != test.wantAction {
				t.Fatalf("takeover readiness action = %q, want %q: %+v", current.NextAction, test.wantAction, current)
			}
			if _, err := work.TakeoverDelegationNode(ctx, "root", "repair", plan.Revision, plan.Nodes[0].Attempt); test.wantTakeover && err != nil {
				t.Fatalf("eligible takeover failed: %v", err)
			} else if !test.wantTakeover && err == nil {
				t.Fatal("takeover succeeded although supervision did not recommend it")
			}
		})
	}
}

func TestCompletionGuidanceReconcilesUncertainRejectedChildBeforeTakeover(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "rejected", "failed", []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}})
	plan.Nodes[0].History = []DelegationAttempt{
		{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
		{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	supervision, err := work.Supervision(ctx, "root")
	var current SupervisionAssignment
	for _, assignment := range supervision.Assignments {
		if assignment.NodeID == "repair" && !assignment.Archived {
			current = assignment
		}
	}
	if err != nil || current.NextAction != "reconcile_uncertain_effect" {
		t.Fatalf("supervision did not require effect reconciliation: %+v err=%v", supervision.Assignments, err)
	}

	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion decision=%v err=%v", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
		t.Fatalf("completion guidance was not published: %+v", steering)
	}
	text := steering[len(steering)-1].Content[0].Text
	if !strings.Contains(text, "reconcile") || strings.Contains(text, "subagent_takeover") {
		t.Fatalf("completion guidance disagrees with supervision: %q", text)
	}
}

func TestFailedChildCompletionGuidanceReconcilesUncertainEffectBeforeTakeover(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "blocked", "failed", []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}})
	plan.Nodes[0].History = []DelegationAttempt{
		{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
		{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	supervision, err := work.Supervision(ctx, "root")
	var current SupervisionAssignment
	for _, assignment := range supervision.Assignments {
		if assignment.NodeID == "repair" && !assignment.Archived {
			current = assignment
		}
	}
	if err != nil || current.NextAction != "reconcile_uncertain_effect" {
		t.Fatalf("supervision did not require effect reconciliation: %+v err=%v", supervision.Assignments, err)
	}

	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion decision=%v err=%v", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
		t.Fatalf("completion guidance was not published: %+v", steering)
	}
	text := steering[len(steering)-1].Content[0].Text
	if !strings.Contains(text, "reconcile") || strings.Contains(text, "subagent_takeover") {
		t.Fatalf("completion guidance disagrees with supervision: %q", text)
	}
}

func TestSupervisionDoesNotRecommendTakeoverForParentOwnedRejection(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "rejected", "completed", nil)
	plan.Nodes[0].Attempt = 2
	plan.Nodes[0].DeliveryState = "invalid"
	plan.Nodes[0].History = []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child, err := work.child(ctx, plan.Nodes[0].ChildID)
	if err != nil {
		t.Fatal(err)
	}
	child.attempt = 2
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}

	taken, err := work.TakeoverDelegationNode(ctx, "root", "repair", plan.Revision, 2)
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := work.ReviewDelegationNode(ctx, "root", "repair", "reject", "parent attempt needs a new plan", taken.Nodes[0].Attempt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := work.TakeoverDelegationNode(ctx, "root", "repair", rejected.Revision, rejected.Nodes[0].Attempt); err == nil {
		t.Fatal("parent-owned rejected attempt was taken over")
	}

	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, assignment := range snapshot.Assignments {
		if assignment.NodeID == "repair" && !assignment.Archived {
			if assignment.AssignmentOwner != "parent" || assignment.NextAction != "review_or_replan" {
				t.Fatalf("parent-owned rejection has invalid recovery guidance: %+v", assignment)
			}
			return
		}
	}
	t.Fatalf("current assignment missing from supervision: %+v", snapshot.Assignments)
}

func TestCompletionPreservesTakeoverGuidanceForRejectedSibling(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}}
	plan := DelegationPlan{ParentID: "root", RootID: "root", Revision: 4, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "failed-sibling", Owner: "child", State: "blocked", ChildID: "failed-child", Attempt: 1, Rejected: "child did not finish"},
		{ID: "rejected-node", Owner: "child", State: "rejected", ChildID: "rejected-child", Attempt: 3, Rejected: "invalid result", History: []DelegationAttempt{
			{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
			{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
		}},
	}}
	for _, child := range []Child{
		{ID: "failed-child", ParentID: "root", Status: ChildFailed, Outcome: Result{ID: "failed-child", State: "failed", ExitCode: 1}},
		{ID: "rejected-child", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "rejected-child", State: "completed"}},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	supervision, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var rejectedAssignment SupervisionAssignment
	for _, assignment := range supervision.Assignments {
		if assignment.NodeID == "rejected-node" && !assignment.Archived {
			rejectedAssignment = assignment
		}
	}
	if rejectedAssignment.NextAction != "takeover_preferred_or_change_retry_strategy" {
		t.Fatalf("supervision did not prefer takeover for rejected node: %+v", rejectedAssignment)
	}

	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion decision=%v err=%v", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
		t.Fatalf("completion guidance was not published: %+v", steering)
	}
	text := steering[len(steering)-1].Content[0].Text
	if !strings.Contains(text, "rejected-node") || !strings.Contains(text, "prefer subagent_takeover") {
		t.Fatalf("failed sibling suppressed rejected-node takeover guidance: %q", text)
	}
}

func TestCompletionSteersEligibleCanceledChildTakeover(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "blocked", "failed", nil)
	plan.Nodes[0].History = []DelegationAttempt{
		{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
		{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
	}
	child, err := work.child(ctx, plan.Nodes[0].ChildID)
	if err != nil {
		t.Fatal(err)
	}
	child.Status = ChildCanceled
	child.Outcome = Result{ID: child.ID, State: "canceled"}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	supervision, err := work.Supervision(ctx, "root")
	var current SupervisionAssignment
	for _, assignment := range supervision.Assignments {
		if assignment.NodeID == "repair" && !assignment.Archived {
			current = assignment
		}
	}
	if err != nil || current.NextAction != "takeover_preferred_or_change_retry_strategy" {
		t.Fatalf("supervision did not prefer takeover for canceled child: %+v err=%v", supervision.Assignments, err)
	}
	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion did not steer eligible canceled child: decision=%v err=%v", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 || !strings.Contains(steering[len(steering)-1].Content[0].Text, "subagent_takeover") {
		t.Fatalf("eligible canceled child takeover guidance missing: %+v", steering)
	}
	currentPlan, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := work.TakeoverDelegationNode(ctx, "root", "repair", currentPlan.Revision, currentPlan.Nodes[0].Attempt); err != nil {
		t.Fatalf("handler rejected the same canceled child: %v", err)
	}
}

func TestParentOwnedRejectionCompletionUsesConsistentReplanGuidance(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "rejected", "completed", nil)
	plan.Nodes[0].Attempt = 2
	plan.Nodes[0].DeliveryState = "invalid"
	plan.Nodes[0].History = []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child, err := work.child(ctx, plan.Nodes[0].ChildID)
	if err != nil {
		t.Fatal(err)
	}
	child.attempt = 2
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	taken, err := work.TakeoverDelegationNode(ctx, "root", "repair", plan.Revision, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "repair", "reject", "parent attempt needs a new plan", taken.Nodes[0].Attempt); err != nil {
		t.Fatal(err)
	}

	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion decision=%v err=%v", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
		t.Fatalf("completion guidance was not published: %+v", steering)
	}
	text := steering[len(steering)-1].Content[0].Text
	if strings.Contains(text, "only when changing scope") || !strings.Contains(text, "review or replan") || !strings.Contains(text, "fresh assignment ID") {
		t.Fatalf("parent-owned rejection guidance conflicts with its replan requirement: %q", text)
	}
}

func TestCloseRequiresAuthorizationAndSettledReconciledChild(t *testing.T) {
	ctx := context.Background()
	t.Run("legacy recorded close replay", func(t *testing.T) {
		work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
		plan := DelegationPlan{
			ParentID: "root", RootID: "root", Revision: 5, Decision: "delegate",
			Nodes: []DelegationNode{{
				ID: "repair", Owner: "parent", State: "abandoned", Attempt: 1,
				AbandonedBy: "root", AbandonReason: "No longer needed", AbandonRevision: 4,
			}},
		}
		if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
			t.Fatal(err)
		}
		stored, err := work.GetDelegationPlan(ctx, "root")
		if err != nil || stored.Nodes[0].Optional {
			t.Fatalf("legacy close did not decode as required: %+v err=%v", stored.Nodes[0], err)
		}
		replayed, err := work.CloseDelegationNode(ctx, "root", "repair", 4, 1, "No longer needed")
		if err != nil || replayed.Revision != 5 || replayed.Nodes[0].State != "abandoned" {
			t.Fatalf("legacy close replay = %+v err=%v", replayed, err)
		}
	})
	t.Run("required assignment", func(t *testing.T) {
		work, store, plan := takeoverFixture(t, "blocked", "failed", nil)
		plan.Nodes[0].Owner = "parent"
		if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
			t.Fatal(err)
		}
		if _, err := work.CloseDelegationNode(ctx, "root", "repair", 4, 1, "No longer needed"); err == nil || !strings.Contains(err.Error(), "optional") {
			t.Fatalf("required assignment close error = %v", err)
		}
		current, err := work.GetDelegationPlan(ctx, "root")
		if err != nil || current.Revision != 4 || current.Nodes[0].State != "blocked" {
			t.Fatalf("required assignment changed after close attempt: %+v err=%v", current, err)
		}
	})
	t.Run("restricted parent", func(t *testing.T) {
		work, _, _ := takeoverFixture(t, "blocked", "failed", nil)
		work.Service.Guard = &Guard{}
		work.Service.Guard.SetDelegationMode("root", delegationRestricted)
		if _, err := work.CloseDelegationNode(ctx, "root", "repair", 4, 1, "No longer needed"); err == nil {
			t.Fatal("restricted parent closed a delegation assignment")
		}
	})
	t.Run("running child", func(t *testing.T) {
		work, store, plan := takeoverFixture(t, "blocked", "failed", nil)
		plan.Nodes[0].Optional = true
		if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
			t.Fatal(err)
		}
		child := Child{ID: "child-repair", ParentID: "root", Status: ChildRunning, attempt: 1, Outcome: Result{ID: "child-repair", State: "running"}}
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
		if _, err := work.CloseDelegationNode(ctx, "root", "repair", 4, 1, "No longer needed"); err == nil || !strings.Contains(err.Error(), "must settle") {
			t.Fatalf("active child close error = %v", err)
		}
		plan, err := work.GetDelegationPlan(ctx, "root")
		if err != nil || plan.Revision != 4 || plan.Nodes[0].State != "blocked" {
			t.Fatalf("active child close changed the plan: %+v err=%v", plan, err)
		}
	})
	for _, test := range []struct {
		name       string
		state      string
		operations []agent.OperationRecord
	}{
		{name: "pending approval", state: "waiting_approval"},
		{name: "pending operation", state: "failed", operations: []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}}},
		{name: "uncertain effect", state: "in_doubt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			work, store, plan := takeoverFixture(t, "blocked", test.state, test.operations)
			plan.Nodes[0].Optional = true
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}
			if test.name == "pending approval" {
				child := Child{ID: "child-repair", ParentID: "root", Status: ChildWaitingApproval, attempt: 1, Outcome: Result{ID: "child-repair", State: "awaiting_approval", ExitCode: 3}}
				if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := work.CloseDelegationNode(ctx, "root", "repair", 4, 1, "No longer needed")
			if test.name == "pending approval" {
				if !errors.Is(err, ErrChildrenPending) {
					t.Fatalf("pending approval close error = %v", err)
				}
			} else if !errors.Is(err, agent.ErrOperationInDoubt) {
				t.Fatalf("uncertain child close error = %v", err)
			}
			plan, planErr := work.GetDelegationPlan(ctx, "root")
			if planErr != nil || plan.Revision != 4 || plan.Nodes[0].State != "blocked" {
				t.Fatalf("unsafe close changed the plan: %+v err=%v", plan, planErr)
			}
		})
	}
}

func TestCloseSettledOptionalChildUsesLogicalAttemptAfterLeaseReclaim(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "blocked", "failed", nil)
	plan.Nodes[0].Optional = true
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child, err := work.child(ctx, plan.Nodes[0].ChildID)
	if err != nil {
		t.Fatal(err)
	}
	child.attempt = 2
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	reason := "The settled optional assignment is no longer needed."
	if _, err := work.CloseDelegationNode(ctx, "root", "repair", plan.Revision, 2, reason); err == nil || !strings.Contains(err.Error(), "current attempt is 1") {
		t.Fatalf("close with reclaimed lease count did not report logical attempt 1: %v", err)
	}
	closed, err := work.CloseDelegationNode(ctx, "root", "repair", plan.Revision, 1, reason)
	if err != nil {
		t.Fatalf("close with logical attempt 1 failed after lease reclaim: %v", err)
	}
	if node := closed.Nodes[0]; node.State != "abandoned" || node.Attempt != 1 || node.ChildID != child.ID {
		t.Fatalf("close changed logical attempt or child identity: %+v", node)
	}
	replayed, err := work.CloseDelegationNode(ctx, "root", "repair", plan.Revision, 1, reason)
	if err != nil || replayed.Revision != closed.Revision || replayed.Nodes[0].ChildID != child.ID {
		t.Fatalf("identical logical close replay failed: plan=%+v err=%v", replayed, err)
	}
}

func TestDelegationActionsUseReportedLogicalAttemptAfterLeaseReclaim(t *testing.T) {
	for _, test := range []struct {
		name  string
		state string
	}{
		{name: "close", state: "blocked"},
		{name: "review", state: "blocked"},
		{name: "retry", state: "rejected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			work, store, plan := takeoverFixture(t, test.state, "failed", nil)
			if test.name == "retry" {
				plan, err := work.GetDelegationPlan(ctx, "root")
				if err != nil {
					t.Fatal(err)
				}
				child, childErr := work.child(ctx, plan.Nodes[0].ChildID)
				if childErr != nil {
					t.Fatal(childErr)
				}
				child.Status = ChildCompleted
				child.Outcome = Result{ID: child.ID, State: "completed", ExitCode: 0, Text: "completed delivery"}
				if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
					t.Fatal(err)
				}
			}
			plan.Nodes[0].Attempt = 2
			plan.Nodes[0].Optional = test.name == "close"
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}
			child, err := work.child(ctx, plan.Nodes[0].ChildID)
			if err != nil {
				t.Fatal(err)
			}
			child.attempt = 3
			if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
				t.Fatal(err)
			}

			supervision, err := work.Supervision(ctx, "root")
			if err != nil {
				t.Fatal(err)
			}
			if len(supervision.Assignments) != 1 || supervision.Assignments[0].Attempt != 2 {
				t.Fatalf("supervision reported a lease counter instead of logical attempt 2: %+v", supervision.Assignments)
			}
			reportedAttempt := supervision.Assignments[0].Attempt
			switch test.name {
			case "close":
				closed, closeErr := work.CloseDelegationNode(ctx, "root", "repair", plan.Revision, reportedAttempt, "The optional assignment is no longer needed.")
				if closeErr != nil || closed.Nodes[0].State != "abandoned" {
					t.Fatalf("close rejected the reported logical attempt: plan=%+v err=%v", closed, closeErr)
				}
			case "review":
				reviewed, reviewErr := work.ReviewDelegationNode(ctx, "root", "repair", "reject", "The delivery still needs evidence.", reportedAttempt)
				if reviewErr != nil || reviewed.Nodes[0].State != "rejected" {
					t.Fatalf("review rejected the reported logical attempt: plan=%+v err=%v", reviewed, reviewErr)
				}
			case "retry":
				work.MaxConcurrent = 0
				retried, retryErr := work.RetryDelegationNode(ctx, "root", "repair", plan.Revision, reportedAttempt, "Add the missing verification evidence.")
				if retryErr != nil || retried.Nodes[0].Attempt != 3 {
					t.Fatalf("retry did not advance from the reported logical attempt: plan=%+v err=%v", retried, retryErr)
				}
			}
		})
	}
}

func takeoverFixture(t *testing.T, state, outcomeState string, operations []agent.OperationRecord) (*Work, *delegationMemoryRecords, DelegationPlan) {
	t.Helper()
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	serviceStore := &supervisorExecutionStore{operations: operations}
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Store: serviceStore}
	exitCode := 1
	status := ChildFailed
	if state == "rejected" {
		status = ChildCompleted
		exitCode = 0
	}
	if outcomeState == "in_doubt" {
		status = ChildFailed
		exitCode = 4
	}
	plan := DelegationPlan{ParentID: "root", Revision: 4, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair", Owner: "child", State: state, ChildID: "child-repair", Attempt: 1, Rejected: "child stopped before verification"},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child := Child{ID: "child-repair", ParentID: "root", Status: status, attempt: 1, Outcome: Result{ID: "child-repair", State: outcomeState, ExitCode: exitCode}}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	return work, store, plan
}
