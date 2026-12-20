package core_test

import (
	"context"
	"fmt"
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

const stage78MeasurementDelay = 35 * time.Millisecond

func TestSubagentIntegrationSyntheticLocalVsPlannedMeasurement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	local := runStage78Measurement(t, ctx, false)
	planned := runStage78Measurement(t, ctx, true)
	if local.maxConcurrent != 1 {
		t.Fatalf("local scripted work overlapped %d assignments, want one", local.maxConcurrent)
	}
	if planned.maxConcurrent < 2 || planned.overlap <= 0 {
		t.Fatalf("planned assignments did not overlap: max=%d overlap=%s", planned.maxConcurrent, planned.overlap)
	}
	comparison, err := execmod.CompareDelegationMeasurements(local.scenario, planned.scenario)
	if err != nil {
		t.Fatal(err)
	}
	if comparison.Local.Assignments != 2 || comparison.Delegated.Assignments != 2 || comparison.Local.AcceptedAssignments != 2 || comparison.Delegated.AcceptedAssignments != 2 {
		t.Fatalf("scripted runtime acceptance observations were incomplete: %+v", comparison)
	}
	if comparison.Local.TotalTokens == 0 || comparison.Delegated.TotalTokens == 0 || comparison.Delegated.Wait <= 0 || comparison.Delegated.MaxConcurrent < 2 || comparison.Delegated.Overlap <= 0 {
		t.Fatalf("scripted runtime metrics were incomplete: %+v", comparison)
	}
	if comparison.Local.Elapsed <= 0 || comparison.Delegated.Elapsed <= 0 || comparison.Local.WorkSpan <= 0 || comparison.Delegated.WorkSpan <= 0 {
		t.Fatalf("scripted runtime durations were incomplete: %+v", comparison)
	}
	if comparison.Local.AcceptanceRate != 1 || comparison.Delegated.AcceptanceRate != 1 || comparison.Local.Rework != 0 || comparison.Delegated.Rework != 0 {
		t.Fatalf("scripted runtime acceptance and rework observations were incomplete: %+v", comparison)
	}
	if comparison.Local.OutputTokens != local.outputTokens || comparison.Delegated.OutputTokens != planned.outputTokens {
		t.Fatalf("scripted runtime output observations were not measured from provider events: local=%d/%d delegated=%d/%d", comparison.Local.OutputTokens, local.outputTokens, comparison.Delegated.OutputTokens, planned.outputTokens)
	}
	if comparison.Local.OutputTokens != stage78ObservedOutputTokens(local.outputEvents) || comparison.Delegated.OutputTokens != stage78ObservedOutputTokens(planned.outputEvents) {
		t.Fatalf("scripted runtime token totals did not match emitted provider events: local=%d/%d delegated=%d/%d", comparison.Local.OutputTokens, stage78ObservedOutputTokens(local.outputEvents), comparison.Delegated.OutputTokens, stage78ObservedOutputTokens(planned.outputEvents))
	}
	t.Logf("offline scripted-provider runtime comparison: %+v", comparison)
}

type stage78Measurement struct {
	elapsed       time.Duration
	workSpan      time.Duration
	overlap       time.Duration
	calls         int
	inputTokens   int64
	outputTokens  int64
	outputEvents  [][]ai.Event
	maxConcurrent int
	scenario      execmod.DelegationMeasurementScenario
}

type stage78MeasurementScript struct {
	mu               sync.Mutex
	planned          bool
	rootID           string
	rootTurn         int
	childStarts      map[string]time.Time
	childEnds        map[string]time.Time
	childStreams     map[string]int
	active           int
	maxActive        int
	entered          int
	bothEntered      chan struct{}
	once             sync.Once
	localStarts      map[string]time.Time
	localEnds        map[string]time.Time
	assignmentInput  map[string]int64
	assignmentOutput map[string]int64
	localCompleted   map[string]bool
	localActive      int
	calls            int
	inputTokens      int64
	outputTokens     int64
	outputEvents     [][]ai.Event
}

type stage78MeasurementProvider struct {
	*providertest.FakeProvider
	script *stage78MeasurementScript
}

func (stage78MeasurementProvider) ID() string { return "openai" }

func (p stage78MeasurementProvider) Stream(ctx context.Context, request providers.StreamRequest) (providers.EventStream, error) {
	p.script.mu.Lock()
	if p.script.rootID == "" {
		p.script.rootID = request.Options.RunID
	}
	p.script.calls++
	inputTokens := providers.EstimateTokens(request.Context)
	p.script.inputTokens += inputTokens
	if request.Options.RunID == p.script.rootID {
		turn := p.script.rootTurn
		p.script.rootTurn++
		if !p.script.planned && (turn == 1 || turn == 2) {
			node := "a"
			if turn == 2 {
				node = "b"
			}
			p.script.assignmentInput[node] += inputTokens
		}
		p.script.mu.Unlock()
		return p.rootStream(ctx, request, turn)
	}
	node := stage78Assignment(request)
	if node == "" {
		p.script.mu.Unlock()
		return nil, fmt.Errorf("measurement assignment missing for %s", request.Options.RunID)
	}
	p.script.childStreams[node]++
	p.script.assignmentInput[node] += inputTokens
	first := p.script.childStreams[node] == 1
	if first {
		p.script.active++
		if p.script.active > p.script.maxActive {
			p.script.maxActive = p.script.active
		}
		p.script.entered++
		if p.script.entered == 2 {
			p.script.once.Do(func() { close(p.script.bothEntered) })
		}
	}
	p.script.mu.Unlock()
	if !first {
		return nil, fmt.Errorf("measurement child %q repeated its model request", node)
	}
	if err := waitStage78(ctx, p.script.bothEntered); err != nil {
		return nil, err
	}
	started := time.Now()
	time.Sleep(stage78MeasurementDelay)
	finished := time.Now()
	response := structuredChildResponse("Synthetic finding for " + node)
	outputTokens := stage78OutputTokenCount(ai.TextDelta{Text: response})
	p.script.mu.Lock()
	p.script.childStarts[node] = started
	p.script.childEnds[node] = finished
	p.script.active--
	p.script.outputTokens += outputTokens
	p.script.assignmentOutput[node] += outputTokens
	p.script.outputEvents = append(p.script.outputEvents, []ai.Event{ai.TextDelta{Text: response}})
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, ai.TextDelta{Text: response})
}

func (p stage78MeasurementProvider) rootStream(ctx context.Context, request providers.StreamRequest, turn int) (providers.EventStream, error) {
	if !p.script.planned {
		switch turn {
		case 0:
			return p.reply(ctx, request, toolCall("stage78-measure-local", "subagent_plan", `{"decision":"local","reason":"offline baseline completes two fixed findings sequentially"}`))
		case 1, 2:
			p.script.mu.Lock()
			p.script.localActive++
			if p.script.localActive > p.script.maxActive {
				p.script.maxActive = p.script.localActive
			}
			p.script.mu.Unlock()
			started := time.Now()
			time.Sleep(stage78MeasurementDelay)
			finished := time.Now()
			node := "a"
			if turn == 2 {
				node = "b"
			}
			p.script.mu.Lock()
			p.script.localStarts[node] = started
			p.script.localEnds[node] = finished
			p.script.localActive--
			p.script.localCompleted[node] = true
			p.script.mu.Unlock()
			return p.replyForAssignment(ctx, request, node, toolCall("stage78-local-"+node, "task_list", `{}`))
		default:
			return p.reply(ctx, request, ai.TextDelta{Text: "Local integration complete."})
		}
	}
	switch turn {
	case 0:
		return p.reply(ctx, request, toolCall("stage78-measure-plan", "subagent_plan", `{"decision":"delegate","reason":"two bounded independent findings can run together","nodes":[{"id":"a","objective":"Measure synthetic A","deliverable":"A fixture finding","owner":"child","read_scope":["docs"]},{"id":"b","objective":"Measure synthetic B","deliverable":"B fixture finding","owner":"child","read_scope":["internal"]}]}`))
	case 1:
		return p.reply(ctx, request, ai.TextDelta{Text: "The planned assignments are running."})
	case 2:
		return p.reply(ctx, request,
			toolCall("stage78-measure-review-a", "subagent_review", `{"node_id":"a","attempt":1,"decision":"accept","evidence":"synthetic A finding checked"}`),
			toolCall("stage78-measure-review-b", "subagent_review", `{"node_id":"b","attempt":1,"decision":"accept","evidence":"synthetic B finding checked"}`))
	default:
		return p.reply(ctx, request, ai.TextDelta{Text: "Planned integration complete."})
	}
}

func (p stage78MeasurementProvider) reply(ctx context.Context, request providers.StreamRequest, events ...ai.Event) (providers.EventStream, error) {
	outputTokens := stage78OutputTokenCount(events...)
	p.script.mu.Lock()
	p.script.outputTokens += outputTokens
	p.script.outputEvents = append(p.script.outputEvents, append([]ai.Event(nil), events...))
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, events...)
}

func (p stage78MeasurementProvider) replyForAssignment(ctx context.Context, request providers.StreamRequest, node string, events ...ai.Event) (providers.EventStream, error) {
	outputTokens := stage78OutputTokenCount(events...)
	p.script.mu.Lock()
	p.script.outputTokens += outputTokens
	p.script.assignmentOutput[node] += outputTokens
	p.script.outputEvents = append(p.script.outputEvents, append([]ai.Event(nil), events...))
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, events...)
}

func stage78OutputTokenCount(events ...ai.Event) int64 {
	message := ai.Message{Role: ai.RoleAssistant}
	var reported int64
	for _, event := range events {
		switch value := event.(type) {
		case ai.TextDelta:
			message.Content = append(message.Content, ai.ContentBlock{Type: ai.ContentText, Text: value.Text})
		case ai.ThinkingDelta:
			message.Content = append(message.Content, ai.ContentBlock{Type: ai.ContentThinking, Thinking: value.Thinking})
		case ai.ToolCallEvent:
			message.ToolCalls = append(message.ToolCalls, value.ToolCall)
		case ai.UsageEvent:
			reported += value.Usage.OutputTokens + value.Usage.ReasoningTokens
		}
	}
	if reported > 0 {
		return reported
	}
	return providers.EstimateTokens(ai.Context{Messages: []ai.Message{message}})
}

func stage78ObservedOutputTokens(batches [][]ai.Event) int64 {
	var total int64
	for _, batch := range batches {
		total += stage78OutputTokenCount(batch...)
	}
	return total
}

func runStage78Measurement(t *testing.T, ctx context.Context, planned bool) stage78Measurement {
	t.Helper()
	cfg := stage78Config(t)
	script := &stage78MeasurementScript{
		planned: planned, childStarts: map[string]time.Time{}, childEnds: map[string]time.Time{},
		childStreams: map[string]int{}, bothEntered: make(chan struct{}),
		localStarts: map[string]time.Time{}, localEnds: map[string]time.Time{},
		assignmentInput: map[string]int64{}, assignmentOutput: map[string]int64{}, localCompleted: map[string]bool{},
	}
	runtime, err := core.Open(ctx, cfg, core.Options{ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
		return stage78MeasurementProvider{FakeProvider: providertest.NewFakeProvider(), script: script}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	result, err := runtime.Service.Execute(ctx, execmod.Request{Prompt: "Compare two scripted independent findings and integrate them."}, nil)
	elapsed := time.Since(started)
	if err != nil || result.ExitCode != 0 {
		_ = runtime.Close(context.Background())
		t.Fatalf("planned=%t measurement result=%+v err=%v", planned, result, err)
	}
	inspection, err := runtime.Service.Inspect(ctx, result.ID)
	if err != nil {
		_ = runtime.Close(context.Background())
		t.Fatalf("inspect scripted runtime observations: %v", err)
	}
	if err := runtime.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	script.mu.Lock()
	defer script.mu.Unlock()
	starts := []time.Time{script.localStarts["a"], script.localStarts["b"]}
	ends := []time.Time{script.localEnds["a"], script.localEnds["b"]}
	if planned {
		starts = []time.Time{script.childStarts["a"], script.childStarts["b"]}
		ends = []time.Time{script.childEnds["a"], script.childEnds["b"]}
	}
	span, overlap := stage78SpanAndOverlap(starts, ends)
	wait := stage78ObservedWait(inspection.DelegationEvents)
	scenario := execmod.DelegationMeasurementScenario{Elapsed: elapsed, Wait: wait, InputTokens: script.inputTokens, OutputTokens: script.outputTokens}
	for _, node := range []string{"a", "b"} {
		start, end := script.localStarts[node], script.localEnds[node]
		if planned {
			start, end = script.childStarts[node], script.childEnds[node]
		}
		accepted := script.localCompleted[node] && result.ExitCode == 0
		attempt := uint64(1)
		if planned {
			for _, assignment := range inspection.Supervision.Assignments {
				if assignment.NodeID == node {
					accepted = assignment.State == "accepted"
					attempt = assignment.Attempt
					break
				}
			}
		}
		scenario.Assignments = append(scenario.Assignments, execmod.DelegationMeasurementInterval{
			NodeID: node, Attempt: attempt, Start: start.Sub(started), End: end.Sub(started),
			InputTokens: script.assignmentInput[node], OutputTokens: script.assignmentOutput[node], Accepted: accepted,
		})
	}
	return stage78Measurement{
		elapsed: elapsed, workSpan: span, overlap: overlap, calls: script.calls,
		inputTokens: script.inputTokens, outputTokens: script.outputTokens, maxConcurrent: script.maxActive,
		outputEvents: append([][]ai.Event(nil), script.outputEvents...), scenario: scenario,
	}
}

func stage78ObservedWait(events []execmod.DelegationLifecycleEvent) time.Duration {
	type waitIdentity struct {
		node, run string
		attempt   uint64
	}
	starts := map[waitIdentity]time.Time{}
	var total time.Duration
	for _, event := range events {
		identity := waitIdentity{node: event.NodeID, run: event.RunID, attempt: event.Attempt}
		if event.At == nil {
			continue
		}
		switch event.Type {
		case "wait_started":
			starts[identity] = *event.At
		case "wait_resolved":
			if start, ok := starts[identity]; ok && !event.At.Before(start) {
				total += event.At.Sub(start)
				delete(starts, identity)
			}
		}
	}
	return total
}

func stage78SpanAndOverlap(starts, ends []time.Time) (time.Duration, time.Duration) {
	if len(starts) == 0 || len(starts) != len(ends) {
		return 0, 0
	}
	first, last := starts[0], ends[0]
	for i := 1; i < len(starts); i++ {
		if starts[i].Before(first) {
			first = starts[i]
		}
		if ends[i].After(last) {
			last = ends[i]
		}
	}
	var overlap time.Duration
	if len(starts) == 2 {
		left, right := starts[0], ends[0]
		if starts[1].After(left) {
			left = starts[1]
		}
		if ends[1].Before(right) {
			right = ends[1]
		}
		if right.After(left) {
			overlap = right.Sub(left)
		}
	}
	return last.Sub(first), overlap
}
