package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diasYuri/opera/internal/modules/execution"
)

type footerModel struct {
	branch           string
	branchGeneration uint64
	usageGeneration  uint64
	updates          chan usageMsg
	usage            execution.ContextUsage
}

type branchLabelMsg struct {
	generation uint64
	label      string
}

func (m model) readBranch() tea.Cmd {
	reader, ok := m.service.(interface {
		GitBranch(context.Context, string) string
	})
	if !ok || m.workspaceRoot == "" {
		return nil
	}
	ctx, root, generation := m.ctx, m.workspaceRoot, m.footer.branchGeneration
	return func() tea.Msg {
		return branchLabelMsg{generation, reader.GitBranch(ctx, root)}
	}
}

type usageMsg struct {
	generation uint64
	usage      execution.ContextUsage
}

func (m model) nextUsage() tea.Cmd {
	ctx, updates := m.ctx, m.footer.updates
	return func() tea.Msg {
		select {
		case msg := <-updates:
			return msg
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *model) resetUsage() {
	// Backstage can finish measuring after the foreground stream has closed.
	m.footer.usageGeneration++
	m.footer.usage = execution.ContextUsage{}
}

func tokenCount(n int64) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1000), ".0") + "k"
}

func footerRow(left, right string, width int) string {
	if right == "" {
		return ansi.Truncate(left, width, "…")
	}
	gap := width - ansi.StringWidth(left) - ansi.StringWidth(right)
	return ansi.Truncate(left+strings.Repeat(" ", max(1, gap))+right, width, "…")
}

func (m model) sessionLine() string {
	t, width := m.theme(), m.contentWidth()
	name := strings.TrimPrefix(m.modelName, m.provider+"/")
	name = strings.Join(strings.Fields(safeText(name)), " ")
	if name == "" {
		name = "No model"
	}
	effort := strings.Join(strings.Fields(safeText(m.reasoningLevel)), " ")
	if effort == "" {
		effort = "—"
	}
	suffix := " " + t.muted.Render(effort)
	if m.runtimeMode != "" && m.runtimeMode != execution.RuntimeModeDefault {
		if mode, err := execution.ResolveRuntimeMode(m.runtimeMode); err == nil {
			suffix += t.muted.Render(" · ") + t.info.Render(strings.ToLower(mode.Name))
		}
	}
	usage := m.footer.usage
	count := "—"
	if usage.InputTokens > 0 || usage.ContextTokens > 0 {
		prefix := "~"
		if !usage.Estimated && usage.CounterVersion != "" {
			prefix = ""
		}
		count = prefix + tokenCount(usage.InputTokens)
	}
	available := width - ansi.StringWidth(name) - ansi.StringWidth(suffix) - 2
	tokens := count + " tokens"
	if usage.Estimated && (usage.InputTokens > 0 || usage.ContextTokens > 0) {
		fullEst := count + " / " + tokenCount(usage.ContextTokens) + " tokens est."
		medEst := count + " tokens est."
		shortEst := count + " est."
		switch {
		case usage.ContextTokens > 0 && ansi.StringWidth(fullEst)+2 <= available:
			tokens = fullEst
		case ansi.StringWidth(medEst) <= available:
			tokens = medEst
		case ansi.StringWidth(shortEst) <= available:
			tokens = shortEst
		default:
			tokens = count
		}
	} else if full := count + " / " + tokenCount(usage.ContextTokens) + " tokens"; usage.ContextTokens > 0 && ansi.StringWidth(full)+2 <= available {
		tokens = full
	} else if ansi.StringWidth(tokens) > available {
		tokens = count
	}
	budget := width - ansi.StringWidth(suffix) - ansi.StringWidth(tokens) - 1
	if budget < 1 {
		tokens = ""
		budget = width - ansi.StringWidth(suffix)
	}
	left := t.model.Render(ansi.Truncate(name, max(1, budget), "…")) + suffix
	return footerRow(left, t.muted.Render(tokens), width)
}

func (m model) projectLine(hint string) string {
	width, t := m.contentWidth(), m.theme()
	path := m.workspaceRoot
	if path == "" {
		path = m.workspace
	}
	if m.homeDir != "" {
		if path == m.homeDir {
			path = "~"
		} else if rest, ok := strings.CutPrefix(path, m.homeDir+string(filepath.Separator)); ok {
			path = "~" + string(filepath.Separator) + rest
		}
	}
	path = strings.ReplaceAll(safeText(path), "\n", " ")
	branch := strings.ReplaceAll(safeText(m.footer.branch), "\n", " ")
	// Keep the final directory and branch visible before secondary shortcuts.
	reserve := min(12, ansi.StringWidth(m.workspace)+2)
	if branch != "" {
		reserve += min(14, ansi.StringWidth(branch)+3)
	}
	limit := max(0, width-min(reserve, width/2)-2)
	if ansi.StringWidth(hint) > limit || width < 48 {
		switch {
		case m.run.stream != nil && strings.Contains(hint, "Esc cancel"):
			hint = "Esc cancel"
		case hint == "/help shortcuts":
			hint = "/help"
		case strings.HasPrefix(hint, "/login connect"):
			hint = "/login · /help"
		}
	}
	hint = m.renderHelpLine(hint, limit)
	budget := width - ansi.StringWidth(hint)
	if hint != "" {
		budget -= 2
	}
	label := ""
	if branch != "" && budget >= 5 {
		branch = ansi.Truncate(branch, max(1, budget-3-min(budget/2, ansi.StringWidth(path))), "…")
		label = t.muted.Render(" (") + t.text.Render(branch) + t.muted.Render(")")
		budget -= ansi.StringWidth(label)
	}
	if cut := ansi.StringWidth(path) - budget; cut > 0 {
		path = ansi.TruncateLeft(path, cut+1, "…")
	}
	return footerRow(t.muted.Render(path)+label, hint, width)
}
