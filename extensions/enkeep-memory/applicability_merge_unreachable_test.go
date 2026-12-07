package main

import (
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// applicability_merge "on" is not open from outside the code: written in the
// configuration or the environment, the app runs it as shadow, and the exits
// it configures classify as off does.
func TestApplicabilityMergeAppRunsOnAsShadow(t *testing.T) {
	t.Setenv(curate.ApplicabilityMergeEnv, "")
	t.Cleanup(func() { overview.SetExitApplicabilityMerge("") })
	cfg := curate.Defaults()
	cfg.ApplicabilityMerge = curate.ApplicabilityMergeOn
	a := &app{c: &curate.Curator{Cfg: cfg, Loc: time.UTC}}
	folded := applicabilityMergeOnFolded.Load()
	if got := a.applicabilityMergeMode(); got != curate.ApplicabilityMergeShadow {
		t.Fatalf("configuration on: mode %q, want shadow", got)
	}
	if applicabilityMergeOnFolded.Load() <= folded {
		t.Fatal("a configuration on run as shadow was not counted")
	}

	e := &entry.Entry{ID: "ae1", Facet: entry.Persona, Grain: entry.Action, Text: "keeps a calm tone",
		Status: entry.Stable, Origin: entry.Behavior, Tagged: true, First: "2026-11-10", Last: "2026-11-10", Count: 1,
		Evidence: []entry.Evidence{{Source: entry.SrcAsk, Ref: "unit/ae1", Day: "2026-11-10", Quote: "quote keeps a calm tone"}}}
	st := &store.State{Entries: map[string]*entry.Entry{e.ID: e}}
	p := &overview.Pattern{ID: "ov:ae", Facet: string(entry.Persona), Kind: overview.KindProfileCore,
		Lifecycle: overview.Core, RuleType: "boundary", Text: "Keeps a calm tone",
		Categories: []string{entry.CatHealth}, EvidenceIDs: []string{"ae1"}}
	overview.SetExitApplicabilityMerge(curate.ApplicabilityMergeOff)
	off := overview.ExitClass(st, p)
	overview.SetExitApplicabilityMerge(a.applicabilityMergeMode())
	if got := overview.ExitClass(st, p); got != off {
		t.Fatalf("exits configured from configuration on: class %q, off %q", got, off)
	}

	t.Setenv(curate.ApplicabilityMergeEnv, curate.ApplicabilityMergeOn)
	a = &app{c: &curate.Curator{Cfg: curate.Defaults(), Loc: time.UTC}}
	if got := a.applicabilityMergeMode(); got != curate.ApplicabilityMergeShadow {
		t.Fatalf("environment on: mode %q, want shadow", got)
	}
}
