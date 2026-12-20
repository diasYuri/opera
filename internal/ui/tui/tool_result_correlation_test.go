package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestProjectedSubagentToolResultCorrelatesInConversation(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	const callID = "provider-call-private"
	project := func(kind string, sequence uint64, payload string) execution.Event {
		return execution.ProjectForegroundEvent(execution.Event{
			Type: kind, RunID: "run-a", Sequence: sequence, Data: json.RawMessage(payload),
		})
	}
	started := project("tool_started", 1, `{"tool_call":{"id":"`+callID+`","name":"subagent_spawn","arguments":{"prompt":"private prompt"}}}`)
	completed := project("tool_completed", 2, `{"tool_result":{"tool_call_id":"`+callID+`","tool_name":"subagent_spawn","content":[{"text":"private result"}]}}`)
	var startPayload, resultPayload struct {
		ToolCall struct {
			ID string `json:"id"`
		} `json:"tool_call"`
		ToolResult struct {
			ToolCallID string `json:"tool_call_id"`
		} `json:"tool_result"`
	}
	if err := json.Unmarshal(started.Data, &startPayload); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(completed.Data, &resultPayload); err != nil {
		t.Fatal(err)
	}
	correlationKey := startPayload.ToolCall.ID
	if correlationKey == "" || correlationKey == callID || correlationKey != resultPayload.ToolResult.ToolCallID {
		t.Fatalf("projected tool IDs do not share a safe correlation key: start=%q result=%q", correlationKey, resultPayload.ToolResult.ToolCallID)
	}
	for _, projected := range []execution.Event{started, completed} {
		if strings.Contains(string(projected.Data), callID) || strings.Contains(string(projected.Data), "private prompt") || strings.Contains(string(projected.Data), "private result") {
			t.Fatalf("foreground projection exposed private subagent data: %s", projected.Data)
		}
	}

	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("run-a")
	m.conversation.display = "full"
	deliver := func(event execution.Event) {
		t.Helper()
		next, _ := m.Update(runUpdateMsg{runIdentity: m.run.identity(), open: true, update: execution.Update{Event: &event}})
		m = next.(model)
	}
	deliver(started)
	deliver(completed)
	if got := m.renderConversation(); !strings.Contains(got, "subagent_spawn · Completed") || strings.Contains(got, "without result") {
		t.Fatalf("TUI did not correlate the projected completion with its start: %q", got)
	}
}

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
	deliver(execution.Event{RunID: "run-a", Sequence: 4, Type: "message_delta", Text: "new response preview"})
	deliver(execution.Event{RunID: "run-a", Sequence: 5, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"new-call","name":"write_file","arguments":{"path":"current.go"}}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"shared-call","tool_name":"edit","content":[{"text":"accepted result"}]}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"shared-call","tool_name":"edit","is_error":true,"content":[{"text":"stale duplicate"}]}}`)})
	if m.text != "new response preview" || m.conversation.activity.text != toolActivity("Running", "write_file") {
		t.Fatalf("delayed result replaced newer live activity: text=%q activity=%q", m.text, m.conversation.activity.text)
	}
	newerTool := m.conversation.entries[m.conversation.entryIndexes[toolEntryIdentity("run-a", "new-call")]]
	if newerTool.state != "Running" {
		t.Fatalf("delayed result changed the newer tool state: %+v", newerTool)
	}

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

func TestDelayedCompletionUpdatesActivityWhenOnlyCheckpointWasNewer(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("run-a")
	deliver := func(event execution.Event) {
		t.Helper()
		next, _ := m.Update(runUpdateMsg{
			runIdentity: m.run.identity(),
			open:        true,
			update:      execution.Update{Event: &event},
		})
		m = next.(model)
	}

	deliver(execution.Event{RunID: "run-a", Sequence: 1, Type: "tool_started", Data: []byte(`{"tool_call":{"id":"call-1","name":"edit"}}`)})
	deliver(execution.Event{RunID: "run-a", Sequence: 3, Type: "state_checkpointed"})
	deliver(execution.Event{RunID: "run-a", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"call-1","tool_name":"edit"}}`)})

	if got := m.statusLine(); got != "Completed · edit" {
		t.Fatalf("delayed result did not update its still-current live activity: %q", got)
	}
	entry := m.conversation.entries[m.conversation.entryIndexes[toolEntryIdentity("run-a", "call-1")]]
	if entry.state != "Completed" {
		t.Fatalf("historical tool entry state = %q, want Completed", entry.state)
	}
}

func TestSameToolCompletionPreservesNewerActivitySequence(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true).withTestRun("run-a")
	deliver := func(sequence uint64, kind, data string) {
		t.Helper()
		event := execution.Event{RunID: "run-a", Sequence: sequence, Type: kind, Data: []byte(data)}
		next, _ := m.Update(runUpdateMsg{
			runIdentity: m.run.identity(),
			open:        true,
			update:      execution.Update{Event: &event},
		})
		m = next.(model)
	}
	deliver(1, "tool_started", `{"tool_call":{"id":"edit-call","name":"edit"}}`)
	deliver(2, "tool_started", `{"tool_call":{"id":"write-call","name":"write_file"}}`)
	deliver(6, "tool_progress", `{"tool_progress":{"tool_call_id":"edit-call","tool_name":"edit","text":"still editing"}}`)
	deliver(3, "tool_completed", `{"tool_result":{"tool_call_id":"edit-call","tool_name":"edit"}}`)
	deliver(4, "tool_completed", `{"tool_result":{"tool_call_id":"write-call","tool_name":"write_file"}}`)

	if got := m.statusLine(); got != "Completed · edit" {
		t.Fatalf("older other-tool completion replaced the live activity: %q", got)
	}
	if m.conversation.activity.ownerSequence != 6 {
		t.Fatalf("same-tool completion moved the activity sequence backward: got %d, want 6", m.conversation.activity.ownerSequence)
	}
	for _, id := range []string{"edit-call", "write-call"} {
		entry := m.conversation.entries[m.conversation.entryIndexes[toolEntryIdentity("run-a", id)]]
		if entry.state != "Completed" {
			t.Errorf("tool %q state = %q, want Completed", id, entry.state)
		}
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

type countingSnapshotExecutor struct {
	terminalExecutor
	taskReads     int
	subagentReads int
}

func (e *countingSnapshotExecutor) TaskSnapshot(context.Context, string) (TaskSnapshot, error) {
	e.taskReads++
	return TaskSnapshot{Tasks: []TaskItem{{ID: "task-1", Name: "Current task", Status: "in_progress"}}}, nil
}

func (e *countingSnapshotExecutor) SubagentSnapshot(context.Context, string) ([]SubagentItem, error) {
	e.subagentReads++
	elapsed := time.Second
	return []SubagentItem{{ID: "child-1", Name: "Current child", Status: "accepted", Elapsed: &elapsed}}, nil
}

func TestDuplicateCompletionRefreshesSnapshotOnlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tool       string
		reads      func(*countingSnapshotExecutor) int
		generation func(model) uint64
		valid      func(model) bool
	}{
		{
			name: "task", tool: "task_create",
			reads:      func(e *countingSnapshotExecutor) int { return e.taskReads },
			generation: func(m model) uint64 { return m.todoGeneration },
			valid:      func(m model) bool { return len(m.todoTasks) == 1 && m.todoTasks[0].ID == "task-1" },
		},
		{
			name: "subagent", tool: "subagent_spawn",
			reads:      func(e *countingSnapshotExecutor) int { return e.subagentReads },
			generation: func(m model) uint64 { return m.subagentGeneration },
			valid:      func(m model) bool { return len(m.subagents) == 1 && m.subagents[0].ID == "child-1" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &countingSnapshotExecutor{}
			m := newModel(t.Context(), reader, execution.Request{}, true)
			m.run.prepare(m.ctx)
			m.run.stream = testRunStream{id: "run", events: nil}
			m.run.opening = false
			m.todoRunID, m.subagentRunID = "run", "run"
			readCtx, cancel := context.WithCancel(m.ctx)
			m.run.ctx = readCtx
			cancel()

			deliver := func() tea.Cmd {
				t.Helper()
				event := execution.Event{RunID: "run", Sequence: 2, Type: "tool_completed", Data: []byte(`{"tool_result":{"tool_call_id":"call-1","tool_name":"` + tc.tool + `"}}`)}
				next, cmd := m.Update(runUpdateMsg{runIdentity: m.run.identity(), open: true, update: execution.Update{Event: &event}})
				m = next.(model)
				return cmd
			}
			applySnapshotCommands := func(cmd tea.Cmd) int {
				t.Helper()
				var messages []tea.Msg
				if cmd != nil {
					switch result := cmd().(type) {
					case tea.BatchMsg:
						for _, command := range result {
							messages = append(messages, command())
						}
					default:
						messages = append(messages, result)
					}
				}
				refreshed := 0
				for _, message := range messages {
					switch message := message.(type) {
					case taskSnapshotMsg, subagentSnapshotMsg:
						refreshed++
						next, _ := m.Update(message)
						m = next.(model)
					}
				}
				return refreshed
			}

			if got := applySnapshotCommands(deliver()); got != 1 || tc.reads(reader) != 1 {
				t.Fatalf("first completion refreshes=%d reader calls=%d, want one", got, tc.reads(reader))
			}
			generation := tc.generation(m)
			if !tc.valid(m) {
				t.Fatal("first completion did not install its snapshot")
			}
			if got := applySnapshotCommands(deliver()); got != 0 || tc.reads(reader) != 1 {
				t.Fatalf("duplicate completion refreshes=%d reader calls=%d, want zero and one", got, tc.reads(reader))
			}
			if tc.generation(m) != generation || !tc.valid(m) {
				t.Fatal("duplicate completion invalidated the current snapshot")
			}
		})
	}
}
