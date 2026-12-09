package main

// exit-audit: a read-only audit of the exits against the three applicability
// readings and the user's past applicability corrections. It is separate
// from exit-gate: exit-gate checks the self-card surface and decides a
// deployment; exit-audit reports on the per-turn set the hub delivers now (or
// on a candidate list), on the exit files a compile would write, and on the
// applicability correction log. Nothing in the state directory is written.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitaudit"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	exits "github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/export"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona/sdk/go/wire"
)

// ErrExitAuditFailed is returned when one or more of the audit's hard checks
// is not at zero; main maps it to exit code 1.
var ErrExitAuditFailed = errors.New("exit audit checks failed")

// exitAuditPerTurn names the per-turn standing set in the report; the exit
// files are named by their path.
const exitAuditPerTurn = "per_turn"

// exitAuditGroupOf maps an entry id to its same-text group key: the one the
// applicability import uses, so the audit reads the log as it was written.
var exitAuditGroupOf = applicabilityImportGroupOf

// exitAuditDefaultWireHubCaps is the default comma-separated Hub capability
// list assumed by offline exit-audit wire evaluation.
const exitAuditDefaultWireHubCaps = wire.HubCapabilityMemoryApplicability + "," + wire.HubCapabilityMemoryApplicabilityReincluded

// exitAuditOpts are the command's options.
type exitAuditOpts struct {
	State         string
	Today         string
	Lang          string
	ResidentBytes int
	List          string
	LineStats     string
	WireHubCaps   string
}

// exitAuditCmd: enkeep-memory exit-audit -state <state dir|state.json> [-today YYYY-MM-DD] [-lang zh-Hans|en]
// [-resident-bytes N] [-list legacy|core15] [-line-stats <file>] [-wire-hub-caps <caps|none>]
func exitAuditCmd(args []string) error {
	fs := flag.NewFlagSet("exit-audit", flag.ContinueOnError)
	var o exitAuditOpts
	fs.StringVar(&o.State, "state", "", "state directory containing state.json, or a state.json file (read only)")
	fs.StringVar(&o.Today, "today", "", "as-of day YYYY-MM-DD (default: latest active day)")
	fs.StringVar(&o.Lang, "lang", "zh-Hans", "language of the generated lines: zh-Hans or en")
	fs.IntVar(&o.ResidentBytes, "resident-bytes", 0, "per-turn budget in bytes as configured on the hub (required with -list legacy; core15 defaults to its own total budget)")
	fs.StringVar(&o.List, "list", memsrc.StandingProfileLegacy, "which per-turn list to audit: legacy (the live default) or core15")
	fs.StringVar(&o.LineStats, "line-stats", "", "optional JSON file with the unified line formatter's counts")
	fs.StringVar(&o.WireHubCaps, "wire-hub-caps", exitAuditDefaultWireHubCaps, "comma-separated hub capabilities assumed for offline wire-applicability audit (memory_applicability,memory_applicability_reincluded, or none)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if strings.TrimSpace(o.State) == "" {
		return fmt.Errorf("-state is required")
	}
	rep, err := runExitAudit(o)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	if !rep.Pass {
		return ErrExitAuditFailed
	}
	return nil
}

// exitAuditAllocMode maps the -list value onto the compile's selection mode.
func exitAuditAllocMode(list string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(list)) {
	case "", memsrc.StandingProfileLegacy:
		return "", nil
	case memsrc.StandingProfileCore15:
		return memsrc.StandingProfileCore15, nil
	}
	return "", fmt.Errorf("-list %q: want %s or %s", list, memsrc.StandingProfileLegacy, memsrc.StandingProfileCore15)
}

// exitAuditRoom is the per-turn room to compile at. The legacy list is
// compiled at the budget the hub is configured with, which the state does not
// record: it must be given, never guessed. The core15 list has its own total
// budget, used when none is given.
func exitAuditRoom(mode string, n int) (int, error) {
	switch {
	case n < 0:
		return 0, fmt.Errorf("-resident-bytes %d: must not be negative", n)
	case n > 0:
		return memsrc.ClampResidentBytes(n), nil
	case mode == memsrc.StandingProfileCore15:
		return memsrc.Core15TotalBudgetBytes, nil
	}
	return 0, fmt.Errorf("-resident-bytes is required with -list %s: give the per-turn budget the hub is configured with", memsrc.StandingProfileLegacy)
}

// exitAuditNotSeen is what the exits take into account that an offline
// audit of the state does not see; the report lists it.
var exitAuditNotSeen = []string{
	"live_delta: the hub's in-session additions to the per-turn set",
	"rulebook_dedupe: the hub's rulebook de-duplication",
	"shared_tombstones: entries deleted through the hub's shared tombstones",
	"main_space_names: the main conversation's configured space names",
	"todo_closed: to-do close days, for lines that end with a to-do",
	"worker_handoff: what the hub hands a worker",
}

// exitAuditNotSeenLineStats is listed when the line formatter's counts are
// not in the report: with the unified line switch off nothing counts the
// lines left out whole over budget, and none were passed with -line-stats.
const exitAuditNotSeenLineStats = "over_budget_lines: whole lines left out over budget are not counted with the unified line switch off; pass -line-stats to report them"

// exitAuditNotSeenFor is what this audit does not see, given the formatter's
// counts passed in (nil when none) and whether the unified line switch was on
// for the per-turn compile. The audit compiles with it off, as the hub runs.
func exitAuditNotSeenFor(stats *exitline.AuditStats, unifiedLine bool) []string {
	out := append([]string{}, exitAuditNotSeen...)
	if stats == nil && !unifiedLine {
		out = append(out, exitAuditNotSeenLineStats)
	}
	return out
}

// exitAuditExtras assembles the shared offline per-turn extras once so both
// per-turn candidate auditing and offline wire-applicability auditing read the
// exact same projection.
func exitAuditExtras(st *store.State, src offlineExitSources, today, lang string) []memsrc.Extra {
	return offlineExitExtras(st, src, offlinePersonPortraits(st, nil, today, lang), today, ledger.DefaultPolicy())
}

func exitAuditCandidatesWithExtras(st *store.State, extras []memsrc.Extra, today string, room int, mode string) []memsrc.Candidate {
	cands, _ := memsrc.CompileResidentWithOptions(st, extras, room, memsrc.CompileOptions{AsOfDay: today, AllocMode: mode})
	return cands
}

// exitAuditCandidates compiles the per-turn list the audit reads: the
// extras every offline command shares, at the given room and list.
func exitAuditCandidates(st *store.State, src offlineExitSources, today, lang string, room int, mode string) []memsrc.Candidate {
	return exitAuditCandidatesWithExtras(st, exitAuditExtras(st, src, today, lang), today, room, mode)
}

// parseExitAuditWireHubCaps parses -wire-hub-caps into a canonical capability
// list. Empty input defaults to both memory_applicability and
// memory_applicability_reincluded; "none" means an empty capability set.
func parseExitAuditWireHubCaps(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []string{wire.HubCapabilityMemoryApplicability, wire.HubCapabilityMemoryApplicabilityReincluded}, nil
	}
	if strings.EqualFold(s, "none") {
		return []string{}, nil
	}
	var hasApp, hasReinc bool
	for _, part := range strings.Split(s, ",") {
		tok := strings.TrimSpace(part)
		switch tok {
		case "":
			return nil, fmt.Errorf("-wire-hub-caps %q: empty capability token", raw)
		case wire.HubCapabilityMemoryApplicability:
			hasApp = true
		case wire.HubCapabilityMemoryApplicabilityReincluded:
			hasReinc = true
		default:
			return nil, fmt.Errorf("-wire-hub-caps %q: unknown capability %q (want %s, %s, or none)",
				raw, tok, wire.HubCapabilityMemoryApplicability, wire.HubCapabilityMemoryApplicabilityReincluded)
		}
	}
	caps := make([]string, 0, 2)
	if hasApp {
		caps = append(caps, wire.HubCapabilityMemoryApplicability)
	}
	if hasReinc {
		caps = append(caps, wire.HubCapabilityMemoryApplicabilityReincluded)
	}
	return caps, nil
}

// exitAuditWireHubPage calls memsrc.HubPageWith for offline wire-boundary
// evaluation (overridable in tests to simulate page evaluation errors).
var exitAuditWireHubPage = func(st *store.State, extras []memsrc.Extra, p memsrc.Params) (memsrc.Result, memsrc.Counts, error) {
	return memsrc.HubPageWith(st, nil, extras, p)
}

// exitAuditWireApplicability recomputes wire-applicability omission, degradation,
// and fold self-check violation counts offline through the exact same
// memsrc.HubPageWith wire-boundary function used on the service path, reusing
// the shared offline extras, the applicability correction log, and the assumed
// Hub capability list.
func exitAuditWireApplicability(st *store.State, extras []memsrc.Extra, today string, room int, mode string, log []settle.ApplicabilityLogEvent, groupOf func(string) string, hubCaps []string) (*exitaudit.WireAssumptions, *memsrc.WireApplicabilityAudit) {
	return exitAuditWireApplicabilityWithPlaces(st, extras, today, room, mode, log, groupOf, hubCaps, nil)
}

func exitAuditWireApplicabilityWithPlaces(st *store.State, extras []memsrc.Extra, today string, room int, mode string, log []settle.ApplicabilityLogEvent, groupOf func(string) string, hubCaps []string, sidecar *wirePlacesSidecar) (*exitaudit.WireAssumptions, *memsrc.WireApplicabilityAudit) {
	if !memsrc.HubSupportsWireApplicability(hubCaps) {
		assumptions, audit, _ := exitaudit.ResolveWireEvaluation(hubCaps, nil, nil)
		return assumptions, audit
	}
	hubReincluded := memsrc.HubSupportsWireReincluded(hubCaps)
	selectCorrs := func(id string) []settle.ClaimsCorrection {
		sel, _ := settle.SelectApplicabilityCorrections(log, id, groupOf)
		if len(sel) == 0 {
			return nil
		}
		out := make([]settle.ClaimsCorrection, 0, len(sel))
		for _, c := range sel {
			out = append(out, settle.ClaimsCorrection{Event: c, Reading: !c.DirectUser})
		}
		return out
	}
	reader := func(_ *exitline.ClaimsSource, id string, backing []*entry.Entry, base settle.ClaimsContext) exitline.ResolvedReading {
		var corrs []settle.ClaimsCorrection
		if len(backing) == 1 && backing[0] != nil {
			corrs = selectCorrs(backing[0].ID)
			if id != "" && id != backing[0].ID {
				seen := make(map[string]bool, len(corrs))
				for _, c := range corrs {
					if c.Event.ID != "" {
						seen[c.Event.ID] = true
					}
				}
				for _, c := range selectCorrs(id) {
					if c.Event.ID != "" && seen[c.Event.ID] {
						continue
					}
					corrs = append(corrs, c)
				}
			}
		} else {
			corrs = selectCorrs(id)
		}
		ctx := base
		ctx.Corrections = corrs
		return exitline.ResolvedReading{
			Reading:             exitline.ReadingFromEntries(id, backing, ctx),
			Corrections:         corrs,
			PerEntryCorrections: true,
		}
	}
	var projects []entry.KBProject
	if st != nil && st.Exits != nil {
		projects = st.Exits.Projects
	}
	var sessions map[string]memsrc.WireSessionPlace
	var conversations map[string]memsrc.WireConversationPlace
	if sidecar != nil {
		sessions = sidecar.Sessions
		conversations = sidecar.Conversations
	}
	_, counts, err := exitAuditWireHubPage(st, extras, memsrc.Params{
		Contribution:      memorySourceID,
		Limit:             1,
		ResidentBytes:     room,
		AsOfDay:           today,
		StandingProfile:   mode,
		WireApplicability: true,
		WireHubReincluded: hubReincluded,
		WireBase: memsrc.WireReadingBase{
			KnownProjects: exitAuditKnownProjects(st),
		},
		WireReader:     reader,
		WirePlaceIndex: memsrc.BuildWirePlaceIndex(projects, nil, sessions, conversations),
	})
	assumptions, audit, _ := exitaudit.ResolveWireEvaluation(hubCaps, counts.WireAudit, err)
	return assumptions, audit
}

// runExitAudit loads the state read-only, compiles the per-turn standing set,
// reads the applicability correction log and runs the audit.
func runExitAudit(o exitAuditOpts) (*exitaudit.Report, error) {
	mode, err := exitAuditAllocMode(o.List)
	if err != nil {
		return nil, err
	}
	room, err := exitAuditRoom(mode, o.ResidentBytes)
	if err != nil {
		return nil, err
	}
	wireHubCaps, err := parseExitAuditWireHubCaps(o.WireHubCaps)
	if err != nil {
		return nil, err
	}
	stPath, dir := o.State, o.State
	if info, err := os.Stat(o.State); err == nil && !info.IsDir() {
		dir = filepath.Dir(o.State)
	} else {
		stPath = filepath.Join(o.State, "state.json")
	}
	var stats *exitline.AuditStats
	if strings.TrimSpace(o.LineStats) != "" {
		if stats, err = loadExitAuditLineStats(o.LineStats); err != nil {
			return nil, err
		}
	}
	st, err := readState(stPath)
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	today := strings.TrimSpace(o.Today)
	if today == "" {
		if len(st.ActiveDays) > 0 {
			today = st.ActiveDays[len(st.ActiveDays)-1]
		} else {
			today = time.Now().Format("2006-01-02")
		}
	}
	lang := strings.TrimSpace(o.Lang)
	if lang == "" {
		lang = "zh-Hans"
	}
	src, err := loadOfflineExitSources(dir)
	if err != nil {
		return nil, err
	}
	extras := exitAuditExtras(st, src, today, lang)
	cands := exitAuditCandidatesWithExtras(st, extras, today, room, mode)

	log, issues, err := store.LoadApplicabilityCorrections(dir)
	if err != nil {
		return nil, fmt.Errorf("read applicability corrections: %w", err)
	}
	files, skipped, err := exitAuditFiles(st, today, lang)
	if err != nil {
		return nil, err
	}
	entries := exitAuditEntries(st, cands, files, log)
	var wirePlaces *wirePlacesSidecar
	var wirePlacesStatus string
	var wirePlacesErr error
	if memsrc.HubSupportsWireApplicability(wireHubCaps) {
		auditRefTime := time.Now().UTC()
		if parsedDay, perr := time.Parse("2006-01-02", today); perr == nil {
			auditRefTime = parsedDay.Add(24 * time.Hour)
		}
		wirePlaces, wirePlacesStatus, wirePlacesErr = loadWirePlacesSidecarStatusAt(dir, auditRefTime)
	}
	wireAssumptions, wireAudit := exitAuditWireApplicabilityWithPlaces(st, extras, today, room, mode, log, exitAuditGroupOf, wireHubCaps, wirePlaces)
	if wireAssumptions != nil && memsrc.HubSupportsWireApplicability(wireHubCaps) {
		wireAssumptions.PlacesCacheStatus = wirePlacesStatus
		if wirePlacesErr != nil {
			wireAssumptions.PlacesCacheReason = strings.TrimSpace(wirePlacesErr.Error())
		}
	}
	facts := settle.SessionFacts{
		Place:            settle.Place{System: settle.SystemPersona},
		MainConversation: true,
		Actor:            settle.ActorMain,
		Now:              today,
	}
	perTurn := exitaudit.Exit{Name: exitAuditPerTurn, Facts: facts, Room: room, Lines: exitAuditLines(cands, entries)}
	list := mode
	if list == "" {
		list = memsrc.StandingProfileLegacy
	}
	rep := exitaudit.Run(exitaudit.Input{
		Today:           today,
		Exits:           append([]exitaudit.Exit{perTurn}, files...),
		Entries:         entries,
		Base:            settle.ClaimsContext{KnownProjects: exitAuditKnownProjects(st)},
		Log:             log,
		LogIssues:       issues,
		GroupOf:         exitAuditGroupOf,
		LineStats:       stats,
		Skipped:         skipped,
		PerTurn:         exitaudit.PerTurn{List: list, Room: room},
		NotSeen:         exitAuditNotSeenFor(stats, false),
		WireAssumptions: wireAssumptions,
		WireAudit:       wireAudit,
	})
	return &rep, nil
}

// exitAuditFiles are the exit files a compile would write now (Preview:
// nothing is written and no model is called), each with the session it
// serves: the assistant's instructions and context in the main conversation,
// a project's block in that project, the skills at no known place.
func exitAuditFiles(st *store.State, today, lang string) ([]exitaudit.Exit, []exitaudit.Skipped, error) {
	var projects []entry.KBProject
	if st.Exits != nil {
		projects = st.Exits.Projects
	}
	at, err := time.ParseInLocation("2006-01-02", today, time.Local)
	if err != nil {
		return nil, nil, fmt.Errorf("-today %q: %w", today, err)
	}
	at = at.Add(12 * time.Hour)
	files, err := exits.Preview(context.Background(), st, exits.Options{Lang: lang, Loc: time.Local, Now: func() time.Time { return at }, Projects: projects})
	if errors.Is(err, exits.ErrPreviewPending) {
		return nil, []exitaudit.Skipped{{Name: "exit_files", Why: err.Error()}}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("preview exit files: %w", err)
	}
	out := make([]exitaudit.Exit, 0, len(files))
	for _, f := range files {
		x := exitaudit.Exit{Name: f.Path, QuoteList: f.Path == exits.NeverQuotePath}
		switch {
		case f.Exit == "D":
			slug := strings.TrimSuffix(path.Base(f.Path), ".md")
			x.Facts = settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona, Project: slug}, Now: today}
			x.Room = exits.ProjectMax
		case f.Exit == "B":
			x.Facts = settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona}, Now: today}
		default:
			x.Facts = settle.SessionFacts{Place: settle.Place{System: settle.SystemPersona}, MainConversation: true, Actor: settle.ActorMain, Now: today}
			if f.Path == exits.InstructionsPath {
				x.Room = exits.InstructionsMax
			}
		}
		for _, l := range f.Lines {
			xl := exitaudit.Line{ID: l.ID, Text: l.Text}
			if l.ID != "" {
				xl.Entries = []string{l.ID}
			}
			x.Lines = append(x.Lines, xl)
		}
		out = append(out, x)
	}
	return out, nil, nil
}

// exitAuditEntries are the live entries the audit may read: every hot entry,
// plus the cold entries the lines and the log name, and the cold members of
// the class and abstract entries among them (two levels, as they are read).
func exitAuditEntries(st *store.State, cands []memsrc.Candidate, files []exitaudit.Exit, log []settle.ApplicabilityLogEvent) map[string]*entry.Entry {
	out := make(map[string]*entry.Entry, len(st.Entries))
	for id, e := range st.Entries {
		if e != nil {
			out[id] = e
		}
	}
	want := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || out[id] != nil {
			return
		}
		if e := st.ColdEntryByID(id); e != nil {
			out[id] = e
		}
	}
	for _, c := range cands {
		want(c.ID)
		for _, id := range c.EvidenceIDs {
			want(id)
		}
		for _, id := range c.CoveredIDs {
			want(id)
		}
	}
	for _, x := range files {
		for _, l := range x.Lines {
			want(l.ID)
		}
	}
	for _, ev := range log {
		want(ev.Group)
	}
	for level := 0; level < 2; level++ {
		var members []string
		for _, e := range out {
			if e.Grain == entry.Class || e.Grain == entry.Abstract {
				members = append(members, e.Members...)
			}
		}
		for _, id := range members {
			want(id)
		}
	}
	return out
}

// exitAuditKnownProjects are the knowledge-base projects' ids, names and
// aliases: the project names an entry's scope may resolve to.
func exitAuditKnownProjects(st *store.State) []string {
	if st.Exits == nil {
		return nil
	}
	var out []string
	for _, p := range st.Exits.Projects {
		for _, n := range append([]string{p.ID, p.Name}, p.Aliases...) {
			if n = strings.TrimSpace(n); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// exitAuditLines turns the compiled candidates into exit lines: a candidate
// that is a curated entry rests on itself, any other on the entries it
// names as evidence or covers.
func exitAuditLines(cands []memsrc.Candidate, entries map[string]*entry.Entry) []exitaudit.Line {
	lines := make([]exitaudit.Line, 0, len(cands))
	for _, c := range cands {
		l := exitaudit.Line{ID: c.ID, Text: c.Text}
		if entries[strings.TrimSpace(c.ID)] != nil {
			l.Entries = []string{strings.TrimSpace(c.ID)}
		} else {
			l.Entries = append(append([]string{}, c.EvidenceIDs...), c.CoveredIDs...)
		}
		lines = append(lines, l)
	}
	return lines
}

// loadExitAuditLineStats reads the line formatter's counts. A bare null,
// unknown fields, negative counts and trailing data are refused.
func loadExitAuditLineStats(path string) (*exitline.AuditStats, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read line stats: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p *exitline.AuditStats
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("decode line stats: %w", err)
	}
	if err := applicabilityDecodeEnd(dec); err != nil {
		return nil, fmt.Errorf("decode line stats: %w", err)
	}
	if p == nil {
		return nil, fmt.Errorf("decode line stats: null")
	}
	for name, n := range map[string]int{
		"Total": p.Total, "Emitted": p.Emitted, "OverBudgetDropped": p.OverBudgetDropped, "Hidden": p.Hidden,
		"EmptyDropped": p.EmptyDropped, "TailTrimmed": p.TailTrimmed, "TailDropped": p.TailDropped,
		"MergedGroups": p.MergedGroups, "MergedItems": p.MergedItems, "FallbackCount": p.FallbackCount,
	} {
		if n < 0 {
			return nil, fmt.Errorf("decode line stats: %s is negative (%d)", name, n)
		}
	}
	return p, nil
}
