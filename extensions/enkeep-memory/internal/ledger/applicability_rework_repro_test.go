package ledger

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestReproM4ChineseAndPolesCompactGuard(t *testing.T) {
	// 1. Chinese leading condition clause dropping the target qualifier ("知识库插件").
	got1, fell1 := ensureConditionPreservingCompact(
		"处理知识库插件的发布时，先跑全量门禁",
		"",
		"发布前先跑全量门禁",
	)
	if !fell1 || !strings.Contains(got1, "知识库插件") {
		t.Errorf("Chinese leading qualifier drop bypassed guard: got=%q fell=%v", got1, fell1)
	}

	// 2. Chinese condition clause at the end of the sentence.
	got2, fell2 := ensureConditionPreservingCompact(
		"先跑全量门禁，只在处理知识库插件时执行",
		"",
		"先跑全量门禁",
	)
	if !fell2 || !strings.Contains(got2, "知识库插件") {
		t.Errorf("Chinese trailing condition drop bypassed guard: got=%q fell=%v", got2, fell2)
	}

	// 3. English condition clause in the middle/end of the sentence.
	got3, fell3 := ensureConditionPreservingCompact(
		"Present a rollback plan first when modifying shared config files",
		"",
		"Present a rollback plan first.",
	)
	if !fell3 || !strings.Contains(got3, "modifying shared config files") {
		t.Errorf("English trailing condition drop bypassed guard: got=%q fell=%v", got3, fell3)
	}

	// 4. Deterministic Poles compaction under on must not drop conditions or exception.
	s := NewState()
	s.Rules["lr-poles"] = &LedgerRule{
		ID:        "lr-poles",
		Kind:      KindRule,
		Scope:     "global",
		Status:    StatusActive,
		Text:      "常规任务直接执行，但在发布知识库插件时必须先给回滚方案并确认",
		Exception: "紧急安全热修可先执行后补报",
		Poles: []Pole{
			{When: "常规任务", Choice: "直接执行"},
			{When: "发布时", Choice: "先确认"},
		},
		Origin:    OriginUserAuthored,
		FirstSeen: "2026-11-10", LastEvidenceAt: "2026-12-01",
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	if _, err := Map(context.Background(), &store.State{}, s, MapOptions{
		Lang: "zh-Hans", Now: fixedNow, AsOfDay: "2026-12-06",
		ApplicabilityMerge: ApplicabilityMergeOn,
	}); err != nil {
		t.Fatalf("offline Map on: %v", err)
	}
	gotPoles := s.Rules["lr-poles"].CompactText
	if !strings.Contains(gotPoles, "知识库插件") || !strings.Contains(gotPoles, "紧急安全热修") {
		t.Errorf("Poles deterministic compaction dropped condition or exception: %q", gotPoles)
	}
}

func TestReproM5LedgerSemanticMergeDoesNotRewriteUnderOn(t *testing.T) {
	fixedNow := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	dir := t.TempDir()
	s := NewState()
	origKeep := "在项目ProjectAlpha修改配置前，先给回滚方案"
	s.Rules["lr-keep"] = &LedgerRule{
		ID:        "lr-keep",
		Kind:      KindRule,
		Scope:     "project:ProjectAlpha",
		Status:    StatusActive,
		Text:      origKeep,
		Origin:    OriginUserAuthored,
		FirstSeen: "2026-11-10", LastEvidenceAt: "2026-12-01",
	}
	s.Rules["lr-drop"] = &LedgerRule{
		ID:        "lr-drop",
		Kind:      KindRule,
		Scope:     "project:ProjectBeta",
		Status:    StatusActive,
		Text:      "在项目ProjectBeta发布前，先跑全量门禁",
		Origin:    OriginUserAuthored,
		FirstSeen: "2026-11-12", LastEvidenceAt: "2026-12-02",
	}
	m := &rawMapModel{fn: func(_ context.Context, _ int, _ model.Request, _ mapInput) (string, error) {
		out := mapOutput{
			Merges: []mapMerge{{
				KeepID:      "lr-keep",
				DropIDs:     []string{"lr-drop"},
				Text:        "修改代码前先确认",
				CompactText: "修改代码前先确认",
				Reason:      "synthetic semantic merge",
			}},
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}}
	if _, err := Map(context.Background(), &store.State{}, s, MapOptions{
		Model: m, Lang: "zh-Hans", Now: fixedNow, AsOfDay: "2026-12-06", Force: true,
		ApplicabilityMerge: ApplicabilityMergeOn, StateDir: dir,
	}); err != nil {
		t.Fatalf("Map on: %v", err)
	}
	if s.Rules["lr-keep"].Text != origKeep {
		t.Errorf("semantic merge under on rewrote keep.Text: got %q, want %q", s.Rules["lr-keep"].Text, origKeep)
	}
	if s.Rules["lr-drop"].Status != StatusActive || s.Rules["lr-drop"].MergedInto != "" {
		t.Errorf("semantic merge under on retired drop rule: status=%q merged_into=%q", s.Rules["lr-drop"].Status, s.Rules["lr-drop"].MergedInto)
	}
}
