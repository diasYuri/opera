package core_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
)

func TestReadOnlyAgentCanUseBuiltinSkill(t *testing.T) {
	for _, request := range []execmod.Request{
		{RuntimeMode: execmod.RuntimeModePlan},
		{AgentProfile: execmod.AgentProfileReview},
	} {
		t.Run(request.RuntimeMode+request.AgentProfile, func(t *testing.T) {
			cfg := configuration(t)
			cfg.Values["policy"] = config.Value{Value: "read-only", Source: "test"}
			ctx := context.Background()
			runtime := open(t, cfg,
				agenttest.ToolTurn("skill_catalog", `{}`),
				agenttest.ToolTurn("skill_load", `{"name":"opera"}`),
				agenttest.ToolTurn("skill_resource", `{"name":"opera","path":"references/extend.md"}`),
				agenttest.TextTurn("Verified the extension contract."),
			)
			defer closeRuntime(t, runtime)
			request.Prompt = "How can I extend Opera?"
			result, err := runtime.Service.Execute(ctx, request, nil)
			if err != nil || result.ExitCode != 0 {
				t.Fatalf("skill execution failed: %+v %v", result, err)
			}
			state, err := runtime.Service.Store.Load(ctx, result.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"skill_catalog":  `"source":"builtin"`,
				"skill_load":     "references/extend.md",
				"skill_resource": "Compiled providers, tools and components",
			}
			for _, message := range state.Agent.Transcript {
				out := message.ToolResult
				if out == nil || want[out.ToolName] == "" {
					continue
				}
				if out.IsError || len(out.Content) == 0 || !strings.Contains(out.Content[0].Text, want[out.ToolName]) {
					t.Fatalf("%s returned %+v", out.ToolName, out)
				}
				delete(want, out.ToolName)
			}
			if len(want) != 0 {
				t.Fatalf("missing tool results: %v", want)
			}
		})
	}
}

func TestBuiltinSkillUpgradePreservesPendingApproval(t *testing.T) {
	cfg := configuration(t)
	t.Setenv("HOME", cfg.Paths.Workspace)
	t.Setenv("USERPROFILE", cfg.Paths.Workspace)
	ctx := context.Background()
	runtime := open(t, cfg,
		agenttest.ToolTurn("write_file", `{"path":"result.txt","content":"approved"}`),
		agenttest.TextTurn("Done"),
	)
	defer closeRuntime(t, runtime)
	first, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Write the result."}, nil)
	if err != nil || first.Approval == nil {
		t.Fatalf("missing pending approval: %+v %v", first, err)
	}
	metadata, err := runtime.Service.Metadata(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	newDigest := metadata.SkillGeneration
	metadata.SkillGeneration = "21ac0380aa435e4549ae7f2f72f78cd837fa0fda088ca40a8a95ca559d9c877d"
	raw, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Service.Store.PutMetadata(ctx, "run:"+first.ID, raw); err != nil {
		t.Fatal(err)
	}

	resumed, err := runtime.Service.Execute(ctx, execmod.Request{ID: first.ID}, nil)
	if err != nil || resumed.Approval == nil || resumed.Approval.ID != first.Approval.ID {
		t.Fatalf("approval changed during skill upgrade: %+v %v", resumed, err)
	}
	metadata, err = runtime.Service.Metadata(ctx, first.ID)
	if err != nil || newDigest == "" || metadata.SkillGeneration != newDigest {
		t.Fatalf("skill generation was not migrated: %+v %v", metadata, err)
	}

	skillDir := filepath.Join(cfg.Paths.Workspace, ".agents", "skills", "other")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\nname: other\ndescription: New skill\n---\nNew guidance"), 0600); err != nil {
		t.Fatal(err)
	}
	approve := execmod.Request{ID: first.ID, Approve: first.Approval.ID}
	if _, err := runtime.Service.Execute(ctx, approve, nil); err == nil || !strings.Contains(err.Error(), "skill catalog differs") {
		t.Fatalf("catalog drift should block approval: %v", err)
	}
	if err := os.Remove(skillFile); err != nil {
		t.Fatal(err)
	}
	final, err := runtime.Service.Execute(ctx, approve, nil)
	if err != nil || final.ExitCode != 0 {
		t.Fatalf("original approval could not be applied: %+v %v", final, err)
	}
}

func TestDeepWorkLoadsOnDemandWithoutCoverageContract(t *testing.T) {
	const architecture = "Analise o codebase e me dê o desenho da arquitetura de código completa"
	const guidance = "choose concrete questions about risks or invariants"
	for _, tc := range []struct {
		name, prompt   string
		explicit, load bool
	}{
		{name: "architecture", prompt: architecture},
		{name: "broad search", prompt: "Find all references in the codebase"},
		{name: "explicit skill", prompt: "$deep-work " + architecture, explicit: true},
		{name: "model loads coordination independently", prompt: architecture, load: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns []agenttest.ScriptedTurn
			if tc.load {
				turns = append(turns,
					agenttest.ToolTurn("skill_load", `{"name":"work-coordination"}`),
					agenttest.ToolTurn("skill_resource", `{"name":"work-coordination","path":"references/delegation.md"}`),
					agenttest.ToolTurn("skill_resource", `{"name":"work-coordination","path":"references/tasks.md"}`),
				)
			}
			turns = append(turns, agenttest.TextTurn("Mapa dos componentes e fluxos."))
			provider := agenttest.NewScriptProvider(t, turns...)
			ctx := t.Context()
			runtime, err := core.Open(ctx, configuration(t), core.Options{
				ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
					return namedProvider{provider}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)
			result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: tc.prompt}, nil)
			if err != nil || result.State != "completed" || result.Completion != nil {
				t.Fatalf("expected ordinary completion, got %+v, %v", result, err)
			}
			requests := provider.Requests()
			assertNoAuditToolsInProviderRequest(t, requests)
			prompt := requests[0].Context.SystemPrompt
			if !strings.Contains(prompt, "- deep-work:") || strings.Contains(prompt, guidance) != tc.explicit {
				t.Fatal("deep-work metadata or explicit instructions were not loaded as expected")
			}
			if tc.load {
				if !strings.Contains(prompt, "- work-coordination:") || !strings.Contains(prompt, "Load work-coordination with skill_load") {
					t.Fatal("main agent prompt omitted the independent coordination skill")
				}
				state, err := runtime.Service.Store.Load(ctx, result.ID)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string][]string{"skill_load": {"Parallelize independent slices"}, "skill_resource": {"subagent_takeover", "task_refine"}}
				for _, message := range state.Agent.Transcript {
					if out := message.ToolResult; out != nil && len(want[out.ToolName]) > 0 {
						if out.IsError || len(out.Content) == 0 || !strings.Contains(out.Content[0].Text, want[out.ToolName][0]) {
							t.Fatalf("unexpected %s result: %+v", out.ToolName, out)
						}
						want[out.ToolName] = want[out.ToolName][1:]
						if len(want[out.ToolName]) == 0 {
							delete(want, out.ToolName)
						}
					}
				}
				if len(want) != 0 {
					t.Fatalf("missing tool results: %v", want)
				}
			}
		})
	}
}
