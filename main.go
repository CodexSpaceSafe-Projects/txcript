package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	open := func() (*chatClient, error) {
		auth, err := loadCredentials()
		if err != nil {
			return nil, err
		}
		client := newChatClient(auth)
		client.reloadAuth = loadCredentials
		return client, nil
	}
	if err := run(ctx, os.Args[1:], os.Stdout, open); err != nil {
		fmt.Fprintln(os.Stderr, "txcript:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer, open func() (*chatClient, error)) error {
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprintln(stdout, "txcript", version)
		return err
	}
	if len(args) == 0 || isHelpFlag(args[0]) {
		return writeHelp(stdout)
	}
	if args[0] == "help" {
		return writeHelp(stdout, args[1:]...)
	}
	command := args[0]
	if command == "archive" {
		return runArchive(ctx, args[1:], stdout, open)
	}
	if command != "list" && command != "view" && command != "export" {
		return errors.New("unknown command. Run txcript --help")
	}
	if requestsHelp(args[1:]) {
		return writeHelp(stdout, command)
	}
	var positional []string
	var resumeFrom string
	for args = args[1:]; len(args) > 0; args = args[1:] {
		switch args[0] {
		case "--from":
			if len(args) < 2 || args[1] != "chatgpt" || command == "export" {
				return errors.New("only --from chatgpt is supported for list and view")
			}
			args = args[1:]
		case "--from=chatgpt":
			if command == "export" {
				return errors.New("--from chatgpt is only supported for list and view")
			}
		case "--resume-from":
			if command != "export" || resumeFrom != "" || len(args) < 2 || args[1] == "" || strings.HasPrefix(args[1], "-") {
				return errors.New("usage: txcript export [--resume-from FILE]")
			}
			resumeFrom = args[1]
			args = args[1:]
		default:
			if strings.HasPrefix(args[0], "-") {
				return errors.New("unknown option. Run txcript --help")
			}
			positional = append(positional, args[0])
		}
	}
	if command == "view" {
		if len(positional) != 1 || !conversationID.MatchString(positional[0]) {
			return errors.New("usage: txcript view <UUID>")
		}
	} else if len(positional) != 0 {
		return fmt.Errorf("%s takes no positional arguments", command)
	}

	client, err := open()
	if err != nil {
		return err
	}
	if command == "view" {
		detail, err := client.view(ctx, positional[0])
		if err != nil {
			return err
		}
		output := append(detail, '\n')
		n, err := stdout.Write(output)
		if err == nil && n != len(output) {
			err = io.ErrShortWrite
		}
		return err
	}
	rows, err := client.list(ctx)
	if err != nil {
		return err
	}
	if command == "list" {
		summaries := make([]json.RawMessage, len(rows))
		for i, row := range rows {
			summaries[i] = row.raw
		}
		return json.NewEncoder(stdout).Encode(summaries)
	}
	return exportConversations(ctx, stdout, client, rows, resumeFrom)
}

func exportConversations(ctx context.Context, stdout io.Writer, client *chatClient, rows []conversationSummary, resumeFrom string) error {
	written := 0
	var pending map[string]bool
	if resumeFrom != "" {
		pending = make(map[string]bool, len(rows))
		for _, row := range rows {
			pending[row.id] = true
		}
		var err error
		written, err = reuseExport(ctx, resumeFrom, stdout, pending)
		if err != nil {
			return fmt.Errorf("could not reuse the previous export after writing %d records: %w", written, err)
		}
	}

	skipped := 0
	var skippedIDs []string
	for _, row := range rows {
		if pending != nil && !pending[row.id] {
			continue
		}
		detail, err := client.view(ctx, row.id)
		if err != nil {
			if !unavailableConversation(err) {
				return fmt.Errorf("export stopped after writing %d records and skipping %d conversations, while reading %s: %w. Use --resume-from FILE to reuse the saved records", written, skipped, row.id, err)
			}
			skipped++
			if len(skippedIDs) < 5 {
				skippedIDs = append(skippedIDs, row.id)
			}
			continue
		}
		var line bytes.Buffer
		if err := json.Compact(&line, detail); err != nil {
			return errors.New("could not encode ChatGPT conversation as JSON Lines")
		}
		line.WriteByte('\n')
		if _, err := line.WriteTo(stdout); err != nil {
			return fmt.Errorf("export output failed after writing %d complete records: %w", written, err)
		}
		written++
	}
	if skipped > 0 {
		return fmt.Errorf("export wrote %d records and skipped %d unavailable conversations (up to five IDs: %s). Use --resume-from FILE to reuse the saved records",
			written, skipped, strings.Join(skippedIDs, ", "))
	}
	return nil
}

func unavailableConversation(err error) bool {
	var httpErr *chatHTTPError
	return errors.Is(err, errResponseTooLarge) ||
		errors.As(err, &httpErr) && (httpErr.status == http.StatusNotFound || httpErr.status == http.StatusGone)
}
