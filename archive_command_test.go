package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type commandTestStatus struct {
	PendingRound  string                    `json:"pending_round"`
	Conversations []commandTestConversation `json:"conversations"`
}

type commandTestConversation struct {
	ID           string               `json:"id"`
	State        string               `json:"state"`
	CurrentSHA   string               `json:"current_sha"`
	MissingCount int                  `json:"missing_count"`
	Versions     []commandTestVersion `json:"versions"`
}

type commandTestVersion struct {
	RawSHA     string `json:"raw_sha256"`
	ContentSHA string `json:"content_sha256"`
	Source     string `json:"source"`
}

func runOfflineArchiveCommand(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	var output bytes.Buffer
	err := run(context.Background(), args, &output, func() (*chatClient, error) {
		t.Fatalf("%v tried to open Codex credentials", args[:2])
		return nil, nil
	})
	return output.Bytes(), err
}

func readCommandArchiveStatus(t *testing.T, dir string) (commandTestStatus, []byte) {
	t.Helper()
	output, err := runOfflineArchiveCommand(t, "archive", "status", dir)
	if err != nil {
		t.Fatal(err)
	}
	var status commandTestStatus
	if err := json.Unmarshal(output, &status); err != nil {
		t.Fatalf("invalid archive status JSON: %s (%v)", output, err)
	}
	return status, output
}

func TestArchiveHelpDoesNotOpenCredentials(t *testing.T) {
	for _, args := range [][]string{
		{"archive", "sync", "--help"},
		{"archive", "import", "-h"},
		{"archive", "status", "--help"},
	} {
		output, err := runOfflineArchiveCommand(t, args...)
		if err != nil || !bytes.Contains(output, []byte("txcript archive "+args[1]+" ")) {
			t.Fatalf("help failed for %v: %v", args, err)
		}
	}
	if _, err := runOfflineArchiveCommand(t, "archive", "sync", "--extra"); err == nil {
		t.Fatal("unknown option was interpreted as the archive directory")
	}
}

func commandArchiveRead(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func commandArchiveWrite(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func expectedCommandVersion(t *testing.T, body, source string) commandTestVersion {
	t.Helper()
	rawSHA := sha256.Sum256([]byte(body))
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(body)); err != nil {
		t.Fatal(err)
	}
	contentSHA := sha256.Sum256(compact.Bytes())
	return commandTestVersion{RawSHA: hex.EncodeToString(rawSHA[:]), ContentSHA: hex.EncodeToString(contentSHA[:]), Source: source}
}

func TestArchiveImportIsIdempotentAndOffline(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "archive")
	const first = ` {"id":"` + firstID + `", "mapping":{"root":{"children":["a","b"]}}, "current_node":"a", "extra":9007199254740993} `
	const reformatted = first + " "
	const edited = `{"id":"` + firstID + `","mapping":{"root":{"children":["a","b"]}},"current_node":"b","extra":9007199254740993}`
	const second = `{"conversation_id":"` + secondID + `","mapping":{}}`
	const contents = second + "\r\n" + first + "\r\n" + first + "\n" + reformatted + "\n" + edited
	input := commandArchiveWrite(t, root, "old-export.jsonl", contents)
	if _, err := runOfflineArchiveCommand(t, "archive", "import", dir, input); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "journal.jsonl")
	journal := commandArchiveRead(t, journalPath)
	alias := commandArchiveWrite(t, root, "moved-export.jsonl", contents)
	for _, filename := range []string{input, alias} {
		if _, err := runOfflineArchiveCommand(t, "archive", "import", dir, filename); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(commandArchiveRead(t, journalPath), journal) {
			t.Fatal("importing the same data again changed journal.jsonl")
		}
		if string(commandArchiveRead(t, filename)) != contents {
			t.Fatal("import changed the source file")
		}
	}
	status, _ := readCommandArchiveStatus(t, dir)
	if status.PendingRound != "" || len(status.Conversations) != 2 {
		t.Fatalf("unexpected imported archive status: %+v", status)
	}
	for i, item := range []struct {
		id       string
		versions []string
	}{
		{firstID, []string{first, reformatted, edited}},
		{secondID, []string{second}},
	} {
		got := status.Conversations[i]
		if got.ID != item.id || got.State != "imported" || got.MissingCount != 0 || len(got.Versions) != len(item.versions) {
			t.Fatalf("unexpected status for imported record %s: %+v", item.id, got)
		}
		for j, body := range item.versions {
			want := expectedCommandVersion(t, body, "import")
			if got.Versions[j] != want {
				t.Fatalf("imported version %d differs: got %+v, want %+v", j, got.Versions[j], want)
			}
			if string(commandArchiveRead(t, filepath.Join(dir, "objects", want.RawSHA+".json"))) != body {
				t.Fatal("archived object differed from source bytes")
			}
		}
		if got.CurrentSHA != got.Versions[len(got.Versions)-1].RawSHA {
			t.Fatalf("current SHA for %s does not identify the last imported version", item.id)
		}
	}
	if _, err := runOfflineArchiveCommand(t, "archive", "import", dir, journalPath); err == nil {
		t.Fatal("archive accepted its own journal as import input")
	}
	if !bytes.Equal(commandArchiveRead(t, journalPath), journal) {
		t.Fatal("status or rejected import modified the journal")
	}
}

func TestArchiveImportRestartsAfterBadInput(t *testing.T) {
	const first = `{"id":"` + firstID + `","mapping":{}}`
	const second = `{"id":"` + secondID + `","mapping":{}}`
	for _, tc := range []struct {
		name string
		tail string
	}{
		{"bad complete line", `{"title":"private fixture"}` + "\n" + second + "\n"},
		{"torn final line", `{"title":"private fixture`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "archive")
			bad := first + "\n" + tc.tail
			path := commandArchiveWrite(t, root, "bad.jsonl", bad)
			_, err := runOfflineArchiveCommand(t, "archive", "import", dir, path)
			if err == nil || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "private fixture") {
				t.Fatalf("expected a safe import error with the line number, got %v", err)
			}
			if string(commandArchiveRead(t, path)) != bad {
				t.Fatal("failed import changed the source file")
			}
			status, _ := readCommandArchiveStatus(t, dir)
			if len(status.Conversations) != 1 || status.Conversations[0].ID != firstID {
				t.Fatalf("import did not retain exactly the valid prefix: %+v", status)
			}
			fixed := commandArchiveWrite(t, root, "repaired.jsonl", first+"\n"+second+"\n")
			if _, err := runOfflineArchiveCommand(t, "archive", "import", dir, fixed); err != nil {
				t.Fatal(err)
			}
			status, _ = readCommandArchiveStatus(t, dir)
			if len(status.Conversations) != 2 || len(status.Conversations[0].Versions) != 1 || status.Conversations[1].ID != secondID {
				t.Fatalf("restart did not preserve one prefix version and import the corrected record: %+v", status)
			}
		})
	}
}

func TestArchiveStatusReportsVersionsAndTombstones(t *testing.T) {
	const detail = `{ "conversation_id":"` + firstID + `", "mapping":{"node":{"payload":"private-synthetic-message"}}, "current_node":"node" }`
	var phase atomic.Int32
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/conversations":
			if phase.Load() <= 0 && r.URL.Query().Get("is_archived") == "false" {
				fmt.Fprintf(w, `{"items":[{"id":%q,"update_time":1700000000}]}`, firstID)
			} else {
				fmt.Fprint(w, `{"items":[]}`)
			}
		case "/backend-api/conversation/" + firstID:
			switch phase.Load() {
			case -1:
				w.WriteHeader(http.StatusForbidden)
			case 1:
				w.WriteHeader(http.StatusNotFound)
			case 2:
				w.WriteHeader(http.StatusGone)
			default:
				fmt.Fprint(w, detail)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	})
	client.auth.userID = "scope-fixture-user"
	open := func() (*chatClient, error) { return client, nil }
	dir := filepath.Join(t.TempDir(), "archive")
	journalPath := filepath.Join(dir, "journal.jsonl")
	phase.Store(-1)
	if err := run(context.Background(), []string{"archive", "sync", "--request-interval", "0s", dir}, &bytes.Buffer{}, open); err == nil {
		t.Fatal("sync unexpectedly accepted forbidden details")
	}
	pending, _ := readCommandArchiveStatus(t, dir)
	if pending.PendingRound == "" || pending.Conversations == nil || len(pending.Conversations) != 0 {
		t.Fatalf("status did not report the uncompleted round: %+v", pending)
	}
	for i, state := range []string{"present", "missing", "tombstone"} {
		phase.Store(int32(i))
		if err := run(context.Background(), []string{"archive", "sync", "--request-interval", "0s", dir}, &bytes.Buffer{}, open); err != nil {
			t.Fatal(err)
		}
		journal := commandArchiveRead(t, journalPath)
		status, output := readCommandArchiveStatus(t, dir)
		if status.PendingRound != "" || len(status.Conversations) != 1 {
			t.Fatalf("unexpected status after %s round: %+v", state, status)
		}
		got := status.Conversations[0]
		wantVersion := expectedCommandVersion(t, detail, "live")
		if got.ID != firstID || got.State != state || got.MissingCount != i || got.CurrentSHA != wantVersion.RawSHA || len(got.Versions) != 1 || got.Versions[0] != wantVersion {
			t.Fatalf("unexpected conversation state after %s round: %+v", state, got)
		}
		if bytes.Contains(output, []byte("private-synthetic-message")) || bytes.Contains(journal, []byte("private-synthetic-message")) {
			t.Fatal("status or journal exposed the raw conversation")
		}
		if !bytes.Equal(commandArchiveRead(t, journalPath), journal) {
			t.Fatal("status changed journal.jsonl")
		}
		if string(commandArchiveRead(t, filepath.Join(dir, "objects", wantVersion.RawSHA+".json"))) != detail {
			t.Fatal("live archive mutated or removed the original object")
		}
	}
}

func TestArchiveDoesNotPersistCredentials(t *testing.T) {
	const user = "private-fixture-user"
	const email = "private-fixture-email@example.invalid"
	const refreshToken = "private-fixture-refresh-token"
	const claims = `{"email":"` + email + `","https://api.openai.com/auth":{"chatgpt_user_id":"` + user + `"}}`
	idToken := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
	auth, err := parseCredentials([]byte(fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":"test-access-token","account_id":"test-account-id","id_token":%q,"refresh_token":%q}}`, idToken, refreshToken)), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"items":[]}`)
	})
	openAuth := auth
	open := func() (*chatClient, error) {
		// Each invocation is a fresh client. Only the local test connection is shared.
		fresh := newChatClient(openAuth)
		fresh.origin, fresh.http = client.origin, client.http
		return fresh, nil
	}
	root := t.TempDir()
	var syncOutput bytes.Buffer
	liveDir := filepath.Join(root, "live")
	if err := run(context.Background(), []string{"archive", "sync", "--request-interval", "0s", liveDir}, &syncOutput, open); err != nil {
		t.Fatal(err)
	}
	status, output := readCommandArchiveStatus(t, liveDir)
	if status.PendingRound != "" || status.Conversations == nil || len(status.Conversations) != 0 {
		t.Fatalf("empty archive did not report an empty conversation array: %+v", status)
	}
	journal := commandArchiveRead(t, filepath.Join(liveDir, "journal.jsonl"))
	mark := requests.Load()
	openAuth.userID = "private-fixture-other-user"
	err = run(context.Background(), []string{"archive", "sync", "--request-interval", "0s", liveDir}, &syncOutput, open)
	if err == nil || requests.Load() != mark {
		t.Fatalf("archive accepted another user or made a request before checking scope: %v", err)
	}
	for _, value := range []string{user, openAuth.userID, email, refreshToken, auth.accountID, auth.accessToken, idToken} {
		for _, text := range []string{string(journal), string(output), syncOutput.String(), err.Error()} {
			if strings.Contains(text, value) {
				t.Fatal("archive metadata, output or error exposed a credential value")
			}
		}
	}
	if !bytes.Equal(commandArchiveRead(t, filepath.Join(liveDir, "journal.jsonl")), journal) {
		t.Fatal("failed sync mutated the prior account's journal")
	}
	input := commandArchiveWrite(t, root, "old.jsonl", `{"id":"`+firstID+`","mapping":{}}`+"\n")
	if _, err := runOfflineArchiveCommand(t, "archive", "import", liveDir, input); err == nil {
		t.Fatal("offline import was accepted into the live archive")
	}
	offlineDir := filepath.Join(root, "offline")
	if _, err := runOfflineArchiveCommand(t, "archive", "import", offlineDir, input); err != nil {
		t.Fatal(err)
	}
	openAuth = auth
	if err := run(context.Background(), []string{"archive", "sync", "--request-interval", "0s", offlineDir}, &bytes.Buffer{}, open); err == nil || requests.Load() != mark {
		t.Fatalf("sync accepted the offline archive or contacted ChatGPT before checking its kind: %v", err)
	}
}
