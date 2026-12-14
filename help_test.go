package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runHelpFixture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	err := run(context.Background(), args, &stdout, func() (*chatClient, error) {
		t.Fatalf("help request %v tried to open Codex credentials", args)
		return nil, nil
	})
	return stdout.String(), err
}

func TestGlobalHelpAliases(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"--help"}, {"-h"}} {
		output, err := runHelpFixture(t, args...)
		if err != nil {
			t.Fatalf("global help %v failed: %v", args, err)
		}
		for _, fragment := range []string{"list", "view", "export", "archive", "--version"} {
			if !strings.Contains(output, fragment) {
				t.Errorf("global help %v omitted %q from stdout: %s", args, fragment, output)
			}
		}
	}
}

func TestCommandHelpAliasesAreFocused(t *testing.T) {
	for _, tc := range []struct {
		topic    []string
		required []string
	}{
		{[]string{"list"}, []string{"txcript list"}},
		{[]string{"view"}, []string{"txcript view", "UUID"}},
		{[]string{"export"}, []string{"txcript export", "--resume-from"}},
		{[]string{"archive"}, []string{"sync", "import", "status"}},
		{[]string{"archive", "sync"}, []string{"txcript archive sync [OPTIONS] DIR", "txcript archive sync DIR", "--incremental", "--max-requests", "--request-interval", "100", "2s"}},
		{[]string{"archive", "import"}, []string{"txcript archive import DIR FILE"}},
		{[]string{"archive", "status"}, []string{"txcript archive status DIR"}},
	} {
		t.Run(strings.Join(tc.topic, " "), func(t *testing.T) {
			help := append([]string{"help"}, tc.topic...)
			standard, err := runHelpFixture(t, help...)
			if err != nil {
				t.Fatalf("help %v failed: %v", help, err)
			}
			if strings.Contains(standard, "txcript --version") {
				t.Fatalf("command help %v returned global usage", help)
			}
			for _, fragment := range tc.required {
				if !strings.Contains(standard, fragment) {
					t.Errorf("command help %v omitted %q from stdout: %s", help, fragment, standard)
				}
			}
			var aliases [][]string
			for _, flag := range []string{"--help", "-h"} {
				aliases = append(aliases, append(append([]string(nil), tc.topic...), flag))
			}
			if tc.topic[0] == "archive" {
				aliases = append(aliases, append([]string{"archive", "help"}, tc.topic[1:]...))
			}
			for _, args := range aliases {
				output, err := runHelpFixture(t, args...)
				if err != nil {
					t.Fatalf("help %v failed: %v", args, err)
				}
				if output != standard {
					t.Errorf("help alias %v differs from %v: %s", args, help, output)
				}
			}
		})
	}
}

func TestHelpSkipsOperandValidationAndFileAccess(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "absent-archive")
	file := filepath.Join(root, "absent-export.jsonl")
	for _, tc := range []struct {
		command, operands []string
	}{
		{[]string{"view"}, []string{"invalid-uuid"}},
		{[]string{"export"}, []string{"--resume-from", file}},
		{[]string{"archive", "sync"}, []string{"--max-requests", "2", dir}},
		{[]string{"archive", "import"}, []string{dir, file}},
		{[]string{"archive", "status"}, []string{dir}},
	} {
		standard, err := runHelpFixture(t, append(append([]string(nil), tc.command...), "--help")...)
		if err != nil || standard == "" {
			t.Fatalf("bare command help for %v failed: %v", tc.command, err)
		}
		before := append(append([]string(nil), tc.command...), "--help")
		after := append(append([]string(nil), tc.command...), tc.operands...)
		for _, args := range [][]string{append(before, tc.operands...), append(after, "-h")} {
			output, err := runHelpFixture(t, args...)
			if err != nil || output != standard {
				t.Errorf("help did not bypass operands in %v: %v, %q", args, err, output)
			}
		}
	}
	for _, path := range []string{dir, file} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("help wrote to an operand path: %s (%v)", path, err)
		}
	}
}

func TestUnknownHelpTopicsAreErrors(t *testing.T) {
	for _, args := range [][]string{
		{"help", "unknown"},
		{"help", "archive", "unknown"},
		{"help", "archive", "sync", "extra"},
		{"help", "view", "extra"},
		{"archive", "help", "unknown"},
		{"archive", "help", "status", "extra"},
		{"unknown", "--help"},
		{"archive", "unknown", "-h"},
	} {
		if _, err := runHelpFixture(t, args...); err == nil {
			t.Errorf("unknown help topic %v did not return an error", args)
		}
	}
}
