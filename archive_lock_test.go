package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestArchiveLockAcrossProcessExit(t *testing.T) {
	const childPathEnv = "TXCRIPT_TEST_ARCHIVE_LOCK_PATH"
	if path := os.Getenv(childPathEnv); path != "" {
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := lockArchiveFile(file); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(os.Stdout, "locked"); err != nil {
			t.Fatal(err)
		}
		// Keep the lock until the parent terminates this process.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "archive.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestArchiveLockAcrossProcessExit$")
	child.Env = append(os.Environ(), childPathEnv+"="+path)
	child.Stderr = os.Stderr
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	if output, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || output != "locked\n" {
		t.Fatalf("child did not acquire archive lock, got %q, error %v", output, err)
	}
	if err := lockArchiveFile(file); err == nil || err.Error() != "archive is already in use" {
		t.Fatalf("expected archive lock contention, got %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := lockArchiveFile(file); err != nil {
		t.Fatalf("could not re-acquire archive lock after process exit: %v", err)
	}
}
