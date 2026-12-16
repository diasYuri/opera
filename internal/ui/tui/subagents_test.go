package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestSubagentsGroupTasksBelowComposer(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 80, 24
	m.run.stream = testRunStream{id: "run"}
	m.composer.editor.SetValue("draft")
	m.todoTasks = []TaskItem{{ID: "1", Name: "Review"}}
	m.subagents = []SubagentItem{
		{Name: "catalogo", Status: "running", Task: "Conferir\n\x1b[31mcatálogo\x1b[0m"},
		{Name: "done", Status: "completed", Task: "finished"},
		{Name: "sessao\n", Status: "running", Task: "Revisar sessão"},
	}
	m.resize()
	view := ansi.Strip(m.View().Content)
	want := "● Subagents (2 running)\n  ├─ catalogo · 0s\n  │    Conferir catálogo\n  └─ sessao · 0s\n       Revisar sessão"
	todos, draft, agents := strings.Index(view, "● Todos (0/1)\n  └─ ○ Review"), strings.Index(view, "draft"), strings.Index(view, want)
	if todos < 0 || draft <= todos || agents <= draft || strings.Index(view, "Esc") <= agents || strings.Contains(view, "finished") {
		t.Fatalf("unexpected activity layout:\n%s", view)
	}
	m.width, m.height = 35, 12
	m.resize()
	view = ansi.Strip(m.View().Content)
	if !strings.Contains(view, "draft") || !strings.Contains(view, "Esc") {
		t.Fatalf("lost controls after resize:\n%s", view)
	}
}

func TestSubagentListFitsRowAndColumnLimits(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width = 30
	m.run.stream = testRunStream{id: "run"}
	m.subagents = []SubagentItem{
		{Name: "one", Status: "running", Task: "Check\t" + strings.Repeat("界", 30)},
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
		if rows == 3 && (!strings.Contains(view, "one · 0s  Check") || !strings.Contains(view, "└─ +2 more")) {
			t.Fatalf("compact list: %q", view)
		}
	}
	m.run.stream = nil
	if m.subagentListView(7) != "" {
		t.Fatal("idle chat retained subagents")
	}
}
