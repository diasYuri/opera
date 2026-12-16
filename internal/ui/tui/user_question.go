package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type questionAnswerer interface {
	AnswerQuestion(string, string, []execution.UserQuestionAnswer) error
}

type questionFlow struct {
	runID, toolCallID string
	questions         []execution.UserQuestion
	index             int
	selected          []int
	answers           []execution.UserQuestionAnswer
	notes             []string
	input             textarea.Model
	focusInput        bool
}

func newQuestionFlow(runID string, data json.RawMessage) *questionFlow {
	var payload struct {
		ToolCall struct {
			ID        string          `json:"id"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"tool_call"`
	}
	if json.Unmarshal(data, &payload) != nil || payload.ToolCall.ID == "" {
		return nil
	}
	var input struct {
		Questions []execution.UserQuestion `json:"questions"`
	}
	if json.Unmarshal(payload.ToolCall.Arguments, &input) != nil || len(input.Questions) == 0 {
		return nil
	}
	flow := &questionFlow{runID: runID, toolCallID: payload.ToolCall.ID, questions: input.Questions, selected: make([]int, len(input.Questions)), answers: make([]execution.UserQuestionAnswer, len(input.Questions)), notes: make([]string, len(input.Questions)), input: textarea.New()}
	flow.input.Placeholder = "Add details or type a custom answer…"
	flow.input.ShowLineNumbers = false
	flow.input.SetHeight(2)
	return flow
}

func (m *model) openUserQuestion(event *execution.Event) {
	if event == nil || event.Type != "tool_started" || event.Tool != "user_question" {
		return
	}
	flow := newQuestionFlow(event.RunID, event.Data)
	if flow == nil {
		return
	}
	flow.input.SetStyles(m.composer.editor.Styles())
	m.question = flow
	m.status = questionWaiting
	m.resize()
}

const questionWaiting = "Opera is waiting for your answer"

func (m model) questionView(budget int) string {
	q := m.question
	t := m.theme()
	item := q.questions[q.index]
	selected := q.selected[q.index]
	width := m.contentWidth()
	options := append([]execution.UserQuestionOption(nil), item.Options...)
	options = append(options, execution.UserQuestionOption{Label: "None of the above", Description: "Tab to write your own answer"})

	hint := "↑↓ choose · Enter answer · Tab notes"
	if len(q.questions) > 1 {
		hint += " · ←→ questions"
	}
	hint += " · Esc interrupt"
	if ansi.StringWidth(hint) > width {
		hint = "↑↓ · Enter answer · Tab · Esc"
		if len(q.questions) > 1 {
			hint = "↑↓ ←→ · Enter · Tab · Esc"
		}
	}
	if q.focusInput {
		hint = "Enter save notes · Esc discard"
	}
	var footer []string
	if q.focusInput {
		footer = strings.Split(q.input.View(), "\n")
		if len(footer) >= budget {
			return strings.Join(footer[:budget], "\n")
		}
	}
	if budget-len(footer) >= 3 {
		footer = append(footer, t.muted.Render(ansi.Truncate(hint, width, "…")))
	}
	budget -= len(footer)

	var rows []string
	if budget >= 3 {
		rows = append(rows, t.accent.Bold(true).Render(fmt.Sprintf("Question %d/%d", q.index+1, len(q.questions))))
	}
	if budget >= 2 {
		rows = append(rows, questionLines(safeText(item.Question), width, min(3, budget-len(rows)-1))...)
	}
	// Keep the selection in view when the terminal cannot fit every option.
	visible := min(len(options), budget-len(rows))
	detailRows := budget - len(rows) - visible
	start := max(0, selected-visible+1)
	for i := start; i < start+visible; i++ {
		option := options[i]
		marker, style := "  ", t.text
		if i == selected {
			marker, style = "› ", t.accent.Bold(true)
		}
		label := fmt.Sprintf("%s%d. %s", marker, i+1, strings.Join(strings.Fields(safeText(option.Label)), " "))
		rows = append(rows, style.Render(ansi.Truncate(label, width, "…")))
		if i == selected && !q.focusInput && width > 8 && detailRows > 0 {
			detail := strings.TrimSpace(safeText(option.Description))
			if detail != "" {
				for _, line := range questionLines(detail, width-5, min(2, detailRows)) {
					rows = append(rows, "     "+t.muted.Render(line))
				}
			}
		}
	}
	return strings.Join(append(rows, footer...), "\n")
}

func questionLines(text string, width, limit int) []string {
	lines := strings.Split(ansi.Wrap(text, width, " "), "\n")
	if len(lines) > limit {
		lines[limit-1] = ansi.Truncate(lines[limit-1]+"…", width, "…")
		lines = lines[:limit]
	}
	return lines
}

func (m model) updateQuestionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	q := m.question
	if q == nil {
		return m, nil, false
	}
	if q.focusInput {
		switch msg.String() {
		case "tab", "enter":
			q.notes[q.index] = strings.TrimSpace(q.input.Value())
			q.focusInput = false
			q.input.Blur()
			m.resize()
			return m, nil, true
		case "esc":
			q.focusInput = false
			q.input.Blur()
			m.resize()
			return m, nil, true
		default:
			var cmd tea.Cmd
			q.input, cmd = q.input.Update(msg)
			return m, cmd, true
		}
	}
	options := len(q.questions[q.index].Options) + 1
	switch msg.String() {
	case "up", "k":
		q.selected[q.index] = (q.selected[q.index] + options - 1) % options
	case "down", "j":
		q.selected[q.index] = (q.selected[q.index] + 1) % options
	case "left":
		if q.index > 0 {
			q.index--
		}
	case "right":
		if q.index+1 < len(q.questions) {
			q.index++
		}
	case "tab":
		q.focusInput = true
		q.input.SetValue(q.notes[q.index])
		q.input.Focus()
	case "enter":
		question := q.questions[q.index]
		optionIndex := q.selected[q.index]
		answer := execution.UserQuestionAnswer{Question: question.Question, Notes: q.notes[q.index]}
		if optionIndex < len(question.Options) {
			answer.Option = question.Options[optionIndex].Label
		}
		if optionIndex == len(question.Options) {
			answer.Text = q.notes[q.index]
			answer.Notes = ""
		}
		q.answers[q.index] = answer
		if q.index+1 < len(q.questions) {
			q.index++
		} else {
			answerer, ok := m.service.(questionAnswerer)
			if !ok {
				m.status = "Question input is unavailable"
				return m, nil, true
			}
			if err := answerer.AnswerQuestion(q.runID, q.toolCallID, q.answers); err != nil {
				m.status = summarizeError(err.Error())
				m.lastError = err.Error()
				return m, nil, true
			}
			m.question = nil
			m.status = "Answer sent to Opera"
			m.resize()
		}
	case "esc":
		m.question = nil
		if m.run.stream != nil {
			m.status = "Interrupting execution…"
			m.resize()
			return m, m.run.cancelRun(), true
		}
	case "ctrl+c", "ctrl+d":
		return m, nil, false
	default:
		return m, nil, true
	}
	m.resize()
	return m, nil, true
}
