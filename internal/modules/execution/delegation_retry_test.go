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

func TestRetryDelegationNodeRejectsOverBudgetBriefWithoutMutation(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 0
	dependencyIDs := make([]string, 31)
	for index := range dependencyIDs {
		prefix := fmt.Sprintf("dependency-%02d-", index)
		id := prefix + strings.Repeat("d", 80-len(prefix))
		dependencyIDs[index] = id
		evidenceLength := 379
		if index == 0 {
			evidenceLength = 391
		}
		plan.Nodes = append(plan.Nodes, DelegationNode{
			ID: id, Objective: "Find evidence", Deliverable: "Evidence selected", Owner: "child",
			State: "accepted", Evidence: strings.Repeat("e", evidenceLength),
		})
	}
	target := plan.Nodes[0]
	target.ID = strings.Repeat("r", 80)
	target.Objective = strings.Repeat("o", 4096)
	target.Deliverable = strings.Repeat("d", 4096)
	target.DependsOn = dependencyIDs
	target.ReadScope = sizedDelegationScopes("read")
	target.WriteScope = sizedDelegationScopes("write")
	plan.Nodes[0] = target
	plan.Reason = "correct a rejected delivery without changing its assignment"
	if err := ValidateDelegationPlan(plan, "/workspace"); err != nil {
		t.Fatalf("over-budget candidate fixture is invalid: %v", err)
	}
	if _, err := delegationBrief(plan, target); err != nil {
		t.Fatalf("original brief should fit the budget before correction: %v", err)
	}
	correction := strings.Repeat("c", maxDelegationCorrectionBytes)
	candidate := target
	candidate.CorrectionContext = correction
	if _, err := delegationBrief(plan, candidate); err == nil {
		t.Fatal("fixture correction did not exceed the complete brief budget")
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.RetryDelegationNode(ctx, "root", target.ID, plan.Revision, 1, correction); err == nil {
		t.Fatal("over-budget correction was committed")
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil || current.Revision != plan.Revision || current.Nodes[0].Attempt != 1 || current.Nodes[0].State != "rejected" || current.Nodes[0].ChildID != target.ChildID || len(current.Nodes[0].History) != 0 {
		t.Fatalf("over-budget correction mutated the rejected attempt: plan=%+v err=%v", current, err)
	}
}

func sizedDelegationScopes(prefix string) []string {
	scopes := make([]string, 4)
	for index := range scopes {
		start := fmt.Sprintf("%s-%d-", prefix, index)
		scopes[index] = start + strings.Repeat("s", 500-len(start))
	}
	return scopes
}

func TestConcurrentRetryKeepsOneCurrentAttemptAndFencesLateReview(t *testing.T) {
	ctx := context.Background()
	work, store, plan := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 1
	correction := "Verify the parser fix with a regression test."
	candidate := plan.Nodes[0]
	candidate.Attempt = 2
	candidate.State = "pending"
	candidate.CorrectionContext = correction
	candidate.ChildID = ""
	candidate.Rejected = ""
	brief, err := delegationBrief(DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{candidate}}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	childID := childIDForAdmission("root", delegationAdmissionKey("repair", 2))
	activeChild := Child{
		ID: childID, ParentID: "root", Name: candidate.Objective, TaskID: candidate.TaskID, Status: ChildRunning,
		DeliveryState: "in_progress", attempt: 1, owner: "active-child-owner",
		Request: ChildRequest{ParentID: "root", Name: candidate.Objective, Prompt: brief},
	}
	if err := store.Put(ctx, "children", childID, storedChild{Child: activeChild}); err != nil {
		t.Fatal(err)
	}
	work.Service.activeMu.Lock()
	work.Service.active = map[string]activeOperation{"root": {ctx: ctx}}
	work.Service.activeMu.Unlock()
	const callers = 12
	results := make(chan DelegationPlan, callers)
	errorsFound := make(chan error, callers)
	var wait sync.WaitGroup
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			plan, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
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
		if plan.Revision != 5 || plan.Nodes[0].Attempt != 2 || len(plan.Nodes[0].History) != 1 || plan.Nodes[0].State != "running" || plan.Nodes[0].ChildID != childID {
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
	if current.Nodes[0].State != "running" || current.Nodes[0].Attempt != 2 || current.Nodes[0].ChildID != childID || current.Nodes[0].History[0].ChildID != prior.ID {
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
