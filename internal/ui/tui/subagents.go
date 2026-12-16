package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type SubagentItem struct {
	ID        string
	Name      string
	Task      string
	Status    string
	StartedAt time.Time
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
		if item.Status == "queued" || item.Status == "running" {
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

func (m model) subagentListView(rows int) string {
	if rows < 1 || m.run.stream == nil {
		return ""
	}
	running := make([]SubagentItem, 0, len(m.subagents))
	for _, item := range m.subagents {
		if item.Status == "running" {
			running = append(running, item)
		}
	}
	if len(running) == 0 {
		return ""
	}
	sort.SliceStable(running, func(i, j int) bool {
		return running[i].StartedAt.Before(running[j].StartedAt)
	})
	t := m.theme()
	width := m.contentWidth()
	title := fmt.Sprintf("● Subagents (%d running)", len(running))
	lines := []string{t.accent.Bold(true).Render(ansi.Truncate(title, width, "…"))}
	rows--
	if rows == 0 {
		return lines[0]
	}
	visible := min(len(running), rows)
	if visible < len(running) && rows > 1 {
		visible-- // Reserve a row for the remaining count.
	}
	expanded := rows >= 2*len(running)
	for i, item := range running[:visible] {
		name := strings.Join(strings.Fields(safeText(item.Name)), " ")
		if name == "" {
			name = "Subagent"
		}
		task := strings.Join(strings.Fields(safeText(item.Task)), " ")
		branch, indent := "├─ ", "│    "
		if i == visible-1 && (visible == len(running) || rows == 1) {
			branch, indent = "└─ ", "     "
		}
		timing := " · " + elapsed(item.StartedAt)
		name = ansi.Truncate(name, max(1, width-3-ansi.StringWidth(timing)), "…")
		row := t.muted.Render(branch) + t.text.Bold(true).Render(name) + t.muted.Render(timing)
		if !expanded && task != "" {
			row += t.muted.Render("  " + task)
		}
		lines = append(lines, ansi.Truncate(row, width, "…"))
		if expanded && task != "" {
			lines = append(lines, t.muted.Render(ansi.Truncate(indent+task, width, "…")))
		}
	}
	if visible < len(running) && rows > 1 {
		more := fmt.Sprintf("└─ +%d more", len(running)-visible)
		lines = append(lines, t.muted.Render(ansi.Truncate(more, width, "…")))
	}
	return strings.Join(lines, "\n")
}

func elapsed(start time.Time) string {
	if start.IsZero() {
		return "0s"
	}
	d := time.Since(start).Truncate(time.Second)
	if d < 0 {
		d = 0
	}
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm %ds", int(d/time.Hour), int(d/time.Minute)%60, int(d/time.Second)%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d/time.Second)%60)
	default:
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
}

func (m model) compactAgents(rows int) string {
	var lines []string
	for _, item := range m.subagents {
		if item.Status != "running" {
			continue
		}
		name := activityPreview(item.Name)
		if name == "" {
			name = "Subagent"
		}
		timing := "  " + elapsed(item.StartedAt)
		lines = append(lines, ansi.Truncate(name+" · "+activityPreview(item.Task), max(1, m.contentWidth()-len(timing)), "…")+timing)
	}
	if len(lines) > rows {
		lines[rows-1] = fmt.Sprintf("+%d running · /agents", len(lines)-rows+1)
		lines = lines[:rows]
	}
	return strings.Join(lines, "\n")
}
