package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resumeFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "partial.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReuseExportCopiesEachMatchingRecordOnce(t *testing.T) {
	const liveID = "11111111-1111-4111-8111-11111111111a"
	const otherLiveID = "22222222-2222-4222-8222-222222222222"
	const missingID = "33333333-3333-4333-8333-333333333333"
	const record = `{"conversation_id":"11111111-1111-4111-8111-11111111111A","mapping":{"a":{}},"extra":{"title":"from file"}}`
	const duplicate = `{"id":"` + liveID + `","mapping":{},"extra":{"title":"duplicate"}}`
	const absent = `{"conversation_id":"44444444-4444-4444-8444-444444444444","mapping":{}}`
	const final = `{"id":"` + otherLiveID + `","mapping":{}}`
	contents := record + "\n" + duplicate + "\n\n" + absent + "\n" + final
	path := resumeFixture(t, contents)
	pending := map[string]bool{liveID: true, otherLiveID: true, missingID: true}
	var out bytes.Buffer
	count, err := reuseExport(context.Background(), path, &out, pending)
	if err != nil || count != 2 || out.String() != record+"\n"+final+"\n" {
		t.Fatalf("unexpected resume result: count %d, output %q, error %v", count, out.String(), err)
	}
	if len(pending) != 1 || !pending[missingID] {
		t.Fatalf("incorrect pending conversations: %v", pending)
	}
	source, err := os.ReadFile(path)
	if err != nil || string(source) != contents {
		t.Fatalf("resume source changed: %v", err)
	}
}

func TestReuseExportHandlesTornWritesAndCorruption(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const valid = `{"id":"` + id + `","mapping":{}}` + "\n"
	const torn = `{"title":"private payload` // Neither a complete string nor a complete object.
	for _, tt := range []struct {
		name    string
		tail    string
		wantErr bool
	}{
		{name: "unwritten newline after torn JSON", tail: torn},
		{name: "corrupt completed line", tail: torn + "\n" + valid, wantErr: true},
		{name: "unexpected schema without newline", tail: `{"title":"private payload"}`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := resumeFixture(t, valid+tt.tail)
			pending := map[string]bool{id: true}
			var out bytes.Buffer
			count, err := reuseExport(context.Background(), path, &out, pending)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "private payload") {
					t.Fatalf("expected a safe error for line 2, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if count != 1 || out.String() != valid || pending[id] {
				t.Fatalf("unexpected resume result: count %d, output %q, pending %v", count, out.String(), pending)
			}
		})
	}
}

type shortResumeWriter struct{}

func (shortResumeWriter) Write(data []byte) (int, error) { return len(data) - 1, nil }

func TestReuseExportPreservesPendingRecordOnOutputFailure(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	path := resumeFixture(t, `{"id":"`+id+`","mapping":{}}`+"\n")
	pending := map[string]bool{id: true}
	count, err := reuseExport(context.Background(), path, shortResumeWriter{}, pending)
	if count != 0 || !errors.Is(err, io.ErrShortWrite) || !pending[id] {
		t.Fatalf("failed write consumed a pending conversation: count %d, pending %v, error %v", count, pending, err)
	}
}

func TestReuseExportRejectsSameInputAndOutput(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const contents = `{"id":"` + id + `","mapping":{}}` + "\n"
	path := resumeFixture(t, contents)
	output, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	count, err := reuseExport(context.Background(), path, output, map[string]bool{id: true})
	if count != 0 || err == nil || !strings.Contains(err.Error(), "same file") {
		t.Fatalf("same-file resume was accepted: count %d, error %v", count, err)
	}
	source, err := os.ReadFile(path)
	if err != nil || string(source) != contents {
		t.Fatalf("resume source changed: %v", err)
	}
}
