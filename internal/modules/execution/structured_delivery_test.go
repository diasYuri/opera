package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSupervisionProjectsStructuredDeliverySeparatelyFromRunAndReview(t *testing.T) {
	tests := []struct {
		name            string
		structured      string
		storedState     string
		wantDelivery    string
		wantDiagnostic  string
		acceptable      bool
		requireComplete bool
		optional        bool
	}{
		{
			name:         "zero findings with evidence",
			structured:   `{"status":"ready_for_review","summary":"No defects found","findings":[],"evidence":["Reviewed parser.go and parser_test.go"]}`,
			wantDelivery: "ready_for_review",
			acceptable:   true,
		},
		{
			name:         "versioned plain text is not a delivery contract",
			storedState:  "ready_for_review",
			wantDelivery: "invalid",
			acceptable:   false,
		},
		{
			name:         "partial delivery",
			structured:   `{"status":"partial","summary":"One area remains unchecked","findings":["Unicode path not checked"],"evidence":["Ran parser unit tests"]}`,
			wantDelivery: "partial",
			acceptable:   true,
		},
		{
			name:            "partial required delivery under the new plan policy",
			structured:      `{"status":"partial","summary":"One area remains unchecked","findings":[],"evidence":["Read parser.go"]}`,
			wantDelivery:    "partial",
			requireComplete: true,
		},
		{
			name:            "partial optional delivery under the new plan policy",
			structured:      `{"status":"partial","summary":"One area remains unchecked","findings":[],"evidence":["Read parser.go"]}`,
			wantDelivery:    "partial",
			requireComplete: true,
			optional:        true,
			acceptable:      true,
		},
		{
			name:         "invalid contract",
			structured:   `{"status":"ready_for_review","summary":"No evidence","findings":[],"evidence":[]}`,
			wantDelivery: "invalid",
			acceptable:   false,
		},
		{
			name:         "unknown contract status",
			structured:   `{"status":"refused","summary":"Cannot help","findings":[],"evidence":["provider signal required"]}`,
			wantDelivery: "invalid",
			acceptable:   false,
		},
		{
			name:           "blocked delivery with evidence objects",
			structured:     `{"status":"blocked","summary":"Git unavailable","findings":[],"evidence":[{"item":"private raw evidence"}]}`,
			wantDelivery:   "invalid",
			wantDiagnostic: "Set evidence to an array",
		},
		{
			name:           "blocked delivery with unsupported fields",
			structured:     `{"status":"blocked","summary":"Git unavailable","findings":[],"evidence":[],"private_extra_field":"raw output"}`,
			wantDelivery:   "invalid",
			wantDiagnostic: "Use only status, summary, findings and evidence",
		},
		{
			name:         "blocked delivery",
			structured:   `{"status":"blocked","summary":"Required file is missing","findings":[],"evidence":[]}`,
			wantDelivery: "blocked",
			acceptable:   false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := newDelegationMemoryRecords()
			work := NewWork(store, 2, 1)
			child := Child{
				ID: "child-run", ParentID: "root", Status: ChildCompleted,
				DeliveryState:           test.storedState,
				DeliveryContractVersion: 1,
				Outcome:                 Result{ID: "child-run", State: "completed", Text: "delivery summary", StructuredOutput: json.RawMessage(test.structured)},
				attempt:                 1,
			}
			if err := store.Put(ctx, "children", child.ID, child); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{
				Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
				Decision: "delegate", Reason: "review the structured result", RequireCompleteDelivery: test.requireComplete,
				Nodes: []DelegationNode{{ID: "review", Objective: "Inspect parser", Deliverable: "Report findings", Owner: "child", State: "review", DeliveryState: test.storedState, ChildID: child.ID, Attempt: 1, Optional: test.optional}},
			}
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}

			view, err := work.Supervision(ctx, "root")
			if err != nil {
				t.Fatal(err)
			}
			assignment := view.Assignments[0]
			if assignment.RunState != "completed" || assignment.State != "review" || assignment.DeliveryState != test.wantDelivery {
				t.Fatalf("projection = %+v, want run completed, review state, delivery %q", assignment, test.wantDelivery)
			}

			if test.wantDiagnostic != "" && (!strings.Contains(assignment.DeliveryDiagnostic, test.wantDiagnostic) || strings.Contains(assignment.DeliveryDiagnostic, "private")) {
				t.Fatalf("invalid delivery diagnostic = %q, want safe guidance %q", assignment.DeliveryDiagnostic, test.wantDiagnostic)
			}
			if test.wantDelivery != "invalid" && assignment.DeliveryDiagnostic != "" {
				t.Fatalf("valid contract had a diagnostic: %q", assignment.DeliveryDiagnostic)
			}

			_, err = work.ReviewDelegationNode(ctx, "root", "review", "accept", "Reviewed the current attempt and checked the reported evidence.", 1)
			if test.acceptable && err != nil {
				t.Fatalf("accepted valid delivery: %v", err)
			}
			if !test.acceptable && err == nil {
				t.Fatal("accepted delivery without a valid review contract")
			}
			if test.acceptable {
				plan, getErr := work.GetDelegationPlan(ctx, "root")
				if getErr != nil {
					t.Fatal(getErr)
				}
				accepted, found := delegationNodeByID(plan, "review")
				if !found || accepted.State != "accepted" || accepted.DeliveryState != test.wantDelivery {
					t.Fatalf("parent decision did not preserve the delivery type: %+v", accepted)
				}
			}
		})
	}
}

func TestDelegationPlanRevisionsPreserveRequiredDeliveryPolicy(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	proposed := DelegationPlan{Workspace: "/workspace", RootID: "root", ParentID: "root", Decision: "local", Reason: "Inspect locally"}
	first, err := work.reviseDelegationPlan(ctx, proposed)
	if err != nil || !first.RequireCompleteDelivery {
		t.Fatalf("new plan = %+v, %v", first, err)
	}
	revised, err := work.reviseDelegationPlan(ctx, proposed)
	if err != nil || !revised.RequireCompleteDelivery {
		t.Fatalf("revised new plan = %+v, %v", revised, err)
	}
	proposed.ParentID, proposed.RootID = "legacy", "legacy"
	legacy := proposed
	legacy.Revision = 1
	if err := store.Put(ctx, delegationPlanKind, legacy.ParentID, legacy); err != nil {
		t.Fatal(err)
	}
	revised, err = work.reviseDelegationPlan(ctx, proposed)
	if err != nil || revised.RequireCompleteDelivery {
		t.Fatalf("revised legacy plan = %+v, %v", revised, err)
	}
}

func TestAbandonedAssignmentKeepsCloseActionBesideInvalidDelivery(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{
		ID: "abandoned-child", ParentID: "root", Status: ChildCompleted, DeliveryContractVersion: 1,
		Outcome: Result{ID: "abandoned-child", State: "completed", StructuredOutput: json.RawMessage(`{"status":"ready_for_review","summary":"No evidence","findings":[],"evidence":[]}`)},
		attempt: 1,
	}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: "root", Revision: 2, Decision: "delegate",
		Nodes: []DelegationNode{{
			ID: "optional", Owner: "child", Optional: true, State: "abandoned", ChildID: child.ID,
			Attempt: 1, DeliveryContractVersion: 1, AbandonedBy: "root", AbandonReason: "No longer needed", AbandonRevision: 1,
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	assignment := view.Assignments[0]
	if assignment.State != "abandoned" || assignment.DeliveryState != "invalid" || assignment.Reason != "assignment_abandoned" || assignment.NextAction != "inspect_abandonment" || assignment.AbandonReason != "No longer needed" {
		t.Fatalf("abandonment action was overwritten by delivery classification: %+v", assignment)
	}
}

func TestSupervisionKeepsLegacyCompletedDeliveryReviewable(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{ID: "legacy-child", ParentID: "legacy-root", Status: ChildCompleted, Outcome: Result{ID: "legacy-child", State: "completed", Text: "legacy result"}, attempt: 1}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "legacy-root", ParentID: "legacy-root", Revision: 1,
		Decision: "delegate", Reason: "read legacy delivery",
		Nodes: []DelegationNode{{ID: "legacy", Objective: "Inspect", Deliverable: "Findings", Owner: "child", State: "review", ChildID: child.ID, Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "legacy-root", plan); err != nil {
		t.Fatal(err)
	}

	view, err := work.Supervision(ctx, "legacy-root")
	if err != nil {
		t.Fatal(err)
	}
	if got := view.Assignments[0].DeliveryState; got != "ready_for_review" {
		t.Fatalf("legacy delivery state = %q, want ready_for_review", got)
	}
	if _, err := work.ReviewDelegationNode(ctx, "legacy-root", "legacy", "accept", "Reviewed the legacy result and verified its evidence.", 1); err != nil {
		t.Fatalf("accepted legacy result: %v", err)
	}
	plan, err = work.GetDelegationPlan(ctx, "legacy-root")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Nodes[0].State != "accepted" || plan.Nodes[0].DeliveryState != "ready_for_review" {
		t.Fatalf("legacy review decision = %+v", plan.Nodes[0])
	}
}

func TestLegacyStructuredOutputRemainsReviewableWithoutDeliveryContractVersion(t *testing.T) {
	var child Child
	if err := json.Unmarshal([]byte(`{"id":"legacy-child","status":"completed","outcome":{"state":"completed","text":"legacy structured result","structured_output":{"answer":"legacy schema"}}}`), &child); err != nil {
		t.Fatal(err)
	}
	if got := childDeliveryState(child); got != "ready_for_review" {
		t.Fatalf("legacy structured delivery state = %q, want ready_for_review", got)
	}
}

func TestVersionedDeliveryWithoutLinkedChildCannotBeAccepted(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
		Decision: "delegate", Reason: "review versioned delivery",
		Nodes: []DelegationNode{{
			ID: "review", Owner: "child", State: "review", DeliveryState: "ready_for_review",
			DeliveryContractVersion: 1, ChildID: "missing-child", Attempt: 1,
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "review", "accept", "Reviewed the current attempt.", 1); err == nil {
		t.Fatal("accepted a versioned delivery without its linked child evidence")
	}
}

func TestVersionedNodeValidatesLinkedChildWithNodeContract(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{ID: "legacy-child", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "legacy-child", State: "completed", Text: "unstructured legacy text"}}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
		Decision: "delegate", Reason: "validate linked child with the plan contract",
		Nodes: []DelegationNode{{
			ID: "review", Owner: "child", State: "review", DeliveryState: "ready_for_review",
			DeliveryContractVersion: 1, ChildID: child.ID, Attempt: 1,
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "review", "accept", "Reviewed the current attempt.", 1); err == nil {
		t.Fatal("accepted unstructured linked child output under a versioned plan")
	}
}

func TestRefreshClassifiesLinkedChildUsingAssignmentDeliveryContract(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{ID: "legacy-child", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "legacy-child", State: "completed", Text: "unstructured legacy text"}}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
		Decision: "delegate", Reason: "refresh versioned delivery classification",
		Nodes: []DelegationNode{{ID: "review", Owner: "child", State: "running", DeliveryContractVersion: 1, ChildID: child.ID, Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	refreshed, err := work.refreshDelegationChildren(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if got := refreshed.Nodes[0].DeliveryState; got != "invalid" {
		t.Fatalf("refreshed delivery state = %q, want invalid for uncontracted versioned output", got)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "review", "accept", "Inspected the child output.", 1); err == nil {
		t.Fatal("accepted uncontracted versioned output after plan refresh")
	}
}

func TestClaimClearsDeliveryClassificationAndStaleDiagnostics(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	approval := Child{
		ID: "approval-child", ParentID: "root", Status: ChildWaitingApproval,
		DeliveryState: "blocked", DeliveryContractVersion: 1, Error: "stale execution diagnostic",
		LegacyResult: json.RawMessage(`{"text":"stale result"}`),
		Outcome:      Result{ID: "approval-child", State: "awaiting_approval", ExitCode: 3, Text: "stale result", Approval: &Approval{ID: "approve-1"}},
		attempt:      1,
	}
	if err := store.Put(ctx, "children", approval.ID, approval); err != nil {
		t.Fatal(err)
	}

	claimed, err := work.claimChild(ctx, approval.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Status != ChildRunning || claimed.DeliveryState != "" || claimed.DeliveryContractVersion != 1 || claimed.Error != "" || len(claimed.LegacyResult) != 0 || claimed.Outcome.State != "running" || claimed.Outcome.Text != "" || claimed.Outcome.Approval != nil {
		t.Fatalf("claimed attempt retained stale delivery diagnostics or lost its contract: %+v", claimed)
	}
}

func TestCancelRefreshesBlockedDeliveryClassification(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{
		ID: "approval-child", ParentID: "root", Status: ChildWaitingApproval,
		DeliveryState: "blocked", DeliveryContractVersion: 1,
		Outcome: Result{ID: "approval-child", State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "approve-1"}},
		attempt: 1,
	}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	if err := work.CancelChild(ctx, "root", child.ID); err != nil {
		t.Fatal(err)
	}
	canceled, err := work.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canceled.Status != ChildCanceled || canceled.DeliveryState != "canceled" || canceled.DeliveryContractVersion != 1 {
		t.Fatalf("canceled attempt retained a stale delivery classification: %+v", canceled)
	}
}

func TestCancelClearsScheduledRetry(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{
		ID: "retry-child", ParentID: "root", Status: ChildInterrupted,
		Outcome: Result{ID: "retry-child", State: "interrupted", ExitCode: 130},
		retryAt: time.Now().UTC().Add(time.Minute), retryCount: 1,
	}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	if err := work.CancelChild(ctx, "root", child.ID); err != nil {
		t.Fatal(err)
	}
	canceled, err := work.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canceled.Status != ChildCanceled || !canceled.retryAt.IsZero() {
		t.Fatalf("canceled child retained its scheduled retry: %+v", canceled)
	}
}

func TestSupervisionOmitsStaleRetryForCanceledChild(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := Child{
		ID: "canceled-child", ParentID: "root", Status: ChildCanceled,
		Outcome: Result{ID: "canceled-child", State: "canceled", ExitCode: 130},
		retryAt: time.Now().UTC().Add(time.Minute), retryCount: 1,
	}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	view, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 1 || view.Assignments[0].RetryAt != nil || view.Assignments[0].Reason != "child_canceled" || view.Assignments[0].NextAction != "review_or_replan" {
		t.Fatalf("canceled child supervision exposed stale retry: %+v", view.Assignments)
	}
}

func TestDeliverySignalsKeepFailureCancellationAndProviderRefusalDistinct(t *testing.T) {
	tests := []struct {
		name   string
		status ChildStatus
		err    error
		want   string
	}{
		{name: "provider refusal", status: ChildFailed, err: structuredRefusalFixture{}, want: "refused"},
		{name: "technical failure", status: ChildFailed, err: errors.New("provider unavailable"), want: "failure"},
		{name: "blocked approval", status: ChildWaitingApproval, want: "blocked"},
		{name: "canceled run after late provider signal", status: ChildCanceled, err: structuredRefusalFixture{}, want: "canceled"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyDelivery(Result{}, test.status, test.err, 1); got != test.want {
				t.Fatalf("delivery state = %q, want %q", got, test.want)
			}
		})
	}
}

type structuredRefusalFixture struct{}

func (structuredRefusalFixture) Error() string           { return "structured refusal" }
func (structuredRefusalFixture) StructuredRefusal() bool { return true }
