package processlock

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLockIsReleasedWhenOwnerProcessDies(t *testing.T) {
	if os.Getenv("OPERA_PROCESS_LOCK_HELPER") == "1" {
		root := os.Getenv("OPERA_PROCESS_LOCK_ROOT")
		release, acquired, err := TryAcquire(context.Background(), root, "child/with:unsafe-path")
		if err != nil || !acquired {
			fmt.Fprintf(os.Stderr, "acquire lock: acquired=%v err=%v", acquired, err)
			os.Exit(2)
		}
		defer release()
		if _, err := fmt.Fprintln(os.Stdout, "locked"); err != nil {
			t.Fatal(err)
		}
		// Keep a live timer so the runtime cannot terminate this helper as deadlocked.
		time.Sleep(time.Minute)
		t.Fatal("parent did not terminate lock helper")
	}

	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockIsReleasedWhenOwnerProcessDies$")
	cmd.Env = append(os.Environ(), "OPERA_PROCESS_LOCK_HELPER=1", "OPERA_PROCESS_LOCK_ROOT="+root)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "locked\n" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("lock helper did not acquire lock: line=%q err=%v", line, err)
	}

	if release, acquired, err := TryAcquire(context.Background(), root, "child/with:unsafe-path"); err != nil || acquired {
		if release != nil {
			release()
		}
		t.Fatalf("lock was not exclusive: acquired=%v err=%v", acquired, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	release, acquired, err := TryAcquire(context.Background(), root, "child/with:unsafe-path")
	if err != nil || !acquired {
		t.Fatalf("lock was not released after process death: acquired=%v err=%v", acquired, err)
	}
	release()
	if entries, err := filepath.Glob(filepath.Join(root, "*.lock")); err != nil || len(entries) != 1 {
		t.Fatalf("expected one hashed lock file, got %v (%v)", entries, err)
	}
}

func TestLockHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, acquired, err := TryAcquire(ctx, t.TempDir(), "child"); acquired || err == nil {
		t.Fatalf("canceled acquisition = acquired %v, err %v", acquired, err)
	}
}
