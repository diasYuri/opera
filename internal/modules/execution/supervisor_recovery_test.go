package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

type supervisorExecutionStore struct {
	ExecutionStore
	operations    []agent.OperationRecord
	operationsErr error
	snapshot      agent.Snapshot
	loadErr       error
	metadata      Metadata
}

type pendingAfterFirstReadStore struct {
	*supervisorExecutionStore
	targetRun string
	pending   agent.OperationRecord
	reads     int
}

func (s *pendingAfterFirstReadStore) Operations(ctx context.Context, runID string) ([]agent.OperationRecord, error) {
	if runID == s.targetRun {
		s.reads++
		if s.reads == 1 {
			return nil, nil
		}
		return []agent.OperationRecord{s.pending}, nil
	}
	return s.supervisorExecutionStore.Operations(ctx, runID)
}

func (s *supervisorExecutionStore) Operations(_ context.Context, runID string) ([]agent.OperationRecord, error) {
	var operations []agent.OperationRecord
	for _, operation := range s.operations {
		if operation.RunID == "" || operation.RunID == runID {
			operations = append(operations, operation)
		}
	}
	return operations, s.operationsErr
}

func (s *supervisorExecutionStore) Load(context.Context, string) (agent.Snapshot, error) {
	return s.snapshot, s.loadErr
}

func (s *supervisorExecutionStore) Read(context.Context, string, uint64) ([]agent.EventEnvelope, error) {
	return nil, nil
}

func (s *supervisorExecutionStore) GetMetadata(context.Context, string) (json.RawMessage, error) {
	return json.Marshal(s.metadata)
}

func (s *supervisorExecutionStore) PutMetadata(_ context.Context, _ string, raw json.RawMessage) error {
	return json.Unmarshal(raw, &s.metadata)
}

func (s *supervisorExecutionStore) CompleteOperation(_ context.Context, key string, response tools.ToolResponse, _ error) error {
	for i := range s.operations {
		if s.operations[i].IdempotencyKey == key {
			s.operations[i].Response = &response
			s.operations[i].State = agent.OperationCompleted
			return nil
		}
	}
	return errors.New("operation not found")
}

func stoppedRunningChild(t *testing.T, store *sqlite.Store, id string) Child {
	t.Helper()
	child := queuedChild(id)
	child.Status = ChildRunning
	child.attempt = 1
	child.owner = "former-process-owner"
	child.StartedAt = time.Now().UTC().Add(-time.Minute)
	if err := store.CAS(context.Background(), "children", id, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	return child
}

func TestSupervisorLockHelper(t *testing.T) {
	if os.Getenv("OPERA_SUPERVISOR_LOCK_HELPER") != "1" {
		return
	}
	ctx := context.Background()
	store, err := sqlite.Open(ctx, os.Getenv("OPERA_SUPERVISOR_LOCK_DB"), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	release, acquired, err := store.TryChildProcessLock(ctx, os.Getenv("OPERA_SUPERVISOR_LOCK_CHILD"))
	if err != nil || !acquired {
		t.Fatalf("acquire process lock: acquired=%v err=%v", acquired, err)
	}
	defer release()
	if err := os.WriteFile(os.Getenv("OPERA_SUPERVISOR_LOCK_READY"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	// Keep a live timer so the runtime cannot terminate this helper as deadlocked.
	time.Sleep(time.Minute)
	t.Fatal("parent did not terminate lock helper")
}

func startSupervisorLockOwner(t *testing.T, dbPath, childID string) func() {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSupervisorLockHelper$")
	cmd.Env = append(os.Environ(),
		"OPERA_SUPERVISOR_LOCK_HELPER=1",
		"OPERA_SUPERVISOR_LOCK_DB="+dbPath,
		"OPERA_SUPERVISOR_LOCK_CHILD="+childID,
		"OPERA_SUPERVISOR_LOCK_READY="+ready,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
	}
	t.Cleanup(stop)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			return stop
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("process-lock helper did not acquire the child lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRecoveryProofUsesActualProcessDeathBeforeCheckpoint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	child := stoppedRunningChild(t, store, "killed-before-checkpoint")

	stopOwner := startSupervisorLockOwner(t, dbPath, child.ID)

	service := &Service{Store: &supervisorExecutionStore{loadErr: agent.ErrStateNotFound}}
	work := NewWork(store, 1, 1)
	work.Service = service
	if err := work.Recover(ctx, child.ParentID); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildRunning || current.owner != child.owner {
		t.Fatalf("live process was treated as stopped: child=%+v err=%v", current, err)
	}
	stopOwner()

	recoverCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := work.Recover(recoverCtx, child.ParentID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("recovery should wait for persisted backoff: %v", err)
	}
	current, err = work.child(ctx, child.ID)
	if err != nil || current.Status != ChildInterrupted || current.owner != "" || current.retryCount != 1 || current.retryAt.IsZero() {
		t.Fatalf("dead process was not converted to a bounded retry: child=%+v err=%v", current, err)
	}
}

func TestStoppedChildWithPendingEffectIsBlockedInDoubt(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	child := stoppedRunningChild(t, store, "uncertain-effect")
	service := &Service{Store: &supervisorExecutionStore{
		operations: []agent.OperationRecord{{IdempotencyKey: "effect-1", State: agent.OperationPending}},
		loadErr:    agent.ErrStateNotFound,
	}}
	work := NewWork(store, 1, 1)
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, child.ID)
	stopOwner() // The durable pending-operation record represents an effect in flight at process death.
	if err := work.Recover(ctx, child.ParentID); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("pending external effect was not blocked: %v", err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildFailed || current.Outcome.ExitCode != 4 || current.Outcome.State != "in_doubt" {
		t.Fatalf("uncertain effect was not durably blocked: child=%+v err=%v", current, err)
	}
}

func TestRecoveryDoesNotRestartSupersededAttempt(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	old := queuedChild("superseded-child")
	old.Status = ChildInterrupted
	old.attempt = 2
	old.retryCount = 1
	old.retryAt = time.Now().UTC().Add(-time.Second)
	if err := store.CAS(ctx, "children", old.ID, 0, storedChild{Child: old}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: "parent", RootID: "parent", Decision: "delegate", Revision: 3,
		Nodes: []DelegationNode{{
			ID: "assignment", Objective: "Inspect the change", Deliverable: "Report evidence", Owner: "child",
			State: "running", Attempt: 2, ChildID: "current-child",
			History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", ChildID: old.ID}},
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "parent", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.mu.Lock()
	work.closed = true
	work.mu.Unlock()
	if err := work.Recover(ctx, "parent"); err != nil {
		t.Fatalf("recovery considered an archived attempt active: %v", err)
	}
	current, err := work.child(ctx, old.ID)
	if err != nil || current.Status != ChildInterrupted || current.attempt != old.attempt || current.retryCount != old.retryCount {
		t.Fatalf("superseded attempt changed during recovery: child=%+v err=%v", current, err)
	}
	if len(work.jobs) != 0 {
		t.Fatalf("recovery launched a superseded run: jobs=%d", len(work.jobs))
	}
}

func TestRecoveryPersistenceFailureDoesNotClaimStoppedChild(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := stoppedRunningChild(t, store, "operations-unavailable")
	injected := errors.New("operation table unavailable")
	service := &Service{Store: &supervisorExecutionStore{operationsErr: injected}}
	work := NewWork(store, 1, 1)
	work.Service = service
	err := work.Recover(ctx, child.ParentID)
	if !errors.Is(err, ErrExecutionInfrastructure) || !errors.Is(err, injected) {
		t.Fatalf("recovery error = %v, want an actionable infrastructure failure preserving the storage cause", err)
	}
	current, loadErr := work.child(ctx, child.ID)
	if loadErr != nil || current.Status != ChildRunning || current.owner != child.owner || current.attempt != child.attempt {
		t.Fatalf("storage failure changed child ownership: child=%+v err=%v", current, loadErr)
	}
	if len(work.jobs) != 0 {
		t.Fatalf("storage failure launched a child: jobs=%d", len(work.jobs))
	}
}

func TestRecoverChildRunsBlocksSiblingApprovalWhenArchivedEffectIsUncertain(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	archived := queuedChild("archived-pending-effect")
	archived.Status = ChildFailed
	archived.Outcome = Result{ID: archived.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", archived.ID, 0, storedChild{Child: archived}); err != nil {
		t.Fatal(err)
	}
	active := queuedChild("active-awaiting-approval")
	active.Status = ChildWaitingApproval
	active.Outcome = Result{ID: active.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "active-approval", Agent: active.ID}}
	if err := store.CAS(ctx, "children", active.ID, 0, storedChild{Child: active}); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: archived.ID, IdempotencyKey: "archived-effect", ToolName: "write_file", State: agent.OperationPending}}}
	plan := DelegationPlan{ParentID: archived.ParentID, RootID: archived.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
		ID: "archived", Owner: "child", State: "rejected", ChildID: archived.ID, Attempt: 1,
	}}}
	if err := store.Put(ctx, delegationPlanKind, archived.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 1)
	service.Work = work
	work.Service = service
	request := Request{Approve: "active-approval"}
	result, handled, err := service.recoverChildRuns(ctx, archived.ParentID, &request, Result{ID: archived.ParentID})
	if !handled || !errors.Is(err, agent.ErrOperationInDoubt) || result.ExitCode != 4 || result.State != "in_doubt" {
		t.Fatalf("tree uncertainty did not take precedence over sibling approval: result=%+v handled=%t err=%v", result, handled, err)
	}
	current, err := work.child(ctx, active.ID)
	if err != nil || current.Status != ChildWaitingApproval || current.attempt != active.attempt {
		t.Fatalf("sibling approval was applied before uncertainty was resolved: child=%+v err=%v", current, err)
	}
}

func TestRecoverChildRunsBlocksSiblingApprovalWhenArchivedGrandchildEffectIsUncertain(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	archived := queuedChild("archived-grandchild-parent")
	archived.Status = ChildFailed
	archived.Outcome = Result{ID: archived.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", archived.ID, 0, storedChild{Child: archived}); err != nil {
		t.Fatal(err)
	}
	grandchild := queuedChild("uncertain-grandchild")
	grandchild.ParentID = archived.ID
	grandchild.Request.ParentID = archived.ID
	grandchild.Depth = 2
	grandchild.Status = ChildFailed
	grandchild.Outcome = Result{ID: grandchild.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", grandchild.ID, 0, storedChild{Child: grandchild}); err != nil {
		t.Fatal(err)
	}
	active := queuedChild("active-grandchild-sibling-approval")
	active.Status = ChildWaitingApproval
	active.Outcome = Result{ID: active.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "active-grandchild-sibling-approval-id", Agent: active.ID}}
	if err := store.CAS(ctx, "children", active.ID, 0, storedChild{Child: active}); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: grandchild.ID, IdempotencyKey: "grandchild-effect", ToolName: "write_file", State: agent.OperationPending}}}
	plan := DelegationPlan{ParentID: archived.ParentID, RootID: archived.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
		ID: "archived", Owner: "child", State: "rejected", ChildID: archived.ID, Attempt: 1,
	}}}
	if err := store.Put(ctx, delegationPlanKind, archived.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 2)
	service.Work = work
	work.Service = service
	request := Request{Approve: "active-grandchild-sibling-approval-id"}
	result, handled, err := service.recoverChildRuns(ctx, archived.ParentID, &request, Result{ID: archived.ParentID})
	if !handled || !errors.Is(err, agent.ErrOperationInDoubt) || result.ExitCode != 4 || result.State != "in_doubt" {
		t.Fatalf("descendant uncertainty did not take precedence over sibling approval: result=%+v handled=%t err=%v", result, handled, err)
	}
	current, err := work.child(ctx, active.ID)
	if err != nil || current.Status != ChildWaitingApproval || current.attempt != active.attempt {
		t.Fatalf("sibling approval was applied before descendant uncertainty was resolved: child=%+v err=%v", current, err)
	}
}

func TestRecoverChildRunsWaitsForLiveGrandchildProcessBeforeClassifyingPendingEffect(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	archived := queuedChild("archived-live-grandchild-parent")
	archived.Status = ChildFailed
	archived.Outcome = Result{ID: archived.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", archived.ID, 0, storedChild{Child: archived}); err != nil {
		t.Fatal(err)
	}
	grandchild := queuedChild("live-pending-grandchild")
	grandchild.ParentID = archived.ID
	grandchild.Request.ParentID = archived.ID
	grandchild.Depth = 2
	grandchild.Status = ChildRunning
	grandchild.attempt = 1
	grandchild.owner = "live-grandchild-process"
	if err := store.CAS(ctx, "children", grandchild.ID, 0, storedChild{Child: grandchild}); err != nil {
		t.Fatal(err)
	}
	active := queuedChild("approval-blocked-by-live-grandchild")
	active.Status = ChildWaitingApproval
	active.Outcome = Result{ID: active.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "live-grandchild-blocker-approval", Agent: active.ID}}
	if err := store.CAS(ctx, "children", active.ID, 0, storedChild{Child: active}); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: grandchild.ID, IdempotencyKey: "live-grandchild-effect", ToolName: "write_file", State: agent.OperationPending}}}
	plan := DelegationPlan{ParentID: archived.ParentID, RootID: archived.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
		ID: "archived", Owner: "child", State: "rejected", ChildID: archived.ID, Attempt: 1,
	}}}
	if err := store.Put(ctx, delegationPlanKind, archived.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 2)
	service.Work = work
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, grandchild.ID)
	request := Request{Approve: "live-grandchild-blocker-approval"}
	result, handled, err := service.recoverChildRuns(ctx, archived.ParentID, &request, Result{ID: archived.ParentID})
	if !handled || !errors.Is(err, ErrChildrenPending) || errors.Is(err, agent.ErrOperationInDoubt) || result.ExitCode != 3 || result.State != "waiting_children" {
		t.Fatalf("live descendant was misclassified as stopped with an uncertain effect: result=%+v handled=%t err=%v", result, handled, err)
	}
	stopOwner()
	current, err := work.child(ctx, active.ID)
	if err != nil || current.Status != ChildWaitingApproval {
		t.Fatalf("sibling approval was applied while the descendant process was live: child=%+v err=%v", current, err)
	}
}

func TestRecoverChildRunsWaitsForCanceledChildProcessBeforeClassifyingPendingEffect(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	canceled := queuedChild("canceled-pending-child")
	canceled.Status = ChildCanceled
	canceled.ExplicitCancel = true
	canceled.Outcome = Result{ID: canceled.ID, State: "canceled", ExitCode: 130}
	if err := store.CAS(ctx, "children", canceled.ID, 0, storedChild{Child: canceled}); err != nil {
		t.Fatal(err)
	}
	active := queuedChild("approval-blocked-by-canceled-process")
	active.Status = ChildWaitingApproval
	active.Outcome = Result{ID: active.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "canceled-child-blocker-approval", Agent: active.ID}}
	if err := store.CAS(ctx, "children", active.ID, 0, storedChild{Child: active}); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: canceled.ID, IdempotencyKey: "canceled-pending-effect", ToolName: "write_file", State: agent.OperationPending}}}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 1)
	service.Work = work
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, canceled.ID)
	if err := work.Recover(ctx, canceled.ParentID); !errors.Is(err, ErrChildrenPending) {
		t.Fatalf("work recovery misclassified a canceled live child: %v", err)
	}
	request := Request{Approve: "canceled-child-blocker-approval"}
	result, handled, err := service.recoverChildRuns(ctx, canceled.ParentID, &request, Result{ID: canceled.ParentID})
	if !handled || !errors.Is(err, ErrChildrenPending) || errors.Is(err, agent.ErrOperationInDoubt) || result.ExitCode != 3 || result.State != "waiting_children" {
		t.Fatalf("pre-approval recovery misclassified a canceled live child: result=%+v handled=%t err=%v", result, handled, err)
	}
	stopOwner()
	current, err := work.child(ctx, active.ID)
	if err != nil || current.Status != ChildWaitingApproval {
		t.Fatalf("sibling approval was applied while the canceled child process was live: child=%+v err=%v", current, err)
	}
}

func TestRecoverChildRunsMapsRecoveryTimeBlockersAfterPreApprovalScan(t *testing.T) {
	for _, test := range []struct {
		name         string
		lockHeld     bool
		wantState    string
		wantExitCode int
		wantError    error
	}{
		{name: "live descendant", lockHeld: true, wantState: "waiting_children", wantExitCode: 3, wantError: ErrChildrenPending},
		{name: "stopped descendant", wantState: "in_doubt", wantExitCode: 4, wantError: agent.ErrOperationInDoubt},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), "records.db")
			store := openChildStore(t, ctx, dbPath)
			closeChildStoreOnCleanup(t, store)
			archived := queuedChild("late-pending-archived-parent")
			archived.Status = ChildFailed
			archived.Outcome = Result{ID: archived.ID, State: "in_doubt", ExitCode: 4}
			if err := store.CAS(ctx, "children", archived.ID, 0, storedChild{Child: archived}); err != nil {
				t.Fatal(err)
			}
			grandchild := queuedChild("late-pending-grandchild")
			grandchild.ParentID = archived.ID
			grandchild.Request.ParentID = archived.ID
			grandchild.Depth = 2
			grandchild.Status = ChildRunning
			grandchild.attempt = 1
			grandchild.owner = "late-pending-process"
			if err := store.CAS(ctx, "children", grandchild.ID, 0, storedChild{Child: grandchild}); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{ParentID: archived.ParentID, RootID: archived.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
				ID: "archived", Owner: "child", State: "rejected", ChildID: archived.ID, Attempt: 1,
			}}}
			if err := store.Put(ctx, delegationPlanKind, archived.ParentID, plan); err != nil {
				t.Fatal(err)
			}
			ledger := &pendingAfterFirstReadStore{
				supervisorExecutionStore: &supervisorExecutionStore{},
				targetRun:                grandchild.ID,
				pending:                  agent.OperationRecord{RunID: grandchild.ID, IdempotencyKey: "late-pending-effect", ToolName: "write_file", State: agent.OperationPending},
			}
			service := &Service{Store: ledger}
			work := NewWork(store, 1, 2)
			service.Work = work
			work.Service = service
			if test.lockHeld {
				startSupervisorLockOwner(t, dbPath, grandchild.ID)
			}
			request := Request{}
			result, handled, err := service.recoverChildRuns(ctx, archived.ParentID, &request, Result{ID: archived.ParentID})
			if !handled || !errors.Is(err, test.wantError) || result.State != test.wantState || result.ExitCode != test.wantExitCode {
				t.Fatalf("recovery-time blocker was reported incorrectly: result=%+v handled=%t err=%v", result, handled, err)
			}
			if ledger.reads < 2 {
				t.Fatalf("grandchild operation ledger was read %d times, want a pre-approval read followed by a recovery read", ledger.reads)
			}
		})
	}
}

func TestWorkRecoverScansLiveDescendantsBelowArchivedChildren(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	archived := queuedChild("archived-completed-effect-child")
	archived.Status = ChildFailed
	archived.Outcome = Result{ID: archived.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", archived.ID, 0, storedChild{Child: archived}); err != nil {
		t.Fatal(err)
	}
	grandchild := queuedChild("live-effect-below-archived-child")
	grandchild.ParentID = archived.ID
	grandchild.Request.ParentID = archived.ID
	grandchild.Depth = 2
	grandchild.Status = ChildRunning
	grandchild.attempt = 1
	grandchild.owner = "live-nested-process"
	if err := store.CAS(ctx, "children", grandchild.ID, 0, storedChild{Child: grandchild}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{ParentID: archived.ParentID, RootID: archived.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
		ID: "archived", Owner: "child", State: "rejected", ChildID: archived.ID, Attempt: 1,
	}}}
	if err := store.Put(ctx, delegationPlanKind, archived.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{
		{RunID: archived.ID, IdempotencyKey: "archived-completed-effect", ToolName: "write_file", State: agent.OperationCompleted},
		{RunID: grandchild.ID, IdempotencyKey: "nested-pending-effect", ToolName: "write_file", State: agent.OperationPending},
	}}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 2)
	service.Work = work
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, grandchild.ID)
	if err := work.Recover(ctx, archived.ID); !errors.Is(err, ErrChildrenPending) {
		t.Fatalf("immediate parent recovery missed its live descendant: %v", err)
	}
	if err := work.Recover(ctx, archived.ParentID); !errors.Is(err, ErrChildrenPending) {
		t.Fatalf("root recovery missed a live descendant below an archived child: %v", err)
	}
	stopOwner()
}

func TestFinalizePendingChildrenReturnsCurrentApprovalInsteadOfHistoricalApproval(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	historical := queuedChild("historical-finalization-approval")
	historical.Status = ChildWaitingApproval
	historical.CreatedAt = time.Now().UTC().Add(-time.Minute)
	historical.Outcome = Result{ID: historical.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "historical-finalization-approval-id", Agent: historical.ID}}
	if err := store.CAS(ctx, "children", historical.ID, 0, storedChild{Child: historical}); err != nil {
		t.Fatal(err)
	}
	current := queuedChild("current-finalization-approval")
	current.Status = ChildWaitingApproval
	current.Outcome = Result{ID: current.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: "current-finalization-approval-id", Agent: current.ID}}
	if err := store.CAS(ctx, "children", current.ID, 0, storedChild{Child: current}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{ParentID: historical.ParentID, RootID: historical.ParentID, Decision: "delegate", Revision: 3, RejectedHistory: []DelegationNode{{
		ID: "replaced", Owner: "child", State: "rejected", ChildID: "latest-finalization-attempt", Attempt: 2,
		History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", ChildID: historical.ID}},
	}}}
	if err := store.Put(ctx, delegationPlanKind, historical.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	ledger := &supervisorExecutionStore{}
	work := NewWork(store, 1, 1)
	service := &Service{Store: ledger, Records: store, Work: work}
	work.Service = service
	response := agent.RunResponse{Snapshot: agent.NewSnapshot(historical.ParentID, agent.AgentSnapshot{RunID: historical.ParentID})}
	result, err := service.finalizeRun(ctx, Result{ID: historical.ParentID}, Metadata{}, 0, response, ErrChildrenPending, nil, func() error { return nil })
	if err != nil || result.ExitCode != 3 || result.Approval == nil || result.Approval.ID != "current-finalization-approval-id" {
		t.Fatalf("finalization returned a historical approval: result=%+v err=%v", result, err)
	}
}

func TestResumeChildrenDoesNotRouteApprovalToHistoricalAttempt(t *testing.T) {
	for _, test := range []struct {
		name               string
		historicalApproval string
		currentApproval    string
		decision           string
	}{
		{name: "unique historical ID", historicalApproval: "historical-approval", currentApproval: "current-approval", decision: "historical-approval"},
		{name: "duplicate ID", historicalApproval: "shared-approval", currentApproval: "shared-approval"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
			closeChildStoreOnCleanup(t, store)
			historical := queuedChild("historical-approval-attempt")
			historical.Status = ChildWaitingApproval
			historical.Outcome = Result{ID: historical.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: test.historicalApproval, Agent: historical.ID}}
			if err := store.CAS(ctx, "children", historical.ID, 0, storedChild{Child: historical}); err != nil {
				t.Fatal(err)
			}
			active := queuedChild("current-approval-attempt")
			active.Status = ChildWaitingApproval
			active.Outcome = Result{ID: active.ID, State: "awaiting_approval", ExitCode: 3, Approval: &Approval{ID: test.currentApproval, Agent: active.ID}}
			if err := store.CAS(ctx, "children", active.ID, 0, storedChild{Child: active}); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{ParentID: historical.ParentID, RootID: historical.ParentID, Decision: "delegate", Revision: 3, RejectedHistory: []DelegationNode{{
				ID: "replaced", Owner: "child", State: "rejected", ChildID: "latest-rejected-attempt", Attempt: 2,
				History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", ChildID: historical.ID}},
			}}}
			if err := store.Put(ctx, delegationPlanKind, historical.ParentID, plan); err != nil {
				t.Fatal(err)
			}
			work := NewWork(store, 1, 1)
			service := &Service{Work: work, Store: &supervisorExecutionStore{loadErr: agent.ErrStateNotFound}}
			work.Service = service
			result, handled, err := service.resumeChildren(ctx, historical.ParentID, Request{Approve: test.decision})
			if err != nil || !handled || result.Approval == nil || result.Approval.ID != test.currentApproval || result.ExitCode != 3 {
				t.Fatalf("historical approval entered active routing: result=%+v handled=%t err=%v", result, handled, err)
			}
			current, err := work.child(ctx, historical.ID)
			if err != nil || current.Status != ChildWaitingApproval {
				t.Fatalf("historical approval attempt was consumed: child=%+v err=%v", current, err)
			}
		})
	}
}

func TestReconciledArchivedEffectUnblocksRootRecovery(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("archived-reconciled-effect")
	child.Status = ChildFailed
	child.Outcome = Result{ID: child.ID, State: "in_doubt", ExitCode: 4}
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	key := "archived-effect-reconcile"
	ledger := &supervisorExecutionStore{operations: []agent.OperationRecord{{RunID: child.ID, IdempotencyKey: key, ToolName: "write_file", State: agent.OperationPending}}}
	plan := DelegationPlan{ParentID: child.ParentID, RootID: child.ParentID, Decision: "local", Revision: 2, RejectedHistory: []DelegationNode{{
		ID: "archived", Owner: "child", State: "rejected", ChildID: child.ID, Attempt: 1,
	}}}
	if err := store.Put(ctx, delegationPlanKind, child.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: ledger}
	work := NewWork(store, 1, 1)
	service.Work = work
	work.Service = service
	if err := work.Recover(ctx, child.ParentID); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("pending archived effect did not block recovery: %v", err)
	}
	if err := RecordObservedOperation(ctx, ledger, key, "effect verified"); err != nil {
		t.Fatal(err)
	}
	if err := work.Recover(ctx, child.ParentID); err != nil {
		t.Fatalf("reconciled archived effect continued blocking recovery: %v", err)
	}
}

func TestRejectedNodeHistoryAttemptsAreExcludedFromActiveRecovery(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	earlier := queuedChild("earlier-rejected-attempt")
	earlier.Status = ChildInterrupted
	earlier.attempt = 1
	earlier.retryCount = 1
	earlier.retryAt = time.Now().UTC().Add(-time.Second)
	if err := store.CAS(ctx, "children", earlier.ID, 0, storedChild{Child: earlier}); err != nil {
		t.Fatal(err)
	}
	latest := queuedChild("latest-rejected-attempt")
	latest.Status = ChildCompleted
	if err := store.CAS(ctx, "children", latest.ID, 0, storedChild{Child: latest}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{
		ParentID: earlier.ParentID, RootID: earlier.ParentID, Decision: "delegate", Revision: 4,
		Nodes: []DelegationNode{{ID: "replacement", Objective: "Continue the assignment", Deliverable: "Report current findings", Owner: "parent", State: "running", Attempt: 3}},
		RejectedHistory: []DelegationNode{{
			ID: "replaced", Owner: "child", State: "rejected", Attempt: 2, ChildID: latest.ID, SupersededBy: "replacement",
			History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", ChildID: earlier.ID}},
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, earlier.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.mu.Lock()
	work.closed = true
	work.mu.Unlock()
	if err := work.Recover(ctx, earlier.ParentID); err != nil {
		t.Fatalf("rejected node history attempt entered active recovery: %v", err)
	}
	current, err := work.child(ctx, earlier.ID)
	if err != nil || current.Status != ChildInterrupted || current.attempt != earlier.attempt {
		t.Fatalf("earlier rejected attempt changed during recovery: child=%+v err=%v", current, err)
	}
}

func TestScheduledDelegationRecoveryErrorPreservesConflictAndRetryGuidance(t *testing.T) {
	conflict := scheduledDelegationRecoveryError(ErrDelegationPlanConflict)
	if !errors.Is(conflict, ErrDelegationPlanConflict) || errors.Is(conflict, ErrExecutionInfrastructure) || !strings.Contains(conflict.Error(), "retry resume") {
		t.Fatalf("delegation plan conflict error = %v", conflict)
	}
	injected := errors.New("records store unavailable")
	persistence := scheduledDelegationRecoveryError(delegationPersistenceError("load delegation plan", injected))
	if !errors.Is(persistence, injected) || !errors.Is(persistence, ErrExecutionInfrastructure) || !strings.Contains(persistence.Error(), "retry resume") {
		t.Fatalf("delegation persistence error = %v", persistence)
	}
	inactive := scheduledDelegationRecoveryError(errors.New("delegation parent execution is not active"))
	if errors.Is(inactive, ErrExecutionInfrastructure) || strings.Contains(inactive.Error(), "persistence error") || !strings.Contains(inactive.Error(), "delegation parent execution is not active") {
		t.Fatalf("inactive parent error received misleading persistence guidance: %v", inactive)
	}
}

func TestRecoveryDoesNotReportInactiveDelegationParentAsPersistenceFailure(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	plan := DelegationPlan{
		ParentID: "inactive-delegation-parent", RootID: "inactive-delegation-parent", Decision: "delegate", Revision: 1,
		Nodes: []DelegationNode{{ID: "reserved-child", Objective: "Inspect the change", Deliverable: "Report findings", Owner: "child", State: "pending"}},
	}
	if err := store.Put(ctx, delegationPlanKind, plan.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	err := work.Recover(ctx, plan.ParentID)
	if err == nil || errors.Is(err, ErrExecutionInfrastructure) || strings.Contains(err.Error(), "persistence error") || !strings.Contains(err.Error(), "delegation parent execution is not active") {
		t.Fatalf("inactive delegation parent error = %v", err)
	}
}

func TestExplicitCancellationDoesNotHidePendingEffect(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("canceled-with-uncertain-effect")
	child.Status = ChildCanceled
	child.ExplicitCancel = true
	child.Outcome = Result{ID: child.ID, State: "canceled", ExitCode: 130}
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: &supervisorExecutionStore{
		operations: []agent.OperationRecord{{IdempotencyKey: "effect-2", State: agent.OperationPending}},
	}}
	work := NewWork(store, 1, 1)
	work.Service = service
	if err := work.WaitChildren(ctx, child.ParentID); !errors.Is(err, agent.ErrOperationInDoubt) {
		t.Fatalf("explicit cancellation hid an uncertain effect: %v", err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildFailed || !current.ExplicitCancel || current.Outcome.ExitCode != 4 {
		t.Fatalf("uncertain effect was not durably retained after explicit cancellation: child=%+v err=%v", current, err)
	}
}

func TestCompletedCheckpointRepairsChildProjectionWithoutRerun(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	child := stoppedRunningChild(t, store, "completed-before-outcome")
	service := &Service{Store: &supervisorExecutionStore{snapshot: agent.Snapshot{
		RunID: child.ID, Version: 7, Status: agent.RunCompleted, Result: &agent.RunResult{},
	}}}
	work := NewWork(store, 1, 1)
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, child.ID)
	stopOwner() // The completed Y checkpoint represents a crash before Opera saved the child outcome.
	if err := work.Recover(ctx, child.ParentID); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildCompleted || current.attempt != child.attempt || current.Outcome.Checkpoint != 7 {
		t.Fatalf("completed checkpoint was not projected exactly once: child=%+v err=%v", current, err)
	}
	if len(work.jobs) != 0 {
		t.Fatalf("reconciliation launched a duplicate runner: jobs=%d", len(work.jobs))
	}
}

func TestInterruptedChildWithCompletedCheckpointDoesNotStartAnotherRun(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("interrupted-after-checkpoint")
	child.Status = ChildInterrupted
	child.attempt = 1
	child.retryCount = 1
	child.retryAt = time.Now().UTC().Add(-time.Second)
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: &supervisorExecutionStore{snapshot: agent.Snapshot{
		RunID: child.ID, Version: 11, Status: agent.RunCompleted, Result: &agent.RunResult{},
	}}}
	work := NewWork(store, 1, 1)
	work.Service = service
	if err := work.Wait(ctx, child.ID); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildCompleted || current.Outcome.Checkpoint != 11 {
		t.Fatalf("completed checkpoint on interrupted projection was not reconciled: child=%+v err=%v", current, err)
	}
	if len(work.jobs) != 0 {
		t.Fatalf("reconciliation launched a duplicate runner: jobs=%d", len(work.jobs))
	}
}

func TestStoppedChildRetainsItsApprovalInsteadOfRetrying(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "records.db")
	store := openChildStore(t, ctx, dbPath)
	closeChildStoreOnCleanup(t, store)
	child := stoppedRunningChild(t, store, "approval-before-outcome")
	pending := &agent.PendingApproval{
		Request:  policy.ApprovalRequest{ApprovalID: "approval-runtime-id", ToolName: "shell"},
		ToolCall: ai.ToolCall{ID: "tool-call-1", Name: "shell", Arguments: json.RawMessage(`{}`)},
	}
	service := &Service{
		Store: &supervisorExecutionStore{
			snapshot: agent.Snapshot{RunID: child.ID, Version: 9, Status: agent.RunWaitingApproval, Agent: agent.AgentSnapshot{PendingApproval: pending}},
			metadata: Metadata{TaskID: "task-1", SessionID: "session-1"},
		},
		Workspace: "workspace", Mode: "default",
	}
	work := NewWork(store, 1, 1)
	work.Service = service
	stopOwner := startSupervisorLockOwner(t, dbPath, child.ID)
	stopOwner() // The checkpoint contains approval state, but Opera had not saved the child projection.
	if err := work.Recover(ctx, child.ParentID); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildWaitingApproval || current.Outcome.ExitCode != 3 || current.Outcome.Approval == nil || current.Outcome.Approval.TaskID != "task-1" {
		t.Fatalf("approval was not retained for the original child: child=%+v err=%v", current, err)
	}
	metadata, err := service.Metadata(ctx, child.ID)
	if err != nil || metadata.Pending == nil || metadata.Pending.ID != current.Outcome.Approval.ID {
		t.Fatalf("recovered approval decision was not pinned to child metadata: pending=%+v err=%v", metadata.Pending, err)
	}
}

func TestChildRetryLimitBackoffAndInternalCodec(t *testing.T) {
	if got := childRetryDelay("child", 1); got < time.Second || got > 1200*time.Millisecond {
		t.Fatalf("first retry delay = %s, outside 1s plus bounded jitter", got)
	}
	if got := childRetryDelay("child", 2); got < 4*time.Second || got > 4800*time.Millisecond {
		t.Fatalf("second retry delay = %s, outside 4s plus bounded jitter", got)
	}
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("retry-exhausted")
	child.Status = ChildInterrupted
	child.retryCount = maxAutomaticChildRetries
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	if err := work.Recover(ctx, child.ParentID); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildFailed || current.retryCount != maxAutomaticChildRetries {
		t.Fatalf("retry limit was not enforced: child=%+v err=%v", current, err)
	}
	encoded, err := json.Marshal(storedChild{Child: current})
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	if _, ok := stored["retry_count"]; !ok {
		t.Fatal("retry count was not persisted in the internal record codec")
	}
	public, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	var visible map[string]json.RawMessage
	if err := json.Unmarshal(public, &visible); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"retry_count", "retry_at", "owner"} {
		if _, ok := visible[key]; ok {
			t.Errorf("internal supervisor field %q leaked into public child JSON", key)
		}
	}
}

func TestRecoverableFailureSchedulesPersistedAutomaticRetry(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("transient-provider-failure")
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	work.Service = &Service{Store: &supervisorExecutionStore{snapshot: agent.Snapshot{Status: agent.RunRecoverable}}}
	claim, err := work.claimChild(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: child.ID, State: string(agent.RunRecoverable), ExitCode: 1}, errors.New("temporary provider failure")); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildInterrupted || current.retryCount != 1 || current.retryAt.IsZero() {
		t.Fatalf("recoverable provider failure did not schedule retry: child=%+v err=%v", current, err)
	}

	deterministic := queuedChild("deterministic-resume-error")
	if err := store.CAS(ctx, "children", deterministic.ID, 0, storedChild{Child: deterministic}); err != nil {
		t.Fatal(err)
	}
	claim, err = work.claimChild(ctx, deterministic.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := work.finishClaim(claim, Result{ID: deterministic.ID, ExitCode: 1}, errors.New("checkpoint generation mismatch")); err != nil {
		t.Fatal(err)
	}
	deterministic, err = work.child(ctx, deterministic.ID)
	if err != nil || deterministic.Status != ChildFailed || deterministic.retryCount != 0 {
		t.Fatalf("deterministic error was retried from an old recoverable checkpoint: child=%+v err=%v", deterministic, err)
	}
}

func TestCloseCancelsQueuedChildAndReleasesProcessLock(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	work := NewWork(store, 1, 1)
	child := queuedChild("close-queued-child")
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	work.slots <- struct{}{} // Keep the admitted child queued until Close cancels its scope.
	parentCtx, cancelParent := context.WithCancel(ctx)
	if err := work.launch(parentCtx, child, false); err != nil {
		t.Fatal(err)
	}
	cancelParent()
	closeCtx, cancelClose := context.WithTimeout(ctx, time.Second)
	defer cancelClose()
	if err := work.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	current, err := work.child(ctx, child.ID)
	if err != nil || current.Status != ChildInterrupted || current.ExplicitCancel {
		t.Fatalf("shutdown cancellation was confused with user cancellation: child=%+v err=%v", current, err)
	}
	release, acquired, err := store.TryChildProcessLock(ctx, child.ID)
	if err != nil || !acquired {
		t.Fatalf("Close did not release process ownership after draining: acquired=%v err=%v", acquired, err)
	}
	release()
}

func TestQueuedChildCannotLaunchWhileProcessLockHeld(t *testing.T) {
	ctx := context.Background()
	store := openChildStore(t, ctx, filepath.Join(t.TempDir(), "records.db"))
	closeChildStoreOnCleanup(t, store)
	child := queuedChild("locked-queue")
	if err := store.CAS(ctx, "children", child.ID, 0, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	release, locked, err := store.TryChildProcessLock(ctx, child.ID)
	if err != nil || !locked {
		t.Fatalf("lock acquired=%v err=%v", locked, err)
	}
	defer release()
	w := NewWork(store, 1, 1)
	if err := w.launch(ctx, child, false); !errors.Is(err, ErrChildOwned) {
		t.Fatalf("launch with held lock: %v", err)
	}
	persisted, err := w.child(ctx, child.ID)
	if err != nil || persisted.Status != ChildQueued || persisted.attempt != child.attempt {
		t.Fatalf("contended launch changed claim: %v %v", persisted.Status, err)
	}
}
