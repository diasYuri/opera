package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type loginChoice struct{ execution.LoginProvider }

func (c loginChoice) Title() string       { return safeText(c.Name) }
func (c loginChoice) Description() string { return safeText(c.LoginProvider.Description) }
func (c loginChoice) FilterValue() string { return c.Name + " " + c.LoginProvider.Description }

type loginFlow struct {
	ctx        context.Context
	cancel     context.CancelFunc
	events     chan loginEvent
	name       string
	searchOnly bool
}
type loginEvent struct {
	flow   *loginFlow
	notice execution.LoginNotice
	err    error
	done   bool
}

func (m *model) openLoginProviders() {
	auth, ok := m.service.(execution.Authenticator)
	if !ok {
		m.status = "Login is unavailable in this session"
		return
	}
	providers := auth.LoginProviders()
	if len(providers) == 0 {
		m.status = "No login providers are available"
		return
	}
	items := make([]list.Item, 0, len(providers))
	for _, provider := range providers {
		items = append(items, loginChoice{provider})
	}
	delegate := m.modelDelegate()
	delegate.ShowDescription = true
	delegate.SetHeight(2)
	delegate.Styles.NormalDesc = m.theme().muted.PaddingLeft(2)
	delegate.Styles.SelectedDesc = m.theme().muted.PaddingLeft(2)
	delegate.Styles.DimmedDesc = m.theme().muted.PaddingLeft(2)
	m.openSelector("Connect a provider", items, delegate)
	m.overlay.selectionKind = "login"
	m.lastError = ""
}

func (m *model) openSelector(title string, items []list.Item, delegate list.DefaultDelegate) {
	m.overlay.selector = list.New(items, delegate, m.contentWidth(), m.surfaceBodyHeight())
	m.overlay.selector.Title = title
	m.overlay.selector.Styles = list.DefaultStyles(m.dark)
	m.overlay.selector.Styles.Title = m.theme().accent.Bold(true)
	m.overlay.selector.SetShowTitle(false)
	m.overlay.selector.SetShowStatusBar(false)
	m.overlay.selector.SetShowHelp(false)
	m.overlay.showSelector(m.overlay.selector)
	m.composer.editor.Blur()
	m.resize()
}

func (m *model) beginLogin(provider loginChoice) tea.Cmd {
	auth, ok := m.service.(execution.Authenticator)
	if !ok {
		return nil
	}
	return m.startLoginFlow(provider.Name, true, func(ctx context.Context, notify func(execution.LoginNotice) error) error {
		return auth.Login(ctx, provider.ID, notify)
	})
}

func (m *model) beginWebSearchLogin(option WebSearchAuthOption) tea.Cmd {
	manager, ok := m.service.(WebSearchSettingsManager)
	if !ok {
		m.status = "Web search authentication is unavailable in this chat"
		return nil
	}
	return m.startLoginFlow(option.Name, false, func(ctx context.Context, notify func(execution.LoginNotice) error) error {
		return manager.LoginWebSearch(ctx, option, notify)
	})
}

func (m *model) startLoginFlow(name string, chooseModel bool, run func(context.Context, func(execution.LoginNotice) error) error) tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	flow := &loginFlow{ctx: ctx, cancel: cancel, events: make(chan loginEvent, 1), name: name, searchOnly: !chooseModel}
	m.login = flow
	m.overlay.selecting = false
	m.overlay.panel = viewport.New()
	m.actionPending = true
	m.composer.editor.Blur()
	m.status = "Connecting to " + name + "…"
	m.activity.Start()
	work := func() tea.Msg {
		defer close(flow.events)
		err := run(ctx, func(notice execution.LoginNotice) error {
			select {
			case flow.events <- loginEvent{flow: flow, notice: notice}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		// Always acknowledge completion/cancellation before enabling another action.
		select {
		case flow.events <- loginEvent{flow: flow, done: true, err: err}:
		case <-m.ctx.Done():
		}
		return nil
	}
	return tea.Batch(work, awaitLogin(flow), m.animate())
}

func awaitLogin(flow *loginFlow) tea.Cmd {
	return func() tea.Msg {
		event, ok := <-flow.events
		if !ok {
			return nil
		}
		return event
	}
}

func (m model) updateLogin(event loginEvent) (tea.Model, tea.Cmd) {
	if m.login != event.flow {
		return m, nil
	}
	if !event.done {
		if m.login.ctx != nil && m.login.ctx.Err() != nil {
			return m, awaitLogin(m.login)
		}
		if event.notice.Prompt != nil {
			m.loginPrompt = event.notice.Prompt
			if m.loginPrompt.Kind == "secret" {
				input := huh.NewInput().Key("value").Title(m.loginPrompt.Message).Placeholder(m.loginPrompt.Placeholder).EchoMode(huh.EchoModePassword).Validate(func(value string) error {
					if strings.TrimSpace(value) == "" {
						return errors.New("a value is required")
					}
					return nil
				})
				form := huh.NewForm(huh.NewGroup(input))
				cmd := m.openForm(m.loginPrompt.Title, form, "login-secret", "", "")
				m.status = event.notice.Message
				return m, tea.Batch(awaitLogin(event.flow), cmd)
			}
			items := make([]list.Item, 0, len(m.loginPrompt.Options))
			for _, option := range m.loginPrompt.Options {
				items = append(items, loginStorageChoice{option})
			}
			delegate := m.modelDelegate()
			delegate.ShowDescription = true
			delegate.SetHeight(2)
			delegate.Styles.NormalDesc = m.theme().muted.PaddingLeft(2)
			delegate.Styles.SelectedDesc = m.theme().muted.PaddingLeft(2)
			m.openSelector(m.loginPrompt.Title, items, delegate)
			m.overlay.selectionKind = "login-storage"
			m.status = event.notice.Message
			return m, awaitLogin(event.flow)
		}
		m.status = event.notice.Message
		if event.notice.URL != "" {
			m.status += "\n" + safeText(event.notice.URL)
			return m, awaitLogin(event.flow)
		}
		return m, awaitLogin(event.flow)
	}
	m.login.cancel()
	if m.loginPrompt != nil && m.loginPrompt.Kind == "secret" {
		m.approvalForm = nil
		m.formKind = ""
		m.overlay.dismissPanel()
	}
	m.login = nil
	m.loginPrompt = nil
	m.overlay.selecting = false
	m.actionPending = false
	if event.err != nil {
		if errors.Is(event.err, context.Canceled) {
			m.status = "Login cancelled"
			return m, m.composer.editor.Focus()
		}
		m.status = "Login failed · /login to try again"
		m.lastError = event.err.Error()
		m.appendEntry(conversationEntry{id: m.conversation.nextIdentity("login-error"), kind: conversationError, text: event.err.Error()})
		return m, m.composer.editor.Focus()
	}
	m.refreshContext()
	m.code = 0
	if event.flow.searchOnly {
		m.status = "Web search authentication configured · " + event.flow.name
		return m, m.composer.editor.Focus()
	}
	m.status = fmt.Sprintf("Connected to %s · choose a model", event.flow.name)
	if chooser, ok := m.service.(ModelChooser); ok {
		m.actionPending = true
		return m, func() tea.Msg { values, err := chooser.ModelChoices(m.ctx); return choicesMsg{values, err} }
	}
	return m, m.composer.editor.Focus()
}

type loginStorageChoice struct{ execution.LoginOption }

func (c loginStorageChoice) Title() string       { return safeText(c.Name) }
func (c loginStorageChoice) Description() string { return safeText(c.LoginOption.Description) }
func (c loginStorageChoice) FilterValue() string { return c.Name + " " + c.LoginOption.Description }

func (m model) updateLoginPrompt(message tea.Msg, key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.loginPrompt != nil && m.loginPrompt.Kind == "secret" {
		if key.String() == "esc" || key.String() == "ctrl+c" {
			if m.login != nil {
				m.login.cancel()
			}
			m.approvalForm = nil
			m.loginPrompt = nil
			m.formKind = ""
			m.overlay.dismissPanel()
			m.resize()
			return m, m.composer.editor.Focus()
		}
		if m.approvalForm == nil {
			return m, nil
		}
		form := m.approvalForm
		_, cmd := form.Update(message)
		if form.State == huh.StateCompleted {
			return m.finishForm()
		}
		if form.State == huh.StateAborted {
			if m.login != nil {
				m.login.cancel()
			}
			m.approvalForm = nil
			m.loginPrompt = nil
			m.formKind = ""
			m.overlay.dismissPanel()
			m.resize()
			return m, m.composer.editor.Focus()
		}
		return m, cmd
	}
	switch key.String() {
	case "esc", "ctrl+c":
		m.login.cancel()
		m.loginPrompt = nil
		m.overlay.selecting = false
		m.status = "Cancelling login…"
		return m, nil
	case "enter":
		selected, ok := m.overlay.selector.SelectedItem().(loginStorageChoice)
		if !ok {
			return m, nil
		}
		prompt, ctx := m.loginPrompt, m.login.ctx
		m.loginPrompt = nil
		m.overlay.selecting = false
		if selected.ID == "file" {
			m.status = "Saving credentials to private local file…"
		} else {
			m.status = "Retrying credential storage…"
		}
		return m, func() tea.Msg {
			select {
			case prompt.Response <- selected.ID:
			case <-ctx.Done():
			}
			return nil
		}
	}
	var command tea.Cmd
	m.overlay.selector, command = m.overlay.selector.Update(message)
	return m, command
}
