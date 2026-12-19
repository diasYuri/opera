package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/tools"
)

type memExecStore struct {
	*agent.InMemoryStateStore
	*agent.InMemoryEventStore
	mu   sync.Mutex
	meta map[string]json.RawMessage
}

func newMemExecStore() *memExecStore {
	return &memExecStore{
		InMemoryStateStore: agent.NewInMemoryStateStore(),
		InMemoryEventStore: agent.NewInMemoryEventStore(),
		meta:               make(map[string]json.RawMessage),
	}
}

func (s *memExecStore) SaveTranscript(context.Context, string, uint64, []ai.Message) error {
	return nil
}
func (s *memExecStore) LoadTranscript(context.Context, string) ([]ai.Message, error) {
	return nil, nil
}
func (s *memExecStore) Operations(context.Context, string) ([]agent.OperationRecord, error) {
	return nil, nil
}
func (s *memExecStore) CompleteOperation(context.Context, string, tools.ToolResponse, error) error {
	return nil
}

func (s *memExecStore) PutMetadata(_ context.Context, key string, value json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta[key] = append(json.RawMessage(nil), value...)
	return nil
}

func (s *memExecStore) GetMetadata(_ context.Context, key string) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.meta[key]
	if !ok {
		return nil, agent.ErrStateNotFound
	}
	return append(json.RawMessage(nil), v...), nil
}

type testSegmentSpec struct {
	Kind          summarizer.SegmentKind
	Title         string
	Text          string
	StartOrdinal  int
	EndOrdinal    int
	OperationRefs []string
	ImageRefs     []string
	Source        summarizer.SourceRef
}

type contextReadHarness struct {
	t        *testing.T
	service  *Service
	store    *memArchiveStore
	cache    *memSegmentCache
	recs     *memArchiveRecords
	exec     *memExecStore
	registry *tools.Registry
	now      time.Time
}

func newContextReadHarness(t *testing.T, opts ...ContextReadToolOption) *contextReadHarness {
	t.Helper()
	store := newMemArchiveStore()
	cache := newMemSegmentCache()
	recs := newMemArchiveRecords()
	execStore := newMemExecStore()
	backstage := NewBackstage(WithBackstageWorkers(2))
	t.Cleanup(func() {
		_ = backstage.Close(context.Background())
	})
	svc := &Service{
		Workspace:      "/repo",
		Store:          execStore,
		Guard:          &Guard{Workspace: "/repo"},
		Backstage:      backstage,
		ContextArchive: &ContextArchive{Store: store, Records: recs, Cache: cache},
	}
	registry := tools.NewRegistry()
	t.Cleanup(func() {
		_ = registry.Close(context.Background())
	})
	if err := registry.AddExecutionMiddleware(svc.Guard.Middleware); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterContextReadTool(registry, opts...); err != nil {
		t.Fatal(err)
	}
	return &contextReadHarness{
		t:        t,
		service:  svc,
		store:    store,
		cache:    cache,
		recs:     recs,
		exec:     execStore,
		registry: registry,
		now:      time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC),
	}
}

func (h *contextReadHarness) seedRun(runID, sessionID, parentID string) {
	h.t.Helper()
	meta := Metadata{
		Workspace: "/repo",
		SessionID: sessionID,
		ParentID:  parentID,
	}
	if err := h.service.saveMetadata(context.Background(), runID, meta); err != nil {
		h.t.Fatal(err)
	}
}

func (h *contextReadHarness) publishSegments(scope summarizer.ContextScope, specs ...testSegmentSpec) (summarizer.Manifest, []summarizer.Segment) {
	h.t.Helper()
	ctx := context.Background()
	scopeKey := scope.ScopeKey()

	// Preserve any previously published segments in this scope when advancing manifest revision.
	var existingSegs []summarizer.Segment
	prevRevision := uint64(0)
	if prev, err := h.store.GetManifest(ctx, scopeKey); err == nil {
		prevRevision = prev.Version
		for _, id := range prev.SegmentIDs {
			seg, err := h.store.GetSegment(ctx, scopeKey, id)
			if err != nil {
				h.t.Fatal(err)
			}
			existingSegs = append(existingSegs, seg)
		}
	}

	var newSegs []summarizer.Segment
	payloads := make(map[string]string)
	for i, sp := range specs {
		seg, text, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
			Scope:         scope,
			Kind:          sp.Kind,
			Source:        sp.Source,
			RawText:       sp.Text,
			StartOrdinal:  sp.StartOrdinal,
			EndOrdinal:    sp.EndOrdinal,
			OperationRefs: sp.OperationRefs,
			ImageRefs:     sp.ImageRefs,
			Title:         sp.Title,
			CreatedAt:     h.now.Add(time.Duration(len(existingSegs)+i) * time.Minute),
		})
		if err != nil {
			h.t.Fatalf("BuildSegment(%q) failed: %v", sp.Title, err)
		}
		newSegs = append(newSegs, seg)
		if seg.Source.Kind == "" || seg.Source.Kind == summarizer.SourceSegmentStore {
			payloads[seg.ID] = text
		}
	}

	allSegs := append(existingSegs, newSegs...)
	entries := make([]summarizer.IndexEntry, len(allSegs))
	segIDs := make([]string, len(allSegs))
	maxEnd := 0
	for i, s := range allSegs {
		entries[i] = summarizer.IndexEntryFromSegment(s)
		segIDs[i] = s.ID
		if s.EndOrdinal > maxEnd {
			maxEnd = s.EndOrdinal
		}
	}
	page := summarizer.BuildIndexPage(scopeKey, int(prevRevision+1), 1, entries, h.now.Add(time.Duration(prevRevision+1)*time.Minute))
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Version:       prevRevision,
		Scope:         scope,
		HeadRun:       "head",
		Boundary:      summarizer.ManifestBoundary{PrefixCount: maxEnd, TailStart: maxEnd, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    segIDs,
		IndexPageIDs:  []string{page.ID},
	}

	published, err := h.service.ContextArchive.PublishRevision(ctx, scope, manifest, allSegs, payloads, []summarizer.IndexPage{page})
	if err != nil {
		h.t.Fatalf("PublishRevision failed: %v", err)
	}
	return published, newSegs
}

func (h *contextReadHarness) call(ctx context.Context, runID string, args any) (tools.ToolResponse, error) {
	h.t.Helper()
	var raw json.RawMessage
	switch v := args.(type) {
	case string:
		raw = json.RawMessage(v)
	case json.RawMessage:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			h.t.Fatal(err)
		}
		raw = b
	}
	return h.registry.Handle(ctx, tools.ToolRequest{
		ID:        "tc-1",
		RunID:     runID,
		Name:      SessionContextReadToolName,
		Arguments: raw,
	})
}

func decodeSearchResponse(t *testing.T, resp tools.ToolResponse) ContextReadSearchResponse {
	t.Helper()
	if len(resp.Content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(resp.Content))
	}
	var out ContextReadSearchResponse
	if err := json.Unmarshal([]byte(resp.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal search response: %v (raw=%s)", err, resp.Content[0].Text)
	}
	return out
}

func decodeReadResponse(t *testing.T, resp tools.ToolResponse) ContextReadPageResponse {
	t.Helper()
	if len(resp.Content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(resp.Content))
	}
	var out ContextReadPageResponse
	if err := json.Unmarshal([]byte(resp.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal read response: %v (raw=%s)", err, resp.Content[0].Text)
	}
	return out
}

func TestSessionContextReadSearchLongTailPhraseAndIndexList(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-root", "sess-1", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-1"}

	// Put a >24KB durable tool output with a unique marker at the very end.
	longText := strings.Repeat("header-line: normal build log output\n", 700) + "\nTAIL_MARKER_EPSILON_9941: exact tail phrase match here."
	if len(longText) <= 20*1024 {
		t.Fatalf("expected >20KB payload, got %d", len(longText))
	}
	toolKey := "run-root:call-long"
	toolResp := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: longText}}}
	if err := h.recs.Put(context.Background(), toolOutputArchiveBucket, toolKey, struct {
		RunID, ToolCallID, Tool string
		Response                tools.ToolResponse
	}{"run-root", "call-long", "bash", toolResp}); err != nil {
		t.Fatal(err)
	}
	formattedToolText := summarizer.FormatToolOutputText("bash", "call-long", toolContentBlocksToAI(toolResp.Content), false)

	manifest, _ := h.publishSegments(scope,
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Initial Architecture Discussion",
			Text:         "We decided to keep the SQLite WAL mode enabled and use deterministic cursors.",
			StartOrdinal: 0,
			EndOrdinal:   2,
		},
		testSegmentSpec{
			Kind:          summarizer.SegmentKindToolOutput,
			Title:         "Long Build Output",
			Text:          formattedToolText,
			StartOrdinal:  2,
			EndOrdinal:    3,
			OperationRefs: []string{"call-long"},
			Source: summarizer.SourceRef{
				Kind:         summarizer.SourceToolOutputArchive,
				Namespace:    toolOutputArchiveBucket,
				Key:          toolKey,
				RunID:        "run-root",
				StartOrdinal: 2,
				EndOrdinal:   3,
				Authorized:   true,
				OperationID:  "call-long",
			},
		},
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Test Suite Summary",
			Text:         "All integration checks completed with zero warnings.",
			StartOrdinal: 3,
			EndOrdinal:   5,
		},
	)

	// 1. Full-text search finds the unique term at the very end of the >24KB payload.
	resp, err := h.call(context.Background(), "run-root", map[string]any{
		"action": "search",
		"query":  "TAIL_MARKER_EPSILON_9941",
		"limit":  5,
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	sr := decodeSearchResponse(t, resp)
	if sr.TotalMatches != 1 || len(sr.Results) != 1 {
		t.Fatalf("expected 1 match for tail marker, got %+v", sr)
	}
	if sr.Results[0].Title != "Long Build Output" || !strings.Contains(sr.Results[0].Excerpt, "TAIL_MARKER_EPSILON_9941") {
		t.Fatalf("unexpected tail match result: %+v", sr.Results[0])
	}
	if sr.Revision != manifest.Version || !sr.HistoricalData {
		t.Fatalf("unexpected revision/historical flags: %+v", sr)
	}
	// Verify downstream non-reindexing marker in Details & Metadata.
	segIDs, ok := ContextReadSourceSegments(resp.Details, resp.Metadata)
	if !ok || len(segIDs) != 1 || segIDs[0] != sr.Results[0].ID {
		t.Fatalf("expected opera_source_segments=[%s], got ok=%v ids=%v", sr.Results[0].ID, ok, segIDs)
	}
	msg := ai.Message{
		Role: ai.RoleToolResult,
		ToolResult: &ai.ToolResult{
			ToolName: SessionContextReadToolName,
			Details:  resp.Details,
			Metadata: resp.Metadata,
		},
	}
	if msgIDs, isCR := IsContextReadToolResult(msg); !isCR || len(msgIDs) != 1 || msgIDs[0] != sr.Results[0].ID {
		t.Fatalf("IsContextReadToolResult mismatch: isCR=%v ids=%v", isCR, msgIDs)
	}

	// 2. Quoted phrase search matches only exact phrase.
	resp, err = h.call(context.Background(), "run-root", map[string]any{
		"action": "search",
		"query":  `"exact tail phrase"`,
	})
	if err != nil {
		t.Fatalf("phrase search failed: %v", err)
	}
	sr = decodeSearchResponse(t, resp)
	if sr.TotalMatches != 1 || sr.Results[0].Title != "Long Build Output" {
		t.Fatalf("phrase search mismatch: %+v", sr)
	}

	// 3. Empty query lists the paginated index across multiple pages.
	var listedIDs []string
	cursor := ""
	for page := 0; page < 5; page++ {
		args := map[string]any{"action": "search", "query": "", "limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		resp, err = h.call(context.Background(), "run-root", args)
		if err != nil {
			t.Fatalf("index list page %d failed: %v", page, err)
		}
		sr = decodeSearchResponse(t, resp)
		for _, item := range sr.Results {
			listedIDs = append(listedIDs, item.ID)
		}
		if !sr.HasMore {
			if sr.NextCursor != "" {
				t.Fatalf("expected empty next_cursor on final page, got %q", sr.NextCursor)
			}
			break
		}
		if sr.NextCursor == "" {
			t.Fatal("expected non-empty next_cursor when has_more=true")
		}
		cursor = sr.NextCursor
	}
	if len(listedIDs) != 3 {
		t.Fatalf("expected 3 indexed segments, got %d: %v", len(listedIDs), listedIDs)
	}
}

func TestSessionContextReadUnicodePaginationZeroOverlapZeroGap(t *testing.T) {
	h := newContextReadHarness(t, WithContextReadMaxBytes(16*1024))
	h.seedRun("run-uni", "sess-uni", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-uni"}

	// Build a rich multi-byte UTF-8 segment (Portuguese accents, CJK, 4-byte emoji).
	chunk := "Ação de verificação rápida 🚀 日本語テスト — coração & café ☕️!\n"
	fullText := strings.TrimSpace(strings.Repeat(chunk, 40))
	_, segs := h.publishSegments(scope, testSegmentSpec{
		Kind:          summarizer.SegmentKindConversation,
		Title:         "Unicode Stress Segment",
		Text:          fullText,
		StartOrdinal:  0,
		EndOrdinal:    4,
		OperationRefs: []string{"op_uni_1"},
	})
	segID := segs[0].ID

	var rebuilt strings.Builder
	cursor := ""
	expectedStart := 0
	pages := 0
	totalRunes := utf8.RuneCountInString(fullText)

	for {
		args := map[string]any{
			"action": "read",
			"id":     segID,
			"limit":  60, // small token page to force many UTF-8 splits
		}
		if cursor != "" {
			args["cursor"] = cursor
		}
		resp, err := h.call(context.Background(), "run-uni", args)
		if err != nil {
			t.Fatalf("read page %d failed: %v", pages, err)
		}
		pr := decodeReadResponse(t, resp)
		pages++
		if !utf8.ValidString(pr.Text) {
			t.Fatalf("page %d produced invalid UTF-8", pages)
		}
		if pr.Range.StartRune != expectedStart {
			t.Fatalf("page %d start_rune=%d, expected=%d (overlap or gap!)", pages, pr.Range.StartRune, expectedStart)
		}
		if pr.Range.EndRune <= pr.Range.StartRune {
			t.Fatalf("page %d made no forward progress: %+v", pages, pr.Range)
		}
		if pr.Range.TotalRunes != totalRunes {
			t.Fatalf("page %d total_runes=%d, expected=%d", pages, pr.Range.TotalRunes, totalRunes)
		}
		if gotRunes := utf8.RuneCountInString(pr.Text); gotRunes != pr.Range.EndRune-pr.Range.StartRune {
			t.Fatalf("page %d rune count=%d does not match range %+v", pages, gotRunes, pr.Range)
		}
		if pr.Provenance.ID != segID || pr.Provenance.Title != "Unicode Stress Segment" || pr.StartOrdinal != 0 || pr.EndOrdinal != 4 {
			t.Fatalf("unexpected provenance: %+v", pr.Provenance)
		}
		segIDs, ok := ContextReadSourceSegments(resp.Details, resp.Metadata)
		if !ok || len(segIDs) != 1 || segIDs[0] != segID {
			t.Fatalf("page %d missing opera_source_segments=[%s]: ok=%v ids=%v", pages, segID, ok, segIDs)
		}

		rebuilt.WriteString(pr.Text)
		expectedStart = pr.Range.EndRune
		if !pr.Truncated {
			if pr.NextCursor != "" {
				t.Fatalf("expected empty next_cursor on final page, got %q", pr.NextCursor)
			}
			break
		}
		if pr.NextCursor == "" {
			t.Fatal("expected next_cursor while truncated=true")
		}
		cursor = pr.NextCursor
		if pages > 200 {
			t.Fatal("pagination exceeded 200 pages without terminating")
		}
	}

	if pages < 4 {
		t.Fatalf("expected multiple pages for unicode test, got %d", pages)
	}
	if expectedStart != totalRunes {
		t.Fatalf("final end_rune=%d, expected total_runes=%d", expectedStart, totalRunes)
	}
	if rebuilt.String() != fullText {
		t.Fatalf("reconstructed text differs from original (len got=%d want=%d)", rebuilt.Len(), len(fullText))
	}
}

func TestSessionContextReadCursorTamperCrossScopeAndStaleRevision(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-a", "sess-a", "")
	h.seedRun("run-b", "sess-b", "")

	scopeA := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-a"}
	scopeB := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-b"}

	_, segsA := h.publishSegments(scopeA,
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Seg A1",
			Text:         strings.Repeat("alpha content line\n", 80),
			StartOrdinal: 0,
			EndOrdinal:   2,
		},
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Seg A2",
			Text:         strings.Repeat("beta content line\n", 80),
			StartOrdinal: 2,
			EndOrdinal:   4,
		},
	)
	h.publishSegments(scopeB, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Seg B1",
		Text:         strings.Repeat("other session content\n", 80),
		StartOrdinal: 0,
		EndOrdinal:   2,
	})

	segA1 := segsA[0].ID
	segA2 := segsA[1].ID

	// Issue a legitimate read cursor on segA1.
	resp, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "read",
		"id":     segA1,
		"limit":  80,
	})
	if err != nil {
		t.Fatal(err)
	}
	pr := decodeReadResponse(t, resp)
	if pr.NextCursor == "" {
		t.Fatal("expected next_cursor from truncated read")
	}
	validCursor := pr.NextCursor

	// 1. Malformed cursor rejected.
	if _, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "read",
		"id":     segA1,
		"cursor": "not-a-valid-cursor!!!",
	}); !errors.Is(err, ErrContextReadCursorInvalid) {
		t.Fatalf("expected ErrContextReadCursorInvalid for malformed cursor, got %v", err)
	}

	// 2. Tampered cursor (flip byte in decoded MAC tag) rejected.
	cursorParts := strings.Split(validCursor, ".")
	if len(cursorParts) != 2 {
		t.Fatalf("expected payload.tag cursor format, got %q", validCursor)
	}
	tagBytes, err := base64.RawURLEncoding.DecodeString(cursorParts[1])
	if err != nil {
		t.Fatalf("decode cursor tag failed: %v", err)
	}
	tagBytes[len(tagBytes)-1] ^= 0xFF
	tampered := cursorParts[0] + "." + base64.RawURLEncoding.EncodeToString(tagBytes)
	if _, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "read",
		"id":     segA1,
		"cursor": tampered,
	}); !errors.Is(err, ErrContextReadCursorInvalid) {
		t.Fatalf("expected ErrContextReadCursorInvalid for tampered cursor, got %v", err)
	}

	// 3. Cross-segment cursor reuse rejected.
	if _, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "read",
		"id":     segA2,
		"cursor": validCursor,
	}); !errors.Is(err, ErrContextReadCursorScopeMismatch) {
		t.Fatalf("expected ErrContextReadCursorScopeMismatch for cross-segment reuse, got %v", err)
	}

	// 4. Cross-action cursor reuse rejected.
	if _, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "search",
		"query":  "alpha",
		"cursor": validCursor,
	}); !errors.Is(err, ErrContextReadCursorScopeMismatch) {
		t.Fatalf("expected ErrContextReadCursorScopeMismatch for cross-action reuse, got %v", err)
	}

	// 5. Cross-session cursor reuse rejected.
	if _, err := h.call(context.Background(), "run-b", map[string]any{
		"action": "read",
		"id":     segA1,
		"cursor": validCursor,
	}); !errors.Is(err, ErrContextReadCursorScopeMismatch) {
		t.Fatalf("expected ErrContextReadCursorScopeMismatch for cross-session reuse, got %v", err)
	}

	// 6. Stale cursor after manifest revision advances returns actionable error.
	h.publishSegments(scopeA, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Seg A3",
		Text:         "new segment advancing manifest revision",
		StartOrdinal: 4,
		EndOrdinal:   6,
	})
	if _, err := h.call(context.Background(), "run-a", map[string]any{
		"action": "read",
		"id":     segA1,
		"cursor": validCursor,
	}); !errors.Is(err, ErrContextReadCursorStale) || !strings.Contains(strings.ToLower(err.Error()), "fresh search") {
		t.Fatalf("expected ErrContextReadCursorStale with fresh search guidance, got %v", err)
	}
}

func TestSessionContextReadScopeIsolationAndExplicitRootGrant(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-root", "sess-1", "")
	h.seedRun("run-child-1", "sess-1", "run-root")
	h.seedRun("run-child-2", "sess-1", "run-root")
	h.seedRun("run-other", "sess-2", "")

	rootScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-1"}
	child1Scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-1", PrivateRunID: "run-child-1"}
	child2Scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-1", PrivateRunID: "run-child-2"}
	otherScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-2"}

	_, rootSegs := h.publishSegments(rootScope,
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Root Prefix Segment",
			Text:         "ROOT_PREFIX_TOKEN_111 authorized prefix information",
			StartOrdinal: 0,
			EndOrdinal:   4,
		},
		testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        "Root Later Segment",
			Text:         "ROOT_LATER_TOKEN_222 outside child prefix grant",
			StartOrdinal: 4,
			EndOrdinal:   8,
		},
	)
	_, child1Segs := h.publishSegments(child1Scope, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Child 1 Private",
		Text:         "CHILD1_PRIVATE_TOKEN_333",
		StartOrdinal: 0,
		EndOrdinal:   2,
	})
	_, child2Segs := h.publishSegments(child2Scope, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Child 2 Private",
		Text:         "CHILD2_PRIVATE_TOKEN_444",
		StartOrdinal: 0,
		EndOrdinal:   2,
	})
	_, otherSegs := h.publishSegments(otherScope, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Other Session Secret",
		Text:         "OTHER_SESSION_TOKEN_555",
		StartOrdinal: 0,
		EndOrdinal:   2,
	})

	rootPrefixID := rootSegs[0].ID
	rootLaterID := rootSegs[1].ID
	child1ID := child1Segs[0].ID
	child2ID := child2Segs[0].ID
	otherID := otherSegs[0].ID

	// 1. Root cannot read other session's segment.
	if _, err := h.call(context.Background(), "run-root", map[string]any{"action": "read", "id": otherID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("root read of other session should fail with ErrSegmentNotAuthorized, got %v", err)
	}

	// 2. Child 1 without grant can read its own private segment, but NOT sibling or root.
	resp, err := h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": child1ID})
	if err != nil {
		t.Fatalf("child 1 read of own segment failed: %v", err)
	}
	if pr := decodeReadResponse(t, resp); !strings.Contains(pr.Text, "CHILD1_PRIVATE_TOKEN_333") {
		t.Fatalf("unexpected child 1 content: %+v", pr)
	}
	if _, err := h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": child2ID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("child 1 read of sibling should fail with ErrSegmentNotAuthorized, got %v", err)
	}
	if _, err := h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": rootPrefixID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("child 1 without grant should not read root segment, got %v", err)
	}

	// 3. Grant Child 1 explicit read-only access to root prefix (MaxOrdinal=4).
	h.service.Guard.SetContextReadGrant("run-child-1", ContextReadRootGrant{
		AllowRootRead: true,
		MaxOrdinal:    4,
	})
	// Search sees both child1 private and authorized root prefix, NOT root later or child2.
	resp, err = h.call(context.Background(), "run-child-1", map[string]any{"action": "search", "query": "", "limit": 10})
	if err != nil {
		t.Fatalf("child 1 search with root grant failed: %v", err)
	}
	sr := decodeSearchResponse(t, resp)
	seen := map[string]bool{}
	for _, item := range sr.Results {
		seen[item.ID] = true
	}
	if !seen[child1ID] || !seen[rootPrefixID] || seen[rootLaterID] || seen[child2ID] || seen[otherID] {
		t.Fatalf("child 1 search with bounded root grant returned unexpected IDs: %v", seen)
	}

	// Child 1 can read root prefix segment.
	resp, err = h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": rootPrefixID})
	if err != nil {
		t.Fatalf("child 1 read of authorized root prefix failed: %v", err)
	}
	if pr := decodeReadResponse(t, resp); !strings.Contains(pr.Text, "ROOT_PREFIX_TOKEN_111") || pr.Provenance.Scope != "root_shared_readonly" {
		t.Fatalf("unexpected root prefix read response: %+v", pr)
	}

	// Child 1 STILL cannot read root segment beyond MaxOrdinal or sibling.
	if _, err := h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": rootLaterID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("child 1 read beyond MaxOrdinal should fail with ErrSegmentNotAuthorized, got %v", err)
	}
	if _, err := h.call(context.Background(), "run-child-1", map[string]any{"action": "read", "id": child2ID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("child 1 with root grant should still not read sibling, got %v", err)
	}
}

func TestSessionContextReadRejectsDisallowedArguments(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-arg", "sess-arg", "")

	cases := []struct {
		name string
		raw  string
	}{
		{"empty_body", ``},
		{"unknown_path_field", `{"action":"search","query":"foo","path":"/etc/passwd"}`},
		{"unknown_sql_field", `{"action":"search","query":"foo","sql":"SELECT * FROM records"}`},
		{"unknown_session_id", `{"action":"search","query":"foo","session_id":"other"}`},
		{"unknown_operation_id", `{"action":"read","id":"seg_123456","operation_id":"op_1"}`},
		{"disallowed_subagent_id", `{"action":"read","id":"subagent_deadbeef"}`},
		{"path_traversal_id", `{"action":"read","id":"../seg_123"}`},
		{"invalid_action", `{"action":"delete","id":"seg_123456"}`},
		{"read_missing_id", `{"action":"read"}`},
		{"search_with_id", `{"action":"search","id":"seg_123456"}`},
		{"read_with_query", `{"action":"read","id":"seg_123456","query":"hello"}`},
		{"negative_limit", `{"action":"search","query":"foo","limit":-1}`},
		{"trailing_json", `{"action":"search","query":"foo"}{"extra":true}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := h.call(context.Background(), "run-arg", tc.raw); err == nil {
				t.Fatalf("case %s: expected registry rejection, got nil", tc.name)
			}
			if _, err := decodeContextReadArguments(json.RawMessage(tc.raw)); !errors.Is(err, ErrContextReadInvalidArguments) {
				t.Fatalf("case %s: expected ErrContextReadInvalidArguments from decoder, got %v", tc.name, err)
			}
		})
	}
}

func TestSessionContextReadPayloadLimitsAndHeadroom(t *testing.T) {
	// Default byte limit verifies the 10-result search cap directly.
	hDefault := newContextReadHarness(t)
	hDefault.seedRun("run-lim-default", "sess-lim-default", "")
	scopeDefault := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-lim-default"}

	var specs []testSegmentSpec
	for i := 0; i < 15; i++ {
		specs = append(specs, testSegmentSpec{
			Kind:         summarizer.SegmentKindConversation,
			Title:        fmt.Sprintf("Segment %02d", i),
			Text:         fmt.Sprintf("common_keyword entry %02d ", i) + strings.Repeat("payload data block ", 300),
			StartOrdinal: i,
			EndOrdinal:   i + 1,
		})
	}
	hDefault.publishSegments(scopeDefault, specs...)

	// 1. Search limit > 10 is capped at MaxContextReadSearchLimit (10).
	resp, err := hDefault.call(context.Background(), "run-lim-default", map[string]any{
		"action": "search",
		"query":  "common_keyword",
		"limit":  50,
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	sr := decodeSearchResponse(t, resp)
	if len(sr.Results) != MaxContextReadSearchLimit || sr.TotalMatches != 15 || !sr.HasMore {
		t.Fatalf("expected 10 capped results out of 15, got len=%d total=%d has_more=%v", len(sr.Results), sr.TotalMatches, sr.HasMore)
	}

	// Tight 4096-byte product ceiling clamps both search and read payloads safely.
	h := newContextReadHarness(t, WithContextReadMaxBytes(4096))
	h.seedRun("run-lim", "sess-lim", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-lim"}
	_, segs := h.publishSegments(scope, specs...)

	resp, err = h.call(context.Background(), "run-lim", map[string]any{
		"action": "search",
		"query":  "common_keyword",
		"limit":  50,
	})
	if err != nil {
		t.Fatalf("byte-capped search failed: %v", err)
	}
	if len(resp.Content[0].Text) > 4096 {
		t.Fatalf("search response exceeded configured byte ceiling: %d > 4096", len(resp.Content[0].Text))
	}

	// 2. Read limit > 2000 is rejected by schema (and clamped by handler if called directly),
	// while limit=2000 is bounded by the configured byte ceiling (4096 bytes).
	if _, err := h.call(context.Background(), "run-lim", map[string]any{
		"action": "read",
		"id":     segs[0].ID,
		"limit":  99999,
	}); err == nil {
		t.Fatal("expected schema to reject limit > 2000")
	}
	if _, err := h.service.handleContextRead(context.Background(), tools.ToolRequest{
		ID:        "tc-direct",
		RunID:     "run-lim",
		Name:      SessionContextReadToolName,
		Arguments: json.RawMessage(fmt.Sprintf(`{"action":"read","id":%q,"limit":99999}`, segs[0].ID)),
	}, contextReadToolConfig{maxBytes: 4096}); err != nil {
		t.Fatalf("direct handler clamping failed: %v", err)
	}
	resp, err = h.call(context.Background(), "run-lim", map[string]any{
		"action": "read",
		"id":     segs[0].ID,
		"limit":  MaxContextReadTokenLimit,
	})
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if len(resp.Content[0].Text) > 4096 {
		t.Fatalf("read response exceeded configured byte ceiling: %d > 4096", len(resp.Content[0].Text))
	}
	pr := decodeReadResponse(t, resp)
	if !pr.Truncated || pr.NextCursor == "" {
		t.Fatalf("expected truncated read under 4096-byte ceiling: %+v", pr)
	}

	// 3. Insufficient headroom returns a small actionable error instead of oversized payload.
	lowCtx := WithContextReadHeadroom(context.Background(), 16)
	if _, err := h.call(lowCtx, "run-lim", map[string]any{
		"action": "read",
		"id":     segs[0].ID,
		"limit":  1000,
	}); !errors.Is(err, ErrContextReadHeadroomInsufficient) {
		t.Fatalf("expected ErrContextReadHeadroomInsufficient, got %v", err)
	}

	// 4. Tight but sufficient headroom succeeds and clamps returned slice.
	tightCtx := WithContextReadHeadroom(context.Background(), 320)
	resp, err = h.call(tightCtx, "run-lim", map[string]any{
		"action": "read",
		"id":     segs[0].ID,
		"limit":  2000,
	})
	if err != nil {
		t.Fatalf("tight headroom read failed: %v", err)
	}
	prTight := decodeReadResponse(t, resp)
	if !prTight.Truncated || len(prTight.Text) >= len(pr.Text) {
		t.Fatalf("expected tight headroom to clamp read slice: tight=%d normal=%d", len(prTight.Text), len(pr.Text))
	}
}

func TestSessionContextReadRedactionAndImageProvenance(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-sec", "sess-sec", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-sec"}

	secretText := "Deploy log with Authorization: Bearer supersecret_token_9876543210 and key sk-proj-abcdefghijklmnopqrstuvwxyz123456 attached."
	_, segs := h.publishSegments(scope, testSegmentSpec{
		Kind:          summarizer.SegmentKindToolOutput,
		Title:         "Screenshot & Deploy Output",
		Text:          secretText,
		StartOrdinal:  0,
		EndOrdinal:    2,
		OperationRefs: []string{"op_deploy"},
		ImageRefs:     []string{"img_ui_001.png", "img_ui_002.png"},
	})

	// Search must redact secrets in excerpt and report has_images=true.
	resp, err := h.call(context.Background(), "run-sec", map[string]any{
		"action": "search",
		"query":  "Deploy",
	})
	if err != nil {
		t.Fatal(err)
	}
	sr := decodeSearchResponse(t, resp)
	if len(sr.Results) != 1 || !sr.Results[0].HasImages {
		t.Fatalf("expected 1 hit with has_images=true: %+v", sr)
	}
	if strings.Contains(sr.Results[0].Excerpt, "supersecret_token") || strings.Contains(sr.Results[0].Excerpt, "sk-proj-abc") {
		t.Fatalf("search excerpt leaked unredacted secret: %q", sr.Results[0].Excerpt)
	}

	// Read must redact secrets and attach image_refs with availability note & no visual interpretation claim.
	resp, err = h.call(context.Background(), "run-sec", map[string]any{
		"action": "read",
		"id":     segs[0].ID,
		"limit":  500,
	})
	if err != nil {
		t.Fatal(err)
	}
	pr := decodeReadResponse(t, resp)
	if strings.Contains(pr.Text, "supersecret_token") || strings.Contains(pr.Text, "sk-proj-abc") {
		t.Fatalf("read text leaked unredacted secret: %q", pr.Text)
	}
	if !strings.Contains(pr.Text, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in read text: %q", pr.Text)
	}
	if len(pr.ImageRefs) != 2 || pr.ImageRefs[0].Ref != "img_ui_001.png" || !strings.Contains(pr.ImageRefs[0].Availability, "no visual interpretation") {
		t.Fatalf("unexpected image_refs provenance: %+v", pr.ImageRefs)
	}
}

func TestSessionContextReadCorruptOrMissingOriginReturnsObservableError(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-orig", "sess-orig", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-orig"}

	toolKey := "run-orig:call-durable"
	payload := "Original durable tool output content for reconstruction."
	toolResp := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: payload}}}
	if err := h.recs.Put(context.Background(), toolOutputArchiveBucket, toolKey, struct {
		RunID, ToolCallID, Tool string
		Response                tools.ToolResponse
	}{"run-orig", "call-durable", "read_file", toolResp}); err != nil {
		t.Fatal(err)
	}
	formatted := summarizer.FormatToolOutputText("read_file", "call-durable", toolContentBlocksToAI(toolResp.Content), false)
	_, segs := h.publishSegments(scope, testSegmentSpec{
		Kind:          summarizer.SegmentKindToolOutput,
		Title:         "Durable Tool Output",
		Text:          formatted,
		StartOrdinal:  0,
		EndOrdinal:    1,
		OperationRefs: []string{"call-durable"},
		Source: summarizer.SourceRef{
			Kind:         summarizer.SourceToolOutputArchive,
			Namespace:    toolOutputArchiveBucket,
			Key:          toolKey,
			RunID:        "run-orig",
			StartOrdinal: 0,
			EndOrdinal:   1,
			Authorized:   true,
			OperationID:  "call-durable",
		},
	})
	segID := segs[0].ID
	scopeKey := scope.ScopeKey()

	// Evict cache, leaving only durable tool-output origin -> reconstructs cleanly via Backstage!
	delete(h.cache.files, scopeKey+":"+segID)
	resp, err := h.call(context.Background(), "run-orig", map[string]any{"action": "read", "id": segID})
	if err != nil {
		t.Fatalf("expected reconstruction from durable tool-output origin to succeed, got %v", err)
	}
	if pr := decodeReadResponse(t, resp); !strings.Contains(pr.Text, payload) {
		t.Fatalf("reconstructed text mismatch: got=%q want substring %q", pr.Text, payload)
	}

	// Corrupt the durable tool-output origin and evict cache -> observable ErrSegmentDigestMismatch.
	delete(h.cache.files, scopeKey+":"+segID)
	if err := h.recs.Put(context.Background(), toolOutputArchiveBucket, toolKey, struct {
		RunID, ToolCallID, Tool string
		Response                tools.ToolResponse
	}{"run-orig", "call-durable", "read_file", tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "TAMPERED ORIGIN"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.call(context.Background(), "run-orig", map[string]any{"action": "read", "id": segID}); !errors.Is(err, ErrSegmentDigestMismatch) {
		t.Fatalf("expected ErrSegmentDigestMismatch on corrupted origin, got %v", err)
	}

	// Delete durable origin completely -> observable ErrSegmentOriginUnavailable (never fabricates text).
	delete(h.cache.files, scopeKey+":"+segID)
	delete(h.recs.docs, toolOutputArchiveBucket+"\x00"+toolKey)
	if _, err := h.call(context.Background(), "run-orig", map[string]any{"action": "read", "id": segID}); !errors.Is(err, ErrSegmentOriginUnavailable) {
		t.Fatalf("expected ErrSegmentOriginUnavailable on missing origin, got %v", err)
	}
}

type observingSegmentCache struct {
	*memSegmentCache
	onRead func()
}

func (c *observingSegmentCache) Read(ctx context.Context, scopeKey, segID, expectedDigest string) (string, error) {
	if c.onRead != nil {
		c.onRead()
	}
	return c.memSegmentCache.Read(ctx, scopeKey, segID, expectedDigest)
}

func TestSessionContextReadBackstageUrgentRoutingAndRaceSafety(t *testing.T) {
	// Use a 1-worker Backstage to prove PriorityUrgent jumps ahead of queued background work.
	h := newContextReadHarness(t)
	_ = h.service.Backstage.Close(context.Background())
	h.service.Backstage = NewBackstage(WithBackstageWorkers(1))
	t.Cleanup(func() {
		_ = h.service.Backstage.Close(context.Background())
	})
	h.seedRun("run-bg", "sess-bg", "")
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-bg"}

	_, segs := h.publishSegments(scope, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Backstage Segment",
		Text:         strings.Repeat("urgent backstage payload line\n", 40),
		StartOrdinal: 0,
		EndOrdinal:   2,
	})
	segID := segs[0].ID

	// Occupy the single worker with a blocking job on another lane, queue a background observation on sess-bg,
	// then submit an urgent session_context_read on sess-bg and verify it runs BEFORE the background observation!
	var orderMu sync.Mutex
	var order []string
	var recordOnce sync.Once
	h.service.ContextArchive.Cache = &observingSegmentCache{
		memSegmentCache: h.cache,
		onRead: func() {
			recordOnce.Do(func() {
				orderMu.Lock()
				order = append(order, "urgent_read")
				orderMu.Unlock()
			})
		},
	}

	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	_, err := h.service.Backstage.SubmitCommand(context.Background(), backstageKey{session: "other-session"}, "other-run", BackstageCommand, PriorityCommand, func(ctx context.Context) error {
		close(blockerStarted)
		select {
		case <-releaseBlocker:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-blockerStarted

	bgDone := make(chan struct{})
	h.service.Backstage.SubmitObservation(context.Background(), backstageKey{session: "sess-bg"}, "run-bg", BackstageObserve, PriorityBackground, "", func(context.Context) error {
		orderMu.Lock()
		order = append(order, "background")
		orderMu.Unlock()
		close(bgDone)
		return nil
	})

	readDone := make(chan error, 1)
	go func() {
		_, callErr := h.call(context.Background(), "run-bg", map[string]any{"action": "read", "id": segID, "limit": 200})
		readDone <- callErr
	}()

	time.Sleep(30 * time.Millisecond)
	close(releaseBlocker)

	if callErr := <-readDone; callErr != nil {
		t.Fatalf("urgent Backstage read failed: %v", callErr)
	}
	<-bgDone

	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if len(gotOrder) != 2 || gotOrder[0] != "urgent_read" {
		t.Fatalf("expected urgent_read to preempt background observation, got order=%v", gotOrder)
	}

	// Verify context cancellation while Backstage lane is blocked.
	blocker2Started := make(chan struct{})
	releaseBlocker2 := make(chan struct{})
	_, err = h.service.Backstage.SubmitCommand(context.Background(), backstageKey{session: "sess-bg"}, "run-bg", BackstageCommand, PriorityCommand, func(ctx context.Context) error {
		close(blocker2Started)
		select {
		case <-releaseBlocker2:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-blocker2Started
	cancelCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, callErr := h.call(cancelCtx, "run-bg", map[string]any{"action": "read", "id": segID})
	close(releaseBlocker2)
	if !errors.Is(callErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on blocked Backstage read, got %v", callErr)
	}

	// Concurrent race-safety test across search & read goroutines.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				if _, err := h.call(context.Background(), "run-bg", map[string]any{"action": "search", "query": "backstage"}); err != nil {
					t.Errorf("concurrent search %d failed: %v", idx, err)
				}
			} else {
				if _, err := h.call(context.Background(), "run-bg", map[string]any{"action": "read", "id": segID, "limit": 100}); err != nil {
					t.Errorf("concurrent read %d failed: %v", idx, err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestSessionContextReadPolicyAuditAndGuardPreCheck(t *testing.T) {
	var audited []policy.AuditEvent
	auditSink := policy.AuditSinkFunc(func(_ context.Context, event policy.AuditEvent) error {
		audited = append(audited, event)
		return nil
	})
	for _, mode := range []string{"ask", "read-only", "auto"} {
		audited = nil
		eng := ContextReadPolicy(Policy(mode, auditSink), auditSink)
		decision, err := eng.Decide(context.Background(), policy.Request{
			RunID:      "run-1",
			ToolCallID: "tc-1",
			ToolName:   SessionContextReadToolName,
		})
		if err != nil {
			t.Fatalf("mode %s decide failed: %v", mode, err)
		}
		if decision.Kind != policy.DecisionAllow {
			t.Fatalf("mode %s expected DecisionAllow for %s, got %s", mode, SessionContextReadToolName, decision.Kind)
		}
		if len(audited) != 1 || audited[0].ToolName != SessionContextReadToolName {
			t.Fatalf("mode %s expected 1 audit event for %s, got %+v", mode, SessionContextReadToolName, audited)
		}
	}

	// Confirm Guard blocks restricted profiles BEFORE touching archive/store.
	h := newContextReadHarness(t)
	h.seedRun("run-blocked", "sess-blocked", "")
	restricted, err := ResolveAgentProfile(AgentProfileReview)
	if err != nil {
		t.Fatal(err)
	}
	restricted.Tools.DeniedTools = []string{SessionContextReadToolName}
	h.service.Guard.SetProfile("run-blocked", restricted)
	h.service.ContextArchive = nil // Would return ErrContextReadUnavailable if Guard were bypassed!
	if _, err := h.call(context.Background(), "run-blocked", map[string]any{"action": "search", "query": "anything"}); err == nil || errors.Is(err, ErrContextReadUnavailable) {
		t.Fatalf("expected Guard denial before archive access, got %v", err)
	}
}

func TestSessionContextReadDescriptorSchema(t *testing.T) {
	desc := ContextReadToolDescriptor()
	if desc.Name != SessionContextReadToolName || desc.Sensitive {
		t.Fatalf("unexpected descriptor: %+v", desc)
	}
	var schema map[string]any
	if err := json.Unmarshal(desc.InputSchema, &schema); err != nil {
		t.Fatalf("invalid input schema JSON: %v", err)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("schema must set additionalProperties=false: %v", schema)
	}
	_ = records.ErrNotFound
}

func TestSessionContextReadEmptySharedRootGrantFailsClosedAndPerServiceCursorMAC(t *testing.T) {
	h := newContextReadHarness(t)
	h.seedRun("run-root-cap", "sess-cap", "")
	h.seedRun("run-child-cap", "sess-cap", "run-root-cap")
	rootScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess-cap"}
	_, segs := h.publishSegments(rootScope, testSegmentSpec{
		Kind:         summarizer.SegmentKindConversation,
		Title:        "Root Secret",
		Text:         "ROOT_SECRET_FAIL_CLOSED_99",
		StartOrdinal: 0,
		EndOrdinal:   2,
	})
	rootSegID := segs[0].ID

	// Grant with AllowRootRead=true but empty MaxOrdinal and AllowedSegmentIDs MUST fail closed.
	h.service.Guard.SetContextReadGrant("run-child-cap", ContextReadRootGrant{
		AllowRootRead: true,
	})
	if _, err := h.call(context.Background(), "run-child-cap", map[string]any{"action": "read", "id": rootSegID}); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("empty sharedRoot grant must fail closed with ErrSegmentNotAuthorized, got %v", err)
	}

	// Cursor MACs must differ across distinct Service instances.
	svcA := &Service{}
	svcB := &Service{}
	payload := contextReadCursorPayload{
		Version:  1,
		ScopeKey: rootScope.ScopeKey(),
		Revision: 1,
		Action:   "read",
		Target:   rootSegID,
		Offset:   0,
	}
	curA, err := svcA.encodeContextReadCursor(payload)
	if err != nil {
		t.Fatalf("svcA encodeContextReadCursor: %v", err)
	}
	curB, err := svcB.encodeContextReadCursor(payload)
	if err != nil {
		t.Fatalf("svcB encodeContextReadCursor: %v", err)
	}
	if curA == curB {
		t.Fatal("expected distinct cursor MACs across different Service instances")
	}
	if _, err := svcB.decodeContextReadCursor(curA); err == nil {
		t.Fatal("expected svcB to reject cursor signed by svcA")
	}
}
