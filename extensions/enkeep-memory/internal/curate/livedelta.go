package curate

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// MarkWrongLiveDelta durably records a mark_wrong tombstone in live-delta.jsonl WITHOUT acquiring
// c.runMu or c.St.Lock(), making extension local exits suppress the target and its lineage immediately
// (< 1s) even while Daily/Weekly holds runMu (v0.7 D8).
func (c *Curator) MarkWrongLiveDelta(ids []string, markedBy, reason string, lineages ...entry.LineageTombstone) (store.LiveDeltaEvent, error) {
	return c.appendTombstoneLiveDelta(store.LiveDeltaMarkWrong, ids, markedBy, reason, lineages...)
}

// RestoreLiveDelta durably records a symmetric restore event in live-delta.jsonl WITHOUT acquiring
// c.runMu or c.St.Lock(), clearing any prior mark_wrong tombstone for the same lineage (v0.7 D8).
func (c *Curator) RestoreLiveDelta(ids []string, by, reason string, lineages ...entry.LineageTombstone) (store.LiveDeltaEvent, error) {
	return c.appendTombstoneLiveDelta(store.LiveDeltaRestore, ids, by, reason, lineages...)
}

func (c *Curator) appendTombstoneLiveDelta(kind store.LiveDeltaKind, ids []string, by, reason string, lineages ...entry.LineageTombstone) (store.LiveDeltaEvent, error) {
	if c == nil || c.St == nil {
		return store.LiveDeltaEvent{}, nil
	}
	now := c.now().UTC().Format(time.RFC3339)
	day := c.now().In(c.loc()).Format("2006-01-02")
	var (
		targetIDs []string
		evIDs     []string
		ledgerRef string
		textFP    string
	)
	addTarget := func(raw string) {
		id := stripLiveDeltaPrefix(raw)
		if id != "" && !slices.Contains(targetIDs, id) {
			targetIDs = append(targetIDs, id)
		}
	}
	addEv := func(raw string) {
		id := stripLiveDeltaPrefix(raw)
		if id != "" && !slices.Contains(evIDs, id) {
			evIDs = append(evIDs, id)
		}
	}
	for _, raw := range ids {
		addTarget(raw)
	}
	for _, ts := range lineages {
		ts = ts.Canonical()
		if ledgerRef == "" && ts.LedgerRef != "" {
			ledgerRef = ts.LedgerRef
		}
		for _, eid := range ts.EvidenceIDs {
			addEv(eid)
		}
		if textFP == "" && ts.TextFingerprint != "" {
			textFP = ts.TextFingerprint
		}
	}
	// Enrich lineage lock-free from the latest published snapshot (plus any un-drained LiveDelta) when available.
	if snap := c.Live.Snapshot(); snap != nil && snap.State != nil {
		eff, _, _ := c.EffectiveState(snap.State)
		if eff != nil {
			for _, id := range targetIDs {
				if e := eff.Entries[id]; e != nil {
					addEv(e.ID)
					for _, mid := range e.Members {
						addEv(mid)
					}
					if ledgerRef == "" && strings.TrimSpace(e.LedgerRef) != "" {
						ledgerRef = strings.TrimSpace(e.LedgerRef)
					}
					if textFP == "" && strings.TrimSpace(e.Text) != "" {
						textFP = e.Text
					}
				}
			}
		}
	}
	if by = strings.TrimSpace(by); by == "" {
		if kind == store.LiveDeltaRestore {
			by = "user"
		} else {
			by = "assistant"
		}
	}
	ev := store.LiveDeltaEvent{
		Kind:            kind,
		At:              now,
		Day:             day,
		TargetIDs:       targetIDs,
		LedgerRef:       ledgerRef,
		EvidenceIDs:     entry.NormalizeLineageIDs(evIDs),
		TextFingerprint: strings.TrimSpace(textFP),
		MarkedBy:        by,
		Reason:          strings.TrimSpace(reason),
	}
	appended, _, err := c.St.LiveDelta().Append(ev)
	if err != nil {
		return store.LiveDeltaEvent{}, err
	}
	if fn := c.liveDeltaChangeHook(); fn != nil {
		fn()
	}
	return appended, nil
}

// EffectiveState overlays any un-drained LiveDelta events onto immutable snapshot base without acquiring
// c.runMu or c.St.Lock(). Returns (effectiveState, addedTombstones, restoredTombstones).
func (c *Curator) EffectiveState(base *store.State) (*store.State, []entry.LineageTombstone, []entry.LineageTombstone) {
	if c == nil || c.St == nil || base == nil {
		return base, nil, nil
	}
	return c.St.LiveDelta().OverlayState(base)
}

// isTombstonedByLiveDelta performs an O(1) lock-free check against un-drained LiveDelta tombstones
// so concurrent Daily/Weekly writes (c.Observe) never resurrect or count an entry marked wrong while running.
func (c *Curator) isTombstonedByLiveDelta(e *entry.Entry, id string) bool {
	if c == nil || c.St == nil {
		return false
	}
	snap := c.St.LiveDelta().Snapshot()
	if snap == nil || len(snap.ActiveTombstones) == 0 {
		return false
	}
	return store.IsEntrySuppressedByTombstones(e, id, snap.ActiveTombstones)
}

// drainLiveDeltaLocked drains all pending LiveDelta events (up to maxSeq) into primary state c.St.S
// in strict sequence order, checking EventID idempotency (c.St.S.AppliedLiveDelta) and tombstones so
// already-applied events are skipped with 0 duplicate counts and wrong-marked entries can never resurrect.
//
// Caller MUST hold c.runMu AND c.St.Lock().
// Caller MUST NOT truncate LiveDelta before calling c.St.Save() and c.Publish(); call
// truncateLiveDeltaAfterPublish(drainSeq) strictly AFTER Publish().
func (c *Curator) drainLiveDeltaLocked() (drainSeq uint64, applied int, err error) {
	if c == nil || c.St == nil || c.St.S == nil {
		return 0, 0, nil
	}
	ld := c.St.LiveDelta()
	events, maxSeq := ld.PendingUpTo()
	if len(events) == 0 {
		return 0, 0, nil
	}
	if c.St.S.AppliedLiveDelta == nil {
		c.St.S.AppliedLiveDelta = map[string]string{}
	}
	if err := c.liveDeltaColdLocked(events); err != nil {
		return 0, 0, err
	}

	// Track active tombstones dynamically in exact sequence order within this drain batch so
	// mark_wrong followed by fast_observe never resurrects, while mark_wrong followed by restore allows it.
	var activeTS []entry.LineageTombstone
	for _, ev := range events {
		if c.St.S.AppliedLiveDelta[ev.EventID] != "" {
			// Already drained and persisted to state.json before a crash: skip idempotently!
			continue
		}
		switch ev.Kind {
		case store.LiveDeltaMarkWrong:
			ts := ev.LineageTombstone()
			if !ts.Empty() {
				activeTS = append(activeTS, ts)
			}
			c.applyLiveDeltaMarkWrongLocked(ev)
			applied++

		case store.LiveDeltaRestore:
			ts := ev.LineageTombstone()
			if !ts.Empty() {
				activeTS = slices.DeleteFunc(activeTS, func(existing entry.LineageTombstone) bool {
					return existing.MatchesLineage(ts.LedgerRef, ts.EvidenceIDs) ||
						(ts.TextFingerprint != "" && existing.TextFingerprint != "" && norm.Q(existing.TextFingerprint) == norm.Q(ts.TextFingerprint))
				})
			}
			c.applyLiveDeltaRestoreLocked(ev)
			applied++

		case store.LiveDeltaFastObserve:
			if c.applyLiveDeltaFastObserveLocked(ev, activeTS) {
				applied++
			} else {
				// Still count as processed so its EventID is recorded and won't be retried forever.
				applied++
			}

		case store.LiveDeltaFastSeen:
			if len(ev.FastSeen) > 0 {
				if c.St.S.FastSeen == nil {
					c.St.S.FastSeen = map[string]int{}
				}
				if ev.Day != "" {
					for k := range c.St.S.FastSeen {
						if !strings.HasSuffix(k, "@"+ev.Day) && strings.Contains(k, "@") {
							delete(c.St.S.FastSeen, k)
						}
					}
				}
				for k, v := range ev.FastSeen {
					if v > c.St.S.FastSeen[k] {
						c.St.S.FastSeen[k] = v
					}
				}
				applied++
			}

		case store.LiveDeltaFastCueStat:
			if ev.CueDay != "" {
				c.St.S.FastCueTelemetry = store.RecordFastCueDayStats(
					c.St.S.FastCueTelemetry,
					ev.CueDay,
					ev.CueHits,
					ev.ObsKept,
					ev.ExpandedCueHits,
					ev.ExpandedObsKept,
				)
				store.PruneFastCueTelemetry(c.St.S.FastCueTelemetry, ev.CueDay)
				applied++
			}
		}

		at := ev.At
		if at == "" {
			at = c.now().UTC().Format(time.RFC3339)
		}
		c.St.S.AppliedLiveDelta[ev.EventID] = at
	}
	store.PruneAppliedLiveDelta(c.St.S.AppliedLiveDelta)
	return maxSeq, applied, nil
}

// liveDeltaColdLocked faults in ONLY the specific cold entries referenced by pending LiveDelta events
// (never loading the whole cold tier). Observe handles cold exact-id hits via LookupColdOnly as well.
func (c *Curator) liveDeltaColdLocked(events []store.LiveDeltaEvent) error {
	if !c.St.HasColdTier() || c.St.ColdLoaded() {
		return nil
	}
	ids := map[string]bool{}
	for _, ev := range events {
		if c.St.S.AppliedLiveDelta[ev.EventID] != "" {
			continue
		}
		switch ev.Kind {
		case store.LiveDeltaFastObserve:
			if ev.Entry != nil {
				id := ev.Entry.ID
				if id == "" {
					g := ev.Entry.Grain
					if g == "" {
						g = entry.Action
					}
					id = EntryID(ev.Entry.Facet, g, ev.Entry.Text, ev.Entry.Person)
				}
				if id != "" && c.St.S.Entries[id] == nil {
					ids[id] = true
				}
			}
		case store.LiveDeltaMarkWrong, store.LiveDeltaRestore:
			for _, id := range append(slices.Clone(ev.TargetIDs), ev.EvidenceIDs...) {
				if id = stripLiveDeltaPrefix(id); id != "" && c.St.S.Entries[id] == nil {
					ids[id] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := c.St.FaultInBatch(ids)
	return err
}

func (c *Curator) applyLiveDeltaMarkWrongLocked(ev store.LiveDeltaEvent) {
	by := strings.TrimSpace(ev.MarkedBy)
	if by == "" {
		by = "assistant"
	}
	seenIDs := map[string]bool{}
	markEntry := func(id string) {
		id = stripLiveDeltaPrefix(id)
		if id == "" || seenIDs[id] {
			return
		}
		seenIDs[id] = true
		if c.St.S.Entries[id] != nil {
			_, _ = c.MarkWrongBy(id, by, ev.Reason)
		}
	}
	for _, rawID := range ev.TargetIDs {
		markEntry(rawID)
	}
	for _, rawID := range ev.EvidenceIDs {
		markEntry(rawID)
	}
	if ref := strings.TrimSpace(ev.LedgerRef); ref != "" {
		for id, e := range c.St.S.Entries {
			if e != nil && strings.TrimSpace(e.LedgerRef) == ref {
				markEntry(id)
			}
		}
	}
	if fn := c.liveDeltaTombstoneHook(); fn != nil {
		fn(ev)
	} else if c.St.Dir != "" && !c.St.NoEvents {
		// Standalone curator (without app wrapper): still persist shared lineage tombstone to ledger-state.json.
		ts := ev.LineageTombstone()
		if !ts.Empty() {
			ls := c.loadLedger()
			day := ev.Day
			if day == "" {
				day = c.today()
			}
			ls.RetireByLineage(ts.LedgerRef, ts.EvidenceIDs, ev.TextFingerprint, by, day, ev.Reason)
			c.saveLedger(ls, false)
		}
	}
}

func (c *Curator) applyLiveDeltaRestoreLocked(ev store.LiveDeltaEvent) {
	by := strings.TrimSpace(ev.MarkedBy)
	if by == "" {
		by = "user"
	}
	now := ev.At
	if now == "" {
		now = c.stamp()
	}
	seenIDs := map[string]bool{}
	restoreOne := func(id string) {
		if id == "" || seenIDs[id] {
			return
		}
		seenIDs[id] = true
		e := c.St.S.Entries[id]
		if e == nil {
			return
		}
		changed := false
		if e.Deleted {
			e = c.mutateEntry(id)
			e.Deleted = false
			key := tombKey(e.Person, e.Text)
			c.St.S.Tombstones = slices.DeleteFunc(c.St.S.Tombstones, func(t entry.Tombstone) bool {
				return t.Facet == e.Facet && t.Key == key
			})
			changed = true
		}
		if n := len(e.Verdicts); n > 0 && e.Verdicts[n-1].Mark == ActWrong {
			e = c.mutateEntry(id)
			e.Verdicts = append(e.Verdicts, entry.Verdict{Mark: ActRight, At: now, By: by, Note: ev.Reason})
			changed = true
		}
		if changed {
			e.Updated = now
			c.commitFullAt(entry.EvUser, e, "", ActRestore+" by "+by, "", now)
		}
	}
	restoreEntry := func(id string) {
		id = stripLiveDeltaPrefix(id)
		if id == "" {
			return
		}
		for _, gid := range c.sameTextGroupEntryIDs(id) {
			restoreOne(gid)
		}
	}
	for _, rawID := range ev.TargetIDs {
		restoreEntry(rawID)
	}
	for _, rawID := range ev.EvidenceIDs {
		restoreEntry(rawID)
	}
	if ref := strings.TrimSpace(ev.LedgerRef); ref != "" {
		for id, e := range c.St.S.Entries {
			if e != nil && strings.TrimSpace(e.LedgerRef) == ref {
				restoreEntry(id)
			}
		}
	}
	if fn := c.liveDeltaRestoreHook(); fn != nil {
		fn(ev)
	} else if c.St.Dir != "" && !c.St.NoEvents {
		ts := ev.LineageTombstone()
		if !ts.Empty() {
			ls := c.loadLedger()
			if ls.RemoveLineageTombstone(ts.LedgerRef, ts.EvidenceIDs) > 0 {
				c.saveLedger(ls, false)
			}
		}
	}
}

func (c *Curator) applyLiveDeltaFastObserveLocked(ev store.LiveDeltaEvent, activeTS []entry.LineageTombstone) bool {
	if ev.Entry == nil {
		return false
	}
	cand := ev.Entry.Clone()
	id := cand.ID
	if id == "" {
		id = EntryID(cand.Facet, cand.Grain, cand.Text, cand.Person)
		cand.ID = id
	}
	// Strictly check tombstones before writing so a marked-wrong or deleted entry NEVER resurrects.
	if store.IsEntrySuppressedByTombstones(cand, id, activeTS) {
		return false
	}
	if tombstoned(c.St.S, cand.Facet, cand.Text, cand.Person) {
		return false
	}
	if existing := c.St.S.Entries[id]; existing != nil && (existing.Deleted || !existing.Live()) {
		return false
	}
	// Temporarily call observeIntoPrimary bypassing live-delta tombstone re-check ONLY for events already
	// ordered ahead of a later mark_wrong in this drain; any active tombstone from earlier events was checked above.
	obsID := c.observePrimaryLocked(cand, ev.RunID, false)
	if obsID == "" {
		return false
	}
	merged := c.St.S.Entries[obsID]
	if merged == nil || merged.Deleted || !merged.Live() {
		return false
	}
	// Propagate durable flag and Band 0 fast_hot marker (strictly re-checking Band 0 secondary gate).
	needMut := false
	if entry.IsDurableEntry(cand) && !entry.IsDurableEntry(merged) {
		needMut = true
	}
	wantHot := ev.FastHot && ev.Day != "" && entry.KindOf(merged) == entry.KindRules
	if needMut || wantHot {
		merged = c.mutateEntry(obsID)
		if entry.IsDurableEntry(cand) && !entry.IsDurableEntry(merged) {
			merged.Flags = append(merged.Flags, flagDurable)
		}
		if wantHot && entry.PassesBand0SecondaryGate(merged) {
			entry.SetFastHot(merged, ev.Day)
		}
	}
	return true
}

// truncateLiveDeltaAfterPublish atomically truncates live-delta.jsonl through drainSeq strictly AFTER
// primary state Save() and Publish(). Honors LiveDeltaBeforeTruncateHook for crash-replay testing.
func (c *Curator) truncateLiveDeltaAfterPublish(drainSeq uint64) error {
	if c == nil || c.St == nil || drainSeq == 0 {
		return nil
	}
	if c.LiveDeltaBeforeTruncateHook != nil {
		if err := c.LiveDeltaBeforeTruncateHook(drainSeq); err != nil {
			return err
		}
	}
	_, err := c.St.LiveDelta().TruncateThrough(drainSeq)
	if err == nil {
		if fn := c.liveDeltaChangeHook(); fn != nil {
			fn()
		}
	}
	return err
}

// DrainLiveDeltaLocked exposes drainLiveDeltaLocked for callers already holding c.runMu and c.St.Lock().
func (c *Curator) DrainLiveDeltaLocked() (drainSeq uint64, applied int, err error) {
	return c.drainLiveDeltaLocked()
}

// TruncateLiveDeltaAfterPublish exposes truncateLiveDeltaAfterPublish for callers strictly after Save()+Publish().
func (c *Curator) TruncateLiveDeltaAfterPublish(drainSeq uint64) error {
	return c.truncateLiveDeltaAfterPublish(drainSeq)
}

// DrainAndCommitLiveDeltaLocked runs the strict v0.7 D8 commit sequence while holding c.runMu and c.St.Lock():
// 1) Drain LiveDelta -> 2) Save primary state -> 3) Publish snapshot -> 4) Truncate LiveDelta through drainSeq.
func (c *Curator) DrainAndCommitLiveDeltaLocked(priorDrainSeq uint64) error {
	endSeq, _, err := c.drainLiveDeltaLocked()
	if err != nil {
		return err
	}
	drainSeq := max(priorDrainSeq, endSeq)
	if err := c.St.Save(); err != nil {
		return err
	}
	c.Publish()
	return c.truncateLiveDeltaAfterPublish(drainSeq)
}

// ReplayLiveDelta drains any pending (or crash-leftover) events in live-delta.jsonl under c.runMu + c.St.Lock(),
// executing the strict D8 commit order: Drain -> Save -> Publish -> Truncate.
// Safe to call at startup and after simulated crashes: already-applied EventIDs are 100% idempotent no-ops.
func (c *Curator) ReplayLiveDelta(ctx context.Context) (int, error) {
	if c == nil || c.St == nil {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.St.Lock()
	defer c.St.Unlock()
	c.St.BeginEventBatch()
	defer func() { _ = c.St.EndEventBatch() }()

	drainSeq, applied, err := c.drainLiveDeltaLocked()
	if err != nil {
		return 0, err
	}
	if drainSeq == 0 {
		return 0, nil
	}
	if err := c.St.Save(); err != nil {
		return applied, err
	}
	c.Publish()
	if err := c.truncateLiveDeltaAfterPublish(drainSeq); err != nil {
		return applied, err
	}
	return applied, nil
}

// TryDrainLiveDelta attempts a non-blocking drain + commit of live-delta.jsonl if neither c.runMu nor c.St.Lock()
// is held. Returns (false, nil) immediately if a background pass holds runMu or Store.Lock().
func (c *Curator) TryDrainLiveDelta() (bool, error) {
	if c == nil || c.St == nil {
		return false, nil
	}
	if !c.runMu.TryLock() {
		return false, nil
	}
	defer c.runMu.Unlock()
	if !c.St.TryLock() {
		return false, nil
	}
	defer c.St.Unlock()
	c.St.BeginEventBatch()
	defer func() { _ = c.St.EndEventBatch() }()

	drainSeq, _, err := c.drainLiveDeltaLocked()
	if err != nil {
		return false, err
	}
	if drainSeq == 0 {
		return false, nil
	}
	if err := c.St.Save(); err != nil {
		return false, err
	}
	c.Publish()
	if err := c.truncateLiveDeltaAfterPublish(drainSeq); err != nil {
		return true, err
	}
	return true, nil
}

// TryLockPrimary non-blockingly acquires both c.runMu and c.St.Lock() in strict lock order (runMu -> St.mu).
// If either lock is contended, any acquired lock is released immediately and (nil, false) is returned.
func (c *Curator) TryLockPrimary() (unlock func(), ok bool) {
	if c == nil || c.St == nil {
		return nil, false
	}
	if !c.runMu.TryLock() {
		return nil, false
	}
	if !c.St.TryLock() {
		c.runMu.Unlock()
		return nil, false
	}
	return func() {
		c.St.Unlock()
		c.runMu.Unlock()
	}, true
}

// LockPrimary acquires c.runMu then c.St.Lock() in strict global lock order and returns an unlock closure.
func (c *Curator) LockPrimary() (unlock func()) {
	c.runMu.Lock()
	c.St.Lock()
	return func() {
		c.St.Unlock()
		c.runMu.Unlock()
	}
}

// FastCuePrecisionReport computes the trailing 7-day rolling fast_cue_hits -> obs_kept precision report as of day
// (using LiveDelta-overlaid and fast-seen.json sidecar telemetry when available).
func (c *Curator) FastCuePrecisionReport(day string) store.FastCuePrecisionReport {
	if c == nil || c.St == nil {
		return store.FastCuePrecisionReport{AsOfDay: day, WindowDays: store.FastCueRollingWindowDays}
	}
	if day == "" {
		day = c.today()
	}
	st, _, done := c.Read()
	defer done()
	_, fsCue := c.St.FastSeenOverlay()
	return store.EvaluateFastCuePrecision(mergeFastCueTelemetry(st.FastCueTelemetry, fsCue), day)
}

func stripLiveDeltaPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	for _, pre := range []string{"memory-extension:", "id:", "ledger:", "portrait:"} {
		s = strings.TrimPrefix(s, pre)
	}
	return strings.TrimSpace(s)
}
