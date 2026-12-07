package entry

import "testing"

func TestMergeLeverageKeepExisting(t *testing.T) {
	t.Run("does_not_widen_or_lengthen", func(t *testing.T) {
		e := &Entry{Leverage: &Leverage{
			Reach:             ReachProject,
			Horizon:           HorizonWeeks,
			Principle:         "keep reversible steps",
			PrincipleInferred: true,
		}}
		e.MergeLeverageKeepExisting(&Leverage{
			Reach:     ReachCrossProject,
			Horizon:   HorizonLasting,
			Principle: "always keep rollback steps",
			Dimension: "decision",
			Hint:      "before config change",
		})
		if e.Leverage.Reach != ReachProject {
			t.Fatalf("Reach widened: got %q, want %q", e.Leverage.Reach, ReachProject)
		}
		if e.Leverage.Horizon != HorizonWeeks {
			t.Fatalf("Horizon lengthened: got %q, want %q", e.Leverage.Horizon, HorizonWeeks)
		}
		if e.Leverage.Principle != "always keep rollback steps" || e.Leverage.PrincipleInferred {
			t.Fatalf("stated principle should replace inferred: got %+v", e.Leverage)
		}
		if e.Leverage.Dimension != "decision" || e.Leverage.Hint != "before config change" {
			t.Fatalf("empty dimension/hint should fill: got %+v", e.Leverage)
		}
	})

	t.Run("does_not_narrow_or_shorten", func(t *testing.T) {
		e := &Entry{Leverage: &Leverage{
			Reach:   ReachCrossProject,
			Horizon: HorizonLasting,
		}}
		e.MergeLeverageKeepExisting(&Leverage{
			Reach:   ReachOneOff,
			Horizon: HorizonDays,
		})
		if e.Leverage.Reach != ReachCrossProject {
			t.Fatalf("Reach narrowed: got %q, want %q", e.Leverage.Reach, ReachCrossProject)
		}
		if e.Leverage.Horizon != HorizonLasting {
			t.Fatalf("Horizon shortened: got %q, want %q", e.Leverage.Horizon, HorizonLasting)
		}
	})

	t.Run("fills_empty_fields_only", func(t *testing.T) {
		e := &Entry{Leverage: &Leverage{Reach: ReachProject}}
		e.MergeLeverageKeepExisting(&Leverage{Reach: ReachEveryTurn, Horizon: HorizonMonths})
		if e.Leverage.Reach != ReachProject || e.Leverage.Horizon != HorizonMonths {
			t.Fatalf("unexpected fill: got %+v", e.Leverage)
		}
	})

	t.Run("nil_existing_adopts_incoming", func(t *testing.T) {
		e := &Entry{}
		e.MergeLeverageKeepExisting(&Leverage{Reach: ReachTaskKind, Horizon: HorizonWeeks})
		if e.Leverage == nil || e.Leverage.Reach != ReachTaskKind || e.Leverage.Horizon != HorizonWeeks {
			t.Fatalf("unexpected leverage: %+v", e.Leverage)
		}
	})
}
