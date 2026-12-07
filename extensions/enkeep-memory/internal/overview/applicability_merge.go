package overview

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	settlepkg "github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	ApplicabilityMergeOff    = "off"
	ApplicabilityMergeShadow = "shadow"
	ApplicabilityMergeOn     = "on"
	ApplicabilityMergeEnv    = "ENKEEP_APPLICABILITY_MERGE"

	PeriodicEvidenceFile    = "periodic-evidence.jsonl"
	PeriodicSuggestionsFile = "periodic-suggestions.jsonl"
	// OverviewShadowFile receives one append-only snapshot line per shadow pass
	// of this package; no other package writes it.
	OverviewShadowFile = "applicability-merge-shadow-overview.jsonl"
	SourceTierPeriodic = "periodic"

	SuggestionSingleSceneNotUniversal = "single_scene_not_universal"
	SuggestionUniversalGateUnmet      = "universal_gate_unmet"
	SuggestionPromoteUniversal        = "promote_universal"
	SuggestionScopeWidenReview        = "scope_widen_review"

	// maxPeriodicCitations caps the provenance carried by one sidecar record;
	// ProvenanceTotal keeps the full count.
	maxPeriodicCitations = 32
)

// Applicability basis flags, written on entries at birth by the curation and
// only read here. Readers match the name plus version as a prefix (a flag may
// carry a further ":<evidence ref>" suffix); applies:merged-unstated:v1 is a
// record of a merge, never a basis.
const (
	FlagStatedGlobalV1   = "applies:stated-global:v1"
	FlagBornAboutMeV1    = "applies:born-about-me:v1"
	FlagBornOnboardingV1 = "applies:born-onboarding:v1"
	FlagBornSeedGlobalV1 = "applies:born-seed-global:v1"
	FlagMergedUnstatedV1 = "applies:merged-unstated:v1"
)

var applicabilityBasisFlags = []string{FlagStatedGlobalV1, FlagBornAboutMeV1, FlagBornOnboardingV1, FlagBornSeedGlobalV1}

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

// sameTextGroupSuffix matches the "-ap<N>" suffix the curation gives a sibling
// entry that kept the same text apart because its applicability differs.
var sameTextGroupSuffix = regexp.MustCompile(`-ap[1-9][0-9]*$`)

// sameTextGroupID is the id of the same-text group an entry belongs to: its id
// without a trailing "-ap<N>". Off and shadow never create such siblings.
func sameTextGroupID(id string) string {
	return sameTextGroupSuffix.ReplaceAllString(id, "")
}

// hasFlagVersion reports whether flags holds name (name plus version) exactly or
// followed by ":<suffix>".
func hasFlagVersion(flags []string, name string) bool {
	for _, f := range flags {
		f = strings.TrimSpace(f)
		if f == name || strings.HasPrefix(f, name+":") {
			return true
		}
	}
	return false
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
	ID              string             `json:"id"`
	DedupKey        string             `json:"dedup_key"`
	TargetID        string             `json:"target_id"`
	TargetKind      string             `json:"target_kind"`
	SourceTier      string             `json:"source_tier"`
	Pass            string             `json:"pass"`
	Period          string             `json:"period"`
	Day             string             `json:"day"`
	Summary         string             `json:"summary"`
	MemberIDs       []string           `json:"member_ids,omitempty"`
	Provenance      []PeriodicCitation `json:"provenance,omitempty"`
	ProvenanceTotal int                `json:"provenance_total"`
}

// PeriodicSuggestionRecord is an append-only line in periodic-suggestions.jsonl.
type PeriodicSuggestionRecord struct {
	ID              string             `json:"id"`
	DedupKey        string             `json:"dedup_key"`
	TargetID        string             `json:"target_id"`
	TargetKind      string             `json:"target_kind"`
	SourceTier      string             `json:"source_tier"`
	Pass            string             `json:"pass"`
	Period          string             `json:"period"`
	Day             string             `json:"day"`
	Action          string             `json:"action"`
	RelatedIDs      []string           `json:"related_ids,omitempty"`
	Scenes          []string           `json:"scenes,omitempty"`
	Reason          string             `json:"reason,omitempty"`
	Provenance      []PeriodicCitation `json:"provenance,omitempty"`
	ProvenanceTotal int                `json:"provenance_total"`
}

func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func periodicRecordID(prefix string, parts ...string) string {
	return prefix + "-" + hashParts(parts...)[:12]
}

// sidecarKeys is an in-process index of the dedup keys already present in a
// sidecar file, loaded by one streaming read the first time a file is used and
// kept current by every append, so a write never rescans the file.
type sidecarKeys struct {
	mu    sync.Mutex
	files map[string]map[string]bool
}

var periodicKeys = &sidecarKeys{files: map[string]map[string]bool{}}

func (x *sidecarKeys) loadLocked(path string) map[string]bool {
	if keys, ok := x.files[path]; ok {
		return keys
	}
	keys := map[string]bool{}
	if f, err := os.Open(path); err == nil {
		rd := bufio.NewReader(f)
		for {
			line, err := rd.ReadBytes('\n')
			if len(line) > 0 {
				var rec struct {
					DedupKey string `json:"dedup_key"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.DedupKey != "" {
					keys[rec.DedupKey] = true
				}
			}
			if err != nil {
				break
			}
		}
		_ = f.Close()
	}
	x.files[path] = keys
	return keys
}

// appendOnce appends rec to dir/name unless a record with key is already there.
// It reports whether it wrote.
func (x *sidecarKeys) appendOnce(dir, name, key string, rec any) (bool, error) {
	if strings.TrimSpace(dir) == "" {
		return false, nil
	}
	path := filepath.Join(dir, name)
	x.mu.Lock()
	defer x.mu.Unlock()
	keys := x.loadLocked(path)
	if keys[key] {
		return false, nil
	}
	if err := appendSidecarJSONL(dir, name, rec); err != nil {
		return false, err
	}
	keys[key] = true
	return true, nil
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

// entriesAllHistoryOnly reports whether every known entry among ids rests only
// on history-lane evidence (members followed two levels down).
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

// onlyGlobalOrNoScope: the entry's own scopes are empty or only global.
func onlyGlobalOrNoScope(e *entry.Entry) bool {
	return !hasConcreteScope(e.Scopes)
}

// entryHasGlobalBasis reports whether the entry's global scope rests on a
// recorded basis: a basis flag written at birth, or, for an entry from before
// such flags, a birth channel that is account-wide by itself (about me,
// onboarding, a confirmed seed imported as global) with no concrete scope of its
// own. A stated-global flag is never derived; without it the entry is unknown.
// Pinning, a concrete scope next to global, a defaulted global, older prompts
// and the history lane are never a basis.
func entryHasGlobalBasis(e *entry.Entry) bool {
	if e == nil {
		return false
	}
	for _, f := range applicabilityBasisFlags {
		if hasFlagVersion(e.Flags, f) {
			return true
		}
	}
	if !onlyGlobalOrNoScope(e) || entryAllHistoryEvidence(e) {
		return false
	}
	switch e.Origin {
	case entry.SelfReport, entry.FromOnboarding:
		return true
	case entry.Seed:
		return isConfirmedSeed(e) && hasGlobalScope(e.Scopes) && !e.ScopeDefaulted
	}
	return false
}

// entryPlaceUnlimited asks the shared applicability calculation whether the
// entry's place is unlimited, telling it the global scope is a legacy default
// unless the entry has a recorded basis for it.
func entryPlaceUnlimited(e *entry.Entry) bool {
	legacyDefault := hasGlobalScope(e.Scopes) && !entryHasGlobalBasis(e)
	in := settlepkg.ApplicabilityFromEntry(e, legacyDefault, nil, nil)
	return settlepkg.ComputeApplicability(in).Place.Value == settlepkg.TriUnlimited
}

// patternHasExplicitUnlimitedPlace is true only when every live, non-history
// backing entry is unlimited in place by the shared applicability calculation
// (one entry saying "everywhere" does not make the others so). Corrections are
// not wired in yet, which keeps this strict.
func patternHasExplicitUnlimitedPlace(st *store.State, ids []string) bool {
	if st == nil {
		return false
	}
	seen := 0
	for _, id := range ids {
		e := st.Entries[id]
		if e == nil || !e.Live() || entryAllHistoryEvidence(e) {
			continue
		}
		seen++
		if !entryPlaceUnlimited(e) {
			return false
		}
	}
	return seen > 0
}

// profileCoreFactClass: every live backing entry is a fact about the user (the
// self-fact rule, or a confirmed seed of kind fact). Facts go with the person
// and skip the scene gate; anything else, or a mix, is rule-like and takes the
// tightened gate. The model's RuleType is never read here.
func profileCoreFactClass(st *store.State, live []string) bool {
	if st == nil || len(live) == 0 {
		return false
	}
	for _, id := range live {
		e := st.Entries[id]
		if e == nil {
			return false
		}
		if entry.SelfFact(e) {
			continue
		}
		if isConfirmedSeed(e) && e.Seed != nil && strings.EqualFold(strings.TrimSpace(e.Seed.Kind), "fact") {
			continue
		}
		return false
	}
	return true
}

// countScoped tallies evidence for the tightened gate: history-lane evidence
// lines are left out (history only goes into provenance), and same-text sibling
// entries count as one source.
func countScoped(st *store.State, ids []string, cutoff string) tally {
	var t tally
	add := func(list *[]string, s string) {
		if s != "" && !slices.Contains(*list, s) {
			*list = append(*list, s)
		}
	}
	groupKey := map[string]string{}
	groupSize := map[string]int{}
	for _, id := range ids {
		if e := st.Entries[id]; e != nil && e.Live() {
			groupSize[sameTextGroupID(id)]++
		}
	}
	for _, id := range ids {
		e := st.Entries[id]
		if e == nil || !e.Live() || entryAllHistoryEvidence(e) {
			continue
		}
		g := sameTextGroupID(id)
		if isUserOwned(e) {
			t.hasUserOwned = true
		}
		quoted := false
		for _, ev := range evidenceOfCurrent(st, e, cutoff) {
			x := st.Entries[ev.entry]
			if x != nil {
				for _, p := range projects(x) {
					add(&t.scenes, "p:"+p)
					add(&t.projects, p)
				}
				if x.Person != "" {
					add(&t.people, x.Person)
				}
			}
			if !ev.quoted {
				continue
			}
			quoted = true
			key := ev.key
			if groupSize[g] > 1 {
				if k, ok := groupKey[g]; ok {
					key = k
				} else {
					groupKey[g] = key
				}
			}
			add(&t.scenes, "s:"+ev.group)
			add(&t.groups, ev.group)
			add(&t.sources, key)
			add(&t.uniqueQuotes, entry.QuoteNormHash(ev.quoteKey))
			add(&t.weeks, isoWeek(ev.day))
			if ev.day > t.last {
				t.last = ev.day
			}
		}
		for _, p := range projects(e) {
			add(&t.scenes, "p:"+p)
			add(&t.projects, p)
		}
		if e.Person != "" {
			add(&t.people, e.Person)
		}
		if !quoted {
			t.unquoted++
		}
	}
	sort.Strings(t.weeks)
	return t
}

// evidenceOfCurrent is evidenceOf without history-lane lines.
func evidenceOfCurrent(st *store.State, e *entry.Entry, cutoff string) []evid {
	var out []evid
	seen := map[string]bool{}
	var walk func(x *entry.Entry, depth int)
	walk = func(x *entry.Entry, depth int) {
		if seen[x.ID] {
			return
		}
		seen[x.ID] = true
		for _, ev := range x.Evidence {
			if ev.Day == "" || cutoff != "" && ev.Day >= cutoff || ev.Era == entry.EraHistory {
				continue
			}
			q := strings.TrimSpace(st.QuoteOf(ev))
			uq := isUserQuote(st, ev)
			qk := ""
			if uq {
				qk = norm.Q(q)
			}
			out = append(out, evid{entry: x.ID, key: ev.Ref + "@" + ev.Day, day: ev.Day, group: sourceGroup(ev.Source),
				quoted: uq, self: uq && ev.Who == entry.WhoSelf, quoteKey: qk})
		}
		if depth >= 2 {
			return
		}
		for _, id := range x.Members {
			if m := st.Entries[id]; m != nil && m.Live() {
				walk(m, depth+1)
			}
		}
	}
	walk(e, 0)
	return out
}

// collectPatternCitations gathers structured evidence provenance citations for
// pattern backing entries (never raw user quotes), members followed two levels.
func collectPatternCitations(st *store.State, ids []string) []PeriodicCitation {
	if st == nil {
		return nil
	}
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
		if e == nil || visited[e.ID] {
			return
		}
		visited[e.ID] = true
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
		if depth >= 2 {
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
			return out[i].Day > out[j].Day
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
// pass the legacy gate while the tightened gate blocks it.
func classifyLegacyBypassReason(st *store.State, p *Pattern, live []string, t tally) string {
	if p == nil {
		return "other"
	}
	if p.IsProfileCore() {
		return "profile_core"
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

func entryDirectlyCarried(e *entry.Entry) bool {
	return isUserOwned(e) || isConfirmedSeed(e) || strings.TrimSpace(e.LedgerRef) != "" || entry.IsGuardrailExempt(e)
}

// classifyPatternSourceClass classifies the backing entries: "direct_carried"
// when every live one is already carried directly by the current standing
// surface (user-owned, confirmed seed, ledger-backed, guardrail-exempt),
// "ordinary_behavior" when none is, and "mixed" otherwise. Read-only.
func classifyPatternSourceClass(st *store.State, live []string) string {
	if st == nil {
		return "ordinary_behavior"
	}
	direct, ordinary := 0, 0
	for _, id := range live {
		e := st.Entries[id]
		if e == nil || !e.Live() {
			continue
		}
		if entryDirectlyCarried(e) {
			direct++
		} else {
			ordinary++
		}
	}
	switch {
	case direct > 0 && ordinary > 0:
		return "mixed"
	case direct > 0:
		return "direct_carried"
	}
	return "ordinary_behavior"
}

// periodicEmit is one evidence record and, unless suppressed, one suggestion
// for a periodic pass.
type periodicEmit struct {
	Pass, Period, Day string
	TargetID          string
	EvidenceIDs       []string
	Summary           string
	Action            string
	RelatedIDs        []string
	Scenes            []string
	Reason            string
	// SuggestBasis are the entries the suggestion rests on; when every one of
	// them is history-only the suggestion is not written (evidence still is).
	// Empty means EvidenceIDs.
	SuggestBasis []string
}

func sortedUnique(ids []string) []string {
	out := slices.Clone(ids)
	sort.Strings(out)
	return slices.Compact(out)
}

func capCitations(c []PeriodicCitation) ([]PeriodicCitation, int) {
	if len(c) > maxPeriodicCitations {
		return c[:maxPeriodicCitations], len(c)
	}
	return c, len(c)
}

// emitPeriodic writes the evidence record and suggestion of e into dir, each at
// most once per target, action and evidence set. It reports what it wrote; an
// error is returned for the caller to log.
func emitPeriodic(dir string, st *store.State, e periodicEmit) (wroteEv, wroteSug bool, err error) {
	if strings.TrimSpace(dir) == "" || e.TargetID == "" {
		return false, false, nil
	}
	evSet := strings.Join(sortedUnique(e.EvidenceIDs), ",")
	relSet := strings.Join(sortedUnique(e.RelatedIDs), ",")
	cites, total := capCitations(collectPatternCitations(st, e.EvidenceIDs))
	evKey := hashParts("pev", e.TargetID, e.Action, evSet, relSet)
	evRec := PeriodicEvidenceRecord{
		ID:              periodicRecordID("pev", e.Pass, e.Period, e.TargetID, e.Action, relSet),
		DedupKey:        evKey,
		TargetID:        e.TargetID,
		TargetKind:      "pattern",
		SourceTier:      SourceTierPeriodic,
		Pass:            e.Pass,
		Period:          e.Period,
		Day:             e.Day,
		Summary:         e.Summary,
		MemberIDs:       sortedUnique(e.EvidenceIDs),
		Provenance:      cites,
		ProvenanceTotal: total,
	}
	var errs []error
	w, werr := periodicKeys.appendOnce(dir, PeriodicEvidenceFile, evKey, evRec)
	wroteEv = w
	if werr != nil {
		errs = append(errs, werr)
	}
	basis := e.SuggestBasis
	if len(basis) == 0 {
		basis = e.EvidenceIDs
	}
	if e.Action == "" || entriesAllHistoryOnly(st, basis) {
		return wroteEv, false, errors.Join(errs...)
	}
	sceneSet := strings.Join(sortedUnique(e.Scenes), ",")
	sugKey := hashParts("psg", e.TargetID, e.Action, evSet, relSet, sceneSet)
	sugRec := PeriodicSuggestionRecord{
		ID:              periodicRecordID("psg", e.Pass, e.Period, e.TargetID, e.Action, relSet),
		DedupKey:        sugKey,
		TargetID:        e.TargetID,
		TargetKind:      "pattern",
		SourceTier:      SourceTierPeriodic,
		Pass:            e.Pass,
		Period:          e.Period,
		Day:             e.Day,
		Action:          e.Action,
		RelatedIDs:      sortedUnique(e.RelatedIDs),
		Scenes:          sortedUnique(e.Scenes),
		Reason:          clip(strings.TrimSpace(e.Reason), 160),
		Provenance:      cites,
		ProvenanceTotal: total,
	}
	w, werr = periodicKeys.appendOnce(dir, PeriodicSuggestionsFile, sugKey, sugRec)
	wroteSug = w
	if werr != nil {
		errs = append(errs, werr)
	}
	return wroteEv, wroteSug, errors.Join(errs...)
}

// emit writes e for the runner, counts what was written under counter, and
// logs a failed write.
func (r *Runner) emit(run *Run, counter string, st *store.State, e periodicEmit) {
	wroteEv, wroteSug, err := emitPeriodic(r.StateDir, st, e)
	if err != nil {
		r.logf("enkeep-memory: overview: periodic sidecar write (%s %s): %v", e.Pass, e.TargetID, err)
	}
	if run != nil && run.Counts != nil {
		if wroteEv {
			run.Counts["periodic_"+counter+"_evidence"]++
		}
		if wroteSug {
			run.Counts["periodic_"+counter+"_suggestions"]++
		}
	}
}

// gateSuggestion turns a failed tightened gate into the suggestion action.
func gateSuggestion(sg string) string {
	if sg == GateScenes {
		return SuggestionSingleSceneNotUniversal
	}
	return SuggestionUniversalGateUnmet
}

// narrowOnly keeps a used pattern's categories and source space from widening
// under on: more categories or a newly set space are kept; a lost category or a
// cleared or changed space is put back. It reports whether it put anything back.
func narrowOnly(p *Pattern, prevCats []string, prevOrigin string) bool {
	widened := false
	for _, c := range prevCats {
		if !slices.Contains(p.Categories, c) {
			p.Categories = append(p.Categories, c)
			widened = true
		}
	}
	if widened {
		sort.Strings(p.Categories)
	}
	if prevOrigin != "" && p.OriginSpace != prevOrigin {
		p.OriginSpace = prevOrigin
		widened = true
	}
	return widened
}

// withEntryBasedExemption runs fn with the model-given RuleType hidden, so
// patternIsGuardrailExempt judges a profile-core pattern by its backing entries
// only (on).
func withEntryBasedExemption(p *Pattern, fn func()) {
	rt := p.RuleType
	p.RuleType = ""
	defer func() { p.RuleType = rt }()
	fn()
}

// recountLegacyOn is the legacy recount used under on for an existing (used or
// withdrawn) pattern: old gate, entry-based guardrail exemption, and categories
// and source space that may only narrow. It reports whether a widening was
// held back.
func recountLegacyOn(st *store.State, p *Pattern, cutoff string) bool {
	prevCats, prevOrigin := slices.Clone(p.Categories), p.OriginSpace
	withEntryBasedExemption(p, func() { recount(st, p, cutoff) })
	return narrowOnly(p, prevCats, prevOrigin)
}

// overviewShadow collects one shadow pass of this package; every field is a
// set of pattern ids, so a snapshot counts patterns, never runs.
type overviewShadow struct {
	mutations map[string][]string
	// contracts are the live contracts at the start of the pass; one that ends
	// it as an ops runbook was diverted by the pass.
	contracts map[string]bool
}

func newOverviewShadow(s *State) *overviewShadow {
	x := &overviewShadow{mutations: map[string][]string{}, contracts: map[string]bool{}}
	for id, p := range s.Patterns {
		if p != nil && p.Lifecycle != Retired && p.IsContract() {
			x.contracts[id] = true
		}
	}
	return x
}

func (x *overviewShadow) avoided(action string, ids ...string) {
	if x == nil {
		return
	}
	x.mutations[action] = union(x.mutations[action], ids...)
}

// OverviewShadowSnapshot is one line of applicability-merge-shadow-overview.jsonl:
// what the tightened rules would do differently in one pass, as sets of
// pattern ids (no user text). Counts are the sizes of those sets.
type OverviewShadowSnapshot struct {
	At                     string              `json:"at"`
	Pass                   string              `json:"pass"`
	Period                 string              `json:"period,omitempty"`
	NewBlocked             []string            `json:"new_patterns_blocked,omitempty"`
	NewBlockedByBypass     map[string][]string `json:"new_patterns_blocked_by_legacy_bypass,omitempty"`
	NewBlockedBySource     map[string][]string `json:"new_patterns_blocked_by_source_class,omitempty"`
	NewPassedOldBlocked    []string            `json:"new_gate_passes_old_gate_blocks,omitempty"`
	ExistingUsedFlagged    []string            `json:"existing_used_patterns_flagged,omitempty"`
	MutationsAvoided       map[string][]string `json:"mutations_avoided,omitempty"`
	ContractToOpsRunbook   []string            `json:"contract_to_ops_runbook,omitempty"`
	ProfileCoreTypedAsRule []string            `json:"profile_core_identity_typed_as_rule,omitempty"`
	Counts                 map[string]int      `json:"counts"`
}

// shadowSnapshot compares the end state s of one pass with which patterns were
// used at its start.
func shadowSnapshot(st *store.State, s *State, startUsed map[string]bool, x *overviewShadow, pass, period, at, cutoff string) OverviewShadowSnapshot {
	snap := OverviewShadowSnapshot{At: at, Pass: pass, Period: period,
		NewBlockedByBypass: map[string][]string{}, NewBlockedBySource: map[string][]string{}, Counts: map[string]int{}}
	for _, p := range s.Sorted(nil) {
		if p.Lifecycle == Retired {
			continue
		}
		sg, _, live := evaluateScopedGate(st, p, cutoff)
		switch {
		case p.Used() && startUsed[p.ID]:
			if sg != "" {
				snap.ExistingUsedFlagged = append(snap.ExistingUsedFlagged, p.ID)
			}
		case p.Used():
			if sg != "" {
				snap.NewBlocked = append(snap.NewBlocked, p.ID)
				b := classifyLegacyBypassReason(st, p, live, count(st, live, cutoff))
				snap.NewBlockedByBypass[b] = append(snap.NewBlockedByBypass[b], p.ID)
				c := classifyPatternSourceClass(st, live)
				snap.NewBlockedBySource[c] = append(snap.NewBlockedBySource[c], p.ID)
			}
		}
		if p.Gate != "" && sg == "" {
			snap.NewPassedOldBlocked = append(snap.NewPassedOldBlocked, p.ID)
		}
		if x != nil && x.contracts[p.ID] && p.IsOpsRunbook() {
			snap.ContractToOpsRunbook = append(snap.ContractToOpsRunbook, p.ID)
		}
		if p.IsProfileCore() && strings.EqualFold(strings.TrimSpace(p.RuleType), "identity") && !profileCoreFactClass(st, live) {
			snap.ProfileCoreTypedAsRule = append(snap.ProfileCoreTypedAsRule, p.ID)
		}
	}
	if x != nil {
		if len(x.mutations) > 0 {
			snap.MutationsAvoided = map[string][]string{}
			for k, v := range x.mutations {
				snap.MutationsAvoided[k] = sortedUnique(v)
				snap.Counts["mutations_avoided_"+k] = len(snap.MutationsAvoided[k])
			}
		}
	}
	for k, v := range snap.NewBlockedByBypass {
		snap.Counts["new_blocked_by_bypass_"+k] = len(v)
	}
	for k, v := range snap.NewBlockedBySource {
		snap.Counts["new_blocked_by_source_"+k] = len(v)
	}
	snap.Counts["new_patterns_blocked"] = len(snap.NewBlocked)
	snap.Counts["new_gate_passes_old_gate_blocks"] = len(snap.NewPassedOldBlocked)
	snap.Counts["existing_used_patterns_flagged"] = len(snap.ExistingUsedFlagged)
	snap.Counts["contract_to_ops_runbook"] = len(snap.ContractToOpsRunbook)
	snap.Counts["profile_core_identity_typed_as_rule"] = len(snap.ProfileCoreTypedAsRule)
	return snap
}

// shadowLast remembers the digest of the last snapshot written per file and
// pass, so a refresh that finds nothing new does not append a copy.
var shadowLast = struct {
	mu   sync.Mutex
	last map[string]string
}{last: map[string]string{}}

func shadowDigest(snap OverviewShadowSnapshot) string {
	c := snap
	c.At, c.Period = "", ""
	b, _ := json.Marshal(c)
	return hashParts(string(b))
}

// lastShadowDigests reads the file once and returns the digest of the last
// snapshot of every pass in it.
func lastShadowDigests(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			var snap OverviewShadowSnapshot
			if json.Unmarshal(line, &snap) == nil && snap.Pass != "" {
				out[snap.Pass] = shadowDigest(snap)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return out
			}
			break
		}
	}
	return out
}

// writeOverviewShadow appends snap to the package's shadow file. onlyIfChanged
// skips a snapshot equal to the last one of the same pass (refresh).
func writeOverviewShadow(dir string, snap OverviewShadowSnapshot, onlyIfChanged bool) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	path := filepath.Join(dir, OverviewShadowFile)
	d := shadowDigest(snap)
	shadowLast.mu.Lock()
	defer shadowLast.mu.Unlock()
	if onlyIfChanged {
		key := path + "\x00" + snap.Pass
		prev, ok := shadowLast.last[key]
		if !ok {
			for pass, dg := range lastShadowDigests(path) {
				shadowLast.last[path+"\x00"+pass] = dg
			}
			prev = shadowLast.last[key]
		}
		if prev == d {
			return nil
		}
	}
	if err := appendSidecarJSONL(dir, OverviewShadowFile, snap); err != nil {
		return err
	}
	shadowLast.last[path+"\x00"+snap.Pass] = d
	return nil
}

func usedSet(s *State) map[string]bool {
	out := map[string]bool{}
	for id, p := range s.Patterns {
		if p != nil && p.Used() {
			out[id] = true
		}
	}
	return out
}

func dayOfStamp(now string) string {
	if len(now) >= 10 {
		return now[:10]
	}
	return now
}

func stampDay(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}
