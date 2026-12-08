package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/convsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitaudit"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona/sdk/go/wire"
)

func TestWirePlacesSidecarRoundTripCorruptAndExpiry(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	// Missing sidecar loads cleanly as empty without error.
	empty, err := loadWirePlacesSidecarAt(dir, now)
	if err != nil {
		t.Fatalf("missing sidecar err = %v, want nil", err)
	}
	if empty.hasEntries() {
		t.Fatalf("missing sidecar should have no entries: %+v", empty)
	}

	// Valid sidecar round-trips verbatim (preserving case and punctuation).
	orig := &wirePlacesSidecar{
		Version:   wirePlacesCacheVersion,
		UpdatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339),
		Conversations: map[string]memsrc.WireConversationPlace{
			"conv-leader-1": {Space: "", Project: "Orchard-Alpha"},
			"conv-space-1":  {Space: "Botanical", Project: ""},
		},
		Sessions: map[string]memsrc.WireSessionPlace{
			"mac-north/sess-1": {Found: true, Space: "Botanical", Project: "Orchard-Alpha", TodoID: "todo-prune-9"},
		},
	}
	if err := saveWirePlacesSidecar(dir, orig); err != nil {
		t.Fatalf("saveWirePlacesSidecar: %v", err)
	}
	got, err := loadWirePlacesSidecarAt(dir, now)
	if err != nil {
		t.Fatalf("loadWirePlacesSidecarAt valid: %v", err)
	}
	if got.Conversations["conv-leader-1"].Project != "Orchard-Alpha" || got.Conversations["conv-leader-1"].Space != "" {
		t.Fatalf("conv-leader-1 = %+v", got.Conversations["conv-leader-1"])
	}
	if got.Conversations["conv-space-1"].Space != "Botanical" || got.Sessions["mac-north/sess-1"].TodoID != "todo-prune-9" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// Corrupt, truncated, trailing-data, wrong-version, missing updated_at, and
	// expired (>7d) sidecars must be discarded wholesale (never partially loaded).
	badFiles := []struct {
		name    string
		content string
		checkAt time.Time
	}{
		{
			name:    "truncated_json",
			content: `{"version":1,"updated_at":"2026-08-15T10:00:00Z","conversations":{"c1":{"project":"orchard-alpha"`,
			checkAt: now,
		},
		{
			name:    "trailing_garbage",
			content: `{"version":1,"updated_at":"2026-08-15T10:00:00Z","conversations":{"c1":{"project":"orchard-alpha"}}} trailing`,
			checkAt: now,
		},
		{
			name:    "unsupported_version",
			content: `{"version":99,"updated_at":"2026-08-15T10:00:00Z","conversations":{"c1":{"project":"orchard-alpha"}}}`,
			checkAt: now,
		},
		{
			name:    "missing_updated_at",
			content: `{"version":1,"conversations":{"c1":{"project":"orchard-alpha"}}}`,
			checkAt: now,
		},
		{
			name:    "expired_over_max_age",
			content: `{"version":1,"updated_at":"2026-08-01T00:00:00Z","conversations":{"c1":{"project":"orchard-alpha"}}}`,
			checkAt: now,
		},
	}
	for _, tc := range badFiles {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			if err := os.WriteFile(filepath.Join(sub, wirePlacesCacheFile), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			sc, err := loadWirePlacesSidecarAt(sub, tc.checkAt)
			if err == nil {
				t.Fatalf("%s: expected error, got nil (sc=%+v)", tc.name, sc)
			}
			if sc.hasEntries() {
				t.Fatalf("%s: bad sidecar must be discarded wholesale, got %+v", tc.name, sc)
			}
		})
	}
}

// Verifies the default unavailableWireSessionPlacesFetcher read-only extension
// point: before the hub exposes a batch session-places RPC, any entry whose
// user-grade exclusion/reinclusion or unmapped agent-backed project exclusion
// relies on agent session coordinates flows through resolveWireWhereIssue to
// NoSend (counted with entry ID recorded), while pure limited positive places
// degrade to unstated per the single grade-aware disposal function.
func TestDefaultUnavailableSessionPlacesFetcherConservativePath(t *testing.T) {
	t.Setenv(curate.WireApplicabilityEnv, "")
	if _, err := (unavailableWireSessionPlacesFetcher{}).FetchSessionPlaces(context.Background(), []WireSessionPlacesQuery{
		{MachineID: "mac-north", SessionID: "sess-1"},
	}); !errors.Is(err, ErrWireSessionPlacesUnavailable) {
		t.Fatalf("default fetcher err = %v, want ErrWireSessionPlacesUnavailable", err)
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	byID := map[string][]settle.ClaimsCorrection{
		"e-sess-user-excl": {{
			Event: settle.ApplicabilityCorrection{
				ID:         "corr-sess-excl-1",
				At:         "2026-08-12",
				Type:       settle.ApplicabilityNotHere,
				Dimension:  settle.CorrectionDimensionPlace,
				DirectUser: true,
				Place:      &settle.Place{System: settle.SystemPersona, Task: "agents/mac-north/sess-1"},
			},
		}},
		"e-sess-user-reinc": {
			{
				Event: settle.ApplicabilityCorrection{
					ID:         "corr-sess-reinc-parent",
					At:         "2026-08-11",
					Type:       settle.ApplicabilityNotHere,
					Dimension:  settle.CorrectionDimensionPlace,
					DirectUser: true,
					Place:      &settle.Place{System: settle.SystemPersona, Project: "orchard-alpha"},
				},
			},
			{
				Event: settle.ApplicabilityCorrection{
					ID:         "corr-sess-reinc-child",
					At:         "2026-08-12",
					Type:       settle.ApplicabilityHereToo,
					Dimension:  settle.CorrectionDimensionPlace,
					DirectUser: true,
					Place:      &settle.Place{System: settle.SystemPersona, Project: "orchard-alpha", Task: "agents/mac-north/sess-2"},
				},
			},
		},
		"e-sess-proj-excl": {{
			Event: settle.ApplicabilityCorrection{
				ID:         "corr-sess-proj-1",
				At:         "2026-08-12",
				Type:       settle.ApplicabilityNotHere,
				Dimension:  settle.CorrectionDimensionPlace,
				DirectUser: true,
				Place:      &settle.Place{System: settle.SystemPersona, Project: "unlisted-worktree"},
			},
		}},
	}
	a := newApp()
	a.setHubCapabilities([]string{memsrc.HubCapMemoryApplicability, memsrc.HubCapMemoryApplicabilityReincluded})
	a.wireReader = testAppPerEntryWireReader(byID)
	a.wireReaderKey = "test-unavailable-session-places"
	t.Cleanup(a.Close)

	cfg := curate.Defaults()
	cfg.WireApplicability = true
	a.c = &curate.Curator{
		St:   st,
		Cfg:  cfg,
		Loc:  time.UTC,
		Live: &curate.Live{},
		Lang: "zh-Hans",
	}

	st.Lock()
	st.S.Exits = &entry.Exits{Projects: []entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}}}
	st.S.Entries["e-sess-user-excl"] = &entry.Entry{
		ID: "e-sess-user-excl", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Inspect nursery mist nozzle pressure before noon",
		First: "2026-08-01", Last: "2026-08-10",
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "orchard-alpha"}},
		Evidence: []entry.Evidence{{
			Source: entry.SrcAgent, Ref: "agents/mac-north/sess-1", Day: "2026-08-10", Workspace: "orchard-alpha",
		}},
	}
	st.S.Entries["e-sess-user-reinc"] = &entry.Entry{
		ID: "e-sess-user-reinc", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Log soil moisture chart in greenhouse notebook",
		First: "2026-08-01", Last: "2026-08-10",
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "orchard-alpha"}},
		Evidence: []entry.Evidence{{
			Source: entry.SrcAgent, Ref: "agents/mac-north/sess-2", Day: "2026-08-10", Workspace: "orchard-alpha",
		}},
	}
	st.S.Entries["e-sess-proj-excl"] = &entry.Entry{
		ID: "e-sess-proj-excl", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Check cider press seal ring before pressing",
		First: "2026-08-01", Last: "2026-08-10",
		Evidence: []entry.Evidence{{
			Source: entry.SrcAgent, Ref: "agents/mac-north/sess-3", Day: "2026-08-10", Workspace: "unlisted-worktree",
		}},
	}
	st.S.Entries["e-sess-limited-pos"] = &entry.Entry{
		ID: "e-sess-limited-pos", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Wash orchard harvest baskets after picking",
		First: "2026-08-01", Last: "2026-08-10",
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "unlisted-worktree"}},
		Evidence: []entry.Evidence{{
			Source: entry.SrcAgent, Ref: "agents/mac-north/sess-4", Day: "2026-08-10", Workspace: "unlisted-worktree",
		}},
	}
	a.openWirePlaces(st.Dir, st.S)
	a.c.Publish()
	st.Unlock()

	res, counts, err := a.memoryPage(memsrc.Params{
		Contribution:  memorySourceID,
		Limit:         50,
		ResidentBytes: 8192,
		AsOfDay:       "2026-08-15",
	})
	if err != nil {
		t.Fatalf("memoryPage: %v", err)
	}
	if counts.WireAudit == nil {
		t.Fatal("expected WireAudit")
	}

	gotByID := map[string]memsrc.Entry{}
	for _, ent := range res.Entries {
		gotByID[ent.ID] = ent
	}
	for _, omitted := range []string{"e-sess-user-excl", "e-sess-user-reinc", "e-sess-proj-excl"} {
		if _, present := gotByID[omitted]; present {
			t.Errorf("entry %s depending on unavailable session_places must be omitted (NoSend)", omitted)
		}
		if !slices.Contains(counts.WireAudit.NoSendIDs, omitted) {
			t.Errorf("NoSendIDs = %v, want %s recorded", counts.WireAudit.NoSendIDs, omitted)
		}
		if !slices.Contains(counts.WireAudit.AlignedNoSendIDs, omitted) {
			t.Errorf("AlignedNoSendIDs = %v, want %s recorded", counts.WireAudit.AlignedNoSendIDs, omitted)
		}
	}
	if counts.WireAudit.NoSend != 3 || counts.WireAudit.AlignedNoSend != 3 {
		t.Fatalf("NoSend=%d AlignedNoSend=%d, want 3/3 (audit=%+v)", counts.WireAudit.NoSend, counts.WireAudit.AlignedNoSend, counts.WireAudit)
	}
	if counts.WireAudit.NoSendReasons[memsrc.WireNoSendUnalignedUserExclusion] != 2 ||
		counts.WireAudit.NoSendReasons[memsrc.WireNoSendUnalignedUserReincluded] != 1 {
		t.Fatalf("NoSendReasons = %+v, want unaligned_user_exclusion=2 unaligned_user_reincluded=1", counts.WireAudit.NoSendReasons)
	}
	// Pure limited positive entry with no user exclusions degrades to unstated via resolveWireWhereIssue.
	pos, ok := gotByID["e-sess-limited-pos"]
	if !ok {
		t.Fatalf("expected e-sess-limited-pos to emit degraded, got entries=%+v", res.Entries)
	}
	if pos.Where == nil || pos.Where.Mode != settle.WireModeUnstated || len(pos.Where.Places) != 0 {
		t.Fatalf("e-sess-limited-pos where = %+v, want bare unstated", pos.Where)
	}
}

// Verifies kb.changed(projects) triggers singleflight async WirePlaceIndex
// refresh (max concurrency == 1), persists wire-places-cache.json atomically,
// invalidates memory pool caches so memory.entries immediately aligns new Dirs
// and direction-leader coordinates, does not revert on an unrelated Publish()
// carrying stale state.Exits.Projects, and hands back cleanly when a daily
// Publish() updates state.Exits.Projects.
func TestWirePlacesKBChangedSingleflightRefreshAndRaceSafety(t *testing.T) {
	t.Setenv(curate.WireApplicabilityEnv, "")
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	a := newApp()
	a.pubDebounce = -1
	a.setHubCapabilities([]string{memsrc.HubCapMemoryApplicability, memsrc.HubCapMemoryApplicabilityReincluded})
	a.wireReader = testAppPerEntryWireReader(nil)
	a.wireReaderKey = "test-kb-changed-refresh"
	t.Cleanup(a.Close)

	cfg := curate.Defaults()
	cfg.WireApplicability = true
	a.c = &curate.Curator{
		St:   st,
		Cfg:  cfg,
		Loc:  time.UTC,
		Live: &curate.Live{},
		Lang: "zh-Hans",
	}
	a.c.OnPublish = a.onPublish

	var activeFetches atomic.Int32
	var maxConcurrent atomic.Int32
	var kbFetchCount atomic.Int32
	a.wirePlaces.fetchProjects = func(context.Context) ([]entry.KBProject, error) {
		cur := activeFetches.Add(1)
		defer activeFetches.Add(-1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		kbFetchCount.Add(1)
		return []entry.KBProject{
			{ID: "orchard-alpha", Name: "Orchard Alpha", Dirs: []string{"mac-north:/work/orchard-wt"}},
		}, nil
	}
	a.wirePlaces.fetchConvs = func(context.Context) ([]convsrc.ConversationPlace, error) {
		return []convsrc.ConversationPlace{
			{ID: "conv-leader-9", Main: false, Space: "", Project: "orchard-alpha"},
		}, nil
	}

	st.Lock()
	st.S.Exits = &entry.Exits{Projects: []entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}}}
	st.S.Entries["e-dir-01"] = &entry.Entry{
		ID: "e-dir-01", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Check wooden crates in orchard shed before packing",
		First: "2026-08-01", Last: "2026-08-10",
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "orchard-wt"}},
		Evidence: []entry.Evidence{{
			Source: entry.SrcAssistant, Ref: "chats/persona-conv-leader-9", Day: "2026-08-10", Workspace: "orchard-wt",
		}},
	}
	a.openWirePlaces(st.Dir, st.S)
	// Mark startup refresh recent so only kb.changed(projects) triggers the
	// background refresh tested below (zero race with res1).
	a.wirePlaces.mu.Lock()
	a.wirePlaces.lastRefresh = time.Now().UTC()
	a.wirePlaces.mu.Unlock()
	a.c.Publish()
	st.Unlock()
	a.DrainPublish()

	findEntry := func(entries []memsrc.Entry, id string) (memsrc.Entry, bool) {
		for _, ent := range entries {
			if ent.ID == id {
				return ent, true
			}
		}
		return memsrc.Entry{}, false
	}

	// Before kb.changed, orchard-wt is not yet in Dirs or Conversations -> degrades.
	res1, _, err := a.memoryPage(memsrc.Params{
		Contribution:  memorySourceID,
		Limit:         20,
		ResidentBytes: 8192,
		AsOfDay:       "2026-08-15",
	})
	if err != nil {
		t.Fatalf("memoryPage before refresh: %v", err)
	}
	e1, ok := findEntry(res1.Entries, "e-dir-01")
	if !ok || e1.Where == nil || e1.Where.Mode != settle.WireModeUnstated {
		t.Fatalf("before refresh expected e-dir-01 degraded unstated, got ok=%v ent=%+v all=%+v", ok, e1, res1.Entries)
	}

	// Burst kb.changed(projects) concurrently with memory.entries reads (-race).
	payload, _ := json.Marshal(wire.KBChangedEvent{Kind: "projects", ID: "orchard-alpha", What: "dirs"})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = a.event(context.Background(), "kb.changed", payload)
		}()
	}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = a.memoryPage(memsrc.Params{
				Contribution:  memorySourceID,
				Limit:         20,
				ResidentBytes: 8192,
				AsOfDay:       "2026-08-15",
			})
		}()
	}
	wg.Wait()
	a.drainWirePlaces()

	if maxConcurrent.Load() > 1 {
		t.Fatalf("wire places singleflight ran concurrently: maxConcurrent=%d, want 1", maxConcurrent.Load())
	}
	if kbFetchCount.Load() == 0 {
		t.Fatal("expected at least one KB project refresh after kb.changed(projects)")
	}

	// Sidecar was persisted atomically to disk with conv-leader-9.
	sc, err := loadWirePlacesSidecar(dir)
	if err != nil {
		t.Fatalf("loadWirePlacesSidecar after refresh: %v", err)
	}
	if sc.Conversations["conv-leader-9"].Project != "orchard-alpha" || sc.Conversations["conv-leader-9"].Space != "" {
		t.Fatalf("persisted sidecar conv-leader-9 = %+v, want project=orchard-alpha space=\"\"", sc.Conversations["conv-leader-9"])
	}

	// Subsequent memory.entries immediately aligns orchard-wt -> orchard-alpha.
	res2, _, err := a.memoryPage(memsrc.Params{
		Contribution:  memorySourceID,
		Limit:         20,
		ResidentBytes: 8192,
		AsOfDay:       "2026-08-15",
	})
	if err != nil {
		t.Fatalf("memoryPage after refresh: %v", err)
	}
	e2, ok := findEntry(res2.Entries, "e-dir-01")
	if !ok || e2.Where == nil || e2.Where.Mode != settle.WireModeLimited ||
		len(e2.Where.Places) != 1 || e2.Where.Places[0].ID != "orchard-alpha" {
		t.Fatalf("after kb.changed refresh expected e-dir-01 limited [orchard-alpha], got ok=%v ent=%+v", ok, e2)
	}

	// An unrelated Publish() with unchanged st.Exits.Projects must NOT revert liveProjects.
	st.Lock()
	a.c.Publish()
	st.Unlock()
	a.DrainPublish()
	if gotSlug, ok := a.wirePlaceIndexSnapshot().LookupKBProject("orchard-wt"); !ok || gotSlug != "orchard-alpha" {
		t.Fatalf("unrelated Publish reverted kb.changed dirs: got (%q, %v)", gotSlug, ok)
	}

	// A daily Publish() updating st.Exits.Projects replaces liveProjects cleanly.
	st.Lock()
	st.S.Exits = &entry.Exits{Projects: []entry.KBProject{
		{ID: "bakery-north", Name: "Bakery North", Dirs: []string{"mac-north:/work/bakery-wt"}},
	}}
	a.c.Publish()
	st.Unlock()
	a.DrainPublish()
	if gotSlug, ok := a.wirePlaceIndexSnapshot().LookupKBProject("bakery-wt"); !ok || gotSlug != "bakery-north" {
		t.Fatalf("daily Publish did not update WirePlaceIndex: got (%q, %v)", gotSlug, ok)
	}
}

type failingPartialKBSource struct {
	kbsrc.Source
}

func (failingPartialKBSource) List(context.Context, string) ([]wire.KBEntry, error) {
	return []wire.KBEntry{
		{Kind: "projects", ID: "orchard-alpha", Name: "Orchard Alpha"},
		{Kind: "projects", ID: "bakery-north", Name: "Bakery North"},
	}, nil
}

func (failingPartialKBSource) Get(_ context.Context, _, id string) (wire.KBDetail, error) {
	if id == "orchard-alpha" {
		return wire.KBDetail{
			Kind: "projects",
			ID:   "orchard-alpha",
			Meta: json.RawMessage(`{"id":"orchard-alpha","dirs":["mac-north:/work/orchard-wt"]}`),
		}, nil
	}
	return wire.KBDetail{}, errors.New("simulated hub offline mid-list")
}

func TestFetchKBProjectsFromSourceRejectsPartialRead(t *testing.T) {
	ps, err := fetchKBProjectsFromSource(context.Background(), failingPartialKBSource{})
	if err == nil {
		t.Fatalf("expected error on mid-list kb.get failure, got projects=%+v", ps)
	}
}

// Verifies concurrent atomic online sidecar saves and offline read-only
// exit-audit loads never observe a half-written payload, and runExitAudit reads
// a valid sidecar without writing to dir while treating a corrupt/expired
// sidecar as unloaded.
func TestWirePlacesSidecarConcurrentOfflineReadAndExitAudit(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	seed := &wirePlacesSidecar{
		Version:   wirePlacesCacheVersion,
		UpdatedAt: now.Format(time.RFC3339),
		Conversations: map[string]memsrc.WireConversationPlace{
			"conv-leader-1": {Space: "", Project: "orchard-alpha"},
		},
	}
	if err := saveWirePlacesSidecar(dir, seed); err != nil {
		t.Fatalf("initial saveWirePlacesSidecar: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			proj := "orchard-alpha"
			if i%2 == 1 {
				proj = "bakery-north"
			}
			sc := &wirePlacesSidecar{
				Version:   wirePlacesCacheVersion,
				UpdatedAt: now.Format(time.RFC3339),
				Conversations: map[string]memsrc.WireConversationPlace{
					"conv-leader-1": {Space: "", Project: proj},
				},
			}
			if err := saveWirePlacesSidecar(dir, sc); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			sc, err := loadWirePlacesSidecarAt(dir, now)
			if err != nil {
				errCh <- err
				return
			}
			p := sc.Conversations["conv-leader-1"].Project
			if p != "orchard-alpha" && p != "bakery-north" {
				errCh <- errors.New("observed unexpected project " + p)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent atomic save/read failed: %v", err)
	}

	// Offline exit-audit uses a valid sidecar read-only to resolve leader-backed
	// project alignment, and treats an expired sidecar as unloaded without failing.
	auditDir := t.TempDir()
	st, err := store.Open(auditDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.Lock()
	st.S.ActiveDays = []string{"2026-08-15"}
	st.S.Exits = &entry.Exits{Projects: []entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}}}
	st.S.Entries["e-audit-leader"] = &entry.Entry{
		ID: "e-audit-leader", Facet: entry.Workflow, Status: entry.Stable, Count: 1,
		Text:  "Inspect orchard cellar doors before evening",
		First: "2026-08-01", Last: "2026-08-15",
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "leader-local-wt"}},
		Evidence: []entry.Evidence{{
			Source: entry.SrcAssistant, Ref: "chats/persona-conv-leader-1", Day: "2026-08-15", Workspace: "leader-local-wt",
		}},
	}
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatalf("st.Save: %v", err)
	}
	st.Unlock()
	_ = st.Close()

	sidecarPath := filepath.Join(auditDir, wirePlacesCacheFile)
	if err := saveWirePlacesSidecar(auditDir, &wirePlacesSidecar{
		Version:   wirePlacesCacheVersion,
		UpdatedAt: "2026-08-15T08:00:00Z",
		Conversations: map[string]memsrc.WireConversationPlace{
			"conv-leader-1": {Space: "", Project: "orchard-alpha"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(sidecarPath)
	if err != nil {
		t.Fatal(err)
	}

	repValid, err := runExitAudit(exitAuditOpts{
		State:         auditDir,
		Today:         "2026-08-15",
		Lang:          "en",
		ResidentBytes: 8192,
		List:          memsrc.StandingProfileLegacy,
		WireHubCaps:   exitAuditDefaultWireHubCaps,
	})
	if err != nil {
		t.Fatalf("runExitAudit valid sidecar: %v", err)
	}
	if repValid.WireAssumptions == nil || repValid.WireAssumptions.Status != exitaudit.WireStatusEvaluated || repValid.WireAudit == nil {
		t.Fatalf("unexpected wire status: %+v", repValid.WireAssumptions)
	}
	if repValid.WireAudit.AlignedCoarsened != 1 || repValid.WireAudit.AlignedDegraded != 0 {
		t.Fatalf("valid sidecar should align leader-local-wt -> orchard-alpha (coarsened=1), got %+v", repValid.WireAudit)
	}
	afterInfo, err := os.Stat(sidecarPath)
	if err != nil || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("exit-audit must not modify sidecar: before=%v after=%v err=%v", beforeInfo.ModTime(), afterInfo.ModTime(), err)
	}

	// Replace with an expired sidecar (>7d before 2026-08-15): exit-audit discards
	// it as unloaded and falls back to conservative unaligned degradation.
	if err := saveWirePlacesSidecar(auditDir, &wirePlacesSidecar{
		Version:   wirePlacesCacheVersion,
		UpdatedAt: "2026-08-01T00:00:00Z",
		Conversations: map[string]memsrc.WireConversationPlace{
			"conv-leader-1": {Space: "", Project: "orchard-alpha"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	repExpired, err := runExitAudit(exitAuditOpts{
		State:         auditDir,
		Today:         "2026-08-15",
		Lang:          "en",
		ResidentBytes: 8192,
		List:          memsrc.StandingProfileLegacy,
		WireHubCaps:   exitAuditDefaultWireHubCaps,
	})
	if err != nil {
		t.Fatalf("runExitAudit expired sidecar: %v", err)
	}
	if repExpired.WireAudit == nil || repExpired.WireAudit.AlignedDegraded != 1 || repExpired.WireAudit.DegradedReasons[memsrc.WireDegradeUnalignedProject] != 1 {
		t.Fatalf("expired sidecar must be treated as unloaded (unaligned_project=1), got %+v", repExpired.WireAudit)
	}
}
