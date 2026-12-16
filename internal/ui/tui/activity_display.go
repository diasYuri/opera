package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/charmbracelet/x/ansi"
)

func (c conversationModel) shows(entry conversationEntry) bool {
	if c.display == "full" {
		return true
	}
	switch entry.kind {
	case conversationAssistant:
		return !entry.awaitingClassification && (!entry.intermediate || c.display == "auto")
	case conversationThinking:
		return false
	case conversationTool:
		return false
	case conversationVisual:
		return entry.visual.Kind != visualSkill && entry.visual.Kind != visualAgent && entry.visual.Kind != visualCompaction
	default:
		return true
	}
}

type conversationBlock struct {
	start, end int
	failed     bool
	summary    string
}

// blocks projects history without discarding the entries used by Full and the
// activity inspector. Authored messages mark the boundaries between groups.
func (c conversationModel) blocks(yield func(conversationBlock) bool) {
	for i := 0; i < len(c.entries); {
		entry := c.entries[i]
		if c.display == "auto" && (entry.kind == conversationTool || entry.kind == conversationThinking) {
			end, count, failed, running, missing := i, 0, 0, 0, 0
			var actions []string
			for ; end < len(c.entries); end++ {
				next := c.entries[end]
				if next.kind != entry.kind {
					if next.kind == conversationVisual && !c.shows(next) {
						continue
					}
					break
				}
				count++
				if next.kind == conversationTool && next.state == "Completed" && len(actions) < 3 {
					actions = append(actions, completedAction(next))
				}
				if next.failed {
					failed++
				}
				switch next.state {
				case "Running":
					running++
				case "No result":
					missing++
				}
			}
			summary := "Thought"
			if entry.kind == conversationTool {
				summary = toolGroupSummary(count, failed, running, missing)
				if len(actions) == count {
					summary = strings.Join(actions, " · ")
				} else if count == 1 {
					summary += " · " + toolTarget(entry)
				}
			}
			if !yield(conversationBlock{start: i, end: end, summary: summary, failed: failed > 0}) {
				return
			}
			i = end
			continue
		}
		if c.shows(entry) && !yield(conversationBlock{start: i, end: i + 1}) {
			return
		}
		i++
	}
}

// Include only terminal tool results. A progress stream closing is not a
// successful edit, and shell output alone cannot certify a test outcome.
func (c conversationModel) resultSummary(runID string) string {
	if runID == "" {
		return ""
	}
	calls, failed, writes := 0, 0, 0
	for _, entry := range c.entries {
		if entry.kind != conversationTool || entry.resultRunID != runID {
			continue
		}
		calls++
		if entry.failed {
			failed++
			continue
		}
		switch entry.toolName {
		case "write_file", "edit", "patch":
			writes++
		}
	}
	if calls == 0 {
		return ""
	}
	parts := []string{fmt.Sprintf("Tool calls %d", calls)}
	if writes > 0 {
		parts = append(parts, fmt.Sprintf("Write operations %d", writes))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("Failed %d", failed))
	}
	return strings.Join(parts, " · ")
}

func toolGroupSummary(count, failed, running, missing int) string {
	if count == 1 {
		switch {
		case failed > 0:
			return "Failed"
		case running > 0:
			return "Running"
		case missing > 0:
			return "No result"
		default:
			return "Completed"
		}
	}
	state := fmt.Sprintf("%d calls", count)
	if running > 0 {
		state += fmt.Sprintf(" · %d running", running)
	}
	if failed > 0 {
		state += fmt.Sprintf(" · %d failed", failed)
	}
	if missing > 0 {
		state += fmt.Sprintf(" · %d without result", missing)
	}
	return state
}

func completedAction(entry conversationEntry) string {
	if entry.toolPath != "" {
		switch entry.toolName {
		case "read_file":
			return "Read " + entry.toolPath
		case "write_file":
			return "Wrote " + entry.toolPath
		case "edit":
			return "Edited " + entry.toolPath
		}
	}
	return "Ran " + toolTarget(entry)
}

func toolTarget(entry conversationEntry) string {
	name := activityPreview(entry.toolName)
	if name == "" {
		name = "tool"
	}
	if entry.toolPath != "" {
		return name + "  " + entry.toolPath
	}
	return name
}

func (m model) renderConversationBlock(block conversationBlock) string {
	entry := m.conversation.entries[block.start]
	if block.summary == "" {
		return m.renderEntry(entry)
	}
	style := m.theme().muted
	if block.failed {
		style = m.theme().error
	}
	return "  " + style.Render(ansi.Truncate(block.summary, max(1, m.conversationWidth()-2), "…"))
}

type activityGroupChoice struct {
	block  conversationBlock
	detail string
}

func (c activityGroupChoice) Title() string       { return c.block.summary }
func (c activityGroupChoice) Description() string { return c.detail }
func (c activityGroupChoice) FilterValue() string { return c.Title() + " " + c.Description() }

func (m *model) inspectActivity() {
	var items []list.Item
	for block := range m.conversation.blocks {
		if block.summary == "" {
			continue
		}
		entry := m.conversation.entries[block.start]
		detail := activityPreview(entry.text)
		if entry.kind == conversationTool {
			detail = activityPreview(entry.toolName)
		}
		if entry.observedAt != "" {
			block.summary = entry.observedAt + "  " + block.summary
		}
		items = append(items, activityGroupChoice{block: block, detail: detail})
	}
	slices.Reverse(items)
	if len(items) == 1 {
		m.openActivityGroup(items[0].(activityGroupChoice).block)
	} else if len(items) > 1 {
		m.openSelector("Activity details · newest first", items, m.modelDelegate())
	}
}

func (m *model) openActivityGroup(block conversationBlock) {
	var parts []string
	kind := m.conversation.entries[block.start].kind
	for _, entry := range m.conversation.entries[block.start:block.end] {
		if entry.kind != kind {
			continue
		}
		if kind == conversationTool {
			parts = append(parts, strings.TrimSpace(entry.observedAt+"  "+toolActivity(entry.state, entry.toolName))+"\n"+toolBody(entry, m.contentWidth()-4, true))
		} else {
			parts = append(parts, entry.text)
		}
	}
	m.openPanel(block.summary, strings.Join(parts, "\n\n"))
}

func activityPreview(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return ansi.Truncate(strings.Join(strings.Fields(safeText(line)), " "), 160, "…")
}

func toolActivity(state, name string) string {
	name = activityPreview(name)
	if name == "" {
		name = "tool"
	}
	return state + " · " + name
}

func (m *model) openActivitySetting() tea.Cmd {
	value := m.conversation.display
	field := huh.NewSelect[string]().Key("value").
		Options(
			huh.NewOption("Full     read_file · output and thinking", "full"),
			huh.NewOption("Auto     Read one.go · Edited two.go", "auto"),
			huh.NewOption("Hidden   Running · essential notices", "hidden"),
		).Value(&value)
	form := huh.NewForm(huh.NewGroup(field))
	return m.openForm("Activity display", form, "activity-display", "ui.activity", value)
}

func (m *model) activityCommand(text string) tea.Cmd {
	fields := strings.Fields(text)
	if len(fields) == 1 {
		return m.openActivitySetting()
	}
	if len(fields) == 2 {
		switch fields[1] {
		case "auto", "full", "hidden":
			return m.applySetting("ui.activity", fields[1])
		}
	}
	m.status = "Use /activity [full|auto|hidden]"
	return nil
}
