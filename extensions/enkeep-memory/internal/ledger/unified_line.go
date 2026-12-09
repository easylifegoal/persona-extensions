package ledger

import (
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// ExportOptions configures optional unified exit-line behavior for ledger
// exports. Its zero value (UnifiedLine == false) runs the legacy export path
// byte-identically.
type ExportOptions struct {
	UnifiedLine  bool
	LineOptions  exitline.Options
	ClaimsCtx    settle.ClaimsContext
	ClaimsSource *exitline.ClaimsSource
	Audit        *exitline.AuditStats
}

// FormattedRule pairs one formatted exitline.LineResult with its winning
// primary LedgerRule and merged covered evidence IDs for standalone ledger exits.
type FormattedRule struct {
	Primary    *LedgerRule
	Line       exitline.LineResult
	CoveredIDs []string
}

// ruleLane returns the classification routing lane for r so same-body merging
// occurs strictly within the same routing lane (never merging across guardrail,
// rule, principle, cognitive_pattern, or sensitive-vs-general boundaries).
func ruleLane(r *LedgerRule) string {
	if r == nil {
		return ""
	}
	kind := strings.ToLower(strings.TrimSpace(string(r.Kind)))
	if kind == "" {
		kind = string(KindRule)
	}
	if r.GuardrailExempt && r.Kind == KindGuardrail {
		return "guardrail"
	}
	if len(r.Categories) > 0 || strings.TrimSpace(r.OriginSpace) != "" {
		return kind + ":restricted"
	}
	return kind
}

// ruleIdentity returns the canonical exitline.Identity for r using the shared
// ranking: Hard > Guardrail > Normal, and Active/Hard > Proposed.
func ruleIdentity(r *LedgerRule) exitline.Identity {
	if r == nil {
		return exitline.Identity{}
	}
	id := exitline.Identity{Tier: exitline.IdentityNormal, Status: exitline.StatusOther}
	switch {
	case r.Status == StatusHard:
		id.Tier = exitline.IdentityHard
	case r.GuardrailExempt || r.Kind == KindGuardrail:
		id.Tier = exitline.IdentityGuardrail
	}
	switch r.Status {
	case StatusHard, StatusActive:
		id.Status = exitline.StatusActive
	case StatusProposed:
		id.Status = exitline.StatusProposed
	}
	return id
}

// FormatRuleLine formats one LedgerRule through the shared exitline formatter
// using the legacy applicability adapter over its backing entries in st.
func FormatRuleLine(st *store.State, r *LedgerRule, ctx settle.ClaimsContext, opts exitline.Options) exitline.LineResult {
	if r == nil {
		return exitline.LineResult{Dropped: true, DropReason: exitline.DropEmptyBody}
	}
	return exitline.FormatLine(ruleToExitItem(st, r, ctx), opts)
}

// FormatResidentLines renders resident-eligible ledger rules directly through
// exitline.FormatLines for standalone rule-ledger exits (merging same-body
// rules strictly within the same routing lane and keeping the strongest
// identity via exitline.IdentityStronger).
func (s *State) FormatResidentLines(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []FormattedRule {
	pol = pol.Normalized()
	asOf := dayPrefix(asOfDay)
	if asOf == "" {
		asOf = latestStateDay(s)
	}
	return formatFilteredUnified(s, st, asOf, opts, func(r *LedgerRule) bool {
		if r.MergedInto != "" || strings.TrimSpace(r.EffectiveText()) == "" {
			return false
		}
		if s.IsLineageTombstoned(r.ID, r.BaseEvidenceIDs(), r.Text) {
			return false
		}
		if r.Status.StandingEligible() {
			return true
		}
		if r.Status == StatusProposed && s.HotSlotEligible(r, st, asOf, pol) {
			return true
		}
		return false
	})
}

// FormatAllLines renders all unmerged non-retired ledger rules directly through
// exitline.FormatLines for standalone rule-ledger exits.
func (s *State) FormatAllLines(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []FormattedRule {
	pol = pol.Normalized()
	asOf := dayPrefix(asOfDay)
	if asOf == "" {
		asOf = latestStateDay(s)
	}
	return formatFilteredUnified(s, st, asOf, opts, func(r *LedgerRule) bool {
		return r.MergedInto == "" && r.Status != StatusRetired && strings.TrimSpace(r.EffectiveText()) != ""
	})
}

// ExportResidentWithOptions projects resident-eligible ledger rules into the
// upstream carrier slice []entry.ResidentLedgerItem consumed by memsrc.
// When opts.UnifiedLine is false it delegates to ExportResidentWithPolicy
// unchanged. When opts.UnifiedLine is true it emits raw fields (full unclipped
// Text, raw Exception, raw structured Poles, curated CompactText untouched, and
// backing CoveredIDs) without pre-formatting conditions or citation tails so
// the final exit layer formats every line exactly once.
func (s *State) ExportResidentWithOptions(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []entry.ResidentLedgerItem {
	if !opts.UnifiedLine {
		return s.ExportResidentWithPolicy(st, asOfDay, pol)
	}
	pol = pol.Normalized()
	asOf := dayPrefix(asOfDay)
	if asOf == "" {
		asOf = latestStateDay(s)
	}
	return exportRawUnifiedCarrier(s, st, asOf, pol, func(r *LedgerRule) bool {
		if r.MergedInto != "" || strings.TrimSpace(r.EffectiveText()) == "" {
			return false
		}
		if s.IsLineageTombstoned(r.ID, r.BaseEvidenceIDs(), r.Text) {
			return false
		}
		if r.Status.StandingEligible() {
			return true
		}
		if r.Status == StatusProposed && s.HotSlotEligible(r, st, asOf, pol) {
			return true
		}
		return false
	})
}

// ExportAllWithOptions projects all unmerged non-retired ledger rules into the
// upstream carrier slice []entry.ResidentLedgerItem consumed by memsrc.
// When opts.UnifiedLine is false it delegates to ExportAllWithPolicy unchanged.
// When opts.UnifiedLine is true it emits raw unformatted fields so the final
// exit layer formats every line once.
func (s *State) ExportAllWithOptions(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []entry.ResidentLedgerItem {
	if !opts.UnifiedLine {
		return s.ExportAllWithPolicy(st, asOfDay, pol)
	}
	pol = pol.Normalized()
	asOf := dayPrefix(asOfDay)
	if asOf == "" {
		asOf = latestStateDay(s)
	}
	return exportRawUnifiedCarrier(s, st, asOf, pol, func(r *LedgerRule) bool {
		return r.MergedInto == "" && r.Status != StatusRetired && strings.TrimSpace(r.EffectiveText()) != ""
	})
}

// ExportResidentWithOptions returns resident-eligible carrier items from the
// holder's current read-only snapshot under pol and opts.
func (h *Holder) ExportResidentWithOptions(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []entry.ResidentLedgerItem {
	return h.Snapshot().ExportResidentWithOptions(st, asOfDay, pol, opts)
}

// ExportAllWithOptions returns all unmerged non-retired carrier items from the
// holder's current read-only snapshot under pol and opts.
func (h *Holder) ExportAllWithOptions(st *store.State, asOfDay string, pol Policy, opts ExportOptions) []entry.ResidentLedgerItem {
	return h.Snapshot().ExportAllWithOptions(st, asOfDay, pol, opts)
}

func exportRawUnifiedCarrier(s *State, st *store.State, asOf string, pol Policy, keep func(*LedgerRule) bool) []entry.ResidentLedgerItem {
	if s == nil || len(s.Rules) == 0 {
		return nil
	}
	rules := s.Sorted(keep)
	if len(rules) == 0 {
		return nil
	}
	out := make([]entry.ResidentLedgerItem, 0, len(rules))
	for _, r := range rules {
		item := toResidentItemWith(s, st, r, asOf, pol)
		// Preserve full raw Text, raw Exception, and raw structured Poles; keep
		// CompactText strictly as the rule's own curated compact wording.
		item.Text = strings.TrimSpace(r.Text)
		if item.Text == "" {
			item.Text = strings.TrimSpace(r.EffectiveText())
		}
		item.CompactText = strings.TrimSpace(r.CompactText)
		item.Exception = strings.TrimSpace(r.Exception)
		item.Poles = rawLedgerPoles(r.Poles)
		out = append(out, item)
	}
	return out
}

func rawLedgerPoles(ps []Pole) []entry.LedgerPole {
	var out []entry.LedgerPole
	for _, p := range ps {
		w, c := strings.TrimSpace(p.When), strings.TrimSpace(p.Choice)
		if w != "" && c != "" {
			out = append(out, entry.LedgerPole{When: w, Choice: c})
		}
	}
	return out
}

func ruleToExitItem(st *store.State, r *LedgerRule, ctx settle.ClaimsContext) exitline.Item {
	return ruleToExitItemWithSource(st, r, ctx, nil)
}

func ruleToExitItemWithSource(st *store.State, r *LedgerRule, ctx settle.ClaimsContext, src *exitline.ClaimsSource) exitline.Item {
	body := strings.TrimSpace(r.Text)
	if body == "" {
		body = strings.TrimSpace(r.EffectiveText())
	}
	var poles []exitline.Pole
	for _, p := range r.Poles {
		if strings.TrimSpace(p.When) != "" && strings.TrimSpace(p.Choice) != "" {
			poles = append(poles, exitline.Pole{Context: p.When, Choice: p.Choice})
		}
	}
	item := exitline.Item{
		ID:        r.ID,
		Lane:      ruleLane(r),
		Identity:  ruleIdentity(r),
		Body:      body,
		Exception: strings.TrimSpace(r.Exception),
		Poles:     poles,
	}
	backing := ledgerBackingEntries(st, r.BaseEvidenceIDs())
	if len(backing) > 0 {
		effSrc := src.WithLookup(store.EntryLookup(st))
		res := exitline.ReadingFromEntriesResolved(effSrc, r.ID, backing, ctx)
		item.Reading = &res.Reading
		item.Corrections = res.Corrections
	} else if sc := exitline.HumanScopeLabel(r.Scope); sc != "" {
		item.Situation = sc
	}
	return item
}

func ledgerBackingEntries(st *store.State, ids []string) []*entry.Entry {
	if st == nil || len(ids) == 0 {
		return nil
	}
	lookup := store.EntryLookup(st)
	out := make([]*entry.Entry, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if e := lookup(id); e != nil && e.Live() {
			out = append(out, e)
		}
	}
	return out
}

func formatFilteredUnified(s *State, st *store.State, asOf string, opts ExportOptions, keep func(*LedgerRule) bool) []FormattedRule {
	if s == nil || len(s.Rules) == 0 {
		return nil
	}
	rules := s.Sorted(keep)
	if len(rules) == 0 {
		return nil
	}
	lineOpts := opts.LineOptions
	if lineOpts.Now == "" {
		lineOpts.Now = asOf
	}
	items := make([]exitline.Item, 0, len(rules))
	byID := make(map[string]*LedgerRule, len(rules))
	for _, r := range rules {
		byID[r.ID] = r
		items = append(items, ruleToExitItemWithSource(st, r, opts.ClaimsCtx, opts.ClaimsSource))
	}
	results, stats := exitline.FormatLines(items, lineOpts)
	if opts.Audit != nil {
		opts.Audit.Merge(stats)
	}
	out := make([]FormattedRule, 0, len(results))
	for _, res := range results {
		if res.Dropped || res.Text == "" {
			continue
		}
		primary := byID[res.ID]
		if primary == nil {
			continue
		}
		cov := primary.BaseEvidenceIDs()
		if len(res.MergedIDs) > 1 {
			covSeen := make(map[string]bool, len(cov))
			for _, id := range cov {
				covSeen[id] = true
			}
			for _, mid := range res.MergedIDs {
				if mid == primary.ID {
					continue
				}
				if mr := byID[mid]; mr != nil {
					for _, cid := range mr.BaseEvidenceIDs() {
						if cid != "" && !covSeen[cid] {
							covSeen[cid] = true
							cov = append(cov, cid)
						}
					}
				}
			}
		}
		out = append(out, FormattedRule{
			Primary:    primary,
			Line:       res,
			CoveredIDs: cov,
		})
	}
	return out
}
