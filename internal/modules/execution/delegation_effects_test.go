package execution

import (
	"context"
	"encoding/json"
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
	for _, directory := range []string{"real/dir", "real/new-dir", "new-dir"} {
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
	if err := os.Symlink(filepath.Join(workspace, "real", "dir"), filepath.Join(workspace, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("../sibling.go", filepath.Join(workspace, "alias", "existing-link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../new-dir", filepath.Join(workspace, "alias", "new-dir-link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		canonical string
		alias     string
	}{
		{name: "existing target", canonical: "real/sibling.go", alias: "alias/existing-link.go"},
		{name: "missing leaf", canonical: "real/new-dir/missing.go", alias: "alias/new-dir-link/missing.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertGuardedEffectAliasConflict(t, workspace, tc.canonical, tc.alias)
		})
	}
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
