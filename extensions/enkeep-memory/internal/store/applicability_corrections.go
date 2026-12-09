package store

// applicability-corrections.jsonl is the append-only log of the two
// applicability correction kinds ("not applicable here", "applies here too")
// and their revokes; applicability-pairs.jsonl is the append-only record of
// side-by-side pairs. Both are separate from corrections.jsonl: this file never
// opens the fact correction log, so its bytes and every reader of it stay as
// they are. The event format and validation of the correction log live in
// internal/settle; this file owns durable I/O, locking, deduplication by id,
// and the small pair record.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// EntryLookup returns the single canonical hot+cold entry lookup for st,
// shared across exits, retirement, slot settlement, overview promotion, and
// offline audits so live member expansion always sees the same entries.
func EntryLookup(st *State) func(string) *entry.Entry {
	if st == nil {
		return nil
	}
	return func(id string) *entry.Entry {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil
		}
		if e := st.Entries[id]; e != nil {
			return e
		}
		return st.ColdEntryByID(id)
	}
}

// ApplicabilityCorrectionsFile is the applicability correction log inside the
// state directory.
const ApplicabilityCorrectionsFile = "applicability-corrections.jsonl"

// ApplicabilityPairsFile is the side-by-side pair record inside the state
// directory.
const ApplicabilityPairsFile = "applicability-pairs.jsonl"

// ApplicabilityCorrectionsPath returns the applicability correction log path.
func ApplicabilityCorrectionsPath(dir string) string {
	return filepath.Join(dir, ApplicabilityCorrectionsFile)
}

// ApplicabilityPairsPath returns the pair record path.
func ApplicabilityPairsPath(dir string) string {
	return filepath.Join(dir, ApplicabilityPairsFile)
}

// AppendApplicabilityCorrections validates every event first (nothing is
// written when any event is invalid), drops events whose id is already in the
// batch or in the file, and appends the rest under one lock. A reading revoke
// of a user line (in the file or earlier in the batch) refuses the whole
// batch. The file is created 0600 and an existing file is tightened to 0600.
// It returns the ids written and the ids skipped as already present, in input
// order.
func AppendApplicabilityCorrections(dir string, evs []settle.ApplicabilityLogEvent) (written, skipped []string, err error) {
	written, skipped = []string{}, []string{}
	if len(evs) == 0 {
		return written, skipped, nil
	}
	for i, ev := range evs {
		if reason := settle.ValidateApplicabilityLogAppend(ev); reason != "" {
			return written, skipped, fmt.Errorf("store: applicability correction %d invalid: %s", i, reason)
		}
	}
	batch := make([]jsonlLine, len(evs))
	for i, ev := range evs {
		var buf bytes.Buffer
		if err := settle.EncodeApplicabilityLogEvent(&buf, ev); err != nil {
			return written, skipped, err
		}
		batch[i] = jsonlLine{id: ev.ID, by: ev.By, line: buf.Bytes()}
		if ev.Type == settle.ApplicabilityRevoke {
			batch[i].revokes = ev.Revokes
		}
	}
	return appendJSONLDedup(dir, ApplicabilityCorrectionsFile, batch, applicabilityCorrectionIndex)
}

// LoadApplicabilityCorrections reads the log in append order. A missing file
// returns empty slices without error; unreadable lines are skipped and
// reported.
func LoadApplicabilityCorrections(dir string) ([]settle.ApplicabilityLogEvent, []settle.ApplicabilityLogIssue, error) {
	f, err := os.Open(ApplicabilityCorrectionsPath(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []settle.ApplicabilityLogEvent{}, []settle.ApplicabilityLogIssue{}, nil
		}
		return nil, nil, fmt.Errorf("store: open %s: %w", ApplicabilityCorrectionsFile, err)
	}
	defer f.Close()
	events, issues := settle.DecodeApplicabilityLog(f)
	return events, issues, nil
}

// LoadApplicabilityCorrectionsStrict reads the correction log fail-closed: a
// missing file or a clean complete read to EOF returns (events, nil, true, nil);
// any open/read error or any malformed, truncated, or stopped line returns
// (nil, issues, false, err) and never exposes a partial prefix of the log.
func LoadApplicabilityCorrectionsStrict(dir string) ([]settle.ApplicabilityLogEvent, []settle.ApplicabilityLogIssue, bool, error) {
	events, issues, err := LoadApplicabilityCorrections(dir)
	if err != nil {
		return nil, []settle.ApplicabilityLogIssue{{Line: 0, Reason: err.Error(), Stopped: true}}, false, err
	}
	if len(issues) > 0 {
		return nil, issues, false, nil
	}
	return events, nil, true, nil
}

// FormatApplicabilityLogIssues returns sanitized issue counts and a short first
// reason suitable for status lines and reports (never carrying entry text).
func FormatApplicabilityLogIssues(issues []settle.ApplicabilityLogIssue, err error) (count int, stopped bool, reason string) {
	count = len(issues)
	for _, is := range issues {
		if is.Stopped {
			stopped = true
		}
		if reason == "" {
			if is.Line > 0 {
				reason = fmt.Sprintf("line %d: %s", is.Line, strings.TrimSpace(is.Reason))
			} else {
				reason = strings.TrimSpace(is.Reason)
			}
		}
	}
	if err != nil {
		stopped = true
		if count == 0 {
			count = 1
		}
		if reason == "" {
			reason = err.Error()
		}
	}
	return count, stopped, reason
}

// applicabilityCorrectionIndex maps every readable line's id to its grade. A
// read that stopped early is an error: the ids after it are unknown, so
// neither deduplication nor the grade check could be trusted.
func applicabilityCorrectionIndex(r io.Reader) (map[string]settle.ApplicabilityLogBy, error) {
	events, issues := settle.DecodeApplicabilityLog(r)
	if err := stoppedRead(issues); err != nil {
		return nil, err
	}
	idx := make(map[string]settle.ApplicabilityLogBy, len(events))
	for _, ev := range events {
		if _, ok := idx[strings.TrimSpace(ev.ID)]; !ok {
			idx[strings.TrimSpace(ev.ID)] = ev.By
		}
	}
	return idx, nil
}

func stoppedRead(issues []settle.ApplicabilityLogIssue) error {
	for _, is := range issues {
		if is.Stopped {
			return fmt.Errorf("line %d: %s", is.Line, is.Reason)
		}
	}
	return nil
}

// Pair record types.
const (
	ApplicabilityPairType       = "pair"
	ApplicabilityPairRevokeType = "revoke_pair"
	// ApplicabilityPairIDPrefix prefixes every content-derived pair id.
	ApplicabilityPairIDPrefix = "ap-"
)

// ApplicabilityPairEvent is one append-only line of applicability-pairs.jsonl:
// two same-text groups that are shown side by side, or the revoke of such a
// pair. A pair references the two groups only; neither entry nor its evidence
// is touched. A and B are kept in sorted order so the id does not depend on
// input order.
type ApplicabilityPairEvent struct {
	V       int                       `json:"v"`
	ID      string                    `json:"id"`
	At      string                    `json:"at"`
	Type    string                    `json:"type"`
	A       string                    `json:"a,omitempty"`
	B       string                    `json:"b,omitempty"`
	Revokes string                    `json:"revokes,omitempty"`
	By      settle.ApplicabilityLogBy `json:"by"`
	Basis   settle.ApplicabilityBasis `json:"basis"`
	Reason  string                    `json:"reason,omitempty"`
}

// ApplicabilityPairEventID derives the content id from every field except id
// and at.
func ApplicabilityPairEventID(ev ApplicabilityPairEvent) string {
	ev.ID = ""
	ev.At = ""
	if ev.V == 0 {
		ev.V = settle.ApplicabilityLogVersion
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return ApplicabilityPairIDPrefix + hex.EncodeToString(sum[:16])
}

// FinalizeApplicabilityPairEvent trims every string, sorts the pair, fills
// the version and the content id.
func FinalizeApplicabilityPairEvent(ev ApplicabilityPairEvent) ApplicabilityPairEvent {
	if ev.V == 0 {
		ev.V = settle.ApplicabilityLogVersion
	}
	ev.At = strings.TrimSpace(ev.At)
	ev.Type = strings.TrimSpace(ev.Type)
	ev.A, ev.B = strings.TrimSpace(ev.A), strings.TrimSpace(ev.B)
	if ev.B < ev.A {
		ev.A, ev.B = ev.B, ev.A
	}
	ev.Revokes = strings.TrimSpace(ev.Revokes)
	ev.Reason = strings.TrimSpace(ev.Reason)
	ev.Basis.Kind = strings.TrimSpace(ev.Basis.Kind)
	ev.Basis.Source = strings.TrimSpace(ev.Basis.Source)
	ev.Basis.Ref = strings.TrimSpace(ev.Basis.Ref)
	ev.Basis.Day = strings.TrimSpace(ev.Basis.Day)
	ev.ID = ApplicabilityPairEventID(ev)
	return ev
}

// ValidateApplicabilityPairEvent checks the line format of a pair line. It
// returns a reason, or "" when valid.
func ValidateApplicabilityPairEvent(ev ApplicabilityPairEvent) string {
	switch {
	case ev.V == 0:
		return "missing required field: v"
	case ev.V < 0 || ev.V > settle.ApplicabilityLogVersion:
		return fmt.Sprintf("unsupported version %d", ev.V)
	}
	if ev.ID != strings.TrimSpace(ev.ID) || !strings.HasPrefix(ev.ID, ApplicabilityPairIDPrefix) || len(ev.ID) == len(ApplicabilityPairIDPrefix) {
		return fmt.Sprintf("id must be %q followed by a key", ApplicabilityPairIDPrefix)
	}
	if strings.TrimSpace(ev.At) == "" {
		return "missing required field: at"
	}
	if ev.By != settle.ApplicabilityByUser && ev.By != settle.ApplicabilityByReading {
		return fmt.Sprintf("unknown or unwritable by %q", ev.By)
	}
	if reason := settle.ValidateApplicabilityBasis(ev.By, ev.Basis); reason != "" {
		return reason
	}
	if n := utf8.RuneCountInString(ev.Reason); n > settle.MaxApplicabilityReasonRunes {
		return fmt.Sprintf("reason exceeds %d runes (got %d)", settle.MaxApplicabilityReasonRunes, n)
	}
	switch ev.Type {
	case ApplicabilityPairType:
		if ev.A == "" || ev.B == "" {
			return "a pair names two groups"
		}
		if ev.A == ev.B {
			return "a pair names two different groups"
		}
		if ev.B < ev.A {
			return "a pair keeps its groups in sorted order"
		}
		if ev.Revokes != "" {
			return "only revoke_pair carries revokes"
		}
	case ApplicabilityPairRevokeType:
		if strings.TrimSpace(ev.Revokes) == "" {
			return "revoke_pair requires revokes"
		}
		if ev.A != "" || ev.B != "" {
			return "revoke_pair names no groups"
		}
	default:
		return fmt.Sprintf("unknown type %q", ev.Type)
	}
	return ""
}

// DecodeApplicabilityPairs parses applicability-pairs.jsonl tolerantly: valid
// lines in file order plus one issue per unreadable line.
func DecodeApplicabilityPairs(r io.Reader) ([]ApplicabilityPairEvent, []settle.ApplicabilityLogIssue) {
	events := make([]ApplicabilityPairEvent, 0)
	issues := make([]settle.ApplicabilityLogIssue, 0)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), settle.MaxApplicabilityLogLineBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var ev ApplicabilityPairEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			issues = append(issues, settle.ApplicabilityLogIssue{Line: lineNo, Reason: "invalid JSON: " + err.Error()})
			continue
		}
		if reason := ValidateApplicabilityPairEvent(ev); reason != "" {
			issues = append(issues, settle.ApplicabilityLogIssue{Line: lineNo, Reason: reason})
			continue
		}
		events = append(events, ev)
	}
	if err := scanner.Err(); err != nil {
		issues = append(issues, settle.ApplicabilityLogIssue{Line: lineNo + 1, Reason: "scanner error: " + err.Error(), Stopped: true})
	}
	return events, issues
}

// AppendApplicabilityPairs validates every pair line first, then appends the
// ones whose id is not yet present, like AppendApplicabilityCorrections; a
// reading revoke_pair of a user line refuses the whole batch.
func AppendApplicabilityPairs(dir string, evs []ApplicabilityPairEvent) (written, skipped []string, err error) {
	written, skipped = []string{}, []string{}
	if len(evs) == 0 {
		return written, skipped, nil
	}
	batch := make([]jsonlLine, len(evs))
	for i, ev := range evs {
		if reason := ValidateApplicabilityPairEvent(ev); reason != "" {
			return written, skipped, fmt.Errorf("store: applicability pair %d invalid: %s", i, reason)
		}
		if FinalizeApplicabilityPairEvent(ev) != ev {
			return written, skipped, fmt.Errorf("store: applicability pair %d is not in canonical form or its id does not match its content", i)
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return written, skipped, fmt.Errorf("store: encode applicability pair %d: %w", i, err)
		}
		line := append(b, '\n')
		if len(line) > settle.MaxApplicabilityLogLineBytes {
			return written, skipped, fmt.Errorf("store: applicability pair %d line exceeds %d bytes (got %d)", i, settle.MaxApplicabilityLogLineBytes, len(line))
		}
		batch[i] = jsonlLine{id: ev.ID, by: ev.By, line: line}
		if ev.Type == ApplicabilityPairRevokeType {
			batch[i].revokes = ev.Revokes
		}
	}
	return appendJSONLDedup(dir, ApplicabilityPairsFile, batch, applicabilityPairIndex)
}

// LoadApplicabilityPairs reads the pair record in append order. A missing file
// returns empty slices without error.
func LoadApplicabilityPairs(dir string) ([]ApplicabilityPairEvent, []settle.ApplicabilityLogIssue, error) {
	f, err := os.Open(ApplicabilityPairsPath(dir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ApplicabilityPairEvent{}, []settle.ApplicabilityLogIssue{}, nil
		}
		return nil, nil, fmt.Errorf("store: open %s: %w", ApplicabilityPairsFile, err)
	}
	defer f.Close()
	events, issues := DecodeApplicabilityPairs(f)
	return events, issues, nil
}

// ActiveApplicabilityPairs folds the pair record in file order: pair lines
// minus the ones an effective revoke_pair after them names, deduplicated by
// id, in first-appearance order. Revokes resolve from the end like the
// correction replay, so a revoke of a revoke brings its pair back. A reading
// revoke of a user line has no effect.
func ActiveApplicabilityPairs(evs []ApplicabilityPairEvent) []ApplicabilityPairEvent {
	indices := make(map[string][]int, len(evs))
	byOf := make(map[string]settle.ApplicabilityLogBy, len(evs))
	for i, ev := range evs {
		id := strings.TrimSpace(ev.ID)
		if id == "" {
			continue
		}
		indices[id] = append(indices[id], i)
		if _, ok := byOf[id]; !ok {
			byOf[id] = ev.By
		}
	}
	revoked := map[int]bool{}
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Type != ApplicabilityPairRevokeType || revoked[i] {
			continue
		}
		target := strings.TrimSpace(ev.Revokes)
		if ev.By == settle.ApplicabilityByReading && byOf[target] == settle.ApplicabilityByUser {
			continue
		}
		for _, ti := range indices[target] {
			if ti < i {
				revoked[ti] = true
			}
		}
	}
	seen := map[string]bool{}
	out := make([]ApplicabilityPairEvent, 0)
	for i, ev := range evs {
		id := strings.TrimSpace(ev.ID)
		if ev.Type != ApplicabilityPairType || revoked[i] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, ev)
	}
	return out
}

func applicabilityPairIndex(r io.Reader) (map[string]settle.ApplicabilityLogBy, error) {
	events, issues := DecodeApplicabilityPairs(r)
	if err := stoppedRead(issues); err != nil {
		return nil, err
	}
	idx := make(map[string]settle.ApplicabilityLogBy, len(events))
	for _, ev := range events {
		if _, ok := idx[strings.TrimSpace(ev.ID)]; !ok {
			idx[strings.TrimSpace(ev.ID)] = ev.By
		}
	}
	return idx, nil
}

// jsonlLine is one encoded line of a batch with what the append checks need:
// its id, its grade, and the id it revokes ("" when it is not a revoke).
type jsonlLine struct {
	id      string
	by      settle.ApplicabilityLogBy
	revokes string
	line    []byte
}

// applicabilityAppendWrite writes the batch to the open file; tests replace it
// to simulate a failing write.
var applicabilityAppendWrite = func(f *os.File, b []byte) (int, error) { return f.Write(b) }

// appendJSONLDedup appends the lines whose id is neither earlier in the batch
// nor already in the file. The in-process mutex (keyed by the absolute file
// path) and an advisory flock on the file serialize writers, so concurrent
// appends never lose or interleave lines and the id check sees every earlier
// write. Under the same lock a reading revoke of a user line, in the file or
// earlier in the batch, refuses the whole batch. A file whose last line was
// left without its newline by an interrupted writer gets one before the batch,
// and a failed write is cut back to the size the file had, so a torn line
// never swallows a valid one.
func appendJSONLDedup(dir, name string, batch []jsonlLine, index func(io.Reader) (map[string]settle.ApplicabilityLogBy, error)) (written, skipped []string, err error) {
	written, skipped = []string{}, []string{}
	if strings.TrimSpace(dir) == "" {
		return written, skipped, errors.New("store: state directory is empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return written, skipped, fmt.Errorf("store: resolve state dir %q: %w", dir, err)
	}
	path := filepath.Join(abs, name)
	mu := correctionsLockFor(path)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(abs, 0o700); err != nil {
		return written, skipped, fmt.Errorf("store: create state dir %q: %w", abs, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return written, skipped, fmt.Errorf("store: open %s for append: %w", name, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return written, skipped, fmt.Errorf("store: chmod %s: %w", name, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return written, skipped, fmt.Errorf("store: lock %s: %w", name, err)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return written, skipped, fmt.Errorf("store: stat %s: %w", name, err)
	}
	origSize := info.Size()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return written, skipped, fmt.Errorf("store: rewind %s: %w", name, err)
	}
	present, err := index(f)
	if err != nil {
		return written, skipped, fmt.Errorf("store: read %s: %w", name, err)
	}

	known := make(map[string]settle.ApplicabilityLogBy, len(present)+len(batch))
	for id, by := range present {
		known[id] = by
	}
	for i, ln := range batch {
		if ln.revokes != "" && ln.by == settle.ApplicabilityByReading && known[strings.TrimSpace(ln.revokes)] == settle.ApplicabilityByUser {
			return written, skipped, fmt.Errorf("store: %s line %d: a reading cannot revoke a user line; nothing was written", name, i)
		}
		if _, ok := known[ln.id]; !ok {
			known[ln.id] = ln.by
		}
	}

	var out bytes.Buffer
	seen := make(map[string]bool, len(batch))
	for _, ln := range batch {
		if _, ok := present[ln.id]; ok || seen[ln.id] {
			skipped = append(skipped, ln.id)
			continue
		}
		seen[ln.id] = true
		out.Write(ln.line)
		written = append(written, ln.id)
	}
	if out.Len() == 0 {
		return written, skipped, nil
	}
	payload := out.Bytes()
	if origSize > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, origSize-1); err != nil {
			return []string{}, skipped, fmt.Errorf("store: read the end of %s: %w", name, err)
		}
		if last[0] != '\n' {
			payload = append([]byte{'\n'}, payload...)
		}
	}
	if _, err := applicabilityAppendWrite(f, payload); err != nil {
		if terr := f.Truncate(origSize); terr != nil {
			return []string{}, skipped, fmt.Errorf("store: append %s: %w (cutting back the partial write failed: %v)", name, err, terr)
		}
		return []string{}, skipped, fmt.Errorf("store: append %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		return written, skipped, fmt.Errorf("store: sync %s: %w", name, err)
	}
	return written, skipped, nil
}
