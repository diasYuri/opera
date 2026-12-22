package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type SubagentItem struct {
	Description    string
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
	running, nameWidth, timerWidth := 0, 0, 0
	for _, item := range m.subagents {
		if item.Archived {
			continue
		}
		switch item.Status {
		case "accepted", "rejected", "canceled", "superseded":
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
	nameWidth = min(nameWidth, max(4, width/2), max(4, width-timerWidth-4))
	for _, item := range open[:visible] {
		label := subagentLabel(item.SubagentItem, t)
		labelWidth := 0
		if item.Status != "running" || item.Owner == "parent" {
			labelWidth = 3 + ansi.StringWidth(label)
		}
		name := ansi.Truncate(item.Name, min(nameWidth, max(4, width-2-labelWidth)), "…")
		row := "  " + t.text.Bold(true).Render(name)
		timerEnd := 2 + nameWidth + 2 + timerWidth
		if timerEnd+labelWidth <= width {
			padding := timerEnd - ansi.StringWidth(row) - ansi.StringWidth(item.timer)
			row += strings.Repeat(" ", padding) + item.timer
		}
		if label != "" && width-ansi.StringWidth(row) >= 7 {
			row += sep + label
		}
		lines = append(lines, ansi.Truncate(row, width, "…"))
	}
	if visible < len(open) && visible < rows {
		lines = append(lines, t.muted.Render(ansi.Truncate(fmt.Sprintf("  +%d more", len(open)-visible), width, "…")))
	}
	return strings.Join(lines, "\n")
}

func subagentLabel(item SubagentItem, t palette) string {
	switch item.Status {
	case "running":
		if item.Owner == "parent" {
			return t.muted.Render("Parent owns assignment")
		}
		return t.muted.Render(ansi.Truncate(activityPreview(item.Description), 60, "…"))
	case "review":
		return t.muted.Render("Awaiting review")
	case "blocked_approval":
		return t.warning.Render("Awaiting approval")
	case "blocked_dependency":
		return t.warning.Render("Waiting on dependency")
	case "blocked", "failed", "interrupted":
		if item.RunState == "failed" || item.Status == "failed" {
			return t.error.Render("Failed")
		}
		return t.warning.Render(item.Status)
	case "":
		return t.muted.Render("unknown")
	default:
		return t.muted.Render(activityPreview(item.Status))
	}
}
