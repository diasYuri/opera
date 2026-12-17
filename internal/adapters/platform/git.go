package platform

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// GitBranch resolves the workspace HEAD, including unborn branches and linked
// worktrees. Missing Git or a non-repository leaves the optional label empty.
func GitBranch(ctx context.Context, root string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	ref, err := git("symbolic-ref", "--quiet", "HEAD")
	if err == nil {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		if sha, err := git("rev-parse", "--short", "HEAD"); err == nil {
			return "detached " + sha
		}
	}
	return ""
}
