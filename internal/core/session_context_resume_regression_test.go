package core_test

import (
	"context"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	execution "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
)

func TestLegacyCheckpointPreservesWorkspaceHeadingAcrossTurns(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	initialProvider := agenttest.NewScriptProvider(t, agenttest.ToolTurn("write_file", `{"path":"legacy-heading.txt","content":"saved"}`))
	first := openContextRuntime(t, ctx, cfg, namedProvider{initialProvider}, core.Options{
		Profile: core.ProfileDefault, DisabledToolPacks: []string{"session-context"},
	})
	paused, err := first.Service.Execute(ctx, execution.Request{Prompt: "write file"}, nil)
	if err != nil || paused.Approval == nil {
		t.Fatalf("pause: %+v, %v", paused, err)
	}
	snapshot, err := first.Service.Store.Load(ctx, paused.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacyPrompt := "# Workspace context\n<workspace-context>\n# Session context\nKeep workspace instructions intact.\n# Other heading\nKeep this too.\n</workspace-context>\n\n# Active skill instructions\nKeep skill content."
	snapshot.Agent.SystemPrompt = legacyPrompt
	if err := first.Service.Store.Save(ctx, paused.ID, snapshot.Version, snapshot); err != nil {
		t.Fatal(err)
	}
	closeRuntime(t, first)

	resumeProvider := agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("read_file", `{"path":"legacy-heading.txt"}`),
		agenttest.TextTurn("done"),
	)
	resumed := openContextRuntime(t, ctx, cfg, namedProvider{resumeProvider}, core.Options{
		Profile: core.ProfileDefault, ResumeID: paused.ID, DisabledToolPacks: []string{"session-context"},
	})
	defer closeRuntime(t, resumed)
	resumed.Service.Runner = legacyPromptRunner{Runner: resumed.Service.Runner, prompt: snapshot.Agent.SystemPrompt}
	result, err := resumed.Service.Execute(ctx, execution.Request{ID: paused.ID, Approve: paused.Approval.ID}, nil)
	if err != nil || result.State != "completed" {
		t.Fatalf("resume: %+v, %v", result, err)
	}
	requests := resumeProvider.Requests()
	if len(requests) < 2 {
		t.Fatalf("expected multiple provider turns, got %d", len(requests))
	}
	for i, request := range requests {
		if !strings.HasPrefix(request.Context.SystemPrompt, legacyPrompt+"\n\n") {
			t.Fatalf("turn %d changed legacy prompt: %s", i, request.Context.SystemPrompt)
		}
		if n := strings.Count(request.Context.SystemPrompt, "# Current session context tools\n"); n != 1 {
			t.Fatalf("turn %d has %d runtime guidance sections", i, n)
		}
		for _, tool := range request.Context.Tools {
			if tool.Name == execution.SessionContextNote || tool.Name == execution.SessionContextReadToolName {
				t.Fatalf("turn %d advertised disabled tool %s", i, tool.Name)
			}
		}
	}
}

type legacyPromptRunner struct {
	execution.Runner
	prompt string
}

func (r legacyPromptRunner) Run(ctx context.Context, request agent.RunRequest) (agent.RunResponse, error) {
	request.SystemPrompt = r.prompt
	return r.Runner.Run(ctx, request)
}
