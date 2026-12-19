package tui

import (
	"context"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type commandExecutor struct {
	terminalExecutor
	command string
}

func (e *commandExecutor) Command(_ context.Context, text string) (string, error) {
	e.command = text
	return "Applied", nil
}
func TestModelSelectorWorksEntirelyFromKeyboard(t *testing.T) {
	executor := &commandExecutor{}
	m := model{service: executor, composer: composerModel{editor: textarea.New()}, width: 80, height: 24}
	next, _ := m.Update(choicesMsg{values: []string{"openai first", "google second"}})
	m = next.(model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(model)
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)
	if m.overlay.selecting || cmd == nil {
		t.Fatal("selector did not confirm from keyboard")
	}
	_ = cmd()
	if executor.command != "/model google second" {
		t.Fatal(executor.command)
	}
	next, _ = m.Update(choicesMsg{values: []string{"openai first"}})
	m = next.(model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if next.(model).overlay.selecting {
		t.Fatal("Escape did not close selector")
	}
}
func TestNoMotionAndColorlessStatusCarryTextualMeaning(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := model{composer: composerModel{editor: textarea.New()}, width: 80, height: 24, noMotion: true, run: runObservation{stream: testRunStream{id: "run"}}, status: "Running", text: "界"}
	content := m.View().Content
	if !strings.Contains(content, "Running") || strings.Contains(content, "· ·") {
		t.Fatal(content)
	}
}

func TestNoColorAndNoMotionShowEstimatedUsageAndContextWarning(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width, m.height = 80, 24
	m.modelName, m.reasoningLevel = "gpt-6-luna", "medium"
	m.footer.usage = execution.ContextUsage{InputTokens: 12400, ContextTokens: 128000, Estimated: true, CounterVersion: "y-estimate/v1"}
	text := formatContextWarning(execution.ContextWarning{
		Message:        "Tail reduced to fit window",
		Code:           execution.ContextWarningCodeTailReduced,
		TargetTokens:   20000,
		RetainedTokens: 12000,
		InputLimit:     16000,
		Reason:         "window_constrained",
		Action:         "switch to a larger model",
		Estimated:      true,
	})
	m.appendEntry(conversationEntry{id: "warning:" + text, kind: conversationSystem, text: text, warning: true})
	m.refreshConversation()
	content := m.View().Content
	if strings.ContainsRune(content, '\x1b') {
		t.Fatalf("NO_COLOR leaked ANSI escape:\n%s", content)
	}
	flat := strings.ReplaceAll(content, "\n", " ")
	for _, want := range []string{"~12.4k / 128k tokens est.", "code=tail_reduced", "(estimated)", "action=switch"} {
		if !strings.Contains(flat, want) {
			t.Fatalf("missing %q in accessible TUI view:\n%s", want, content)
		}
	}
}
