package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/graph"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/portrait"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona/sdk/go/ext"
)

// memorySourceID is the memory_sources contribution's id (persona-extension.json).
const memorySourceID = "memory"

// standingProfile resolves the WP-1.5 standing nucleus profile for memory.entries and ExitTrace
// compilation. Precedence (highest first):
//  1. ENKEEP_STANDING_PROFILE environment override (ops/testing, same convention as
//     ENKEEP_OVERVIEW_STANDING / ENKEEP_STANDING_AUTO_PROMOTE);
//  2. the saved Persona settings value a.cfg().StandingProfile (the manifest
//     configuration.standing_profile switch, hot-applied by app.UpdateConfig);
//  3. the safe default "legacy", which keeps the v05/v06 allocator and wire output unchanged.
//
// The receiver and its Curator are nil-safe so unit tests can call the resolver on a bare app.
func (a *app) standingProfile() string {
	if v := strings.TrimSpace(os.Getenv(memsrc.StandingProfileEnv)); v != "" {
		return memsrc.NormalizeStandingProfile(v)
	}
	if v := strings.TrimSpace(a.cfg().StandingProfile); v != "" {
		return memsrc.NormalizeStandingProfile(v)
	}
	return memsrc.StandingProfileLegacy
}

// standingAllocMode maps the resolved profile onto the memsrc selection mode channel that
// compileStandingWithOptions projects into ResidentOptions (its effective-options copy carries
// AllocMode but not the newer StandingProfile field). Legacy returns "" so the default v06 allocator
// and any carrier alloc-mode A/B selection behave exactly as before.
func (a *app) standingAllocMode() string {
	if a.standingProfile() == memsrc.StandingProfileCore15 {
		return memsrc.StandingProfileCore15
	}
	return ""
}

type personPortraitsCacheKey struct {
	st             *store.State
	entriesLen     int
	contactsLen    int
	mergesLen      int
	graphMerges    int
	graphNodes     int
	k14On          bool
	k15On          bool
	today          string
	focusLimit     int
	lang           string
	dualChannel    bool
	claimsRead     string
	corrLogVersion string
	gen            uint64
	liveDeltaGen   uint64
}

type extrasCacheKey struct {
	ppKey            personPortraitsCacheKey
	asOfDay          string
	ov               *overview.State
	ovPatternsLen    int
	led              *ledger.State
	ledRulesLen      int
	ledTombstonesLen int
	ledUpdatedAt     string
	pt               *portrait.Portrait
	ptGeneratedAt    string
	ptBasisHash      string
	ptTombstonesLen  int
	rbCacheVersion   uint64
	includeAllLedger bool
	promoteMode      string // I-3 standing_auto_promote: shadow and active compile different extras
	ovStanding       string // v0.7 overview_standing: single keeps overview patterns recall-only
	ovWithState      bool   // true when overview.ExitStateFor supplies live state to overview exits
	unifiedLine      bool   // true when upstream carriers emit raw fields for unified exitline formatting
	claimsRead       string // off | shadow | on: isolates caches across claims_read hot-reload
	corrLogSize      int64  // applicability-corrections.jsonl byte size when claimsRead != off (0 when off)
	corrLogModNano   int64  // applicability-corrections.jsonl mtime unix nano when claimsRead != off (0 when off)
	corrLogVersion   string // corrections log version token when claimsRead == on ("" when off/shadow)
	liveDeltaGen     uint64 // v0.7 D8: bumps on any LiveDelta append or truncation
}

type exitTraceCacheKey struct {
	extrasKey extrasCacheKey
	room      int
	profile   string // WP-1.5 standing profile (legacy | core15)
}

// sfGroup is a lightweight stdlib-only singleflight coalescer preventing duplicate concurrent cold
// rebuilds of cachedPersonPortraits and buildExtras without introducing external dependencies.
type sfCall[V any] struct {
	wg  sync.WaitGroup
	val V
}

type sfGroup[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*sfCall[V]
}

func (g *sfGroup[K, V]) Do(key K, fn func() V) V {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[K]*sfCall[V])
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val
	}
	c := &sfCall[V]{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()
	c.val = fn()
	return c.val
}

type (
	personPortraitsSF = sfGroup[personPortraitsCacheKey, []entry.PersonPortraitExport]
	extrasBuildSF     = sfGroup[extrasCacheKey, []memsrc.Extra]
)

type memorySourceCache struct {
	gen              uint64
	ppKey            personPortraitsCacheKey
	ppValid          bool
	ppItems          []entry.PersonPortraitExport
	ppBuilds         uint64
	memKey           extrasCacheKey
	memValid         bool
	memExtras        []memsrc.Extra
	memExtrasGen     uint64
	memBuilds        uint64
	traceExtrasKey   extrasCacheKey
	traceExtrasValid bool
	traceExtras      []memsrc.Extra
	exitKey          exitTraceCacheKey
	exitValid        bool
	exitCands        []memsrc.Candidate
	exitTraces       []entry.ExitTraceItem
}

func (a *app) invalidateMemoryCaches() {
	if a == nil {
		return
	}
	a.memCacheMu.Lock()
	a.memCache.gen++
	a.memCache.ppKey = personPortraitsCacheKey{}
	a.memCache.ppValid = false
	a.memCache.ppItems = nil
	a.memCache.memKey = extrasCacheKey{}
	a.memCache.memValid = false
	a.memCache.memExtras = nil
	a.memCache.traceExtrasKey = extrasCacheKey{}
	a.memCache.traceExtrasValid = false
	a.memCache.traceExtras = nil
	a.memCache.exitKey = exitTraceCacheKey{}
	a.memCache.exitValid = false
	a.memCache.exitCands = nil
	a.memCache.exitTraces = nil
	a.memCacheMu.Unlock()
	if a.c != nil && a.c.St != nil {
		a.c.St.LiveDelta().ClearOverlayCache()
	}
	memsrc.ClearPagePoolCache()
	// Drop the process-local W2 freeze dedup cache; the on-disk freeze ledger
	// and frozen surface remain the durable same-day snapshot.
	a.w2FreezeMu.Lock()
	a.w2FreezeCache = nil
	a.w2FreezeMu.Unlock()
	a.clearWireApplicabilityAudit()
}

func (a *app) liveDeltaGen() uint64 {
	if a == nil || a.c == nil || a.c.St == nil {
		return 0
	}
	return a.c.St.LiveDelta().Gen()
}

func (a *app) effectiveState(base *store.State) *store.State {
	if a == nil || a.c == nil || base == nil {
		return base
	}
	eff, _, _ := a.c.EffectiveState(base)
	return eff
}

// memory answers the hub's memory_sources calls (memory.entries, 0.2.0-beta.42): one page of the curated entries,
// read from the last published snapshot, never from the live state (a run holds the store's lock for its whole pass,
// and the call has 5 seconds). Read-only. Before the first snapshot it answers not_ready.
func (a *app) memory(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if method != "entries" {
		return nil, ext.UnknownMethod("memory." + method)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var p memsrc.Params
	if err := strictDecode(raw, &p); err != nil {
		return nil, &ext.Error{Code: "invalid", Message: "invalid memory.entries parameters: " + err.Error()}
	}
	if p.Contribution != memorySourceID {
		return nil, ext.NoContribution(p.Contribution)
	}
	if p.Limit < 1 || p.Limit > memsrc.MaxLimit || len(p.After) > memsrc.MaxAfter {
		return nil, &ext.Error{Code: "invalid", Message: fmt.Sprintf("limit is 1 to %d, after at most %d bytes", memsrc.MaxLimit, memsrc.MaxAfter)}
	}
	res, _, err := a.memoryPageCtx(ctx, p)
	if errors.Is(err, memsrc.ErrBadAfter) {
		return nil, &ext.Error{Code: "invalid", Message: err.Error()}
	}
	return res, err
}

// exportPersonPortraitsFromStateWithClaims builds Focus Roster dual-channel exports purely from a read-only state snapshot.
// When dualChannel is false, private Channel 2 fields (PortraitSummary, Inferred, UserEvals, ReportedMentions)
// are stripped so memsrc emits only objective Channel 1 (person:fact:<id>) items.
func exportPersonPortraitsFromStateWithClaims(st *store.State, today string, focusLimit int, lang string, dualChannel bool, claimsIn sharedClaimsInput, audit *people.ClaimsFilterAudit) []entry.PersonPortraitExport {
	if st == nil || len(st.Contacts) == 0 || !entry.On(st.Switches, entry.K14People) {
		return nil
	}
	in := people.Input{
		Entries:       st.Entries,
		Contacts:      st.Contacts,
		Merges:        st.PersonMerges,
		GraphMerges:   graph.PersonMergesFromGraph(st),
		Switches:      st.Switches,
		Rhythm:        st.Rhythm,
		QuoteOf:       st.QuoteOf,
		Today:         today,
		ColdForPerson: st.ColdEntriesForPerson,
		ColdEntryByID: st.ColdEntryByID,
		ClaimsSource:  claimsIn.Source,
		ClaimsBase:    claimsIn.Base,
		ClaimsAudit:   audit,
	}
	items := exportPersonPortraitsWithIndex(people.NewCardIndex(in), focusLimit, lang, dualChannel)
	return memsrc.AttachDerivedAliases(st, items)
}

func exportPersonPortraitsWithIndex(idx *people.CardIndex, focusLimit int, lang string, dualChannel bool) []entry.PersonPortraitExport {
	items := people.ExportPersonPortraitsWithIndex(idx, focusLimit, lang)
	if !dualChannel {
		for i := range items {
			items[i].PortraitSummary = ""
			items[i].Inferred = nil
			items[i].UserEvals = nil
			items[i].ReportedMentions = nil
		}
	}
	return items
}

func (a *app) personPortraitsKey(st *store.State, gen uint64, asOfDay string, claimsIn sharedClaimsInput) personPortraitsCacheKey {
	if st == nil {
		return personPortraitsCacheKey{gen: gen}
	}
	today := asOfDay
	if today == "" {
		today = latestActiveDay(st)
	}
	if today == "" && a.c != nil {
		today = a.localDay()
	}
	focusLimit := people.DefaultFocusLimit
	dualChannel := true
	if a.c != nil {
		cfg := a.cfg()
		focusLimit = cfg.FocusLimit()
		dualChannel = cfg.PeoplePortraitDualChannel
	}
	graphMerges := 0
	graphNodes := 0
	if st.Graph != nil {
		graphMerges = len(st.Graph.Merges)
		graphNodes = len(st.Graph.Nodes)
	}
	crMode := ""
	corrVer := ""
	if claimsIn.Mode == curate.ClaimsReadOn {
		crMode = claimsIn.Mode
		corrVer = claimsIn.CorrectionsVersion
	}
	return personPortraitsCacheKey{
		st:             st,
		entriesLen:     len(st.Entries),
		contactsLen:    len(st.Contacts),
		mergesLen:      len(st.PersonMerges),
		graphMerges:    graphMerges,
		graphNodes:     graphNodes,
		k14On:          entry.On(st.Switches, entry.K14People),
		k15On:          entry.On(st.Switches, entry.K15Inferred),
		today:          today,
		focusLimit:     focusLimit,
		lang:           a.prefLang(),
		dualChannel:    dualChannel,
		claimsRead:     crMode,
		corrLogVersion: corrVer,
		gen:            gen,
		liveDeltaGen:   a.liveDeltaGen(),
	}
}

func (a *app) cachedPersonPortraits(st *store.State, key personPortraitsCacheKey, claimsIn sharedClaimsInput) []entry.PersonPortraitExport {
	if st == nil || len(st.Contacts) == 0 || !key.k14On {
		return nil
	}
	a.memCacheMu.RLock()
	if a.memCache.ppValid && a.memCache.ppKey == key {
		items := a.memCache.ppItems
		a.memCacheMu.RUnlock()
		return items
	}
	a.memCacheMu.RUnlock()

	return a.ppSF.Do(key, func() []entry.PersonPortraitExport {
		a.memCacheMu.RLock()
		if a.memCache.ppValid && a.memCache.ppKey == key {
			items := a.memCache.ppItems
			a.memCacheMu.RUnlock()
			return items
		}
		a.memCacheMu.RUnlock()

		items := exportPersonPortraitsFromStateWithClaims(st, key.today, key.focusLimit, key.lang, key.dualChannel, claimsIn, nil)

		a.memCacheMu.Lock()
		// Store only if no invalidation occurred while building.
		if a.memCache.gen == key.gen {
			a.memCache.ppKey = key
			a.memCache.ppItems = items
			a.memCache.ppValid = true
			a.memCache.ppBuilds++
		}
		a.memCacheMu.Unlock()
		return items
	})
}

// rulebookCacheVersion reads the monotonic version of the in-memory Hub rulebook cache without
// initializing any Hub client or performing network/disk I/O.
func (a *app) rulebookCacheVersion() uint64 {
	if a == nil {
		return 0
	}
	a.rbMu.Lock()
	svc := a.rb
	a.rbMu.Unlock()
	if svc == nil {
		return 0
	}
	return svc.CacheVersion()
}

// cachedRulebookDedupRules projects active Hub managed rulebook entries purely from the existing
// in-memory rulebook.Cache snapshot (zero local SSOT copy, zero Hub RPCs) for pre-compile standing dedup.
func (a *app) cachedRulebookDedupRules() []memsrc.RulebookRule {
	if a == nil {
		return nil
	}
	a.rbMu.Lock()
	svc := a.rb
	a.rbMu.Unlock()
	if svc == nil {
		return nil
	}
	snaps, _ := svc.CachedActiveSnapshot()
	if len(snaps) == 0 {
		return nil
	}
	out := make([]memsrc.RulebookRule, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, memsrc.RulebookRule{
			ID:          s.ID,
			Rulebook:    s.Rulebook,
			Key:         s.Key,
			Group:       s.Group,
			Text:        s.Text,
			CompactText: s.CompactText,
			ExtID:       s.ExtID,
			Tags:        s.Tags,
		})
	}
	return out
}

func (a *app) buildExtrasKeyWithClaims(st *store.State, includeAllLedger bool, asOfDay string, unifiedLine bool, gen uint64, claimsIn sharedClaimsInput) (extrasCacheKey, *overview.State, *store.State, *ledger.State, *portrait.Portrait) {
	ppKey := a.personPortraitsKey(st, gen, asOfDay, claimsIn)
	var ov *overview.State
	ovLen := 0
	if a.ov != nil {
		ov = a.ov.Snapshot()
		if ov != nil {
			ovLen = len(ov.Patterns)
		}
	}
	led := a.ledgerSnapshot()
	ledLen := 0
	ledTombLen := 0
	ledUpdated := ""
	if led != nil {
		ledLen = len(led.Rules)
		ledTombLen = len(led.RejectedLineages)
		ledUpdated = led.UpdatedAt
	}
	pt := a.portraitLoadedSnapshot()
	ptGen := ""
	ptBasis := ""
	ptTombLen := 0
	if pt != nil {
		ptGen = pt.GeneratedAt
		ptBasis = pt.BasisHash
		ptTombLen = len(pt.RejectedLineages)
	}
	ovSt := overview.ExitStateFor(st, unifiedLine)
	crMode := claimsIn.Mode
	var corrSize, corrMod int64
	corrVer := ""
	if crMode == curate.ClaimsReadOn {
		corrSize = claimsIn.CorrectionsSize
		corrMod = claimsIn.CorrectionsModNano
		corrVer = claimsIn.CorrectionsVersion
	}
	key := extrasCacheKey{
		ppKey:            ppKey,
		asOfDay:          asOfDay,
		ov:               ov,
		ovPatternsLen:    ovLen,
		led:              led,
		ledRulesLen:      ledLen,
		ledTombstonesLen: ledTombLen,
		ledUpdatedAt:     ledUpdated,
		pt:               pt,
		ptGeneratedAt:    ptGen,
		ptBasisHash:      ptBasis,
		ptTombstonesLen:  ptTombLen,
		rbCacheVersion:   a.rulebookCacheVersion(),
		includeAllLedger: includeAllLedger,
		promoteMode:      a.standingPromoteMode(),
		ovStanding:       a.overviewStandingMode(),
		ovWithState:      ovSt != nil,
		unifiedLine:      unifiedLine,
		claimsRead:       crMode,
		corrLogSize:      corrSize,
		corrLogModNano:   corrMod,
		corrLogVersion:   corrVer,
		liveDeltaGen:     a.liveDeltaGen(),
	}
	return key, ov, ovSt, led, pt
}

func (a *app) stateDir() string {
	if a == nil {
		return ""
	}
	if a.c != nil && a.c.St != nil && strings.TrimSpace(a.c.St.Dir) != "" {
		return a.c.St.Dir
	}
	return a.dataDir
}

// correctionLogStat returns the (size, modTimeUnixNano) of
// applicability-corrections.jsonl ONLY when claimsRead is "on". Under "off"
// and "shadow", it performs zero filesystem syscalls and returns (0, 0).
func (a *app) correctionLogStat(claimsRead string) (int64, int64) {
	if curate.NormalizeClaimsRead(claimsRead) != curate.ClaimsReadOn {
		return 0, 0
	}
	return statCorrectionsFile(a.stateDir(), a.statCorrectionLog)
}

func (a *app) recordClaimsLogHealth(claimsIn sharedClaimsInput) {
	if a == nil {
		return
	}
	a.claimsLogMu.Lock()
	defer a.claimsLogMu.Unlock()
	if claimsIn.ConfiguredMode != curate.ClaimsReadOn {
		a.claimsLogHealth = claimsLogHealthSnapshot{}
		return
	}
	if claimsIn.CorrectionsUnreadable {
		a.claimsLogHealth = claimsLogHealthSnapshot{
			unreadable: true,
			stopped:    claimsIn.CorrectionsStopped,
			issueCount: claimsIn.CorrectionsIssueCount,
			reason:     claimsIn.CorrectionsUnreadableReason,
		}
		return
	}
	a.claimsLogHealth = claimsLogHealthSnapshot{}
}

// claimsCorrectionLogStatusLine reports unreadable applicability-corrections
// log state in enkeep_rerun_status (count, stopped flag, and sanitized reason;
// never entry text) whenever claims_read=on fell back fail-closed to off.
func (a *app) claimsCorrectionLogStatusLine() string {
	if a == nil || a.c == nil || a.claimsReadMode() != curate.ClaimsReadOn {
		return ""
	}
	a.claimsLogMu.Lock()
	h := a.claimsLogHealth
	a.claimsLogMu.Unlock()
	if !h.unreadable {
		return ""
	}
	return fmt.Sprintf("Claims correction log: unreadable (issues=%d stopped=%t reason=%s); claims_read fell back to off and wire triples are withheld.",
		h.issueCount, h.stopped, h.reason)
}

// claimsInputForState builds the authoritative claims-reading input ONCE per
// request entry through the single shared buildSharedClaimsInputWithStat
// constructor also used by offline commands.
func (a *app) claimsInputForState(st *store.State) sharedClaimsInput {
	in := buildSharedClaimsInputWithStat(st, a.stateDir(), a.claimsReadMode(), nil, nil, false, a.statCorrectionLog)
	a.recordClaimsLogHealth(in)
	return in
}

// claimsSourceForState returns the shared exitline.ClaimsSource for st.
func (a *app) claimsSourceForState(st *store.State) *exitline.ClaimsSource {
	return a.claimsInputForState(st).Source
}

// buildExtras assembles the overview L1 extras plus the v0.5 carrier Extra (ledger rules, 10-dim portrait,
// and Focus people dual-channel exports) and v0.6 read-only Hub rulebook.Cache dedup & tombstone carrier Extras,
// cached by immutable snapshot pointers so multi-page memory.entries reads and UI subpages avoid redundant O(N) rebuilds.
// asOfDay is passed explicitly all the way through ledger, Focus people, and memsrc compilation (P0-11 / D4).
func (a *app) buildExtras(st *store.State, includeAllLedger bool, asOfDay string) []memsrc.Extra {
	gen := a.memCacheGeneration()
	claimsIn := a.claimsInputForState(st)
	return a.buildExtrasWithClaims(st, includeAllLedger, asOfDay, false, gen, claimsIn)
}

// buildExtrasWithUnifiedLine builds the cached extras slice sharing a single
// overview.ExitStateFor evaluation between cache key and builder. When
// unifiedLine is true, upstream carriers (overview, ledger, portrait) emit raw
// unformatted fields so downstream memsrc formats every line once.
func (a *app) buildExtrasWithUnifiedLine(st *store.State, includeAllLedger bool, asOfDay string, unifiedLine bool) []memsrc.Extra {
	gen := a.memCacheGeneration()
	claimsIn := a.claimsInputForState(st)
	return a.buildExtrasWithClaims(st, includeAllLedger, asOfDay, unifiedLine, gen, claimsIn)
}

// buildExtrasWithClaims builds the cached extras slice using a single
// pre-captured (gen, claimsIn) snapshot so the cache key and built content
// always originate from the exact same claims_read state.
func (a *app) buildExtrasWithClaims(st *store.State, includeAllLedger bool, asOfDay string, unifiedLine bool, gen uint64, claimsIn sharedClaimsInput) []memsrc.Extra {
	key, ov, ovSt, led, pt := a.buildExtrasKeyWithClaims(st, includeAllLedger, asOfDay, unifiedLine, gen, claimsIn)

	a.memCacheMu.RLock()
	if includeAllLedger {
		if a.memCache.traceExtrasValid && a.memCache.traceExtrasKey == key {
			cached := a.memCache.traceExtras
			a.memCacheMu.RUnlock()
			return cached
		}
	} else {
		if a.memCache.memValid && a.memCache.memKey == key {
			cached := a.memCache.memExtras
			a.memCacheMu.RUnlock()
			return cached
		}
	}
	a.memCacheMu.RUnlock()

	return a.extrasSF.Do(key, func() []memsrc.Extra {
		a.memCacheMu.RLock()
		if includeAllLedger {
			if a.memCache.traceExtrasValid && a.memCache.traceExtrasKey == key {
				cached := a.memCache.traceExtras
				a.memCacheMu.RUnlock()
				return cached
			}
		} else {
			if a.memCache.memValid && a.memCache.memKey == key {
				cached := a.memCache.memExtras
				a.memCacheMu.RUnlock()
				return cached
			}
		}
		a.memCacheMu.RUnlock()

		var extras []memsrc.Extra
		if ov != nil {
			recallOnly := key.ovStanding == curate.OverviewStandingSingle
			if unifiedLine {
				extras = overview.ExitsWithOptions(ovSt, ov, overview.ExitOptions{
					UnifiedLine:  true,
					RecallOnly:   recallOnly,
					ClaimsCtx:    claimsIn.Base,
					ClaimsSource: claimsIn.Source,
				})
			} else if recallOnly {
				// v0.7 single source: the overview's patterns stay in recall; they stand only through the ledger and
				// the portrait they were handed to (migrate-v07).
				extras = overview.ExitsRecallOnly(ovSt, ov)
			} else {
				extras = overview.ExitsWithState(ovSt, ov)
			}
		}
		tombstones := a.sharedRejectedLineages()
		var carrier memsrc.Extra
		if led != nil {
			pol := a.ledgerPolicy()
			if unifiedLine {
				lOpts := ledger.ExportOptions{UnifiedLine: true, ClaimsCtx: claimsIn.Base, ClaimsSource: claimsIn.Source}
				if includeAllLedger {
					carrier.LedgerItems = led.ExportAllWithOptions(st, asOfDay, pol, lOpts)
				} else {
					carrier.LedgerItems = led.ExportResidentWithOptions(st, asOfDay, pol, lOpts)
				}
			} else if includeAllLedger {
				carrier.LedgerItems = led.ExportAllWithPolicy(st, asOfDay, pol)
			} else {
				carrier.LedgerItems = led.ExportResidentWithPolicy(st, asOfDay, pol)
			}
			if len(tombstones) > 0 && len(carrier.LedgerItems) > 0 {
				carrier.LedgerItems = filterLedgerItemsByTombstones(carrier.LedgerItems, tombstones)
			}
		}
		if pt != nil {
			var pv entry.PortraitExportView
			if unifiedLine {
				pv = pt.ExportViewWithOptions(st, portrait.ExportOptions{UnifiedLine: true, ClaimsCtx: claimsIn.Base, ClaimsSource: claimsIn.Source})
			} else {
				pv = pt.ExportView()
			}
			if len(tombstones) > 0 && len(pv.Claims) > 0 {
				pv.Claims = filterPortraitClaimsByTombstones(pv.Claims, tombstones)
			}
			if pv.BioOverview != "" || len(pv.Claims) > 0 {
				carrier.Portrait = &pv
			}
		}
		if st != nil && len(st.Contacts) > 0 {
			carrier.PersonPortraits = a.cachedPersonPortraits(st, key.ppKey, claimsIn)
		}
		if len(carrier.LedgerItems) > 0 || carrier.Portrait != nil || len(carrier.PersonPortraits) > 0 {
			extras = append(extras, carrier)
		}
		if rbRules := a.cachedRulebookDedupRules(); len(rbRules) > 0 {
			extras = append(extras, memsrc.RulebookDedupExtras(rbRules)...)
		}
		if len(tombstones) > 0 {
			extras = append(extras, memsrc.LineageTombstoneExtras(tombstones)...)
		}

		a.memCacheMu.Lock()
		if a.memCache.gen == key.ppKey.gen {
			if includeAllLedger {
				a.memCache.traceExtrasKey = key
				a.memCache.traceExtras = extras
				a.memCache.traceExtrasValid = true
			} else {
				a.memCache.memKey = key
				a.memCache.memExtras = extras
				a.memCache.memValid = true
				a.memCache.memBuilds++
				a.memCache.memExtrasGen++
			}
		}
		a.memCacheMu.Unlock()
		return extras
	})
}

// memoryExtras returns the extras passed into memsrc.HubPageWith for live memory.entries RPCs.
func (a *app) memoryExtras(st *store.State, asOfDay string) []memsrc.Extra {
	return a.buildExtras(st, false, asOfDay)
}

// memoryExtrasWithGen returns the cached immutable extras slice along with its monotonic generation
// so memsrc.HubPageWithContext can take the O(1) pointer/gen fast path even on page 1.
func (a *app) memoryExtrasWithGen(st *store.State, asOfDay string) ([]memsrc.Extra, uint64) {
	gen := a.memCacheGeneration()
	claimsIn := a.claimsInputForState(st)
	return a.memoryExtrasWithGenAndClaims(st, asOfDay, gen, claimsIn)
}

func (a *app) memoryExtrasWithGenAndClaims(st *store.State, asOfDay string, memGen uint64, claimsIn sharedClaimsInput) ([]memsrc.Extra, uint64) {
	extras := a.buildExtrasWithClaims(st, false, asOfDay, false, memGen, claimsIn)
	a.memCacheMu.RLock()
	var gen uint64
	if a.memCache.memValid && len(a.memCache.memExtras) == len(extras) && (len(extras) == 0 || &a.memCache.memExtras[0] == &extras[0]) {
		gen = a.memCache.memExtrasGen
	}
	a.memCacheMu.RUnlock()
	return extras, gen
}

func matchesAnyLineageTombstone(ledgerRef string, evIDs []string, texts []string, tombstones []entry.LineageTombstone) bool {
	if len(tombstones) == 0 {
		return false
	}
	for _, ts := range tombstones {
		if ts.MatchesLineage(ledgerRef, evIDs) {
			return true
		}
		if fp := norm.Q(ts.TextFingerprint); fp != "" {
			for _, txt := range texts {
				if tq := norm.Q(txt); tq != "" && tq == fp {
					return true
				}
			}
		}
	}
	return false
}

func filterLedgerItemsByTombstones(items []entry.ResidentLedgerItem, tombstones []entry.LineageTombstone) []entry.ResidentLedgerItem {
	out := make([]entry.ResidentLedgerItem, 0, len(items))
	for _, it := range items {
		evIDs := append([]string{it.ID}, it.CoveredIDs...)
		if matchesAnyLineageTombstone(it.ID, evIDs, []string{it.Text, it.CompactText}, tombstones) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func filterPortraitClaimsByTombstones(claims []entry.PortraitExportClaim, tombstones []entry.LineageTombstone) []entry.PortraitExportClaim {
	out := make([]entry.PortraitExportClaim, 0, len(claims))
	for _, cl := range claims {
		ledgerRef := ""
		for _, eid := range cl.EvidenceIDs {
			if isLedgerRuleIDStr(eid) {
				ledgerRef = eid
				break
			}
		}
		evIDs := append([]string{cl.ID}, cl.EvidenceIDs...)
		if matchesAnyLineageTombstone(ledgerRef, evIDs, []string{cl.Text}, tombstones) {
			continue
		}
		out = append(out, cl)
	}
	return out
}

// traceExtras returns the extras passed into memsrc.CompileResident / memsrc.TraceExits for ExitTrace audits.
func (a *app) traceExtras(st *store.State) []memsrc.Extra {
	return a.buildExtras(st, true, a.serviceAsOfDay())
}

// exitTraces compiles the current standing set and deterministic ExitTrace without taking the store lock,
// cached per immutable snapshot + resident budget so ledgerPage / ledgerRulePage return rapidly.
func (a *app) exitTraces(st *store.State) ([]memsrc.Candidate, []entry.ExitTraceItem) {
	if st == nil {
		return nil, nil
	}
	eff := a.effectiveState(st)
	room := memsrc.ResidentBytes
	if rb := a.cfg().ResidentBytes; rb > 0 {
		room = rb
	}
	asOfDay := a.serviceAsOfDay()
	profile := a.standingProfile()
	memGen := a.memCacheGeneration()
	claimsIn := a.claimsInputForState(eff)
	if hook := a.onAfterClaimsSnapshot; hook != nil {
		hook()
	}
	extrasKey, _, _, _, _ := a.buildExtrasKeyWithClaims(eff, true, asOfDay, false, memGen, claimsIn)
	ek := exitTraceCacheKey{extrasKey: extrasKey, room: room, profile: profile}

	a.memCacheMu.RLock()
	if a.memCache.exitValid && a.memCache.exitKey == ek {
		cands, traces := a.memCache.exitCands, a.memCache.exitTraces
		a.memCacheMu.RUnlock()
		return cands, traces
	}
	a.memCacheMu.RUnlock()

	extras := a.buildExtrasWithClaims(eff, true, asOfDay, false, memGen, claimsIn)
	cands, traces := memsrc.CompileResidentWithOptions(eff, extras, room, newResidentCompileOptions(asOfDay, a.standingAllocMode(), claimsIn))

	a.memCacheMu.Lock()
	if a.memCache.gen == memGen {
		a.memCache.exitKey = ek
		a.memCache.exitCands = cands
		a.memCache.exitTraces = traces
		a.memCache.exitValid = true
	}
	a.memCacheMu.Unlock()
	return cands, traces
}

// memoryPage is one page from the snapshot, with the pool's counts; not_ready before the first snapshot. It is the hub's
// read (memsrc.HubPageWith, 0.4.3 / 0.5.1): only the entries the hub uses, at most memsrc.HubPoolMost, so a complete read
// never passes the hub's page bound.
func (a *app) memoryPage(p memsrc.Params) (memsrc.Result, memsrc.Counts, error) {
	return a.memoryPageCtx(context.Background(), p)
}

func (a *app) memoryPageCtx(ctx context.Context, p memsrc.Params) (memsrc.Result, memsrc.Counts, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return memsrc.Result{}, memsrc.Counts{}, err
		}
	}
	// Order matters: load auditEpoch and memGen before Snapshot() and claims/wire
	// flags so concurrent Publish/UpdateConfig invalidations strictly outrank
	// in-flight reads and never allow a stale request to poison any cache.
	auditEpoch := a.wireAuditEpoch.Load()
	memGen := a.memCacheGeneration()
	snap := a.c.Live.Snapshot()
	if snap == nil || snap.State == nil {
		return memsrc.Result{}, memsrc.Counts{}, &ext.Error{Code: "not_ready", Message: "enkeep memory has not loaded its entries yet"}
	}
	if p.ResidentBytes == 0 && a.c != nil {
		p.ResidentBytes = a.cfg().ResidentBytes
	}
	eff := a.effectiveState(snap.State)
	asOfDay := p.AsOfDay
	if asOfDay == "" {
		asOfDay = a.serviceAsOfDay()
	}
	p.AsOfDay = asOfDay
	p.StandingProfile = a.standingProfile()
	// Capture claims_read mode, source, and correction log version ONCE at request entry.
	claimsIn := a.claimsInputForState(eff)
	if hook := a.onAfterClaimsSnapshot; hook != nil {
		hook()
	}
	p.ClaimsSource = claimsIn.Source
	active, reincluded := a.wireApplicabilityFlags()
	p.WireApplicability = active
	p.WireHubReincluded = reincluded
	if active {
		if len(p.WireBase.KnownProjects) == 0 && len(p.WireBase.MainSpaceNames) == 0 && len(p.WireBase.TodoClosed) == 0 {
			p.WireBase = memsrc.WireReadingBase{
				KnownProjects:  claimsIn.Base.KnownProjects,
				MainSpaceNames: claimsIn.Base.MainSpaceNames,
				TodoClosed:     claimsIn.Base.TodoClosed,
			}
		}
		if p.WireSource == nil {
			p.WireSource = claimsIn.Source
		}
		if p.WireReader == nil && a.wireReader != nil {
			p.WireReader = a.wireReader
			p.WireReaderKey = a.wireReaderKey
		} else if p.WireReader == nil && p.WireReaderKey == "" && p.WireSource != nil {
			p.WireReaderKey = claimsIn.Mode + "|" + claimsIn.CorrectionsVersion
		}
	}
	extras, extrasGen := a.memoryExtrasWithGenAndClaims(eff, asOfDay, memGen, claimsIn)
	p.ExtrasGen = extrasGen
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return memsrc.Result{}, memsrc.Counts{}, err
		}
	}
	// WP-2 Wave-2 consumption surface (self card + value-free atlas + core
	// nucleus), frozen per day with C0/C1 correction break. Off by default;
	// when disabled p.W2 stays nil and the path is the unchanged one.
	if a.selfcardAtlasEnabled() && a.c != nil && a.c.St != nil && strings.TrimSpace(a.c.St.Dir) != "" {
		surface, err := a.w2FrozenSurfaceWithClaims(eff, asOfDay, extras, memGen, claimsIn, active)
		if err != nil {
			log.Printf("enkeep-memory: selfcard_atlas surface build failed; serving the standard standing set: %v", err)
		} else {
			p.W2 = surface
		}
	}
	res, counts, err := memsrc.HubPageWithContext(ctx, eff, snap.Profile, extras, p)
	if err == nil && active && counts.WireAudit != nil {
		a.recordWireApplicabilityAudit(auditEpoch, snap.Seq, wireApplicabilityPoolKey(p), counts.WireAudit)
	}
	return res, counts, err
}

// warmMemoryPoolForSnapshot builds the sorted memory.entries pool synchronously for snap if snap is still
// the active published snapshot and the app is not closing. Called by the singleflight async workers.
func (a *app) warmMemoryPoolForSnapshot(st *store.State) {
	if a == nil || st == nil || a.c == nil || a.c.Live == nil || a.isClosed() {
		return
	}
	// Order matters: load auditEpoch and memGen before Snapshot() and claims/wire flags.
	auditEpoch := a.wireAuditEpoch.Load()
	memGen := a.memCacheGeneration()
	snap := a.c.Live.Snapshot()
	if snap == nil || snap.State != st {
		return
	}
	residentBytes := a.cfg().ResidentBytes
	eff := a.effectiveState(snap.State)
	asOfDay := a.serviceAsOfDay()
	// Capture claims_read mode, source, and correction log version ONCE at entry.
	claimsIn := a.claimsInputForState(eff)
	if hook := a.onAfterClaimsSnapshot; hook != nil {
		hook()
	}
	extras, extrasGen := a.memoryExtrasWithGenAndClaims(eff, asOfDay, memGen, claimsIn)
	if a.isClosed() || a.c.Live.Snapshot() != snap {
		return
	}
	active, reincluded := a.wireApplicabilityFlags()
	// Keep WireApplicability intact so warm builds the wireBacking=true poolBase
	// reused by the first real W2 read; only gate audit board publication when
	// selfcard_atlas is active so status lists only Hub-serving pools.
	w2Serving := a.selfcardAtlasEnabled() && a.c.St != nil && strings.TrimSpace(a.c.St.Dir) != ""
	wp := memsrc.Params{
		Contribution:      memorySourceID,
		Limit:             1,
		ResidentBytes:     residentBytes,
		AsOfDay:           asOfDay,
		ExtrasGen:         extrasGen,
		StandingProfile:   a.standingProfile(),
		ClaimsSource:      claimsIn.Source,
		WireApplicability: active,
		WireHubReincluded: reincluded,
	}
	if active {
		wp.WireBase = memsrc.WireReadingBase{
			KnownProjects:  claimsIn.Base.KnownProjects,
			MainSpaceNames: claimsIn.Base.MainSpaceNames,
			TodoClosed:     claimsIn.Base.TodoClosed,
		}
		wp.WireSource = claimsIn.Source
		if a.wireReader != nil {
			wp.WireReader = a.wireReader
			wp.WireReaderKey = a.wireReaderKey
		} else {
			wp.WireReaderKey = claimsIn.Mode + "|" + claimsIn.CorrectionsVersion
		}
	}
	_, counts, err := memsrc.HubPageWith(eff, snap.Profile, extras, wp)
	if err == nil && active && !w2Serving && counts.WireAudit != nil {
		a.recordWireApplicabilityAudit(auditEpoch, snap.Seq, wireApplicabilityPoolKey(wp), counts.WireAudit)
	}
}

// warmMemoryPoolAsync schedules a singleflight background warm of the sorted memory.entries pool for the
// current snapshot so concurrent UI/portrait updates never pile up parallel pool rebuilds or leak goroutines.
func (a *app) warmMemoryPoolAsync() {
	if a == nil || a.c == nil || a.c.Live == nil {
		return
	}
	snap := a.c.Live.Snapshot()
	if snap == nil || snap.State == nil {
		return
	}
	a.pubMu.Lock()
	if a.pubClosed {
		a.pubMu.Unlock()
		return
	}
	a.warmPending = snap.State
	if a.warmRunning {
		a.pubMu.Unlock()
		return
	}
	a.warmRunning = true
	a.warmWG.Add(1)
	a.pubMu.Unlock()
	go a.runWarmMemoryPoolWorker()
}

func (a *app) runWarmMemoryPoolWorker() {
	defer a.warmWG.Done()
	for {
		a.pubMu.Lock()
		st := a.warmPending
		a.warmPending = nil
		if a.pubClosed || st == nil {
			a.warmRunning = false
			a.pubMu.Unlock()
			return
		}
		a.pubMu.Unlock()

		a.warmMemoryPoolForSnapshot(st)
	}
}

// memoryReading reads every page as the hub would (200 a page, at most 5 pages) and says what came back, for
// enkeep_rerun_status: entries, active, standing, tagged, and how long it took.
func (a *app) memoryReading() string {
	t0 := time.Now()
	p := memsrc.Params{Contribution: memorySourceID, Limit: 200}
	var got, active, standing, pages int
	tagged := true
	var n memsrc.Counts
	for pages < 5 {
		res, c, err := a.memoryPage(p)
		if err != nil {
			return "memory.entries: " + err.Error()
		}
		n = c
		pages++
		tagged = tagged && res.Tagged
		for _, e := range res.Entries {
			got++
			if e.Status == "active" {
				active++
			}
			if e.Standing {
				standing++
			}
		}
		if !res.HasMore || res.After == "" {
			break
		}
		p.After = res.After
	}
	return fmt.Sprintf("memory.entries: %d entr(ies) in %d page(s) of %d in the pool (%d active, %d standing), tagged %t "+
		"(%d of the pool read before the 0.2.0-beta.40 tagging rules, tagged by them on reading), in %d ms; "+
		"left out for the hub: %d candidate or dormant (the hub takes active entries only), %d past the %d-entry bound",
		got, pages, n.Entries, active, standing, tagged, n.Backfilled, time.Since(t0).Milliseconds(),
		n.Withheld, n.Capped, memsrc.HubPoolMost)
}

// --- WP-2 Wave 2 consumption-layer adapter ---------------------------------
//
// These functions are the orchestration half of WP-2.1..WP-2.3: they project
// the persisted state through the shared curate slot resolver and the pure
// settle package, assemble the value-free atlas inputs, and apply the
// once-per-day freeze gate. All rendering, budgets, the I-7 defense and the
// exit-gate checks live in internal/memsrc as pure, tested code. The switch is
// selfcard_atlas (default false); with it off none of this runs on the read
// path.

// w2FlagSettleV2W0Retired mirrors curate.flagSettleV2W0Retired (unexported in
// the curate package, which this work package does not modify): a W0
// transition seed retired by the v2 pass must never re-enter the W2 projection.
const w2FlagSettleV2W0Retired = "settle_v2:w0_seed_retired"

// selfcardAtlasEnabled resolves the WP-2 switch with the same nil-safe receiver
// convention as standingProfile.
func (a *app) selfcardAtlasEnabled() bool {
	if a == nil || a.c == nil {
		return false
	}
	return a.cfg().SelfcardAtlasOn()
}

// setHubCapabilities publishes an immutable copy of the Hub handshake capability
// list via atomic.Pointer so readers need no lock.
func (a *app) setHubCapabilities(caps []string) {
	if a == nil {
		return
	}
	if len(caps) == 0 {
		a.hubCaps.Store(nil)
		return
	}
	cp := append([]string(nil), caps...)
	a.hubCaps.Store(&cp)
}

// hubCapabilities returns the immutable capability slice recorded at initialize.
func (a *app) hubCapabilities() []string {
	if a == nil {
		return nil
	}
	p := a.hubCaps.Load()
	if p == nil {
		return nil
	}
	return *p
}

// wirePoolAuditRecord pairs one pool's deduplicated wire applicability audit
// with its pool identity (surface/profile/room) and monotonic snapshot sequence.
type wirePoolAuditRecord struct {
	Pool        string
	SnapshotSeq uint64
	Audit       memsrc.WireApplicabilityAudit
}

// wireAuditBoard is an immutable per-snapshot map of pool audits stored behind
// app.wireAudit (atomic.Pointer) so concurrent pools never overwrite each other,
// stale older snapshots or pre-invalidation in-flight reads never overwrite
// newer boards, and readers always receive deep-copied immutable values.
// Known display-only limitation: across local midnight, in-flight reads sharing
// the same (epoch, snapSeq, poolKey) with pre- vs post-midnight asOfDay can
// briefly alternate status counts until pre-midnight requests finish.
type wireAuditBoard struct {
	epoch   uint64
	snapSeq uint64
	pools   map[string]wirePoolAuditRecord
}

func wireApplicabilityPoolKey(p memsrc.Params) string {
	surface := "standard"
	if p.W2 != nil && len(p.W2.Entries) > 0 {
		surface = "w2"
	}
	profile := memsrc.NormalizeStandingProfile(p.StandingProfile)
	room := memsrc.ClampResidentBytes(p.ResidentBytes)
	return fmt.Sprintf("%s/%s/%dB", surface, profile, room)
}

func (a *app) clearWireApplicabilityAudit() {
	if a == nil {
		return
	}
	ep := a.wireAuditEpoch.Add(1)
	var liveSeq uint64
	if a.c != nil && a.c.Live != nil {
		if snap := a.c.Live.Snapshot(); snap != nil {
			liveSeq = snap.Seq
		}
	}
	for {
		cur := a.wireAudit.Load()
		if cur != nil && ep < cur.epoch {
			return
		}
		seq := liveSeq
		if cur != nil && cur.snapSeq > seq {
			seq = cur.snapSeq
		}
		next := &wireAuditBoard{
			epoch:   ep,
			snapSeq: seq,
			pools:   nil,
		}
		if a.wireAudit.CompareAndSwap(cur, next) {
			return
		}
	}
}

// recordWireApplicabilityAudit publishes audit for (epoch, snapSeq, poolKey) via
// a lock-free CAS loop. Older epochs (pre-invalidation/config-toggle reads) and
// older snapshots (snapSeq < current, checked unconditionally across epochs
// because Snapshot.Seq is globally monotonic) are strictly rejected so stale
// writes can never overwrite newer snapshot counts or resurrect cleared boards,
// while distinct pools on the same snapshot coexist side-by-side.
func (a *app) recordWireApplicabilityAudit(epoch, snapSeq uint64, poolKey string, audit *memsrc.WireApplicabilityAudit) {
	if a == nil || audit == nil {
		return
	}
	if epoch < a.wireAuditEpoch.Load() {
		return
	}
	cp := audit.Clone()
	for {
		cur := a.wireAudit.Load()
		if cur != nil {
			if epoch < cur.epoch || snapSeq < cur.snapSeq {
				return
			}
		}
		var nextPools map[string]wirePoolAuditRecord
		if cur != nil && cur.epoch == epoch && cur.snapSeq == snapSeq && len(cur.pools) > 0 {
			nextPools = make(map[string]wirePoolAuditRecord, len(cur.pools)+1)
			for k, v := range cur.pools {
				nextPools[k] = v
			}
		} else {
			nextPools = make(map[string]wirePoolAuditRecord, 1)
		}
		nextPools[poolKey] = wirePoolAuditRecord{
			Pool:        poolKey,
			SnapshotSeq: snapSeq,
			Audit:       cp,
		}
		next := &wireAuditBoard{
			epoch:   epoch,
			snapSeq: snapSeq,
			pools:   nextPools,
		}
		if a.wireAudit.CompareAndSwap(cur, next) {
			return
		}
	}
}

// latestWireApplicabilityPoolAudits returns the latest snapshot sequence and a
// deterministic, deep-copied slice of all recorded per-pool audits.
func (a *app) latestWireApplicabilityPoolAudits() (uint64, []wirePoolAuditRecord) {
	if a == nil {
		return 0, nil
	}
	b := a.wireAudit.Load()
	if b == nil || len(b.pools) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(b.pools))
	for k := range b.pools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]wirePoolAuditRecord, 0, len(keys))
	for _, k := range keys {
		rec := b.pools[k]
		rec.Audit = rec.Audit.Clone()
		out = append(out, rec)
	}
	return b.snapSeq, out
}

// latestWireApplicabilityAudit returns a deep copy of the latest snapshot's
// first recorded pool audit, or nil when wire applicability is off or no
// snapshot has been evaluated yet.
func (a *app) latestWireApplicabilityAudit() *memsrc.WireApplicabilityAudit {
	_, pools := a.latestWireApplicabilityPoolAudits()
	if len(pools) == 0 {
		return nil
	}
	cp := pools[0].Audit.Clone()
	return &cp
}

// wireApplicabilityEnabled resolves the wire_applicability switch through the
// synchronized config accessor, returning false when nil or unset.
func (a *app) wireApplicabilityEnabled() bool {
	if a == nil || a.c == nil {
		return false
	}
	return a.cfg().WireApplicabilityOn()
}

// wireApplicabilityFlags snapshots the extension switch and the Hub handshake
// capabilities in a single read so one request never observes a torn
// (active=false, reincluded=true) pair during concurrent config hot-reload.
func (a *app) wireApplicabilityFlags() (active, reincluded bool) {
	if a == nil || a.c == nil {
		return false, false
	}
	if !a.cfg().WireApplicabilityOn() {
		return false, false
	}
	caps := a.hubCapabilities()
	if !memsrc.HubSupportsWireApplicability(caps) {
		return false, false
	}
	return true, memsrc.HubSupportsWireReincluded(caps)
}

// wireApplicabilityActive reports whether memory.entries should attach folded
// where/who/when blocks.
func (a *app) wireApplicabilityActive() bool {
	active, _ := a.wireApplicabilityFlags()
	return active
}

// wireHubReincluded reports whether where.reincluded may be emitted for the
// current Hub.
func (a *app) wireHubReincluded() bool {
	_, reincluded := a.wireApplicabilityFlags()
	return reincluded
}

// wireApplicabilityStatusLine formats the latest snapshot-scoped per-pool wire
// applicability counts and omitted entry IDs (never entry text) for
// enkeep_rerun_status. Returns "" when wire_applicability is off so default
// status output stays unchanged.
func (a *app) wireApplicabilityStatusLine() string {
	if a == nil || a.c == nil || !a.cfg().WireApplicabilityOn() {
		return ""
	}
	caps := a.hubCapabilities()
	if !memsrc.HubSupportsWireApplicability(caps) {
		return "Wire applicability: enabled, inactive (hub lacks memory_applicability capability)."
	}
	reincluded := memsrc.HubSupportsWireReincluded(caps)
	snapSeq, pools := a.latestWireApplicabilityPoolAudits()
	if len(pools) == 0 {
		return fmt.Sprintf("Wire applicability: active (reincluded=%t), no snapshot evaluated yet.", reincluded)
	}
	segs := make([]string, 0, len(pools))
	for _, rec := range pools {
		au := rec.Audit
		segs = append(segs, fmt.Sprintf("%s: %s", rec.Pool, au.FormatStatusSummary()))
	}
	return fmt.Sprintf("Wire applicability: active (reincluded=%t), snapshot=%d [%s].",
		reincluded, snapSeq, strings.Join(segs, "; "))
}

// w2SlotEntryEligible mirrors curate.settleV2EntryEligible for the read-only
// W2 projection: deleted entries, W0-retired seeds, entries whose last verdict
// is wrong and non-live rows are excluded so counter-examples cannot reach the
// self card.
func w2SlotEntryEligible(e *entry.Entry) bool {
	if e == nil || e.Deleted {
		return false
	}
	for _, f := range e.Flags {
		if f == w2FlagSettleV2W0Retired {
			return false
		}
	}
	if n := len(e.Verdicts); n > 0 && e.Verdicts[n-1].Mark == curate.ActWrong {
		return false
	}
	return e.Live()
}

// w2IsSelfCoreSlot reports whether a canonical slot key is one of the locked 15
// user "self" core rows. Namespaced keys such as "person:x|career.level" stay
// isolated generic slots even when the bare attribute matches (G12).
func w2IsSelfCoreSlot(slot string) bool {
	canon := settle.CanonicalSlotKey(slot)
	ns, bare := "", canon
	if i := strings.Index(canon, "|"); i >= 0 {
		ns, bare = canon[:i], canon[i+1:]
	}
	if ns != "" && ns != "self" {
		return false
	}
	_, ok := settle.CoreSlot(bare)
	return ok
}

// w2CoreCorrectionSeq counts append-only freeze-breaking correction-log events
// touching the user's self core slots: explicit correct (C1), tombstone and
// untombstone governance events. Ordinary typed chat fluctuations never append
// to corrections.jsonl, so they do not advance this sequence; the companion
// memsrc.CoreCorrectionSignature narrows the content break to C0/C1 currents.
func w2CoreCorrectionSeq(dir string) int {
	evs, _, err := store.LoadCorrections(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, ev := range evs {
		switch ev.Type {
		case settle.CorrectionCorrect, settle.CorrectionTombstone, settle.CorrectionUntombstone:
		default:
			continue
		}
		if w2IsSelfCoreSlot(ev.Slot) {
			n++
		}
	}
	return n
}

// w2SortedEntryIDs returns the state's entry IDs in sorted order for
// deterministic projection.
func w2SortedEntryIDs(st *store.State) []string {
	if st == nil {
		return nil
	}
	ids := make([]string, 0, len(st.Entries))
	for id := range st.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// w2YearPrefix returns the four-digit year prefix of a YYYY/YYYY-MM/YYYY-MM-DD
// date string, or "" when absent/malformed.
func w2YearPrefix(d string) string {
	d = strings.TrimSpace(d)
	if len(d) < 4 {
		return ""
	}
	for _, ch := range d[:4] {
		if ch < '0' || ch > '9' {
			return ""
		}
	}
	return d[:4]
}

// w2SlotInputsFromStateWithSharedClaims runs the pure settler once per locked
// core slot over the eligible slot-resolved entries, reusing
// curate.ResolveEntrySlot (the same single resolver as the daily bridge and the
// correction writer) and curate.EntryToSettleRecord*. Under claims_read=on,
// entries failing exitline.CheckSynthesisSources (expired, NoSend, user-grade
// partial exclusions, or pure-seed limited place scope) are omitted from the
// synthesized self-card regardless of wire applicability, and recorded in audit.
func w2SlotInputsFromStateWithSharedClaims(st *store.State, dir, day string, claimsIn sharedClaimsInput, audit *exitline.SynthesisFilterAudit) []memsrc.SelfCardSlotInput {
	corrections, _, _ := store.LoadCorrections(dir)
	useClaims := claimsIn.Mode == curate.ClaimsReadOn && claimsIn.Source != nil && claimsIn.Source.Active()
	type group struct {
		recs []settle.Record
	}
	groups := map[string]*group{}
	for _, id := range w2SortedEntryIDs(st) {
		e := st.Entries[id]
		if !w2SlotEntryEligible(e) {
			continue
		}
		// rule/trait keep the legacy promotion channel and never project to the
		// self card; the W2 core table is identity/fact slots only.
		if e.Kind == entry.KindRule || e.Kind == entry.KindTrait {
			continue
		}
		res, ok := curate.ResolveEntrySlot(e)
		if !ok || !res.Core {
			continue
		}
		if useClaims {
			if okSynth, _ := exitline.CheckSynthesisSources(claimsIn.Source, claimsIn.Base, day, exitline.SynthesisSourceSpec{
				ItemID:    e.ID,
				SourceIDs: []string{e.ID},
			}, audit); !okSynth {
				continue
			}
		}
		g := groups[res.Slot]
		if g == nil {
			g = &group{}
			groups[res.Slot] = g
		}
		var rec settle.Record
		if useClaims {
			rec, _ = curate.EntryToSettleRecordWithClaimsSource(e, res, day, curate.ClaimsReadOn, claimsIn.Source)
		} else {
			rec = curate.EntryToSettleRecord(e, res)
		}
		g.recs = append(g.recs, rec)
	}
	inputs := make([]memsrc.SelfCardSlotInput, 0, len(settle.CoreSlots))
	for _, spec := range settle.CoreSlots {
		key := "self|" + spec.Slot
		in := memsrc.SelfCardSlotInput{Spec: spec}
		var recs []settle.Record
		if g := groups[key]; g != nil {
			recs = g.recs
		}
		in.Decision = settle.Settle(settle.Input{
			Slot:        key,
			Spec:        spec,
			Records:     recs,
			Corrections: corrections,
			AsOf:        day,
		})
		inputs = append(inputs, in)
	}
	return inputs
}

// w2RuleClusters groups active ledger rules into at most 10 cluster directory
// rows (cluster name + count; never rule body). Global rules group by
// guardrail/permission polarity; project/runtime-scoped rules group by scope.
func w2RuleClusters(led *ledger.State, lang string) []memsrc.AtlasRuleCluster {
	type acc struct {
		name  string
		count int
	}
	groups := map[string]*acc{}
	var order []string
	add := func(key, name string) {
		g := groups[key]
		if g == nil {
			g = &acc{name: name}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
	}
	zh := memsrc.IsZhLang(lang)
	if led != nil {
		ids := make([]string, 0, len(led.Rules))
		for id := range led.Rules {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			r := led.Rules[id]
			if r == nil || r.MergedInto != "" {
				continue
			}
			if r.Status != ledger.StatusActive && r.Status != ledger.StatusHard {
				continue
			}
			scope := strings.TrimSpace(r.Scope)
			if strings.HasPrefix(scope, "project:") {
				label := strings.TrimPrefix(scope, "project:")
				if zh {
					add("scope:"+scope, "项目规矩簇："+label)
				} else {
					add("scope:"+scope, "project rules: "+label)
				}
				continue
			}
			if strings.HasPrefix(scope, "runtime:") {
				label := strings.TrimPrefix(scope, "runtime:")
				if zh {
					add("scope:"+scope, "运行规矩簇："+label)
				} else {
					add("scope:"+scope, "runtime rules: "+label)
				}
				continue
			}
			if r.Kind == ledger.KindGuardrail || r.GuardrailExempt {
				if zh {
					add("guardrail", "防误读边界簇")
				} else {
					add("guardrail", "anti-misread guardrails")
				}
				continue
			}
			switch strings.TrimSpace(r.Polarity) {
			case ledger.PolarityAct:
				if zh {
					add("pol:act", "行动规矩簇")
				} else {
					add("pol:act", "action rules")
				}
			case ledger.PolarityCheck:
				if zh {
					add("pol:check", "核查规矩簇")
				} else {
					add("pol:check", "verification rules")
				}
			case ledger.PolarityCommunicate:
				if zh {
					add("pol:communicate", "沟通规矩簇")
				} else {
					add("pol:communicate", "communication rules")
				}
			case ledger.PolarityRoute:
				if zh {
					add("pol:route", "分派规矩簇")
				} else {
					add("pol:route", "routing rules")
				}
			default:
				if zh {
					add("general", "通用规矩簇")
				} else {
					add("general", "general rules")
				}
			}
		}
	}
	out := make([]memsrc.AtlasRuleCluster, 0, len(order))
	for _, key := range order {
		g := groups[key]
		out = append(out, memsrc.AtlasRuleCluster{Name: g.name, Count: g.count})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > memsrc.AtlasMaxRuleClusters {
		out = out[:memsrc.AtlasMaxRuleClusters]
	}
	return out
}

// buildW2AtlasInput projects the value-free atlas source data from state,
// overview and ledger. Every dynamic field is counts, stable IDs/handles or
// controlled category placeholders; the memsrc builder applies the I-7
// substring defense against the settled core values.
func buildW2AtlasInput(st *store.State, ov *overview.State, led *ledger.State, lang string) memsrc.AtlasInput {
	in := memsrc.AtlasInput{Lang: lang}
	if st == nil {
		in.RuleClusters = w2RuleClusters(led, lang)
		return in
	}

	// 1. Timeline skeleton per year.
	type yearRow struct {
		raw     int
		rec     int
		handles []string
		cats    map[string]bool
	}
	years := map[string]*yearRow{}
	var yearOrder []string
	getYear := func(y string) *yearRow {
		g := years[y]
		if g == nil {
			g = &yearRow{cats: map[string]bool{}}
			years[y] = g
			yearOrder = append(yearOrder, y)
		}
		return g
	}
	for _, id := range w2SortedEntryIDs(st) {
		e := st.Entries[id]
		if e == nil || e.Deleted {
			continue
		}
		touched := map[string]bool{}
		for _, d := range []string{e.First, e.Last} {
			if y := w2YearPrefix(d); y != "" {
				touched[y] = true
			}
		}
		for _, ev := range e.Evidence {
			if y := w2YearPrefix(ev.Day); y != "" {
				touched[y] = true
				getYear(y).raw++
			}
		}
		for y := range touched {
			g := getYear(y)
			g.rec++
			if len(g.handles) < 3 {
				g.handles = append(g.handles, id)
			}
			if e.IsSensitive() {
				for _, name := range e.Cats() {
					if name = strings.TrimSpace(name); name != "" {
						g.cats[name] = true
					}
				}
			}
		}
	}
	sort.Strings(yearOrder)
	for _, y := range yearOrder {
		g := years[y]
		cats := make([]string, 0, len(g.cats))
		for c := range g.cats {
			cats = append(cats, c)
		}
		sort.Strings(cats)
		in.Timeline = append(in.Timeline, memsrc.AtlasTimelineRow{
			Year: y, RawCount: g.raw, RecordCount: g.rec, Handles: g.handles, SensitiveCategories: cats,
		})
	}

	// 2. Head entities and aliases: ranked Focus Roster contacts first, then
	// active person/org graph nodes not already named.
	seenEntity := map[string]bool{}
	for _, ct := range people.Ranked(st.Contacts) {
		if ct == nil || entry.IsGenericPersonName(ct.Name) {
			continue
		}
		name := strings.TrimSpace(ct.Name)
		if name == "" || seenEntity[strings.ToLower(name)] {
			continue
		}
		seenEntity[strings.ToLower(name)] = true
		aliases := make([]string, 0, len(ct.Aliases))
		for _, a := range ct.Aliases {
			if a = strings.TrimSpace(a); a != "" {
				aliases = append(aliases, a)
			}
		}
		in.Entities = append(in.Entities, memsrc.AtlasEntityDir{Name: name, Aliases: aliases, Kind: "contact"})
		if len(in.Entities) >= memsrc.AtlasMaxEntities {
			break
		}
	}
	if st.Graph != nil {
		nodeIDs := make([]string, 0, len(st.Graph.Nodes))
		for id := range st.Graph.Nodes {
			nodeIDs = append(nodeIDs, id)
		}
		sort.Strings(nodeIDs)
		for _, nid := range nodeIDs {
			n := st.Graph.Nodes[nid]
			if n == nil || n.MergedInto != "" || n.Status == "not_entity" {
				continue
			}
			if n.Type != "person" && n.Type != "org" && n.Type != "organization" {
				continue
			}
			name := strings.TrimSpace(n.Name)
			if name == "" || seenEntity[strings.ToLower(name)] {
				continue
			}
			seenEntity[strings.ToLower(name)] = true
			aliases := make([]string, 0, len(n.Aliases))
			for _, a := range n.Aliases {
				if an := strings.TrimSpace(a.Name); an != "" {
					aliases = append(aliases, an)
				}
			}
			kind := n.Type
			if kind == "organization" {
				kind = "org"
			}
			in.Entities = append(in.Entities, memsrc.AtlasEntityDir{Name: name, Aliases: aliases, Kind: kind})
			if len(in.Entities) >= memsrc.AtlasMaxEntities {
				break
			}
		}
	}

	// 3. Projects and status counts from the KB project directory; task node
	// statuses are counted when a node carries an explicit project attribute.
	if st.Exits != nil {
		for _, p := range st.Exits.Projects {
			name := strings.TrimSpace(p.Name)
			if name == "" {
				continue
			}
			row := memsrc.AtlasProjectRow{Name: name}
			if st.Graph != nil {
				for _, n := range st.Graph.Nodes {
					if n == nil || n.Type != "task" || n.MergedInto != "" {
						continue
					}
					// Only tasks explicitly attributed to THIS project count.
					// A task without a project attribute is unattributed and must
					// not be counted into every project (round-1 P0-1); tasks
					// attributed to another project are skipped too.
					proj := strings.TrimSpace(n.Attrs["project"])
					if proj == "" || !strings.EqualFold(proj, name) {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(n.Attrs["status"])) {
					case "done", "archived", "dropped":
						row.Archived++
					default:
						if n.Status == "archived" {
							row.Archived++
						} else {
							row.Active++
						}
					}
				}
			}
			in.Projects = append(in.Projects, row)
			if len(in.Projects) >= memsrc.AtlasMaxProjects {
				break
			}
		}
	}

	// 4. Rule-cluster directory.
	in.RuleClusters = w2RuleClusters(led, lang)
	return in
}

// w2FreezeCacheEntry is the process-local dedup of one frozen W2 surface for a
// freeze key (natural day + core correction sequence + memory-cache generation).
type w2FreezeCacheEntry struct {
	key     string
	surface *memsrc.W2Surface
}

// memCacheGeneration returns the monotonic memory-cache generation under its
// RLock. It is a cheap state-revision signal: invalidateMemoryCaches bumps it
// and clears the W2 freeze cache.
func (a *app) memCacheGeneration() uint64 {
	if a == nil {
		return 0
	}
	a.memCacheMu.RLock()
	defer a.memCacheMu.RUnlock()
	return a.memCache.gen
}

// w2FrozenSurface compiles the W2 surface for the current state and applies the
// WP-2.3 freeze gate. Concurrent memory.entries pages serialize on
// w2FreezeMu and reuse the process-local cache for the same freeze key, so a
// 38-page hub read compiles once instead of 38 times and cannot race the freeze
// sidecars. Only the first call per key compiles and persists; a new day, a
// new core C0/C1 correction event, or a cache invalidation is a cache miss.
func (a *app) w2FrozenSurface(st *store.State, day string, extras []memsrc.Extra) (*memsrc.W2Surface, error) {
	memGen := a.memCacheGeneration()
	claimsIn := a.claimsInputForState(st)
	wireActive, _ := a.wireApplicabilityFlags()
	return a.w2FrozenSurfaceWithClaims(st, day, extras, memGen, claimsIn, wireActive)
}

func (a *app) w2FrozenSurfaceWithClaims(st *store.State, day string, extras []memsrc.Extra, memGen uint64, claimsIn sharedClaimsInput, wireActive bool) (*memsrc.W2Surface, error) {
	dir := strings.TrimSpace(a.c.St.Dir)
	corrSeq := w2CoreCorrectionSeq(dir)
	crMode := claimsIn.Mode
	var corrSize, corrMod int64
	corrVer := ""
	wireTag := ""
	if crMode == curate.ClaimsReadOn {
		corrSize = claimsIn.CorrectionsSize
		corrMod = claimsIn.CorrectionsModNano
		corrVer = claimsIn.CorrectionsVersion
		if wireActive {
			wireTag = "|w1"
		}
	}
	cacheKey := day + "|" + strconv.Itoa(corrSeq) + "|" + strconv.FormatUint(memGen, 10) + "|" + crMode + "|" + strconv.FormatInt(corrSize, 10) + "|" + strconv.FormatInt(corrMod, 10) + "|" + corrVer + wireTag

	a.w2FreezeMu.Lock()
	defer a.w2FreezeMu.Unlock()
	if a.w2FreezeCache != nil && a.w2FreezeCache.key == cacheKey && a.w2FreezeCache.surface != nil {
		return a.w2FreezeCache.surface, nil
	}

	served, err := a.compileAndFreezeW2SurfaceWithClaims(st, day, extras, dir, corrSeq, claimsIn, wireActive)
	if err != nil {
		return nil, err
	}
	// Cache only if no invalidation (e.g. concurrent UpdateConfig) bumped gen
	// while this request was compiling, preventing stale surface cache poisoning.
	if a.memCacheGeneration() == memGen {
		a.w2FreezeCache = &w2FreezeCacheEntry{key: cacheKey, surface: served}
	}
	return served, nil
}

// compileAndFreezeW2SurfaceWithClaims runs the full deterministic projection
// using the request's single pre-captured claimsIn snapshot and applies the
// durable freeze ledger/sidecar decision. The caller holds w2FreezeMu.
func (a *app) compileAndFreezeW2SurfaceWithClaims(st *store.State, day string, extras []memsrc.Extra, dir string, corrSeq int, claimsIn sharedClaimsInput, wireActive bool) (*memsrc.W2Surface, error) {
	lang := a.prefLang()
	slotInputs := w2SlotInputsFromStateWithSharedClaims(st, dir, day, claimsIn, nil)
	var ovSnap *overview.State
	if a.ov != nil {
		ovSnap = a.ov.Snapshot()
	}
	atlasIn := buildW2AtlasInput(st, ovSnap, a.ledgerSnapshot(), lang)
	compileOpts := newResidentCompileOptions(day, memsrc.StandingProfileCore15, claimsIn)
	compileOpts.WireApplicabilityActive = wireActive
	coreCands, _ := memsrc.CompileResidentWithOptions(st, extras, memsrc.Core15TotalBudgetBytes, compileOpts)
	surf := memsrc.CompileW2Surface(memsrc.W2CompileInput{
		AsOfDay:        day,
		Lang:           lang,
		SlotInputs:     slotInputs,
		Atlas:          atlasIn,
		CoreCandidates: coreCands,
	})
	// The same-day freeze break tracks C0/C1-grade core changes plus effective
	// claims_read mode and (when on) the applicability correction log version.
	// Under off and shadow, claims freeze fields normalize to empty so the
	// freeze key stays identical to main (no spurious re-freeze on upgrade).
	coreSig := memsrc.CoreCorrectionSignature(slotInputs)

	ledger, err := memsrc.LoadFreezeLedger(dir)
	if err != nil {
		log.Printf("enkeep-memory: load resident-freeze ledger: %v", err)
		ledger = &memsrc.FreezeLedger{}
	}
	freezeCorrVer := claimsIn.CorrectionsVersion
	if claimsIn.Mode == curate.ClaimsReadOn && wireActive {
		freezeCorrVer += "|w1"
	}
	dec := ledger.EvaluateWithClaims(day, coreSig, corrSeq, claimsIn.Mode, freezeCorrVer)
	if !dec.Publish {
		if frozen, ferr := memsrc.LoadFrozenSurface(dir); ferr == nil && frozen != nil && frozen.Day == day && len(frozen.Entries) > 0 {
			surf.Entries = frozen.Entries
			return surf, nil
		}
		// The ledger says frozen but the surface sidecar is missing/unusable:
		// republish rather than serve an empty block.
		dec = memsrc.FreezeDecision{Publish: true, Reason: memsrc.FreezeReasonInitial}
	}

	nowRFC := time.Now().UTC().Format(time.RFC3339)
	ledger.CommitWithClaims(day, coreSig, surf.SurfaceHash, nowRFC, corrSeq, dec.Reason, claimsIn.Mode, freezeCorrVer)
	if err := memsrc.SaveFreezeLedger(dir, ledger); err != nil {
		log.Printf("enkeep-memory: save resident-freeze ledger: %v", err)
	}
	if err := memsrc.SaveFrozenSurface(dir, &memsrc.FrozenSurface{Day: day, Entries: surf.Entries}); err != nil {
		log.Printf("enkeep-memory: save frozen surface: %v", err)
	}
	return surf, nil
}
