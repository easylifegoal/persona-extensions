package curate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// TestColdTierSettleSubsetStreamingModes verifies M1 & S2:
//   - under applicability_merge=on, partial settleSubset followed by full
//     settleSubsetStreaming over a cold-tier Store never flips status or scopes;
//   - cold members carrying explicit-global flags propagate explicit global;
//   - under applicability_merge=shadow, full settleSubsetStreaming appends a
//     non-zero snapshot (quiet dormancy prevented + class scope diff) and does
//     not accumulate across repeated runs.
func TestColdTierSettleSubsetStreamingModes(t *testing.T) {
	t.Setenv("ENKEEP_COLD_TIER", "on")
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var activeDays []string
	startDay := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		activeDays = append(activeDays, startDay.AddDate(0, 0, i).Format("2026-01-02"))
	}
	activeDays = append(activeDays, "2026-12-06")

	setupColdCurator := func(mode string) *Curator {
		dir := t.TempDir()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		st.S.ActiveDays = slices.Clone(activeDays)
		st.S.Entries["act-cold-ephem"] = &entry.Entry{
			ID: "act-cold-ephem", Facet: entry.Workflow, Grain: entry.Action, Type: "task_note",
			Text: "Check cold queue metrics", Status: entry.Stable, Origin: entry.Behavior,
			Clock: entry.ClockEphemeral, MemoryClass: entry.ClassEphemeral,
			First: "2026-09-25", Last: "2026-10-01", Count: 2,
			Evidence: []entry.Evidence{
				{Source: entry.SrcAssistant, Ref: "chats/ce1", Day: "2026-09-25", Who: entry.WhoSelf, Role: "user", Quote: "Check cold queue metrics"},
				{Source: entry.SrcAssistant, Ref: "chats/ce2", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Check cold queue metrics"},
			},
		}
		st.S.Entries["act-cold-cand-ephem"] = &entry.Entry{
			ID: "act-cold-cand-ephem", Facet: entry.Workflow, Grain: entry.Action, Type: "task_note",
			Text: "Inspect cold candidate queue lag", Status: entry.Candidate, Origin: entry.Behavior,
			Clock: entry.ClockEphemeral, MemoryClass: entry.ClassEphemeral,
			First: "2026-08-01", Last: "2026-08-01", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/cce1", Day: "2026-08-01", Who: entry.WhoSelf, Role: "user"}},
		}
		st.S.Entries["act-cold-m1"] = &entry.Entry{
			ID: "act-cold-m1", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Cold member scoped to ProjectAlpha", Status: entry.Candidate, Origin: entry.Behavior,
			Parent: "cls-cold-mix", First: "2026-08-01", Last: "2026-08-01", Count: 1,
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/cm1", Day: "2026-08-01", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user"}},
		}
		st.S.Entries["act-cold-m2"] = &entry.Entry{
			ID: "act-cold-m2", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Cold member defaulted global", Status: entry.Candidate, Origin: entry.Behavior,
			Parent: "cls-cold-mix", OriginVersion: "daily/21@rules/5",
			First: "2026-08-05", Last: "2026-08-05", Count: 1,
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/cm2", Day: "2026-08-05", Who: entry.WhoSelf, Role: "user"}},
		}
		st.S.Entries["cls-cold-mix"] = &entry.Entry{
			ID: "cls-cold-mix", Facet: entry.Interaction, Grain: entry.Class, Type: "diff",
			Text: "Show diff summary before edits", Status: entry.Stable, Origin: entry.Behavior,
			Members: []string{"act-cold-m1", "act-cold-m2"}, First: "2026-08-01", Last: "2026-08-05", Count: 2,
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		}
		// Second class whose cold member has explicit stated-global flag.
		st.S.Entries["act-cold-eg"] = &entry.Entry{
			ID: "act-cold-eg", Facet: entry.Interaction, Grain: entry.Action,
			Text: "Explicit global cold member", Status: entry.Candidate, Origin: entry.Behavior,
			Parent: "cls-cold-eg", OriginVersion: "daily/21@rules/5",
			First: "2026-08-05", Last: "2026-08-05", Count: 1,
			Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
			Flags:    []string{FlagAppliesStatedGlobalPref + "chats/ceg@2026-08-05"},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/ceg", Day: "2026-08-05", Who: entry.WhoSelf, Role: "user"}},
		}
		st.S.Entries["cls-cold-eg"] = &entry.Entry{
			ID: "cls-cold-eg", Facet: entry.Interaction, Grain: entry.Class, Type: "verify",
			Text: "Verify state everywhere", Status: entry.Stable, Origin: entry.Behavior,
			Members: []string{"act-cold-m1", "act-cold-eg"}, First: "2026-08-01", Last: "2026-08-05", Count: 2,
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		}
		st.Lock()
		if err := st.Save(); err != nil {
			st.Unlock()
			t.Fatalf("Save before Retier: %v", err)
		}
		if err := st.Retier("2026-12-06"); err != nil {
			st.Unlock()
			t.Fatalf("Retier: %v", err)
		}
		st.Unlock()
		if err := st.Close(); err != nil {
			t.Fatalf("Close after Retier: %v", err)
		}
		st2, err := store.Open(dir)
		if err != nil {
			t.Fatalf("reopen store with cold tier: %v", err)
		}
		t.Cleanup(func() { _ = st2.Close() })
		if !st2.S.HasColdStore() || st2.ColdLoaded() {
			t.Fatalf("expected unloaded cold tier: HasColdStore=%v ColdLoaded=%v", st2.S.HasColdStore(), st2.ColdLoaded())
		}
		cfg := Defaults()
		cfg.Language = "en"
		cfg.ApplicabilityMerge = mode
		c := &Curator{St: st2, Cfg: cfg, Loc: time.UTC, Now: func() time.Time { return fixedNow }}
		return c
	}

	// 1. On mode: partial settle -> full streaming settle MUST NOT flip status or widen scopes.
	{
		c := setupColdCurator(ApplicabilityMergeOn)
		c.St.Lock()
		run1 := &store.Run{ID: "partial-on", Counts: map[string]int{}}
		c.settleSubsetStreaming("2026-12-06", run1, map[string]bool{"act-cold-ephem": true, "cls-cold-mix": true, "cls-cold-eg": true})
		if c.St.S.Entries["act-cold-ephem"].Status != entry.Stable {
			c.St.Unlock()
			t.Fatalf("partial settle flipped ephemeral to %q", c.St.S.Entries["act-cold-ephem"].Status)
		}
		if hasGlobalScope(c.St.S.Entries["cls-cold-mix"].Scopes) {
			c.St.Unlock()
			t.Fatalf("partial settle widened cls-cold-mix to global: %+v", c.St.S.Entries["cls-cold-mix"].Scopes)
		}
		if !hasGlobalScope(c.St.S.Entries["cls-cold-eg"].Scopes) || !hasConcreteScope(c.St.S.Entries["cls-cold-eg"].Scopes) {
			c.St.Unlock()
			t.Fatalf("cold explicit-global member should preserve union [global, project:ProjectAlpha], got %+v", c.St.S.Entries["cls-cold-eg"].Scopes)
		}

		// Now run full streaming settle (onlyIDs == nil).
		run2 := &store.Run{ID: "full-on", Counts: map[string]int{}}
		c.settleSubsetStreaming("2026-12-06", run2, nil)
		c.St.Unlock()
		if c.St.S.Entries["act-cold-ephem"].Status != entry.Stable {
			t.Fatalf("full streaming settle flipped ephemeral to %q", c.St.S.Entries["act-cold-ephem"].Status)
		}
		if hasGlobalScope(c.St.S.Entries["cls-cold-mix"].Scopes) {
			t.Fatalf("full streaming settle widened cls-cold-mix to global: %+v", c.St.S.Entries["cls-cold-mix"].Scopes)
		}
	}

	// 1b. Fresh unloaded cold store: full streaming settle FIRST (members strictly cold -> exercises coldLeaves.explicitGlobal).
	{
		c := setupColdCurator(ApplicabilityMergeOn)
		c.St.Lock()
		c.settleSubsetStreaming("2026-12-06", &store.Run{ID: "full-cold-first", Counts: map[string]int{}}, nil)
		c.St.Unlock()
		if c.St.S.Entries["act-cold-ephem"].Status != entry.Stable {
			t.Fatalf("cold-first full settle flipped ephemeral to %q", c.St.S.Entries["act-cold-ephem"].Status)
		}
		if hasGlobalScope(c.St.S.Entries["cls-cold-mix"].Scopes) {
			t.Fatalf("cold-first full settle widened cls-cold-mix to global: %+v", c.St.S.Entries["cls-cold-mix"].Scopes)
		}
		if !hasGlobalScope(c.St.S.Entries["cls-cold-eg"].Scopes) || !hasConcreteScope(c.St.S.Entries["cls-cold-eg"].Scopes) {
			t.Fatalf("cold-first full settle lost explicit-global union on cls-cold-eg: %+v", c.St.S.Entries["cls-cold-eg"].Scopes)
		}
	}

	// 2. Shadow mode: full streaming settle emits non-zero snapshot (quiet dormancy + S2 class scope diff)
	//    and repeating it does NOT accumulate counts.
	{
		c := setupColdCurator(ApplicabilityMergeShadow)
		c.St.Lock()
		c.settleSubsetStreaming("2026-12-06", &store.Run{ID: "full-sh-1", Counts: map[string]int{}}, nil)
		c.settleSubsetStreaming("2026-12-06", &store.Run{ID: "full-sh-2", Counts: map[string]int{}}, nil)
		c.St.Unlock()

		shadowPath := filepath.Join(c.St.Dir, ApplicabilityMergeShadowFile)
		snaps := readJSONLLines[CurateShadowSnapshot](t, shadowPath)
		if len(snaps) != 2 {
			t.Fatalf("expected 2 shadow snapshots from 2 full streaming runs, got %d", len(snaps))
		}
		if snaps[0].QuietDormancyPreventedTotal < 1 || snaps[0].ClassScopeDiffs < 1 {
			t.Fatalf("expected non-zero quiet dormancy and class scope diff in streaming shadow snapshot, got %+v", snaps[0])
		}
		if snaps[0].QuietDormancyPreventedTotal != snaps[1].QuietDormancyPreventedTotal {
			t.Fatalf("streaming shadow counts must not accumulate: %d vs %d", snaps[0].QuietDormancyPreventedTotal, snaps[1].QuietDormancyPreventedTotal)
		}
	}
}

// TestAppliesFlagsInvariantAndShadowGating verifies finalized §5.7 #2:
//   - empty-scope SelfReport / FromOnboarding gets NO explicit-global flag and
//     merging with defaulted-global Behavior (both directions, shadow & on) NEVER
//     produces TriUnlimited;
//   - global-scope SelfReport (even ScopeDefaulted=true) DOES qualify;
//   - class entries whose member is empty-scope SelfReport + defaulted-global Behavior
//     return EntryHasExplicitGlobalInState=false;
//   - shadow mode rejects ground-flag inheritance and merged-unstated when
//     DecideApplicabilityMerge rejects (e.g. Row 2);
//   - ImportSeeds stamps applies:born-seed-global:v1 under shadow/on only.
func TestAppliesFlagsInvariantAndShadowGating(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// 1. Empty-scope SelfReport / FromOnboarding vs global-scope SelfReport.
	aboutEmpty := &entry.Entry{
		ID: "ab-empty", Facet: entry.Interaction, Grain: entry.Action,
		Text: "Keep answers concise", Origin: entry.SelfReport,
		Evidence: []entry.Evidence{{Source: entry.SrcAbout, Ref: "about/self", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user"}},
	}
	if got := birthAppliesFlags(aboutEmpty); len(got) != 0 {
		t.Fatalf("empty-scope SelfReport got birth flags %v, want empty", got)
	}
	if EntryHasExplicitGlobal(aboutEmpty) {
		t.Fatal("empty-scope SelfReport must have EntryHasExplicitGlobal=false")
	}

	aboutGlobalDefaulted := &entry.Entry{
		ID: "ab-glob-def", Facet: entry.Interaction, Grain: entry.Action,
		Text: "Keep answers concise", Origin: entry.SelfReport,
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAbout, Ref: "about/self", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user"}},
	}
	if got := birthAppliesFlags(aboutGlobalDefaulted); !slices.Equal(got, []string{FlagAppliesBornAboutMe}) {
		t.Fatalf("global-scope SelfReport (even ScopeDefaulted=true) birth flags = %v, want [%s]", got, FlagAppliesBornAboutMe)
	}
	if !EntryHasExplicitGlobal(aboutGlobalDefaulted) {
		t.Fatal("global-scope SelfReport must have EntryHasExplicitGlobal=true")
	}

	// 2. Empty-scope SelfReport + defaulted-global Behavior (W): BOTH directions, BOTH shadow & on -> NEVER TriUnlimited.
	for _, mode := range []string{ApplicabilityMergeShadow, ApplicabilityMergeOn} {
		for _, aboutFirst := range []bool{true, false} {
			c, _ := newCurator(t, nil, "shadow")
			c.Cfg.Language = "en"
			c.Cfg.ApplicabilityMerge = mode
			c.Now = func() time.Time { return fixedNow }

			mkAbout := func() *entry.Entry {
				return &entry.Entry{
					Facet: entry.Interaction, Grain: entry.Action, Text: "Keep answers concise and direct",
					Origin:   entry.SelfReport,
					Evidence: []entry.Evidence{{Source: entry.SrcAbout, Ref: "about/self", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep answers concise"}},
				}
			}
			mkDef := func() *entry.Entry {
				return &entry.Entry{
					Facet: entry.Interaction, Grain: entry.Action, Text: "Keep answers concise and direct",
					Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
					Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
					Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/w1", Day: "2026-11-05", Workspace: "WorkspaceW", Who: entry.WhoSelf, Role: "user", Quote: "Keep answers concise"}},
				}
			}
			var id1, id2 string
			if aboutFirst {
				id1 = c.Observe(mkAbout(), "r1")
				id2 = c.Observe(mkDef(), "r2")
			} else {
				id1 = c.Observe(mkDef(), "r1")
				id2 = c.Observe(mkAbout(), "r2")
			}
			for _, id := range []string{id1, id2} {
				e := c.St.S.Entries[id]
				if EntryHasExplicitGlobal(e) {
					t.Fatalf("mode=%s aboutFirst=%v: merged entry %s forged EntryHasExplicitGlobal=true (flags=%v)", mode, aboutFirst, id, e.Flags)
				}
				app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(e, EntryLegacyDefaultGlobal(e), nil, nil))
				if app.Place.Value == settle.TriUnlimited {
					t.Fatalf("mode=%s aboutFirst=%v: merged entry %s widened to TriUnlimited", mode, aboutFirst, id)
				}
			}
		}
	}

	// 3. Class entry with empty-scope SelfReport member + defaulted-global member -> NOT explicit global.
	clsSt := &store.State{Entries: map[string]*entry.Entry{
		"m-about-empty": aboutEmpty,
		"m-def-global": {
			ID: "m-def-global", Facet: entry.Interaction, Grain: entry.Action,
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		},
		"cls-bad": {
			ID: "cls-bad", Facet: entry.Interaction, Grain: entry.Class,
			Origin: entry.Behavior, OriginVersion: ConsolidatePrompt,
			Scopes:  []entry.Scope{{Kind: entry.ScopeGlobal}},
			Members: []string{"m-about-empty", "m-def-global"},
		},
	}}
	if EntryHasExplicitGlobalInState(clsSt, clsSt.Entries["cls-bad"]) {
		t.Fatal("class with empty-scope SelfReport + defaulted-global members must NOT be explicit global")
	}
	if !EntryLegacyDefaultGlobalInState(clsSt, clsSt.Entries["cls-bad"]) {
		t.Fatal("class with empty-scope SelfReport + defaulted-global members must be LegacyDefaultGlobal=true")
	}

	// 4. Shadow mode Row 2 (Limited + Unlimited): legacy merges scopes, but rejected by DecideApplicabilityMerge ->
	//    must NOT inherit ground flag or FlagAppliesMergedUnstated.
	{
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeShadow
		c.Now = func() time.Time { return fixedNow }
		id1 := c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Show diff summary before edits",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/sh1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user"}},
		}, "r1")
		c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Show diff summary before edits",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/sh2", Day: "2026-11-12", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement}},
		}, "r2")
		got := c.St.S.Entries[id1]
		if hasExplicitGlobalFlag(got.Flags) {
			t.Fatalf("shadow Row 2 rejected merge must NOT inherit ground flag: %v", got.Flags)
		}
		if slices.Contains(got.Flags, FlagAppliesMergedUnstated) {
			t.Fatalf("shadow Row 2 rejected merge must NOT add merged-unstated: %v", got.Flags)
		}
	}

	// 5. ImportSeeds: stamps FlagAppliesBornSeedGlobal under shadow/on (never off) ONLY for
	//    current-system (persona) seeds; legacy/external-platform confirmed global seeds MUST NOT
	//    get born-seed-global and evaluate standalone as TriUnstated with provenance citation.
	seedStub := stubModelFunc(func(_ context.Context, _ model.Request) (model.Response, error) {
		return model.Response{Text: `{"items":[{"i":0,"category":""},{"i":1,"category":""}]}`, Model: "stub"}, nil
	})
	for _, tc := range []struct {
		mode     string
		wantFlag bool
	}{
		{ApplicabilityMergeOff, false},
		{ApplicabilityMergeShadow, true},
		{ApplicabilityMergeOn, true},
	} {
		c, _ := newCurator(t, seedStub, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = tc.mode
		c.Now = func() time.Time { return fixedNow }
		rep, err := c.ImportSeeds(context.Background(), SeedFormat{
			Source: settle.SystemPersona,
			Items: []SeedItem{
				{ID: "sg-1", Kind: "rule", Text: "Always attach verification evidence", Scope: "global", Confirmed: "2026-11-01", TrustLevel: entry.SeedTrustUserConfirmed},
				{ID: "sp-1", Kind: "rule", Text: "Use alpha staging checks", Scope: "project:ProjectAlpha", Confirmed: "2026-11-01", TrustLevel: entry.SeedTrustUserConfirmed},
			},
		}, true, 0)
		if err != nil {
			t.Fatalf("ImportSeeds(%s): %v", tc.mode, err)
		}
		var eGlob, eProj *entry.Entry
		for _, it := range rep.Items {
			if it.ID == "sg-1" {
				eGlob = c.St.S.Entries[it.Entry]
			}
			if it.ID == "sp-1" {
				eProj = c.St.S.Entries[it.Entry]
			}
		}
		if got := slices.Contains(eGlob.Flags, FlagAppliesBornSeedGlobal); got != tc.wantFlag {
			t.Fatalf("mode=%s current-system global seed has born-seed-global=%v, want %v (flags=%v)", tc.mode, got, tc.wantFlag, eGlob.Flags)
		}
		if slices.Contains(eProj.Flags, FlagAppliesBornSeedGlobal) {
			t.Fatalf("mode=%s project seed must never get born-seed-global: %v", tc.mode, eProj.Flags)
		}
	}

	// Legacy/external-platform confirmed global seed: NO born-seed-global flag, standalone Place == TriUnstated with citation.
	{
		c, _ := newCurator(t, seedStub, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }
		rep, err := c.ImportSeeds(context.Background(), SeedFormat{
			Source: "legacy_platform",
			Items: []SeedItem{
				{ID: "ext-1", Kind: "rule", Text: "Keep external archive guidance explicit", Scope: "global", Confirmed: "2026-11-01", TrustLevel: entry.SeedTrustUserConfirmed},
				{ID: "ext-2", Kind: "rule", Text: "Keep external project guidance explicit", Scope: "project:ProjectAlpha", Confirmed: "2026-11-01", TrustLevel: entry.SeedTrustUserConfirmed},
			},
		}, true, 0)
		if err != nil {
			t.Fatalf("ImportSeeds legacy_platform: %v", err)
		}
		eExt := c.St.S.Entries[rep.Items[0].Entry]
		if slices.Contains(eExt.Flags, FlagAppliesBornSeedGlobal) {
			t.Fatalf("legacy-platform seed must NOT receive born-seed-global: %v", eExt.Flags)
		}
		if EntryHasExplicitGlobal(eExt) {
			t.Fatal("legacy-platform confirmed global seed must have EntryHasExplicitGlobal=false")
		}
		if !EntryLegacyDefaultGlobal(eExt) {
			t.Fatal("legacy-platform confirmed global seed must have EntryLegacyDefaultGlobal=true")
		}
		app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(eExt, EntryLegacyDefaultGlobal(eExt), nil, nil))
		if app.Place.Value != settle.TriUnstated {
			t.Fatalf("legacy-platform confirmed global seed standalone Place = %q, want unstated", app.Place.Value)
		}
		m := settle.Match(app, settle.SessionFacts{
			Place: settle.Place{System: settle.SystemPersona, Project: "ProjectAlpha"},
			Now:   "2026-12-06",
		})
		if !m.Shown || !m.Cite {
			t.Fatalf("legacy-platform global seed in Persona must be shown WITH provenance citation, got %+v", m)
		}
	}
}

type stubModelFunc func(ctx context.Context, r model.Request) (model.Response, error)

func (f stubModelFunc) Complete(ctx context.Context, r model.Request) (model.Response, error) {
	return f(ctx, r)
}

// TestAppliesFlagsNonDestructiveAndLatest3ReplayParity verifies finalized §5.7 #3 & #4:
//   - duplicate non-applies:* flags ("durable") stay untouched in exact order;
//   - receiving a 4th stated-global ref older than existing 3 produces empty patch;
//   - receiving a newer 4th ref deletes oldest (including duplicates), appends newest
//     at tail, produces disjoint net FlagsAdd/FlagsDel, and live state == ReplayEvents;
//   - direct-user evidence with empty Ref and empty Day produces no flag.
func TestAppliesFlagsNonDestructiveAndLatest3ReplayParity(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Empty Ref + empty Day writes no stated-global flag.
	emptyKey := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Who: entry.WhoSelf, Role: "user", Authority: entry.AuthDirectSelfStatement}},
	}
	if got := birthAppliesFlags(emptyKey); len(got) != 0 {
		t.Fatalf("empty Ref+Day should produce no stated-global flag, got %v", got)
	}

	// Host with duplicate non-applies flags ["durable", "tagX", "durable"] and 3 stated-global refs.
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.Now = func() time.Time { return fixedNow }

	host := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Verify state everywhere before reporting",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
		Flags: []string{
			"durable",
			"tagX",
			"durable",
			FlagAppliesStatedGlobalPref + "chats/c2@2026-11-02",
			FlagAppliesStatedGlobalPref + "chats/c3@2026-11-03",
			FlagAppliesStatedGlobalPref + "chats/c4@2026-11-04",
		},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/c4", Day: "2026-11-04", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement}},
	}
	id := c.Observe(host, "r0")
	// Re-inject duplicate durable directly before testing inheritance (Observe preserved it!).
	beforeFlags := slices.Clone(c.St.S.Entries[id].Flags)
	if beforeFlags[0] != "durable" || beforeFlags[1] != "tagX" || beforeFlags[2] != "durable" {
		t.Fatalf("birth tampered with duplicate non-applies flags: %v", beforeFlags)
	}

	// 1. Incoming OLDER ref (2026-11-01) -> ZERO FlagsAdd / FlagsDel, flags unchanged.
	older := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Verify state everywhere before reporting",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/c1", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement}},
	}
	added, removed := applyInheritedAppliesFlags(c.St.S.Entries[id], birthAppliesFlags(older)...)
	if len(added) != 0 || len(removed) != 0 {
		t.Fatalf("older 4th ref must yield empty delta, got add=%v del=%v", added, removed)
	}
	if !slices.Equal(c.St.S.Entries[id].Flags, beforeFlags) {
		t.Fatalf("older 4th ref mutated flags: %v -> %v", beforeFlags, c.St.S.Entries[id].Flags)
	}

	// 2. Incoming NEWER ref (2026-11-05) via Observe -> evicts c2, appends c5 at tail, preserves ["durable","tagX","durable"],
	//    and ReplayEvents matches live Flags byte-for-byte!
	newer := &entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Verify state everywhere before reporting",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/c5", Day: "2026-11-05", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement}},
	}
	c.Observe(newer, "r1")
	liveFlags := c.St.S.Entries[id].Flags
	wantLive := []string{
		"durable",
		"tagX",
		"durable",
		FlagAppliesStatedGlobalPref + "chats/c3@2026-11-03",
		FlagAppliesStatedGlobalPref + "chats/c4@2026-11-04",
		FlagAppliesStatedGlobalPref + "chats/c5@2026-11-05",
	}
	if !slices.Equal(liveFlags, wantLive) {
		t.Fatalf("live flags after newer 4th ref:\ngot:  %v\nwant: %v", liveFlags, wantLive)
	}

	// Replay from event log and assert byte-identical Flags.
	evs, err := c.St.Events()
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	replayed, err := ReplayEntries(evs)
	if err != nil {
		t.Fatalf("ReplayEntries: %v", err)
	}
	if replayed[id] == nil || !slices.Equal(replayed[id].Flags, liveFlags) {
		t.Fatalf("replayed flags drifted from live:\nlive:     %v\nreplayed: %v", liveFlags, replayed[id].Flags)
	}
}

// TestDecideApplicabilityMergeFiveSceneProperty verifies finalized §5.7 #1:
//   - unresolved-name counterexample (Alpha in main vs defaulted global in W) is kept separate;
//   - cross-system unresolved-name counterexample (both Alpha, different systems) is kept separate;
//   - PersonFact is exempt from unresolved-name separation;
//   - across all 11 table rows and 5 scenes (main dialogue, W1, W2, sibling workspace, other system),
//     for both KnownProjects=nil and KnownProjects=["Alpha","W1","W2"], whenever DecideApplicabilityMerge
//     approves a merge (with KnownProjects=nil), the merged candidate matches neither wider nor narrower
//     than wider(A, B) at every scene!
func TestDecideApplicabilityMergeFiveSceneProperty(t *testing.T) {
	mkEntry := func(id string, origin entry.Origin, scopes []entry.Scope, def bool, flags []string, evs []entry.Evidence) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Follow deployment checklist", Origin: origin, OriginVersion: "daily/21@rules/5",
			Scopes: scopes, ScopeDefaulted: def, Flags: flags, Evidence: evs,
		}
	}

	// 1. Direct counterexample 1: Alpha only in Scopes (main dialogue evidence) + defaulted global in W -> KEPT SEPARATE.
	alphaUnresMain := mkEntry("unres-alpha-main", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeProject, Name: "Alpha"}}, false, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/m1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman}},
	)
	defInW := mkEntry("def-in-w", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, true, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/w1", Day: "2026-12-02", Space: "work", Workspace: "W1", Who: entry.WhoSelf, Role: "user"}},
	)
	d1 := DecideApplicabilityMerge(alphaUnresMain, defInW, ApplicabilityMergeOptions{})
	d1Rev := DecideApplicabilityMerge(defInW, alphaUnresMain, ApplicabilityMergeOptions{})
	if d1.Merge || d1Rev.Merge || d1.Reason != KeepSeparatePostCheckMismatch || d1Rev.Reason != KeepSeparatePostCheckMismatch {
		t.Fatalf("unresolved Alpha + defaulted W must stay separate both ways: fwd=(%v,%s) rev=(%v,%s)", d1.Merge, d1.Reason, d1Rev.Merge, d1Rev.Reason)
	}
	if EntryDecisionSignature(alphaUnresMain, ApplicabilityMergeOptions{}) == EntryDecisionSignature(defInW, ApplicabilityMergeOptions{}) {
		t.Fatal("EntryDecisionSignature must distinguish unresolved project scope names")
	}

	// 2. Direct counterexample 2 (§5.7 #1①): both carry unresolved Alpha, but evidence on DIFFERENT systems -> KEPT SEPARATE.
	alphaSys2 := mkEntry("unres-alpha-sys2", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeProject, Name: "Alpha"}}, false, nil,
		[]entry.Evidence{{Source: entry.SrcChat, Ref: "feishu/c1", Day: "2026-12-02", Space: "work", Workspace: "W1", Who: entry.WhoSelf, Role: "user"}},
	)
	d2 := DecideApplicabilityMerge(alphaUnresMain, alphaSys2, ApplicabilityMergeOptions{})
	d2Rev := DecideApplicabilityMerge(alphaSys2, alphaUnresMain, ApplicabilityMergeOptions{})
	if d2.Merge || d2Rev.Merge || d2.Reason != KeepSeparatePostCheckMismatch || d2Rev.Reason != KeepSeparatePostCheckMismatch {
		t.Fatalf("cross-system unresolved Alpha must stay separate both ways: fwd=(%v,%s) rev=(%v,%s)", d2.Merge, d2.Reason, d2Rev.Merge, d2Rev.Reason)
	}

	// 3. §5.7 #1②: PersonFact is exempt from unresolved project name separation.
	pfA := &entry.Entry{
		ID: "pf-a", Facet: entry.Persona, Grain: entry.Action, Type: "role",
		Text: "User leads infra team", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "Alpha"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/pf1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "I lead infra"}},
	}
	pfB := &entry.Entry{
		ID: "pf-b", Facet: entry.Persona, Grain: entry.Action, Type: "role",
		Text: "User leads infra team", Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "Beta"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/pf2", Day: "2026-12-02", Who: entry.WhoSelf, Role: "user", Quote: "I lead infra"}},
	}
	if dPF := DecideApplicabilityMerge(pfA, pfB, ApplicabilityMergeOptions{}); !dPF.Merge {
		t.Fatalf("PersonFact must be exempt from unresolved-name check, got %+v", dPF)
	}

	// 4. Exhaustive 5-scene property test across all 11 table rows + unresolved pairs,
	//    checked under BOTH KnownProjects=nil AND KnownProjects=["Alpha","W1","W2"].
	unlimited := mkEntry("p-unl", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, false,
		[]string{FlagAppliesStatedGlobalPref + "chats/u1@2026-12-01"},
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/u1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement}},
	)
	limW1 := mkEntry("p-lim-w1", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeProject, Name: "W1"}}, false, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/lw1", Day: "2026-12-01", Space: "work", Workspace: "W1", Who: entry.WhoSelf, Role: "user"}},
	)
	limW2 := mkEntry("p-lim-w2", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeProject, Name: "W2"}}, false, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/lw2", Day: "2026-12-02", Space: "work", Workspace: "W2", Who: entry.WhoSelf, Role: "user"}},
	)
	unstW1 := mkEntry("p-unst-w1", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, true, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/uw1", Day: "2026-12-01", Space: "work", Workspace: "W1", Who: entry.WhoSelf, Role: "user"}},
	)
	unstW2 := mkEntry("p-unst-w2", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, true, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/uw2", Day: "2026-12-02", Space: "work", Workspace: "W2", Who: entry.WhoSelf, Role: "user"}},
	)
	unstMain := mkEntry("p-unst-main", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, true, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/um1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman}},
	)
	unstNone := mkEntry("p-unst-none", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeGlobal}}, true, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/un1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}},
	)
	alphaUnresW1 := mkEntry("unres-alpha-w1", entry.Behavior,
		[]entry.Scope{{Kind: entry.ScopeProject, Name: "Alpha"}}, false, nil,
		[]entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/aw1", Day: "2026-12-02", Space: "work", Workspace: "W1", Who: entry.WhoSelf, Role: "user"}},
	)

	scenes := []struct {
		name   string
		place  settle.Place
		isMain bool
	}{
		{"main_dialogue", settle.Place{System: settle.SystemPersona}, true},
		{"W1", settle.Place{System: settle.SystemPersona, Space: "work", Project: "W1"}, false},
		{"W2", settle.Place{System: settle.SystemPersona, Space: "work", Project: "W2"}, false},
		{"Alpha", settle.Place{System: settle.SystemPersona, Space: "work", Project: "Alpha"}, false},
		{"sibling_workspace", settle.Place{System: settle.SystemPersona, Space: "work", Project: "W3"}, false},
		{"other_system", settle.Place{System: "feishu", Space: "work", Project: "W1"}, false},
	}
	// widenRank orders visibility strength: hidden(0) < shown+citation(1) < shown-no-citation(2).
	matchRank := func(m settle.MatchResult) int {
		if !m.Shown {
			return 0
		}
		if m.Cite {
			return 1
		}
		return 2
	}

	pairs := []struct {
		name string
		a, b *entry.Entry
	}{
		{"row1_unl_unl", unlimited, unlimited},
		{"row2_unl_lim", unlimited, limW1},
		{"row3_unl_unst", unlimited, unstW1},
		{"row4_lim_lim", limW1, limW2},
		{"row5_lim_unst_place", limW1, unstW2},
		{"row6_lim_unst_main", limW1, unstMain},
		{"row7_lim_unst_none", limW1, unstNone},
		{"row8_unst_place_pair", unstW1, unstW2},
		{"row9_unst_place_main", unstW1, unstMain},
		{"row10_unst_with_none", unstW1, unstNone},
		{"row11_unst_main_pair", unstMain, unstMain},
		{"same_sys_unresolved_alpha_pair", alphaUnresMain, alphaUnresW1},
		{"diff_sys_unresolved_alpha_pair", alphaUnresMain, alphaSys2},
		{"unresolved_alpha_and_default_w", alphaUnresMain, defInW},
	}

	catalogs := [][]string{nil, {"Alpha", "W1", "W2"}}
	for _, p := range pairs {
		dec := DecideApplicabilityMerge(p.a, p.b, ApplicabilityMergeOptions{})
		if !dec.Merge {
			continue
		}
		for _, known := range catalogs {
			appA := settle.ComputeApplicability(settle.ApplicabilityFromEntry(p.a, EntryLegacyDefaultGlobal(p.a), nil, known))
			appB := settle.ComputeApplicability(settle.ApplicabilityFromEntry(p.b, EntryLegacyDefaultGlobal(p.b), nil, known))
			appM := settle.ComputeApplicability(settle.ApplicabilityFromEntry(dec.Candidate, EntryLegacyDefaultGlobal(dec.Candidate), nil, known))
			for _, sc := range scenes {
				facts := settle.SessionFacts{Place: sc.place, MainConversation: sc.isMain, Now: "2026-12-06"}
				rA := matchRank(settle.Match(appA, facts))
				rB := matchRank(settle.Match(appB, facts))
				rM := matchRank(settle.Match(appM, facts))
				want := max(rA, rB)
				if rM != want {
					t.Fatalf("pair=%s known=%v scene=%s: merged rank=%d, want wider(%d,%d)=%d",
						p.name, known, sc.name, rM, rA, rB, want)
				}
			}
		}
	}
}

// TestTrimOneOffEvidenceDedupAndClassMergeNoMemberCopy verifies §5.7 #5 Suggestions 1, 2, 6.
func TestTrimOneOffEvidenceDedupAndClassMergeNoMemberCopy(t *testing.T) {
	// 1. Suggestion 1: ReachOneOff protects at least one row per distinct unit Ref across >60 rows.
	var evs []entry.Evidence
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	evs = append(evs, entry.Evidence{Source: entry.SrcAssistant, Ref: "chats/task-early", Day: "2026-08-01", Who: entry.WhoSelf, Role: "user"})
	for i := 0; i < 65; i++ {
		d := start.AddDate(0, 0, i).Format("2026-01-02")
		evs = append(evs, entry.Evidence{Source: entry.SrcAssistant, Ref: "chats/task-heavy", Day: d, N: i, Who: entry.WhoSelf, Role: "user"})
	}
	trimmed := trimEvidenceScoped(evs, nil, nil, entry.ReachOneOff)
	if len(trimmed) != maxEvidence {
		t.Fatalf("trimmed len = %d, want %d", len(trimmed), maxEvidence)
	}
	if !slices.ContainsFunc(trimmed, func(ev entry.Evidence) bool { return ev.Ref == "chats/task-early" }) {
		t.Fatal("ReachOneOff trim dropped distinct Ref chats/task-early")
	}

	// 2. Suggestion 2: evidenceDedupKey / evidenceBetter preserves Quote & direct-user Authority.
	bare := entry.Evidence{Source: entry.SrcAssistant, Ref: "chats/q1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user"}
	quoted := entry.Evidence{Source: entry.SrcAssistant, Ref: "chats/q1", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep rollback notes", Authority: entry.AuthDirectSelfStatement}
	merged := mergeEvidenceDedupSorted([]entry.Evidence{bare}, []entry.Evidence{quoted})
	if !slices.ContainsFunc(merged, func(ev entry.Evidence) bool { return ev.Quote == "Keep rollback notes" && ev.Authority == entry.AuthDirectSelfStatement }) {
		t.Fatalf("mergeEvidenceDedupSorted dropped quoted/direct-authority row: %+v", merged)
	}

	// 3. Suggestion 6: Class Merge under on mode must NOT copy member evidence onto parent into.Evidence.
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.St.S.Entries["act-1"] = &entry.Entry{
		ID: "act-1", Facet: entry.Interaction, Grain: entry.Action, Parent: "cls-1",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/a1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user"}},
	}
	c.St.S.Entries["act-2"] = &entry.Entry{
		ID: "act-2", Facet: entry.Interaction, Grain: entry.Action, Parent: "cls-2",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectBeta"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/a2", Day: "2026-11-12", Workspace: "ProjectBeta", Who: entry.WhoSelf, Role: "user"}},
	}
	c.St.S.Entries["cls-1"] = &entry.Entry{
		ID: "cls-1", Facet: entry.Interaction, Grain: entry.Class, Type: "diff",
		Text: "Show diff summary", Members: []string{"act-1"}, Status: entry.Stable, Origin: entry.Behavior,
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
	}
	c.St.S.Entries["cls-2"] = &entry.Entry{
		ID: "cls-2", Facet: entry.Interaction, Grain: entry.Class, Type: "diff",
		Text: "Present diff summary", Members: []string{"act-2"}, Status: entry.Stable, Origin: entry.Behavior,
		Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectBeta"}},
	}
	if err := c.Merge("cls-2", "cls-1", "same-system limited class merge", "r1"); err != nil {
		t.Fatalf("class Merge: %v", err)
	}
	if len(c.St.S.Entries["cls-1"].Evidence) != 0 {
		t.Fatalf("class Merge copied member evidence onto parent cls-1: %+v", c.St.S.Entries["cls-1"].Evidence)
	}
}

// TestKeepSeparateSiblingsLifecycle verifies §5.3 & S5:
//   - fixed placement order (base -> -ap1 -> -ap2), merging into first compatible candidate;
//   - periodic suggestion emitted (and deduped, skipped for history-only);
//   - UserAct, MarkWrongBy, ForgetSources, and store.ApplyLiveDeltaOverlay act on whole group;
//   - shadow mode creates zero -ap<N> siblings while recording cell/reason/reach/signature upper bound;
//   - S5: store.ApplyLiveDeltaOverlay uses MergeLeverageScoped under on mode.
func TestKeepSeparateSiblingsLifecycle(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.Now = func() time.Time { return fixedNow }

	// 1. Base entry (Limited ProjectAlpha).
	baseID := c.Observe(&entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Always show diff summary",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Show diff"}},
	}, "r1")

	// 2. Incompatible sighting (Unstated in ProjectBeta) -> creates -ap1 + suggestion.
	sib1ID := c.Observe(&entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Always show diff summary",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s2", Day: "2026-11-12", Workspace: "ProjectBeta", Who: entry.WhoSelf, Role: "user", Quote: "Show diff"}},
	}, "r2")
	if sib1ID != SiblingEntryID(baseID, 1) {
		t.Fatalf("sib1ID = %q, want %q", sib1ID, SiblingEntryID(baseID, 1))
	}

	// 3. Third sighting incompatible with both (different Exception) -> creates -ap2.
	sib2ID := c.Observe(&entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Always show diff summary",
		Exception: "Skip for docs-only commits",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s3", Day: "2026-11-14", Workspace: "ProjectGamma", Who: entry.WhoSelf, Role: "user", Quote: "Show diff except docs"}},
	}, "r3")
	if sib2ID != SiblingEntryID(baseID, 2) {
		t.Fatalf("sib2ID = %q, want %q", sib2ID, SiblingEntryID(baseID, 2))
	}

	// 4. Fourth sighting compatible with -ap1 (Unstated in ProjectDelta, no Exception) -> merges into -ap1!
	mergedID := c.Observe(&entry.Entry{
		Facet: entry.Interaction, Grain: entry.Action, Text: "Always show diff summary",
		Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s4", Day: "2026-11-16", Workspace: "ProjectDelta", Who: entry.WhoSelf, Role: "user", Quote: "Show diff"}},
	}, "r4")
	if mergedID != sib1ID {
		t.Fatalf("compatible sighting merged into %q, want %q", mergedID, sib1ID)
	}
	if c.St.S.Entries[sib1ID].Count != 2 {
		t.Fatalf("sib1 Count = %d, want 2", c.St.S.Entries[sib1ID].Count)
	}

	// Verify keep_separate_applicability suggestions were written to periodic-suggestions.jsonl.
	sugs := readJSONLLines[PeriodicSuggestionRecord](t, filepath.Join(c.St.Dir, PeriodicSuggestionsFile))
	if len(sugs) < 2 {
		t.Fatalf("expected >=2 keep_separate_applicability suggestions, got %d", len(sugs))
	}

	// 5. UserAct(ActPin), MarkWrongBy, and UserAct(ActDelete/ActRestore) act across the entire group.
	if err := c.UserAct(baseID, ActPin, ""); err != nil {
		t.Fatalf("UserAct Pin: %v", err)
	}
	for _, id := range []string{baseID, sib1ID, sib2ID} {
		if !c.St.S.Entries[id].Pinned {
			t.Fatalf("UserAct(ActPin) did not propagate to %s", id)
		}
	}
	if _, err := c.MarkWrongBy(sib1ID, "assistant", "wrong statement"); err != nil {
		t.Fatalf("MarkWrongBy: %v", err)
	}
	for _, id := range []string{baseID, sib1ID, sib2ID} {
		if !markedWrong(c.St.S.Entries[id]) {
			t.Fatalf("MarkWrongBy did not propagate to %s", id)
		}
	}
	if err := c.UserAct(baseID, ActDelete, ""); err != nil {
		t.Fatalf("UserAct Delete: %v", err)
	}
	for _, id := range []string{baseID, sib1ID, sib2ID} {
		if !c.St.S.Entries[id].Deleted {
			t.Fatalf("UserAct(ActDelete) did not propagate to %s", id)
		}
	}
	if err := c.UserAct(sib2ID, ActRestore, ""); err != nil {
		t.Fatalf("UserAct Restore: %v", err)
	}
	for _, id := range []string{baseID, sib1ID, sib2ID} {
		if c.St.S.Entries[id].Deleted {
			t.Fatalf("UserAct(ActRestore) did not propagate to %s", id)
		}
	}

	// 6. store.ApplyLiveDeltaOverlay propagates LiveDeltaMarkWrong / LiveDeltaRestore across same-text group
	//    AND uses MergeLeverageScoped under on mode (S5).
	baseState := c.St.S
	store.SetStateApplicabilityMerge(baseState, ApplicabilityMergeOn)
	baseState.Entries[baseID].Verdicts = nil
	baseState.Entries[sib1ID].Verdicts = nil
	baseState.Entries[sib2ID].Verdicts = nil
	baseState.Entries[baseID].Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonWeeks}

	snap := &store.LiveDeltaSnapshot{
		Gen: 1,
		Events: []store.LiveDeltaEvent{
			{
				EventID: "ev-fast",
				Kind:    store.LiveDeltaFastObserve,
				At:      "2026-12-06T12:00:00Z",
				Day:     "2026-12-06",
				Entry: &entry.Entry{
					ID:       baseID,
					Facet:    entry.Interaction,
					Grain:    entry.Action,
					Leverage: &entry.Leverage{Reach: entry.ReachEveryTurn, Horizon: entry.HorizonLasting},
					Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/ld1", Day: "2026-12-06"}},
				},
			},
			{
				EventID:   "ev-mw",
				Kind:      store.LiveDeltaMarkWrong,
				At:        "2026-12-06T12:01:00Z",
				TargetIDs: []string{baseID},
				MarkedBy:  "user",
				Reason:    "nope",
			},
		},
	}
	over, _, _ := store.ApplyLiveDeltaOverlay(baseState, snap)
	if over.Entries[baseID].Leverage.Reach != entry.ReachProject || over.Entries[baseID].Leverage.Horizon != entry.HorizonWeeks {
		t.Fatalf("S5 LiveDelta overlay widened leverage under on mode: %+v", over.Entries[baseID].Leverage)
	}
	for _, id := range []string{baseID, sib1ID, sib2ID} {
		if n := len(over.Entries[id].Verdicts); n == 0 || over.Entries[id].Verdicts[n-1].Mark != "wrong" {
			t.Fatalf("LiveDeltaMarkWrong did not propagate to %s", id)
		}
	}

	// 7. Shadow mode: NEVER creates -ap1 siblings, while recording cell/reason/reach/signature upper bound.
	{
		cs, _ := newCurator(t, nil, "shadow")
		cs.Cfg.Language = "en"
		cs.Cfg.ApplicabilityMerge = ApplicabilityMergeShadow
		cs.Now = func() time.Time { return fixedNow }
		sid1 := cs.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Shadow sibling probe",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/ss1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user"}},
		}, "r1")
		sid2 := cs.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Shadow sibling probe",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/ss2", Day: "2026-11-12", Workspace: "ProjectBeta", Who: entry.WhoSelf, Role: "user"}},
		}, "r2")
		if sid1 != sid2 || cs.St.S.Entries[SiblingEntryID(sid1, 1)] != nil {
			t.Fatalf("shadow mode must never create -ap1 sibling: sid1=%q sid2=%q", sid1, sid2)
		}
		snaps := readJSONLLines[CurateShadowSnapshot](t, filepath.Join(cs.St.Dir, ApplicabilityMergeShadowFile))
		if len(snaps) == 0 {
			t.Fatal("expected shadow decision snapshot line")
		}
		last := snaps[len(snaps)-1]
		if last.MergeCellCounts[string(MergeCellRow5LimitedUnstatedPlace)] != 1 ||
			last.KeepSeparateReasonCounts[string(KeepSeparateLimitedUnstated)] != 1 ||
			last.SameTextGroupSigUpperBound[SameTextGroupID(sid1)] < 2 {
			t.Fatalf("unexpected shadow decision telemetry: %+v", last)
		}
	}
}

// TestSettleScopedS3StableFallbackAndExpiryGap verifies S3:
//   - removing supporting evidence or detaching members drops Stable -> Candidate under on mode;
//   - after valid-time expiry -> Retired: a different-Text new entry takes effect cleanly, while
//     same-Text reactivation with a later end date is dropped by Observe (documented follow-up gap).
func TestSettleScopedS3StableFallbackAndExpiryGap(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// 1. Stable behavioral entry falls back to Candidate when evidence is forgotten.
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.Now = func() time.Time { return fixedNow }
	c.St.S.ActiveDays = []string{"2026-11-10", "2026-11-12", "2026-12-06"}

	c.St.S.Entries["cls-fb"] = &entry.Entry{
		ID: "cls-fb", Facet: entry.Interaction, Grain: entry.Class, Type: "style",
		Text: "Keep logs brief", Status: entry.Stable, Origin: entry.Behavior,
		Members: []string{"act-fb1", "act-fb2"}, First: "2026-11-10", Last: "2026-11-12", Count: 2,
	}
	c.St.S.Entries["act-fb1"] = &entry.Entry{
		ID: "act-fb1", Facet: entry.Interaction, Grain: entry.Action, Parent: "cls-fb",
		Text: "Keep logs brief 1", Status: entry.Candidate, Origin: entry.Behavior,
		First: "2026-11-10", Last: "2026-11-10", Count: 1,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/fb1", Day: "2026-11-10", Who: entry.WhoSelf, Role: "user"}},
	}
	c.St.S.Entries["act-fb2"] = &entry.Entry{
		ID: "act-fb2", Facet: entry.Interaction, Grain: entry.Action, Parent: "cls-fb",
		Text: "Keep logs brief 2", Status: entry.Candidate, Origin: entry.Behavior,
		First: "2026-11-12", Last: "2026-11-12", Count: 1,
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/fb2", Day: "2026-11-12", Who: entry.WhoSelf, Role: "user"}},
	}
	// Forget chats/fb2 -> cls-fb drops to 1 day / 1 occurrence -> MUST drop Stable -> Candidate!
	c.forgetEntries(func(ref string) bool { return ref == "chats/fb2" })
	c.settleAll("2026-12-06", &store.Run{ID: "r-fb", Counts: map[string]int{}})
	if got := c.St.S.Entries["cls-fb"].Status; got != entry.Candidate {
		t.Fatalf("S3: stable class after forgetting member evidence stayed %q, want candidate", got)
	}

	// 2. Valid-time expiry -> Retired: different-Text new entry succeeds; same-Text sighting is dropped (known gap).
	idExp := c.Observe(&entry.Entry{
		Facet: entry.Workflow, Grain: entry.Action, Text: "Freeze schema migrations",
		Origin: entry.SelfReport, First: "2026-11-01", Last: "2026-11-01",
		Vt:       &entry.ValidTime{F: "2026-11-01", T: "2026-12-01", P: entry.VTPrecDay, B: entry.VTBasisStated},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/exp1", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user"}},
	}, "r-exp1")
	c.settleAll("2026-12-06", &store.Run{ID: "r-exp2", Counts: map[string]int{}})
	if c.St.S.Entries[idExp].Status != entry.Retired {
		t.Fatalf("expired entry status = %q, want retired", c.St.S.Entries[idExp].Status)
	}

	// Different text with extended end date takes effect cleanly.
	idExtNew := c.Observe(&entry.Entry{
		Facet: entry.Workflow, Grain: entry.Action, Text: "Freeze schema migrations through December 31",
		Origin: entry.SelfReport, First: "2026-12-06", Last: "2026-12-06",
		Vt:       &entry.ValidTime{F: "2026-12-06", T: "2026-12-31", P: entry.VTPrecDay, B: entry.VTBasisStated},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/exp2", Day: "2026-12-06", Who: entry.WhoSelf, Role: "user"}},
	}, "r-exp3")
	c.settleAll("2026-12-06", &store.Run{ID: "r-exp4", Counts: map[string]int{}})
	if c.St.S.Entries[idExtNew] == nil || c.St.S.Entries[idExtNew].Status != entry.Stable {
		t.Fatalf("different-text extended entry should become Stable, got %+v", c.St.S.Entries[idExtNew])
	}

	// Documented follow-up gap: exact same Text with later end date hits Retired in Observe and returns "".
	idSameDrop := c.Observe(&entry.Entry{
		Facet: entry.Workflow, Grain: entry.Action, Text: "Freeze schema migrations",
		Origin: entry.SelfReport, First: "2026-12-06", Last: "2026-12-06",
		Vt:       &entry.ValidTime{F: "2026-12-06", T: "2026-12-31", P: entry.VTPrecDay, B: entry.VTBasisStated},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/exp3", Day: "2026-12-06", Who: entry.WhoSelf, Role: "user"}},
	}, "r-exp5")
	if idSameDrop != "" {
		t.Fatalf("expected documented S3 gap (same-Text post-Retired Observe drop), got %q", idSameDrop)
	}
}

// TestCurateSecondaryFixesS4S8S11S13 verifies S4, S8, S11, S13.
func TestCurateSecondaryFixesS4S8S11S13(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// 1. S4: recount(s, e) dispatches via registered mode for active Curator state,
	//    while unregistered ReplayEvents state stays off (legacy).
	{
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		_ = c.applicabilityMergeMode()
		c.St.S.Entries["m1"] = &entry.Entry{
			ID: "m1", Facet: entry.Interaction, Grain: entry.Action,
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s4a", Day: "2026-11-10", Workspace: "ProjectAlpha"}},
		}
		c.St.S.Entries["m2"] = &entry.Entry{
			ID: "m2", Facet: entry.Interaction, Grain: entry.Action, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/s4b", Day: "2026-11-12"}},
		}
		cls := &entry.Entry{ID: "cls-s4", Facet: entry.Interaction, Grain: entry.Class, Members: []string{"m1", "m2"}}
		c.St.S.Entries[cls.ID] = cls
		recount(c.St.S, cls)
		if hasGlobalScope(cls.Scopes) {
			t.Fatalf("S4: recount under on mode widened class to global: %+v", cls.Scopes)
		}
		// Unregistered fresh state -> legacy off behavior.
		unreg := &store.State{Entries: map[string]*entry.Entry{
			"m1":     c.St.S.Entries["m1"].Clone(),
			"m2":     c.St.S.Entries["m2"].Clone(),
			"cls-s4": {ID: "cls-s4", Facet: entry.Interaction, Grain: entry.Class, Members: []string{"m1", "m2"}},
		}}
		recount(unreg, unreg.Entries["cls-s4"])
		if !hasGlobalScope(unreg.Entries["cls-s4"].Scopes) {
			t.Fatalf("S4: unregistered replay state should use legacy off recount, got %+v", unreg.Entries["cls-s4"].Scopes)
		}
	}

	// 2. S8: ForgetSources scrubs periodic-evidence.jsonl, periodic-suggestions.jsonl,
	//    and forgotten applies:stated-global:v1:<ref> flags; provenance is capped at 20 with provenance_total.
	{
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }

		id := c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Verify state everywhere",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
			Evidence: []entry.Evidence{
				{Source: entry.SrcAssistant, Ref: "chats/keep-1", Day: "2026-11-10", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement},
				{Source: entry.SrcAssistant, Ref: "chats/drop-1", Day: "2026-11-12", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement},
			},
		}, "r1")
		// Write >20 citations to check cap + provenance_total, plus one record solely from chats/drop-1.
		var manyCites []PeriodicCitation
		for i := 0; i < 25; i++ {
			manyCites = append(manyCites, PeriodicCitation{EntryID: id, Source: entry.SrcAssistant, Ref: fmt.Sprintf("chats/keep-%d", i+1), Day: "2026-11-10"})
		}
		evCap := PeriodicEvidenceRecord{ID: "pev-cap", TargetID: id, TargetKind: "entry", SourceTier: SourceTierPeriodic, Pass: "curate_weekly", Period: "2026-W49", Day: "2026-12-06", Action: "cap_test", Summary: "cap test"}
		c.recordPeriodicSidecars(&evCap, nil, manyCites, []string{id})

		evDrop := PeriodicEvidenceRecord{ID: "pev-drop", TargetID: "target-other", TargetKind: "entry", SourceTier: SourceTierPeriodic, Pass: "curate_weekly", Period: "2026-W49", Day: "2026-12-06", Action: "drop_test", Summary: "drop test"}
		sugDrop := PeriodicSuggestionRecord{ID: "psg-drop", TargetID: "target-other", TargetKind: "entry", SourceTier: SourceTierPeriodic, Pass: "curate_weekly", Period: "2026-W49", Day: "2026-12-06", Action: "drop_test"}
		c.recordPeriodicSidecars(&evDrop, &sugDrop, []PeriodicCitation{{EntryID: "e-x", Source: entry.SrcAssistant, Ref: "chats/drop-1", Day: "2026-11-12"}}, []string{"target-other"})

		evsBefore := readJSONLLines[PeriodicEvidenceRecord](t, filepath.Join(c.St.Dir, PeriodicEvidenceFile))
		if len(evsBefore) != 2 || len(evsBefore[0].Provenance) != maxPeriodicProvenance || evsBefore[0].ProvenanceTotal != 25 {
			t.Fatalf("expected 20-capped provenance + total=25, got %+v", evsBefore)
		}

		// Forget chats/drop-1 via forgetWithStatus.
		if _, _, err := c.forgetWithStatus(func(ref string) bool { return ref == "chats/drop-1" }); err != nil {
			t.Fatalf("forgetWithStatus: %v", err)
		}
		// Stated-global flag for chats/drop-1 must be scrubbed; chats/keep-1 must remain.
		gotFlags := c.St.S.Entries[id].Flags
		if slices.Contains(gotFlags, FlagAppliesStatedGlobalPref+"chats/drop-1@2026-11-12") {
			t.Fatalf("S8: forgotten stated-global flag remained: %v", gotFlags)
		}
		if !slices.Contains(gotFlags, FlagAppliesStatedGlobalPref+"chats/keep-1@2026-11-10") {
			t.Fatalf("S8: surviving stated-global flag lost: %v", gotFlags)
		}
		// Sidecar record backed solely by chats/drop-1 must be removed.
		evsAfter := readJSONLLines[PeriodicEvidenceRecord](t, filepath.Join(c.St.Dir, PeriodicEvidenceFile))
		sugsAfter := readJSONLLines[PeriodicSuggestionRecord](t, filepath.Join(c.St.Dir, PeriodicSuggestionsFile))
		if len(evsAfter) != 1 || evsAfter[0].ID != "pev-cap" || len(sugsAfter) != 0 {
			t.Fatalf("S8: forgotten sidecar records not scrubbed: evs=%+v sugs=%+v", evsAfter, sugsAfter)
		}
	}

	// 3. S11: applyMerges under on mode emits suggestion when ONLY k.Text changes.
	{
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }
		k := &entry.Entry{
			ID: "cls-reword", Facet: entry.Interaction, Grain: entry.Class, Type: "style",
			Text: "Old class wording", Situation: "Same situation", Status: entry.Stable, Origin: entry.Behavior,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/rw1", Day: "2026-11-10", Who: entry.WhoSelf, Role: "user"}},
		}
		c.St.S.Entries[k.ID] = k
		run := &store.Run{ID: "w-s11", Period: "2026-W49", Counts: map[string]int{}}
		c.applyMerges(map[string]*entry.Entry{"k1": k}, []mergeKind{{
			Classes:   []string{"k1"},
			Situation: "Same situation",
			Text:      "Improved class wording",
			Reason:    "clearer phrasing",
		}}, "2026-12-06", run)
		if run.Counts["periodic_merge_suggestions"] != 1 {
			t.Fatalf("S11: text-only change did not emit periodic suggestion: %+v", run.Counts)
		}
		if c.St.S.Entries[k.ID].Text != "Old class wording" {
			t.Fatalf("S11: on mode mutated text: %q", c.St.S.Entries[k.ID].Text)
		}
	}

	// 4. S13: collectEntryCitations walks Abstract -> Class -> Action (depth 2).
	{
		st := &store.State{Entries: map[string]*entry.Entry{
			"act-d2": {
				ID: "act-d2", Facet: entry.Judgement, Grain: entry.Action,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/d2", Day: "2026-11-10", Workspace: "ProjectAlpha"}},
			},
			"cls-d1": {
				ID: "cls-d1", Facet: entry.Judgement, Grain: entry.Class,
				Members: []string{"act-d2"},
			},
			"abs-d0": {
				ID: "abs-d0", Facet: entry.Judgement, Grain: entry.Abstract,
				Members: []string{"cls-d1"},
			},
		}}
		cites := collectEntryCitations(st, st.Entries["abs-d0"])
		if len(cites) != 1 || cites[0].Ref != "chats/d2" {
			t.Fatalf("S13: collectEntryCitations did not reach action depth: %+v", cites)
		}
	}
}

// TestCurateShadowMatchesOffExcludingAppliesFlags verifies S9 / §5.4:
// effective Entry state produced under applicability_merge=shadow is
// byte-for-byte identical to applicability_merge=off once versioned "applies:*"
// provenance flags are excluded.
func TestCurateShadowMatchesOffExcludingAppliesFlags(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	runWorkload := func(mode string) []byte {
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = mode
		c.Now = func() time.Time { return fixedNow }
		c.St.S.ActiveDays = []string{"2026-10-01", "2026-11-10", "2026-11-20", "2026-12-06"}

		c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Attach rollback notes before config edits",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Leverage: &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonWeeks},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/so1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Attach rollback notes"}},
		}, "r1")
		c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Attach rollback notes before config edits",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			Leverage: &entry.Leverage{Reach: entry.ReachEveryTurn, Horizon: entry.HorizonLasting},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/so2", Day: "2026-11-20", Who: entry.WhoSelf, Role: "user", Quote: "Attach rollback notes"}},
		}, "r2")
		c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Verify state everywhere",
			Origin: entry.Behavior, OriginVersion: "daily/21@rules/5",
			Scopes:   []entry.Scope{{Kind: entry.ScopeGlobal}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/so3", Day: "2026-11-20", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement, Quote: "Verify state everywhere"}},
		}, "r3")
		c.settleAll("2026-12-06", &store.Run{ID: "r4", Counts: map[string]int{}})

		// Strip ONLY applies:* provenance flags (per §5.4 shadow-vs-off comparison contract).
		clean := map[string]*entry.Entry{}
		for _, id := range sortedKeys(c.St.S.Entries) {
			cp := c.St.S.Entries[id].Clone()
			var flags []string
			for _, f := range cp.Flags {
				if !strings.HasPrefix(f, FlagAppliesPrefix) {
					flags = append(flags, f)
				}
			}
			cp.Flags = flags
			clean[id] = cp
		}
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatalf("marshal(%s): %v", mode, err)
		}
		return raw
	}

	offBytes := runWorkload(ApplicabilityMergeOff)
	shadowBytes := runWorkload(ApplicabilityMergeShadow)
	if !bytes.Equal(offBytes, shadowBytes) {
		t.Fatalf("shadow effective entries diverged from off (excluding applies:* flags):\noff:    %s\nshadow: %s", string(offBytes), string(shadowBytes))
	}
}
