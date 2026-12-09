package history

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/provenance"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// History-lane executor for the structured observation contract. It consumes
// the queue/sidecar infrastructure (TypedQueue, MonthlyRawArchive, day
// fingerprints), applies the lane dual rate limits (concurrency ≤2, RPM ≤8),
// the 240 MiB memory yield and the daily-lane yield signal, runs the SAME daily
// extraction contract and the SAME internal/settle pure settler, stamps every
// history evidence row with era=history, and keeps extraction-done markers
// strictly separate from queue collection/ack progress.
//
// The executor is a library engine over injected ports: KBReader reads day
// content, ContractCaller performs the model call (production adapter wraps
// model.Model), HistorySink persists entries/decisions into the extension
// state (the app wiring adapts the curator/store), and SlotPopulationProvider
// supplies the existing slot population so history-era isolation adjudicates
// against live incumbents. The package never writes state.json itself and never
// implements a read-time write-back state machine: reads never mutate entries.

// RunMode is the safe operating mode of one executor run.
type RunMode string

const (
	// ModeShadow extracts, archives, marks done and settles for the quality
	// comparison, but never commits entries to the memory state and never Acks
	// queue items. Archived answers are reusable by pilot/active with zero
	// model calls.
	ModeShadow RunMode = "shadow"
	// ModePilot runs the full pipeline but only for ExecConfig.PilotMonths /
	// PilotChats allow-lists; commits via Sink and Acks processed items.
	ModePilot RunMode = "pilot"
	// ModeActive runs the full queue under the per-run unit budget and gates.
	ModeActive RunMode = "active"
)

// NormalizeRunMode canonicalizes a mode string; unknown values safely default
// to shadow (the most conservative mode).
func NormalizeRunMode(s string) RunMode {
	switch RunMode(strings.ToLower(strings.TrimSpace(s))) {
	case ModePilot:
		return ModePilot
	case ModeActive:
		return ModeActive
	case ModeShadow:
		return ModeShadow
	default:
		return ModeShadow
	}
}

// ExecConfig tunes one RunExecute round. Zero values are filled by
// withDefaults; the whole lane remains off unless the app invokes the executor
// (the existing history_lane.enabled default false is the production gate).
type ExecConfig struct {
	Mode RunMode

	// Now is the run clock (defaults to time.Now); tests pin it.
	Now func() time.Time
	// Sleep injects the rate-limiter wait (tests use a fake advancing clock).
	Sleep SleepFunc

	// Dual rate limits; defaults are the locked 2 / 8.
	MaxConcurrency int
	MaxRPM         int

	// Memory yield threshold in MiB (default 240). MemorySample is the
	// optional deterministic sampler port; nil selects the production live
	// VmRSS sampler with the throttled GC recheck inside NewMemoryGuard.
	MemoryYieldMiB int64
	MemorySample   MemorySampler

	// MaxUnitsPerRun bounds the ranked EXECUTION batch of one round (default
	// 60, aligned with the H0 MaxDaysPerNight default). Remaining items stay
	// pending for later rounds.
	MaxUnitsPerRun int

	// RankScanLimit bounds the larger deterministic SCAN window used to compute
	// WP-3.2 priority signals before the four-level ranking and the top
	// MaxUnitsPerRun execution cut. It defaults to max(MaxUnitsPerRun*8, 500):
	// enough to lift early high-priority units out of a multi-year backlog,
	// while each scanned day's full text is released immediately so the
	// planning phase never retains hundreds of KBDay pages in memory.
	RankScanLimit int

	// Pilot scope (ModePilot): only items whose month is in PilotMonths or
	// whose chat is in PilotChats are processed. Empty lists mean no
	// restriction on that dimension.
	PilotMonths []string
	PilotChats  []string

	// EventPriorityEnabled is the WP-3.2 independent switch. false returns the
	// plain uniform baseline order (no four-tier reordering).
	EventPriorityEnabled bool

	// Language is the BCP-47 target language for the contract input.
	Language string

	// InWindow, when set, gates the whole run to configured low-peak windows;
	// a false result defers the run without processing anything.
	InWindow func(now time.Time) bool

	// YieldCheck is the seamless daily-run / pause cooperation signal.
	YieldCheck YieldFunc

	// VacantSlots supplies currently empty core slot bare names for tier ②.
	VacantSlots func() map[string]bool

	// Corrections is the shared corrections.jsonl log for settlement.
	Corrections []settle.CorrectionEvent
	// Aliases is the deterministic entity alias map applied at settlement.
	Aliases map[string]string

	// Ports.
	Sink       HistorySink
	Population SlotPopulationProvider
	Model      ContractCaller

	Logf func(format string, args ...any)
}

// DefaultExecConfig returns the engine config with the locked safe defaults:
// shadow mode (no state writes), concurrency 2, RPM 8, 240 MiB live-RSS yield
// with the throttled GC recheck (a nil MemorySample selects the production
// sampler inside NewMemoryGuard), 60 units/run, WP-3.2 priority ordering on,
// English contract language. Callers override Mode and the ports as needed;
// the production app wiring maps curate.HistoryLaneConfig onto this struct.
func DefaultExecConfig() ExecConfig {
	return ExecConfig{
		Mode:                 ModeShadow,
		MaxConcurrency:       DefaultExecConcurrency,
		MaxRPM:               DefaultExecRPM,
		MemoryYieldMiB:       DefaultMemoryYieldMiB,
		MaxUnitsPerRun:       60,
		EventPriorityEnabled: true,
		Language:             "en",
		Now:                  time.Now,
		Sleep:                realSleep,
		Logf:                 func(string, ...any) {},
	}
}

func (c ExecConfig) withDefaults() ExecConfig {
	if c.Mode == "" {
		c.Mode = ModeShadow
	}
	c.Mode = NormalizeRunMode(string(c.Mode))
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = DefaultExecConcurrency
	}
	if c.MaxRPM <= 0 {
		c.MaxRPM = DefaultExecRPM
	}
	if c.MemoryYieldMiB <= 0 {
		c.MemoryYieldMiB = DefaultMemoryYieldMiB
	}
	// MemorySample stays nil when the caller did not inject a sampler;
	// NewMemoryGuard then selects DefaultCurrentMemoryMiB (live VmRSS) plus
	// the throttled GC recheck. A non-nil injected sampler stays pure.
	if c.MaxUnitsPerRun <= 0 {
		c.MaxUnitsPerRun = 60
	}
	if c.RankScanLimit <= 0 {
		c.RankScanLimit = max(c.MaxUnitsPerRun*8, 500)
	}
	if c.Language == "" {
		c.Language = "en"
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c
}

// ExecDeps are the injected dependencies of RunExecute.
type ExecDeps struct {
	Store *Store
	KB    KBReader
	// Queue defaults to Store.TypedQueue().
	Queue  *TypedQueue
	Config ExecConfig
}

// UnitOutcome is the per-unit result recorded in ExecReport.
type UnitOutcome struct {
	Chat        string `json:"chat"`
	Day         string `json:"day"`
	Fingerprint string `json:"fingerprint"`
	Key         string `json:"key"`
	Tier        int    `json:"tier"`
	Status      string `json:"status"` // processed | replayed | shadow | yielded | error | skipped
	Replayed    bool   `json:"replayed,omitempty"`
	ModelCalls  int    `json:"model_calls"`
	Entries     int    `json:"entries"`
	Slots       int    `json:"slots"`
	Current     int    `json:"current_values"`
	Historical  int    `json:"historical_values"`
	Acked       bool   `json:"acked"`
	Reason      string `json:"reason,omitempty"`
	Error       string `json:"error,omitempty"`
}

// ExecReport is the structured, deterministic outcome of one executor round.
type ExecReport struct {
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	Mode       string `json:"mode"`

	QueueTailRepaired bool `json:"queue_tail_repaired"`
	DoneTailRepaired  bool `json:"done_tail_repaired"`
	DeferredWindow    bool `json:"deferred_window"`

	BaselineHistoryItems int `json:"baseline_history_items"`
	Scanned              int `json:"scanned"`
	Planned              int `json:"planned"`
	Processed            int `json:"processed"`
	Shadow               int `json:"shadow"`
	Replayed             int `json:"replayed"`
	ModelCalls           int `json:"model_calls"`
	Archived             int `json:"archived"`
	DoneMarked           int `json:"done_marked"`
	EntriesProduced      int `json:"entries_produced"`
	SlotResults          int `json:"slot_results"`
	CurrentValues        int `json:"current_values"`
	HistoricalValues     int `json:"historical_values"`
	Acked                int `json:"acked"`

	Yielded       bool   `json:"yielded"`
	YieldReason   string `json:"yield_reason,omitempty"`
	MemoryPeakMiB int64  `json:"memory_peak_mib"`
	MemoryYields  int    `json:"memory_yields"`

	Outcomes []UnitOutcome `json:"outcomes"`
	Errors   []string      `json:"errors,omitempty"`
}

// HistorySink persists one processed unit's projection. The production adapter
// writes entries through the curator/store event path and applies the settle
// decisions; tests use MemorySink.
type HistorySink interface {
	CommitHistoryUnit(ctx context.Context, p *UnitProjection, mode RunMode) error
}

// SlotPopulationProvider supplies the existing entries (live lane plus
// previously committed pilot/active entries) that settle alongside a new unit.
type SlotPopulationProvider interface {
	SlotPopulation(ctx context.Context) ([]*entry.Entry, error)
}

// filterPilotScope keeps items inside the configured pilot months/chats.
func filterPilotScope(items []QueueItem, cfg ExecConfig) []QueueItem {
	if cfg.Mode != ModePilot || (len(cfg.PilotMonths) == 0 && len(cfg.PilotChats) == 0) {
		return items
	}
	months := map[string]bool{}
	for _, m := range cfg.PilotMonths {
		months[strings.TrimSpace(m)] = true
	}
	chats := map[string]bool{}
	for _, c := range cfg.PilotChats {
		chats[strings.TrimSpace(c)] = true
	}
	out := make([]QueueItem, 0, len(items))
	for _, it := range items {
		if len(months) > 0 && !months[it.Day[:min(7, len(it.Day))]] {
			continue
		}
		if len(chats) > 0 && !chats[it.Chat] {
			continue
		}
		out = append(out, it)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// RunExecute runs one H3 executor round. Per-unit errors are recorded in the
// report and do not abort the round (mirroring RunDiscover); fatal setup errors
// return a non-nil error together with the partial report.
func RunExecute(ctx context.Context, deps ExecDeps) (*ExecReport, error) {
	if deps.Store == nil {
		return nil, errors.New("history: RunExecute requires a Store")
	}
	if deps.KB == nil {
		return nil, errors.New("history: RunExecute requires a KBReader")
	}
	cfg := deps.Config.withDefaults()
	now := cfg.Now()
	nowRFC := now.UTC().Format(time.RFC3339Nano)
	rep := &ExecReport{
		StartedAt: nowRFC,
		Mode:      string(cfg.Mode),
		Outcomes:  []UnitOutcome{},
		Errors:    []string{},
	}
	logf := cfg.Logf
	var errMu sync.Mutex
	addError := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		errMu.Lock()
		rep.Errors = append(rep.Errors, msg)
		errMu.Unlock()
		logf("history executor: %s", msg)
	}
	finish := func() *ExecReport {
		rep.FinishedAt = cfg.Now().UTC().Format(time.RFC3339Nano)
		return rep
	}

	queue := deps.Queue
	if queue == nil {
		queue = deps.Store.TypedQueue()
	}
	done := deps.Store.ExtractDone()

	if repaired, err := queue.RepairTornTail(); err != nil {
		return rep, fmt.Errorf("repair queue tail: %w", err)
	} else {
		rep.QueueTailRepaired = repaired
	}
	if repaired, err := done.RepairTornTail(); err != nil {
		return rep, fmt.Errorf("repair extract-done tail: %w", err)
	} else {
		rep.DoneTailRepaired = repaired
	}

	// Window gate: outside a configured low-peak window the round defers.
	if cfg.InWindow != nil && !cfg.InWindow(now) {
		rep.DeferredWindow = true
		logf("history executor: outside execution window; deferring")
		return finish(), nil
	}

	// Memory pre-check (run start).
	guard := NewMemoryGuard(cfg.MemoryYieldMiB, cfg.MemorySample)
	if yield, miB := guard.ShouldYield(); yield {
		rep.Yielded = true
		rep.YieldReason = "memory_pressure"
		rep.MemoryPeakMiB = miB
		rep.MemoryYields = 1
		logf("history executor: resident memory %d MiB > %d; yielding before run", miB, guard.Threshold())
		return finish(), nil
	} else {
		rep.MemoryPeakMiB = miB
	}

	// Daily-lane / pause yield pre-check.
	ys := &yieldState{}
	if cfg.YieldCheck != nil {
		if y, reason := cfg.YieldCheck(ctx); y {
			rep.Yielded = true
			rep.YieldReason = reason
			return finish(), nil
		}
	}

	pending, err := queue.Pending()
	if err != nil {
		return rep, fmt.Errorf("load pending queue: %w", err)
	}
	historyItems := make([]QueueItem, 0, len(pending))
	for _, it := range pending {
		if it.Era == EraHistory {
			historyItems = append(historyItems, it)
		}
	}
	rep.BaselineHistoryItems = len(historyItems)
	scoped := filterPilotScope(historyItems, cfg)

	// Shadow rounds make cumulative progress across a large backlog: exclude
	// units that already have an extraction-done marker BEFORE bounding the
	// scan window. Otherwise, when the backlog exceeds RankScanLimit and the
	// first window is already done, later units could never enter the scan and
	// done units would still be re-read for signals. A done-lookup error fails
	// open (the unit stays eligible) so a sidecar hiccup cannot stall the lane.
	eligible := scoped
	if cfg.Mode == ModeShadow {
		filtered := make([]QueueItem, 0, len(scoped))
		for _, it := range scoped {
			has, herr := done.Has(QueueKey(it.Chat, it.Day, it.Fingerprint))
			if herr != nil {
				addError("done filter %s: %v", it.Chat, herr)
				filtered = append(filtered, it)
				continue
			}
			if !has {
				filtered = append(filtered, it)
			}
		}
		eligible = filtered
	}

	// Planning scan: walk a BOUNDED window of the eligible baseline order and
	// extract only lightweight priority signals. Each day's full KBDay text is
	// used for the scan and then released (never retained in a dayCache), so
	// the planning phase cannot pin hundreds of day pages against the 240 MiB
	// yield line. The four-level ranker then promotes high-priority units
	// (correction/conflict, core-slot vacancy, event lexicon) from anywhere in
	// the scan window before the execution cut.
	scanWindow := eligible
	if len(scanWindow) > cfg.RankScanLimit {
		scanWindow = scanWindow[:cfg.RankScanLimit]
	}
	rep.Scanned = len(scanWindow)
	signals := make(map[string]QueuePrioritySignal, len(scanWindow))
	for _, it := range scanWindow {
		key := QueueKey(it.Chat, it.Day, it.Fingerprint)
		day, derr := deps.KB.ReadDay(ctx, it.Chat, it.Day)
		if derr != nil {
			addError("scan day for priority %s/%s: %v", it.Chat, it.Day, derr)
			signals[key] = QueuePrioritySignal{}
			continue
		}
		text := strings.Join(CanonicalDayLines(day.Messages), "\n")
		sig := ScanEventSignals(text)
		ps := QueuePrioritySignal{
			CorrectionConflict: ScanCorrectionConflict(text),
			EventHits:          sig.HitCount,
		}
		if cfg.VacantSlots != nil {
			ps.CoreSlotVacancy = UnitCoreVacancy(text, cfg.VacantSlots())
		}
		signals[key] = ps
		// day and text are local to this iteration and become unreachable here.
	}
	signalFn := func(it QueueItem) QueuePrioritySignal {
		if s, ok := signals[QueueKey(it.Chat, it.Day, it.Fingerprint)]; ok {
			return s
		}
		return QueuePrioritySignal{}
	}
	ranked := RankQueueDetailed(scanWindow, signalFn, cfg.EventPriorityEnabled)
	if len(ranked) > cfg.MaxUnitsPerRun {
		ranked = ranked[:cfg.MaxUnitsPerRun]
	}
	rep.Planned = len(ranked)
	if len(ranked) == 0 {
		return finish(), nil
	}

	gate := NewModelGate(cfg.MaxConcurrency, cfg.MaxRPM, cfg.Now, cfg.Sleep)
	var modelCalls atomic.Int64
	var archived atomic.Int64
	var doneMarked atomic.Int64
	var memPeak atomic.Int64
	var memYields atomic.Int64
	memPeak.Store(rep.MemoryPeakMiB)
	// commitMu serializes the state-touching tail (population read + settle +
	// sink commit + queue Ack) across workers. The production store.State is
	// not thread-safe and two workers settling the same slot must observe each
	// other's committed population; the slow model calls and archive appends
	// stay concurrent outside this lock.
	var commitMu sync.Mutex

	processOne := func(r RankedQueueItem) UnitOutcome {
		it := r.Item
		oc := UnitOutcome{
			Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
			Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(r.Tier),
		}
		// Per-unit memory check: yield and leave the item pending.
		if yield, miB := guard.ShouldYield(); yield {
			ys.trigger("memory_pressure")
			recordMemPeak(&memPeak, miB)
			memYields.Add(1)
			oc.Status = "yielded"
			oc.Reason = "memory_pressure"
			return oc
		}
		recordMemPeak(&memPeak, guard.Sample())
		// Per-unit daily-lane yield signal.
		if cfg.YieldCheck != nil {
			if y, reason := cfg.YieldCheck(ctx); y {
				ys.trigger(reason)
				oc.Status = "yielded"
				oc.Reason = reason
				return oc
			}
		}
		if ctx.Err() != nil {
			oc.Status = "skipped"
			oc.Reason = ctx.Err().Error()
			return oc
		}

		nowRFCUnit := cfg.Now().UTC().Format(time.RFC3339Nano)
		month := it.Day
		if len(month) >= 7 {
			month = month[:7]
		}
		var raw string
		replayed := false
		archiveKey := ArchiveKeyFor(it.Chat, it.Day, it.Fingerprint)
		var existingRec ExtractDoneRecord
		hadDone := false

		// 1. Extraction-done marker → zero-model archive replay.
		if rec, has, derr := done.Latest(it.Chat, it.Day, it.Fingerprint); derr != nil {
			addError("done lookup %s: %v", oc.Key, derr)
		} else if has {
			existingRec, hadDone = rec, true
			if text, aerr := loadArchivedAnswer(deps.Store, rec.Month, rec.ArchiveKey); aerr == nil && text != "" {
				raw = text
				replayed = true
				month = rec.Month
				archiveKey = rec.ArchiveKey
			} else if aerr != nil {
				addError("archive replay %s: %v", oc.Key, aerr)
			}
		}

		// 2. Fresh contract extraction through the dual rate gate.
		var prov *schema.Provenance
		if raw == "" {
			if cfg.Model == nil {
				oc.Status = "error"
				oc.Error = "history executor: model caller not configured"
				return oc
			}
			// Only the selected batch's days are read here (the planning scan
			// released its copies); at most MaxUnitsPerRun reads per round.
			day, derr := deps.KB.ReadDay(ctx, it.Chat, it.Day)
			if derr != nil {
				oc.Status = "error"
				oc.Error = derr.Error()
				return oc
			}
			// One shared provenance value feeds BOTH the model input and the
			// archive row below (same source as the live evidence stamping).
			prov = archiveProvenance(ctx, deps, it, day)
			in := BuildDailyInput(it, day, "", cfg.Language, prov)
			req, rerr := RenderContractRequest(it, in)
			if rerr != nil {
				oc.Status = "error"
				oc.Error = rerr.Error()
				return oc
			}
			release, gerr := gate.Acquire(ctx)
			if gerr != nil {
				oc.Status = "error"
				oc.Error = gerr.Error()
				return oc
			}
			answer, merr := cfg.Model.CallContract(ctx, req)
			release()
			if merr != nil {
				oc.Status = "error"
				oc.Error = merr.Error()
				return oc
			}
			raw = answer
			modelCalls.Add(1)
		}
		oc.Replayed = replayed
		if replayed {
			oc.ModelCalls = 0
		} else {
			oc.ModelCalls = 1
		}

		// 3. Project (era stamping + entry/record build) before archiving fresh answers so
		// unparseable or type-mismatched replies never land in history/raw/*.jsonl.gz.
		p, perr := ProjectUnit(it, raw, nowRFCUnit)
		if perr != nil {
			oc.Status = "error"
			oc.Error = "project answer: " + perr.Error()
			return oc
		}
		if !replayed {
			arch, aerr := deps.Store.RawArchive()
			if aerr != nil {
				oc.Status = "error"
				oc.Error = "open raw archive: " + aerr.Error()
				return oc
			}
			if aerr := arch.Append(month, RawEntry{
				Key: archiveKey, Chat: it.Chat, Day: it.Day, At: nowRFCUnit,
				Step: "daily", Prompt: schema.DailyPrompt, Text: raw, Provenance: prov,
			}); aerr != nil {
				oc.Status = "error"
				oc.Error = "archive raw answer: " + aerr.Error()
				return oc
			}
			archived.Add(1)
		}

		// 4-6. State-touching tail serialized across workers: population read,
		// pure settlement, done marker, sink commit and queue Ack all run under
		// commitMu so the non-thread-safe production store sees a consistent
		// order and two workers on the same slot observe each other's commit.
		commitMu.Lock()
		defer commitMu.Unlock()

		// 4. Settle through the shared pure settler with the existing population.
		var population []*entry.Entry
		if cfg.Population != nil {
			pop, perr := cfg.Population.SlotPopulation(ctx)
			if perr != nil {
				addError("slot population %s: %v", oc.Key, perr)
			} else {
				population = pop
			}
		}
		asOf := cfg.Now().Format("2006-01-02")
		SettleUnitProjection(p, population, cfg.Corrections, asOf, cfg.Aliases)

		cur, hist := 0, 0
		for _, sr := range p.SlotResults {
			cur += len(sr.Decision.Current)
			hist += len(sr.Decision.Historical)
		}
		oc.Entries = len(p.Entries)
		oc.Slots = len(p.SlotResults)
		oc.Current = cur
		oc.Historical = hist

		// 5. Durable extraction-done marker (separate from queue ack). A fresh
		// extraction always records one; a replay only records a mode-transition
		// marker (e.g. shadow -> pilot/active) so repeated same-mode replays do
		// not append duplicate lines.
		appendMarker := !replayed || (hadDone && existingRec.Mode != string(cfg.Mode))
		if appendMarker {
			donePrompt := schema.DailyPrompt
			if replayed {
				// RE2-13: zero-model replay preserves the original extraction's
				// prompt version (including "" for pre-E2 shadow records) and
				// never stamps the current binary's prompt onto an older answer.
				donePrompt = existingRec.Prompt
			}
			doneRec := ExtractDoneRecord{
				Key: oc.Key, Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Batch: it.Batch, Mode: string(cfg.Mode), Prompt: donePrompt, At: nowRFCUnit,
				Month: month, ArchiveKey: archiveKey, AnswerBytes: len(raw),
				Observations: p.Observations, NonRealFiltered: p.NonRealFiltered,
				Entries: len(p.Entries), Slots: len(p.SlotResults),
				ModelCalls: oc.ModelCalls, Replayed: replayed,
			}
			if derr := done.Append(doneRec); derr != nil {
				oc.Status = "error"
				oc.Error = "write done marker: " + derr.Error()
				return oc
			}
			doneMarked.Add(1)
		}

		// 6. Commit to memory state only outside shadow; then Ack the queue.
		if cfg.Mode == ModeShadow {
			oc.Status = "shadow"
			return oc
		}
		if cfg.Sink == nil {
			oc.Status = "error"
			oc.Error = "history executor: sink not configured for " + string(cfg.Mode) + " mode"
			return oc
		}
		if cerr := cfg.Sink.CommitHistoryUnit(ctx, p, cfg.Mode); cerr != nil {
			oc.Status = "error"
			oc.Error = "commit unit: " + cerr.Error()
			return oc
		}
		if aerr := queue.Ack(it); aerr != nil {
			oc.Status = "error"
			oc.Error = "ack queue: " + aerr.Error()
			return oc
		}
		oc.Acked = true
		if replayed {
			oc.Status = "replayed"
		} else {
			oc.Status = "processed"
		}
		return oc
	}

	// Worker pool bounded by the concurrency limit.
	workers := cfg.MaxConcurrency
	if workers > len(ranked) {
		workers = len(ranked)
	}
	jobs := make(chan RankedQueueItem)
	var wg sync.WaitGroup
	var mu sync.Mutex
	outcomes := make([]UnitOutcome, 0, len(ranked))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				oc := processOne(r)
				mu.Lock()
				outcomes = append(outcomes, oc)
				mu.Unlock()
			}
		}()
	}
dispatch:
	for _, r := range ranked {
		if ys.stopped() {
			break
		}
		select {
		case jobs <- r:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()

	rep.Outcomes = outcomes
	for _, oc := range outcomes {
		switch oc.Status {
		case "processed":
			rep.Processed++
		case "replayed":
			rep.Replayed++
			rep.Processed++
		case "shadow":
			rep.Shadow++
		case "yielded":
			if rep.YieldReason == "" {
				rep.YieldReason = oc.Reason
			}
			rep.Yielded = true
		case "error":
			addError("unit %s/%s: %s", oc.Chat, oc.Day, oc.Error)
		}
		if oc.Acked {
			rep.Acked++
		}
		rep.EntriesProduced += oc.Entries
		rep.SlotResults += oc.Slots
		rep.CurrentValues += oc.Current
		rep.HistoricalValues += oc.Historical
	}
	rep.ModelCalls = int(modelCalls.Load())
	rep.Archived = int(archived.Load())
	rep.DoneMarked = int(doneMarked.Load())
	rep.MemoryPeakMiB = memPeak.Load()
	rep.MemoryYields = int(memYields.Load())
	if ys.stopped() && rep.YieldReason == "" {
		rep.YieldReason = ys.reasonOr("yield_signal")
		rep.Yielded = true
	}
	if ctx.Err() != nil {
		return finish(), ctx.Err()
	}
	return finish(), nil
}

// loadArchivedAnswer streams one month archive and returns the RawEntry text
// matching archiveKey. A missing key is an error so the caller can fall back
// to a fresh extraction.
func loadArchivedAnswer(store *Store, month, key string) (string, error) {
	arch, err := store.RawArchive()
	if err != nil {
		return "", err
	}
	found := ""
	err = arch.StreamMonth(month, func(e RawEntry) error {
		if e.Key == key {
			found = e.Text
			return ErrStopStream
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("archived answer key %q not found in %s", key, month)
	}
	return found, nil
}

// archiveProvenance resolves the birth-context block for one history unit through
// the SAME shared derivation as the live daily lane (internal/provenance): the
// ref-prefix -> system-code table, tag normalization and metadata session-class
// derivation live in that package, so the history channel keeps no second
// mapping. Bare queue chat IDs are normalized to "chats/<id>" solely in SplitRef
// here; the KB metadata is fetched through the injected adapter with the split
// (entityKind, id). For S1 assistant chats, day.Messages runs the exact shared
// CheckS1Lines cron check when lines are present, and leaves SessionClass empty
// when no lines are available (likewise for untagged S3 agent sessions whose
// SeenSessions/line heuristics are live-only). The shared Derive returns nil
// when every dimension is empty, so the archive row and the model input omit the
// block instead of storing {}.
func archiveProvenance(ctx context.Context, deps ExecDeps, it QueueItem, day KBDay) *schema.Provenance {
	entityKind, id, normRef := provenance.SplitRef(it.Chat)
	var m kbsrc.Meta
	if entityKind != "" && id != "" {
		if ad, ok := deps.KB.(*KBSourceAdapter); ok && ad != nil && ad.Src != nil {
			if detail, err := ad.Src.Get(ctx, entityKind, id); err == nil {
				m = kbsrc.DecodeMeta(detail)
			}
		}
	}
	s1Lines := provenance.S1LinesUnknown
	if strings.HasPrefix(normRef, "chats/persona-") && len(day.Messages) > 0 {
		bodies := make([]string, len(day.Messages))
		for i, msg := range day.Messages {
			bodies[i] = norm.Parse(msg.N, msg.Text).Body
		}
		s1Lines = provenance.CheckS1Lines(bodies)
	}
	return provenance.Derive(provenance.Input{
		Ref:       normRef,
		Kind:      m.Kind,
		Name:      m.Name,
		Space:     m.Space,
		Workspace: provenance.TagValue(m.Tags, "workspace:"),
		Tags:      m.Tags,
		S1Lines:   s1Lines,
	})
}

// recordMemPeak atomically raises the shared peak-memory counter to miB.
func recordMemPeak(peak *atomic.Int64, miB int64) {
	for {
		cur := peak.Load()
		if miB <= cur || peak.CompareAndSwap(cur, miB) {
			return
		}
	}
}

// sortedOutcomeKeys is a test/report helper kept for deterministic ordering
// expectations; outcomes already follow ranked dispatch completion order under
// the worker pool, so callers that need a stable view sort by Key.
func SortOutcomes(out []UnitOutcome) {
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
}
