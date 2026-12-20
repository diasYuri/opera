package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/diasYuri/y/pkg/tools"
)

func TestGuardedEffectsAllowDisjointWritesAndOrderOverlaps(t *testing.T) {
	work := NewWork(nil, 1, 1)
	workspace := t.TempDir()
	ctx := context.Background()

	releaseA, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", "src/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	releaseB, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", "docs/readme.md"))
	if err != nil {
		releaseA()
		t.Fatalf("disjoint write waited behind another path: %v", err)
	}

	conflicting := make(chan func(), 1)
	conflictError := make(chan error, 1)
	go func() {
		release, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("read_file", "src/a.go"))
		if err != nil {
			conflictError <- err
			return
		}
		conflicting <- release
	}()
	waitForEffectWaiters(t, work, 1)
	select {
	case release := <-conflicting:
		release()
		releaseA()
		releaseB()
		t.Fatal("overlapping read started while a write was active")
	default:
	}

	releaseA()
	select {
	case release := <-conflicting:
		release()
	case err := <-conflictError:
		releaseB()
		t.Fatal(err)
	case <-time.After(time.Second):
		releaseB()
		t.Fatal("overlapping read did not start after the write released its path")
	}
	releaseB()
}

func TestGuardedReadPairsCanShareAPath(t *testing.T) {
	work := NewWork(nil, 1, 1)
	workspace := t.TempDir()
	first, err := work.acquireGuardedEffect(context.Background(), workspace, fileEffect("read_file", "src/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := work.acquireGuardedEffect(context.Background(), workspace, fileEffect("read_file", "src/a.go"))
	if err != nil {
		first()
		t.Fatalf("compatible reads were serialized: %v", err)
	}
	second()
	first()
}

func TestGuardedEffectsLockSymlinkAliasesTogether(t *testing.T) {
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	workspace := t.TempDir()
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	if err := os.MkdirAll(filepath.Join(workspace, "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "internal"), filepath.Join(workspace, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", "internal/shared.go")
		request.RunID = "child-run"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(writeEntered)
			select {
			case <-releaseWrite:
				return tools.ToolResponse{}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})
		writeDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("child write did not enter the guarded effect")
	}
	readEntered := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", "alias/shared.go")
		request.RunID = "parent-run"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(readEntered)
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	select {
	case <-readEntered:
		t.Fatal("read through a symlink alias did not wait for the overlapping write")
	case err := <-readDone:
		t.Fatalf("read through a symlink alias finished before the write released: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	release()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("symlink-aliased read did not proceed after the write released")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("child write did not finish after it was released")
	}
}

func TestGuardedEffectsResolveRelativeSymlinkTargetsFromCanonicalParent(t *testing.T) {
	workspace := t.TempDir()
	for _, directory := range []string{"real/dir/new-dir", "real/new-dir", "new-dir", "routed/deep", "routed/new-dir"} {
		if err := os.MkdirAll(filepath.Join(workspace, directory), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "real", "sibling.go"), []byte("target"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "sibling.go"), []byte("decoy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "real", "dir", "sibling.go"), []byte("decoy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "routed", "sibling.go"), []byte("target"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "real", "dir", "absolute-sibling.go"), []byte("decoy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "routed", "absolute-sibling.go"), []byte("target"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "real", "dir"), filepath.Join(workspace, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(workspace, "routed", "deep"), filepath.Join(workspace, "real", "dir", "redirect")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../sibling.go", filepath.Join(workspace, "alias", "existing-link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../new-dir", filepath.Join(workspace, "alias", "new-dir-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("redirect/../sibling.go", filepath.Join(workspace, "alias", "nested-existing-link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("redirect/../new-dir", filepath.Join(workspace, "alias", "nested-new-dir-link")); err != nil {
		t.Fatal(err)
	}
	absoluteExistingTarget := filepath.Join(workspace, "real", "dir", "redirect") + string(filepath.Separator) + ".." + string(filepath.Separator) + "absolute-sibling.go"
	if err := os.Symlink(absoluteExistingTarget, filepath.Join(workspace, "alias", "absolute-existing-link.go")); err != nil {
		t.Fatal(err)
	}
	absoluteMissingTarget := filepath.Join(workspace, "real", "dir", "redirect") + string(filepath.Separator) + ".." + string(filepath.Separator) + "new-dir"
	if err := os.Symlink(absoluteMissingTarget, filepath.Join(workspace, "alias", "absolute-new-dir-link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		canonical string
		alias     string
		missing   bool
	}{
		{name: "existing target", canonical: "real/sibling.go", alias: "alias/existing-link.go"},
		{name: "missing leaf", canonical: "real/new-dir/missing.go", alias: "alias/new-dir-link/missing.go", missing: true},
		{name: "existing target through symlink and parent", canonical: "routed/sibling.go", alias: "alias/nested-existing-link.go"},
		{name: "missing leaf through symlink and parent", canonical: "routed/new-dir/missing.go", alias: "alias/nested-new-dir-link/missing.go", missing: true},
		{name: "absolute existing target through symlink and parent", canonical: "routed/absolute-sibling.go", alias: "alias/absolute-existing-link.go"},
		{name: "absolute missing leaf through symlink and parent", canonical: "routed/new-dir/missing.go", alias: "alias/absolute-new-dir-link/missing.go", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canonicalPath := filepath.Join(workspace, tc.canonical)
			aliasPath := filepath.Join(workspace, tc.alias)
			if tc.missing {
				canonicalPath = filepath.Dir(canonicalPath)
				aliasPath = filepath.Dir(aliasPath)
			}
			canonicalTarget, err := filepath.EvalSymlinks(canonicalPath)
			if err != nil {
				t.Fatal(err)
			}
			aliasTarget, err := filepath.EvalSymlinks(aliasPath)
			if err != nil || aliasTarget != canonicalTarget {
				t.Fatalf("filesystem alias target = %q, want %q: %v", aliasTarget, canonicalTarget, err)
			}
			assertGuardedEffectAliasConflict(t, workspace, tc.canonical, tc.alias)
		})
	}
}

func TestGuardedEffectsRejectSymlinkCycles(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Symlink("cycle-b", filepath.Join(workspace, "cycle-a")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("cycle-a", filepath.Join(workspace, "cycle-b")); err != nil {
		t.Fatal(err)
	}
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	request := fileEffect("read_file", "cycle-a")
	request.RunID = "root"
	called := false
	if _, err := guard.Middleware(context.Background(), request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("read through a symlink cycle was allowed: called=%v err=%v", called, err)
	}
}

func TestGuardedEffectsRejectAcyclicSymlinkChainOverHopLimit(t *testing.T) {
	workspace := t.TempDir()
	const hops = 256
	if err := os.WriteFile(filepath.Join(workspace, "target.go"), []byte("target"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < hops; i++ {
		name := fmt.Sprintf("hop-%03d", i)
		target := fmt.Sprintf("hop-%03d", i+1)
		if i == hops-1 {
			target = "target.go"
		}
		if err := os.Symlink(target, filepath.Join(workspace, name)); err != nil {
			if i == 0 {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
	}
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	request := fileEffect("read_file", "hop-000")
	request.RunID = "root"
	called := false
	if _, err := guard.Middleware(context.Background(), request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err == nil || called {
		t.Fatalf("read through an acyclic symlink chain over the hop limit was allowed: called=%v err=%v", called, err)
	}
}

func TestGuardedEffectsLockCaseAliasesTogether(t *testing.T) {
	workspace := t.TempDir()
	canonical := filepath.Join(workspace, "CaseFile.go")
	alias := filepath.Join(workspace, "casefile.go")
	if err := os.WriteFile(canonical, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalInfo, err := os.Stat(canonical)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(canonicalInfo, aliasInfo) {
		t.Skip("workspace filesystem is case-sensitive")
	}
	canonicalKey, err := workspaceRelativePath(workspace, "CaseFile.go")
	if err != nil {
		t.Fatal(err)
	}
	aliasKey, err := workspaceRelativePath(workspace, "casefile.go")
	if err != nil || aliasKey != canonicalKey {
		t.Fatalf("case alias lock keys = %q and %q: %v", canonicalKey, aliasKey, err)
	}
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	releaseWrite, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", "CaseFile.go"))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", "casefile.go")
		request.RunID = "parent"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	releaseWrite()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("case-aliased read did not proceed after the write released")
	}
}

func TestWorkspaceRelativePathPrefersExactHardLinkName(t *testing.T) {
	workspace := t.TempDir()
	a := filepath.Join(workspace, "a.go")
	z := filepath.Join(workspace, "z.go")
	if err := os.WriteFile(a, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, z); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	for _, name := range []string{"a.go", "z.go"} {
		got, err := workspaceRelativePath(workspace, name)
		if err != nil || got != name {
			t.Errorf("workspaceRelativePath(%q) = %q, %v; want exact name", name, got, err)
		}
	}
}

func TestGuardedEffectsLockUnicodeCaseAliasesTogether(t *testing.T) {
	workspace := t.TempDir()
	canonicalName := "Caf\u00e9File.go"
	aliasName := "cafe\u0301file.go"
	canonical := filepath.Join(workspace, canonicalName)
	alias := filepath.Join(workspace, aliasName)
	if err := os.WriteFile(canonical, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalInfo, err := os.Stat(canonical)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(canonicalInfo, aliasInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive")
	}
	canonicalKey, err := workspaceRelativePath(workspace, canonicalName)
	if err != nil {
		t.Fatal(err)
	}
	aliasKey, err := workspaceRelativePath(workspace, aliasName)
	if err != nil || aliasKey != canonicalKey {
		t.Fatalf("Unicode case alias lock keys = %q and %q: %v", canonicalKey, aliasKey, err)
	}
	assertGuardedEffectAliasConflict(t, workspace, canonicalName, aliasName)
}

func TestGuardedEffectsAllowReadableFileUnderSearchOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	directory := filepath.Join(workspace, "search-only")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(directory, "readable.go")
	if err := os.WriteFile(file, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0700) })
	if _, err := os.ReadDir(directory); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}

	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	request := fileEffect("read_file", "search-only/readable.go")
	request.RunID = "reader"
	called := false
	if _, err := guard.Middleware(context.Background(), request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	}); err != nil || !called {
		t.Fatalf("readable file below a search-only directory was rejected: called=%v err=%v", called, err)
	}
}

func TestGuardedEffectsLockEquivalentPathsUnderSearchOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	directory := filepath.Join(workspace, "search-only")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	canonicalName := filepath.Join("search-only", "Caf\u00e9File.go")
	aliasName := filepath.Join("search-only", "cafe\u0301file.go")
	canonical := filepath.Join(workspace, canonicalName)
	if err := os.WriteFile(canonical, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalInfo, err := os.Stat(canonical)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(filepath.Join(workspace, aliasName))
	if err != nil || !os.SameFile(canonicalInfo, aliasInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive")
	}

	a := filepath.Join(directory, "a.go")
	z := filepath.Join(directory, "z.go")
	hardLinksAvailable := os.Link(canonical, a) == nil && os.Link(canonical, z) == nil
	if err := os.Chmod(directory, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0700) })
	if _, err := os.ReadDir(directory); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}

	t.Run("Unicode and case alias", func(t *testing.T) {
		assertGuardedEffectAliasConflict(t, workspace, canonicalName, aliasName)
	})
	t.Run("distinct hard links", func(t *testing.T) {
		if !hardLinksAvailable {
			t.Skip("hard links unavailable")
		}
		assertGuardedEffectAliasConflict(t, workspace, filepath.Join("search-only", "a.go"), filepath.Join("search-only", "z.go"))
	})
}

func TestGuardedEffectsSerializeSearchOnlyDirectoryAliasOverlaps(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	searchOnly := filepath.Join(workspace, "search-only")
	canonicalDirectory := filepath.Join(searchOnly, "Caf\u00e9Dir")
	aliasDirectory := filepath.Join(searchOnly, "cafe\u0301dir")
	if err := os.MkdirAll(canonicalDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonicalDirectory, "existing.go"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonicalDirectory, "other.go"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	otherDirectory := filepath.Join(searchOnly, "other")
	if err := os.Mkdir(otherDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	canonicalInfo, err := os.Stat(canonicalDirectory)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(aliasDirectory)
	if err != nil || !os.SameFile(canonicalInfo, aliasInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive")
	}
	if err := os.Chmod(searchOnly, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(searchOnly, 0700) })
	if _, err := os.ReadDir(searchOnly); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}

	canonicalDir := filepath.Join("search-only", "Caf\u00e9Dir")
	aliasDir := filepath.Join("search-only", "cafe\u0301dir")
	for _, tc := range []struct {
		name  string
		write string
		read  string
	}{
		{name: "directory and existing child", write: canonicalDir, read: filepath.Join(aliasDir, "existing.go")},
		{name: "directory and missing child", write: canonicalDir, read: filepath.Join(aliasDir, "new.go")},
		{name: "matching missing leaves", write: filepath.Join(canonicalDir, "new.go"), read: filepath.Join(aliasDir, "new.go")},
		{name: "case variant missing leaves", write: filepath.Join(canonicalDir, "new.go"), read: filepath.Join(aliasDir, "NEW.GO")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGuardedEffectAliasConflict(t, workspace, tc.write, tc.read)
		})
	}

	t.Run("existing file and missing sibling remain disjoint", func(t *testing.T) {
		assertGuardedEffectsAllowDisjointPaths(t, workspace, filepath.Join(canonicalDir, "existing.go"), filepath.Join(canonicalDir, "new.go"))
	})
	t.Run("existing file and missing path in another directory remain disjoint", func(t *testing.T) {
		assertGuardedEffectsAllowDisjointPaths(t, workspace, filepath.Join(canonicalDir, "existing.go"), filepath.Join("search-only", "other", "new.go"))
	})
	t.Run("existing siblings under search-only ancestor remain disjoint", func(t *testing.T) {
		assertGuardedEffectsAllowDisjointPaths(t, workspace, filepath.Join(canonicalDir, "existing.go"), filepath.Join(canonicalDir, "other.go"))
	})

	t.Run("readable sibling paths remain disjoint", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(workspace, "readable"), 0700); err != nil {
			t.Fatal(err)
		}
		assertGuardedEffectsAllowDisjointPaths(t, workspace, "readable/a.go", "readable/b.go")
	})
}

func TestGuardedEffectsSerializeMissingWriteAliasAfterCreation(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	searchOnly := filepath.Join(workspace, "search-only")
	canonicalDirectory := filepath.Join(searchOnly, "Caf\u00e9Dir")
	aliasDirectory := filepath.Join(searchOnly, "cafe\u0301dir")
	if err := os.MkdirAll(canonicalDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	canonicalDirectoryInfo, err := os.Stat(canonicalDirectory)
	if err != nil {
		t.Fatal(err)
	}
	aliasDirectoryInfo, err := os.Stat(aliasDirectory)
	if err != nil || !os.SameFile(canonicalDirectoryInfo, aliasDirectoryInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive")
	}
	probe := filepath.Join(canonicalDirectory, "aliascheck.go")
	probeAlias := filepath.Join(aliasDirectory, "ALIASCHECK.GO")
	if err := os.WriteFile(probe, []byte("probe"), 0600); err != nil {
		t.Fatal(err)
	}
	probeInfo, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	probeAliasInfo, err := os.Stat(probeAlias)
	if err != nil || !os.SameFile(probeInfo, probeAliasInfo) {
		t.Skip("workspace filesystem is case sensitive for file names")
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(searchOnly, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(searchOnly, 0700) })
	if _, err := os.ReadDir(searchOnly); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}

	canonicalPath := filepath.Join("search-only", "Caf\u00e9Dir", "new.go")
	aliasPath := filepath.Join("search-only", "cafe\u0301dir", "NEW.GO")
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", canonicalPath)
		request.RunID = "writer"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			if err := os.WriteFile(filepath.Join(workspace, canonicalPath), []byte("content"), 0600); err != nil {
				return tools.ToolResponse{}, err
			}
			close(writeEntered)
			select {
			case <-releaseWrite:
				return tools.ToolResponse{}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})
		writeDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("missing-target write did not create its file under the held lock")
	}

	readEntered := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", aliasPath)
		request.RunID = "reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(readEntered)
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	select {
	case <-readEntered:
		t.Fatal("aliased read entered while the created file write lock was held")
	case err := <-readDone:
		t.Fatalf("aliased read completed while the write lock was held: %v", err)
	default:
	}

	release()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("aliased read did not proceed after the write lock released")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("write did not finish after the lock released")
	}
}

func TestGuardedEffectsSerializeCreatedDirectoryAliasDuringMissingWrite(t *testing.T) {
	workspace := newSearchOnlyUnicodeDirectoryFixture(t)
	canonicalTarget := filepath.Join("search-only", "Caf\u00e9Dir", "NewDir", "new.go")
	aliasDirectoryTarget := filepath.Join("search-only", "cafe\u0301dir", "NEWDIR")
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", canonicalTarget)
		request.RunID = "writer"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(workspace, canonicalTarget)), 0700); err != nil {
				return tools.ToolResponse{}, err
			}
			if err := os.WriteFile(filepath.Join(workspace, canonicalTarget), []byte("content"), 0600); err != nil {
				return tools.ToolResponse{}, err
			}
			close(writeEntered)
			select {
			case <-releaseWrite:
				return tools.ToolResponse{}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})
		writeDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("missing-target write did not create its directory and file under the held lock")
	}

	existingReadEntered := make(chan struct{})
	existingReadDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", filepath.Join("search-only", "Caf\u00e9Dir", "existing.go"))
		request.RunID = "existing-reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(existingReadEntered)
			return tools.ToolResponse{}, nil
		})
		existingReadDone <- err
	}()
	select {
	case err := <-existingReadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-existingReadEntered:
	case <-ctx.Done():
		t.Fatal("read of the existing sibling waited behind the missing-target write")
	}
	missingSiblingReadDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", filepath.Join(aliasDirectoryTarget, "missing.go"))
		request.RunID = "missing-sibling-reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		missingSiblingReadDone <- err
	}()
	select {
	case err := <-missingSiblingReadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("read of a distinct missing sibling waited behind the missing-target write")
	}

	release()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("write did not finish after the lock released")
	}
}

func TestGuardedEffectsSerializeCreatedDirectoryAliasesIndependently(t *testing.T) {
	tests := []struct {
		name string
		tool string
		path string
	}{
		{name: "list_files after creation", tool: "list_files", path: filepath.Join("search-only", "cafe\u0301dir", "NEWDIR")},
		{name: "read_file after creation", tool: "read_file", path: filepath.Join("search-only", "cafe\u0301dir", "NEWDIR", "NEW.GO")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertCreatedDirectoryAliasReadWaits(t, tc.tool, tc.path)
		})
	}
}

func assertCreatedDirectoryAliasReadWaits(t *testing.T, readTool, readPath string) {
	t.Helper()
	workspace := newSearchOnlyUnicodeDirectoryFixture(t)
	canonicalTarget := filepath.Join("search-only", "Caf\u00e9Dir", "NewDir", "new.go")
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", canonicalTarget)
		request.RunID = "writer"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			fullPath := filepath.Join(workspace, canonicalTarget)
			if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
				return tools.ToolResponse{}, err
			}
			if err := os.WriteFile(fullPath, []byte("content"), 0600); err != nil {
				return tools.ToolResponse{}, err
			}
			close(writeEntered)
			select {
			case <-releaseWrite:
				return tools.ToolResponse{}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})
		writeDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("missing-target write did not create its directory and file under the held lock")
	}
	aliasInfo, err := os.Stat(filepath.Join(workspace, readPath))
	if err != nil {
		t.Skip("workspace filesystem is case or normalization sensitive for created path names")
	}
	expectedPath := filepath.Join(workspace, canonicalTarget)
	if readTool == "list_files" {
		expectedPath = filepath.Dir(expectedPath)
	}
	expectedInfo, err := os.Stat(expectedPath)
	if err != nil || !os.SameFile(expectedInfo, aliasInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive for created path names")
	}

	readEntered := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect(readTool, readPath)
		request.RunID = "reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(readEntered)
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	select {
	case <-readEntered:
		t.Fatalf("%s through a created directory alias entered while the write lock was held", readTool)
	case err := <-readDone:
		t.Fatalf("%s through a created directory alias completed while the write lock was held: %v", readTool, err)
	default:
	}
	release()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("%s did not proceed after the write lock released", readTool)
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("write did not finish after the lock released")
	}
}

func newSearchOnlyUnicodeDirectoryFixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	searchOnly := filepath.Join(workspace, "search-only")
	canonicalDirectory := filepath.Join(searchOnly, "Caf\u00e9Dir")
	aliasDirectory := filepath.Join(searchOnly, "cafe\u0301dir")
	if err := os.MkdirAll(canonicalDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonicalDirectory, "existing.go"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalDirectoryInfo, err := os.Stat(canonicalDirectory)
	if err != nil {
		t.Fatal(err)
	}
	aliasDirectoryInfo, err := os.Stat(aliasDirectory)
	if err != nil || !os.SameFile(canonicalDirectoryInfo, aliasDirectoryInfo) {
		t.Skip("workspace filesystem is case or normalization sensitive")
	}
	probeDirectory := filepath.Join(canonicalDirectory, "NewDirProbe")
	probeDirectoryAlias := filepath.Join(aliasDirectory, "NEWDIRPROBE")
	if err := os.Mkdir(probeDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	probeDirectoryInfo, err := os.Stat(probeDirectory)
	if err != nil {
		t.Fatal(err)
	}
	probeDirectoryAliasInfo, err := os.Stat(probeDirectoryAlias)
	if err != nil || !os.SameFile(probeDirectoryInfo, probeDirectoryAliasInfo) {
		t.Skip("workspace filesystem is case sensitive for directory names")
	}
	if err := os.Remove(probeDirectory); err != nil {
		t.Fatal(err)
	}
	canonicalLeaf := filepath.Join(canonicalDirectory, "n\u00e9w.go")
	aliasLeaf := filepath.Join(aliasDirectory, "ne\u0301w.go")
	if err := os.WriteFile(canonicalLeaf, []byte("probe"), 0600); err != nil {
		t.Fatal(err)
	}
	canonicalLeafInfo, err := os.Stat(canonicalLeaf)
	if err != nil {
		t.Fatal(err)
	}
	aliasLeafInfo, err := os.Stat(aliasLeaf)
	if err != nil || !os.SameFile(canonicalLeafInfo, aliasLeafInfo) {
		t.Skip("workspace filesystem is normalization sensitive for file names")
	}
	if err := os.Remove(canonicalLeaf); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(searchOnly, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(searchOnly, 0700) })
	if _, err := os.ReadDir(searchOnly); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}
	return workspace
}

func TestGuardedEffectsSerializeNFDLeafAliasBetweenDirectoryAndFileCreation(t *testing.T) {
	workspace := newSearchOnlyUnicodeDirectoryFixture(t)
	canonicalTarget := filepath.Join("search-only", "Caf\u00e9Dir", "NewDir", "n\u00e9w.go")
	aliasTarget := filepath.Join("search-only", "cafe\u0301dir", "NEWDIR", "ne\u0301w.go")
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	directoryCreated := make(chan struct{})
	createLeaf := make(chan struct{})
	leafCreated := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", canonicalTarget)
		request.RunID = "writer"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(workspace, canonicalTarget)), 0700); err != nil {
				return tools.ToolResponse{}, err
			}
			close(directoryCreated)
			select {
			case <-createLeaf:
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
			if err := os.WriteFile(filepath.Join(workspace, canonicalTarget), []byte("content"), 0600); err != nil {
				return tools.ToolResponse{}, err
			}
			close(leafCreated)
			select {
			case <-releaseWrite:
				return tools.ToolResponse{}, nil
			case <-ctx.Done():
				return tools.ToolResponse{}, ctx.Err()
			}
		})
		writeDone <- err
	}()
	select {
	case <-directoryCreated:
	case <-ctx.Done():
		t.Fatal("write did not create NewDir while holding its missing-target lock")
	}

	readEntered := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", aliasTarget)
		request.RunID = "reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(readEntered)
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	select {
	case <-readEntered:
		t.Fatal("NFD leaf alias read entered before the writer created the NFC leaf")
	case err := <-readDone:
		t.Fatalf("NFD leaf alias read completed before the writer created the NFC leaf: %v", err)
	default:
	}

	close(createLeaf)
	select {
	case <-leafCreated:
	case <-ctx.Done():
		t.Fatal("writer did not create the NFC leaf")
	}
	select {
	case <-readEntered:
		t.Fatal("NFD leaf alias read entered while the created leaf write lock was held")
	case err := <-readDone:
		t.Fatalf("NFD leaf alias read completed while the created leaf write lock was held: %v", err)
	default:
	}

	release()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("NFD leaf alias read did not proceed after the write lock released")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("write did not finish after the lock released")
	}
}

func TestGuardedEffectsMissingWriteAllowsExistingSiblingRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("search-only directory permissions are not enforced for this user or platform")
	}
	workspace := t.TempDir()
	searchOnly := filepath.Join(workspace, "search-only")
	canonicalDirectory := filepath.Join(searchOnly, "Caf\u00e9Dir")
	if err := os.MkdirAll(canonicalDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonicalDirectory, "existing.go"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(searchOnly, 0100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(searchOnly, 0700) })
	if _, err := os.ReadDir(searchOnly); err == nil {
		t.Skip("directory read permission is not enforced")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reading a search-only directory returned %v", err)
	}

	assertGuardedEffectsAllowDisjointPaths(t, workspace,
		filepath.Join("search-only", "Caf\u00e9Dir", "new.go"),
		filepath.Join("search-only", "Caf\u00e9Dir", "existing.go"))
}

func TestGuardedEffectsLockGitBlamePathRelativeToCWD(t *testing.T) {
	workspace := t.TempDir()
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx := context.Background()
	releaseWrite, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", "internal/shared.go"))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	readDone := make(chan error, 1)
	go func() {
		request := tools.ToolRequest{RunID: "parent", Name: "git_blame", Arguments: json.RawMessage(`{"cwd":"internal","path":"shared.go"}`)}
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	releaseWrite()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("git_blame did not proceed after the overlapping write released")
	}
}

func TestGuardedEffectsLockWhitespaceOnlyGitPathsAtWorkspaceScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "git_show", args: `{"cwd":"internal","path":"   "}`},
		{name: "git_history empty", args: `{"cwd":"internal","path":""}`},
		{name: "git_history", args: `{"cwd":"internal","path":"   "}`},
		{name: "git_blame", args: `{"cwd":"internal","path":"   "}`},
		{name: "git_search_history", args: `{"cwd":"internal","path":"   ","query":"needle"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			work := NewWork(newDelegationMemoryRecords(), 1, 1)
			guard := &Guard{Workspace: workspace, Work: work}
			work.Service = &Service{Workspace: workspace, Guard: guard}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			releaseWrite, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", "docs/shared.go"))
			if err != nil {
				t.Fatal(err)
			}
			defer releaseWrite()
			readDone := make(chan error, 1)
			go func() {
				request := tools.ToolRequest{RunID: "parent", Name: tc.name, Arguments: json.RawMessage(tc.args)}
				_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
					return tools.ToolResponse{}, nil
				})
				readDone <- err
			}()
			waitForEffectWaiters(t, work, 1)
			releaseWrite()
			select {
			case err := <-readDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("unfiltered Git read did not proceed after the workspace write released")
			}
		})
	}
}

func TestGuardedEffectsRejectGitPathArraysContainingBlankElements(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
		args string
	}{
		{name: "git_diff all blank", tool: "git_diff", args: `{"cwd":"internal","paths":["   "]}`},
		{name: "git_diff mixed", tool: "git_diff", args: `{"cwd":"internal","paths":["main.go","   "]}`},
		{name: "git_diff empty element", tool: "git_diff", args: `{"cwd":"internal","paths":[""]}`},
		{name: "git_diff mixed empty", tool: "git_diff", args: `{"cwd":"internal","paths":["main.go",""]}`},
		{name: "git_diff pathspec then blank", tool: "git_diff", args: `{"cwd":"internal","paths":["*.go"," "]}`},
		{name: "git_log all blank", tool: "git_log", args: `{"cwd":"internal","paths":[" \t "]}`},
		{name: "git_log mixed", tool: "git_log", args: `{"cwd":"internal","paths":["main.go"," \t "]}`},
		{name: "git_log empty element", tool: "git_log", args: `{"cwd":"internal","paths":[""]}`},
		{name: "git_log mixed empty", tool: "git_log", args: `{"cwd":"internal","paths":["main.go",""]}`},
		{name: "git_log pathspec then blank", tool: "git_log", args: `{"cwd":"internal","paths":["*.go"," "]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			work := NewWork(newDelegationMemoryRecords(), 1, 1)
			guard := &Guard{Workspace: workspace, Work: work}
			work.Service = &Service{Workspace: workspace, Guard: guard}
			request := tools.ToolRequest{RunID: "parent", Name: tc.tool, Arguments: json.RawMessage(tc.args)}
			called := false
			if _, err := guard.Middleware(context.Background(), request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
				called = true
				return tools.ToolResponse{}, nil
			}); err == nil || called {
				t.Fatalf("Git path array with blank element was accepted: called=%v err=%v", called, err)
			}
		})
	}
}

func assertGuardedEffectAliasConflict(t *testing.T, workspace, canonicalPath, aliasPath string) {
	t.Helper()
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	writeDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", canonicalPath)
		request.RunID = "writer"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(writeEntered)
			<-releaseWrite
			return tools.ToolResponse{}, nil
		})
		writeDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("write did not enter guarded effects")
	}
	readDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", aliasPath)
		request.RunID = "reader"
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		readDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	release()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("symlink-aliased read did not proceed after the write released")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("write did not finish after it was released")
	}
}

func assertGuardedEffectsAllowDisjointPaths(t *testing.T, workspace, writePath, readPath string) {
	t.Helper()
	work := NewWork(newDelegationMemoryRecords(), 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	releaseWrite, err := work.acquireGuardedEffect(ctx, workspace, fileEffect("write_file", writePath))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	readEntered := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", readPath)
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			return tools.ToolResponse{}, nil
		})
		readEntered <- err
	}()
	select {
	case err := <-readEntered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("read of a disjoint sibling waited behind the write")
	}
}

func TestGuardCoordinatesParentReadWithActiveChildWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	workspace := t.TempDir()
	store := newDelegationMemoryRecords()
	work := NewWork(store, 1, 1)
	guard := &Guard{Workspace: workspace, Work: work}
	work.Service = &Service{Workspace: workspace, Guard: guard}
	child := Child{ID: "child", ParentID: "root", Depth: 1, Status: ChildRunning, attempt: 1, owner: "active-worker"}
	if err := work.casChild(ctx, child, 0); err != nil {
		t.Fatal(err)
	}
	work.setActiveClaim(child)
	defer work.clearActiveClaim(child.ID, child.attempt, child.owner)
	if err := store.Put(ctx, delegationPlanKind, "root", DelegationPlan{ParentID: "root", Nodes: []DelegationNode{
		{ID: "child-work", Owner: "child", ChildID: child.ID, State: "running", ReadScope: []string{"internal"}, WriteScope: []string{"internal"}},
		{ID: "parent-work", Owner: "parent", State: "running", ReadScope: []string{"internal"}, WriteScope: []string{"internal"}},
	}}); err != nil {
		t.Fatal(err)
	}

	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer release()
	childDone := make(chan error, 1)
	go func() {
		request := fileEffect("write_file", "internal/shared.go")
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(writeEntered)
			<-releaseWrite
			return tools.ToolResponse{}, nil
		})
		childDone <- err
	}()
	select {
	case <-writeEntered:
	case <-ctx.Done():
		t.Fatal("child write did not enter the guarded effect")
	}

	readEntered := make(chan struct{})
	parentDone := make(chan error, 1)
	go func() {
		request := fileEffect("read_file", "internal/shared.go")
		_, err := guard.Middleware(ctx, request, tools.ToolDescriptor{Name: request.Name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			close(readEntered)
			return tools.ToolResponse{}, nil
		})
		parentDone <- err
	}()
	waitForEffectWaiters(t, work, 1)
	select {
	case <-readEntered:
		t.Fatal("parent read overlapped the active child's write")
	default:
	}

	release()
	select {
	case err := <-childDone:
		if err != nil {
			t.Fatalf("child write: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("child write did not finish after release")
	}
	select {
	case err := <-parentDone:
		if err != nil {
			t.Fatalf("parent read: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("parent read did not proceed after the child write released its path")
	}
}

func fileEffect(name, path string) tools.ToolRequest {
	return tools.ToolRequest{Name: name, Arguments: json.RawMessage(`{"path":"` + path + `"}`)}
}

func waitForEffectWaiters(t *testing.T, work *Work, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		work.effectMu.Lock()
		ready := len(work.waitingEffects) >= count
		work.effectMu.Unlock()
		if ready {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("effect request did not enter the fair path queue")
}
