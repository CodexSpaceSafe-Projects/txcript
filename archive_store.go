package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	archiveJournalName = "journal.jsonl"
	archiveObjectsName = "objects"
	archiveLockName    = ".lock"
	maxArchiveEvent    = 16 << 20
)

type archiveMissing struct {
	ID     string `json:"id"`
	Status int    `json:"status"`
}

type archiveEvent struct {
	Type        string           `json:"type"`
	Schema      int              `json:"schema,omitempty"`
	Kind        string           `json:"kind,omitempty"`
	Scope       string           `json:"scope,omitempty"`
	At          string           `json:"at"`
	Round       string           `json:"round,omitempty"`
	ID          string           `json:"id,omitempty"`
	RawSHA      string           `json:"raw_sha256,omitempty"`
	ContentSHA  string           `json:"content_sha256,omitempty"`
	Hint        string           `json:"summary_hint,omitempty"`
	Incremental bool             `json:"incremental,omitempty"`
	Absent      bool             `json:"absent,omitempty"`
	Status      int              `json:"status,omitempty"`
	Until       string           `json:"until,omitempty"`
	Missing     []archiveMissing `json:"missing,omitempty"`
}

type archiveVersion struct {
	RawSHA     string `json:"raw_sha256"`
	ContentSHA string `json:"content_sha256"`
	Source     string `json:"source"`
}

type archiveConversation struct {
	ID           string           `json:"id"`
	State        string           `json:"state"`
	CurrentSHA   string           `json:"current_sha"`
	MissingCount int              `json:"missing_count"`
	Versions     []archiveVersion `json:"versions"`

	versionBySHA map[string]string
	summaryHint  string
}

type archiveStatus struct {
	PendingRound  string                 `json:"pending_round"`
	CooldownUntil string                 `json:"cooldown_until,omitempty"`
	Conversations []*archiveConversation `json:"conversations"`
}

type archiveJournal interface {
	io.WriteCloser
	Sync() error
}

type archiveObject struct {
	id         string
	contentSHA string
}

type archiveStore struct {
	dir, kind   string
	lock        *os.File
	journal     archiveJournal
	readOnly    bool
	writeFailed bool

	conversations map[string]*archiveConversation
	verified      map[string]archiveObject
	rounds        map[string]bool
	pendingRound  string
	resumeHints   map[string]string
	incremental   bool
	absentChecked map[string]int
	cooldownUntil time.Time
}

// An empty kind opens an existing archive for status, without repairing its journal.
func openArchive(dir, kind, scope string) (_ *archiveStore, err error) {
	if dir == "" {
		return nil, errors.New("archive directory is required")
	}
	dir = filepath.Clean(dir)
	readOnly := kind == ""
	if (kind == "live" && !archiveHex(scope, 64)) ||
		(kind == "offline" && scope != "") ||
		(!readOnly && kind != "live" && kind != "offline") {
		return nil, errors.New("invalid archive kind or account scope")
	}
	if err := archiveDirectory(dir, !readOnly); err != nil {
		return nil, fmt.Errorf("prepare archive directory: %w", err)
	}
	s := &archiveStore{
		dir: dir, readOnly: readOnly,
		conversations: make(map[string]*archiveConversation),
		verified:      make(map[string]archiveObject),
		rounds:        make(map[string]bool),
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	lockFlags := os.O_RDONLY
	journalFlags := os.O_RDONLY
	if !readOnly {
		lockFlags = os.O_RDWR | os.O_CREATE
		journalFlags = os.O_RDWR | os.O_CREATE
	}
	s.lock, err = openArchiveFile(filepath.Join(dir, archiveLockName), lockFlags)
	if err != nil {
		return nil, fmt.Errorf("open archive lock: %w", err)
	}
	if err := lockArchiveFile(s.lock); err != nil {
		return nil, err
	}
	objects := filepath.Join(dir, archiveObjectsName)
	// An existing objects path must be safe before replay touches any child.
	if err := archiveDirectory(objects, false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("check archive objects directory: %w", err)
	}
	file, err := openArchiveFile(filepath.Join(dir, archiveJournalName), journalFlags)
	if err != nil {
		return nil, fmt.Errorf("open archive journal: %w", err)
	}
	s.journal = file
	offset, err := s.readJournal(file, kind, scope)
	if err != nil {
		return nil, err
	}
	if readOnly {
		if offset == 0 {
			return nil, errors.New("archive journal has no complete header")
		}
		return s, nil
	}
	if offset == 0 {
		entries, err := os.ReadDir(objects)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect archive objects directory: %w", err)
		}
		if len(entries) != 0 {
			return nil, errors.New("cannot initialize archive with objects and no valid journal header")
		}
	}
	if err := archiveDirectory(objects, true); err != nil {
		return nil, fmt.Errorf("prepare archive objects directory: %w", err)
	}
	if err := restoreArchiveOffset(file, offset); err != nil {
		return nil, fmt.Errorf("restore archive journal: %w", err)
	}
	if offset == 0 {
		if err := s.writeEvent(archiveEvent{Type: "header", Schema: 1, Kind: kind, Scope: scope}); err != nil {
			return nil, err
		}
		if err := syncArchiveDirectory(dir); err != nil {
			return nil, err
		}
		s.kind = kind
	}
	return s, nil
}

func archiveDirectory(path string, create bool) error {
	if create {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("expected a regular directory, without a symbolic link")
	}
	return archivePrivate(info)
}

func archivePrivate(info os.FileInfo) error {
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return errors.New("archive entries must be private to the current user")
	}
	return nil
}

func openArchiveFile(path string, flags int) (*os.File, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("expected a regular archive file, without a symbolic link")
		}
		if err := archivePrivate(info); err != nil {
			return nil, err
		}
	} else if flags&os.O_CREATE == 0 || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, flags, 0o600)
}

func syncArchiveDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory for archive sync: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync archive directory: %w", err)
	}
	return nil
}

func restoreArchiveOffset(file *os.File, offset int64) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if offset != info.Size() {
		if err := file.Truncate(offset); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
	}
	_, err = file.Seek(offset, io.SeekStart)
	return err
}

func (s *archiveStore) readJournal(file *os.File, kind, scope string) (int64, error) {
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), maxArchiveEvent+2)
	scanner.Split(splitResumeLine)
	var offset int64
	lineNumber := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if line[len(line)-1] != '\n' && len(line) <= maxArchiveEvent {
			break
		}
		lineNumber++
		var event archiveEvent
		if len(line) > maxArchiveEvent || !utf8.Valid(line) || json.Unmarshal(line, &event) != nil {
			return 0, fmt.Errorf("invalid archive journal line %d", lineNumber)
		}
		if lineNumber == 1 {
			if err := s.acceptHeader(event, kind, scope); err != nil {
				return 0, err
			}
		} else {
			if err := s.validateEvent(event); err != nil {
				return 0, fmt.Errorf("invalid archive journal line %d: %w", lineNumber, err)
			}
			s.applyEvent(event)
		}
		offset += int64(len(line))
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read archive journal line %d: %w", lineNumber+1, err)
	}
	return offset, nil
}

func (s *archiveStore) acceptHeader(event archiveEvent, kind, scope string) error {
	if event.Type != "header" || event.Schema != 1 ||
		(event.Kind != "live" && event.Kind != "offline") ||
		(event.Kind == "live" && !archiveHex(event.Scope, 64)) ||
		(event.Kind == "offline" && event.Scope != "") {
		return errors.New("invalid archive journal header or unsupported schema")
	}
	if kind != "" && kind != event.Kind {
		return errors.New("archive kind does not match the command. Use separate live and offline directories")
	}
	if kind == "live" && scope != event.Scope {
		return errors.New("archive belongs to a different ChatGPT user or workspace")
	}
	s.kind = event.Kind
	return nil
}

func (s *archiveStore) appendEvent(event archiveEvent) error {
	if s.readOnly || s.writeFailed {
		return errors.New("archive journal is not writable")
	}
	if err := s.validateEvent(event); err != nil {
		return err
	}
	if err := s.writeEvent(event); err != nil {
		s.writeFailed = true
		return err
	}
	s.applyEvent(event)
	return nil
}

func (s *archiveStore) writeEvent(event archiveEvent) error {
	event.At = time.Now().UTC().Format(time.RFC3339Nano)
	payload, err := json.Marshal(event)
	if err != nil {
		return errors.New("could not encode archive journal event")
	}
	if len(payload)+1 > maxArchiveEvent {
		return errors.New("archive journal event exceeds 16 MiB")
	}
	payload = append(payload, '\n')
	n, err := s.journal.Write(payload)
	if err == nil && n != len(payload) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write archive journal: %w", err)
	}
	if err := s.journal.Sync(); err != nil {
		return fmt.Errorf("sync archive journal: %w", err)
	}
	return nil
}

func (s *archiveStore) validateEvent(event archiveEvent) error {
	if (event.Incremental && event.Type != "begin") || (event.Absent && event.Type != "capture") ||
		(event.Status != 0 && event.Type != "absence") || (event.Until != "" && event.Type != "cooldown") {
		return errors.New("unexpected archive event fields")
	}
	matchingRound := s.kind == "live" && s.pendingRound != "" && event.Round == s.pendingRound
	row := s.conversations[event.ID]
	switch event.Type {
	case "begin":
		if s.kind == "live" && s.pendingRound == "" && archiveHex(event.Round, 32) && !s.rounds[event.Round] {
			return nil
		}
	case "capture", "import":
		if event.Type == "capture" {
			if !matchingRound ||
				(event.Hint != "" && !archiveHex(event.Hint, 64)) {
				break
			}
			if event.Absent && (row == nil || row.State == "tombstone" || s.absentChecked[event.ID] != 0 || event.Hint != "") {
				break
			}
		} else if s.kind != "offline" || event.Round != "" || event.Hint != "" {
			break
		}
		if !archiveUUID(event.ID) || !archiveHex(event.RawSHA, 64) || !archiveHex(event.ContentSHA, 64) {
			break
		}
		if row != nil {
			content, exists := row.versionBySHA[event.RawSHA]
			if exists && (content != event.ContentSHA || event.Type == "import") {
				break
			}
		}
		object, err := s.verifyObject(event.RawSHA)
		if err != nil {
			return err
		}
		if object.id != event.ID || object.contentSHA != event.ContentSHA {
			return errors.New("archive event metadata does not match the original object")
		}
		return nil
	case "absence":
		if !matchingRound || row == nil || row.State == "tombstone" ||
			event.RawSHA != "" || event.ContentSHA != "" || event.Hint != "" || len(event.Missing) != 0 {
			break
		}
		if s.absentChecked[event.ID] == 0 &&
			(event.Status == http.StatusNotFound || event.Status == http.StatusGone) {
			return nil
		}
	case "cooldown":
		if s.kind != "live" || event.Round != "" || event.ID != "" || event.RawSHA != "" ||
			event.ContentSHA != "" || event.Hint != "" || len(event.Missing) != 0 {
			break
		}
		if until, err := time.Parse(time.RFC3339Nano, event.Until); err == nil && !until.IsZero() {
			return nil
		}
	case "complete":
		if !matchingRound {
			break
		}
		last := ""
		for _, missing := range event.Missing {
			row := s.conversations[missing.ID]
			if missing.ID <= last || row == nil || row.State == "tombstone" ||
				(missing.Status != http.StatusNotFound && missing.Status != http.StatusGone) {
				return errors.New("invalid absence evidence in archive round")
			}
			last = missing.ID
		}
		return nil
	}
	return errors.New("unexpected archive event or round")
}

func (s *archiveStore) applyEvent(event archiveEvent) {
	switch event.Type {
	case "begin":
		s.rounds[event.Round] = true
		s.pendingRound = event.Round
		s.resumeHints = make(map[string]string)
		s.incremental = event.Incremental
		s.absentChecked = make(map[string]int)
	case "capture", "import":
		row := s.conversations[event.ID]
		if row == nil {
			row = &archiveConversation{ID: event.ID, versionBySHA: make(map[string]string)}
			s.conversations[event.ID] = row
		}
		row.CurrentSHA, row.State, row.MissingCount = event.RawSHA, "imported", 0
		source := "import"
		if event.Type == "capture" {
			row.State, source = "present", "live"
			row.summaryHint = event.Hint
			s.resumeHints[event.ID] = event.Hint
			if event.Absent {
				s.absentChecked[event.ID] = http.StatusOK
			} else {
				delete(s.absentChecked, event.ID)
			}
		}
		if _, exists := row.versionBySHA[event.RawSHA]; !exists {
			row.versionBySHA[event.RawSHA] = event.ContentSHA
			row.Versions = append(row.Versions, archiveVersion{event.RawSHA, event.ContentSHA, source})
		}
	case "absence":
		s.absentChecked[event.ID] = event.Status
	case "cooldown":
		until, _ := time.Parse(time.RFC3339Nano, event.Until)
		if until.After(s.cooldownUntil) {
			s.cooldownUntil = until
		}
	case "complete":
		for _, missing := range event.Missing {
			row := s.conversations[missing.ID]
			row.MissingCount++
			row.State = "missing"
			if row.MissingCount >= 2 {
				row.State = "tombstone"
			}
		}
		s.pendingRound = ""
		s.resumeHints = nil
		s.incremental = false
		s.absentChecked = nil
	}
}

func (s *archiveStore) addVersion(kind, id, hint string, body []byte) error {
	return s.recordVersion(archiveEvent{Type: kind, Round: s.pendingRound, ID: id, Hint: hint}, body)
}

func (s *archiveStore) addAbsentVersion(id string, body []byte) error {
	return s.recordVersion(archiveEvent{Type: "capture", Round: s.pendingRound, ID: id, Absent: true}, body)
}

func (s *archiveStore) recordVersion(event archiveEvent, body []byte) error {
	rawSHA, contentSHA, err := s.putObject(body)
	if err != nil {
		return err
	}
	if event.Type == "import" {
		row := s.conversations[event.ID]
		if row != nil && row.versionBySHA[rawSHA] != "" {
			return nil
		}
	}
	event.RawSHA, event.ContentSHA = rawSHA, contentSHA
	return s.appendEvent(event)
}

func (s *archiveStore) putObject(body []byte) (rawSHA, contentSHA string, err error) {
	if s.readOnly || s.writeFailed {
		return "", "", errors.New("archive objects are not writable")
	}
	if len(body) > maxResponseBytes {
		return "", "", errors.New("archive object exceeds 128 MiB")
	}
	rawSHA = archiveDigest(body)
	dir := filepath.Join(s.dir, archiveObjectsName)
	_, alreadyVerified := s.verified[rawSHA]
	if object, err := s.verifyObject(rawSHA); err == nil {
		// A recovered orphan may predate a successful directory sync.
		if !alreadyVerified {
			if err := syncArchiveDirectory(dir); err != nil {
				delete(s.verified, rawSHA)
				return "", "", err
			}
		}
		return rawSHA, object.contentSHA, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		return "", "", errors.New("invalid conversation JSON for archive")
	}
	temp, err := os.CreateTemp(dir, ".object-*")
	if err != nil {
		return "", "", fmt.Errorf("stage archive object: %w", err)
	}
	defer os.Remove(temp.Name())
	n, writeErr := temp.Write(body)
	if writeErr == nil && n != len(body) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return "", "", fmt.Errorf("stage archive object: %w", err)
	}
	if err := os.Rename(temp.Name(), s.objectPath(rawSHA)); err != nil {
		return "", "", fmt.Errorf("publish archive object: %w", err)
	}
	if err := syncArchiveDirectory(dir); err != nil {
		return "", "", err
	}
	object, err := s.verifyObject(rawSHA)
	if err != nil {
		return "", "", err
	}
	return rawSHA, object.contentSHA, nil
}

func (s *archiveStore) verifyObject(sha string) (archiveObject, error) {
	if object, ok := s.verified[sha]; ok {
		return object, nil
	}
	file, err := openArchiveFile(s.objectPath(sha), os.O_RDONLY)
	if err != nil {
		return archiveObject{}, fmt.Errorf("open archive object %s: %w", sha, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxResponseBytes+1))
	if err != nil {
		return archiveObject{}, fmt.Errorf("read archive object %s: %w", sha, err)
	}
	if len(body) > maxResponseBytes || archiveDigest(body) != sha {
		return archiveObject{}, fmt.Errorf("invalid content or SHA-256 for archive object %s", sha)
	}
	id, err := parseConversationDetail(body)
	if err != nil {
		return archiveObject{}, fmt.Errorf("invalid conversation in archive object %s: %w", sha, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return archiveObject{}, fmt.Errorf("invalid JSON in archive object %s", sha)
	}
	object := archiveObject{id: id, contentSHA: archiveDigest(compact.Bytes())}
	s.verified[sha] = object
	return object, nil
}

func archiveDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func archiveHex(value string, size int) bool {
	if len(value) != size || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func archiveUUID(id string) bool {
	return conversationID.MatchString(id) && id == strings.ToLower(id)
}

func (s *archiveStore) objectPath(sha string) string {
	return filepath.Join(s.dir, archiveObjectsName, sha+".json")
}

func (s *archiveStore) status() archiveStatus {
	result := archiveStatus{
		PendingRound: s.pendingRound, Conversations: make([]*archiveConversation, 0, len(s.conversations)),
	}
	if !s.cooldownUntil.IsZero() {
		result.CooldownUntil = s.cooldownUntil.UTC().Format(time.RFC3339Nano)
	}
	for _, row := range s.conversations {
		result.Conversations = append(result.Conversations, row)
	}
	sort.Slice(result.Conversations, func(i, j int) bool {
		return result.Conversations[i].ID < result.Conversations[j].ID
	})
	return result
}

func (s *archiveStore) Close() error {
	var journalErr, lockErr error
	if s.journal != nil {
		journalErr = s.journal.Close()
		s.journal = nil
	}
	if s.lock != nil {
		lockErr = s.lock.Close()
		s.lock = nil
	}
	return errors.Join(journalErr, lockErr)
}
