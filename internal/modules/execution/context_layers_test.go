package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	taskmanager "github.com/diasYuri/y/pkg/extensions/task-manager"
	"github.com/diasYuri/y/pkg/providers"
)

type layersEventStream struct {
	events []ai.Event
	idx    int
}

func (s *layersEventStream) Next(ctx context.Context) (ai.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.idx >= len(s.events) {
		return nil, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *layersEventStream) Close() error { return nil }

type layersMockSummarizer struct {
	turns    [][]ai.Event
	requests []providers.StreamRequest
}

func (m *layersMockSummarizer) Stream(_ context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	m.requests = append(m.requests, req)
	idx := len(m.requests) - 1
	if idx >= len(m.turns) {
		return nil, errors.New("unexpected summarizer call")
	}
	return &layersEventStream{events: m.turns[idx]}, nil
}

func TestDeriveTaskStateFromWorkTasksAndSupervisionDistinguishesRejectedReviewAccepted(t *testing.T) {
	plan := &DelegationPlan{
		Workspace: "/repo",
		RootID:    "run_root",
		ParentID:  "run_root",
		Revision:  3,
		Decision:  "delegate",
		Reason:    "split migration and tests",
		Nodes: []DelegationNode{
			{
				ID:          "node_1",
				TaskID:      "t_1",
				Objective:   "Fix SQLite busy_timeout",
				Deliverable: "WAL + busy_timeout verified",
				Owner:       "child",
				State:       "accepted",
				ChildID:     "child_1",
				Attempt:     1,
				Evidence:    "tests passed",
			},
			{
				ID:          "node_2_v2",
				TaskID:      "t_1",
				Objective:   "Add lock regression test",
				Deliverable: "concurrent lock test",
				Owner:       "child",
				State:       "review",
				ChildID:     "child_2b",
				Attempt:     2,
			},
		},
		RejectedHistory: []DelegationNode{
			{
				ID:          "node_2_v1",
				TaskID:      "t_1",
				Objective:   "Add lock regression test",
				Deliverable: "flaky sleep-based test",
				Owner:       "child",
				State:       "rejected",
				ChildID:     "child_2a",
				Attempt:     1,
				Rejected:    "used time.Sleep instead of barrier synchronization",
			},
		},
	}

	work := WorkSnapshot{
		RunID: "run_root",
		Tasks: taskmanager.Snapshot{
			Tasks: []taskmanager.Task{
				{ID: "t_1", Name: "Fix SQLite lock contention", Description: "No SQLITE_BUSY under concurrent writes", Status: taskmanager.StatusInProgress},
			},
		},
		Plan:     plan,
		Revision: 3,
	}
	sup := SupervisionProjection{
		Plan: plan,
		Snapshot: SupervisionSnapshot{
			RunID: "run_root",
			Plan:  &SupervisionPlan{Decision: "delegate", Revision: 3, State: "review", NextAction: "inspect_evidence_and_review"},
			Assignments: []SupervisionAssignment{
				{NodeID: "node_1", RunID: "child_1", State: "accepted", Attempt: 1, Evidence: EvidenceProjection{Available: true, Kind: "parent_review"}},
				{NodeID: "node_2_v2", RunID: "child_2b", State: "review", Attempt: 2, Evidence: EvidenceProjection{Available: true, Kind: "child_result", Checkpoint: 7}},
			},
		},
	}

	task := DeriveTaskState(work, sup, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 4)

	if task.TaskID != "t_1" {
		t.Fatalf("expected TaskID t_1, got %q", task.TaskID)
	}
	if task.Status != "review" {
		t.Fatalf("expected status 'review' distinguishing review from accepted, got %q", task.Status)
	}
	if task.Attempt != 2 {
		t.Fatalf("expected authoritative Attempt=2, got %d", task.Attempt)
	}
	if task.NextStep != "inspect_evidence_and_review" {
		t.Fatalf("expected next step inspect_evidence_and_review, got %q", task.NextStep)
	}
	// Accepted outcome present; rejected attempt MUST NEVER appear in ConfirmedDecisions or AcceptedOutcomes!
	if len(task.AcceptedOutcomes) != 1 || !strings.Contains(task.AcceptedOutcomes[0], "node_1") {
		t.Fatalf("expected only node_1 in AcceptedOutcomes, got %+v", task.AcceptedOutcomes)
	}
	for _, dec := range append(slices.Clone(task.ConfirmedDecisions), task.AcceptedOutcomes...) {
		if strings.Contains(dec, "node_2_v1") || strings.Contains(dec, "flaky") || strings.Contains(dec, "node_2_v2") {
			t.Fatalf("rejected or unreviewed node leaked into accepted/confirmed outcomes: %q", dec)
		}
	}
	if len(task.RejectedAttempts) != 1 || !strings.Contains(task.RejectedAttempts[0], "node_2_v1") {
		t.Fatalf("expected rejected node_2_v1 in RejectedAttempts, got %+v", task.RejectedAttempts)
	}
	if !strings.Contains(task.FailureOrUncertainty, "node_2_v1") {
		t.Fatalf("expected rejected attempt surfaced in FailureOrUncertainty, got %q", task.FailureOrUncertainty)
	}
	if !slices.Contains(task.EvidenceRefs, "checkpoint:7") || !slices.Contains(task.EvidenceRefs, "child:child_2a") {
		t.Fatalf("expected operational evidence refs, got %+v", task.EvidenceRefs)
	}
}

func TestDeriveTaskStatePreservesSupersededRejectionsWithoutSynthesizingThem(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		Revision: 5,
		Nodes: []DelegationNode{{
			ID: "repair", TaskID: "task-repair", Objective: "Repair the parser", Deliverable: "Verified parser repair",
			Owner: "parent", State: "accepted", Attempt: 3, Evidence: "Parent verified the repair.",
			History: []DelegationAttempt{
				{Attempt: 1, Owner: "child", State: "rejected", ChildID: "child-1", Rejected: "first delivery was inadequate"},
				{Attempt: 2, Owner: "child", State: "rejected", ChildID: "child-2", Rejected: "second delivery was inadequate"},
			},
		}},
	}
	work := WorkSnapshot{RunID: "root", Plan: plan, Revision: plan.Revision}
	supervision := SupervisionProjection{
		Plan: plan,
		Snapshot: SupervisionSnapshot{Assignments: []SupervisionAssignment{
			{NodeID: "repair", RunID: "child-1", State: "rejected", Attempt: 1, Archived: true},
			{NodeID: "repair", RunID: "child-2", State: "rejected", Attempt: 2, Archived: true},
			{NodeID: "repair", AssignmentOwner: "parent", State: "accepted", Attempt: 3},
		}},
	}
	task := DeriveTaskState(work, supervision, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 6)
	if task.Status != "accepted" || task.Attempt != 3 || len(task.AcceptedOutcomes) != 1 || !strings.Contains(task.AcceptedOutcomes[0], "Verified parser repair") {
		t.Fatalf("current accepted attempt projection = %+v", task)
	}
	if len(task.RejectedAttempts) != 2 {
		t.Fatalf("superseded rejections were not preserved in task state: %+v", task.RejectedAttempts)
	}
	for i, evidence := range []string{"first delivery was inadequate", "second delivery was inadequate"} {
		if !strings.Contains(task.RejectedAttempts[i], evidence) {
			t.Fatalf("rejected attempt %d missing from task state: %+v", i+1, task.RejectedAttempts)
		}
	}
	for _, value := range append(slices.Clone(task.AcceptedOutcomes), task.ConfirmedDecisions...) {
		if strings.Contains(value, "inadequate") || strings.Contains(value, "child-1") || strings.Contains(value, "child-2") {
			t.Fatalf("superseded delivery leaked into accepted synthesis: %q", value)
		}
	}
	if len(task.History) != 2 || task.History[0].Status != "rejected" || task.History[0].Attempt != 1 || task.History[1].Status != "rejected" || task.History[1].Attempt != 2 {
		t.Fatalf("task history omitted superseded rejected attempts: %+v", task.History)
	}
}

func TestDeriveTaskStateIncludesAttemptsFromRejectedHistoryNodes(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		Revision: 5,
		Nodes: []DelegationNode{{
			ID: "repair-v2", TaskID: "task-repair", Objective: "Repair the parser", Deliverable: "Verified parser repair",
			Owner: "child", State: "pending", Attempt: 1,
		}},
		RejectedHistory: []DelegationNode{{
			ID: "repair-v1", TaskID: "task-repair", Objective: "Repair the parser", Deliverable: "Verified parser repair",
			Owner: "child", State: "rejected", Attempt: 2, ChildID: "child-2", Rejected: "second delivery was inadequate",
			History: []DelegationAttempt{
				{Attempt: 1, Owner: "child", State: "rejected", ChildID: "child-1", Rejected: "first delivery was inadequate"},
				{Attempt: 2, Owner: "child", State: "rejected", ChildID: "child-2", Rejected: "second delivery was inadequate"},
			},
		}},
	}
	work := WorkSnapshot{RunID: "root", Plan: plan, Revision: plan.Revision}
	supervision := SupervisionProjection{Plan: plan}
	task := DeriveTaskState(work, supervision, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 6)
	if len(task.RejectedAttempts) != 2 || !strings.Contains(task.RejectedAttempts[0], "first delivery") || !strings.Contains(task.RejectedAttempts[1], "second delivery") {
		t.Fatalf("rejected plan history omitted an earlier attempt or duplicated the current rejection: %+v", task.RejectedAttempts)
	}
	if len(task.History) != 2 || task.History[0].Attempt != 1 || task.History[1].Attempt != 2 {
		t.Fatalf("task audit history omitted or duplicated rejected attempts: %+v", task.History)
	}
	for _, outcome := range append(slices.Clone(task.AcceptedOutcomes), task.ConfirmedDecisions...) {
		if strings.Contains(outcome, "delivery") || strings.Contains(outcome, "repair-v1") {
			t.Fatalf("rejected history entered accepted synthesis: %q", outcome)
		}
	}
}

func TestDeriveTaskStateKeepsRejectedHistoryPerNodeAndAttempt(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{
				ID: "repair-a", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
				Attempt: 2, Rejected: "node A attempt 2",
				History: []DelegationAttempt{
					{Attempt: 1, Owner: "child", State: "rejected", Rejected: "node A attempt 1"},
					{Attempt: 2, Owner: "child", State: "rejected", Rejected: "node A attempt 2"},
				},
			},
			{
				ID: "repair-b", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
				Attempt: 2, Rejected: "node B attempt 2",
				History: []DelegationAttempt{
					{Attempt: 1, Owner: "child", State: "rejected", Rejected: "node B attempt 1"},
					{Attempt: 2, Owner: "child", State: "rejected", Rejected: "node B attempt 2"},
				},
			},
		},
	}
	task := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 1)
	if len(task.RejectedAttempts) != 4 || len(task.History) != 4 {
		t.Fatalf("rejected attempts collapsed across archived nodes: summaries=%+v history=%+v", task.RejectedAttempts, task.History)
	}
	wantReasons := []string{"node A attempt 1", "node A attempt 2", "node B attempt 1", "node B attempt 2"}
	wantNodeIDs := []string{"repair-a", "repair-a", "repair-b", "repair-b"}
	for i, reason := range wantReasons {
		if !strings.Contains(task.RejectedAttempts[i], reason) || task.History[i].NodeID != wantNodeIDs[i] || task.History[i].Reason != reason || task.History[i].Attempt != i%2+1 {
			t.Fatalf("rejected entry %d lost node/attempt identity: summary=%q history=%+v", i, task.RejectedAttempts[i], task.History[i])
		}
	}
}

func TestDeriveTaskStateMergesDuplicateRejectedAttemptReasons(t *testing.T) {
	for _, test := range []struct {
		name          string
		historyReason string
		finalReason   string
	}{
		{name: "history then final", finalReason: "recorded final rejection reason"},
		{name: "final reason before empty duplicate", historyReason: "recorded final rejection reason"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := &DelegationPlan{
				Decision: "delegate",
				RejectedHistory: []DelegationNode{{
					ID: "repair-a", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
					Attempt: 1, Rejected: test.finalReason,
					History: []DelegationAttempt{{Attempt: 1, Owner: "child", State: "rejected", Rejected: test.historyReason}},
				}},
			}
			task := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 1)
			if len(task.RejectedAttempts) != 1 || !strings.Contains(task.RejectedAttempts[0], "recorded final rejection reason") {
				t.Fatalf("duplicate rejection summaries did not merge reasons: %+v", task.RejectedAttempts)
			}
			if len(task.History) != 1 || task.History[0].NodeID != "repair-a" || task.History[0].Reason != "recorded final rejection reason" || task.History[0].Attempt != 1 {
				t.Fatalf("duplicate structured history did not preserve the recorded reason: %+v", task.History)
			}
		})
	}
}

func TestDeriveTaskStateReconcilesLegacyRejectedHistoryOnReplay(t *testing.T) {
	var prior summarizer.TaskState
	legacyManifest := []byte(`{"task_id":"task-repair","objective":"Repair the parser","history":[{"task_id":"task-old","objective":"Earlier objective","status":"closed","attempt":1},{"task_id":"task-repair","objective":"Repair the parser","status":"rejected","attempt":1,"reason":""},{"task_id":"task-tail","objective":"Later objective","status":"closed","attempt":2}]}`)
	if err := json.Unmarshal(legacyManifest, &prior); err != nil {
		t.Fatalf("decode legacy manifest: %v", err)
	}
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{{
			ID: "repair-v1", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "recorded durable rejection",
		}},
	}
	task := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	if len(task.RejectedAttempts) != 1 || !strings.Contains(task.RejectedAttempts[0], "recorded durable rejection") {
		t.Fatalf("durable replay produced unexpected rejection summaries: %+v", task.RejectedAttempts)
	}
	if len(task.History) != 3 || task.History[1].NodeID != "repair-v1" || task.History[1].Reason != "recorded durable rejection" || task.History[1].Attempt != 1 {
		t.Fatalf("legacy rejection was not reconciled in place: %+v", task.History)
	}
}

func TestDeriveTaskStateKeepsSameTaskAttemptForDistinctNodes(t *testing.T) {
	prior := summarizer.TaskState{History: []summarizer.TaskHistoryEntry{{
		TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Attempt: 1,
	}}}
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "repair-a", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected", Attempt: 1, Rejected: "node A rejection"},
			{ID: "repair-b", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected", Attempt: 1, Rejected: "node B rejection"},
		},
	}
	task := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	if len(task.RejectedAttempts) != 2 || len(task.History) != 3 {
		t.Fatalf("distinct nodes sharing task and attempt were collapsed: summaries=%+v history=%+v", task.RejectedAttempts, task.History)
	}
	if task.History[0].NodeID != "" || task.History[0].Reason != "" || task.History[1].NodeID != "repair-a" || task.History[1].Reason != "node A rejection" || task.History[2].NodeID != "repair-b" || task.History[2].Reason != "node B rejection" {
		t.Fatalf("distinct node rejections were not preserved: %+v", task.History)
	}
}

func TestDeriveTaskStateLeavesAmbiguousLegacyRejectedHistoryUnchanged(t *testing.T) {
	for _, test := range []struct {
		name          string
		legacyReasons []string
		incoming      string
	}{
		{name: "multiple empty candidates", legacyReasons: []string{"", ""}, incoming: "new rejection"},
		{name: "mismatched nonempty candidates", legacyReasons: []string{"older rejection A", "older rejection B"}, incoming: "new rejection"},
	} {
		t.Run(test.name, func(t *testing.T) {
			prior := summarizer.TaskState{History: []summarizer.TaskHistoryEntry{
				{TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Reason: test.legacyReasons[0], Attempt: 1},
				{TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Reason: test.legacyReasons[1], Attempt: 1},
			}}
			plan := &DelegationPlan{
				Decision: "delegate",
				RejectedHistory: []DelegationNode{{
					ID: "repair-current", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
					Attempt: 1, Rejected: test.incoming,
				}},
			}
			task := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
			if len(task.History) != 3 {
				t.Fatalf("ambiguous legacy history was merged: %+v", task.History)
			}
			if task.History[0].NodeID != "" || task.History[0].Reason != test.legacyReasons[0] || task.History[1].NodeID != "" || task.History[1].Reason != test.legacyReasons[1] {
				t.Fatalf("ambiguous legacy entries were changed: %+v", task.History)
			}
			if task.History[2].NodeID != "repair-current" || task.History[2].Reason != test.incoming {
				t.Fatalf("incoming rejection did not remain separate: %+v", task.History)
			}
		})
	}
}

func TestDeriveTaskStateDoesNotAssignLegacyHistoryToLaterAmbiguousNode(t *testing.T) {
	prior := summarizer.TaskState{History: []summarizer.TaskHistoryEntry{{
		TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Attempt: 1,
	}}}
	makePlan := func(nodes ...DelegationNode) *DelegationPlan {
		return &DelegationPlan{Decision: "delegate", RejectedHistory: nodes}
	}
	node := func(id, reason string) DelegationNode {
		return DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: reason,
		}
	}
	firstPlan := makePlan(node("repair-a", "node A rejection"), node("repair-b", "node B rejection"))
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, prior, 2)
	secondPlan := makePlan(node("repair-a", "node A rejection"), node("repair-b", "node B rejection"), node("repair-c", "node C rejection"))
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.RejectedAttempts) != 3 || len(second.History) != 4 || second.History[0].NodeID != "" || second.History[0].Reason != "" {
		t.Fatalf("later replay assigned an ambiguous legacy entry: summaries=%+v history=%+v", second.RejectedAttempts, second.History)
	}
	last := second.History[3]
	if last.NodeID != "repair-c" || last.Reason != "node C rejection" || last.Attempt != 1 {
		t.Fatalf("third node did not append separately after ambiguous legacy history: %+v", second.History)
	}
}

func TestDeriveTaskStateKeepsHistoryWindowStableOnReplay(t *testing.T) {
	plan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		})
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(first.History) != 10 || len(second.History) != 10 {
		t.Fatalf("history cap changed: first=%+v second=%+v", first.History, second.History)
	}
	for i, id := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		if first.History[i].NodeID != "repair-"+id || second.History[i].NodeID != first.History[i].NodeID || second.History[i].Reason != first.History[i].Reason {
			t.Fatalf("unchanged-plan replay rotated the retained history at %d: first=%+v second=%+v", i, first.History, second.History)
		}
	}
}

func TestDeriveTaskStateAppendsNewRejectionBeforeExistingMatchInPlanOrder(t *testing.T) {
	makeNode := func(id string) DelegationNode {
		return DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "rejection " + id,
		}
	}
	firstPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: []DelegationNode{makeNode("b")}}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	secondPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: []DelegationNode{makeNode("a"), makeNode("b")}}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.RejectedAttempts) != 2 || len(second.History) != 2 {
		t.Fatalf("expected both rejections retained, summaries=%+v history=%+v", second.RejectedAttempts, second.History)
	}
	if second.History[0].NodeID != "b" || second.History[1].NodeID != "a" {
		t.Fatalf("unexpected history order: %+v", second.History)
	}
	if !strings.Contains(second.RejectedAttempts[0], "rejection b") || !strings.Contains(second.RejectedAttempts[1], "rejection a") {
		t.Fatalf("unexpected summary order: %+v", second.RejectedAttempts)
	}
}

func TestDeriveTaskStateAppendsNewRejectionBeforeBackfilledLegacyMatchAtCap(t *testing.T) {
	prior := summarizer.TaskState{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		prior.History = append(prior.History, summarizer.TaskHistoryEntry{
			NodeID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected",
			Attempt: 1, Reason: "node " + id + " rejection",
		})
	}
	prior.History = append(prior.History, summarizer.TaskHistoryEntry{
		TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Reason: "node k rejection", Attempt: 1,
	})
	plan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		})
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	if len(first.History) != 10 {
		t.Fatalf("expected capped history of 10, got %+v", first.History)
	}
	foundJ := false
	foundK := false
	for _, entry := range first.History {
		if entry.NodeID == "repair-j" {
			foundJ = true
		}
		if entry.NodeID == "repair-k" {
			foundK = true
		}
	}
	if !foundJ || !foundK {
		t.Fatalf("expected both new repair-j and backfilled repair-k in capped history: %+v", first.History)
	}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.History) != len(first.History) {
		t.Fatalf("replay changed capped history length: first=%+v second=%+v", first.History, second.History)
	}
	for i := range first.History {
		if second.History[i].NodeID != first.History[i].NodeID || second.History[i].Reason != first.History[i].Reason {
			t.Fatalf("replay rotated capped history at %d: first=%+v second=%+v", i, first.History, second.History)
		}
	}
}

func TestDeriveTaskStateKeepsAmbiguousLegacyHistoryStableAtCapOnReplay(t *testing.T) {
	prior := summarizer.TaskState{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		prior.History = append(prior.History, summarizer.TaskHistoryEntry{
			NodeID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected",
			Attempt: 1, Reason: "node " + id + " rejection",
		})
	}
	prior.History = append(prior.History, summarizer.TaskHistoryEntry{
		TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Attempt: 1,
	})
	plan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		})
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(first.History) != 10 || len(second.History) != 10 {
		t.Fatalf("expected capped history of 10: first=%+v second=%+v", first.History, second.History)
	}
	for i := range first.History {
		if second.History[i].NodeID != first.History[i].NodeID || second.History[i].Reason != first.History[i].Reason {
			t.Fatalf("replay rotated capped history with ambiguous legacy entry at %d: first=%+v second=%+v", i, first.History, second.History)
		}
	}
}

func TestDeriveTaskStateRetainsNewRejectionBeforeTenObservedRetriesAtCap(t *testing.T) {
	makeNode := func(id string) DelegationNode {
		return DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		}
	}
	firstPlan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "k", "l"} {
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, makeNode(id))
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	secondPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: []DelegationNode{makeNode("j")}}
	secondPlan.RejectedHistory = append(secondPlan.RejectedHistory, firstPlan.RejectedHistory...)
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.History) != 10 || second.History[9].NodeID != "repair-j" {
		t.Fatalf("expected genuinely new repair-j retained at tail, got %+v", second.History)
	}
	third := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, second, 4)
	for i := range second.History {
		if third.History[i].NodeID != second.History[i].NodeID {
			t.Fatalf("replay rotated history at %d: second=%+v third=%+v", i, second.History, third.History)
		}
	}
}

func TestDeriveTaskStateRetainsNewRejectionWithOverlappingLegacyRecordsAtCap(t *testing.T) {
	prior := summarizer.TaskState{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		prior.History = append(prior.History, summarizer.TaskHistoryEntry{
			NodeID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected",
			Attempt: 1, Reason: "node " + id + " rejection",
		})
	}
	prior.History = append(prior.History,
		summarizer.TaskHistoryEntry{TaskID: "task-repair", Objective: "Repair objective one", Status: "rejected", Reason: "shared reason", Attempt: 1},
		summarizer.TaskHistoryEntry{TaskID: "task-repair", Objective: "Repair objective two", Status: "rejected", Reason: "shared reason", Attempt: 1},
	)
	plan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		})
	}
	plan.RejectedHistory = append(plan.RejectedHistory,
		DelegationNode{ID: "repair-j", TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected", Attempt: 1, Rejected: "new j rejection"},
		DelegationNode{ID: "repair-k", TaskID: "task-repair", Objective: "Repair objective one", Owner: "child", State: "rejected", Attempt: 1, Rejected: "shared reason"},
		DelegationNode{ID: "repair-l", TaskID: "task-repair", Objective: "Repair objective two", Owner: "child", State: "rejected", Attempt: 1, Rejected: "shared reason"},
	)
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	foundJ := false
	for _, entry := range first.History {
		if entry.NodeID == "repair-j" {
			foundJ = true
		}
	}
	if !foundJ {
		t.Fatalf("expected new repair-j retained with overlapping legacy entries: %+v", first.History)
	}
}

func TestDeriveTaskStateArchivesCurrentRejectionAtCap(t *testing.T) {
	makeArchived := func(id string) DelegationNode {
		return DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		}
	}
	firstPlan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "k", "l"} {
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, makeArchived(id))
	}
	firstPlan.Nodes = []DelegationNode{makeArchived("j")}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	secondPlan := &DelegationPlan{
		Decision:        "delegate",
		RejectedHistory: append([]DelegationNode{makeArchived("j")}, firstPlan.RejectedHistory...),
	}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.History) != 10 || second.History[9].NodeID != "repair-j" {
		t.Fatalf("expected archived current rejection repair-j at tail, got %+v", second.History)
	}
	third := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, second, 4)
	for i := range second.History {
		if third.History[i].NodeID != second.History[i].NodeID {
			t.Fatalf("replay rotated history at %d: second=%+v third=%+v", i, second.History, third.History)
		}
	}
}

func TestDeriveTaskStateOrdersSummariesAndLatestFailureAfterLegacyBackfill(t *testing.T) {
	prior := summarizer.TaskState{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		prior.History = append(prior.History, summarizer.TaskHistoryEntry{
			NodeID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected",
			Attempt: 1, Reason: "node " + id + " rejection",
		})
	}
	prior.History = append(prior.History, summarizer.TaskHistoryEntry{
		TaskID: "task-repair", Objective: "Repair the parser", Status: "rejected", Reason: "node k rejection", Attempt: 1,
	})
	plan := &DelegationPlan{Decision: "delegate"}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: "repair-" + id, TaskID: "task-repair", Objective: "Repair the parser", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "node " + id + " rejection",
		})
	}
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	if len(got.History) != 10 || got.History[8].NodeID != "repair-k" || got.History[9].NodeID != "repair-j" {
		t.Fatalf("unexpected history tail after legacy backfill: %+v", got.History)
	}
	if len(got.RejectedAttempts) != 11 || !strings.Contains(got.RejectedAttempts[9], "repair-k") || !strings.Contains(got.RejectedAttempts[10], "repair-j") {
		t.Fatalf("unexpected summary tail after legacy backfill: %+v", got.RejectedAttempts)
	}
	if !strings.Contains(got.FailureOrUncertainty, "repair-j") {
		t.Fatalf("expected latest failure to name repair-j, got %q", got.FailureOrUncertainty)
	}
}

func TestDeriveTaskStatePreservesMixedManifestHistoryOrderWithoutSummaryParsing(t *testing.T) {
	prior := summarizer.TaskState{
		RejectedAttempts: []string{"repair-c without colon", "repair-b: node b rejection", "repair-a: node a rejection"},
		History: []summarizer.TaskHistoryEntry{
			{NodeID: "repair-c", TaskID: "task-repair", Status: "rejected", Attempt: 1, Reason: "node c rejection"},
			{NodeID: "repair-b", TaskID: "task-repair", Status: "rejected", Attempt: 1, Reason: "node b rejection"},
			{NodeID: "repair-a", TaskID: "task-repair", Status: "rejected", Attempt: 1, Reason: "node a rejection"},
		},
	}
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "repair-a", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "node a rejection"},
			{ID: "repair-b", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "node b rejection"},
			{ID: "repair-c", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "node c rejection"},
		},
	}
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, prior, 2)
	if len(got.RejectedAttempts) != 3 {
		t.Fatalf("expected 3 summaries, got %+v", got.RejectedAttempts)
	}
	if !strings.Contains(got.RejectedAttempts[0], "repair-c") || !strings.Contains(got.RejectedAttempts[1], "repair-b") || !strings.Contains(got.RejectedAttempts[2], "repair-a") {
		t.Fatalf("expected summaries to follow history order [c, b, a], got %+v", got.RejectedAttempts)
	}
}

func TestDeriveTaskStateFiltersArchivedRejectionsBeforeSelectingNodeTask(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "node-b", TaskID: "task-b", Objective: "Task B", Owner: "child", State: "rejected", Attempt: 1, Rejected: "task b failure"},
			{ID: "node-c", TaskID: "task-c", Objective: "Task C", Owner: "child", State: "rejected", Attempt: 1, Rejected: "task c failure"},
		},
		Nodes: []DelegationNode{
			{ID: "node-c-2", TaskID: "task-c", Objective: "Task C", Owner: "child", State: "running", Attempt: 2},
		},
	}
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	if got.TaskID != "task-c" {
		t.Fatalf("expected task-c selected, got %q", got.TaskID)
	}
	if len(got.RejectedAttempts) != 1 || !strings.Contains(got.RejectedAttempts[0], "node-c") {
		t.Fatalf("expected only task-c rejection retained, got %+v", got.RejectedAttempts)
	}
	if !strings.Contains(got.FailureOrUncertainty, "node-c") || strings.Contains(got.FailureOrUncertainty, "node-b") {
		t.Fatalf("expected failure scoped to task-c, got %q", got.FailureOrUncertainty)
	}
}

func TestDeriveTaskStateHandlesAmbiguousNodeIDsWithoutSummaryParsing(t *testing.T) {
	firstPlan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "attempt", TaskID: "task-weird", Objective: "Weird 1", Owner: "child", State: "rejected", Attempt: 0, Rejected: "real attempt node"},
			{ID: "", ChildID: "child-empty", TaskID: "task-weird", Objective: "Weird 2", Owner: "child", State: "rejected", Attempt: 1, Rejected: "empty id"},
			{ID: "ns:node", TaskID: "task-weird", Objective: "Weird 3", Owner: "child", State: "rejected", Attempt: 2, Rejected: "colon id"},
			{ID: "foo (attempt 1)", TaskID: "task-weird", Objective: "Weird 4", Owner: "child", State: "rejected", Attempt: 3, Rejected: "attempt suffix id"},
		},
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	reordered := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			firstPlan.RejectedHistory[3],
			firstPlan.RejectedHistory[2],
			firstPlan.RejectedHistory[1],
			firstPlan.RejectedHistory[0],
		},
	}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: reordered}, SupervisionProjection{Plan: reordered}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.RejectedAttempts) != 4 {
		t.Fatalf("expected 4 summaries, got %+v", second.RejectedAttempts)
	}
	if !strings.Contains(second.RejectedAttempts[0], "real attempt node") ||
		!strings.Contains(second.RejectedAttempts[1], "empty id") ||
		!strings.Contains(second.RejectedAttempts[2], "colon id") ||
		!strings.Contains(second.RejectedAttempts[3], "attempt suffix id") {
		t.Fatalf("unexpected summary order for ambiguous node IDs: %+v", second.RejectedAttempts)
	}
}

func TestDeriveTaskStateLegacyManifestUpgradeKeepsLatestFailureAtCap(t *testing.T) {
	plan := &DelegationPlan{Decision: "delegate"}
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("node-%02d", i)
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	replayed := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(replayed.History) != 10 || replayed.History[0].NodeID != "node-01" || replayed.History[9].NodeID != "node-10" {
		t.Fatalf("legacy upgrade rotated history: %+v", replayed.History)
	}
	if !strings.Contains(replayed.FailureOrUncertainty, "node-10") {
		t.Fatalf("legacy upgrade changed latest failure: %q", replayed.FailureOrUncertainty)
	}
	if len(replayed.ObservedRejectedHistory) != 11 {
		t.Fatalf("expected observed history backfilled on upgrade, got %+v", replayed.ObservedRejectedHistory)
	}
}

func TestDeriveTaskStatePreservesEvictedIdentitiesAcrossTaskSwitchABA(t *testing.T) {
	planA := &DelegationPlan{Decision: "delegate"}
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("a-%02d", i)
		planA.RejectedHistory = append(planA.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-a", Objective: "Task A", Owner: "child", State: "rejected",
			Attempt: 1, Rejected: "reason " + id,
		})
	}
	planB := &DelegationPlan{
		Decision: "delegate",
		Nodes:    []DelegationNode{{ID: "b-1", TaskID: "task-b", Objective: "Task B", Owner: "child", State: "running", Attempt: 1}},
	}
	stateA1 := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: planA}, SupervisionProjection{Plan: planA}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	stateB := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: planB}, SupervisionProjection{Plan: planB}, nil, summarizer.ClassificationContext{}, stateA1, 3)
	if len(stateB.RejectedAttempts) != 0 || stateB.FailureOrUncertainty != "" {
		t.Fatalf("expected task B to clear task A active failure, got rej=%+v fail=%q", stateB.RejectedAttempts, stateB.FailureOrUncertainty)
	}
	stateA2 := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: planA}, SupervisionProjection{Plan: planA}, nil, summarizer.ClassificationContext{}, stateB, 4)
	if len(stateA2.History) != 10 || stateA2.History[9].NodeID != "a-10" {
		t.Fatalf("returning to task A reinserted evicted retries: %+v", stateA2.History)
	}
	for i := 0; i < 10; i++ {
		want := fmt.Sprintf("a-%02d", i+1)
		if stateA2.History[i].NodeID != want {
			t.Fatalf("returning to task A shifted history at %d: want=%s got=%+v", i, want, stateA2.History)
		}
	}
}

func TestAppendClosedTaskHistoryChecksStatusAndTaskID(t *testing.T) {
	accepted := summarizer.TaskHistoryEntry{TaskID: "task-a", NodeID: "shared-node", Objective: "Obj", Status: "accepted", Attempt: 1}
	otherTask := summarizer.TaskHistoryEntry{TaskID: "task-b", NodeID: "shared-node", Objective: "Obj", Status: "rejected", Attempt: 1}
	rejected := summarizer.TaskHistoryEntry{TaskID: "task-a", NodeID: "shared-node", Objective: "Obj", Status: "rejected", Reason: "new reject", Attempt: 1}
	got := appendClosedTaskHistory([]summarizer.TaskHistoryEntry{accepted, otherTask}, rejected)
	if len(got) != 3 {
		t.Fatalf("expected rejected entry appended without colliding on status/task, got %+v", got)
	}
	if got[0].Reason != "" || got[1].Reason != "" || got[2].Reason != "new reject" {
		t.Fatalf("unexpected reason overwrite across status/task: %+v", got)
	}
}

func TestDeriveTaskStateKeepsEmptyNodeIDRejectionStableAtCapOnReplay(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "", ChildID: "child-empty", TaskID: "task-repair", Objective: "Empty node", Owner: "child", State: "rejected", Attempt: 1, Rejected: "empty failure"},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("node-%02d", i)
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	if !strings.Contains(first.FailureOrUncertainty, "node-10") {
		t.Fatalf("expected latest failure to be node-10, got %q", first.FailureOrUncertainty)
	}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.History) != 10 || second.History[0].NodeID != "node-01" || second.History[9].NodeID != "node-10" {
		t.Fatalf("empty-ID rejection reentered history on replay: %+v", second.History)
	}
	if !strings.Contains(second.FailureOrUncertainty, "node-10") {
		t.Fatalf("expected replay latest failure to stay node-10, got %q", second.FailureOrUncertainty)
	}
}

func TestDeriveTaskStateLegacyUpgradeDoesNotHideCollidingNewRejection(t *testing.T) {
	firstPlan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "collision (attempt 1)", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 0, Rejected: "same reason"},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("node-%02d", i)
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	secondPlan := &DelegationPlan{
		Decision:        "delegate",
		RejectedHistory: append([]DelegationNode{}, firstPlan.RejectedHistory...),
	}
	secondPlan.RejectedHistory = append(secondPlan.RejectedHistory, DelegationNode{
		ID: "collision", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "same reason",
	})
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	foundNew := false
	for _, entry := range got.History {
		if entry.NodeID == "collision" && entry.Attempt == 1 {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("legacy matching hid new colliding rejection: %+v", got.History)
	}
}

func TestDeriveTaskStatePreservesObservedHistoryAcrossNoPlanSnapshot(t *testing.T) {
	planA := &DelegationPlan{Decision: "delegate"}
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("a-%02d", i)
		planA.RejectedHistory = append(planA.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-a", Objective: "Task A", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	stateA1 := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: planA}, SupervisionProjection{Plan: planA}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	noPlan := DeriveTaskState(WorkSnapshot{RunID: "root"}, SupervisionProjection{}, nil, summarizer.ClassificationContext{}, stateA1, 3)
	stateA2 := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: planA}, SupervisionProjection{Plan: planA}, nil, summarizer.ClassificationContext{}, noPlan, 4)
	if len(stateA2.History) != 10 || stateA2.History[0].NodeID != "a-01" || stateA2.History[9].NodeID != "a-10" {
		t.Fatalf("no-plan replay dropped observed history: %+v", stateA2.History)
	}
	if !strings.Contains(stateA2.FailureOrUncertainty, "a-10") {
		t.Fatalf("expected latest failure to stay a-10, got %q", stateA2.FailureOrUncertainty)
	}
}

func TestDeriveTaskStateLegacyUpgradeMatchesEmptyNodeIDByChildID(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Empty node", Owner: "child", State: "rejected", Attempt: 1, Rejected: "empty failure"},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("a-%02d", i)
		plan.RejectedHistory = append(plan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	replayed := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(replayed.History) != 10 || replayed.History[0].NodeID != "a-01" || replayed.History[9].NodeID != "a-10" {
		t.Fatalf("legacy empty-ID upgrade reinserted oldest entry: %+v", replayed.History)
	}
	if !strings.Contains(replayed.FailureOrUncertainty, "a-10") {
		t.Fatalf("expected latest failure to stay a-10, got %q", replayed.FailureOrUncertainty)
	}
}

func TestDeriveTaskStateKeepsEmptyNodeIDRejectionsWithDistinctReasons(t *testing.T) {
	plan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{ID: "", ChildID: "child-1", TaskID: "task-repair", Objective: "Same obj", Owner: "child", State: "rejected", Attempt: 1, Rejected: "first failure"},
			{ID: "", ChildID: "child-2", TaskID: "task-repair", Objective: "Same obj", Owner: "child", State: "rejected", Attempt: 1, Rejected: "second failure"},
		},
	}
	first := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	if len(first.RejectedAttempts) != 2 || len(first.History) != 2 {
		t.Fatalf("distinct empty-ID rejections collapsed: summaries=%+v history=%+v", first.RejectedAttempts, first.History)
	}
	if !strings.Contains(first.FailureOrUncertainty, "second failure") {
		t.Fatalf("expected latest failure to be second failure, got %q", first.FailureOrUncertainty)
	}
	second := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: plan}, SupervisionProjection{Plan: plan}, nil, summarizer.ClassificationContext{}, first, 3)
	if len(second.RejectedAttempts) != 2 || len(second.History) != 2 {
		t.Fatalf("replay collapsed distinct empty-ID rejections: summaries=%+v history=%+v", second.RejectedAttempts, second.History)
	}
}

func TestDeriveTaskStateLegacyUpgradeIgnoresSupersededMarkerInsideReason(t *testing.T) {
	firstPlan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence [archived; superseded by draft] please revise",
			},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("node-%02d", i)
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	secondPlan := &DelegationPlan{
		Decision:        "delegate",
		RejectedHistory: append([]DelegationNode{}, firstPlan.RejectedHistory...),
	}
	secondPlan.RejectedHistory = append(secondPlan.RejectedHistory, DelegationNode{
		ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
		Attempt: 1, Rejected: "needs evidence [archived; superseded by notes] please revise",
	})
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(got.History) != 10 {
		t.Fatalf("expected capped history of 10, got %+v", got.History)
	}
	if got.History[0].NodeID != "node-02" {
		t.Fatalf("expected node-02 retained at head without resurrecting evicted entry, got %+v", got.History)
	}
	if !strings.Contains(got.History[9].Reason, "superseded by notes") {
		t.Fatalf("expected new rejection at tail, got %+v", got.History)
	}
}

func TestDeriveTaskStateLegacyUpgradeMatchesExactSummaryWithTrailingMarkerInReason(t *testing.T) {
	firstPlan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence [archived; superseded by draft]",
			},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("node-%02d", i)
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	secondPlan := &DelegationPlan{
		Decision:        "delegate",
		RejectedHistory: append([]DelegationNode{}, firstPlan.RejectedHistory...),
	}
	secondPlan.RejectedHistory = append(secondPlan.RejectedHistory, DelegationNode{
		ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
		Attempt: 1, Rejected: "needs evidence [archived; superseded by notes]",
	})
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(got.History) != 10 {
		t.Fatalf("expected capped history of 10, got %+v", got.History)
	}
	if got.History[0].NodeID != "node-02" {
		t.Fatalf("expected node-02 retained at head without resurrecting draft marker entry, got %+v", got.History)
	}
	if !strings.Contains(got.History[9].Reason, "superseded by notes") {
		t.Fatalf("expected new rejection at tail, got %+v", got.History)
	}
}

func TestDeriveTaskStateLegacyUpgradeMatchesUpdatedSupersededBy(t *testing.T) {
	firstPlan := &DelegationPlan{
		Decision: "delegate",
		RejectedHistory: []DelegationNode{
			{
				ID: "node-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence", SupersededBy: "draft",
			},
		},
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("node-%02d", i)
		firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, DelegationNode{
			ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
		})
	}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	updatedNodes := append([]DelegationNode{}, firstPlan.RejectedHistory...)
	updatedNodes[0].SupersededBy = "notes"
	updatedNodes = append(updatedNodes, DelegationNode{
		ID: "node-11", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason node-11",
	})
	secondPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: updatedNodes}
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(got.History) != 10 {
		t.Fatalf("expected capped history of 10, got %+v", got.History)
	}
	if got.History[0].NodeID != "node-02" || got.History[9].NodeID != "node-11" {
		t.Fatalf("updating SupersededBy replayed evicted node-00: %+v", got.History)
	}
}

func TestDeriveTaskStateLegacyUpgradeMatchesFirstArchivalSupersededBy(t *testing.T) {
	node := DelegationNode{
		ID: "repair-node", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
		Attempt: 11, Rejected: "attempt 11 rejected",
	}
	for i := 1; i <= 11; i++ {
		node.History = append(node.History, DelegationAttempt{
			Attempt:  uint64(i),
			ChildID:  fmt.Sprintf("child-%02d", i),
			State:    "rejected",
			Rejected: fmt.Sprintf("attempt %d rejected", i),
		})
	}
	firstPlan := &DelegationPlan{Decision: "delegate", Nodes: []DelegationNode{node}}
	legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
	legacy.ObservedRejectedHistory = nil
	archived := node
	archived.SupersededBy = "notes"
	secondPlan := &DelegationPlan{
		Decision:        "delegate",
		RejectedHistory: []DelegationNode{archived},
		Nodes:           []DelegationNode{{ID: "notes", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "running", Attempt: 12}},
	}
	got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
	if len(got.History) != 10 {
		t.Fatalf("expected capped history of 10, got %+v", got.History)
	}
	if got.History[0].Attempt != 2 || got.History[9].Attempt != 11 {
		t.Fatalf("first archival replayed evicted attempt 1: %+v", got.History)
	}
}

func TestDeriveTaskStateLegacyUpgradeNeverSuppressesAmbiguousSuffixAndBareCollision(t *testing.T) {
	cases := []struct {
		name     string
		evicted  DelegationNode
		archived DelegationNode
		added    DelegationNode
		wantTail string
	}{
		{
			name: "suffix_updated_then_literal_marker_added",
			evicted: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence", SupersededBy: "draft",
			},
			archived: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence", SupersededBy: "notes",
			},
			added: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence [archived; superseded by draft]", SupersededBy: "later",
			},
			wantTail: "needs evidence [archived; superseded by draft]",
		},
		{
			name: "literal_marker_archived_then_suffix_candidate_added",
			evicted: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence [archived; superseded by draft]",
			},
			archived: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence [archived; superseded by draft]", SupersededBy: "later",
			},
			added: DelegationNode{
				ID: "", ChildID: "child-00", TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected",
				Attempt: 1, Rejected: "needs evidence", SupersededBy: "notes",
			},
			wantTail: "needs evidence",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			firstPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: []DelegationNode{tc.evicted}}
			for i := 1; i <= 10; i++ {
				id := fmt.Sprintf("node-%02d", i)
				firstPlan.RejectedHistory = append(firstPlan.RejectedHistory, DelegationNode{
					ID: id, TaskID: "task-repair", Objective: "Repair", Owner: "child", State: "rejected", Attempt: 1, Rejected: "reason " + id,
				})
			}
			legacy := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: firstPlan}, SupervisionProjection{Plan: firstPlan}, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 2)
			legacy.ObservedRejectedHistory = nil
			secondPlan := &DelegationPlan{Decision: "delegate", RejectedHistory: append([]DelegationNode{tc.archived}, firstPlan.RejectedHistory[1:]...)}
			secondPlan.RejectedHistory = append(secondPlan.RejectedHistory, tc.added)
			got := DeriveTaskState(WorkSnapshot{RunID: "root", Plan: secondPlan}, SupervisionProjection{Plan: secondPlan}, nil, summarizer.ClassificationContext{}, legacy, 3)
			if len(got.History) != 10 {
				t.Fatalf("expected capped history of 10, got %+v", got.History)
			}
			if got.History[9].Reason != tc.wantTail {
				t.Fatalf("expected new rejection %q preserved at tail, got %+v", tc.wantTail, got.History)
			}
		})
	}
}

func TestDeriveTaskStatePreservesUncertainOutcomeAndIgnoresTransportRetries(t *testing.T) {
	// Case A: Child in_doubt outcome is preserved explicitly in FailureOrUncertainty.
	plan := &DelegationPlan{
		Decision: "delegate",
		Nodes: []DelegationNode{
			{ID: "node_deploy", TaskID: "t_9", Objective: "Run migration script", Deliverable: "Schema v2", Owner: "child", State: "blocked", ChildID: "child_doubt", Attempt: 1},
		},
	}
	work := WorkSnapshot{
		RunID: "run_root",
		Tasks: taskmanager.Snapshot{Tasks: []taskmanager.Task{{ID: "t_9", Name: "Migrate schema", Status: taskmanager.StatusInProgress}}},
		Plan:  plan,
		Children: []Child{
			{ID: "child_doubt", Status: ChildFailed, Outcome: Result{State: "in_doubt", Checkpoint: 11}},
		},
	}
	sup := SupervisionProjection{
		Plan: plan,
		Snapshot: SupervisionSnapshot{
			Assignments: []SupervisionAssignment{
				{NodeID: "node_deploy", RunID: "child_doubt", State: "blocked", Reason: "uncertain_effect", Attempt: 1},
			},
		},
	}
	task := DeriveTaskState(work, sup, nil, summarizer.ClassificationContext{}, summarizer.TaskState{}, 1)
	if !strings.Contains(task.FailureOrUncertainty, "in_doubt") || task.Status != "blocked" {
		t.Fatalf("expected uncertain in_doubt outcome preserved, got status=%q uncertainty=%q", task.Status, task.FailureOrUncertainty)
	}

	// Case B: Without a formal plan, provider/transport retries NEVER increment Attempt (stays 0).
	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Refactor counter.go for cleaner safety margin"}}},
		{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "call_1", Name: "http_fetch"}}},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{
			ToolCallID: "call_1",
			ToolName:   "http_fetch",
			IsError:    true,
			Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: "HTTP 429 rate limit exceeded, transport retry scheduled"}},
		}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Could not verify whether remote write committed; uncertain whether retry duplicated effect."}}},
	}
	noPlanTask := DeriveTaskState(WorkSnapshot{}, SupervisionProjection{}, msgs, summarizer.ClassificationContext{}, summarizer.TaskState{}, 1)
	if noPlanTask.Attempt != 0 {
		t.Fatalf("expected Attempt == 0 without formal plan even after transport retry, got %d", noPlanTask.Attempt)
	}
	if !strings.Contains(noPlanTask.Objective, "Refactor counter.go") {
		t.Fatalf("expected observable objective from latest human message, got %q", noPlanTask.Objective)
	}
	if !strings.Contains(strings.ToLower(noPlanTask.FailureOrUncertainty), "uncertain") {
		t.Fatalf("expected uncertain assistant result preserved, got %q", noPlanTask.FailureOrUncertainty)
	}
}

func TestDeriveTaskStateGoalSwitchClosesPriorObjectiveAndClearsStaleFailures(t *testing.T) {
	prior := summarizer.TaskState{
		Objective:            "Fix SQLite busy_timeout lock bug",
		Status:               "blocked",
		Attempt:              3,
		FailureOrUncertainty: "SQLITE_BUSY on table runs",
		Uncertainty:          "SQLITE_BUSY on table runs",
		RejectedAttempts:     []string{"node_old: bad patch"},
		RecentActions:        []string{"tool run_command (error)"},
	}

	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Fix SQLite busy_timeout lock bug"}}},
		{Role: ai.RoleAssistant, ToolCalls: []ai.ToolCall{{ID: "c1", Name: "run_command"}}},
		{Role: ai.RoleToolResult, ToolResult: &ai.ToolResult{
			ToolCallID: "c1", ToolName: "run_command", IsError: true,
			Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "SQLITE_BUSY error"}},
		}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Forget that, let's switch to writing dark theme colors in TUI."}}},
	}

	next := DeriveTaskState(WorkSnapshot{}, SupervisionProjection{}, msgs, summarizer.ClassificationContext{}, prior, 2)
	if !strings.Contains(next.Objective, "dark theme colors") {
		t.Fatalf("expected switched objective, got %q", next.Objective)
	}
	if next.FailureOrUncertainty != "" || next.Uncertainty != "" {
		t.Fatalf("expected stale failure cleared after goal switch, got %q", next.FailureOrUncertainty)
	}
	if next.Attempt != 0 || len(next.RejectedAttempts) != 0 {
		t.Fatalf("expected stale attempt/rejections cleared after goal switch, got attempt=%d rej=%+v", next.Attempt, next.RejectedAttempts)
	}
	if len(next.History) != 1 || next.History[0].Objective != prior.Objective || next.History[0].Attempt != 3 {
		t.Fatalf("expected prior objective closed in History, got %+v", next.History)
	}
}

func TestOrganizeContextRevisionSkipsRecursiveReindexingOfSessionContextReadAndConsumesNotesOnce(t *testing.T) {
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_org_1"}
	policy := summarizer.BudgetPolicy{TailTargetTokens: 60, SafetyMarginPct: 0}
	counter := summarizer.NewLocalCounter("gpt-5", policy)

	// Revision 1: archive initial prefix and consolidate note rev 1.
	ledger := summarizer.NewNoteLedger()
	_, _, err := ledger.Add("root", "session", "Checkpoint uses WAL mode", now)
	if err != nil {
		t.Fatalf("add note: %v", err)
	}

	msgsRev1 := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Sempre preserve compatibilidade SQLite. " + strings.Repeat("detalhe inicial ", 35)}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("investigação inicial do banco ", 35)}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("cauda recente ativa ", 20)}}},
	}

	// Build expected first segment ID by letting Revision 1 organize without summary first or with mock summary.
	mockSum1 := &layersMockSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: summarizer.SummaryHeadingDecisions + "\n- Verified SQLite WAL setup.\n" + summarizer.SummaryHeadingOutcomes + "\n- Continue testing.\n"},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}

	res1, err := OrganizeContextRevision(t.Context(), OrganizeInput{
		Scope:             scope,
		HeadRun:           "run_1",
		Messages:          msgsRev1,
		Counter:           counter,
		Policy:            policy,
		Notes:             ledger,
		Summarizer:        mockSum1,
		StreamRequest:     providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}},
		SummaryInputLimit: 4096,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("OrganizeContextRevision rev 1 failed: %v", err)
	}
	if len(res1.NewSegments) == 0 || len(res1.Manifest.SegmentIDs) == 0 {
		t.Fatalf("expected archived segments in rev 1, got %+v", res1)
	}
	if res1.NotesConsumedUpTo != 1 || len(ledger.ActiveNotes(10, 0, counter)) != 1 {
		t.Fatalf("expected NotesConsumedUpTo=1 without mutating caller ledger, got consumed=%d active=%d", res1.NotesConsumedUpTo, len(ledger.ActiveNotes(10, 0, counter)))
	}
	ledger.MarkConsumed(res1.NotesConsumedUpTo)
	if len(ledger.ActiveNotes(10, 0, counter)) != 0 {
		t.Fatalf("expected note rev 1 marked consumed after caller commit, got active=%d", len(ledger.ActiveNotes(10, 0, counter)))
	}

	// Verify pure session_context_read group with opera_no_reindex:true and zero segment refs is skipped.
	noReindexMeta, _ := json.Marshal(map[string]any{"opera_no_reindex": true})
	pure, refs := inspectContextReadGroup([]ai.Message{
		{
			Role:      ai.RoleAssistant,
			ToolCalls: []ai.ToolCall{{ID: "tc_empty", Name: SessionContextReadToolName, Arguments: json.RawMessage(`{"action":"search","query":"none"}`)}},
		},
		{
			Role: ai.RoleToolResult,
			ToolResult: &ai.ToolResult{
				ToolCallID: "tc_empty",
				ToolName:   SessionContextReadToolName,
				Metadata:   noReindexMeta,
			},
		},
	}, nil)
	if !pure || len(refs) != 0 {
		t.Fatalf("expected opera_no_reindex:true with 0 refs to be treated as pureContextRead, got pure=%v refs=%v", pure, refs)
	}

	// Publish rev 1 into in-memory ContextArchive to verify full Stage 04 compatibility.
	store := newMemArchiveStore()
	archive := &ContextArchive{Store: store}
	published1, err := archive.PublishRevision(t.Context(), scope, res1.Manifest, res1.NewSegments, res1.Payloads, res1.NewIndexPages)
	if err != nil {
		t.Fatalf("PublishRevision rev 1 failed: %v", err)
	}
	origSegID := published1.SegmentIDs[0]

	// Revision 2: append a session_context_read call/result that fetches origSegID,
	// plus enough new tail messages to push the session_context_read group into the archived prefix!
	readCallArgs, _ := json.Marshal(map[string]any{"action": "read", "id": origSegID, "limit": 1000})
	readResultDetails, _ := json.Marshal(map[string]any{ContextReadSourceSegmentsKey: []string{origSegID}})
	msgsRev2 := append(slices.Clone(msgsRev1),
		ai.Message{
			Role:      ai.RoleAssistant,
			ToolCalls: []ai.ToolCall{{ID: "call_ctx_read", Name: SessionContextReadToolName, Arguments: readCallArgs}},
		},
		ai.Message{
			Role: ai.RoleToolResult,
			ToolResult: &ai.ToolResult{
				ToolCallID: "call_ctx_read",
				ToolName:   SessionContextReadToolName,
				Content: []ai.ContentBlock{{
					Type:    ai.ContentText,
					Text:    "[" + origSegID + " p1/1] COPIED_ARCHIVED_CONTENT_UNIQUE_TOKEN_DO_NOT_REINDEX " + strings.Repeat("copied text ", 40),
					Details: readResultDetails,
				}},
			},
		},
		ai.Message{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("nova cauda longa mantendo 20k ", 25)}}},
	)

	mockSum2 := &layersMockSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: summarizer.SummaryHeadingDecisions + "\n- Consulted " + origSegID + " cleanly.\n" + summarizer.SummaryHeadingOutcomes + "\n- Ready.\n"},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}

	res2, err := OrganizeContextRevision(t.Context(), OrganizeInput{
		Scope:             scope,
		HeadRun:           "run_1",
		Messages:          msgsRev2,
		Counter:           counter,
		Policy:            policy,
		PriorManifest:     &published1,
		PriorIndexEntries: res1.AllIndexEntries,
		Notes:             ledger, // Note rev 1 is ALREADY consumed; must NOT be re-concatenated!
		Summarizer:        mockSum2,
		StreamRequest:     providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}},
		SummaryInputLimit: 4096,
		Now:               now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("OrganizeContextRevision rev 2 failed: %v", err)
	}

	// Verify session_context_read group linked origSegID and did NOT create a duplicate segment containing the copied payload!
	if !slices.Contains(res2.LinkedSegmentRefs, origSegID) {
		t.Fatalf("expected original segment %s in LinkedSegmentRefs, got %+v", origSegID, res2.LinkedSegmentRefs)
	}
	for segID, body := range res2.Payloads {
		if strings.Contains(body, "COPIED_ARCHIVED_CONTENT_UNIQUE_TOKEN_DO_NOT_REINDEX") {
			t.Fatalf("session_context_read output was recursively re-indexed into new segment %s", segID)
		}
	}
	// Verify already-consumed note rev 1 was NOT re-sent in consolidation input!
	if len(mockSum2.requests) != 1 {
		t.Fatalf("expected 1 consolidation call in rev 2, got %d", len(mockSum2.requests))
	}
	sentDelta := mockSum2.requests[0].Context.Messages[0].Content[0].Text
	if strings.Contains(sentDelta, "Checkpoint uses WAL mode") {
		t.Fatalf("already-consumed note was re-concatenated in rev 2 consolidation:\n%s", sentDelta)
	}
	if strings.Contains(sentDelta, "COPIED_ARCHIVED_CONTENT_UNIQUE_TOKEN_DO_NOT_REINDEX") {
		t.Fatalf("session_context_read payload leaked into rev 2 summary delta:\n%s", sentDelta)
	}

	// Publish rev 2 cleanly via CAS!
	published2, err := archive.PublishRevision(t.Context(), scope, res2.Manifest, res2.NewSegments, res2.Payloads, res2.NewIndexPages)
	if err != nil {
		t.Fatalf("PublishRevision rev 2 failed: %v", err)
	}
	if published2.Version != 2 {
		t.Fatalf("expected published manifest version 2, got %d", published2.Version)
	}
}

func TestOrganizeContextRevisionNeverProducesPublishableManifestOnFailedStream(t *testing.T) {
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_fail"}
	policy := summarizer.BudgetPolicy{TailTargetTokens: 40, SafetyMarginPct: 0}
	counter := summarizer.NewLocalCounter("gpt-5", policy)

	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("old prefix message ", 30)}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("old answer ", 30)}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("current tail ", 20)}}},
	}

	// Stream ends without StopEvent!
	brokenSum := &layersMockSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: summarizer.SummaryHeadingDecisions + "\n- partial"},
		}},
	}

	res, err := OrganizeContextRevision(t.Context(), OrganizeInput{
		Scope:             scope,
		HeadRun:           "run_fail",
		Messages:          msgs,
		Counter:           counter,
		Policy:            policy,
		Summarizer:        brokenSum,
		StreamRequest:     providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}},
		SummaryInputLimit: 4096,
	})
	if !errors.Is(err, summarizer.ErrSummaryIncomplete) {
		t.Fatalf("expected ErrSummaryIncomplete, got %v", err)
	}
	if res.Manifest.FormatVersion != 0 || res.Manifest.Summary.Content() != "" || len(res.Manifest.SegmentIDs) != 0 {
		t.Fatalf("failed stream must never produce a publishable manifest, got %+v", res.Manifest)
	}
	if res.SummaryResult == nil || res.SummaryResult.Attempts != 1 {
		t.Fatalf("expected failed inference attempt to still be accounted for, got %+v", res.SummaryResult)
	}
}

func TestOrganizeContextRevisionLinksRulesToPriorSegments(t *testing.T) {
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_rule_link"}
	policy := summarizer.BudgetPolicy{TailTargetTokens: 40, SafetyMarginPct: 0}
	counter := summarizer.NewLocalCounter("gpt-5", policy)

	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Always use tabs for indentation in Go files."}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("acknowledged ", 20)}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("later turn ", 25)}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("later reply ", 25)}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("current tail ", 20)}}},
	}

	priorSegID := "seg_aaaa11112222"
	priorManifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Version:       1,
		Scope:         scope,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 2, TailStart: 2, PinnedRequestIndex: -1},
		SegmentIDs:    []string{priorSegID},
		Summary: summarizer.SummaryLayer{
			Markdown:      summarizer.SummaryHeadingDecisions + "\n- Initial rule noted (" + priorSegID + ").\n" + summarizer.SummaryHeadingOutcomes + "\n- Ready.\n",
			CoverageCount: 2,
		},
	}
	priorEntries := []summarizer.IndexEntry{{
		SegmentID:    priorSegID,
		StartOrdinal: 0,
		EndOrdinal:   2,
	}}
	sum := &layersMockSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: summarizer.SummaryHeadingDecisions + "\n- Continued (" + priorSegID + ").\n" + summarizer.SummaryHeadingOutcomes + "\n- Done.\n"},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	res, err := OrganizeContextRevision(t.Context(), OrganizeInput{
		Scope:             scope,
		HeadRun:           "run_rule_link",
		Messages:          msgs,
		Counter:           counter,
		Policy:            policy,
		PriorManifest:     &priorManifest,
		PriorIndexEntries: priorEntries,
		Summarizer:        sum,
		StreamRequest:     providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}},
		SummaryInputLimit: 4096,
	})
	if err != nil {
		t.Fatalf("OrganizeContextRevision: %v", err)
	}
	if len(res.Manifest.Rules) == 0 {
		t.Fatal("expected human rule at ordinal 0 to be extracted")
	}
	foundLinked := false
	for _, r := range res.Manifest.Rules {
		if r.OriginOrdinal == 0 && r.OriginSegmentID == priorSegID {
			foundLinked = true
		}
	}
	if !foundLinked {
		t.Fatalf("expected rule at ordinal 0 to link to prior segment %s, got %+v", priorSegID, res.Manifest.Rules)
	}
}

func TestSplitDurableAndHookMessagesBoundaries(t *testing.T) {
	raw := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "durable prompt"}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "durable reply"}}},
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "untagged hook resource"}}},
	}

	// Exact durable length splits cleanly and tags trailing hook message.
	durable, hooks := splitDurableAndHookMessages(WithDurableTranscriptLen(t.Context(), 2), raw, false)
	if len(durable) != 2 || len(hooks) != 1 {
		t.Fatalf("n=2: expected (2, 1), got (%d, %d)", len(durable), len(hooks))
	}
	if summarizer.ClassifyMessage(2, hooks[0], summarizer.ClassificationContext{DurableTranscript: 2, DurableTranscriptSet: true}) != summarizer.OriginHookResource {
		t.Fatalf("expected trailing hook message tagged as OriginHookResource")
	}

	// n=0 treats entire raw slice as hook resources.
	durable, hooks = splitDurableAndHookMessages(WithDurableTranscriptLen(t.Context(), 0), raw, false)
	if len(durable) != 0 || len(hooks) != 3 {
		t.Fatalf("n=0: expected (0, 3), got (%d, %d)", len(durable), len(hooks))
	}

	// n=len(raw) keeps all durable messages with zero hooks.
	durable, hooks = splitDurableAndHookMessages(WithDurableTranscriptLen(t.Context(), len(raw)), raw, false)
	if len(durable) != 3 || len(hooks) != 0 {
		t.Fatalf("n=len(raw): expected (3, 0), got (%d, %d)", len(durable), len(hooks))
	}

	// Out-of-bounds n (< 0 or > len(raw)) falls back safely without panicking.
	for _, bad := range []int{-1, len(raw) + 5} {
		durable, hooks = splitDurableAndHookMessages(WithDurableTranscriptLen(t.Context(), bad), raw, false)
		if len(durable)+len(hooks) != len(raw) {
			t.Fatalf("n=%d: expected partition sum %d, got %d+%d", bad, len(raw), len(durable), len(hooks))
		}
	}
}

type noteCASConflictOnceStore struct {
	*memoryCASStore
	conflictsLeft int
	casCalls      int
	putCalls      int
}

func (s *noteCASConflictOnceStore) Put(ctx context.Context, bucket, key string, value any) error {
	s.putCalls++
	return s.memoryCASStore.Put(ctx, bucket, key, value)
}

func (s *noteCASConflictOnceStore) CAS(ctx context.Context, bucket, key string, expected uint64, value any) error {
	s.casCalls++
	if s.conflictsLeft > 0 {
		s.conflictsLeft--
		// Simulate a concurrent writer advancing version by inserting another note.
		var cur *summarizer.NoteLedger
		if doc, err := s.Get(ctx, bucket, key); err == nil && len(doc.Data) > 0 {
			cur = summarizer.NewNoteLedger()
			_ = json.Unmarshal(doc.Data, cur)
		} else {
			cur = summarizer.NewNoteLedger()
		}
		_, _, _ = cur.Add("peer", "session", "concurrent note from peer", time.Now().UTC())
		_ = s.memoryCASStore.CAS(ctx, bucket, key, expected, cur)
		return records.ErrConflict
	}
	return s.memoryCASStore.CAS(ctx, bucket, key, expected, value)
}

func TestCommitNoteLedgerUsesRecordsCASWhenSessionMemoryNil(t *testing.T) {
	store := &noteCASConflictOnceStore{
		memoryCASStore: newMemoryCASStore(),
		conflictsLeft:  1,
	}
	svc := &Service{Records: store} // SessionMemory intentionally nil.
	rec, rev, err := svc.appendNoteLedger(t.Context(), "sess_cas_notes", "agent", "session", "local note after conflict")
	if err != nil {
		t.Fatalf("appendNoteLedger: %v", err)
	}
	if rec.ID == "" || rev < 2 {
		t.Fatalf("expected merged revision >= 2, got rec=%+v rev=%d", rec, rev)
	}
	if store.putCalls != 0 {
		t.Fatalf("expected zero non-CAS Put calls when Records implements versionedRecords, got %d", store.putCalls)
	}
	if store.casCalls != 2 {
		t.Fatalf("expected 2 CAS attempts (1 conflict + 1 retry), got %d", store.casCalls)
	}
	ledger, _, err := svc.loadNoteLedger(t.Context(), "sess_cas_notes")
	if err != nil {
		t.Fatalf("loadNoteLedger: %v", err)
	}
	if len(ledger.Records) != 2 {
		t.Fatalf("expected both concurrent peer note and local note preserved, got %+v", ledger.Records)
	}
}
