package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func newModel(ctx context.Context, service Executor, initial execution.Request, noMotion bool) model {
	keys := defaultChatKeyMap()
	editor := textarea.New()
	editor.Placeholder = "Ask Opera to do anything"
	editor.Prompt = "› "
	editor.ShowLineNumbers = false
	editor.KeyMap.InsertNewline = keys.newline
	editor.Focus()
	cwd, _ := os.Getwd()
	m := model{ctx: ctx, service: service, composer: composerModel{editor: editor}, conversation: newConversationModel(), spinner: spinner.New(spinner.WithSpinner(spinner.Line)), keys: keys, workspace: filepath.Base(cwd), workspaceRoot: cwd, noMotion: noMotion, dark: true, systemDark: true, themeMode: "system", status: "Ready", resume: initial, runtimeMode: execution.RuntimeModeDefault, width: 80, height: 24}
	m.homeDir, _ = os.UserHomeDir()
	if initial.ID != "" || initial.Prompt != "" {
		m.run.prepare(ctx)
	}
	if initial.RuntimeMode != "" {
		m.runtimeMode = initial.RuntimeMode
	}
	if initial.Prompt != "" {
		m.appendUser(initial.Prompt, "You")
	}
	m.refreshContext()
	m.styleEditor()
	m.resize()
	return m
}

func (m *model) refreshContext() {
	if info, ok := m.service.(SessionInfo); ok {
		workspace, provider, name := info.SessionInfo()
		m.provider, m.modelName = displayProvider(provider), name
		if workspace != "" {
			m.workspaceRoot, m.workspace = workspace, filepath.Base(workspace)
		}
	}
	if settings, ok := m.service.(SettingsManager); ok {
		m.reasoningLevel = ""
		for _, setting := range settings.Settings() {
			switch setting.Key {
			case "thinking":
				m.reasoningLevel = setting.Value
			case "ui.activity":
				switch setting.Value {
				case "full", "auto", "hidden":
					m.conversation.display = setting.Value
				}
			}
		}
	}
	if preferences, ok := m.service.(ThemePreferenceProvider); ok {
		if mode := preferences.ThemePreference(); mode != "" {
			m.themeMode = mode
		}
	}
	m.applyThemePreference()
}

func (m model) contentWidth() int { return max(1, m.width-4) }

func (m *model) resize() {
	following := m.conversation.AtBottom()
	offset := m.conversation.YOffset()
	m.composer.editor.Prompt = m.attachmentPrompt()
	m.composer.editor.SetWidth(max(1, m.width-2))
	m.sizeEditor()
	if m.question != nil {
		m.question.input.SetWidth(m.contentWidth())
	}
	m.conversation.SetWidth(m.conversationWidth())
	m.resizeSurface()
	m.conversation.SetHeight(max(0, m.height-m.historyTop()-blockRows(m.defaultFixedParts())-historyComposerGap()))

	m.refreshConversation()
	if following {
		m.conversation.GotoBottom()
	} else {
		m.conversation.SetYOffset(offset)
	}
}

func (m *model) sizeEditor() {
	width := max(1, m.width-2-ansi.StringWidth(m.composer.editor.Prompt))
	lines := strings.Count(ansi.Hardwrap(m.composer.editor.Value(), width, true), "\n") + 1
	m.composer.editor.SetHeight(min(5, max(1, m.height-4), lines))
}

func (m model) sessionLine() string {
	t := m.theme()
	parts := []string{}
	if m.modelName != "" {
		name := strings.TrimPrefix(m.modelName, m.provider+"/")
		parts = append(parts, t.model.Render(strings.Join(strings.Fields(safeText(name+" "+m.reasoningLevel)), " ")))
	}
	if m.workspace != "" && (m.height < 12 || m.width < 24 || m.workspaceRoot == "") {
		parts = append(parts, t.success.Render(strings.ReplaceAll(safeText(m.workspace), "\n", " ")))
	}
	line := strings.Join(parts, t.muted.Render(" · "))
	if m.runtimeMode != "" && m.runtimeMode != execution.RuntimeModeDefault {
		if mode, err := execution.ResolveRuntimeMode(m.runtimeMode); err == nil {
			label := strings.ToLower(mode.Name)
			if line != "" {
				line += t.muted.Render(" · ")
			}
			line += t.info.Render(safeText(label))
		}
	}
	return line
}

// renderHelpLine keeps each shortcut readable while giving its action key a
// stronger accent, similar to the compact context hints in Codex.
func (m model) renderHelpLine() string {
	t := m.theme()
	parts := strings.Split(m.helpLine(), " · ")
	used := 0
	for i, part := range parts {
		used += ansi.StringWidth(part)
		if i > 0 && used > m.contentWidth() {
			parts = parts[:i]
			break
		}
		used += 3
		key, action, hasAction := strings.Cut(part, " ")
		if hasAction && isHelpKey(key) {
			parts[i] = t.text.Render(key) + " " + t.muted.Render(action)
		} else {
			parts[i] = t.muted.Render(part)
		}
	}
	return strings.Join(parts, t.muted.Render(" · "))
}

func isHelpKey(value string) bool {
	if strings.HasPrefix(value, "/") {
		return true
	}
	switch value {
	case "Enter", "Tab", "Shift+Enter", "Alt+Enter", "PgUp/PgDn", "PgUp", "PgDn", "Ctrl+End", "Ctrl+O", "Ctrl+D", "Ctrl+C", "Esc", "↑↓":
		return true
	default:
		return false
	}
}

func (m model) banner() string {
	t := m.theme()
	text := "\n  " + t.text.Bold(true).Render("Opera") + "\n  " + m.sessionLine() + "\n  " + t.muted.Render("/login connect · /model choose model · /help commands") + "\n"
	if _, disabled := os.LookupEnv("NO_COLOR"); disabled {
		text = ansi.Strip(text)
	}
	return text
}

func (m *model) openPanel(title, text string) {
	panel := viewport.New(viewport.WithWidth(m.contentWidth()), viewport.WithHeight(m.surfaceBodyHeight()))
	panel.SoftWrap = true
	panel.SetContent(safeText(text))
	m.overlay.showPanel(title, panel)
	m.composer.editor.Blur()
}

func (m model) animate() tea.Cmd {
	if m.noMotion {
		return nil
	}
	generation := m.activity.generation
	return tea.Tick(50*time.Millisecond, func(time.Time) tea.Msg { return frameMsg{generation} })
}

func (m model) updateFrame(msg frameMsg) (tea.Model, tea.Cmd) {
	if m.noMotion || m.run.stream == nil && m.login == nil || !m.activity.Frame(msg.generation) {
		return m, nil
	}
	m.spinner, _ = m.spinner.Update(m.spinner.Tick())
	return m, m.animate()
}

func (m model) header(compact bool) string {
	t := m.theme()
	title := t.accent.Render("◯ ") + t.text.Bold(true).Render("Opera")
	if !compact && m.width >= 24 && m.height >= 12 && m.workspaceRoot != "" {
		path := m.workspaceRoot
		if m.homeDir != "" {
			if path == m.homeDir {
				path = "~"
			} else if rest, ok := strings.CutPrefix(path, m.homeDir+string(filepath.Separator)); ok {
				path = "~" + string(filepath.Separator) + rest
			}
		}
		path = strings.ReplaceAll(safeText(path), "\n", " ")
		available := m.contentWidth() - ansi.StringWidth(title) - 3
		if cut := ansi.StringWidth(path) - available; cut > 0 {
			path = ansi.TruncateLeft(path, cut+1, "…")
		}
		title += "   " + t.muted.Render(path)
	}
	if m.version != "" {
		version := strings.Join(strings.Fields(safeText(m.version)), " ")
		if gap := m.contentWidth() - ansi.StringWidth(title) - ansi.StringWidth(version); gap >= 4 {
			title += strings.Repeat(" ", gap) + t.muted.Render(version)
		}
	}
	if contributed := m.extensionHeader(); contributed != "" {
		title += "\n" + contributed
	}
	return title
}

func (m model) statusLine() string {
	t := m.theme()
	status := safeText(m.status)
	if status == "" {
		status = "Ready"
	}
	style := t.muted
	if m.approval != nil {
		style = t.warning
	} else if m.lastError != "" {
		style = t.error
	}
	if m.run.stream != nil {
		style = t.accent
		if m.showAutoActivity() && m.conversation.activity.kind == operationalActivity {
			status = m.conversation.activity.text
			style = t.muted
		}
		if !m.noMotion {
			// An indeterminate activity trace, never a fabricated completion percentage.
			status = m.spinner.View() + " " + status
			if m.conversation.display == "full" {
				position := m.activity.Position()
				status += "  " + strings.Repeat("─", position) + "━" + strings.Repeat("─", 5-position)
			}
		}
	}
	if m.login != nil {
		style = t.accent
		if !m.noMotion {
			status = m.spinner.View() + " " + status
		}
	}
	if m.busy() && m.login == nil && (status == "" || status == "Ready" || status == "Completed") {
		status = "Starting…"
	}
	return style.Render(ansi.Truncate(status, m.contentWidth(), "…"))
}

func (m model) showAutoActivity() bool {
	return m.run.stream != nil && m.status == "Running" && m.question == nil && m.lastError == "" &&
		m.conversation.display == "auto" && m.conversation.activity.text != ""
}

func (m model) showFixedStatus() bool {
	if m.approval != nil && m.status == "Approval required" {
		return false
	}
	return !m.showInlineActivity() && (m.run.stream != nil || m.busy() || m.lastError != "" || m.status != "Ready" && m.status != "Completed" && m.status != "")
}

func (m model) helpLine() string {
	keys := m.keyBindings()
	enter := keyLabel(keys.submit, "Enter")
	pageUp := keyLabel(keys.pageUp, "PgUp")
	pageDown := keyLabel(keys.pageDown, "PgDn")
	bottom := keyLabel(keys.bottom, "Ctrl+End")
	details := keyLabel(keys.details, "Ctrl+O")

	if m.approval != nil {
		if !m.approvalChoicesFit() {
			return "Resize to choose"
		}
		if m.compactApproval() {
			return "↑↓ choose · Enter select"
		}
		return "↑↓ choose · Enter select · /details · /approve · /deny"
	}
	if m.status == "Outcome uncertain · reconcile before retry" {
		return "Inspect operations, then reconcile before retry · /details"
	}
	if n := m.unreadMessages(); n > 0 && m.composer.editor.Value() == "" {
		label := "message"
		if n > 1 {
			label += "s"
		}
		hint := fmt.Sprintf("↓ %d new %s · %s latest", n, label, bottom)
		if m.run.stream != nil {
			hint += " · Esc cancel"
		}
		return hint
	}
	if m.lastError != "" {
		if m.retryPrevious {
			if m.width < 76 {
				return "/retry try again · /details"
			}
			return "/retry try again · /details inspect error · /model change model"
		}
		return enter + " send a new request · /details error"
	}
	if m.run.stream != nil {
		if strings.HasPrefix(strings.TrimSpace(m.composer.editor.Value()), "!") {
			return "Shell unavailable · Esc cancel"
		}
		if m.width < 32 {
			return "Esc cancel"
		}
		if m.composer.editor.Value() != "" {
			return enter + " queue · Esc cancel"
		}
		return "Esc cancel · " + details + " details"
	}
	if m.retryPrevious {
		return enter + " retry · /retry resume · /details"
	}
	if !m.conversation.AtBottom() {
		return bottom + " latest · " + pageUp + "/" + pageDown + " scroll"
	}
	if strings.HasPrefix(strings.TrimSpace(m.composer.editor.Value()), "!") {
		return enter + " run shell command · ↑↓ history"
	}
	if strings.ContainsRune(m.composer.editor.Value(), '\n') {
		return enter + " send · ↑↓ edit text"
	}
	if m.composer.editor.Value() != "" {
		return enter + " send · ↑↓ history"
	}
	if m.modelName == "" && !m.showWelcome() {
		return "/login connect · /model choose · /help"
	}
	return "/help shortcuts"
}

func (m model) completionView() string {
	t := m.theme()
	rows := make([]string, 0, len(m.completions))
	for i, item := range m.completions {
		row := item.label + "  " + t.muted.Render(item.detail)
		if i == m.completionIndex {
			row = t.accent.Bold(true).Render("› " + row)
		} else {
			row = "  " + row
		}
		rows = append(rows, ansi.Truncate(row, m.contentWidth(), "…"))
	}
	keys := m.keyBindings()
	return strings.Join(rows, "\n") + "\n" + t.muted.Render("↑↓ choose · "+keyLabel(keys.complete, "Tab")+"/"+keyLabel(keys.submit, "Enter")+" complete · "+keyLabel(keys.cancel, "Esc")+" close")
}

func (m model) queuedStackView() string {
	n := len(m.queuedMessages)
	if n == 0 {
		return ""
	}
	t := m.theme()
	suffix := ""
	if n > 1 {
		suffix = fmt.Sprintf(" · +%d more", n-1)
	}
	title := fmt.Sprintf("%d queued", n)
	width := m.contentWidth()
	if len(title)+len(suffix)+8 > width {
		suffix = ""
	}
	preview := strings.Join(strings.Fields(safeText(m.queuedMessages[0])), " ")
	return ansi.Truncate(t.accent.Render(title)+"  "+preview, width-len(suffix), "…") + t.muted.Render(suffix)
}

// defaultFixedParts returns every rendered block outside the message history.
// resize uses these same blocks to give the history the remaining terminal rows.
func (m model) defaultFixedParts() []string {
	t := m.theme()
	width := m.contentWidth()
	var parts []string
	if m.approval != nil {
		parts = append(parts, m.approvalView())
	} else {
		if m.height <= 10 && m.question == nil && m.run.stream != nil && m.hasPendingSubagents() {
			if line := m.compactTask(); line != "" {
				parts = append(parts, line)
			}
		} else if todos := m.todoListView(); todos != "" {
			parts = append(parts, todos)
		}
		if widgets := m.extensionWidgets(); widgets != "" {
			parts = append(parts, widgets)
		}
		if m.showFixedStatus() && (m.question == nil || m.status != questionWaiting) {
			parts = append(parts, m.statusLine())
		}
		if queued := m.queuedStackView(); queued != "" {
			parts = append(parts, queued)
		}
		if attachments := m.attachmentPreviewView(); attachments != "" {
			parts = append(parts, attachments)
		}
	}
	budget := max(1, m.height-m.historyTop())
	editor := m.composer.editor
	if m.showWelcome() && m.modelName != "" {
		editor.Placeholder = "Start a new conversation"
	}
	questionIndex := len(parts)
	if m.question != nil {
		editor.Blur()
		parts = append(parts, m.questionView(max(1, budget-1)))
	}
	composer := t.composer.Width(max(1, m.width)).Padding(m.surfacePadding(), 0)
	composerIndex := len(parts)
	parts = append(parts, composer.Render(editor.View()))
	if m.question == nil && m.approval == nil && len(m.completions) > 0 {
		parts = append(parts, m.completionView())
	}
	if session := m.sessionLine(); session != "" {
		parts = append(parts, ansi.Truncate(session, width, "…"))
	}
	if m.question == nil && (m.approval != nil || len(m.completions) == 0) {
		hint := m.renderHelpLine()
		if n := len(m.attachments) + len(m.pastedImages); n > 0 && m.approval == nil {
			label := "attachment"
			if n > 1 {
				label += "s"
			}
			if n == 1 && (len(m.pastedImages) > 0 || m.attachments[0].Kind == "image") {
				label = "image"
			}
			hint = m.theme().muted.Render(fmt.Sprintf("%d %s · ", n, label)) + hint
		}
		parts = append(parts, ansi.Truncate(hint, width, "…"))
	}
	if footer := m.extensionFooter(); footer != "" && m.approval == nil {
		parts = append(parts, footer)
	}
	// Keep room for history and the existing controls before adding live tasks.
	available := m.height - m.historyTop() - blockRows(parts) - historyComposerGap() - 1
	if m.question != nil {
		available = min(available, 1)
	}
	if m.height <= 10 && m.question == nil && m.run.stream != nil && m.hasPendingSubagents() {
		available += historyComposerGap() + 1
	}
	gap := available >= 6
	if gap {
		available--
	}
	subagents := m.subagentListView(min(available, 9))
	if m.height <= 10 && m.question == nil && m.run.stream != nil && available > 0 {
		subagents = m.compactAgents(available)
	}
	if subagents != "" {
		if gap {
			subagents += "\n"
		}
		parts = slices.Insert(parts, composerIndex+1, subagents)
	}
	focused := composerIndex
	if m.question != nil {
		focused = questionIndex
		if questionIndex > 0 && blockRows(parts) < budget {
			parts[questionIndex] = "\n" + parts[questionIndex]
		}
	}
	for i := range parts {
		if i != composerIndex {
			parts[i] = m.inset(parts[i])
		}
	}
	return fitComposerParts(parts, focused, budget)
}

func (m model) surfacePadding() int {
	if m.height < 16 {
		return 0
	}
	return 1
}

func (m model) inset(block string) string {
	if m.width <= 4 {
		return block
	}
	return "  " + strings.ReplaceAll(block, "\n", "\n  ")
}

func (m model) View() tea.View {
	var parts []string
	if m.compactApproval() {
		parts = append(parts, m.inset(m.approvalView()))
		if blockRows(parts) < m.height {
			parts = append(parts, m.inset(m.renderHelpLine()))
		}
	} else if m.loginInProgress() || m.overlay.selecting || m.overlay.panelOpen {
		for _, part := range m.surfaceParts() {
			parts = append(parts, m.inset(part))
		}
	} else {
		if m.historyTop() > 0 {
			parts = append(parts, m.inset(m.header(false)))
		}
		fixed := m.defaultFixedParts()
		if m.conversation.Height() > 0 {
			if m.showWelcome() {
				parts = append(parts, m.welcomeView(), "")
			} else {
				parts = append(parts, m.conversationView(), "")
			}
		} else if blockRows(parts)+blockRows(fixed) < m.height {
			parts = append(parts, "")
		}
		parts = append(parts, fixed...)
	}
	// A terminal can shrink below the minimum useful editor. Clip each dimension
	// here as a final guard, including selectors, long IDs and wide Unicode.
	limit := max(1, m.height)
	var lines []string
	for _, part := range parts {
		lines = append(lines, strings.Split(part, "\n")...)
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	for len(lines) < limit {
		lines = append(lines, "")
	}
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(1, m.width), "…")
	}
	content := strings.Join(lines, "\n")
	if _, disabled := os.LookupEnv("NO_COLOR"); disabled {
		content = stripColorKeepGraphics(content)
	}
	view := tea.NewView(content)
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	return view
}

func (m model) messageBlock(author, text string) string {
	t := m.theme()
	label := t.text.Bold(true)
	if strings.HasPrefix(author, "Opera") {
		label = t.accent.Bold(true)
	}
	body := ansi.Hardwrap(safeText(text), max(1, min(100, m.contentWidth()-2)), true)
	block := "\n  " + label.Render(author) + "\n" + lipgloss.NewStyle().PaddingLeft(2).Render(body) + "\n"
	if _, disabled := os.LookupEnv("NO_COLOR"); disabled {
		block = ansi.Strip(block)
	}
	return block
}

// Strip terminal escapes and control characters from external content. Newlines
// and tabs remain useful formatting; CR cannot move the cursor over UI chrome.
func safeText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r == '\n' || r >= 32 && r != 127 {
			return r
		}
		return -1
	}, ansi.Strip(text))
}

func (m model) errorBlock(raw string) string {
	return m.messageBlock("Opera · error", summarizeError(raw))
}

// The header yields its row to editing on very small terminals.
func (m model) historyTop() int {
	if m.height < 6 {
		return 0
	}
	return strings.Count(m.header(false), "\n") + 1
}

func blockRows(parts []string) int {
	rows := 0
	for _, part := range parts {
		rows += strings.Count(part, "\n") + 1
	}
	return rows
}

// Reserve the focused control first, then the blocks below it, then background activity.
func fitComposerParts(parts []string, editor, budget int) []string {
	if blockRows(parts) <= budget {
		return parts
	}
	selected := make([][]string, len(parts))
	input := strings.Split(parts[editor], "\n")
	if len(input) > budget {
		// On short terminals the composer already omits vertical padding.
		input = input[max(0, len(input)-budget):]
	}
	selected[editor] = input
	budget -= len(input)
	for i := editor + 1; i < len(parts) && budget > 0; i++ {
		rows := strings.Split(parts[i], "\n")
		rows = rows[:min(len(rows), budget)]
		selected[i] = rows
		budget -= len(rows)
	}
	for i := 0; i < editor && budget > 0; i++ {
		rows := strings.Split(parts[i], "\n")
		rows = rows[:min(len(rows), budget)]
		selected[i] = rows
		budget -= len(rows)
	}
	var result []string
	for _, rows := range selected {
		if len(rows) > 0 {
			result = append(result, strings.Join(rows, "\n"))
		}
	}
	return result
}

// Keep a single blank terminal row between scrollable history and fixed controls.
func historyComposerGap() int { return 1 }

func (m model) showWelcome() bool {
	return m.width >= 40 && m.height >= 14 && m.conversation.Height() >= 6 &&
		len(m.conversation.entries) == 0 && m.composer.editor.Value() == "" && m.run.stream == nil &&
		m.approval == nil && m.question == nil && !m.busy() && m.status == "Ready" && m.previous == ""
}

func (m model) welcomeView() string {
	t := m.theme()
	rows := make([]string, m.conversation.Height())
	if m.modelName == "" {
		rows[1] = "  " + t.text.Bold(true).Render("Connect a provider to begin.")
		rows[3] = "  " + t.accent.Render("/login") + "   " + t.muted.Render("Choose a provider")
	} else {
		rows[1] = "  " + t.text.Bold(true).Render("Continue where you left off")
		if m.recentSession != "" {
			rows[2] = "  " + t.muted.Render(ansi.Truncate(m.recentSession, m.contentWidth(), "…"))
		}
		rows[3] = "  " + t.accent.Render("/resume") + "   " + t.muted.Render("Open a session")
	}
	return strings.Join(rows, "\n")
}
