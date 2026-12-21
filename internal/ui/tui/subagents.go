package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type SubagentItem struct {
	ID             string
	Name           string
	Owner          string
	Status         string
	RunState       string
	DeliveryState  string
	ReviewDecision string
	Attempt        uint64
	Archived       bool
	Elapsed        *time.Duration
}

type SubagentSnapshotReader interface {
	SubagentSnapshot(context.Context, string) ([]SubagentItem, error)
}

type subagentSnapshotMsg struct {
	runID      string
	generation uint64
	items      []SubagentItem
	err        error
}

type subagentTickMsg struct {
	runID      string
	generation uint64
}

func (m *model) refreshSubagents(runID string) tea.Cmd {
	if runID == "" {
		return nil
	}
	reader, ok := m.service.(SubagentSnapshotReader)
	if !ok {
		return nil
	}
	m.subagentGeneration++
	generation := m.subagentGeneration
	m.subagentRunID = runID
	return readSubagentSnapshot(m.run.ctx, reader, runID, generation)
}

func readSubagentSnapshot(ctx context.Context, reader SubagentSnapshotReader, runID string, generation uint64) tea.Cmd {
	return func() tea.Msg {
		items, err := reader.SubagentSnapshot(ctx, runID)
		return subagentSnapshotMsg{runID: runID, generation: generation, items: items, err: err}
	}
}

func (m model) scheduleSubagentTick() tea.Cmd {
	runID, generation := m.subagentRunID, m.subagentGeneration
	return tea.Tick(time.Second, func(time.Time) tea.Msg {
		return subagentTickMsg{runID: runID, generation: generation}
	})
}

func (m model) hasPendingSubagents() bool {
	for _, item := range m.subagents {
		if item.Owner != "parent" && !item.Archived && (item.Status == "queued" || item.Status == "running" || item.Status == "interrupted") {
			return true
		}
	}
	return false
}

func (m model) isSubagentToolCompletion(event *execution.Event) bool {
	if event == nil || event.Type != "tool_completed" {
		return false
	}
	var payload eventPayload
	if json.Unmarshal(event.Data, &payload) != nil {
		return false
	}
	return strings.HasPrefix(payload.ToolResult.ToolName, "subagent_")
}

type subagentActivity struct {
	sequence uint64
	text     string
}

// Child events can arrive before the first supervision snapshot. Keep only
// display labels, never message deltas, shell arguments or command output.
func (r *runObservation) observeChild(event *execution.Event, payload eventPayload) {
	if event.RunID == "" {
		return
	}
	a := r.childActivity[event.RunID]
	if event.Sequence != 0 && event.Sequence <= a.sequence {
		return
	}
	switch event.Type {
	case "thinking_delta":
		a.text = "Thinking"
	case "message_delta", "text_delta":
		a.text = "Writing response"
	case "tool_started":
		a.text = childToolLabel(payload)
	case "tool_completed", "message_started", "message_completed", "agent_started":
		a.text = "Working"
	case "agent_completed", "agent_settled", "completed":
		a.text = "Finished"
	default:
		return
	}
	a.sequence = max(a.sequence, event.Sequence)
	if r.childActivity == nil {
		r.childActivity = make(map[string]subagentActivity)
	}
	r.childActivity[event.RunID] = a
}

func childToolLabel(payload eventPayload) string {
	switch payload.ToolCall.Name {
	case "read_file", "write_file", "edit":
		var args struct{ Path string }
		if json.Unmarshal(payload.ToolCall.Arguments, &args) == nil {
			file := path.Base(strings.ReplaceAll(activityPreview(args.Path), "\\", "/"))
			if file != "." && file != "/" {
				switch payload.ToolCall.Name {
				case "read_file":
					return "Reading " + file
				case "write_file":
					return "Writing " + file
				default:
					return "Editing " + file
				}
			}
		}
	case "search", "search_text", "search_ast", "find_files":
		return "Searching workspace"
	case "bash", "run_command":
		return "Running command"
	case "list_directory":
		return "Listing directory"
	}
	if name := activityPreview(payload.ToolCall.Name); name != "" {
		return "Using " + name
	}
	return "Running tool"
}

func subagentTimer(t palette, elapsed *time.Duration) string {
	if elapsed == nil {
		return t.muted.Render("—")
	}
	seconds := int64(*elapsed / time.Second)
	number := func(n int64) string { return t.model.Render(fmt.Sprint(n)) }
	pair := func(n int64) string { return t.model.Render(fmt.Sprintf("%02d", n)) }
	switch {
	case seconds >= 3600:
		return number(seconds/3600) + t.muted.Render("h ") + pair(seconds/60%60) + t.muted.Render("m")
	case seconds >= 60:
		return number(seconds/60) + t.muted.Render("m ") + pair(seconds%60) + t.muted.Render("s")
	default:
		return number(seconds) + t.muted.Render("s")
	}
}

func (m model) subagentListView(rows int) string {
	return m.agentRows(rows, true)
}

func (m model) compactAgents(rows int) string {
	return m.agentRows(rows, false)
}

func (m model) agentRows(rows int, header bool) string {
	if rows < 1 || m.run.stream == nil {
		return ""
	}
	width, t := m.contentWidth(), m.theme()
	type rowData struct {
		SubagentItem
		timer string
	}
	var open []rowData
	running, nameWidth, timerWidth := 0, 0, 6
	for _, item := range m.subagents {
		if item.Archived {
			continue
		}
		switch item.Status {
		case "accepted", "rejected", "canceled":
			continue
		case "running":
			if item.Owner == "parent" {
				break
			}
			running++
		}
		item.Name = activityPreview(item.Name)
		if item.Name == "" {
			item.Name = "Subagent"
		}
		nameWidth = max(nameWidth, ansi.StringWidth(item.Name))
		timer := subagentTimer(t, item.Elapsed)
		timerWidth = max(timerWidth, ansi.StringWidth(timer))
		open = append(open, rowData{item, timer})
	}
	if len(open) == 0 {
		return ""
	}
	var lines []string
	sep := t.muted.Render(" · ")
	if header {
		count := fmt.Sprintf("%d running", running)
		if running != len(open) {
			count = fmt.Sprintf("%d open", len(open))
		}
		title := t.accent.Bold(true).Render("Subagents") + sep + t.muted.Render(count)
		lines = append(lines, ansi.Truncate(title, width, "…"))
		rows--
	}
	visible := min(rows, len(open))
	if visible < len(open) && rows > 1 {
		visible--
	}
	// Keep room for a useful activity label when a node ID is long.
	nameWidth = min(nameWidth, max(4, width-timerWidth-8-12), max(4, width/3))
	for _, item := range open[:visible] {
		name := ansi.Truncate(item.Name, nameWidth, "…")
		label := activityPreview(item.Status)
		switch item.Status {
		case "running":
			if item.Owner == "parent" {
				label = "Parent owns assignment"
				if item.Attempt > 0 {
					label += fmt.Sprintf(" · attempt %d", item.Attempt)
				}
				break
			}
			label = "Working"
			if current := m.run.childActivity[item.ID].text; current != "" {
				label = current
			}
		case "review":
			label = "Awaiting review"
		case "blocked_approval":
			label = "Awaiting approval"
		}
		if item.RunState != "" {
			label = "Run " + activityPreview(item.RunState)
		}
		if item.DeliveryState != "" {
			label += " · delivery " + activityPreview(item.DeliveryState)
		}
		if item.ReviewDecision != "" {
			label += " · parent " + activityPreview(item.ReviewDecision)
		} else if item.Status == "review" {
			label += " · awaiting parent review"
		}
		if label == "" {
			label = "unknown"
		}
		if item.Owner == "child" && item.Attempt > 0 {
			label += fmt.Sprintf(" · attempt %d", item.Attempt)
		}
		row := "  " + t.text.Bold(true).Render(name) + strings.Repeat(" ", nameWidth-ansi.StringWidth(name))
		if width >= nameWidth+timerWidth+8+6 {
			row += sep + strings.Repeat(" ", timerWidth-ansi.StringWidth(item.timer)) + item.timer
		}
		lines = append(lines, ansi.Truncate(row+sep+label, width, "…"))
	}
	if visible < len(open) && visible < rows {
		lines = append(lines, t.muted.Render(ansi.Truncate(fmt.Sprintf("  +%d more", len(open)-visible), width, "…")))
	}
	return strings.Join(lines, "\n")
}
