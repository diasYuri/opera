package tui

import (
	"strings"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestCompactApprovalRequiresVisibleChoice(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.composer.editor.SetValue("preserve this draft")
	m.approval = &execution.Approval{ID: "pending", Tool: "write_file", Path: "internal/ui/tui/layout.go", Diff: "-old\n+new\x1b[2J"}
	m.openApproval()
	send := func(msg tea.Msg) { next, _ := m.Update(msg); m = next.(model) }
	send(tea.WindowSizeMsg{Width: 48, Height: 6})
	view := m.View().Content
	for _, label := range []string{"Approval required", "layout.go", "› Review operation", "Allow once", "Deny operation", "Enter select"} {
		if !strings.Contains(view, label) {
			t.Fatalf("missing %q in %s", label, view)
		}
	}
	send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.overlay.panelOpen || m.approval == nil || !strings.Contains(m.overlay.panel.GetContent(), "-old\n+new") || strings.Contains(m.overlay.panel.GetContent(), "\x1b") {
		t.Fatal("Enter must open a sanitized review")
	}
	send(tea.KeyPressMsg{Code: tea.KeyEscape})
	send(tea.KeyPressMsg{Code: tea.KeyDown})
	send(tea.WindowSizeMsg{Width: 10, Height: 3})
	send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.approval == nil || !m.overlay.panelOpen {
		t.Fatal("accepted an invisible choice")
	}
	send(tea.KeyPressMsg{Code: tea.KeyEscape})
	send(tea.WindowSizeMsg{Width: 80, Height: 24})
	if !strings.Contains(m.View().Content, "preserve this draft") {
		t.Fatal("lost draft on resize")
	}
}

func TestSelectorFilterKeepsDraftAndChoosesOnlyMatch(t *testing.T) {
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.composer.editor.SetValue("draft")
	m.openSelector("Models", []list.Item{choice("alpha"), choice("other")}, m.modelDelegate())
	for _, r := range "/oth" {
		next, _ := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(model)
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)
	if !m.overlay.selecting || m.overlay.selector.SelectedItem() != choice("other") || len(m.overlay.selector.VisibleItems()) != 1 {
		t.Fatal(m.View().Content)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(model)
	if m.overlay.selecting || !m.composer.editor.Focused() || m.composer.editor.Value() != "draft" {
		t.Fatal("filter leaked into draft")
	}
}

func TestLibretoGroupsCallsAndCountsOnlyConfirmedResults(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true).withTestRun("r")
	if m.conversation.display != "auto" {
		t.Fatal("expected compact activity by default")
	}
	send := func(kind, data string) {
		m.updateConversationEvent(&execution.Event{RunID: "r", Type: kind, Data: []byte(data)})
	}
	send("tool_started", `{"tool_call":{"id":"a","name":"edit"}}`)
	send("tool_started", `{"tool_call":{"id":"b","name":"edit"}}`)
	if got := m.renderConversation(); !strings.Contains(got, "2 calls · 2 running") {
		t.Fatal(got)
	}
	send("tool_completed", `{"tool_result":{"tool_call_id":"a","tool_name":"edit"}}`)
	send("tool_completed", `{"tool_result":{"tool_call_id":"b","tool_name":"edit","is_error":true}}`)
	send("tool_progress", `{"tool_progress":{"tool_call_id":"c","tool_name":"write_file","done":true}}`)
	next, _ := m.terminalUpdate(execution.Update{Result: &execution.Result{ID: "r", State: "completed", Text: "Done", Checkpoint: 1}})
	m = next.(model)
	if got := m.renderConversation(); !strings.Contains(got, "3 calls · 1 failed · 1 without result") || strings.Contains(got, "Tool calls") || strings.Contains(got, "01 /") {
		t.Fatal(got)
	}
	m.conversation.display = "full"
	if got := m.renderConversation(); !strings.Contains(got, "Tool calls 2 · Write operations 1 · Failed 1") {
		t.Fatal(got)
	}
	m.conversation.display = "hidden"
	if strings.Contains(m.renderConversation(), "Tool calls") {
		t.Fatal("hidden activity exposed")
	}
}

func TestWelcomeYieldsToDraftAndHistory(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.modelName = "model"
	m.resize()
	if view := m.View().Content; !strings.Contains(view, "◯ Opera") || !strings.Contains(view, "/resume") || strings.Count(view, m.workspace) != 1 {
		t.Fatal(view)
	}
	m.composer.editor.SetValue("!pwd")
	m.resize()
	if view := m.View().Content; strings.Contains(view, "/resume") || !strings.Contains(view, "Enter run shell command") {
		t.Fatal(view)
	}
	m.composer.editor.Reset()
	m.appendUser("hello", "You")
	if view := m.View().Content; strings.Contains(view, "/resume") || !strings.Contains(view, "hello") {
		t.Fatal(view)
	}
}

func TestLibretoKeepsActivityOnOneLine(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.appendEntry(conversationEntry{id: "read", kind: conversationTool, toolName: "read_file", toolPath: "one.go", state: "Completed"})
	m.appendEntry(conversationEntry{id: "edit", kind: conversationTool, toolName: "edit", toolPath: "two.go", state: "Completed"})
	if got := m.renderConversation(); got != "  Read one.go · Edited two.go" {
		t.Fatal(got)
	}
}
