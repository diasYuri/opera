package summarizer

import (
	"errors"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

func TestConsolidateBoundsRetriesAndReservesFinalNewline(t *testing.T) {
	const headings = "## L1 — Current objective\nInspect\n## L2 — Work and evidence\nChecked\n## L3 — Outcomes\n"
	full := headings + strings.Repeat("x", MemoryTokens-len(headings))
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn(full), agenttest.TextTurn(full))
	summary, err := Consolidate(t.Context(), provider, providers.StreamRequest{Model: ai.Model{ID: "gpt-6-luna", Provider: "openai"}}, 4096, "", []ai.Message{SummaryMessage("prior work")})
	if !errors.Is(err, errSummaryTooLong) || summary != "" || len(provider.Requests()) != 2 {
		t.Fatalf("expected two attempts and no partial summary, got %d bytes and %v", len(summary), err)
	}
}
