package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"
)

var errTornDetailLine = errors.New("is an incomplete final JSON record")

func reuseExport(ctx context.Context, path string, stdout io.Writer, pending map[string]bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	sourceInfo, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, errors.New("resume file was not found. Check the path passed to --resume-from")
	}
	if err != nil {
		return 0, errors.New("could not access the resume file. Check its permissions")
	}
	if !sourceInfo.Mode().IsRegular() {
		return 0, errors.New("--resume-from requires a regular JSON Lines file")
	}
	if outputFile, ok := stdout.(*os.File); ok {
		if outputInfo, err := outputFile.Stat(); err == nil && os.SameFile(sourceInfo, outputInfo) {
			return 0, errors.New("resume input and output refer to the same file. Redirect to a different file")
		}
	}
	source, err := os.Open(path)
	if err != nil {
		return 0, errors.New("could not open the resume file. Check its path and permissions")
	}
	defer source.Close()

	count := 0
	err = scanDetails(ctx, source, func(lineNumber int, id string, line []byte) error {
		if !pending[id] {
			return nil
		}
		if line[len(line)-1] != '\n' {
			line = append(line, '\n')
		}
		n, err := stdout.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return fmt.Errorf("could not write resume file line %d: %w", lineNumber, err)
		}
		delete(pending, id)
		count++
		return nil
	})
	if errors.Is(err, errTornDetailLine) {
		return count, ctx.Err()
	}
	return count, err
}

func scanDetails(ctx context.Context, r io.Reader, consume func(lineNumber int, id string, rawLine []byte) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxResponseBytes+2)
	// Keep the newline so a torn final write can be distinguished from corruption
	// in a record that had already been terminated.
	scanner.Split(splitResumeLine)
	lineNumber := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		lineNumber++
		line := scanner.Bytes()
		terminated := line[len(line)-1] == '\n'
		record := detailLineBody(line)
		if len(record) > maxResponseBytes {
			return fmt.Errorf("JSONL line %d exceeds 128 MiB", lineNumber)
		}
		if len(bytes.TrimSpace(record)) == 0 {
			continue
		}
		id, err := parseConversationDetail(record)
		if err != nil {
			if !terminated && (!utf8.Valid(record) || !json.Valid(record)) {
				return fmt.Errorf("JSONL line %d %w", lineNumber, errTornDetailLine)
			}
			return fmt.Errorf("JSONL line %d is not a valid ChatGPT conversation", lineNumber)
		}
		if err := consume(lineNumber, id, line); err != nil {
			return err
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("JSONL line %d exceeds 128 MiB", lineNumber+1)
	}
	if scanner.Err() != nil {
		return fmt.Errorf("could not read JSONL line %d", lineNumber+1)
	}
	return ctx.Err()
}

func detailLineBody(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\n' {
		return bytes.TrimSuffix(line[:len(line)-1], []byte{'\r'})
	}
	return line
}

func splitResumeLine(data []byte, atEOF bool) (int, []byte, error) {
	if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
		return newline + 1, data[:newline+1], nil
	}
	if atEOF && len(data) != 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
