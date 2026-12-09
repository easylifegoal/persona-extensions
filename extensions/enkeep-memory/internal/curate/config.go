package curate

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/exitline"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/triage"
)

// Config is the extension's settings (persona-extension.json "configuration"; the hub fills in the defaults, and
// Defaults does the same for dry runs and tests). Every default is the one docs/design.md §9 settles on.
type Config struct {
	Mode            string `json:"mode"`             // auto (shadow for shadow_days, then review) | shadow | review
	ShadowDays      int    `json:"shadow_days"`      // 14
	Timezone        string `json:"timezone"`         // empty: the hub's
	Language        string `json:"language"`         // empty: the hub's
	DailyAt         string `json:"daily_at"`         // 03:30, local time: digests the day before; "" disables automatic daily
	WeeklyAt        string `json:"weekly_at"`        // 05:30 on Mondays: the ISO week before; "" disables automatic weekly
	PauseBackground bool   `json:"pause_background"` // true: pause all automatic background curation (online reads/UI/tools remain available)

	DailyTier  string `json:"daily_tier"`  // small (Haiku class)
	WeeklyTier string `json:"weekly_tier"` // medium (Sonnet class)

	ActivityDays        int      `json:"activity_days"`    // 3
	Tiers               bool     `json:"tiers"`            // true: each unit gets a tier that bounds what it may give
	EngagedDays         int      `json:"engaged_days"`     // 30: a group the owner wrote in within these days is the owner's
	NoiseMembers        int      `json:"noise_members"`    // 200: a quiet group this big that does not name the owner is noise
	MentionWindow       int      `json:"mention_window"`   // 15
	AdmitAllBelowTokens int      `json:"admit_all_below"`  // 20000 (estimated tokens); was admit_all_below_tokens
	AIMinRelevance      int      `json:"ai_min_relevance"` // 60
	PinChats            []string `json:"pin_chats"`
	BlockChats          []string `json:"block_chats"`
	BlockSenders        []string `json:"block_senders"`
	BulkDomains         []string `json:"bulk_domains"`
	PrivateKeywords     []string `json:"privacy_keywords"` // was private_keywords
	OwnerAliases        []string `json:"owner_aliases"`

	Graph            bool     `json:"graph"` // true: entity-relation graph from every source
	CustomTypes      []string `json:"custom_types"`
	CustomPredicates []string `json:"custom_predicates"`

	AutoApplyKinds        []string `json:"auto_apply_kinds"`         // default ["person_card"] (v0.5 Tier 1 safe writeback)
	AutoApplyMinPrecision float64  `json:"auto_apply_min_precision"` // 0.95
	ProposalExpiryDays    int      `json:"proposal_expiry_days"`     // 14
	// v0.5 Focus Roster & dual-channel people portrait defaults (Option A).
	FocusPeopleLimit          int  `json:"focus_people_limit"`           // default 25 (range 5..100)
	PeoplePortraitDualChannel bool `json:"people_portrait_dual_channel"` // default true
	// v0.6 standing auto-promotion shadow switch (I-3) and Option B-S6 four-facet switch.
	StandingAutoPromote           string `json:"standing_auto_promote,omitempty"`             // "shadow" (default) | "active"
	OverviewStanding              string `json:"overview_standing,omitempty"`                 // "shadow" (default) | "single" | "direct" (v0.7)
	AllowS6CorroboratedFourFacets *bool  `json:"allow_s6_corroborated_four_facets,omitempty"` // default true (B-S6 3-condition gated)
	// StandingProfile is the WP-1.5 standing nucleus profile (persona-extension.json
	// "standing_profile"): "" / "legacy" keeps the v05/v06 band allocator byte-identical;
	// "core15" selects the deterministic <=15-rule core with standing_bytes=8192 and welded
	// subjects. memory_source.go resolves it with ENKEEP_STANDING_PROFILE env precedence and
	// memsrc.NormalizeStandingProfile canonicalizes unknown values to legacy.
	StandingProfile string `json:"standing_profile,omitempty"`
	// SettleV2 is the WP-1.4 new-settler switch (persona-extension.json
	// "settle_v2"): "" / "off" keeps the legacy frequency promotion and every
	// existing behavior byte-identical; "shadow" runs the pure settle package
	// read-only alongside the old pipeline and writes a sanitized diff report;
	// "on" lets state/event/plan core-slot entries be adjudicated by settle.Settle
	// with COW-persisted closures. SettleV2Mode resolves the ENKEEP_SETTLE_V2
	// environment override first (offline/shadow evaluation); unknown values
	// normalize to off.
	SettleV2 string `json:"settle_v2,omitempty"`
	// ApplicabilityMerge controls the evidence-based applicability merge,
	// non-mutating periodic passes, valid-time-only retirement, condition-
	// preserving ledger compacts, and portrait guardrail origin retention
	// ("off" | "shadow" | "on", default "off"). ENKEEP_APPLICABILITY_MERGE
	// overrides this setting when non-empty; unknown values normalize to off.
	ApplicabilityMerge string `json:"applicability_merge,omitempty"`
	// ApplicabilityMergeCoercedFromConfig records in-memory that app-level
	// config parsing folded a configured "on" value to "shadow" so curate can
	// report config-source coercion warnings distinctly from env overrides.
	ApplicabilityMergeCoercedFromConfig bool `json:"-"`
	// ClaimsRead controls per-group applicability reading across exits,
	// retirement, and overview promotion ("off" | "shadow" | "on", default
	// "off"). ENKEEP_CLAIMS_READ overrides this setting when non-empty;
	// unknown values normalize to off.
	ClaimsRead string `json:"claims_read,omitempty"`

	BackfillDays int    `json:"backfill_days"` // the first-run replay's reach in days (4.1); 0: none
	RerunRange   string `json:"rerun_range"`   // "YYYY-MM-DD..YYYY-MM-DD": days to digest again with the current daily prompt, once each
	StaleDays    int    `json:"stale_days"`    // 30
	// SelfcardAtlas is the WP-2 Wave-2 consumption-layer switch
	// (persona-extension.json "selfcard_atlas"), a plain boolean defaulting
	// to false. When false (the locked default) the memory.entries surface, the
	// exit compilation and every existing behavior stay byte-identical. When
	// true the first block is the frozen W2 surface: self card projected from
	// settle core-slot currents (WP-2.1), the value-free memory atlas (WP-2.2,
	// I-7), the <=15-rule core nucleus, and the once-per-day freeze with
	// C0/C1 correction break (WP-2.3); the exit-gate CLI audits the same
	// surface (WP-2.4). SelfcardAtlasOn resolves the ENKEEP_SELFCARD_ATLAS
	// environment override first (offline/gate evaluation).
	SelfcardAtlas bool `json:"selfcard_atlas"`
	// WireApplicability controls whether memory.entries attaches optional folded
	// applicability blocks (where/who/when) via settle.FoldForWire (default false).
	// When false, wire output stays byte-for-byte identical to the legacy path.
	// WireApplicabilityOn resolves ENKEEP_WIRE_APPLICABILITY first.
	WireApplicability bool `json:"wire_applicability"`
	// ResidentBytes is the room the standing set is chosen for (0.2.0-beta.52): the hub's standing room for the
	// extension, 1400 while the hub gives 1536 after its ledger; raise it when the hub gives more.
	ResidentBytes int `json:"resident_bytes"` // 1400
	// FastMinutes is how often the correction fast path looks at today's assistant conversations (RunFast); 0: off.
	FastMinutes int `json:"fast_minutes"` // 10

	// The model route (0.2.0-beta.30, docs/model-routes.md): "chain" tries ModelPrimary in order, then ModelLong for
	// a call estimated above ModelLongAbove tokens (input and room for the answer), else ModelShort, then ModelFallback
	// in order; "purpose" is the behaviour before: every call on the model of the extension's purpose in the hub's
	// model settings.
	ModelRoute     string   `json:"model_route"`      // chain
	ModelPrimary   []string `json:"model_primary"`    // none: set it to the connection's fast model
	ModelLong      string   `json:"model_long"`       // claude-sonnet-5-5
	ModelShort     string   `json:"model_short"`      // claude-haiku-5-5
	ModelFallback  []string `json:"model_fallback"`   // none: tried after model_long/model_short in order
	ModelLongAbove int      `json:"model_long_above"` // 16000
	ModelTimeout   int      `json:"model_timeout"`    // 180 seconds each candidate may take

	// HistoryLane is the H0 configuration block for the opt-in KB history backfill lane
	// (default disabled; see history_config.go and docs/extensions/enkeep-memory.md).
	HistoryLane HistoryLaneConfig `json:"history_lane"`
}

// Route is the model route the settings ask for; nil: every call on the purpose's model.
func (c Config) Route() *model.Route {
	if c.ModelRoute == "purpose" {
		return nil
	}
	rt := &model.Route{
		Primary:   slices.Clone(c.ModelPrimary),
		Long:      c.ModelLong,
		Short:     c.ModelShort,
		Fallback:  slices.Clone(c.ModelFallback),
		LongAbove: c.ModelLongAbove,
		Timeout:   c.ModelTimeout,
	}
	if !rt.Enabled() {
		return nil
	}
	return rt
}

// FocusLimit returns the clamped Focus Roster limit (default 25, range 5..100).
func (c Config) FocusLimit() int {
	return people.NormalizeFocusLimit(c.FocusPeopleLimit)
}

// SelfcardAtlasEnv overrides the selfcard_atlas boolean setting for offline
// evaluation and gate runs, following the extension's env-override convention.
// Truthy tokens: 1, true, on, yes; falsy: 0, false, off, no. Any other value
// is ignored and the saved setting is used.
const SelfcardAtlasEnv = "ENKEEP_SELFCARD_ATLAS"

// SelfcardAtlasOn resolves the effective WP-2 switch: the environment override
// wins when it carries a recognized boolean token; otherwise the saved
// persona setting (default false).
func (c Config) SelfcardAtlasOn() bool {
	if env := strings.TrimSpace(os.Getenv(SelfcardAtlasEnv)); env != "" {
		switch strings.ToLower(env) {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		}
	}
	return c.SelfcardAtlas
}

// WireApplicabilityEnv overrides the wire_applicability boolean setting.
// Truthy tokens: 1, true, on, yes; falsy: 0, false, off, no. Any other value
// is ignored and the saved setting is used.
const WireApplicabilityEnv = "ENKEEP_WIRE_APPLICABILITY"

// WireApplicabilityOn resolves the effective wire_applicability switch: the
// environment override wins when it carries a recognized boolean token;
// otherwise the saved configuration value (default false).
func (c Config) WireApplicabilityOn() bool {
	if env := strings.TrimSpace(os.Getenv(WireApplicabilityEnv)); env != "" {
		switch strings.ToLower(env) {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		}
	}
	return c.WireApplicability
}

// StandingAutoPromoteEnv, when set, overrides the standing_auto_promote setting ("shadow" | "active"). Any value other
// than "active" means shadow.
const StandingAutoPromoteEnv = "ENKEEP_STANDING_AUTO_PROMOTE"

// LedgerPolicy returns the resolved v0.6 ledger governance policy (default: shadow auto-promote + B-S6 gated).
// standing_auto_promote resolves as: $ENKEEP_STANDING_AUTO_PROMOTE > the setting > "shadow" (I-3).
func (c Config) LedgerPolicy() ledger.Policy {
	pol := ledger.DefaultPolicy()
	if strings.TrimSpace(c.StandingAutoPromote) != "" {
		pol.StandingAutoPromoteMode = ledger.NormalizeStandingAutoPromoteMode(c.StandingAutoPromote)
	}
	if env := strings.TrimSpace(os.Getenv(StandingAutoPromoteEnv)); env != "" {
		pol.StandingAutoPromoteMode = ledger.NormalizeStandingAutoPromoteMode(env)
	}
	if c.AllowS6CorroboratedFourFacets != nil {
		pol.AllowS6CorroboratedFourFacets = *c.AllowS6CorroboratedFourFacets
	}
	return pol.Normalized()
}

// v0.7 single-source cut-over of the standing set (Opus final §3 dispute 2, §4.1 D5):
//   - "shadow" (default): the standing set is still the 0.6 one (overview patterns stand directly); every completed
//     daily run also compiles the single-source set and writes a line-by-line anonymous diff of the two, so a week of
//     diffs is reviewed before the cut-over.
//   - "single": overview patterns never stand; the ledger and the portrait (which the overview's patterns were handed
//     to by migrate-v07 -apply) are the only standing sources. The daily diff keeps being written.
//   - "direct": the 0.6 standing set without the daily diff.
const (
	OverviewStandingShadow = "shadow"
	OverviewStandingSingle = "single"
	OverviewStandingDirect = "direct"
	// OverviewStandingEnv, when set, overrides the overview_standing setting.
	OverviewStandingEnv = "ENKEEP_OVERVIEW_STANDING"
)

// NormalizeOverviewStanding maps s to a known mode, "shadow" when unknown or empty.
func NormalizeOverviewStanding(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case OverviewStandingSingle, "single_source", "single-source":
		return OverviewStandingSingle
	case OverviewStandingDirect, "legacy":
		return OverviewStandingDirect
	default:
		return OverviewStandingShadow
	}
}

// OverviewStandingMode resolves overview_standing as $ENKEEP_OVERVIEW_STANDING > the setting > "shadow".
func (c Config) OverviewStandingMode() string {
	if env := strings.TrimSpace(os.Getenv(OverviewStandingEnv)); env != "" {
		return NormalizeOverviewStanding(env)
	}
	return NormalizeOverviewStanding(c.OverviewStanding)
}

// ClaimsRead switch values and environment override (canonical definitions in exitline).
const (
	ClaimsReadOff    = exitline.ClaimsReadOff
	ClaimsReadShadow = exitline.ClaimsReadShadow
	ClaimsReadOn     = exitline.ClaimsReadOn
	ClaimsReadEnv    = exitline.ClaimsReadEnv
)

// NormalizeClaimsRead canonicalizes raw into off | shadow | on, defaulting
// empty or unknown values to off.
func NormalizeClaimsRead(s string) string {
	return exitline.NormalizeClaimsRead(s)
}

// ClaimsReadMode resolves claims_read as $ENKEEP_CLAIMS_READ > setting > "off".
func (c Config) ClaimsReadMode() string {
	if env := strings.TrimSpace(os.Getenv(ClaimsReadEnv)); env != "" {
		return NormalizeClaimsRead(env)
	}
	return NormalizeClaimsRead(c.ClaimsRead)
}

// Defaults are the settings when nothing is set.
func Defaults() Config {
	return Config{
		Mode: "auto", ShadowDays: 14, DailyAt: "03:30", WeeklyAt: "05:30",
		DailyTier: "small", WeeklyTier: "medium",
		ActivityDays: 3, Tiers: true, EngagedDays: 30, NoiseMembers: 200, MentionWindow: 15, AdmitAllBelowTokens: 20000, AIMinRelevance: 60,
		Graph: true, BackfillDays: DefaultBackfillDays, AutoApplyKinds: []string{"person_card"}, AutoApplyMinPrecision: 0.95, ProposalExpiryDays: 14,
		FocusPeopleLimit: people.DefaultFocusLimit, PeoplePortraitDualChannel: true,
		StandingAutoPromote: ledger.StandingAutoPromoteShadow,
		StandingProfile:     "legacy",
		SettleV2:            SettleV2Off,
		ApplicabilityMerge:  ApplicabilityMergeOff,
		ClaimsRead:          ClaimsReadOff,
		SelfcardAtlas:       false,
		WireApplicability:   false,
		StaleDays:           30, ResidentBytes: 1400, FastMinutes: 10,
		ModelRoute: "chain", ModelLong: "claude-sonnet-5-5",
		ModelShort: "claude-haiku-5-5", ModelLongAbove: 16000, ModelTimeout: 180,
		HistoryLane: DefaultHistoryLane(),
	}
}

// ParseConfig reads the settings over the defaults.
func ParseConfig(raw json.RawMessage) (Config, error) {
	c := Defaults()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, err
		}
		// The names before 0.2.0 (the hub's install preview took them for secrets: "token", "private_key"). A hub
		// keeps a configuration as it was saved, so they can still be there: a value set under the old name counts
		// when the new one is at its default, and privacy keywords from both are kept, so none is ever lost.
		var old struct {
			AdmitAllBelowTokens *int     `json:"admit_all_below_tokens"`
			PrivateKeywords     []string `json:"private_keywords"`
		}
		if err := json.Unmarshal(raw, &old); err != nil {
			return c, err
		}
		if old.AdmitAllBelowTokens != nil && c.AdmitAllBelowTokens == Defaults().AdmitAllBelowTokens {
			c.AdmitAllBelowTokens = *old.AdmitAllBelowTokens
		}
		for _, k := range old.PrivateKeywords {
			if !slices.Contains(c.PrivateKeywords, k) {
				c.PrivateKeywords = append(c.PrivateKeywords, k)
			}
		}
	}
	// H0 History Lane block: refuse malformed dates/windows/source ids, then clamp the
	// numeric sub-limits into the process-wide guardrails. The block defaults to disabled.
	if err := c.HistoryLane.Validate(); err != nil {
		return c, err
	}
	c.HistoryLane = c.HistoryLane.Normalize()
	return c, nil
}

func (c Config) triage() triage.Config {
	return triage.Config{ActivityDays: c.ActivityDays, Tiers: c.Tiers, EngagedDays: c.EngagedDays, NoiseMembers: c.NoiseMembers, MentionWindow: c.MentionWindow, AdmitAllBelow: c.AdmitAllBelowTokens,
		AIMinRelevance: c.AIMinRelevance, PinChats: c.PinChats, BlockChats: c.BlockChats, BlockSenders: c.BlockSenders,
		BulkDomains: c.BulkDomains, Private: c.PrivateKeywords}
}

func tier(s string) model.Tier {
	if s == "medium" {
		return model.Medium
	}
	return model.Small
}

// Shadow says whether the curator only proposes (never writes) on day `now`.
func (c Config) Shadow(installed string, now time.Time) bool {
	switch c.Mode {
	case "shadow":
		return true
	case "review":
		return false
	}
	t, err := time.Parse(time.RFC3339, installed)
	if err != nil {
		return true
	}
	return now.Sub(t) < time.Duration(c.ShadowDays)*24*time.Hour
}

// RerunDays are the days of RerunRange in order, at most 31; empty when it is unset or not a valid range.
func (c Config) RerunDays() []string {
	from, to, ok := strings.Cut(c.RerunRange, "..")
	if !ok {
		return nil
	}
	a, err1 := time.Parse("2006-01-02", from)
	b, err2 := time.Parse("2006-01-02", to)
	if err1 != nil || err2 != nil || b.Before(a) {
		return nil
	}
	var days []string
	for d := a; !d.After(b) && len(days) < 31; d = d.AddDate(0, 0, 1) {
		days = append(days, d.Format("2006-01-02"))
	}
	return days
}

// ParseScheduleTime parses an "HH:MM" local wall-clock schedule on now's calendar day in loc.
// An empty or whitespace string explicitly disables that automatic schedule and returns (zero, false);
// malformed or out-of-range times also return (zero, false) rather than silently defaulting to 00:00.
func ParseScheduleTime(hhmm string, now time.Time, loc *time.Location) (time.Time, bool) {
	s := strings.TrimSpace(hhmm)
	if s == "" {
		return time.Time{}, false
	}
	hs, ms, ok := strings.Cut(s, ":")
	if !ok || len(hs) == 0 || len(hs) > 2 || len(ms) != 2 {
		return time.Time{}, false
	}
	for _, ch := range hs + ms {
		if ch < '0' || ch > '9' {
			return time.Time{}, false
		}
	}
	h, err1 := strconv.Atoi(hs)
	m, err2 := strconv.Atoi(ms)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return time.Time{}, false
	}
	if loc == nil {
		loc = now.Location()
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), h, m, 0, 0, loc), true
}
