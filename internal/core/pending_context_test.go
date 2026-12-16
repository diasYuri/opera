package core_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/providers"
)

func TestApprovalHandoffRepairsOtherUnresolvedToolResults(t *testing.T) {
	cfg := configuration(t)
	p := namedProvider{agenttest.NewScriptProvider(t, agenttest.ScriptedTurn{ToolCalls: []agenttest.ScriptedToolCall{{Name: "write_file", Arguments: `{"path":"approved.txt","content":"ok"}`}, {Name: "write_file", Arguments: `{"path":"deferred.txt","content":"later"}`}}}, agenttest.TextTurn("done"))}
	r, err := core.Open(context.Background(), cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, r)
	ctx := context.Background()
	first, err := r.Service.Execute(ctx, execution.Request{Prompt: "two separate writes"}, nil)
	if err != nil || first.Approval == nil {
		t.Fatal(first, err)
	}
	result, err := r.Service.Execute(ctx, execution.Request{ID: first.ID, Approve: first.Approval.ID}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatal(result, err)
	}
	requests := p.Requests()
	last := requests[len(requests)-1]
	calls, results := map[string]bool{}, map[string]bool{}
	for _, m := range last.Context.Messages {
		for _, call := range m.ToolCalls {
			calls[call.ID] = true
		}
		if m.ToolResult != nil {
			results[m.ToolResult.ToolCallID] = true
		}
	}
	for id := range calls {
		if !results[id] {
			t.Fatal("provider received an orphaned tool call", id)
		}
	}
}

func TestDelayedQuestion(t *testing.T) {
	testQuestion(t, false)
}

func TestPendingQuestionRecovery(t *testing.T) {
	testQuestion(t, true)
}

func testQuestion(t *testing.T, interrupt bool) {
	cfg := configuration(t)
	cfg.Values["limits.process_timeout"] = config.Value{Value: "100ms", Source: "user"}
	cfg.Values["policy"] = config.Value{Value: "trusted", Source: "test"}
	p := namedProvider{agenttest.NewScriptProvider(t,
		agenttest.ToolTurn("user_question", `{"questions":[{"id":"q","question":"Which?","options":[]}]}`),
		agenttest.TextTurn("done"), agenttest.TextTurn("continued"),
	)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, r)
	run := r.Start(ctx, execution.Request{Prompt: "ask", InteractiveQuestions: true})
	defer run.Cancel()
	answered := false
	for u := range run.Updates {
		if e := u.Event; e != nil && e.Type == "tool_started" && e.Tool == "user_question" {
			var data struct {
				Call struct {
					ID string `json:"id"`
				} `json:"tool_call"`
			}
			if err := json.Unmarshal(e.Data, &data); err != nil {
				t.Fatal(err)
			}
			time.Sleep(250 * time.Millisecond)
			if interrupt {
				run.Cancel()
				continue
			}
			if err := r.Service.QuestionBroker.Answer(run.ID, data.Call.ID, []execution.UserQuestionAnswer{{Question: "Which?", Text: "blue"}}); err != nil {
				t.Error(err)
			} else {
				answered = true
			}
		}
		if interrupt && u.Result != nil {
			ops, err := r.Service.Store.Operations(ctx, run.ID)
			if err != nil || len(ops) != 1 || ops[0].State != agent.OperationPending {
				t.Fatal("expected an interrupted question", ops, err)
			}
			continue
		}
		if u.Error != nil {
			t.Fatal(u.Error)
		}
	}
	if interrupt {
		resumed, err := r.Service.Execute(ctx, execution.Request{ID: run.ID, Prompt: "continue"}, nil)
		if err != nil || resumed.Text != "done" {
			t.Fatal(resumed, err)
		}
		ops, err := r.Service.Store.Operations(ctx, run.ID)
		if err != nil || len(ops) != 1 || ops[0].State != agent.OperationFailed || ops[0].Response == nil || !ops[0].Response.IsError {
			t.Fatal("missing failed question result", ops, err)
		}
	} else if !answered {
		t.Fatal("no answer delivered")
	}
	result, err := r.Service.Execute(ctx, execution.Request{ContinueFrom: run.ID, Prompt: "continue"}, nil)
	if err != nil || result.Text != "continued" {
		t.Fatal(result, err)
	}
}
