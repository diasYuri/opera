package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

type alternativeLockRecords struct {
	*delegationMemoryRecords
	mu     sync.Mutex
	locked map[string]bool
}

func (s *alternativeLockRecords) TryChildProcessLock(_ context.Context, id string) (func(), bool, error) {
	s.mu.Lock()
	if s.locked == nil {
		s.locked = make(map[string]bool)
	}
	if s.locked[id] {
		s.mu.Unlock()
		return nil, false, nil
	}
	s.locked[id] = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.locked, id)
		s.mu.Unlock()
	}, true, nil
}

func TestAlternativeGroupValidationAndDependencyRelease(t *testing.T) {
	base := DelegationPlan{
		Decision: "delegate",
		Reason:   "search two independent sources for the same evidence",
		Nodes: []DelegationNode{
			{ID: "source-a", TaskID: "find-evidence", Objective: "Search source A", Deliverable: "Verified evidence", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"docs/a"}},
			{ID: "source-b", TaskID: "find-evidence", Objective: "Search source B", Deliverable: "Verified evidence", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"docs/b"}},
			{ID: "integrate", Objective: "Integrate verified evidence", Deliverable: "Integrated result", Owner: "child", DependsOn: []string{"source-b"}, ReadScope: []string{"docs/integration"}},
		},
	}
	if err := ValidateDelegationPlan(base, "/workspace"); err != nil {
		t.Fatalf("valid alternative plan was rejected: %v", err)
	}
	parallel := base
	parallel.Nodes = append([]DelegationNode(nil), base.Nodes...)
	parallel.Nodes[0].ReadScope = []string{"docs"}
	parallel.Nodes[1].ReadScope = []string{"docs"}
	if got := readyDelegationNodes(parallel, 2); len(got) != 2 || got[0] != "source-a" || got[1] != "source-b" {
		t.Fatalf("read-only alternatives did not run concurrently: %v", got)
	}
	base.Nodes[0].State = "accepted"
	if got := readyDelegationNodes(base, 1); len(got) != 1 || got[0] != "integrate" {
		t.Fatalf("accepted alternative did not release dependency: %v", got)
	}
	before := base
	before.Nodes = append([]DelegationNode(nil), base.Nodes...)
	before.Nodes[0].State = "review"
	after := before
	after.Nodes = append([]DelegationNode(nil), before.Nodes...)
	after.Nodes[0].State = "accepted"
	if got := newlyReadyDelegationNodes(before, after, "source-a"); len(got) != 1 || got[0].ID != "integrate" {
		t.Fatalf("alternative acceptance did not validate newly-ready dependency brief: %+v", got)
	}

	tests := []struct {
		name   string
		change func(*DelegationPlan)
	}{
		{"single member", func(plan *DelegationPlan) { plan.Nodes = plan.Nodes[:1] }},
		{"writable member", func(plan *DelegationPlan) { plan.Nodes[0].WriteScope = []string{"docs/a"} }},
		{"empty read scope", func(plan *DelegationPlan) { plan.Nodes[0].ReadScope = nil }},
		{"parent-owned member", func(plan *DelegationPlan) { plan.Nodes[0].Owner = "parent" }},
		{"different task", func(plan *DelegationPlan) { plan.Nodes[1].TaskID = "other-task" }},
		{"different prerequisite", func(plan *DelegationPlan) { plan.Nodes[1].DependsOn = []string{"integrate"} }},
		{"group depends on itself", func(plan *DelegationPlan) { plan.Nodes[0].DependsOn = []string{"source-b"} }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := base
			plan.Nodes = append([]DelegationNode(nil), base.Nodes...)
			plan.Nodes[0].State = "pending"
			test.change(&plan)
			if err := ValidateDelegationPlan(plan, "/workspace"); err == nil {
				t.Fatal("invalid alternative plan was accepted")
			}
		})
	}
}

func TestAbandonedAlternativeOnlyBlocksDependencyWhenWholeGroupIsAbandoned(t *testing.T) {
	node := DelegationNode{ID: "integrate", DependsOn: []string{"source-a"}}
	group := []DelegationNode{
		{ID: "source-a", AlternativeGroup: "sources", State: "abandoned"},
		{ID: "source-b", AlternativeGroup: "sources", State: "pending"},
		node,
	}
	if hasAbandonedDependency(node, group) {
		t.Fatal("one abandoned alternative blocked a group with another candidate")
	}
	group[1].State = "abandoned"
	if !hasAbandonedDependency(node, group) {
		t.Fatal("dependency was not blocked after every alternative was abandoned")
	}
	group[1].State = "accepted"
	if hasAbandonedDependency(node, group) {
		t.Fatal("accepted alternative was reported as abandoned")
	}
}

func TestAlternativeCandidateStopsCompletionWaitWithoutChangingAllRequiredPlans(t *testing.T) {
	plan := DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", Owner: "child", AlternativeGroup: "sources", State: "review", ChildID: "child-a"},
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", State: "running", ChildID: "child-b"},
		{ID: "required", Owner: "child", State: "running", ChildID: "child-required"},
	}}
	if got := delegationWaitTargets(plan); len(got) != 1 || got[0] != "child-required" {
		t.Fatalf("completion wait targets = %v, want only the all-required child", got)
	}
	plan.Nodes[0].AlternativeGroup = ""
	plan.Nodes[1].AlternativeGroup = ""
	plan.Nodes[0].State = "running"
	if got := delegationWaitTargets(plan); len(got) != 3 {
		t.Fatalf("legacy all-required plan waits for %d children, want 3", len(got))
	}
}

func TestDelegationWaitTargetsAllAlternativeCandidatesUntilAnyIsReady(t *testing.T) {
	plan := DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", Owner: "child", AlternativeGroup: "sources", State: "running", ChildID: "child-a"},
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", State: "queued", ChildID: "child-b"},
		{ID: "required", Owner: "child", State: "running", ChildID: "child-required"},
	}}
	got := delegationWaitTargets(plan)
	if strings.Join(got, ",") != "child-a,child-b,child-required" {
		t.Fatalf("wait targets = %v, want every active alternative plus all-required work", got)
	}
}

func TestWaitAnyAlternativeReturnsForFirstCompletedCandidate(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	for _, child := range []Child{
		{ID: "child-slow", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "child-slow", State: "running"}, attempt: 1},
		{ID: "child-fast", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "child-fast", State: "completed"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}
	work.mu.Lock()
	work.jobs["child-slow"] = &childJob{done: make(chan struct{})}
	work.mu.Unlock()

	if err := work.waitAnyChildWithEvents(ctx, "root", []string{"child-slow", "child-fast"}); err != nil {
		t.Fatalf("wait for first alternative completion: %v", err)
	}
}

func TestAlternativeSearchReadOperationsCanSupportDeliveryEvidence(t *testing.T) {
	operation := func(tool, id string) agent.OperationRecord {
		return agent.OperationRecord{
			RunID:          "child",
			ToolCallID:     id,
			IdempotencyKey: "operation-" + id,
			ToolName:       tool,
			State:          agent.OperationCompleted,
			Response:       &tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "evidence"}}},
		}
	}
	operations := []agent.OperationRecord{
		operation("web_search", "web-search-call"),
		operation("memory.search", "memory-search-call"),
		operation("task_list", "task-list-call"),
		operation("email_send", "email-send-call"),
	}
	observed := workObservations("child", operations)
	if len(observed) != 3 {
		t.Fatalf("observations = %+v, want successful read-only operations only", observed)
	}
	seen := make(map[string]bool, len(observed))
	for _, observation := range observed {
		seen[observation.Operation] = true
	}
	for _, id := range []string{"operation-web-search-call", "operation-memory-search-call", "operation-task-list-call"} {
		if !seen[id] {
			t.Errorf("read-only operation %q cannot support delivery evidence", id)
		}
	}
	if seen["operation-email-send-call"] {
		t.Fatal("external mutation unexpectedly supports read-only delivery evidence")
	}
}

func TestCompletionRequestsReviewOfFirstAlternativeBeforeWaitingForSiblings(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}}
	plan := DelegationPlan{ParentID: "root", Revision: 2, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", Owner: "child", AlternativeGroup: "sources", State: "review", ChildID: "child-a", Attempt: 1},
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", State: "running", ChildID: "child-b", Attempt: 1},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	for _, child := range []Child{
		{ID: "child-a", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "child-a", State: "completed"}, attempt: 1},
		{ID: "child-b", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "child-b", State: "running"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}

	a := agent.New(nil, nil)
	decision, err := work.beforeDelegationComplete(ctx, a, "root")
	if err != nil || decision != agent.CompletionContinue {
		t.Fatalf("completion decision=%v err=%v, want a review prompt without waiting for sibling", decision, err)
	}
	steering := a.Snapshot().PendingSteering
	if len(steering) == 0 || len(steering[len(steering)-1].Content) != 1 {
		t.Fatalf("completion did not steer the parent to review the candidate: %+v", steering)
	}
	text := steering[len(steering)-1].Content[0].Text
	if !strings.Contains(text, "first delivery whose evidence verifies") || !strings.Contains(text, "sources") {
		t.Fatalf("alternative review guidance was not explicit: %q", text)
	}
}

func TestAlternativeGroupRejectsPartialDeliveryAsWinner(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.MaxConcurrent = 0
	work.Service = &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}}
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", Owner: "child", AlternativeGroup: "sources", State: "review", ChildID: "child-a", Attempt: 1},
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", State: "pending", Attempt: 1},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child := Child{ID: "child-a", ParentID: "root", Status: ChildCompleted, DeliveryState: "partial", Outcome: Result{ID: "child-a", State: "partial", Text: "partial evidence"}, attempt: 1}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "source-a", "accept", "Only partial evidence was verified", 1); err == nil {
		t.Fatal("partial delivery satisfied an alternative group")
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil || current.Nodes[0].State != "review" {
		t.Fatalf("rejected partial candidate mutated the plan: %+v err=%v", current, err)
	}
}

func TestAlternativeBriefRequestsEvidenceWithoutMutatingWorkState(t *testing.T) {
	node := DelegationNode{ID: "source-a", Owner: "child", AlternativeGroup: "sources", Objective: "Search source A", Deliverable: "Verified evidence", ReadScope: []string{"src"}, DeliveryContractVersion: observedDeliveryVersion}
	plan := DelegationPlan{ParentID: "root", Decision: "delegate", Reason: "find one verified source", Nodes: []DelegationNode{
		node,
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", Objective: "Search source B", Deliverable: "Verified evidence", ReadScope: []string{"docs"}, DeliveryContractVersion: observedDeliveryVersion},
	}}
	brief, err := delegationBrief(plan, node)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(brief, "call task_criteria") || !strings.Contains(brief, "successful read operation ID") || !strings.Contains(brief, "Alternative search") {
		t.Fatalf("alternative brief advertises a state-changing observation or omits the search contract: %q", brief)
	}
}

func TestAlternativeGroupEnforcesReadOnlyAtToolBoundary(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace, Store: &supervisorExecutionStore{}}
	guard := &Guard{Work: work, Workspace: workspace}
	plan := DelegationPlan{ParentID: "root", Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"src"}, ChildID: "child-a", State: "running"},
		{ID: "source-b", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"src"}, ChildID: "child-b", State: "running"},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	child := Child{ID: "child-a", ParentID: "root", Status: ChildRunning, attempt: 1, owner: "child-owner"}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.activeClaims = map[string]Child{child.ID: child}

	advertised := []ai.Tool{{Name: "read_file"}, {Name: "web_search"}, {Name: "write_file"}, {Name: "task_criteria"}, {Name: "email_send"}, {Name: "external_publish"}, {Name: "subagent_post"}}
	filtered := guard.FilterToolsContext(ctx, child.ID, advertised)
	var names []string
	for _, tool := range filtered {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "read_file,web_search" {
		t.Fatalf("alternative search advertised tools %v, want only read-only search tools", names)
	}

	for _, name := range []string{"write_file", "task_criteria", "email_send", "external_publish", "subagent_post"} {
		called := false
		arguments := json.RawMessage(`{"path":"src/result.go","content":"changed"}`)
		_, err := guard.Middleware(ctx, tools.ToolRequest{ID: "call-" + name, RunID: child.ID, Name: name, Arguments: arguments}, tools.ToolDescriptor{Name: name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			called = true
			return tools.ToolResponse{}, nil
		})
		if err == nil || called {
			t.Errorf("alternative search tool %q reached execution: called=%v err=%v", name, called, err)
		}
	}
	called := false
	_, err := guard.Middleware(ctx, tools.ToolRequest{ID: "read-call", RunID: child.ID, Name: "read_file", Arguments: json.RawMessage(`{"path":"src/result.go"}`)}, tools.ToolDescriptor{Name: "read_file"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err != nil || !called {
		t.Fatalf("scoped read tool was blocked: called=%v err=%v", called, err)
	}
	plan.Nodes[0].ReadScope = nil
	plan.Nodes[1].ReadScope = nil
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	filtered = guard.FilterToolsContext(ctx, child.ID, advertised)
	names = names[:0]
	for _, tool := range filtered {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "web_search" {
		t.Fatalf("empty-scope alternative advertised workspace reads: %v", names)
	}
	called = false
	_, err = guard.Middleware(ctx, tools.ToolRequest{ID: "unscoped-read", RunID: child.ID, Name: "read_file", Arguments: json.RawMessage(`{"path":"src/result.go"}`)}, tools.ToolDescriptor{Name: "read_file"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called {
		t.Fatalf("empty ReadScope was treated as unrestricted: called=%v err=%v", called, err)
	}
}

func TestAlternativeAcceptanceCancelsThenSafelyReconcilesSibling(t *testing.T) {
	ctx := context.Background()
	base := newDelegationMemoryRecords()
	store := &alternativeLockRecords{delegationMemoryRecords: base}
	serviceStore := &supervisorExecutionStore{}
	work := NewWork(store, 2, 1)
	work.MaxConcurrent = 0
	work.Service = &Service{Workspace: t.TempDir(), Store: serviceStore}
	plan := DelegationPlan{ParentID: "root", RootID: "root", Workspace: work.Service.Workspace, Revision: 3, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "source-a", TaskID: "find-evidence", Owner: "child", AlternativeGroup: "sources", State: "review", ChildID: "winner", Attempt: 1},
		{ID: "source-b", TaskID: "find-evidence", Owner: "child", AlternativeGroup: "sources", State: "running", ChildID: "loser", Attempt: 1},
		{ID: "integrate", Owner: "child", State: "pending", DependsOn: []string{"source-b"}, ReadScope: []string{"docs/integration"}},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	for _, child := range []Child{
		{ID: "winner", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "winner", State: "completed", Text: "verified evidence"}, attempt: 1},
		{ID: "loser", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "loser", State: "running"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}

	updated, err := work.ReviewDelegationNode(ctx, "root", "source-a", "accept", "Verified source A", 1)
	if err != nil {
		t.Fatal(err)
	}
	loser, _ := delegationNodeByID(updated, "source-b")
	if loser.State != "superseded" || loser.SupersededBy != "source-a" {
		t.Fatalf("losing alternative was not reconciled to its winner: %+v", loser)
	}
	canceled, err := work.child(ctx, "loser")
	if err != nil || canceled.Status != ChildCanceled || !canceled.ExplicitCancel {
		t.Fatalf("losing child was not durably canceled: %+v err=%v", canceled, err)
	}
	if got := readyDelegationNodes(updated, 1); len(got) != 1 || got[0] != "integrate" {
		t.Fatalf("accepted alternative did not release dependent work: %v", got)
	}
	supervision, err := work.Supervision(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	seenSuperseded := false
	for _, assignment := range supervision.Assignments {
		if assignment.NodeID != "source-b" {
			continue
		}
		seenSuperseded = assignment.State == "superseded" && assignment.SupersededBy == "source-a" && assignment.AlternativeGroup == "sources" && assignment.NextAction == "continue_dependent_work"
		if !seenSuperseded {
			t.Fatalf("alternative resolution was not visible in supervision: %+v", assignment)
		}
	}
	if !seenSuperseded {
		t.Fatalf("supervision omitted the superseded alternative: %+v", supervision.Assignments)
	}
}

func TestAlternativeReconciliationWaitsForUncertainEffects(t *testing.T) {
	ctx := context.Background()
	base := newDelegationMemoryRecords()
	store := &alternativeLockRecords{delegationMemoryRecords: base}
	serviceStore := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: "loser", IdempotencyKey: "external-effect", State: agent.OperationPending}}}
	work := NewWork(store, 2, 1)
	work.MaxConcurrent = 0
	work.Service = &Service{Workspace: t.TempDir(), Store: serviceStore}
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "winner-node", Owner: "child", AlternativeGroup: "sources", State: "accepted", ChildID: "winner", Attempt: 1, Evidence: "verified"},
		{ID: "loser-node", Owner: "child", AlternativeGroup: "sources", State: "running", ChildID: "loser", Attempt: 1},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	for _, child := range []Child{
		{ID: "winner", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "winner", State: "completed"}, attempt: 1},
		{ID: "loser", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "loser", State: "running"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := work.ScheduleDelegationPlan(ctx, "root"); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("uncertain loser effect did not block reconciliation: %v", err)
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	loser, _ := delegationNodeByID(current, "loser-node")
	if loser.State == "superseded" {
		t.Fatal("uncertain alternative was marked superseded before effect reconciliation")
	}

	serviceStore.operations[0].State = agent.OperationCompleted
	updated, err := work.ScheduleDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	loser, _ = delegationNodeByID(updated, "loser-node")
	if loser.State != "superseded" || loser.SupersededBy != "winner-node" {
		t.Fatalf("reconciled alternative was not completed: %+v", loser)
	}
}

func TestAlternativeCancellationDoesNotTouchChildWithoutProcessLock(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.MaxConcurrent = 0
	work.Service = &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}}
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "winner-node", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"src"}, State: "accepted", ChildID: "winner", Attempt: 1, Evidence: "verified"},
		{ID: "loser-node", Owner: "child", AlternativeGroup: "sources", ReadScope: []string{"src"}, State: "running", ChildID: "loser", Attempt: 1},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	for _, child := range []Child{
		{ID: "winner", ParentID: "root", Status: ChildCompleted, Outcome: Result{ID: "winner", State: "completed"}, attempt: 1},
		{ID: "loser", ParentID: "root", Status: ChildRunning, Outcome: Result{ID: "loser", State: "running"}, attempt: 1},
	} {
		if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := work.ScheduleDelegationPlan(ctx, "root"); err == nil || !strings.Contains(err.Error(), "process-lock-capable") {
		t.Fatalf("unowned running child was canceled without process ownership proof: %v", err)
	}
	loser, err := work.child(ctx, "loser")
	if err != nil || loser.Status != ChildRunning {
		t.Fatalf("child without lock was mutated: %+v err=%v", loser, err)
	}
}
