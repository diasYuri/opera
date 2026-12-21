package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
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

func TestConcurrentRetryAcceptsMatchingBlockedApprovalReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	work, memory, plan := takeoverFixture(t, "rejected", "completed", nil)
	barrier := &delegationRetryReservationBarrierRecords{
		delegationMemoryRecords: memory,
		reserved:                make(chan struct{}),
		release:                 make(chan struct{}, 1),
	}
	work.Store = barrier
	work.MaxConcurrent = 1
	correction := "Wait for approval and retain the same admitted child."
	candidate := plan.Nodes[0]
	candidate.Attempt = 2
	candidate.State = "pending"
	candidate.CorrectionContext = correction
	candidate.ChildID = ""
	brief, err := delegationBrief(DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{candidate}}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	childID := childIDForAdmission("root", delegationAdmissionKey("repair", 2))
	child := Child{
		ID: childID, ParentID: "root", Name: candidate.Objective, TaskID: candidate.TaskID, Status: ChildWaitingApproval,
		DeliveryState: "blocked", attempt: 3,
		Request: ChildRequest{ParentID: "root", Name: candidate.Objective, Prompt: brief},
	}
	if err := memory.Put(ctx, "children", childID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.Service.activeMu.Lock()
	work.Service.active = map[string]activeOperation{"root": {ctx: ctx}}
	work.Service.activeMu.Unlock()

	results := make(chan DelegationPlan, 2)
	errorsFound := make(chan error, 2)
	go func() {
		result, retryErr := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
		if retryErr != nil {
			errorsFound <- retryErr
			return
		}
		results <- result
	}()
	select {
	case <-barrier.reserved:
	case <-ctx.Done():
		t.Fatalf("first retry did not reach reservation CAS: %v", ctx.Err())
	}
	go func() {
		result, retryErr := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
		if retryErr != nil {
			errorsFound <- retryErr
			return
		}
		results <- result
	}()
	var second DelegationPlan
	select {
	case second = <-results:
	case retryErr := <-errorsFound:
		t.Fatalf("second identical retry failed before releasing first reservation: %v", retryErr)
	case <-ctx.Done():
		t.Fatalf("second identical retry did not complete: %v", ctx.Err())
	}
	if node, found := delegationNodeByID(second, "repair"); !found || node.State != "blocked_approval" || node.ChildID != childID || node.Attempt != 2 {
		t.Fatalf("second retry did not observe the admitted approval-blocked child: %+v", node)
	}
	select {
	case barrier.release <- struct{}{}:
	default:
	}
	var first DelegationPlan
	select {
	case first = <-results:
	case retryErr := <-errorsFound:
		t.Fatalf("first identical retry conflicted after the matching child was admitted: %v", retryErr)
	case <-ctx.Done():
		t.Fatalf("first identical retry did not complete: %v", ctx.Err())
	}
	if node, found := delegationNodeByID(first, "repair"); !found || node.State != "blocked_approval" || node.ChildID != childID || node.Attempt != 2 {
		t.Fatalf("first retry did not return the same admitted attempt: %+v", node)
	}
}

func TestQueuedChildReconciliationKeepsLogicalAssignmentAttempt(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	work.MaxConcurrent = 1
	node := DelegationNode{
		ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair",
		Owner: "child", State: "queued", Attempt: 2, CorrectionContext: "Continue the correction after lease reclaim.",
	}
	childID := childIDForAdmission("root", delegationAdmissionKey(node.ID, node.Attempt))
	node.ChildID = childID
	plan := DelegationPlan{
		ParentID: "root", RootID: "root", Revision: 5, Decision: "delegate", Reason: "reconcile the queued corrected attempt",
		Nodes: []DelegationNode{node},
	}
	brief, err := delegationBrief(plan, node)
	if err != nil {
		t.Fatal(err)
	}
	child := Child{
		ID: childID, ParentID: "root", Name: node.Objective, TaskID: node.TaskID, Status: ChildQueued,
		DeliveryState: "in_progress", attempt: 3, skillPrompt: delegationSkillPrompt(node),
		Request: ChildRequest{ParentID: "root", Name: node.Objective, Prompt: brief},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "children", childID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.Service.activeMu.Lock()
	work.Service.active = map[string]activeOperation{"root": {ctx: ctx}}
	work.Service.activeMu.Unlock()
	work.mu.Lock()
	work.jobs[childID] = &childJob{done: make(chan struct{})}
	work.mu.Unlock()

	refreshed, err := work.ScheduleDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Nodes[0].Attempt != 2 || refreshed.Nodes[0].ChildID != childID {
		t.Fatalf("queued child reconciliation changed logical assignment identity: %+v", refreshed.Nodes[0])
	}
}

func TestQueuedChildReconciliationDoesNotOverwriteNewerAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	work.MaxConcurrent = 1
	node := DelegationNode{
		ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair",
		Owner: "child", State: "queued", DeliveryState: "in_progress", Attempt: 2,
		CorrectionContext: "Continue the correction after lease reclaim.",
	}
	childID := childIDForAdmission("root", delegationAdmissionKey(node.ID, node.Attempt))
	node.ChildID = childID
	plan := DelegationPlan{
		ParentID: "root", RootID: "root", Revision: 5, Decision: "delegate", Reason: "reconcile a queued corrected attempt",
		Nodes: []DelegationNode{node},
	}
	brief, err := delegationBrief(plan, node)
	if err != nil {
		t.Fatal(err)
	}
	child := Child{
		ID: childID, ParentID: "root", Name: node.Objective, TaskID: node.TaskID, Status: ChildQueued,
		DeliveryState: "in_progress", attempt: 1, skillPrompt: delegationSkillPrompt(node),
		Request: ChildRequest{ParentID: "root", Name: node.Objective, Prompt: brief},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "children", childID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.Service.activeMu.Lock()
	work.Service.active = map[string]activeOperation{"root": {ctx: ctx}}
	work.Service.activeMu.Unlock()
	work.mu.Lock()
	work.jobs[childID] = &childJob{done: make(chan struct{})}
	work.mu.Unlock()
	barrier := &delegationQueuedReconcileBarrierRecords{
		delegationMemoryRecords: store,
		reserved:                make(chan struct{}),
		release:                 make(chan struct{}),
	}
	work.Store = barrier

	results := make(chan DelegationPlan, 1)
	errorsFound := make(chan error, 1)
	go func() {
		result, scheduleErr := work.ScheduleDelegationPlan(ctx, "root")
		if scheduleErr != nil {
			errorsFound <- scheduleErr
			return
		}
		results <- result
	}()
	select {
	case <-barrier.reserved:
	case <-ctx.Done():
		t.Fatalf("attempt 2 did not pause at queued reconciliation CAS: %v", ctx.Err())
	}

	newer := node
	newer.Attempt = 3
	newer.ChildID = childIDForAdmission("root", delegationAdmissionKey(node.ID, newer.Attempt))
	plan.Nodes[0] = newer
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	close(barrier.release)

	select {
	case err := <-errorsFound:
		t.Fatalf("schedule failed after the newer attempt won the CAS: %v", err)
	case result := <-results:
		if result.Nodes[0].Attempt != 3 || result.Nodes[0].ChildID != newer.ChildID {
			t.Fatalf("stale reconciliation overwrote the newer attempt identity: %+v", result.Nodes[0])
		}
	case <-ctx.Done():
		t.Fatalf("schedule did not finish after releasing the stale CAS: %v", ctx.Err())
	}
}

func TestDispatchFailureDoesNotBlockNewerQueuedAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	work.MaxConcurrent = 1
	node := DelegationNode{
		ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair",
		Owner: "child", State: "pending", Attempt: 2,
		CorrectionContext: "Continue the correction after lease reclaim.",
	}
	plan := DelegationPlan{
		ParentID: "root", RootID: "root", Revision: 5, Decision: "delegate", Reason: "dispatch the queued corrected attempt",
		Nodes: []DelegationNode{node},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work.Service.activeMu.Lock()
	work.Service.active = map[string]activeOperation{"root": {ctx: ctx}}
	work.Service.activeMu.Unlock()
	childID := childIDForAdmission("root", delegationAdmissionKey(node.ID, node.Attempt))
	lookupErr := errors.New("transient child lookup failure")
	barrier := &delegationDispatchLookupBarrierRecords{
		delegationMemoryRecords: store,
		lookupKey:               childID,
		lookupErr:               lookupErr,
		entered:                 make(chan struct{}),
		release:                 make(chan struct{}),
	}
	work.Store = barrier

	results := make(chan error, 1)
	go func() {
		_, scheduleErr := work.ScheduleDelegationPlan(ctx, "root")
		results <- scheduleErr
	}()
	select {
	case <-barrier.entered:
	case <-ctx.Done():
		t.Fatalf("attempt 2 did not pause at child lookup: %v", ctx.Err())
	}

	newer := node
	newer.State = "queued"
	newer.Attempt = 3
	newer.ChildID = childIDForAdmission("root", delegationAdmissionKey(node.ID, newer.Attempt))
	plan.Nodes[0] = newer
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	close(barrier.release)
	select {
	case scheduleErr := <-results:
		if !errors.Is(scheduleErr, lookupErr) {
			t.Fatalf("dispatch error = %v, want transient child lookup error", scheduleErr)
		}
	case <-ctx.Done():
		t.Fatalf("schedule did not return after releasing child lookup: %v", ctx.Err())
	}

	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if current.Nodes[0].State != "queued" || current.Nodes[0].Attempt != 3 || current.Nodes[0].ChildID != newer.ChildID || current.Nodes[0].Rejected != "" {
		t.Fatalf("attempt 2 dispatch failure changed the newer queued attempt: %+v", current.Nodes[0])
	}
}

func TestReservationRechecksDependenciesAfterPlanRevision(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	work, store, _ := takeoverFixture(t, "blocked", "failed", nil)
	work.MaxConcurrent = 1
	node := DelegationNode{
		ID: "repair", TaskID: "task-repair", Objective: "Repair the finding", Deliverable: "A verified repair",
		Owner: "child", State: "pending", Attempt: 2,
	}
	plan := DelegationPlan{
		ParentID: "root", RootID: "root", Revision: 5, Decision: "delegate", Reason: "reserve an assignment without dependencies",
		Nodes: []DelegationNode{node},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	barrier := &delegationRetryReservationBarrierRecords{
		delegationMemoryRecords: store,
		reserved:                make(chan struct{}),
		release:                 make(chan struct{}),
	}
	work.Store = barrier

	results := make(chan struct {
		plan DelegationPlan
		err  error
	}, 1)
	go func() {
		result, scheduleErr := work.ScheduleDelegationPlan(ctx, "root")
		results <- struct {
			plan DelegationPlan
			err  error
		}{plan: result, err: scheduleErr}
	}()
	select {
	case <-barrier.reserved:
	case <-ctx.Done():
		t.Fatalf("attempt 2 did not reach reservation CAS: %v", ctx.Err())
	}

	node.DependsOn = []string{"parent-prerequisite"}
	plan.Revision = 6
	plan.Nodes = []DelegationNode{
		node,
		{ID: "parent-prerequisite", TaskID: "task-prerequisite", Objective: "Complete the prerequisite", Deliverable: "Parent work is complete", Owner: "parent", State: "running"},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	close(barrier.release)

	select {
	case result := <-results:
		if result.err != nil {
			t.Fatalf("schedule returned an error after rechecking the revised plan: %v", result.err)
		}
	case <-ctx.Done():
		t.Fatalf("schedule did not finish after the plan revision: %v", ctx.Err())
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	currentNode, found := delegationNodeByID(current, "repair")
	if !found || currentNode.State != "pending" || currentNode.ChildID != "" {
		t.Fatalf("dependency-blocked assignment was reserved or dispatched: %+v", currentNode)
	}
}

func TestRetryReplayKeepsLogicalAttemptAfterChildLeaseReclaim(t *testing.T) {
	ctx := context.Background()
	work, store, _ := takeoverFixture(t, "rejected", "completed", nil)
	work.MaxConcurrent = 0
	correction := "Continue the correction with the same run identity."
	first, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
	if err != nil {
		t.Fatal(err)
	}
	childID := childIDForAdmission("root", delegationAdmissionKey("repair", 2))
	current := first.Nodes[0]
	current.State = "running"
	current.ChildID = childID
	first.Nodes[0] = current
	if err := store.Put(ctx, delegationPlanKind, "root", first); err != nil {
		t.Fatal(err)
	}
	child := Child{ID: childID, ParentID: "root", Status: ChildRunning, DeliveryState: "in_progress", attempt: 3}
	if err := store.Put(ctx, "children", childID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	refreshed, err := work.refreshDelegationChildren(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Nodes[0].Attempt != 2 || refreshed.Nodes[0].ChildID != childID {
		t.Fatalf("child lease reclaim changed logical assignment identity: %+v", refreshed.Nodes[0])
	}
	replayed, err := work.RetryDelegationNode(ctx, "root", "repair", 4, 1, correction)
	if err != nil || replayed.Nodes[0].Attempt != 2 || replayed.Nodes[0].ChildID != childID {
		t.Fatalf("original retry did not replay after child lease reclaim: plan=%+v err=%v", replayed, err)
	}
}

type delegationRetryReservationBarrierRecords struct {
	*delegationMemoryRecords
	mu       sync.Mutex
	paused   bool
	reserved chan struct{}
	release  chan struct{}
}

type delegationQueuedReconcileBarrierRecords struct {
	*delegationMemoryRecords
	mu       sync.Mutex
	paused   bool
	reserved chan struct{}
	release  chan struct{}
}

type delegationDispatchLookupBarrierRecords struct {
	*delegationMemoryRecords
	mu        sync.Mutex
	blocked   bool
	lookupKey string
	lookupErr error
	entered   chan struct{}
	release   chan struct{}
}

func (s *delegationDispatchLookupBarrierRecords) Get(ctx context.Context, bucket, key string) (records.Document, error) {
	if bucket == "children" && key == s.lookupKey {
		s.mu.Lock()
		pause := !s.blocked
		if pause {
			s.blocked = true
		}
		s.mu.Unlock()
		if pause {
			close(s.entered)
			select {
			case <-s.release:
			case <-ctx.Done():
				return records.Document{}, ctx.Err()
			}
			return records.Document{}, s.lookupErr
		}
	}
	return s.delegationMemoryRecords.Get(ctx, bucket, key)
}

func (s *delegationQueuedReconcileBarrierRecords) waitBarrier(ctx context.Context, bucket, key string, value any) error {
	plan, isPlan := value.(DelegationPlan)
	if bucket == delegationPlanKind && key == "root" && isPlan {
		node, found := delegationNodeByID(plan, "repair")
		if found && node.Attempt == 2 && node.State == "queued" {
			s.mu.Lock()
			pause := !s.paused
			if pause {
				s.paused = true
			}
			s.mu.Unlock()
			if pause {
				close(s.reserved)
				select {
				case <-s.release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
	return nil
}

func (s *delegationQueuedReconcileBarrierRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if err := s.waitBarrier(ctx, bucket, key, value); err != nil {
		return err
	}
	return s.delegationMemoryRecords.CAS(ctx, bucket, key, version, value)
}

func (s *delegationQueuedReconcileBarrierRecords) CASBatch(ctx context.Context, writes []records.CASWrite) error {
	for _, write := range writes {
		if err := s.waitBarrier(ctx, write.Bucket, write.Key, write.Value); err != nil {
			return err
		}
	}
	return s.delegationMemoryRecords.CASBatch(ctx, writes)
}

func (s *delegationRetryReservationBarrierRecords) waitBarrier(ctx context.Context, bucket, key string, value any) error {
	plan, isPlan := value.(DelegationPlan)
	if bucket == delegationPlanKind && key == "root" && isPlan {
		node, found := delegationNodeByID(plan, "repair")
		if found && node.Attempt == 2 && node.State == "queued" {
			s.mu.Lock()
			pause := !s.paused
			if pause {
				s.paused = true
			}
			s.mu.Unlock()
			if pause {
				close(s.reserved)
				select {
				case <-s.release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
	return nil
}

func (s *delegationRetryReservationBarrierRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if err := s.waitBarrier(ctx, bucket, key, value); err != nil {
		return err
	}
	return s.delegationMemoryRecords.CAS(ctx, bucket, key, version, value)
}

func (s *delegationRetryReservationBarrierRecords) CASBatch(ctx context.Context, writes []records.CASWrite) error {
	for _, write := range writes {
		if err := s.waitBarrier(ctx, write.Bucket, write.Key, write.Value); err != nil {
			return err
		}
	}
	return s.delegationMemoryRecords.CASBatch(ctx, writes)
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
