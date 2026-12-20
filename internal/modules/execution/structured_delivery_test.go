package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestSupervisionProjectsStructuredDeliverySeparatelyFromRunAndReview(t *testing.T) {
	tests := []struct {
		name         string
		structured   string
		wantDelivery string
		acceptable   bool
	}{
		{
			name:         "zero findings with evidence",
			structured:   `{"status":"ready_for_review","summary":"No defects found","findings":[],"evidence":["Reviewed parser.go and parser_test.go"]}`,
			wantDelivery: "ready_for_review",
			acceptable:   true,
		},
		{
			name:         "partial delivery",
			structured:   `{"status":"partial","summary":"One area remains unchecked","findings":["Unicode path not checked"],"evidence":["Ran parser unit tests"]}`,
			wantDelivery: "partial",
			acceptable:   true,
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
				DeliveryContractVersion: 1,
				Outcome:                 Result{ID: "child-run", State: "completed", Text: "delivery summary", StructuredOutput: json.RawMessage(test.structured)},
				attempt:                 1,
			}
			if err := store.Put(ctx, "children", child.ID, child); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{
				Workspace: "/workspace", RootID: "root", ParentID: "root", Revision: 1,
				Decision: "delegate", Reason: "review the structured result",
				Nodes: []DelegationNode{{ID: "review", Objective: "Inspect parser", Deliverable: "Report findings", Owner: "child", State: "review", ChildID: child.ID, Attempt: 1}},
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
