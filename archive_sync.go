package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"
)

type archiveSyncOptions struct {
	incremental bool
	maxRequests int
	interval    time.Duration
}

type archiveRequestPolicy struct {
	store       *archiveStore
	options     archiveSyncOptions
	wait        func(context.Context, time.Duration) error
	requests    int
	lastRequest time.Time
}

func (p *archiveRequestPolicy) beforeRequest(ctx context.Context) error {
	if p.store.cooldownUntil.After(time.Now()) {
		return archiveCooldownError(p.store.cooldownUntil)
	}
	if p.options.maxRequests > 0 && p.requests >= p.options.maxRequests {
		return fmt.Errorf("archive request budget of %d exhausted. Run sync again to continue. Increase --max-requests if the two lists could not finish", p.options.maxRequests)
	}
	if delay := time.Until(p.lastRequest.Add(p.options.interval)); delay > 0 {
		if err := p.wait(ctx, delay); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.lastRequest = time.Now()
	p.requests++
	return nil
}

func (p *archiveRequestPolicy) rateLimited(_ context.Context, seconds uint64) error {
	if seconds == 0 {
		seconds = 60
	}
	// Retry-After can contain any uint64. Saturate before converting to a duration.
	seconds = min(seconds, uint64(math.MaxInt64/int64(time.Second)))
	until := time.Now().UTC().Add(time.Duration(seconds) * time.Second)
	if err := p.store.appendEvent(archiveEvent{Type: "cooldown", Until: until.Format(time.RFC3339Nano)}); err != nil {
		return fmt.Errorf("ChatGPT returned HTTP 429. Could not save the cooldown until %s: %w", until.Format(time.RFC3339Nano), err)
	}
	return archiveCooldownError(until)
}

func archiveCooldownError(until time.Time) error {
	return fmt.Errorf("archive cooldown until %s after ChatGPT returned HTTP 429", until.UTC().Format(time.RFC3339Nano))
}

func syncArchiveWithOptions(ctx context.Context, client *chatClient, dir string, opts archiveSyncOptions) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	scope, err := client.pinArchiveScope()
	if err != nil {
		return err
	}
	store, err := openArchive(dir, "live", scope)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	if store.cooldownUntil.After(time.Now()) {
		return archiveCooldownError(store.cooldownUntil)
	}
	wait := client.wait
	if wait == nil {
		wait = waitForChatRetry
	}
	ctx = context.WithValue(ctx, chatRequestPolicyKey{}, &archiveRequestPolicy{store: store, options: opts, wait: wait})

	rows, err := client.list(ctx)
	if err != nil {
		return err
	}
	if store.pendingRound == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return fmt.Errorf("generate archive round ID: %w", err)
		}
		if err := store.appendEvent(archiveEvent{
			Type: "begin", Round: hex.EncodeToString(id[:]), Incremental: opts.incremental,
		}); err != nil {
			return err
		}
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })
	listed := make(map[string]bool, len(rows))
	for _, summary := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		listed[summary.id] = true
		hint := summary.resumeHint()
		checkpoint := hint
		if checkpoint == "" && opts.maxRequests > 0 {
			// Recover a bounded round even when the server omits its timestamp.
			// This weaker checkpoint is never sufficient for cross-round reuse.
			checkpoint = summary.checkpointHint()
		}
		if store.absentChecked[summary.id] == 0 {
			if checkpoint != "" && store.resumeHints[summary.id] == checkpoint {
				continue
			}
			row := store.conversations[summary.id]
			if store.incremental && hint != "" && row != nil && row.State == "present" && row.summaryHint == hint {
				continue
			}
		}
		detail, err := client.view(ctx, summary.id)
		if err != nil {
			return fmt.Errorf("archive conversation %s: %w", summary.id, err)
		}
		if err := store.addVersion("capture", summary.id, checkpoint, detail); err != nil {
			return err
		}
	}

	missing := make([]archiveMissing, 0)
	for _, row := range store.status().Conversations {
		if listed[row.ID] || row.State == "tombstone" {
			continue
		}
		if status := store.absentChecked[row.ID]; status != 0 {
			if status != http.StatusOK {
				missing = append(missing, archiveMissing{ID: row.ID, Status: status})
			}
			continue
		}
		detail, err := client.view(ctx, row.ID)
		if err == nil {
			if err := store.addAbsentVersion(row.ID, detail); err != nil {
				return err
			}
			continue
		}
		var failure *chatHTTPError
		if !errors.As(err, &failure) || (failure.status != http.StatusNotFound && failure.status != http.StatusGone) {
			return fmt.Errorf("recheck absent conversation %s: %w", row.ID, err)
		}
		if err := store.appendEvent(archiveEvent{Type: "absence", Round: store.pendingRound, ID: row.ID, Status: failure.status}); err != nil {
			return err
		}
		missing = append(missing, archiveMissing{ID: row.ID, Status: failure.status})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.appendEvent(archiveEvent{Type: "complete", Round: store.pendingRound, Missing: missing})
}
