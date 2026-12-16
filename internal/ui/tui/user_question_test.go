package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestQuestionPrioritizesSelectionOverBackgroundTasks(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.run.stream = testRunStream{id: "run"}
	m.composer.editor.SetValue("draft")
	m.todoTasks = []TaskItem{{ID: "1", Name: "Finished", Status: "completed"}, {ID: "2", Name: "Review 界", Status: "in_progress"}}
	m.openUserQuestion(&execution.Event{RunID: "run", Type: "tool_started", Tool: "user_question", Data: []byte(`{"tool_call":{"id":"ask","arguments":{"questions":[{"question":"Which project should Opera validate before moving on to the final review step?","options":[{"label":"First project","description":"First detail"},{"label":"Second project","description":"Second detail"}]}]}}}`)})
	view := func() string { return ansi.Strip(m.View().Content) }
	key := func(code rune) {
		next, _, handled := m.updateQuestionKey(tea.KeyPressMsg{Code: code})
		if !handled {
			t.Fatal("unhandled question key")
		}
		m = next.(model)
	}
	got := view()
	for _, want := range []string{"Todos (1/2)  ·  ◐ Review 界", "Question 1/1", "step?", "› 1. First project", "First detail", "draft"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	for _, hidden := range []string{"Finished", questionWaiting, "Second detail", "Ctrl+O"} {
		if strings.Contains(got, hidden) {
			t.Fatalf("unexpected %q:\n%s", hidden, got)
		}
	}
	key(tea.KeyDown)
	if got = view(); !strings.Contains(got, "Second detail") || strings.Contains(got, "First detail") {
		t.Fatal(got)
	}
	key(tea.KeyTab)
	if got = view(); !strings.Contains(got, "Esc discard") {
		t.Fatal(got)
	}
	key(tea.KeyEscape)
	m.width, m.height = 32, 8
	m.resize()
	if got = view(); !strings.Contains(got, "› 2. Second project") {
		t.Fatal(got)
	}
	key(tea.KeyEscape)
	m.width, m.height = 80, 24
	m.resize()
	if got = view(); !strings.Contains(got, "Finished") || !strings.Contains(got, "draft") || !m.composer.editor.Focused() {
		t.Fatal(got)
	}
}
