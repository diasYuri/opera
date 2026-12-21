package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

// The streams are owned by the test. OpenRun attaches them and does not
// create, execute or maintain a run.
type independentRunSource struct {
	terminalExecutor
	streams  []testRunStream
	requests []execution.Request
	followed []string
}

func TestWorkCompletionShowsVerifiedCriteriaAndResumeWithoutColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), &independentRunSource{}, execution.Request{}, true)
	m.finishRun(&execution.Result{
		ID: "work-run", State: "recoverable", ExitCode: 1, Checkpoint: 3,
		Completion: &execution.WorkCompletion{Criteria: []execution.WorkCriterion{
			{ID: "verified", Operation: "op-read"},
			{ID: "pending", Remaining: "Needs a current check."},
		}},
	}, errors.New("required work remains incomplete"))
	if m.status != "Work incomplete · /resume" || !m.retryPrevious || !strings.Contains(m.runDetails, "Verified criteria: 1/2\nResume: opera resume work-run") {
		t.Fatalf("incomplete result was not actionable: %q; %q", m.status, m.runDetails)
	}
	if strings.Contains(m.View().Content, "\033") || m.animate() != nil {
		t.Fatal("work completion introduced styling or motion in the accessible presentation")
	}
}

func (s *independentRunSource) OpenRun(_ context.Context, req execution.Request) RunStream {
	stream := s.streams[len(s.requests)]
	s.requests = append(s.requests, req)
	return stream
}

func (s *independentRunSource) FollowUp(id, text string) error {
	s.followed = append(s.followed, id+":"+text)
	return nil
}

func TestIndependentRunStreamKeepsLiveEventsAndFocus(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	runLife, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	events := make(chan execution.Update, 1)
	events <- execution.Update{Event: &execution.Event{RunID: "external", Type: "message_delta", Sequence: 7, Text: "Live text"}}
	source := &independentRunSource{streams: []testRunStream{{id: "external", events: events, cancel: cancelRun}}}
	m := newModel(ctx, source, execution.Request{}, true)
	send := func(msg tea.Msg) tea.Cmd {
		t.Helper()
		next, cmd := m.Update(msg)
		m = next.(model)
		return cmd
	}
	m.composer.editor.SetValue("inspect")
	open := send(tea.KeyPressMsg{Code: tea.KeyEnter})
	read := send(open())
	if read == nil || m.animate() != nil || m.run.stream.RunID() != "external" {
		t.Fatal("chat failed to attach the existing source with motion disabled")
	}
	read = send(read())
	if !strings.Contains(m.View().Content, "Live text") {
		t.Fatal("a live event was not rendered before a terminal result")
	}
	m.composer.editor.SetValue("draft")
	m.openPanel("Run details", "Inspecting while the stream is active")
	send(tea.WindowSizeMsg{Width: 52, Height: 18})
	send(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.overlay.panelOpen || !m.composer.editor.Focused() || m.composer.editor.Value() != "draft" || runLife.Err() != nil {
		t.Fatal("Esc on the panel did not restore the draft and focus with the run still active")
	}
	events <- execution.Update{Event: &execution.Event{
		RunID: "child", ParentRunID: "external", Type: "tool_started", Tool: "user_question",
		Data: []byte(`{"tool_call":{"id":"ask","arguments":{"questions":[{"question":"Choose a target"}]}}}`),
	}}
	read = send(read())
	if m.question == nil || m.question.runID != "child" || !strings.Contains(m.View().Content, "Choose a target") {
		t.Fatal("descendant question never reached the interactive chat")
	}
	cancel := send(tea.KeyPressMsg{Code: tea.KeyEscape})
	cancel()
	if runLife.Err() != context.Canceled || m.question != nil || m.run.stream == nil {
		t.Fatal("Esc on the question did not cancel explicitly while leaving observation active")
	}
	events <- execution.Update{Result: &execution.Result{
		ID: "external", State: "waiting_for_approval", Checkpoint: 2, ExitCode: 3,
		Approval: &execution.Approval{ID: "approval-1", Tool: "example"},
	}}
	m.openPanel("Run details", "Open while the result arrives")
	send(read())
	if m.run.stream != nil || m.overlay.panelOpen || !m.composer.editor.Focused() || m.approval == nil {
		t.Fatal("terminal approval failed to close the panel and restore focus")
	}
	if view := m.View().Content; !strings.Contains(view, "Approval required") || strings.Contains(view, "\x1b[") {
		t.Fatalf("expected textual approval with styling disabled, got %q", view)
	}
}

func TestRunObservationDropsOldMessagesAfterResumingSameID(t *testing.T) {
	first, second := make(chan execution.Update, 1), make(chan execution.Update, 1)
	source := &independentRunSource{streams: []testRunStream{{id: "same", events: first}, {id: "same", events: second}}}
	m := newModel(t.Context(), source, execution.Request{}, true)
	apply := func(msg tea.Msg) tea.Cmd {
		t.Helper()
		next, cmd := m.Update(msg)
		m = next.(model)
		return cmd
	}
	open := m.start(execution.Request{ID: "same"})
	started := open()
	read := apply(started)
	old := m.run.identity()
	oldContext := m.run.ctx
	first <- execution.Update{Result: &execution.Result{ID: "same", State: "cancelled", ExitCode: 130}}
	apply(read())
	if oldContext.Err() != context.Canceled || !m.retryPrevious {
		t.Fatal("cancelled result did not release the observation and expose retry")
	}
	m.composer.editor.SetValue("/retry")
	open = apply(tea.KeyPressMsg{Code: tea.KeyEnter})
	read = apply(open())
	current := m.run.identity()
	for _, late := range []tea.Msg{
		started,
		runUpdateMsg{runIdentity: old},
		runUpdateMsg{runIdentity: old, open: true, update: execution.Update{Event: &execution.Event{RunID: "same", Type: "message_delta", Text: "old text"}}},
		runControlMsg{runIdentity: old, text: "old follow-up", err: errors.New("old error")},
		panelMsg{runGeneration: old.generation, title: "Old run details"},
		runUpdateMsg{runIdentity: old, open: true, update: execution.Update{Result: &execution.Result{ID: "same", State: "failed"}}},
	} {
		if cmd := apply(late); cmd != nil || m.run.identity() != current || m.text != "" || m.lastError != "" || m.status != "Running" || m.overlay.panelOpen {
			t.Fatalf("late %T changed the active observation", late)
		}
	}
	second <- execution.Update{Event: &execution.Event{RunID: "same", Sequence: 1, Type: "message_delta", Text: "new text"}}
	apply(read())
	if m.text != "new text" {
		t.Fatal("current observation stopped receiving events after stale messages")
	}
}

func TestTodoPanelRedrawsAcrossFailedRunAndResume(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true).withTestRun("run")
	snapshot := taskSnapshotMsg{runID: "run", generation: m.todoGeneration, snapshot: TaskSnapshot{
		Tasks: []TaskItem{{ID: "1", Name: "Validate the spec", Status: "in_progress"}},
	}}
	redraw := func(next tea.Model, cmd tea.Cmd) {
		t.Helper()
		if cmd == nil || cmd() != tea.ClearScreen() {
			t.Fatal("expected the terminal to repaint after the todo panel changed height")
		}
		m = next.(model)
	}
	redraw(m.Update(snapshot))
	if strings.Count(m.View().Content, "Validate the spec") != 1 {
		t.Fatalf("expected the task once in the live view: %q", m.View().Content)
	}

	redraw(m.terminalUpdate(execution.Update{
		Result: &execution.Result{ID: "run", State: "failed", ExitCode: 1},
		Error:  errors.New("run failed"),
	}))
	if view := m.View().Content; strings.Contains(view, "Validate the spec") || !strings.Contains(view, "run failed") {
		t.Fatalf("expected the error without the old todo panel: %q", view)
	}

	m.appendUser("continue", "You")
	m = m.withTestRun("run")
	snapshot.generation = m.todoGeneration
	redraw(m.Update(snapshot))
	view := m.View().Content
	task, prompt, composer := strings.Index(view, "Validate the spec"), strings.Index(view, "continue"), strings.Index(view, "Ask Opera")
	if prompt < 0 || task <= prompt || composer <= task || strings.Count(view, "Validate the spec") != 1 {
		t.Fatalf("expected the resumed task once above the composer: %q", view)
	}
}

func TestRunResultWaitsForInFlightFollowUpAcknowledgement(t *testing.T) {
	events := make(chan execution.Update, 1)
	source := &independentRunSource{streams: []testRunStream{
		{id: "first", events: events},
		{id: "continuation", events: make(chan execution.Update)},
	}}
	m := newModel(t.Context(), source, execution.Request{}, true)
	apply := func(msg tea.Msg) tea.Cmd {
		t.Helper()
		next, cmd := m.Update(msg)
		m = next.(model)
		return cmd
	}
	open := m.start(execution.Request{Prompt: "first"})
	read := apply(open())
	m.composer.editor.SetValue("follow up")
	control := apply(tea.KeyPressMsg{Code: tea.KeyEnter})

	events <- execution.Update{Result: &execution.Result{ID: "first", State: "completed", Checkpoint: 1}}
	if cmd := apply(read()); cmd != nil || m.run.stream == nil {
		t.Fatal("result settled before the in-flight follow-up")
	}
	open = apply(control())
	if open == nil {
		t.Fatal("acknowledged follow-up did not start the continuation")
	}
	open()
	if len(source.requests) != 2 || source.requests[1].ContinueFrom != "first" ||
		len(source.followed) != 1 || source.followed[0] != "first:follow up" {
		t.Fatalf("follow-up was lost or attached to the wrong run: %v / %+v", source.followed, source.requests)
	}
}

func TestChatObservationCanEndIndependentlyOfRun(t *testing.T) {
	ctx, stopChat := context.WithCancel(t.Context())
	defer stopChat()
	runLife, stopRun := context.WithCancel(t.Context())
	defer stopRun()
	source := &independentRunSource{streams: []testRunStream{{
		id: "external", events: make(chan execution.Update), cancel: stopRun,
	}}}
	m := newModel(ctx, source, execution.Request{}, true)
	m.workspaceRoot = t.TempDir()
	image := filepath.Join(m.workspaceRoot, ".opera-paste-test.png")
	if err := os.WriteFile(image, []byte("attachment"), 0600); err != nil {
		t.Fatal(err)
	}
	m.activeImagePaths = []string{image}
	open := m.start(execution.Request{ID: "external"})
	next, read := m.Update(open())
	stopChat()
	next, _ = next.Update(read())
	if next.(model).run.stream != nil || runLife.Err() != nil {
		t.Fatal("closing the chat observation stopped its independently owned run")
	}
	if _, err := os.Stat(image); err != nil {
		t.Fatalf("observation removed an image the active run may still use: %v", err)
	}
}

func TestChildFailureSettlesParentRunObservation(t *testing.T) {
	events := make(chan execution.Update, 1)
	source := &independentRunSource{streams: []testRunStream{{id: "parent", events: events}}}
	m := newModel(t.Context(), source, execution.Request{}, true)
	open := m.start(execution.Request{ID: "parent", Approve: "approval"})
	next, read := m.Update(open())
	events <- execution.Update{Result: &execution.Result{ID: "child", State: "in_doubt", ExitCode: 4, Checkpoint: 7}, Error: errors.New("child effect needs reconciliation")}
	close(events)
	next, _ = next.Update(read())
	m = next.(model)
	if m.run.stream != nil || m.code != 4 || !strings.Contains(m.runDetails, "Checkpoint: 7") || m.lastError != "child effect needs reconciliation" {
		t.Fatalf("parent observation lost child outcome: code=%d details=%q error=%q", m.code, m.runDetails, m.lastError)
	}
}
