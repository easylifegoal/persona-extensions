package exitline

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

func TestReadingFromEntriesResolvedPerEntryCorrectionsAndModes(t *testing.T) {
	t.Setenv(ClaimsReadEnv, "")

	evA := []entry.Evidence{{
		Source: "S1", Ref: "chats/synth-el1", Day: "2026-12-01",
		Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
		Authority: entry.AuthDirectSelfStatement,
	}}
	cA := entry.NewClaims()
	obsA, err := entry.NewClaimObs(
		entry.ClaimKey{Sc: []entry.ClaimScope{{K: entry.ScopeGlobal}}, Ss: entry.ClaimStated, D: true},
		"", "", "chats/synth-el1", "2026-12-01", false,
		[]entry.ClaimCoord{{S: "S1", Cls: string(entry.SessionDirectHuman), Au: string(entry.AuthDirectSelfStatement), Ro: "user"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cA.Observe(obsA); err != nil {
		t.Fatal(err)
	}
	cA.SetSeen(evA)
	entryA := &entry.Entry{
		ID: "synth-el-a", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic water seedlings at dawn.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, Evidence: evA, Claims: cA,
	}

	evB := []entry.Evidence{{
		Source: "S1", Ref: "chats/synth-el2", Day: "2026-12-01",
		Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
	}}
	entryB := &entry.Entry{
		ID: "synth-el-b", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic check pantry jars weekly.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, Evidence: evB,
	}

	userExclA := settle.FinalizeApplicabilityLogEvent(settle.ApplicabilityLogEvent{
		At:        "2026-12-02T00:00:00Z",
		Type:      settle.ApplicabilityNotHere,
		Group:     entryA.ID,
		Dimension: settle.CorrectionDimensionPlace,
		Place:     &settle.Place{System: settle.SystemPersona, Project: "project-pantry"},
		By:        settle.ApplicabilityByUser,
		Basis:     settle.ApplicabilityBasis{Kind: settle.BasisUserSaid, Source: "S1", Ref: "chats/synth-u1", Day: "2026-12-02", N: 1},
	})
	readingExclA := settle.FinalizeApplicabilityLogEvent(settle.ApplicabilityLogEvent{
		At:        "2026-12-02T01:00:00Z",
		Type:      settle.ApplicabilityNotHere,
		Group:     entryA.ID,
		Dimension: settle.CorrectionDimensionPlace,
		Place:     &settle.Place{System: settle.SystemPersona, Project: "project-orchard"},
		By:        settle.ApplicabilityByReading,
		Basis:     settle.ApplicabilityBasis{Kind: settle.BasisDraftRuling, Ref: "draft/synth-1", Day: "2026-12-02"},
	})
	log := []settle.ApplicabilityLogEvent{userExclA, readingExclA}
	lookup := func(id string) *entry.Entry {
		switch id {
		case entryA.ID:
			return entryA
		case entryB.ID:
			return entryB
		}
		return nil
	}

	baseReadingA := ReadingFromEntries(entryA.ID, []*entry.Entry{entryA}, settle.ClaimsContext{})

	// 1. Off and shadow modes: PerEntryCorrections MUST be false, Corrections
	// MUST be nil, page-wide base.Corrections MUST be cleared (never carried through),
	// and Reading MUST be identical to legacy ReadingFromEntries.
	injectedBase := settle.ClaimsContext{
		Corrections: []settle.ClaimsCorrection{{
			Event: settle.ApplicabilityCorrection{
				ID:    "injected-page-wide",
				At:    "2026-12-03T00:00:00Z",
				Type:  settle.ApplicabilityNotHere,
				Place: &settle.Place{System: settle.SystemPersona, Project: "project-pantry"},
			},
		}},
	}
	for _, mode := range []string{ClaimsReadOff, ClaimsReadShadow} {
		src := &ClaimsSource{
			Mode:              mode,
			Lookup:            lookup,
			Corrections:       log,
			CorrectionsLoaded: true,
		}
		res := ReadingFromEntriesResolved(src, entryA.ID, []*entry.Entry{entryA}, injectedBase)
		if res.PerEntryCorrections {
			t.Fatalf("mode %s: PerEntryCorrections = true, want false", mode)
		}
		if len(res.Corrections) != 0 {
			t.Fatalf("mode %s: Corrections = %+v, want nil", mode, res.Corrections)
		}
		if !reflect.DeepEqual(res.Reading, baseReadingA) {
			t.Fatalf("mode %s: Reading diverged from legacy baseline (or carried base.Corrections)", mode)
		}
	}

	// 2. On mode with CorrectionsLoaded=false: PerEntryCorrections MUST remain
	// false and base.Corrections MUST not surface in Reading.
	srcNoCorr := &ClaimsSource{
		Mode:              ClaimsReadOn,
		Lookup:            lookup,
		CorrectionsLoaded: false,
	}
	resNoCorr := ReadingFromEntriesResolved(srcNoCorr, entryA.ID, []*entry.Entry{entryA}, injectedBase)
	if resNoCorr.PerEntryCorrections || len(resNoCorr.Corrections) != 0 {
		t.Fatalf("CorrectionsLoaded=false must keep PerEntryCorrections=false and Corrections=nil: %+v", resNoCorr)
	}
	pantryCheck := settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona, Project: "project-pantry"}, Actor: settle.ActorWorker, Now: "2026-12-15"}
	if mr := settle.MatchClaims(resNoCorr.Reading, pantryCheck); !mr.Shown {
		t.Fatalf("CorrectionsLoaded=false carried injected base.Corrections into Reading: %+v", mr)
	}

	// 3. On mode with CorrectionsLoaded=true: PerEntryCorrections MUST be true,
	// entryA gets ONLY entryA's user + reading exclusions separated by grade,
	// and entryB gets ONLY entryB's own (empty) corrections (never page-shared).
	srcOn := &ClaimsSource{
		Mode:              ClaimsReadOn,
		Lookup:            lookup,
		Corrections:       log,
		CorrectionsLoaded: true,
	}
	resA := ReadingFromEntriesResolved(srcOn, entryA.ID, []*entry.Entry{entryA}, settle.ClaimsContext{})
	if !resA.PerEntryCorrections {
		t.Fatal("mode on with CorrectionsLoaded=true: PerEntryCorrections = false, want true")
	}
	if len(resA.Corrections) != 2 || resA.Corrections[0].Reading || !resA.Corrections[1].Reading {
		t.Fatalf("expected [user, reading] grade separation in log order, got %+v", resA.Corrections)
	}
	pantrySess := settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona, Project: "project-pantry"}, Actor: settle.ActorWorker, Now: "2026-12-15"}
	if mr := settle.MatchClaims(resA.Reading, pantrySess); mr.Shown {
		t.Fatalf("user exclusion at project-pantry must hide entryA: %+v", mr)
	}
	orchardSess := settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona, Project: "project-orchard"}, Actor: settle.ActorWorker, Now: "2026-12-15"}
	if mr := settle.MatchClaims(resA.Reading, orchardSess); !mr.Shown {
		t.Fatalf("reading-grade exclusion must not override direct-stated group on entryA: %+v", mr)
	}

	resB := ReadingFromEntriesResolved(srcOn, entryB.ID, []*entry.Entry{entryB}, settle.ClaimsContext{})
	if !resB.PerEntryCorrections {
		t.Fatal("entryB on mode with CorrectionsLoaded=true must report PerEntryCorrections=true")
	}
	if len(resB.Corrections) != 0 {
		t.Fatalf("entryB must not inherit entryA's corrections (per-entry only): %+v", resB.Corrections)
	}
	if mr := settle.MatchClaims(resB.Reading, pantrySess); !mr.Shown {
		t.Fatalf("entryB must remain shown at project-pantry: %+v", mr)
	}

	// 4. Class container expands live members via BuildContractMembers and
	// surfaces member exclusions without reading container's own fields.
	cls := &entry.Entry{
		ID: "synth-el-cls", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Class,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic class.",
		Members: []string{entryA.ID},
	}
	resCls := ReadingFromEntriesResolved(srcOn, cls.ID, []*entry.Entry{cls}, settle.ClaimsContext{})
	if !resCls.PerEntryCorrections {
		t.Fatal("class container must report PerEntryCorrections=true")
	}
	if mr := settle.MatchClaims(resCls.Reading, pantrySess); mr.Shown {
		t.Fatalf("member user exclusion must hide class container at project-pantry: %+v", mr)
	}

	// 5. Class container whose members are all missing/dead returns empty
	// groups (never reads the container's own entry-level fields).
	deadCls := &entry.Entry{
		ID: "synth-el-dead-cls", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Class,
		Status: entry.Stable, Origin: entry.SelfReport, Text: "Synthetic empty class.",
		Scopes:  []entry.Scope{{Kind: entry.ScopeGlobal}},
		Members: []string{"synth-missing-member"},
	}
	resDeadCls := ReadingFromEntriesResolved(srcOn, deadCls.ID, []*entry.Entry{deadCls}, settle.ClaimsContext{})
	if len(resDeadCls.Reading.Groups) != 0 {
		t.Fatalf("container with no live members must yield 0 groups, got %d", len(resDeadCls.Reading.Groups))
	}

	// 6. Synthetic line (id != entry.ID) resting on one container still
	// resolves both the line's own corrections and the container's members.
	resSynthLine := ReadingFromEntriesResolved(srcOn, "lr-synth-1", []*entry.Entry{cls}, settle.ClaimsContext{})
	if mr := settle.MatchClaims(resSynthLine.Reading, pantrySess); mr.Shown {
		t.Fatalf("synthetic line over container must inherit member exclusion at project-pantry: %+v", mr)
	}
}

func TestFormatLinesAuditStatsZeroRawText(t *testing.T) {
	const sentinel = "SYNTH_EXITLINE_SENTINEL_8123"
	ev := []entry.Evidence{{
		Source: "S1", Ref: "chats/synth-el-o32", Day: "2026-12-01", Workspace: "project-greenhouse",
		Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
	}}
	e := &entry.Entry{
		ID: "synth-el-over32", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: sentinel, Evidence: ev,
	}
	var corr []settle.ClaimsCorrection
	for i := 1; i <= 33; i++ {
		p := "project-u" + string(rune('0'+i/10)) + string(rune('0'+i%10))
		corr = append(corr, settle.ClaimsCorrection{Event: settle.ApplicabilityCorrection{
			ID:    "u-" + p,
			At:    "2026-12-02T00:00:00Z",
			Type:  settle.ApplicabilityNotHere,
			Place: &settle.Place{System: settle.SystemPersona, Project: p},
		}})
	}
	r := settle.ReadEntryClaims(e, nil, entry.ClaimBirthChannel(e), settle.ClaimsContext{ID: e.ID, Corrections: corr})
	_, stats := FormatLines([]Item{{
		ID:          e.ID,
		Body:        sentinel,
		Reading:     &r,
		Corrections: corr,
	}}, Options{Now: "2026-12-15", HubReincluded: true})

	if stats.UserExclusionsOver32 != 1 || !reflect.DeepEqual(stats.UserExclusionsOver32IDs, []string{e.ID}) {
		t.Fatalf("expected UserExclusionsOver32=1 [%s], got %+v", e.ID, stats)
	}
	raw, err := json.Marshal(stats)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Fatalf("AuditStats JSON exposed raw text: %s", raw)
	}
}

// TestReadingFromEntriesResolvedContractsClassAndMemberNoBypass proves both:
//  1. Pre-fix counterexample: passing a flattened [class, member] list directly
//     to settle.BuildContractMembers leaves member as a top-level entry without
//     class-level user exclusions, so MatchClaims at the excluded project returns
//     Shown=true (bypassing the user exclusion).
//  2. Fixed behavior: exitline.ReadingFromEntriesResolved contracts [class, member]
//     via settle.ContractTopEntries so the class owns its member with class-level
//     corrections intact, and MatchClaims at the excluded project returns Shown=false.
func TestReadingFromEntriesResolvedContractsClassAndMemberNoBypass(t *testing.T) {
	evM := []entry.Evidence{{
		Source: "S1", Ref: "chats/synth-r7-m", Day: "2026-12-01",
		Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
		Authority: entry.AuthDirectSelfStatement,
	}}
	cM := entry.NewClaims()
	obsM, err := entry.NewClaimObs(
		entry.ClaimKey{Sc: []entry.ClaimScope{{K: entry.ScopeGlobal}}, Ss: entry.ClaimStated, D: true},
		"", "", "chats/synth-r7-m", "2026-12-01", false,
		[]entry.ClaimCoord{{S: "S1", Cls: string(entry.SessionDirectHuman), Au: string(entry.AuthDirectSelfStatement), Ro: "user"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cM.Observe(obsM); err != nil {
		t.Fatal(err)
	}
	cM.SetSeen(evM)

	member := &entry.Entry{
		ID: "synth-r7-m1", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic member rule.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, Evidence: evM, Claims: cM,
	}
	cls := &entry.Entry{
		ID: "synth-r7-cls", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Class,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic class rule.",
		Members: []string{member.ID},
	}
	lookup := func(id string) *entry.Entry {
		switch id {
		case cls.ID:
			return cls
		case member.ID:
			return member
		}
		return nil
	}
	clsNotHere := settle.FinalizeApplicabilityLogEvent(settle.ApplicabilityLogEvent{
		At:        "2026-12-02T00:00:00Z",
		Type:      settle.ApplicabilityNotHere,
		Group:     cls.ID,
		Dimension: settle.CorrectionDimensionPlace,
		Place:     &settle.Place{System: settle.SystemPersona, Project: "project-compost"},
		By:        settle.ApplicabilityByUser,
		Basis:     settle.ApplicabilityBasis{Kind: settle.BasisUserSaid, Source: "S1", Ref: "chats/synth-r7-u", Day: "2026-12-02", N: 1},
	})
	compostSess := settle.SessionFacts{
		Place: settle.Place{System: settle.SystemPersona, Project: "project-compost"},
		Actor: settle.ActorWorker,
		Now:   "2026-12-15",
	}

	// Counterexample (pre-fix flattened [cls, member] without ContractTopEntries):
	unpruned := settle.BuildContractMembers([]*entry.Entry{cls, member}, lookup, func(id string) []settle.ClaimsCorrection {
		c, _ := settle.SelectClaimsCorrections([]settle.ApplicabilityLogEvent{clsNotHere}, id, settle.DefaultCorrectionGroupID)
		return c
	}, entry.ClaimBirthChannel, true)
	rFlattened := settle.ReadClaimsMembers(unpruned, settle.ClaimsContext{ID: "ov-synth-r7"})
	mrFlattened := settle.MatchClaims(rFlattened, compostSess)
	if !mrFlattened.Shown {
		t.Fatalf("counterexample precondition failed: unpruned flattened [cls, member] should bypass class exclusion (Shown=true), got %+v", mrFlattened)
	}

	// Fixed path: ReadingFromEntriesResolved contracts [cls, member] -> [cls]
	// before building contract members, honoring class exclusion at project-compost.
	corrIdx := settle.NewApplicabilityCorrectionIndex([]settle.ApplicabilityLogEvent{clsNotHere})
	src := &ClaimsSource{
		Mode:              ClaimsReadOn,
		Lookup:            lookup,
		Corrections:       []settle.ApplicabilityLogEvent{clsNotHere},
		CorrectionIndex:   corrIdx,
		CorrectionsLoaded: true,
	}
	rr := ReadingFromEntriesResolved(src, "ov-synth-r7", []*entry.Entry{cls, member}, settle.ClaimsContext{})
	if !rr.PerEntryCorrections {
		t.Fatal("expected PerEntryCorrections=true")
	}
	mrFixed := settle.MatchClaims(rr.Reading, compostSess)
	if mrFixed.Shown || mrFixed.Reason != "place_corrected" {
		t.Fatalf("fixed ReadingFromEntriesResolved on [cls, member] = %+v, want Shown=false Reason=place_corrected", mrFixed)
	}
}

func TestReadingFromEntriesResolvedDefaultGroupSplitSibling(t *testing.T) {
	ev := []entry.Evidence{{
		Source: "S1", Ref: "chats/synth-ap2", Day: "2026-12-01",
		Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman,
		Authority: entry.AuthDirectSelfStatement,
	}}
	c := entry.NewClaims()
	obs, err := entry.NewClaimObs(
		entry.ClaimKey{Sc: []entry.ClaimScope{{K: entry.ScopeGlobal}}, Ss: entry.ClaimStated, D: true},
		"", "", "chats/synth-ap2", "2026-12-01", false,
		[]entry.ClaimCoord{{S: "S1", Cls: string(entry.SessionDirectHuman), Au: string(entry.AuthDirectSelfStatement), Ro: "user"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Observe(obs); err != nil {
		t.Fatal(err)
	}
	c.SetSeen(ev)
	base := &entry.Entry{
		ID: "synth-base", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic base rule.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, Evidence: ev, Claims: c,
	}
	sibling := &entry.Entry{
		ID: "synth-base-ap2", Facet: entry.Interaction, Kind: entry.KindRule, Grain: entry.Action,
		Status: entry.Stable, Origin: entry.Behavior, Text: "Synthetic split sibling rule.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}}, Evidence: ev, Claims: c,
	}
	evNotHere := settle.FinalizeApplicabilityLogEvent(settle.ApplicabilityLogEvent{
		At:        "2026-12-02T00:00:00Z",
		Type:      settle.ApplicabilityNotHere,
		Group:     "synth-base-ap2",
		Dimension: settle.CorrectionDimensionPlace,
		Place:     &settle.Place{System: settle.SystemPersona, Project: "project-compost"},
		By:        settle.ApplicabilityByUser,
		Basis:     settle.ApplicabilityBasis{Kind: settle.BasisUserSaid, Source: "S1", Ref: "chats/synth-ap2-u", Day: "2026-12-02", N: 1},
	})
	src := &ClaimsSource{
		Mode: ClaimsReadOn,
		Lookup: func(id string) *entry.Entry {
			switch id {
			case sibling.ID:
				return sibling
			case base.ID:
				return base
			default:
				return nil
			}
		},
		CorrectionIndex:   settle.NewApplicabilityCorrectionIndex([]settle.ApplicabilityLogEvent{evNotHere}),
		CorrectionsLoaded: true,
		// GroupOf intentionally nil to verify DefaultCorrectionGroupID preserves entry IDs without stripping -ap<N>.
	}
	rrSibling := ReadingFromEntriesResolved(src, sibling.ID, []*entry.Entry{sibling}, settle.ClaimsContext{})
	if len(rrSibling.Corrections) != 1 || rrSibling.Corrections[0].Event.ID != evNotHere.ID {
		t.Fatalf("split sibling synth-base-ap2 corrections = %+v, want [%s]", rrSibling.Corrections, evNotHere.ID)
	}
	rrBase := ReadingFromEntriesResolved(src, base.ID, []*entry.Entry{base}, settle.ClaimsContext{})
	if len(rrBase.Corrections) != 0 {
		t.Fatalf("base entry synth-base must not claim synth-base-ap2 event, got %+v", rrBase.Corrections)
	}
}
