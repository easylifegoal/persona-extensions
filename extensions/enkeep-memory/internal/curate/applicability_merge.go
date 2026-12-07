package curate

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	// ApplicabilityMergeOff keeps every merge, periodic pass, threshold,
	// compact text, and portrait behavior byte-identical to pre-change main.
	ApplicabilityMergeOff = "off"
	// ApplicabilityMergeShadow executes the legacy path as effective while
	// computing the new applicability-preserving path read-only and appending
	// sanitized per-run snapshots to applicability-merge-shadow-curate.jsonl.
	ApplicabilityMergeShadow = "shadow"
	// ApplicabilityMergeOn enables the evidence-based scope/leverage merge,
	// non-mutating periodic evidence/suggestion sidecars, valid-time-only
	// retirement, condition-preserving ledger compacts, and portrait guardrail
	// origin preservation.
	ApplicabilityMergeOn = "on"
	// ApplicabilityMergeEnv overrides Config.ApplicabilityMerge when non-empty.
	ApplicabilityMergeEnv = "ENKEEP_APPLICABILITY_MERGE"

	// Sidecar filenames in the enkeep-memory state directory (0o600 permissions,
	// matching state.json; retained when the switch reverts to off).
	PeriodicEvidenceFile         = "periodic-evidence.jsonl"
	PeriodicSuggestionsFile      = "periodic-suggestions.jsonl"
	ApplicabilityMergeShadowFile = "applicability-merge-shadow-curate.jsonl"

	// SourceTierPeriodic marks evidence and suggestions derived by periodic
	// passes (strictly lower authority than direct user statements).
	SourceTierPeriodic = "periodic"

	// Versioned applicability provenance flags persisted on Entry.Flags.
	// Written at entry birth under applicability_merge=shadow and on (never off),
	// and inherited monotonically across merges.
	FlagAppliesPrefix           = "applies:"
	FlagAppliesStatedGlobalPref = "applies:stated-global:v1:"
	FlagAppliesBornAboutMe      = "applies:born-about-me:v1"
	FlagAppliesBornOnboarding   = "applies:born-onboarding:v1"
	FlagAppliesBornSeedGlobal   = "applies:born-seed-global:v1"
	FlagAppliesMergedUnstated   = "applies:merged-unstated:v1"

	maxStatedGlobalFlagRefs = 3
	maxPeriodicProvenance   = 20
)

// NormalizeApplicabilityMerge canonicalizes raw into off | shadow | on,
// defaulting unknown or empty values to off.
func NormalizeApplicabilityMerge(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ApplicabilityMergeShadow:
		return ApplicabilityMergeShadow
	case ApplicabilityMergeOn:
		return ApplicabilityMergeOn
	default:
		return ApplicabilityMergeOff
	}
}

// ApplicabilityMergeMode resolves the effective applicability_merge switch
// mode, honoring ENKEEP_APPLICABILITY_MERGE over Config.ApplicabilityMerge.
func (c Config) ApplicabilityMergeMode() string {
	if env := strings.TrimSpace(os.Getenv(ApplicabilityMergeEnv)); env != "" {
		return NormalizeApplicabilityMerge(env)
	}
	return NormalizeApplicabilityMerge(c.ApplicabilityMerge)
}

var (
	stateModeMu  sync.RWMutex
	stateModeMap = map[weak.Pointer[store.State]]string{}
)

func registerStateApplicabilityMode(s *store.State, mode string) {
	if s == nil {
		return
	}
	mode = NormalizeApplicabilityMerge(mode)
	wp := weak.Make(s)
	stateModeMu.Lock()
	if len(stateModeMap) > 256 {
		for k := range stateModeMap {
			if k.Value() == nil {
				delete(stateModeMap, k)
			}
		}
	}
	stateModeMap[wp] = mode
	stateModeMu.Unlock()
	store.SetStateApplicabilityMerge(s, mode)
}

// stateApplicabilityMode returns the applicability_merge mode registered for s
// by its owning Curator, or ApplicabilityMergeOff for unregistered/replay states.
func stateApplicabilityMode(s *store.State) string {
	if s == nil {
		return ApplicabilityMergeOff
	}
	wp := weak.Make(s)
	stateModeMu.RLock()
	m := stateModeMap[wp]
	stateModeMu.RUnlock()
	if m == "" {
		return ApplicabilityMergeOff
	}
	return m
}

func (c *Curator) applicabilityMergeMode() string {
	if c == nil {
		return NormalizeApplicabilityMerge(os.Getenv(ApplicabilityMergeEnv))
	}
	mode := c.Cfg.ApplicabilityMergeMode()
	if c.St != nil && c.St.S != nil {
		registerStateApplicabilityMode(c.St.S, mode)
	}
	return mode
}

func (c *Curator) stateDir() string {
	if c == nil || c.St == nil {
		return ""
	}
	return c.St.Dir
}

// PeriodicCitation is a compact structured evidence reference attached to
// periodic evidence and suggestion sidecar records.
type PeriodicCitation struct {
	EntryID   string `json:"entry_id,omitempty"`
	Source    string `json:"source,omitempty"`
	Ref       string `json:"ref,omitempty"`
	Day       string `json:"day,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Space     string `json:"space,omitempty"`
	Era       string `json:"era,omitempty"`
}

// PeriodicEvidenceRecord is one append-only line in periodic-evidence.jsonl.
// Its source_tier ("periodic") ranks strictly below direct user statements.
type PeriodicEvidenceRecord struct {
	ID              string             `json:"id"`
	TargetID        string             `json:"target_id"`
	TargetKind      string             `json:"target_kind"` // "entry" | "pattern" | "ledger_rule"
	SourceTier      string             `json:"source_tier"` // "periodic"
	Pass            string             `json:"pass"`        // "curate_weekly" | "curate_observe" | "ledger_map" | "overview_weekly" | "overview_monthly" | "overview_refresh"
	Period          string             `json:"period"`
	Day             string             `json:"day"`
	Action          string             `json:"action,omitempty"`
	Summary         string             `json:"summary"`
	MemberIDs       []string           `json:"member_ids,omitempty"`
	Provenance      []PeriodicCitation `json:"provenance,omitempty"`
	ProvenanceTotal int                `json:"provenance_total,omitempty"`
	EvidenceDigest  string             `json:"evidence_digest,omitempty"`
}

// PeriodicSuggestionRecord is one append-only line in periodic-suggestions.jsonl.
// Suggestions never enter state.Proposals or any user-facing exit.
type PeriodicSuggestionRecord struct {
	ID              string             `json:"id"`
	TargetID        string             `json:"target_id"`
	TargetKind      string             `json:"target_kind"` // "entry" | "pattern" | "ledger_rule"
	SourceTier      string             `json:"source_tier"` // "periodic"
	Pass            string             `json:"pass"`
	Period          string             `json:"period"`
	Day             string             `json:"day"`
	Action          string             `json:"action"`
	RelatedIDs      []string           `json:"related_ids,omitempty"`
	Scenes          []string           `json:"scenes,omitempty"`
	Reason          string             `json:"reason,omitempty"`
	Provenance      []PeriodicCitation `json:"provenance,omitempty"`
	ProvenanceTotal int                `json:"provenance_total,omitempty"`
	EvidenceDigest  string             `json:"evidence_digest,omitempty"`
}

// CurateShadowSnapshot is one append-only per-run snapshot line in
// applicability-merge-shadow-curate.jsonl (sanitized: IDs, scopes, enum labels,
// and per-run entry-set counts only; never accumulated across runs).
type CurateShadowSnapshot struct {
	Timestamp                           string               `json:"timestamp"`
	Kind                                string               `json:"kind"` // "settle" | "merge" | "weekly"
	RunID                               string               `json:"run_id,omitempty"`
	ScopeMergeDiffIDs                   []string             `json:"scope_merge_diff_ids,omitempty"`
	ScopeMergeDiffs                     int                  `json:"scope_merge_diffs,omitempty"`
	ScopeMergeSamples                   []ScopeMergeDiffItem `json:"scope_merge_samples,omitempty"`
	ClassScopeDiffIDs                   []string             `json:"class_scope_diff_ids,omitempty"`
	ClassScopeDiffs                     int                  `json:"class_scope_diffs,omitempty"`
	ClassScopeDiffSamples               []ScopeMergeDiffItem `json:"class_scope_diff_samples,omitempty"`
	LeverageMergeDiffIDs                []string             `json:"leverage_merge_diff_ids,omitempty"`
	LeverageMergeDiffs                  int                  `json:"leverage_merge_diffs,omitempty"`
	LeverageMergeSamples                []LeverageDiffItem   `json:"leverage_merge_samples,omitempty"`
	MergeCellCounts                     map[string]int       `json:"merge_cell_counts,omitempty"`
	KeepSeparateReasonCounts            map[string]int       `json:"keep_separate_reason_counts,omitempty"`
	ReachCompareCounts                  map[string]int       `json:"reach_compare_counts,omitempty"`
	SameTextGroupSigUpperBound          map[string]int       `json:"same_text_group_sig_upper_bound,omitempty"`
	SameTextGroupSigUpperBoundHistogram map[string]int       `json:"same_text_group_sig_upper_bound_hist,omitempty"`
	WeeklyMutationsAvoided              map[string]int       `json:"weekly_mutations_avoided,omitempty"`
	ThresholdDiffIDs                    []string             `json:"threshold_diff_ids,omitempty"`
	ThresholdDiffs                      int                  `json:"threshold_diffs,omitempty"`
	QuietDormancyPreventedIDs           []string             `json:"quiet_dormancy_prevented_ids,omitempty"`
	QuietDormancyPreventedTotal         int                  `json:"quiet_dormancy_prevented_total,omitempty"`
	QuietDormancyPreventedByCategoryIDs map[string][]string  `json:"quiet_dormancy_prevented_by_category_ids,omitempty"`
	QuietDormancyPreventedByCategory    map[string]int       `json:"quiet_dormancy_prevented_by_category,omitempty"`
	ExplicitEndRetiredIDs               []string             `json:"explicit_end_retired_ids,omitempty"`
	ExplicitEndRetiredAdded             int                  `json:"explicit_end_retired_added,omitempty"`
	FutureStartKeptCandidateIDs         []string             `json:"future_start_kept_candidate_ids,omitempty"`
	FutureStartKeptCandidate            int                  `json:"future_start_kept_candidate,omitempty"`
}

type ScopeMergeDiffItem struct {
	TargetID     string        `json:"target_id"`
	LegacyScopes []entry.Scope `json:"legacy_scopes,omitempty"`
	ScopedScopes []entry.Scope `json:"scoped_scopes,omitempty"`
}

type LeverageDiffItem struct {
	TargetID      string `json:"target_id"`
	LegacyReach   string `json:"legacy_reach,omitempty"`
	LegacyHorizon string `json:"legacy_horizon,omitempty"`
	ScopedReach   string `json:"scoped_reach,omitempty"`
	ScopedHorizon string `json:"scoped_horizon,omitempty"`
}

const maxShadowDiffSamples = 40

func periodicRecordID(prefix string, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return prefix + "-" + hex.EncodeToString(h.Sum(nil))[:12]
}

// capPeriodicCitations limits provenance citations to maxPeriodicProvenance and
// returns both the capped slice and the full uncapped total count.
func capPeriodicCitations(cites []PeriodicCitation) ([]PeriodicCitation, int) {
	total := len(cites)
	if total <= maxPeriodicProvenance {
		return cites, total
	}
	return slices.Clone(cites[:maxPeriodicProvenance]), total
}

// periodicEvidenceDigest computes a deterministic digest over the full
// (uncapped) citation set and related/member IDs for deduping periodic records.
func periodicEvidenceDigest(allCites []PeriodicCitation, ids []string) string {
	h := sha256.New()
	sortedIDs := slices.Clone(ids)
	sort.Strings(sortedIDs)
	for _, id := range sortedIDs {
		h.Write([]byte("id:"))
		h.Write([]byte(id))
		h.Write([]byte{0})
	}
	for _, c := range allCites {
		h.Write([]byte(c.EntryID))
		h.Write([]byte{1})
		h.Write([]byte(c.Source))
		h.Write([]byte{1})
		h.Write([]byte(c.Ref))
		h.Write([]byte{1})
		h.Write([]byte(c.Day))
		h.Write([]byte{1})
		h.Write([]byte(c.Workspace))
		h.Write([]byte{1})
		h.Write([]byte(c.Space))
		h.Write([]byte{1})
		h.Write([]byte(c.Era))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

type periodicDedupState struct {
	size    int64
	modNano int64
	exists  bool
	keys    map[string]bool
}

var (
	periodicDedupMu    sync.Mutex
	periodicDedupCache = map[string]*periodicDedupState{}
)

func periodicDedupKey(targetID, action, digest string) string {
	return targetID + "\x00" + action + "\x00" + digest
}

func invalidatePeriodicDedupCache(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	periodicDedupMu.Lock()
	delete(periodicDedupCache, filepath.Join(dir, PeriodicEvidenceFile))
	delete(periodicDedupCache, filepath.Join(dir, PeriodicSuggestionsFile))
	periodicDedupMu.Unlock()
}

func loadPeriodicDedupKeysLocked(path string) *periodicDedupState {
	fi, statErr := os.Stat(path)
	exists := statErr == nil
	var size, modNano int64
	if exists {
		size = fi.Size()
		modNano = fi.ModTime().UnixNano()
	}
	if st, ok := periodicDedupCache[path]; ok && st.exists == exists && st.size == size && st.modNano == modNano {
		return st
	}
	m := map[string]bool{}
	if exists {
		f, err := os.Open(path)
		if err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var hdr struct {
					TargetID       string             `json:"target_id"`
					Action         string             `json:"action"`
					Summary        string             `json:"summary"`
					EvidenceDigest string             `json:"evidence_digest"`
					MemberIDs      []string           `json:"member_ids"`
					RelatedIDs     []string           `json:"related_ids"`
					Provenance     []PeriodicCitation `json:"provenance"`
				}
				if json.Unmarshal([]byte(line), &hdr) != nil {
					continue
				}
				act := hdr.Action
				if act == "" {
					act = hdr.Summary
				}
				dig := hdr.EvidenceDigest
				if dig == "" {
					ids := hdr.RelatedIDs
					if len(ids) == 0 {
						ids = hdr.MemberIDs
					}
					dig = periodicEvidenceDigest(hdr.Provenance, ids)
				}
				m[periodicDedupKey(hdr.TargetID, act, dig)] = true
			}
			_ = f.Close()
		}
	}
	st := &periodicDedupState{size: size, modNano: modNano, exists: exists, keys: m}
	periodicDedupCache[path] = st
	return st
}

// appendDedupPeriodicJSONL appends rec to filepath.Join(dir, name) only if
// (targetID, action, digest) has not already been written to that file. Uses an
// in-memory per-file index validated by (size, mtime) so repeated writes never
// rescan the file while external rewrites (e.g. ForgetSources) invalidate cleanly.
// Returns (written, err). No-op when dir is empty.
func appendDedupPeriodicJSONL(dir, name, targetID, action, digest string, rec any) (bool, error) {
	if strings.TrimSpace(dir) == "" {
		return false, nil
	}
	path := filepath.Join(dir, name)
	key := periodicDedupKey(targetID, action, digest)
	periodicDedupMu.Lock()
	defer periodicDedupMu.Unlock()
	st := loadPeriodicDedupKeysLocked(path)
	if st.keys[key] {
		return false, nil
	}
	if err := appendSidecarJSONL(dir, name, rec); err != nil {
		return false, err
	}
	st.keys[key] = true
	if fi, err := os.Stat(path); err == nil {
		st.exists = true
		st.size = fi.Size()
		st.modNano = fi.ModTime().UnixNano()
	}
	return true, nil
}

// appendSidecarJSONL appends rec as one JSON line to filepath.Join(dir, name)
// with 0o600 permissions matching state.json. No-op when dir is empty.
func appendSidecarJSONL(dir, name string, rec any) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(raw)
	_ = f.Chmod(0o600)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// scrubPeriodicSidecarsForForget removes or trims records referencing forgotten
// sources or dropped entries from periodic-evidence.jsonl and
// periodic-suggestions.jsonl, preserving unrelated lines and corrupt lines
// verbatim. Rewrites atomically (0o600) only when at least one line changed.
func scrubPeriodicSidecarsForForget(dir string, from func(ref string) bool, droppedEntryIDs map[string]bool) error {
	if strings.TrimSpace(dir) == "" || from == nil {
		return nil
	}
	scrubOne := func(name string, isSuggestion bool) error {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		lines := strings.Split(string(raw), "\n")
		var kept []string
		changed := false
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if isSuggestion {
				var rec PeriodicSuggestionRecord
				if json.Unmarshal([]byte(trimmed), &rec) != nil {
					kept = append(kept, line)
					continue
				}
				if droppedEntryIDs[rec.TargetID] {
					changed = true
					continue
				}
				origProv := len(rec.Provenance)
				var nextProv []PeriodicCitation
				droppedProv := 0
				for _, c := range rec.Provenance {
					if (c.Ref != "" && from(c.Ref)) || droppedEntryIDs[c.EntryID] {
						droppedProv++
						continue
					}
					nextProv = append(nextProv, c)
				}
				if origProv > 0 && len(nextProv) == 0 {
					changed = true
					continue
				}
				var nextRel []string
				droppedRel := 0
				for _, rid := range rec.RelatedIDs {
					if droppedEntryIDs[rid] {
						droppedRel++
						continue
					}
					nextRel = append(nextRel, rid)
				}
				if droppedProv == 0 && droppedRel == 0 {
					kept = append(kept, line)
					continue
				}
				changed = true
				rec.Provenance = nextProv
				if rec.ProvenanceTotal > 0 {
					rec.ProvenanceTotal -= droppedProv
					if rec.ProvenanceTotal < len(nextProv) {
						rec.ProvenanceTotal = len(nextProv)
					}
				}
				rec.RelatedIDs = nextRel
				if b, merr := json.Marshal(rec); merr == nil {
					kept = append(kept, string(b))
				}
			} else {
				var rec PeriodicEvidenceRecord
				if json.Unmarshal([]byte(trimmed), &rec) != nil {
					kept = append(kept, line)
					continue
				}
				if droppedEntryIDs[rec.TargetID] {
					changed = true
					continue
				}
				origProv := len(rec.Provenance)
				var nextProv []PeriodicCitation
				droppedProv := 0
				for _, c := range rec.Provenance {
					if (c.Ref != "" && from(c.Ref)) || droppedEntryIDs[c.EntryID] {
						droppedProv++
						continue
					}
					nextProv = append(nextProv, c)
				}
				if origProv > 0 && len(nextProv) == 0 {
					changed = true
					continue
				}
				var nextMem []string
				droppedMem := 0
				for _, mid := range rec.MemberIDs {
					if droppedEntryIDs[mid] {
						droppedMem++
						continue
					}
					nextMem = append(nextMem, mid)
				}
				if droppedProv == 0 && droppedMem == 0 {
					kept = append(kept, line)
					continue
				}
				changed = true
				rec.Provenance = nextProv
				if rec.ProvenanceTotal > 0 {
					rec.ProvenanceTotal -= droppedProv
					if rec.ProvenanceTotal < len(nextProv) {
						rec.ProvenanceTotal = len(nextProv)
					}
				}
				rec.MemberIDs = nextMem
				if b, merr := json.Marshal(rec); merr == nil {
					kept = append(kept, string(b))
				}
			}
		}
		if !changed {
			return nil
		}
		var out []byte
		if len(kept) > 0 {
			out = []byte(strings.Join(kept, "\n") + "\n")
		}
		return writeFileAtomic0600(path, out)
	}
	errEv := scrubOne(PeriodicEvidenceFile, false)
	errSug := scrubOne(PeriodicSuggestionsFile, true)
	invalidatePeriodicDedupCache(dir)
	if errEv != nil {
		return errEv
	}
	return errSug
}

// collectEntryCitations gathers structured provenance citations from entries
// down to action depth (Abstract -> Class -> Action, excluding raw quotes),
// sorted deterministically.
func collectEntryCitations(st *store.State, entries ...*entry.Entry) []PeriodicCitation {
	seen := map[PeriodicCitation]bool{}
	visited := map[string]bool{}
	var out []PeriodicCitation
	add := func(c PeriodicCitation) {
		if c.Source == "" && c.Ref == "" && c.Day == "" && c.Workspace == "" && c.Space == "" {
			return
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	var walk func(e *entry.Entry, depth int)
	walk = func(e *entry.Entry, depth int) {
		if e == nil {
			return
		}
		if e.ID != "" {
			if visited[e.ID] {
				return
			}
			visited[e.ID] = true
		}
		for _, ev := range e.Evidence {
			add(PeriodicCitation{
				EntryID:   e.ID,
				Source:    strings.TrimSpace(ev.Source),
				Ref:       strings.TrimSpace(ev.Ref),
				Day:       strings.TrimSpace(ev.Day),
				Workspace: strings.TrimSpace(ev.Workspace),
				Space:     strings.TrimSpace(ev.Space),
				Era:       strings.TrimSpace(ev.Era),
			})
		}
		if e.Seed != nil && strings.TrimSpace(e.Seed.Source) != "" {
			add(PeriodicCitation{
				EntryID: e.ID,
				Source:  "seed:" + strings.TrimSpace(e.Seed.Source),
				Ref:     strings.TrimSpace(e.Seed.ID),
				Day:     strings.TrimSpace(e.First),
			})
		}
		if depth >= 2 || st == nil {
			return
		}
		for _, mid := range e.Members {
			walk(st.Entries[mid], depth+1)
		}
	}
	for _, e := range entries {
		walk(e, 0)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		if out[i].EntryID != out[j].EntryID {
			return out[i].EntryID < out[j].EntryID
		}
		if out[i].Ref != out[j].Ref {
			return out[i].Ref < out[j].Ref
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// allEntriesHistoryOnly reports whether every non-nil entry in list is backed
// strictly by history-era evidence (never allowed to generate suggestions).
func allEntriesHistoryOnly(st *store.State, entries ...*entry.Entry) bool {
	seenAny := false
	for _, e := range entries {
		if e == nil {
			continue
		}
		seenAny = true
		if !entryOrMembersAllHistory(st, e, 0) {
			return false
		}
	}
	return seenAny
}

func entryOrMembersAllHistory(st *store.State, e *entry.Entry, depth int) bool {
	if e == nil {
		return false
	}
	if len(e.Evidence) > 0 {
		return EntryAllHistoryEvidence(e)
	}
	if depth >= 2 || st == nil || len(e.Members) == 0 {
		return false
	}
	anyMember := false
	for _, mid := range e.Members {
		m := st.Entries[mid]
		if m == nil {
			continue
		}
		anyMember = true
		if !entryOrMembersAllHistory(st, m, depth+1) {
			return false
		}
	}
	return anyMember
}

// evidenceIsDirectUser reports whether one evidence row is a live (non-history,
// non-reported) direct human user statement. In agent/coding sessions
// (SrcAgent / S3), bare Who==WhoSelf is not trusted without an explicit
// direct-user authority or SessionDirectHuman classification.
func evidenceIsDirectUser(ev entry.Evidence) bool {
	if ev.Era == entry.EraHistory || ev.Reported {
		return false
	}
	if ev.Authority.IsDirectUser() {
		return true
	}
	if ev.SessionClass.IsUntrusted() {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(ev.Source), entry.SrcAgent) {
		return ev.SessionClass == entry.SessionDirectHuman && ev.Who == entry.WhoSelf
	}
	return ev.Who == entry.WhoSelf
}

// entryHasDirectUserEvidence reports whether e carries at least one live
// (non-history, non-reported) direct human user evidence row.
func entryHasDirectUserEvidence(e *entry.Entry) bool {
	if e == nil {
		return false
	}
	for _, ev := range e.Evidence {
		if evidenceIsDirectUser(ev) {
			return true
		}
	}
	return false
}

// originVersionDailyAtLeast parses originVersion (e.g. "daily/21@rules/5") by
// stripping any "@<ruleset>" suffix before checking whether the daily prompt
// version is at least n. History-channel suffixes are checked separately.
func originVersionDailyAtLeast(originVersion string, n int) bool {
	prompt, _, _ := strings.Cut(strings.TrimSpace(originVersion), "@")
	return schema.DailyAtLeast(prompt, n)
}

func originVersionIsHistoryChannel(originVersion string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(originVersion)), "history")
}

func statedGlobalEvidenceKey(ev entry.Evidence) string {
	ref := strings.TrimSpace(ev.Ref)
	day := strings.TrimSpace(ev.Day)
	switch {
	case ref != "" && day != "":
		return ref + "@" + day
	case ref != "":
		return ref
	case day != "":
		return "@" + day
	default:
		// Never write an un-forgettable flag when both ref and day are empty.
		return ""
	}
}

func splitStatedGlobalFlag(flag string) (ref, day string, ok bool) {
	val, found := strings.CutPrefix(flag, FlagAppliesStatedGlobalPref)
	if !found || val == "" {
		return "", "", false
	}
	if idx := strings.LastIndex(val, "@"); idx >= 0 {
		return val[:idx], val[idx+1:], true
	}
	return val, "", true
}

// canonicalAppliesFlags extracts, deduplicates, and canonically orders only
// "applies:*" flags, retaining the latest maxStatedGlobalFlagRefs (3)
// stated-global citation flags sorted by (day, ref).
func canonicalAppliesFlags(flags []string) []string {
	if len(flags) == 0 {
		return nil
	}
	var stated []string
	var fixed []string
	seenStated := map[string]bool{}
	seenFixed := map[string]bool{}
	for _, f := range flags {
		if !strings.HasPrefix(f, FlagAppliesPrefix) {
			continue
		}
		if strings.HasPrefix(f, FlagAppliesStatedGlobalPref) {
			if !seenStated[f] {
				seenStated[f] = true
				stated = append(stated, f)
			}
			continue
		}
		if !seenFixed[f] {
			seenFixed[f] = true
			fixed = append(fixed, f)
		}
	}
	sort.Slice(stated, func(i, j int) bool {
		ri, di, _ := splitStatedGlobalFlag(stated[i])
		rj, dj, _ := splitStatedGlobalFlag(stated[j])
		if di != dj {
			return di < dj
		}
		return ri < rj
	})
	if len(stated) > maxStatedGlobalFlagRefs {
		// Retain the newest refs so forgetting old sources does not wipe newer direct grounds.
		stated = stated[len(stated)-maxStatedGlobalFlagRefs:]
	}
	sort.Strings(fixed)
	out := make([]string, 0, len(fixed)+len(stated))
	out = append(out, fixed...)
	out = append(out, stated...)
	return out
}

func extractAppliesFlags(flags []string) []string {
	return canonicalAppliesFlags(flags)
}

// stripForgottenStatedGlobalFlags removes any applies:stated-global:v1:<ref>
// flag on e whose ref matches from(ref), without touching any non-applies flag.
func stripForgottenStatedGlobalFlags(e *entry.Entry, from func(ref string) bool) []string {
	if e == nil || from == nil || len(e.Flags) == 0 {
		return nil
	}
	var removed []string
	var kept []string
	changed := false
	for _, f := range e.Flags {
		if ref, _, ok := splitStatedGlobalFlag(f); ok && ref != "" && from(ref) {
			removed = append(removed, f)
			changed = true
			continue
		}
		kept = append(kept, f)
	}
	if !changed {
		return nil
	}
	e.Flags = kept
	return removed
}

// seedIsCurrentSystem reports whether a seed entry originates from the current
// Persona system itself. Seeds imported from external or legacy platforms
// ("enkeep", "archive", "notes", etc.) reflect only that platform's scope and
// never receive applies:born-seed-global:v1.
func seedIsCurrentSystem(e *entry.Entry) bool {
	if e == nil || e.Seed == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(e.Seed.Source), settle.SystemPersona)
}

// birthChannelAppliesFlags returns the versioned channel-born flag(s) that can
// be deterministically read from a channel-born entry's own origin fields.
// Invariant: an explicit-global ground requires the entry's own Scopes to
// contain ScopeGlobal (without concrete scopes, and non-history).
//   - SelfReport ("about me") and FromOnboarding are account-level channels:
//     having ScopeGlobal qualifies even when ScopeDefaulted is true; empty
//     scopes do not qualify.
//   - Seed requires TrustLevel=="user_confirmed", ScopeGlobal, !ScopeDefaulted,
//     AND Seed.Source originating in the current system (settle.SystemPersona);
//     external/legacy-platform seeds remain unstated with platform provenance.
func birthChannelAppliesFlags(e *entry.Entry) []string {
	if e == nil || !hasGlobalScope(e.Scopes) || hasConcreteScope(e.Scopes) || EntryAllHistoryEvidence(e) {
		return nil
	}
	switch e.Origin {
	case entry.SelfReport:
		return []string{FlagAppliesBornAboutMe}
	case entry.FromOnboarding:
		return []string{FlagAppliesBornOnboarding}
	case entry.Seed:
		if !e.ScopeDefaulted &&
			strings.EqualFold(strings.TrimSpace(e.TrustLevel), entry.SeedTrustUserConfirmed) &&
			seedIsCurrentSystem(e) {
			return []string{FlagAppliesBornSeedGlobal}
		}
	}
	return nil
}

// birthAppliesFlags computes the versioned "applies:*" birth provenance flags
// for a freshly observed or imported entry (called only under shadow/on, never off).
// World facts/relations, coexisting concrete+global, ScopeDefaulted,
// pre-daily/21 behavior globals, external/legacy seeds, and history-channel
// entries produce no explicit-global flag; Pinned alone is never a ground.
func birthAppliesFlags(e *entry.Entry) []string {
	if e == nil {
		return nil
	}
	var out []string
	out = append(out, birthChannelAppliesFlags(e)...)
	if e.Origin == entry.Behavior &&
		e.Facet != entry.World &&
		hasGlobalScope(e.Scopes) &&
		!hasConcreteScope(e.Scopes) &&
		!e.ScopeDefaulted &&
		originVersionDailyAtLeast(e.OriginVersion, 21) &&
		!originVersionIsHistoryChannel(e.OriginVersion) &&
		!EntryAllHistoryEvidence(e) {
		for _, ev := range e.Evidence {
			if evidenceIsDirectUser(ev) {
				if key := statedGlobalEvidenceKey(ev); key != "" {
					out = append(out, FlagAppliesStatedGlobalPref+key)
				}
			}
		}
	}
	return extractAppliesFlags(out)
}

// partyAppliesFlags collects all explicit and legacy channel-born "applies:*"
// flags carried by e (without ever backfilling unflagged stated-global).
func partyAppliesFlags(e *entry.Entry) []string {
	if e == nil {
		return nil
	}
	combined := append(extractAppliesFlags(e.Flags), birthChannelAppliesFlags(e)...)
	return extractAppliesFlags(combined)
}

// applyInheritedAppliesFlags merges applies:* flags from extra into dst.Flags
// without touching, deduplicating, or reordering any non-applies:* flags.
// Live mutation follows exact EventPatch replay semantics: delete all
// occurrences of evicted applies:* flags first, then append newly added
// applies:* flags at the tail, returning strictly disjoint net (added, removed)
// deltas so live state matches replayed state byte-for-byte.
func applyInheritedAppliesFlags(dst *entry.Entry, extra ...string) (added, removed []string) {
	if dst == nil || len(extra) == 0 {
		return nil, nil
	}
	existingApplies := map[string]bool{}
	for _, f := range dst.Flags {
		if strings.HasPrefix(f, FlagAppliesPrefix) {
			existingApplies[f] = true
		}
	}
	combined := make([]string, 0, len(dst.Flags)+len(extra))
	combined = append(combined, dst.Flags...)
	combined = append(combined, extra...)
	want := canonicalAppliesFlags(combined)
	wantSet := make(map[string]bool, len(want))
	for _, f := range want {
		wantSet[f] = true
	}

	removedSet := map[string]bool{}
	for f := range existingApplies {
		if !wantSet[f] {
			removedSet[f] = true
			removed = append(removed, f)
		}
	}
	sort.Strings(removed)

	for _, f := range want {
		if !existingApplies[f] {
			added = append(added, f)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil, nil
	}

	next := make([]string, 0, len(dst.Flags)+len(added))
	for _, f := range dst.Flags {
		if removedSet[f] {
			continue
		}
		next = append(next, f)
	}
	for _, f := range added {
		next = appendFlag(next, f)
	}
	dst.Flags = next
	return added, removed
}

// mergePatchFlagDeltas collapses two sequential (FlagsAdd, FlagsDel) pairs into
// one net (FlagsAdd, FlagsDel) pair where no flag appears in both slices.
func mergePatchFlagDeltas(add1, del1, add2, del2 []string) (netAdd, netDel []string) {
	added := map[string]bool{}
	deleted := map[string]bool{}
	var addOrder, delOrder []string
	apply := func(add, del []string) {
		for _, f := range del {
			if added[f] {
				delete(added, f)
				continue
			}
			if !deleted[f] {
				deleted[f] = true
				delOrder = append(delOrder, f)
			}
		}
		for _, f := range add {
			if deleted[f] {
				delete(deleted, f)
				continue
			}
			if !added[f] {
				added[f] = true
				addOrder = append(addOrder, f)
			}
		}
	}
	apply(add1, del1)
	apply(add2, del2)
	for _, f := range addOrder {
		if added[f] {
			netAdd = append(netAdd, f)
		}
	}
	for _, f := range delOrder {
		if deleted[f] {
			netDel = append(netDel, f)
		}
	}
	return netAdd, netDel
}

func hasExplicitGlobalFlag(flags []string) bool {
	for _, f := range flags {
		if f == FlagAppliesBornAboutMe ||
			f == FlagAppliesBornOnboarding ||
			f == FlagAppliesBornSeedGlobal ||
			strings.HasPrefix(f, FlagAppliesStatedGlobalPref) {
			return true
		}
	}
	return false
}

// EntryHasExplicitGlobal reports whether e carries a valid birth-time
// "applies everywhere" ground. Invariant: e's own Scopes must contain
// ScopeGlobal AND e must carry either:
//   - a versioned birth/inherited ground flag (applies:stated-global:v1:<ref>,
//     applies:born-about-me:v1, applies:born-onboarding:v1, or
//     applies:born-seed-global:v1); or
//   - for legacy unflagged entries only, one of the three channel-born origins
//     recognized by birthChannelAppliesFlags.
//
// Empty-scope entries, unflagged behavior entries, Pinned, World facts or
// relations, coexisting concrete+global scopes without a ground flag,
// defaulted behavior globals, pre-daily/21 globals, and history entries all
// return false (unknown).
func EntryHasExplicitGlobal(e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) {
		return false
	}
	if hasExplicitGlobalFlag(e.Flags) {
		return true
	}
	return len(birthChannelAppliesFlags(e)) > 0
}

// EntryHasExplicitGlobalInState extends EntryHasExplicitGlobal to class and
// abstract entries by also inspecting live non-deleted member entries up to
// action depth when st is non-nil. The same invariant holds: the holder itself
// (and any member supplying the ground) must carry ScopeGlobal in its Scopes.
func EntryHasExplicitGlobalInState(st *store.State, e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) {
		return false
	}
	return entryHasExplicitGlobalDepth(st, e, 0)
}

func entryHasExplicitGlobalDepth(st *store.State, e *entry.Entry, depth int) bool {
	if e == nil {
		return false
	}
	if EntryHasExplicitGlobal(e) {
		return true
	}
	if st == nil || depth >= 2 || len(e.Members) == 0 {
		return false
	}
	for _, mid := range e.Members {
		if m := st.Entries[mid]; m != nil && !m.Deleted {
			if entryHasExplicitGlobalDepth(st, m, depth+1) {
				return true
			}
		}
	}
	return false
}

func hasConcreteScope(scopes []entry.Scope) bool {
	return slices.ContainsFunc(scopes, func(s entry.Scope) bool {
		return s.Kind != "" && s.Kind != entry.ScopeGlobal
	})
}

// EntryLegacyDefaultGlobal reports the LegacyDefaultGlobal input for
// internal/settle applicability computation: true iff e carries ScopeGlobal
// without any valid explicit-global ground.
func EntryLegacyDefaultGlobal(e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) {
		return false
	}
	return !EntryHasExplicitGlobal(e)
}

// EntryLegacyDefaultGlobalInState is the member-aware variant of
// EntryLegacyDefaultGlobal for class and abstract entries.
func EntryLegacyDefaultGlobalInState(st *store.State, e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) {
		return false
	}
	return !EntryHasExplicitGlobalInState(st, e)
}

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".applicability-merge-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func scopesEqual(a, b []entry.Scope) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind || norm.Q(a[i].Name) != norm.Q(b[i].Name) {
			return false
		}
	}
	return true
}

func sortedSetKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *Curator) appendCurateShadowSnapshot(snap CurateShadowSnapshot) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	dir := c.stateDir()
	if strings.TrimSpace(dir) == "" {
		return
	}
	if snap.Timestamp == "" {
		snap.Timestamp = c.now().UTC().Format(time.RFC3339)
	}
	if err := appendSidecarJSONL(dir, ApplicabilityMergeShadowFile, snap); err != nil {
		c.logf("curate: shadow snapshot write (%s): %v", ApplicabilityMergeShadowFile, err)
	}
}

func (c *Curator) recordPeriodicSidecars(evRec *PeriodicEvidenceRecord, sugRec *PeriodicSuggestionRecord, allCites []PeriodicCitation, ids []string) (evWritten, sugWritten bool) {
	if c == nil {
		return false, false
	}
	dir := c.stateDir()
	capped, total := capPeriodicCitations(allCites)
	digest := periodicEvidenceDigest(allCites, ids)
	if evRec != nil {
		evRec.Provenance = capped
		evRec.ProvenanceTotal = total
		evRec.EvidenceDigest = digest
		act := evRec.Action
		if act == "" {
			act = evRec.Summary
		}
		if strings.TrimSpace(dir) == "" {
			evWritten = true
		} else {
			w, err := appendDedupPeriodicJSONL(dir, PeriodicEvidenceFile, evRec.TargetID, act, digest, evRec)
			if err != nil {
				c.logf("curate: periodic evidence write (%s): %v", PeriodicEvidenceFile, err)
			}
			evWritten = w
		}
	}
	if sugRec != nil {
		sugRec.Provenance = capped
		sugRec.ProvenanceTotal = total
		sugRec.EvidenceDigest = digest
		if strings.TrimSpace(dir) == "" {
			sugWritten = true
		} else {
			w, err := appendDedupPeriodicJSONL(dir, PeriodicSuggestionsFile, sugRec.TargetID, sugRec.Action, digest, sugRec)
			if err != nil {
				c.logf("curate: periodic suggestion write (%s): %v", PeriodicSuggestionsFile, err)
			}
			sugWritten = w
		}
	}
	return evWritten, sugWritten
}

// curateShadowSettleCollector gathers per-run deduplicated entry-ID sets for
// one settleSubset / settleSubsetStreaming pass under applicability_merge=shadow
// so every settle run appends one exact snapshot (never cross-run +=).
type curateShadowSettleCollector struct {
	runID            string
	thresholdDiffIDs map[string]bool
	quietIDs         map[string]bool
	quietByCatIDs    map[string]map[string]bool
	endRetiredIDs    map[string]bool
	futureCandIDs    map[string]bool
	classScopeIDs    map[string]bool
	classScopeSample []ScopeMergeDiffItem
}

func newCurateShadowSettleCollector(runID string) *curateShadowSettleCollector {
	return &curateShadowSettleCollector{
		runID:            runID,
		thresholdDiffIDs: map[string]bool{},
		quietIDs:         map[string]bool{},
		quietByCatIDs:    map[string]map[string]bool{},
		endRetiredIDs:    map[string]bool{},
		futureCandIDs:    map[string]bool{},
		classScopeIDs:    map[string]bool{},
	}
}

func (sc *curateShadowSettleCollector) recordClassScopeDiff(id string, legacy, scoped []entry.Scope) {
	if sc == nil || scopesEqual(legacy, scoped) {
		return
	}
	if !sc.classScopeIDs[id] {
		sc.classScopeIDs[id] = true
		if len(sc.classScopeSample) < maxShadowDiffSamples {
			sc.classScopeSample = append(sc.classScopeSample, ScopeMergeDiffItem{
				TargetID:     id,
				LegacyScopes: slices.Clone(legacy),
				ScopedScopes: slices.Clone(scoped),
			})
		}
	}
}

func (sc *curateShadowSettleCollector) recordThreshold(e *entry.Entry, legacyDec, scopedDec Decision) {
	if sc == nil || e == nil {
		return
	}
	cat, prevented := classifyQuietDormancyPrevented(e, legacyDec, scopedDec)
	if scopedDec.Status != legacyDec.Status || prevented {
		sc.thresholdDiffIDs[e.ID] = true
	}
	if prevented {
		sc.quietIDs[e.ID] = true
		if sc.quietByCatIDs[cat] == nil {
			sc.quietByCatIDs[cat] = map[string]bool{}
		}
		sc.quietByCatIDs[cat][e.ID] = true
	}
	if scopedDec.Status == entry.Retired && legacyDec.Status != entry.Retired {
		sc.endRetiredIDs[e.ID] = true
	}
	if scopedDec.Status == entry.Candidate && legacyDec.Status == entry.Stable && strings.Contains(scopedDec.Why, "start not yet reached") {
		sc.futureCandIDs[e.ID] = true
	}
}

func (sc *curateShadowSettleCollector) empty() bool {
	if sc == nil {
		return true
	}
	return len(sc.thresholdDiffIDs) == 0 &&
		len(sc.quietIDs) == 0 &&
		len(sc.endRetiredIDs) == 0 &&
		len(sc.futureCandIDs) == 0 &&
		len(sc.classScopeIDs) == 0
}

func (sc *curateShadowSettleCollector) snapshot(now time.Time) CurateShadowSnapshot {
	snap := CurateShadowSnapshot{
		Timestamp:                   now.UTC().Format(time.RFC3339),
		Kind:                        "settle",
		RunID:                       sc.runID,
		ThresholdDiffIDs:            sortedSetKeys(sc.thresholdDiffIDs),
		ThresholdDiffs:              len(sc.thresholdDiffIDs),
		QuietDormancyPreventedIDs:   sortedSetKeys(sc.quietIDs),
		QuietDormancyPreventedTotal: len(sc.quietIDs),
		ExplicitEndRetiredIDs:       sortedSetKeys(sc.endRetiredIDs),
		ExplicitEndRetiredAdded:     len(sc.endRetiredIDs),
		FutureStartKeptCandidateIDs: sortedSetKeys(sc.futureCandIDs),
		FutureStartKeptCandidate:    len(sc.futureCandIDs),
		ClassScopeDiffIDs:           sortedSetKeys(sc.classScopeIDs),
		ClassScopeDiffs:             len(sc.classScopeIDs),
		ClassScopeDiffSamples:       sc.classScopeSample,
	}
	if len(sc.quietByCatIDs) > 0 {
		snap.QuietDormancyPreventedByCategoryIDs = map[string][]string{}
		snap.QuietDormancyPreventedByCategory = map[string]int{}
		for cat, set := range sc.quietByCatIDs {
			ids := sortedSetKeys(set)
			snap.QuietDormancyPreventedByCategoryIDs[cat] = ids
			snap.QuietDormancyPreventedByCategory[cat] = len(ids)
		}
	}
	return snap
}

func reachCompareBucket(ra, rb string) string {
	ba := entry.IsBindingReach(ra)
	bb := entry.IsBindingReach(rb)
	same := strings.ToLower(strings.TrimSpace(ra)) == strings.ToLower(strings.TrimSpace(rb))
	switch {
	case (ba || bb) && same:
		return "binding_same"
	case ba || bb:
		return "binding_diff"
	case same:
		return "nonbinding_same"
	default:
		return "nonbinding_diff"
	}
}

var (
	shadowGroupSigMu  sync.Mutex
	shadowGroupSigMap = map[string]map[string]map[string]bool{} // dir -> groupID -> set(EntryDecisionSignature)
)

func trackShadowGroupSigs(dir, grp string, sigs ...string) (groupUpper int, hist map[string]int) {
	if strings.TrimSpace(dir) == "" || grp == "" {
		uniq := map[string]bool{}
		for _, s := range sigs {
			if s != "" {
				uniq[s] = true
			}
		}
		n := len(uniq)
		if n > 0 {
			return n, map[string]int{fmt.Sprintf("%d", n): 1}
		}
		return 0, nil
	}
	shadowGroupSigMu.Lock()
	defer shadowGroupSigMu.Unlock()
	byGrp := shadowGroupSigMap[dir]
	if byGrp == nil {
		byGrp = map[string]map[string]bool{}
		shadowGroupSigMap[dir] = byGrp
	}
	set := byGrp[grp]
	if set == nil {
		set = map[string]bool{}
		byGrp[grp] = set
	}
	for _, s := range sigs {
		if s != "" {
			set[s] = true
		}
	}
	groupUpper = len(set)
	hist = map[string]int{}
	for _, gs := range byGrp {
		if n := len(gs); n > 0 {
			hist[fmt.Sprintf("%d", n)]++
		}
	}
	return groupUpper, hist
}

func (c *Curator) recordKeepSeparateSuggestion(pass, day, targetID string, relatedIDs []string, reason MergeKeepSeparateReason, entries ...*entry.Entry) {
	if c == nil || c.St == nil || c.St.S == nil {
		return
	}
	if allEntriesHistoryOnly(c.St.S, entries...) {
		return
	}
	if day == "" {
		day = c.today()
	}
	rel := slices.Clone(relatedIDs)
	sort.Strings(rel)
	allCites := collectEntryCitations(c.St.S, entries...)
	action := "keep_separate_applicability"
	why := "same text with differing applicability kept separate"
	if reason != KeepSeparateNone {
		why += " (" + string(reason) + ")"
	}
	sug := PeriodicSuggestionRecord{
		ID:         periodicRecordID("psg", pass, day, targetID, action, strings.Join(rel, ",")),
		TargetID:   targetID,
		TargetKind: "entry",
		SourceTier: SourceTierPeriodic,
		Pass:       pass,
		Period:     day,
		Day:        day,
		Action:     action,
		RelatedIDs: rel,
		Reason:     why,
	}
	c.recordPeriodicSidecars(nil, &sug, allCites, append([]string{targetID}, rel...))
}

func (c *Curator) recordShadowDecisionEvent(runID, targetID string, host, incoming *entry.Entry, dec ApplicabilityMergeDecision, legacyScopes, scopedScopes []entry.Scope, legacyLev, scopedLev *entry.Leverage) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	snap := CurateShadowSnapshot{
		Kind:            "merge",
		RunID:           runID,
		MergeCellCounts: map[string]int{string(dec.Cell): 1},
		ReachCompareCounts: map[string]int{
			reachCompareBucket(leverageReachOf(host), leverageReachOf(incoming)): 1,
		},
	}
	if !dec.Merge && dec.Reason != KeepSeparateNone {
		snap.KeepSeparateReasonCounts = map[string]int{string(dec.Reason): 1}
	}
	if !scopesEqual(legacyScopes, scopedScopes) {
		snap.ScopeMergeDiffIDs = []string{targetID}
		snap.ScopeMergeDiffs = 1
		snap.ScopeMergeSamples = []ScopeMergeDiffItem{{
			TargetID:     targetID,
			LegacyScopes: slices.Clone(legacyScopes),
			ScopedScopes: slices.Clone(scopedScopes),
		}}
	}
	lr, lh := "", ""
	if legacyLev != nil {
		lr, lh = legacyLev.Reach, legacyLev.Horizon
	}
	sr, sh := "", ""
	if scopedLev != nil {
		sr, sh = scopedLev.Reach, scopedLev.Horizon
	}
	if lr != sr || lh != sh {
		snap.LeverageMergeDiffIDs = []string{targetID}
		snap.LeverageMergeDiffs = 1
		snap.LeverageMergeSamples = []LeverageDiffItem{{
			TargetID:      targetID,
			LegacyReach:   lr,
			LegacyHorizon: lh,
			ScopedReach:   sr,
			ScopedHorizon: sh,
		}}
	}
	if host != nil && incoming != nil {
		grp := SameTextGroupID(targetID)
		opts := ApplicabilityMergeOptions{State: c.St.S}
		s1 := EntryDecisionSignature(host, opts)
		s2 := EntryDecisionSignature(incoming, opts)
		if n, hist := trackShadowGroupSigs(c.stateDir(), grp, s1, s2); n > 0 {
			snap.SameTextGroupSigUpperBound = map[string]int{grp: n}
			snap.SameTextGroupSigUpperBoundHistogram = hist
		}
	}
	c.appendCurateShadowSnapshot(snap)
}

func (c *Curator) recordScopeShadowDiff(targetID string, legacy, scoped []entry.Scope) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	if scopesEqual(legacy, scoped) {
		return
	}
	c.appendCurateShadowSnapshot(CurateShadowSnapshot{
		Kind:              "merge",
		ScopeMergeDiffIDs: []string{targetID},
		ScopeMergeDiffs:   1,
		ScopeMergeSamples: []ScopeMergeDiffItem{{
			TargetID:     targetID,
			LegacyScopes: slices.Clone(legacy),
			ScopedScopes: slices.Clone(scoped),
		}},
	})
}

func (c *Curator) recordLeverageShadowDiff(targetID string, legacy, scoped *entry.Leverage) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	lr, lh := "", ""
	if legacy != nil {
		lr, lh = legacy.Reach, legacy.Horizon
	}
	sr, sh := "", ""
	if scoped != nil {
		sr, sh = scoped.Reach, scoped.Horizon
	}
	if lr == sr && lh == sh {
		return
	}
	c.appendCurateShadowSnapshot(CurateShadowSnapshot{
		Kind:                 "merge",
		LeverageMergeDiffIDs: []string{targetID},
		LeverageMergeDiffs:   1,
		LeverageMergeSamples: []LeverageDiffItem{{
			TargetID:      targetID,
			LegacyReach:   lr,
			LegacyHorizon: lh,
			ScopedReach:   sr,
			ScopedHorizon: sh,
		}},
	})
}

func (c *Curator) recordWeeklyShadowMutationAvoided(action string, count int) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow || count <= 0 {
		return
	}
	c.appendCurateShadowSnapshot(CurateShadowSnapshot{
		Kind:                   "weekly",
		WeeklyMutationsAvoided: map[string]int{action: count},
	})
}
