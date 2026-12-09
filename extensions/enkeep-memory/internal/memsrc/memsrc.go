// Package memsrc answers the hub's memory_sources call memory.entries (Persona #13532, schema/extension/memory.schema.json,
// docs/extensions/extensions.md "Memory sources"): the curated entries one by one, read-only, for the hub to grade by
// scene. It reads a snapshot of the state and never changes it. Nothing is filtered by scene here: every entry the
// text outlets (the resident block, the project files, the Inbox context, enkeep_recall) could carry is answered,
// with what the hub needs to grade it.
package memsrc

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash"
	"hash/fnv"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/export"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/graph"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/profile"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/recall"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// The protocol's bounds (memory.schema.json).
const (
	MaxLimit    = 500
	MaxText     = 4096
	MaxCats     = 8
	MaxSubjects = 16
	MaxSubject  = 80
	MaxAfter    = 512
	// MaxBytes: a page ends before its answer passes this (the hub's limit is 1 MB; room for the envelope).
	MaxBytes = 900 << 10
	// ProjectScopePrefix is the H1 project-scope subject marker consumed by Hub projectScopeMatch (Opus P0-5 / G1).
	ProjectScopePrefix = "scope:project:"
)

// NormalizeProjectSlug canonicalizes a project scope name to match Hub normalizeRecallProject
// (trim, strip any leading project:/scope:project: prefixes, lowercase).
func NormalizeProjectSlug(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		low := strings.ToLower(s)
		switch {
		case strings.HasPrefix(low, ProjectScopePrefix):
			s = strings.TrimSpace(s[len(ProjectScopePrefix):])
		case strings.HasPrefix(low, "project:"):
			s = strings.TrimSpace(s[len("project:"):])
		default:
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "" || s == "global" {
				return ""
			}
			return s
		}
	}
}

// ProjectScopeSubject builds the bounded H1 subject tag "scope:project:<slug>" (<= MaxSubject bytes)
// for a ScopeProject name, returning "" when raw yields no valid project slug.
func ProjectScopeSubject(raw string) string {
	slug := NormalizeProjectSlug(raw)
	if slug == "" {
		return ""
	}
	return clipUTF8Bytes(ProjectScopePrefix+slug, MaxSubject)
}

func isProjectScopeSubject(s string) bool {
	trimmed := strings.TrimSpace(s)
	return len(trimmed) > len(ProjectScopePrefix) &&
		strings.EqualFold(trimmed[:len(ProjectScopePrefix)], ProjectScopePrefix) &&
		NormalizeProjectSlug(trimmed) != ""
}

// Params is memory.entries' parameters (wire.MemoryEntriesParams; local until the SDK copy carries the types).
type Params struct {
	Contribution string `json:"contribution"`
	Limit        int    `json:"limit"`
	After        string `json:"after,omitempty"`
	// ResidentBytes is the room the standing set is chosen for (the resident_bytes setting; 0: ResidentBytes).
	ResidentBytes int `json:"-"`
	// AsOfDay (YYYY-MM-DD) is the explicit evaluation day for time-dependent standing/decay rules
	// (Band 0 hot-slot TTL, 60-day workflow_policy decay, ops_runbook decay, stale passing edges).
	// Empty defaults to nowFn().Format("2006-01-02"). Wire-invisible (json:"-").
	AsOfDay string `json:"-"`
	// ExtrasGen is an optional monotonic generation identifying an immutable cached extras slice from
	// memory_source.go so pagePoolView can take its O(1) pointer fast path even on page 1. Wire-invisible (json:"-").
	ExtrasGen uint64 `json:"-"`
	// StandingProfile selects the WP-1.5 standing nucleus ("" / "legacy" = the unchanged v05/v06
	// selection; "core15" = the deterministic <=15-rule core with standing_bytes=8192). Set server-side
	// from the extension configuration/environment; wire-invisible (json:"-").
	StandingProfile string `json:"-"`
	// W2 is the optional WP-2 frozen first-block surface (self card + core
	// nucleus + value-free atlas) compiled by CompileW2Surface and frozen by
	// the WP-2.3 gate in memory_source.go. When non-nil with entries, the page's
	// standing prefix is the W2 surface instead of the allocator standing set;
	// nil (the default, including selfcard_atlas=false) keeps the legacy path
	// byte-identical. Wire-invisible (json:"-").
	W2 *W2Surface `json:"-"`
	// UnifiedLine switches standing line formatting onto the shared exitline formatter
	// (false keeps the legacy path byte-identical). Wire-invisible (json:"-").
	UnifiedLine bool `json:"-"`
	// UnifiedLineSession optionally provides session facts when UnifiedLine is true.
	// Wire-invisible (json:"-").
	UnifiedLineSession *settle.SessionFacts `json:"-"`
	// ClaimsSource supplies per-entry claims resolution inputs when claims_read
	// is "on". Wire-invisible (json:"-").
	ClaimsSource *exitline.ClaimsSource `json:"-"`
	// WireApplicability switches optional where/who/when applicability triples onto
	// emitted memory.entries items via settle.FoldForWire (false keeps the wire output
	// byte-for-byte unchanged). Wire-invisible (json:"-").
	WireApplicability bool `json:"-"`
	// WireHubReincluded mirrors settle.FoldForWire's hubReincluded switch when
	// WireApplicability is true; defaults to false. Wire-invisible (json:"-").
	WireHubReincluded bool `json:"-"`
	// WireSystemID optionally specifies the Hub's current system id checked against
	// settle.HubSystemPersona when WireApplicability is true. Wire-invisible (json:"-").
	WireSystemID string `json:"-"`
	// WireBase optionally supplies read-only shared deployment context (KnownProjects,
	// MainSpaceNames, TodoClosed) without page-wide corrections. Wire-invisible (json:"-").
	WireBase WireReadingBase `json:"-"`
	// WireSource optionally supplies the shared exitline.ClaimsSource forwarded to
	// exitline.ReadingFromEntriesResolved when WireApplicability is true. Wire-invisible (json:"-").
	WireSource *exitline.ClaimsSource `json:"-"`
	// WireReader optionally supplies the per-entry reading + corrections loader when
	// WireApplicability is true; nil defaults to exitline.ReadingFromEntriesResolved.
	// Wire-invisible (json:"-").
	WireReader WireEntriesReader `json:"-"`
	// WireReaderKey optionally identifies a deterministic non-nil WireReader in the
	// snapshot pool cache key. Wire-invisible (json:"-").
	WireReaderKey string `json:"-"`
	// WireAudit optionally receives a copy of the snapshot-level deduplicated wire
	// applicability audit when WireApplicability is true. Wire-invisible (json:"-").
	WireAudit *WireApplicabilityAudit `json:"-"`
}

// Result is one page (wire.MemoryEntriesResult).
type Result struct {
	Entries []Entry `json:"entries"`
	Tagged  bool    `json:"tagged"`
	HasMore bool    `json:"has_more"`
	After   string  `json:"after,omitempty"`
	// StandingBytes declares the standing-channel byte budget the program wants the Hub to carry
	// (wire.MemoryEntriesResult.standing_bytes). The legacy profile leaves it 0 so the field is
	// omitted and behavior is unchanged; the WP-1.5 core15 profile declares Core15TotalBudgetBytes
	// (8192), which the Hub caps at 8192 regardless of the owner's 4096/8192/16384 setting.
	StandingBytes int `json:"standing_bytes,omitempty"`
}

// Entry is one entry (wire.MemoryEntry).
type Entry struct {
	ID          string            `json:"id"`
	Text        string            `json:"text"`
	Facet       string            `json:"facet,omitempty"`
	Status      string            `json:"status"`
	OriginSpace string            `json:"origin_space,omitempty"`
	Categories  []string          `json:"categories,omitempty"`
	Standing    bool              `json:"standing,omitempty"`
	Rank        int               `json:"rank,omitempty"`
	Subjects    []string          `json:"subjects,omitempty"`
	Where       *settle.WireWhere `json:"where,omitempty"`
	Who         *settle.WireWho   `json:"who,omitempty"`
	When        *settle.WireWhen  `json:"when,omitempty"`
}

// ErrBadAfter is an after this source did not give.
var ErrBadAfter = errors.New("after is not a cursor this source gave")

var (
	idRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	facetRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	spaceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// item is a pooled entry with its order key: a curated entry (e), or one made elsewhere in the extension (x):
// the profile summary's, the overview's, the ledger's, or the portrait's. Used for the small per-room standing
// slice; non-standing items live in the shared compactItem base pool (24 B/item, zero cached line string).
type item struct {
	e          *entry.Entry
	x          *Entry
	standing   bool
	rank       int
	last       string
	text       string   // a curated standing entry's pre-formatted line; empty for non-standing entries (formatted lazily in entryOf)
	backingIDs []string // live store entry IDs backing a synthetic item (nil for pure summaries)
}

// compactExtra wraps a synthetic Entry and its last-seen day for the small non-curated share of the base pool.
type compactExtra struct {
	x          Entry
	last       string
	backingIDs []string
}

const (
	compactActive     uint8 = 1 << 0
	compactBackfilled uint8 = 1 << 1
)

// compactItem is a 24-byte non-standing pool record shared across 4K and 16K resident budgets (v0.8 B″-min).
// Curated entries reference *entry.Entry directly without caching formatted line strings (computed lazily in entryOf).
type compactItem struct {
	e     *entry.Entry
	cx    *compactExtra
	rank  int32
	flags uint8
}

func (ci compactItem) id() string {
	if ci.cx != nil {
		return ci.cx.x.ID
	}
	return ci.e.ID
}

func (ci compactItem) last() string {
	if ci.cx != nil {
		return ci.cx.last
	}
	return ci.e.Last
}

func (ci compactItem) key() key {
	return key{S: false, R: int(ci.rank), L: ci.last(), I: ci.id()}
}

// Extra is an entry made elsewhere in the extension (the periodic overview's L1 principles and contracts,
// internal/overview), answered beside the curated ones in the same order: Last is its newest evidence day.
type Extra struct {
	Entry Entry
	Last  string
	// Score and Kind (entry.KindRules or KindUnderstanding) make it a candidate for the standing set; Kind "" never
	// stands. Entry.Standing is decided here, not by the maker.
	Score int
	Kind  string
	// Evidence are the curated entries it rests on: a pattern resting mostly on template lines never stands.
	Evidence []string
	// L1 metadata for three-bucket standing selection (unified design §2.1).
	L1Kind     string   // "contract" or "principle"
	Hard       bool     // contract: hard rule
	Polarity   string   // contract: act / check / communicate / route
	Dimension  string   // principle: decision / thinking / reaction / attention / communication
	Group      string   // normalized "<facet>:<rule_type>" (empty for generic types)
	Quotes     int      // distinct normalised user quotes (tie-breaker)
	Body       string   // core statement without prefix/suffix (clipped first when over budget)
	Suffix     string   // "（例外：…）" or "（两端：…）" (never clipped)
	CoveredIDs []string // L0 entries covered by this L1 contract (used to retire absorbed hot-slot entries)
	// Raw structured overview boundary fields carried when UnifiedLine is enabled
	// so the final exit layer formats every line once without pre-formatting upstream.
	Prefix    string
	Situation string
	Exception string
	Poles     []exitline.Pole

	// v0.5 optional read-only views and metadata (zero values remain 100% compatible with 0.4.3 callers).
	// Callers may pass LedgerItems, Portrait, and/or PersonPortraits on a carrier Extra (even with empty Entry.ID)
	// so memsrc consumes entry.* read-only views with zero imports of ledger/portrait/people.
	ViolationCount   int                          // L1 contract cumulative violation count
	GuardrailExempt  bool                         // pure interaction guardrail exempt from sensitive eviction
	LedgerItems      []entry.ResidentLedgerItem   // active/hard/proposed ledger rules & guardrails
	Portrait         *entry.PortraitExportView    // 10-dimension user portrait snapshot
	PersonPortraits  []entry.PersonPortraitExport // Focus people dual-channel portrait exports
	RejectedLineages []entry.LineageTombstone     // shared rejection tombstones blocking resurrection (v0.6 P0-8)
}

func (it item) id() string {
	if it.x != nil {
		return it.x.ID
	}
	return it.e.ID
}

// key is the cursor: the last answered entry's place in the order.
type key struct {
	S bool   `json:"s"`
	R int    `json:"r"`
	L string `json:"l"`
	I string `json:"i"`
}

func (it item) key() key { return key{it.standing, it.rank, it.last, it.id()} }

// before says whether a comes before b: standing first, then rank, then newest, then id.
func before(a, b key) bool {
	if a.S != b.S {
		return a.S
	}
	if a.R != b.R {
		return a.R > b.R
	}
	if a.L != b.L {
		return a.L > b.L
	}
	return a.I < b.I
}

// Relation predicates, in three kinds (0.2.0, design l0-leverage §13; the collaboration gap analysis §4.4):
//   - the skeleton (assigned, depends_on, member_of, collaborates_with, with owns, role and reports_to): who is
//     responsible for what, which team, what depends on what, who works with whom. Never standing (a world entry has
//     no standing kind), but ranked by its score in recall and fed to the overview and the evaluations like any entry;
//   - noise (about, same_circle): "X is about Y", a shared circle; ranked last, kept out of Pool;
//   - passing edges (waiting_on, blocked_by, allocated, serves): what holds now; weak only once stale, when last seen
//     more than staleDays ago.
//
// Up to beta.52 all ten were weak alike. Nothing is deleted from state; user-pinned, user-edited or user-confirmed
// entries are never weak.
var noisePredicates = map[string]bool{
	"about":       true,
	"same_circle": true,
}

var passingPredicates = map[string]bool{
	"allocated":  true,
	"blocked_by": true,
	"serves":     true,
	"waiting_on": true,
}

// staleDays is how long a passing edge stays strong after it was last seen.
const staleDays = 14

// nowFn is the clock IsWeakRelation reads a passing edge's age by (tests set it).
var nowFn = time.Now

// substantiveWorldTypes are world-facet types that carry durable project/ownership/decision value over transient status.
var substantiveWorldTypes = map[string]bool{
	"committed":  true,
	"decided":    true,
	"decides":    true,
	"decision":   true,
	"means":      true,
	"mentors":    true,
	"owns":       true,
	"reports_to": true,
	"role":       true,
	"term":       true,
}

func userConfirmedRight(e *entry.Entry) bool {
	for i := len(e.Verdicts) - 1; i >= 0; i-- {
		if e.Verdicts[i].By == "user" {
			return e.Verdicts[i].Mark == "right"
		}
	}
	return false
}

// resolveAsOf normalizes an explicit YYYY-MM-DD as-of day into (day, time.Time), falling back to nowFn() when empty or invalid.
func resolveAsOf(asOfDay string) (string, time.Time) {
	d := strings.TrimSpace(asOfDay)
	if len(d) > 10 {
		d = d[:10]
	}
	if len(d) == 10 {
		if t, err := time.Parse("2006-01-02", d); err == nil {
			return d, t
		}
	}
	now := nowFn()
	return now.Format("2006-01-02"), now
}

// IsWeakRelation says whether e is a low-value relation triple: a noise edge, or a passing edge not seen for
// staleDays (see noisePredicates). Weak triples are answered by memory.entries ranked last and kept out of Pool. The
// skeleton edges are never weak.
func IsWeakRelation(e *entry.Entry) bool {
	return IsWeakRelationAsOf(e, nowFn())
}

// IsWeakRelationAsOf evaluates IsWeakRelation against an explicit reference timestamp asOf.
func IsWeakRelationAsOf(e *entry.Entry, asOf time.Time) bool {
	if e == nil || e.Facet != entry.World || e.Predicate == "" {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(e.Predicate))
	switch {
	case noisePredicates[p]:
	case passingPredicates[p]:
		last, err := time.Parse("2006-01-02", e.Last)
		if err == nil && asOf.Sub(last) <= staleDays*24*time.Hour {
			return false
		}
	default:
		return false
	}
	if e.Pinned || (e.User != nil && strings.TrimSpace(e.User.Text) != "") || userConfirmedRight(e) {
		return false
	}
	return true
}

// Pool says whether an entry is answered: live, settled or on its way (not one the user deleted, merged, retired or
// marked wrong), never a card's evaluation or inference about a person, never a low-value weak relation triple, and
// not life content when the user chose "work only". The same gate as enkeep_recall's, without its category look-up:
// grading by category is the hub's.
func Pool(st *store.State, e *entry.Entry) bool { return pool(st, e) && !IsWeakRelation(e) }

// Pageable is what memory.entries answers: the pool, and the weak relation triples too, ranked last (0.2.0-beta.52:
// the hub reads every page now, nwverse/persona#15170, so they no longer crowd the first thousand; the record is kept
// whole and recalled on demand).
func Pageable(st *store.State, e *entry.Entry) bool { return pool(st, e) }

func init() {
	// The cold tier counts, per entry it holds, whether the hub read would have withheld it (HubPageWith reports
	// them beside the hot ones): pageable, answerable, not active. Cold entries are never standing.
	store.ColdWithheld = func(st *store.State, e *entry.Entry) bool {
		if e == nil || !Pageable(st, e) || !idRe.MatchString(e.ID) || Status(e) == "active" {
			return false
		}
		return strings.TrimSpace(recall.Line(e)) != ""
	}
}

func pool(st *store.State, e *entry.Entry) bool {
	if !e.Live() {
		return false
	}
	switch e.Status {
	case entry.Stable, entry.Shifting, entry.Candidate, entry.Dormant:
	default:
		if !e.Pinned {
			return false
		}
	}
	if e.Facet == entry.People && (e.Part == entry.PartUserEval || e.Part == entry.PartInferred || e.Inferred) {
		return false
	}
	if e.Domain == entry.Life && st.Onboarding != nil && st.Onboarding.Use == entry.Work {
		return false
	}
	return true
}

// Status maps the plugin's states to the protocol's: active is what the exits use today (stable, shifting, pinned,
// written by the user); candidate, dormant and retired as they are.
func Status(e *entry.Entry) string {
	switch {
	case !e.Live() || e.Status == entry.Retired:
		return "retired"
	case e.Status == entry.Stable || e.Status == entry.Shifting || export.Stable(e):
		return "active"
	case e.Status == entry.Dormant:
		return "dormant"
	}
	return "candidate"
}

// Rank orders entries by how much they matter (0 to 940; pinned 1000), not by how new they are:
//   - Active ops_runbook entries keep high on-demand recall rank (840–940) modulated by entry.OpsRunbookWeight
//     (45d demote 0.5x, 60d dormant 0.25x) so operational rules stay out of 4 KB standing yet recall reliably when
//     relevant and naturally decay when stale (v0.4.0 §1.3/§1.7).
//   - Active genuinely user-owned entries keep rank >= 820; entity-anchored local rules >= 750.
//   - Weak relation triples rank last (<= 9).
//   - Standing entries receive their own ranks (995..989 down) in workStandingSet.
func Rank(e *entry.Entry) int {
	return RankAsOf(e, nowFn().Format("2006-01-02"))
}

// RankAsOf evaluates Rank with an explicit asOfDay (YYYY-MM-DD) for ops_runbook decay.
func RankAsOf(e *entry.Entry, asOfDay string) int {
	if e.Pinned {
		return 1000
	}
	active := Status(e) == "active"
	if active && entry.IsOpsRunbookEntry(e) {
		base := 840 + min(100, entry.Score(e))
		today, _ := resolveAsOf(asOfDay)
		w := entry.OpsRunbookWeightForKnown(e, today)
		return max(0, min(940, int(float64(base)*w)))
	}
	r := entry.Score(e) * 9
	if IsWeakRelation(e) {
		r = min(r, 9)
	} else if active && IsUserOwned(e) && entry.KindOf(e) != "" {
		r = max(r, 820)
	} else if active && entityAnchoredRule(e) {
		r = max(r, 750)
	} else if e.Facet == entry.World && e.Predicate != "" && entry.IsSkeletonPredicate(e.Predicate) && !IsUserOwned(e) {
		// Lower pure single-edge skeleton triples below entity-anchored rules and substantive facts
		// so decisions_query surfaces actionable rules first within Hub's 3,072 B truncation window (v0.6 §3.5.2).
		r = min(r, 450)
	}
	return max(0, min(891, r))
}

// entityAnchoredRule says whether e is a rule or decision explicitly anchored to a person, project, machine or tool
// (non-global scope, impact.object, or object), so it stays out of global standing while ranking high in recall.
func entityAnchoredRule(e *entry.Entry) bool {
	if e == nil {
		return false
	}
	switch e.Facet {
	case entry.Interaction, entry.Tools, entry.Judgement, entry.Workflow:
	default:
		return false
	}
	if strings.TrimSpace(e.Impact.Object) != "" || strings.TrimSpace(e.Object) != "" {
		return true
	}
	for _, sc := range e.Scopes {
		if sc.Kind != entry.ScopeGlobal && strings.TrimSpace(sc.Name) != "" {
			return true
		}
	}
	return false
}

// LegacyRank is Rank before 0.2.0-beta.52 (facet, grain and count, ties broken by the newest), kept for the hard
// evaluation's baseline arm (hardeval): the order memory.entries answered in up to beta.49.
func LegacyRank(e *entry.Entry) int {
	if e.Pinned {
		return 1000
	}
	var score int
	switch e.Facet {
	case entry.Interaction, entry.Judgement, entry.Workflow, entry.Tools, entry.Persona:
		score = 400
	case entry.People:
		score = 200
	default:
		typ := strings.ToLower(strings.TrimSpace(e.Type))
		pred := strings.ToLower(strings.TrimSpace(e.Predicate))
		switch {
		case substantiveWorldTypes[typ] || substantiveWorldTypes[pred]:
			score = 220
		case typ == "status":
			score = 80
		default:
			score = 180
		}
	}
	switch e.Grain {
	case entry.Abstract:
		score += 160
	case entry.Class:
		score += 100
	default:
		if slices.Contains(e.Flags, "durable") {
			score += 60
		}
	}
	if (e.Origin != entry.Behavior && e.Origin != "" && e.Origin != entry.Seed) ||
		(e.User != nil && strings.TrimSpace(e.User.Text) != "") ||
		userConfirmedRight(e) {
		score += 120
	}
	score += min(120, max(0, e.Count)*max(1, len(e.Kinds))*12)
	switch Status(e) {
	case "dormant":
		score /= 2
	case "candidate":
		score = score * 3 / 4
	}
	return max(0, min(999, score))
}

// Tagged says whether the entry's categories and space were decided by the tagging rules: its own mark, or, for a
// class or an abstract entry, every member's.
func Tagged(st *store.State, e *entry.Entry) bool { return tagged(st, e, 0) }

func tagged(st *store.State, e *entry.Entry, depth int) bool {
	if len(e.Members) == 0 || depth > 2 {
		return e.Tagged
	}
	if depth == 0 && e.MemberSummary != nil {
		if e.MemberSummary.Resolved > 0 {
			return e.MemberSummary.AllTagged
		}
		return e.Tagged
	}
	n := 0
	for _, id := range e.Members {
		m := st.Entries[id]
		if m == nil {
			continue
		}
		if !tagged(st, m, depth+1) {
			return false
		}
		n++
	}
	return n > 0 || e.Tagged
}

// Tags are the categories and the source space an entry is answered with, and whether they were decided now rather
// than when it was read. An entry tagged by the 0.2.0-beta.40 rules (Tagged) keeps its own. One read before them is
// tagged here by the same rules on what it carries (curate.CategoriesOf): its old model label, the money words of its
// text and quotes when it has no label, the identity-paper and legal words; a class or an abstract entry also takes
// every member's categories and, without a space of its own, the first member's space. The state is not changed
// (memory.entries is read-only). Space: before 0.2.0-beta.40 no unit carried its space, so such an entry is answered
// from the main space unless it or a member says otherwise; what it is about still tags it (a health matter is
// health wherever it was said), and the hub never carries a sensitive entry outside its track.
const maxBackfillTagsCache = 65536

type cachedTagResult struct {
	cats  []string
	space string
}

// backfillTagsCache caches Tags(st, e) backfill regex results for untagged entries (Tagged == false)
// within one immutable large snapshot *store.State (len(st.Entries) > smallStateFingerprintMax).
// Cleared by ClearPagePoolCache() and replaced automatically on snapshot switch.
var backfillTagsCache struct {
	mu   sync.RWMutex
	gen  uint64
	st   *store.State
	vals map[*entry.Entry]cachedTagResult
}

var (
	backfillTagsHits   atomic.Int64
	backfillTagsMisses atomic.Int64
)

func Tags(st *store.State, e *entry.Entry) (cats []string, space string, backfilled bool) {
	if Tagged(st, e) {
		return e.Cats(), e.OriginSpace, false
	}
	if st != nil && len(st.Entries) > smallStateFingerprintMax {
		backfillTagsCache.mu.RLock()
		gen := backfillTagsCache.gen
		if backfillTagsCache.st == st {
			if res, ok := backfillTagsCache.vals[e]; ok {
				backfillTagsCache.mu.RUnlock()
				backfillTagsHits.Add(1)
				return res.cats, res.space, true
			}
		}
		backfillTagsCache.mu.RUnlock()

		backfillTagsMisses.Add(1)
		cats, space = backfill(st, e, 0)
		if len(cats) > 0 {
			cats = cats[:len(cats):len(cats)]
		}
		backfillTagsCache.mu.Lock()
		if backfillTagsCache.gen == gen {
			if backfillTagsCache.st != st {
				backfillTagsCache.st = st
				backfillTagsCache.vals = make(map[*entry.Entry]cachedTagResult, 256)
			}
			if len(backfillTagsCache.vals) < maxBackfillTagsCache {
				backfillTagsCache.vals[e] = cachedTagResult{cats: cats, space: space}
			}
		}
		backfillTagsCache.mu.Unlock()
		return cats, space, true
	}
	cats, space = backfill(st, e, 0)
	return cats, space, true
}

// backfill classifies untagged legacy entries strictly by Payload-First (v0.4.0 §1.6):
//   - NEVER scans raw Evidence quotes (ev.Quote), only the entry's own PayloadTexts().
//   - Work-methodology facets (interaction, tools, workflow, judgement) do NOT inherit OriginSpace or member
//     conversation-topic sensitivity unless their own payload discloses personal privacy or was explicitly tagged ByUser.
func backfill(st *store.State, e *entry.Entry, depth int) ([]string, string) {
	if entry.IsGuardrailExempt(e) && entry.CanExemptGuardrail(e) {
		var cats []string
		for _, c := range e.Categories {
			if c.By != entry.ByUser {
				continue
			}
			if cn := entry.CategoryOf(c.Name); cn != "" && !slices.Contains(cats, cn) && !slices.Contains(e.CatsRemoved, cn) {
				cats = append(cats, cn)
			}
		}
		return cats, ""
	}
	workMethod := entry.IsWorkMethodFacet(e.Facet)
	var cats []string
	space := ""
	if !workMethod {
		space = e.OriginSpace
	}
	add := func(list []string) {
		for _, c := range list {
			if c != "" && !slices.Contains(cats, c) && !slices.Contains(e.CatsRemoved, c) {
				cats = append(cats, c)
			}
		}
	}
	// Preserve explicit user-authored categories and Payload-First supported categories.
	ownPayload := entry.PayloadCategories(e.Facet, e.PayloadTexts()...)
	add(ownPayload)
	for _, c := range e.Categories {
		cn := entry.CategoryOf(c.Name)
		if cn == "" {
			continue
		}
		if c.By == entry.ByUser || (!workMethod && (c.By == entry.BySpaceDefault || slices.Contains(ownPayload, cn))) {
			add([]string{cn})
		}
	}
	if !workMethod {
		if cn := entry.CategoryOf(e.Sensitive); cn != "" && slices.Contains(ownPayload, cn) {
			add([]string{cn})
		}
	}
	if !workMethod && depth < 2 {
		if depth == 0 && e.MemberSummary != nil {
			add(e.MemberSummary.BackfillCats)
			if space == "" {
				space = e.MemberSummary.BackfillSpace
			}
		} else {
			for _, id := range e.Members {
				m := st.Entries[id]
				if m == nil {
					continue
				}
				var mc []string
				var ms string
				if Tagged(st, m) {
					mc, ms = m.Cats(), m.OriginSpace
				} else {
					mc, ms = backfill(st, m, depth+1)
				}
				add(mc)
				if space == "" {
					space = ms
				}
			}
		}
	}
	if !workMethod {
		for _, c := range entry.SpaceDefaults(space) {
			add([]string{c})
		}
	}
	return cats, space
}

// Subjects are the names whose mention brings the entry in: the person of a card, its object, the person or project
// its impact is for, its scopes' names (plus H1 "scope:project:<slug>" markers for ScopeProject, preserving bare names),
// skeleton endpoints, occasion words, and 1-hop skeleton neighbors (up to MaxSubjects, reserving 1 slot for
// scope:project:<slug> via collectBoundedSubjects).
func Subjects(st *store.State, e *entry.Entry) []string {
	var regular []string
	var projectScopeTags []string
	var entityNames []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || len(regular) >= MaxSubjects || slices.Contains(regular, s) {
			return
		}
		regular = append(regular, clipUTF8Bytes(s, MaxSubject))
	}
	addEntity := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if strings.HasPrefix(s, "person:") && st != nil {
			if k := st.Contacts[s]; k != nil && k.Manual != "removed" && k.Name != "" {
				s = k.Name
			} else {
				s = strings.TrimPrefix(s, "person:")
			}
		} else {
			for _, p := range []string{"project:", "system:", "object:"} {
				s = strings.TrimPrefix(s, p)
			}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		add(s)
		if !slices.Contains(entityNames, s) {
			entityNames = append(entityNames, s)
		}
	}
	if st != nil && e.Person != "" {
		if k := st.Contacts[e.Person]; k != nil && k.Manual != "removed" {
			addEntity(k.Name)
			for _, alias := range k.Aliases {
				add(alias)
			}
		}
	}
	addEntity(e.Object)
	// The person or project a rule is for (impact.object, design l0-leverage §13: rules hang on entities): mentioning
	// them brings the rule in. A kind of task named there is a short phrase too and does no harm.
	if o := strings.TrimSpace(e.Impact.Object); utf8.RuneCountInString(o) <= 24 {
		addEntity(o)
	}
	for _, sc := range e.Scopes {
		if sc.Kind != entry.ScopeGlobal {
			addEntity(sc.Name)
			if sc.Kind == entry.ScopeProject {
				if ps := ProjectScopeSubject(sc.Name); ps != "" {
					projectScopeTags = append(projectScopeTags, ps)
				}
			}
		}
	}
	if e.Facet == entry.World && entry.IsSkeletonPredicate(e.Predicate) {
		addEntity(e.Subject)
		addEntity(e.Target)
	}
	// The occasion a rule is for (0.2.6): decisions_query matches its tag's words as substrings of the text, the
	// subjects, the facet and the categories, so "派活" or "汇报" in a tag brings the rules for that moment in.
	if entry.KindOf(e) == entry.KindRules || e.Facet == entry.Workflow {
		for _, w := range momentWords[e.Impact.Moment] {
			add(w)
		}
		if g := GroupOf(st, e); g != "" && !genericTypes[e.Type] {
			add(strings.TrimPrefix(g, string(e.Facet)+":"))
		}
	}
	// Enrich user-owned rules, env_procedure / ops_runbook entries, and open project decisions with concrete
	// tool/host/command identifiers and occasion cues (v0.4.0 §1.7, v0.6 §3.5.2) so non-standing items stay
	// 100% reachable via Hub decisions_query(tag).
	isOpenDecision := e.Facet == entry.World && e.ValidTo == "" && !entry.IsEphemeral(e) &&
		substantiveWorldTypes[strings.ToLower(strings.TrimSpace(e.Type))]
	if isOpenDecision {
		addEntity(e.Subject)
		addEntity(e.Target)
	}
	isEnvProc := entry.IsOpsRunbookEntry(e) || e.EffectiveMemoryClass() == entry.ClassEnvProcedure
	if len(regular) < MaxSubjects && (((IsUserOwned(e) || isEnvProc) && (entry.KindOf(e) != "" || e.Facet == entry.Tools || isEnvProc)) || isOpenDecision) {
		enrichUserOwnedSubjects(recall.Head(e)+" "+e.Exception+" "+e.Object+" "+e.Pitfall+" "+e.Fix, add)
	}
	// 1-hop skeleton neighbors (unified design §2.2): for entity-anchored rules and ops_runbooks, attach up to 4
	// structural 1-hop neighbor names from the entity graph so querying a related project/person/repo surfaces the rule.
	if st != nil && st.Graph != nil && len(entityNames) > 0 && len(regular) < MaxSubjects &&
		(entityAnchoredRule(e) || entry.IsOpsRunbookEntry(e) || (e.Facet == entry.World && entry.IsSkeletonPredicate(e.Predicate))) {
		for _, nb := range recall.SkeletonNeighbors(st, entityNames, 4) {
			add(nb)
		}
	}
	return collectBoundedSubjects(regular, projectScopeTags)
}

var (
	uoIdentRe   = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_.-]{2,}`)
	uoIdentStop = map[string]bool{
		"the": true, "and": true, "for": true, "not": true, "all": true, "true": true, "false": true,
		"ttl": true, "api": true, "cli": true, "url": true, "pdf": true, "json": true, "md": true,
	}
	uoOccasions = []struct {
		cues []string
		tags []string
	}{
		{cues: []string{"派活", "派发", "派 Agent", "安排 Agent", "主管", "task_plan", "agent_start", "agent_send", "conversation_send"}, tags: []string{"派活", "dispatch"}},
		{cues: []string{"汇报", "交付", "结论", "摘要", "进展", "耗时", "时间戳"}, tags: []string{"汇报", "report"}},
		{cues: []string{"提问", "追问", "请示", "确认", "待定", "选项", "大白话", "授权卡", "卡片"}, tags: []string{"提问", "ask"}},
		{cues: []string{"开工", "执行", "plan mode", "大纲", "框架", "方案"}, tags: []string{"开工", "task"}},
		{cues: []string{"验收", "核实", "核对", "源头", "门禁", "测试", "编译"}, tags: []string{"验收", "门禁"}},
		{cues: []string{"排期", "估时间", "工期", "估计交付"}, tags: []string{"排期", "估时间"}},
		{cues: []string{"密钥", "凭据", "token", "密码管理器", "password manager", "secret_env"}, tags: []string{"密钥", "凭据"}},
		{cues: []string{"配置", "升级", "回滚", "镜像", "备份"}, tags: []string{"配置", "升级"}},
		{cues: []string{"待办", "todo_complete", "STATE.md"}, tags: []string{"待办"}},
		{cues: []string{"飞书", "云文档", "多维表格"}, tags: []string{"飞书"}},
		{cues: []string{"评审", "质疑", "分歧", "独立判断"}, tags: []string{"评审", "review"}},
	}
)

func enrichUserOwnedSubjects(body string, add func(string)) {
	for _, m := range uoIdentRe.FindAllString(body, -1) {
		m = strings.Trim(m, ".-_")
		if len(m) < 3 {
			continue
		}
		low := strings.ToLower(m)
		if uoIdentStop[low] {
			continue
		}
		hasLetter := false
		for i := 0; i < len(low); i++ {
			if low[i] >= 'a' && low[i] <= 'z' {
				hasLetter = true
				break
			}
		}
		if hasLetter {
			add(m)
		}
	}
	lowBody := strings.ToLower(body)
	for _, r := range uoOccasions {
		for _, cue := range r.cues {
			if strings.Contains(lowBody, strings.ToLower(cue)) {
				for _, t := range r.tags {
					add(t)
				}
				break
			}
		}
	}
}

// momentWords are the words a query for an occasion would use, in both languages.
var momentWords = map[string][]string{
	"ask_user":     {"提问", "问用户", "ask"},
	"report":       {"汇报", "report"},
	"dispatch":     {"派活", "dispatch"},
	"task_start":   {"开工", "task"},
	"reply_person": {"回复", "reply"},
	"use_object":   {"工具", "tool"},
	"review":       {"评审", "review"},
}

// genericTypes name no occasion: a correction can be of anything.
var genericTypes = map[string]bool{"": true, "correction": true, "preference": true, "纠正": true}

// Counts summarises a source's pool: entries, active, standing, and Backfilled: read before the 0.2.0-beta.40 tagging
// rules and tagged by them now (Tags). For the hub's read (HubPageWith), Withheld counts the candidate and dormant
// entries left out because the hub takes only active ones, and Capped the active ones past HubPoolMost; neither is
// in Entries.
type Counts struct {
	Entries, Active, Standing, Backfilled, Withheld, Capped int
	WireAudit                                               *WireApplicabilityAudit
}

// HubPoolMost bounds the entries the hub's read is answered (HubPageWith). The hub follows at most 250 pages of 200
// entries (50,000) and throws the whole read away past that (nwverse/persona server/internal/assistant
// memory_extension_wire.go memoryExtensionMaxPages, extmgr/memory_sources.go): no entry at all then reaches a standing
// channel or a recall. 25,000 is 125 pages, half of that bound, and about 1.5 times the active entries of the largest
// production state when it was set (16,408 curated, 0.4.3); past it the lowest in the page order (standing first,
// then rank, then newest) are left out, so the read always completes.
const HubPoolMost = 25000

// hubPoolMost is the bound hubPool applies: HubPoolMost, smaller in tests.
var hubPoolMost = HubPoolMost

// Page answers one memory.entries page of st. The order is standing first, then rank, then newest; after is the
// last answered entry's place, so pages stay consistent while entries come and go between them.
func Page(st *store.State, p Params) (Result, Counts, error) { return PageWith(st, nil, nil, p) }

// PageWithProfile is Page with the user profile summary's entries.
func PageWithProfile(st *store.State, sum *profile.Summary, p Params) (Result, Counts, error) {
	return PageWith(st, sum, nil, p)
}

// PageWith is Page with the profile summary's entries and extras answered among the curated entries. An extra whose
// id, facet or space the protocol would refuse, or whose text is empty or taken, is left out; its text, categories and
// subjects are cut to the protocol's bounds.
func PageWith(st *store.State, sum *profile.Summary, extras []Extra, p Params) (Result, Counts, error) {
	return pageWithCtx(context.Background(), st, sum, extras, p, false)
}

// PageWithContext is PageWith honoring ctx cancellation before pool lookup and within the paging loop.
func PageWithContext(ctx context.Context, st *store.State, sum *profile.Summary, extras []Extra, p Params) (Result, Counts, error) {
	return pageWithCtx(ctx, st, sum, extras, p, false)
}

// HubPageWith is PageWith as the hub's memory.entries is answered: only what the hub uses. The hub keeps only entries
// whose status is active (memoryExtensionEntryOf drops the others before the standing channel, the recall and the
// Inbox see any of them), so candidate and dormant entries are left out unless they are in the standing set, and the
// pool is cut to HubPoolMost in the page order. Everything else (order, standing set, texts, cursors) is PageWith's.
func HubPageWith(st *store.State, sum *profile.Summary, extras []Extra, p Params) (Result, Counts, error) {
	return pageWithCtx(context.Background(), st, sum, extras, p, true)
}

// HubPageWithContext is HubPageWith honoring ctx cancellation before pool lookup and within the paging loop.
func HubPageWithContext(ctx context.Context, st *store.State, sum *profile.Summary, extras []Extra, p Params) (Result, Counts, error) {
	return pageWithCtx(ctx, st, sum, extras, p, true)
}

func pageWithCtx(ctx context.Context, st *store.State, sum *profile.Summary, extras []Extra, p Params, hub bool) (Result, Counts, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Result{}, Counts{}, err
		}
	}
	var from *key
	if p.After != "" {
		b, err := base64.RawURLEncoding.DecodeString(p.After)
		var k key
		if err != nil || json.Unmarshal(b, &k) != nil || k.I == "" {
			return Result{}, Counts{}, ErrBadAfter
		}
		from = &k
	}
	limit := min(max(p.Limit, 1), MaxLimit)
	asOfDay, _ := resolveAsOf(p.AsOfDay)
	profile := NormalizeStandingProfile(p.StandingProfile)
	w2Active := p.W2 != nil && len(p.W2.Entries) > 0
	var wireOpts *WireFoldOptions
	var poolWireOpts *WireFoldOptions
	wireAppKey := ""
	w2WireKey := ""
	wireBacking := p.WireApplicability
	if p.WireApplicability {
		wireSrc := p.WireSource
		if wireSrc == nil {
			wireSrc = p.ClaimsSource
		}
		wireReaderKey := p.WireReaderKey
		if wireReaderKey == "" && p.WireReader == nil && wireSrc != nil {
			wireReaderKey = "src:" + wireSrc.EffectiveMode() + "|" + claimsSourceCacheKey(wireSrc)
		}
		wo := WireFoldOptions{
			Now:                 asOfDay,
			HubReincluded:       p.WireHubReincluded,
			ExpectedHubSystemID: p.WireSystemID,
			Base:                p.WireBase,
			Source:              wireSrc,
			Reader:              p.WireReader,
			ReaderKey:           wireReaderKey,
			UnifiedLine:         p.UnifiedLine,
		}
		wireOpts = &wo
		cacheable := p.WireReader == nil || wireReaderKey != ""
		if cacheable {
			ck := wireApplicabilityCacheKey(true, p.WireHubReincluded, p.UnifiedLine, p.WireSystemID, p.WireBase, wireReaderKey)
			if w2Active {
				w2WireKey = ck
			} else {
				wireAppKey = ck
				poolWireOpts = wireOpts
			}
		}
	}
	base, view := pagePoolView(st, sum, extras, ClampResidentBytes(p.ResidentBytes), hub, asOfDay, p.ExtrasGen, from != nil, profile, p.UnifiedLine, p.UnifiedLineSession, p.ClaimsSource, wireBacking, wireAppKey, poolWireOpts)
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Result{}, Counts{}, err
		}
	}
	// WP-2 Wave-2 consumption surface: when the app supplies a compiled frozen
	// self-card + core + atlas surface, emit it as the standing prefix. The
	// default (p.W2 == nil) is the untouched legacy/core15 path.
	if w2Active {
		return pageWithW2(ctx, st, base, view, p, p.W2, hub, wireOpts, w2WireKey)
	}
	// Every entry's categories and space are decided (Tags), so the page keeps the protocol's promise: tagged.
	res := Result{Entries: []Entry{}, Tagged: true}
	// WP-1.5: core15 explicitly declares the 8192 B standing channel; legacy leaves StandingBytes 0
	// so omitempty drops the field and the wire answer is unchanged.
	if profile == StandingProfileCore15 {
		res.StandingBytes = Core15TotalBudgetBytes
	}
	size := 64
	emit := func(x Entry, k key) bool {
		// WP-1.5 §5.2: in core15 mode every emitted rule/fact carries deterministically welded,
		// wire-compliant subjects (the existing Subjects() extraction already feeds the same terms;
		// this final weld enforces the 16 x 80 contract and dedup/order on the wire boundary).
		if profile == StandingProfileCore15 {
			x.Subjects = Core15WeldSubjects(x.Subjects)
		}
		if len(res.Entries) == limit {
			res.HasMore = true
			return false
		}
		b, _ := json.Marshal(x)
		if size+len(b)+1 > MaxBytes && len(res.Entries) > 0 {
			res.HasMore = true
			return false
		}
		size += len(b) + 1
		res.Entries = append(res.Entries, x)
		kb, _ := json.Marshal(k)
		if a := base64.RawURLEncoding.EncodeToString(kb); len(a) <= MaxAfter {
			res.After = a
		}
		return true
	}

	var recallUOpts exitline.Options
	if p.UnifiedLine {
		recallUOpts = recallUnifiedLineOptions(asOfDay, p.UnifiedLineSession)
	}
	var wireState *wirePoolState
	if wireOpts != nil {
		wireState = view.wireState
		if wireState == nil {
			wireState = buildWirePoolState(st, view.standing, base.items, view.baseEnd, view.promotedIDs, *wireOpts)
		}
	}
	// Virtual sequence: [view.standing..., base.items[0..view.baseEnd) \ view.promotedIDs].
	// Standing items always have S=true and strictly precede all base.items (S=false).
	if from == nil || from.S {
		startStand := 0
		if from != nil {
			startStand = sort.Search(len(view.standing), func(i int) bool { return before(*from, view.standing[i].key()) })
		}
		for i := startStand; i < len(view.standing); i++ {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return Result{}, Counts{}, err
				}
			}
			it := view.standing[i]
			ent := entryOf(st, it)
			if wireState != nil {
				var keep bool
				ent, keep = applyWirePoolState(ent, wireState, p.UnifiedLine)
				if !keep {
					continue
				}
			}
			if !emit(ent, it.key()) {
				goto done
			}
		}
		for i := 0; i < view.baseEnd; i++ {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return Result{}, Counts{}, err
				}
			}
			ci := base.items[i]
			if len(view.promotedIDs) > 0 && view.promotedIDs[ci.id()] {
				continue
			}
			var ent Entry
			if p.UnifiedLine {
				var ok bool
				ent, ok = entryOfCompactUnifiedWithSource(st, ci, recallUOpts, p.ClaimsSource)
				if !ok {
					continue
				}
			} else {
				ent = entryOfCompact(st, ci)
			}
			if wireState != nil {
				var keep bool
				ent, keep = applyWirePoolState(ent, wireState, p.UnifiedLine)
				if !keep {
					continue
				}
			}
			if !emit(ent, ci.key()) {
				goto done
			}
		}
	} else {
		startBase := sort.Search(view.baseEnd, func(i int) bool { return before(*from, base.items[i].key()) })
		for i := startBase; i < view.baseEnd; i++ {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return Result{}, Counts{}, err
				}
			}
			ci := base.items[i]
			if len(view.promotedIDs) > 0 && view.promotedIDs[ci.id()] {
				continue
			}
			var ent Entry
			if p.UnifiedLine {
				var ok bool
				ent, ok = entryOfCompactUnifiedWithSource(st, ci, recallUOpts, p.ClaimsSource)
				if !ok {
					continue
				}
			} else {
				ent = entryOfCompact(st, ci)
			}
			if wireState != nil {
				var keep bool
				ent, keep = applyWirePoolState(ent, wireState, p.UnifiedLine)
				if !keep {
					continue
				}
			}
			if !emit(ent, ci.key()) {
				goto done
			}
		}
	}
done:
	if !res.HasMore {
		res.After = ""
	}
	counts := view.counts
	if wireState != nil {
		snapAudit := wireState.audit.Clone()
		counts.WireAudit = &snapAudit
		if p.WireAudit != nil {
			*p.WireAudit = snapAudit.Clone()
		}
	}
	return res, counts, nil
}

// poolBaseKey identifies the room-independent non-standing compact base pool for a given *store.State.
// 4K and 16K resident budgets share one base pool (24 B/item, zero cached line strings) and keep only a tiny
// per-room standing overlay (poolRoomView) on top.
type poolBaseKey struct {
	entriesLen         int
	smallHash          uint64
	hub                bool
	hubMost            int
	today              string
	hasSum             bool
	sumHash            [16]byte
	extrasLen          int
	extrasHash         [16]byte
	ledgerLen          int
	ledgerHash         [16]byte
	hasPortrait        bool
	portraitHash       [16]byte
	peoplePortraitLen  int
	peoplePortraitHash [16]byte
	tombstonesLen      int
	tombstonesHash     [16]byte
	unifiedKey         string
	wireBacking        bool
}

// poolBase holds the sorted, immutable non-standing compactItem slice shared across resident budgets.
type poolBase struct {
	key             poolBaseKey
	items           []compactItem
	withheldCurated int
	withheldExtra   int
}

// poolRoomView holds the small per-room standing overlay (typically 20-100 items) over a shared poolBase.
type poolRoomView struct {
	room        int
	profile     string // WP-1.5 standing profile ("legacy" | "core15"); views are cached per room AND profile
	unifiedKey  string // "" for legacy formatting; non-empty when UnifiedLine is enabled
	wireAppKey  string // "" when wire applicability is off; non-empty when enabled
	standing    []item
	promotedIDs map[string]bool
	baseEnd     int
	counts      Counts
	wireState   *wirePoolState
	w2WireCache atomic.Pointer[[]w2WireCacheEntry]
	w2WireSF    poolSFGroup[w2WireCacheKey, *wirePoolState]
}

type poolFastKey struct {
	st          *store.State
	entriesLen  int
	sum         *profile.Summary
	extrasPtr   *Extra
	extrasLen   int
	extrasGen   uint64
	hub         bool
	hubMost     int
	asOfDay     string
	profile     string
	unifiedKey  string
	wireBacking bool
	wireAppKey  string
}

func makePoolFastKey(st *store.State, sum *profile.Summary, extras []Extra, extrasGen uint64, hub bool, asOfDay, profile, unifiedKey string, wireBacking bool, wireAppKey string) poolFastKey {
	var ep *Extra
	if len(extras) > 0 {
		ep = unsafe.SliceData(extras)
	}
	hm := 0
	if hub {
		hm = hubPoolMost
	}
	return poolFastKey{
		st:          st,
		entriesLen:  len(st.Entries),
		sum:         sum,
		extrasPtr:   ep,
		extrasLen:   len(extras),
		extrasGen:   extrasGen,
		hub:         hub,
		hubMost:     hm,
		asOfDay:     asOfDay,
		profile:     NormalizeStandingProfile(profile),
		unifiedKey:  unifiedKey,
		wireBacking: wireBacking,
		wireAppKey:  wireAppKey,
	}
}

type poolBaseEntry struct {
	base     *poolBase
	views    []*poolRoomView
	fastKeys []poolFastKey
}

func (be *poolBaseEntry) hasFastKey(fk poolFastKey) bool {
	for i := range be.fastKeys {
		if be.fastKeys[i] == fk {
			return true
		}
	}
	return false
}

func (be *poolBaseEntry) addFastKey(fk poolFastKey) {
	if be.hasFastKey(fk) {
		return
	}
	const maxFastKeys = 4
	if len(be.fastKeys) >= maxFastKeys {
		copy(be.fastKeys, be.fastKeys[1:])
		be.fastKeys[len(be.fastKeys)-1] = fk
		return
	}
	be.fastKeys = append(be.fastKeys, fk)
}

const (
	maxPoolCache     = 2
	maxPoolBaseCache = 2
)

// pagePoolCache caches the shared compact non-standing base pool and per-room standing views for the active
// snapshot *store.State so paginated 4K and 16K memory.entries RPCs share one compact base instead of duplicating
// ~17K items and cached line strings across rooms. Switching to a new *store.State replaces the active state and
// releases the old snapshot for GC.
var pagePoolCache struct {
	mu    sync.RWMutex
	gen   uint64
	st    *store.State
	bases []poolBaseEntry
}

var (
	poolFastPathHits atomic.Int64
	poolHashComputes atomic.Int64
	poolBaseBuilds   atomic.Int64
)

// PagePoolCacheStats returns monotonic diagnostic counters for pagePoolView fast-path hits,
// full FNV-128a hash computations, and cold poolBase builds.
func PagePoolCacheStats() (fastHits, hashComputes, baseBuilds int64) {
	return poolFastPathHits.Load(), poolHashComputes.Load(), poolBaseBuilds.Load()
}

type poolSFCall[V any] struct {
	wg  sync.WaitGroup
	val V
}

type poolSFGroup[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*poolSFCall[V]
}

func (g *poolSFGroup[K, V]) Do(key K, fn func() V) V {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[K]*poolSFCall[V])
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val
	}
	c := &poolSFCall[V]{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()
	c.val = fn()
	return c.val
}

type poolBaseBuildKey struct {
	st  *store.State
	key poolBaseKey
}

type poolViewBuildKey struct {
	st         *store.State
	key        poolBaseKey
	room       int
	profile    string
	unifiedKey string
	wireAppKey string
}

type poolPair struct {
	base *poolBase
	view *poolRoomView
}

var (
	poolBaseSF poolSFGroup[poolBaseBuildKey, *poolBase]
	poolViewSF poolSFGroup[poolViewBuildKey, poolPair]
)

// ClearPagePoolCache releases any cached *store.State, standing set, backfill Tags cache, and recall skeleton
// graph references immediately so old snapshots become eligible for GC right after Publish instead of waiting
// for the next RPC (v0.7 PR-1 / PR-0 §4.2 fix).
func ClearPagePoolCache() {
	pagePoolCache.mu.Lock()
	pagePoolCache.gen++
	pagePoolCache.st = nil
	pagePoolCache.bases = nil
	pagePoolCache.mu.Unlock()

	backfillTagsCache.mu.Lock()
	backfillTagsCache.gen++
	backfillTagsCache.st = nil
	backfillTagsCache.vals = nil
	backfillTagsCache.mu.Unlock()

	standingCache.Lock()
	standingCache.st = nil
	standingCache.key = ""
	standingCache.set = nil
	standingCache.Unlock()

	recall.ClearSkeletonCache()
}

// CacheRetained reports whether any package-level snapshot cache currently retains a state or graph pointer.
func CacheRetained() (poolState, standingState, skeletonGraph bool) {
	pagePoolCache.mu.RLock()
	poolState = pagePoolCache.st != nil || len(pagePoolCache.bases) > 0
	pagePoolCache.mu.RUnlock()

	backfillTagsCache.mu.RLock()
	if backfillTagsCache.st != nil || len(backfillTagsCache.vals) > 0 {
		poolState = true
	}
	backfillTagsCache.mu.RUnlock()

	standingCache.Lock()
	standingState = standingCache.st != nil || len(standingCache.set) > 0
	standingCache.Unlock()

	skeletonGraph = recall.SkeletonCacheRetained()
	return poolState, standingState, skeletonGraph
}

func unifiedLineCacheKey(unifiedLine bool, session *settle.SessionFacts) string {
	if !unifiedLine {
		return ""
	}
	if session == nil {
		return "1"
	}
	return "1|" + sessionCacheKey(session)
}

func pagePoolView(st *store.State, sum *profile.Summary, extras []Extra, room int, hub bool, asOfDay string, extrasGen uint64, continuation bool, profile string, unifiedLine bool, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool, wireAppKey string, wireOpts *WireFoldOptions) (*poolBase, *poolRoomView) {
	profile = NormalizeStandingProfile(profile)
	unifiedKey := unifiedAndClaimsCacheKey(unifiedLine, session, claimsSrc)
	// For large immutable snapshots (> 64 entries):
	//   - Continuation pages (After != "") and callers passing an immutable ExtrasGen take the O(1)
	//     pointer/header fast path, skipping full FNV-128a hashing on pages 2..95 (and repeat reads);
	//   - Direct page-1 calls with ExtrasGen == 0 still hash once so tests that mutate sum/extras in place
	//     invalidate immediately.
	recordFast := len(st.Entries) > smallStateFingerprintMax
	useFast := recordFast && (extrasGen != 0 || continuation)
	var fkey poolFastKey
	if recordFast {
		fkey = makePoolFastKey(st, sum, extras, extrasGen, hub, asOfDay, profile, unifiedKey, wireBacking, wireAppKey)
	}
	if useFast {
		pagePoolCache.mu.RLock()
		if pagePoolCache.st == st {
			for i := range pagePoolCache.bases {
				be := &pagePoolCache.bases[i]
				if be.hasFastKey(fkey) {
					for _, v := range be.views {
						if v.room == room && v.profile == profile && v.unifiedKey == unifiedKey && v.wireAppKey == wireAppKey {
							base, view := be.base, v
							pagePoolCache.mu.RUnlock()
							poolFastPathHits.Add(1)
							return base, view
						}
					}
					break
				}
			}
		}
		pagePoolCache.mu.RUnlock()
	}

	poolHashComputes.Add(1)
	bkey := makePoolBaseKey(st, sum, extras, asOfDay)
	bkey.unifiedKey = unifiedKey
	bkey.wireBacking = wireBacking
	if hub {
		bkey.hub, bkey.hubMost = true, hubPoolMost
	}

	pagePoolCache.mu.RLock()
	gen := pagePoolCache.gen
	if pagePoolCache.st == st {
		for i := range pagePoolCache.bases {
			be := &pagePoolCache.bases[i]
			if be.base.key == bkey {
				for _, v := range be.views {
					if v.room == room && v.profile == profile && v.unifiedKey == unifiedKey && v.wireAppKey == wireAppKey {
						base, view := be.base, v
						needRecordFast := recordFast && !be.hasFastKey(fkey)
						pagePoolCache.mu.RUnlock()
						if needRecordFast {
							pagePoolCache.mu.Lock()
							if pagePoolCache.gen == gen && pagePoolCache.st == st {
								for j := range pagePoolCache.bases {
									if pagePoolCache.bases[j].base == base {
										pagePoolCache.bases[j].addFastKey(fkey)
										break
									}
								}
							}
							pagePoolCache.mu.Unlock()
						}
						return base, view
					}
				}
				break
			}
		}
	}
	pagePoolCache.mu.RUnlock()

	// Singleflight cold build OUTSIDE pagePoolCache.mu so concurrent cache hits never block
	// and duplicate concurrent misses coalesce into one build.
	pair := poolViewSF.Do(poolViewBuildKey{st: st, key: bkey, room: room, profile: profile, unifiedKey: unifiedKey, wireAppKey: wireAppKey}, func() poolPair {
		// Re-check cache in case another singleflight build just installed it.
		pagePoolCache.mu.RLock()
		curGen := pagePoolCache.gen
		var existingBase *poolBase
		if pagePoolCache.st == st {
			for i := range pagePoolCache.bases {
				be := &pagePoolCache.bases[i]
				if be.base.key == bkey {
					existingBase = be.base
					for _, v := range be.views {
						if v.room == room && v.profile == profile && v.unifiedKey == unifiedKey && v.wireAppKey == wireAppKey {
							base, view := be.base, v
							pagePoolCache.mu.RUnlock()
							return poolPair{base: base, view: view}
						}
					}
					break
				}
			}
		}
		pagePoolCache.mu.RUnlock()

		base := existingBase
		if base == nil {
			base = poolBaseSF.Do(poolBaseBuildKey{st: st, key: bkey}, func() *poolBase {
				pagePoolCache.mu.RLock()
				if pagePoolCache.st == st {
					for i := range pagePoolCache.bases {
						if pagePoolCache.bases[i].base.key == bkey {
							b := pagePoolCache.bases[i].base
							pagePoolCache.mu.RUnlock()
							return b
						}
					}
				}
				pagePoolCache.mu.RUnlock()

				poolBaseBuilds.Add(1)
				b := buildPoolBase(st, sum, extras, hub, asOfDay, unifiedLine, session, claimsSrc, wireBacking)
				b.key = bkey
				return b
			})
		}

		view := buildPoolRoomView(st, base, sum, extras, room, hub, asOfDay, profile, unifiedLine, session, claimsSrc, wireAppKey, wireOpts)

		pagePoolCache.mu.Lock()
		if pagePoolCache.gen == curGen {
			if pagePoolCache.st != st {
				pagePoolCache.st = st
				pagePoolCache.bases = nil
			}
			baseIdx := -1
			for i := range pagePoolCache.bases {
				if pagePoolCache.bases[i].base.key == bkey {
					baseIdx = i
					break
				}
			}
			if baseIdx < 0 {
				pbe := poolBaseEntry{base: base}
				if recordFast {
					pbe.addFastKey(fkey)
				}
				if len(pagePoolCache.bases) >= maxPoolBaseCache {
					copy(pagePoolCache.bases, pagePoolCache.bases[1:])
					pagePoolCache.bases[len(pagePoolCache.bases)-1] = pbe
					baseIdx = len(pagePoolCache.bases) - 1
				} else {
					pagePoolCache.bases = append(pagePoolCache.bases, pbe)
					baseIdx = len(pagePoolCache.bases) - 1
				}
			} else if recordFast {
				pagePoolCache.bases[baseIdx].addFastKey(fkey)
			}
			be := &pagePoolCache.bases[baseIdx]
			foundView := false
			for _, v := range be.views {
				if v.room == room && v.profile == profile && v.unifiedKey == unifiedKey && v.wireAppKey == wireAppKey {
					foundView = true
					break
				}
			}
			if !foundView {
				if len(be.views) >= maxPoolCache {
					copy(be.views, be.views[1:])
					be.views[len(be.views)-1] = view
				} else {
					be.views = append(be.views, view)
				}
			}
		}
		pagePoolCache.mu.Unlock()
		return poolPair{base: base, view: view}
	})
	return pair.base, pair.view
}

// buildPoolBase builds the room-independent sorted compactItem base pool (24 B/item, zero cached line strings).
// With hub set, non-active items are counted in withheldCurated/withheldExtra and omitted from items; any item
// later promoted into a room's standing set is surfaced by buildPoolRoomView and adjusts Withheld accordingly.
func buildPoolBase(st *store.State, sum *profile.Summary, extras []Extra, hub bool, asOfDay string, unifiedLine bool, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool) *poolBase {
	views := collectV05Views(extras)
	tombstones := collectRejectedLineages(extras)
	var recallUOpts exitline.Options
	if unifiedLine {
		recallUOpts = recallUnifiedLineOptions(asOfDay, session)
	}
	claimsOn := !unifiedLine && !wireBacking && claimsSrc.Active()
	size := len(st.Entries)
	if hub {
		size = min(size, hubPoolMost+64)
	}
	items := make([]compactItem, 0, size+len(extras)+len(views.ledger)+len(views.people)*2+16)
	seenIDs := make(map[string]bool, len(st.Entries)+len(extras)+len(views.ledger)+len(views.people)*2)
	withheldCurated := 0
	withheldExtra := 0

	addSynthetic := func(it item) {
		id := it.id()
		if id == "" || seenIDs[id] {
			return
		}
		seenIDs[id] = true
		active := it.status() == "active"
		if hub && !active {
			withheldExtra++
			return
		}
		var flags uint8
		if active {
			flags |= compactActive
		}
		cx := &compactExtra{x: *it.x, last: it.last, backingIDs: it.backingIDs}
		items = append(items, compactItem{cx: cx, rank: int32(it.rank), flags: flags})
	}

	for _, e := range st.Entries {
		if !Pageable(st, e) || !idRe.MatchString(e.ID) {
			continue
		}
		line := strings.TrimSpace(recall.Line(e))
		if line == "" {
			continue
		}
		if isEntryTombstoned(e, line, tombstones) {
			continue
		}
		if claimsOn && !claimsRecallAllowEntry(st, e, asOfDay, session, claimsSrc) {
			continue
		}
		seenIDs[e.ID] = true
		active := Status(e) == "active"
		if hub && !active {
			withheldCurated++
			continue
		}
		var flags uint8
		if active {
			flags |= compactActive
		}
		if !Tagged(st, e) {
			flags |= compactBackfilled
		}
		items = append(items, compactItem{
			e:     e,
			rank:  int32(RankAsOf(e, asOfDay)),
			flags: flags,
		})
	}
	for _, pit := range profileItems(st, sum, extras, tombstones, asOfDay, claimsSrc, nil) {
		addSynthetic(pit)
	}
	for _, x := range extras {
		e, ok := normalizeExtraEntry(st, x, seenIDs)
		if !ok {
			continue
		}
		if unifiedLine {
			txt, keep := formatOverviewRecallUnifiedWithSource(st, x, recallUOpts, claimsSrc)
			if !keep {
				continue
			}
			e.Text = txt
		} else if claimsOn {
			backingIDs := mergeUniqueStrings(x.CoveredIDs, x.Evidence)
			if !claimsRecallAllowBacking(st, e.ID, backingIDs, asOfDay, session, claimsSrc) {
				continue
			}
		}
		addSynthetic(item{x: &e, standing: false, rank: e.Rank, last: x.Last, backingIDs: x.Evidence})
	}
	for _, it := range ledgerPoolItemsWithUnified(st, views.ledger, nil, seenIDs, unifiedLine, recallUOpts, asOfDay, session, claimsSrc, wireBacking) {
		addSynthetic(it)
	}
	for _, it := range portraitPoolItemsWithClaims(st, views.portrait, nil, seenIDs, unifiedLine, recallUOpts, asOfDay, session, claimsSrc, wireBacking) {
		addSynthetic(it)
	}
	for _, it := range personPortraitPoolItems(st, views.people, seenIDs) {
		addSynthetic(it)
	}
	sort.Slice(items, func(i, j int) bool { return before(items[i].key(), items[j].key()) })
	if cap(items) > len(items) {
		trimmed := make([]compactItem, len(items))
		copy(trimmed, items)
		items = trimmed
	}
	return &poolBase{
		items:           items,
		withheldCurated: withheldCurated,
		withheldExtra:   withheldExtra,
	}
}

func normalizeExtraEntry(st *store.State, x Extra, seenIDs map[string]bool) (Entry, bool) {
	e := x.Entry
	if !idRe.MatchString(e.ID) || strings.TrimSpace(e.Text) == "" || st.Entries[e.ID] != nil || strings.HasPrefix(e.ID, "profile:") || seenIDs[e.ID] {
		return Entry{}, false
	}
	e.Text = clip(strings.TrimSpace(e.Text), MaxText)
	if !facetRe.MatchString(e.Facet) {
		e.Facet = ""
	}
	if !spaceRe.MatchString(e.OriginSpace) {
		e.OriginSpace = ""
	}
	e.Categories = e.Categories[:min(len(e.Categories), MaxCats)]
	e.Subjects = collectBoundedSubjects(e.Subjects)
	e.Rank = min(max(e.Rank, 0), 1000)
	e.Standing = false
	if e.Status == "" {
		e.Status = "active"
	}
	return e, true
}

// buildPoolRoomView computes the small room-specific standing overlay and exact Counts over a shared poolBase.
func buildPoolRoomView(st *store.State, base *poolBase, sum *profile.Summary, extras []Extra, room int, hub bool, asOfDay, profile string, unifiedLine bool, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireAppKey string, wireOpts *WireFoldOptions) *poolRoomView {
	profile = NormalizeStandingProfile(profile)
	unifiedKey := unifiedAndClaimsCacheKey(unifiedLine, session, claimsSrc)
	views := collectV05Views(extras)
	tombstones := collectRejectedLineages(extras)
	stand := standingSet(st, extras, room, asOfDay, profile, unifiedLine, session, claimsSrc, wireOpts != nil)

	var standingItems []item
	var promotedIDs map[string]bool
	promotedWithheld := 0

	if len(stand) > 0 {
		standingItems = make([]item, 0, len(stand))
		promotedIDs = make(map[string]bool, len(stand))
		// Track ID precedence matching buildPoolBase (curated -> profile -> extras -> ledger -> portrait)
		// without allocating an O(len(st.Entries)) map.
		taken := make(map[string]bool, len(stand)+len(extras)+len(views.ledger)+16)

		// 1. Curated entries promoted to standing.
		for id, c := range stand {
			e := st.Entries[id]
			if e == nil || !Pageable(st, e) || !idRe.MatchString(e.ID) {
				continue
			}
			line := strings.TrimSpace(recall.Line(e))
			if line == "" || isEntryTombstoned(e, line, tombstones) {
				continue
			}
			taken[id] = true
			if hub && Status(e) != "active" {
				promotedWithheld++
			} else {
				promotedIDs[id] = true
			}
			standingItems = append(standingItems, item{
				e:        e,
				standing: true,
				rank:     c.rank,
				last:     e.Last,
				text:     c.text,
			})
		}

		// Record any profile item IDs (typically <= 16) so later synthetic layers respect precedence.
		for _, pit := range profileItems(st, sum, extras, tombstones, asOfDay, claimsSrc, nil) {
			if id := pit.id(); id != "" {
				taken[id] = true
			}
		}

		// Check whether a non-curated ID is shadowed by an existing valid curated entry.
		shadowedByCurated := func(id string) bool {
			if taken[id] {
				return true
			}
			e := st.Entries[id]
			if e == nil || !Pageable(st, e) || !idRe.MatchString(e.ID) {
				return false
			}
			line := strings.TrimSpace(recall.Line(e))
			if line == "" || isEntryTombstoned(e, line, tombstones) {
				return false
			}
			taken[id] = true
			return true
		}

		// 2. Extras (overview contracts/principles) promoted to standing.
		for _, x := range extras {
			e, ok := normalizeExtraEntry(st, x, taken)
			if !ok {
				continue
			}
			taken[e.ID] = true
			if c, ok := stand[e.ID]; ok {
				if hub && e.Status != "active" {
					promotedWithheld++
				} else {
					promotedIDs[e.ID] = true
				}
				e.Standing, e.Rank, e.Text = true, c.rank, c.text
				if x.GuardrailExempt {
					e.Categories = nil
					e.OriginSpace = ""
				}
				standingItems = append(standingItems, item{x: &e, standing: true, rank: e.Rank, last: x.Last, backingIDs: x.Evidence})
			}
		}

		// 3. Ledger items promoted to standing (also record valid ledger IDs in taken for portrait precedence).
		for _, it := range ledgerPoolItems(st, views.ledger, stand, taken) {
			id := it.id()
			if id == "" || shadowedByCurated(id) {
				continue
			}
			taken[id] = true
			if it.standing {
				if hub && it.status() != "active" {
					promotedWithheld++
				} else {
					promotedIDs[id] = true
				}
				standingItems = append(standingItems, it)
			}
		}

		// 4. Portrait standing claims (only emitted when present in stand; not in base.items).
		for _, it := range portraitPoolItems(st, views.portrait, stand, taken) {
			id := it.id()
			if id == "" || !it.standing || shadowedByCurated(id) {
				continue
			}
			taken[id] = true
			standingItems = append(standingItems, it)
		}

		sort.Slice(standingItems, func(i, j int) bool { return before(standingItems[i].key(), standingItems[j].key()) })
	}

	var n Counts
	if hub {
		n.Withheld = base.withheldCurated + base.withheldExtra - promotedWithheld + st.ColdPageable()
		if len(standingItems) > hubPoolMost {
			n.Capped += len(standingItems) - hubPoolMost
			standingItems = standingItems[:hubPoolMost]
		}
	}
	for _, it := range standingItems {
		n.Entries++
		n.Standing++
		if it.status() == "active" {
			n.Active++
		}
		if it.e != nil && !Tagged(st, it.e) {
			n.Backfilled++
		}
	}
	baseEnd := 0
	for i, ci := range base.items {
		if len(promotedIDs) > 0 && promotedIDs[ci.id()] {
			continue
		}
		if hub && n.Entries >= hubPoolMost {
			n.Capped++
			continue
		}
		n.Entries++
		if ci.flags&compactActive != 0 {
			n.Active++
		}
		if ci.flags&compactBackfilled != 0 {
			n.Backfilled++
		}
		baseEnd = i + 1
	}
	if len(promotedIDs) == 0 {
		promotedIDs = nil
	}
	var wireState *wirePoolState
	if wireOpts != nil {
		wireState = buildWirePoolState(st, standingItems, base.items, baseEnd, promotedIDs, *wireOpts)
	}
	return &poolRoomView{
		room:        room,
		profile:     profile,
		unifiedKey:  unifiedKey,
		wireAppKey:  wireAppKey,
		standing:    standingItems,
		promotedIDs: promotedIDs,
		baseEnd:     baseEnd,
		counts:      n,
		wireState:   wireState,
	}
}

// status is the protocol status the item is answered with (entryOf: Status for a curated entry, its own for one made
// elsewhere, active when unset).
func (it item) status() string {
	if it.e != nil {
		return Status(it.e)
	}
	if it.x.Status == "" {
		return "active"
	}
	return it.x.Status
}

func makePoolBaseKey(st *store.State, sum *profile.Summary, extras []Extra, asOfDay string) poolBaseKey {
	k := poolBaseKey{
		entriesLen: len(st.Entries),
		smallHash:  smallStateFingerprint(st),
		today:      asOfDay,
		hasSum:     sum != nil,
		extrasLen:  len(extras),
	}
	if sum != nil {
		k.sumHash = profileFingerprint(sum)
	}
	if len(extras) > 0 {
		k.extrasHash = extrasFingerprint(extras)
		views := collectV05Views(extras)
		if len(views.ledger) > 0 {
			k.ledgerLen = len(views.ledger)
			k.ledgerHash = ledgerFingerprint(views.ledger)
		}
		if len(views.portrait) > 0 {
			k.hasPortrait = true
			k.portraitHash = portraitFingerprint(views.portrait)
		}
		if len(views.people) > 0 {
			k.peoplePortraitLen = len(views.people)
			k.peoplePortraitHash = peoplePortraitFingerprint(views.people)
		}
		if ts := collectRejectedLineages(extras); len(ts) > 0 {
			k.tombstonesLen = len(ts)
			k.tombstonesHash = tombstonesFingerprint(ts)
		}
	}
	return k
}

func collectRejectedLineages(extras []Extra) []entry.LineageTombstone {
	var out []entry.LineageTombstone
	add := func(ts entry.LineageTombstone) {
		c := ts.Canonical()
		if c.TextFingerprint != "" {
			c.TextFingerprint = norm.Q(c.TextFingerprint)
		}
		if !c.Empty() {
			out = append(out, c)
		}
	}
	for _, x := range extras {
		if x.L1Kind == extraKindTombstone {
			add(entry.LineageTombstone{
				LedgerRef:       x.Group,
				EvidenceIDs:     x.CoveredIDs,
				TextFingerprint: x.Body,
				MarkedAt:        x.Last,
				Reason:          x.Suffix,
			})
		}
		for _, ts := range x.RejectedLineages {
			add(ts)
		}
	}
	return out
}

func tombstonesFingerprint(list []entry.LineageTombstone) [16]byte {
	h := fnv.New128a()
	hashInt(h, len(list))
	for i := range list {
		ts := &list[i]
		hashString(h, ts.LedgerRef)
		hashStrings(h, ts.EvidenceIDs)
		hashString(h, ts.TextFingerprint)
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func isEntryTombstoned(e *entry.Entry, line string, tombstones []entry.LineageTombstone) bool {
	if e == nil || len(tombstones) == 0 {
		return false
	}
	ids := make([]string, 0, 1+len(e.Members))
	if e.ID != "" {
		ids = append(ids, e.ID)
	}
	ids = append(ids, e.Members...)
	lineQ := norm.Q(line)
	textQ := norm.Q(e.Text)
	for _, ts := range tombstones {
		if ts.MatchesLineage(e.LedgerRef, ids) {
			return true
		}
		if ts.TextFingerprint != "" && ((lineQ != "" && lineQ == ts.TextFingerprint) || (textQ != "" && textQ == ts.TextFingerprint)) {
			return true
		}
	}
	return false
}

const smallStateFingerprintMax = 64

// smallStateFingerprint computes an order-independent fingerprint of entry metadata for small states (<= 64 entries)
// so tests that mutate entry fields in-place on the same *store.State never see stale cached counts; large production
// states are immutable snapshots from Live.Snapshot() and skip this O(N) scan.
func smallStateFingerprint(st *store.State) uint64 {
	if len(st.Entries) > smallStateFingerprintMax {
		return 0
	}
	var acc uint64
	for id, e := range st.Entries {
		h := fnv.New64a()
		hashString(h, id)
		if e != nil {
			hashBool(h, e.Tagged)
			hashBool(h, e.Pinned)
			hashString(h, string(e.Status))
			hashString(h, e.Text)
			hashString(h, e.Updated)
			hashString(h, e.Last)
			hashInt(h, e.Count)
			hashString(h, e.LedgerRef)
		}
		acc ^= h.Sum64()
	}
	if st.Graph != nil && len(st.Graph.Nodes) <= smallStateFingerprintMax {
		for id, n := range st.Graph.Nodes {
			h := fnv.New64a()
			hashString(h, "gn:"+id)
			if n != nil {
				hashString(h, n.Name)
				hashString(h, n.Status)
				hashString(h, n.MergedInto)
				hashInt(h, len(n.Aliases))
				for _, al := range n.Aliases {
					hashString(h, al.Name)
					hashString(h, al.From)
				}
			}
			acc ^= h.Sum64()
		}
	}
	return acc
}

func hashString(h hash.Hash, s string) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(len(s)))
	_, _ = h.Write(b[:])
	_, _ = h.Write([]byte(s))
}

func hashInt(h hash.Hash, v int) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(v))
	_, _ = h.Write(b[:])
}

func hashBool(h hash.Hash, v bool) {
	if v {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
}

func hashStrings(h hash.Hash, ss []string) {
	hashInt(h, len(ss))
	for _, s := range ss {
		hashString(h, s)
	}
}

func profileFingerprint(sum *profile.Summary) [16]byte {
	h := fnv.New128a()
	hashInt(h, sum.SourceCount)
	hashString(h, sum.Day)
	hashString(h, sum.GeneratedAt)
	hashString(h, sum.Overview)
	hashStrings(h, sum.Recent)
	hashInt(h, len(sum.Sections))
	for _, sec := range sum.Sections {
		hashString(h, string(sec.Facet))
		hashString(h, sec.Summary)
		hashInt(h, len(sec.Points))
		for _, pt := range sec.Points {
			hashString(h, pt.Text)
		}
		hashStrings(h, sec.Subjects)
	}
	hashInt(h, len(sum.Sensitive))
	for _, sens := range sum.Sensitive {
		hashString(h, sens.Category)
		hashString(h, sens.Summary)
		hashString(h, sens.OriginSpace)
		hashInt(h, len(sens.Points))
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func extrasFingerprint(extras []Extra) [16]byte {
	h := fnv.New128a()
	hashInt(h, len(extras))
	for i := range extras {
		x := &extras[i]
		e := &x.Entry
		hashString(h, e.ID)
		hashString(h, e.Text)
		hashString(h, e.Facet)
		hashString(h, e.Status)
		hashString(h, e.OriginSpace)
		hashStrings(h, e.Categories)
		hashBool(h, e.Standing)
		hashInt(h, e.Rank)
		hashStrings(h, e.Subjects)
		hashString(h, x.Last)
		hashInt(h, x.Score)
		hashString(h, x.Kind)
		hashStrings(h, x.Evidence)
		hashString(h, x.L1Kind)
		hashBool(h, x.Hard)
		hashString(h, x.Polarity)
		hashString(h, x.Dimension)
		hashString(h, x.Group)
		hashInt(h, x.Quotes)
		hashString(h, x.Body)
		hashString(h, x.Suffix)
		hashStrings(h, x.CoveredIDs)
		hashInt(h, x.ViolationCount)
		hashBool(h, x.GuardrailExempt)
		if x.Prefix != "" || x.Situation != "" || x.Exception != "" || len(x.Poles) > 0 {
			hashString(h, x.Prefix)
			hashString(h, x.Situation)
			hashString(h, x.Exception)
			hashInt(h, len(x.Poles))
			for _, po := range x.Poles {
				hashString(h, po.Context)
				hashString(h, po.Choice)
			}
		}
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func ledgerFingerprint(items []entry.ResidentLedgerItem) [16]byte {
	h := fnv.New128a()
	hashInt(h, len(items))
	for i := range items {
		r := &items[i]
		hashString(h, r.ID)
		hashString(h, r.Kind)
		hashString(h, r.Scope)
		hashString(h, r.Polarity)
		hashString(h, r.Text)
		hashString(h, r.CompactText)
		hashString(h, r.Exception)
		hashString(h, r.Status)
		hashString(h, r.Origin)
		hashString(h, r.HardReason)
		hashBool(h, r.GuardrailExempt)
		hashInt(h, r.EvidenceCount)
		hashInt(h, r.ViolationCount)
		hashInt(h, r.RecentViol14d)
		hashInt(h, r.CounterCount)
		hashStrings(h, r.CoveredIDs)
		hashStrings(h, r.Categories)
		hashString(h, r.OriginSpace)
		hashStrings(h, r.Subjects)
		hashString(h, r.LastEvidenceAt)
		hashString(h, r.LastViolationAt)
		hashBool(h, r.UserEdited)
		if len(r.Poles) > 0 {
			hashInt(h, len(r.Poles))
			for _, po := range r.Poles {
				hashString(h, po.When)
				hashString(h, po.Choice)
			}
		}
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func portraitFingerprint(views []*entry.PortraitExportView) [16]byte {
	h := fnv.New128a()
	hashInt(h, len(views))
	for _, pv := range views {
		if pv == nil {
			hashBool(h, false)
			continue
		}
		hashBool(h, true)
		hashString(h, pv.GeneratedAt)
		hashString(h, pv.DataThrough)
		hashString(h, pv.BioOverview)
		hashInt(h, len(pv.Claims))
		for i := range pv.Claims {
			c := &pv.Claims[i]
			hashString(h, c.ID)
			hashString(h, c.Dimension)
			hashString(h, c.Text)
			hashString(h, c.Status)
			hashString(h, c.SourceKind)
			hashString(h, c.Confidence)
			hashBool(h, c.GuardrailExempt)
			hashStrings(h, c.Categories)
			hashString(h, c.OriginSpace)
			hashStrings(h, c.EvidenceIDs)
			hashStrings(h, c.Subjects)
			hashString(h, c.UpdatedAt)
		}
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func peoplePortraitFingerprint(items []entry.PersonPortraitExport) [16]byte {
	h := fnv.New128a()
	hashInt(h, len(items))
	for i := range items {
		p := &items[i]
		hashString(h, p.Person)
		hashString(h, p.Name)
		hashStrings(h, p.Aliases)
		hashInt(h, len(p.DerivedAliases))
		for _, da := range p.DerivedAliases {
			hashString(h, da.Token)
			hashString(h, da.From)
			hashString(h, da.Evidence)
		}
		hashString(h, p.PortraitTier)
		hashBool(h, p.LocalOnly)
		hashStrings(h, p.Subjects)
		hashString(h, p.PortraitSummary)
		hashStrings(h, p.Facts)
		hashStrings(h, p.Commitments)
		hashString(h, p.Advice)
		hashStrings(h, p.Inferred)
		hashStrings(h, p.UserEvals)
		hashStrings(h, p.ReportedMentions)
		hashStrings(h, p.EvidenceIDs)
		hashString(h, p.OriginSpace)
		hashString(h, p.UpdatedAt)
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func clipDay(ts string) string {
	ts = strings.TrimSpace(ts)
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}

func validSpace(space string) string {
	space = strings.TrimSpace(space)
	if spaceRe.MatchString(space) {
		return space
	}
	return ""
}

// collectBoundedSubjects deduplicates and bounds subjects to MaxSubjects (16) and MaxSubject (80 B).
// When any input carries a valid H1 "scope:project:<slug>" marker (Opus P0-5 / G1), at least 1 slot is
// strictly reserved for the primary project-scope marker so entity/occasion names can never crowd it out.
func collectBoundedSubjects(raws ...[]string) []string {
	var reservedProjectScope string
	for _, list := range raws {
		for _, s := range list {
			if isProjectScopeSubject(s) {
				if ps := ProjectScopeSubject(s); ps != "" {
					reservedProjectScope = ps
					break
				}
			}
		}
		if reservedProjectScope != "" {
			break
		}
	}

	var out []string
	seen := map[string]bool{}
	hasProjectScope := false
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || len(out) >= MaxSubjects {
			return
		}
		isPS := isProjectScopeSubject(s)
		clipped := clipUTF8Bytes(s, MaxSubject)
		if isPS {
			clipped = ProjectScopeSubject(s)
		}
		if clipped == "" {
			return
		}
		k := strings.ToLower(clipped)
		if seen[k] {
			return
		}
		// Reserve the final slot for reservedProjectScope until a scope:project:<slug> subject is placed.
		if !isPS && reservedProjectScope != "" && !hasProjectScope && len(out) >= MaxSubjects-1 {
			return
		}
		seen[k] = true
		out = append(out, clipped)
		if isPS {
			hasProjectScope = true
		}
	}
	for _, list := range raws {
		for _, s := range list {
			add(s)
		}
	}
	if reservedProjectScope != "" && !hasProjectScope && len(out) < MaxSubjects {
		k := strings.ToLower(reservedProjectScope)
		if !seen[k] {
			out = append(out, reservedProjectScope)
		}
	}
	return out
}

// clipUTF8Bytes truncates s to at most maxBytes UTF-8 bytes without splitting multi-byte runes.
func clipUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}

// clipUTF8BytesEllipsis truncates s to at most maxBytes UTF-8 bytes, appending "…" when truncated.
func clipUTF8BytesEllipsis(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ell = "…"
	if maxBytes <= len(ell) {
		return clipUTF8Bytes(s, maxBytes)
	}
	return strings.TrimRight(clipUTF8Bytes(s, maxBytes-len(ell)), " 、，,.;；:|") + ell
}

// maxPersonEntryBytes keeps person:fact and person:portrait bodies compact (<= 280 B each, v0.6 §3.5.2)
// so Hub decisions_query (3,072 B truncation window) reliably fits multiple entities/people in one answer.
const (
	maxPersonEntryBytes       = 280
	maxPersonExtraProjSubject = 3
)

// formatBoundedPersonText joins prefix + parts with " | " under a strict UTF-8 byte budget using water-filling
// across parts so shorter sections keep full text and longer sections trim fairly without dropping later sections.
func formatBoundedPersonText(prefix string, parts []string, maxBytes int) string {
	if len(parts) == 0 {
		return ""
	}
	const sep = " | "
	joined := prefix + strings.Join(parts, sep)
	if len(joined) <= maxBytes {
		return joined
	}
	// If prefix itself is unusually long, bound prefix while leaving room for body.
	if len(prefix) > maxBytes/2 {
		prefix = clipUTF8BytesEllipsis(prefix, maxBytes/2)
	}
	avail := maxBytes - len(prefix) - len(sep)*(len(parts)-1)
	if avail <= 0 {
		return clipUTF8BytesEllipsis(joined, maxBytes)
	}
	// Water-filling allocation: parts shorter than the fair share take only what they need,
	// redistributing unused bytes to longer parts.
	caps := make([]int, len(parts))
	fixed := make([]bool, len(parts))
	rem := avail
	remCount := len(parts)
	for remCount > 0 {
		share := rem / remCount
		progressed := false
		for i, p := range parts {
			if fixed[i] {
				continue
			}
			if len(p) <= share {
				caps[i] = len(p)
				fixed[i] = true
				rem -= len(p)
				remCount--
				progressed = true
			}
		}
		if !progressed {
			extra := rem % remCount
			for i := range parts {
				if fixed[i] {
					continue
				}
				c := share
				if extra > 0 {
					c++
					extra--
				}
				caps[i] = c
				fixed[i] = true
			}
			break
		}
	}
	clipped := make([]string, len(parts))
	for i, p := range parts {
		clipped[i] = clipUTF8BytesEllipsis(p, caps[i])
	}
	out := prefix + strings.Join(clipped, sep)
	if len(out) > maxBytes {
		return clipUTF8BytesEllipsis(out, maxBytes)
	}
	return out
}

// AttachDerivedAliases returns a shallow copy of items with read-only graph DerivedAliases attached from st
// (v0.6 P0-7, I-7). It NEVER mutates st, st.Contacts, Contact.Aliases, or any input item's Aliases slice.
func AttachDerivedAliases(st *store.State, items []entry.PersonPortraitExport) []entry.PersonPortraitExport {
	if len(items) == 0 {
		return items
	}
	out := make([]entry.PersonPortraitExport, len(items))
	copy(out, items)
	if st == nil || st.Graph == nil {
		return out
	}
	byPerson := graph.PersonDerivedAliasesFromGraph(st)
	if len(byPerson) == 0 {
		return out
	}
	for i := range out {
		derived := byPerson[out[i].Person]
		if len(derived) == 0 {
			continue
		}
		merged := slices.Clone(out[i].DerivedAliases)
		seen := map[string]bool{}
		for _, da := range merged {
			if k := strings.ToLower(strings.TrimSpace(da.Token)); k != "" {
				seen[k] = true
			}
		}
		for _, da := range derived {
			if k := strings.ToLower(strings.TrimSpace(da.Token)); k != "" && !seen[k] {
				seen[k] = true
				merged = append(merged, da)
			}
		}
		out[i].DerivedAliases = merged
	}
	return out
}

// ledgerPoolItems converts v0.5 ResidentLedgerItems into memory.entries items, honoring standing winners,
// guardrail exemption, ops-runbook recall rank, and sensitive scene gating.
func ledgerPoolItems(st *store.State, items []entry.ResidentLedgerItem, stand map[string]standing, seenIDs map[string]bool) []item {
	return ledgerPoolItemsWithUnified(st, items, stand, seenIDs, false, exitline.Options{}, "", nil, nil, false)
}

func ledgerPoolItemsWithUnified(st *store.State, items []entry.ResidentLedgerItem, stand map[string]standing, seenIDs map[string]bool, unifiedLine bool, uOpts exitline.Options, asOfDay string, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool) []item {
	if len(items) == 0 {
		return nil
	}
	out := make([]item, 0, len(items))
	localSeen := map[string]bool{}
	for _, r := range items {
		status := strings.ToLower(strings.TrimSpace(r.Status))
		var wireStatus string
		switch status {
		case entry.LedgerStatusActive, entry.LedgerStatusHard:
			wireStatus = "active"
		case entry.LedgerStatusProposed:
			wireStatus = "candidate"
		default:
			continue // demoted and retired ledger rules never enter memory.entries
		}
		id := ledgerItemID(st, r)
		if id == "" || seenIDs[id] || localSeen[id] {
			continue
		}
		rawText := r.EffectiveText()
		if rawText == "" {
			continue
		}
		localSeen[id] = true

		text := rawText + ledgerExceptionSuffix(r.Exception)
		if unifiedLine && stand == nil {
			uText, keep := formatLedgerRecallUnifiedWithSource(st, id, r, uOpts, claimsSrc)
			if !keep {
				continue
			}
			text = uText
		} else if !unifiedLine && !wireBacking && stand == nil && claimsSrc.Active() {
			if !claimsRecallAllowBacking(st, id, r.CoveredIDs, asOfDay, session, claimsSrc) {
				continue
			}
		}
		kind := strings.ToLower(strings.TrimSpace(r.Kind))
		ops := isLedgerOpsRunbook(r)
		cats := ledgerEffectiveCategories(r)
		space := ""
		if !r.GuardrailExempt {
			space = validSpace(r.OriginSpace)
		}

		facet := string(entry.Interaction)
		switch {
		case ops:
			facet = string(entry.Tools)
		case kind == entry.LedgerKindGuardrail || kind == entry.LedgerKindCognitivePattern:
			facet = string(entry.Persona)
		case kind == entry.LedgerKindPrinciple:
			facet = string(entry.Judgement)
		}

		rank := 910
		switch {
		case status == entry.LedgerStatusHard:
			rank = 945
		case kind == entry.LedgerKindGuardrail:
			rank = 935
		case len(cats) > 0 || space != "":
			rank = 900
		case ops:
			rank = 880
		}

		var scopeTags []string
		var projectScopeTags []string
		if sc := strings.TrimSpace(r.Scope); sc != "" && !strings.EqualFold(sc, "global") {
			scLower := strings.ToLower(sc)
			isProjectScope := strings.HasPrefix(scLower, "project:") || strings.HasPrefix(scLower, ProjectScopePrefix)
			bare := sc
			for _, p := range []string{ProjectScopePrefix, "project:", "runtime:", "object:"} {
				if len(bare) >= len(p) && strings.EqualFold(bare[:len(p)], p) {
					bare = strings.TrimSpace(bare[len(p):])
				}
			}
			if bare != "" {
				scopeTags = append(scopeTags, bare)
				if isProjectScope {
					if ps := ProjectScopeSubject(bare); ps != "" {
						projectScopeTags = append(projectScopeTags, ps)
					}
				}
			}
		}
		var enriched []string
		enrichUserOwnedSubjects(rawText+" "+r.Exception, func(s string) { enriched = append(enriched, s) })
		subjs := collectBoundedSubjects(r.Subjects, scopeTags, enriched, projectScopeTags)

		e := Entry{
			ID:          id,
			Text:        clip(text, MaxText),
			Facet:       facet,
			Status:      wireStatus,
			OriginSpace: space,
			Categories:  cats[:min(len(cats), MaxCats)],
			Standing:    false,
			Rank:        rank,
			Subjects:    subjs,
		}
		// A proposed rule reaches standing only through Band 0: compileStanding admits it when the ledger marked it
		// HotSlotEligible (which already applies the shadow switch), exactly as a candidate L0 Fast-Path entry.
		liveOrHot := wireStatus == "active" || (status == entry.LedgerStatusProposed && r.HotSlotEligible)
		if liveOrHot && !ops && (r.GuardrailExempt || (len(cats) == 0 && space == "")) {
			if c, ok := stand[id]; ok {
				e.Standing = true
				e.Rank = c.rank
				e.Text = clip(c.text, MaxText)
				e.Categories = nil
				e.OriginSpace = ""
			}
		}
		lastDay := clipDay(r.LastEvidenceAt)
		if lv := clipDay(r.LastViolationAt); lv > lastDay {
			lastDay = lv
		}
		out = append(out, item{x: &e, standing: e.Standing, rank: e.Rank, last: lastDay, backingIDs: r.CoveredIDs})
	}
	return out
}

var portraitDimMeta = map[string]struct {
	title    string
	rank     int
	subjects []string
}{
	entry.PortraitDimGuardrails:             {title: "我的画像·防误读边界", rank: 988, subjects: []string{"我的画像", "防误读边界", "护栏", "边界", "portrait", "guardrails"}},
	entry.PortraitDimIdentityStage:          {title: "我的画像·身份与转型处境", rank: 985, subjects: []string{"我的画像", "我是谁", "身份", "处境", "关于我", "portrait", "identity"}},
	entry.PortraitDimValuesBeliefs:          {title: "我的画像·价值观与信念", rank: 975, subjects: []string{"我的画像", "我是谁", "价值观", "信念", "原则", "portrait", "values"}},
	entry.PortraitDimThinkingDecision:       {title: "我的画像·思维与决策风格", rank: 975, subjects: []string{"我的画像", "思维风格", "决策风格", "判断方式", "portrait", "thinking", "decision"}},
	entry.PortraitDimCommunicationCognition: {title: "我的画像·沟通与认知模式", rank: 980, subjects: []string{"我的画像", "沟通模式", "认知模式", "表达风格", "portrait", "communication"}},
	entry.PortraitDimNonWorkInterests:       {title: "我的画像·非工作特质与兴趣", rank: 965, subjects: []string{"我的画像", "兴趣", "爱好", "非工作", "portrait", "interests"}},
	entry.PortraitDimEmotionStress:          {title: "我的画像·情绪与压力模式", rank: 920, subjects: []string{"我的画像", "情绪", "压力", "心理", "portrait", "emotion"}},
	entry.PortraitDimRelationshipsFamily:    {title: "我的画像·关系与家庭", rank: 920, subjects: []string{"我的画像", "关系", "家庭", "亲友", "portrait", "relationships"}},
	entry.PortraitDimHealthLifestyle:        {title: "我的画像·健康与作息", rank: 920, subjects: []string{"我的画像", "健康", "作息", "睡眠", "portrait", "health"}},
	entry.PortraitDimFinanceLegal:           {title: "我的画像·财务与身份事务", rank: 920, subjects: []string{"我的画像", "财务", "身份事务", "税务", "portrait", "finance"}},
}

// portraitPoolItems converts v0.5 PortraitExportView snapshots into memory.entries items (§4.5):
//   - portrait:overview & general portrait:<dim> (Standing=false, Categories=nil, Rank 965-990)
//   - standing-selected Band 1A guardrails and Band 1B core positioning claims (Standing=true)
//   - sensitive 4 dimensions -> portrait:cat:<cat>:<id> (100% Standing=false, exact sensitive Categories, Rank 920)
func portraitPoolItems(st *store.State, views []*entry.PortraitExportView, stand map[string]standing, seenIDs map[string]bool) []item {
	return portraitPoolItemsWithClaims(st, views, stand, seenIDs, false, exitline.Options{}, "", nil, nil, false)
}

func portraitPoolItemsWithUnified(st *store.State, views []*entry.PortraitExportView, stand map[string]standing, seenIDs map[string]bool, unifiedLine bool, uOpts exitline.Options, wireBacking bool) []item {
	return portraitPoolItemsWithClaims(st, views, stand, seenIDs, unifiedLine, uOpts, "", nil, nil, wireBacking)
}

func portraitPoolItemsWithClaims(st *store.State, views []*entry.PortraitExportView, stand map[string]standing, seenIDs map[string]bool, unifiedLine bool, uOpts exitline.Options, asOfDay string, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool) []item {
	return portraitPoolItemsWithAudit(st, views, stand, seenIDs, unifiedLine, uOpts, asOfDay, session, claimsSrc, wireBacking, nil)
}

func portraitPoolItemsWithAudit(st *store.State, views []*entry.PortraitExportView, stand map[string]standing, seenIDs map[string]bool, unifiedLine bool, uOpts exitline.Options, asOfDay string, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool, synthAudit *exitline.SynthesisFilterAudit) []item {
	if len(views) == 0 {
		return nil
	}
	var out []item
	localSeen := map[string]bool{}
	day := ""
	bioOverview := ""
	var bioSentences []entry.PortraitBioSentence
	dimClaims := map[string][]entry.PortraitExportClaim{}
	claimByID := map[string]entry.PortraitExportClaim{}
	var sensClaims []entry.PortraitExportClaim
	seenClaimID := map[string]bool{}
	effSrc := memsrcClaimsSource(st, claimsSrc)
	synthActive := effSrc != nil && effSrc.Active()

	for _, pv := range views {
		if pv == nil {
			continue
		}
		if d := clipDay(pv.DataThrough); d > day {
			day = d
		}
		if d := clipDay(pv.GeneratedAt); d > day {
			day = d
		}
		if bio := strings.TrimSpace(pv.BioOverview); bio != "" {
			bioOverview = bio
			bioSentences = pv.BioSentences
		}
		for _, cl := range pv.Claims {
			if !strings.EqualFold(strings.TrimSpace(cl.Status), entry.PortraitStatusConfirmed) {
				continue
			}
			text := strings.TrimSpace(cl.Text)
			if text == "" {
				continue
			}
			cid := portraitClaimID(st, cl)
			if cid != "" && seenClaimID[cid] {
				continue
			}
			if cid != "" {
				seenClaimID[cid] = true
			}
			if rawID := strings.TrimSpace(cl.ID); rawID != "" {
				claimByID[rawID] = cl
			}
			dim := strings.ToLower(strings.TrimSpace(cl.Dimension))
			cats := portraitClaimCategories(cl)
			isSens := entry.IsSensitivePortraitDim(dim) || (!cl.GuardrailExempt && (len(cats) > 0 || strings.TrimSpace(cl.OriginSpace) != ""))
			if isSens {
				sensClaims = append(sensClaims, cl)
				continue
			}
			// Emit individual standing item if selected in Band 1A or Band 1B.
			if cid != "" && !seenIDs[cid] && !localSeen[cid] {
				if c, ok := stand[cid]; ok {
					localSeen[cid] = true
					meta := portraitDimMeta[dim]
					e := Entry{
						ID:       cid,
						Text:     clip(c.text, MaxText),
						Facet:    string(entry.Persona),
						Status:   "active",
						Standing: true,
						Rank:     c.rank,
						Subjects: collectBoundedSubjects(meta.subjects, cl.Subjects),
					}
					last := clipDay(cl.UpdatedAt)
					if last == "" {
						last = day
					}
					out = append(out, item{x: &e, standing: true, rank: e.Rank, last: last, backingIDs: cl.EvidenceIDs})
				}
			}
			dimClaims[dim] = append(dimClaims[dim], cl)
		}
	}

	// Unified synthesis filtering for portrait:overview under claims_read=on
	// (applies regardless of whether wire_applicability is active).
	if bioOverview != "" && synthActive {
		bioOverview = filterPortraitBioOverview(effSrc, asOfDay, bioOverview, bioSentences, claimByID, dimClaims, synthAudit)
	}

	if bioOverview != "" && !seenIDs["portrait:overview"] && !localSeen["portrait:overview"] {
		localSeen["portrait:overview"] = true
		e := Entry{
			ID:       "portrait:overview",
			Text:     clip("我的画像总览："+bioOverview, MaxText),
			Facet:    string(entry.Persona),
			Status:   "active",
			Standing: false,
			Rank:     990,
			Subjects: []string{"我的画像", "我是谁", "关于我", "portrait", "overview"},
		}
		out = append(out, item{x: &e, standing: false, rank: e.Rank, last: day})
	}

	// Emit one recallable entry per populated general dimension (Standing=false, Categories=nil).
	generalDims := []string{
		entry.PortraitDimGuardrails,
		entry.PortraitDimIdentityStage,
		entry.PortraitDimValuesBeliefs,
		entry.PortraitDimThinkingDecision,
		entry.PortraitDimCommunicationCognition,
		entry.PortraitDimNonWorkInterests,
	}
	for _, dim := range generalDims {
		cls := dimClaims[dim]
		if len(cls) == 0 {
			continue
		}
		id := "portrait:" + dim
		if !idRe.MatchString(id) || seenIDs[id] || localSeen[id] {
			continue
		}
		meta := portraitDimMeta[dim]
		var parts []string
		var extraSubj []string
		var dimBacking []string
		last := day
		for _, cl := range cls {
			if synthActive {
				if ok, _ := portraitClaimAllowedInSynthesis(effSrc, asOfDay, cl, synthAudit); !ok {
					continue
				}
			}
			if unifiedLine && stand == nil {
				if uText, keep := formatPortraitClaimRecallUnifiedWithSource(st, cl, uOpts, claimsSrc); keep {
					parts = append(parts, strings.TrimRight(uText, "。.;；"))
				}
			} else if !unifiedLine && !wireBacking && stand == nil && claimsSrc.Active() {
				if claimsRecallAllowBacking(st, cl.ID, cl.EvidenceIDs, asOfDay, session, claimsSrc) {
					parts = append(parts, strings.TrimRight(strings.TrimSpace(cl.Text), "。.;；"))
				}
			} else {
				parts = append(parts, strings.TrimRight(strings.TrimSpace(cl.Text), "。.;；"))
			}
			extraSubj = append(extraSubj, cl.Subjects...)
			if wireBacking {
				dimBacking = append(dimBacking, cl.EvidenceIDs...)
			}
			if d := clipDay(cl.UpdatedAt); d > last {
				last = d
			}
		}
		if len(parts) == 0 {
			continue
		}
		localSeen[id] = true
		e := Entry{
			ID:       id,
			Text:     clip(meta.title+"："+strings.Join(parts, "；")+"。", MaxText),
			Facet:    string(entry.Persona),
			Status:   "active",
			Standing: false,
			Rank:     meta.rank,
			Subjects: collectBoundedSubjects(meta.subjects, extraSubj),
		}
		out = append(out, item{x: &e, standing: false, rank: e.Rank, last: last, backingIDs: dimBacking})
	}

	// Emit sensitive portrait claims as portrait:cat:<cat>:<id> — 100% Standing=false with exact sensitive Categories.
	for i, cl := range sensClaims {
		dim := strings.ToLower(strings.TrimSpace(cl.Dimension))
		cats := portraitClaimCategories(cl)
		cat := "space"
		if len(cats) > 0 {
			cat = cats[0]
		}
		rawID := sanitizeIDToken(cl.ID)
		if rawID == "" {
			rawID = strconv.Itoa(i + 1)
		}
		id := "portrait:cat:" + cat + ":" + rawID
		if !idRe.MatchString(id) || seenIDs[id] || localSeen[id] {
			continue
		}
		localSeen[id] = true
		meta := portraitDimMeta[dim]
		title := meta.title
		if title == "" {
			title = "我的画像（" + cat + "）"
		}
		last := clipDay(cl.UpdatedAt)
		if last == "" {
			last = day
		}
		claimText := strings.TrimSpace(cl.Text)
		if unifiedLine && stand == nil {
			uText, keep := formatPortraitClaimRecallUnifiedWithSource(st, cl, uOpts, claimsSrc)
			if !keep {
				continue
			}
			claimText = uText
		} else if !unifiedLine && !wireBacking && stand == nil && claimsSrc.Active() {
			if !claimsRecallAllowBacking(st, cl.ID, cl.EvidenceIDs, asOfDay, session, claimsSrc) {
				continue
			}
		}
		e := Entry{
			ID:          id,
			Text:        clip(title+"："+claimText, MaxText),
			Facet:       string(entry.Persona),
			Status:      "active",
			OriginSpace: validSpace(cl.OriginSpace),
			Categories:  cats[:min(len(cats), MaxCats)],
			Standing:    false, // HARD INVARIANT: sensitive portrait claims NEVER stand
			Rank:        920,
			Subjects:    collectBoundedSubjects(meta.subjects, []string{cat}, cl.Subjects),
		}
		out = append(out, item{x: &e, standing: false, rank: e.Rank, last: last, backingIDs: cl.EvidenceIDs})
	}
	return out
}

// personPortraitPoolItems converts v0.5/v0.6 PersonPortraitExports into dual-channel memory.entries items (§5.2, §3.5.2):
//   - person:fact:<id>:     Standing=false, Categories=nil, Rank=860; strictly objective Facts/Commitments/Advice only
//     (0 PortraitSummary, 0 Inferred, 0 UserEvals, 0 ReportedMentions), body bounded <= 280 B.
//   - person:portrait:<id>: Standing=false, Categories=["relationships"], Rank=890; Focus people deep portrait
//     (PortraitSummary + Inferred + UserEvals + speaker-attributed ReportedMentions), strictly scene-gated by hub,
//     body bounded <= 280 B.
//   - Subjects strictly enforce MaxSubjects=16 & MaxSubject=80 B in priority order:
//     CanonicalName > user-bound Contact.Aliases > read-only graph DerivedAliases > up to 3 core project subjects.
func personPortraitPoolItems(st *store.State, items []entry.PersonPortraitExport, seenIDs map[string]bool) []item {
	if len(items) == 0 {
		return nil
	}
	out := make([]item, 0, len(items)*2)
	localSeen := map[string]bool{}
	var graphDerived map[string][]entry.DerivedAlias
	graphDerivedLoaded := false

	for _, pp := range items {
		tier := strings.ToLower(strings.TrimSpace(pp.PortraitTier))
		if tier == entry.PortraitTierExcluded {
			continue
		}
		rawID := personExportRawID(pp)
		if rawID == "" {
			continue
		}
		name := strings.TrimSpace(pp.Name)
		if name == "" {
			name = rawID
		}

		// Read-only DerivedAliases resolution (NEVER written back to Contact.Aliases or card merges).
		derived := pp.DerivedAliases
		if len(derived) == 0 && st != nil && st.Graph != nil && pp.Person != "" {
			if !graphDerivedLoaded {
				graphDerived = graph.PersonDerivedAliasesFromGraph(st)
				graphDerivedLoaded = true
			}
			derived = graphDerived[pp.Person]
		}
		var derivedTokens []string
		for _, da := range derived {
			if tok := strings.TrimSpace(da.Token); tok != "" {
				derivedTokens = append(derivedTokens, tok)
			}
		}
		// Keep extra subjects (e.g. core projects) bounded to <= 3 non-duplicate tokens after name & aliases.
		priorSeen := map[string]bool{strings.ToLower(name): true}
		for _, al := range pp.Aliases {
			if k := strings.ToLower(strings.TrimSpace(al)); k != "" {
				priorSeen[k] = true
			}
		}
		for _, tok := range derivedTokens {
			if k := strings.ToLower(strings.TrimSpace(tok)); k != "" {
				priorSeen[k] = true
			}
		}
		var extraProjSubjs []string
		for _, s := range pp.Subjects {
			s = strings.TrimSpace(s)
			k := strings.ToLower(s)
			if s == "" || priorSeen[k] {
				continue
			}
			priorSeen[k] = true
			extraProjSubjs = append(extraProjSubjs, s)
			if len(extraProjSubjs) >= maxPersonExtraProjSubject {
				break
			}
		}
		subjs := collectBoundedSubjects([]string{name}, pp.Aliases, derivedTokens, extraProjSubjs)
		space := validSpace(pp.OriginSpace)
		last := clipDay(pp.UpdatedAt)

		// Channel 1: Objective person:fact:<id> (strictly zero user_eval / inferred / reported_mentions).
		factID := "person:fact:" + rawID
		if idRe.MatchString(factID) && !seenIDs[factID] && !localSeen[factID] {
			var parts []string
			if fs := trimNonEmpty(pp.Facts); len(fs) > 0 {
				parts = append(parts, "事实："+strings.Join(fs, "；"))
			}
			if cs := trimNonEmpty(pp.Commitments); len(cs) > 0 {
				parts = append(parts, "承诺："+strings.Join(cs, "；"))
			}
			if adv := strings.TrimSpace(pp.Advice); adv != "" {
				parts = append(parts, "建议："+adv)
			}
			if len(parts) > 0 {
				localSeen[factID] = true
				body := formatBoundedPersonText("人物客观信息（"+name+"）：", parts, maxPersonEntryBytes)
				e := Entry{
					ID:          factID,
					Text:        clip(body, MaxText),
					Facet:       string(entry.People),
					Status:      "active",
					OriginSpace: space,
					Categories:  nil,
					Standing:    false, // HARD INVARIANT: person facts NEVER stand
					Rank:        860,
					Subjects:    subjs,
				}
				out = append(out, item{x: &e, standing: false, rank: e.Rank, last: last, backingIDs: pp.EvidenceIDs})
			}
		}

		// Channel 2: Private person:portrait:<id> (Focus tier or default pre-filtered Focus input).
		if tier != "" && tier != entry.PortraitTierFocus {
			continue
		}
		portID := "person:portrait:" + rawID
		if idRe.MatchString(portID) && !seenIDs[portID] && !localSeen[portID] {
			var parts []string
			if sum := strings.TrimSpace(pp.PortraitSummary); sum != "" {
				parts = append(parts, "总览："+sum)
			}
			if inf := trimNonEmpty(pp.Inferred); len(inf) > 0 {
				parts = append(parts, "风格（仅供参考）："+strings.Join(inf, "；"))
			}
			if evs := trimNonEmpty(pp.UserEvals); len(evs) > 0 {
				parts = append(parts, "评价："+strings.Join(evs, "；"))
			}
			if reps := trimNonEmpty(pp.ReportedMentions); len(reps) > 0 {
				parts = append(parts, "转述："+strings.Join(reps, "；"))
			}
			if len(parts) > 0 {
				localSeen[portID] = true
				body := formatBoundedPersonText("人物画像（"+name+"）：", parts, maxPersonEntryBytes)
				e := Entry{
					ID:          portID,
					Text:        clip(body, MaxText),
					Facet:       string(entry.People),
					Status:      "active",
					OriginSpace: space,
					Categories:  []string{entry.CatRelationships}, // HARD INVARIANT: always relationships-gated
					Standing:    false,                            // HARD INVARIANT: person portraits NEVER stand
					Rank:        890,
					Subjects:    subjs,
				}
				out = append(out, item{x: &e, standing: false, rank: e.Rank, last: last, backingIDs: pp.EvidenceIDs})
			}
		}
	}
	return out
}

func trimNonEmpty(xs []string) []string {
	var out []string
	for _, s := range xs {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func profilePointTombstoned(pt profile.Point, tombstones []entry.LineageTombstone) bool {
	if len(tombstones) == 0 {
		return false
	}
	tq := norm.Q(pt.Text)
	for _, ts := range tombstones {
		if pt.ID != "" && ts.MatchesLineage("", []string{pt.ID}) {
			return true
		}
		if ts.TextFingerprint != "" && tq != "" && (tq == ts.TextFingerprint || strings.Contains(tq, ts.TextFingerprint)) {
			return true
		}
	}
	return false
}

func profileTextMatchesTombstone(text string, tombstones []entry.LineageTombstone) bool {
	if len(tombstones) == 0 {
		return false
	}
	tq := norm.Q(text)
	if tq == "" {
		return false
	}
	for _, ts := range tombstones {
		if ts.TextFingerprint != "" && (tq == ts.TextFingerprint || strings.Contains(tq, ts.TextFingerprint)) {
			return true
		}
	}
	return false
}

// profileItems converts a profile summary into memory.entries items. Profile summaries (general overview, six-facet
// summaries, and sensitive category summaries) are never standing (unified design §2.1): they stay in the recallable
// pool for on-demand lookup and UI views, with sensitive summaries carrying their exact categories and origin_space.
// Any point or overview sentence hitting a shared lineage rejection tombstone (v0.6 P0-8) is suppressed.
// When claims_read is active (regardless of wire_applicability), every point is filtered through the shared
// exitline.CheckSynthesisSources rule, cached summary prose is deterministically rebuilt from kept points whenever
// any point drops (or model overview may reflect untraceable Recent), and untraceable Recent highlights are omitted
// and counted on synthAudit.
func profileItems(st *store.State, sum *profile.Summary, extras []Extra, tombstones []entry.LineageTombstone, asOfDay string, claimsSrc *exitline.ClaimsSource, synthAudit *exitline.SynthesisFilterAudit) []item {
	if sum == nil || sum.SourceCount == 0 {
		return nil
	}
	day := sum.Day
	if day == "" && len(sum.GeneratedAt) >= 10 {
		day = sum.GeneratedAt[:10]
	}

	effSrc := memsrcClaimsSource(st, claimsSrc)
	synthActive := effSrc != nil && effSrc.Active()
	var expandPatternID func(string) []string
	if synthActive && len(extras) > 0 {
		patternBacking := make(map[string][]string, len(extras)*2)
		for _, x := range extras {
			ids := mergeUniqueStrings(x.CoveredIDs, x.Evidence)
			if len(ids) == 0 {
				continue
			}
			eid := strings.TrimSpace(x.Entry.ID)
			if eid != "" {
				patternBacking[eid] = ids
				if rest, ok := strings.CutPrefix(eid, "ov:pattern:"); ok && rest != "" {
					patternBacking["ov:"+rest] = ids
				}
				if rest, ok := strings.CutPrefix(eid, "ov:guardrail:"); ok && rest != "" {
					patternBacking["ov:"+rest] = ids
				}
				if rest, ok := strings.CutPrefix(eid, "ov:profile:"); ok && rest != "" {
					patternBacking["ov:"+rest] = ids
				}
			}
		}
		if len(patternBacking) > 0 {
			expandPatternID = func(id string) []string {
				return patternBacking[strings.TrimSpace(id)]
			}
		}
	}
	allowPoint := func(pt profile.Point) bool {
		if !synthActive {
			return true
		}
		ok, _ := exitline.CheckSynthesisSources(effSrc, settle.ClaimsContext{}, asOfDay, exitline.SynthesisSourceSpec{
			ItemID:            pt.ID,
			SourceIDs:         []string{pt.ID},
			ExpandCompositeID: expandPatternID,
		}, synthAudit)
		return ok
	}

	// Filter sections against shared lineage tombstones and claims synthesis rules
	// up front so rejected or user-excluded entries never surface via cached
	// profile:overview or profile:<facet> summaries.
	type filteredSec struct {
		sec     profile.Section
		points  []profile.Point
		dropped bool
	}
	anyDropped := false
	fsecs := make([]filteredSec, 0, len(sum.Sections))
	for _, sec := range sum.Sections {
		if len(sec.Points) == 0 {
			continue
		}
		var kept []profile.Point
		dropped := false
		for _, pt := range sec.Points {
			if profilePointTombstoned(pt, tombstones) || !allowPoint(pt) {
				dropped = true
				anyDropped = true
				continue
			}
			kept = append(kept, pt)
		}
		if len(kept) > 0 {
			fsecs = append(fsecs, filteredSec{sec: sec, points: kept, dropped: dropped})
		}
	}

	var out []item
	overviewText := strings.TrimSpace(sum.Overview)
	modelRecentRebuild := synthActive && len(sum.Recent) > 0 && sum.Mode == profile.ModeModel
	if anyDropped || modelRecentRebuild || profileTextMatchesTombstone(overviewText, tombstones) {
		var rebuilt []string
		for _, fs := range fsecs {
			for i, pt := range fs.points {
				if i >= 2 {
					break
				}
				if s := strings.TrimRight(strings.TrimSpace(pt.Text), "。.;；"); s != "" {
					rebuilt = append(rebuilt, s)
				}
			}
		}
		if len(rebuilt) > 0 {
			overviewText = strings.Join(rebuilt, "；") + "。"
		} else {
			overviewText = ""
		}
	}
	var keptRecent []string
	if synthActive {
		// profile.Summary.Recent carries plain strings without source entry IDs;
		// under claims_read=on omit the Recent tail and record untraceable telemetry.
		if len(sum.Recent) > 0 {
			synthAudit.Record(exitline.SynthesisReasonUntraceable, "profile:overview:recent")
		}
	} else {
		for _, r := range sum.Recent {
			if !profileTextMatchesTombstone(r, tombstones) {
				keptRecent = append(keptRecent, r)
			}
		}
	}
	if overviewText != "" {
		text := "用户侧写汇总（我是怎样的人）：" + overviewText
		if len(keptRecent) > 0 {
			text += " 近况：" + strings.Join(keptRecent[:min(len(keptRecent), 3)], "；")
		}
		e := Entry{
			ID:       "profile:overview",
			Text:     clip(text, MaxText),
			Facet:    string(entry.Persona),
			Status:   "active",
			Standing: false, // longer than the hub's standing room (1536 bytes): recalled, never standing (beta.52)
			Rank:     995,
			Subjects: []string{"用户侧写", "我是怎样的人", "关于我", "profile", "summary"},
		}
		out = append(out, item{x: &e, standing: e.Standing, rank: e.Rank, last: day})
	}
	facetKeywords := map[entry.Facet][]string{
		entry.Interaction: {"用户侧写", "和AI交互", "偏好", "规矩", "interaction"},
		entry.Tools:       {"用户侧写", "工具", "环境", "机器", "tools"},
		entry.Judgement:   {"用户侧写", "默认判断", "决策", "取舍", "judgement"},
		entry.Workflow:    {"用户侧写", "做事方式", "处理流程", "workflow"},
		entry.World:       {"用户侧写", "项目", "实体", "联系人", "world"},
		entry.Persona:     {"用户侧写", "关于我", "近况", "个人风格", "persona"},
	}
	facetTitles := map[entry.Facet]string{
		entry.Interaction: "用户侧写·和AI交互",
		entry.Tools:       "用户侧写·AI与工具",
		entry.Judgement:   "用户侧写·默认判断",
		entry.Workflow:    "用户侧写·处理流程与方式",
		entry.World:       "用户侧写·实体与来往的人",
		entry.Persona:     "用户侧写·人物理解与近况",
	}
	for _, fs := range fsecs {
		sec := fs.sec
		id := "profile:" + string(sec.Facet)
		if !idRe.MatchString(id) {
			continue
		}
		// One entry per facet, recalled on its own: the section's synthesized description; the points joined only when
		// there is none (no model yet) or when a tombstoned/claims-filtered point was removed from the cached summary.
		text := strings.TrimSpace(sec.Summary)
		if text == "" || fs.dropped || profileTextMatchesTombstone(text, tombstones) {
			var parts []string
			for i, pt := range fs.points {
				if i >= 5 {
					break
				}
				parts = append(parts, strings.TrimRight(strings.TrimSpace(pt.Text), "。.;；"))
			}
			text = strings.Join(parts, "；") + "。"
		}
		var b strings.Builder
		b.WriteString(facetTitles[sec.Facet])
		b.WriteString("：")
		b.WriteString(text)
		subjs := append([]string(nil), facetKeywords[sec.Facet]...)
		for _, s := range sec.Subjects {
			if len(subjs) >= MaxSubjects {
				break
			}
			if !slices.Contains(subjs, s) {
				subjs = append(subjs, clip(s, MaxSubject))
			}
		}
		e := Entry{
			ID:       id,
			Text:     clip(b.String(), MaxText),
			Facet:    string(sec.Facet),
			Status:   "active",
			Standing: false, // the overview entry is the standing one; each facet comes in by its subjects
			Rank:     990,
			Subjects: subjs,
		}
		out = append(out, item{x: &e, standing: e.Standing, rank: e.Rank, last: day})
	}
	for _, sens := range sum.Sensitive {
		if len(sens.Points) == 0 || sens.Category == "" {
			continue
		}
		var keptPts []profile.Point
		sensDropped := false
		for _, pt := range sens.Points {
			if profilePointTombstoned(pt, tombstones) || !allowPoint(pt) {
				sensDropped = true
				continue
			}
			keptPts = append(keptPts, pt)
		}
		if len(keptPts) == 0 {
			continue
		}
		id := "profile:cat:" + sens.Category
		if !idRe.MatchString(id) {
			continue
		}
		var b strings.Builder
		b.WriteString("用户侧写（敏感分类 ")
		b.WriteString(sens.Category)
		b.WriteString("）：")
		sumTxt := strings.TrimSpace(sens.Summary)
		if sumTxt != "" && !sensDropped && !profileTextMatchesTombstone(sumTxt, tombstones) {
			b.WriteString(sumTxt)
		} else {
			var parts []string
			for i, pt := range keptPts {
				if i >= 5 {
					break
				}
				parts = append(parts, strings.TrimRight(strings.TrimSpace(pt.Text), "。.;；"))
			}
			b.WriteString(strings.Join(parts, "；") + "。")
		}
		e := Entry{
			ID:         id,
			Text:       clip(b.String(), MaxText),
			Facet:      string(entry.Persona),
			Status:     "active",
			Categories: []string{sens.Category},
			Standing:   false,
			Rank:       900,
			Subjects:   []string{"用户侧写", sens.Category, "profile"},
		}
		if spaceRe.MatchString(sens.OriginSpace) {
			e.OriginSpace = sens.OriginSpace
		}
		out = append(out, item{x: &e, standing: e.Standing, rank: e.Rank, last: day})
	}
	return out
}

func portraitClaimAllowedInSynthesis(effSrc *exitline.ClaimsSource, asOfDay string, cl entry.PortraitExportClaim, synthAudit *exitline.SynthesisFilterAudit) (bool, string) {
	userAuthored := cl.UserEdited || strings.EqualFold(strings.TrimSpace(cl.SourceKind), "user_edited")
	return exitline.CheckSynthesisSources(effSrc, settle.ClaimsContext{}, asOfDay, exitline.SynthesisSourceSpec{
		ItemID:       cl.ID,
		SourceIDs:    cl.EvidenceIDs,
		UserAuthored: userAuthored,
	}, synthAudit)
}

func filterPortraitBioOverview(
	effSrc *exitline.ClaimsSource,
	asOfDay string,
	bioOverview string,
	bioSentences []entry.PortraitBioSentence,
	claimByID map[string]entry.PortraitExportClaim,
	dimClaims map[string][]entry.PortraitExportClaim,
	synthAudit *exitline.SynthesisFilterAudit,
) string {
	// 1. Sentence-level traceability when BioSentences bindings are present.
	if len(bioSentences) > 0 {
		var kept []string
		for _, bs := range bioSentences {
			txt := strings.TrimSpace(bs.Text)
			if txt == "" {
				continue
			}
			if len(bs.ClaimIDs) == 0 {
				synthAudit.Record(exitline.SynthesisReasonUntraceable, "portrait:overview")
				continue
			}
			sentenceOK := true
			for _, cid := range bs.ClaimIDs {
				cl, ok := claimByID[strings.TrimSpace(cid)]
				if !ok {
					synthAudit.Record(exitline.SynthesisReasonUntraceable, "portrait:overview")
					sentenceOK = false
					break
				}
				if okCl, reasonCl := portraitClaimAllowedInSynthesis(effSrc, asOfDay, cl, nil); !okCl {
					synthAudit.Record(reasonCl, "portrait:overview")
					sentenceOK = false
					break
				}
			}
			if sentenceOK {
				kept = append(kept, txt)
			}
		}
		if len(kept) == 0 {
			return ""
		}
		var b strings.Builder
		for i, s := range kept {
			if i > 0 {
				prev := kept[i-1]
				if !strings.HasSuffix(prev, "。") && !strings.HasSuffix(prev, "！") && !strings.HasSuffix(prev, "？") {
					b.WriteByte(' ')
				}
			}
			b.WriteString(s)
		}
		return b.String()
	}

	// 2. Paragraph-level fallback when BioSentences is absent: treat all
	// confirmed general-dimension claims (excluding guardrails and sensitive)
	// as the paragraph's generation input set.
	bioGeneralDims := []string{
		entry.PortraitDimIdentityStage,
		entry.PortraitDimValuesBeliefs,
		entry.PortraitDimThinkingDecision,
		entry.PortraitDimCommunicationCognition,
		entry.PortraitDimNonWorkInterests,
	}
	count := 0
	for _, dim := range bioGeneralDims {
		for _, cl := range dimClaims[dim] {
			count++
			if okCl, reasonCl := portraitClaimAllowedInSynthesis(effSrc, asOfDay, cl, nil); !okCl {
				synthAudit.Record(reasonCl, "portrait:overview")
				return ""
			}
		}
	}
	if count == 0 {
		synthAudit.Record(exitline.SynthesisReasonUntraceable, "portrait:overview")
		return ""
	}
	return bioOverview
}

func entryOfCompact(st *store.State, ci compactItem) Entry {
	if ci.cx != nil {
		return ci.cx.x
	}
	return entryOf(st, item{
		e:    ci.e,
		rank: int(ci.rank),
	})
}

// entryOf is what the protocol carries of an entry, with its categories and space (Tags). A space slug the protocol
// would refuse is left out; the entry's categories still grade it.
func entryOf(st *store.State, it item) Entry {
	if it.x != nil {
		return *it.x
	}
	e := it.e
	text := it.text
	if text == "" {
		line := strings.TrimSpace(recall.Line(e))
		if !it.standing {
			if q := QuoteWith(st, e); q != "" {
				text = clip(line, MaxText-utf8.RuneCountInString(q)-1) + " " + q
			} else {
				text = line
			}
		} else {
			text = line
		}
	}
	x := Entry{ID: e.ID, Text: clip(text, MaxText), Status: Status(e), Standing: it.standing,
		Rank: it.rank, Subjects: Subjects(st, e)}
	if f := string(e.Facet); facetRe.MatchString(f) {
		x.Facet = f
	}
	cats, space, _ := Tags(st, e)
	if spaceRe.MatchString(space) {
		x.OriginSpace = space
	}
	x.Categories = cats[:min(len(cats), MaxCats)]
	return x
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// standing is one entry of the standing set: its rank and its line.
type standing struct {
	rank int
	text string
}

// standingCache keeps the last standing set: the hub reads memory.entries a page at a time (a hundred pages and
// more), all of one snapshot; the set is worked out once per snapshot and its extras. A new snapshot (after a run, a
// mark, a delete: the light refresh) is a new state and works it out again.
var standingCache struct {
	sync.Mutex
	st  *store.State
	key string
	set map[string]standing
}

// standingSet is the standing set of st and the overview/v0.5 extras (Resident), by id.
func standingSet(st *store.State, extras []Extra, room int, asOfDay string, profile string, unifiedLine bool, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool) map[string]standing {
	profile = NormalizeStandingProfile(profile)
	asOf, _ := resolveAsOf(asOfDay)
	unifiedKey := unifiedAndClaimsCacheKey(unifiedLine, session, claimsSrc)
	var kb strings.Builder
	kb.WriteString(strconv.Itoa(room))
	kb.WriteByte('|')
	kb.WriteString(asOf)
	kb.WriteByte('|')
	kb.WriteString(profile)
	kb.WriteByte('|')
	kb.WriteString(unifiedKey)
	if wireBacking && claimsSrc.Active() {
		kb.WriteString("|wb1")
	}
	kb.WriteByte('|')
	kb.WriteString(strconv.Itoa(len(st.Entries)))
	kb.WriteByte('|')
	kb.WriteString(strconv.FormatUint(smallStateFingerprint(st), 16))
	kb.WriteByte('|')
	if len(extras) > 0 {
		eh := extrasFingerprint(extras)
		kb.Write(eh[:])
		views := collectV05Views(extras)
		if len(views.ledger) > 0 {
			lh := ledgerFingerprint(views.ledger)
			kb.Write(lh[:])
		}
		if len(views.portrait) > 0 {
			ph := portraitFingerprint(views.portrait)
			kb.Write(ph[:])
		}
		if len(views.people) > 0 {
			pph := peoplePortraitFingerprint(views.people)
			kb.Write(pph[:])
		}
	}
	key := kb.String()
	standingCache.Lock()
	defer standingCache.Unlock()
	if standingCache.st == st && standingCache.key == key {
		return standingCache.set
	}
	set := workStandingSet(st, extras, room, asOf, profile, unifiedLine, session, claimsSrc, wireBacking)
	standingCache.st, standingCache.key, standingCache.set = st, key, set
	return set
}

// ResidentMostFor is how many lines a room holds: ResidentMost for the default, one more per 120 bytes beyond it.
func ResidentMostFor(room int) int {
	if room <= ResidentBytes {
		return ResidentMost
	}
	return ResidentMost + (room-ResidentBytes)/120
}

func workStandingSet(st *store.State, extras []Extra, room int, asOfDay, profile string, unifiedLine bool, session *settle.SessionFacts, claimsSrc *exitline.ClaimsSource, wireBacking bool) map[string]standing {
	profile = NormalizeStandingProfile(profile)
	opts := CompileOptions{AsOfDay: asOfDay, UnifiedLine: unifiedLine, ClaimsSource: claimsSrc, WireApplicabilityActive: wireBacking}
	if claimsSrc != nil {
		opts.UnifiedLineContext = settle.ClaimsContext{
			KnownProjects:  claimsSrc.KnownProjects,
			MainSpaceNames: claimsSrc.MainSpaceNames,
			TodoClosed:     claimsSrc.TodoClosed,
		}
	}
	if session != nil {
		opts.UnifiedLineOptions = &exitline.Options{Session: session}
	}
	if profile == StandingProfileCore15 {
		// The compileStandingWithOptions effective-options projection copies AllocMode (and the
		// carrier-derived alloc mode) but not the newer StandingProfile field; the reserved
		// "core15" alloc mode is the channel that reaches residentWithinWithTrace's core15 branch.
		opts.AllocMode = StandingProfileCore15
	}
	chosen, _ := compileStandingWithOptions(st, extras, room, false, opts)
	out := make(map[string]standing, len(chosen))
	if profile == StandingProfileCore15 {
		// Assign ranks in selector priority order (descending) so the page's standing-first rank
		// sort emits the core15 order unchanged; at most Core15MaxRules lines -> ranks >= 976.
		for i, c := range chosen {
			out[c.ID] = standing{rank: Core15RankBase - i, text: c.Text}
		}
		return out
	}
	hotIdx, standIdx := 0, 0
	for _, c := range chosen {
		if c.Bucket == BucketHot {
			out[c.ID] = standing{rank: rankHot - hotIdx, text: c.Text}
			hotIdx++
		} else {
			out[c.ID] = standing{rank: max(1, rankStand-standIdx), text: c.Text}
			standIdx++
		}
	}
	return out
}
