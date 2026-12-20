package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/diasYuri/y/pkg/agent"
)

func TestRetryDelegationNodeArchivesRejectedAttemptAndPreservesIdentity(t *testing.T) {
	ctx := context.Background()
	work, store, initial := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 0
	initial.Nodes[0].DeliveryState = "ready_for_review"
	if err := store.Put(ctx, delegationPlanKind, "root", initial); err != nil {
		t.Fatal(err)
	}
	correction := "Add the missing regression check and report the exact command."

	retried, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
	if err != nil {
		t.Fatal(err)
	}
	current, ok := delegationNodeByID(retried, "repair")
	if !ok || current.Owner != "child" || current.State != "pending" || current.Attempt != 2 || current.ChildID != "" || current.DeliveryState != "" {
		t.Fatalf("retry did not preserve the assignment and create a pending child attempt: %+v", current)
	}
	if current.CorrectionContext != correction {
		t.Fatalf("correction context = %q, want %q", current.CorrectionContext, correction)
	}
	if len(current.History) != 1 || current.History[0].Attempt != 1 || current.History[0].ChildID != "child-repair" || current.History[0].State != "rejected" || current.History[0].DeliveryState != "ready_for_review" {
		t.Fatalf("rejected attempt was not archived: %+v", current.History)
	}

	replayed, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
	if err != nil || replayed.Revision != retried.Revision || len(replayed.Nodes[0].History) != 1 {
		t.Fatalf("identical retry was not idempotent: plan=%+v err=%v", replayed, err)
	}
}

func TestRetryDelegationNodeRejectsOversizedCorrectionWithoutMutation(t *testing.T) {
	ctx := context.Background()
	work, _, _ := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 0

	if _, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, strings.Repeat("x", maxDelegationCorrectionBytes+1)); err == nil {
		t.Fatal("oversized correction context was accepted")
	}
	plan, err := work.GetDelegationPlan(ctx, "root")
	if err != nil || plan.Revision != 4 || plan.Nodes[0].Attempt != 1 || plan.Nodes[0].State != "rejected" {
		t.Fatalf("invalid correction mutated the current attempt: plan=%+v err=%v", plan, err)
	}
}

func TestConcurrentRetryKeepsOneCurrentAttemptAndFencesLateReview(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 0
	const callers = 12
	results := make(chan DelegationPlan, callers)
	errorsFound := make(chan error, callers)
	var wait sync.WaitGroup
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			plan, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, "Verify the parser fix with a regression test.")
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
		t.Errorf("concurrent retry failed: %v", err)
	}
	count := 0
	for plan := range results {
		count++
		if plan.Revision != 5 || plan.Nodes[0].Attempt != 2 || len(plan.Nodes[0].History) != 1 {
			t.Errorf("concurrent retry did not return the single attempt: %+v", plan)
		}
	}
	if count != callers {
		t.Fatalf("successful retries=%d, want %d", count, callers)
	}

	prior, err := work.child(ctx, "child-repair")
	if err != nil {
		t.Fatal(err)
	}
	prior.Outcome.Text = "late result from rejected attempt"
	if err := store.Put(ctx, "children", prior.ID, storedChild{Child: prior}); err != nil {
		t.Fatal(err)
	}
	current, err := work.refreshDelegationChildren(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if current.Nodes[0].State != "pending" || current.Nodes[0].Attempt != 2 || current.Nodes[0].ChildID != "" || current.Nodes[0].History[0].ChildID != prior.ID {
		t.Fatalf("late prior result replaced or rewrote the current attempt: %+v", current.Nodes[0])
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "repair", "accept", "stale evidence", 1); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("current attempt %d", 2)) {
		t.Fatalf("stale review did not identify the current attempt: %v", err)
	}
}

func TestRetryBlocksUnresolvedAndUncertainEffects(t *testing.T) {
	for _, test := range []struct {
		name       string
		outcome    string
		operations []agent.OperationRecord
	}{
		{name: "pending operation", outcome: "completed", operations: []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}}},
		{name: "effect in doubt", outcome: "in_doubt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			work, _, _ := takeoverFixture(t, "rejected", test.outcome, test.operations)
			work.MaxConcurrent = 0
			if _, err := work.RetryDelegationNode(context.Background(), "root", "repair", 4, 1, "Repeat the verification with the missing regression case."); !errors.Is(err, agent.ErrOperationInDoubt) {
				t.Fatalf("retry with unresolved effect error = %v", err)
			}
			plan, err := work.GetDelegationPlan(context.Background(), "root")
			if err != nil || plan.Revision != 4 || plan.Nodes[0].State != "rejected" || plan.Nodes[0].Attempt != 1 {
				t.Fatalf("blocked retry changed the current assignment: plan=%+v err=%v", plan, err)
			}
		})
	}
}
