package execution

import (
	"context"
	"encoding/json"
	"runtime"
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
