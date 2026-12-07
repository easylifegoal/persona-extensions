package curate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	// ApplicabilityMergeOff keeps every merge, periodic pass, threshold,
	// compact text, and portrait behavior byte-identical to pre-change main.
	ApplicabilityMergeOff = "off"
	// ApplicabilityMergeShadow executes the legacy path as effective while
	// computing the new applicability-preserving path read-only and recording
	// sanitized old-vs-new diffs in applicability-merge-shadow.json.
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
	ApplicabilityMergeShadowFile = "applicability-merge-shadow.json"

	// SourceTierPeriodic marks evidence and suggestions derived by periodic
	// passes (strictly lower authority than direct user statements).
	SourceTierPeriodic = "periodic"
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

func (c *Curator) applicabilityMergeMode() string {
	if c == nil {
		return NormalizeApplicabilityMerge(os.Getenv(ApplicabilityMergeEnv))
	}
	return c.Cfg.ApplicabilityMergeMode()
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
	ID         string             `json:"id"`
	TargetID   string             `json:"target_id"`
	TargetKind string             `json:"target_kind"` // "entry" | "pattern"
	SourceTier string             `json:"source_tier"` // "periodic"
	Pass       string             `json:"pass"`        // "curate_weekly" | "overview_weekly" | "overview_monthly" | "overview_refresh"
	Period     string             `json:"period"`
	Day        string             `json:"day"`
	Summary    string             `json:"summary"`
	MemberIDs  []string           `json:"member_ids,omitempty"`
	Provenance []PeriodicCitation `json:"provenance,omitempty"`
}

// PeriodicSuggestionRecord is one append-only line in periodic-suggestions.jsonl.
// Suggestions never enter state.Proposals or any user-facing exit.
type PeriodicSuggestionRecord struct {
	ID         string             `json:"id"`
	TargetID   string             `json:"target_id"`
	TargetKind string             `json:"target_kind"` // "entry" | "pattern"
	SourceTier string             `json:"source_tier"` // "periodic"
	Pass       string             `json:"pass"`
	Period     string             `json:"period"`
	Day        string             `json:"day"`
	Action     string             `json:"action"`
	RelatedIDs []string           `json:"related_ids,omitempty"`
	Scenes     []string           `json:"scenes,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Provenance []PeriodicCitation `json:"provenance,omitempty"`
}

// CurateShadowDiff summarizes old-vs-new applicability_merge differences in
// internal/curate (sanitized: IDs, scopes, enum labels, and counts only).
type CurateShadowDiff struct {
	UpdatedAt                        string               `json:"updated_at,omitempty"`
	ScopeMergeDiffs                  int                  `json:"scope_merge_diffs"`
	ScopeMergeSamples                []ScopeMergeDiffItem `json:"scope_merge_samples,omitempty"`
	LeverageMergeDiffs               int                  `json:"leverage_merge_diffs"`
	LeverageMergeSamples             []LeverageDiffItem   `json:"leverage_merge_samples,omitempty"`
	WeeklyMutationsAvoided           map[string]int       `json:"weekly_mutations_avoided,omitempty"`
	ThresholdDiffs                   int                  `json:"threshold_diffs"`
	QuietDormancyPreventedTotal      int                  `json:"quiet_dormancy_prevented_total"`
	QuietDormancyPreventedByCategory map[string]int       `json:"quiet_dormancy_prevented_by_category,omitempty"`
	ExplicitEndRetiredAdded          int                  `json:"explicit_end_retired_added"`
	FutureStartKeptCandidate         int                  `json:"future_start_kept_candidate"`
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

// collectEntryCitations gathers structured provenance citations from entries
// (excluding raw quotes), sorted deterministically.
func collectEntryCitations(st *store.State, entries ...*entry.Entry) []PeriodicCitation {
	seen := map[PeriodicCitation]bool{}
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
		if depth >= 1 || st == nil {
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

// entryHasDirectUserEvidence reports whether e carries at least one live
// (non-history, non-reported) direct human user evidence row. In agent/coding
// sessions (SrcAgent / S3), bare Who==WhoSelf is not trusted without an
// explicit direct-user authority or SessionDirectHuman classification.
func entryHasDirectUserEvidence(e *entry.Entry) bool {
	if e == nil {
		return false
	}
	for _, ev := range e.Evidence {
		if ev.Era == entry.EraHistory || ev.Reported {
			continue
		}
		if ev.Authority.IsDirectUser() {
			return true
		}
		if ev.SessionClass.IsUntrusted() {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(ev.Source), entry.SrcAgent) {
			if ev.SessionClass == entry.SessionDirectHuman && ev.Who == entry.WhoSelf {
				return true
			}
			continue
		}
		if ev.Who == entry.WhoSelf {
			return true
		}
	}
	return false
}

// EntryHasExplicitGlobal reports whether e carries a direct user-stated global
// scope (as opposed to default-filled global, pre-daily/21 behavior global, or
// history-era global).
//
// Explicit global holds only when e has ScopeGlobal, is not history-only, is
// not marked ScopeDefaulted, AND satisfies one of:
//   - Origin == SelfReport, Origin == FromOnboarding, or Pinned;
//   - extracted at daily/21+ with at least one direct human user evidence row;
//   - ScopeGlobal coexists with concrete scopes (which can only result from an
//     explicit-global union under applicability_merge=on, never legacy collapse).
func originVersionDailyAtLeast(originVersion string, n int) bool {
	prompt, _, _ := strings.Cut(strings.TrimSpace(originVersion), "@")
	return schema.DailyAtLeast(prompt, n)
}

func EntryHasExplicitGlobal(e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) || e.ScopeDefaulted || EntryAllHistoryEvidence(e) {
		return false
	}
	if e.Origin == entry.SelfReport || e.Origin == entry.FromOnboarding || e.Pinned {
		return true
	}
	if originVersionDailyAtLeast(e.OriginVersion, 21) && entryHasDirectUserEvidence(e) {
		return true
	}
	if hasConcreteScope(e.Scopes) {
		return true
	}
	return false
}

func hasConcreteScope(scopes []entry.Scope) bool {
	return slices.ContainsFunc(scopes, func(s entry.Scope) bool {
		return s.Kind != "" && s.Kind != entry.ScopeGlobal
	})
}

// EntryLegacyDefaultGlobal reports the LegacyDefaultGlobal input for E1
// settle.ComputeApplicability: true whenever e has ScopeGlobal without an
// explicit direct-user global claim (ScopeDefaulted, pre-daily/21 behavior
// global, or history-only global).
func EntryLegacyDefaultGlobal(e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) {
		return false
	}
	return !EntryHasExplicitGlobal(e)
}

// updateCurateShadowDiff merges a curate shadow diff update into
// applicability-merge-shadow.json in dir with 0o600 permissions, preserving
// other package sections (overview, ledger, portrait).
func updateCurateShadowDiff(dir string, now time.Time, fn func(d *CurateShadowDiff)) {
	if strings.TrimSpace(dir) == "" || fn == nil {
		return
	}
	path := filepath.Join(dir, ApplicabilityMergeShadowFile)
	root := map[string]json.RawMessage{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &root)
	}
	var cur CurateShadowDiff
	if sec, ok := root["curate"]; ok && len(sec) > 0 {
		_ = json.Unmarshal(sec, &cur)
	}
	fn(&cur)
	ts := now.UTC().Format(time.RFC3339)
	cur.UpdatedAt = ts
	if curBytes, err := json.Marshal(cur); err == nil {
		root["curate"] = curBytes
	}
	if tsBytes, err := json.Marshal(ts); err == nil {
		root["updated_at"] = tsBytes
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return
	}
	out = append(out, '\n')
	_ = writeFileAtomic0600(path, out)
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

func (c *Curator) recordScopeShadowDiff(targetID string, legacy, scoped []entry.Scope) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	if scopesEqual(legacy, scoped) {
		return
	}
	updateCurateShadowDiff(c.stateDir(), c.now(), func(d *CurateShadowDiff) {
		d.ScopeMergeDiffs++
		if len(d.ScopeMergeSamples) < maxShadowDiffSamples {
			d.ScopeMergeSamples = append(d.ScopeMergeSamples, ScopeMergeDiffItem{
				TargetID:     targetID,
				LegacyScopes: slices.Clone(legacy),
				ScopedScopes: slices.Clone(scoped),
			})
		}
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
	updateCurateShadowDiff(c.stateDir(), c.now(), func(d *CurateShadowDiff) {
		d.LeverageMergeDiffs++
		if len(d.LeverageMergeSamples) < maxShadowDiffSamples {
			d.LeverageMergeSamples = append(d.LeverageMergeSamples, LeverageDiffItem{
				TargetID:      targetID,
				LegacyReach:   lr,
				LegacyHorizon: lh,
				ScopedReach:   sr,
				ScopedHorizon: sh,
			})
		}
	})
}

func (c *Curator) recordWeeklyShadowMutationAvoided(action string, count int) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow || count <= 0 {
		return
	}
	updateCurateShadowDiff(c.stateDir(), c.now(), func(d *CurateShadowDiff) {
		if d.WeeklyMutationsAvoided == nil {
			d.WeeklyMutationsAvoided = map[string]int{}
		}
		d.WeeklyMutationsAvoided[action] += count
	})
}

func (c *Curator) recordThresholdShadowStats(diffs, quietTotal int, quietByCat map[string]int, endRetired, futureCand int) {
	if c == nil || c.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	if diffs == 0 && quietTotal == 0 && endRetired == 0 && futureCand == 0 {
		return
	}
	updateCurateShadowDiff(c.stateDir(), c.now(), func(d *CurateShadowDiff) {
		d.ThresholdDiffs += diffs
		d.QuietDormancyPreventedTotal += quietTotal
		if len(quietByCat) > 0 {
			if d.QuietDormancyPreventedByCategory == nil {
				d.QuietDormancyPreventedByCategory = map[string]int{}
			}
			for k, v := range quietByCat {
				d.QuietDormancyPreventedByCategory[k] += v
			}
		}
		d.ExplicitEndRetiredAdded += endRetired
		d.FutureStartKeptCandidate += futureCand
	})
}
