package curate

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestSameTextGroupIDAndSiblingEntryID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ent-abc", "ent-abc"},
		{"ent-abc-ap1", "ent-abc"},
		{"ent-abc-ap12", "ent-abc"},
		{"ent-abc-ap0", "ent-abc-ap0"},
		{"ent-abc-ap01", "ent-abc-ap01"},
		{"ent-abc-ap", "ent-abc-ap"},
		{"ent-abc-ap1x", "ent-abc-ap1x"},
		{"-ap1", "-ap1"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := SameTextGroupID(tc.in); got != tc.want {
			t.Errorf("SameTextGroupID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := SiblingEntryID("ent-abc", 0); got != "ent-abc" {
		t.Fatalf("SiblingEntryID(0) = %q, want ent-abc", got)
	}
	if got := SiblingEntryID("ent-abc", 1); got != "ent-abc-ap1" {
		t.Fatalf("SiblingEntryID(1) = %q, want ent-abc-ap1", got)
	}
	if got := SiblingEntryID("ent-abc-ap2", 3); got != "ent-abc-ap3" {
		t.Fatalf("SiblingEntryID(from sibling) = %q, want ent-abc-ap3", got)
	}
	if got := SameTextGroupID(SiblingEntryID("ent-abc", 4)); got != "ent-abc" {
		t.Fatalf("round-trip SameTextGroupID(SiblingEntryID) = %q, want ent-abc", got)
	}
}

func TestOriginVersionDailyAtLeastTable(t *testing.T) {
	cases := []struct {
		ver         string
		wantAtLeast bool
		wantHistory bool
	}{
		{"daily/9@rules/5", false, false},
		{"daily/20@rules/5", false, false},
		{"daily/21", true, false},
		{"daily/21@rules/5", true, false},
		{"daily/021", true, false},
		{"daily/21x", false, false},
		{"", false, false},
		{"migrated@daily/22", false, false},
		{"daily/21@rules/5+history-h3", true, true},
	}
	for _, tc := range cases {
		if got := originVersionDailyAtLeast(tc.ver, 21); got != tc.wantAtLeast {
			t.Errorf("originVersionDailyAtLeast(%q, 21) = %v, want %v", tc.ver, got, tc.wantAtLeast)
		}
		if got := originVersionIsHistoryChannel(tc.ver); got != tc.wantHistory {
			t.Errorf("originVersionIsHistoryChannel(%q) = %v, want %v", tc.ver, got, tc.wantHistory)
		}
	}
}

func TestExplicitGlobalBirthFlagsAndM2Counterexamples(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// 1. Birth flag cap (max 3 sorted by day, ref) and exclusions.
	statedBirth := &entry.Entry{
		ID: "bf-1", Facet: entry.Interaction, Grain: entry.Action,
		Text: "Verify state everywhere", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
		Evidence: []entry.Evidence{
			{Source: entry.SrcAssistant, Ref: "chats/r4", Day: "2026-12-04", Who: entry.WhoSelf, Role: "user"},
			{Source: entry.SrcAssistant, Ref: "chats/r2", Day: "2026-12-02", Who: entry.WhoSelf, Role: "user"},
			{Source: entry.SrcAssistant, Ref: "chats/r1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"},
			{Source: entry.SrcAssistant, Ref: "chats/r3", Day: "2026-12-03", Who: entry.WhoSelf, Role: "user"},
		},
	}
	wantFlags := []string{
		FlagAppliesStatedGlobalPref + "chats/r2@2026-12-02",
		FlagAppliesStatedGlobalPref + "chats/r3@2026-12-03",
		FlagAppliesStatedGlobalPref + "chats/r4@2026-12-04",
	}
	if got := birthAppliesFlags(statedBirth); !slices.Equal(got, wantFlags) {
		t.Fatalf("birthAppliesFlags latest-3 cap/sort = %v, want %v", got, wantFlags)
	}
	if EntryHasExplicitGlobal(statedBirth) {
		t.Fatal("unflagged daily/21 behavior entry must return EntryHasExplicitGlobal=false")
	}

	for _, tc := range []struct {
		name string
		e    *entry.Entry
	}{
		{
			"world_fact",
			&entry.Entry{
				Facet: entry.World, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
				Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/w", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
			},
		},
		{
			"pinned_legacy20",
			&entry.Entry{
				Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/20@rules/5",
				Pinned:   true,
				Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/p", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user"}},
			},
		},
		{
			"pinned_defaulted_daily21",
			&entry.Entry{
				Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
				Pinned:         true,
				Scopes:         []entry.Scope{{Kind: entry.ScopeGlobal}},
				ScopeDefaulted: true,
				Evidence:       []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/p2", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
			},
		},
		{
			"coexisting_concrete_and_global",
			&entry.Entry{
				Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
				Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}, {Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/c", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
			},
		},
		{
			"history_channel_daily21",
			&entry.Entry{
				Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5+history-h3",
				Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
				Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/h", Day: "2024-05-01", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user"}},
			},
		},
	} {
		if got := birthAppliesFlags(tc.e); len(got) != 0 {
			t.Errorf("%s: birthAppliesFlags = %v, want empty", tc.name, got)
		}
		if EntryHasExplicitGlobal(tc.e) {
			t.Errorf("%s: EntryHasExplicitGlobal = true, want false", tc.name)
		}
	}
	pinnedUnflagged := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Pinned:   true,
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/p3", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
	}
	if EntryHasExplicitGlobal(pinnedUnflagged) {
		t.Fatal("unflagged pinned daily/21 behavior entry must return EntryHasExplicitGlobal=false")
	}

	// 2. M2 merge counterexamples: neither direction forges explicit global or unlimited.
	mergeBoth := func(name string, makeA, makeB func() *entry.Entry) {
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
			if err := c.Merge(dir.from.ID, dir.into.ID, "m2 check", "run-m2"); err != nil {
				t.Fatalf("%s/%s: Merge: %v", name, dir.label, err)
			}
			got := c.St.S.Entries[dir.into.ID]
			if EntryHasExplicitGlobal(got) {
				t.Errorf("%s/%s: EntryHasExplicitGlobal=true for merged unknowns", name, dir.label)
			}
			app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, nil))
			if app.Place.Value == settle.TriUnlimited {
				t.Errorf("%s/%s: Place.Value = unlimited, must stay non-unlimited", name, dir.label)
			}
		}
	}
	mergeBoth("defaulted21_and_legacy20",
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-def21", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Keep notes updated", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
				First: "2026-12-01", Last: "2026-12-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2a", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
			}
		},
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-leg20", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Keep notes updated old", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/20@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
				First: "2026-10-01", Last: "2026-10-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2b", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user"}},
			}
		},
	)
	mergeBoth("history_and_live_defaulted",
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-hist", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Archive notes weekly", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5+history-h3",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
				First: "2024-05-01", Last: "2024-05-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/m2h", Day: "2024-05-01", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user"}},
			}
		},
		func() *entry.Entry {
			return &entry.Entry{
				ID: "m2-live-def", Facet: entry.Interaction, Grain: entry.Action,
				Text: "Archive notes weekly live", Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: "daily/21@rules/5",
				Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
				First: "2026-12-01", Last: "2026-12-01", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m2l", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
			}
		},
	)

	// 3. Member-derived explicit global: Class inherits ground from live member.
	st := &store.State{Entries: map[string]*entry.Entry{
		"act-eg": {
			ID: "act-eg", Facet: entry.Interaction, Grain: entry.Action,
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Flags:  []string{FlagAppliesStatedGlobalPref + "chats/g1@2026-12-01"},
		},
		"cls-eg": {
			ID: "cls-eg", Facet: entry.Interaction, Grain: entry.Class,
			Origin: entry.Behavior, OriginVersion: ConsolidatePrompt,
			Scopes:  []entry.Scope{{Kind: entry.ScopeGlobal}},
			Members: []string{"act-eg"},
		},
	}}
	if !EntryHasExplicitGlobalInState(st, st.Entries["cls-eg"]) {
		t.Fatal("EntryHasExplicitGlobalInState must derive ground from live member")
	}
	if EntryLegacyDefaultGlobalInState(st, st.Entries["cls-eg"]) {
		t.Fatal("EntryLegacyDefaultGlobalInState must be false when member carries explicit global")
	}
}

func TestDecideApplicabilityMergeTableAndReasons(t *testing.T) {
	mkUnlimitedStated := func(id, ref, day string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Flags:  []string{FlagAppliesStatedGlobalPref + ref + "@" + day},
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: ref, Day: day,
				Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
				Authority: entry.AuthDirectSelfStatement,
			}},
		}
	}
	mkUnlimitedAboutMe := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.SelfReport,
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Flags:  []string{FlagAppliesBornAboutMe},
			Evidence: []entry.Evidence{{
				Source: entry.SrcAbout, Ref: "about/self", Day: "2026-11-01",
				Who: entry.WhoSelf, Role: "user",
			}},
		}
	}
	mkLimitedProject := func(id, ws, ref, day string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: ws}},
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: ref, Day: day, Workspace: ws,
				Who: entry.WhoSelf, Role: "user",
			}},
		}
	}
	mkLimitedSeed := func(id, seedSource, ws, day string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Seed, TrustLevel: entry.SeedTrustUserConfirmed,
			Seed:   &entry.SeedInfo{Source: seedSource, ID: id, Kind: "rule", Confirmed: day},
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: ws}},
			Evidence: []entry.Evidence{{
				Source: "seed", Ref: "seed/" + seedSource + "/" + id, Day: day, Workspace: ws,
				Who: entry.WhoSelf, Role: "user", Authority: entry.AuthUserConfirmedSeed,
			}},
		}
	}
	mkUnstatedPlace := func(id, ws, ref, day string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: ref, Day: day, Workspace: ws,
				Who: entry.WhoSelf, Role: "user",
			}},
		}
	}
	mkUnstatedMain := func(id, ref, day string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: ref, Day: day,
				Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
			}},
		}
	}
	mkUnstatedNone := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/20@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Evidence: []entry.Evidence{{
				Source: entry.SrcChat, Day: "2026-10-01",
				Who: entry.WhoSelf, Role: "user",
			}},
		}
	}

	assertSymmetric := func(t *testing.T, name string, a, b *entry.Entry, opts ApplicabilityMergeOptions, wantMerge bool, wantCell MergeTableCell, wantReason MergeKeepSeparateReason, checkMerged func(t *testing.T, dec ApplicabilityMergeDecision)) {
		t.Helper()
		dAB := DecideApplicabilityMerge(a, b, opts)
		dBA := DecideApplicabilityMerge(b, a, opts)

		for _, pair := range []struct {
			dir string
			d   ApplicabilityMergeDecision
		}{
			{"A+B", dAB},
			{"B+A", dBA},
		} {
			if pair.d.Merge != wantMerge || pair.d.Cell != wantCell || pair.d.Reason != wantReason {
				t.Fatalf("%s (%s): got (merge=%v cell=%q reason=%q classes=%s,%s), want (merge=%v cell=%q reason=%q)",
					name, pair.dir, pair.d.Merge, pair.d.Cell, pair.d.Reason, pair.d.ClassA, pair.d.ClassB,
					wantMerge, wantCell, wantReason)
			}
			if checkMerged != nil {
				checkMerged(t, pair.d)
			}
		}
		if !slices.Equal(dAB.MergedScopes, dBA.MergedScopes) ||
			dAB.MergedScopeDefaulted != dBA.MergedScopeDefaulted ||
			!slices.Equal(dAB.MergedFlags, dBA.MergedFlags) ||
			dAB.MergedReach != dBA.MergedReach ||
			dAB.MergedHorizon != dBA.MergedHorizon ||
			!vtEqual(dAB.MergedVt, dBA.MergedVt) {
			t.Fatalf("%s: order-dependent result!\nA+B: scopes=%+v def=%v flags=%v reach=%q hor=%q vt=%+v\nB+A: scopes=%+v def=%v flags=%v reach=%q hor=%q vt=%+v",
				name, dAB.MergedScopes, dAB.MergedScopeDefaulted, dAB.MergedFlags, dAB.MergedReach, dAB.MergedHorizon, dAB.MergedVt,
				dBA.MergedScopes, dBA.MergedScopeDefaulted, dBA.MergedFlags, dBA.MergedReach, dBA.MergedHorizon, dBA.MergedVt)
		}
	}

	// --- All 11 table rows (Rows 2, 5, 6, 7 keep separate; Rows 1, 3, 4, 8-11 merge) ---
	t.Run("row1_unlimited_unlimited", func(t *testing.T) {
		a := mkUnlimitedStated("u1", "chats/u1", "2026-12-01")
		b := mkUnlimitedAboutMe("u2")
		assertSymmetric(t, "row1", a, b, ApplicabilityMergeOptions{}, true, MergeCellRow1UnlimitedUnlimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if !hasGlobalScope(d.MergedScopes) || len(d.MergedScopes) != 1 || d.MergedScopeDefaulted {
				t.Fatalf("row1 scopes=%+v def=%v", d.MergedScopes, d.MergedScopeDefaulted)
			}
			if !slices.Contains(d.MergedFlags, FlagAppliesBornAboutMe) || !slices.Contains(d.MergedFlags, FlagAppliesStatedGlobalPref+"chats/u1@2026-12-01") {
				t.Fatalf("row1 flags=%v", d.MergedFlags)
			}
		})
	})

	t.Run("row2_unlimited_limited_kept_separate", func(t *testing.T) {
		a := mkUnlimitedStated("u1", "chats/u1", "2026-12-01")
		b := mkLimitedProject("l1", "ProjectAlpha", "chats/l1", "2026-11-01")
		assertSymmetric(t, "row2_stated_and_limited", a, b, ApplicabilityMergeOptions{}, false, MergeCellRow2UnlimitedLimited, KeepSeparateUnlimitedLimited, nil)

		// Person fact (unlimited) + non-person-fact workspace-limited entry -> row 2 kept separate.
		pf := &entry.Entry{
			ID: "pf-only", Facet: entry.Persona, Grain: entry.Action, Type: "role",
			Text: "Leads platform architecture", Origin: entry.Behavior, MemoryClass: entry.ClassCoreProfile,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/pf", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Leads platform architecture"}},
		}
		wsLimited := &entry.Entry{
			ID: "ws-only", Facet: entry.Persona, Grain: entry.Action, Type: "note",
			Text: "Leads platform architecture", Origin: entry.Behavior,
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "WorkspaceAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/ws", Day: "2026-12-02", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Leads platform architecture"}},
		}
		assertSymmetric(t, "row2_person_fact_and_limited", pf, wsLimited, ApplicabilityMergeOptions{}, false, MergeCellRow2UnlimitedLimited, KeepSeparateUnlimitedLimited, nil)
	})

	t.Run("person_fact_with_workspace_stays_unlimited", func(t *testing.T) {
		// Two person facts where one carries an imported workspace scope -> row 1 merges & stays TriUnlimited.
		pfA := &entry.Entry{
			ID: "pf-a", Facet: entry.Persona, Grain: entry.Action, Type: "role",
			Text: "Leads platform architecture", Origin: entry.Behavior, MemoryClass: entry.ClassCoreProfile,
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "WorkspaceAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/pfa", Day: "2026-12-01", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Leads platform architecture"}},
		}
		pfB := &entry.Entry{
			ID: "pf-b", Facet: entry.Persona, Grain: entry.Action, Type: "role",
			Text: "Leads platform architecture", Origin: entry.Behavior, MemoryClass: entry.ClassCoreProfile,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/pfb", Day: "2026-12-02", Who: entry.WhoSelf, Role: "user", Quote: "Leads platform architecture"}},
		}
		assertSymmetric(t, "person_fact_workspace_row1", pfA, pfB, ApplicabilityMergeOptions{}, true, MergeCellRow1UnlimitedUnlimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(d.Candidate, EntryLegacyDefaultGlobal(d.Candidate), nil, []string{"WorkspaceAlpha"}))
			if app.Place.Value != settle.TriUnlimited {
				t.Fatalf("person fact merged with workspace got Place.Value = %q, want unlimited", app.Place.Value)
			}
		})
	})

	t.Run("row3_unlimited_unstated_subcases", func(t *testing.T) {
		u := mkUnlimitedStated("u1", "chats/u1", "2026-12-01")
		for _, tc := range []struct {
			name string
			rhs  *entry.Entry
		}{
			{"place", mkUnstatedPlace("up1", "WorkspaceBeta", "chats/up1", "2026-12-02")},
			{"main", mkUnstatedMain("um1", "chats/um1", "2026-12-02")},
			{"none", mkUnstatedNone("un1")},
		} {
			assertSymmetric(t, "row3_"+tc.name, u, tc.rhs, ApplicabilityMergeOptions{}, true, MergeCellRow3UnlimitedUnstated, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
				if !hasGlobalScope(d.MergedScopes) || d.MergedScopeDefaulted {
					t.Fatalf("row3_%s scopes=%+v def=%v", tc.name, d.MergedScopes, d.MergedScopeDefaulted)
				}
				if !slices.Contains(d.MergedFlags, FlagAppliesMergedUnstated) {
					t.Fatalf("row3_%s missing merged-unstated flag: %v", tc.name, d.MergedFlags)
				}
			})
		}
	})

	t.Run("row4_limited_limited_same_system", func(t *testing.T) {
		a := mkLimitedProject("l1", "ProjectAlpha", "chats/l1", "2026-11-01")
		b := mkLimitedProject("l2", "ProjectBeta", "chats/l2", "2026-11-02")
		assertSymmetric(t, "row4", a, b, ApplicabilityMergeOptions{}, true, MergeCellRow4LimitedLimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if len(d.MergedScopes) != 2 || d.MergedScopes[0].Name != "ProjectAlpha" || d.MergedScopes[1].Name != "ProjectBeta" {
				t.Fatalf("row4 scopes=%+v", d.MergedScopes)
			}
		})
	})

	t.Run("row5_limited_unstated_place", func(t *testing.T) {
		a := mkLimitedProject("l1", "ProjectAlpha", "chats/l1", "2026-11-01")
		b := mkUnstatedPlace("up1", "ProjectBeta", "chats/up1", "2026-12-01")
		assertSymmetric(t, "row5", a, b, ApplicabilityMergeOptions{}, false, MergeCellRow5LimitedUnstatedPlace, KeepSeparateLimitedUnstated, nil)
	})

	t.Run("row6_limited_unstated_main", func(t *testing.T) {
		a := mkLimitedProject("l1", "ProjectAlpha", "chats/l1", "2026-11-01")
		b := mkUnstatedMain("um1", "chats/um1", "2026-12-01")
		assertSymmetric(t, "row6", a, b, ApplicabilityMergeOptions{}, false, MergeCellRow6LimitedUnstatedMain, KeepSeparateLimitedUnstated, nil)
	})

	t.Run("row7_limited_unstated_none", func(t *testing.T) {
		a := mkLimitedProject("l1", "ProjectAlpha", "chats/l1", "2026-11-01")
		b := mkUnstatedNone("un1")
		assertSymmetric(t, "row7", a, b, ApplicabilityMergeOptions{}, false, MergeCellRow7LimitedUnstatedNone, KeepSeparateLimitedUnstated, nil)
	})

	t.Run("row8_unstated_place_pair", func(t *testing.T) {
		a := mkUnstatedPlace("up1", "ProjectAlpha", "chats/up1", "2026-12-01")
		b := mkUnstatedPlace("up2", "ProjectBeta", "chats/up2", "2026-12-02")
		assertSymmetric(t, "row8", a, b, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if hasExplicitGlobalFlag(d.MergedFlags) || !slices.Contains(d.MergedFlags, FlagAppliesMergedUnstated) {
				t.Fatalf("row8 flags=%v", d.MergedFlags)
			}
			if !d.MergedScopeDefaulted {
				t.Fatalf("row8 defaulted global should stay ScopeDefaulted=true")
			}
		})
	})

	t.Run("row9_unstated_place_main", func(t *testing.T) {
		a := mkUnstatedPlace("up1", "ProjectAlpha", "chats/up1", "2026-12-01")
		b := mkUnstatedMain("um1", "chats/um1", "2026-12-02")
		assertSymmetric(t, "row9", a, b, ApplicabilityMergeOptions{}, true, MergeCellRow9UnstatedPlaceMain, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if hasExplicitGlobalFlag(d.MergedFlags) || !slices.Contains(d.MergedFlags, FlagAppliesMergedUnstated) {
				t.Fatalf("row9 flags=%v", d.MergedFlags)
			}
		})
	})

	t.Run("row10_unstated_with_none_subcases", func(t *testing.T) {
		un := mkUnstatedNone("un1")
		for _, tc := range []struct {
			name string
			lhs  *entry.Entry
		}{
			{"place_and_none", mkUnstatedPlace("up1", "ProjectAlpha", "chats/up1", "2026-12-01")},
			{"main_and_none", mkUnstatedMain("um1", "chats/um1", "2026-12-01")},
			{"none_and_none", mkUnstatedNone("un2")},
		} {
			assertSymmetric(t, "row10_"+tc.name, tc.lhs, un, ApplicabilityMergeOptions{}, true, MergeCellRow10UnstatedWithNone, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
				if hasExplicitGlobalFlag(d.MergedFlags) || !slices.Contains(d.MergedFlags, FlagAppliesMergedUnstated) {
					t.Fatalf("row10_%s flags=%v", tc.name, d.MergedFlags)
				}
			})
		}
	})

	t.Run("row11_unstated_main_pair", func(t *testing.T) {
		a := mkUnstatedMain("um1", "chats/um1", "2026-12-01")
		b := mkUnstatedMain("um2", "chats/um2", "2026-12-02")
		assertSymmetric(t, "row11", a, b, ApplicabilityMergeOptions{}, true, MergeCellRow11UnstatedMainPair, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if hasExplicitGlobalFlag(d.MergedFlags) || !slices.Contains(d.MergedFlags, FlagAppliesMergedUnstated) {
				t.Fatalf("row11 flags=%v", d.MergedFlags)
			}
		})
	})

	// --- Reach & Horizon rules (binding same/diff, non-binding diff merges in fixed order) ---
	t.Run("reach_and_horizon_rules", func(t *testing.T) {
		// Binding same: project + project -> merges.
		aPP := mkUnstatedPlace("r-pp1", "ProjectAlpha", "chats/rpp1", "2026-12-01")
		aPP.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}
		bPP := mkUnstatedPlace("r-pp2", "ProjectBeta", "chats/rpp2", "2026-12-02")
		bPP.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonWeeks}
		assertSymmetric(t, "binding_reach_same_and_shorter_horizon", aPP, bPP, ApplicabilityMergeOptions{}, true, MergeCellRow4LimitedLimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if d.MergedReach != entry.ReachProject || d.MergedHorizon != entry.HorizonWeeks {
				t.Fatalf("got reach=%q horizon=%q, want project / weeks", d.MergedReach, d.MergedHorizon)
			}
		})

		// Binding different: project vs one_off -> keep separate.
		aPO := mkLimitedProject("r-po1", "ProjectAlpha", "chats/rpo1", "2026-12-01")
		aPO.Leverage = &entry.Leverage{Reach: entry.ReachProject}
		bPO := mkLimitedProject("r-po2", "ProjectBeta", "chats/rpo2", "2026-12-02")
		bPO.Leverage = &entry.Leverage{Reach: entry.ReachOneOff}
		assertSymmetric(t, "binding_reach_project_vs_one_off", aPO, bPO, ApplicabilityMergeOptions{}, false, MergeCellRow4LimitedLimited, KeepSeparateReachMismatch, nil)

		// Binding vs non-binding: project vs "" -> keep separate.
		aPE := mkLimitedProject("r-pe1", "ProjectAlpha", "chats/rpe1", "2026-12-01")
		aPE.Leverage = &entry.Leverage{Reach: entry.ReachProject}
		bPE := mkLimitedProject("r-pe2", "ProjectBeta", "chats/rpe2", "2026-12-02")
		assertSymmetric(t, "binding_reach_project_vs_empty", aPE, bPE, ApplicabilityMergeOptions{}, false, MergeCellRow4LimitedLimited, KeepSeparateReachMismatch, nil)

		// Non-binding different: task_kind vs every_turn -> merges to task_kind.
		aTE := mkUnstatedPlace("r-te1", "ProjectAlpha", "chats/rte1", "2026-12-01")
		aTE.Leverage = &entry.Leverage{Reach: entry.ReachTaskKind, Horizon: entry.HorizonMonths}
		bTE := mkUnstatedPlace("r-te2", "ProjectBeta", "chats/rte2", "2026-12-02")
		bTE.Leverage = &entry.Leverage{Reach: entry.ReachEveryTurn, Horizon: entry.HorizonDays}
		assertSymmetric(t, "nonbinding_task_kind_vs_every_turn", aTE, bTE, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if d.MergedReach != entry.ReachTaskKind || d.MergedHorizon != entry.HorizonDays {
				t.Fatalf("got reach=%q horizon=%q, want task_kind / days", d.MergedReach, d.MergedHorizon)
			}
		})

		// Non-binding different: cross_project vs every_turn -> merges to cross_project.
		aCE := mkUnstatedPlace("r-ce1", "ProjectAlpha", "chats/rce1", "2026-12-01")
		aCE.Leverage = &entry.Leverage{Reach: entry.ReachCrossProject}
		bCE := mkUnstatedPlace("r-ce2", "ProjectBeta", "chats/rce2", "2026-12-02")
		bCE.Leverage = &entry.Leverage{Reach: entry.ReachEveryTurn}
		assertSymmetric(t, "nonbinding_cross_project_vs_every_turn", aCE, bCE, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if d.MergedReach != entry.ReachCrossProject {
				t.Fatalf("got reach=%q, want cross_project", d.MergedReach)
			}
		})
	})

	// --- Actor: differing ONLY in SeenAt merges; differing in LimitedTo stays separate ---
	t.Run("actor_seen_at_merges_but_limited_diff_separates", func(t *testing.T) {
		aMainSeen := mkUnstatedPlace("as-1", "ProjectAlpha", "chats/as1", "2026-12-01")
		aMainSeen.Evidence[0].SessionClass = entry.SessionDirectHuman
		bWorkerSeen := mkUnstatedPlace("as-2", "ProjectBeta", "agents/as2", "2026-12-02")
		bWorkerSeen.Evidence[0].Source = entry.SrcAgent
		bWorkerSeen.Evidence[0].SessionClass = entry.SessionCodingAgent
		assertSymmetric(t, "actor_seen_at_only_diff_merges", aMainSeen, bWorkerSeen, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, nil)

		// Addressed to worker vs unstated -> keep separate.
		optsActor := ApplicabilityMergeOptions{
			AdjustInput: func(e *entry.Entry, in *settle.ApplicabilityInput) {
				if e != nil && e.ID == "as-1" {
					in.AddressedActors = []settle.ActorRole{settle.ActorWorker}
				}
			},
		}
		assertSymmetric(t, "actor_limited_vs_unstated_separates", aMainSeen, bWorkerSeen, optsActor, false, MergeCellRow8UnstatedPlacePair, KeepSeparateActorTimeMismatch, nil)
	})

	// --- Time: end-date mismatch separates; start-date difference merges taking earlier ---
	t.Run("time_upper_bound_and_earlier_start", func(t *testing.T) {
		// Host no end + incoming has end -> keep separate.
		noEnd := mkUnstatedPlace("tm-open", "ProjectAlpha", "chats/tmo", "2026-12-01")
		withEnd := mkUnstatedPlace("tm-end1", "ProjectBeta", "chats/tme1", "2026-12-02")
		withEnd.Vt = &entry.ValidTime{F: "2026-11-01", T: "2026-12-31", P: entry.VTPrecDay}
		assertSymmetric(t, "host_no_end_incoming_has_end", noEnd, withEnd, ApplicabilityMergeOptions{}, false, MergeCellRow8UnstatedPlacePair, KeepSeparateActorTimeMismatch, nil)

		// Different end dates -> keep separate.
		withEnd2 := mkUnstatedPlace("tm-end2", "ProjectBeta", "chats/tme2", "2026-12-02")
		withEnd2.Vt = &entry.ValidTime{F: "2026-11-01", T: "2027-01-15", P: entry.VTPrecDay}
		assertSymmetric(t, "different_end_dates", withEnd, withEnd2, ApplicabilityMergeOptions{}, false, MergeCellRow8UnstatedPlacePair, KeepSeparateActorTimeMismatch, nil)

		// Same end date, different start dates -> merges taking earlier start date.
		earlierStart := mkUnstatedPlace("tm-early", "ProjectAlpha", "chats/tme", "2026-10-05")
		earlierStart.Vt = &entry.ValidTime{F: "2026-10-01", T: "2026-12-31", P: entry.VTPrecDay}
		laterStart := mkUnstatedPlace("tm-late", "ProjectBeta", "chats/tml", "2026-11-05")
		laterStart.Vt = &entry.ValidTime{F: "2026-11-01", T: "2026-12-31", P: entry.VTPrecDay}
		assertSymmetric(t, "different_start_same_end_takes_earlier", earlierStart, laterStart, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if d.MergedVt == nil || d.MergedVt.F != "2026-10-01" || d.MergedVt.T != "2026-12-31" {
				t.Fatalf("MergedVt = %+v, want F=2026-10-01 T=2026-12-31", d.MergedVt)
			}
		})

		// Seed with future Effective start + live entry without start (both open end) -> merges cleanly and clears Seed.Effective on candidate.
		seedEff := &entry.Entry{
			ID: "tm-seed", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Seed, TrustLevel: entry.SeedTrustUserConfirmed,
			Seed:   &entry.SeedInfo{Source: settle.SystemPersona, ID: "S-1", Kind: "rule", Confirmed: "2026-10-01", Effective: "2027-06-01"},
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Flags:  []string{FlagAppliesBornSeedGlobal},
		}
		liveOpen := mkUnlimitedStated("tm-live", "chats/tmlive", "2026-12-01")
		assertSymmetric(t, "seed_future_effective_and_live_open_merges", seedEff, liveOpen, ApplicabilityMergeOptions{}, true, MergeCellRow1UnlimitedUnlimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if d.MergedVt != nil {
				t.Fatalf("expected nil MergedVt for unbounded union start, got %+v", d.MergedVt)
			}
			if d.Candidate == nil || d.Candidate.Seed == nil || d.Candidate.Seed.Effective != "" {
				t.Fatalf("expected candidate Seed.Effective to be cleared when merged with unbounded partner, got %+v", d.Candidate.Seed)
			}
		})
	})

	// --- Condition clauses: Situation & Exception mismatch separates; punctuation/space normalization merges ---
	t.Run("condition_clauses_situation_and_exception", func(t *testing.T) {
		noEx := mkUnstatedPlace("cc-1", "ProjectAlpha", "chats/cc1", "2026-12-01")
		withEx := mkUnstatedPlace("cc-2", "ProjectBeta", "chats/cc2", "2026-12-02")
		withEx.Exception = "Emergency security patches exempt"
		assertSymmetric(t, "exception_one_side_only_separates", noEx, withEx, ApplicabilityMergeOptions{}, false, MergeCellRow8UnstatedPlacePair, KeepSeparateConditionMismatch, nil)

		// Same Situation & Exception differing only in full/half-width punctuation and spaces -> merges.
		cFull := mkUnstatedPlace("cc-3", "ProjectAlpha", "chats/cc3", "2026-12-01")
		cFull.Situation = "修改共享配置时，先检查依赖"
		cFull.Exception = "紧急热修（P0）除外"
		cHalf := mkUnstatedPlace("cc-4", "ProjectBeta", "chats/cc4", "2026-12-02")
		cHalf.Situation = "  修改共享配置时,先检查依赖  "
		cHalf.Exception = "紧急热修(P0)除外"
		assertSymmetric(t, "condition_punct_space_norm_merges", cFull, cHalf, ApplicabilityMergeOptions{}, true, MergeCellRow8UnstatedPlacePair, KeepSeparateNone, nil)
	})

	// --- Cross-system limited (Row 4) -> keep separate ---
	t.Run("reason_cross_system_limited", func(t *testing.T) {
		seedArchive := mkLimitedSeed("cs1", "archive", "ProjectAlpha", "2026-11-01")
		personaProj := mkLimitedProject("cs2", "ProjectBeta", "chats/cs2", "2026-12-01")
		assertSymmetric(t, "cross_system_limited", seedArchive, personaProj, ApplicabilityMergeOptions{}, false, MergeCellRow4LimitedLimited, KeepSeparateCrossSystem, nil)
	})

	// --- Evidence 60-row trim counterexample: WorkspaceAlpha (3) + WorkspaceBeta (60) keeps Alpha ---
	t.Run("trim_60_counterexample_alpha3_plus_beta60_keeps_alpha", func(t *testing.T) {
		alpha3 := &entry.Entry{
			ID: "tr-alpha", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Leverage: &entry.Leverage{Reach: entry.ReachProject},
			Evidence: []entry.Evidence{
				{Source: entry.SrcAssistant, Ref: "chats/a1", Day: "2026-09-01", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user"},
				{Source: entry.SrcAssistant, Ref: "chats/a2", Day: "2026-09-02", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user"},
				{Source: entry.SrcAssistant, Ref: "chats/a3", Day: "2026-09-03", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user"},
			},
		}
		beta60 := &entry.Entry{
			ID: "tr-beta", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Leverage: &entry.Leverage{Reach: entry.ReachProject},
		}
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 60; i++ {
			d := start.AddDate(0, 0, i).Format("2006-01-02")
			beta60.Evidence = append(beta60.Evidence, entry.Evidence{
				Source: entry.SrcAssistant, Ref: fmt.Sprintf("chats/b-%02d", i), Day: d,
				Workspace: "WorkspaceBeta", Who: entry.WhoSelf, Role: "user",
			})
		}
		assertSymmetric(t, "trim60_alpha3_beta60", alpha3, beta60, ApplicabilityMergeOptions{}, true, MergeCellRow4LimitedLimited, KeepSeparateNone, func(t *testing.T, d ApplicabilityMergeDecision) {
			if len(d.Candidate.Evidence) != maxEvidence {
				t.Fatalf("trimmed evidence len = %d, want %d", len(d.Candidate.Evidence), maxEvidence)
			}
			app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(d.Candidate, EntryLegacyDefaultGlobal(d.Candidate), nil, nil))
			mAlpha := settle.Match(app, settle.SessionFacts{
				Place: settle.Place{System: settle.SystemPersona, Project: "WorkspaceAlpha"},
				Now:   "2026-12-06",
			})
			if !mAlpha.Shown {
				t.Fatalf("WorkspaceAlpha dropped after 60-row trim! LimitedTo=%+v match=%+v", app.Place.LimitedTo, mAlpha)
			}
			mBeta := settle.Match(app, settle.SessionFacts{
				Place: settle.Place{System: settle.SystemPersona, Project: "WorkspaceBeta"},
				Now:   "2026-12-06",
			})
			if !mBeta.Shown {
				t.Fatalf("WorkspaceBeta dropped after 60-row trim! LimitedTo=%+v match=%+v", app.Place.LimitedTo, mBeta)
			}
		})
	})

	// --- Post-check mismatch counterexamples ---
	t.Run("reason_post_check_seed_resolves_other_unresolved_scope", func(t *testing.T) {
		unresolved := &entry.Entry{
			ID: "pc-unres", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "UnresolvedLabel"}},
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: "chats/unres", Day: "2026-12-01",
				Workspace: "WorkspaceGamma", Who: entry.WhoSelf, Role: "user",
			}},
		}
		hypSeed := &entry.Entry{
			ID: "pc-seed", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Seed, TrustLevel: entry.SeedTrustHypothesis,
			Seed: &entry.SeedInfo{Source: "notes", ID: "S-99", Kind: "rule"},
		}
		assertSymmetric(t, "post_check_seed_narrowing", unresolved, hypSeed, ApplicabilityMergeOptions{}, false, MergeCellRow10UnstatedWithNone, KeepSeparatePostCheckMismatch, nil)
	})

	t.Run("reason_post_check_over_60_distinct_workspaces", func(t *testing.T) {
		oldW := mkLimitedProject("pc-w00", "WS00", "chats/w00", "2026-08-01")
		manyW := &entry.Entry{
			ID: "pc-w60", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Always include rollback steps", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		}
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		for i := 1; i <= 60; i++ {
			ws := fmt.Sprintf("WS%02d", i)
			d := start.AddDate(0, 0, i).Format("2006-01-02")
			manyW.Scopes = append(manyW.Scopes, entry.Scope{Kind: entry.ScopeProject, Name: ws})
			manyW.Evidence = append(manyW.Evidence, entry.Evidence{
				Source: entry.SrcAssistant, Ref: fmt.Sprintf("chats/w%02d", i), Day: d,
				Workspace: ws, Who: entry.WhoSelf, Role: "user",
			})
		}
		assertSymmetric(t, "post_check_61_distinct_workspaces", oldW, manyW, ApplicabilityMergeOptions{}, false, MergeCellRow4LimitedLimited, KeepSeparatePostCheckMismatch, nil)
	})
}

func TestKeepObservationOnModeDoesNotBackfillHostVt(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.Now = func() time.Time { return fixedNow }

	// Host exists without Vt end.
	hostID := c.Observe(&entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Freeze config edits",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/h1", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user", Quote: "Freeze config edits"}},
	}, "r1")
	if c.St.S.Entries[hostID].Vt != nil {
		t.Fatalf("host unexpectedly has Vt before second sighting: %+v", c.St.S.Entries[hostID].Vt)
	}

	// Second observation arrives with an explicit Vt.T in nv (simulating keepObservation).
	u := &Unit{Day: "2026-11-05", Ref: "chats/h2"}
	done := &store.Done{Key: "k1"}
	run := &store.Run{ID: "r2", Counts: map[string]int{}}
	incoming := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Freeze config edits",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/h2", Day: "2026-11-05", Who: entry.WhoSelf, Role: "user", Quote: "Freeze config edits until Nov 30"}},
	}
	nv := extractObsNorm{Vt: &entry.ValidTime{F: "2026-11-05", T: "2026-11-30", P: entry.VTPrecDay}}
	c.keepObservation(u, schema.Observation{Facet: "interaction", Text: incoming.Text}, observation{e: incoming}, done, run, nv)

	// Incoming received Vt before Observe, host's nil Vt was NOT retroactively filled,
	// and differing end dates produced a -ap1 sibling carrying the incoming Vt.
	if incoming.Vt == nil || incoming.Vt.T != "2026-11-30" {
		t.Fatalf("incoming sighting did not receive Vt prior to Observe: %+v", incoming.Vt)
	}
	if c.St.S.Entries[hostID].Vt != nil {
		t.Fatalf("on mode retroactively back-filled host.Vt = %+v after merge", c.St.S.Entries[hostID].Vt)
	}
	sib := c.St.S.Entries[SiblingEntryID(hostID, 1)]
	if sib == nil || sib.Vt == nil || sib.Vt.T != "2026-11-30" {
		t.Fatalf("expected -ap1 sibling with Vt.T=2026-11-30, got %+v", sib)
	}
}

func vtEqual(a, b *entry.ValidTime) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.F == b.F && a.T == b.T && a.P == b.P && a.B == b.B
}
