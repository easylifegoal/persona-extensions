// Package exitline implements unified exit-line formatting shared by every
// memory exit (per-turn standing lines, rule ledger, overview, and portrait).
//
// It consumes pure applicability readings from internal/settle (using the
// legacy entry adapter until persisted claims are wired) and enforces the
// unified line invariants:
//   - line order: prefix + body + protected clauses (conditions, poles,
//     exceptions, side-by-side notes) + citation tail;
//   - citation tails appear only for unstated place reach and never for
//     unlimited ("everywhere") or explicitly limited reach;
//   - same-body items merge into one line: if any active item needs no
//     citation tail at the current session, the merged line carries none;
//     differing condition clauses are written side-by-side;
//   - byte-budget enforcement trims or drops the citation tail first and
//     never truncates body, conditions, exceptions, or side-by-side notes;
//     lines still over budget are omitted whole and counted for exit audit.
package exitline

import (
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// ClaimsRead switch values and environment override name shared across packages.
const (
	ClaimsReadOff    = "off"
	ClaimsReadShadow = "shadow"
	ClaimsReadOn     = "on"
	ClaimsReadEnv    = "ENKEEP_CLAIMS_READ"
)

// NormalizeClaimsRead canonicalizes raw into off | shadow | on (default off).
func NormalizeClaimsRead(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ClaimsReadShadow:
		return ClaimsReadShadow
	case ClaimsReadOn:
		return ClaimsReadOn
	default:
		return ClaimsReadOff
	}
}

// DropReason values reported on LineResult when a line is omitted.
const (
	DropEmptyBody  = "empty_body"
	DropOverBudget = "over_budget"
	DropNoSend     = "no_send"
)

// IdentityTier ranks role strength when merging same-body items within the same
// lane: Hard > Guardrail > Normal.
type IdentityTier int

const (
	IdentityNormal    IdentityTier = 0
	IdentityGuardrail IdentityTier = 1
	IdentityHard      IdentityTier = 2
)

// StatusTier ranks lifecycle strength when merging same-body items within the
// same lane (e.g. Active/Hard/Confirmed > Proposed).
type StatusTier int

const (
	StatusOther    StatusTier = 0
	StatusProposed StatusTier = 1
	StatusActive   StatusTier = 2
)

// Identity captures comparable strength for same-body primary selection across
// every exit (memsrc, ledger, overview, portrait).
type Identity struct {
	Tier   IdentityTier
	Status StatusTier
	Bucket int
}

// IdentityStronger reports whether a has strictly stronger identity than b:
// Hard > Guardrail > Normal, then Active > Proposed > Other, then Bucket rank.
func IdentityStronger(a, b Identity) bool {
	if a.Tier != b.Tier {
		return a.Tier > b.Tier
	}
	if a.Status != b.Status {
		return a.Status > b.Status
	}
	return a.Bucket > b.Bucket
}

// MergeIdentity returns the strongest combined Identity of a and b.
func MergeIdentity(a, b Identity) Identity {
	out := a
	if b.Tier > out.Tier {
		out.Tier = b.Tier
	}
	if b.Status > out.Status {
		out.Status = b.Status
	}
	if b.Bucket > out.Bucket {
		out.Bucket = b.Bucket
	}
	return out
}

// Pole is one side of a two-pole rule or pattern ("when context -> choice").
type Pole struct {
	Context string
	Choice  string
}

// Item is the unified input for one exit item across per-turn standing lines,
// rule ledger items, overview patterns, and portrait claims.
type Item struct {
	// ID identifies the source item for exit audit reporting.
	ID string
	// Lane restricts same-body merging to items sharing the same routing lane
	// or standing bucket; items in different lanes are never merged.
	Lane string
	// Identity ranks this item's strength for primary selection when merging
	// same-body items within the same Lane.
	Identity Identity
	// Prefix is an optional leading tag kept outside body normalization
	// (e.g. "[硬] ", "[界]", or a facet prefix).
	Prefix string
	// Body is the core statement (what to do, or what holds).
	Body string
	// Situation is the open-ended condition clause ("when this applies").
	Situation string
	// Exception is the open-ended exception clause ("except when ...").
	Exception string
	// ExceptionOrigin optionally states where the exception came from.
	ExceptionOrigin string
	// Poles are optional opposing context-choice pairs.
	Poles []Pole
	// SideBySideNote carries an explicit side-by-side or periodic note kept intact.
	SideBySideNote string
	// Reading is the pure applicability reading (from settle.ReadEntryClaims,
	// settle.ReadClaims, or settle.ReadClaimsMembers). When nil, no applicability
	// bounds or claims-derived citation tails are attached.
	Reading *settle.ClaimsReading
	// Corrections is the optional correction log paired with Reading, passed to
	// settle.FoldForWire when Session is nil.
	Corrections []settle.ClaimsCorrection
	// UnstatedCitations optionally provides provenance coordinates when Reading
	// is nil and the caller already knows place reach is unstated.
	UnstatedCitations []settle.Citation
	// Deadlines optionally supplies per-place deadlines computed by the caller.
	Deadlines []settle.WireDeadline
}

// Options controls unified line evaluation, merging, and formatting.
// Its zero value uses safe defaults: Chinese copy, no byte cap, hidden items
// omitted, same-body items merged, and unstated tails emitted when Session is nil.
type Options struct {
	// Session, when non-nil, evaluates readings against this session via
	// settle.MatchClaims. When nil, readings are folded session-agnostically via
	// settle.FoldForWire.
	Session *settle.SessionFacts
	// Now is the deterministic current moment (YYYY, YYYY-MM, or YYYY-MM-DD)
	// used when Session is nil.
	Now string
	// HubReincluded mirrors settle.FoldForWire's hubReincluded switch when Session is nil.
	HubReincluded bool
	// Lang chooses formatting copy: "" or "zh" (default) for Chinese, "en" for English.
	Lang string
	// MaxBytes caps the rendered UTF-8 byte length (0 disables the cap).
	// Citation tails are shortened or dropped first; protected clauses and body
	// are never truncated. Lines still exceeding MaxBytes are omitted whole and
	// counted in AuditStats.OverBudgetDropped.
	MaxBytes int
	// SuppressUnstatedTail disables citation tails in session-agnostic mode
	// (Session == nil), e.g. when a downstream renderer appends tails itself.
	SuppressUnstatedTail bool
	// KeepHidden keeps items that settle.MatchClaims or settle.FoldForWire
	// marked hidden/no-send (for audit or inspection views).
	KeepHidden bool
	// NoMergeSameBody disables grouping items with identical normalized bodies.
	NoMergeSameBody bool
}

// LineResult is the rendered line and audit metadata for one emitted or dropped item/group.
type LineResult struct {
	ID              string
	MergedIDs       []string
	Lane            string
	Identity        Identity
	Prefix          string
	Body            string
	BodyKey         string
	Text            string
	Dropped         bool
	DropReason      string
	TailTrimmed     bool
	TailDropped     bool
	Cite            bool
	Citations       []settle.Citation
	PlaceUnverified bool
	ActorUnverified bool
	FallbackReasons []string
	Inexact         []string
	Violations      []string
	NoSendReasons   []string
}

// AuditStats summarizes unified line-formatting outcomes for exit audits.
type AuditStats struct {
	Total                        int
	Emitted                      int
	OverBudgetDropped            int
	Hidden                       int
	EmptyDropped                 int
	TailTrimmed                  int
	TailDropped                  int
	MergedGroups                 int
	MergedItems                  int
	FallbackCount                int
	DroppedIDs                   []string
	UserExclusionsOver32         int            `json:"user_exclusions_over_32,omitempty"`
	UserExclusionsOver32IDs      []string       `json:"user_exclusions_over_32_ids,omitempty"`
	FoldInexactByReason          map[string]int `json:"fold_inexact_by_reason,omitempty"`
	UserPartialExclusionByReason map[string]int `json:"user_partial_exclusion_by_reason,omitempty"`
	UserPartialExclusionIDs      []string       `json:"user_partial_exclusion_ids,omitempty"`
}

// Merge adds other's counters and dropped IDs into s.
func (s *AuditStats) Merge(other AuditStats) {
	if s == nil {
		return
	}
	s.Total += other.Total
	s.Emitted += other.Emitted
	s.OverBudgetDropped += other.OverBudgetDropped
	s.Hidden += other.Hidden
	s.EmptyDropped += other.EmptyDropped
	s.TailTrimmed += other.TailTrimmed
	s.TailDropped += other.TailDropped
	s.MergedGroups += other.MergedGroups
	s.MergedItems += other.MergedItems
	s.FallbackCount += other.FallbackCount
	if len(other.DroppedIDs) > 0 {
		s.DroppedIDs = append(s.DroppedIDs, other.DroppedIDs...)
	}
	s.UserExclusionsOver32 += other.UserExclusionsOver32
	if len(other.UserExclusionsOver32IDs) > 0 {
		s.UserExclusionsOver32IDs = append(s.UserExclusionsOver32IDs, other.UserExclusionsOver32IDs...)
	}
	if len(other.FoldInexactByReason) > 0 {
		if s.FoldInexactByReason == nil {
			s.FoldInexactByReason = map[string]int{}
		}
		for k, v := range other.FoldInexactByReason {
			s.FoldInexactByReason[k] += v
		}
	}
	if len(other.UserPartialExclusionByReason) > 0 {
		if s.UserPartialExclusionByReason == nil {
			s.UserPartialExclusionByReason = map[string]int{}
		}
		for k, v := range other.UserPartialExclusionByReason {
			s.UserPartialExclusionByReason[k] += v
		}
	}
	for _, id := range other.UserPartialExclusionIDs {
		if id != "" && !slices.Contains(s.UserPartialExclusionIDs, id) {
			s.UserPartialExclusionIDs = append(s.UserPartialExclusionIDs, id)
		}
	}
}

// ClaimsContextForEntry fills entry-derived fields on a base settle.ClaimsContext
// without computing PersonFact (left to settle's own entry-level reading).
func ClaimsContextForEntry(e *entry.Entry, base settle.ClaimsContext) settle.ClaimsContext {
	ctx := base
	if e == nil {
		return ctx
	}
	if ctx.ID == "" {
		ctx.ID = e.ID
	}
	if ctx.Seed == nil {
		ctx.Seed = e.Seed
	}
	return ctx
}

// ClaimsSource supplies explicit per-entry claims resolution inputs when
// claims_read is "on": the resolved mode for this request/pass snapshot, a
// state entry lookup for two-level member expansion, the append-only
// applicability-corrections log (plus an optional O(1) group-keyed index built
// once per snapshot/pass), the same-text group key function, known project
// names, deployment main space names, and closed to-do dates.
type ClaimsSource struct {
	Mode               string
	Lookup             func(id string) *entry.Entry
	Corrections        []settle.ApplicabilityLogEvent
	CorrectionIndex    *settle.ApplicabilityCorrectionIndex
	CorrectionsLoaded  bool
	CorrectionsVersion string
	GroupOf            func(id string) string
	KnownProjects      []string
	MainSpaceNames     []string
	TodoClosed         map[string]string
}

// EffectiveMode returns the normalized claims_read mode explicitly carried on
// s ("off" when s is nil or unset). There is no process-wide fallback or
// environment read here: callers resolve the mode once via the config accessor
// and pass it explicitly on ClaimsSource.
func (s *ClaimsSource) EffectiveMode() string {
	if s == nil {
		return ClaimsReadOff
	}
	return NormalizeClaimsRead(s.Mode)
}

// Active reports whether s resolves to claims_read "on".
func (s *ClaimsSource) Active() bool {
	return s.EffectiveMode() == ClaimsReadOn
}

// WithLookup returns a ClaimsSource carrying fn as Lookup when s is non-nil
// and its Lookup is unset. When s is nil it returns nil.
func (s *ClaimsSource) WithLookup(fn func(id string) *entry.Entry) *ClaimsSource {
	if fn == nil || s == nil {
		return s
	}
	if s.Lookup != nil {
		return s
	}
	cp := *s
	cp.Lookup = fn
	return &cp
}

// ResolvedReading pairs a pure per-entry settle.ClaimsReading with the
// per-entry two-grade correction slice selected for settle.FoldForWire and an
// explicit boolean stating whether per-entry corrections were resolved.
type ResolvedReading struct {
	Reading settle.ClaimsReading
	// Corrections holds the per-entry two-grade (user vs reading)
	// applicability corrections selected for this entry/group (never a
	// page-shared slice). Nil when PerEntryCorrections is false.
	Corrections []settle.ClaimsCorrection
	// PerEntryCorrections is true if and only if claims_read resolves to "on"
	// and per-entry corrections were resolved from src (false when claims_read
	// is "off" or "shadow", or when src is nil or !src.CorrectionsLoaded).
	PerEntryCorrections bool
}

// ReadingFromEntry adapts e via the stateless legacy entry adapter (nil
// claims). Callers needing claims_read-aware reading must call
// ReadingFromEntriesResolved with an explicit ClaimsSource.
func ReadingFromEntry(e *entry.Entry, base settle.ClaimsContext) settle.ClaimsReading {
	return ReadingFromEntryWithClaims(e, nil, base)
}

// ReadingFromEntryWithClaims reads e through settle.ReadEntryClaims, using c
// when trusted and falling back to the legacy freeze otherwise.
func ReadingFromEntryWithClaims(e *entry.Entry, c *entry.Claims, base settle.ClaimsContext) settle.ClaimsReading {
	return settle.ReadEntryClaims(e, c, entry.ClaimBirthChannel(e), ClaimsContextForEntry(e, base))
}

// ReadingFromEntries adapts one or more live backing entries via the stateless
// legacy entry adapter. Callers needing claims_read-aware reading must call
// ReadingFromEntriesResolved with an explicit ClaimsSource.
func ReadingFromEntries(id string, entries []*entry.Entry, base settle.ClaimsContext) settle.ClaimsReading {
	return readingFromEntriesInternal(nil, id, entries, base, false).Reading
}

// ReadingFromEntriesResolved resolves one or more live backing entries into a
// ResolvedReading:
//   - claims_read == "off" or "shadow": runs the legacy entry adapter
//     byte-identically with base.Corrections cleared, Corrections == nil, and
//     PerEntryCorrections == false.
//   - claims_read == "on": reads persisted e.Claims, expands class/abstract
//     live members two levels deep via settle.BuildContractMembers, uses
//     settle.NormalizeMainSpaceNames, and when src != nil &&
//     src.CorrectionsLoaded selects per-entry and per-member two-grade
//     corrections via settle.SelectClaimsCorrections (setting
//     PerEntryCorrections = true). When !PerEntryCorrections, any page-wide
//     base.Corrections is cleared so Reading never carries unselected events.
func ReadingFromEntriesResolved(src *ClaimsSource, id string, entries []*entry.Entry, base settle.ClaimsContext) ResolvedReading {
	return readingFromEntriesInternal(src, id, entries, base, true)
}

func readingFromEntriesInternal(src *ClaimsSource, id string, entries []*entry.Entry, base settle.ClaimsContext, clearBaseCorrections bool) ResolvedReading {
	if clearBaseCorrections {
		base.Corrections = nil
	}
	var live []*entry.Entry
	for _, e := range entries {
		if e != nil && e.Live() {
			live = append(live, e)
		}
	}
	if len(live) == 0 {
		return ResolvedReading{Reading: settle.ClaimsReading{ID: id}}
	}
	if src.EffectiveMode() != ClaimsReadOn {
		return ResolvedReading{Reading: legacyReadingFromEntries(id, live, base)}
	}

	ctx := base
	var knownProjects []string
	seenProj := map[string]bool{}
	addProj := func(list []string) {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" || seenProj[p] {
				continue
			}
			seenProj[p] = true
			knownProjects = append(knownProjects, p)
		}
	}
	addProj(base.KnownProjects)
	if src != nil && len(src.KnownProjects) > 0 {
		addProj(src.KnownProjects)
	}
	if len(knownProjects) > 0 {
		ctx.KnownProjects = knownProjects
	}
	var mainNames []string
	mainNames = append(mainNames, base.MainSpaceNames...)
	if src != nil && len(src.MainSpaceNames) > 0 {
		mainNames = append(mainNames, src.MainSpaceNames...)
	}
	ctx.MainSpaceNames = settle.NormalizeMainSpaceNames(mainNames)
	if src != nil && len(src.TodoClosed) > 0 && len(ctx.TodoClosed) == 0 {
		ctx.TodoClosed = src.TodoClosed
	}

	perEntryCorr := src != nil && src.CorrectionsLoaded
	groupOf := settle.DefaultCorrectionGroupID
	if src != nil && src.GroupOf != nil {
		groupOf = src.GroupOf
	}
	selectCorr := func(entryID string) []settle.ClaimsCorrection {
		if !perEntryCorr {
			return nil
		}
		if src.CorrectionIndex != nil {
			return src.CorrectionIndex.Select(entryID, groupOf)
		}
		cs, _ := settle.SelectClaimsCorrections(src.Corrections, entryID, groupOf)
		return cs
	}
	var liveFn func(string) *entry.Entry
	if src != nil && src.Lookup != nil {
		liveFn = func(entryID string) *entry.Entry {
			m := src.Lookup(strings.TrimSpace(entryID))
			if m == nil || !m.Live() {
				return nil
			}
			return m
		}
	}

	// Contract flattened class/abstract + member lists so a member covered by a
	// container present in live is evaluated only under its container (inheriting
	// container exclusions) and never a second time bare.
	live = settle.ContractTopEntries(live, liveFn)

	if len(live) == 1 && (strings.TrimSpace(id) == "" || strings.TrimSpace(id) == strings.TrimSpace(live[0].ID)) {
		e := live[0]
		corrTarget := strings.TrimSpace(e.ID)
		if corrTarget == "" {
			corrTarget = strings.TrimSpace(id)
		}
		var ownCorr []settle.ClaimsCorrection
		if perEntryCorr {
			ownCorr = selectCorr(corrTarget)
			ctx.Corrections = ownCorr
		}
		entryCtx := ClaimsContextForEntry(e, ctx)
		if id != "" {
			entryCtx.ID = id
		}
		if settle.EntryIsMemberContainer(e) && liveFn != nil {
			var tops []*entry.Entry
			seen := map[string]bool{strings.TrimSpace(e.ID): true}
			for _, mid := range e.Members {
				mid = strings.TrimSpace(mid)
				if mid == "" || seen[mid] {
					continue
				}
				seen[mid] = true
				if m := liveFn(mid); m != nil {
					tops = append(tops, m)
				}
			}
			tops = settle.ContractTopEntries(tops, liveFn)
			// A class/abstract container is read exclusively from its live
			// members (never from its own entry-level fields), matching the
			// exitaudit contract even when every member is gone.
			members := settle.BuildContractMembers(tops, liveFn, selectCorr, entry.ClaimBirthChannel, true)
			return ResolvedReading{
				Reading:             settle.ReadClaimsMembers(members, entryCtx),
				Corrections:         ownCorr,
				PerEntryCorrections: perEntryCorr,
			}
		}
		return ResolvedReading{
			Reading:             settle.ReadEntryClaims(e, e.Claims, entry.ClaimBirthChannel(e), entryCtx),
			Corrections:         ownCorr,
			PerEntryCorrections: perEntryCorr,
		}
	}

	var ownCorr []settle.ClaimsCorrection
	if perEntryCorr {
		ownCorr = selectCorr(id)
		ctx.Corrections = ownCorr
	}
	ctx.ID = id
	members := settle.BuildContractMembers(live, liveFn, selectCorr, entry.ClaimBirthChannel, true)
	return ResolvedReading{
		Reading:             settle.ReadClaimsMembers(members, ctx),
		Corrections:         ownCorr,
		PerEntryCorrections: perEntryCorr,
	}
}

func legacyReadingFromEntries(id string, live []*entry.Entry, base settle.ClaimsContext) settle.ClaimsReading {
	if len(live) == 1 {
		ctx := base
		if id != "" {
			ctx.ID = id
		}
		return ReadingFromEntryWithClaims(live[0], nil, ctx)
	}
	members := make([]settle.ClaimsMember, 0, len(live))
	for _, e := range live {
		members = append(members, settle.ClaimsMember{
			Entry: e,
			Born:  entry.ClaimBirthChannel(e),
		})
	}
	ctx := base
	ctx.ID = id
	return settle.ReadClaimsMembers(members, ctx)
}

// knownLeadingTags mirrors the standing prefix tags stripped before body normalization.
var knownLeadingTags = []string{
	"[防误判]",
	"[界]",
	"[硬]",
	"[原则]",
	"[原]",
	"[契约]",
	"[契]",
	"[画像]",
	"[画]",
	"[热]",
}

// StripLeadingTag removes any known leading standing tag from s.
func StripLeadingTag(s string) string {
	s = strings.TrimSpace(s)
	for {
		stripped := false
		for _, tag := range knownLeadingTags {
			if strings.HasPrefix(s, tag) {
				s = strings.TrimSpace(strings.TrimPrefix(s, tag))
				stripped = true
				break
			}
		}
		if !stripped {
			return s
		}
	}
}

// HumanScopeLabel extracts the human-readable scope name from an internal
// scope key such as "project:orchard" or "runtime:greenhouse-cli", stripping
// internal type prefixes. Empty or "global" scopes return "".
func HumanScopeLabel(scope string) string {
	s := strings.TrimSpace(scope)
	if s == "" || strings.EqualFold(s, "global") {
		return ""
	}
	for _, pfx := range []string{"project:", "runtime:", "space:", "system:", "task:", "workspace:", "scene:"} {
		if len(s) >= len(pfx) && strings.EqualFold(s[:len(pfx)], pfx) {
			s = strings.TrimSpace(s[len(pfx):])
			break
		}
	}
	if s == "" || strings.EqualFold(s, "global") {
		return ""
	}
	return s
}

// BodyKey returns the canonical grouping key for same-body merging.
func BodyKey(body string) string {
	return norm.Q(StripLeadingTag(cleanText(body)))
}

// FormatLine formats a single Item through the unified formatting pipeline.
func FormatLine(item Item, opts Options) LineResult {
	res, _ := FormatLines([]Item{item}, opts)
	if len(res) == 0 {
		return LineResult{ID: item.ID, Dropped: true, DropReason: DropEmptyBody}
	}
	return res[0]
}

// FormatLines evaluates, merges same-body items, and formats a sequence of Items
// using the unified exit-line rules, returning per-line results and audit stats.
func FormatLines(items []Item, opts Options) ([]LineResult, AuditStats) {
	var stats AuditStats
	if len(items) == 0 {
		return nil, stats
	}

	type bucket struct {
		lane  string
		key   string
		items []Item
	}
	var buckets []bucket
	byKey := make(map[string]int, len(items))

	for _, it := range items {
		stats.Total++
		lane := strings.TrimSpace(it.Lane)
		key := BodyKey(it.Body)
		if key == "" {
			buckets = append(buckets, bucket{lane: lane, key: "", items: []Item{it}})
			continue
		}
		if opts.NoMergeSameBody {
			buckets = append(buckets, bucket{lane: lane, key: key, items: []Item{it}})
			continue
		}
		groupKey := lane + "\x1f" + key
		if idx, ok := byKey[groupKey]; ok {
			buckets[idx].items = append(buckets[idx].items, it)
		} else {
			byKey[groupKey] = len(buckets)
			buckets = append(buckets, bucket{lane: lane, key: key, items: []Item{it}})
		}
	}

	results := make([]LineResult, 0, len(buckets))
	for _, b := range buckets {
		if b.key == "" {
			it := b.items[0]
			r := LineResult{
				ID:         it.ID,
				MergedIDs:  nonEmptyIDs(b.items),
				Lane:       b.lane,
				Identity:   it.Identity,
				Dropped:    true,
				DropReason: DropEmptyBody,
			}
			stats.EmptyDropped++
			results = append(results, r)
			continue
		}
		r := formatBucket(b.lane, b.key, b.items, opts)
		if len(b.items) > 1 {
			stats.MergedGroups++
			stats.MergedItems += len(b.items)
		}
		if len(r.FallbackReasons) > 0 {
			stats.FallbackCount++
		}
		if len(r.Inexact) > 0 {
			if stats.FoldInexactByReason == nil {
				stats.FoldInexactByReason = map[string]int{}
			}
			for _, reason := range r.Inexact {
				stats.FoldInexactByReason[reason]++
			}
		}
		if slices.Contains(r.NoSendReasons, settle.FoldNoSendUserExclusionsOver32) {
			stats.UserExclusionsOver32++
			stats.UserExclusionsOver32IDs = append(stats.UserExclusionsOver32IDs, dropAuditIDs(r)...)
		}
		switch {
		case !r.Dropped:
			stats.Emitted++
			if r.TailTrimmed {
				stats.TailTrimmed++
			}
			if r.TailDropped {
				stats.TailDropped++
			}
		case r.DropReason == DropOverBudget:
			stats.OverBudgetDropped++
			stats.DroppedIDs = append(stats.DroppedIDs, dropAuditIDs(r)...)
		case r.DropReason == DropEmptyBody:
			stats.EmptyDropped++
		default:
			stats.Hidden++
		}
		results = append(results, r)
	}
	return results, stats
}

type evaluatedItem struct {
	item            Item
	active          bool
	hideReason      string
	citeKnown       bool
	needsCite       bool
	citations       []settle.Citation
	placeUnverified bool
	actorUnverified bool
	fallback        string
	inexact         []string
	violations      []string
	noSendReason    string
	variants        []conditionVariant
}

type conditionVariant struct {
	places          []string
	excludedPlaces  []string
	reincluded      []string
	actors          []string
	excludedActors  []string
	timeBounds      []string
	roughTime       []string
	situation       string
	poles           []Pole
	exception       string
	exceptionOrigin string
	unconditional   bool
}

func formatBucket(lane, bodyKey string, items []Item, opts Options) LineResult {
	lang := normalizeLang(opts.Lang)
	evals := make([]evaluatedItem, 0, len(items))
	var active []evaluatedItem
	firstHide := ""

	for _, it := range items {
		ev := evaluateItem(it, opts, lang)
		evals = append(evals, ev)
		if ev.active {
			active = append(active, ev)
		} else if firstHide == "" && ev.hideReason != "" {
			firstHide = ev.hideReason
		}
	}

	res := LineResult{
		ID:        firstNonEmptyID(items),
		MergedIDs: nonEmptyIDs(items),
		Lane:      lane,
		BodyKey:   bodyKey,
	}
	res.FallbackReasons = collectFallbacks(evals)
	res.Inexact = collectInexact(evals)
	res.Violations = collectViolations(evals)
	res.NoSendReasons = collectNoSendReasons(evals)

	if len(active) == 0 {
		res.Dropped = true
		if firstHide == "" {
			firstHide = DropNoSend
		}
		res.DropReason = firstHide
		return res
	}

	// Pick the primary active item by strongest Identity (Hard > Guardrail > Normal,
	// Active > Proposed, then Bucket priority), keeping first appearance on ties.
	bestIdx := 0
	mergedID := active[0].item.Identity
	for i := 1; i < len(active); i++ {
		mergedID = MergeIdentity(mergedID, active[i].item.Identity)
		if IdentityStronger(active[i].item.Identity, active[bestIdx].item.Identity) {
			bestIdx = i
		}
	}
	res.Identity = mergedID
	if id := strings.TrimSpace(active[bestIdx].item.ID); id != "" {
		res.ID = id
	} else {
		res.ID = firstActiveID(active, res.ID)
	}

	// Pick display prefix (strongest identity / highest prefix priority) and body.
	prefix := active[bestIdx].item.Prefix
	body := cleanText(active[bestIdx].item.Body)
	for _, ev := range active {
		prefix = preferredPrefix(prefix, ev.item.Prefix)
		if body == "" {
			body = cleanText(ev.item.Body)
		}
	}
	// Avoid duplicating a leading tag if Prefix already provides one and Body begins with it.
	if prefix != "" && strings.HasPrefix(body, strings.TrimSpace(prefix)) {
		body = strings.TrimSpace(strings.TrimPrefix(body, strings.TrimSpace(prefix)))
	}
	if body == "" {
		res.Dropped = true
		res.DropReason = DropEmptyBody
		return res
	}
	res.Prefix = prefix
	res.Body = body

	// Same-body citation rule: only active items with a known reading (or explicit
	// unstated citations) vote on citation suppression. If ANY such item does not
	// need a citation tail at this session, the merged line carries NO citation tail.
	// Items with neither Reading nor UnstatedCitations abstain instead of suppressing.
	hasKnownCite := false
	anyKnownNoCite := false
	var mergedCitations []settle.Citation
	var sideNotes []string
	seenSideNotes := map[string]bool{}
	var allVariants []conditionVariant

	for _, ev := range active {
		if ev.citeKnown {
			hasKnownCite = true
			if !ev.needsCite {
				anyKnownNoCite = true
			}
		}
		if ev.placeUnverified {
			res.PlaceUnverified = true
		}
		if ev.actorUnverified {
			res.ActorUnverified = true
		}
		mergedCitations = append(mergedCitations, ev.citations...)
		if sn := cleanText(ev.item.SideBySideNote); sn != "" {
			k := norm.Q(sn)
			if k != "" && !seenSideNotes[k] {
				seenSideNotes[k] = true
				sideNotes = append(sideNotes, sn)
			}
		}
		allVariants = append(allVariants, ev.variants...)
	}

	if hasKnownCite && !anyKnownNoCite {
		mergedCitations = dedupSortCitations(mergedCitations)
		if len(mergedCitations) > 0 {
			res.Cite = true
			res.Citations = mergedCitations
		}
	}

	protected := renderProtectedBlock(body, allVariants, sideNotes, res.PlaceUnverified, res.ActorUnverified, lang)
	core := prefix + body + protected

	var citeParts []string
	if res.Cite {
		citeParts = renderCitationParts(res.Citations)
	}
	fullTail := formatCitationTail(citeParts, false, lang)

	if opts.MaxBytes <= 0 || len(core)+len(fullTail) <= opts.MaxBytes {
		res.Text = core + fullTail
		return res
	}

	// Over MaxBytes: trim or drop citation tail first; NEVER truncate core.
	if fullTail != "" {
		if len(core) <= opts.MaxBytes {
			if shortTail := fitCitationTail(citeParts, opts.MaxBytes-len(core), lang); shortTail != "" {
				res.Text = core + shortTail
				res.TailTrimmed = true
				return res
			}
			res.Text = core
			res.TailDropped = true
			return res
		}
		res.TailDropped = true
	}

	// Core itself exceeds MaxBytes even without a tail: omit the whole line.
	res.Dropped = true
	res.DropReason = DropOverBudget
	res.Text = ""
	return res
}

func evaluateItem(it Item, opts Options, lang string) evaluatedItem {
	ev := evaluatedItem{item: it, active: true}
	sit := cleanText(it.Situation)
	exc := cleanText(it.Exception)
	excOrigin := cleanText(it.ExceptionOrigin)
	poles := cleanPoles(it.Poles)

	if it.Reading == nil || (opts.Session == nil && len(it.Reading.Groups) == 0) {
		if it.Reading != nil {
			ev.fallback = it.Reading.Fallback
		}
		if len(it.UnstatedCitations) > 0 {
			ev.citeKnown = true
			if !opts.SuppressUnstatedTail {
				ev.needsCite = true
				ev.citations = dedupSortCitations(it.UnstatedCitations)
			}
		}
		v := conditionVariant{
			timeBounds:      formatWireDeadlines(it.Deadlines, lang),
			situation:       sit,
			poles:           poles,
			exception:       exc,
			exceptionOrigin: excOrigin,
		}
		v.unconditional = variantIsEmpty(v)
		ev.variants = []conditionVariant{v}
		return ev
	}

	r := *it.Reading
	ev.fallback = r.Fallback
	if len(r.Groups) > 0 || len(it.UnstatedCitations) > 0 {
		ev.citeKnown = true
	}

	if opts.Session != nil {
		mr := settle.MatchClaims(r, *opts.Session)
		if !mr.Shown {
			ev.hideReason = string(mr.Reason)
			if !opts.KeepHidden {
				ev.active = false
				return ev
			}
		}
		ev.needsCite = mr.Cite
		if mr.Cite {
			ev.citations = dedupSortCitations(mr.Citations)
		}
		ev.placeUnverified = mr.PlaceUnverified
		ev.actorUnverified = mr.ActorUnverified

		// Collect condition variants from the groups that count at this session.
		for _, g := range r.Groups {
			gm := settle.Match(g.App, *opts.Session)
			if !gm.Shown && !opts.KeepHidden {
				continue
			}
			v := variantFromGroup(g, nil, sit, poles, exc, excOrigin, lang)
			ev.variants = append(ev.variants, v)
		}
		if len(ev.variants) == 0 {
			v := conditionVariant{
				timeBounds:      formatWireDeadlines(it.Deadlines, lang),
				situation:       sit,
				poles:           poles,
				exception:       exc,
				exceptionOrigin: excOrigin,
			}
			v.unconditional = variantIsEmpty(v)
			ev.variants = []conditionVariant{v}
		}
		return ev
	}

	// Session-agnostic mode: fold via settle.FoldForWire.
	wire := settle.FoldForWire(r, it.Corrections, opts.Now, opts.HubReincluded)
	ev.inexact = append([]string(nil), wire.Inexact...)
	ev.violations = append([]string(nil), wire.Violations...)
	ev.noSendReason = wire.NoSendReason
	if wire.NoSend {
		ev.hideReason = DropNoSend
		if !opts.KeepHidden {
			ev.active = false
			return ev
		}
	}
	if opts.Now != "" && wireWindowExpired(wire.When, opts.Now) {
		ev.hideReason = string(settle.HideExpired)
		if !opts.KeepHidden {
			ev.active = false
			return ev
		}
	}

	// Citation tail ONLY when folded where-mode is unstated (never any/unlimited or limited).
	if wire.Where.Mode == settle.WireModeUnstated && !opts.SuppressUnstatedTail {
		cites := collectUnstatedCitations(r)
		if len(cites) == 0 && len(it.UnstatedCitations) > 0 {
			cites = dedupSortCitations(it.UnstatedCitations)
		}
		if len(cites) > 0 {
			ev.needsCite = true
			ev.citations = cites
		}
	}

	liveGroups := liveClaimGroups(r)
	for _, g := range liveGroups {
		if g.App.Place.SystemUnknown {
			ev.placeUnverified = true
		}
		v := variantFromGroup(g, it.Deadlines, sit, poles, exc, excOrigin, lang)
		ev.variants = append(ev.variants, v)
	}
	if len(ev.variants) == 0 {
		dls := wire.Deadlines
		if len(it.Deadlines) > 0 {
			dls = it.Deadlines
		}
		v := conditionVariant{
			timeBounds:      formatWireDeadlines(dls, lang),
			situation:       sit,
			poles:           poles,
			exception:       exc,
			exceptionOrigin: excOrigin,
		}
		v.unconditional = variantIsEmpty(v)
		ev.variants = []conditionVariant{v}
	}
	return ev
}

func liveClaimGroups(r settle.ClaimsReading) []settle.ClaimGroupReading {
	out := make([]settle.ClaimGroupReading, 0, len(r.Groups))
	for _, g := range r.Groups {
		if g.App.Place.ExcludeAll && len(g.App.Place.WidenedTo) == 0 {
			continue
		}
		if g.App.Actor.ExcludeAll && len(g.App.Actor.WidenedTo) == 0 {
			continue
		}
		out = append(out, g)
	}
	return out
}

func collectUnstatedCitations(r settle.ClaimsReading) []settle.Citation {
	var out []settle.Citation
	for _, g := range liveClaimGroups(r) {
		if g.App.Place.Value != settle.TriUnstated && !g.App.Place.SystemUnknown {
			continue
		}
		if len(g.App.Citations) > 0 {
			out = append(out, g.App.Citations...)
			continue
		}
		for _, p := range g.App.Place.UsedAt {
			if placeIsEmpty(p) {
				continue
			}
			out = append(out, settle.Citation{System: p.System, Place: p})
		}
	}
	return dedupSortCitations(out)
}

func wireWindowExpired(w settle.WireWhen, now string) bool {
	if w.Mode != settle.WireModeLimited || w.End == nil {
		return false
	}
	if strings.TrimSpace(w.End.Event) != "" || strings.TrimSpace(w.End.Date) == "" {
		return false
	}
	vt := &entry.ValidTime{F: strings.TrimSpace(w.Start), T: strings.TrimSpace(w.End.Date)}
	return !settle.Valid(vt, settle.TimePoint(strings.TrimSpace(now)))
}

func variantFromGroup(
	g settle.ClaimGroupReading,
	deadlines []settle.WireDeadline,
	itemSit string,
	itemPoles []Pole,
	itemExc string,
	itemExcOrigin string,
	lang string,
) conditionVariant {
	v := conditionVariant{
		poles:           itemPoles,
		exceptionOrigin: itemExcOrigin,
	}

	if g.App.Place.Value == settle.TriLimited {
		for _, p := range g.App.Place.LimitedTo {
			if lbl := formatPlace(p, lang); lbl != "" {
				v.places = appendUniqueStr(v.places, lbl)
			}
		}
	}
	for _, p := range g.App.Place.NotApplicableAt {
		if lbl := formatPlace(p, lang); lbl != "" {
			v.excludedPlaces = appendUniqueStr(v.excludedPlaces, lbl)
		}
	}
	if len(v.excludedPlaces) > 0 {
		for _, p := range g.App.Place.WidenedTo {
			if lbl := formatPlace(p, lang); lbl != "" {
				v.reincluded = appendUniqueStr(v.reincluded, lbl)
			}
		}
	}

	if g.App.Actor.Value == settle.TriLimited {
		for _, a := range g.App.Actor.LimitedTo {
			if lbl := formatActor(a, lang); lbl != "" {
				v.actors = appendUniqueStr(v.actors, lbl)
			}
		}
	}
	for _, a := range g.App.Actor.Excluded {
		if lbl := formatActor(a, lang); lbl != "" {
			v.excludedActors = appendUniqueStr(v.excludedActors, lbl)
		}
	}

	if tb := formatTimeApplicability(g.App.Time, lang); tb != "" {
		v.timeBounds = appendUniqueStr(v.timeBounds, tb)
	}
	for _, dl := range formatWireDeadlines(deadlines, lang) {
		v.timeBounds = appendUniqueStr(v.timeBounds, dl)
	}
	if rh := formatRoughHorizon(g.App.Time.RoughHorizon, lang); rh != "" {
		v.roughTime = appendUniqueStr(v.roughTime, rh)
	}
	if se := formatSeedExpiring(g.App.Time.SeedExpiring, lang); se != "" {
		v.roughTime = appendUniqueStr(v.roughTime, se)
	}

	v.situation = combineUniqueText(cleanText(g.Group.Sit), itemSit, lang)
	v.exception = combineUniqueText(cleanText(g.Group.Exc), itemExc, lang)
	v.unconditional = variantIsEmpty(v)
	return v
}

func variantIsEmpty(v conditionVariant) bool {
	return len(v.places) == 0 &&
		len(v.excludedPlaces) == 0 &&
		len(v.actors) == 0 &&
		len(v.excludedActors) == 0 &&
		len(v.timeBounds) == 0 &&
		len(v.roughTime) == 0 &&
		v.situation == "" &&
		len(v.poles) == 0 &&
		v.exception == ""
}

func renderProtectedBlock(
	body string,
	rawVariants []conditionVariant,
	sideNotes []string,
	placeUnverified bool,
	actorUnverified bool,
	lang string,
) string {
	var conditional []conditionVariant
	seenVar := map[string]bool{}
	hasUnconditional := false

	for _, v := range rawVariants {
		// Suppress exact exception duplicate only when body already embeds an explicit exception cue + text.
		if v.exception != "" && bodyAlreadyContainsException(body, v.exception) {
			v.exception = ""
		}
		if variantIsEmpty(v) {
			hasUnconditional = true
			continue
		}
		k := variantKey(v)
		if seenVar[k] {
			continue
		}
		seenVar[k] = true
		conditional = append(conditional, v)
	}

	var sections []string
	switch len(conditional) {
	case 0:
		// No condition/exception clauses.
	case 1:
		v := conditional[0]
		if hasUnconditional {
			// One unconditional active claim alongside one conditional variant: keep both visible side-by-side.
			generalLbl := "通用"
			appliesLbl := "适用："
			barSep := " ｜ "
			if lang == "en" {
				generalLbl = "general"
				appliesLbl = "Applies: "
				barSep = " | "
			}
			compact := renderVariantCompact(v, lang)
			if compact != "" {
				sections = append(sections, appliesLbl+generalLbl+barSep+compact)
			}
		} else {
			sections = append(sections, renderSingleVariantSections(v, lang)...)
		}
	default:
		// Multiple differing condition variants on the same body: render side-by-side without losing pairings.
		branches := make([]string, 0, len(conditional)+1)
		if hasUnconditional {
			if lang == "en" {
				branches = append(branches, "general")
			} else {
				branches = append(branches, "通用")
			}
		}
		allOnlyException := !hasUnconditional
		for _, v := range conditional {
			if len(v.places) > 0 || len(v.excludedPlaces) > 0 || len(v.actors) > 0 || len(v.excludedActors) > 0 ||
				len(v.timeBounds) > 0 || len(v.roughTime) > 0 || v.situation != "" || len(v.poles) > 0 {
				allOnlyException = false
				break
			}
		}
		if allOnlyException {
			for _, v := range conditional {
				branches = append(branches, formatExceptionText(v.exception, v.exceptionOrigin, lang))
			}
			if lang == "en" {
				sections = append(sections, "Except: "+strings.Join(branches, " | "))
			} else {
				sections = append(sections, "例外："+strings.Join(branches, " ｜ "))
			}
		} else {
			for _, v := range conditional {
				if c := renderVariantCompact(v, lang); c != "" {
					branches = append(branches, c)
				}
			}
			if len(branches) > 0 {
				if lang == "en" {
					sections = append(sections, "Applies: "+strings.Join(branches, " | "))
				} else {
					sections = append(sections, "适用："+strings.Join(branches, " ｜ "))
				}
			}
		}
	}

	if len(sideNotes) > 0 {
		if lang == "en" {
			sections = append(sections, "Note: "+strings.Join(sideNotes, "; "))
		} else {
			sections = append(sections, "并排："+strings.Join(sideNotes, "；"))
		}
	}

	if placeUnverified {
		if lang == "en" {
			sections = append(sections, "scope unverified")
		} else {
			sections = append(sections, "适用范围待核实")
		}
	}
	if actorUnverified {
		if lang == "en" {
			sections = append(sections, "actor unverified")
		} else {
			sections = append(sections, "适用对象待核实")
		}
	}

	if len(sections) == 0 {
		return ""
	}
	if lang == "en" {
		return " (" + strings.Join(sections, "; ") + ")"
	}
	return "（" + strings.Join(sections, "；") + "）"
}

func renderSingleVariantSections(v conditionVariant, lang string) []string {
	var sections []string
	applies := renderAppliesParts(v, lang)
	if len(applies) > 0 {
		if lang == "en" {
			sections = append(sections, "Applies: "+strings.Join(applies, ", "))
		} else {
			sections = append(sections, "适用："+strings.Join(applies, "，"))
		}
	}
	if len(v.poles) > 0 {
		pt := renderPoles(v.poles, lang)
		if pt != "" {
			if lang == "en" {
				sections = append(sections, "Poles: "+pt)
			} else {
				sections = append(sections, "两端："+pt)
			}
		}
	}
	if v.exception != "" {
		ex := formatExceptionText(v.exception, v.exceptionOrigin, lang)
		if lang == "en" {
			sections = append(sections, "Except: "+ex)
		} else {
			sections = append(sections, "例外："+ex)
		}
	}
	return sections
}

func renderVariantCompact(v conditionVariant, lang string) string {
	parts := renderAppliesParts(v, lang)
	if len(v.poles) > 0 {
		if pt := renderPoles(v.poles, lang); pt != "" {
			if lang == "en" {
				parts = append(parts, "poles: "+pt)
			} else {
				parts = append(parts, "两端："+pt)
			}
		}
	}
	if v.exception != "" {
		ex := formatExceptionText(v.exception, v.exceptionOrigin, lang)
		if lang == "en" {
			parts = append(parts, "except: "+ex)
		} else {
			parts = append(parts, "例外："+ex)
		}
	}
	if lang == "en" {
		return strings.Join(parts, ", ")
	}
	return strings.Join(parts, "，")
}

func renderAppliesParts(v conditionVariant, lang string) []string {
	var parts []string
	if len(v.places) > 0 {
		if lang == "en" {
			parts = append(parts, "only in "+strings.Join(v.places, ", "))
		} else {
			parts = append(parts, "仅限"+strings.Join(v.places, "、"))
		}
	}
	if len(v.excludedPlaces) > 0 {
		if lang == "en" {
			s := "not in " + strings.Join(v.excludedPlaces, ", ")
			if len(v.reincluded) > 0 {
				s += " (re-included: " + strings.Join(v.reincluded, ", ") + ")"
			}
			parts = append(parts, s)
		} else {
			s := "不适用于" + strings.Join(v.excludedPlaces, "、")
			if len(v.reincluded) > 0 {
				s += "（其中" + strings.Join(v.reincluded, "、") + "仍适用）"
			}
			parts = append(parts, s)
		}
	}
	if len(v.actors) > 0 {
		if lang == "en" {
			parts = append(parts, "for "+strings.Join(v.actors, ", "))
		} else {
			parts = append(parts, "仅限"+strings.Join(v.actors, "、"))
		}
	}
	if len(v.excludedActors) > 0 {
		if lang == "en" {
			parts = append(parts, "not for "+strings.Join(v.excludedActors, ", "))
		} else {
			parts = append(parts, "不用于"+strings.Join(v.excludedActors, "、"))
		}
	}
	parts = append(parts, v.timeBounds...)
	parts = append(parts, v.roughTime...)
	if v.situation != "" {
		parts = append(parts, v.situation)
	}
	return parts
}

func renderPoles(ps []Pole, lang string) string {
	var parts []string
	for _, p := range ps {
		if lang == "en" {
			parts = append(parts, p.Context+" -> "+p.Choice)
		} else {
			parts = append(parts, p.Context+"时→"+p.Choice)
		}
	}
	if lang == "en" {
		return strings.Join(parts, "; ")
	}
	return strings.Join(parts, "；")
}

func formatExceptionText(exc, origin, lang string) string {
	if origin == "" {
		return exc
	}
	if lang == "en" {
		return exc + " [from " + origin + "]"
	}
	return exc + "〔此例外出自" + origin + "〕"
}

func variantKey(v conditionVariant) string {
	var b strings.Builder
	writeSlice := func(xs []string) {
		for _, x := range xs {
			b.WriteString(norm.Q(x))
			b.WriteByte(',')
		}
		b.WriteByte('\x1f')
	}
	writeSlice(v.places)
	writeSlice(v.excludedPlaces)
	writeSlice(v.reincluded)
	writeSlice(v.actors)
	writeSlice(v.excludedActors)
	writeSlice(v.timeBounds)
	writeSlice(v.roughTime)
	b.WriteString(norm.Q(v.situation))
	b.WriteByte('\x1f')
	for _, p := range v.poles {
		b.WriteString(norm.Q(p.Context))
		b.WriteByte('=')
		b.WriteString(norm.Q(p.Choice))
		b.WriteByte(';')
	}
	b.WriteByte('\x1f')
	b.WriteString(norm.Q(v.exception))
	b.WriteByte('\x1f')
	b.WriteString(norm.Q(v.exceptionOrigin))
	return b.String()
}

func bodyAlreadyContainsException(body, exc string) bool {
	qBody, qExc := norm.Q(body), norm.Q(exc)
	if qExc == "" {
		return false
	}
	if qBody == qExc {
		return true
	}
	// Only suppress when the exception text directly follows a cue word (or
	// directly precedes "除外") and ends on a clause boundary. If ambiguous,
	// keep the exception intact so no genuine exception is ever dropped.
	lowerBody := strings.ToLower(cleanText(body))
	lowerExc := strings.ToLower(cleanText(exc))
	if lowerExc == "" {
		return false
	}
	if excMatchesAfterCue(lowerBody, lowerExc) {
		return true
	}
	if !strings.HasSuffix(lowerExc, "除外") && excMatchesBeforeSuffix(lowerBody, lowerExc, "除外") {
		return true
	}
	return false
}

func isClauseBoundary(r rune) bool {
	switch r {
	case ' ', '\t', '。', '.', '，', ',', '；', ';', '）', ')', ']', '】', '〕', '!', '！':
		return true
	}
	return false
}

func isCueJoiner(r rune) bool {
	switch r {
	case ' ', '\t', ':', '：', '(', '（':
		return true
	}
	return false
}

func excMatchesAfterCue(lowerBody, lowerExc string) bool {
	cues := []string{"例外", "除非", "except", "unless"}
	for _, cue := range cues {
		search := lowerBody
		for {
			idx := strings.Index(search, cue)
			if idx < 0 {
				break
			}
			rest := search[idx+len(cue):]
			for len(rest) > 0 {
				r, sz := utf8.DecodeRuneInString(rest)
				if !isCueJoiner(r) {
					break
				}
				rest = rest[sz:]
			}
			if strings.HasPrefix(rest, lowerExc) {
				after := rest[len(lowerExc):]
				if after == "" {
					return true
				}
				r, _ := utf8.DecodeRuneInString(after)
				if isClauseBoundary(r) {
					return true
				}
			}
			search = search[idx+len(cue):]
		}
	}
	return false
}

func excMatchesBeforeSuffix(lowerBody, lowerExc, suffix string) bool {
	target := lowerExc + suffix
	search := lowerBody
	for {
		idx := strings.Index(search, target)
		if idx < 0 {
			return false
		}
		startOK := idx == 0
		if !startOK {
			r, _ := utf8.DecodeLastRuneInString(search[:idx])
			startOK = isClauseBoundary(r) || r == '（' || r == '(' || r == '：' || r == ':'
		}
		after := search[idx+len(target):]
		endOK := after == ""
		if !endOK {
			r, _ := utf8.DecodeRuneInString(after)
			endOK = isClauseBoundary(r)
		}
		if startOK && endOK {
			return true
		}
		search = search[idx+len(target):]
	}
}

func formatPlace(p settle.Place, lang string) string {
	sys := strings.TrimSpace(p.System)
	sp := strings.TrimSpace(p.Space)
	pr := strings.TrimSpace(p.Project)
	tk := strings.TrimSpace(p.Task)
	if strings.ContainsRune(sp, '\x00') || strings.ContainsRune(pr, '\x00') || strings.ContainsRune(tk, '\x00') {
		return ""
	}
	var parts []string
	if sys != "" && !strings.EqualFold(sys, settle.SystemPersona) {
		parts = append(parts, sys)
	}
	if sp != "" {
		parts = append(parts, sp)
	}
	if pr != "" {
		parts = append(parts, pr)
	}
	if tk != "" {
		parts = append(parts, tk)
	}
	if len(parts) == 0 && sys != "" {
		if strings.EqualFold(sys, settle.SystemPersona) {
			if lang == "en" {
				return "current system"
			}
			return "当前系统"
		}
		return sys
	}
	return strings.Join(parts, " / ")
}

func formatActor(r settle.ActorRole, lang string) string {
	switch r {
	case settle.ActorMain:
		if lang == "en" {
			return "main"
		}
		return "主对话"
	case settle.ActorLeader:
		if lang == "en" {
			return "leader"
		}
		return "方向主管"
	case settle.ActorWorker:
		if lang == "en" {
			return "worker"
		}
		return "执行助手"
	case settle.ActorBackground:
		if lang == "en" {
			return "background"
		}
		return "后台任务"
	default:
		return strings.TrimSpace(string(r))
	}
}

func formatTimeApplicability(t settle.TimeApplicability, lang string) string {
	var start, endDate, todoID string
	if t.Vt != nil {
		start = strings.TrimSpace(t.Vt.F)
		endDate = strings.TrimSpace(t.Vt.T)
	}
	if t.TodoEnd != nil {
		if c := strings.TrimSpace(t.TodoEnd.ResolvedAt); c != "" {
			if endDate == "" || c < endDate {
				endDate = c
			}
		} else if id := strings.TrimSpace(t.TodoEnd.TodoID); id != "" {
			todoID = id
		}
	}
	return formatWindowText(start, endDate, todoID, lang)
}

func formatWireDeadlines(dls []settle.WireDeadline, lang string) []string {
	if len(dls) == 0 {
		return nil
	}
	var out []string
	for _, dl := range dls {
		pl := formatPlace(dl.Place, lang)
		if pl == "" {
			continue
		}
		var endDate, todoID string
		if dl.When.End != nil {
			endDate = strings.TrimSpace(dl.When.End.Date)
			if dl.When.End.Event == "todo_closed" {
				todoID = strings.TrimSpace(dl.When.End.Ref)
			}
		}
		wt := formatWindowText(strings.TrimSpace(dl.When.Start), endDate, todoID, lang)
		if wt == "" {
			continue
		}
		if lang == "en" {
			out = appendUniqueStr(out, pl+": "+wt)
		} else {
			out = appendUniqueStr(out, pl+"："+wt)
		}
	}
	return out
}

func formatWindowText(start, endDate, todoID, lang string) string {
	var parts []string
	switch {
	case start != "" && endDate != "":
		if lang == "en" {
			parts = append(parts, start+" to "+endDate)
		} else {
			parts = append(parts, start+"至"+endDate+"前")
		}
	case start != "":
		if lang == "en" {
			parts = append(parts, "from "+start)
		} else {
			parts = append(parts, start+"起")
		}
	case endDate != "":
		if lang == "en" {
			parts = append(parts, "until "+endDate)
		} else {
			parts = append(parts, "截至"+endDate+"前")
		}
	}
	if todoID != "" {
		if lang == "en" {
			parts = append(parts, "until to-do "+todoID+" closes")
		} else {
			parts = append(parts, "至待办"+todoID+"关闭")
		}
	}
	if lang == "en" {
		return strings.Join(parts, ", ")
	}
	return strings.Join(parts, "，")
}

func formatRoughHorizon(h, lang string) string {
	switch strings.TrimSpace(h) {
	case entry.HorizonDays:
		if lang == "en" {
			return "rough duration: days"
		}
		return "短期（数天）"
	case entry.HorizonWeeks:
		if lang == "en" {
			return "rough duration: weeks"
		}
		return "短期（数周）"
	case entry.HorizonMonths:
		if lang == "en" {
			return "rough duration: months"
		}
		return "阶段性（数月）"
	default:
		return ""
	}
}

func formatSeedExpiring(marker, lang string) string {
	switch strings.ToLower(strings.TrimSpace(marker)) {
	case "recent":
		if lang == "en" {
			return "seed timing: recent"
		}
		return "导入时效：近期"
	case "role":
		if lang == "en" {
			return "seed timing: role-bound"
		}
		return "导入时效：角色阶段相关"
	default:
		return ""
	}
}

func dedupSortCitations(cs []settle.Citation) []settle.Citation {
	if len(cs) == 0 {
		return nil
	}
	seen := make(map[string]settle.Citation, len(cs))
	keys := make([]string, 0, len(cs))
	for _, c := range cs {
		k := formatCitationPart(c)
		if k == "" {
			continue
		}
		if _, ok := seen[k]; !ok {
			seen[k] = c
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]settle.Citation, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}
	return out
}

func renderCitationParts(cs []settle.Citation) []string {
	parts := make([]string, 0, len(cs))
	seen := map[string]bool{}
	for _, c := range cs {
		s := formatCitationPart(c)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		parts = append(parts, s)
	}
	sort.Strings(parts)
	return parts
}

func formatCitationPart(c settle.Citation) string {
	var fields []string
	sys := strings.TrimSpace(c.System)
	if sys == "" {
		sys = strings.TrimSpace(c.Place.System)
	}
	if sys != "" {
		fields = append(fields, strings.ToLower(sys))
	} else {
		fields = append(fields, settle.SystemUnknown)
	}
	if sp := strings.TrimSpace(c.Place.Space); sp != "" {
		fields = append(fields, sp)
	}
	if pr := strings.TrimSpace(c.Place.Project); pr != "" {
		fields = append(fields, pr)
	}
	ref := strings.TrimSpace(c.Ref)
	if tk := strings.TrimSpace(c.Place.Task); tk != "" && !strings.EqualFold(tk, ref) {
		fields = append(fields, tk)
	}
	if day := strings.TrimSpace(c.Day); day != "" {
		fields = append(fields, day)
	}
	if ref != "" {
		fields = append(fields, ref)
	}
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " / ")
}

func formatCitationTail(parts []string, truncated bool, lang string) string {
	if len(parts) == 0 {
		return ""
	}
	if lang == "en" {
		body := strings.Join(parts, "; ")
		if truncated {
			body += "; ..."
		}
		return " [From " + body + "]"
	}
	body := strings.Join(parts, "；")
	if truncated {
		body += "等"
	}
	return "〔出自" + body + "〕"
}

// fitCitationTail keeps the largest prefix of complete citation parts that fits
// within budget bytes, returning "" if even one complete citation does not fit.
func fitCitationTail(parts []string, budget int, lang string) string {
	if len(parts) == 0 || budget <= 0 {
		return ""
	}
	for n := len(parts); n >= 1; n-- {
		cand := formatCitationTail(parts[:n], n < len(parts), lang)
		if len(cand) <= budget {
			return cand
		}
	}
	return ""
}

func normalizeLang(lang string) string {
	if strings.EqualFold(strings.TrimSpace(lang), "en") {
		return "en"
	}
	return "zh"
}

func cleanText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func cleanPoles(ps []Pole) []Pole {
	if len(ps) == 0 {
		return nil
	}
	var out []Pole
	seen := map[string]bool{}
	for _, p := range ps {
		ctx := cleanText(p.Context)
		ch := cleanText(p.Choice)
		if ctx == "" || ch == "" {
			continue
		}
		k := norm.Q(ctx) + "\x1f" + norm.Q(ch)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, Pole{Context: ctx, Choice: ch})
	}
	return out
}

func combineUniqueText(a, b, lang string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case norm.Q(a) == norm.Q(b):
		return a
	case norm.Contains(a, b):
		return a
	case norm.Contains(b, a):
		return b
	}
	if lang == "en" {
		return a + "; " + b
	}
	return a + "；" + b
}

func appendUniqueStr(xs []string, s string) []string {
	k := norm.Q(s)
	if k == "" {
		return xs
	}
	for _, x := range xs {
		if norm.Q(x) == k {
			return xs
		}
	}
	return append(xs, s)
}

func placeIsEmpty(p settle.Place) bool {
	return strings.TrimSpace(p.System) == "" &&
		strings.TrimSpace(p.Space) == "" &&
		strings.TrimSpace(p.Project) == "" &&
		strings.TrimSpace(p.Task) == ""
}

func prefixPriority(p string) int {
	t := strings.TrimSpace(p)
	switch {
	case strings.HasPrefix(t, "[硬]"):
		return 5
	case strings.HasPrefix(t, "[防误判]"), strings.HasPrefix(t, "[界]"):
		return 4
	case strings.HasPrefix(t, "[原则]"), strings.HasPrefix(t, "[原]"):
		return 3
	case strings.HasPrefix(t, "[契约]"), strings.HasPrefix(t, "[契]"):
		return 2
	case strings.HasPrefix(t, "[画像]"), strings.HasPrefix(t, "[画]"):
		return 1
	case t != "":
		return 0
	default:
		return -1
	}
}

func preferredPrefix(a, b string) string {
	if prefixPriority(b) > prefixPriority(a) {
		return b
	}
	if a != "" {
		return a
	}
	return b
}

func firstNonEmptyID(items []Item) string {
	for _, it := range items {
		if id := strings.TrimSpace(it.ID); id != "" {
			return id
		}
	}
	return ""
}

func firstActiveID(active []evaluatedItem, fallback string) string {
	for _, ev := range active {
		if id := strings.TrimSpace(ev.item.ID); id != "" {
			return id
		}
	}
	return fallback
}

func nonEmptyIDs(items []Item) []string {
	var out []string
	seen := map[string]bool{}
	for _, it := range items {
		id := strings.TrimSpace(it.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func dropAuditIDs(r LineResult) []string {
	if len(r.MergedIDs) > 0 {
		return r.MergedIDs
	}
	if r.ID != "" {
		return []string{r.ID}
	}
	return nil
}

func collectFallbacks(evals []evaluatedItem) []string {
	var out []string
	seen := map[string]bool{}
	for _, ev := range evals {
		if ev.fallback == "" || seen[ev.fallback] {
			continue
		}
		seen[ev.fallback] = true
		out = append(out, ev.fallback)
	}
	sort.Strings(out)
	return out
}

func collectInexact(evals []evaluatedItem) []string {
	var out []string
	seen := map[string]bool{}
	for _, ev := range evals {
		for _, r := range ev.inexact {
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

func collectViolations(evals []evaluatedItem) []string {
	var out []string
	seen := map[string]bool{}
	for _, ev := range evals {
		for _, v := range ev.violations {
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func collectNoSendReasons(evals []evaluatedItem) []string {
	var out []string
	seen := map[string]bool{}
	for _, ev := range evals {
		if ev.noSendReason == "" || seen[ev.noSendReason] {
			continue
		}
		seen[ev.noSendReason] = true
		out = append(out, ev.noSendReason)
	}
	sort.Strings(out)
	return out
}
