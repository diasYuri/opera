package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

// DefaultContextCacheMaxBytes is the default private filesystem segment cache
// quota (64 MiB) used when ContextArchive.MaxCacheBytes is not configured.
const DefaultContextCacheMaxBytes int64 = 64 << 20

const toolOutputArchiveBucket = "tool-output"

var (
	// ErrSegmentNotAuthorized is returned when a requested segment ID is not
	// present in the caller's published manifest scope.
	ErrSegmentNotAuthorized = errors.New("segment is not authorized for this context scope")
	// ErrSegmentOriginUnavailable is returned when the durable origin referenced
	// by a segment's SourceRef is missing, out of range, or unreadable.
	ErrSegmentOriginUnavailable = errors.New("segment durable origin is unavailable")
	// ErrSegmentDigestMismatch is returned when reconstructed or stored segment
	// content fails SHA-256 digest verification.
	ErrSegmentDigestMismatch = errors.New("segment digest mismatch")
	// ErrInvalidRevision is returned when a revision publication violates
	// manifest, segment, payload, or index page invariants.
	ErrInvalidRevision = errors.New("invalid context archive revision")
	// ErrArchiveReadOnly is returned when a mutating operation is attempted on a
	// read-only archive (such as passive offline inspection).
	ErrArchiveReadOnly = errors.New("context archive is read-only")
	// ErrToolOutputUnauthorized is returned when a tool_output_archive segment
	// lacks explicit model-read policy authorization or attempts to read a
	// restricted subagent output.
	ErrToolOutputUnauthorized = errors.New("tool output archive is not authorized for model reading")
)

// ContextArchiveStore is the minimal durable persistence port for immutable
// segments, segment payloads, index pages, and versioned CAS manifests.
type ContextArchiveStore interface {
	PutSegmentPayload(ctx context.Context, scopeKey, segID, text, digest, sanitizationVersion string) error
	GetSegmentPayload(ctx context.Context, scopeKey, segID string) (summarizer.SegmentPayload, error)
	PutSegment(ctx context.Context, seg summarizer.Segment) error
	GetSegment(ctx context.Context, scopeKey, segID string) (summarizer.Segment, error)
	ListSegments(ctx context.Context, scopeKey string) ([]summarizer.Segment, error)
	PutIndexPage(ctx context.Context, page summarizer.IndexPage) error
	GetIndexPage(ctx context.Context, scopeKey, pageID string) (summarizer.IndexPage, error)
	ListIndexPages(ctx context.Context, scopeKey string) ([]summarizer.IndexPage, error)
	GetManifest(ctx context.Context, scopeKey string) (summarizer.Manifest, error)
	CASManifest(ctx context.Context, expectedVersion uint64, manifest summarizer.Manifest) (uint64, error)
	ListManifests(ctx context.Context) ([]summarizer.Manifest, error)
}

// ContextSegmentCache is the minimal disposable private filesystem cache port
// for digest-verified segment files.
type ContextSegmentCache interface {
	Read(ctx context.Context, scopeKey, segID, expectedDigest string) (string, error)
	Write(ctx context.Context, scopeKey, segID, text, expectedDigest string) error
	Prune(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64) (int, int64, error)
}

// SegmentReadResult holds the sanitized segment content and provenance/cache
// metadata returned by ContextArchive.ReadSegment.
type SegmentReadResult struct {
	Segment         summarizer.Segment `json:"segment"`
	Text            string             `json:"text"`
	FromCache       bool               `json:"from_cache"`
	Reconstructed   bool               `json:"reconstructed"`
	ManifestVersion uint64             `json:"manifest_version"`
}

// ArchiveSearchResult wraps a paginated summarizer.SearchResponse with the
// published scope key and manifest CAS revision used for the query.
type ArchiveSearchResult struct {
	Response        summarizer.SearchResponse `json:"response"`
	ManifestVersion uint64                    `json:"manifest_version"`
	ScopeKey        string                    `json:"scope_key"`
}

// ContextArchive coordinates durable revision publication, isolated segment
// search/read, zero-inference reconstruction from immutable durable origins,
// branch forking, and private cache pruning.
type ContextArchive struct {
	Store         ContextArchiveStore
	Records       Records
	Cache         ContextSegmentCache
	ReadOnly      bool
	MaxCacheBytes int64
}

// GetManifest loads the current published Manifest for scope.
func (a *ContextArchive) GetManifest(ctx context.Context, scope summarizer.ContextScope) (summarizer.Manifest, error) {
	if a == nil || a.Store == nil {
		return summarizer.Manifest{}, ErrSegmentOriginUnavailable
	}
	if err := scope.Validate(); err != nil {
		return summarizer.Manifest{}, err
	}
	return a.Store.GetManifest(ctx, scope.ScopeKey())
}

// PublishRevision validates all segment/index dependencies, durably commits
// payloads, segment descriptors, and index pages BEFORE publishing the versioned
// Manifest via CAS, and then best-effort warms the private cache.
// A cache failure after CAS never rolls back or fails the published revision.
func (a *ContextArchive) PublishRevision(
	ctx context.Context,
	scope summarizer.ContextScope,
	manifest summarizer.Manifest,
	newSegments []summarizer.Segment,
	payloads map[string]string,
	newIndexPages []summarizer.IndexPage,
) (summarizer.Manifest, error) {
	if a == nil || a.Store == nil {
		return summarizer.Manifest{}, ErrSegmentOriginUnavailable
	}
	if a.ReadOnly {
		return summarizer.Manifest{}, ErrArchiveReadOnly
	}
	if err := scope.Validate(); err != nil {
		return summarizer.Manifest{}, fmt.Errorf("%w: %w", ErrInvalidRevision, err)
	}
	scopeKey := scope.ScopeKey()

	manifest.Scope = scope
	if manifest.FormatVersion == 0 {
		manifest.FormatVersion = summarizer.ManifestFormatVersion
	}
	if manifest.PublishedAt.IsZero() {
		manifest.PublishedAt = time.Now().UTC()
	}
	if err := manifest.Validate(); err != nil {
		return summarizer.Manifest{}, fmt.Errorf("%w: %w", ErrInvalidRevision, err)
	}

	newSegByID := make(map[string]summarizer.Segment, len(newSegments))
	for _, seg := range newSegments {
		if seg.ScopeKey != scopeKey {
			return summarizer.Manifest{}, fmt.Errorf("%w: segment %s scope_key mismatch", ErrInvalidRevision, seg.ID)
		}
		if err := seg.Validate(); err != nil {
			return summarizer.Manifest{}, fmt.Errorf("%w: segment %s: %w", ErrInvalidRevision, seg.ID, err)
		}
		if err := validateToolOutputPolicy(seg); err != nil {
			return summarizer.Manifest{}, err
		}
		if payload, ok := payloads[seg.ID]; ok {
			if actual := summarizer.SegmentDigest(payload); actual != seg.Digest {
				return summarizer.Manifest{}, fmt.Errorf("%w: segment %s payload digest %s != %s", ErrSegmentDigestMismatch, seg.ID, actual, seg.Digest)
			}
		} else if seg.Source.Kind == summarizer.SourceSegmentStore {
			// Verify the durable payload already exists with matching digest if not provided in payloads.
			key := seg.Source.Key
			if key == "" {
				key = seg.ID
			}
			existing, err := a.Store.GetSegmentPayload(ctx, scopeKey, key)
			if err != nil {
				return summarizer.Manifest{}, fmt.Errorf("%w: missing durable payload for segment %s: %w", ErrInvalidRevision, seg.ID, err)
			}
			if existing.Digest != seg.Digest {
				return summarizer.Manifest{}, fmt.Errorf("%w: existing durable payload digest mismatch for segment %s", ErrSegmentDigestMismatch, seg.ID)
			}
		}
		newSegByID[seg.ID] = seg
	}

	newPageByID := make(map[string]summarizer.IndexPage, len(newIndexPages))
	for _, page := range newIndexPages {
		if page.ScopeKey != scopeKey {
			return summarizer.Manifest{}, fmt.Errorf("%w: index page %s scope_key mismatch", ErrInvalidRevision, page.ID)
		}
		if !page.VerifyDigest() {
			return summarizer.Manifest{}, fmt.Errorf("%w: index page %s digest invalid", ErrSegmentDigestMismatch, page.ID)
		}
		for _, entry := range page.Entries {
			if !manifest.HasSegment(entry.SegmentID) {
				return summarizer.Manifest{}, fmt.Errorf("%w: index page %s references segment %s absent from manifest", ErrInvalidRevision, page.ID, entry.SegmentID)
			}
		}
		newPageByID[page.ID] = page
	}

	// Ensure every segment and index page referenced by the manifest is either
	// being persisted now or is already durably present in Store.
	for _, segID := range manifest.SegmentIDs {
		if _, ok := newSegByID[segID]; ok {
			continue
		}
		if _, err := a.Store.GetSegment(ctx, scopeKey, segID); err != nil {
			return summarizer.Manifest{}, fmt.Errorf("%w: manifest references unconfirmed segment %s: %w", ErrInvalidRevision, segID, err)
		}
	}
	for _, pageID := range manifest.IndexPageIDs {
		if _, ok := newPageByID[pageID]; ok {
			continue
		}
		page, err := a.Store.GetIndexPage(ctx, scopeKey, pageID)
		if err != nil {
			return summarizer.Manifest{}, fmt.Errorf("%w: manifest references unconfirmed index page %s: %w", ErrInvalidRevision, pageID, err)
		}
		for _, entry := range page.Entries {
			if !manifest.HasSegment(entry.SegmentID) {
				return summarizer.Manifest{}, fmt.Errorf("%w: existing index page %s references unauthorized segment %s", ErrInvalidRevision, pageID, entry.SegmentID)
			}
		}
	}

	// 1. Durably persist all segment payloads first.
	for _, seg := range newSegments {
		if payload, ok := payloads[seg.ID]; ok {
			key := seg.ID
			if seg.Source.Kind == summarizer.SourceSegmentStore && seg.Source.Key != "" {
				key = seg.Source.Key
			}
			if err := a.Store.PutSegmentPayload(ctx, scopeKey, key, payload, seg.Digest, seg.SanitizationVersion); err != nil {
				return summarizer.Manifest{}, fmt.Errorf("persist segment payload %s: %w", seg.ID, err)
			}
		}
	}

	// 2. Durably persist all segment descriptors.
	for _, seg := range newSegments {
		if err := a.Store.PutSegment(ctx, seg); err != nil {
			return summarizer.Manifest{}, fmt.Errorf("persist segment %s: %w", seg.ID, err)
		}
	}

	// 3. Durably persist all index pages.
	for _, page := range newIndexPages {
		if err := a.Store.PutIndexPage(ctx, page); err != nil {
			return summarizer.Manifest{}, fmt.Errorf("persist index page %s: %w", page.ID, err)
		}
	}

	// 4. Atomically publish the manifest pointer via CAS.
	nextVersion, err := a.Store.CASManifest(ctx, manifest.Version, manifest)
	if err != nil {
		return summarizer.Manifest{}, err
	}
	manifest.Version = nextVersion

	// 5. Best-effort warm private cache; cache errors NEVER fail or roll back a committed revision.
	if a.Cache != nil && !a.ReadOnly {
		for _, seg := range newSegments {
			if payload, ok := payloads[seg.ID]; ok {
				_ = a.Cache.Write(ctx, scopeKey, seg.ID, payload, seg.Digest)
			}
		}
	}

	return manifest, nil
}

// ReadSegment reads a segment strictly within scope's published manifest,
// checking the private cache with SHA-256 verification and transparently
// reconstructing from its immutable durable SourceRef without model inference
// on cache miss or corruption.
func (a *ContextArchive) ReadSegment(ctx context.Context, scope summarizer.ContextScope, segID string) (SegmentReadResult, error) {
	if a == nil || a.Store == nil {
		return SegmentReadResult{}, ErrSegmentOriginUnavailable
	}
	if err := scope.Validate(); err != nil {
		return SegmentReadResult{}, err
	}
	if strings.TrimSpace(segID) == "" {
		return SegmentReadResult{}, ErrSegmentNotAuthorized
	}
	scopeKey := scope.ScopeKey()

	manifest, err := a.Store.GetManifest(ctx, scopeKey)
	if err != nil {
		if errors.Is(err, records.ErrNotFound) {
			return SegmentReadResult{}, fmt.Errorf("%w: no published manifest for scope", ErrSegmentNotAuthorized)
		}
		return SegmentReadResult{}, err
	}
	if !manifest.HasSegment(segID) {
		return SegmentReadResult{}, fmt.Errorf("%w: segment %s not in scope manifest", ErrSegmentNotAuthorized, segID)
	}

	seg, err := a.Store.GetSegment(ctx, scopeKey, segID)
	if err != nil {
		if errors.Is(err, records.ErrNotFound) {
			return SegmentReadResult{}, fmt.Errorf("%w: descriptor missing for %s", ErrSegmentOriginUnavailable, segID)
		}
		return SegmentReadResult{}, err
	}
	if seg.ScopeKey != scopeKey {
		return SegmentReadResult{}, fmt.Errorf("%w: descriptor scope mismatch for %s", ErrSegmentNotAuthorized, segID)
	}
	if err := validateToolOutputPolicy(seg); err != nil {
		return SegmentReadResult{}, err
	}
	if err := seg.Validate(); err != nil {
		return SegmentReadResult{}, fmt.Errorf("%w: %w", ErrSegmentOriginUnavailable, err)
	}

	// Fast path: digest-verified private cache hit.
	if a.Cache != nil {
		cached, cacheErr := a.Cache.Read(ctx, scopeKey, segID, seg.Digest)
		if cacheErr == nil && summarizer.SegmentDigest(cached) == seg.Digest {
			return SegmentReadResult{
				Segment:         seg,
				Text:            cached,
				FromCache:       true,
				Reconstructed:   false,
				ManifestVersion: manifest.Version,
			}, nil
		}
	}

	// Cache miss or corruption: reconstruct deterministically from immutable durable SourceRef.
	text, err := a.reconstructFromSource(ctx, scopeKey, seg)
	if err != nil {
		return SegmentReadResult{}, err
	}
	actualDigest := summarizer.SegmentDigest(text)
	if actualDigest != seg.Digest || (seg.Source.Digest != "" && actualDigest != seg.Source.Digest) {
		return SegmentReadResult{}, fmt.Errorf("%w: reconstructed digest %s != expected %s for segment %s", ErrSegmentDigestMismatch, actualDigest, seg.Digest, segID)
	}

	// Best-effort cache regeneration (never writes in ReadOnly mode).
	if a.Cache != nil && !a.ReadOnly {
		_ = a.Cache.Write(ctx, scopeKey, segID, text, seg.Digest)
	}

	return SegmentReadResult{
		Segment:         seg,
		Text:            text,
		FromCache:       false,
		Reconstructed:   true,
		ManifestVersion: manifest.Version,
	}, nil
}

// Search searches only within scope's published manifest and authorized index
// pages, transparently reconstructing segment payloads on cache miss.
func (a *ContextArchive) Search(ctx context.Context, scope summarizer.ContextScope, query string, offset, limit int) (ArchiveSearchResult, error) {
	if a == nil || a.Store == nil {
		return ArchiveSearchResult{}, ErrSegmentOriginUnavailable
	}
	if err := scope.Validate(); err != nil {
		return ArchiveSearchResult{}, err
	}
	scopeKey := scope.ScopeKey()

	manifest, err := a.Store.GetManifest(ctx, scopeKey)
	if err != nil {
		return ArchiveSearchResult{}, err
	}

	entries, err := a.loadAuthorizedIndexEntries(ctx, scopeKey, manifest)
	if err != nil {
		return ArchiveSearchResult{}, err
	}

	var payloadLoader func(string) (string, error)
	if strings.TrimSpace(query) != "" {
		payloadLoader = func(segID string) (string, error) {
			res, err := a.ReadSegment(ctx, scope, segID)
			if err != nil {
				return "", err
			}
			return res.Text, nil
		}
	}

	resp, err := summarizer.SearchIndexEntries(entries, payloadLoader, query, offset, limit)
	if err != nil {
		return ArchiveSearchResult{}, err
	}
	return ArchiveSearchResult{
		Response:        resp,
		ManifestVersion: manifest.Version,
		ScopeKey:        scopeKey,
	}, nil
}

// ListIndex lists paginated entries from scope's published index pages.
func (a *ContextArchive) ListIndex(ctx context.Context, scope summarizer.ContextScope, offset, limit int) (ArchiveSearchResult, error) {
	return a.Search(ctx, scope, "", offset, limit)
}

// ForkArchive creates an isolated branch manifest and index under dstScope
// containing ONLY segments from srcScope with EndOrdinal <= maxOrdinal.
// Future segments and rules beyond maxOrdinal are excluded, and dstScope never
// inherits access to srcScope's segment IDs.
func (a *ContextArchive) ForkArchive(ctx context.Context, srcScope, dstScope summarizer.ContextScope, maxOrdinal int) (summarizer.Manifest, error) {
	if a == nil || a.Store == nil {
		return summarizer.Manifest{}, ErrSegmentOriginUnavailable
	}
	if a.ReadOnly {
		return summarizer.Manifest{}, ErrArchiveReadOnly
	}
	if err := srcScope.Validate(); err != nil {
		return summarizer.Manifest{}, err
	}
	if err := dstScope.Validate(); err != nil {
		return summarizer.Manifest{}, err
	}
	if maxOrdinal < 0 {
		return summarizer.Manifest{}, fmt.Errorf("%w: negative maxOrdinal %d", ErrInvalidRevision, maxOrdinal)
	}
	srcKey := srcScope.ScopeKey()
	dstKey := dstScope.ScopeKey()
	if srcKey == dstKey {
		return summarizer.Manifest{}, fmt.Errorf("%w: fork destination scope must differ from source scope", ErrInvalidRevision)
	}

	srcManifest, err := a.Store.GetManifest(ctx, srcKey)
	if err != nil {
		return summarizer.Manifest{}, err
	}

	now := time.Now().UTC()
	var (
		newSegments   []summarizer.Segment
		payloads      = make(map[string]string)
		entries       []summarizer.IndexEntry
		segIDs        []string
		srcToDstSegID = make(map[string]string)
	)

	for _, srcSegID := range srcManifest.SegmentIDs {
		srcSeg, err := a.Store.GetSegment(ctx, srcKey, srcSegID)
		if err != nil {
			return summarizer.Manifest{}, err
		}
		if srcSeg.EndOrdinal > maxOrdinal {
			continue
		}
		readRes, err := a.ReadSegment(ctx, srcScope, srcSegID)
		if err != nil {
			return summarizer.Manifest{}, err
		}

		dstSeg := srcSeg
		dstSeg.ScopeKey = dstKey
		dstSeg.ID = summarizer.FormatSegmentID(dstKey, srcSeg.StartOrdinal, srcSeg.EndOrdinal, srcSeg.Digest)
		dstSeg.Terms = slices.Clone(srcSeg.Terms)
		dstSeg.OperationRefs = slices.Clone(srcSeg.OperationRefs)
		dstSeg.ImageRefs = slices.Clone(srcSeg.ImageRefs)

		// Isolate branch payloads so dstScope never depends on srcScope's namespace.
		if srcSeg.Source.Kind == summarizer.SourceSegmentStore {
			dstSeg.Source.Key = dstSeg.ID
			payloads[dstSeg.ID] = readRes.Text
		} else {
			// Immutable workspace-wide records (boundary / compaction / authorized tool-output)
			// remain valid while also storing a branch-local payload copy if desired.
			// Keep immutable SourceRef and populate payloads map only for cache warming if SourceSegmentStore.
			dstSeg.Source.Kind = summarizer.SourceSegmentStore
			dstSeg.Source.Namespace = ""
			dstSeg.Source.Key = dstSeg.ID
			dstSeg.Source.Authorized = false
			dstSeg.Source.OperationID = ""
			payloads[dstSeg.ID] = readRes.Text
		}

		newSegments = append(newSegments, dstSeg)
		segIDs = append(segIDs, dstSeg.ID)
		srcToDstSegID[srcSegID] = dstSeg.ID
		entries = append(entries, summarizer.IndexEntryFromSegment(dstSeg))
	}

	var (
		newPages []summarizer.IndexPage
		pageIDs  []string
	)
	if len(entries) > 0 {
		page := summarizer.BuildIndexPage(dstKey, 1, 1, entries, now)
		newPages = append(newPages, page)
		pageIDs = append(pageIDs, page.ID)
	}

	var forkedRules []summarizer.RuleEntry
	for _, rule := range srcManifest.Rules {
		ord := rule.OriginOrdinal
		if ord == 0 && rule.MessageIndex > 0 {
			ord = rule.MessageIndex
		}
		if ord >= maxOrdinal || rule.MessageIndex >= maxOrdinal {
			continue
		}
		if rule.OriginSegmentID != "" {
			dstSegID, ok := srcToDstSegID[rule.OriginSegmentID]
			if !ok {
				continue
			}
			rule.OriginSegmentID = dstSegID
		}
		forkedRules = append(forkedRules, rule)
	}

	prefixTruncated := srcManifest.Boundary.PrefixCount > maxOrdinal || srcManifest.Summary.CoverageCount > maxOrdinal
	boundary := srcManifest.Boundary
	if boundary.PrefixCount > maxOrdinal {
		boundary.PrefixCount = maxOrdinal
		boundary.PrefixDigest = ""
	}
	if boundary.TailStart > maxOrdinal {
		boundary.TailStart = maxOrdinal
		boundary.TailDigest = ""
	}
	if boundary.PinnedRequestIndex >= maxOrdinal {
		boundary.PinnedRequestIndex = -1
	}

	forkedSummary := srcManifest.Summary
	forkedTask := srcManifest.Task
	forkedNotesConsumed := srcManifest.NotesConsumed
	if prefixTruncated {
		forkedSummary = summarizer.SummaryLayer{}
		forkedTask = summarizer.TaskState{}
		forkedNotesConsumed = 0
	}

	dstManifest := summarizer.Manifest{
		FormatVersion: summarizer.ManifestFormatVersion,
		Scope:         dstScope,
		Base:          srcManifest.ContentDigest(),
		HeadRun:       "",
		Boundary:      boundary,
		Counter:       srcManifest.Counter,
		Rules:         forkedRules,
		Task:          forkedTask,
		Summary:       forkedSummary,
		SegmentIDs:    segIDs,
		IndexPageIDs:  pageIDs,
		NotesConsumed: forkedNotesConsumed,
		PublishedAt:   now,
	}

	return a.PublishRevision(ctx, dstScope, dstManifest, newSegments, payloads, newPages)
}

// PruneCache collects all active segments across every published manifest in
// the workspace and prunes orphans/temp files and quota excess from the private
// cache. When the cache implements PruneBefore, it passes a snapshot timestamp
// captured before listing manifests so reconstructible active entries older than
// the snapshot can be evicted to enforce maxBytes without racing PublishRevision.
func (a *ContextArchive) PruneCache(ctx context.Context, maxBytes int64) (int, int64, error) {
	if a == nil || a.Store == nil || a.Cache == nil || a.ReadOnly {
		return 0, 0, nil
	}
	cutoff := time.Now()
	manifests, err := a.Store.ListManifests(ctx)
	if err != nil {
		return 0, 0, err
	}
	activeByScope := make(map[string]map[string]bool, len(manifests))
	for _, m := range manifests {
		sk := m.Scope.ScopeKey()
		if activeByScope[sk] == nil {
			activeByScope[sk] = make(map[string]bool, len(m.SegmentIDs))
		}
		for _, segID := range m.SegmentIDs {
			activeByScope[sk][segID] = true
		}
	}
	if maxBytes <= 0 {
		maxBytes = a.MaxCacheBytes
	}
	if maxBytes <= 0 {
		maxBytes = DefaultContextCacheMaxBytes
	}
	if cutoffPruner, ok := a.Cache.(interface {
		PruneBefore(ctx context.Context, activeByScope map[string]map[string]bool, maxBytes int64, cutoff time.Time) (int, int64, error)
	}); ok {
		return cutoffPruner.PruneBefore(ctx, activeByScope, maxBytes, cutoff)
	}
	return a.Cache.Prune(ctx, activeByScope, maxBytes)
}

func (a *ContextArchive) loadAuthorizedIndexEntries(ctx context.Context, scopeKey string, manifest summarizer.Manifest) ([]summarizer.IndexEntry, error) {
	if len(manifest.IndexPageIDs) == 0 {
		return nil, nil
	}
	entries := make([]summarizer.IndexEntry, 0, len(manifest.SegmentIDs))
	seen := make(map[string]struct{}, len(manifest.SegmentIDs))
	for _, pageID := range manifest.IndexPageIDs {
		page, err := a.Store.GetIndexPage(ctx, scopeKey, pageID)
		if err != nil {
			if errors.Is(err, records.ErrNotFound) {
				return nil, fmt.Errorf("%w: index page %s missing", ErrSegmentOriginUnavailable, pageID)
			}
			if errors.Is(err, records.ErrDigestMismatch) {
				return nil, fmt.Errorf("%w: %w", ErrSegmentDigestMismatch, err)
			}
			return nil, err
		}
		for _, entry := range page.Entries {
			if !manifest.HasSegment(entry.SegmentID) {
				continue
			}
			if _, dup := seen[entry.SegmentID]; dup {
				continue
			}
			seen[entry.SegmentID] = struct{}{}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func (a *ContextArchive) reconstructFromSource(ctx context.Context, scopeKey string, seg summarizer.Segment) (string, error) {
	src := seg.Source
	switch src.Kind {
	case summarizer.SourceSegmentStore:
		key := src.Key
		if key == "" {
			key = seg.ID
		}
		payload, err := a.Store.GetSegmentPayload(ctx, scopeKey, key)
		if err != nil {
			if errors.Is(err, records.ErrNotFound) {
				return "", fmt.Errorf("%w: segment payload %s not found", ErrSegmentOriginUnavailable, key)
			}
			if errors.Is(err, records.ErrDigestMismatch) {
				return "", fmt.Errorf("%w: %w", ErrSegmentDigestMismatch, err)
			}
			return "", err
		}
		return payload.Text, nil

	case summarizer.SourceBoundary:
		if a.Records == nil {
			return "", fmt.Errorf("%w: records store unavailable for boundary %s", ErrSegmentOriginUnavailable, src.Key)
		}
		ns := src.Namespace
		if ns == "" {
			ns = "boundaries"
		}
		doc, err := a.Records.Get(ctx, ns, src.Key)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, records.ErrNotFound) {
				return "", fmt.Errorf("%w: boundary %s not found", ErrSegmentOriginUnavailable, src.Key)
			}
			return "", err
		}
		var boundary Boundary
		if err := json.Unmarshal(doc.Data, &boundary); err != nil {
			return "", fmt.Errorf("%w: decode boundary %s: %w", ErrSegmentOriginUnavailable, src.Key, err)
		}
		if src.RunID != "" && boundary.RunID != "" && boundary.RunID != src.RunID {
			return "", fmt.Errorf("%w: boundary %s run_id mismatch", ErrSegmentOriginUnavailable, src.Key)
		}
		transcript := boundary.Snapshot.Agent.Transcript
		if src.StartOrdinal < 0 || src.EndOrdinal > len(transcript) || src.StartOrdinal > src.EndOrdinal {
			return "", fmt.Errorf("%w: boundary %s transcript range [%d,%d) out of bounds (len=%d)", ErrSegmentOriginUnavailable, src.Key, src.StartOrdinal, src.EndOrdinal, len(transcript))
		}
		text, _, _, _ := summarizer.FormatSegmentMessages(transcript[src.StartOrdinal:src.EndOrdinal])
		return text, nil

	case summarizer.SourceCompactionArchive:
		if a.Records == nil {
			return "", fmt.Errorf("%w: records store unavailable for compaction archive %s", ErrSegmentOriginUnavailable, src.Key)
		}
		ns := src.Namespace
		if ns == "" {
			ns = compactionArchiveBucket
		}
		doc, err := a.Records.Get(ctx, ns, src.Key)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, records.ErrNotFound) {
				return "", fmt.Errorf("%w: compaction archive %s not found", ErrSegmentOriginUnavailable, src.Key)
			}
			return "", err
		}
		var archive compactionArchive
		if err := json.Unmarshal(doc.Data, &archive); err != nil {
			return "", fmt.Errorf("%w: decode compaction archive %s: %w", ErrSegmentOriginUnavailable, src.Key, err)
		}
		if src.RunID != "" && archive.Before.RunID != "" && archive.Before.RunID != src.RunID {
			return "", fmt.Errorf("%w: compaction archive %s run_id mismatch", ErrSegmentOriginUnavailable, src.Key)
		}
		transcript := archive.Before.Agent.Transcript
		if src.StartOrdinal < 0 || src.EndOrdinal > len(transcript) || src.StartOrdinal > src.EndOrdinal {
			return "", fmt.Errorf("%w: compaction archive %s transcript range [%d,%d) out of bounds (len=%d)", ErrSegmentOriginUnavailable, src.Key, src.StartOrdinal, src.EndOrdinal, len(transcript))
		}
		text, _, _, _ := summarizer.FormatSegmentMessages(transcript[src.StartOrdinal:src.EndOrdinal])
		return text, nil

	case summarizer.SourceToolOutputArchive:
		if err := validateToolOutputPolicy(seg); err != nil {
			return "", err
		}
		if a.Records == nil {
			return "", fmt.Errorf("%w: records store unavailable for tool output %s", ErrSegmentOriginUnavailable, src.Key)
		}
		ns := src.Namespace
		if ns == "" {
			ns = toolOutputArchiveBucket
		}
		doc, err := a.Records.Get(ctx, ns, src.Key)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, records.ErrNotFound) {
				return "", fmt.Errorf("%w: tool output archive %s not found", ErrSegmentOriginUnavailable, src.Key)
			}
			return "", err
		}
		var rec struct {
			RunID      string             `json:"RunID"`
			ToolCallID string             `json:"ToolCallID"`
			Tool       string             `json:"Tool"`
			Response   tools.ToolResponse `json:"Response"`
		}
		if err := json.Unmarshal(doc.Data, &rec); err != nil {
			return "", fmt.Errorf("%w: decode tool output archive %s: %w", ErrSegmentOriginUnavailable, src.Key, err)
		}
		if strings.HasPrefix(rec.Tool, "subagent_") {
			return "", fmt.Errorf("%w: subagent tool output %q is never readable via context archive", ErrToolOutputUnauthorized, rec.Tool)
		}
		if rec.ToolCallID != src.OperationID {
			return "", fmt.Errorf("%w: tool output operation_id %q != expected %q", ErrToolOutputUnauthorized, rec.ToolCallID, src.OperationID)
		}
		if src.RunID != "" && rec.RunID != "" && rec.RunID != src.RunID {
			return "", fmt.Errorf("%w: tool output run_id %q != expected %q", ErrToolOutputUnauthorized, rec.RunID, src.RunID)
		}
		aiBlocks := toolContentBlocksToAI(rec.Response.Content)
		return summarizer.FormatToolOutputText(rec.Tool, rec.ToolCallID, aiBlocks, rec.Response.IsError), nil

	default:
		return "", fmt.Errorf("%w: unsupported source kind %q", ErrSegmentOriginUnavailable, src.Kind)
	}
}

func validateToolOutputPolicy(seg summarizer.Segment) error {
	if seg.Source.Kind != summarizer.SourceToolOutputArchive {
		return nil
	}
	if !seg.Source.Authorized {
		return fmt.Errorf("%w: segment %s lacks model-read authorization", ErrToolOutputUnauthorized, seg.ID)
	}
	if strings.TrimSpace(seg.Source.OperationID) == "" {
		return fmt.Errorf("%w: segment %s missing operation_id binding", ErrToolOutputUnauthorized, seg.ID)
	}
	if !slices.Contains(seg.OperationRefs, seg.Source.OperationID) {
		return fmt.Errorf("%w: segment %s operation_id %q not bound to operation_refs", ErrToolOutputUnauthorized, seg.ID, seg.Source.OperationID)
	}
	return nil
}

func toolContentBlocksToAI(blocks []tools.ContentBlock) []ai.ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]ai.ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = ai.ContentBlock{
			Type:          ai.ContentType(b.Type),
			Text:          b.Text,
			ImageData:     b.ImageData,
			ImageMIMEType: b.ImageMIMEType,
			Details:       b.Details,
		}
	}
	return out
}
