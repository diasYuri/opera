package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

func TestBackstagePrioritizesAnOverBudgetLane(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	backstage := NewBackstage()
	defer func() {
		if err := backstage.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	block := make(chan struct{})
	started := make(chan string, 4)
	submit := func(name string, priority BackstagePriority, blocking bool) *BackstageHandle {
		return backstage.SubmitObservation(ctx, backstageKey{session: name}, name, BackstageObserve, priority, name, func(ctx context.Context) error {
			started <- name
			if blocking {
				select {
				case <-block:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}
	submit("first", PriorityBackground, true)
	submit("second", PriorityBackground, true)
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("workers did not start")
		}
	}
	optional := submit("optional", PriorityBackground, false)
	urgent := submit("urgent", PriorityBackground, false)
	if duplicate := submit("urgent", PriorityUrgent, false); duplicate != urgent {
		t.Fatal("over-budget request should promote the queued work in its lane")
	}
	block <- struct{}{}
	select {
	case name := <-started:
		if name != "urgent" {
			t.Fatalf("started %q before urgent work", name)
		}
	case <-ctx.Done():
		t.Fatal("no queued work started")
	}
	if err := optional.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	close(block)
}

func TestBackstageCoalescesCompletedCheckpointObservations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	backstage := NewBackstage()
	defer func() {
		if err := backstage.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	key := backstageKey{session: "conversation"}
	block := make(chan struct{})
	started := make(chan struct{})
	backstage.SubmitObservation(ctx, key, "run", BackstageObserve, PriorityBackground, "obs-1", func(ctx context.Context) error {
		close(started)
		select {
		case <-block:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	<-started
	obsolete := backstage.SubmitObservation(ctx, key, "old", BackstageSettled, PriorityBackground, "settled-1", func(context.Context) error {
		return errors.New("obsolete checkpoint ran")
	})
	latest := backstage.SubmitObservation(ctx, key, "new", BackstageSettled, PriorityBackground, "settled-2", func(context.Context) error {
		return nil
	})
	if err := obsolete.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected coalesced observation to be canceled: %v", err)
	}
	close(block)
	if err := latest.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackstageRoutesCompactionFailureToChat(t *testing.T) {
	b := NewBackstage()
	defer func() {
		if err := b.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	warnings := make(chan ContextWarning, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	failure := errors.New("private provider details")
	handle := b.SubmitObservation(WithContextWarnings(ctx, warnings), backstageKey{session: "s"}, "run", BackstageSettled, PriorityBackground, "settled-fail",
		func(context.Context) error { return failure })
	if err := handle.Wait(ctx); !errors.Is(err, failure) {
		t.Fatalf("task error = %v", err)
	}
	select {
	case got := <-warnings:
		if got != (ContextWarning{Message: "automatic context compaction failed", Key: "run_id", ID: "run"}) {
			t.Fatalf("unexpected warning: %+v", got)
		}
	default:
		t.Fatal("missing chat warning")
	}

	// Commands and reads propagate exact errors directly to their caller without
	// emitting automatic-compaction-failed warnings.
	cmdErr := errors.New("manual compact error")
	cmdHandle, err := b.SubmitCommand(WithContextWarnings(ctx, warnings), backstageKey{session: "s"}, "run", BackstageCommand, PriorityCommand,
		func(context.Context) error { return cmdErr })
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdHandle.Wait(ctx); !errors.Is(err, cmdErr) {
		t.Fatalf("command error = %v, want %v", err, cmdErr)
	}
	select {
	case unexpected := <-warnings:
		t.Fatalf("unexpected warning for explicit command: %+v", unexpected)
	default:
	}
}

func TestBackstageNeverDropsReadsOrCommandsUnderObservationFlood(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageWorkers(2), WithBackstageQueueLimit(16))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	// Occupy both workers on two distinct lanes.
	release := make(chan struct{})
	workersBusy := make(chan struct{}, 2)
	for _, s := range []string{"busy-1", "busy-2"} {
		b.SubmitObservation(ctx, backstageKey{session: s}, s, BackstageObserve, PriorityBackground, s, func(ctx context.Context) error {
			workersBusy <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	<-workersBusy
	<-workersBusy

	// Enqueue reads and commands while both workers are busy and flood observations
	// on the same and different lanes.
	var readsDone, cmdsDone atomic.Int32
	var handles []*BackstageHandle
	for i := range 6 {
		key := backstageKey{session: fmt.Sprintf("sess-%d", i%3)}
		kind := BackstageRead
		priority := PriorityUrgent
		if i%2 == 1 {
			kind = BackstageCommand
			priority = PriorityCommand
		}
		h, err := b.SubmitCommand(ctx, key, fmt.Sprintf("cmd-%d", i), kind, priority, func(context.Context) error {
			if kind == BackstageRead {
				readsDone.Add(1)
			} else {
				cmdsDone.Add(1)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("SubmitCommand(%d) failed: %v", i, err)
		}
		handles = append(handles, h)
	}

	// Flood 200 replaceable observations across the same lanes while workers are still busy.
	for i := range 200 {
		key := backstageKey{session: fmt.Sprintf("sess-%d", i%3)}
		b.SubmitObservation(ctx, key, fmt.Sprintf("obs-%d", i), BackstageObserve, PriorityBackground, fmt.Sprintf("rev-%d", i), func(context.Context) error {
			return nil
		})
		b.SubmitObservation(ctx, key, "", BackstageMaterialize, PriorityBackground, "", func(context.Context) error {
			return nil
		})
	}

	close(release)
	for i, h := range handles {
		if err := h.Wait(ctx); err != nil {
			t.Fatalf("command/read handle %d failed: %v", i, err)
		}
	}
	if readsDone.Load() != 3 || cmdsDone.Load() != 3 {
		t.Fatalf("expected 3 reads and 3 commands executed, got reads=%d cmds=%d", readsDone.Load(), cmdsDone.Load())
	}
}

func TestBackstageBoundedCommandQueueBackpressure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageWorkers(1), WithBackstageQueueLimit(2))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	release := make(chan struct{})
	started := make(chan struct{})
	b.SubmitObservation(ctx, backstageKey{session: "blocker"}, "r0", BackstageObserve, PriorityBackground, "r0", func(ctx context.Context) error {
		close(started)
		<-release
		return nil
	})
	<-started

	c1, err := b.SubmitCommand(ctx, backstageKey{session: "s1"}, "r1", BackstageCommand, PriorityCommand, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	c2Ctx, c2Cancel := context.WithCancel(ctx)
	c2, err := b.SubmitCommand(c2Ctx, backstageKey{session: "s2"}, "r2", BackstageRead, PriorityUrgent, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	// Third queued command must hit bounded queue backpressure.
	if _, err := b.SubmitCommand(ctx, backstageKey{session: "s3"}, "r3", BackstageCommand, PriorityCommand, func(context.Context) error { return nil }); !errors.Is(err, ErrBackstageQueueFull) {
		t.Fatalf("expected ErrBackstageQueueFull, got %v", err)
	}
	// Canceling c2 frees its queue slot on the next submission.
	c2Cancel()
	if err := c2.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled c2, got %v", err)
	}
	c3, err := b.SubmitCommand(ctx, backstageKey{session: "s3"}, "r3", BackstageCommand, PriorityCommand, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("expected slot freed after canceled command, got %v", err)
	}
	close(release)
	if err := c1.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c3.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackstagePriorityOrderingAndLaneFairness(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Single worker makes exact scheduling order deterministic.
	b := NewBackstage(WithBackstageWorkers(1))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	gate := make(chan struct{})
	started := make(chan struct{})
	b.SubmitObservation(ctx, backstageKey{session: "gate"}, "gate", BackstageObserve, PriorityBackground, "gate", func(ctx context.Context) error {
		close(started)
		<-gate
		return nil
	})
	<-started

	var mu sync.Mutex
	var order []string
	record := func(label string) func(context.Context) error {
		return func(context.Context) error {
			mu.Lock()
			order = append(order, label)
			mu.Unlock()
			return nil
		}
	}

	// Queue background, command, and urgent jobs across lanes.
	bgHandle := b.SubmitObservation(ctx, backstageKey{session: "bg"}, "bg", BackstageObserve, PriorityBackground, "bg", record("bg"))
	cmdA1, err := b.SubmitCommand(ctx, backstageKey{session: "noisy"}, "a1", BackstageCommand, PriorityCommand, record("noisy-1"))
	if err != nil {
		t.Fatal(err)
	}
	cmdA2, err := b.SubmitCommand(ctx, backstageKey{session: "noisy"}, "a2", BackstageCommand, PriorityCommand, record("noisy-2"))
	if err != nil {
		t.Fatal(err)
	}
	cmdB1, err := b.SubmitCommand(ctx, backstageKey{session: "quiet"}, "b1", BackstageCommand, PriorityCommand, record("quiet-1"))
	if err != nil {
		t.Fatal(err)
	}
	urgentRead, err := b.SubmitCommand(ctx, backstageKey{session: "reader"}, "u1", BackstageRead, PriorityUrgent, record("urgent-read"))
	if err != nil {
		t.Fatal(err)
	}

	close(gate)
	for _, h := range []*BackstageHandle{urgentRead, cmdA1, cmdA2, cmdB1, bgHandle} {
		if err := h.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Expected strict order:
	// 1. urgent-read (PriorityUrgent)
	// 2. noisy-1 (PriorityCommand, first in round-robin)
	// 3. quiet-1 (PriorityCommand, rotated ahead of noisy-2 for fairness!)
	// 4. noisy-2 (PriorityCommand, second turn for noisy lane)
	// 5. bg (PriorityBackground)
	want := []string{"urgent-read", "noisy-1", "quiet-1", "noisy-2", "bg"}
	if !slices.Equal(order, want) {
		t.Fatalf("execution order = %v, want %v", order, want)
	}
}

func TestBackstageObservationDeduplication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageWorkers(1))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	key := backstageKey{session: "dedup"}
	var runs atomic.Int32
	gate := make(chan struct{})
	entered := make(chan struct{})
	h1 := b.SubmitObservation(ctx, key, "r1", BackstageObserve, PriorityBackground, "rev-1", func(context.Context) error {
		runs.Add(1)
		close(entered)
		<-gate
		return nil
	})
	<-entered

	// Identical dedupKey while running returns the same handle and does not re-run.
	h2 := b.SubmitObservation(ctx, key, "r1", BackstageObserve, PriorityUrgent, "rev-1", func(context.Context) error {
		runs.Add(1)
		return nil
	})
	if h2 != h1 {
		t.Fatal("expected duplicate running dedupKey to return the active handle")
	}
	close(gate)
	if err := h1.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	// Identical dedupKey after successful completion returns resolved handle without re-running.
	h3 := b.SubmitObservation(ctx, key, "r1", BackstageObserve, PriorityBackground, "rev-1", func(context.Context) error {
		runs.Add(1)
		return nil
	})
	if err := h3.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Fatalf("expected 1 execution for deduplicated rev-1, got %d", runs.Load())
	}

	// Failed observation is NOT cached as completed and can be retried.
	failErr := errors.New("transient error")
	hFail := b.SubmitObservation(ctx, key, "r2", BackstageObserve, PriorityBackground, "rev-2", func(context.Context) error {
		runs.Add(1)
		return failErr
	})
	if err := hFail.Wait(ctx); !errors.Is(err, failErr) {
		t.Fatalf("expected failErr, got %v", err)
	}
	hRetry := b.SubmitObservation(ctx, key, "r2", BackstageObserve, PriorityBackground, "rev-2", func(context.Context) error {
		runs.Add(1)
		return nil
	})
	if err := hRetry.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 3 {
		t.Fatalf("expected retry after failure (3 total runs), got %d", runs.Load())
	}
}

func TestBackstageCancellationAndDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. CancelRun cancels both running and queued jobs for that run without
	// disturbing another run on the same lane.
	b := NewBackstage(WithBackstageWorkers(2))
	key := backstageKey{session: "cancel-lane"}
	started := make(chan struct{})
	run1Obs := b.SubmitObservation(ctx, key, "run-1", BackstageObserve, PriorityBackground, "r1", func(jobCtx context.Context) error {
		close(started)
		<-jobCtx.Done()
		return jobCtx.Err()
	})
	<-started
	run1Cmd, err := b.SubmitCommand(ctx, key, "run-1", BackstageCommand, PriorityCommand, func(context.Context) error {
		return errors.New("canceled queued command should not run")
	})
	if err != nil {
		t.Fatal(err)
	}
	var run2Ran atomic.Bool
	run2Cmd, err := b.SubmitCommand(ctx, key, "run-2", BackstageCommand, PriorityCommand, func(context.Context) error {
		run2Ran.Store(true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b.CancelRun("run-1")
	if err := run1Obs.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run1Obs err = %v, want context.Canceled", err)
	}
	if err := run1Cmd.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run1Cmd err = %v, want context.Canceled", err)
	}
	if err := run2Cmd.Wait(ctx); err != nil {
		t.Fatalf("run2Cmd err = %v, want nil", err)
	}
	if !run2Ran.Load() {
		t.Fatal("run-2 command did not run after run-1 cancellation")
	}

	// 2. Close stops admission immediately, cancels active work, drains workers,
	// and is idempotent.
	stuckStarted := make(chan struct{})
	stuckRelease := make(chan struct{})
	b.SubmitObservation(ctx, backstageKey{session: "drain"}, "r3", BackstageObserve, PriorityBackground, "r3", func(jobCtx context.Context) error {
		close(stuckStarted)
		<-jobCtx.Done()
		<-stuckRelease
		return jobCtx.Err()
	})
	<-stuckStarted

	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer shortCancel()
	if err := b.Close(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded while worker blocked, got %v", err)
	}
	// Admission must already be stopped after Close began.
	if h := b.SubmitObservation(ctx, backstageKey{session: "post"}, "r4", BackstageObserve, PriorityBackground, "r4", func(context.Context) error { return nil }); h != nil {
		t.Fatal("SubmitObservation admitted work after Close")
	}
	if _, err := b.SubmitCommand(ctx, backstageKey{session: "post"}, "r4", BackstageCommand, PriorityCommand, func(context.Context) error { return nil }); !errors.Is(err, ErrBackstageClosed) {
		t.Fatalf("SubmitCommand after Close err = %v, want ErrBackstageClosed", err)
	}
	close(stuckRelease)
	if err := b.Close(ctx); err != nil {
		t.Fatalf("second Close after worker release failed: %v", err)
	}
	if err := b.Close(ctx); err != nil {
		t.Fatalf("third idempotent Close failed: %v", err)
	}
	if stats := b.Stats(); stats.RunningWorkers != 0 || stats.ActiveLanes != 0 || !stats.Closed {
		t.Fatalf("unexpected post-close stats: %+v", stats)
	}
}

func TestBackstageJobTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageJobTimeout(30 * time.Millisecond))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	h, err := b.SubmitCommand(ctx, backstageKey{session: "slow"}, "run", BackstageCommand, PriorityCommand, func(jobCtx context.Context) error {
		<-jobCtx.Done()
		return jobCtx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from job timeout, got %v", err)
	}
}

func TestBackstageRejectsRecursiveLaneWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageWorkers(2))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	key := backstageKey{session: "recursive"}
	// 1. Recursive SubmitCommand on own lane fails fast.
	h1, err := b.SubmitCommand(ctx, key, "r1", BackstageCommand, PriorityCommand, func(workerCtx context.Context) error {
		_, err := b.SubmitCommand(workerCtx, key, "r1", BackstageCommand, PriorityCommand, func(context.Context) error {
			return nil
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Wait(ctx); !errors.Is(err, ErrBackstageRecursiveWait) {
		t.Fatalf("recursive SubmitCommand err = %v, want ErrBackstageRecursiveWait", err)
	}

	// 2. Recursive Handle.Wait on own lane fails fast.
	h2, err := b.SubmitCommand(ctx, key, "r2", BackstageCommand, PriorityCommand, func(workerCtx context.Context) error {
		obs := b.SubmitObservation(workerCtx, key, "r2", BackstageMaterialize, PriorityBackground, "", func(context.Context) error {
			return nil
		})
		return obs.Wait(workerCtx)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.Wait(ctx); !errors.Is(err, ErrBackstageRecursiveWait) {
		t.Fatalf("recursive Handle.Wait err = %v, want ErrBackstageRecursiveWait", err)
	}
}

func TestBackstageContextObservationIsImmutable(t *testing.T) {
	headers := map[string]string{"X-Test": "orig"}
	input := []ai.InputKind{ai.InputText}
	msgs := []ai.Message{{
		ID:   "m1",
		Role: ai.RoleAssistant,
		Content: []ai.ContentBlock{{
			Type:      ai.ContentImage,
			ImageData: []byte{1, 2, 3},
			Details:   json.RawMessage(`{"k":"v1"}`),
		}},
		ToolCalls: []ai.ToolCall{{
			ID:        "tc1",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"path":"a.go"}`),
		}},
		ToolResult: &ai.ToolResult{
			ToolCallID: "tc1",
			Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: "ok"}},
			Logs:       []ai.LogEntry{{Message: "log", Details: json.RawMessage(`{"n":1}`)}},
		},
		Details: json.RawMessage(`{"origin":"orig"}`),
		Error:   &ai.ProviderError{Code: "E1", Message: "err"},
	}}
	toolSpecs := []ai.Tool{{
		Name:        "read_file",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}

	obs := NewContextObservation(ContextObservation{
		RunID:             "run-1",
		SessionID:         "sess-1",
		Model:             ai.Model{ID: "m", Input: input, Headers: headers, Metadata: json.RawMessage(`{"m":1}`)},
		Tools:             toolSpecs,
		DurableTranscript: msgs,
	})
	if obs.CapturedAt.IsZero() {
		t.Fatal("expected CapturedAt to be populated")
	}

	// Mutate every original slice, map, and pointer.
	headers["X-Test"] = "mutated"
	input[0] = ai.InputImage
	msgs[0].Content[0].ImageData[0] = 99
	msgs[0].Content[0].Details[0] = 'X'
	msgs[0].ToolCalls[0].Arguments[0] = 'X'
	msgs[0].ToolResult.Content[0].Text = "mutated"
	msgs[0].ToolResult.Logs[0].Details[0] = 'X'
	msgs[0].Details[0] = 'X'
	msgs[0].Error.Message = "mutated"
	toolSpecs[0].InputSchema[0] = 'X'

	if obs.Model.Headers["X-Test"] != "orig" || obs.Model.Input[0] != ai.InputText {
		t.Fatalf("model aliased caller memory: %+v", obs.Model)
	}
	if obs.DurableTranscript[0].Content[0].ImageData[0] != 1 ||
		string(obs.DurableTranscript[0].Content[0].Details) != `{"k":"v1"}` ||
		string(obs.DurableTranscript[0].ToolCalls[0].Arguments) != `{"path":"a.go"}` ||
		obs.DurableTranscript[0].ToolResult.Content[0].Text != "ok" ||
		string(obs.DurableTranscript[0].ToolResult.Logs[0].Details) != `{"n":1}` ||
		string(obs.DurableTranscript[0].Details) != `{"origin":"orig"}` ||
		obs.DurableTranscript[0].Error.Message != "err" ||
		string(obs.Tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatal("ContextObservation aliased caller slices or pointers")
	}
}

func TestBackstageChatResponsivenessAndAsyncNoteMaterialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Background observation submission returns immediately even when both
	// workers are occupied.
	b := NewBackstage(WithBackstageWorkers(2))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	block := make(chan struct{})
	busy := make(chan struct{}, 2)
	for _, s := range []string{"w1", "w2"} {
		b.SubmitObservation(ctx, backstageKey{session: s}, s, BackstageObserve, PriorityBackground, s, func(jobCtx context.Context) error {
			busy <- struct{}{}
			select {
			case <-block:
				return nil
			case <-jobCtx.Done():
				return jobCtx.Err()
			}
		})
	}
	<-busy
	<-busy

	start := time.Now()
	b.SubmitObservation(ctx, backstageKey{session: "chat"}, "r-chat", BackstageObserve, PriorityBackground, "rev-chat", func(context.Context) error {
		return nil
	})
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("background observation submission blocked chat path for %v", elapsed)
	}
	close(block)

	// 2. session_context_note commits durably to SessionMemory BEFORE returning
	// and materializes context.md asynchronously without blocking the tool handler.
	store := newMemoryCASStore()
	mirrorStarted := make(chan struct{}, 1)
	mirrorRelease := make(chan struct{})
	mirrorDone := make(chan string, 1)
	mirror := &blockingMirrorFile{
		started: mirrorStarted,
		release: mirrorRelease,
		done:    mirrorDone,
	}
	execStore := &stubMetadataStore{
		meta: map[string]Metadata{
			"run:run-note": {SessionID: "sess-note", Workspace: "/ws"},
		},
	}
	svc := &Service{
		Workspace:     "/ws",
		Store:         execStore,
		Backstage:     b,
		SessionMemory: &summarizer.Memory{Store: store, File: mirror},
	}
	reg := tools.NewRegistry()
	if err := svc.RegisterContextTools(reg); err != nil {
		t.Fatal(err)
	}
	resp, err := reg.Handle(ctx, tools.ToolRequest{
		RunID:     "run-note",
		Name:      SessionContextNote,
		Arguments: json.RawMessage(`{"note":"keep migrations backward-compatible"}`),
	})
	if err != nil {
		t.Fatalf("session_context_note failed: %v", err)
	}
	if len(resp.Content) == 0 || resp.Content[0].Text != "Session context note saved." {
		t.Fatalf("unexpected note tool response: %+v", resp)
	}
	// Durable SessionMemory record MUST already contain the note before returning!
	mem, err := svc.SessionMemory.Read(ctx, "sess-note")
	if err != nil || mem.Markdown == "" {
		t.Fatalf("durable note not persisted before tool return: %+v %v", mem, err)
	}
	// Mirror write runs asynchronously in Backstage.
	select {
	case <-mirrorStarted:
	case <-ctx.Done():
		t.Fatal("async BackstageMaterialize never started")
	}
	close(mirrorRelease)
	select {
	case written := <-mirrorDone:
		if written != mem.Markdown {
			t.Fatalf("mirror wrote %q, want %q", written, mem.Markdown)
		}
	case <-ctx.Done():
		t.Fatal("async BackstageMaterialize never completed")
	}
}

func TestBackstageBudgetReservationBeforeOptionalWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Backstage budget check defers PriorityBackground observations without
	// emitting a failure warning, while still running PriorityUrgent and commands.
	var allowOptional atomic.Bool
	warnings := make(chan ContextWarning, 2)
	b := NewBackstage(WithBackstageBudgetCheck(func(_ context.Context, _ string, _ BackstagePriority) bool {
		return allowOptional.Load()
	}))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	var optionalRan atomic.Bool
	hOpt := b.SubmitObservation(WithContextWarnings(ctx, warnings), backstageKey{session: "budget"}, "r1", BackstageObserve, PriorityBackground, "opt-1", func(context.Context) error {
		optionalRan.Store(true)
		return nil
	})
	if err := hOpt.Wait(ctx); !errors.Is(err, ErrBackstageBudgetDeferred) {
		t.Fatalf("optional obs err = %v, want ErrBackstageBudgetDeferred", err)
	}
	if optionalRan.Load() {
		t.Fatal("optional observation ran despite exhausted budget headroom")
	}
	select {
	case w := <-warnings:
		t.Fatalf("unexpected warning when optional work was deferred for budget: %+v", w)
	default:
	}

	var urgentRan atomic.Bool
	hUrgent := b.SubmitObservation(ctx, backstageKey{session: "budget"}, "r1", BackstageObserve, PriorityUrgent, "urg-1", func(context.Context) error {
		urgentRan.Store(true)
		return nil
	})
	if err := hUrgent.Wait(ctx); err != nil || !urgentRan.Load() {
		t.Fatalf("urgent observation failed: ran=%v err=%v", urgentRan.Load(), err)
	}

	// 2. Service.canRunOptionalBackground protects foreground headroom in Work.MaxBudget.
	recStore := newMemoryCASStore()
	work := NewWork(recStore, 2, 2)
	work.MaxBudget = 5000
	svc := &Service{Work: work}
	if err := work.Charge(ctx, "run-budget", 3000); err != nil {
		t.Fatal(err)
	}
	// Remaining = 2000; foregroundReserve(1500) + optionalEstimate(1000) = 2500 > 2000 -> false.
	if svc.canRunOptionalBackground(ctx, "run-budget", 1500, 1000) {
		t.Fatal("expected optional background work to be deferred when remaining budget lacks foreground headroom")
	}
	// Remaining = 2000; foregroundReserve(1000) + optionalEstimate(800) = 1800 <= 2000 -> true.
	if !svc.canRunOptionalBackground(ctx, "run-budget", 1000, 800) {
		t.Fatal("expected optional background work to proceed when headroom is sufficient")
	}
}

func TestBackstageOfflineInspectionStartsZeroWorkers(t *testing.T) {
	// A freshly constructed Backstage starts zero idle goroutines.
	b := NewBackstage()
	if stats := b.Stats(); stats.RunningWorkers != 0 || stats.ActiveLanes != 0 {
		t.Fatalf("idle Backstage started workers: %+v", stats)
	}
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Passive offline inspection service has Backstage == nil and CheckpointUsage
	// stays completely passive (read-only, zero workers, Estimated: true).
	store := newMemoryCASStore()
	svc := &Service{
		Workspace:     "/ws",
		SessionMemory: &summarizer.Memory{Store: store},
		ModelInfo:     ai.Model{ID: "test-model", ContextWindow: 64_000, MaxTokens: 4096},
	}
	usage := svc.CheckpointUsage(context.Background(), "run-1", Metadata{SessionID: "sess-1", Workspace: "/ws"}, []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello world"}}},
	})
	if !usage.Estimated || usage.InputTokens <= 0 || usage.CounterVersion == "" || usage.OperationalContextTokens != 64_000 {
		t.Fatalf("unexpected passive CheckpointUsage: %+v", usage)
	}
	if svc.Backstage != nil {
		t.Fatal("passive inspection service must not initialize Backstage")
	}
}

func TestBackstagePerLaneSerializationUnderConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := NewBackstage(WithBackstageWorkers(2), WithBackstageQueueLimit(128))
	defer func() {
		if err := b.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}()

	var (
		globalActive atomic.Int32
		maxGlobal    atomic.Int32
		laneMu       sync.Mutex
		laneActive   = make(map[string]int)
		laneOverlap  atomic.Bool
	)
	work := func(session string) func(context.Context) error {
		return func(context.Context) error {
			g := globalActive.Add(1)
			for {
				cur := maxGlobal.Load()
				if g <= cur || maxGlobal.CompareAndSwap(cur, g) {
					break
				}
			}
			laneMu.Lock()
			laneActive[session]++
			if laneActive[session] > 1 {
				laneOverlap.Store(true)
			}
			laneMu.Unlock()

			time.Sleep(time.Millisecond)

			laneMu.Lock()
			laneActive[session]--
			laneMu.Unlock()
			globalActive.Add(-1)
			return nil
		}
	}

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			session := fmt.Sprintf("lane-%d", id%3)
			key := backstageKey{session: session}
			for i := range 10 {
				b.SubmitObservation(ctx, key, fmt.Sprintf("r-%d-%d", id, i), BackstageObserve, PriorityBackground, fmt.Sprintf("k-%d-%d", id, i), work(session))
				if h, err := b.SubmitCommand(ctx, key, fmt.Sprintf("c-%d-%d", id, i), BackstageCommand, PriorityCommand, work(session)); err == nil {
					_ = h.Wait(ctx)
				}
			}
		}(g)
	}
	wg.Wait()
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if laneOverlap.Load() {
		t.Fatal("detected concurrent execution within the same lane")
	}
	if maxGlobal.Load() > 2 {
		t.Fatalf("exceeded max worker pool size 2: observed %d", maxGlobal.Load())
	}
}

// --- Test doubles for session_context / budget tests ---

type memoryCASStore struct {
	mu      sync.Mutex
	buckets map[string]map[string]records.Document
}

func newMemoryCASStore() *memoryCASStore {
	return &memoryCASStore{buckets: make(map[string]map[string]records.Document)}
}

func (s *memoryCASStore) Get(_ context.Context, bucket, key string) (records.Document, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.buckets[bucket][key]
	if !ok {
		return records.Document{}, sql.ErrNoRows
	}
	return doc, nil
}

func (s *memoryCASStore) Put(_ context.Context, bucket, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets[bucket] == nil {
		s.buckets[bucket] = make(map[string]records.Document)
	}
	doc := s.buckets[bucket][key]
	doc.Key = key
	doc.Version++
	doc.Data = raw
	s.buckets[bucket][key] = doc
	return nil
}

func (s *memoryCASStore) CAS(_ context.Context, bucket, key string, expected uint64, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets[bucket] == nil {
		s.buckets[bucket] = make(map[string]records.Document)
	}
	doc := s.buckets[bucket][key]
	if doc.Version != expected {
		return records.ErrConflict
	}
	doc.Key = key
	doc.Version++
	doc.Data = raw
	s.buckets[bucket][key] = doc
	return nil
}

func (s *memoryCASStore) List(_ context.Context, bucket string) ([]records.Document, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []records.Document
	for _, doc := range s.buckets[bucket] {
		out = append(out, doc)
	}
	return out, nil
}

func (s *memoryCASStore) Delete(_ context.Context, bucket, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.buckets[bucket], key)
	return nil
}

type blockingMirrorFile struct {
	started chan struct{}
	release chan struct{}
	done    chan string
}

func (f *blockingMirrorFile) WriteContext(ctx context.Context, _ string, markdown string) error {
	select {
	case f.started <- struct{}{}:
	default:
	}
	select {
	case <-f.release:
		select {
		case f.done <- markdown:
		default:
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type stubMetadataStore struct {
	ExecutionStore
	meta map[string]Metadata
}

func (s *stubMetadataStore) GetMetadata(_ context.Context, key string) (json.RawMessage, error) {
	m, ok := s.meta[key]
	if !ok {
		return nil, sql.ErrNoRows
	}
	raw, err := json.Marshal(m)
	return json.RawMessage(raw), err
}
