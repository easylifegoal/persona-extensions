package curate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func buildReproActiveDays() []string {
	var days []string
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		days = append(days, start.AddDate(0, 0, i).Format("2006-01-02"))
	}
	return append(days, "2026-12-06")
}

func TestReproM1ColdTierFullSettle(t *testing.T) {
	t.Setenv("ENKEEP_COLD_TIER", "on")
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	activeDays := buildReproActiveDays()

	seedColdStore := func(dir string) (clsID, ephemID, expID, candID string) {
		t.Helper()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		st.Lock()
		st.S.ActiveDays = slices.Clone(activeDays)

		// Cold action members with defaulted global scope.
		m1 := synthTieredAction(entry.Interaction, "handbook", "keep release notes in handbook step 1", "releases", "write notes", "", "chats/cm1", "2026-10-01", entry.Candidate)
		m1.OriginVersion = "daily/21@rules/5"
		m1.Scopes = []entry.Scope{{Kind: entry.ScopeGlobal}}
		m1.ScopeDefaulted = true
		m2 := synthTieredAction(entry.Interaction, "handbook", "keep release notes in handbook step 2", "releases", "write notes", "", "chats/cm2", "2026-10-02", entry.Candidate)
		m2.OriginVersion = "daily/21@rules/5"
		m2.Scopes = []entry.Scope{{Kind: entry.ScopeGlobal}}
		m2.ScopeDefaulted = true

		// Hot stable class anchored to WorkspaceAlpha whose members are cold.
		cls := synthTieredClass(entry.Interaction, "handbook", "keep release notes in WorkspaceAlpha handbook", "releases", "write notes", "", entry.Stable, "2026-12-01", 2)
		cls.Scopes = []entry.Scope{{Kind: entry.ScopeProject, Name: "WorkspaceAlpha"}}
		cls.Members = []string{m1.ID, m2.ID}
		cls.Sessions = 2
		cls.ActiveDays = []string{"2026-10-01", "2026-10-02"}
		cls.First = "2026-10-01"
		cls.Last = "2026-10-02"
		m1.Parent = cls.ID
		m2.Parent = cls.ID

		// Quiet ephemeral entry (no valid-time end).
		ephem := synthTieredAction(entry.Workflow, "task_note", "check staging queue twice daily", "", "", "", "chats/ep1", "2026-10-01", entry.Stable)
		ephem.Clock = entry.ClockEphemeral
		ephem.MemoryClass = entry.ClassEphemeral

		// Guardrail entry whose explicit valid-time end passed on 2026-12-01.
		exp := synthTieredAction(entry.Interaction, "guardrail", "freeze billing scripts during November", "", "", "", "chats/ex1", "2026-11-05", entry.Stable)
		exp.Clock = entry.ClockGuardrail
		exp.GuardrailExempt = true
		exp.Vt = &entry.ValidTime{F: "2026-11-01", T: "2026-12-01", P: entry.VTPrecDay, B: entry.VTBasisStated}

		// Cold quiet candidate (quiet > 100 active days).
		cand := synthTieredAction(entry.Workflow, "misc", "old one-off workflow candidate quiet 100d", "", "", "", "chats/cq1", "2026-06-01", entry.Candidate)
		cand.Flags = []string{flagStandalone}

		for _, e := range []*entry.Entry{m1, m2, cls, ephem, exp, cand} {
			st.S.Entries[e.ID] = e
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
		if err := st.Retier("2026-12-06"); err != nil {
			t.Fatal(err)
		}
		st.Unlock()
		return cls.ID, ephem.ID, exp.ID, cand.ID
	}

	t.Run("on_partial_then_full_must_not_flip", func(t *testing.T) {
		dir := t.TempDir()
		clsID, ephemID, expID, candID := seedColdStore(dir)
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !st.S.HasColdStore() {
			t.Fatal("expected cold store after Retier")
		}
		c := &Curator{St: st, Cfg: Defaults(), Loc: time.UTC, Now: func() time.Time { return fixedNow }, Live: &Live{}}
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn

		runPartial := &store.Run{ID: "partial", Counts: map[string]int{}}
		c.settleSubsetStreaming("2026-12-06", runPartial, map[string]bool{clsID: true, ephemID: true})
		if hasGlobalScope(st.S.Entries[clsID].Scopes) {
			t.Fatalf("partial settle turned cls global: %+v", st.S.Entries[clsID].Scopes)
		}
		if st.S.Entries[ephemID].Status != entry.Stable {
			t.Fatalf("partial settle changed ephem status to %q", st.S.Entries[ephemID].Status)
		}

		// Re-open fresh cold store and run full streaming settle (onlyIDs == nil).
		st2, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		c2 := &Curator{St: st2, Cfg: Defaults(), Loc: time.UTC, Now: func() time.Time { return fixedNow }, Live: &Live{}}
		c2.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		runFull := &store.Run{ID: "full", Counts: map[string]int{}}
		c2.settleSubsetStreaming("2026-12-06", runFull, nil)

		if hasGlobalScope(st2.S.Entries[clsID].Scopes) {
			t.Errorf("full streaming settle under on flipped cls scopes to global: %+v", st2.S.Entries[clsID].Scopes)
		}
		if st2.S.Entries[ephemID].Status != entry.Stable {
			t.Errorf("full streaming settle under on flipped ephem status to %q, want stable", st2.S.Entries[ephemID].Status)
		}
		if st2.S.Entries[expID].Status != entry.Retired {
			t.Errorf("full streaming settle under on kept expired entry at %q, want retired", st2.S.Entries[expID].Status)
		}
		if cand := st2.S.Entries[candID]; cand != nil && cand.Status == entry.Dormant {
			t.Errorf("full streaming settle under on put quiet candidate to dormant")
		}
	})

	t.Run("shadow_full_must_record_nonzero", func(t *testing.T) {
		dir := t.TempDir()
		seedColdStore(dir)
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		c := &Curator{St: st, Cfg: Defaults(), Loc: time.UTC, Now: func() time.Time { return fixedNow }, Live: &Live{}}
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeShadow
		runFull := &store.Run{ID: "full-shadow", Counts: map[string]int{}}
		c.settleSubsetStreaming("2026-12-06", runFull, nil)

		raw, err := os.ReadFile(filepath.Join(dir, ApplicabilityMergeShadowFile))
		if err != nil {
			t.Fatalf("shadow full streaming settle did not write shadow file: %v", err)
		}
		var root struct {
			Curate CurateShadowDiff `json:"curate"`
		}
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatalf("unmarshal shadow file: %v", err)
		}
		if root.Curate.QuietDormancyPreventedTotal == 0 {
			t.Fatalf("expected non-zero quiet dormancy prevented count in shadow full streaming settle, got %+v", root.Curate)
		}
	})
}

func TestReproM2ExplicitGlobalNotForgedFromUnknowns(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	mergeBoth := func(t *testing.T, name string, makeA, makeB func() *entry.Entry) {
		t.Helper()
		for _, dir := range []struct {
			label      string
			into, from *entry.Entry
		}{
			{"A_into_B", makeB(), makeA()},
			{"B_into_A", makeA(), makeB()},
		} {
			c, _ := newCurator(t, nil, "shadow")
			c.Cfg.Language = "en"
			c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
			c.Now = func() time.Time { return fixedNow }
			c.St.S.Entries[dir.into.ID] = dir.into
			c.St.S.Entries[dir.from.ID] = dir.from
			if err := c.Merge(dir.from.ID, dir.into.ID, "repro merge", "run-m2"); err != nil {
				t.Fatalf("%s/%s: Merge: %v", name, dir.label, err)
			}
			got := c.St.S.Entries[dir.into.ID]
			if EntryHasExplicitGlobal(got) {
				t.Errorf("%s/%s: forged EntryHasExplicitGlobal=true from two unknown parties (scopes=%+v defaulted=%v ver=%q)",
					name, dir.label, got.Scopes, got.ScopeDefaulted, got.OriginVersion)
			}
			app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, nil))
			if app.Place.Value == settle.TriUnlimited {
				t.Errorf("%s/%s: applicability Place.Value = %q, must not be unlimited", name, dir.label, app.Place.Value)
			}
		}
	}

	// 1. Host daily/21 defaulted global + incoming daily/20 legacy behavior global (both directions).
	mergeBoth(t, "defaulted21_and_legacy20",
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-def21", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Keep notes updated", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
				First: "2026-12-01", Last: "2026-12-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2a", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep notes updated"}},
			}
		},
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-leg20", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Keep notes updated old", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/20@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
				First: "2026-10-01", Last: "2026-10-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2b", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep notes updated"}},
			}
		},
	)

	// 2. Host history era (daily/21@rules/5+history-h3) + incoming live defaulted global (both directions).
	mergeBoth(t, "history_and_live_defaulted",
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-hist", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Archive notes weekly", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5+history-h3",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
				First: "2024-05-01", Last: "2024-05-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/m2h", Day: "2024-05-01", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user", Quote: "Archive notes weekly"}},
			}
		},
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-live-def", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Archive notes weekly live", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
				First: "2026-12-01", Last: "2026-12-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2l", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Archive notes weekly"}},
			}
		},
	)

	// 3. Hardcoded global World fact and Pinned without explicit-global ground must NOT be explicit global.
	worldFact := &entry.Entry{
		ID: "m2-world", Facet: entry.World, Grain: entry.Action, Type: "fact",
		Text: "Build server runs Ubuntu 24.04", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2w", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Build server runs Ubuntu 24.04"}},
	}
	if EntryHasExplicitGlobal(worldFact) {
		t.Errorf("hardcoded global world fact must not be treated as explicit global")
	}
	pinnedUnknown := &entry.Entry{
		ID: "m2-pinned", Facet: entry.Interaction, Grain: entry.Action,
		Text: "Show summary table", Origin: entry.Behavior, OriginVersion: "daily/20@rules/5",
		Pinned:   true,
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2p", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Show summary table"}},
	}
	if EntryHasExplicitGlobal(pinnedUnknown) {
		t.Errorf("Pinned without explicit-global ground must not be treated as explicit global")
	}
}

func TestReproM3ShadowQuietDormancySnapshotAndCandidate(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeShadow
	c.Now = func() time.Time { return fixedNow }
	c.St.S.ActiveDays = buildReproActiveDays()

	c.St.S.Entries["ephem-35d"] = &entry.Entry{
		ID: "ephem-35d", Facet: entry.Workflow, Grain: entry.Action, Type: "task_note",
		Text: "Check staging queue daily", Status: entry.Stable,
		Origin: entry.Behavior, Clock: entry.ClockEphemeral, MemoryClass: entry.ClassEphemeral,
		First: "2026-10-01", Last: "2026-10-01", Count: 3,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m3-1", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Check staging queue daily"}},
	}
	c.St.S.Entries["cand-100d"] = &entry.Entry{
		ID: "cand-100d", Facet: entry.Workflow, Grain: entry.Action, Type: "habit",
		Text: "Check build cache before clean", Status: entry.Candidate,
		Origin: entry.Behavior, First: "2026-06-01", Last: "2026-06-01", Count: 1,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m3-2", Day: "2026-06-01", Who: entry.WhoSelf, Role: "user", Quote: "Check build cache before clean"}},
	}

	readTotal := func() int {
		raw, err := os.ReadFile(filepath.Join(c.St.Dir, ApplicabilityMergeShadowFile))
		if err != nil {
			t.Fatalf("read shadow file: %v", err)
		}
		var root struct {
			Curate CurateShadowDiff `json:"curate"`
		}
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatalf("unmarshal shadow: %v", err)
		}
		return root.Curate.QuietDormancyPreventedTotal
	}

	c.settleAll("2026-12-06", &store.Run{ID: "r1", Counts: map[string]int{}})
	first := readTotal()
	if first < 2 {
		t.Errorf("first shadow settle missed Candidate quiet dormancy: total=%d, want >= 2", first)
	}

	// Second settle on the same state must not accumulate across runs.
	c.settleAll("2026-12-06", &store.Run{ID: "r2", Counts: map[string]int{}})
	second := readTotal()
	if second != first {
		t.Errorf("second shadow settle accumulated counts across runs: first=%d second=%d", first, second)
	}
}
