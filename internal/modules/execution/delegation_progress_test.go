package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if len(response.Content) != 2 || !strings.Contains(response.Content[1].Text, "threshold 2") || !strings.Contains(response.Content[1].Text, "Preferred action: inspect_current_supervision_and_change_strategy") {
		t.Fatalf("persisted no-progress actions missing from subagent_list: %+v", response.Content)
	}
	var details struct {
		Children   []Child              `json:"children"`
		NoProgress NoProgressDiagnostic `json:"no_progress"`
	}
	if err := json.Unmarshal(response.Details, &details); err != nil {
		t.Fatal(err)
	}
	if details.NoProgress.Count != 2 || details.NoProgress.Threshold != 2 || details.NoProgress.NextAction != "inspect_current_supervision_and_change_strategy" {
		t.Fatalf("subagent_list structured diagnostic = %+v", details.NoProgress)
	}
}

func TestSupervisionAndSubagentListShareNoProgressRecoveryActions(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	plan := DelegationPlan{
		Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 2, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "integration", Owner: "parent", State: "running", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := work.recordDelegationNoProgress(ctx, "root", "repeated_error", "same error", 2, "change_strategy_or_continue_useful_work"); err != nil {
			t.Fatal(err)
		}
	}
	canonical, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if canonical.NoProgress == nil || strings.Join(canonical.NoProgress.AvailableActions, ",") != "change_strategy_or_continue_useful_work,inspect_current_supervision,continue_useful_work,change_strategy,continue_parent_work" {
		t.Fatalf("canonical no-progress recovery actions = %+v", canonical.NoProgress)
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
	var listed SupervisionSnapshot
	for _, block := range response.Content {
		var candidate SupervisionSnapshot
		if json.Unmarshal([]byte(block.Text), &candidate) == nil && candidate.Plan != nil {
			listed = candidate
		}
	}
	if listed.NoProgress == nil || strings.Join(listed.NoProgress.AvailableActions, ",") != strings.Join(canonical.NoProgress.AvailableActions, ",") {
		t.Fatalf("subagent_list no-progress projection diverged from canonical supervision: %+v", listed.NoProgress)
	}
	var details struct {
		NoProgress NoProgressDiagnostic `json:"no_progress"`
	}
	if err := json.Unmarshal(response.Details, &details); err != nil {
		t.Fatal(err)
	}
	if strings.Join(details.NoProgress.AvailableActions, ",") != strings.Join(canonical.NoProgress.AvailableActions, ",") {
		t.Fatalf("subagent_list details recovery actions diverged from canonical supervision: %+v", details.NoProgress)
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
	serviceStore.operations = []agent.OperationRecord{{ToolCallID: "write-1", ToolName: "write_file", State: agent.OperationCompleted}}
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

func TestFailedParentOperationDoesNotHidePublishedDiagnosticOrBreakPlanStreak(t *testing.T) {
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
	for i := 0; i < 3; i++ {
		if _, err := registry.Handle(ctx, request); err != nil {
			t.Fatalf("plan attempt %d: %v", i+1, err)
		}
	}
	serviceStore.operations = []agent.OperationRecord{{ToolCallID: "failed-write", ToolName: "write_file", State: agent.OperationFailed}}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Count != 3 {
		t.Fatalf("failed parent operation hid published diagnostic: %+v", snapshot.NoProgress)
	}
	if _, err := registry.Handle(ctx, request); err != nil {
		t.Fatal(err)
	}
	snapshot, err = work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Count != 4 {
		t.Fatalf("failed parent operation broke equivalent-plan streak: %+v", snapshot.NoProgress)
	}
}

func TestEquivalentPlansCollapseEquivalentScopePaths(t *testing.T) {
	ctx := context.Background()
	work := NewWork(newDelegationMemoryRecords(), 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	for i, scope := range []string{"internal", "./internal", "internal/"} {
		arguments, err := json.Marshal(map[string]any{
			"decision": "delegate", "reason": "same graph",
			"nodes": []map[string]any{{
				"id": "inspect", "objective": "Inspect", "deliverable": "Findings", "owner": "parent", "read_scope": []string{scope},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_plan", Arguments: arguments}); err != nil {
			t.Fatalf("plan attempt %d: %v", i+1, err)
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_replanning" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("equivalent scope spellings did not share a replan signature: %+v", snapshot.NoProgress)
	}
}

func TestSubagentListDoesNotAdvanceEquivalentPlanProgressMark(t *testing.T) {
	ctx := context.Background()
	store := &supervisorExecutionStore{}
	work := NewWork(newDelegationMemoryRecords(), 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}, Store: store}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	plan := tools.ToolRequest{RunID: "root", Name: "subagent_plan", Arguments: json.RawMessage(`{"decision":"local","reason":"same choice"}`)}
	list := tools.ToolRequest{RunID: "root", Name: "subagent_list", Arguments: json.RawMessage(`{}`)}
	for i := 0; i < 3; i++ {
		if _, err := registry.Handle(ctx, plan); err != nil {
			t.Fatalf("plan attempt %d: %v", i+1, err)
		}
		if i < 2 {
			if _, err := registry.Handle(ctx, list); err != nil {
				t.Fatalf("list attempt %d: %v", i+1, err)
			}
			store.operations = append(store.operations, agent.OperationRecord{
				ToolCallID: fmt.Sprintf("list-%d", i+1), ToolName: "subagent_list", State: agent.OperationCompleted,
			})
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_replanning" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("inspection calls broke equivalent-plan sequence: %+v", snapshot.NoProgress)
	}
}

func TestVerifiedCheckpointAdvancementSuppressesStoredDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	child := Child{ID: "sibling", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "sibling", State: "running", Checkpoint: 4}}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	mark := work.delegationProgressMark(ctx, "root")
	for range 2 {
		if _, err := work.recordDelegationNoProgress(ctx, "root", "repeated_error", "same error", 2, "inspect_current_supervision_and_change_strategy", mark); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := store.Get(ctx, delegationProgressBucket, "root")
	if err != nil {
		t.Fatal(err)
	}
	child.Outcome.Checkpoint = 5
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress != nil {
		t.Fatalf("verified checkpoint advancement left a stale diagnostic visible: %+v", snapshot.NoProgress)
	}
	unchanged, err := store.Get(ctx, delegationProgressBucket, "root")
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Version != stored.Version || string(unchanged.Data) != string(stored.Data) {
		t.Fatalf("read-only supervision mutated persisted diagnostic state: before=%+v after=%+v", stored, unchanged)
	}
}

func TestMalformedProgressDiagnosticDoesNotBlockSupervisionOrSettledWait(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	child := Child{ID: "settled-child", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "settled-child", State: "completed", Text: "settled result"}}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationProgressBucket, "root", map[string]any{"count": "invalid"}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatalf("malformed diagnostic blocked supervision: %v", err)
	}
	if len(snapshot.Assignments) != 1 || snapshot.Assignments[0].RunID != child.ID {
		t.Fatalf("supervision did not return settled child assignment: %+v", snapshot.Assignments)
	}
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_wait", Arguments: json.RawMessage(`{"id":"settled-child"}`)})
	if err != nil {
		t.Fatalf("malformed diagnostic blocked settled-child read: %v", err)
	}
	if !strings.Contains(string(response.Details), "settled result") {
		t.Fatalf("settled child result was not returned: %s", response.Details)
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

func TestStaleReviewsForDifferentNodesDoNotShareRepetitionCount(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{
		Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 3, Decision: "delegate",
		Nodes: []DelegationNode{
			{ID: "repair-a", Owner: "child", State: "review", Attempt: 2, DeliveryState: "ready_for_review"},
			{ID: "repair-b", Owner: "child", State: "review", Attempt: 2, DeliveryState: "ready_for_review"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	for _, nodeID := range []string{"repair-a", "repair-b"} {
		arguments, err := json.Marshal(map[string]any{"node_id": nodeID, "attempt": 1, "decision": "reject", "evidence": "same stale attempt"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_review", Arguments: arguments}); err == nil {
			t.Fatalf("stale attempt for %s was reviewed", nodeID)
		} else if !strings.Contains(err.Error(), nodeID) {
			t.Fatalf("stale review error omitted node ID %q: %v", nodeID, err)
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress != nil {
		t.Fatalf("stale reviews for distinct nodes were conflated: %+v", snapshot.NoProgress)
	}
}

func TestRepeatedArchivedRejectionReplayProducesDiagnostic(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Guard: &Guard{}}
	work.Service.Guard.SetDelegationMode("root", delegationPlanned)
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{
		Workspace: work.Service.Workspace, RootID: "root", ParentID: "root", Revision: 3, Decision: "delegate",
		RejectedHistory: []DelegationNode{{ID: "old-review", Owner: "child", State: "rejected", Attempt: 1, Rejected: "missing evidence", SupersededBy: "current-review"}},
		Nodes:           []DelegationNode{{ID: "current-review", Owner: "child", State: "review", Attempt: 2, DeliveryState: "ready_for_review"}},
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
		Arguments: json.RawMessage(`{"node_id":"old-review","attempt":1,"decision":"reject","evidence":"missing evidence"}`),
	}
	for i := 0; i < 3; i++ {
		if _, err := registry.Handle(ctx, request); err != nil {
			t.Fatalf("archived rejection replay %d: %v", i+1, err)
		}
	}
	snapshot, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_review" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("archived rejection replay diagnostic = %+v", snapshot.NoProgress)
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
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled child wait returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child wait did not cancel")
	}
}

func TestSecondInvalidDeliveryPrefersTakeover(t *testing.T) {
	node := DelegationNode{
		ID: "repair", Owner: "child", State: "blocked", DeliveryContractVersion: 1, ChildID: "missing-current-child", Attempt: 3,
		History: []DelegationAttempt{
			{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
			{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
		},
	}
	assignment := projectDelegationAssignment(node, Child{}, false, true, false, time.Now().UTC())
	if assignment.State != "blocked" || assignment.Reason != "repeated_invalid_delivery" || assignment.NextAction != "takeover_preferred_or_change_retry_strategy" {
		t.Fatalf("repeated invalid delivery projection = %+v", assignment)
	}
}

func TestRepeatedInvalidDeliveryDoesNotOverrideMandatoryRecovery(t *testing.T) {
	for _, test := range []struct {
		name  string
		child Child
		want  string
	}{
		{
			name:  "pending approval",
			child: Child{Status: ChildWaitingApproval, Outcome: Result{State: "awaiting_approval"}},
			want:  "resolve_child_approval",
		},
		{
			name:  "uncertain effect",
			child: Child{Status: ChildFailed, Outcome: Result{State: "in_doubt"}},
			want:  "reconcile_uncertain_effect",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := DelegationNode{
				ID: "repair", Owner: "child", State: "review", DeliveryState: "invalid", DeliveryContractVersion: 1, ChildID: "child", Attempt: 2,
				History: []DelegationAttempt{
					{Attempt: 1, Owner: "child", State: "rejected", DeliveryState: "invalid"},
					{Attempt: 2, Owner: "child", State: "rejected", DeliveryState: "invalid"},
				},
			}
			assignment := projectDelegationAssignment(node, test.child, true, true, false, time.Now().UTC())
			if assignment.NextAction != test.want {
				t.Fatalf("mandatory recovery action = %q, want %q", assignment.NextAction, test.want)
			}
		})
	}
}
