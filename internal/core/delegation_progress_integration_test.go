package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type progressResponsiveProvider struct {
	namedProvider
	sawDiagnostic bool
	acted         bool
	inspected     bool
}

func (p *progressResponsiveProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	if !p.acted {
		for _, message := range request.Context.Messages {
			if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_plan" {
				continue
			}
			for _, block := range message.ToolResult.Content {
				if strings.Contains(block.Text, "No progress detected") {
					p.sawDiagnostic = true
					p.acted = true
					return fakeEvents(ctx, request, toolCall("inspect-recovery", "subagent_list", `{}`))
				}
			}
		}
	} else if !p.inspected {
		p.inspected = true
		return fakeEvents(ctx, request, ai.TextDelta{Text: "I inspected supervision and will stop repeating the same plan."})
	}
	return p.namedProvider.Stream(ctx, request)
}

func TestScriptedParentGetsDiagnosticsForEquivalentPlansAndRepeatedErrors(t *testing.T) {
	for _, test := range []struct {
		name      string
		turns     []agenttest.ScriptedTurn
		wantKind  string
		wantCount int
	}{
		{
			name: "equivalent plans",
			turns: []agenttest.ScriptedTurn{
				agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"small self-contained task"}`),
				agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"small self-contained task"}`),
				agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"small self-contained task"}`),
				agenttest.TextTurn("I changed course and finished the local work."),
			},
			wantKind: "equivalent_replanning", wantCount: 3,
		},
		{
			name: "same tool error",
			turns: []agenttest.ScriptedTurn{
				agenttest.ToolTurn("subagent_plan", `{"decision":"delegate","reason":"invalid cycle","nodes":[{"id":"a","objective":"A","deliverable":"A","owner":"child","depends_on":["b"]},{"id":"b","objective":"B","deliverable":"B","owner":"child","depends_on":["a"]}]}`),
				agenttest.ToolTurn("subagent_plan", `{"decision":"delegate","reason":"invalid cycle","nodes":[{"id":"a","objective":"A","deliverable":"A","owner":"child","depends_on":["b"]},{"id":"b","objective":"B","deliverable":"B","owner":"child","depends_on":["a"]}]}`),
				agenttest.TextTurn("I inspected the plan and will continue with a corrected local strategy."),
			},
			wantKind: "repeated_error", wantCount: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := configuration(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			provider := namedProvider{agenttest.NewScriptProvider(t, test.turns...)}
			runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
				return provider, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)
			result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "coordinate a small change"}, nil)
			if err != nil || result.ExitCode != 0 {
				t.Fatalf("scripted run = %+v, %v", result, err)
			}
			snapshot, err := runtime.Service.Work.Supervision(ctx, result.ID)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != test.wantKind || snapshot.NoProgress.Count != test.wantCount {
				t.Fatalf("scripted supervision diagnostic = %+v, want %s count %d", snapshot.NoProgress, test.wantKind, test.wantCount)
			}
		})
	}
}

func TestScriptedParentReadsListBetweenPlansAndActsOnDiagnostic(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	provider := &progressResponsiveProvider{namedProvider: namedProvider{agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"same choice"}`),
		agenttest.ToolTurn("subagent_list", `{}`),
		agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"same choice"}`),
		agenttest.ToolTurn("subagent_list", `{}`),
		agenttest.ToolTurn("subagent_plan", `{"decision":"local","reason":"same choice"}`),
	)}}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "coordinate a small change"}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("scripted recovery run = %+v, %v; saw=%t acted=%t requests=%d", result, err, provider.sawDiagnostic, provider.acted, len(provider.ScriptProvider.Requests()))
	}
	if !provider.sawDiagnostic || !provider.acted || !provider.inspected {
		t.Fatalf("provider did not receive and act on the recovery diagnostic: saw=%t acted=%t inspected=%t", provider.sawDiagnostic, provider.acted, provider.inspected)
	}
	snapshot, err := runtime.Service.Work.Supervision(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.NoProgress == nil || snapshot.NoProgress.Kind != "equivalent_replanning" || snapshot.NoProgress.Count != 3 {
		t.Fatalf("provider action did not preserve the observed diagnostic: %+v", snapshot.NoProgress)
	}
}
