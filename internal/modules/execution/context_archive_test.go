package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

type memArchiveStore struct {
	mu               sync.Mutex
	payloads         map[string]summarizer.SegmentPayload
	segments         map[string]summarizer.Segment
	pages            map[string]summarizer.IndexPage
	manifests        map[string]summarizer.Manifest
	failPutPayload   error
	failPutSegment   error
	failPutIndexPage error
	failCAS          error
	casCalls         int
}

func newMemArchiveStore() *memArchiveStore {
	return &memArchiveStore{
		payloads:  make(map[string]summarizer.SegmentPayload),
		segments:  make(map[string]summarizer.Segment),
		pages:     make(map[string]summarizer.IndexPage),
		manifests: make(map[string]summarizer.Manifest),
	}
}

func (m *memArchiveStore) PutSegmentPayload(_ context.Context, scopeKey, segID, text, digest, sanitizationVersion string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPutPayload != nil {
		return m.failPutPayload
	}
	if summarizer.SegmentDigest(text) != digest {
		return records.ErrDigestMismatch
	}
	k := scopeKey + ":" + segID
	if existing, ok := m.payloads[k]; ok {
		if existing.Digest != digest || existing.Text != text {
			return records.ErrConflict
		}
		return nil
	}
	m.payloads[k] = summarizer.SegmentPayload{
		SegmentID:           segID,
		ScopeKey:            scopeKey,
		Digest:              digest,
		SanitizationVersion: sanitizationVersion,
		Text:                text,
	}
	return nil
}

func (m *memArchiveStore) GetSegmentPayload(_ context.Context, scopeKey, segID string) (summarizer.SegmentPayload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.payloads[scopeKey+":"+segID]
	if !ok {
		return summarizer.SegmentPayload{}, records.ErrNotFound
	}
	if summarizer.SegmentDigest(p.Text) != p.Digest {
		return summarizer.SegmentPayload{}, records.ErrDigestMismatch
	}
	return p, nil
}

func (m *memArchiveStore) PutSegment(_ context.Context, seg summarizer.Segment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPutSegment != nil {
		return m.failPutSegment
	}
	k := seg.ScopeKey + ":" + seg.ID
	if existing, ok := m.segments[k]; ok {
		if existing.Digest != seg.Digest {
			return records.ErrConflict
		}
		return nil
	}
	m.segments[k] = seg
	return nil
}

func (m *memArchiveStore) GetSegment(_ context.Context, scopeKey, segID string) (summarizer.Segment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seg, ok := m.segments[scopeKey+":"+segID]
	if !ok {
		return summarizer.Segment{}, records.ErrNotFound
	}
	return seg, nil
}

func (m *memArchiveStore) ListSegments(_ context.Context, scopeKey string) ([]summarizer.Segment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []summarizer.Segment
	for _, seg := range m.segments {
		if seg.ScopeKey == scopeKey {
			out = append(out, seg)
		}
	}
	return out, nil
}

func (m *memArchiveStore) PutIndexPage(_ context.Context, page summarizer.IndexPage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPutIndexPage != nil {
		return m.failPutIndexPage
	}
	if !page.VerifyDigest() {
		return records.ErrDigestMismatch
	}
	k := page.ScopeKey + ":" + page.ID
	if existing, ok := m.pages[k]; ok {
		if existing.Digest != page.Digest {
			return records.ErrConflict
		}
		return nil
	}
	m.pages[k] = page
	return nil
}

func (m *memArchiveStore) GetIndexPage(_ context.Context, scopeKey, pageID string) (summarizer.IndexPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pages[scopeKey+":"+pageID]
	if !ok {
		return summarizer.IndexPage{}, records.ErrNotFound
	}
	return p, nil
}

func (m *memArchiveStore) ListIndexPages(_ context.Context, scopeKey string) ([]summarizer.IndexPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []summarizer.IndexPage
	for _, p := range m.pages {
		if p.ScopeKey == scopeKey {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memArchiveStore) GetManifest(_ context.Context, scopeKey string) (summarizer.Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	manifest, ok := m.manifests[scopeKey]
	if !ok {
		return summarizer.Manifest{}, records.ErrNotFound
	}
	return manifest, nil
}

func (m *memArchiveStore) CASManifest(_ context.Context, expectedVersion uint64, manifest summarizer.Manifest) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.casCalls++
	if m.failCAS != nil {
		return 0, m.failCAS
	}
	sk := manifest.Scope.ScopeKey()
	cur, ok := m.manifests[sk]
	if expectedVersion == 0 {
		if ok {
			return 0, records.ErrConflict
		}
		manifest.Version = 1
		m.manifests[sk] = manifest
		return 1, nil
	}
	if !ok || cur.Version != expectedVersion {
		return 0, records.ErrConflict
	}
	manifest.Version = expectedVersion + 1
	m.manifests[sk] = manifest
	return manifest.Version, nil
}

func (m *memArchiveStore) ListManifests(_ context.Context) ([]summarizer.Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]summarizer.Manifest, 0, len(m.manifests))
	for _, manifest := range m.manifests {
		out = append(out, manifest)
	}
	return out, nil
}

type memSegmentCache struct {
	mu        sync.Mutex
	files     map[string]string
	failWrite error
	writes    int
}

func newMemSegmentCache() *memSegmentCache {
	return &memSegmentCache{files: make(map[string]string)}
}

func (c *memSegmentCache) Read(_ context.Context, scopeKey, segID, expectedDigest string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := scopeKey + ":" + segID
	val, ok := c.files[k]
	if !ok {
		return "", records.ErrCacheMiss
	}
	if summarizer.SegmentDigest(val) != expectedDigest {
		delete(c.files, k)
		return "", records.ErrCacheCorrupt
	}
	return val, nil
}

func (c *memSegmentCache) Write(_ context.Context, scopeKey, segID, text, expectedDigest string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	if c.failWrite != nil {
		return c.failWrite
	}
	if summarizer.SegmentDigest(text) != expectedDigest {
		return records.ErrCacheCorrupt
	}
	c.files[scopeKey+":"+segID] = text
	return nil
}

func (c *memSegmentCache) Prune(_ context.Context, activeByScope map[string]map[string]bool, _ int64) (int, int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	var bytes int64
	for k, v := range c.files {
		scopeKey, segID, _ := strings.Cut(k, ":")
		if activeByScope != nil && activeByScope[scopeKey][segID] {
			continue
		}
		bytes += int64(len(v))
		removed++
		delete(c.files, k)
	}
	return removed, bytes, nil
}

type memArchiveRecords struct {
	mu   sync.Mutex
	docs map[string]records.Document
}

func newMemArchiveRecords() *memArchiveRecords {
	return &memArchiveRecords{docs: make(map[string]records.Document)}
}

func (r *memArchiveRecords) Get(_ context.Context, bucket, key string) (records.Document, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.docs[bucket+"\x00"+key]
	if !ok {
		return records.Document{}, sql.ErrNoRows
	}
	return d, nil
}

func (r *memArchiveRecords) List(_ context.Context, bucket string) ([]records.Document, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []records.Document
	prefix := bucket + "\x00"
	for k, d := range r.docs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (r *memArchiveRecords) Put(_ context.Context, bucket, key string, value any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	k := bucket + "\x00" + key
	v := r.docs[k].Version + 1
	r.docs[k] = records.Document{Key: key, Version: v, Data: raw}
	return nil
}

func TestContextArchivePublishReadRebuildAndSearchAllSources(t *testing.T) {
	ctx := context.Background()
	store := newMemArchiveStore()
	cache := newMemSegmentCache()
	recs := newMemArchiveRecords()
	archive := &ContextArchive{Store: store, Records: recs, Cache: cache}

	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_1"}
	scopeKey := scope.ScopeKey()
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)

	// 1. SourceSegmentStore segment.
	segStore, textStore, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope:        scope,
		RawText:      "First exchange about database lock retry policy.",
		StartOrdinal: 0,
		EndOrdinal:   2,
		Title:        "Lock retry policy",
		CreatedAt:    now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. SourceBoundary segment (simulating settled checkpoint).
	boundaryMsgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Show migration error"}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Encountered SQLITE_BUSY during migration"}}},
	}
	if err := recs.Put(ctx, "boundaries", "run_1:3", Boundary{
		RunID:      "run_1",
		Checkpoint: 3,
		Snapshot: agent.Snapshot{
			RunID:   "run_1",
			Version: 3,
			Agent:   agent.AgentSnapshot{Transcript: boundaryMsgs},
		},
	}); err != nil {
		t.Fatal(err)
	}
	segBoundary, _, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: scope,
		Source: summarizer.SourceRef{
			Kind:         summarizer.SourceBoundary,
			Namespace:    "boundaries",
			Key:          "run_1:3",
			RunID:        "run_1",
			StartOrdinal: 0,
			EndOrdinal:   2,
		},
		Messages:     boundaryMsgs,
		StartOrdinal: 2,
		EndOrdinal:   4,
		Title:        "Boundary migration error",
		CreatedAt:    now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. SourceCompactionArchive segment.
	compMsgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "Check busy_timeout setting"}}},
		{Role: ai.RoleAssistant, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "busy_timeout is 5000ms"}}},
	}
	if err := recs.Put(ctx, compactionArchiveBucket, "run_1:4", compactionArchive{
		Before: agent.Snapshot{
			RunID:   "run_1",
			Version: 4,
			Agent:   agent.AgentSnapshot{Transcript: compMsgs},
		},
		State:   "committed",
		Session: "sess_1",
	}); err != nil {
		t.Fatal(err)
	}
	segComp, _, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: scope,
		Source: summarizer.SourceRef{
			Kind:         summarizer.SourceCompactionArchive,
			Namespace:    compactionArchiveBucket,
			Key:          "run_1:4",
			RunID:        "run_1",
			StartOrdinal: 0,
			EndOrdinal:   2,
		},
		Messages:     compMsgs,
		StartOrdinal: 4,
		EndOrdinal:   6,
		Title:        "Compaction archive busy_timeout",
		CreatedAt:    now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Policy-authorized SourceToolOutputArchive segment.
	toolResp := tools.ToolResponse{
		Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "go test PASS\nFINAL_TOOL_MARKER: all green"}},
	}
	if err := recs.Put(ctx, toolOutputArchiveBucket, "run_1:call_99", struct {
		RunID, ToolCallID, Tool string
		Response                tools.ToolResponse
	}{"run_1", "call_99", "bash", toolResp}); err != nil {
		t.Fatal(err)
	}
	toolText := summarizer.FormatToolOutputText("bash", "call_99", toolContentBlocksToAI(toolResp.Content), false)
	segTool, _, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: scope,
		Source: summarizer.SourceRef{
			Kind:         summarizer.SourceToolOutputArchive,
			Namespace:    toolOutputArchiveBucket,
			Key:          "run_1:call_99",
			RunID:        "run_1",
			StartOrdinal: 6,
			EndOrdinal:   7,
			Authorized:   true,
			OperationID:  "call_99",
		},
		RawText:       toolText,
		StartOrdinal:  6,
		EndOrdinal:    7,
		OperationRefs: []string{"call_99"},
		Title:         "Authorized bash test output",
		CreatedAt:     now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	allSegs := []summarizer.Segment{segStore, segBoundary, segComp, segTool}
	entries := make([]summarizer.IndexEntry, len(allSegs))
	segIDs := make([]string, len(allSegs))
	for i, s := range allSegs {
		entries[i] = summarizer.IndexEntryFromSegment(s)
		segIDs[i] = s.ID
	}
	page := summarizer.BuildIndexPage(scopeKey, 1, 1, entries, now.Add(3*time.Minute))
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       "run_1",
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 7, TailStart: 7, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    segIDs,
		IndexPageIDs:  []string{page.ID},
	}

	published, err := archive.PublishRevision(ctx, scope, manifest, allSegs, map[string]string{segStore.ID: textStore}, []summarizer.IndexPage{page})
	if err != nil {
		t.Fatalf("PublishRevision: %v", err)
	}
	if published.Version != 1 {
		t.Fatalf("published version = %d, want 1", published.Version)
	}

	// Cache hit for warmed segment.
	hit, err := archive.ReadSegment(ctx, scope, segStore.ID)
	if err != nil || !hit.FromCache || hit.Reconstructed || hit.Text != textStore {
		t.Fatalf("expected cache hit for segStore, got %+v err=%v", hit, err)
	}

	// Corrupt cache for segStore -> transparently rebuilt from durable store without inference.
	cache.files[scopeKey+":"+segStore.ID] = "corrupted cache bytes"
	rebuiltStore, err := archive.ReadSegment(ctx, scope, segStore.ID)
	if err != nil || rebuiltStore.FromCache || !rebuiltStore.Reconstructed || rebuiltStore.Text != textStore {
		t.Fatalf("expected zero-inference rebuild after cache corruption, got %+v err=%v", rebuiltStore, err)
	}
	// Cache should be regenerated now.
	hitAgain, err := archive.ReadSegment(ctx, scope, segStore.ID)
	if err != nil || !hitAgain.FromCache {
		t.Fatalf("expected regenerated cache hit, got %+v err=%v", hitAgain, err)
	}

	// Clear entire cache (simulating cache deletion + restart) and verify zero-inference
	// reconstruction across Boundary, CompactionArchive, and ToolOutputArchive.
	cache.files = make(map[string]string)

	for _, tc := range []struct {
		name string
		id   string
		want string
	}{
		{"boundary", segBoundary.ID, "SQLITE_BUSY during migration"},
		{"compaction", segComp.ID, "busy_timeout is 5000ms"},
		{"tool_output", segTool.ID, "FINAL_TOOL_MARKER: all green"},
	} {
		res, err := archive.ReadSegment(ctx, scope, tc.id)
		if err != nil {
			t.Fatalf("ReadSegment(%s): %v", tc.name, err)
		}
		if res.FromCache || !res.Reconstructed {
			t.Fatalf("%s: expected FromCache=false Reconstructed=true, got %+v", tc.name, res)
		}
		if !strings.Contains(res.Text, tc.want) {
			t.Fatalf("%s: reconstructed text missing %q: %q", tc.name, tc.want, res.Text)
		}
	}

	// Search works seamlessly across all reconstructed sources.
	searchRes, err := archive.Search(ctx, scope, "FINAL_TOOL_MARKER", 0, 5)
	if err != nil || searchRes.Response.TotalCount != 1 || searchRes.Response.Results[0].SegmentID != segTool.ID {
		t.Fatalf("unexpected Search result: %+v err=%v", searchRes, err)
	}

	// Cross-scope isolation check.
	otherScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_other"}
	if _, err := archive.ReadSegment(ctx, otherScope, segStore.ID); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("expected ErrSegmentNotAuthorized for cross-scope read, got %v", err)
	}
	privateChild := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_1", PrivateRunID: "child_1"}
	if _, err := archive.ReadSegment(ctx, privateChild, segStore.ID); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("expected ErrSegmentNotAuthorized for child private scope reading root seg, got %v", err)
	}
}

func TestContextArchiveFailureInjectionBeforeAndAfterCAS(t *testing.T) {
	ctx := context.Background()
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_fail"}
	seg, text, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope:        scope,
		RawText:      "Important archival content",
		StartOrdinal: 0,
		EndOrdinal:   2,
		Title:        "Archival content",
	})
	if err != nil {
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(scope.ScopeKey(), 1, 1, []summarizer.IndexEntry{summarizer.IndexEntryFromSegment(seg)}, time.Now().UTC())
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 2, TailStart: 2, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    []string{seg.ID},
		IndexPageIDs:  []string{page.ID},
	}

	// 1. Failure BEFORE CAS (PutIndexPage fails) -> CASManifest is NEVER called and no manifest exists.
	storeBefore := newMemArchiveStore()
	storeBefore.failPutIndexPage = errors.New("disk full on index page")
	archiveBefore := &ContextArchive{Store: storeBefore, Cache: newMemSegmentCache()}
	if _, err := archiveBefore.PublishRevision(ctx, scope, manifest, []summarizer.Segment{seg}, map[string]string{seg.ID: text}, []summarizer.IndexPage{page}); err == nil {
		t.Fatal("expected PublishRevision to fail when PutIndexPage fails")
	}
	if storeBefore.casCalls != 0 {
		t.Fatalf("CASManifest must NOT be called when dependency write fails; calls=%d", storeBefore.casCalls)
	}
	if _, err := storeBefore.GetManifest(ctx, scope.ScopeKey()); !errors.Is(err, records.ErrNotFound) {
		t.Fatalf("expected no published manifest after pre-CAS failure, got %v", err)
	}

	// 2. Failure AFTER CAS (cache Write fails) -> revision remains durably published and readable!
	storeAfter := newMemArchiveStore()
	failingCache := newMemSegmentCache()
	failingCache.failWrite = errors.New("read-only cache fs")
	archiveAfter := &ContextArchive{Store: storeAfter, Cache: failingCache}
	published, err := archiveAfter.PublishRevision(ctx, scope, manifest, []summarizer.Segment{seg}, map[string]string{seg.ID: text}, []summarizer.IndexPage{page})
	if err != nil || published.Version != 1 {
		t.Fatalf("cache failure after CAS must NOT fail published revision: pub=%+v err=%v", published, err)
	}
	res, err := archiveAfter.ReadSegment(ctx, scope, seg.ID)
	if err != nil || res.Text != text || !res.Reconstructed {
		t.Fatalf("expected durable reconstruction even when cache writes fail: res=%+v err=%v", res, err)
	}

	// 3. Corrupted durable payload fails observably with ErrSegmentDigestMismatch.
	p := storeAfter.payloads[scope.ScopeKey()+":"+seg.ID]
	p.Text = "tampered durable payload"
	storeAfter.payloads[scope.ScopeKey()+":"+seg.ID] = p
	if _, err := archiveAfter.ReadSegment(ctx, scope, seg.ID); !errors.Is(err, ErrSegmentDigestMismatch) {
		t.Fatalf("expected ErrSegmentDigestMismatch on corrupted durable payload, got %v", err)
	}

	// 4. Missing durable payload fails observably with ErrSegmentOriginUnavailable.
	delete(storeAfter.payloads, scope.ScopeKey()+":"+seg.ID)
	if _, err := archiveAfter.ReadSegment(ctx, scope, seg.ID); !errors.Is(err, ErrSegmentOriginUnavailable) {
		t.Fatalf("expected ErrSegmentOriginUnavailable on missing durable payload, got %v", err)
	}
}

func TestContextArchiveToolOutputPolicyRejectsSubagentAndUnauthorized(t *testing.T) {
	ctx := context.Background()
	store := newMemArchiveStore()
	recs := newMemArchiveRecords()
	archive := &ContextArchive{Store: store, Records: recs}
	scope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_policy"}

	// Human-only subagent tool output stored in records must NEVER be readable via context archive.
	subResp := tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: "private child report"}}}
	if err := recs.Put(ctx, toolOutputArchiveBucket, "run_1:call_sub", struct {
		RunID, ToolCallID, Tool string
		Response                tools.ToolResponse
	}{"run_1", "call_sub", "subagent_wait", subResp}); err != nil {
		t.Fatal(err)
	}
	subText := summarizer.FormatToolOutputText("subagent_wait", "call_sub", toolContentBlocksToAI(subResp.Content), false)
	segSub, _, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: scope,
		Source: summarizer.SourceRef{
			Kind:         summarizer.SourceToolOutputArchive,
			Namespace:    toolOutputArchiveBucket,
			Key:          "run_1:call_sub",
			RunID:        "run_1",
			StartOrdinal: 0,
			EndOrdinal:   1,
			Authorized:   true,
			OperationID:  "call_sub",
		},
		RawText:       subText,
		StartOrdinal:  0,
		EndOrdinal:    1,
		OperationRefs: []string{"call_sub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(scope.ScopeKey(), 1, 1, []summarizer.IndexEntry{summarizer.IndexEntryFromSegment(segSub)}, time.Now().UTC())
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 1, TailStart: 1, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    []string{segSub.ID},
		IndexPageIDs:  []string{page.ID},
	}
	if _, err := archive.PublishRevision(ctx, scope, manifest, []summarizer.Segment{segSub}, nil, []summarizer.IndexPage{page}); err != nil {
		t.Fatalf("PublishRevision: %v", err)
	}
	if _, err := archive.ReadSegment(ctx, scope, segSub.ID); !errors.Is(err, ErrToolOutputUnauthorized) {
		t.Fatalf("expected ErrToolOutputUnauthorized for subagent_* tool output, got %v", err)
	}

	// Unauthorized tool output (Authorized=false) rejected at PublishRevision.
	badSeg := segSub
	badSeg.ID = "seg_unauth"
	badSeg.Source.Authorized = false
	badManifest := manifest
	badManifest.Version = 1
	badManifest.SegmentIDs = []string{badSeg.ID}
	badManifest.IndexPageIDs = nil
	if _, err := archive.PublishRevision(ctx, scope, badManifest, []summarizer.Segment{badSeg}, nil, nil); err == nil {
		t.Fatal("expected PublishRevision to reject unauthorized tool_output_archive segment")
	}
}

func TestContextArchiveForkIsolationAndReadOnlyInspection(t *testing.T) {
	ctx := context.Background()
	store := newMemArchiveStore()
	cache := newMemSegmentCache()
	archive := &ContextArchive{Store: store, Cache: cache}

	srcScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_parent"}
	dstScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_branch", LineageID: "branch_at_4"}
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

	segEarly, textEarly, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: srcScope, RawText: "Early historical turn [0..4)", StartOrdinal: 0, EndOrdinal: 4, Title: "Early turn", CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	segFuture, textFuture, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: srcScope, RawText: "FUTURE_SECRET_TURN [4..8)", StartOrdinal: 4, EndOrdinal: 8, Title: "Future turn", CreatedAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(srcScope.ScopeKey(), 1, 1, []summarizer.IndexEntry{
		summarizer.IndexEntryFromSegment(segEarly),
		summarizer.IndexEntryFromSegment(segFuture),
	}, now.Add(time.Minute))
	srcManifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         srcScope,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 8, TailStart: 8, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		Rules: []summarizer.RuleEntry{
			{ID: "r_early", Quote: "Keep early rule", Origin: summarizer.OriginHumanPrompt, MessageIndex: 1, Scope: summarizer.RuleScopeSession, Status: summarizer.RuleStatusActive},
			{ID: "r_future", Quote: "Future rule must not leak", Origin: summarizer.OriginHumanPrompt, MessageIndex: 6, Scope: summarizer.RuleScopeSession, Status: summarizer.RuleStatusActive},
		},
		SegmentIDs:   []string{segEarly.ID, segFuture.ID},
		IndexPageIDs: []string{page.ID},
	}
	if _, err := archive.PublishRevision(ctx, srcScope, srcManifest, []summarizer.Segment{segEarly, segFuture}, map[string]string{
		segEarly.ID:  textEarly,
		segFuture.ID: textFuture,
	}, []summarizer.IndexPage{page}); err != nil {
		t.Fatalf("PublishRevision src: %v", err)
	}

	// Fork at maxOrdinal = 4: only segEarly (EndOrdinal=4) and r_early (MessageIndex=1) belong to branch.
	forked, err := archive.ForkArchive(ctx, srcScope, dstScope, 4)
	if err != nil {
		t.Fatalf("ForkArchive: %v", err)
	}
	if len(forked.SegmentIDs) != 1 {
		t.Fatalf("expected 1 segment in forked manifest, got %d (%v)", len(forked.SegmentIDs), forked.SegmentIDs)
	}
	if len(forked.Rules) != 1 || forked.Rules[0].ID != "r_early" {
		t.Fatalf("future rules leaked into fork: %+v", forked.Rules)
	}
	if forked.Boundary.PrefixCount != 4 {
		t.Fatalf("forked PrefixCount = %d, want 4", forked.Boundary.PrefixCount)
	}

	// Branch cannot access parent's future segment ID OR parent's original segment ID.
	if _, err := archive.ReadSegment(ctx, dstScope, segFuture.ID); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("fork accessed parent future segment: %v", err)
	}
	if _, err := archive.ReadSegment(ctx, dstScope, segEarly.ID); !errors.Is(err, ErrSegmentNotAuthorized) {
		t.Fatalf("fork accessed parent scope segment ID directly: %v", err)
	}
	// Branch search NEVER returns future content.
	futureSearch, err := archive.Search(ctx, dstScope, "FUTURE_SECRET_TURN", 0, 5)
	if err != nil || futureSearch.Response.TotalCount != 0 {
		t.Fatalf("future content leaked in fork search: %+v err=%v", futureSearch, err)
	}
	// Branch CAN read its own forked early segment even after cache clear.
	cache.files = make(map[string]string)
	forkRead, err := archive.ReadSegment(ctx, dstScope, forked.SegmentIDs[0])
	if err != nil || forkRead.Text != textEarly || !forkRead.Reconstructed {
		t.Fatalf("fork failed to reconstruct its own early segment: %+v err=%v", forkRead, err)
	}

	// Offline passive ReadOnly inspection reads without writing cache and rejects mutations.
	roCache := newMemSegmentCache()
	roArchive := &ContextArchive{Store: store, Cache: roCache, ReadOnly: true}
	roRead, err := roArchive.ReadSegment(ctx, dstScope, forked.SegmentIDs[0])
	if err != nil || roRead.Text != textEarly || roCache.writes != 0 {
		t.Fatalf("read-only archive failed or wrote cache: res=%+v writes=%d err=%v", roRead, roCache.writes, err)
	}
	if _, err := roArchive.ForkArchive(ctx, srcScope, dstScope, 4); !errors.Is(err, ErrArchiveReadOnly) {
		t.Fatalf("expected ErrArchiveReadOnly on ForkArchive, got %v", err)
	}
	if !slices.Contains(forked.SegmentIDs, forked.SegmentIDs[0]) {
		t.Fatal("sanity check failed")
	}
}

func TestContextArchiveForkTruncationClearsSummaryTaskNotesAndPrunedRules(t *testing.T) {
	ctx := context.Background()
	store := newMemArchiveStore()
	cache := newMemSegmentCache()
	archive := &ContextArchive{Store: store, Cache: cache}

	srcScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_trunc_src"}
	dstScope := summarizer.ContextScope{Workspace: "/repo", SessionID: "sess_trunc_dst", LineageID: "branch_at_2"}
	now := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)

	segEarly, textEarly, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: srcScope, RawText: "Early [0..2)", StartOrdinal: 0, EndOrdinal: 2, Title: "Early", CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	segLate, textLate, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope: srcScope, RawText: "Late [2..6)", StartOrdinal: 2, EndOrdinal: 6, Title: "Late", CreatedAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(srcScope.ScopeKey(), 1, 1, []summarizer.IndexEntry{
		summarizer.IndexEntryFromSegment(segEarly),
		summarizer.IndexEntryFromSegment(segLate),
	}, now.Add(time.Minute))
	srcManifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         srcScope,
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 6, TailStart: 6, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		Rules: []summarizer.RuleEntry{
			{ID: "r_keep", Quote: "Early rule", Origin: summarizer.OriginHumanPrompt, OriginOrdinal: 0, OriginSegmentID: segEarly.ID, Scope: summarizer.RuleScopeSession, Status: summarizer.RuleStatusActive},
			{ID: "r_drop_seg", Quote: "Pruned segment rule", Origin: summarizer.OriginHumanPrompt, OriginOrdinal: 0, OriginSegmentID: segLate.ID, Scope: summarizer.RuleScopeSession, Status: summarizer.RuleStatusActive},
			{ID: "r_drop_ord", Quote: "Future ordinal rule", Origin: summarizer.OriginHumanPrompt, OriginOrdinal: 4, Scope: summarizer.RuleScopeSession, Status: summarizer.RuleStatusActive},
		},
		Task:          summarizer.TaskState{Objective: "Future task"},
		Summary:       summarizer.SummaryLayer{Markdown: "## Decisions\nFuture info\n## Outcomes\nDone", CoverageCount: 6},
		NotesConsumed: 5,
		SegmentIDs:    []string{segEarly.ID, segLate.ID},
		IndexPageIDs:  []string{page.ID},
	}
	if _, err := archive.PublishRevision(ctx, srcScope, srcManifest, []summarizer.Segment{segEarly, segLate}, map[string]string{
		segEarly.ID: textEarly,
		segLate.ID:  textLate,
	}, []summarizer.IndexPage{page}); err != nil {
		t.Fatal(err)
	}

	forked, err := archive.ForkArchive(ctx, srcScope, dstScope, 2)
	if err != nil {
		t.Fatalf("ForkArchive: %v", err)
	}
	if len(forked.Rules) != 1 || forked.Rules[0].ID != "r_keep" {
		t.Fatalf("expected only r_keep retained, got %+v", forked.Rules)
	}
	if len(forked.SegmentIDs) != 1 || forked.Rules[0].OriginSegmentID != forked.SegmentIDs[0] {
		t.Fatalf("expected r_keep.OriginSegmentID remapped to %v, got %q", forked.SegmentIDs, forked.Rules[0].OriginSegmentID)
	}
	if forked.Summary.Content() != "" || forked.Summary.CoverageCount != 0 {
		t.Fatalf("expected summary cleared on truncation, got %+v", forked.Summary)
	}
	if forked.Task.Objective != "" {
		t.Fatalf("expected task cleared on truncation, got %+v", forked.Task)
	}
	if forked.NotesConsumed != 0 {
		t.Fatalf("expected NotesConsumed cleared on truncation, got %d", forked.NotesConsumed)
	}
}

type cutoffRecordingCache struct {
	*memSegmentCache
	called     bool
	gotCutoff  time.Time
	gotMaxByte int64
}

func (c *cutoffRecordingCache) PruneBefore(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64, cutoff time.Time) (int, int64, error) {
	c.called = true
	c.gotCutoff = cutoff
	c.gotMaxByte = maxBytes
	return c.Prune(ctx, activeByScope, maxBytes)
}

func TestContextArchivePruneCacheUsesSnapshotCutoffBeforeListManifests(t *testing.T) {
	ctx := context.Background()
	store := newMemArchiveStore()
	cache := &cutoffRecordingCache{memSegmentCache: newMemSegmentCache()}
	archive := &ContextArchive{Store: store, Cache: cache}

	before := time.Now().Add(-time.Millisecond)
	if _, _, err := archive.PruneCache(ctx, 12345); err != nil {
		t.Fatalf("PruneCache: %v", err)
	}
	after := time.Now().Add(time.Millisecond)
	if !cache.called {
		t.Fatal("expected PruneCache to delegate to PruneBefore when supported")
	}
	if cache.gotMaxByte != 12345 {
		t.Fatalf("expected maxBytes=12345, got %d", cache.gotMaxByte)
	}
	if cache.gotCutoff.Before(before) || cache.gotCutoff.After(after) {
		t.Fatalf("expected cutoff within [%v, %v], got %v", before, after, cache.gotCutoff)
	}
}

func TestCollectLegacyCompactionChainIgnoresPreparedArchives(t *testing.T) {
	ctx := context.Background()
	rec := newMemoryCASStore()
	svc := &Service{Records: rec}
	session := "sess_prepared_ignored"

	marker := summarizer.SummaryMessage("## Legacy summary\n- earlier work")
	markerDigest := summarizer.RewrittenPrefix(marker).Digest
	if markerDigest == "" {
		t.Fatal("expected non-empty marker digest")
	}
	prepared := compactionArchive{
		Session: session,
		State:   "prepared",
	}
	prepared.Before.Agent.Transcript = []ai.Message{
		{Role: ai.RoleUser, Content: []ai.ContentBlock{{Type: ai.ContentText, Text: "original durable prompt"}}},
	}
	prepared.Compaction.Messages = []ai.Message{marker}
	if err := rec.Put(ctx, compactionArchiveBucket, "arch_prepared", prepared); err != nil {
		t.Fatal(err)
	}

	chain, legacyGap, err := svc.collectLegacyCompactionChain(ctx, session, marker)
	if err != nil {
		t.Fatalf("collectLegacyCompactionChain: %v", err)
	}
	if len(chain) != 0 {
		t.Fatalf("expected uncommitted prepared archive to be ignored, got chain len=%d", len(chain))
	}
	if !legacyGap {
		t.Fatal("expected legacyGap=true when only an uncommitted prepared archive matches marker")
	}
}

func TestRecoverPendingCompactionJournalsReturnsCheckpointReadError(t *testing.T) {
	ctx := context.Background()
	rec := newMemoryCASStore()
	session := "sess_prep_read_err"
	mem := &summarizer.Memory{Store: rec}
	ctxData, err := mem.Read(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	ctxData.CommitID = "arch_prep_missing_cp"
	if err := mem.Commit(ctx, session, ctxData); err != nil {
		t.Fatal(err)
	}
	prepared := compactionArchive{
		Session:     session,
		State:       "prepared",
		PrefixCount: 2,
	}
	prepared.Before.RunID = "missing_run_id"
	prepared.Compaction.Messages = []ai.Message{summarizer.SummaryMessage("## Decisions and evidence\n- archived\n## Outcomes and open questions\n- open\n")}
	if err := rec.Put(ctx, compactionArchiveBucket, "arch_prep_missing_cp", prepared); err != nil {
		t.Fatal(err)
	}
	svc := &Service{
		Workspace: "/repo",
		Store: &supervisorExecutionStore{
			loadErr:  agent.ErrStateNotFound,
			metadata: Metadata{Workspace: "/repo", SessionID: session},
		},
		Records:        rec,
		SessionMemory:  mem,
		ContextArchive: &ContextArchive{Store: newMemArchiveStore()},
	}
	err = svc.RecoverPendingCompactionJournals(ctx, session)
	if err == nil {
		t.Fatal("expected RecoverPendingCompactionJournals to fail when prepared journal checkpoint cannot be read")
	}
	if !strings.Contains(err.Error(), "read checkpoint for prepared journal") {
		t.Fatalf("expected checkpoint read error context, got: %v", err)
	}
	// Journal must remain in state "prepared" rather than advancing without a published manifest.
	after, _, readErr := svc.readCompactionArchive(ctx, "arch_prep_missing_cp")
	if readErr != nil {
		t.Fatalf("readCompactionArchive: %v", readErr)
	}
	if after.State != "prepared" {
		t.Fatalf("expected journal to remain prepared, got %q", after.State)
	}
}
