package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	config "github.com/diasYuri/opera/internal/modules/configuration"
	execmod "github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
)

func TestSubagentCorrectionRetryStartsFreshRunAndWaitsForAcceptance(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	script := &correctionRetryScript{runs: map[string][]string{}}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return correctionRetryProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Fix the parser and verify the result."}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("correction retry run = %+v, %v; tool errors: %s", result, err, runToolErrors(ctx, runtime, result.ID))
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	repair, repairFound := findDelegationNode(plan, "repair")
	verify, verifyFound := findDelegationNode(plan, "verify")
	if !repairFound || repair.State != "accepted" || repair.Attempt != 2 || len(repair.History) != 1 {
		t.Fatalf("current repair attempt was not accepted with history preserved: %+v", repair)
	}
	if !verifyFound || verify.State != "accepted" || script.verifyStartedBeforeAcceptance {
		t.Fatalf("dependent assignment started before current delivery acceptance: node=%+v script=%+v", verify, script)
	}
	if len(script.runs["repair"]) != 2 || script.runs["repair"][0] == script.runs["repair"][1] {
		t.Fatalf("retry did not receive its own run ID: %v", script.runs["repair"])
	}
	if !script.correctionReceived || !script.staleReviewFenced {
		t.Fatalf("retry context or stale review was not observed: %+v", script)
	}
}

func TestSubagentCorrectionRetryCanBeTakenOverAfterSecondRejection(t *testing.T) {
	cfg := configuration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	script := &correctionRetryScript{runs: map[string][]string{}, takeOverSecond: true}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return correctionRetryProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	script.work = runtime.Service.Work

	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Fix the parser and verify the result."}, nil)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("correction retry takeover run = %+v, %v; tool errors: %s", result, err, runToolErrors(ctx, runtime, result.ID))
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	repair, found := findDelegationNode(plan, "repair")
	if !found || repair.Owner != "parent" || repair.State != "accepted" || repair.Attempt != 3 || len(repair.History) != 2 {
		t.Fatalf("takeover of corrected attempt was not accepted as the current attempt: %+v", repair)
	}
	if repair.History[0].Attempt != 1 || repair.History[0].State != "rejected" || repair.History[1].Attempt != 2 || repair.History[1].State != "rejected" {
		t.Fatalf("rejected attempts were not preserved through takeover: %+v", repair.History)
	}
	if len(script.runs["repair"]) != 2 || script.runs["repair"][0] == script.runs["repair"][1] || !script.takeoverPreferred {
		t.Fatalf("second rejection did not prefer takeover for the distinct retry run: runs=%v preferred=%v", script.runs["repair"], script.takeoverPreferred)
	}
}

type correctionRetryScript struct {
	mu                            sync.Mutex
	rootID                        string
	rootTurn                      int
	runs                          map[string][]string
	acceptIssued                  bool
	verifyStartedBeforeAcceptance bool
	correctionReceived            bool
	staleReviewFenced             bool
	takeOverSecond                bool
	takeoverPreferred             bool
	work                          *execmod.Work
}

type correctionRetryProvider struct {
	*providertest.FakeProvider
	script *correctionRetryScript
}

func (correctionRetryProvider) ID() string { return "openai" }

func (p correctionRetryProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	isRoot := request.Options.RunID == p.script.rootID
	if !isRoot {
		node := correctionRetryAssignment(request)
		if node == "" {
			p.script.mu.Unlock()
			return nil, fmt.Errorf("child request %q omitted its assignment", request.Options.RunID)
		}
		p.script.runs[node] = append(p.script.runs[node], request.Options.RunID)
		if node == "verify" && !p.script.acceptIssued {
			p.script.verifyStartedBeforeAcceptance = true
		}
		if node == "repair" && len(p.script.runs[node]) == 2 {
			p.script.correctionReceived = correctionRetryHasPrompt(request, "Requested correction: Add a regression check for escaped delimiters.")
		}
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Completed " + node + " with verified regression evidence.")})
	}
	turn := p.script.rootTurn
	p.script.rootTurn++
	p.script.mu.Unlock()
	switch turn {
	case 0:
		plan := `{"decision":"delegate","reason":"repair first and verify only accepted work","nodes":[{"id":"repair","objective":"Repair parser handling","deliverable":"A verified parser fix","owner":"child","read_scope":["internal/parser"],"write_scope":["internal/parser"]},{"id":"verify","objective":"Verify the parser repair","deliverable":"Evidence for the parser fix","owner":"child","depends_on":["repair"],"read_scope":["internal/parser"]}]}`
		if p.script.takeOverSecond {
			plan = `{"decision":"delegate","reason":"repair and supervise the correction","nodes":[{"id":"repair","objective":"Repair parser handling","deliverable":"A verified parser fix","owner":"child","read_scope":["internal/parser"],"write_scope":["internal/parser"]}]}`
		}
		return fakeEvents(ctx, request, toolCall("retry-plan", "subagent_plan", plan))
	case 1:
		plan, err := correctionRetryPlan(request, "subagent_plan")
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("retry-wait-first", "subagent_wait", mustJSON(map[string]string{"id": correctionRetryChildID(plan, "repair")})))
	case 2:
		return fakeEvents(ctx, request, toolCall("retry-reject", "subagent_review", `{"node_id":"repair","attempt":1,"decision":"reject","evidence":"The parser fix has no regression test for escaped delimiters."}`))
	case 3:
		plan, err := correctionRetryPlan(request, "subagent_review")
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("retry-correct", "subagent_retry", mustJSON(map[string]any{
			"node_id": "repair", "revision": plan.Revision, "attempt": 1,
			"correction": "Add a regression check for escaped delimiters.",
		})))
	case 4:
		return fakeEvents(ctx, request, toolCall("retry-stale-review", "subagent_review", `{"node_id":"repair","attempt":1,"decision":"accept","evidence":"late evidence from attempt one"}`))
	case 5:
		if !toolResultContains(request, "subagent_review", "current attempt 2") {
			return nil, errors.New("stale review did not report the current retry attempt")
		}
		p.script.mu.Lock()
		p.script.staleReviewFenced = true
		p.script.mu.Unlock()
		plan, err := correctionRetryPlan(request, "subagent_retry")
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("retry-wait-second", "subagent_wait", mustJSON(map[string]string{"id": correctionRetryChildID(plan, "repair")})))
	case 6:
		if p.script.takeOverSecond {
			return fakeEvents(ctx, request, toolCall("retry-reject-second", "subagent_review", `{"node_id":"repair","attempt":2,"decision":"reject","evidence":"The correction still misses escaped delimiter coverage."}`))
		}
		p.script.mu.Lock()
		p.script.acceptIssued = true
		p.script.mu.Unlock()
		return fakeEvents(ctx, request, toolCall("retry-accept", "subagent_review", `{"node_id":"repair","attempt":2,"decision":"accept","evidence":"The regression check now covers escaped delimiters."}`))
	case 7:
		if p.script.takeOverSecond {
			plan, err := correctionRetryPlan(request, "subagent_review")
			if err != nil {
				return nil, err
			}
			view, err := p.script.work.Supervision(ctx, request.Options.RunID)
			if err != nil {
				return nil, err
			}
			for _, assignment := range view.Assignments {
				if !assignment.Archived && assignment.NodeID == "repair" && assignment.Attempt == 2 {
					p.script.mu.Lock()
					p.script.takeoverPreferred = assignment.NextAction == "takeover_preferred_or_change_retry_strategy"
					p.script.mu.Unlock()
				}
			}
			return fakeEvents(ctx, request, toolCall("retry-takeover-second", "subagent_takeover", mustJSON(map[string]any{
				"node_id": "repair", "revision": plan.Revision, "attempt": 2,
			})))
		}
		plan, err := correctionRetryPlan(request, "subagent_review")
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("retry-wait-dependent", "subagent_wait", mustJSON(map[string]string{"id": correctionRetryChildID(plan, "verify")})))
	case 8:
		if p.script.takeOverSecond {
			return fakeEvents(ctx, request, toolCall("retry-accept-takeover", "subagent_review", `{"node_id":"repair","attempt":3,"decision":"accept","evidence":"The parent completed and verified the repaired parser."}`))
		}
		return fakeEvents(ctx, request, toolCall("retry-accept-dependent", "subagent_review", `{"node_id":"verify","attempt":1,"decision":"accept","evidence":"The accepted parser fix was verified."}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "The corrected parser fix is accepted and verified."})
	}
}

func correctionRetryAssignment(request providers.StreamRequest) string {
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			for _, node := range []string{"repair", "verify"} {
				if strings.Contains(block.Text, "Assignment: "+node+"\n") {
					return node
				}
			}
		}
	}
	return ""
}

func correctionRetryHasPrompt(request providers.StreamRequest, text string) bool {
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			if strings.Contains(block.Text, text) {
				return true
			}
		}
	}
	return false
}

func correctionRetryPlan(request providers.StreamRequest, tool string) (execmod.DelegationPlan, error) {
	for index := len(request.Context.Messages) - 1; index >= 0; index-- {
		message := request.Context.Messages[index]
		if message.ToolResult == nil || message.ToolResult.ToolName != tool {
			continue
		}
		raw := message.ToolResult.Details
		if len(raw) == 0 && len(message.ToolResult.Content) > 0 {
			raw = json.RawMessage(message.ToolResult.Content[0].Text)
		}
		var plan execmod.DelegationPlan
		if err := json.Unmarshal(raw, &plan); err != nil {
			return plan, err
		}
		return plan, nil
	}
	return execmod.DelegationPlan{}, fmt.Errorf("provider did not receive the %s plan result", tool)
}

func correctionRetryChildID(plan execmod.DelegationPlan, nodeID string) string {
	for _, node := range plan.Nodes {
		if node.ID == nodeID {
			return node.ChildID
		}
	}
	return ""
}
