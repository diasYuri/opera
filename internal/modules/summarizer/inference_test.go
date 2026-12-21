package summarizer

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/diasYuri/y/pkg/agent/agenttest"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/providers"
)

type scriptedEventStream struct {
	events []ai.Event
	idx    int
	closed bool
}

func (s *scriptedEventStream) Next(ctx context.Context) (ai.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.idx >= len(s.events) {
		return nil, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *scriptedEventStream) Close() error {
	s.closed = true
	return nil
}

type scriptedSummarizer struct {
	turns    [][]ai.Event
	requests []providers.StreamRequest
	streams  []*scriptedEventStream
}

func (p *scriptedSummarizer) Stream(_ context.Context, req providers.StreamRequest) (providers.EventStream, error) {
	p.requests = append(p.requests, req)
	idx := len(p.requests) - 1
	if idx >= len(p.turns) {
		return nil, errors.New("unexpected extra summarizer request")
	}
	st := &scriptedEventStream{events: p.turns[idx]}
	p.streams = append(p.streams, st)
	return st, nil
}

func TestConsolidateAcceptsSummaryOver5000Bytes(t *testing.T) {
	const headings = "## L1 — Current objective\nInspect\n## L2 — Work and evidence\nChecked\n## L3 — Outcomes\n"
	full := headings + strings.Repeat("x", 5200-len(headings))
	provider := agenttest.NewScriptProvider(t, agenttest.TextTurn(full))
	summary, err := Consolidate(t.Context(), provider, providers.StreamRequest{Model: ai.Model{ID: "gpt-6-luna", Provider: "openai"}}, 4096, "", []ai.Message{SummaryMessage("prior work")})
	if err != nil || len(summary) <= 5000 || summary != full+"\n" || len(provider.Requests()) != 1 {
		t.Fatalf("expected one complete summary over 5000 bytes, got %d bytes and %v", len(summary), err)
	}
}

func TestConsolidateContextModeDeltaOnlyAndUnicodeOver5000Bytes(t *testing.T) {
	// Multi-byte Unicode summary > 6,000 bytes (Portuguese + CJK + emoji).
	unicodeBody := strings.Repeat("Decisão verificada em seg_aaa111222333 · migração 日本語テスト ✅\n", 90)
	fullSummary := SummaryHeadingDecisions + "\n" + unicodeBody + "\n" + SummaryHeadingOutcomes + "\n- Concluído sem perdas.\n"
	if len(fullSummary) <= 5000 {
		t.Fatalf("test fixture must exceed 5000 bytes, got %d", len(fullSummary))
	}

	prov := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: fullSummary[:2000]},
			ai.TextDelta{Text: fullSummary[2000:]},
			ai.UsageEvent{Usage: ai.Usage{InputTokens: 320, OutputTokens: 900, TotalTokens: 1220}},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}

	var attempts []ConsolidationAttempt
	res, err := ConsolidateContextMode(t.Context(), prov, providers.StreamRequest{Model: ai.Model{ID: "gpt-5", Provider: "openai"}}, ConsolidationInput{
		InputLimit:      4096,
		MaxOutputTokens: 8192,
		Prior: SummaryLayer{
			Markdown: SummaryHeadingDecisions + "\n- Prior verified fact.\n" + SummaryHeadingOutcomes + "\n- Open check.\n",
		},
		DeltaMessages: []ai.Message{
			{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Only this new delta message"}}},
			{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Checked lock failure."}}},
		},
		DeltaSegments: []Segment{
			{ID: "seg_aaa111222333", StartOrdinal: 0, EndOrdinal: 2},
		},
		UnconsumedNotes: []NoteRecord{
			{ID: "note_1_abcd", Author: "root", Scope: "session", Text: "WAL enabled", Revision: 1},
		},
		AllowedSegmentIDs: map[string]bool{"seg_aaa111222333": true},
		OnAttempt: func(a ConsolidationAttempt) {
			attempts = append(attempts, a)
		},
	})
	if err != nil {
		t.Fatalf("ConsolidateContextMode failed: %v", err)
	}
	if len(res.Summary.Content()) <= 5000 {
		t.Fatalf("expected Unicode summary > 5000 bytes, got %d", len(res.Summary.Content()))
	}
	if !strings.Contains(res.Summary.Content(), "日本語テスト ✅") {
		t.Fatal("expected multi-byte Unicode content to be preserved intact")
	}
	if res.Attempts != 1 || len(attempts) != 1 || res.InputTokens != 320 || res.OutputTokens != 900 || res.TotalTokens != 1220 {
		t.Fatalf("unexpected accounting: res=%+v attempts=%+v", res, attempts)
	}
	if len(res.ReferencedSegments) != 1 || res.ReferencedSegments[0] != "seg_aaa111222333" {
		t.Fatalf("expected seg_aaa111222333 in ReferencedSegments, got %+v", res.ReferencedSegments)
	}
	// Verify prompt sent to model includes prior summary + delta + attributed note.
	if len(prov.requests) != 1 || len(prov.requests[0].Context.Messages) != 1 {
		t.Fatalf("expected 1 consolidation request, got %d", len(prov.requests))
	}
	sent := prov.requests[0].Context.Messages[0].Content[0].Text
	if !strings.Contains(sent, "Prior verified fact.") || !strings.Contains(sent, "Only this new delta message") || !strings.Contains(sent, "WAL enabled") {
		t.Fatalf("expected prior + delta + note in consolidation input, got:\n%s", sent)
	}
}

func TestConsolidateContextModeFragmentsOversizedSingleEvidenceWithChunkMarkers(t *testing.T) {
	hugeText := strings.Repeat("linha de log com acentuação SQLITE_BUSY ", 260)
	origMsg := ai.Message{
		Role: ai.RoleToolResult,
		ToolResult: &ai.ToolResult{
			ToolCallID: "call_huge",
			ToolName:   "run_command",
			Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: hugeText}},
		},
	}
	assistantCall := ai.Message{
		Role:      ai.RoleAssistant,
		ToolCalls: []ai.ToolCall{{ID: "call_huge", Name: "run_command", Arguments: []byte(`{"cmd":"go test"}`)}},
	}
	delta := []ai.Message{assistantCall, origMsg}
	snapshotBefore := origMsg.ToolResult.Content[0].Text

	validOut := SummaryHeadingDecisions + "\n- Observed SQLITE_BUSY in seg_huge001122.\n" + SummaryHeadingOutcomes + "\n- Pending fix.\n"
	// Supply enough scripted turns for multi-chunk folding.
	turns := make([][]ai.Event, 12)
	for i := range turns {
		turns[i] = []ai.Event{
			ai.TextDelta{Text: validOut},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}
	}
	prov := &scriptedSummarizer{turns: turns}

	res, err := ConsolidateContextMode(t.Context(), prov, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:        900, // Small input limit forces fragmenting the oversized single group.
		DeltaMessages:     delta,
		DeltaSegments:     []Segment{{ID: "seg_huge001122", StartOrdinal: 0, EndOrdinal: 2}},
		AllowedSegmentIDs: map[string]bool{"seg_huge001122": true},
	})
	if err != nil {
		t.Fatalf("expected fragmented consolidation to succeed, got %v", err)
	}
	if res.ChunkCount < 2 || len(prov.requests) < 2 {
		t.Fatalf("expected oversized evidence to split into >= 2 chunks, got chunks=%d reqs=%d", res.ChunkCount, len(prov.requests))
	}
	firstPayload := prov.requests[0].Context.Messages[0].Content[0].Text
	if !strings.Contains(firstPayload, "[chunk 1/") || !strings.Contains(firstPayload, "of seg_huge001122]") {
		t.Fatalf("expected explicit [chunk 1/N of seg_huge001122] marker, got:\n%s", firstPayload[:min(len(firstPayload), 400)])
	}
	// Original durable message must NEVER be mutated.
	if origMsg.ToolResult.Content[0].Text != snapshotBefore {
		t.Fatal("original durable message was mutated during oversized chunking")
	}
}

func TestConsolidateContextModeFailsWithoutStopEventAndPublishesNothing(t *testing.T) {
	prov := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: SummaryHeadingDecisions + "\n- Partial\n" + SummaryHeadingOutcomes + "\n- Cutoff"},
			// EOF without StopEvent!
		}},
	}
	res, err := ConsolidateContextMode(t.Context(), prov, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:    4096,
		DeltaMessages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hello"}}}},
	})
	if !errors.Is(err, ErrSummaryIncomplete) {
		t.Fatalf("expected ErrSummaryIncomplete when stream ends without StopEvent, got %v", err)
	}
	if res.Summary.Content() != "" {
		t.Fatalf("must never publish partial summary on missing StopEvent, got %q", res.Summary.Content())
	}
	if res.Attempts != 1 {
		t.Fatalf("expected failed attempt to be accounted for, got attempts=%d", res.Attempts)
	}
}

func TestConsolidateContextModeLocalRunawayCapAndRetryAccounting(t *testing.T) {
	// Simulates OpenAI subscription adapter stripping max_output_tokens: provider
	// streams runaway deltas ignoring requested MaxTokens.
	runawayTurn := []ai.Event{
		ai.TextDelta{Text: SummaryHeadingDecisions + "\n"},
		ai.TextDelta{Text: strings.Repeat("runaway output token flood ", 200)},
		ai.TextDelta{Text: strings.Repeat("more runaway output ", 200)},
		ai.StopEvent{Reason: ai.StopReasonStop},
	}
	tightRetryTurn := []ai.Event{
		ai.TextDelta{Text: SummaryHeadingDecisions + "\n- Tight retry decision.\n" + SummaryHeadingOutcomes + "\n- Settled.\n"},
		ai.UsageEvent{Usage: ai.Usage{InputTokens: 150, OutputTokens: 30, TotalTokens: 180}},
		ai.StopEvent{Reason: ai.StopReasonStop},
	}

	// Case 1: First attempt runs away (local cap cancels stream), single tight retry succeeds, both attempts accounted.
	prov1 := &scriptedSummarizer{turns: [][]ai.Event{runawayTurn, tightRetryTurn}}
	var recorded []ConsolidationAttempt
	res, err := ConsolidateContextMode(t.Context(), prov1, providers.StreamRequest{Model: ai.Model{ID: "gpt-5-sub"}}, ConsolidationInput{
		InputLimit:      4096,
		MaxOutputTokens: 120,
		DeltaMessages:   []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Investigate lock"}}}},
		OnAttempt:       func(a ConsolidationAttempt) { recorded = append(recorded, a) },
	})
	if err != nil {
		t.Fatalf("expected tight retry to recover cleanly, got %v", err)
	}
	if res.Attempts != 2 || len(recorded) != 2 || recorded[0].Retry || !recorded[1].Retry {
		t.Fatalf("expected 2 accounted attempts (initial + retry), got res.Attempts=%d recorded=%+v", res.Attempts, recorded)
	}
	if !errors.Is(recorded[0].Err, ErrSummaryRunawayOutput) {
		t.Fatalf("expected first attempt error ErrSummaryRunawayOutput, got %v", recorded[0].Err)
	}
	if !prov1.streams[0].closed {
		t.Fatal("expected runaway stream to be closed cleanly")
	}

	// Case 2: Both initial attempt and tight retry run away -> fails with ErrSummaryRunawayOutput and zero partial summary.
	prov2 := &scriptedSummarizer{turns: [][]ai.Event{runawayTurn, runawayTurn}}
	res2, err2 := ConsolidateContextMode(t.Context(), prov2, providers.StreamRequest{Model: ai.Model{ID: "gpt-5-sub"}}, ConsolidationInput{
		InputLimit:      4096,
		MaxOutputTokens: 120,
		DeltaMessages:   []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Investigate lock"}}}},
	})
	if !errors.Is(err2, ErrSummaryRunawayOutput) {
		t.Fatalf("expected ErrSummaryRunawayOutput after failed retry, got %v", err2)
	}
	if res2.Summary.Content() != "" || res2.Attempts != 2 {
		t.Fatalf("expected empty summary and 2 accounted attempts, got summary=%q attempts=%d", res2.Summary.Content(), res2.Attempts)
	}
}

func TestConsolidateContextModeRejectsUnauthorizedSegmentReferenceAndNoNetGain(t *testing.T) {
	// Unauthorized/fabricated seg_<12 hex> citation MUST be rejected.
	fabricated := SummaryHeadingDecisions + "\n- Checked seg_aaaa00000001 and fabricated seg_bbbb99999999.\n" + SummaryHeadingOutcomes + "\n- Done.\n"
	prov := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: fabricated},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	res, err := ConsolidateContextMode(t.Context(), prov, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:        4096,
		DeltaMessages:     []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Check seg"}}}},
		AllowedSegmentIDs: map[string]bool{"seg_aaaa00000001": true},
	})
	if !errors.Is(err, ErrUnauthorizedReference) {
		t.Fatalf("expected ErrUnauthorizedReference for fabricated seg_bbbb99999999, got %v", err)
	}
	if res.Summary.Content() != "" {
		t.Fatal("must not publish summary containing unauthorized segment reference")
	}

	// Non-hex prose identifier like seg_fault must NOT trigger ErrUnauthorizedReference.
	prose := SummaryHeadingDecisions + "\n- Fixed seg_fault in parser (seg_aaaa00000001).\n" + SummaryHeadingOutcomes + "\n- Done.\n"
	provProse := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: prose},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	if _, err := ConsolidateContextMode(t.Context(), provProse, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:        4096,
		DeltaMessages:     []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: strings.Repeat("Check seg_fault parser issue. ", 20)}}}},
		AllowedSegmentIDs: map[string]bool{"seg_aaaa00000001": true},
	}); err != nil {
		t.Fatalf("expected prose mentioning seg_fault to be allowed, got %v", err)
	}

	// Net gain rejection when summary is larger than replaced tokens.
	bloated := SummaryHeadingDecisions + "\n" + strings.Repeat("verbose explanation ", 40) + "\n" + SummaryHeadingOutcomes + "\n- More words.\n"
	prov2 := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: bloated},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	_, err2 := ConsolidateContextMode(t.Context(), prov2, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:     4096,
		DeltaMessages:  []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "hi"}}}},
		BeforeTokens:   20,
		EnforceNetGain: true,
	})
	if !errors.Is(err2, ErrSummaryNoNetGain) {
		t.Fatalf("expected ErrSummaryNoNetGain when output exceeds BeforeTokens, got %v", err2)
	}
}

func TestPackDeltaChunksReservesRetryPromptOverhead(t *testing.T) {
	counter := NewLocalCounter("gpt-5", DefaultBudgetPolicy())
	baseReq := providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}
	priorText := "Prior summary."

	probe := baseReq
	probe.Context.Messages = []ai.Message{buildConsolidationPromptMessage(priorText, "")}
	probe.Context.SystemPrompt = contextModeInstructions + contextModeNormalLength
	normalOverhead := counter.CountContext(probe.Context)
	probe.Context.SystemPrompt = contextModeInstructions + contextModeRetryLength
	retryOverhead := counter.CountContext(probe.Context)
	if retryOverhead <= normalOverhead {
		t.Fatalf("expected retryOverhead (%d) > normalOverhead (%d) to validate reservation", retryOverhead, normalOverhead)
	}

	// Pick an inputLimit where a single unit fits normalOverhead + 32, but exceeds retryOverhead + 32.
	available := int64(80)
	inputLimit := retryOverhead + 32 + available
	unitText := strings.Repeat("deltaword ", 35)
	unit := deltaEvidenceUnit{tokens: counter.CountText(unitText), text: unitText}
	if unit.tokens <= available {
		t.Fatalf("expected unit.tokens (%d) > available (%d) for chunk split check", unit.tokens, available)
	}
	chunks, err := packDeltaChunks([]deltaEvidenceUnit{unit}, baseReq, priorText, inputLimit, counter)
	if err != nil {
		t.Fatalf("packDeltaChunks: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected unit to be split into >= 2 chunks under retry overhead, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		retryProbe := baseReq
		retryProbe.Context.SystemPrompt = contextModeInstructions + contextModeRetryLength
		retryProbe.Context.Messages = []ai.Message{buildConsolidationPromptMessage(priorText, chunk)}
		if got := counter.CountContext(retryProbe.Context); got > inputLimit {
			t.Fatalf("chunk %d under retry prompt exceeded inputLimit: got=%d limit=%d", i, got, inputLimit)
		}
	}
}

func TestSummarizerPromptsEnforceTextOnlyNoToolsAndCorrectionPriority(t *testing.T) {
	for _, tc := range []struct {
		name           string
		prompt         string
		wantSubstrings []string
	}{
		{
			name:   "context_mode_normal",
			prompt: contextModeInstructions + contextModeNormalLength,
			wantSubstrings: []string{
				"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools",
				"user corrections",
				"errors and their fixes",
				"<analysis>...</analysis>",
				"REMINDER: Plain text only — do NOT call any tools.",
			},
		},
		{
			name:   "context_mode_retry",
			prompt: contextModeInstructions + contextModeRetryLength,
			wantSubstrings: []string{
				"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools",
				"Skip <analysis>",
				"user corrections",
				"errors and fixes",
				"REMINDER: Plain text only — do NOT call any tools.",
			},
		},
		{
			name:   "legacy_normal",
			prompt: instructions + normalLength,
			wantSubstrings: []string{
				"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools",
				"user corrections",
				"errors and their fixes",
				"<analysis>...</analysis>",
				"REMINDER: Plain text only — do NOT call any tools.",
			},
		},
		{
			name:   "legacy_retry",
			prompt: instructions + retryLength,
			wantSubstrings: []string{
				"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools",
				"Skip <analysis>",
				"user corrections",
				"errors and fixes",
				"REMINDER: Plain text only — do NOT call any tools.",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(tc.prompt, want) {
					t.Errorf("%s prompt missing %q", tc.name, want)
				}
			}
		})
	}
}

func TestConsolidateStripsAnalysisScratchpadAndRejectsUnclosedBlock(t *testing.T) {
	// Context Mode: leading <analysis>...</analysis> is stripped before heading
	// validation, segment reference validation, and storage, while literal
	// mentions of <analysis> inside the Markdown body are preserved.
	contextOutput := "<analysis>\nCheck chronology; ignore draft seg_deadbeef1234.\n</analysis>\n\n" +
		SummaryHeadingDecisions + "\n- Fixed parser handling of <analysis> tag in seg_aaaa00000001.\n" +
		SummaryHeadingOutcomes + "\n- Verified with go test.\n"
	prov := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: contextOutput},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	res, err := ConsolidateContextMode(t.Context(), prov, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:        4096,
		DeltaMessages:     []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Fix tag parser"}}}},
		AllowedSegmentIDs: map[string]bool{"seg_aaaa00000001": true},
	})
	if err != nil {
		t.Fatalf("ConsolidateContextMode with <analysis> scratchpad failed: %v", err)
	}
	got := res.Summary.Content()
	if !strings.HasPrefix(got, SummaryHeadingDecisions+"\n") {
		t.Fatalf("expected stripped summary to start with %q, got:\n%s", SummaryHeadingDecisions, got)
	}
	if strings.Contains(got, "seg_deadbeef1234") || strings.Contains(got, "</analysis>") {
		t.Fatalf("expected leading <analysis> scratchpad to be completely stripped, got:\n%s", got)
	}
	if !strings.Contains(got, "handling of <analysis> tag") {
		t.Fatalf("expected literal <analysis> mention inside body to be preserved, got:\n%s", got)
	}

	// Unclosed <analysis> block must fail heading validation and publish nothing.
	unclosed := "<analysis>\nStill drafting...\n" + SummaryHeadingDecisions + "\n- Draft\n" + SummaryHeadingOutcomes + "\n- Draft\n"
	provUnclosed := &scriptedSummarizer{
		turns: [][]ai.Event{{
			ai.TextDelta{Text: unclosed},
			ai.StopEvent{Reason: ai.StopReasonStop},
		}},
	}
	resUnclosed, errUnclosed := ConsolidateContextMode(t.Context(), provUnclosed, providers.StreamRequest{Model: ai.Model{ID: "gpt-5"}}, ConsolidationInput{
		InputLimit:    4096,
		DeltaMessages: []ai.Message{{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Draft"}}}},
	})
	if !errors.Is(errUnclosed, ErrSummaryInvalidFormat) {
		t.Fatalf("expected ErrSummaryInvalidFormat for unclosed <analysis>, got %v", errUnclosed)
	}
	if resUnclosed.Summary.Content() != "" {
		t.Fatalf("must not publish summary for unclosed <analysis>, got %q", resUnclosed.Summary.Content())
	}

	// Legacy Consolidate also strips leading <analysis>...</analysis> cleanly.
	legacyOut := "<analysis>\nReviewed user correction and fix.\n</analysis>\n\n" +
		"## L1 — Current objective\nShip fix\n" +
		"## L2 — Work and evidence\nFixed race in worker.go\n" +
		"## L3 — Outcomes\nTests pass"
	legacyProv := agenttest.NewScriptProvider(t, agenttest.TextTurn(legacyOut))
	legacySummary, err := Consolidate(t.Context(), legacyProv, providers.StreamRequest{Model: ai.Model{ID: "gpt-5", Provider: "openai"}}, 4096, "", []ai.Message{SummaryMessage("prior work")})
	if err != nil {
		t.Fatalf("legacy Consolidate with <analysis> scratchpad failed: %v", err)
	}
	if !strings.HasPrefix(legacySummary, "## L1 — Current objective\n") || strings.Contains(legacySummary, "<analysis>") {
		t.Fatalf("expected legacy summary without <analysis> scratchpad, got:\n%s", legacySummary)
	}
}
