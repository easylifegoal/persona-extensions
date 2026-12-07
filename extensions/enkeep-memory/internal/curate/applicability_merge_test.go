package curate

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func readJSONLLines[T any](t *testing.T, path string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var v T
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return out
}

func assertMode0600(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s perm = %#o, want 0600", path, perm)
	}
}

func TestApplicabilityMergeSwitchResolution(t *testing.T) {
	t.Setenv(ApplicabilityMergeEnv, "")
	if got := Defaults().ApplicabilityMergeMode(); got != ApplicabilityMergeOff {
		t.Fatalf("default mode = %q, want off", got)
	}
	cfg := Defaults()
	cfg.ApplicabilityMerge = "unknown-mode"
	if got := cfg.ApplicabilityMergeMode(); got != ApplicabilityMergeOff {
		t.Fatalf("unknown mode = %q, want off", got)
	}
	cfg.ApplicabilityMerge = "shadow"
	if got := cfg.ApplicabilityMergeMode(); got != ApplicabilityMergeShadow {
		t.Fatalf("shadow mode = %q, want shadow", got)
	}
	t.Setenv(ApplicabilityMergeEnv, "on")
	if got := cfg.ApplicabilityMergeMode(); got != ApplicabilityMergeOn {
		t.Fatalf("env override = %q, want on", got)
	}
}

func TestApplicabilityMergeScopeAndSettleE1(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	seedWS := func(id, ws string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Keep handbook notes in " + ws, Status: entry.Stable, Origin: entry.Seed,
			Seed:   &entry.SeedInfo{Source: "archive", ID: "S-" + id, Kind: "rule"},
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: ws}},
			First:  "2026-11-01", Last: "2026-11-01", Count: 1,
			Evidence: []entry.Evidence{{Source: "seed", Ref: "seed/archive/S-" + id, Day: "2026-11-01", Workspace: ws, Quote: "Keep handbook notes"}},
		}
	}
	defaultedGlobal := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Keep handbook notes", Status: entry.Candidate, Origin: entry.Behavior,
			OriginVersion: "daily/21@ruleset",
			Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true,
			First: "2026-12-01", Last: "2026-12-01", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/" + id, Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep handbook notes"}},
		}
	}
	legacyBehaviorGlobal := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Keep handbook notes", Status: entry.Candidate, Origin: entry.Behavior,
			OriginVersion: "daily/20@ruleset",
			Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
			First: "2026-10-01", Last: "2026-10-01", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/" + id, Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Keep handbook notes"}},
		}
	}
	historyGlobal := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Keep handbook notes", Status: entry.Candidate, Origin: entry.Behavior,
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
			First: "2024-05-10", Last: "2024-05-10", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/" + id, Day: "2024-05-10", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user", Quote: "Keep handbook notes"}},
		}
	}
	explicitGlobal := func(id string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Verify state everywhere before reporting", Status: entry.Stable, Origin: entry.Behavior,
			OriginVersion: "daily/21@ruleset",
			Scopes:        []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: false,
			Flags: []string{FlagAppliesStatedGlobalPref + "chats/" + id + "@2026-12-02"},
			First: "2026-12-02", Last: "2026-12-02", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/" + id, Day: "2026-12-02", Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman, Authority: entry.AuthDirectSelfStatement, Quote: "Everywhere, verify state before reporting"}},
		}
	}

	mergeInOn := func(into, from *entry.Entry) *entry.Entry {
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }
		c.St.S.Entries[into.ID] = into
		c.St.S.Entries[from.ID] = from
		if err := c.Merge(from.ID, into.ID, "synthetic merge", "run-on"); err != nil {
			t.Fatalf("Merge(%s -> %s): %v", from.ID, into.ID, err)
		}
		return c.St.S.Entries[into.ID]
	}

	behaviorWS := func(id, ws string) *entry.Entry {
		return &entry.Entry{
			ID: id, Facet: entry.Interaction, Grain: entry.Action,
			Text: "Keep handbook notes in " + ws, Status: entry.Stable, Origin: entry.Behavior,
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: ws}},
			First:  "2026-11-01", Last: "2026-11-01", Count: 1,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/" + id, Day: "2026-11-01", Workspace: ws, Who: entry.WhoSelf, Role: "user", Quote: "Keep handbook notes"}},
		}
	}

	// 1. Seed/behavior workspace + defaulted global (both merge orders) -> keeps workspace, E1 Place != TriUnlimited.
	for _, tc := range []struct {
		name       string
		into, from *entry.Entry
	}{
		{"seed_then_defaulted", seedWS("a1", "WorkspaceAlpha"), defaultedGlobal("b1")},
		{"defaulted_then_behavior_ws", defaultedGlobal("b2"), behaviorWS("a2", "WorkspaceAlpha")},
	} {
		got := mergeInOn(tc.into, tc.from)
		if hasGlobalScope(got.Scopes) {
			t.Fatalf("%s: defaulted global must not turn workspace entry global: %+v", tc.name, got.Scopes)
		}
		if len(got.Scopes) != 1 || got.Scopes[0].Kind != entry.ScopeProject || got.Scopes[0].Name != "WorkspaceAlpha" {
			t.Fatalf("%s: scopes = %+v, want [project:WorkspaceAlpha]", tc.name, got.Scopes)
		}
		app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, []string{"WorkspaceAlpha"}))
		if app.Place.Value == settle.TriUnlimited {
			t.Fatalf("%s: E1 Place.Value = %q, must not be unlimited", tc.name, app.Place.Value)
		}
	}
	// Verify accumulateScopesScoped directly is order-independent even for seed + defaulted.
	if s1, d1 := accumulateScopesScoped(scopePartyOf(seedWS("p1", "WorkspaceAlpha")), scopePartyOf(defaultedGlobal("p2"))); hasGlobalScope(s1) || d1 {
		t.Fatalf("seed+defaulted accumulateScopesScoped = (%+v, %v)", s1, d1)
	}
	if s2, d2 := accumulateScopesScoped(scopePartyOf(defaultedGlobal("p3")), scopePartyOf(seedWS("p4", "WorkspaceAlpha"))); hasGlobalScope(s2) || d2 {
		t.Fatalf("defaulted+seed accumulateScopesScoped = (%+v, %v)", s2, d2)
	}

	// 2. Seed workspace + pre-daily/21 behavior global -> keeps workspace, E1 Place != TriUnlimited;
	//    and standalone legacy behavior global keeps ScopeDefaulted=false while E1 reads TriUnstated.
	{
		got := mergeInOn(seedWS("a3", "WorkspaceBeta"), legacyBehaviorGlobal("b3"))
		if hasGlobalScope(got.Scopes) {
			t.Fatalf("legacy behavior global swallowed workspace: %+v", got.Scopes)
		}
		app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, []string{"WorkspaceBeta"}))
		if app.Place.Value == settle.TriUnlimited {
			t.Fatalf("legacy behavior global merge produced TriUnlimited: %+v", app.Place)
		}

		alone := legacyBehaviorGlobal("b3-alone")
		if alone.ScopeDefaulted {
			t.Fatalf("legacy behavior global ScopeDefaulted must stay false")
		}
		appAlone := settle.ComputeApplicability(settle.ApplicabilityFromEntry(alone, EntryLegacyDefaultGlobal(alone), nil, nil))
		if appAlone.Place.Value != settle.TriUnstated {
			t.Fatalf("legacy behavior global alone E1 Place = %q, want unstated", appAlone.Place.Value)
		}
	}

	// 3. Seed workspace + history-era global -> keeps workspace, E1 Place != TriUnlimited.
	{
		got := mergeInOn(seedWS("a4", "WorkspaceBeta"), historyGlobal("b4"))
		if hasGlobalScope(got.Scopes) {
			t.Fatalf("history global swallowed workspace: %+v", got.Scopes)
		}
		app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, []string{"WorkspaceBeta"}))
		if app.Place.Value == settle.TriUnlimited {
			t.Fatalf("history global merge produced TriUnlimited: %+v", app.Place)
		}
	}

	// 4. Concrete workspace + direct-user explicit global (both orders) -> keeps BOTH scopes AND E1 Place == TriUnlimited.
	for _, tc := range []struct {
		name       string
		into, from *entry.Entry
	}{
		{"seed_then_explicit", seedWS("a5", "ProjectAlpha"), explicitGlobal("b5")},
		{"explicit_then_behavior_ws", explicitGlobal("b6"), behaviorWS("a6", "ProjectAlpha")},
	} {
		got := mergeInOn(tc.into, tc.from)
		if !hasGlobalScope(got.Scopes) || !hasConcreteScope(got.Scopes) {
			t.Fatalf("%s: expected union preserving both global and concrete scope, got %+v", tc.name, got.Scopes)
		}
		if got.ScopeDefaulted {
			t.Fatalf("%s: explicit global merge must have ScopeDefaulted=false", tc.name)
		}
		app := settle.ComputeApplicability(settle.ApplicabilityFromEntry(got, EntryLegacyDefaultGlobal(got), nil, []string{"ProjectAlpha"}))
		if app.Place.Value != settle.TriUnlimited {
			t.Fatalf("%s: E1 Place.Value = %q, want unlimited", tc.name, app.Place.Value)
		}
	}

	// 5. Observe repeated sighting: workspace + defaulted global keeps workspace.
	{
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }
		id1 := c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Attach rollback steps before config edits",
			Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "WorkspaceAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/obs-1", Day: "2026-11-10", Workspace: "WorkspaceAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Attach rollback steps"}},
		}, "run-obs-1")
		id2 := c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Attach rollback steps before config edits",
			Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true, OriginVersion: "daily/21@ruleset",
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/obs-2", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Attach rollback steps"}},
		}, "run-obs-2")
		if id1 != id2 {
			t.Fatalf("Observe IDs differed: %q vs %q", id1, id2)
		}
		got := c.St.S.Entries[id1]
		if hasGlobalScope(got.Scopes) || len(got.Scopes) != 1 || got.Scopes[0].Name != "WorkspaceAlpha" {
			t.Fatalf("Observe on mode scopes = %+v, want [project:WorkspaceAlpha]", got.Scopes)
		}
	}
}

func TestApplicabilityMergeLeverageOrderInObserve(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	runOrder := func(firstLev, secondLev *entry.Leverage) *entry.Leverage {
		c, _ := newCurator(t, nil, "shadow")
		c.Cfg.Language = "en"
		c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
		c.Now = func() time.Time { return fixedNow }
		id := c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Check rollout state first",
			Leverage: firstLev,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/lo-1", Day: "2026-11-10", Who: entry.WhoSelf, Role: "user", Quote: "Check rollout state first"}},
		}, "r1")
		c.Observe(&entry.Entry{
			Facet: entry.Interaction, Grain: entry.Action, Text: "Check rollout state first",
			Leverage: secondLev,
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/lo-2", Day: "2026-11-15", Who: entry.WhoSelf, Role: "user", Quote: "Check rollout state first"}},
		}, "r2")
		return c.St.S.Entries[id].Leverage
	}

	// Empty on one side yields identical result regardless of arrival order.
	a := runOrder(&entry.Leverage{Reach: entry.ReachProject}, &entry.Leverage{Horizon: entry.HorizonWeeks})
	b := runOrder(&entry.Leverage{Horizon: entry.HorizonWeeks}, &entry.Leverage{Reach: entry.ReachProject})
	if a.Reach != b.Reach || a.Horizon != b.Horizon || a.Reach != entry.ReachProject || a.Horizon != entry.HorizonWeeks {
		t.Fatalf("empty-fill order mismatch: a=%+v b=%+v", a, b)
	}

	// Conflicting non-empty values keep the existing (chronologically first) reading without widening or narrowing.
	firstNarrow := runOrder(
		&entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonWeeks},
		&entry.Leverage{Reach: entry.ReachCrossProject, Horizon: entry.HorizonLasting},
	)
	if firstNarrow.Reach != entry.ReachProject || firstNarrow.Horizon != entry.HorizonWeeks {
		t.Fatalf("narrow-first widened: got %+v", firstNarrow)
	}
	firstWide := runOrder(
		&entry.Leverage{Reach: entry.ReachCrossProject, Horizon: entry.HorizonLasting},
		&entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonWeeks},
	)
	if firstWide.Reach != entry.ReachCrossProject || firstWide.Horizon != entry.HorizonLasting {
		t.Fatalf("wide-first narrowed: got %+v", firstWide)
	}
}

func TestApplicabilityMergeWeeklyNonMutatingSidecarsAndHistory(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	c, _ := newCurator(t, applicabilityBaselineStubModel{}, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	c.Now = func() time.Time { return fixedNow }
	c.St.S.ActiveDays = []string{"2026-11-10", "2026-11-20", "2026-12-01", "2026-12-06"}

	c.St.S.Entries["cls-m1"] = &entry.Entry{
		ID: "cls-m1", Facet: entry.Interaction, Grain: entry.Class, Type: "merge_check",
		Text: "Check rollback notes before merging in ProjectAlpha", Situation: "Merging in ProjectAlpha",
		Status: entry.Stable, Origin: entry.Behavior, Count: 3, First: "2026-11-10", Last: "2026-12-01",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/w1", Day: "2026-11-10", Workspace: "ProjectAlpha", Who: entry.WhoSelf, Role: "user", Quote: "Check rollback notes before merging"}},
	}
	c.St.S.Entries["cls-m2"] = &entry.Entry{
		ID: "cls-m2", Facet: entry.Interaction, Grain: entry.Class, Type: "merge_check",
		Text: "Confirm rollback notes prior to merge", Situation: "Prior to code merge",
		Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2026-11-20", Last: "2026-12-01",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, ScopeDefaulted: true, OriginVersion: "daily/21@ruleset",
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/w2", Day: "2026-11-20", Who: entry.WhoSelf, Role: "user", Quote: "Confirm rollback notes prior to merge"}},
	}
	// History-only classes under Workflow facet: must emit evidence but ZERO suggestions.
	c.St.S.Entries["cls-h1"] = &entry.Entry{
		ID: "cls-h1", Facet: entry.Workflow, Grain: entry.Class, Type: "hist_check",
		Text: "Archive old release notes in ProjectLegacy", Situation: "Legacy release",
		Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2024-03-01", Last: "2024-03-05",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectLegacy"}},
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/h1", Day: "2024-03-01", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user", Quote: "Archive old release notes"}},
	}
	c.St.S.Entries["cls-h2"] = &entry.Entry{
		ID: "cls-h2", Facet: entry.Workflow, Grain: entry.Class, Type: "hist_check",
		Text: "Store legacy release notes after deploy", Situation: "Legacy deploy",
		Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2024-03-02", Last: "2024-03-06",
		Scopes:   []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectLegacy"}},
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/h2", Day: "2024-03-02", Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user", Quote: "Store legacy release notes"}},
	}
	// Three Judgement classes + existing abstract.
	for _, e := range []*entry.Entry{
		{
			ID: "cls-a1", Facet: entry.Judgement, Grain: entry.Class, Type: "release",
			Text: "Run a narrow pilot before full rollout", Situation: "Release planning", Choice: "Start with a pilot",
			Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2026-11-10", Last: "2026-11-20",
			ActiveDays: []string{"2026-11-10", "2026-11-20"}, Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/a1", Day: "2026-11-10", Who: entry.WhoSelf, Role: "user", Quote: "Run a narrow pilot first"}},
		},
		{
			ID: "cls-a2", Facet: entry.Judgement, Grain: entry.Class, Type: "release",
			Text: "Verify staging telemetry before wide deployment", Situation: "Release verification", Choice: "Check staging metrics",
			Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2026-11-10", Last: "2026-11-20",
			ActiveDays: []string{"2026-11-10", "2026-11-20"}, Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectBeta"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/a2", Day: "2026-11-20", Who: entry.WhoSelf, Role: "user", Quote: "Check staging metrics first"}},
		},
		{
			ID: "cls-a3", Facet: entry.Judgement, Grain: entry.Class, Type: "config",
			Text: "Stage configuration changes on one node first", Situation: "Config updates", Choice: "Canary one node",
			Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2026-11-20", Last: "2026-12-01",
			ActiveDays: []string{"2026-11-20", "2026-12-01"}, Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/a3", Day: "2026-12-01", Who: entry.WhoSelf, Role: "user", Quote: "Canary one node first"}},
		},
		{
			ID: "abs-existing", Facet: entry.Judgement, Grain: entry.Abstract,
			Text: "Prefer reversible validation steps before broad rollout", Default: "Apply changes everywhere immediately",
			Situations: []string{"release_planning"}, Status: entry.Stable, Origin: entry.Behavior,
			Members: []string{"cls-a1"}, First: "2026-11-10", Last: "2026-11-20",
			Scopes: []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
		},
	} {
		c.St.S.Entries[e.ID] = e
	}

	beforeJSON, _ := json.Marshal(c.St.S.Entries)
	beforeProps := len(c.St.S.Proposals)

	run := &store.Run{ID: "weekly-2026-W49", Kind: "weekly", Period: "2026-W49", Counts: map[string]int{}}
	if err := c.runMergeClasses(context.Background(), applicabilityBaselineStubModel{}, "2026-12-06", run, nil, false); err != nil {
		t.Fatalf("runMergeClasses: %v", err)
	}
	if err := c.runLiftAbstracts(context.Background(), applicabilityBaselineStubModel{}, "2026-12-06", run, nil, false); err != nil {
		t.Fatalf("runLiftAbstracts: %v", err)
	}
	if err := c.runReviewImpact(context.Background(), applicabilityBaselineStubModel{}, "2026-12-06", run, nil, false); err != nil {
		t.Fatalf("runReviewImpact: %v", err)
	}

	afterJSON, _ := json.Marshal(c.St.S.Entries)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("weekly pass mutated existing entries under applicability_merge=on")
	}
	if len(c.St.S.Proposals) != beforeProps {
		t.Fatalf("weekly pass wrote state.Proposals under applicability_merge=on: %d -> %d", beforeProps, len(c.St.S.Proposals))
	}

	evPath := filepath.Join(c.St.Dir, PeriodicEvidenceFile)
	sugPath := filepath.Join(c.St.Dir, PeriodicSuggestionsFile)
	assertMode0600(t, evPath)
	assertMode0600(t, sugPath)

	evs := readJSONLLines[PeriodicEvidenceRecord](t, evPath)
	sugs := readJSONLLines[PeriodicSuggestionRecord](t, sugPath)
	if len(evs) == 0 {
		t.Fatal("expected periodic-evidence.jsonl records")
	}
	if len(sugs) == 0 {
		t.Fatal("expected periodic-suggestions.jsonl records")
	}
	sawHistoryEvidence := false
	for _, ev := range evs {
		if ev.SourceTier != SourceTierPeriodic || ev.Period != "2026-W49" || ev.Day != "2026-12-06" || ev.TargetID == "" {
			t.Fatalf("incomplete periodic evidence record: %+v", ev)
		}
		if ev.TargetID == "cls-h1" || ev.TargetID == "cls-h2" {
			sawHistoryEvidence = true
		}
	}
	if !sawHistoryEvidence {
		t.Fatal("expected history-only classes to still emit provenance evidence")
	}
	for _, sg := range sugs {
		if sg.SourceTier != SourceTierPeriodic || sg.Period != "2026-W49" || sg.Day != "2026-12-06" || sg.Action == "" || sg.TargetID == "" {
			t.Fatalf("incomplete periodic suggestion record: %+v", sg)
		}
		if sg.TargetID == "cls-h1" || sg.TargetID == "cls-h2" {
			t.Fatalf("history-only entry must never generate suggestions: %+v", sg)
		}
	}

	// Rollback to off must retain sidecar files untouched.
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOff
	if _, err := os.Stat(evPath); err != nil {
		t.Fatalf("evidence sidecar lost after rollback to off: %v", err)
	}
	if _, err := os.Stat(sugPath); err != nil {
		t.Fatalf("suggestions sidecar lost after rollback to off: %v", err)
	}
}

func TestApplicabilityMergeThresholdsAndShadowReport(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var activeDays []string
	startDay := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		activeDays = append(activeDays, startDay.AddDate(0, 0, i).Format("2006-01-02"))
	}
	activeDays = append(activeDays, "2026-12-06")

	makeState := func() *store.State {
		st := &store.State{ActiveDays: slices.Clone(activeDays), Entries: map[string]*entry.Entry{}}
		entries := []*entry.Entry{
			{
				ID: "th-guard-exp", Facet: entry.Interaction, Grain: entry.Action, Type: "guardrail",
				Text: "Freeze billing scripts during November", Status: entry.Stable,
				Origin: entry.Behavior, Clock: entry.ClockGuardrail, GuardrailExempt: true,
				First: "2026-11-01", Last: "2026-11-05", Count: 2,
				Vt:       &entry.ValidTime{F: "2026-11-01", T: "2026-12-01", P: entry.VTPrecDay, B: entry.VTBasisStated},
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/t1", Day: "2026-11-01", Who: entry.WhoSelf, Role: "user", Quote: "Freeze until Dec 1"}},
			},
			{
				ID: "th-guard-open", Facet: entry.Interaction, Grain: entry.Action, Type: "guardrail",
				Text: "Never fabricate citations", Status: entry.Stable,
				Origin: entry.Behavior, Clock: entry.ClockGuardrail, GuardrailExempt: true,
				First: "2026-05-05", Last: "2026-05-05", Count: 1,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/t2", Day: "2026-05-05", Who: entry.WhoSelf, Role: "user", Authority: entry.AuthDirectSelfStatement, Quote: "Never fabricate citations"}},
			},
			{
				ID: "th-ephem-quiet", Facet: entry.Workflow, Grain: entry.Action, Type: "task_note",
				Text: "Check staging queue twice daily", Status: entry.Stable,
				Origin: entry.Behavior, Clock: entry.ClockEphemeral, MemoryClass: entry.ClassEphemeral,
				First: "2026-10-01", Last: "2026-10-01", Count: 3,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/t3", Day: "2026-10-01", Who: entry.WhoSelf, Role: "user", Quote: "Check staging queue"}},
			},
			{
				ID: "th-seed-recent", Facet: entry.Persona, Grain: entry.Action, Type: "focus",
				Text: "Ramping on distributed tracing", Status: entry.Stable,
				Origin: entry.Seed, TrustLevel: entry.SeedTrustUserConfirmed,
				Seed:  &entry.SeedInfo{Source: "archive", ID: "S-40", Confirmed: "2026-05-10", Expiring: "recent"},
				First: "2026-05-10", Last: "2026-05-10", Count: 1,
			},
			{
				ID: "th-future-vt", Facet: entry.Interaction, Grain: entry.Action, Type: "rule",
				Text: "Use v2 release checklist starting Dec 20", Status: entry.Candidate,
				Origin: entry.SelfReport, First: "2026-12-01", Last: "2026-12-01", Count: 1,
				Vt: &entry.ValidTime{F: "2026-12-20", P: entry.VTPrecDay, B: entry.VTBasisStated},
			},
			{
				ID: "th-workflow-exp", Facet: entry.Workflow, Grain: entry.Action, Type: "process",
				Text: "Freeze schema migrations until Dec 1", Status: entry.Stable,
				Origin: entry.SelfReport, First: "2026-11-01", Last: "2026-11-01", Count: 1,
				Vt: &entry.ValidTime{F: "2026-11-01", T: "2026-12-01", P: entry.VTPrecDay, B: entry.VTBasisStated},
			},
			{
				ID: "th-validto-exp", Facet: entry.Workflow, Grain: entry.Action, Type: "process",
				Text: "Legacy ValidTo migration freeze until Dec 1", Status: entry.Stable,
				Origin: entry.SelfReport, First: "2026-11-01", Last: "2026-11-01", Count: 1,
				ValidFrom: "2026-11-01", ValidTo: "2026-12-01",
			},
			{
				ID: "th-long-rule", Facet: entry.Interaction, Grain: entry.Action, Type: "rule",
				Text: "Present rollback summary before config edits", Status: entry.Stable,
				Origin: entry.Behavior, Kind: entry.KindRule,
				First: "2026-05-05", Last: "2026-05-10", Count: 3,
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/t7", Day: "2026-05-10", Who: entry.WhoSelf, Role: "user", Quote: "Present rollback summary"}},
			},
		}
		for _, e := range entries {
			st.Entries[e.ID] = e
		}
		return st
	}

	st := makeState()
	checkOn := func(id string, want entry.Status) {
		t.Helper()
		e := st.Entries[id]
		dec, _ := SettleWithMode(st, e, tally(st, e), "2026-12-06", ApplicabilityMergeOn)
		if dec.Status != want {
			t.Fatalf("%s on mode = %q (%s), want %q", id, dec.Status, dec.Why, want)
		}
	}
	checkOn("th-guard-exp", entry.Retired)
	checkOn("th-workflow-exp", entry.Retired)
	checkOn("th-validto-exp", entry.Retired)
	checkOn("th-future-vt", entry.Candidate)
	checkOn("th-guard-open", entry.Stable)
	checkOn("th-ephem-quiet", entry.Stable)
	checkOn("th-seed-recent", entry.Stable)
	checkOn("th-long-rule", entry.Stable)

	// Long-term rule count without explicit end under on >= off.
	noEndIDs := []string{"th-guard-open", "th-ephem-quiet", "th-seed-recent", "th-long-rule"}
	stableOff, stableOn := 0, 0
	for _, id := range noEndIDs {
		e := st.Entries[id]
		if d, _ := SettleWithMode(st, e, tally(st, e), "2026-12-06", ApplicabilityMergeOff); d.Status == entry.Stable {
			stableOff++
		}
		if d, _ := SettleWithMode(st, e, tally(st, e), "2026-12-06", ApplicabilityMergeOn); d.Status == entry.Stable {
			stableOn++
		}
	}
	if stableOn < stableOff {
		t.Fatalf("stable count on (%d) < off (%d)", stableOn, stableOff)
	}

	// Shadow mode: keeps legacy effective AND records per-category quiet-dormancy prevented counts.
	c, _ := newCurator(t, nil, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeShadow
	c.Now = func() time.Time { return fixedNow }
	c.St.S = makeState()
	run := &store.Run{ID: "daily-shadow", Counts: map[string]int{}}
	c.settleAll("2026-12-06", run)

	if c.St.S.Entries["th-ephem-quiet"].Status != entry.Dormant {
		t.Fatalf("shadow mode must keep legacy Dormant effective, got %q", c.St.S.Entries["th-ephem-quiet"].Status)
	}
	if c.St.S.Entries["th-seed-recent"].Status != entry.Dormant {
		t.Fatalf("shadow mode must keep legacy seed Dormant effective, got %q", c.St.S.Entries["th-seed-recent"].Status)
	}
	shadowPath := filepath.Join(c.St.Dir, ApplicabilityMergeShadowFile)
	assertMode0600(t, shadowPath)
	raw, err := os.ReadFile(shadowPath)
	if err != nil {
		t.Fatalf("read shadow report: %v", err)
	}
	var root struct {
		Curate CurateShadowDiff `json:"curate"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal shadow report: %v", err)
	}
	if root.Curate.QuietDormancyPreventedTotal < 2 {
		t.Fatalf("expected quiet_dormancy_prevented_total >= 2, got %+v", root.Curate)
	}
	if root.Curate.QuietDormancyPreventedByCategory["ephemeral_30d"] != 1 {
		t.Fatalf("expected ephemeral_30d=1, got %+v", root.Curate.QuietDormancyPreventedByCategory)
	}
	if root.Curate.QuietDormancyPreventedByCategory["seed_recent"] != 1 {
		t.Fatalf("expected seed_recent=1, got %+v", root.Curate.QuietDormancyPreventedByCategory)
	}
	if root.Curate.ExplicitEndRetiredAdded < 2 || root.Curate.FutureStartKeptCandidate < 1 {
		t.Fatalf("expected explicit_end_retired_added>=2 and future_start_kept_candidate>=1, got %+v", root.Curate)
	}
}

func TestApplicabilityMergeLegacyStateRoundTripAndNoEveryTurn(t *testing.T) {
	// 1. Legacy state.json without any new fields loads and saves cleanly under off/on.
	legacyJSON := `{"version":2,"entries":{"e-old":{"id":"e-old","facet":"interaction","grain":"action","text":"Verify state first","status":"stable","origin":"behavior","scopes":[{"kind":"project","name":"ProjectAlpha"}],"first":"2026-10-01","last":"2026-10-01","count":1}}}`
	var st store.State
	if err := json.Unmarshal([]byte(legacyJSON), &st); err != nil {
		t.Fatalf("unmarshal legacy state: %v", err)
	}
	reEncoded, err := json.Marshal(&st)
	if err != nil {
		t.Fatalf("marshal legacy state: %v", err)
	}
	if !strings.Contains(string(reEncoded), `"ProjectAlpha"`) || strings.Contains(string(reEncoded), `"applicability_merge"`) {
		t.Fatalf("unexpected legacy state round-trip: %s", string(reEncoded))
	}

	// 2. Old Config JSON without applicability_merge defaults cleanly to off.
	cfg, err := ParseConfig(json.RawMessage(`{"language":"en"}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	t.Setenv(ApplicabilityMergeEnv, "")
	if cfg.ApplicabilityMergeMode() != ApplicabilityMergeOff {
		t.Fatalf("legacy config mode = %q, want off", cfg.ApplicabilityMergeMode())
	}

	// 3. Abstract proposals constructed under applicability_merge=on never hardcode Impact{Moment:"every_turn"}.
	c, _ := newCurator(t, applicabilityBaselineStubModel{}, "shadow")
	c.Cfg.Language = "en"
	c.Cfg.ApplicabilityMerge = ApplicabilityMergeOn
	for _, id := range []string{"c1", "c2", "c3"} {
		c.St.S.Entries[id] = &entry.Entry{
			ID: id, Facet: entry.Judgement, Grain: entry.Class, Type: "release",
			Text: "Pilot small changes first " + id, Situation: "Rollout " + id, Choice: "Pilot first",
			Status: entry.Stable, Origin: entry.Behavior, Count: 2, First: "2026-11-10", Last: "2026-11-20",
			ActiveDays: []string{"2026-11-10", "2026-11-20"},
			Scopes:     []entry.Scope{{Kind: entry.ScopeProject, Name: "ProjectAlpha"}},
			Evidence:   []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/" + id, Day: "2026-11-10", Who: entry.WhoSelf, Role: "user", Quote: "Pilot small changes first"}},
		}
	}
	run := &store.Run{ID: "w-abs", Kind: "weekly", Period: "2026-W49", Counts: map[string]int{}}
	if err := c.runLiftAbstracts(context.Background(), applicabilityBaselineStubModel{}, "2026-12-06", run, nil, false); err != nil {
		t.Fatalf("runLiftAbstracts on: %v", err)
	}
	for _, e := range c.St.S.Entries {
		if e.Impact.Moment == "every_turn" {
			t.Fatalf("unexpected every_turn impact on %s under applicability_merge=on", e.ID)
		}
	}
}
