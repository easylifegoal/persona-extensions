package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/convsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	wirePlacesCacheFile      = "wire-places-cache.json"
	wirePlacesCacheVersion   = 1
	wirePlacesRefreshTTL     = 6 * time.Hour
	wirePlacesSidecarMaxAge  = 7 * 24 * time.Hour
	wirePlacesRefreshTimeout = 30 * time.Second
)

// ErrWireSessionPlacesUnavailable is returned by the default read-only
// WireSessionPlacesFetcher until the hub exposes a batch session-places RPC.
var ErrWireSessionPlacesUnavailable = errors.New("hub session places lookup unavailable")

// WireSessionPlacesQuery identifies one agent session whose authoritative hub
// coordinates are requested for wire node-ID alignment.
type WireSessionPlacesQuery struct {
	MachineID string
	SessionID string
	Cwd       string
}

// WireSessionPlacesFetcher is the read-only extension point for batch-resolving
// agent session coordinates from the hub. Production defaults to
// unavailableWireSessionPlacesFetcher until the hub's batch RPC lands; entries
// requiring session coordinates flow through resolveWireWhereIssue on the
// conservative path rather than reconstructing mappings via secondary routes.
type WireSessionPlacesFetcher interface {
	FetchSessionPlaces(ctx context.Context, queries []WireSessionPlacesQuery) (map[string]memsrc.WireSessionPlace, error)
}

type unavailableWireSessionPlacesFetcher struct{}

func (unavailableWireSessionPlacesFetcher) FetchSessionPlaces(context.Context, []WireSessionPlacesQuery) (map[string]memsrc.WireSessionPlace, error) {
	return nil, ErrWireSessionPlacesUnavailable
}

// wirePlacesSidecar is the lightweight on-disk sidecar keeping resolved hub
// conversation and session coordinates separate from state.json so
// memory.entries reads only immutable snapshots with zero synchronous RPCs.
//
// Concurrency and durability contract:
//   - Writer: exclusively the singleflight background worker via temp-file +
//     Sync + Close + atomic os.Rename (never written by memory.entries,
//     readOnly mode, or offline exit-audit).
//   - Readers: online startup (openWirePlaces) and offline exit-audit
//     (loadWirePlacesSidecarAt) read atomically via os.ReadFile.
//   - Incomplete, corrupt, version-mismatched, or expired sidecars are
//     discarded wholesale (never partially loaded) and treated as unloaded so
//     resolveWireWhereIssue applies the conservative path.
type wirePlacesSidecar struct {
	Version       int                                     `json:"version"`
	UpdatedAt     string                                  `json:"updated_at,omitempty"`
	Conversations map[string]memsrc.WireConversationPlace `json:"conversations,omitempty"`
	Sessions      map[string]memsrc.WireSessionPlace      `json:"sessions,omitempty"`
}

func (sc *wirePlacesSidecar) hasEntries() bool {
	return sc != nil && (len(sc.Conversations) > 0 || len(sc.Sessions) > 0)
}

func (sc *wirePlacesSidecar) isExpired(now time.Time) bool {
	if !sc.hasEntries() || now.IsZero() {
		return false
	}
	if sc.UpdatedAt == "" {
		return true
	}
	ts, err := time.Parse(time.RFC3339, sc.UpdatedAt)
	if err != nil {
		return true
	}
	return now.Sub(ts) > wirePlacesSidecarMaxAge
}

// wirePlacesState holds the app's in-memory sidecar copy and singleflight
// async refresher state. mu is a leaf mutex and must never be held across
// RPCs, disk I/O, store locks, or cache invalidation.
type wirePlacesState struct {
	mu             sync.Mutex
	cache          *wirePlacesSidecar
	liveProjects   []entry.KBProject
	stateProjHash  string
	lastRefresh    time.Time
	dirty          bool
	needKB         bool
	running        bool
	closed         bool
	cancel         context.CancelFunc
	doneCh         chan struct{}
	wg             sync.WaitGroup
	sessionFetcher WireSessionPlacesFetcher
	fetchConvs     func(ctx context.Context) ([]convsrc.ConversationPlace, error)
	fetchProjects  func(ctx context.Context) ([]entry.KBProject, error)
}

func emptyWirePlacesSidecar() *wirePlacesSidecar {
	return &wirePlacesSidecar{Version: wirePlacesCacheVersion}
}

func cloneWirePlacesSidecar(sc *wirePlacesSidecar) *wirePlacesSidecar {
	out := emptyWirePlacesSidecar()
	if sc == nil {
		return out
	}
	out.UpdatedAt = sc.UpdatedAt
	if len(sc.Conversations) > 0 {
		out.Conversations = make(map[string]memsrc.WireConversationPlace, len(sc.Conversations))
		for k, v := range sc.Conversations {
			out.Conversations[k] = v
		}
	}
	if len(sc.Sessions) > 0 {
		out.Sessions = make(map[string]memsrc.WireSessionPlace, len(sc.Sessions))
		for k, v := range sc.Sessions {
			out.Sessions[k] = v
		}
	}
	return out
}

func cloneKBProjects(in []entry.KBProject) []entry.KBProject {
	if len(in) == 0 {
		return nil
	}
	out := make([]entry.KBProject, len(in))
	for i, p := range in {
		p.Aliases = slices.Clone(p.Aliases)
		p.Dirs = slices.Clone(p.Dirs)
		out[i] = p
	}
	return out
}

// loadWirePlacesSidecar reads wire-places-cache.json read-only from dir at the
// current wall-clock time.
func loadWirePlacesSidecar(dir string) (*wirePlacesSidecar, error) {
	return loadWirePlacesSidecarAt(dir, time.Now().UTC())
}

// loadWirePlacesSidecarAt reads wire-places-cache.json read-only from dir and
// validates completeness, version, and freshness against now. A missing file
// returns an empty sidecar and nil error. Any corrupt, truncated, trailing-data,
// version-mismatched, or expired file is discarded wholesale and returned as
// an empty sidecar alongside an error so callers fall back to the unloaded
// conservative path rather than using partial or stale data.
func loadWirePlacesSidecarAt(dir string, now time.Time) (*wirePlacesSidecar, error) {
	if strings.TrimSpace(dir) == "" {
		return emptyWirePlacesSidecar(), nil
	}
	p := filepath.Join(dir, wirePlacesCacheFile)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyWirePlacesSidecar(), nil
		}
		return emptyWirePlacesSidecar(), err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var sc wirePlacesSidecar
	if err := dec.Decode(&sc); err != nil {
		return emptyWirePlacesSidecar(), fmt.Errorf("decode %s: %w", wirePlacesCacheFile, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return emptyWirePlacesSidecar(), fmt.Errorf("decode %s: trailing data", wirePlacesCacheFile)
	}
	if sc.Version != wirePlacesCacheVersion {
		return emptyWirePlacesSidecar(), fmt.Errorf("unsupported %s version %d", wirePlacesCacheFile, sc.Version)
	}
	if sc.hasEntries() {
		if sc.UpdatedAt == "" {
			return emptyWirePlacesSidecar(), fmt.Errorf("%s missing updated_at", wirePlacesCacheFile)
		}
		ts, err := time.Parse(time.RFC3339, sc.UpdatedAt)
		if err != nil {
			return emptyWirePlacesSidecar(), fmt.Errorf("%s invalid updated_at: %w", wirePlacesCacheFile, err)
		}
		if !now.IsZero() && now.Sub(ts) > wirePlacesSidecarMaxAge {
			return emptyWirePlacesSidecar(), fmt.Errorf("%s expired (updated %s)", wirePlacesCacheFile, sc.UpdatedAt)
		}
	}
	clean := emptyWirePlacesSidecar()
	clean.UpdatedAt = sc.UpdatedAt
	if len(sc.Conversations) > 0 {
		clean.Conversations = make(map[string]memsrc.WireConversationPlace, len(sc.Conversations))
		for k, v := range sc.Conversations {
			if k == "" {
				continue
			}
			clean.Conversations[k] = memsrc.WireConversationPlace{
				Space:   v.Space,
				Project: v.Project,
			}
		}
	}
	if len(sc.Sessions) > 0 {
		clean.Sessions = make(map[string]memsrc.WireSessionPlace, len(sc.Sessions))
		for k, v := range sc.Sessions {
			if k == "" {
				continue
			}
			clean.Sessions[k] = memsrc.WireSessionPlace{
				Found:   v.Found,
				Space:   v.Space,
				Project: v.Project,
				TodoID:  v.TodoID,
			}
		}
	}
	return clean, nil
}

// saveWirePlacesSidecar atomically writes wire-places-cache.json in dir via a
// synced temp file and atomic rename so concurrent read-only readers (such as
// offline exit-audit) see either the complete prior file or the complete new
// file, never a half-written payload.
func saveWirePlacesSidecar(dir string, sc *wirePlacesSidecar) error {
	if strings.TrimSpace(dir) == "" || sc == nil {
		return nil
	}
	cp := cloneWirePlacesSidecar(sc)
	cp.Version = wirePlacesCacheVersion
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".wire-places-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, wirePlacesCacheFile)); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func fingerprintKBProjects(projects []entry.KBProject) string {
	if len(projects) == 0 {
		return ""
	}
	cp := cloneKBProjects(projects)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].ID != cp[j].ID {
			return cp[i].ID < cp[j].ID
		}
		return cp[i].Name < cp[j].Name
	})
	h := fnv.New128a()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	for _, p := range cp {
		write("id:" + p.ID)
		write("name:" + p.Name)
		aliases := slices.Clone(p.Aliases)
		sort.Strings(aliases)
		for _, al := range aliases {
			write("al:" + al)
		}
		dirs := slices.Clone(p.Dirs)
		sort.Strings(dirs)
		for _, d := range dirs {
			write("dir:" + d)
		}
	}
	var sum [16]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:])
}

func (a *app) wirePlacesDir() string {
	if a == nil {
		return ""
	}
	if a.c != nil && a.c.St != nil && strings.TrimSpace(a.c.St.Dir) != "" {
		return a.c.St.Dir
	}
	return a.dataDir
}

func (a *app) wireSessionPlacesFetcherLocked() WireSessionPlacesFetcher {
	if a.wirePlaces.sessionFetcher != nil {
		return a.wirePlaces.sessionFetcher
	}
	return unavailableWireSessionPlacesFetcher{}
}

// openWirePlaces loads wire-places-cache.json at startup and publishes the
// initial immutable WirePlaceIndex without issuing any RPCs.
func (a *app) openWirePlaces(dir string, st *store.State) {
	if a == nil {
		return
	}
	sc, err := loadWirePlacesSidecar(dir)
	if err != nil {
		a.logf("enkeep-memory: wire places sidecar ignored (%s): %v", wirePlacesCacheFile, err)
	}
	var stateProjects []entry.KBProject
	if st != nil && st.Exits != nil {
		stateProjects = cloneKBProjects(st.Exits.Projects)
	}
	stateHash := fingerprintKBProjects(stateProjects)
	a.wirePlaces.mu.Lock()
	a.wirePlaces.cache = cloneWirePlacesSidecar(sc)
	a.wirePlaces.stateProjHash = stateHash
	a.wirePlaces.liveProjects = nil
	a.wirePlaces.mu.Unlock()

	idx := memsrc.BuildWirePlaceIndex(stateProjects, nil, sc.Sessions, sc.Conversations)
	a.setWirePlaceIndex(idx)
}

// syncWirePlaceIndexProjectsSync synchronously updates the published immutable
// WirePlaceIndex whenever st.Exits.Projects changes (such as inside onPublish).
// Pure in-memory (leaf mutex only; zero disk I/O, zero RPCs, safe while the
// caller holds c.St.Lock()) so memory.entries never observes a stale
// WirePlaceIndex during the async onPublish debounce window.
func (a *app) syncWirePlaceIndexProjectsSync(st *store.State) bool {
	if a == nil || st == nil {
		return false
	}
	var stateProjects []entry.KBProject
	if st.Exits != nil {
		stateProjects = cloneKBProjects(st.Exits.Projects)
	}
	stateHash := fingerprintKBProjects(stateProjects)
	now := time.Now().UTC()

	a.wirePlaces.mu.Lock()
	if a.wirePlaces.closed {
		a.wirePlaces.mu.Unlock()
		return false
	}
	if a.wirePlaces.cache == nil || a.wirePlaces.cache.isExpired(now) {
		a.wirePlaces.cache = emptyWirePlacesSidecar()
	}
	if stateHash != a.wirePlaces.stateProjHash {
		a.wirePlaces.stateProjHash = stateHash
		a.wirePlaces.liveProjects = nil
	}
	effectiveProjects := stateProjects
	if a.wirePlaces.liveProjects != nil {
		effectiveProjects = cloneKBProjects(a.wirePlaces.liveProjects)
	}
	sc := cloneWirePlacesSidecar(a.wirePlaces.cache)
	a.wirePlaces.mu.Unlock()

	idx := memsrc.BuildWirePlaceIndex(effectiveProjects, nil, sc.Sessions, sc.Conversations)
	if prev := a.wirePlaceIndexSnapshot(); prev == nil || prev.Version != idx.Version {
		a.setWirePlaceIndex(idx)
		return true
	}
	return false
}

// syncWirePlaceIndexForState updates the published immutable WirePlaceIndex
// whenever st.Exits.Projects changes (such as after a daily compile), drops
// any sidecar data that has crossed wirePlacesSidecarMaxAge, and schedules an
// async sidecar refresh if the cached hub coordinates are due for refresh.
func (a *app) syncWirePlaceIndexForState(st *store.State) {
	if a == nil || st == nil || a.isClosed() {
		return
	}
	if a.syncWirePlaceIndexProjectsSync(st) {
		a.invalidateMemoryCaches()
	}
	now := time.Now().UTC()
	active, _ := a.wireApplicabilityFlags()
	a.wirePlaces.mu.Lock()
	shouldRefresh := !a.wirePlaces.closed && active && !a.readOnly &&
		(a.hub != nil || a.wirePlaces.fetchConvs != nil || a.wirePlaces.sessionFetcher != nil) &&
		(a.wirePlaces.lastRefresh.IsZero() || now.Sub(a.wirePlaces.lastRefresh) >= wirePlacesRefreshTTL)
	a.wirePlaces.mu.Unlock()
	if shouldRefresh {
		a.scheduleWirePlacesRefresh("publish", false)
	}
}

// scheduleWirePlacesRefresh coalesces background wire-place refreshes onto one
// singleflight worker so kb.changed bursts and publishes never fan out RPCs or
// block the memory.entries read path.
func (a *app) scheduleWirePlacesRefresh(_ string, refreshKB bool) {
	if a == nil || a.readOnly {
		return
	}
	// Do not issue background hub coordinate RPCs while wire_applicability is
	// inactive (disabled by default or unsupported by the hub).
	if active, _ := a.wireApplicabilityFlags(); !active {
		return
	}
	a.wirePlaces.mu.Lock()
	if a.wirePlaces.closed {
		a.wirePlaces.mu.Unlock()
		return
	}
	hasWork := a.hub != nil || a.wirePlaces.fetchConvs != nil || a.wirePlaces.sessionFetcher != nil ||
		(refreshKB && (a.wirePlaces.fetchProjects != nil || (a.c != nil && a.c.Src != nil)))
	if !hasWork {
		a.wirePlaces.mu.Unlock()
		return
	}
	a.wirePlaces.dirty = true
	if refreshKB {
		a.wirePlaces.needKB = true
	}
	if a.wirePlaces.running {
		a.wirePlaces.mu.Unlock()
		return
	}
	a.wirePlaces.running = true
	a.wirePlaces.wg.Add(1)
	a.wirePlaces.mu.Unlock()

	go a.runWirePlacesRefreshWorker()
}

func (a *app) notifyWirePlacesDoneLocked() {
	if a.wirePlaces.doneCh != nil {
		close(a.wirePlaces.doneCh)
		a.wirePlaces.doneCh = nil
	}
}

func (a *app) runWirePlacesRefreshWorker() {
	defer a.wirePlaces.wg.Done()
	for {
		a.wirePlaces.mu.Lock()
		if a.wirePlaces.closed || !a.wirePlaces.dirty {
			a.wirePlaces.running = false
			a.wirePlaces.cancel = nil
			a.notifyWirePlacesDoneLocked()
			a.wirePlaces.mu.Unlock()
			return
		}
		needKB := a.wirePlaces.needKB
		a.wirePlaces.dirty = false
		a.wirePlaces.needKB = false
		fetchConvs := a.wirePlaces.fetchConvs
		fetchProjects := a.wirePlaces.fetchProjects
		sessionFetcher := a.wireSessionPlacesFetcherLocked()
		ctx, cancel := context.WithTimeout(context.Background(), wirePlacesRefreshTimeout)
		a.wirePlaces.cancel = cancel
		a.wirePlaces.mu.Unlock()

		a.executeWirePlacesRefresh(ctx, needKB, fetchConvs, fetchProjects, sessionFetcher)
		cancel()

		a.wirePlaces.mu.Lock()
		a.wirePlaces.cancel = nil
		a.notifyWirePlacesDoneLocked()
		if a.wirePlaces.closed || !a.wirePlaces.dirty {
			a.wirePlaces.running = false
			a.wirePlaces.mu.Unlock()
			return
		}
		a.wirePlaces.mu.Unlock()
	}
}

func (a *app) executeWirePlacesRefresh(
	ctx context.Context,
	needKB bool,
	fetchConvs func(context.Context) ([]convsrc.ConversationPlace, error),
	fetchProjects func(context.Context) ([]entry.KBProject, error),
	sessionFetcher WireSessionPlacesFetcher,
) {
	if a.isClosed() {
		return
	}

	var refreshedProjects []entry.KBProject
	kbLoaded := false
	if needKB {
		var err error
		if fetchProjects != nil {
			refreshedProjects, err = fetchProjects(ctx)
		} else if a.c != nil && a.c.Src != nil {
			refreshedProjects, err = fetchKBProjectsFromSource(ctx, a.c.Src)
		}
		if err != nil {
			if ctx.Err() == nil {
				a.logf("enkeep-memory: wire places KB project refresh: %v", err)
			}
		} else if fetchProjects != nil || (a.c != nil && a.c.Src != nil) {
			kbLoaded = true
		}
	}

	var convPlaces []convsrc.ConversationPlace
	convsLoaded := false
	if fetchConvs != nil || a.hub != nil {
		var err error
		if fetchConvs != nil {
			convPlaces, err = fetchConvs(ctx)
		} else {
			convPlaces, err = convsrc.Hub{H: a.hub}.ConversationPlaces(ctx, time.Time{})
		}
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, convsrc.ErrNoAccess) {
				a.logf("enkeep-memory: wire places conversation refresh: %v", err)
			}
		} else {
			convsLoaded = true
		}
	}

	var stateProjects []entry.KBProject
	var sessionQueries []WireSessionPlacesQuery
	if a.c != nil && a.c.Live != nil {
		if snap := a.c.Live.Snapshot(); snap != nil && snap.State != nil {
			if snap.State.Exits != nil {
				stateProjects = cloneKBProjects(snap.State.Exits.Projects)
			}
			sessionQueries = collectAgentSessionQueriesFromState(snap.State)
		}
	}

	var sessionPlaces map[string]memsrc.WireSessionPlace
	sessionsLoaded := false
	if sessionFetcher != nil && len(sessionQueries) > 0 {
		got, err := sessionFetcher.FetchSessionPlaces(ctx, sessionQueries)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, ErrWireSessionPlacesUnavailable) {
				a.logf("enkeep-memory: wire places session refresh: %v", err)
			}
		} else {
			sessionPlaces = got
			sessionsLoaded = true
		}
	}

	if a.isClosed() {
		return
	}

	stateHash := fingerprintKBProjects(stateProjects)
	now := time.Now().UTC()

	var sidecarToSave *wirePlacesSidecar
	var effectiveProjects []entry.KBProject
	var sessions map[string]memsrc.WireSessionPlace
	var convs map[string]memsrc.WireConversationPlace

	a.wirePlaces.mu.Lock()
	if a.wirePlaces.closed {
		a.wirePlaces.mu.Unlock()
		return
	}
	if a.wirePlaces.cache == nil || a.wirePlaces.cache.isExpired(now) {
		a.wirePlaces.cache = emptyWirePlacesSidecar()
	}
	a.wirePlaces.lastRefresh = now

	sidecarChanged := false
	if convsLoaded {
		if a.wirePlaces.cache.Conversations == nil && len(convPlaces) > 0 {
			a.wirePlaces.cache.Conversations = make(map[string]memsrc.WireConversationPlace, len(convPlaces))
		}
		for _, cp := range convPlaces {
			if cp.ID == "" {
				continue
			}
			next := memsrc.WireConversationPlace{
				Space:   cp.Space,
				Project: cp.Project,
			}
			if prev, exists := a.wirePlaces.cache.Conversations[cp.ID]; !exists || prev != next {
				a.wirePlaces.cache.Conversations[cp.ID] = next
				sidecarChanged = true
			}
		}
	}
	if sessionsLoaded {
		if a.wirePlaces.cache.Sessions == nil && len(sessionPlaces) > 0 {
			a.wirePlaces.cache.Sessions = make(map[string]memsrc.WireSessionPlace, len(sessionPlaces))
		}
		for k, next := range sessionPlaces {
			if k == "" {
				continue
			}
			if prev, exists := a.wirePlaces.cache.Sessions[k]; !exists || prev != next {
				a.wirePlaces.cache.Sessions[k] = next
				sidecarChanged = true
			}
		}
	}
	if sidecarChanged || ((convsLoaded || sessionsLoaded) && a.wirePlaces.cache.hasEntries()) {
		a.wirePlaces.cache.UpdatedAt = now.Format(time.RFC3339)
		sidecarToSave = cloneWirePlacesSidecar(a.wirePlaces.cache)
	}

	if kbLoaded {
		a.wirePlaces.liveProjects = cloneKBProjects(refreshedProjects)
		a.wirePlaces.stateProjHash = stateHash
	} else if stateHash != a.wirePlaces.stateProjHash {
		a.wirePlaces.stateProjHash = stateHash
		a.wirePlaces.liveProjects = nil
	}

	if a.wirePlaces.liveProjects != nil {
		effectiveProjects = cloneKBProjects(a.wirePlaces.liveProjects)
	} else {
		effectiveProjects = stateProjects
	}
	snapSidecar := cloneWirePlacesSidecar(a.wirePlaces.cache)
	sessions = snapSidecar.Sessions
	convs = snapSidecar.Conversations
	a.wirePlaces.mu.Unlock()

	if sidecarToSave != nil && !a.readOnly {
		if dir := a.wirePlacesDir(); dir != "" {
			if err := saveWirePlacesSidecar(dir, sidecarToSave); err != nil {
				a.logf("enkeep-memory: save %s: %v", wirePlacesCacheFile, err)
			}
		}
	}

	idx := memsrc.BuildWirePlaceIndex(effectiveProjects, nil, sessions, convs)
	if prev := a.wirePlaceIndexSnapshot(); prev == nil || prev.Version != idx.Version {
		a.setWirePlaceIndex(idx)
		a.invalidateMemoryCaches()
	}
}

func collectAgentSessionQueriesFromState(st *store.State) []WireSessionPlacesQuery {
	if st == nil || len(st.Entries) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []WireSessionPlacesQuery
	for _, e := range st.Entries {
		if e == nil || !e.Live() {
			continue
		}
		for _, ev := range e.Evidence {
			if !strings.HasPrefix(ev.Ref, "agents/") {
				continue
			}
			rest := strings.TrimPrefix(ev.Ref, "agents/")
			machine, session, ok := strings.Cut(rest, "/")
			if !ok || machine == "" || session == "" {
				continue
			}
			key := machine + "/" + session
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, WireSessionPlacesQuery{
				MachineID: machine,
				SessionID: session,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MachineID != out[j].MachineID {
			return out[i].MachineID < out[j].MachineID
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

func fetchKBProjectsFromSource(ctx context.Context, src kbsrc.Source) ([]entry.KBProject, error) {
	if src == nil {
		return nil, nil
	}
	es, err := src.List(ctx, "projects")
	if err != nil {
		return nil, err
	}
	out := make([]entry.KBProject, 0, len(es))
	for _, e := range es {
		p := entry.KBProject{ID: e.ID, Name: e.Name}
		d, err := src.Get(ctx, "projects", e.ID)
		if err != nil {
			if errors.Is(err, kbsrc.ErrNotFound) {
				continue
			}
			// Never replace cached KB projects with an incomplete partial read.
			return nil, err
		}
		m := kbsrc.DecodeMeta(d)
		if m.MergedInto != "" {
			continue
		}
		p.Aliases = m.Aliases
		p.Dirs = m.Dirs
		out = append(out, p)
	}
	return out, nil
}

func (a *app) closeWirePlaces() {
	if a == nil {
		return
	}
	a.wirePlaces.mu.Lock()
	a.wirePlaces.closed = true
	a.wirePlaces.dirty = false
	a.wirePlaces.needKB = false
	if a.wirePlaces.cancel != nil {
		a.wirePlaces.cancel()
		a.wirePlaces.cancel = nil
	}
	a.notifyWirePlacesDoneLocked()
	a.wirePlaces.mu.Unlock()
}

func (a *app) waitWirePlaces() {
	if a == nil {
		return
	}
	a.wirePlaces.wg.Wait()
}

// drainWirePlaces waits for any pending or in-flight async wire-place refresh
// to finish. Intended for deterministic tests; never call while holding locks.
func (a *app) drainWirePlaces() {
	if a == nil {
		return
	}
	for {
		a.wirePlaces.mu.Lock()
		if a.wirePlaces.closed || (!a.wirePlaces.running && !a.wirePlaces.dirty) {
			a.wirePlaces.mu.Unlock()
			return
		}
		ch := a.wirePlaces.doneCh
		if ch == nil {
			ch = make(chan struct{})
			a.wirePlaces.doneCh = ch
		}
		a.wirePlaces.mu.Unlock()
		<-ch
	}
}
