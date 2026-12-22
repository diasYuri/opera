//go:build !windows

package contextfiles

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestAuditOpenDoesNotBlockOnFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	reason, err := InvestigationExclusion(t.Context(), dir, "pipe")
	if err != nil || reason != "special file: content was not read" {
		t.Fatalf("FIFO classification = %q %v", reason, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	file, err := root.OpenFile("pipe", auditOpenFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := file.Stat()
	if err != nil || info.Mode().IsRegular() {
		t.Fatalf("FIFO accepted as regular: %v %v", info, err)
	}
}
