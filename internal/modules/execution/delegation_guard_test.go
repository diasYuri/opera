package execution

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

func TestDelegationModeGatesPlanAndSpawnAdvertisementAndCalls(t *testing.T) {
	guard := &Guard{}
	advertised := []ai.Tool{{Name: "subagent_plan"}, {Name: "subagent_review"}, {Name: "subagent_spawn"}, {Name: "subagent_list"}, {Name: "subagent_post"}, {Name: "subagent_read"}}

	guard.SetDelegationMode("restricted", delegationRestricted)
	if got := toolNames(guard.FilterTools("restricted", advertised)); got != "subagent_list" {
		t.Fatalf("restricted advertised %q", got)
	}
	guard.SetDelegationMode("off", delegationBoardOnly)
	if got := toolNames(guard.FilterTools("off", advertised)); got != "subagent_list,subagent_post,subagent_read" {
		t.Fatalf("off advertised %q", got)
	}
	called := false
	_, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "off", Name: "subagent_spawn"}, tools.ToolDescriptor{Name: "subagent_spawn"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called {
		t.Fatalf("off mode launched a child: called=%v err=%v", called, err)
	}

	guard.SetDelegationMode("enabled", delegationPlanned)
	if got := toolNames(guard.FilterTools("enabled", advertised)); got != "subagent_plan,subagent_review,subagent_spawn,subagent_list,subagent_post,subagent_read" {
		t.Fatalf("enabled advertised %q", got)
	}

	guard.SetLegacyContext("legacy", true)
	guard.SetDelegationMode("legacy", delegationLegacy)
	if got := toolNames(guard.FilterTools("legacy", advertised)); got != "subagent_spawn,subagent_list" {
		t.Fatalf("legacy checkpoint advertised new tools: %q", got)
	}
	called = false
	_, err = guard.Middleware(context.Background(), tools.ToolRequest{RunID: "legacy", Name: "subagent_post"}, tools.ToolDescriptor{Name: "subagent_post"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called {
		t.Fatalf("legacy checkpoint invoked a new board tool: called=%v err=%v", called, err)
	}
}

func TestEffectiveLegacyModeBlocksDirectPlanSubmission(t *testing.T) {
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace}
	work.Service.Guard = &Guard{}
	work.Service.Guard.SetDelegationMode("legacy-run", delegationRestricted)
	_, err := work.SubmitDelegationPlan(context.Background(), "legacy-run", DelegationPlan{
		Decision: "local",
		Reason:   "legacy runs cannot use the new planning contract",
	})
	if err == nil {
		t.Fatal("direct plan submission bypassed the effective legacy mode")
	}
	if _, err := work.GetDelegationPlan(context.Background(), "legacy-run"); err == nil {
		t.Fatal("blocked legacy plan submission wrote a plan")
	}
}

func TestEnabledWorkRegistersPlanningReviewAndBoardTools(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Records: store, Workspace: t.TempDir()}
	registry := tools.NewRegistry()
	if err := work.Register(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(context.Background()) }()
	for _, name := range []string{"subagent_plan", "subagent_review", "subagent_post", "subagent_read"} {
		descriptor, _, ok := registry.Get(name)
		if !ok {
			t.Errorf("enabled tool %q was not registered", name)
			continue
		}
		if !json.Valid(descriptor.InputSchema) {
			t.Errorf("tool %q has invalid schema %s", name, descriptor.InputSchema)
		}
	}
}

func TestGuardRevalidatesDeclaredWorkspaceScopes(t *testing.T) {
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace}
	_, err := work.SubmitDelegationPlan(context.Background(), "root", DelegationPlan{
		Decision: "delegate",
		Reason:   "parent integrates changes within a bounded scope",
		Nodes:    []DelegationNode{{ID: "parent-edit", Objective: "Integrate", Deliverable: "Updated CLI", Owner: "parent", ReadScope: []string{"docs"}, WriteScope: []string{"internal/cli"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	guard := &Guard{Workspace: workspace, Work: work}
	within := tools.ToolRequest{RunID: "root", Name: "write_file", Arguments: json.RawMessage(`{"path":"internal/cli/help.go"}`)}
	if err := guard.validateDelegationScope(context.Background(), within); err != nil {
		t.Fatalf("declared write path was rejected: %v", err)
	}
	outside := tools.ToolRequest{RunID: "root", Name: "write_file", Arguments: json.RawMessage(`{"path":"internal/main.go"}`)}
	if err := guard.validateDelegationScope(context.Background(), outside); err == nil {
		t.Fatal("write outside declared scope was accepted")
	}
	read := tools.ToolRequest{RunID: "root", Name: "read_file", Arguments: json.RawMessage(`{"path":"docs/guide.md"}`)}
	if err := guard.validateDelegationScope(context.Background(), read); err != nil {
		t.Fatalf("declared read path was rejected: %v", err)
	}
	shell := tools.ToolRequest{RunID: "root", Name: "run_command", Arguments: json.RawMessage(`{"command":"touch unknown"}`)}
	if err := guard.validateDelegationScope(context.Background(), shell); err == nil {
		t.Fatal("uncertain shell scope was accepted inside a constrained assignment")
	}
}

func toolNames(tools []ai.Tool) string {
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return strings.Join(names, ",")
}

func TestDelegationWorktreeScopes(t *testing.T) {
	ctx := context.Background()
	work := NewWork(newDelegationMemoryRecords(), 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	guard := &Guard{Workspace: work.Service.Workspace, Work: work}
	for id, scopes := range map[string][]string{"all": {"."}, "part": {".scratch/subagents/**", "internal/**", "docs/validation-*.md"}} {
		_, err := work.SubmitDelegationPlan(ctx, id, DelegationPlan{Decision: "delegate", Reason: "review", Nodes: []DelegationNode{{ID: "inspect", Owner: "parent", Objective: "inspect", Deliverable: "report", ReadScope: scopes}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	cwd, _ := json.Marshal(work.Service.Workspace)
	for _, tc := range []struct {
		id, name, args string
		ok             bool
	}{
		{"part", "find_files", `{"path":".scratch/subagents"}`, true},
		{"part", "read_file", `{"path":"docs/validation-05.md"}`, true},
		{"part", "read_file", `{"path":"docs/other.md"}`, false},
		{"part", "git_diff", `{"cwd":"internal","paths":["main.go"]}`, true},
		{"part", "git_diff", `{"cwd":"elsewhere","paths":["internal"]}`, false},
		{"part", "git_diff", `{"paths":["internal","private"]}`, false},
		{"part", "git_diff", `{"paths":["internal/../:(top)private"]}`, false},
		{"part", "git_status", `{"cwd":"internal","path":"internal"}`, false},
		{"part", "git_diff", `{"cwd":"internal"}`, false},
		{"all", "git_status", `{"cwd":` + string(cwd) + `}`, true},
		{"all", "git_diff", `{"cwd":` + string(cwd) + `,"max_output_bytes":20000}`, true},
		{"all", "git_log", `{}`, true},
		{"all", "write_file", `{"path":"internal/main.go"}`, false},
	} {
		err := guard.validateDelegationScope(ctx, tools.ToolRequest{RunID: tc.id, Name: tc.name, Arguments: json.RawMessage(tc.args)})
		if (err == nil) != tc.ok {
			t.Errorf("%s %s %s allowed=%v, err=%v", tc.id, tc.name, tc.args, tc.ok, err)
		}
	}
}

func TestGitAuthorizationRequiresExplicitReadCapability(t *testing.T) {
	for _, tc := range []struct {
		mode, capability string
		sensitive        bool
		want             policy.DecisionKind
	}{
		{"ask", "git.read", false, policy.DecisionAllow},
		{"read-only", "git.read", false, policy.DecisionAllow},
		{"ask", "git.read", true, policy.DecisionRequireApproval},
		{"ask", "git.write", false, policy.DecisionRequireApproval},
		{"ask", "", false, policy.DecisionRequireApproval},
		{"read-only", "git.write", false, policy.DecisionDeny},
	} {
		result, err := Policy(tc.mode).Decide(context.Background(), policy.Request{ToolName: "git", Capability: tc.capability, Sensitive: tc.sensitive})
		if err != nil || result.Kind != tc.want {
			t.Errorf("%+v got %v %v", tc, result.Kind, err)
		}
	}
}
