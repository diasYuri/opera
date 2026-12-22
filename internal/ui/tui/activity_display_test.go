package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestDirectShellResultVisibleInEveryActivityMode(t *testing.T) {
	for _, mode := range []string{"auto", "full", "hidden"} {
		t.Run(mode, func(t *testing.T) {
			m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
			m.conversation.display = mode
			next, _ := m.Update(shellResultMsg{command: "printf output", output: "shell output\nsecond line"})
			got := next.(model).renderConversation()
			if !strings.Contains(got, "shell output") || !strings.Contains(got, "second line") {
				t.Fatalf("shell output missing from history: %q", got)
			}
		})
	}
}

func TestActivityDisplayProjectsTheSameRunInThreeModes(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m = m.withTestRun("run")
	m.conversation.display = "auto"
	send := func(kind, text, payload string) {
		m.updateConversationEvent(&execution.Event{RunID: "run", Type: kind, Text: text, Data: []byte(payload)})
	}
	send("thinking_delta", "", `{"thinking_delta":"reasoning detail"}`)
	if got := m.renderConversation(); !strings.Contains(got, "reasoning detail") || m.showFixedStatus() {
		t.Fatalf("thinking status = %q", got)
	}
	send("message_delta", "\x1b[2JChecking 界🙂 files\nsecondary line", "")
	if got := m.renderConversation(); !strings.Contains(got, "Checking 界🙂 files") || strings.Contains(got, "secondary line") || m.showFixedStatus() {
		t.Fatalf("comment status = %q", got)
	}
	send("message_completed", "", `{"message":{"role":"assistant","tool_calls":[{"name":"read_file"}]}}`)
	if got := m.renderConversation(); !strings.Contains(got, "Checking") || !strings.Contains(got, "Thought") {
		t.Fatalf("confirmed commentary and collapsed thinking missing from %q", got)
	}
	send("tool_started", "", `{"tool_call":{"id":"read","name":"read_file","arguments":{"path":"file.txt"}}}`)
	if got := m.statusLine(); got != "Running · read_file" {
		t.Fatalf("tool status = %q", got)
	}
	send("tool_completed", "", `{"tool_result":{"tool_call_id":"read","tool_name":"read_file","is_error":true,"content":[{"text":"raw tool output"}]}}`)
	send("tool_started", "", `{"tool_call":{"id":"list","name":"list_files"}}`)
	send("tool_completed", "", `{"tool_result":{"tool_call_id":"list","tool_name":"list_files"}}`)
	send("message_started", "", "")
	send("message_delta", "Final answer", "")
	if strings.Count(m.renderConversation(), "Final answer") != 1 || m.showFixedStatus() {
		t.Fatal("expected one inline preview while awaiting classification")
	}
	send("message_completed", "", `{"message":{"role":"assistant"}}`)
	for _, want := range []string{"Final answer", "2 calls · 1 failed", "secondary line"} {
		if got := m.renderConversation(); !strings.Contains(got, want) || strings.Contains(got, "raw tool output") {
			t.Fatalf("auto history is missing %q or includes raw output: %q", want, got)
		}
	}
	inspecting, _ := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	inspector := inspecting.(model)
	if !inspector.overlay.selecting || len(inspector.overlay.selector.Items()) != 2 {
		t.Fatal("activity inspector did not expose both collapsed groups")
	}
	selected, _ := inspector.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	inspector = selected.(model)
	if got := inspector.overlay.panel.GetContent(); !strings.Contains(got, "raw tool output") || !strings.Contains(got, "file.txt") || !strings.Contains(got, "list_files") {
		t.Fatalf("tool group detail = %q", got)
	}

	m.conversation.display = "hidden"
	if got := m.statusLine(); got != "Running" {
		t.Fatalf("hidden status = %q", got)
	}
	if got := m.renderConversation(); !strings.Contains(got, "Final answer") || strings.Contains(got, "read_file") || strings.Contains(got, "Checking") {
		t.Fatalf("hidden history = %q", got)
	}

	m.conversation.display = "full"
	m.resize()
	for _, want := range []string{"reasoning detail", "Checking", "raw tool output", "Final answer"} {
		if got := m.renderConversation(); !strings.Contains(got, want) {
			t.Fatalf("full history is missing %q: %q", want, got)
		}
	}
}

func TestAutoThinkingRendersInScrollableConversation(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	for _, name := range []string{"animated", "no motion"} {
		t.Run(name, func(t *testing.T) {
			m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, name == "no motion")
			m = m.withTestRun("run")
			m.conversation.display = "auto"
			m.appendUser("Earlier request", "You")
			m.appendUser("Review this change 界🙂", "You")
			m.updateConversationEvent(&execution.Event{RunID: "run", Type: "message_started"})
			m.resize()
			view := ansi.Strip(m.View().Content)
			indicator := thinkingActivity
			if !m.noMotion {
				indicator = m.spinner.View() + " " + indicator
			}
			_, afterPrompt, found := strings.Cut(view, "Review this change 界🙂")
			_, nextRow, _ := strings.Cut(afterPrompt, "\n")
			padding, nextRow, _ := strings.Cut(nextRow, "\n")
			gap, nextRow, _ := strings.Cut(nextRow, "\n")
			line, _, _ := strings.Cut(nextRow, "\n")
			if !found || strings.TrimSpace(padding+gap) != "" || strings.TrimSpace(line) != indicator {
				t.Fatalf("expected %q directly after the user message in %q", indicator, view)
			}
			if strings.Count(view, thinkingActivity) != 1 || strings.Contains(strings.Join(m.defaultFixedParts(), "\n"), thinkingActivity) {
				t.Fatalf("expected one inline thinking indicator in %q", view)
			}
			for _, data := range []string{`{"thinking_delta":"Li a visão "}`, `{"thinking_delta":"geral.\n\u001b[2JConferindo 界🙂"}`} {
				m.updateConversationEvent(&execution.Event{RunID: "run", Type: "thinking_delta", Data: []byte(data)})
			}
			got := m.View().Content
			if strings.Count(got, "Li a visão geral.") != 1 || strings.Count(got, "Conferindo 界🙂") != 1 || strings.Contains(got, "Thought") || strings.Contains(got, thinkingActivity) || strings.Contains(got, "\x1b") || strings.Contains(strings.Join(m.defaultFixedParts(), "\n"), "Conferindo") {
				t.Fatalf("expected the streamed thought only in history: %q", got)
			}
			if strings.Count(strings.Split(got, "Li a visão geral.")[0], "\n") != strings.Count(strings.Split(view, thinkingActivity)[0], "\n") {
				t.Fatal("thinking text moved away from the response position")
			}
			m.conversation.display = "hidden"
			m.resize()
			if strings.Contains(m.View().Content, "Conferindo") {
				t.Fatal("hidden mode exposed thinking")
			}
			m.conversation.display = "auto"
			resized, _ := m.Update(tea.WindowSizeMsg{Width: 26, Height: 9})
			m = resized.(model)
			if !strings.Contains(m.View().Content, "Conferindo 界🙂") || !m.composer.editor.Focused() {
				t.Fatal("resize hid the latest activity or moved composer focus")
			}
			m.conversation.GotoTop()
			if strings.Contains(m.View().Content, "Conferindo") {
				t.Fatal("thinking text stayed visible after scrolling up")
			}
			m.updateConversationEvent(&execution.Event{RunID: "run", Type: "message_delta", Text: "Response"})
			if got := m.renderConversation(); !strings.Contains(got, "Thought") || strings.Contains(got, "Conferindo") || !strings.Contains(got, "Response") {
				t.Fatalf("completed thought did not replace the indicator in %q", got)
			}
		})
	}
}

func TestCompactActivityPreservesApprovalsErrorsAndStopsAnimation(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, false)
	m = m.withTestRun("run")
	m.conversation.display = "hidden"
	m.updateConversationEvent(&execution.Event{RunID: "run", Type: "message_delta", Text: "Before approval"})
	m.updateConversationEvent(&execution.Event{RunID: "run", Type: "message_completed", Data: []byte(`{"message":{"role":"assistant","tool_calls":[{}]}}`)})
	frame := frameMsg{m.activity.generation}
	finished, _ := m.terminalUpdate(execution.Update{
		Result: &execution.Result{ID: "run", State: "awaiting_approval", ExitCode: 3, Approval: &execution.Approval{ID: "approval", Tool: "edit"}},
	})
	m = finished.(model)
	if got := m.renderConversation(); !strings.Contains(got, "Approval required for edit") || strings.Contains(got, "Before approval") {
		t.Fatalf("approval history = %q", got)
	}
	if _, cmd := m.Update(frame); cmd != nil {
		t.Fatal("settled run scheduled an additional frame")
	}
	failed, _ := m.terminalUpdate(execution.Update{
		Result: &execution.Result{ID: "run", State: "failed", ExitCode: 1, Checkpoint: 2},
		Error:  errors.New("provider unavailable"),
	})
	if got := failed.(model).renderConversation(); !strings.Contains(got, "provider unavailable") {
		t.Fatalf("run error missing from %q", got)
	}
}

func TestActivitySelectorRestoresFocusAndSavesSelection(t *testing.T) {
	service := &navigationTestExecutor{}
	m := newModel(context.Background(), service, execution.Request{}, true)
	m.conversation.display = "full"
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	m.composer.editor.SetValue("/activity")
	opened, _ := m.Update(enter)
	m = opened.(model)
	if m.formKind != "activity-display" || m.composer.editor.Focused() {
		t.Fatal("activity selector did not take focus")
	}
	cancelled, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m = cancelled.(model); m.overlay.panelOpen || !m.composer.editor.Focused() {
		t.Fatal("Escape did not close activity selector and restore focus")
	}
	m.composer.editor.SetValue("/activity")
	opened, _ = m.Update(enter)
	m = opened.(model)
	navigated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = navigated.(model)
	setting, save := m.Update(enter)
	m = setting.(model)
	if save == nil || m.overlay.panelOpen {
		t.Fatal("Enter did not select an activity mode")
	}
	result := save()
	if service.settingKey != "ui.activity" || service.settingValue != "auto" {
		t.Fatalf("saved %q = %q", service.settingKey, service.settingValue)
	}
	settled, _ := m.Update(result)
	m = settled.(model)
	if !m.composer.editor.Focused() || m.conversation.display != "auto" {
		t.Fatal("save did not apply the selected mode and restore focus")
	}
	m.width = 16
	m.run.stream = testRunStream{id: "run"}
	m.status = "Running"
	m.conversation.activity = conversationActivity{text: strings.Repeat("界🙂", 30)}
	if got := m.statusLine(); ansi.StringWidth(got) > m.contentWidth() || strings.ContainsRune(got, '\n') {
		t.Fatalf("activity exceeds narrow layout: %q", got)
	}
}

func TestAutoPreviewOccupiesAssistantRowUntilConfirmation(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	for _, kind := range []string{"message_delta", "text_delta"} {
		t.Run(kind, func(t *testing.T) {
			m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, kind == "text_delta")
			m.conversation.display = "auto"
			m.appendUser("Revise o projeto", "You")
			m = m.withTestRun("run")
			send := func(event execution.Event) {
				event.RunID = "run"
				next, _ := m.Update(runUpdateMsg{runIdentity: m.run.identity(), open: true, update: execution.Update{Event: &event}})
				m = next.(model)
			}
			row := func(text string) int {
				t.Helper()
				view := ansi.Strip(m.View().Content)
				if strings.Count(view, text) != 1 || strings.Contains(strings.Join(m.defaultFixedParts(), "\n"), text) {
					t.Fatalf("expected %q only in history: %q", text, view)
				}
				before, _, _ := strings.Cut(view, text)
				return strings.Count(before, "\n")
			}
			send(execution.Event{Type: "message_started"})
			target := row(thinkingActivity)
			send(execution.Event{Type: kind, Text: "Li a visão geral"})
			send(execution.Event{Type: kind, Text: " do repositório.\nSegunda linha."})
			const preview = "Li a visão geral do repositório."
			if row(preview) != target || strings.Contains(m.View().Content, "Segunda linha.") {
				t.Fatal("preview moved or expanded before confirmation")
			}
			send(execution.Event{Type: "message_completed", Data: []byte(`{"message":{"role":"assistant","tool_calls":[{"name":"read_file"}]}}`)})
			if row(preview) != target || !strings.Contains(m.View().Content, "Segunda linha.") {
				t.Fatal("confirmed commentary did not replace the preview in place")
			}
		})
	}
}
