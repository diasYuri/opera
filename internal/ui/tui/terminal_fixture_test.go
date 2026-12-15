package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type terminalExecutor struct{}

func (terminalExecutor) OpenRun(context.Context, execution.Request) RunStream {
	updates := make(chan execution.Update, 2)
	updates <- execution.Update{Event: &execution.Event{Type: "message_delta", Text: "PTY_RESPONSE_MARKER"}}
	updates <- execution.Update{Result: &execution.Result{ID: "pty-run", Text: "PTY_RESPONSE_MARKER", State: "completed"}}
	close(updates)
	return testRunStream{id: "pty-run", events: updates}
}
func (terminalExecutor) FollowUp(string, string) error { return nil }
func (terminalExecutor) Steer(string, string) error    { return nil }

type testRunStream struct {
	id     string
	events <-chan execution.Update
	cancel context.CancelFunc
}

func (s testRunStream) RunID() string                                  { return s.id }
func (s testRunStream) Events(context.Context) <-chan execution.Update { return s.events }
func (s testRunStream) Cancel() {
	if s.cancel != nil {
		s.cancel()
	}
}

func (m model) withTestRun(id string) model {
	m.run.prepare(m.ctx)
	next, _ := m.Update(runOpened{generation: m.run.generation, stream: testRunStream{id: id}})
	return next.(model)
}

// terminalUpdate delivers a result on a current stream for projection tests.
func (m model) terminalUpdate(update execution.Update) (tea.Model, tea.Cmd) {
	if m.run.stream == nil {
		m.run.generation++
		m.run.stream = testRunStream{id: update.Result.ID}
	}
	return m.Update(runUpdateMsg{runIdentity: m.run.identity(), update: update, open: true})
}
