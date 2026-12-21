package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

func TestDelegationReviewRequiresEvidenceAndBindsAcceptance(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	proposal := DelegationPlan{Decision: "delegate", Reason: "prepare and review an integration check", Nodes: []DelegationNode{
		{ID: "parent-check", Objective: "Prepare integration", Deliverable: "A regression check", Owner: "parent"},
	}}
	_, err := work.SubmitDelegationPlan(context.Background(), "root", proposal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(context.Background(), "root", "parent-check", "accept", " ", 0); err == nil {
		t.Fatal("acceptance without evidence was accepted")
	}
	plan, err := work.ReviewDelegationNode(context.Background(), "root", "parent-check", "accept", "Added test TestPlanReleasesDependent", 0)
	if err != nil {
		t.Fatal(err)
	}
	if node, _ := delegationNodeByID(plan, "parent-check"); node.State != "accepted" || node.Evidence == "" {
		t.Fatalf("review did not bind evidence to acceptance: %+v", node)
	}
	repeated, err := work.ReviewDelegationNode(context.Background(), "root", "parent-check", "accept", "Added test TestPlanReleasesDependent", 0)
	if err != nil || repeated.Nodes[0].Evidence != "Added test TestPlanReleasesDependent" {
		t.Fatalf("repeating the same accepted review was not idempotent: plan=%+v err=%v", repeated, err)
	}
	if _, err := work.ReviewDelegationNode(context.Background(), "root", "parent-check", "accept", "different evidence", 0); err == nil {
		t.Fatal("a conflicting final review was accepted")
	}
}

func TestInvalidDelegationBatchWritesNoPlan(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	_, err := work.SubmitDelegationPlan(context.Background(), "root", DelegationPlan{
		Decision: "delegate",
		Reason:   "proposed graph intentionally contains a cycle",
		Nodes: []DelegationNode{
			{ID: "a", Objective: "A", Deliverable: "A", Owner: "child", DependsOn: []string{"b"}},
			{ID: "b", Objective: "B", Deliverable: "B", Owner: "child", DependsOn: []string{"a"}},
		},
	})
	if err == nil {
		t.Fatal("cyclic batch was accepted")
	}
	if _, err := work.GetDelegationPlan(context.Background(), "root"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("invalid batch left a plan behind: %v", err)
	}
}

func TestCommittedDelegationNodeCannotBeReassignedOrRemoved(t *testing.T) {
	current := DelegationPlan{Nodes: []DelegationNode{{ID: "repair", Owner: "child", Objective: "Fix config", Deliverable: "A validated patch", State: "rejected", ChildID: "child-1", Attempt: 1, Rejected: "missing regression check"}}}
	changed := DelegationPlan{Nodes: []DelegationNode{{ID: "repair", Owner: "child", Objective: "Fix database", Deliverable: "A migration", State: "pending"}}}
	if err := preserveDelegationNodeState(&changed, current); err == nil {
		t.Fatal("a rejected assignment was rebound to a different objective")
	}
	removed := DelegationPlan{}
	if err := preserveDelegationNodeState(&removed, current); err == nil {
		t.Fatal("a rejected assignment and its evidence were removed")
	}
	current.Nodes[0].TaskID = "task"
	takeover := DelegationPlan{Nodes: []DelegationNode{{ID: "takeover", Owner: "parent", TaskID: "other"}}}
	if err := preserveDelegationNodeState(&takeover, current); err == nil {
		t.Fatal("unrelated task replaced rejected work")
	}
	takeover.Nodes[0].TaskID = "task"
	if err := preserveDelegationNodeState(&takeover, current); err != nil {
		t.Fatal(err)
	}
	if err := preserveDelegationNodeState(&changed, takeover); err == nil {
		t.Fatal("reused rejected ID")
	}
}

func TestRejectedReplacementRequiresUniqueTaskMapping(t *testing.T) {
	tests := []struct {
		name     string
		current  DelegationPlan
		proposed DelegationPlan
	}{
		{
			name: "shared rejected task IDs",
			current: DelegationPlan{Nodes: []DelegationNode{
				{ID: "old-a", TaskID: "shared", Owner: "child", State: "rejected"},
				{ID: "old-b", TaskID: "shared", Owner: "child", State: "rejected"},
			}},
			proposed: DelegationPlan{Nodes: []DelegationNode{
				{ID: "new-a", TaskID: "shared", Owner: "child"},
				{ID: "new-b", TaskID: "shared", Owner: "child"},
			}},
		},
		{
			name: "ambiguous missing task IDs",
			current: DelegationPlan{Nodes: []DelegationNode{
				{ID: "old-a", Owner: "child", State: "rejected"},
				{ID: "old-b", Owner: "child", State: "rejected"},
			}},
			proposed: DelegationPlan{Nodes: []DelegationNode{
				{ID: "new-a", Owner: "child"},
				{ID: "new-b", Owner: "child"},
			}},
		},
		{
			name:    "multiple replacement candidates",
			current: DelegationPlan{Nodes: []DelegationNode{{ID: "old", TaskID: "task", Owner: "child", State: "rejected"}}},
			proposed: DelegationPlan{Nodes: []DelegationNode{
				{ID: "new-a", TaskID: "task", Owner: "child"},
				{ID: "new-b", TaskID: "task", Owner: "child"},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := preserveDelegationNodeState(&test.proposed, test.current); err == nil {
				t.Fatal("ambiguous replacement was accepted")
			}
		})
	}

	current := DelegationPlan{Nodes: []DelegationNode{{ID: "old", TaskID: "task", Owner: "child", State: "rejected"}}}
	proposed := DelegationPlan{Nodes: []DelegationNode{{ID: "new", TaskID: "task", Owner: "child"}}}
	if err := preserveDelegationNodeState(&proposed, current); err != nil {
		t.Fatal(err)
	}
	if len(proposed.RejectedHistory) != 1 || proposed.RejectedHistory[0].SupersededBy != "new" {
		t.Fatalf("unique replacement was not durably linked: %+v", proposed.RejectedHistory)
	}

	missingTask := DelegationPlan{Nodes: []DelegationNode{{ID: "old", Owner: "child", State: "rejected"}}}
	missingReplacement := DelegationPlan{Nodes: []DelegationNode{{ID: "new", Owner: "child"}}}
	if err := preserveDelegationNodeState(&missingReplacement, missingTask); err != nil {
		t.Fatalf("single replacement without a task ID was unambiguous but rejected: %v", err)
	}
	if missingReplacement.RejectedHistory[0].SupersededBy != "new" {
		t.Fatalf("single missing-task replacement was not durably linked: %+v", missingReplacement.RejectedHistory)
	}
}

func TestAmbiguousLegacyReplacementRemainsUnresolved(t *testing.T) {
	tests := []struct {
		name     string
		archived DelegationNode
		current  []DelegationNode
	}{
		{
			name:     "missing task ID",
			archived: DelegationNode{ID: "old"},
			current:  []DelegationNode{{ID: "current"}},
		},
		{
			name:     "shared task ID",
			archived: DelegationNode{ID: "old", TaskID: "task"},
			current:  []DelegationNode{{ID: "current-a", TaskID: "task"}, {ID: "current-b", TaskID: "task"}},
		},
		{
			name:     "dangling explicit link",
			archived: DelegationNode{ID: "old", TaskID: "task", SupersededBy: "missing"},
			current:  []DelegationNode{{ID: "current", TaskID: "task"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := DelegationPlan{Nodes: test.current}
			if _, ok := currentDelegationAttempt(plan, test.archived); ok {
				t.Fatalf("ambiguous legacy mapping resolved to a current node: %+v", plan.Nodes)
			}
		})
	}
}

func TestLegacyReplacementFallbackRequiresUniqueArchivedAndCurrentTask(t *testing.T) {
	archived := []DelegationNode{
		{ID: "old-a", TaskID: "shared", Owner: "child", State: "rejected"},
		{ID: "old-b", TaskID: "shared", Owner: "child", State: "rejected"},
	}
	plan := DelegationPlan{
		RejectedHistory: archived,
		Nodes:           []DelegationNode{{ID: "current", TaskID: "shared", Owner: "child", State: "accepted", Attempt: 1}},
	}
	for _, node := range archived {
		if _, ok := currentDelegationAttempt(plan, node); ok {
			t.Fatalf("legacy archive %q resolved through a competing archive: %+v", node.ID, plan)
		}
	}
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	plan.ParentID = "root"
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	_, err := work.ReviewDelegationNode(ctx, "root", "old-a", "accept", "stale evidence", 1)
	if err == nil || !strings.Contains(err.Error(), "inspect") || strings.Contains(err.Error(), "continue_dependent_work") {
		t.Fatalf("ambiguous legacy review guidance = %v, want history inspection", err)
	}

	plan.RejectedHistory = archived[:1]
	if current, ok := currentDelegationAttempt(plan, archived[0]); !ok || current.ID != "current" {
		t.Fatalf("unique legacy archive and successor did not resolve: current=%+v ok=%v", current, ok)
	}
}

func TestReviewNormalizesUnnumberedParentAttemptDuringCAS(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	plan := DelegationPlan{
		ParentID: "root", Revision: 1, Decision: "delegate", Reason: "review unnumbered parent work",
		Nodes: []DelegationNode{{
			ID: "parent-work", Objective: "Finish the parent-owned task", Deliverable: "Record completion evidence",
			Owner: "parent", State: "running", Attempt: 0,
		}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 2, 1)
	reviewed, err := work.ReviewDelegationNode(ctx, "root", "parent-work", "accept", "The parent completed the requested work.", 1)
	if err != nil {
		t.Fatalf("default attempt-1 review failed for unnumbered parent assignment: %v", err)
	}
	if node := reviewed.Nodes[0]; node.State != "accepted" || node.Attempt != 0 || node.Evidence == "" {
		t.Fatalf("review did not preserve the unnumbered logical assignment: %+v", node)
	}
}

func TestInvalidDelegationTaskReferenceWritesNoPlan(t *testing.T) {
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	_, err := work.SubmitDelegationPlan(context.Background(), "root", DelegationPlan{
		Decision: "delegate",
		Reason:   "assign a task that the parent does not own",
		Nodes:    []DelegationNode{{ID: "a", TaskID: "foreign-task", Objective: "Inspect A", Deliverable: "Report findings", Owner: "child", ReadScope: []string{"docs"}}},
	})
	if err == nil {
		t.Fatal("plan with a foreign task reference was accepted")
	}
	if _, err := work.GetDelegationPlan(context.Background(), "root"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("invalid task reference left a plan behind: %v", err)
	}
}

func TestReviewRejectsAggregateEvidenceBeforeCommittingAcceptance(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	firstEvidence := strings.Repeat("a", 8192)
	secondEvidence := strings.Repeat("b", 8192)
	plan := DelegationPlan{
		Workspace: t.TempDir(), RootID: "root", ParentID: "root", Revision: 1, Decision: "delegate", Reason: "release dependent work after review",
		Nodes: []DelegationNode{
			{ID: "first", Objective: "Review first result", Deliverable: "Record first evidence", Owner: "parent", State: "running"},
			{ID: "second", Objective: "Review second result", Deliverable: "Record second evidence", Owner: "parent", State: "running"},
			{ID: "target", Objective: "Inspect parser", Deliverable: "Confirm parser behavior", Owner: "child", DependsOn: []string{"first", "second"}, ReadScope: []string{"internal/parser", "internal/parser/lexer"}, WriteScope: []string{"internal/parser/tests"}},
		},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "first", "accept", firstEvidence, 0); err != nil {
		t.Fatalf("first dependency evidence was rejected: %v", err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "second", "accept", secondEvidence, 0); err == nil || !strings.Contains(err.Error(), "target") || !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("aggregate dispatch budget error = %v, want an actionable target/evidence error", err)
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	second, ok := delegationNodeByID(current, "second")
	if !ok || second.State != "running" || second.Evidence != "" {
		t.Fatalf("over-budget evidence was committed: %+v", second)
	}
	ready := DelegationPlan{Nodes: append([]DelegationNode(nil), current.Nodes...)}
	for i := range ready.Nodes {
		if ready.Nodes[i].ID == "second" {
			ready.Nodes[i].State = "accepted"
			ready.Nodes[i].Evidence = secondEvidence
		}
	}
	target, _ := delegationNodeByID(ready, "target")
	if _, err := delegationBrief(ready, target); err == nil {
		t.Fatal("multi-dependency fixture did not exceed the dispatch evidence budget")
	}
}

func TestConcurrentReviewsCannotCommitOverBudgetDependencyEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &delegationReviewBarrierRecords{delegationMemoryRecords: newDelegationMemoryRecords(), release: make(chan struct{})}
	plan := DelegationPlan{
		Workspace: t.TempDir(), RootID: "root", ParentID: "root", Revision: 1, Decision: "delegate", Reason: "review both prerequisites concurrently",
		Nodes: []DelegationNode{
			{ID: "first", Objective: "Review first result", Deliverable: "Record first evidence", Owner: "parent", State: "running"},
			{ID: "second", Objective: "Review second result", Deliverable: "Record second evidence", Owner: "parent", State: "running"},
			{ID: "target", Objective: "Inspect parser", Deliverable: "Confirm parser behavior", Owner: "child", DependsOn: []string{"first", "second"}},
		},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	work := NewWork(store, 2, 1)
	results := make(chan error, 2)
	for _, review := range []struct{ node, evidence string }{{"first", strings.Repeat("a", 8192)}, {"second", strings.Repeat("b", 8192)}} {
		review := review
		go func() {
			_, err := work.ReviewDelegationNode(ctx, "root", review.node, "accept", review.evidence, 0)
			results <- err
		}()
	}
	var failures int
	for range 2 {
		if err := <-results; err != nil {
			failures++
		}
	}
	current, err := work.GetDelegationPlan(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	var accepted []string
	for _, id := range []string{"first", "second"} {
		if node, found := delegationNodeByID(current, id); found && node.State == "accepted" {
			accepted = append(accepted, id)
		}
	}
	if failures == 0 || len(accepted) != 1 {
		t.Fatalf("concurrent review results committed dependencies %v with %d errors", accepted, failures)
	}
}

type delegationReviewBarrierRecords struct {
	*delegationMemoryRecords
	mu      sync.Mutex
	arrived int
	release chan struct{}
}

func (s *delegationReviewBarrierRecords) waitBarrier(ctx context.Context, bucket, key string) error {
	if bucket == delegationPlanKind && key == "root" {
		s.mu.Lock()
		s.arrived++
		if s.arrived == 2 {
			close(s.release)
		}
		release := s.release
		s.mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *delegationReviewBarrierRecords) CAS(ctx context.Context, bucket, key string, version uint64, value any) error {
	if err := s.waitBarrier(ctx, bucket, key); err != nil {
		return err
	}
	return s.delegationMemoryRecords.CAS(ctx, bucket, key, version, value)
}

func (s *delegationReviewBarrierRecords) CASBatch(ctx context.Context, writes []records.CASWrite) error {
	for _, write := range writes {
		if err := s.waitBarrier(ctx, write.Bucket, write.Key); err != nil {
			return err
		}
	}
	return s.delegationMemoryRecords.CASBatch(ctx, writes)
}

func TestAdHocSpawnRejectsIdempotencyKeyPayloadReuse(t *testing.T) {
	store := newDelegationMemoryRecords()
	workspace := t.TempDir()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: workspace}
	plan := DelegationPlan{
		Workspace: workspace, RootID: "root", ParentID: "root", Revision: 1,
		Decision: "delegate", Reason: "existing idempotent ad hoc request",
		Nodes: []DelegationNode{{ID: stableAdHocNodeID("same-op"), Objective: "Inspect: original prompt", Deliverable: "Return a result with evidence and validation limits.", Owner: "child", State: "queued", ChildID: "child-1"}},
	}
	if err := store.Put(context.Background(), delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.addAdHocDelegation(context.Background(), "root", "same-op", "Inspect", "different prompt", ""); err == nil {
		t.Fatal("reused ad hoc idempotency key with a different payload was accepted")
	}
}

type delegationMemoryRecords struct {
	mu   sync.Mutex
	docs map[string]records.Document
}

func newDelegationMemoryRecords() *delegationMemoryRecords {
	return &delegationMemoryRecords{docs: make(map[string]records.Document)}
}

func (s *delegationMemoryRecords) Get(_ context.Context, bucket, key string) (records.Document, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.docs[bucket+"\x00"+key]
	if !ok {
		return records.Document{}, sql.ErrNoRows
	}
	doc.Data = append(json.RawMessage(nil), doc.Data...)
	return doc, nil
}

func (s *delegationMemoryRecords) List(_ context.Context, bucket string) ([]records.Document, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []records.Document
	for key, doc := range s.docs {
		if len(key) >= len(bucket)+1 && key[:len(bucket)+1] == bucket+"\x00" {
			doc.Data = append(json.RawMessage(nil), doc.Data...)
			result = append(result, doc)
		}
	}
	return result, nil
}

func (s *delegationMemoryRecords) Put(ctx context.Context, bucket, key string, value any) error {
	for range 8 {
		doc, err := s.Get(ctx, bucket, key)
		version := uint64(0)
		if err == nil {
			version = doc.Version
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := s.CAS(ctx, bucket, key, version, value); err == nil {
			return nil
		} else if !errors.Is(err, records.ErrConflict) {
			return err
		}
	}
	return records.ErrConflict
}

func (s *delegationMemoryRecords) CAS(_ context.Context, bucket, key string, version uint64, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	storageKey := bucket + "\x00" + key
	current, exists := s.docs[storageKey]
	if !exists && version != 0 || exists && current.Version != version {
		return records.ErrConflict
	}
	s.docs[storageKey] = records.Document{Key: key, Version: version + 1, Data: raw}
	return nil
}

func (s *delegationMemoryRecords) CASBatch(_ context.Context, writes []records.CASWrite) error {
	type encodedWrite struct {
		bucket  string
		key     string
		version uint64
		raw     []byte
	}
	encoded := make([]encodedWrite, 0, len(writes))
	for _, write := range writes {
		raw, err := json.Marshal(write.Value)
		if err != nil {
			return err
		}
		encoded = append(encoded, encodedWrite{bucket: write.Bucket, key: write.Key, version: write.Version, raw: raw})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, write := range encoded {
		storageKey := write.bucket + "\x00" + write.key
		current, exists := s.docs[storageKey]
		if !exists && write.version != 0 || exists && current.Version != write.version {
			return records.ErrConflict
		}
	}
	for _, write := range encoded {
		storageKey := write.bucket + "\x00" + write.key
		s.docs[storageKey] = records.Document{Key: write.key, Version: write.version + 1, Data: write.raw}
	}
	return nil
}

func TestReviewRejectsEvidenceFromPriorAttempt(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	plan := DelegationPlan{ParentID: "root", Nodes: []DelegationNode{{ID: "a", Owner: "child", ChildID: "child", Attempt: 2, State: "review", TaskID: "task"}}}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, "another-root", DelegationPlan{
		ParentID: "another-root", Decision: "delegate",
		Nodes: []DelegationNode{{ID: "other", TaskID: "other-task", Owner: "child", State: "review", ChildID: "other-run", Attempt: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "a", "accept", "old evidence", 1); err == nil {
		t.Fatal("stale review accepted")
	}
	if err := work.checkTaskReview(ctx, "root", "task"); err == nil {
		t.Fatal("task completed before review")
	}
	if _, err := work.ReviewDelegationNode(ctx, "root", "a", "accept", "new evidence", 2); err != nil {
		t.Fatal(err)
	}
	if err := work.checkTaskReview(ctx, "root", "task"); err != nil {
		t.Fatal(err)
	}
}

func TestArchivedReviewIsIdempotentAndStaleDecisionNamesCurrentAttempt(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	plan := DelegationPlan{
		ParentID: "root", Decision: "delegate",
		RejectedHistory: []DelegationNode{{ID: "old", TaskID: "task", Owner: "child", State: "rejected", ChildID: "old-run", Attempt: 1, Rejected: "missing check", SupersededBy: "current"}},
		Nodes:           []DelegationNode{{ID: "current", TaskID: "task", Owner: "child", State: "review", ChildID: "current-run", Attempt: 1}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}

	repeated, err := work.ReviewDelegationNode(ctx, "root", "old", "reject", "missing check", 1)
	if err != nil {
		t.Fatalf("repeating the archived rejection failed: %v", err)
	}
	if len(repeated.RejectedHistory) != 1 || repeated.RejectedHistory[0].ID != "old" || repeated.RejectedHistory[0].SupersededBy != "current" || repeated.Nodes[0].ID != "current" {
		t.Fatalf("idempotent review did not return history and current attempt: %+v", repeated)
	}

	_, err = work.ReviewDelegationNode(ctx, "root", "old", "accept", "stale acceptance", 1)
	if err == nil || !strings.Contains(err.Error(), "archived") || !strings.Contains(err.Error(), "current") || !strings.Contains(err.Error(), "attempt 1") {
		t.Fatalf("stale archived review error = %v, want archive and current-attempt guidance", err)
	}

	_, err = work.ReviewDelegationNode(ctx, "another-root", "old", "reject", "missing check", 1)
	if err == nil || strings.Contains(err.Error(), "current") || strings.Contains(err.Error(), "root") {
		t.Fatalf("foreign tree review leaked archive information: %v", err)
	}
}

func TestStaleArchivedReviewUsesSuccessorActionOrOffersInspection(t *testing.T) {
	tests := []struct {
		name       string
		archived   DelegationNode
		current    []DelegationNode
		wantAction string
	}{
		{
			name:       "running successor",
			archived:   DelegationNode{ID: "old", TaskID: "task", Owner: "child", State: "rejected", Attempt: 1, SupersededBy: "current"},
			current:    []DelegationNode{{ID: "current", TaskID: "task", Owner: "child", State: "running", Attempt: 2}},
			wantAction: "monitor_child",
		},
		{
			name:       "accepted successor",
			archived:   DelegationNode{ID: "old", TaskID: "task", Owner: "child", State: "rejected", Attempt: 1, SupersededBy: "current"},
			current:    []DelegationNode{{ID: "current", TaskID: "task", Owner: "child", State: "accepted", Attempt: 2}},
			wantAction: "continue_dependent_work",
		},
		{
			name:       "unresolved successor",
			archived:   DelegationNode{ID: "old", TaskID: "task", Owner: "child", State: "rejected", Attempt: 1},
			current:    []DelegationNode{{ID: "current-a", TaskID: "task", Owner: "child"}, {ID: "current-b", TaskID: "task", Owner: "child"}},
			wantAction: "inspect",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := newDelegationMemoryRecords()
			work := NewWork(store, 2, 1)
			plan := DelegationPlan{ParentID: "root", Decision: "delegate", RejectedHistory: []DelegationNode{test.archived}, Nodes: test.current}
			if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
				t.Fatal(err)
			}
			_, err := work.ReviewDelegationNode(ctx, "root", "old", "accept", "stale evidence", 1)
			if err == nil || !strings.Contains(err.Error(), test.wantAction) {
				t.Fatalf("stale review error = %v, want action %q", err, test.wantAction)
			}
			if test.wantAction == "monitor_child" && strings.Contains(err.Error(), "review current") {
				t.Fatalf("running successor was incorrectly recommended for review: %v", err)
			}
			if test.wantAction == "continue_dependent_work" && strings.Contains(err.Error(), "review current") {
				t.Fatalf("accepted successor was incorrectly recommended for review: %v", err)
			}
		})
	}
}

func TestArchivedParentRejectionWithoutAttemptIsIdempotentThroughTool(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 2, 1)
	work.Service = &Service{Workspace: t.TempDir()}
	plan := DelegationPlan{
		ParentID: "root", Decision: "delegate",
		RejectedHistory: []DelegationNode{{ID: "old", Owner: "parent", State: "rejected", Rejected: "missing check", SupersededBy: "current"}},
		Nodes:           []DelegationNode{{ID: "current", Owner: "parent", State: "running"}},
	}
	if err := store.Put(ctx, delegationPlanKind, "root", plan); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close(ctx) }()
	response, err := registry.Handle(ctx, tools.ToolRequest{
		RunID: "root", Name: "subagent_review",
		Arguments: json.RawMessage(`{"node_id":"old","decision":"reject","evidence":"missing check"}`),
	})
	if err != nil {
		t.Fatalf("repeated parent-owned rejection with omitted attempt failed: %v", err)
	}
	var repeated DelegationPlan
	if err := json.Unmarshal(response.Details, &repeated); err != nil {
		t.Fatal(err)
	}
	if len(repeated.RejectedHistory) != 1 || repeated.RejectedHistory[0].ID != "old" || repeated.Nodes[0].ID != "current" {
		t.Fatalf("idempotent parent rejection returned unexpected plan: %+v", repeated)
	}
}

func TestNestedDelegationPlanRejectsEscapingSymlinkScope(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "internal", "limited"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "internal", "outside"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "internal", "outside"), filepath.Join(workspace, "internal", "limited", "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store := newDelegationMemoryRecords()
	work := NewWork(store, 3, 1)
	work.Service = &Service{Workspace: workspace}
	child := Child{ID: "supervisor", ParentID: "root", Depth: 1, Status: ChildRunning}
	if err := store.Put(ctx, "children", child.ID, child); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, delegationPlanKind, child.ParentID, DelegationPlan{ParentID: child.ParentID, Nodes: []DelegationNode{{ID: "supervisor", Owner: "child", ChildID: child.ID, State: "running", ReadScope: []string{"internal/limited"}, WriteScope: []string{"internal/limited"}}}}); err != nil {
		t.Fatal(err)
	}
	_, submitErr := work.SubmitDelegationPlan(ctx, child.ID, DelegationPlan{Decision: "delegate", Reason: "delegate within inherited scope", Nodes: []DelegationNode{{ID: "escape", Owner: "child", Objective: "Inspect aliased path", Deliverable: "Findings", ReadScope: []string{"internal/limited/escape"}, WriteScope: []string{"internal/limited/escape"}}}})
	if submitErr == nil {
		t.Fatal("nested assignment through an in-workspace symlink outside the inherited scope was admitted")
	}
	if _, storedErr := work.GetDelegationPlan(ctx, child.ID); !errors.Is(storedErr, sql.ErrNoRows) {
		t.Fatalf("nested plan error=%v; rejected nested plan left a stored plan: %v", submitErr, storedErr)
	}
}

func TestParentIntegrationStartsOnlyAfterPrerequisiteAccepted(t *testing.T) {
	ctx := context.Background()
	w := NewWork(newDelegationMemoryRecords(), 2, 1)
	w.Service = &Service{Workspace: t.TempDir()}
	plan, err := w.SubmitDelegationPlan(ctx, "root", DelegationPlan{Decision: "delegate", Reason: "review first", Nodes: []DelegationNode{
		{ID: "review", Owner: "parent", Objective: "Review", Deliverable: "Findings"},
		{ID: "integrate", Owner: "parent", Objective: "Integrate", Deliverable: "Report", DependsOn: []string{"review"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Nodes[1].State == "running" {
		t.Fatal("dependent acquired its scope before review")
	}
	plan, err = w.ReviewDelegationNode(ctx, "root", "review", "accept", "checked", 0)
	if err != nil || plan.Nodes[1].State != "running" {
		t.Fatalf("integration was not released: %+v %v", plan, err)
	}
}

func TestPlannedCompletionSurfacesPendingApprovalAndUncertainEffect(t *testing.T) {
	for _, tc := range []struct {
		status ChildStatus
		code   int
		want   error
	}{{ChildWaitingApproval, 3, ErrChildrenPending}, {ChildFailed, 4, agent.ErrOperationInDoubt}} {
		t.Run(string(tc.status), func(t *testing.T) {
			ctx := context.Background()
			store := newDelegationMemoryRecords()
			w := NewWork(store, 1, 1)
			child := queuedChild("child")
			child.Status = tc.status
			child.Outcome.ExitCode = tc.code
			if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
				t.Fatal(err)
			}
			plan := DelegationPlan{ParentID: child.ParentID, Decision: "delegate", Nodes: []DelegationNode{{ID: "a", Owner: "child", ChildID: child.ID, State: "running"}}}
			if err := store.Put(ctx, delegationPlanKind, child.ParentID, plan); err != nil {
				t.Fatal(err)
			}
			if _, err := w.beforeDelegationComplete(ctx, nil, child.ParentID); !errors.Is(err, tc.want) {
				t.Fatalf("completion error=%v want %v", err, tc.want)
			}
		})
	}
}

func TestDelegationRefreshDoesNotReplanChildInfrastructureFailure(t *testing.T) {
	ctx := context.Background()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	child := queuedChild("child-infrastructure-failure")
	child.Status = ChildFailed
	child.Error = "persist final execution boundary: disk unavailable"
	child.Outcome = Result{ID: child.ID, State: childInfrastructureErrorState, ExitCode: 1}
	if err := store.Put(ctx, "children", child.ID, storedChild{Child: child}); err != nil {
		t.Fatal(err)
	}
	plan := DelegationPlan{ParentID: child.ParentID, Decision: "delegate", Nodes: []DelegationNode{
		{ID: "assignment", Owner: "child", ChildID: child.ID, State: "running"},
	}}
	if err := store.Put(ctx, delegationPlanKind, child.ParentID, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := work.refreshDelegationChildren(ctx, child.ParentID); !errors.Is(err, ErrExecutionInfrastructure) {
		t.Fatalf("refresh error = %v, want execution infrastructure failure", err)
	}
}
