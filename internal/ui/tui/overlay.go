package tui

import (
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
)

// overlayModel owns transient selection and detail-panel interaction state.
// The chat shell routes keys and asynchronous results to this active surface.
type overlayModel struct {
	selector      list.Model
	panel         viewport.Model
	panelTitle    string
	selectionKind string
	selecting     bool
	panelOpen     bool
}

func (o *overlayModel) showSelector(selector list.Model) {
	o.selector = selector
	o.selecting = true
	o.panelOpen = false
}

func (o *overlayModel) dismissSelector() {
	o.selecting = false
	o.selectionKind = ""
}

func (o *overlayModel) showPanel(title string, panel viewport.Model) {
	o.panelTitle = title
	o.panel = panel
	o.panelOpen = true
	o.selecting = false
}

func (o *overlayModel) dismissPanel() { o.panelOpen = false }

func (m model) loginInProgress() bool { return m.login != nil && m.loginPrompt == nil }

// Leave one content row on tiny terminals. The title and shortcuts take
// precedence over the persistent header and its extension contributions.
func (m model) surfaceHeader() []string {
	if m.height < 4 {
		return nil
	}
	lines := strings.Split(m.header(true), "\n")
	return lines[:min(len(lines), m.height-3)]
}

func (m model) surfaceBodyHeight() int {
	footer := 0
	if m.height >= 3 {
		footer = 1
	}
	return max(1, m.height-m.surfaceBodyTop()-footer)
}

func (m model) surfaceBodyTop() int {
	if m.height < 2 {
		return 0
	}
	return len(m.surfaceHeader()) + 1
}

func (m *model) resizeSurface() {
	if !m.loginInProgress() && !m.overlay.selecting && !m.overlay.panelOpen {
		return
	}
	width, height := m.contentWidth(), m.surfaceBodyHeight()
	switch {
	case m.overlay.selecting:
		selector := &m.overlay.selector
		if showPagination := height >= 5; selector.ShowPagination() != showPagination {
			selector.SetShowPagination(showPagination)
		}
		if selector.Width() != width || selector.Height() != height {
			selector.SetSize(width, height)
		}
	case m.approvalForm != nil && !m.loginInProgress():
		form := m.approvalForm.WithWidth(width)
		if len(form.Errors()) > 0 {
			// Huh places a blank row before its validation footer.
			height = max(1, height-1)
		}
		// Huh can shrink a field with the group. Set the select field's height
		// explicitly so it also regains options when the terminal grows again.
		if selectField, ok := form.GetFocusedField().(*huh.Select[string]); ok {
			selectField.Height(height)
		}
		form.WithHeight(height)
	default:
		panel := &m.overlay.panel
		panel.SoftWrap = true
		if panel.Width() != width || panel.Height() != height {
			panel.SetWidth(width)
			panel.SetHeight(height)
			panel.SetYOffset(panel.YOffset())
		}
		if m.loginInProgress() {
			if status := safeText(m.status); status != panel.GetContent() {
				panel.SetContent(status)
				panel.GotoTop()
			}
		}
	}
}

func (m model) surfaceParts() []string {
	t := m.theme()
	keys := m.keyBindings()
	back, submit := keyLabel(keys.cancel, "Esc"), keyLabel(keys.submit, "Enter")
	var title, body, hint string
	switch {
	case m.loginInProgress():
		title, body = "Connect to "+m.login.name, m.overlay.panel.View()
		hint = back + " or " + keyLabel(keys.quit, "Ctrl+C") + " cancel · ↑↓ scroll"
		if m.width < 48 {
			hint = back + " cancel · ↑↓ scroll"
		}
	case m.overlay.selecting:
		title, body = m.overlay.selector.Title, m.overlay.selector.View()
		hint = "↑↓ navigate · " + submit + " select · " + back + " back · / filter"
		if m.width < 48 {
			hint = "↑↓ · " + submit + " · " + back
		}
		if m.overlay.selectionKind == "help" {
			hint = "↑↓ choose · Enter insert command · / filter"
		}
		if m.overlay.selector.SettingFilter() {
			hint = "Enter apply filter · Esc clear"
			if m.overlay.selectionKind == "help" {
				hint = "Enter insert command · Esc clear"
			}
		}
	case m.approvalForm != nil:
		title, body = m.overlay.panelTitle, m.approvalForm.View()
		hint = submit + " submit · " + back + " back"
		switch m.approvalForm.GetFocusedField().(type) {
		case *huh.Select[string]:
			hint = "↑↓ choose · " + hint
		case *huh.Confirm:
			hint = "←→ choose · " + hint
		}
		if m.width < 48 {
			hint = submit + " · " + back
		}
	default:
		title, body = m.overlay.panelTitle, m.overlay.panel.View()
		hint = "↑↓ scroll · " + back + " back"
		if m.approval != nil {
			hint = back + " back to choices · ↑↓ scroll"
		}
	}
	parts := m.surfaceHeader()
	if m.height >= 2 {
		heading := t.accent.Bold(true).Render(strings.ReplaceAll(safeText(title), "\n", " "))
		if m.overlay.selecting && m.overlay.selectionKind == "theme" {
			if choice, ok := m.overlay.selector.SelectedItem().(themeChoice); ok {
				preview := m
				preview.themeMode = choice.value
				preview.applyThemePreference()
				swatch := preview.theme()
				heading = swatch.accent.Bold(true).Render(choice.Title())
				body = swatch.accent.Render("◯ Opera") + "  ·  " + swatch.model.Render("model") + "\n" + swatch.success.Render("+ added") + "\n" + swatch.error.Render("− removed") + "\n" + swatch.warning.Render("! review") + "\n\n" + swatch.muted.Render(choice.Description())
				hint = "← → theme · Enter save · Esc back"
			}
		}
		parts = append(parts, heading)
	}
	rows := strings.Split(body, "\n")
	height := m.surfaceBodyHeight()
	parts = append(parts, rows[:min(height, len(rows))]...)
	for i := len(rows); i < height; i++ {
		parts = append(parts, "")
	}
	if m.height >= 3 {
		parts = append(parts, t.muted.Render(hint))
	}
	return parts
}

// Keep matches local to this selector. A delayed filter result from another
// list must never replace the items under the user's cursor.
func (o *overlayModel) updateFilter(message tea.Msg) tea.Cmd {
	previous := o.selector.FilterValue()
	var cmd tea.Cmd
	o.selector, cmd = o.selector.Update(message)
	if o.selector.SettingFilter() && o.selector.FilterValue() != previous {
		o.selector.SetFilterText(o.selector.FilterValue())
		o.selector.SetFilterState(list.Filtering)
		return nil
	}
	return cmd
}
