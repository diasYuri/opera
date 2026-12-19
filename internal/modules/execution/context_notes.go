package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/opera/internal/modules/summarizer"
)

const sessionContextNotesBucket = "session-context-notes"

func (s *Service) loadNoteLedger(ctx context.Context, sessionID string) (*summarizer.NoteLedger, uint64, error) {
	if s == nil || sessionID == "" {
		return summarizer.NewNoteLedger(), 0, nil
	}
	var (
		doc records.Document
		err error
	)
	switch {
	case s.SessionMemory != nil && s.SessionMemory.Store != nil:
		doc, err = s.SessionMemory.Store.Get(ctx, sessionContextNotesBucket, sessionID)
	case s.Records != nil:
		doc, err = s.Records.Get(ctx, sessionContextNotesBucket, sessionID)
	default:
		return summarizer.NewNoteLedger(), 0, nil
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, records.ErrNotFound) {
		return summarizer.NewNoteLedger(), 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	ledger := summarizer.NewNoteLedger()
	if len(doc.Data) > 0 {
		if err := json.Unmarshal(doc.Data, ledger); err != nil {
			return nil, 0, err
		}
	}
	return ledger, doc.Version, nil
}

func (s *Service) commitNoteLedger(ctx context.Context, sessionID string, version uint64, ledger *summarizer.NoteLedger) error {
	if s.SessionMemory != nil && s.SessionMemory.Store != nil {
		return s.SessionMemory.Store.CAS(ctx, sessionContextNotesBucket, sessionID, version, ledger)
	}
	if s.Records != nil {
		if vr, ok := s.Records.(versionedRecords); ok {
			return vr.CAS(ctx, sessionContextNotesBucket, sessionID, version, ledger)
		}
		return s.Records.Put(ctx, sessionContextNotesBucket, sessionID, ledger)
	}
	return nil
}

func (s *Service) appendNoteLedger(ctx context.Context, sessionID, author, scope, note string) (summarizer.NoteRecord, uint64, error) {
	now := time.Now().UTC()
	for range 4 {
		ledger, version, err := s.loadNoteLedger(ctx, sessionID)
		if err != nil {
			return summarizer.NoteRecord{}, 0, err
		}
		rec, added, err := ledger.Add(author, scope, note, now)
		if err != nil {
			return summarizer.NoteRecord{}, 0, err
		}
		if !added {
			return rec, ledger.Revision, nil
		}
		if err := s.commitNoteLedger(ctx, sessionID, version, ledger); err != nil {
			if errors.Is(err, records.ErrConflict) {
				continue
			}
			return summarizer.NoteRecord{}, 0, err
		}
		return rec, ledger.Revision, nil
	}
	return summarizer.NoteRecord{}, 0, records.ErrConflict
}

func (s *Service) markNotesConsumed(ctx context.Context, sessionID string, upToRevision uint64) error {
	if upToRevision == 0 || sessionID == "" {
		return nil
	}
	for range 4 {
		ledger, version, err := s.loadNoteLedger(ctx, sessionID)
		if err != nil {
			return err
		}
		if ledger.MarkConsumed(upToRevision) == 0 {
			return nil
		}
		if err := s.commitNoteLedger(ctx, sessionID, version, ledger); err != nil {
			if errors.Is(err, records.ErrConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return records.ErrConflict
}

// loadEffectiveNoteLedger loads the revisioned NoteLedger for sessionID and
// folds any legacy "### Agent note" entries from SessionMemory that are not yet
// represented in the ledger (for dual-read compatibility with direct Note writes).
func (s *Service) loadEffectiveNoteLedger(ctx context.Context, sessionID string) (*summarizer.NoteLedger, error) {
	ledger, _, err := s.loadNoteLedger(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if s.SessionMemory != nil && sessionID != "" {
		shared, readErr := s.SessionMemory.Read(ctx, sessionID)
		if readErr == nil && shared.Markdown != "" {
			legacyNotes := extractLegacySessionNotes(shared.Markdown)
			if len(legacyNotes) > 0 {
				persisted := false
				readOnly := s.ContextArchive != nil && s.ContextArchive.ReadOnly
				for _, noteText := range legacyNotes {
					// Deduplicate via Add on a scratch check first so we only write
					// when a genuinely new legacy note appears.
					probe := ledger.Clone()
					if _, added, addErr := probe.Add("session", "session", noteText, time.Time{}); addErr != nil || !added {
						continue
					}
					if !readOnly {
						if _, _, appErr := s.appendNoteLedger(ctx, sessionID, "session", "session", noteText); appErr == nil {
							persisted = true
							continue
						}
					}
					_, _, _ = ledger.Add("session", "session", noteText, time.Time{})
				}
				if persisted {
					if reloaded, _, reloadErr := s.loadNoteLedger(ctx, sessionID); reloadErr == nil {
						return reloaded, nil
					}
				}
			}
		}
	}
	return ledger, nil
}

func extractLegacySessionNotes(markdown string) []string {
	const marker = "### Agent note"
	if !strings.Contains(markdown, marker) {
		return nil
	}
	parts := strings.Split(markdown, marker)
	out := make([]string, 0, len(parts)-1)
	for _, part := range parts[1:] {
		if idx := strings.Index(part, "\n##"); idx >= 0 {
			part = part[:idx]
		}
		if text := strings.TrimSpace(part); text != "" {
			out = append(out, text)
		}
	}
	return out
}
