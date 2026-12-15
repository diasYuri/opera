package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

// Hold a single replay read after taking its snapshot, so the runner can append
// events between that snapshot and delivery to the reattached observer.
type gateReplayKey struct{}

type gatedObservationStore struct {
	execution.ExecutionStore
	replayRead, releaseReplay chan struct{}
}

func (s *gatedObservationStore) Read(ctx context.Context, id string, after uint64) ([]agent.EventEnvelope, error) {
	events, err := s.ExecutionStore.Read(ctx, id, after)
	gate, _ := ctx.Value(gateReplayKey{}).(*bool)
	if err == nil && gate != nil && *gate {
		*gate = false
		close(s.replayRead)
		select {
		case <-s.releaseReplay:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return events, err
}

func TestManagedRunDetachesReplaysAndCancelsByID(t *testing.T) {
	cfg := configuration(t)
	scope, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	provider := &cancellableProvider{FakeProvider: providertest.NewFakeProvider(), entered: make(chan struct{}), block: true}
	runtime, err := core.Open(scope, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	store := &gatedObservationStore{ExecutionStore: runtime.Service.Store, replayRead: make(chan struct{}), releaseReplay: make(chan struct{})}
	runtime.Service.Store = store

	var phases []string
	runtime.Service.Orchestrators = map[execution.OrchestrationProfile]execution.RuntimeModeOrchestrator{
		execution.OrchestrationPlanOnly: execution.RuntimeModeOrchestratorFunc(func(ctx context.Context, runner execution.Runner, request agent.RunRequest) (agent.RunResponse, error) {
			phases = append(phases, "prepare")
			response, err := runner.Run(ctx, request)
			phases = append(phases, "settle")
			if err == nil {
				phases = append(phases, "publish")
			}
			return response, err
		}),
	}
	run, err := runtime.StartRun(scope, execution.Request{Prompt: "start", RuntimeMode: execution.RuntimeModePlan})
	if err != nil {
		t.Fatal(err)
	}
	firstCtx, detach := context.WithCancel(scope)
	defer detach()
	first := run.Observe(firstCtx, execution.RunEventCursor{})
	var cursor uint64
	select {
	case update := <-first:
		if update.Event == nil || update.Event.Sequence == 0 {
			t.Fatalf("first observation did not yield a durable event: %#v", update)
		}
		cursor = update.Event.Sequence
	case <-scope.Done():
		t.Fatal(scope.Err())
	}
	detach()
	for range first {
	}
	select {
	case <-provider.entered:
	case <-scope.Done():
		t.Fatal(scope.Err())
	}
	if !runtime.Service.Active() {
		t.Fatal("detaching the observer stopped the run")
	}
	gate := true
	second := run.Observe(context.WithValue(scope, gateReplayKey{}, &gate), execution.RunEventCursor{RunID: run.ID(), Sequence: cursor})
	select {
	case <-store.replayRead:
	case <-scope.Done():
		t.Fatal("reattachment did not read the durable prefix", scope.Err())
	}

	slowCtx, stopSlow := context.WithCancel(scope)
	defer stopSlow()
	slow := run.Observe(slowCtx, execution.RunEventCursor{})

	if err := runtime.CancelRun("other-run"); !errors.Is(err, agent.ErrRunNotActive) {
		t.Fatalf("unknown run cancellation: %v", err)
	}
	if err := runtime.CancelRun(run.ID()); err != nil {
		t.Fatal(err)
	}
	result, runErr := run.Wait(scope)
	if !errors.Is(runErr, context.Canceled) || result.ExitCode != 130 || result.Checkpoint == 0 {
		t.Fatalf("cancellation did not settle independently of observers: %#v %v", result, runErr)
	}
	close(store.releaseReplay)
	var observed []uint64
	var terminal *execution.Result
	for update := range second {
		if update.Event != nil {
			observed = append(observed, update.Event.Sequence)
		} else if update.Result != nil && errors.Is(update.Error, context.Canceled) {
			terminal = update.Result
		} else {
			t.Fatalf("unexpected observation update: %#v", update)
		}
	}
	stopSlow()
	for range slow {
	}
	events, err := store.ExecutionStore.Read(scope, run.ID(), cursor)
	if err != nil {
		t.Fatal(err)
	}
	expected := make([]uint64, 0, len(events))
	for _, event := range events {
		expected = append(expected, event.Sequence)
	}
	if len(observed) < 2 || !reflect.DeepEqual(observed, expected) || terminal == nil || !reflect.DeepEqual(*terminal, result) {
		t.Fatalf("reattached sequences %v, durable %v, terminal %#v", observed, expected, terminal)
	}
	snapshot, err := store.Load(scope, run.ID())
	if err != nil || snapshot.Version != result.Checkpoint || string(snapshot.Status) != result.State {
		t.Fatalf("durable checkpoint does not match cancellation result: %#v %v", snapshot, err)
	}
	view, err := runtime.Service.Inspect(scope, run.ID())
	if err != nil {
		t.Fatal(err)
	}
	last := expected[len(expected)-1]
	var boundaryFound bool
	for _, doc := range view.Boundaries {
		var boundary execution.Boundary
		if err := json.Unmarshal(doc.Data, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Checkpoint == result.Checkpoint {
			boundaryFound = boundary.EventCursor == last
		}
	}
	if !boundaryFound {
		t.Fatalf("checkpoint %d has no boundary at cursor %d", result.Checkpoint, last)
	}
	for _, invalid := range []struct {
		cursor execution.RunEventCursor
		error  string
	}{
		{execution.RunEventCursor{RunID: "other-run", Sequence: last}, "does not belong"},
		{execution.RunEventCursor{RunID: run.ID(), Sequence: last + 1}, "exceeds the durable cursor"},
	} {
		update, ok := <-run.Observe(scope, invalid.cursor)
		if !ok || update.Event != nil || update.Result != nil || update.Error == nil || !strings.Contains(update.Error.Error(), invalid.error) {
			t.Fatalf("invalid cursor was accepted: %#v", update)
		}
	}
	if !reflect.DeepEqual(phases, []string{"prepare", "settle"}) {
		t.Fatalf("canceled strategy phases: %v", phases)
	}

	// Resume the same ID with the pinned plan strategy. The first handle's
	// watermark still refers to its canceled invocation.
	provider.block = false
	provider.AppendResponses(providertest.FakeResponse{
		Events: []ai.Event{ai.TextDelta{Text: "plan recovered"}, ai.StopEvent{Reason: ai.StopReasonStop}},
	})
	phases = nil
	resumed, err := runtime.StartRun(scope, execution.Request{ID: run.ID()})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := resumed.Wait(scope)
	if err != nil || recovery.Text != "plan recovered" || recovery.Checkpoint <= result.Checkpoint ||
		!reflect.DeepEqual(phases, []string{"prepare", "settle", "publish"}) {
		t.Fatalf("strategy resume phases %v, result %#v, error %v", phases, recovery, err)
	}
	lastCursor := execution.RunEventCursor{RunID: run.ID(), Sequence: last}
	for update := range run.Observe(scope, lastCursor) {
		if update.Event != nil || update.Result == nil || update.Result.Checkpoint != result.Checkpoint {
			t.Fatalf("old handle read a later invocation: %#v", update)
		}
	}
	var resumedSequences []uint64
	for update := range resumed.Observe(scope, lastCursor) {
		if update.Event != nil {
			resumedSequences = append(resumedSequences, update.Event.Sequence)
		} else if update.Error != nil || update.Result == nil || update.Result.Checkpoint != recovery.Checkpoint {
			t.Fatalf("unexpected resume outcome: %#v", update)
		}
	}
	if len(resumedSequences) == 0 || resumedSequences[0] <= last {
		t.Fatalf("resumed cursor did not advance: %v after %d", resumedSequences, last)
	}

	stalled := resumed.Observe(context.Background(), execution.RunEventCursor{})
	if err := runtime.Close(scope); err != nil {
		t.Fatalf("shutdown blocked on an unconsumed managed stream: %v", err)
	}
	for range stalled {
	}

}

func TestManagedRunChecksWorkspaceBeforeObservingHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	runtime := open(t, configuration(t), agenttest.TextTurn("history"))
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execution.Request{Prompt: "save history"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("record initial run: %#v %v", result, err)
	}
	service := &execution.Service{
		Workspace: t.TempDir(), Provider: runtime.Service.Provider, Model: runtime.Service.Model,
		Store: runtime.Service.Store, Runner: runtime.Service.Runner,
		ToolGenerationSource: runtime.Service.ToolGenerationSource,
	}
	run, err := service.StartRun(ctx, execution.Request{ID: result.ID})
	if err != nil {
		t.Fatal(err)
	}
	var rejected bool
	for update := range run.Observe(ctx, execution.RunEventCursor{}) {
		if update.Event != nil {
			t.Fatal("replayed events from a different workspace")
		}
		rejected = update.Error != nil && strings.Contains(update.Error.Error(), "does not match checkpoint")
	}
	if !rejected {
		t.Fatal("observer did not receive the identity validation error")
	}
}

func TestCancelRunUnblocksFullForegroundStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events := make([]ai.Event, 64)
	for i := range events {
		events[i] = ai.TextDelta{Text: "delta"}
	}
	provider := providertest.NewFakeProvider(providertest.WithFakeID("openai"), providertest.WithFakeResponses(providertest.FakeResponse{Events: events}))
	runtime, err := core.Open(ctx, configuration(t), core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return provider, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	stream := runtime.Service.Start(ctx, execution.Request{Prompt: "fill the stream"})
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for len(stream.Updates) < cap(stream.Updates) {
		select {
		case <-ctx.Done():
			t.Fatal("foreground stream never filled")
		case <-ticker.C:
		}
	}
	if err := runtime.CancelRun(stream.ID); err != nil {
		t.Fatal(err)
	}
	for runtime.Service.Active() {
		select {
		case <-ctx.Done():
			t.Fatal("canceling did not settle the run without a consumer")
		case <-ticker.C:
		}
	}
	var terminal *execution.Result
	for update := range stream.Updates {
		if update.Result != nil {
			terminal = update.Result
		}
	}
	if terminal == nil || terminal.ExitCode != 130 {
		t.Fatalf("missing cancellation result: %#v", terminal)
	}
}

func TestRuntimeModeStrategyPhasesWithPublicRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := configuration(t)
	runtime := open(t, cfg, agenttest.ScriptedTurn{Err: errors.New("provider rejected the turn")}, agenttest.TextTurn("finished plan"), agenttest.TextTurn("default workflow"))
	defer closeRuntime(t, runtime)
	service := runtime.Service
	var phases []string
	// Exercise a composed strategy at the public runner boundary. Each
	// invocation uses the original ID and its own SDK result/checkpoint.
	service.Orchestrators = map[execution.OrchestrationProfile]execution.RuntimeModeOrchestrator{
		execution.OrchestrationPlanOnly: execution.RuntimeModeOrchestratorFunc(func(scope context.Context, runner execution.Runner, request agent.RunRequest) (agent.RunResponse, error) {
			metadata, err := service.Metadata(scope, request.RunID)
			if err != nil {
				return agent.RunResponse{}, err
			}
			mode, _ := execution.ResolveRuntimeMode(execution.RuntimeModePlan)
			if metadata.RuntimeModeDigest != mode.Digest() || metadata.HarnessVersion != execution.HarnessVersion {
				return agent.RunResponse{}, fmt.Errorf("strategy was entered without pinned runtime identity")
			}
			phases = append(phases, "prepare")
			response, err := runner.Run(scope, request)
			phases = append(phases, "settle")
			if err != nil {
				return response, err
			}
			phases = append(phases, "publish")
			return response, nil
		}),
	}
	failed, err := service.Execute(ctx, execution.Request{Prompt: "plan a change", RuntimeMode: execution.RuntimeModePlan}, nil)
	if err == nil || failed.ExitCode != 1 || failed.Checkpoint == 0 || !reflect.DeepEqual(phases, []string{"prepare", "settle"}) {
		t.Fatalf("failure phases %v, result %#v, error %v", phases, failed, err)
	}
	phases = nil
	resumed, err := service.Execute(ctx, execution.Request{ID: failed.ID}, nil)
	if err != nil || resumed.ID != failed.ID || resumed.Checkpoint <= failed.Checkpoint || resumed.Text != "finished plan" ||
		!reflect.DeepEqual(phases, []string{"prepare", "settle", "publish"}) {
		t.Fatalf("resume phases %v, result %#v, error %v", phases, resumed, err)
	}
	phases = nil
	if _, err := service.Execute(ctx, execution.Request{Prompt: "invalid", RuntimeMode: "missing"}, nil); err == nil || !strings.Contains(err.Error(), "unknown runtime mode") || len(phases) != 0 {
		t.Fatalf("invalid mode reached the strategy: %v, %v", phases, err)
	}
	result, err := service.Execute(ctx, execution.Request{Prompt: "default"}, nil)
	if err != nil || result.Text != "default workflow" || len(phases) != 0 {
		t.Fatalf("default routing: %#v %v %v", result, err, phases)
	}
}
