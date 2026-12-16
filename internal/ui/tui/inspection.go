package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
)

type inspectionChoice struct{ title, detail, body string }

func (c inspectionChoice) Title() string       { return activityPreview(c.title) }
func (c inspectionChoice) Description() string { return activityPreview(c.detail) }
func (c inspectionChoice) FilterValue() string { return c.Title() + " " + c.Description() }

func (m *model) inspectCommand(name string) tea.Cmd {
	commander, ok := m.service.(Commander)
	if !ok {
		m.status = "Inspection unavailable"
		return m.composer.editor.Focus()
	}
	m.actionPending = true
	return func() tea.Msg {
		text, err := commander.Command(m.ctx, name)
		return panelMsg{text: text, err: err, title: strings.TrimPrefix(name, "/")}
	}
}

// Keep the original report available even when a provider adds fields.
func (m *model) showReport(title, text string) {
	var rows []json.RawMessage
	var items []list.Item
	switch title {
	case "usage":
		var report struct {
			Totals struct {
				Total struct {
					Usage *struct {
						Input  int64 `json:"input_tokens"`
						Output int64 `json:"output_tokens"`
					}
				}
			}
		}
		if json.Unmarshal([]byte(text), &report) == nil && report.Totals.Total.Usage != nil {
			u := report.Totals.Total.Usage
			text = fmt.Sprintf("Input       %d tokens\nOutput      %d tokens\n\n/compact   Summarize context\n\n%s", u.Input, u.Output, text)
			title = "Session usage"
		}
	case "tasks":
		var report struct{ Tasks []json.RawMessage }
		if json.Unmarshal([]byte(text), &report) == nil {
			rows = report.Tasks
		}
	case "agents", "tools":
		if json.Unmarshal([]byte(text), &rows) != nil {
			rows = nil
		}
	case "extensions", "mcp", "memory":
		var report struct {
			Servers, WASM, States []json.RawMessage
			MemoryState           string `json:"memory_state"`
		}
		if json.Unmarshal([]byte(text), &report) == nil {
			if title == "memory" {
				if report.MemoryState != "" {
					text = "Persistence   " + report.MemoryState + "\n\n" + text
				}
				m.openPanel("Memory", text)
				return
			}
			title = "Capabilities"
			for _, group := range []struct {
				name    string
				records []json.RawMessage
			}{{"MCP servers", report.Servers}, {"WASM extensions", report.WASM}, {"Components", report.States}} {
				data, _ := json.MarshalIndent(group.records, "", "  ")
				items = append(items, inspectionChoice{group.name, fmt.Sprintf("%d entries", len(group.records)), string(data)})
			}
		}
	}
	running, completed := 0, 0
	for _, row := range rows {
		var entry struct {
			ID, Name, Status, Description string
			Request                       struct{ Prompt string }
		}
		if json.Unmarshal(row, &entry) != nil {
			continue
		}
		label := entry.Name
		if label == "" {
			label = entry.ID
		}
		if label == "" {
			continue
		}
		switch entry.Status {
		case "running", "in_progress":
			running++
		case "completed":
			completed++
		}
		if entry.Status != "" {
			label += " · " + entry.Status
		}
		detail := entry.Description
		if detail == "" {
			detail = entry.Request.Prompt
		}
		items = append(items, inspectionChoice{label, detail, string(row)})
	}
	if len(items) == 0 {
		m.openPanel(title, text)
		return
	}
	if title == "agents" || title == "tasks" {
		title += fmt.Sprintf(" · %d running · %d completed", running, completed)
	}
	items = append(items, inspectionChoice{"Full report", "Inspect all fields", text})
	m.openSelector(title, items, m.modelDelegate())
	m.overlay.selectionKind = "inspection"
}
