package ledger

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestApplicabilityMergeLedgerCompactsPreserveConditions(t *testing.T) {
	fixedNow := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }

	// 1. Prompt selection + model compact validation (drops condition -> falls back to full + exception;
	//    long condition-preserving compact -> retained without 80-rune truncation).
	{
		st := &store.State{}
		s := NewState()
		s.Rules["lr-cond-1"] = &LedgerRule{
			ID:        "lr-cond-1",
			Kind:      KindRule,
			Scope:     "project:ProjectAlpha",
			Status:    StatusActive,
			Text:      "When modifying shared config files in ProjectAlpha, present a rollback plan first.",
			Exception: "Emergency security patches may apply first and report after.",
			Origin:    OriginUserAuthored,
			FirstSeen: "2026-11-10", LastEvidenceAt: "2026-12-01",
		}
		s.Rules["lr-cond-2"] = &LedgerRule{
			ID:        "lr-cond-2",
			Kind:      KindRule,
			Scope:     "global",
			Status:    StatusActive,
			Text:      "In chat channels when the user asks for an update, reply directly in-channel with full conclusions and evidence rather than pointing only to local files.",
			Exception: "Attachments larger than 2 MB may be sent as a file link alongside the summary.",
			Origin:    OriginUserAuthored,
			FirstSeen: "2026-11-12", LastEvidenceAt: "2026-12-02",
		}
		s.Rules["lr-cond-3"] = &LedgerRule{
			ID:        "lr-cond-3",
			Kind:      KindRule,
			Scope:     "global",
			Status:    StatusActive,
			Text:      "In chat channels when the user asks for an update, reply directly in-channel with full conclusions and evidence rather than pointing only to local files.",
			Exception: "Attachments larger than 2 MB may be sent as a file link alongside the summary.",
			Origin:    OriginUserAuthored,
			FirstSeen: "2026-11-12", LastEvidenceAt: "2026-12-02",
		}
		var seenPrompt string
		longPreservingCompact := "In chat channels when asked for an update, reply directly in-channel with full conclusions and evidence (except >2 MB attachments sent as a file link alongside the summary)."
		m := &rawMapModel{fn: func(_ context.Context, _ int, r model.Request, _ mapInput) (string, error) {
			seenPrompt = r.System
			out := mapOutput{
				Compacts: []mapCompact{
					{RuleID: "lr-cond-1", CompactText: "Present a rollback plan first."},
					{RuleID: "lr-cond-2", CompactText: "In chat channels, reply directly with full conclusions and evidence (except >2 MB files sent as link plus summary)."},
					{RuleID: "lr-cond-3", CompactText: longPreservingCompact},
				},
			}
			b, _ := json.Marshal(out)
			return string(b), nil
		}}
		if _, err := Map(context.Background(), st, s, MapOptions{
			Model: m, Lang: "en", Now: fixedNow, AsOfDay: "2026-12-06", Force: true,
			ApplicabilityMerge: ApplicabilityMergeOn,
		}); err != nil {
			t.Fatalf("Map on: %v", err)
		}
		if seenPrompt != mapScopedPrompt {
			t.Fatal("expected map_scoped.md prompt under applicability_merge=on")
		}
		r1 := s.Rules["lr-cond-1"].CompactText
		if !strings.Contains(r1, "ProjectAlpha") || !strings.Contains(r1, "Emergency security patches") {
			t.Fatalf("lr-cond-1 lost condition or exception: %q", r1)
		}
		r2 := s.Rules["lr-cond-2"].CompactText
		if strings.HasSuffix(r2, "…") || !strings.Contains(r2, "asks for an update") || !strings.Contains(r2, "2 MB") {
			t.Fatalf("lr-cond-2 lost condition or was truncated: %q", r2)
		}
		r3 := s.Rules["lr-cond-3"].CompactText
		if r3 != longPreservingCompact {
			t.Fatalf("lr-cond-3 long condition-preserving compact should stay verbatim without 80-rune truncation:\ngot:  %q\nwant: %q", r3, longPreservingCompact)
		}
	}

	// 2. Offline deterministic compaction under on mode preserves full text and exception without 65-rune clipping.
	{
		s := NewState()
		s.Rules["lr-off-1"] = &LedgerRule{
			ID:        "lr-off-1",
			Kind:      KindRule,
			Scope:     "project:ProjectAlpha",
			Status:    StatusActive,
			Text:      "在项目ProjectAlpha修改共享配置文件前，先给出完整回滚方案并等待确认，不要直接覆盖线上配置。",
			Exception: "紧急安全热修可先执行后补报。",
			Origin:    OriginUserAuthored,
			FirstSeen: "2026-11-10", LastEvidenceAt: "2026-12-01",
		}
		if _, err := Map(context.Background(), &store.State{}, s, MapOptions{
			Lang: "zh-Hans", Now: fixedNow, AsOfDay: "2026-12-06",
			ApplicabilityMerge: ApplicabilityMergeOn,
		}); err != nil {
			t.Fatalf("offline Map on: %v", err)
		}
		got := s.Rules["lr-off-1"].CompactText
		if strings.HasSuffix(got, "…") || !strings.Contains(got, "ProjectAlpha") || !strings.Contains(got, "紧急安全热修") {
			t.Fatalf("offline compact dropped condition/exception: %q", got)
		}
	}

	// 3. Shadow mode leaves legacy truncation effective and writes shadow diff count.
	{
		dir := t.TempDir()
		s := NewState()
		s.Rules["lr-sh-1"] = &LedgerRule{
			ID:        "lr-sh-1",
			Kind:      KindRule,
			Scope:     "project:ProjectAlpha",
			Status:    StatusActive,
			Text:      "When modifying shared config files in ProjectAlpha, present a full rollback plan before making any edits.",
			Exception: "Emergency security patches may apply first and report after.",
			Origin:    OriginUserAuthored,
			FirstSeen: "2026-11-10", LastEvidenceAt: "2026-12-01",
		}
		if _, err := Map(context.Background(), &store.State{}, s, MapOptions{
			Lang: "en", Now: fixedNow, AsOfDay: "2026-12-06",
			ApplicabilityMerge: ApplicabilityMergeShadow,
			StateDir:           dir,
		}); err != nil {
			t.Fatalf("offline Map shadow: %v", err)
		}
		if len([]rune(s.Rules["lr-sh-1"].CompactText)) > compactMaxRunes {
			t.Fatalf("shadow mode must preserve legacy truncation, got %q", s.Rules["lr-sh-1"].CompactText)
		}
		raw, err := os.ReadFile(filepath.Join(dir, ApplicabilityMergeShadowFile))
		if err != nil {
			t.Fatalf("read ledger shadow file: %v", err)
		}
		var root struct {
			Ledger LedgerShadowDiff `json:"ledger"`
		}
		if err := json.Unmarshal(raw, &root); err != nil {
			t.Fatalf("unmarshal shadow: %v", err)
		}
		if root.Ledger.CompactsConditionsPreserved != 1 {
			t.Fatalf("expected compacts_conditions_preserved=1, got %+v", root.Ledger)
		}
	}
}
