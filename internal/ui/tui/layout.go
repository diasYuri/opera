package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
		m.workspace, m.provider, m.modelName = filepath.Base(workspace), displayProvider(provider), name
		if workspace != "" {
			m.workspaceRoot = workspace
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
func (m model) viewerHeight() int { return max(1, min(12, m.height-8)) }
func (m *model) resize() {
	following := m.conversation.AtBottom()
	offset := m.conversation.YOffset()
	m.composer.editor.SetWidth(max(1, m.contentWidth()))
	m.sizeEditor()
	m.conversation.SetWidth(max(1, m.conversationWidth()))
	menuHeight := 0
	if m.overlay.selecting {
		menuHeight = m.overlay.selector.Height() + 1
	}
	if m.approvalForm != nil && m.formKind != "approval" {
		menuHeight += m.formHeight + 2
	}
	if m.overlay.selecting {
		rowHeight := 2
		if m.overlay.modelMenu {
			rowHeight = 1
		}
		height := min(m.viewerHeight(), min(4, len(m.overlay.selector.Items()))*rowHeight+2, max(1, m.height-m.composer.editor.Height()-10))
		m.overlay.selector.SetSize(max(1, m.contentWidth()-4), height)
	}
	if m.overlay.panelOpen {
		m.overlay.panel.SetWidth(max(1, m.contentWidth()-4))
		m.overlay.panel.SetHeight(m.viewerHeight())
	}
	if m.approvalForm != nil {
		height := 5
		if m.formKind != "approval" {
			height = min(m.formHeight, max(1, m.height-m.composer.editor.Height()-10))
		}
		m.approvalForm.WithWidth(max(1, m.contentWidth()-4)).WithHeight(height)
	}
	if !m.overlay.panelOpen && m.login == nil {
		m.conversation.SetHeight(max(0, m.height-m.historyTop()-blockRows(m.defaultFixedParts())-historyComposerGap()))
	} else {
		m.conversation.SetHeight(max(0, m.height-m.composer.editor.Height()-8-m.queuedStackHeight()-m.attachmentStackHeight()-m.extensionReservedHeight()-m.todoListHeight()-m.subagentListHeight()-menuHeight))
	}

	m.refreshConversation()
	if following {
		m.conversation.GotoBottom()
	} else {
		m.conversation.SetYOffset(offset)
	}
}

func (m *model) sizeEditor() {
	width := max(1, m.contentWidth()-2)
	lines := strings.Count(ansi.Hardwrap(m.composer.editor.Value(), width, true), "\n") + 1
	m.composer.editor.SetHeight(min(5, max(1, m.height-4), lines))
}

func (m model) sessionLine() string {
	t := m.theme()
	parts := []string{}
	if m.modelName != "" {
		parts = append(parts, t.model.Render(safeText(m.provider)+"/"+safeText(m.modelName)))
	}
	if m.reasoningLevel != "" {
		parts = append(parts, t.info.Render(safeText(m.reasoningLevel)))
	}
	if m.workspace != "" {
		parts = append(parts, t.success.Render(safeText(m.workspace)))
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
	for i, part := range parts {
		key, action, hasAction := strings.Cut(part, " ")
		if hasAction && isHelpKey(key) {
			parts[i] = t.accent.Bold(true).Render(key) + " " + t.muted.Render(action)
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
	panel := viewport.New(viewport.WithWidth(max(1, m.contentWidth()-4)), viewport.WithHeight(m.viewerHeight()))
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

func (m model) header() string {
	t := m.theme()
	title := t.accent.Bold(true).Render("Opera")
	context := "  /  " + safeText(m.workspace)
	if m.workspace == "" {
		context = "  /  chat"
	}
	if m.width >= 76 && m.modelName != "" {
		context += "  ·  " + safeText(m.provider) + "/" + safeText(m.modelName)
	}
	line := title + t.muted.Render(context)
	if contributed := m.extensionHeader(); contributed != "" {
		line += "\n" + contributed
	}
	return line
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
		if m.showAutoActivity() {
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
	if m.busy() && m.login == nil && (status == "" || status == "Ready") {
		status = "Starting…"
	}
	return style.Render(ansi.Truncate(status, m.contentWidth(), "…"))
}

func (m model) showAutoActivity() bool {
	return m.run.stream != nil && m.status == "Running" && m.question == nil && m.lastError == "" &&
		m.conversation.display == "auto" && m.conversation.activity.text != ""
}

func (m model) showFixedStatus() bool {
	return !m.showInlineThinking() && (m.run.stream != nil || m.busy() || m.previous != "" || m.lastError != "" || m.status != "Ready" && m.status != "")
}

func (m model) helpLine() string {
	keys := m.keyBindings()
	enter := keyLabel(keys.submit, "Enter")
	complete := keyLabel(keys.complete, "Tab")
	pageUp := keyLabel(keys.pageUp, "PgUp")
	pageDown := keyLabel(keys.pageDown, "PgDn")
	bottom := keyLabel(keys.bottom, "Ctrl+End")
	details := keyLabel(keys.details, "Ctrl+O")
	activity := "/activity " + m.conversation.display
	if m.approval != nil {
		return "↑↓ choose · Enter allow/deny · /approve · /deny · /details review"
	}
	if m.status == "Outcome uncertain · reconcile before retry" {
		return "Inspect operations, then reconcile before retry · /details"
	}
	if m.lastError != "" {
		if m.retryPrevious {
			if m.width < 76 {
				return enter + " retry · /retry · /details"
			}
			return enter + " send / retry · /model change model · /details error"
		}
		return enter + " send a new request · /details error"
	}
	if m.run.stream != nil {
		line := enter + " queue · Esc cancel · " + activity
		if m.width >= 76 {
			line += " · " + details + " details · /steer guide"
		}
		return line
	}
	if m.retryPrevious {
		return enter + " retry · /retry resume · /details"
	}
	if m.modelName == "" {
		return "/login connect · /model choose · " + activity + " · /resume sessions · /help"
	}
	if m.width < 48 {
		return enter + " send · Shift+Enter newline"
	}
	if m.newConversationItems {
		return pageUp + "/" + pageDown + " scroll · " + bottom + " latest messages · /messages find"
	}
	if m.conversation.TotalLineCount() > 0 && m.width >= 48 {
		return activity + " · " + pageUp + "/" + pageDown + " scroll · " + bottom + " latest · " + details + " details · /messages find"
	}
	historyHint := "↑↓ history"
	if strings.ContainsRune(m.composer.editor.Value(), '\n') {
		historyHint = "↑↓ edit text"
	}
	return enter + " send · " + activity + " · Shift+Enter newline · " + historyHint + " · " + complete + " complete · /help shortcuts"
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

func (m model) queuedStackHeight() int {
	if len(m.queuedMessages) == 0 {
		return 0
	}
	if m.width < 32 || m.height < 12 {
		return 1
	}
	visible := min(3, len(m.queuedMessages))
	height := 1 + visible
	if visible < len(m.queuedMessages) {
		height++
	}
	return height
}

func (m model) queuedStackView() string {
	if len(m.queuedMessages) == 0 {
		return ""
	}
	t := m.theme()
	width := m.contentWidth()
	count := len(m.queuedMessages)
	header := t.accent.Bold(true).Render(fmt.Sprintf("Queued · %d", count))
	if m.width < 32 || m.height < 12 {
		text := strings.Join(strings.Fields(safeText(m.queuedMessages[0])), " ")
		return header + "  " + t.muted.Render(ansi.Truncate(text, max(1, width-12), "…"))
	}
	visible := min(3, count)
	lines := []string{header}
	for i, text := range m.queuedMessages[:visible] {
		branch := "├─"
		if i == visible-1 && visible == count {
			branch = "└─"
		}
		text = strings.Join(strings.Fields(safeText(text)), " ")
		lines = append(lines, t.accent.Render(branch)+" "+ansi.Truncate(text, max(1, width-9), "…"))
	}
	if visible < count {
		lines = append(lines, t.muted.Render(fmt.Sprintf("… +%d more queued", count-visible)))
	}
	return strings.Join(lines, "\n")
}

// defaultFixedParts returns every rendered block outside the message history.
// resize uses these same blocks to give the history the remaining terminal rows.
func (m model) defaultFixedParts() []string {
	t := m.theme()
	width := m.contentWidth()
	var parts []string
	if todos := m.todoListView(); todos != "" {
		parts = append(parts, todos)
	}
	if widgets := m.extensionWidgets(); widgets != "" {
		parts = append(parts, widgets)
	}
	if m.showFixedStatus() {
		parts = append(parts, m.statusLine())
	}
	if queued := m.queuedStackView(); queued != "" {
		parts = append(parts, queued)
	}
	if attachments := m.attachmentPreviewView(); attachments != "" {
		parts = append(parts, attachments)
	}
	if approval := m.approvalView(); approval != "" {
		parts = append(parts, approval)
	}
	if question := m.questionView(); question != "" {
		parts = append(parts, question)
	}
	composer := lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, true, false).BorderForeground(t.border.GetForeground())
	composerIndex := len(parts)
	parts = append(parts, composer.Render(m.composer.editor.View()))
	if subagents := m.subagentListView(); subagents != "" {
		parts = append(parts, subagents)
	}
	if m.overlay.selecting {
		if !m.overlay.modelMenu && m.overlay.selector.Title != "" {
			parts = append(parts, t.accent.Bold(true).Render(safeText(m.overlay.selector.Title)))
		}
		parts = append(parts, m.overlay.selector.View(), t.muted.Render("↑↓ scroll · Enter select · Esc close"))
	}
	if len(m.completions) > 0 {
		parts = append(parts, m.completionView())
	}
	if session := m.sessionLine(); session != "" {
		parts = append(parts, ansi.Truncate(session, width, "…"))
	}
	parts = append(parts, ansi.Truncate(m.renderHelpLine(), width, "…"))
	if footer := m.extensionFooter(); footer != "" {
		parts = append(parts, footer)
	}
	return fitComposerParts(parts, composerIndex, max(1, m.height-m.historyTop()))
}

func (m model) View() tea.View {
	width := m.contentWidth()
	t := m.theme()
	var parts []string
	if m.login != nil && m.loginPrompt == nil {
		keys := m.keyBindings()
		parts = []string{m.header(), t.accent.Bold(true).Render("Connect to " + safeText(m.login.name)), ansi.Hardwrap(safeText(m.status), width, true), t.muted.Render(keyLabel(keys.cancel, "Esc") + " or " + keyLabel(keys.quit, "Ctrl+C") + " cancel · session stays open")}
	} else if m.overlay.panelOpen && m.approvalForm != nil && m.formKind != "approval" {
		if header := m.extensionHeader(); header != "" {
			parts = append(parts, header)
		}
		if content := m.conversationView(); content != "" {
			parts = append(parts, content)
		}
		if m.showFixedStatus() {
			parts = append(parts, m.statusLine())
		}
		composer := lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, true, false).BorderForeground(t.border.GetForeground())
		parts = append(parts, composer.Render(m.composer.editor.View()))
		parts = append(parts, t.accent.Bold(true).Render(safeText(m.overlay.panelTitle)), m.approvalForm.View())
		keys := m.keyBindings()
		parts = append(parts, t.muted.Render(keyLabel(keys.submit, "Enter")+" select · "+keyLabel(keys.cancel, "Esc")+" back"))
		if session := m.sessionLine(); session != "" {
			parts = append(parts, ansi.Truncate(session, width, "…"))
		}
		parts = append(parts, ansi.Truncate(m.renderHelpLine(), width, "…"))
	} else if m.overlay.panelOpen {
		title, body := m.overlay.panelTitle, m.overlay.panel.View()
		keys := m.keyBindings()
		hint := "↑↓ scroll · " + keyLabel(keys.cancel, "Esc") + " back"
		if m.approval != nil {
			hint = "Esc back · then /approve or /deny · ↑↓ scroll"
		}
		if m.overlay.selecting {
			hint = "/ filter · type to search · ↑↓ select · " + keyLabel(keys.submit, "Enter") + " open · " + keyLabel(keys.cancel, "Esc") + " back"
			if m.width < 48 {
				hint = "/ filter · ↑↓ · Enter · Esc"
			}
			title, body = m.overlay.selector.Title, m.overlay.selector.View()
		}
		parts = []string{m.header(), t.accent.Bold(true).Render(title), body, t.muted.Render(hint)}
		if m.approvalForm != nil {
			formHint := keyLabel(keys.submit, "Enter") + " select · " + keyLabel(keys.cancel, "Esc") + " back"
			switch m.formKind {
			case "approval":
				formHint = "Select allow or deny · Esc returns to the pending review"
			case "branch-confirm", "policy-confirm":
				formHint = keyLabel(keys.submit, "Enter") + " confirm · " + keyLabel(keys.cancel, "Esc") + " cancel"
			}
			parts = []string{m.header(), t.accent.Bold(true).Render(title)}
			if m.formKind == "approval" {
				parts = append(parts, body)
			}
			parts = append(parts, m.approvalForm.View(), t.muted.Render(formHint))
		}
	} else {
		if m.historyTop() > 0 {
			parts = append(parts, m.header())
		}
		if m.conversation.Height() > 0 {
			parts = append(parts, m.conversationView())
		}
		if m.conversation.Height() > 0 && len(m.defaultFixedParts()) > 0 {
			parts = append(parts, "")
		}
		parts = append(parts, m.defaultFixedParts()...)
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
	margin := ""
	if m.width > 4 {
		margin = "  "
	}
	for i := range lines {
		lines[i] = margin + ansi.Truncate(lines[i], width, "…")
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
	return strings.Count(m.header(), "\n") + 1
}

func blockRows(parts []string) int {
	rows := 0
	for _, part := range parts {
		rows += strings.Count(part, "\n") + 1
	}
	return rows
}

// Reserve the editor first, then its footer, then auxiliary content. Preserve
// visual order; constrained terminals discard auxiliary rows before input.
func fitComposerParts(parts []string, editor, budget int) []string {
	if blockRows(parts) <= budget {
		return parts
	}
	selected := make([][]string, len(parts))
	input := strings.Split(parts[editor], "\n")
	if len(input) > budget {
		// Drop decorative rules before hiding editable rows.
		input = input[1 : len(input)-1]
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
