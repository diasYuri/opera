package summarizer

import (
	"strings"
	"testing"
	"time"
)

func TestRenderContextModeMessageOrderOriginAndAuthorizedIndex(t *testing.T) {
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/repo", SessionID: "sess_1"},
		Version:       5,
		Boundary:      ManifestBoundary{PrefixCount: 12, TailStart: 12},
		Rules: []RuleEntry{
			{
				ID:              "rule_a1b2c3",
				Quote:           "Sempre preservar migrações SQLite.",
				Text:            "Sempre preservar migrações SQLite.",
				Origin:          OriginHumanPrompt,
				MessageIndex:    0,
				OriginOrdinal:   0,
				OriginSegmentID: "seg_001",
				Scope:           RuleScopeSession,
				Status:          RuleStatusActive,
			},
		},
		Task: TaskState{
			TaskID:               "t_2",
			Objective:            "Corrigir lock na migração SQLite",
			Status:               "in_progress",
			Attempt:              2,
			AcceptanceCriteria:   []string{"Testes concorrentes passando"},
			FailureOrUncertainty: "SQLITE_BUSY sob corrida",
			NextStep:             "Validar busy_timeout",
			EvidenceRefs:         []string{"seg_001", "seg_unauthorized"},
		},
		Summary: SummaryLayer{
			Markdown: SummaryHeadingDecisions + "\n- Mantido single-writer em seg_001.\n" + SummaryHeadingOutcomes + "\n- Validar teste.\n",
		},
		SegmentIDs: []string{"seg_001", "seg_002"},
	}
	entries := []IndexEntry{
		{SegmentID: "seg_001", Title: "migração SQLite · falha de lock", StartOrdinal: 0, EndOrdinal: 6, CreatedAt: now},
		{SegmentID: "seg_002", Title: "diagnóstico do store", StartOrdinal: 6, EndOrdinal: 12, CreatedAt: now},
	}

	msg, stats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest:           manifest,
		IndexEntries:       entries,
		QueryTerms:         []string{"sqlite", "lock"},
		ReadToolAuthorized: true,
		ScopeLabel:         "root_shared",
	})
	if stats.IsEmpty || !stats.HasRules || !stats.HasTask || !stats.HasIndex || !stats.HasSummary {
		t.Fatalf("expected all 4 layers rendered, got stats=%+v", stats)
	}
	if stats.Mode != ModeFull {
		t.Fatalf("expected ModeFull, got %s", stats.Mode)
	}

	// Verify OriginContextMode tagging via provenance classifier (never human speech!).
	if origin := ClassifyMessage(0, msg, ClassificationContext{}); origin != OriginContextMode {
		t.Fatalf("expected OriginContextMode classification, got %s", origin)
	}
	env, ok := ParseOriginEnvelope(msg)
	if !ok || env.Origin != OriginContextMode || env.Version != 1 || env.Revision != 5 || env.Scope != "root_shared" {
		t.Fatalf("unexpected OriginEnvelope: ok=%v env=%+v", ok, env)
	}

	text := msg.Content[0].Text
	// Strict layer order: 3a -> 3b -> 3c -> 4.
	posRules := strings.Index(text, "## Context Mode · Rules")
	posTask := strings.Index(text, "## Context Mode · Task")
	posIndex := strings.Index(text, "## Context Mode · Index")
	posSummary := strings.Index(text, "## Context Summarized")
	if posRules < 0 || posTask <= posRules || posIndex <= posTask || posSummary <= posIndex {
		t.Fatalf("layers out of strict 3a->3b->3c->4 order: rules=%d task=%d index=%d summary=%d\n%s",
			posRules, posTask, posIndex, posSummary, text)
	}
	if !strings.Contains(text, "<context_mode_state") || !strings.Contains(text, "</context_mode_state>") {
		t.Fatal("expected delimited <context_mode_state> tags")
	}
	if !strings.Contains(text, "session_context_read") {
		t.Fatal("expected session_context_read hint when ReadToolAuthorized == true")
	}
	if strings.Contains(text, "seg_unauthorized") {
		t.Fatal("unauthorized segment reference must be filtered from Task evidence refs")
	}
}

func TestRenderContextModeOmitsIndexAndSummaryBeforeFirstCompaction(t *testing.T) {
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/repo", SessionID: "sess_fresh"},
		Version:       1,
		Rules: []RuleEntry{
			{ID: "rule_1", Quote: "Always write Go tests.", Origin: OriginHumanPrompt, Scope: RuleScopeSession, Status: RuleStatusActive},
		},
		Task: TaskState{
			Objective: "Add Context Mode layers",
			Status:    "in_progress",
		},
	}

	msg, stats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest:           manifest,
		ReadToolAuthorized: true,
	})
	if stats.IsEmpty || !stats.HasRules || !stats.HasTask {
		t.Fatalf("expected Rules and Task rendered before first compaction, got %+v", stats)
	}
	if stats.HasIndex || stats.HasSummary {
		t.Fatalf("expected Index and Summary omitted when no prefix archived, got %+v", stats)
	}
	text := msg.Content[0].Text
	if strings.Contains(text, "## Context Mode · Index") || strings.Contains(text, "## Context Summarized") || strings.Contains(text, "session_context_read") {
		t.Fatalf("must omit index, summary, and read tool hint when no archived prefix exists:\n%s", text)
	}
}

func TestRenderContextModeHidesToolHintAndIndexWhenReadToolUnauthorized(t *testing.T) {
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/repo", SessionID: "sess_legacy"},
		Version:       2,
		Boundary:      ManifestBoundary{PrefixCount: 6, TailStart: 6},
		Task:          TaskState{Objective: "Update config.toml", EvidenceRefs: []string{"seg_hidden1"}},
		Summary:       SummaryLayer{Markdown: SummaryHeadingDecisions + "\n- Checked seg_hidden1.\n" + SummaryHeadingOutcomes + "\n- Done.\n"},
		SegmentIDs:    []string{"seg_hidden1"},
	}
	entries := []IndexEntry{{SegmentID: "seg_hidden1", Title: "early work", StartOrdinal: 0, EndOrdinal: 6}}

	msg, stats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest:           manifest,
		IndexEntries:       entries,
		ReadToolAuthorized: false,
	})
	if stats.HasIndex {
		t.Fatal("must not render Index layer when ReadToolAuthorized == false")
	}
	text := msg.Content[0].Text
	if strings.Contains(text, "session_context_read") {
		t.Fatalf("must never advertise session_context_read when unauthorized:\n%s", text)
	}
	if strings.Contains(text, "seg_hidden1") {
		t.Fatalf("must never advertise inaccessible segment IDs when ReadToolAuthorized == false:\n%s", text)
	}
}

func TestRenderContextModeProgressiveBudgetShedding(t *testing.T) {
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	segIDs := make([]string, 10)
	entries := make([]IndexEntry, 10)
	for i := range 10 {
		id := FormatSegmentID("scope", i*2, i*2+2, "dig")
		segIDs[i] = id
		entries[i] = IndexEntry{SegmentID: id, Title: strings.Repeat("detailed work item ", 4), StartOrdinal: i * 2, EndOrdinal: i*2 + 2, CreatedAt: now}
	}
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/repo", SessionID: "sess_shed"},
		Version:       4,
		Boundary:      ManifestBoundary{PrefixCount: 20, TailStart: 20},
		Rules: []RuleEntry{
			{ID: "rule_keep", Quote: "Never drop active constraints.", Origin: OriginHumanPrompt, Scope: RuleScopeSession, Status: RuleStatusActive},
		},
		Task: TaskState{
			Objective:            "Complete migration safely",
			FailureOrUncertainty: "Uncertain lock contention on retry",
			RecentActions:        []string{"read_file a.go", "run_command go test", "edit b.go"},
			History:              []TaskHistoryEntry{{Objective: "Old finished goal", Status: "completed"}},
		},
		Summary: SummaryLayer{
			Markdown: SummaryHeadingDecisions + "\n" + strings.Repeat("- Long detailed decision record with context.\n", 40) + SummaryHeadingOutcomes + "\n- Ongoing.\n",
		},
		SegmentIDs: segIDs,
	}

	fullMsg, fullStats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest: manifest, IndexEntries: entries, ReadToolAuthorized: true, Mode: ModeFull,
	})
	compactMsg, compactStats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest: manifest, IndexEntries: entries, ReadToolAuthorized: true, Mode: ModeCompact,
	})
	minMsg, minStats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest: manifest, IndexEntries: entries, ReadToolAuthorized: true, Mode: ModeMinimal,
	})

	if fullStats.Tokens <= compactStats.Tokens || compactStats.Tokens <= minStats.Tokens {
		t.Fatalf("expected strictly decreasing tokens Full(%d) > Compact(%d) > Minimal(%d)",
			fullStats.Tokens, compactStats.Tokens, minStats.Tokens)
	}
	if minStats.HasSummary {
		t.Fatal("ModeMinimal must shed Layer 4 summary")
	}
	if !minStats.HasRules || !minStats.HasTask || !minStats.HasIndex {
		t.Fatalf("ModeMinimal must keep rules, task, and minimal recovery handle, got %+v", minStats)
	}
	minText := minMsg.Content[0].Text
	if !strings.Contains(minText, "Never drop active constraints.") ||
		!strings.Contains(minText, "Complete migration safely") ||
		!strings.Contains(minText, "Uncertain lock contention on retry") ||
		!strings.Contains(minText, "Archive recovery handle") {
		t.Fatalf("ModeMinimal lost mandatory active rule/objective/uncertainty/recovery handle:\n%s", minText)
	}

	// Auto-selection with tight MaxTokens automatically sheds to ModeMinimal.
	autoMsg, autoStats := RenderContextModeMessage(ProjectionRenderInput{
		Manifest: manifest, IndexEntries: entries, ReadToolAuthorized: true, MaxTokens: minStats.Tokens + 5,
	})
	if autoStats.Mode != ModeMinimal || autoMsg.Content[0].Text != minText {
		t.Fatalf("expected auto budget shedding to ModeMinimal, got mode=%s tokens=%d", autoStats.Mode, autoStats.Tokens)
	}
	_ = fullMsg
	_ = compactMsg
}

func TestRenderDerivedMarkdownContainsNoPrivateCachePathsOrSecrets(t *testing.T) {
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/Users/dev/private-project", SessionID: "sess_99"},
		Version:       3,
		Boundary:      ManifestBoundary{PrefixCount: 4, TailStart: 4},
		Rules: []RuleEntry{
			{ID: "rule_1", Quote: "Keep api_key=sk-topsecretvalue123456 out of output", Origin: OriginHumanPrompt, Scope: RuleScopeSession, Status: RuleStatusActive},
		},
		Task: TaskState{
			Objective: "Ship Stage 06",
			Status:    "in_progress",
		},
		Summary:    SummaryLayer{Markdown: SummaryHeadingDecisions + "\n- Verified seg_abc123.\n" + SummaryHeadingOutcomes + "\n- Ready.\n"},
		SegmentIDs: []string{"seg_abc123"},
	}
	notes := []NoteRecord{
		{ID: "note_1_aa", Author: "root", Scope: "session", Text: "Active handoff note", Revision: 1, Consumed: false},
		{ID: "note_2_bb", Author: "root", Scope: "session", Text: "Already consumed note", Revision: 2, Consumed: true},
	}

	md := RenderDerivedMarkdown(manifest, notes)
	if strings.Contains(md, "/Users/dev/private-project") || strings.Contains(md, ".seg") || strings.Contains(md, "OPERA_DATA_DIR") {
		t.Fatalf("derived context.md mirror must never leak filesystem or private cache paths:\n%s", md)
	}
	if strings.Contains(md, "sk-topsecretvalue123456") {
		t.Fatalf("derived context.md mirror must redact secrets:\n%s", md)
	}
	if !strings.Contains(md, "Active handoff note") || strings.Contains(md, "Already consumed note") {
		t.Fatalf("derived context.md mirror should include only unconsumed active notes:\n%s", md)
	}
	if !strings.Contains(md, "seg_abc123") || !strings.Contains(md, "Ship Stage 06") {
		t.Fatalf("derived context.md mirror missing expected manifest content:\n%s", md)
	}
}

func TestRenderContextModeRedactsTaskAndNotesSegmentRefs(t *testing.T) {
	manifest := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         ContextScope{Workspace: "/repo", SessionID: "sess_redact"},
		Version:       1,
		Boundary:      ManifestBoundary{PrefixCount: 4, TailStart: 4},
		Task: TaskState{
			TaskID:             "task_seg_0123456789ab",
			Objective:          "Fix issue from seg_111111111111",
			Status:             "review seg_222222222222",
			NextStep:           "Inspect seg_333333333333",
			Uncertainty:        "Unclear in seg_444444444444",
			AcceptanceCriteria: []string{"Matches seg_555555555555"},
			AcceptedOutcomes:   []string{"Passed seg_666666666666"},
			RejectedAttempts:   []string{"Failed seg_777777777777"},
			RecentActions:      []string{"Read seg_888888888888"},
			History:            []TaskHistoryEntry{{Objective: "Old seg_999999999999", Status: "done seg_aaaaaaaaaaaa"}},
		},
		SegmentIDs: []string{"seg_111111111111"},
	}
	notes := []NoteRecord{
		{ID: "n1", Author: "root", Scope: "session", Text: "See seg_bbbbbbbbbbbb for details", Revision: 1},
	}

	msg, _ := RenderContextModeMessage(ProjectionRenderInput{
		Manifest:           manifest,
		ActiveNotes:        notes,
		ReadToolAuthorized: false,
	})
	text := msg.Content[0].Text
	for _, id := range []string{
		"seg_0123456789ab", "seg_111111111111", "seg_222222222222", "seg_333333333333",
		"seg_444444444444", "seg_555555555555", "seg_666666666666", "seg_777777777777",
		"seg_888888888888", "seg_999999999999", "seg_aaaaaaaaaaaa", "seg_bbbbbbbbbbbb",
	} {
		if strings.Contains(text, id) {
			t.Fatalf("leaked unauthorized segment ID %s in rendered context:\n%s", id, text)
		}
	}
}

func TestSearchIndexCaseFoldOffsetsTurkishI(t *testing.T) {
	payload := strings.Repeat("İstanbul ", 6) + "UNIQUE_NEEDLE_XYZ trailing text"
	score, excerpt := matchPayload(payload, nil, []string{"unique_needle_xyz"})
	if score <= 0 || !strings.Contains(excerpt, "UNIQUE_NEEDLE_XYZ") {
		t.Fatalf("expected Turkish İ prefix not to corrupt match offset: score=%d excerpt=%q", score, excerpt)
	}
}
