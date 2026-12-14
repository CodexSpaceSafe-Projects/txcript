package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestArchiveSyncDetectsChangesWithEqualUpdateTime(t *testing.T) {
	first := fmt.Sprintf(`{
	  "conversation_id": %q, "current_node": "a",
	  "mapping": {"root":{"children":["a","b"]},"a":{"parent":"root","message":{"content":"old"}},"b":{"parent":"root"}},
	  "unknown_field": 9007199254740993123
	}`, firstID)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"branch change", strings.Replace(first, `"current_node": "a"`, `"current_node": "b"`, 1)},
		{"message edit", strings.Replace(first, `"old"`, `"edited"`, 1)},
		{"new message", strings.Replace(first, `"b":{"parent":"root"}`, `"b":{"parent":"root","children":["c"]},"c":{"parent":"b","message":{"content":"new"}}`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			list := archiveTestList(firstID)
			client, _, _ := mockArchiveRound(t, list, "", map[string]string{firstID: first}, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			second := fmt.Sprintf(`{"id":%q,"mapping":{}}`, secondID)
			client, seen, _ := mockArchiveRound(t, archiveTestList(firstID, secondID), "", map[string]string{firstID: tc.body, secondID: second}, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			status := testArchiveState(t, dir)
			if len(status.Conversations) != 2 || seen(firstID) != 1 || seen(secondID) != 1 ||
				len(status.Conversations[0].Versions) != 2 || status.Conversations[0].CurrentSHA != archiveDigest([]byte(tc.body)) {
				t.Fatalf("did not capture same-timestamp change and new conversation: %+v", status)
			}
			for i, body := range []string{first, tc.body} {
				version := status.Conversations[0].Versions[i]
				raw := readTestArchiveObject(t, dir, version.RawSHA)
				if raw != body {
					t.Fatal("original message mapping, fields or formatting changed")
				}
			}
			client, _, _ = mockArchiveRound(t, archiveTestList(firstID, secondID), "", map[string]string{firstID: first, secondID: second}, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			row := testArchiveState(t, dir).Conversations[0]
			if len(row.Versions) != 2 || row.CurrentSHA != archiveDigest([]byte(first)) {
				t.Fatal("switching back to a prior version added a duplicate or left the wrong head")
			}
			client, _, _ = mockArchiveRound(t, archiveTestList(firstID, secondID), "", map[string]string{firstID: " " + first, secondID: second}, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			row = testArchiveState(t, dir).Conversations[0]
			if len(row.Versions) != 3 || row.Versions[0].RawSHA == row.Versions[2].RawSHA ||
				row.Versions[0].ContentSHA != row.Versions[2].ContentSHA {
				t.Fatal("did not distinguish file bytes from content")
			}
		})
	}
}

func TestArchiveSyncResumesOnlyCommittedMatchingRows(t *testing.T) {
	for _, tc := range []struct {
		name, update string
		wantFirst    int
	}{
		{"matching hint", archiveTestList(firstID, secondID), 0},
		{"changed hint", strings.Replace(archiveTestList(firstID, secondID), "100", "101", 1), 1},
		{"missing hint", strings.ReplaceAll(archiveTestList(firstID, secondID), `,"update_time":100`, ""), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			details := map[string]string{
				firstID:  fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID),
				secondID: fmt.Sprintf(`{"id":%q,"mapping":{}}`, secondID),
			}
			client, _, _ := mockArchiveRound(t, archiveTestList(firstID, secondID), "", details, map[string]int{secondID: http.StatusForbidden})
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err == nil {
				t.Fatal("expected interrupted sync")
			}
			progress := testArchiveState(t, dir)
			if progress.PendingRound == "" || len(progress.Conversations) != 1 {
				t.Fatal("missing persisted progress")
			}
			client, seen, _ := mockArchiveRound(t, tc.update, "", details, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			if seen(firstID) != tc.wantFirst || seen(secondID) != 1 ||
				seen("active") != 1 || seen("archived") != 1 {
				t.Fatalf("unexpected replay detail/list request counts %d/%d, %d/%d", seen(firstID), seen(secondID), seen("active"), seen("archived"))
			}
			if testArchiveState(t, dir).PendingRound != "" {
				t.Fatal("successful resume did not complete the round")
			}
			client, seen, _ = mockArchiveRound(t, tc.update, "", details, nil)
			if err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{}); err != nil {
				t.Fatal(err)
			}
			if seen(firstID) != 1 || seen(secondID) != 1 {
				t.Fatal("new round reused old details instead of detecting changes")
			}
		})
	}
}

func TestArchiveTombstonesRequireTwoCompletedRounds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	body := fmt.Sprintf(`{"id":%q,"mapping":{}}`, firstID)
	details := map[string]string{firstID: body}
	check := func(active, archived, endpoint string, code int, wantErr bool, state string, count int) {
		t.Helper()
		codeByPath := map[string]int{endpoint: code}
		client, _, _ := mockArchiveRound(t, active, archived, details, codeByPath)
		err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{})
		if (err != nil) != wantErr {
			t.Fatalf("unexpected error %v", err)
		}
		row := testArchiveState(t, dir).Conversations[0]
		if row.State != state || row.MissingCount != count || len(row.Versions) != 1 {
			t.Fatalf("unexpected availability: %+v", row)
		}
	}
	list := archiveTestList(firstID)
	check(list, "", "", 0, false, "present", 0)
	check("", list, "", 0, false, "present", 0)
	check("", "", "archived", http.StatusForbidden, true, "present", 0)
	check("", "", "", 0, false, "present", 0)
	check("", "", firstID, http.StatusNotFound, false, "missing", 1)
	check(list, "", firstID, http.StatusNotFound, true, "missing", 1)
	check("", "", firstID, http.StatusServiceUnavailable, true, "missing", 1)
	check("", "", "archived", http.StatusForbidden, true, "missing", 1)
	check("", "", firstID, http.StatusGone, false, "tombstone", 2)
	if got := readTestArchiveObject(t, dir, archiveDigest([]byte(body))); got != body {
		t.Fatal("tombstone lost the original version")
	}
	check(list, "", "", 0, false, "present", 0)
}

func archiveTestList(ids ...string) string {
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = fmt.Sprintf(`{"id":%q,"update_time":100}`, id)
	}
	return `{"items":[` + strings.Join(rows, ",") + ` ]}`
}

func mockArchiveRound(t *testing.T, active, archived string, details map[string]string, responses map[string]int) (*chatClient, func(string) int, map[string]int) {
	t.Helper()
	var mu sync.Mutex
	requests := make(map[string]int)
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var key, payload string
		if r.URL.Path == "/backend-api/conversations" {
			if r.URL.Query().Get("offset") != "0" {
				t.Error("sync did not list from offset zero")
			}
			key, payload = "active", active
			if r.URL.Query().Get("is_archived") == "true" {
				key, payload = "archived", archived
			}
			if payload == "" {
				payload = `{"items":[]}`
			}
		} else {
			key = strings.TrimPrefix(r.URL.Path, "/backend-api/conversation/")
			payload = details[key]
		}
		mu.Lock()
		requests[key]++
		mu.Unlock()
		if code := responses[key]; code != 0 {
			if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "120")
			}
			w.WriteHeader(code)
			return
		}
		if payload == "" {
			t.Error("unexpected detail request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, payload)
	})
	client.auth.userID = "local-test-user"
	return client, func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return requests[key]
	}, requests
}

func testArchiveState(t *testing.T, dir string) archiveStatus {
	t.Helper()
	store := mustOpenTestArchive(t, dir, "", "")
	defer store.Close()
	return store.status()
}

func readTestArchiveObject(t *testing.T, dir, sha string) string {
	t.Helper()
	store := mustOpenTestArchive(t, dir, "", "")
	defer store.Close()
	body, err := os.ReadFile(store.objectPath(sha))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
