package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func runArchive(ctx context.Context, args []string, stdout io.Writer, open func() (*chatClient, error)) error {
	if len(args) == 0 || args[0] == "help" {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	validPaths := true
	for i, arg := range args {
		if arg == "--help" || arg == "-h" {
			_, err := io.WriteString(stdout, usage)
			return err
		}
		if i > 0 && (arg == "" || strings.HasPrefix(arg, "-")) {
			validPaths = false
		}
	}
	if len(args) >= 2 && validPaths {
		switch args[0] {
		case "sync":
			if len(args) == 2 {
				client, err := open()
				if err != nil {
					return err
				}
				return syncArchive(ctx, client, args[1])
			}
		case "import":
			if len(args) == 3 {
				return importArchive(ctx, args[1], args[2])
			}
		case "status":
			if len(args) == 2 {
				return printArchiveStatus(ctx, args[1], stdout)
			}
		}
	}
	return errors.New("usage: txcript archive sync DIR | import DIR FILE | status DIR")
}

func importArchive(ctx context.Context, dir, path string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("archive import requires a readable regular UTF-8 JSONL file")
	}
	input, err := os.Open(path)
	if err != nil {
		return errors.New("could not open archive import file")
	}
	defer input.Close()
	actual, err := input.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return errors.New("archive import source changed while opening")
	}
	if journal, err := os.Stat(filepath.Join(dir, archiveJournalName)); err == nil && os.SameFile(actual, journal) {
		return errors.New("archive import source is the archive journal")
	}

	store, err := openArchive(dir, "offline", "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return scanDetails(ctx, io.NewSectionReader(input, 0, actual.Size()), func(line int, id string, rawLine []byte) error {
		if err := store.addVersion("import", id, "", detailLineBody(rawLine)); err != nil {
			return fmt.Errorf("archive import line %d: %w", line, err)
		}
		return nil
	})
}

func printArchiveStatus(ctx context.Context, dir string, stdout io.Writer) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	store, err := openArchive(dir, "", "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return json.NewEncoder(stdout).Encode(store.status())
}
