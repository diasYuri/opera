package contextfiles

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
)

const (
	segmentCacheDirRel = "cache/context-segments"
	segmentFileExt     = ".seg"
	segmentTempPrefix  = ".seg-tmp-"
)

var (
	// ErrCacheMiss reports that a segment cache entry does not exist on disk.
	ErrCacheMiss = records.ErrCacheMiss
	// ErrCacheCorrupt reports that a cached segment failed SHA-256 verification
	// (and was removed so the caller reconstructs from durable storage).
	ErrCacheCorrupt = records.ErrCacheCorrupt
	// ErrInvalidPath reports an unsafe cache identifier, symlink, or path
	// traversal attempt outside the private cache root.
	ErrInvalidPath = errors.New("invalid segment cache path")
)

// SegmentCache manages disposable, digest-verified segment files under
// $OPERA_DATA_DIR/cache/context-segments with 0700 directories, 0600 files,
// atomic writes, quota eviction, and orphan cleanup.
type SegmentCache struct {
	root string
}

// NewSegmentCache constructs a SegmentCache rooted under
// filepath.Join(dataDir, "cache", "context-segments"). It does not touch the
// filesystem until Read/Write/Prune is called.
func NewSegmentCache(dataDir string) (*SegmentCache, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("%w: data directory is required", ErrInvalidPath)
	}
	abs, err := filepath.Abs(filepath.Join(dataDir, filepath.FromSlash(segmentCacheDirRel)))
	if err != nil {
		return nil, err
	}
	return &SegmentCache{root: filepath.Clean(abs)}, nil
}

// Root returns the absolute private cache root directory.
func (c *SegmentCache) Root() string {
	if c == nil {
		return ""
	}
	return c.root
}

// Write atomically persists text for (scopeKey, segID) with 0700 directories
// and 0600 file permissions after verifying SHA-256 against expectedDigest.
func (c *SegmentCache) Write(ctx context.Context, scopeKey, segID, text, expectedDigest string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.root == "" {
		return ErrInvalidPath
	}
	if strings.TrimSpace(expectedDigest) == "" {
		return fmt.Errorf("%w: expected digest is required", ErrCacheCorrupt)
	}
	actual := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	if actual != expectedDigest {
		return fmt.Errorf("%w: write digest %s != expected %s", ErrCacheCorrupt, actual, expectedDigest)
	}

	scopeDir, targetPath, err := c.resolveTarget(scopeKey, segID)
	if err != nil {
		return err
	}
	if err := c.ensurePrivateDir(filepath.Dir(c.root)); err != nil {
		return err
	}
	if err := c.ensurePrivateDir(c.root); err != nil {
		return err
	}
	if err := c.ensurePrivateDir(scopeDir); err != nil {
		return err
	}
	if info, lerr := os.Lstat(targetPath); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: target is not a regular file", ErrInvalidPath)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return lerr
	}

	tmp, err := os.CreateTemp(scopeDir, segmentTempPrefix+"*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	if err = tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err = os.Chmod(tmpPath, 0600); err != nil {
		return err
	}
	if err = os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	return nil
}

// Read returns cached text for (scopeKey, segID) only when its SHA-256 digest
// matches expectedDigest. On miss it returns ErrCacheMiss; on digest mismatch
// or corrupt non-symlink file it removes the corrupt file and returns
// ErrCacheCorrupt.
func (c *SegmentCache) Read(ctx context.Context, scopeKey, segID, expectedDigest string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c == nil || c.root == "" {
		return "", ErrInvalidPath
	}
	scopeDir, targetPath, err := c.resolveTarget(scopeKey, segID)
	if err != nil {
		return "", err
	}
	if err := checkDirNotSymlinkIfExists(c.root); err != nil {
		return "", err
	}
	if err := checkDirNotSymlinkIfExists(scopeDir); err != nil {
		return "", err
	}
	info, err := os.Lstat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrCacheMiss
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: cache entry must not be a symlink", ErrInvalidPath)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: cache entry is not a regular file", ErrCacheCorrupt)
	}

	raw, err := os.ReadFile(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrCacheMiss
	}
	if err != nil {
		return "", err
	}
	actual := fmt.Sprintf("%x", sha256.Sum256(raw))
	if expectedDigest == "" || actual != expectedDigest {
		_ = os.Remove(targetPath)
		return "", fmt.Errorf("%w: cached digest %s != expected %s", ErrCacheCorrupt, actual, expectedDigest)
	}
	return string(raw), nil
}

// Prune removes leftover temporary files, stray/orphan files, and segments not
// referenced by activeByScope, and enforces maxBytes across evictable entries.
// It NEVER deletes segments present in activeByScope and NEVER follows symlinks
// or escapes the cache root directory. Call PruneBefore when enforcing a quota
// against active reconstructible entries using a snapshot timestamp cutoff.
func (c *SegmentCache) Prune(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64) (int, int64, error) {
	return c.prune(ctx, activeByScope, maxBytes, time.Time{})
}

// PruneBefore removes leftover temporary files, orphan segments not referenced
// by activeByScope (strictly older than cutoff when cutoff is non-zero), and
// when totalBytes still exceeds maxBytes evicts the oldest reconstructible
// active files strictly older than cutoff. Passing a snapshot cutoff captured
// before reading active manifests avoids racing concurrent PublishRevision calls.
func (c *SegmentCache) PruneBefore(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64, cutoff time.Time) (int, int64, error) {
	return c.prune(ctx, activeByScope, maxBytes, cutoff)
}

func (c *SegmentCache) prune(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64, cutoff time.Time) (int, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if c == nil || c.root == "" {
		return 0, 0, ErrInvalidPath
	}
	rootInfo, err := os.Lstat(c.root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return 0, 0, fmt.Errorf("%w: cache root must be a real directory", ErrInvalidPath)
	}

	scopeEntries, err := os.ReadDir(c.root)
	if err != nil {
		return 0, 0, err
	}

	type cacheFile struct {
		path     string
		scopeDir string
		size     int64
		modTime  time.Time
	}

	var (
		removed        int
		reclaimedBytes int64
		totalBytes     int64
		evictable      []cacheFile
	)

	hasCutoff := !cutoff.IsZero()

	for _, scopeEntry := range scopeEntries {
		if err := ctx.Err(); err != nil {
			return removed, reclaimedBytes, err
		}
		scopeName := scopeEntry.Name()
		scopePath := filepath.Join(c.root, scopeName)
		if !c.isWithinRoot(scopePath) {
			continue
		}
		info, lerr := os.Lstat(scopePath)
		if lerr != nil {
			continue
		}
		// Unlink symlinks or stray non-directory files directly inside root without following them.
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if os.Remove(scopePath) == nil {
				removed++
				if info.Mode().IsRegular() {
					reclaimedBytes += info.Size()
				}
			}
			continue
		}
		if !isSafeCacheToken(scopeName) {
			continue
		}

		files, rerr := os.ReadDir(scopePath)
		if rerr != nil {
			return removed, reclaimedBytes, rerr
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return removed, reclaimedBytes, err
			}
			name := f.Name()
			filePath := filepath.Join(scopePath, name)
			if !c.isWithinRoot(filePath) {
				continue
			}
			finfo, ferr := os.Lstat(filePath)
			if ferr != nil {
				continue
			}
			if finfo.Mode()&os.ModeSymlink != 0 {
				if os.Remove(filePath) == nil {
					removed++
				}
				continue
			}
			if finfo.IsDir() {
				continue
			}
			// Always remove leftover temp files and non-.seg stray files.
			// With a snapshot cutoff, leave very recent temp files untouched in
			// case a concurrent Write is mid-flight.
			if strings.HasPrefix(name, segmentTempPrefix) {
				if hasCutoff && !finfo.ModTime().Before(cutoff) {
					continue
				}
				if os.Remove(filePath) == nil {
					removed++
					reclaimedBytes += finfo.Size()
				}
				continue
			}
			if !strings.HasSuffix(name, segmentFileExt) {
				if os.Remove(filePath) == nil {
					removed++
					reclaimedBytes += finfo.Size()
				}
				continue
			}

			segID := strings.TrimSuffix(name, segmentFileExt)
			if !isSafeCacheToken(segID) {
				if os.Remove(filePath) == nil {
					removed++
					reclaimedBytes += finfo.Size()
				}
				continue
			}

			if activeByScope != nil {
				if activeByScope[scopeName][segID] {
					totalBytes += finfo.Size()
					if hasCutoff && finfo.ModTime().Before(cutoff) {
						evictable = append(evictable, cacheFile{
							path:     filePath,
							scopeDir: scopePath,
							size:     finfo.Size(),
							modTime:  finfo.ModTime(),
						})
					}
					continue
				}
				// Not referenced by any active manifest -> orphan cleanup.
				// When a cutoff is supplied, skip files newer than the manifest
				// snapshot so a concurrent PublishRevision is never deleted.
				if hasCutoff && !finfo.ModTime().Before(cutoff) {
					totalBytes += finfo.Size()
					continue
				}
				if os.Remove(filePath) == nil {
					removed++
					reclaimedBytes += finfo.Size()
				}
				continue
			}

			// activeByScope == nil: eligible for oldest-first quota eviction.
			totalBytes += finfo.Size()
			evictable = append(evictable, cacheFile{
				path:     filePath,
				scopeDir: scopePath,
				size:     finfo.Size(),
				modTime:  finfo.ModTime(),
			})
		}
		// Clean empty scope directories (os.Remove only removes empty dirs).
		_ = os.Remove(scopePath)
	}

	if maxBytes > 0 && totalBytes > maxBytes && len(evictable) > 0 {
		sort.Slice(evictable, func(i, j int) bool {
			if !evictable[i].modTime.Equal(evictable[j].modTime) {
				return evictable[i].modTime.Before(evictable[j].modTime)
			}
			return evictable[i].path < evictable[j].path
		})
		for _, cand := range evictable {
			if totalBytes <= maxBytes {
				break
			}
			if os.Remove(cand.path) == nil {
				removed++
				reclaimedBytes += cand.size
				totalBytes -= cand.size
				_ = os.Remove(cand.scopeDir)
			}
		}
	}

	return removed, reclaimedBytes, nil
}

func (c *SegmentCache) resolveTarget(scopeKey, segID string) (string, string, error) {
	if !isSafeCacheToken(scopeKey) {
		return "", "", fmt.Errorf("%w: unsafe scope key %q", ErrInvalidPath, scopeKey)
	}
	if !isSafeCacheToken(segID) {
		return "", "", fmt.Errorf("%w: unsafe segment id %q", ErrInvalidPath, segID)
	}
	scopeDir := filepath.Join(c.root, scopeKey)
	targetPath := filepath.Join(scopeDir, segID+segmentFileExt)
	if !c.isWithinRoot(scopeDir) || !c.isWithinRoot(targetPath) {
		return "", "", fmt.Errorf("%w: resolved path escapes cache root", ErrInvalidPath)
	}
	return scopeDir, targetPath, nil
}

func (c *SegmentCache) isWithinRoot(path string) bool {
	rel, err := filepath.Rel(c.root, filepath.Clean(path))
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func (c *SegmentCache) ensurePrivateDir(dir string) error {
	if err := checkDirNotSymlinkIfExists(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := checkDirNotSymlinkIfExists(dir); err != nil {
		return err
	}
	return os.Chmod(dir, 0700)
}

func checkDirNotSymlinkIfExists(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %q must be a real directory", ErrInvalidPath, filepath.Base(dir))
	}
	return nil
}

func isSafeCacheToken(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-'
		if !ok {
			return false
		}
	}
	return true
}
