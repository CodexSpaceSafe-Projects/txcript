package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type faultArchiveJournal struct {
	archiveJournal
	shortWrite bool
}

func (j faultArchiveJournal) Write(p []byte) (int, error) {
	if j.shortWrite {
		return j.archiveJournal.Write(p[:len(p)/2])
	}
	return j.archiveJournal.Write(p)
}

func (j faultArchiveJournal) Sync() error { return errors.New("injected sync failure") }

func TestArchiveCommitFaults(t *testing.T) {
	for _, tc := range []struct {
		name         string
		installFault func(*testing.T, *archiveStore, []byte)
		wantVersions int
	}{
		{"object publication", func(t *testing.T, store *archiveStore, body []byte) {
			t.Helper()
			if err := os.Mkdir(store.objectPath(archiveDigest(body)), 0o700); err != nil {
				t.Fatal(err)
			}
		}, 1},
		{"journal short write", func(t *testing.T, store *archiveStore, _ []byte) {
			store.journal = faultArchiveJournal{archiveJournal: store.journal, shortWrite: true}
		}, 1},
		{"journal sync error with complete record", func(t *testing.T, store *archiveStore, _ []byte) {
			store.journal = faultArchiveJournal{archiveJournal: store.journal}
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			store := mustOpenTestArchive(t, dir, "offline", "")
			first := []byte(fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID))
			if err := store.addVersion("import", firstID, "", first); err != nil {
				t.Fatal(err)
			}
			next := []byte(fmt.Sprintf(`{"id":%q,"mapping":{},"title":"updated"}`, firstID))
			tc.installFault(t, store, next)
			if err := store.addVersion("import", firstID, "", next); err == nil {
				t.Fatal("fault did not interrupt commit")
			}
			if store.conversations[firstID].CurrentSHA != archiveDigest(first) {
				t.Fatal("failed commit updated in-memory state")
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := mustOpenTestArchive(t, dir, "offline", "")
			if got := len(reopened.conversations[firstID].Versions); got != tc.wantVersions {
				t.Fatalf("after reopening got %d versions, want %d", got, tc.wantVersions)
			}
			preserved, err := os.ReadFile(reopened.objectPath(archiveDigest(first)))
			if err != nil || !bytes.Equal(preserved, first) {
				t.Fatal("the previous original version was lost")
			}
		})
	}
}

func TestArchiveCommitAcrossProcessExit(t *testing.T) {
	const dirEnv = "TXCRIPT_TEST_COMMIT_DIR"
	const phaseEnv = "TXCRIPT_TEST_COMMIT_PHASE"
	next := []byte(fmt.Sprintf(`{"id":%q,"mapping":{},"title":"updated"}`, firstID))
	if dir := os.Getenv(dirEnv); dir != "" {
		store := mustOpenTestArchive(t, dir, "offline", "")
		if os.Getenv(phaseEnv) == "before" {
			if _, _, err := store.putObject(next); err != nil {
				t.Fatal(err)
			}
			// Simulate a process stopping after the object and part of its event reached disk.
			if _, err := io.WriteString(store.journal, `{"type":"import"`); err != nil {
				t.Fatal(err)
			}
			if err := store.journal.Sync(); err != nil {
				t.Fatal(err)
			}
		} else if err := store.addVersion("import", firstID, "", next); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			old := []byte(fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID))
			store := mustOpenTestArchive(t, dir, "offline", "")
			if err := store.addVersion("import", firstID, "", old); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestArchiveCommitAcrossProcessExit$")
			cmd.Env = append(os.Environ(), dirEnv+"="+dir, phaseEnv+"="+phase)
			if _, err := cmd.StdinPipe(); err != nil {
				t.Fatal(err)
			}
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
			if got, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || got != "ready\n" {
				t.Fatalf("commit subprocess did not reach the interruption point: %q %v", got, err)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()

			reopened := mustOpenTestArchive(t, dir, "offline", "")
			count := 1
			if phase == "after" {
				count = 2
			}
			if got := len(reopened.conversations[firstID].Versions); got != count {
				t.Fatalf("got %d visible versions after termination, want %d", got, count)
			}
			if err := reopened.addVersion("import", firstID, "", next); err != nil {
				t.Fatal(err)
			}
			row := reopened.conversations[firstID]
			if len(row.Versions) != 2 || row.CurrentSHA != archiveDigest(next) || row.Versions[0].RawSHA != archiveDigest(old) {
				t.Fatal("restart lost the old version or duplicated the new version")
			}
		})
	}
}

func TestArchiveJournalRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, journalSuffix string
		badObject           bool
		wantError           bool
	}{
		{name: "torn tail", journalSuffix: `{"type":"import"`},
		{name: "complete corrupt record", journalSuffix: "invalid\n", wantError: true},
		{name: "unexpected schema", journalSuffix: "{\"type\":\"header\",\"schema\":2}\n", wantError: true},
		{name: "corrupt referenced object", badObject: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			store := mustOpenTestArchive(t, dir, "offline", "")
			body := []byte(fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID))
			if err := store.addVersion("import", firstID, "", body); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, archiveJournalName)
			baseline, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.badObject {
				if err := os.WriteFile(store.objectPath(archiveDigest(body)), []byte("corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			damaged := append(bytes.Clone(baseline), tc.journalSuffix...)
			if err := os.WriteFile(path, damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			reader, readErr := openArchive(dir, "", "")
			if reader != nil {
				reader.Close()
			}
			readback, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(damaged, readback) {
				t.Fatal("read-only reopen changed journal")
			}
			writer, writeErr := openArchive(dir, "offline", "")
			if writer != nil {
				writer.Close()
			}
			if (readErr != nil) != tc.wantError || (writeErr != nil) != tc.wantError {
				t.Fatalf("unexpected reader %v and writer %v", readErr, writeErr)
			}
			after, err := os.ReadFile(path)
			if err != nil || tc.wantError && !bytes.Equal(after, damaged) || !tc.wantError && !bytes.Equal(after, baseline) {
				t.Fatal("journal was truncated at the wrong boundary")
			}
		})
	}
}

func TestArchivePrivatePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows inherits the parent's ACL")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "archive")
	store := mustOpenTestArchive(t, dir, "offline", "")
	for _, path := range []string{dir, filepath.Join(dir, archiveJournalName), filepath.Join(dir, archiveObjectsName)} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("managed path exposes group or world permissions: %v", err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openArchive(dir, "offline", ""); err == nil {
		reopened.Close()
		t.Fatal("accepted open permissions")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", string(os.PathSeparator), string(os.PathSeparator) + "."} {
		if reopened, err := openArchive(filepath.Join(root, "link")+suffix, "offline", ""); err == nil {
			reopened.Close()
			t.Fatal("accepted symlink archive path")
		}
	}
}

func TestArchiveJournalRejectsIncorrectObjectMetadata(t *testing.T) {
	for _, key := range []string{"id", "content_sha256"} {
		t.Run(key, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			store := mustOpenTestArchive(t, dir, "offline", "")
			body := []byte(fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID))
			if err := store.addVersion("import", firstID, "", body); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, archiveJournalName)
			journal, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			old, replacement := firstID, secondID
			if key == "content_sha256" {
				old, replacement = archiveDigest(body), strings.Repeat("b", 64)
			}
			damaged := strings.Replace(string(journal), fmt.Sprintf(`%q:%q`, key, old), fmt.Sprintf(`%q:%q`, key, replacement), 1)
			if damaged == string(journal) {
				t.Fatal("test failed to replace metadata")
			}
			if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
				t.Fatal(err)
			}
			if opened, err := openArchive(dir, "", ""); err == nil {
				opened.Close()
				t.Fatal("accepted event whose metadata did not describe the original object")
			}
		})
	}
}

func mustOpenTestArchive(t *testing.T, dir, kind, scope string) *archiveStore {
	t.Helper()
	store, err := openArchive(dir, kind, scope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestArchiveAppendRejectsInvalidReference(t *testing.T) {
	store := mustOpenTestArchive(t, filepath.Join(t.TempDir(), "archive"), "offline", "")
	err := store.appendEvent(archiveEvent{Type: "import", ID: firstID, RawSHA: strings.Repeat("a", 64), ContentSHA: strings.Repeat("b", 64)})
	if err == nil || errors.Is(err, io.ErrShortWrite) || len(store.conversations) != 0 {
		t.Fatalf("invalid object reference committed: %v", err)
	}
}
