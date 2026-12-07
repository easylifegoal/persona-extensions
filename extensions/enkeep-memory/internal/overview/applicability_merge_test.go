package overview

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
)

func readOverviewJSONL[T any](t *testing.T, path string) []T {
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

func TestApplicabilityMergeContractsPromptSelection(t *testing.T) {
	if strings.Contains(contractsScopedPrompt, "MANDATORY DE-SHELLING") {
		t.Fatal("contracts_scoped.md must not mandate de-shelling")
	}
	if !strings.Contains(contractsPrompt, "MANDATORY DE-SHELLING") {
		t.Fatal("legacy contracts.md must stay unchanged for off/shadow")
	}
	var seenSys string
	recModel := stubFnModel(func(_ context.Context, r model.Request) (model.Response, error) {
		if r.Step == "overview_contracts" {
			seenSys = r.System
		}
		return model.Response{Text: `{"contracts":[]}`, Model: "stub"}, nil
	})
	i1 := action("i1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-14", "show rollback plan before shared config edits")
	i1.Count = 6
	i1.Flags = []string{"durable"}
	i1.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}
	st := state(i1)

	r := &Runner{M: recModel, Lang: "en", ApplicabilityMerge: ApplicabilityMergeOn, StateDir: t.TempDir()}
	if _, err := r.SyncContracts(context.Background(), st, newState(), &Run{Period: "2026-W49", Counts: map[string]int{}}, "", "2026-12-06T12:00:00Z"); err != nil {
		t.Fatalf("SyncContracts on: %v", err)
	}
	if seenSys != contractsScopedPrompt {
		t.Fatal("expected contracts_scoped.md under applicability_merge=on")
	}

	seenSys = ""
	rOff := &Runner{M: recModel, Lang: "en", ApplicabilityMerge: ApplicabilityMergeOff}
	if _, err := rOff.SyncContracts(context.Background(), st, newState(), &Run{Period: "2026-W49", Counts: map[string]int{}}, "", "2026-12-06T12:00:00Z"); err != nil {
		t.Fatalf("SyncContracts off: %v", err)
	}
	if seenSys != contractsPrompt {
		t.Fatal("expected legacy contracts.md under applicability_merge=off")
	}
}

type stubFnModel func(ctx context.Context, r model.Request) (model.Response, error)

func (f stubFnModel) Complete(ctx context.Context, r model.Request) (model.Response, error) {
	return f(ctx, r)
}

func TestApplicabilityMergeTightenedGate(t *testing.T) {
	singleBehavior := action("sb1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-10", "summarize risks in ProjectAlpha")
	singleBehavior2 := action("sb2", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-20", "list rollback steps in ProjectAlpha")
	singleUserOwned := action("su1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-12", "show diff first in ProjectAlpha")
	singleUserOwned.Origin = entry.SelfReport
	singleSeed := action("ss1", entry.Interaction, "ProjectAlpha", "seed", "2026-11-12", "follow ProjectAlpha checklist")
	singleSeed.Origin = entry.Seed
	singleSeed.TrustLevel = entry.SeedTrustUserConfirmed
	singleSeed.Seed = &entry.SeedInfo{Source: "archive", ID: "S-1", Kind: "rule"}
	singleDefaultedGlobal := action("sdg1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-12", "show diff first")
	singleDefaultedGlobal.OriginVersion = "daily/21@ruleset"
	singleDefaultedGlobal.Scopes = []entry.Scope{{Kind: entry.ScopeGlobal}}
	singleDefaultedGlobal.ScopeDefaulted = true
	singleExplicitGlobal := action("seg1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-12", "never fabricate measurements anywhere")
	singleExplicitGlobal.Origin = entry.SelfReport
	singleExplicitGlobal.Scopes = []entry.Scope{{Kind: entry.ScopeGlobal}}
	singleDaily21Explicit := action("sd21", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-12", "always show evidence everywhere")
	singleDaily21Explicit.OriginVersion = "daily/21@ruleset"
	singleDaily21Explicit.Scopes = []entry.Scope{{Kind: entry.ScopeGlobal}}
	singleDaily21Explicit.Evidence[0].SessionClass = entry.SessionDirectHuman
	singleDaily21Explicit.Evidence[0].Authority = entry.AuthDirectSelfStatement
	crossBeta := action("cb1", entry.Interaction, "ProjectBeta", entry.SrcAsk, "2026-11-22", "summarize risks before edits")

	st := state(singleBehavior, singleBehavior2, singleUserOwned, singleSeed, singleDefaultedGlobal, singleExplicitGlobal, singleDaily21Explicit, crossBeta)

	// 1. Hard single-scene contract -> blocked.
	pHard := &Pattern{ID: "ov:hard", Facet: string(entry.Interaction), Kind: KindContract, Hard: true, EvidenceIDs: []string{"sb1", "sb2"}}
	if g, _, _ := evaluateScopedGate(st, pHard, ""); g != GateScenes {
		t.Fatalf("single-scene hard contract gateScoped = %q, want %q", g, GateScenes)
	}
	// 2. User-owned single-scene contract -> blocked.
	pUO := &Pattern{ID: "ov:uo", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"su1"}}
	if g, _, _ := evaluateScopedGate(st, pUO, ""); g != GateScenes {
		t.Fatalf("single-scene user-owned contract gateScoped = %q, want %q", g, GateScenes)
	}
	// 3. Confirmed-seed single-scene contract -> blocked.
	pSeed := &Pattern{ID: "ov:seed", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"ss1"}}
	if g, _, _ := evaluateScopedGate(st, pSeed, ""); g != GateScenes {
		t.Fatalf("single-scene confirmed-seed contract gateScoped = %q, want %q", g, GateScenes)
	}
	// 4. Defaulted global single-scene contract -> blocked.
	pDef := &Pattern{ID: "ov:def", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"sdg1"}}
	if g, _, _ := evaluateScopedGate(st, pDef, ""); g != GateScenes {
		t.Fatalf("single-scene defaulted-global contract gateScoped = %q, want %q", g, GateScenes)
	}
	// 5. E1 explicit unlimited single-scene contract -> passes (both SelfReport and daily/21@ruleset direct-human).
	pExp := &Pattern{ID: "ov:exp", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"seg1"}}
	if g, _, _ := evaluateScopedGate(st, pExp, ""); g != "" {
		t.Fatalf("explicit-global contract gateScoped = %q, want pass", g)
	}
	pExp21 := &Pattern{ID: "ov:exp21", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"sd21"}}
	if g, _, _ := evaluateScopedGate(st, pExp21, ""); g != "" {
		t.Fatalf("daily/21@ruleset explicit-global contract gateScoped = %q, want pass", g)
	}
	// 6. Cross-scene contract -> passes.
	pCross := &Pattern{ID: "ov:cross", Facet: string(entry.Interaction), Kind: KindContract, EvidenceIDs: []string{"sb1", "cb1"}}
	if g, _, _ := evaluateScopedGate(st, pCross, ""); g != "" {
		t.Fatalf("cross-scene contract gateScoped = %q, want pass", g)
	}
	// 7. KindProfileCore and KindOpsRunbook unchanged.
	pPC := &Pattern{ID: "ov:pc", Facet: string(entry.Persona), Kind: KindProfileCore, EvidenceIDs: []string{"su1"}}
	if g, _, _ := evaluateScopedGate(st, pPC, ""); g != "" {
		t.Fatalf("profile_core gateScoped = %q, want pass", g)
	}
	pOps := &Pattern{ID: "ov:ops", Facet: string(entry.Tools), Kind: KindOpsRunbook, EvidenceIDs: []string{"sb1"}}
	if g, _, _ := evaluateScopedGate(st, pOps, ""); g != "" {
		t.Fatalf("ops_runbook gateScoped = %q, want pass", g)
	}
}

func TestApplicabilityMergeSingleSceneOrdinaryBehaviorGapAndExistingPreserved(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	// Single-scene ordinary behavior rule (two weeks in ProjectAlpha only).
	b1 := action("ord1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-10", "run linter before staging config edits in ProjectAlpha")
	b1.Count = 6
	b1.Flags = []string{"durable"}
	b1.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}
	b2 := action("ord2", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-24", "check linter output before ProjectAlpha config edits")
	b2.Count = 6
	b2.Flags = []string{"durable"}
	b2.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}

	// Existing single-scene used pattern (already in overview-state.json before switch).
	eExist := action("ex1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-05", "include rollback section in ProjectAlpha notes")
	eExist.Count = 3

	st := state(b1, b2, eExist)
	s := newState()
	s.Weeks["2026-W48"] = &Run{Period: "2026-W48", At: "2026-11-30T00:00:00Z"}
	s.Patterns["ov:existing-used"] = &Pattern{
		ID: "ov:existing-used", Facet: string(entry.Interaction), Kind: KindContract, Lifecycle: Core,
		Text: "Include rollback section in ProjectAlpha notes", EvidenceIDs: []string{"ex1"},
		Created: "2026-11-15T00:00:00Z",
	}

	m := stubFnModel(func(_ context.Context, r model.Request) (model.Response, error) {
		if r.Step == "overview_contracts" {
			var in contractInput
			_ = json.Unmarshal([]byte(r.User), &in)
			var newIDs []string
			for _, rl := range in.Rules {
				if strings.Contains(rl.Text, "linter") {
					newIDs = append(newIDs, rl.ID)
				}
			}
			out := contractOutput{}
			if len(newIDs) > 0 {
				out.Contracts = []contractProposal{{
					Rules:     newIDs,
					Polarity:  PolarityCheck,
					Text:      "Run linter before ProjectAlpha config edits",
					Situation: "ProjectAlpha config edits",
					Choice:    "Run linter first",
					Reason:    "single-scene ordinary behavior rule",
				}}
			}
			b, _ := json.Marshal(out)
			return model.Response{Text: string(b), Model: "stub"}, nil
		}
		return model.Response{Text: `{}`, Model: "stub"}, nil
	})

	r := &Runner{M: m, Lang: "en", Now: func() time.Time { return fixedNow }, ApplicabilityMerge: ApplicabilityMergeOn, StateDir: dir}
	if _, err := r.Weekly(context.Background(), st, s, "2026-W49", ""); err != nil {
		t.Fatalf("Weekly on: %v", err)
	}

	// 1. Underlying L0 entries remain Stable in state.Entries.
	if st.Entries["ord1"].Status != entry.Stable || st.Entries["ord2"].Status != entry.Stable {
		t.Fatalf("underlying L0 entries must remain Stable: ord1=%q ord2=%q", st.Entries["ord1"].Status, st.Entries["ord2"].Status)
	}
	// 2. Existing used pattern is NOT demoted or overwritten.
	exP := s.Patterns["ov:existing-used"]
	if exP.Lifecycle != Core || exP.Text != "Include rollback section in ProjectAlpha notes" {
		t.Fatalf("existing used pattern mutated under on mode: %+v", exP)
	}
	// 3. New single-scene pattern stays Candidate and does NOT emit promote_universal.
	var newP *Pattern
	for id, p := range s.Patterns {
		if id != "ov:existing-used" {
			newP = p
		}
	}
	if newP == nil {
		t.Fatal("expected new single-scene candidate pattern in overview state")
	}
	if newP.Lifecycle != Candidate || newP.Gate != GateScenes {
		t.Fatalf("new single-scene pattern = lifecycle:%q gate:%q, want candidate/scenes", newP.Lifecycle, newP.Gate)
	}

	sugs := readOverviewJSONL[PeriodicSuggestionRecord](t, filepath.Join(dir, PeriodicSuggestionsFile))
	sawExistingFlag := false
	for _, sg := range sugs {
		if sg.TargetID == newP.ID && sg.Action == SuggestionPromoteUniversal {
			t.Fatalf("single-scene candidate must not emit promote_universal suggestion: %+v", sg)
		}
		if sg.TargetID == "ov:existing-used" && sg.Action == SuggestionSingleSceneNotUniversal {
			sawExistingFlag = true
			if len(sg.Scenes) == 0 || len(sg.Provenance) == 0 {
				t.Fatalf("single_scene_not_universal suggestion missing scenes or provenance: %+v", sg)
			}
		}
	}
	if !sawExistingFlag {
		t.Fatalf("expected single_scene_not_universal suggestion for existing used pattern; got %+v", sugs)
	}

	// 4. RefreshWithOptions on the same state must ALSO preserve existing used pattern and emit suggestion.
	refreshDir := t.TempDir()
	RefreshWithOptions(st, s, fixedNow, RefreshOptions{ApplicabilityMerge: ApplicabilityMergeOn, StateDir: refreshDir})
	if s.Patterns["ov:existing-used"].Lifecycle != Core {
		t.Fatalf("RefreshWithOptions demoted existing used pattern: %+v", s.Patterns["ov:existing-used"])
	}
	refSugs := readOverviewJSONL[PeriodicSuggestionRecord](t, filepath.Join(refreshDir, PeriodicSuggestionsFile))
	if len(refSugs) != 1 || refSugs[0].Action != SuggestionSingleSceneNotUniversal || refSugs[0].TargetID != "ov:existing-used" {
		t.Fatalf("unexpected refresh suggestions: %+v", refSugs)
	}
}

func TestApplicabilityMergeMonthlyNonMutatingAndHistoryNoSuggestions(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	e1 := action("m1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-10", "summarize risks first")
	e2 := action("m2", entry.Interaction, "ProjectBeta", entry.SrcAsk, "2026-11-18", "state risks up front")
	eHist := action("mh1", entry.Interaction, "ProjectOld", entry.SrcChat, "2024-04-01", "legacy historical habit")
	eHist.Evidence[0].Era = entry.EraHistory

	st := state(e1, e2, eHist)
	s := newState()
	s.Patterns["ov:m-keep"] = &Pattern{
		ID: "ov:m-keep", Facet: string(entry.Interaction), Kind: KindContract, Lifecycle: Core,
		Text: "Summarize risks before edits", EvidenceIDs: []string{"m1", "m2"}, Created: "2026-11-01T00:00:00Z",
	}
	s.Patterns["ov:m-dup"] = &Pattern{
		ID: "ov:m-dup", Facet: string(entry.Interaction), Kind: KindContract, Lifecycle: Core,
		Text: "State risks up front before edits", EvidenceIDs: []string{"m1"}, Created: "2026-11-05T00:00:00Z",
	}
	s.Patterns["ov:m-hist"] = &Pattern{
		ID: "ov:m-hist", Facet: string(entry.Interaction), Kind: KindContract, Lifecycle: Core,
		Text: "Legacy historical habit", EvidenceIDs: []string{"mh1"}, LastEvidence: "2024-04-01", Created: "2024-04-05T00:00:00Z",
	}

	beforeJSON, _ := json.Marshal(s.Patterns)
	r := &Runner{M: overviewBaselineStubModel{}, Lang: "en", Now: func() time.Time { return fixedNow }, ApplicabilityMerge: ApplicabilityMergeOn, StateDir: dir}
	if _, err := r.Monthly(context.Background(), st, s, "2026-11", "2026-12-01"); err != nil {
		t.Fatalf("Monthly on: %v", err)
	}
	afterJSON, _ := json.Marshal(s.Patterns)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatal("Monthly mutated existing patterns under applicability_merge=on")
	}

	sugs := readOverviewJSONL[PeriodicSuggestionRecord](t, filepath.Join(dir, PeriodicSuggestionsFile))
	if len(sugs) == 0 {
		t.Fatal("expected monthly periodic suggestions")
	}
	for _, sg := range sugs {
		if sg.TargetID == "ov:m-hist" {
			t.Fatalf("history-only pattern must never emit suggestions: %+v", sg)
		}
	}
}

func TestApplicabilityMergeOverviewShadowCounts(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	// Single-scene ordinary behavior rule passing legacy gate via 2 weeks.
	b1 := action("sh1", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-10", "check staging metrics first in ProjectAlpha")
	b1.Count = 6
	b1.Flags = []string{"durable"}
	b1.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}
	b2 := action("sh2", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-24", "verify staging metrics before ProjectAlpha deploy")
	b2.Count = 6
	b2.Flags = []string{"durable"}
	b2.Leverage = &entry.Leverage{Reach: entry.ReachProject, Horizon: entry.HorizonLasting}

	// Single-scene user-owned rule (direct_carried).
	uo := action("sh3", entry.Interaction, "ProjectAlpha", entry.SrcAssistant, "2026-11-15", "always verify lint in ProjectAlpha")
	uo.Origin = entry.SelfReport
	uo.Count = 2

	st := state(b1, b2, uo)
	s := newState()
	s.Weeks["2026-W48"] = &Run{Period: "2026-W48", At: "2026-11-30T00:00:00Z"}
	s.Patterns["ov:exist-single"] = &Pattern{
		ID: "ov:exist-single", Facet: string(entry.Interaction), Kind: KindContract, Lifecycle: Core,
		Text: "Existing single-scene contract", EvidenceIDs: []string{"sh1", "sh2"}, Created: "2026-11-12T00:00:00Z",
	}

	m := stubFnModel(func(_ context.Context, r model.Request) (model.Response, error) {
		if r.Step == "overview_contracts" {
			var in contractInput
			_ = json.Unmarshal([]byte(r.User), &in)
			var ordIDs, uoIDs []string
			for _, rl := range in.Rules {
				if strings.Contains(rl.Text, "lint") {
					uoIDs = append(uoIDs, rl.ID)
				} else {
					ordIDs = append(ordIDs, rl.ID)
				}
			}
			out := contractOutput{}
			if len(ordIDs) > 0 {
				out.Contracts = append(out.Contracts, contractProposal{
					Rules: ordIDs, Polarity: PolarityCheck, Text: "Verify staging metrics before ProjectAlpha deploy",
					Situation: "ProjectAlpha deploy", Choice: "Check metrics", Reason: "ordinary behavior",
				})
			}
			if len(uoIDs) > 0 {
				out.Contracts = append(out.Contracts, contractProposal{
					Rules: uoIDs, Polarity: PolarityCheck, Text: "Verify lint before ProjectAlpha merge",
					Situation: "ProjectAlpha merge", Choice: "Run lint", Reason: "user owned",
				})
			}
			b, _ := json.Marshal(out)
			return model.Response{Text: string(b), Model: "stub"}, nil
		}
		return model.Response{Text: `{}`, Model: "stub"}, nil
	})

	r := &Runner{M: m, Lang: "en", Now: func() time.Time { return fixedNow }, ApplicabilityMerge: ApplicabilityMergeShadow, StateDir: dir}
	if _, err := r.Weekly(context.Background(), st, s, "2026-W49", ""); err != nil {
		t.Fatalf("Weekly shadow: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, ApplicabilityMergeShadowFile))
	if err != nil {
		t.Fatalf("read shadow file: %v", err)
	}
	var root struct {
		Overview OverviewShadowDiff `json:"overview"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal shadow: %v", err)
	}
	if root.Overview.NewPatternsBlockedTotal != 2 {
		t.Fatalf("expected 2 blocked new patterns, got %+v", root.Overview)
	}
	if root.Overview.NewPatternsBlockedByLegacyBypass["weeks_or_entries"] != 1 || root.Overview.NewPatternsBlockedByLegacyBypass["user_owned"] != 1 {
		t.Fatalf("unexpected legacy bypass breakdown: %+v", root.Overview.NewPatternsBlockedByLegacyBypass)
	}
	if root.Overview.NewPatternsBlockedBySourceClass["ordinary_behavior"] != 1 || root.Overview.NewPatternsBlockedBySourceClass["direct_carried"] != 1 {
		t.Fatalf("unexpected source class breakdown: %+v", root.Overview.NewPatternsBlockedBySourceClass)
	}
	if root.Overview.ExistingUsedPatternsFlagged != 1 {
		t.Fatalf("expected existing_used_patterns_flagged=1, got %d", root.Overview.ExistingUsedPatternsFlagged)
	}
}
