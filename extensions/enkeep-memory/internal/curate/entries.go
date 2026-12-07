package curate

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/verify"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/voice"
)

// The entry API every package writes through (internal/entry/CONTRACT.md). Every change is recorded as a v2 delta
// event in events.jsonl (minimal Patch JSON, zero base64), so replaying the log over an empty state gives the same
// entries (ReplayEntries / ReplayEventsFrom, supporting both legacy v1 and v2 events). All in-place mutations guard
// published Copy-on-Write snapshots through mutateEntry.

func (c *Curator) mutateEntry(id string) *entry.Entry {
	if c == nil || c.St == nil {
		return nil
	}
	return c.St.MutateEntry(id)
}

func (c *Curator) mutateEntryPtr(e *entry.Entry) *entry.Entry {
	if e == nil {
		return nil
	}
	if cp := c.mutateEntry(e.ID); cp != nil {
		return cp
	}
	return e
}

func (c *Curator) putNewEntry(e *entry.Entry) {
	if c == nil || c.St == nil {
		return
	}
	c.St.PutNewEntry(e)
}

func deleteFuncNil[S ~[]E, E any](s S, del func(E) bool) S {
	out := slices.DeleteFunc(s, del)
	if len(out) == 0 {
		return nil
	}
	return out
}

func leverageEqual(a, b *entry.Leverage) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// EntryID is the content address of an entry: facet initial, then a hash of facet, grain, normalised text and person.
func EntryID(f entry.Facet, g entry.Grain, text, person string) string {
	initial := "x"
	if len(f) > 0 {
		initial = string(f[0])
		if f == entry.Persona {
			initial = "u" // p is people
		}
	}
	return initial + "-" + hash(string(f), string(g), norm.Q(text), person)[:10]
}

// tombKey is the key a tombstone keeps: the normalised person and text.
func tombKey(person, text string) string { return norm.Q(person + text) }

// tombstoned says whether the user deleted the same content before.
func tombstoned(s *store.State, f entry.Facet, text, person string) bool {
	key := tombKey(person, text)
	return slices.ContainsFunc(s.Tombstones, func(t entry.Tombstone) bool { return t.Facet == f && t.Key == key })
}

// maxEvidence bounds the evidence an entry keeps: one line per unit and day beyond it is dropped oldest first, so the
// counts (which rest on distinct units and days) stay right for a long time.
const maxEvidence = 60

// Observe keeps one entry seen in a unit (or self-reported): a new entry, or one more sighting of the same one.
// It returns the id, or "" when the user deleted the same content before. Call it with the store's lock held.
// overlapTwin is a live action of the same facet (and person) citing one of the same lines of the same unit and day
// with nearly the same text: what two overlapping parts of one long unit both saw (dailyOverlapTokens).
func overlapTwin(s *store.State, e *entry.Entry) *entry.Entry {
	if e.Grain != entry.Action || len(e.Evidence) == 0 {
		return nil
	}
	type at struct {
		ref, day string
		n        int
	}
	lines := map[at]bool{}
	quotes := map[string]bool{}
	for _, x := range e.Evidence {
		if x.N > 0 {
			lines[at{x.Ref, x.Day, x.N}] = true
		}
		if k := quoteEventKey(x.Day, x.Ref, s.QuoteOf(x)); k != "" {
			quotes[k] = true
		}
	}
	if len(lines) == 0 && len(quotes) == 0 {
		return nil
	}
	for _, id := range sortedKeys(s.Entries) {
		o := s.Entries[id]
		if o.Grain != entry.Action || o.Facet != e.Facet || o.Person != e.Person || o.Deleted || !o.Live() {
			continue
		}
		sameLine := slices.ContainsFunc(o.Evidence, func(x entry.Evidence) bool { return lines[at{x.Ref, x.Day, x.N}] })
		sameQuote := len(quotes) > 0 && slices.ContainsFunc(o.Evidence, func(x entry.Evidence) bool {
			return quotes[quoteEventKey(x.Day, x.Ref, s.QuoteOf(x))]
		})
		if !sameLine && !sameQuote {
			continue
		}
		if norm.Jaccard(o.Text, e.Text) >= overlapSame || (sameQuote && norm.Q(o.Choice) != "" && norm.Q(o.Choice) == norm.Q(e.Choice)) {
			return o
		}
	}
	return nil
}

// unifySinglePrimaryDomain enforces that one (day, ref, norm.Q(quote)) event belongs to a single primary domain
// across live entries in s so one sentence is never split into work+life twins.
func unifySinglePrimaryDomain(s *store.State, e *entry.Entry) {
	if s == nil || e == nil || len(e.Evidence) == 0 || (e.Domain != entry.Work && e.Domain != entry.Life) {
		return
	}
	byUnit := map[string]map[string]bool{}
	for _, ev := range e.Evidence {
		k := quoteEventKey(ev.Day, ev.Ref, s.QuoteOf(ev))
		if k == "" {
			continue
		}
		d := strings.TrimSpace(ev.Day)
		if len(d) >= 10 {
			d = d[:10]
		}
		uk := d + "\x00" + strings.TrimSpace(ev.Ref)
		if byUnit[uk] == nil {
			byUnit[uk] = map[string]bool{}
		}
		byUnit[uk][k] = true
	}
	if len(byUnit) == 0 {
		return
	}
	for uk, keys := range byUnit {
		day, ref, ok := strings.Cut(uk, "\x00")
		if !ok {
			continue
		}
		existing := existingPrimaryDomainsForUnit(s, day, ref)
		for k := range keys {
			if pd := existing[k]; pd == entry.Work || pd == entry.Life {
				e.Domain = pd
				return
			}
		}
	}
}

// overlapSame: the bigram likeness above which two observations on the same line are one.
const overlapSame = 0.6

// blockedUntrustedAgentAuthority enforces the v0.5 §1.2–1.3 storage-entry gate using entry.IsUntrustedAgentOnly:
//   - SessionDirectHuman S3 entries with AuthDirectSelfStatement/AuthDirectSelfCorrection are allowed into
//     Persona/Workflow/Judgement/People;
//   - SessionDispatchedTask, SessionMetaDev, and SessionScheduled are 100% blocked from Persona/Workflow/People/Judgement;
//   - SessionCodingAgent and legacy S3/S4-only entries without v0.5 authority are blocked from Persona/Workflow/People
//     and allowed into Judgement only with direct WhoSelf correction evidence.
func blockedUntrustedAgentAuthority(s *store.State, e *entry.Entry) bool {
	if e == nil || len(e.Evidence) == 0 || entry.IsTrueUserOwned(e) {
		return false
	}
	if e.Facet != entry.Persona && e.Facet != entry.Workflow && e.Facet != entry.Judgement && e.Facet != entry.People {
		return false
	}
	if allBlockedAgentSessions(e) {
		return true
	}
	if !entry.IsUntrustedAgentOnly(e) {
		return false
	}
	if e.Facet == entry.Persona || e.Facet == entry.Workflow || e.Facet == entry.People {
		return true
	}
	// Judgement from coding_agent / legacy S3/S4 requires explicit direct WhoSelf correction evidence.
	for _, ev := range e.Evidence {
		if ev.SessionClass == entry.SessionDispatchedTask || ev.SessionClass == entry.SessionMetaDev || ev.SessionClass == entry.SessionScheduled || ev.Authority == entry.AuthAutomatedDispatch {
			continue
		}
		if ev.Who == entry.WhoSelf && (ev.Role == "" || ev.Role == voice.RoleUser) {
			if ev.Authority == entry.AuthDirectSelfCorrection || strings.EqualFold(e.Type, "correction") || strings.TrimSpace(e.Rejected) != "" || fastCue.MatchString(s.QuoteOf(ev)) {
				return false
			}
		}
	}
	return true
}

func allBlockedAgentSessions(e *entry.Entry) bool {
	if e == nil || len(e.Evidence) == 0 {
		return false
	}
	for _, ev := range e.Evidence {
		if ev.Authority == entry.AuthUserConfirmedSeed {
			return false
		}
		switch ev.SessionClass {
		case entry.SessionDispatchedTask, entry.SessionMetaDev, entry.SessionScheduled:
		default:
			return false
		}
	}
	return true
}

func (c *Curator) Observe(e *entry.Entry, run string) string {
	return c.observePrimaryLocked(e, run, true)
}

func (c *Curator) observePrimaryLocked(e *entry.Entry, run string, checkLiveDelta bool) string {
	s := c.St.S
	if tombstoned(s, e.Facet, e.Text, e.Person) {
		return ""
	}
	if blockedUntrustedAgentAuthority(s, e) {
		return ""
	}
	// Pre-ingest redaction guard: never persist an unredacted credential inside an inline quote (v0.7 D15).
	for i := range e.Evidence {
		if e.Evidence[i].Quote != "" && verify.Secret(e.Evidence[i].Quote) {
			e.Evidence[i].Quote = verify.Redact(e.Evidence[i].Quote)
		}
	}
	unifySinglePrimaryDomain(s, e)
	if e.Grain == "" {
		e.Grain = entry.Action
	}
	if e.Origin == "" {
		e.Origin = entry.Behavior
	}
	if entry.IsGuardrailExempt(e) {
		e.GuardrailExempt = true
		e.Flags = appendFlag(e.Flags, entry.FlagGuardrailExempt)
		e.SanitizeGuardrailCategories()
	}
	if e.MemoryClassV06 == "" && entry.IsWorkMethodFacet(e.Facet) {
		mc := entry.ClassifyMemoryClassV06(e)
		if mc == entry.ClassEnvProcedure || mc == entry.ClassWorkflowPolicy || mc == entry.ClassEphemeral {
			entry.ApplyMemoryClassV06(e, mc)
		}
	} else if e.MemoryClass == "" && entry.ClassifyOpsRunbook(e) {
		entry.ApplyMemoryClassV06(e, entry.ClassEnvProcedure)
	}
	if e.Clock == "" {
		e.Clock = entry.ClockOf(e)
	}
	id := EntryID(e.Facet, e.Grain, e.Text, e.Person)
	// v0.7 D8: check un-drained LiveDelta tombstones BEFORE creating or incrementing an entry so
	// concurrent mark_wrong events arriving while Daily/Weekly runs never get resurrected.
	if checkLiveDelta && c.isTombstonedByLiveDelta(e, id) {
		return ""
	}
	mode := c.applicabilityMergeMode()
	if mode == ApplicabilityMergeShadow || mode == ApplicabilityMergeOn {
		if bf := birthAppliesFlags(e); len(bf) > 0 {
			applyInheritedAppliesFlags(e, bf...)
		}
	}
	now := c.stamp()
	day := ""
	if len(e.Evidence) > 0 {
		day = e.Evidence[0].Day
	}
	if mode == ApplicabilityMergeOn {
		return c.observeOnModeLocked(s, e, id, day, run, now, checkLiveDelta)
	}
	old := s.Entries[id]
	if old == nil && c.St.HasColdTier() && !c.St.ColdLoaded() {
		if coldOld, ok, err := c.St.LookupColdOnly(id); err == nil && ok && coldOld != nil {
			if coldOld.Deleted || !coldOld.Live() {
				return ""
			}
			if checkLiveDelta && c.isTombstonedByLiveDelta(coldOld, id) {
				return ""
			}
			store.InternEntry(coldOld)
			c.putNewEntry(coldOld)
			old = coldOld
		}
	}
	if old != nil {
		if old.Deleted || !old.Live() {
			return ""
		}
		if checkLiveDelta && c.isTombstonedByLiveDelta(old, id) {
			return ""
		}
		old = c.mutateEntry(id)
		patch := c.mergeSightingDeltaForMode(old, e, day, true)
		old.Updated = now
		c.commitPatchAt(entry.EvObserve, old, "", "again", run, now, patch)
		return id
	}
	if old := overlapTwin(s, e); old != nil {
		if checkLiveDelta && c.isTombstonedByLiveDelta(old, old.ID) {
			return ""
		}
		// The same observation from the next part of a long unit (daily/16 parts overlap): one more sighting of it.
		old = c.mutateEntry(old.ID)
		patch := c.mergeSightingDeltaForMode(old, e, day, false)
		old.Updated = now
		c.commitPatchAt(entry.EvObserve, old, "", "again (overlapping part)", run, now, patch)
		return old.ID
	}
	e.ID = id
	if e.Status == "" {
		e.Status = entry.Candidate
		// Only T0 user-sovereign origins (SelfReport / FromOnboarding) start Stable; S6 assistant_note starts Candidate.
		if e.Origin == entry.SelfReport || e.Origin == entry.FromOnboarding {
			e.Status = entry.Stable
		}
	}
	if e.First == "" {
		e.First, e.Last = day, day
	}
	if e.Count == 0 {
		e.Count = 1
	}
	if e.Facet == entry.World && e.Predicate != "" && e.ValidFrom == "" {
		e.ValidFrom = e.First // a relation holds from when it was first seen until newer evidence says otherwise
	}
	e.Scopes, e.ScopeDefaulted = accumulateScopesForMode(c.applicabilityMergeMode(), ScopeParty{}, scopePartyOf(e))
	entry.AccumulateObservedProvenance(e, e.Evidence)
	recountOwn(e)
	e.Updated = now
	c.putNewEntry(e)
	c.commitFullAt(entry.EvObserve, e, "", "", run, now)
	return id
}

func (c *Curator) lookupEntryMaybeCold(id string) (*entry.Entry, bool) {
	if e := c.St.S.Entries[id]; e != nil {
		return e, false
	}
	if c.St.HasColdTier() && !c.St.ColdLoaded() {
		if cold, ok, err := c.St.LookupColdOnly(id); err == nil && ok && cold != nil {
			return cold, true
		}
	}
	return nil, false
}

// observeOnModeLocked places an observed sighting under applicability_merge=on:
// scans existing same-text candidates in fixed order (base, -ap1, -ap2, ...),
// merges into the first live candidate approved by DecideApplicabilityMerge, or
// allocates the next unused sibling -ap<N> and records a periodic suggestion.
func (c *Curator) observeOnModeLocked(s *store.State, e *entry.Entry, baseID, day, run, now string, checkLiveDelta bool) string {
	var rejectedPeers []*entry.Entry
	var rejectedIDs []string
	var lastReason MergeKeepSeparateReason
	var firstFreeID string
	sawRetired := false

	for n := 0; ; n++ {
		candID := SiblingEntryID(baseID, n)
		cand, isCold := c.lookupEntryMaybeCold(candID)
		if cand == nil {
			firstFreeID = candID
			break
		}
		if cand.Deleted || markedWrong(cand) {
			return ""
		}
		if checkLiveDelta && c.isTombstonedByLiveDelta(cand, candID) {
			return ""
		}
		if !cand.Live() {
			sawRetired = true
			continue
		}
		dec := DecideApplicabilityMerge(cand, e, ApplicabilityMergeOptions{State: s})
		if dec.Merge {
			if isCold {
				store.InternEntry(cand)
				c.putNewEntry(cand)
			}
			cand = c.mutateEntry(candID)
			patch, needFull := c.mergeSightingDeltaWithDecision(cand, e, day, true, dec)
			cand.Updated = now
			if needFull {
				c.commitFullAt(entry.EvObserve, cand, "", "again", run, now)
			} else {
				c.commitPatchAt(entry.EvObserve, cand, "", "again", run, now, patch)
			}
			return candID
		}
		rejectedPeers = append(rejectedPeers, cand)
		rejectedIDs = append(rejectedIDs, candID)
		lastReason = dec.Reason
	}

	if len(rejectedPeers) == 0 && sawRetired {
		return ""
	}
	var overlapRejected *entry.Entry
	var overlapReason MergeKeepSeparateReason
	if len(rejectedPeers) == 0 {
		if twin := overlapTwin(s, e); twin != nil {
			if checkLiveDelta && c.isTombstonedByLiveDelta(twin, twin.ID) {
				return ""
			}
			dec := DecideApplicabilityMerge(twin, e, ApplicabilityMergeOptions{State: s})
			if dec.Merge {
				twin = c.mutateEntry(twin.ID)
				patch, needFull := c.mergeSightingDeltaWithDecision(twin, e, day, false, dec)
				twin.Updated = now
				if needFull {
					c.commitFullAt(entry.EvObserve, twin, "", "again (overlapping part)", run, now)
				} else {
					c.commitPatchAt(entry.EvObserve, twin, "", "again (overlapping part)", run, now, patch)
				}
				return twin.ID
			}
			overlapRejected = twin
			overlapReason = dec.Reason
		}
	}

	newID := firstFreeID
	if newID == "" {
		newID = baseID
	}
	e.ID = newID
	if e.Status == "" {
		e.Status = entry.Candidate
		if e.Origin == entry.SelfReport || e.Origin == entry.FromOnboarding {
			e.Status = entry.Stable
		}
	}
	if e.First == "" {
		e.First, e.Last = day, day
	}
	if e.Count == 0 {
		e.Count = 1
	}
	if e.Facet == entry.World && e.Predicate != "" && e.ValidFrom == "" {
		e.ValidFrom = e.First
	}
	e.Scopes, e.ScopeDefaulted = accumulateScopesForMode(ApplicabilityMergeOn, ScopeParty{}, scopePartyOf(e))
	entry.AccumulateObservedProvenance(e, e.Evidence)
	recountOwn(e)
	e.Updated = now
	c.putNewEntry(e)
	c.commitFullAt(entry.EvObserve, e, "", "", run, now)
	if len(rejectedPeers) > 0 {
		allPeers := append(slices.Clone(rejectedPeers), e)
		c.recordKeepSeparateSuggestion("curate_observe", day, newID, rejectedIDs, lastReason, allPeers...)
	} else if overlapRejected != nil {
		c.recordKeepSeparateSuggestion("curate_observe", day, newID, []string{overlapRejected.ID}, overlapReason, overlapRejected, e)
	}
	return newID
}

func cloneValidTime(v *entry.ValidTime) *entry.ValidTime {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func validTimeEqual(a, b *entry.ValidTime) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func approvedShadowFlags(dec ApplicabilityMergeDecision) []string {
	if !dec.Merge {
		return nil
	}
	allowGround := dec.ClassA == PlaceClassUnlimited || dec.ClassB == PlaceClassUnlimited
	if allowGround {
		return dec.MergedFlags
	}
	var out []string
	for _, f := range dec.MergedFlags {
		if hasExplicitGlobalFlag([]string{f}) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// mergeSightingDelta applies mergeSighting (and optional scope union) to old and returns the minimal v2 EventPatch.
func mergeSightingDelta(old, e *entry.Entry, day string, withScopes bool) *entry.EventPatch {
	return mergeSightingDeltaWithMode(nil, old, e, day, withScopes, ApplicabilityMergeOff, false)
}

func (c *Curator) mergeSightingDeltaForMode(old, e *entry.Entry, day string, withScopes bool) *entry.EventPatch {
	return mergeSightingDeltaWithMode(c, old, e, day, withScopes, c.applicabilityMergeMode(), true)
}

func mergeSightingDeltaWithMode(c *Curator, old, e *entry.Entry, day string, withScopes bool, mode string, recordShadow bool) *entry.EventPatch {
	mode = NormalizeApplicabilityMerge(mode)
	prevEvLen := len(old.Evidence)
	prevFirst, prevLast := old.First, old.Last
	prevScopes := slices.Clone(old.Scopes)
	prevCats := slices.Clone(old.Categories)
	prevSens, prevSpace := old.Sensitive, old.OriginSpace
	prevLev := old.Leverage
	if prevLev != nil {
		lv := *prevLev
		prevLev = &lv
	}
	prevTagged := old.Tagged
	prevEv := slices.Clone(old.Evidence)
	prevObsScenes := slices.Clone(old.ObservedSceneTypes)
	prevObsWeeks := slices.Clone(old.ObservedUserWeeks)
	oldParty := scopePartyOf(old)
	newParty := scopePartyOf(e)

	var hostSnap *entry.Entry
	var shadowDec ApplicabilityMergeDecision
	var scopedLev *entry.Leverage
	if mode == ApplicabilityMergeShadow {
		hostSnap = old.Clone()
		var st *store.State
		if c != nil && c.St != nil {
			st = c.St.S
		}
		shadowDec = DecideApplicabilityMerge(hostSnap, e, ApplicabilityMergeOptions{State: st})
		probe := &entry.Entry{}
		if old.Leverage != nil {
			lv := *old.Leverage
			probe.Leverage = &lv
		}
		probe.MergeLeverageScoped(e.Leverage)
		scopedLev = probe.Leverage
	}

	mergeSightingWithMode(c, old, e, day, mode)
	var scopedScopes []entry.Scope
	if withScopes {
		if mode == ApplicabilityMergeOn {
			old.Scopes, old.ScopeDefaulted = accumulateScopesScoped(oldParty, newParty)
		} else {
			old.Scopes, old.ScopeDefaulted = accumulateScopesWithDefaulted(oldParty, newParty)
			if mode == ApplicabilityMergeShadow {
				if shadowDec.Merge {
					scopedScopes = shadowDec.MergedScopes
				} else {
					scopedScopes, _ = accumulateScopesScoped(oldParty, newParty)
				}
			}
		}
	}
	var flagsAdded, flagsRemoved []string
	if mode == ApplicabilityMergeShadow {
		if approved := approvedShadowFlags(shadowDec); len(approved) > 0 {
			flagsAdded, flagsRemoved = applyInheritedAppliesFlags(old, approved...)
		}
		if recordShadow && c != nil {
			cmpScopes := scopedScopes
			if !withScopes {
				cmpScopes = old.Scopes
			}
			c.recordShadowDecisionEvent("", old.ID, hostSnap, e, shadowDec, old.Scopes, cmpScopes, old.Leverage, scopedLev)
		}
	} else if mode == ApplicabilityMergeOn {
		inherited := append(partyAppliesFlags(old), partyAppliesFlags(e)...)
		if len(inherited) > 0 {
			flagsAdded, flagsRemoved = applyInheritedAppliesFlags(old, inherited...)
		}
	}

	p := &entry.EventPatch{Recount: true}
	if len(flagsAdded) > 0 {
		p.FlagsAdd = append(p.FlagsAdd, flagsAdded...)
	}
	if len(flagsRemoved) > 0 {
		p.FlagsDel = append(p.FlagsDel, flagsRemoved...)
	}
	for _, sc := range old.ObservedSceneTypes {
		if !slices.Contains(prevObsScenes, sc) {
			p.ObsScenesAdd = append(p.ObsScenesAdd, sc)
		}
	}
	for _, wk := range old.ObservedUserWeeks {
		if !slices.Contains(prevObsWeeks, wk) {
			p.ObsWeeksAdd = append(p.ObsWeeksAdd, wk)
		}
	}
	// If evidence only grew by appending at the tail (no trim), record only the newly added lines.
	if len(old.Evidence) >= prevEvLen && slices.Equal(old.Evidence[:prevEvLen], prevEv) {
		if len(old.Evidence) > prevEvLen {
			p.EvAdd = slices.Clone(old.Evidence[prevEvLen:])
		}
	} else {
		if len(old.Evidence) == 0 {
			p.EvClear = true
		} else {
			p.EvSet = slices.Clone(old.Evidence)
		}
	}
	if old.Count > len(occurrences(old)) {
		p.Count = entry.IntPtr(old.Count)
	}
	if old.First != prevFirst {
		p.First = entry.StrPtr(old.First)
	}
	if old.Last != prevLast {
		p.Last = entry.StrPtr(old.Last)
	}
	if !slices.Equal(old.Scopes, prevScopes) {
		if len(old.Scopes) == 0 {
			p.ScopesClear = true
		} else {
			p.ScopesSet = slices.Clone(old.Scopes)
		}
	}
	if !slices.Equal(old.Categories, prevCats) {
		if len(old.Categories) == 0 {
			p.CatsClear = true
		} else {
			p.CatsSet = slices.Clone(old.Categories)
		}
	}
	if old.Sensitive != prevSens {
		p.Sensitive = entry.StrPtr(old.Sensitive)
	}
	if old.OriginSpace != prevSpace {
		p.OriginSpace = entry.StrPtr(old.OriginSpace)
	}
	if !leverageEqual(old.Leverage, prevLev) && old.Leverage != nil {
		lv := *old.Leverage
		p.Leverage = &lv
	}
	if old.Tagged != prevTagged {
		p.Tagged = entry.BoolPtr(old.Tagged)
	}
	return p
}

// mergeSightingDeltaWithDecision applies an approved DecideApplicabilityMerge
// result to old under applicability_merge=on using the shared trimEvidenceScoped
// and MergeLeverageScoped logic. Returns needFull=true when fields outside
// incremental EventPatch (Vt, Choice, Why, Seed.Effective) changed.
func (c *Curator) mergeSightingDeltaWithDecision(old, e *entry.Entry, day string, withScopes bool, dec ApplicabilityMergeDecision) (*entry.EventPatch, bool) {
	prevEvLen := len(old.Evidence)
	prevFirst, prevLast := old.First, old.Last
	prevScopes := slices.Clone(old.Scopes)
	prevCats := slices.Clone(old.Categories)
	prevSens, prevSpace := old.Sensitive, old.OriginSpace
	prevLev := old.Leverage
	if prevLev != nil {
		lv := *prevLev
		prevLev = &lv
	}
	prevTagged := old.Tagged
	prevEv := slices.Clone(old.Evidence)
	prevObsScenes := slices.Clone(old.ObservedSceneTypes)
	prevObsWeeks := slices.Clone(old.ObservedUserWeeks)
	prevVt := cloneValidTime(old.Vt)
	prevChoice, prevWhy := old.Choice, old.Why
	prevSeedEff := ""
	if old.Seed != nil {
		prevSeedEff = old.Seed.Effective
	}

	seen := map[string]bool{}
	for _, ev := range old.Evidence {
		seen[ev.Ref+"@"+ev.Day] = true
	}
	fresh := false
	for _, ev := range e.Evidence {
		if !seen[ev.Ref+"@"+ev.Day] {
			fresh = true
		}
	}
	entry.AccumulateObservedProvenance(old, e.Evidence)
	for _, sc := range e.ObservedSceneTypes {
		if sc != "" && !slices.Contains(old.ObservedSceneTypes, sc) {
			old.ObservedSceneTypes = append(old.ObservedSceneTypes, sc)
		}
	}
	sort.Strings(old.ObservedSceneTypes)
	for _, wk := range e.ObservedUserWeeks {
		if wk != "" && !slices.Contains(old.ObservedUserWeeks, wk) {
			old.ObservedUserWeeks = append(old.ObservedUserWeeks, wk)
		}
	}
	sort.Strings(old.ObservedUserWeeks)

	if withScopes {
		old.Scopes = slices.Clone(dec.MergedScopes)
		old.ScopeDefaulted = dec.MergedScopeDefaulted
	}
	mergedEv := mergeEvidenceDedupSorted(old.Evidence, e.Evidence)
	old.Evidence = trimEvidenceScoped(mergedEv, old.Scopes, nil, dec.MergedReach)
	old.MergeCategories(e)
	old.MergeLeverageScoped(e.Leverage)
	if old.Leverage != nil {
		old.Leverage.Reach = dec.MergedReach
		old.Leverage.Horizon = dec.MergedHorizon
	} else if dec.MergedReach != "" || dec.MergedHorizon != "" {
		old.Leverage = &entry.Leverage{Reach: dec.MergedReach, Horizon: dec.MergedHorizon}
	}
	if strings.TrimSpace(old.Choice) == "" && strings.TrimSpace(e.Choice) != "" {
		old.Choice = e.Choice
	}
	if strings.TrimSpace(old.Why) == "" && strings.TrimSpace(e.Why) != "" {
		old.Why = e.Why
	}
	if !validTimeEqual(old.Vt, dec.MergedVt) {
		old.Vt = cloneValidTime(dec.MergedVt)
	}
	if old.Seed != nil && (dec.MergedVt == nil || strings.TrimSpace(dec.MergedVt.F) == "") {
		old.Seed.Effective = ""
	}
	flagsAdded, flagsRemoved := applyInheritedAppliesFlags(old, dec.MergedFlags...)

	old.Tagged = old.Tagged || e.Tagged
	if fresh {
		old.Count++
	}
	if day != "" && (old.Last == "" || day > old.Last) {
		old.Last = day
	}
	if day != "" && (old.First == "" || day < old.First) {
		old.First = day
	}
	recountOwn(old)

	curSeedEff := ""
	if old.Seed != nil {
		curSeedEff = old.Seed.Effective
	}
	needFull := !validTimeEqual(old.Vt, prevVt) || old.Choice != prevChoice || old.Why != prevWhy || curSeedEff != prevSeedEff

	p := &entry.EventPatch{Recount: true}
	if len(flagsAdded) > 0 {
		p.FlagsAdd = append(p.FlagsAdd, flagsAdded...)
	}
	if len(flagsRemoved) > 0 {
		p.FlagsDel = append(p.FlagsDel, flagsRemoved...)
	}
	for _, sc := range old.ObservedSceneTypes {
		if !slices.Contains(prevObsScenes, sc) {
			p.ObsScenesAdd = append(p.ObsScenesAdd, sc)
		}
	}
	for _, wk := range old.ObservedUserWeeks {
		if !slices.Contains(prevObsWeeks, wk) {
			p.ObsWeeksAdd = append(p.ObsWeeksAdd, wk)
		}
	}
	if len(old.Evidence) >= prevEvLen && slices.Equal(old.Evidence[:prevEvLen], prevEv) {
		if len(old.Evidence) > prevEvLen {
			p.EvAdd = slices.Clone(old.Evidence[prevEvLen:])
		}
	} else {
		if len(old.Evidence) == 0 {
			p.EvClear = true
		} else {
			p.EvSet = slices.Clone(old.Evidence)
		}
	}
	if old.Count > len(occurrences(old)) {
		p.Count = entry.IntPtr(old.Count)
	}
	if old.First != prevFirst {
		p.First = entry.StrPtr(old.First)
	}
	if old.Last != prevLast {
		p.Last = entry.StrPtr(old.Last)
	}
	if !slices.Equal(old.Scopes, prevScopes) {
		if len(old.Scopes) == 0 {
			p.ScopesClear = true
		} else {
			p.ScopesSet = slices.Clone(old.Scopes)
		}
	}
	if !slices.Equal(old.Categories, prevCats) {
		if len(old.Categories) == 0 {
			p.CatsClear = true
		} else {
			p.CatsSet = slices.Clone(old.Categories)
		}
	}
	if old.Sensitive != prevSens {
		p.Sensitive = entry.StrPtr(old.Sensitive)
	}
	if old.OriginSpace != prevSpace {
		p.OriginSpace = entry.StrPtr(old.OriginSpace)
	}
	if !leverageEqual(old.Leverage, prevLev) && old.Leverage != nil {
		lv := *old.Leverage
		p.Leverage = &lv
	}
	if old.Tagged != prevTagged {
		p.Tagged = entry.BoolPtr(old.Tagged)
	}
	return p, needFull
}

// mergeSighting adds a new sighting's evidence and count (one per session and day).
func mergeSighting(old, e *entry.Entry, day string) {
	mergeSightingWithMode(nil, old, e, day, ApplicabilityMergeOff)
}

func mergeSightingWithMode(c *Curator, old, e *entry.Entry, day string, mode string) {
	seen := map[string]bool{}
	lines := map[string]bool{}
	for _, ev := range old.Evidence {
		seen[ev.Ref+"@"+ev.Day] = true
		lines[fmt.Sprintf("%s@%s#%d#%d", ev.Ref, ev.Day, ev.N, ev.Seq)] = true
	}
	fresh := false
	for _, ev := range e.Evidence {
		if !seen[ev.Ref+"@"+ev.Day] {
			fresh = true
		}
		if k := fmt.Sprintf("%s@%s#%d#%d", ev.Ref, ev.Day, ev.N, ev.Seq); !lines[k] {
			lines[k] = true
			old.Evidence = append(old.Evidence, ev)
		}
	}
	// I-4: persist ObservedSceneTypes and ObservedUserWeeks monotonically BEFORE trimEvidence(maxEvidence=60)
	// so old high-frequency rules never lose cross-week/cross-scene provenance when older evidence lines rotate out.
	entry.AccumulateObservedProvenance(old, e.Evidence)
	for _, sc := range e.ObservedSceneTypes {
		if sc != "" && !slices.Contains(old.ObservedSceneTypes, sc) {
			old.ObservedSceneTypes = append(old.ObservedSceneTypes, sc)
		}
	}
	sort.Strings(old.ObservedSceneTypes)
	for _, wk := range e.ObservedUserWeeks {
		if wk != "" && !slices.Contains(old.ObservedUserWeeks, wk) {
			old.ObservedUserWeeks = append(old.ObservedUserWeeks, wk)
		}
	}
	sort.Strings(old.ObservedUserWeeks)
	if mode == ApplicabilityMergeOn {
		old.Evidence = trimEvidenceScoped(old.Evidence, old.Scopes, nil, leverageReachOf(old))
	} else {
		old.Evidence = trimEvidence(old.Evidence)
	}
	old.MergeCategories(e) // what a sighting carries, the entry carries (0.2.0-beta.40)
	if mode == ApplicabilityMergeOn {
		old.MergeLeverageScoped(e.Leverage)
	} else {
		old.MergeLeverage(e.Leverage) // the wider reach, the longer horizon, the first principle (daily/17)
	}
	old.Tagged = old.Tagged || e.Tagged // the same claim read again under the tagging rules
	if fresh {
		old.Count++
	}
	if day != "" && (old.Last == "" || day > old.Last) {
		old.Last = day
	}
	if day != "" && (old.First == "" || day < old.First) {
		old.First = day
	}
	recountOwn(old)
}

// trimEvidence keeps the newest maxEvidence lines (Count remembers the sightings whose lines went).
func trimEvidence(ev []entry.Evidence) []entry.Evidence {
	if len(ev) <= maxEvidence {
		return ev
	}
	return slices.Clone(ev[len(ev)-maxEvidence:])
}

// occurrences are the distinct (unit, day) of an entry's own evidence.
func occurrences(e *entry.Entry) []occurrence {
	var out []occurrence
	for _, ev := range e.Evidence {
		o := occurrence{ev.Ref, ev.Day}
		if ev.Day != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

// recountOwn sets an entry's counts from its own evidence (an action, or a hand-written entry before anything is
// filed under it). Count is kept when it is higher: evidence is trimmed, sightings are not forgotten.
//
// I-8 (Wave 3): occurrences anchored only by era=history evidence are excluded
// from the active-day/session/frequency tally so the one-pass historical
// backfill cannot promote rules/traits or move the live active-day math.
func recountOwn(e *entry.Entry) {
	occ := HistoryFreeOccurrences(e)
	e.Count = max(e.Count, len(occ))
	e.Chances = max(e.Chances, e.Count)
	e.Kinds = evidenceKinds(e.Evidence)
	var refs []string
	for _, o := range occ {
		if !slices.Contains(refs, o.ref) {
			refs = append(refs, o.ref)
		}
		if !slices.Contains(e.ActiveDays, o.day) {
			e.ActiveDays = append(e.ActiveDays, o.day)
		}
	}
	sort.Strings(e.ActiveDays)
	e.Sessions = max(e.Sessions, len(refs))
}

func evidenceKinds(ev []entry.Evidence) []string {
	var out []string
	for _, e := range ev {
		if e.Source != "" && !slices.Contains(out, e.Source) {
			out = append(out, e.Source)
		}
	}
	sort.Strings(out)
	return out
}

// unionScopes merges scopes: a global scope covers every other one.
func unionScopes(a, b []entry.Scope) []entry.Scope {
	var out []entry.Scope
	for _, x := range append(slices.Clone(a), b...) {
		if x.Kind == "" {
			continue
		}
		if x.Kind == entry.ScopeGlobal {
			return []entry.Scope{{Kind: entry.ScopeGlobal}}
		}
		if !slices.ContainsFunc(out, func(y entry.Scope) bool { return y.Kind == x.Kind && norm.Q(y.Name) == norm.Q(x.Name) }) {
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// tally is what a class or abstract entry's counts rest on: the occurrences of its members (and of its own evidence,
// for a hand-written or self-reported entry), and those of the actions that went against it.
func tally(s *store.State, e *entry.Entry) Tally {
	var t Tally
	addFor := func(x *entry.Entry) {
		// I-8: history-era evidence never contributes to frequency/active-day
		// tallies for rules, traits or aggregated classes.
		for _, o := range HistoryFreeOccurrences(x) {
			if !slices.Contains(t.For, o) {
				t.For = append(t.For, o)
			}
		}
		for _, k := range x.Kinds {
			if !slices.Contains(t.Kinds, k) {
				t.Kinds = append(t.Kinds, k)
			}
		}
	}
	var members func(x *entry.Entry, depth int)
	members = func(x *entry.Entry, depth int) {
		for _, id := range x.Members {
			m := s.Entries[id]
			if m == nil || m.Deleted || depth > 2 {
				continue
			}
			if m.Grain == entry.Action {
				addFor(m)
			} else {
				members(m, depth+1)
			}
		}
	}
	if e.Grain == entry.Action || len(e.Members) == 0 || e.Origin != entry.Behavior {
		addFor(e)
	}
	members(e, 0)
	if e.Grain == entry.Action && e.Count > len(t.For) {
		// sightings whose lines were trimmed still count
		for i := len(t.For); i < e.Count; i++ {
			t.For = append(t.For, occurrence{"trimmed", e.First})
		}
	}
	for _, id := range e.Counters {
		if m := s.Entries[id]; m != nil {
			for _, o := range HistoryFreeOccurrences(m) {
				if !slices.Contains(t.Against, o) {
					t.Against = append(t.Against, o)
				}
			}
		}
	}
	for _, o := range append(slices.Clone(t.For), t.Against...) {
		if o.ref != "trimmed" && !slices.Contains(t.Refs, o.ref) {
			t.Refs = append(t.Refs, o.ref)
		}
		if !slices.Contains(t.Days, o.day) {
			t.Days = append(t.Days, o.day)
		}
	}
	sort.Strings(t.Days)
	sort.Strings(t.Kinds)
	return t
}

// recount sets a class's or abstract entry's counts from its members (5.0): one per entry, session and day; chances
// are the times the kind of situation came up, whatever was chosen; active days are the days it was seen on; kinds
// are the distinct sources; scopes are the union of the members'.
func recount(s *store.State, e *entry.Entry) {
	recountWithMode(s, e, stateApplicabilityMode(s))
}

func recountWithMode(s *store.State, e *entry.Entry, mode string) {
	if e.Grain == entry.Action {
		recountOwn(e)
		return
	}
	t := tally(s, e)
	e.Count = len(t.For)
	e.Chances = len(t.For) + len(t.Against)
	var refs, days []string
	for _, o := range t.For {
		if !slices.Contains(refs, o.ref) {
			refs = append(refs, o.ref)
		}
		if !slices.Contains(days, o.day) {
			days = append(days, o.day)
		}
	}
	sort.Strings(days)
	e.Sessions, e.ActiveDays, e.Kinds = len(refs), days, t.Kinds
	if len(days) > 0 {
		e.First, e.Last = days[0], days[len(days)-1]
	}
	memberParties := make([]ScopeParty, 0, len(e.Members))
	for _, id := range e.Members {
		if m := s.Entries[id]; m != nil {
			memberParties = append(memberParties, scopePartyOf(m))
			entry.AccumulateObservedProvenance(e, m.Evidence)
			for _, sc := range m.ObservedSceneTypes {
				if sc != "" && !slices.Contains(e.ObservedSceneTypes, sc) {
					e.ObservedSceneTypes = append(e.ObservedSceneTypes, sc)
				}
			}
			for _, wk := range m.ObservedUserWeeks {
				if wk != "" && !slices.Contains(e.ObservedUserWeeks, wk) {
					e.ObservedUserWeeks = append(e.ObservedUserWeeks, wk)
				}
			}
		}
	}
	e.Scopes, e.ScopeDefaulted = accumulateScopesForMode(mode, scopePartyOf(e), memberParties...)
	entry.AccumulateObservedProvenance(e, e.Evidence)
	sort.Strings(e.ObservedSceneTypes)
	sort.Strings(e.ObservedUserWeeks)
	if e.Facet == entry.World && e.Predicate != "" {
		e.SingleSource = len(refs) < 2
	}
}

// stamp is the time an event is recorded at.
func (c *Curator) stamp() string { return c.now().UTC().Format(time.RFC3339) }

// commit records a v2 full-entry event (non-base64 UTF-8 JSON in Patch) for create, initial observe, and user acts.
func (c *Curator) commit(kind string, e *entry.Entry, other, detail, run string) {
	c.commitFullAt(kind, e, other, detail, run, c.stamp())
}

func (c *Curator) commitFullAt(kind string, e *entry.Entry, other, detail, run, at string) {
	c.event(entry.Event{
		V:      entry.EventVersionV2,
		At:     at,
		Run:    run,
		Kind:   kind,
		Entry:  e.ID,
		Other:  other,
		Detail: detail,
		Patch:  entry.MarshalPatch(&entry.EventPatch{Entry: e}),
	})
}

// commitPatch records a v2 minimal semantic delta event without embedding the full Entry snapshot.
func (c *Curator) commitPatch(kind string, e *entry.Entry, other, detail, run string, patch *entry.EventPatch) {
	c.commitPatchAt(kind, e, other, detail, run, c.stamp(), patch)
}

func (c *Curator) commitPatchAt(kind string, e *entry.Entry, other, detail, run, at string, patch *entry.EventPatch) {
	c.event(entry.Event{
		V:      entry.EventVersionV2,
		At:     at,
		Run:    run,
		Kind:   kind,
		Entry:  e.ID,
		Other:  other,
		Detail: detail,
		Patch:  entry.MarshalPatch(patch),
	})
}

// event appends to the event log; a failure to write is logged, not fatal (the state itself is saved).
func (c *Curator) event(evs ...entry.Event) {
	if err := c.St.AppendEvents(evs...); err != nil {
		c.logf("event log: %v", err)
	}
}

// ReplayEntries rebuilds entries from an event slice, supporting both legacy v1 snapshots and v2 incremental deltas.
func ReplayEntries(evs []entry.Event) (map[string]*entry.Entry, error) {
	return ReplayEventsFrom(func(fn func(*entry.Event) error) error {
		for i := range evs {
			if err := fn(&evs[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplayEventsFrom rebuilds entries by streaming events oldest-first in O(live entries) memory.
// Both legacy v1 (base64 Entry in Data) and v2 (UTF-8 EventPatch in Patch) events are supported seamlessly,
// including hybrid logs containing v1 history followed by v2 events.
func ReplayEventsFrom(stream func(func(*entry.Event) error) error) (map[string]*entry.Entry, error) {
	out := map[string]*entry.Entry{}
	tmpState := &store.State{Entries: out}
	idx := 0
	err := stream(func(ev *entry.Event) error {
		i := idx
		idx++
		if ev.V < entry.EventVersionV2 {
			if len(ev.Data) == 0 {
				return nil
			}
			e := &entry.Entry{}
			if err := json.Unmarshal(ev.Data, e); err != nil {
				return fmt.Errorf("event %d (%s %s): %w", i, ev.Kind, ev.Entry, err)
			}
			if e.ID == "" {
				return nil // a payload that is not an entry (an older user event)
			}
			out[e.ID] = e
			return nil
		}

		// v2 event replay.
		if ev.Kind == entry.EvExport {
			return nil
		}
		if len(ev.Patch) == 0 {
			if ev.Kind == entry.EvStatus && ev.To != "" {
				if e := out[ev.Entry]; e != nil {
					to := entry.Status(ev.To)
					changed := e.Status != to
					e.Status = to
					if changed {
						e.StatusAt = ev.At
					}
					e.Updated = ev.At
				}
			}
			return nil
		}
		var p entry.EventPatch
		if err := json.Unmarshal(ev.Patch, &p); err != nil {
			// Non-entry v2 user events (e.g. person_merge array payload) are not EventPatch objects; ignore cleanly.
			if ev.Kind == entry.EvUser {
				return nil
			}
			return fmt.Errorf("event %d (%s %s): %w", i, ev.Kind, ev.Entry, err)
		}
		if p.Entry != nil {
			if p.Entry.ID != "" {
				out[p.Entry.ID] = p.Entry
			}
			return nil
		}
		e := out[ev.Entry]
		if e == nil {
			return nil
		}
		applyEventPatch(tmpState, e, ev, &p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func applyEventPatch(s *store.State, e *entry.Entry, ev *entry.Event, p *entry.EventPatch) {
	if p.EvClear {
		e.Evidence = nil
	} else if len(p.EvSet) > 0 {
		e.Evidence = slices.Clone(p.EvSet)
	} else if len(p.EvAdd) > 0 {
		e.Evidence = trimEvidence(append(e.Evidence, p.EvAdd...))
	}
	if len(p.ObsScenesAdd) > 0 {
		for _, sc := range p.ObsScenesAdd {
			if sc != "" && !slices.Contains(e.ObservedSceneTypes, sc) {
				e.ObservedSceneTypes = append(e.ObservedSceneTypes, sc)
			}
		}
		sort.Strings(e.ObservedSceneTypes)
	}
	if len(p.ObsWeeksAdd) > 0 {
		for _, wk := range p.ObsWeeksAdd {
			if wk != "" && !slices.Contains(e.ObservedUserWeeks, wk) {
				e.ObservedUserWeeks = append(e.ObservedUserWeeks, wk)
			}
		}
		sort.Strings(e.ObservedUserWeeks)
	}
	if p.ScopesClear {
		e.Scopes = nil
	} else if len(p.ScopesSet) > 0 {
		e.Scopes = slices.Clone(p.ScopesSet)
	} else if len(p.ScopesAdd) > 0 {
		e.Scopes = unionScopes(e.Scopes, p.ScopesAdd)
	}
	if p.CatsClear {
		e.Categories = nil
	} else if len(p.CatsSet) > 0 {
		e.Categories = slices.Clone(p.CatsSet)
	}
	if p.Sensitive != nil {
		e.Sensitive = *p.Sensitive
	}
	if p.OriginSpace != nil {
		e.OriginSpace = *p.OriginSpace
	}
	if p.Leverage != nil {
		lv := *p.Leverage
		e.Leverage = &lv
	}
	if p.Tagged != nil {
		e.Tagged = *p.Tagged
	}
	if p.First != nil {
		e.First = *p.First
	}
	if p.Last != nil {
		e.Last = *p.Last
	}
	if p.ValidFrom != nil {
		e.ValidFrom = *p.ValidFrom
	}
	if p.ValidTo != nil {
		e.ValidTo = *p.ValidTo
	}
	if p.LedgerRef != nil {
		e.LedgerRef = *p.LedgerRef
	}
	if p.Clock != nil {
		e.Clock = *p.Clock
	}
	if p.Parent != nil {
		e.Parent = *p.Parent
	}
	if p.MembersClear {
		e.Members = nil
	} else if len(p.MembersSet) > 0 {
		e.Members = slices.Clone(p.MembersSet)
	} else {
		if len(p.MembersDel) > 0 {
			e.Members = deleteFuncNil(e.Members, func(x string) bool { return slices.Contains(p.MembersDel, x) })
		}
		for _, id := range p.MembersAdd {
			if !slices.Contains(e.Members, id) {
				e.Members = append(e.Members, id)
			}
		}
	}
	if len(p.CountersDel) > 0 {
		e.Counters = deleteFuncNil(e.Counters, func(x string) bool { return slices.Contains(p.CountersDel, x) })
	}
	for _, id := range p.CountersAdd {
		if !slices.Contains(e.Counters, id) {
			e.Counters = append(e.Counters, id)
		}
	}
	if len(p.SituationsSet) > 0 {
		e.Situations = slices.Clone(p.SituationsSet)
	} else {
		for _, sit := range p.SituationsAdd {
			e.Situations = appendFlag(e.Situations, sit)
		}
	}
	if len(p.FlagsDel) > 0 {
		e.Flags = deleteFuncNil(e.Flags, func(f string) bool { return slices.Contains(p.FlagsDel, f) })
	}
	for _, f := range p.FlagsAdd {
		e.Flags = appendFlag(e.Flags, f)
	}
	if p.Impact != nil {
		e.Impact = *p.Impact
	}
	if p.MergedInto != nil {
		e.MergedInto = *p.MergedInto
	}
	if p.Deleted != nil {
		e.Deleted = *p.Deleted
	}
	if p.Pinned != nil {
		e.Pinned = *p.Pinned
	}
	if p.Text != nil {
		e.Text = *p.Text
	}
	if p.Situation != nil {
		e.Situation = *p.Situation
	}
	if p.Default != nil {
		e.Default = *p.Default
	}
	if p.Type != nil {
		e.Type = *p.Type
	}
	if p.ReportedOnly != nil {
		e.ReportedOnly = *p.ReportedOnly
	}
	if p.Domain != nil {
		e.Domain = *p.Domain
	}
	if p.SingleSource != nil {
		e.SingleSource = *p.SingleSource
	}
	if ev.Kind == entry.EvStatus && ev.To != "" && p.Status == nil {
		to := entry.Status(ev.To)
		changed := e.Status != to
		e.Status = to
		if changed && p.StatusAt == nil {
			e.StatusAt = ev.At
		}
	}
	if p.Status != nil {
		e.Status = *p.Status
	}
	if p.StatusAt != nil {
		e.StatusAt = *p.StatusAt
	}
	if p.Count != nil {
		e.Count = *p.Count
	}
	if p.Recount {
		recount(s, e)
	}
	if p.Updated != "" {
		e.Updated = p.Updated
	} else if !p.KeepUpdated && ev.At != "" {
		e.Updated = ev.At
	}
}

// forgetEntries removes what came from forgotten sources: their lines go from every entry, an action left with no
// line goes (and out of its class), the classes are counted again, and the event log is rewritten via streaming O(1)
// RewriteEvents so no past snapshot or patch keeps the forgotten lines.
func (c *Curator) forgetEntries(from func(ref string) bool) (removed int, gone []string, droppedQuoteRefs map[string]bool) {
	removed, gone, droppedQuoteRefs, _ = c.forgetEntriesWithDropped(from)
	return removed, gone, droppedQuoteRefs
}

func (c *Curator) forgetEntriesWithDropped(from func(ref string) bool) (removed int, gone []string, droppedQuoteRefs map[string]bool, dropped map[string]bool) {
	s := c.St.S
	dropped, changed := map[string]bool{}, map[string]bool{}
	scrub := func(e *entry.Entry) bool { // false: the entry goes
		n := len(e.Evidence)
		e.Evidence = deleteFuncNil(e.Evidence, func(ev entry.Evidence) bool { return from(ev.Ref) })
		stripForgottenStatedGlobalFlags(e, from)
		if len(e.Evidence) == n {
			return true
		}
		return len(e.Evidence) > 0 || e.Grain != entry.Action || e.User != nil || e.Origin != entry.Behavior
	}
	hasForgottenStatedFlag := func(e *entry.Entry) bool {
		for _, f := range e.Flags {
			if ref, _, ok := splitStatedGlobalFlag(f); ok && ref != "" && from(ref) {
				return true
			}
		}
		return false
	}
	for _, id := range sortedKeys(s.Entries) {
		e := s.Entries[id]
		matched := 0
		for _, ev := range e.Evidence {
			if from(ev.Ref) {
				matched++
				if ev.QuoteRef != "" {
					if droppedQuoteRefs == nil {
						droppedQuoteRefs = map[string]bool{}
					}
					droppedQuoteRefs[ev.QuoteRef] = true
				}
			}
		}
		flagHit := hasForgottenStatedFlag(e)
		if matched == 0 && !flagHit {
			continue
		}
		// Check whether the entry will be dropped completely BEFORE mutating (preserves published CoW snapshots!).
		if matched > 0 && matched == len(e.Evidence) && e.Grain == entry.Action && e.User == nil && e.Origin == entry.Behavior {
			dropped[id] = true
			gone = append(gone, e.Text, e.Situation, e.Choice, e.Why)
			delete(s.Entries, id)
			removed++
			continue
		}
		e = c.mutateEntry(id)
		n := len(e.Evidence)
		scrub(e)
		removed += n - len(e.Evidence)
		changed[id] = true
		recountOwn(e)
	}
	mode := c.applicabilityMergeMode()
	for _, id := range sortedKeys(s.Entries) {
		e := s.Entries[id]
		hasDropMember := slices.ContainsFunc(e.Members, func(x string) bool { return dropped[x] })
		hasDropCounter := slices.ContainsFunc(e.Counters, func(x string) bool { return dropped[x] })
		hasDropParent := dropped[e.Parent]
		if !hasDropMember && !hasDropCounter && !hasDropParent && !(changed[id] && e.Grain != entry.Action) {
			continue
		}
		e = c.mutateEntry(id)
		e.Members = deleteFuncNil(e.Members, func(x string) bool { return dropped[x] })
		e.Counters = deleteFuncNil(e.Counters, func(x string) bool { return dropped[x] })
		if hasDropParent {
			e.Parent = ""
		}
		if hasDropMember || hasDropCounter || (changed[id] && e.Grain != entry.Action) {
			recountWithMode(s, e, mode)
		}
		changed[id] = true
	}
	if len(s.LegacyMemory) > 0 {
		wrapped := forgetLegacyMemory(marshalBackupObject(map[string]json.RawMessage{"memory": s.LegacyMemory}), from)
		if top, ok := backupObject(wrapped); ok {
			s.LegacyMemory = top["memory"]
		}
	}
	err := c.St.RewriteEvents(func(ev *entry.Event) bool {
		if dropped[ev.Entry] {
			return false
		}
		if ev.V >= entry.EventVersionV2 {
			// Fast path: non-evidence v2 event kinds never carry Entry.Evidence, avoiding unnecessary inner decoding.
			if ev.Kind == entry.EvStatus || ev.Kind == entry.EvExport || ev.Kind == entry.EvInvalid {
				return true
			}
			if len(ev.Patch) == 0 {
				return true
			}
			var p entry.EventPatch
			if json.Unmarshal(ev.Patch, &p) != nil {
				return true
			}
			mutated := false
			if p.Entry != nil {
				if p.Entry.ID != "" {
					beforeEv := len(p.Entry.Evidence)
					beforeFlags := len(p.Entry.Flags)
					if !scrub(p.Entry) {
						return false
					}
					if len(p.Entry.Evidence) != beforeEv || len(p.Entry.Flags) != beforeFlags {
						mutated = true
					}
					bm, bc := len(p.Entry.Members), len(p.Entry.Counters)
					p.Entry.Members = deleteFuncNil(p.Entry.Members, func(x string) bool { return dropped[x] })
					p.Entry.Counters = deleteFuncNil(p.Entry.Counters, func(x string) bool { return dropped[x] })
					if len(p.Entry.Members) != bm || len(p.Entry.Counters) != bc {
						mutated = true
					}
					if dropped[p.Entry.Parent] {
						p.Entry.Parent = ""
						mutated = true
					}
				}
			} else {
				if len(p.EvAdd) > 0 {
					n := len(p.EvAdd)
					p.EvAdd = deleteFuncNil(p.EvAdd, func(x entry.Evidence) bool { return from(x.Ref) })
					if len(p.EvAdd) != n {
						mutated = true
					}
				}
				if len(p.EvSet) > 0 {
					n := len(p.EvSet)
					p.EvSet = deleteFuncNil(p.EvSet, func(x entry.Evidence) bool { return from(x.Ref) })
					if len(p.EvSet) != n {
						mutated = true
						if len(p.EvSet) == 0 {
							p.EvClear = true
						}
					}
				}
				if len(p.MembersAdd) > 0 {
					n := len(p.MembersAdd)
					p.MembersAdd = deleteFuncNil(p.MembersAdd, func(x string) bool { return dropped[x] })
					if len(p.MembersAdd) != n {
						mutated = true
					}
				}
				if len(p.MembersDel) > 0 {
					n := len(p.MembersDel)
					p.MembersDel = deleteFuncNil(p.MembersDel, func(x string) bool { return dropped[x] })
					if len(p.MembersDel) != n {
						mutated = true
					}
				}
				if len(p.MembersSet) > 0 {
					n := len(p.MembersSet)
					p.MembersSet = deleteFuncNil(p.MembersSet, func(x string) bool { return dropped[x] })
					if len(p.MembersSet) != n {
						mutated = true
						if len(p.MembersSet) == 0 {
							p.MembersClear = true
						}
					}
				}
				if len(p.CountersAdd) > 0 {
					n := len(p.CountersAdd)
					p.CountersAdd = deleteFuncNil(p.CountersAdd, func(x string) bool { return dropped[x] })
					if len(p.CountersAdd) != n {
						mutated = true
					}
				}
				if len(p.CountersDel) > 0 {
					n := len(p.CountersDel)
					p.CountersDel = deleteFuncNil(p.CountersDel, func(x string) bool { return dropped[x] })
					if len(p.CountersDel) != n {
						mutated = true
					}
				}
				if len(p.FlagsAdd) > 0 {
					n := len(p.FlagsAdd)
					p.FlagsAdd = deleteFuncNil(p.FlagsAdd, func(f string) bool {
						ref, _, ok := splitStatedGlobalFlag(f)
						return ok && ref != "" && from(ref)
					})
					if len(p.FlagsAdd) != n {
						mutated = true
					}
				}
				if len(p.FlagsDel) > 0 {
					n := len(p.FlagsDel)
					p.FlagsDel = deleteFuncNil(p.FlagsDel, func(f string) bool {
						ref, _, ok := splitStatedGlobalFlag(f)
						return ok && ref != "" && from(ref)
					})
					if len(p.FlagsDel) != n {
						mutated = true
					}
				}
				if p.Parent != nil && dropped[*p.Parent] {
					p.Parent = entry.StrPtr("")
					mutated = true
				}
			}
			if mutated {
				ev.Patch = entry.MarshalPatch(&p)
			}
			return true
		}
		// Legacy v1 event scrubbing.
		if len(ev.Data) == 0 {
			return true
		}
		e := &entry.Entry{}
		if json.Unmarshal(ev.Data, e) != nil || e.ID == "" {
			return true
		}
		if !scrub(e) {
			return false
		}
		e.Members = deleteFuncNil(e.Members, func(x string) bool { return dropped[x] })
		e.Counters = deleteFuncNil(e.Counters, func(x string) bool { return dropped[x] })
		ev.Data, _ = json.Marshal(e)
		return true
	})
	if err != nil {
		c.logf("event log: %v", err)
	}
	for _, id := range sortedKeys(changed) {
		if e := s.Entries[id]; e != nil {
			c.commit(entry.EvObserve, e, "", "forgotten source", "")
		}
	}
	return removed, gone, droppedQuoteRefs, dropped
}

// forgetLegacyMemory removes forgotten sources from the "memory" layer a backup written before v4 still carries (the
// layer is gone, so the typed state does not see it): an entry's lines from them go, an entry left with none goes.
// Every other byte stays as it was; a backup without such lines comes back unchanged.
func forgetLegacyMemory(raw []byte, from func(ref string) bool) []byte {
	top, ok := backupObject(raw)
	if !ok || len(top["memory"]) == 0 {
		return raw
	}
	mem, ok := backupObject(top["memory"])
	if !ok {
		return raw
	}
	entries, ok := backupObject(mem["entries"])
	if !ok {
		return raw
	}
	changed := false
	for id, er := range entries {
		e, ok := backupObject(er)
		if !ok {
			continue
		}
		evs, ok := backupArray(e["evidence"])
		if !ok {
			continue
		}
		var keep []json.RawMessage
		for _, x := range evs {
			var ev struct {
				Source string `json:"source"`
			}
			if json.Unmarshal(x, &ev) == nil && ev.Source != "" && from(ev.Source) {
				continue
			}
			keep = append(keep, x)
		}
		if len(keep) == len(evs) {
			continue
		}
		changed = true
		if len(keep) == 0 {
			delete(entries, id)
			continue
		}
		e["evidence"] = marshalBackupArray(keep)
		entries[id] = marshalBackupObject(e)
	}
	if !changed {
		return raw
	}
	mem["entries"] = marshalBackupObject(entries)
	top["memory"] = marshalBackupObject(mem)
	return marshalBackupObject(top)
}

// setStatus moves an entry to a status, emitting a minimal v2 status event (nil Patch when no extra flags/impact).
func (c *Curator) setStatus(e *entry.Entry, to entry.Status, why, run string) {
	c.setStatusWithPatch(e, to, why, run, nil)
}

func (c *Curator) setStatusWithPatch(e *entry.Entry, to entry.Status, why, run string, patch *entry.EventPatch) {
	if e.Status == to {
		return
	}
	e = c.mutateEntryPtr(e)
	from := e.Status
	now := c.stamp()
	e.Status, e.StatusAt, e.Updated = to, now, now
	c.event(entry.Event{
		V:      entry.EventVersionV2,
		At:     now,
		Run:    run,
		Kind:   entry.EvStatus,
		Entry:  e.ID,
		From:   string(from),
		To:     string(to),
		Detail: why,
		Patch:  entry.MarshalPatch(patch),
	})
}

// reconcileMemberCategories recomputes a class/abstract entry's non-user categories without unconditional union
// contagion (0.4.0 §1.6): a category applies only when (a) the user tagged it (ByUser), (b) k's own payload
// matches entry.PayloadCategories, or (c) at least 50% of live members carry that category in their own payload
// (or ByUser / space default for non-work facets). Work-methodology facets do not inherit OriginSpace from members.
func reconcileMemberCategories(s *store.State, k *entry.Entry) {
	if k == nil {
		return
	}
	userCats := map[string]bool{}
	for _, c := range k.Categories {
		if c.By == entry.ByUser {
			if n := entry.CategoryOf(c.Name); n != "" {
				userCats[n] = true
			}
		}
	}
	ownCats := map[string]bool{}
	for _, n := range entry.PayloadCategories(k.Facet, k.PayloadTexts()...) {
		ownCats[n] = true
	}
	var liveMembers []*entry.Entry
	for _, id := range k.Members {
		if m := s.Entries[id]; m != nil && m.Live() {
			liveMembers = append(liveMembers, m)
		}
	}
	memberCatCounts := map[string]int{}
	memberSpaceCounts := map[string]int{}
	for _, m := range liveMembers {
		seen := map[string]bool{}
		for _, n := range entry.PayloadCategories(m.Facet, m.PayloadTexts()...) {
			seen[n] = true
		}
		for _, c := range m.Categories {
			n := entry.CategoryOf(c.Name)
			if n == "" || slices.Contains(m.CatsRemoved, n) {
				continue
			}
			if c.By == entry.ByUser || (!entry.IsWorkMethodFacet(k.Facet) && c.By == entry.BySpaceDefault) {
				seen[n] = true
			}
		}
		for n := range seen {
			memberCatCounts[n]++
		}
		if m.OriginSpace != "" {
			memberSpaceCounts[m.OriginSpace]++
		}
	}
	majority := func(count int) bool {
		return len(liveMembers) > 0 && count*2 >= len(liveMembers)
	}
	var next []entry.Category
	for _, name := range entry.CategoryNames {
		if userCats[name] {
			next = append(next, entry.Category{Name: name, By: entry.ByUser})
			continue
		}
		if slices.Contains(k.CatsRemoved, name) {
			continue
		}
		if ownCats[name] || majority(memberCatCounts[name]) {
			next = append(next, entry.Category{Name: name, By: entry.ByModel})
		}
	}
	k.Categories = next
	if k.Sensitive != "" {
		if n := entry.CategoryOf(k.Sensitive); n != "" && !userCats[n] && !ownCats[n] && !majority(memberCatCounts[n]) {
			k.Sensitive = ""
		}
	}
	if !entry.IsWorkMethodFacet(k.Facet) && k.OriginSpace == "" {
		for sp, cnt := range memberSpaceCounts {
			if majority(cnt) {
				k.OriginSpace = sp
				break
			}
		}
	}
}

// File puts an action under a class (or a self-reported entry, which is only counted: its text is never touched).
// Undo with Unfile.
func (c *Curator) File(actionID, classID, run string) error {
	s := c.St.S
	if s.Entries[actionID] == nil || s.Entries[classID] == nil {
		return fmt.Errorf("file %s under %s: no such entry", actionID, classID)
	}
	if s.Entries[actionID].Parent != "" && s.Entries[actionID].Parent != classID {
		c.detach(s.Entries[actionID], run)
	}
	a := c.mutateEntry(actionID)
	k := c.mutateEntry(classID)
	now := c.stamp()
	hadStandalone := slices.Contains(a.Flags, flagStandalone)
	a.Parent = classID
	a.Flags = deleteFuncNil(a.Flags, func(f string) bool { return f == flagStandalone })
	a.Updated = now

	prevCats := slices.Clone(k.Categories)
	prevSens, prevSpace := k.Sensitive, k.OriginSpace
	addedMember := false
	if !slices.Contains(k.Members, actionID) {
		k.Members = append(k.Members, actionID)
		addedMember = true
	}
	hadCounter := slices.Contains(k.Counters, actionID)
	k.Counters = deleteFuncNil(k.Counters, func(x string) bool { return x == actionID })
	reconcileMemberCategories(s, k)
	recountWithMode(s, k, c.applicabilityMergeMode())
	k.Updated = now

	ap := &entry.EventPatch{Parent: entry.StrPtr(classID)}
	if hadStandalone {
		ap.FlagsDel = []string{flagStandalone}
	}
	kp := &entry.EventPatch{Recount: true}
	if addedMember {
		kp.MembersAdd = []string{actionID}
	}
	if hadCounter {
		kp.CountersDel = []string{actionID}
	}
	if !slices.Equal(k.Categories, prevCats) {
		if len(k.Categories) == 0 {
			kp.CatsClear = true
		} else {
			kp.CatsSet = slices.Clone(k.Categories)
		}
	}
	if k.Sensitive != prevSens {
		kp.Sensitive = entry.StrPtr(k.Sensitive)
	}
	if k.OriginSpace != prevSpace {
		kp.OriginSpace = entry.StrPtr(k.OriginSpace)
	}
	c.commitPatchAt(entry.EvFile, a, classID, "", run, now, ap)
	c.commitPatchAt(entry.EvFile, k, actionID, "member", run, now, kp)
	return nil
}

// Counter keeps an action as a counter-example of a class: the same kind of situation, chosen the other way. It is
// kept apart and shown beside the class; it does not become a member.
func (c *Curator) Counter(actionID, classID, run string) error {
	s := c.St.S
	if s.Entries[actionID] == nil || s.Entries[classID] == nil {
		return fmt.Errorf("counter %s to %s: no such entry", actionID, classID)
	}
	hadParent := s.Entries[actionID].Parent != ""
	if hadParent {
		c.detach(s.Entries[actionID], run)
	}
	a := c.mutateEntry(actionID)
	k := c.mutateEntry(classID)
	now := c.stamp()
	flag := flagCounterOf + classID
	a.Flags = appendFlag(a.Flags, flag)
	a.Updated = now
	if !slices.Contains(k.Counters, actionID) {
		k.Counters = append(k.Counters, actionID)
	}
	recountWithMode(s, k, c.applicabilityMergeMode())
	k.Updated = now

	ap := &entry.EventPatch{FlagsAdd: []string{flag}}
	if hadParent {
		ap.Parent = entry.StrPtr("")
	}
	kp := &entry.EventPatch{CountersAdd: []string{actionID}, Recount: true}
	c.commitPatchAt(entry.EvCounter, a, classID, "", run, now, ap)
	c.commitPatchAt(entry.EvCounter, k, actionID, "counter", run, now, kp)
	return nil
}

// detach takes an action out of the class it is filed under.
func (c *Curator) detach(a *entry.Entry, run string) {
	parentID := a.Parent
	a = c.mutateEntryPtr(a)
	a.Parent = ""
	k := c.mutateEntry(parentID)
	if k == nil {
		return
	}
	now := c.stamp()
	k.Members = deleteFuncNil(k.Members, func(x string) bool { return x == a.ID })
	recountWithMode(c.St.S, k, c.applicabilityMergeMode())
	k.Updated = now
	c.commitPatchAt(entry.EvFile, k, a.ID, "unfiled", run, now, &entry.EventPatch{
		MembersDel: []string{a.ID},
		Recount:    true,
	})
}

// Unfile undoes a filing or a counter-example: the action stands alone again and is not filed automatically again.
func (c *Curator) Unfile(actionID, run string) error {
	s := c.St.S
	if s.Entries[actionID] == nil {
		return fmt.Errorf("no entry %s", actionID)
	}
	if s.Entries[actionID].Parent != "" {
		c.detach(s.Entries[actionID], run)
	}
	a := c.mutateEntry(actionID)
	for _, f := range a.Flags {
		if id, ok := cutPrefix(f, flagCounterOf); ok {
			if k := c.mutateEntry(id); k != nil {
				k.Counters = deleteFuncNil(k.Counters, func(x string) bool { return x == actionID })
				recountWithMode(s, k, c.applicabilityMergeMode())
				c.commitPatch(entry.EvCounter, k, actionID, "uncounted", run, &entry.EventPatch{
					CountersDel: []string{actionID},
					Recount:     true,
					KeepUpdated: true,
				})
			}
		}
	}
	now := c.stamp()
	a.Flags = deleteFuncNil(a.Flags, func(f string) bool { _, ok := cutPrefix(f, flagCounterOf); return ok })
	a.Flags = appendFlag(a.Flags, flagStandalone)
	a.Updated = now
	c.commitFullAt(entry.EvUser, a, "", "unfile", run, now)
	return nil
}

// Merge folds one entry into another of the same facet: members, counter-examples and evidence move over, the
// merged one is retired with MergedInto set. A pinned or user-edited entry is never merged away. Undo with Unmerge.
func (c *Curator) Merge(fromID, intoID, why, run string) error {
	if err := c.St.EnsureColdFor(fromID, intoID); err != nil {
		return err
	}
	s := c.St.S
	from, into := s.Entries[fromID], s.Entries[intoID]
	if from == nil || into == nil || fromID == intoID {
		return fmt.Errorf("merge %s into %s: no such entries", fromID, intoID)
	}
	if from.Facet != into.Facet {
		return fmt.Errorf("merge %s into %s: different facets", fromID, intoID)
	}
	if userTouched(from) {
		return fmt.Errorf("merge %s: the user's own entry is not merged away", fromID)
	}
	mode := c.applicabilityMergeMode()
	var onDec ApplicabilityMergeDecision
	var intoSnap, fromSnap *entry.Entry
	var shadowDec ApplicabilityMergeDecision
	var shadowScopedLev *entry.Leverage
	if mode == ApplicabilityMergeOn {
		onDec = DecideApplicabilityMerge(into, from, ApplicabilityMergeOptions{State: s})
		if !onDec.Merge {
			c.recordKeepSeparateSuggestion("curate_merge", c.today(), into.ID, []string{from.ID}, onDec.Reason, into, from)
			return fmt.Errorf("merge %s into %s: incompatible applicability (%s)", fromID, intoID, onDec.Reason)
		}
	} else if mode == ApplicabilityMergeShadow {
		intoSnap = into.Clone()
		fromSnap = from.Clone()
		shadowDec = DecideApplicabilityMerge(intoSnap, fromSnap, ApplicabilityMergeOptions{State: s})
		probe := &entry.Entry{}
		if into.Leverage != nil {
			lv := *into.Leverage
			probe.Leverage = &lv
		}
		probe.MergeLeverageScoped(from.Leverage)
		shadowScopedLev = probe.Leverage
	}

	from = c.mutateEntry(fromID)
	into = c.mutateEntry(intoID)

	prevScopes := slices.Clone(into.Scopes)
	prevCats := slices.Clone(into.Categories)
	prevSens, prevSpace := into.Sensitive, into.OriginSpace
	intoPatch := &entry.EventPatch{Recount: true}

	for _, id := range from.Members {
		if m := s.Entries[id]; m != nil && m.Parent == fromID {
			m = c.mutateEntry(id)
			m.Parent = intoID
			c.commitPatch(entry.EvFile, m, intoID, "moved", run, &entry.EventPatch{
				Parent:      entry.StrPtr(intoID),
				KeepUpdated: true,
			})
		}
		if !slices.Contains(into.Members, id) {
			into.Members = append(into.Members, id)
			intoPatch.MembersAdd = append(intoPatch.MembersAdd, id)
		}
	}
	for _, id := range from.Counters {
		if !slices.Contains(into.Counters, id) {
			into.Counters = append(into.Counters, id)
			intoPatch.CountersAdd = append(intoPatch.CountersAdd, id)
		}
	}
	intoParty := scopePartyOf(into)
	fromParty := scopePartyOf(from)
	needFullInto := false
	if from.Grain == entry.Action {
		var sigPatch *entry.EventPatch
		if mode == ApplicabilityMergeOn {
			sigPatch, needFullInto = c.mergeSightingDeltaWithDecision(into, from, from.First, false, onDec)
		} else {
			sigPatch = mergeSightingDeltaWithMode(c, into, from, from.First, false, mode, false)
		}
		into.Count = max(into.Count, len(occurrences(into)))
		intoPatch.EvAdd = sigPatch.EvAdd
		intoPatch.EvSet = sigPatch.EvSet
		intoPatch.EvClear = sigPatch.EvClear
		if into.Count > len(occurrences(into)) {
			intoPatch.Count = entry.IntPtr(into.Count)
		}
		intoPatch.First = sigPatch.First
		intoPatch.Last = sigPatch.Last
		intoPatch.Leverage = sigPatch.Leverage
		intoPatch.Tagged = sigPatch.Tagged
		intoPatch.FlagsAdd, intoPatch.FlagsDel = mergePatchFlagDeltas(intoPatch.FlagsAdd, intoPatch.FlagsDel, sigPatch.FlagsAdd, sigPatch.FlagsDel)
	} else if mode == ApplicabilityMergeOn {
		// Class/Abstract entries with members must not copy member evidence onto
		// the parent entry; apply non-evidence decision fields cleanly.
		if strings.TrimSpace(into.Choice) == "" && strings.TrimSpace(from.Choice) != "" {
			into.Choice = from.Choice
			needFullInto = true
		}
		if strings.TrimSpace(into.Why) == "" && strings.TrimSpace(from.Why) != "" {
			into.Why = from.Why
			needFullInto = true
		}
		if !validTimeEqual(into.Vt, onDec.MergedVt) {
			into.Vt = cloneValidTime(onDec.MergedVt)
			needFullInto = true
		}
		if into.Seed != nil && (onDec.MergedVt == nil || strings.TrimSpace(onDec.MergedVt.F) == "") && into.Seed.Effective != "" {
			into.Seed.Effective = ""
			needFullInto = true
		}
		prevLev := into.Leverage
		if prevLev != nil {
			lv := *prevLev
			prevLev = &lv
		}
		into.MergeLeverageScoped(from.Leverage)
		if into.Leverage != nil {
			into.Leverage.Reach = onDec.MergedReach
			into.Leverage.Horizon = onDec.MergedHorizon
		} else if onDec.MergedReach != "" || onDec.MergedHorizon != "" {
			into.Leverage = &entry.Leverage{Reach: onDec.MergedReach, Horizon: onDec.MergedHorizon}
		}
		if !leverageEqual(into.Leverage, prevLev) && into.Leverage != nil {
			lv := *into.Leverage
			intoPatch.Leverage = &lv
		}
	}
	if mode == ApplicabilityMergeOn {
		if add, del := applyInheritedAppliesFlags(into, onDec.MergedFlags...); len(add) > 0 || len(del) > 0 {
			intoPatch.FlagsAdd, intoPatch.FlagsDel = mergePatchFlagDeltas(intoPatch.FlagsAdd, intoPatch.FlagsDel, add, del)
		}
		into.Scopes = slices.Clone(onDec.MergedScopes)
		into.ScopeDefaulted = onDec.MergedScopeDefaulted
	} else {
		if mode == ApplicabilityMergeShadow {
			if approved := approvedShadowFlags(shadowDec); len(approved) > 0 {
				if add, del := applyInheritedAppliesFlags(into, approved...); len(add) > 0 || len(del) > 0 {
					intoPatch.FlagsAdd, intoPatch.FlagsDel = mergePatchFlagDeltas(intoPatch.FlagsAdd, intoPatch.FlagsDel, add, del)
				}
			}
		}
		into.Scopes, into.ScopeDefaulted = accumulateScopesWithDefaulted(intoParty, fromParty)
		if mode == ApplicabilityMergeShadow {
			scopedScopes := shadowDec.MergedScopes
			if !shadowDec.Merge {
				scopedScopes, _ = accumulateScopesScoped(intoParty, fromParty)
			}
			c.recordShadowDecisionEvent(run, into.ID, intoSnap, fromSnap, shadowDec, into.Scopes, scopedScopes, into.Leverage, shadowScopedLev)
		}
	}
	if len(into.Members) > 0 {
		reconcileMemberCategories(s, into)
	} else {
		into.MergeCategories(from)
	}
	for _, id := range sortedKeys(s.Entries) { // an abstract entry resting on the merged class rests on the kept one
		if x := s.Entries[id]; x.Grain == entry.Abstract && slices.Contains(x.Members, fromID) {
			x = c.mutateEntry(id)
			x.Members = deleteFuncNil(x.Members, func(m string) bool { return m == fromID })
			var add []string
			if !slices.Contains(x.Members, intoID) {
				x.Members = append(x.Members, intoID)
				add = []string{intoID}
			}
			c.commitPatch(entry.EvMerge, x, intoID, "member merged", run, &entry.EventPatch{
				MembersDel:  []string{fromID},
				MembersAdd:  add,
				KeepUpdated: true,
			})
		}
	}
	recountWithMode(s, into, mode)
	if !slices.Equal(into.Scopes, prevScopes) {
		if len(into.Scopes) == 0 {
			intoPatch.ScopesClear = true
		} else {
			intoPatch.ScopesSet = slices.Clone(into.Scopes)
		}
	}
	if !slices.Equal(into.Categories, prevCats) {
		if len(into.Categories) == 0 {
			intoPatch.CatsClear = true
		} else {
			intoPatch.CatsSet = slices.Clone(into.Categories)
		}
	}
	if into.Sensitive != prevSens {
		intoPatch.Sensitive = entry.StrPtr(into.Sensitive)
	}
	if into.OriginSpace != prevSpace {
		intoPatch.OriginSpace = entry.StrPtr(into.OriginSpace)
	}

	now := c.stamp()
	into.Updated = now
	prevStatus := from.Status
	mergedFlag := flagMergedStatus + string(prevStatus)
	from.MergedInto, from.Updated = intoID, now
	from.Flags = appendFlag(from.Flags, mergedFlag)
	from.Status, from.StatusAt = entry.Retired, now

	fromPatch := &entry.EventPatch{
		MergedInto: entry.StrPtr(intoID),
		PrevStatus: string(prevStatus),
		Status:     entry.StatusPtr(entry.Retired),
		StatusAt:   entry.StrPtr(now),
		FlagsAdd:   []string{mergedFlag},
	}
	c.commitPatchAt(entry.EvMerge, from, intoID, why, run, now, fromPatch)
	if needFullInto {
		c.commitFullAt(entry.EvMerge, into, fromID, "kept", run, now)
	} else {
		c.commitPatchAt(entry.EvMerge, into, fromID, "kept", run, now, intoPatch)
	}
	return nil
}

// Unmerge undoes a merge: the entry is live again with the members it had (those still filed under the other).
// If the retired merged entry was archived to archive/entries-cold.jsonl, it is transparently restored on demand.
func (c *Curator) Unmerge(id, run string) error {
	if err := c.St.EnsureColdFor(id); err != nil {
		return err
	}
	if e := c.St.S.Entries[id]; e != nil {
		if err := c.St.EnsureColdFor(e.MergedInto); err != nil {
			return err
		}
	}
	s := c.St.S
	e := s.Entries[id]
	if e == nil {
		if restored, err := c.St.RestoreColdEntry(id); err == nil && restored != nil {
			e = restored
		}
	}
	if e == nil || e.MergedInto == "" {
		return fmt.Errorf("%s was not merged", id)
	}
	e = c.mutateEntry(id)
	if into := s.Entries[e.MergedInto]; into != nil {
		into = c.mutateEntry(into.ID)
		var delMembers, delCounters []string
		for _, x := range into.Members {
			if slices.Contains(e.Members, x) {
				delMembers = append(delMembers, x)
			}
		}
		for _, x := range into.Counters {
			if slices.Contains(e.Counters, x) {
				delCounters = append(delCounters, x)
			}
		}
		into.Members = deleteFuncNil(into.Members, func(x string) bool { return slices.Contains(e.Members, x) })
		into.Counters = deleteFuncNil(into.Counters, func(x string) bool { return slices.Contains(e.Counters, x) })
		for _, m := range e.Members {
			if x := s.Entries[m]; x != nil && x.Parent == into.ID {
				x = c.mutateEntry(m)
				x.Parent = id
				c.commitPatch(entry.EvFile, x, id, "moved back", run, &entry.EventPatch{
					Parent:      entry.StrPtr(id),
					KeepUpdated: true,
				})
			}
		}
		recountWithMode(s, into, c.applicabilityMergeMode())
		c.commitPatch(entry.EvMerge, into, id, "unmerged", run, &entry.EventPatch{
			MembersDel:  delMembers,
			CountersDel: delCounters,
			Recount:     true,
			KeepUpdated: true,
		})
	}
	e.MergedInto = ""
	e.Status = entry.Candidate
	var delFlags []string
	for _, f := range e.Flags {
		if st, ok := cutPrefix(f, flagMergedStatus); ok {
			e.Status = entry.Status(st)
			delFlags = append(delFlags, f)
		}
	}
	e.Flags = deleteFuncNil(e.Flags, func(f string) bool { _, ok := cutPrefix(f, flagMergedStatus); return ok })
	e.Flags = appendFlag(e.Flags, flagNoAutoMerge)
	recountWithMode(s, e, c.applicabilityMergeMode())
	now := c.stamp()
	e.Updated = now
	c.commitPatchAt(entry.EvMerge, e, "", "unmerged", run, now, &entry.EventPatch{
		MergedInto: entry.StrPtr(""),
		Status:     entry.StatusPtr(e.Status),
		FlagsDel:   delFlags,
		FlagsAdd:   []string{flagNoAutoMerge},
		Recount:    true,
	})
	return nil
}

// Invalidate marks an entry no longer true from day on (newer evidence says otherwise, 5.4, 5.5): ValidTo is set and
// the entry is kept, with the newer entry recorded, never deleted.
func (c *Curator) Invalidate(oldID, newerID, day, run string) error {
	s := c.St.S
	old := s.Entries[oldID]
	if old == nil {
		return fmt.Errorf("no entry %s", oldID)
	}
	if old.Pinned || old.User != nil {
		return fmt.Errorf("%s is the user's: not invalidated by the curator", oldID)
	}
	old = c.mutateEntry(oldID)
	now := c.stamp()
	patch := &entry.EventPatch{
		ValidTo:  entry.StrPtr(day),
		FlagsAdd: []string{flagSupersededBy + newerID},
	}
	if old.ValidFrom == "" {
		old.ValidFrom = old.First
		patch.ValidFrom = entry.StrPtr(old.ValidFrom)
	}
	old.ValidTo = day
	old.Flags = appendFlag(old.Flags, flagSupersededBy+newerID)
	old.Updated = now
	if n := s.Entries[newerID]; n != nil && n.ValidFrom == "" {
		n = c.mutateEntry(newerID)
		n.ValidFrom = day
		c.commitPatchAt(entry.EvObserve, n, "", "valid_from", run, now, &entry.EventPatch{
			ValidFrom:   entry.StrPtr(day),
			KeepUpdated: true,
		})
	}
	c.commitPatchAt(entry.EvInvalid, old, newerID, "", run, now, patch)
	return nil
}

// create adds a class or abstract entry made by consolidation.
func (c *Curator) create(e *entry.Entry, run string) *entry.Entry {
	s := c.St.S
	if e.Origin == "" {
		e.Origin = entry.Behavior
	}
	e.ID = EntryID(e.Facet, e.Grain, e.Text, e.Person)
	if old := s.Entries[e.ID]; old != nil {
		return old
	}
	if e.Status == "" {
		e.Status = entry.Candidate
	}
	now := c.stamp()
	e.Updated = now
	c.putNewEntry(e)
	recountWithMode(s, e, c.applicabilityMergeMode())
	c.commitFullAt(entry.EvCreate, e, "", "", run, now)
	return e
}

// userTouched: the user genuinely authored, edited, pinned, deleted or confirmed it (T0), or imported it as a Seed.
// S6 assistant notes (OriginAssistantNote / legacy Handwritten) no longer hold userTouched privilege (0.4.0 §1.2, §2).
func userTouched(e *entry.Entry) bool {
	return entry.IsTrueUserOwned(e) || e.Deleted || userConfirmed(e) || e.Origin == entry.Seed
}

// Flags consolidation sets.
const (
	flagStandalone   = "standalone"     // looked at: no class to file it under (a one-off), or the user unfiled it
	flagCounterOf    = "counter_of:"    // the class it went against
	flagMergedStatus = "merged_status:" // the status it had before it was merged (Unmerge restores it)
	flagNoAutoMerge  = "no_auto_merge"  // the user undid a merge: not merged automatically again
	flagSupersededBy = "superseded_by:" // newer evidence replaced it
	flagAutoMerged   = "auto_merged"    // a new class the hard check filed under an existing one of the same name
	flagLegacy       = "legacy:"        // migrated from the judgement layer (id of the judgement, pattern, trait or rule)
	flagImpactNone   = "impact_none:"   // the weekly review found no moment it changes (basis hash)
	flagImpactOK     = "impact_ok:"     // the weekly review found one (basis hash)
	flagRelationOff  = "relation_off:"  // a relation retired by the weekly clean-up (reason)
)

func appendFlag(fs []string, f string) []string {
	if slices.Contains(fs, f) {
		return fs
	}
	return append(fs, f)
}

func cutPrefix(s, p string) (string, bool) {
	if len(s) >= len(p) && s[:len(p)] == p {
		return s[len(p):], true
	}
	return "", false
}

// User acts on an entry (the page): edit, pin, unpin, delete, restore, right, wrong, unsure.
const (
	ActEdit    = "edit"
	ActPin     = "pin"
	ActUnpin   = "unpin"
	ActDelete  = "delete"
	ActRestore = "restore"
	ActRight   = "right"
	ActWrong   = "wrong"
	ActUnsure  = "unsure"
	// ActCatAdd and ActCatRemove tag or untag a category (the value); only the user may take one off.
	ActCatAdd    = "cat_add"
	ActCatRemove = "cat_remove"
)

// sameTextGroupEntryIDs returns id followed by any kept-separate sibling IDs
// sharing the same canonical group ID (faulting in any cold siblings when
// present). When no siblings exist, it returns []string{id}.
func (c *Curator) sameTextGroupEntryIDs(id string) []string {
	if c == nil || c.St == nil || c.St.S == nil || id == "" {
		return nil
	}
	grp := SameTextGroupID(id)
	if c.St.HasColdTier() && !c.St.ColdLoaded() {
		for n := 0; ; n++ {
			cid := SiblingEntryID(grp, n)
			if c.St.S.Entries[cid] != nil {
				continue
			}
			cold, ok, err := c.St.LookupColdOnly(cid)
			if err != nil || !ok || cold == nil {
				break
			}
			_ = c.St.EnsureColdFor(cid)
		}
	}
	var siblings []string
	for oid := range c.St.S.Entries {
		if oid != id && SameTextGroupID(oid) == grp {
			siblings = append(siblings, oid)
		}
	}
	sort.Strings(siblings)
	out := make([]string, 0, 1+len(siblings))
	if c.St.S.Entries[id] != nil {
		out = append(out, id)
	}
	out = append(out, siblings...)
	return out
}

// UserAct applies the user's change to an entry (and to all kept-separate
// siblings in its same-text group). Call it with the store's lock held. A
// hand-written entry's text is the assistant's memory file: the user edits it
// there, not here.
func (c *Curator) UserAct(id, act, value string) error {
	if err := c.St.EnsureColdFor(id); err != nil {
		return err
	}
	s := c.St.S
	if s.Entries[id] == nil {
		return fmt.Errorf("no entry %s", id)
	}
	now := c.stamp()
	applyOne := func(targetID string, primary bool) error {
		e := c.mutateEntry(targetID)
		switch act {
		case ActEdit:
			e.User = &entry.UserEdit{Text: value, At: now}
		case ActPin:
			e.Pinned = true
		case ActUnpin:
			e.Pinned = false
		case ActDelete:
			e.Deleted = true
			if !tombstoned(s, e.Facet, e.Text, e.Person) {
				s.Tombstones = append(s.Tombstones, entry.Tombstone{Facet: e.Facet, Key: tombKey(e.Person, e.Text), Text: e.Text, At: now})
			}
		case ActRestore:
			e.Deleted = false
			key := tombKey(e.Person, e.Text)
			s.Tombstones = slices.DeleteFunc(s.Tombstones, func(t entry.Tombstone) bool { return t.Facet == e.Facet && t.Key == key })
		case ActRight, ActWrong, ActUnsure:
			e.Verdicts = append(e.Verdicts, entry.Verdict{Mark: act, At: now, By: "user", Note: value})
		case ActCatAdd:
			if !e.AddCategory(value, entry.ByUser) {
				if primary {
					return fmt.Errorf("%s: category %q not added", targetID, value)
				}
				return nil
			}
		case ActCatRemove:
			if !e.RemoveCategory(value, entry.ByUser) {
				if primary {
					return fmt.Errorf("%s: category %q not on it", targetID, value)
				}
				return nil
			}
		default:
			return fmt.Errorf("unknown action %q", act)
		}
		e.Updated = now
		c.commitFullAt(entry.EvUser, e, "", act, "", now)
		return nil
	}
	groupIDs := c.sameTextGroupEntryIDs(id)
	for i, tid := range groupIDs {
		if err := applyOne(tid, i == 0); err != nil {
			return err
		}
	}
	return nil
}

// MarkWrongBy marks an entry (and all kept-separate siblings in its same-text
// group) wrong on behalf of the assistant or an agent (enkeep_mark_wrong,
// 0.2.0-beta.37): the same verdict as the user's "不对" on the page, recorded
// with who gave it (by: "assistant") and why, without a card on the user's
// phone. It takes the entry out of every exit and keeps it as a counter-example;
// the user can mark it right on the page to bring it back. Call it with the
// store's lock held.
func (c *Curator) MarkWrongBy(id, by, note string) (*entry.Entry, error) {
	if err := c.St.EnsureColdFor(id); err != nil {
		return nil, err
	}
	e := c.St.S.Entries[id]
	if e == nil {
		return nil, fmt.Errorf("no entry %s", id)
	}
	now := c.stamp()
	for _, tid := range c.sameTextGroupEntryIDs(id) {
		cur := c.St.S.Entries[tid]
		if cur == nil {
			continue
		}
		if n := len(cur.Verdicts); n > 0 && cur.Verdicts[n-1].Mark == ActWrong {
			continue
		}
		cur = c.mutateEntry(tid)
		cur.Verdicts = append(cur.Verdicts, entry.Verdict{Mark: ActWrong, At: now, By: by, Note: note})
		cur.Updated = now
		c.commitFullAt(entry.EvUser, cur, "", ActWrong+" by "+by, "", now)
	}
	return c.St.S.Entries[id], nil
}

// EntriesOf lists a facet's live entries (keep may narrow them), ordered as every view and exit orders them:
// count × source kinds, then last seen, then id.
func EntriesOf(s *store.State, f entry.Facet, keep func(*entry.Entry) bool) []*entry.Entry {
	var out []*entry.Entry
	for _, e := range s.Entries {
		if e.Facet == f && e.Live() && (keep == nil || keep(e)) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		wi, wj := out[i].Count*max(1, len(out[i].Kinds)), out[j].Count*max(1, len(out[j].Kinds))
		if wi != wj {
			return wi > wj
		}
		if out[i].Last != out[j].Last {
			return out[i].Last > out[j].Last
		}
		return out[i].ID < out[j].ID
	})
	return out
}
