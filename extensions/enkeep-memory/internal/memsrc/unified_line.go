package memsrc

import (
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/profile"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/recall"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// ExitReasonLineOverBudget aliases entry.ExitReasonLineOverBudget so callers
// and exit audits share the canonical entry.ExitReason* enum.
const ExitReasonLineOverBudget = entry.ExitReasonLineOverBudget

// mapUnifiedDropReason maps an exitline drop or settle reading hide reason
// onto the canonical entry.ExitReason* enum so exit audits and exits_cli share
// one closed vocabulary.
func mapUnifiedDropReason(reason string) string {
	switch reason {
	case exitline.DropOverBudget:
		return entry.ExitReasonLineOverBudget
	case exitline.DropEmptyBody:
		return entry.ExitReasonEmptyBody
	case string(settle.HideExpired):
		return entry.ExitReasonApplicabilityExpired
	case string(settle.HidePlaceMismatch):
		return entry.ExitReasonPlaceMismatch
	case string(settle.HidePlaceCorrected):
		return entry.ExitReasonPlaceCorrected
	case string(settle.HideActorMismatch):
		return entry.ExitReasonActorMismatch
	case string(settle.HideActorCorrected):
		return entry.ExitReasonActorCorrected
	case exitline.DropNoSend:
		return entry.ExitReasonApplicabilityNoSend
	default:
		return entry.ExitReasonApplicabilityNoSend
	}
}

// effectiveUnifiedLineOptions resolves exitline.Options from CompileOptions.
// When MaxBytes is unset (0), MaxText is used so condition clauses and
// exceptions are never clipped by legacy 240-360 byte caps.
func effectiveUnifiedLineOptions(opts CompileOptions, asOfDay string) exitline.Options {
	var out exitline.Options
	if opts.UnifiedLineOptions != nil {
		out = *opts.UnifiedLineOptions
	}
	if out.Now == "" {
		out.Now = asOfDay
	}
	if out.MaxBytes <= 0 {
		out.MaxBytes = MaxText
	}
	return out
}

func recallUnifiedLineOptions(asOfDay string, session *settle.SessionFacts) exitline.Options {
	return exitline.Options{
		Session:  session,
		Now:      asOfDay,
		MaxBytes: MaxText,
	}
}

func itemLaneKey(id, lane string) string {
	return lane + "\x1f" + id
}

func candidateBucketPriority(bucket string) int {
	switch bucket {
	case BucketHot:
		return 5
	case BucketGuardrail:
		return 4
	case BucketContract:
		return 3
	case BucketPrinciple:
		return 2
	case BucketProfile:
		return 1
	default:
		return 0
	}
}

// candidateIdentity projects a standing Candidate onto the shared
// exitline.Identity ranking (Hard > Guardrail > Normal; Active > Proposed;
// bucket priority tie-breaker).
func candidateIdentity(c Candidate) exitline.Identity {
	id := exitline.Identity{
		Tier:   exitline.IdentityNormal,
		Status: exitline.StatusActive,
		Bucket: candidateBucketPriority(c.Bucket),
	}
	switch {
	case c.Hard:
		id.Tier = exitline.IdentityHard
	case c.GuardrailExempt || c.Bucket == BucketGuardrail:
		id.Tier = exitline.IdentityGuardrail
	}
	return id
}

// ResidentTextUnified formats an L0 entry through the shared exitline formatter
// using the legacy applicability adapter (settle.ReadEntryClaims with nil stored
// claims until persisted claims are wired).
func ResidentTextUnified(e *entry.Entry, prefix string, ctx settle.ClaimsContext, opts exitline.Options) exitline.LineResult {
	if e == nil {
		return exitline.LineResult{Dropped: true, DropReason: exitline.DropEmptyBody}
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = MaxText
	}
	return exitline.FormatLine(entryToExitItem(e, "", prefix, exitline.Identity{}, ctx), opts)
}

func memsrcClaimsSource(st *store.State, src *exitline.ClaimsSource) *exitline.ClaimsSource {
	if st == nil {
		return src
	}
	out := src.WithLookup(store.EntryLookup(st))
	if out != nil && len(out.KnownProjects) == 0 && st.Exits != nil && len(st.Exits.Projects) > 0 {
		cp := *out
		cp.KnownProjects = settle.KnownProjectsFromKB(st.Exits.Projects)
		out = &cp
	}
	return out
}

func entryToExitItem(e *entry.Entry, lane, prefix string, identity exitline.Identity, ctx settle.ClaimsContext) exitline.Item {
	return entryToExitItemWithSource(nil, e, lane, prefix, identity, ctx, nil)
}

func entryToExitItemWithSource(st *store.State, e *entry.Entry, lane, prefix string, identity exitline.Identity, ctx settle.ClaimsContext, src *exitline.ClaimsSource) exitline.Item {
	line := strings.TrimSpace(recall.Head(e))
	sit := strings.TrimSpace(e.Situation)
	if p := e.Principle(); p != "" && entry.KindOf(e) == entry.KindUnderstanding && e.User == nil && e.Facet != entry.Persona {
		ex := strings.TrimSpace(e.Choice)
		if sit != "" && ex != "" {
			ex = sit + "：" + ex
			sit = ""
		}
		if ex == "" {
			ex = line
		}
		line = "原则：" + strings.TrimRight(p, "。.") + "（如 " + strings.TrimRight(ex, "。.") + "）"
	}
	exc := strings.TrimSpace(e.Exception)
	if e.User != nil || (e.Export != nil && e.Export.User != "") {
		exc = ""
	}
	effSrc := memsrcClaimsSource(st, src)
	res := exitline.ReadingFromEntriesResolved(effSrc, e.ID, []*entry.Entry{e}, ctx)
	return exitline.Item{
		ID:          e.ID,
		Lane:        lane,
		Identity:    identity,
		Prefix:      prefix,
		Body:        StripStandingTag(line),
		Situation:   sit,
		Exception:   exc,
		Reading:     &res.Reading,
		Corrections: res.Corrections,
	}
}

func backingEntriesOf(st *store.State, ids []string) []*entry.Entry {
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

func ledgerItemIdentity(r entry.ResidentLedgerItem, bucket string) exitline.Identity {
	id := exitline.Identity{
		Tier:   exitline.IdentityNormal,
		Status: exitline.StatusOther,
		Bucket: candidateBucketPriority(bucket),
	}
	status := strings.ToLower(strings.TrimSpace(r.Status))
	kind := strings.ToLower(strings.TrimSpace(r.Kind))
	switch {
	case status == entry.LedgerStatusHard:
		id.Tier = exitline.IdentityHard
	case r.GuardrailExempt || kind == entry.LedgerKindGuardrail || bucket == BucketGuardrail:
		id.Tier = exitline.IdentityGuardrail
	}
	switch status {
	case entry.LedgerStatusHard, entry.LedgerStatusActive:
		id.Status = exitline.StatusActive
	case entry.LedgerStatusProposed:
		id.Status = exitline.StatusProposed
	}
	return id
}

func ledgerItemToExitItem(st *store.State, id, lane, prefix string, r entry.ResidentLedgerItem, coveredIDs []string, ctx settle.ClaimsContext) exitline.Item {
	return ledgerItemToExitItemWithSource(st, id, lane, prefix, r, coveredIDs, ctx, nil)
}

func ledgerItemToExitItemWithSource(st *store.State, id, lane, prefix string, r entry.ResidentLedgerItem, coveredIDs []string, ctx settle.ClaimsContext, src *exitline.ClaimsSource) exitline.Item {
	body := strings.TrimSpace(r.Text)
	if body == "" {
		body = r.EffectiveText()
	}
	item := exitline.Item{
		ID:        id,
		Lane:      lane,
		Identity:  ledgerItemIdentity(r, lane),
		Prefix:    prefix,
		Body:      StripStandingTag(body),
		Exception: strings.TrimSpace(r.Exception),
		Poles:     ledgerItemPoles(r.Poles),
	}
	if backing := backingEntriesOf(st, coveredIDs); len(backing) > 0 {
		res := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, src), id, backing, ctx)
		item.Reading = &res.Reading
		item.Corrections = res.Corrections
	} else if sc := exitline.HumanScopeLabel(r.Scope); sc != "" {
		item.Situation = sc
	}
	return item
}

func ledgerItemPoles(ps []entry.LedgerPole) []exitline.Pole {
	var out []exitline.Pole
	for _, p := range ps {
		w, c := strings.TrimSpace(p.When), strings.TrimSpace(p.Choice)
		if w != "" && c != "" {
			out = append(out, exitline.Pole{Context: w, Choice: c})
		}
	}
	return out
}

func portraitClaimToExitItem(st *store.State, id, lane, prefix string, cl entry.PortraitExportClaim, evidenceIDs []string, ctx settle.ClaimsContext) exitline.Item {
	return portraitClaimToExitItemWithSource(st, id, lane, prefix, cl, evidenceIDs, ctx, nil)
}

func portraitClaimToExitItemWithSource(st *store.State, id, lane, prefix string, cl entry.PortraitExportClaim, evidenceIDs []string, ctx settle.ClaimsContext, src *exitline.ClaimsSource) exitline.Item {
	ident := exitline.Identity{
		Tier:   exitline.IdentityNormal,
		Status: exitline.StatusActive,
		Bucket: candidateBucketPriority(lane),
	}
	if cl.GuardrailExempt || lane == BucketGuardrail {
		ident.Tier = exitline.IdentityGuardrail
	}
	if strings.EqualFold(strings.TrimSpace(cl.Status), entry.PortraitStatusProposed) {
		ident.Status = exitline.StatusProposed
	}
	item := exitline.Item{
		ID:       id,
		Lane:     lane,
		Identity: ident,
		Prefix:   prefix,
		Body:     StripStandingTag(strings.TrimSpace(cl.Text)),
	}
	if backing := backingEntriesOf(st, evidenceIDs); len(backing) > 0 {
		res := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, src), id, backing, ctx)
		item.Reading = &res.Reading
		item.Corrections = res.Corrections
	}
	return item
}

func overviewExtraToExitItem(st *store.State, id, lane, prefix string, x Extra, coveredIDs []string, ctx settle.ClaimsContext) exitline.Item {
	return overviewExtraToExitItemWithSource(st, id, lane, prefix, x, coveredIDs, ctx, nil)
}

func overviewExtraToExitItemWithSource(st *store.State, id, lane, prefix string, x Extra, coveredIDs []string, ctx settle.ClaimsContext, src *exitline.ClaimsSource) exitline.Item {
	ident := exitline.Identity{
		Tier:   exitline.IdentityNormal,
		Status: exitline.StatusActive,
		Bucket: candidateBucketPriority(lane),
	}
	switch {
	case x.Hard:
		ident.Tier = exitline.IdentityHard
	case x.GuardrailExempt || lane == BucketGuardrail:
		ident.Tier = exitline.IdentityGuardrail
	}
	body := strings.TrimSpace(x.Body)
	if body == "" {
		body = strings.TrimSpace(x.Entry.Text)
	}
	sit := strings.TrimSpace(x.Situation)
	exc := strings.TrimSpace(x.Exception)
	poles := slices.Clone(x.Poles)
	if exc == "" && len(poles) == 0 && strings.TrimSpace(x.Suffix) != "" {
		exc, poles = splitLegacyOverviewSuffix(x.Suffix)
	}
	item := exitline.Item{
		ID:        id,
		Lane:      lane,
		Identity:  ident,
		Prefix:    prefix,
		Body:      StripStandingTag(body),
		Situation: sit,
		Exception: exc,
		Poles:     poles,
	}
	if backing := backingEntriesOf(st, coveredIDs); len(backing) > 0 {
		res := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, src), id, backing, ctx)
		item.Reading = &res.Reading
		item.Corrections = res.Corrections
	}
	return item
}

// splitLegacyOverviewSuffix recovers an exception or pole pair from a legacy
// overview suffix ("（例外：...）" / "（两端：...）") when raw fields are absent.
func splitLegacyOverviewSuffix(suffix string) (string, []exitline.Pole) {
	s := strings.TrimSpace(suffix)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "（例外：") && strings.HasSuffix(s, "）") {
		inner := strings.TrimSuffix(strings.TrimPrefix(s, "（例外："), "）")
		return strings.TrimSpace(inner), nil
	}
	if strings.HasPrefix(s, "（两端：") && strings.HasSuffix(s, "）") {
		inner := strings.TrimSuffix(strings.TrimPrefix(s, "（两端："), "）")
		var poles []exitline.Pole
		for _, part := range strings.Split(inner, "；") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			for _, sep := range []string{"时→", "时，", "→"} {
				if idx := strings.Index(part, sep); idx > 0 {
					ctx := strings.TrimSpace(part[:idx])
					ch := strings.TrimSpace(part[idx+len(sep):])
					if ctx != "" && ch != "" {
						poles = append(poles, exitline.Pole{Context: ctx, Choice: ch})
					}
					break
				}
			}
		}
		if len(poles) > 0 {
			return "", poles
		}
	}
	return "", nil
}

func formatOverviewRecallUnified(st *store.State, x Extra, opts exitline.Options) (string, bool) {
	return formatOverviewRecallUnifiedWithSource(st, x, opts, nil)
}

func formatOverviewRecallUnifiedWithSource(st *store.State, x Extra, opts exitline.Options, src *exitline.ClaimsSource) (string, bool) {
	if strings.TrimSpace(x.Body) == "" && strings.TrimSpace(x.Entry.Text) == "" {
		return "", false
	}
	covIDs := expandLineageIDs(st, mergeUniqueStrings(x.CoveredIDs, x.Evidence))
	it := overviewExtraToExitItemWithSource(st, x.Entry.ID, "", x.Prefix, x, covIDs, settle.ClaimsContext{}, src)
	res := exitline.FormatLine(it, opts)
	if res.Dropped || res.Text == "" {
		return "", false
	}
	return res.Text, true
}

func formatLedgerRecallUnified(st *store.State, id string, r entry.ResidentLedgerItem, opts exitline.Options) (string, bool) {
	return formatLedgerRecallUnifiedWithSource(st, id, r, opts, nil)
}

func formatLedgerRecallUnifiedWithSource(st *store.State, id string, r entry.ResidentLedgerItem, opts exitline.Options, src *exitline.ClaimsSource) (string, bool) {
	covIDs := expandLineageIDs(st, r.CoveredIDs)
	it := ledgerItemToExitItemWithSource(st, id, "", "", r, covIDs, settle.ClaimsContext{}, src)
	res := exitline.FormatLine(it, opts)
	if res.Dropped || res.Text == "" {
		return "", false
	}
	return res.Text, true
}

func formatPortraitClaimRecallUnified(st *store.State, cl entry.PortraitExportClaim, opts exitline.Options) (string, bool) {
	return formatPortraitClaimRecallUnifiedWithSource(st, cl, opts, nil)
}

func formatPortraitClaimRecallUnifiedWithSource(st *store.State, cl entry.PortraitExportClaim, opts exitline.Options, src *exitline.ClaimsSource) (string, bool) {
	evIDs := expandLineageIDs(st, cl.EvidenceIDs)
	it := portraitClaimToExitItemWithSource(st, cl.ID, "", "", cl, evIDs, settle.ClaimsContext{}, src)
	res := exitline.FormatLine(it, opts)
	if res.Dropped || res.Text == "" {
		return "", false
	}
	return res.Text, true
}

func entryOfCompactUnified(st *store.State, ci compactItem, opts exitline.Options) (Entry, bool) {
	return entryOfCompactUnifiedWithSource(st, ci, opts, nil)
}

func entryOfCompactUnifiedWithSource(st *store.State, ci compactItem, opts exitline.Options, src *exitline.ClaimsSource) (Entry, bool) {
	if ci.cx != nil {
		return ci.cx.x, true
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = MaxText
	}
	it := entryToExitItemWithSource(st, ci.e, "", "", exitline.Identity{}, settle.ClaimsContext{}, src)
	res := exitline.FormatLine(it, opts)
	if res.Dropped || res.Text == "" {
		return Entry{}, false
	}
	return entryOf(st, item{
		e:    ci.e,
		rank: int(ci.rank),
		text: res.Text,
	}), true
}

// mergeUnifiedCandidates runs all collected standing candidates through the
// shared exitline.FormatLines pass:
//   - same-body merging happens strictly within the same Bucket (Lane);
//   - primary selection uses exitline.IdentityStronger (Hard > Guardrail > Normal,
//     Active > Proposed, then bucket priority);
//   - dropped lines record distinct trace exclude reasons (ExitReasonLineOverBudget
//     for oversized lines, or the exact reading HideReason/DropNoSend for hidden
//     lines, never collapsing them into budget_full or recall_only).
func mergeUnifiedCandidates(
	cands []Candidate,
	itemsByKey map[string]exitline.Item,
	effOpts CompileOptions,
	asOfDay string,
	recordPre func(entry.ExitTraceItem),
) []Candidate {
	if len(cands) == 0 {
		return cands
	}
	uOpts := effectiveUnifiedLineOptions(effOpts, asOfDay)

	uniqueItems := make([]exitline.Item, 0, len(cands))
	seenKey := make(map[string]bool, len(cands))
	for i := range cands {
		c := cands[i]
		if c.ID == "" {
			continue
		}
		k := itemLaneKey(c.ID, c.Bucket)
		if seenKey[k] {
			continue
		}
		seenKey[k] = true
		if it, ok := itemsByKey[k]; ok {
			it.Lane = c.Bucket
			if exitline.IdentityStronger(candidateIdentity(c), it.Identity) {
				it.Identity = candidateIdentity(c)
			}
			uniqueItems = append(uniqueItems, it)
		} else {
			uniqueItems = append(uniqueItems, exitline.Item{
				ID:       c.ID,
				Lane:     c.Bucket,
				Identity: candidateIdentity(c),
				Body:     StripStandingTag(c.Text),
			})
		}
	}

	results, stats := exitline.FormatLines(uniqueItems, uOpts)
	if effOpts.UnifiedLineAudit != nil {
		effOpts.UnifiedLineAudit.Merge(stats)
	}

	emittedText := make(map[string]string, len(results))
	emittedIdentity := make(map[string]exitline.Identity, len(results))
	absorbedInto := make(map[string]string)
	droppedReason := make(map[string]string)
	for _, r := range results {
		if r.Dropped {
			for _, id := range r.MergedIDs {
				droppedReason[itemLaneKey(id, r.Lane)] = r.DropReason
			}
			if r.ID != "" {
				droppedReason[itemLaneKey(r.ID, r.Lane)] = r.DropReason
			}
			continue
		}
		pk := itemLaneKey(r.ID, r.Lane)
		emittedText[pk] = r.Text
		emittedIdentity[pk] = r.Identity
		for _, id := range r.MergedIDs {
			if id != "" && id != r.ID {
				absorbedInto[itemLaneKey(id, r.Lane)] = pk
			}
		}
	}

	primaryUpdates := make(map[string]*Candidate)
	for i := range cands {
		c := &cands[i]
		k := itemLaneKey(c.ID, c.Bucket)
		if _, ok := emittedText[k]; ok {
			if _, exists := primaryUpdates[k]; !exists {
				cp := *c
				primaryUpdates[k] = &cp
			}
		}
	}
	for i := range cands {
		c := &cands[i]
		k := itemLaneKey(c.ID, c.Bucket)
		pk, absorbed := absorbedInto[k]
		if !absorbed {
			continue
		}
		if p, ok := primaryUpdates[pk]; ok {
			p.CoveredIDs = mergeUniqueStrings(p.CoveredIDs, c.CoveredIDs)
			p.EvidenceIDs = mergeUniqueStrings(p.EvidenceIDs, c.EvidenceIDs)
			p.Subjects = mergeUniqueStrings(p.Subjects, c.Subjects)
			p.Hard = p.Hard || c.Hard
			p.UserOwned = p.UserOwned || c.UserOwned
			p.SeedConfirmed = p.SeedConfirmed || c.SeedConfirmed
			p.GuardrailExempt = p.GuardrailExempt || c.GuardrailExempt
			if c.Score > p.Score {
				p.Score = c.Score
			}
			if c.Last > p.Last {
				p.Last = c.Last
			}
		}
	}

	tracedDrop := make(map[string]bool)
	out := make([]Candidate, 0, len(cands))
	for i := range cands {
		c := cands[i]
		k := itemLaneKey(c.ID, c.Bucket)
		if reason, dropped := droppedReason[k]; dropped {
			if !tracedDrop[c.ID] {
				tracedDrop[c.ID] = true
				recordPre(entry.ExitTraceItem{
					ID:            c.ID,
					Kind:          c.TraceKind,
					Text:          tracePreview(c.Text),
					Disposition:   entry.ExitDispExcluded,
					ExcludeReason: mapUnifiedDropReason(reason),
				})
			}
			continue
		}
		if _, absorbed := absorbedInto[k]; absorbed {
			continue
		}
		text, ok := emittedText[k]
		if !ok || text == "" {
			continue
		}
		if up, exists := primaryUpdates[k]; exists {
			c.CoveredIDs = slices.Clone(up.CoveredIDs)
			c.EvidenceIDs = slices.Clone(up.EvidenceIDs)
			c.Subjects = slices.Clone(up.Subjects)
			c.Hard = up.Hard
			c.UserOwned = up.UserOwned
			c.SeedConfirmed = up.SeedConfirmed
			c.GuardrailExempt = up.GuardrailExempt
			c.Score = up.Score
			c.Last = up.Last
		}
		if ident, exists := emittedIdentity[k]; exists {
			if ident.Tier == exitline.IdentityHard {
				c.Hard = true
			} else if ident.Tier == exitline.IdentityGuardrail {
				c.GuardrailExempt = true
			}
		}
		c.Text = text
		out = append(out, c)
	}
	return out
}

func sessionCacheKey(f *settle.SessionFacts) string {
	if f == nil {
		return ""
	}
	mainFlag := "0"
	if f.MainConversation {
		mainFlag = "1"
	}
	return strings.Join([]string{
		f.Place.System,
		f.Place.Space,
		f.Place.Project,
		f.Place.Task,
		mainFlag,
		string(f.Actor),
		f.Now,
	}, "\x1f")
}

// claimsSourceCacheKey isolates memsrc caches (pagePoolCache, poolRoomView,
// standingCache) by claims_read mode and loaded correction/deployment inputs.
// Returns "" when claims_read is off or shadow so legacy cache keys are unchanged.
func claimsSourceCacheKey(src *exitline.ClaimsSource) string {
	if !src.Active() {
		return ""
	}
	if src == nil {
		return "cr=on"
	}
	var b strings.Builder
	b.WriteString("cr=on|cl=")
	if src.CorrectionsLoaded {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	if src.CorrectionsVersion != "" {
		b.WriteString("|cv=")
		b.WriteString(src.CorrectionsVersion)
	}
	b.WriteString("|cn=")
	b.WriteString(strconv.Itoa(len(src.Corrections)))
	if len(src.Corrections) > 0 {
		h := fnv.New64a()
		for _, ev := range src.Corrections {
			_, _ = h.Write([]byte(ev.ID))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.At))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Type))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Group))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Dimension))
			_, _ = h.Write([]byte{0})
			if ev.Place != nil {
				_, _ = h.Write([]byte(ev.Place.System))
				_, _ = h.Write([]byte{0})
				_, _ = h.Write([]byte(ev.Place.Space))
				_, _ = h.Write([]byte{0})
				_, _ = h.Write([]byte(ev.Place.Project))
				_, _ = h.Write([]byte{0})
				_, _ = h.Write([]byte(ev.Place.Task))
			}
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Actor))
			_, _ = h.Write([]byte{0})
			if ev.All {
				_, _ = h.Write([]byte{'1'})
			}
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Revokes))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.By))
			_, _ = h.Write([]byte{0})
		}
		b.WriteString("|ch=")
		b.WriteString(strconv.FormatUint(h.Sum64(), 16))
	}
	if len(src.KnownProjects) > 0 {
		kp := append([]string(nil), src.KnownProjects...)
		sort.Strings(kp)
		b.WriteString("|kp=")
		b.WriteString(strings.Join(kp, ","))
	}
	if len(src.MainSpaceNames) > 0 {
		b.WriteString("|ms=")
		b.WriteString(strings.Join(settle.NormalizeMainSpaceNames(src.MainSpaceNames), ","))
	}
	if len(src.TodoClosed) > 0 {
		ks := make([]string, 0, len(src.TodoClosed))
		for k := range src.TodoClosed {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		b.WriteString("|tc=")
		for i, k := range ks {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(src.TodoClosed[k])
		}
	}
	return b.String()
}

func unifiedAndClaimsCacheKey(unifiedLine bool, session *settle.SessionFacts, src *exitline.ClaimsSource) string {
	uk := unifiedLineCacheKey(unifiedLine, session)
	ck := claimsSourceCacheKey(src)
	if ck == "" {
		return uk
	}
	return uk + "|" + ck
}

// filterClaimsCandidates applies per-group claims reading visibility filtering
// to standing candidates when claims_read is "on" and UnifiedLine is false.
// When claims_read is "off" or "shadow", this function is never called.
func filterClaimsCandidates(
	st *store.State,
	cands []Candidate,
	effOpts CompileOptions,
	asOfDay string,
	recordPre func(entry.ExitTraceItem),
) []Candidate {
	if len(cands) == 0 || st == nil {
		return cands
	}
	effSrc := memsrcClaimsSource(st, effOpts.ClaimsSource)
	var sess *settle.SessionFacts
	if effOpts.UnifiedLineOptions != nil {
		sess = effOpts.UnifiedLineOptions.Session
	}
	omitPartial := !effOpts.WireApplicabilityActive
	tracedDrop := make(map[string]bool)
	out := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		var backing []*entry.Entry
		if e := st.Entries[c.ID]; e != nil && e.Live() {
			backing = []*entry.Entry{e}
		} else if len(c.ReadingIDs) > 0 {
			backing = backingEntriesOf(st, c.ReadingIDs)
		} else if ids := mergeUniqueStrings(c.CoveredIDs, c.EvidenceIDs); len(ids) > 0 {
			backing = backingEntriesOf(st, ids)
		}
		if len(backing) == 0 {
			out = append(out, c)
			continue
		}
		res := exitline.ReadingFromEntriesResolved(effSrc, c.ID, backing, effOpts.UnifiedLineContext)
		dropReason := claimsDropReason(res, asOfDay, sess, omitPartial, effOpts.UnifiedLineAudit, c.ID)
		if dropReason != "" {
			if !tracedDrop[c.ID] {
				tracedDrop[c.ID] = true
				recordPre(entry.ExitTraceItem{
					ID:            c.ID,
					Kind:          c.TraceKind,
					Text:          tracePreview(c.Text),
					Disposition:   entry.ExitDispExcluded,
					ExcludeReason: dropReason,
				})
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

func claimsDropReason(res exitline.ResolvedReading, asOfDay string, sess *settle.SessionFacts, omitPartialUserExcl bool, audit *exitline.AuditStats, id string) string {
	if sess != nil {
		m := settle.MatchClaims(res.Reading, *sess)
		if !m.Shown {
			return mapUnifiedDropReason(string(m.Reason))
		}
		return ""
	}
	if expired, notYet := settle.ClaimsAllExpired(res.Reading, res.Corrections, asOfDay); expired || notYet {
		return entry.ExitReasonApplicabilityExpired
	}
	w := settle.FoldForWire(res.Reading, res.Corrections, asOfDay, false)
	if audit != nil {
		if w.NoSendReason == settle.FoldNoSendUserExclusionsOver32 {
			audit.UserExclusionsOver32++
			if id != "" {
				audit.UserExclusionsOver32IDs = append(audit.UserExclusionsOver32IDs, id)
			}
		}
		if len(w.Inexact) > 0 {
			if audit.FoldInexactByReason == nil {
				audit.FoldInexactByReason = map[string]int{}
			}
			for _, reason := range w.Inexact {
				audit.FoldInexactByReason[reason]++
			}
		}
	}
	if w.NoSend {
		return entry.ExitReasonApplicabilityNoSend
	}
	if omitPartialUserExcl {
		if hasPartial, reason := settle.ReadingHasUserPartialExclusion(res.Reading, res.Corrections, asOfDay); hasPartial {
			if audit != nil {
				if audit.UserPartialExclusionByReason == nil {
					audit.UserPartialExclusionByReason = map[string]int{}
				}
				audit.UserPartialExclusionByReason[reason]++
				if id != "" && !slices.Contains(audit.UserPartialExclusionIDs, id) {
					audit.UserPartialExclusionIDs = append(audit.UserPartialExclusionIDs, id)
				}
			}
			return entry.ExitReasonApplicabilityNoSend
		}
	}
	return ""
}

func claimsRecallAllowEntry(st *store.State, e *entry.Entry, asOfDay string, sess *settle.SessionFacts, src *exitline.ClaimsSource) bool {
	if e == nil || !src.Active() {
		return true
	}
	res := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, src), e.ID, []*entry.Entry{e}, settle.ClaimsContext{})
	return claimsDropReason(res, asOfDay, sess, true, nil, e.ID) == ""
}

func claimsRecallAllowBacking(st *store.State, id string, ids []string, asOfDay string, sess *settle.SessionFacts, src *exitline.ClaimsSource) bool {
	if st == nil || !src.Active() {
		return true
	}
	backing := backingEntriesOf(st, ids)
	if len(backing) == 0 {
		return true
	}
	res := exitline.ReadingFromEntriesResolved(memsrcClaimsSource(st, src), id, backing, settle.ClaimsContext{})
	return claimsDropReason(res, asOfDay, sess, true, nil, id) == ""
}

// AuditWireUnavailableDrops reports count- and ID-only telemetry (never raw
// entry text) for all memory.entries candidates (curated entries, overview
// extras, ledger rules, and portrait claims) that would be omitted under
// claims_read=on when wire applicability triples cannot be delivered to the
// Hub (including user-grade partial exclusions in where, who, or when).
func AuditWireUnavailableDrops(st *store.State, extras []Extra, asOfDay string, src *exitline.ClaimsSource) (total int, byReason map[string]int, ids []string) {
	if st == nil || src == nil || !src.Active() {
		return 0, nil, nil
	}
	effSrc := memsrcClaimsSource(st, src)
	byReason = map[string]int{}
	seen := map[string]bool{}
	record := func(reason, id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		byReason[reason]++
		ids = append(ids, id)
		total++
	}
	check := func(id string, backing []*entry.Entry) {
		if len(backing) == 0 || seen[strings.TrimSpace(id)] {
			return
		}
		res := exitline.ReadingFromEntriesResolved(effSrc, id, backing, settle.ClaimsContext{})
		if exp, notYet := settle.ClaimsAllExpired(res.Reading, res.Corrections, asOfDay); exp || notYet {
			record(string(settle.HideExpired), id)
			return
		}
		w := settle.FoldForWire(res.Reading, res.Corrections, asOfDay, false)
		if w.NoSend {
			reason := w.NoSendReason
			if reason == "" {
				reason = settle.FoldNoSendExcludedEverywhere
			}
			record(reason, id)
			return
		}
		if hasPartial, reason := settle.ReadingHasUserPartialExclusion(res.Reading, res.Corrections, asOfDay); hasPartial {
			record(reason, id)
		}
	}
	entryIDs := make([]string, 0, len(st.Entries))
	for id := range st.Entries {
		entryIDs = append(entryIDs, id)
	}
	sort.Strings(entryIDs)
	for _, id := range entryIDs {
		e := st.Entries[id]
		if e == nil || !Pageable(st, e) || !idRe.MatchString(e.ID) {
			continue
		}
		if strings.TrimSpace(recall.Line(e)) == "" {
			continue
		}
		check(e.ID, []*entry.Entry{e})
	}
	views := collectV05Views(extras)
	for _, x := range extras {
		if strings.TrimSpace(x.Entry.ID) == "" {
			continue
		}
		check(x.Entry.ID, backingEntriesOf(st, mergeUniqueStrings(x.CoveredIDs, x.Evidence)))
	}
	for _, r := range views.ledger {
		if id := strings.TrimSpace(r.ID); id != "" {
			check(id, backingEntriesOf(st, r.CoveredIDs))
		}
	}
	for _, pv := range views.portrait {
		if pv == nil {
			continue
		}
		for _, cl := range pv.Claims {
			if id := strings.TrimSpace(cl.ID); id != "" {
				check(id, backingEntriesOf(st, cl.EvidenceIDs))
			}
		}
	}
	sort.Strings(ids)
	if len(byReason) == 0 {
		byReason = nil
	}
	return total, byReason, ids
}

// AuditSynthesisDrops evaluates profile summaries and portrait views through
// the exact same claims_read=on synthesis filter used by HubPageWith, returning
// pure count- and ID-only telemetry for offline exit-audit reporting.
func AuditSynthesisDrops(st *store.State, sum *profile.Summary, extras []Extra, asOfDay string, src *exitline.ClaimsSource) exitline.SynthesisFilterAudit {
	var audit exitline.SynthesisFilterAudit
	if st == nil || src == nil || !src.Active() {
		return audit
	}
	tombstones := collectRejectedLineages(extras)
	_ = profileItems(st, sum, extras, tombstones, asOfDay, src, &audit)
	views := collectV05Views(extras)
	_ = portraitPoolItemsWithAudit(st, views.portrait, nil, nil, false, exitline.Options{}, asOfDay, nil, src, false, &audit)
	return audit
}
