package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/tools"
)

var ErrReadOnly = errors.New("inspection storage is read-only")

func OpenReadOnly(ctx context.Context, path, workspace string) (*Store, error) {
	absolute, err := inspectionDatabasePath(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Store{Workspace: workspace, path: path, readOnly: true, empty: true}, nil
		}
		return nil, err
	}
	db, tempDir, err := openInspectionDatabase(ctx, absolute)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Store{db: db, Workspace: workspace, path: path, readOnly: true, tempDir: tempDir}, nil
}

type ReadOnlyExecutionStore struct {
	db      *sql.DB
	empty   bool
	tempDir string
}

func OpenExecutionReadOnly(ctx context.Context, path string) (*ReadOnlyExecutionStore, error) {
	absolute, err := inspectionDatabasePath(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &ReadOnlyExecutionStore{empty: true}, nil
		}
		return nil, err
	}
	db, tempDir, err := openInspectionDatabase(ctx, absolute)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &ReadOnlyExecutionStore{db: db, tempDir: tempDir}, nil
}

func inspectionDatabasePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("sqlite path is required")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errors.New("inspection database must be a regular file")
	}
	return path, nil
}

func openInspectionDatabase(ctx context.Context, path string) (*sql.DB, string, error) {
	openPath, immutable, tempDir, err := inspectionOpenTarget(path)
	if err != nil {
		return nil, "", err
	}
	uriPath := filepath.ToSlash(openPath)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath}
	query := u.Query()
	query.Set("mode", "ro")
	query.Add("_pragma", "busy_timeout(5000)")
	if immutable {
		query.Set("immutable", "1")
	}
	u.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, "", err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, "", err
	}
	return db, tempDir, nil
}

func inspectionOpenTarget(path string) (string, bool, string, error) {
	shmErr := checkInspectionSidecar(path + "-shm")
	if shmErr != nil && !errors.Is(shmErr, os.ErrNotExist) {
		return "", false, "", shmErr
	}
	walInfo, walErr := os.Lstat(path + "-wal")
	if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
		return "", false, "", walErr
	}
	if walErr == nil && (walInfo.Mode()&os.ModeSymlink != 0 || !walInfo.Mode().IsRegular()) {
		return "", false, "", errors.New("inspection wal must be a regular file")
	}
	if shmErr == nil {
		return path, false, "", nil
	}
	if errors.Is(walErr, os.ErrNotExist) {
		return path, true, "", nil
	}
	if walInfo.Size() == 0 {
		return path, true, "", nil
	}
	tempDir, err := os.MkdirTemp("", "opera-inspect-*")
	if err != nil {
		return "", false, "", err
	}
	copied := filepath.Join(tempDir, filepath.Base(path))
	if err := copyInspectionFile(path, copied); err != nil {
		_ = os.RemoveAll(tempDir)
		return "", false, "", err
	}
	if err := copyInspectionFile(path+"-wal", copied+"-wal"); err != nil {
		_ = os.RemoveAll(tempDir)
		return "", false, "", err
	}
	return copied, false, tempDir, nil
}

func checkInspectionSidecar(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("inspection sidecar must be a regular file")
	}
	return nil
}

func copyInspectionFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func (s *ReadOnlyExecutionStore) Close() error {
	var closeErr error
	if s.db != nil {
		closeErr = s.db.Close()
	}
	if s.tempDir != "" {
		if err := os.RemoveAll(s.tempDir); closeErr == nil {
			closeErr = err
		}
		s.tempDir = ""
	}
	return closeErr
}

func (s *ReadOnlyExecutionStore) CheckReadiness(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	return s.db.PingContext(ctx)
}

func (s *ReadOnlyExecutionStore) Load(ctx context.Context, id string) (agent.Snapshot, error) {
	if s.empty {
		return agent.Snapshot{}, agent.ErrStateNotFound
	}
	raw, err := s.readDocument(ctx, "runs", id)
	if errors.Is(err, os.ErrNotExist) {
		return agent.Snapshot{}, agent.ErrStateNotFound
	}
	if err != nil {
		return agent.Snapshot{}, err
	}
	var snapshot agent.Snapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return snapshot, err
	}
	snapshot, err = snapshot.Migrate()
	if err != nil {
		return snapshot, err
	}
	return snapshot, snapshot.Validate()
}

func (s *ReadOnlyExecutionStore) Save(context.Context, string, uint64, agent.Snapshot) error {
	return ErrReadOnly
}

func (s *ReadOnlyExecutionStore) Append(context.Context, string, []agent.EventEnvelope) error {
	return ErrReadOnly
}

func (s *ReadOnlyExecutionStore) Read(ctx context.Context, id string, after uint64) ([]agent.EventEnvelope, error) {
	if s.empty {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT data FROM events WHERE run_id=? AND sequence>? ORDER BY sequence", id, after)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []agent.EventEnvelope
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var event agent.EventEnvelope
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *ReadOnlyExecutionStore) LoadTranscript(ctx context.Context, id string) ([]ai.Message, error) {
	if s.empty {
		return nil, agent.ErrTranscriptNotFound
	}
	raw, err := s.readDocument(ctx, "transcripts", id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, agent.ErrTranscriptNotFound
	}
	if err != nil {
		return nil, err
	}
	var messages []ai.Message
	err = json.Unmarshal(raw, &messages)
	return messages, err
}

func (s *ReadOnlyExecutionStore) SaveTranscript(context.Context, string, uint64, []ai.Message) error {
	return ErrReadOnly
}

func (s *ReadOnlyExecutionStore) BeginOperation(context.Context, agent.OperationRecord) (agent.OperationRecord, bool, error) {
	return agent.OperationRecord{}, false, ErrReadOnly
}

func (s *ReadOnlyExecutionStore) CompleteOperation(context.Context, string, tools.ToolResponse, error) error {
	return ErrReadOnly
}

func (s *ReadOnlyExecutionStore) Operations(ctx context.Context, runID string) ([]agent.OperationRecord, error) {
	if s.empty {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT data FROM documents WHERE bucket=? ORDER BY key", "operations")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []agent.OperationRecord
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var operation agent.OperationRecord
		if err := json.Unmarshal(raw, &operation); err != nil {
			return nil, err
		}
		if operation.RunID == runID {
			out = append(out, operation)
		}
	}
	return out, rows.Err()
}

func (s *ReadOnlyExecutionStore) GetMetadata(ctx context.Context, key string) (json.RawMessage, error) {
	if s.empty {
		return nil, os.ErrNotExist
	}
	return s.readDocument(ctx, "metadata", key)
}

func (s *ReadOnlyExecutionStore) PutMetadata(context.Context, string, json.RawMessage) error {
	return ErrReadOnly
}

func (s *ReadOnlyExecutionStore) readDocument(ctx context.Context, bucket, key string) ([]byte, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT data FROM documents WHERE bucket=? AND key=?", bucket, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, os.ErrNotExist
	}
	return raw, err
}

var _ agent.StateStore = (*ReadOnlyExecutionStore)(nil)
var _ agent.EventStore = (*ReadOnlyExecutionStore)(nil)
var _ agent.TranscriptStore = (*ReadOnlyExecutionStore)(nil)
var _ agent.OperationStore = (*ReadOnlyExecutionStore)(nil)
