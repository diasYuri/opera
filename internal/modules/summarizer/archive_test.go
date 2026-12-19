package summarizer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/y/pkg/ai"
)

func TestContextScopeKeyDeterministicAndCollisionFree(t *testing.T) {
	a := ContextScope{Workspace: "/repo", SessionID: "sess_1", LineageID: "lin_1"}
	b := ContextScope{Workspace: "/repo", SessionID: "sess_1", LineageID: "lin_1"}
	c := ContextScope{Workspace: "/repo", SessionID: "sess_1", LineageID: "lin_1", PrivateRunID: "child_1"}
	d := ContextScope{Workspace: "/repo:sess_1", SessionID: "lin_1"}

	if a.ScopeKey() != b.ScopeKey() {
		t.Fatalf("identical scopes produced different keys: %q vs %q", a.ScopeKey(), b.ScopeKey())
	}
	if len(a.ScopeKey()) != 64 {
		t.Fatalf("expected 64-hex SHA-256 scope key, got len=%d (%q)", len(a.ScopeKey()), a.ScopeKey())
	}
	if a.ScopeKey() == c.ScopeKey() {
		t.Fatal("private run scope collided with root scope")
	}
	if a.ScopeKey() == d.ScopeKey() {
		t.Fatal("delimiter collision between scopes")
	}
	if !c.IsPrivate() || a.IsPrivate() {
		t.Fatal("unexpected IsPrivate() values")
	}
	if err := (ContextScope{SessionID: "s"}).Validate(); err == nil {
		t.Fatal("expected error for missing workspace")
	}
	if err := (ContextScope{Workspace: "/w"}).Validate(); err == nil {
		t.Fatal("expected error for missing session")
	}
}

func TestSourceRefRejectsMutableOrUnauthorizedSources(t *testing.T) {
	if SourceKind("y_live_transcript").Valid() {
		t.Fatal("mutable live transcript source must not be valid")
	}
	if err := (SourceRef{Kind: "y_live_transcript", Key: "run_1", Digest: "abc"}).Validate(); err == nil {
		t.Fatal("expected rejection of mutable source kind")
	}
	if err := (SourceRef{Kind: SourceSegmentStore, Key: "seg_1", Digest: ""}).Validate(); err == nil {
		t.Fatal("expected rejection of missing digest")
	}
	if err := (SourceRef{Kind: SourceToolOutputArchive, Key: "run:call_1", Digest: "abc", Authorized: false, OperationID: "call_1"}).Validate(); err == nil {
		t.Fatal("expected rejection of unauthorized tool_output_archive")
	}
	if err := (SourceRef{Kind: SourceToolOutputArchive, Key: "run:call_1", Digest: "abc", Authorized: true, OperationID: ""}).Validate(); err == nil {
		t.Fatal("expected rejection of tool_output_archive without operation_id")
	}
	valid := SourceRef{
		Kind:         SourceToolOutputArchive,
		Namespace:    "tool-output",
		Key:          "run_1:call_1",
		RunID:        "run_1",
		StartOrdinal: 2,
		EndOrdinal:   3,
		Digest:       "deadbeef",
		Authorized:   true,
		OperationID:  "call_1",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid authorized tool_output_archive, got %v", err)
	}
}

func TestBuildSegmentRedactsExtractsRefsAndIndexesBeginningMiddleAndEnd(t *testing.T) {
	scope := ContextScope{Workspace: "/repo", SessionID: "sess_1"}
	// Create a very long log (> 30KB) with unique markers at beginning, middle, and END.
	var logBuilder strings.Builder
	logBuilder.WriteString("BEGIN_MARKER_ALPHA starting sqlite migration\n")
	for i := 0; i < 600; i++ {
		logBuilder.WriteString("routine filler line number ")
		logBuilder.WriteString(strings.Repeat("word", 1))
		logBuilder.WriteString(" ")
		logBuilder.WriteString(strings.Repeat("x", 15))
		logBuilder.WriteString("\n")
		if i == 300 {
			logBuilder.WriteString("MIDDLE_MARKER_BETA busy_timeout contention detected\n")
		}
	}
	logBuilder.WriteString("api_key=sk-supersecretvalue123456\n")
	logBuilder.WriteString("END_MARKER_OMEGA fatal error: database is locked (SQLITE_BUSY)\n")

	msgs := []ai.Message{
		{
			Role: ai.RoleUser,
			Content: []ai.ContentBlock{
				{Type: ai.ContentText, Text: "Investigate lock failure"},
				contextdata.ImageReference("screenshots/lock.png"),
			},
		},
		{
			Role: ai.RoleAssistant,
			Content: []ai.ContentBlock{
				{Type: ai.ContentThinking, Text: "PRIVATE_REASONING_NEVER_EXPOSE"},
				{Type: ai.ContentText, Text: "Running diagnostics"},
			},
			ToolCalls: []ai.ToolCall{
				{ID: "call_diag_42", Name: "bash", Arguments: json.RawMessage(`{"cmd":"go test","token":"secret_arg_token"}`)},
			},
		},
		{
			Role: ai.RoleToolResult,
			ToolResult: &ai.ToolResult{
				ToolCallID: "call_diag_42",
				ToolName:   "bash",
				IsError:    true,
				Content:    []ai.ContentBlock{{Type: ai.ContentText, Text: logBuilder.String()}},
			},
		},
	}

	seg, payload, err := BuildSegment(BuildSegmentInput{
		Scope:        scope,
		Messages:     msgs,
		StartOrdinal: 6,
		EndOrdinal:   9,
		Title:        "SQLite migration lock attempt 2",
		CreatedAt:    time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("BuildSegment: %v", err)
	}

	if !strings.HasPrefix(seg.ID, "seg_") {
		t.Fatalf("unexpected segment ID %q", seg.ID)
	}
	if seg.SanitizationVersion != SegmentSanitizationVersion {
		t.Fatalf("SanitizationVersion = %q, want %q", seg.SanitizationVersion, SegmentSanitizationVersion)
	}
	if seg.Digest != SegmentDigest(payload) {
		t.Fatalf("digest mismatch: seg=%q payload=%q", seg.Digest, SegmentDigest(payload))
	}
	if strings.Contains(payload, "sk-supersecretvalue123456") {
		t.Fatal("credential secret was not redacted from payload")
	}
	if strings.Contains(payload, "PRIVATE_REASONING_NEVER_EXPOSE") {
		t.Fatal("private thinking block leaked into archived payload")
	}
	if !seg.HasImages || !slices.Contains(seg.ImageRefs, "screenshots/lock.png") {
		t.Fatalf("expected ImageRefs to contain screenshots/lock.png, got %+v", seg.ImageRefs)
	}
	if !slices.Contains(seg.OperationRefs, "call_diag_42") {
		t.Fatalf("expected OperationRefs to contain call_diag_42, got %+v", seg.OperationRefs)
	}
	if seg.Kind != SegmentKindToolExchange {
		t.Fatalf("Kind = %q, want %q", seg.Kind, SegmentKindToolExchange)
	}
	for _, wantTerm := range []string{"begin_marker_alpha", "middle_marker_beta", "end_marker_omega", "sqlite_busy", "call_diag_42"} {
		if !slices.Contains(seg.Terms, wantTerm) {
			t.Fatalf("expected Terms to include %q (covering beginning/middle/end), got %v", wantTerm, seg.Terms)
		}
	}
}

func TestSelectPromptIndexPrioritizesRelevanceAndRecencyWithinBudget(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	entries := []IndexEntry{
		{SegmentID: "seg_1", Title: "Initial setup", StartOrdinal: 0, EndOrdinal: 4, Terms: []string{"setup", "init"}, CreatedAt: baseTime},
		{SegmentID: "seg_2", Title: "SQLite lock failure in migration", StartOrdinal: 4, EndOrdinal: 8, Terms: []string{"sqlite", "lock", "migration"}, CreatedAt: baseTime.Add(time.Minute)},
		{SegmentID: "seg_3", Title: "Unrelated formatting cleanup", StartOrdinal: 8, EndOrdinal: 12, Terms: []string{"format", "lint"}, CreatedAt: baseTime.Add(2 * time.Minute)},
		{SegmentID: "seg_4", Title: "Recent test run", StartOrdinal: 12, EndOrdinal: 16, Terms: []string{"tests", "recent"}, CreatedAt: baseTime.Add(3 * time.Minute)},
	}

	sel := SelectPromptIndex(entries, []string{"sqlite", "lock"}, 2, 0, nil)
	if sel.TotalCount != 4 || sel.OmittedCount != 2 {
		t.Fatalf("TotalCount=%d OmittedCount=%d, want 4 and 2", sel.TotalCount, sel.OmittedCount)
	}
	if len(sel.Entries) != 2 {
		t.Fatalf("len(Entries) = %d, want 2", len(sel.Entries))
	}
	// First must be the relevant match (seg_2), second the most recent (seg_4).
	if sel.Entries[0].SegmentID != "seg_2" || sel.Entries[1].SegmentID != "seg_4" {
		t.Fatalf("unexpected selection order: %q, %q", sel.Entries[0].SegmentID, sel.Entries[1].SegmentID)
	}
	if notice := FormatOmittedNotice(sel.OmittedCount); !strings.Contains(notice, "2") {
		t.Fatalf("unexpected omitted notice %q", notice)
	}
}

func TestSearchIndexEntriesPhraseMultiTermEmptyAndEndOfLongSegmentExcerpt(t *testing.T) {
	scope := ContextScope{Workspace: "/repo", SessionID: "sess_search"}
	longText := strings.Repeat("normal diagnostic output line with routine status ok\n", 800) +
		"token=topsecret999\n" +
		"FINAL_TAIL_DIAGNOSTIC: sqlite error: database is locked on busy_timeout\n"

	seg1, payload1, err := BuildSegment(BuildSegmentInput{
		Scope:        scope,
		RawText:      longText,
		StartOrdinal: 0,
		EndOrdinal:   5,
		Title:        "Long migration run",
		CreatedAt:    time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	seg2, payload2, err := BuildSegment(BuildSegmentInput{
		Scope:        scope,
		RawText:      "Second segment about config parsing and YAML defaults",
		StartOrdinal: 5,
		EndOrdinal:   10,
		Title:        "Config defaults",
		CreatedAt:    time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	page := BuildIndexPage(scope.ScopeKey(), 1, 1, []IndexEntry{
		IndexEntryFromSegment(seg1),
		IndexEntryFromSegment(seg2),
	}, time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC))
	if !page.VerifyDigest() {
		t.Fatal("IndexPage.VerifyDigest() failed")
	}

	payloads := map[string]string{seg1.ID: payload1, seg2.ID: payload2}
	loader := func(id string) (string, error) { return payloads[id], nil }

	// 1. Empty query lists paginated entries newest-first.
	listResp, err := SearchIndexEntries(page.Entries, loader, "", 0, 1)
	if err != nil {
		t.Fatalf("empty query search: %v", err)
	}
	if listResp.TotalCount != 2 || len(listResp.Results) != 1 || !listResp.HasMore || listResp.Results[0].SegmentID != seg2.ID {
		t.Fatalf("unexpected paginated listing: %+v", listResp)
	}

	// 2. Phrase + term search reaches the very END of longText and redacts secrets.
	phraseResp, err := SearchIndexEntries(page.Entries, loader, `"database is locked" busy_timeout`, 0, 5)
	if err != nil {
		t.Fatalf("phrase search: %v", err)
	}
	if phraseResp.TotalCount != 1 || len(phraseResp.Results) != 1 || phraseResp.Results[0].SegmentID != seg1.ID {
		t.Fatalf("expected seg1 to match phrase at end of long text, got %+v", phraseResp)
	}
	excerpt := phraseResp.Results[0].Excerpt
	if !strings.Contains(excerpt, "database is locked") {
		t.Fatalf("expected excerpt around match at end of long text, got %q", excerpt)
	}
	if strings.Contains(excerpt, "topsecret999") {
		t.Fatalf("secret leaked in search excerpt: %q", excerpt)
	}
}

func TestManifestValidationAndContentDigest(t *testing.T) {
	scope := ContextScope{Workspace: "/repo", SessionID: "sess_m"}
	m := Manifest{
		FormatVersion: ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       "run_1",
		Boundary:      ManifestBoundary{PrefixCount: 10, TailStart: 10, PinnedRequestIndex: -1},
		Counter:       NewLocalCounter("claude-sonnet-4-5", DefaultBudgetPolicy()).Spec(),
		Rules: []RuleEntry{{
			ID:           "rule_1",
			Quote:        "Keep SQLite schema backwards compatible.",
			Origin:       OriginHumanPrompt,
			MessageIndex: 0,
			Scope:        RuleScopeSession,
			Status:       RuleStatusActive,
		}},
		Task: TaskState{
			TaskID:    "t_1",
			Objective: "Implement archive",
			Status:    "in_progress",
			Attempt:   1,
		},
		Summary: SummaryLayer{
			Markdown:      "Archived prefix summary",
			CoverageCount: 10,
		},
		SegmentIDs:   []string{"seg_a", "seg_b"},
		IndexPageIDs: []string{"idx_1_aabbccddeeff"},
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("expected valid manifest, got %v", err)
	}
	if !m.HasSegment("seg_a") || m.HasSegment("seg_other") {
		t.Fatal("unexpected HasSegment results")
	}
	if !m.HasIndexPage("idx_1_aabbccddeeff") || m.HasIndexPage("idx_other") {
		t.Fatal("unexpected HasIndexPage results")
	}
	if d := m.ContentDigest(); len(d) != 64 {
		t.Fatalf("unexpected ContentDigest %q", d)
	}

	dup := m
	dup.SegmentIDs = []string{"seg_a", "seg_a"}
	if err := dup.Validate(); err == nil {
		t.Fatal("expected error for duplicate segment_ids")
	}
}
