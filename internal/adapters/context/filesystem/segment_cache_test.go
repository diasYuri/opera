package contextfiles

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func sha256Hex(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

func TestSegmentCacheAtomicWriteReadPermissionsAndDigestVerification(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cache, err := NewSegmentCache(dataDir)
	if err != nil {
		t.Fatalf("NewSegmentCache: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(cache.Root()), "/cache/context-segments") {
		t.Fatalf("unexpected cache root %q", cache.Root())
	}

	scopeKey := "scope_alpha_123"
	segID := "seg_001122334455"
	content := "sanitized segment content with unicode: café 日本語"
	digest := sha256Hex(content)

	// Missing entry -> ErrCacheMiss.
	if _, err := cache.Read(ctx, scopeKey, segID, digest); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected ErrCacheMiss, got %v", err)
	}

	// Reject mismatched digest on Write.
	if err := cache.Write(ctx, scopeKey, segID, content, "wrong_digest"); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("expected ErrCacheCorrupt on write digest mismatch, got %v", err)
	}

	// Atomic write & read back.
	if err := cache.Write(ctx, scopeKey, segID, content, digest); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := cache.Read(ctx, scopeKey, segID, digest)
	if err != nil || got != content {
		t.Fatalf("Read mismatch: got=%q err=%v", got, err)
	}

	// Verify 0700 directory and 0600 file permissions on Unix.
	if runtime.GOOS != "windows" {
		rootInfo, err := os.Stat(cache.Root())
		if err != nil {
			t.Fatal(err)
		}
		if perm := rootInfo.Mode().Perm(); perm != 0700 {
			t.Fatalf("cache root perm = %#o, want 0700", perm)
		}
		scopeDir := filepath.Join(cache.Root(), scopeKey)
		scopeInfo, err := os.Stat(scopeDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := scopeInfo.Mode().Perm(); perm != 0700 {
			t.Fatalf("scope dir perm = %#o, want 0700", perm)
		}
		segPath := filepath.Join(scopeDir, segID+segmentFileExt)
		fileInfo, err := os.Stat(segPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0600 {
			t.Fatalf("segment file perm = %#o, want 0600", perm)
		}
	}

	// Corrupt the cached file on disk -> Read returns ErrCacheCorrupt and removes it.
	segPath := filepath.Join(cache.Root(), scopeKey, segID+segmentFileExt)
	if err := os.WriteFile(segPath, []byte("tampered bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Read(ctx, scopeKey, segID, digest); !errors.Is(err, ErrCacheCorrupt) {
		t.Fatalf("expected ErrCacheCorrupt on tampered file, got %v", err)
	}
	if _, err := os.Stat(segPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt cache file was not removed: %v", err)
	}
}

func TestSegmentCachePruneOrphansAndQuotaPreservingActiveSegments(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cache, err := NewSegmentCache(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	s1 := "scope_one"
	sOrphan := "scope_orphan"
	activeText := strings.Repeat("A", 120)
	orphanText := strings.Repeat("O", 120)
	otherScopeText := strings.Repeat("X", 120)

	if err := cache.Write(ctx, s1, "seg_active", activeText, sha256Hex(activeText)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Write(ctx, s1, "seg_orphan", orphanText, sha256Hex(orphanText)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Write(ctx, sOrphan, "seg_stale", otherScopeText, sha256Hex(otherScopeText)); err != nil {
		t.Fatal(err)
	}
	// Plant a leftover temp file in s1.
	tmpFile := filepath.Join(cache.Root(), s1, segmentTempPrefix+"crash")
	if err := os.WriteFile(tmpFile, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}

	// Even with maxBytes smaller than activeText, active segments MUST NEVER be deleted.
	active := map[string]map[string]bool{
		s1: {"seg_active": true},
	}
	removed, reclaimed, err := cache.Prune(ctx, active, 10)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 3 || reclaimed <= 0 {
		t.Fatalf("expected 3 orphan/temp files removed, got removed=%d reclaimed=%d", removed, reclaimed)
	}
	// Active segment still readable.
	if got, err := cache.Read(ctx, s1, "seg_active", sha256Hex(activeText)); err != nil || got != activeText {
		t.Fatalf("active segment was lost during prune: got=%q err=%v", got, err)
	}
	// Orphan segment, temp file, and empty orphan scope dir are gone.
	if _, err := cache.Read(ctx, s1, "seg_orphan", sha256Hex(orphanText)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected seg_orphan removed, got %v", err)
	}
	if _, err := os.Stat(tmpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file removed, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache.Root(), sOrphan)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty orphan scope directory removed, got %v", err)
	}

	// Quota eviction without active pins evicts oldest files first.
	t1 := strings.Repeat("1", 100)
	t2 := strings.Repeat("2", 100)
	t3 := strings.Repeat("3", 100)
	if err := cache.Write(ctx, "quota_scope", "seg_old", t1, sha256Hex(t1)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Write(ctx, "quota_scope", "seg_mid", t2, sha256Hex(t2)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Write(ctx, "quota_scope", "seg_new", t3, sha256Hex(t3)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(filepath.Join(cache.Root(), "quota_scope", "seg_old.seg"), now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(filepath.Join(cache.Root(), "quota_scope", "seg_mid.seg"), now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(filepath.Join(cache.Root(), "quota_scope", "seg_new.seg"), now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	// Also keep s1/seg_active newer so quota leaves seg_new + seg_active (220 bytes).
	_ = os.Chtimes(filepath.Join(cache.Root(), s1, "seg_active.seg"), now, now)

	removed, _, err = cache.Prune(ctx, nil, 250)
	if err != nil {
		t.Fatalf("quota Prune: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 oldest files evicted under quota, got %d", removed)
	}
	if _, err := cache.Read(ctx, "quota_scope", "seg_old", sha256Hex(t1)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected seg_old evicted, got %v", err)
	}
	if _, err := cache.Read(ctx, "quota_scope", "seg_new", sha256Hex(t3)); err != nil {
		t.Fatalf("expected seg_new retained, got %v", err)
	}
}

func TestSegmentCachePruneBeforeEvictsOnlyOldestStrictlyBeforeCutoff(t *testing.T) {
	ctx := context.Background()
	cache, err := NewSegmentCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scope := "scope_cutoff"
	pOld := strings.Repeat("O", 100)
	pMid := strings.Repeat("M", 100)
	pNew := strings.Repeat("N", 100)
	for _, item := range []struct{ id, body string }{
		{"seg_old", pOld},
		{"seg_mid", pMid},
		{"seg_new", pNew},
	} {
		if err := cache.Write(ctx, scope, item.id, item.body, sha256Hex(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := time.Now()
	_ = os.Chtimes(filepath.Join(cache.Root(), scope, "seg_old.seg"), cutoff.Add(-3*time.Hour), cutoff.Add(-3*time.Hour))
	_ = os.Chtimes(filepath.Join(cache.Root(), scope, "seg_mid.seg"), cutoff.Add(-2*time.Hour), cutoff.Add(-2*time.Hour))
	_ = os.Chtimes(filepath.Join(cache.Root(), scope, "seg_new.seg"), cutoff.Add(time.Minute), cutoff.Add(time.Minute))

	// All 3 are active, but quota is 150 bytes: only files strictly older than cutoff are eligible.
	active := map[string]map[string]bool{
		scope: {"seg_old": true, "seg_mid": true, "seg_new": true},
	}
	removed, _, err := cache.PruneBefore(ctx, active, 150, cutoff)
	if err != nil {
		t.Fatalf("PruneBefore: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 old active files evicted under quota, got %d", removed)
	}
	if _, err := cache.Read(ctx, scope, "seg_old", sha256Hex(pOld)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected seg_old evicted, got %v", err)
	}
	if _, err := cache.Read(ctx, scope, "seg_new", sha256Hex(pNew)); err != nil {
		t.Fatalf("expected seg_new (after cutoff) preserved, got %v", err)
	}
}

func TestSegmentCacheRejectsPathTraversalAndSymlinks(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cache, err := NewSegmentCache(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	text := "payload"
	digest := sha256Hex(text)

	// Path traversal inputs must fail with ErrInvalidPath.
	for _, tc := range [][2]string{
		{"../escape", "seg_1"},
		{"scope_1", "../escape"},
		{"scope/nested", "seg_1"},
		{"scope_1", "a/b"},
		{"", "seg_1"},
		{"scope_1", ""},
		{".", "seg_1"},
		{"scope_1", ".."},
	} {
		if err := cache.Write(ctx, tc[0], tc[1], text, digest); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Write(%q, %q) = %v, want ErrInvalidPath", tc[0], tc[1], err)
		}
		if _, err := cache.Read(ctx, tc[0], tc[1], digest); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Read(%q, %q) = %v, want ErrInvalidPath", tc[0], tc[1], err)
		}
	}

	// Symlink protection (on platforms supporting symlinks without admin privs).
	if runtime.GOOS != "windows" {
		outsideFile := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outsideFile, []byte("precious outside data"), 0600); err != nil {
			t.Fatal(err)
		}
		scopeDir := filepath.Join(cache.Root(), "scope_sym")
		if err := os.MkdirAll(scopeDir, 0700); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(scopeDir, "seg_link.seg")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if _, err := cache.Read(ctx, "scope_sym", "seg_link", sha256Hex("precious outside data")); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("expected ErrInvalidPath for symlink read, got %v", err)
		}
		if err := cache.Write(ctx, "scope_sym", "seg_link", text, digest); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("expected ErrInvalidPath for symlink write, got %v", err)
		}
		// Prune unlinks the symlink itself but NEVER deletes or modifies outsideFile.
		if _, _, err := cache.Prune(ctx, map[string]map[string]bool{}, 1024); err != nil {
			t.Fatalf("Prune with symlink: %v", err)
		}
		gotOutside, err := os.ReadFile(outsideFile)
		if err != nil || string(gotOutside) != "precious outside data" {
			t.Fatalf("outside file was affected by cache prune: %q %v", gotOutside, err)
		}
	}
}
