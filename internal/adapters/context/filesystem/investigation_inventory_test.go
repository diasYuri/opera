package contextfiles

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestInvestigationInventoryEnumeratesUntrackedFilesAndRespectsCancellation(t *testing.T) {
	root := t.TempDir()
	git := exec.CommandContext(t.Context(), "git", "init", "-q")
	git.Dir = root
	if output, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	if err := os.MkdirAll(filepath.Join(root, "dir space", "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"dir space/é.txt", "dir space/nested/two"} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git = exec.CommandContext(t.Context(), "git", "add", "dir space/é.txt")
	git.Dir = root
	if output, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, output)
	}
	if err := os.Remove(filepath.Join(root, "dir space", "é.txt")); err != nil {
		t.Fatal(err)
	}
	all, err := InvestigationInventory(t.Context(), root)
	if err != nil || !slices.Contains(all, "dir space/é.txt") {
		t.Fatalf("tracked deletion missing from inventory: %q %v", all, err)
	}
	reason, err := InvestigationExclusion(t.Context(), root, "dir space/é.txt")
	if err != nil || reason != "path is missing: content unavailable" {
		t.Fatalf("deleted file classification: %q %v", reason, err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir space", "link")); err == nil {
		if _, err := AuditRead(t.Context(), root, "dir space/link", 0, 100); err == nil {
			t.Fatal("symlink outside workspace was read")
		}
		if err := os.Remove(filepath.Join(root, "dir space", "link")); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := UntrackedInventory(t.Context(), root)
	if err != nil || len(paths) != 1 || !slices.Contains(paths, "dir space/nested/two") {
		t.Fatalf("inventory = %q, %v", paths, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := UntrackedInventory(ctx, root); err == nil {
		t.Fatal("cancelled inventory succeeded")
	}
}
