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

const (
	stage78BoardFinding  = "B found a compatibility constraint: preserve the original tool generation."
	stage78StaleEvidence = "Attempt 1 preliminary finding, recorded before its recoverable provider interruption."
)

func TestSubagentIntegrationRecoveryBoardReviewAndDependentOnce(t *testing.T) {
	cfg := stage78Config(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	script := newStage78IntegrationScript()
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return stage78IntegrationProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if runtime != nil {
			closeRuntime(t, runtime)
		}
	}()
	defer script.unblock()

	type runOutcome struct {
		result execmod.Result
		err    error
	}
	started := time.Now()
	finished := make(chan runOutcome, 1)
	go func() {
		result, runErr := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Review configuration and execution, then integrate the findings."}, nil)
		finished <- runOutcome{result: result, err: runErr}
	}()
	select {
	case <-script.bPosted:
	case outcome := <-finished:
		t.Fatalf("root ended before B posted to A: result=%+v err=%v", outcome.result, outcome.err)
	case <-ctx.Done():
		t.Fatalf("B did not post its board finding: %s", script.summary())
	}

	parentID := script.parentID()
	childIDs := script.childRunIDs()
	if childIDs["a"] == "" || childIDs["b"] == "" {
		t.Fatalf("A/B did not both start: child run IDs=%#v", childIDs)
	}
	if messages, err := runtime.Service.Work.BoardNotifications(ctx, childIDs["b"]); err != nil || len(messages) != 0 {
		t.Fatalf("B could read a private message addressed to A: messages=%#v err=%v", messages, err)
	}
	if _, err := runtime.Service.Work.BoardNotifications(ctx, "unrelated-tree-run"); !errors.Is(err, execmod.ErrBoardNoAccess) {
		t.Fatalf("foreign tree read error=%v, want board access denied", err)
	}
	plan, err := runtime.Service.Work.GetDelegationPlan(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := findDelegationNode(plan, "c"); !ok || c.State != "pending" || script.nodeStarts("c") != 0 {
		t.Fatalf("a board message released dependent C without parent acceptance: node=%+v found=%t starts=%d", c, ok, script.nodeStarts("c"))
	}
	script.releaseB()

	select {
	case <-script.aRetryEntered:
	case outcome := <-finished:
		t.Fatalf("root ended before A resumed through the supervisor: result=%+v err=%v", outcome.result, outcome.err)
	case <-ctx.Done():
		children, _ := runtime.Service.Work.Children(context.Background(), script.parentID())
		t.Fatalf("A did not enter the retry started by Work.Wait recovery: %s children=%#v", script.summary(), children)
	}
	if !script.aReadBoardFinding() {
		t.Fatal("A did not receive B's board message before its interruption")
	}
	supervision, err := runtime.Service.Work.Supervision(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	var aAssignment *execmod.SupervisionAssignment
	for i := range supervision.Assignments {
		if supervision.Assignments[i].NodeID == "a" {
			aAssignment = &supervision.Assignments[i]
			break
		}
	}
	if aAssignment == nil || aAssignment.Attempt != 2 || aAssignment.State != "running" {
		t.Fatalf("replacement attempt was not durably visible before review: assignment=%+v", aAssignment)
	}
	script.releaseA()

	select {
	case stale := <-script.staleReviewResult:
		if stale.accepted {
			t.Errorf("subagent_review accepted stale attempt-1 evidence after attempt 2 completed; replay evidence %q for node a to reproduce", stage78StaleEvidence)
		} else if !strings.Contains(stale.err, "current attempt 2") {
			t.Errorf("stale review was rejected for an unexpected reason: %q", stale.err)
		}
	case outcome := <-finished:
		t.Fatalf("root ended before the stale review result was checked: result=%+v err=%v", outcome.result, outcome.err)
	case <-ctx.Done():
		t.Fatal("provider script did not reach stale review")
	}
	script.releaseReview()

	select {
	case outcome := <-finished:
		if outcome.err != nil || outcome.result.ExitCode != 0 {
			t.Fatalf("integrated result=%+v err=%v; root tool errors: %s", outcome.result, outcome.err, runToolErrors(ctx, runtime, outcome.result.ID))
		}
		parentID = outcome.result.ID
	case <-ctx.Done():
		t.Fatal("A/B/C integration did not finish", ctx.Err())
	}

	plan, err = runtime.Service.Work.GetDelegationPlan(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		node, ok := findDelegationNode(plan, id)
		if !ok || node.State != "accepted" || node.Evidence == "" {
			t.Fatalf("delegation node %q was not accepted with evidence: %+v", id, node)
		}
	}
	if a, _ := findDelegationNode(plan, "a"); a.Attempt != 1 {
		t.Fatalf("A logical assignment attempt=%d after supervisor recovery, want 1", a.Attempt)
	}
	if b, _ := findDelegationNode(plan, "b"); b.Attempt != 1 {
		t.Fatalf("B attempt=%d, want one execution without retry", b.Attempt)
	}
	if c, _ := findDelegationNode(plan, "c"); c.Attempt != 1 || script.nodeStarts("c") != 1 {
		t.Fatalf("C starts=%d plan=%+v, want exactly one run", script.nodeStarts("c"), c)
	}
	children, err := runtime.Service.Work.Children(ctx, parentID)
	if err != nil || len(children) != 3 {
		t.Fatalf("durable child records=%#v err=%v, want exactly A/B/C", children, err)
	}
	if got := script.nodeStreams("b"); got != 2 {
		t.Fatalf("B provider streams=%d, want one post and one completion turn, without a repeated run", got)
	}
	if got := script.nodeStreams("c"); got != 1 {
		t.Fatalf("C provider streams=%d, want exactly one", got)
	}
	board, err := readStage78Board(ctx, runtime, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Messages) != 2 || board.Messages[0].Sender != childIDs["b"] || board.Messages[0].Recipient != childIDs["a"] || board.Messages[0].Body != stage78BoardFinding || board.Messages[1].Sender != childIDs["a"] {
		t.Fatalf("SQLite board history=%#v, want B's private finding and A's first-attempt finding", board.Messages)
	}
	if board.Cursors[childIDs["a"]].Acknowledged != 1 || board.Cursors[childIDs["b"]].Acknowledged != 0 {
		t.Fatalf("board cursors after A read: A=%+v B=%+v", board.Cursors[childIDs["a"]], board.Cursors[childIDs["b"]])
	}

	if err := runtime.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	runtime = nil
	reopened, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return providertest.NewFakeProvider(), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	runtime = reopened
	restored, err := readStage78Board(ctx, reopened, parentID)
	if err != nil || len(restored.Messages) != 2 || restored.Messages[0].Body != stage78BoardFinding {
		t.Fatalf("SQLite board history after runtime restart=%#v err=%v", restored, err)
	}
	metrics := script.metrics()
	t.Logf("integrated scripted run: elapsed=%s provider_calls=%d input_token_estimate=%d synthetic_output_tokens=%d total_token_estimate=%d max_child_overlap=%d recoverable_failures=%d A/B/C_streams=%d/%d/%d",
		time.Since(started).Round(time.Millisecond), metrics.calls, metrics.inputTokens, metrics.outputTokens,
		metrics.inputTokens+metrics.outputTokens, metrics.maxChildren, metrics.recoverableFailures,
		script.nodeStreams("a"), script.nodeStreams("b"), script.nodeStreams("c"))
}

func stage78Config(t *testing.T) config.Resolved {
	t.Helper()
	cfg := configuration(t)
	cfg.Values["agents.max_concurrent"] = config.Value{Value: 2, Source: "stage-07-integration"}
	return cfg
}

type stage78IntegrationScript struct {
	mu                sync.Mutex
	rootID            string
	rootTurn          int
	rootTrace         []string
	childIDs          map[string]string
	streams           map[string]int
	starts            map[string]int
	activeNodes       map[string]bool
	active            int
	maxChildren       int
	failures          int
	inputTokens       int64
	aRead             bool
	bPosted           chan struct{}
	aAssignedChan     chan struct{}
	aRetryEntered     chan struct{}
	staleReviewResult chan stage78StaleReviewResult
	releaseBChan      chan struct{}
	releaseAChan      chan struct{}
	releaseReviewChan chan struct{}
	bPostOnce         sync.Once
	aRetryOnce        sync.Once
	reviewOnce        sync.Once
	releaseBOnce      sync.Once
	releaseAOnce      sync.Once
	aAssignedOnce     sync.Once
}

func newStage78IntegrationScript() *stage78IntegrationScript {
	return &stage78IntegrationScript{
		childIDs: map[string]string{}, streams: map[string]int{}, starts: map[string]int{}, activeNodes: map[string]bool{},
		bPosted: make(chan struct{}), aAssignedChan: make(chan struct{}), aRetryEntered: make(chan struct{}), staleReviewResult: make(chan stage78StaleReviewResult, 1),
		releaseBChan: make(chan struct{}), releaseAChan: make(chan struct{}), releaseReviewChan: make(chan struct{}),
	}
}

type stage78IntegrationProvider struct {
	*providertest.FakeProvider
	script *stage78IntegrationScript
}

func (stage78IntegrationProvider) ID() string { return "openai" }

func (p stage78IntegrationProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	isRoot := p.script.rootID == request.Options.RunID
	if !isRoot {
		node := stage78Assignment(request)
		if node == "" {
			p.script.mu.Unlock()
			return nil, fmt.Errorf("assignment missing in run %s", request.Options.RunID)
		}
		p.script.childIDs[node] = request.Options.RunID
		p.script.streams[node]++
		p.script.inputTokens += providers.EstimateTokens(request.Context)
		if node == "a" && p.script.streams[node] == 1 {
			p.script.aAssignedOnce.Do(func() { close(p.script.aAssignedChan) })
		}
		if p.script.streams[node] == 1 || node == "a" && p.script.streams[node] == 5 {
			p.script.starts[node]++
			p.script.activeNodes[node] = true
			p.script.active++
			if p.script.active > p.script.maxChildren {
				p.script.maxChildren = p.script.active
			}
		}
		call := p.script.streams[node]
		p.script.inputTokens += providers.EstimateTokens(request.Context)
		p.script.mu.Unlock()
		return p.child(ctx, request, node, call)
	}
	turn := p.script.rootTurn
	p.script.rootTurn++
	p.script.inputTokens += providers.EstimateTokens(request.Context)
	for _, message := range request.Context.Messages {
		if message.ToolResult != nil {
			p.script.rootTrace = append(p.script.rootTrace, fmt.Sprintf("%s error=%t content=%v", message.ToolResult.ToolName, message.ToolResult.IsError, message.ToolResult.Content))
		}
	}
	p.script.mu.Unlock()
	switch turn {
	case 0:
		return fakeEvents(ctx, request, toolCall("stage78-plan", "subagent_plan", `{"decision":"delegate","reason":"independent findings require explicit review before integration","nodes":[{"id":"a","objective":"Inspect configuration","deliverable":"A reviewed finding","owner":"child","read_scope":["docs/configuration"]},{"id":"b","objective":"Inspect execution","deliverable":"B reviewed finding","owner":"child","read_scope":["internal/modules/execution"]},{"id":"c","objective":"Integrate accepted findings","deliverable":"A verified integrated result","owner":"child","depends_on":["a","b"],"write_scope":["docs/integration"]}]}`))
	case 1, 2:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		node := "a"
		if turn == 2 {
			node = "b"
		}
		return fakeEvents(ctx, request, toolCall("stage78-wait-"+node, "subagent_wait", mustJSON(map[string]string{"id": childID(plan, node)})))
	case 3:
		return fakeEvents(ctx, request, toolCall("stage78-stale-accept-a", "subagent_review", mustJSON(map[string]string{"node_id": "a", "decision": "accept", "evidence": stage78StaleEvidence})))
	case 4:
		accepted, reviewError, found := stage78ReviewOutcome(request)
		if !found {
			return nil, errors.New("parent did not receive stale A review result")
		}
		p.script.staleReviewResult <- stage78StaleReviewResult{accepted: accepted, err: reviewError}
		<-p.script.releaseReviewChan
		if accepted {
			return fakeEvents(ctx, request, toolCall("stage78-accept-b", "subagent_review", `{"node_id":"b","decision":"accept","evidence":"current B result reviewed"}`))
		}
		return fakeEvents(ctx, request,
			toolCall("stage78-accept-a", "subagent_review", `{"node_id":"a","attempt":2,"decision":"accept","evidence":"current recovered A result reviewed"}`),
			toolCall("stage78-accept-b", "subagent_review", `{"node_id":"b","decision":"accept","evidence":"current B result reviewed"}`))
	case 5:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		return fakeEvents(ctx, request, toolCall("stage78-wait-c", "subagent_wait", mustJSON(map[string]string{"id": childID(plan, "c")})))
	case 6:
		return fakeEvents(ctx, request, toolCall("stage78-accept-c", "subagent_review", `{"node_id":"c","decision":"accept","evidence":"C integrated and checked both accepted findings"}`))
	default:
		return fakeEvents(ctx, request, ai.TextDelta{Text: "Recovered A and integrated accepted A/B findings in C."})
	}
}

func (p stage78IntegrationProvider) child(ctx context.Context, request providers.StreamRequest, node string, call int) (providers.EventStream, error) {
	switch node {
	case "a":
		switch call {
		case 1:
			if err := waitStage78(ctx, p.script.bPosted); err != nil {
				return nil, err
			}
			return fakeEvents(ctx, request, toolCall("stage78-a-read", "subagent_read", `{}`))
		case 2:
			page, ok := stage78ReadPage(request)
			if !ok || len(page.Messages) != 1 || page.Messages[0].Body != stage78BoardFinding {
				return nil, errors.New("A did not receive B's board message")
			}
			p.script.mu.Lock()
			p.script.aRead = true
			p.script.mu.Unlock()
			return fakeEvents(ctx, request, toolCall("stage78-a-ack-read", "subagent_read", mustJSON(map[string]uint64{"cursor": page.Cursor})))
		case 3:
			if !stage78HasToolResult(request, "subagent_read") {
				return nil, errors.New("A did not receive the explicit board cursor acknowledgement")
			}
			return fakeEvents(ctx, request, toolCall("stage78-a-preliminary", "subagent_post", mustJSON(map[string]string{"kind": "finding", "body": stage78StaleEvidence})))
		case 4:
			p.script.mu.Lock()
			p.script.failures++
			p.script.active--
			p.script.mu.Unlock()
			return nil, &providers.NetworkError{Provider: "scripted-offline", StatusCode: 503, Message: "fixture transient outage"}
		case 5:
			p.script.aRetryOnce.Do(func() { close(p.script.aRetryEntered) })
			if err := waitStage78(ctx, p.script.releaseAChan); err != nil {
				return nil, err
			}
			p.finishChild("a")
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("A recovered and confirmed B's configuration constraint.")})
		}
	case "b":
		switch call {
		case 1:
			if err := waitStage78(ctx, p.script.aAssignedChan); err != nil {
				return nil, err
			}
			p.script.mu.Lock()
			recipient := p.script.childIDs["a"]
			p.script.mu.Unlock()
			return fakeEvents(ctx, request, toolCall("stage78-b-post", "subagent_post", mustJSON(map[string]string{"kind": "finding", "to": recipient, "body": stage78BoardFinding})))
		case 2:
			if !stage78HasToolResult(request, "subagent_post") {
				return nil, errors.New("B did not receive its post receipt")
			}
			p.script.bPostOnce.Do(func() { close(p.script.bPosted) })
			if err := waitStage78(ctx, p.script.releaseBChan); err != nil {
				return nil, err
			}
			p.finishChild("b")
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("B verified the configuration constraint.")})
		}
	case "c":
		if call == 1 {
			p.finishChild("c")
			return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("C integrated and verified A and B.")})
		}
	}
	return nil, fmt.Errorf("unexpected provider call %d for assignment %q", call, node)
}

func (p stage78IntegrationProvider) finishChild(node string) {
	p.script.mu.Lock()
	defer p.script.mu.Unlock()
	if p.script.activeNodes[node] {
		p.script.activeNodes[node] = false
		p.script.active--
	}
}

func stage78Assignment(request providers.StreamRequest) string {
	for _, message := range request.Context.Messages {
		if message.Role != ai.RoleUser {
			continue
		}
		for _, block := range message.Content {
			for _, node := range []string{"a", "b", "c"} {
				if strings.Contains(block.Text, "Assignment: "+node+"\n") {
					return node
				}
			}
		}
	}
	return ""
}

func stage78HasToolResult(request providers.StreamRequest, name string) bool {
	for _, message := range request.Context.Messages {
		if message.ToolResult != nil && message.ToolResult.ToolName == name {
			return true
		}
	}
	return false
}

func stage78ReadPage(request providers.StreamRequest) (execmod.BoardPage, bool) {
	for _, message := range request.Context.Messages {
		if message.ToolResult == nil || message.ToolResult.ToolName != "subagent_read" {
			continue
		}
		var page execmod.BoardPage
		if err := json.Unmarshal(message.ToolResult.Details, &page); err == nil {
			return page, true
		}
	}
	return execmod.BoardPage{}, false
}

type stage78StaleReviewResult struct {
	accepted bool
	err      string
}

func stage78ReviewOutcome(request providers.StreamRequest) (bool, string, bool) {
	for _, message := range request.Context.Messages {
		if message.ToolResult != nil && message.ToolResult.ToolName == "subagent_review" {
			var errorText strings.Builder
			if message.ToolResult.IsError {
				for _, block := range message.ToolResult.Content {
					errorText.WriteString(block.Text)
				}
			}
			return !message.ToolResult.IsError, errorText.String(), true
		}
	}
	return false, "", false
}

func (s *stage78IntegrationScript) parentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rootID
}
func (s *stage78IntegrationScript) childRunIDs() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]string{"a": s.childIDs["a"], "b": s.childIDs["b"]}
}
func (s *stage78IntegrationScript) nodeStarts(node string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts[node]
}
func (s *stage78IntegrationScript) nodeStreams(node string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[node]
}
func (s *stage78IntegrationScript) aReadBoardFinding() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aRead
}
func (s *stage78IntegrationScript) releaseB() {
	s.bPostOnce.Do(func() { close(s.bPosted) })
	s.releaseBOnce.Do(func() { close(s.releaseBChan) })
}
func (s *stage78IntegrationScript) releaseA() {
	s.aRetryOnce.Do(func() { close(s.aRetryEntered) })
	s.releaseAOnce.Do(func() { close(s.releaseAChan) })
}
func (s *stage78IntegrationScript) releaseReview() {
	s.reviewOnce.Do(func() { close(s.releaseReviewChan) })
}
func (s *stage78IntegrationScript) unblock() { s.releaseB(); s.releaseA(); s.releaseReview() }
func (s *stage78IntegrationScript) metrics() stage78Metrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.rootTurn + s.streams["a"] + s.streams["b"] + s.streams["c"]
	return stage78Metrics{calls: calls, inputTokens: s.inputTokens, outputTokens: int64(calls-s.failures) * 18, maxChildren: s.maxChildren, recoverableFailures: s.failures}
}

func (s *stage78IntegrationScript) summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("root=%q root_turn=%d children=%v streams=%v starts=%v failures=%d trace=%v", s.rootID, s.rootTurn, s.childIDs, s.streams, s.starts, s.failures, s.rootTrace)
}

type stage78Metrics struct {
	calls                            int
	inputTokens, outputTokens        int64
	maxChildren, recoverableFailures int
}

type stage78Board struct {
	Messages []execmod.BoardMessage `json:"messages"`
	Cursors  map[string]struct {
		Acknowledged uint64 `json:"acknowledged"`
		Delivered    uint64 `json:"delivered"`
	} `json:"cursors"`
}

func readStage78Board(ctx context.Context, runtime *core.Runtime, root string) (stage78Board, error) {
	doc, err := runtime.Service.Records.Get(ctx, "subagent_boards", root)
	if err != nil {
		return stage78Board{}, err
	}
	var board stage78Board
	err = json.Unmarshal(doc.Data, &board)
	return board, err
}

func waitStage78(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
