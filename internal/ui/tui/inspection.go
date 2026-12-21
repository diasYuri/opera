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
	case "agents":
		var report struct {
			RunID       string            `json:"run_id"`
			Plan        json.RawMessage   `json:"plan"`
			Assignments []json.RawMessage `json:"assignments"`
			NoProgress  *struct {
				Kind             string   `json:"kind"`
				Count            int      `json:"count"`
				Threshold        int      `json:"threshold"`
				NextAction       string   `json:"next_action"`
				AvailableActions []string `json:"available_actions"`
			} `json:"no_progress"`
		}
		if json.Unmarshal([]byte(text), &report) == nil {
			rows = report.Assignments
			var plan struct {
				Decision   string `json:"decision"`
				Reason     string `json:"reason"`
				State      string `json:"state"`
				NextAction string `json:"next_action"`
				Revision   uint64 `json:"revision"`
			}
			if json.Unmarshal(report.Plan, &plan) == nil && plan.Decision != "" {
				items = append(items, inspectionChoice{
					"Plan · " + plan.Decision + " · " + plan.State,
					plan.Reason + " · next: " + compactSupervisionAction(plan.NextAction),
					string(report.Plan),
				})
			}
			if report.NoProgress != nil {
				detail := fmt.Sprintf("%s · %d of %d · next: %s", strings.ReplaceAll(report.NoProgress.Kind, "_", " "), report.NoProgress.Count, report.NoProgress.Threshold, compactSupervisionAction(report.NoProgress.NextAction))
				if len(report.NoProgress.AvailableActions) > 0 {
					detail += " · actions: " + strings.Join(report.NoProgress.AvailableActions, ", ")
				}
				items = append(items, inspectionChoice{"No progress detected", detail, string(text)})
			}
		}
	case "tools":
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
	running, completed, archived := 0, 0, 0
	closed := 0
	for _, row := range rows {
		var entry struct {
			ID              string `json:"id"`
			Name            string `json:"name"`
			Status          string `json:"status"`
			State           string `json:"state"`
			Description     string `json:"description"`
			NodeID          string `json:"node_id"`
			RunID           string `json:"run_id"`
			RunState        string `json:"run_state"`
			DeliveryState   string `json:"delivery_state"`
			ReviewDecision  string `json:"review_decision"`
			Archived        bool   `json:"archived"`
			CurrentNodeID   string `json:"current_node_id"`
			CurrentAttempt  uint64 `json:"current_attempt"`
			CurrentOwner    string `json:"current_owner"`
			AssignmentOwner string `json:"assignment_owner"`
			AbandonedBy     string `json:"abandoned_by"`
			AbandonReason   string `json:"abandon_reason"`
			Reason          string `json:"reason"`
			NextAction      string `json:"next_action"`
			Attempt         uint64 `json:"attempt"`
			Evidence        struct {
				Available bool `json:"available"`
			} `json:"evidence"`
		}
		if json.Unmarshal(row, &entry) != nil {
			continue
		}
		label := entry.Name
		if label == "" {
			label = entry.NodeID
		}
		if label == "" {
			label = entry.ID
		}
		if label == "" {
			label = entry.RunID
		}
		if label == "" {
			label = "Assignment"
		}
		status := entry.Status
		if status == "" {
			status = entry.State
		}
		if entry.Archived {
			archived++
		} else {
			switch status {
			case "queued", "running", "in_progress", "pending", "review", "blocked", "blocked_dependency", "blocked_approval", "interrupted":
				running++
			case "completed", "accepted":
				completed++
			case "abandoned":
				closed++
			}
		}
		if status != "" {
			label += " · " + status
		}
		detail := strings.ReplaceAll(entry.Reason, "_", " ")
		if entry.Archived {
			detail = ""
		}
		if status == "abandoned" {
			var parts []string
			if entry.RunState != "" {
				parts = append(parts, "run "+entry.RunState)
			}
			if entry.AbandonedBy != "" {
				parts = append(parts, "abandoned by "+safeText(entry.AbandonedBy))
			}
			if entry.AbandonReason != "" {
				parts = append(parts, strings.Join(strings.Fields(safeText(entry.AbandonReason)), " "))
			}
			detail = strings.Join(parts, " · ")
		} else {
			if entry.RunState != "" {
				detail = "run " + entry.RunState
			}
			if entry.DeliveryState != "" {
				detail += " · delivery " + entry.DeliveryState
			}
			if entry.AssignmentOwner != "" && !entry.Archived {
				detail += " · owner " + entry.AssignmentOwner
			}
			if entry.Archived {
				if entry.CurrentNodeID != "" {
					label += " → " + entry.CurrentNodeID
					if entry.CurrentAttempt > 0 {
						label += fmt.Sprintf(" #%d", entry.CurrentAttempt)
					}
				} else {
					label += " · archived"
				}
			}
			if entry.CurrentNodeID != "" && !entry.Archived {
				detail += " · current " + entry.CurrentNodeID
				if entry.CurrentAttempt > 0 {
					detail += fmt.Sprintf(" #%d", entry.CurrentAttempt)
				}
				if entry.CurrentOwner != "" && !entry.Archived {
					detail += " · " + entry.CurrentOwner
				}
			}
			if entry.NextAction != "" && !entry.Archived {
				detail += " · next: " + compactSupervisionAction(entry.NextAction)
			}
			if entry.Attempt > 0 {
				detail += fmt.Sprintf(" · attempt %d", entry.Attempt)
			}
			if entry.Evidence.Available {
				detail += " · evidence"
			} else if entry.NodeID != "" || entry.RunID != "" {
				detail += " · evidence unavailable"
			}
		}
		items = append(items, inspectionChoice{label, detail, string(row)})
	}
	if len(items) == 0 {
		m.openPanel(title, text)
		return
	}
	switch title {
	case "agents":
		title += fmt.Sprintf(" · %d open · %d accepted · %d closed · %d archived", running, completed, closed, archived)
	case "tasks":
		title += fmt.Sprintf(" · %d running · %d completed", running, completed)
	}
	items = append(items, inspectionChoice{"Full report", "Inspect all fields", text})
	m.openSelector(title, items, m.modelDelegate())
	m.overlay.selectionKind = "inspection"
}

func compactSupervisionAction(action string) string {
	switch action {
	case "inspect_evidence_and_review":
		return "review"
	case "continue_dependent_work", "continue_parent_work":
		return "continue"
	case "monitor_child":
		return "monitor"
	case "reconcile_uncertain_effect":
		return "reconcile"
	case "reject_or_replan":
		return "reject/replan"
	case "review_or_replan":
		return "review/replan"
	case "inspect_history_and_current_attempt":
		return "inspect history/current"
	case "request_correction_retry_or_takeover":
		return "retry or take over"
	case "takeover_or_replan":
		return "take over/replan"
	case "takeover_preferred_or_change_retry_strategy":
		return "take over preferred"
	case "inspect_current_supervision_and_change_strategy":
		return "inspect and change strategy"
	case "change_strategy_or_continue_useful_work":
		return "change strategy or continue"
	case "inspect_current_attempt_and_choose_recovery":
		return "inspect attempt and recover"
	case "inspect_abandonment":
		return "inspect close reason"
	case "revise_plan":
		return "revise plan"
	case "revise_or_close_assignment":
		return "revise or close"
	default:
		return action
	}
}
