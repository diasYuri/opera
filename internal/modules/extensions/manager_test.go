package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/platform"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/workspace"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/extensions/wasm"
	"github.com/diasYuri/y/pkg/tools"
)

func testConfig(t *testing.T) config.Resolved {
	t.Helper()
	root := t.TempDir()
	cfg, err := config.Load(config.Options{Paths: platform.Paths{Workspace: filepath.Join(root, "workspace"), Data: filepath.Join(root, "data")}})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
func TestSettingsConsentIsolationAndUnsupportedGrants(t *testing.T) {
	cfg := testConfig(t)
	settings := Settings{Version: 1, MCP: []Server{{Name: "test", Transport: "stdio", Command: "missing"}}}
	if err := Save(cfg, settings); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	digest := ServerDigest(loaded.MCP[0])
	loaded.MCP[0].Args = []string{"changed"}
	if digest == ServerDigest(loaded.MCP[0]) {
		t.Fatal("arguments did not invalidate consent")
	}
	loaded.WASM = []Module{{ID: "test", Directory: t.TempDir(), Grants: []string{"filesystem"}}}
	if err := loaded.Validate(); err == nil {
		t.Fatal("unsupported host grant accepted")
	}
	cfg.Values["extensions.file"] = config.Value{Value: filepath.Join(cfg.Paths.Workspace, "extensions.toml")}
	if err := Save(cfg, settings); err == nil {
		t.Fatal("workspace-controlled activation accepted")
	}
}

func TestHistoricalToolGenerationsMatchCompositionsWithPreClose(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	makeManager := func(excluded ...string) (*Manager, *tools.Registry) {
		excludedNames := make(map[string]bool, len(excluded))
		for _, name := range excluded {
			excludedNames[name] = true
		}
		registry := tools.NewRegistry()
		noop := tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		names := []string{"read_file", execution.SessionContextNote, execution.SessionContextReadToolName, "subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry", "subagent_close"}
		names = append(names, execution.GitReadToolNames()...)
		for _, name := range names {
			if excludedNames[name] {
				continue
			}
			if err := registry.Add(tools.ToolDescriptor{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}, noop); err != nil {
				t.Fatal(err)
			}
		}
		manager, err := New(ctx, cfg, registry, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		manager.PreGitReadView = func(context.Context, string, string) bool { return true }
		manager.PreTakeoverView = func(context.Context, string, string) bool { return true }
		manager.PreRetryView = func(context.Context, string, string) bool { return true }
		manager.PreCloseView = func(context.Context, string, string) bool { return true }
		manager.LegacyContextView = func(context.Context, string, string) bool { return true }
		t.Cleanup(func() {
			if err := manager.Close(ctx); err != nil {
				t.Error(err)
			}
			if err := registry.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		return manager, registry
	}

	gitTools := execution.GitReadToolNames()
	current, _ := makeManager()
	preGitRead, _ := makeManager(gitTools...)
	preClose, preCloseRegistry := makeManager(append([]string{"subagent_close"}, gitTools...)...)
	preRetry, _ := makeManager(append([]string{"subagent_retry", "subagent_close"}, gitTools...)...)
	preTakeover, _ := makeManager(append([]string{"subagent_takeover", "subagent_retry", "subagent_close"}, gitTools...)...)
	preContextRead, _ := makeManager(append([]string{"subagent_takeover", "subagent_retry", "subagent_close", execution.SessionContextReadToolName}, gitTools...)...)
	if _, _, ok := preCloseRegistry.Get("subagent_takeover"); !ok {
		t.Fatal("pre-close composition omitted subagent_takeover")
	}
	if _, _, ok := preCloseRegistry.Get("subagent_retry"); !ok {
		t.Fatal("pre-close composition omitted subagent_retry")
	}
	if _, _, ok := preCloseRegistry.Get("subagent_close"); ok {
		t.Fatal("pre-close composition registered subagent_close")
	}
	if got := current.PreGitReadGeneration(); got != preGitRead.ToolGeneration() {
		t.Fatalf("pre-git-read generation = %q, genuine pre-git-read composition = %q", got, preGitRead.ToolGeneration())
	}
	if got := current.PreCloseGeneration(); got != preClose.ToolGeneration() {
		t.Fatalf("pre-close generation = %q, genuine pre-close composition = %q", got, preClose.ToolGeneration())
	}
	if got := current.PreRetryGeneration(); got != preRetry.ToolGeneration() {
		t.Fatalf("pre-retry generation = %q, genuine pre-retry composition = %q", got, preRetry.ToolGeneration())
	}
	if got := current.PreTakeoverGeneration(); got != preTakeover.ToolGeneration() {
		t.Fatalf("pre-takeover generation = %q, genuine pre-takeover composition = %q", got, preTakeover.ToolGeneration())
	}
	if got := current.PreContextReadGeneration(); got != preContextRead.ToolGeneration() {
		t.Fatalf("pre-context-read generation = %q, genuine pre-context-read composition = %q", got, preContextRead.ToolGeneration())
	}
}

func TestPreAlternativeGroupCheckpointUsesHistoricalPlanDescriptor(t *testing.T) {
	ctx := context.Background()
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(ctx) }()
	if err := execution.NewWork(nil, 2, 1).Register(registry); err == nil || !strings.Contains(err.Error(), "subagent board requires a configured work service") {
		t.Fatalf("register work descriptors before board setup: %v", err)
	}
	if err := registry.Add(tools.ToolDescriptor{Name: "task_criteria", InputSchema: json.RawMessage(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		return tools.ToolResponse{}, nil
	})); err != nil {
		t.Fatal(err)
	}
	manager, err := New(ctx, testConfig(t), registry, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	manager.PreAlternativeGroupView = func(context.Context, string, string) bool { return true }
	previous := manager.PreAlternativeGroupGeneration()
	if previous == "" || previous == manager.ToolGeneration() {
		t.Fatalf("pre-alternative generation = %q, current = %q", previous, manager.ToolGeneration())
	}
	previousWork := manager.PreAlternativeGroupWorkGeneration()
	if previousWork == "" || previousWork == manager.WorkToolGeneration() {
		t.Fatalf("pre-alternative work generation = %q, current = %q", previousWork, manager.WorkToolGeneration())
	}
	manager.PreAlternativeGroupView = func(_ context.Context, runID, generation string) bool {
		return (runID == "pre-alternative" && generation == previous) || (runID == "pre-alternative-work" && generation == previousWork)
	}
	runCtx := agent.WithRuntimeIdentity(ctx, agent.RuntimeIdentity{RunID: "pre-alternative"})
	view, err := manager.AcquireRuntimeView(runCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if want := "opera:pre-alternative:" + previous; view.Info().ID != want {
		t.Fatalf("runtime view ID = %q, want %q", view.Info().ID, want)
	}
	foundPlan := false
	for _, descriptor := range view.Tools().List() {
		if descriptor.Name != "subagent_plan" {
			continue
		}
		foundPlan = true
		if descriptor.Description != preAlternativeGroupDescriptionForTest() {
			t.Fatalf("historical plan description = %q", descriptor.Description)
		}
		var schema struct {
			Properties map[string]struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(descriptor.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema.Properties["nodes"].Items.Properties["alternative_group"]; ok {
			t.Fatal("historical runtime view exposes alternative_group")
		}
		break
	}
	if !foundPlan {
		t.Fatal("runtime view did not contain subagent_plan")
	}

	workCtx := agent.WithRuntimeIdentity(ctx, agent.RuntimeIdentity{RunID: "pre-alternative-work"})
	workView, err := manager.AcquireRuntimeView(workCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = workView.Close() }()
	if want := "opera:pre-alternative-work:" + previousWork; workView.Info().ID != want {
		t.Fatalf("work runtime view ID = %q, want %q", workView.Info().ID, want)
	}
	foundWorkTool := false
	for _, descriptor := range workView.Tools().List() {
		if execution.IsWorkContractTool(descriptor.Name) {
			foundWorkTool = true
			break
		}
	}
	if !foundWorkTool {
		t.Fatal("historical work runtime view omitted work contract tools")
	}
}

func preAlternativeGroupDescriptionForTest() string {
	return "Record a local execution decision or submit a complete, validated DAG of independently verifiable assignments with disjoint workspace-relative scopes. Conflict-free ready nodes start automatically up to capacity."
}

func TestReloadRollbackAndSafePoint(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(ctx) }()
	m, err := New(ctx, cfg, registry, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close(ctx) }()
	before := m.Digest()
	settings := m.Settings
	settings.Memory.Enabled = true
	if err := Save(cfg, settings); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(ctx); err == nil {
		t.Fatal("unsupported live memory replacement accepted")
	}
	if before != m.Digest() {
		t.Fatal("failed reload changed generation")
	}
	denied := errors.New("busy")
	m.safePoint = func(context.Context, string, func() error) error { return denied }
	if !errors.Is(m.Reload(ctx), denied) {
		t.Fatal("safe point bypassed")
	}
}
func TestReadBridgeUsesDurableCapturedRegistry(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(ctx) }()
	guard := &execution.Guard{Queue: &workspace.Queue{}}
	if err := registry.AddExecutionMiddleware(guard.Middleware); err != nil {
		t.Fatal(err)
	}
	m, err := New(ctx, cfg, registry, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close(ctx) }()
	var calls int
	if err := registry.Add(tools.ToolDescriptor{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		calls++
		return tools.ToolResponse{}, nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := registry.Add(tools.ToolDescriptor{Name: "wasm_test", InputSchema: json.RawMessage(`{"type":"object"}`)}, tools.ToolHandlerFunc(func(ctx context.Context, _ tools.ToolRequest) (tools.ToolResponse, error) {
		_, err := m.invokeReadTool(ctx, "test", "read_file", json.RawMessage(`{}`))
		return tools.ToolResponse{}, err
	})); err != nil {
		t.Fatal(err)
	}
	events := &observedOperations{InMemoryEventStore: agent.NewInMemoryEventStore(), names: map[string]int{}}
	runner := agent.NewAgentRunner(agenttest.NewScriptProvider(t, agenttest.ToolTurn("wasm_test", `{}`), agenttest.TextTurn("done")), registry, agent.WithRunnerStateStore(agent.NewInMemoryStateStore()), agent.WithRunnerOperationStore(events), agent.WithRunnerAgentOptions(m.AgentOptions()...))
	defer func() { _ = runner.Close(ctx) }()
	if _, err := runner.Run(ctx, agent.RunRequest{RunID: "bridge", Prompt: "read"}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("read calls=%d", calls)
	}
	if events.names["read_file"] != 1 || events.names["wasm_test"] != 1 {
		t.Fatalf("durable operations missing: %v", events.names)
	}
	if _, err := m.invokeReadTool(ctx, "test", "read_file", json.RawMessage(`{}`)); err == nil {
		t.Fatal("bridge allowed missing durable view")
	}
	if _, err := m.invokeReadTool(ctx, "test", "write_file", json.RawMessage(`{}`)); err == nil {
		t.Fatal("bridge allowed a mutation")
	}
	if got := m.allowCapability(wasm.CapabilityRequest{ExtensionID: "test", Capability: wasm.CapYTools}); got != wasm.DecisionDeny {
		t.Fatal("ungranted host call accepted")
	}

}

type observedOperations struct {
	*agent.InMemoryEventStore
	names map[string]int
}

func (s *observedOperations) BeginOperation(ctx context.Context, op agent.OperationRecord) (agent.OperationRecord, bool, error) {
	s.names[op.ToolName]++
	return s.InMemoryEventStore.BeginOperation(ctx, op)
}

func TestConsentStoreRejectsParentSymlinkIntoWorkspace(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Paths.Workspace, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "workspace-alias")
	if err := os.Symlink(cfg.Paths.Workspace, alias); err != nil {
		t.Skip("symlinks unavailable", err)
	}
	cfg.Values["extensions.file"] = config.Value{Value: filepath.Join(alias, "consent.toml")}
	if err := Save(cfg, Settings{Version: 1}); err == nil {
		t.Fatal("parent symlink redirected consent into workspace")
	}
}

func TestSessionContextReadLegacyGenerationsAndWASMBridgeDenial(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(ctx) }()

	noop := tools.ToolHandlerFunc(func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		return tools.ToolResponse{}, nil
	})
	for _, name := range []string{"read_file", execution.SessionContextNote, execution.SessionContextReadToolName, "subagent_plan"} {
		if err := registry.Add(tools.ToolDescriptor{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}, noop); err != nil {
			t.Fatal(err)
		}
	}

	m, err := New(ctx, cfg, registry, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close(ctx) }()

	// WASM read bridge MUST deny session_context_read.
	if _, err := m.invokeReadTool(ctx, "test", execution.SessionContextReadToolName, json.RawMessage(`{"action":"search"}`)); err == nil {
		t.Fatal("WASM read bridge must reject session_context_read")
	}

	m.PreDelegationView = func(context.Context, string, string) bool { return false }
	m.LegacyContextView = func(context.Context, string, string) bool { return false }

	cur := m.ToolGeneration()
	preRead := m.PreContextReadGeneration()
	preDel := m.PreDelegationGeneration()
	legacy := m.LegacyToolGeneration()
	withoutCtx := m.WithoutContextGeneration()

	for label, gen := range map[string]string{
		"current":        cur,
		"preContextRead": preRead,
		"preDelegation":  preDel,
		"legacy":         legacy,
		"withoutContext": withoutCtx,
	} {
		if gen == "" {
			t.Fatalf("%s generation was empty", label)
		}
	}
	if cur == preRead || preRead == preDel || preDel == legacy || preRead == withoutCtx {
		t.Fatalf("expected distinct generations: cur=%s preRead=%s preDel=%s legacy=%s withoutCtx=%s", cur, preRead, preDel, legacy, withoutCtx)
	}
	if got := m.WithoutContextGeneration(); got != withoutCtx {
		t.Fatalf("WithoutContextGeneration() = %q, want %q", got, withoutCtx)
	}

	// AcquireRuntimeView pins preContextRead generation when LegacyContextView recognizes it.
	m.LegacyContextView = func(_ context.Context, runID, generation string) bool {
		return runID == "run-gen3" && generation == preRead
	}
	runCtx := agent.WithRuntimeIdentity(ctx, agent.RuntimeIdentity{RunID: "run-gen3"})
	view, err := m.AcquireRuntimeView(runCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if want := "opera:run-gen3:" + preRead; view.Info().ID != want {
		t.Fatalf("AcquireRuntimeView ID = %q, want %q", view.Info().ID, want)
	}
}
