package tui

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type delayedSessionLookup struct {
	terminalExecutor
	started chan context.Context
	release chan struct{}
}

func (s *delayedSessionLookup) SessionChoices(ctx context.Context) ([]SessionSummary, error) {
	s.started <- ctx
	<-s.release
	return []SessionSummary{{ID: "from-old-picker"}}, nil
}

func (*delayedSessionLookup) ReadSession(_ context.Context, id string, _ uint64) (SessionView, error) {
	return SessionView{Summary: SessionSummary{ID: id, State: "completed"}}, nil
}

func (*delayedSessionLookup) BranchSession(context.Context, string, uint64) (string, error) {
	panic("unexpected branch")
}

func TestCancelledSessionLookupCannotReplaceNewerSelection(t *testing.T) {
	source := &delayedSessionLookup{started: make(chan context.Context, 1), release: make(chan struct{})}
	m := newModel(t.Context(), source, execution.Request{}, true)
	m.composer.editor.SetValue("/sessions")
	next, lookup := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)
	old := make(chan tea.Msg, 1)
	go func() { old <- lookup() }()
	lookupCtx := <-source.started
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(model)
	if lookupCtx.Err() != context.Canceled || !m.composer.editor.Focused() || m.navigation.pending() {
		close(source.release)
		t.Fatal("Esc did not cancel the read and restore composer focus")
	}
	load := m.loadSession("new-session", 0, resumeSession)
	close(source.release)
	late := <-old
	next, cmd := m.Update(late)
	m = next.(model)
	if cmd != nil || !m.navigation.pending() || m.overlay.selecting {
		t.Fatal("old picker replaced a newer session read")
	}
	next, _ = m.Update(load())
	m = next.(model)
	next, cmd = m.Update(late)
	m = next.(model)
	if cmd != nil || m.overlay.selecting || !m.composer.editor.Focused() || m.previous != "new-session" {
		t.Fatal("late picker replaced the loaded session or stole focus")
	}
}
