package main

import (
	"errors"
	"fmt"
	"io"
)

const usage = `Usage:
  txcript list                              List conversations as JSON
  txcript view <UUID>                       Read one conversation as JSON
  txcript export [--resume-from FILE]       Export conversations as JSON Lines
  txcript archive sync [OPTIONS] DIR        Synchronize a local conversation archive
  txcript archive import DIR FILE           Import JSON Lines into an offline archive
  txcript archive status DIR                Print local archive status as JSON
  txcript --version                         Print the installed version
  txcript help [COMMAND [SUBCOMMAND]]        Show command help

Live reads use the local Codex CLI login for a ChatGPT account.
Archive import, archive status, and help run without a login.

Examples:
  txcript list
  txcript export > conversations.jsonl
  txcript help archive sync
`

const listHelp = `Usage:
  txcript list [--from chatgpt]

List active and archived ChatGPT conversations. Writes one JSON array of
conversation summaries to stdout. Use an ID from the list with txcript view.
`

const viewHelp = `Usage:
  txcript view <UUID> [--from chatgpt]

Read one complete conversation by UUID. Writes the full detail JSON to
stdout, including the message tree, branches, and metadata.
`

const exportHelp = `Usage:
  txcript export [--resume-from FILE]

Write one complete conversation per line as UTF-8 JSON Lines on stdout.

Options:
  --resume-from FILE  Reuse complete records in a previous export whose
                      UUIDs still appear in the current list. Reused records
                      keep their earlier contents.

Examples:
  txcript export > conversations.jsonl
  txcript export --resume-from conversations.jsonl > resumed.jsonl

Write resumed output to a separate file. A nonzero exit status reports an
incomplete export. Any complete lines already written can be reused.
`

const archiveHelp = `Usage:
  txcript archive sync [OPTIONS] DIR   Synchronize live conversation versions
  txcript archive import DIR FILE      Import JSON Lines into an offline archive
  txcript archive status DIR           Show versions and availability as JSON
  txcript archive help [SUBCOMMAND]    Show help for an archive command

Use separate directories for live and offline archives.
`

const archiveSyncHelp = `Usage:
  txcript archive sync [OPTIONS] DIR

Synchronize a local archive of ChatGPT conversations for the Codex login.
Each new round lists active and archived conversations. A full round reads
all listed details to check for changes. Interrupted rounds keep their mode
and resume from saved progress when run again against the same directory.

Options:
  --incremental                Reuse unchanged summaries between rounds
  --max-requests N             Cap HTTP attempts per run, including pagination,
                               details, and retries (default %[1]d, 0 for unlimited)
  --request-interval DURATION  Minimum interval between attempts within a run
                               (default %[2]s, 0 for no additional wait)

Examples:
  txcript archive sync DIR
  txcript archive sync --incremental --max-requests 60 --request-interval 5s DIR

Run periodic full rounds to check for edits that summaries may miss.
A reached budget leaves progress for the next invocation. HTTP 429 stops
the run and saves a cooldown for this directory. Check archive status
for the cooldown deadline before retrying.
`

const archiveImportHelp = `Usage:
  txcript archive import DIR FILE

Import a UTF-8 JSON Lines file from txcript export into a separate offline
archive. Repeated imports reuse existing versions. Valid records written
before a malformed line remain available, so a corrected file can be
imported again.

Example:
  txcript archive import offline-archive conversations.jsonl
`

const archiveStatusHelp = `Usage:
  txcript archive status DIR

Write a JSON summary of a live or offline archive to stdout. It includes
conversation states, version hashes, any unfinished round, and a saved
cooldown deadline when available.

Example:
  txcript archive status chat-archive
`

func isHelpFlag(arg string) bool {
	return arg == "--help" || arg == "-h"
}

func requestsHelp(args []string) bool {
	for _, arg := range args {
		if isHelpFlag(arg) {
			return true
		}
	}
	return false
}

func writeHelp(stdout io.Writer, topics ...string) error {
	if len(topics) > 0 && isHelpFlag(topics[len(topics)-1]) {
		topics = topics[:len(topics)-1]
	}

	var message string
	switch len(topics) {
	case 0:
		message = usage
	case 1:
		switch topics[0] {
		case "list":
			message = listHelp
		case "view":
			message = viewHelp
		case "export":
			message = exportHelp
		case "archive":
			message = archiveHelp
		}
	case 2:
		if topics[0] == "archive" {
			switch topics[1] {
			case "sync":
				message = fmt.Sprintf(archiveSyncHelp, defaultArchiveMaxRequests, defaultArchiveRequestInterval)
			case "import":
				message = archiveImportHelp
			case "status":
				message = archiveStatusHelp
			}
		}
	}
	if message == "" {
		return errors.New("unknown help topic. Run txcript --help")
	}
	_, err := io.WriteString(stdout, message)
	return err
}
