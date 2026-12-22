package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestReadOnlyInspectionDoesNotCreateWALSidecars(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wal.db")
	writable, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writable.PutMetadata(ctx, "run:wal", []byte(`{"workspace":"workspace"}`)); err != nil {
		t.Fatal(err)
	}
	if err := writable.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal mode = %q, want wal", journal)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("closed WAL database retained %s before inspection: %v", suffix, err)
		}
	}
	inspection, err := OpenExecutionReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspection.GetMetadata(ctx, "run:wal"); err != nil {
		t.Fatal(err)
	}
	if err := inspection.Close(); err != nil {
		t.Fatal(err)
	}
	records, err := OpenReadOnly(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := records.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read-only inspection created %s sidecar: %v", suffix, err)
		}
	}
}

func TestReadOnlyInspectionReadsExistingWAL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "active-wal.db")
	initial, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.PutMetadata(ctx, "run:initial", []byte(`{"workspace":"workspace"}`)); err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	walConnection, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = walConnection.Close() }()
	var journal string
	if err := walConnection.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal mode = %q, want wal", journal)
	}
	active, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte(`{"workspace":"workspace","latest":true}`)
	if err := active.PutMetadata(ctx, "run:latest", want); err != nil {
		t.Fatal(err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("test did not retain a non-empty WAL file: info=%v err=%v", walInfo, err)
	}
	inspection, err := OpenExecutionReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := inspection.GetMetadata(ctx, "run:latest")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("inspection ignored existing WAL contents: got %s want %s", got, want)
	}
	if err := inspection.Close(); err != nil {
		t.Fatal(err)
	}
}
func TestInspectionReadsWALWithoutCreatingSHMSidecar(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "wal-no-shm.db")
	initial, err := Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Put(ctx, "notes", "k1", map[string]string{"v": "base"}); err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	initialExec, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := initialExec.PutMetadata(ctx, "run:initial", []byte(`{"workspace":"workspace"}`)); err != nil {
		t.Fatal(err)
	}
	if err := initialExec.Close(); err != nil {
		t.Fatal(err)
	}
	walConnection, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = walConnection.Close() }()
	var journal string
	if err := walConnection.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal mode = %q, want wal", journal)
	}
	active, err := Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := active.Put(ctx, "notes", "k2", map[string]string{"v": "wal"}); err != nil {
		t.Fatal(err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	activeExec, err := ysqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	wantMeta := []byte(`{"workspace":"workspace","wal":true}`)
	if err := activeExec.PutMetadata(ctx, "run:latest", wantMeta); err != nil {
		t.Fatal(err)
	}
	if err := activeExec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + "-shm"); err != nil && !errors.Is(err, os.ErrNotExist) {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows keeps the shared-memory sidecar locked after close: %v", err)
		}
		t.Fatal(err)
	}
	walInfo, err := os.Stat(path + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("test did not retain a non-empty WAL file: info=%v err=%v", walInfo, err)
	}
	storeRO, err := OpenReadOnly(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	tempDir := storeRO.tempDir
	if tempDir == "" {
		_ = storeRO.Close()
		t.Fatal("expected isolated copy directory for non-empty WAL without -shm")
	}
	doc, err := storeRO.Get(ctx, "notes", "k2")
	if err != nil {
		_ = storeRO.Close()
		t.Fatal(err)
	}
	if string(doc.Data) != `{"v":"wal"}` {
		_ = storeRO.Close()
		t.Fatalf("OpenReadOnly missed WAL row: %s", doc.Data)
	}
	if err := storeRO.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly created -shm sidecar: err=%v", err)
	}
	if _, err := os.Stat(tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly.Close did not remove temp dir %s: err=%v", tempDir, err)
	}
	execRO, err := OpenExecutionReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	execTempDir := execRO.tempDir
	gotMeta, err := execRO.GetMetadata(ctx, "run:latest")
	if err != nil {
		_ = execRO.Close()
		t.Fatal(err)
	}
	if string(gotMeta) != string(wantMeta) {
		_ = execRO.Close()
		t.Fatalf("OpenExecutionReadOnly missed WAL metadata: got %s want %s", gotMeta, wantMeta)
	}
	if err := execRO.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExecutionReadOnly created -shm sidecar: err=%v", err)
	}
	if _, err := os.Stat(execTempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExecutionReadOnly.Close did not remove temp dir %s: err=%v", execTempDir, err)
	}
}

func TestInspectionRejectsWALSidecarSymlinkEvenWithSHM(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "shm-with-wal-symlink.db")
	s, err := Open(ctx, path, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-shm", []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing-wal"), path+"-wal"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if ro, err := OpenReadOnly(ctx, path, "workspace"); err == nil {
		_ = ro.Close()
		t.Fatal("OpenReadOnly accepted symlink -wal when -shm was regular")
	}
	if ro, err := OpenExecutionReadOnly(ctx, path); err == nil {
		_ = ro.Close()
		t.Fatal("OpenExecutionReadOnly accepted symlink -wal when -shm was regular")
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
