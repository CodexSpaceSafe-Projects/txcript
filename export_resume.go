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

	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 64<<10), maxResponseBytes+2)
	// Keep the newline so a torn final write can be distinguished from corruption
	// in a record that had already been terminated.
	scanner.Split(splitResumeLine)
	count := 0
	lineNumber := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		lineNumber++
		line := scanner.Bytes()
		terminated := line[len(line)-1] == '\n'
		record := bytes.TrimSuffix(line, []byte{'\n'})
		if len(record) > maxResponseBytes {
			return count, fmt.Errorf("resume file line %d exceeds 128 MiB", lineNumber)
		}
		if len(bytes.TrimSpace(record)) == 0 {
			continue
		}
		id, err := parseConversationDetail(record)
		if err != nil {
			if !terminated && (!utf8.Valid(record) || !json.Valid(record)) {
				break
			}
			return count, fmt.Errorf("resume file line %d is not a valid ChatGPT conversation", lineNumber)
		}
		if !pending[id] {
			continue
		}
		if !terminated {
			line = append(line, '\n')
		}
		n, err := stdout.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return count, fmt.Errorf("could not write resume file line %d: %w", lineNumber, err)
		}
		delete(pending, id)
		count++
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return count, fmt.Errorf("resume file line %d exceeds 128 MiB", lineNumber+1)
	}
	if scanner.Err() != nil {
		return count, fmt.Errorf("could not read resume file line %d", lineNumber+1)
	}
	return count, ctx.Err()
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
