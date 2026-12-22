package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestSupervisionRendersBelowComposer(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 80, 24
	m.run.stream = testRunStream{id: "run"}
	m.composer.editor.SetValue("draft")
	m.todoTasks = []TaskItem{{ID: "1", Name: "Review"}}
	m.subagents = []SubagentItem{
		{Name: "catalogo", Status: "review"},
		{Name: "done", Status: "accepted"},
		{Name: "sessao\n", Status: "running"},
	}
	m.resize()
	view := ansi.Strip(m.View().Content)
	want := "Subagents · 2 open"
	todos, draft, agents := strings.Index(view, "● Todos (0/1)\n  └─ ○ Review"), strings.Index(view, "draft"), strings.Index(view, want)
	if todos < 0 || draft <= todos || agents <= draft || strings.Index(view, "Esc") <= agents || !strings.Contains(view, "Awaiting review") || strings.Contains(view, "Evidence:") || strings.Contains(view, "finished") {
		t.Fatalf("unexpected activity layout:\n%s", view)
	}
	m.width, m.height = 35, 12
	m.resize()
	view = ansi.Strip(m.View().Content)
	if !strings.Contains(view, "draft") || !strings.Contains(view, "Esc") {
		t.Fatalf("lost controls after resize:\n%s", view)
	}
}

func TestAgentsInspectionKeepsSafeStateAccessibleAndRestoresFocus(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 120, 40
	m.composer.editor.SetValue("/agents")
	m.composer.editor.Focus()
	report := execution.SupervisionSnapshot{
		RunID: "root-run",
		Plan:  &execution.SupervisionPlan{Decision: "delegate", Reason: "delegation_selected", Revision: 2, State: "review", NextAction: "inspect_evidence_and_review"},
		Assignments: []execution.SupervisionAssignment{
			{
				NodeID: "optional", AssignmentOwner: "parent", State: "abandoned", DeliveryState: "abandoned",
				AbandonedBy: "root-run", AbandonReason: "No longer needed", Reason: "assignment_abandoned", NextAction: "inspect_abandonment",
			},
			{
				NodeID: "dependent", AssignmentOwner: "child", State: "blocked_dependency", DeliveryState: "blocked",
				Reason: "required_dependency_abandoned", NextAction: "revise_plan",
			},
			{
				NodeID: "dependent-chain", AssignmentOwner: "child", State: "blocked_dependency", DeliveryState: "blocked",
				Reason: "required_dependency_abandoned", NextAction: "revise_plan",
			},
			{
				NodeID: "optional-dependent", AssignmentOwner: "child", Optional: true, State: "blocked_dependency", DeliveryState: "blocked",
				Reason: "required_dependency_abandoned", NextAction: "revise_or_close_assignment",
			},
			{
				NodeID: "old-review", RunID: "old-run", AssignmentOwner: "child", State: "rejected", RunState: "completed", DeliveryState: "ready_for_review", ReviewDecision: "rejected", Archived: true,
				CurrentNodeID: "retry-review", CurrentAttempt: 2, CurrentOwner: "child", Reason: "rejected_archived", Attempt: 1,
				Evidence: execution.EvidenceProjection{Available: true, Kind: "review_recorded"}, NextAction: "inspect_history_and_current_attempt",
			},
			{
				NodeID: "takeover", RunID: "old-child-run", AssignmentOwner: "child", State: "blocked", RunState: "failed", DeliveryState: "refused", Archived: true,
				CurrentNodeID: "takeover", CurrentAttempt: 2, CurrentOwner: "parent", Attempt: 1, NextAction: "inspect_history_and_current_attempt",
			},
			{
				NodeID: "takeover", AssignmentOwner: "parent", State: "running", Reason: "parent_work_active", Attempt: 2,
				NextAction: "continue_parent_work",
			},
			{
				NodeID: "retry-review", RunID: "child-run", AssignmentOwner: "child", State: "accepted", RunState: "completed", DeliveryState: "ready_for_review", ReviewDecision: "accepted", Reason: "accepted_by_parent", Attempt: 2,
				Evidence: execution.EvidenceProjection{Available: true, Kind: "parent_review"}, NextAction: "continue_dependent_work",
			},
			{
				NodeID: "review-cli", RunID: "review-run", AssignmentOwner: "child", State: "review", RunState: "completed", DeliveryState: "partial", Reason: "awaiting_parent_review", Attempt: 2,
				ReviewDecision: "",
				Evidence:       execution.EvidenceProjection{Available: true, Kind: "child_result", Checkpoint: 8}, NextAction: "inspect_evidence_and_review",
			},
			{
				NodeID: "retry-ready", RunID: "retry-run", AssignmentOwner: "child", State: "rejected", RunState: "completed", DeliveryState: "rejected", Attempt: 1,
				NextAction: "request_correction_retry_or_takeover",
			},
		},
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	m.showReport("agents", string(raw))
	if !m.overlay.selecting || m.animate() != nil {
		t.Fatal("agents view did not open as a keyboard selector or scheduled motion")
	}
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"optional · abandoned", "abandoned by root-run", "No longer needed", "dependent · blocked_dependency", "dependent-chain · blocked_dependency", "optional-dependent · blocked_dependency", "required dependency abandoned", "next: revise plan", "next: revise or close", "old-review · rejected → retry-review #2", "run completed", "delivery ready_for_review", "owner child", "takeover · running", "owner parent", "attempt 2", "takeover · blocked → takeover #2", "run failed", "delivery refused", "attempt 1", "retry-review · accepted", "delivery partial", "evidence", "next: review", "retry-ready · rejected"} {
		if !strings.Contains(view, want) {
			t.Fatalf("safe supervision field %q missing from accessible view:\n%s", want, view)
		}
	}
	if strings.Contains(view, "\x1b[") || strings.Contains(view, "prompt") || strings.Contains(view, "process_owner") {
		t.Fatalf("agents view contains styling or private fields: %q", view)
	}
	if next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}); next.(model).overlay.selecting {
		t.Fatal("Esc did not close the temporary agents view")
	} else {
		m = next.(model)
	}
	if !m.composer.editor.Focused() || m.composer.editor.Value() != "/agents" {
		t.Fatal("closing agents did not restore composer focus and draft")
	}
	m.width, m.height = 32, 10
	m.resize()
	view = ansi.Strip(m.View().Content)
	for _, line := range strings.Split(view, "\n") {
		if ansi.StringWidth(line) > m.width {
			t.Fatalf("resized agents view exceeds terminal width: %q", line)
		}
	}
}

func TestCorrectionRetryActionIsReadableInAgentsView(t *testing.T) {
	if got := compactSupervisionAction("request_correction_retry_or_takeover"); got != "retry or take over" {
		t.Fatalf("correction retry action = %q", got)
	}
	if got := compactSupervisionAction("takeover_preferred_or_change_retry_strategy"); got != "take over preferred" {
		t.Fatalf("repeated rejection action = %q", got)
	}
}

func TestNoProgressDiagnosticIsVisibleInAgentsView(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 160, 24
	m.showReport("agents", `{"run_id":"root","plan":{"decision":"delegate","state":"blocked","next_action":"review_or_replan"},"assignments":[],"no_progress":{"kind":"repeated_error","count":2,"threshold":2,"next_action":"inspect_current_supervision_and_change_strategy","available_actions":["inspect_current_supervision_and_change_strategy","continue_parent_work"]}}`)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "No progress detected") || !strings.Contains(view, "repeated error") || !strings.Contains(view, "inspect and change strategy") || !strings.Contains(view, "actions: inspect_current_supervision_and_change_strategy, continue_parent_work") {
		t.Fatalf("no-progress recovery diagnostic missing from agents view:\n%s", view)
	}
}

func TestNoProgressDiagnosticRemainsReadableWithoutColor(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.showReport("agents", `{"run_id":"root","assignments":[],"no_progress":{"kind":"equivalent_replanning","count":3,"threshold":3,"next_action":"change_strategy_or_continue_useful_work"}}`)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "No progress detected") || !strings.Contains(view, "change strategy or continue") {
		t.Fatalf("no-progress action is not textually readable:\n%s", view)
	}
}

func TestSupersededAlternativeSubagentsAreNotShownAsOpen(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 100, 24
	m.run.stream = testRunStream{id: "run"}
	m.subagents = []SubagentItem{
		{ID: "alt-loser", Name: "alt-loser", Status: "superseded", Owner: "child"},
	}
	if rows := m.agentRows(4, true); rows != "" {
		t.Fatalf("superseded alternative rendered as open subagent:\n%s", rows)
	}
}

func TestStaleSubagentSnapshotIsDiscarded(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.subagentRunID, m.subagentGeneration = "current-run", 4
	m.subagents = []SubagentItem{{Name: "current", Status: "running"}}
	next, cmd := m.Update(subagentSnapshotMsg{
		runID: "old-run", generation: 3,
		items: []SubagentItem{{Name: "private-old", Status: "review"}},
	})
	updated := next.(model)
	if cmd != nil || len(updated.subagents) != 1 || updated.subagents[0].Name != "current" {
		t.Fatalf("stale supervision response changed current state: %+v", updated.subagents)
	}
}

func TestSubagentListFitsRowAndColumnLimits(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width = 30
	m.run.stream = testRunStream{id: "run"}
	m.subagents = []SubagentItem{
		{Name: "one", Status: "running"},
		{Name: "two", Status: "running"},
		{Name: "three", Status: "running"},
	}
	for rows := 0; rows <= 7; rows++ {
		view := ansi.Strip(m.subagentListView(rows))
		if view != "" && strings.Count(view, "\n")+1 > rows {
			t.Fatalf("overflow in %d rows: %q", rows, view)
		}
		for _, line := range strings.Split(view, "\n") {
			if ansi.StringWidth(line) > m.contentWidth() {
				t.Fatalf("overflow: %q", line)
			}
		}
		if rows == 3 && (!strings.Contains(view, "one") || strings.Contains(view, "Working") || !strings.Contains(view, "+2 more")) {
			t.Fatalf("compact list: %q", view)
		}
	}
	m.run.stream = nil
	if m.subagentListView(7) != "" {
		t.Fatal("idle chat retained subagents")
	}
}

func TestSubagentTimerUnits(t *testing.T) {
	for seconds, want := range map[int]string{0: "0s", 10: "10s", 59: "59s", 60: "1m 00s", 80: "1m 20s", 3599: "59m 59s", 3600: "1h 00m", 3840: "1h 04m"} {
		d := time.Duration(seconds) * time.Second
		if got := subagentTimer(palette{}, &d); got != want {
			t.Errorf("%ds: got %q, want %q", seconds, got, want)
		}
	}
}

func TestSubagentRowsKeepSupervisionDetailsInInspector(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("root")
	m.width, m.height = 100, 24
	m.subagents = []SubagentItem{{
		ID: "child", Name: "review", Owner: "child", Status: "review", RunState: "completed",
		DeliveryState: "partial", Attempt: 2,
	}}

	view := ansi.Strip(m.subagentListView(4))
	if view != "Subagents · 1 open\n  review  — · Awaiting review" {
		t.Fatalf("unexpected review row: %q", view)
	}
}

func TestParentOwnedAssignmentShowsOwner(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width = 60
	m.run.stream = testRunStream{id: "root"}
	m.subagents = []SubagentItem{{Name: "repair", Owner: "parent", Status: "running", Attempt: 2}}
	view := ansi.Strip(m.subagentListView(4))
	if !strings.Contains(view, "Parent owns assignment") || strings.Contains(view, "1 running") {
		t.Fatalf("parent-owned assignment lost its owner: %q", view)
	}
}

func TestSubagentDescriptionStaysStableAcrossChildEvents(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true).withTestRun("root")
	m.width, m.height = 80, 24
	m.subagentRunID = "root"
	send := func(id string, seq uint64, kind, data string) {
		m.updateConversationEvent(&execution.Event{RunID: id, ParentRunID: "root", Sequence: seq, Type: kind, Data: []byte(data)})
	}
	send("a", 2, "tool_started", `{"tool_call":{"name":"read_file","arguments":{"path":"private/stream.go"}}}`)
	send("a", 1, "thinking_delta", `{"thinking_delta":"private"}`)
	send("b", 1, "tool_started", `{"tool_call":{"name":"bash","arguments":{"command":"private"}}}`)
	short, long := 10*time.Second, 80*time.Second
	items := []SubagentItem{{ID: "a", Name: "実行", Description: "Check CLI\nprivate", Status: "running", RunState: "running", DeliveryState: "in_progress", Owner: "child", Attempt: 1, Elapsed: &short}, {ID: "b", Name: "tests", Status: "running", Elapsed: &long}}
	next, _ := m.Update(subagentSnapshotMsg{runID: "root", generation: m.subagentGeneration, items: items})
	m = next.(model)
	want := "Subagents · 2 running\n  実行      10s · Check CLI\n  tests  1m 20s"
	if got := ansi.Strip(m.subagentListView(9)); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	send("a", 3, "tool_completed", "{}")
	send("a", 4, "text_delta", `{"text_delta":"private"}`)
	if got := ansi.Strip(m.subagentListView(9)); got != want {
		t.Fatalf("description changed: %q", got)
	}
}

func TestNarrowSubagentRowsPrioritizeApproval(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true).withTestRun("root")
	m.width = 34
	elapsed := 80 * time.Second
	m.subagents = []SubagentItem{{Name: "scan-source-long", Status: "blocked_approval", Elapsed: &elapsed}}
	view := ansi.Strip(m.subagentListView(2))
	if !strings.Contains(view, "Awaiting approval") || strings.Contains(view, "1m 20s") {
		t.Fatalf("approval obscured: %q", view)
	}
}
