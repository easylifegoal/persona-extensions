package settle

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

// ErrHubSystemMismatch is returned by CheckHubSystemMapping and
// FoldForWireForHub when a Hub reports a non-empty current system id that does
// not match HubSystemPersona ("persona").
var ErrHubSystemMismatch = errors.New("hub system id does not match persona")

// CheckHubSystemMapping verifies that the Hub's reported current system id
// matches HubSystemPersona. An empty hubSystemID indicates the Hub did not
// advertise a system id and passes conservatively; any non-empty mismatched id
// returns ErrHubSystemMismatch.
func CheckHubSystemMapping(hubSystemID string) error {
	s := strings.ToLower(strings.TrimSpace(hubSystemID))
	if s == "" || s == HubSystemPersona {
		return nil
	}
	return fmt.Errorf("%w: got %q, want %q", ErrHubSystemMismatch, hubSystemID, HubSystemPersona)
}

// FoldForWireForHub validates the Hub system mapping before folding r via
// FoldForWire. If CheckHubSystemMapping fails, it returns a NoSend result and
// the mismatch error so no mis-addressed wire block is ever emitted.
// hubReincluded must come from an explicit Hub capability (default false;
// callers never infer it from Hub version or build numbers).
func FoldForWireForHub(
	r ClaimsReading,
	corrections []ClaimsCorrection,
	now string,
	hubReincluded bool,
	hubSystemID string,
) (WireApplicability, error) {
	if err := CheckHubSystemMapping(hubSystemID); err != nil {
		return WireApplicability{NoSend: true}, err
	}
	return FoldForWire(r, corrections, now, hubReincluded), nil
}

// NormalizeMainSpaceNames returns the sorted, normalized main space name list
// from the same source used by ComputeApplicability and MatchClaims (["main"]
// when names is empty). Callers across packages share this single helper so
// main-conversation origin detection and wire projection never diverge.
func NormalizeMainSpaceNames(names []string) []string {
	set := mainNameSet(names)
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// KnownProjectsFromKB projects the knowledge-base projects' ids, names, and
// aliases into the flat KnownProjects list accepted by ClaimsContext and
// ApplicabilityInput. Production service paths, curate, and offline audits
// share this single helper so project scope resolution never diverges.
func KnownProjectsFromKB(projects []entry.KBProject) []string {
	if len(projects) == 0 {
		return nil
	}
	var out []string
	for _, p := range projects {
		for _, n := range append([]string{p.ID, p.Name}, p.Aliases...) {
			if n = strings.TrimSpace(n); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// EntryIsMemberContainer reports whether e is a class or abstract entry read
// through its live members rather than its own entry-level fields.
func EntryIsMemberContainer(e *entry.Entry) bool {
	return e != nil && (e.Grain == entry.Class || e.Grain == entry.Abstract) && len(e.Members) > 0
}

// ContractTopEntries prunes any entry in tops that is already covered as a
// direct live leaf member of a class/abstract container present in tops.
// Sub-containers and grandchildren are never marked covered because
// BuildContractMembers expands only one container level below a top container
// (depth 1 -> depth 2), so a sub-container nested under a top container yields
// zero groups if pruned from tops.
func ContractTopEntries(tops []*entry.Entry, live func(string) *entry.Entry) []*entry.Entry {
	if len(tops) < 2 {
		return tops
	}
	topByID := make(map[string]*entry.Entry, len(tops))
	for _, e := range tops {
		if e != nil {
			if id := strings.TrimSpace(e.ID); id != "" {
				topByID[id] = e
			}
		}
	}
	resolve := func(id string) *entry.Entry {
		if live != nil {
			if e := live(id); e != nil {
				return e
			}
		}
		return topByID[id]
	}
	covered := make(map[string]bool)
	for _, e := range tops {
		if !EntryIsMemberContainer(e) {
			continue
		}
		rootID := strings.TrimSpace(e.ID)
		for _, rawID := range e.Members {
			mid := strings.TrimSpace(rawID)
			if mid == "" || mid == rootID {
				continue
			}
			child := resolve(mid)
			if child == nil || EntryIsMemberContainer(child) {
				continue
			}
			covered[mid] = true
		}
	}
	if len(covered) == 0 {
		return tops
	}
	out := make([]*entry.Entry, 0, len(tops))
	for _, e := range tops {
		if e == nil {
			continue
		}
		if covered[strings.TrimSpace(e.ID)] {
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return tops
	}
	return out
}

// Machine-readable reasons returned by ReadingHasUserPartialExclusion when a
// context-unaware exit omits an entry whose user-grade partial exclusions or
// pure-seed scope limits cannot be enforced on the wire (or merged into
// synthesized text).
const (
	UserPartialExclusionWhere = "user_partial_exclusion_where"
	UserPartialExclusionWho   = "user_partial_exclusion_who"
	UserPartialExclusionWhen  = "user_partial_exclusion_when"
	SeedLimitedScopeWhere     = "seed_limited_scope_where"
)

type claimRestrictionGrade uint8

const (
	claimGradeReading claimRestrictionGrade = iota
	claimGradeUser
	claimGradeSeedScope
)

type claimRestrictionDim uint8

const (
	claimDimWhere claimRestrictionDim = iota
	claimDimWho
	claimDimWhen
)

// claimGroupRestrictionGrade is the single shared classification for group-
// carried restrictions across where, who, and when when wire enforcement is
// unavailable (or before merging into synthesized summaries):
//   - where: only pure seed groups (main's claimSeedOnly) trigger protection
//     under the separate SeedLimitedScopeWhere reason so a project-scoped seed
//     never widens to unlimited; direct, birth-channel, inferred, and legacy
//     group place scopes stay wide (user-grade log exclusions are handled
//     separately via By=user log replay).
//   - who: group keys carry no actor exclusions (only correction log events do).
//   - when: only directly stated non-seed groups (main's claimGroupDirect) and
//     user-authored birth-channel groups (about_me / onboarding) count as
//     user-grade time windows; inferred, seed, and legacy windows stay
//     reading-grade.
func claimGroupRestrictionGrade(g entry.ClaimGroup, dim claimRestrictionDim) claimRestrictionGrade {
	switch dim {
	case claimDimWhere:
		if claimSeedOnly(g) {
			return claimGradeSeedScope
		}
		return claimGradeReading
	case claimDimWho:
		return claimGradeReading
	case claimDimWhen:
		if claimGroupDirect(g) || g.K.B == entry.ClaimBornAboutMe || g.K.B == entry.ClaimBornOnboarding {
			return claimGradeUser
		}
		return claimGradeReading
	default:
		return claimGradeReading
	}
}

// ReadingHasUserPartialExclusion reports whether r (with its per-entry
// corrections at moment now) carries an active user-grade partial exclusion in
// where, who, or when, or a pure-seed limited place scope (reported under the
// separate SeedLimitedScopeWhere reason), returning the first reason code.
// Use ReadingUserPartialExclusionReasons when every active dimension must be
// checked individually (e.g., at the wire boundary where one dimension may be
// enforced while another degrades).
func ReadingHasUserPartialExclusion(r ClaimsReading, corrections []ClaimsCorrection, now string) (bool, string) {
	reasons := ReadingUserPartialExclusionReasons(r, corrections, now)
	if len(reasons) == 0 {
		return false, ""
	}
	return true, reasons[0]
}

// ReadingHasUserGradeDeadline reports whether any live group in r carries a
// user-grade bounded time window (direct statement, about_me, or onboarding).
func ReadingHasUserGradeDeadline(r ClaimsReading) bool {
	live := claimLiveGroups(r)
	for _, g := range live.Groups {
		if claimGroupRestrictionGrade(g.Group, claimDimWhen) == claimGradeUser &&
			g.App.Time.Value == TriLimited {
			return true
		}
	}
	return false
}

// ReadingUserPartialExclusionReasons evaluates all three applicability
// dimensions (where, who, when) independently and returns every active
// user-grade partial exclusion or pure-seed limited place scope reason code
// in deterministic order without stopping at the first hit:
//   - where: any active user-grade place exclusion (own log or member-inherited),
//     plus a separate SeedLimitedScopeWhere when a pure seed group is limited
//     to concrete places and no live group makes place unlimited;
//   - who: any active user-grade actor exclusion (own log or member-inherited);
//   - when: any user-grade group (direct statement, about_me, or onboarding)
//     carrying an unresolved to-do close event bound, OR differing effective
//     user-grade windows at `now` where at least one counting occasion is
//     currently active AND at least one counting occasion is currently inactive
//     (differing windows that are all currently active at `now` can be decided
//     locally by the extension and emit normally).
func ReadingUserPartialExclusionReasons(r ClaimsReading, corrections []ClaimsCorrection, now string) []string {
	live := claimLiveGroups(r)
	if len(live.Groups) == 0 {
		return nil
	}
	user := replayApplicabilityCorrections(gradeEvents(corrections, false))
	all := replayApplicabilityCorrections(allEvents(corrections))

	var reasons []string
	addReason := func(reason string) {
		if reason != "" && !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}

	// 1. Where: any active user-grade place exclusion (own log or member-
	// inherited), plus pure seed group limited to concrete places when no live
	// group makes the reading unlimited.
	hasUserWhere := len(user.placeExcluded) > 0 || user.placeExcludeAll
	readingOnlyPlaces := make(map[string]bool)
	for k := range all.placeExcluded {
		if _, isUser := user.placeExcluded[k]; !isUser {
			readingOnlyPlaces[k] = true
		}
	}
	readingOnlyPlaceAll := all.placeExcludeAll && !user.placeExcludeAll
	anyUnlimitedPlace := false
	hasSeedLimitedPlace := false
	for _, g := range live.Groups {
		if g.App.Place.ExcludeAll && !readingOnlyPlaceAll {
			hasUserWhere = true
		}
		for _, p := range g.App.Place.NotApplicableAt {
			if !readingOnlyPlaces[placeKey(cleanPlace(p))] {
				hasUserWhere = true
			}
		}
		if g.App.Place.Value == TriUnlimited {
			anyUnlimitedPlace = true
		} else if claimGroupRestrictionGrade(g.Group, claimDimWhere) == claimGradeSeedScope &&
			g.App.Place.Value == TriLimited && len(g.App.Place.LimitedTo) > 0 {
			hasSeedLimitedPlace = true
		}
	}
	if hasUserWhere {
		addReason(UserPartialExclusionWhere)
	}
	if hasSeedLimitedPlace && !anyUnlimitedPlace {
		addReason(SeedLimitedScopeWhere)
	}

	// 2. Who: any active user-grade actor exclusion (own log or member-
	// inherited). Group keys carry no actor exclusions.
	hasUserWho := len(user.actorExcluded) > 0 || user.actorExcludeAll
	readingOnlyActors := make(map[ActorRole]bool)
	for role := range all.actorExcluded {
		if !user.actorExcluded[role] {
			readingOnlyActors[role] = true
		}
	}
	readingOnlyActorAll := all.actorExcludeAll && !user.actorExcludeAll
	for _, g := range live.Groups {
		if g.App.Actor.ExcludeAll && !readingOnlyActorAll {
			hasUserWho = true
		}
		for _, role := range g.App.Actor.Excluded {
			if !readingOnlyActors[role] {
				hasUserWho = true
			}
		}
	}
	if hasUserWho {
		addReason(UserPartialExclusionWho)
	}

	// 3. When: only user-grade time groups (claimGroupRestrictionGrade(..., claimDimWhen)
	// == claimGradeUser, i.e., main's claimGroupDirect plus about_me/onboarding
	// birth channels) trigger UserPartialExclusionWhen, and only for the two
	// cases the extension cannot decide locally at `now`:
	//   (a) an unresolved to-do close event bound;
	//   (b) at `now`, at least one counting occasion is currently active AND at
	//       least one counting occasion is currently inactive under user-grade
	//       time bounds (when all occasions are currently active, the entry
	//       applies everywhere right now and emits normally; when all are
	//       inactive, ClaimsAllExpired handles it locally).
	hasUserWhen := false
	for _, g := range live.Groups {
		if claimGroupRestrictionGrade(g.Group, claimDimWhen) == claimGradeUser &&
			g.App.Time.TodoEnd != nil && strings.TrimSpace(g.App.Time.TodoEnd.ResolvedAt) == "" {
			hasUserWhen = true
			break
		}
	}
	now = strings.TrimSpace(now)
	if !hasUserWhen && now != "" {
		tp := TimePoint(now)
		hasUserBoundedWindow := false
		anyActive := false
		anyInactive := false
		for _, p := range claimCandidateSessions(live, corrections) {
			for _, actor := range claimCheckActors() {
				for _, f := range claimSessionsFor(p, actor, now) {
					if !claimsShownIgnoringTime(live, f) {
						continue
					}
					counts, _ := claimCounting(live, f)
					wIdx, nIdx := claimTimeChoose(live, sessionPlaceNode(f), counts)
					uw := WireWhen{Mode: WireModeUnstated}
					if wIdx >= 0 && !(nIdx >= 0 && Valid(&entry.ValidTime{F: live.Groups[nIdx].Group.LastDay()}, tp)) {
						if claimGroupRestrictionGrade(live.Groups[wIdx].Group, claimDimWhen) == claimGradeUser {
							uw = wireWhenOf(live.Groups[wIdx].App.Time)
							if uw.Mode == WireModeLimited {
								hasUserBoundedWindow = true
							}
						}
					}
					active := true
					if uw.Mode == WireModeLimited {
						endDate := ""
						if uw.End != nil {
							endDate = strings.TrimSpace(uw.End.Date)
						}
						wvt := &entry.ValidTime{F: strings.TrimSpace(uw.Start), T: endDate}
						active = Valid(wvt, tp)
					}
					if active {
						anyActive = true
					} else {
						anyInactive = true
					}
				}
			}
		}
		if hasUserBoundedWindow && anyActive && anyInactive {
			hasUserWhen = true
		}
	}
	if hasUserWhen {
		addReason(UserPartialExclusionWhen)
	}
	return reasons
}

// ExportAllowsReadingAtSession evaluates a claims reading for an occasion-aware
// static file exit (such as instructions.md or projects/<slug>.md):
//   - globally dead entries (no groups, excluded everywhere, >32 user
//     exclusions, all expired / not yet started) are always blocked;
//   - user-grade exclusions and directly stated constraints covering sess are
//     enforced (never breached);
//   - reading-grade-only restrictions (reading-grade NotHere or non-direct
//     model-inferred scope limits) are widened and allowed.
func ExportAllowsReadingAtSession(r ClaimsReading, corrections []ClaimsCorrection, sess SessionFacts) (bool, string) {
	if len(r.Groups) == 0 {
		return false, FoldNoSendNoGroups
	}
	w := FoldForWire(r, corrections, sess.Now, true)
	if w.NoSend {
		if w.NoSendReason != "" {
			return false, w.NoSendReason
		}
		return false, FoldNoSendExcludedEverywhere
	}
	if exp, notYet := ClaimsAllExpired(r, corrections, sess.Now); exp || notYet {
		return false, string(HideExpired)
	}
	m := MatchClaims(r, sess)
	if m.Shown {
		return true, ""
	}
	switch m.Reason {
	case HideExpired:
		return false, string(HideExpired)
	case HidePlaceCorrected:
		if sessionBlockedByUserPlaceExclusion(r, corrections, sess) {
			return false, string(HidePlaceCorrected)
		}
		// Hidden solely by a reading-grade place exclusion: widen.
		return true, ""
	case HideActorCorrected:
		if sessionBlockedByUserActorExclusion(r, corrections, sess) {
			return false, string(HideActorCorrected)
		}
		// Hidden solely by a reading-grade actor exclusion: widen.
		return true, ""
	case HidePlaceMismatch, HideActorMismatch:
		for _, g := range claimLiveGroups(r).Groups {
			if claimGroupDirect(g.Group) {
				return false, string(m.Reason)
			}
		}
		// Only non-direct reading-inferred limits exist: widen.
		return true, ""
	default:
		return false, string(m.Reason)
	}
}

func sessionBlockedByUserPlaceExclusion(r ClaimsReading, corrections []ClaimsCorrection, sess SessionFacts) bool {
	user := replayApplicabilityCorrections(gradeEvents(corrections, false))
	all := replayApplicabilityCorrections(allEvents(corrections))
	sessNode := sessionPlaceNode(sess)
	if user.placeExcludeAll {
		lifted := false
		for _, w := range user.placeWidened {
			if placeSameLine(explicitPlaceNode(w.place), sessNode) {
				lifted = true
				break
			}
		}
		if !lifted {
			return true
		}
	}
	for _, x := range user.placeExcluded {
		xn := explicitPlaceNode(x)
		if !placeCovers(xn, sessNode) {
			continue
		}
		var widened []Place
		for _, w := range user.placeWidened {
			widened = append(widened, w.place)
		}
		lifted, _ := widenedLiftsExclusion(xn, widened, sessNode)
		if !lifted {
			return true
		}
	}
	// Check member-inherited user place exclusions on live groups (member
	// propagation only carries user-grade exclusions).
	readingOnlyPlaces := make(map[string]bool)
	for k := range all.placeExcluded {
		if _, isUser := user.placeExcluded[k]; !isUser {
			readingOnlyPlaces[k] = true
		}
	}
	readingOnlyAll := all.placeExcludeAll && !user.placeExcludeAll
	for _, g := range claimLiveGroups(r).Groups {
		if g.App.Place.ExcludeAll && !readingOnlyAll {
			lifted := false
			for _, w := range g.App.Place.WidenedTo {
				if placeSameLine(explicitPlaceNode(w), sessNode) {
					lifted = true
					break
				}
			}
			if !lifted {
				return true
			}
		}
		for _, x := range g.App.Place.NotApplicableAt {
			if readingOnlyPlaces[placeKey(cleanPlace(x))] {
				continue
			}
			xn := explicitPlaceNode(x)
			if !placeCovers(xn, sessNode) {
				continue
			}
			lifted, _ := widenedLiftsExclusion(xn, g.App.Place.WidenedTo, sessNode)
			if !lifted {
				return true
			}
		}
	}
	return false
}

func sessionBlockedByUserActorExclusion(r ClaimsReading, corrections []ClaimsCorrection, sess SessionFacts) bool {
	actor := normalizeActorRole(sess.Actor)
	if actor == "" || !isKnownActorRole(actor) {
		return false
	}
	user := replayApplicabilityCorrections(gradeEvents(corrections, false))
	all := replayApplicabilityCorrections(allEvents(corrections))
	if user.actorExcludeAll && !user.actorWidened[actor] {
		return true
	}
	if user.actorExcluded[actor] {
		return true
	}
	readingOnlyActors := make(map[ActorRole]bool)
	for role := range all.actorExcluded {
		if !user.actorExcluded[role] {
			readingOnlyActors[role] = true
		}
	}
	readingOnlyAll := all.actorExcludeAll && !user.actorExcludeAll
	for _, g := range claimLiveGroups(r).Groups {
		if g.App.Actor.ExcludeAll && !readingOnlyAll {
			lifted := false
			for _, w := range g.App.Actor.WidenedTo {
				if w == actor {
					lifted = true
					break
				}
			}
			if !lifted {
				return true
			}
		}
		for _, role := range g.App.Actor.Excluded {
			if role == actor && !readingOnlyActors[role] {
				return true
			}
		}
	}
	return false
}

// BuildContractMembers constructs the two-level ClaimsMember tree for a line
// or container resting on tops, shared by exitline, exitaudit.ContractMembers,
// and curate.ReadStateEntryClaimsWithSource so every reader obeys one exact contract:
//   - class/abstract entries with members are read only from their live
//     members (never from their own entry-level fields), up to two levels deep;
//   - each member carries its own corrections from corrections(id);
//   - leaf members carry Entry and Born, and persisted Claims when useClaims
//     is true.
func BuildContractMembers(
	tops []*entry.Entry,
	live func(string) *entry.Entry,
	corrections func(string) []ClaimsCorrection,
	born func(*entry.Entry) string,
	useClaims bool,
) []ClaimsMember {
	if len(tops) == 0 {
		return nil
	}
	if born == nil {
		born = entry.ClaimBirthChannel
	}
	var build func(e *entry.Entry, depth int) ClaimsMember
	build = func(e *entry.Entry, depth int) ClaimsMember {
		var mc []ClaimsCorrection
		if corrections != nil {
			mc = corrections(e.ID)
		}
		m := ClaimsMember{Corrections: mc}
		if !EntryIsMemberContainer(e) {
			m.Entry = e
			m.Born = born(e)
			if useClaims {
				m.Claims = e.Claims
			}
			return m
		}
		if depth < claimsMemberDepth && live != nil {
			seen := map[string]bool{strings.TrimSpace(e.ID): true}
			for _, sid := range e.Members {
				sid = strings.TrimSpace(sid)
				if sid == "" || seen[sid] {
					continue
				}
				seen[sid] = true
				if se := live(sid); se != nil {
					m.Members = append(m.Members, build(se, depth+1))
				}
			}
		}
		return m
	}
	out := make([]ClaimsMember, 0, len(tops))
	for _, e := range tops {
		if e != nil {
			out = append(out, build(e, 1))
		}
	}
	return out
}

// ClaimsEffectiveValidTime is the single shared per-group time-window
// derivation used by both per-group retirement (curate/thresholds.go) and
// slot settlement (curate/settle_v2.go) when claims_read is enabled.
//
// Across every candidate session where at least one live group counts
// (ignoring time), it derives the governing per-group window (honoring later
// direct sightings without a time stance that reopen the entry) and returns:
//   - vt: the conservative union valid-time interval across those windows
//     (minimum start, maximum end; nil when any counting session is open,
//     unlimited, reopened, or carries an unresolved event end without a date
//     upper bound, so slot settlement never prematurely closes an active fact);
//   - expired: true at non-empty now when every counting session is past its
//     end (date or resolved to-do close);
//   - notYetStarted: true at non-empty now when no counting session is active
//     yet and at least one is waiting for its start date.
func ClaimsEffectiveValidTime(r ClaimsReading, corrections []ClaimsCorrection, now string) (vt *entry.ValidTime, expired, notYetStarted bool) {
	now = strings.TrimSpace(now)
	if len(r.Groups) == 0 {
		return nil, false, false
	}
	live := claimLiveGroups(r)
	if len(live.Groups) == 0 {
		return nil, false, false
	}
	var windows []WireWhen
	for _, p := range claimCandidateSessions(r, corrections) {
		for _, actor := range claimCheckActors() {
			for _, f := range claimSessionsFor(p, actor, now) {
				if !claimsShownIgnoringTime(r, f) {
					continue
				}
				windows = append(windows, claimEffectiveWindowAt(r, f))
			}
		}
	}
	if len(windows) == 0 {
		return nil, false, false
	}

	vt = claimsUnionValidTime(windows)
	if now == "" {
		return vt, false, false
	}

	tp := TimePoint(now)
	anyActive := false
	anyNotStarted := false
	anyPastEnd := false
	for _, ww := range windows {
		if ww.Mode != WireModeLimited {
			anyActive = true
			continue
		}
		endDate := ""
		if ww.End != nil {
			endDate = strings.TrimSpace(ww.End.Date)
		}
		wvt := &entry.ValidTime{F: strings.TrimSpace(ww.Start), T: endDate}
		if Valid(wvt, tp) {
			anyActive = true
			continue
		}
		if wvt.F != "" && !Valid(&entry.ValidTime{F: wvt.F}, tp) {
			anyNotStarted = true
		} else {
			anyPastEnd = true
		}
	}
	if anyActive {
		return vt, false, false
	}
	if anyNotStarted {
		return vt, false, true
	}
	return vt, anyPastEnd, false
}

// ClaimsAllExpired evaluates per-group time expiry at now via the shared
// ClaimsEffectiveValidTime derivation.
func ClaimsAllExpired(r ClaimsReading, corrections []ClaimsCorrection, now string) (expired, notYetStarted bool) {
	if strings.TrimSpace(now) == "" {
		return false, false
	}
	_, expired, notYetStarted = ClaimsEffectiveValidTime(r, corrections, now)
	return expired, notYetStarted
}

func claimEffectiveWindowAt(r ClaimsReading, f SessionFacts) WireWhen {
	counts, _ := claimCounting(r, f)
	w, n := claimTimeChoose(r, sessionPlaceNode(f), counts)
	if w < 0 {
		return WireWhen{Mode: WireModeUnstated}
	}
	now := strings.TrimSpace(f.Now)
	if n >= 0 && (now == "" || Valid(&entry.ValidTime{F: r.Groups[n].Group.LastDay()}, TimePoint(now))) {
		return WireWhen{Mode: WireModeUnstated}
	}
	return wireWhenOf(r.Groups[w].App.Time)
}

func claimsUnionValidTime(ws []WireWhen) *entry.ValidTime {
	noStart := false
	noEnd := false
	minStart := ""
	maxEnd := ""
	for _, w := range ws {
		if w.Mode != WireModeLimited {
			return nil
		}
		start := strings.TrimSpace(w.Start)
		if start == "" {
			noStart = true
		} else if minStart == "" || start < minStart {
			minStart = start
		}
		endDate := ""
		if w.End != nil {
			endDate = strings.TrimSpace(w.End.Date)
		}
		if endDate == "" {
			noEnd = true
		} else if endDate > maxEnd {
			maxEnd = endDate
		}
	}
	if noStart {
		minStart = ""
	}
	if noEnd {
		maxEnd = ""
	}
	if minStart == "" && maxEnd == "" {
		return nil
	}
	return &entry.ValidTime{F: minStart, T: maxEnd}
}
