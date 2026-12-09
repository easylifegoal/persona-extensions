package main

import (
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/graph"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/portrait"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// Offline claims_read resolution source labels reported in CLI output.
const (
	claimsReadSourceFlag    = "flag"
	claimsReadSourceEnv     = "env"
	claimsReadSourceDefault = "default"
)

func parseStrictClaimsReadMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case curate.ClaimsReadOff:
		return curate.ClaimsReadOff, true
	case curate.ClaimsReadShadow:
		return curate.ClaimsReadShadow, true
	case curate.ClaimsReadOn:
		return curate.ClaimsReadOn, true
	default:
		return "", false
	}
}

// resolveOfflineClaimsReadFlag resolves the claims_read mode and its provenance
// for offline commands with strict validation (no silent fallback on unknown
// values): -claims-read flag > ENKEEP_CLAIMS_READ env > command default.
func resolveOfflineClaimsReadFlag(flagVal, defaultMode string) (mode, source string, err error) {
	if raw := strings.TrimSpace(flagVal); raw != "" {
		m, ok := parseStrictClaimsReadMode(raw)
		if !ok {
			return "", "", fmt.Errorf("-claims-read %q: want %s, %s, or %s",
				flagVal, curate.ClaimsReadOff, curate.ClaimsReadShadow, curate.ClaimsReadOn)
		}
		return m, claimsReadSourceFlag, nil
	}
	if raw := strings.TrimSpace(os.Getenv(curate.ClaimsReadEnv)); raw != "" {
		m, ok := parseStrictClaimsReadMode(raw)
		if !ok {
			return "", "", fmt.Errorf("%s=%q: want %s, %s, or %s",
				curate.ClaimsReadEnv, raw, curate.ClaimsReadOff, curate.ClaimsReadShadow, curate.ClaimsReadOn)
		}
		return m, claimsReadSourceEnv, nil
	}
	m, ok := parseStrictClaimsReadMode(defaultMode)
	if !ok {
		return "", "", fmt.Errorf("invalid default claims_read %q", defaultMode)
	}
	return m, claimsReadSourceDefault, nil
}

// offlineExitSources are the sidecars an offline command reads beside the
// state to assemble the per-turn extras: the overview, the rule ledger and
// the portrait. A missing sidecar reads as empty.
type offlineExitSources struct {
	Overview *overview.State
	Ledger   *ledger.State
	Portrait *portrait.Portrait
}

// loadOfflineExitSources reads the sidecars of one state directory.
func loadOfflineExitSources(dir string) (offlineExitSources, error) {
	ovHolder, err := overview.Open(dir)
	if err != nil {
		return offlineExitSources{}, fmt.Errorf("open overview: %w", err)
	}
	ls, err := ledger.LoadState(dir)
	if err != nil {
		return offlineExitSources{}, fmt.Errorf("load ledger: %w", err)
	}
	pt, err := portrait.LoadExisting(dir)
	if err != nil {
		return offlineExitSources{}, fmt.Errorf("load portrait: %w", err)
	}
	return offlineExitSources{Overview: ovHolder.Snapshot(), Ledger: ls, Portrait: pt}, nil
}

// offlinePeopleInputWithClaims is the people card input an offline command
// builds from the state.
func offlinePeopleInputWithClaims(st *store.State, today string, claimsIn sharedClaimsInput, audit *people.ClaimsFilterAudit) people.Input {
	return people.Input{
		Entries:       st.Entries,
		Contacts:      st.Contacts,
		Merges:        st.PersonMerges,
		GraphMerges:   graph.PersonMergesFromGraph(st),
		Switches:      st.Switches,
		Rhythm:        st.Rhythm,
		QuoteOf:       st.QuoteOf,
		Today:         today,
		ColdForPerson: st.ColdEntriesForPerson,
		ColdEntryByID: st.ColdEntryByID,
		ClaimsSource:  claimsIn.Source,
		ClaimsBase:    claimsIn.Base,
		ClaimsAudit:   audit,
	}
}

// offlinePersonPortraitsWithClaims are the Focus people exports an offline
// compile carries: none unless the state has contacts and the people switch is
// on. idx is the caller's card index, or nil to build one only when needed.
func offlinePersonPortraitsWithClaims(st *store.State, idx *people.CardIndex, today, lang string, claimsIn sharedClaimsInput, audit *people.ClaimsFilterAudit) []entry.PersonPortraitExport {
	if len(st.Contacts) == 0 || !entry.On(st.Switches, entry.K14People) {
		return nil
	}
	if idx == nil {
		idx = people.NewCardIndex(offlinePeopleInputWithClaims(st, today, claimsIn, audit))
	}
	return exportPersonPortraitsWithIndex(idx, people.DefaultFocusLimit, lang, true)
}

// offlineExitExtras assembles the per-turn compile's extras from the
// extension's own state, for every offline command that compiles the
// per-turn set (exit-gate, exit-audit, the review bundle): the overview
// exits, then one carrier with the resident ledger items, the portrait view
// and the person portraits when any of them is set. The service path also
// merges the hub's rulebook cache and shared tombstones, which an offline
// read does not see.
func offlineExitExtras(st *store.State, src offlineExitSources, persons []entry.PersonPortraitExport, today string, pol ledger.Policy) []memsrc.Extra {
	extras := overview.ExitsWithState(overview.ExitStateFor(st, false), src.Overview)
	var carrier memsrc.Extra
	if src.Ledger != nil {
		if items := src.Ledger.ExportResidentWithPolicy(st, today, pol); len(items) > 0 {
			carrier.LedgerItems = items
		}
	}
	if src.Portrait != nil {
		pv := src.Portrait.ExportView()
		if pv.BioOverview != "" || len(pv.Claims) > 0 {
			carrier.Portrait = &pv
		}
	}
	if len(persons) > 0 {
		carrier.PersonPortraits = persons
	}
	if len(carrier.LedgerItems) > 0 || carrier.Portrait != nil || len(carrier.PersonPortraits) > 0 {
		extras = append(extras, carrier)
	}
	return extras
}

// sharedClaimsInput bundles the single authoritative set of applicability
// reading inputs constructed identically for both live production paths
// (memory.entries, exitTraces, W2 surface, recall, static export) and offline
// commands (exit-audit, exit-gate, exits, review-bundle, applicability-import).
type sharedClaimsInput struct {
	// ConfiguredMode is the normalized requested mode (off|shadow|on).
	ConfiguredMode string
	// Mode is the effective mode for this snapshot; when ConfiguredMode is "on"
	// and the correction log is unreadable or incomplete, Mode falls back
	// fail-closed to "off".
	Mode                        string
	Base                        settle.ClaimsContext
	Source                      *exitline.ClaimsSource
	Corrections                 []settle.ApplicabilityLogEvent
	CorrectionsIndex            *settle.ApplicabilityCorrectionIndex
	CorrectionsIssues           []settle.ApplicabilityLogIssue
	CorrectionsLoaded           bool
	CorrectionsVersion          string
	CorrectionsSize             int64
	CorrectionsModNano          int64
	CorrectionsErr              error
	CorrectionsUnreadable       bool
	CorrectionsStopped          bool
	CorrectionsIssueCount       int
	CorrectionsUnreadableReason string
}

// stateKnownProjects extracts KnownProjects from st.Exits.Projects through the
// shared settle.KnownProjectsFromKB projection so live production paths and
// offline audits never diverge.
func stateKnownProjects(st *store.State) []string {
	if st == nil || st.Exits == nil {
		return nil
	}
	return settle.KnownProjectsFromKB(st.Exits.Projects)
}

func correctionsDigest(evs []settle.ApplicabilityLogEvent) string {
	h := fnv.New64a()
	for _, ev := range evs {
		_, _ = h.Write([]byte(ev.ID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.At))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.Type))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.Group))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.Dimension))
		_, _ = h.Write([]byte{0})
		if ev.Place != nil {
			_, _ = h.Write([]byte(ev.Place.System))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Place.Space))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Place.Project))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(ev.Place.Task))
		}
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.Actor))
		_, _ = h.Write([]byte{0})
		if ev.All {
			_, _ = h.Write([]byte{'1'})
		}
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.Revokes))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ev.By))
		_, _ = h.Write([]byte{0})
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

func statCorrectionsFile(dir string, statFn func(string) (os.FileInfo, error)) (int64, int64) {
	if strings.TrimSpace(dir) == "" {
		return 0, 0
	}
	if statFn == nil {
		statFn = os.Stat
	}
	info, err := statFn(filepath.Join(dir, store.ApplicabilityCorrectionsFile))
	if err != nil {
		return 0, 0
	}
	return info.Size(), info.ModTime().UnixNano()
}

// buildSharedClaimsInput is the single constructor shared by production
// (memory_source.go) and offline commands (exit-audit, exit-gate, exits,
// review-bundle) to derive KnownProjects, MainSpaceNames, Lookup, GroupOf,
// Corrections, CorrectionsIndex, and CorrectionsVersion from the same source.
//
// Fail-closed guarantee: when loading the correction log encounters any read
// error or any malformed/truncated/stopped line (LoadApplicabilityCorrectionsStrict
// returns ok=false), Corrections and CorrectionsIndex stay nil, CorrectionsLoaded
// is false, Mode falls back to "off", PerEntryCorrections is false, wire triples
// are withheld, and the unreadable issue summary is populated for status/audit.
//
// Zero-waste guarantee: when alwaysLoadLog is false and claimsRead != "on"
// (both "off" and "shadow"), zero filesystem reads or os.Stat calls occur.
func buildSharedClaimsInput(
	st *store.State,
	dir, claimsRead string,
	mainSpaceNames []string,
	todoClosed map[string]string,
	alwaysLoadLog bool,
) sharedClaimsInput {
	return buildSharedClaimsInputWithStat(st, dir, claimsRead, mainSpaceNames, todoClosed, alwaysLoadLog, nil)
}

func buildSharedClaimsInputWithStat(
	st *store.State,
	dir, claimsRead string,
	mainSpaceNames []string,
	todoClosed map[string]string,
	alwaysLoadLog bool,
	statFn func(string) (os.FileInfo, error),
) sharedClaimsInput {
	reqMode := curate.NormalizeClaimsRead(claimsRead)
	known := stateKnownProjects(st)
	mains := settle.NormalizeMainSpaceNames(mainSpaceNames)
	base := settle.ClaimsContext{
		KnownProjects:  known,
		MainSpaceNames: mains,
		TodoClosed:     todoClosed,
	}
	out := sharedClaimsInput{
		ConfiguredMode: reqMode,
		Mode:           reqMode,
		Base:           base,
	}
	lookup := store.EntryLookup(st)
	if (reqMode == curate.ClaimsReadOn || alwaysLoadLog) && strings.TrimSpace(dir) != "" {
		sz, mt := statCorrectionsFile(dir, statFn)
		out.CorrectionsSize = sz
		out.CorrectionsModNano = mt
		evs, issues, ok, err := store.LoadApplicabilityCorrectionsStrict(dir)
		out.CorrectionsIssues = issues
		out.CorrectionsErr = err
		if ok {
			out.Corrections = evs
			out.CorrectionsIndex = settle.NewApplicabilityCorrectionIndex(evs)
			out.CorrectionsLoaded = true
			out.CorrectionsVersion = fmt.Sprintf("v1:%d:%d:%d:%s", sz, mt, len(evs), correctionsDigest(evs))
		} else {
			cnt, stopped, reason := store.FormatApplicabilityLogIssues(issues, err)
			out.CorrectionsUnreadable = true
			out.CorrectionsIssueCount = cnt
			out.CorrectionsStopped = stopped
			out.CorrectionsUnreadableReason = reason
			out.CorrectionsVersion = fmt.Sprintf("unreadable:%d:%d:%d", sz, mt, cnt)
			// Fail closed: never activate claims_read=on with a partial or unreadable log.
			if reqMode == curate.ClaimsReadOn {
				out.Mode = curate.ClaimsReadOff
			}
		}
	}
	if out.Mode != curate.ClaimsReadOn {
		out.Source = &exitline.ClaimsSource{
			Mode:           out.Mode,
			Lookup:         lookup,
			GroupOf:        settle.DefaultCorrectionGroupID,
			KnownProjects:  known,
			MainSpaceNames: mains,
			TodoClosed:     todoClosed,
		}
		return out
	}
	out.Source = &exitline.ClaimsSource{
		Mode:               exitline.ClaimsReadOn,
		Lookup:             lookup,
		Corrections:        out.Corrections,
		CorrectionIndex:    out.CorrectionsIndex,
		CorrectionsLoaded:  out.CorrectionsLoaded,
		CorrectionsVersion: out.CorrectionsVersion,
		GroupOf:            settle.DefaultCorrectionGroupID,
		KnownProjects:      known,
		MainSpaceNames:     mains,
		TodoClosed:         todoClosed,
	}
	return out
}

// buildSharedClaimsInputFromLog constructs the same sharedClaimsInput from an
// already-loaded correction event slice (used by applicability-import to compare
// before/after in-memory logs through the identical ReadingFromEntriesResolved
// pipeline).
func buildSharedClaimsInputFromLog(
	st *store.State,
	claimsRead string,
	log []settle.ApplicabilityLogEvent,
	mainSpaceNames []string,
	todoClosed map[string]string,
) sharedClaimsInput {
	mode := curate.NormalizeClaimsRead(claimsRead)
	known := stateKnownProjects(st)
	mains := settle.NormalizeMainSpaceNames(mainSpaceNames)
	base := settle.ClaimsContext{
		KnownProjects:  known,
		MainSpaceNames: mains,
		TodoClosed:     todoClosed,
	}
	ver := fmt.Sprintf("v1:0:0:%d:%s", len(log), correctionsDigest(log))
	idx := settle.NewApplicabilityCorrectionIndex(log)
	lookup := store.EntryLookup(st)
	out := sharedClaimsInput{
		ConfiguredMode:     mode,
		Mode:               mode,
		Base:               base,
		Corrections:        log,
		CorrectionsIndex:   idx,
		CorrectionsLoaded:  true,
		CorrectionsVersion: ver,
	}
	if mode != curate.ClaimsReadOn {
		out.Source = &exitline.ClaimsSource{
			Mode:           mode,
			Lookup:         lookup,
			GroupOf:        settle.DefaultCorrectionGroupID,
			KnownProjects:  known,
			MainSpaceNames: mains,
			TodoClosed:     todoClosed,
		}
		return out
	}
	out.Source = &exitline.ClaimsSource{
		Mode:               exitline.ClaimsReadOn,
		Lookup:             lookup,
		Corrections:        log,
		CorrectionIndex:    idx,
		CorrectionsLoaded:  true,
		CorrectionsVersion: ver,
		GroupOf:            settle.DefaultCorrectionGroupID,
		KnownProjects:      known,
		MainSpaceNames:     mains,
		TodoClosed:         todoClosed,
	}
	return out
}

// newResidentCompileOptions constructs memsrc.CompileOptions from the shared
// claims input so live service paths (exitTraces, W2 surface) and offline
// commands (exit-audit, exit-gate) pass identical UnifiedLineContext and
// ClaimsSource into memsrc.CompileResidentWithOptions.
func newResidentCompileOptions(asOfDay, allocMode string, claimsIn sharedClaimsInput) memsrc.CompileOptions {
	return memsrc.CompileOptions{
		AsOfDay:            asOfDay,
		AllocMode:          allocMode,
		UnifiedLineContext: claimsIn.Base,
		ClaimsSource:       claimsIn.Source,
	}
}
