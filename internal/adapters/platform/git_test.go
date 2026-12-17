package platform

import (
	"os/exec"
	"strings"
	"testing"
)

func TestGitBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", dir)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, data, err)
		}
		return strings.TrimSpace(string(data))
	}
	if got := GitBranch(t.Context(), dir); got != "" {
		t.Fatal(got)
	}
	git("init", "-q", "-b", "feature/footer")
	if got := GitBranch(t.Context(), dir); got != "feature/footer" {
		t.Fatal(got)
	}
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	git("switch", "--detach", "-q")
	if got := GitBranch(t.Context(), dir); got != "detached "+git("rev-parse", "--short", "HEAD") {
		t.Fatal(got)
	}
}
