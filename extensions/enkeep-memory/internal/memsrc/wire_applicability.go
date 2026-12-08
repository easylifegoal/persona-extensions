package memsrc

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// Hub handshake capability identifiers advertising wire applicability support
// in wire.HubInfo.Capabilities.
const (
	// HubCapMemoryApplicability indicates the Hub accepts optional where/who/when
	// applicability blocks on memory.entries items using opaque place IDs and
	// per-dimension validation fallback.
	HubCapMemoryApplicability = "memory_applicability"
	// HubCapMemoryApplicabilityReincluded indicates the Hub evaluates
	// where.reincluded alongside where.excluded.
	HubCapMemoryApplicabilityReincluded = "memory_applicability_reincluded"
)

// HubSupportsWireApplicability reports whether the Hub advertised the
// memory_applicability capability during initialize.
func HubSupportsWireApplicability(caps []string) bool {
	return slices.Contains(caps, HubCapMemoryApplicability)
}

// HubSupportsWireReincluded reports whether the Hub advertised the
// memory_applicability_reincluded capability during initialize.
func HubSupportsWireReincluded(caps []string) bool {
	return slices.Contains(caps, HubCapMemoryApplicabilityReincluded)
}

// Wire applicability audit thresholds and Hub memory.entries validation bounds:
//   - where.mode / who.mode / when.mode: closed enum {limited, any, unstated}
//   - where.places / where.excluded / where.reincluded: each len <= 32
//   - place.kind: closed enum {system, space, project, task}
//   - place.id: opaque string; valid UTF-8, 1..128 runes, not empty or
//     whitespace-only, no Unicode control characters (Cc), and (conservatively
//     while the hub reconciles schema vs runtime) no leading/trailing whitespace
//   - place.name: utf8.RuneCountInString <= 128
//   - who.executors: len <= 4, each in closed enum {main, leader, worker, background}
//   - when.start / when.end.date: empty or real calendar date matching YYYY, YYYY-MM, or YYYY-MM-DD
//   - when.end (when non-nil): at least one of date or event set; event empty or "todo_closed";
//     ref and label each utf8.RuneCountInString <= 128.
const (
	// WireClaimsGroupSoftLimit is the per-entry group count above which the
	// wire applicability audit records an over-limit warning count.
	WireClaimsGroupSoftLimit = 16

	wirePlacesMax    = 32
	wireExecutorsMax = 4
	wirePlaceIDMax   = 128
	wirePlaceNameMax = 128
	wireWhenRefMax   = 128
	wireWhenLabelMax = 128
)

// Wire omission and degradation reason codes recorded on WireApplicabilityAudit.
// Fold-originated NoSend entries record settle's WireApplicability.NoSendReason
// verbatim (no_groups, excluded_everywhere, user_exclusions_over_32) without
// remapping; the WireNoSend* constants below are reserved for wire-boundary
// omissions and never collide with settle's FoldNoSend* or FoldViolation* keys.
const (
	// WireNoSendFold is the defensive fallback when settle.FoldForWire sets
	// NoSend without populating NoSendReason.
	WireNoSendFold = "fold_no_send"
	// WireNoSendExcludedWhereBounds marks an entry omitted whole because its where
	// block failed Hub bounds or system-mapping validation while carrying active
	// exclusions; degrading where to unstated would silently drop those exclusions.
	WireNoSendExcludedWhereBounds = "excluded_where_bounds"
	// WireNoSendExclusionNotExpressible marks an entry omitted whole because
	// folding dropped a place exclusion that the Hub could not express (for
	// example, an exclusion with a reopened descendant when the Hub lacks the
	// memory_applicability_reincluded capability).
	WireNoSendExclusionNotExpressible = settle.FoldInexactExclusionDrop
	// WireNoSendActorExclusionNotExpressible marks an entry omitted whole because
	// folding dropped a user-grade actor exclusion that the Hub wire contract
	// cannot express.
	WireNoSendActorExclusionNotExpressible = settle.FoldInexactActorExclusion
	// WireNoSendEndDateUnderflow marks an entry omitted whole because subtracting
	// one calendar day from its exclusive end date underflows before 0001-01-01.
	WireNoSendEndDateUnderflow = "end_date_underflow"
	// WireNoSendEndDateInvalid marks an entry omitted whole because its exclusive
	// end date is not a valid calendar date and cannot be converted safely without
	// widening the entry's time window.
	WireNoSendEndDateInvalid = "end_date_invalid"

	WireDegradeInvalidTaskPlaceID    = "invalid_task_place_id"
	WireDegradeInvalidProjectPlaceID = "invalid_project_place_id"
	WireDegradeInvalidOtherPlaceID   = "invalid_other_place_id"
	WireDegradePlacesOver32          = "places_over_32"
	WireDegradeReincludedOver32      = "reincluded_over_32"
	WireDegradeWhereOtherBounds      = "where_other_bounds"
	WireDegradeWhoBounds             = "who_bounds"
	WireDegradeWhenBounds            = "when_bounds"
	WireDegradeSystemMapping         = "system_mapping_mismatch"
)

var wireWhenDateRe = regexp.MustCompile(`^[0-9]{4}(-[0-9]{2})?(-[0-9]{2})?$`)

// WireReadingBase carries read-only deployment context shared across a page
// (never per-entry corrections, which must come from the per-entry reader).
type WireReadingBase struct {
	KnownProjects  []string
	MainSpaceNames []string
	TodoClosed     map[string]string
}

func (b WireReadingBase) claimsContext(id string) settle.ClaimsContext {
	return settle.ClaimsContext{
		ID:             id,
		KnownProjects:  b.KnownProjects,
		MainSpaceNames: b.MainSpaceNames,
		TodoClosed:     b.TodoClosed,
	}
}

// WireEntriesReader loads one wire item's applicability reading together with
// its per-entry correction log and reports whether per-entry corrections were
// actually supplied. When nil, callers default to exitline.ReadingFromEntriesResolved.
type WireEntriesReader func(src *exitline.ClaimsSource, id string, entries []*entry.Entry, base settle.ClaimsContext) exitline.ResolvedReading

// WireApplicabilityAudit holds snapshot-scoped, deduplicated counters produced
// while folding a pool snapshot into wire applicability blocks for Hub delivery.
// Only counts, reason codes, and omitted entry IDs (never entry text) are recorded.
type WireApplicabilityAudit struct {
	Evaluated               int            `json:"evaluated"`
	Attached                int            `json:"attached"`
	NoSend                  int            `json:"no_send"`
	NoSendIDs               []string       `json:"no_send_ids,omitempty"`
	NoSendReasons           map[string]int `json:"no_send_reasons,omitempty"`
	UserExclusionsOver32    int            `json:"user_exclusions_over_32,omitempty"`
	UserExclusionsOver32IDs []string       `json:"user_exclusions_over_32_ids,omitempty"`
	NoBacking               int            `json:"no_backing,omitempty"`
	InactiveNoCorrections   bool           `json:"inactive_no_corrections,omitempty"`
	SkippedNoCorrections    int            `json:"skipped_no_corrections,omitempty"`
	DegradedEntries         int            `json:"degraded_entries,omitempty"`
	GroupsOver16            int            `json:"groups_over_16,omitempty"`
	SystemMappingMismatch   int            `json:"system_mapping_mismatch,omitempty"`
	DegradedReasons         map[string]int `json:"degraded_reasons,omitempty"`
	UnreadableClaims        map[string]int `json:"unreadable_claims,omitempty"`
	Inexact                 map[string]int `json:"inexact,omitempty"`
	Violations              map[string]int `json:"violations,omitempty"`
	AlignedExact            int            `json:"aligned_exact,omitempty"`
	AlignedCoarsened        int            `json:"aligned_coarsened,omitempty"`
	AlignedDegraded         int            `json:"aligned_degraded,omitempty"`
	AlignedNoSend           int            `json:"aligned_no_send,omitempty"`
	AlignedNoSendIDs        []string       `json:"aligned_no_send_ids,omitempty"`
}

func (a *WireApplicabilityAudit) recordNoSend(entryID, reason string) {
	if reason == "" {
		a.recordNoSendReasons(entryID)
		return
	}
	a.recordNoSendReasons(entryID, reason)
}

func (a *WireApplicabilityAudit) recordNoSendReasons(entryID string, reasons ...string) {
	if a == nil {
		return
	}
	a.NoSend++
	id := strings.TrimSpace(entryID)
	if id != "" && !slices.Contains(a.NoSendIDs, id) {
		a.NoSendIDs = append(a.NoSendIDs, id)
	}
	seen := make(map[string]bool, len(reasons))
	for _, reason := range reasons {
		if reason == "" || seen[reason] {
			continue
		}
		seen[reason] = true
		if a.NoSendReasons == nil {
			a.NoSendReasons = make(map[string]int)
		}
		a.NoSendReasons[reason]++
	}
}

func (a *WireApplicabilityAudit) recordUserExclusionsOver32(entryID string) {
	if a == nil {
		return
	}
	a.UserExclusionsOver32++
	id := strings.TrimSpace(entryID)
	if id != "" && !slices.Contains(a.UserExclusionsOver32IDs, id) {
		a.UserExclusionsOver32IDs = append(a.UserExclusionsOver32IDs, id)
	}
}

func (a *WireApplicabilityAudit) recordAlignedNoSend(entryID string) {
	if a == nil {
		return
	}
	a.AlignedNoSend++
	id := strings.TrimSpace(entryID)
	if id != "" && !slices.Contains(a.AlignedNoSendIDs, id) {
		a.AlignedNoSendIDs = append(a.AlignedNoSendIDs, id)
	}
}

func (a *WireApplicabilityAudit) addDegraded(reason string) {
	if a == nil || reason == "" {
		return
	}
	if a.DegradedReasons == nil {
		a.DegradedReasons = make(map[string]int)
	}
	a.DegradedReasons[reason]++
}

func (a *WireApplicabilityAudit) addUnreadable(reason string) {
	if a == nil || reason == "" || reason == entry.ClaimsUnreadableAbsent {
		return
	}
	if a.UnreadableClaims == nil {
		a.UnreadableClaims = make(map[string]int)
	}
	a.UnreadableClaims[reason]++
}

func (a *WireApplicabilityAudit) addInexact(reason string) {
	if a == nil || reason == "" {
		return
	}
	if a.Inexact == nil {
		a.Inexact = make(map[string]int)
	}
	a.Inexact[reason]++
}

func (a *WireApplicabilityAudit) addViolation(reason string) {
	if a == nil || reason == "" {
		return
	}
	if a.Violations == nil {
		a.Violations = make(map[string]int)
	}
	a.Violations[reason]++
}

// DegradedRatio returns DegradedEntries / Evaluated (0 when Evaluated is 0)
// so exit audits can read the degraded-entry share directly.
func (a *WireApplicabilityAudit) DegradedRatio() float64 {
	if a == nil || a.Evaluated <= 0 {
		return 0
	}
	return float64(a.DegradedEntries) / float64(a.Evaluated)
}

// TotalInexact returns the sum of all recorded fold inexactness counts.
func (a *WireApplicabilityAudit) TotalInexact() int {
	if a == nil {
		return 0
	}
	total := 0
	for _, n := range a.Inexact {
		total += n
	}
	return total
}

// TotalViolations returns the sum of all recorded fold violation counts.
func (a *WireApplicabilityAudit) TotalViolations() int {
	if a == nil {
		return 0
	}
	total := 0
	for _, n := range a.Violations {
		total += n
	}
	return total
}

// TotalUnreadable returns the sum of all recorded unreadable persisted-claims
// counts (version mismatch, seen digest mismatch, rejected key, corrupt groups).
func (a *WireApplicabilityAudit) TotalUnreadable() int {
	if a == nil {
		return 0
	}
	total := 0
	for _, n := range a.UnreadableClaims {
		total += n
	}
	return total
}

// FormatStatusSummary renders a compact, deterministic status summary containing
// only counts, reason codes, and omitted entry IDs (never entry text).
func (a *WireApplicabilityAudit) FormatStatusSummary() string {
	if a == nil {
		return "no snapshot evaluated yet"
	}
	if a.InactiveNoCorrections && a.Evaluated == 0 {
		return fmt.Sprintf("inactive on wire (reader lacks per-entry corrections; skipped=%d, no_backing=%d)",
			a.SkippedNoCorrections, a.NoBacking)
	}
	parts := []string{
		fmt.Sprintf("evaluated=%d", a.Evaluated),
		fmt.Sprintf("attached=%d", a.Attached),
		fmt.Sprintf("no_send=%d", a.NoSend),
		fmt.Sprintf("degraded=%d", a.DegradedEntries),
	}
	if a.NoBacking > 0 {
		parts = append(parts, fmt.Sprintf("no_backing=%d", a.NoBacking))
	}
	if a.SkippedNoCorrections > 0 {
		parts = append(parts, fmt.Sprintf("skipped_no_corrections=%d", a.SkippedNoCorrections))
	}
	if a.UserExclusionsOver32 > 0 {
		parts = append(parts, fmt.Sprintf("user_exclusions_over_32=%d", a.UserExclusionsOver32))
	}
	if a.GroupsOver16 > 0 {
		parts = append(parts, fmt.Sprintf("groups_over_16=%d", a.GroupsOver16))
	}
	if a.SystemMappingMismatch > 0 {
		parts = append(parts, fmt.Sprintf("system_mapping_mismatch=%d", a.SystemMappingMismatch))
	}
	if a.AlignedExact > 0 || a.AlignedCoarsened > 0 || a.AlignedDegraded > 0 || a.AlignedNoSend > 0 {
		parts = append(parts, fmt.Sprintf("aligned={exact:%d,coarsened:%d,degraded:%d,no_send:%d}",
			a.AlignedExact, a.AlignedCoarsened, a.AlignedDegraded, a.AlignedNoSend))
	}
	if s := formatAuditCountMap(a.NoSendReasons); s != "" {
		parts = append(parts, "no_send_reasons="+s)
	}
	if s := formatAuditCountMap(a.DegradedReasons); s != "" {
		parts = append(parts, "degraded_reasons="+s)
	}
	if s := formatAuditCountMap(a.Violations); s != "" {
		parts = append(parts, "violations="+s)
	}
	if len(a.NoSendIDs) > 0 {
		parts = append(parts, "no_send_ids=["+strings.Join(a.NoSendIDs, ",")+"]")
	}
	if len(a.AlignedNoSendIDs) > 0 {
		parts = append(parts, "aligned_no_send_ids=["+strings.Join(a.AlignedNoSendIDs, ",")+"]")
	}
	if len(a.UserExclusionsOver32IDs) > 0 {
		parts = append(parts, "user_exclusions_over_32_ids=["+strings.Join(a.UserExclusionsOver32IDs, ",")+"]")
	}
	return strings.Join(parts, ", ")
}

func formatAuditCountMap(m map[string]int) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v > 0 {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	items := make([]string, 0, len(keys))
	for _, k := range keys {
		items = append(items, k+":"+strconv.Itoa(m[k]))
	}
	return "{" + strings.Join(items, ",") + "}"
}

// Clone returns a deep copy of the audit counters.
func (a *WireApplicabilityAudit) Clone() WireApplicabilityAudit {
	if a == nil {
		return WireApplicabilityAudit{}
	}
	out := *a
	if len(a.NoSendIDs) > 0 {
		out.NoSendIDs = slices.Clone(a.NoSendIDs)
	}
	if len(a.NoSendReasons) > 0 {
		out.NoSendReasons = make(map[string]int, len(a.NoSendReasons))
		for k, v := range a.NoSendReasons {
			out.NoSendReasons[k] = v
		}
	}
	if len(a.UserExclusionsOver32IDs) > 0 {
		out.UserExclusionsOver32IDs = slices.Clone(a.UserExclusionsOver32IDs)
	}
	if len(a.DegradedReasons) > 0 {
		out.DegradedReasons = make(map[string]int, len(a.DegradedReasons))
		for k, v := range a.DegradedReasons {
			out.DegradedReasons[k] = v
		}
	}
	if len(a.UnreadableClaims) > 0 {
		out.UnreadableClaims = make(map[string]int, len(a.UnreadableClaims))
		for k, v := range a.UnreadableClaims {
			out.UnreadableClaims[k] = v
		}
	}
	if len(a.Inexact) > 0 {
		out.Inexact = make(map[string]int, len(a.Inexact))
		for k, v := range a.Inexact {
			out.Inexact[k] = v
		}
	}
	if len(a.Violations) > 0 {
		out.Violations = make(map[string]int, len(a.Violations))
		for k, v := range a.Violations {
			out.Violations[k] = v
		}
	}
	if len(a.AlignedNoSendIDs) > 0 {
		out.AlignedNoSendIDs = slices.Clone(a.AlignedNoSendIDs)
	}
	return out
}

// Merge adds all counters and omitted entry IDs from other into a.
func (a *WireApplicabilityAudit) Merge(other *WireApplicabilityAudit) {
	if a == nil || other == nil {
		return
	}
	a.Evaluated += other.Evaluated
	a.Attached += other.Attached
	a.NoSend += other.NoSend
	for _, id := range other.NoSendIDs {
		if id != "" && !slices.Contains(a.NoSendIDs, id) {
			a.NoSendIDs = append(a.NoSendIDs, id)
		}
	}
	for k, v := range other.NoSendReasons {
		if a.NoSendReasons == nil {
			a.NoSendReasons = make(map[string]int)
		}
		a.NoSendReasons[k] += v
	}
	a.UserExclusionsOver32 += other.UserExclusionsOver32
	for _, id := range other.UserExclusionsOver32IDs {
		if id != "" && !slices.Contains(a.UserExclusionsOver32IDs, id) {
			a.UserExclusionsOver32IDs = append(a.UserExclusionsOver32IDs, id)
		}
	}
	a.NoBacking += other.NoBacking
	if other.InactiveNoCorrections {
		a.InactiveNoCorrections = true
	}
	a.SkippedNoCorrections += other.SkippedNoCorrections
	a.DegradedEntries += other.DegradedEntries
	a.GroupsOver16 += other.GroupsOver16
	a.SystemMappingMismatch += other.SystemMappingMismatch
	for k, v := range other.DegradedReasons {
		if a.DegradedReasons == nil {
			a.DegradedReasons = make(map[string]int)
		}
		a.DegradedReasons[k] += v
	}
	for k, v := range other.UnreadableClaims {
		if a.UnreadableClaims == nil {
			a.UnreadableClaims = make(map[string]int)
		}
		a.UnreadableClaims[k] += v
	}
	for k, v := range other.Inexact {
		if a.Inexact == nil {
			a.Inexact = make(map[string]int)
		}
		a.Inexact[k] += v
	}
	for k, v := range other.Violations {
		if a.Violations == nil {
			a.Violations = make(map[string]int)
		}
		a.Violations[k] += v
	}
	a.AlignedExact += other.AlignedExact
	a.AlignedCoarsened += other.AlignedCoarsened
	a.AlignedDegraded += other.AlignedDegraded
	a.AlignedNoSend += other.AlignedNoSend
	for _, id := range other.AlignedNoSendIDs {
		if id != "" && !slices.Contains(a.AlignedNoSendIDs, id) {
			a.AlignedNoSendIDs = append(a.AlignedNoSendIDs, id)
		}
	}
}

// WireFoldOptions configures how entries are folded into the Hub's optional
// where/who/when blocks via settle.FoldForWire.
type WireFoldOptions struct {
	// Now is the evaluation day (YYYY-MM-DD) passed to settle.FoldForWire.
	Now string
	// HubReincluded mirrors settle.FoldForWire's hubReincluded parameter.
	// Driven by HubCapMemoryApplicabilityReincluded; false by default.
	HubReincluded bool
	// ExpectedHubSystemID, when non-empty, is compared against settle.HubSystemPersona.
	// A mismatch is counted under SystemMappingMismatch; entries carrying exclusions
	// are omitted whole (NoSend), while entries without exclusions degrade where to
	// bare unstated.
	ExpectedHubSystemID string
	// Base supplies read-only shared deployment context (KnownProjects, MainSpaceNames,
	// TodoClosed); never carries page-wide corrections.
	Base WireReadingBase
	// Source optionally passes the shared exitline.ClaimsSource to
	// exitline.ReadingFromEntriesResolved (or opts.Reader).
	Source *exitline.ClaimsSource
	// Reader loads each item's applicability reading and per-entry corrections.
	// Nil defaults to exitline.ReadingFromEntriesResolved (PerEntryCorrections=false
	// until per-entry correction wiring lands).
	Reader WireEntriesReader
	// ReaderKey optionally identifies a deterministic non-nil Reader in the
	// poolRoomView cache key so multi-page snapshot reads reuse one pool build.
	ReaderKey string
	// PlaceIndex optionally supplies the immutable deterministic coordinate
	// alignment index for AlignWireWhereForHub (zero RPCs on hot path).
	PlaceIndex *WirePlaceIndex
}

// WireFoldResult is the output of folding one entry or reading for wire delivery.
type WireFoldResult struct {
	Where    *settle.WireWhere
	Who      *settle.WireWho
	When     *settle.WireWhen
	NoSend   bool
	Degraded bool
	Raw      settle.WireApplicability
}

// CheckWireSystemMapping reports whether expectedHubSystemID matches the
// extension's folded Hub system identifier (settle.HubSystemPersona). An empty
// expectedHubSystemID means no external check was requested and returns true.
func CheckWireSystemMapping(expectedHubSystemID string) bool {
	want := strings.TrimSpace(expectedHubSystemID)
	if want == "" {
		return true
	}
	return strings.EqualFold(want, settle.HubSystemPersona)
}

// wireApplicabilityCacheKey returns "" when wire applicability is disabled so
// off-mode pool cache keys stay identical to the legacy path.
func wireApplicabilityCacheKey(enabled, hubReincluded bool, expectedSystemID string, base WireReadingBase, readerKey string, placeIndexVersion string) string {
	if !enabled {
		return ""
	}
	h := fnv.New64a()
	writeStr := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	if hubReincluded {
		writeStr("r")
	} else {
		writeStr("0")
	}
	writeStr(strings.ToLower(strings.TrimSpace(expectedSystemID)))
	writeStr(readerKey)
	writeStr(placeIndexVersion)
	for _, p := range base.KnownProjects {
		writeStr("kp:" + p)
	}
	for _, s := range base.MainSpaceNames {
		writeStr("ms:" + s)
	}
	if len(base.TodoClosed) > 0 {
		ks := make([]string, 0, len(base.TodoClosed))
		for k := range base.TodoClosed {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			writeStr("tc:" + k + "=" + base.TodoClosed[k])
		}
	}
	return "wa:" + strconv.FormatUint(h.Sum64(), 16)
}

// WireEndDateInclusive converts the extension's half-open exclusive valid-time
// end date (YYYY, YYYY-MM, or YYYY-MM-DD) into the Hub's inclusive calendar end
// date (YYYY-MM-DD) by subtracting one calendar day from the first excluded day:
//   - YYYY-MM-DD: previous calendar day (handles month starts, leap years, and year starts)
//   - YYYY-MM: day before YYYY-MM-01 (matches settle.Valid exclusive month semantics)
//   - YYYY: day before YYYY-01-01 (matches settle.Valid exclusive year semantics)
//
// Empty input returns ("", false, true). Malformed or non-calendar dates return
// ("", false, false) so the boundary validator handles and counts them. Dates at
// or before 0001-01-01 cannot subtract one day within positive 4-digit calendar
// years and return ("", true, true) so the caller omits the entry rather than
// widening its window.
func WireEndDateInclusive(raw string) (inclusive string, underflow bool, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, true
	}
	if !wireWhenDateRe.MatchString(s) {
		return "", false, false
	}
	var layout string
	switch len(s) {
	case 10:
		layout = "2006-01-02"
	case 7:
		layout = "2006-01"
	case 4:
		layout = "2006"
	default:
		return "", false, false
	}
	parsed, err := time.Parse(layout, s)
	if err != nil {
		return "", false, false
	}
	prev := parsed.AddDate(0, 0, -1)
	if prev.Year() < 1 {
		return "", true, true
	}
	return prev.Format("2006-01-02"), false, true
}

// FoldReadingForWire folds a precomputed settle.ClaimsReading into the Hub's
// optional where/who/when blocks by delegating strictly to settle.FoldForWire.
//
// Whole-entry omission (NoSend=true, entry not delivered to Hub, counted with
// entry ID recorded on audit) applies when:
//   - settle.FoldForWire sets NoSend (recording w.NoSendReason verbatim — e.g.
//     no_groups, excluded_everywhere, user_exclusions_over_32 — and also
//     counting user_exclusions_over_32 on UserExclusionsOver32/IDs), or
//   - settle.FoldForWire reports any self-check violation (Violations non-empty;
//     counted per violation kind with omitted entry ID recorded), or
//   - subtracting one calendar day from an exclusive end date underflows before
//     0001-01-01 or the end date is malformed/non-calendar (omitted rather than
//     widening a time-bounded entry), or
//   - settle.FoldForWire dropped a non-expressible place or user-grade actor
//     exclusion (exclusion_not_expressible / actor_exclusion_not_expressible), or
//   - where fails Hub validation or system-mapping validation while carrying
//     non-empty where.Excluded (handled by the single resolveWireWhereIssue
//     disposal function so exclusions are never silently swallowed).
//
// Entries that carry only non-exclusion-dropping Inexact notices still emit
// normally and count on audit.Inexact. Exclusive when.end.date values are
// converted to inclusive Hub end dates by subtracting one day at the wire
// boundary, and each dimension is validated independently via
// ValidateWireTripleForHub. Any dimension outside Hub bounds (with no active or
// dropped exclusions on where) is degraded whole to explicit mode "unstated"
// and counted by reason without altering valid sibling dimensions.
func FoldReadingForWire(r settle.ClaimsReading, corrections []settle.ClaimsCorrection, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	return foldReadingForWire(r.ID, r, corrections, nil, opts, audit, true)
}

func foldReadingForWire(entryID string, r settle.ClaimsReading, corrections []settle.ClaimsCorrection, backing []*entry.Entry, opts WireFoldOptions, audit *WireApplicabilityAudit, recordReadingFallback bool) WireFoldResult {
	id := strings.TrimSpace(entryID)
	if id == "" {
		id = strings.TrimSpace(r.ID)
	}
	if audit != nil {
		audit.Evaluated++
		if recordReadingFallback && r.Fallback != "" && r.Fallback != entry.ClaimsUnreadableAbsent {
			audit.addUnreadable(r.Fallback)
		}
	}
	w := settle.FoldForWire(r, corrections, opts.Now, opts.HubReincluded)
	exclDropUserGrade := false
	if !w.NoSend && len(w.Violations) == 0 && slices.Contains(w.Inexact, settle.FoldInexactExclusionDrop) {
		exclDropUserGrade = droppedPlaceExclusionIsUserGrade(r, corrections, opts, w)
	}
	return finalizeFoldedWireWithContext(id, w, backing, exclDropUserGrade, opts, audit)
}

// droppedPlaceExclusionIsUserGrade reports whether a FoldInexactExclusionDrop
// notice from settle.FoldForWire dropped at least one user-grade place
// exclusion (rather than purely reading-grade exclusions). Runs only on the
// rare path where FoldInexactExclusionDrop is present.
func droppedPlaceExclusionIsUserGrade(r settle.ClaimsReading, corrections []settle.ClaimsCorrection, opts WireFoldOptions, folded settle.WireApplicability) bool {
	if len(corrections) == 0 {
		// Without raw corrections we cannot distinguish grade; conservatively
		// treat as user-grade so user exclusions are never silently dropped.
		return true
	}
	var userOnly []settle.ClaimsCorrection
	for _, c := range corrections {
		if !c.Reading {
			userOnly = append(userOnly, c)
		}
	}
	if len(userOnly) == 0 {
		return false
	}
	wUser := settle.FoldForWire(r, userOnly, opts.Now, opts.HubReincluded)
	if wUser.NoSend || slices.Contains(wUser.Inexact, settle.FoldInexactExclusionDrop) {
		return true
	}
	if len(wUser.Where.Excluded) == 0 {
		return false
	}
	surviving := make(map[string]bool, len(folded.Where.Excluded))
	for _, ex := range folded.Where.Excluded {
		surviving[wirePlaceKey(ex)] = true
	}
	for _, uex := range wUser.Where.Excluded {
		if !surviving[wirePlaceKey(uex)] {
			return true
		}
	}
	return false
}

func finalizeFoldedWire(id string, w settle.WireApplicability, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	// Direct callers without raw corrections conservatively treat
	// FoldInexactExclusionDrop as user-grade.
	return finalizeFoldedWireWithContext(id, w, nil, true, opts, audit)
}

func finalizeFoldedWireWithContext(id string, w settle.WireApplicability, backing []*entry.Entry, exclDropUserGrade bool, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	if audit != nil {
		for _, reason := range w.Inexact {
			audit.addInexact(reason)
		}
		for _, violation := range w.Violations {
			audit.addViolation(violation)
		}
	}

	if w.NoSend || len(w.Violations) > 0 {
		if audit != nil {
			var reasons []string
			if w.NoSend {
				reason := strings.TrimSpace(w.NoSendReason)
				if reason == "" {
					reason = WireNoSendFold
				}
				reasons = append(reasons, reason)
				if reason == settle.FoldNoSendUserExclusionsOver32 {
					audit.recordUserExclusionsOver32(id)
				}
			}
			for _, v := range w.Violations {
				if v != "" && !slices.Contains(reasons, v) {
					reasons = append(reasons, v)
				}
			}
			audit.recordNoSendReasons(id, reasons...)
		}
		return WireFoldResult{
			NoSend: true,
			Raw:    w,
		}
	}

	where := cloneWireWhere(w.Where)
	who := cloneWireWho(w.Who)
	when := cloneWireWhen(w.When)
	meta := newWireWhereGradeMeta(w)

	// Convert exclusive valid-time end date into the Hub's inclusive end date at
	// the wire boundary without modifying settle.FoldForWire. Underflow and
	// invalid calendar end dates omit the entry whole rather than widening its
	// time window.
	if when != nil && when.End != nil && strings.TrimSpace(when.End.Date) != "" {
		inc, underflow, ok := WireEndDateInclusive(when.End.Date)
		if underflow {
			if audit != nil {
				audit.recordNoSend(id, WireNoSendEndDateUnderflow)
			}
			return WireFoldResult{
				NoSend: true,
				Raw:    w,
			}
		}
		if !ok {
			if audit != nil {
				audit.recordNoSend(id, WireNoSendEndDateInvalid)
			}
			return WireFoldResult{
				NoSend: true,
				Raw:    w,
			}
		}
		when.End.Date = inc
	}

	var issues wireWhereIssues
	alignedRan := false
	alignedCoarsened := false
	if opts.PlaceIndex != nil {
		alignedRan = true
		where, meta, issues, alignedCoarsened = alignWireWhereForHub(where, meta, backing, opts.PlaceIndex)
	}

	if !CheckWireSystemMapping(opts.ExpectedHubSystemID) {
		if audit != nil {
			audit.SystemMappingMismatch++
		}
		issues.addWholeReason(WireDegradeSystemMapping, false)
	}
	if slices.Contains(w.Inexact, settle.FoldInexactExclusionDrop) {
		if exclDropUserGrade {
			issues.droppedUserExclusions = append(issues.droppedUserExclusions, WireNoSendExclusionNotExpressible)
		} else {
			issues.droppedReadingExclusions = append(issues.droppedReadingExclusions, WireDegradeReadingExclusionNotExpressible)
		}
	}
	if slices.Contains(w.Inexact, settle.FoldInexactActorExclusion) {
		issues.droppedUserExclusions = append(issues.droppedUserExclusions, WireNoSendActorExclusionNotExpressible)
	}

	var guardNoSend, degraded, alignDegraded bool
	where, who, when, guardNoSend, degraded, alignDegraded = applyWireBoundaryGuardWithMeta(id, where, who, when, meta, issues, audit)
	if guardNoSend {
		return WireFoldResult{
			NoSend: true,
			Raw:    w,
		}
	}

	if degraded && audit != nil {
		audit.DegradedEntries++
	}
	if alignedRan && audit != nil {
		switch {
		case alignDegraded:
			audit.AlignedDegraded++
		case alignedCoarsened:
			audit.AlignedCoarsened++
		default:
			audit.AlignedExact++
		}
	}
	if audit != nil {
		audit.Attached++
	}
	return WireFoldResult{
		Where:    where,
		Who:      who,
		When:     when,
		Degraded: degraded,
		Raw:      w,
	}
}

func dropWireExcludedKeys(where *settle.WireWhere, meta *wireWhereGradeMeta, dropKeys map[string]bool) {
	if where == nil || len(dropKeys) == 0 {
		return
	}
	if len(where.Excluded) > 0 {
		kept := where.Excluded[:0]
		for _, x := range where.Excluded {
			xk := wirePlaceKey(x)
			if dropKeys[xk] {
				if meta != nil && meta.readingExcluded != nil {
					delete(meta.readingExcluded, xk)
				}
				continue
			}
			kept = append(kept, x)
		}
		if len(kept) == 0 {
			where.Excluded = nil
		} else {
			where.Excluded = kept
		}
	}
	if len(where.Reincluded) == 0 {
		return
	}
	if len(where.Excluded) == 0 {
		where.Reincluded = nil
		if meta != nil {
			meta.readingReincluded = nil
			meta.reincludedParents = nil
		}
		return
	}
	keptReinc := where.Reincluded[:0]
	for _, r := range where.Reincluded {
		rk := wirePlaceKey(r)
		if meta != nil && len(meta.reincludedParents[rk]) > 0 {
			orig := meta.reincludedParents[rk]
			surv := make([]string, 0, len(orig))
			for _, pk := range orig {
				if !dropKeys[pk] {
					surv = append(surv, pk)
				}
			}
			if len(surv) == 0 {
				delete(meta.reincludedParents, rk)
				if meta.readingReincluded != nil {
					delete(meta.readingReincluded, rk)
				}
				continue // drop orphan reincluded node
			}
			meta.reincludedParents[rk] = surv
		}
		keptReinc = append(keptReinc, r)
	}
	if len(keptReinc) == 0 {
		where.Reincluded = nil
	} else {
		where.Reincluded = keptReinc
	}
}

func dropWireReincludedKeys(where *settle.WireWhere, meta *wireWhereGradeMeta, dropKeys map[string]bool) {
	if where == nil || len(dropKeys) == 0 || len(where.Reincluded) == 0 {
		return
	}
	kept := where.Reincluded[:0]
	for _, r := range where.Reincluded {
		rk := wirePlaceKey(r)
		if dropKeys[rk] {
			if meta != nil {
				if meta.readingReincluded != nil {
					delete(meta.readingReincluded, rk)
				}
				if meta.reincludedParents != nil {
					delete(meta.reincludedParents, rk)
				}
			}
			continue
		}
		kept = append(kept, r)
	}
	if len(kept) == 0 {
		where.Reincluded = nil
	} else {
		where.Reincluded = kept
	}
}

func survivingWireKeySet(places []settle.WirePlace) map[string]bool {
	if len(places) == 0 {
		return nil
	}
	m := make(map[string]bool, len(places))
	for _, p := range places {
		m[wirePlaceKey(p)] = true
	}
	return m
}

func whereHasUserGradeExclusion(where *settle.WireWhere, meta wireWhereGradeMeta) bool {
	if where == nil {
		return false
	}
	for _, x := range where.Excluded {
		if !meta.isReadingExcluded(wirePlaceKey(x)) {
			return true
		}
	}
	for _, r := range where.Reincluded {
		if !meta.isReadingReincluded(wirePlaceKey(r)) {
			return true
		}
	}
	return false
}

// resolveWireWhereIssue is the single wire-boundary disposal function for all
// where-dimension failures from both Hub pre-check validation and node-ID
// alignment (bounds/opaque ID validation, places or reincluded over 32,
// system-mapping mismatch, dropped non-expressible exclusions, unaligned
// nodes, and many-to-one cross-set collisions).
//
// Grade invariant: user-grade exclusions and reinclusions are never broken
// (any failing user-grade node, dropped user-grade exclusion, user x user
// collision, or whole-where failure while carrying surviving user-grade
// exclusions omits the entry whole with ID only). Reading-grade failures widen
// cleanly (dropping failing reading-grade nodes and any orphaned reincluded
// nodes, or dropping reading-grade exclusions alongside whole-where unstated
// degradation) so the entry still emits.
func resolveWireWhereIssue(entryID string, where *settle.WireWhere, meta wireWhereGradeMeta, issues wireWhereIssues, audit *WireApplicabilityAudit) (*settle.WireWhere, bool, bool, bool) {
	hasCapOverflow := where != nil && (len(where.Excluded) > wirePlacesMax || len(where.Reincluded) > wirePlacesMax)
	if issues.empty() && !hasCapOverflow {
		return where, false, false, false
	}
	degraded := false
	alignDegraded := false

	// Step A: dropped non-expressible exclusions from FoldForWire.
	if len(issues.droppedUserExclusions) > 0 {
		if audit != nil {
			audit.recordNoSendReasons(entryID, issues.droppedUserExclusions...)
		}
		return nil, true, false, false
	}
	if len(issues.droppedReadingExclusions) > 0 {
		degraded = true
		if audit != nil {
			for _, reason := range issues.droppedReadingExclusions {
				audit.addDegraded(reason)
			}
		}
	}

	// Step B: individual failing nodes in where.Excluded (alignment or Hub pre-check).
	if len(issues.badExcluded) > 0 && where != nil && len(where.Excluded) > 0 {
		exclKeys := survivingWireKeySet(where.Excluded)
		var userReasons []string
		anyAlignNoSend := false
		dropReading := make(map[string]bool)
		var readingDropReasons []string
		for _, f := range issues.badExcluded {
			if !exclKeys[f.key] {
				continue
			}
			if !meta.isReadingExcluded(f.key) {
				r := f.reason
				if r == "" {
					r = WireNoSendExcludedWhereBounds
				}
				if !slices.Contains(userReasons, r) {
					userReasons = append(userReasons, r)
				}
				if f.fromAlign {
					anyAlignNoSend = true
				}
				continue
			}
			dropReading[f.key] = true
			if f.fromAlign {
				alignDegraded = true
				if !slices.Contains(readingDropReasons, WireDegradeUnalignedReadingExclusionDropped) {
					readingDropReasons = append(readingDropReasons, WireDegradeUnalignedReadingExclusionDropped)
				}
			} else if !slices.Contains(readingDropReasons, WireDegradeReadingExclusionBoundsDropped) {
				readingDropReasons = append(readingDropReasons, WireDegradeReadingExclusionBoundsDropped)
			}
		}
		if len(userReasons) > 0 {
			if audit != nil {
				audit.recordNoSendReasons(entryID, userReasons...)
				if anyAlignNoSend {
					audit.recordAlignedNoSend(entryID)
				}
			}
			return nil, true, false, false
		}
		if len(dropReading) > 0 {
			dropWireExcludedKeys(where, &meta, dropReading)
			degraded = true
			if audit != nil {
				for _, r := range readingDropReasons {
					audit.addDegraded(r)
				}
			}
		}
	}

	// Step C: individual failing nodes in where.Reincluded (alignment or Hub pre-check).
	if len(issues.badReincluded) > 0 && where != nil && len(where.Reincluded) > 0 {
		reincKeys := survivingWireKeySet(where.Reincluded)
		var userReasons []string
		anyAlignNoSend := false
		var readingFailures []wireNodeFailure
		for _, f := range issues.badReincluded {
			if !reincKeys[f.key] {
				continue
			}
			if !meta.isReadingReincluded(f.key) {
				r := f.reason
				if r == "" {
					r = WireNoSendExcludedWhereBounds
				}
				if !slices.Contains(userReasons, r) {
					userReasons = append(userReasons, r)
				}
				if f.fromAlign {
					anyAlignNoSend = true
				}
				continue
			}
			readingFailures = append(readingFailures, f)
		}
		if len(userReasons) > 0 {
			if audit != nil {
				audit.recordNoSendReasons(entryID, userReasons...)
				if anyAlignNoSend {
					audit.recordAlignedNoSend(entryID)
				}
			}
			return nil, true, false, false
		}
		if len(readingFailures) > 0 {
			exclKeys := survivingWireKeySet(where.Excluded)
			dropReinc := make(map[string]bool, len(readingFailures))
			dropReadingParents := make(map[string]bool)
			var readingDropReasons []string
			for _, f := range readingFailures {
				dropReinc[f.key] = true
				var survParents []string
				for _, pk := range meta.reincludedParents[f.key] {
					if exclKeys[pk] {
						survParents = append(survParents, pk)
					}
				}
				allReadingParents := len(survParents) > 0
				for _, pk := range survParents {
					if !meta.isReadingExcluded(pk) {
						allReadingParents = false
						break
					}
				}
				if allReadingParents {
					for _, pk := range survParents {
						dropReadingParents[pk] = true
					}
				}
				if f.fromAlign {
					alignDegraded = true
					if !slices.Contains(readingDropReasons, WireDegradeUnalignedReadingReincludedDropped) {
						readingDropReasons = append(readingDropReasons, WireDegradeUnalignedReadingReincludedDropped)
					}
				} else if !slices.Contains(readingDropReasons, WireDegradeReadingReincludedBoundsDropped) {
					readingDropReasons = append(readingDropReasons, WireDegradeReadingReincludedBoundsDropped)
				}
			}
			dropWireReincludedKeys(where, &meta, dropReinc)
			if len(dropReadingParents) > 0 {
				dropWireExcludedKeys(where, &meta, dropReadingParents)
			}
			degraded = true
			if audit != nil {
				for _, r := range readingDropReasons {
					audit.addDegraded(r)
				}
			}
		}
	}

	// Step D: cross-set alignment collisions (same normalized (kind, id) in
	// both where.Excluded and where.Reincluded).
	if len(issues.collisions) > 0 && where != nil && len(where.Excluded) > 0 && len(where.Reincluded) > 0 {
		for _, ck := range issues.collisions {
			exclKeys := survivingWireKeySet(where.Excluded)
			reincKeys := survivingWireKeySet(where.Reincluded)
			if !exclKeys[ck] || !reincKeys[ck] {
				continue
			}
			xReading := meta.isReadingExcluded(ck)
			rReading := meta.isReadingReincluded(ck)
			switch {
			case !xReading && !rReading:
				// User exclusion x user reinclusion: omitting whole preserves both.
				if audit != nil {
					audit.recordNoSendReasons(entryID, WireNoSendAlignCollisionUser)
					audit.recordAlignedNoSend(entryID)
				}
				return nil, true, false, false
			case !xReading && rReading:
				// User exclusion wins over reading-grade reinclusion.
				dropWireReincludedKeys(where, &meta, map[string]bool{ck: true})
			case xReading && !rReading:
				// User reinclusion wins over reading-grade exclusion (orphan cleanup
				// also drops ck from Reincluded if no other parent exclusion remains).
				dropWireExcludedKeys(where, &meta, map[string]bool{ck: true})
			default:
				// Reading x reading: widen by dropping both.
				dropWireReincludedKeys(where, &meta, map[string]bool{ck: true})
				dropWireExcludedKeys(where, &meta, map[string]bool{ck: true})
			}
			degraded = true
			alignDegraded = true
			if audit != nil {
				audit.addDegraded(WireDegradeAlignCollisionReadingDropped)
			}
		}
	}

	// Step E: enforce Hub <= 32 cap on surviving Excluded and Reincluded.
	if where != nil && len(where.Excluded) > wirePlacesMax {
		dropReading := make(map[string]bool)
		remaining := len(where.Excluded)
		for i := len(where.Excluded) - 1; i >= 0 && remaining > wirePlacesMax; i-- {
			xk := wirePlaceKey(where.Excluded[i])
			if meta.isReadingExcluded(xk) {
				dropReading[xk] = true
				remaining--
			}
		}
		if len(dropReading) > 0 {
			dropWireExcludedKeys(where, &meta, dropReading)
			degraded = true
			if audit != nil {
				audit.addDegraded(WireDegradeReadingExclusionBoundsDropped)
			}
		}
		if len(where.Excluded) > wirePlacesMax {
			if audit != nil {
				audit.recordNoSendReasons(entryID, WireNoSendExcludedWhereBounds)
			}
			return nil, true, false, false
		}
	}
	if where != nil && len(where.Reincluded) > wirePlacesMax {
		dropReinc := make(map[string]bool)
		dropParents := make(map[string]bool)
		exclKeys := survivingWireKeySet(where.Excluded)
		remaining := len(where.Reincluded)
		for i := len(where.Reincluded) - 1; i >= 0 && remaining > wirePlacesMax; i-- {
			rk := wirePlaceKey(where.Reincluded[i])
			if !meta.isReadingReincluded(rk) {
				continue
			}
			dropReinc[rk] = true
			remaining--
			var survParents []string
			for _, pk := range meta.reincludedParents[rk] {
				if exclKeys[pk] {
					survParents = append(survParents, pk)
				}
			}
			allReading := len(survParents) > 0
			for _, pk := range survParents {
				if !meta.isReadingExcluded(pk) {
					allReading = false
					break
				}
			}
			if allReading {
				for _, pk := range survParents {
					dropParents[pk] = true
				}
			}
		}
		if len(dropReinc) > 0 {
			dropWireReincludedKeys(where, &meta, dropReinc)
			if len(dropParents) > 0 {
				dropWireExcludedKeys(where, &meta, dropParents)
			}
			degraded = true
			if audit != nil {
				audit.addDegraded(WireDegradeReadingReincludedBoundsDropped)
			}
		}
		if len(where.Reincluded) > wirePlacesMax {
			issues.addWholeReason(WireDegradeReincludedOver32, false)
		}
	}

	// Step F: whole-where failures (limited positive Places invalid/unaligned/>32,
	// unstated Places Hub syntax error, system_mapping_mismatch, invalid Mode,
	// or user-grade reincluded > 32).
	if len(issues.wholeWhereReasons) > 0 {
		if whereHasUserGradeExclusion(where, meta) {
			if audit != nil {
				audit.recordNoSendReasons(entryID, WireNoSendExcludedWhereBounds)
				if issues.wholeWhereFromAlign {
					audit.recordAlignedNoSend(entryID)
				}
			}
			return nil, true, false, false
		}
		if audit != nil {
			if where != nil && len(where.Excluded) > 0 {
				if issues.wholeWhereFromAlign {
					audit.addDegraded(WireDegradeUnalignedReadingExclusionDropped)
				} else {
					audit.addDegraded(WireDegradeReadingExclusionBoundsDropped)
				}
			}
			for _, reason := range issues.wholeWhereReasons {
				audit.addDegraded(reason)
			}
		}
		return &settle.WireWhere{Mode: settle.WireModeUnstated}, false, true, alignDegraded || issues.wholeWhereFromAlign
	}

	// Step G: enforce zero-orphan reincluded invariant.
	if where != nil && len(where.Excluded) == 0 {
		where.Reincluded = nil
	}
	return where, false, degraded, alignDegraded
}

func invalidWirePlaceIDReason(kind string) string {
	switch kind {
	case settle.WirePlaceTask:
		return WireDegradeInvalidTaskPlaceID
	case settle.WirePlaceProject:
		return WireDegradeInvalidProjectPlaceID
	default:
		return WireDegradeInvalidOtherPlaceID
	}
}

func collectWireWhereBoundsIssues(where *settle.WireWhere, issues *wireWhereIssues) {
	if where == nil || issues == nil {
		return
	}
	if !validWireMode(where.Mode) {
		issues.addWholeReason(WireDegradeWhereOtherBounds, false)
	}
	if len(where.Places) > wirePlacesMax {
		issues.addWholeReason(WireDegradePlacesOver32, false)
	}
	for _, p := range where.Places {
		if !validWirePlaceKind(p.Kind) || utf8.RuneCountInString(p.Name) > wirePlaceNameMax {
			issues.addWholeReason(WireDegradeWhereOtherBounds, false)
		}
		if !validWirePlaceID(p.ID) {
			issues.addWholeReason(invalidWirePlaceIDReason(p.Kind), false)
		}
	}
	for _, x := range where.Excluded {
		if !validWirePlaceKind(x.Kind) || utf8.RuneCountInString(x.Name) > wirePlaceNameMax || !validWirePlaceID(x.ID) {
			issues.addBadExcluded(wirePlaceKey(x), WireNoSendExcludedWhereBounds, false)
		}
	}
	for _, r := range where.Reincluded {
		if !validWirePlaceKind(r.Kind) || utf8.RuneCountInString(r.Name) > wirePlaceNameMax || !validWirePlaceID(r.ID) {
			issues.addBadReincluded(wirePlaceKey(r), WireNoSendExcludedWhereBounds, false)
		}
	}
}

// applyWireBoundaryGuard runs the Hub applicability validator and dispatches
// all where-dimension issues and dropped-exclusion checks through
// resolveWireWhereIssue. Failing who or when dimensions are degraded
// independently to explicit mode "unstated".
func applyWireBoundaryGuard(entryID string, where *settle.WireWhere, who *settle.WireWho, when *settle.WireWhen, extraWhereReasons []string, droppedExclusionReasons []string, audit *WireApplicabilityAudit) (*settle.WireWhere, *settle.WireWho, *settle.WireWhen, bool, bool) {
	var issues wireWhereIssues
	for _, r := range extraWhereReasons {
		issues.addWholeReason(r, false)
	}
	for _, r := range droppedExclusionReasons {
		if r != "" && !slices.Contains(issues.droppedUserExclusions, r) {
			issues.droppedUserExclusions = append(issues.droppedUserExclusions, r)
		}
	}
	gotWhere, gotWho, gotWhen, noSend, degraded, _ := applyWireBoundaryGuardWithMeta(entryID, where, who, when, wireWhereGradeMeta{}, issues, audit)
	return gotWhere, gotWho, gotWhen, noSend, degraded
}

func applyWireBoundaryGuardWithMeta(entryID string, where *settle.WireWhere, who *settle.WireWho, when *settle.WireWhen, meta wireWhereGradeMeta, issues wireWhereIssues, audit *WireApplicabilityAudit) (*settle.WireWhere, *settle.WireWho, *settle.WireWhen, bool, bool, bool) {
	collectWireWhereBoundsIssues(where, &issues)
	_, whoReasons, whenReasons := ValidateWireTripleForHub(nil, who, when)
	var whereNoSend, whereDegraded, alignDegraded bool
	where, whereNoSend, whereDegraded, alignDegraded = resolveWireWhereIssue(entryID, where, meta, issues, audit)
	if whereNoSend {
		return nil, nil, nil, true, false, false
	}
	degraded := whereDegraded
	if len(whoReasons) > 0 {
		degraded = true
		if audit != nil {
			for _, reason := range whoReasons {
				audit.addDegraded(reason)
			}
		}
		who = &settle.WireWho{Mode: settle.WireModeUnstated}
	}
	if len(whenReasons) > 0 {
		degraded = true
		if audit != nil {
			for _, reason := range whenReasons {
				audit.addDegraded(reason)
			}
		}
		when = &settle.WireWhen{Mode: settle.WireModeUnstated}
	}
	return where, who, when, false, degraded, alignDegraded
}

// FoldResolvedReadingForWire folds a pre-resolved exitline.ResolvedReading for
// wire delivery. When rr.PerEntryCorrections is false, it stays inert (nil
// blocks, NoSend=false) so wire output remains byte-for-byte identical to off
// mode rather than emitting entries without user exclusions.
func FoldResolvedReadingForWire(id string, rr exitline.ResolvedReading, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	return foldResolvedReadingForWire(id, rr, nil, opts, audit, true)
}

func foldResolvedReadingForWire(id string, rr exitline.ResolvedReading, backing []*entry.Entry, opts WireFoldOptions, audit *WireApplicabilityAudit, recordReadingFallback bool) WireFoldResult {
	if !rr.PerEntryCorrections {
		if audit != nil {
			audit.InactiveNoCorrections = true
			audit.SkippedNoCorrections++
		}
		return WireFoldResult{}
	}
	return foldReadingForWire(id, rr.Reading, rr.Corrections, backing, opts, audit, recordReadingFallback)
}

// FoldEntriesForWire reads live backing entries' applicability and per-entry
// corrections through opts.Reader (defaulting to exitline.ReadingFromEntriesResolved)
// and folds the resolved reading through FoldResolvedReadingForWire.
//
// When no live backing entries exist, it leaves the wire blocks nil without
// marking NoSend so purely synthetic entries stay unaffected.
//
// When the shared reader reports PerEntryCorrections=false (per-entry corrections
// not yet wired), FoldEntriesForWire stays inert (nil blocks, NoSend=false) so
// wire output remains byte-for-byte identical to off mode rather than emitting
// entries without user exclusions.
func FoldEntriesForWire(id string, entries []*entry.Entry, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	var live []*entry.Entry
	for _, e := range entries {
		if e != nil && e.Live() {
			live = append(live, e)
		}
	}
	if len(live) == 0 {
		if audit != nil {
			audit.NoBacking++
		}
		return WireFoldResult{}
	}

	reader := opts.Reader
	if reader == nil {
		reader = exitline.ReadingFromEntriesResolved
	}
	rr := reader(opts.Source, id, live, opts.Base.claimsContext(id))
	if !rr.PerEntryCorrections {
		return foldResolvedReadingForWire(id, rr, live, opts, audit, true)
	}

	inspectedClaims := inspectEntriesClaimsHealth(live, audit)
	return foldResolvedReadingForWire(id, rr, live, opts, audit, !inspectedClaims)
}

type wirePoolAttached struct {
	where  *settle.WireWhere
	who    *settle.WireWho
	when   *settle.WireWhen
	noSend bool
}

// wirePoolState holds the snapshot-scoped, deduplicated wire applicability
// folding results and audit counts built once per pool snapshot.
type wirePoolState struct {
	byID  map[string]wirePoolAttached
	audit WireApplicabilityAudit
}

type w2WireCacheKey struct {
	w2Hash     [16]byte
	wireAppKey string
}

type w2WireCacheEntry struct {
	key   w2WireCacheKey
	state *wirePoolState
}

func w2SurfaceFingerprint(w2 *W2Surface) [16]byte {
	h := fnv.New128a()
	if w2 != nil {
		hashString(h, w2.AsOf)
		hashInt(h, len(w2.Entries))
		for i := range w2.Entries {
			hashString(h, w2.Entries[i].ID)
		}
	}
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func (v *poolRoomView) lookupW2WireState(ck w2WireCacheKey) (*wirePoolState, bool) {
	if v == nil {
		return nil, false
	}
	p := v.w2WireCache.Load()
	if p == nil {
		return nil, false
	}
	for i := range *p {
		if (*p)[i].key == ck {
			return (*p)[i].state, true
		}
	}
	return nil, false
}

func (v *poolRoomView) getOrBuildW2WireState(ck w2WireCacheKey, build func() *wirePoolState) *wirePoolState {
	if v == nil {
		return build()
	}
	if ws, ok := v.lookupW2WireState(ck); ok {
		return ws
	}
	return v.w2WireSF.Do(ck, func() *wirePoolState {
		if ws, ok := v.lookupW2WireState(ck); ok {
			return ws
		}
		ws := build()
		for {
			curPtr := v.w2WireCache.Load()
			var cur []w2WireCacheEntry
			if curPtr != nil {
				cur = *curPtr
				for i := range cur {
					if cur[i].key == ck {
						return cur[i].state
					}
				}
			}
			var next []w2WireCacheEntry
			if len(cur) >= maxPoolCache {
				next = make([]w2WireCacheEntry, len(cur))
				copy(next, cur[1:])
				next[len(next)-1] = w2WireCacheEntry{key: ck, state: ws}
			} else {
				next = make([]w2WireCacheEntry, len(cur)+1)
				copy(next, cur)
				next[len(cur)] = w2WireCacheEntry{key: ck, state: ws}
			}
			if v.w2WireCache.CompareAndSwap(curPtr, &next) {
				return ws
			}
		}
	})
}

func evalWirePoolItem(st *store.State, id string, direct *entry.Entry, backingIDs []string, opts WireFoldOptions, byID map[string]wirePoolAttached, audit *WireApplicabilityAudit) {
	var backing []*entry.Entry
	if direct != nil {
		backing = []*entry.Entry{direct}
	} else if len(backingIDs) > 0 {
		backing = backingEntriesOf(st, backingIDs)
	}
	if len(backing) == 0 {
		audit.NoBacking++
		return
	}
	res := FoldEntriesForWire(id, backing, opts, audit)
	if res.NoSend {
		byID[id] = wirePoolAttached{noSend: true}
		return
	}
	if res.Where != nil || res.Who != nil || res.When != nil {
		byID[id] = wirePoolAttached{
			where: res.Where,
			who:   res.Who,
			when:  res.When,
		}
	}
}

// buildWirePoolState evaluates every unique item in a poolRoomView snapshot
// exactly once so multi-page reads and repeated Hub requests share one
// deduplicated audit and one folded map without recounting entries.
func buildWirePoolState(st *store.State, standing []item, baseItems []compactItem, baseEnd int, promotedIDs map[string]bool, opts WireFoldOptions) *wirePoolState {
	seen := make(map[string]bool, len(standing)+baseEnd)
	byID := make(map[string]wirePoolAttached)
	var audit WireApplicabilityAudit

	for _, it := range standing {
		id := it.id()
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		evalWirePoolItem(st, id, it.e, it.backingIDs, opts, byID, &audit)
	}
	for i := 0; i < baseEnd; i++ {
		ci := baseItems[i]
		id := ci.id()
		if id == "" || seen[id] || (len(promotedIDs) > 0 && promotedIDs[id]) {
			continue
		}
		seen[id] = true
		var backingIDs []string
		if ci.cx != nil {
			backingIDs = ci.cx.backingIDs
		}
		evalWirePoolItem(st, id, ci.e, backingIDs, opts, byID, &audit)
	}
	if len(byID) == 0 {
		byID = nil
	}
	return &wirePoolState{byID: byID, audit: audit}
}

// buildW2WirePoolState evaluates every unique item in a W2 surface + base pool
// snapshot once, producing the same deduplicated audit semantics as buildWirePoolState.
func buildW2WirePoolState(st *store.State, w2Items []item, baseItems []compactItem, baseEnd int, skipBase func(string) bool, opts WireFoldOptions) *wirePoolState {
	seen := make(map[string]bool, len(w2Items)+baseEnd)
	byID := make(map[string]wirePoolAttached)
	var audit WireApplicabilityAudit

	for _, it := range w2Items {
		id := it.id()
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var direct *entry.Entry
		if st != nil {
			direct = st.Entries[id]
		}
		evalWirePoolItem(st, id, direct, it.backingIDs, opts, byID, &audit)
	}
	for i := 0; i < baseEnd; i++ {
		ci := baseItems[i]
		id := ci.id()
		if id == "" || seen[id] || (skipBase != nil && skipBase(id)) {
			continue
		}
		seen[id] = true
		var backingIDs []string
		if ci.cx != nil {
			backingIDs = ci.cx.backingIDs
		}
		evalWirePoolItem(st, id, ci.e, backingIDs, opts, byID, &audit)
	}
	if len(byID) == 0 {
		byID = nil
	}
	return &wirePoolState{byID: byID, audit: audit}
}

func applyWirePoolState(ent Entry, ws *wirePoolState) (Entry, bool) {
	if ws == nil || len(ws.byID) == 0 {
		return ent, true
	}
	wa, ok := ws.byID[ent.ID]
	if !ok {
		return ent, true
	}
	if wa.noSend {
		return Entry{}, false
	}
	if wa.where != nil {
		ent.Where = cloneWireWhere(*wa.where)
	}
	if wa.who != nil {
		ent.Who = cloneWireWho(*wa.who)
	}
	if wa.when != nil {
		ent.When = cloneWireWhen(*wa.when)
	}
	return ent, true
}

// inspectEntriesClaimsHealth checks persisted Entry.Claims on live backing
// entries for audit counters (group count above WireClaimsGroupSoftLimit and
// unreadable version/seen/rejected/corrupt states). It returns true if any
// backing entry carried a non-nil Claims store.
func inspectEntriesClaimsHealth(entries []*entry.Entry, audit *WireApplicabilityAudit) bool {
	if audit == nil {
		return false
	}
	anyClaims := false
	over16 := false
	seenUnreadable := map[string]bool{}
	for _, e := range entries {
		if e == nil || e.Claims == nil {
			continue
		}
		anyClaims = true
		if len(e.Claims.G) > WireClaimsGroupSoftLimit {
			over16 = true
		}
		if ok, reason := e.Claims.ReadableFor(e.Evidence); !ok && reason != entry.ClaimsUnreadableAbsent {
			seenUnreadable[reason] = true
		}
	}
	if over16 {
		audit.GroupsOver16++
	}
	for reason := range seenUnreadable {
		audit.addUnreadable(reason)
	}
	return anyClaims
}

func cloneWireWhere(in settle.WireWhere) *settle.WireWhere {
	out := &settle.WireWhere{
		Mode: in.Mode,
	}
	if len(in.Places) > 0 {
		out.Places = slices.Clone(in.Places)
	}
	if len(in.Excluded) > 0 {
		out.Excluded = slices.Clone(in.Excluded)
	}
	if len(in.Reincluded) > 0 {
		out.Reincluded = slices.Clone(in.Reincluded)
	}
	return out
}

func cloneWireWho(in settle.WireWho) *settle.WireWho {
	out := &settle.WireWho{
		Mode: in.Mode,
	}
	if len(in.Executors) > 0 {
		out.Executors = slices.Clone(in.Executors)
	}
	return out
}

func cloneWireWhen(in settle.WireWhen) *settle.WireWhen {
	out := &settle.WireWhen{
		Mode:  in.Mode,
		Start: in.Start,
	}
	if in.End != nil {
		cp := *in.End
		out.End = &cp
	}
	return out
}

// ValidateWireTripleForHub is the single Hub memory.entries applicability
// validator in this module:
//   - where: mode in {limited, any, unstated}; len(places)<=32, len(excluded)<=32,
//     len(reincluded)<=32; each place has kind in {system, space, project, task},
//     opaque id (valid UTF-8, 1..128 runes, not empty or whitespace-only, no
//     control characters, no leading/trailing whitespace, counted separately by
//     task/project/other kind), and rune count of name <= 128.
//   - who: mode in {limited, any, unstated}; len(executors)<=4; each executor
//     in {main, leader, worker, background}.
//   - when: mode in {limited, any, unstated}; start empty or a real calendar
//     date in YYYY, YYYY-MM, or YYYY-MM-DD; when end != nil: end.date empty or
//     a real calendar date, at least one of end.date or end.event set,
//     end.event empty or "todo_closed", and rune counts of end.ref and
//     end.label <= 128.
//
// Each dimension is validated independently and returns deduplicated reason
// codes when any Hub rule fails; empty slices indicate the dimension satisfies
// every Hub entry-validation rule.
func ValidateWireTripleForHub(where *settle.WireWhere, who *settle.WireWho, when *settle.WireWhen) (whereReasons, whoReasons, whenReasons []string) {
	appendUnique := func(dst []string, reason string) []string {
		if slices.Contains(dst, reason) {
			return dst
		}
		return append(dst, reason)
	}
	if where != nil {
		if !validWireMode(where.Mode) {
			whereReasons = appendUnique(whereReasons, WireDegradeWhereOtherBounds)
		}
		if len(where.Places) > wirePlacesMax {
			whereReasons = appendUnique(whereReasons, WireDegradePlacesOver32)
		}
		if len(where.Excluded) > wirePlacesMax {
			whereReasons = appendUnique(whereReasons, WireDegradeWhereOtherBounds)
		}
		if len(where.Reincluded) > wirePlacesMax {
			whereReasons = appendUnique(whereReasons, WireDegradeReincludedOver32)
		}
		for _, places := range [][]settle.WirePlace{where.Places, where.Excluded, where.Reincluded} {
			for _, p := range places {
				if !validWirePlaceKind(p.Kind) || utf8.RuneCountInString(p.Name) > wirePlaceNameMax {
					whereReasons = appendUnique(whereReasons, WireDegradeWhereOtherBounds)
				}
				if !validWirePlaceID(p.ID) {
					switch p.Kind {
					case settle.WirePlaceTask:
						whereReasons = appendUnique(whereReasons, WireDegradeInvalidTaskPlaceID)
					case settle.WirePlaceProject:
						whereReasons = appendUnique(whereReasons, WireDegradeInvalidProjectPlaceID)
					default:
						whereReasons = appendUnique(whereReasons, WireDegradeInvalidOtherPlaceID)
					}
				}
			}
		}
	}
	if who != nil {
		if !validWireMode(who.Mode) || len(who.Executors) > wireExecutorsMax {
			whoReasons = appendUnique(whoReasons, WireDegradeWhoBounds)
		}
		for _, role := range who.Executors {
			if !validWireExecutor(role) {
				whoReasons = appendUnique(whoReasons, WireDegradeWhoBounds)
			}
		}
	}
	if when != nil {
		if !validWireMode(when.Mode) || !validWireDate(when.Start) {
			whenReasons = appendUnique(whenReasons, WireDegradeWhenBounds)
		}
		if when.End != nil {
			end := when.End
			if !validWireDate(end.Date) ||
				utf8.RuneCountInString(end.Ref) > wireWhenRefMax ||
				utf8.RuneCountInString(end.Label) > wireWhenLabelMax ||
				(end.Date == "" && end.Event == "") ||
				(end.Event != "" && end.Event != "todo_closed") {
				whenReasons = appendUnique(whenReasons, WireDegradeWhenBounds)
			}
		}
	}
	return whereReasons, whoReasons, whenReasons
}

// normalizeWirePlaceID mirrors Hub place-coordinate normalization: trim
// outer whitespace, collapse inner whitespace runs to a single space, and
// fold to lower case.
func normalizeWirePlaceID(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func hasWireControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// validWirePlaceID checks Hub's opaque MemoryPlaceID rule: valid UTF-8,
// 1..128 Unicode code points before normalization, not empty or
// whitespace-only, and no Unicode control characters (Cc).
//
// Conservative check pending platform schema finalization: while the hub's
// memory.schema.json pattern rejects leading whitespace whereas its Go
// placeIDOK accepts it, IDs with leading or trailing whitespace are treated as
// pre-check failures here so they route through resolveWireWhereIssue without
// mutating IDs on the extension side.
func validWirePlaceID(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > wirePlaceIDMax || strings.TrimSpace(s) == "" {
		return false
	}
	if strings.TrimSpace(s) != s {
		return false
	}
	return !hasWireControlChar(s)
}

func validWireMode(m string) bool {
	switch m {
	case settle.WireModeLimited, settle.WireModeAny, settle.WireModeUnstated:
		return true
	default:
		return false
	}
}

func validWirePlaceKind(k string) bool {
	switch k {
	case settle.WirePlaceSystem, settle.WirePlaceSpace, settle.WirePlaceProject, settle.WirePlaceTask:
		return true
	default:
		return false
	}
}

func validWireExecutor(role string) bool {
	switch role {
	case "main", "leader", "worker", "background":
		return true
	default:
		return false
	}
}

func validWireDate(s string) bool {
	if s == "" {
		return true
	}
	if !wireWhenDateRe.MatchString(s) {
		return false
	}
	for _, layout := range []string{"2006-01-02", "2006-01", "2006"} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}
