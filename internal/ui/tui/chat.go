// Package tui renders application events and emits application actions. Only
// Bubble Tea Update mutates the presentation state; commands perform all I/O.
package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	app "github.com/diasYuri/opera/internal/modules/execution"
)

type ImageFollowUp interface {
	FollowUpWithImages(string, string, []string) error
}

type model struct {
	warnings     <-chan app.ContextWarning
	footer       footerModel
	ctx          context.Context
	service      Executor
	composer     composerModel
	overlay      overlayModel
	conversation conversationModel
	spinner      spinner.Model
	keys         chatKeyMap
	approvalForm *huh.Form
	question     *questionFlow

	workspace              string
	workspaceRoot          string
	version, homeDir       string
	provider               string
	modelName              string
	reasoningLevel         string
	lastError              string
	runDetails             string
	text, status, previous string
	runtimeMode            string
	imageProtocol          imageProtocol
	streamBuffer           *strings.Builder
	queuedMessages         []string
	resumeAfterCancel      *pendingResumeMessage
	attachments            []AttachmentPreview
	pastedImages           []string
	activeImagePaths       []string

	assistantSegment    uint64
	currentAssistantID  string
	todoTasks           []TaskItem
	todoRunID           string
	todoGeneration      uint64
	subagents           []SubagentItem
	subagentRunID       string
	subagentGeneration  uint64
	readThrough         int
	toolDetailsExpanded bool

	run               runObservation
	navigation        sessionNavigation
	approval          *app.Approval
	approvalSelection int
	resume            app.Request

	code          int
	width, height int

	retryPrevious     bool
	loginPrompt       *app.LoginPrompt
	login             *loginFlow
	formKind, formKey string
	formValue         string
	selectedProvider  string

	completions             []completionItem
	completionGeneration    uint64
	extensionContributions  []ExtensionContribution
	completionIndex         int
	actionPending, quitting bool
	dark, noMotion          bool
	systemDark              bool
	recentSession           string
	themeMode               string
	activity                activityModel
}

type frameMsg struct{ generation uint64 }
type taskSnapshotMsg struct {
	runID      string
	generation uint64
	snapshot   TaskSnapshot
	err        error
}
type clipboardImageMsg struct {
	data []byte
	err  error
}
type clipboardTextMsg struct {
	text string
	err  error
}
type pastedImageSavedMsg struct {
	path string
	err  error
}
type choice string

func (c choice) Title() string       { return string(c) }
func (c choice) Description() string { return "Select for the next run" }
func (c choice) FilterValue() string { return string(c) }

type modeChoice struct{ mode app.RuntimeMode }

func (c modeChoice) Title() string       { return c.mode.Name }
func (c modeChoice) Description() string { return c.mode.Description }
func (c modeChoice) FilterValue() string { return c.mode.ID }

type choicesMsg struct {
	values []string
	err    error
}

// SessionInfo supplies display metadata without coupling the UI to a runtime.
type SessionInfo interface {
	SessionInfo() (workspace, provider, model string)
}

type ThemePreferenceProvider interface {
	ThemePreference() string
}

type ModelChooser interface {
	ModelChoices(context.Context) ([]string, error)
}
type ProviderModelChooser interface {
	ModelCatalogProvider
}
type recentSessionMsg SessionSummary
type panelMsg struct {
	text          string
	err           error
	title         string
	runGeneration uint64
}
type compactMsg struct {
	usage    app.ContextUsage
	hasUsage bool
	err      error
}
type Commander interface {
	Command(context.Context, string) (string, error)
}

func belowCompactionThreshold(usage app.ContextUsage) bool {
	contextTokens := usage.OperationalContextTokens
	if contextTokens <= 0 {
		contextTokens = usage.ContextTokens
	}
	return contextTokens > 0 && (usage.CounterVersion != "" || usage.InputTokens > 0) && usage.InputTokens < contextTokens*3/5
}

type ShellExecutor interface {
	RunShell(context.Context, string) (string, error)
}
type shellResultMsg struct {
	command string
	output  string
	err     error
}

type ChatOptions struct {
	Version  string
	NoMotion bool
}

func Chat(ctx context.Context, service Executor, input io.Reader, output io.Writer, initial app.Request, opts ChatOptions) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	warnings := make(chan app.ContextWarning, 32)
	m := newModel(app.WithContextWarnings(ctx, warnings), service, initial, opts.NoMotion)
	m.warnings = warnings
	m.footer.updates = make(chan usageMsg, 16)
	m.version = opts.Version
	m.imageProtocol = terminalImageProtocol(output)
	options := []tea.ProgramOption{tea.WithInput(input), tea.WithOutput(output), tea.WithContext(ctx), tea.WithFPS(20)}
	if _, set := os.LookupEnv("NO_COLOR"); set {
		options = append(options, tea.WithColorProfile(colorprofile.Ascii))
	}
	program := tea.NewProgram(m, options...)
	final, err := program.Run()
	if err != nil {
		if finished, ok := final.(model); ok {
			removePastedImages(finished.pastedImages, finished.workspaceRoot)
		}
		return 1, err
	}
	finished := final.(model)
	removePastedImages(finished.pastedImages, finished.workspaceRoot)
	return finished.code, nil
}
func (m model) nextWarning() tea.Cmd {
	ctx, warnings := m.ctx, m.warnings
	return func() tea.Msg {
		select {
		case warning := <-warnings:
			return warning
		case <-ctx.Done():
			return nil
		}
	}
}

func formatContextWarning(w app.ContextWarning) string {
	msg := strings.TrimSpace(strings.ReplaceAll(safeText(w.Message), "\n", " "))
	code := strings.TrimSpace(strings.ReplaceAll(safeText(w.Code), "\n", " "))
	if msg == "" && code != "" {
		msg = code
	}
	parts := []string{"Warning: " + msg}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if w.TargetTokens > 0 {
		parts = append(parts, fmt.Sprintf("target=%d", w.TargetTokens))
	}
	if w.RetainedTokens > 0 || code == "tail_reduced" || code == "emergency_archive" || code == "window_blocked" {
		parts = append(parts, fmt.Sprintf("retained=%d", w.RetainedTokens))
	}
	if w.InputLimit > 0 {
		parts = append(parts, fmt.Sprintf("limit=%d", w.InputLimit))
	}
	if reason := strings.TrimSpace(strings.ReplaceAll(safeText(w.Reason), "\n", " ")); reason != "" {
		parts = append(parts, "reason="+reason)
	}
	if w.Estimated {
		parts = append(parts, "(estimated)")
	}
	if key, id := strings.TrimSpace(strings.ReplaceAll(safeText(w.Key), "\n", " ")), strings.TrimSpace(strings.ReplaceAll(safeText(w.ID), "\n", " ")); key != "" && id != "" {
		parts = append(parts, key+"="+id)
	}
	if action := strings.TrimSpace(strings.ReplaceAll(safeText(w.Action), "\n", " ")); action != "" {
		parts = append(parts, "action="+action)
	}
	return strings.Join(parts, " · ")
}

func (m model) Init() tea.Cmd {
	commands := []tea.Cmd{tea.RequestBackgroundColor}
	var background []tea.Cmd
	if cmd := m.readBranch(); cmd != nil {
		background = append(background, cmd)
	}
	if m.footer.updates != nil {
		background = append(background, m.nextUsage())
	}
	if reader, ok := m.service.(interface {
		RecentSession(context.Context) (SessionSummary, error)
	}); ok && m.resume.ID == "" && m.resume.Prompt == "" && m.modelName != "" {
		background = append(background, func() tea.Msg {
			recent, err := reader.RecentSession(m.ctx)
			if err != nil || recent.ID == "" {
				return nil
			}
			return recentSessionMsg(recent)
		})
	}
	if m.warnings != nil {
		background = append(background, m.nextWarning())
	}
	if cmd := m.loadVisualContributions(); cmd != nil {
		background = append(background, cmd)
	}
	if cmd := m.loadAttachmentPreviews(); cmd != nil {
		background = append(background, cmd)
	}
	if m.resume.ID != "" || m.resume.Prompt != "" {
		commands = append(commands, m.openRun(m.resume))
	} else {
		commands = append(commands, m.composer.editor.Focus())
	}
	sequence := tea.Sequence(commands...)
	if len(background) == 0 {
		return sequence
	}
	return tea.Batch(sequence, tea.Batch(background...))
}

// Update settles dimensions after every transition, including paste, completions
// and asynchronous status changes, before Bubble Tea renders the next frame.
func (m model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(message)
	settled := next.(model)
	_, focus := message.(tea.FocusMsg)
	_, shell := message.(shellResultMsg)
	if focus || shell || m.workspaceRoot != settled.workspaceRoot || m.run.stream != nil && settled.run.stream == nil {
		settled.footer.branchGeneration++
		cmd = tea.Batch(cmd, settled.readBranch())
	}
	if _, animation := message.(frameMsg); !animation {
		settled.resize()
		if len(m.todoLines()) != len(settled.todoLines()) {
			// Repaint the terminal after moving the boundary between history
			// and the fixed todo panel so old task rows are erased.
			cmd = tea.Sequence(tea.ClearScreen, cmd)
		}
	}
	return settled, cmd
}

func (m model) busy() bool {
	return m.actionPending || m.navigation.pending() || m.run.opening || m.run.terminal != nil
}

func (m model) update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case branchLabelMsg:
		if msg.generation == m.footer.branchGeneration {
			m.footer.branch = msg.label
		}
		return m, nil
	case usageMsg:
		if msg.generation == m.footer.usageGeneration {
			m.footer.usage = msg.usage
		}
		return m, m.nextUsage()
	case recentSessionMsg:
		if m.previous == "" && len(m.conversation.entries) == 0 {
			m.recentSession = activityPreview(msg.Title)
			if !msg.Updated.IsZero() {
				m.recentSession += " · " + msg.Updated.Local().Format("15:04")
			}
		}
		return m, nil
	case app.ContextWarning:
		text := formatContextWarning(msg)
		m.appendEntry(conversationEntry{id: "warning:" + text, kind: conversationSystem, text: text, warning: true})
		m.refreshConversation()
		return m, m.nextWarning()
	case sessionNavigationResult:
		return m.updateSessionNavigation(msg)
	case runOpened, runUpdateMsg, runControlMsg, taskSnapshotMsg, subagentSnapshotMsg, subagentTickMsg:
		return m.updateRun(msg)
	case completionsMsg:
		m.receiveCompletions(msg)
		m.resize()
		return m, nil
	case modelCatalogMsg:
		m.actionPending = false
		m.status = "Ready"
		if msg.err != nil {
			m.lastError = msg.err.Error()
			m.status = summarizeError(msg.err.Error())
			if msg.provider == "openai-subscription" {
				m.status += " · use /login to connect the account"
			} else {
				m.status += " · check provider credentials and endpoint settings"
			}
			return m, m.composer.editor.Focus()
		}
		items := make([]list.Item, 0, len(msg.values))
		for _, value := range msg.values {
			items = append(items, modelChoice{value})
		}
		if len(items) == 0 {
			m.status = "No models available · connect a provider with /login or check credentials"
			return m, m.composer.editor.Focus()
		}
		delegate := m.modelDelegate()
		delegate.ShowDescription = false
		delegate.SetHeight(1)
		m.openSelector(m.modelTitle(), items, delegate)
		m.overlay.selectionKind = "model-menu"
		return m, nil
	case modelSelectionMsg:
		m.actionPending = false
		if msg.err != nil {
			m.lastError = msg.err.Error()
			m.status = summarizeError(msg.err.Error())
			return m, m.composer.editor.Focus()
		}
		m.refreshContext()
		m.lastError = ""
		m.status = "Model selected"
		return m, m.composer.editor.Focus()
	case settingResultMsg:
		m.actionPending = false
		if msg.err != nil {
			m.lastError = msg.err.Error()
			m.status = summarizeError(msg.err.Error())
			m.resize()
			return m, m.composer.editor.Focus()
		}
		m.refreshContext()
		if msg.key == "ui.theme" {
			m.applyThemePreference()
			m.styleEditor()
			m.refreshConversation()
		}
		m.status = msg.message
		if msg.key == "ui.activity" && m.run.stream != nil {
			m.status = "Running"
		}
		m.lastError = ""
		m.resize()
		if msg.key == "context.add" || msg.key == "context.remove" {
			return m, tea.Batch(m.composer.editor.Focus(), m.loadAttachmentPreviews())
		}
		return m, m.composer.editor.Focus()
	case settingsMsg:
		m.actionPending = false
		items := make([]list.Item, 0, len(msg.values))
		for _, value := range msg.values {
			items = append(items, settingChoice{value})
		}
		m.openSelector("Settings           Value", items, m.modelDelegate())
		m.overlay.selectionKind = "settings"
		return m, nil
	case visualExtensionsMsg:
		if msg.err != nil {
			m.status = "Some extension UI contributions could not be loaded"
			return m, nil
		}
		m.extensionContributions = normalizeExtensionContributions(msg.items)
		command := m.refreshCompletions()
		m.resize()
		return m, command
	case attachmentPreviewsMsg:
		if msg.err != nil {
			m.attachments = nil
			m.status = "Attachment preview metadata is unavailable"
			return m, nil
		}
		m.attachments = msg.items
		m.prepareAttachmentPreviews()
		m.resize()
		return m, nil
	case loginEvent:
		return m.updateLogin(msg)
	case choicesMsg:
		m.actionPending = false
		if msg.err != nil {
			m.status = summarizeError(msg.err.Error())
			m.lastError = msg.err.Error()
			return m, m.composer.editor.Focus()
		}
		items := make([]list.Item, 0, len(msg.values))
		for _, v := range msg.values {
			items = append(items, choice(v))
		}
		if len(items) == 0 {
			m.status = "No models are available for this account · /login to reconnect"
			return m, m.composer.editor.Focus()
		}
		m.openSelector(m.modelTitle(), items, m.modelDelegate())
		m.overlay.selectionKind = "model"

		return m, nil
	case panelMsg:
		m.actionPending = false
		if msg.runGeneration != 0 && msg.runGeneration != m.run.generation {
			return m, nil
		}
		m.refreshContext()
		title := msg.title
		if title == "" {
			title = "Session details"
		}
		if msg.err == nil {
			m.showReport(title, msg.text)
		} else {
			m.lastError = msg.err.Error()
			m.openPanel("Error details", m.lastError)
		}
		return m, nil
	case compactMsg:
		m.actionPending = false
		if msg.err != nil {
			m.lastError = msg.err.Error()
			m.status = summarizeError(msg.err.Error())
			return m, nil
		}
		m.lastError = ""
		if msg.hasUsage {
			m.footer.usage = msg.usage
		}
		m.status = "Context compacted"
		return m, nil
	case shellResultMsg:
		m.actionPending = false
		id := m.conversation.nextIdentity("shell")
		output := msg.output
		state := "Completed"
		if msg.err != nil {
			state = "Failed"
			m.lastError = msg.err.Error()
			m.status = summarizeError(msg.err.Error())
			if output != "" {
				output += "\n"
			}
			output += "Command failed: " + msg.err.Error()
		} else {
			m.lastError = ""
			m.status = "Ready"
		}
		m.appendEntry(conversationEntry{id: id, kind: conversationShell, text: output, state: state, failed: msg.err != nil})
		m.refreshConversation()
		m.resize()
		return m, m.composer.editor.Focus()
	case frameMsg:
		return m.updateFrame(msg)
	case clipboardImageMsg:
		if msg.err != nil {
			m.status = "Clipboard has no supported image"
			return m, nil
		}
		return m, savePastedImage(m.workspaceRoot, msg.data)
	case clipboardTextMsg:
		if msg.err != nil {
			m.status = "Clipboard has no supported text or image"
			return m, nil
		}
		m.composer.editor.InsertString(msg.text)
		m.styleEditor()
		m.sizeEditor()
		m.status = "Pasted clipboard text"
		return m, nil
	case pastedImageSavedMsg:
		if msg.err != nil {
			m.lastError = msg.err.Error()
			m.status = "Could not attach clipboard image"
			return m, nil
		}
		m.pastedImages = append(m.pastedImages, msg.path)
		m.status = fmt.Sprintf("Image attached · %d · enter a message to send", len(m.pastedImages))
		m.resize()
		return m, nil
	case tea.BackgroundColorMsg:
		m.systemDark = msg.IsDark()
		m.applyThemePreference()
		m.styleEditor()
		if m.overlay.selecting {
			delegate := m.modelDelegate()
			if m.overlay.selectionKind == "model-menu" {
				delegate.ShowDescription = false
				delegate.SetHeight(1)
			}
			m.overlay.selector.SetDelegate(delegate)
			m.styleSelector()
		}
		if m.approvalForm != nil {
			m.approvalForm.WithTheme(m.formTheme())
		}
		m.refreshConversation()
		return m, nil
	case tea.MouseWheelMsg:
		if m.overlay.selecting || m.overlay.panelOpen || m.loginInProgress() {
			top := m.surfaceBodyTop()
			if msg.Y < top || msg.Y >= top+m.surfaceBodyHeight() {
				return m, nil
			}
			if m.overlay.selecting {
				switch msg.Button {
				case tea.MouseWheelUp:
					m.overlay.selector.CursorUp()
				case tea.MouseWheelDown:
					m.overlay.selector.CursorDown()
				}
				return m, nil
			}
			if m.approvalForm != nil {
				return m, nil
			}
			var cmd tea.Cmd
			m.overlay.panel, cmd = m.overlay.panel.Update(msg)
			return m, cmd
		}
		top := m.historyTop()
		if m.login == nil && !m.overlay.selecting && msg.Y >= top && msg.Y < top+m.conversation.Height() {
			var cmd tea.Cmd
			m.conversation.Model, cmd = m.conversation.Update(msg)
			m.trackReadingPosition()
			return m, cmd
		}
		return m, nil
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.approval != nil && !m.approvalChoicesFit() {
			m.approvalSelection = 0
		}
		m.resize()
		if m.overlay.panelOpen && m.approvalForm != nil {
			_, cmd := m.approvalForm.Update(tea.WindowSizeMsg{Width: m.contentWidth(), Height: m.surfaceBodyHeight()})
			return m, cmd
		}
		return m, nil
	case tea.KeyPressMsg:
		if (msg.String() == "super+v" || msg.String() == "meta+v" || msg.String() == "ctrl+shift+v") && m.login == nil && !m.overlay.selecting && !m.overlay.panelOpen && m.question == nil && m.approvalForm == nil {
			return m, m.readClipboardPaste()
		}
		keys := m.keyBindings()
		if m.login != nil && m.loginPrompt != nil {
			return m.updateLoginPrompt(message, msg)
		}
		if m.login != nil {
			if keyMatches(msg, keys.cancel) || keyMatches(msg, keys.quit) {
				m.login.cancel()
				m.status = "Cancelling login…"
				return m, nil
			}
			var cmd tea.Cmd
			m.overlay.panel, cmd = m.overlay.panel.Update(msg)
			return m, cmd
		}
		if nextModel, cmd, handled := m.updateApprovalKey(msg); handled {
			return nextModel, cmd
		}
		if nextModel, cmd, handled := m.updateQuestionKey(msg); handled {
			return nextModel, cmd
		}
		if m.overlay.selecting {
			if m.overlay.selectionKind == "theme" {
				switch msg.String() {
				case "left", "up":
					if m.overlay.selector.Index() == 0 {
						m.overlay.selector.Select(len(m.overlay.selector.Items()) - 1)
					} else {
						m.overlay.selector.CursorUp()
					}
					return m, nil
				case "right", "down":
					m.overlay.selector.Select((m.overlay.selector.Index() + 1) % len(m.overlay.selector.Items()))
					return m, nil
				case "esc", "enter", "ctrl+c":
				default:
					return m, nil
				}
			}
			if m.overlay.selectionKind == "help" && m.overlay.selector.SettingFilter() {
				switch msg.String() {
				case "up":
					m.overlay.selector.CursorUp()
					return m, nil
				case "down":
					m.overlay.selector.CursorDown()
					return m, nil
				}
			}
			if m.overlay.selectionKind == "help" && m.overlay.selector.SettingFilter() && keyMatches(msg, keys.submit) {
				if m.overlay.selector.SelectedItem() == nil {
					return m, nil
				}
				return m.selectCurrent()
			}
			if m.overlay.selector.SettingFilter() && !keyMatches(msg, keys.quit) {
				cmd := m.overlay.updateFilter(message)
				return m, cmd
			}
			switch {
			case keyMatches(msg, keys.cancel):
				m.overlay.dismissSelector()
				m.resize()
				return m, m.composer.editor.Focus()
			case keyMatches(msg, keys.quit):
				return m, tea.Quit
			case keyMatches(msg, keys.submit):
				return m.selectCurrent()
			}
			var cmd tea.Cmd
			m.overlay.selector, cmd = m.overlay.selector.Update(message)
			return m, cmd
		}
		if m.overlay.panelOpen {
			if keyMatches(msg, keys.quit) {
				if m.approvalForm != nil {
					m.approvalForm = nil
					m.overlay.dismissPanel()
					m.formKind = ""
					m.resize()
					return m, m.composer.editor.Focus()
				}
				if m.run.stream != nil {
					m.overlay.dismissPanel()
					m.status = "Cancelling execution…"
					m.composer.editor.Focus()
					return m, m.run.cancelRun()
				}
				return m, tea.Quit
			}
			if keyMatches(msg, keys.cancel) {
				m.overlay.dismissPanel()
				m.approvalForm = nil
				m.formKind = ""
				m.resize()
				return m, m.composer.editor.Focus()
			}
			if m.approvalForm != nil {
				form := m.approvalForm
				_, cmd := form.Update(message)
				if form.State == huh.StateCompleted {
					return m.finishForm()
				}
				// Commit the highlighted choice directly on Enter. The selected
				// value is already updated by the select field as the user navigates.
				if (m.formKind == "thinking" || m.formKind == "activity-display") && keyMatches(msg, keys.submit) {
					if field := form.GetFocusedField(); field != nil {
						if value, ok := field.GetValue().(string); ok {
							return m.finishSelectSetting(value)
						}
					}
				}
				if m.formKind == "policy-select" && keyMatches(msg, keys.submit) {
					if field := form.GetFocusedField(); field != nil {
						if value, ok := field.GetValue().(string); ok {
							return m.finishPolicySelection(value)
						}
					}
				}
				if m.formKind == "policy-confirm" && keyMatches(msg, keys.submit) {
					if field := form.GetFocusedField(); field != nil {
						if confirmed, ok := field.GetValue().(bool); ok {
							return m.finishPolicyConfirmation(confirmed)
						}
					}
				}
				if form.State == huh.StateAborted {
					m.approvalForm = nil
					m.overlay.dismissPanel()
					m.formKind = ""
					m.resize()
					return m, m.composer.editor.Focus()
				}
				return m, cmd
			}
			if keyMatches(msg, keys.pageUp) {
				m.overlay.panel.PageUp()
				return m, nil
			}
			if keyMatches(msg, keys.pageDown) {
				m.overlay.panel.PageDown()
				return m, nil
			}
			var cmd tea.Cmd
			m.overlay.panel, cmd = m.overlay.panel.Update(message)
			return m, cmd
		}
		if keyMatches(msg, keys.submit) && strings.TrimSpace(m.composer.editor.Value()) == "/login" {
			m.completions = nil
		}
		if len(m.completions) > 0 {
			switch {
			case keyMatches(msg, keys.complete):
				m.acceptCompletion()
				return m, nil
			case keyMatches(msg, keys.submit):
				completion := m.completions[m.completionIndex]
				if completion.start == 0 && strings.HasPrefix(completion.replacement, "/") {
					m.acceptCompletion()
					// Keep processing Enter below so the selected slash command runs now.
				} else {
					m.acceptCompletion()
					return m, nil
				}
			case msg.String() == "up":
				m.completionIndex = (m.completionIndex + len(m.completions) - 1) % len(m.completions)
				return m, nil
			case msg.String() == "down":
				m.completionIndex = (m.completionIndex + 1) % len(m.completions)
				return m, nil
			case keyMatches(msg, keys.cancel):
				m.completions = nil
				return m, nil
			}
		}
		switch {
		case keyMatches(msg, keys.planMode):
			if m.run.stream != nil || m.approval != nil {
				m.status = "Resolve the active execution before changing modes"
				return m, nil
			}
			m.togglePlanMode()
			return m, nil
		case keyMatches(msg, keys.details):
			switch m.conversation.display {
			case "auto":
				m.inspectActivity()
				return m, nil
			case "hidden":
				for i := len(m.conversation.entries) - 1; i >= 0; i-- {
					entry := m.conversation.entries[i]
					if entry.kind == conversationTool {
						m.openPanel(toolActivity(entry.state, entry.toolName), toolBody(entry, m.contentWidth(), true))
						break
					}
				}
				return m, nil
			}
			m.toolDetailsExpanded = !m.toolDetailsExpanded
			m.refreshConversation()
			return m, nil
		case keyMatches(msg, keys.pageUp):
			m.conversation.PageUp()
			m.trackReadingPosition()
			return m, nil
		case keyMatches(msg, keys.pageDown):
			m.conversation.PageDown()
			m.trackReadingPosition()
			return m, nil
		case keyMatches(msg, keys.top):
			m.conversation.GotoTop()
			m.trackReadingPosition()
			return m, nil
		case keyMatches(msg, keys.bottom):
			m.conversation.GotoBottom()
			m.readThrough = 0
			return m, nil
		case keyMatches(msg, keys.historyPrevious) && (msg.Mod == tea.ModAlt || m.composer.shouldNavigateHistory(true)),
			keyMatches(msg, keys.historyNext) && m.composer.shouldNavigateHistory(false):
			m.composer.navigateHistory(keyMatches(msg, keys.historyPrevious))
			m.styleEditor()
			m.sizeEditor()
			return m, nil
		case keyMatches(msg, keys.cancel):
			if m.navigation.readOnly && m.navigation.pending() {
				m.navigation.stop()
				m.status = "Session navigation cancelled"
				return m, m.composer.editor.Focus()
			}
			if m.run.stream != nil {
				m.status = "Cancelling execution…"
				return m, m.run.cancelRun()
			}
			return m, nil
		case keyMatches(msg, keys.quit):
			if m.run.stream != nil {
				m.status = "Cancelling execution…"
				return m, m.run.cancelRun()
			}
			return m, tea.Quit
		case keyMatches(msg, keys.exit):
			if m.composer.editor.Value() == "" {
				if m.run.stream != nil {
					m.quitting = true
					m.status = "Cancelling execution…"
					return m, m.run.cancelRun()
				}
				return m, tea.Quit
			}
		case keyMatches(msg, keys.submit):
			if m.busy() {
				return m, nil
			}
			text := strings.TrimSpace(m.composer.editor.Value())
			if text == "" {
				return m, nil
			}
			if m.run.canceling && m.resumeAfterCancel != nil {
				m.status = "A message is already queued to resume this execution"
				return m, nil
			}
			m.composer.editor.Reset()
			m.styleEditor()
			m.sizeEditor()
			m.composer.remember(text)
			commandName, _, _ := strings.Cut(text, " ")
			if commandName == "/activity" {
				return m, m.activityCommand(text)
			}
			if strings.HasPrefix(text, "!") {
				command := strings.TrimSpace(strings.TrimPrefix(text, "!"))
				if command == "" {
					m.status = "Usage: !<shell command>"
					return m, m.composer.editor.Focus()
				}
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before running a shell command"
					return m, m.composer.editor.Focus()
				}
				shell, ok := m.service.(ShellExecutor)
				if !ok {
					m.status = "Shell commands are unavailable in this session"
					return m, m.composer.editor.Focus()
				}
				m.appendUser(text, "You")
				m.actionPending = true
				m.lastError = ""
				m.status = "Running shell command…"
				return m, func() tea.Msg {
					output, err := shell.RunShell(m.ctx, command)
					return shellResultMsg{command: command, output: output, err: err}
				}
			}
			if commandName == "/new" || commandName == "/clear" || commandName == "/fork" {
				cmd := m.changeSession(text, commandName)
				return m, cmd
			}
			if commandName == "/plan" {
				if text != "/plan" {
					m.status = "Use /plan to toggle planning mode"
					return m, nil
				}
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before changing modes"
					return m, nil
				}
				m.togglePlanMode()
				return m, nil
			}
			if commandName == "/mode" {
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before changing modes"
					return m, nil
				}
				fields := strings.Fields(text)
				if len(fields) == 1 {
					m.openModePicker()
					return m, nil
				}
				if len(fields) != 2 {
					m.status = "Use /mode [name]"
					return m, nil
				}
				if err := m.selectMode(fields[1]); err != nil {
					m.status = err.Error()
				}
				return m, nil
			}
			if profile, task, recognized, err := app.ParseAgentProfileCommand(text); recognized {
				if err != nil {
					m.status = err.Error()
					return m, nil
				}
				if m.run.stream != nil || m.approval != nil || m.actionPending || m.retryPrevious {
					m.status = "Resolve or retry the previous execution before invoking an agent profile"
					return m, nil
				}
				request := m.chatRequest(task)
				request.AgentProfile = profile.ID
				m.appendUser(task, "You")
				return m, m.start(request)
			}
			if commandName == "/login" {
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before signing in"
					return m, nil
				}
				if text != "/login" {
					m.status = "Use /login, then choose a provider"
					return m, nil
				}
				m.openLoginProviders()
				return m, nil
			}
			if commandName == "/resume" || commandName == "/sessions" || commandName == "/tree" {
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before browsing saved sessions"
					return m, nil
				}
				if text != commandName {
					m.status = "Use the command without arguments; then filter the session list"
					return m, nil
				}
				return m, m.openSessionPicker(commandName == "/tree")
			}
			if text == "/help" {
				items := make([]list.Item, 0, len(app.Commands))
				for _, c := range app.Commands {
					items = append(items, sessionActionChoice{key: c.Name, title: c.Usage, description: c.Description})
				}
				m.openSelector("Find a command", items, m.modelDelegate())
				m.overlay.selectionKind = "help"
				m.overlay.selector.SetFilterText("")
				m.overlay.selector.SetFilterState(list.Filtering)
				return m, nil
			}
			if commandName == "/messages" {
				m.openMessagePicker()
				return m, nil
			}
			if commandName == "/retry" {
				if m.run.stream != nil || m.approval != nil || m.previous == "" || !m.retryPrevious {
					m.status = "Retry requires a settled, retryable execution with no pending approval"
					return m, nil
				}
				return m, m.start(app.Request{ID: m.previous})
			}
			if commandName == "/compact" {
				if m.previous == "" && m.run.stream == nil {
					m.status = "No session yet"
					return m, nil
				}
				if m.run.stream != nil {
					m.status = "Compaction requires idle execution"
					return m, nil
				}
				commander, ok := m.service.(Commander)
				if !ok {
					m.status = "Compaction is unavailable in this session"
					return m, nil
				}
				m.actionPending = true
				m.lastError = ""
				m.status = "Checking context…"
				id, ctx := m.previous, m.ctx
				operationalContextTokens := m.footer.usage.OperationalContextTokens
				if operationalContextTokens <= 0 {
					operationalContextTokens = m.footer.usage.ContextTokens
				}
				browser, canReadUsage := m.service.(interface {
					ReadSession(context.Context, string, uint64) (SessionView, error)
				})
				return m, func() tea.Msg {
					if canReadUsage {
						view, err := browser.ReadSession(ctx, id, 0)
						usage := view.Usage
						if usage.OperationalContextTokens <= 0 {
							usage.OperationalContextTokens = operationalContextTokens
						}
						if err == nil && belowCompactionThreshold(usage) {
							return compactMsg{usage: usage, hasUsage: true}
						}
					}
					_, err := commander.Command(ctx, "/compact "+id)
					result := compactMsg{err: err}
					if err == nil && canReadUsage {
						if view, readErr := browser.ReadSession(ctx, id, 0); readErr == nil {
							result.usage = view.Usage
							if result.usage.OperationalContextTokens <= 0 {
								result.usage.OperationalContextTokens = operationalContextTokens
							}
							result.hasUsage = true
						}
					}
					return result
				}
			}
			if commandName == "/usage" || commandName == "/tasks" || commandName == "/agents" {
				if m.previous == "" && m.run.stream == nil {
					m.status = "No session yet"
					return m, nil
				}
				if commander, ok := m.service.(Commander); ok {
					m.actionPending = true
					id := m.previous
					var generation uint64
					if m.run.stream != nil {
						id = m.run.stream.RunID()
						generation = m.run.generation
					}
					return m, func() tea.Msg {
						v, e := commander.Command(m.ctx, commandName+" "+id)
						result := panelMsg{text: v, err: e, title: strings.TrimPrefix(commandName, "/"), runGeneration: generation}
						return result
					}
				}
			}

			if commandName == "/details" {
				if m.approval != nil {
					m.reviewApproval()
				} else if m.lastError != "" {
					m.openPanel("Error details", m.runDetails+"\n\n"+m.lastError)
				} else if m.runDetails != "" {
					m.openPanel("Run details", m.runDetails)
				} else {
					m.status = "No execution details yet"
				}
				return m, nil
			}
			if commandName == "/settings" && text == "/settings" || commandName == "/model" && text == "/model" || commandName == "/thinking" && text == "/thinking" || commandName == "/context" && text == "/context" {
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before changing settings"
					return m, nil
				}
				if commandName == "/settings" {
					return m, m.openSettingsPicker()
				}
				if commandName == "/model" {
					if _, ok := m.service.(SettingsManager); ok && m.modelName != "" {
						m.openSelector(m.modelTitle(), []list.Item{
							settingChoice{SettingItem{Key: "model", Label: "Change model", Value: m.modelName, Source: displayProvider(m.provider), Description: "Choose a provider and model"}},
							settingChoice{SettingItem{Key: "thinking", Label: "Change thinking", Value: m.reasoningLevel, Source: "Workspace", Description: "Reasoning level"}},
						}, m.modelDelegate())
						m.overlay.selectionKind = "model-settings"
						return m, nil
					}
					return m, m.openModelPicker()
				}
				manager, ok := m.service.(SettingsManager)
				if ok {
					for _, setting := range manager.Settings() {
						if setting.Key == commandName[1:] {
							return m, m.openSetting(setting)
						}
					}
				}
				return m, nil
			}
			if commandName == "/tools" || commandName == "/mcp" || commandName == "/extensions" || commandName == "/memory" || commandName == "/help" || commandName == "/context" || commandName == "/model" || commandName == "/thinking" {
				if m.run.stream != nil || m.approval != nil {
					m.status = "Resolve the active execution before changing settings"
					return m, nil
				}
				if commander, ok := m.service.(Commander); ok {
					m.actionPending = true
					return m, func() tea.Msg {
						v, e := commander.Command(m.ctx, text)
						return panelMsg{text: v, err: e, title: strings.TrimPrefix(commandName, "/")}
					}
				}
				return m, func() tea.Msg { return panelMsg{text: app.CommandHelp()} }
			}
			if strings.HasPrefix(text, "/") && commandName != "/approve" && commandName != "/deny" && commandName != "/steer" && commandName != "/image" {
				m.status = "Unknown command; use /help"
				return m, nil
			}
			if text == "/approve" || text == "/deny" {
				if m.approval == nil {
					m.status = "No approval is pending"
					return m, nil
				}
				return m, m.resolveApproval(text == "/approve")
			}
			if commandName == "/steer" && (m.run.stream == nil || len(strings.Fields(text)) < 2) {
				m.status = "Steering requires an active execution and a message"
				return m, nil
			}
			if strings.HasPrefix(text, "/image ") {
				path, prompt, ok := parseImageCommand(strings.TrimPrefix(text, "/image "))
				if !ok {
					m.status = "Usage: /image <workspace-path> <message>"
					return m, nil
				}
				shown := "🖼 " + path + "\n" + prompt
				if m.run.stream != nil {
					if m.run.canceling {
						return m, m.queueResumeAfterCancel(prompt, shown, []string{path})
					}
					imageService, supported := m.service.(ImageFollowUp)
					if !supported {
						m.status = "Image follow-up is unavailable"
						return m, nil
					}
					return m, m.run.control(shown, func(id string) error {
						return imageService.FollowUpWithImages(id, prompt, []string{path})
					})
				}
				if m.approval != nil {
					m.status = "Resolve the pending operation with /approve or /deny first"
					return m, nil
				}
				request := m.chatRequest(prompt)
				request.ImagePaths = []string{path}
				m.appendUser(shown, "You")
				return m, m.start(request)
			}
			if strings.HasPrefix(text, "/steer ") && m.run.stream != nil {
				return m, m.run.control("", func(id string) error {
					return m.service.Steer(id, strings.TrimPrefix(text, "/steer "))
				})
			}
			if m.run.stream != nil {
				if m.run.canceling {
					paths := append([]string(nil), m.pastedImages...)
					m.pastedImages = nil
					shown := text
					if len(paths) > 0 {
						shown = fmt.Sprintf("🖼 ×%d\n%s", len(paths), text)
					}
					return m, m.queueResumeAfterCancel(text, shown, paths)
				}
				if len(m.pastedImages) > 0 {
					imageService, supported := m.service.(ImageFollowUp)
					if !supported {
						m.status = "Image follow-up is unavailable"
						return m, nil
					}
					paths := append([]string(nil), m.pastedImages...)
					m.activeImagePaths = append(m.activeImagePaths, paths...)
					m.pastedImages = nil
					shown := fmt.Sprintf("🖼 ×%d\n%s", len(paths), text)
					return m, m.run.control(shown, func(id string) error {
						return imageService.FollowUpWithImages(id, text, paths)
					})
				}
				return m, m.run.control(text, func(id string) error { return m.service.FollowUp(id, text) })
			}
			if m.approval != nil {
				m.status = "Resolve the pending operation with /approve or /deny first"
				return m, nil
			}
			request := m.chatRequest(text)
			request.ImagePaths = append([]string(nil), m.pastedImages...)
			m.activeImagePaths = append(m.activeImagePaths, m.pastedImages...)
			m.pastedImages = nil
			shown := text
			if len(request.ImagePaths) > 0 {
				shown = fmt.Sprintf("🖼 ×%d\n%s", len(request.ImagePaths), text)
			}
			m.appendUser(shown, "You")
			return m, m.start(request)
		}
	}
	if m.overlay.panelOpen && m.approvalForm != nil {
		_, cmd := m.approvalForm.Update(message)
		if m.approvalForm.State == huh.StateCompleted {
			return m.finishForm()
		}
		return m, cmd
	}
	var command tea.Cmd
	m.composer.editor, command = m.composer.editor.Update(message)
	m.styleEditor()
	m.sizeEditor()
	completionCommand := m.refreshCompletions()
	return m, tea.Batch(command, completionCommand)
}

func (m *model) acceptCompletion() {
	m.completionGeneration++
	if len(m.completions) == 0 {
		return
	}
	completion := m.completions[m.completionIndex]
	applyCompletion(&m.composer.editor, completion)
	m.completions = nil
	m.completionIndex = 0
	m.sizeEditor()
}

func (m *model) togglePlanMode() {
	if m.runtimeMode == app.RuntimeModePlan {
		m.runtimeMode = app.RuntimeModeDefault
	} else {
		m.runtimeMode = app.RuntimeModePlan
	}
	m.status = "Ready"
	m.resize()
}

func (m *model) selectMode(id string) error {
	mode, err := app.ResolveRuntimeMode(id)
	if err != nil {
		return err
	}
	m.runtimeMode = mode.ID
	m.status = "Ready"
	m.resize()
	return nil
}

func (m *model) openModePicker() {
	items := make([]list.Item, 0, len(app.AvailableRuntimeModes()))
	for _, mode := range app.AvailableRuntimeModes() {
		items = append(items, modeChoice{mode: mode})
	}
	m.openSelector("Runtime mode", items, m.modelDelegate())
	m.overlay.selectionKind = "agent-mode"
}

func (m *model) openSettingsPicker() tea.Cmd {
	manager, ok := m.service.(SettingsManager)
	if !ok {
		m.status = "Settings controls are unavailable in this chat"
		return nil
	}
	m.actionPending = true
	m.status = "Loading workspace settings…"
	return func() tea.Msg { return settingsMsg{values: manager.Settings()} }
}

func (m *model) openWebSearchMenu(setting SettingItem) {
	items := []list.Item{
		settingChoice{SettingItem: SettingItem{Key: "search.provider", Label: "Provider", Value: setting.Value, DisplayValue: webSearchSelectionLabel(setting.Value), Source: setting.Source, Scope: setting.Scope, Description: "Automatic, hosted search, Brave Search, or disabled"}},
		sessionActionChoice{key: "options", title: "Options", description: "Choose a search provider and edit its configuration defaults"},
	}
	if manager, ok := m.service.(WebSearchSettingsManager); ok && setting.Value != "" && setting.Value != "disabled" {
		for _, provider := range manager.WebSearchProviders() {
			if provider.ID == setting.Value && len(provider.AuthOptions) > 0 {
				items = append(items, webSearchProviderAction{provider: provider, key: "authentication", title: "Credentials", detail: "Manage sign-in methods"})
			}
		}
		for _, opt := range manager.WebSearchSettings(setting.Value) {
			items = append(items, webSearchOptionChoice{settingChoice{opt}})
		}
	}
	m.openSelector("Web search · "+webSearchSelectionLabel(setting.Value), items, m.modelDelegate())
	m.overlay.selectionKind = "web-search"
}

func webSearchSelectionLabel(selection string) string {
	switch selection {
	case "":
		return "Automatic"
	case "native":
		return "Hosted search for active model provider"
	case "brave":
		return "Brave Search"
	case "disabled":
		return "Disabled"
	default:
		return selection
	}
}

func (m *model) openWebSearchOptionsMenu() {
	manager, ok := m.service.(WebSearchSettingsManager)
	if !ok {
		m.status = "Web search configuration is unavailable in this chat"
		return
	}
	providers := manager.WebSearchProviders()
	items := make([]list.Item, 0, len(providers))
	for _, provider := range providers {
		items = append(items, webSearchProviderChoice{WebSearchProviderOption: provider})
	}
	if len(items) == 0 {
		m.status = "No web search providers expose configuration options"
		return
	}
	m.openSelector("Web search · Options", items, m.modelDelegate())
	m.overlay.selectionKind = "web-search-options"
}

func (m *model) openWebSearchProviderOptions(provider WebSearchProviderOption) {
	if _, ok := m.service.(WebSearchSettingsManager); !ok {
		m.status = "Web search configuration is unavailable in this chat"
		return
	}
	items := make([]list.Item, 0, 2)
	if len(provider.AuthOptions) > 0 {
		items = append(items, webSearchProviderAction{provider: provider, key: "authentication", title: "Authentication", detail: "Sign in or configure the API key for this search provider"})
	}
	items = append(items, webSearchProviderAction{provider: provider, key: "config", title: "Config options", detail: "Set default search controls for this provider"})
	m.openSelector("Web search · Options · "+provider.Name, items, m.modelDelegate())
	m.overlay.selectionKind = "web-search-provider"
}

func (m *model) openWebSearchConfigOptions(provider WebSearchProviderOption) {
	manager, ok := m.service.(WebSearchSettingsManager)
	if !ok {
		m.status = "Web search configuration is unavailable in this chat"
		return
	}
	settings := manager.WebSearchSettings(provider.ID)
	items := make([]list.Item, 0, len(settings))
	for _, setting := range settings {
		items = append(items, webSearchOptionChoice{settingChoice: settingChoice{SettingItem: setting}})
	}
	m.openSelector("Web search · Config options · "+provider.Name, items, m.modelDelegate())
	m.overlay.selectionKind = "web-search-config-options"
}

func (m *model) openWebSearchAuthOptions(provider WebSearchProviderOption) {
	manager, ok := m.service.(WebSearchSettingsManager)
	if !ok {
		m.status = "Web search authentication is unavailable in this chat"
		return
	}
	options := manager.WebSearchAuthOptions(provider.ID)
	items := make([]list.Item, 0, len(options))
	for _, option := range options {
		items = append(items, webSearchAuthChoice{WebSearchAuthOption: option})
	}
	if len(items) == 0 {
		m.status = "No authentication options are available for this search provider"
		return
	}
	m.openSelector("Web search · Authentication · "+provider.Name, items, m.modelDelegate())
	m.overlay.selectionKind = "web-search-auth-options"
}

func (m *model) openMessagePicker() {
	items := make([]list.Item, 0)
	for index, entry := range m.conversation.entries {
		if entry.kind == conversationUser {
			items = append(items, messageChoice{index: index, entry: entry})
		}
	}
	if len(items) == 0 {
		m.status = "No user messages are available in this conversation"
		return
	}
	m.openSelector("Find a user message", items, m.modelDelegate())
	m.overlay.selectionKind = "user-messages"
}

func (m *model) openForm(title string, form *huh.Form, kind, keyName, value string) tea.Cmd {
	m.overlay.showPanel(title, viewport.New())
	m.approvalForm = form.WithShowHelp(false).WithTheme(m.formTheme())
	m.formKind, m.formKey, m.formValue = kind, keyName, value
	m.composer.editor.Blur()
	m.resize()
	return m.approvalForm.Init()
}

func (m *model) openSetting(setting SettingItem) tea.Cmd {
	if strings.HasPrefix(setting.Key, "context.remove:") {
		return m.applySetting("context.remove", strings.TrimPrefix(setting.Key, "context.remove:"))
	}
	if setting.Key == "web-search" {
		m.openWebSearchMenu(setting)
		return nil
	}
	if strings.HasPrefix(setting.Key, "search.options.") {
		return m.openWebSearchOption(setting)
	}
	switch setting.Key {
	case "ui.activity":
		return m.openActivitySetting()
	case "provider", "model":
		return m.openModelPicker()
	case "search.provider":
		options := []huh.Option[string]{
			huh.NewOption("Automatic · use hosted search when available", ""),
			huh.NewOption("Hosted search for the active model provider", "native"),
			huh.NewOption("Brave Search · requires an API key", "brave"),
			huh.NewOption("Disabled", "disabled"),
		}
		form := huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Key("value").Title("Web search provider").Description("Automatic follows the selected model provider when hosted search is available.").Options(options...).Value(&setting.Value)))
		return m.openForm("Web search provider", form, "search-provider", setting.Key, setting.Value)
	case "thinking":
		options := []huh.Option[string]{
			huh.NewOption("Off", "off"), huh.NewOption("Minimal", "minimal"), huh.NewOption("Low", "low"),
			huh.NewOption("Medium", "medium"), huh.NewOption("High", "high"), huh.NewOption("Extra high", "xhigh"), huh.NewOption("Maximum", "max"),
		}
		form := huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Key("value").Title("Reasoning level").Description("Some models do not support every level.").Options(options...).Value(&setting.Value)))
		return m.openForm("Thinking settings", form, "thinking", setting.Key, setting.Value)
	case "ui.theme":
		options := []themeChoice{
			{value: "system", name: "System", description: "Follow the terminal background", current: setting.Value == "system"},
			{value: "midnight", name: "Midnight", description: "Lavender and periwinkle", current: setting.Value == "midnight"},
			{value: "ocean", name: "Ocean", description: "Turquoise and blue", current: setting.Value == "ocean"},
			{value: "forest", name: "Forest", description: "Sage and moss", current: setting.Value == "forest"},
			{value: "sunset", name: "Sunset", description: "Peach and rose", current: setting.Value == "sunset"},
			{value: "mono", name: "Mono", description: "Grayscale palette", current: setting.Value == "mono"},
			{value: "dark", name: "Dark", description: "Mist blue and sand · dark terminal", current: setting.Value == "dark"},
			{value: "light", name: "Light", description: "Mist blue and sand · light terminal", current: setting.Value == "light"},
		}
		items := make([]list.Item, 0, len(options))
		for _, option := range options {
			items = append(items, option)
		}
		m.openSelector("Interface theme", items, m.modelDelegate())
		for i, option := range options {
			if option.current {
				m.overlay.selector.Select(i)
				break
			}
		}
		m.overlay.selectionKind = "theme"
		return nil
	case "policy":
		options := []huh.Option[string]{
			huh.NewOption("Read only · block workspace writes", "read-only"),
			huh.NewOption("Ask · request approval for effects", "ask"),
			huh.NewOption("Trusted · allow effects without per-operation approval", "trusted"),
		}
		form := huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Key("value").Title("Policy · " + setting.Value).Description("Choose when workspace effects require approval.").Options(options...).Value(&setting.Value)))
		return m.openForm("Policy settings", form, "policy-select", setting.Key, setting.Value)
	case "context":
		items := []list.Item{sessionActionChoice{key: "context-add", title: "Attach context", description: "Add a workspace file"}, sessionActionChoice{key: "memory", title: "Inspect memory", description: "Session memory and persistence"}}
		for _, file := range m.attachments {
			items = append(items, inspectionChoice{"Workspace   " + file.Path, formatBytes(file.Bytes), fmt.Sprintf("%s · %s · %s", file.Path, file.Kind, formatBytes(file.Bytes))})
		}
		m.openSelector("Attached context", items, m.modelDelegate())
		m.overlay.selectionKind = "context-actions"
		return nil
	default:
		return nil
	}
}

func (m *model) openWebSearchOption(setting SettingItem) tea.Cmd {
	if setting.InputKind == "select" {
		options := make([]huh.Option[string], 0, len(setting.Choices))
		for _, value := range setting.Choices {
			label := value
			if value == "" {
				label = "Provider default"
			}
			options = append(options, huh.NewOption(label, value))
		}
		form := huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Key("value").Title(setting.Label).Description(setting.Description).Options(options...).Value(&setting.Value)))
		return m.openForm("Web search · "+setting.Label, form, "search-option", setting.Key, setting.Value)
	}
	input := huh.NewInput().Key("value").Title(setting.Label).Description(setting.Description).Value(&setting.Value)
	switch {
	case strings.HasSuffix(setting.Key, ".max_results"):
		input = input.Placeholder("0 for provider default; 1–20 to limit")
	case strings.HasSuffix(setting.Key, ".country"):
		input = input.Placeholder("BR")
	case strings.HasSuffix(setting.Key, ".language"):
		input = input.Placeholder("en")
	case strings.HasSuffix(setting.Key, ".allowed_domains"), strings.HasSuffix(setting.Key, ".excluded_domains"):
		input = input.Placeholder("example.com, docs.example.com")
	}
	form := huh.NewForm(huh.NewGroup(input))
	return m.openForm("Web search · "+setting.Label, form, "search-option", setting.Key, setting.Value)
}

func (m model) modelTitle() string {
	return strings.TrimSpace("Models   " + displayProvider(m.provider) + "  " + m.modelName + "  " + m.reasoningLevel)
}
func (m *model) openModelPicker() tea.Cmd {
	providers, ok := m.service.(ProviderModelChooser)
	if ok {
		m.actionPending = true
		m.status = "Loading available models…"
		m.composer.editor.Blur()
		return func() tea.Msg {
			type catalogResult struct {
				index  int
				values []ModelOption
				err    error
			}
			configured, err := providers.ModelProviders(m.ctx)
			if err != nil {
				return modelCatalogMsg{err: err}
			}
			if len(configured) == 0 {
				return modelCatalogMsg{err: errors.New("no authenticated providers · use /login to connect a provider")}
			}
			results := make(chan catalogResult, len(configured))
			for index, provider := range configured {
				go func(index int, id string) {
					values, err := providers.ModelCatalog(m.ctx, id)
					results <- catalogResult{index: index, values: values, err: err}
				}(index, provider.ID)
			}
			catalogs := make([]catalogResult, len(configured))
			var firstErr error
			for range configured {
				result := <-results
				catalogs[result.index] = result
			}
			var values []ModelOption
			for _, result := range catalogs {
				if result.err != nil {
					if firstErr == nil {
						firstErr = result.err
					}
					continue
				}
				values = append(values, result.values...)
			}
			if len(values) == 0 {
				return modelCatalogMsg{err: firstErr}
			}
			return modelCatalogMsg{values: values}
		}
	}
	chooser, ok := m.service.(ModelChooser)
	if !ok {
		m.status = "Model selection is unavailable in this chat"
		return nil
	}
	m.actionPending = true
	m.status = "Loading the current provider's model catalog…"
	return func() tea.Msg { values, err := chooser.ModelChoices(m.ctx); return choicesMsg{values, err} }
}

func (m *model) openPolicyConfirmation(value string) tea.Cmd {
	confirm := true
	form := huh.NewForm(huh.NewGroup(
		huh.NewConfirm().Key("confirm").Value(&confirm).Title("Apply workspace policy: " + value + "?").Description("The new policy controls tool effects in future executions.").Affirmative("Apply policy").Negative("Cancel"),
	))
	return m.openForm("Confirm policy change", form, "policy-confirm", "policy", value)
}

func (m *model) openContextInput() tea.Cmd {
	form := huh.NewForm(huh.NewGroup(
		huh.NewInput().Key("path").Title("Workspace file to attach").Description("Use a path relative to the workspace. The file is validated before use."),
	))
	return m.openForm("Attach context", form, "context-add", "context.add", "")
}

func (m model) finishForm() (tea.Model, tea.Cmd) {
	form, kind, keyName, value := m.approvalForm, m.formKind, m.formKey, m.formValue
	m.approvalForm = nil
	m.overlay.dismissPanel()
	m.formKind, m.formKey, m.formValue = "", "", ""
	m.resize()
	switch kind {
	case "login-secret":
		prompt := m.loginPrompt
		m.loginPrompt = nil
		if prompt == nil || prompt.Response == nil {
			return m, m.composer.editor.Focus()
		}
		secret := form.GetString("value")
		m.status = "Saving credential in the configured secret store…"
		return m, func() tea.Msg {
			select {
			case prompt.Response <- secret:
			case <-m.ctx.Done():
			}
			return nil
		}
	case "approval":
		decision := form.GetString("decision")
		if decision == "allow" || decision == "deny" {
			return m, m.resolveApproval(decision == "allow")
		}
	case "thinking", "activity-display":
		return m, m.applySetting(keyName, form.GetString("value"))
	case "policy-select":
		selected := form.GetString("value")
		if selected == value {
			m.status = "Policy is unchanged"
			return m, m.composer.editor.Focus()
		}
		return m, m.openPolicyConfirmation(selected)
	case "policy-confirm":
		if form.GetBool("confirm") {
			return m, m.applySetting(keyName, value)
		}
	case "context-add":
		return m, m.applySetting("context.add", form.GetString("path"))
	case "search-provider":
		return m, m.applySetting(keyName, form.GetString("value"))
	case "search-option":
		return m, m.applySetting(keyName, form.GetString("value"))
	case "branch-confirm":
		if form.GetBool("confirm") && m.navigation.selected != nil {
			return m, m.branch(*m.navigation.selected, m.navigation.checkpoint)
		}
	}
	return m, m.composer.editor.Focus()
}

func (m model) finishSelectSetting(value string) (tea.Model, tea.Cmd) {
	keyName := m.formKey
	m.approvalForm = nil
	m.overlay.dismissPanel()
	m.formKind, m.formKey, m.formValue = "", "", ""
	m.resize()
	cmd := m.applySetting(keyName, value)
	return m, cmd
}

func (m model) finishPolicySelection(value string) (tea.Model, tea.Cmd) {
	current := m.formValue
	m.approvalForm = nil
	m.overlay.dismissPanel()
	m.formKind, m.formKey, m.formValue = "", "", ""
	m.resize()
	if value == current {
		m.status = "Policy is unchanged"
		return m, m.composer.editor.Focus()
	}
	return m, m.openPolicyConfirmation(value)
}

func (m model) finishPolicyConfirmation(confirmed bool) (tea.Model, tea.Cmd) {
	keyName, value := m.formKey, m.formValue
	m.approvalForm = nil
	m.overlay.dismissPanel()
	m.formKind, m.formKey, m.formValue = "", "", ""
	m.resize()
	if confirmed {
		return m, m.applySetting(keyName, value)
	}
	return m, m.composer.editor.Focus()
}

func (m *model) applySetting(keyName, value string) tea.Cmd {
	manager, ok := m.service.(SettingsManager)
	if !ok {
		m.status = "Settings controls are unavailable in this chat"
		return nil
	}
	m.actionPending = true
	m.status = "Applying " + keyName + " setting…"
	return func() tea.Msg {
		message, err := manager.SetSetting(m.ctx, keyName, value)
		return settingResultMsg{key: keyName, value: value, message: message, err: err}
	}
}

func (m model) selectCurrent() (tea.Model, tea.Cmd) {
	item := m.overlay.selector.SelectedItem()
	kind := m.overlay.selectionKind
	m.overlay.selecting = false
	m.overlay.selectionKind = ""
	m.resize()
	if cmd, handled := m.selectSession(item, kind); handled {
		return m, cmd
	}
	switch selected := item.(type) {
	case inspectionChoice:
		m.openPanel(selected.Title(), selected.body)
		return m, nil
	case loginChoice:
		return m, m.beginLogin(selected)
	case choice:
		m.composer.editor.Focus()
		if commander, ok := m.service.(Commander); ok {
			m.actionPending = true
			m.composer.editor.Blur()
			return m, func() tea.Msg {
				_, err := commander.Command(m.ctx, "/model "+string(selected))
				return modelSelectionMsg{err: err}
			}
		}
	case modeChoice:
		if kind == "agent-mode" {
			m.composer.editor.Focus()
			if err := m.selectMode(selected.mode.ID); err != nil {
				m.status = err.Error()
			}
			return m, nil
		}
	case providerChoice:
		if providers, ok := m.service.(ProviderModelChooser); ok {
			m.selectedProvider = selected.ID
			m.actionPending = true
			m.composer.editor.Blur()
			return m, func() tea.Msg {
				values, err := providers.ModelCatalog(m.ctx, selected.ID)
				return modelCatalogMsg{provider: selected.ID, values: values, err: err}
			}
		}
	case webSearchProviderChoice:
		if kind == "web-search-options" {
			m.openWebSearchProviderOptions(selected.WebSearchProviderOption)
			return m, nil
		}
	case webSearchProviderAction:
		if kind == "web-search-provider" || kind == "web-search" {
			switch selected.key {
			case "authentication":
				m.openWebSearchAuthOptions(selected.provider)
			case "config":
				m.openWebSearchConfigOptions(selected.provider)
			}
			return m, nil
		}
	case webSearchAuthChoice:
		if kind == "web-search-auth-options" {
			return m, m.beginWebSearchLogin(selected.WebSearchAuthOption)
		}
	case modelChoice:
		if commander, ok := m.service.(Commander); ok {
			m.actionPending = true
			m.composer.editor.Blur()
			command := "/model " + selected.Provider + " " + selected.ID
			return m, func() tea.Msg {
				_, err := commander.Command(m.ctx, command)
				return modelSelectionMsg{err: err}
			}
		}
	case sessionActionChoice:
		if kind == "help" {
			m.composer.editor.SetValue(selected.key)
			m.composer.editor.CursorEnd()
			return m, m.composer.editor.Focus()
		}
		if kind == "context-actions" {
			if selected.key == "memory" {
				cmd := m.inspectCommand("/memory")
				return m, cmd
			}
			if selected.key == "context-add" {
				return m, m.openContextInput()
			}
			if strings.HasPrefix(selected.key, "context-remove:") {
				return m, m.applySetting("context.remove", strings.TrimPrefix(selected.key, "context-remove:"))
			}
		}
		if kind == "web-search" && selected.key == "options" {
			m.openWebSearchOptionsMenu()
			return m, nil
		}
	case messageChoice:
		m.jumpToEntry(selected.index)
		return m, m.composer.editor.Focus()
	case activityGroupChoice:
		m.openActivityGroup(selected.block)
		return m, nil
	case settingChoice:
		if strings.HasPrefix(selected.Key, "context.remove:") {
			return m, m.applySetting("context.remove", strings.TrimPrefix(selected.Key, "context.remove:"))
		}
		return m, m.openSetting(selected.SettingItem)
	case webSearchOptionChoice:
		return m, m.openSetting(selected.SettingItem)
	case themeChoice:
		return m, m.applySetting("ui.theme", selected.value)
	}
	m.composer.editor.Focus()
	return m, nil
}

func (m *model) jumpToEntry(index int) {
	if index < 0 || index >= len(m.conversation.entries) {
		return
	}
	offset := 0
	width := max(1, m.conversationWidth())
	for block := range m.conversation.blocks {
		if block.start >= index {
			break
		}
		rendered := m.renderConversationBlock(block)
		if rendered == "" {
			continue
		}
		wrapped := ansi.Hardwrap(rendered, width, true)
		offset += strings.Count(wrapped, "\n") + 1
	}
	m.conversation.SetYOffset(offset)
	m.trackReadingPosition()
}

func (m *model) reviewApproval() {
	view := m.approval
	var args any
	arguments := string(view.Arguments)
	if json.Unmarshal(view.Arguments, &args) == nil {
		if pretty, err := json.MarshalIndent(args, "", "  "); err == nil {
			arguments = string(pretty)
		}
	}
	changes := safeText(contextualDiff(view))
	if changes == "" {
		changes = "No preview available. Review the arguments below."
	} else if view.Tool == "write_file" {
		t := m.theme()
		lines := strings.Split(changes, "\n")
		for i, line := range lines {
			switch {
			case strings.HasPrefix(line, "+"):
				lines[i] = t.added.Render(line)
			case strings.HasPrefix(line, "-"):
				lines[i] = t.removed.Render(line)
			}
		}
		changes = strings.Join(lines, "\n")
	}
	header := fmt.Sprintf("Tool: %s\nPath: %s\n\nProposed changes\n", view.Tool, view.Path)
	details := fmt.Sprintf("\n\nArguments\n%s\n\nAgent: %s\nTask: %s\nApproval: %s", arguments, view.Agent, view.TaskID, view.ID)
	m.openPanel("Review operation", "")
	m.overlay.panel.SetContent(safeText(header) + changes + safeText(details))
}

func (m *model) openApproval() tea.Cmd {
	m.approvalSelection = 0
	m.approvalForm = nil
	m.formKind = ""
	m.overlay.dismissPanel()
	m.resize()
	if !m.overlay.selecting {
		return m.composer.editor.Focus()
	}
	return nil
}

// Reserve the title, path, three choices and two footer lines before
// fitting the editor. A compact decision temporarily owns the whole screen.
func (m model) compactApproval() bool {
	return m.approval != nil && !m.overlay.panelOpen && !m.overlay.selecting && !m.loginInProgress() &&
		m.height-m.historyTop() < 7+m.composer.editor.Height()+2*m.surfacePadding()
}

func (m model) approvalChoicesFit() bool {
	return m.height >= 4 && m.contentWidth() >= 16
}

func (m model) updateApprovalKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if m.approval == nil || m.overlay.panelOpen || m.overlay.selecting {
		return m, nil, false
	}
	keys := m.keyBindings()
	if !m.approvalChoicesFit() && !keyMatches(msg, keys.submit) {
		return m, nil, !keyMatches(msg, keys.quit)
	}
	switch msg.String() {
	case "up", "left":
		m.approvalSelection = max(0, m.approvalSelection-1)
		return m, nil, true
	case "down", "right":
		m.approvalSelection = min(2, m.approvalSelection+1)
		return m, nil, true
	}
	compact := m.compactApproval()
	if !compact && m.approvalSelection == 0 && strings.HasPrefix(strings.TrimSpace(m.composer.editor.Value()), "/") {
		return m, nil, false
	}
	if keyMatches(msg, keys.submit) {
		if m.approvalSelection == 0 || !m.approvalChoicesFit() {
			m.approvalSelection = 0
			m.reviewApproval()
			return m, nil, true
		}
		cmd := m.resolveApproval(m.approvalSelection == 1)
		return m, cmd, true
	}
	if !compact {
		m.approvalSelection = 0
		return m, nil, false
	}
	return m, nil, !keyMatches(msg, keys.quit)
}

func (m model) approvalView() string {
	if m.approval == nil {
		return ""
	}
	t := m.theme()
	rows := []string{
		t.warning.Bold(true).Render("Approval required · " + activityPreview(m.approval.Tool)),
	}
	if m.approval.Path != "" && m.height >= 5 {
		path := strings.ReplaceAll(safeText(m.approval.Path), "\n", " ")
		if cut := ansi.StringWidth(path) + len("Path: ") - m.contentWidth(); cut > 0 {
			path = ansi.TruncateLeft(path, cut+1, "…")
		}
		rows = append(rows, t.muted.Render("Path: "+path))
	}
	if !m.approvalChoicesFit() {
		return t.warning.Render("Enter review")
	}
	choices := []string{"Review operation", "Allow once", "Deny operation"}
	for i, choice := range choices {
		marker, style := "  ", t.text
		if i == m.approvalSelection {
			marker, style = "› ", t.accent.Bold(true)
		}
		rows = append(rows, style.Render(marker+choice))
	}
	return strings.Join(rows, "\n")
}

func (m *model) resolveApproval(allow bool) tea.Cmd {
	if m.approval == nil {
		return nil
	}
	request := m.resume
	if allow {
		request.Approve = m.approval.ID
	} else {
		request.Deny = m.approval.ID
	}
	m.approval = nil
	m.approvalForm = nil
	m.overlay.dismissPanel()
	m.formKind = ""
	if allow {
		m.status = "Approval accepted · resuming operation"
	} else {
		m.status = "Approval denied · recording decision"
	}
	return tea.Batch(m.composer.editor.Focus(), m.start(request))
}

func (m model) chatRequest(text string) app.Request {
	request := app.Request{Prompt: text, ContinueFrom: m.previous, RuntimeMode: m.runtimeMode}
	if m.retryPrevious && m.previous != "" {
		request.ID = m.previous
		request.ContinueFrom = ""
	}
	return request
}

func parseImageCommand(value string) (path, prompt string, ok bool) {
	value = strings.TrimSpace(value)
	path, prompt, ok = strings.Cut(value, " ")
	path, prompt = strings.TrimSpace(path), strings.TrimSpace(prompt)
	return path, prompt, ok && path != "" && prompt != ""
}
