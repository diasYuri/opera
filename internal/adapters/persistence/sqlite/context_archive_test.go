package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
)

func TestContextArchiveDurableStorageAndIdempotency(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "opera.db")
	store, err := Open(ctx, path, "/workspace/a")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	scope := summarizer.ContextScope{Workspace: "/workspace/a", SessionID: "sess_1"}
	scopeKey := scope.ScopeKey()
	seg, text, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope:        scope,
		RawText:      "First archived turn with database is locked",
		StartOrdinal: 0,
		EndOrdinal:   2,
		Title:        "Initial turn",
		CreatedAt:    time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("BuildSegment: %v", err)
	}

	// Digest mismatch rejected before write.
	if err := store.PutSegmentPayload(ctx, scopeKey, seg.ID, text, "bad_digest", seg.SanitizationVersion); !errors.Is(err, records.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch, got %v", err)
	}

	// Put payload + idempotent retry + conflict on mutated payload.
	if err := store.PutSegmentPayload(ctx, scopeKey, seg.ID, text, seg.Digest, seg.SanitizationVersion); err != nil {
		t.Fatalf("PutSegmentPayload: %v", err)
	}
	if err := store.PutSegmentPayload(ctx, scopeKey, seg.ID, text, seg.Digest, seg.SanitizationVersion); err != nil {
		t.Fatalf("idempotent PutSegmentPayload failed: %v", err)
	}
	otherText := "Different text"
	if err := store.PutSegmentPayload(ctx, scopeKey, seg.ID, otherText, summarizer.SegmentDigest(otherText), seg.SanitizationVersion); !errors.Is(err, records.ErrConflict) {
		t.Fatalf("expected ErrConflict on immutable payload overwrite, got %v", err)
	}

	gotPayload, err := store.GetSegmentPayload(ctx, scopeKey, seg.ID)
	if err != nil || gotPayload.Text != text || gotPayload.Digest != seg.Digest {
		t.Fatalf("GetSegmentPayload mismatch: got=%+v err=%v", gotPayload, err)
	}

	// Segment descriptor Put/Get/List + idempotency.
	if err := store.PutSegment(ctx, seg); err != nil {
		t.Fatalf("PutSegment: %v", err)
	}
	if err := store.PutSegment(ctx, seg); err != nil {
		t.Fatalf("idempotent PutSegment: %v", err)
	}
	gotSeg, err := store.GetSegment(ctx, scopeKey, seg.ID)
	if err != nil || gotSeg.Digest != seg.Digest {
		t.Fatalf("GetSegment mismatch: got=%+v err=%v", gotSeg, err)
	}
	segs, err := store.ListSegments(ctx, scopeKey)
	if err != nil || len(segs) != 1 || segs[0].ID != seg.ID {
		t.Fatalf("ListSegments mismatch: got=%+v err=%v", segs, err)
	}

	// Index page Put/Get/List + idempotency.
	page := summarizer.BuildIndexPage(scopeKey, 1, 1, []summarizer.IndexEntry{
		summarizer.IndexEntryFromSegment(seg),
	}, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	if err := store.PutIndexPage(ctx, page); err != nil {
		t.Fatalf("PutIndexPage: %v", err)
	}
	if err := store.PutIndexPage(ctx, page); err != nil {
		t.Fatalf("idempotent PutIndexPage: %v", err)
	}
	gotPage, err := store.GetIndexPage(ctx, scopeKey, page.ID)
	if err != nil || gotPage.Digest != page.Digest {
		t.Fatalf("GetIndexPage mismatch: got=%+v err=%v", gotPage, err)
	}
	pages, err := store.ListIndexPages(ctx, scopeKey)
	if err != nil || len(pages) != 1 || pages[0].ID != page.ID {
		t.Fatalf("ListIndexPages mismatch: got=%+v err=%v", pages, err)
	}

	// Manifest missing -> ErrNotFound, then CAS v0->v1->v2, conflict on stale version.
	if _, err := store.GetManifest(ctx, scopeKey); !errors.Is(err, records.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing manifest, got %v", err)
	}
	m := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       "run_1",
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 2, TailStart: 2, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    []string{seg.ID},
		IndexPageIDs:  []string{page.ID},
	}
	v1, err := store.CASManifest(ctx, 0, m)
	if err != nil || v1 != 1 {
		t.Fatalf("CASManifest v0->v1: v=%d err=%v", v1, err)
	}
	if _, err := store.CASManifest(ctx, 0, m); !errors.Is(err, records.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate v0 CAS, got %v", err)
	}
	m.HeadRun = "run_2"
	v2, err := store.CASManifest(ctx, v1, m)
	if err != nil || v2 != 2 {
		t.Fatalf("CASManifest v1->v2: v=%d err=%v", v2, err)
	}
	loaded, err := store.GetManifest(ctx, scopeKey)
	if err != nil || loaded.Version != 2 || loaded.HeadRun != "run_2" {
		t.Fatalf("GetManifest mismatch: got=%+v err=%v", loaded, err)
	}
	allManifests, err := store.ListManifests(ctx)
	if err != nil || len(allManifests) != 1 || allManifests[0].Version != 2 {
		t.Fatalf("ListManifests mismatch: got=%+v err=%v", allManifests, err)
	}
}

func TestContextArchiveConcurrentConnectionsCAS(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.db")

	// Open two separate SQLite store connections (simulating two OS processes).
	s1, err := Open(ctx, path, "/workspace/c")
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(ctx, path, "/workspace/c")
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	scope := summarizer.ContextScope{Workspace: "/workspace/c", SessionID: "sess_race"}
	base := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       "run_init",
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 0, TailStart: 0, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
	}
	v1, err := s1.CASManifest(ctx, 0, base)
	if err != nil || v1 != 1 {
		t.Fatalf("initial CASManifest: v=%d err=%v", v1, err)
	}

	// Race two separate connections attempting CAS from v1 -> v2 simultaneously.
	var (
		wg        sync.WaitGroup
		wins      atomic.Int32
		conflicts atomic.Int32
		otherErrs atomic.Int32
		start     = make(chan struct{})
	)
	attempt := func(st *Store, headRun string) {
		defer wg.Done()
		<-start
		cand := base
		cand.HeadRun = headRun
		_, err := st.CASManifest(ctx, v1, cand)
		switch {
		case err == nil:
			wins.Add(1)
		case errors.Is(err, records.ErrConflict):
			conflicts.Add(1)
		default:
			t.Errorf("unexpected CAS error from %s: %v", headRun, err)
			otherErrs.Add(1)
		}
	}

	wg.Add(2)
	go attempt(s1, "run_proc_a")
	go attempt(s2, "run_proc_b")
	close(start)
	wg.Wait()

	if otherErrs.Load() != 0 {
		t.Fatalf("unexpected non-conflict errors: %d", otherErrs.Load())
	}
	if wins.Load() != 1 || conflicts.Load() != 1 {
		t.Fatalf("expected exactly 1 CAS win and 1 conflict across concurrent connections, got wins=%d conflicts=%d", wins.Load(), conflicts.Load())
	}
	got, err := s2.GetManifest(ctx, scope.ScopeKey())
	if err != nil || got.Version != 2 {
		t.Fatalf("expected manifest version 2 after race, got %+v err=%v", got, err)
	}
}
