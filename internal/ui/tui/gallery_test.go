package tui

import (
	tea "charm.land/bubbletea/v2"
	"github.com/diasYuri/opera/internal/modules/execution"
	"strings"
	"testing"
)

func TestGalleryHelpOnlyStagesCommand(t *testing.T) {
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.composer.editor.SetValue("/help")
	send := func(code rune, text string) {
		next, _ := m.Update(tea.KeyPressMsg{Code: code, Text: text})
		m = next.(model)
	}
	send(tea.KeyEnter, "")
	if !m.overlay.selector.SettingFilter() {
		t.Fatal("search did not take focus")
	}
	for _, r := range "agents" {
		send(r, string(r))
	}
	send(tea.KeyEnter, "")
	if m.composer.editor.Value() != "/agents" || m.actionPending || m.overlay.selecting || !m.composer.editor.Focused() {
		t.Fatal(m.View().Content)
	}
}
func TestGalleryCompactQueueAndAttachment(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.attachments = []AttachmentPreview{{Kind: "image", Path: "dir/screen.png"}}
	m.queuedMessages = []string{"First\nfollow-up", "Second", "Third"}
	m.composer.editor.SetValue("Check layout")
	m.resize()
	view := m.View().Content
	for _, want := range []string{"3 queued", "First follow-up", " +2 more", "[screen.png] Check layout", "1 image · Enter send"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in %s", want, view)
		}
	}
	if strings.Contains(view, "Second") || m.composer.editor.Value() != "Check layout" {
		t.Fatal(view)
	}
}

func TestGallerySmallParallelWork(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true).withTestRun("run")
	m.width, m.height = 36, 8
	m.todoTasks = []TaskItem{{Name: "Focus", Status: "in_progress"}}
	m.subagents = []SubagentItem{{Name: "Iris", Status: "running"}, {Name: "Luca", Status: "running"}}
	m.composer.editor.SetValue("draft")
	m.resize()
	view := m.View().Content
	for _, want := range []string{"Focus", "Iris", "Luca", "draft", "Esc cancel"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in %s", want, view)
		}
	}
}

func TestGalleryInspectionAndSessionTree(t *testing.T) {
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.showReport("agents", `{"run_id":"root","plan":{"decision":"delegate","reason":"delegation_selected","revision":1,"state":"in_progress","next_action":"monitor_child"},"assignments":[{"node_id":"inspect","run_id":"child","state":"running","reason":"child_running","attempt":1,"evidence":{"available":false},"next_action":"monitor_child"}]}`)
	if !m.overlay.selecting || !strings.Contains(m.View().Content, "child_running") {
		t.Fatal(m.View().Content)
	}
	next, _ := m.selectCurrent()
	if !strings.Contains(next.(model).overlay.panel.GetContent(), "delegation_selected") {
		t.Fatal("lost detail")
	}
	items := sessionTree([]SessionSummary{{ID: "child", Origin: "parent"}, {ID: "parent"}, {ID: "a", Parent: "b"}, {ID: "b", Parent: "a"}})
	if len(items) != 4 || items[0].(sessionChoice).ID != "parent" || !strings.Contains(items[1].(sessionChoice).Title(), "└─ child") {
		t.Fatal(items)
	}
}

func TestGalleryContextualWrite(t *testing.T) {
	view := &execution.Approval{Tool: "write_file", Path: "a.go", Diff: "--- a.go\n+++ a.go\n-one\n-old\n-three\n+one\n+new\n+three"}
	if got := contextualDiff(view); !strings.Contains(got, "@@") || !strings.Contains(got, " one\n-old\n+new\n three") {
		t.Fatal(got)
	}
	view.Tool = "edit"
	if contextualDiff(view) != view.Diff {
		t.Fatal("unexpected rewrite")
	}
}

func TestGalleryHistoryCountsNewMessagesOnly(t *testing.T) {
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	for range 15 {
		m.appendUser("older", "You")
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m = next.(model)
	if m.unreadMessages() != 0 {
		t.Fatal("scrolling created unread messages")
	}
	m.appendEntry(conversationEntry{id: "a", kind: conversationAssistant, text: "message"})
	m.appendEntry(conversationEntry{id: "a", kind: conversationAssistant, text: "message continued"})
	m.refreshConversation()
	if !strings.Contains(m.helpLine(), "1 new message") {
		t.Fatal(m.helpLine())
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	if next.(model).unreadMessages() != 0 {
		t.Fatal("unread marker survived return to bottom")
	}
}

func TestGalleryCodeLabelAndUsage(t *testing.T) {
	text := "```go file=layout.go\nfunc resize() {}\n```"
	if result := labelCodeBlocks(text); !strings.Contains(result, "layout.go · Go") || !strings.HasSuffix(result, text) {
		t.Fatal(result)
	}
	m := newModel(t.Context(), terminalExecutor{}, execution.Request{}, true)
	m.showReport("usage", `{"totals":{"total":{"usage":{"input_tokens":19,"output_tokens":7}}}}`)
	got := m.overlay.panel.GetContent()
	if !strings.Contains(got, "19 tokens") || !strings.Contains(got, "7 tokens") || !strings.Contains(got, "/compact") {
		t.Fatal(got)
	}
}
