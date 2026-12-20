package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestDelegationPlanRunsIndependentNodesReviewsBeforeDependentAndKeepsParentProductive(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["agents.max_concurrent"] = config.Value{Value: 2, Source: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	script := &delegationScript{
		childrenEntered:  make(chan struct{}),
		parentProductive: make(chan struct{}),
		releaseChildren:  make(chan struct{}),
		childIDs:         make(map[string]string),
		startedNodes:     make(map[string]bool),
	}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return scriptProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	type result struct {
		value execmod.Result
		err   error
	}
	completed := make(chan result, 1)
	go func() {
		value, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "coordinate parallel investigation"}, nil)
		completed <- result{value: value, err: runErr}
	}()

	select {
	case <-script.childrenEntered:
	case outcome := <-completed:
		t.Fatalf("parent ended before independent children entered: %+v, %v; tool results: %s", outcome.value, outcome.err, runToolErrors(ctx, runtime, outcome.value.ID))
	case <-ctx.Done():
		t.Fatal("independent child assignments did not enter the provider together")
	}
	select {
	case <-script.parentProductive:
	case outcome := <-completed:
		t.Fatalf("parent ended before doing useful work: %+v, %v", outcome.value, outcome.err)
	case <-ctx.Done():
		t.Fatal("parent did not perform useful work while children were blocked")
	}
	script.mu.Lock()
	maxConcurrent := script.maxConcurrent
	childIDs := map[string]string{"a": script.childIDs["a"], "b": script.childIDs["b"]}
	script.mu.Unlock()
	if maxConcurrent < 2 {
		t.Fatalf("maximum concurrent child provider calls = %d, want at least 2", maxConcurrent)
	}
	if childIDs["a"] == "" || childIDs["b"] == "" || childIDs["a"] == childIDs["b"] {
		t.Fatalf("independent child IDs = %#v", childIDs)
	}
	if script.nodeStarted("c") {
		t.Fatal("dependent node C started before A and B were reviewed")
	}
	close(script.releaseChildren)

	select {
	case outcome := <-completed:
		if outcome.err != nil || outcome.value.ExitCode != 0 {
			t.Fatalf("delegated run = %+v, %v", outcome.value, outcome.err)
		}
		children, err := runtime.Service.Work.Children(ctx, outcome.value.ID)
		if err != nil || len(children) != 3 {
			t.Fatalf("settled children = %#v, %v", children, err)
		}
		plan, err := runtime.Service.Work.GetDelegationPlan(ctx, outcome.value.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b", "c"} {
			node, ok := findDelegationNode(plan, id)
			if !ok || node.State != "accepted" || node.Evidence == "" {
				t.Fatalf("node %q was not accepted with evidence: %+v", id, node)
			}
		}
		if !script.nodeStarted("c") {
			t.Fatal("dependent node C never started after A and B were accepted")
		}
	case <-ctx.Done():
		t.Fatal("delegation workflow deadlocked with two slots", ctx.Err())
	}
}

func TestDelegationPlanDrainsDependenciesWithOneWorkerSlot(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["agents.max_concurrent"] = config.Value{Value: 1, Source: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := &singleSlotScript{}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return singleSlotProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "plan dependent assignments"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("one-slot delegated run = %+v, %v", result, err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		node, ok := findDelegationNode(plan, id)
		if !ok || node.State != "accepted" {
			t.Fatalf("one-slot node %q did not settle: %+v", id, node)
		}
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 3 {
		t.Fatalf("one-slot children = %#v, %v", children, err)
	}
	script.mu.Lock()
	started := strings.Join(script.started, ",")
	script.mu.Unlock()
	if started != "a,b,c" {
		t.Fatalf("assignment start order = %q, want a,b,c", started)
	}
}

func TestDelegationProviderCanChooseLocalForTrivialWork(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	provider := &planDecisionProvider{FakeProvider: providertest.NewFakeProvider(), planArguments: `{"decision":"local","reason":"the requested change is small and self-contained"}`}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "answer one small question"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("local delegation decision run = %+v, %v", result, err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil || plan.Decision != "local" || len(plan.Nodes) != 0 {
		t.Fatalf("trivial work plan = %+v, %v", plan, err)
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 0 {
		t.Fatalf("local decision launched children: %#v, %v", children, err)
	}
}

func TestDelegationProviderCycleIsRejectedWithoutPartialChildren(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	provider := &planDecisionProvider{FakeProvider: providertest.NewFakeProvider(), planArguments: `{"decision":"delegate","reason":"cyclic experiment","nodes":[{"id":"a","objective":"Inspect A","deliverable":"Report A","owner":"child","depends_on":["b"]},{"id":"b","objective":"Inspect B","deliverable":"Report B","owner":"child","depends_on":["a"]}]}`}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "attempt a cyclic delegation plan"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("cycle-recovery run = %+v, %v", result, err)
	}
	snapshot, err := runtime.Service.Store.Load(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	var planRejected bool
	for _, message := range snapshot.Agent.Transcript {
		if message.ToolResult != nil && message.ToolResult.ToolName == "subagent_plan" && message.ToolResult.IsError {
			planRejected = true
		}
	}
	if !planRejected {
		t.Fatal("scripted provider did not observe the cycle rejection")
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 0 {
		t.Fatalf("rejected cyclic batch left children: %#v, %v", children, err)
	}
}

func TestFailedChildReturnsControlToParentForSupervisionAndReplan(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	provider := &failedChildProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "delegate a check and finish the task"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("parent did not recover from a failed child: result=%+v err=%v", result, err)
	}

	provider.mu.Lock()
	sawFailureSteering := provider.sawFailureSteering
	sawFailedChildInList := provider.sawFailedChildInList
	sawFailedChildWait := provider.sawFailedChildWait
	sawRejectedBeforeReplacement := provider.sawRejectedBeforeReplacement
	turns := provider.rootTurn
	provider.mu.Unlock()
	if !sawFailureSteering {
		t.Fatal("parent did not receive a new turn identifying the failed assignment and reason")
	}
	if !sawFailedChildInList {
		t.Fatal("parent did not inspect the terminal child through subagent_list")
	}
	if !sawFailedChildWait {
		t.Fatal("subagent_wait did not return the terminal child state and failure reason")
	}
	if !sawRejectedBeforeReplacement {
		t.Fatal("provider requested a replacement before rejecting the failed attempt")
	}
	if turns < 10 {
		t.Fatalf("parent received %d turns, want enough to inspect, reject the failed child, replan, and review", turns)
	}

	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	var acceptedReplacement bool
	var failedChildArchived bool
	for _, node := range plan.Nodes {
		if node.ID == "replacement-assignment" && node.Owner == "child" && node.TaskID == "task-1" && node.State == "accepted" && node.Evidence == "replacement returned the verified fixture finding" {
			acceptedReplacement = true
		}
		if node.ID == "failed-assignment" && node.State == "accepted" {
			t.Fatal("failed child was accepted as evidence")
		}
	}
	for _, node := range plan.RejectedHistory {
		if node.ID == "failed-assignment" && node.State == "rejected" {
			failedChildArchived = true
		}
	}
	if !acceptedReplacement {
		t.Fatalf("parent did not complete a new child node for the same task: %+v", plan.Nodes)
	}
	if !failedChildArchived {
		t.Fatalf("failed child was not preserved as rejected history: %+v", plan.RejectedHistory)
	}
}

func TestChildBoundaryWriteFailureFailsParentInsteadOfReplanning(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	provider := &childBoundaryFailureProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	fault := &childBoundaryFaultRecords{Records: runtime.Service.Records}
	runtime.Service.Records = fault
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "delegate and finish the task"}, nil)
	if !errors.Is(err, execmod.ErrExecutionInfrastructure) {
		t.Fatalf("parent run error = %v, want execution infrastructure failure", err)
	}
	if result.ExitCode == 0 {
		t.Fatalf("parent completed after child boundary persistence failed: %+v", result)
	}
	if !fault.failed {
		t.Fatal("injected child boundary write failure was not exercised")
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("child record was not independently persisted: %#v, %v", children, err)
	}
	if children[0].Status != execmod.ChildFailed || children[0].Outcome.State != "infrastructure_error" || !strings.Contains(children[0].Error, "injected child boundary write failure") {
		t.Fatalf("child finalization failure was not recorded: %+v", children[0])
	}
	provider.mu.Lock()
	turns := provider.rootTurn
	provider.mu.Unlock()
	if turns != 2 {
		t.Fatalf("parent received %d provider turns after infrastructure failure, want no replanning turn", turns)
	}
}

type failedChildProvider struct {
	*providertest.FakeProvider
	mu                           sync.Mutex
	rootID                       string
	rootTurn                     int
	sawFailureSteering           bool
	sawFailedChildInList         bool
	sawFailedChildWait           bool
	sawRejectedBeforeReplacement bool
	childCalls                   int
}

func (p *failedChildProvider) ID() string { return "openai" }

func (p *failedChildProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.rootID == "" {
		p.rootID = request.Options.RunID
	}
	if request.Options.RunID != p.rootID {
		p.childCalls++
		childCall := p.childCalls
		p.mu.Unlock()
		if childCall == 1 {
			return nil, errors.New("scripted child provider failure")
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The replacement completed the verified fixture check."})
	}
	turn := p.rootTurn
	p.rootTurn++
	p.mu.Unlock()

	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("create-task", "task_create", `{"tasks":[{"name":"Inspect the configured fixture"}]}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("plan-child", "subagent_plan", `{"decision":"delegate","reason":"inspect one assignment","nodes":[{"id":"failed-assignment","task_id":"task-1","objective":"Inspect the configured fixture","deliverable":"A verified finding","owner":"child","read_scope":["docs"]}]}`))
	case 2:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The task is complete."})
	case 3:
		p.mu.Lock()
		guidance := requestText(request)
		p.sawFailureSteering = strings.Contains(guidance, "failed-assignment") &&
			strings.Contains(guidance, "inspect the current attempt") && strings.Contains(guidance, "reject") &&
			strings.Contains(guidance, "same task_id") && strings.Contains(guidance, "new node ID")
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("list-failed-child", "subagent_list", `{}`))
	case 4:
		p.mu.Lock()
		p.sawFailedChildInList = toolResultContains(request, "subagent_list", "failed") && toolResultContains(request, "subagent_list", "scripted child provider failure")
		p.mu.Unlock()
		childID := toolResultChildID(request, "subagent_list")
		if childID == "" {
			return nil, errors.New("subagent_list did not return the failed child's ID")
		}
		return fakeEvents(ctx, request, toolCall("wait-failed-child", "subagent_wait", mustJSON(map[string]string{"id": childID})))
	case 5:
		p.mu.Lock()
		p.sawFailedChildWait = toolResultContains(request, "subagent_wait", "failed") && toolResultContains(request, "subagent_wait", "scripted child provider failure")
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("reject-failed-child", "subagent_review", `{"node_id":"failed-assignment","decision":"reject","evidence":"child execution failed; do not use it as evidence"}`))
	case 6:
		p.mu.Lock()
		p.sawRejectedBeforeReplacement = toolResultContains(request, "subagent_review", "rejected")
		p.mu.Unlock()
		if !toolResultContains(request, "subagent_review", "rejected") {
			return nil, errors.New("replacement was requested before the current attempt was rejected")
		}
		return fakeEvents(ctx, request, toolCall("replace-failed-child", "subagent_plan", `{"decision":"delegate","reason":"retry the rejected task with corrected scope","nodes":[{"id":"replacement-assignment","task_id":"task-1","objective":"Inspect the configured fixture","deliverable":"A verified finding","owner":"child","read_scope":["docs"]}]}`))
	case 7:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("wait-replacement", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "replacement-assignment")})))
	case 8:
		if !toolResultContains(request, "subagent_wait", "completed") {
			return nil, fmt.Errorf("replacement child did not complete: %s", toolResultText(request, "subagent_wait"))
		}
		return fakeEvents(ctx, request, toolCall("accept-replacement", "subagent_review", `{"node_id":"replacement-assignment","decision":"accept","evidence":"replacement returned the verified fixture finding"}`))
	case 9:
		return fakeEvents(ctx, request, toolCall("complete-task", "task_complete", `{"id":"task-1"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The parent completed the assignment after inspecting and replacing the rejected child attempt."})
	}
}

func requestText(request providers.StreamRequest) string {
	var text strings.Builder
	for _, message := range request.Context.Messages {
		for _, block := range message.Content {
			text.WriteString(block.Text)
			text.WriteByte('\n')
		}
	}
	return text.String()
}

type childBoundaryFaultRecords struct {
	execmod.Records
	failed bool
}

func (r *childBoundaryFaultRecords) Put(ctx context.Context, namespace, key string, value any) error {
	if namespace == "boundaries" {
		if boundary, ok := value.(execmod.Boundary); ok && boundary.Metadata.ParentID != "" {
			r.failed = true
			return errors.New("injected child boundary write failure")
		}
	}
	return r.Records.Put(ctx, namespace, key, value)
}

type childBoundaryFailureProvider struct {
	*providertest.FakeProvider
	mu       sync.Mutex
	rootID   string
	rootTurn int
}

func (p *childBoundaryFailureProvider) ID() string { return "openai" }

func (p *childBoundaryFailureProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.rootID == "" {
		p.rootID = request.Options.RunID
	}
	if request.Options.RunID != p.rootID {
		p.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Child findings are ready for review."})
	}
	turn := p.rootTurn
	p.rootTurn++
	p.mu.Unlock()
	if turn == 0 {
		return fakeEvents(ctx, request, toolCall("plan-boundary-child", "subagent_plan", `{"decision":"delegate","reason":"persist one child result","nodes":[{"id":"boundary-child","objective":"Inspect the fixture","deliverable":"A verified finding","owner":"child","read_scope":["docs"]}]}`))
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "The task is complete."})
}

func toolResultContains(request providers.StreamRequest, tool, text string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != tool {
			continue
		}
		for _, block := range message.ToolResult.Content {
			if strings.Contains(block.Text, text) {
				return true
			}
		}
	}
	return false
}

func toolResultText(request providers.StreamRequest, tool string) string {
	var result strings.Builder
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != tool {
			continue
		}
		for _, block := range message.ToolResult.Content {
			result.WriteString(block.Text)
		}
	}
	return result.String()
}

func toolResultChildID(request providers.StreamRequest, tool string) string {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != tool {
			continue
		}
		for _, block := range message.ToolResult.Content {
			var children []struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(block.Text), &children) == nil && len(children) > 0 {
				return children[0].ID
			}
		}
	}
	return ""
}

func runToolErrors(ctx context.Context, runtime *core.Runtime, runID string) string {
	snapshot, err := runtime.Service.Store.Load(ctx, runID)
	if err != nil {
		return "load: " + err.Error()
	}
	var results []string
	for _, message := range snapshot.Agent.Transcript {
		if message.ToolResult != nil {
			results = append(results, fmt.Sprintf("%s: error=%v content=%#v", message.ToolResult.ToolName, message.ToolResult.IsError, message.ToolResult.Content))
		}
	}
	return strings.Join(results, " | ")
}

type planDecisionProvider struct {
	*providertest.FakeProvider
	mu            sync.Mutex
	turns         map[string]int
	planArguments string
}

func (p *planDecisionProvider) ID() string { return "openai" }

func (p *planDecisionProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.turns == nil {
		p.turns = make(map[string]int)
	}
	turn := p.turns[request.Options.RunID]
	p.turns[request.Options.RunID] = turn + 1
	p.mu.Unlock()
	if turn == 0 {
		return fakeEvents(ctx, request, toolCall("plan", "subagent_plan", p.planArguments))
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "The work is complete after making the structured delegation decision."})
}

type delegationScript struct {
	rootID           string
	mu               sync.Mutex
	rootTurn         int
	activeChildren   int
	maxConcurrent    int
	childIDs         map[string]string
	startedNodes     map[string]bool
	childrenEntered  chan struct{}
	parentProductive chan struct{}
	releaseChildren  chan struct{}
	enteredOnce      sync.Once
	productiveOnce   sync.Once
}

type scriptProvider struct {
	*providertest.FakeProvider
	script *delegationScript
}

func (p scriptProvider) ID() string { return "openai" }

func (p scriptProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	isRoot := request.Options.RunID == p.script.rootID
	p.script.mu.Unlock()
	if !isRoot {
		return p.childStream(ctx, request)
	}
	p.script.mu.Lock()
	turn := p.script.rootTurn
	p.script.rootTurn++
	p.script.mu.Unlock()
	switch turn {
	case 0:
		return p.reply(ctx, request, toolCall("plan", "subagent_plan", `{"decision":"delegate","reason":"independent review","nodes":[{"id":"a","objective":"Inspect configuration","deliverable":"Report one concrete finding","owner":"child","read_scope":["docs"]},{"id":"b","objective":"Inspect execution","deliverable":"Report one concrete finding","owner":"child","read_scope":["internal"]},{"id":"c","objective":"Integrate findings","deliverable":"A verified integrated result","owner":"child","depends_on":["a","b"],"write_scope":["docs"]}]}`))
	case 1:
		return p.reply(ctx, request, toolCall("parent-list", "subagent_list", `{}`))
	case 2:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		if hasToolResult(request, "subagent_list") {
			p.script.productiveOnce.Do(func() { close(p.script.parentProductive) })
		}
		return p.reply(ctx, request, toolCall("wait-a", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "a")})))
	case 3:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		return p.reply(ctx, request, toolCall("wait-b", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "b")})))
	case 4:
		return p.reply(ctx, request,
			toolCall("accept-a", "subagent_review", `{"node_id":"a","decision":"accept","evidence":"child A returned the configuration finding"}`),
			toolCall("accept-b", "subagent_review", `{"node_id":"b","decision":"accept","evidence":"child B returned the execution finding"}`),
		)
	case 5:
		return p.reply(ctx, request, ai.TextDelta{Text: "I am integrating the accepted findings."})
	case 6:
		return p.reply(ctx, request, toolCall("accept-c", "subagent_review", `{"node_id":"c","decision":"accept","evidence":"child C reports the verified integrated result"}`))
	default:
		return p.reply(ctx, request, ai.TextDelta{Text: "Delegated work reviewed and integrated."})
	}
}

func (p scriptProvider) childStream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	assignment := ""
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			if block.Type != ai.ContentText {
				continue
			}
			for _, node := range []string{"a", "b", "c"} {
				if strings.Contains(block.Text, "Assignment: "+node+"\n") {
					assignment = node
				}
			}
		}
	}
	if assignment == "" {
		return nil, fmt.Errorf("child assignment missing from prompt for run %s", request.Options.RunID)
	}
	p.script.mu.Lock()
	p.script.startedNodes[assignment] = true
	p.script.childIDs[assignment] = request.Options.RunID
	if assignment == "a" || assignment == "b" {
		p.script.activeChildren++
		if p.script.activeChildren > p.script.maxConcurrent {
			p.script.maxConcurrent = p.script.activeChildren
		}
	}
	both := p.script.startedNodes["a"] && p.script.startedNodes["b"]
	p.script.mu.Unlock()
	if both {
		p.script.enteredOnce.Do(func() { close(p.script.childrenEntered) })
	}
	if assignment == "a" || assignment == "b" {
		select {
		case <-p.script.releaseChildren:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		p.script.mu.Lock()
		p.script.activeChildren--
		p.script.mu.Unlock()
	}
	return p.reply(ctx, request, ai.TextDelta{Text: "Node " + assignment + " returned a concrete result and evidence."})
}

func (p scriptProvider) reply(ctx context.Context, request providers.StreamRequest, events ...ai.Event) (providers.EventStream, error) {
	return fakeEvents(ctx, request, events...)
}

func fakeEvents(ctx context.Context, request providers.StreamRequest, events ...ai.Event) (providers.EventStream, error) {
	for i, event := range events {
		if call, ok := event.(ai.ToolCallEvent); ok {
			call.ContentIndex = i
			events[i] = call
		}
	}
	events = append(events, ai.StopEvent{Reason: ai.StopReasonStop})
	fake := providertest.NewFakeProvider(providertest.WithFakeResponses(providertest.FakeResponse{Events: events}))
	return fake.Stream(ctx, request)
}

type singleSlotScript struct {
	mu      sync.Mutex
	rootID  string
	turn    int
	started []string
}

type singleSlotProvider struct {
	*providertest.FakeProvider
	script *singleSlotScript
}

func (p singleSlotProvider) ID() string { return "openai" }

func (p singleSlotProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	isRoot := request.Options.RunID == p.script.rootID
	if isRoot {
		turn := p.script.turn
		p.script.turn++
		p.script.mu.Unlock()
		switch turn {
		case 0:
			return fakeEvents(ctx, request, toolCall("plan", "subagent_plan", `{"decision":"delegate","reason":"independent investigations followed by integration","nodes":[{"id":"a","objective":"Inspect A","deliverable":"A result","owner":"child","read_scope":["docs"]},{"id":"b","objective":"Inspect B","deliverable":"B result","owner":"child","read_scope":["internal"]},{"id":"c","objective":"Integrate A and B","deliverable":"Integrated result","owner":"child","depends_on":["a","b"],"write_scope":["docs"]}]}`))
		case 2, 5, 8:
			return fakeEvents(ctx, request, toolCall(fmt.Sprintf("list-%d", turn), "subagent_list", `{}`))
		case 3, 6, 9:
			node := map[int]string{3: "a", 6: "b", 9: "c"}[turn]
			return fakeEvents(ctx, request, toolCall("accept-"+node, "subagent_review", mustJSON(map[string]string{"node_id": node, "decision": "accept", "evidence": "reviewed result from " + node})))
		default:
			return fakeEvents(ctx, request, ai.TextDelta{Text: "Continue the plan and review any ready result."})
		}
	}
	p.script.mu.Unlock()
	assignment := ""
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			for _, node := range []string{"a", "b", "c"} {
				if strings.Contains(block.Text, "Assignment: "+node+"\n") {
					assignment = node
				}
			}
		}
	}
	if assignment == "" {
		return nil, fmt.Errorf("one-slot child assignment missing for run %s", request.Options.RunID)
	}
	p.script.mu.Lock()
	p.script.started = append(p.script.started, assignment)
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Completed " + assignment + " with a concrete result."})
}

func toolCall(id, name, arguments string) ai.Event {
	return ai.ToolCallEvent{ContentIndex: 0, ToolCall: ai.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)}, Complete: true}
}

func scriptPlan(request providers.StreamRequest) (execmod.DelegationPlan, error) {
	for i := len(request.Context.Messages) - 1; i >= 0; i-- {
		message := request.Context.Messages[i]
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_plan" {
			continue
		}
		raw := message.ToolResult.Details
		if len(raw) == 0 && len(message.ToolResult.Content) > 0 {
			raw = json.RawMessage(message.ToolResult.Content[0].Text)
		}
		var plan execmod.DelegationPlan
		if err := json.Unmarshal(raw, &plan); err != nil {
			return plan, err
		}
		return plan, nil
	}
	return execmod.DelegationPlan{}, errors.New("provider script did not receive the latest recorded delegation plan")
}

func hasToolResult(request providers.StreamRequest, name string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult != nil && message.ToolResult.ToolName == name {
			return true
		}
	}
	return false
}

func childID(plan execmod.DelegationPlan, nodeID string) string {
	for _, node := range plan.Nodes {
		if node.ID == nodeID {
			return node.ChildID
		}
	}
	return ""
}

func mustJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func (s *delegationScript) nodeStarted(node string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startedNodes[node]
}

func findDelegationNode(plan execmod.DelegationPlan, id string) (execmod.DelegationNode, bool) {
	for _, node := range plan.Nodes {
		if node.ID == id {
			return node, true
		}
	}
	return execmod.DelegationNode{}, false
}

type rejectedReviewProvider struct {
	*providertest.FakeProvider
	root string
	turn int
}

func (p *rejectedReviewProvider) ID() string { return "openai" }
func (p *rejectedReviewProvider) Stream(ctx context.Context, r providers.StreamRequest) (providers.EventStream, error) {
	if p.root == "" {
		p.root = r.Options.RunID
	}
	if p.root != r.Options.RunID {
		for _, m := range r.Context.Messages {
			for _, b := range m.Content {
				if strings.Contains(b.Text, "Assignment: retry\n") {
					if !hasToolResult(r, "git_status") {
						return fakeEvents(ctx, r, toolCall("status", "git_status", `{"cwd":"."}`))
					}
					if !hasToolResult(r, "git_diff") {
						return fakeEvents(ctx, r, toolCall("diff", "git_diff", `{"cwd":".","max_output_bytes":20000}`))
					}
					return fakeEvents(ctx, r, ai.TextDelta{Text: "Checked git status and diff."})
				}
			}
		}
		return fakeEvents(ctx, r, ai.TextDelta{Text: "Unrelated response."})
	}
	p.turn++
	switch p.turn {
	case 1, 5:
		id := "standards"
		if p.turn == 5 {
			last := r.Context.Messages[len(r.Context.Messages)-1]
			if last.Role != ai.RoleUser || len(last.Content) == 0 || !strings.Contains(last.Content[0].Text, "subagent_plan") || !strings.Contains(last.Content[0].Text, "standards") {
				return nil, errors.New("missing replan guidance for rejected assignment")
			}
			id = "retry"
		}
		return fakeEvents(ctx, r, toolCall("plan-"+id, "subagent_plan", fmt.Sprintf(`{"decision":"delegate","reason":"review worktree","nodes":[{"id":"%s","owner":"child","objective":"Review worktree","deliverable":"Git status","read_scope":["."]}]}`, id)))
	case 3:
		return fakeEvents(ctx, r, toolCall("reject", "subagent_review", `{"node_id":"standards","decision":"reject","evidence":"unrelated response"}`))
	case 7:
		return fakeEvents(ctx, r, toolCall("accept", "subagent_review", `{"node_id":"retry","decision":"accept","evidence":"verified status"}`))
	default:
		return fakeEvents(ctx, r, ai.TextDelta{Text: "Reporting review progress."})
	}
}

func TestRejectedReviewReplansWorktree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := configuration(t)
	if out, err := exec.CommandContext(ctx, "git", "init", "-q", cfg.Paths.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	file := filepath.Join(cfg.Paths.Workspace, "review.txt")
	if err := os.WriteFile(file, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", cfg.Paths.Workspace, "add", "--", "review.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %s %v", out, err)
	}
	if err := os.WriteFile(file, []byte("review-evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &rejectedReviewProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Review current worktree"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("review: %v %v", result.ExitCode, err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil || len(plan.Nodes) != 1 || plan.Nodes[0].ID != "retry" || plan.Nodes[0].State != "accepted" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if len(plan.RejectedHistory) != 1 || plan.RejectedHistory[0].Rejected != "unrelated response" || plan.RejectedHistory[0].ChildID == plan.Nodes[0].ChildID {
		t.Fatalf("rejection history: %+v", plan.RejectedHistory)
	}
	if got := runToolErrors(ctx, runtime, plan.Nodes[0].ChildID); !strings.Contains(got, "git_status: error=false") || !strings.Contains(got, "git_diff: error=false") || !strings.Contains(got, "+review-evidence") {
		t.Fatalf("child status: %s", got)
	}
}
