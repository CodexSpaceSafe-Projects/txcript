package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func archivePacingDetails(ids ...string) map[string]string {
	details := make(map[string]string, len(ids))
	for _, id := range ids {
		details[id] = fmt.Sprintf(`{"id":%q,"mapping":{}}`, id)
	}
	return details
}

func TestArchiveIncrementalSkipsOnlyUnchangedUsableSummaries(t *testing.T) {
	const thirdID = "33333333-3333-4333-8333-333333333333"
	const firstSummary = `{"id":"` + firstID + `","update_time":100,"title":"unchanged"}`
	const secondSummary = `{"id":"` + secondID + `","title":"no update time"}`
	const oldThirdSummary = `{"id":"` + thirdID + `","update_time":100,"title":"old title"}`
	const newThirdSummary = `{"id":"` + thirdID + `","update_time":100,"title":"new title"}`
	const firstList = `{"items":[` + firstSummary + `,` + secondSummary + `,` + oldThirdSummary + `]}`
	const revisedList = `{"items":[` + firstSummary + `,` + secondSummary + `,` + newThirdSummary + `]}`
	dir := filepath.Join(t.TempDir(), "archive")
	ctx := context.Background()
	details := archivePacingDetails(firstID, secondID, thirdID)
	client, _, _ := mockArchiveRound(t, firstList, "", details, nil)
	incremental := archiveSyncOptions{incremental: true}
	if err := syncArchiveWithOptions(ctx, client, dir, incremental); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{firstID, secondID, thirdID} {
		details[id] = fmt.Sprintf(`{"id":%q,"mapping":{},"unknown":"changed detail"}`, id)
	}
	client, seen, _ := mockArchiveRound(t, revisedList, "", details, nil)
	if err := syncArchiveWithOptions(ctx, client, dir, incremental); err != nil {
		t.Fatal(err)
	}
	if seen("active") != 1 || seen("archived") != 1 || seen(firstID) != 0 || seen(secondID) != 1 || seen(thirdID) != 1 {
		t.Fatalf("incremental sync request counts: active=%d, archived=%d, unchanged=%d, no timestamp=%d, changed summary=%d",
			seen("active"), seen("archived"), seen(firstID), seen(secondID), seen(thirdID))
	}
	state := testArchiveState(t, dir)
	if state.PendingRound != "" || len(state.Conversations) != 3 || len(state.Conversations[0].Versions) != 1 ||
		len(state.Conversations[1].Versions) != 2 || len(state.Conversations[2].Versions) != 2 {
		t.Fatalf("incremental sync did not preserve or capture the expected versions: %+v", state)
	}
	client, seen, _ = mockArchiveRound(t, revisedList, "", details, nil)
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if seen(firstID) != 1 || seen(secondID) != 1 || seen(thirdID) != 1 {
		t.Fatalf("full sync did not recheck all three details: %d/%d/%d", seen(firstID), seen(secondID), seen(thirdID))
	}
	if row := testArchiveState(t, dir).Conversations[0]; len(row.Versions) != 2 || row.CurrentSHA != archiveDigest([]byte(details[firstID])) {
		t.Fatal("full sync did not capture a detail edit behind an unchanged summary")
	}
}

func TestArchiveBudgetResumesUntimestampedCommittedSummaries(t *testing.T) {
	const list = `{"items":[{"id":"` + firstID + `"},{"id":"` + secondID + `"}]}`
	dir := filepath.Join(t.TempDir(), "archive")
	details := archivePacingDetails(firstID, secondID)
	client, seen, _ := mockArchiveRound(t, list, "", details, nil)
	var output bytes.Buffer
	args := []string{"archive", "sync", "--incremental", "--max-requests", "3", "--request-interval", "0s", dir}
	open := func() (*chatClient, error) { return client, nil }
	err := run(context.Background(), args, &output, open)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "request budget") {
		t.Fatalf("first invocation did not report that it reached the request budget: %v", err)
	}
	if seen("active") != 1 || seen("archived") != 1 || seen(firstID) != 1 || seen(secondID) != 0 {
		t.Fatal("first invocation did not stop after its first committed detail")
	}
	pending := testArchiveState(t, dir)
	if pending.PendingRound == "" || len(pending.Conversations) != 1 || pending.Conversations[0].ID != firstID {
		t.Fatalf("the request budget did not leave a resumable checkpoint: %+v", pending)
	}
	client, seen, _ = mockArchiveRound(t, list, "", details, nil)
	if err := run(context.Background(), args, &output, open); err != nil {
		t.Fatal(err)
	}
	if seen("active") != 1 || seen("archived") != 1 || seen(firstID) != 0 || seen(secondID) != 1 {
		t.Fatal("continuing the same round fetched an already committed identical summary")
	}
	completed := testArchiveState(t, dir)
	if completed.PendingRound != "" || len(completed.Conversations) != 2 {
		t.Fatalf("remaining budget did not let the pending round complete: %+v", completed)
	}
}

func TestArchiveBudgetCountsRetries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	client, seen, _ := mockArchiveRound(t, archiveTestList(firstID), "", nil, map[string]int{firstID: http.StatusInternalServerError})
	client.wait = func(context.Context, time.Duration) error { return nil }
	err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{maxRequests: 4})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "request budget") {
		t.Fatalf("budget not enforced on a detail retry: %v", err)
	}
	if seen("active") != 1 || seen("archived") != 1 || seen(firstID) != 2 {
		t.Fatalf("HTTP attempt budget failed to include pagination and both detail attempts: %d/%d/%d", seen("active"), seen("archived"), seen(firstID))
	}
	if state := testArchiveState(t, dir); state.PendingRound == "" || len(state.Conversations) != 0 {
		t.Fatalf("failed retries changed archive progress incorrectly: %+v", state)
	}
}

func TestArchiveBudgetDoesNotCommitPartialAbsenceEvidence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	ctx := context.Background()
	details := archivePacingDetails(firstID, secondID)
	client, _, _ := mockArchiveRound(t, archiveTestList(firstID, secondID), "", details, nil)
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	absent := map[string]int{firstID: http.StatusNotFound, secondID: http.StatusGone}
	client, seen, _ := mockArchiveRound(t, "", "", nil, absent)
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{incremental: true, maxRequests: 3}); err == nil {
		t.Fatal("expected request budget to interrupt the absence rechecks")
	}
	if seen(firstID) != 1 || seen(secondID) != 0 {
		t.Fatal("test did not interrupt between the two absence rechecks")
	}
	state := testArchiveState(t, dir)
	if state.PendingRound == "" || len(state.Conversations) != 2 {
		t.Fatalf("expected intact conversations and a pending round: %+v", state)
	}
	for _, row := range state.Conversations {
		if row.State != "present" || row.MissingCount != 0 {
			t.Fatal("incomplete round committed absence evidence")
		}
	}
	client, seen, _ = mockArchiveRound(t, "", "", nil, absent)
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{incremental: true, maxRequests: 3}); err != nil {
		t.Fatal(err)
	}
	if seen("active") != 1 || seen("archived") != 1 || seen(firstID) != 0 || seen(secondID) != 1 {
		t.Fatal("continuing the round did not reuse the completed recheck for a still absent conversation")
	}
	state = testArchiveState(t, dir)
	if state.PendingRound != "" {
		t.Fatal("complete absence rechecks did not finish the pending round")
	}
	for _, row := range state.Conversations {
		if row.State != "missing" || row.MissingCount != 1 {
			t.Fatal("one completed absence round counted as more than one")
		}
	}
}

func TestArchiveReappearanceInvalidatesPendingAbsence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	ctx := context.Background()
	details := archivePacingDetails(firstID, secondID)
	client, _, _ := mockArchiveRound(t, archiveTestList(firstID, secondID), "", details, nil)
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	client, seen, _ := mockArchiveRound(t, "", "", nil, map[string]int{firstID: http.StatusNotFound})
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{incremental: true, maxRequests: 3}); err == nil || seen(firstID) != 1 {
		t.Fatalf("expected one confirmed absence in an incomplete round: %v", err)
	}
	client, seen, _ = mockArchiveRound(t, archiveTestList(firstID), "", details, map[string]int{secondID: http.StatusGone})
	if err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{incremental: true, maxRequests: 4}); err != nil {
		t.Fatal(err)
	}
	state := testArchiveState(t, dir)
	if seen(firstID) != 1 || state.PendingRound != "" || len(state.Conversations) != 2 ||
		state.Conversations[0].State != "present" || state.Conversations[0].MissingCount != 0 ||
		state.Conversations[1].State != "missing" || state.Conversations[1].MissingCount != 1 {
		t.Fatalf("a resumed round did not invalidate absence for the reappeared conversation: %+v", state)
	}
}

func TestArchivePacingWaitCanBeCanceled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	client, seen, _ := mockArchiveRound(t, archiveTestList(firstID), "", archivePacingDetails(firstID), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	client.wait = func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		cancel()
		return ctx.Err()
	}
	const interval = 2 * time.Second
	err := syncArchiveWithOptions(ctx, client, dir, archiveSyncOptions{interval: interval})
	if !errors.Is(err, context.Canceled) || seen("active") != 1 || seen("archived") != 0 || seen(firstID) != 0 {
		t.Fatalf("canceling request spacing did not stop before the next request: %v, %d/%d/%d", err, seen("active"), seen("archived"), seen(firstID))
	}
	if len(waits) != 1 || waits[0] <= 0 || waits[0] > interval {
		t.Fatalf("unexpected request pacing delays: %v", waits)
	}
}

func TestArchiveSyncCLIBoundsRequestsAndAddsSpacingByDefault(t *testing.T) {
	var requests atomic.Int32
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		sequence := requests.Add(1)
		if r.URL.Path != "/backend-api/conversations" || r.URL.Query().Get("is_archived") != "false" {
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"items":[{"id":"00000000-0000-4000-8000-%012d"}],"total":101,"limit":1}`, sequence)
	})
	client.auth.userID = "local-test-user"
	var waits []time.Duration
	client.wait = func(_ context.Context, duration time.Duration) error {
		waits = append(waits, duration)
		return nil
	}
	dir := filepath.Join(t.TempDir(), "archive")
	err := run(context.Background(), []string{"archive", "sync", dir}, &bytes.Buffer{}, func() (*chatClient, error) {
		return client, nil
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "request budget") || requests.Load() != 100 {
		t.Fatalf("CLI default did not stop after 100 list attempts: %v, %d attempts", err, requests.Load())
	}
	var longest time.Duration
	for _, duration := range waits {
		longest = max(longest, duration)
	}
	if len(waits) == 0 || longest < 1800*time.Millisecond || longest > 2*time.Second {
		t.Fatalf("CLI default did not apply a two-second interval: %d waits, longest %v", len(waits), longest)
	}
}

func TestArchiveRateLimitPersistsCooldownAcrossInvocations(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		wait         time.Duration
	}{
		{"missing Retry-After", "", time.Minute},
		{"explicit Retry-After", "150", 150 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "archive")
			var requests atomic.Int32
			client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(http.StatusTooManyRequests)
			})
			client.auth.userID = "local-test-user"
			client.wait = func(context.Context, time.Duration) error {
				t.Error("archive attempted to wait for an in-process retry after a rate limit")
				return nil
			}
			started := time.Now()
			err := syncArchiveWithOptions(context.Background(), client, dir, archiveSyncOptions{})
			if err == nil || requests.Load() != 1 {
				t.Fatalf("first rate limit should stop after one HTTP attempt, got error %v and %d attempts", err, requests.Load())
			}
			_, output := readCommandArchiveStatus(t, dir)
			var status struct {
				CooldownUntil string `json:"cooldown_until"`
			}
			if err := json.Unmarshal(output, &status); err != nil {
				t.Fatal(err)
			}
			until, err := time.Parse(time.RFC3339Nano, status.CooldownUntil)
			if err != nil || !strings.HasSuffix(status.CooldownUntil, "Z") ||
				until.Before(started.Add(tc.wait-time.Second)) || until.After(time.Now().Add(tc.wait+time.Second)) {
				t.Fatalf("expected a UTC cooldown of %v, got %q (%v)", tc.wait, status.CooldownUntil, err)
			}
			fresh, seen, _ := mockArchiveRound(t, "", "", nil, nil)
			err = syncArchiveWithOptions(context.Background(), fresh, dir, archiveSyncOptions{})
			if err == nil || !strings.Contains(err.Error(), "archive cooldown") || seen("active") != 0 || seen("archived") != 0 {
				t.Fatalf("new invocation did not honor persisted cooldown: %v and %d list attempts", err, seen("active")+seen("archived"))
			}
			other := filepath.Join(t.TempDir(), "independent-archive")
			if err := syncArchiveWithOptions(context.Background(), fresh, other, archiveSyncOptions{}); err != nil || seen("active") != 1 || seen("archived") != 1 {
				t.Fatalf("cooldown escaped its archive directory: %v", err)
			}
		})
	}
}
