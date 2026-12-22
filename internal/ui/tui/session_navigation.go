package tui

import (
	"context"
	"fmt"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	app "github.com/diasYuri/opera/internal/modules/execution"
)

type SessionLifecycle interface {
	NewSession(context.Context) error
	ForkSession(context.Context, string) (string, error)
}

// sessionNavigation owns the in-flight action and the selected branch target.
type sessionNavigation struct {
	generation uint64
	cancel     context.CancelFunc
	readOnly   bool
	selected   *SessionSummary
	checkpoint uint64
}

func (n *sessionNavigation) begin(parent context.Context, readOnly bool) (context.Context, uint64) {
	n.stop()
	n.generation++
	ctx, cancel := context.WithCancel(parent)
	n.cancel = cancel
	n.readOnly = readOnly
	return ctx, n.generation
}

func (n *sessionNavigation) pending() bool { return n.cancel != nil }

func (n *sessionNavigation) stop() {
	if n.cancel != nil {
		n.cancel()
		n.cancel = nil
	}
	n.readOnly = false
}

type sessionNavigationResult interface {
	action() sessionActionResult
}

type sessionActionResult struct {
	generation uint64
	err        error
}

func (r sessionActionResult) action() sessionActionResult { return r }

type sessionsMsg struct {
	sessionActionResult
	values []SessionSummary
	tree   bool
}

type sessionViewMode uint8

const (
	viewSession sessionViewMode = iota
	resumeSession
	branchReady
)

type sessionViewMsg struct {
	sessionActionResult
	value SessionView
	mode  sessionViewMode
}

type branchMsg struct {
	sessionActionResult
	id string
}

type sessionLifecycleMsg struct {
	sessionActionResult
	command string
	id      string
}

func (m model) updateSessionNavigation(message sessionNavigationResult) (tea.Model, tea.Cmd) {
	result := message.action()
	if !m.navigation.pending() || result.generation != m.navigation.generation {
		return m, nil
	}
	m.navigation.stop()
	if result.err != nil {
		m.lastError = result.err.Error()
		m.status = summarizeError(m.lastError)
		return m, m.composer.editor.Focus()
	}
	switch msg := message.(type) {
	case sessionsMsg:
		items := make([]list.Item, 0, len(msg.values))
		for _, value := range msg.values {
			items = append(items, sessionChoice{SessionSummary: value})
		}
		if len(items) == 0 {
			m.status = "No sessions are available for this workspace"
			return m, m.composer.editor.Focus()
		}
		kind, title := "session-resume", "Resume a session"
		if msg.tree {
			kind, title = "session-tree", "Session tree"
			items = sessionTree(msg.values)
		}
		if m.workspace != "" {
			title += " · " + m.workspace
		}
		m.openSelector(title, items, m.modelDelegate())
		m.overlay.selectionKind = kind
		return m, nil
	case sessionViewMsg:
		m.loadSessionView(msg.value)
		switch msg.mode {
		case resumeSession:
			m.previous = msg.value.Summary.ID
			m.retryPrevious = msg.value.Summary.State != "completed"
			m.resume = app.Request{ID: msg.value.Summary.ID}
			switch msg.value.Summary.State {
			case "in_doubt":
				m.status = "Outcome uncertain · inspect and reconcile before resuming"
			case "completed":
				m.status = "Session ready · the next message continues from this checkpoint"
			default:
				m.status = "Resuming saved checkpoint · browsing does not replay completed effects"
				return m, tea.Batch(m.composer.editor.Focus(), m.start(app.Request{ID: msg.value.Summary.ID}))
			}
		case branchReady:
			m.previous = msg.value.Summary.ID
			m.retryPrevious = true
			m.resume = app.Request{ID: msg.value.Summary.ID}
			m.status = "Branch ready · enter a message to continue from the selected checkpoint"
			m.appendVisualEvent("branch:"+msg.value.Summary.ID, visualBranch, "Session branch", fmt.Sprintf("Created from checkpoint %d", msg.value.Summary.Checkpoint), "Ready")
			m.refreshConversation()
		default:
			m.previous = ""
			m.retryPrevious = false
			m.resume = app.Request{}
			m.status = fmt.Sprintf("Viewing %s · checkpoint %d", msg.value.Summary.SessionID, msg.value.Summary.Checkpoint)
		}
		return m, m.composer.editor.Focus()
	case branchMsg:
		return m, m.loadSession(msg.id, 0, branchReady)
	case sessionLifecycleMsg:
		m.clearConversation()
		if msg.command == "/fork" {
			m.previous = msg.id
			m.resume = app.Request{ID: msg.id}
			m.retryPrevious = true
			m.status = "Fork ready · parent context is hidden and the conversation is empty"
			return m, m.composer.editor.Focus()
		}
		m.status = "Started a new session"
		return m, m.composer.editor.Focus()
	}
	return m, nil
}

func (m *model) changeSession(text, commandName string) tea.Cmd {
	if text != commandName {
		m.status = "Use the command without arguments"
		return nil
	}
	if m.run.stream != nil || m.run.opening || m.approval != nil || m.actionPending || m.navigation.pending() {
		m.status = "Resolve the active action before changing sessions"
		return nil
	}
	lifecycle, ok := m.service.(SessionLifecycle)
	if !ok {
		m.status = "Session commands are unavailable"
		return nil
	}
	id := m.previous
	if commandName == "/fork" && id == "" {
		m.status = "There is no completed session to fork"
		return nil
	}
	ctx, generation := m.navigation.begin(m.ctx, false)
	if commandName == "/fork" {
		m.status = "Preparing compact hidden context…"
		return func() tea.Msg {
			branch, err := lifecycle.ForkSession(ctx, id)
			return sessionLifecycleMsg{sessionActionResult: sessionActionResult{generation, err}, command: commandName, id: branch}
		}
	}
	return func() tea.Msg {
		return sessionLifecycleMsg{sessionActionResult: sessionActionResult{generation, lifecycle.NewSession(ctx)}, command: commandName}
	}
}

func (m *model) openSessionPicker(tree bool) tea.Cmd {
	browser, ok := m.service.(SessionBrowser)
	if !ok {
		m.status = "Session navigation is unavailable in this chat"
		return nil
	}
	ctx, generation := m.navigation.begin(m.ctx, true)
	m.status = "Loading saved sessions…"
	return func() tea.Msg {
		values, err := browser.SessionChoices(ctx)
		return sessionsMsg{sessionActionResult: sessionActionResult{generation, err}, values: values, tree: tree}
	}
}

func (m *model) loadSessionView(view SessionView) {
	m.navigation.stop()
	m.run.detach()
	m.resetUsage()
	m.footer.usage = view.Usage
	m.question = nil
	m.navigation.selected = &view.Summary
	m.approval = nil
	m.lastError = ""
	m.runDetails = fmt.Sprintf("Session: %s\nRun: %s\nState: %s\nCheckpoint: %d", view.Summary.SessionID, view.Summary.ID, view.Summary.State, view.Summary.Checkpoint)
	m.readThrough = 0
	m.conversation.resetLedger()
	m.queuedMessages = nil
	m.text = ""
	m.streamBuffer = nil
	m.currentAssistantID = ""
	m.assistantSegment = 0
	for _, message := range view.Messages {
		kind, state := conversationAssistant, "Opera"
		if message.Role == "You" {
			kind, state = conversationUser, "You"
		}
		m.appendEntry(conversationEntry{id: message.ID, kind: kind, state: state, text: message.Text, intermediate: message.Intermediate})
	}
	if len(view.Messages) == 0 {
		m.appendEntry(conversationEntry{id: "history-empty:" + view.Summary.ID, kind: conversationSystem, text: "No readable user or assistant messages are stored at this checkpoint."})
	}
	m.resize()
	m.conversation.GotoBottom()
}

func (m *model) loadSession(id string, version uint64, mode sessionViewMode) tea.Cmd {
	browser, ok := m.service.(SessionBrowser)
	if !ok {
		m.status = "Session navigation is unavailable in this chat"
		return nil
	}
	m.overlay.dismissSelector()
	ctx, generation := m.navigation.begin(m.ctx, true)
	m.status = "Loading saved conversation…"
	return func() tea.Msg {
		view, err := browser.ReadSession(ctx, id, version)
		return sessionViewMsg{sessionActionResult: sessionActionResult{generation, err}, value: view, mode: mode}
	}
}

func (m *model) clearConversation() {
	m.recentSession = ""
	m.previous = ""
	m.resume = app.Request{}
	m.retryPrevious = false
	m.run.detach()
	m.resetUsage()
	m.approval = nil
	m.lastError = ""
	m.runDetails = ""
	m.text = ""
	m.streamBuffer = nil
	m.conversation.resetLedger()
	m.queuedMessages = nil
	m.currentAssistantID = ""
	m.assistantSegment = 0
	m.todoTasks = nil
	m.todoRunID = ""
	m.todoGeneration++
	m.subagents = nil
	m.subagentRunID = ""
	m.subagentGeneration++
	m.navigation.selected = nil
	m.overlay.dismissPanel()
	m.overlay.panelTitle = ""
	m.readThrough = 0
	m.composer.editor.Reset()
	m.refreshContext()
	m.resize()
}

func (m *model) openSessionActions(summary SessionSummary) {
	m.navigation.selected = &summary
	items := []list.Item{
		sessionActionChoice{key: "view", title: "View conversation history", description: "Read saved messages without resuming the run"},
	}
	if summary.State == "completed" {
		items = append(items, sessionActionChoice{key: "continue", title: "Continue this session", description: "The next message starts from the selected completed checkpoint"})
		items = append(items, sessionActionChoice{key: "branch-latest", title: fmt.Sprintf("Create branch from checkpoint %d", summary.Checkpoint), description: "Create a new durable session; the original history stays unchanged"})
	} else if summary.State != "in_doubt" {
		items = append(items, sessionActionChoice{key: "resume", title: "Resume saved checkpoint", description: "Resume run " + summary.ID + " using the existing recovery checks"})
	} else {
		items = append(items, sessionActionChoice{key: "resume", title: "Inspect recovery state", description: "Resume is blocked until uncertain operations are reconciled"})
	}
	if len(summary.Checkpoints) > 0 {
		items = append(items, sessionActionChoice{key: "checkpoints", title: "Browse checkpoints", description: "Select a saved checkpoint to inspect or branch from"})
	}
	m.openSelector("Session · "+summary.Title, items, m.modelDelegate())
	m.overlay.selectionKind = "session-actions"
}

func (m *model) openCheckpointPicker(summary SessionSummary) {
	items := make([]list.Item, 0, len(summary.Checkpoints))
	for _, version := range summary.Checkpoints {
		items = append(items, checkpointChoice{SessionSummary: summary, Version: version})
	}
	if len(items) == 0 {
		m.status = "No saved checkpoints are available for this run"
		return
	}
	m.openSelector("Checkpoints · "+summary.Title, items, m.modelDelegate())
	m.overlay.selectionKind = "checkpoint-list"
}

func (m *model) openBranchConfirmation(summary SessionSummary, version uint64) tea.Cmd {
	m.navigation.selected = &summary
	m.navigation.checkpoint = version
	form := huh.NewForm(huh.NewGroup(
		huh.NewConfirm().Key("confirm").Title(fmt.Sprintf("Create a new branch from run %s at checkpoint %d?", summary.ID, version)).Description("This writes a new session record. The source session and its effects are not changed.").Affirmative("Create branch").Negative("Cancel"),
	))
	return m.openForm("Create session branch", form, "branch-confirm", "", "")
}

func (m *model) branch(summary SessionSummary, version uint64) tea.Cmd {
	browser, ok := m.service.(SessionBrowser)
	if !ok {
		m.status = "Session branching is unavailable in this chat"
		return nil
	}
	ctx, generation := m.navigation.begin(m.ctx, false)
	m.status = fmt.Sprintf("Creating a branch from checkpoint %d…", version)
	return func() tea.Msg {
		id, err := browser.BranchSession(ctx, summary.ID, version)
		return branchMsg{sessionActionResult: sessionActionResult{generation, err}, id: id}
	}
}

func (m *model) selectSession(item list.Item, kind string) (tea.Cmd, bool) {
	switch selected := item.(type) {
	case sessionChoice:
		if kind == "session-tree" {
			m.openSessionActions(selected.SessionSummary)
			return nil, true
		}
		return m.loadSession(selected.ID, 0, resumeSession), true
	case sessionActionChoice:
		if kind == "session-actions" && m.navigation.selected != nil {
			summary := *m.navigation.selected
			switch selected.key {
			case "view":
				return m.loadSession(summary.ID, 0, viewSession), true
			case "continue", "resume":
				return m.loadSession(summary.ID, 0, resumeSession), true
			case "branch-latest":
				return m.openBranchConfirmation(summary, summary.Checkpoint), true
			case "checkpoints":
				m.openCheckpointPicker(summary)
				return nil, true
			}
		}
		if kind == "checkpoint-actions" && m.navigation.selected != nil {
			summary := *m.navigation.selected
			switch selected.key {
			case "checkpoint-view":
				return m.loadSession(summary.ID, m.navigation.checkpoint, viewSession), true
			case "checkpoint-branch":
				return m.openBranchConfirmation(summary, m.navigation.checkpoint), true
			}
		}
	case checkpointChoice:
		m.navigation.selected = &selected.SessionSummary
		m.navigation.checkpoint = selected.Version
		items := []list.Item{
			sessionActionChoice{key: "checkpoint-view", title: "View this checkpoint", description: fmt.Sprintf("Read run %s at checkpoint %d without resuming", selected.ID, selected.Version)},
			sessionActionChoice{key: "checkpoint-branch", title: "Create branch from this checkpoint", description: fmt.Sprintf("Create a new session based on run %s at checkpoint %d", selected.ID, selected.Version)},
		}
		m.openSelector(fmt.Sprintf("Checkpoint %d", selected.Version), items, m.modelDelegate())
		m.overlay.selectionKind = "checkpoint-actions"
		return nil, true
	}
	return nil, false
}

// Attach a branch to its origin when that run is available. Missing parents
// and cycles must not make a saved session unreachable.
func sessionTree(values []SessionSummary) []list.Item {
	known := map[string]bool{}
	for _, s := range values {
		known[s.ID] = true
	}
	children := map[string][]SessionSummary{}
	for _, s := range values {
		parent := s.Origin
		if !known[parent] {
			parent = s.Parent
		}
		if !known[parent] || parent == s.ID {
			parent = ""
		}
		children[parent] = append(children[parent], s)
	}
	seen := map[string]bool{}
	var items []list.Item
	var visit func(SessionSummary, string, string)
	visit = func(s SessionSummary, prefix, indent string) {
		if seen[s.ID] {
			return
		}
		seen[s.ID] = true
		items = append(items, sessionChoice{s, prefix})
		group := children[s.ID]
		for i, child := range group {
			branch, next := "├─ ", "│  "
			if i == len(group)-1 {
				branch, next = "└─ ", "   "
			}
			if len(indent) > 72 {
				indent = "… "
			}
			visit(child, indent+branch, indent+next)
		}
	}
	for _, s := range children[""] {
		visit(s, "", "")
	}
	for _, s := range values {
		visit(s, "", "")
	}
	return items
}
