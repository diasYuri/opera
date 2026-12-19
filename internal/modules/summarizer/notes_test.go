package summarizer

import (
	"strings"
	"testing"
	"time"
)

func TestNoteLedgerAttributionBoundsAndRedaction(t *testing.T) {
	ledger := NewNoteLedger()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// Reject empty and >1000-byte notes.
	if _, _, err := ledger.Add("main", "session", "   ", now); err == nil {
		t.Fatal("expected error for empty note")
	}
	if _, _, err := ledger.Add("main", "session", strings.Repeat("a", MaxNoteBytes+1), now); err == nil {
		t.Fatal("expected error for note exceeding 1000 UTF-8 bytes")
	}

	// Accept exactly 1000 UTF-8 bytes and redact secrets.
	rec, added, err := ledger.Add("child_01", "task:t1", "Found lock error; api_key=sk-secret1234567890", now)
	if err != nil || !added {
		t.Fatalf("expected note to be added, got added=%v err=%v", added, err)
	}
	if rec.Author != "child_01" || rec.Scope != "task:t1" || rec.Revision != 1 || rec.Consumed {
		t.Fatalf("unexpected note metadata: %+v", rec)
	}
	if strings.Contains(rec.Text, "sk-secret1234567890") {
		t.Fatalf("expected secret to be redacted in note text, got %q", rec.Text)
	}

	// Default author when empty.
	rec2, added2, err := ledger.Add("", "", strings.Repeat("é", 500), now) // 1000 UTF-8 bytes
	if err != nil || !added2 {
		t.Fatalf("expected 1000-byte UTF-8 note to succeed, got added=%v err=%v", added2, err)
	}
	if rec2.Author != "agent" || rec2.Scope != "session" || rec2.Revision != 2 {
		t.Fatalf("unexpected default attribution: %+v", rec2)
	}
}

func TestNoteLedgerDeduplicationPerAuthorAndConsumption(t *testing.T) {
	ledger := NewNoteLedger()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	r1, added, err := ledger.Add("root", "session", "SQLite busy_timeout set to 5000ms", now)
	if err != nil || !added {
		t.Fatalf("expected first note added, got %v %v", added, err)
	}

	// Same author with different whitespace/casing deduplicates without advancing revision.
	dup, added, err := ledger.Add("ROOT", "session", "  sqlite   busy_timeout set to 5000ms ", now)
	if err != nil || added {
		t.Fatalf("expected duplicate note for same author to be deduplicated, got added=%v err=%v", added, err)
	}
	if dup.ID != r1.ID || ledger.Revision != 1 {
		t.Fatalf("expected existing record ID %s and revision 1, got %s rev %d", r1.ID, dup.ID, ledger.Revision)
	}

	// Different author with same text is preserved separately (explicit per-author attribution).
	r2, added, err := ledger.Add("child_2", "session", "SQLite busy_timeout set to 5000ms", now)
	if err != nil || !added || r2.Revision != 2 {
		t.Fatalf("expected distinct author note at rev 2, got added=%v rec=%+v err=%v", added, r2, err)
	}

	// Mark rev <= 2 consumed; subsequent ActiveNotes and UnconsumedAfter must NOT return them.
	marked := ledger.MarkConsumed(2)
	if marked != 2 {
		t.Fatalf("expected 2 notes marked consumed, got %d", marked)
	}
	if active := ledger.ActiveNotes(10, 0, nil); len(active) != 0 {
		t.Fatalf("expected 0 active notes after MarkConsumed(2), got %+v", active)
	}
	if unconsumed := ledger.UnconsumedAfter(2); len(unconsumed) != 0 {
		t.Fatalf("expected 0 unconsumed notes after rev 2, got %+v", unconsumed)
	}

	// Re-adding an already consumed note by the same author must NOT re-queue it.
	_, added, err = ledger.Add("root", "session", "SQLite busy_timeout set to 5000ms", now)
	if err != nil || added {
		t.Fatalf("expected already-consumed note not to re-enter active notes, got added=%v err=%v", added, err)
	}

	// Adding a genuinely new note creates rev 3 and only rev 3 is active.
	r3, added, err := ledger.Add("root", "session", "Migration verified under WAL mode", now)
	if err != nil || !added || r3.Revision != 3 {
		t.Fatalf("expected new note at rev 3, got added=%v rec=%+v err=%v", added, r3, err)
	}
	active := ledger.ActiveNotes(10, 0, nil)
	if len(active) != 1 || active[0].ID != r3.ID {
		t.Fatalf("expected only rev 3 active, got %+v", active)
	}
}

func TestNoteLedgerConcurrentRevisionsMergeAndBudget(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	base := NewNoteLedger()
	_, _, _ = base.Add("root", "session", "Fact alpha", now)

	// Simulate two concurrent writers cloning base and adding distinct notes.
	writerA := base.Clone()
	writerB := base.Clone()
	_, _, _ = writerA.Add("root", "session", "Fact beta from A", now)
	writerA.MarkConsumed(1)
	_, _, _ = writerB.Add("child_9", "session", "Fact gamma from B", now)

	writerA.Merge(*writerB)
	if len(writerA.Records) != 3 {
		t.Fatalf("expected 3 merged notes without loss, got %d: %+v", len(writerA.Records), writerA.Records)
	}
	// Fact alpha must remain consumed after merge; beta and gamma remain unconsumed.
	active := writerA.ActiveNotes(10, 0, nil)
	if len(active) != 2 {
		t.Fatalf("expected 2 unconsumed notes after merge, got %+v", active)
	}
	// Budget cap maxNotes=1 keeps the newest unconsumed note.
	capped := writerA.ActiveNotes(1, 0, nil)
	if len(capped) != 1 || capped[0].Author != "child_9" {
		t.Fatalf("expected newest unconsumed note under maxNotes=1, got %+v", capped)
	}
}

func TestNoteLedgerMergeAssignsStrictlyMonotonicRevisions(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	dst := NewNoteLedger()
	_, _, _ = dst.Add("root", "session", "Alpha", now) // rev 1
	_, _, _ = dst.Add("root", "session", "Beta", now)  // rev 2
	dst.MarkConsumed(2)

	// Incoming ledger has colliding/stale revisions (rev 1 & rev 2) for NEW distinct notes.
	src := NewNoteLedger()
	_, _, _ = src.Add("child_a", "session", "Gamma", now) // rev 1
	_, _, _ = src.Add("child_b", "session", "Delta", now) // rev 2

	dst.Merge(*src)
	if len(dst.Records) != 4 {
		t.Fatalf("expected 4 records, got %d", len(dst.Records))
	}
	seen := make(map[uint64]bool)
	for _, rec := range dst.Records {
		if seen[rec.Revision] {
			t.Fatalf("duplicate revision %d after Merge: %+v", rec.Revision, dst.Records)
		}
		seen[rec.Revision] = true
		if rec.Text == "Gamma" || rec.Text == "Delta" {
			if rec.Revision <= 2 {
				t.Fatalf("new note %q kept stale revision %d <= consumed boundary 2", rec.Text, rec.Revision)
			}
		}
	}
	if dst.Revision != 4 {
		t.Fatalf("expected ledger.Revision=4, got %d", dst.Revision)
	}
}
