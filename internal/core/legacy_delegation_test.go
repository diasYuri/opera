package core_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	operasqlite "github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

const (
	legacyDelegationRunID           = "legacy-parent-01"
	legacyDelegationToolGeneration  = "859131014811df03f3c1a4ebd1d385785aea9296cbe83e2e0488da899ab4ce63"
	legacyDelegationSkillGeneration = ""
	legacyDelegationModeDigest      = "6d921a815ce6fddc212df4b17f375b99fb39d2d3ee7ab64826989156120a50c6"
	legacyDelegationProfileDigest   = "9b4ec3b70344fa06558c4b4324fd711f932ad6a2b1d1ef1baedee23404ccef9e"
)

type legacyDelegationFixture struct {
	Source struct {
		Commit    string `json:"commit"`
		Contract  string `json:"contract"`
		Sanitized bool   `json:"sanitized"`
	} `json:"source"`
	Run struct {
		Metadata   json.RawMessage `json:"metadata"`
		Checkpoint json.RawMessage `json:"checkpoint"`
		Session    json.RawMessage `json:"session"`
		Child      json.RawMessage `json:"child"`
	} `json:"run"`
}

func TestLegacyDelegationFixtureCanBeInspected(t *testing.T) {
	cfg := configuration(t)
	runtime := seedLegacyDelegationFixture(t, cfg)
	defer closeRuntime(t, runtime)

	sessions, err := runtime.Service.Sessions(context.Background(), 0, 10)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("legacy session catalog = %#v, %v", sessions, err)
	}
	if sessions[0].ID != legacyDelegationRunID || sessions[0].SessionID != "legacy-session-01" || sessions[0].Checkpoint != 7 {
		t.Fatalf("legacy session identity/checkpoint = %#v", sessions[0])
	}

	view, err := runtime.Service.Inspect(context.Background(), legacyDelegationRunID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Metadata.ToolGeneration != legacyDelegationToolGeneration || view.Metadata.AgentProfile != execmod.AgentProfileDefault ||
		view.Metadata.ProfileDigest != legacyDelegationProfileDigest || view.Metadata.RuntimeMode != execmod.RuntimeModeDefault ||
		view.Metadata.RuntimeModeDigest != legacyDelegationModeDigest {
		t.Fatalf("legacy tool generation/mode/profile = %q/%q:%q/%q:%q", view.Metadata.ToolGeneration,
			view.Metadata.RuntimeMode, view.Metadata.RuntimeModeDigest, view.Metadata.AgentProfile, view.Metadata.ProfileDigest)
	}
	if view.Snapshot.Version != 7 || view.Snapshot.Status != agent.RunRecoverable || len(view.Snapshot.Agent.Transcript) != 1 {
		t.Fatalf("legacy checkpoint was not read intact: version=%d status=%q transcript=%d", view.Snapshot.Version, view.Snapshot.Status, len(view.Snapshot.Agent.Transcript))
	}
	if len(view.Children) != 1 {
		t.Fatalf("legacy children = %#v", view.Children)
	}
	child := view.Children[0]
	if child.ID != "legacy-child-01" || child.ParentID != legacyDelegationRunID || child.Status != execmod.ChildCompleted || child.Version != 4 || child.Outcome.Checkpoint != 3 {
		t.Fatalf("legacy child contract = %#v", child)
	}
	if len(child.LegacyResult) != 0 || len(child.Request.Extra) != 0 || len(child.Extra) != 0 {
		t.Fatal("inspection exposed opaque legacy child data")
	}
	stored, err := runtime.Service.Work.Children(context.Background(), legacyDelegationRunID)
	if err != nil || len(stored) != 1 {
		t.Fatalf("read durable children after inspection: count=%d err=%v", len(stored), err)
	}
	child = stored[0]
	if string(child.LegacyResult) != `{"state":"completed","text":"Sanitized legacy child result","turns":1}` {
		t.Fatalf("legacy Y result was not preserved opaquely: %s", child.LegacyResult)
	}
	if string(child.Request.Extra["request_id"]) != `"sanitized-legacy-request"` || string(child.Extra["legacy_extension"]) != `{"retained":true}` {
		t.Fatalf("legacy child extension fields were not retained: request=%#v child=%#v", child.Request.Extra, child.Extra)
	}
}

func TestLegacyDelegationFixtureRejectsChangedToolGeneration(t *testing.T) {
	// This legacy checkpoint predates the built-in skill catalog. Keep the
	// user's installed skills out of the fixture so its catalog digest is stable.
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	cfg := configuration(t)
	runtime := seedLegacyDelegationFixture(t, cfg)
	closeRuntime(t, runtime)

	provider := namedProvider{agenttest.NewScriptProvider(t)}
	runtime, err := core.Open(context.Background(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	_, err = runtime.Service.Execute(context.Background(), execmod.Request{ID: legacyDelegationRunID}, nil)
	if err == nil || !strings.Contains(err.Error(), "tool generation differs from checkpoint") {
		t.Fatalf("legacy resume with a changed tool generation = %v", err)
	}
}

func TestLegacyParentCanCompleteWhenChildFailed(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	cfg := configuration(t)
	runtime := seedLegacyDelegationFixture(t, cfg)
	children, err := runtime.Service.Work.Children(context.Background(), legacyDelegationRunID)
	if err != nil || len(children) != 1 {
		closeRuntime(t, runtime)
		t.Fatalf("legacy child fixture = %#v, %v", children, err)
	}
	child := children[0]
	child.Status = execmod.ChildFailed
	child.Error = "legacy child provider failure"
	child.Outcome.State = "failed"
	child.Outcome.ExitCode = 1
	closeRuntime(t, runtime)
	store, err := operasqlite.Open(context.Background(), filepath.Join(cfg.Paths.Data, "opera.db"), cfg.Paths.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "children", child.ID, child); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	provider := namedProvider{agenttest.NewScriptProvider(t,
		agenttest.TextTurn("resumed after inspecting the failed legacy child"),
		agenttest.TextTurn("resumed after inspecting the failed legacy child"),
	)}
	runtime, err = core.Open(context.Background(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	metadata, err := runtime.Service.Metadata(t.Context(), legacyDelegationRunID)
	if err != nil {
		t.Fatal(err)
	}
	metadata.ToolGeneration = runtime.Extensions.PreDelegationGeneration()
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Service.Store.PutMetadata(t.Context(), "run:"+legacyDelegationRunID, encoded); err != nil {
		t.Fatal(err)
	}
	result, err := runtime.Service.Execute(context.Background(), execmod.Request{ID: legacyDelegationRunID}, nil)
	if err != nil || result.ExitCode != 0 || result.Text != "resumed after inspecting the failed legacy child" {
		t.Fatalf("legacy resume with failed child = %#v, %v", result, err)
	}
}

func seedLegacyDelegationFixture(t *testing.T, cfg config.Resolved) *core.Runtime {
	t.Helper()
	path := filepath.Join("testdata", "legacy_delegation", "aggregate.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture legacyDelegationFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode legacy fixture: %v", err)
	}
	if fixture.Source.Commit != "7e3446886cd3cc7c3a320748c075efd843d1319c" || !fixture.Source.Sanitized {
		t.Fatalf("fixture provenance/sanitization = %#v", fixture.Source)
	}
	seedRuntime, err := core.Open(context.Background(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return &legacyCountingProvider{FakeProvider: providertest.NewFakeProvider()}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	workspaceJSON, err := json.Marshal(cfg.Paths.Workspace)
	if err != nil {
		closeRuntime(t, seedRuntime)
		t.Fatal(err)
	}
	metadataText := strings.ReplaceAll(string(fixture.Run.Metadata), "$WORKSPACE", string(workspaceJSON[1:len(workspaceJSON)-1]))
	metadataRaw := []byte(metadataText)
	var metadata execmod.Metadata
	if err := json.Unmarshal(metadataRaw, &metadata); err != nil {
		t.Fatalf("decode legacy metadata: %v", err)
	}
	if metadata.ToolGeneration != legacyDelegationToolGeneration || metadata.SkillGeneration != legacyDelegationSkillGeneration || metadata.Workspace != cfg.Paths.Workspace {
		t.Fatalf("legacy fixture pins/workspace = tool %q, skills %q, workspace %q", metadata.ToolGeneration, metadata.SkillGeneration, metadata.Workspace)
	}
	var snapshot agent.Snapshot
	if err := json.Unmarshal(fixture.Run.Checkpoint, &snapshot); err != nil {
		t.Fatalf("decode legacy checkpoint: %v", err)
	}
	if snapshot.RunID != legacyDelegationRunID || snapshot.Version != 7 {
		t.Fatalf("legacy checkpoint fixture identity/version = %q/%d", snapshot.RunID, snapshot.Version)
	}
	var child execmod.Child
	if err := json.Unmarshal(fixture.Run.Child, &child); err != nil {
		t.Fatalf("decode legacy child fixture: %v", err)
	}

	if err := seedRuntime.Service.Store.PutMetadata(context.Background(), "run:"+legacyDelegationRunID, metadataRaw); err != nil {
		closeRuntime(t, seedRuntime)
		t.Fatal(err)
	}
	for expected := uint64(0); expected < snapshot.Version; expected++ {
		if err := seedRuntime.Service.Store.Save(context.Background(), legacyDelegationRunID, expected, snapshot); err != nil {
			closeRuntime(t, seedRuntime)
			t.Fatalf("seed legacy checkpoint version %d: %v", expected+1, err)
		}
	}
	for _, record := range []struct {
		bucket string
		key    string
		data   json.RawMessage
	}{{"sessions", legacyDelegationRunID, fixture.Run.Session}, {"children", child.ID, fixture.Run.Child}} {
		if err := seedRuntime.Service.Records.Put(context.Background(), record.bucket, record.key, record.data); err != nil {
			closeRuntime(t, seedRuntime)
			t.Fatalf("seed legacy %s record: %v", record.bucket, err)
		}
	}
	closeRuntime(t, seedRuntime)
	runtime, err := core.Open(context.Background(), cfg, core.Options{Profile: core.ProfileInspection})
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

type legacyCountingProvider struct {
	*providertest.FakeProvider
	streams int
}

func (*legacyCountingProvider) ID() string { return "openai" }

func (p *legacyCountingProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.streams++
	return p.FakeProvider.Stream(ctx, request)
}
