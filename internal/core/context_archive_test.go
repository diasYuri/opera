package core_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/diasYuri/opera/internal/core"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent/agenttest"
)

func TestContextArchiveRestartRebuildAndOfflinePassiveInspection(t *testing.T) {
	ctx := context.Background()
	cfg := configuration(t)
	provider := agenttest.NewScriptProvider(t)

	rt1 := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	archive1 := rt1.Service.ContextArchive
	if archive1 == nil || archive1.ReadOnly || archive1.Cache == nil {
		closeRuntime(t, rt1)
		t.Fatalf("expected writable ContextArchive with cache in headless runtime, got %+v", archive1)
	}

	scope := summarizer.ContextScope{Workspace: cfg.Paths.Workspace, SessionID: "sess_e2e"}
	seg, payload, err := summarizer.BuildSegment(summarizer.BuildSegmentInput{
		Scope:        scope,
		RawText:      "Diagnostic log tail: database is locked on SQLite migration step 2",
		StartOrdinal: 0,
		EndOrdinal:   4,
		Title:        "Migration lock",
		CreatedAt:    time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC),
	})
	if err != nil {
		closeRuntime(t, rt1)
		t.Fatal(err)
	}
	page := summarizer.BuildIndexPage(scope.ScopeKey(), 1, 1, []summarizer.IndexEntry{
		summarizer.IndexEntryFromSegment(seg),
	}, time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC))
	manifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         scope,
		HeadRun:       "run_e2e",
		Boundary:      summarizer.ManifestBoundary{PrefixCount: 4, TailStart: 4, PinnedRequestIndex: -1},
		Counter:       summarizer.NewLocalCounter("m", summarizer.DefaultBudgetPolicy()).Spec(),
		SegmentIDs:    []string{seg.ID},
		IndexPageIDs:  []string{page.ID},
	}

	published, err := archive1.PublishRevision(ctx, scope, manifest, []summarizer.Segment{seg}, map[string]string{seg.ID: payload}, []summarizer.IndexPage{page})
	if err != nil || published.Version != 1 {
		closeRuntime(t, rt1)
		t.Fatalf("PublishRevision: pub=%+v err=%v", published, err)
	}

	// Verify private cache was populated under $OPERA_DATA_DIR/cache/context-segments.
	cacheRoot := filepath.Join(cfg.Paths.Data, "cache", "context-segments")
	if _, err := os.Stat(filepath.Join(cacheRoot, scope.ScopeKey(), seg.ID+".seg")); err != nil {
		closeRuntime(t, rt1)
		t.Fatalf("expected warmed cache file: %v", err)
	}

	closeRuntime(t, rt1)

	// Delete the entire private cache directory to simulate cache loss + restart.
	if err := os.RemoveAll(cacheRoot); err != nil {
		t.Fatalf("remove cache dir: %v", err)
	}

	// 1. Offline passive inspection reads & searches archive WITHOUT Backstage or writing cache files.
	inspection, err := core.Open(ctx, cfg, core.Options{Profile: core.ProfileInspection})
	if err != nil {
		t.Fatalf("open inspection: %v", err)
	}
	if inspection.Service.Backstage != nil {
		closeRuntime(t, inspection)
		t.Fatal("inspection profile must not start Backstage workers")
	}
	if inspection.Service.ContextArchive == nil || !inspection.Service.ContextArchive.ReadOnly || inspection.Service.ContextArchive.Cache != nil {
		closeRuntime(t, inspection)
		t.Fatalf("expected read-only ContextArchive without cache in inspection profile, got %+v", inspection.Service.ContextArchive)
	}
	roRead, err := inspection.Service.ContextArchive.ReadSegment(ctx, scope, seg.ID)
	if err != nil || roRead.Text != payload || !roRead.Reconstructed {
		closeRuntime(t, inspection)
		t.Fatalf("inspection ReadSegment failed: res=%+v err=%v", roRead, err)
	}
	if _, err := os.Stat(cacheRoot); !errors.Is(err, os.ErrNotExist) {
		closeRuntime(t, inspection)
		t.Fatalf("offline passive inspection must not create cache files: %v", err)
	}
	if _, err := inspection.Service.ContextArchive.PublishRevision(ctx, scope, manifest, nil, nil, nil); !errors.Is(err, execution.ErrArchiveReadOnly) {
		closeRuntime(t, inspection)
		t.Fatalf("expected ErrArchiveReadOnly on inspection publish, got %v", err)
	}
	closeRuntime(t, inspection)

	// 2. Restart execution runtime: zero-inference rebuild succeeds and regenerates private cache.
	rt2 := openContextRuntime(t, ctx, cfg, namedProvider{provider}, core.Options{Profile: core.ProfileHeadless})
	defer closeRuntime(t, rt2)

	rebuilt, err := rt2.Service.ContextArchive.ReadSegment(ctx, scope, seg.ID)
	if err != nil || rebuilt.Text != payload || rebuilt.FromCache || !rebuilt.Reconstructed {
		t.Fatalf("expected zero-inference rebuild after restart, got %+v err=%v", rebuilt, err)
	}
	if len(provider.Requests()) != 0 {
		t.Fatalf("reconstruction must not invoke model inference; got %d provider calls", len(provider.Requests()))
	}
	// Second read hits regenerated cache.
	hit, err := rt2.Service.ContextArchive.ReadSegment(ctx, scope, seg.ID)
	if err != nil || !hit.FromCache || hit.Text != payload {
		t.Fatalf("expected cache hit after rebuild, got %+v err=%v", hit, err)
	}
}
