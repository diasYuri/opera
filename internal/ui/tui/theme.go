package tui

import (
	"os"
	"strings"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/textarea"
	glamansi "charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
)

func (m *model) applyThemePreference() {
	switch m.themeMode {
	case "dark":
		m.dark = true
	case "light":
		m.dark = false
	default:
		m.dark = m.systemDark
	}
}

// Terminal backgrounds belong to the user. Semantic foreground tokens keep
// the composition legible on light, dark, transparent and colorless themes.
type palette struct {
	text, muted, accent, info, model, warning, error, success lipgloss.Style
	composer, added, removed, userBubble                      lipgloss.Style
}

// ANSI 256 indexes in semantic order. Named palettes follow the terminal.
type inks struct {
	accent, info, model, warning, failure, success string
	markdown                                       markdownInks
}

type markdownInks struct{ strong, code, link string }

func (m model) inks() inks {
	switch m.themeMode {
	case "midnight":
		if m.dark {
			return inks{"183", "147", "189", "222", "211", "151", markdownInks{"218", "147", "117"}}
		}
		return inks{"91", "60", "54", "94", "125", "22", markdownInks{"89", "60", "25"}}
	case "ocean":
		if m.dark {
			return inks{"80", "117", "159", "222", "210", "120", markdownInks{"117", "157", "111"}}
		}
		return inks{"23", "25", "24", "94", "124", "22", markdownInks{"25", "22", "24"}}
	case "forest":
		if m.dark {
			return inks{"150", "115", "186", "215", "210", "121", markdownInks{"115", "186", "116"}}
		}
		return inks{"58", "23", "94", "94", "124", "22", markdownInks{"23", "94", "24"}}
	case "sunset":
		if m.dark {
			return inks{"216", "211", "223", "221", "204", "151", markdownInks{"211", "114", "111"}}
		}
		return inks{"88", "125", "52", "94", "124", "22", markdownInks{"125", "22", "25"}}
	case "mono":
		if m.dark {
			return inks{"253", "249", "252", "255", "251", "250", markdownInks{"253", "251", "249"}}
		}
		return inks{"235", "240", "238", "234", "236", "239", markdownInks{"236", "238", "240"}}
	default:
		if m.dark {
			return inks{"153", "116", "187", "222", "210", "114", markdownInks{"116", "222", "111"}}
		}
		return inks{"24", "23", "58", "94", "124", "22", markdownInks{"23", "94", "25"}}
	}
}

func (m model) neutrals() (muted, composer, bubble, text string) {
	if m.dark {
		return "248", "235", "236", "255"
	}
	return "240", "254", "253", "235"
}

func (m model) theme() palette {
	if _, off := os.LookupEnv("NO_COLOR"); off {
		return palette{}
	}
	c := m.inks()
	muted, composer, bubble, text := m.neutrals()
	fg := func(index string) lipgloss.Style { return lipgloss.NewStyle().Foreground(lipgloss.Color(index)) }
	return palette{
		muted: fg(muted), accent: fg(c.accent),
		info: fg(c.info), model: fg(c.model), warning: fg(c.warning),
		error: fg(c.failure), success: fg(c.success),
		added: fg(c.success), removed: fg(c.failure),
		composer:   lipgloss.NewStyle().Background(lipgloss.Color(composer)),
		userBubble: fg(text).Background(lipgloss.Color(bubble)),
	}
}

func (m model) markdownStyle() glamansi.StyleConfig {
	if _, off := os.LookupEnv("NO_COLOR"); off {
		return styles.NoTTYStyleConfig
	}
	c := m.inks()
	muted, _, _, text := m.neutrals()
	s := styles.DarkStyleConfig
	s.Document.Color = nil
	s.Heading.Color, s.H1.Color, s.H6.Color = &c.accent, &c.accent, &c.accent
	s.H1.BackgroundColor = nil
	s.HorizontalRule.Color = &muted
	s.Strong.Color = &c.markdown.strong
	// Glamour renders BlockPrefix with the parent style. Prefix uses the marker's own ink.
	s.Item.Prefix, s.Item.BlockPrefix = s.Item.BlockPrefix, ""
	s.Enumeration.Prefix, s.Enumeration.BlockPrefix = s.Enumeration.BlockPrefix, ""
	s.Item.Color, s.Enumeration.Color = &c.markdown.link, &c.markdown.link
	s.Link.Color, s.LinkText.Color = &c.markdown.link, &c.markdown.link
	s.LinkText.Underline = s.Link.Underline
	s.Image.Color, s.ImageText.Color = &c.markdown.link, &muted
	s.Code.Color, s.Code.BackgroundColor = &c.markdown.code, nil
	s.CodeBlock.Color = &text
	// Glamour registers inline Chroma definitions under one process-wide name.
	// Named styles allow the next render to switch palettes safely.
	s.CodeBlock.Chroma = nil
	s.CodeBlock.Theme = m.syntaxTheme()
	return s
}

func (m model) formTheme() huh.Theme {
	t := m.theme()
	return huh.ThemeFunc(func(bool) *huh.Styles {
		s := huh.ThemeBase(m.dark)
		for _, f := range []*huh.FieldStyles{&s.Focused, &s.Blurred} {
			f.Base = f.Base.BorderForeground(t.accent.GetForeground())
			f.Title, f.Description = t.text.Bold(true), t.muted
			f.ErrorIndicator = f.ErrorIndicator.Inherit(t.error)
			f.ErrorMessage = f.ErrorMessage.Inherit(t.error)
			f.SelectSelector = t.accent.Bold(true).SetString("› ")
			f.SelectedOption = t.accent.Bold(true)
			f.TextInput.Prompt, f.TextInput.Placeholder, f.TextInput.Cursor = t.accent, t.muted, t.accent
			f.FocusedButton = t.accent.Bold(true).PaddingRight(2).Transform(func(label string) string { return "› " + label })
			f.BlurredButton = t.text.PaddingRight(2).Transform(func(label string) string { return "  " + label })
		}
		return s
	})
}

func (m *model) styleEditor() {
	t := m.theme()
	textStyle, promptStyle := t.text, t.accent
	if strings.HasPrefix(strings.TrimSpace(m.composer.editor.Value()), "!") {
		textStyle, promptStyle = t.warning, t.warning
	}
	state := textarea.StyleState{Base: t.composer, Text: textStyle, CursorLine: textStyle, Placeholder: t.muted, Prompt: promptStyle, EndOfBuffer: t.muted}
	styles := textarea.Styles{Focused: state, Blurred: state}
	// A steady virtual cursor keeps idle chat free of redraw timers.
	styles.Cursor.Blink = false
	if _, disabled := os.LookupEnv("NO_COLOR"); !disabled {
		styles.Cursor.Color = promptStyle.GetForeground()
	}
	if m.question != nil {
		m.question.input.SetStyles(styles)
	}
	m.composer.editor.SetStyles(styles)
}

func (m model) modelDelegate() list.DefaultDelegate {
	d := list.NewDefaultDelegate()
	d.ShowDescription = true
	d.SetSpacing(0)
	d.SetHeight(2)
	t := m.theme()
	d.Styles.FilterMatch = t.info.Underline(true)
	d.Styles.NormalTitle = t.text.PaddingLeft(2)
	d.Styles.SelectedTitle = t.accent.Bold(true).PaddingLeft(1).Border(lipgloss.NormalBorder(), false, false, false, true)
	d.Styles.DimmedTitle = t.muted.PaddingLeft(2)
	d.Styles.NormalDesc = t.muted.PaddingLeft(2)
	d.Styles.SelectedDesc = t.muted.PaddingLeft(2)
	d.Styles.DimmedDesc = t.muted.PaddingLeft(2)
	return d
}

func (m model) syntaxTheme() string {
	pair := func(dark, light string) string {
		if m.dark {
			return dark
		}
		return light
	}
	switch m.themeMode {
	case "midnight":
		return pair("catppuccin-mocha", "catppuccin-latte")
	case "ocean":
		return pair("tokyonight-night", "tokyonight-day")
	case "forest":
		return pair("evergarden", "kanagawa-lotus")
	case "sunset":
		return pair("rose-pine-moon", "rose-pine-dawn")
	case "mono":
		return ""
	default:
		return pair("nord", "github")
	}
}

func (m *model) styleSelector() {
	m.overlay.selector.Styles = list.DefaultStyles(m.dark)
	t := m.theme()
	m.overlay.selector.Styles.Title = t.accent.Bold(true)
	m.overlay.selector.Styles.NoItems = t.muted
	m.overlay.selector.Paginator.ActiveDot = t.accent.Render("●")
	m.overlay.selector.Paginator.InactiveDot = t.muted.Render("·")
	styles := m.overlay.selector.FilterInput.Styles()
	styles.Cursor.Blink = false
	styles.Cursor.Color = t.accent.GetForeground()
	styles.Focused.Prompt, styles.Focused.Placeholder, styles.Focused.Suggestion = t.accent, t.muted, t.muted
	styles.Blurred = styles.Focused
	m.overlay.selector.FilterInput.SetStyles(styles)
}
