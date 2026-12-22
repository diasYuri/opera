package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"charm.land/bubbles/v2/viewport"
	"charm.land/glamour/v2"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type conversationModel struct {
	viewport.Model
	entries      []conversationEntry
	entryIndexes map[string]int
	nextMessage  uint64
	committed    map[string]bool
	display      string
	activity     conversationActivity
}

type activityKind uint8

const (
	operationalActivity activityKind = iota
	liveThinking
	assistantPreview
)

type conversationActivity struct {
	text          string
	kind          activityKind
	ownerRunID    string
	ownerSequence uint64
	toolIdentity  string
}

func newConversationModel() conversationModel {
	return conversationModel{Model: viewport.New(), display: "auto"}
}

type conversationKind string

const (
	conversationUser      conversationKind = "user"
	conversationAssistant conversationKind = "assistant"
	conversationThinking  conversationKind = "thinking"
	conversationTool      conversationKind = "tool"
	conversationShell     conversationKind = "shell"
	conversationError     conversationKind = "error"
	conversationSystem    conversationKind = "system"
	conversationVisual    conversationKind = "visual-event"
)

const thinkingActivity = "Thinking…"

type visualEventKind string

const (
	visualCompaction   visualEventKind = "compaction"
	visualBranch       visualEventKind = "branch"
	visualSkill        visualEventKind = "skill"
	visualAgent        visualEventKind = "agent"
	visualAnnouncement visualEventKind = "announcement"
)

type visualEvent struct {
	Kind  visualEventKind
	Title string
	Body  string
	State string
}

type conversationEntry struct {
	resultRunID, toolPath                        string
	toolRunID                                    string
	observedAt                                   string
	toolSummary                                  string
	id, text, toolID, toolName, arguments, state string
	toolSequence                                 uint64
	visual                                       visualEvent
	rendered, completion                         string
	renderedWidth                                int
	renderedTheme                                string
	renderedDark, renderedNoColor                bool
	kind                                         conversationKind
	failed                                       bool
	warning                                      bool
	intermediate, awaitingClassification         bool
}

type eventPayload struct {
	ToolCall struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"tool_call"`
	ToolResult struct {
		ToolCallID string `json:"tool_call_id"`
		ToolName   string `json:"tool_name"`
		IsError    bool   `json:"is_error"`
		Content    []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"tool_result"`
	ToolProgress struct {
		ToolCallID string `json:"tool_call_id"`
		ToolName   string `json:"tool_name"`
		Stream     string `json:"stream"`
		Text       string `json:"text"`
		Done       bool   `json:"done"`
	} `json:"tool_progress"`
	ThinkingDelta string `json:"thinking_delta"`
	Error         *struct {
		Message string `json:"message"`
	} `json:"error"`
	Agent struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"agent"`
	Skill struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"skill"`
	Announcement struct {
		Title   string `json:"title"`
		Message string `json:"message"`
	} `json:"announcement"`
	Compaction struct {
		Message string `json:"message"`
		Summary string `json:"summary"`
	} `json:"compaction"`
}

func (c *conversationModel) append(entry conversationEntry) int {
	if c.entryIndexes == nil {
		c.entryIndexes = make(map[string]int)
	}
	if index, exists := c.entryIndexes[entry.id]; exists {
		c.entries[index] = entry
		return index
	}
	c.entryIndexes[entry.id] = len(c.entries)
	c.entries = append(c.entries, entry)
	return len(c.entries) - 1
}

func (c *conversationModel) nextIdentity(prefix string) string {
	c.nextMessage++
	return fmt.Sprintf("%s:%d", prefix, c.nextMessage)
}

func (c *conversationModel) resetLedger() {
	c.entries = nil
	c.entryIndexes = make(map[string]int)
	c.activity = conversationActivity{}
}

func (c *conversationModel) commitCheckpoint(identity string) bool {
	if c.committed == nil {
		c.committed = make(map[string]bool)
	}
	if c.committed[identity] {
		return false
	}
	c.committed[identity] = true
	return true
}

func (m *model) appendEntry(entry conversationEntry) int { return m.conversation.append(entry) }

func (m *model) appendUser(text, label string) {
	if label == "" {
		label = "You"
	}
	m.appendEntry(conversationEntry{id: m.conversation.nextIdentity("user"), kind: conversationUser, text: text, state: label})
	m.refreshConversation()
}

func (m *model) appendVisualEvent(id string, kind visualEventKind, title, body, state string) {
	m.appendEntry(conversationEntry{
		id: id, kind: conversationVisual, state: state,
		visual: visualEvent{Kind: kind, Title: safeText(title), Body: safeText(body), State: safeText(state)},
	})
}

func (m *model) commitQueuedMessages() {
	for _, text := range m.queuedMessages {
		m.appendEntry(conversationEntry{id: m.conversation.nextIdentity("user"), kind: conversationUser, text: text, state: "You"})
	}
	m.queuedMessages = nil
	m.resize()
}

func (m *model) refreshConversation() {
	wasAtBottom := m.conversation.AtBottom()
	if len(m.conversation.entries) == 0 {
		wasAtBottom = true
	}
	m.conversation.SoftWrap = true
	m.conversation.SetWidth(m.conversationWidth())
	_, noColor := os.LookupEnv("NO_COLOR")
	for i := range m.conversation.entries {
		entry := &m.conversation.entries[i]
		if entry.kind == conversationAssistant && m.conversation.shows(*entry) && (entry.rendered == "" || entry.renderedWidth != m.readingWidth() || entry.renderedDark != m.dark || entry.renderedTheme != m.themeMode || entry.renderedNoColor != noColor) {
			entry.rendered = m.renderMarkdown(entry.text)
			entry.renderedWidth = m.readingWidth()
			entry.renderedDark = m.dark
			entry.renderedTheme = m.themeMode
			entry.renderedNoColor = noColor
		}
	}
	content := m.renderConversation()
	changed := content != m.conversation.GetContent()
	if changed {
		m.conversation.SetContent(content)
	}
	if wasAtBottom {
		m.conversation.GotoBottom()
		m.readThrough = 0
	}
}

func (m *model) updateConversationEvent(event *execution.Event) {
	var payload eventPayload
	if len(event.Data) > 0 {
		_ = json.Unmarshal(event.Data, &payload)
	}
	if handled, changed := m.updateTypedVisualEvent(event, payload); handled {
		if changed {
			m.refreshConversation()
		}
		return
	}
	switch event.Type {
	case "message_started":
		if _, exists := m.conversation.entryIndexes[m.currentAssistantID]; exists {
			m.advanceAssistantSegment(event)
		}
		m.setConversationActivity(event, thinkingActivity, liveThinking, "")
	case "message_delta", "text_delta":
		if event.Text != "" {
			if m.streamBuffer == nil {
				m.streamBuffer = &strings.Builder{}
				_, _ = m.streamBuffer.WriteString(m.text)
			}
			_, _ = m.streamBuffer.WriteString(event.Text)
			m.text = m.streamBuffer.String()
			id := m.currentAssistantID
			if id == "" {
				id = "assistant:" + event.RunID
				m.currentAssistantID = id
			}
			entry := m.entry(id, conversationEntry{id: id, kind: conversationAssistant, state: "Opera", awaitingClassification: true})
			entry.text += event.Text
			entry.rendered = ""
			entry.renderedWidth = 0
			m.appendEntry(entry)
			preview := activityPreview(entry.text)
			if preview == "" {
				preview = thinkingActivity
			}
			m.setConversationActivity(event, preview, assistantPreview, "")
		}
	case "message_completed":
		if text, intermediate, ok := event.CompletedAssistantMessage(); ok {
			id := m.currentAssistantID
			if id == "" {
				id = "assistant:" + event.RunID
				m.currentAssistantID = id
			}
			entry := m.entry(id, conversationEntry{id: id, kind: conversationAssistant, state: "Opera", text: text})
			entry.intermediate, entry.awaitingClassification = intermediate, false
			if entry.text != "" {
				m.appendEntry(entry)
			}
			status := "Finishing response…"
			if intermediate {
				status = "Preparing tools…"
			}
			m.setConversationActivity(event, status, operationalActivity, "")
		}
	case "thinking_delta":
		if payload.ThinkingDelta != "" {
			id := m.currentAssistantID + ":thinking"
			if id == ":thinking" {
				id = "thinking:" + event.RunID
			}
			index := m.conversation.entryIndexes[id]
			text := payload.ThinkingDelta
			if _, exists := m.conversation.entryIndexes[id]; exists {
				text = m.conversation.entries[index].text + text
			}
			m.appendEntry(conversationEntry{id: id, kind: conversationThinking, observedAt: eventTime(event), text: text, state: "Thinking"})
			m.setConversationActivity(event, text, liveThinking, "")
		}
	case "tool_started":
		runID := m.toolRunID(event.RunID)
		id := payload.ToolCall.ID
		if id == "" {
			id = fmt.Sprintf("%s:%d", runID, event.Sequence)
		}
		key := toolEntryIdentity(runID, id)
		entry := m.entry(key, conversationEntry{id: key, kind: conversationTool, toolID: id, toolName: payload.ToolCall.Name, toolRunID: runID})
		if toolResultIsTerminal(entry) || toolEventIsStale(entry, event) {
			break
		}
		m.markAssistantCommentary()
		toolName := strings.ToLower(payload.ToolCall.Name)
		if strings.Contains(toolName, "skill") && toolName != "skill_catalog" {
			name := payload.Skill.Name
			var skillArgs struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(payload.ToolCall.Arguments, &skillArgs)
			if name == "" {
				name = skillArgs.Name
			}
			if name == "" {
				name = payload.ToolCall.Name
			}
			body := payload.Skill.Description
			if body == "" {
				if toolName == "skill_resource" {
					body = "Skill resource read"
				} else {
					body = "Skill loaded for this execution"
				}
			}
			m.appendVisualEvent("skill:"+key, visualSkill, name, body, "Active")
		}
		entry.id, entry.kind, entry.toolID = key, conversationTool, id
		entry.toolRunID = runID
		if payload.ToolCall.Name != "" {
			entry.toolName = payload.ToolCall.Name
		}
		if entry.observedAt == "" {
			entry.observedAt = eventTime(event)
		}
		if len(payload.ToolCall.Arguments) > 0 {
			entry.arguments = string(payload.ToolCall.Arguments)
		}
		entry.state = "Running"
		entry.toolSequence = max(entry.toolSequence, event.Sequence)
		switch entry.toolName {
		case "read_file", "write_file", "edit":
			var args struct{ Path string }
			if json.Unmarshal(payload.ToolCall.Arguments, &args) == nil {
				entry.toolPath = activityPreview(args.Path)
			}
		}
		m.appendEntry(entry)
		m.advanceAssistantSegment(event)
		m.setConversationActivity(event, toolActivity("Running", payload.ToolCall.Name), operationalActivity, key)
	case "tool_progress":
		runID := m.toolRunID(event.RunID)
		id := payload.ToolProgress.ToolCallID
		if id == "" {
			id = fmt.Sprintf("%s:%d", runID, event.Sequence)
		}
		key := toolEntryIdentity(runID, id)
		entry := m.entry(key, conversationEntry{id: key, kind: conversationTool, toolID: id, toolName: payload.ToolProgress.ToolName, toolRunID: runID})
		if toolResultIsTerminal(entry) || toolEventIsStale(entry, event) {
			break
		}
		entry.toolRunID = runID
		if payload.ToolProgress.ToolName != "" {
			entry.toolName = payload.ToolProgress.ToolName
		}
		entry.toolSequence = max(entry.toolSequence, event.Sequence)
		if payload.ToolProgress.Text != "" {
			chunk := payload.ToolProgress.Text
			if payload.ToolProgress.Stream != "" {
				chunk = "[" + payload.ToolProgress.Stream + "] " + chunk
			}
			separator := ""
			if entry.text != "" {
				separator = "\n"
			}
			entry.text += separator + chunk
		}
		// A closed progress stream does not confirm the tool result.
		entry.state = "Running"
		if !payload.ToolProgress.Done {
			m.setConversationActivity(event, toolActivity("Running", entry.toolName), operationalActivity, key)
		}
		m.appendEntry(entry)
	case "tool_completed":
		runID := m.toolRunID(event.RunID)
		id := payload.ToolResult.ToolCallID
		if id == "" {
			id = fmt.Sprintf("%s:%d", runID, event.Sequence)
		}
		key := toolEntryIdentity(runID, id)
		entry := m.entry(key, conversationEntry{id: key, kind: conversationTool, toolID: id, toolName: payload.ToolResult.ToolName, toolRunID: runID})
		if toolResultIsTerminal(entry) {
			break
		}
		entry.toolRunID = runID
		entry.toolSequence = max(entry.toolSequence, event.Sequence)
		if payload.ToolResult.ToolName != "" {
			entry.toolName = payload.ToolResult.ToolName
		}
		if len(payload.ToolResult.Content) > 0 {
			var lines []string
			for _, block := range payload.ToolResult.Content {
				if block.Text != "" {
					lines = append(lines, block.Text)
				}
			}
			entry.text = strings.Join(lines, "\n")
		}
		entry.resultRunID = runID
		if entry.observedAt == "" {
			entry.observedAt = eventTime(event)
		}
		entry.failed = payload.ToolResult.IsError
		entry.state = "Completed"
		if entry.failed {
			entry.state = "Failed"
		}
		if m.shouldApplyToolCompletionActivity(event, key) {
			m.setConversationActivity(event, toolActivity(entry.state, entry.toolName), operationalActivity, key)
		}
		m.appendEntry(entry)
	case "retry_scheduled":
		text := "A retry is scheduled"
		if payload.Error != nil && payload.Error.Message != "" {
			text += ": " + payload.Error.Message
		}
		m.appendEntry(conversationEntry{id: fmt.Sprintf("system:%s:%d", event.RunID, event.Sequence), kind: conversationSystem, text: text})
	}
	m.refreshConversation()
}

func (m *model) setConversationActivity(event *execution.Event, text string, kind activityKind, toolIdentity string) {
	runID, sequence := "", uint64(0)
	if event != nil {
		runID, sequence = event.RunID, event.Sequence
	}
	if runID == "" && m.run.stream != nil {
		runID = m.run.stream.RunID()
	}
	activity := m.conversation.activity
	if toolIdentity != "" && activity.toolIdentity == toolIdentity && activity.ownerRunID == runID {
		sequence = max(sequence, activity.ownerSequence)
	}
	m.conversation.activity = conversationActivity{
		text: text, kind: kind, ownerRunID: runID, ownerSequence: sequence, toolIdentity: toolIdentity,
	}
}

func (m *model) advanceAssistantSegment(event *execution.Event) {
	m.assistantSegment++
	runID := event.RunID
	if runID == "" && m.run.stream != nil {
		runID = m.run.stream.RunID()
	}
	m.currentAssistantID = fmt.Sprintf("assistant:%s:%d:%d", runID, m.run.generation, m.assistantSegment)
}

func (m *model) markAssistantCommentary() {
	if index, exists := m.conversation.entryIndexes[m.currentAssistantID]; exists {
		entry := &m.conversation.entries[index]
		entry.intermediate, entry.awaitingClassification = true, false
	}
}

// updateTypedVisualEvent handles state-machine notices before normal speech and
// tool rendering. Child run deltas stay attached to their agent event instead
// of appearing as parent assistant speech.
func (m *model) updateTypedVisualEvent(event *execution.Event, payload eventPayload) (handled, changed bool) {
	if event.ParentRunID != "" {
		switch event.Type {
		case "agent_started", "agent_completed", "agent_settled", "completed":
		default:
			return true, false
		}
		id := "agent:" + event.RunID
		title := payload.Agent.Name
		if title == "" {
			title = "Subagent"
		}
		state := "Running"
		body := "Working on a delegated task"
		switch event.Type {
		case "agent_started":
			m.appendVisualEvent(id, visualAgent, title, body, state)
		case "agent_completed", "agent_settled", "completed":
			if payload.Agent.Status != "" {
				state = payload.Agent.Status
			} else {
				state = "Completed"
			}
			body = "Delegated task finished"
			m.appendVisualEvent(id, visualAgent, title, body, state)
		}
		return true, true
	}
	switch event.Type {
	case "compaction_started":
		body := payload.Compaction.Message
		if body == "" {
			body = "Preparing a compact context for the next turn"
		}
		m.appendVisualEvent(fmt.Sprintf("compaction:%s:%d", event.RunID, event.Sequence), visualCompaction, "Context compaction", body, "Running")
	case "compaction_completed":
		body := payload.Compaction.Summary
		if body == "" {
			body = payload.Compaction.Message
		}
		if body == "" {
			body = "Context compaction completed"
		}
		m.appendVisualEvent(fmt.Sprintf("compaction:%s:%d", event.RunID, event.Sequence), visualCompaction, "Context compaction", body, "Completed")
	case "system_announcement", "announcement", "system_notice":
		title, body := payload.Announcement.Title, payload.Announcement.Message
		if title == "" {
			title = "Announcement"
		}
		if body == "" {
			body = event.Text
		}
		m.appendVisualEvent(fmt.Sprintf("announcement:%s:%d", event.RunID, event.Sequence), visualAnnouncement, title, body, "")
	default:
		return false, false
	}
	return true, true
}

func (m *model) entry(id string, fallback conversationEntry) conversationEntry {
	if index, exists := m.conversation.entryIndexes[id]; exists {
		return m.conversation.entries[index]
	}
	return fallback
}

func (m *model) toolRunID(eventRunID string) string {
	if eventRunID != "" {
		return eventRunID
	}
	if m.run.stream != nil {
		return m.run.stream.RunID()
	}
	return ""
}

func toolEntryIdentity(runID, toolCallID string) string {
	return fmt.Sprintf("tool:%d:%s:%s", len(runID), runID, toolCallID)
}

func toolResultIsTerminal(entry conversationEntry) bool {
	return entry.state == "Completed" || entry.state == "Failed"
}

func (m model) isUnreconciledToolCompletion(event *execution.Event) bool {
	if event == nil || event.Type != "tool_completed" {
		return false
	}
	var payload eventPayload
	if json.Unmarshal(event.Data, &payload) != nil {
		return false
	}
	runID := m.toolRunID(event.RunID)
	id := payload.ToolResult.ToolCallID
	if id == "" {
		id = fmt.Sprintf("%s:%d", runID, event.Sequence)
	}
	index, exists := m.conversation.entryIndexes[toolEntryIdentity(runID, id)]
	return !exists || !toolResultIsTerminal(m.conversation.entries[index])
}

func (m model) shouldApplyToolCompletionActivity(event *execution.Event, toolIdentity string) bool {
	if event == nil {
		return false
	}
	activity := m.conversation.activity
	if toolIdentity != "" && activity.toolIdentity == toolIdentity {
		return true
	}
	runID := m.toolRunID(event.RunID)
	if event.Sequence == 0 || activity.ownerSequence == 0 {
		return true
	}
	if activity.ownerRunID == runID {
		return event.Sequence >= activity.ownerSequence
	}
	return !m.isDelayedCurrentRunEvent(event)
}

func (m model) isDelayedCurrentRunEvent(event *execution.Event) bool {
	if event == nil || event.Sequence == 0 || m.run.stream == nil {
		return false
	}
	runID := event.RunID
	if runID == "" {
		runID = m.run.stream.RunID()
	}
	return runID == m.run.stream.RunID() && event.Sequence < m.run.lastSequence
}

func toolEventIsStale(entry conversationEntry, event *execution.Event) bool {
	return event.Sequence > 0 && entry.toolSequence > event.Sequence
}

func (m model) renderConversation() string {
	var blocks []string
	lastWasThought := false
	for block := range m.conversation.blocks {
		if rendered := m.renderConversationBlock(block); rendered != "" {
			blocks = append(blocks, rendered)
			lastWasThought = block.summary != "" && m.conversation.entries[block.start].kind == conversationThinking
		}
	}
	if m.showInlineActivity() {
		if lastWasThought && m.conversation.activity.kind == liveThinking {
			blocks = blocks[:len(blocks)-1]
		}
		blocks = append(blocks, "\n"+m.inlineActivityBlock())
	}
	return strings.Join(blocks, "\n")
}

func (m model) showInlineActivity() bool {
	return m.showAutoActivity() && m.conversation.activity.kind != operationalActivity
}

func (m model) inlineActivityBlock() string {
	activity := m.conversation.activity
	text := activity.text
	if activity.kind == liveThinking {
		text = strings.TrimSpace(safeText(text))
		if text == "" {
			text = thinkingActivity
		}
		text = ansi.Wrap(text, m.readingWidth(), " ")
	} else {
		text = ansi.Truncate(text, m.readingWidth(), "…")
	}
	indent := strings.Repeat(" ", min(2, m.conversationWidth()-1))
	return m.theme().muted.Render(indent + strings.ReplaceAll(text, "\n", "\n"+indent))
}

func (m model) conversationView() string {
	view := m.conversation.View()
	if view == "" || m.noMotion || !m.showInlineActivity() || !m.conversation.AtBottom() {
		return view
	}
	// The last content row is the live indicator. Draw the spinner on that row
	// without rebuilding the viewport content on every animation frame.
	lines := strings.Split(view, "\n")
	row := m.conversation.TotalLineCount() - m.conversation.YOffset() - 1
	if row >= 0 && row < len(lines) && m.conversationWidth() >= 3 {
		lines[row] = m.theme().muted.Render(m.spinner.View()+" ") + ansi.Cut(lines[row], 2, m.conversationWidth())
	}
	return strings.Join(lines, "\n")
}

func (m model) renderEntry(entry conversationEntry) string {
	t := m.theme()
	label := entry.state
	var body string
	switch entry.kind {
	case conversationAssistant:
		body = entry.rendered
		if body == "" {
			return ""
		}
		block := "\n" + t.muted.Render("• ") + strings.ReplaceAll(body, "\n", "\n  ")
		if entry.toolSummary != "" && m.conversation.display == "full" {
			block += "\n  " + t.muted.Render(ansi.Truncate(entry.toolSummary, m.contentWidth(), "…"))
		}
		if entry.completion != "" {
			block += "\n\n  " + t.muted.Render(ansi.Truncate(entry.completion, m.contentWidth(), "…"))
		}
		return block
	case conversationUser:
		return m.renderUserEntry(entry, t)
	case conversationThinking:
		label = m.extensionRendererLabel("thinking", "Thinking")
		body = ansi.Hardwrap(safeText(entry.text), max(1, m.conversationWidth()-2), true)
	case conversationTool:
		stateStyle := t.muted
		if entry.failed {
			stateStyle = t.error
		} else if entry.state == "Completed" {
			stateStyle = t.success
		}
		toolLabel := activityPreview(entry.toolName)
		if entry.toolName == "" {
			toolLabel = "Tool"
		}
		label = m.extensionRendererLabel("tool", toolLabel) + " · " + entry.state
		if entry.toolPath != "" {
			label += "  " + entry.toolPath
		}
		body = toolBody(entry, m.conversationWidth(), m.toolDetailsExpanded)
		return "\n" + t.muted.Render("  "+label) + "\n" + lipgloss.NewStyle().PaddingLeft(4).Render(stateStyle.Render(body))
	case conversationShell:
		body = ansi.Hardwrap(safeText(entry.text), max(1, m.conversationWidth()-4), true)
		return "\n" + t.muted.Render("  Shell · "+entry.state) + "\n" + lipgloss.NewStyle().PaddingLeft(4).Render(body)
	case conversationError:
		label = m.extensionRendererLabel("error", "Opera · error")
		body = ansi.Hardwrap(safeText(summarizeError(entry.text)), max(1, m.conversationWidth()-2), true)
	case conversationSystem:
		label = m.extensionRendererLabel("system", "Status")
		body = ansi.Wrap(safeText(entry.text), max(1, m.conversationWidth()-4), " ")
	case conversationVisual:
		label = m.extensionRendererLabel(string(entry.visual.Kind), entry.visual.Title)
		body = ansi.Hardwrap(safeText(entry.visual.Body), max(1, m.conversationWidth()-2), true)
		style := t.info.Bold(true)
		switch entry.visual.Kind {
		case visualBranch, visualSkill:
			style = t.accent.Bold(true)
		case visualAgent:
			style = t.info.Bold(true)
		case visualAnnouncement:
			style = t.warning.Bold(true)
		case visualCompaction:
			style = t.muted.Bold(true)
		}
		if entry.visual.State != "" {
			label += " · " + entry.visual.State
		}
		return "\n" + lipgloss.NewStyle().PaddingLeft(2).Render(style.Render("· "+safeText(label))) + "\n" + lipgloss.NewStyle().PaddingLeft(4).Render(body)
	}
	labelStyle := t.text.Bold(true)
	if entry.kind == conversationAssistant {
		labelStyle = t.accent.Bold(true)
	}
	if entry.kind == conversationError {
		labelStyle = t.error.Bold(true)
	}
	if entry.warning {
		labelStyle = t.warning.Bold(true)
	}
	return "\n" + lipgloss.NewStyle().PaddingLeft(2).Render(labelStyle.Render(label)) + "\n" + lipgloss.NewStyle().PaddingLeft(4).Render(body)
}

func (m model) renderUserEntry(entry conversationEntry, t palette) string {
	width := m.conversationWidth()
	body := ansi.Wrap(safeText(entry.text), m.readingWidth(), " ")
	text := "› " + strings.ReplaceAll(body, "\n", "\n  ")
	return "\n" + t.userBubble.Width(width).Padding(m.surfacePadding(), 0).Render(text)
}

func (m model) renderMarkdown(text string) string {
	clean := safeText(text)
	if clean == "" {
		return ""
	}
	style := m.markdownStyle()
	style.Document.Margin = new(uint)
	width := m.readingWidth()
	if len(clean) > 64*1024 {
		return ansi.Hardwrap(clean, width, true)
	}
	renderer, err := glamour.NewTermRenderer(glamour.WithStyles(style), glamour.WithWordWrap(width))
	if err != nil {
		return ansi.Hardwrap(clean, width, true)
	}
	rendered, err := renderer.Render(labelCodeBlocks(clean))
	closeErr := renderer.Close()
	if err != nil || closeErr != nil {
		return ansi.Hardwrap(clean, width, true)
	}
	return strings.TrimSpace(rendered)
}

func (m model) conversationWidth() int { return max(1, m.width) }
func (m model) readingWidth() int      { return m.contentWidth() }

func toolBody(entry conversationEntry, width int, expanded bool) string {
	var parts []string
	if !expanded {
		if entry.text == "" && entry.state == "No result" {
			return "No result received"
		}
		if entry.text == "" && entry.state == "Running" {
			return "Operation in progress · press Ctrl+O to inspect details"
		}
		lines := strings.Split(safeText(entry.text), "\n")
		if entry.text == "" {
			return "Completed with no text output"
		}
		if len(lines) > 3 {
			lines = append(lines[:3], "… (Ctrl+O to expand)")
		}
		return ansi.Hardwrap(strings.Join(lines, "\n"), max(1, width-6), true)
	}
	if entry.toolID != "" {
		parts = append(parts, "ID: "+entry.toolID)
	}
	if entry.arguments != "" {
		var value any
		if json.Unmarshal([]byte(entry.arguments), &value) == nil {
			if formatted, err := json.MarshalIndent(value, "", "  "); err == nil {
				entry.arguments = string(formatted)
			}
		}
		parts = append(parts, "Arguments: "+entry.arguments)
	}
	if entry.text != "" {
		parts = append(parts, entry.text)
	}
	text := safeText(strings.Join(parts, "\n"))
	return ansi.Hardwrap(text, max(1, width-6), true)
}

func eventTime(event *execution.Event) string {
	if event.Timestamp.IsZero() {
		return ""
	}
	return event.Timestamp.Local().Format("15:04:05")
}

func (m *model) trackReadingPosition() {
	if m.conversation.AtBottom() {
		m.readThrough = 0
	} else if m.readThrough == 0 {
		m.readThrough = len(m.conversation.entries)
	}
}

func (m model) unreadMessages() int {
	if m.readThrough == 0 || m.conversation.AtBottom() {
		return 0
	}
	n := 0
	for _, entry := range m.conversation.entries[min(m.readThrough, len(m.conversation.entries)):] {
		if (entry.kind == conversationAssistant || entry.kind == conversationUser) && m.conversation.shows(entry) {
			n++
		}
	}
	return n
}

// Only use explicit fence metadata. Never guess a filename from nearby prose.
func labelCodeBlocks(text string) string {
	lines := strings.Split(text, "\n")
	fence := ""
	for i, line := range lines {
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]+" ") == "" {
				fence = ""
			}
			continue
		}
		if !strings.HasPrefix(line, "```") && !strings.HasPrefix(line, "~~~") {
			continue
		}
		fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
		fields := strings.Fields(line[len(fence):])
		if len(fields) == 0 || strings.ContainsAny(fields[0], "`*[]<>") {
			continue
		}
		label := fields[0]
		if label == "go" {
			label = "Go"
		}
		for _, field := range fields[1:] {
			if path, ok := strings.CutPrefix(field, "file="); ok && path != "" && !strings.ContainsAny(path, "`*[]<>") {
				label = path + " · " + label
			}
		}
		lines[i] = "**" + label + "**\n\n" + line
	}
	return strings.Join(lines, "\n")
}
