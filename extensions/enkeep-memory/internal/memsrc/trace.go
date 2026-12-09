package memsrc

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/recall"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// Standing slot labels recorded in entry.ExitTraceItem.Slot (v0.5 §6.1, §6.2).
const (
	SlotBand0Hot       = "band0_hot"
	SlotBand1Guardrail = "band1_guardrail"
	SlotBand1Profile   = "band1_profile"
	SlotBand2Hard      = "band2_hard"
	SlotBand2Contract  = "band2_contract"
	SlotBand3Principle = "band3_principle"
)

// Trace item kind labels recorded in entry.ExitTraceItem.Kind (v0.5 §6.1).
const (
	TraceKindEntry          = "entry"
	TraceKindLedgerRule     = "ledger_rule"
	TraceKindGuardrail      = "guardrail"
	TraceKindPortraitClaim  = "portrait_claim"
	TraceKindPersonPortrait = "person_portrait"
)

// Sub-budgets for Band 1B portrait standing slices (v0.5 §4.5).
const (
	portraitIdentityMaxItems = 4
	portraitIdentityMaxBytes = 400
	portraitCommMaxItems     = 3
	portraitCommMaxBytes     = 350
)

// CompileOptions configures optional v0.6 standing compilation gates and allocator selection
// (Hub rulebook.Cache snapshot dedup, shared lineage tombstones, AllocMode v05|v06, and decay clock).
type CompileOptions = ResidentOptions

// CompileResident compiles the standing set for st and extras within room bytes and returns both the selected
// standing Candidates and the complete deterministic ExitTrace for every important rule, guardrail, portrait claim,
// person portrait, L1 pattern, and important L0 entry.
func CompileResident(st *store.State, extras []Extra, room int) ([]Candidate, []entry.ExitTraceItem) {
	return compileStandingWithOptions(st, extras, ClampResidentBytes(room), true, CompileOptions{})
}

// CompileResidentWithOptions is CompileResident with explicit v0.6 CompileOptions (merged with any carrier Extras).
func CompileResidentWithOptions(st *store.State, extras []Extra, room int, opts CompileOptions) ([]Candidate, []entry.ExitTraceItem) {
	return compileStandingWithOptions(st, extras, ClampResidentBytes(room), true, opts)
}

// TraceExits returns the deterministic ExitTrace for all important memory items compiled for st and extras within room.
func TraceExits(st *store.State, extras []Extra, room int) []entry.ExitTraceItem {
	_, traces := compileStandingWithOptions(st, extras, ClampResidentBytes(room), true, CompileOptions{})
	return traces
}

// TopExcludedTraces selects up to limit (default 20) non-standing ExitTraceItems ordered by audit priority
// (guardrails > ledger rules > portrait claims > person portraits > entries; explicitly excluded/recall-only before
// covered_by_standing; then ID) for status commands, review bundles, and memory health UI.
func TopExcludedTraces(traces []entry.ExitTraceItem, limit int) []entry.ExitTraceItem {
	if limit <= 0 {
		limit = 20
	}
	var out []entry.ExitTraceItem
	for _, tr := range traces {
		if tr.Disposition == entry.ExitDispStanding {
			continue
		}
		out = append(out, tr)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ki, kj := traceKindPriority(out[i].Kind), traceKindPriority(out[j].Kind)
		if ki != kj {
			return ki > kj
		}
		di, dj := traceDispPriority(out[i].Disposition), traceDispPriority(out[j].Disposition)
		if di != dj {
			return di > dj
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func traceKindPriority(k string) int {
	switch k {
	case TraceKindGuardrail:
		return 5
	case TraceKindLedgerRule:
		return 4
	case TraceKindPortraitClaim:
		return 3
	case TraceKindPersonPortrait:
		return 2
	default:
		return 1
	}
}

func traceDispPriority(d string) int {
	switch d {
	case entry.ExitDispExcluded:
		return 4
	case entry.ExitDispUIOnly:
		return 3
	case entry.ExitDispRecallOnly:
		return 2
	case entry.ExitDispCoveredByStanding:
		return 1
	default:
		return 0
	}
}

func tracePreview(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if utf8.RuneCountInString(s) <= 80 {
		return s
	}
	r := []rune(s)
	return string(r[:80])
}

type v05Views struct {
	ledger      []entry.ResidentLedgerItem
	portrait    []*entry.PortraitExportView
	people      []entry.PersonPortraitExport
	hubRulebook []RulebookRule
	tombstones  []entry.LineageTombstone
	allocMode   string
}

func collectV05Views(extras []Extra) v05Views {
	var v v05Views
	for i := range extras {
		x := &extras[i]
		if len(x.LedgerItems) > 0 {
			v.ledger = append(v.ledger, x.LedgerItems...)
		}
		if x.Portrait != nil {
			v.portrait = append(v.portrait, x.Portrait)
		}
		if len(x.PersonPortraits) > 0 {
			v.people = append(v.people, x.PersonPortraits...)
		}
		if strings.TrimSpace(x.Entry.ID) == "" {
			switch x.L1Kind {
			case extraKindRulebookDedup:
				extID := ""
				if len(x.CoveredIDs) > 0 {
					extID = strings.TrimSpace(x.CoveredIDs[0])
				}
				v.hubRulebook = append(v.hubRulebook, RulebookRule{
					ID:          strings.TrimSpace(x.Last),
					Rulebook:    strings.TrimSpace(x.Suffix),
					Key:         strings.TrimSpace(x.Group),
					Group:       strings.TrimSpace(x.Dimension),
					Text:        strings.TrimSpace(x.Entry.Text),
					CompactText: strings.TrimSpace(x.Body),
					ExtID:       extID,
					Tags:        slices.Clone(x.Entry.Subjects),
				})
			case extraKindStandingAlloc:
				v.allocMode = NormalizeStandingAllocMode(x.Group)
			case extraKindTombstone:
				ts := entry.LineageTombstone{
					LedgerRef:       strings.TrimSpace(x.Group),
					EvidenceIDs:     normalizeBaseLineageIDs(x.CoveredIDs),
					TextFingerprint: strings.TrimSpace(x.Body),
					MarkedAt:        strings.TrimSpace(x.Last),
					Reason:          strings.TrimSpace(x.Suffix),
				}.Canonical()
				if !ts.Empty() {
					v.tombstones = append(v.tombstones, ts)
				}
			}
		}
	}
	return v
}

// expandLineageIDs normalizes raw IDs (stripping "@ref@day" sighting suffixes) and performs 1-hop
// abstract->members expansion against st.Entries so lineage coverage penetrates consolidated L0 entries.
func expandLineageIDs(st *store.State, raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	add := func(id string) {
		if b := baseLineageID(id); b != "" && !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	for _, r := range raw {
		b := baseLineageID(r)
		if b == "" {
			continue
		}
		add(b)
		if st != nil {
			if e := st.Entries[b]; e != nil {
				if ref := strings.TrimSpace(e.LedgerRef); ref != "" {
					add(ref)
				}
				for _, mid := range e.Members {
					add(mid)
				}
			}
		}
	}
	return out
}

func extractLedgerRefFromIDs(ids []string) string {
	for _, raw := range ids {
		b := baseLineageID(raw)
		if strings.HasPrefix(b, "lg-") || strings.HasPrefix(b, "lr-") {
			return b
		}
	}
	return ""
}

func sanitizeIDToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == ':' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.TrimLeft(b.String(), "._:-")
	if len(s) > 100 {
		s = s[:100]
	}
	return s
}

func ledgerItemID(st *store.State, r entry.ResidentLedgerItem) string {
	id := strings.TrimSpace(r.ID)
	if idRe.MatchString(id) && !strings.HasPrefix(id, "profile:") && (st == nil || st.Entries[id] == nil) {
		return id
	}
	tok := sanitizeIDToken(id)
	if tok == "" {
		return ""
	}
	cand := "ledger:" + tok
	if idRe.MatchString(cand) {
		return cand
	}
	return ""
}

func portraitClaimID(st *store.State, c entry.PortraitExportClaim) string {
	id := strings.TrimSpace(c.ID)
	if idRe.MatchString(id) && !strings.HasPrefix(id, "profile:") && (st == nil || st.Entries[id] == nil) {
		return id
	}
	tok := sanitizeIDToken(id)
	if tok == "" {
		return ""
	}
	cand := "portrait:claim:" + tok
	if idRe.MatchString(cand) {
		return cand
	}
	return ""
}

func personExportRawID(p entry.PersonPortraitExport) string {
	raw := strings.TrimSpace(p.Person)
	raw = strings.TrimPrefix(raw, "person:")
	raw = strings.TrimPrefix(raw, "people:")
	return sanitizeIDToken(raw)
}

func isLedgerOpsRunbook(r entry.ResidentLedgerItem) bool {
	if strings.EqualFold(strings.TrimSpace(r.Kind), "ops_runbook") {
		return true
	}
	mc := strings.ToLower(strings.TrimSpace(r.MemoryClassV06))
	if mc == string(entry.ClassEnvProcedure) || mc == string(entry.ClassOpsRunbook) {
		return true
	}
	scope := strings.ToLower(strings.TrimSpace(r.Scope))
	if strings.HasPrefix(scope, "runtime:") {
		return true
	}
	if r.GuardrailExempt {
		return false
	}
	text := r.EffectiveText()
	if text == "" {
		return false
	}
	return entry.ClassifyOpsRunbook(&entry.Entry{Facet: entry.Interaction, Text: text})
}

func ledgerEffectiveCategories(r entry.ResidentLedgerItem) []string {
	if r.GuardrailExempt {
		return nil
	}
	var out []string
	add := func(c string) {
		if cn := entry.CategoryOf(c); cn != "" && !slices.Contains(out, cn) {
			out = append(out, cn)
		}
	}
	for _, c := range r.Categories {
		add(c)
	}
	facet := entry.Interaction
	if strings.EqualFold(strings.TrimSpace(r.Kind), entry.LedgerKindCognitivePattern) {
		facet = entry.Persona
	}
	for _, c := range entry.PayloadCategories(facet, r.EffectiveText(), r.Exception) {
		add(c)
	}
	return out
}

func ledgerExceptionSuffix(ex string) string {
	ex = strings.TrimRight(strings.TrimSpace(ex), "。.；;")
	if ex == "" {
		return ""
	}
	return "（例外：" + ex + "）"
}

func portraitClaimCategories(c entry.PortraitExportClaim) []string {
	dim := strings.ToLower(strings.TrimSpace(c.Dimension))
	if c.GuardrailExempt && !entry.IsSensitivePortraitDim(dim) {
		return nil
	}
	var out []string
	add := func(cat string) {
		if cn := entry.CategoryOf(cat); cn != "" && !slices.Contains(out, cn) {
			out = append(out, cn)
		}
	}
	for _, cat := range c.Categories {
		add(cat)
	}
	for _, cat := range entry.PayloadCategories(entry.Persona, c.Text) {
		add(cat)
	}
	switch dim {
	case entry.PortraitDimEmotionStress:
		add(entry.CatEmotion)
	case entry.PortraitDimRelationshipsFamily:
		add(entry.CatRelationships)
	case entry.PortraitDimHealthLifestyle:
		add(entry.CatHealth)
	case entry.PortraitDimFinanceLegal:
		if !slices.Contains(out, entry.CatFinance) && !slices.Contains(out, entry.CatLegalID) {
			add(entry.CatFinance)
		}
	}
	return out
}

func ledgerScore(r entry.ResidentLedgerItem) int {
	sovBonus := 0
	if r.UserEdited || strings.EqualFold(r.Origin, "user_authored") || strings.EqualFold(r.Origin, "seed_confirmed") {
		sovBonus = 20
	}
	rankBonus := 0
	if r.RankScore > 0 {
		rankBonus = int(math.Round(r.RankScore * 20))
	}
	var base int
	switch strings.ToLower(strings.TrimSpace(r.Kind)) {
	case entry.LedgerKindGuardrail:
		base = 140 + min(20, r.EvidenceCount*3) + sovBonus + rankBonus
	case entry.LedgerKindCognitivePattern:
		base = 125 + min(20, r.EvidenceCount*3) + sovBonus + rankBonus
	case entry.LedgerKindPrinciple:
		base = 110 + min(20, r.EvidenceCount*3) + sovBonus + rankBonus
	default:
		if strings.EqualFold(strings.TrimSpace(r.Status), entry.LedgerStatusHard) {
			base = 120 + min(30, r.ViolationCount*5) + min(20, r.RecentViol14d*8) + min(20, r.EvidenceCount*2) + sovBonus + rankBonus
		} else {
			base = 85 + min(25, r.ViolationCount*5) + min(20, r.EvidenceCount*3) + sovBonus + rankBonus
		}
	}
	if r.DemotedByConflict {
		base /= 2
	}
	return base
}

func isImportantL0Entry(e *entry.Entry) bool {
	if e == nil || !e.Live() {
		return false
	}
	if entry.IsTrueUserOwned(e) || entry.IsGuardrailExempt(e) || isSeedConfirmedEntry(e) || isSeedHypothesisEntry(e) {
		return true
	}
	if e.Count >= 5 && (e.Status == entry.Stable || e.Status == entry.Shifting) {
		return true
	}
	return false
}

func compileStanding(st *store.State, extras []Extra, room int, wantTrace bool) ([]Candidate, []entry.ExitTraceItem) {
	return compileStandingWithOptions(st, extras, room, wantTrace, CompileOptions{})
}

func compileStandingWithOptions(st *store.State, extras []Extra, room int, wantTrace bool, opts CompileOptions) ([]Candidate, []entry.ExitTraceItem) {
	if st == nil {
		st = &store.State{Entries: map[string]*entry.Entry{}}
	}
	var (
		hotCands    []Candidate
		guardCands  []Candidate
		l1Cands     []Candidate
		coldCands   []Candidate
		preTraces   []entry.ExitTraceItem
		preProbes   = map[string]Candidate{}
		inCands     = map[string]bool{}
		seenLedger  = map[string]bool{}
		seenClaim   = map[string]bool{}
		seenPerson  = map[string]bool{}
		absorbed    = map[string]bool{}
		contractTxt []string
	)
	recordPre := func(tr entry.ExitTraceItem) {
		if wantTrace && tr.ID != "" {
			preTraces = append(preTraces, tr)
		}
	}

	tpl := st.TemplateQuotes()
	views := collectV05Views(extras)

	effOpts := CompileOptions{
		AllocMode:               opts.AllocMode,
		AsOfDay:                 strings.TrimSpace(opts.AsOfDay),
		HubRulebook:             append(slices.Clone(views.hubRulebook), opts.HubRulebook...),
		Tombstones:              append(slices.Clone(views.tombstones), opts.Tombstones...),
		UnifiedLine:             opts.UnifiedLine,
		UnifiedLineOptions:      opts.UnifiedLineOptions,
		UnifiedLineContext:      opts.UnifiedLineContext,
		UnifiedLineAudit:        opts.UnifiedLineAudit,
		ClaimsSource:            opts.ClaimsSource,
		WireApplicabilityActive: opts.WireApplicabilityActive,
	}
	if effOpts.AllocMode == "" {
		effOpts.AllocMode = views.allocMode
	}
	effOpts.AllocMode = NormalizeStandingAllocMode(effOpts.AllocMode)
	asOfDay, now := resolveAsOf(effOpts.AsOfDay)
	effOpts.AsOfDay = asOfDay

	var unifiedItems map[string]exitline.Item
	var prelimUnifiedOpts exitline.Options
	if effOpts.UnifiedLine {
		unifiedItems = make(map[string]exitline.Item)
		prelimUnifiedOpts = effectiveUnifiedLineOptions(effOpts, asOfDay)
		prelimUnifiedOpts.MaxBytes = 0
		prelimUnifiedOpts.KeepHidden = true
	}

	hasMainProfile, hasMainPrinciple, hasMainContract := false, false, false
	l1LatestDay := ""

	// 1. Compile v0.5/v0.6 LedgerItems (ResidentLedgerItem) -> Band 0, Band 1A ([界]), Band 1B ([画]), Band 2 ([硬]/[契]).
	for _, r := range views.ledger {
		id := ledgerItemID(st, r)
		if id == "" || seenLedger[id] {
			continue
		}
		seenLedger[id] = true
		rawText := r.EffectiveText()
		kind := strings.ToLower(strings.TrimSpace(r.Kind))
		status := strings.ToLower(strings.TrimSpace(r.Status))
		traceKind := TraceKindLedgerRule
		if kind == entry.LedgerKindGuardrail || r.GuardrailExempt {
			traceKind = TraceKindGuardrail
		}
		if rawText == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(r.Origin), "seed_hypothesis") {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispUIOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
			})
			continue
		}
		switch status {
		case entry.LedgerStatusProposed:
			if !r.HotSlotEligible {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(rawText),
					Disposition: entry.ExitDispUIOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
				})
				continue
			}
		case entry.LedgerStatusDemoted, entry.LedgerStatusRetired:
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonDemotedByCounter,
			})
			continue
		case entry.LedgerStatusActive, entry.LedgerStatusHard:
		default:
			continue
		}
		if strings.EqualFold(strings.TrimSpace(r.MemoryClassV06), string(entry.ClassEphemeral)) || entry.IsAdhocIncidentShellText(rawText) {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonEphemeralExpired,
			})
			continue
		}
		if entry.IsAssistantReportingScriptText(rawText) {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonUntrustedAgentOnly,
			})
			continue
		}
		if isLedgerOpsRunbook(r) {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonOpsRunbookRecallOnly,
			})
			continue
		}
		if scope := strings.TrimSpace(r.Scope); scope != "" && !strings.EqualFold(scope, "global") {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonOpsRunbookRecallOnly,
			})
			continue
		}
		if !r.GuardrailExempt {
			if cats := ledgerEffectiveCategories(r); len(cats) > 0 || strings.TrimSpace(r.OriginSpace) != "" {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(rawText),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
				})
				continue
			}
		}

		bucket := BucketContract
		maxBytes := ContractTextMost
		facet := string(entry.Interaction)
		candKind := entry.KindRules
		switch kind {
		case entry.LedgerKindGuardrail:
			bucket = BucketGuardrail
			maxBytes = GuardrailTextMost
			facet = string(entry.Persona)
			candKind = entry.KindRules
		case entry.LedgerKindCognitivePattern:
			bucket = BucketProfile
			maxBytes = ProfileTextMost
			facet = string(entry.Persona)
			candKind = entry.KindUnderstanding
		case entry.LedgerKindPrinciple:
			// v0.7 single source: cross-event principles the overview handed to the ledger stand in Band 3 [原].
			bucket = BucketPrinciple
			maxBytes = PrincipleTextMost
			facet = string(entry.Judgement)
			candKind = entry.KindUnderstanding
		default:
			if r.GuardrailExempt && kind != entry.LedgerKindRule {
				bucket = BucketGuardrail
				maxBytes = GuardrailTextMost
				facet = string(entry.Persona)
			}
		}
		prefix := StandingPrefix(bucket, status == entry.LedgerStatusHard, r.Polarity)
		excSuffix := ledgerExceptionSuffix(r.Exception)
		line := ""
		prelimDropped := false
		var expandedCov []string
		readingIDs := slices.Clone(r.CoveredIDs)
		if effOpts.UnifiedLine {
			expandedCov = expandLineageIDs(st, r.CoveredIDs)
			itemBacking := expandedCov
			if effOpts.ClaimsSource.Active() {
				itemBacking = readingIDs
			}
			it := ledgerItemToExitItemWithSource(st, id, bucket, prefix, r, itemBacking, effOpts.UnifiedLineContext, effOpts.ClaimsSource)
			if strings.TrimSpace(it.Body) == "" {
				continue
			}
			unifiedItems[itemLaneKey(id, bucket)] = it
			prelim := exitline.FormatLine(it, prelimUnifiedOpts)
			if prelim.Dropped || prelim.Text == "" {
				prelimDropped = true
				line = prefix + StripStandingTag(rawText)
			} else {
				line = prelim.Text
			}
		} else {
			if room <= CompactModeMaxBudget && strings.TrimSpace(r.CompactText) == "" {
				compactCap := min(maxBytes, len(prefix)+CompactBodyMaxBytes+len(excSuffix))
				line = FormatResidentLine(prefix+StripStandingTag(rawText), excSuffix, compactCap)
			}
			if line == "" {
				line = FormatResidentLine(prefix+StripStandingTag(rawText), excSuffix, maxBytes)
			}
		}
		if line == "" {
			continue
		}
		lastDay := r.LastEvidenceAt
		if r.LastViolationAt > lastDay {
			lastDay = r.LastViolationAt
		}
		if len(lastDay) > 10 {
			lastDay = lastDay[:10]
		}
		if lastDay > l1LatestDay {
			l1LatestDay = lastDay
		}
		isUserOrSeed := r.UserEdited || strings.EqualFold(r.Origin, "user_authored") || strings.EqualFold(r.Origin, "seed_confirmed")
		effPermPol := entry.ClassifyPermissionPolarity(rawText, r.PermissionPolarity)
		if (r.GuardrailExempt || bucket == BucketGuardrail) && effPermPol == "" {
			effPermPol = entry.PermissionNeutral
		}
		if !effOpts.UnifiedLine {
			expandedCov = expandLineageIDs(st, r.CoveredIDs)
		}
		cand := Candidate{
			ID:                 id,
			Text:               line,
			Kind:               candKind,
			Bucket:             bucket,
			Facet:              facet,
			L1:                 true,
			FromLedger:         true,
			UserOwned:          r.UserEdited || strings.EqualFold(r.Origin, "user_authored"),
			SeedConfirmed:      strings.EqualFold(r.Origin, "seed_confirmed"),
			Hard:               status == entry.LedgerStatusHard,
			Polarity:           strings.ToLower(strings.TrimSpace(r.Polarity)),
			Score:              ledgerScore(r),
			Days:               max(1, r.EvidenceCount),
			Last:               lastDay,
			CoveredIDs:         expandedCov,
			ReadingIDs:         readingIDs,
			ViolationCount:     r.ViolationCount,
			RecentViol14d:      r.RecentViol14d,
			GuardrailExempt:    r.GuardrailExempt || bucket == BucketGuardrail,
			HardReason:         r.HardReason,
			TraceKind:          traceKind,
			LedgerRef:          id,
			EvidenceIDs:        expandedCov,
			Subjects:           slices.Clone(r.Subjects),
			MemoryClassV06:     strings.TrimSpace(r.MemoryClassV06),
			PermissionPolarity: effPermPol,
			RankScore:          r.RankScore,
			DemotedByConflict:  r.DemotedByConflict,
		}
		hotPermOK := effPermPol != entry.PermissionGrantOrRelax && (isUserOrSeed || entry.IsPermissionPolarityAllowedForAutoStanding(effPermPol))
		// I-1 / I-2 / I-3: legacy StatusActive rules failing Scheme A (or proposed Band 0 hot-slot corrections)
		// carry StandingDisqualified=true so they never enter permanent standing, while still competing for
		// Band 0 Hot Slot ONLY when HotSlotEligible=true and passing the full I-2 gate suite (including
		// polarity, tombstone, and Hub rulebook dedup enforced inside residentWithinWithTrace).
		if r.StandingDisqualified {
			if r.HotSlotEligible && hotPermOK {
				inCands[id] = true
				hc := cand
				hc.Bucket = BucketHot
				if effOpts.UnifiedLine {
					hotIt := unifiedItems[itemLaneKey(id, bucket)]
					hotIt.Lane = BucketHot
					hotIt.Identity = candidateIdentity(hc)
					unifiedItems[itemLaneKey(id, BucketHot)] = hotIt
				}
				hotCands = append(hotCands, hc)
			} else {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(rawText),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
				})
			}
			continue
		}
		// P1-2: grant_or_relax rules without explicit user/seed confirmation never enter permanent standing.
		if !isUserOrSeed && effPermPol == entry.PermissionGrantOrRelax {
			recordPre(entry.ExitTraceItem{
				ID: id, Kind: traceKind, Text: tracePreview(rawText),
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
			})
			continue
		}
		inCands[id] = true
		switch bucket {
		case BucketGuardrail:
			guardCands = append(guardCands, cand)
		case BucketProfile:
			if !prelimDropped {
				hasMainProfile = true
			}
			l1Cands = append(l1Cands, cand)
		case BucketPrinciple:
			if !prelimDropped {
				hasMainPrinciple = true
			}
			l1Cands = append(l1Cands, cand)
		default:
			if !prelimDropped {
				hasMainContract = true
			}
			l1Cands = append(l1Cands, cand)
			suppressedByGate := (len(effOpts.Tombstones) > 0 && matchesLineageTombstone(cand, effOpts.Tombstones)) ||
				(len(effOpts.HubRulebook) > 0 && func() bool { ok, _ := matchesHubRulebook(cand, effOpts.HubRulebook); return ok }())
			if !suppressedByGate && !prelimDropped {
				for _, cid := range expandedCov {
					absorbed[cid] = true
				}
				contractTxt = append(contractTxt, line)
			}
			// Band 0 Hot Slot (§6.2, I-2/I-3): the ledger's HotSlotEligible already applies the shadow switch; the
			// RecentViol14d >= 2 shortcut is kept only for user/seed-confirmed rules, so in shadow mode an automatic
			// rule never reaches Band 0 through its violation count alone.
			confirmedHot := isUserOrSeed || r.HardReason == "user_confirmed" || r.HardReason == "seed_hard"
			if (r.HotSlotEligible || (r.RecentViol14d >= 2 && confirmedHot)) && hotPermOK {
				hc := cand
				hc.Bucket = BucketHot
				if hc.Hard && !strings.HasPrefix(hc.Text, hardTagPrefix) {
					if effOpts.UnifiedLine {
						hotIt := unifiedItems[itemLaneKey(id, bucket)]
						hotIt.Lane = BucketHot
						hotIt.Prefix = hardTagPrefix
						hotIt.Identity = candidateIdentity(hc)
						unifiedItems[itemLaneKey(id, BucketHot)] = hotIt
						if hotLine := exitline.FormatLine(hotIt, prelimUnifiedOpts).Text; hotLine != "" {
							hc.Text = hotLine
						}
					} else if hotLine := FormatResidentLine(hardTagPrefix+StripStandingTag(rawText), excSuffix, HotTextMost); hotLine != "" {
						hc.Text = hotLine
					}
				} else if effOpts.UnifiedLine {
					hotIt := unifiedItems[itemLaneKey(id, bucket)]
					hotIt.Lane = BucketHot
					hotIt.Identity = candidateIdentity(hc)
					unifiedItems[itemLaneKey(id, BucketHot)] = hotIt
				}
				hotCands = append(hotCands, hc)
			}
		}
	}

	// 2. Compile v0.5 PortraitExportView claims -> Band 1A ([界] guardrails) and Band 1B ([画] identity_stage + communication_cognition).
	identityUsedBytes, identityUsedCount := 0, 0
	commUsedBytes, commUsedCount := 0, 0
	for _, pv := range views.portrait {
		if pv == nil {
			continue
		}
		for _, cl := range pv.Claims {
			id := portraitClaimID(st, cl)
			if id == "" || seenClaim[id] {
				continue
			}
			seenClaim[id] = true
			text := strings.TrimSpace(cl.Text)
			if text == "" {
				continue
			}
			dim := strings.ToLower(strings.TrimSpace(cl.Dimension))
			status := strings.ToLower(strings.TrimSpace(cl.Status))
			traceKind := TraceKindPortraitClaim
			if dim == entry.PortraitDimGuardrails {
				traceKind = TraceKindGuardrail
			}
			switch status {
			case entry.PortraitStatusProposed:
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispUIOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
				})
				continue
			case entry.PortraitStatusRejected:
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonDemotedByCounter,
				})
				continue
			case entry.PortraitStatusConfirmed:
			default:
				continue
			}
			// Hard privacy iron law: sensitive 4 portrait dimensions NEVER enter global standing.
			if entry.IsSensitivePortraitDim(dim) {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
				})
				continue
			}
			claimEvIDs := expandLineageIDs(st, cl.EvidenceIDs)
			claimLedgerRef := extractLedgerRefFromIDs(claimEvIDs)
			if dim == entry.PortraitDimGuardrails {
				exempt := cl.GuardrailExempt || entry.CanExemptGuardrail(&entry.Entry{Facet: entry.Persona, Type: entry.LedgerKindGuardrail, Text: text, GuardrailExempt: true})
				if !exempt || (!cl.GuardrailExempt && (len(cl.Categories) > 0 || strings.TrimSpace(cl.OriginSpace) != "")) {
					recordPre(entry.ExitTraceItem{
						ID: id, Kind: traceKind, Text: tracePreview(text),
						Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
					})
					continue
				}
				var line string
				if effOpts.UnifiedLine {
					it := portraitClaimToExitItemWithSource(st, id, BucketGuardrail, GuardrailTag, cl, claimEvIDs, effOpts.UnifiedLineContext, effOpts.ClaimsSource)
					if strings.TrimSpace(it.Body) == "" {
						continue
					}
					unifiedItems[itemLaneKey(id, BucketGuardrail)] = it
					prelim := exitline.FormatLine(it, prelimUnifiedOpts)
					if prelim.Dropped || prelim.Text == "" {
						line = GuardrailTag + StripStandingTag(text)
					} else {
						line = prelim.Text
					}
				} else {
					line = FormatResidentLine(GuardrailTag+StripStandingTag(text), "", GuardrailTextMost)
				}
				if line == "" {
					continue
				}
				lastDay := cl.UpdatedAt
				if len(lastDay) > 10 {
					lastDay = lastDay[:10]
				}
				inCands[id] = true
				guardCands = append(guardCands, Candidate{
					ID:              id,
					Text:            line,
					Kind:            entry.KindRules,
					Bucket:          BucketGuardrail,
					Facet:           string(entry.Persona),
					L1:              true,
					UserOwned:       cl.SourceKind == "user_edited" || cl.SourceKind == "self_statement",
					SeedConfirmed:   cl.SourceKind == "seed_confirmed",
					Score:           138,
					Days:            max(1, len(cl.EvidenceIDs)),
					Last:            lastDay,
					CoveredIDs:      claimEvIDs,
					EvidenceIDs:     claimEvIDs,
					LedgerRef:       claimLedgerRef,
					Subjects:        slices.Clone(cl.Subjects),
					GuardrailExempt: true,
					TraceKind:       TraceKindGuardrail,
				})
				continue
			}
			// Check sensitivity on non-guardrail dimensions (e.g. non_work_interests carrying a sensitive tag).
			if cats := portraitClaimCategories(cl); len(cats) > 0 || strings.TrimSpace(cl.OriginSpace) != "" {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
				})
				continue
			}
			if entry.ClassifyOpsRunbook(&entry.Entry{Facet: entry.Persona, Text: text}) {
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonOpsRunbookRecallOnly,
				})
				continue
			}
			claimProbe := Candidate{
				ID:          id,
				Text:        text,
				LedgerRef:   claimLedgerRef,
				EvidenceIDs: claimEvIDs,
				CoveredIDs:  claimEvIDs,
				Subjects:    slices.Clone(cl.Subjects),
				TraceKind:   traceKind,
			}
			// Only identity_stage (<=4 items, <=400 B) and communication_cognition (<=3 items, <=350 B) enter Band 1B (§4.5).
			switch dim {
			case entry.PortraitDimIdentityStage:
				var line string
				prelimDropped := false
				if effOpts.UnifiedLine {
					it := portraitClaimToExitItemWithSource(st, id, BucketProfile, ProfileTag, cl, claimEvIDs, effOpts.UnifiedLineContext, effOpts.ClaimsSource)
					if strings.TrimSpace(it.Body) == "" {
						continue
					}
					unifiedItems[itemLaneKey(id, BucketProfile)] = it
					prelim := exitline.FormatLine(it, prelimUnifiedOpts)
					if prelim.Dropped || prelim.Text == "" {
						prelimDropped = true
						line = ProfileTag + StripStandingTag(text)
					} else {
						line = prelim.Text
					}
				} else {
					line = FormatResidentLine(ProfileTag+StripStandingTag(text), "", ProfileTextMost)
				}
				if line == "" {
					continue
				}
				if !prelimDropped {
					sz := len(line) + residentOverhead
					if identityUsedCount >= portraitIdentityMaxItems || (identityUsedCount > 0 && identityUsedBytes+sz > portraitIdentityMaxBytes) {
						preProbes[id] = claimProbe
						recordPre(entry.ExitTraceItem{
							ID: id, Kind: traceKind, Text: tracePreview(text),
							Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonBudgetFull,
						})
						continue
					}
					identityUsedCount++
					identityUsedBytes += sz
					hasMainProfile = true
				}
				lastDay := cl.UpdatedAt
				if len(lastDay) > 10 {
					lastDay = lastDay[:10]
				}
				inCands[id] = true
				l1Cands = append(l1Cands, Candidate{
					ID:            id,
					Text:          line,
					Kind:          entry.KindUnderstanding,
					Bucket:        BucketProfile,
					Facet:         string(entry.Persona),
					L1:            true,
					UserOwned:     cl.SourceKind == "user_edited" || cl.SourceKind == "self_statement",
					SeedConfirmed: cl.SourceKind == "seed_confirmed",
					Score:         135 - identityUsedCount,
					Days:          max(1, len(cl.EvidenceIDs)),
					Last:          lastDay,
					CoveredIDs:    claimEvIDs,
					EvidenceIDs:   claimEvIDs,
					LedgerRef:     claimLedgerRef,
					Subjects:      slices.Clone(cl.Subjects),
					TraceKind:     TraceKindPortraitClaim,
				})
			case entry.PortraitDimCommunicationCognition:
				var line string
				prelimDropped := false
				if effOpts.UnifiedLine {
					it := portraitClaimToExitItemWithSource(st, id, BucketProfile, ProfileTag, cl, claimEvIDs, effOpts.UnifiedLineContext, effOpts.ClaimsSource)
					if strings.TrimSpace(it.Body) == "" {
						continue
					}
					unifiedItems[itemLaneKey(id, BucketProfile)] = it
					prelim := exitline.FormatLine(it, prelimUnifiedOpts)
					if prelim.Dropped || prelim.Text == "" {
						prelimDropped = true
						line = ProfileTag + StripStandingTag(text)
					} else {
						line = prelim.Text
					}
				} else {
					line = FormatResidentLine(ProfileTag+StripStandingTag(text), "", ProfileTextMost)
				}
				if line == "" {
					continue
				}
				if !prelimDropped {
					sz := len(line) + residentOverhead
					if commUsedCount >= portraitCommMaxItems || (commUsedCount > 0 && commUsedBytes+sz > portraitCommMaxBytes) {
						preProbes[id] = claimProbe
						recordPre(entry.ExitTraceItem{
							ID: id, Kind: traceKind, Text: tracePreview(text),
							Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonBudgetFull,
						})
						continue
					}
					commUsedCount++
					commUsedBytes += sz
					hasMainProfile = true
				}
				lastDay := cl.UpdatedAt
				if len(lastDay) > 10 {
					lastDay = lastDay[:10]
				}
				inCands[id] = true
				l1Cands = append(l1Cands, Candidate{
					ID:            id,
					Text:          line,
					Kind:          entry.KindUnderstanding,
					Bucket:        BucketProfile,
					Facet:         string(entry.Persona),
					L1:            true,
					UserOwned:     cl.SourceKind == "user_edited" || cl.SourceKind == "self_statement",
					SeedConfirmed: cl.SourceKind == "seed_confirmed",
					Score:         125 - commUsedCount,
					Days:          max(1, len(cl.EvidenceIDs)),
					Last:          lastDay,
					CoveredIDs:    claimEvIDs,
					EvidenceIDs:   claimEvIDs,
					LedgerRef:     claimLedgerRef,
					Subjects:      slices.Clone(cl.Subjects),
					TraceKind:     TraceKindPortraitClaim,
				})
			default:
				// values_beliefs, thinking_decision, non_work_interests stay in on-demand recall (portrait:<dim>).
				preProbes[id] = claimProbe
				recordPre(entry.ExitTraceItem{
					ID: id, Kind: traceKind, Text: tracePreview(text),
					Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonBudgetFull,
				})
			}
		}
	}

	// 3. Record ExitTrace for PersonPortraits (hard privacy iron law: 0 person portraits ever enter global standing).
	if wantTrace {
		for _, pp := range views.people {
			rawID := personExportRawID(pp)
			if rawID == "" || seenPerson[rawID] {
				continue
			}
			seenPerson[rawID] = true
			disp := entry.ExitDispRecallOnly
			if strings.EqualFold(strings.TrimSpace(pp.PortraitTier), entry.PortraitTierExcluded) {
				disp = entry.ExitDispExcluded
			}
			preview := strings.TrimSpace(pp.PortraitSummary)
			if preview == "" {
				preview = strings.TrimSpace(pp.Name)
			}
			recordPre(entry.ExitTraceItem{
				ID:            "person:portrait:" + rawID,
				Kind:          TraceKindPersonPortrait,
				Text:          tracePreview(preview),
				Disposition:   disp,
				ExcludeReason: entry.ExitReasonSensitiveSceneGated,
			})
		}
	}

	// 4. Collect regular L1 overview Extras across bands and track covered L0 IDs.
	for _, x := range extras {
		e := x.Entry
		if strings.TrimSpace(e.ID) == "" || st.Entries[e.ID] != nil || !idRe.MatchString(e.ID) {
			continue
		}
		if inCands[e.ID] {
			continue
		}
		if e.Facet == string(entry.Tools) || strings.HasPrefix(e.ID, "ov:runbook:") {
			recordPre(entry.ExitTraceItem{
				ID: e.ID, Kind: TraceKindEntry, Text: tracePreview(e.Text),
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonOpsRunbookRecallOnly,
			})
			continue
		}
		if !x.GuardrailExempt && (len(e.Categories) > 0 || e.OriginSpace != "") {
			recordPre(entry.ExitTraceItem{
				ID: e.ID, Kind: TraceKindEntry, Text: tracePreview(e.Text),
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
			})
			continue
		}
		if x.Kind == "" || entry.TemplateBackedWith(st.Entries, x.Evidence, tpl, st.QuoteOf) {
			continue
		}
		if x.Last > l1LatestDay {
			l1LatestDay = x.Last
		}
		bucket := BucketPrinciple
		maxBytes := PrincipleTextMost
		switch x.L1Kind {
		case BucketGuardrail:
			bucket = BucketGuardrail
			maxBytes = GuardrailTextMost
		case BucketProfile:
			bucket = BucketProfile
			maxBytes = ProfileTextMost
		case BucketContract:
			bucket = BucketContract
			maxBytes = ContractTextMost
		case BucketPrinciple:
			bucket = BucketPrinciple
			maxBytes = PrincipleTextMost
		default:
			if x.GuardrailExempt {
				bucket = BucketGuardrail
				maxBytes = GuardrailTextMost
			} else if x.Kind == entry.KindRules {
				bucket = BucketContract
				maxBytes = ContractTextMost
			}
		}
		prefix := StandingPrefix(bucket, x.Hard, x.Polarity)
		text := ""
		prelimDropped := false
		var covIDs []string
		readingIDs := mergeUniqueStrings(x.CoveredIDs, x.Evidence)
		if effOpts.UnifiedLine {
			covIDs = expandLineageIDs(st, readingIDs)
			itemBacking := covIDs
			if effOpts.ClaimsSource.Active() {
				itemBacking = readingIDs
			}
			it := overviewExtraToExitItemWithSource(st, e.ID, bucket, prefix, x, itemBacking, effOpts.UnifiedLineContext, effOpts.ClaimsSource)
			if strings.TrimSpace(it.Body) == "" {
				continue
			}
			unifiedItems[itemLaneKey(e.ID, bucket)] = it
			prelim := exitline.FormatLine(it, prelimUnifiedOpts)
			if prelim.Dropped || prelim.Text == "" {
				prelimDropped = true
				text = prefix + StripStandingTag(it.Body)
			} else {
				text = prelim.Text
			}
		} else if strings.TrimSpace(x.Body) != "" {
			text = FormatResidentLine(prefix+strings.TrimSpace(x.Body), x.Suffix, maxBytes)
		} else {
			text = FormatResidentLine(prefix+strings.TrimSpace(e.Text), "", maxBytes)
		}
		if text == "" {
			continue
		}
		quotes := x.Quotes
		if quotes <= 0 {
			quotes = len(x.Evidence)
		}
		if !effOpts.UnifiedLine {
			covIDs = expandLineageIDs(st, mergeUniqueStrings(x.CoveredIDs, x.Evidence))
		}
		traceKind := TraceKindEntry
		if bucket == BucketGuardrail || x.GuardrailExempt {
			traceKind = TraceKindGuardrail
		}
		cand := Candidate{
			ID:              e.ID,
			Text:            text,
			Kind:            x.Kind,
			Bucket:          bucket,
			Facet:           e.Facet,
			L1:              true,
			Hard:            x.Hard,
			Score:           x.Score,
			Days:            quotes,
			Last:            x.Last,
			Polarity:        x.Polarity,
			ReadingIDs:      readingIDs,
			Dimension:       x.Dimension,
			Group:           x.Group,
			CoveredIDs:      covIDs,
			EvidenceIDs:     covIDs,
			LedgerRef:       extractLedgerRefFromIDs(covIDs),
			Subjects:        slices.Clone(e.Subjects),
			ViolationCount:  x.ViolationCount,
			GuardrailExempt: x.GuardrailExempt || bucket == BucketGuardrail,
			TraceKind:       traceKind,
		}
		inCands[e.ID] = true
		switch bucket {
		case BucketGuardrail:
			guardCands = append(guardCands, cand)
		case BucketProfile:
			if !prelimDropped {
				hasMainProfile = true
			}
			l1Cands = append(l1Cands, cand)
		case BucketContract:
			if !prelimDropped {
				hasMainContract = true
				for _, id := range covIDs {
					absorbed[id] = true
				}
				contractTxt = append(contractTxt, text)
			}
			l1Cands = append(l1Cands, cand)
		default:
			if !prelimDropped {
				hasMainPrinciple = true
			}
			l1Cands = append(l1Cands, cand)
		}
	}

	// 5. Collect Band 0 Hot Slot, Band 1A Guardrail L0, uncovered high-priority sovereign/seed L0 fallback (L1 semantic
	// coverage contract §6.1), and cold-start ordinary L0 candidates.
	entryIDs := make([]string, 0, len(st.Entries))
	for id := range st.Entries {
		entryIDs = append(entryIDs, id)
	}
	if wantTrace {
		sort.Strings(entryIDs)
	}
	needCold := !hasMainProfile || !hasMainPrinciple || !hasMainContract
	var deferredImportant []*entry.Entry

	for _, id := range entryIDs {
		e := st.Entries[id]
		if e == nil || !idRe.MatchString(e.ID) {
			continue
		}
		hc, ok := HotSlotCandidate(st, e, tpl, now)
		if !ok && hasMainContract && l1LatestDay != "" {
			hc, ok = UnabsorbedRuleHotCandidate(st, e, tpl, l1LatestDay, now)
		}
		if ok {
			if effOpts.UnifiedLine {
				it := entryToExitItemWithSource(st, e, hc.Bucket, "", candidateIdentity(hc), effOpts.UnifiedLineContext, effOpts.ClaimsSource)
				unifiedItems[itemLaneKey(e.ID, hc.Bucket)] = it
				if line := exitline.FormatLine(it, prelimUnifiedOpts).Text; line != "" {
					hc.Text = line
				}
			}
			if !hc.Pinned {
				refAbsorbed := e.LedgerRef != "" && inCands[strings.TrimSpace(e.LedgerRef)]
				if absorbed[baseLineageID(e.ID)] || refAbsorbed || slices.ContainsFunc(contractTxt, func(t string) bool { return norm.Jaccard(StripStandingTag(t), StripStandingTag(hc.Text)) >= sameRule }) {
					if wantTrace {
						deferredImportant = append(deferredImportant, e)
					}
					continue // absorbed by L1/ledger contract
				}
			}
			inCands[e.ID] = true
			hotCands = append(hotCands, hc)
			continue
		}

		// High-priority sovereign / confirmed-seed / guardrail-exempt L0 entries are ALWAYS passed to ResidentWithin
		// so L1 semantic coverage can verify whether they are actually covered and supplement uncovered ones (§6.1).
		isGuard := entry.IsGuardrailExempt(e) && entry.CanExemptGuardrail(e)
		isHighPri := entry.IsTrueUserOwned(e) || isSeedConfirmedEntry(e) || isGuard
		if isHighPri {
			if c, ok := curatedCandidateWithMode(st, e, tpl, effOpts.UnifiedLine); ok {
				if effOpts.UnifiedLine {
					pfx := ""
					if c.Bucket == BucketGuardrail {
						pfx = GuardrailTag
					}
					it := entryToExitItemWithSource(st, e, c.Bucket, pfx, candidateIdentity(c), effOpts.UnifiedLineContext, effOpts.ClaimsSource)
					unifiedItems[itemLaneKey(e.ID, c.Bucket)] = it
					if line := exitline.FormatLine(it, prelimUnifiedOpts).Text; line != "" {
						c.Text = line
					}
				}
				inCands[e.ID] = true
				if c.Bucket == BucketGuardrail {
					guardCands = append(guardCands, c)
				} else {
					coldCands = append(coldCands, c)
				}
				continue
			}
		}

		if needCold {
			coldOK := entry.ColdStartEligible(e) ||
				(e.Facet == entry.Persona && (entry.IsTrueUserOwned(e) || (e.Status == entry.Stable && e.Count >= 2))) ||
				(e.Facet == entry.Interaction && (entry.IsTrueUserOwned(e) || (e.Status == entry.Stable && e.Count >= 2)) && !entry.IsOpsRunbookEntry(e))
			if coldOK {
				if c, ok := curatedCandidateWithMode(st, e, tpl, effOpts.UnifiedLine); ok {
					if (c.Bucket == BucketProfile && !hasMainProfile) ||
						(c.Bucket == BucketPrinciple && !hasMainPrinciple) ||
						(c.Bucket == BucketContract && !hasMainContract) ||
						c.Bucket == BucketGuardrail {
						if effOpts.UnifiedLine {
							pfx := ""
							if c.Bucket == BucketGuardrail {
								pfx = GuardrailTag
							}
							it := entryToExitItemWithSource(st, e, c.Bucket, pfx, candidateIdentity(c), effOpts.UnifiedLineContext, effOpts.ClaimsSource)
							unifiedItems[itemLaneKey(e.ID, c.Bucket)] = it
							if line := exitline.FormatLine(it, prelimUnifiedOpts).Text; line != "" {
								c.Text = line
							}
						}
						inCands[e.ID] = true
						if c.Bucket == BucketGuardrail {
							guardCands = append(guardCands, c)
						} else {
							coldCands = append(coldCands, c)
						}
						continue
					}
				}
			}
		}

		if wantTrace && isImportantL0Entry(e) && !inCands[e.ID] {
			deferredImportant = append(deferredImportant, e)
		}
	}

	cands := make([]Candidate, 0, len(hotCands)+len(guardCands)+len(l1Cands)+len(coldCands))
	cands = append(cands, hotCands...)
	cands = append(cands, guardCands...)
	cands = append(cands, l1Cands...)
	cands = append(cands, coldCands...)

	if effOpts.UnifiedLine {
		cands = mergeUnifiedCandidates(cands, unifiedItems, effOpts, asOfDay, recordPre)
	} else if effOpts.ClaimsSource.Active() {
		cands = filterClaimsCandidates(st, cands, effOpts, asOfDay, recordPre)
	}

	chosen, resTraces := residentWithinWithTrace(cands, room, ResidentMostFor(room), wantTrace, effOpts)
	if !wantTrace {
		return chosen, nil
	}

	// Build final deduplicated trace list combining resident compiler traces, pre-filtered traces (upgrading any
	// false budget_full whose lineage is covered by standing or Hub rulebook), and deferred important L0 entries.
	byID := map[string]entry.ExitTraceItem{}
	order := make([]string, 0, len(resTraces)+len(preTraces)+len(deferredImportant))
	addTrace := func(tr entry.ExitTraceItem) {
		if tr.ID == "" {
			return
		}
		if prev, exists := byID[tr.ID]; exists {
			if prev.Disposition == entry.ExitDispStanding {
				return
			}
			byID[tr.ID] = tr
			return
		}
		byID[tr.ID] = tr
		order = append(order, tr.ID)
	}
	for _, tr := range resTraces {
		addTrace(tr)
	}
	for _, tr := range preTraces {
		if tr.ExcludeReason == entry.ExitReasonBudgetFull {
			if probe, ok := preProbes[tr.ID]; ok {
				if len(effOpts.Tombstones) > 0 && matchesLineageTombstone(probe, effOpts.Tombstones) {
					tr.Disposition = entry.ExitDispExcluded
					tr.ExcludeReason = entry.ExitReasonDemotedByCounter
				} else if cov, covID := coveredByStanding(probe, chosen); cov {
					tr.Disposition = entry.ExitDispCoveredByStanding
					tr.CoveredBy = covID
					tr.ExcludeReason = ""
				} else if len(effOpts.HubRulebook) > 0 {
					if matched, rbRef := matchesHubRulebook(probe, effOpts.HubRulebook); matched {
						tr.Disposition = entry.ExitDispCoveredByStanding
						tr.CoveredBy = rbRef
						tr.ExcludeReason = ""
					}
				}
			}
		}
		addTrace(tr)
	}
	for _, e := range deferredImportant {
		if _, exists := byID[e.ID]; exists {
			continue
		}
		addTrace(classifyExcludedL0Trace(st, e, chosen, effOpts))
	}

	outTraces := make([]entry.ExitTraceItem, 0, len(order))
	for _, id := range order {
		outTraces = append(outTraces, byID[id])
	}
	return chosen, outTraces
}

func classifyExcludedL0Trace(st *store.State, e *entry.Entry, chosen []Candidate, opts CompileOptions) entry.ExitTraceItem {
	kind := TraceKindEntry
	if entry.IsGuardrailExempt(e) {
		kind = TraceKindGuardrail
	}
	preview := tracePreview(recall.Head(e))
	if isSeedHypothesisEntry(e) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispUIOnly, ExcludeReason: entry.ExitReasonPendingUserConfirm,
		}
	}
	if entry.IsOpsRunbookEntry(e) || e.Facet == entry.Tools {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonOpsRunbookRecallOnly,
		}
	}
	if entry.IsEphemeral(e) || entry.IsAdhocIncidentShell(e) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonEphemeralExpired,
		}
	}
	if entry.IsAssistantNote(e.Origin) || entry.IsAssistantReportingScript(e) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonUntrustedAgentOnly,
		}
	}
	if e.Facet == entry.Persona && entry.IsUntrustedAgentOnly(e) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonUntrustedAgentOnly,
		}
	}
	if e.Facet == entry.People {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
		}
	}
	if !(entry.IsGuardrailExempt(e) && entry.CanExemptGuardrail(e)) {
		cats, space, _ := Tags(st, e)
		if len(cats) > 0 || (space != "" && !entry.IsWorkMethodFacet(e.Facet)) {
			return entry.ExitTraceItem{
				ID: e.ID, Kind: kind, Text: preview,
				Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonSensitiveSceneGated,
			}
		}
	}
	if cov := entry.CoveredBy(e); cov != "" && coverLive(st, e) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispCoveredByStanding, CoveredBy: cov,
		}
	}
	rawEvIDs := append([]string{e.ID}, e.Members...)
	if e.MemberSummary != nil && len(e.MemberSummary.GrandLineageIDs) > 0 {
		rawEvIDs = append(rawEvIDs, e.MemberSummary.GrandLineageIDs...)
	}
	evIDs := expandLineageIDs(st, rawEvIDs)
	probe := Candidate{
		ID:          e.ID,
		Text:        ResidentText(e),
		LedgerRef:   strings.TrimSpace(e.LedgerRef),
		EvidenceIDs: evIDs,
		CoveredIDs:  evIDs,
	}
	if len(opts.Tombstones) > 0 && matchesLineageTombstone(probe, opts.Tombstones) {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispExcluded, ExcludeReason: entry.ExitReasonDemotedByCounter,
		}
	}
	if cov, covID := coveredByStanding(probe, chosen); cov {
		return entry.ExitTraceItem{
			ID: e.ID, Kind: kind, Text: preview,
			Disposition: entry.ExitDispCoveredByStanding, CoveredBy: covID,
		}
	}
	if len(opts.HubRulebook) > 0 {
		if matched, rbRef := matchesHubRulebook(probe, opts.HubRulebook); matched {
			return entry.ExitTraceItem{
				ID: e.ID, Kind: kind, Text: preview,
				Disposition: entry.ExitDispCoveredByStanding, CoveredBy: rbRef,
			}
		}
	}
	return entry.ExitTraceItem{
		ID: e.ID, Kind: kind, Text: preview,
		Disposition: entry.ExitDispRecallOnly, ExcludeReason: entry.ExitReasonBudgetFull,
	}
}

func mergeUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, s := range a {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
