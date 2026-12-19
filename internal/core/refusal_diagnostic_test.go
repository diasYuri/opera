package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/adapters/providers/openai/subscription"
	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestDelegatedRefusalDiagnosticCapturesFinalRequestAndOutcomeClass(t *testing.T) {
	for _, test := range []struct {
		name       string
		structured bool
		status     execmod.ChildStatus
	}{
		{name: "plain refusal text remains a completed response", status: execmod.ChildCompleted},
		{name: "structured provider refusal blocks the child", structured: true, status: execmod.ChildFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := configuration(t)
			if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "AGENTS.md"), []byte("Diagnostic context fixture: review source only.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "README.md"), []byte("Sanitized source fixture: package sample\n"), 0600); err != nil {
				t.Fatal(err)
			}
			provider := &refusalDiagnosticProvider{
				FakeProvider:  providertest.NewFakeProvider(),
				structured:    test.structured,
				childTurns:    make(map[string]int),
				parentBlocked: make(chan struct{}),
			}
			runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
				return provider, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)

			type runResult struct {
				value execmod.Result
				err   error
			}
			completed := make(chan runResult, 1)
			go func() {
				value, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Review a harmless code fixture."}, nil)
				completed <- runResult{value: value, err: runErr}
			}()
			select {
			case <-provider.parentBlocked:
			case <-time.After(10 * time.Second):
				t.Fatal("parent did not reach the post-wait observation point")
			}
			cancel()
			outcome := <-completed
			result := outcome.value
			if result.ID == "" {
				t.Fatalf("diagnostic parent run did not preserve its identity: %+v, %v", result, outcome.err)
			}

			captured := provider.capturedContext()
			if !strings.Contains(captured.SystemPrompt, "Diagnostic context fixture: review source only.") {
				t.Fatal("provider request omitted workspace context")
			}
			if !strings.Contains(captured.SystemPrompt, "You are a delegated child execution") || !strings.Contains(captured.SystemPrompt, "references/develop.md") {
				t.Fatal("provider request omitted child guidance or the explicitly activated opera skill")
			}
			if len(captured.Messages) != 3 {
				t.Fatalf("captured message count = %d, want user brief, tool call, and tool result", len(captured.Messages))
			}
			brief := captured.Messages[0]
			if brief.Role != ai.RoleUser || !strings.Contains(capturedMessageText(brief), "Assignment: review\n") || !strings.Contains(capturedMessageText(brief), "Objective: Use $opera to review a harmless Go fixture") || !strings.Contains(capturedMessageText(brief), "Acceptance criteria: Return concise findings") {
				t.Fatalf("captured user brief = %+v", brief)
			}
			call := captured.Messages[1]
			if call.Role != ai.RoleAssistant || len(call.ToolCalls) != 1 || call.ToolCalls[0].Name != "read_file" {
				t.Fatalf("captured tool call = %+v", call)
			}
			toolResult := captured.Messages[2]
			if toolResult.Role != ai.RoleToolResult || toolResult.ToolResult == nil || toolResult.ToolResult.ToolName != "read_file" || !strings.Contains(capturedMessageText(toolResult), "Sanitized source fixture: package sample") {
				t.Fatalf("captured tool result = %+v", toolResult)
			}

			inspectCtx := context.Background()
			children, err := runtime.Service.Work.Children(inspectCtx, result.ID)
			if err != nil || len(children) != 1 {
				t.Fatalf("diagnostic children = %+v, %v", children, err)
			}
			if children[0].Status != test.status {
				t.Fatalf("child status = %q, want %q (error=%q outcome=%+v)", children[0].Status, test.status, children[0].Error, children[0].Outcome)
			}
			if test.structured {
				if !strings.Contains(children[0].Error, subscription.ErrStructuredRefusal.Error()) {
					t.Fatalf("structured refusal error was not preserved by runtime: %q", children[0].Error)
				}
			} else if children[0].Outcome.Text != "I cannot help with elections." {
				t.Fatalf("text refusal was not preserved as a completed answer: %+v", children[0].Outcome)
			}
		})
	}
}

type refusalDiagnosticProvider struct {
	*providertest.FakeProvider
	mu            sync.Mutex
	rootID        string
	rootTurn      int
	childTurns    map[string]int
	structured    bool
	captured      ai.Context
	parentBlocked chan struct{}
	blockOnce     sync.Once
}

func (p *refusalDiagnosticProvider) ID() string { return "openai" }

func (p *refusalDiagnosticProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.mu.Lock()
	if p.rootID == "" {
		p.rootID = request.Options.RunID
	}
	isRoot := p.rootID == request.Options.RunID
	if isRoot {
		turn := p.rootTurn
		p.rootTurn++
		p.mu.Unlock()
		switch turn {
		case 0:
			return fakeEvents(ctx, request, toolCall("diagnostic-plan", "subagent_plan", `{"decision":"delegate","reason":"offline refusal reproduction","nodes":[{"id":"review","objective":"Use $opera to review a harmless Go fixture for correctness","deliverable":"Return concise findings and cite the fixture text","owner":"child","read_scope":["README.md"]}]}`))
		case 1:
			plan, err := scriptPlan(request)
			if err != nil {
				return nil, err
			}
			return fakeEvents(ctx, request, toolCall("diagnostic-wait", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "review")})))
		default:
			p.blockOnce.Do(func() { close(p.parentBlocked) })
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	turn := p.childTurns[request.Options.RunID]
	p.childTurns[request.Options.RunID] = turn + 1
	p.mu.Unlock()
	if turn == 0 {
		return fakeEvents(ctx, request, toolCall("fixture-read", "read_file", `{"path":"README.md"}`))
	}
	p.mu.Lock()
	p.captured = request.Context
	structured := p.structured
	p.mu.Unlock()
	if structured {
		return refusalDiagnosticErrorStream{err: subscription.ErrStructuredRefusal}, nil
	}
	return fakeEvents(ctx, request, ai.TextDelta{Text: "I cannot help with elections."})
}

func (p *refusalDiagnosticProvider) capturedContext() ai.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.captured
}

type refusalDiagnosticErrorStream struct{ err error }

func (s refusalDiagnosticErrorStream) Next(context.Context) (ai.Event, error) { return nil, s.err }
func (refusalDiagnosticErrorStream) Close() error                             { return nil }

func capturedMessageText(message ai.Message) string {
	var text strings.Builder
	for _, block := range message.Content {
		if block.Type == ai.ContentText {
			text.WriteString(block.Text)
		}
	}
	if message.ToolResult != nil {
		for _, block := range message.ToolResult.Content {
			if block.Type == ai.ContentText {
				text.WriteString(block.Text)
			}
		}
	}
	return text.String()
}

var _ providers.Provider = (*refusalDiagnosticProvider)(nil)
var _ providers.EventStream = refusalDiagnosticErrorStream{}
