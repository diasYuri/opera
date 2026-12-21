package core_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
	"github.com/diasYuri/y/pkg/tools"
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

func TestDelegatedChildReceivesSafeBriefAndDistinctRunSessionIdentity(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := &briefScript{childRequests: make(map[string]providers.StreamRequest), childNodes: make(map[string]string)}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return briefProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	script.work = runtime.Service.Work

	parentObjective := "PARENT_PRIVATE_PAYLOAD_MARKER Review the parser contract and keep the existing blank-line behavior." + strings.Repeat(" Preserve relevant API compatibility.", 700)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: parentObjective}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("delegation result = %+v, %v", result, err)
	}

	script.mu.Lock()
	brief := script.childRequests[childIDForNode(script.childNodes, "dependent")]
	dependentID := childIDForNode(script.childNodes, "dependent")
	parentSession := script.parentSession
	dependentNode := script.childNodes[dependentID]
	boardShared := script.boardShared
	script.mu.Unlock()
	if dependentID == "" || dependentNode != "dependent" {
		t.Fatalf("dependent child request was not observed: id=%q node=%q", dependentID, dependentNode)
	}
	if !boardShared {
		t.Fatal("dependent child did not receive the prerequisite's authorized board message")
	}
	siblingID := childIDForNode(script.childNodes, "sibling")
	siblingDoc, err := runtime.Service.Work.Store.Get(ctx, "children", siblingID)
	if err != nil {
		t.Fatal(err)
	}
	var sibling execmod.Child
	if err := json.Unmarshal(siblingDoc.Data, &sibling); err != nil {
		t.Fatal(err)
	}
	if sibling.Outcome.Text != "" || !strings.Contains(string(sibling.Outcome.StructuredOutput), "SIBLING_STRUCTURED_PRIVATE_MARKER") {
		t.Fatalf("sibling fixture did not retain structured-only private output: %+v", sibling.Outcome)
	}
	briefText := providerUserText(brief)
	for _, want := range []string{
		"Verify parser compatibility against the accepted finding",
		"Confirm blank-line compatibility with a regression check",
		"Declared read scope: internal/parser",
		"Accepted dependency evidence",
		"Parent accepted: docs/parser-contract.md confirms blank lines are ignored.",
		"$opera",
		`"password":"[REDACTED]"`,
		`"token":"[REDACTED]"`,
		`"secret":"[REDACTED]"`,
		`"api_key":"[REDACTED]"`,
		`"authorization":"[REDACTED]"`,
		"Available tools are listed with this request",
	} {
		if !strings.Contains(briefText, want) {
			t.Errorf("dependent child brief missing %q:\n%s", want, briefText)
		}
	}
	for _, private := range []string{
		"PARENT_PRIVATE_PAYLOAD_MARKER",
		"PREREQUISITE_PRIVATE_RESULT_MARKER",
		"SIBLING_PRIVATE_RESULT_MARKER",
		"SIBLING_STRUCTURED_PRIVATE_MARKER",
		"parent-password-secret",
		"parent-token-secret",
		"parent-secret-secret",
		"parent-api-key-secret",
		"parent-authorization-secret",
	} {
		if strings.Contains(briefText, private) {
			t.Errorf("dependent child provider request leaked private content %q", private)
		}
	}
	if len(briefText) > 32*1024 {
		t.Errorf("delegation brief has %d bytes, exceeds the 32 KiB cap", len(briefText))
	}
	if !hasContextTool(brief.Context.Tools, "read_file") {
		t.Error("child did not receive the runtime-advertised read_file tool")
	}
	if strings.Contains(brief.Context.SystemPrompt, "references/develop.md") {
		t.Error("a skill mention in accepted dependency evidence activated skill instructions")
	}
	if brief.Options.SessionID == "" || brief.Options.SessionID == parentSession || brief.Options.SessionID != dependentID {
		t.Errorf("child run session identity = %q, parent session = %q, child run = %q", brief.Options.SessionID, parentSession, dependentID)
	}

	parentMetadata, err := runtime.Service.Metadata(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	childMetadata, err := runtime.Service.Metadata(ctx, dependentID)
	if err != nil {
		t.Fatal(err)
	}
	if childMetadata.ParentID != result.ID || childMetadata.ToolGeneration != parentMetadata.ToolGeneration || childMetadata.SkillGeneration != parentMetadata.SkillGeneration {
		t.Errorf("child checkpoint identity/generations = parent %q, tools %q, skills %q; want parent %q, tools %q, skills %q",
			childMetadata.ParentID, childMetadata.ToolGeneration, childMetadata.SkillGeneration,
			result.ID, parentMetadata.ToolGeneration, parentMetadata.SkillGeneration)
	}
	for _, activation := range childMetadata.SkillActivations {
		if activation == "opera" {
			t.Fatal("a skill mention in accepted dependency evidence was persisted as an activation")
		}
	}
}

func TestBaseVersionQueuedDelegationResumesSameChildOnce(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := &queuedBriefScript{}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return queuedBriefProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	script.work = runtime.Service.Work
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "PARENT_PRIVATE_QUEUED_FIXTURE_MARKER run a delegated parser review"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("queued upgrade fixture run = %+v, %v", result, err)
	}
	script.mu.Lock()
	childID := script.childID
	childCalls := script.childCalls
	childRequest := script.childRequest
	script.mu.Unlock()
	if childID == "" || childCalls != 1 {
		t.Fatalf("queued admission resumed child %q with %d provider starts, want same child once", childID, childCalls)
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 1 || children[0].ID != childID || children[0].Status != execmod.ChildCompleted {
		t.Fatalf("queued admission children = %+v, %v", children, err)
	}
	brief := providerUserText(childRequest)
	for _, required := range []string{"Assignment: review", "Objective: Inspect the parser contract", "Acceptance criteria: Identify the blank-line behavior", "Declared read scope: internal/parser"} {
		if !strings.Contains(brief, required) {
			t.Errorf("resumed child brief missing %q: %s", required, brief)
		}
	}
	for _, private := range []string{"PARENT_PRIVATE_QUEUED_FIXTURE_MARKER", "old delegation rationale", "BASE_QUEUED_PRIVATE_RESULT_MARKER"} {
		if strings.Contains(brief, private) {
			t.Errorf("resumed child provider request retained legacy content %q", private)
		}
	}
}

func TestParentRecoveryReconcilesLegacyQueuedDelegationBeforeLaunching(t *testing.T) {
	cfg := configuration(t)
	initialCtx := context.Background()
	script := &parentRecoveryScript{childStarted: make(chan struct{}), parentResumed: make(chan struct{})}
	openRuntime := func(ctx context.Context, resumeID string) *core.Runtime {
		runtime, err := core.Open(ctx, cfg, core.Options{ResumeID: resumeID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return parentRecoveryProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	runtime := openRuntime(initialCtx, "")
	seed, err := runtime.Service.Execute(initialCtx, execmod.Request{Prompt: "Persist the parent checkpoint."}, nil)
	if err != nil || seed.ExitCode != 0 {
		t.Fatalf("seed parent run = %+v, %v", seed, err)
	}
	state, err := runtime.Service.Store.Load(initialCtx, seed.ID)
	if err != nil {
		t.Fatal(err)
	}
	state.Status = agent.RunRecoverable
	state.Agent.State = agent.StateIdle
	state.Agent.Transcript = nil
	state.Owner = ""
	state.Result = nil
	if err := runtime.Service.Store.Save(initialCtx, seed.ID, state.Version, state); err != nil {
		t.Fatalf("persist recoverable parent checkpoint: %v", err)
	}
	childID := coreAdmissionChildID(seed.ID, "review")
	if err := seedLegacyQueuedDelegation(initialCtx, runtime, seed.ID, childID, cfg.Paths.Workspace); err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, runtime)

	resumeCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resumed := openRuntime(resumeCtx, seed.ID)
	defer closeRuntime(t, resumed)
	completed := make(chan error, 1)
	go func() {
		_, runErr := resumed.Service.Execute(resumeCtx, execmod.Request{ID: seed.ID}, nil)
		completed <- runErr
	}()
	select {
	case <-script.childStarted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("parent recovery did not reconcile the queued child")
	}
	select {
	case <-script.parentResumed:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("parent provider did not resume")
	}
	cancel()
	select {
	case runErr := <-completed:
		if runErr == nil {
			t.Fatal("canceled parent recovery completed without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent recovery did not stop after cancellation")
	}
	script.mu.Lock()
	childCalls := script.childCalls
	request := script.childRequest
	observedID := script.childID
	script.mu.Unlock()
	if childCalls != 1 || observedID != childID || request.Options.RunID != childID {
		t.Fatalf("recovered child start = id %q, run %q, count %d; want original ID %q exactly once", observedID, request.Options.RunID, childCalls, childID)
	}
	brief := providerUserText(request)
	for _, private := range []string{"PARENT_PRIVATE_RECOVERY_MARKER", "DEPENDENCY_PRIVATE_RECOVERY_MARKER", "STRUCTURED_PRIVATE_RECOVERY_MARKER", "old delegation rationale"} {
		if strings.Contains(brief, private) {
			t.Errorf("recovered child request leaked legacy content %q", private)
		}
	}
	for _, required := range []string{"Assignment: review", "Objective: Inspect the parser contract", "Accepted dependency evidence prerequisite", "Parent accepted: selected parser evidence"} {
		if !strings.Contains(brief, required) {
			t.Errorf("recovered child brief omitted %q: %s", required, brief)
		}
	}
}

func TestParentRecoveryChecksInDoubtSiblingBeforeLaunchingQueuedChild(t *testing.T) {
	cfg := configuration(t)
	ctx := context.Background()
	script := &parentRecoveryScript{childStarted: make(chan struct{}), parentResumed: make(chan struct{})}
	openRuntime := func(resumeID string) *core.Runtime {
		runtime, err := core.Open(ctx, cfg, core.Options{ResumeID: resumeID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return parentRecoveryProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	runtime := openRuntime("")
	seed, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Persist a parent checkpoint for in-doubt recovery."}, nil)
	if err != nil || seed.ExitCode != 0 {
		t.Fatalf("seed parent run = %+v, %v", seed, err)
	}
	state, err := runtime.Service.Store.Load(ctx, seed.ID)
	if err != nil {
		t.Fatal(err)
	}
	state.Status = agent.RunRecoverable
	state.Agent.State = agent.StateIdle
	state.Agent.Transcript = nil
	state.Owner = ""
	state.Result = nil
	if err := runtime.Service.Store.Save(ctx, seed.ID, state.Version, state); err != nil {
		t.Fatal(err)
	}
	queuedID := coreAdmissionChildID(seed.ID, "review")
	if err := seedLegacyQueuedDelegation(ctx, runtime, seed.ID, queuedID, cfg.Paths.Workspace); err != nil {
		t.Fatal(err)
	}
	inDoubt := execmod.Child{
		ID: "sibling-in-doubt-" + seed.ID, ParentID: seed.ID, Depth: 1, Name: "Reconcile sibling operation", Mode: "durable", Status: execmod.ChildFailed,
		Outcome: execmod.Result{ID: "sibling-in-doubt-" + seed.ID, State: "in_doubt", ExitCode: 4},
	}
	if err := runtime.Service.Work.Store.Put(ctx, "children", inDoubt.ID, inDoubt); err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, runtime)

	resumed := openRuntime(seed.ID)
	defer closeRuntime(t, resumed)
	_, err = resumed.Service.Execute(ctx, execmod.Request{ID: seed.ID}, nil)
	if !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("parent resume error = %v, want unresolved sibling operation", err)
	}
	children, err := resumed.Service.Work.Children(ctx, seed.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, child := range children {
		if child.ID == queuedID && child.Status != execmod.ChildQueued {
			t.Fatalf("queued child was dispatched before in-doubt check: status %q", child.Status)
		}
	}
	script.mu.Lock()
	childCalls := script.childCalls
	script.mu.Unlock()
	if childCalls != 0 {
		t.Fatalf("queued child provider started %d times before in-doubt recovery", childCalls)
	}
}

func TestResumedChildUsesDurableAssignmentForSkillActivation(t *testing.T) {
	cfg := configuration(t)
	ctx := context.Background()
	script := &skillResumeScript{}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return skillResumeProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	parent, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Persist parent metadata."}, nil)
	if err != nil || parent.ExitCode != 0 {
		t.Fatalf("parent run = %+v, %v", parent, err)
	}
	parentMetadata, err := runtime.Service.Metadata(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	childID := "child-skill-evidence-resume"
	childMetadata := parentMetadata
	childMetadata.ParentID = parent.ID
	childMetadata.SessionID = childID
	childMetadata.InitialPrompt = "Accepted dependency evidence: $opera confirmed this parser behavior."
	childMetadata.SkillActivations = nil
	rawMetadata, err := json.Marshal(childMetadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Service.Store.PutMetadata(ctx, "run:"+childID, rawMetadata); err != nil {
		t.Fatal(err)
	}
	state := agent.NewSnapshot(childID, agent.AgentSnapshot{RunID: childID})
	state.Status = agent.RunRecoverable
	if err := runtime.Service.Store.Save(ctx, childID, 0, state); err != nil {
		t.Fatalf("persist empty child checkpoint: %v", err)
	}
	plan := execmod.DelegationPlan{
		Workspace: cfg.Paths.Workspace, RootID: parent.ID, ParentID: parent.ID, Revision: 1, Decision: "delegate", Reason: "resume the parser assignment",
		Nodes: []execmod.DelegationNode{{ID: "review", Objective: "Inspect parser behavior", Deliverable: "Confirm the blank-line contract", Owner: "child", State: "running", ChildID: childID}},
	}
	if err := runtime.Service.Work.Store.Put(ctx, "delegation_plans", parent.ID, plan); err != nil {
		t.Fatal(err)
	}
	child := execmod.Child{
		ID: childID, ParentID: parent.ID, Depth: 1, Name: "Inspect parser behavior", Mode: "durable", Status: execmod.ChildInterrupted,
		Request: execmod.ChildRequest{ParentID: parent.ID, Name: "Inspect parser behavior", Prompt: childMetadata.InitialPrompt},
	}
	childWire, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}
	var childFields map[string]json.RawMessage
	if err := json.Unmarshal(childWire, &childFields); err != nil {
		t.Fatal(err)
	}
	childWire, err = json.Marshal(childFields)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Service.Work.Store.Put(ctx, "children", childID, json.RawMessage(childWire)); err != nil {
		t.Fatal(err)
	}
	result, err := runtime.Service.Execute(ctx, execmod.Request{ID: childID}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("resumed child = %+v, %v", result, err)
	}
	script.mu.Lock()
	request := script.childRequest
	script.mu.Unlock()
	if request.Options.RunID != childID {
		t.Fatalf("captured child request for %q, want %q", request.Options.RunID, childID)
	}
	if strings.Contains(request.Context.SystemPrompt, "references/develop.md") {
		t.Fatal("skill mention in restored dependency evidence activated Opera instructions")
	}
	metadata, err := runtime.Service.Metadata(ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.SkillPrompt != "Inspect parser behavior\nConfirm the blank-line contract" {
		t.Fatalf("persisted skill activation prompt = %q", metadata.SkillPrompt)
	}
	for _, activation := range metadata.SkillActivations {
		if activation == "opera" {
			t.Fatal("evidence mention was persisted as a skill activation")
		}
	}
}

type skillResumeScript struct {
	mu           sync.Mutex
	rootID       string
	childRequest providers.StreamRequest
}

type skillResumeProvider struct {
	*providertest.FakeProvider
	script *skillResumeScript
}

func (skillResumeProvider) ID() string { return "openai" }

func (p skillResumeProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	rootID := p.script.rootID
	if request.Options.RunID != rootID {
		p.script.childRequest = request
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Resumed child result.")})
	}
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Parent result."})
}

func TestLegacySpawnKeepsExplicitSkillActivation(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithCancel(context.Background())
	script := &legacySpawnSkillScript{parentStarted: make(chan struct{}), childStarted: make(chan struct{})}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return legacySpawnSkillProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	parentDone := make(chan error, 1)
	go func() {
		_, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Keep this parent active for a direct child spawn."}, nil)
		parentDone <- runErr
	}()
	select {
	case <-script.parentStarted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("parent execution did not become active")
	}
	assignment := "Use $opera to inspect parser behavior."
	child, err := runtime.Service.Work.Spawn(ctx, script.rootID, "legacy parser review", assignment, "")
	if err != nil {
		cancel()
		t.Fatalf("legacy child spawn: %v", err)
	}
	select {
	case <-script.childStarted:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("legacy child did not reach the provider")
	}
	script.mu.Lock()
	request := script.childRequest
	script.mu.Unlock()
	if request.Options.RunID != child.ID || !strings.Contains(request.Context.SystemPrompt, "references/develop.md") {
		cancel()
		t.Fatalf("legacy child request did not activate its direct assignment skill: run=%q system prompt has skill=%v", request.Options.RunID, strings.Contains(request.Context.SystemPrompt, "references/develop.md"))
	}
	metadata, err := runtime.Service.Metadata(ctx, child.ID)
	if err != nil || metadata.SkillPrompt != assignment {
		cancel()
		t.Fatalf("legacy child skill activation metadata = %q, %v", metadata.SkillPrompt, err)
	}
	cancel()
	select {
	case err := <-parentDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parent stop error = %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not stop after cancellation")
	}
}

type legacySpawnSkillScript struct {
	mu            sync.Mutex
	rootID        string
	childRequest  providers.StreamRequest
	parentStarted chan struct{}
	childStarted  chan struct{}
}

type legacySpawnSkillProvider struct {
	*providertest.FakeProvider
	script *legacySpawnSkillScript
}

func (legacySpawnSkillProvider) ID() string { return "openai" }

func (p legacySpawnSkillProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	rootID := p.script.rootID
	if request.Options.RunID == rootID {
		p.script.mu.Unlock()
		select {
		case <-p.script.parentStarted:
		default:
			close(p.script.parentStarted)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	p.script.childRequest = request
	p.script.mu.Unlock()
	select {
	case <-p.script.childStarted:
	default:
		close(p.script.childStarted)
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "Legacy child finished."})
}

func seedLegacyQueuedDelegation(ctx context.Context, runtime *core.Runtime, parent, childID, workspace string) error {
	wire, err := os.ReadFile(filepath.Join("testdata", "base_version_queued_child.json"))
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		return err
	}
	for name, value := range map[string]string{"id": childID, "parent_id": parent} {
		fields[name], err = json.Marshal(value)
		if err != nil {
			return err
		}
	}
	var requestFields map[string]json.RawMessage
	if err := json.Unmarshal(fields["request"], &requestFields); err != nil {
		return err
	}
	requestFields["parent_id"], err = json.Marshal(parent)
	if err != nil {
		return err
	}
	requestFields["prompt"], err = json.Marshal("Assignment: review\nObjective: Inspect the parser contract\nAcceptance criteria: Identify the blank-line behavior\nDeclared read scope: internal/parser\nParent objective: PARENT_PRIVATE_RECOVERY_MARKER\nDependency output: DEPENDENCY_PRIVATE_RECOVERY_MARKER STRUCTURED_PRIVATE_RECOVERY_MARKER\nDelegation rationale: old delegation rationale\n")
	if err != nil {
		return err
	}
	fields["request"], err = json.Marshal(requestFields)
	if err != nil {
		return err
	}
	childWire, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if err := runtime.Service.Work.Store.Put(ctx, "children", childID, json.RawMessage(childWire)); err != nil {
		return err
	}
	dependencyChildren := []execmod.Child{
		{ID: "dependency-raw-" + parent, ParentID: parent, Depth: 1, Name: "Find parser evidence", Mode: "durable", Status: execmod.ChildCompleted, Request: execmod.ChildRequest{ParentID: parent, Prompt: "find evidence"}, Outcome: execmod.Result{Text: "DEPENDENCY_PRIVATE_RECOVERY_MARKER"}},
		{ID: "dependency-structured-" + parent, ParentID: parent, Depth: 1, Name: "Find structured evidence", Mode: "durable", Status: execmod.ChildCompleted, Request: execmod.ChildRequest{ParentID: parent, Prompt: "find structured evidence"}, Outcome: execmod.Result{StructuredOutput: json.RawMessage(`{"private":"STRUCTURED_PRIVATE_RECOVERY_MARKER"}`)}},
	}
	for _, child := range dependencyChildren {
		if err := runtime.Service.Work.Store.Put(ctx, "children", child.ID, child); err != nil {
			return err
		}
	}
	plan := execmod.DelegationPlan{
		Workspace: workspace, RootID: parent, ParentID: parent, Revision: 1, Decision: "delegate", Reason: "review the parser contract",
		Nodes: []execmod.DelegationNode{
			{ID: "prerequisite", Objective: "Find parser evidence", Deliverable: "Select relevant evidence", Owner: "child", State: "accepted", ChildID: dependencyChildren[0].ID, Evidence: "selected parser evidence"},
			{ID: "structured", Objective: "Find structured evidence", Deliverable: "Select no additional evidence", Owner: "child", State: "accepted", ChildID: dependencyChildren[1].ID, Evidence: "selected evidence summary"},
			{ID: "review", Objective: "Inspect the parser contract", Deliverable: "Identify the blank-line behavior", Owner: "child", State: "queued", ChildID: childID, DependsOn: []string{"prerequisite", "structured"}, ReadScope: []string{"internal/parser"}},
		},
	}
	return runtime.Service.Work.Store.Put(ctx, "delegation_plans", parent, plan)
}

type parentRecoveryScript struct {
	mu            sync.Mutex
	rootID        string
	rootCalls     int
	childID       string
	childCalls    int
	childRequest  providers.StreamRequest
	childStarted  chan struct{}
	parentResumed chan struct{}
}

type parentRecoveryProvider struct {
	*providertest.FakeProvider
	script *parentRecoveryScript
}

func (parentRecoveryProvider) ID() string { return "openai" }

func (p parentRecoveryProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	rootID := p.script.rootID
	if request.Options.RunID != rootID {
		p.script.childID = request.Options.RunID
		p.script.childCalls++
		p.script.childRequest = request
		if p.script.childCalls == 1 {
			close(p.script.childStarted)
		}
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Recovered child result.")})
	}
	p.script.rootCalls++
	rootCalls := p.script.rootCalls
	p.script.mu.Unlock()
	if rootCalls == 1 {
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Parent checkpoint persisted."})
	}
	close(p.script.parentResumed)
	<-ctx.Done()
	return nil, ctx.Err()
}

type queuedBriefScript struct {
	mu           sync.Mutex
	work         *execmod.Work
	rootID       string
	rootTurn     int
	childID      string
	childCalls   int
	childRequest providers.StreamRequest
}

type queuedBriefProvider struct {
	*providertest.FakeProvider
	script *queuedBriefScript
}

func (queuedBriefProvider) ID() string { return "openai" }

func (p queuedBriefProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	rootID := p.script.rootID
	if request.Options.RunID != rootID {
		p.script.childCalls++
		p.script.childRequest = request
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Resumed the queued parser review.")})
	}
	turn := p.script.rootTurn
	p.script.rootTurn++
	p.script.mu.Unlock()
	switch turn {
	case 0:
		childID := coreAdmissionChildID(rootID, "review")
		wire, err := os.ReadFile(filepath.Join("testdata", "base_version_queued_child.json"))
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(wire, &fields); err != nil {
			return nil, err
		}
		fields["id"], err = json.Marshal(childID)
		if err != nil {
			return nil, err
		}
		fields["parent_id"], err = json.Marshal(rootID)
		if err != nil {
			return nil, err
		}
		var requestFields map[string]json.RawMessage
		if err := json.Unmarshal(fields["request"], &requestFields); err != nil {
			return nil, err
		}
		requestFields["parent_id"], err = json.Marshal(rootID)
		if err != nil {
			return nil, err
		}
		fields["request"], err = json.Marshal(requestFields)
		if err != nil {
			return nil, err
		}
		fixture, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		var child execmod.Child
		if err := json.Unmarshal(fixture, &child); err != nil {
			return nil, err
		}
		if err := p.script.work.Store.Put(ctx, "children", childID, json.RawMessage(fixture)); err != nil {
			return nil, err
		}
		p.script.mu.Lock()
		p.script.childID = childID
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("queued-brief-plan", "subagent_plan", `{"decision":"delegate","reason":"the new delegation rationale","nodes":[{"id":"review","objective":"Inspect the parser contract","deliverable":"Identify the blank-line behavior","owner":"child","read_scope":["internal/parser"]}]}`))
	case 1:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("queued-brief-wait", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "review")})))
	case 2:
		return fakeEvents(ctx, request, toolCall("queued-brief-accept", "subagent_review", `{"node_id":"review","decision":"accept","evidence":"confirmed parser contract"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The queued parser review was resumed and accepted."})
	}
}

func coreAdmissionChildID(parent, node string) string {
	sum := sha256.Sum256([]byte(parent + "\x00delegation:" + node))
	return "child-" + hex.EncodeToString(sum[:16])
}

type briefScript struct {
	mu            sync.Mutex
	work          *execmod.Work
	rootID        string
	rootTurn      int
	parentSession string
	boardShared   bool
	childRequests map[string]providers.StreamRequest
	childNodes    map[string]string
}

type briefProvider struct {
	*providertest.FakeProvider
	script *briefScript
}

func (briefProvider) ID() string { return "openai" }

func (p briefProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
		p.script.parentSession = request.Options.SessionID
	}
	rootID := p.script.rootID
	if request.Options.RunID != rootID {
		node := ""
		for _, candidate := range []string{"prerequisite", "sibling", "dependent"} {
			if strings.Contains(providerUserText(request), "Assignment: "+candidate+"\n") {
				node = candidate
			}
		}
		p.script.childRequests[request.Options.RunID] = request
		p.script.childNodes[request.Options.RunID] = node
		p.script.mu.Unlock()
		if node == "prerequisite" && !hasToolResult(request, "subagent_post") {
			return fakeEvents(ctx, request, toolCall("brief-board-post", "subagent_post", `{"kind":"finding","body":"The blank-line contract is accepted; preserve it."}`))
		}
		if node == "dependent" && !hasToolResult(request, "subagent_read") {
			return fakeEvents(ctx, request, toolCall("brief-board-read", "subagent_read", `{}`))
		}
		if node == "dependent" {
			if !strings.Contains(providerToolResult(request, "subagent_read"), "The blank-line contract is accepted; preserve it.") {
				return nil, errors.New("dependent child could not read the prerequisite's board finding")
			}
			p.script.mu.Lock()
			p.script.boardShared = true
			p.script.mu.Unlock()
		}
		if node == "prerequisite" {
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("PREREQUISITE_PRIVATE_RESULT_MARKER The parser ignores blank lines under the current contract.")})
		}
		if node == "sibling" {
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("SIBLING_PRIVATE_RESULT_MARKER private sibling analysis")})
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Dependent child result.")})
	}
	turn := p.script.rootTurn
	p.script.rootTurn++
	p.script.mu.Unlock()
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("brief-plan", "subagent_plan", `{"decision":"delegate","reason":"verify accepted parser evidence before compatibility review","nodes":[{"id":"prerequisite","objective":"Inspect the parser contract","deliverable":"Identify the blank-line behavior","owner":"child","read_scope":["docs"]},{"id":"sibling","objective":"Inspect a separate parser note","deliverable":"Report the note","owner":"child","read_scope":["docs"]},{"id":"dependent","objective":"Verify parser compatibility against the accepted finding","deliverable":"Confirm blank-line compatibility with a regression check","owner":"child","depends_on":["prerequisite","sibling"],"read_scope":["internal/parser"]}]}`))
	case 1, 3, 5:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		node := "prerequisite"
		if turn == 3 {
			node = "sibling"
		}
		if turn == 5 {
			node = "dependent"
		}
		return fakeEvents(ctx, request, toolCall("brief-wait-"+node, "subagent_wait", mustJSON(map[string]string{"id": childID(plan, node)})))
	case 2:
		return fakeEvents(ctx, request, toolCall("brief-accept-prerequisite", "subagent_review", `{"node_id":"prerequisite","decision":"accept","evidence":"docs/parser-contract.md confirms blank lines are ignored. $opera {\"password\":\"parent-password-secret\",\"token\":\"parent-token-secret\",\"secret\":\"parent-secret-secret\",\"api_key\":\"parent-api-key-secret\",\"authorization\":\"parent-authorization-secret\"}"}`))
	case 4:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		siblingID := childID(plan, "sibling")
		doc, err := p.script.work.Store.Get(ctx, "children", siblingID)
		if err != nil {
			return nil, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(doc.Data, &fields); err != nil {
			return nil, err
		}
		outcome, err := json.Marshal(execmod.Result{ID: siblingID, State: "completed", StructuredOutput: json.RawMessage(structuredChildResponse("SIBLING_STRUCTURED_PRIVATE_MARKER"))})
		if err != nil {
			return nil, err
		}
		fields["outcome"] = outcome
		updated, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		if err := p.script.work.Store.Put(ctx, "children", siblingID, json.RawMessage(updated)); err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("brief-accept-sibling", "subagent_review", `{"node_id":"sibling","decision":"accept","evidence":"the independent note was checked."}`))
	case 6:
		return fakeEvents(ctx, request, toolCall("brief-accept-dependent", "subagent_review", `{"node_id":"dependent","decision":"accept","evidence":"the compatibility regression preserves the accepted behavior."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The delegated parser review is complete."})
	}
}

func providerUserText(request providers.StreamRequest) string {
	var text strings.Builder
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			if block.Type == ai.ContentText {
				text.WriteString(block.Text)
				text.WriteByte('\n')
			}
		}
	}
	return text.String()
}

func providerToolResult(request providers.StreamRequest, name string) string {
	var text strings.Builder
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != name {
			continue
		}
		for _, block := range message.ToolResult.Content {
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
	}
	return text.String()
}

func childIDForNode(nodes map[string]string, node string) string {
	for id, candidate := range nodes {
		if candidate == node {
			return id
		}
	}
	return ""
}

func hasContextTool(tools []ai.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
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
	listedAttempt := provider.listedAttempt
	reviewAttempt := provider.reviewAttempt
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
	if listedAttempt == 0 || reviewAttempt != listedAttempt {
		t.Fatalf("subagent_review attempt = %d, subagent_list attempt = %d", reviewAttempt, listedAttempt)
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
	listedAttempt                uint64
	reviewAttempt                uint64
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
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("The replacement completed the verified fixture check.")})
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
			strings.Contains(guidance, "subagent_retry") && strings.Contains(guidance, "subagent_takeover")
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("list-failed-child", "subagent_list", `{}`))
	case 4:
		childID := toolResultChildID(request, "subagent_list")
		attempt := toolResultChildAttempt(request, "subagent_list", childID)
		p.mu.Lock()
		p.sawFailedChildInList = toolResultContains(request, "subagent_list", "failed") && toolResultContains(request, "subagent_list", "scripted child provider failure")
		p.listedAttempt = attempt
		p.mu.Unlock()
		if childID == "" || attempt == 0 {
			return nil, errors.New("subagent_list did not return the failed child's ID")
		}
		return fakeEvents(ctx, request, toolCall("wait-failed-child", "subagent_wait", mustJSON(map[string]string{"id": childID})))
	case 5:
		p.mu.Lock()
		p.sawFailedChildWait = toolResultContains(request, "subagent_wait", "failed") && toolResultContains(request, "subagent_wait", "scripted child provider failure")
		attempt := p.listedAttempt
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("reject-failed-child", "subagent_review", mustJSON(map[string]any{
			"node_id": "failed-assignment", "attempt": attempt, "decision": "reject", "evidence": "child execution failed; do not use it as evidence",
		})))
	case 6:
		p.mu.Lock()
		p.sawRejectedBeforeReplacement = toolResultContains(request, "subagent_review", "rejected")
		p.reviewAttempt = toolCallAttempt(request, "subagent_review", "failed-assignment")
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
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Child findings are ready for review.")})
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

func toolResultFirstBlockText(request providers.StreamRequest, tool string) string {
	for i := len(request.Context.Messages) - 1; i >= 0; i-- {
		message := request.Context.Messages[i]
		if message.ToolResult == nil || message.ToolResult.ToolName != tool || len(message.ToolResult.Content) == 0 {
			continue
		}
		return message.ToolResult.Content[0].Text
	}
	return ""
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

func toolResultChildAttempt(request providers.StreamRequest, tool, childID string) uint64 {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != tool {
			continue
		}
		for _, block := range message.ToolResult.Content {
			var children []struct {
				ID      string `json:"id"`
				Attempt uint64 `json:"attempt"`
			}
			if json.Unmarshal([]byte(block.Text), &children) != nil {
				continue
			}
			for _, child := range children {
				if child.ID == childID {
					return child.Attempt
				}
			}
		}
	}
	return 0
}

func toolCallAttempt(request providers.StreamRequest, tool, nodeID string) uint64 {
	for _, message := range request.Context.Messages {
		for _, call := range message.ToolCalls {
			if call.Name != tool {
				continue
			}
			var input struct {
				NodeID  string `json:"node_id"`
				Attempt uint64 `json:"attempt"`
			}
			if json.Unmarshal(call.Arguments, &input) == nil && input.NodeID == nodeID {
				return input.Attempt
			}
		}
	}
	return 0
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
	return p.reply(ctx, request, ai.TextDelta{Text: structuredChildResponse("Node " + assignment + " returned a concrete result and evidence.")})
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
	return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Completed " + assignment + " with a concrete result.")})
}

func toolCall(id, name, arguments string) ai.Event {
	return ai.ToolCallEvent{ContentIndex: 0, ToolCall: ai.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)}, Complete: true}
}

func structuredChildResponse(summary string) string {
	raw, _ := json.Marshal(struct {
		Status   string   `json:"status"`
		Summary  string   `json:"summary"`
		Findings []string `json:"findings"`
		Evidence []string `json:"evidence"`
	}{Status: "ready_for_review", Summary: summary, Findings: []string{}, Evidence: []string{"scripted provider verified the assigned result"}})
	return string(raw)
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
	root               string
	turn               int
	sawArchivedReview  bool
	sawArchivedListing bool
	sawSynthesis       bool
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
					if !hasToolResult(r, "read_file") {
						return fakeEvents(ctx, r, toolCall("file", "read_file", `{"path":"review.txt"}`))
					}
					return fakeEvents(ctx, r, ai.TextDelta{Text: structuredChildResponse("Read the assigned review file.")})
				}
			}
		}
		return fakeEvents(ctx, r, ai.TextDelta{Text: structuredChildResponse("Unrelated response.")})
	}
	synthesisEvidence := childSynthesisEvidence(r)
	if synthesisEvidence != "" {
		p.sawSynthesis = true
		if strings.Contains(synthesisEvidence, "Unrelated response.") {
			return nil, errors.New("rejected child result leaked into parent synthesis")
		}
		if !strings.Contains(synthesisEvidence, "Read the assigned review file.") {
			return nil, errors.New("accepted child result was missing from parent synthesis")
		}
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
		return fakeEvents(ctx, r, toolCall("plan-"+id, "subagent_plan", fmt.Sprintf(`{"decision":"delegate","reason":"review worktree","nodes":[{"id":"%s","owner":"child","objective":"Review worktree","deliverable":"Review file contents","read_scope":["."]}]}`, id)))
	case 3:
		return fakeEvents(ctx, r, toolCall("reject", "subagent_review", `{"node_id":"standards","decision":"reject","evidence":"unrelated response"}`))
	case 6:
		return fakeEvents(ctx, r, toolCall("list-after-replan", "subagent_list", `{}`))
	case 7:
		return fakeEvents(ctx, r, toolCall("repeat-reject", "subagent_review", `{"node_id":"standards","attempt":1,"decision":"reject","evidence":"unrelated response"}`))
	case 8:
		return fakeEvents(ctx, r, ai.TextDelta{Text: "Wait for the replacement result before reviewing it."})
	case 9:
		if !hasArchivedReviewResult(r, "standards", "retry") || !hasArchivedChildListing(r, "standards", "retry") {
			return nil, errors.New("repeated archived review or child listing omitted history/current attempt state")
		}
		p.sawArchivedReview = true
		p.sawArchivedListing = true
		return fakeEvents(ctx, r, toolCall("accept", "subagent_review", `{"node_id":"retry","decision":"accept","evidence":"verified status"}`))
	default:
		return fakeEvents(ctx, r, ai.TextDelta{Text: "Reporting review progress."})
	}
}

func childSynthesisEvidence(request providers.StreamRequest) string {
	for _, message := range request.Context.Messages {
		for _, block := range message.Content {
			if strings.Contains(block.Text, "Opera child evidence ") {
				return block.Text
			}
		}
	}
	return ""
}

func hasArchivedReviewResult(request providers.StreamRequest, archivedID, currentID string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_review" {
			continue
		}
		raw := message.ToolResult.Details
		if len(raw) == 0 && len(message.ToolResult.Content) > 0 {
			raw = json.RawMessage(message.ToolResult.Content[0].Text)
		}
		var plan execmod.DelegationPlan
		if json.Unmarshal(raw, &plan) != nil {
			continue
		}
		archived := false
		for _, node := range plan.RejectedHistory {
			if node.ID == archivedID && node.SupersededBy == currentID {
				archived = true
				break
			}
		}
		if !archived {
			continue
		}
		for _, node := range plan.Nodes {
			if node.ID == currentID {
				return true
			}
		}
	}
	return false
}

func hasArchivedChildListing(request providers.StreamRequest, archivedNodeID, currentNodeID string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_list" {
			continue
		}
		raw := message.ToolResult.Details
		if len(raw) == 0 && len(message.ToolResult.Content) > 0 {
			raw = json.RawMessage(message.ToolResult.Content[0].Text)
		}
		var children []json.RawMessage
		if json.Unmarshal(raw, &children) != nil {
			continue
		}
		for _, rawChild := range children {
			var child struct {
				NodeID         string `json:"node_id"`
				RunState       string `json:"run_state"`
				DeliveryState  string `json:"delivery_state"`
				ReviewDecision string `json:"review_decision"`
				Archived       bool   `json:"archived"`
				CurrentNodeID  string `json:"current_node_id"`
				CurrentAttempt uint64 `json:"current_attempt"`
			}
			if json.Unmarshal(rawChild, &child) != nil {
				continue
			}
			if child.NodeID == archivedNodeID && child.RunState == "completed" && child.DeliveryState == "ready_for_review" && child.ReviewDecision == "rejected" && child.Archived && child.CurrentNodeID == currentNodeID && child.CurrentAttempt > 0 {
				return !strings.Contains(string(rawChild), "Unrelated response.")
			}
		}
	}
	return false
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
	if !p.sawArchivedReview {
		t.Fatal("scripted provider did not receive the archived rejection and current attempt after repeating its review")
	}
	if !p.sawArchivedListing {
		t.Fatal("scripted provider did not receive archived run/delivery state from subagent_list")
	}
	if !p.sawSynthesis {
		t.Fatal("scripted provider did not receive final child evidence for synthesis")
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil || len(plan.Nodes) != 1 || plan.Nodes[0].ID != "retry" || plan.Nodes[0].State != "accepted" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if len(plan.RejectedHistory) != 1 || plan.RejectedHistory[0].Rejected != "unrelated response" || plan.RejectedHistory[0].ChildID == plan.Nodes[0].ChildID {
		t.Fatalf("rejection history: %+v", plan.RejectedHistory)
	}
	if plan.RejectedHistory[0].SupersededBy != "retry" {
		t.Fatalf("archived rejection points to %q, want current node retry", plan.RejectedHistory[0].SupersededBy)
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	rejectedResultPresent := false
	for _, child := range children {
		if child.ID != plan.RejectedHistory[0].ChildID {
			continue
		}
		rawChild, err := json.Marshal(child)
		if err != nil {
			t.Fatal(err)
		}
		rejectedResultPresent = strings.Contains(string(rawChild), "Unrelated response.")
	}
	if !rejectedResultPresent {
		t.Fatalf("fixture did not persist the rejected child content needed to check planned subagent_list redaction: %+v", children)
	}
	inspection, err := runtime.Service.InspectRecords(ctx, result.ID, "supervision", execmod.InspectFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var supervision execmod.SupervisionSnapshot
	if err := json.Unmarshal(inspection, &supervision); err != nil {
		t.Fatal(err)
	}
	if supervision.Plan == nil || supervision.Plan.State != "accepted" || len(supervision.Assignments) != 2 {
		t.Fatalf("public supervision inspection omitted archive history: %+v", supervision)
	}
	archived := supervision.Assignments[0]
	if archived.NodeID != "standards" || archived.State != "rejected" || archived.RunState != "completed" || archived.DeliveryState != "ready_for_review" || archived.ReviewDecision != "rejected" || !archived.Archived || archived.CurrentNodeID != "retry" {
		t.Fatalf("public supervision archive = %+v", archived)
	}
	workSnapshot, modelSupervision, err := execmod.LoadWorkContext(ctx, runtime.Service.Work, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	modelState := execmod.DeriveTaskState(workSnapshot, modelSupervision, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 1)
	rejectedSummary := strings.Join(modelState.RejectedAttempts, " ")
	acceptedSummary := strings.Join(modelState.AcceptedOutcomes, " ")
	if !strings.Contains(rejectedSummary, "standards") || !strings.Contains(rejectedSummary, "archived") || !strings.Contains(rejectedSummary, "retry") {
		t.Fatalf("model state omitted rejected archive/current attempt: %+v", modelState)
	}
	if !strings.Contains(acceptedSummary, "retry") || strings.Contains(acceptedSummary, "unrelated response") {
		t.Fatalf("model state mixed rejected evidence into accepted outcomes: %+v", modelState)
	}
	if got := runToolErrors(ctx, runtime, plan.Nodes[0].ChildID); !strings.Contains(got, "read_file: error=false") || !strings.Contains(got, "review-evidence") {
		t.Fatalf("child status: %s", got)
	}
}

type takeoverScriptProvider struct {
	*providertest.FakeProvider
	mu                          sync.Mutex
	root                        string
	rootTurn                    int
	childCalls                  int
	sawBlockedAttempt           bool
	sawParentTakeover           bool
	sawParentRead               bool
	sawExplicitParentAcceptance bool
	sawDependentRun             bool
	sawDependentAcceptance      bool
	dependentRunID              string
	stallAfterTakeover          bool
	resumeStalledTakeover       bool
}

func (p *takeoverScriptProvider) ID() string { return "openai" }

func (p *takeoverScriptProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.root == "" {
		p.root = request.Options.RunID
	}
	if request.Options.RunID != p.root {
		p.childCalls++
		childCall := p.childCalls
		if childCall == 2 {
			p.sawDependentRun = true
			p.dependentRunID = request.Options.RunID
		}
		p.mu.Unlock()
		if childCall == 1 {
			return nil, errors.New("scripted child provider failure")
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Dependent verification completed.")})
	}
	turn := p.rootTurn
	p.rootTurn++
	p.mu.Unlock()

	if turn == 5 {
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Can I finish the review?"})
	}
	if turn == 6 {
		if !strings.Contains(requestText(request), `Continue parent-owned assignments "repair" (attempt 2)`) {
			return nil, errors.New("completion guidance did not identify the current parent-owned attempt")
		}
	}
	if p.stallAfterTakeover && turn >= 6 {
		switch turn {
		case 6, 9:
			return fakeEvents(ctx, request, toolCall(fmt.Sprintf("stall-list-%d", turn), "subagent_list", `{}`))
		case 7, 10:
			for i := len(request.Context.Messages) - 1; i >= 0; i-- {
				message := request.Context.Messages[i]
				if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_list" {
					continue
				}
				var snapshot execmod.SupervisionSnapshot
				if len(message.ToolResult.Content) == 0 || json.Unmarshal([]byte(message.ToolResult.Content[0].Text), &snapshot) != nil || len(snapshot.Assignments) == 0 || snapshot.Assignments[0].AssignmentOwner != "parent" || snapshot.Assignments[0].Archived || snapshot.Assignments[0].Attempt != 2 {
					return nil, errors.New("subagent_list did not lead with current parent work")
				}
				break
			}
			return fakeEvents(ctx, request, toolCall(fmt.Sprintf("stall-wait-%d", turn), "subagent_wait", `{}`))
		case 8, 11:
			return fakeEvents(ctx, request, ai.TextDelta{Text: "Waiting produced no new child results. Can I finish now?"})
		default:
			return nil, errors.New("the runner continued beyond the completion progress limit")
		}
	}
	if p.resumeStalledTakeover && turn >= 12 {
		turn -= 7
	} else if turn >= 6 {
		turn--
	}

	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("plan", "subagent_plan", `{"decision":"delegate","reason":"repair then verify","nodes":[{"id":"repair","objective":"Repair the finding locally","deliverable":"A verified repair","owner":"child","read_scope":["docs"]},{"id":"verify","objective":"Verify the parent repair","deliverable":"A verified result","owner":"child","depends_on":["repair"],"read_scope":["docs"]}]}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("wait-initial", "subagent_wait", `{}`))
	case 2:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Inspect the blocked child and continue the assignment."})
	case 3:
		return fakeEvents(ctx, request, toolCall("list-blocked-child", "subagent_list", `{}`))
	case 4:
		item, ok := takeoverChildResult(request, "repair")
		if !ok || item.Owner != "child" || item.DeliveryState != "failure" || item.Attempt != 1 || item.Revision == 0 {
			return nil, fmt.Errorf("subagent_list omitted the blocked assignment, attempt, or plan revision: %+v", item)
		}
		p.mu.Lock()
		p.sawBlockedAttempt = true
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("takeover-repair", "subagent_takeover", mustJSON(map[string]any{
			"node_id": "repair", "revision": item.Revision, "attempt": item.Attempt,
		})))
	case 5:
		return fakeEvents(ctx, request, toolCall("read-parent-fixture", "read_file", `{"path":"takeover-fixture.txt"}`))
	case 6:
		if !toolResultContains(request, "read_file", "parent takeover evidence") || !toolResultContains(request, "subagent_takeover", `"owner":"parent"`) || !toolResultContains(request, "subagent_takeover", `"state":"pending"`) {
			return nil, errors.New("parent did not inspect evidence or takeover did not keep the dependency pending")
		}
		p.mu.Lock()
		p.sawParentTakeover = true
		p.sawParentRead = true
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("accept-parent-attempt", "subagent_review", `{"node_id":"repair","attempt":2,"decision":"accept","evidence":"The parent inspected takeover-fixture.txt and verified the repair."}`))
	case 7:
		return fakeEvents(ctx, request, toolCall("list-dependent", "subagent_list", `{}`))
	case 8:
		item, ok := takeoverChildResult(request, "verify")
		if !ok || item.Owner != "child" || item.Revision == 0 {
			return nil, fmt.Errorf("dependent child was not admitted after explicit acceptance: %+v", item)
		}
		p.mu.Lock()
		p.sawExplicitParentAcceptance = toolResultContains(request, "subagent_review", `"state":"accepted"`)
		p.dependentRunID = item.ID
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("wait-dependent", "subagent_wait", mustJSON(map[string]string{"id": item.ID})))
	case 9:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The dependent verification has settled."})
	case 10:
		return fakeEvents(ctx, request, toolCall("accept-dependent", "subagent_review", `{"node_id":"verify","attempt":1,"decision":"accept","evidence":"The dependent scripted verification completed."}`))
	case 11:
		p.mu.Lock()
		p.sawDependentAcceptance = toolResultContains(request, "subagent_review", `"state":"accepted"`)
		p.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The parent takeover and explicit dependency acceptance are complete."})
	case 12:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The accepted dependent result was inspected and the task is complete."})
	default:
		return nil, fmt.Errorf("unexpected parent provider turn %d: %s", turn, requestText(request))
	}
}

type takeoverChildSummary struct {
	ID            string `json:"id"`
	Attempt       uint64 `json:"attempt"`
	NodeID        string `json:"node_id"`
	Owner         string `json:"assignment_owner"`
	DeliveryState string `json:"delivery_state"`
	Revision      uint64 `json:"plan_revision"`
	Archived      bool   `json:"archived"`
}

func takeoverChildResult(request providers.StreamRequest, nodeID string) (takeoverChildSummary, bool) {
	for i := len(request.Context.Messages) - 1; i >= 0; i-- {
		message := request.Context.Messages[i]
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_list" {
			continue
		}
		for _, block := range message.ToolResult.Content {
			var children []takeoverChildSummary
			if json.Unmarshal([]byte(block.Text), &children) != nil {
				continue
			}
			var current takeoverChildSummary
			found := false
			for _, child := range children {
				if child.NodeID != nodeID {
					continue
				}
				if !found || current.Archived && !child.Archived || current.Archived == child.Archived && child.Attempt > current.Attempt {
					current = child
					found = true
				}
			}
			if found {
				return current, true
			}
		}
	}
	return takeoverChildSummary{}, false
}

type compactionRecoveryProvider struct {
	*providertest.FakeProvider
	mu                           sync.Mutex
	root                         string
	parentTurn                   int
	childCalls                   int
	compactionCalls              int
	compactionAfterTwoRejects    bool
	sawPostCompactionPlan        bool
	sawTakeoverAndAuthorizedRead bool
	parentInputTokens            []int64
	work                         *execmod.Work
}

func (p *compactionRecoveryProvider) ID() string { return "openai" }

func (p *compactionRecoveryProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	if strings.HasPrefix(request.Options.SessionID, "compaction-") {
		p.mu.Lock()
		p.compactionCalls++
		root := p.root
		p.mu.Unlock()
		if p.work != nil && root != "" {
			plan, err := p.work.GetDelegationPlan(ctx, root)
			if err == nil {
				for _, node := range plan.Nodes {
					if node.ID == "repair" && rejectedAttemptCount(node) >= 2 && node.State == "rejected" {
						p.mu.Lock()
						p.compactionAfterTwoRejects = true
						p.mu.Unlock()
					}
				}
			}
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "## Decisions and evidence\nTwo child deliveries were rejected. Recover the durable delegation plan before continuing integration.\n\n## Outcomes and open questions\nThe current assignment still needs parent takeover, authorized file inspection, and explicit acceptance."})
	}
	p.mu.Lock()
	if p.root == "" {
		p.root = request.Options.RunID
	}
	if request.Options.RunID != p.root {
		node := compactionRecoveryAssignment(request)
		if node == "" {
			p.mu.Unlock()
			return nil, errors.New("child request did not preserve its delegation node identity")
		}
		if node == "baseline" {
			p.mu.Unlock()
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("The baseline finding is verified and ready for parent review.")})
		}
		p.childCalls++
		attempt := p.childCalls
		p.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse(fmt.Sprintf("Inadequate delivery attempt %d.", attempt))})
	}
	turn := p.parentTurn
	p.parentTurn++
	p.parentInputTokens = append(p.parentInputTokens, providers.EstimateTokens(request.Context))
	p.mu.Unlock()
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("plan-repair", "subagent_plan", `{"decision":"delegate","reason":"delegate independent findings and preserve parent integration","nodes":[{"id":"baseline","objective":"Inspect the existing parser contract","deliverable":"A verified parser contract finding","owner":"child","read_scope":["."]},{"id":"repair","objective":"Review the current parser repair","deliverable":"A verified parser repair","owner":"child","read_scope":["."]}]}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("wait-first-deliveries", "subagent_wait", `{}`))
	case 2:
		return fakeEvents(ctx, request, toolCall("list-first-deliveries", "subagent_list", `{}`))
	case 3:
		baseline, ok := takeoverChildResult(request, "baseline")
		if !ok || baseline.Attempt != 1 || baseline.Owner != "child" {
			return nil, fmt.Errorf("accepted baseline finding was not current and reviewable: %+v", baseline)
		}
		return fakeEvents(ctx, request, toolCall("accept-baseline", "subagent_review", `{"node_id":"baseline","attempt":1,"decision":"accept","evidence":"I reviewed the baseline parser contract finding and confirmed it."}`))
	case 4:
		first, ok := takeoverChildResult(request, "repair")
		if !ok || first.Attempt != 1 || first.Revision != 1 || first.Owner != "child" {
			return nil, fmt.Errorf("first delivery was not current and reviewable: %+v", first)
		}
		return fakeEvents(ctx, request, toolCall("reject-first-delivery", "subagent_review", mustJSON(map[string]any{
			"node_id": "repair", "attempt": 1, "decision": "reject", "evidence": strings.Repeat("The delivery lacks the requested verification. ", 80),
		})))
	case 5:
		return fakeEvents(ctx, request, toolCall("retry-repair", "subagent_retry", `{"node_id":"repair","revision":1,"attempt":1,"correction":"Verify the parser behavior against the parent task and include concrete evidence."}`))
	case 6:
		return fakeEvents(ctx, request, toolCall("wait-second-delivery", "subagent_wait", `{}`))
	case 7:
		return fakeEvents(ctx, request, toolCall("list-second-delivery", "subagent_list", `{}`))
	case 8:
		second, ok := takeoverChildResult(request, "repair")
		if !ok || second.Attempt != 2 || second.Revision != 2 || second.Owner != "child" {
			return nil, fmt.Errorf("second delivery was not current and reviewable: %+v; list result: %s; retry result: %s", second, toolResultContents(request, "subagent_list"), toolResultContents(request, "subagent_retry"))
		}
		return fakeEvents(ctx, request, toolCall("reject-second-delivery", "subagent_review", mustJSON(map[string]any{
			"node_id": "repair", "attempt": 2, "decision": "reject", "evidence": strings.Repeat("The revised delivery still lacks verification. ", 80),
		})))
	case 9:
		return fakeEvents(ctx, request, ai.TextDelta{Text: strings.Repeat("Parent integration remains pending while the current assignment requires supervision. ", 1600)})
	case 10, 11, 12, 13:
		p.mu.Lock()
		compacted := p.compactionAfterTwoRejects
		p.mu.Unlock()
		snapshot, hasSnapshot := supervisionToolSnapshot(request)
		if compacted && hasSnapshot && snapshot.Plan.Revision == 2 && snapshot.Plan.State == "blocked" {
			var active *execmod.SupervisionAssignment
			archived := 0
			for i := range snapshot.Assignments {
				assignment := &snapshot.Assignments[i]
				if assignment.Archived {
					if assignment.State != "rejected" || assignment.CurrentNodeID != "repair" || assignment.CurrentAttempt != 2 || assignment.NextAction != "inspect_history_and_current_attempt" {
						return nil, fmt.Errorf("historical rejected attempt is not audit-only: %+v", *assignment)
					}
					archived++
				} else if assignment.NodeID == "repair" {
					active = assignment
				}
			}
			baselineAccepted := false
			for _, assignment := range snapshot.Assignments {
				baselineAccepted = baselineAccepted || !assignment.Archived && assignment.NodeID == "baseline" && assignment.State == "accepted"
			}
			if archived != 1 || active == nil || active.State != "rejected" || active.Attempt != 2 || active.NextAction != "takeover_preferred_or_change_retry_strategy" || !baselineAccepted {
				return nil, fmt.Errorf("current and historical attempts were not separated after compaction: %+v", snapshot.Assignments)
			}
			p.mu.Lock()
			p.sawPostCompactionPlan = true
			p.mu.Unlock()
			return fakeEvents(ctx, request, toolCall("takeover-repair-after-compaction", "subagent_takeover", mustJSON(map[string]any{
				"node_id": "repair", "revision": snapshot.Plan.Revision, "attempt": active.Attempt,
			})))
		}
		return fakeEvents(ctx, request, toolCall(fmt.Sprintf("list-after-compaction-%d", turn), "subagent_list", `{}`))
	case 14:
		if !toolResultContains(request, "subagent_takeover", `"owner":"parent"`) || !toolResultContains(request, "subagent_takeover", `"attempt":3`) {
			snapshot, hasSnapshot := supervisionToolSnapshot(request)
			p.mu.Lock()
			compactionAfterRejects := p.compactionAfterTwoRejects
			p.mu.Unlock()
			return nil, fmt.Errorf("takeover after compaction did not advance the same assignment: compaction=%v snapshot=%+v found=%v", compactionAfterRejects, snapshot, hasSnapshot)
		}
		return fakeEvents(ctx, request, toolCall("read-authorized-parser", "read_file", `{"path":"takeover-fixture.txt"}`))
	case 15:
		if !successfulToolResultContains(request, "read_file", "parent takeover evidence") {
			return nil, fmt.Errorf("parent takeover could not read the changed file: %s", toolResultContents(request, "read_file"))
		}
		return fakeEvents(ctx, request, toolCall("verify-authorized-parser", "read_file", `{"path":"takeover-fixture.txt"}`))
	case 16:
		if !toolResultContains(request, "read_file", "parent takeover evidence") {
			return nil, errors.New("parent takeover could not read its authorized workspace evidence")
		}
		p.mu.Lock()
		p.sawTakeoverAndAuthorizedRead = true
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("accept-parent-repair", "subagent_review", `{"node_id":"repair","attempt":3,"decision":"accept","evidence":"I inspected takeover-fixture.txt and verified the parent-owned repair."}`))
	case 17, 18:
		synthesis := childSynthesisEvidence(request)
		if strings.Contains(synthesis, "Inadequate delivery") {
			return nil, fmt.Errorf("superseded rejected delivery entered active synthesis: %q", synthesis)
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The parent verified and completed the takeover assignment."})
	default:
		return nil, fmt.Errorf("unexpected compaction recovery provider turn %d", turn)
	}
}

func supervisionToolSnapshot(request providers.StreamRequest) (execmod.SupervisionSnapshot, bool) {
	for i := len(request.Context.Messages) - 1; i >= 0; i-- {
		message := request.Context.Messages[i]
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_list" {
			continue
		}
		for _, block := range message.ToolResult.Content {
			var snapshot execmod.SupervisionSnapshot
			if json.Unmarshal([]byte(block.Text), &snapshot) == nil && snapshot.Plan != nil {
				return snapshot, true
			}
		}
	}
	return execmod.SupervisionSnapshot{}, false
}

func compactionRecoveryAssignment(request providers.StreamRequest) string {
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			for _, node := range []string{"baseline", "repair"} {
				if strings.Contains(block.Text, "Assignment: "+node+"\n") {
					return node
				}
			}
		}
	}
	return ""
}

func toolResultContents(request providers.StreamRequest, name string) string {
	var contents []string
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != name {
			continue
		}
		for _, block := range message.ToolResult.Content {
			contents = append(contents, block.Text)
		}
	}
	return strings.Join(contents, "\n")
}

func successfulToolResultContains(request providers.StreamRequest, name, content string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != name || message.ToolResult.IsError {
			continue
		}
		for _, block := range message.ToolResult.Content {
			if strings.Contains(block.Text, content) {
				return true
			}
		}
	}
	return false
}

func rejectedAttemptCount(node execmod.DelegationNode) int {
	count := 0
	for _, attempt := range node.History {
		if attempt.State == "rejected" {
			count++
		}
	}
	if node.State == "rejected" {
		count++
	}
	return count
}

func TestDelegationRecoveryAfterCompactionRejectsTwiceAndTakesOver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cfg := configuration(t)
	cfg.Values["limits.context_tokens"] = config.Value{Value: 48000, Source: "test"}
	if out, err := exec.CommandContext(ctx, "git", "init", "-q", cfg.Paths.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	fixture := filepath.Join(cfg.Paths.Workspace, "takeover-fixture.txt")
	if err := os.WriteFile(fixture, []byte("baseline parser value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", cfg.Paths.Workspace, "add", "--", "takeover-fixture.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %s %v", out, err)
	}
	if err := os.WriteFile(fixture, []byte("parent takeover evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	provider := &compactionRecoveryProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	provider.work = runtime.Service.Work
	prompt := "Review the parser repair and preserve the existing contract."
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: prompt}, nil)
	if err != nil || result.ExitCode != 0 {
		provider.mu.Lock()
		compactionCalls := provider.compactionCalls
		inputs := append([]int64(nil), provider.parentInputTokens...)
		provider.mu.Unlock()
		t.Fatalf("compaction recovery run = %+v, %v; compaction calls=%d parent inputs=%v", result, err, compactionCalls, inputs)
	}
	provider.mu.Lock()
	compactionCalls := provider.compactionCalls
	compactedAfterTwoRejects := provider.compactionAfterTwoRejects
	sawPostCompactionPlan := provider.sawPostCompactionPlan
	sawTakeoverAndRead := provider.sawTakeoverAndAuthorizedRead
	provider.mu.Unlock()
	if compactionCalls == 0 || !compactedAfterTwoRejects || !sawPostCompactionPlan || !sawTakeoverAndRead {
		t.Fatalf("recovery coverage: compactions=%d after_two_rejections=%v current_plan=%v takeover_and_read=%v", compactionCalls, compactedAfterTwoRejects, sawPostCompactionPlan, sawTakeoverAndRead)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil || len(plan.Nodes) != 2 {
		t.Fatalf("recovered delegation plan = %+v, %v", plan, err)
	}
	var node, baseline execmod.DelegationNode
	for _, candidate := range plan.Nodes {
		if candidate.ID == "repair" {
			node = candidate
		} else if candidate.ID == "baseline" {
			baseline = candidate
		}
	}
	if node.ID != "repair" || node.Owner != "parent" || node.State != "accepted" || node.Attempt != 3 || len(node.History) != 2 || node.ChildID != "" {
		t.Fatalf("takeover did not preserve assignment identity and both rejected attempts: %+v", node)
	}
	if baseline.ID != "baseline" || baseline.State != "accepted" || baseline.Evidence == "" {
		t.Fatalf("accepted baseline node was not preserved across compaction and takeover: %+v", baseline)
	}
	for i, attempt := range node.History {
		if attempt.Attempt != uint64(i+1) || attempt.State != "rejected" || attempt.ChildID == "" || !strings.Contains(attempt.Rejected, "delivery") {
			t.Fatalf("historical rejection %d was not retained: %+v", i+1, attempt)
		}
	}
	children, err := runtime.Service.Work.Children(ctx, result.ID)
	if err != nil || len(children) != 3 {
		t.Fatalf("child audit records = %+v, %v", children, err)
	}
	rejectedChildren := 0
	baselineChild := false
	for _, child := range children {
		if strings.Contains(child.Outcome.Text, "Inadequate delivery attempt") {
			rejectedChildren++
		} else if strings.Contains(child.Outcome.Text, "baseline finding") {
			baselineChild = true
		} else {
			t.Fatalf("rejected child result was not preserved in history: %+v", child)
		}
	}
	if rejectedChildren != 2 || !baselineChild {
		t.Fatalf("rejected child audit and accepted baseline records = rejected %d, baseline %v", rejectedChildren, baselineChild)
	}
	snapshot, err := runtime.Service.Work.Supervision(ctx, result.ID)
	if err != nil || snapshot.Plan == nil || snapshot.Plan.State != "accepted" || len(snapshot.Assignments) != 4 {
		t.Fatalf("final supervision projection = %+v, %v", snapshot, err)
	}
	for _, assignment := range snapshot.Assignments {
		if assignment.Archived && (assignment.State != "rejected" || assignment.CurrentNodeID != "repair" || assignment.CurrentAttempt != 3 || assignment.NextAction != "inspect_history_and_current_attempt") {
			t.Fatalf("final supervision lost archived audit state: %+v", assignment)
		}
	}
	command, err := runtime.Command(ctx, "/agents "+result.ID)
	if err != nil {
		t.Fatal(err)
	}
	var commandSnapshot execmod.SupervisionSnapshot
	if err := json.Unmarshal([]byte(command), &commandSnapshot); err != nil {
		t.Fatalf("decode CLI /agents projection: %v", err)
	}
	expectedSnapshot, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	actualSnapshot, err := json.Marshal(commandSnapshot)
	if err != nil || string(actualSnapshot) != string(expectedSnapshot) {
		t.Fatalf("CLI /agents projection diverged from canonical supervision: %s %v", command, err)
	}
	manifests, err := runtime.Service.ContextArchive.Store.ListManifests(ctx)
	if err != nil {
		t.Fatalf("list context manifests: %v", err)
	}
	var rootManifest *summarizer.Manifest
	for i := range manifests {
		if manifests[i].Scope.Workspace == cfg.Paths.Workspace && manifests[i].HeadRun == result.ID {
			rootManifest = &manifests[i]
			break
		}
	}
	if rootManifest == nil || rootManifest.Boundary.PrefixCount == 0 || rootManifest.Summary.Content() == "" {
		t.Fatalf("runner did not publish a root compaction summary: %+v", manifests)
	}
	acceptedOutcomes := strings.Join(rootManifest.Task.AcceptedOutcomes, "\n")
	if rootManifest.Task.Attempt < 2 || len(rootManifest.Task.RejectedAttempts) != 2 || !strings.Contains(acceptedOutcomes, "baseline") {
		t.Fatalf("compacted task state did not preserve current attempt and both rejections: %+v", rootManifest.Task)
	}
	for _, outcome := range append(slices.Clone(rootManifest.Task.AcceptedOutcomes), rootManifest.Task.ConfirmedDecisions...) {
		if strings.Contains(outcome, "Inadequate delivery") || strings.Contains(outcome, "child-") {
			t.Fatalf("rejected delivery leaked into compacted synthesis: %q", outcome)
		}
	}
}

func TestParentTakesOverAndAcceptsAssignmentThroughExecute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := configuration(t)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "takeover-fixture.txt"), []byte("parent takeover evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	provider := &takeoverScriptProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "delegate repair then verify"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("takeover flow did not complete: result=%+v err=%v", result, err)
	}
	provider.mu.Lock()
	sawBlockedAttempt := provider.sawBlockedAttempt
	sawParentTakeover := provider.sawParentTakeover
	sawParentRead := provider.sawParentRead
	sawExplicitParentAcceptance := provider.sawExplicitParentAcceptance
	sawDependentRun := provider.sawDependentRun
	sawDependentAcceptance := provider.sawDependentAcceptance
	provider.mu.Unlock()
	if !sawBlockedAttempt || !sawParentTakeover || !sawParentRead || !sawExplicitParentAcceptance || !sawDependentRun || !sawDependentAcceptance {
		t.Fatalf("scripted service missed takeover or acceptance: blocked=%v takeover=%v read=%v accepted=%v dependent=%v dependentAccepted=%v", sawBlockedAttempt, sawParentTakeover, sawParentRead, sawExplicitParentAcceptance, sawDependentRun, sawDependentAcceptance)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	repair, repairFound := findDelegationNode(plan, "repair")
	verify, verifyFound := findDelegationNode(plan, "verify")
	if !repairFound || !verifyFound || repair.Owner != "parent" || repair.State != "accepted" || repair.Attempt != 2 || len(repair.History) != 1 || repair.History[0].ChildID == "" || repair.ChildID != "" {
		t.Fatalf("parent-owned assignment lost identity or archived attempt: %+v", repair)
	}
	if verify.Owner != "child" || verify.State != "accepted" || verify.ChildID == "" {
		t.Fatalf("dependent assignment was not released and accepted: %+v", verify)
	}
}

func TestParentCompletionStallLeavesTakeoverRecoverable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg := configuration(t)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "takeover-fixture.txt"), []byte("parent takeover evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	provider := &takeoverScriptProvider{FakeProvider: providertest.NewFakeProvider(), stallAfterTakeover: true}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Delegate the repair and verify it."}, nil)
	if !errors.Is(err, agent.ErrRetry) || !strings.Contains(err.Error(), `"repair" (attempt 2)`) || result.State != string(agent.RunRecoverable) {
		t.Fatalf("stalled takeover was not left recoverable: result=%+v err=%v", result, err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	assignment, found := findDelegationNode(plan, "repair")
	if !found || assignment.Owner != "parent" || assignment.Attempt != 2 || assignment.State != "running" {
		t.Fatalf("stopping the loop changed the assignment: %+v", assignment)
	}
	snapshot, err := runtime.Service.Work.Supervision(ctx, result.ID)
	if err != nil || snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "repeated_completion" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("completion diagnostic is missing: %+v, %v", snapshot.NoProgress, err)
	}
	provider.mu.Lock()
	provider.stallAfterTakeover = false
	provider.resumeStalledTakeover = true
	provider.mu.Unlock()
	resumed, err := runtime.Service.Execute(ctx, execmod.Request{ID: result.ID}, nil)
	if err != nil || resumed.ExitCode != 0 || resumed.State != string(agent.RunCompleted) {
		t.Fatalf("takeover could not complete after explicit resume: result=%+v err=%v", resumed, err)
	}
	snapshot, err = runtime.Service.Work.Supervision(ctx, result.ID)
	if err != nil || snapshot.NoProgress != nil || snapshot.Plan == nil || snapshot.Plan.State != "accepted" {
		t.Fatalf("completed takeover retained a stale diagnostic: %+v, %v", snapshot, err)
	}

}

type closeOptionalScriptProvider struct {
	*providertest.FakeProvider
	mu       sync.Mutex
	root     string
	rootTurn int
}

func (p *closeOptionalScriptProvider) ID() string { return "openai" }

func (p *closeOptionalScriptProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.root == "" {
		p.root = request.Options.RunID
	}
	if request.Options.RunID != p.root {
		p.mu.Unlock()
		return nil, fmt.Errorf("unexpected child run %s", request.Options.RunID)
	}
	turn := p.rootTurn
	p.rootTurn++
	p.mu.Unlock()
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("plan-optional", "subagent_plan", `{"decision":"delegate","reason":"keep optional and dependent work explicit","nodes":[{"id":"optional","objective":"Inspect optional context","deliverable":"An optional finding","owner":"parent","optional":true},{"id":"dependent","objective":"Use the optional finding","deliverable":"A dependent finding","owner":"child","optional":true,"depends_on":["optional"],"read_scope":["docs"]}]}`))
	case 1:
		return fakeEvents(ctx, request, toolCall("close-optional", "subagent_close", `{"node_id":"optional","revision":1,"attempt":0,"reason":"The optional finding is no longer needed."}`))
	case 2:
		if !toolResultContains(request, "subagent_close", `"state":"abandoned"`) || !toolResultContains(request, "subagent_close", `"abandon_reason":"The optional finding is no longer needed."`) {
			return nil, errors.New("optional assignment close did not preserve its abandonment decision")
		}
		return fakeEvents(ctx, request, toolCall("repeat-close-optional", "subagent_close", `{"node_id":"optional","revision":1,"attempt":0,"reason":"The optional finding is no longer needed."}`))
	case 3:
		return fakeEvents(ctx, request, toolCall("close-dependent", "subagent_close", `{"node_id":"dependent","revision":2,"attempt":0,"reason":"The required prerequisite was abandoned."}`))
	case 4:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The optional assignment was closed and the blocked dependent was recorded."})
	default:
		return nil, fmt.Errorf("unexpected optional close provider turn %d", turn)
	}
}

func TestParentClosesOptionalAssignmentThroughExecute(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	provider := &closeOptionalScriptProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "close optional delegated work"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("optional close flow did not complete: result=%+v err=%v", result, err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	optional, optionalFound := findDelegationNode(plan, "optional")
	dependent, dependentFound := findDelegationNode(plan, "dependent")
	planJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if !optionalFound || optional.State != "abandoned" || !strings.Contains(string(planJSON), `"abandoned_by":"`+result.ID+`"`) || !strings.Contains(string(planJSON), `"abandon_reason":"The optional finding is no longer needed."`) || !strings.Contains(string(planJSON), `"abandon_revision":1`) {
		t.Fatalf("optional assignment did not preserve its close decision: %+v", optional)
	}
	if !dependentFound || dependent.State != "abandoned" || !strings.Contains(string(planJSON), `"abandon_reason":"The required prerequisite was abandoned."`) || plan.Revision != 3 {
		t.Fatalf("dependent close or idempotent replay changed the wrong plan state: plan=%+v dependent=%+v", plan, dependent)
	}
	if _, err := runtime.Service.Work.ReviewDelegationNode(ctx, result.ID, "optional", "accept", "A different decision must not accept closed work.", 0); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Fatalf("abandoned assignment was accepted through review: %v", err)
	}
	view, err := runtime.Service.Work.Supervision(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignments) != 2 {
		t.Fatalf("supervision assignments = %+v", view.Assignments)
	}
	viewJSON, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(viewJSON), `"abandoned_by":"`+result.ID+`"`) || !strings.Contains(string(viewJSON), `"abandon_reason":"`) {
		t.Fatalf("supervision omitted abandonment authorship or reason: %s", viewJSON)
	}
	for _, assignment := range view.Assignments {
		if assignment.State != "abandoned" {
			t.Fatalf("supervision omitted the abandonment decision: %+v", assignment)
		}
	}
}

type closeRunningChildScriptProvider struct {
	*providertest.FakeProvider
	mu            sync.Mutex
	root          string
	rootTurn      int
	childID       string
	childEntered  chan struct{}
	releaseChild  chan struct{}
	closeRejected chan struct{}
}

func (p *closeRunningChildScriptProvider) ID() string { return "openai" }

func (p *closeRunningChildScriptProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.root == "" {
		p.root = request.Options.RunID
	}
	if request.Options.RunID != p.root {
		p.mu.Unlock()
		close(p.childEntered)
		select {
		case <-p.releaseChild:
			return fakeEvents(ctx, request, ai.TextDelta{Text: "The child settled normally."})
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	turn := p.rootTurn
	p.rootTurn++
	childID := p.childID
	p.mu.Unlock()
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("plan-running-child", "subagent_plan", `{"decision":"delegate","reason":"close optional child work only after it drains","nodes":[{"id":"optional-child","objective":"Inspect optional context","deliverable":"An optional finding","owner":"child","optional":true,"read_scope":["docs"]}]}`))
	case 1:
		var plan execmod.DelegationPlan
		if err := json.Unmarshal([]byte(toolResultText(request, "subagent_plan")), &plan); err != nil {
			return nil, err
		}
		node, ok := findDelegationNode(plan, "optional-child")
		if !ok || node.ChildID == "" || node.Attempt == 0 {
			return nil, fmt.Errorf("planned child was not admitted: %+v", plan)
		}
		p.mu.Lock()
		p.childID = node.ChildID
		p.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("try-close-running-child", "subagent_close", mustJSON(map[string]any{
			"node_id": node.ID, "revision": plan.Revision, "attempt": node.Attempt, "reason": "Optional work is no longer needed.",
		})))
	case 2:
		if !toolResultContains(request, "subagent_close", "must settle") {
			return nil, errors.New("active child close did not report the drain requirement")
		}
		close(p.closeRejected)
		return fakeEvents(ctx, request, toolCall("wait-before-close", "subagent_wait", mustJSON(map[string]string{"id": childID})))
	case 3:
		if !toolResultContains(request, "subagent_wait", "completed") {
			return nil, errors.New("child was not drained before the close retry")
		}
		return fakeEvents(ctx, request, toolCall("list-before-close", "subagent_list", `{}`))
	case 4:
		snapshot, ok := supervisionToolSnapshot(request)
		if !ok || snapshot.Plan.Revision == 0 {
			return nil, errors.New("settled child supervision omitted the plan revision")
		}
		for _, assignment := range snapshot.Assignments {
			if assignment.NodeID != "optional-child" || assignment.Attempt == 0 || assignment.Archived {
				continue
			}
			return fakeEvents(ctx, request, toolCall("close-settled-child", "subagent_close", mustJSON(map[string]any{
				"node_id": assignment.NodeID, "revision": snapshot.Plan.Revision, "attempt": assignment.Attempt, "reason": "Optional work is no longer needed.",
			})))
		}
		return nil, fmt.Errorf("settled child supervision omitted assignment identity: %s", toolResultText(request, "subagent_list"))
	case 5:
		if !toolResultContains(request, "subagent_close", `"state":"abandoned"`) {
			return nil, fmt.Errorf("settled close was not recorded: %s", toolResultText(request, "subagent_close"))
		}
		return fakeEvents(ctx, request, toolCall("list-after-close", "subagent_list", `{}`))
	case 6:
		if !toolResultContains(request, "subagent_list", `"assignment_state":"abandoned"`) ||
			!toolResultContains(request, "subagent_list", `"abandon_reason":"Optional work is no longer needed."`) ||
			!toolResultContains(request, "subagent_list", `"abandoned_by":"`+request.Options.RunID+`"`) {
			return nil, fmt.Errorf("subagent list omitted the close decision: %s", toolResultText(request, "subagent_list"))
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The optional assignment closed after its child settled."})
	default:
		return nil, fmt.Errorf("unexpected close drain provider turn %d: %s", turn, requestText(request))
	}
}

func TestParentWaitsForChildBeforeClosingOptionalAssignmentThroughExecute(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	provider := &closeRunningChildScriptProvider{
		FakeProvider: providertest.NewFakeProvider(), childEntered: make(chan struct{}),
		releaseChild: make(chan struct{}), closeRejected: make(chan struct{}),
	}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	defer func() {
		select {
		case <-provider.releaseChild:
		default:
			close(provider.releaseChild)
		}
	}()
	type executionResult struct {
		result execmod.Result
		err    error
	}
	done := make(chan executionResult, 1)
	go func() {
		value, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "close optional child work"}, nil)
		done <- executionResult{result: value, err: runErr}
	}()
	select {
	case <-provider.childEntered:
	case outcome := <-done:
		t.Fatalf("child ended before close was attempted: result=%+v err=%v", outcome.result, outcome.err)
	case <-ctx.Done():
		t.Fatal("optional child did not enter the provider")
	}
	select {
	case <-provider.closeRejected:
	case outcome := <-done:
		t.Fatalf("parent ended before draining the active child: result=%+v err=%v", outcome.result, outcome.err)
	case <-ctx.Done():
		t.Fatal("parent did not observe the active-child close rejection")
	}
	close(provider.releaseChild)
	select {
	case outcome := <-done:
		if outcome.err != nil || outcome.result.ExitCode != 0 {
			t.Fatalf("drained optional close flow failed: result=%+v err=%v", outcome.result, outcome.err)
		}
		plan, err := runtime.Service.Work.GetDelegationPlan(ctx, outcome.result.ID)
		if err != nil {
			t.Fatal(err)
		}
		node, ok := findDelegationNode(plan, "optional-child")
		if !ok || node.State != "abandoned" {
			t.Fatalf("settled child assignment was not abandoned: %+v", node)
		}
		child, err := runtime.Service.Work.Children(ctx, outcome.result.ID)
		if err != nil || len(child) != 1 || child[0].Status != execmod.ChildCompleted {
			t.Fatalf("closing assignment canceled its child run: children=%+v err=%v", child, err)
		}
	case <-ctx.Done():
		t.Fatal("drained optional close flow did not complete")
	}
}

func TestParentCanReadFilesBeyondReplacementAssignment(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "git", "init", "-q", cfg.Paths.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	files := map[string]string{
		"review.txt":    "original review\n",
		"docs/guide.md": "original guide\n",
	}
	for name, content := range files {
		path := filepath.Join(cfg.Paths.Workspace, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", cfg.Paths.Workspace, "add", "--", "review.txt", "docs/guide.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %s %v", out, err)
	}
	for name, content := range map[string]string{
		"review.txt":    "replacement review\n",
		"docs/guide.md": "replacement guide\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	directDiff, err := exec.CommandContext(ctx, "git", "-C", cfg.Paths.Workspace, "diff", "--", "review.txt", "docs/guide.md").CombinedOutput()
	if err != nil || !strings.Contains(string(directDiff), "+replacement review") || !strings.Contains(string(directDiff), "+replacement guide") {
		t.Fatalf("Git fixture does not contain both requested changes: %s %v", directDiff, err)
	}

	provider := &parentReadAfterRejectionProvider{FakeProvider: providertest.NewFakeProvider()}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Review and integrate the rejected assignment"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("supervised run = %+v, %v; tool results: %s", result, err, runToolErrors(ctx, runtime, result.ID))
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil || len(plan.Nodes) != 1 || plan.Nodes[0].ID != "integration-retry" || plan.Nodes[0].State != "accepted" {
		t.Fatalf("replacement plan = %+v, %v", plan, err)
	}
	if len(plan.RejectedHistory) != 2 || plan.RejectedHistory[0].ID != "review" || plan.RejectedHistory[0].State != "rejected" || plan.RejectedHistory[1].ID != "integration" || plan.RejectedHistory[1].State != "rejected" {
		t.Fatalf("rejected assignment was not archived before parent review: %+v", plan.RejectedHistory)
	}
	snapshot, err := runtime.Service.Store.Load(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	expectedReads := map[string]string{
		"integration-read-review":              "replacement review",
		"integration-read-guide":               "replacement guide",
		"integration-read-after-reject-review": "replacement review",
		"integration-read-after-reject-guide":  "replacement guide",
	}
	for _, message := range snapshot.Agent.Transcript {
		result := message.ToolResult
		if result == nil {
			continue
		}
		if want, found := expectedReads[result.ToolCallID]; found && !result.IsError && strings.Contains(fmt.Sprintf("%#v", result.Content), want) {
			delete(expectedReads, result.ToolCallID)
		}
	}
	if len(expectedReads) > 0 || !strings.Contains(runToolErrors(ctx, runtime, result.ID), "session_context_read: error=false") {
		t.Fatalf("parent supervision reads failed: missing=%v; results=%s", expectedReads, runToolErrors(ctx, runtime, result.ID))
	}
}

func TestServiceExecuteSerializesParentReadBehindChildWrite(t *testing.T) {
	cfg := configuration(t)
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	provider := &serializedEffectProvider{
		FakeProvider:       providertest.NewFakeProvider(),
		writeEntered:       make(chan struct{}),
		releaseWrite:       make(chan struct{}),
		parentReadReturned: make(chan struct{}),
		readEntered:        make(chan string, 1),
	}
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(provider.releaseWrite) }) }
	defer releaseWrite()
	toolPack := core.ToolPack{ID: "serialized-effect-fixture", Register: func(_ context.Context, registry *tools.Registry, _ core.ToolPackContext) error {
		if err := registry.Add(tools.ToolDescriptor{Name: "write_file", InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`)}, tools.ToolHandlerFunc(func(ctx context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
			var input struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(request.Arguments, &input); err != nil {
				return tools.ToolResponse{}, err
			}
			provider.mu.Lock()
			provider.writeRunID = request.RunID
			provider.mu.Unlock()
			close(provider.writeEntered)
			select {
			case <-provider.releaseWrite:
				absolute := filepath.Join(cfg.Paths.Workspace, filepath.FromSlash(input.Path))
				if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
					return tools.ToolResponse{}, err
				}
				if err := os.WriteFile(absolute, []byte(input.Content), 0600); err != nil {
					return tools.ToolResponse{}, err
				}
				return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "written"}}}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})); err != nil {
			return err
		}
		if err := registry.Add(tools.ToolDescriptor{Name: "read_file", InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`)}, tools.ToolHandlerFunc(func(_ context.Context, request tools.ToolRequest) (tools.ToolResponse, error) {
			var input struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(request.Arguments, &input); err != nil {
				return tools.ToolResponse{}, err
			}
			provider.mu.Lock()
			provider.readRunID = request.RunID
			provider.mu.Unlock()
			provider.readEntered <- request.RunID
			absolute := filepath.Join(cfg.Paths.Workspace, filepath.FromSlash(input.Path))
			content, err := os.ReadFile(absolute)
			if err != nil {
				return tools.ToolResponse{}, err
			}
			return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(content)}}}, nil
		})); err != nil {
			return err
		}
		return nil
	}}
	runtime, err := core.Open(ctx, cfg, core.Options{
		ProviderFactory:   func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil },
		DisabledToolPacks: []string{"filesystem"},
		ToolPacks:         []core.ToolPack{toolPack},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	completed := make(chan struct {
		result execmod.Result
		err    error
	}, 1)
	parentReadStarted := make(chan string, 1)
	var parentReadOnce sync.Once
	go func() {
		result, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Coordinate a child write and parent read"}, func(event execmod.Event) error {
			if event.Type == "tool_started" && event.Tool == "read_file" {
				parentReadOnce.Do(func() { parentReadStarted <- event.RunID })
			}
			return nil
		})
		completed <- struct {
			result execmod.Result
			err    error
		}{result: result, err: runErr}
	}()
	select {
	case <-provider.parentReadReturned:
	case outcome := <-completed:
		t.Fatalf("run ended before the parent read: %+v %v", outcome.result, outcome.err)
	case <-ctx.Done():
		provider.mu.Lock()
		rootID, childID, available := provider.rootID, provider.childRunID, provider.childAvailable
		provider.mu.Unlock()
		t.Fatalf("parent did not reach its scripted read: root=%s child=%s available=%s root tools=%s child tools=%s", rootID, childID, available, runToolErrors(context.Background(), runtime, rootID), runToolErrors(context.Background(), runtime, childID))
	}
	var parentReadRunID string
	select {
	case parentReadRunID = <-parentReadStarted:
	case outcome := <-completed:
		t.Fatalf("run ended before the parent read started: %+v %v", outcome.result, outcome.err)
	case <-ctx.Done():
		t.Fatal("parent read did not start through Service.Execute")
	}
	waitForEffectWaiter(t, ctx, runtime.Service.Work, parentReadRunID, provider.readEntered)
	releaseWrite()
	select {
	case outcome := <-completed:
		if outcome.err != nil || outcome.result.ExitCode != 0 {
			t.Fatalf("run = %+v, %v; tool results: %s", outcome.result, outcome.err, runToolErrors(ctx, runtime, outcome.result.ID))
		}
		toolResults := runToolErrors(ctx, runtime, outcome.result.ID)
		if !strings.Contains(toolResults, "read_file: error=false") || !strings.Contains(toolResults, "child update") {
			t.Fatalf("parent read did not observe the child's write: %s", toolResults)
		}
		plan, err := runtime.Service.Work.GetDelegationPlan(ctx, outcome.result.ID)
		if err != nil || len(plan.Nodes) != 1 || plan.Nodes[0].State != "accepted" {
			t.Fatalf("child plan = %+v, %v", plan, err)
		}
	case <-ctx.Done():
		t.Fatal("serialized parent and child tool calls did not complete")
	}
	provider.mu.Lock()
	writeRunID, readRunID, rootID, childID := provider.writeRunID, provider.readRunID, provider.rootID, provider.childRunID
	provider.mu.Unlock()
	if writeRunID == "" || readRunID != rootID || writeRunID != childID || writeRunID == readRunID {
		t.Fatalf("tool run IDs: root=%q child=%q write=%q read=%q", rootID, childID, writeRunID, readRunID)
	}
}

func waitForEffectWaiter(t *testing.T, ctx context.Context, work *execmod.Work, runID string, readEntered <-chan string) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if work.EffectWaiterCount(runID) > 0 {
			select {
			case runID := <-readEntered:
				t.Fatalf("parent read %s entered while the child write was active", runID)
			default:
			}
			return
		}
		select {
		case runID := <-readEntered:
			t.Fatalf("parent read %s entered without waiting for the child write", runID)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("parent read did not wait in the guarded effect queue")
		}
	}
}

type serializedEffectProvider struct {
	*providertest.FakeProvider
	mu                 sync.Mutex
	rootID             string
	childRunID         string
	childAvailable     string
	writeRunID         string
	readRunID          string
	rootTurn           int
	childTurn          int
	writeEntered       chan struct{}
	releaseWrite       chan struct{}
	parentReadReturned chan struct{}
	readEntered        chan string
}

func (p *serializedEffectProvider) ID() string { return "openai" }

func (p *serializedEffectProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.rootID == "" {
		p.rootID = request.Options.RunID
	}
	isRoot := request.Options.RunID == p.rootID
	turn := p.rootTurn
	if isRoot {
		p.rootTurn++
	} else {
		p.childRunID = request.Options.RunID
		var available []string
		for _, tool := range request.Context.Tools {
			available = append(available, tool.Name)
		}
		p.childAvailable = strings.Join(available, ",")
		turn = p.childTurn
		p.childTurn++
	}
	p.mu.Unlock()
	if !isRoot {
		if turn == 0 {
			return fakeEvents(ctx, request, toolCall("child-write", "write_file", `{"path":"internal/shared.go","content":"child update"}`))
		}
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Child write completed.")})
	}
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("plan-writer", "subagent_plan", `{"decision":"delegate","reason":"serialize an overlapping parent read","nodes":[{"id":"writer","owner":"child","objective":"Write the shared file","deliverable":"Updated shared file","read_scope":["internal"],"write_scope":["internal"]}]}`))
	case 1:
		select {
		case <-p.writeEntered:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		events, err := fakeEvents(ctx, request, toolCall("parent-read", "read_file", `{"path":"internal/shared.go"}`))
		close(p.parentReadReturned)
		return events, err
	case 2:
		p.mu.Lock()
		childID := p.childRunID
		p.mu.Unlock()
		arguments, _ := json.Marshal(map[string]string{"id": childID})
		return fakeEvents(ctx, request, toolCall("wait-writer", "subagent_wait", string(arguments)))
	case 3:
		return fakeEvents(ctx, request, toolCall("accept-writer", "subagent_review", `{"node_id":"writer","decision":"accept","evidence":"The child write completed before the parent read."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The parent read completed after the child write."})
	}
}

type parentReadAfterRejectionProvider struct {
	*providertest.FakeProvider
	mu    sync.Mutex
	root  string
	turns int
}

func (p *parentReadAfterRejectionProvider) ID() string { return "openai" }

func (p *parentReadAfterRejectionProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.root == "" {
		p.root = request.Options.RunID
	}
	isRoot := p.root == request.Options.RunID
	turn := 0
	if isRoot {
		p.turns++
		turn = p.turns
	}
	p.mu.Unlock()
	if !isRoot {
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The assignment is complete but not accepted."})
	}
	switch turn {
	case 1:
		return fakeEvents(ctx, request, toolCall("initial-plan", "subagent_plan", `{"decision":"delegate","reason":"review before integration","nodes":[{"id":"review","owner":"child","objective":"Review the worktree","deliverable":"Report findings","read_scope":["."]}]}`))
	case 3:
		return fakeEvents(ctx, request, toolCall("reject-review", "subagent_review", `{"node_id":"review","decision":"reject","evidence":"The result does not verify the changed files."}`))
	case 5:
		return fakeEvents(ctx, request, toolCall("takeover-plan", "subagent_plan", `{"decision":"delegate","reason":"the parent will integrate the rejected work","nodes":[{"id":"integration","owner":"parent","objective":"Inspect and integrate the changes","deliverable":"Verified integration","read_scope":["internal"],"write_scope":["internal"]}]}`))
	case 6:
		return fakeEvents(ctx, request, toolCall("integration-read-review", "read_file", `{"path":"review.txt"}`), toolCall("integration-read-guide", "read_file", `{"path":"docs/guide.md"}`))
	case 7:
		return fakeEvents(ctx, request,
			toolCall("reject-integration", "subagent_review", `{"node_id":"integration","decision":"reject","evidence":"The local integration assignment is being withdrawn for the transition check."}`),
		)
	case 8:
		return fakeEvents(ctx, request,
			toolCall("integration-read-after-reject-review", "read_file", `{"path":"review.txt"}`), toolCall("integration-read-after-reject-guide", "read_file", `{"path":"docs/guide.md"}`),
			toolCall("transition-context-read", "session_context_read", `{"action":"search","query":"review"}`),
		)
	case 9:
		return fakeEvents(ctx, request, toolCall("replacement-plan", "subagent_plan", `{"decision":"delegate","reason":"retry the integration after transition reads","nodes":[{"id":"integration-retry","owner":"parent","objective":"Complete integration","deliverable":"Verified integration","read_scope":["internal"],"write_scope":["internal"]}]}`))
	case 10:
		return fakeEvents(ctx, request, toolCall("accept-replacement", "subagent_review", `{"node_id":"integration-retry","decision":"accept","evidence":"Transition reads completed and the replacement assignment was reviewed."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Integrated after inspecting the rejected result."})
	}
}
