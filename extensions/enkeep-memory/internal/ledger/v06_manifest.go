package ledger

import (
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// S6BackflowCandidate is one anonymous Option B-S6 backflow candidate (an S6 assistant_note entry on a behavioral
// facet that passed all three hard conditions) listed in the migrate-v06 shadow promotion manifest (E-2).
type S6BackflowCandidate struct {
	EntryID             string            `json:"entry_id"`
	Facet               string            `json:"facet"`
	MemoryClassV06      entry.MemoryClass `json:"memory_class_v06,omitempty"`
	FromS6              bool              `json:"from_s6"`
	NonS6UserQuoteCount int               `json:"non_s6_user_quote_count"`
	UserVerdictRight    bool              `json:"user_verdict_right,omitempty"`
	LedgerRef           string            `json:"ledger_ref,omitempty"`
	Stable              bool              `json:"stable"`
	Global              bool              `json:"global"`
	ReportingScript     bool              `json:"reporting_script"` // always false for a listed candidate
}

// NonS6UserQuoteCount counts the non-S6 direct user quotes backing e (1-hop abstract->members penetration).
func NonS6UserQuoteCount(st *store.State, e *entry.Entry) int {
	n := 0
	for _, item := range expandEntryForHydration(st, e) {
		for _, ev := range item.Evidence {
			if entry.IsNonS6UserQuoteEvidence(ev) {
				n++
			}
		}
	}
	if e.Grain == entry.Abstract && len(e.Evidence) == 0 &&
		e.MemberSummary != nil && e.MemberSummary.Ledger != nil && e.MemberSummary.Ledger.Hydrate != nil {
		n += e.MemberSummary.Ledger.Hydrate.NonS6Quotes
	}
	return n
}

func lastUserVerdictRight(e *entry.Entry) bool {
	for i := len(e.Verdicts) - 1; i >= 0; i-- {
		if e.Verdicts[i].By == "user" {
			return e.Verdicts[i].Mark == "right"
		}
	}
	return false
}

// Intentional raw-field heuristic for S6 backflow manifest classification, not applicability admission.
func entryIsGlobal(e *entry.Entry) bool {
	if len(e.Scopes) == 0 {
		return true
	}
	for _, sc := range e.Scopes {
		if sc.Kind == entry.ScopeGlobal {
			return true
		}
	}
	return false
}

// S6BackflowManifest lists every Option B-S6 candidate under pol, sorted by entry ID.
func S6BackflowManifest(st *store.State, pol Policy) []S6BackflowCandidate {
	var out []S6BackflowCandidate
	for _, e := range CorroboratedS6CandidatesWithPolicy(st, pol) {
		out = append(out, S6BackflowCandidate{
			EntryID:             e.ID,
			Facet:               string(e.Facet),
			MemoryClassV06:      entry.ClassifyMemoryClassV06(e),
			FromS6:              true,
			NonS6UserQuoteCount: NonS6UserQuoteCount(st, e),
			UserVerdictRight:    lastUserVerdictRight(e),
			LedgerRef:           strings.TrimSpace(e.LedgerRef),
			Stable:              e.Status == entry.Stable,
			Global:              entryIsGlobal(e),
			ReportingScript:     entry.IsAssistantReportingScript(e),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EntryID < out[j].EntryID })
	return out
}

// RuleEvidenceDayCount returns how many distinct evidence days back r (legacy, hydrated and live backing entries).
// A promotion candidate with at most one day is a single-day promotion, which the 11-07 gates must never produce.
func RuleEvidenceDayCount(r *LedgerRule, st *store.State) int {
	return len(CollectRuleProvenance(r, st).Days)
}

// SchemeABlockReason returns the reason r fails Scheme A ("" when it passes).
func (s *State) SchemeABlockReason(r *LedgerRule, st *store.State, asOfDay string) string {
	ok, _, why := s.MeetsSchemeA(r, st, asOfDay)
	if ok {
		return ""
	}
	return why
}

// StepDownHard returns a violation_promoted [硬·再犯升格] rule to StatusActive (the ledger page's one-tap step-down).
// User- or seed-confirmed [硬] rules are not touched: they step down through the regular demote action.
func (s *State) StepDownHard(id, at string) bool {
	r := s.Resolve(id)
	if r == nil || r.Status != StatusHard || r.HardReason != HardViolationPromoted {
		return false
	}
	r.Status = StatusActive
	r.HardReason = ""
	if at != "" {
		s.UpdatedAt = at
	}
	return true
}

// ShadowPending counts what shadow mode currently holds back: Scheme A standing candidates, [硬] escalation
// candidates and Band 0 hot-slot candidates. It evaluates a clone, so s is never mutated.
func (s *State) ShadowPending(st *store.State, asOfDay string) (standing, hard, hot int) {
	if s == nil {
		return 0, 0, 0
	}
	pol := DefaultPolicy()
	pol.StandingAutoPromoteMode = StandingAutoPromoteShadow
	m := s.Clone().EvaluateAutoPromotions(st, asOfDay, pol)
	return len(m.StandingCandidates), len(m.HardCandidates), len(m.HotSlotCandidates)
}
