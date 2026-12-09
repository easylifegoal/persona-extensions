package curate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/convsrc"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/graph"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memguard"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/prompts"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/speaker"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/triage"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/verify"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/voice"
)

// ErrDailyReadRefusedRetry is returned by RunDailyWithPriorRefusals on the first DailyReadRefusalRetries
// attempts for a scheduled daily day when any unit was refused by the platform, so transient bad_request
// refusals (such as missing_generation or unavailable) are retried under backoff before skipping them.
var ErrDailyReadRefusedRetry = errors.New("daily read refused: retrying before accepting skips")

// DailyReadRefusalRetries is how many times a scheduled daily pass fails and retries under backoff
// (5m, then 15m) when read refusals occur before accepting partial skips on the next attempt (0.7.8).
const DailyReadRefusalRetries = 2

// RunDaily curates one day: every entity with material that day goes through the same triage, the admitted ones
// are digested with citations, the answers are checked, and what passes becomes items and graph assertions. It is
// idempotent: a unit whose admitted lines and prompt did not change since it was last digested is skipped.
func (c *Curator) RunDaily(ctx context.Context, day string, dry bool) (*store.Run, error) {
	return c.RunDailyWithPriorRefusals(ctx, day, dry, -1)
}

// RunDailyWithPriorRefusals runs RunDaily with an explicit count of prior read-refusal retry attempts for day.
// When priorRefusalRetries >= 0 and < DailyReadRefusalRetries (used by the scheduled daily pass for yesterday),
// any non-zero refusedSkipped returns ErrDailyReadRefusedRetry before acquiring Done/Items sidecars so transient
// platform refusals can recover under backoff. A negative value disables that retry gate (used by reruns and
// dry runs) while keeping the proportional refusal guard active.
func (c *Curator) RunDailyWithPriorRefusals(ctx context.Context, day string, dry bool, priorRefusalRetries int) (*store.Run, error) {
	if !dry {
		c.runMu.Lock()
		defer c.runMu.Unlock()
	}
	live := c.Live
	if dry {
		live = nil // a trial on the curator's copy is not the curator's run
	}
	live.begin("daily", day, c.now())
	defer live.end()
	c.St.Lock()
	defer c.St.Unlock()
	// PR-X1b (Opus §5.4-§5.5): RunDaily no longer loads the full cold tier via holdCold/AcquireCold.
	// Consolidation and re-tiering stream the cold segments in fixed batches while hot state stays compact.
	c.St.BeginEventBatch()
	defer func() { _ = c.St.EndEventBatch() }()
	// v0.7 D8: drain pending LiveDelta events at the start of primary writes (do NOT truncate until Save+Publish).
	var pendingDrainSeq uint64
	if !dry {
		if seq, _, derr := c.drainLiveDeltaLocked(); derr != nil {
			c.logf("daily %s start live-delta drain: %v", day, derr)
		} else {
			pendingDrainSeq = seq
		}
	}
	// Snapshot pre-run Updated timestamps only on historical reruns (day < latestActiveDay) so Consolidate
	// settles only touched entries at effectiveToday and never flips untouched dormant entries.
	var histPrevUpdated map[string]string
	if latest := latestActiveDayOf(c.St.S); latest != "" && day < latest {
		histPrevUpdated = make(map[string]string, len(c.St.S.Entries))
		for id, e := range c.St.S.Entries {
			if e != nil {
				histPrevUpdated[id] = e.Updated
			}
		}
	}
	t0 := time.Now()
	run := &store.Run{ID: fmt.Sprintf("daily-%s-%d", day, c.now().Unix()), Kind: "daily", Period: day,
		Started: c.now().UTC().Format(time.RFC3339), DryRun: dry, Counts: map[string]int{}}
	owner := c.ownerNames(ctx)
	if !dry {
		c.collectBegin(day)
	}
	units, refusedSkipped, err := c.unitsWithStats(ctx, day)
	if errors.Is(err, convsrc.ErrAway) {
		// The assistant's computer is not connected: the day cannot be read whole now. Not done; tried again after
		// the same wait as when the model is unavailable, instead of only at the next start.
		perr := c.notePauseOf(day, err, "assistant")
		if !dry {
			if serr := c.DrainAndCommitLiveDeltaLocked(pendingDrainSeq); serr != nil {
				return nil, serr
			}
		}
		return nil, perr
	}
	if err != nil {
		return nil, err
	}
	// RR-1 proportional guard: if too many units were refused compared to what was read, leave the day open
	// and fail before acquiring Done/Items so a widespread refusal never silently drops a day.
	if refusedSkipped >= 3 && refusedSkipped > len(units) {
		return nil, fmt.Errorf("daily %s: %d units refused by the platform, only %d read; day left open", day, refusedSkipped, len(units))
	}
	// RR-2 retry-before-skip guard: platform transient refusals share Code "bad_request" with permanent
	// segment refusals; retry the first DailyReadRefusalRetries attempts under backoff before accepting skips.
	if !dry && refusedSkipped > 0 && priorRefusalRetries >= 0 && priorRefusalRetries < DailyReadRefusalRetries {
		return nil, fmt.Errorf("%w: daily %s had %d refused unit(s) (retry %d/%d before accepting skips)",
			ErrDailyReadRefusedRetry, day, refusedSkipped, priorRefusalRetries+1, DailyReadRefusalRetries)
	}
	if !dry {
		c.Live.SetReadRefused("daily", day, refusedSkipped)
	}
	if refusedSkipped > 0 {
		run.Counts["read_refused_skipped"] = refusedSkipped
		run.Notes = append(run.Notes, fmt.Sprintf("读取阶段跳过 %d 个被平台拒绝访问的会话（这些会话当天的内容不会自动补读；平台分段的内容已包含在所属对话里不丢；其他拒读需要时用 enkeep_rerun 重跑这一天）", refusedSkipped))
	}
	// Acquire Done/Items sidecars only after the read stage succeeds so a read-stage failure never loads
	// items-v3.json into heap or rewrites it unchanged on deferred release (0.7.8).
	releaseDone, err := c.St.AcquireDone()
	if err != nil {
		return nil, err
	}
	doneReleased := false
	dropDone := func() {
		if !doneReleased {
			doneReleased = true
			releaseDone()
		}
	}
	defer dropDone()
	releaseItems, err := c.St.AcquireItems()
	if err != nil {
		return nil, err
	}
	itemsReleased := false
	dropItems := func() {
		if !itemsReleased {
			itemsReleased = true
			releaseItems()
		}
	}
	defer dropItems()
	var preclean PrecleanStats
	units, preclean = PrecleanUnits(units, c.St.S)
	if preclean.BoilerplateLines > 0 {
		run.Counts["preclean_boilerplate_lines"] = preclean.BoilerplateLines
	}
	if preclean.TemplateLines > 0 {
		run.Counts["preclean_template_lines"] = preclean.TemplateLines
	}
	if d := preclean.BytesBefore - preclean.BytesAfter; d > 0 {
		run.Counts["preclean_bytes_stripped"] = d
	}
	if preclean.S3UnitsDropped > 0 {
		run.Counts["preclean_s3_units_dropped"] = preclean.S3UnitsDropped
	}
	var m model.Model
	var metered *model.Metered
	if c.Model != nil {
		metered = &model.Metered{Model: c.Model, Usage: c.St, Day: day}
		m = metered
	}
	// 0. Who is who (3.2): the intersection list counts the day's dealings, the attribution checks sample it.
	known := c.knownEntities(ctx)
	if !dry {
		c.observeContacts(ctx, day, units)
		c.checkSpeakers(day, units)
		c.weakOwnerNote(units)
	}
	contacts, topics := c.contactSet(), c.topics(known)
	// 1. Triage: one set of rules for every source.
	cfg := c.Config().triage()
	decisions := make([]triage.Decision, len(units))
	byRef := map[string]*Unit{}
	for i := range units {
		u := &units[i]
		byRef[u.Ref] = u
		decisions[i] = triage.Decide(triage.Chat{Entity: u.Entity, Meta: u.Meta, Lines: u.Lines, OwnerRecently: u.OwnerRecently, OwnerLast: u.OwnerLast, OwnerNames: owner,
			Who: u.Who, Contacts: contacts, Topics: topics}, cfg)
		decisions[i].Chat = u.Ref
	}
	if triage.SmallDay(decisions, cfg) {
		run.Notes = append(run.Notes, "当天数据量小，除屏蔽、群发邮件外全部读（其他邮件仍由模型分类）")
		for i := range decisions {
			d := &decisions[i]
			// Mail the rules could not place still goes to the model: marketing is dropped for everyone.
			if d.Action != triage.Include && d.Rule != triage.RBlock && d.Rule != triage.MBulk && d.Rule != triage.RPrivate &&
				d.Rule != triage.MOther && d.Rule != triage.RNoise && d.Rule != triage.RNoIntersect && d.Rule != triage.RIntersect {
				d.Action, d.Rule = triage.Include, triage.RSmall
				if cfg.Tiers && d.Tier == "" {
					d.Tier = triage.TierBackground // read because the day is small, not because it is the owner's
				}
				for _, l := range units[i].Lines {
					d.Shown[l.N] = true
				}
			}
		}
	}
	live.progress(func(p *Progress) { p.Stage, p.Total = "分拣", len(decisions) })
	funnel := store.Funnel{Chats: map[string]int{}, Tokens: map[string]int{}, Sources: map[string]int{}}
	if cfg.Tiers {
		funnel.Tiers, funnel.TierTokens = map[string]int{}, map[string]int{}
	}
	var admitted []triage.Decision
	modelDown := false
	var downErr error // the hub's answer when the model was unavailable
	for i := range decisions {
		d := &decisions[i]
		u := byRef[d.Chat]
		if d.Action == triage.AI {
			live.progress(func(p *Progress) { p.Done, p.Unit = i+1, u.Meta.Name })
			c.aiTriage(ctx, m, u, d, owner, run, &modelDown, &downErr)
		}
		funnel.Chats[d.Rule+"→"+d.Action]++
		funnel.Tokens[d.Action] += d.Tokens
		funnel.Sources[sourceOf(u)]++
		if d.Action == triage.Include || d.Action == triage.Window {
			admitted = append(admitted, *d)
			if cfg.Tiers {
				funnel.Tiers[d.Tier]++
				funnel.TierTokens[d.Tier] += d.Tokens
			}
		} else if cfg.Tiers && d.Rule == triage.RNoise {
			funnel.Tiers["noise"]++
			funnel.TierTokens["noise"] += tokensOf(u)
		}
		run.Counts["triage_"+d.Action]++
	}
	funnel.Admitted = len(admitted)
	c.St.S.Funnel[day] = funnel
	c.recordAdmitted(day, admitted, dry)
	triage.Order(admitted)
	if n := c.focusFirst(ctx, admitted, byRef); n > 0 {
		run.Counts["focus_first"] = n // first-run replay: units about the user's focus (first-run question 3) first
	}
	live.progress(func(p *Progress) {
		p.Stage, p.Done, p.Total, p.Unit, p.Refused = "摘要", 0, len(admitted), "", countRefusalsOnly(run.Refusals)
	})

	tTriage := time.Now()
	if refusedSkipped > 0 {
		c.logf("daily %s stage read+triage done: units=%d admitted=%d refused_skipped=%d elapsed=%.1fs", day, len(units), len(admitted), refusedSkipped, tTriage.Sub(t0).Seconds())
	} else {
		c.logf("daily %s stage read+triage done: units=%d admitted=%d elapsed=%.1fs", day, len(units), len(admitted), tTriage.Sub(t0).Seconds())
	}
	// 2. Digest every admitted unit, most valuable first. With Workers > 1 the calls are made concurrently first;
	// the answers are then taken in this same order, so everything the answers change stays single-threaded.
	// The recording-unit entity lexicon depends only on persisted state, never on the individual unit; compute it
	// at most once from the pre-digest state snapshot whenever this pass has any admitted recording unit so both
	// prefetch and sequential digestion (and Workers == 1 vs Workers > 1) share identical request keys.
	b := c.builder(day, owner)
	var sharedRecordingLexicon *string
	if m != nil && !modelDown {
		for _, d := range admitted {
			if isRecordingUnit(byRef[d.Chat]) {
				lex := buildRecordingLexicon(c.state(), DefaultRecordingLexiconBytes)
				sharedRecordingLexicon = &lex
				break
			}
		}
	}
	var priorDone *forcedDayDone
	var stageLedger *string
	if slices.Contains(c.St.S.ForceReruns, day) {
		var ferr error
		priorDone, ferr = c.buildForcedDayDone(day)
		if ferr != nil {
			return nil, ferr
		}
		stageLedger = &priorDone.ledgerDigest
	}
	if !dry {
		if preSeq, _, derr := c.drainLiveDeltaLocked(); derr != nil {
			c.logf("daily %s pre-digest live-delta drain: %v", day, derr)
		} else if preSeq > pendingDrainSeq {
			pendingDrainSeq = preSeq
		}
		c.beginDailyClaimsReread(day, schema.DailyPrompt, schema.Ruleset, run.ID)
		defer c.releaseClaimsReread()
		if m != nil && !modelDown {
			c.forgetDroppedUnitsClaimsReread(day, decisions)
		}
	}
	stageLang := c.language()
	if m != nil && !modelDown && stageLedger == nil {
		ld := c.ledgerDigest()
		stageLedger = &ld
	}
	var pw *prefetchWindow
	closePrefetch := func() {
		if pw != nil {
			pw.Close()
			pw = nil
			m = metered
		}
	}
	if m != nil && !modelDown && c.Workers > 1 {
		pw = c.newPrefetchWindow(ctx, day, metered, admitted, byRef, b, owner, known, sharedRecordingLexicon, stageLedger, priorDone, c.prefetchOpts)
		m = pw
		defer closePrefetch()
	}
	partSeq := 0
	for ui, d := range admitted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		u := byRef[d.Chat]
		var err error
		if m == nil || modelDown {
			run.Counts["digest_skipped_no_model"]++
			continue
		}
		live.progress(func(p *Progress) { p.Done, p.Unit = p.Done+1, u.Meta.Name })
		var recTrack *recordingDigestTrack
		if isRecordingUnit(u) {
			recTrack = c.beginRecordingDigest(ctx, u)
		}
		digestedBefore := run.Counts["digested"] + run.Counts["digest_replayed"]
		skippedBefore := countDailySkipped(run.Refusals)
		wasMarkedBefore := c.claimsReread != nil && claimsRereadHas(c.St.S, c.claimsReread.roundKey, u.Ref, u.Day)
		if !dry {
			c.setActiveClaimsRereadUnit(u.Ref, u.Day)
		}
		var cachedParts []dailyCachedPart
		// A unit over the batch size is read in parts (dailyParts); a part the model refuses or answers unreadably
		// is split further. On a forced rerun, dailyForcedPlan walks the shared split tree to replay already-answered
		// sub-parts (including from earlier prompt versions) and send only never-answered or unparseable leaves.
		for _, p := range dailyParts(u, d) {
			for _, wp := range dailyForcedPlanWithLang(stageLang, u, p.d, p.part, known, priorDone) {
				if wp.missingRaw {
					run.Counts["digest_raw_missing"]++
				}
				if wp.unparsedRaw {
					run.Counts["digest_unparsed_requeued"]++
				}
				wpSkippedBefore := countDailySkipped(run.Refusals)
				err = c.batch("daily", u, wp.d, wp.part, wp.depth, run, func(d triage.Decision, part string) error {
					return c.digestWithTrackLexiconAndKey(ctx, m, b, u, d, part, owner, known, run, recTrack, sharedRecordingLexicon, stageLedger, wp.matchedKey, wp.missingRaw, wp.unparsedRaw, &cachedParts)
				})
				if pw != nil {
					pw.Advance(partSeq)
				}
				partSeq++
				if err != nil {
					break
				}
				if len(wp.staleKeys) > 0 && countDailySkipped(run.Refusals) == wpSkippedBefore {
					c.clearUnparsedRejectionsForKeys(wp.staleKeys)
				}
			}
			if err != nil {
				break
			}
		}
		if err != nil {
			if !dry {
				// Treat a mid-unit model interruption identically to a partial refusal:
				// restore pre-round groups, drop the backup and reread marker, and roll
				// back this unit's authoritative-read epoch so a later resume re-runs
				// forget-then-insert cleanly (including superseding any fast-path event
				// observed while the model was unavailable).
				c.finishUnitClaimsReread(u.Ref, u.Day, true)
			}
			closePrefetch()
			// A unit the model could not read: unavailable, or an error that held after every fallback model. The day
			// is not done either way (0.2.0-beta.33): what was read is kept, the rest waits and the day runs again from
			// where it stopped, as when the model is away. Counting the unit as an error and finishing the day would
			// mark the day read with the current prompt, and a rerun would then skip the unit for good.
			modelDown, downErr = true, err
			if h, ok := model.Held(err); ok {
				// The hub held the model's connection past the call's wait: the unit goes back to the queue, not an error.
				run.Notes = append(run.Notes, "模型等闸（hub 压闸："+h.Message+"）：没读完的段放回队列，闸开后这一天接着读")
			} else if errors.Is(err, model.ErrUnavailable) {
				run.Notes = append(run.Notes, "模型不可用（"+modelReason(err)+"）：只做了分拣和确定性检查")
			} else {
				run.Notes = append(run.Notes, fmt.Sprintf("%s：%v（这一天稍后从这里接着读）", u.Meta.Name, err))
				run.Counts["digest_errors"]++
			}
			continue
		}
		if !dry {
			hadSkipped := countDailySkipped(run.Refusals) > skippedBefore
			if !hadSkipped && !wasMarkedBefore && len(cachedParts) > 0 && c.claimsReread != nil && claimsRereadHas(c.St.S, c.claimsReread.roundKey, u.Ref, u.Day) {
				for _, cp := range cachedParts {
					if raw, rerr := c.St.Raw(cp.done.Raw); rerr == nil {
						c.ingestWithTrack(b, u, cp.d, owner, known, string(raw), cp.done, run, c.storedRewrite(cp.done), recTrack)
					}
				}
			}
			c.finishUnitClaimsReread(u.Ref, u.Day, hadSkipped)
		}
		if recTrack != nil {
			if run.Counts["digested"]+run.Counts["digest_replayed"] > digestedBefore {
				c.finishRecordingDigest(recTrack, u.Day, run, dry)
			} else if !dry {
				CommitRecordingUnit(c.St.S, recTrack.unit)
			}
		}
		if pw != nil {
			pw.noteUnitProgress(ui + 1)
		}
		live.progress(func(p *Progress) { p.Refused = countRefusalsOnly(run.Refusals) })
		if !dry {
			if c.BackgroundPaused() {
				closePrefetch()
				live.progress(func(p *Progress) { p.Paused = true })
				if derr := c.DrainAndCommitLiveDeltaLocked(pendingDrainSeq); derr != nil {
					return nil, derr
				}
				return nil, ErrBackgroundPaused
			}
			if err := c.St.Save(); err != nil { // checkpoint after every unit (no Publish -> do not truncate LiveDelta)
				return nil, err
			}
		}
	}
	closePrefetch()
	if m != nil && modelDown {
		// The model went away before every admitted unit was read (or before the rules' open cases were triaged): the
		// day is not done. What was read is kept; the day runs again when the model is back, from where it stopped.
		if downErr == nil {
			downErr = model.ErrUnavailable
		}
		err := c.notePause(day, downErr)
		if !dry {
			if serr := c.DrainAndCommitLiveDeltaLocked(pendingDrainSeq); serr != nil {
				return nil, serr
			}
		}
		return nil, err
	}
	if m != nil && !dry {
		c.clearPause()
	}
	if n := run.Counts["digest_raw_missing"]; n > 0 {
		run.Notes = append(run.Notes, fmt.Sprintf("强制重跑有 %d 个已记录块缺失原始答复，已按未读重新送模型", n))
		c.logf("daily %s forced rerun: %d done part(s) missing raw answer, re-sent to model", day, n)
		if !dry {
			if rec, ok := c.Model.(interface{ RecordMissingRaw(int) }); ok {
				rec.RecordMissingRaw(n)
			}
		}
	}
	if n := run.Counts["digest_unparsed_requeued"]; n > 0 {
		run.Notes = append(run.Notes, fmt.Sprintf("强制重跑有 %d 个历史已读块的原始答复不可解析，已按未读重新送模型", n))
		c.logf("daily %s forced rerun: %d done part(s) had unparseable raw answer, re-sent to model", day, n)
	}
	// Release digest-only sidecars (Items + Done) and the key-only forced-rerun index immediately
	// after Stage 2 digestion so their heap never overlaps with Stage 3 streaming consolidation (PR-X1b).
	priorDone = nil
	stageLedger = nil
	nUnits := len(units)
	units = nil
	byRef = nil
	admitted = nil
	decisions = nil
	dropItems()
	dropDone()
	if !dry {
		c.finishClaimsReread()
	}
	if c.St.HasColdTier() && !c.St.ColdLoaded() {
		runtime.GC()
	}
	tDigest := time.Now()
	// 3. Consolidation (design 5.0): the day's new entries recalled, judged and filed, counted, statuses settled.
	// Only a day the model really read counts as active (design v2 D.5, E4): a day without a model, or one whose
	// units were all screened out before any call, is not counted, or the reruns' empty days would put entries to
	// sleep early. A unit read before with the same prompt and reused counts as read.
	if nUnits > 0 && dayRead(metered, run) {
		c.MarkActive(day)
	}
	if !dry {
		// v0.7 D8: drain any LiveDelta tombstones/fast observations that arrived during digestion before consolidation.
		if midSeq, _, derr := c.drainLiveDeltaKeepEpochsLocked(); derr != nil {
			c.logf("daily %s pre-consolidate live-delta drain: %v", day, derr)
		} else if midSeq > pendingDrainSeq {
			pendingDrainSeq = midSeq
		}
		if _, err := c.Migrate(); err != nil {
			run.Notes = append(run.Notes, "迁移旧判断层："+err.Error())
		}
		var cm model.Model
		if m != nil && !modelDown {
			cm = m
		}
		var histTouched map[string]bool
		if histPrevUpdated != nil {
			histTouched = map[string]bool{}
			for id, e := range c.St.S.Entries {
				if e != nil && e.Updated != histPrevUpdated[id] {
					histTouched[id] = true
				}
			}
		}
		if err := c.consolidateWithTouched(ctx, cm, day, run, histTouched); err != nil {
			return nil, err
		}
		// WP-1.4 settle_v2 wiring (default off = no-op). Runs after the legacy
		// consolidation so it sees the final statuses; shadow is read-only and
		// writes the sanitized comparison report, on applies settler closures and
		// current statuses through the COW entry API before exits are compiled.
		if _, err := c.RunSettleV2(day, run); err != nil {
			c.logf("daily %s settle_v2: %v", day, err)
			run.Counts["settle_v2_error"]++
		}
	}
	tCons := time.Now()
	// 4. Proposals that a day can already make, and the queue's upkeep; commitments past due are flagged (5.4).
	if !dry {
		// v0.7 D8: drain any LiveDelta tombstones/fast observations before signals & exit compilation.
		if midSeq, _, derr := c.drainLiveDeltaKeepEpochsLocked(); derr != nil {
			c.logf("daily %s pre-exits live-delta drain: %v", day, derr)
		} else if midSeq > pendingDrainSeq {
			pendingDrainSeq = midSeq
		}
	}
	c.expire()
	c.markCommitments(day, run)
	if err := c.afterDaily(ctx, m, day, run, dry); err != nil { // signals and the ledger, then the exits (curate/exits.go)
		// The hub held the model past a call's wait (model.ErrPaused): the day stays open, as when a unit could not
		// be read; the next pass runs it again from here (what was kept is not asked again).
		perr := c.notePause(day, err)
		if serr := c.DrainAndCommitLiveDeltaLocked(pendingDrainSeq); serr != nil {
			return nil, serr
		}
		return nil, perr
	}
	if !dry {
		// Where the day's time went (0.2.0-beta.41), to find what is not a model call: wall seconds per stage.
		if refusedSkipped > 0 {
			c.logf("daily %s took %.0fs: read and triage %.0fs, digest %.0fs, consolidate %.0fs, signals and exits %.0fs (read_refused_skipped=%d)", day, time.Since(t0).Seconds(),
				tTriage.Sub(t0).Seconds(), tDigest.Sub(tTriage).Seconds(), tCons.Sub(tDigest).Seconds(), time.Since(tCons).Seconds(), refusedSkipped)
		} else {
			c.logf("daily %s took %.0fs: read and triage %.0fs, digest %.0fs, consolidate %.0fs, signals and exits %.0fs", day, time.Since(t0).Seconds(),
				tTriage.Sub(t0).Seconds(), tDigest.Sub(tTriage).Seconds(), tCons.Sub(tDigest).Seconds(), time.Since(tCons).Seconds())
		}
		// Commit source cursors and ActiveDays only after the whole day completed. In particular, the model-down return
		// above leaves them untouched so a retry rereads everything the model could not summarize.
		c.collectEnd(day, nUnits)
	}
	if metered != nil {
		run.Counts["model_calls"] = metered.Calls
	}
	for _, u := range c.St.S.Usage {
		if u.Day == day {
			run.Tokens += u.In + u.Out
		}
	}
	run.Finished = c.now().UTC().Format(time.RFC3339)
	run.Report = c.dailyReport(day, run, funnel)
	c.St.S.Runs = append(c.St.S.Runs, run)
	if dry {
		return run, nil
	}
	// v0.7 D8 two-phase commit order:
	// Phase 1 (without fastMu): Drain LiveDelta -> Re-tier/Save Primary State -> Publish -> Truncate LiveDelta.
	// Phase 2 (under fastMu.TryLock): Clear quiescent epoch tables via SaveHotStateOnly -> Publish.
	endSeq, _, derr := c.drainLiveDeltaKeepEpochsLocked()
	if derr != nil {
		return run, derr
	}
	drainSeq := max(pendingDrainSeq, endSeq)
	stage1 := func() error {
		switch {
		case c.St.HasColdTier() && !c.St.ColdLoaded():
			return c.St.RetierStreaming("")
		case !c.St.HasColdTier() && (store.ColdForced() || len(c.St.S.Entries) >= store.ColdTierMinEntries):
			return c.St.Retier("")
		default:
			return c.St.Save()
		}
	}
	_, err = c.commitTwoPhaseLocked(stage1, drainSeq)
	memguard.Reclaim("daily")
	return run, err
}

func sourceOf(u *Unit) string {
	if u.Entity != "chats" {
		return u.Entity
	}
	s := u.Meta.Source
	if s == "" {
		s, _, _ = strings.Cut(u.Meta.ID, "-")
	}
	return s + "/" + u.Meta.Kind
}

// aiTriage asks the model about a unit the rules could not place, unless a tag for the same signals is less than a
// week old. Without a model (or when its answer fails the checks) the unit is kept for the week, not dropped.
func (c *Curator) aiTriage(ctx context.Context, m model.Model, u *Unit, d *triage.Decision, owner []string, run *store.Run, down *bool, why *error) {
	fp := triage.Fingerprint(triage.Chat{Meta: u.Meta}, *d)
	if t := c.St.S.Triage[u.Ref]; t != nil && t.Fingerprint == fp && t.At >= addDays(u.Day, -7) {
		c.applyTag(u, d, t.Admit, t.Category, t.Reason+"（缓存）")
		run.Counts["triage_cached"]++
		return
	}
	if m == nil || *down {
		d.Action, d.Reason = triage.DigestOnly, d.Reason+"；模型不可用，先只进周级"
		return
	}
	head, skipped := triage.Head(u.Lines, d.Shown)
	in := schema.TriageInput{Chat: u.Meta.Name, Kind: u.Meta.Kind, Source: sourceOf(u), Members: len(u.Meta.People),
		Owner: owner, Skipped: skipped, Language: c.language()}
	for _, l := range head {
		in.Lines = append(in.Lines, schema.MsgLine{N: l.N, Time: l.Time, Speaker: l.Speaker, Text: l.Body})
	}
	resp, err := m.Complete(ctx, model.Request{Step: "triage", Tier: tier(c.Config().DailyTier), System: prompts.Triage,
		User: schema.Must(in), MaxTokens: 4000, Schema: prompts.TriageSchema})
	if err != nil {
		if errors.Is(err, model.ErrUnavailable) {
			*down, *why = true, err
		}
		if cause, ok := model.SplitCauseOf(err); ok { // only a decision about the unit: no need to split it, the week reads it
			r := c.batchFailure("triage", u, lineNumbers(head), cause, err)
			r.Outcome = store.RefusalWeekly
			run.Refusals = append(run.Refusals, r)
			if cause == model.SplitCauseRefused {
				run.Counts["triage_refused"]++
				d.Action, d.Reason = triage.DigestOnly, d.Reason+"；模型拒答，先只进周级"
			} else {
				d.Action, d.Reason = triage.DigestOnly, d.Reason+"；模型回复不可解析，先只进周级"
			}
			return
		}
		d.Action, d.Reason = triage.DigestOnly, d.Reason+"；模型没答上，先只进周级"
		return
	}
	var out schema.TriageOutput
	w := c.window(u, d.Shown, owner)
	if json.Unmarshal([]byte(resp.Text), &out) != nil || !slices.Contains([]string{"include", "digest_only", "drop"}, out.Admit) {
		d.Action, d.Reason = triage.DigestOnly, d.Reason+"；模型答案格式不对，先只进周级"
		run.Counts["triage_rejected"]++
		return
	}
	if _, rej, _ := w.Evidence(out.Evidence); rej != "" && out.Admit == "drop" {
		// A drop must be justified by the lines; one that is not is only a downgrade.
		out.Admit, out.Reason = "digest_only", out.Reason+"（理由核验不过："+rej+"）"
		run.Counts["triage_rejected"]++
	}
	c.St.S.Triage[u.Ref] = &store.TriageTag{Chat: u.Ref, Fingerprint: fp, Admit: out.Admit, Category: out.Category,
		Relevance: out.Relevance, Reason: out.Reason, At: u.Day}
	c.applyTag(u, d, out.Admit, out.Category, out.Reason)
	if u.Meta.Kind == "mail" && (out.Category == "marketing" || out.Category == "newsletter") {
		c.proposeMailDowngrade(u, out.Category)
	}
}

func (c *Curator) applyTag(u *Unit, d *triage.Decision, admit, category, reason string) {
	d.Reason = "模型：" + reason
	if category != "" {
		d.Reason += "（" + category + "）"
	}
	switch admit {
	case "include":
		d.Action, d.Score = triage.Include, 40+float64(u.Meta.Relevance)*0.3
	case "drop":
		d.Action = triage.Drop
	default:
		d.Action = triage.DigestOnly
	}
}

func (c *Curator) window(u *Unit, shown map[int]bool, owner []string) *verify.Window {
	w := &verify.Window{Chat: u.Ref, Day: u.Day, Kind: u.Meta.Kind, All: map[int]norm.Line{}, Shown: shown, Owner: owner,
		Names: append([]string{u.Meta.Name, u.Ref}, u.Meta.Aliases...)}
	for _, l := range u.Lines {
		w.All[l.N] = l
	}
	return w
}

// knownEntities are the knowledge base's people and projects, for naming in prompts and seeding graph nodes, and
// what the release rules (5.4) need: the user's projects' names and aliases, whether kb.owner is too thin to tell
// the user's lines in groups and mail, and the K7 switches.
type known struct {
	people   map[string]string // id → name
	projects map[string]string
	byName   map[string][]string // canonical name or alias → refs
	// topics are the user's projects' names and aliases that are distinctive enough to look for in a line.
	topics []string
	// weak: kb.owner has a name at most; groups and mail teach nothing about the user (③④⑥, 5.0).
	weak bool
	// k7: facts about others are released at all (K7); k7group: a group's line naming a project of the user's is
	// released (K7.group).
	k7, k7group bool
	// contacts are the person ids on the intersection list: where a person called by the given name only is looked for
	// when the unit's members do not have them.
	contacts []string
}

func (c *Curator) knownEntities(ctx context.Context) *known {
	k7 := entry.On(c.St.S.Switches, entry.K7WorldFacts)
	k7group := entry.On(c.St.S.Switches, entry.K7GroupByProject)
	var contacts []string
	for _, ct := range c.St.S.Contacts {
		if ct.Manual != "removed" {
			contacts = append(contacts, strings.TrimPrefix(ct.Person, "person:"))
		}
	}
	slices.Sort(contacts)
	return c.fetchKnownEntities(ctx, k7, k7group, contacts)
}

// fetchKnownEntities populates a known-entity table via KB RPCs without reading c.St.S,
// so callers can invoke it lock-free before acquiring a short store lock.
func (c *Curator) fetchKnownEntities(ctx context.Context, k7, k7group bool, contacts []string) *known {
	k := &known{
		people:   map[string]string{},
		projects: map[string]string{},
		byName:   map[string][]string{},
		k7:       k7,
		k7group:  k7group,
		contacts: slices.Clone(contacts),
	}
	index := func(name, ref string) {
		q := norm.Q(name)
		if q != "" && !slices.Contains(k.byName[q], ref) {
			k.byName[q] = append(k.byName[q], ref)
		}
	}
	if c.Src != nil {
		for _, kind := range []string{"people", "projects"} {
			es, err := c.Src.List(ctx, kind)
			if err != nil {
				continue
			}
			for _, e := range es {
				if kind == "people" {
					k.people[e.ID] = e.Name
				} else {
					k.projects[e.ID] = e.Name
				}
				index(e.Name, kind+"/"+e.ID)
			}
		}
		// Aliases: every project's (a few dozen reads), and the people's the speaker resolution already read (members of
		// the units seen, the intersection list among them): never a read for each of ten thousand people.
		for _, id := range sortedKeys(k.projects) {
			names := []string{k.projects[id]}
			if d, err := c.Src.Get(ctx, "projects", id); err == nil {
				for _, a := range kbsrc.DecodeMeta(d).Aliases {
					if !graphGeneric(a) {
						index(a, "projects/"+id)
						names = append(names, a)
					}
				}
			}
			for _, n := range names {
				if distinctiveName(n) && !slices.Contains(k.topics, n) {
					k.topics = append(k.topics, n)
				}
			}
		}
	}
	w := c.whoC()
	w.mu.Lock()
	for id, p := range w.details {
		if k.people[id] == "" {
			continue
		}
		for _, a := range p.Aliases {
			index(a, "people/"+id)
		}
	}
	w.mu.Unlock()
	if c.Src != nil {
		k.weak = c.speakerOwner(ctx).Weak
	}
	return k
}

// digestRequest builds the daily call for one unit and its ledger key. It is the one place the request is made:
// the sequential pass and the concurrent prefetch (Workers > 1) both use it, so they ask the same thing.
// Direct callers without a pass-level lexicon compute the recording lexicon on demand; RunDaily passes its
// pre-digest shared lexicon through digestRequestWithLexicon.
func (c *Curator) digestRequest(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known) (model.Request, string) {
	return c.digestRequestWithLexicon(b, u, d, owner, k, nil)
}

func (c *Curator) digestRequestWithLexicon(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, sharedLexicon *string) (model.Request, string) {
	return c.digestRequestWithLexiconAndLedger(b, u, d, owner, k, sharedLexicon, nil)
}

// digestReqSnapshot captures the state-derived inputs needed to construct one daily model request
// purely, so the sequential pass and the bounded-window prefetch producer share one single builder.
type digestReqSnapshot struct {
	cfg        Config
	lang       string
	regTypes   []string
	regPreds   []schema.Predicate
	provenance *schema.Provenance
	ledger     string
	lexicon    string
}

func (c *Curator) digestRequestWithLexiconAndLedger(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, sharedLexicon, sharedLedger *string) (model.Request, string) {
	// Reuse the mtime+size-cached digest: every part of every admitted unit used to re-read and
	// re-unmarshal ledger-state.json here, hundreds of times per daily pass.
	// Stage 2 passes a pre-Stage-2 digest snapshot so earlier units (or concurrent fast passes)
	// do not invalidate prefetched request keys in the same pass.
	var digest string
	if sharedLedger != nil {
		digest = *sharedLedger
	} else {
		digest = c.ledgerDigest()
	}
	// The <=1 KiB entity lexicon is injected ONLY for recording (speech-to-text) units.
	lexicon := ""
	if isRecordingUnit(u) {
		if sharedLexicon != nil {
			lexicon = *sharedLexicon
		} else {
			lexicon = buildRecordingLexicon(c.state(), DefaultRecordingLexiconBytes)
		}
	}
	var regTypes []string
	var regPreds []schema.Predicate
	if b != nil && b.Reg != nil {
		regTypes = b.Reg.Types
		regPreds = b.Reg.List()
	}
	return buildDigestRequest(digestReqSnapshot{
		cfg:        c.Config(),
		lang:       c.language(),
		regTypes:   regTypes,
		regPreds:   regPreds,
		provenance: unitProvenance(u, c.state()),
		ledger:     digest,
		lexicon:    lexicon,
	}, u, d, owner, k)
}

func buildDigestRequest(snap digestReqSnapshot, u *Unit, d triage.Decision, owner []string, k *known) (model.Request, string) {
	lang := snap.lang
	in := schema.DailyInput{Day: u.Day, Chat: u.Ref, ChatName: u.Meta.Name, Kind: u.Meta.Kind, Owner: owner, Tier: d.Tier,
		Types: snap.regTypes, Predicates: snap.regPreds, Language: lang, Graph: snap.cfg.Graph,
		Source: unitCode(u), Origin: string(unitOrigin(u.Ref)), UserWord: norm.UserWord(lang)}
	in.Provenance = snap.provenance
	if in.Kind == "" {
		in.Kind = strings.TrimSuffix(u.Entity, "s")
	}
	kind := u.Meta.Kind
	if kind == "" {
		kind = in.Kind
	}
	var sig strings.Builder
	speakers := map[string]bool{}
	var bodies strings.Builder
	for _, l := range u.Lines {
		if d.Shown[l.N] {
			who := whoOf(u, k, l, kind)
			in.Lines = append(in.Lines, schema.MsgLine{N: l.N, Time: l.Time, Speaker: l.Speaker, Text: l.Body, Who: who})
			appendDailySigLine(&sig, l, who)
			speakers[norm.Q(l.Speaker)] = true
			bodies.WriteString(l.Body + "\n")
		}
	}
	text := bodies.String()
	in.Known = append(in.Known, dailyKnownPeople(u.Meta.People, k, speakers, text)...)
	for _, pid := range u.Meta.Projects {
		if name := k.projects[pid]; name != "" {
			in.Known = append(in.Known, schema.Entity{ID: "projects/" + pid, Type: "project", Name: name})
		}
	}
	if u.Entity == "chats" {
		in.Known = append(in.Known, schema.Entity{ID: u.Ref, Type: "chat", Name: u.Meta.Name})
	}
	if u.Meta.Pinned != "" {
		for _, l := range strings.Split(u.Meta.Pinned, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				in.Pinned = append(in.Pinned, l)
			}
		}
	}
	key := hash("daily", u.Ref, u.Day, sig.String(), schema.DailyPrompt, lang)[:20]
	userJSON := schema.Must(in)
	digest := snap.ledger
	lexicon := snap.lexicon
	switch {
	case digest != "" && lexicon != "":
		userJSON = schema.Must(dailyInputWithLedgerLexicon{DailyInput: in, LedgerDigest: digest, RecordingLexicon: lexicon})
	case digest != "":
		userJSON = schema.Must(dailyInputWithLedger{DailyInput: in, LedgerDigest: digest})
	case lexicon != "":
		userJSON = schema.Must(dailyInputWithLexicon{DailyInput: in, RecordingLexicon: lexicon})
	}
	return model.Request{Step: "daily", Tier: tier(snap.cfg.DailyTier), System: prompts.Daily,
		User: userJSON, MaxTokens: dailyMaxTokens, Schema: prompts.DailySchema}, key
}

// appendDailySigLine writes one shown line into the signature that feeds the Done key. The exact
// format is shared by digestRequest and the lightweight dailyDoneKey path in prefetch so the early
// DoneHas check can never compute a different key than the sequential digestWithTrack pass.
func appendDailySigLine(sig *strings.Builder, l norm.Line, who string) {
	fmt.Fprintf(sig, "%d\x00%s\x00%s\x00%s\n", l.N, l.Speaker, l.Body, who)
}

// dailyKind resolves the kind used for speaker attribution, identical to digestRequest's fallback:
// the meta kind wins; when it is empty the entity plural is trimmed to its singular form.
func dailyKind(u *Unit) string {
	if u.Meta.Kind != "" {
		return u.Meta.Kind
	}
	return strings.TrimSuffix(u.Entity, "s")
}

// dailyLineSignature builds the per-line signature string for one decision's shown lines.
func dailyLineSignature(u *Unit, d triage.Decision, k *known, kind string) string {
	var sig strings.Builder
	for _, l := range u.Lines {
		if d.Shown[l.N] {
			appendDailySigLine(&sig, l, whoOf(u, k, l, kind))
		}
	}
	return sig.String()
}

// dailyDoneKeyWithLang computes only the Done key of a daily part (the hash of ref, day, line
// signature and prompt/language), without building the request JSON, ledger digest or lexicon.
// prefetch uses it for the early DoneHas skip; the returned key is byte-identical to digestRequest's
// key (covered by TestDailyKeyMatchesDigestRequestKey).
func dailyDoneKeyWithLang(lang string, u *Unit, d triage.Decision, k *known) string {
	return hash("daily", u.Ref, u.Day, dailyLineSignature(u, d, k, dailyKind(u)), schema.DailyPrompt, lang)[:20]
}

// forcedDayDone indexes only the stored daily Done keys and prior prompt versions for one forced-rerun day
// (never raw answer bodies or full Done structs) so heap stays minimal and is freed after Stage 2.
type forcedDayDone struct {
	prompts         []string        // distinct prior daily prompt versions found on day, newest first
	keys            map[string]bool // Done.Key set for day's daily records whose raw answer file is present and readable
	missingRawKeys  map[string]bool // Done.Key set for day's daily records (current or prior prompt) whose raw file is missing
	unparsedRawKeys map[string]bool // Done.Key set for day's daily records (current or prior prompt) whose raw file fails parseDailyOutput
	ledgerDigest    string          // pre-Stage-2 ledger digest snapshot shared by prefetch and sequential pass
}

type dailyWorkPart struct {
	d           triage.Decision
	part        string
	depth       int
	matchedKey  string   // non-empty when an existing Done key (current or prior prompt, with readable raw) matches this part
	missingRaw  bool     // true when a Done key (current or prior prompt) existed for this part but its raw answer file was missing
	unparsedRaw bool     // true when a Done key (current or prior prompt) existed for this part but its raw answer failed parseDailyOutput
	staleKeys   []string // Done keys whose unparseable raw caused re-send, so their hot Rejections are cleared upon recovery
}

// parseDailyOutput is the single daily JSON object parser shared by live digestion, forced-rerun raw
// inspection, and forced-rerun replay fallback.
func parseDailyOutput(raw []byte) (schema.DailyOutput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return schema.DailyOutput{}, errors.New("daily output is not a JSON object")
	}
	var out schema.DailyOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return schema.DailyOutput{}, err
	}
	return out, nil
}

func (c *Curator) clearRejectionsForKeys(keys []string) {
	if len(keys) == 0 || c == nil || c.St == nil || c.St.S == nil || len(c.St.S.Rejections) == 0 {
		return
	}
	c.St.S.Rejections = slices.DeleteFunc(c.St.S.Rejections, func(r store.Rejection) bool {
		return slices.Contains(keys, r.Key)
	})
}

func (c *Curator) clearUnparsedRejectionsForKeys(keys []string) {
	if len(keys) == 0 || c == nil || c.St == nil || c.St.S == nil || len(c.St.S.Rejections) == 0 {
		return
	}
	c.St.S.Rejections = slices.DeleteFunc(c.St.S.Rejections, func(r store.Rejection) bool {
		return r.Class == "answer" && r.Code == verify.Schema && slices.Contains(keys, r.Key)
	})
}

func dailyPromptVersion(prompt string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(prompt, "daily/"))
	if err != nil {
		return 0
	}
	return n
}

func (c *Curator) hasRawFile(name string) bool {
	if name == "" || c == nil || c.St == nil || c.St.Dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(c.St.Dir, "raw", filepath.Base(name)))
	return err == nil
}

// buildForcedDayDone scans the store's Done set once for day, recording only key strings and distinct
// prior prompt versions for Step=="daily". Records whose raw file is missing go to missingRawKeys;
// zero-count records whose raw file fails parseDailyOutput are streamed one file at a time (immediately
// releasing the bytes) and recorded in unparsedRawKeys instead of keys so forced reruns re-send them.
// Used exclusively for State.ForceReruns.
func (c *Curator) buildForcedDayDone(day string) (*forcedDayDone, error) {
	fd := &forcedDayDone{
		keys:            map[string]bool{},
		missingRawKeys:  map[string]bool{},
		unparsedRawKeys: map[string]bool{},
		ledgerDigest:    c.ledgerDigest(),
	}
	promptSet := map[string]bool{}
	err := c.St.RangeDone(func(d *store.Done) error {
		if d == nil || d.Step != "daily" || d.Day != day || d.Key == "" {
			return nil
		}
		if d.Prompt != "" && d.Prompt != schema.DailyPrompt {
			promptSet[d.Prompt] = true
		}
		if d.Passed == 0 && d.Flagged == 0 && d.Reject == 0 {
			raw, rerr := c.St.Raw(d.Raw)
			if rerr != nil {
				fd.missingRawKeys[d.Key] = true
				return nil
			}
			if _, perr := parseDailyOutput(raw); perr != nil {
				fd.unparsedRawKeys[d.Key] = true
				return nil
			}
			fd.keys[d.Key] = true
			return nil
		}
		if c.hasRawFile(d.Raw) {
			fd.keys[d.Key] = true
			return nil
		}
		fd.missingRawKeys[d.Key] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	for p := range promptSet {
		fd.prompts = append(fd.prompts, p)
	}
	sort.Slice(fd.prompts, func(i, j int) bool {
		vi, vj := dailyPromptVersion(fd.prompts[i]), dailyPromptVersion(fd.prompts[j])
		if vi != vj {
			return vi > vj
		}
		return fd.prompts[i] > fd.prompts[j]
	})
	return fd, nil
}

// dailyForcedPlanWithLang resolves one dailyParts chunk against a forced-rerun day's key-only Done
// index using the exact binary split tree shared with SplitOn (model.ResolveSplit). It
// resolves coverage under schema.DailyPrompt across the whole split tree first, then resolves any
// still-unmatched subtrees against prior prompts (newest first). When prior is nil (normal daily
// runs, non-forced reruns, rerun_range) it returns the single chunk unchanged.
func dailyForcedPlanWithLang(lang string, u *Unit, d triage.Decision, part string, k *known, prior *forcedDayDone) []dailyWorkPart {
	if prior == nil || (len(prior.keys) == 0 && len(prior.missingRawKeys) == 0 && len(prior.unparsedRawKeys) == 0) {
		return []dailyWorkPart{{d: d, part: part}}
	}
	lines := shownLines(d)
	kind := dailyKind(u)
	type orderedSig struct {
		n int
		s string
	}
	ordered := make([]orderedSig, 0, len(lines))
	for _, l := range u.Lines {
		if d.Shown[l.N] {
			var sb strings.Builder
			appendDailySigLine(&sb, l, whoOf(u, k, l, kind))
			ordered = append(ordered, orderedSig{n: l.N, s: sb.String()})
		}
	}
	sigFor := func(ns []int) string {
		var sig strings.Builder
		if len(ns) > 0 {
			lo, hi := ns[0], ns[len(ns)-1]
			for _, os := range ordered {
				if os.n >= lo && os.n <= hi {
					sig.WriteString(os.s)
				}
			}
		}
		return sig.String()
	}
	matchPrompt := func(ns []int, prompt string) (string, bool) {
		key := hash("daily", u.Ref, u.Day, sigFor(ns), prompt, lang)[:20]
		return key, prior.keys[key]
	}
	type plannedLeaf struct {
		items      []int
		depth      int
		matchedKey string
	}
	work := []plannedLeaf{{items: lines, depth: 0}}
	searchPrompts := make([]string, 0, 1+len(prior.prompts))
	searchPrompts = append(searchPrompts, schema.DailyPrompt)
	searchPrompts = append(searchPrompts, prior.prompts...)
	for _, prompt := range searchPrompts {
		next := make([]plannedLeaf, 0, len(work))
		for _, w := range work {
			if w.matchedKey != "" {
				next = append(next, w)
				continue
			}
			remDepth := maxRefusalDepth - w.depth
			if remDepth <= 0 {
				remDepth = -1
			}
			sub := model.ResolveSplit(w.items, model.SplitPolicy{MinBatch: minRefusedBatch, MaxDepth: remDepth}, func(ns []int) bool {
				_, ok := matchPrompt(ns, prompt)
				return ok
			})
			for _, lf := range sub {
				mk := ""
				if lf.Matched {
					mk, _ = matchPrompt(lf.Items, prompt)
				}
				next = append(next, plannedLeaf{items: lf.Items, depth: w.depth + lf.Depth, matchedKey: mk})
			}
		}
		work = next
	}
	out := make([]dailyWorkPart, 0, len(work))
	for _, w := range work {
		pd := d
		p := part
		if w.depth > 0 {
			pd.Shown = make(map[int]bool, len(w.items))
			for _, n := range w.items {
				pd.Shown[n] = true
			}
			if len(w.items) > 0 {
				p = fmt.Sprintf("%d-%d", w.items[0], w.items[len(w.items)-1])
			}
		}
		missingRaw := false
		unparsedRaw := false
		var staleKeys []string
		if w.matchedKey == "" && (len(prior.missingRawKeys) > 0 || len(prior.unparsedRawKeys) > 0) {
			s := sigFor(w.items)
			for _, prompt := range searchPrompts {
				key := hash("daily", u.Ref, u.Day, s, prompt, lang)[:20]
				if prior.unparsedRawKeys[key] {
					unparsedRaw = true
					staleKeys = append(staleKeys, key)
				} else if prior.missingRawKeys[key] && !unparsedRaw {
					missingRaw = true
				}
			}
		}
		out = append(out, dailyWorkPart{d: pd, part: p, depth: w.depth, matchedKey: w.matchedKey, missingRaw: missingRaw, unparsedRaw: unparsedRaw, staleKeys: staleKeys})
	}
	return out
}

// dailyKnownPeople returns the people entities a daily request injects: each member whose canonical
// name matches a shown speaker, or whose name (at least two raw runes) occurs in the canonical form
// of the assembled shown-line body. The predicate is exactly the old inline expression
//
//	speakers[norm.Q(name)] || (utf8.RuneCountInString(name) >= 2 && norm.Contains(text, name))
//
// but the body is canonicalized at most once per call (lazily, only when a member needs the substring
// test) and each name is canonicalized once, turning O(members*|body|) repeated normalization into
// O(|body| + members*|name|). Iteration order and the one-entity-per-member append are unchanged.
func dailyKnownPeople(ids []string, k *known, speakers map[string]bool, text string) []schema.Entity {
	var people map[string]string
	if k != nil {
		people = k.people
	}
	var out []schema.Entity
	canonText := ""
	canonReady := false
	for _, pid := range ids {
		name := people[pid]
		if name == "" {
			continue
		}
		qName := norm.Q(name)
		if speakers[qName] {
			out = append(out, schema.Entity{ID: "people/" + pid, Type: "person", Name: name})
			continue
		}
		// norm.Contains(text, name) is Q(name) != "" && strings.Contains(Q(text), Q(name)); the
		// raw rune-count gate is evaluated before the substring test exactly as before.
		if utf8.RuneCountInString(name) >= 2 && qName != "" {
			if !canonReady {
				canonText = norm.Q(text)
				canonReady = true
			}
			if strings.Contains(canonText, qName) {
				out = append(out, schema.Entity{ID: "people/" + pid, Type: "person", Name: name})
			}
		}
	}
	return out
}

type dailyCachedPart struct {
	d    triage.Decision
	done *store.Done
}

// digest is the daily call for one unit (or one part of a unit the model refused whole).
func (c *Curator) digest(ctx context.Context, m model.Model, b *graph.Builder, u *Unit, d triage.Decision, part string, owner []string, k *known, run *store.Run) error {
	return c.digestWithTrack(ctx, m, b, u, d, part, owner, k, run, nil)
}

func (c *Curator) digestWithTrack(ctx context.Context, m model.Model, b *graph.Builder, u *Unit, d triage.Decision, part string, owner []string, k *known, run *store.Run, recTrack *recordingDigestTrack) error {
	return c.digestWithTrackAndLexicon(ctx, m, b, u, d, part, owner, k, run, recTrack, nil)
}

func (c *Curator) digestWithTrackAndLexicon(ctx context.Context, m model.Model, b *graph.Builder, u *Unit, d triage.Decision, part string, owner []string, k *known, run *store.Run, recTrack *recordingDigestTrack, sharedLexicon *string) error {
	return c.digestWithTrackLexiconAndKey(ctx, m, b, u, d, part, owner, k, run, recTrack, sharedLexicon, nil, "", false, false, nil)
}

func (c *Curator) digestWithTrackLexiconAndKey(ctx context.Context, m model.Model, b *graph.Builder, u *Unit, d triage.Decision, part string, owner []string, k *known, run *store.Run, recTrack *recordingDigestTrack, sharedLexicon, sharedLedger *string, matchedKey string, missingAlreadyCounted, unparsedAlreadyCounted bool, cachedOut *[]dailyCachedPart) error {
	countedMissing := missingAlreadyCounted
	countedUnparsed := unparsedAlreadyCounted
	if matchedKey != "" {
		cached, doneOK, doneErr := c.St.DoneGet(matchedKey)
		if doneErr != nil {
			return doneErr
		}
		if doneOK {
			switch c.replayForcedWithTrack(b, u, d, owner, k, cached, run, recTrack) {
			case forcedReplayDone:
				return nil
			case forcedReplayUnparsed:
				if !countedUnparsed {
					run.Counts["digest_unparsed_requeued"]++
					countedUnparsed = true
				}
			default:
				// Raw answer disappeared after index scan: treat as unmatched and fall through to the model.
				if !countedMissing {
					run.Counts["digest_raw_missing"]++
					countedMissing = true
				}
			}
		}
	}
	req, key := c.digestRequestWithLexiconAndLedger(b, u, d, owner, k, sharedLexicon, sharedLedger)
	cached, doneOK, doneErr := c.St.DoneGet(key)
	if doneErr != nil {
		return doneErr
	}
	if doneOK {
		switch c.replayForcedWithTrack(b, u, d, owner, k, cached, run, recTrack) {
		case forcedReplayDone:
			return nil
		case forcedReplaySkipped:
			if cachedOut != nil && cached != nil {
				*cachedOut = append(*cachedOut, dailyCachedPart{d: d, done: cached})
			}
			run.Counts["digest_unchanged"]++
			return nil
		case forcedReplayUnparsed:
			if !countedUnparsed {
				run.Counts["digest_unparsed_requeued"]++
				countedUnparsed = true
			}
		case forcedReplayMissing:
			// Forced rerun hit a current-prompt Done record whose raw answer is missing: count once and re-send.
			if !countedMissing {
				run.Counts["digest_raw_missing"]++
				countedMissing = true
			}
		}
	}
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if _, perr := parseDailyOutput([]byte(resp.Text)); perr != nil {
		var models []string
		if resp.Model != "" {
			models = []string{resp.Model}
		}
		return &model.UnreadableOutputError{
			Message: "unparseable daily JSON: " + perr.Error(),
			Models:  models,
		}
	}
	raw, err := c.St.PutRaw(key, []byte(resp.Text))
	if err != nil {
		return err
	}
	done := &store.Done{Key: key, Step: "daily", Chat: u.Ref, Day: u.Day, At: c.now().UTC().Format(time.RFC3339), Raw: raw,
		Prompt: schema.DailyPrompt, Ruleset: schema.Ruleset, Part: part, Tier: d.Tier}
	for n := range d.Shown {
		done.Shown = append(done.Shown, n)
	}
	sort.Ints(done.Shown)
	fix := func(in schema.RewriteInput) (schema.RewriteOutput, bool) {
		run.Counts["rewrite_calls"]++
		r, err := m.Complete(ctx, model.Request{Step: "rewrite", Tier: tier(c.Config().DailyTier), System: prompts.Rewrite,
			User: schema.Must(in), MaxTokens: rewriteMaxTokens, Schema: prompts.RewriteSchema})
		var out schema.RewriteOutput
		if err != nil || json.Unmarshal([]byte(r.Text), &out) != nil {
			run.Counts["rewrite_failed"]++
			return out, false
		}
		if _, err := c.St.PutRaw(rewriteKey(key), []byte(r.Text)); err != nil {
			c.logf("rewrite of %s not kept: %v", key, err)
		}
		return out, true
	}
	if slices.Contains(c.St.S.ForceReruns, u.Day) {
		c.clearRejectionsForKeys([]string{key})
	}
	c.ingestWithTrack(b, u, d, owner, k, resp.Text, done, run, fix, recTrack)
	c.St.PutDone(done)
	run.Counts["digested"]++
	return nil
}

type forcedReplayStatus uint8

const (
	forcedReplaySkipped forcedReplayStatus = iota
	forcedReplayDone
	forcedReplayMissing
	forcedReplayUnparsed
)

// replayForced checks again, without a model call, an answer kept before for a day queued with force
// (0.2.0-beta.41): the request is the same, so the answer is reused, but the checks may have changed since (a category
// collected now that was refused then). The answer's earlier rejections go and ingest runs over it again; what it
// kept before is found again and not counted twice (a sighting counts once per session and day). False when the day
// is not forced or the stored answer is gone or unparseable.
func (c *Curator) replayForced(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, done *store.Done, run *store.Run) bool {
	return c.replayForcedWithTrack(b, u, d, owner, k, done, run, nil) == forcedReplayDone
}

func (c *Curator) replayForcedWithTrack(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, done *store.Done, run *store.Run, recTrack *recordingDigestTrack) forcedReplayStatus {
	if done.Step != "daily" || !slices.Contains(c.St.S.ForceReruns, u.Day) {
		return forcedReplaySkipped
	}
	raw, err := c.St.Raw(done.Raw)
	if err != nil {
		return forcedReplayMissing
	}
	if _, perr := parseDailyOutput(raw); perr != nil {
		return forcedReplayUnparsed
	}
	c.clearRejectionsForKeys([]string{done.Key})
	c.ingestWithTrack(b, u, d, owner, k, string(raw), done, run, c.storedRewrite(done), recTrack)
	if done.Ruleset != schema.Ruleset {
		done.Ruleset = schema.Ruleset
		c.St.PutDone(done)
	}
	run.Counts["digest_replayed"]++
	if done.Prompt != "" && done.Prompt != schema.DailyPrompt {
		run.Counts["digest_replayed_prior_prompt"]++
	}
	return forcedReplayDone
}

// ingest checks an answer and keeps what passes. It is also what Revalidate replays over stored raw answers.
func (c *Curator) ingest(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, text string, done *store.Done, run *store.Run, fix rewriter) {
	c.ingestWithTrack(b, u, d, owner, k, text, done, run, fix, nil)
}

func (c *Curator) ingestWithTrack(b *graph.Builder, u *Unit, d triage.Decision, owner []string, k *known, text string, done *store.Done, run *store.Run, fix rewriter, recTrack *recordingDigestTrack) {
	out, err := parseDailyOutput([]byte(text))
	if err != nil {
		c.reject(done, "answer", verify.Schema, "", u.Day)
		run.Counts["rejected"]++
		run.Counts["answer_unparsed"]++
		return
	}
	var hints dailyLedgerHints
	_ = json.Unmarshal([]byte(text), &hints)
	c.forgetClaimsForUnitDayOnce(u.Ref, u.Day)

	standaloneRec := false
	if recTrack == nil && isRecordingUnit(u) {
		recTrack = c.beginRecordingDigest(context.Background(), u)
		standaloneRec = true
	}
	prevEntries := snapshotEntries(c.St.S.Entries)
	touched := map[string]bool{}

	current := schema.DailyAtLeast(done.Prompt, 8) // daily/8: observations, impact, language and K13 checks
	var rewritten map[string]bool
	var v2 []extractObsNorm
	if current {
		// The answer as a whole against its schema: counted (the hub asks again for one that does not conform; a
		// model run any other way does not), then every item is checked on its own all the same.
		if errs := verify.Conforms(prompts.DailySchema, text, 3); len(errs) > 0 {
			run.Counts["answer_nonconforming"]++
			c.reject(done, "answer_shape", verify.Schema, strings.Join(errs, "; "), u.Day)
		} else {
			run.Counts["answer_conforming"]++
		}
		// WP-1.3 contract v2 is parsed once here, before wording repair: NonReal
		// observations are deterministically dropped by G10 in ingestObservations,
		// so fixWording must not spend a rewrite model call on them. The same
		// aligned slice is passed to ingestObservations below.
		v2 = parseExtractV2Observations(text, len(out.Observations))
		rewritten = c.fixWording(&out, owner, fix, run, v2)
	}
	w := c.window(u, d.Shown, owner)
	if k != nil {
		for _, p := range u.Meta.People {
			w.Names = append(w.Names, k.people[p])
		}
	}
	dg := &store.Digest{Chat: u.Ref, Day: u.Day, Key: done.Key}
	tier := d.Tier
	if tier == "" {
		tier = done.Tier
	}
	if tier == triage.TierBackground {
		// A group the owner keeps quiet in gives its entities and how they relate, nothing else: what happened
		// there and what was decided is not the owner's record.
		out.Summary = nil
		out.Facts = tierOut(c, done, u, out.Facts, store.Fact, run)
		out.Practices = tierOut(c, done, u, out.Practices, store.Practice, run)
		out.Knowledge = tierOut(c, done, u, out.Knowledge, store.Knowledge, run)
		out.Assertions = structural(c, done, u, out.Assertions, structuralPredicates, run)
	}
	if tier == triage.TierCode {
		// Code review gives no relations: what a pull request references, fixes or depends on is the forge's own
		// links, and what it says about owners is mostly an agent's write-up.
		out.Assertions = structural(c, done, u, out.Assertions, nil, run)
	}
	for _, p := range out.Summary {
		ev, rej, _ := w.Evidence(p.Evidence)
		if rej != "" {
			c.reject(done, "summary", rej, p.Text, u.Day)
			continue
		}
		for i := range ev {
			ev[i].Quote = verify.Redact(ev[i].Quote)
		}
		dg.Points = append(dg.Points, store.Point{Text: verify.Redact(p.Text), Evidence: ev})
	}
	// In a fixed order, so the rejection log and the digest's items come out the same on every run.
	for _, ci := range []struct {
		class string
		items []schema.Item
	}{{store.Fact, out.Facts}, {store.Practice, out.Practices}, {store.Knowledge, out.Knowledge}} {
		class, items := ci.class, ci.items
		for fi, it := range items {
			ev, rej, flags := w.Item(it)
			var sens []string
			if rej == "" && current && class == store.Fact {
				rej, sens = c.factGate(it, ev, owner)
				if rewritten[fmt.Sprintf("f%d", fi)] {
					flags = append(flags, flagRewritten)
				}
			}
			if rej == "" && class == store.Fact {
				sens = ensureFinancePayloadCategory(it, sens)
			}
			allowFinanceMail := class == store.Fact && slices.Contains(sens, entry.CatFinance) && isFinanceTriagedMail(c.St.S, u, d)
			if rej == "" {
				if class == store.Fact && schema.DailyAtLeast(done.Prompt, 8) && slices.Contains(schema.WorldKinds, it.Kind) &&
					(tier == "" || tier == triage.TierOwn || tier == triage.TierEngaged) && aboutKnown(k, it.About) {
					rej = worldGateWithOptions(w, it, ev, k, allowFinanceMail) // a fact about the user's world (5.4)
				} else {
					rej = itemGateWithOptions(w, class, it, ev, k, allowFinanceMail)
				}
			}
			if rej == "" && (tier == triage.TierEngaged || tier == triage.TierCode) && class != store.Fact && !ownLine(w, ev) {
				// In a group the owner takes part in, a way of working or a piece of knowledge is the owner's only
				// when the owner said it: the group's consensus is not the owner's practice. So in code review.
				rej = verify.TierNotAllowed
			}
			if rej == "" && class == store.Fact && current {
				rej = factCheck(it) // a fact that changes nothing the assistant does is not kept
			}
			if rej == "" {
				ev, rej = w.Supply(it.Claim, ev) // its names, numbers and times are in the lines it cites (F1, 9.5)
			}
			if rej == "" && tier == triage.TierCode && class == store.Fact {
				// A pull request's progress (opened, approved, merged) is the forge's own record and soon over.
				rej = verify.TierNotAllowed
			}
			if rej != "" {
				claim := it.Claim
				if rej == verify.DetailNotInEvidence {
					claim = withMissing(claim, w.Missing)
				}
				c.reject(done, class, rej, claim, u.Day)
				run.Counts["rejected"]++
				if rej == verify.TierNotAllowed {
					run.Counts["rejected_tier"]++
				}
				done.Reject++
				continue
			}
			for i := range ev {
				ev[i].Quote = verify.Redact(ev[i].Quote)
			}
			evKept := factEvidence(ev, allowFinanceMail)
			id := c.keepItemWithPrompt(class, it, evKept, flags, u.Day, firstNonEmpty(strings.TrimSpace(done.Prompt), schema.DailyPrompt))
			dg.Items = append(dg.Items, id)
			if current && class == store.Fact {
				we := c.worldEntry(u, k, w, it, evKept, flags, sens)
				we.OriginVersion = entryOriginVersion(done.Prompt)
				if eid := c.Observe(we, run.ID); eid != "" {
					run.Counts["obs:world"]++
					touched[eid] = true
				}
			}
			if len(flags) > 0 {
				done.Flagged++
				run.Counts["flagged"]++
			} else {
				done.Passed++
				run.Counts["passed"]++
			}
			run.Counts[class]++
		}
	}
	// Answers to daily/7 and earlier carry judgements and rules; daily/8 gives them as observations.
	c.ingestJudgements(w, u, tier, out.Judgements, done, run)
	c.ingestRules(w, u, tier, out.Rules, done, run)
	if current {
		// v2 was parsed before wording repair (and NonReal items were skipped by
		// fixWording); ingestObservations applies the G10 hard filter and projection.
		c.ingestObservations(w, u, k, tier, out.Observations, owner, rewritten, done, run, v2)
	}
	if c.Config().Graph {
		c.ingestGraph(b, w, u, out, k, done, run)
	}

	collectTouchedEntries(c.St.S.Entries, prevEntries, u, k, out.Observations, c.language(), touched)
	if current {
		c.recordLedgerObservations(u, out.Observations, hints.Observations, touched, run)
	}
	if recTrack != nil {
		c.stampAndTrackRecordingEntries(recTrack, touched, run.ID)
		if standaloneRec {
			c.finishRecordingDigest(recTrack, u.Day, run, run != nil && run.DryRun)
		}
	}

	at := u.Ref + "@" + u.Day
	if done.Part != "" {
		at += "#" + done.Part
	}
	c.St.S.Digests[at] = dg
}

// selfUnverified: the user's own line in a group or mail while kb.owner is too thin to tell the user's lines and
// mentions there (5.0): ③④⑥ are not taken from it until the user adds their accounts and aliases.
const selfUnverified = "SELF_UNVERIFIED"

// itemGate is what an item may be about, once its citations check out. Legacy PRIVATE_FINANCE hard rejection is
// removed in v0.5: financial facts are tagged CatFinance via Payload-First and controlled at scene-gated exits
// (K22.finance defaults off). An item is kept when at least one of its lines is:
//   - the user's own words (speaker norm.Me after relabelling: ghost-written lines are not), saying something of
//     their own; a practice (④) not from a group or mail while kb.owner is weak (5.0);
//   - another person naming the user (an @-mention or the real name; generic words never count);
//   - for a fact or a piece of knowledge about the user's world (5.4, K7): the other side of a direct chat (said to
//     the user), or a line of a group, mail or thread whose content names one of the user's projects or its alias
//     (K7.group);
//   - for a structured mail billing/finance fact that passed finance triage and carries CatFinance: a non-quoted
//     sender line of the mail (never assistant or agent-draft).
//
// Being in the knowledge base is not a reason: with many contacts everyone in a group is there. A line of an older
// mail quoted inside a message is nobody's here: it is not the outer sender's words, nor the user's.
func itemGate(w *verify.Window, class string, it schema.Item, ev []store.Evidence, k *known) string {
	return itemGateWithOptions(w, class, it, ev, k, false)
}

func itemGateWithOptions(w *verify.Window, class string, it schema.Item, ev []store.Evidence, k *known, allowFinanceMail bool) string {
	// What it rests on: the user's own words, saying something of their own (not only "好" to what was said), or a
	// person addressing the user by name. The assistant, an agent's draft or a bot is never the source, even when it
	// names the user or the user agreed to it (except automated billing/bank mail senders for triaged CatFinance facts).
	assistant, weakSelf := false, false
	for _, e := range ev {
		l := w.All[e.N]
		if speaker.QuotedIn(w.Kind, l.Body, e.Quote) { // mail, and group quote blocks (design v2 §4.2)
			continue
		}
		switch role := voice.Role(l, w.Kind); {
		case role == voice.RoleUser && !voice.Agreement(e.Quote):
			if class == store.Practice && k.selfOff(w) {
				weakSelf = true
				continue
			}
			return ""
		case role == voice.RoleOther && voice.Mentions(l.Body, w.Owner):
			return ""
		case role == voice.RoleOther && class != store.Practice && k.release(w, it, l, e):
			return ""
		case allowFinanceMail && w.Kind == "mail" && class == store.Fact &&
			(role == voice.RoleOther || role == voice.RoleBot) && !voice.Agreement(e.Quote):
			return ""
		case !voice.Source(role) || role == voice.RoleUser:
			assistant = true
		}
	}
	switch {
	case weakSelf:
		return selfUnverified
	case assistant:
		return verify.AssistantSource
	}
	return verify.NotAboutOwner
}

// selfOff: the user's lines in this window may not teach ③④⑥ (a weak kb.owner, a group or mail).
func (k *known) selfOff(w *verify.Window) bool {
	return k != nil && k.weak && (w.Kind == "group" || w.Kind == "mail")
}

// release says whether another person's line supports a fact about the user's world (5.4): the other side of a
// direct chat speaks to the user; in a group, a mail or a thread, only a line whose content (or the claim it
// supports) names one of the user's projects or aliases. Not "the person is in the knowledge base", not everything.
func (k *known) release(w *verify.Window, it schema.Item, l norm.Line, e store.Evidence) bool {
	if k == nil || !k.k7 {
		return false
	}
	if w.Kind == "dm" {
		return true
	}
	if !k.k7group || w.Kind == "bot" {
		return false
	}
	body := l.Body
	if w.Kind == "mail" {
		body = speaker.OwnText(body)
	}
	text := it.Claim + "\n" + body // the content: the line and the claim it supports; not the model's About
	for _, t := range k.topics {
		if voice.Mentions(text, []string{t}) {
			return true
		}
	}
	return false
}

// aboutKnown says whether a fact is about a person or project the knowledge base has: by id, or by a name or alias
// some known entity goes by. It only picks the gate; being known releases nothing by itself (worldGate).
func aboutKnown(k *known, about string) bool {
	about = strings.TrimSpace(about)
	if about == "" || k == nil {
		return false
	}
	if kind, id, ok := strings.Cut(about, "/"); ok {
		return (kind == "people" && k.people[id] != "") || (kind == "projects" && k.projects[id] != "")
	}
	return len(k.byName[norm.Q(about)]) > 0
}

// worldGate is the gate for a fact about the user's world (5.4). It used to take anyone's word when the fact was
// about someone in the knowledge base; with many contacts that let a group's noise back in (verification 2: 17
// released, 3 noise). It now releases by the same rules as itemGate: the user's words, a line naming the user, the
// other side of a direct chat, a group line naming one of the user's projects, or a finance-triaged mail carrying
// CatFinance.
func worldGate(w *verify.Window, it schema.Item, ev []store.Evidence, k *known) string {
	return worldGateWithOptions(w, it, ev, k, false)
}

func worldGateWithOptions(w *verify.Window, it schema.Item, ev []store.Evidence, k *known, allowFinanceMail bool) string {
	return itemGateWithOptions(w, store.Fact, it, ev, k, allowFinanceMail)
}

// sourced keeps the evidence an entry rests on: the user's and other people's lines. The assistant's, agents' and
// bots' lines it cited were context.
func sourced(ev []store.Evidence) []store.Evidence {
	var out []store.Evidence
	for _, e := range ev {
		if voice.Source(e.Role) {
			out = append(out, e)
		}
	}
	return out
}

// factEvidence returns the evidence lines backing a kept fact: sourced() normally, plus non-AI automated mail sender
// lines (RoleBot) when a finance-triaged mail billing fact carrying CatFinance was admitted.
func factEvidence(ev []store.Evidence, allowFinanceMail bool) []store.Evidence {
	out := sourced(ev)
	if len(out) > 0 || !allowFinanceMail {
		return out
	}
	for _, e := range ev {
		if e.Role == voice.RoleBot {
			out = append(out, e)
		}
	}
	return out
}

func (c *Curator) reject(done *store.Done, class, code, claim, day string) {
	// The log keeps what was rejected, never a credential in it (SECRET rejections included).
	c.St.S.Rejections = append(c.St.S.Rejections, store.Rejection{Key: done.Key, Class: class, Code: code, Claim: verify.Redact(claim), Day: day})
}

// keepItem adds an item or adds evidence to the same claim seen before. Identity is the class, what it is about
// and the claim in canonical form, so restating a fact on another day strengthens it instead of copying it.
func (c *Curator) keepItem(class string, it schema.Item, ev []store.Evidence, flags []string, day string) string {
	return c.keepItemWithPrompt(class, it, ev, flags, day, schema.DailyPrompt)
}

func (c *Curator) keepItemWithPrompt(class string, it schema.Item, ev []store.Evidence, flags []string, day, prompt string) string {
	id := "i-" + hash(class, norm.Q(it.About), norm.Q(it.Claim))[:12]
	week := ISOWeek(day)
	items := c.St.MutateItems()
	cur := items[id]
	if cur == nil {
		// Same quotes within 7 days as an existing item of the class: the same observation worded differently.
		if dup := c.sameQuotes(class, ev, day); dup != nil {
			cur, id = dup, dup.ID
		}
	}
	if cur == nil {
		cur = &store.Item{ID: id, Class: class, Claim: it.Claim, About: it.About, Scope: it.Scope, Why: strings.TrimSpace(it.Why), Kind: it.Kind, Impact: strings.TrimSpace(it.Impact), When: it.When,
			Confidence: it.Confidence, Flags: flags, FirstSeen: day, Prompt: firstNonEmpty(strings.TrimSpace(prompt), schema.DailyPrompt), Ruleset: schema.Ruleset}
		switch class {
		case store.Practice:
			cur.Status = "observed"
		default:
			cur.Status = "candidate"
		}
		items[id] = cur
	} else if len(flags) == 0 && len(cur.Flags) > 0 {
		cur.Flags = nil // clean evidence for the same claim outweighs a flagged one
	}
	if cur.Why == "" {
		cur.Why = strings.TrimSpace(it.Why)
	}
	for _, e := range ev {
		if !slices.ContainsFunc(cur.Evidence, func(x store.Evidence) bool { return x.Chat == e.Chat && x.Day == e.Day && x.N == e.N }) {
			cur.Evidence = append(cur.Evidence, e)
		}
	}
	if !slices.Contains(cur.Days, day) {
		cur.Days = append(cur.Days, day)
		sort.Strings(cur.Days)
	}
	if !slices.Contains(cur.Weeks, week) {
		cur.Weeks = append(cur.Weeks, week)
		sort.Strings(cur.Weeks)
	}
	if day > cur.LastSeen {
		cur.LastSeen = day
	}
	if cur.Confidence != "high" && it.Confidence == "high" {
		cur.Confidence = "high"
	}
	cur.Sources = sources(cur.Evidence)
	cur.Updated = day
	promote(cur)
	return id
}

func (c *Curator) sameQuotes(class string, ev []store.Evidence, day string) *store.Item {
	qk := quoteKey(ev)
	for _, it := range c.St.S.Items {
		if it.Class == class && it.Status != "merged" && it.LastSeen >= addDays(day, -7) && quoteKey(it.Evidence) == qk {
			return it
		}
	}
	return nil
}

func quoteKey(ev []store.Evidence) string {
	var qs []string
	for _, e := range ev {
		qs = append(qs, norm.Q(e.Quote))
	}
	sort.Strings(qs)
	return strings.Join(qs, "|")
}

// sources counts independent sources: distinct chats (documents, meetings…), so anything said in one chat counts
// once however many people repeat it there. Chats that carry the same words (the canonical quote text, norm.Q) are
// one source too: a mirrored repository, a message cross-posted to several groups, a mail forwarded to a chat.
func sources(ev []store.Evidence) int {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == x {
			return x
		}
		parent[x] = find(parent[x])
		return parent[x]
	}
	byQuote := map[string]string{} // canonical quote → the first chat it was seen in
	for _, e := range ev {
		if _, ok := parent[e.Chat]; !ok {
			parent[e.Chat] = e.Chat
		}
		q := norm.Q(e.Quote)
		if q == "" {
			continue
		}
		if first, ok := byQuote[q]; ok {
			parent[find(e.Chat)] = find(first)
		} else {
			byQuote[q] = e.Chat
		}
	}
	n := 0
	for ch := range parent {
		if find(ch) == ch {
			n++
		}
	}
	return n
}

// ownKept says whether a fact is one the owner's own words settle alone: a decision or a commitment in their own
// line, stated plainly. Another person's word, or a guess, still needs a second source.
func ownKept(it *store.Item) bool {
	if it.Class != store.Fact || it.Confidence != "high" || (it.Kind != "decision" && it.Kind != "commitment") {
		return false
	}
	return slices.ContainsFunc(it.Evidence, func(e store.Evidence) bool { return e.Role == voice.RoleUser && e.Speaker == norm.Me })
}

// promote moves an item up as its evidence grows. Practices: observed → recurring (seen on two days or from two
// independent sources) → established (seen in two different weeks, or from three sources). Facts and knowledge:
// candidate → active only with two independent sources and no flags, however confident the model was: one chat's
// word is a candidate, not something the assistant relies on.
func promote(it *store.Item) {
	switch it.Class {
	case store.Practice:
		if it.Status == "observed" && (len(it.Days) >= 2 || it.Sources >= 2) {
			it.Status = "recurring"
		}
		if (it.Status == "recurring" || it.Status == "dormant") && (len(it.Weeks) >= 2 || it.Sources >= 3) && len(it.Flags) == 0 {
			it.Status = "established"
		}
	default:
		if it.Status == "candidate" && len(it.Flags) == 0 && (it.Sources >= 2 || ownKept(it)) {
			it.Status = "active"
		}
		if it.Status == "stale" {
			it.Status = "active"
		}
	}
}

// ingestGraph turns verified assertions into graph relations.
func (c *Curator) ingestGraph(b *graph.Builder, w *verify.Window, u *Unit, out schema.DailyOutput, k *known, done *store.Done, run *store.Run) {
	mentionType := map[string]string{}
	for _, mn := range out.Mentions {
		mentionType[norm.Q(mn.Surface)] = mn.Type
	}
	resolve := func(name string, allowed []string, ev *store.Evidence) (string, []string) {
		// A conversation or session is never an entity: its id stands for the project it belongs to, when it has
		// exactly one; otherwise the relation is not written.
		if kind, _, _ := strings.Cut(name, "/"); kind == "chats" || kind == "agents" || name == u.Ref || name == u.Meta.ID || graph.SessionLike(name) {
			if len(u.Meta.Projects) != 1 {
				return "", []string{name}
			}
			name = "projects/" + u.Meta.Projects[0]
			if k.projects[u.Meta.Projects[0]] == "" {
				return "", []string{name}
			}
		}
		if kind, id, ok := strings.Cut(name, "/"); ok && slices.Contains([]string{"people", "projects", "docs", "meetings", "events"}, kind) {
			typ := map[string]string{"people": "person", "projects": "project", "chats": "chat", "docs": "doc", "meetings": "meeting", "events": "meeting"}[kind]
			disp := k.people[id]
			if kind == "projects" {
				disp = k.projects[id]
			}
			if name == u.Ref {
				disp = u.Meta.Name
			}
			if disp == "" {
				disp = id
			}
			nid := b.Seed(typ, name, disp, nil)
			return nid, append([]string{disp}, b.Names(nid)...)
		}
		typ := mentionType[norm.Q(name)]
		if typ == "" && len(allowed) > 0 {
			typ = allowed[0]
		}
		// A name the knowledge base has: seed from it, so nodes point at entities.
		if refs := k.byName[norm.Q(name)]; len(refs) == 1 {
			kind, _, _ := strings.Cut(refs[0], "/")
			if (kind == "people" && typ == "person") || (kind == "projects" && typ == "project") {
				nid := b.Seed(typ, refs[0], name, nil)
				return nid, b.Names(nid)
			}
		}
		nid, ok := b.Resolve(name, typ, "", ev)
		if !ok {
			return "", []string{name}
		}
		return nid, append([]string{name}, b.Names(nid)...)
	}
	proposed := map[string]bool{}
	learn := LearnPeople(c.St.S, unitSource(u))
	for _, a := range out.Assertions {
		pr, ok := b.Reg.Predicates[a.P]
		if !ok && len(a.Evidence) > 0 {
			// A type the user's table does not have yet (5.4): uninformative ones never join; another joins once it
			// came up twice (one unit-day counts once), and this relation is taken from then on.
			name := graph.TypeName(a.P)
			if graph.Uninformative(name) {
				c.reject(done, "assertion", relationEmpty, a.S+" "+a.P+" "+a.O, u.Day)
				run.Counts["rejected"]++
				continue
			}
			var now bool
			c.St.S.Types[entry.World], now = graph.Propose(c.St.S.Types[entry.World], name, proposed[name])
			proposed[name] = true
			if !now {
				c.reject(done, "assertion", typePending, a.S+" "+a.P+" "+a.O, u.Day)
				run.Counts["rejected"]++
				run.Counts["graph_type_proposed"]++
				continue
			}
			pr, ok = graph.Learned(name), true
			b.Reg.Predicates[name] = pr
			a.P = name
			run.Counts["graph_type_learned"]++
		}
		if !ok || len(a.Evidence) == 0 {
			c.reject(done, "assertion", verify.Schema, a.S+" "+a.P+" "+a.O, u.Day)
			run.Counts["rejected"]++
			continue
		}
		if a.S == a.O || (a.P == "collaborates_with" && strings.TrimSpace(a.Attrs["on"]) == "") {
			// "works with" without what they work on says nothing the chat's membership does not.
			c.reject(done, "assertion", relationEmpty, a.S+" "+a.P+" "+a.O, u.Day)
			run.Counts["rejected"]++
			continue
		}
		first := &store.Evidence{Chat: u.Ref, Day: u.Day, N: a.Evidence[0].N, Quote: a.Evidence[0].Quote}
		sID, sNames := resolve(a.S, pr.Subject, first)
		oID, oNames := resolve(a.O, pr.Object, first)
		if sID == "" || oID == "" || !slices.Contains(pr.Subject, b.TypeOf(sID)) || !slices.Contains(pr.Object, b.TypeOf(oID)) {
			c.reject(done, "assertion", verify.Schema, a.S+" "+a.P+" "+a.O, u.Day)
			run.Counts["rejected"]++
			continue
		}
		ev, rej, flags := w.Assertion(a, sNames, oNames, b.TypeOf(sID) == "person")
		if rej == "" && (b.TypeOf(sID) == "person" || b.TypeOf(oID) == "person") {
			rej = c.peopleRelationGate(u, a, learn, b.TypeOf(sID) == "person" && b.TypeOf(oID) == "person")
		}
		if rej != "" {
			c.reject(done, "assertion", rej, a.S+" "+a.P+" "+a.O, u.Day)
			run.Counts["rejected"]++
			continue
		}
		attrs := a.Attrs
		for i := range ev {
			ev[i].Quote = verify.Redact(ev[i].Quote)
		}
		id, outcome := b.Add(sID, a.P, oID, attrs, a.When, ev, a.Confidence, flags, firstNonEmpty(strings.TrimSpace(done.Prompt), schema.DailyPrompt))
		run.Counts["graph_"+outcome]++
		if schema.DailyAtLeast(done.Prompt, 8) && outcome != "conflict" {
			// ⑤ relations are entries too (the graph keeps the knowledge base's side of them).
			if src := sourced(ev); len(src) > 0 {
				re := c.relationEntry(u, k, w, a.S, a.P, a.O, sNames[0], oNames[0], pr.Meaning, src)
				re.OriginVersion = entryOriginVersion(done.Prompt)
				if eid := c.Observe(re, run.ID); eid != "" {
					run.Counts["obs:relation"]++
				}
			}
		}
		if outcome == "conflict" {
			c.proposeGraphConflict(b, id)
		}
	}
}

// Codes of relations not written.
const (
	typePending    = "TYPE_PENDING"        // a new relation type seen once: it joins the user's table the second time
	speakerUnres   = "SPEAKER_UNRESOLVED"  // a relation between people resting on a line whose speaker is not resolved
	peopleLearnOff = "PEOPLE_LEARNING_OFF" // the source's attribution failed its check (K16): no people relations
)

// peopleRelationGate: a relation involving a person is taken only when its source may teach people (K16), and, when
// it is between two people, only from lines whose speaker is resolved (3.2).
func (c *Curator) peopleRelationGate(u *Unit, a schema.Assertion, learn, between bool) string {
	if !learn {
		return peopleLearnOff
	}
	if u.Who == nil || !between {
		return ""
	}
	for _, e := range a.Evidence {
		why := u.WhoWhy[e.N]
		if u.Who[e.N] == "" && (why == speaker.WhyAmbiguous || why == speaker.WhyNone || why == speaker.WhyUnsupported || why == speaker.WhyQuoted) &&
			(u.Entity == "chats" || u.Entity == "recordings") {
			return speakerUnres
		}
	}
	return ""
}

// modelReason is why the model could not be called, as the hub said (model.ErrUnavailable's wrapped message).
func modelReason(err error) string {
	msg := strings.TrimPrefix(err.Error(), model.ErrUnavailable.Error())
	msg = strings.TrimSpace(strings.TrimPrefix(msg, ":"))
	if msg == "" {
		return "hub 没有给扩展用的模型"
	}
	return msg
}

// tokensOf is the estimated size of a unit's whole day, as the triage counts it (for a unit it did not admit).
func tokensOf(u *Unit) int {
	t := 0
	for _, l := range u.Lines {
		t += norm.Tokens(l.Speaker+": "+l.Body) + 4
	}
	return t
}

// tierOut rejects every item of a class a background unit gave: it gives none (TIER_NOT_ALLOWED), and returns nil.
func tierOut(c *Curator, done *store.Done, u *Unit, items []schema.Item, class string, run *store.Run) []schema.Item {
	for _, it := range items {
		c.reject(done, class, verify.TierNotAllowed, it.Claim, u.Day)
		run.Counts["rejected"]++
		run.Counts["rejected_tier"]++
	}
	return nil
}

// structuralPredicates are the relations a background unit may give: who is in what, who owns or reports to whom,
// what depends on or points at what. Decisions, commitments, assignments and blockers are not among them.
var structuralPredicates = []string{"owns", "member_of", "reports_to", "depends_on", "decides", "collaborates_with"}

// structural keeps the relations whose predicate is allowed and rejects the rest (TIER_NOT_ALLOWED).
func structural(c *Curator, done *store.Done, u *Unit, as []schema.Assertion, allowed []string, run *store.Run) []schema.Assertion {
	var out []schema.Assertion
	for _, a := range as {
		if slices.Contains(allowed, a.P) {
			out = append(out, a)
			continue
		}
		c.reject(done, "assertion", verify.TierNotAllowed, a.S+" "+a.P+" "+a.O, u.Day)
		run.Counts["rejected"]++
		run.Counts["rejected_tier"]++
	}
	return out
}

// ownLine says whether one of the cited lines is the owner's own words.
func ownLine(w *verify.Window, ev []store.Evidence) bool {
	for _, e := range ev {
		if voice.Own(w.All[e.N]) {
			return true
		}
	}
	return false
}

// Triage is what the rules say of every unit of a day (no model, nothing kept): for reports and offline reruns
// that compare the tiers. Units the rules leave to the model are given as triage.AI.
func (c *Curator) Triage(ctx context.Context, day string) ([]triage.Decision, error) {
	owner := c.ownerNames(ctx)
	units, err := c.units(ctx, day)
	if err != nil {
		return nil, err
	}
	cfg := c.Config().triage()
	contacts, topics := c.contactSet(), c.topics(c.knownEntities(ctx))
	out := make([]triage.Decision, len(units))
	for i := range units {
		u := &units[i]
		out[i] = triage.Decide(triage.Chat{Entity: u.Entity, Meta: u.Meta, Lines: u.Lines, OwnerRecently: u.OwnerRecently,
			OwnerLast: u.OwnerLast, OwnerNames: owner, Who: u.Who, Contacts: contacts, Topics: topics}, cfg)
		out[i].Chat = u.Ref
		if out[i].Action == triage.Drop {
			out[i].Tokens = tokensOf(u)
		}
	}
	return out, nil
}

// dayRead tells whether the daily pass had model output for the day: a successful call, or a unit read before and
// reused.
func dayRead(metered *model.Metered, run *store.Run) bool {
	if metered != nil && metered.Calls > 0 {
		return true
	}
	return run.Counts["digested"]+run.Counts["digest_unchanged"]+run.Counts["digest_replayed"] > 0
}

// dailyInputWithLedger extends schema.DailyInput with an optional compact rule ledger digest (v0.5 §2.3)
// so empty-ledger requests stay byte-identical while populated ledgers prevent rule fragmentation.
type dailyInputWithLedger struct {
	schema.DailyInput
	LedgerDigest string `json:"ledger_digest,omitempty"`
}

// dailyLedgerObsHint extracts optional ledger_ref / ledger_rel hints emitted by daily extraction models.
type dailyLedgerObsHint struct {
	Facet     string `json:"facet"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Choice    string `json:"choice"`
	LedgerRef string `json:"ledger_ref"`
	LedgerRel string `json:"ledger_rel"`
}

type dailyLedgerHints struct {
	Observations []dailyLedgerObsHint `json:"observations"`
}

func (c *Curator) loadLedger() *ledger.State {
	if c == nil || c.St == nil || c.St.Dir == "" {
		return ledger.NewState()
	}
	ls, err := ledger.LoadState(c.St.Dir)
	if err != nil {
		c.logf("ledger load: %v", err)
		return ledger.NewState()
	}
	return ls
}

// ledgerDigestCache memoizes the compact ledger digest across the digestRequest calls of a daily
// pass (and across passes in the long-lived serve). The cache key is the ledger-state.json
// (mtime, size): ledger.SaveState replaces the file atomically, so every ledger change changes the
// mtime (nanosecond resolution on the supported Linux/macOS filesystems) and usually the size too,
// and the next digest call reloads and re-parses. While the file is unchanged the cached digest is
// byte-identical to a fresh load + Digest, which keeps prefetch-built and sequential-built request
// keys identical. A stat/load failure is never cached, so a transient error retries on the next call.
type ledgerDigestCache struct {
	mu     sync.Mutex
	dir    string
	mod    time.Time
	size   int64
	digest string
	valid  bool
}

// ledgerDigest returns ledger.State.Digest(DefaultDigestMaxRules) for the current ledger file,
// memoized by file mtime+size (see ledgerDigestCache).
func (c *Curator) ledgerDigest() string {
	if c == nil || c.St == nil || c.St.Dir == "" {
		return ledger.NewState().Digest(ledger.DefaultDigestMaxRules)
	}
	lc := &c.ledgerDigestMemo
	lc.mu.Lock()
	defer lc.mu.Unlock()
	path := filepath.Join(c.St.Dir, ledger.File)
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// LoadState treats a missing file as an empty initialized state, whose digest is "".
			lc.dir, lc.mod, lc.size, lc.digest, lc.valid = c.St.Dir, time.Time{}, 0, "", true
			return ""
		}
		return c.loadLedger().Digest(ledger.DefaultDigestMaxRules)
	}
	if lc.valid && lc.dir == c.St.Dir && lc.mod.Equal(fi.ModTime()) && lc.size == fi.Size() {
		return lc.digest
	}
	ls, err := ledger.LoadState(c.St.Dir)
	if err != nil {
		c.logf("ledger load: %v", err)
		return ledger.NewState().Digest(ledger.DefaultDigestMaxRules)
	}
	d := ls.Digest(ledger.DefaultDigestMaxRules)
	lc.dir = c.St.Dir
	lc.mod = fi.ModTime()
	lc.size = fi.Size()
	lc.digest = d
	lc.valid = true
	return d
}

func (c *Curator) saveLedger(ls *ledger.State, dry bool) {
	if dry || c == nil || c.St == nil || c.St.Dir == "" || c.St.NoEvents || ls == nil {
		return
	}
	if err := ledger.SaveState(c.St.Dir, ls); err != nil {
		c.logf("ledger save: %v", err)
	}
}

type entrySnap struct {
	exists  bool
	updated string
	evCount int
	count   int
}

func snapshotEntries(entries map[string]*entry.Entry) map[string]entrySnap {
	out := make(map[string]entrySnap, len(entries))
	for id, e := range entries {
		if e == nil {
			continue
		}
		out[id] = entrySnap{exists: true, updated: e.Updated, evCount: len(e.Evidence), count: e.Count}
	}
	return out
}

func collectTouchedEntries(entries map[string]*entry.Entry, prev map[string]entrySnap, u *Unit, k *known, obs []schema.Observation, lang string, touched map[string]bool) {
	for id, e := range entries {
		if e == nil {
			continue
		}
		s := prev[id]
		if !s.exists || e.Updated != s.updated || len(e.Evidence) != s.evCount || e.Count != s.count {
			touched[id] = true
		}
	}
	// Also capture identical re-observations under a fixed test clock where Updated/Count/len(Evidence) stayed equal.
	for _, o := range obs {
		f := entry.Facet(strings.TrimSpace(o.Facet))
		if !f.Valid() || f == entry.World {
			continue
		}
		person := ""
		if f == entry.People {
			person = personOf(u, k, o.Person)
		}
		candidates := []string{strings.TrimSpace(o.Text)}
		if syn := textFromFields(f, o, lang); syn != "" && syn != candidates[0] {
			candidates = append(candidates, syn)
		}
		for _, txt := range candidates {
			if txt == "" {
				continue
			}
			id := EntryID(f, entry.Action, txt, person)
			if e := entries[id]; e != nil && e.Live() && hasEvidenceAt(e, u.Ref, u.Day) {
				touched[id] = true
			}
		}
	}
}

func hasEvidenceAt(e *entry.Entry, ref, day string) bool {
	for _, ev := range e.Evidence {
		if ev.Ref == ref && (day == "" || ev.Day == day) {
			return true
		}
	}
	return false
}

func isDailyLedgerEligible(e *entry.Entry, hasRef bool) bool {
	if e == nil || !e.Live() || e.Deleted || entry.IsEphemeral(e) || entry.IsAdhocIncidentShell(e) || entry.IsAssistantReportingScript(e) {
		return false
	}
	// S6 assistant notes only backflow into the ledger via corroborated ledger.Map (Option B-S6), never single daily sightings.
	if entry.IsAssistantNote(e.Origin) {
		return false
	}
	if hasRef {
		return true
	}
	if entry.IsGuardrailExempt(e) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(e.Type)) {
	case "guardrail", "boundary", "anti_misread", "cognitive_pattern", "communication_pattern":
		return true
	}
	// v0.6 §3.4.2(B)-5: open all four behavioral facets (Interaction, Judgement, Workflow, Tools)
	// when classified as universal_contract or workflow_policy; env_procedure and ephemeral stay out.
	if entry.IsWorkMethodFacet(e.Facet) && e.Predicate == "" {
		mc := entry.ClassifyMemoryClassV06(e)
		return mc == entry.ClassUniversalContract || mc == entry.ClassWorkflowPolicy
	}
	return false
}

func matchLedgerHint(e *entry.Entry, obs []schema.Observation, hints []dailyLedgerObsHint, lang string) (ref, rel string) {
	if e == nil {
		return "", ""
	}
	eq := norm.Q(e.Text)
	cq := norm.Q(e.Choice)
	// Prefer Block 1B's typed schema.Observation.LedgerRef / LedgerRel fields (already synced with fixWording).
	for _, o := range obs {
		oref := strings.TrimSpace(o.LedgerRef)
		orel := ledger.NormalizeRel(o.LedgerRel)
		if oref == "" && orel == "" {
			continue
		}
		if of := strings.TrimSpace(o.Facet); of != "" && entry.Facet(of) != e.Facet {
			continue
		}
		if oq := norm.Q(o.Text); oq != "" && oq == eq {
			return oref, orel
		}
		if ocq := norm.Q(o.Choice); ocq != "" && (ocq == cq || ocq == eq) {
			return oref, orel
		}
		if sq := norm.Q(textFromFields(e.Facet, o, lang)); sq != "" && sq == eq {
			return oref, orel
		}
	}
	for i, h := range hints {
		href := strings.TrimSpace(h.LedgerRef)
		hrel := ledger.NormalizeRel(h.LedgerRel)
		if href == "" && hrel == "" {
			continue
		}
		if hf := strings.TrimSpace(h.Facet); hf != "" && entry.Facet(hf) != e.Facet {
			continue
		}
		if hq := norm.Q(h.Text); hq != "" && hq == eq {
			return href, hrel
		}
		if hcq := norm.Q(h.Choice); hcq != "" && (hcq == cq || hcq == eq) {
			return href, hrel
		}
		if i < len(obs) {
			if oq := norm.Q(obs[i].Text); oq != "" && oq == eq {
				return href, hrel
			}
			if sq := norm.Q(textFromFields(e.Facet, obs[i], lang)); sq != "" && sq == eq {
				return href, hrel
			}
		}
	}
	return "", ""
}

// recordLedgerObservations feeds newly observed/updated rule and guardrail entries into ledger-state.json,
// backfills e.LedgerRef, and enqueues any deterministic rule proposals (e.g. rule_promote_hard).
func (c *Curator) recordLedgerObservations(u *Unit, obs []schema.Observation, hints []dailyLedgerObsHint, touched map[string]bool, run *store.Run) {
	if len(touched) == 0 || c == nil || c.St == nil || c.St.S == nil {
		return
	}
	var ls *ledger.State
	changed := false
	lang := c.language()
	ids := make([]string, 0, len(touched))
	for id := range touched {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		e := c.St.S.Entries[id]
		href, hrel := matchLedgerHint(e, obs, hints, lang)
		if !isDailyLedgerEligible(e, href != "" || strings.TrimSpace(e.LedgerRef) != "") {
			continue
		}
		if ls == nil {
			ls = c.loadLedger()
		}
		if href != "" && e.LedgerRef == "" {
			e = c.mutateEntry(id)
			e.LedgerRef = href
		}
		// Unified three-path canonical event identity (L0_ID, day, ref) so daily, ledger.Map, and
		// S12b_ledger_map never double-count across out-of-order replays (P0-3).
		uRef, uDay := "", ""
		if u != nil {
			uRef, uDay = u.Ref, u.Day
		}
		sightingID := ledger.CanonicalSightingID(e.ID, uDay, uRef)
		quote := latestEntryQuote(c.St.S, e, uRef, uDay)
		matchedEv := latestEntryEvidence(e, uRef, uDay)
		isViol := entry.IsWorkMethodFacet(e.Facet) &&
			(strings.EqualFold(e.Type, "correction") || strings.TrimSpace(e.Rejected) != "")
		origin := ledger.OriginExtracted
		userConfirmed := entry.IsTrueUserOwned(e)
		switch e.Origin {
		case entry.SelfReport, entry.FromOnboarding:
			origin = ledger.OriginUserAuthored
			userConfirmed = true
		case entry.Seed:
			if strings.EqualFold(strings.TrimSpace(e.TrustLevel), entry.SeedTrustHypothesis) {
				origin = ledger.OriginSeedHypothesis
				userConfirmed = false
			} else {
				origin = ledger.OriginSeedConfirmed
				userConfirmed = true
			}
		}
		scope := "global"
		for _, sc := range e.Scopes {
			if sc.Kind == entry.ScopeGlobal {
				scope = "global"
				break
			}
			if sc.Kind != "" && strings.TrimSpace(sc.Name) != "" {
				scope = sc.Kind + ":" + strings.TrimSpace(sc.Name)
				break
			}
		}
		ar := ledger.RecordWithPolicy(ls, ledger.ObservationEvent{
			EntryID:            sightingID,
			LedgerRef:          e.LedgerRef,
			Rel:                hrel,
			Kind:               ledger.RuleKindOfEntry(e),
			Scope:              scope,
			Text:               e.Shown(),
			Exception:          e.Exception,
			Day:                uDay,
			Scene:              uRef,
			Quote:              quote,
			Origin:             origin,
			Hard:               e.Pinned || (e.Seed != nil && e.Seed.Hard && origin == ledger.OriginSeedConfirmed),
			GuardrailExempt:    entry.IsGuardrailExempt(e),
			Categories:         e.Cats(),
			OriginSpace:        e.OriginSpace,
			IsViolation:        isViol,
			UserConfirmed:      userConfirmed,
			Source:             matchedEv.Source,
			SessionClass:       matchedEv.SessionClass,
			Authority:          matchedEv.Authority,
			Role:               matchedEv.Role,
			Workspace:          matchedEv.Workspace,
			Domain:             e.Domain,
			MemoryClassV06:     entry.ClassifyMemoryClassV06(e),
			PermissionPolarity: entry.ClassifyEntryPermissionPolarity(e, ""),
			IsAdhocShell:       entry.IsAdhocIncidentShell(e),
		}, uDay, c.Config().LedgerPolicy())
		if ar.RuleID == "" || ar.Tombstoned {
			continue
		}
		if r := ls.Resolve(ar.RuleID); r != nil {
			ledger.HydrateFromEntry(r, c.St.S, e)
		}
		changed = true
		if e.LedgerRef != ar.RuleID || e.Clock != entry.ClockGuardrail {
			e = c.mutateEntry(id)
			e.LedgerRef = ar.RuleID
			e.Clock = entry.ClockGuardrail
			c.commitPatch(entry.EvObserve, e, ar.RuleID, "ledger_ref", run.ID, &entry.EventPatch{
				LedgerRef:   entry.StrPtr(ar.RuleID),
				Clock:       entry.ClockPtr(entry.ClockGuardrail),
				KeepUpdated: true,
			})
		}
		if run != nil && run.Counts != nil {
			run.Counts["ledger_recorded"]++
			if ar.Created {
				run.Counts["ledger_created"]++
			} else if ar.Matched {
				run.Counts["ledger_matched"]++
			}
		}
		for _, rp := range ar.Proposals {
			if pid := c.proposeLedgerAction(rp, e); pid != "" && run != nil && run.Counts != nil {
				run.Counts["ledger_proposals"]++
			}
		}
	}
	if changed {
		c.saveLedger(ls, run != nil && run.DryRun)
	}
}

func latestEntryEvidence(e *entry.Entry, ref, day string) entry.Evidence {
	if e == nil || len(e.Evidence) == 0 {
		return entry.Evidence{}
	}
	for i := len(e.Evidence) - 1; i >= 0; i-- {
		ev := e.Evidence[i]
		if ev.Ref == ref && (day == "" || ev.Day == day) {
			return ev
		}
	}
	for i := len(e.Evidence) - 1; i >= 0; i-- {
		if entry.IsNonS6UserQuoteEvidence(e.Evidence[i]) {
			return e.Evidence[i]
		}
	}
	return e.Evidence[len(e.Evidence)-1]
}

func latestEntryQuote(s *store.State, e *entry.Entry, ref, day string) string {
	for i := len(e.Evidence) - 1; i >= 0; i-- {
		ev := e.Evidence[i]
		if ev.Ref == ref && (day == "" || ev.Day == day) {
			if q := s.QuoteOf(ev); strings.TrimSpace(q) != "" {
				return q
			}
		}
	}
	for i := len(e.Evidence) - 1; i >= 0; i-- {
		if q := strings.TrimSpace(s.QuoteOf(e.Evidence[i])); q != "" {
			return q
		}
	}
	return ""
}

// ensureFinancePayloadCategory guarantees Payload-First CatFinance tagging on financial facts even when the model
// left it.Sensitive blank (undoing legacy observe.go PRIVATE_FINANCE stripping so K22.finance scene-gating applies).
func ensureFinancePayloadCategory(it schema.Item, sens []string) []string {
	if slices.Contains(sens, entry.CatFinance) {
		return sens
	}
	payload := entry.PayloadCategories(entry.World, it.Claim, it.Impact)
	if slices.Contains(payload, entry.CatFinance) || voice.Finance(it.Claim) || voice.Finance(it.Impact) {
		return append(slices.Clone(sens), entry.CatFinance)
	}
	return sens
}

// isFinanceTriagedMail reports whether u is a mail unit admitted through financial/billing/transactional triage
// (including Block 1A's M4_finance_mail rule, never marketing, newsletter, or bulk-dropped mail), eligible for
// relaxed NOT_ABOUT_OWNER gating on CatFinance facts.
func isFinanceTriagedMail(st *store.State, u *Unit, d triage.Decision) bool {
	if u == nil || u.Meta.Kind != "mail" {
		return false
	}
	if d.Rule == triage.MBulk || d.Action == triage.Drop {
		return false
	}
	if d.Rule == triage.MFinance {
		return true
	}
	if st != nil {
		if tag := st.Triage[u.Ref]; tag != nil {
			cat := strings.ToLower(strings.TrimSpace(tag.Category))
			if cat == "marketing" || cat == "newsletter" || tag.Admit == "drop" {
				return false
			}
			if tag.Admit == "include" && isFinanceMailCategory(cat) {
				return true
			}
		}
	}
	if isFinanceMailRuleOrReason(d.Rule) || isFinanceMailRuleOrReason(d.Reason) {
		return true
	}
	for _, tag := range u.Meta.Tags {
		if isFinanceMailCategory(strings.ToLower(strings.TrimSpace(tag))) {
			return true
		}
	}
	return false
}

func isFinanceMailCategory(cat string) bool {
	switch cat {
	case "transactional", "finance", "financial", "billing", "bill", "statement", "invoice", "receipt", "财务", "账单":
		return true
	}
	return strings.Contains(cat, "finance") || strings.Contains(cat, "bill") || strings.Contains(cat, "transact")
}

func isFinanceMailRuleOrReason(s string) bool {
	l := strings.ToLower(strings.TrimSpace(s))
	if l == "" {
		return false
	}
	for _, kw := range []string{"finance", "billing", "bill", "transactional", "invoice", "statement", "财务", "账单", "银行"} {
		if strings.Contains(l, kw) {
			return true
		}
	}
	return false
}

// Recording version-upgrade tracking and old-entry retirement (source coverage audit §4 B).

type recordingVersionInfo struct {
	SourceRev      string
	MinutesVersion int
}

type recordingDigestTrack struct {
	ref         string
	recID       string
	unit        Unit
	ver         recordingVersionInfo
	prior       []*entry.Entry
	observed    []*entry.Entry
	observedIDs map[string]bool
}

// isRecordingUnit reports whether u is a recording/transcript unit. The standard
// signals are the KB entity kind and the "recordings/" Ref (which unitCode maps to
// source S11); the adapter meta kind aliases ("recording" / "recordings") are also
// accepted so a recording unit with a non-standard Ref cannot bypass the I-9
// no-correction guard in observe.go (round-1 review P1).
func isRecordingUnit(u *Unit) bool {
	if u == nil {
		return false
	}
	if u.Entity == "recordings" || strings.HasPrefix(u.Ref, "recordings/") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(u.Meta.Kind)) {
	case "recording", "recordings":
		return true
	}
	return false
}

func (c *Curator) beginRecordingDigest(ctx context.Context, u *Unit) *recordingDigestTrack {
	recID := strings.TrimPrefix(u.Ref, "recordings/")
	ver := c.recordingVersion(ctx, u, recID)
	unit := *u
	if unit.Entity == "" {
		unit.Entity = "recordings"
	}
	if strings.TrimSpace(unit.CurrRev) == "" && ver.SourceRev != "" {
		unit.CurrRev = ver.SourceRev
	}
	if strings.TrimSpace(unit.Meta.SourceRev) == "" && ver.SourceRev != "" {
		unit.Meta.SourceRev = ver.SourceRev
	}
	if unit.Meta.MinutesVersion == 0 && ver.MinutesVersion > 0 {
		unit.Meta.MinutesVersion = ver.MinutesVersion
	}
	upgraded := unit.IsRecordingUpgrade() ||
		(unit.PrevRev != "" && ver.SourceRev != "" && unit.PrevRev != ver.SourceRev)
	dirty := c.St != nil && c.St.S != nil && c.St.S.DirtyRecordings[recID] != ""
	hasPriorDone := false
	if c.St != nil && c.St.S != nil {
		hasPriorDone, _ = c.St.DoneHasChat(u.Ref, "daily")
	}
	prior := c.soleRecordingCandidates(u.Ref, ver, upgraded || dirty, hasPriorDone)
	return &recordingDigestTrack{
		ref:         u.Ref,
		recID:       recID,
		unit:        unit,
		ver:         ver,
		prior:       prior,
		observedIDs: map[string]bool{},
	}
}

func (c *Curator) recordingVersion(ctx context.Context, u *Unit, recID string) recordingVersionInfo {
	var ver recordingVersionInfo
	if u != nil {
		if s := strings.TrimSpace(u.CurrRev); s != "" {
			ver.SourceRev = s
		} else if s := strings.TrimSpace(u.Meta.SourceRev); s != "" {
			ver.SourceRev = s
		}
		if u.Meta.MinutesVersion > 0 {
			ver.MinutesVersion = u.Meta.MinutesVersion
		}
	}
	if (ver.SourceRev == "" || ver.MinutesVersion == 0) && c.Src != nil && recID != "" {
		if ctx == nil {
			ctx = context.Background()
		}
		if detail, err := c.Src.Get(ctx, "recordings", recID); err == nil {
			sig, mv := RecordingVersionSig(detail)
			if ver.MinutesVersion == 0 && mv > 0 {
				ver.MinutesVersion = mv
			}
			if ver.SourceRev == "" {
				if sig != "" {
					ver.SourceRev = sig
				} else if meta := kbsrc.DecodeMeta(detail); strings.TrimSpace(meta.SourceRev) != "" {
					ver.SourceRev = strings.TrimSpace(meta.SourceRev)
				}
			}
		}
	}
	if ver.SourceRev == "" && c.St != nil && c.St.S != nil {
		if cur := strings.TrimSpace(c.St.S.Cursors[RecordingCursorKey(recID)]); cur != "" {
			ver.SourceRev = cur
		}
	}
	if ver.MinutesVersion == 0 && ver.SourceRev != "" {
		ver.MinutesVersion = parseMinutesVersionFromRev(ver.SourceRev)
	}
	return ver
}

func parseMinutesVersionFromRev(rev string) int {
	parts := strings.Split(strings.TrimSpace(rev), "|")
	if len(parts) < 2 {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// soleRecordingCandidates returns pre-existing live world/people Candidate entries backed solely by older versions
// of recRef. Multi-source, Stable, Pinned, Seed, or user-owned entries are never eligible for auto-retirement.
func (c *Curator) soleRecordingCandidates(recRef string, ver recordingVersionInfo, dirty, hasPriorDone bool) []*entry.Entry {
	if c == nil || c.St == nil || c.St.S == nil {
		return nil
	}
	matches := func(e *entry.Entry) bool {
		if e == nil || e.Deleted || e.Status != entry.Candidate {
			return false
		}
		if e.Facet != entry.World && e.Facet != entry.People {
			return false
		}
		if entry.IsTrueUserOwned(e) || e.Pinned || e.Origin == entry.Seed || len(e.Evidence) == 0 {
			return false
		}
		for _, ev := range e.Evidence {
			if ev.Ref != recRef {
				return false
			}
			switch {
			case ver.MinutesVersion > 0:
				if ev.MinutesVersion > ver.MinutesVersion {
					return false
				} else if ev.MinutesVersion == ver.MinutesVersion &&
					(ver.SourceRev == "" || ev.SourceRev == "" || ev.SourceRev == ver.SourceRev) {
					return false
				}
			case ver.SourceRev != "":
				if ev.SourceRev == ver.SourceRev {
					return false
				}
			case dirty || hasPriorDone:
				// Recording flagged dirty or previously digested with different content.
			default:
				return false
			}
		}
		return true
	}
	if c.St.HasColdTier() && !c.St.ColdLoaded() {
		coldHits := map[string]bool{}
		_ = c.St.S.StreamColdEntries(true, func(e *entry.Entry) error {
			if matches(e) {
				coldHits[e.ID] = true
			}
			return nil
		})
		if len(coldHits) > 0 {
			_, _ = c.St.FaultInBatch(coldHits)
		}
	}
	var out []*entry.Entry
	for _, id := range sortedKeys(c.St.S.Entries) {
		e := c.St.S.Entries[id]
		if matches(e) {
			out = append(out, e)
		}
	}
	return out
}

func (c *Curator) stampAndTrackRecordingEntries(tr *recordingDigestTrack, touched map[string]bool, runID string) {
	if tr == nil || len(touched) == 0 || c == nil || c.St == nil || c.St.S == nil {
		return
	}
	ids := make([]string, 0, len(touched))
	for id := range touched {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		e := c.St.S.Entries[id]
		if e == nil || e.Deleted {
			continue
		}
		fromRec := false
		needStamp := false
		for i := range e.Evidence {
			if e.Evidence[i].Ref != tr.ref {
				continue
			}
			fromRec = true
			if (tr.ver.SourceRev != "" && e.Evidence[i].SourceRev != tr.ver.SourceRev) ||
				(tr.ver.MinutesVersion > 0 && e.Evidence[i].MinutesVersion != tr.ver.MinutesVersion) {
				needStamp = true
			}
		}
		if !fromRec {
			continue
		}
		if needStamp {
			e = c.mutateEntry(id)
			for i := range e.Evidence {
				if e.Evidence[i].Ref != tr.ref {
					continue
				}
				if tr.ver.SourceRev != "" && e.Evidence[i].SourceRev != tr.ver.SourceRev {
					e.Evidence[i].SourceRev = tr.ver.SourceRev
				}
				if tr.ver.MinutesVersion > 0 && e.Evidence[i].MinutesVersion != tr.ver.MinutesVersion {
					e.Evidence[i].MinutesVersion = tr.ver.MinutesVersion
				}
			}
			now := c.stamp()
			e.Updated = now
			c.commitPatchAt(entry.EvObserve, e, "", "recording version stamp", runID, now, &entry.EventPatch{
				EvSet: slices.Clone(e.Evidence),
			})
		}
		if !tr.observedIDs[e.ID] {
			tr.observedIDs[e.ID] = true
			tr.observed = append(tr.observed, e)
		}
	}
}

func (c *Curator) finishRecordingDigest(tr *recordingDigestTrack, day string, run *store.Run, dry bool) {
	if tr == nil || c == nil || c.St == nil || c.St.S == nil {
		return
	}
	for _, old := range tr.prior {
		if old == nil || old.Deleted || old.Status != entry.Candidate {
			continue
		}
		if isCoveredByRecordingEntries(old, tr.observed, tr.observedIDs) {
			continue
		}
		old = c.mutateEntryPtr(old)
		now := c.stamp()
		old.Status = entry.Retired
		old.StatusAt = day
		if old.ValidTo == "" {
			old.ValidTo = day
		}
		old.Updated = now
		detail := "recording upgraded"
		switch {
		case tr.ver.MinutesVersion > 0:
			detail = fmt.Sprintf("recording upgraded to minutes_version=%d", tr.ver.MinutesVersion)
		case tr.ver.SourceRev != "":
			detail = "recording upgraded to source_rev=" + tr.ver.SourceRev
		}
		runID := ""
		if run != nil {
			runID = run.ID
		}
		c.commitPatchAt(entry.EvInvalid, old, "", detail, runID, now, &entry.EventPatch{
			Status:   entry.StatusPtr(entry.Retired),
			StatusAt: entry.StrPtr(day),
			ValidTo:  entry.StrPtr(old.ValidTo),
		})
		if old.Parent != "" {
			if parent := c.St.S.Entries[old.Parent]; parent != nil && !parent.Deleted {
				parent = c.mutateEntry(old.Parent)
				recount(c.St.S, parent)
				c.commitPatch(entry.EvObserve, parent, old.ID, "member retired on recording upgrade", runID, &entry.EventPatch{
					Recount:     true,
					KeepUpdated: true,
				})
			}
		}
		if run != nil && run.Counts != nil {
			run.Counts["recording_old_entries_retired"]++
		}
	}
	if !dry {
		CommitRecordingUnit(c.St.S, tr.unit)
	}
}

func isCoveredByRecordingEntries(old *entry.Entry, observed []*entry.Entry, observedIDs map[string]bool) bool {
	if observedIDs[old.ID] {
		return true
	}
	oq := norm.Q(old.Text)
	for _, nw := range observed {
		if nw == nil || nw.Facet != old.Facet || nw.Person != old.Person {
			continue
		}
		if oq != "" && norm.Q(nw.Text) == oq {
			return true
		}
		if norm.Jaccard(nw.Text, old.Text) >= 0.70 {
			return true
		}
	}
	return false
}
