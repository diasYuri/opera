package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestDelayedAndDuplicateToolResultsStayCorrelated(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("run-a")
	m.conversation.display = "auto"
	deliver := func(event execution.Event) {
		t.Helper()
		next, _ := m.Update(runUpdateMsg{
			runIdentity: m.run.identity(),
			open:        true,
			update:      execution.Update{Event: &event},
		})
		m = next.(model)
	}

	deliver(execution.Event{RunID: "run-a", Sequence: 1, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"shared-call","name":"edit"}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 3, Type: "message_started"})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"shared-call","tool_name":"edit","content":[{"text":"accepted result"}]}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"shared-call","tool_name":"edit","is_error":true,"content":[{"text":"stale duplicate"}]}}`)})

	settled, _ := m.terminalUpdate(execution.Update{Result: &execution.Result{ID: "run-a", State: "completed", ExitCode: 0, Text: "Done"}})
	m = settled.(model)
	if got := m.renderConversation(); !strings.Contains(got, "Ran edit") || strings.Contains(got, "without result") {
		t.Fatalf("delayed completion was presented as missing: %q", got)
	}
	m.conversation.display = "full"
	if got := m.renderConversation(); !strings.Contains(got, "accepted result") || strings.Contains(got, "stale duplicate") || strings.Contains(got, "Failed · edit") {
		t.Fatalf("duplicate result changed the completed call: %q", got)
	}
}

func TestToolCallIdentityIncludesRunAndLateStartCannotEraseResult(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("run-a")
	m.conversation.display = "full"
	deliver := func(event execution.Event) {
		t.Helper()
		next, _ := m.Update(runUpdateMsg{
			runIdentity: m.run.identity(),
			open:        true,
			update:      execution.Update{Event: &event},
		})
		m = next.(model)
	}

	deliver(execution.Event{RunID: "run-a", Sequence: 1, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"reused-call","name":"edit"}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"reused-call","tool_name":"edit","content":[{"text":"run a result"}]}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 3, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"reused-call","name":"edit"}}`)})
	settled, _ := m.terminalUpdate(execution.Update{Result: &execution.Result{ID: "run-a", State: "completed", ExitCode: 0, Text: "A done"}})
	m = settled.(model)

	m = m.withTestRun("run-b")
	deliver(execution.Event{RunID: "run-b", Sequence: 1, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"reused-call","name":"edit"}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 4, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"reused-call","tool_name":"edit","content":[{"text":"late run a result"}]}}`)})
	settled, _ = m.terminalUpdate(execution.Update{Result: &execution.Result{ID: "run-b", State: "completed", ExitCode: 0, Text: "B done"}})
	m = settled.(model)

	got := m.renderConversation()
	if strings.Count(got, "edit · Completed") != 1 || strings.Count(got, "edit · No result") != 1 {
		t.Fatalf("run-specific tool states were conflated: %q", got)
	}
	if strings.Count(got, "run a result") != 1 || strings.Contains(got, "late run a result") {
		t.Fatalf("late event replaced the result for its run: %q", got)
	}
}
