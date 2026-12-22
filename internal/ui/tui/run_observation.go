package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	app "github.com/diasYuri/opera/internal/modules/execution"
)

// RunStream is a single observation. It may include transient events and
// descendant events attributed to RunID, followed by one terminal result.
// The context passed to Events scopes observation. Cancel requests a run stop.
type RunStream interface {
	RunID() string
	Events(context.Context) <-chan app.Update
	Cancel()
}

type Executor interface {
	// OpenRun provides a stream for the request. The source owns how the run
	// starts and how its lifetime relates to ctx. Cancel is an explicit action.
	OpenRun(context.Context, app.Request) RunStream
	FollowUp(string, string) error
	Steer(string, string) error
}

type runObservation struct {
	started      time.Time
	generation   uint64
	opening      bool
	canceling    bool
	stream       RunStream
	ctx          context.Context
	stop         context.CancelFunc
	events       <-chan app.Update
	lastSequence uint64
	controls     int
	terminal     *runUpdateMsg
}

type pendingResumeMessage struct {
	text       string
	shown      string
	imagePaths []string
}

type runOpened struct {
	generation uint64
	stream     RunStream
	events     <-chan app.Update
}

type runIdentity struct {
	id         string
	generation uint64
}

type runUpdateMsg struct {
	runIdentity
	update app.Update
	open   bool
}

type runControlMsg struct {
	runIdentity
	text string
	err  error
}

func (r runObservation) identity() runIdentity {
	return runIdentity{r.stream.RunID(), r.generation}
}

func (r runObservation) matches(identity runIdentity) bool {
	return r.stream != nil && r.identity() == identity
}

func (r *runObservation) prepare(parent context.Context) {
	r.started = time.Now()
	r.generation++
	r.opening = true
	r.canceling = false
	r.ctx, r.stop = context.WithCancel(parent)
}

func (r *runObservation) detach() {
	if r.stop != nil {
		r.stop()
	}
	r.started = time.Time{}
	r.stream = nil
	r.ctx, r.stop, r.events = nil, nil, nil
	r.opening = false
	r.canceling = false
	r.lastSequence = 0
	r.controls, r.terminal = 0, nil
}

func (r runObservation) next() tea.Cmd {
	identity := r.identity()
	return func() tea.Msg {
		select {
		case value, ok := <-r.events:
			return runUpdateMsg{identity, value, ok}
		case <-r.ctx.Done():
			return runUpdateMsg{runIdentity: identity}
		}
	}
}

func (r *runObservation) cancelRun() tea.Cmd {
	r.canceling = true
	stream := r.stream
	return func() tea.Msg {
		stream.Cancel()
		return nil
	}
}

func (r *runObservation) control(text string, apply func(string) error) tea.Cmd {
	r.controls++
	identity, ctx := r.identity(), r.ctx
	return func() tea.Msg {
		if err := ctx.Err(); err != nil {
			return runControlMsg{identity, text, err}
		}
		return runControlMsg{identity, text, apply(identity.id)}
	}
}

func (m *model) start(request app.Request) tea.Cmd {
	if m.run.opening || m.run.stream != nil {
		return nil
	}
	m.navigation.stop()
	m.run.prepare(m.ctx)
	m.footer.usageGeneration++
	return m.openRun(request)
}

func (m model) openRun(request app.Request) tea.Cmd {
	return func() tea.Msg {
		ctx := m.ctx
		if updates := m.footer.updates; updates != nil {
			generation := m.footer.usageGeneration
			ctx = app.WithContextUsage(ctx, func(usage app.ContextUsage) {
				select {
				case updates <- usageMsg{generation, usage}:
				default:
				}
			})
		}
		stream := m.service.OpenRun(ctx, request)
		return runOpened{m.run.generation, stream, stream.Events(m.run.ctx)}
	}
}

func (m model) updateRun(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case runOpened:
		if !m.run.opening || msg.generation != m.run.generation {
			return m, nil
		}
		cmd := m.observeRun(msg)
		return m, cmd
	case runControlMsg:
		if !m.run.matches(msg.runIdentity) {
			return m, nil
		}
		m.run.controls--
		if msg.err != nil {
			m.status = summarizeError(msg.err.Error())
			m.lastError = msg.err.Error()
		} else if msg.text != "" {
			m.queuedMessages = append(m.queuedMessages, msg.text)
		}
		if m.run.controls == 0 && m.run.terminal != nil {
			cmd := m.settleRun(*m.run.terminal)
			return m, cmd
		}
	case runUpdateMsg:
		if !m.run.matches(msg.runIdentity) {
			return m, nil
		}
		if msg.update.Event != nil {
			cmd := m.receiveRunEvent(msg.update.Event)
			return m, cmd
		}
		// Approval recovery can settle the observation with a child's outcome.
		// The observation identity above still rejects results from older streams.
		if msg.open && msg.update.Result == nil && msg.update.Error == nil {
			return m, m.run.next()
		}
		// A live control can complete just before the run's terminal update
		// reaches Bubble Tea. Settle its acknowledgement before continuing.
		if m.run.controls > 0 {
			m.run.terminal = &msg
			return m, nil
		}
		cmd := m.settleRun(msg)
		return m, cmd
	case taskSnapshotMsg:
		if msg.runID != m.todoRunID || msg.generation != m.todoGeneration {
			return m, nil
		}
		if msg.err == nil {
			m.todoTasks = msg.snapshot.Tasks
			m.resize()
		}
		return m, nil
	case subagentSnapshotMsg:
		if msg.runID != m.subagentRunID || msg.generation != m.subagentGeneration {
			return m, nil
		}
		if msg.err == nil {
			m.subagents = msg.items
			m.resize()
		}
		if msg.err != nil || m.hasPendingSubagents() {
			return m, m.scheduleSubagentTick()
		}
		return m, nil
	case subagentTickMsg:
		if msg.runID != m.subagentRunID || msg.generation != m.subagentGeneration {
			return m, nil
		}
		reader, ok := m.service.(SubagentSnapshotReader)
		if !ok {
			return m, nil
		}
		return m, readSubagentSnapshot(m.run.ctx, reader, msg.runID, msg.generation)
	}
	return m, nil
}

func (m *model) settleRun(msg runUpdateMsg) tea.Cmd {
	if msg.update.Result != nil {
		return m.finishRun(msg.update.Result, msg.update.Error)
	}
	return m.interruptRun(msg.update.Error)
}

func (m *model) observeRun(opened runOpened) tea.Cmd {
	m.run.opening = false
	m.run.stream = opened.stream
	m.run.events = opened.events
	id := opened.stream.RunID()
	m.todoTasks, m.todoRunID = nil, id
	m.subagents, m.subagentRunID = nil, id
	m.refreshContext()
	m.text = ""
	m.streamBuffer = &strings.Builder{}
	m.activity.Start()
	m.conversation.activity = conversationActivity{}
	m.lastError = ""
	m.status = "Running"
	m.assistantSegment = 0
	m.currentAssistantID = fmt.Sprintf("assistant:%s:%d", id, m.run.generation)
	return tea.Batch(m.run.next(), m.animate(), m.loadTaskSnapshot(id), m.refreshSubagents(id))
}

func (m *model) receiveRunEvent(event *app.Event) tea.Cmd {
	next := m.run.next()
	id := m.run.stream.RunID()
	if event.RunID != "" && event.RunID != id {
		if event.ParentRunID == id {
			m.openUserQuestion(event)
			m.updateConversationEvent(event)
		}
		return next
	}
	if event.Sequence > 0 {
		if event.Sequence <= m.run.lastSequence {
			// A delayed completion still carries authoritative state for its call.
			// Conversation correlation rejects duplicates and terminal regressions.
			if event.Type != "tool_completed" {
				return next
			}
		} else {
			m.run.lastSequence = event.Sequence
		}
	}
	refreshSnapshot := m.isUnreconciledToolCompletion(event)
	m.openUserQuestion(event)
	m.updateConversationEvent(event)
	commands := []tea.Cmd{next}
	if refreshSnapshot && event.RunID == id && m.isTaskToolCompletion(event) {
		commands = append(commands, m.loadTaskSnapshot(id))
	}
	if refreshSnapshot && event.RunID == id && m.isSubagentToolCompletion(event) {
		commands = append(commands, m.refreshSubagents(id))
	}
	return tea.Batch(commands...)
}

func (m *model) stopObserving() {
	// An interrupted stream can end before a tool result arrives.
	runID := ""
	if m.run.stream != nil {
		runID = m.run.stream.RunID()
	}
	for i := range m.conversation.entries {
		entry := &m.conversation.entries[i]
		if entry.kind == conversationTool && entry.toolRunID == runID && entry.state == "Running" {
			entry.state = "No result"
		}
	}
	m.run.detach()
	m.activity.Stop()
	m.conversation.activity = conversationActivity{}
	m.todoGeneration++
	m.subagentGeneration++
	m.subagents = nil
	m.question = nil
}

func (m *model) interruptRun(err error) tea.Cmd {
	m.previous = m.run.stream.RunID()
	m.retryPrevious = m.previous != ""
	m.stopObserving()
	// The run may still need the files after the observation ends.
	m.activeImagePaths = nil
	m.code = 130
	m.status = "Execution interrupted; resume the saved run explicitly"
	if err != nil {
		m.lastError = err.Error()
		m.status = summarizeError(m.lastError)
	}
	if m.quitting {
		return tea.Quit
	}
	return m.resumePendingMessage(nil)
}

func (m *model) queueResumeAfterCancel(prompt, shown string, imagePaths []string) tea.Cmd {
	if m.run.stream == nil || !m.run.canceling {
		return nil
	}
	m.resumeAfterCancel = &pendingResumeMessage{
		text:       prompt,
		shown:      shown,
		imagePaths: append([]string(nil), imagePaths...),
	}
	m.status = "Message queued to resume after cancellation"
	return m.composer.editor.Focus()
}

func (m *model) resumePendingMessage(result *app.Result) tea.Cmd {
	pending := m.resumeAfterCancel
	if pending == nil {
		return nil
	}
	m.resumeAfterCancel = nil
	canResume := m.retryPrevious
	if result != nil && result.State == "completed" && result.ExitCode == 0 {
		canResume = true
	}
	if (result != nil && result.ExitCode == 4) || m.approval != nil {
		canResume = false
	}
	if !canResume {
		m.composer.editor.SetValue(pending.text)
		m.pastedImages = append([]string(nil), pending.imagePaths...)
		m.styleEditor()
		m.sizeEditor()
		if m.approval == nil && (result == nil || result.ExitCode != 4) {
			m.status = "Execution settled; message is ready to send"
		}
		if m.approval != nil {
			return nil
		}
		return m.composer.editor.Focus()
	}
	request := m.chatRequest(pending.text)
	request.ImagePaths = append([]string(nil), pending.imagePaths...)
	m.activeImagePaths = append(m.activeImagePaths, request.ImagePaths...)
	m.appendUser(pending.shown, "You")
	return m.start(request)
}

func completionLabel(started, finished time.Time) string {
	elapsed := finished.Sub(started)
	duration := "<1s"
	if elapsed >= time.Second {
		duration = elapsed.Round(time.Second).String()
	}
	return "Worked for " + duration + " · " + finished.Format("15:04")
}

func (m *model) finishRun(result *app.Result, runErr error) tea.Cmd {
	if errors.Is(runErr, context.Canceled) && result.ExitCode == 130 && (result.State == "aborted" || result.State == "cancelled" || result.State == "canceled") {
		runErr = nil
	}
	started, finished := m.run.started, time.Now()
	m.stopObserving()
	removePastedImages(m.activeImagePaths, m.workspaceRoot)
	m.activeImagePaths = nil
	if result.State != "" {
		m.previous = result.ID
		m.retryPrevious = result.Approval == nil && (result.ExitCode == 4 || (result.State == "failed" || result.State == "recoverable") && result.ExitCode == 1 || (result.State == "cancelled" || result.State == "canceled" || result.State == "aborted") && result.ExitCode == 130)
	}
	m.code = result.ExitCode
	m.approval = result.Approval
	m.resume = app.Request{ID: result.ID}
	m.status = stateLabel(result.State)
	m.runDetails = fmt.Sprintf("Run: %s\nState: %s\nCheckpoint: %d", result.ID, result.State, result.Checkpoint)
	if result.State == "in_doubt" || result.ExitCode == 4 {
		m.status = "Outcome uncertain · reconcile before retry"
		m.runDetails += fmt.Sprintf("\n\nInspect with: opera sessions operations %s\nAfter observing the effect, reconcile with: opera reconcile %s <operation-key> <observed-result>", result.ID, result.ID)
	}
	text := m.text
	if text == "" {
		text = result.Text
	}
	ledgerText := m.assistantTextForCurrentRun(result.ID)
	missingText := ""
	if strings.HasPrefix(text, ledgerText) {
		missingText = strings.TrimPrefix(text, ledgerText)
	} else if ledgerText == "" {
		missingText = text
	}
	m.text = ""
	m.streamBuffer = nil
	commands := []tea.Cmd{}
	identity := fmt.Sprintf("%s:%d", result.ID, result.Checkpoint)
	if m.conversation.commitCheckpoint(identity) {
		if missingText != "" {
			id := m.currentAssistantID
			if id == "" {
				id = fmt.Sprintf("assistant:%s:%d", result.ID, result.Checkpoint)
			}
			entry := m.entry(id, conversationEntry{id: id, kind: conversationAssistant, state: "Opera", intermediate: result.ExitCode != 0 || result.Approval != nil})
			entry.text += missingText
			entry.rendered = ""
			entry.renderedWidth = 0
			m.appendEntry(entry)
		}
		if result.State == "completed" && result.ExitCode == 0 && result.Approval == nil && runErr == nil {
			if index, ok := m.conversation.entryIndexes[m.currentAssistantID]; ok && !started.IsZero() {
				m.conversation.entries[index].completion = completionLabel(started, finished)
				m.conversation.entries[index].toolSummary = m.conversation.resultSummary(result.ID)
			} else if missingText == "" && ledgerText == "" {
				m.status = "Completed with no text output"
			}
		}
		if runErr != nil {
			m.appendEntry(conversationEntry{id: fmt.Sprintf("error:%s:%d", result.ID, result.Checkpoint), kind: conversationError, text: runErr.Error()})
		}
	}
	if index, exists := m.conversation.entryIndexes[m.currentAssistantID]; exists && result.ExitCode == 0 && result.Approval == nil {
		m.conversation.entries[index].awaitingClassification = false
	}
	if runErr != nil {
		m.lastError = runErr.Error()
		if result.ExitCode != 4 {
			m.status = "Failed"
		}
	}
	if result.Completion != nil && len(result.Completion.Criteria) > 0 {
		m.runDetails += fmt.Sprintf("\nVerified criteria: %d/%d", result.Completion.VerifiedCount(), len(result.Completion.Criteria))
		if len(result.Completion.Findings) > 0 {
			verified, hypotheses, limitations := result.Completion.FindingCounts()
			m.runDetails += fmt.Sprintf("\nAudit findings: %d verified · %d hypotheses · %d documented limitations", verified, hypotheses, limitations)
		}
		if result.State == "recoverable" && result.Approval == nil {
			m.status = "Work incomplete · /resume"
			m.runDetails += fmt.Sprintf("\nResume: opera resume %s", result.ID)
		}
	}

	if m.approval != nil {
		m.status = "Approval required"
		m.appendEntry(conversationEntry{id: "approval:" + m.approval.ID, kind: conversationSystem, text: "Approval required for " + m.approval.Tool + ". Review the operation, then allow or deny it."})
		if cmd := m.openApproval(); cmd != nil {
			commands = append(commands, cmd)
		}
	}
	if cmd := m.resumePendingMessage(result); cmd != nil {
		commands = append(commands, cmd)
	}
	m.resize()
	if m.quitting {
		return tea.Sequence(append(commands, tea.Quit)...)
	}
	if len(m.queuedMessages) > 0 && result.ExitCode == 0 {
		m.commitQueuedMessages()
		commands = append(commands, m.start(app.Request{ContinueFrom: m.previous}))
	}
	return tea.Sequence(commands...)
}

func (m model) assistantTextForCurrentRun(runID string) string {
	baseID := fmt.Sprintf("assistant:%s:%d", runID, m.run.generation)
	var text strings.Builder
	for _, entry := range m.conversation.entries {
		if entry.kind == conversationAssistant && (entry.id == baseID || strings.HasPrefix(entry.id, baseID+":")) {
			text.WriteString(entry.text)
		}
	}
	return text.String()
}
