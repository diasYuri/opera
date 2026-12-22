package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
)

const maxAutomaticChildRetries uint8 = 2

// o batman está aqui
func recoveryPersistenceError(operation string, err error) error {
	if err == nil || errors.Is(err, ErrExecutionInfrastructure) {
		return err
	}
	return fmt.Errorf("%w: %s: %w; recovery stopped, resolve the persistence error and retry resume", ErrExecutionInfrastructure, operation, err)
}

func childRetryDelay(id string, retry uint8) time.Duration {
	base := time.Second
	if retry >= 2 {
		base = 4 * time.Second
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", id, retry)))
	window := base / 5
	jitter := time.Duration(binary.BigEndian.Uint64(sum[:8]) % uint64(window+1))
	return base + jitter
}

func (w *Work) ensureRetryScheduled(ctx context.Context, child Child) (Child, error) {
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", child.ID)
		if err != nil {
			return Child{}, err
		}
		var current Child
		if err := jsonUnmarshalChild(doc.Data, &current); err != nil {
			return Child{}, err
		}
		if current.Status != ChildInterrupted || current.ExplicitCancel {
			return current, nil
		}
		if current.retryAt.IsZero() {
			if current.retryCount >= maxAutomaticChildRetries {
				current.Status = ChildFailed
				current.Error = "automatic recovery attempts exhausted"
				current.Outcome = Result{ID: current.ID, State: "recovery_blocked", ExitCode: 1, Checkpoint: current.Outcome.Checkpoint}
				current.FinishedAt = time.Now().UTC()
				current.owner = ""
			} else {
				current.retryCount++
				current.retryAt = time.Now().UTC().Add(childRetryDelay(current.ID, current.retryCount))
			}
			if err := w.casChild(ctx, current, doc.Version); errors.Is(err, records.ErrConflict) {
				continue
			} else if err != nil {
				return Child{}, err
			}
			return current, nil
		}
		return current, nil
	}
	return Child{}, records.ErrConflict
}

func (w *Work) waitForRetry(ctx context.Context, child Child) error {
	if child.retryAt.IsZero() {
		return nil
	}
	delay := time.Until(child.retryAt)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reconcileStoppedChild runs only while holding the OS process lock. It never
// replays an operation whose durable outcome is pending, and repairs a child
// record if Y completed before Opera persisted the projection.
func (w *Work) reconcileStoppedChild(ctx context.Context, child Child) (bool, error) {
	if w.Service == nil || w.Service.Store == nil {
		return false, errors.New("safe child recovery requires the execution store")
	}
	operations, err := w.Service.Store.Operations(ctx, child.ID)
	if err != nil {
		return false, recoveryPersistenceError("inspect child operations before recovery", err)
	}
	snapshot, err := w.Service.Store.Load(ctx, child.ID)
	hasSnapshot := err == nil
	if err != nil && !errors.Is(err, agent.ErrStateNotFound) {
		return false, recoveryPersistenceError("load child checkpoint before recovery", err)
	}
	if hasSnapshot && snapshot.Agent.PendingApproval != nil {
		for _, operation := range operations {
			if operation.State == agent.OperationPending {
				err := fmt.Errorf("operation %s has an uncertain effect while approval is pending", operation.IdempotencyKey)
				if persistErr := w.blockInDoubt(ctx, child, err); persistErr != nil {
					return false, errors.Join(err, persistErr)
				}
				return true, errors.Join(agent.ErrOperationInDoubt, err)
			}
		}
		metadata, err := w.Service.Metadata(ctx, child.ID)
		if err != nil {
			return false, fmt.Errorf("load child metadata for pending approval: %w", err)
		}
		approval, err := approvalFor(ctx, w.Service.Workspace, w.Service.Mode, snapshot.Agent.PendingApproval, w.Service.ReadApprovalFile)
		if err != nil {
			return false, fmt.Errorf("rebuild child approval after process stop: %w", err)
		}
		if approval != nil {
			approval.Agent = child.ID
			approval.TaskID = metadata.TaskID
		}
		metadata.Pending = approval
		if err := w.Service.saveMetadata(ctx, child.ID, metadata); err != nil {
			return false, fmt.Errorf("persist recovered child approval: %w", err)
		}
		result := Result{ID: child.ID, SessionID: metadata.SessionID, State: "awaiting_approval", ExitCode: 3, Checkpoint: snapshot.Version, Approval: approval}
		if err := w.finishClaim(child, result, nil); err != nil {
			return false, fmt.Errorf("reconcile child approval: %w", err)
		}
		return true, nil
	}
	if hasSnapshot && snapshot.Status == agent.RunWaitingApproval {
		return false, errors.New("waiting-approval child checkpoint is missing its pending approval")
	}
	for _, operation := range operations {
		if operation.State == agent.OperationPending {
			err := fmt.Errorf("operation %s has an uncertain effect; reconcile it explicitly before resume", operation.IdempotencyKey)
			if persistErr := w.blockInDoubt(ctx, child, err); persistErr != nil {
				return false, errors.Join(err, persistErr)
			}
			return true, errors.Join(agent.ErrOperationInDoubt, err)
		}
	}
	if !hasSnapshot {
		return false, nil // No checkpoint and no pending operation: initial run is safe.
	}
	if snapshot.Status != agent.RunCompleted {
		return false, nil
	}
	if snapshot.Result == nil {
		return false, errors.New("completed child checkpoint is missing its durable result")
	}
	result := resultFromSnapshot(snapshot)
	if result.ID == "" {
		result.ID = child.ID
	}
	if err := w.finishClaim(child, result, nil); err != nil {
		return false, fmt.Errorf("reconcile completed child checkpoint: %w", err)
	}
	return true, nil
}

func (w *Work) retryableCheckpoint(ctx context.Context, id string) (bool, error) {
	if w.Service == nil || w.Service.Store == nil {
		return false, nil
	}
	operations, err := w.Service.Store.Operations(ctx, id)
	if err != nil {
		return false, err
	}
	for _, operation := range operations {
		if operation.State == agent.OperationPending {
			return false, agent.ErrOperationInDoubt
		}
	}
	snapshot, err := w.Service.Store.Load(ctx, id)
	if errors.Is(err, agent.ErrStateNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return snapshot.IsRecoverable(), nil
}

func (w *Work) pendingChildOperation(ctx context.Context, id string) (bool, error) {
	if w.Service == nil || w.Service.Store == nil {
		return false, nil
	}
	operations, err := w.Service.Store.Operations(ctx, id)
	if err != nil {
		return false, err
	}
	for _, operation := range operations {
		if operation.State == agent.OperationPending {
			return true, nil
		}
	}
	return false, nil
}

func (w *Work) lockChildProcessForPendingEffect(ctx context.Context, child Child) (func(), bool, error) {
	if child.Status == ChildRunning {
		w.mu.Lock()
		job := w.jobs[child.ID]
		active := false
		if job != nil {
			select {
			case <-job.done:
				delete(w.jobs, child.ID)
			default:
				active = true
			}
		}
		w.mu.Unlock()
		if active {
			return nil, false, ErrChildrenPending
		}
	}
	release, acquired, err := w.tryChildProcessLock(ctx, child.ID)
	if err != nil {
		return nil, false, fmt.Errorf("acquire child process lock before recovery: %w", err)
	}
	if !acquired {
		if !w.hasChildProcessLocker() {
			return nil, false, errors.New("safe child recovery requires a process-lock-capable persistence adapter")
		}
		return nil, false, ErrChildrenPending
	}
	if release == nil {
		release = func() {}
	}
	return release, true, nil
}

func (w *Work) blockStoppedPendingChild(ctx context.Context, child Child) error {
	if !w.hasChildProcessLocker() {
		return errors.Join(agent.ErrOperationInDoubt, errors.New("durable in_doubt projection requires a process-lock-capable adapter"))
	}
	release, acquired, err := w.lockChildProcessForPendingEffect(ctx, child)
	if err != nil {
		return err
	}
	if !acquired {
		return ErrChildrenPending
	}
	defer release()
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", child.ID)
		if err != nil {
			return err
		}
		var current Child
		if err := json.Unmarshal(doc.Data, &current); err != nil {
			return err
		}
		if current.attempt != child.attempt || current.Status == ChildRunning {
			return ErrChildOwned
		}
		if current.Outcome.ExitCode == 4 {
			return nil
		}
		current.Status = ChildFailed
		current.Error = "a child operation has an uncertain effect; reconcile it explicitly before resume"
		current.Outcome = Result{ID: current.ID, State: "in_doubt", ExitCode: 4, Checkpoint: current.Outcome.Checkpoint}
		current.FinishedAt = time.Now().UTC()
		current.owner = ""
		if err := w.casChild(ctx, current, doc.Version); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return err
		}
		return nil
	}
	return records.ErrConflict
}

func (w *Work) pendingChildRecoveryResult(ctx context.Context, child Child) error {
	err := w.blockStoppedPendingChild(ctx, child)
	if err == nil {
		return agent.ErrOperationInDoubt
	}
	if errors.Is(err, ErrChildrenPending) || errors.Is(err, ErrChildOwned) {
		return ErrChildrenPending
	}
	if errors.Is(err, agent.ErrOperationInDoubt) {
		return err
	}
	return errors.Join(agent.ErrOperationInDoubt, err)
}

func (w *Work) supersededDelegationChildren(ctx context.Context, parent string) (map[string]struct{}, error) {
	plan, err := w.GetDelegationPlan(ctx, parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	active := make(map[string]struct{}, len(plan.Nodes))
	for _, node := range plan.Nodes {
		if node.Owner == "child" && node.ChildID != "" {
			active[node.ChildID] = struct{}{}
		}
	}
	superseded := make(map[string]struct{})
	for _, node := range plan.Nodes {
		collectDelegationNodeChildIDs(node, superseded)
	}
	for _, node := range plan.RejectedHistory {
		collectDelegationNodeChildIDs(node, superseded)
	}
	for id := range active {
		delete(superseded, id)
	}
	return superseded, nil
}

func collectDelegationNodeChildIDs(node DelegationNode, ids map[string]struct{}) {
	if node.ChildID != "" {
		ids[node.ChildID] = struct{}{}
	}
	for _, attempt := range node.History {
		if attempt.ChildID != "" {
			ids[attempt.ChildID] = struct{}{}
		}
	}
}

func (w *Work) recoveryTree(ctx context.Context, root string) ([]Child, map[string]struct{}, error) {
	parents := []string{root}
	visited := map[string]struct{}{root: {}}
	children := make([]Child, 0)
	for i := 0; i < len(parents); i++ {
		direct, err := w.Children(ctx, parents[i])
		if err != nil {
			return nil, nil, err
		}
		for _, child := range direct {
			if _, exists := visited[child.ID]; exists {
				continue
			}
			visited[child.ID] = struct{}{}
			children = append(children, child)
			parents = append(parents, child.ID)
		}
	}
	superseded := make(map[string]struct{})
	for _, parent := range parents {
		ids, err := w.supersededDelegationChildren(ctx, parent)
		if err != nil {
			return nil, nil, err
		}
		for id := range ids {
			superseded[id] = struct{}{}
		}
	}
	return children, superseded, nil
}

func (w *Work) checkRecoveryBlockers(ctx context.Context, parent string) error {
	children, superseded, err := w.recoveryTree(ctx, parent)
	if err != nil {
		return recoveryPersistenceError("inspect the child tree before approval recovery", err)
	}
	for _, child := range children {
		if child.Depth > w.MaxDepth {
			return errors.New("persisted child exceeds current depth limit")
		}
		pending, err := w.pendingChildOperation(ctx, child.ID)
		if err != nil {
			return recoveryPersistenceError("inspect child operation before approval recovery", err)
		}
		if pending {
			release, _, lockErr := w.lockChildProcessForPendingEffect(ctx, child)
			if lockErr != nil {
				return lockErr
			}
			release()
			return agent.ErrOperationInDoubt
		}
		if child.Outcome.ExitCode == 4 {
			if _, archived := superseded[child.ID]; !archived {
				return agent.ErrOperationInDoubt
			}
		}
	}
	return nil
}

func (w *Work) recoverTreeBlockers(ctx context.Context, children []Child, superseded map[string]struct{}) error {
	for _, child := range children {
		if child.Depth > w.MaxDepth {
			return errors.New("persisted child exceeds current depth limit")
		}
		pending, err := w.pendingChildOperation(ctx, child.ID)
		if err != nil {
			return recoveryPersistenceError("inspect child operation before recovery", err)
		}
		if pending {
			if child.Status == ChildRunning {
				release, locked, lockErr := w.lockChildProcessForPendingEffect(ctx, child)
				if lockErr != nil {
					return lockErr
				}
				if !locked {
					return ErrChildrenPending
				}
				completed, reconcileErr := w.reconcileStoppedChild(ctx, child)
				release()
				if errors.Is(reconcileErr, agent.ErrOperationInDoubt) {
					return reconcileErr
				}
				if reconcileErr != nil {
					return reconcileErr
				}
				if !completed {
					return ErrChildrenPending
				}
				return agent.ErrOperationInDoubt
			}
			return w.pendingChildRecoveryResult(ctx, child)
		}
		if _, archived := superseded[child.ID]; archived {
			continue
		}
		if child.Outcome.ExitCode == 4 {
			return agent.ErrOperationInDoubt
		}
	}
	return nil
}

func resultFromSnapshot(snapshot agent.Snapshot) Result {
	result := Result{ID: snapshot.RunID, SessionID: snapshot.SessionID, State: string(snapshot.Status), Checkpoint: snapshot.Version}
	if snapshot.Result == nil {
		return result
	}
	if snapshot.Result.Error != nil {
		result.State = "failed"
		result.ExitCode = 1
	}
	result.Text = lastText(snapshot.Result.Messages)
	for i := len(snapshot.Result.Messages) - 1; i >= 0; i-- {
		if snapshot.Result.Messages[i].Role == ai.RoleUser {
			break
		}
		if snapshot.Result.Messages[i].Role == ai.RoleAssistant {
			result.StructuredOutput = append(result.StructuredOutput[:0], snapshot.Result.Messages[i].StructuredOutput...)
			break
		}
	}
	return result
}

func (w *Work) blockInDoubt(ctx context.Context, child Child, cause error) error {
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", child.ID)
		if err != nil {
			return err
		}
		var current Child
		if err := jsonUnmarshalChild(doc.Data, &current); err != nil {
			return err
		}
		if current.attempt != child.attempt || current.owner != child.owner || current.Status != ChildRunning {
			return ErrChildOwned
		}
		current.Status = ChildFailed
		current.Error = cause.Error()
		current.Outcome = Result{ID: current.ID, State: "in_doubt", ExitCode: 4, Checkpoint: current.Outcome.Checkpoint}
		current.FinishedAt = time.Now().UTC()
		current.owner = ""
		if err := w.casChild(ctx, current, doc.Version); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return err
		}
		return nil
	}
	return records.ErrConflict
}

func (w *Work) markStoppedInterrupted(ctx context.Context, child Child) (Child, error) {
	for range 8 {
		doc, err := w.Store.Get(ctx, "children", child.ID)
		if err != nil {
			return Child{}, err
		}
		var current Child
		if err := jsonUnmarshalChild(doc.Data, &current); err != nil {
			return Child{}, err
		}
		if current.Status != ChildRunning || current.attempt != child.attempt || current.owner != child.owner {
			return Child{}, ErrChildOwned
		}
		if current.ExplicitCancel {
			return current, context.Canceled
		}
		if current.retryCount >= maxAutomaticChildRetries {
			current.Status = ChildFailed
			current.Error = "automatic recovery attempts exhausted after process stop"
			current.Outcome = Result{ID: current.ID, State: "recovery_blocked", ExitCode: 1, Checkpoint: current.Outcome.Checkpoint}
			current.FinishedAt = time.Now().UTC()
			current.owner = ""
		} else {
			current.Status = ChildInterrupted
			current.owner = ""
			current.retryCount++
			current.retryAt = time.Now().UTC().Add(childRetryDelay(current.ID, current.retryCount))
			current.Outcome = Result{ID: current.ID, State: "interrupted", ExitCode: 130, Checkpoint: current.Outcome.Checkpoint}
		}
		if err := w.casChild(ctx, current, doc.Version); errors.Is(err, records.ErrConflict) {
			continue
		} else if err != nil {
			return Child{}, err
		}
		return current, nil
	}
	return Child{}, records.ErrConflict
}

func jsonUnmarshalChild(data []byte, child *Child) error {
	return json.Unmarshal(data, child)
}
