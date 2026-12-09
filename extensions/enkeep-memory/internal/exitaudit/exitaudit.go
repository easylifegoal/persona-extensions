// Package exitaudit checks what the exits hand to the assistant against the
// three applicability readings (where, who is doing, when) and against the
// user's own past applicability corrections.
//
// It is pure: the caller loads the state, compiles the exits, reads the
// correction log and passes them in; nothing here reads a file, a clock or a
// model. Every reading goes through settle.ReadEntryClaims (the legacy-freeze
// path for entries without a stored claims record) and settle.MatchClaims, so
// the audit sees an entry the way an exit will once the readings are wired.
package exitaudit

import (
	"errors"
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona/sdk/go/wire"
)

// Line is one line of an exit as the assistant receives it.
type Line struct {
	// ID is the line's own id: a curated entry id, or the id of a ledger
	// rule, an overview pattern or a portrait claim.
	ID string
	// Text is the line exactly as the exit carries it.
	Text string
	// Entries are the curated entries the line rests on. A line whose own
	// id is an entry rests on that entry only.
	Entries []string
}

// Exit is one exit and the session it is delivered into.
type Exit struct {
	Name  string
	Facts settle.SessionFacts
	// Room is the exit's byte budget, reported beside the measured bytes
	// (0 when the exit has none).
	Room  int
	Lines []Line
	// QuoteList marks an exit that lists phrases the assistant must not
	// quote: its lines are counted, not read or checked.
	QuoteList bool
}

// Input is everything one audit reads.
type Input struct {
	// Today is the as-of day (YYYY-MM-DD) every session is read at.
	Today string
	Exits []Exit
	// Entries are the curated entries by id. Only live entries take part;
	// an entry missing here is treated as gone.
	Entries map[string]*entry.Entry
	// Base carries the context shared by every reading (known projects,
	// main space names). Its ID, Seed and Corrections are filled per entry;
	// whether an entry is a fact about the user is read from the entry.
	Base settle.ClaimsContext
	// Log is the applicability correction log in file order and LogIssues
	// the lines its reader could not take.
	Log       []settle.ApplicabilityLogEvent
	LogIssues []settle.ApplicabilityLogIssue
	// GroupOf maps an entry id to its same-text group key; nil means every
	// entry is its own group.
	GroupOf func(string) string
	// LineStats are the shared line formatter's own counts (whole lines left
	// out over budget, tails cut or dropped), nil when not provided. The audit
	// only reports them.
	LineStats *exitline.AuditStats
	// Skipped are exits that could not be built to be read; each counts as
	// one unchecked line.
	Skipped []Skipped
	// PerTurn says which per-turn list was audited at which room.
	PerTurn PerTurn
	// NotSeen names what the exits take into account that this audit does
	// not see, reported as given.
	NotSeen []string
	// WireAssumptions records the Hub capabilities assumed when recomputing
	// wire applicability offline, nil when not provided.
	WireAssumptions *WireAssumptions
	// WireAudit carries the snapshot-scoped wire applicability omission,
	// degradation, and fold violation counts recomputed through the shared
	// memsrc wire boundary, nil when omitted. Any non-zero fold violation
	// count fails CheckWireFoldViolation.
	WireAudit *memsrc.WireApplicabilityAudit
}

// Wire evaluation status values reported on WireAssumptions.Status.
const (
	WireStatusEvaluated = "evaluated"
	WireStatusSkipped   = "skipped"
	WireStatusError     = "error"
)

// Wire places sidecar cache status values reported on
// WireAssumptions.PlacesCacheStatus during offline exit-audit.
const (
	WirePlacesCacheLoaded    = "loaded"
	WirePlacesCacheMissing   = "missing"
	WirePlacesCacheDiscarded = "discarded"
)

// WireAssumptions records which Hub handshake capabilities the offline
// wire-boundary audit assumed and whether wire evaluation ran.
type WireAssumptions struct {
	HubCapabilities   []string `json:"hub_capabilities"`
	HubReincluded     bool     `json:"hub_reincluded"`
	Status            string   `json:"status,omitempty"`
	Reason            string   `json:"reason,omitempty"`
	PlacesCacheStatus string   `json:"places_cache_status,omitempty"`
	PlacesCacheReason string   `json:"places_cache_reason,omitempty"`
}

// ResolveWireEvaluation is the single decision function mapping assumed Hub
// capabilities, an optional wire-boundary audit, and an optional evaluation
// error into canonical WireAssumptions status/reason, a cloned audit, and
// whether the wire_not_evaluated hard check triggers.
//
// Exit-code invariant: exit-audit exits 0 (notEvaluated=false) ONLY when wire
// applicability was actually evaluated (status="evaluated" with non-nil audit).
// Both skipped runs (such as -wire-hub-caps none) and evaluation errors return
// notEvaluated=true so callers checking only exit code never mistake a skipped
// or errored wire check for a pass; JSON status/reason distinguishes "skipped"
// from "error".
func ResolveWireEvaluation(hubCaps []string, audit *memsrc.WireApplicabilityAudit, evalErr error) (*WireAssumptions, *memsrc.WireApplicabilityAudit, bool) {
	caps := make([]string, len(hubCaps))
	copy(caps, hubCaps)
	hubActive := memsrc.HubSupportsWireApplicability(caps)
	hubReincluded := hubActive && memsrc.HubSupportsWireReincluded(caps)
	assumptions := &WireAssumptions{
		HubCapabilities: caps,
		HubReincluded:   hubReincluded,
	}
	if !hubActive {
		assumptions.Status = WireStatusSkipped
		assumptions.Reason = "hub lacks " + wire.HubCapabilityMemoryApplicability + " capability"
		return assumptions, nil, true
	}
	if evalErr != nil {
		assumptions.Status = WireStatusError
		assumptions.Reason = strings.TrimSpace(evalErr.Error())
		if assumptions.Reason == "" {
			assumptions.Reason = "wire boundary evaluation failed"
		}
		return assumptions, nil, true
	}
	if audit == nil {
		assumptions.Status = WireStatusError
		assumptions.Reason = "wire applicability audit unavailable"
		return assumptions, nil, true
	}
	assumptions.Status = WireStatusEvaluated
	cp := audit.Clone()
	return assumptions, &cp, false
}

// Skipped is an exit that was not read, and why.
type Skipped struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// PerTurn is the per-turn list audited and the room it was compiled at.
type PerTurn struct {
	List string `json:"list"`
	Room int    `json:"room"`
}

// Hard check names, in report order. A report passes only when every one
// of them is zero.
const (
	CheckUnchecked         = "lines_unchecked"
	CheckNothingChecked    = "no_line_checked"
	CheckMismatch          = "applicability_mismatch"
	CheckDangling          = "dangling_reference"
	CheckExpired           = "expired"
	CheckConditionDropped  = "condition_dropped"
	CheckLogUnreadable     = "log_unreadable"
	CheckGroupMissing      = "correction_group_missing"
	CheckRegression        = "correction_regression"
	CheckUnverifiable      = "correction_unverifiable"
	CheckWireFoldViolation = "wire_fold_violation"
	CheckWireNotEvaluated  = "wire_not_evaluated"
)

// Report is the audit's result.
type Report struct {
	Today string `json:"today"`
	Pass  bool   `json:"pass"`
	// LinesChecked and LinesUnchecked count the exit lines read and those
	// with nothing under them to read (a skipped exit counts as one).
	// ReadingsFit says lines were read, every line of every exit was read,
	// and each fits: no mismatch, no expired line, no unchecked line. An
	// unchecked line fails the audit.
	LinesChecked   int  `json:"lines_checked"`
	LinesUnchecked int  `json:"lines_unchecked"`
	ReadingsFit    bool `json:"readings_fit"`
	// LinesWithoutEntry counts the lines resting on no curated entry (listed
	// per exit); they are checked for dangling references only.
	LinesWithoutEntry int `json:"lines_without_entry"`
	// MembersContractMismatch counts the lines whose reading by the claims
	// contract differs from the exits' own (listed per exit). It is
	// reported, not a failure, and is zero once the exits are wired to the
	// contract.
	MembersContractMismatch int `json:"members_contract_mismatch"`
	// Failures are the hard checks that are not at zero, with their counts.
	Failures []Failure `json:"failures"`
	// PerTurn is the per-turn list audited and its room; Skipped the exits
	// not read; NotSeen what the exits use that this audit does not see.
	PerTurn    PerTurn          `json:"per_turn"`
	Skipped    []Skipped        `json:"skipped"`
	NotSeen    []string         `json:"not_seen"`
	Exits      []ExitReport     `json:"exits"`
	Log        LogReport        `json:"corrections_log"`
	Regression RegressionReport `json:"regression"`
	// LineStats are reported as given; LineStatsProvided is false when the
	// caller had none.
	LineStatsProvided bool                 `json:"line_stats_provided"`
	LineStats         *exitline.AuditStats `json:"line_stats"`
	// WireAssumptions states the Hub capabilities assumed during offline wire
	// boundary evaluation (omitted when not evaluated).
	WireAssumptions *WireAssumptions `json:"wire_assumptions,omitempty"`
	// WireAudit holds the wire applicability omission, degradation, and fold
	// self-check violation counts when recomputed offline.
	WireAudit *memsrc.WireApplicabilityAudit `json:"wire_applicability,omitempty"`
}

// Failure is one hard check that is not at zero.
type Failure struct {
	Check string `json:"check"`
	Count int    `json:"count"`
}

// Run audits the exits and the correction log.
func Run(in Input) Report {
	a := newAuditor(in)
	rep := Report{
		Today:             strings.TrimSpace(in.Today),
		Exits:             make([]ExitReport, 0, len(in.Exits)),
		LineStatsProvided: in.LineStats != nil,
		LineStats:         in.LineStats,
		PerTurn:           in.PerTurn,
		Skipped:           append(make([]Skipped, 0, len(in.Skipped)), in.Skipped...),
		NotSeen:           append(make([]string, 0, len(in.NotSeen)), in.NotSeen...),
	}
	var wireNotEvaluated bool
	if in.WireAssumptions != nil {
		var evalErr error
		if strings.TrimSpace(in.WireAssumptions.Status) == WireStatusError {
			msg := strings.TrimSpace(in.WireAssumptions.Reason)
			if msg == "" {
				msg = "wire boundary evaluation failed"
			}
			evalErr = errors.New(msg)
		}
		rep.WireAssumptions, rep.WireAudit, wireNotEvaluated = ResolveWireEvaluation(in.WireAssumptions.HubCapabilities, in.WireAudit, evalErr)
		if rep.WireAssumptions != nil {
			rep.WireAssumptions.PlacesCacheStatus = in.WireAssumptions.PlacesCacheStatus
			rep.WireAssumptions.PlacesCacheReason = in.WireAssumptions.PlacesCacheReason
		}
	} else if in.WireAudit != nil {
		cp := in.WireAudit.Clone()
		rep.WireAudit = &cp
	}
	for _, x := range in.Exits {
		rep.Exits = append(rep.Exits, a.exit(x))
	}
	rep.Log = a.log()
	rep.Regression = a.regression()

	counts := map[string]int{}
	for _, x := range rep.Exits {
		rep.LinesChecked += x.Checked
		rep.LinesUnchecked += len(x.Unchecked)
		rep.LinesWithoutEntry += len(x.NoEntry)
		rep.MembersContractMismatch += len(x.ContractMismatch)
		counts[CheckMismatch] += len(x.Mismatch)
		counts[CheckDangling] += len(x.Dangling) + len(x.DanglingMarked)
		counts[CheckExpired] += len(x.Expired)
		counts[CheckConditionDropped] += len(x.ConditionDropped)
	}
	rep.LinesUnchecked += len(in.Skipped)
	counts[CheckUnchecked] = rep.LinesUnchecked
	if rep.LinesChecked == 0 {
		counts[CheckNothingChecked] = 1
	}
	counts[CheckLogUnreadable] = len(rep.Log.Unreadable)
	counts[CheckGroupMissing] = len(rep.Log.MissingGroups)
	counts[CheckRegression] = len(rep.Regression.Violations)
	counts[CheckUnverifiable] = len(rep.Regression.Unverifiable)
	if wireNotEvaluated {
		counts[CheckWireNotEvaluated] = 1
	} else if rep.WireAudit != nil {
		counts[CheckWireFoldViolation] = rep.WireAudit.TotalViolations()
	}
	rep.Failures = make([]Failure, 0)
	for _, c := range []string{CheckUnchecked, CheckNothingChecked, CheckMismatch, CheckDangling, CheckExpired, CheckConditionDropped, CheckLogUnreadable, CheckGroupMissing, CheckRegression, CheckUnverifiable, CheckWireFoldViolation, CheckWireNotEvaluated} {
		if n := counts[c]; n > 0 {
			rep.Failures = append(rep.Failures, Failure{Check: c, Count: n})
		}
	}
	rep.Pass = len(rep.Failures) == 0
	rep.ReadingsFit = rep.LinesChecked > 0 && rep.LinesUnchecked == 0 && counts[CheckMismatch] == 0 && counts[CheckExpired] == 0
	return rep
}

// auditor holds the indexes one run shares.
type auditor struct {
	in     Input
	today  string
	groups map[string][]string // group key -> live entry ids, sorted
}

func newAuditor(in Input) *auditor {
	a := &auditor{in: in, today: strings.TrimSpace(in.Today), groups: map[string][]string{}}
	ids := make([]string, 0, len(in.Entries))
	for id, e := range in.Entries {
		if e != nil && e.Live() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		g := settle.ApplicabilityGroupOf(id, in.GroupOf)
		if g == "" {
			continue
		}
		a.groups[g] = append(a.groups[g], id)
	}
	return a
}

// live returns the live entry with id, or nil.
func (a *auditor) live(id string) *entry.Entry {
	e := a.in.Entries[strings.TrimSpace(id)]
	if e == nil || !e.Live() {
		return nil
	}
	return e
}

// corrections are the entry's group corrections with their grade, as the
// selection orders them (reading first, user last).
func (a *auditor) corrections(id string) []settle.ClaimsCorrection {
	sel, _ := settle.SelectApplicabilityCorrections(a.in.Log, id, a.in.GroupOf)
	out := make([]settle.ClaimsCorrection, 0, len(sel))
	for _, c := range sel {
		out = append(out, settle.ClaimsCorrection{Event: c, Reading: !c.DirectUser})
	}
	return out
}

// reading reads one entry through the legacy-freeze path with its group
// corrections.
func (a *auditor) reading(e *entry.Entry) settle.ClaimsReading {
	ctx := a.in.Base
	ctx.ID = e.ID
	ctx.Seed = e.Seed
	ctx.Corrections = a.corrections(e.ID)
	return settle.ReadEntryClaims(e, nil, entry.ClaimBirthChannel(e), ctx)
}

// match reads an entry at one session.
func (a *auditor) match(e *entry.Entry, f settle.SessionFacts) settle.MatchResult {
	return settle.MatchClaims(a.reading(e), f)
}
