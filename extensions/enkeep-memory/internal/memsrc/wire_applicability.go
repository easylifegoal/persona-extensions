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
//   - place.id: opaque string; valid UTF-8, no control characters, non-empty
//     after trim/collapse-whitespace/lowercase normalization, 1..128 runes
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
	// WireNoSendDeadlinesClauseOverflow marks an entry omitted whole because its
	// per-place differing-deadlines condition clause cannot fit within MaxText
	// even after shortening body text; condition clauses are never truncated and
	// user-grade differing deadlines are never emitted bare under the widest window.
	WireNoSendDeadlinesClauseOverflow = "deadlines_clause_over_max_text"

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
	// UnifiedLine reports whether the caller already formats per-group deadlines
	// through exitline (so the non-unified deadlines clause append does not run).
	UnifiedLine bool
}

// WireFoldResult is the output of folding one entry or reading for wire delivery.
type WireFoldResult struct {
	Where         *settle.WireWhere
	Who           *settle.WireWho
	When          *settle.WireWhen
	NoSend        bool
	Degraded      bool
	UserDeadlines bool
	Raw           settle.WireApplicability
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
func wireApplicabilityCacheKey(enabled, hubReincluded, unifiedLine bool, expectedSystemID string, base WireReadingBase, readerKey string) string {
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
	if unifiedLine {
		writeStr("u1")
	} else {
		writeStr("u0")
	}
	writeStr(strings.ToLower(strings.TrimSpace(expectedSystemID)))
	writeStr(readerKey)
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

func foldReadingForWire(entryID string, r settle.ClaimsReading, corrections []settle.ClaimsCorrection, opts WireFoldOptions, audit *WireApplicabilityAudit, recordReadingFallback bool) WireFoldResult {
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
	return finalizeFoldedWire(id, r, corrections, w, opts, audit)
}

func finalizeFoldedWire(id string, r settle.ClaimsReading, corrections []settle.ClaimsCorrection, w settle.WireApplicability, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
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

	var extraWhereReasons []string
	if !CheckWireSystemMapping(opts.ExpectedHubSystemID) {
		if audit != nil {
			audit.SystemMappingMismatch++
		}
		extraWhereReasons = append(extraWhereReasons, WireDegradeSystemMapping)
	}
	var droppedExclusionReasons []string
	if slices.Contains(w.Inexact, settle.FoldInexactExclusionDrop) {
		droppedExclusionReasons = append(droppedExclusionReasons, WireNoSendExclusionNotExpressible)
	}
	if slices.Contains(w.Inexact, settle.FoldInexactActorExclusion) {
		droppedExclusionReasons = append(droppedExclusionReasons, WireNoSendActorExclusionNotExpressible)
	}

	_, _, whenPreErrs := ValidateWireTripleForHub(nil, nil, when)
	whenDegraded := len(whenPreErrs) > 0

	var guardNoSend, degraded bool
	where, who, when, guardNoSend, degraded = applyWireBoundaryGuard(id, where, who, when, extraWhereReasons, droppedExclusionReasons, audit)
	if guardNoSend {
		return WireFoldResult{
			NoSend: true,
			Raw:    w,
		}
	}
	// Check EVERY user-grade partial exclusion dimension (where, who, when) and
	// pure-seed limited place scope individually rather than stopping at the
	// first hit: if ANY active dimension cannot be enforced by the attached wire
	// block, omit whole and record every unenforced reason. When differing
	// per-place deadlines are present (len(w.Deadlines) > 0), wire delivery
	// sends the widest window on `when` and appends per-place deadlines in the
	// condition clause unless `when` itself was degraded by Hub validation.
	if partialReasons := settle.ReadingUserPartialExclusionReasons(r, corrections, opts.Now); len(partialReasons) > 0 {
		var unenforced []string
		for _, partialReason := range partialReasons {
			enforced := true
			switch partialReason {
			case settle.UserPartialExclusionWhere:
				enforced = where != nil && (len(where.Excluded) > 0 || where.Mode == settle.WireModeLimited)
			case settle.SeedLimitedScopeWhere:
				enforced = where != nil && where.Mode == settle.WireModeLimited
			case settle.UserPartialExclusionWho:
				enforced = who != nil && who.Mode == settle.WireModeLimited
			case settle.UserPartialExclusionWhen:
				if len(w.Deadlines) > 0 {
					enforced = when != nil && !whenDegraded
				} else {
					enforced = when != nil && when.Mode == settle.WireModeLimited && !whenDegraded
				}
			}
			if !enforced {
				unenforced = append(unenforced, partialReason)
			}
		}
		if len(unenforced) > 0 {
			if audit != nil {
				audit.recordNoSendReasons(id, unenforced...)
			}
			return WireFoldResult{
				NoSend: true,
				Raw:    w,
			}
		}
	}

	// Differing per-place deadlines on the non-unified wire path append a
	// canonical condition clause to ent.Text in applyWirePoolState. Condition
	// clauses are NEVER truncated: if the clause itself cannot fit within
	// MaxText even after shortening body text, user-grade deadlines omit whole
	// with WireNoSendDeadlinesClauseOverflow; reading-grade-only deadlines omit
	// the clause and record an inexact reason.
	userDeadlines := len(w.Deadlines) > 0 && settle.ReadingHasUserGradeDeadline(r)
	if len(w.Deadlines) > 0 && !opts.UnifiedLine {
		if clause := exitline.FormatWireDeadlinesClause(w.Deadlines, ""); clause != "" && utf8.RuneCountInString(clause) >= MaxText {
			if userDeadlines {
				if audit != nil {
					audit.recordNoSend(id, WireNoSendDeadlinesClauseOverflow)
				}
				return WireFoldResult{
					NoSend: true,
					Raw:    w,
				}
			}
			if audit != nil {
				audit.addInexact(WireNoSendDeadlinesClauseOverflow)
			}
			w.Deadlines = nil
		}
	}

	if degraded && audit != nil {
		audit.DegradedEntries++
	}
	if audit != nil {
		audit.Attached++
	}
	return WireFoldResult{
		Where:         where,
		Who:           who,
		When:          when,
		Degraded:      degraded,
		UserDeadlines: userDeadlines,
		Raw:           w,
	}
}

// resolveWireWhereIssue is the single wire-boundary disposal function for all
// where-dimension failures and non-expressible dropped exclusions (Hub bounds
// or ID validation, places or reincluded over 32, system-mapping mismatch,
// dropped place exclusions, dropped user-grade actor exclusions, and future
// node-ID alignment failures).
//
// If the entry carries active exclusions (len(where.Excluded) > 0) or folding
// dropped a non-expressible exclusion (len(droppedExclusionReasons) > 0), the
// whole entry is omitted (noSend=true) with reason counts and omitted entry ID
// recorded so exclusions are never silently widened. Only entries without active
// or dropped exclusions degrade where to explicit {"mode":"unstated"}.
func resolveWireWhereIssue(entryID string, where *settle.WireWhere, reasons []string, droppedExclusionReasons []string, audit *WireApplicabilityAudit) (*settle.WireWhere, bool, bool) {
	if len(reasons) == 0 && len(droppedExclusionReasons) == 0 {
		return where, false, false
	}
	hasActiveExclusion := where != nil && len(where.Excluded) > 0
	if hasActiveExclusion || len(droppedExclusionReasons) > 0 {
		if audit != nil {
			var noSendReasons []string
			for _, r := range droppedExclusionReasons {
				if r != "" && !slices.Contains(noSendReasons, r) {
					noSendReasons = append(noSendReasons, r)
				}
			}
			if len(reasons) > 0 {
				noSendReasons = append(noSendReasons, WireNoSendExcludedWhereBounds)
			}
			if len(noSendReasons) == 0 {
				noSendReasons = append(noSendReasons, WireNoSendExcludedWhereBounds)
			}
			audit.recordNoSendReasons(entryID, noSendReasons...)
		}
		return nil, true, false
	}
	if audit != nil {
		for _, reason := range reasons {
			audit.addDegraded(reason)
		}
	}
	return &settle.WireWhere{Mode: settle.WireModeUnstated}, false, true
}

// applyWireBoundaryGuard runs the Hub applicability validator and dispatches
// all where-dimension issues and dropped-exclusion checks through
// resolveWireWhereIssue. Failing who or when dimensions are degraded
// independently to explicit mode "unstated".
func applyWireBoundaryGuard(entryID string, where *settle.WireWhere, who *settle.WireWho, when *settle.WireWhen, extraWhereReasons []string, droppedExclusionReasons []string, audit *WireApplicabilityAudit) (*settle.WireWhere, *settle.WireWho, *settle.WireWhen, bool, bool) {
	whereReasons, whoReasons, whenReasons := ValidateWireTripleForHub(where, who, when)
	for _, r := range extraWhereReasons {
		if r != "" && !slices.Contains(whereReasons, r) {
			whereReasons = append(whereReasons, r)
		}
	}
	var whereNoSend, whereDegraded bool
	where, whereNoSend, whereDegraded = resolveWireWhereIssue(entryID, where, whereReasons, droppedExclusionReasons, audit)
	if whereNoSend {
		return nil, nil, nil, true, false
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
	return where, who, when, false, degraded
}

// FoldResolvedReadingForWire folds a pre-resolved exitline.ResolvedReading for
// wire delivery. When rr.PerEntryCorrections is false, it stays inert (nil
// blocks, NoSend=false) so wire output remains byte-for-byte identical to off
// mode rather than emitting entries without user exclusions.
func FoldResolvedReadingForWire(id string, rr exitline.ResolvedReading, opts WireFoldOptions, audit *WireApplicabilityAudit) WireFoldResult {
	return foldResolvedReadingForWire(id, rr, opts, audit, true)
}

func foldResolvedReadingForWire(id string, rr exitline.ResolvedReading, opts WireFoldOptions, audit *WireApplicabilityAudit, recordReadingFallback bool) WireFoldResult {
	if !rr.PerEntryCorrections {
		if audit != nil {
			audit.InactiveNoCorrections = true
			audit.SkippedNoCorrections++
		}
		return WireFoldResult{}
	}
	return foldReadingForWire(id, rr.Reading, rr.Corrections, opts, audit, recordReadingFallback)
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
		return foldResolvedReadingForWire(id, rr, opts, audit, true)
	}

	inspectedClaims := inspectEntriesClaimsHealth(live, audit)
	return foldResolvedReadingForWire(id, rr, opts, audit, !inspectedClaims)
}

type wirePoolAttached struct {
	where         *settle.WireWhere
	who           *settle.WireWho
	when          *settle.WireWhen
	deadlines     []settle.WireDeadline
	userDeadlines bool
	noSend        bool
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
			where:         res.Where,
			who:           res.Who,
			when:          res.When,
			deadlines:     slices.Clone(res.Raw.Deadlines),
			userDeadlines: res.UserDeadlines,
		}
		return
	}
	// If claims_read=on and this item could not carry wire triples for any
	// reason (e.g. a reader withheld per-entry corrections), never let an entry
	// with user-grade exclusions go out bare without triples.
	if opts.Source != nil && opts.Source.Active() {
		rr := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, opts.Source), id, backing, opts.Base.claimsContext(id))
		if rr.PerEntryCorrections {
			if exp, notYet := settle.ClaimsAllExpired(rr.Reading, rr.Corrections, opts.Now); exp || notYet {
				audit.recordNoSend(id, string(settle.HideExpired))
				byID[id] = wirePoolAttached{noSend: true}
				return
			}
			w := settle.FoldForWire(rr.Reading, rr.Corrections, opts.Now, opts.HubReincluded)
			if w.NoSend {
				reason := w.NoSendReason
				if reason == "" {
					reason = WireNoSendFold
				}
				audit.recordNoSend(id, reason)
				byID[id] = wirePoolAttached{noSend: true}
				return
			}
			if reasons := settle.ReadingUserPartialExclusionReasons(rr.Reading, rr.Corrections, opts.Now); len(reasons) > 0 {
				audit.recordNoSendReasons(id, reasons...)
				byID[id] = wirePoolAttached{noSend: true}
				return
			}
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

func applyWirePoolState(ent Entry, ws *wirePoolState, unifiedLine bool) (Entry, bool) {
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
	// When occasions carry differing deadlines (Raw.Deadlines non-empty) on the
	// non-unified path, append the canonical per-place deadlines condition
	// clause so the widest wire `when` block is paired with explicit per-place
	// cutoff dates in ent.Text. Condition clauses are never truncated; only body
	// text is shortened to fit MaxText, and user-grade clause overflow omits the
	// entry whole (already guarded in finalizeFoldedWire and enforced defensively
	// here). UnifiedLine already renders per-group deadlines.
	if !unifiedLine && len(wa.deadlines) > 0 {
		if clause := exitline.FormatWireDeadlinesClause(wa.deadlines, ""); clause != "" {
			if !strings.Contains(ent.Text, clause) {
				budget := MaxText - utf8.RuneCountInString(clause)
				if budget <= 0 {
					if wa.userDeadlines {
						return Entry{}, false
					}
				} else {
					ent.Text = clip(ent.Text, budget) + clause
				}
			}
		}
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
//     opaque id (valid UTF-8, no control characters, 1..128 runes after
//     trim/collapse-whitespace/lowercase normalization, counted separately by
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

// validWirePlaceID reports whether s is a valid opaque Hub place ID:
// valid UTF-8, no control characters, non-empty after normalization, and
// 1..128 runes.
func validWirePlaceID(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	norm := normalizeWirePlaceID(s)
	n := utf8.RuneCountInString(norm)
	return n >= 1 && n <= wirePlaceIDMax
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
