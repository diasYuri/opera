package cli_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/credentials"
	operasqlite "github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	providercatalog "github.com/diasYuri/opera/internal/modules/providers/catalog"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
)

func TestSessionsInspectionDoesNotLoadProviderOrCredentials(t *testing.T) {
	f := newFixture(t)
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		t.Fatal("sessions opened credential store")
		return nil, nil
	}
	if code := f.app.Run([]string{"sessions", "list", "0", "1", "--format=jsonl"}); code != 0 {
		t.Fatal(code, f.err.String())
	}
	if !strings.Contains(f.out.String(), "sessions.list") {
		t.Fatal(f.out.String())
	}
	f.out.Reset()
	if code := f.app.Run([]string{"sessions", "inspect", "missing", "--format=jsonl"}); code == 0 {
		t.Fatal("unknown session accepted")
	}
	if strings.Contains(f.err.String(), "provider") {
		t.Fatal("inspection tried to configure a provider", f.err.String())
	}
}

func TestHelpListsDelegationEventsInspection(t *testing.T) {
	f := newFixture(t)
	if code := f.app.Run([]string{"--help"}); code != 0 {
		t.Fatalf("help returned %d: %s", code, f.err.String())
	}
	for _, want := range []string{"delegation-events <run-id>", "Filter sessions events/decisions/delegation-events", "Filter operation/tool-call or delegation plan/node/run ID; select archived output"} {
		if !strings.Contains(f.out.String(), want) {
			t.Fatalf("help omitted %q: %s", want, f.out.String())
		}
	}
}

func TestSessionsBranchCompletedRunUsesWritableComposition(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int32
	cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		return countingCLIProvider{ScriptProvider: agenttest.NewScriptProvider(t, agenttest.TextTurn("completed source run")), calls: &calls}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = cat
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}
	if code := f.app.Run([]string{"run", "seed completed source", "--provider=custom-cli", "--model=scripted", "--format=jsonl"}); code != 0 {
		t.Fatalf("seed run failed with code %d: %s", code, f.err.String())
	}
	var result execution.Result
	for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
		var event struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "execution.result" {
			if err := json.Unmarshal(event.Data, &result); err != nil {
				t.Fatal(err)
			}
		}
	}
	if result.ID == "" || result.ExitCode != 0 {
		t.Fatalf("seed run did not complete: %+v", result)
	}
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"sessions", "branch", result.ID, "--format=jsonl"}); code != 0 {
		t.Fatalf("sessions branch failed with code %d: %s", code, f.err.String())
	}
	if !strings.Contains(f.out.String(), `"type":"sessions.branch"`) || !strings.Contains(f.out.String(), `"run_id":`) {
		t.Fatalf("sessions branch omitted its result: %s", f.out.String())
	}
}

func TestSessionsSupervisionPrintsTakeoverOwnerAttemptAndHistory(t *testing.T) {
	f := newFixture(t)
	var providerCalls atomic.Int32
	cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		return countingCLIProvider{ScriptProvider: agenttest.NewScriptProvider(t, agenttest.TextTurn("seed complete")), calls: &providerCalls}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = cat
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}
	if code := f.app.Run([]string{"run", "seed a completed run", "--provider=custom-cli", "--model=scripted", "--format=jsonl"}); code != 0 {
		t.Fatalf("seed run failed with code %d: %s", code, f.err.String())
	}
	var result execution.Result
	for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
		var event struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid run JSONL %q: %v", line, err)
		}
		if event.Type == "execution.result" {
			if err := json.Unmarshal(event.Data, &result); err != nil {
				t.Fatal(err)
			}
		}
	}
	if result.ID == "" {
		t.Fatalf("seed run omitted its run ID: %s", f.out.String())
	}
	f.out.Reset()
	f.err.Reset()
	paths, err := f.app.Paths(f.root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := config.Load(config.Options{Paths: paths, Env: f.app.Env})
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := core.Open(context.Background(), resolved, core.Options{Offline: true, Profile: core.ProfileInspection})
	if err != nil {
		t.Fatal(err)
	}
	runID := result.ID
	childID := "old-child"
	records, err := operasqlite.Open(context.Background(), filepath.Join(resolved.Paths.Data, "opera.db"), resolved.Paths.Workspace)
	if err != nil {
		_ = runtime.Close(context.Background())
		t.Fatal(err)
	}
	if err := records.Put(context.Background(), "children", childID, execution.Child{
		ID: childID, ParentID: runID, Status: execution.ChildFailed, Outcome: execution.Result{ID: childID, State: "failed", ExitCode: 1},
	}); err != nil {
		_ = records.Close()
		t.Fatal(err)
	}
	if err := records.Put(context.Background(), "delegation_plans", runID, execution.DelegationPlan{
		ParentID: runID, RootID: runID, Workspace: resolved.Paths.Workspace, Revision: 5, Decision: "delegate",
		Nodes: []execution.DelegationNode{{
			ID: "repair", Owner: "parent", State: "running", Attempt: 2,
			History: []execution.DelegationAttempt{{Attempt: 1, Owner: "child", State: "blocked", ChildID: childID, TakeoverRevision: 4}},
		}, {ID: "retryable", Owner: "child", State: "rejected", Attempt: 1, Rejected: "missing regression check"}},
	}); err != nil {
		_ = records.Close()
		t.Fatal(err)
	}
	if err := records.Put(context.Background(), "delegation_lifecycle_events", runID, map[string]any{
		"next_sequence": 1,
		"events": []map[string]any{{
			"sequence": 1, "plan_id": runID, "plan_revision": 5, "node_id": "repair", "attempt": 1,
			"run_id": childID, "type": "assignment_transferred", "code": "owner_parent",
		}},
	}); err != nil {
		_ = records.Close()
		t.Fatal(err)
	}
	if err := records.Put(context.Background(), "delegation_progress", runID, map[string]any{
		"kind": "repeated_error", "signature": "sha256-only", "count": 2, "threshold": 2,
		"next_action": "inspect_current_supervision_and_change_strategy",
	}); err != nil {
		_ = records.Close()
		t.Fatal(err)
	}
	if err := records.Close(); err != nil {
		_ = runtime.Close(context.Background())
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := runtime.Service.InspectRecords(ctx, runID, "supervision", execution.InspectFilter{Limit: 100}); err != nil {
		t.Fatalf("seeded supervision could not be inspected: %v", err)
	}
	if err := runtime.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	if code := f.app.Run([]string{"sessions", "supervision", runID, "--format=jsonl"}); code != 0 {
		t.Fatalf("sessions supervision returned %d: %s", code, f.err.String())
	}
	for _, want := range []string{`"type":"sessions.supervision"`, `"assignment_owner":"parent"`, `"assignment_owner":"child"`, `"attempt":2`, `"attempt":1`, `"current_attempt":2`, `"current_owner":"parent"`, `"archived":true`, `"next_action":"request_correction_retry_or_takeover"`, `"kind":"repeated_error"`, `"threshold":2`, `"available_actions":["inspect_current_supervision_and_change_strategy","inspect_current_supervision","continue_useful_work","change_strategy","continue_parent_work","request_correction_retry_or_takeover"]`} {
		if !strings.Contains(f.out.String(), want) {
			t.Fatalf("sessions supervision omitted %s: %s", want, f.out.String())
		}
	}
	f.out.Reset()
	f.err.Reset()
	providerCallsBeforeInspection := providerCalls.Load()
	if code := f.app.Run([]string{"sessions", "delegation-events", runID, "--format=jsonl"}); code != 0 {
		t.Fatalf("sessions delegation-events returned %d: %s", code, f.err.String())
	}
	if providerCalls.Load() != providerCallsBeforeInspection {
		t.Fatal("delegation event inspection invoked the provider")
	}
	for _, want := range []string{`"type":"sessions.delegation-events"`, `"plan_id":"` + runID + `"`, `"node_id":"repair"`, `"run_id":"` + childID + `"`, `"type":"assignment_transferred"`} {
		if !strings.Contains(f.out.String(), want) {
			t.Fatalf("delegation event export omitted %s: %s", want, f.out.String())
		}
	}
	if strings.Contains(f.out.String(), "missing regression check") {
		t.Fatalf("delegation event export exposed review text: %s", f.out.String())
	}
}

func TestCompactMissingRunIDIsUsageError(t *testing.T) {
	f := newFixture(t)
	if code := f.app.Run([]string{"compact", "--format=jsonl"}); code != 2 {
		t.Fatalf("expected usage error exit code 2, got %d (%s)", code, f.err.String())
	}
}

type countingCLIProvider struct {
	*agenttest.ScriptProvider
	calls *atomic.Int32
}

func (countingCLIProvider) ID() string { return "custom-cli" }

func (p countingCLIProvider) Stream(ctx context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	p.calls.Add(1)
	return p.ScriptProvider.Stream(ctx, req)
}

func TestCompactShortConversationIsInformativeNoOp(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int32
	var factoryCalls atomic.Int32
	cat, err := providercatalog.New(providercatalog.Entry{ID: "custom-cli", Factory: func(context.Context, config.Resolved, func(context.Context, string) (string, error)) (providers.Provider, error) {
		turns := []agenttest.ScriptedTurn{}
		if factoryCalls.Add(1) == 1 {
			turns = append(turns, agenttest.TextTurn("short reply"))
		}
		return countingCLIProvider{
			ScriptProvider: agenttest.NewScriptProvider(t, turns...),
			calls:          &calls,
		}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.ProviderCatalog = cat
	f.app.OpenStore = func(string, string) (credentials.Store, error) {
		return &extensionSecrets{value: "fixture-credential"}, nil
	}

	if code := f.app.Run([]string{"run", "hello", "--provider=custom-cli", "--model=scripted", "--format=jsonl"}); code != 0 {
		t.Fatalf("seed run failed with code %d: %s", code, f.err.String())
	}
	var runResult execution.Result
	for _, line := range strings.Split(strings.TrimSpace(f.out.String()), "\n") {
		if line == "" {
			continue
		}
		var evt struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatalf("invalid JSONL %q: %v", line, err)
		}
		if evt.Type == "execution.result" {
			if err := json.Unmarshal(evt.Data, &runResult); err != nil {
				t.Fatal(err)
			}
		}
	}
	if runResult.ID == "" {
		t.Fatalf("missing run ID from seed run: %s", f.out.String())
	}
	callsAfterRun := calls.Load()

	// JSONL mode
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"compact", runResult.ID, "--format=jsonl"}); code != 0 {
		t.Fatalf("compact jsonl failed with code %d: stdout=%s stderr=%s", code, f.out.String(), f.err.String())
	}
	var evt struct {
		SchemaVersion int                     `json:"schema_version"`
		Type          string                  `json:"type"`
		Data          execution.CompactResult `json:"data"`
	}
	lines := strings.Split(strings.TrimSpace(f.out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSONL line from compact, got %d: %s", len(lines), f.out.String())
	}
	if err := json.Unmarshal([]byte(lines[0]), &evt); err != nil {
		t.Fatalf("invalid compact JSONL %q: %v", lines[0], err)
	}
	if evt.SchemaVersion != 1 || evt.Type != "session.compacted" {
		t.Fatalf("unexpected compact event envelope: %+v", evt)
	}
	if evt.Data.Compacted || !evt.Data.NoEligiblePrefix || strings.TrimSpace(evt.Data.Message) == "" {
		t.Fatalf("expected informative no-op compact result, got %+v", evt.Data)
	}
	if calls.Load() != callsAfterRun {
		t.Fatalf("compact jsonl triggered extra inference calls: before=%d after=%d", callsAfterRun, calls.Load())
	}

	// Text mode
	f.out.Reset()
	f.err.Reset()
	if code := f.app.Run([]string{"compact", runResult.ID}); code != 0 {
		t.Fatalf("compact text failed with code %d: stdout=%s stderr=%s", code, f.out.String(), f.err.String())
	}
	if strings.TrimSpace(f.out.String()) == "" {
		t.Fatalf("expected informative message in compact text stdout, got empty")
	}
	if calls.Load() != callsAfterRun {
		t.Fatalf("compact text triggered extra inference calls: before=%d after=%d", callsAfterRun, calls.Load())
	}
}
