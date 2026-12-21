package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

func TestDelegationModeGatesPlanAndSpawnAdvertisementAndCalls(t *testing.T) {
	guard := &Guard{}
	advertised := []ai.Tool{{Name: "subagent_plan"}, {Name: "subagent_review"}, {Name: "subagent_takeover"}, {Name: "subagent_retry"}, {Name: "subagent_close"}, {Name: "subagent_spawn"}, {Name: "subagent_list"}, {Name: "subagent_post"}, {Name: "subagent_read"}}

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
	if got := toolNames(guard.FilterTools("enabled", advertised)); got != "subagent_plan,subagent_review,subagent_takeover,subagent_retry,subagent_close,subagent_spawn,subagent_list,subagent_post,subagent_read" {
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
	for _, name := range []string{"subagent_plan", "subagent_review", "subagent_takeover", "subagent_retry", "subagent_close", "subagent_post", "subagent_read"} {
		descriptor, _, ok := registry.Get(name)
		if !ok {
			t.Errorf("enabled tool %q was not registered", name)
			continue
		}
		if !json.Valid(descriptor.InputSchema) {
			t.Errorf("tool %q has invalid schema %s", name, descriptor.InputSchema)
		}
		if name == "subagent_plan" {
			var schema struct {
				Properties map[string]struct {
					Items struct {
						Properties map[string]struct {
							Type    string `json:"type"`
							Default *bool  `json:"default"`
						} `json:"properties"`
					} `json:"items"`
				} `json:"properties"`
			}
			if err := json.Unmarshal(descriptor.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			optional := schema.Properties["nodes"].Items.Properties["optional"]
			if optional.Type != "boolean" || optional.Default == nil || *optional.Default {
				t.Errorf("optional plan assignment schema = %+v", optional)
			}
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
	shell := tools.ToolRequest{RunID: "root", Name: "bash", Arguments: json.RawMessage(`{"command":"touch unknown"}`)}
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

func TestDelegationScopeWorktreeScopes(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	guard := &Guard{Workspace: work.Service.Workspace, Work: work}
	_, err := work.SubmitDelegationPlan(ctx, "all", DelegationPlan{Decision: "delegate", Reason: "review", Nodes: []DelegationNode{{ID: "inspect", Owner: "parent", Objective: "inspect", Deliverable: "report", ReadScope: []string{"."}}}})
	if err != nil {
		t.Fatal(err)
	}
	partScopes := []string{".scratch/subagents/**", "internal/**", "docs/validation-*.md"}
	part := Child{ID: "part", ParentID: "root", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", part.ID, part); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, part.ParentID, DelegationPlan{ParentID: part.ParentID, Nodes: []DelegationNode{{ID: "part", Owner: "child", ChildID: part.ID, State: "running", ReadScope: partScopes}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, name, args string
		ok             bool
	}{
		{"part", "find_files", `{"path":".scratch/subagents"}`, true},
		{"part", "read_file", `{"path":"docs/validation-05.md"}`, true},
		{"part", "read_file", `{"path":"docs/other.md"}`, false},
		{"part", "bash", `{"command":"git","args":["diff","--","internal/main.go"]}`, false},

		{"all", "write_file", `{"path":"internal/main.go"}`, false},
	} {
		err := guard.validateDelegationScope(ctx, tools.ToolRequest{RunID: tc.id, Name: tc.name, Arguments: json.RawMessage(tc.args)})
		if (err == nil) != tc.ok {
			t.Errorf("%s %s %s allowed=%v, err=%v", tc.id, tc.name, tc.args, tc.ok, err)
		}
	}
}

func TestParentAssignmentKeepsSupervisionReadsAndGuardedWrites(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	guard.SetDelegationMode("root", delegationPlanned)
	if _, err := work.SubmitDelegationPlan(ctx, "root", DelegationPlan{Decision: "delegate", Reason: "integrate the reviewed work", Nodes: []DelegationNode{{ID: "local", Owner: "parent", Objective: "Integrate", Deliverable: "Integrated changes", ReadScope: []string{"internal"}, WriteScope: []string{"internal"}}}}); err != nil {
		t.Fatal(err)
	}

	read := tools.ToolRequest{RunID: "root", Name: "read_file", Arguments: json.RawMessage(`{"path":"docs/adr/016-delegation.md"}`)}
	called := false
	if _, err := guard.Middleware(ctx, read, tools.ToolDescriptor{Name: read.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("parent supervision read beyond the local assignment was blocked: called=%v err=%v", called, err)
	}

	write := tools.ToolRequest{RunID: "root", Name: "write_file", Arguments: json.RawMessage(`{"path":"docs/adr/016-delegation.md"}`)}
	called = false
	if _, err := guard.Middleware(ctx, write, tools.ToolDescriptor{Name: write.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("parent write outside its declared scope was not blocked by Guard: called=%v err=%v", called, err)
	}

}

func TestDelegationScopeRejectsSymlinkedReadPath(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(workspace, "outside-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}

	readRequest := tools.ToolRequest{RunID: "root", Name: "read_file", Arguments: json.RawMessage(`{"path":"outside-link/change.go"}`)}
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{ParentID: "root", Nodes: []DelegationNode{{ID: "local", Owner: "parent", State: "running", WriteScope: []string{"internal"}}}}); err != nil {
		t.Fatal(err)
	}
	called := false
	if _, err := guard.Middleware(ctx, readRequest, tools.ToolDescriptor{Name: readRequest.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatal("read through a symlink outside the workspace was accepted")
	}
}

func TestDelegationScopeRejectsSymlinkedWriteScopeEscape(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(workspace, "outside-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	if _, err := work.SubmitDelegationPlan(ctx, "root", DelegationPlan{Decision: "delegate", Reason: "bounded integration", Nodes: []DelegationNode{{ID: "local", Owner: "parent", Objective: "edit", Deliverable: "updated file", WriteScope: []string{"outside-link"}}}}); err != nil {
		t.Fatal(err)
	}
	writeRequest := tools.ToolRequest{RunID: "root", Name: "write_file", Arguments: json.RawMessage(`{"path":"outside-link/new.go"}`)}
	called := false
	if _, err := guard.Middleware(ctx, writeRequest, tools.ToolDescriptor{Name: writeRequest.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatal("write through a symlink outside the workspace was accepted")
	}
}

func TestDelegationScopeAllowsInWorkspaceSymlinkScopeAlias(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "internal"), filepath.Join(workspace, "inside-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	if _, err := work.SubmitDelegationPlan(ctx, "root", DelegationPlan{Decision: "delegate", Reason: "bounded integration", Nodes: []DelegationNode{{ID: "local", Owner: "parent", Objective: "edit", Deliverable: "updated file", WriteScope: []string{"inside-link"}}}}); err != nil {
		t.Fatal(err)
	}
	request := tools.ToolRequest{RunID: "root", Name: "write_file", Arguments: json.RawMessage(`{"path":"internal/new.go"}`)}
	called := false
	if _, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("write through canonical target of declared in-workspace symlink was blocked: called=%v err=%v", called, err)
	}
}

func TestParentChildKeepsInheritedAssignmentReadLimit(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	child := Child{ID: "child", ParentID: "root", Depth: 1, Status: ChildRunning, attempt: 1, owner: "owner"}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.setActiveClaim(child)
	defer work.clearActiveClaim(child.ID, child.attempt, child.owner)
	if err := store.Put(ctx, delegationPlanKind, child.ParentID, DelegationPlan{ParentID: child.ParentID, Nodes: []DelegationNode{{ID: "child-scope", Owner: "child", ChildID: child.ID, State: "running", ReadScope: []string{"internal"}, WriteScope: []string{"internal"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, child.ID, DelegationPlan{ParentID: child.ID, Nodes: []DelegationNode{{ID: "local", Owner: "parent", State: "running", ReadScope: []string{"."}, WriteScope: []string{"."}}}}); err != nil {
		t.Fatal(err)
	}
	read := tools.ToolRequest{RunID: child.ID, Name: "read_file", Arguments: json.RawMessage(`{"path":"docs/adr/016-delegation.md"}`)}
	called := false
	if _, err := guard.Middleware(ctx, read, tools.ToolDescriptor{Name: read.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("child parent read outside the inherited scope was allowed: called=%v err=%v", called, err)
	}
}

func TestNestedParentWritesStayInsideInheritedAndLocalAssignments(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		inheritedRead  []string
		inheritedWrite []string
		localRead      []string
		localWrite     []string
		readPath       string
		writePath      string
	}{
		{name: "local write limit", inheritedRead: []string{"internal"}, inheritedWrite: []string{"internal"}, localRead: []string{"internal/narrow"}, localWrite: []string{"internal/narrow"}, readPath: "internal/other.go", writePath: "internal/other.go"},
		{name: "inherited write limit", inheritedRead: []string{"."}, inheritedWrite: []string{"internal/narrow"}, localRead: []string{"."}, localWrite: []string{"internal"}, readPath: "internal/other.go", writePath: "internal/other.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			store := newDelegationMemoryRecords()
			work := NewWork(store, 2, 1)
			guard := &Guard{Workspace: workspace, Work: work}
			work.Service = &Service{Workspace: workspace, Guard: guard}
			child := Child{ID: "child", ParentID: "root", Depth: 1, Status: ChildRunning, attempt: 1, owner: "owner"}
			if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
				t.Fatal(err)
			}
			work.setActiveClaim(child)
			defer work.clearActiveClaim(child.ID, child.attempt, child.owner)
			if err := store.Put(ctx, delegationPlanKind, child.ParentID, DelegationPlan{ParentID: child.ParentID, Nodes: []DelegationNode{{ID: "child-scope", Owner: "child", ChildID: child.ID, State: "running", ReadScope: tc.inheritedRead, WriteScope: tc.inheritedWrite}}}); err != nil {
				t.Fatal(err)
			}
			if err := store.Put(ctx, delegationPlanKind, child.ID, DelegationPlan{ParentID: child.ID, Nodes: []DelegationNode{{ID: "local", Owner: "parent", State: "running", ReadScope: tc.localRead, WriteScope: tc.localWrite}}}); err != nil {
				t.Fatal(err)
			}
			read := tools.ToolRequest{RunID: child.ID, Name: "read_file", Arguments: json.RawMessage(`{"path":"` + tc.readPath + `"}`)}
			readCalled := false
			if _, err := guard.Middleware(ctx, read, tools.ToolDescriptor{Name: read.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				readCalled = true
				return tools.ToolResponse{}, nil
			}); err != nil || !readCalled {
				t.Fatalf("inherited supervision read was narrowed by local assignment: %v", err)
			}
			write := tools.ToolRequest{RunID: child.ID, Name: "write_file", Arguments: json.RawMessage(`{"path":"` + tc.writePath + `"}`)}
			writeCalled := false
			if _, err := guard.Middleware(ctx, write, tools.ToolDescriptor{Name: write.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				writeCalled = true
				return tools.ToolResponse{}, nil
			}); err == nil || writeCalled {
				t.Fatal("write outside one of the active assignment scopes was accepted")
			}
		})
	}
}

func TestUnknownToolsCannotClaimGitReadCapability(t *testing.T) {
	for _, tc := range []struct {
		mode, name, capability string
		sensitive              bool
		want                   policy.DecisionKind
	}{
		{"ask", "git", "git.read", false, policy.DecisionRequireApproval},
		{"read-only", "git", "git.read", false, policy.DecisionDeny},
		{"ask", "bash", "process.exec", false, policy.DecisionRequireApproval},
		{"read-only", "bash", "process.exec", false, policy.DecisionDeny},
	} {
		result, err := Policy(tc.mode).Decide(context.Background(), policy.Request{ToolName: tc.name, Capability: tc.capability, Sensitive: tc.sensitive})
		if err != nil || result.Kind != tc.want {
			t.Errorf("%+v got %v %v", tc, result.Kind, err)
		}
	}
}

func TestDelegationScopeGitReadTools(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace}
	guard := &Guard{Workspace: workspace, Work: work}

	if _, err := work.SubmitDelegationPlan(ctx, "root", DelegationPlan{
		Decision: "delegate",
		Reason:   "review and integrate changes",
		Nodes: []DelegationNode{
			{ID: "parent-work", Owner: "parent", Objective: "integrate", Deliverable: "diff", ReadScope: []string{"internal/a"}, WriteScope: []string{"internal/a"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	fullChild := Child{ID: "child-full", ParentID: "parent-a", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", fullChild.ID, fullChild); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, fullChild.ParentID, DelegationPlan{
		ParentID: fullChild.ParentID,
		Nodes:    []DelegationNode{{ID: "review-all", Owner: "child", ChildID: fullChild.ID, State: "running", ReadScope: []string{"."}}},
	}); err != nil {
		t.Fatal(err)
	}

	narrowChild := Child{ID: "child-narrow", ParentID: "parent-b", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", narrowChild.ID, narrowChild); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, narrowChild.ParentID, DelegationPlan{
		ParentID: narrowChild.ParentID,
		Nodes:    []DelegationNode{{ID: "review-narrow", Owner: "child", ChildID: narrowChild.ID, State: "running", ReadScope: []string{"internal/a", "docs/validation-*.md"}}},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		runID string
		name  string
		args  string
		ok    bool
	}{
		{"root", "git_status", `{}`, true},
		{"root", "git_diff", `{}`, true},
		{"root", "git_diff", `{"paths":["docs/other.md"]}`, true},
		{"root", "git_log", `{}`, true},
		{"root", "git_diff", `{"cwd":"../outside"}`, false},

		{"child-full", "git_status", `{}`, true},
		{"child-full", "git_diff", `{}`, true},
		{"child-full", "git_log", `{"max_count":5}`, true},
		{"child-full", "git_show", `{"commit":"HEAD"}`, true},
		{"child-full", "git_history", `{"path":"internal/a/x.go"}`, true},
		{"child-full", "git_blame", `{"path":"internal/a/x.go"}`, true},
		{"child-full", "git_search_history", `{"query":"foo"}`, true},
		{"child-full", "git_diff", `{"paths":["../escape.go"]}`, false},
		{"child-full", "git_diff", `{"paths":[":(top)internal/a/x.go"]}`, false},
		{"child-full", "git_commit", `{"message":"nope"}`, false},
		{"child-full", "bash", `{"command":"git status"}`, false},

		{"child-narrow", "git_status", `{}`, false},
		{"child-narrow", "git_status", `{"cwd":"internal/a"}`, false},
		{"child-narrow", "git_status", `{"paths":["internal/a"]}`, false},
		{"child-narrow", "git_diff", `{}`, false},
		{"child-narrow", "git_diff", `{"cwd":"internal/a"}`, false},
		{"child-narrow", "git_diff", `{"paths":["internal/a/x.go"]}`, true},
		{"child-narrow", "git_diff", `{"cwd":"internal","paths":["a/x.go"]}`, true},
		{"child-narrow", "git_diff", `{"paths":["internal/a/x.go","internal/b/y.go"]}`, false},
		{"child-narrow", "git_diff", `{"paths":["internal/b/y.go"]}`, false},
		{"child-narrow", "git_diff", `{"paths":[":(top)internal/a/x.go"]}`, false},
		{"child-narrow", "git_diff", `{"cwd":"../outside","paths":["a/x.go"]}`, false},
		{"child-narrow", "git_diff", `{"paths":["docs/validation-05.md"]}`, true},
		{"child-narrow", "git_diff", `{"paths":["docs/other.md"]}`, false},
		{"child-narrow", "git_log", `{}`, false},
		{"child-narrow", "git_log", `{"paths":["internal/a"]}`, true},
		{"child-narrow", "git_log", `{"paths":["internal/b"]}`, false},
		{"child-narrow", "git_show", `{"commit":"HEAD"}`, false},
		{"child-narrow", "git_show", `{"commit":"HEAD","path":"internal/a/x.go"}`, true},
		{"child-narrow", "git_show", `{"commit":"HEAD","path":"internal/b/x.go"}`, false},
		{"child-narrow", "git_history", `{}`, false},
		{"child-narrow", "git_history", `{"path":"internal/a/x.go"}`, true},
		{"child-narrow", "git_history", `{"path":"internal/b/x.go"}`, false},
		{"child-narrow", "git_blame", `{"path":"docs/validation-05.md"}`, true},
		{"child-narrow", "git_blame", `{"path":"docs/other.md"}`, false},
		{"child-narrow", "git_search_history", `{"query":"foo"}`, false},
		{"child-narrow", "git_search_history", `{"query":"foo","path":"internal/a"}`, true},
		{"child-narrow", "git_search_history", `{"query":"foo","path":"internal/b"}`, false},
	} {
		err := guard.validateDelegationScope(ctx, tools.ToolRequest{
			RunID:     tc.runID,
			Name:      tc.name,
			Arguments: json.RawMessage(tc.args),
		})
		if (err == nil) != tc.ok {
			t.Errorf("%s %s %s allowed=%v, want %v (err=%v)", tc.runID, tc.name, tc.args, err == nil, tc.ok, err)
		}
	}
}

func TestGuardFilterToolsContextHidesDisallowedScopedTools(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace}
	guard := &Guard{Workspace: workspace, Work: work}

	advertised := []ai.Tool{
		{Name: "read_file"},
		{Name: "write_file"},
		{Name: "edit"},
		{Name: "patch"},
		{Name: "bash"},
		{Name: "search_text"},
		{Name: "git_status"},
		{Name: "git_diff"},
		{Name: "git_log"},
		{Name: "subagent_list"},
		{Name: "subagent_review"},
	}

	if got := toolNames(guard.FilterToolsContext(ctx, "unconstrained", advertised)); !strings.Contains(got, "bash") || !strings.Contains(got, "write_file") || !strings.Contains(got, "git_status") {
		t.Fatalf("unconstrained filtered tools = %q", got)
	}

	roChild := Child{ID: "child-ro", ParentID: "root-ro", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", roChild.ID, roChild); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, roChild.ParentID, DelegationPlan{
		ParentID: roChild.ParentID,
		Nodes:    []DelegationNode{{ID: "review", Owner: "child", ChildID: roChild.ID, State: "running", ReadScope: []string{"."}}},
	}); err != nil {
		t.Fatal(err)
	}
	roFiltered := guard.FilterToolsContext(ctx, roChild.ID, advertised)
	for _, tool := range roFiltered {
		switch tool.Name {
		case "bash", "write_file", "edit", "patch":
			t.Fatalf("read-only child advertised disallowed tool %q: %q", tool.Name, toolNames(roFiltered))
		}
	}
	if got := toolNames(roFiltered); !strings.Contains(got, "read_file") || !strings.Contains(got, "git_status") || !strings.Contains(got, "git_diff") {
		t.Fatalf("read-only child missing read/git tools: %q", got)
	}

	rwChild := Child{ID: "child-rw", ParentID: "root-rw", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", rwChild.ID, rwChild); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, rwChild.ParentID, DelegationPlan{
		ParentID: rwChild.ParentID,
		Nodes:    []DelegationNode{{ID: "edit", Owner: "child", ChildID: rwChild.ID, State: "running", ReadScope: []string{"internal"}, WriteScope: []string{"internal"}}},
	}); err != nil {
		t.Fatal(err)
	}
	rwFiltered := toolNames(guard.FilterToolsContext(ctx, rwChild.ID, advertised))
	if strings.Contains(rwFiltered, "bash") {
		t.Fatalf("write-scoped child advertised bash: %q", rwFiltered)
	}
	if !strings.Contains(rwFiltered, "write_file") || !strings.Contains(rwFiltered, "git_diff") {
		t.Fatalf("write-scoped child missing write/git tools: %q", rwFiltered)
	}

	if _, err := work.SubmitDelegationPlan(ctx, "parent-ro", DelegationPlan{
		Decision: "delegate",
		Reason:   "supervise read-only review",
		Nodes:    []DelegationNode{{ID: "synth", Owner: "parent", Objective: "synthesize", Deliverable: "report", ReadScope: []string{"."}}},
	}); err != nil {
		t.Fatal(err)
	}
	parentRO := toolNames(guard.FilterToolsContext(ctx, "parent-ro", advertised))
	if strings.Contains(parentRO, "bash") || strings.Contains(parentRO, "write_file") {
		t.Fatalf("read-only parent assignment advertised bash/write_file: %q", parentRO)
	}
	if !strings.Contains(parentRO, "git_status") || !strings.Contains(parentRO, "git_diff") || !strings.Contains(parentRO, "subagent_review") {
		t.Fatalf("read-only parent assignment missing git/delegation tools: %q", parentRO)
	}

	guard.SetLegacyGitRead("legacy-pre-git", true)
	legacyTools := toolNames(guard.FilterToolsContext(ctx, "legacy-pre-git", advertised))
	if strings.Contains(legacyTools, "git_status") || strings.Contains(legacyTools, "git_diff") || strings.Contains(legacyTools, "git_log") {
		t.Fatalf("legacy pre-git run advertised git tools: %q", legacyTools)
	}
	called := false
	if _, err := guard.Middleware(ctx, tools.ToolRequest{RunID: "legacy-pre-git", Name: "git_status"}, tools.ToolDescriptor{Name: "git_status"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("legacy pre-git run executed git_status: called=%v err=%v", called, err)
	}
}
