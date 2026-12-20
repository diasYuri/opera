package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

func TestRepeatedDelegationToolErrorProducesRecoverableSupervisionDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	if err := store.Put(ctx, "children", "sibling", Child{ID: "sibling", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "sibling", State: "running"}}); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	request := tools.ToolRequest{
		RunID: "root", Name: "subagent_plan",
		Arguments: json.RawMessage(`{"decision":"delegate","reason":"same invalid graph","nodes":[{"id":"a","objective":"A","deliverable":"A","owner":"child","depends_on":["b"]},{"id":"b","objective":"B","deliverable":"B","owner":"child","depends_on":["a"]}]}`),
	}
	for i := 0; i < 2; i++ {
		_, err := registry.Handle(ctx, request)
		if err == nil {
			t.Fatal("invalid graph was accepted")
		}
		if i == 1 && !strings.Contains(err.Error(), "monitor_child") {
			t.Fatalf("recovery response omitted the useful sibling action: %v", err)
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "repeated_error" || snapshot.NoProgress.Count != 2 || snapshot.NoProgress.NextAction != "inspect_current_supervision_and_change_strategy" {
		t.Fatalf("repeated error diagnostic = %+v", snapshot.NoProgress)
	}
	if snapshot.Plan != nil {
		t.Fatalf("rejected plans changed supervision state: %+v", snapshot.Plan)
	}
}

func TestSubagentListReplaysPersistedProgressRecoveryActions(t *testing.T) {
	ctx := context.Background()
	work := NewWork(newDelegationMemoryRecords(), 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	for range 2 {
		if _, err := work.recordDelegationNoProgress(ctx, "root", "repeated_error", "same error", 2, "inspect_current_supervision_and_change_strategy"); err != nil {
			t.Fatal(err)
		}
	}
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_list", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Content) != 2 || !strings.Contains(response.Content[1].Text, "change_strategy") {
		t.Fatalf("persisted no-progress actions missing from subagent_list: %+v", response.Content)
	}
}

func TestThreeRepeatedReviewsWithoutAdvancementProduceDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{
		Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 3, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "review", Owner: "parent", State: "accepted", Attempt: 1, Evidence: "checked"}},
	}); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	request := tools.ToolRequest{
		RunID: "root", Name: "subagent_review",
		Arguments: json.RawMessage(`{"node_id":"review","attempt":1,"decision":"accept","evidence":"checked"}`),
	}
	for i := 0; i < 3; i++ {
		if _, err := registry.Handle(ctx, request); err != nil {
			t.Fatalf("idempotent review %d: %v", i+1, err)
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_review" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("equivalent review diagnostic = %+v", snapshot.NoProgress)
	}
}

func TestEquivalentDelegationReplansRequireThreeAttemptsAndPersistDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	request := tools.ToolRequest{
		RunID: "root", Name: "subagent_plan",
		Arguments: json.RawMessage(`{"decision":"delegate","reason":"same graph","nodes":[{"id":"review","objective":"Review the change","deliverable":"Findings","owner":"parent"}]}`),
	}
	for i := 0; i < 3; i++ {
		if _, err := registry.Handle(ctx, request); err != nil {
			t.Fatalf("plan attempt %d: %v", i+1, err)
		}
		snapshot, err := work.Supervision(ctx, "root")
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 && snapshot.NoProgress != nil {
			t.Fatalf("diagnostic appeared before third equivalent plan: %+v", snapshot.NoProgress)
		}
	}
	restarted := NewWork(store, 2, 1)
	snapshot, err := restarted.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_replanning" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("persisted replan diagnostic = %+v", snapshot.NoProgress)
	}
	if snapshot.NoProgress.NextAction != "change_strategy_or_continue_useful_work" {
		t.Fatalf("replan next action = %q", snapshot.NoProgress.NextAction)
	}
}

func TestVerifiedParentOperationBreaksEquivalentReplanSequence(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	serviceStore := &supervisorExecutionStore{}
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}, Store: serviceStore}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	request := tools.ToolRequest{
		RunID: "root", Name: "subagent_plan",
		Arguments: json.RawMessage(`{"decision":"local","reason":"same plan"}`),
	}
	for i := 0; i < 2; i++ {
		if _, err := registry.Handle(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	serviceStore.operations = []agent.OperationRecord{{ToolCallID: "read-1", ToolName: "read_file", State: "succeeded"}}
	if _, err := registry.Handle(ctx, request); err != nil {
		t.Fatal(err)
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress != nil {
		t.Fatalf("verified parent operation did not reset no-progress count: %+v", snapshot.NoProgress)
	}
}

func TestProgressDiagnosticFailureDoesNotHideCommittedPlan(t *testing.T) {
	ctx := context.Background()
	store := &progressCASFailureRecords{delegationMemoryRecords: newDelegationMemoryRecords(), err: errors.New("progress store unavailable")}
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{
		RunID: "root", Name: "subagent_plan",
		Arguments: json.RawMessage(`{"decision":"local","reason":"small task"}`),
	})
	if err != nil {
		t.Fatalf("diagnostic failure replaced the successful plan result: %v", err)
	}
	var plan DelegationPlan
	if err := json.Unmarshal(response.Details, &plan); err != nil || plan.Decision != "local" {
		t.Fatalf("committed plan was not returned: %+v err=%v", plan, err)
	}
	if len(response.Content) != 2 || !strings.Contains(response.Content[1].Text, "could not be persisted") {
		t.Fatalf("diagnostic persistence warning missing: %+v", response.Content)
	}
}

type progressCASFailureRecords struct {
	*delegationMemoryRecords
	err error
}

func (s *progressCASFailureRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if bucket == delegationProgressBucket {
		return s.err
	}
	return s.delegationMemoryRecords.CAS(ctx, bucket, key, version, value)
}

func TestEquivalentReplanningDoesNotFlagPendingApproval(t *testing.T) {
	for _, test := range []struct {
		name   string
		status ChildStatus
		state  string
	}{
		{name: "pending approval", status: ChildWaitingApproval, state: "awaiting_approval"},
		{name: "active child with progress", status: ChildRunning, state: "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := newDelegationMemoryRecords()
			work := NewWork(store, 2, 1)
			work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
			work.Service.Guard.SetDelegationMode("root", delegationPlanned)
			child := Child{ID: "child", ParentID: "root", Status: test.status, Outcome: Result{ID: "child", State: test.state, ExitCode: 3}}
			if err := store.Put(ctx, "children", child.ID, child); err != nil {
				t.Fatal(err)
			}
			if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{
				Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 1, Decision: "delegate",
				Nodes: []DelegationNode{{ID: "review", Owner: "child", Objective: "Review", Deliverable: "Findings", State: "blocked_approval", ChildID: child.ID, Attempt: 1}},
			}); err != nil {
				t.Fatal(err)
			}
			registry := tools.NewRegistry()
			if err := work.registerDelegationTools(registry); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = registry.Close(ctx) }()
			request := tools.ToolRequest{
				RunID: "root", Name: "subagent_plan",
				Arguments: json.RawMessage(`{"decision":"delegate","reason":"same graph","nodes":[{"id":"review","objective":"Review","deliverable":"Findings","owner":"child"}]}`),
			}
			for i := 0; i < 3; i++ {
				if _, err := registry.Handle(ctx, request); err != nil {
					t.Fatalf("plan attempt %d: %v", i+1, err)
				}
			}
			snapshot, err := work.Supervision(ctx, "root")
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.NoProgress != nil {
				t.Fatalf("%s was classified as no progress: %+v", test.name, snapshot.NoProgress)
			}
		})
	}
}

func TestRepeatedStaleReviewProducesCurrentRecoveryDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{
		Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 3, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "repair", Owner: "child", State: "review", Attempt: 2, DeliveryState: "ready_for_review"}},
	}); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	request := tools.ToolRequest{
		RunID: "root", Name: "subagent_review",
		Arguments: json.RawMessage(`{"node_id":"repair","attempt":1,"decision":"reject","evidence":"same stale attempt"}`),
	}
	for i := 0; i < 2; i++ {
		if _, err := registry.Handle(ctx, request); err == nil {
			t.Fatal("stale attempt was reviewed")
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "stale_review_attempt" || snapshot.NoProgress.Count != 2 || snapshot.NoProgress.NextAction != "inspect_current_attempt_and_choose_recovery" {
		t.Fatalf("stale review diagnostic = %+v", snapshot.NoProgress)
	}
}

func TestSubagentWaitYieldsCapacityAndCancelsOnParentContext(t *testing.T) {
	store := newDelegationMemoryRecords()
	child := Child{ID: "child", ParentID: "root", Status: ChildRunning}
	if err := store.Put(context.Background(), "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.slots <- struct{}{}
	childDone := make(chan struct{})
	work.jobs[child.ID] = &childJob{done: childDone}
	yielded := make(chan struct{})
	work.jobs["root"] = &childJob{release: func() {
		<-work.slots
		close(yielded)
	}}
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(context.Background()) }()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_wait", Arguments: json.RawMessage(`{"id":"child"}`)})
		result <- err
	}()
	select {
	case <-yielded:
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not yield its worker slot before waiting")
	}
	select {
	case work.slots <- struct{}{}:
	default:
		t.Fatal("a sibling could not acquire capacity while the parent waited")
	}
	<-work.slots
	cancel()
	select {
	case err := <-result:
		if err != context.Canceled {
			t.Fatalf("canceled child wait returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child wait did not cancel")
	}
}

func TestSecondInvalidDeliveryPrefersTakeover(t *testing.T) {
	node := DelegationNode{
		ID: "repair", Owner: "child", State: "review", DeliveryContractVersion: 1, ChildID: "missing-current-child", Attempt: 2,
		History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"}},
	}
	assignment := projectDelegationAssignment(node, Child{}, false, true, false, time.Now().UTC())
	if assignment.DeliveryState != "invalid" || assignment.Reason != "repeated_invalid_delivery" || assignment.NextAction != "takeover_preferred_or_change_retry_strategy" {
		t.Fatalf("second invalid delivery projection = %+v", assignment)
	}
}
