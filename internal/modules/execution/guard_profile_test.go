package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

func TestGuardIntersectsRuntimeModeAndProfileToolConstraints(t *testing.T) {
	mode, err := ResolveRuntimeMode(RuntimeModeDefault)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := ResolveAgentProfile(AgentProfileReview)
	if err != nil {
		t.Fatal(err)
	}
	guard := &Guard{}
	guard.SetMode("run-1", mode)
	guard.SetProfile("run-1", profile)
	called := false
	_, err = guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-1", Name: "write_file"}, tools.ToolDescriptor{Name: "write_file"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called || !strings.Contains(strings.ToLower(err.Error()), "agent profile reviewer") {
		t.Fatalf("reviewer mutation result: called=%v err=%v", called, err)
	}
	_, err = guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-1", Name: "read_file"}, tools.ToolDescriptor{Name: "read_file"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err != nil || !called {
		t.Fatalf("reviewer read result: called=%v err=%v", called, err)
	}
}

func TestGuardFiltersAdvertisedToolsByBothModeAndProfile(t *testing.T) {
	mode, _ := ResolveRuntimeMode(RuntimeModeDefault)
	profile, _ := ResolveAgentProfile(AgentProfileReview)
	guard := &Guard{}
	guard.SetMode("run-1", mode)
	guard.SetProfile("run-1", profile)
	filtered := guard.FilterTools("run-1", []ai.Tool{{Name: "read_file"}, {Name: "write_file"}, {Name: "subagent_spawn"}})
	if len(filtered) != 1 || filtered[0].Name != "read_file" {
		t.Fatalf("reviewer advertised tools = %#v", filtered)
	}
}

func TestGuardScopesAuditToolsToActiveAuditAndReviewerAssignments(t *testing.T) {
	ctx := context.Background()
	store := newMemExecStore()
	service := &Service{Store: store}
	work := NewWork(newMemArchiveRecords(), 1, 1)
	work.Service = service
	service.Work = work
	guard := &Guard{Work: work}

	for runID, metadata := range map[string]Metadata{
		"ordinary":            {WorkContract: diagnosisContractV1, ToolGeneration: "work-tools-v1"},
		"audit-root":          {WorkContract: auditContractV1, ToolGeneration: "work-tools-v1"},
		"audit-assignment":    {WorkContract: assignmentContractV1, AuditRoot: "audit-root", ToolGeneration: "work-tools-v1"},
		"audit-reviewer":      {WorkContract: assignmentContractV1, AuditRoot: "audit-root", WorkReviewMark: "review-mark", ToolGeneration: "work-tools-v1"},
		"historical-no-audit": {ToolGeneration: "work-tools-v1"},
	} {
		if err := service.saveMetadata(ctx, runID, metadata); err != nil {
			t.Fatal(err)
		}
	}

	advertised := []ai.Tool{
		{Name: "read_file"},
		{Name: auditInventoryTool},
		{Name: auditReadTool},
		{Name: auditFindingsTool},
	}
	for _, tc := range []struct {
		runID string
		want  []string
	}{
		{runID: "ordinary", want: []string{"read_file"}},
		{runID: "audit-root", want: []string{"read_file", auditInventoryTool, auditReadTool, auditFindingsTool}},
		{runID: "audit-assignment", want: []string{"read_file", auditInventoryTool, auditReadTool}},
		{runID: "audit-reviewer", want: []string{"read_file", auditInventoryTool, auditReadTool, auditFindingsTool}},
		{runID: "historical-no-audit", want: []string{"read_file"}},
		{runID: "missing-metadata", want: []string{"read_file"}},
	} {
		filtered := guard.FilterToolsContext(ctx, tc.runID, advertised)
		got := make([]string, 0, len(filtered))
		for _, tool := range filtered {
			got = append(got, tool.Name)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("run %q advertised tools = %v, want %v", tc.runID, got, tc.want)
		}
	}

	for _, name := range []string{auditInventoryTool, auditReadTool, auditFindingsTool} {
		called := false
		_, err := guard.Middleware(ctx, tools.ToolRequest{RunID: "ordinary", Name: name}, tools.ToolDescriptor{Name: name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			called = true
			return tools.ToolResponse{}, nil
		})
		if err == nil || called {
			t.Errorf("ordinary run executed %s: called=%v err=%v", name, called, err)
		}
	}
	called := false
	_, err := guard.Middleware(ctx, tools.ToolRequest{RunID: "audit-assignment", Name: auditFindingsTool}, tools.ToolDescriptor{Name: auditFindingsTool}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called {
		t.Fatalf("non-reviewer audit assignment accessed findings: called=%v err=%v", called, err)
	}
	for _, tc := range []struct {
		runID string
		name  string
	}{{runID: "audit-root", name: auditInventoryTool}, {runID: "audit-reviewer", name: auditFindingsTool}} {
		called = false
		_, err := guard.Middleware(ctx, tools.ToolRequest{RunID: tc.runID, Name: tc.name}, tools.ToolDescriptor{Name: tc.name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			called = true
			return tools.ToolResponse{}, nil
		})
		if err != nil || !called {
			t.Errorf("authorized audit run %q could not execute %s: called=%v err=%v", tc.runID, tc.name, called, err)
		}
	}
}

func TestGuardHidesAuditToolsWhenCheckpointMetadataCannotBeRead(t *testing.T) {
	ctx := context.Background()
	store := &auditMetadataFailureStore{memExecStore: newMemExecStore(), err: errors.New("injected metadata read failure")}
	service := &Service{Store: store}
	work := NewWork(newMemArchiveRecords(), 1, 1)
	work.Service = service
	service.Work = work
	guard := &Guard{Work: work}
	advertised := []ai.Tool{{Name: "read_file"}, {Name: auditInventoryTool}, {Name: auditReadTool}, {Name: auditFindingsTool}}

	filtered := guard.FilterToolsContext(ctx, "audit-root", advertised)
	if len(filtered) != 1 || filtered[0].Name != "read_file" {
		t.Fatalf("metadata read failure advertised audit tools: %#v", filtered)
	}
	called := false
	_, err := guard.Middleware(ctx, tools.ToolRequest{RunID: "audit-root", Name: auditReadTool}, tools.ToolDescriptor{Name: auditReadTool}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called || !strings.Contains(err.Error(), "injected metadata read failure") {
		t.Fatalf("metadata read failure did not fail closed: called=%v err=%v", called, err)
	}
}

type auditMetadataFailureStore struct {
	*memExecStore
	err error
}

func (s *auditMetadataFailureStore) GetMetadata(context.Context, string) (json.RawMessage, error) {
	return nil, s.err
}

func TestAuditAssignmentVisibilityIntersectsModeProfileAndReadScope(t *testing.T) {
	ctx := context.Background()
	serviceStore := newMemExecStore()
	recordsStore := newMemArchiveRecords()
	service := &Service{Store: serviceStore, Records: recordsStore, Workspace: "/workspace"}
	work := NewWork(recordsStore, 1, 1)
	work.Service = service
	service.Work = work
	childID := "audit-assignment"
	for runID, metadata := range map[string]Metadata{
		"audit-root": {WorkContract: auditContractV1},
		childID:      {ParentID: "audit-root", WorkContract: assignmentContractV1, AuditRoot: "audit-root", WorkReviewMark: "review-mark"},
	} {
		if err := service.saveMetadata(ctx, runID, metadata); err != nil {
			t.Fatal(err)
		}
	}
	child := Child{ID: childID, ParentID: "audit-root", Status: ChildRunning, attempt: 1, owner: "active-owner"}
	if err := recordsStore.Put(ctx, "children", childID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.activeClaims = map[string]Child{}
	work.activeClaims[childID] = child
	plan := DelegationPlan{ParentID: "audit-root", Nodes: []DelegationNode{{ID: "slice", Owner: "child", ChildID: childID, State: "running", ReadScope: []string{"slice-0.txt"}}}}
	if err := recordsStore.Put(ctx, delegationPlanKind, "audit-root", plan); err != nil {
		t.Fatal(err)
	}
	if err := recordsStore.Put(ctx, workAuditBucket, "audit-root", auditInventory{Revision: 1, Files: []AuditFile{{Path: "slice-0.txt", Digest: "one", Size: 3}, {Path: "slice-1.txt", Digest: "two", Size: 3}}}); err != nil {
		t.Fatal(err)
	}
	service.AuditRead = func(_ context.Context, _ string, path string, offset int64, _ int) (AuditChunk, error) {
		return AuditChunk{Path: path, Digest: "digest", Start: offset, End: 3, Size: 3, Text: "txt"}, nil
	}

	planMode, err := ResolveRuntimeMode(RuntimeModePlan)
	if err != nil {
		t.Fatal(err)
	}
	reviewer, err := ResolveAgentProfile(AgentProfileReview)
	if err != nil {
		t.Fatal(err)
	}
	guard := &Guard{Work: work}
	guard.SetMode(childID, planMode)
	guard.SetProfile(childID, reviewer)
	filtered := guard.FilterToolsContext(ctx, childID, []ai.Tool{{Name: auditInventoryTool}, {Name: auditReadTool}, {Name: auditFindingsTool}, {Name: "write_file"}})
	got := make([]string, 0, len(filtered))
	for _, tool := range filtered {
		got = append(got, tool.Name)
	}
	if strings.Join(got, ",") != strings.Join([]string{auditInventoryTool, auditReadTool}, ",") {
		t.Fatalf("plan/reviewer audit tools = %v", got)
	}
	called := false
	if _, err := guard.Middleware(ctx, tools.ToolRequest{RunID: childID, Name: auditReadTool, Arguments: json.RawMessage(`{"path":"slice-0.txt","offset":0}`)}, tools.ToolDescriptor{Name: auditReadTool}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("read-only audit assignment was blocked by mode/profile: called=%v err=%v", called, err)
	}

	page, err := work.auditList(ctx, tools.ToolRequest{RunID: childID, Arguments: json.RawMessage(`{"offset":0}`)})
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Files []AuditFile `json:"files"`
	}
	if err := json.Unmarshal([]byte(page.Content[0].Text), &listed); err != nil || len(listed.Files) != 1 || listed.Files[0].Path != "slice-0.txt" {
		t.Fatalf("audit inventory escaped the child read scope: %+v, %v", listed.Files, err)
	}
	if _, err := work.auditRead(ctx, tools.ToolRequest{RunID: childID, Arguments: json.RawMessage(`{"path":"slice-1.txt","offset":0}`)}); err == nil || !strings.Contains(err.Error(), "outside this audit assignment") {
		t.Fatalf("audit read escaped the child scope: %v", err)
	}
	if _, err := work.auditRead(ctx, tools.ToolRequest{RunID: childID, Arguments: json.RawMessage(`{"path":"slice-0.txt","offset":0}`)}); err != nil {
		t.Fatalf("audit read inside the child scope failed: %v", err)
	}
}

func TestGuardSessionContextReadModesProfilesAndLegacyGenerations(t *testing.T) {
	planMode, err := ResolveRuntimeMode(RuntimeModePlan)
	if err != nil {
		t.Fatal(err)
	}
	reviewProfile, err := ResolveAgentProfile(AgentProfileReview)
	if err != nil {
		t.Fatal(err)
	}

	if IsWorkspaceMutation(SessionContextReadToolName) {
		t.Fatal("session_context_read must not be classified as a workspace mutation")
	}

	guard := &Guard{}
	guard.SetMode("run-ro", planMode)
	guard.SetProfile("run-ro", reviewProfile)

	advertised := []ai.Tool{
		{Name: "read_file"},
		{Name: "write_file"},
		{Name: SessionContextNote},
		{Name: SessionContextReadToolName},
		{Name: "subagent_plan"},
	}

	// Read-only mode + reviewer profile MUST allow session_context_read.
	filtered := guard.FilterTools("run-ro", advertised)
	hasRead := false
	for _, tool := range filtered {
		if tool.Name == SessionContextReadToolName {
			hasRead = true
		}
		if tool.Name == "write_file" {
			t.Fatalf("write_file leaked into read-only reviewer tools: %#v", filtered)
		}
	}
	if !hasRead {
		t.Fatalf("session_context_read missing from read-only reviewer tools: %#v", filtered)
	}
	if err := guard.AuthorizeContextRead("run-ro"); err != nil {
		t.Fatalf("AuthorizeContextRead rejected read-only reviewer: %v", err)
	}
	called := false
	if _, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-ro", Name: SessionContextReadToolName}, tools.ToolDescriptor{Name: SessionContextReadToolName}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("read-only reviewer middleware failed: called=%v err=%v", called, err)
	}

	// Restricted profile denying session_context_read hides AND blocks it.
	restricted := reviewProfile
	restricted.Tools.DeniedTools = []string{SessionContextReadToolName}
	guard.SetProfile("run-denied", restricted)
	for _, tool := range guard.FilterTools("run-denied", advertised) {
		if tool.Name == SessionContextReadToolName {
			t.Fatalf("denied profile still advertised %s", SessionContextReadToolName)
		}
	}
	if guard.IsContextReadAllowed("run-denied") {
		t.Fatal("denied profile should fail IsContextReadAllowed")
	}
	called = false
	if _, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-denied", Name: SessionContextReadToolName}, tools.ToolDescriptor{Name: SessionContextReadToolName}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("denied profile executed session_context_read: called=%v err=%v", called, err)
	}

	// Restricted allow-list profile without session_context_read hides AND blocks it.
	allowOnly := reviewProfile
	allowOnly.Tools.AllowedTools = []string{"read_file"}
	guard.SetProfile("run-allowlist", allowOnly)
	if guard.IsContextReadAllowed("run-allowlist") {
		t.Fatal("allowlist profile without session_context_read should fail IsContextReadAllowed")
	}

	// Legacy generation prior to session_context_read (had session_context_note & delegation):
	// hides and blocks ONLY session_context_read, keeps session_context_note and subagent_plan.
	guard.SetLegacyContext("run-pre-read", true)
	guard.SetLegacyContextRead("run-pre-read", true)
	preReadTools := guard.FilterTools("run-pre-read", advertised)
	names := map[string]bool{}
	for _, tool := range preReadTools {
		names[tool.Name] = true
	}
	if names[SessionContextReadToolName] {
		t.Fatalf("pre-read legacy run advertised %s", SessionContextReadToolName)
	}
	if !names[SessionContextNote] || !names["subagent_plan"] {
		t.Fatalf("pre-read legacy run lost existing tools: %#v", preReadTools)
	}
	if err := guard.AuthorizeContextRead("run-pre-read"); err == nil {
		t.Fatal("pre-read legacy run allowed session_context_read")
	}
	called = false
	if _, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-pre-read", Name: SessionContextReadToolName}, tools.ToolDescriptor{Name: SessionContextReadToolName}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("pre-read legacy run executed session_context_read: called=%v err=%v", called, err)
	}
	called = false
	if _, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-pre-read", Name: SessionContextNote}, tools.ToolDescriptor{Name: SessionContextNote}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("pre-read legacy run blocked session_context_note: called=%v err=%v", called, err)
	}

	// Legacy generation prior to session_context_note (legacyContext without legacyContextRead):
	// hides and blocks BOTH session_context_note and session_context_read.
	guard.SetLegacyContext("run-legacy", true)
	legacyNames := map[string]bool{}
	for _, tool := range guard.FilterTools("run-legacy", advertised) {
		legacyNames[tool.Name] = true
	}
	if legacyNames[SessionContextNote] || legacyNames[SessionContextReadToolName] || legacyNames["subagent_plan"] {
		t.Fatalf("legacy run leaked post-legacy tools: %#v", legacyNames)
	}

	// Pre-delegation generation (delegationLegacy): hides/blocks session_context_read and delegation extensions, keeps session_context_note.
	guard.SetDelegationMode("run-pre-delegation", delegationLegacy)
	preDelNames := map[string]bool{}
	for _, tool := range guard.FilterTools("run-pre-delegation", advertised) {
		preDelNames[tool.Name] = true
	}
	if preDelNames[SessionContextReadToolName] || preDelNames["subagent_plan"] || !preDelNames[SessionContextNote] {
		t.Fatalf("pre-delegation run advertised unexpected tools: %#v", preDelNames)
	}
	if guard.IsContextReadAllowed("run-pre-delegation") {
		t.Fatal("pre-delegation run should not allow session_context_read")
	}
}

func TestGuardGitReadToolsAllowedInPlanModeAndReviewerProfile(t *testing.T) {
	planMode, err := ResolveRuntimeMode(RuntimeModePlan)
	if err != nil {
		t.Fatal(err)
	}
	reviewProfile, err := ResolveAgentProfile(AgentProfileReview)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range GitReadToolNames() {
		if IsWorkspaceMutation(name) {
			t.Errorf("%s must not be classified as a workspace mutation", name)
		}
		for _, mode := range []string{"ask", "read-only"} {
			decision, err := Policy(mode).Decide(context.Background(), policy.Request{ToolName: name, Capability: "git.read", Sensitive: false})
			if err != nil || decision.Kind != policy.DecisionAllow {
				t.Errorf("Policy(%q) for %s = %v, %v; want allow", mode, name, decision.Kind, err)
			}
		}
	}
	for _, mutating := range []string{"git", "git_branch", "git_checkout", "git_commit"} {
		if !IsWorkspaceMutation(mutating) {
			t.Errorf("%s must remain classified as a workspace mutation", mutating)
		}
	}

	guard := &Guard{}
	guard.SetMode("run-review", planMode)
	guard.SetProfile("run-review", reviewProfile)

	advertised := []ai.Tool{{Name: "read_file"}, {Name: "write_file"}, {Name: "bash"}}
	for _, name := range GitReadToolNames() {
		advertised = append(advertised, ai.Tool{Name: name})
	}
	filtered := guard.FilterTools("run-review", advertised)
	seen := make(map[string]bool, len(filtered))
	for _, tool := range filtered {
		seen[tool.Name] = true
	}
	if seen["write_file"] || seen["bash"] {
		t.Fatalf("plan/reviewer leaked mutating tools: %#v", filtered)
	}
	for _, name := range GitReadToolNames() {
		if !seen[name] {
			t.Fatalf("plan/reviewer omitted read-only git tool %s: %#v", name, filtered)
		}
		called := false
		if _, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "run-review", Name: name}, tools.ToolDescriptor{Name: name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			called = true
			return tools.ToolResponse{}, nil
		}); err != nil || !called {
			t.Fatalf("plan/reviewer blocked %s: called=%v err=%v", name, called, err)
		}
	}
}
