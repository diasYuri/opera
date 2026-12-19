package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/ai"
)

const (
	defaultBackstageWorkers        = 2
	defaultBackstageQueueLimit     = 64
	maxBackstageCompletedDedupKeys = 512
)

var (
	// ErrBackstageClosed is returned when a command or read is submitted after
	// Backstage has begun closing.
	ErrBackstageClosed = errors.New("backstage scheduler is closed")
	// ErrBackstageQueueFull is returned when the bounded command/read queue is
	// exhausted, applying explicit backpressure instead of dropping work.
	ErrBackstageQueueFull = errors.New("backstage command queue limit reached")
	// ErrBackstageRecursiveWait is returned when a Backstage worker attempts to
	// submit or wait on another job on its own serialized lane.
	ErrBackstageRecursiveWait = errors.New("backstage worker cannot wait recursively on its own lane")
	// ErrBackstageInvalidKind is returned when a job kind does not match the
	// submission method (observation vs command/read) or the work func is nil.
	ErrBackstageInvalidKind = errors.New("invalid backstage job kind for submission")
	// ErrBackstageBudgetDeferred indicates optional background work was skipped
	// because foreground token headroom had priority in the shared budget.
	ErrBackstageBudgetDeferred = errors.New("backstage optional work deferred for foreground budget")
)

// ContextWarning preserves legacy fields and adds structured diagnostics for
// incompatible context windows, mirror failures, and backstage alerts across
// chat, accessible mode, CLI, and JSONL output.
type ContextWarning struct {
	Message        string `json:"message"`
	Key            string `json:"key,omitempty"`
	ID             string `json:"id,omitempty"`
	Code           string `json:"code,omitempty"`
	TargetTokens   int64  `json:"target_tokens,omitempty"`
	RetainedTokens int64  `json:"retained_tokens,omitempty"`
	InputLimit     int64  `json:"input_limit,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Action         string `json:"action,omitempty"`
	Estimated      bool   `json:"estimated,omitempty"`
}

type contextWarningsKey struct{}

// WithContextWarnings routes session diagnostics to the interactive owner.
// The channel must stay open for jobs that outlive their originating run.
func WithContextWarnings(ctx context.Context, warnings chan<- ContextWarning) context.Context {
	return context.WithValue(ctx, contextWarningsKey{}, warnings)
}

func emitContextWarning(ctx context.Context, warning ContextWarning) {
	if warnings, _ := ctx.Value(contextWarningsKey{}).(chan<- ContextWarning); warnings != nil {
		// Never block cleanup or write through the alternate screen on overflow.
		select {
		case warnings <- warning:
		default:
		}
		return
	}
	args := make([]any, 0, 12)
	if warning.Key != "" {
		args = append(args, warning.Key, warning.ID)
	}
	if warning.Code != "" {
		args = append(args, "code", warning.Code)
	}
	if warning.TargetTokens > 0 {
		args = append(args, "target", warning.TargetTokens)
	}
	if warning.RetainedTokens > 0 {
		args = append(args, "retained", warning.RetainedTokens)
	}
	if warning.InputLimit > 0 {
		args = append(args, "limit", warning.InputLimit)
	}
	if warning.Reason != "" {
		args = append(args, "reason", warning.Reason)
	}
	slog.Warn(warning.Message, args...)
}

func warnContext(ctx context.Context, message, key, id string) {
	emitContextWarning(ctx, ContextWarning{Message: message, Key: key, ID: id})
}

type backstageKey struct {
	session string
	child   string
}

// BackstageJobKind distinguishes replaceable/coalescable background
// observations from non-droppable waitable reads and commands.
type BackstageJobKind uint8

const (
	BackstageObserve     BackstageJobKind = iota // replaceable / coalescable
	BackstageSettled                             // final checkpoint observation (replaceable by newer)
	BackstageMaterialize                         // context.md mirror update / repair (coalescable)
	BackstageRead                                // on-demand read / rebuild (NEVER dropped)
	BackstageCommand                             // /compact, opera compact, ForkSummary (NEVER dropped)
)

const backstageObservationKindCount = 3

func (k BackstageJobKind) isObservation() bool {
	return k == BackstageObserve || k == BackstageSettled || k == BackstageMaterialize
}

func (k BackstageJobKind) isCommand() bool {
	return k == BackstageRead || k == BackstageCommand
}

// BackstagePriority orders runnable lanes and per-lane work.
type BackstagePriority uint8

const (
	PriorityBackground BackstagePriority = iota
	PriorityCommand
	PriorityUrgent // over-budget inference wait or model-awaited read
)

// ContextObservation is an immutable snapshot submitted from the synchronous
// execution path (PrepareContext or finalizeRun) without retaining mutable
// pointers to request slices or maps.
type ContextObservation struct {
	RunID             string
	SessionID         string
	ChildRunID        string
	Model             ai.Model
	MaxTokens         int
	SystemPrompt      string
	Tools             []ai.Tool
	DurableTranscript []ai.Message
	HookResources     []ai.Message
	BoardNotices      []ai.Message
	NotesVersion      uint64
	WorkRevision      uint64
	CapturedAt        time.Time
}

// NewContextObservation returns an immutable deep copy of obs with CapturedAt
// populated if zero.
func NewContextObservation(obs ContextObservation) ContextObservation {
	if obs.CapturedAt.IsZero() {
		obs.CapturedAt = time.Now().UTC()
	}
	obs.Model = cloneModel(obs.Model)
	obs.Tools = CloneTools(obs.Tools)
	obs.DurableTranscript = CloneMessages(obs.DurableTranscript)
	obs.HookResources = CloneMessages(obs.HookResources)
	obs.BoardNotices = CloneMessages(obs.BoardNotices)
	return obs
}

// CloneMessages deep-copies a slice of ai.Message so background workers never
// alias mutable request slices, raw JSON buffers, or nested pointers.
func CloneMessages(messages []ai.Message) []ai.Message {
	if messages == nil {
		return nil
	}
	out := make([]ai.Message, len(messages))
	for i, msg := range messages {
		out[i] = cloneMessage(msg)
	}
	return out
}

// CloneTools deep-copies a slice of ai.Tool descriptors.
func CloneTools(tools []ai.Tool) []ai.Tool {
	if tools == nil {
		return nil
	}
	out := make([]ai.Tool, len(tools))
	for i, tool := range tools {
		tool.InputSchema = cloneRawJSON(tool.InputSchema)
		tool.Metadata = cloneRawJSON(tool.Metadata)
		out[i] = tool
	}
	return out
}

func cloneModel(model ai.Model) ai.Model {
	if model.Input != nil {
		model.Input = slices.Clone(model.Input)
	}
	if model.Headers != nil {
		model.Headers = maps.Clone(model.Headers)
	}
	model.Metadata = cloneRawJSON(model.Metadata)
	return model
}

func cloneMessage(msg ai.Message) ai.Message {
	msg.Content = cloneContentBlocks(msg.Content)
	if msg.ToolCalls != nil {
		calls := make([]ai.ToolCall, len(msg.ToolCalls))
		for i, call := range msg.ToolCalls {
			call.Arguments = cloneRawJSON(call.Arguments)
			call.Details = cloneRawJSON(call.Details)
			calls[i] = call
		}
		msg.ToolCalls = calls
	}
	if msg.ToolResult != nil {
		res := *msg.ToolResult
		res.Content = cloneContentBlocks(res.Content)
		res.Details = cloneRawJSON(res.Details)
		res.Metadata = cloneRawJSON(res.Metadata)
		if res.Logs != nil {
			logs := make([]ai.LogEntry, len(res.Logs))
			for i, entry := range res.Logs {
				entry.Details = cloneRawJSON(entry.Details)
				logs[i] = entry
			}
			res.Logs = logs
		}
		msg.ToolResult = &res
	}
	msg.StructuredOutput = cloneRawJSON(msg.StructuredOutput)
	msg.ProviderMetadata = cloneRawJSON(msg.ProviderMetadata)
	msg.Details = cloneRawJSON(msg.Details)
	if msg.Error != nil {
		cp := *msg.Error
		msg.Error = &cp
	}
	return msg
}

func cloneContentBlocks(blocks []ai.ContentBlock) []ai.ContentBlock {
	if blocks == nil {
		return nil
	}
	out := make([]ai.ContentBlock, len(blocks))
	for i, block := range blocks {
		if block.ImageData != nil {
			block.ImageData = slices.Clone(block.ImageData)
		}
		block.Details = cloneRawJSON(block.Details)
		block.ProviderMetadata = cloneRawJSON(block.ProviderMetadata)
		out[i] = block
	}
	return out
}

func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return slices.Clone(raw)
}

// BackstageHandle allows callers to await commands, reads, and urgent work
// with context cancellation, deadlines, and exact error propagation.
type BackstageHandle struct {
	backstage *Backstage
	key       backstageKey
	run       string
	done      chan struct{}
	err       error
}

// Wait blocks until the scheduled job completes or ctx is canceled.
// If called from inside a Backstage worker executing on the same lane, Wait
// fails fast with ErrBackstageRecursiveWait to prevent lane deadlocks.
func (h *BackstageHandle) Wait(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if h.backstage != nil && h.backstage.inLane(ctx, h.key) {
		return ErrBackstageRecursiveWait
	}
	if ctx == nil {
		<-h.done
		return h.err
	}
	select {
	case <-h.done:
		return h.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func resolvedBackstageHandle(key backstageKey, run string, err error) *BackstageHandle {
	done := make(chan struct{})
	close(done)
	return &BackstageHandle{key: key, run: run, done: done, err: err}
}

type backstageWorkerKey struct{}

type backstageWorkerIdentity struct {
	backstage *Backstage
	lane      backstageKey
	jobSeq    uint64
}

type backstageJob struct {
	seq       uint64
	key       backstageKey
	run       string
	kind      BackstageJobKind
	priority  BackstagePriority
	dedupKey  string
	ctx       context.Context
	cancel    context.CancelFunc
	stopAfter func() bool
	runJob    func(context.Context) error
	handle    *BackstageHandle
	finished  bool
}

func (j *backstageJob) finish(err error) {
	if j.finished {
		return
	}
	j.finished = true
	if j.stopAfter != nil {
		j.stopAfter()
		j.stopAfter = nil
	}
	j.handle.err = err
	j.cancel()
	close(j.handle.done)
}

func jobBetter(a, b *backstageJob) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.kind.isCommand() != b.kind.isCommand() {
		return a.kind.isCommand()
	}
	return a.seq < b.seq
}

type backstageLane struct {
	running    *backstageJob
	commands   []*backstageJob
	pendingObs [backstageObservationKindCount]*backstageJob
}

func (l *backstageLane) hasPending() bool {
	if len(l.commands) > 0 {
		return true
	}
	for _, obs := range l.pendingObs {
		if obs != nil {
			return true
		}
	}
	return false
}

func (l *backstageLane) peekNext() *backstageJob {
	var best *backstageJob
	for _, cmd := range l.commands {
		if best == nil || jobBetter(cmd, best) {
			best = cmd
		}
	}
	for _, obs := range l.pendingObs {
		if obs != nil && (best == nil || jobBetter(obs, best)) {
			best = obs
		}
	}
	return best
}

func (l *backstageLane) popNext() (*backstageJob, bool) {
	bestCmdIdx := -1
	var best *backstageJob
	for i, cmd := range l.commands {
		if best == nil || jobBetter(cmd, best) {
			best = cmd
			bestCmdIdx = i
		}
	}
	bestObsSlot := -1
	for slot, obs := range l.pendingObs {
		if obs != nil && (best == nil || jobBetter(obs, best)) {
			best = obs
			bestCmdIdx = -1
			bestObsSlot = slot
		}
	}
	if best == nil {
		return nil, false
	}
	if bestCmdIdx >= 0 {
		l.commands = slices.Delete(l.commands, bestCmdIdx, bestCmdIdx+1)
		return best, true
	}
	l.pendingObs[bestObsSlot] = nil
	return best, false
}

type backstageDedupSlot struct {
	key  backstageKey
	kind BackstageJobKind
}

// BackstageOption configures a Backstage scheduler instance.
type BackstageOption func(*Backstage)

// WithBackstageWorkers configures the maximum number of concurrent workers.
// Non-positive values keep the default (2).
func WithBackstageWorkers(n int) BackstageOption {
	return func(b *Backstage) {
		if n > 0 {
			b.maxWorkers = n
		}
	}
}

// WithBackstageQueueLimit configures the maximum number of queued non-droppable
// commands/reads before SubmitCommand returns ErrBackstageQueueFull.
// Non-positive values keep the default (64).
func WithBackstageQueueLimit(limit int) BackstageOption {
	return func(b *Backstage) {
		if limit > 0 {
			b.commandQueueLimit = limit
		}
	}
}

// WithBackstageJobTimeout configures a per-job execution timeout applied once a
// worker starts executing a job. Zero disables the timeout.
func WithBackstageJobTimeout(timeout time.Duration) BackstageOption {
	return func(b *Backstage) {
		if timeout >= 0 {
			b.jobTimeout = timeout
		}
	}
}

// WithBackstageBudgetCheck registers a predicate invoked before executing
// optional PriorityBackground observations (BackstageObserve / BackstageSettled).
// When check returns false, the job finishes with ErrBackstageBudgetDeferred
// without emitting a compaction-failure warning.
func WithBackstageBudgetCheck(check func(ctx context.Context, run string, priority BackstagePriority) bool) BackstageOption {
	return func(b *Backstage) {
		b.budgetCheck = check
	}
}

// BackstageStats captures a point-in-time snapshot of scheduler activity.
type BackstageStats struct {
	RunningWorkers int
	QueuedCommands int
	ActiveLanes    int
	Closed         bool
}

// Backstage owns process-local context organization, materialization, archive
// reads, and waitable commands. Execution is strictly serialized per lane
// (session or private child run) across a bounded worker pool (default 2) with
// priority ordering, round-robin fairness across lanes, coalesced observations,
// and non-droppable bounded command/read queues.
type Backstage struct {
	mu                  sync.Mutex
	maxWorkers          int
	commandQueueLimit   int
	jobTimeout          time.Duration
	budgetCheck         func(ctx context.Context, run string, priority BackstagePriority) bool
	lanes               map[backstageKey]*backstageLane
	laneOrder           []backstageKey
	completedDedup      map[backstageDedupSlot]string
	completedDedupOrder []backstageDedupSlot
	queuedCommands      int
	running             int
	seq                 uint64
	workers             sync.WaitGroup
	closed              bool
	done                chan struct{}
}

// NewBackstage constructs a Backstage scheduler without starting any idle
// goroutines. Workers are spawned on demand up to the configured limit.
func NewBackstage(opts ...BackstageOption) *Backstage {
	b := &Backstage{
		maxWorkers:        defaultBackstageWorkers,
		commandQueueLimit: defaultBackstageQueueLimit,
		lanes:             make(map[backstageKey]*backstageLane),
		completedDedup:    make(map[backstageDedupSlot]string),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// Stats returns a race-free snapshot of active workers, queued commands, and lanes.
func (b *Backstage) Stats() BackstageStats {
	if b == nil {
		return BackstageStats{Closed: true}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return BackstageStats{
		RunningWorkers: b.running,
		QueuedCommands: b.queuedCommands,
		ActiveLanes:    len(b.lanes),
		Closed:         b.closed,
	}
}

func (b *Backstage) inLane(ctx context.Context, key backstageKey) bool {
	if ctx == nil {
		return false
	}
	id, ok := ctx.Value(backstageWorkerKey{}).(backstageWorkerIdentity)
	return ok && id.backstage == b && id.lane == key
}

// SubmitObservation schedules replaceable/coalescable work (BackstageObserve,
// BackstageSettled, BackstageMaterialize) on key. Newer observations coalesce
// pending older observations of the same kind on the same lane, and matching
// dedupKeys reuse an active/queued handle or return an already-resolved handle
// when already completed. Returns nil if Backstage is closed, ctx is canceled,
// or arguments are invalid.
func (b *Backstage) SubmitObservation(
	ctx context.Context,
	key backstageKey,
	run string,
	kind BackstageJobKind,
	priority BackstagePriority,
	dedupKey string,
	work func(context.Context) error,
) *BackstageHandle {
	if b == nil || work == nil || !kind.isObservation() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || ctx.Err() != nil {
		return nil
	}
	slot := int(kind)
	lane := b.lanes[key]
	if dedupKey != "" {
		if lane != nil {
			if lane.running != nil && lane.running.kind == kind && lane.running.dedupKey == dedupKey {
				if priority > lane.running.priority {
					lane.running.priority = priority
				}
				return lane.running.handle
			}
			if pending := lane.pendingObs[slot]; pending != nil && pending.dedupKey == dedupKey {
				if priority > pending.priority {
					pending.priority = priority
				}
				return pending.handle
			}
		}
		if b.isCompletedDedupLocked(key, kind, dedupKey) {
			return resolvedBackstageHandle(key, run, nil)
		}
	}
	// Observations may outlive the originating foreground turn. Execute cancels
	// run-scoped jobs on failure and Close cancels all remaining work.
	owned, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b.seq++
	handle := &BackstageHandle{backstage: b, key: key, run: run, done: make(chan struct{})}
	job := &backstageJob{
		seq:      b.seq,
		key:      key,
		run:      run,
		kind:     kind,
		priority: priority,
		dedupKey: dedupKey,
		ctx:      owned,
		cancel:   cancel,
		runJob:   work,
		handle:   handle,
	}
	if lane == nil {
		lane = b.ensureLaneLocked(key)
	}
	if prev := lane.pendingObs[slot]; prev != nil {
		if prev.priority > job.priority {
			job.priority = prev.priority
		}
		prev.finish(context.Canceled)
	}
	b.clearCompletedDedupLocked(key, kind)
	lane.pendingObs[slot] = job
	b.dispatchLocked()
	return handle
}

// SubmitCommand schedules non-droppable waitable work (BackstageRead or
// BackstageCommand) on key. Commands and reads are never dropped or overwritten
// by observations; when the bounded command queue is full, SubmitCommand fails
// explicitly with ErrBackstageQueueFull.
func (b *Backstage) SubmitCommand(
	ctx context.Context,
	key backstageKey,
	run string,
	kind BackstageJobKind,
	priority BackstagePriority,
	work func(context.Context) error,
) (*BackstageHandle, error) {
	if b == nil {
		return nil, ErrBackstageClosed
	}
	if work == nil || !kind.isCommand() {
		return nil, ErrBackstageInvalidKind
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.inLane(ctx, key) {
		return nil, ErrBackstageRecursiveWait
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrBackstageClosed
	}
	b.pruneCanceledCommandsLocked()
	lane := b.lanes[key]
	willQueue := b.running >= b.maxWorkers || (lane != nil && lane.running != nil)
	if willQueue && b.commandQueueLimit > 0 && b.queuedCommands >= b.commandQueueLimit {
		return nil, ErrBackstageQueueFull
	}
	owned, cancel := context.WithCancel(ctx)
	b.seq++
	handle := &BackstageHandle{backstage: b, key: key, run: run, done: make(chan struct{})}
	job := &backstageJob{
		seq:      b.seq,
		key:      key,
		run:      run,
		kind:     kind,
		priority: priority,
		ctx:      owned,
		cancel:   cancel,
		runJob:   work,
		handle:   handle,
	}
	if lane == nil {
		lane = b.ensureLaneLocked(key)
	}
	lane.commands = append(lane.commands, job)
	b.queuedCommands++
	b.dispatchLocked()
	if lane.running != job && !job.finished {
		job.stopAfter = context.AfterFunc(ctx, func() {
			b.cancelQueuedCommand(job)
		})
	}
	return handle, nil
}

func (b *Backstage) cancelQueuedCommand(target *backstageJob) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if target.finished {
		return
	}
	lane := b.lanes[target.key]
	if lane == nil {
		return
	}
	idx := slices.Index(lane.commands, target)
	if idx < 0 {
		return
	}
	lane.commands = slices.Delete(lane.commands, idx, idx+1)
	b.queuedCommands--
	target.finish(target.ctx.Err())
	if lane.running == nil && !lane.hasPending() {
		b.deleteLaneLocked(target.key)
	}
}

func (b *Backstage) ensureLaneLocked(key backstageKey) *backstageLane {
	if lane, ok := b.lanes[key]; ok {
		return lane
	}
	lane := &backstageLane{}
	b.lanes[key] = lane
	b.laneOrder = append(b.laneOrder, key)
	return lane
}

func (b *Backstage) deleteLaneLocked(key backstageKey) {
	delete(b.lanes, key)
	if idx := slices.Index(b.laneOrder, key); idx >= 0 {
		b.laneOrder = slices.Delete(b.laneOrder, idx, idx+1)
	}
}

func (b *Backstage) isCompletedDedupLocked(key backstageKey, kind BackstageJobKind, dedupKey string) bool {
	if dedupKey == "" {
		return false
	}
	return b.completedDedup[backstageDedupSlot{key: key, kind: kind}] == dedupKey
}

func (b *Backstage) recordCompletedDedupLocked(key backstageKey, kind BackstageJobKind, dedupKey string) {
	if dedupKey == "" {
		return
	}
	slot := backstageDedupSlot{key: key, kind: kind}
	if _, exists := b.completedDedup[slot]; !exists {
		if len(b.completedDedupOrder) >= maxBackstageCompletedDedupKeys {
			oldest := b.completedDedupOrder[0]
			b.completedDedupOrder = b.completedDedupOrder[1:]
			delete(b.completedDedup, oldest)
		}
		b.completedDedupOrder = append(b.completedDedupOrder, slot)
	}
	b.completedDedup[slot] = dedupKey
}

func (b *Backstage) clearCompletedDedupLocked(key backstageKey, kind BackstageJobKind) {
	slot := backstageDedupSlot{key: key, kind: kind}
	if _, exists := b.completedDedup[slot]; !exists {
		return
	}
	delete(b.completedDedup, slot)
	if idx := slices.Index(b.completedDedupOrder, slot); idx >= 0 {
		b.completedDedupOrder = slices.Delete(b.completedDedupOrder, idx, idx+1)
	}
}

func (b *Backstage) pruneCanceledCommandsLocked() {
	for i := 0; i < len(b.laneOrder); {
		key := b.laneOrder[i]
		lane := b.lanes[key]
		if lane == nil {
			b.laneOrder = slices.Delete(b.laneOrder, i, i+1)
			continue
		}
		if len(lane.commands) > 0 {
			kept := lane.commands[:0]
			for _, job := range lane.commands {
				if err := job.ctx.Err(); err != nil {
					b.queuedCommands--
					job.finish(err)
					continue
				}
				kept = append(kept, job)
			}
			clear(lane.commands[len(kept):])
			lane.commands = kept
		}
		if lane.running == nil && !lane.hasPending() {
			delete(b.lanes, key)
			b.laneOrder = slices.Delete(b.laneOrder, i, i+1)
			continue
		}
		i++
	}
}

func (b *Backstage) dispatchLocked() {
	if b.closed {
		return
	}
	b.pruneCanceledCommandsLocked()
	for !b.closed && b.running < b.maxWorkers {
		bestIdx := -1
		var bestCand *backstageJob
		for i, key := range b.laneOrder {
			lane := b.lanes[key]
			if lane == nil || lane.running != nil {
				continue
			}
			cand := lane.peekNext()
			if cand == nil {
				continue
			}
			// Compare by priority, then non-droppable command/read ahead of
			// observation. Strictly greater preserves round-robin laneOrder for
			// equal tiers so one noisy session cannot starve another.
			if bestCand == nil ||
				cand.priority > bestCand.priority ||
				(cand.priority == bestCand.priority && cand.kind.isCommand() && !bestCand.kind.isCommand()) {
				bestIdx = i
				bestCand = cand
			}
		}
		if bestIdx < 0 {
			return
		}
		key := b.laneOrder[bestIdx]
		lane := b.lanes[key]
		job, wasCommand := lane.popNext()
		if job == nil {
			return
		}
		if wasCommand {
			b.queuedCommands--
		}
		if job.stopAfter != nil {
			job.stopAfter()
			job.stopAfter = nil
		}
		lane.running = job
		// Rotate the dispatched lane to the back of laneOrder for fairness.
		b.laneOrder = append(slices.Delete(b.laneOrder, bestIdx, bestIdx+1), key)
		b.running++
		b.workers.Add(1)
		go b.process(job)
	}
}

func (b *Backstage) process(job *backstageJob) {
	defer b.workers.Done()
	runCtx := context.WithValue(job.ctx, backstageWorkerKey{}, backstageWorkerIdentity{
		backstage: b,
		lane:      job.key,
		jobSeq:    job.seq,
	})
	var cancelTimeout context.CancelFunc
	if b.jobTimeout > 0 {
		runCtx, cancelTimeout = context.WithTimeout(runCtx, b.jobTimeout)
	}
	var err error
	if runCtx.Err() != nil {
		err = runCtx.Err()
	} else if b.budgetCheck != nil &&
		job.priority == PriorityBackground &&
		(job.kind == BackstageObserve || job.kind == BackstageSettled) &&
		!b.budgetCheck(runCtx, job.run, job.priority) {
		err = ErrBackstageBudgetDeferred
	} else {
		err = job.runJob(runCtx)
	}
	if cancelTimeout != nil {
		cancelTimeout()
	}
	if err != nil &&
		(job.kind == BackstageObserve || job.kind == BackstageSettled) &&
		!errors.Is(err, records.ErrConflict) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, ErrBackstageBudgetDeferred) {
		warnContext(job.ctx, "automatic context compaction failed", "run_id", job.run)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running--
	if err == nil && job.kind.isObservation() && job.dedupKey != "" {
		b.recordCompletedDedupLocked(job.key, job.kind, job.dedupKey)
	}
	if lane := b.lanes[job.key]; lane != nil && lane.running == job {
		lane.running = nil
		if !lane.hasPending() {
			b.deleteLaneLocked(job.key)
		}
	}
	job.finish(err)
	b.dispatchLocked()
}

// CancelRun cancels all queued and running jobs associated with run.
func (b *Backstage) CancelRun(run string) {
	if b == nil || run == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := 0; i < len(b.laneOrder); {
		key := b.laneOrder[i]
		lane := b.lanes[key]
		if lane == nil {
			b.laneOrder = slices.Delete(b.laneOrder, i, i+1)
			continue
		}
		for slot, obs := range lane.pendingObs {
			if obs != nil && obs.run == run {
				lane.pendingObs[slot] = nil
				obs.finish(context.Canceled)
			}
		}
		if len(lane.commands) > 0 {
			kept := lane.commands[:0]
			for _, cmd := range lane.commands {
				if cmd.run == run {
					b.queuedCommands--
					cmd.finish(context.Canceled)
					continue
				}
				kept = append(kept, cmd)
			}
			clear(lane.commands[len(kept):])
			lane.commands = kept
		}
		if lane.running != nil && lane.running.run == run {
			lane.running.cancel()
		}
		if lane.running == nil && !lane.hasPending() {
			delete(b.lanes, key)
			b.laneOrder = slices.Delete(b.laneOrder, i, i+1)
			continue
		}
		i++
	}
	b.dispatchLocked()
}

// cancelRun preserves the unexported adapter used by Service.executeRun.
func (b *Backstage) cancelRun(run string) {
	b.CancelRun(run)
}

func (b *Backstage) stop() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done == nil {
		b.closed = true
		b.done = make(chan struct{})
		for key, lane := range b.lanes {
			for slot, obs := range lane.pendingObs {
				if obs != nil {
					lane.pendingObs[slot] = nil
					obs.finish(context.Canceled)
				}
			}
			for _, cmd := range lane.commands {
				cmd.finish(context.Canceled)
			}
			lane.commands = nil
			if lane.running != nil {
				lane.running.cancel()
			} else {
				delete(b.lanes, key)
			}
		}
		b.queuedCommands = 0
		if b.running == 0 {
			b.laneOrder = nil
			close(b.done)
		} else {
			done := b.done
			go func() {
				b.workers.Wait()
				close(done)
			}()
		}
	}
	return b.done
}

// Close is idempotent: it immediately stops new admissions, cancels queued and
// running jobs, and waits for workers to drain until ctx expires.
func (b *Backstage) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	done := b.stop()
	select {
	case <-done:
		return nil
	default:
	}
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("drain backstage workers: %w", ctx.Err())
	}
}
