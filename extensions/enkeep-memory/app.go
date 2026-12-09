package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/convsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/hubapi"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/sources"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memguard"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/portrait"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/profile"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/recall"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/rulebook"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type app struct {
	mu             sync.Mutex
	c              *curate.Curator
	hub            *ext.Hub
	running        string // the run in progress, if any
	lastErr        string
	paused         []string     // a.tried keys of passes that found the model unavailable: tried again after the pause
	tried          []string     // days a daily run started since this process did
	member         bool         // a member hub of a group: the curator runs only on the centre
	changed        int          // kb.changed events since start
	dataDir        string       // the extension's data directory (trials leave their report there)
	asOfDay        string       // optional explicit as-of day (YYYY-MM-DD) from `serve -as-of`; never read from env
	lastTrial      string       // the last trial's summary (dryrun_hub.go)
	source         kbsrc.Source // tests can inject a source before init; production uses the hub
	hubAPI         hubapi.Hub   // the hub beyond the knowledge base: the assistant's runtime, the weekly report's notify
	hubLoc         *time.Location
	hubCaps        atomic.Pointer[[]string]       // immutable snapshot of hub capabilities reported at initialize
	wireAuditEpoch atomic.Uint64                  // monotonic epoch bumped on cache invalidation to reject stale in-flight audit writes
	wireAudit      atomic.Pointer[wireAuditBoard] // latest snapshot-scoped per-pool wire applicability audits
	wireReader     memsrc.WireEntriesReader       // immutable after construction; nil in production (defaults to exitline.ReadingFromEntriesResolved)
	wireReaderKey  string                         // immutable after construction; optional cache key paired with wireReader in tests
	rt             string                         // the assistant's runtime, cached (page_v4.go)
	rtAt           time.Time
	exitDir        string             // where the exit files are when not in the store's directory (the page subcommand)
	route          *model.Route       // initial model route (runtime readers use currentRoute())
	routeRef       *model.RouteRef    // atomic active model route swapped by UpdateConfig without disturbing in-flight calls
	routeStats     *model.Stats       // shared model-routes.json stats preserved across hot route rebuilds
	recalls        *store.RecallLog   // the old enkeep_recall's counts (recall.json, up to 0.2.0-beta.43), with their own lock
	marksMu        sync.Mutex         // the queued marks' file (marks.go)
	rerunsMu       sync.Mutex         // the queued reruns' file (rerun_queue.go)
	done           []doneWrite        // the last actions.do answers by request id (tools.go doOnce)
	ov             *overview.Holder   // the periodic overview's state (overview_app.go); nil: off
	ledMu          sync.RWMutex       // guards lazy init/reads of led across warmMemoryPoolAsync and UI/RPC goroutines
	led            *ledger.Holder     // v0.5 rule & anti-misread guardrail ledger (ledger-state.json); nil: off
	portraitMu     sync.RWMutex       // protects portraitSnap
	portraitSnap   *portrait.Portrait // cached portrait.json snapshot for lock-free UI & memory.entries reads
	memCacheMu     sync.RWMutex       // protects snapshot-keyed PersonPortraits, extras, and ExitTrace caches
	memCache       memorySourceCache  // immutable snapshot-keyed cache (memory_source.go)
	ppSF           personPortraitsSF  // singleflight guard for cold PersonPortraits rebuilds
	extrasSF       extrasBuildSF      // singleflight guard for cold buildExtras rebuilds
	// WP-2.3 frozen W2 surface: w2FreezeMu serializes compilation and the
	// freeze sidecar writes so concurrent memory.entries pages (the hub pages
	// the pool) cannot race the ledger or rebuild the surface per page.
	// w2FreezeCache is the process-local dedup for one freeze key;
	// invalidateMemoryCaches clears it (the disk sidecars stay the durable
	// same-day freeze across restarts).
	w2FreezeMu             sync.Mutex
	w2FreezeCache          *w2FreezeCacheEntry
	lastFast               time.Time           // the correction fast path's last look (curate.RunFast)
	fastRunning            bool                // true while RunFast executes concurrently with Daily/Weekly (v0.7 D8)
	deltaHooksOnce         sync.Once           // binds LiveDelta callbacks onto a.c once
	deltaDrainMu           sync.Mutex          // protects singleflight background LiveDelta drainer & Close() wakeup
	deltaDrainActive       bool                // true while runLiveDeltaDrainWorker is running
	deltaDrainClosed       bool                // set by Close() before closing deltaCloseCh
	deltaCloseCh           chan struct{}       // closed by Close() to unblock waiting LiveDelta drainer
	deltaDrainWG           sync.WaitGroup      // tracks active runLiveDeltaDrainWorker goroutine
	readOnly               bool                // the page subcommand draws views without changing state
	pendingShown           map[string]struct{} // proposal ids displayed while the store lock was busy
	flushingShown          bool                // one background worker is waiting to flush pendingShown
	shownWG                sync.WaitGroup      // tracks any active flushPendingShown worker
	pendingDirtyRecordings map[string]string   // recording id -> reason queued while the store lock was busy
	flushingDirty          bool                // one background worker is waiting to flush pendingDirtyRecordings
	dirtyWG                sync.WaitGroup      // tracks any active flushPendingDirtyRecordings worker
	forgetMu               sync.Mutex          // protects kb.forgotten debounce coalescing queue & timer
	pendingForget          map[string]struct{} // forgotten sources coalesced during debounce window
	forgetTimer            *time.Timer         // debounce timer for kb.forgotten batching
	forgetDebounce         time.Duration       // defaults to kbForgottenDebounceDefault (5s); overridable in tests
	flushingForget         bool                // true while a flushForgottenSources batch is executing
	forgetWG               sync.WaitGroup      // tracks active flushForgottenSources workers
	onForgetBatch          func(sources []string, removed int, err error)
	pubMu                  sync.Mutex            // protects singleflight coalescing async onPublish & pool-warm workers
	pubLatest              *store.State          // latest snapshot pending async overview/portrait refresh
	pubDirty               bool                  // true when pubLatest has not yet been picked up by runPublishWorker
	pubRunning             bool                  // true while the single runPublishWorker goroutine is active
	pubClosed              bool                  // set by Close()/Stop() to prevent new timers/workers during shutdown
	pubDebounce            time.Duration         // defaults to publishRefreshDebounceDefault; <0 skips debounce in tests
	pubTimer               *time.Timer           // coalescing debounce timer before launching runPublishWorker
	pubDoneCh              chan struct{}         // broadcast channel closed whenever pubGenDone advances or closes
	pubGenQueued           uint64                // monotonic counter incremented on each onPublish enqueue
	pubGenDone             uint64                // highest queued generation completed by runPublishWorker
	pubWG                  sync.WaitGroup        // tracks active runPublishWorker goroutine
	warmPending            *store.State          // latest snapshot queued for standalone warmMemoryPoolAsync
	warmRunning            bool                  // singleflight guard for standalone warmMemoryPoolAsync
	warmWG                 sync.WaitGroup        // tracks standalone warmMemoryPoolAsync worker
	onPublishRefreshHook   func(st *store.State) // optional test observer invoked inside runPublishWorker
	idleReclaimMu          sync.Mutex            // protects one-shot idle memguard.Reclaim timer & shutdown flag
	idleReclaimTimer       *time.Timer           // single-shot timer fired once after idleReclaimDelay of inactivity
	idleReclaimClosed      bool                  // set by Close() under idleReclaimMu before waiting on idleReclaimWG
	idleReclaimDelay       time.Duration         // defaults to idleReclaimDelayDefault (30s); overridable in tests
	idleReclaimFn          func(phase string) bool
	idleReclaimWG          sync.WaitGroup
	rbMu                   sync.Mutex             // protects lazily initialized managed rulebook service
	rb                     *rulebook.Service      // zero-local-SSOT managed rulebook service + in-memory short cache
	rbFBMu                 sync.Mutex             // protects transient in-memory UI feedback banners for rulebook actions
	rbFB                   map[string]*rbFeedback // feedback id -> structured write feedback (never persisted to disk)
	rbFBOrder              []string               // FIFO order for bounded feedback eviction
	rbFBSeq                uint64                 // monotonic feedback id sequence
	rbJobsMu               sync.Mutex             // protects rulebook-jobs worker lifecycle
	rbJobsExecMu           sync.Mutex             // serializes rulebook-jobs pending directory execution
	rbJobsClosed           bool                   // set by Close() before waiting on rbJobsWG
	rbJobsCancel           context.CancelFunc     // cancels active rulebook-jobs polling goroutine
	rbJobsWG               sync.WaitGroup         // tracks active rulebook-jobs polling goroutine
	rbJobsInterval         time.Duration          // defaults to rulebookJobPollInterval (5s); overridable in tests
	mainSessionResolver    func(context.Context) (string, error)

	// History Lane H2 sidecar root (history/ under the data dir), lazily opened only when
	// history_lane.enabled is true and a chats kb.changed hint arrives. Nil until then, so
	// a default install creates no history/ directory and performs zero sidecar writes.
	histMu    sync.Mutex
	histStore *history.Store
	// histBundle is the mounted lane model chain (dedicated model override + private
	// model.Limiter), rebuilt only when the lane routing/limit signature changes.
	histBundle *historyLaneBundle
	// histRunning guards one in-process executor round at a time; histNightKey/
	// histNightCalls implement the per-night model-call budget across rounds;
	// histLastDiscover throttles the scheduled discovery reconciliation.
	histRunning      bool
	histNightKey     string
	histNightCalls   int
	histLastDiscover time.Time
	// histSeams overrides the production ports in tests (fake caller/sink/population/clock).
	histSeams *historyRunSeams
	// dailyBackoff tracks per-day consecutive non-paused daily failure backoff under a.mu (0.7.8).
	dailyBackoff map[string]dailyBackoffState
	// claimsLogMu protects the latest sanitized applicability-corrections log
	// readability status surfaced in enkeep_rerun_status when claims_read=on.
	claimsLogMu     sync.Mutex
	claimsLogHealth claimsLogHealthSnapshot
	// Optional test hooks (nil in production).
	statCorrectionLog     func(string) (os.FileInfo, error)
	onAfterClaimsSnapshot func()
}

type claimsLogHealthSnapshot struct {
	unreadable bool
	stopped    bool
	issueCount int
	reason     string
}

const (
	kbForgottenDebounceDefault    = 5 * time.Second
	publishRefreshDebounceDefault = 50 * time.Millisecond
	idleReclaimDelayDefault       = 30 * time.Second
)

func newApp() *app { return &app{} }

func (a *app) init(ctx context.Context, in *ext.Init, hub *ext.Hub) (map[string]any, error) {
	cfg, err := parseAppConfig(in.InitializeParams.Config)
	if err != nil {
		return nil, err
	}
	info := in.Info()
	dir := info.DataDir
	if dir == "" { // a hub always gives one; without it (tests, a remote run) the state lives in a fresh temp dir
		if dir, err = os.MkdirTemp("", "enkeep-memory-"); err != nil {
			return nil, err
		}
	}
	installOpsTerms(dir) // before the store loads: classification reads the deployment's own ops terms
	if fi, serr := os.Stat(filepath.Join(dir, "state.json")); serr == nil && fi.Size() > 0 {
		memguard.PrepareStartupLimit(fi.Size())
	}
	st, err := store.Open(dir)
	if err != nil {
		return nil, err
	}
	memguard.ConvergeAfterStartup()
	tz := cfg.Timezone
	if tz == "" {
		tz = in.Hub.Timezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.Local
	}
	a.hub = hub
	a.dataDir = info.DataDir
	a.hubLoc = loc // the weekly report goes by the hub's own time zone
	if hl, err := time.LoadLocation(in.Hub.Timezone); err == nil && in.Hub.Timezone != "" {
		a.hubLoc = hl
	}
	a.member = in.Hub.Role == "member"
	a.setHubCapabilities(in.Hub.Capabilities)
	// The knowledge base, and the user's Persona conversations (assistant.read; without the grant they are left out).
	// The hub's other sources (agent sessions, cards, to-dos, "about me", memory) over its HTTP API with the
	// extension's token; without one, none of them, each noted on the sources card.
	var collect curate.Collector
	var src kbsrc.Source = a.source
	if src == nil {
		withConversations := convsrc.With(kbsrc.Hub{H: hub, Ext: info.ID}, convsrc.Hub{H: hub}, loc)
		withConversations.Logf = func(f string, args ...any) { log.Printf("enkeep-memory: "+f, args...) }
		var h hubapi.Hub = hubapi.None{}
		if hh := hubapi.FromEnv(); hh != nil {
			hh.Call = hub.Call // assistant.memory (H2) is an RPC, not a route
			h = hh
		}
		a.hubAPI = h
		more := sources.With(withConversations, h, loc)
		more.Logf = withConversations.Logf
		src, collect = more, more
	}
	// The model route (docs/model-routes.md): each call names its model and falls back by length; its counts are kept
	// in model-routes.json beside the state and shown by enkeep_rerun_status.
	a.routeStats = model.OpenStats(dir, time.Now())
	a.routeStats.Loc = loc // the cost lines' days are the hub's
	route := a.buildRoute(cfg, dir, loc)
	a.route = route
	a.routeRef = model.NewRouteRef(route)
	a.c = &curate.Curator{Src: src, Model: model.Hub{H: hub, Extension: info.ID, Route: route, RouteRef: a.routeRef}, St: st, Cfg: cfg, Loc: loc,
		Lang: in.Hub.Locale, Extension: info.ID, Logf: func(f string, args ...any) { log.Printf(f, args...) }, Live: &curate.Live{},
		Collect: collect, Hub: a.hubAPI, Cards: curate.PeopleCards{},
		// Four calls at once in the daily pass: what the project's limit allows (model.LimitConcurrent, design v2
		// §4.7); every call still waits for a turn of the shared limiter, reruns behind the scheduled passes.
		Workers: model.LimitConcurrent}
	overview.SetExitApplicabilityMerge(a.applicabilityMergeMode())
	a.c.SetPauseBackground(cfg.PauseBackground)
	a.ensurePostWeeklyHooks()
	a.openOverview(st.Dir) // before the first snapshot: its light refresh runs on every one
	a.openLedger(st.Dir)   // v0.5 rule & guardrail ledger sidecar; missing file initializes smoothly
	a.openPortrait(st.Dir) // v0.5 10-dimension self-portrait sidecar; missing file initializes smoothly
	a.installColdKeep()    // the cold tier leaves hot what the ledger, overview and portrait rest on
	a.c.OnPublish = a.onPublish
	a.ensureLiveDeltaHooks()
	st.Lock() // nothing runs yet: the health page's first snapshot
	if !a.readOnly {
		if curate.NeedsClaimsRollbackRecovery(st) {
			if recRep, rerr := curate.RecoverClaimsFromEvents(st); rerr != nil {
				log.Printf("enkeep-memory: claims rollback recovery: %v", rerr)
			} else if recRep.Rebuilt > 0 || recRep.Refrozen > 0 || recRep.Refused > 0 {
				log.Printf("enkeep-memory: claims rollback recovery: rebuilt=%d refrozen=%d refused=%d archive_truncated=%d",
					recRep.Rebuilt, recRep.Refrozen, recRep.Refused, recRep.ArchiveTruncated)
				if serr := st.Save(); serr != nil {
					log.Printf("enkeep-memory: save after claims rollback recovery: %v", serr)
				}
			}
		}
		a.recalls = store.OpenRecall(st.Dir, st.S.Recall)
		st.S.Recall = nil // moved to recall.json; dropped from state.json at its next save
		if prev, err := profile.Load(st.Dir); err == nil && prev == nil && len(st.S.Entries) > 0 {
			lang := cfg.Language
			if lang == "" {
				lang = in.Hub.Locale
			}
			_ = profile.Save(st.Dir, profile.BuildWith(st.S, a.c.ProfileInput, time.Now(), lang))
		}
		a.seedPortraitAtStart(st.S, st.Dir)
	}
	a.c.Publish()
	st.Unlock()
	memguard.Reclaim("startup")
	if !a.readOnly {
		go a.applyMarks(context.WithoutCancel(ctx)) // marks a pass's run left queued when the process stopped
		a.scheduleLiveDeltaDrain()                  // replay any un-drained live-delta.jsonl left by a prior crash
		go a.applyReruns()                          // rerun requests a pass's run left queued when the process stopped
		go a.recover(ctx)
		go a.migrate(ctx)
		if !a.member {
			go a.schedule(ctx)
			a.startRulebookJobWorker(ctx)
		}
	}
	go func() {
		<-ctx.Done()
		a.Close()
	}()
	// The connector the manifest declares (the rerun tools, tools.go), said back to the hub as the program's own.
	return map[string]any{"connectors": manifestConnectors()}, nil
}

func (a *app) isClosed() bool {
	if a == nil {
		return true
	}
	a.pubMu.Lock()
	closed := a.pubClosed
	a.pubMu.Unlock()
	return closed
}

// Stop stops background async refresh/debounce timers and waits gracefully for all background workers to exit.
func (a *app) Stop() {
	a.Close()
}

// Close stops pending timers and waits gracefully for all async publish/warm/forget/flush workers so shutdown
// and tests never leak goroutines or race with temporary directory cleanup.
func (a *app) Close() {
	if a == nil {
		return
	}
	a.pubMu.Lock()
	a.pubClosed = true
	if a.pubTimer != nil {
		a.pubTimer.Stop()
		a.pubTimer = nil
	}
	a.pubLatest = nil
	a.pubDirty = false
	a.warmPending = nil
	a.notifyPubWaitersLocked()
	a.pubMu.Unlock()

	a.forgetMu.Lock()
	if a.forgetTimer != nil {
		a.forgetTimer.Stop()
		a.forgetTimer = nil
	}
	clear(a.pendingForget)
	a.forgetMu.Unlock()

	a.idleReclaimMu.Lock()
	a.idleReclaimClosed = true
	if a.idleReclaimTimer != nil {
		a.idleReclaimTimer.Stop()
		a.idleReclaimTimer = nil
	}
	a.idleReclaimMu.Unlock()

	a.rbJobsMu.Lock()
	a.rbJobsClosed = true
	if a.rbJobsCancel != nil {
		a.rbJobsCancel()
		a.rbJobsCancel = nil
	}
	a.rbJobsMu.Unlock()

	a.deltaDrainMu.Lock()
	a.deltaDrainClosed = true
	if a.deltaCloseCh != nil {
		close(a.deltaCloseCh)
		a.deltaCloseCh = nil
	}
	a.deltaDrainMu.Unlock()

	a.pubWG.Wait()
	a.warmWG.Wait()
	a.forgetWG.Wait()
	a.shownWG.Wait()
	a.dirtyWG.Wait()
	a.idleReclaimWG.Wait()
	a.rbJobsWG.Wait()
	a.deltaDrainWG.Wait()
	if a.c != nil && a.c.St != nil {
		_ = a.c.St.Close()
	}
}

// cancelIdleReclaim stops any pending one-shot idle reclaim timer when new write activity starts.
func (a *app) cancelIdleReclaim() {
	if a == nil {
		return
	}
	a.idleReclaimMu.Lock()
	if a.idleReclaimTimer != nil {
		a.idleReclaimTimer.Stop()
		a.idleReclaimTimer = nil
	}
	a.idleReclaimMu.Unlock()
}

// reclaimOrScheduleIdle attempts an immediate memguard.Reclaim; if skipped by cooldown, it arms a single
// one-shot timer (default 30s) that runs memguard.Reclaim("idle") once without spinning or repeating.
func (a *app) reclaimOrScheduleIdle(phase string) {
	if a == nil || a.isClosed() {
		return
	}
	a.idleReclaimMu.Lock()
	if a.idleReclaimClosed {
		a.idleReclaimMu.Unlock()
		return
	}
	fn := a.idleReclaimFn
	if fn == nil {
		fn = memguard.Reclaim
	}
	if a.idleReclaimTimer != nil {
		a.idleReclaimTimer.Stop()
		a.idleReclaimTimer = nil
	}
	delay := a.idleReclaimDelay
	if delay <= 0 {
		delay = idleReclaimDelayDefault
	}
	a.idleReclaimMu.Unlock()

	if fn(phase) {
		return
	}
	a.idleReclaimMu.Lock()
	if a.idleReclaimClosed || a.isClosed() {
		a.idleReclaimMu.Unlock()
		return
	}
	if a.idleReclaimTimer != nil {
		a.idleReclaimTimer.Stop()
	}
	a.idleReclaimTimer = time.AfterFunc(delay, a.runIdleReclaim)
	a.idleReclaimMu.Unlock()
}

func (a *app) runIdleReclaim() {
	a.idleReclaimMu.Lock()
	a.idleReclaimTimer = nil
	if a.idleReclaimClosed || a.isClosed() {
		a.idleReclaimMu.Unlock()
		return
	}
	fn := a.idleReclaimFn
	if fn == nil {
		fn = memguard.Reclaim
	}
	a.idleReclaimWG.Add(1)
	a.idleReclaimMu.Unlock()
	defer a.idleReclaimWG.Done()

	if a.runningNow() != "" {
		return
	}
	fn("idle")
}

// manifestConnectors is the manifest's contributes.connectors, as written there.
func manifestConnectors() json.RawMessage {
	var m struct {
		Contributes struct {
			Connectors json.RawMessage `json:"connectors"`
		} `json:"contributes"`
	}
	_ = json.Unmarshal(manifest, &m)
	return m.Contributes.Connectors
}

// schedule runs the daily pass at daily_at for the day before, and the weekly pass on Mondays at weekly_at for the
// ISO week before. After a restart it catches up the most recent missed run of each, not every missed one.
func (a *app) schedule(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		a.tick(ctx)
		// W3 History Lane: after primary-pass scheduling, launch a low-priority
		// lane round when enabled/in-window; the hook itself is a zero-cost no-op
		// for the default disabled config and yields to any primary pass.
		a.maybeRunHistory(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// fast runs the correction fast path (curate.RunFast) independently of a.running and c.runMu,
// appending directly to live-delta.jsonl so real-time corrections reach Band 0 and local recall
// immediately even while Daily/Weekly runs (v0.7 D8).
func (a *app) fast(ctx context.Context) {
	a.ensureLiveDeltaHooks()
	a.mu.Lock()
	if a.fastRunning {
		a.mu.Unlock()
		return
	}
	a.fastRunning = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.fastRunning = false
		a.mu.Unlock()
	}()
	if _, err := a.c.RunFast(ctx); err != nil {
		log.Printf("enkeep-memory: fast path: %v", err)
	}
}

func (a *app) backgroundPaused() bool {
	return a.c != nil && a.c.BackgroundPaused()
}

// SetPauseBackground toggles pause_background at runtime so an in-progress pass yields at the next safe
// checkpoint boundary and automatic scheduling suspends immediately.
func (a *app) SetPauseBackground(paused bool) {
	if a.c == nil {
		return
	}
	a.c.SetPauseBackground(paused)
}

// cfg returns a shallow copy of the active curator configuration under Curator.cfgMu.
// When a or a.c is nil, cfg returns the zero curate.Config{} (not curate.Defaults()).
// cfg never acquires a.mu, so callers already holding a.mu may call it safely (lock order: a.mu -> c.cfgMu).
func (a *app) cfg() curate.Config {
	if a == nil || a.c == nil {
		return curate.Config{}
	}
	return a.c.Config()
}

// UpdateConfig hot-applies runtime scheduling, pause_background and standing_auto_promote configuration updates.
func (a *app) UpdateConfig(raw json.RawMessage) error {
	if a.c == nil {
		return nil
	}
	cfg, err := parseAppConfig(raw)
	if err != nil {
		return err
	}
	wasPaused := a.c.BackgroundPaused()
	a.c.SetPauseBackground(cfg.PauseBackground)
	a.mu.Lock()
	old := a.cfg()
	dailyAtChanged := old.DailyAt != cfg.DailyAt
	promoteChanged := old.StandingAutoPromote != cfg.StandingAutoPromote
	ovStandingChanged := old.OverviewStanding != cfg.OverviewStanding
	standingProfileChanged := old.StandingProfile != cfg.StandingProfile
	settleV2Changed := old.SettleV2 != cfg.SettleV2
	applicabilityMergeChanged := old.ApplicabilityMerge != cfg.ApplicabilityMerge
	claimsReadChanged := old.ClaimsReadMode() != cfg.ClaimsReadMode()
	selfcardAtlasChanged := old.SelfcardAtlas != cfg.SelfcardAtlas
	wireApplicabilityChanged := old.WireApplicability != cfg.WireApplicability
	modelRouteChanged := old.ModelRoute != cfg.ModelRoute ||
		!slices.Equal(old.ModelPrimary, cfg.ModelPrimary) ||
		old.ModelLong != cfg.ModelLong ||
		old.ModelShort != cfg.ModelShort ||
		!slices.Equal(old.ModelFallback, cfg.ModelFallback) ||
		old.ModelLongAbove != cfg.ModelLongAbove ||
		old.ModelTimeout != cfg.ModelTimeout
	nextPrimary := slices.Clone(cfg.ModelPrimary)
	nextFallback := slices.Clone(cfg.ModelFallback)
	// Update all hot-reloaded fields under Curator.cfgMu with pure field assignments only;
	// slice fields are replaced wholesale (never mutated in place).
	a.c.UpdateConfig(func(cf *curate.Config) {
		cf.DailyAt = cfg.DailyAt
		cf.WeeklyAt = cfg.WeeklyAt
		cf.HistoryLane = cfg.HistoryLane
		cf.StandingAutoPromote = cfg.StandingAutoPromote
		cf.OverviewStanding = cfg.OverviewStanding
		cf.StandingProfile = cfg.StandingProfile
		cf.SettleV2 = cfg.SettleV2
		cf.ApplicabilityMerge = cfg.ApplicabilityMerge
		cf.ApplicabilityMergeCoercedFromConfig = cfg.ApplicabilityMergeCoercedFromConfig
		cf.ClaimsRead = cfg.ClaimsRead
		cf.SelfcardAtlas = cfg.SelfcardAtlas
		cf.WireApplicability = cfg.WireApplicability
		cf.ModelRoute = cfg.ModelRoute
		cf.ModelPrimary = nextPrimary
		cf.ModelLong = cfg.ModelLong
		cf.ModelShort = cfg.ModelShort
		cf.ModelFallback = nextFallback
		cf.ModelLongAbove = cfg.ModelLongAbove
		cf.ModelTimeout = cfg.ModelTimeout
	})
	if dailyAtChanged || (wasPaused && !cfg.PauseBackground) {
		clear(a.dailyBackoff)
	}
	// Model route hot-apply: rebuild an immutable *model.Route sharing persistent routeStats and
	// swap it atomically via routeRef so in-flight calls finish on their snapshotted route while
	// the next call uses the updated settings without restarting the extension.
	if modelRouteChanged {
		dir := a.dataDir
		if dir == "" && a.c.St != nil {
			dir = a.c.St.Dir
		}
		loc := a.c.Loc
		if loc == nil {
			loc = a.hubLoc
		}
		if a.routeStats == nil && a.route != nil && a.route.Stats != nil {
			a.routeStats = a.route.Stats
		}
		nextRoute := a.buildRoute(cfg, dir, loc)
		if a.routeRef != nil {
			a.routeRef.Set(nextRoute)
		} else {
			a.routeRef = model.NewRouteRef(nextRoute)
			if h, ok := a.c.Model.(model.Hub); ok {
				h.Route = nextRoute
				h.RouteRef = a.routeRef
				a.c.Model = h
			}
		}
	}
	a.mu.Unlock()
	if promoteChanged || ovStandingChanged || standingProfileChanged || selfcardAtlasChanged || wireApplicabilityChanged {
		a.invalidateMemoryCaches()
	}
	if modelRouteChanged {
		log.Printf("enkeep-memory: model route updated (mode=%s, primary=%d, fallback=%d)",
			cfg.ModelRoute, len(cfg.ModelPrimary), len(cfg.ModelFallback))
	}
	if promoteChanged {
		log.Printf("enkeep-memory: standing_auto_promote is now %s", a.standingPromoteMode())
	}
	if ovStandingChanged {
		log.Printf("enkeep-memory: overview_standing is now %s", a.overviewStandingMode())
	}
	if standingProfileChanged {
		log.Printf("enkeep-memory: standing_profile is now %s", a.standingProfile())
	}
	if settleV2Changed {
		log.Printf("enkeep-memory: settle_v2 is now %s", cfg.SettleV2Mode())
	}
	if applicabilityMergeChanged {
		// The cached portrait was built under the previous mode (guardrail source
		// spaces differ between off and on), so drop it and the memory caches; the
		// next read rebuilds under the new mode.
		overview.SetExitApplicabilityMerge(a.applicabilityMergeMode())
		a.portraitMu.Lock()
		a.portraitSnap = nil
		a.portraitMu.Unlock()
		a.invalidateMemoryCaches()
		log.Printf("enkeep-memory: applicability_merge is now %s", a.applicabilityMergeMode())
	}
	if claimsReadChanged {
		mode := cfg.ClaimsReadMode()
		a.portraitMu.Lock()
		a.portraitSnap = nil
		a.portraitMu.Unlock()
		a.invalidateMemoryCaches()
		log.Printf("enkeep-memory: claims_read is now %s", mode)
	}
	if selfcardAtlasChanged {
		log.Printf("enkeep-memory: selfcard_atlas is now %t", cfg.SelfcardAtlasOn())
	}
	if wireApplicabilityChanged {
		enabled := cfg.WireApplicabilityOn()
		caps := a.hubCapabilities()
		active := enabled && memsrc.HubSupportsWireApplicability(caps)
		reincluded := active && memsrc.HubSupportsWireReincluded(caps)
		log.Printf("enkeep-memory: wire_applicability is now %t (active=%t, reincluded=%t)",
			enabled, active, reincluded)
	}
	if cfg.PauseBackground {
		log.Printf("enkeep-memory: pause_background enabled; automatic background tasks paused")
	} else {
		log.Printf("enkeep-memory: pause_background disabled; automatic scheduling active")
	}
	return nil
}

func (a *app) scheduleTimes() (dailyAt, weeklyAt string) {
	cfg := a.cfg()
	return cfg.DailyAt, cfg.WeeklyAt
}

// hasPendingWeeklyCheckpoint reports whether an unfinished weekly-checkpoint.json exists for week (including
// the S11->S12 boundary where S11 already wrote State.Runs but S12a/S12b/S12c have not all finished yet).
func (a *app) hasPendingWeeklyCheckpoint(week string) bool {
	if a.c == nil || a.c.St == nil || a.c.St.Dir == "" {
		return false
	}
	cp, err := curate.LoadWeeklyCheckpoint(a.c.St.Dir)
	if err != nil || cp == nil {
		return false
	}
	if week != "" && cp.Week != week {
		return false
	}
	return !cp.HasCompleted(curate.StageS11AutoApplyFinalize) || !cp.HasCompleted(curate.StageS12SynthPostWeekly)
}

func (a *app) weeklyCheckpoint() *curate.WeeklyCheckpoint {
	if a.c == nil || a.c.St == nil || a.c.St.Dir == "" {
		return nil
	}
	cp, err := curate.LoadWeeklyCheckpoint(a.c.St.Dir)
	if err != nil {
		return nil
	}
	return cp
}

// runtimeHealth computes lock-free runtime memory, hot/cold storage sizes, and §2.4.3 alerts.
func (a *app) runtimeHealth() memguard.RuntimeHealth {
	sample := memguard.Sample()
	var stateBytes int64
	var evStats store.EventLogStats
	if a.c != nil && a.c.St != nil {
		stateBytes = a.c.St.StateFileBytes()
		evStats = a.c.St.EventStats()
	}
	return memguard.EvaluateHealth(sample, stateBytes, evStats.ActiveBytes, evStats.ArchiveCount, evStats.ArchiveBytes)
}

func (a *app) ensurePostWeeklyHooks() {
	if a.c == nil || a.c.PostWeekly != nil {
		return
	}
	a.c.PostWeekly = &curate.PostWeeklyHooks{
		LedgerMap:       a.runPostWeeklyLedgerMap,
		PortraitRefresh: a.runPostWeeklyPortraitRefresh,
	}
}

func (a *app) tick(ctx context.Context) {
	c := a.c
	if c == nil || a.backgroundPaused() {
		return
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().In(c.Loc)
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	// The model was unavailable to the last pass: nothing that needs it starts before the next try (State.ModelPause).
	// Read non-blockingly (TryLock else published snapshot) so schedule() never stalls RunFast during Daily/Weekly.
	if _, wait := a.modelWaitNonBlocking(nowFn()); wait {
		return
	}
	a.retryAfterPause()
	// v0.7 D8 / v0.8 P2-B: Fast-Path runs lock-free via LiveDelta / fast-seen.json and MUST NOT be blocked by Daily/Weekly/Backfill.
	if every := time.Duration(c.Config().FastMinutes) * time.Minute; every > 0 {
		a.mu.Lock()
		due := nowFn().Sub(a.lastFast) >= every
		if due {
			a.lastFast = nowFn()
		}
		a.mu.Unlock()
		if due {
			a.fast(ctx)
		}
	}
	// Only one primary pass may run at a time; return immediately while a primary pass is active so schedule()
	// never blocks on a.c.St.Lock() and keeps firing RunFast on cadence.
	if a.runningNow() != "" {
		return
	}
	a.releaseProfiles(ctx)
	// The first-run replay of the history (4.1) goes first, a day at a time, oldest first; a day that failed is
	// tried again on the next start.
	c.TryStartBackfill(now.Format("2006-01-02"))
	if next := a.backfillNext(); next != "" && !a.attempted("backfill@"+next) {
		a.start(ctx, "backfill", next)
		return
	}
	dailyAtStr, weeklyAtStr := a.scheduleTimes()
	if dailyAt, dailyEnabled := curate.ParseScheduleTime(dailyAtStr, now, c.Loc); dailyEnabled && !now.Before(dailyAt) && !a.ran("daily", yesterday) {
		if !a.dailyInBackoff(yesterday, nowFn()) {
			a.start(ctx, "daily", yesterday)
		}
		return
	}
	// The weekly pass, once due, goes before the reruns (design v2 §4.7: reruns are the low-priority queue; a long
	// backfill must not hold the week's consolidation back). If weekly-checkpoint.json still exists for lastWeek
	// (e.g. crash between S11 and S12c), weeklyDone stays false even though S11 wrote Runs, guaranteeing S12 resumes.
	monday := now.AddDate(0, 0, -int((now.Weekday()+6)%7))
	lastWeek := curate.ISOWeek(monday.AddDate(0, 0, -1).Format("2006-01-02"))
	weeklyAt, weeklyEnabled := curate.ParseScheduleTime(weeklyAtStr, now, c.Loc)
	weeklyDue := weeklyEnabled && (now.Weekday() != time.Monday || !now.Before(weeklyAt))
	weeklyDone := a.ran("weekly", lastWeek) && !a.hasPendingWeeklyCheckpoint(lastWeek)
	if weeklyDue && !weeklyDone {
		a.start(ctx, "weekly", lastWeek)
		return
	}
	// The periodic overview (overview_app.go): the week's cross-event synthesis once the week's pass has run, and on
	// the first Monday of a month the month's consolidation; before the report, which carries them, and the reruns.
	if weeklyDue && weeklyDone && a.overviewDue(lastWeek) {
		a.start(ctx, kindOverview, lastWeek)
		return
	}
	if weeklyDue {
		if month := a.monthDue(monday, lastWeek); month != "" {
			a.start(ctx, kindOverviewMonth, month)
			return
		}
	}
	// The weekly report to the user, once the week's pass has run (weekly_report.go): not held back by reruns either.
	if err := a.weeklyTick(ctx, time.Now()); err != nil {
		log.Printf("enkeep-memory: weekly report: %v", err)
	}
	// Merge any enkeep_rerun requests persisted while a previous pass held the lock before choosing the next day
	// (so force-queued days jump ahead before the next normal day starts).
	a.applyReruns()
	// rerun_range: only completed local days are rerun, one at a time with the current daily prompt. An early daily
	// must not suppress the formal pass after the day ends. Each day runs only once per prompt.
	// The days asked for by the enkeep_rerun tool (State.RerunQueue) run the same way.
	if !c.St.TryLock() {
		return
	}
	days := c.RerunPlan()
	forced := slices.Clone(c.St.S.ForceReruns)
	c.St.Unlock()
	today := now.Format("2006-01-02")
	for i, day := range days {
		if day >= today {
			days = days[:i]
			break
		}
	}
	// Days queued with force (enkeep_rerun force) run first, although they carry the current prompt's marker.
	for _, day := range forced {
		if day < today && !a.attempted(day) {
			a.start(ctx, "daily", day)
			return
		}
	}
	for _, day := range days {
		if !a.reran(day) && !a.attempted(day) {
			a.start(ctx, "daily", day)
			return
		}
	}
	// After the days of rerun_range are digested with the current prompt, their judgements are filed once.
	if len(days) > 0 && a.reran(days[len(days)-1]) && !a.synthAfterDaily(days[len(days)-1]) && !a.attempted("synth@"+days[len(days)-1]) {
		a.start(ctx, "synth", days[len(days)-1])
		return
	}
	if len(days) > 0 && a.reran(days[len(days)-1]) && a.synthAfterDaily(days[len(days)-1]) {
		a.pruneRerunQueue()
	}
}

// pruneRerunQueue takes the days that are done out of the enkeep_rerun queue, once the planned reruns are all
// digested and filed (the synth after the last one ran). Their markers in State.Reruns stay, so asking for them
// again still skips them; enkeep_rerun_status then lists only rerun_range's days and what is still waiting.
func (a *app) pruneRerunQueue() {
	a.c.St.Lock()
	queue := slices.Clone(a.c.St.S.RerunQueue)
	a.c.St.Unlock()
	var done []string
	for _, d := range queue {
		if a.reran(d) {
			done = append(done, d)
		}
	}
	if len(done) == 0 {
		return
	}
	a.c.St.Lock()
	a.c.St.S.RerunQueue = slices.DeleteFunc(a.c.St.S.RerunQueue, func(d string) bool { return slices.Contains(done, d) })
	if err := a.c.St.Save(); err != nil {
		log.Printf("enkeep-memory: rerun queue: %v", err)
	}
	a.c.St.Unlock()
	// Days were read again: every entry's status is settled again as of today, counting only the days really
	// read (design v2 §11.3 and D.5, E4: resettle after the reruns, not only at the end of the batch, so the long
	// backfill never leaves entries dormant on days still waiting); what enkeep_resettle applies. Idempotent.
	if r, err := a.c.Resettle(a.localDay(), true); err != nil {
		log.Printf("enkeep-memory: resettle after the reruns: %v", err)
	} else {
		log.Printf("enkeep-memory: resettled after the reruns: %d entr(ies) moved", r.Changed())
	}
}

// withStateNonBlocking reads the live state via TryLock when uncontended (zero staleness) and falls back
// to the lock-free published read-only snapshot when a background run holds a.c.St.Lock().
func (a *app) withStateNonBlocking(fn func(s *store.State)) bool {
	if a == nil || a.c == nil || a.c.St == nil {
		return false
	}
	if a.c.St.TryLock() {
		defer a.c.St.Unlock()
		fn(a.c.St.S)
		return true
	}
	if a.c.Live != nil {
		if snap := a.c.Live.Snapshot(); snap != nil && snap.State != nil {
			fn(snap.State)
			return true
		}
	}
	return false
}

func (a *app) modelWaitNonBlocking(now time.Time) (time.Time, bool) {
	var (
		next time.Time
		wait bool
	)
	a.withStateNonBlocking(func(s *store.State) {
		p := s.ModelPause
		if p == nil {
			return
		}
		t, err := time.Parse(time.RFC3339, p.NextTry)
		if err != nil {
			return
		}
		next, wait = t, now.Before(t)
	})
	return next, wait
}

// backfillNext is the next day of the first-run replay, or "" when there is none to run.
// Uses TryLock with read-only published snapshot fallback so schedule() never blocks RunFast during Daily/Weekly.
func (a *app) backfillNext() string {
	var next string
	a.withStateNonBlocking(func(s *store.State) {
		if b := s.Backfill; b != nil && b.Finished == "" {
			next = b.Next
		}
	})
	return next
}

func (a *app) reran(day string) bool {
	a.c.St.Lock()
	marked := slices.Contains(a.c.St.S.Reruns, day+"@"+schema.DailyPrompt)
	a.c.St.Unlock()
	// A marker alone does not prove the day completed after its local day end.
	return marked && a.ran("daily", day)
}

// validDailyFinishLocked returns the finish time of a daily that really completed after its local day end.
// a.c.St must be locked by the caller.
func (a *app) validDailyFinishLocked(r *store.Run, day string) (time.Time, bool) {
	if r.Kind != "daily" || r.Period != day || r.Finished == "" || r.DryRun {
		return time.Time{}, false
	}
	started, startErr := time.Parse(time.RFC3339, r.Started)
	finished, finishErr := time.Parse(time.RFC3339, r.Finished)
	periodDay, dayErr := time.ParseInLocation("2006-01-02", day, a.c.Loc)
	if startErr != nil || finishErr != nil || dayErr != nil {
		return time.Time{}, false
	}
	if started.Before(periodDay.AddDate(0, 0, 1)) || finished.Before(started) {
		return time.Time{}, false
	}
	return finished, true
}

// synthAfterDaily reports whether a synth started after the latest valid daily for day finished.
func (a *app) synthAfterDaily(day string) bool {
	a.c.St.Lock()
	defer a.c.St.Unlock()
	var latest time.Time
	for _, r := range a.c.St.S.Runs {
		finished, ok := a.validDailyFinishLocked(r, day)
		if ok && finished.After(latest) {
			latest = finished
		}
	}
	if latest.IsZero() {
		return false
	}
	for _, r := range a.c.St.S.Runs {
		if r.Kind != "synth" || r.Period != day || r.Finished == "" || r.DryRun {
			continue
		}
		started, startErr := time.Parse(time.RFC3339, r.Started)
		finished, finishErr := time.Parse(time.RFC3339, r.Finished)
		if startErr == nil && finishErr == nil && !finished.Before(started) && !started.Before(latest) {
			return true
		}
	}
	return false
}

// triedKey is the a.tried key of a pass.
func triedKey(kind, period string) string {
	switch kind {
	case "daily":
		return period
	case "synth", "backfill", kindOverview, kindOverviewMonth, kindBacktest, kindAudit:
		return kind + "@" + period
	}
	return kind + " " + period
}

// retryAfterPause forgets, once the pause is over, that the passes the model was unavailable to were tried: the
// tick starts them again.
func (a *app) retryAfterPause() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.paused) == 0 {
		return
	}
	a.tried = slices.DeleteFunc(a.tried, func(k string) bool { return slices.Contains(a.paused, k) })
	a.paused = nil
}

// dailyBackoffState tracks consecutive non-paused daily failures for one calendar day so a failing
// daily pass backs off instead of restarting every scheduler minute (0.7.8).
type dailyBackoffState struct {
	failures       int
	refusalRetries int
	nextTry        time.Time
}

// dailyBackoffSchedule defines the cooldown after consecutive non-paused failures of the same daily
// period: 5m -> 15m -> 30m -> 60m -> 120m (capped at 2h). A successful daily completion, a daily_at
// change, unpausing background scheduling, or a process restart clears the backoff.
var dailyBackoffSchedule = []time.Duration{
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	60 * time.Minute,
	120 * time.Minute,
}

func dailyBackoffDuration(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	idx := failures - 1
	if idx >= len(dailyBackoffSchedule) {
		idx = len(dailyBackoffSchedule) - 1
	}
	return dailyBackoffSchedule[idx]
}

func (a *app) dailyInBackoff(day string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.dailyBackoff[day]
	return ok && now.Before(st.nextTry)
}

func (a *app) dailyBackoffUntil(day string) (time.Time, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.dailyBackoff[day]
	if !ok {
		return time.Time{}, 0, false
	}
	return st.nextTry, st.failures, true
}

func (a *app) dailyRefusalRetries(day string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dailyBackoff[day].refusalRetries
}

// recordDailyFailureLocked records one scheduled daily failure under a.mu and returns (attempts, wait, nextTry).
func (a *app) recordDailyFailureLocked(day string, now time.Time, refusalRetry bool) (int, time.Duration, time.Time) {
	if a.dailyBackoff == nil {
		a.dailyBackoff = map[string]dailyBackoffState{}
	}
	for k, v := range a.dailyBackoff {
		if k != day && !now.Before(v.nextTry) {
			delete(a.dailyBackoff, k)
		}
	}
	st := a.dailyBackoff[day]
	st.failures++
	if refusalRetry {
		st.refusalRetries++
	}
	wait := dailyBackoffDuration(st.failures)
	st.nextTry = now.Add(wait)
	a.dailyBackoff[day] = st
	return st.failures, wait, st.nextTry
}

// clearDailyBackoffLocked resets daily failure backoff for day under a.mu.
func (a *app) clearDailyBackoffLocked(day string) {
	delete(a.dailyBackoff, day)
}

func (a *app) dailyBackoffStatus(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.dailyBackoff) == 0 {
		return ""
	}
	var days []string
	for d, st := range a.dailyBackoff {
		if now.Before(st.nextTry) {
			days = append(days, d)
		}
	}
	if len(days) == 0 {
		return ""
	}
	sort.Strings(days)
	parts := make([]string, 0, len(days))
	for _, d := range days {
		st := a.dailyBackoff[d]
		parts = append(parts, fmt.Sprintf("%s (failures=%d, next_try=%s)", d, st.failures, st.nextTry.UTC().Format(time.RFC3339)))
	}
	return "Daily failure backoff: " + strings.Join(parts, "; ") + "."
}

func (a *app) readRefusedStatus() string {
	if a == nil || a.c == nil || a.c.Live == nil {
		return ""
	}
	st := a.c.Live.ReadRefused()
	if snap := a.c.Live.Snapshot(); snap != nil && snap.Daily != nil && snap.Daily.ReadRefusedSkipped > 0 && st.DailyDay == "" {
		st.DailyDay = snap.Daily.Period
		st.DailySkipped = snap.Daily.ReadRefusedSkipped
	}
	var parts []string
	if st.DailySkipped > 0 {
		parts = append(parts, fmt.Sprintf("daily %s=%d (这些会话当天的内容不会自动补读；平台分段的内容已包含在所属对话里不丢；其他拒读需要时用 enkeep_rerun 重跑这一天)", st.DailyDay, st.DailySkipped))
	}
	if st.FastSkipped > 0 {
		parts = append(parts, fmt.Sprintf("fast %s=%d", st.FastDay, st.FastSkipped))
	}
	if len(parts) == 0 {
		return ""
	}
	return "Read-refused skips: " + strings.Join(parts, "; ") + "."
}

// attempted says whether a daily run of the day already started since this process did: a rerun that failed is
// not retried every minute, the next start (or a change of settings) tries again.
func (a *app) attempted(day string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.tried, day)
}

func (a *app) ran(kind, period string) bool {
	done := false
	a.withStateNonBlocking(func(s *store.State) {
		for _, r := range s.Runs {
			if r.Kind != kind || r.Period != period || r.Finished == "" || r.DryRun {
				continue
			}
			if kind == "daily" {
				if _, ok := a.validDailyFinishLocked(r, period); !ok {
					continue
				}
				done = true
				return
			}
			if kind == "synth" {
				started, startErr := time.Parse(time.RFC3339, r.Started)
				finished, finishErr := time.Parse(time.RFC3339, r.Finished)
				day, dayErr := time.ParseInLocation("2006-01-02", period, a.c.Loc)
				if startErr != nil || finishErr != nil || dayErr != nil {
					continue // an unknown time does not prove the synth completed
				}
				if finished.Before(started) || started.Before(day.AddDate(0, 0, 1)) {
					continue // an unfinished or inverted run is not the formal completion for this period
				}
			}
			done = true
			return
		}
	})
	return done
}

// start runs a pass in the background; one at a time.
func (a *app) start(ctx context.Context, kind, period string) bool {
	a.mu.Lock()
	if a.running != "" {
		a.mu.Unlock()
		return false
	}
	a.running = kind + " " + period
	if kind == "daily" {
		a.tried = append(a.tried, period)
	}
	if kind == "synth" {
		a.tried = append(a.tried, "synth@"+period)
	}
	if kind == "backfill" {
		a.tried = append(a.tried, "backfill@"+period)
	}
	if strings.HasPrefix(kind, kindOverview) {
		a.tried = append(a.tried, kind+"@"+period)
	}
	a.mu.Unlock()
	// A rerun (a past day read again, its synthesis, the first-run replay) is counted apart in the cost line and waits
	// behind the scheduled passes for a model turn (model.Limiter).
	nowFn := a.c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	loc := a.c.Loc
	if loc == nil {
		loc = time.UTC
	}
	yesterday := nowFn().In(loc).AddDate(0, 0, -1).Format("2006-01-02")
	scheduledDaily := kind == "daily" && period == yesterday && !a.ran("daily", period)
	rerun := kind == "backfill" || kind == "synth" || kind == "daily" && period != yesterday
	if rerun {
		ctx = model.WithPriority(model.WithClass(ctx, model.ClassRerun), model.PriorityLow)
	}
	prompt := map[string]string{"daily": schema.DailyPrompt, "backfill": schema.DailyPrompt, "weekly": schema.WeeklyPrompt, "synth": schema.SynthPrompt,
		kindOverview: overview.Prompt, kindOverviewMonth: overview.Prompt, kindBacktest: overview.Prompt, kindAudit: overview.Prompt}[kind]
	log.Printf("enkeep-memory: %s %s starts (prompt=%s ruleset=%s)", kind, period, prompt, schema.Ruleset)
	go func() {
		var err error
		if kind == "backfill" {
			_, err = a.c.BackfillStep(ctx)
		} else if kind == "daily" {
			var run *store.Run
			if scheduledDaily {
				run, err = a.c.RunDailyWithPriorRefusals(ctx, period, false, a.dailyRefusalRetries(period))
			} else {
				run, err = a.c.RunDaily(ctx, period, false)
			}
			if err == nil {
				a.c.St.Lock()
				replayedPrior := run != nil && run.Counts["digest_replayed_prior_prompt"] > 0
				if !replayedPrior {
					if key := period + "@" + schema.DailyPrompt; !slices.Contains(a.c.St.S.Reruns, key) {
						a.c.St.S.Reruns = append(a.c.St.S.Reruns, key)
					}
				}
				// A day queued with force is done once its daily run completes.
				a.c.St.S.ForceReruns = slices.DeleteFunc(a.c.St.S.ForceReruns, func(d string) bool { return d == period })
				if !rerun {
					a.costLine(period) // the day's cost line in the run log
				}
				err = a.c.St.Save()
				a.c.Publish() // enkeep_rerun_status reads the snapshot: the day shows done at once
				a.c.St.Unlock()
				if !rerun {
					a.writeShadowStanding(period) // v0.7: the day's old/new standing diff (0 model calls)
				}
			}
		} else if kind == "synth" {
			_, err = a.c.RunSynth(ctx, period, false)
		} else if strings.HasPrefix(kind, kindOverview) {
			err = a.runOverview(ctx, kind, period)
		} else {
			a.ensurePostWeeklyHooks()
			_, err = a.c.RunWeekly(ctx, period, false)
		}
		rawErr := err
		a.finishRun(func() {
			a.lastErr = ""
			if errors.Is(err, curate.ErrBackgroundPaused) {
				log.Printf("enkeep-memory %s %s: paused cleanly at checkpoint boundary", kind, period)
				err = nil
			}
			if errors.Is(err, curate.ErrModelDown) {
				a.paused = append(a.paused, triedKey(kind, period)) // tried again after the pause, not only at the next start
			}
			if errors.Is(err, model.ErrPaused) {
				// The hub held the model's connection (busy or quota): the day waits for the hold to let go and runs
				// again; not a failed run (the page says it waits, State.ModelPause).
				log.Printf("enkeep-memory %s %s: waits for the hub's hold: %v", kind, period, err)
				err = nil
			}
			if scheduledDaily {
				switch {
				case rawErr == nil:
					a.clearDailyBackoffLocked(period)
				case err != nil && !errors.Is(rawErr, curate.ErrModelDown) && !errors.Is(rawErr, context.Canceled):
					attempts, wait, nextTry := a.recordDailyFailureLocked(period, nowFn(), errors.Is(rawErr, curate.ErrDailyReadRefusedRetry))
					a.lastErr = fmt.Sprintf("%s %s：%v（第 %d 次失败，%s 后重试）", kind, period, err, attempts, wait)
					log.Printf("enkeep-memory %s %s: %v (backoff %s, failure #%d, next try %s)", kind, period, err, wait, attempts, nextTry.In(loc).Format("15:04:05"))
					return
				}
			}
			if err != nil {
				a.lastErr = kind + " " + period + "：" + err.Error()
				log.Printf("enkeep-memory %s %s: %v", kind, period, err)
			}
		})
		a.badge()
		if a.hub != nil {
			_ = a.hub.Invalidate("enkeep-memory")
			_ = a.hub.Invalidate("enkeep-memory-today")
		}
	}()
	return true
}

// currentRoute returns the active model route safely for concurrent readers.
func (a *app) currentRoute() *model.Route {
	if a == nil {
		return nil
	}
	if a.routeRef != nil {
		return a.routeRef.Get()
	}
	return a.route
}

// currentRouteSnapshot returns the active model route and its matching generation atomically.
func (a *app) currentRouteSnapshot() (*model.Route, uint64) {
	if a == nil {
		return nil, 0
	}
	if a.routeRef != nil {
		return a.routeRef.Snapshot()
	}
	return a.route, 0
}

func (a *app) buildRoute(cfg curate.Config, dir string, loc *time.Location) *model.Route {
	rt := cfg.Route()
	if rt == nil {
		return nil
	}
	if a.routeStats == nil && dir != "" {
		a.routeStats = model.OpenStats(dir, time.Now())
		a.routeStats.Loc = loc
	}
	rt.Stats = a.routeStats
	rt.Logf = func(f string, args ...any) { log.Printf(f, args...) }
	return rt
}

// costLine writes the cost of the calendar day period (in the hub's time zone), the total and the reruns' total
// into the run log, as notes of the day's daily run (design v2 §4.7). The store's lock is held by the caller.
func (a *app) costLine(period string) {
	rt := a.currentRoute()
	if rt == nil || rt.Stats == nil {
		return
	}
	lines := rt.Stats.Snapshot().CostLines(period)
	for i := len(a.c.St.S.Runs) - 1; i >= 0; i-- {
		if r := a.c.St.S.Runs[i]; r.Kind == "daily" && r.Period == period && !r.DryRun {
			r.Notes = append(r.Notes, lines...)
			log.Printf("enkeep-memory: %s", strings.Join(lines, " "))
			return
		}
	}
}

// publish takes a new snapshot for the pages after the user changed something. A run that took the lock meanwhile
// takes its own when it ends: no waiting for it here.
func (a *app) publish() {
	if !a.c.St.TryLock() {
		return
	}
	a.c.Publish()
	a.c.St.Unlock()
}

// markShown records displayed proposals' first-shown date without blocking a UI render on a running pass.
// When the store lock is free it persists synchronously; when a run holds the lock it deduplicates the ids so
// finishRun flushes them before clearing a.running; if another holder briefly owns the lock while idle, at most
// one background worker waits to flush the queue once the lock frees.
func (a *app) markShown(ids []string) {
	if len(ids) == 0 || a.readOnly || a.c == nil || a.c.St == nil {
		return
	}
	if a.c.TryMarkShown(ids) {
		return
	}
	a.mu.Lock()
	if a.pendingShown == nil {
		a.pendingShown = map[string]struct{}{}
	}
	for _, id := range ids {
		a.pendingShown[id] = struct{}{}
	}
	if a.running != "" || a.flushingShown {
		a.mu.Unlock()
		return
	}
	queued := a.takePendingShownLocked()
	a.mu.Unlock()
	if a.c.TryMarkShown(queued) {
		return
	}
	a.mu.Lock()
	for _, id := range queued {
		a.pendingShown[id] = struct{}{}
	}
	if a.running != "" || a.flushingShown {
		a.mu.Unlock()
		return
	}
	a.flushingShown = true
	a.shownWG.Add(1)
	a.mu.Unlock()
	go a.flushPendingShown()
}

func (a *app) flushPendingShown() {
	defer a.shownWG.Done()
	for {
		a.mu.Lock()
		if len(a.pendingShown) == 0 || a.running != "" {
			a.flushingShown = false
			a.mu.Unlock()
			return
		}
		ids := a.takePendingShownLocked()
		a.mu.Unlock()
		a.c.MarkShown(ids)
	}
}

// finishRun flushes any proposals shown or dirty recordings queued while the run held the store lock,
// then clears a.running and applies fn under a.mu.
func (a *app) finishRun(fn func()) {
	for {
		a.mu.Lock()
		if len(a.pendingShown) > 0 && a.c != nil && a.c.St != nil {
			ids := a.takePendingShownLocked()
			a.mu.Unlock()
			a.c.MarkShown(ids)
			continue
		}
		if len(a.pendingDirtyRecordings) > 0 && a.c != nil && a.c.St != nil {
			dirty := a.takePendingDirtyLocked()
			a.mu.Unlock()
			a.persistDirtyRecordings(dirty)
			continue
		}
		a.running = ""
		if fn != nil {
			fn()
		}
		a.mu.Unlock()
		a.reclaimOrScheduleIdle("run_done")
		return
	}
}

func (a *app) takePendingShownLocked() []string {
	ids := make([]string, 0, len(a.pendingShown))
	for id := range a.pendingShown {
		ids = append(ids, id)
	}
	clear(a.pendingShown)
	return ids
}

func (a *app) takePendingDirtyLocked() map[string]string {
	out := make(map[string]string, len(a.pendingDirtyRecordings))
	for id, reason := range a.pendingDirtyRecordings {
		out[id] = reason
	}
	clear(a.pendingDirtyRecordings)
	return out
}

// markRecordingDirty records a changed recording ID in State.DirtyRecordings without blocking on a running pass.
func (a *app) markRecordingDirty(id, reason string) {
	id = strings.TrimSpace(id)
	if id == "" || a.readOnly || a.c == nil || a.c.St == nil {
		return
	}
	if a.c.St.TryLock() {
		curate.MarkRecordingDirty(a.c.St.S, id, reason)
		if err := a.c.St.Save(); err != nil {
			log.Printf("enkeep-memory: dirty recording %s save: %v", id, err)
		}
		a.c.Publish()
		a.c.St.Unlock()
		return
	}
	a.mu.Lock()
	if a.pendingDirtyRecordings == nil {
		a.pendingDirtyRecordings = map[string]string{}
	}
	a.pendingDirtyRecordings[id] = reason
	if a.running != "" || a.flushingDirty {
		a.mu.Unlock()
		return
	}
	dirty := a.takePendingDirtyLocked()
	a.mu.Unlock()
	if a.tryPersistDirtyRecordings(dirty) {
		return
	}
	a.mu.Lock()
	for k, v := range dirty {
		a.pendingDirtyRecordings[k] = v
	}
	if a.running != "" || a.flushingDirty {
		a.mu.Unlock()
		return
	}
	a.flushingDirty = true
	a.dirtyWG.Add(1)
	a.mu.Unlock()
	go a.flushPendingDirtyRecordings()
}

func (a *app) tryPersistDirtyRecordings(dirty map[string]string) bool {
	if len(dirty) == 0 || a.readOnly || a.c == nil || a.c.St == nil {
		return true
	}
	if !a.c.St.TryLock() {
		return false
	}
	defer a.c.St.Unlock()
	for id, reason := range dirty {
		curate.MarkRecordingDirty(a.c.St.S, id, reason)
	}
	if err := a.c.St.Save(); err != nil {
		log.Printf("enkeep-memory: dirty recordings save: %v", err)
	}
	a.c.Publish()
	return true
}

func (a *app) persistDirtyRecordings(dirty map[string]string) {
	if len(dirty) == 0 || a.readOnly || a.c == nil || a.c.St == nil {
		return
	}
	a.c.St.Lock()
	defer a.c.St.Unlock()
	for id, reason := range dirty {
		curate.MarkRecordingDirty(a.c.St.S, id, reason)
	}
	if err := a.c.St.Save(); err != nil {
		log.Printf("enkeep-memory: dirty recordings save: %v", err)
	}
	a.c.Publish()
}

func (a *app) flushPendingDirtyRecordings() {
	defer a.dirtyWG.Done()
	for {
		a.mu.Lock()
		if len(a.pendingDirtyRecordings) == 0 || a.running != "" {
			a.flushingDirty = false
			a.mu.Unlock()
			return
		}
		dirty := a.takePendingDirtyLocked()
		a.mu.Unlock()
		a.persistDirtyRecordings(dirty)
	}
}

func (a *app) badge() {
	if a.hub == nil {
		return
	}
	n := len(a.pending())
	text := ""
	if n > 0 {
		text = fmt.Sprint(n)
	}
	_ = a.hub.Badge("enkeep-memory", text, "")
}

func (a *app) pending() []*store.Proposal {
	st, done := a.read()
	defer done()
	var out []*store.Proposal
	for _, p := range st.Proposals {
		if p.Status == "pending" || p.Status == "later" {
			out = append(out, p)
		}
	}
	return out
}

// event: kb.forgotten coalesces bursts in a 5-second debounce window before removing derived records;
// kb.changed is only counted (and marks recordings dirty); config.changed hot-applies scheduling switches.
func (a *app) event(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "kb.forgotten":
		var e wire.KBForgottenEvent
		if err := json.Unmarshal(params, &e); err != nil {
			return nil, err
		}
		a.enqueueForget(e.Source)
		return nil, nil
	case "config.changed", "extension.config.changed":
		var env struct {
			Config json.RawMessage `json:"config"`
		}
		if len(params) > 0 && json.Unmarshal(params, &env) == nil && len(env.Config) > 0 {
			return nil, a.UpdateConfig(env.Config)
		}
		if len(params) > 0 {
			return nil, a.UpdateConfig(params)
		}
		return nil, nil
	case "kb.changed":
		a.mu.Lock()
		a.changed++
		a.mu.Unlock()
		// The wire event is {kind, id, what}; decode a superset that also accepts an
		// optional source hint so future/extended payloads can filter at event time.
		var e struct {
			wire.KBChangedEvent
			Source string `json:"source"`
		}
		if len(params) > 0 && json.Unmarshal(params, &e) == nil {
			kind := strings.ToLower(strings.TrimSpace(e.Kind))
			if (kind == "recordings" || kind == "recording") && strings.TrimSpace(e.ID) != "" {
				reason := strings.TrimSpace(e.What)
				if reason == "" {
					reason = "kb.changed"
				} else {
					reason = "kb.changed:" + reason
				}
				a.markRecordingDirty(strings.TrimSpace(e.ID), reason)
			}
			// H2 History Lane: durable chats message-change hint. Disabled by default and
			// fully best-effort; the watermark/fingerprint reconciliation is authoritative.
			a.noteHistoryDirty(e.KBChangedEvent, e.Source)
		}
	case hubapi.LedgerChanged:
		// An owner's "wrong" mark or managed rulebook update on a ledger entry: forget cached ledger reads and
		// immediately invalidate the in-memory rulebook short cache so subsequent reads reflect the Hub SSOT.
		if a.c != nil {
			a.c.LedgerChanged()
		}
		var ev struct {
			ID       string `json:"id"`
			RecordID string `json:"record_id"`
			Status   string `json:"status"`
			Rulebook string `json:"rulebook"`
			Text     string `json:"text"`
			Reason   string `json:"reason"`
		}
		if len(params) > 0 && json.Unmarshal(params, &ev) == nil {
			rb := strings.TrimSpace(ev.Rulebook)
			if rb != "" {
				a.invalidateRulebookCache(rb)
			} else {
				a.invalidateRulebookCache("")
			}
			// Path D (v0.6 P0-8): Hub assistant.entries.changed(status="wrong") for non-rulebook entries
			// propagates into shared lineage tombstones across local L0, ledger, and portrait + invalidates caches.
			if strings.EqualFold(strings.TrimSpace(ev.Status), "wrong") && rb == "" {
				a.handleHubMarkWrong(ctx, ev.ID, ev.RecordID, ev.Text, ev.Reason)
			}
		} else {
			a.invalidateRulebookCache("")
		}
	}
	return nil, nil
}

// rulebookService returns the stateless managed-rulebook orchestration service backed by the Hub RPC client
// and an in-memory short read cache (never persisting local SSOT files).
func (a *app) rulebookService() *rulebook.Service {
	a.rbMu.Lock()
	defer a.rbMu.Unlock()
	if a.rb != nil {
		return a.rb
	}
	var client hubapi.RulebookClient
	if rc, ok := a.hubAPI.(hubapi.RulebookClient); ok && rc != nil {
		client = rc
	} else if a.hub != nil {
		client = &hubapi.HTTP{Call: a.hub.Call}
	}
	var mdl model.Model
	loc := a.hubLoc
	if a.c != nil {
		mdl = a.c.Model
		if a.c.Loc != nil {
			loc = a.c.Loc
		}
	}
	svc := rulebook.NewService(client, mdl, loc)
	svc.Logf = a.logf
	a.rb = svc
	return svc
}

// invalidateRulebookCache clears the in-memory rulebook read cache immediately (empty slug clears all rulebooks).
func (a *app) invalidateRulebookCache(slug string) {
	a.rbMu.Lock()
	svc := a.rb
	a.rbMu.Unlock()
	if svc != nil {
		svc.InvalidateCache(slug)
	}
}

// enqueueForget coalesces bursts of kb.forgotten notifications over forgetDebounce (default 5s)
// so N rapid notifications trigger one streaming ForgetSources pass instead of N full scans.
func (a *app) enqueueForget(source string) {
	source = strings.TrimSpace(source)
	if source == "" || a.readOnly || a.c == nil {
		return
	}
	a.forgetMu.Lock()
	if a.pendingForget == nil {
		a.pendingForget = map[string]struct{}{}
	}
	a.pendingForget[source] = struct{}{}
	delay := a.forgetDebounce
	if delay <= 0 {
		delay = kbForgottenDebounceDefault
	}
	if a.forgetTimer != nil {
		a.forgetTimer.Stop()
	}
	a.forgetTimer = time.AfterFunc(delay, a.flushForgottenSources)
	a.forgetMu.Unlock()
}

func (a *app) flushForgottenSources() {
	a.forgetMu.Lock()
	if a.flushingForget {
		// Active flusher will pick up remaining sources once its pass finishes.
		a.forgetTimer = nil
		a.forgetMu.Unlock()
		return
	}
	a.flushingForget = true
	a.forgetTimer = nil
	a.forgetWG.Add(1)
	a.forgetMu.Unlock()
	defer a.forgetWG.Done()
	for {
		a.forgetMu.Lock()
		if len(a.pendingForget) == 0 || a.forgetTimer != nil {
			a.flushingForget = false
			a.forgetMu.Unlock()
			return
		}
		srcs := make([]string, 0, len(a.pendingForget))
		for s := range a.pendingForget {
			srcs = append(srcs, s)
		}
		clear(a.pendingForget)
		cb := a.onForgetBatch
		a.forgetMu.Unlock()

		sort.Strings(srcs)
		n, err := a.c.ForgetSources(srcs)
		if err != nil {
			log.Printf("enkeep-memory: batch forget %d source(s) (%s): %v", len(srcs), strings.Join(srcs, ", "), err)
		} else {
			log.Printf("enkeep-memory: batch forgotten %d source(s) (%s), %d derived records removed", len(srcs), strings.Join(srcs, ", "), n)
		}
		if cb != nil {
			cb(srcs, n, err)
		}
	}
}

func short(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return string(r)
}

// recover replays interrupted proposal writes without holding up initialization. Curator.Recover holds the store's
// lock; individual failures are logged and left for the next recovery or proposal retry.
func (a *app) recover(ctx context.Context) {
	if err := a.c.Recover(ctx); err != nil {
		log.Printf("enkeep-memory: proposal recovery will be tried again: %v", err)
	}
}

// migrate cleans a state written before source roles, once, holding the store's lock (migrateSources). A failure is
// logged and leaves the state as it was: the next start tries again.
func (a *app) migrate(ctx context.Context) {
	st := a.c.St
	st.Lock()
	defer st.Unlock()
	sc, err := migrateSources(ctx, st, a.c.Src, time.Now())
	switch {
	case err != nil:
		log.Printf("enkeep-memory: clean of the old state not done, tried again at the next start: %v", err)
	case sc != nil:
		log.Printf("enkeep-memory: cleaned the old state: %s", cleanSummary(sc))
		a.c.Publish()
	}
}

// releaseProfiles asks the hub whether it takes person profiles (at most once a day, only while a card waits;
// curate.TryCheckProfileCapability writes nothing to anyone) and lets the waiting cards through when it does.
func (a *app) releaseProfiles(ctx context.Context) {
	a.c.TryCheckProfileCapability(ctx)
	if !a.c.St.TryLock() {
		return // a run holds the state: the next tick
	}
	defer a.c.St.Unlock()
	if a.c.ReleaseProfiles() > 0 {
		if err := a.c.St.Save(); err != nil {
			log.Printf("enkeep-memory: release person profiles: %v", err)
		}
	}
}

// ---- v0.5 sidecar holders (ledger-state.json & portrait.json) -----------------------------------------------------

func (a *app) prefLang() string {
	if a.c != nil {
		if lang := a.cfg().Language; lang != "" {
			return lang
		}
		if a.c.Lang != "" {
			return a.c.Lang
		}
	}
	return "zh-Hans"
}

func latestActiveDay(st *store.State) string {
	if st == nil || len(st.ActiveDays) == 0 {
		return ""
	}
	return st.ActiveDays[len(st.ActiveDays)-1]
}

// openLedger opens ledger-state.json beside state.json. Missing files initialize an empty state cleanly;
// unreadable files log a warning and leave the ledger off rather than blocking startup.
func (a *app) openLedger(dir string) {
	if dir == "" {
		return
	}
	h, err := ledger.Open(dir)
	if err != nil {
		log.Printf("enkeep-memory: ledger state not read, ledger off until fixed: %v", err)
		return
	}
	a.ledMu.Lock()
	a.led = h
	a.ledMu.Unlock()
}

func (a *app) ensureLedger() *ledger.Holder {
	a.ledMu.RLock()
	h := a.led
	a.ledMu.RUnlock()
	if h != nil {
		return h
	}
	if a.c != nil && a.c.St != nil && a.c.St.Dir != "" {
		a.openLedger(a.c.St.Dir)
	}
	a.ledMu.RLock()
	h = a.led
	a.ledMu.RUnlock()
	return h
}

func (a *app) ledgerHolder() *ledger.Holder {
	if a == nil {
		return nil
	}
	a.ledMu.RLock()
	h := a.led
	a.ledMu.RUnlock()
	return h
}

func (a *app) ledgerSnapshot() *ledger.State {
	h := a.ledgerHolder()
	if h == nil {
		return nil
	}
	return h.Snapshot()
}

func (a *app) reloadLedger() {
	h := a.ledgerHolder()
	if h == nil {
		return
	}
	prev := h.Snapshot()
	if err := h.Reload(); err != nil {
		log.Printf("enkeep-memory: ledger reload: %v", err)
		return
	}
	next := h.Snapshot()
	if next != prev && (prev == nil || next == nil || prev.UpdatedAt != next.UpdatedAt || len(prev.Rules) != len(next.Rules)) {
		a.invalidateMemoryCaches()
	}
}

func (a *app) ledgerPolicy() ledger.Policy {
	if a != nil && a.c != nil {
		return a.cfg().LedgerPolicy()
	}
	return ledger.DefaultPolicy()
}

// serviceAsOfDay returns the explicit as-of day (YYYY-MM-DD) for the service exit path:
// when `serve -as-of` is explicitly provided it returns that day; otherwise it returns yesterday
// (today - 1 day) in the curator's local timezone so online and offline cutoff slices share one
// explicit as-of definition without any environment variable override (v0.8 P0-11 / D4).
func (a *app) serviceAsOfDay() string {
	if a != nil && a.asOfDay != "" {
		return a.asOfDay
	}
	if a == nil || a.c == nil {
		return prevDay(time.Now().Format("2006-01-02"))
	}
	return prevDay(a.localDay())
}

// ledgerResidentItems projects the ledger for portrait builds exactly as memory_source.go projects it for the
// resident exit: st backs each rule's provenance (Scheme A quotes, scene types, high-start corrections) so
// StandingQualified and HotSlotEligible agree with the live exit under the same policy.
func (a *app) ledgerResidentItems(st *store.State) []entry.ResidentLedgerItem {
	if ls := a.ledgerSnapshot(); ls != nil {
		return ls.ExportResidentWithPolicy(st, a.serviceAsOfDay(), a.ledgerPolicy())
	}
	return nil
}

// seedPortraitAtStart writes a first deterministic portrait.json at start-up when none exists yet. Only a missing
// file is seeded: an existing one (a model portrait above all) is never rebuilt here, and an unreadable one is left
// for the owner rather than overwritten.
func (a *app) seedPortraitAtStart(st *store.State, dir string) {
	if st == nil || a.portraitLoadedSnapshot() != nil || len(st.Entries) == 0 || portrait.Exists(dir) {
		return
	}
	pt := portrait.Build(st, portrait.BuildOptions{
		Now:                time.Now(),
		Lang:               a.prefLang(),
		DataThrough:        latestActiveDay(st),
		LedgerItems:        a.ledgerResidentItems(st),
		RejectedLineages:   a.sharedRejectedLineages(),
		ApplicabilityMerge: a.applicabilityMergeMode(),
	})
	if pt.ConfirmedCount > 0 || pt.ProposedCount > 0 || pt.SensitiveCount > 0 || pt.BioOverview != "" {
		if err := portrait.Save(dir, pt); err == nil {
			if err := portrait.RecordShadowSnapshot(dir, pt, time.Now()); err != nil {
				log.Printf("enkeep-memory: portrait shadow snapshot not written: %v", err)
			}
		}
		a.setPortrait(pt)
	}
}

// openPortrait loads portrait.json beside state.json if it exists. Missing files are not an error.
func (a *app) openPortrait(dir string) {
	if dir == "" {
		return
	}
	pt, err := portrait.LoadExisting(dir)
	if err != nil {
		log.Printf("enkeep-memory: portrait state not read: %v", err)
		return
	}
	if pt != nil {
		prev := a.portraitLoadedSnapshot()
		if prev == nil || pt.GeneratedAt != prev.GeneratedAt || pt.BasisHash != prev.BasisHash || pt.Mode != prev.Mode {
			a.setPortrait(pt)
		}
	}
}

func (a *app) portraitLoadedSnapshot() *portrait.Portrait {
	a.portraitMu.RLock()
	defer a.portraitMu.RUnlock()
	return a.portraitSnap
}

func (a *app) setPortrait(pt *portrait.Portrait) {
	a.portraitMu.Lock()
	a.portraitSnap = pt
	a.portraitMu.Unlock()
	a.invalidateMemoryCaches()
}

// applicabilityMergeOnFolded counts the times the app read applicability_merge
// on (configuration or environment) and ran it as shadow; the warning is
// logged once per process.
var (
	applicabilityMergeOnFolded     atomic.Int64
	applicabilityMergeOnFoldedWarn sync.Once
)

func noteApplicabilityMergeOnFolded() {
	applicabilityMergeOnFolded.Add(1)
	applicabilityMergeOnFoldedWarn.Do(func() {
		log.Printf("enkeep-memory: applicability_merge=on (config) is not available yet; running shadow")
	})
}

// parseAppConfig parses raw extension configuration and folds any configured
// applicability_merge="on" to "shadow" in one shared place so app.init,
// app.UpdateConfig, and app-layer tests all exercise the exact same clamping
// path.
func parseAppConfig(raw json.RawMessage) (curate.Config, error) {
	cfg, err := curate.ParseConfig(raw)
	if err != nil {
		return curate.Config{}, err
	}
	cfg.ApplicabilityMerge, cfg.ApplicabilityMergeCoercedFromConfig = foldConfiguredApplicabilityMergeWithFlag(cfg.ApplicabilityMerge)
	return cfg, nil
}

func foldConfiguredApplicabilityMergeWithFlag(raw string) (mode string, coerced bool) {
	if curate.NormalizeApplicabilityMerge(raw) != curate.ApplicabilityMergeOn {
		return raw, false
	}
	noteApplicabilityMergeOnFolded()
	return curate.ApplicabilityMergeShadow, true
}

// foldConfiguredApplicabilityMerge runs a configured applicability_merge on as
// shadow; any other value is kept as given.
func foldConfiguredApplicabilityMerge(raw string) string {
	mode, _ := foldConfiguredApplicabilityMergeWithFlag(raw)
	return mode
}

// applicabilityMergeMode is the applicability_merge the app runs. on is not
// open yet: the configured value was folded when it was parsed, and an on from
// the environment is folded here too, so every package the app hands this
// mode to gets shadow.
func (a *app) applicabilityMergeMode() string {
	mode := a.cfg().ApplicabilityMergeMode()
	if mode == curate.ApplicabilityMergeOn {
		noteApplicabilityMergeOnFolded()
		return curate.ApplicabilityMergeShadow
	}
	return mode
}

// claimsReadMode resolves the effective claims_read mode ($ENKEEP_CLAIMS_READ >
// saved configuration > "off") through the Config accessor guard.
func (a *app) claimsReadMode() string {
	if a == nil || a.c == nil {
		return curate.NormalizeClaimsRead(os.Getenv(curate.ClaimsReadEnv))
	}
	return a.cfg().ClaimsReadMode()
}

// portraitSnapshot returns the cached portrait.json snapshot or builds a deterministic in-memory view without blocking.
func (a *app) portraitSnapshot(st *store.State) *portrait.Portrait {
	if pt := a.portraitLoadedSnapshot(); pt != nil {
		return pt
	}
	return portrait.Build(st, portrait.BuildOptions{
		Now:                time.Now(),
		Lang:               a.prefLang(),
		DataThrough:        latestActiveDay(st),
		LedgerItems:        a.ledgerResidentItems(st),
		RejectedLineages:   a.sharedRejectedLineages(),
		ApplicabilityMerge: a.applicabilityMergeMode(),
	})
}

// portraitRefreshLight refreshes portrait.json deterministically (0 LLM) on snapshot publish, preserving user edits
// and decisions. Skips writing when a brand-new state has no entries or ledger rules yet.
func (a *app) portraitRefreshLight(st *store.State) {
	if a.readOnly || st == nil || a.c == nil || a.c.St == nil || a.c.St.Dir == "" {
		return
	}
	ledItems := a.ledgerResidentItems(st)
	if len(st.Entries) == 0 && len(ledItems) == 0 && a.portraitLoadedSnapshot() == nil {
		return
	}
	pt, err := portrait.Refresh(context.Background(), st, a.c.St.Dir, portrait.RefreshOptions{
		Lang:               a.prefLang(),
		DataThrough:        latestActiveDay(st),
		LedgerItems:        ledItems,
		RejectedLineages:   a.sharedRejectedLineages(),
		SkipModel:          true,
		ApplicabilityMerge: a.applicabilityMergeMode(),
	})
	if err != nil {
		log.Printf("enkeep-memory: portrait light refresh: %v", err)
		return
	}
	if pt != nil {
		prev := a.portraitLoadedSnapshot()
		if prev == nil || pt.GeneratedAt != prev.GeneratedAt || pt.BasisHash != prev.BasisHash || pt.Mode != prev.Mode {
			a.setPortrait(pt)
		}
	}
}

// runLedgerMap executes ledger.Map on a read-only CoW snapshot so no model call holds the store lock and
// no full State.Clone() is allocated, then persists ledger-state.json and syncs LinkedRefs + Tier 2 ledger
// proposals back to state.json via CoW MutateEntry under a short lock.
func (a *app) runLedgerMap(ctx context.Context, asOfDay string, skipModel bool, force bool) (*ledger.MapResult, error) {
	if a.c == nil || a.c.St == nil {
		return nil, errors.New("curator not ready")
	}
	h := a.ensureLedger()
	if h == nil {
		return nil, errors.New("ledger unavailable")
	}
	_ = h.Reload()
	snap, err := a.snapshotState()
	if err != nil {
		a.c.St.Lock()
		snap = a.c.St.ReadProjection(time.Now())
		a.c.St.Unlock()
	}
	ls := h.Snapshot().Clone()
	var m model.Model
	if !skipModel {
		m = a.c.Model
	}
	pol := a.ledgerPolicy()
	res, err := ledger.Map(ctx, snap, ls, ledger.MapOptions{
		Model:              m,
		Tier:               model.Medium,
		Lang:               a.prefLang(),
		Now:                a.c.Now,
		AsOfDay:            asOfDay,
		Force:              force,
		ReadOnlyEntries:    true,
		Policy:             &pol,
		Logf:               a.logf,
		ApplicabilityMerge: a.applicabilityMergeMode(),
		StateDir:           a.c.St.Dir,
	})
	if err != nil {
		return res, err
	}
	if res == nil || res.SkippedUnchanged {
		return res, nil
	}
	if uerr := h.Update(func(cur *ledger.State) (bool, error) {
		*cur = *ls
		return true, nil
	}); uerr != nil {
		return res, uerr
	}
	if !a.readOnly {
		a.c.St.Lock()
		changed := false
		linked := make([]string, 0, len(res.LinkedRefs))
		for id := range res.LinkedRefs {
			linked = append(linked, id)
		}
		if cerr := a.c.St.EnsureColdFor(linked...); cerr != nil {
			log.Printf("enkeep-memory: ledger map sync: cold tier: %v", cerr)
		}
		for id, ref := range res.LinkedRefs {
			if ref == "" {
				continue
			}
			if live := a.c.St.S.Entries[id]; live != nil && live.LedgerRef != ref {
				live = a.c.St.MutateEntry(id)
				live.LedgerRef = ref
				changed = true
			}
		}
		if len(res.Proposals) > 0 && a.c.ProposeLedgerActions(res.Proposals) > 0 {
			changed = true
		}
		if changed {
			if serr := a.c.St.Save(); serr != nil {
				log.Printf("enkeep-memory: ledger map sync save: %v", serr)
			}
			a.c.Publish()
		}
		a.c.St.Unlock()
	}
	return res, nil
}

// runPostWeeklyLedgerMap executes S12b_ledger_map inside RunWeekly under weekly-checkpoint.json protection.
func (a *app) runPostWeeklyLedgerMap(ctx context.Context, asOfDay string) error {
	if a.readOnly || a.c == nil || a.c.St == nil || a.c.St.Dir == "" {
		return nil
	}
	if a.backfillNext() != "" {
		return nil
	}
	res, err := a.runLedgerMap(ctx, asOfDay, false, false)
	if err != nil {
		log.Printf("enkeep-memory: weekly ledger map: %v", err)
		return err
	}
	if res != nil && !res.SkippedUnchanged {
		log.Printf("enkeep-memory: weekly ledger map: candidates=%d created=%d attached=%d merged=%d compacted=%d refused=%d",
			res.Candidates, res.Created, res.Attached, res.Merged, res.Compacted, res.Refused)
	}
	return nil
}

// runPostWeeklyPortraitRefresh executes S12c_portrait_refresh inside RunWeekly under weekly-checkpoint.json protection.
func (a *app) runPostWeeklyPortraitRefresh(ctx context.Context, asOfDay string) error {
	if a.readOnly || a.c == nil || a.c.St == nil || a.c.St.Dir == "" {
		return nil
	}
	if a.backfillNext() != "" {
		return nil
	}
	st, err := a.snapshotState()
	if err != nil {
		a.c.St.Lock()
		st = a.c.St.ReadProjection(time.Now())
		a.c.St.Unlock()
	}
	pt, err := portrait.Refresh(ctx, st, a.c.St.Dir, portrait.RefreshOptions{
		Model:              a.c.Model,
		Tier:               model.Medium,
		Lang:               a.prefLang(),
		DataThrough:        asOfDay,
		LedgerItems:        a.ledgerResidentItems(st),
		RejectedLineages:   a.sharedRejectedLineages(),
		Now:                a.c.Now,
		Logf:               a.logf,
		ApplicabilityMerge: a.applicabilityMergeMode(),
	})
	if err != nil {
		log.Printf("enkeep-memory: weekly portrait refresh: %v", err)
		return err
	}
	if pt != nil {
		a.setPortrait(pt)
		a.warmMemoryPoolAsync()
	}
	return nil
}

// runV05PostWeekly runs ledger.Map and model-assisted portrait.Refresh after the weekly curation + synth passes.
func (a *app) runV05PostWeekly(ctx context.Context, asOfDay string) {
	_ = a.runPostWeeklyLedgerMap(ctx, asOfDay)
	_ = a.runPostWeeklyPortraitRefresh(ctx, asOfDay)
}

// --- Shared Lineage Tombstone Writebacks (Paths A/B/C/D, P0-8) & I-8 Collateral Observability ---

type lineageSpec struct {
	LedgerRef   string
	EvidenceIDs []string
	Text        string
	OriginID    string
}

type tombstoneHealthSummary struct {
	TombstoneCount     int
	CollateralCount    int
	CollateralRuleIDs  []string
	CollateralClaimIDs []string
}

func stripMemoryIDPrefix(id string) string {
	id = strings.TrimSpace(id)
	id = strings.TrimPrefix(id, "memory-extension:")
	id = strings.TrimPrefix(id, "id:")
	return strings.TrimSpace(id)
}

func isLedgerRuleIDStr(id string) bool {
	s := strings.TrimSpace(id)
	return strings.HasPrefix(s, "lr-") || strings.HasPrefix(s, "lg-") || strings.HasPrefix(s, "lp-")
}

// sharedRejectedLineages returns the merged read-only slice of shared lineage tombstones across ledger,
// portrait, and any un-drained LiveDelta tombstones/restores (v0.7 D8).
func (a *app) sharedRejectedLineages() []entry.LineageTombstone {
	var out []entry.LineageTombstone
	if ls := a.ledgerSnapshot(); ls != nil && len(ls.RejectedLineages) > 0 {
		out = append(out, ls.RejectedLineages...)
	}
	if pt := a.portraitLoadedSnapshot(); pt != nil && len(pt.RejectedLineages) > 0 {
		out = append(out, pt.RejectedLineages...)
	}
	if a.c != nil && a.c.St != nil {
		var base *store.State
		if snap := a.c.Live.Snapshot(); snap != nil {
			base = snap.State
		}
		if base != nil {
			_, added, restored := a.c.EffectiveState(base)
			out = store.MergeLineageTombstones(out, added, restored)
		} else if ldSnap := a.c.St.LiveDelta().Snapshot(); ldSnap != nil && (len(ldSnap.ActiveTombstones) > 0 || len(ldSnap.RestoredSpecs) > 0) {
			out = store.MergeLineageTombstones(out, ldSnap.ActiveTombstones, ldSnap.RestoredSpecs)
		}
	}
	return out
}

// syncLedgerRejection writes a shared lineage tombstone into ledger-state.json, retires all matching rules,
// optionally appends a counter sighting on retired rules (Path A), and invalidates memory caches.
// Lock order note: acquires only ledger.Holder.mu; never acquires a.c.St.Lock().
func (a *app) syncLedgerRejection(ledgerRef string, evidenceIDs []string, text, markedBy, at, reason, counterID string) []string {
	h := a.ensureLedger()
	if h == nil {
		return nil
	}
	_ = h.Reload()
	day := strings.TrimSpace(at)
	if len(day) >= 10 {
		day = day[:10]
	}
	if day == "" && a.c != nil {
		day = a.localDay()
	}
	var retired []string
	if err := h.Update(func(ls *ledger.State) (bool, error) {
		retired = ls.RetireByLineage(ledgerRef, evidenceIDs, text, markedBy, day, reason)
		if counterID != "" {
			targets := slices.Clone(retired)
			if r := ls.Resolve(ledgerRef); r != nil && !slices.Contains(targets, r.ID) {
				targets = append(targets, r.ID)
			}
			for _, rid := range targets {
				r := ls.Resolve(rid)
				if r == nil {
					continue
				}
				if !slices.Contains(r.CounterIDs, counterID) {
					r.CounterIDs = append(r.CounterIDs, counterID)
				}
				if len(r.CounterIDs) > r.CounterCount {
					r.CounterCount = len(r.CounterIDs)
				}
				if day != "" && !slices.Contains(r.CounterDays, day) {
					r.CounterDays = append(r.CounterDays, day)
					sort.Strings(r.CounterDays)
				}
				if !slices.ContainsFunc(r.CounterEvents, func(ev ledger.SightingEvent) bool { return ev.ID == counterID }) {
					r.CounterEvents = append(r.CounterEvents, ledger.SightingEvent{
						ID:    counterID,
						Day:   day,
						Quote: reason,
					})
				}
			}
		}
		return true, nil
	}); err != nil {
		a.logf("enkeep-memory: sync ledger rejection: %v", err)
	}
	a.invalidateMemoryCaches()
	return retired
}

// syncPortraitRejectionLocked writes a shared lineage tombstone into portrait.json, marks matching claims rejected,
// saves portrait.json, swaps the in-memory snapshot, and invalidates memory caches. Caller holds a.c.St.Lock().
func (a *app) syncPortraitRejectionLocked(ledgerRef string, evidenceIDs []string, text, markedBy, now, reason string) []string {
	if a.c == nil || a.c.St == nil {
		return nil
	}
	var rejected []string
	err := a.mutatePortraitLocked(func(st *store.State, pt *portrait.Portrait, tsNow string) (bool, error) {
		at := strings.TrimSpace(now)
		if at == "" {
			at = tsNow
		}
		rejected = pt.RejectByLineage(ledgerRef, evidenceIDs, text, markedBy, at, reason)
		// Always persist when a valid tombstone lineage was provided so future rebuilds cannot resurrect it.
		return ledgerRef != "" || len(evidenceIDs) > 0 || strings.TrimSpace(text) != "", nil
	})
	if err != nil {
		a.logf("enkeep-memory: sync portrait rejection: %v", err)
	}
	return rejected
}

// syncPortraitRejection acquires a.c.St.Lock() and runs syncPortraitRejectionLocked.
func (a *app) syncPortraitRejection(ledgerRef string, evidenceIDs []string, text, markedBy, now, reason string) []string {
	if a.c == nil || a.c.St == nil {
		return nil
	}
	a.c.St.Lock()
	defer a.c.St.Unlock()
	return a.syncPortraitRejectionLocked(ledgerRef, evidenceIDs, text, markedBy, now, reason)
}

// markWrongAndSyncLineageLocked processes one or more entry / ledger-rule / portrait-claim IDs under a.c.St.Lock():
// marks L0 entries wrong (where present), writes shared lineage tombstones to BOTH ledger and portrait,
// retires matching ledger rules, rejects matching portrait claims, and invalidates memory caches.
func (a *app) markWrongAndSyncLineageLocked(ids []string, markedBy, reason string) (markedLabels []string, missing []string, l0Changed bool) {
	if a.c == nil || a.c.St == nil {
		return nil, ids, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	today := a.localDay()

	// Load current portrait & ledger snapshots for ID resolution across all 3 stores.
	var pt *portrait.Portrait
	if loaded, err := portrait.LoadExisting(a.c.St.Dir); err == nil && loaded != nil {
		pt = loaded
	} else {
		pt = a.portraitLoadedSnapshot()
	}
	if h := a.ensureLedger(); h != nil {
		_ = h.Reload()
	}
	ls := a.ledgerSnapshot()

	var specs []lineageSpec
	// tombEntries are the entries that actually received a NEW wrong verdict in
	// this call; the WP-1.4 corrections.jsonl double-key tombstone sync uses them
	// (an entry already marked wrong is a no-op and must not duplicate events).
	var tombEntries []*entry.Entry
	for _, rawID := range ids {
		id := stripMemoryIDPrefix(rawID)
		if id == "" {
			continue
		}
		if a.c.St.S.Entries[id] == nil {
			_, _ = a.c.St.FaultIn(id) // an entry the cold tier holds is marked like any other
		}
		if e := a.c.St.S.Entries[id]; e != nil {
			verdictsBefore := len(e.Verdicts)
			markedE, err := a.c.MarkWrongBy(id, markedBy, reason)
			if err == nil {
				l0Changed = true
				if markedE != nil && len(markedE.Verdicts) > verdictsBefore {
					tombEntries = append(tombEntries, markedE)
				}
				line := recall.Line(e)
				specs = append(specs, lineageSpec{
					LedgerRef:   strings.TrimSpace(e.LedgerRef),
					EvidenceIDs: []string{e.ID},
					Text:        line,
					OriginID:    e.ID,
				})
				markedLabels = append(markedLabels, fmt.Sprintf("%s (%s)", id, cut(line, 60)))
				continue
			}
		}
		if ls != nil {
			if r := ls.Resolve(id); r != nil {
				baseIDs := r.BaseEvidenceIDs()
				// Mark directly-linked L0 entries whose LedgerRef explicitly points to r.ID wrong as well.
				for _, eid := range baseIDs {
					if e := a.c.St.S.Entries[eid]; e != nil && strings.TrimSpace(e.LedgerRef) == r.ID {
						if _, err := a.c.MarkWrongBy(eid, markedBy, reason); err == nil {
							l0Changed = true
						}
					}
				}
				specs = append(specs, lineageSpec{
					LedgerRef:   r.ID,
					EvidenceIDs: baseIDs,
					Text:        r.Text,
					OriginID:    r.ID,
				})
				markedLabels = append(markedLabels, fmt.Sprintf("%s (%s)", r.ID, cut(r.EffectiveText(), 60)))
				continue
			}
		}
		if pt != nil {
			if cl, ok := pt.FindClaim(id); ok {
				evIDs := portrait.ClaimBaseEvidenceIDs(cl)
				ref := portrait.ClaimLedgerRef(cl)
				for _, eid := range evIDs {
					if e := a.c.St.S.Entries[eid]; e != nil && ref == "" && strings.TrimSpace(e.LedgerRef) != "" {
						ref = strings.TrimSpace(e.LedgerRef)
					}
				}
				specs = append(specs, lineageSpec{
					LedgerRef:   ref,
					EvidenceIDs: evIDs,
					Text:        cl.Shown(),
					OriginID:    cl.ID,
				})
				markedLabels = append(markedLabels, fmt.Sprintf("%s (%s)", cl.ID, cut(cl.Shown(), 60)))
				continue
			}
		}
		missing = append(missing, id)
	}

	for _, sp := range specs {
		a.syncLedgerRejection(sp.LedgerRef, sp.EvidenceIDs, sp.Text, markedBy, today, reason, "")
		a.syncPortraitRejectionLocked(sp.LedgerRef, sp.EvidenceIDs, sp.Text, markedBy, now, reason)
	}
	// WP-1.4 I-5: persist double-key tombstones (value fingerprint + primary
	// evidence coordinate) for slot-identifiable entries. This runs for the
	// enkeep_mark_wrong tool, the marks-queue drain and Hub mark-wrong events
	// alike; it is unconditional on settle_v2 so marks made while the switch
	// is off still protect replays once shadow/on is enabled.
	a.syncCorrectionTombstonesForEntries(tombEntries)
	if len(specs) > 0 || l0Changed {
		a.invalidateMemoryCaches()
	}
	return markedLabels, missing, l0Changed
}

// handleHubMarkWrong implements Path D (v0.6 P0-8): when Hub emits assistant.entries.changed with
// status="wrong" for a non-rulebook entry, propagate the rejection into local L0, ledger, portrait,
// shared lineage tombstones, and invalidate memory caches immediately.
func (a *app) handleHubMarkWrong(ctx context.Context, eventID, recordID, text, reason string) {
	if a == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "hub_mark_wrong"
	}
	var candIDs []string
	for _, raw := range []string{recordID, eventID} {
		if id := stripMemoryIDPrefix(raw); id != "" && !slices.Contains(candIDs, id) {
			candIDs = append(candIDs, id)
		}
	}
	if len(candIDs) == 0 && strings.TrimSpace(text) == "" {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	today := a.localDay()

	fallbackSpec := func() (ledgerRef string, evIDs []string) {
		for _, id := range candIDs {
			if isLedgerRuleIDStr(id) {
				if ledgerRef == "" {
					ledgerRef = id
				}
			} else if !strings.HasPrefix(id, "pt-") {
				evIDs = append(evIDs, id)
			}
		}
		return ledgerRef, entry.NormalizeLineageIDs(evIDs)
	}

	if a.c != nil && a.c.St != nil {
		a.ensureLiveDeltaHooks()
		// Step 1 (v0.7 D8): durably append LiveDelta tombstone lock-free so local exits suppress immediately (< 1s).
		deltaEvs, _ := a.buildLiveDeltaTombstoneEvents(store.LiveDeltaMarkWrong, candIDs, "hub_mark_wrong", reason, text)
		appended, _, aerr := a.c.St.LiveDelta().AppendBatch(deltaEvs)
		if aerr != nil {
			a.logf("enkeep-memory: hub mark wrong live-delta append: %v", aerr)
		}
		a.invalidateMemoryCaches()

		// Step 2: Try non-blocking primary commit; if Daily/Weekly holds runMu/St.Lock(), leave LiveDelta active
		// and schedule background drain without blocking the Hub event handler.
		if unlock, ok := a.c.TryLockPrimary(); ok {
			marked, _, l0Changed := a.markWrongAndSyncLineageLocked(candIDs, "hub_mark_wrong", reason)
			if len(marked) == 0 {
				// No existing local entity matched by ID yet: still persist a lineage tombstone so future builds
				// or seed re-imports carrying this ID or text never resurrect it.
				ref, evIDs := fallbackSpec()
				a.syncLedgerRejection(ref, evIDs, text, "hub_mark_wrong", today, reason, "")
				a.syncPortraitRejectionLocked(ref, evIDs, text, "hub_mark_wrong", now, reason)
			}
			var maxSeq uint64
			if len(appended) > 0 {
				if a.c.St.S.AppliedLiveDelta == nil {
					a.c.St.S.AppliedLiveDelta = map[string]string{}
				}
				for _, ev := range appended {
					a.c.St.S.AppliedLiveDelta[ev.EventID] = ev.At
					if ev.Seq > maxSeq {
						maxSeq = ev.Seq
					}
				}
			}
			drainSeq, _, _ := a.c.DrainLiveDeltaLocked()
			if drainSeq > maxSeq {
				maxSeq = drainSeq
			}
			if l0Changed {
				a.withdraw(ctx)
			}
			if l0Changed || maxSeq > 0 {
				if err := a.c.St.Save(); err != nil {
					a.logf("enkeep-memory: hub mark wrong save: %v", err)
				} else {
					a.c.Publish()
					_ = a.c.TruncateLiveDeltaAfterPublish(maxSeq)
				}
			}
			unlock()
		} else {
			// Primary writer busy (e.g. Daily/Weekly): LiveDelta already suppresses all local exits immediately;
			// persist ledger tombstone now (own lock) and schedule background drain for primary state + portrait.
			a.scheduleLiveDeltaDrain()
			ref, evIDs := fallbackSpec()
			a.syncLedgerRejection(ref, evIDs, text, "hub_mark_wrong", today, reason, "")
		}
	} else {
		ref, evIDs := fallbackSpec()
		a.syncLedgerRejection(ref, evIDs, text, "hub_mark_wrong", today, reason, "")
	}
	a.invalidateMemoryCaches()
	a.warmMemoryPoolAsync()
}

// tombstoneHealthSummary computes lock-free shared tombstone counts and non-origin collateral hits (v0.6 I-8)
// across both ledger-state.json and portrait.json for display on the health page.
func (a *app) tombstoneHealthSummary() tombstoneHealthSummary {
	var out tombstoneHealthSummary
	if a == nil {
		return out
	}
	ls := a.ledgerSnapshot()
	pt := a.portraitLoadedSnapshot()

	// Collect unique canonical tombstones across ledger & portrait.
	seenTS := map[string]bool{}
	var allTS []entry.LineageTombstone
	addTS := func(raw entry.LineageTombstone) {
		c := raw.Canonical()
		if c.TextFingerprint != "" {
			c.TextFingerprint = norm.Q(c.TextFingerprint)
		}
		if c.Empty() {
			return
		}
		k := c.LedgerRef + "|" + strings.Join(c.EvidenceIDs, ",") + "|" + c.TextFingerprint
		if seenTS[k] {
			return
		}
		seenTS[k] = true
		allTS = append(allTS, c)
	}
	if ls != nil {
		for _, ts := range ls.RejectedLineages {
			addTS(ts)
		}
	}
	if pt != nil {
		for _, ts := range pt.RejectedLineages {
			addTS(ts)
		}
	}
	out.TombstoneCount = len(allTS)
	if len(allTS) == 0 {
		return out
	}

	// 1. Collateral ledger rules matched solely via shared EvidenceIDs (non-origin rules).
	if ls != nil && len(ls.Rules) > 0 {
		isExplicitRuleOrigin := func(r *ledger.LedgerRule) bool {
			rq := norm.Q(r.Text)
			for _, ts := range allTS {
				if ts.LedgerRef != "" && ts.LedgerRef == r.ID {
					return true
				}
				if ts.TextFingerprint != "" && rq != "" && rq == ts.TextFingerprint {
					return true
				}
			}
			return false
		}
		collRules := map[string]bool{}
		for _, ts := range allTS {
			if len(ts.EvidenceIDs) == 0 {
				continue
			}
			var evHits []*ledger.LedgerRule
			for _, r := range ls.Rules {
				if r == nil || r.MergedInto != "" {
					continue
				}
				baseIDs := r.BaseEvidenceIDs()
				hit := false
				for _, id := range baseIDs {
					if slices.Contains(ts.EvidenceIDs, id) {
						hit = true
						break
					}
				}
				if hit {
					evHits = append(evHits, r)
				}
			}
			if len(evHits) == 0 {
				continue
			}
			if ts.LedgerRef != "" || ts.TextFingerprint != "" {
				for _, r := range evHits {
					if isExplicitRuleOrigin(r) {
						continue
					}
					// A 1-to-1 sole ledger rule synced from a portrait_reject tombstone without a LedgerRef
					// represents the same underlying guardrail rather than collateral damage.
					if len(evHits) == 1 && ts.LedgerRef == "" && ts.MarkedBy == "portrait_reject" {
						continue
					}
					collRules[r.ID] = true
				}
			} else if len(evHits) >= 2 {
				sort.Slice(evHits, func(i, j int) bool { return evHits[i].ID < evHits[j].ID })
				for _, r := range evHits[1:] {
					if !isExplicitRuleOrigin(r) {
						collRules[r.ID] = true
					}
				}
			}
		}
		for id := range collRules {
			out.CollateralRuleIDs = append(out.CollateralRuleIDs, id)
		}
		sort.Strings(out.CollateralRuleIDs)
	}

	// 2. Collateral portrait claims matched solely via shared EvidenceIDs.
	if pt != nil {
		out.CollateralClaimIDs = pt.ComputeCollateralClaimIDs(allTS)
	}
	out.CollateralCount = len(out.CollateralRuleIDs) + len(out.CollateralClaimIDs)
	return out
}
