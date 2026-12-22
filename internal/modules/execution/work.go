package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	taskmanager "github.com/diasYuri/y/pkg/extensions/task-manager"
	"github.com/diasYuri/y/pkg/providers"
)

var ErrChildrenPending = errors.New("child executions require explicit approval or recovery")

var ErrExecutionInfrastructure = errors.New("execution infrastructure failure")

const childInfrastructureErrorState = "infrastructure_error"

func executionInfrastructureError(operation string, err error) error {
	if err == nil || errors.Is(err, ErrExecutionInfrastructure) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", ErrExecutionInfrastructure, operation, err)
}

type childJob struct {
	reacquire func(context.Context) error
	done      chan struct{}
	cancel    context.CancelFunc
	release   func()
	err       error
}
type Work struct {
	MaxBudget int64
	budget    map[string]int64
	Store     Records
	Service   *Service

	MaxConcurrent, MaxDepth int
	mu                      sync.Mutex
	eventMu                 sync.Mutex
	taskMu                  sync.Mutex
	effectMu                sync.Mutex
	activeEffects           []*effectWaiter
	waitingEffects          []*effectWaiter
	jobs                    map[string]*childJob
	activeClaims            map[string]Child

	slots  chan struct{}
	closed bool
	wg     sync.WaitGroup
}

func NewWork(store Records, max, depth int) *Work {
	return &Work{Store: store, MaxConcurrent: max, MaxDepth: depth, jobs: map[string]*childJob{}, slots: make(chan struct{}, max)}
}
func (w *Work) Tasks(ctx context.Context, id string) (taskmanager.Snapshot, error) {
	doc, err := w.Store.Get(ctx, "tasks", id)
	if errors.Is(err, sql.ErrNoRows) {
		return taskmanager.New().Snapshot(), nil
	}
	if err != nil {
		return taskmanager.Snapshot{}, delegationPersistenceError("load parent tasks", err)
	}
	var snap taskmanager.Snapshot
	err = json.Unmarshal(doc.Data, &snap)
	return snap, err
}
func (w *Work) hasOpenTasks(ctx context.Context, id string) (bool, error) {
	snapshot, err := w.Tasks(ctx, id)
	if err != nil {
		return false, err
	}
	for _, task := range snapshot.Tasks {
		if task.Status != taskmanager.StatusCompleted {
			return true, nil
		}
	}
	return false, nil
}

func (w *Work) CopyTasks(ctx context.Context, from, to string) error {
	snap, err := w.Tasks(ctx, from)
	if err != nil {
		return err
	}
	return w.Store.Put(ctx, "tasks", to, snap)
}
func (w *Work) Children(ctx context.Context, parent string) ([]Child, error) {
	docs, err := w.Store.List(ctx, "children")
	if err != nil {
		return nil, delegationPersistenceError("list child assignments", err)
	}
	out := []Child{}
	for _, doc := range docs {
		var child Child
		if err := json.Unmarshal(doc.Data, &child); err != nil {
			return nil, delegationPersistenceError("decode child assignment", err)
		}
		if parent == "" || child.ParentID == parent {
			out = append(out, child)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}
func (w *Work) child(ctx context.Context, id string) (Child, error) {
	var child Child
	doc, err := w.Store.Get(ctx, "children", id)
	if err != nil {
		return child, delegationPersistenceError("load child assignment", err)
	}
	err = json.Unmarshal(doc.Data, &child)
	return child, delegationPersistenceError("decode child assignment", err)
}
func (w *Work) Spawn(ctx context.Context, parent, name, prompt, taskID string) (Child, error) {
	return w.SpawnIdempotent(ctx, parent, name, prompt, taskID, "")
}

// SpawnIdempotent records an assignment before dispatch. Repeating the same
// parent/key and payload returns the original child; reusing the key for a
// different payload is an error.
func (w *Work) SpawnIdempotent(ctx context.Context, parent, name, prompt, taskID, idempotencyKey string) (Child, error) {
	return w.spawnIdempotent(ctx, parent, name, prompt, prompt, taskID, idempotencyKey)
}

func (w *Work) spawnIdempotent(ctx context.Context, parent, name, prompt, skillPrompt, taskID, idempotencyKey string) (Child, error) {
	return w.spawnIdempotentWithDeliveryContract(ctx, parent, name, prompt, skillPrompt, taskID, idempotencyKey, 0)
}

func (w *Work) spawnIdempotentWithDeliveryContract(ctx context.Context, parent, name, prompt, skillPrompt, taskID, idempotencyKey string, deliveryContractVersion uint8) (Child, error) {
	if prompt == "" {
		return Child{}, errors.New("child prompt is required")
	}
	depth := 1
	if owner, err := w.child(ctx, parent); err == nil {
		depth = owner.Depth + 1
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Child{}, err
	}
	if depth > w.MaxDepth {
		return Child{}, errors.New("subagent depth limit exceeded")
	}
	metadata, err := w.Service.Metadata(ctx, parent)
	if err != nil {
		return Child{}, err
	}
	tasks, e := w.Tasks(ctx, parent)
	if e != nil {
		return Child{}, e
	}
	if taskID == "" && len(tasks.Tasks) > 0 {
		taskID = tasks.Tasks[0].ID
	}
	if taskID != "" && (taskID != independentReviewCriterion || deliveryContractVersion != observedDeliveryVersion) {
		found := false
		for _, task := range tasks.Tasks {
			if task.ID == taskID {
				found = true
			}
		}
		if !found && metadata.WorkContract != "" && deliveryContractVersion == observedDeliveryVersion {
			completion, err := w.Service.workCompletion(ctx, parent, metadata)
			if err != nil {
				return Child{}, err
			}
			found = workCriterionByID(completion, taskID) != nil
		}
		if !found {
			return Child{}, errors.New("task does not belong to parent")
		}
	}
	existingAdmission := false
	if idempotencyKey != "" {
		_, err := w.child(ctx, childIDForAdmission(parent, idempotencyKey))
		switch {
		case err == nil:
			existingAdmission = true
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return Child{}, err
		}
	}
	if !existingAdmission {
		children, err := w.Children(ctx, parent)
		if err != nil {
			return Child{}, err
		}
		if len(children) >= 64 {
			return Child{}, errors.New("parent child limit exceeded (64)")
		}
	}
	child, _, err := w.admitChildWithSkillPrompt(ctx, parent, name, prompt, skillPrompt, taskID, depth, idempotencyKey)
	if err != nil {
		return Child{}, err
	}
	_, metadataErr := w.Service.Metadata(ctx, child.ID)
	if errors.Is(metadataErr, os.ErrNotExist) {
		m := metadata
		m.TaskID = taskID
		m.ParentID = parent
		m.Pending = nil
		m.InitialPrompt = prompt
		m.Worker = false
		m.Origin = ""
		m.OriginVersion = 0
		if err := w.setChildWorkContract(ctx, parent, taskID, deliveryContractVersion, metadata, &m); err != nil {
			return child, err
		}
		if err := w.Service.saveMetadata(ctx, child.ID, m); err != nil {
			return child, err
		}
	} else if metadataErr != nil {
		return child, metadataErr
	}
	if deliveryContractVersion > child.DeliveryContractVersion && child.Status == ChildQueued {
		child, err = w.markChildDeliveryContract(ctx, child.ID, deliveryContractVersion)
		if err != nil {
			return child, err
		}
	}
	if child.Status == ChildQueued {
		if err := w.launch(ctx, child, false); err != nil && !errors.Is(err, ErrChildOwned) {
			return child, err
		}
	}
	return w.child(ctx, child.ID)
}

func (w *Work) markChildDeliveryContract(ctx context.Context, id string, version uint8) (Child, error) {
	store, ok := w.Store.(versionedRecords)
	if !ok {
		return Child{}, errors.New("child delivery contract requires a versioned record store")
	}
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", id)
		if err != nil {
			return Child{}, err
		}
		var child Child
		if err := json.Unmarshal(doc.Data, &child); err != nil {
			return Child{}, err
		}
		if child.Status != ChildQueued || child.DeliveryContractVersion >= version {
			return child, nil
		}
		child.DeliveryContractVersion = version
		if err := store.CAS(ctx, "children", id, doc.Version, storedChild{Child: child}); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return Child{}, err
		}
		return child, nil
	}
	return Child{}, records.ErrConflict
}
func (w *Work) launch(parent context.Context, child Child, resume bool) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errors.New("worker scope is closed")
	}
	queued := 0
	for _, job := range w.jobs {
		select {
		case <-job.done:
		default:
			queued++
		}
	}
	if queued >= w.MaxConcurrent*16 {
		w.mu.Unlock()
		return errors.New("subagent queue is full")
	}
	if _, ok := w.jobs[child.ID]; ok {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	current, err := w.child(parent, child.ID)
	if err != nil {
		return err
	}
	if current.Status == ChildRunning {
		return fmt.Errorf("%w: running child requires stopped-process reconciliation", ErrChildOwned)
	}
	reconciling := current.Status == ChildInterrupted
	lockRelease, locked, err := w.tryChildProcessLock(parent, child.ID)
	if err != nil {
		return fmt.Errorf("acquire child process lock: %w", err)
	}
	if !locked {
		if w.hasChildProcessLocker() {
			return ErrChildOwned
		}
		lockRelease = func() {}
	}
	claimed, err := w.claimChild(parent, child.ID)
	if err != nil {
		lockRelease()
		return err
	}
	child = claimed
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = w.finishClaim(child, Result{ID: child.ID, State: "canceled", ExitCode: 130}, context.Canceled)
		lockRelease()
		return errors.New("worker scope is closed")
	}
	if _, ok := w.jobs[child.ID]; ok {
		w.mu.Unlock()
		lockRelease()
		return ErrChildOwned
	}
	w.mu.Unlock()
	if reconciling {
		completed, reconcileErr := w.reconcileStoppedChild(parent, child)
		if completed || reconcileErr != nil {
			lockRelease()
			return reconcileErr
		}
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = w.finishClaim(child, Result{ID: child.ID, State: "canceled", ExitCode: 130}, context.Canceled)
		lockRelease()
		return errors.New("worker scope is closed")
	}
	if _, ok := w.jobs[child.ID]; ok {
		w.mu.Unlock()
		lockRelease()
		return ErrChildOwned
	}
	ctx, cancel := context.WithCancel(parent)
	job := &childJob{done: make(chan struct{}), cancel: cancel}
	w.jobs[child.ID] = job
	if w.activeClaims == nil {
		w.activeClaims = make(map[string]Child)
	}
	w.activeClaims[child.ID] = child
	w.wg.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		defer close(job.done)
		defer cancel()
		defer lockRelease()
		select {
		case w.slots <- struct{}{}:
		case <-ctx.Done():
			job.err = ctx.Err()
			if err := w.finishClaim(child, Result{ID: child.ID, State: "canceled", ExitCode: 130}, job.err); err != nil {
				job.err = err
			}
			w.clearActiveClaim(child.ID, child.attempt, child.owner)
			return
		}
		var slotMu sync.Mutex
		held := true
		release := func() {
			slotMu.Lock()
			defer slotMu.Unlock()
			if held {
				<-w.slots
				held = false
			}
		}
		w.mu.Lock()
		job.release = release
		job.reacquire = func(ctx context.Context) error {
			slotMu.Lock()
			defer slotMu.Unlock()
			if held {
				return nil
			}
			select {
			case w.slots <- struct{}{}:
				held = true
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		w.mu.Unlock()
		defer release()
		req := Request{ID: child.ID, ParentID: child.ParentID, childAttempt: child.attempt, childOwner: child.owner}
		if !resume {
			req.newRun = true
			req.Prompt = child.Request.Prompt
			req.SessionID = ""
		}
		req.skillPrompt = child.skillPrompt
		_, err := w.Service.Execute(ctx, req, nil)
		job.err = err
	}()
	return nil
}

// Waiting yields a child worker slot, preventing nested wait deadlocks.
func (w *Work) Wait(ctx context.Context, id string) error {
	for {
		w.mu.Lock()
		job := w.jobs[id]
		w.mu.Unlock()
		if job != nil {
			select {
			case <-job.done:
				w.mu.Lock()
				if w.jobs[id] == job {
					delete(w.jobs, id)
				}
				w.mu.Unlock()
				if errors.Is(job.err, ErrExecutionInfrastructure) {
					return job.err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		child, err := w.child(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return childSupervisionError("load child while waiting", err)
		}
		if err := settledChildError(child); err != nil {
			return err
		}
		switch child.Status {
		case ChildCompleted, ChildFailed, ChildCanceled, ChildWaitingApproval:
			// A failed child is a settled supervision result. Its execution error
			// is available on the child record; it must not fail the parent run.
			if job != nil && child.Status != ChildFailed {
				return job.err
			}
			return nil
		case ChildInterrupted, ChildQueued, ChildRunning:
			if err := w.Recover(ctx, child.ParentID); err != nil {
				return childSupervisionError("recover child while waiting", err)
			}
			w.mu.Lock()
			next := w.jobs[id]
			w.mu.Unlock()
			if next == nil {
				current, err := w.child(ctx, id)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return err
					}
					return childSupervisionError("reload child after recovery", err)
				}
				if current.Status == ChildCompleted || current.Status == ChildFailed || current.Status == ChildCanceled || current.Status == ChildWaitingApproval {
					return settledChildError(current)
				}
				return ErrChildOwned
			}
		default:
			return fmt.Errorf("unknown child status %q", child.Status)
		}
	}
}

func (w *Work) waitChildWithEvents(ctx context.Context, parent, childID string) error {
	child, err := w.child(ctx, childID)
	if err != nil {
		return err
	}
	if child.ParentID != parent {
		return errors.New("child does not belong to parent")
	}
	w.recordDelegationLifecycleBestEffort(ctx, parent, "", childID, "wait_started", "child_wait", child.attempt, 0, 0)
	err = w.Wait(ctx, childID)
	code := "pending"
	if current, currentErr := w.child(ctx, childID); currentErr == nil {
		code = safeChildWaitCode(current.Status)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = "wait_canceled"
	}
	resolutionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	w.recordDelegationLifecycleBestEffort(resolutionCtx, parent, "", childID, "wait_resolved", code, child.attempt, 0, 0)
	return err
}

func (w *Work) waitAnyChildWithEvents(ctx context.Context, parent string, childIDs []string) error {
	if len(childIDs) == 0 {
		return nil
	}
	if len(childIDs) == 1 {
		return w.waitChildWithEvents(ctx, parent, childIDs[0])
	}

	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, len(childIDs))
	for _, childID := range childIDs {
		childID := childID
		go func() {
			results <- w.waitChildWithEvents(waitCtx, parent, childID)
		}()
	}

	var errs []error
	for received := 1; received <= len(childIDs); received++ {
		err := <-results
		if err == nil {
			cancel()
			for remaining := received + 1; remaining <= len(childIDs); remaining++ {
				if drainErr := <-results; drainErr != nil {
					errs = append(errs, drainErr)
				}
			}
			return nil
		}
		errs = append(errs, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(errs...)
}

func settledChildError(child Child) error {
	if child.Outcome.ExitCode == 4 || child.Outcome.State == "in_doubt" {
		return agent.ErrOperationInDoubt
	}
	if child.Outcome.State == childInfrastructureErrorState {
		reason := child.Error
		if reason == "" {
			reason = "the child result could not be committed"
		}
		return executionInfrastructureError("child finalization failed", errors.New(reason))
	}
	return nil
}

func (w *Work) WaitChildren(ctx context.Context, parent string) error {
	w.mu.Lock()
	job := w.jobs[parent]
	if job != nil && job.release != nil {
		job.release()
	}
	w.mu.Unlock()
	children, err := w.Children(ctx, parent)
	if err != nil {
		return childSupervisionError("list children while waiting", err)
	}
	for _, child := range children {
		waitErr := w.waitChildWithEvents(ctx, parent, child.ID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		current, err := w.child(ctx, child.ID)
		if err != nil {
			return childSupervisionError("reload child while waiting", err)
		}
		if current.Status == ChildRunning && errors.Is(waitErr, ErrChildOwned) {
			return ErrChildrenPending
		}
		pending, err := w.pendingChildOperation(ctx, child.ID)
		if err != nil {
			return childSupervisionError("inspect pending child operations", err)
		}
		if pending {
			return w.pendingChildRecoveryResult(ctx, current)
		}
		if current.Outcome.ExitCode == 4 {
			return agent.ErrOperationInDoubt
		}
		if current.Status == ChildCanceled && current.ExplicitCancel && !errors.Is(waitErr, ErrExecutionInfrastructure) && (waitErr == nil || errors.Is(waitErr, context.Canceled)) {
			continue
		}
		if waitErr != nil {
			return waitErr
		}
		if current.Status == ChildFailed {
			continue
		}
		if current.Status != ChildCompleted {
			if waitErr != nil && current.Status == ChildRunning {
				return waitErr
			}
			return ErrChildrenPending
		}
	}
	return ctx.Err()
}

func scheduledDelegationRecoveryError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrChildrenPending) || errors.Is(err, ErrChildOwned) {
		return err
	}
	if errors.Is(err, ErrDelegationPlanConflict) {
		return fmt.Errorf("delegation plan changed concurrently during recovery; retry resume to inspect the current plan: %w", err)
	}
	if errors.Is(err, errDelegationPersistence) {
		return fmt.Errorf("%w: reconcile planned children before recovery: %w; recovery stopped, resolve the persistence error and retry resume", ErrExecutionInfrastructure, err)
	}
	return fmt.Errorf("reconcile planned children before recovery: %w", err)
}

func (w *Work) Recover(ctx context.Context, parent string) error {
	w.recordDelegationLifecycleBestEffort(ctx, parent, "", parent, "recovery_started", "resume_requested", 0, 0, 0)
	err := w.recoverDelegationTree(ctx, parent)
	code := "recovered"
	if err != nil {
		code = "recovery_blocked"
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			code = "recovery_canceled"
		} else if errors.Is(err, agent.ErrOperationInDoubt) {
			code = "uncertain_effect"
		}
	}
	w.recordDelegationLifecycleBestEffort(ctx, parent, "", parent, "recovery_resolved", code, 0, 0, 0)
	return err
}

func (w *Work) recoverDelegationTree(ctx context.Context, parent string) error {
	children, superseded, err := w.recoveryTree(ctx, parent)
	if err != nil {
		return recoveryPersistenceError("inspect child tree before recovery", err)
	}
	if err := w.recoverTreeBlockers(ctx, children, superseded); err != nil {
		return err
	}
	if w.Service != nil && w.delegationModeForRun(parent).planned() {
		if plan, err := w.GetDelegationPlan(ctx, parent); err == nil {
			if plan.Decision == "delegate" {
				if _, err := w.ScheduleDelegationPlan(ctx, parent); err != nil {
					return scheduledDelegationRecoveryError(err)
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load delegation plan before recovery: %w", err)
		}
	}
	children, superseded, err = w.recoveryTree(ctx, parent)
	if err != nil {
		return recoveryPersistenceError("reload child tree during recovery", err)
	}
	if err := w.recoverTreeBlockers(ctx, children, superseded); err != nil {
		return err
	}
	for _, child := range children {
		if child.ParentID != parent {
			continue
		}
		if err := w.recoverTreeBlockers(ctx, []Child{child}, superseded); err != nil {
			return err
		}
		if _, archived := superseded[child.ID]; archived {
			continue
		}
		if child.ExplicitCancel || child.Status == ChildCompleted || child.Status == ChildWaitingApproval || child.Status == ChildFailed || child.Status == ChildCanceled {
			continue
		}
		w.mu.Lock()
		old := w.jobs[child.ID]
		active := false
		if old != nil {
			select {
			case <-old.done:
				delete(w.jobs, child.ID)
			default:
				active = true
			}
		}
		w.mu.Unlock()
		if active {
			continue
		}
		if child.Status == ChildRunning {
			lockRelease, locked, lockErr := w.tryChildProcessLock(ctx, child.ID)
			if lockErr != nil {
				return fmt.Errorf("acquire child process lock during recovery: %w", lockErr)
			}
			if !locked {
				if !w.hasChildProcessLocker() {
					return errors.New("safe child recovery requires a process-lock-capable persistence adapter")
				}
				continue
			}
			completed, reconcileErr := w.reconcileStoppedChild(ctx, child)
			if completed || reconcileErr != nil {
				lockRelease()
				if errors.Is(reconcileErr, agent.ErrOperationInDoubt) {
					return reconcileErr
				}
				if reconcileErr != nil {
					return reconcileErr
				}
				continue
			}
			child, err = w.markStoppedInterrupted(ctx, child)
			lockRelease()
			if err != nil {
				if errors.Is(err, context.Canceled) {
					continue
				}
				return err
			}
			if child.Status == ChildFailed {
				continue
			}
		}
		if child.Status == ChildInterrupted {
			child, err = w.ensureRetryScheduled(ctx, child)
			if err != nil {
				return err
			}
			if child.Status == ChildFailed {
				continue
			}
			if err := w.waitForRetry(ctx, child); err != nil {
				return err
			}
		}
		if err := w.launch(ctx, child, child.Status != ChildQueued); err != nil {
			if errors.Is(err, ErrChildOwned) {
				continue
			}
			return err
		}
	}
	return nil
}
func (w *Work) CancelParent(parent string) {
	children, err := w.Children(context.Background(), parent)
	if err != nil {
		return
	}
	for _, child := range children {
		w.mu.Lock()
		job := w.jobs[child.ID]
		if job != nil {
			job.cancel()
		}
		w.mu.Unlock()
		w.CancelParent(child.ID)
	}
}
func (w *Work) Close(ctx context.Context) error {
	w.mu.Lock()
	w.closed = true
	for _, job := range w.jobs {
		job.cancel()
	}
	w.mu.Unlock()
	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (w *Work) AgentOption() agent.Option {
	return func(a *agent.Agent) {
		agent.WithRuntimeHooks(agent.RuntimeHooks{BeforeRequest: func(ctx context.Context, request *providers.StreamRequest) (*agent.HookedResponse, error) {
			if err := w.prepareAgentRequest(ctx, request); err != nil {
				return nil, err
			}
			return nil, nil
		},
			BeforeComplete: func(ctx context.Context, _ agent.RunResult) (agent.CompletionDecision, error) {
				id := a.Snapshot().RunID
				if mode := w.delegationModeForRun(id); mode.planned() {
					decision, err := w.beforeDelegationComplete(ctx, a, id)
					if err != nil || decision == agent.CompletionContinue {
						return decision, err
					}
				} else if err := w.WaitChildren(ctx, id); err != nil {
					return agent.CompletionAllow, err
				}
				if decision, err := w.beforeWorkComplete(ctx, a, id); err != nil || decision == agent.CompletionContinue {
					return decision, err
				}
				snap, err := w.Tasks(ctx, id)
				if err != nil {
					return agent.CompletionAllow, err
				}
				manager := taskmanager.New()
				if err := manager.Restore(snap); err != nil {
					return agent.CompletionAllow, err
				}
				if len(snap.Tasks) > 0 && !manager.AllComplete() {
					mark, _ := json.Marshal(snap.Tasks)
					diagnostic, err := w.recordDelegationNoProgress(ctx, id, delegationCompletionKind, "task_plan", delegationCompletionThreshold, "resume_work", string(mark))
					if err != nil {
						return agent.CompletionAllow, err
					}
					if diagnostic != nil {
						return agent.CompletionAllow, fmt.Errorf("%w: persisted task plan remains incomplete: %w", errWorkIncomplete, agent.ErrRetry)
					}
					a.Steer(summarizer.TagMessageDetails(
						ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Finish the persisted task plan using task tools before completing."}}},
						summarizer.OriginEnvelope{Origin: summarizer.OriginRuntimeSteer, Version: 1, Kind: "task_plan"},
					))
					return agent.CompletionContinue, nil
				}
				return w.completeEvidence(ctx, a, id)
			}})(a)
	}
}

func (w *Work) Charge(ctx context.Context, id string, tokens int64) error {
	root := id
	for i := 0; i <= w.MaxDepth; i++ {
		child, err := w.child(ctx, root)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		root = child.ParentID
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.budget == nil {
		w.budget = map[string]int64{}
	}
	used, ok := w.budget[root]
	if !ok {
		doc, err := w.Store.Get(ctx, "budgets", root)
		if err == nil {
			if err := json.Unmarshal(doc.Data, &used); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if w.MaxBudget > 0 && used+tokens > w.MaxBudget {
		return errWorkerBudget
	}
	used += tokens
	if err := w.Store.Put(ctx, "budgets", root, used); err != nil {
		return err
	}
	w.budget[root] = used
	return nil
}

func (w *Work) yield(id string) {
	w.mu.Lock()
	job := w.jobs[id]
	w.mu.Unlock()
	if job != nil && job.release != nil {
		job.release()
	}
}
func (w *Work) acquire(ctx context.Context, id string) error {
	w.mu.Lock()
	job := w.jobs[id]
	var f func(context.Context) error
	if job != nil {
		f = job.reacquire
	}
	w.mu.Unlock()
	if f != nil {
		return f(ctx)
	}
	return nil
}

func (w *Work) EnsurePlan(ctx context.Context, id, prompt string) error {
	return w.ensureInitialTask(ctx, id, taskmanager.Task{Name: "Complete the requested coding task", Description: prompt})
}

func (w *Work) ensureInitialTask(ctx context.Context, id string, task taskmanager.Task) error {
	w.taskMu.Lock()
	defer w.taskMu.Unlock()
	snap, err := w.Tasks(ctx, id)
	if err != nil {
		return err
	}
	if len(snap.Tasks) > 0 {
		return nil
	}
	manager := taskmanager.New()
	if _, err := manager.Create(task); err != nil {
		return err
	}
	return w.Store.Put(ctx, "tasks", id, manager.Snapshot())
}

func (w *Work) Descendant(ctx context.Context, id, parent string) bool {
	for depth := 0; depth <= w.MaxDepth; depth++ {
		child, err := w.child(ctx, id)
		if err != nil {
			return false
		}
		if child.ParentID == parent {
			return true
		}
		id = child.ParentID
	}
	return false
}

func (w *Work) completeEvidence(ctx context.Context, a *agent.Agent, id string) (agent.CompletionDecision, error) {
	children, err := w.Children(ctx, id)
	if err != nil {
		return agent.CompletionAllow, err
	}
	if len(children) == 0 {
		return agent.CompletionAllow, nil
	}
	type evidence struct {
		Status     string
		Error      string
		ID         string
		Checkpoint uint64
		Text       string
	}
	// Superseded output stays inspectable but must not re-enter the final synthesis.
	plan, err := w.GetDelegationPlan(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return agent.CompletionAllow, err
	}
	excluded := excludedDelegationChildIDs(plan)
	items := []evidence{}
	for _, child := range children {
		if excluded[child.ID] {
			continue
		}
		text := child.Outcome.Text
		if len(text) > 16384 {
			text = text[:16384] + " [truncated; inspect child session]"
		}
		items = append(items, evidence{Status: string(child.Status), Error: child.Error, ID: child.ID, Checkpoint: child.Outcome.Checkpoint, Text: text})
	}
	if len(items) == 0 {
		return agent.CompletionAllow, nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return agent.CompletionAllow, err
	}
	marker := fmt.Sprintf("Opera child evidence %x", sha256.Sum256(raw))
	snapshot := a.Snapshot()
	for _, message := range append(snapshot.Transcript, snapshot.PendingSteering...) {
		for _, block := range message.Content {
			if strings.Contains(block.Text, marker) {
				return agent.CompletionAllow, nil
			}
		}
	}
	a.Steer(summarizer.TagMessageDetails(
		ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: marker + "\nReview these durable child results before completing:\n" + string(raw)}}},
		summarizer.OriginEnvelope{Origin: summarizer.OriginRuntimeSteer, Version: 1, Kind: "child_evidence"},
	))
	return agent.CompletionContinue, nil
}

func excludedDelegationChildIDs(plan DelegationPlan) map[string]bool {
	ids := map[string]bool{}
	add := func(id string) {
		if id != "" {
			ids[id] = true
		}
	}
	for _, node := range plan.RejectedHistory {
		add(node.ChildID)
		for _, attempt := range node.History {
			add(attempt.ChildID)
		}
	}
	for _, node := range plan.Nodes {
		if node.State == "abandoned" {
			add(node.ChildID)
		}
		for _, attempt := range node.History {
			add(attempt.ChildID)
		}
	}
	return ids
}
