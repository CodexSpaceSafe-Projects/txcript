package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
)

func syncArchive(ctx context.Context, client *chatClient, dir string) (err error) {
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

	rows, err := client.list(ctx)
	if err != nil {
		return err
	}
	if store.pendingRound == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return fmt.Errorf("generate archive round ID: %w", err)
		}
		if err := store.appendEvent(archiveEvent{Type: "begin", Round: hex.EncodeToString(id[:])}); err != nil {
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
		if hint != "" && store.resumeHints[summary.id] == hint {
			continue
		}
		detail, err := client.view(ctx, summary.id)
		if err != nil {
			return fmt.Errorf("archive conversation %s: %w", summary.id, err)
		}
		if err := store.addVersion("capture", summary.id, hint, detail); err != nil {
			return err
		}
	}

	missing := make([]archiveMissing, 0)
	for _, row := range store.status().Conversations {
		if listed[row.ID] || row.State == "tombstone" {
			continue
		}
		detail, err := client.view(ctx, row.ID)
		if err == nil {
			if err := store.addVersion("capture", row.ID, "", detail); err != nil {
				return err
			}
			continue
		}
		var failure *chatHTTPError
		if !errors.As(err, &failure) || (failure.status != http.StatusNotFound && failure.status != http.StatusGone) {
			return fmt.Errorf("recheck absent conversation %s: %w", row.ID, err)
		}
		missing = append(missing, archiveMissing{ID: row.ID, Status: failure.status})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.appendEvent(archiveEvent{Type: "complete", Round: store.pendingRound, Missing: missing})
}
