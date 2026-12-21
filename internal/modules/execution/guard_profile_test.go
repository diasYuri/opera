package execution

import (
	"context"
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
