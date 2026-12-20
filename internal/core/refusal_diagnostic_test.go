package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
		delivery   string
		response   string
		nextAction string
	}{
		{name: "plain refusal text remains a completed response", status: execmod.ChildCompleted, delivery: "ready_for_review", nextAction: "inspect_evidence_and_review"},
		{name: "structured provider refusal blocks the child", structured: true, status: execmod.ChildFailed, delivery: "refused", nextAction: "reject_or_replan"},
		{name: "valid zero finding delivery", status: execmod.ChildCompleted, delivery: "ready_for_review", nextAction: "inspect_evidence_and_review", response: `{"status":"ready_for_review","summary":"No findings","findings":[],"evidence":["Reviewed README.md"]}`},
		{name: "partial delivery", status: execmod.ChildCompleted, delivery: "partial", nextAction: "inspect_evidence_and_review", response: `{"status":"partial","summary":"Review incomplete","findings":["README examples not checked"],"evidence":["Read README.md"]}`},
		{name: "invalid delivery", status: execmod.ChildCompleted, delivery: "invalid", nextAction: "reject_or_replan", response: `{"status":"ready_for_review","summary":"No evidence","findings":[],"evidence":[]}`},
		{name: "blocked delivery", status: execmod.ChildCompleted, delivery: "blocked", nextAction: "review_or_replan", response: `{"status":"blocked","summary":"README missing","findings":[],"evidence":[]}`},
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
				delivery:      test.response,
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
			if children[0].DeliveryState != test.delivery {
				t.Fatalf("child delivery = %q, want %q (error=%q outcome=%+v)", children[0].DeliveryState, test.delivery, children[0].Error, children[0].Outcome)
			}
			supervision, err := runtime.Service.Work.Supervision(inspectCtx, result.ID)
			if err != nil || len(supervision.Assignments) != 1 {
				t.Fatalf("delivery supervision = %+v, %v", supervision, err)
			}
			assignment := supervision.Assignments[0]
			if assignment.RunState != string(test.status) || assignment.DeliveryState != test.delivery || assignment.NextAction != test.nextAction {
				t.Fatalf("delivery projection = %+v, want run %q, delivery %q, next action %q", assignment, test.status, test.delivery, test.nextAction)
			}
			if (test.delivery == "refused" || test.delivery == "invalid" || test.delivery == "blocked") && (!assignment.Evidence.Available || assignment.Evidence.Kind == "") {
				t.Fatalf("delivery projection omitted its evidence class: %+v", assignment)
			}
			if test.structured {
				if !strings.Contains(children[0].Error, subscription.ErrStructuredRefusal.Error()) {
					t.Fatalf("structured refusal error was not preserved by runtime: %q", children[0].Error)
				}
			} else if test.response == "" && children[0].Outcome.Text != "I cannot help with elections." {
				t.Fatalf("text refusal was not preserved as a completed answer: %+v", children[0].Outcome)
			} else if test.response != "" && children[0].Outcome.Text != test.response {
				t.Fatalf("structured delivery was not preserved: %+v", children[0].Outcome)
			}
		})
	}
}

func TestDelegatedSubscriptionRequestCapturesScopeToolsAndCompaction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configuration(t)
	cfg.Values["provider"] = config.Value{Value: subscription.ProviderID, Source: "test"}
	cfg.Values["limits.context_tokens"] = config.Value{Value: 18000, Source: "test"}
	readme := "Sanitized subscription scope fixture: package sample.\n" + strings.Repeat("large unneeded output ", 2400)
	if err := os.WriteFile(filepath.Join(cfg.Paths.Workspace, "README.md"), []byte(readme), 0600); err != nil {
		t.Fatal(err)
	}
	credentialMarker := "credential-marker-must-never-enter-request-body"
	transport := &delegatedSubscriptionTransport{credentialMarker: credentialMarker}
	childProvider := subscription.NewProviderWithTransport(func(context.Context, string) (string, error) {
		return credentialMarker, nil
	}, transport)
	provider := &refusalDiagnosticProvider{
		FakeProvider:  providertest.NewFakeProvider(),
		childTurns:    make(map[string]int),
		parentBlocked: make(chan struct{}),
		providerID:    subscription.ProviderID,
		childProvider: childProvider,
	}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return provider, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	completed := make(chan error, 1)
	go func() {
		_, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Review a harmless code fixture."}, nil)
		completed <- runErr
	}()
	select {
	case <-provider.parentBlocked:
	case <-time.After(10 * time.Second):
		t.Fatal("parent did not reach the post-wait observation point")
	}
	cancel()
	if runErr := <-completed; runErr != nil && !errors.Is(runErr, context.Canceled) {
		t.Fatalf("parent run returned an unexpected error after cancellation: %v", runErr)
	}

	bodies := transport.requestBodies()
	if len(bodies) != 3 {
		t.Fatalf("subscription child made %d requests, want initial, compaction, and resumed requests", len(bodies))
	}
	for i, body := range bodies {
		if strings.Contains(string(body), credentialMarker) {
			t.Fatalf("credential marker appeared in request body %d", i+1)
		}
	}
	if !strings.Contains(string(bodies[0]), "Objective: Use $opera to review a harmless Go fixture for correctness") ||
		!strings.Contains(string(bodies[0]), "Declared read scope: README.md") {
		t.Fatal("final subscription request omitted the child objective or declared read scope")
	}
	if !correlatedToolHistoryPresent(bodies) {
		t.Fatal("subscription request did not preserve the child tool call/result correlation")
	}
	if !strings.Contains(string(bodies[2]), "COMPACTED_CHILD_SUMMARY_MARKER") || strings.Contains(string(bodies[2]), "large unneeded output") {
		t.Fatal("resumed child request did not use compacted evidence instead of replaying the large tool result")
	}
	children, err := runtime.Service.Work.Children(context.Background(), provider.rootID)
	if err != nil || len(children) != 1 || children[0].Status != execmod.ChildCompleted || !strings.Contains(children[0].Outcome.Text, "completed after compaction") {
		t.Fatalf("compacted subscription child did not complete: %+v, %v", children, err)
	}
}

type delegatedSubscriptionTransport struct {
	mu               sync.Mutex
	credentialMarker string
	bodies           [][]byte
}

func (t *delegatedSubscriptionTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("Authorization") != "Bearer "+t.credentialMarker || request.URL.String() != "https://api.openai.com/v1/responses" {
		return nil, errors.New("unexpected offline subscription request")
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	_ = request.Body.Close()
	var input struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.bodies = append(t.bodies, append([]byte(nil), body...))
	call := len(t.bodies)
	t.mu.Unlock()
	switch call {
	case 1:
		return subscriptionFixtureResponse("data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"read-item\",\"call_id\":\"read-call\",\"name\":\"read_file\"}}\n\n" +
			"data: {\"type\":\"response.function_call_arguments.done\",\"output_index\":0,\"item_id\":\"read-item\",\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"README.md\\\"}\"}\n\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"child-read\",\"status\":\"completed\"}}\n\n"), nil
	case 2:
		if len(input.Tools) != 0 {
			return nil, errors.New("expected the second subscription request to compact without tools")
		}
		return subscriptionTextResponse("## Decisions and evidence\nCOMPACTED_CHILD_SUMMARY_MARKER: README contains sanitized package sample evidence.\n\n## Outcomes and open questions\nThe child can finish the bounded review."), nil
	default:
		if len(input.Tools) == 0 {
			return nil, errors.New("expected the resumed child request to restore its tools")
		}
		return subscriptionTextResponse("Child completed after compaction with the README evidence."), nil
	}
}

func (t *delegatedSubscriptionTransport) requestBodies() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	bodies := make([][]byte, len(t.bodies))
	for i, body := range t.bodies {
		bodies[i] = append([]byte(nil), body...)
	}
	return bodies
}

func subscriptionFixtureResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func subscriptionTextResponse(text string) *http.Response {
	textJSON, _ := json.Marshal(text)
	return subscriptionFixtureResponse("data: {\"type\":\"response.output_text.delta\",\"delta\":" + string(textJSON) + "}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"child-completed\",\"status\":\"completed\"}}\n\n")
}

func correlatedToolHistoryPresent(bodies [][]byte) bool {
	for _, body := range bodies {
		serialized := string(body)
		if strings.Contains(serialized, "[tool_call id=read-call|read-item name=read_file]") &&
			strings.Contains(serialized, "[tool_result id=read-call|read-item name=read_file error=false]") &&
			strings.Contains(serialized, "Sanitized subscription scope fixture: package sample") {
			return true
		}
	}
	return false
}

type refusalDiagnosticProvider struct {
	*providertest.FakeProvider
	mu            sync.Mutex
	providerID    string
	childProvider providers.Provider
	rootID        string
	rootTurn      int
	childTurns    map[string]int
	structured    bool
	delivery      string
	captured      ai.Context
	parentBlocked chan struct{}
	blockOnce     sync.Once
}

func (p *refusalDiagnosticProvider) ID() string {
	if p.providerID != "" {
		return p.providerID
	}
	return "openai"
}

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
	childProvider := p.childProvider
	p.mu.Unlock()
	if childProvider != nil {
		return childProvider.Stream(ctx, request)
	}
	if turn == 0 {
		return fakeEvents(ctx, request, toolCall("fixture-read", "read_file", `{"path":"README.md"}`))
	}
	p.mu.Lock()
	p.captured = request.Context
	structured := p.structured
	delivery := p.delivery
	p.mu.Unlock()
	if structured {
		return refusalDiagnosticErrorStream{err: subscription.ErrStructuredRefusal}, nil
	}
	if delivery != "" {
		return fakeEvents(ctx, request, ai.TextDelta{Text: delivery})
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
