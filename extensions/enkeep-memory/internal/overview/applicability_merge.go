package overview

import (
	"bufio"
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
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	settlepkg "github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	ApplicabilityMergeOff    = "off"
	ApplicabilityMergeShadow = "shadow"
	ApplicabilityMergeOn     = "on"
	ApplicabilityMergeEnv    = "ENKEEP_APPLICABILITY_MERGE"

	PeriodicEvidenceFile         = "periodic-evidence.jsonl"
	PeriodicSuggestionsFile      = "periodic-suggestions.jsonl"
	ApplicabilityMergeShadowFile = "applicability-merge-shadow.json"
	SourceTierPeriodic           = "periodic"

	SuggestionSingleSceneNotUniversal = "single_scene_not_universal"
	SuggestionUniversalGateUnmet      = "universal_gate_unmet"
	SuggestionPromoteUniversal        = "promote_universal"
)

// NormalizeApplicabilityMerge canonicalizes raw into off | shadow | on.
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

func resolveApplicabilityMerge(configured string) string {
	if env := strings.TrimSpace(os.Getenv(ApplicabilityMergeEnv)); env != "" {
		return NormalizeApplicabilityMerge(env)
	}
	return NormalizeApplicabilityMerge(configured)
}

func (r *Runner) applicabilityMergeMode() string {
	if r == nil {
		return resolveApplicabilityMerge("")
	}
	return resolveApplicabilityMerge(r.ApplicabilityMerge)
}

// PeriodicCitation is a structured evidence reference written to periodic
// sidecar files without raw user quote text.
type PeriodicCitation struct {
	EntryID   string `json:"entry_id,omitempty"`
	Source    string `json:"source,omitempty"`
	Ref       string `json:"ref,omitempty"`
	Day       string `json:"day,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Space     string `json:"space,omitempty"`
	Era       string `json:"era,omitempty"`
}

// PeriodicEvidenceRecord is an append-only line in periodic-evidence.jsonl.
type PeriodicEvidenceRecord struct {
	ID         string             `json:"id"`
	TargetID   string             `json:"target_id"`
	TargetKind string             `json:"target_kind"`
	SourceTier string             `json:"source_tier"`
	Pass       string             `json:"pass"`
	Period     string             `json:"period"`
	Day        string             `json:"day"`
	Summary    string             `json:"summary"`
	MemberIDs  []string           `json:"member_ids,omitempty"`
	Provenance []PeriodicCitation `json:"provenance,omitempty"`
}

// PeriodicSuggestionRecord is an append-only line in periodic-suggestions.jsonl.
type PeriodicSuggestionRecord struct {
	ID         string             `json:"id"`
	TargetID   string             `json:"target_id"`
	TargetKind string             `json:"target_kind"`
	SourceTier string             `json:"source_tier"`
	Pass       string             `json:"pass"`
	Period     string             `json:"period"`
	Day        string             `json:"day"`
	Action     string             `json:"action"`
	RelatedIDs []string           `json:"related_ids,omitempty"`
	Scenes     []string           `json:"scenes,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Provenance []PeriodicCitation `json:"provenance,omitempty"`
}

// OverviewShadowDiff summarizes old-vs-new applicability_merge differences in
// internal/overview (sanitized counts only, no user quote text).
type OverviewShadowDiff struct {
	UpdatedAt                        string         `json:"updated_at,omitempty"`
	NewPatternsBlockedTotal          int            `json:"new_patterns_blocked_total"`
	NewPatternsBlockedByLegacyBypass map[string]int `json:"new_patterns_blocked_by_legacy_bypass,omitempty"`
	NewPatternsBlockedBySourceClass  map[string]int `json:"new_patterns_blocked_by_source_class,omitempty"`
	ExistingUsedPatternsFlagged      int            `json:"existing_used_patterns_flagged"`
	WeeklyMutationsAvoided           map[string]int `json:"weekly_mutations_avoided,omitempty"`
	MonthlyMutationsAvoided          map[string]int `json:"monthly_mutations_avoided,omitempty"`
}

func periodicRecordID(prefix string, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return prefix + "-" + hex.EncodeToString(h.Sum(nil))[:12]
}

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

func sidecarContainsID(dir, name, id string) bool {
	if strings.TrimSpace(dir) == "" || id == "" {
		return false
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	needle := `"id":"` + id + `"`
	for sc.Scan() {
		if strings.Contains(sc.Text(), needle) {
			return true
		}
	}
	return false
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

func updateOverviewShadowDiff(dir string, now time.Time, fn func(d *OverviewShadowDiff)) {
	if strings.TrimSpace(dir) == "" || fn == nil {
		return
	}
	path := filepath.Join(dir, ApplicabilityMergeShadowFile)
	root := map[string]json.RawMessage{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &root)
	}
	var cur OverviewShadowDiff
	if sec, ok := root["overview"]; ok && len(sec) > 0 {
		_ = json.Unmarshal(sec, &cur)
	}
	fn(&cur)
	ts := now.UTC().Format(time.RFC3339)
	cur.UpdatedAt = ts
	if curBytes, err := json.Marshal(cur); err == nil {
		root["overview"] = curBytes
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

func hasGlobalScope(scopes []entry.Scope) bool {
	return slices.ContainsFunc(scopes, func(s entry.Scope) bool { return s.Kind == entry.ScopeGlobal })
}

func hasConcreteScope(scopes []entry.Scope) bool {
	return slices.ContainsFunc(scopes, func(s entry.Scope) bool { return s.Kind != "" && s.Kind != entry.ScopeGlobal })
}

func entryAllHistoryEvidence(e *entry.Entry) bool {
	if e == nil || len(e.Evidence) == 0 {
		return false
	}
	for _, ev := range e.Evidence {
		if ev.Era != entry.EraHistory {
			return false
		}
	}
	return true
}

func entriesAllHistoryOnly(st *store.State, ids []string) bool {
	if st == nil || len(ids) == 0 {
		return false
	}
	seenAny := false
	for _, id := range ids {
		e := st.Entries[id]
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
		return entryAllHistoryEvidence(e)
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

func entryHasDirectHumanEvidence(e *entry.Entry) bool {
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

func originVersionDailyAtLeast(originVersion string, n int) bool {
	prompt, _, _ := strings.Cut(strings.TrimSpace(originVersion), "@")
	return schema.DailyAtLeast(prompt, n)
}

// entryHasExplicitGlobal matches curate.EntryHasExplicitGlobal so both packages
// agree on what counts as a direct user-stated explicit global scope.
func entryHasExplicitGlobal(e *entry.Entry) bool {
	if e == nil || !hasGlobalScope(e.Scopes) || e.ScopeDefaulted || entryAllHistoryEvidence(e) {
		return false
	}
	if e.Origin == entry.SelfReport || e.Origin == entry.FromOnboarding || e.Pinned {
		return true
	}
	if originVersionDailyAtLeast(e.OriginVersion, 21) && entryHasDirectHumanEvidence(e) {
		return true
	}
	if hasConcreteScope(e.Scopes) {
		return true
	}
	return false
}

// patternHasExplicitUnlimitedPlace delegates to E1 settle.ComputeApplicability
// over the pattern's live backing entries to determine whether the user
// explicitly stated an unlimited place (TriUnlimited).
func patternHasExplicitUnlimitedPlace(st *store.State, ids []string) bool {
	if st == nil {
		return false
	}
	for _, id := range ids {
		e := st.Entries[id]
		if e == nil || !e.Live() || entryAllHistoryEvidence(e) {
			continue
		}
		legacyDefault := hasGlobalScope(e.Scopes) && !entryHasExplicitGlobal(e)
		in := settlepkg.ApplicabilityFromEntry(e, legacyDefault, nil, nil)
		app := settlepkg.ComputeApplicability(in)
		if app.Place.Value == settlepkg.TriUnlimited {
			return true
		}
	}
	return false
}

// collectPatternCitations gathers structured evidence provenance citations for
// pattern backing entries (never raw user quotes).
func collectPatternCitations(st *store.State, ids []string) []PeriodicCitation {
	if st == nil {
		return nil
	}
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
		if depth >= 1 {
			return
		}
		for _, mid := range e.Members {
			walk(st.Entries[mid], depth+1)
		}
	}
	for _, id := range ids {
		walk(st.Entries[id], 0)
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

func patternScenesFromTally(t tally) []string {
	out := slices.Clone(t.scenes)
	sort.Strings(out)
	return out
}

// classifyLegacyBypassReason reports which legacy gate bypass let a pattern
// pass the legacy gate while gateScoped blocks it (used in shadow diff stats).
func classifyLegacyBypassReason(st *store.State, p *Pattern, live []string, t tally) string {
	if p == nil {
		return "other"
	}
	baseLegacy := gate(p, t)
	if baseLegacy != "" {
		if patternIsGuardrailExempt(st, p) {
			return "guardrail_exempt"
		}
		if hasConfirmedSeedEvidence(st, live) {
			return "confirmed_seed"
		}
		return "other"
	}
	if p.IsContract() {
		if p.Hard {
			return "hard"
		}
		if t.hasUserOwned {
			return "user_owned"
		}
		if !t.crossScene() && (len(t.weeks) >= MinWeeks || len(p.EvidenceIDs) >= 2) {
			return "weeks_or_entries"
		}
		return "other"
	}
	if t.hasUserOwned && len(t.sources) >= 2 && !p.HoldsForAnyone {
		return "user_owned"
	}
	return "other"
}

// classifyPatternSourceClass classifies backing entries into "direct_carried"
// (already carried directly by current standing: user-owned, confirmed seed,
// ledger-backed, or guardrail-exempt) vs "ordinary_behavior" (ordinary behavior
// extraction that relies on L1 promotion until the standing surface reads
// applicability triples directly). Read-only over existing entry fields.
func classifyPatternSourceClass(st *store.State, live []string) string {
	if st == nil {
		return "ordinary_behavior"
	}
	for _, id := range live {
		e := st.Entries[id]
		if e == nil || !e.Live() {
			continue
		}
		if isUserOwned(e) || isConfirmedSeed(e) || strings.TrimSpace(e.LedgerRef) != "" || entry.IsGuardrailExempt(e) {
			return "direct_carried"
		}
	}
	return "ordinary_behavior"
}

func emitPatternPeriodicEvidenceAndSuggestion(dir, pass, period, day string, st *store.State, targetID string, evidenceIDs []string,
	summary, action string, relatedIDs, scenes []string, reason string, dedup bool) (wroteEv, wroteSug bool) {
	if strings.TrimSpace(dir) == "" || targetID == "" {
		return false, false
	}
	cites := collectPatternCitations(st, evidenceIDs)
	evID := periodicRecordID("pev", pass, period, targetID, action, strings.Join(relatedIDs, ","))
	if !dedup || !sidecarContainsID(dir, PeriodicEvidenceFile, evID) {
		evRec := PeriodicEvidenceRecord{
			ID:         evID,
			TargetID:   targetID,
			TargetKind: "pattern",
			SourceTier: SourceTierPeriodic,
			Pass:       pass,
			Period:     period,
			Day:        day,
			Summary:    summary,
			MemberIDs:  slices.Clone(evidenceIDs),
			Provenance: cites,
		}
		if appendSidecarJSONL(dir, PeriodicEvidenceFile, evRec) == nil {
			wroteEv = true
		}
	}
	if action == "" || entriesAllHistoryOnly(st, evidenceIDs) {
		return wroteEv, false
	}
	sugID := periodicRecordID("psg", pass, period, targetID, action, strings.Join(relatedIDs, ","))
	if !dedup || !sidecarContainsID(dir, PeriodicSuggestionsFile, sugID) {
		sugRec := PeriodicSuggestionRecord{
			ID:         sugID,
			TargetID:   targetID,
			TargetKind: "pattern",
			SourceTier: SourceTierPeriodic,
			Pass:       pass,
			Period:     period,
			Day:        day,
			Action:     action,
			RelatedIDs: slices.Clone(relatedIDs),
			Scenes:     slices.Clone(scenes),
			Reason:     clip(strings.TrimSpace(reason), 120),
			Provenance: cites,
		}
		if appendSidecarJSONL(dir, PeriodicSuggestionsFile, sugRec) == nil {
			wroteSug = true
		}
	}
	return wroteEv, wroteSug
}

func (r *Runner) recordShadowNewPatternBlocked(st *store.State, p *Pattern, live []string, t tally) {
	if r == nil || r.applicabilityMergeMode() != ApplicabilityMergeShadow {
		return
	}
	bypass := classifyLegacyBypassReason(st, p, live, t)
	srcClass := classifyPatternSourceClass(st, live)
	updateOverviewShadowDiff(r.StateDir, r.now(), func(d *OverviewShadowDiff) {
		d.NewPatternsBlockedTotal++
		if d.NewPatternsBlockedByLegacyBypass == nil {
			d.NewPatternsBlockedByLegacyBypass = map[string]int{}
		}
		d.NewPatternsBlockedByLegacyBypass[bypass]++
		if d.NewPatternsBlockedBySourceClass == nil {
			d.NewPatternsBlockedBySourceClass = map[string]int{}
		}
		d.NewPatternsBlockedBySourceClass[srcClass]++
	})
}

func recordShadowExistingUsedFlagged(dir string, now time.Time, count int) {
	if strings.TrimSpace(dir) == "" || count <= 0 {
		return
	}
	updateOverviewShadowDiff(dir, now, func(d *OverviewShadowDiff) {
		d.ExistingUsedPatternsFlagged += count
	})
}

func (r *Runner) recordShadowWeeklyMutationAvoided(action string, count int) {
	if r == nil || r.applicabilityMergeMode() != ApplicabilityMergeShadow || count <= 0 {
		return
	}
	updateOverviewShadowDiff(r.StateDir, r.now(), func(d *OverviewShadowDiff) {
		if d.WeeklyMutationsAvoided == nil {
			d.WeeklyMutationsAvoided = map[string]int{}
		}
		d.WeeklyMutationsAvoided[action] += count
	})
}

func (r *Runner) recordShadowMonthlyMutationAvoided(action string, count int) {
	if r == nil || r.applicabilityMergeMode() != ApplicabilityMergeShadow || count <= 0 {
		return
	}
	updateOverviewShadowDiff(r.StateDir, r.now(), func(d *OverviewShadowDiff) {
		if d.MonthlyMutationsAvoided == nil {
			d.MonthlyMutationsAvoided = map[string]int{}
		}
		d.MonthlyMutationsAvoided[action] += count
	})
}

func dayOfStamp(now string) string {
	if len(now) >= 10 {
		return now[:10]
	}
	return now
}
