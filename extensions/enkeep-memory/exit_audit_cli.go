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

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitaudit"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	exits "github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/export"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/profile"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// ErrExitAuditFailed is returned when one or more of the audit's hard checks
// is not at zero; main maps it to exit code 1.
var ErrExitAuditFailed = errors.New("exit audit checks failed")

// exitAuditPerTurn names the per-turn standing set in the report; the exit
// files are named by their path.
const exitAuditPerTurn = "per_turn"

// exitAuditDefaultWireHubCaps is the default comma-separated Hub capability
// list assumed by offline exit-audit wire evaluation.
const exitAuditDefaultWireHubCaps = memsrc.HubCapMemoryApplicability + "," + memsrc.HubCapMemoryApplicabilityReincluded

// exitAuditOpts are the command's options.
type exitAuditOpts struct {
	State         string
	ClaimsRead    string
	Today         string
	Lang          string
	ResidentBytes int
	List          string
	LineStats     string
	WireHubCaps   string
}

// exitAuditCmd: enkeep-memory exit-audit -state <state dir|state.json> [-claims-read off|shadow|on] [-today YYYY-MM-DD]
// [-lang zh-Hans|en] [-resident-bytes N] [-list legacy|core15] [-line-stats <file>] [-wire-hub-caps <caps|none>]
func exitAuditCmd(args []string) error {
	fs := flag.NewFlagSet("exit-audit", flag.ContinueOnError)
	var o exitAuditOpts
	fs.StringVar(&o.State, "state", "", "state directory containing state.json, or a state.json file (read only)")
	fs.StringVar(&o.ClaimsRead, "claims-read", "", "claims reading mode: off, shadow, or on (default: on; overrides ENKEEP_CLAIMS_READ)")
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
	fmt.Fprintf(os.Stderr, "audited with claims_read=%s (source: %s)\n", rep.ClaimsRead, rep.ClaimsReadSource)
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
	"main_space_names: the main conversation's configured space names (live and offline share the default [\"main\"] until the hub advertises custom names)",
	"todo_closed: to-do close days, for lines that end with a to-do",
	"worker_handoff: what the hub hands a worker",
	"history_lane_projection: history-lane entries carry no post-hoc applicability corrections and use legacy valid-time projection (tracked separately)",
	"snapshot_memory_entries_path: offline audit reads state.json and compiles per-turn candidates via CompileResidentWithOptions (which keeps EvidenceIDs/CoveredIDs for backing-entry checks) rather than paging app.memoryPageCtx/HubPageWith on a live snapshot, so it does not cover HubPageWith wire filters (Pageable/idRe/non-active withholding/HubPoolMost), live profile summary, selfcard_atlas W2 surface, or overview_standing=single",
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

// exitAuditExtrasWithClaims assembles the shared offline per-turn extras once
// so both per-turn candidate auditing and offline wire-applicability auditing
// read the exact same projection.
func exitAuditExtrasWithClaims(st *store.State, src offlineExitSources, today, lang string, claimsIn sharedClaimsInput, personAudit *people.ClaimsFilterAudit) []memsrc.Extra {
	return offlineExitExtras(st, src, offlinePersonPortraitsWithClaims(st, nil, today, lang, claimsIn, personAudit), today, ledger.DefaultPolicy())
}

// exitAuditCandidatesWithExtrasAndClaims compiles the per-turn list the audit
// reads from the shared offline extras at the given room and list.
func exitAuditCandidatesWithExtrasAndClaims(st *store.State, extras []memsrc.Extra, today string, room int, mode string, claimsIn sharedClaimsInput) []memsrc.Candidate {
	cands, _ := memsrc.CompileResidentWithOptions(st, extras, room, newResidentCompileOptions(today, mode, claimsIn))
	return cands
}

// parseExitAuditWireHubCaps parses -wire-hub-caps into a canonical capability
// list. Empty input defaults to both memory_applicability and
// memory_applicability_reincluded; "none" means an empty capability set.
func parseExitAuditWireHubCaps(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []string{memsrc.HubCapMemoryApplicability, memsrc.HubCapMemoryApplicabilityReincluded}, nil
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
		case memsrc.HubCapMemoryApplicability:
			hasApp = true
		case memsrc.HubCapMemoryApplicabilityReincluded:
			hasReinc = true
		default:
			return nil, fmt.Errorf("-wire-hub-caps %q: unknown capability %q (want %s, %s, or none)",
				raw, tok, memsrc.HubCapMemoryApplicability, memsrc.HubCapMemoryApplicabilityReincluded)
		}
	}
	caps := make([]string, 0, 2)
	if hasApp {
		caps = append(caps, memsrc.HubCapMemoryApplicability)
	}
	if hasReinc {
		caps = append(caps, memsrc.HubCapMemoryApplicabilityReincluded)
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
// the shared offline extras, the shared claims input constructor, and the
// assumed Hub capability list.
func exitAuditWireApplicability(st *store.State, extras []memsrc.Extra, today string, room int, mode string, claimsIn sharedClaimsInput, hubCaps []string) (*exitaudit.WireAssumptions, *memsrc.WireApplicabilityAudit) {
	if !memsrc.HubSupportsWireApplicability(hubCaps) {
		assumptions, audit, _ := exitaudit.ResolveWireEvaluation(hubCaps, nil, nil)
		return assumptions, audit
	}
	hubReincluded := memsrc.HubSupportsWireReincluded(hubCaps)
	wireBase := memsrc.WireReadingBase{
		KnownProjects:  claimsIn.Base.KnownProjects,
		MainSpaceNames: claimsIn.Base.MainSpaceNames,
		TodoClosed:     claimsIn.Base.TodoClosed,
	}
	params := memsrc.Params{
		Contribution:      memorySourceID,
		Limit:             1,
		ResidentBytes:     room,
		AsOfDay:           today,
		StandingProfile:   mode,
		ClaimsSource:      claimsIn.Source,
		WireApplicability: true,
		WireHubReincluded: hubReincluded,
		WireBase:          wireBase,
		WireSource:        claimsIn.Source,
	}
	if claimsIn.Mode != curate.ClaimsReadOn && !claimsIn.CorrectionsUnreadable {
		// When claims_read is off or shadow and the correction log read
		// cleanly, ReadingFromEntriesResolved keeps PerEntryCorrections=false
		// on the live path; the offline wire audit still exercises the fold
		// boundary using the loaded correction log. When the correction log is
		// unreadable/incomplete, fail closed and withhold wire triples.
		corrIdx := claimsIn.CorrectionsIndex
		if corrIdx == nil && len(claimsIn.Corrections) > 0 {
			corrIdx = settle.NewApplicabilityCorrectionIndex(claimsIn.Corrections)
		}
		groupOf := settle.DefaultCorrectionGroupID
		if claimsIn.Source != nil && claimsIn.Source.GroupOf != nil {
			groupOf = claimsIn.Source.GroupOf
		}
		selectCorrs := func(id string) []settle.ClaimsCorrection {
			return corrIdx.Select(id, groupOf)
		}
		params.WireReader = func(_ *exitline.ClaimsSource, id string, backing []*entry.Entry, base settle.ClaimsContext) exitline.ResolvedReading {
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
	}
	_, counts, err := exitAuditWireHubPage(st, extras, params)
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
	claimsRead, claimsReadSource, err := resolveOfflineClaimsReadFlag(o.ClaimsRead, curate.ClaimsReadOn)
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
	claimsIn := buildSharedClaimsInput(st, dir, claimsRead, nil, nil, true)
	if claimsIn.CorrectionsErr != nil {
		return nil, fmt.Errorf("read applicability corrections: %w", claimsIn.CorrectionsErr)
	}
	log, issues := claimsIn.Corrections, claimsIn.CorrectionsIssues
	var personAudit people.ClaimsFilterAudit
	extras := exitAuditExtrasWithClaims(st, src, today, lang, claimsIn, &personAudit)
	cands := exitAuditCandidatesWithExtrasAndClaims(st, extras, today, room, mode, claimsIn)
	files, skipped, err := exitAuditFilesWithClaims(st, today, lang, claimsIn)
	if err != nil {
		return nil, err
	}
	entries := exitAuditEntries(st, cands, files, log)
	wireAssumptions, wireAudit := exitAuditWireApplicability(st, extras, today, room, mode, claimsIn, wireHubCaps)
	facts := settle.SessionFacts{
		Place:            settle.Place{System: settle.SystemPersona},
		MainConversation: true,
		Actor:            settle.ActorMain,
		Now:              today,
	}
	perTurn := exitaudit.Exit{Name: exitAuditPerTurn, Facts: facts, Room: room, Lines: exitAuditLinesWithSources(cands, entries, src)}
	list := mode
	if list == "" {
		list = memsrc.StandingProfileLegacy
	}
	var claimsAudit *exitaudit.ClaimsAuditReport
	switch {
	case claimsRead == curate.ClaimsReadOff:
		claimsAudit = &exitaudit.ClaimsAuditReport{
			Status: exitaudit.ClaimsAuditStatusNotApplicable,
			Reason: "claims_read=" + curate.ClaimsReadOff,
		}
	case claimsIn.CorrectionsUnreadable:
		if claimsRead == curate.ClaimsReadShadow {
			claimsAudit = &exitaudit.ClaimsAuditReport{
				Status: exitaudit.ClaimsAuditStatusNotApplicable,
				Reason: "claims_read=" + curate.ClaimsReadShadow,
			}
		} else {
			claimsAudit = &exitaudit.ClaimsAuditReport{
				Status: exitaudit.ClaimsAuditStatusError,
				Reason: exitaudit.CheckLogUnreadable,
			}
		}
	default:
		sum := curate.AuditClaimsState(st, log, curate.ClaimsAuditOptions{
			Now:            today,
			MainSpaceNames: claimsIn.Base.MainSpaceNames,
			GroupOf:        claimsIn.Source.GroupOf,
		})
		auditSrc := claimsIn.Source
		auditClaimsIn := claimsIn
		status := exitaudit.ClaimsAuditStatusEvaluated
		reason := ""
		if claimsRead == curate.ClaimsReadShadow {
			status = exitaudit.ClaimsAuditStatusNotApplicable
			reason = "claims_read=" + curate.ClaimsReadShadow
			// Under shadow, evaluate wire-unavailable, synthesis, and person-card
			// exclusion counts read-only against an on-mode ClaimsSource without
			// altering the byte-identical shadow exits above.
			shadowOn := buildSharedClaimsInputFromLog(st, curate.ClaimsReadOn, log, claimsIn.Base.MainSpaceNames, claimsIn.Base.TodoClosed)
			auditSrc = shadowOn.Source
			auditClaimsIn = shadowOn
			var shadowPersonAudit people.ClaimsFilterAudit
			_ = offlinePersonPortraitsWithClaims(st, nil, today, lang, shadowOn, &shadowPersonAudit)
			personAudit = shadowPersonAudit
		}
		wuTotal, wuByReason, wuIDs := memsrc.AuditWireUnavailableDrops(st, extras, today, auditSrc)
		prof, err := profile.Load(dir)
		if err != nil {
			return nil, fmt.Errorf("load profile: %w", err)
		}
		synthAudit := memsrc.AuditSynthesisDrops(st, prof, extras, today, auditSrc)
		var selfCardSynthAudit exitline.SynthesisFilterAudit
		_ = w2SlotInputsFromStateWithSharedClaims(st, dir, today, auditClaimsIn, &selfCardSynthAudit)
		synthAudit.Merge(&selfCardSynthAudit)
		synthAudit.Merge(&exitline.SynthesisFilterAudit{
			Total:       personAudit.Total,
			ByReason:    personAudit.ByReason,
			ExcludedIDs: personAudit.ExcludedIDs,
		})
		claimsAudit = &exitaudit.ClaimsAuditReport{
			Status:                              status,
			Reason:                              reason,
			TotalLiveEntries:                    sum.TotalLiveEntries,
			HubSystemMismatch:                   sum.HubSystemMismatch,
			FoldInexactCount:                    sum.FoldInexactCount,
			FoldInexactByReason:                 sum.FoldInexactByReason,
			UserExclusionsOver32Count:           sum.UserExclusionsOver32Count,
			UserExclusionsOver32IDs:             sum.UserExclusionsOver32IDs,
			NoSendCount:                         sum.NoSendCount,
			NoSendIDs:                           sum.NoSendIDs,
			GroupsOver16Count:                   sum.GroupsOver16Count,
			GroupsOver16IDs:                     sum.GroupsOver16IDs,
			VersionOrSeenMismatchCount:          sum.VersionOrSeenMismatchCount,
			VersionOrSeenMismatchIDs:            sum.VersionOrSeenMismatchIDs,
			RejectedClaimsCount:                 sum.RejectedClaimsCount,
			RejectedClaimsIDs:                   sum.RejectedClaimsIDs,
			MalformedGroupsCount:                sum.MalformedGroupsCount,
			MalformedGroupsIDs:                  sum.MalformedGroupsIDs,
			FallbackByReason:                    sum.FallbackByReason,
			MemberExclusionFoldDiffCount:        sum.MemberExclusionFoldDiffCount,
			MemberExclusionFoldDiffIDs:          sum.MemberExclusionFoldDiffIDs,
			MemberWidensDropped:                 sum.MemberWidensDropped,
			LegacyMainSpaceExclusionMissedCount: sum.LegacyMainSpaceExclusionMissedCount,
			LegacyMainSpaceExclusionMissedIDs:   sum.LegacyMainSpaceExclusionMissedIDs,
			ShownDiffCount:                      sum.ShownDiffCount,
			ShownDiffIDs:                        sum.ShownDiffIDs,
			CiteDiffCount:                       sum.CiteDiffCount,
			CiteDiffIDs:                         sum.CiteDiffIDs,
			SettleV2VtMismatchCount:             sum.SettleV2VtMismatchCount,
			SettleV2VtMismatchIDs:               sum.SettleV2VtMismatchIDs,
			UserPartialExclusionCount:           sum.UserPartialExclusionCount,
			UserPartialExclusionByReason:        sum.UserPartialExclusionByReason,
			UserPartialExclusionIDs:             sum.UserPartialExclusionIDs,
			PersonCardFilteredCount:             personAudit.Total,
			PersonCardFilteredByReason:          personAudit.ByReason,
			PersonCardFilteredIDs:               personAudit.ExcludedIDs,
			SynthesisFilteredCount:              synthAudit.Total,
			SynthesisFilteredByReason:           synthAudit.ByReason,
			SynthesisFilteredIDs:                synthAudit.ExcludedIDs,
			WireUnavailableFilteredCount:        wuTotal,
			WireUnavailableFilteredByReason:     wuByReason,
			WireUnavailableFilteredIDs:          wuIDs,
		}
	}
	rep := exitaudit.Run(exitaudit.Input{
		Today:            today,
		Exits:            append([]exitaudit.Exit{perTurn}, files...),
		Entries:          entries,
		Base:             claimsIn.Base,
		Log:              log,
		LogIssues:        issues,
		GroupOf:          claimsIn.Source.GroupOf,
		LineStats:        stats,
		Skipped:          skipped,
		PerTurn:          exitaudit.PerTurn{List: list, Room: room},
		NotSeen:          exitAuditNotSeenFor(stats, false),
		ClaimsRead:       claimsIn.Mode,
		ClaimsReadSource: claimsReadSource,
		ClaimsAudit:      claimsAudit,
		WireAssumptions:  wireAssumptions,
		WireAudit:        wireAudit,
	})
	rep.ClaimsRead = claimsRead
	rep.ClaimsReadSource = claimsReadSource
	return &rep, nil
}

// exitAuditFilesWithClaims are the exit files a compile would write now
// (Preview: nothing is written and no model is called), each with the session
// it serves: the assistant's instructions and context in the main conversation,
// a project's block in that project, the skills at no known place.
func exitAuditFilesWithClaims(st *store.State, today, lang string, claimsIn sharedClaimsInput) ([]exitaudit.Exit, []exitaudit.Skipped, error) {
	var projects []entry.KBProject
	if st.Exits != nil {
		projects = st.Exits.Projects
	}
	at, err := time.ParseInLocation("2006-01-02", today, time.Local)
	if err != nil {
		return nil, nil, fmt.Errorf("-today %q: %w", today, err)
	}
	at = at.Add(12 * time.Hour)
	files, err := exits.Preview(context.Background(), st, exits.Options{
		Lang:         lang,
		Loc:          time.Local,
		Now:          func() time.Time { return at },
		Projects:     projects,
		ClaimsSource: claimsIn.Source,
		ClaimsBase:   claimsIn.Base,
	})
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
// aliases: the project names an entry's scope may resolve to, delegated to the
// single shared stateKnownProjects projection used by live production paths too.
func exitAuditKnownProjects(st *store.State) []string {
	return stateKnownProjects(st)
}

// exitAuditLinesWithSources derives each line's contract-side Entries
// independently from the overview/ledger/portrait state sidecars (without
// flattening class members) and records what the exit itself carried in
// ExitEntries so members_contract_mismatch genuinely tests exit vs contract.
func exitAuditLinesWithSources(cands []memsrc.Candidate, entries map[string]*entry.Entry, src offlineExitSources) []exitaudit.Line {
	lines := make([]exitaudit.Line, 0, len(cands))
	for _, c := range cands {
		id := strings.TrimSpace(c.ID)
		l := exitaudit.Line{ID: c.ID, Text: c.Text}
		if entries[id] != nil {
			l.Entries = []string{id}
		} else {
			ind := independentLineEntries(id, src)
			if len(ind) > 0 {
				l.Entries = ind
			} else if len(c.ReadingIDs) > 0 {
				l.Entries = append([]string{}, c.ReadingIDs...)
			} else {
				l.Entries = append(append([]string{}, c.EvidenceIDs...), c.CoveredIDs...)
			}
			if len(c.ReadingIDs) > 0 {
				l.ExitEntries = append([]string{}, c.ReadingIDs...)
			} else {
				l.ExitEntries = append(append([]string{}, c.EvidenceIDs...), c.CoveredIDs...)
			}
		}
		lines = append(lines, l)
	}
	return lines
}

func independentLineEntries(id string, src offlineExitSources) []string {
	if src.Overview != nil {
		if p := src.Overview.Patterns[id]; p != nil {
			out := make([]string, 0, len(p.EvidenceIDs)+len(p.CoveredIDs))
			seen := map[string]bool{}
			for _, list := range [][]string{p.EvidenceIDs, p.CoveredIDs} {
				for _, eid := range list {
					eid = strings.TrimSpace(eid)
					if eid == "" || seen[eid] {
						continue
					}
					seen[eid] = true
					out = append(out, eid)
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	if src.Ledger != nil {
		if r := src.Ledger.Rules[id]; r != nil {
			if base := r.BaseEvidenceIDs(); len(base) > 0 {
				return base
			}
		}
	}
	if src.Portrait != nil {
		for _, sec := range src.Portrait.Sections {
			for _, cl := range sec.Claims {
				if strings.TrimSpace(cl.ID) == id && len(cl.EvidenceIDs) > 0 {
					return append([]string{}, cl.EvidenceIDs...)
				}
			}
		}
	}
	return nil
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
