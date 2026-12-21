package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/tools"
)

func TestPlanTransitionReturnsLifecycleAppendFailure(t *testing.T) {
	ctx := context.Background()
	store := &failingLifecycleRecords{delegationMemoryRecords: newDelegationMemoryRecords()}
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{{ID: "node", Owner: "child", State: "review", Attempt: 1}}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	if err := work.ensureDelegationEventTrail(ctx, plan); err != nil {
		t.Fatal(err)
	}
	store.failTrail = true
	store.failErr = errors.New("event trail write unavailable")
	if _, err := work.updateDelegationPlan(ctx, "root", func(current *DelegationPlan) error {
		current.Nodes[0].State = "accepted"
		current.Nodes[0].Evidence = "verified"
		return nil
	}); !errors.Is(err, store.failErr) {
		t.Fatalf("accepted transition hid lifecycle append failure: %v", err)
	}
	unchanged, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Nodes[0].State != "review" {
		t.Fatalf("plan committed despite lifecycle append failure: %+v", unchanged.Nodes[0])
	}
	store.failTrail = false
	if _, err := work.updateDelegationPlan(ctx, "root", func(current *DelegationPlan) error {
		current.Nodes[0].State = "accepted"
		current.Nodes[0].Evidence = "verified"
		return nil
	}); err != nil {
		t.Fatalf("retry after trail recovery failed: %v", err)
	}
	committed, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if committed.Nodes[0].State != "accepted" {
		t.Fatalf("retry did not commit accepted transition: %+v", committed.Nodes[0])
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "assignment_accepted" && event.NodeID == "node" {
			return
		}
	}
	t.Fatalf("accepted retry did not record assignment_accepted: %+v", events)
}

func TestSQLitePlanTransitionFailureRollsBackPlanAndRetryRecordsEvent(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/records.db"
	store, err := sqlite.Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{{ID: "node", Owner: "child", State: "review", Attempt: 1}}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	if err := work.ensureDelegationEventTrail(ctx, plan); err != nil {
		t.Fatal(err)
	}
	faultDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = faultDB.Close() }()
	if _, err := faultDB.ExecContext(ctx, "CREATE TRIGGER fail_trail_update BEFORE UPDATE ON opera_documents WHEN NEW.bucket = 'delegation_lifecycle_events' BEGIN SELECT RAISE(ABORT, 'injected trail failure'); END"); err != nil {
		t.Fatal(err)
	}
	update := func(current *DelegationPlan) error {
		current.Nodes[0].State = "accepted"
		current.Nodes[0].Evidence = "verified"
		return nil
	}
	if _, err := work.updateDelegationPlan(ctx, "root", update); err == nil {
		t.Fatal("expected injected SQLite trail failure")
	}
	unchanged, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Nodes[0].State != "review" {
		t.Fatalf("SQLite plan committed despite trail failure: %+v", unchanged.Nodes[0])
	}
	if _, err := faultDB.ExecContext(ctx, "DROP TRIGGER fail_trail_update"); err != nil {
		t.Fatal(err)
	}
	if _, err := work.updateDelegationPlan(ctx, "root", update); err != nil {
		t.Fatalf("SQLite retry failed after trigger removal: %v", err)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "assignment_accepted" && event.NodeID == "node" {
			return
		}
	}
	t.Fatalf("SQLite retry did not record assignment_accepted: %+v", events)
}

type concurrentTrailOnceRecords struct {
	*delegationMemoryRecords
	injected bool
	work     *Work
}

func (s *concurrentTrailOnceRecords) CASBatch(ctx context.Context, writes []records.CASWrite) error {
	if !s.injected {
		s.injected = true
		if err := s.work.recordDelegationLifecycleEvent(ctx, "root", "", "root", "recovery_started", "resume_requested", 0, 0, 0); err != nil {
			return err
		}
	}
	return s.delegationMemoryRecords.CASBatch(ctx, writes)
}

func TestReviseDelegationPlanRetriesAfterTrailConflict(t *testing.T) {
	ctx := context.Background()
	base := newDelegationMemoryRecords()
	store := &concurrentTrailOnceRecords{delegationMemoryRecords: base}
	workspace := t.TempDir()
	initial := DelegationPlan{
		Workspace: workspace, RootID: "root", ParentID: "root", Revision: 1, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "a", Owner: "parent", State: "pending", Attempt: 1}},
	}
	if err := base.Put(ctx, delegationPlanKind, "root", initial); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	store.work = work
	if err := work.ensureDelegationEventTrail(ctx, initial); err != nil {
		t.Fatal(err)
	}
	proposed := DelegationPlan{
		Workspace: workspace, RootID: "root", ParentID: "root", Revision: 1, Decision: "delegate",
		Nodes: []DelegationNode{{ID: "a", Owner: "parent", State: "pending", Attempt: 1}, {ID: "b", Owner: "parent", State: "pending", Attempt: 1}},
	}
	revised, err := work.reviseDelegationPlan(ctx, proposed)
	if err != nil {
		t.Fatalf("reviseDelegationPlan failed after concurrent trail append: %v", err)
	}
	if revised.Revision != 2 || proposed.Revision != 1 {
		t.Fatalf("unexpected revisions: revised=%d proposed=%d", revised.Revision, proposed.Revision)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var sawRecovery bool
	for _, event := range events {
		if event.Type == "recovery_started" {
			sawRecovery = true
		}
	}
	if !sawRecovery {
		t.Fatalf("concurrent lifecycle event missing after retry: %+v", events)
	}
}

type casOnlyRecords struct {
	inner *delegationMemoryRecords
}

func (s *casOnlyRecords) Get(ctx context.Context, bucket, key string) (records.Document, error) {
	return s.inner.Get(ctx, bucket, key)
}

func (s *casOnlyRecords) List(ctx context.Context, bucket string) ([]records.Document, error) {
	return s.inner.List(ctx, bucket)
}

func (s *casOnlyRecords) Put(ctx context.Context, bucket, key string, value any) error {
	return s.inner.Put(ctx, bucket, key, value)
}

func (s *casOnlyRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	return s.inner.CAS(ctx, bucket, key, version, value)
}

func TestPlanTransitionRequiresAtomicBatchCAS(t *testing.T) {
	ctx := context.Background()
	base := newDelegationMemoryRecords()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{{ID: "node", Owner: "child", State: "review", Attempt: 1}}}
	if err := base.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(&casOnlyRecords{inner: base}, 1, 1)
	if _, err := work.updateDelegationPlan(ctx, "root", func(current *DelegationPlan) error {
		current.Nodes[0].State = "accepted"
		return nil
	}); err == nil {
		t.Fatal("expected non-batching store to be rejected")
	}
	unchanged, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Nodes[0].State != "review" {
		t.Fatalf("non-batching store committed transition: %+v", unchanged.Nodes[0])
	}
}

func TestLegacyEventInitializationPreservesReportedCursor(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := json.RawMessage(`{"parent_id":"root","root_id":"root","workspace":"/workspace","revision":2,"decision":"delegate","nodes":[],"lifecycle_events":[{"sequence":1,"plan_id":"root","plan_revision":2,"run_id":"root","type":"unsupported_legacy_type","code":"legacy_code"},{"sequence":2,"plan_id":"root","plan_revision":2,"run_id":"root","type":"plan_decided","code":"decision_delegate"}]}`)
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	if err := work.recordDelegationLifecycleEvent(ctx, "root", "", "root", "recovery_started", "resume_requested", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	service := inspectionTestService(store, work)
	raw, err := service.InspectRecords(ctx, "root", "delegation-events", InspectFilter{After: 2, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var events []DelegationLifecycleEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "recovery_started" && event.Sequence > 2 {
			return
		}
	}
	t.Fatalf("new event did not advance the reported legacy cursor: %s", raw)
}

func TestCanceledSQLiteChildWaitPersistsResolution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	path := t.TempDir() + "/records.db"
	store, err := sqlite.Open(context.Background(), path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{{ID: "node", Owner: "child", State: "running", ChildID: "child-run", Attempt: 1}}}
	if err := store.Put(context.Background(), delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "children", "child-run", Child{ID: "child-run", ParentID: "root", Status: ChildRunning}); err != nil {
		t.Fatal(err)
	}
	waitStore := &cancelOnWaitStartStore{Store: store, cancel: cancel}
	work := NewWork(waitStore, 1, 1)
	if err := work.ensureDelegationEventTrail(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	err = work.waitChildWithEvents(ctx, "root", "child-run")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait returned %v", err)
	}
	events, err := work.DelegationEvents(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	var started, resolved bool
	for _, event := range events {
		started = started || event.Type == "wait_started" && event.RunID == "child-run"
		resolved = resolved || event.Type == "wait_resolved" && event.Code == "wait_canceled" && event.RunID == "child-run"
	}
	if !started || !resolved {
		t.Fatalf("canceled SQLite wait left an unmatched lifecycle start: %+v", events)
	}
}

func TestReplannedBlockedDependentKeepsLifecycleIdentity(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "optional", Owner: "parent", Optional: true, State: "pending", Attempt: 1},
		{ID: "dependent", Owner: "child", State: "pending", Attempt: 1, DependsOn: []string{"optional"}},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	service := &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}, Guard: &Guard{}}
	service.Guard.SetDelegationMode("root", delegationPlanned)
	work.Service = service
	if _, err := work.CloseDelegationNode(ctx, "root", "optional", 1, 1, "No longer needed"); err != nil {
		t.Fatal(err)
	}
	if _, err := work.updateDelegationPlan(ctx, "root", func(current *DelegationPlan) error {
		current.Nodes = current.Nodes[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var blockedNode string
	var revised DelegationLifecycleEvent
	for _, event := range events {
		if event.Type == "assignment_blocked" && event.Code == "dependency_abandoned" {
			blockedNode = event.NodeID
		}
		if event.Type == "assignment_resolved" && event.Code == "dependency_revised" {
			revised = event
		}
	}
	if blockedNode != "dependent" || revised.NodeID != blockedNode {
		t.Fatalf("revised dependency lost blocked identity: blocked=%q revised=%+v events=%+v", blockedNode, revised, events)
	}
}

type failingLifecycleRecords struct {
	*delegationMemoryRecords
	failTrail bool
	failErr   error
}

func (s *failingLifecycleRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if s.failTrail && bucket == delegationEventTrailKind {
		return s.failErr
	}
	return s.delegationMemoryRecords.CAS(ctx, bucket, key, version, value)
}

func (s *failingLifecycleRecords) CASBatch(ctx context.Context, writes []records.CASWrite) error {
	if s.failTrail {
		for _, write := range writes {
			if write.Bucket == delegationEventTrailKind {
				return s.failErr
			}
		}
	}
	return s.delegationMemoryRecords.CASBatch(ctx, writes)
}

type cancelOnWaitStartStore struct {
	*sqlite.Store
	cancel context.CancelFunc
}

func (s *cancelOnWaitStartStore) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	err := s.Store.CAS(ctx, bucket, key, version, value)
	if err != nil || bucket != delegationEventTrailKind {
		return err
	}
	trail, ok := value.(delegationEventTrail)
	if !ok {
		return nil
	}
	for _, raw := range trail.Events {
		var event DelegationLifecycleEvent
		if json.Unmarshal(raw, &event) == nil && event.Type == "wait_started" {
			s.cancel()
			break
		}
	}
	return nil
}

func TestMalformedLifecycleRowDoesNotBreakPlanOrInspection(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := json.RawMessage(`{"parent_id":"root","root_id":"root","workspace":"/workspace","revision":2,"decision":"delegate","nodes":[],"lifecycle_events":[{"sequence":1,"plan_id":"root","plan_revision":2,"run_id":"root","type":"recovery_started","code":"resume_requested","at":"credential-secret prompt-secret","attempt":"private-message-secret"}]}`)
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	trail := json.RawMessage(`{"next_sequence":1,"events":[{"sequence":1,"plan_id":"root","plan_revision":2,"run_id":"root","type":"recovery_started","code":"resume_requested","at":"api-key-secret private prompt text","attempt":"child-message-private"}]}`)
	if err := store.Put(ctx, delegationEventTrailKind, "root", trail); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	if _, err := work.GetDelegationPlan(ctx, "root"); err != nil {
		t.Fatalf("malformed lifecycle row broke plan loading: %v", err)
	}
	service := inspectionTestService(store, work)
	for _, kind := range []string{"events", "operations"} {
		if _, err := service.InspectRecords(ctx, "root", kind, InspectFilter{Limit: 10}); err != nil {
			t.Fatalf("malformed lifecycle row broke sessions %s: %v", kind, err)
		}
	}
	raw, err := service.InspectRecords(ctx, "root", "delegation-events", InspectFilter{Limit: 10})
	if err != nil {
		t.Fatalf("malformed lifecycle row broke delegation inspection: %v", err)
	}
	for _, secret := range []string{"credential-secret", "prompt-secret", "private-message-secret", "api-key-secret", "private prompt text", "child-message-private"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("malformed lifecycle diagnostic exposed %q: %s", secret, raw)
		}
	}
}

func TestInspectAndExportDoNotBackfillSessionIndex(t *testing.T) {
	ctx := context.Background()
	store := &countingInspectionRecords{Records: newDelegationMemoryRecords()}
	service := inspectionTestService(store, NewWork(store, 1, 1))
	if _, err := service.Inspect(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Export(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	if store.puts != 0 {
		t.Fatalf("inspection wrote %d records while session index was missing", store.puts)
	}
	if _, err := store.Get(ctx, "sessions", "root"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("inspection created a missing session index: err=%v", err)
	}
}

func TestWaitEventsResolveReplannedAttemptAndWaitAll(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := DelegationPlan{
		ParentID: "root", Revision: 4, Decision: "delegate",
		RejectedHistory: []DelegationNode{{ID: "old-node", Owner: "child", State: "rejected", ChildID: "old-run", Attempt: 2}},
		Nodes:           []DelegationNode{{ID: "new-node", Owner: "child", State: "running", ChildID: "new-run", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "children", "old-run", Child{ID: "old-run", ParentID: "root", Status: ChildCompleted}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "children", "new-run", Child{ID: "new-run", ParentID: "root", Status: ChildCompleted}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 2, 1)
	if err := work.recordDelegationLifecycleEvent(ctx, "root", "", "old-run", "wait_started", "child_wait", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	if _, err := registry.Handle(ctx, tools.ToolRequest{RunID: "root", Name: "subagent_wait", Arguments: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var oldAttempt, waitAllStarted, waitAllResolved bool
	for _, event := range events {
		oldAttempt = oldAttempt || event.Type == "wait_started" && event.NodeID == "old-node" && event.Attempt == 2 && event.RunID == "old-run"
		waitAllStarted = waitAllStarted || event.Type == "wait_started" && event.NodeID == "new-node" && event.RunID == "new-run"
		waitAllResolved = waitAllResolved || event.Type == "wait_resolved" && event.NodeID == "new-node" && event.RunID == "new-run"
	}
	if !oldAttempt || !waitAllStarted || !waitAllResolved {
		t.Fatalf("wait lifecycle was not correlated for archived attempts and wait-all: %+v", events)
	}
}

func TestClosingOptionalDependencyEmitsDependentBlockAndResolution(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "optional", Owner: "parent", Optional: true, State: "pending", Attempt: 1},
		{ID: "dependent", Owner: "child", State: "pending", Attempt: 1, DependsOn: []string{"optional"}},
	}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	service := &Service{Workspace: t.TempDir(), Store: &supervisorExecutionStore{}, Guard: &Guard{}}
	service.Guard.SetDelegationMode("root", delegationPlanned)
	work.Service = service
	if _, err := work.CloseDelegationNode(ctx, "root", "optional", 1, 1, "No longer needed"); err != nil {
		t.Fatal(err)
	}
	if _, err := work.updateDelegationPlan(ctx, "root", func(current *DelegationPlan) error {
		current.Nodes[1].DependsOn = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var blocked, resolved bool
	for _, event := range events {
		blocked = blocked || event.Type == "assignment_blocked" && event.Code == "dependency_abandoned" && event.NodeID == "dependent"
		resolved = resolved || event.Type == "assignment_resolved" && event.Code == "dependency_unblocked" && event.NodeID == "dependent"
	}
	if !blocked || !resolved {
		t.Fatalf("dependent block lifecycle was incomplete: %+v", events)
	}
}

func TestNoProgressDiagnosticDoesNotAdvanceDurableEventCursor(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := DelegationPlan{ParentID: "root", Revision: 2, Decision: "delegate", LifecycleEvents: json.RawMessage(`[{"sequence":1,"plan_id":"root","plan_revision":2,"run_id":"root","type":"plan_decided","code":"decision_delegate"},{"sequence":2,"plan_id":"root","plan_revision":2,"run_id":"root","type":"assignment_admitted","code":"owner_child","node_id":"node"}]`)}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationProgressBucket, "root", map[string]any{"kind": "repeated_error", "count": 2, "threshold": 2}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	before, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var diagnosticSequence uint64
	for _, event := range before {
		if event.Type == "no_progress" {
			diagnosticSequence = event.Sequence
		}
	}
	if err := work.recordDelegationLifecycleEvent(ctx, "root", "", "root", "recovery_started", "resume_requested", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	service := inspectionTestService(store, work)
	raw, err := service.InspectRecords(ctx, "root", "delegation-events", InspectFilter{After: diagnosticSequence, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var events []DelegationLifecycleEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == "recovery_started" {
			return
		}
	}
	t.Fatalf("durable recovery event was skipped after synthetic cursor %d: %s", diagnosticSequence, raw)
}

func TestConcurrentSQLiteLifecycleAppendsAreContiguous(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/records.db"
	store, err := sqlite.Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	plan := DelegationPlan{ParentID: "root", Revision: 1, Decision: "delegate", Nodes: []DelegationNode{{ID: "node", Owner: "child", State: "running", ChildID: "child-run", Attempt: 1}}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 4, 1)
	var wg sync.WaitGroup
	start := make(chan struct{})
	var failures []error
	var failuresMu sync.Mutex
	for writer := range 4 {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			<-start
			for event := range 20 {
				err := work.recordDelegationLifecycleEvent(ctx, "root", "node", fmt.Sprintf("writer-%d", writer), "wait_started", "child_wait", 1, event, writer)
				if err != nil {
					failuresMu.Lock()
					failures = append(failures, err)
					failuresMu.Unlock()
				}
			}
		}(writer)
	}
	close(start)
	wg.Wait()
	if len(failures) != 0 {
		t.Fatalf("concurrent append errors: %v", failures)
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	waitStarted := 0
	for _, event := range events {
		if event.Type == "wait_started" {
			waitStarted++
		}
	}
	if waitStarted != 80 {
		t.Fatalf("persisted %d concurrent events, want 80; full trail=%+v", waitStarted, events)
	}
	for i, event := range events {
		if event.Sequence != uint64(i+1) {
			t.Fatalf("event %d has sequence %d, want %d", i, event.Sequence, i+1)
		}
	}
}

func TestDelegationEventTrailRetentionIsBounded(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{ParentID: "root", Revision: 1, Decision: "local"}); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 1, 1)
	for range delegationEventRetention + 8 {
		if err := work.recordDelegationLifecycleEvent(ctx, "root", "", "root", "recovery_started", "resume_requested", 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	events, err := work.DelegationEvents(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != delegationEventRetention {
		t.Fatalf("retained %d lifecycle events, want %d", len(events), delegationEventRetention)
	}
	if events[0].Sequence != 10 || events[len(events)-1].Sequence != delegationEventRetention+8+1 {
		t.Fatalf("bounded event trail lost its durable cursor: first=%d last=%d", events[0].Sequence, events[len(events)-1].Sequence)
	}
}

type countingInspectionRecords struct {
	Records
	puts int
}

func (s *countingInspectionRecords) Put(ctx context.Context, bucket, key string, value any) error {
	s.puts++
	return s.Records.Put(ctx, bucket, key, value)
}

func inspectionTestService(records Records, work *Work) *Service {
	store := &supervisorExecutionStore{metadata: Metadata{Workspace: "/workspace", SessionID: "session", HarnessVersion: HarnessVersion}}
	service := &Service{Store: store, Records: records, Work: work, Workspace: "/workspace"}
	work.Service = service
	return service
}
