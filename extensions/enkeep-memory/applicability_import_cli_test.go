package main

// Synthetic, offline tests for the applicability-import command. The state,
// input and expectation files are generated in a temporary directory; every
// id is a synth-* placeholder and no entry body or message text is real.

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func synthImportSeedEntry(id string) *entry.Entry {
	return &entry.Entry{
		ID: id, Facet: entry.Interaction, Kind: entry.KindRule, Status: entry.Stable, Origin: entry.Seed,
		Text:   "Synthetic legacy-import rule.",
		Scopes: []entry.Scope{{Kind: entry.ScopeGlobal}},
		Seed: &entry.SeedInfo{Source: "legacy-archive", ID: "r-" + id, Kind: "rule", Confirmed: "2026-11-10",
			Imported: "2026-11-30T00:00:00Z", Text: "Synthetic legacy-import rule."},
	}
}

func synthImportMainEntry(id string) *entry.Entry {
	return &entry.Entry{
		ID: id, Facet: entry.Interaction, Kind: entry.KindRule, Status: entry.Stable, Origin: entry.Behavior,
		Text: "Synthetic main-conversation rule.", First: "2026-12-01", Last: "2026-12-01",
		Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chats/synth-main-" + id, Day: "2026-12-01",
			Who: entry.WhoSelf, Role: "user", SessionClass: entry.SessionDirectHuman}},
	}
}

// buildApplicabilityImportFixture writes a synthetic state directory with
// legacy-import style entries, main-conversation entries, two hard-boundary
// stand-ins, and one fact correction line.
func buildApplicabilityImportFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"synth-60", "synth-69", "synth-55", "synth-3"} {
		st.S.Entries[id] = synthImportSeedEntry(id)
	}
	for _, id := range []string{"synth-51", "synth-62", "synth-84", "synth-12", "synth-74", "synth-58", "synth-70", "synth-hard-a", "synth-hard-b"} {
		st.S.Entries[id] = synthImportMainEntry(id)
	}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendCorrection(dir, settle.CorrectionEvent{
		ID: "ct-synth-fact-1", At: "2026-12-05T08:00:00Z", Type: settle.CorrectionTombstone,
		Slot: "self|career.level", ValueFP: settle.Fingerprint("self|career.level", "synth-level-a"),
		Ref: settle.CorrectionRef{Source: "S1", Ref: "chats/synth-fact-unit", Day: "2026-12-04", N: 2},
		By:  settle.CorrectionByTool,
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func userBasis(ref string) map[string]any {
	return map[string]any{"kind": "user_said", "source": "S1", "ref": ref, "day": "2026-12-06", "n": 1}
}

func readingBasis(ref string) map[string]any {
	return map[string]any{"kind": "draft_ruling", "ref": ref, "day": "2026-12-06"}
}

// synthImportInput is a synthetic one-off batch: narrowings, a reshaped
// main-conversation rule, reading narrowings and two side-by-side pairs.
func synthImportInput() map[string]any {
	return map[string]any{
		"events": []map[string]any{
			{"label": "seed-narrow-a", "entry": "synth-60", "type": "not_applicable_here", "dimension": "actor", "actor": "main", "by": "user", "basis": userBasis("chats/synth-main-u1")},
			{"label": "seed-narrow-b", "entry": "synth-69", "type": "not_applicable_here", "dimension": "actor", "actor": "main", "by": "user", "basis": userBasis("chats/synth-main-u2")},
			{"label": "main-reshape", "entry": "synth-51", "type": "not_applicable_here", "dimension": "place", "all": true, "by": "user", "basis": userBasis("chats/synth-main-u3")},
			{"label": "main-reshape", "entry": "synth-51", "type": "applies_here_too", "dimension": "place", "place": map[string]any{"system": "persona", "task": "chats/synth-task-51"}, "by": "user", "basis": userBasis("chats/synth-main-u3")},
			{"label": "main-reshape", "entry": "synth-51", "type": "not_applicable_here", "dimension": "actor", "all": true, "by": "user", "basis": userBasis("chats/synth-main-u3")},
			{"label": "main-reshape", "entry": "synth-51", "type": "applies_here_too", "dimension": "actor", "actor": "worker", "by": "user", "basis": userBasis("chats/synth-main-u3")},
			{"label": "seed-reading-narrow", "entry": "synth-55", "type": "not_applicable_here", "dimension": "actor", "actor": "main", "by": "reading", "basis": readingBasis("draft/synth-row-55")},
			{"label": "worker-reading-a", "entry": "synth-62", "type": "not_applicable_here", "dimension": "actor", "actor": "worker", "by": "reading", "basis": readingBasis("draft/synth-row-62")},
			{"label": "worker-reading-b", "entry": "synth-84", "type": "not_applicable_here", "dimension": "actor", "actor": "worker", "by": "reading", "basis": readingBasis("draft/synth-row-84")},
		},
		"pairs": []map[string]any{
			{"label": "pair-a", "a": "synth-12", "b": "synth-74", "by": "reading", "basis": readingBasis("draft/synth-pair-1")},
			{"label": "pair-b", "a": "synth-58", "b": "synth-70", "by": "reading", "basis": readingBasis("draft/synth-pair-2")},
		},
	}
}

func synthImportExpect() map[string]any {
	row := func(id, main string) map[string]any { return map[string]any{"entry": id, "main": main} }
	return map[string]any{"entries": []map[string]any{
		row("synth-60", "hidden"), row("synth-69", "hidden"), row("synth-51", "hidden"), row("synth-55", "hidden"),
		row("synth-62", "shown"), row("synth-84", "shown"), row("synth-12", "shown"), row("synth-74", "shown"),
		row("synth-58", "shown"), row("synth-70", "shown"), row("synth-3", "shown"),
		row("synth-hard-a", "shown"), row("synth-hard-b", "shown"),
	}}
}

func writeSynthJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "synth.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// snapshotTree records every file under dir (relative path, mode, bytes).
func snapshotTree(t *testing.T, dir string) string {
	t.Helper()
	var rows []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		row := rel + " " + info.Mode().String()
		if !d.IsDir() {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			row += " " + string(b)
		}
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

func fixedImportClock(t *testing.T) {
	t.Helper()
	old := applicabilityImportNow
	applicabilityImportNow = func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { applicabilityImportNow = old })
}

func applicabilityEntryRow(t *testing.T, rep *applicabilityImportReport, id string) applicabilityImportEntryRow {
	t.Helper()
	for _, r := range rep.Entries {
		if r.Entry == id {
			return r
		}
	}
	t.Fatalf("entry %s not in report %+v", id, rep.Entries)
	return applicabilityImportEntryRow{}
}

// Import: the dry run writes nothing, reports before/after, and matches the
// expectation (the intended hides, nothing else goes from shown to hidden, the
// hard-boundary stand-ins unaffected).
func TestApplicabilityImportDryRunWritesNothing(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	before := snapshotTree(t, dir)
	rep, err := runApplicabilityImport(applicabilityImportOpts{
		StateDir: dir, InputPath: writeSynthJSON(t, synthImportInput()), ExpectPath: writeSynthJSON(t, synthImportExpect()), DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, dir); after != before {
		t.Fatalf("dry run changed the state directory:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if rep.Mode != "dry_run" || rep.Written != 0 || len(rep.Events) != 9 || len(rep.Pairs) != 2 {
		t.Fatalf("report header = mode %s written %d events %d pairs %d", rep.Mode, rep.Written, len(rep.Events), len(rep.Pairs))
	}
	for _, ev := range rep.Events {
		if ev.Status != "new" || !strings.HasPrefix(ev.ID, settle.ApplicabilityLogIDPrefix) {
			t.Errorf("event row %+v", ev)
		}
	}
	if len(rep.Mismatches) != 0 {
		t.Fatalf("mismatches = %+v", rep.Mismatches)
	}
	hidden := append([]string{}, rep.ShownToHidden...)
	sort.Strings(hidden)
	if strings.Join(hidden, ",") != "synth-51,synth-55,synth-60,synth-69" {
		t.Fatalf("shown_to_hidden = %v", hidden)
	}
	if r := applicabilityEntryRow(t, rep, "synth-60"); !r.Before.Shown || r.After.Shown || r.After.Reason != string(settle.HideActorCorrected) || !r.Changed {
		t.Fatalf("synth-60 row = %+v", r)
	}
	if r := applicabilityEntryRow(t, rep, "synth-51"); r.After.Shown || r.After.Reason != string(settle.HideActorCorrected) {
		t.Fatalf("synth-51 must be hidden in the main conversation by the actor narrowing: %+v", r)
	}
	if r := applicabilityEntryRow(t, rep, "synth-62"); !r.After.Shown || r.Changed {
		t.Fatalf("synth-62 (worker-only narrowing) must stay shown in the main conversation: %+v", r)
	}
	for _, id := range []string{"synth-hard-a", "synth-hard-b"} {
		if r := applicabilityEntryRow(t, rep, id); !r.Before.Shown || !r.After.Shown {
			t.Fatalf("%s must be unaffected: %+v", id, r)
		}
	}

	// A wrong expectation is reported, not silently accepted.
	wrong := synthImportExpect()
	wrong["entries"] = append(wrong["entries"].([]map[string]any), map[string]any{"entry": "synth-missing", "main": "shown"})
	wrong["entries"].([]map[string]any)[0]["main"] = "shown"
	rep2, err := runApplicabilityImport(applicabilityImportOpts{
		StateDir: dir, InputPath: writeSynthJSON(t, synthImportInput()), ExpectPath: writeSynthJSON(t, wrong), DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Mismatches) != 2 {
		t.Fatalf("want 2 mismatches, got %+v", rep2.Mismatches)
	}
}

// Import: the same input run twice writes once.
func TestApplicabilityImportTwiceWritesOnce(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	in := writeSynthJSON(t, synthImportInput())
	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: in})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != "write" || rep.Written != 11 || rep.Skipped != 0 {
		t.Fatalf("first run: mode %s written %d skipped %d", rep.Mode, rep.Written, rep.Skipped)
	}
	logBytes, err := os.ReadFile(store.ApplicabilityCorrectionsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	pairBytes, err := os.ReadFile(store.ApplicabilityPairsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(logBytes, []byte("\n")); n != 9 {
		t.Fatalf("log lines = %d, want 9", n)
	}
	if n := bytes.Count(pairBytes, []byte("\n")); n != 2 {
		t.Fatalf("pair lines = %d, want 2", n)
	}
	for _, p := range []string{store.ApplicabilityCorrectionsPath(dir), store.ApplicabilityPairsPath(dir)} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s: perm %o, want 0600", filepath.Base(p), perm)
		}
	}

	// A later run of the same input: nothing new.
	applicabilityImportNow = func() time.Time { return time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC) }
	rep2, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: in})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Written != 0 || rep2.Skipped != 11 {
		t.Fatalf("second run: written %d skipped %d", rep2.Written, rep2.Skipped)
	}
	for _, ev := range rep2.Events {
		if ev.Status != "already_present" {
			t.Fatalf("second run event status %+v", ev)
		}
	}
	logAgain, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir))
	pairAgain, _ := os.ReadFile(store.ApplicabilityPairsPath(dir))
	if !bytes.Equal(logBytes, logAgain) || !bytes.Equal(pairBytes, pairAgain) {
		t.Fatal("the second run changed a file")
	}
	// Written lines read back cleanly and keep their grades.
	events, issues, err := store.LoadApplicabilityCorrections(dir)
	if err != nil || len(issues) != 0 || len(events) != 9 {
		t.Fatalf("read back: %d events, issues %+v, err %v", len(events), issues, err)
	}
	users := 0
	for _, ev := range events {
		if ev.By == settle.ApplicabilityByUser {
			users++
		}
	}
	if users != 6 {
		t.Fatalf("user lines = %d, want 6", users)
	}
}

// Import and pairs: a revoke only appends and restores the earlier result; a
// pair revoke only appends to the pair file; repeating a revoke writes
// nothing.
func TestApplicabilityImportRevokeOnlyAppends(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, synthImportInput())})
	if err != nil {
		t.Fatal(err)
	}
	var target, pairID string
	for _, ev := range rep.Events {
		if ev.Entry == "synth-60" {
			target = ev.ID
		}
	}
	pairID = rep.Pairs[0].ID
	stateBefore, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	logBefore, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir))
	pairsBefore, _ := os.ReadFile(store.ApplicabilityPairsPath(dir))

	// Dry-run revoke: reports the entry coming back, writes nothing.
	dry, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Revoke: target, Reason: "synthetic: speaker mislabelled", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if r := applicabilityEntryRow(t, dry, "synth-60"); r.Before.Shown || !r.After.Shown || dry.Mode != "revoke_dry_run" {
		t.Fatalf("dry revoke row %+v mode %s", r, dry.Mode)
	}
	if b, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir)); !bytes.Equal(b, logBefore) {
		t.Fatal("a dry revoke wrote to the log")
	}

	rv, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: target, Reason: "synthetic: speaker mislabelled"})
	if err != nil {
		t.Fatal(err)
	}
	if rv.Written != 1 || rv.Events[0].Type != string(settle.ApplicabilityRevoke) || rv.Events[0].By != "user" {
		t.Fatalf("revoke report %+v", rv)
	}
	logAfter, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir))
	if !bytes.HasPrefix(logAfter, logBefore) || bytes.Count(logAfter, []byte("\n")) != bytes.Count(logBefore, []byte("\n"))+1 {
		t.Fatal("revoke must append exactly one line and keep every earlier byte")
	}
	if r := applicabilityEntryRow(t, rv, "synth-60"); !r.After.Shown {
		t.Fatalf("synth-60 must be carried again after the revoke: %+v", r)
	}

	again, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: target, Reason: "synthetic: speaker mislabelled"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Written != 0 {
		t.Fatalf("repeating a revoke wrote %d lines", again.Written)
	}

	prv, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: pairID, Reason: "synthetic: not a pair"})
	if err != nil {
		t.Fatal(err)
	}
	pairsAfter, _ := os.ReadFile(store.ApplicabilityPairsPath(dir))
	if prv.Written != 1 || !bytes.HasPrefix(pairsAfter, pairsBefore) || len(pairsAfter) <= len(pairsBefore) {
		t.Fatalf("pair revoke must only append: written %d", prv.Written)
	}
	all, _, _ := store.LoadApplicabilityPairs(dir)
	if active := store.ActiveApplicabilityPairs(all); len(active) != 1 || active[0].A != "synth-58" || active[0].B != "synth-70" {
		t.Fatalf("active pairs after revoke = %+v", active)
	}
	// The paired entries, their ids and evidence are untouched.
	if stateAfter, _ := os.ReadFile(filepath.Join(dir, "state.json")); !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("state.json changed")
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: "ac-synth-unknown", Reason: "x"}); err == nil {
		t.Fatal("revoking an unknown id must fail")
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: target}); err == nil {
		t.Fatal("a revoke without a reason must fail")
	}
}

// Import: a user line without a main-conversation, phone or relayed basis
// refuses the whole batch; so do unknown fields, periodic lines, a reading
// revoke of a user line, and an entry that is not in the state.
func TestApplicabilityImportRefusesWholeBatch(t *testing.T) {
	fixedImportClock(t)
	cases := map[string]func(map[string]any){
		"user line without basis": func(in map[string]any) {
			delete(in["events"].([]map[string]any)[0], "basis")
		},
		"user line from a draft": func(in map[string]any) {
			in["events"].([]map[string]any)[1]["basis"] = readingBasis("draft/synth-x")
		},
		"user line from a coding session": func(in map[string]any) {
			in["events"].([]map[string]any)[1]["basis"] = map[string]any{"kind": "coding_session", "ref": "agents/synth-x", "day": "2026-12-06"}
		},
		"body text field": func(in map[string]any) {
			in["events"].([]map[string]any)[0]["text"] = "synthetic body"
		},
		"periodic line": func(in map[string]any) {
			e := in["events"].([]map[string]any)[6]
			e["by"] = "periodic"
			e["basis"] = map[string]any{"kind": "periodic_suggestion", "ref": "suggestions/synth-1", "day": "2026-12-06"}
		},
		"reading widens everywhere": func(in map[string]any) {
			e := in["events"].([]map[string]any)[6]
			e["type"] = "applies_here_too"
			delete(e, "actor")
			e["all"] = true
		},
		"user said from a coding-session source": func(in map[string]any) {
			in["events"].([]map[string]any)[1]["basis"] = map[string]any{"kind": "user_said", "source": "S3", "ref": "chats/synth-x", "day": "2026-12-06"}
		},
		"user said from an agents ref": func(in map[string]any) {
			in["events"].([]map[string]any)[1]["basis"] = map[string]any{"kind": "user_said", "source": "S1", "ref": "agents/synth-host/s1", "day": "2026-12-06"}
		},
		"user said from a draft ref": func(in map[string]any) {
			in["events"].([]map[string]any)[1]["basis"] = map[string]any{"kind": "user_said", "ref": "draft/synth-row-x", "day": "2026-12-06"}
		},
		"reading widens a whole system": func(in map[string]any) {
			e := in["events"].([]map[string]any)[6]
			e["type"] = "applies_here_too"
			e["dimension"] = "place"
			delete(e, "actor")
			e["place"] = map[string]any{"system": "persona"}
		},
		"unknown entry": func(in map[string]any) {
			in["events"].([]map[string]any)[0]["entry"] = "synth-not-in-state"
		},
		"unknown pair entry": func(in map[string]any) {
			in["pairs"].([]map[string]any)[0]["a"] = "synth-not-in-state"
		},
		"revoke of an unknown id": func(in map[string]any) {
			in["events"] = append(in["events"].([]map[string]any), map[string]any{
				"entry": "synth-60", "type": "revoke_applicability", "revokes": "ac-synth-unknown", "by": "user", "basis": userBasis("chats/synth-main-u9"),
			})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir := buildApplicabilityImportFixture(t)
			before := snapshotTree(t, dir)
			in := synthImportInput()
			mutate(in)
			if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, in)}); err == nil {
				t.Fatal("batch accepted, want refused")
			}
			if after := snapshotTree(t, dir); after != before {
				t.Fatal("a refused batch changed the state directory")
			}
		})
	}

	// A reading revoke of a user line already in the log is refused too.
	dir := buildApplicabilityImportFixture(t)
	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, synthImportInput())})
	if err != nil {
		t.Fatal(err)
	}
	userID := rep.Events[0].ID
	bad := map[string]any{"events": []map[string]any{{
		"entry": "synth-60", "type": "revoke_applicability", "revokes": userID, "by": "reading", "basis": readingBasis("draft/synth-row-60"),
	}}}
	logBefore, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir))
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, bad)}); err == nil {
		t.Fatal("a reading revoke of a user line must be refused")
	}
	if logAfter, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir)); !bytes.Equal(logBefore, logAfter) {
		t.Fatal("a refused revoke wrote to the log")
	}

	// A revoke that names a line of another entry group would never take
	// effect, so it is refused.
	cross := map[string]any{"events": []map[string]any{{
		"entry": "synth-69", "type": "revoke_applicability", "revokes": userID, "by": "user", "basis": userBasis("chats/synth-main-u9"),
	}}}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, cross)}); err == nil {
		t.Fatal("a revoke across entry groups must be refused")
	}
	// Anything after the one JSON object in the input is refused.
	raw, err := json.Marshal(synthImportInput())
	if err != nil {
		t.Fatal(err)
	}
	trailing := filepath.Join(t.TempDir(), "trailing.json")
	if err := os.WriteFile(trailing, append(raw, []byte(` {"events":[]}`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, InputPath: trailing}); err == nil {
		t.Fatal("trailing content after the input object must be refused")
	}
	if logAfter, _ := os.ReadFile(store.ApplicabilityCorrectionsPath(dir)); !bytes.Equal(logBefore, logAfter) {
		t.Fatal("a refused batch wrote to the log")
	}
}

// Acceptance: the fact correction file and what its readers produce are
// byte-identical before and after a full import, revoke and pair run.
func TestApplicabilityImportLeavesFactCorrectionReadersUnchanged(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	snapshot := func() (raw, read, selfCard []byte) {
		raw, err := os.ReadFile(store.CorrectionsPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		events, issues, err := store.LoadCorrectionIssues(dir)
		if err != nil {
			t.Fatal(err)
		}
		read, _ = json.Marshal(struct {
			E []settle.CorrectionEvent `json:"e"`
			I []settle.DecodeIssue     `json:"i"`
		}{events, issues})
		st, err := store.Load(filepath.Join(dir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		selfCard, _ = json.Marshal(w2SlotInputsFromStateWithSharedClaims(st, dir, "2026-12-07", buildSharedClaimsInput(st, dir, curate.NormalizeClaimsRead(os.Getenv(curate.ClaimsReadEnv)), nil, nil, false), nil))
		return raw, read, selfCard
	}
	raw1, read1, card1 := snapshot()

	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, synthImportInput())})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: rep.Events[0].ID, Reason: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: rep.Pairs[0].ID, Reason: "synthetic"}); err != nil {
		t.Fatal(err)
	}

	raw2, read2, card2 := snapshot()
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("corrections.jsonl changed")
	}
	if !bytes.Equal(read1, read2) {
		t.Fatal("the corrections.jsonl reader output changed")
	}
	if !bytes.Equal(card1, card2) {
		t.Fatal("the self-card slot inputs changed")
	}
}

// The command entry point parses its flags and refuses ambiguous use.
func TestApplicabilityImportCmdFlags(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	if err := applicabilityImportCmd([]string{"-state", dir}); err == nil {
		t.Fatal("neither -in nor -revoke must fail")
	}
	if err := applicabilityImportCmd([]string{"-state", dir, "-in", "x", "-revoke", "y"}); err == nil {
		t.Fatal("both -in and -revoke must fail")
	}
	if err := applicabilityImportCmd([]string{"-in", "x"}); err == nil {
		t.Fatal("missing -state must fail")
	}
	before := snapshotTree(t, dir)
	stdout := os.Stdout
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	os.Stdout = devnull
	err = applicabilityImportCmd([]string{"-state", dir, "-in", writeSynthJSON(t, synthImportInput()), "-dry-run"})
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	if snapshotTree(t, dir) != before {
		t.Fatal("-dry-run through the command wrote to the state directory")
	}
}

// runImportCmdJSON runs the command entry point and decodes the report it
// prints. A failed run returns its error and no report.
func runImportCmdJSON(t *testing.T, args ...string) (*applicabilityImportReport, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "report-*.json")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	runErr := applicabilityImportCmd(args)
	os.Stdout = stdout
	if runErr != nil {
		return nil, runErr
	}
	raw, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	var rep applicabilityImportReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("decode report: %v\n%s", err, raw)
	}
	return &rep, nil
}

// The command reads by default and writes only with -apply; a stray
// positional argument and an expectation that does not hold both refuse to
// write.
func TestApplicabilityImportCmdWritesOnlyWithApply(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	in := writeSynthJSON(t, synthImportInput())
	before := snapshotTree(t, dir)

	rep, err := runImportCmdJSON(t, "-state", dir, "-in", in)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != "dry_run" || rep.Written != 0 || snapshotTree(t, dir) != before {
		t.Fatalf("without -apply the command must only read: mode %s written %d", rep.Mode, rep.Written)
	}
	if _, err := runImportCmdJSON(t, "-state", dir, "-in", in, "dry-run"); err == nil {
		t.Fatal("a stray positional argument must be refused")
	}
	if _, err := runImportCmdJSON(t, "-state", dir, "-in", in, "-apply", "extra"); err == nil {
		t.Fatal("a stray positional argument after -apply must be refused")
	}
	wrong := synthImportExpect()
	wrong["entries"].([]map[string]any)[0]["main"] = "shown"
	if _, err := runImportCmdJSON(t, "-state", dir, "-in", in, "-expect", writeSynthJSON(t, wrong), "-apply"); err == nil {
		t.Fatal("-apply with an expectation that does not hold must be refused")
	}
	if snapshotTree(t, dir) != before {
		t.Fatal("a refused run changed the state directory")
	}

	rep, err = runImportCmdJSON(t, "-state", dir, "-in", in, "-expect", writeSynthJSON(t, synthImportExpect()), "-apply")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != "write" || rep.Written != 11 {
		t.Fatalf("-apply: mode %s written %d", rep.Mode, rep.Written)
	}
}

// The before/after report reads a global scope on an old entry as the old
// default fill unless told otherwise, and always does so for an entry marked
// as default-filled: a legacy-import rule keeps its source note.
func TestApplicabilityImportLegacyGlobalCite(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	in := writeSynthJSON(t, synthImportInput())
	yes, no := true, false
	expectCite := func(cite *bool) string {
		return writeSynthJSON(t, map[string]any{"entries": []map[string]any{{"entry": "synth-3", "main": "shown", "cite": cite}}})
	}

	rep, err := runImportCmdJSON(t, "-state", dir, "-in", in, "-expect", expectCite(&yes))
	if err != nil {
		t.Fatal(err)
	}
	if r := applicabilityEntryRow(t, rep, "synth-3"); !r.After.Shown || !r.After.Cite || len(rep.Mismatches) != 0 {
		t.Fatalf("default: a legacy-import rule must be shown with its source note: %+v mismatches %+v", r, rep.Mismatches)
	}
	rep, err = runImportCmdJSON(t, "-state", dir, "-in", in, "-expect", expectCite(&no))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Mismatches) != 1 {
		t.Fatalf("default: cite=false must be reported as a mismatch: %+v", rep.Mismatches)
	}
	rep, err = runImportCmdJSON(t, "-state", dir, "-in", in, "-legacy-global=false", "-expect", expectCite(&no))
	if err != nil {
		t.Fatal(err)
	}
	if r := applicabilityEntryRow(t, rep, "synth-3"); !r.After.Shown || r.After.Cite || len(rep.Mismatches) != 0 {
		t.Fatalf("-legacy-global=false: an explicit global carries no source note: %+v mismatches %+v", r, rep.Mismatches)
	}

	// An entry marked as default-filled reads as unstated even with
	// -legacy-global=false.
	e := synthImportSeedEntry("synth-defaulted")
	e.ScopeDefaulted = true
	plain := synthImportSeedEntry("synth-explicit")
	emptyIdx := settle.NewApplicabilityCorrectionIndex(nil)
	emptyClaims := buildSharedClaimsInputFromLog(nil, curate.ClaimsReadOff, nil, nil, nil)
	if got := applicabilityMainMatchIndexed(e, emptyClaims, emptyIdx, false, "2026-12-07", curate.ClaimsReadOff); !got.Shown || !got.Cite {
		t.Fatalf("a default-filled global must keep its source note: %+v", got)
	}
	if got := applicabilityMainMatchIndexed(plain, emptyClaims, emptyIdx, false, "2026-12-07", curate.ClaimsReadOff); !got.Shown || got.Cite {
		t.Fatalf("an explicit global with legacy reading off carries no source note: %+v", got)
	}
}

// A mistaken revoke can itself be revoked: the entry goes back to the result
// of the original correction, and repeating that revoke writes nothing.
func TestApplicabilityImportRevokeOfRevoke(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	rep, err := runImportCmdJSON(t, "-state", dir, "-in", writeSynthJSON(t, synthImportInput()), "-apply")
	if err != nil {
		t.Fatal(err)
	}
	var target string
	for _, ev := range rep.Events {
		if ev.Entry == "synth-60" {
			target = ev.ID
		}
	}
	rv, err := runImportCmdJSON(t, "-state", dir, "-revoke", target, "-reason", "synthetic: wrong call", "-apply")
	if err != nil {
		t.Fatal(err)
	}
	if r := applicabilityEntryRow(t, rv, "synth-60"); !r.After.Shown {
		t.Fatalf("after the revoke synth-60 must be carried: %+v", r)
	}
	back, err := runImportCmdJSON(t, "-state", dir, "-revoke", rv.Events[0].ID, "-reason", "synthetic: the revoke was the mistake", "-apply")
	if err != nil {
		t.Fatalf("revoking a revoke must be allowed: %v", err)
	}
	if back.Written != 1 {
		t.Fatalf("revoke of a revoke wrote %d lines", back.Written)
	}
	if r := applicabilityEntryRow(t, back, "synth-60"); r.After.Shown || r.After.Reason != string(settle.HideActorCorrected) {
		t.Fatalf("after revoking the revoke synth-60 must be hidden again: %+v", r)
	}
	// The pair file: a revoke of a pair revoke brings the pair back.
	prv, err := runImportCmdJSON(t, "-state", dir, "-revoke", rep.Pairs[0].ID, "-reason", "synthetic: not a pair", "-apply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runImportCmdJSON(t, "-state", dir, "-revoke", prv.Pairs[0].ID, "-reason", "synthetic: it was a pair", "-apply"); err != nil {
		t.Fatalf("revoking a pair revoke must be allowed: %v", err)
	}
	all, _, _ := store.LoadApplicabilityPairs(dir)
	if active := store.ActiveApplicabilityPairs(all); len(active) != 2 {
		t.Fatalf("both pairs must be active again: %+v", active)
	}
}

func synthImportLevelEntry(id, value, ref string) *entry.Entry {
	return &entry.Entry{
		ID: id, Facet: entry.Persona, Grain: entry.Action, Type: "career.level",
		Text:    "Synthetic slot entry " + id,
		Subject: "self", Predicate: "career.level", Target: value,
		Status: entry.Stable, First: "2026-12-01", Last: "2026-12-04",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: ref, Day: "2026-12-01", N: 2, Who: entry.WhoSelf, Role: "user"}},
	}
}

// The shadow settlement report and the history lane's slot settlement read
// corrections.jsonl only: an import, a revoke and a pair revoke leave both of
// their results byte-identical.
func TestApplicabilityImportLeavesShadowAndHistoryReadersUnchanged(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.S.Entries["synth-level-1"] = synthImportLevelEntry("synth-level-1", "synth-level-a", "chats/synth-fact-unit")
	st.S.Entries["synth-level-2"] = synthImportLevelEntry("synth-level-2", "synth-level-b", "chats/synth-fact-unit-2")
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	snapshot := func() (shadow, hist []byte) {
		t.Helper()
		st, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg := curate.Defaults()
		cfg.SettleV2 = curate.SettleV2Shadow
		c := &curate.Curator{St: st, Cfg: cfg, Loc: time.UTC, Now: func() time.Time { return fixed }}
		rep, err := c.RunSettleV2("2026-12-07", &store.Run{ID: "synth-run", Kind: "daily", Period: "2026-12-07", Counts: map[string]int{}})
		if err != nil || rep == nil {
			t.Fatalf("shadow report: rep=%v err=%v", rep, err)
		}
		if len(rep.Slots) == 0 {
			t.Fatal("the shadow report must cover the synthetic slot")
		}
		shadow, _ = json.Marshal(rep)

		corrections, _, err := store.LoadCorrections(dir)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(st.S.Entries))
		for id := range st.S.Entries {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		population := make([]*entry.Entry, 0, len(ids))
		for _, id := range ids {
			population = append(population, st.S.Entries[id])
		}
		p := &history.UnitProjection{AsOf: "2026-12-07", Entries: []*entry.Entry{
			synthImportLevelEntry("synth-hist-1", "synth-level-a", "chats/synth-fact-unit"),
			synthImportLevelEntry("synth-hist-2", "synth-level-c", "chats/synth-hist-unit"),
		}}
		history.SettleUnitProjection(p, population, corrections, "2026-12-07", nil)
		hist, _ = json.Marshal(p)
		return shadow, hist
	}
	shadow1, hist1 := snapshot()

	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, synthImportInput())})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: rep.Events[0].ID, Reason: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, Revoke: rep.Pairs[0].ID, Reason: "synthetic"}); err != nil {
		t.Fatal(err)
	}

	shadow2, hist2 := snapshot()
	if !bytes.Equal(shadow1, shadow2) {
		t.Fatalf("the shadow settlement report changed:\nbefore %s\nafter  %s", shadow1, shadow2)
	}
	if !bytes.Equal(hist1, hist2) {
		t.Fatalf("the history slot settlement changed:\nbefore %s\nafter  %s", hist1, hist2)
	}
}

// A place exclusion at a bare system root is how a "not applicable here" said
// in the main conversation would have to be stored, and the input cannot tell
// it from an explicit whole-system statement. Such a line is not imported yet:
// the whole batch is refused with the reason and nothing is written. A place
// exclusion at a concrete project still imports.
func TestApplicabilityImportRefusesMainConversationPlaceExclusion(t *testing.T) {
	fixedImportClock(t)
	for name, by := range map[string]string{"user": "user", "reading": "reading"} {
		t.Run(name, func(t *testing.T) {
			dir := buildApplicabilityImportFixture(t)
			before := snapshotTree(t, dir)
			in := synthImportInput()
			e := in["events"].([]map[string]any)[0]
			e["dimension"] = "place"
			delete(e, "actor")
			e["place"] = map[string]any{"system": "persona", "space": " "}
			if by == "reading" {
				e["by"] = "reading"
				e["basis"] = readingBasis("draft/synth-row-x")
			}
			_, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, in)})
			if err == nil || !strings.Contains(err.Error(), "main-conversation place exclusions are not supported yet") {
				t.Fatalf("want the batch refused with the reason, got %v", err)
			}
			if snapshotTree(t, dir) != before {
				t.Fatal("a refused batch changed the state directory")
			}
		})
	}

	dir := buildApplicabilityImportFixture(t)
	in := map[string]any{"events": []map[string]any{{
		"entry": "synth-3", "type": "not_applicable_here", "dimension": "place",
		"place": map[string]any{"system": "persona", "project": "project-alpha"}, "by": "user", "basis": userBasis("chats/synth-said-p1"),
	}}}
	rep, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, Apply: true, InputPath: writeSynthJSON(t, in)})
	if err != nil {
		t.Fatalf("a project place exclusion must import: %v", err)
	}
	if rep.Written != 1 {
		t.Fatalf("written %d, want 1", rep.Written)
	}
	if r := applicabilityEntryRow(t, rep, "synth-3"); !r.After.Shown || r.Changed {
		t.Fatalf("a project exclusion must leave the main conversation as it was: %+v", r)
	}
}

func TestApplicabilityImportClaimsReadSwitch(t *testing.T) {
	fixedImportClock(t)
	dir := buildApplicabilityImportFixture(t)
	in := map[string]any{"events": []map[string]any{{
		"label":     "main-space-excl",
		"entry":     "synth-51",
		"type":      "not_applicable_here",
		"dimension": "place",
		"place":     map[string]any{"system": "persona", "space": "main"},
		"by":        "user",
		"basis":     userBasis("chats/synth-main-u9"),
	}}}
	inPath := writeSynthJSON(t, in)

	t.Setenv(curate.ClaimsReadEnv, "")
	repBase, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, InputPath: inPath})
	if err != nil {
		t.Fatalf("unset env run: %v", err)
	}
	if repBase.ClaimsRead != curate.ClaimsReadOff || repBase.ClaimsReadSource != claimsReadSourceDefault {
		t.Fatalf("unset env mode/source = (%q, %q), want (off, default)", repBase.ClaimsRead, repBase.ClaimsReadSource)
	}
	baseStrip := *repBase
	baseStrip.ClaimsRead = ""
	baseStrip.ClaimsReadSource = ""
	baseJSON, err := json.Marshal(&baseStrip)
	if err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{curate.ClaimsReadOff, curate.ClaimsReadShadow} {
		t.Setenv(curate.ClaimsReadEnv, mode)
		repMode, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, InputPath: inPath})
		if err != nil {
			t.Fatalf("mode %s run: %v", mode, err)
		}
		if repMode.ClaimsRead != mode || repMode.ClaimsReadSource != claimsReadSourceEnv {
			t.Fatalf("mode %s mode/source = (%q, %q), want (%q, env)", mode, repMode.ClaimsRead, repMode.ClaimsReadSource, mode)
		}
		modeStrip := *repMode
		modeStrip.ClaimsRead = ""
		modeStrip.ClaimsReadSource = ""
		gotJSON, err := json.Marshal(&modeStrip)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(baseJSON, gotJSON) {
			t.Fatalf("mode %s output diverged from legacy baseline:\nwant: %s\ngot:  %s", mode, baseJSON, gotJSON)
		}
		if r := applicabilityEntryRow(t, repMode, "synth-51"); !r.After.Shown {
			t.Fatalf("mode %s must keep legacy main match behavior (Shown=true), got %+v", mode, r)
		}
	}

	t.Setenv(curate.ClaimsReadEnv, curate.ClaimsReadOn)
	repOn, err := runApplicabilityImport(applicabilityImportOpts{StateDir: dir, InputPath: inPath})
	if err != nil {
		t.Fatalf("mode on run: %v", err)
	}
	if repOn.ClaimsRead != curate.ClaimsReadOn || repOn.ClaimsReadSource != claimsReadSourceEnv {
		t.Fatalf("mode on mode/source = (%q, %q), want (on, env)", repOn.ClaimsRead, repOn.ClaimsReadSource)
	}
	if r := applicabilityEntryRow(t, repOn, "synth-51"); !r.Before.Shown || r.After.Shown || !r.Changed {
		t.Fatalf("mode on must hide main-space-excluded entry in main conversation, got %+v", r)
	}
}
