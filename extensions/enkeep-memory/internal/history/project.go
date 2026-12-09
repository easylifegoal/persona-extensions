package history

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// WP-3.1 answer projection: the raw WP-1.3 daily contract answer (archived
// verbatim in the monthly gzip archive) is parsed leniently into history
// entries and settle records. Every produced evidence row is stamped
// entry.EraHistory (I-8). The projection is pure apart from the caller-supplied
// timestamp and never calls a model or touches state.json; the executor and
// the zero-model replay path share it.

// contractObsWire is the subset of schema.Observation plus the WP-1.3 v2
// envelope fields the history executor projects. Unknown fields are ignored;
// per-observation decoding keeps one malformed item from sinking the batch.
type contractObsWire struct {
	Facet      string `json:"facet"`
	Type       string `json:"type"`
	Text       string `json:"text"`
	Situation  string `json:"situation"`
	Choice     string `json:"choice"`
	Rejected   string `json:"rejected"`
	Why        string `json:"why"`
	Exception  string `json:"exception"`
	Object     string `json:"object"`
	Pitfall    string `json:"pitfall"`
	Fix        string `json:"fix"`
	Person     string `json:"person"`
	Part       string `json:"part"`
	Inferred   bool   `json:"inferred"`
	Reported   bool   `json:"reported"`
	ReportedBy string `json:"reported_by"`
	Domain     string `json:"domain"`
	Sensitive  string `json:"sensitive"`
	Impact     struct {
		Moment string `json:"moment"`
		Action string `json:"action"`
		Object string `json:"object"`
	} `json:"impact"`
	Evidence []struct {
		N       int    `json:"n"`
		Quote   string `json:"quote"`
		Speaker string `json:"speaker,omitempty"`
	} `json:"evidence"`

	// WP-1.3 contract v2 envelope.
	Kind string          `json:"kind"`
	Vt   *contractVTWire `json:"vt"`
	Qual string          `json:"qual"`
	Ctx  string          `json:"ctx"`
	Chg  bool            `json:"chg"`
	Unc  bool            `json:"unc"`
}

type contractVTWire struct {
	F string `json:"f,omitempty"`
	T string `json:"t,omitempty"`
	P string `json:"p,omitempty"`
	B string `json:"b,omitempty"`
}

// SlotSettlement is one slot's pure settlement result for a unit/population.
type SlotSettlement struct {
	Slot     string          `json:"slot"`
	Core     bool            `json:"core"`
	Spec     settle.SlotSpec `json:"spec"`
	Records  []settle.Record `json:"records"`
	Decision settle.Decision `json:"decision"`
}

// UnitProjection is the deterministic result of projecting one archived or
// fresh contract answer.
type UnitProjection struct {
	Item            QueueItem        `json:"item"`
	AsOf            string           `json:"as_of"`
	RawAnswer       string           `json:"-"`
	AnswerBytes     int              `json:"answer_bytes"`
	Observations    int              `json:"observations"`
	NonRealFiltered int              `json:"non_real_filtered"`
	Entries         []*entry.Entry   `json:"entries"`
	SlotResults     []SlotSettlement `json:"slot_results,omitempty"`
}

// unitRef returns the curate-style evidence unit reference for a queue chat id.
func unitRef(chat string) string {
	chat = strings.TrimSpace(chat)
	if strings.HasPrefix(chat, "chats/") || strings.HasPrefix(chat, "recordings/") {
		return chat
	}
	return "chats/" + chat
}

// whoFromSpeaker maps an answer-cited speaker label to the entry attribution
// vocabulary. It is a deterministic label map, not a speaker-resolution
// authority; the production sink may enrich rows through the curator speaker
// layer.
func whoFromSpeaker(speaker string) (who, role string) {
	switch strings.ToLower(strings.TrimSpace(speaker)) {
	case "我", "本人", "自己", "俺", "i", "me", "my", "myself", "the user", "user":
		return entry.WhoSelf, "user"
	case "助手", "助理", "ai", "assistant", "persona":
		return "", "assistant"
	default:
		return "", ""
	}
}

// historyEntryID builds the stable deterministic entry id for one observation.
// The same archived answer replayed after a rule change yields the same ids,
// which keeps purge, idempotent commits and replay alignment deterministic.
func historyEntryID(item QueueItem, obsIndex int, text string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(QueueKey(item.Chat, item.Day, item.Fingerprint)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.Itoa(obsIndex)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(text))
	return "h3-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// mapFacet validates the model's facet token against the seven entry facets;
// an unknown facet falls back to World (the assertion/fact channel).
func mapFacet(f string) entry.Facet {
	fc := entry.Facet(strings.TrimSpace(f))
	for _, known := range entry.Facets {
		if fc == known {
			return fc
		}
	}
	return entry.World
}

func mapDomain(d string) string {
	switch strings.ToLower(strings.TrimSpace(d)) {
	case entry.Work:
		return entry.Work
	case entry.Life:
		return entry.Life
	default:
		return ""
	}
}

// projectObservation builds one history entry (or nil when the observation is
// non-real context). Every evidence row is stamped EraHistory.
func projectObservation(item QueueItem, idx int, o contractObsWire, nowRFC string) *entry.Entry {
	evs := make([]entry.Evidence, 0, len(o.Evidence))
	for _, ce := range o.Evidence {
		who, role := whoFromSpeaker(ce.Speaker)
		ev := entry.Evidence{
			Source:  entry.SrcChat,
			Ref:     unitRef(item.Chat),
			Day:     item.Day,
			N:       ce.N,
			Speaker: strings.TrimSpace(ce.Speaker),
			Who:     who,
			Role:    role,
			Quote:   ce.Quote,
			Era:     entry.EraHistory, // I-8: every history evidence row is stamped
			Chg:     o.Chg,
			Unc:     o.Unc,
		}
		evs = append(evs, ev)
	}
	e := &entry.Entry{
		ID:           historyEntryID(item, idx, o.Text),
		Facet:        mapFacet(o.Facet),
		Grain:        entry.Action,
		Type:         strings.TrimSpace(o.Type),
		Text:         strings.TrimSpace(o.Text),
		Situation:    strings.TrimSpace(o.Situation),
		Choice:       strings.TrimSpace(o.Choice),
		Rejected:     strings.TrimSpace(o.Rejected),
		Why:          strings.TrimSpace(o.Why),
		Exception:    strings.TrimSpace(o.Exception),
		Object:       strings.TrimSpace(o.Object),
		Pitfall:      strings.TrimSpace(o.Pitfall),
		Fix:          strings.TrimSpace(o.Fix),
		Person:       strings.TrimSpace(o.Person),
		Part:         strings.TrimSpace(o.Part),
		Inferred:     o.Inferred,
		ReportedOnly: o.Reported,
		Domain:       mapDomain(o.Domain),
		Sensitive:    strings.TrimSpace(o.Sensitive),
		Impact: entry.Impact{
			Moment: strings.TrimSpace(o.Impact.Moment),
			Action: strings.TrimSpace(o.Impact.Action),
			Object: strings.TrimSpace(o.Impact.Object),
		},
		Evidence:      evs,
		First:         item.Day,
		Last:          item.Day,
		Count:         len(evs),
		Status:        entry.Candidate,
		Origin:        entry.Behavior,
		OriginVersion: schema.DailyPrompt + "@" + schema.Ruleset + "+history-h3",
		Updated:       nowRFC,
	}
	if k := entry.EntryKind(strings.TrimSpace(o.Kind)); k.Valid() {
		e.Kind = k
	}
	if o.Vt != nil && (strings.TrimSpace(o.Vt.F) != "" || strings.TrimSpace(o.Vt.T) != "") {
		e.Vt = &entry.ValidTime{
			F: strings.TrimSpace(o.Vt.F),
			T: strings.TrimSpace(o.Vt.T),
			P: strings.TrimSpace(o.Vt.P),
			B: strings.TrimSpace(o.Vt.B),
		}
	}
	e.Qual = strings.TrimSpace(o.Qual)
	return e
}

// extractContractJSON extracts the outermost balanced JSON object from a model
// answer that may be wrapped in a ```json fence or surrounded by prose. It
// scans from the first '{' and respects JSON strings, escapes and nested
// braces (unlike a naive first-'{'/last-'}' slice, a '}' inside a string does
// not close the object). When no balanced object is found it returns the
// trimmed raw text so the caller's Unmarshal reports the failure.
func extractContractJSON(raw string) string {
	s := strings.TrimSpace(raw)
	// Strip a leading markdown code fence if present (```json ... ``` or ```).
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = strings.TrimSpace(s[nl+1:])
		}
		if strings.HasSuffix(s, "```") {
			s = strings.TrimSpace(s[:len(s)-3])
		}
	}
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return strings.TrimSpace(raw)
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	// No balanced object: fall back to the first-brace-to-last-brace slice.
	end := strings.LastIndexByte(s, '}')
	if end > start {
		return s[start : end+1]
	}
	return strings.TrimSpace(raw)
}

// parseContractObservations decodes the observations array leniently.
func parseContractObservations(raw string) ([]contractObsWire, int, error) {
	var head struct {
		Observations []json.RawMessage `json:"observations"`
	}
	if err := json.Unmarshal([]byte(extractContractJSON(raw)), &head); err != nil {
		return nil, 0, err
	}
	out := make([]contractObsWire, 0, len(head.Observations))
	for _, msg := range head.Observations {
		var o contractObsWire
		if err := json.Unmarshal(msg, &o); err != nil {
			// Skip one malformed observation; the raw answer stays archived.
			continue
		}
		out = append(out, o)
	}
	return out, len(head.Observations), nil
}

// ProjectUnit parses one raw contract answer and builds the history entries.
// Non-real ctx observations (hypothetical/quote/test/joke/fiction) are counted
// and excluded from entries exactly as the daily pipeline filters them; the
// raw answer remains in the archive for audit.
func ProjectUnit(item QueueItem, rawAnswer, nowRFC string) (*UnitProjection, error) {
	obs, total, err := parseContractObservations(rawAnswer)
	if err != nil {
		return nil, err
	}
	p := &UnitProjection{
		Item:         item,
		AsOf:         asOfDay(nowRFC),
		RawAnswer:    rawAnswer,
		AnswerBytes:  len(rawAnswer),
		Observations: total,
		Entries:      []*entry.Entry{},
	}
	for i, o := range obs {
		if settle.IsNonRealContext(o.Ctx) {
			p.NonRealFiltered++
			continue
		}
		if strings.TrimSpace(o.Text) == "" && len(o.Evidence) == 0 {
			continue
		}
		p.Entries = append(p.Entries, projectObservation(item, i, o, nowRFC))
	}
	return p, nil
}

// slotFlagPrefix is the explicit deterministic slot marker an entry may carry
// in Flags ("slot:self|career.level" or "slot:career.level"); it mirrors the
// curate bridge's slotFlagPrefix.
const slotFlagPrefix = "slot:"

// historySlotNamespace maps an Entry.Subject value to the settle namespace
// prefix, mirroring curate.slotNamespace without importing curate.
func historySlotNamespace(subject string) string {
	s := strings.ToLower(strings.TrimSpace(subject))
	switch s {
	case "", "self", "me", "myself", "i", "我", "本人", "自己", "用户":
		return "self"
	default:
		return settle.CanonicalSlotKey(s)
	}
}

// finalizeHistorySlotKey canonicalizes a slot key, qualifies a bare core name
// with the self namespace and resolves the static slot spec through the shared
// settle table (namespace-aware, so "person:<id>|career.level" stays generic).
func finalizeHistorySlotKey(key string) (string, settle.SlotSpec, bool) {
	canon := settle.CanonicalSlotKey(key)
	if !strings.Contains(canon, "|") {
		if _, ok := settle.CoreSlot(canon); ok {
			canon = "self|" + canon
		}
	}
	spec := settle.SpecForSlot(canon, settle.SlotSpec{})
	return canon, spec, true
}

// resolveHistorySlot is the history-package-local deterministic slot inference
// for entries participating in settlement. It mirrors the priority order of
// the curate bridge (curate.ResolveEntrySlot / coreSlotHint) without importing
// curate (the history package stays dependency-free of curate by architecture):
// explicit "slot:" flag first, structured Subject+Predicate second, and the
// guarded high-precision text-cue fallback for freshly projected observations
// whose slot identity lives in their text. It feeds the shared settle package;
// persistence-side slot identity remains owned by the curate bridge when the
// entries enter the state.
func resolveHistorySlot(e *entry.Entry) (string, settle.SlotSpec, bool) {
	if e == nil {
		return "", settle.SlotSpec{}, false
	}
	for _, f := range e.Flags {
		if strings.HasPrefix(f, slotFlagPrefix) {
			if key := strings.TrimSpace(strings.TrimPrefix(f, slotFlagPrefix)); key != "" {
				return finalizeHistorySlotKey(key)
			}
		}
	}
	if p := strings.TrimSpace(e.Predicate); p != "" {
		key := p
		if !strings.Contains(p, "|") {
			key = historySlotNamespace(e.Subject) + "|" + p
		}
		return finalizeHistorySlotKey(key)
	}
	// Weak text-cue fallback for contract observations.
	if e.Facet != entry.Persona && e.Facet != entry.World {
		return "", settle.SlotSpec{}, false
	}
	if e.Kind == entry.KindRule || e.Kind == entry.KindTrait {
		return "", settle.SlotSpec{}, false
	}
	if e.Inferred || e.Part == entry.PartInferred {
		return "", settle.SlotSpec{}, false
	}
	if e.Facet == entry.Persona && strings.Contains(strings.ToLower(strings.TrimSpace(e.Type)), "value") {
		return "", settle.SlotSpec{}, false
	}
	signal := " " + strings.ToLower(e.Type) + " " + strings.ToLower(e.Text) + " "
	for _, group := range coreSlotPriorityCues {
		cues := coreSlotCueMatchers[group.Slot]
		for _, c := range cues {
			if c.matches(signal) {
				return finalizeHistorySlotKey("self|" + group.Slot)
			}
		}
	}
	return "", settle.SlotSpec{}, false
}

// asOfDay extracts the YYYY-MM-DD settlement day from an RFC3339 timestamp or
// accepts a bare YYYY-MM-DD string.
func asOfDay(nowRFC string) string {
	s := strings.TrimSpace(nowRFC)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return s
}

// HistoryEntryToRecord projects one persisted/produced entry into a settle
// Record, copying the evidence and valid-time block so settlement never aliases
// the entry. It is the history-package counterpart of curate.EntryToSettleRecord.
//
// Intentional legacy valid-time reading: history-lane entries carry no
// post-hoc applicability corrections; claims wiring for history projection is
// tracked separately (listed in exit-audit not_seen).
func HistoryEntryToRecord(e *entry.Entry, slot string, spec settle.SlotSpec) settle.Record {
	rec := settle.Record{
		ID:    e.ID,
		Slot:  slot,
		Value: settle.NormalizeValue(e.Target, nil),
		Kind:  e.Kind,
		Qual:  e.Qual,
		Evs:   append([]entry.Evidence(nil), e.Evidence...),
	}
	if strings.TrimSpace(rec.Value) == "" {
		rec.Value = settle.NormalizeValue(e.Text, nil)
	}
	if e.Vt != nil {
		vt := *e.Vt
		rec.Vt = &vt
	}
	return rec
}

// SettleUnitProjection runs the shared pure settler per affected slot over the
// projection's new records plus an optional existing population (live and
// previously committed entries for the same slots). corrections is the shared
// corrections.jsonl log scoped by the settler itself. asOf is the deterministic
// settlement day (YYYY-MM-DD). The I-8 history rules inside settle enforce the
// era isolation for the stamped records.
func SettleUnitProjection(p *UnitProjection, population []*entry.Entry, corrections []settle.CorrectionEvent, asOf string, aliases map[string]string) {
	if p == nil {
		return
	}
	type slotBucket struct {
		slot string
		spec settle.SlotSpec
		recs []settle.Record
	}
	buckets := map[string]*slotBucket{}
	var order []string
	addEntry := func(e *entry.Entry) {
		slot, spec, ok := resolveHistorySlot(e)
		if !ok {
			return
		}
		b, exists := buckets[slot]
		if !exists {
			b = &slotBucket{slot: slot, spec: spec}
			buckets[slot] = b
			order = append(order, slot)
		}
		b.recs = append(b.recs, HistoryEntryToRecord(e, slot, spec))
	}
	for _, e := range population {
		addEntry(e)
	}
	for _, e := range p.Entries {
		addEntry(e)
	}
	p.SlotResults = make([]SlotSettlement, 0, len(order))
	for _, slot := range order {
		b := buckets[slot]
		d := settle.Settle(settle.Input{
			Slot:          slot,
			Spec:          b.spec,
			Records:       b.recs,
			Corrections:   corrections,
			AsOf:          asOf,
			EntityAliases: aliases,
		})
		p.SlotResults = append(p.SlotResults, SlotSettlement{
			Slot:     slot,
			Core:     b.spec.IsCore(),
			Spec:     b.spec,
			Records:  b.recs,
			Decision: d,
		})
	}
}
