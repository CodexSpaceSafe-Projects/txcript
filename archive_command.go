package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultArchiveMaxRequests     = 100
	defaultArchiveRequestInterval = 2 * time.Second
)

func runArchive(ctx context.Context, args []string, stdout io.Writer, open func() (*chatClient, error)) error {
	if len(args) == 0 || isHelpFlag(args[0]) {
		return writeHelp(stdout, "archive")
	}
	if args[0] == "help" {
		return writeHelp(stdout, append([]string{"archive"}, args[1:]...)...)
	}
	if requestsHelp(args[1:]) {
		return writeHelp(stdout, "archive", args[0])
	}
	if args[0] == "sync" {
		var opts archiveSyncOptions
		flags := flag.NewFlagSet("archive sync", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		flags.BoolVar(&opts.incremental, "incremental", false, "reuse unchanged summaries")
		flags.IntVar(&opts.maxRequests, "max-requests", defaultArchiveMaxRequests, "maximum HTTP attempts per run (0 for no limit)")
		flags.DurationVar(&opts.interval, "request-interval", defaultArchiveRequestInterval, "minimum interval between HTTP attempts")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 1 || flags.Arg(0) == "" || strings.HasPrefix(flags.Arg(0), "-") {
			return errors.New("usage: txcript archive sync [--incremental] [--max-requests N] [--request-interval DURATION] DIR")
		}
		if opts.maxRequests < 0 || opts.interval < 0 {
			return errors.New("archive request budget and interval must be nonnegative")
		}
		client, err := open()
		if err != nil {
			return err
		}
		return syncArchiveWithOptions(ctx, client, flags.Arg(0), opts)
	}

	validPaths := true
	for _, arg := range args[1:] {
		if arg == "" || strings.HasPrefix(arg, "-") {
			validPaths = false
			break
		}
	}
	if len(args) >= 2 && validPaths {
		switch args[0] {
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
	return errors.New("usage: txcript archive sync [OPTIONS] DIR | import DIR FILE | status DIR")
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
