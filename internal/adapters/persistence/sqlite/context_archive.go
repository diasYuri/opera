package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
)

const (
	contextManifestBucket       = "context-manifests"
	contextSegmentBucket        = "context-segments"
	contextSegmentPayloadBucket = "context-segment-payloads"
	contextIndexPageBucket      = "context-index-pages"
)

func scopedArchiveKey(scopeKey, id string) (string, error) {
	if strings.TrimSpace(scopeKey) == "" || strings.Contains(scopeKey, ":") {
		return "", fmt.Errorf("invalid archive scope_key %q", scopeKey)
	}
	if strings.TrimSpace(id) == "" {
		return "", errors.New("archive item id is required")
	}
	return scopeKey + ":" + id, nil
}

// PutSegmentPayload durably stores an immutable, sanitized segment payload.
// Repeated writes with the same (scopeKey, segID) and identical digest/text are
// idempotent; conflicting payloads fail with records.ErrConflict.
func (s *Store) PutSegmentPayload(ctx context.Context, scopeKey, segID, text, digest, sanitizationVersion string) error {
	key, err := scopedArchiveKey(scopeKey, segID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(digest) == "" {
		return errors.New("segment payload requires digest")
	}
	if actual := summarizer.SegmentDigest(text); actual != digest {
		return fmt.Errorf("%w: payload digest %s != expected %s", records.ErrDigestMismatch, actual, digest)
	}
	if sanitizationVersion == "" {
		sanitizationVersion = summarizer.SegmentSanitizationVersion
	}
	payload := summarizer.SegmentPayload{
		SegmentID:           segID,
		ScopeKey:            scopeKey,
		Digest:              digest,
		SanitizationVersion: sanitizationVersion,
		Text:                text,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO opera_documents(workspace,bucket,key,data,version) VALUES(?,?,?,?,1) ON CONFLICT(workspace,bucket,key) DO NOTHING",
		s.Workspace, contextSegmentPayloadBucket, key, raw,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return tx.Commit()
	}

	var existingRaw []byte
	if err := tx.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextSegmentPayloadBucket, key,
	).Scan(&existingRaw); err != nil {
		return err
	}
	var existing summarizer.SegmentPayload
	if err := json.Unmarshal(existingRaw, &existing); err != nil {
		return err
	}
	if existing.Digest != digest || existing.Text != text {
		return fmt.Errorf("%w: immutable segment payload %s already exists with different content", records.ErrConflict, segID)
	}
	return tx.Commit()
}

// GetSegmentPayload retrieves a durable segment payload and verifies its SHA-256
// digest before returning it.
func (s *Store) GetSegmentPayload(ctx context.Context, scopeKey, segID string) (summarizer.SegmentPayload, error) {
	key, err := scopedArchiveKey(scopeKey, segID)
	if err != nil {
		return summarizer.SegmentPayload{}, err
	}
	var raw []byte
	err = s.db.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextSegmentPayloadBucket, key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return summarizer.SegmentPayload{}, records.ErrNotFound
	}
	if err != nil {
		return summarizer.SegmentPayload{}, err
	}
	var payload summarizer.SegmentPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return summarizer.SegmentPayload{}, err
	}
	if payload.Digest == "" || summarizer.SegmentDigest(payload.Text) != payload.Digest {
		return summarizer.SegmentPayload{}, fmt.Errorf("%w: stored payload %s failed digest check", records.ErrDigestMismatch, segID)
	}
	return payload, nil
}

// PutSegment durably stores an immutable Segment descriptor. Repeated writes
// with the same (ScopeKey, ID) and identical Digest are idempotent; conflicting
// descriptors fail with records.ErrConflict.
func (s *Store) PutSegment(ctx context.Context, seg summarizer.Segment) error {
	if err := seg.Validate(); err != nil {
		return err
	}
	key, err := scopedArchiveKey(seg.ScopeKey, seg.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(seg)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO opera_documents(workspace,bucket,key,data,version) VALUES(?,?,?,?,1) ON CONFLICT(workspace,bucket,key) DO NOTHING",
		s.Workspace, contextSegmentBucket, key, raw,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return tx.Commit()
	}

	var existingRaw []byte
	if err := tx.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextSegmentBucket, key,
	).Scan(&existingRaw); err != nil {
		return err
	}
	var existing summarizer.Segment
	if err := json.Unmarshal(existingRaw, &existing); err != nil {
		return err
	}
	if existing.Digest != seg.Digest || existing.StartOrdinal != seg.StartOrdinal || existing.EndOrdinal != seg.EndOrdinal {
		return fmt.Errorf("%w: immutable segment %s already exists with different metadata", records.ErrConflict, seg.ID)
	}
	return tx.Commit()
}

// GetSegment loads a durable immutable Segment descriptor by (scopeKey, segID).
func (s *Store) GetSegment(ctx context.Context, scopeKey, segID string) (summarizer.Segment, error) {
	key, err := scopedArchiveKey(scopeKey, segID)
	if err != nil {
		return summarizer.Segment{}, err
	}
	var raw []byte
	err = s.db.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextSegmentBucket, key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return summarizer.Segment{}, records.ErrNotFound
	}
	if err != nil {
		return summarizer.Segment{}, err
	}
	var seg summarizer.Segment
	if err := json.Unmarshal(raw, &seg); err != nil {
		return summarizer.Segment{}, err
	}
	return seg, nil
}

// ListSegments lists all durable Segment descriptors stored under scopeKey.
func (s *Store) ListSegments(ctx context.Context, scopeKey string) ([]summarizer.Segment, error) {
	if strings.TrimSpace(scopeKey) == "" || strings.Contains(scopeKey, ":") {
		return nil, fmt.Errorf("invalid archive scope_key %q", scopeKey)
	}
	prefix := scopeKey + ":"
	upper := scopeKey + ";"
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT key, data FROM opera_documents WHERE workspace=? AND bucket=? AND key >= ? AND key < ? ORDER BY key",
		s.Workspace, contextSegmentBucket, prefix, upper,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]summarizer.Segment, 0)
	for rows.Next() {
		var (
			key string
			raw []byte
		)
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		var seg summarizer.Segment
		if err := json.Unmarshal(raw, &seg); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// PutIndexPage durably stores an immutable digest-verified IndexPage. Repeated
// writes with identical Digest are idempotent; conflicting pages fail with
// records.ErrConflict.
func (s *Store) PutIndexPage(ctx context.Context, page summarizer.IndexPage) error {
	if !page.VerifyDigest() {
		return fmt.Errorf("%w: index page %s failed digest verification", records.ErrDigestMismatch, page.ID)
	}
	key, err := scopedArchiveKey(page.ScopeKey, page.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(page)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO opera_documents(workspace,bucket,key,data,version) VALUES(?,?,?,?,1) ON CONFLICT(workspace,bucket,key) DO NOTHING",
		s.Workspace, contextIndexPageBucket, key, raw,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return tx.Commit()
	}

	var existingRaw []byte
	if err := tx.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextIndexPageBucket, key,
	).Scan(&existingRaw); err != nil {
		return err
	}
	var existing summarizer.IndexPage
	if err := json.Unmarshal(existingRaw, &existing); err != nil {
		return err
	}
	if existing.Digest != page.Digest {
		return fmt.Errorf("%w: immutable index page %s already exists with different digest", records.ErrConflict, page.ID)
	}
	return tx.Commit()
}

// GetIndexPage loads an immutable IndexPage and verifies its digest.
func (s *Store) GetIndexPage(ctx context.Context, scopeKey, pageID string) (summarizer.IndexPage, error) {
	key, err := scopedArchiveKey(scopeKey, pageID)
	if err != nil {
		return summarizer.IndexPage{}, err
	}
	var raw []byte
	err = s.db.QueryRowContext(
		ctx,
		"SELECT data FROM opera_documents WHERE workspace=? AND bucket=? AND key=?",
		s.Workspace, contextIndexPageBucket, key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return summarizer.IndexPage{}, records.ErrNotFound
	}
	if err != nil {
		return summarizer.IndexPage{}, err
	}
	var page summarizer.IndexPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return summarizer.IndexPage{}, err
	}
	if !page.VerifyDigest() {
		return summarizer.IndexPage{}, fmt.Errorf("%w: stored index page %s failed digest check", records.ErrDigestMismatch, pageID)
	}
	return page, nil
}

// ListIndexPages lists all durable IndexPages stored under scopeKey.
func (s *Store) ListIndexPages(ctx context.Context, scopeKey string) ([]summarizer.IndexPage, error) {
	if strings.TrimSpace(scopeKey) == "" || strings.Contains(scopeKey, ":") {
		return nil, fmt.Errorf("invalid archive scope_key %q", scopeKey)
	}
	prefix := scopeKey + ":"
	upper := scopeKey + ";"
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT key, data FROM opera_documents WHERE workspace=? AND bucket=? AND key >= ? AND key < ? ORDER BY key",
		s.Workspace, contextIndexPageBucket, prefix, upper,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]summarizer.IndexPage, 0)
	for rows.Next() {
		var (
			key string
			raw []byte
		)
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		var page summarizer.IndexPage
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		if !page.VerifyDigest() {
			return nil, fmt.Errorf("%w: stored index page %s failed digest check", records.ErrDigestMismatch, page.ID)
		}
		out = append(out, page)
	}
	return out, rows.Err()
}

// GetManifest loads the current published Manifest pointer for scopeKey,
// populating Manifest.Version with the durable CAS version.
func (s *Store) GetManifest(ctx context.Context, scopeKey string) (summarizer.Manifest, error) {
	if strings.TrimSpace(scopeKey) == "" {
		return summarizer.Manifest{}, errors.New("manifest scope_key is required")
	}
	doc, err := s.Get(ctx, contextManifestBucket, scopeKey)
	if errors.Is(err, sql.ErrNoRows) {
		return summarizer.Manifest{}, records.ErrNotFound
	}
	if err != nil {
		return summarizer.Manifest{}, err
	}
	var m summarizer.Manifest
	if err := json.Unmarshal(doc.Data, &m); err != nil {
		return summarizer.Manifest{}, err
	}
	m.Version = doc.Version
	return m, nil
}

// CASManifest atomically publishes manifest at expectedVersion -> expectedVersion+1
// inside a SQLite transaction, returning records.ErrConflict on version mismatch.
// Callers must commit all referenced segment payloads, descriptors, and index
// pages before invoking CASManifest.
func (s *Store) CASManifest(ctx context.Context, expectedVersion uint64, manifest summarizer.Manifest) (uint64, error) {
	if err := manifest.Validate(); err != nil {
		return 0, err
	}
	scopeKey := manifest.Scope.ScopeKey()
	raw, err := json.Marshal(manifest)
	if err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if expectedVersion == 0 {
		res, err = tx.ExecContext(
			ctx,
			"INSERT INTO opera_documents(workspace,bucket,key,data,version) VALUES(?,?,?,?,1) ON CONFLICT(workspace,bucket,key) DO NOTHING",
			s.Workspace, contextManifestBucket, scopeKey, raw,
		)
	} else {
		res, err = tx.ExecContext(
			ctx,
			"UPDATE opera_documents SET data=?,version=version+1 WHERE workspace=? AND bucket=? AND key=? AND version=?",
			raw, s.Workspace, contextManifestBucket, scopeKey, expectedVersion,
		)
	}
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != 1 {
		return 0, records.ErrConflict
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return expectedVersion + 1, nil
}

// ListManifests lists all published manifests in the store's workspace.
func (s *Store) ListManifests(ctx context.Context) ([]summarizer.Manifest, error) {
	docs, err := s.List(ctx, contextManifestBucket)
	if err != nil {
		return nil, err
	}
	out := make([]summarizer.Manifest, 0, len(docs))
	for _, doc := range docs {
		var m summarizer.Manifest
		if err := json.Unmarshal(doc.Data, &m); err != nil {
			return nil, err
		}
		m.Version = doc.Version
		out = append(out, m)
	}
	return out, nil
}
