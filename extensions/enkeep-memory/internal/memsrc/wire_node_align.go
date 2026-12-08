package memsrc

import (
	"encoding/hex"
	"hash/fnv"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/export"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// Wire node-ID alignment omission and degradation reason codes recorded on
// WireApplicabilityAudit. Never collide with settle's FoldNoSend*,
// FoldViolation*, or existing WireNoSend* / WireDegrade* keys.
const (
	// WireNoSendUnalignedUserExclusion marks an entry omitted whole because a
	// user-grade excluded place could not be deterministically aligned to Hub
	// coordinates; dropping it would violate what the user explicitly excluded.
	WireNoSendUnalignedUserExclusion = "unaligned_user_exclusion"
	// WireNoSendUnalignedUserReincluded marks an entry omitted whole because a
	// user-grade reincluded place could not be aligned; dropping it would let a
	// parent exclusion silently block a place the user explicitly reopened.
	WireNoSendUnalignedUserReincluded = "unaligned_user_reincluded"
	// WireNoSendAlignCollisionUser marks an entry omitted whole because
	// many-to-one alignment mapped a user-grade excluded node and a user-grade
	// reincluded node onto the same Hub coordinate.
	WireNoSendAlignCollisionUser = "align_collision_user"

	WireDegradeUnalignedTask                     = "unaligned_task"
	WireDegradeUnalignedProject                  = "unaligned_project"
	WireDegradeUnalignedSpace                    = "unaligned_space"
	WireDegradeUnalignedReadingExclusionDropped  = "unaligned_reading_exclusion_dropped"
	WireDegradeUnalignedReadingReincludedDropped = "unaligned_reading_reincluded_dropped"
	WireDegradeAlignCollisionReadingDropped      = "align_collision_reading_dropped"
	WireDegradeReadingExclusionBoundsDropped     = "reading_exclusion_bounds_dropped"
	WireDegradeReadingReincludedBoundsDropped    = "reading_reincluded_bounds_dropped"
	WireDegradeReadingExclusionNotExpressible    = "reading_exclusion_not_expressible"
)

// WireSessionPlace holds the resolved Hub coordinates for one agent session
// keyed by "<machine>/<session>". Populated asynchronously from local cache;
// memory.entries reads only immutable snapshots with zero RPCs.
type WireSessionPlace struct {
	Found   bool   `json:"found"`
	Space   string `json:"space,omitempty"`
	Project string `json:"project,omitempty"`
	TodoID  string `json:"todo_id,omitempty"`
}

// WireConversationPlace holds the resolved Hub space and project slug for one
// assistant conversation keyed by its bare conversation ID (without "chats/persona-").
type WireConversationPlace struct {
	Space   string `json:"space,omitempty"`
	Project string `json:"project,omitempty"`
}

// WirePlaceIndex is an immutable snapshot of deterministic coordinate mappings
// consumed by AlignWireWhereForHub on the memory.entries read path.
type WirePlaceIndex struct {
	Version       string                           // deterministic fingerprint for pool cache keys
	Sessions      map[string]WireSessionPlace      // normalized "<machine>/<session>" -> resolved coords
	Conversations map[string]WireConversationPlace // normalized "<convID>" -> resolved coords
	// projectKeys maps normalized exact project keys (ID, KBSlug(ID), Name,
	// KBSlug(Name), Aliases, Dirs full paths and directory basenames) to a
	// unique KB project slug. An empty string value poisons an ambiguous key
	// shared by two or more KB projects. Substring matching is never used.
	projectKeys map[string]string
}

// BuildWirePlaceIndex builds an immutable WirePlaceIndex from known KB
// projects, optional per-project local directory paths, resolved agent session
// places, and resolved assistant conversation places.
func BuildWirePlaceIndex(projects []entry.KBProject, projectDirs map[string][]string, sessions map[string]WireSessionPlace, conversations map[string]WireConversationPlace) *WirePlaceIndex {
	idx := &WirePlaceIndex{
		projectKeys: make(map[string]string, len(projects)*4),
	}
	addProjectKey := func(rawKey, slug string) {
		k := normalizeWirePlaceID(rawKey)
		if k == "" || slug == "" {
			return
		}
		if prev, exists := idx.projectKeys[k]; exists {
			if prev != slug {
				idx.projectKeys[k] = "" // poison ambiguous key
			}
			return
		}
		idx.projectKeys[k] = slug
	}
	for _, pr := range projects {
		slug := pr.ID
		if strings.TrimSpace(slug) == "" {
			slug = export.KBSlug(pr.Name)
		}
		if strings.TrimSpace(slug) == "" {
			continue
		}
		candidates := []string{
			pr.ID,
			slug,
			export.KBSlug(pr.ID),
			pr.Name,
			export.KBSlug(pr.Name),
		}
		for _, alias := range pr.Aliases {
			candidates = append(candidates, alias, export.KBSlug(alias))
		}
		for _, c := range candidates {
			addProjectKey(c, slug)
		}
		var dirs []string
		if len(pr.Dirs) > 0 {
			dirs = append(dirs, pr.Dirs...)
		}
		if len(projectDirs) > 0 {
			dirs = append(dirs, projectDirs[pr.ID]...)
			if normID := normalizeWirePlaceID(pr.ID); normID != "" && normID != pr.ID {
				dirs = append(dirs, projectDirs[normID]...)
			}
		}
		for _, d := range dirs {
			dirPath := parseWireKBDirPath(d)
			if dirPath == "" {
				continue
			}
			addProjectKey(dirPath, slug)
			if base := path.Base(dirPath); base != "" && base != "." && base != "/" {
				addProjectKey(base, slug)
			}
		}
	}
	if len(sessions) > 0 {
		idx.Sessions = make(map[string]WireSessionPlace, len(sessions))
		for k, v := range sessions {
			nk := normalizeWireSessionKey(k)
			if nk == "" {
				continue
			}
			idx.Sessions[nk] = WireSessionPlace{
				Found:   v.Found,
				Space:   v.Space,
				Project: v.Project,
				TodoID:  v.TodoID,
			}
		}
	}
	if len(conversations) > 0 {
		idx.Conversations = make(map[string]WireConversationPlace, len(conversations))
		for k, v := range conversations {
			nk := normalizeWirePlaceID(k)
			if nk == "" {
				continue
			}
			idx.Conversations[nk] = WireConversationPlace{
				Space:   v.Space,
				Project: v.Project,
			}
		}
	}
	idx.Version = computeWirePlaceIndexVersion(idx)
	return idx
}

// parseWireKBDirPath mirrors the hub's kb.Engine.ProjectsForDir directory
// format ("<machine>:<path>" or bare "<path>"), returning the path with
// trailing slashes trimmed and no other rewriting.
func parseWireKBDirPath(raw string) string {
	_, p, ok := strings.Cut(raw, ":")
	if !ok {
		p = raw
	}
	p = strings.TrimRight(p, "/")
	if strings.TrimSpace(p) == "" {
		return ""
	}
	return p
}

func normalizeWireSessionKey(raw string) string {
	machine, session, ok := strings.Cut(strings.TrimSpace(raw), "/")
	if !ok {
		return ""
	}
	m := normalizeWirePlaceID(machine)
	s := normalizeWirePlaceID(session)
	if m == "" || s == "" {
		return ""
	}
	return m + "/" + s
}

func (idx *WirePlaceIndex) lookupSession(machine, session string) (WireSessionPlace, bool) {
	if idx == nil || len(idx.Sessions) == 0 {
		return WireSessionPlace{}, false
	}
	m := normalizeWirePlaceID(machine)
	s := normalizeWirePlaceID(session)
	if m == "" || s == "" {
		return WireSessionPlace{}, false
	}
	sp, ok := idx.Sessions[m+"/"+s]
	return sp, ok
}

func (idx *WirePlaceIndex) lookupConversation(convID string) (WireConversationPlace, bool) {
	if idx == nil || len(idx.Conversations) == 0 {
		return WireConversationPlace{}, false
	}
	k := normalizeWirePlaceID(convID)
	if k == "" {
		return WireConversationPlace{}, false
	}
	cp, ok := idx.Conversations[k]
	return cp, ok
}

// LookupKBProject resolves a project identifier deterministically against the
// exact poisoned KB project index (never using substring matching). Returns
// ("", false) when unknown or ambiguous across two or more projects.
func (idx *WirePlaceIndex) LookupKBProject(raw string) (string, bool) {
	if idx == nil || len(idx.projectKeys) == 0 {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	cands := []string{trimmed}
	if dirPath := parseWireKBDirPath(trimmed); dirPath != "" && dirPath != trimmed {
		cands = append(cands, dirPath)
	}
	stripped := stripWireProjectPrefix(trimmed)
	if stripped != "" && stripped != trimmed {
		cands = append(cands, stripped)
	}
	if sl := export.KBSlug(stripped); sl != "" {
		cands = append(cands, sl)
	}
	for _, c := range cands {
		k := normalizeWirePlaceID(c)
		if k == "" {
			continue
		}
		if slug, exists := idx.projectKeys[k]; exists {
			if slug == "" {
				return "", false // poisoned ambiguous key
			}
			return slug, true
		}
	}
	return "", false
}

func stripWireProjectPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		low := strings.ToLower(s)
		switch {
		case strings.HasPrefix(low, "scope:project:"):
			s = strings.TrimSpace(s[len("scope:project:"):])
		case strings.HasPrefix(low, "project:"):
			s = strings.TrimSpace(s[len("project:"):])
		case strings.HasPrefix(low, "projects/"):
			s = strings.TrimSpace(s[len("projects/"):])
		default:
			return s
		}
	}
}

func computeWirePlaceIndexVersion(idx *WirePlaceIndex) string {
	if idx == nil {
		return ""
	}
	h := fnv.New128a()
	writeSep := func(tag, val string) {
		_, _ = h.Write([]byte(tag))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(val))
		_, _ = h.Write([]byte{0})
	}
	if len(idx.projectKeys) > 0 {
		ks := make([]string, 0, len(idx.projectKeys))
		for k := range idx.projectKeys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			writeSep("p:"+k, idx.projectKeys[k])
		}
	}
	if len(idx.Sessions) > 0 {
		ks := make([]string, 0, len(idx.Sessions))
		for k := range idx.Sessions {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			v := idx.Sessions[k]
			tag := "sess-miss:" + k
			if v.Found {
				tag = "sess-hit:" + k
			}
			writeSep(tag, v.Space+"|"+v.Project+"|"+v.TodoID)
		}
	}
	if len(idx.Conversations) > 0 {
		ks := make([]string, 0, len(idx.Conversations))
		for k := range idx.Conversations {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			v := idx.Conversations[k]
			writeSep("c:"+k, v.Space+"|"+v.Project)
		}
	}
	var sum [16]byte
	h.Sum(sum[:0])
	return "idx:" + hex.EncodeToString(sum[:])
}

func wirePlaceKey(p settle.WirePlace) string {
	return strings.ToLower(strings.TrimSpace(p.Kind)) + "\x00" + normalizeWirePlaceID(p.ID)
}

// wireWhereGradeMeta tracks per-node reading-grade vs user-grade provenance and
// parent exclusion links for where.Excluded and where.Reincluded nodes. Any
// surviving node not listed in readingExcluded / readingReincluded is
// user-grade (matching settle.WireApplicability).
type wireWhereGradeMeta struct {
	readingExcluded   map[string]bool
	readingReincluded map[string]bool
	reincludedParents map[string][]string
}

func newWireWhereGradeMeta(w settle.WireApplicability) wireWhereGradeMeta {
	var m wireWhereGradeMeta
	if len(w.ReadingExcluded) > 0 {
		m.readingExcluded = make(map[string]bool, len(w.ReadingExcluded))
		for _, p := range w.ReadingExcluded {
			m.readingExcluded[wirePlaceKey(p)] = true
		}
	}
	if len(w.ReadingReincluded) > 0 {
		m.readingReincluded = make(map[string]bool, len(w.ReadingReincluded))
		for _, p := range w.ReadingReincluded {
			m.readingReincluded[wirePlaceKey(p)] = true
		}
	}
	if len(w.ReincludedParents) > 0 {
		m.reincludedParents = make(map[string][]string, len(w.ReincludedParents))
		for _, rp := range w.ReincludedParents {
			rk := wirePlaceKey(rp.Node)
			ps := make([]string, 0, len(rp.Excluded))
			for _, ex := range rp.Excluded {
				ek := wirePlaceKey(ex)
				if !slices.Contains(ps, ek) {
					ps = append(ps, ek)
				}
			}
			m.reincludedParents[rk] = ps
		}
	}
	return m
}

func (m wireWhereGradeMeta) clone() wireWhereGradeMeta {
	var out wireWhereGradeMeta
	if len(m.readingExcluded) > 0 {
		out.readingExcluded = make(map[string]bool, len(m.readingExcluded))
		for k, v := range m.readingExcluded {
			out.readingExcluded[k] = v
		}
	}
	if len(m.readingReincluded) > 0 {
		out.readingReincluded = make(map[string]bool, len(m.readingReincluded))
		for k, v := range m.readingReincluded {
			out.readingReincluded[k] = v
		}
	}
	if len(m.reincludedParents) > 0 {
		out.reincludedParents = make(map[string][]string, len(m.reincludedParents))
		for k, v := range m.reincludedParents {
			out.reincludedParents[k] = slices.Clone(v)
		}
	}
	return out
}

func (m wireWhereGradeMeta) isReadingExcluded(key string) bool {
	return len(m.readingExcluded) > 0 && m.readingExcluded[key]
}

func (m wireWhereGradeMeta) isReadingReincluded(key string) bool {
	return len(m.readingReincluded) > 0 && m.readingReincluded[key]
}

type wireNodeFailure struct {
	key       string
	reason    string
	fromAlign bool
}

// wireWhereIssues collects all where-dimension failures from both Hub
// pre-check validation and node-ID alignment so every failure flows through
// the single resolveWireWhereIssue disposal function.
type wireWhereIssues struct {
	droppedUserExclusions    []string
	droppedReadingExclusions []string
	badExcluded              []wireNodeFailure
	badReincluded            []wireNodeFailure
	collisions               []string
	wholeWhereReasons        []string
	wholeWhereFromAlign      bool
}

func (is *wireWhereIssues) empty() bool {
	return len(is.droppedUserExclusions) == 0 &&
		len(is.droppedReadingExclusions) == 0 &&
		len(is.badExcluded) == 0 &&
		len(is.badReincluded) == 0 &&
		len(is.collisions) == 0 &&
		len(is.wholeWhereReasons) == 0
}

func (is *wireWhereIssues) addWholeReason(reason string, fromAlign bool) {
	if reason == "" {
		return
	}
	if !slices.Contains(is.wholeWhereReasons, reason) {
		is.wholeWhereReasons = append(is.wholeWhereReasons, reason)
	}
	if fromAlign {
		is.wholeWhereFromAlign = true
	}
}

func (is *wireWhereIssues) addBadExcluded(key, reason string, fromAlign bool) {
	for i := range is.badExcluded {
		if is.badExcluded[i].key == key {
			if fromAlign {
				is.badExcluded[i].fromAlign = true
			}
			return
		}
	}
	is.badExcluded = append(is.badExcluded, wireNodeFailure{key: key, reason: reason, fromAlign: fromAlign})
}

func (is *wireWhereIssues) addBadReincluded(key, reason string, fromAlign bool) {
	for i := range is.badReincluded {
		if is.badReincluded[i].key == key {
			if fromAlign {
				is.badReincluded[i].fromAlign = true
			}
			return
		}
	}
	is.badReincluded = append(is.badReincluded, wireNodeFailure{key: key, reason: reason, fromAlign: fromAlign})
}

func (is *wireWhereIssues) addCollision(key string) {
	if key != "" && !slices.Contains(is.collisions, key) {
		is.collisions = append(is.collisions, key)
	}
}

func isOfflineTruncatedConvID(convID string) bool {
	if len(convID) != 8 {
		return false
	}
	for i := 0; i < len(convID); i++ {
		c := convID[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func resolveProjectFromEvidence(rawProjectID string, backing []*entry.Entry, idx *WirePlaceIndex) (slug string, found bool, conflict bool) {
	if idx == nil || len(backing) == 0 {
		return "", false, false
	}
	wantKey := normalizeWirePlaceID(stripWireProjectPrefix(rawProjectID))
	if wantKey == "" {
		return "", false, false
	}
	var resolved string
	for _, e := range backing {
		if e == nil {
			continue
		}
		for _, ev := range e.Evidence {
			wsKey := normalizeWirePlaceID(stripWireProjectPrefix(ev.Workspace))
			if wsKey != wantKey {
				continue
			}
			ref := strings.TrimSpace(ev.Ref)
			var proj string
			switch {
			case strings.HasPrefix(ref, "agents/"):
				rest := strings.TrimPrefix(ref, "agents/")
				if m, s, ok := strings.Cut(rest, "/"); ok {
					if sp, ok := idx.lookupSession(m, s); ok && sp.Project != "" {
						proj = sp.Project
					}
				}
			case strings.HasPrefix(ref, "chats/persona-"):
				cid := strings.TrimPrefix(ref, "chats/persona-")
				if cp, ok := idx.lookupConversation(cid); ok && cp.Project != "" {
					proj = cp.Project
				}
			}
			if proj == "" {
				continue
			}
			if resolved == "" {
				resolved = proj
			} else if normalizeWirePlaceID(resolved) != normalizeWirePlaceID(proj) {
				return "", false, true
			}
		}
	}
	if resolved != "" {
		return resolved, true, false
	}
	return "", false, false
}

// alignWirePlaceNode deterministically converts one extension-internal
// WirePlace to Hub coordinates using idx and backing evidence. Never guesses on
// ambiguity or conflict, and never trims, lowercases, or collapses whitespace
// on emitted place IDs (the hub's placeCoord owns normalization).
func alignWirePlaceNode(node settle.WirePlace, backing []*entry.Entry, idx *WirePlaceIndex) (aligned settle.WirePlace, coarsened bool, ok bool, unalignedReason string) {
	switch node.Kind {
	case settle.WirePlaceSystem:
		if !validWirePlaceID(node.ID) {
			return settle.WirePlace{}, false, false, WireDegradeUnalignedSpace
		}
		return node, false, true, ""

	case settle.WirePlaceSpace:
		if !validWirePlaceID(node.ID) {
			return settle.WirePlace{}, false, false, WireDegradeUnalignedSpace
		}
		return node, false, true, ""

	case settle.WirePlaceTask:
		raw := node.ID
		if raw == "" || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw || hasWireControlChar(raw) {
			return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
		}
		switch {
		case strings.HasPrefix(raw, "chats/persona-"):
			convID := strings.TrimPrefix(raw, "chats/persona-")
			if convID == "" {
				return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
			}
			if idx != nil && len(idx.Conversations) > 0 && isOfflineTruncatedConvID(convID) {
				if _, found := idx.lookupConversation(convID); !found {
					return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
				}
			}
			out := node
			out.ID = convID
			return out, false, true, ""

		case strings.HasPrefix(raw, "todos/"):
			todoID := strings.TrimPrefix(raw, "todos/")
			if todoID == "" {
				return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
			}
			out := node
			out.ID = todoID
			return out, false, true, ""

		case strings.HasPrefix(raw, "agents/"):
			rest := strings.TrimPrefix(raw, "agents/")
			machine, session, hasSlash := strings.Cut(rest, "/")
			if !hasSlash || strings.TrimSpace(machine) == "" || session == "" {
				return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
			}
			sp, found := idx.lookupSession(machine, session)
			if !found || !sp.Found {
				return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
			}
			out := node
			if sp.TodoID != "" {
				out.ID = sp.TodoID
				return out, true, true, "" // single session aligned to parent todo -> coarsened
			}
			out.ID = session
			return out, false, true, ""

		default:
			// External chats (chats/<non-persona>) and non-session units (asks/,
			// ledger/, about/me, memory/, docs/, etc.) are not Hub task IDs.
			return settle.WirePlace{}, false, false, WireDegradeUnalignedTask
		}

	case settle.WirePlaceProject:
		if !validWirePlaceID(node.ID) {
			return settle.WirePlace{}, false, false, WireDegradeUnalignedProject
		}
		origNorm := normalizeWirePlaceID(node.ID)
		if slug, found, conflict := resolveProjectFromEvidence(node.ID, backing, idx); conflict {
			return settle.WirePlace{}, false, false, WireDegradeUnalignedProject
		} else if found {
			out := node
			out.ID = slug
			return out, origNorm != normalizeWirePlaceID(slug), true, ""
		}
		if slug, found := idx.LookupKBProject(node.ID); found {
			out := node
			out.ID = slug
			return out, origNorm != normalizeWirePlaceID(slug), true, ""
		}
		return settle.WirePlace{}, false, false, WireDegradeUnalignedProject

	default:
		return settle.WirePlace{}, false, false, WireDegradeWhereOtherBounds
	}
}

// alignWireWhereForHub aligns where coordinates against idx using deterministic
// mappings, performs same-set deduplication (inheriting user-grade when user
// and reading nodes merge), and reports every unaligned node and cross-set
// collision in issues so resolveWireWhereIssue remains the single disposal
// function for both Hub pre-check and node-ID alignment.
func alignWireWhereForHub(where *settle.WireWhere, meta wireWhereGradeMeta, backing []*entry.Entry, idx *WirePlaceIndex) (*settle.WireWhere, wireWhereGradeMeta, wireWhereIssues, bool) {
	var issues wireWhereIssues
	if where == nil {
		return nil, meta, issues, false
	}
	out := &settle.WireWhere{Mode: where.Mode}
	outMeta := wireWhereGradeMeta{}
	coarsened := false

	// 1. Align and deduplicate positive Places.
	if len(where.Places) > 0 {
		seenPlaces := make(map[string]bool, len(where.Places))
		out.Places = make([]settle.WirePlace, 0, len(where.Places))
		for _, p := range where.Places {
			aligned, coarse, ok, reason := alignWirePlaceNode(p, backing, idx)
			if !ok {
				if where.Mode == settle.WireModeUnstated {
					// Unstated provenance places are for display tails only and never
					// filter; retain unaligned provenance nodes as-is without degrading.
					pk := wirePlaceKey(p)
					if seenPlaces[pk] {
						coarsened = true
						continue
					}
					seenPlaces[pk] = true
					out.Places = append(out.Places, p)
					continue
				}
				invalidSyntax := false
				if !validWirePlaceKind(p.Kind) || utf8.RuneCountInString(p.Name) > wirePlaceNameMax {
					issues.addWholeReason(WireDegradeWhereOtherBounds, false)
					invalidSyntax = true
				}
				if !validWirePlaceID(p.ID) {
					issues.addWholeReason(invalidWirePlaceIDReason(p.Kind), false)
					invalidSyntax = true
				}
				if !invalidSyntax {
					issues.addWholeReason(reason, true)
				}
				continue
			}
			if coarse {
				coarsened = true
			}
			ak := wirePlaceKey(aligned)
			if seenPlaces[ak] {
				coarsened = true
				continue
			}
			seenPlaces[ak] = true
			out.Places = append(out.Places, aligned)
		}
		if len(out.Places) == 0 {
			out.Places = nil
		}
	}

	// 2. Align and deduplicate Excluded, recording original -> aligned key map
	// so ReincludedParents follow aligned parent coordinates.
	origToAlignedExcl := make(map[string]string, len(where.Excluded))
	seenExcl := make(map[string]bool, len(where.Excluded))
	unalignedExclKeys := make(map[string]bool)
	if len(where.Excluded) > 0 {
		out.Excluded = make([]settle.WirePlace, 0, len(where.Excluded))
		for _, x := range where.Excluded {
			origKey := wirePlaceKey(x)
			isReading := meta.isReadingExcluded(origKey)
			aligned, coarse, ok, _ := alignWirePlaceNode(x, backing, idx)
			if !ok {
				origToAlignedExcl[origKey] = origKey
				unalignedExclKeys[origKey] = true
				if !seenExcl[origKey] {
					seenExcl[origKey] = true
					out.Excluded = append(out.Excluded, x)
					if isReading {
						if outMeta.readingExcluded == nil {
							outMeta.readingExcluded = make(map[string]bool)
						}
						outMeta.readingExcluded[origKey] = true
					}
				} else if !isReading && outMeta.readingExcluded != nil {
					delete(outMeta.readingExcluded, origKey)
				}
				if !validWirePlaceKind(x.Kind) || utf8.RuneCountInString(x.Name) > wirePlaceNameMax || !validWirePlaceID(x.ID) {
					issues.addBadExcluded(origKey, WireNoSendExcludedWhereBounds, false)
				} else {
					issues.addBadExcluded(origKey, WireNoSendUnalignedUserExclusion, true)
				}
				continue
			}
			if coarse {
				coarsened = true
			}
			ak := wirePlaceKey(aligned)
			origToAlignedExcl[origKey] = ak
			if !seenExcl[ak] {
				seenExcl[ak] = true
				out.Excluded = append(out.Excluded, aligned)
				if isReading {
					if outMeta.readingExcluded == nil {
						outMeta.readingExcluded = make(map[string]bool)
					}
					outMeta.readingExcluded[ak] = true
				}
			} else {
				// Many-to-one merge inside Excluded: coarsened, and user-grade wins.
				coarsened = true
				if !isReading && outMeta.readingExcluded != nil {
					delete(outMeta.readingExcluded, ak)
				}
			}
		}
	}

	// 3. Align and deduplicate Reincluded, updating ReincludedParents and
	// detecting cross-set collisions against aligned Excluded nodes.
	if len(where.Reincluded) > 0 {
		seenReinc := make(map[string]bool, len(where.Reincluded))
		out.Reincluded = make([]settle.WirePlace, 0, len(where.Reincluded))
		mergeParents := func(targetKey, origKey string) {
			rawParents := meta.reincludedParents[origKey]
			if len(rawParents) == 0 {
				return
			}
			if outMeta.reincludedParents == nil {
				outMeta.reincludedParents = make(map[string][]string)
			}
			dst := outMeta.reincludedParents[targetKey]
			for _, pk := range rawParents {
				mapped := pk
				if ak, ok := origToAlignedExcl[pk]; ok {
					mapped = ak
				}
				if !slices.Contains(dst, mapped) {
					dst = append(dst, mapped)
				}
			}
			outMeta.reincludedParents[targetKey] = dst
		}
		for _, r := range where.Reincluded {
			origKey := wirePlaceKey(r)
			isReading := meta.isReadingReincluded(origKey)
			aligned, coarse, ok, _ := alignWirePlaceNode(r, backing, idx)
			if !ok {
				if !seenReinc[origKey] {
					seenReinc[origKey] = true
					out.Reincluded = append(out.Reincluded, r)
					if isReading {
						if outMeta.readingReincluded == nil {
							outMeta.readingReincluded = make(map[string]bool)
						}
						outMeta.readingReincluded[origKey] = true
					}
				} else if !isReading && outMeta.readingReincluded != nil {
					delete(outMeta.readingReincluded, origKey)
				}
				mergeParents(origKey, origKey)
				if !validWirePlaceKind(r.Kind) || utf8.RuneCountInString(r.Name) > wirePlaceNameMax || !validWirePlaceID(r.ID) {
					issues.addBadReincluded(origKey, WireNoSendExcludedWhereBounds, false)
				} else {
					issues.addBadReincluded(origKey, WireNoSendUnalignedUserReincluded, true)
				}
				continue
			}
			if coarse {
				coarsened = true
			}
			ak := wirePlaceKey(aligned)
			if !seenReinc[ak] {
				seenReinc[ak] = true
				out.Reincluded = append(out.Reincluded, aligned)
				if isReading {
					if outMeta.readingReincluded == nil {
						outMeta.readingReincluded = make(map[string]bool)
					}
					outMeta.readingReincluded[ak] = true
				}
			} else {
				// Many-to-one merge inside Reincluded: coarsened, and user-grade wins.
				coarsened = true
				if !isReading && outMeta.readingReincluded != nil {
					delete(outMeta.readingReincluded, ak)
				}
			}
			mergeParents(ak, origKey)
			if seenExcl[ak] && !unalignedExclKeys[ak] {
				issues.addCollision(ak)
			}
		}
	}

	return out, outMeta, issues, coarsened
}
