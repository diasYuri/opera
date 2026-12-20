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
	t.Logf("offline synthetic comparison (same A/B fixture, %s provider delay per assignment): local elapsed=%s calls=%d input_token_estimate=%d synthetic_output_tokens=%d total_token_estimate=%d assignment_span=%s overlap=0; planned elapsed=%s calls=%d input_token_estimate=%d synthetic_output_tokens=%d total_token_estimate=%d assignment_span=%s overlap=%s max_concurrent=%d",
		stage78MeasurementDelay, local.elapsed.Round(time.Millisecond), local.calls, local.inputTokens,
		local.outputTokens, local.inputTokens+local.outputTokens, local.workSpan.Round(time.Millisecond),
		planned.elapsed.Round(time.Millisecond), planned.calls, planned.inputTokens,
		planned.outputTokens, planned.inputTokens+planned.outputTokens, planned.workSpan.Round(time.Millisecond),
		planned.overlap.Round(time.Millisecond), planned.maxConcurrent)
}

type stage78Measurement struct {
	elapsed       time.Duration
	workSpan      time.Duration
	overlap       time.Duration
	calls         int
	inputTokens   int64
	outputTokens  int64
	maxConcurrent int
}

type stage78MeasurementScript struct {
	mu           sync.Mutex
	planned      bool
	rootID       string
	rootTurn     int
	childStarts  map[string]time.Time
	childEnds    map[string]time.Time
	childStreams map[string]int
	active       int
	maxActive    int
	entered      int
	bothEntered  chan struct{}
	once         sync.Once
	localStarts  []time.Time
	localEnds    []time.Time
	localActive  int
	calls        int
	inputTokens  int64
	outputTokens int64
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
	p.script.inputTokens += providers.EstimateTokens(request.Context)
	if request.Options.RunID == p.script.rootID {
		turn := p.script.rootTurn
		p.script.rootTurn++
		p.script.mu.Unlock()
		return p.rootStream(ctx, request, turn)
	}
	node := stage78Assignment(request)
	if node == "" {
		p.script.mu.Unlock()
		return nil, fmt.Errorf("measurement assignment missing for %s", request.Options.RunID)
	}
	p.script.childStreams[node]++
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
	p.script.mu.Lock()
	p.script.childStarts[node] = started
	p.script.childEnds[node] = finished
	p.script.active--
	p.script.outputTokens += 16
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, ai.TextDelta{Text: structuredChildResponse("Synthetic finding for " + node)})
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
			p.script.mu.Lock()
			p.script.localStarts = append(p.script.localStarts, started)
			p.script.localEnds = append(p.script.localEnds, finished)
			p.script.localActive--
			p.script.mu.Unlock()
			node := "a"
			if turn == 2 {
				node = "b"
			}
			return p.reply(ctx, request, toolCall("stage78-local-"+node, "task_list", `{}`))
		default:
			return p.reply(ctx, request, ai.TextDelta{Text: "Local integration complete."})
		}
	}
	switch turn {
	case 0:
		return p.reply(ctx, request, toolCall("stage78-measure-plan", "subagent_plan", `{"decision":"delegate","reason":"two bounded independent findings can run together","nodes":[{"id":"a","objective":"Measure synthetic A","deliverable":"A fixture finding","owner":"child","read_scope":["docs"]},{"id":"b","objective":"Measure synthetic B","deliverable":"B fixture finding","owner":"child","read_scope":["internal"]}]}`))
	case 1, 2:
		plan, err := scriptPlan(request)
		if err != nil {
			return nil, err
		}
		node := "a"
		if turn == 2 {
			node = "b"
		}
		return p.reply(ctx, request, toolCall("stage78-measure-wait-"+node, "subagent_wait", mustJSON(map[string]string{"id": childID(plan, node)})))
	case 3:
		return p.reply(ctx, request,
			toolCall("stage78-measure-review-a", "subagent_review", `{"node_id":"a","attempt":1,"decision":"accept","evidence":"synthetic A finding checked"}`),
			toolCall("stage78-measure-review-b", "subagent_review", `{"node_id":"b","attempt":1,"decision":"accept","evidence":"synthetic B finding checked"}`))
	default:
		return p.reply(ctx, request, ai.TextDelta{Text: "Planned integration complete."})
	}
}

func (p stage78MeasurementProvider) reply(ctx context.Context, request providers.StreamRequest, events ...ai.Event) (providers.EventStream, error) {
	p.script.mu.Lock()
	p.script.outputTokens += 16
	p.script.mu.Unlock()
	return fakeEvents(ctx, request, events...)
}

func runStage78Measurement(t *testing.T, ctx context.Context, planned bool) stage78Measurement {
	t.Helper()
	cfg := stage78Config(t)
	script := &stage78MeasurementScript{
		planned: planned, childStarts: map[string]time.Time{}, childEnds: map[string]time.Time{},
		childStreams: map[string]int{}, bothEntered: make(chan struct{}),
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
	if err := runtime.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	script.mu.Lock()
	defer script.mu.Unlock()
	starts, ends := script.localStarts, script.localEnds
	if planned {
		starts = []time.Time{script.childStarts["a"], script.childStarts["b"]}
		ends = []time.Time{script.childEnds["a"], script.childEnds["b"]}
	}
	span, overlap := stage78SpanAndOverlap(starts, ends)
	return stage78Measurement{
		elapsed: elapsed, workSpan: span, overlap: overlap, calls: script.calls,
		inputTokens: script.inputTokens, outputTokens: script.outputTokens, maxConcurrent: script.maxActive,
	}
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
