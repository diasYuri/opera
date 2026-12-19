package summarizer

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	contextdata "github.com/diasYuri/opera/internal/modules/context"
)

const (
	// MinNoteBytes is the minimum allowed UTF-8 byte size for a session note.
	MinNoteBytes = 1
	// MaxNoteBytes is the maximum allowed UTF-8 byte size for a session note.
	MaxNoteBytes = 1000
)

// NoteRecord is a bounded, sanitized, explicitly attributed handoff fact.
// Notes never acquire rule authority and are consolidated once per revision
// rather than re-concatenated on every call.
type NoteRecord struct {
	ID        string    `json:"id"`
	Author    string    `json:"author"`
	Scope     string    `json:"scope,omitempty"`
	Text      string    `json:"text"`
	Revision  uint64    `json:"revision"`
	Consumed  bool      `json:"consumed,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// NoteLedger maintains revisioned, deduplicated session notes with per-author
// attribution and consumption tracking.
type NoteLedger struct {
	Revision uint64       `json:"revision"`
	Records  []NoteRecord `json:"records,omitempty"`
}

// NewNoteLedger returns an initialized empty NoteLedger.
func NewNoteLedger() *NoteLedger {
	return &NoteLedger{}
}

// Add sanitizes, validates bounds (1..1000 UTF-8 bytes), deduplicates per
// (Author, normalized Text), and appends a revisioned NoteRecord.
// Returns (record, added=true, nil) when a new note was recorded, or
// (existing, added=false, nil) when an identical note from the same author
// already exists.
func (l *NoteLedger) Add(author, scope, text string, now time.Time) (NoteRecord, bool, error) {
	if l == nil {
		return NoteRecord{}, false, errors.New("summarizer: nil note ledger")
	}
	sanitized := strings.TrimSpace(contextdata.RedactText(strings.ToValidUTF8(text, "\uFFFD")))
	if len(sanitized) < MinNoteBytes || len(sanitized) > MaxNoteBytes {
		return NoteRecord{}, false, fmt.Errorf("summarizer: session note must have between %d and %d UTF-8 bytes", MinNoteBytes, MaxNoteBytes)
	}

	normAuthor := normalizeNoteAuthor(author)
	normScope := normalizeNoteScope(scope)
	dedupKey := noteDedupKey(normAuthor, sanitized)

	for _, existing := range l.Records {
		if noteDedupKey(existing.Author, existing.Text) == dedupKey {
			return existing, false, nil
		}
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}
	l.Revision++
	rec := NoteRecord{
		ID:        formatNoteID(l.Revision, normAuthor, sanitized),
		Author:    normAuthor,
		Scope:     normScope,
		Text:      sanitized,
		Revision:  l.Revision,
		Consumed:  false,
		CreatedAt: now,
	}
	l.Records = append(l.Records, rec)
	return rec, true, nil
}

// ActiveNotes returns only unconsumed notes within maxNotes and maxTokens,
// preferring the most recent unconsumed notes when constrained by budget and
// returning them in chronological revision order.
func (l *NoteLedger) ActiveNotes(maxNotes int, maxTokens int64, counter Counter) []NoteRecord {
	if l == nil || len(l.Records) == 0 {
		return nil
	}
	if counter == nil {
		counter = NewLocalCounter("", DefaultBudgetPolicy())
	}

	unconsumed := make([]NoteRecord, 0, len(l.Records))
	for _, rec := range l.Records {
		if !rec.Consumed {
			unconsumed = append(unconsumed, rec)
		}
	}
	if len(unconsumed) == 0 {
		return nil
	}

	// Select from newest to oldest to keep the freshest unconsumed notes under budget.
	selected := make([]NoteRecord, 0, len(unconsumed))
	var usedTokens int64
	for i := len(unconsumed) - 1; i >= 0; i-- {
		if maxNotes > 0 && len(selected) >= maxNotes {
			break
		}
		rec := unconsumed[i]
		cost := counter.CountText(FormatNoteLine(rec))
		if maxTokens > 0 && usedTokens+cost > maxTokens {
			continue
		}
		selected = append(selected, rec)
		usedTokens += cost
	}
	// Restore chronological revision order.
	slices.Reverse(selected)
	return selected
}

// UnconsumedAfter returns all unconsumed notes with Revision > afterRevision
// in chronological revision order.
func (l *NoteLedger) UnconsumedAfter(afterRevision uint64) []NoteRecord {
	if l == nil || len(l.Records) == 0 {
		return nil
	}
	var out []NoteRecord
	for _, rec := range l.Records {
		if !rec.Consumed && rec.Revision > afterRevision {
			out = append(out, rec)
		}
	}
	return out
}

// MarkConsumed marks all notes with Revision <= upToRevision as consumed so
// they are never re-concatenated into subsequent consolidations. Returns the
// number of notes newly marked consumed.
func (l *NoteLedger) MarkConsumed(upToRevision uint64) int {
	if l == nil || upToRevision == 0 {
		return 0
	}
	marked := 0
	for i := range l.Records {
		if !l.Records[i].Consumed && l.Records[i].Revision <= upToRevision {
			l.Records[i].Consumed = true
			marked++
		}
	}
	return marked
}

// Clone returns a deep copy of the NoteLedger.
func (l *NoteLedger) Clone() *NoteLedger {
	if l == nil {
		return NewNoteLedger()
	}
	return &NoteLedger{
		Revision: l.Revision,
		Records:  slices.Clone(l.Records),
	}
}

// Merge combines records from other into l without losing concurrent writes or
// duplicating identical (Author, normalized Text) entries. Consumed status is
// sticky across merges.
func (l *NoteLedger) Merge(other NoteLedger) {
	if l == nil {
		return
	}
	byKey := make(map[string]int, len(l.Records))
	usedRev := make(map[uint64]struct{}, len(l.Records))
	for i, rec := range l.Records {
		byKey[noteDedupKey(rec.Author, rec.Text)] = i
		usedRev[rec.Revision] = struct{}{}
	}
	maxRev := l.Revision
	if other.Revision > maxRev {
		maxRev = other.Revision
	}
	for _, rec := range other.Records {
		key := noteDedupKey(rec.Author, rec.Text)
		if idx, exists := byKey[key]; exists {
			if rec.Consumed {
				l.Records[idx].Consumed = true
			}
			if rec.Revision > l.Records[idx].Revision {
				l.Records[idx].Revision = rec.Revision
				usedRev[rec.Revision] = struct{}{}
			}
			if rec.Revision > maxRev {
				maxRev = rec.Revision
			}
			continue
		}
		if _, collision := usedRev[rec.Revision]; collision || rec.Revision <= l.Revision {
			maxRev++
			rec.Revision = maxRev
		} else if rec.Revision > maxRev {
			maxRev = rec.Revision
		}
		usedRev[rec.Revision] = struct{}{}
		byKey[key] = len(l.Records)
		l.Records = append(l.Records, rec)
	}
	l.Revision = maxRev
}

// FormatNoteLine formats a single attributed NoteRecord for display or summary
// consolidation input.
func FormatNoteLine(rec NoteRecord) string {
	scope := rec.Scope
	if scope == "" {
		scope = "session"
	}
	return fmt.Sprintf("- [%s · rev:%d · author:%s · scope:%s] %s",
		rec.ID, rec.Revision, normalizeNoteAuthor(rec.Author), scope, contextdata.RedactText(rec.Text))
}

// FormatNotesForConsolidation renders unconsumed notes as attributed non-rule
// handoff facts for incremental consolidation.
func FormatNotesForConsolidation(notes []NoteRecord) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Attributed handoff notes (non-rule facts)]\n")
	for _, rec := range notes {
		b.WriteString(FormatNoteLine(rec))
		b.WriteString("\n")
	}
	return b.String()
}

func normalizeNoteAuthor(author string) string {
	clean := strings.TrimSpace(contextdata.RedactText(strings.ToValidUTF8(author, "\uFFFD")))
	if clean == "" {
		return "agent"
	}
	return clean
}

func normalizeNoteScope(scope string) string {
	clean := strings.TrimSpace(contextdata.RedactText(strings.ToValidUTF8(scope, "\uFFFD")))
	if clean == "" {
		return "session"
	}
	return clean
}

func noteDedupKey(author, text string) string {
	a := strings.ToLower(normalizeNoteAuthor(author))
	t := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(text)), " "))
	return a + "\x00" + t
}

func formatNoteID(rev uint64, author, text string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", rev, author, text)))
	return fmt.Sprintf("note_%d_%x", rev, sum[:4])
}
