package exitline

import (
	"slices"
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// SynthesisReasonUntraceable is recorded when a synthesized text item under
// claims_read=on has neither recorded source entry IDs nor a verifiable
// generation input set (and is not explicitly user-authored), so it is omitted
// rather than risking an exclusion bypass.
const SynthesisReasonUntraceable = "synthesis_source_untraceable"

// SynthesisFilterAudit collects pure count- and ID-only telemetry (never raw
// entry text) for synthesized outputs omitted under claims_read=on across
// self-card slots, profile/portrait summaries, and person portrait cards.
type SynthesisFilterAudit struct {
	Total       int            `json:"total,omitempty"`
	ByReason    map[string]int `json:"by_reason,omitempty"`
	ExcludedIDs []string       `json:"excluded_ids,omitempty"`
	reasonByID  map[string]string
}

// Record notes one omitted synthesized item by machine-readable reason and ID.
func (a *SynthesisFilterAudit) Record(reason, id string) {
	if a == nil {
		return
	}
	id = strings.TrimSpace(id)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "excluded"
	}
	if id != "" {
		if a.reasonByID == nil {
			a.reasonByID = make(map[string]string)
		}
		if _, dup := a.reasonByID[id]; dup {
			return
		}
		a.reasonByID[id] = reason
		a.ExcludedIDs = append(a.ExcludedIDs, id)
		sort.Strings(a.ExcludedIDs)
	}
	if a.ByReason == nil {
		a.ByReason = make(map[string]int)
	}
	a.Total++
	a.ByReason[reason]++
}

// ReasonFor returns the recorded reason for id, if any.
func (a *SynthesisFilterAudit) ReasonFor(id string) string {
	if a == nil {
		return ""
	}
	return a.reasonByID[strings.TrimSpace(id)]
}

// Merge absorbs counts and deduplicated IDs from other into a without
// double-counting IDs already recorded on a.
func (a *SynthesisFilterAudit) Merge(other *SynthesisFilterAudit) {
	if a == nil || other == nil || other.Total == 0 {
		return
	}
	if len(other.reasonByID) > 0 {
		for _, id := range other.ExcludedIDs {
			if r := other.reasonByID[id]; r != "" {
				a.Record(r, id)
			}
		}
		// Account for any anonymous (empty-ID) entries recorded directly.
		withID := len(other.reasonByID)
		if other.Total > withID {
			if a.ByReason == nil {
				a.ByReason = make(map[string]int, len(other.ByReason))
			}
			idCounts := make(map[string]int)
			for _, r := range other.reasonByID {
				idCounts[r]++
			}
			for reason, n := range other.ByReason {
				if rem := n - idCounts[reason]; rem > 0 {
					a.ByReason[reason] += rem
					a.Total += rem
				}
			}
		}
		return
	}
	if a.reasonByID == nil {
		a.reasonByID = make(map[string]string, len(a.ExcludedIDs)+len(other.ExcludedIDs))
		for _, id := range a.ExcludedIDs {
			a.reasonByID[id] = "excluded"
		}
	}
	if a.ByReason == nil {
		a.ByReason = make(map[string]int, len(other.ByReason))
	}
	for reason, n := range other.ByReason {
		if n > 0 {
			a.ByReason[reason] += n
			a.Total += n
		}
	}
	for _, id := range other.ExcludedIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := a.reasonByID[id]; dup {
			continue
		}
		a.reasonByID[id] = "excluded"
		a.ExcludedIDs = append(a.ExcludedIDs, id)
	}
	sort.Strings(a.ExcludedIDs)
}

// SynthesisSourceSpec describes one synthesized output item for the unified
// claims_read=on synthesis filter:
//   - SourceIDs are the item's explicitly recorded backing entry IDs;
//   - FallbackInputIDs is the full generation input set checked conservatively
//     when SourceIDs is empty;
//   - UserAuthored marks text written or edited directly by the user (not
//     synthesized), which emits normally unless the item itself is excluded;
//   - ExpandCompositeID optionally expands a composite ID (such as an overview
//     pattern ID) into its backing curated entry IDs.
type SynthesisSourceSpec struct {
	ItemID            string
	SourceIDs         []string
	FallbackInputIDs  []string
	UserAuthored      bool
	ExpandCompositeID func(string) []string
}

// EntryAllowedInSynthesis is the single shared predicate deciding whether a
// live curated entry may contribute to any synthesized surface (self-card
// slots, profile/portrait summaries, or person cards) under claims_read=on.
// Entries that are expired / not yet started, NoSend, or carry any user-grade
// partial exclusion (where/who/when) or pure-seed limited place scope return
// (false, reason); reading-grade-only restrictions return (true, "").
func EntryAllowedInSynthesis(src *ClaimsSource, e *entry.Entry, base settle.ClaimsContext, asOfDay string) (bool, string) {
	if e == nil || src == nil || !src.Active() {
		return true, ""
	}
	rr := ReadingFromEntriesResolved(src, e.ID, []*entry.Entry{e}, base)
	if exp, notYet := settle.ClaimsAllExpired(rr.Reading, rr.Corrections, asOfDay); exp || notYet {
		return false, string(settle.HideExpired)
	}
	w := settle.FoldForWire(rr.Reading, rr.Corrections, asOfDay, true)
	if w.NoSend {
		reason := strings.TrimSpace(w.NoSendReason)
		if reason == "" {
			reason = settle.FoldNoSendExcludedEverywhere
		}
		return false, reason
	}
	if hasPartial, reason := settle.ReadingHasUserPartialExclusion(rr.Reading, rr.Corrections, asOfDay); hasPartial {
		return false, reason
	}
	return true, ""
}

// CheckSynthesisSources enforces the unified synthesis traceability rule under
// claims_read=on across self-card slots, profile/portrait summaries, and person
// cards:
//   - under claims_read=off or shadow (src == nil || !src.Active()), always passes;
//   - explicitly user-authored items pass without requiring backing synthesis IDs;
//   - otherwise, expands SourceIDs (or falls back to FallbackInputIDs when
//     SourceIDs is empty); if no verifiable live backing entries exist, omits
//     under SynthesisReasonUntraceable; if any backing entry fails
//     EntryAllowedInSynthesis, omits under that entry's machine-readable reason.
func CheckSynthesisSources(
	src *ClaimsSource,
	base settle.ClaimsContext,
	asOfDay string,
	spec SynthesisSourceSpec,
	audit *SynthesisFilterAudit,
) (bool, string) {
	if src == nil || !src.Active() {
		return true, ""
	}
	if spec.UserAuthored {
		return true, ""
	}
	expand := func(raw []string) []string {
		var out []string
		add := func(id string) {
			id = strings.TrimSpace(id)
			if id != "" && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		for _, id := range raw {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if spec.ExpandCompositeID != nil {
				if expanded := spec.ExpandCompositeID(id); len(expanded) > 0 {
					for _, eid := range expanded {
						add(eid)
					}
					continue
				}
			}
			add(id)
		}
		return out
	}
	ids := expand(spec.SourceIDs)
	if len(ids) == 0 {
		ids = expand(spec.FallbackInputIDs)
	}
	if len(ids) == 0 {
		audit.Record(SynthesisReasonUntraceable, spec.ItemID)
		return false, SynthesisReasonUntraceable
	}
	if src.Lookup == nil {
		audit.Record(SynthesisReasonUntraceable, spec.ItemID)
		return false, SynthesisReasonUntraceable
	}
	resolved := 0
	for _, id := range ids {
		e := src.Lookup(id)
		if e == nil || !e.Live() {
			continue
		}
		resolved++
		if ok, reason := EntryAllowedInSynthesis(src, e, base, asOfDay); !ok {
			audit.Record(reason, spec.ItemID)
			return false, reason
		}
	}
	if resolved == 0 {
		audit.Record(SynthesisReasonUntraceable, spec.ItemID)
		return false, SynthesisReasonUntraceable
	}
	return true, ""
}

// FormatWireDeadlinesClause renders per-place wire deadlines (produced by
// settle.FoldForWire when occasions carry different windows) as a compact
// parenthetical condition clause reusing exitline's canonical deadline wording.
// Returns "" when dls yields no renderable place deadlines.
func FormatWireDeadlinesClause(dls []settle.WireDeadline, lang string) string {
	l := normalizeLang(lang)
	parts := formatWireDeadlines(dls, l)
	if len(parts) == 0 {
		return ""
	}
	if l == "en" {
		return " (Applies: " + strings.Join(parts, "; ") + ")"
	}
	return "（适用：" + strings.Join(parts, "；") + "）"
}
