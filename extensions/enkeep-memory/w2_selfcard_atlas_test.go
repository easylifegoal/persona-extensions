package main

// End-to-end tests for the WP-2 Wave-2 consumption package:
//   - the exit-gate CLI compiles the real state -> W2 surface and passes on
//     synthetic sanitized fixtures, and returns the sentinel failure error
//     (non-zero exit in main) when a hard check fails;
//   - selfcard_atlas=false keeps the memory.entries surface free of W2 rows
//     (zero behavior change);
//   - selfcard_atlas=true emits the frozen surface, reuses it across same-day
//     minor state changes (publish count stays 1), and breaks the freeze on a
//     C1 correction event with the new value reaching the self card;
//   - the config resolver and the embedded manifest declare the switch default
//     off with the documented environment override.
//
// All fixtures are synthetic English placeholder data; no real names, hosts or
// paths appear.

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// w2CLIStateDir writes a synthetic two-slot core state into a fresh temp state
// directory and returns it. When withQual is false the slot entries carry no
// caliber qualifier, which makes WP-2.4 check 4 fail.
func w2CLIStateDir(t *testing.T, withQual bool) string {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	qual := "synthetic self-reported caliber"
	if !withQual {
		qual = ""
	}
	st.S.Entries = map[string]*entry.Entry{
		"e-name": {
			ID: "e-name", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "My name is Theta Fixturely", Target: "Theta Fixturely", Qual: qual,
			Flags: []string{"slot:identity.name"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-name", Day: "2026-11-02",
				Ch: entry.ChannelTyped,
			}},
		},
		"e-birth": {
			ID: "e-birth", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "I was born in the year 1901", Target: "1901", Qual: "stated birth year anchor",
			Flags: []string{"slot:bio.birth_year"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-birth", Day: "2026-11-02",
				Ch: entry.ChannelConfirm,
			}},
		},
	}
	if err := st.Save(); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	return dir
}

func w2CheckByName(rep *memsrc.ExitGateReport, id string) *memsrc.GateCheck {
	for i := range rep.Checks {
		if rep.Checks[i].ID == id {
			return &rep.Checks[i]
		}
	}
	return nil
}

func TestExitGateCLIHappyPath(t *testing.T) {
	dir := w2CLIStateDir(t, true)
	rep, err := runExitGateWithClaims(dir, "", "en", "2026-12-05")
	if err != nil {
		t.Fatalf("runExitGate: %v", err)
	}
	if !rep.Pass {
		for _, c := range rep.Checks {
			if !c.Pass {
				t.Errorf("check %s failed: %s %v", c.ID, c.Message, c.Failures)
			}
		}
		t.Fatalf("gate report should pass on the clean synthetic fixture: %+v", rep)
	}
	if rep.SelfCardLineCount < 2 || rep.SelfCardLabelMissing != 0 {
		t.Fatalf("self-card metrics wrong: lines=%d missing=%d", rep.SelfCardLineCount, rep.SelfCardLabelMissing)
	}
	if rep.MapSlotValueLeaks != 0 {
		t.Fatalf("atlas leaks = %d, want 0", rep.MapSlotValueLeaks)
	}
	for _, id := range []string{"resident_bytes", "resident_rules", "atlas_slot_leaks", "selfcard_labels"} {
		c := w2CheckByName(rep, id)
		if c == nil || !c.Pass {
			t.Errorf("required check %s missing or failing: %+v", id, c)
		}
	}

	// The CLI entry point prints the JSON report and returns nil on pass.
	if err := exitGateCmd([]string{"-state", dir, "-lang", "en", "-today", "2026-12-05"}); err != nil {
		t.Fatalf("exitGateCmd happy path: %v", err)
	}
	// A direct state.json file path is accepted as well.
	if _, err := runExitGateWithClaims(filepath.Join(dir, "state.json"), "", "en", "2026-12-05"); err != nil {
		t.Fatalf("runExitGate on state.json file: %v", err)
	}
}

// TestExitGateCLIEmptyQualGetsFallback verifies the P0-3B semantic fallback:
// a real legacy slot entry without an explicit Qual no longer fails the gate
// through the pipeline — BuildSelfCard fills the deterministic "current"
// caliber (English surface), and the rendered line keeps the source label.
// The gate's hard rejection of a hand-built deficient line is covered in the
// memsrc package TestExitGateFailureChecks.
func TestExitGateCLIEmptyQualGetsFallback(t *testing.T) {
	dir := w2CLIStateDir(t, false)
	rep, err := runExitGateWithClaims(dir, "", "en", "2026-12-05")
	if err != nil {
		t.Fatalf("runExitGate: %v", err)
	}
	if !rep.Pass {
		for _, c := range rep.Checks {
			if !c.Pass {
				t.Errorf("check %s failed: %s %v", c.ID, c.Message, c.Failures)
			}
		}
		t.Fatalf("empty-qual legacy fixture should be healed by the qual fallback, report=%+v", rep)
	}
	c := w2CheckByName(rep, "selfcard_labels")
	if c == nil || !c.Pass || c.Actual != 0 {
		t.Fatalf("selfcard_labels check should pass after fallback: %+v", c)
	}

	// The CLI command prints the report and returns nil on a passing gate.
	if err := exitGateCmd([]string{"-state", dir, "-lang", "en", "-today", "2026-12-05"}); err != nil {
		t.Fatalf("exitGateCmd on healed fixture: %v", err)
	}
}

// TestExitGateCmdMissingStateErrors verifies the CLI's error/non-zero path for
// an unreadable state (main maps any returned error to exit code 1).
func TestExitGateCmdMissingStateErrors(t *testing.T) {
	if err := exitGateCmd([]string{"-state", t.TempDir(), "-lang", "en"}); err == nil {
		t.Fatal("exitGateCmd on a directory without state.json must fail")
	}
	if err := exitGateCmd(nil); err == nil {
		t.Fatal("exitGateCmd without -state must fail")
	}
}

func TestSelfcardAtlasConfigResolverAndManifest(t *testing.T) {
	c := curate.Defaults()
	if c.SelfcardAtlas {
		t.Fatal("curate.Defaults must set selfcard_atlas=false")
	}
	if c.SelfcardAtlasOn() {
		t.Fatal("default resolver must be off")
	}
	t.Setenv(curate.SelfcardAtlasEnv, "true")
	if !c.SelfcardAtlasOn() {
		t.Fatal("ENKEEP_SELFCARD_ATLAS=true must enable")
	}
	t.Setenv(curate.SelfcardAtlasEnv, "0")
	c.SelfcardAtlas = true
	if c.SelfcardAtlasOn() {
		t.Fatal("env 0 must override a true saved setting")
	}
	t.Setenv(curate.SelfcardAtlasEnv, "unrecognized")
	if !c.SelfcardAtlasOn() {
		t.Fatal("unrecognized env value must be ignored and fall back to the saved setting")
	}

	// The embedded source manifest declares the boolean switch with default false.
	var authorMap map[string]any
	if err := json.Unmarshal(authorManifest, &authorMap); err != nil {
		t.Fatal(err)
	}
	cfg, ok := authorMap["configuration"].(map[string]any)
	if !ok {
		t.Fatal("authorManifest missing configuration object")
	}
	props, ok := cfg["properties"].(map[string]any)
	if !ok {
		t.Fatal("configuration missing properties")
	}
	sc, ok := props["selfcard_atlas"].(map[string]any)
	if !ok {
		t.Fatal("manifest configuration.properties.selfcard_atlas missing")
	}
	if sc["type"] != "boolean" || sc["default"] != false {
		t.Fatalf("selfcard_atlas manifest declaration wrong: %+v", sc)
	}
}

// w2MemoryPage calls the app's memory.entries handler and returns the result.
func w2MemoryPage(t *testing.T, a *app) memsrc.Result {
	t.Helper()
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	out, err := a.memory(t.Context(), "entries", raw(map[string]any{"contribution": memorySourceID, "limit": 500}))
	if err != nil {
		t.Fatalf("memory.entries: %v", err)
	}
	r, ok := out.(memsrc.Result)
	if !ok {
		t.Fatalf("memory.entries result type %T", out)
	}
	return r
}

func w2W2Texts(r memsrc.Result) map[string]string {
	out := map[string]string{}
	for _, e := range r.Entries {
		if strings.HasPrefix(e.ID, "w2:") {
			out[e.ID] = e.Text
		}
	}
	return out
}

func TestSelfcardAtlasOffHasNoW2Surface(t *testing.T) {
	t.Setenv(curate.SelfcardAtlasEnv, "")
	a, st := toolApp(t)
	if a.selfcardAtlasEnabled() {
		t.Fatal("selfcard_atlas must default to off in the test app")
	}
	st.S.Entries = map[string]*entry.Entry{
		"i-a": {ID: "i-a", Facet: entry.Interaction, Grain: entry.Class, Text: "water the seedlings first",
			Status: entry.Stable, Count: 2, Origin: entry.Behavior,
			Leverage: &entry.Leverage{Reach: entry.ReachCrossProject, Horizon: entry.HorizonLasting}},
	}
	a.c.Live = &curate.Live{}
	a.c.Publish()
	r := w2MemoryPage(t, a)
	for _, e := range r.Entries {
		if strings.HasPrefix(e.ID, "w2:") {
			t.Fatalf("W2 row %s served while selfcard_atlas is off", e.ID)
		}
	}
}

func TestSelfcardAtlasOnFreezeReuseAndCorrectionBreak(t *testing.T) {
	t.Setenv(curate.SelfcardAtlasEnv, "")
	a, st := toolApp(t)
	st.S.Entries = map[string]*entry.Entry{
		"e-name": {
			ID: "e-name", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "My name is Theta Fixturely", Target: "Theta Fixturely", Qual: "synthetic caliber",
			Flags: []string{"slot:identity.name"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-name", Day: "2026-11-02",
				Ch: entry.ChannelTyped,
			}},
		},
		"e-birth": {
			ID: "e-birth", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "I was born in 1901", Target: "1901", Qual: "stated birth year anchor",
			Flags: []string{"slot:bio.birth_year"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-birth", Day: "2026-11-02",
				Ch: entry.ChannelConfirm,
			}},
		},
	}
	a.c.Live = &curate.Live{}
	a.c.Publish()

	// Switch on and read: the W2 surface is published and persisted.
	a.c.UpdateConfig(func(cf *curate.Config) {
		cf.SelfcardAtlas = true
	})
	r1 := w2MemoryPage(t, a)
	w21 := w2W2Texts(r1)
	nameLine, ok := w21["w2:selfcard:identity.name"]
	if !ok || !strings.Contains(nameLine, "Theta Fixturely") {
		t.Fatalf("first W2 page missing projected name line: %v", w21)
	}
	if !strings.Contains(w21["w2:selfcard:bio.birth_year"], "1901") {
		t.Fatalf("birth anchor line missing: %q", w21["w2:selfcard:bio.birth_year"])
	}
	ledger, err := memsrc.LoadFreezeLedger(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if ledger.PublishCount != 1 || ledger.FrozenDay != a.serviceAsOfDay() {
		t.Fatalf("initial freeze ledger wrong: %+v (day=%s)", ledger, a.serviceAsOfDay())
	}

	// A minor non-core entry fluctuates the state; the same-day freeze must
	// reuse the exact frozen W2 entries and not increment the publish count.
	st.S.Entries["i-minor"] = &entry.Entry{
		ID: "i-minor", Facet: entry.Interaction, Text: "prefer rinsing each jar with hot water",
		Status: entry.Stable, Count: 2, Origin: entry.Behavior,
	}
	a.c.Publish()
	r2 := w2MemoryPage(t, a)
	w22 := w2W2Texts(r2)
	if len(w22) != len(w21) {
		t.Fatalf("frozen W2 row count changed: %d -> %d", len(w21), len(w22))
	}
	for id, text := range w21 {
		if w22[id] != text {
			t.Fatalf("frozen entry %s changed on same-day minor fluctuation:\nfirst=%q\nsecond=%q", id, text, w22[id])
		}
	}
	ledger2, err := memsrc.LoadFreezeLedger(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if ledger2.PublishCount != 1 {
		t.Fatalf("same-day reuse must not republish, count=%d", ledger2.PublishCount)
	}

	// A C1 correction event on the name slot breaks the freeze immediately and
	// the re-settled self card carries the new value. toolApp fixes the curator
	// clock at 2026-11-09 UTC, so serviceAsOfDay is 2026-11-08; the correction
	// must be dated on/before that as-of day or the time-slice filter treats it
	// as a future claim (master plan §4.2).
	ev := settle.CorrectionEvent{
		ID:       "ct-w2-test-1",
		At:       "2026-11-05T12:00:00Z",
		Type:     settle.CorrectionCorrect,
		Slot:     "self|identity.name",
		ValueFP:  settle.Fingerprint("self|identity.name", "Theta Fixturely"),
		NewValue: "Theta Fixturely-Stubbe",
		Ref:      settle.CorrectionRef{Source: "chat", Ref: "r-corr", Day: "2026-11-05"},
		By:       settle.CorrectionByUser,
	}
	if _, err := store.AppendCorrectionEvents(st.Dir, []settle.CorrectionEvent{ev}); err != nil {
		t.Fatalf("append correction: %v", err)
	}
	r3 := w2MemoryPage(t, a)
	w23 := w2W2Texts(r3)
	nameLine3 := w23["w2:selfcard:identity.name"]
	if !strings.Contains(nameLine3, "Theta Fixturely-Stubbe") {
		day := a.serviceAsOfDay()
		for _, in := range w2SlotInputsFromStateWithSharedClaims(st.S, st.Dir, day, sharedClaimsInput{Mode: curate.ClaimsReadOff}, nil) {
			if in.Spec.Slot == "identity.name" {
				t.Logf("identity.name decision: current=%+v dropped=%+v disputed=%+v",
					in.Decision.Current, in.Decision.Dropped, in.Decision.Disputed)
			}
		}
		ids := make([]string, 0, len(w23))
		for id := range w23 {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		t.Logf("r3 w2 ids (%d): %v; freeze day=%q corrSeq=%d", len(ids), ids, day, w2CoreCorrectionSeq(st.Dir))
		t.Fatalf("C1 correction did not reach the self card after freeze break: %q", nameLine3)
	}
	if strings.Contains(nameLine3, "Theta Fixturely (") {
		t.Fatalf("old name value still rendered as the slot value: %q", nameLine3)
	}
	ledger3, err := memsrc.LoadFreezeLedger(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if ledger3.PublishCount != 2 || ledger3.LastReason != memsrc.FreezeReasonCoreCorrection {
		t.Fatalf("correction break ledger wrong: count=%d reason=%q", ledger3.PublishCount, ledger3.LastReason)
	}
}

// TestW2SlotProjectionCorrectionReplay isolates the adapter -> pure settler ->
// self-card projection chain with a C1 correct event: the old value is
// tombstoned by its fingerprint and the event's new value becomes the confirmed
// current projected onto the self card.
func TestW2SlotProjectionCorrectionReplay(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.S.Entries = map[string]*entry.Entry{
		"e-name": {
			ID: "e-name", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "My name is Theta Fixturely", Target: "Theta Fixturely", Qual: "synthetic caliber",
			Flags: []string{"slot:identity.name"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-name", Day: "2026-11-02",
				Ch: entry.ChannelTyped,
			}},
		},
	}
	ev := settle.CorrectionEvent{
		ID:       "ct-w2-isolated-1",
		At:       "2026-12-05T12:00:00Z",
		Type:     settle.CorrectionCorrect,
		Slot:     "self|identity.name",
		ValueFP:  settle.Fingerprint("self|identity.name", "Theta Fixturely"),
		NewValue: "Theta Fixturely-Stubbe",
		Ref:      settle.CorrectionRef{Source: "chat", Ref: "r-corr", Day: "2026-12-04"},
		By:       settle.CorrectionByUser,
	}
	if _, err := store.AppendCorrectionEvents(dir, []settle.CorrectionEvent{ev}); err != nil {
		t.Fatal(err)
	}

	inputs := w2SlotInputsFromStateWithSharedClaims(st.S, dir, "2026-12-05", sharedClaimsInput{Mode: curate.ClaimsReadOff}, nil)
	var nameIn memsrc.SelfCardSlotInput
	found := false
	for _, in := range inputs {
		if in.Spec.Slot == "identity.name" {
			nameIn = in
			found = true
		}
	}
	if !found {
		t.Fatal("identity.name input missing from the core slot projection")
	}
	if len(nameIn.Decision.Current) != 1 {
		t.Fatalf("expected exactly one current after correction, got %+v (dropped=%+v)",
			nameIn.Decision.Current, nameIn.Decision.Dropped)
	}
	if got := nameIn.Decision.Current[0].Value; got != "Theta Fixturely-Stubbe" {
		t.Fatalf("corrected current value = %q, want Theta Fixturely-Stubbe", got)
	}
	if !nameIn.Decision.Current[0].Confirmed {
		t.Fatal("C1 correction current must be confirmed")
	}
	card := memsrc.BuildSelfCard(inputs, "en")
	var line string
	for _, l := range card.Lines {
		if l.Slot == "identity.name" {
			line = l.Text
		}
	}
	if !strings.Contains(line, "Theta Fixturely-Stubbe") {
		t.Fatalf("self-card line missing corrected value: %q (dropped=%v)", line, card.DroppedSlots)
	}
}

// TestBuildW2AtlasProjectTaskCounts is the round-1 P0-1 regression: task nodes
// without an explicit project attribute must not be counted into every project,
// and tasks attributed to another project must not leak across rows.
func TestBuildW2AtlasProjectTaskCounts(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.S.Exits = &entry.Exits{Projects: []entry.KBProject{
		{ID: "p-atlas", Name: "Atlas Map"},
		{ID: "p-other", Name: "Other Project"},
	}}
	st.S.Graph = &store.Graph{Nodes: map[string]*store.Node{
		"t-atlas-done":   {ID: "t-atlas-done", Type: "task", Name: "atlas done", Status: "active", Attrs: map[string]string{"project": "Atlas Map", "status": "done"}},
		"t-atlas-open":   {ID: "t-atlas-open", Type: "task", Name: "atlas open", Status: "active", Attrs: map[string]string{"project": "Atlas Map", "status": "open"}},
		"t-unattributed": {ID: "t-unattributed", Type: "task", Name: "no project attr", Status: "active", Attrs: map[string]string{}},
		"t-other-open":   {ID: "t-other-open", Type: "task", Name: "other open", Status: "active", Attrs: map[string]string{"project": "Other Project", "status": "open"}},
		"t-merged":       {ID: "t-merged", Type: "task", Name: "merged", Status: "active", MergedInto: "n-1", Attrs: map[string]string{"project": "Atlas Map", "status": "open"}},
	}}

	in := buildW2AtlasInput(st.S, nil, nil, "en")
	counts := map[string]memsrc.AtlasProjectRow{}
	for _, p := range in.Projects {
		counts[p.Name] = p
	}
	atlas, ok := counts["Atlas Map"]
	if !ok {
		t.Fatalf("Atlas Map project row missing: %+v", in.Projects)
	}
	if atlas.Active != 1 || atlas.Archived != 1 {
		t.Fatalf("Atlas Map counts = active %d archived %d, want 1/1 (unattributed/other/merged excluded)", atlas.Active, atlas.Archived)
	}
	other, ok := counts["Other Project"]
	if !ok {
		t.Fatalf("Other Project row missing: %+v", in.Projects)
	}
	if other.Active != 1 || other.Archived != 0 {
		t.Fatalf("Other Project counts = active %d archived %d, want 1/0", other.Active, other.Archived)
	}
}

// TestW2FreezeConcurrentPagesSinglePublish is the round-1 P0-2A regression:
// concurrent memory.entries-style W2 builds must serialize on the freeze lock,
// share one cached surface and persist the freeze ledger exactly once.
func TestW2FreezeConcurrentPagesSinglePublish(t *testing.T) {
	t.Setenv(curate.SelfcardAtlasEnv, "")
	a, st := toolApp(t)
	st.S.Entries = map[string]*entry.Entry{
		"e-name": {
			ID: "e-name", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "My name is Theta Fixturely", Target: "Theta Fixturely", Qual: "synthetic caliber",
			Flags: []string{"slot:identity.name"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-name", Day: "2026-11-02",
				Ch: entry.ChannelTyped,
			}},
		},
	}
	a.c.Live = &curate.Live{}
	a.c.Publish()
	day := a.serviceAsOfDay()

	const n = 8
	var wg sync.WaitGroup
	surfaces := make([]*memsrc.W2Surface, n)
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			surfaces[i], errs[i] = a.w2FrozenSurface(st.S, day, nil)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent w2FrozenSurface %d: %v", i, err)
		}
		if surfaces[i] == nil {
			t.Fatalf("concurrent call %d returned nil surface", i)
		}
	}
	firstIDs := w2EntryIDs(surfaces[0])
	for i := 1; i < n; i++ {
		if got := w2EntryIDs(surfaces[i]); strings.Join(got, ",") != strings.Join(firstIDs, ",") {
			t.Fatalf("concurrent surface %d ids differ: %v vs %v", i, got, firstIDs)
		}
	}
	ledger, err := memsrc.LoadFreezeLedger(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if ledger.PublishCount != 1 {
		t.Fatalf("concurrent builds must publish exactly once, got count=%d", ledger.PublishCount)
	}
}

// TestW2FreezeSameDayLowChannelFluctuationKeepsSnapshot is the round-1 P0-2B
// regression: an intraday C2 typed fill of a previously empty core slot does
// not advance the correction sequence or move the C0/C1 signature; even after
// a cache invalidation forces a rebuild, the durable same-day freeze is reused
// and the new low-channel value is not served.
func TestW2FreezeSameDayLowChannelFluctuationKeepsSnapshot(t *testing.T) {
	t.Setenv(curate.SelfcardAtlasEnv, "")
	a, st := toolApp(t)
	st.S.Entries = map[string]*entry.Entry{
		"e-birth": {
			ID: "e-birth", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
			Text: "I was born in 1901", Target: "1901", Qual: "stated birth year anchor",
			Flags: []string{"slot:bio.birth_year"},
			Evidence: []entry.Evidence{{
				Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-birth", Day: "2026-11-02",
				Ch: entry.ChannelConfirm,
			}},
		},
	}
	a.c.Live = &curate.Live{}
	a.c.Publish()
	day := a.serviceAsOfDay()

	first, err := a.w2FrozenSurface(st.S, day, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w2SurfaceHasValue(first, "Synthville") {
		t.Fatal("initial surface must not contain the later city value")
	}
	ledger1, _ := memsrc.LoadFreezeLedger(st.Dir)
	if ledger1.PublishCount != 1 {
		t.Fatalf("initial publish count=%d want 1", ledger1.PublishCount)
	}

	// A same-day ordinary C2 typed statement fills an empty core slot. This is
	// not a C0/C1 correction and writes no corrections.jsonl event.
	st.S.Entries["e-city"] = &entry.Entry{
		ID: "e-city", Facet: entry.Persona, Status: entry.Stable, Kind: entry.KindState,
		Text: "I live in Synthville", Target: "Synthville", Qual: "typed self report",
		Flags: []string{"slot:loc.city"},
		Evidence: []entry.Evidence{{
			Who: entry.WhoSelf, Role: "user", Source: "chat", Ref: "r-city", Day: "2026-11-05",
			Ch: entry.ChannelTyped,
		}},
	}
	a.c.Publish()
	// Simulate a write-path cache invalidation (marks/page actions/live delta
	// all call invalidateMemoryCaches): the process cache is dropped, so the
	// next read rebuilds and must still honor the durable same-day freeze.
	a.invalidateMemoryCaches()

	second, err := a.w2FrozenSurface(st.S, day, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w2SurfaceHasValue(second, "Synthville") {
		t.Fatal("a same-day C2-only fluctuation must not break the frozen snapshot")
	}
	ledger2, _ := memsrc.LoadFreezeLedger(st.Dir)
	if ledger2.PublishCount != 1 {
		t.Fatalf("C2-only intraday change must not republish, count=%d", ledger2.PublishCount)
	}
}

func w2EntryIDs(s *memsrc.W2Surface) []string {
	ids := make([]string, 0, len(s.Entries))
	for _, e := range s.Entries {
		ids = append(ids, e.ID)
	}
	sort.Strings(ids)
	return ids
}

func w2SurfaceHasValue(s *memsrc.W2Surface, value string) bool {
	for _, e := range s.Entries {
		if strings.Contains(e.Text, value) {
			return true
		}
	}
	return false
}
