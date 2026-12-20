package execution

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/diasYuri/y/pkg/tools"
)

type effectWaiter struct {
	runID      string
	paths      []string
	identities []os.FileInfo
	write      bool
	ready      chan struct{}
	granted    bool
	active     bool
}

func (w *Work) EffectWaiterCount(runID string) int {
	w.effectMu.Lock()
	defer w.effectMu.Unlock()
	count := 0
	for _, waiter := range w.waitingEffects {
		if waiter.runID == runID {
			count++
		}
	}
	return count
}

func (w *Work) acquireGuardedEffect(ctx context.Context, workspace string, request tools.ToolRequest) (func(), error) {
	if isBoardTool(request.Name) || isWorkspaceControlTool(request.Name) {
		return func() {}, nil
	}
	if !isWorkspaceScopeTool(request.Name) && !IsWorkspaceMutation(request.Name) {
		return func() {}, nil
	}
	paths, recognized, err := scopedPaths(workspace, request.Name, request.Arguments)
	if err != nil {
		return nil, err
	}
	if !recognized || len(paths) == 0 {
		paths = []string{"."}
	}
	canonical := make([]string, 0, len(paths))
	identities := make([]os.FileInfo, 0, len(paths))
	for _, path := range paths {
		relative, err := workspaceRelativePath(workspace, path)
		if err != nil {
			return nil, err
		}
		canonical = append(canonical, relative)
		if info, err := os.Stat(filepath.Join(workspace, filepath.FromSlash(relative))); err == nil {
			identities = append(identities, info)
		}
	}
	return w.acquireEffect(ctx, request.RunID, canonical, identities, IsWorkspaceMutation(request.Name))
}

func isWorkspaceControlTool(name string) bool {
	return strings.HasPrefix(name, "subagent_") || strings.HasPrefix(name, "task_") ||
		strings.HasPrefix(name, "memory.") || strings.HasPrefix(name, "skill_") || name == "user_question"
}

func (w *Work) acquireEffect(ctx context.Context, runID string, paths []string, identities []os.FileInfo, write bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waiter := &effectWaiter{runID: runID, paths: append([]string(nil), paths...), identities: append([]os.FileInfo(nil), identities...), write: write, ready: make(chan struct{})}
	w.effectMu.Lock()
	if len(w.waitingEffects) == 0 && w.effectAvailableLocked(waiter) {
		w.grantEffectLocked(waiter)
	} else {
		w.waitingEffects = append(w.waitingEffects, waiter)
	}
	w.effectMu.Unlock()
	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			w.releaseEffect(waiter)
			return nil, err
		}
		var once sync.Once
		return func() { once.Do(func() { w.releaseEffect(waiter) }) }, nil
	case <-ctx.Done():
		w.effectMu.Lock()
		if waiter.active {
			w.removeActiveEffectLocked(waiter)
		} else {
			w.removeWaitingEffectLocked(waiter)
		}
		w.advanceEffectsLocked()
		w.effectMu.Unlock()
		return nil, ctx.Err()
	}
}

func (w *Work) effectAvailableLocked(candidate *effectWaiter) bool {
	for _, active := range w.activeEffects {
		if effectRequestsConflict(candidate, active) {
			return false
		}
	}
	return true
}

func (w *Work) grantEffectLocked(waiter *effectWaiter) {
	waiter.granted = true
	waiter.active = true
	w.activeEffects = append(w.activeEffects, waiter)
	close(waiter.ready)
}

func (w *Work) releaseEffect(waiter *effectWaiter) {
	w.effectMu.Lock()
	defer w.effectMu.Unlock()
	w.removeActiveEffectLocked(waiter)
	w.advanceEffectsLocked()
}

func (w *Work) removeActiveEffectLocked(waiter *effectWaiter) {
	for i, active := range w.activeEffects {
		if active == waiter {
			w.activeEffects = append(w.activeEffects[:i], w.activeEffects[i+1:]...)
			waiter.active = false
			return
		}
	}
}

func (w *Work) removeWaitingEffectLocked(waiter *effectWaiter) {
	for i, waiting := range w.waitingEffects {
		if waiting == waiter {
			w.waitingEffects = append(w.waitingEffects[:i], w.waitingEffects[i+1:]...)
			return
		}
	}
}

func (w *Work) advanceEffectsLocked() {
	for len(w.waitingEffects) > 0 {
		waiter := w.waitingEffects[0]
		if !w.effectAvailableLocked(waiter) {
			return
		}
		w.waitingEffects = w.waitingEffects[1:]
		w.grantEffectLocked(waiter)
	}
}

func effectRequestsConflict(left, right *effectWaiter) bool {
	if !left.write && !right.write {
		return false
	}
	for _, a := range left.paths {
		for _, b := range right.paths {
			if scopesOverlap(a, b) {
				return true
			}
		}
	}
	for _, a := range left.identities {
		for _, b := range right.identities {
			if os.SameFile(a, b) {
				return true
			}
		}
	}
	return false
}

func (g *Guard) acquireToolEffect(ctx context.Context, request tools.ToolRequest) (func(), error) {
	if g.Work == nil {
		return func() {}, nil
	}
	return g.Work.acquireGuardedEffect(ctx, g.Workspace, request)
}
