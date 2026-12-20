package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	ysqlite "github.com/diasYuri/y/pkg/storage/sqlite"
)

func TestMigrationBackupVersionAndCAS(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "opera.db")
	s, err := Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".before-opera-v1.bak"); err != nil {
		t.Fatal("migration backup absent", err)
	}
	if err := s.CAS(ctx, "children", "id", 0, map[string]string{"status": "queued"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CAS(ctx, "children", "id", 0, "duplicate"); err == nil {
		t.Fatal("duplicate create succeeded")
	}
	if err := s.CAS(ctx, "children", "id", 2, "stale"); err == nil {
		t.Fatal("stale version succeeded")
	}
	if err := s.CAS(ctx, "children", "id", 1, "updated"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE opera_schema SET version=99"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(ctx, path, "workspace"); err == nil {
		_ = store.Close()
		t.Fatal("future schema accepted")
	}
}

func TestInspectionStoresAreReadOnlyAndDoNotCreateFiles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "missing", "opera.db")
	records, err := OpenReadOnly(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := records.Put(ctx, "sessions", "run", map[string]string{"state": "completed"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only records store accepted a write: %v", err)
	}
	execution, err := OpenExecutionReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := execution.PutMetadata(ctx, "run:run", nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only execution store accepted metadata write: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only open created database: %v", err)
	}

	yWritable, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yWritable.PutMetadata(ctx, "run:run", []byte(`{"workspace":"workspace"}`)); err != nil {
		t.Fatal(err)
	}
	if err := yWritable.Close(); err != nil {
		t.Fatal(err)
	}
	writable, err := Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := writable.Put(ctx, "sessions", "run", map[string]string{"state": "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := writable.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := OpenReadOnly(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readOnly.Get(ctx, "sessions", "run"); err != nil {
		t.Fatal(err)
	}
	if err := readOnly.CAS(ctx, "sessions", "run", 1, map[string]string{"state": "changed"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only records CAS accepted a write: %v", err)
	}
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}
	yReadOnly, err := OpenExecutionReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := yReadOnly.GetMetadata(ctx, "run:run"); err != nil {
		t.Fatal(err)
	}
	if err := yReadOnly.PutMetadata(ctx, "run:other", []byte(`{}`)); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only execution store accepted metadata write: %v", err)
	}
	if err := yReadOnly.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("read-only inspection changed SQLite file contents")
	}
}
func TestCorruptDatabaseFailsBeforeUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.db")
	if err := os.WriteFile(path, []byte("not sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(context.Background(), path, "workspace"); err == nil {
		_ = s.Close()
		t.Fatal("corrupt database accepted")
	}
}
