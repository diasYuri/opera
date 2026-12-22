package contextfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/diasYuri/opera/internal/modules/execution"
)

const auditMaxFile = 16 * 1024 * 1024

func InvestigationExclusion(ctx context.Context, workspace, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !fs.ValidPath(name) || name == "." {
		return "", errors.New("invalid path")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := root.Lstat(filepath.Join(parts[:i+1]...))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "path is missing: content unavailable", nil
			}
			if errors.Is(err, fs.ErrPermission) {
				return "access denied: content unavailable", nil
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "symlink: content was not followed", nil
		}
		if i == len(parts)-1 && !info.Mode().IsRegular() {
			return "special file: content was not read", nil
		}
	}
	file, err := root.OpenFile(filepath.FromSlash(name), auditOpenFlags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "path is missing: content unavailable", nil
		}
		if errors.Is(err, fs.ErrPermission) {
			return "access denied: content unavailable", nil
		}
		return "", err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "special file: content was not read", nil
	}
	if info.Size() > auditMaxFile {
		return fmt.Sprintf("file exceeds %d bytes; content was not read", auditMaxFile), nil
	}
	data, err := io.ReadAll(io.LimitReader(file, auditMaxFile+1))
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(data) > auditMaxFile {
		return fmt.Sprintf("file exceeds %d bytes; content was not read", auditMaxFile), nil
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "binary or invalid UTF-8: text coverage unavailable", nil
	}
	return "", nil
}

func InvestigationGit(ctx context.Context, workspace string, args []string) (string, error) {
	git := exec.CommandContext(ctx, "git", args...)
	git.Dir = workspace
	pipe, err := git.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := git.Start(); err != nil {
		return "", err
	}
	raw, readErr := io.ReadAll(io.LimitReader(pipe, auditMaxFile+1))
	closeErr := pipe.Close()
	waitErr := git.Wait()
	if len(raw) > auditMaxFile {
		return "", errors.New("git evidence exceeds the verification budget")
	}
	if err := errors.Join(readErr, closeErr, waitErr, ctx.Err()); err != nil {
		return "", fmt.Errorf("verify Git evidence: %w", err)
	}
	return string(raw), nil
}

func UntrackedInventory(ctx context.Context, workspace string) ([]string, error) {
	return investigationInventory(ctx, workspace, false)
}

func InvestigationInventory(ctx context.Context, workspace string) ([]string, error) {
	return investigationInventory(ctx, workspace, true)
}

func investigationInventory(ctx context.Context, workspace string, tracked bool) ([]string, error) {
	args := []string{"ls-files", "--others", "--exclude-standard", "-z"}
	if tracked {
		args = append(args, "--cached")
	}
	git := exec.CommandContext(ctx, "git", args...)
	git.Dir = workspace
	pipe, err := git.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := git.Start(); err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(pipe, 16*1024*1024+1))
	closeErr := pipe.Close()
	waitErr := git.Wait()
	if len(raw) > 16*1024*1024 {
		return nil, errors.New("untracked inventory exceeds the path budget")
	}
	if err := errors.Join(readErr, closeErr, waitErr, ctx.Err()); err != nil {
		return nil, fmt.Errorf("enumerate untracked files: %w", err)
	}
	var paths []string
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		name := string(entry)
		if !fs.ValidPath(name) || name == "." {
			return nil, errors.New("invalid untracked path")
		}
		paths = append(paths, name)
	}
	return paths, nil
}

func AuditInventory(ctx context.Context, workspace string) ([]execution.AuditFile, error) {
	git := exec.CommandContext(ctx, "git", "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	git.Dir = workspace
	paths, err := git.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := git.Start(); err != nil {
		return nil, err
	}
	const limit = 16 * 1024 * 1024
	raw, readErr := io.ReadAll(io.LimitReader(paths, limit+1))
	closeErr := paths.Close()
	waitErr := git.Wait()
	if len(raw) > limit {
		return nil, errors.New("git audit inventory exceeds the path budget")
	}
	if err := errors.Join(readErr, closeErr, waitErr); err != nil {
		return nil, fmt.Errorf("enumerate Git audit paths: %w", err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var result []execution.AuditFile
	seen := make(map[string]bool)
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := string(entry)
		if name == "" || !fs.ValidPath(name) || seen[name] {
			continue
		}
		seen[name] = true
		data, err := openAuditFile(root, name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errExcludedAuditFile) {
			continue
		}
		if err != nil {
			result = append(result, execution.AuditFile{Path: name, Blocked: true})
			continue
		}
		result = append(result, execution.AuditFile{Path: name, Digest: auditDigest(data), Size: int64(len(data))})
	}
	return result, nil
}

var errExcludedAuditFile = errors.New("file is outside the text audit inventory")

func openAuditFile(root *os.Root, name string) ([]byte, error) {
	if !fs.ValidPath(name) || name == "." {
		return nil, errExcludedAuditFile
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := root.Lstat(filepath.Join(parts[:i+1]...))
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || i == len(parts)-1 && !info.Mode().IsRegular() {
			return nil, errExcludedAuditFile
		}
	}
	file, err := root.OpenFile(filepath.FromSlash(name), auditOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errExcludedAuditFile
	}
	data, err := io.ReadAll(io.LimitReader(file, auditMaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > auditMaxFile {
		return nil, errors.New("file exceeds the audit read budget")
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, errExcludedAuditFile
	}
	return data, nil
}

func AuditRead(ctx context.Context, workspace, path string, offset int64, limit int) (execution.AuditChunk, error) {
	if err := ctx.Err(); err != nil {
		return execution.AuditChunk{}, err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return execution.AuditChunk{}, err
	}
	defer func() { _ = root.Close() }()
	data, err := openAuditFile(root, path)
	if err != nil {
		return execution.AuditChunk{}, err
	}
	if offset < 0 || offset > int64(len(data)) || offset < int64(len(data)) && !utf8.RuneStart(data[offset]) {
		return execution.AuditChunk{}, errors.New("audit read offset must be at a UTF-8 boundary inside the file")
	}
	end := min(int(offset)+limit, len(data))
	for end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}
	return execution.AuditChunk{
		Path: path, Digest: auditDigest(data), Start: offset, End: int64(end), Size: int64(len(data)), Text: string(data[offset:end]),
	}, nil
}

func auditDigest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
