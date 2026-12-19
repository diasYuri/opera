package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

func TestLayoutFitsTerminalAcrossStates(t *testing.T) {
	for _, size := range [][2]int{{120, 30}, {80, 24}, {40, 12}, {20, 8}, {5, 3}} {
		for _, state := range []string{"idle", "streaming", "error", "approval", "models", "activity-form", "login-menu", "login-progress", "login-secret"} {
			t.Run(fmt.Sprintf("%dx%d/%s", size[0], size[1], state), func(t *testing.T) {
				m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
				updated, _ := m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				m = updated.(model)
				m.composer.editor.SetValue("a multiline\nmessage 界🙂")
				m.sizeEditor()
				switch state {
				case "streaming":
					m.run.stream = testRunStream{id: "run"}
					m.text = strings.Repeat("Unicode 界🙂 long stream\n", 1000)
					m.status = "Running"
				case "error":
					m.lastError = "failure"
					m.status = strings.Repeat("long error ", 100)
				case "approval":
					m.approval = &execution.Approval{ID: "approval"}
					m.openPanel("Review operation", strings.Repeat("long/path/界🙂", 100))
				case "login-menu":
					m.service = &loginExecutor{providers: []execution.LoginProvider{{ID: "openai", Name: "OpenAI", Description: "ChatGPT subscription · Continue with ChatGPT"}}}
					m.openLoginProviders()
				case "login-progress":
					m.login = &loginFlow{name: "OpenAI"}
					m.actionPending = true
					m.status = "Finish sign-in in your browser. The authorization link is above."
				case "login-secret":
					m.login = &loginFlow{name: "OpenAI"}
					m.loginPrompt = &execution.LoginPrompt{Kind: "secret"}
					m.openForm("Credential", huh.NewForm(huh.NewGroup(huh.NewInput().Title("Enter your API key").EchoMode(huh.EchoModePassword))), "login-secret", "", "")
				case "activity-form":
					m.openActivitySetting()
				case "models":
					updated, _ = m.Update(choicesMsg{values: []string{strings.Repeat("model", 100), "another model"}})
					m = updated.(model)
				}
				m.resize()
				view := m.View()
				if !view.AltScreen {
					t.Fatal("fullscreen must use alternate screen")
				}
				lines := strings.Split(view.Content, "\n")
				if len(lines) != max(1, size[1]) {
					t.Fatalf("%d rows exceed terminal", len(lines))
				}
				for _, line := range lines {
					if ansi.StringWidth(line) > size[0] {
						t.Fatalf("line exceeds terminal: %q", line)
					}
				}
			})
		}
	}
}

type memoryPanelExecutor struct{ terminalExecutor }

func (memoryPanelExecutor) Command(context.Context, string) (string, error) {
	var lines []string
	for i := 1; i <= 65; i++ {
		lines = append(lines, fmt.Sprintf("memory row %02d · 界🙂", i))
	}
	return strings.Join(lines, "\n"), nil
}

func TestMemoryPanelFillsTerminalAndPreservesHistory(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), memoryPanelExecutor{}, execution.Request{}, true)
	for i := 0; i < 40; i++ {
		m.appendUser(fmt.Sprintf("history %d", i), "You")
	}
	m.conversation.SetYOffset(8)
	m.composer.editor.SetValue("/memory")
	next, command := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if command == nil {
		t.Fatal("memory command did not open a panel")
	}
	next, _ = next.Update(command())
	m = next.(model)
	m.composer.editor.SetValue("draft while panel is open")
	for _, size := range [][2]int{{100, 48}, {32, 12}, {100, 48}} {
		next, _ = m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = next.(model)
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) != size[1] || strings.TrimSpace(lines[1]) != "memory" || !strings.Contains(lines[len(lines)-1], "Esc back") {
			t.Fatalf("missing panel chrome at %v: %q", size, lines)
		}
		if want := fmt.Sprintf("memory row %02d", size[1]-3); !strings.Contains(lines[len(lines)-2], want) {
			t.Fatalf("last available row at %v should show %q: %q", size, want, lines[len(lines)-2])
		}
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m = next.(model)
	if !strings.Contains(m.View().Content, "memory row 65") {
		t.Fatal("last row is unreachable from the panel")
	}
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 72})
	m = next.(model)
	if m.overlay.panel.YOffset() != 0 || !strings.Contains(m.View().Content, "memory row 01") {
		t.Fatal("growing past the content did not clamp the scroll position")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(model)
	if m.overlay.panelOpen || !m.composer.editor.Focused() || m.composer.editor.Value() != "draft while panel is open" || m.conversation.YOffset() != 8 {
		t.Fatal("closing the panel did not restore the chat position and draft")
	}
}

func TestFullHeightSelectorKeepsSelectionOnResize(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	var items []list.Item
	for i := 1; i <= 40; i++ {
		items = append(items, choice(fmt.Sprintf("setting %02d", i)))
	}
	m.openSelector("Workspace settings", items, m.modelDelegate())
	m.overlay.selector.Select(15)
	for _, height := range []int{48, 10, 48} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		m = next.(model)
		lines := strings.Split(m.View().Content, "\n")
		if !strings.Contains(lines[len(lines)-1], "Esc back") || m.overlay.selector.Height() != height-3 {
			t.Fatalf("selector missed available terminal rows at height %d", height)
		}
		if m.overlay.selector.SelectedItem() != items[15] || !strings.Contains(m.View().Content, "setting 16") {
			t.Fatalf("selection lost at height %d", height)
		}
		if height == 48 && !strings.Contains(m.View().Content, "setting 20") {
			t.Fatal("tall selector did not display the additional items")
		}
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m = next.(model); m.overlay.selecting || !m.composer.editor.Focused() {
		t.Fatal("closing the selector did not restore composer focus")
	}
}

func TestFormShowsMoreOptionsWhenTerminalGrows(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	var options []huh.Option[string]
	for i := 1; i <= 32; i++ {
		label := fmt.Sprintf("option %02d", i)
		options = append(options, huh.NewOption(label, label))
	}
	field := huh.NewSelect[string]().Key("value").Title("Available values").Options(options...)
	m.openForm("Configuration", huh.NewForm(huh.NewGroup(field)), "search-option", "", "")
	for _, height := range []int{12, 42, 12, 42} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		m = next.(model)
		lines := strings.Split(m.View().Content, "\n")
		if !strings.Contains(lines[1], "Configuration") || !strings.Contains(lines[len(lines)-1], "Esc back") {
			t.Fatalf("form chrome not visible at height %d", height)
		}
		if visible := strings.Contains(m.View().Content, "option 32"); visible != (height == 42) {
			t.Fatalf("form options did not respond to height %d", height)
		}
		if field.GetValue() != "option 01" {
			t.Fatal("resizing changed the selected option")
		}
	}
}

func TestLoginProgressScrollsWrappedInstructionsAboveFooter(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.login = &loginFlow{name: "Provider"}
	m.status = "Follow the sign-in instructions\n" + strings.Repeat("Sign-in link 界🙂\n", 20) + "End of instructions"
	m.extensionContributions = []ExtensionContribution{{Kind: string(ExtensionHeader), Text: "Extension header"}}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 44, Height: 8})
	m = next.(model)
	lines := strings.Split(m.View().Content, "\n")
	if !strings.Contains(lines[1], "Extension header") || !strings.Contains(lines[3], "Follow the sign-in") || !strings.Contains(lines[7], "Esc cancel") {
		t.Fatalf("login progress missed the shared layout: %q", lines)
	}
	for !m.overlay.panel.AtBottom() {
		next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
		scrolled := next.(model)
		if scrolled.overlay.panel.YOffset() <= m.overlay.panel.YOffset() {
			t.Fatal("PageDown did not scroll login instructions")
		}
		m = scrolled
	}
	if !strings.Contains(m.View().Content, "End of instructions") {
		t.Fatal("login instructions did not expose their last row")
	}
}

func TestFormKeepsValidationAboveShortcutFooter(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	field := huh.NewInput().Key("path").Title("Path").Validate(func(string) error {
		return errors.New("a context path is required")
	})
	m.openForm("Attach context", huh.NewForm(huh.NewGroup(field)), "context-add", "context.add", "")
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	lines := strings.Split(next.View().Content, "\n")
	if !strings.Contains(lines[len(lines)-2], "a context path is required") || !strings.Contains(lines[len(lines)-1], "Esc back") {
		t.Fatalf("form validation or shortcuts were clipped: %q", lines)
	}
}

func TestErrorSummaryKeepsDiagnosticsAndCommitsOnce(t *testing.T) {
	raw := "openai: network error: POST https://api.openai.com/v1/responses: 404 Not Found {\"message\":\"The model `gpt` does not exist\",\"code\":\"model_not_found\"}"
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	result := &execution.Result{ID: "failed-run", Checkpoint: 2, State: "failed", ExitCode: 1}
	update := execution.Update{Result: result, Error: errors.New(raw)}
	updated, cmd := m.terminalUpdate(update)
	m = updated.(model)
	if cmd != nil || m.lastError != raw {
		t.Fatal("conversation error was not retained or diagnostics are missing")
	}
	if strings.Contains(m.View().Content, "POST") || !strings.Contains(m.errorBlock(raw), "Model unavailable") {
		t.Fatal("raw transport error leaked into primary UI")
	}
	updated, duplicate := m.terminalUpdate(update)
	m = updated.(model)
	if duplicate != nil {
		t.Fatal("replayed result duplicated the error block")
	}
	m.composer.editor.SetValue("/details")
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(model)
	if !m.overlay.panelOpen || !strings.Contains(m.overlay.panel.GetContent(), "POST") {
		t.Fatal("raw diagnostics not inspectable")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(model)
	if m.overlay.panelOpen || !m.composer.editor.Focused() {
		t.Fatal("Escape did not restore composer focus")
	}
}

func TestNoColorCoversBannerMessagesAndViewers(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	for _, text := range []string{m.banner(), m.View().Content, m.messageBlock("Opera", "answer"), m.errorBlock("failure")} {
		if strings.Contains(text, "\x1b") {
			t.Fatalf("NO_COLOR emitted terminal styling: %q", text)
		}
	}
	updated, _ := m.Update(choicesMsg{values: []string{"openai model"}})
	m = updated.(model)
	if strings.Contains(m.View().Content, "\x1b") {
		t.Fatal("model selector ignored NO_COLOR")
	}
}

func TestActivityStopsAtIdleAndWithNoMotion(t *testing.T) {
	idle := newModel(context.Background(), terminalExecutor{}, execution.Request{}, false)
	if idle.composer.editor.Styles().Cursor.Blink || idle.composer.editor.Focus() != nil {
		t.Fatal("idle cursor scheduled a blink timer")
	}
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, false)
	m.run.stream = testRunStream{id: "run"}
	m.activity.generation = 7
	m.activity.target = 1
	updated, cmd := m.Update(frameMsg{7})
	m = updated.(model)
	if cmd == nil || m.activity.progress <= 0 {
		t.Fatal("active spring did not advance")
	}
	_, cmd = m.Update(frameMsg{6})
	if cmd != nil {
		t.Fatal("stale animation scheduled another timer")
	}
	m.noMotion = true
	_, cmd = m.Update(frameMsg{7})
	if cmd != nil || m.animate() != nil {
		t.Fatal("no-motion scheduled animation")
	}
	m.noMotion = false
	m.run.stream = nil
	_, cmd = m.Update(frameMsg{7})
	if cmd != nil {
		t.Fatal("idle scheduled animation")
	}
}

func TestComposerGrowsForPasteAndShrinksAfterSend(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	if m.composer.editor.ShowLineNumbers || m.composer.editor.Height() != 1 {
		t.Fatal("composer should start with a single plain line")
	}
	updated, _ := m.Update(tea.PasteMsg{Content: "one\ntwo\nthree"})
	m = updated.(model)
	if m.composer.editor.Height() != 3 || m.actionPending {
		t.Fatal("paste did not grow composer safely")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(model)
	if m.composer.editor.Height() != 1 || !m.run.opening {
		t.Fatal("send did not reset composer")
	}
}

func TestCompletionsAppearBelowComposer(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for _, width := range []int{40, 80, 120} {
		t.Run(fmt.Sprintf("width=%d", width), func(t *testing.T) {
			m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
			m.width = width
			m.resize()
			m.composer.editor.SetValue("/")
			m.refreshCompletions()
			if len(m.completions) == 0 {
				t.Fatal("expected slash command suggestions")
			}
			view := m.View().Content
			input := strings.Index(view, "› /")
			if input < 0 {
				t.Fatalf("composer missing: %q", view)
			}
			belowInput := view[input:]
			end := strings.IndexByte(belowInput, '\n')
			suggestion := strings.Index(belowInput, "› "+m.completions[0].label)
			if end < 0 || suggestion <= end || strings.Contains(belowInput[:suggestion], "─") {
				t.Fatalf("suggestions must follow the borderless composer: %q", view)
			}
		})
	}
}

func TestComposerStaysPinnedWhileHistoryScrolls(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(model)
	for i := 0; i < 30; i++ {
		m.appendUser(fmt.Sprintf("history message %02d", i), "You")
	}
	m.resize()
	lines := strings.Split(m.View().Content, "\n")
	composerLine := -1
	for i, line := range lines {
		if strings.Contains(line, "› Ask Opera") {
			composerLine = i
			break
		}
	}
	if composerLine < 0 || composerLine < len(lines)-8 {
		t.Fatalf("composer was not anchored near the terminal bottom: line=%d total=%d", composerLine, len(lines))
	}
	bottom := strings.Join(lines[composerLine:len(lines)-1], "\n")
	m.conversation.ScrollUp(5)
	afterScroll := strings.Split(m.View().Content, "\n")
	newComposerLine := -1
	for i, line := range afterScroll {
		if strings.Contains(line, "› Ask Opera") {
			newComposerLine = i
			break
		}
	}
	if newComposerLine != composerLine || strings.Join(afterScroll[newComposerLine:len(afterScroll)-1], "\n") != bottom || !strings.Contains(afterScroll[len(afterScroll)-1], "latest") {
		t.Fatal("scrolling history moved or changed the composer/footer block")
	}
}

func TestAssistantOutputAfterToolStaysAfterTool(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.conversation.display = "full"
	m = m.withTestRun("run-1")
	if len(m.conversation.entries) != 0 {
		t.Fatal("execution start inserted an empty assistant item before any output")
	}
	m.updateConversationEvent(&execution.Event{Type: "message_delta", RunID: "run-1", Sequence: 1, Text: "before tool"})
	m.updateConversationEvent(&execution.Event{
		Type: "tool_started", RunID: "run-1", Sequence: 2,
		Data: []byte(`{"tool_call":{"id":"call-1","name":"read_file","arguments":{"path":"example.txt"}}}`),
	})
	m.updateConversationEvent(&execution.Event{Type: "message_delta", RunID: "run-1", Sequence: 3, Text: "after tool"})

	content := m.renderConversation()
	before := strings.Index(content, "before tool")
	tool := strings.Index(content, "read_file · Running")
	after := strings.Index(content, "after tool")
	if before < 0 || tool < 0 || after < 0 || before >= tool || tool >= after {
		t.Fatalf("conversation entries lost event order: before=%d tool=%d after=%d\n%s", before, tool, after, content)
	}
}

func TestExternalControlCharactersCannotMoveTerminalCursor(t *testing.T) {
	got := safeText("safe\x1b[2J\r\x00\b\a\ttext\nnext")
	if got != "safe text\nnext" {
		t.Fatalf("unsafe terminal content: %q", got)
	}
}

func TestHistoryResizeAndStreamingPreserveReadingPosition(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.conversation.display = "full"
	for i := 0; i < 40; i++ {
		m.appendUser(fmt.Sprintf("history %d", i), "You")
	}
	m.resize()
	if !m.conversation.AtBottom() {
		t.Fatal("new history should follow latest")
	}
	next, _ := m.Update(tea.MouseWheelMsg{X: 3, Y: m.historyTop(), Button: tea.MouseWheelUp})
	m = next.(model)
	offset := m.conversation.YOffset()
	if m.conversation.AtBottom() {
		t.Fatal("wheel did not scroll history")
	}
	before := m.conversation.View()
	m.updateConversationEvent(&execution.Event{Type: "message_delta", RunID: "run", Text: strings.Repeat("stream 界🙂\n", 100)})
	if m.conversation.YOffset() != offset || m.conversation.View() != before {
		t.Fatal("stream moved reading position")
	}
	next, _ = m.Update(tea.PasteMsg{Content: "one\ntwo\nthree"})
	m = next.(model)
	if m.conversation.YOffset() != offset || m.composer.editor.Height() != 3 || !m.composer.editor.Focused() {
		t.Fatal("editing changed history or focus")
	}
	if m.historyTop()+m.conversation.Height()+historyComposerGap()+blockRows(m.defaultFixedParts()) != m.height {
		t.Fatal("regions do not fill viewport")
	}
	next, _ = m.Update(tea.MouseWheelMsg{Y: m.height - 1, Button: tea.MouseWheelDown})
	m = next.(model)
	if m.conversation.YOffset() != offset {
		t.Fatal("wheel over footer scrolled history")
	}
	next, _ = m.Update(tea.WindowSizeMsg{Width: 40, Height: 30})
	m = next.(model)
	if m.conversation.YOffset() != offset || m.composer.editor.Value() != "one\ntwo\nthree" {
		t.Fatal("resize lost navigation or draft")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	m = next.(model)
	m.updateConversationEvent(&execution.Event{Type: "message_delta", RunID: "run", Text: "latest"})
	if !m.conversation.AtBottom() {
		t.Fatal("latest mode did not follow stream")
	}
}

func TestComposerScrollsInternallyAndYieldsHistoryRows(t *testing.T) {
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	initial := m.conversation.Height()
	next, _ := m.Update(tea.PasteMsg{Content: strings.Repeat("line 界🙂\n", 20) + "LAST_INPUT"})
	m = next.(model)
	if m.composer.editor.Height() != 5 || m.conversation.Height() != initial-4 {
		t.Fatal("composer growth did not consume history rows")
	}
	if !strings.Contains(m.composer.editor.View(), "LAST_INPUT") {
		t.Fatal("editor did not scroll to cursor")
	}
	if strings.Count(m.View().Content, "\n")+1 != m.height {
		t.Fatal("growth moved screen bounds")
	}
}

func TestQuietChatLayout(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.version, m.provider, m.modelName, m.reasoningLevel = "v1.2.3", "openai", "gpt-6-luna", "medium"
	m.footer.branch = "main"
	m.footer.usage = execution.ContextUsage{InputTokens: 12400, ContextTokens: 128000}
	m.homeDir = filepath.Join("home", "dev")
	m.workspaceRoot, m.workspace = filepath.Join(m.homeDir, "git", "opera"), "opera"
	m.appendUser("oi", "You")
	m = m.withTestRun("run")
	if m.helpLine() != "Esc cancel · Ctrl+O details" {
		t.Fatal(m.helpLine())
	}
	result := execution.Update{Result: &execution.Result{ID: "run", State: "completed", Checkpoint: 1, Text: "Oi! Como posso ajudar?"}}
	next, _ := m.terminalUpdate(result)
	m = next.(model)
	view := m.View().Content
	lines := strings.Split(view, "\n")
	for row, want := range map[int]string{1: "", 2: "", 3: "› oi", 4: "", 5: "", 6: "• Oi! Como posso ajudar?", 7: "", 19: "", 20: "› Ask Opera to do anything", 21: ""} {
		if got := strings.TrimRight(lines[row], " "); got != want {
			t.Fatalf("row %d: got %q, want %q", row, got, want)
		}
	}
	if !strings.HasPrefix(lines[22], "  gpt-6-luna medium ") || !strings.HasSuffix(strings.TrimSpace(lines[22]), "~12.4k / 128k tokens") ||
		!strings.HasPrefix(lines[23], "  "+filepath.Join("~", "git", "opera")+" (main)") || !strings.HasSuffix(strings.TrimSpace(lines[23]), "/help shortcuts") || ansi.StringWidth(lines[22]) != ansi.StringWidth(lines[23]) {
		t.Fatalf("unexpected footer: %q", lines[22:])
	}
	if !strings.HasPrefix(lines[0], "  ◯ Opera") || strings.Contains(lines[0], "git") || !strings.Contains(lines[0], "v1.2.3") || !strings.HasPrefix(lines[8], "  Worked for ") || strings.Contains(view, "Completed") || strings.ContainsAny(view, "─\x1b") {
		t.Fatalf("unexpected idle view: %q", view)
	}
	next, _ = m.terminalUpdate(result)
	m = next.(model)
	if m.View().Content != view {
		t.Fatal("replayed checkpoint changed the completed conversation")
	}
}

func TestChatReadingWidthAndCompactLayout(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(context.Background(), terminalExecutor{}, execution.Request{}, true)
	m.width = 160
	m.appendUser(strings.Repeat("界", 51), "You")
	m.resize()
	rows := strings.Split(m.renderConversation(), "\n")
	if m.readingWidth() != 156 || len(rows) != 4 || ansi.StringWidth(rows[2]) != 160 {
		t.Fatalf("wide user message: %q", rows)
	}
	m.composer.editor.SetValue("draft")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 24, Height: 8})
	m = next.(model)
	if m.historyTop() != 1 || !strings.Contains(m.View().Content, "› draft") || m.surfacePadding() != 0 {
		t.Fatalf("compact layout: %q", m.View().Content)
	}
}

func TestCompletionLabel(t *testing.T) {
	end := time.Date(2026, 1, 2, 14, 19, 0, 0, time.UTC)
	for duration, want := range map[time.Duration]string{900 * time.Millisecond: "<1s", time.Second: "1s", 65 * time.Second: "1m5s"} {
		if got := completionLabel(end.Add(-duration), end); got != "Worked for "+want+" · 14:19" {
			t.Fatal(got)
		}
	}
}

func TestNarrowFooterPreservesContextAndRejectsLateUpdates(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.modelName, m.reasoningLevel = "gpt-6-luna", "high"
	m.workspaceRoot, m.workspace = filepath.Join("long", strings.Repeat("界", 30), "opera"), "opera"
	m.footer.branch = "main"
	m.footer.updates = make(chan usageMsg, 1)
	m.width = 42
	usage := usageMsg{m.footer.usageGeneration, execution.ContextUsage{InputTokens: 12400, ContextTokens: 128000}}
	send := func(msg tea.Msg) { next, _ := m.Update(msg); m = next.(model) }
	send(usage)
	lines := strings.Split(m.View().Content, "\n")
	first, second := lines[len(lines)-2], lines[len(lines)-1]
	if !strings.Contains(first, "gpt-6-luna high") || !strings.HasSuffix(strings.TrimSpace(first), "~12.4k tokens") || !strings.Contains(second, "opera (main)") || !strings.Contains(second, "/help") {
		t.Fatalf("narrow footer: %q", lines[len(lines)-2:])
	}
	send(tea.FocusMsg{})
	send(branchLabelMsg{m.footer.branchGeneration, "feature/界\x1b[2J\nfooter"})
	send(branchLabelMsg{m.footer.branchGeneration - 1, "stale"})
	if got := m.projectLine(""); strings.ContainsAny(got, "\n\x1b") || !strings.Contains(got, "feature/界") || ansi.StringWidth(got) > m.contentWidth() {
		t.Fatalf("branch: %q", got)
	}
	m.loadSessionView(SessionView{Usage: execution.ContextUsage{InputTokens: 851}})
	send(usage)
	if got := m.sessionLine(); !strings.Contains(got, "~851 tokens") || strings.Contains(got, "128k") {
		t.Fatal(got)
	}
	m.clearConversation()
	send(usage)
	if got := m.sessionLine(); strings.Contains(got, "12.4k") || !strings.Contains(got, "— tokens") {
		t.Fatal(got)
	}
}

func TestFooterEstimatedAndExactUsage(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.modelName, m.reasoningLevel = "gpt-6-luna", "medium"
	m.width = 80
	m.footer.usage = execution.ContextUsage{InputTokens: 12400, ContextTokens: 128000, Estimated: true, CounterVersion: "y-estimate/v1"}
	if got := m.sessionLine(); !strings.Contains(got, "~12.4k / 128k tokens est.") {
		t.Fatalf("wide estimated footer: %q", got)
	}
	m.width = 42
	if got := m.sessionLine(); !strings.Contains(got, "~12.4k tokens est.") || ansi.StringWidth(got) > m.contentWidth() {
		t.Fatalf("medium estimated footer: %q", got)
	}
	m.width = 38
	if got := m.sessionLine(); !strings.Contains(got, "~12.4k est.") || ansi.StringWidth(got) > m.contentWidth() {
		t.Fatalf("narrow estimated footer: %q", got)
	}
	m.modelName = "modelo-界🙂"
	m.width = 36
	if got := m.sessionLine(); ansi.StringWidth(got) > m.contentWidth() || !strings.Contains(got, "modelo") {
		t.Fatalf("unicode narrow estimated footer overflow: %q", got)
	}
	m.width = 80
	m.footer.usage = execution.ContextUsage{InputTokens: 12400, ContextTokens: 128000, Estimated: false, CounterVersion: "provider/v2"}
	if got := m.sessionLine(); !strings.Contains(got, "12.4k / 128k tokens") || strings.Contains(got, "~") || strings.Contains(got, "est.") {
		t.Fatalf("exact counter footer should omit ~ and est.: %q", got)
	}
}
