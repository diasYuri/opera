package tui

import (
	"math"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func luminance(index string) float64 {
	linear := func(x uint32) float64 {
		c := float64(x) / 65535
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	r, g, b, _ := lipgloss.Color(index).RGBA()
	return .2126*linear(r) + .7152*linear(g) + .0722*linear(b)
}

func TestLibretoThemeContrast(t *testing.T) {
	for _, mode := range []string{"system", "dark", "light", "midnight", "ocean", "forest", "sunset", "mono"} {
		for _, dark := range []bool{true, false} {
			m := model{themeMode: mode, systemDark: dark}
			m.applyThemePreference()
			if m.dark != (mode == "dark" || mode != "light" && dark) {
				t.Fatal(mode, dark)
			}
			c := m.inks()
			muted, base, bubble, body := m.neutrals()
			check := func(fg, bg string) {
				x, y := luminance(fg), luminance(bg)
				ratio := (max(x, y) + .05) / (min(x, y) + .05)
				if ratio < 4.5 {
					t.Errorf("%s ANSI %s on %s: %.2f", mode, fg, bg, ratio)
				}
			}
			for _, ink := range []string{c.accent, c.info, c.model, c.warning, c.failure, c.success, muted} {
				check(ink, base)
			}
			check(body, bubble)
		}
	}
}

func TestThemeSwitchRecolorsCachedMarkdown(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.appendEntry(conversationEntry{id: "answer", kind: conversationAssistant, text: "# Title\n\n`sample`\n\n```go\nfunc main() {}\n```"})
	render := func(mode string) string {
		m.themeMode = mode
		m.applyThemePreference()
		m.refreshConversation()
		return m.conversation.entries[0].rendered
	}
	first := render("midnight")
	if second := render("ocean"); first == second || !strings.Contains(second, "main") {
		t.Fatalf("theme switch: %q => %q", first, second)
	}
	if render("midnight") != first {
		t.Fatal("theme did not round trip")
	}
	t.Setenv("NO_COLOR", "")
	if got := render("mono"); strings.Contains(got, "\x1b") || !strings.Contains(got, "main") {
		t.Fatal(got)
	}
}

func TestPreviewThemeWithoutChangingSession(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.composer.editor.SetValue("draft")
	m.openSetting(SettingItem{Key: "ui.theme", Value: "system"})
	first := m.View().Content
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m = next.(model)
	if got := m.View().Content; got == first || !strings.Contains(got, "+ added") || m.themeMode != "system" {
		t.Fatalf("preview did not track selection: %q", got)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(model)
	if m.themeMode != "system" || !m.composer.editor.Focused() || m.composer.editor.Value() != "draft" {
		t.Fatal("preview changed session")
	}
}
