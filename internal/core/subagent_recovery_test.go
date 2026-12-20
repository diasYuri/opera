package core_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestParentRecoveryAdmitsReservedDelegationWithoutChildRecord(t *testing.T) {
	cfg := configuration(t)
	ctx := context.Background()
	script := &parentRecoveryScript{childStarted: make(chan struct{}), parentResumed: make(chan struct{})}
	openRuntime := func(runCtx context.Context, resumeID string) *core.Runtime {
		runtime, err := core.Open(runCtx, cfg, core.Options{ResumeID: resumeID, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
			return parentRecoveryProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	runtime := openRuntime(ctx, "")
	seed, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Persist a parent checkpoint."}, nil)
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
		t.Fatalf("persist recoverable parent checkpoint: %v", err)
	}
	reservedID := coreAdmissionChildID(seed.ID, "review")
	plan := execmod.DelegationPlan{
		Workspace: cfg.Paths.Workspace, RootID: seed.ID, ParentID: seed.ID, Revision: 1, Decision: "delegate", Reason: "review the parser contract",
		Nodes: []execmod.DelegationNode{{
			ID: "review", Objective: "Inspect the parser contract", Deliverable: "Identify the blank-line behavior", Owner: "child",
			State: "queued", Attempt: 1, ChildID: reservedID, ReadScope: []string{"internal/parser"},
		}},
	}
	if err := runtime.Service.Work.Store.Put(ctx, "delegation_plans", seed.ID, plan); err != nil {
		t.Fatal(err)
	}
	if children, err := runtime.Service.Work.Children(ctx, seed.ID); err != nil || len(children) != 0 {
		t.Fatalf("reserved admission unexpectedly has a child record: children=%+v err=%v", children, err)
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
		t.Fatal("root recovery did not admit the reserved child")
	}
	select {
	case <-script.parentResumed:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("parent provider did not resume after recovering its child")
	}
	if err := resumed.Service.Work.Wait(ctx, reservedID); err != nil {
		cancel()
		t.Fatalf("reserved child did not finish: %v", err)
	}
	cancel()
	select {
	case runErr := <-completed:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("canceled parent recovery error = %v, want cancellation", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent recovery did not stop after cancellation")
	}
	script.mu.Lock()
	childCalls := script.childCalls
	childID := script.childID
	script.mu.Unlock()
	if childCalls != 1 || childID != reservedID {
		t.Fatalf("reserved child launches = %d for %q, want one launch for %q", childCalls, childID, reservedID)
	}
	children, err := resumed.Service.Work.Children(ctx, seed.ID)
	if err != nil || len(children) != 1 || children[0].ID != reservedID || children[0].Status != execmod.ChildCompleted {
		t.Fatalf("recovered durable child = %+v, %v", children, err)
	}
	current, err := resumed.Service.Work.GetDelegationPlan(ctx, seed.ID)
	if err != nil || len(current.Nodes) != 1 || current.Nodes[0].ChildID != reservedID || current.Nodes[0].Attempt != 1 {
		t.Fatalf("recovered current assignment = %+v, %v", current.Nodes, err)
	}
}
