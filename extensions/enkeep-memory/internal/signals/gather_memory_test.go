package signals

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/hubapi"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
)

// preBuiltItemsHub embeds hubapi.None and returns caller-supplied item slices
// directly with zero per-call allocation so allocation probes isolate gather/dig
// byte counting.
type preBuiltItemsHub struct {
	hubapi.None
	sessions []hubapi.Session
	folded   map[string][]hubapi.Item
	segments map[string][]hubapi.Item
}

func (h *preBuiltItemsHub) Sessions(context.Context, time.Time) ([]hubapi.Session, error) {
	return h.sessions, nil
}

func (h *preBuiltItemsHub) Items(_ context.Context, _, session string, q hubapi.ItemsQuery) ([]hubapi.Item, error) {
	if q.Through > 0 {
		return h.segments[session], nil
	}
	return h.folded[session], nil
}

type noopMineModel struct{}

func (noopMineModel) Complete(context.Context, model.Request) (model.Response, error) {
	return model.Response{Text: `{"entries":[]}`}, nil
}

// Equivalence test (must pass on both baseline and streaming byte counting):
// verifies gather FoldBytes and dig SegmentBytes match len(json.Marshal(...))
// across nil, empty non-nil, HTML-escaped, CJK, and Fold items.
func TestGatherAndDigExactByteCountsParity(t *testing.T) {
	day := "2026-08-15"
	at := func(min int) time.Time {
		return time.Date(2026, 8, 15, 9, min, 0, 0, time.UTC)
	}

	richFolded := []hubapi.Item{
		{ID: "u1", Seq: 1, At: at(1), Kind: kUser, Text: `Check <valve> & "pipe" > 0 核对果园水阀`},
		{
			ID: "fold:t2", Seq: 2, At: at(2), Kind: kFold,
			Fold: &hubapi.Fold{
				From: 2, To: 5, Calls: 3, Errors: 1, Known: true,
				Files: []string{"/orchard/shed.go", "/orchard/pump.go"},
				Tools: []string{"Bash", "Edit"},
			},
		},
		{ID: "n6", Seq: 6, At: at(6), Kind: kNotice, Text: "notice <tag>", Notice: "injected:test", Cut: true},
		{ID: "a7", Seq: 7, At: at(7), Kind: kAgent, Text: "Done checking valves."},
	}
	emptyNonNil := []hubapi.Item{}
	var nilItems []hubapi.Item

	richRaw, err := json.Marshal(richFolded)
	if err != nil {
		t.Fatal(err)
	}
	// Hand-checked exact lengths for nil ("null" = 4) and non-nil empty ("[]" = 2).
	const (
		wantNilBytes   = 4
		wantEmptyBytes = 2
	)
	wantFoldTotal := len(richRaw) + wantEmptyBytes + wantNilBytes

	hub := &preBuiltItemsHub{
		sessions: []hubapi.Session{
			{Machine: "m1", ID: "s-rich", Started: at(0), Updated: at(10)},
			{Machine: "m1", ID: "s-empty", Started: at(1), Updated: at(11)},
			{Machine: "m1", ID: "s-nil", Started: at(2), Updated: at(12)},
		},
		folded: map[string][]hubapi.Item{
			"s-rich":  richFolded,
			"s-empty": emptyNonNil,
			"s-nil":   nilItems,
		},
	}

	g, err := gather(context.Background(), Options{Hub: hub, Loc: time.UTC}, day, &side{})
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if g.FoldBytes != wantFoldTotal {
		t.Fatalf("gather FoldBytes = %d, want %d (rich=%d empty=%d nil=%d)",
			g.FoldBytes, wantFoldTotal, len(richRaw), wantEmptyBytes, wantNilBytes)
	}

	// Verify dig ask() SegmentBytes matches len(json.Marshal(seg)) on an unfolded segment
	// containing HTML characters, Call IDs, Err flags, and Cut flags.
	segItems := []hubapi.Item{
		{ID: "tu2", Seq: 2, At: at(2), Kind: kToolUse, Tool: "Bash", Call: "c1", Text: `{"cmd":"echo <a&b>"}`},
		{ID: "tr3", Seq: 3, At: at(3), Kind: kToolResult, Call: "c1", Text: "err > 0 果园报警", Err: true, Cut: true},
	}
	segRaw, err := json.Marshal(segItems)
	if err != nil {
		t.Fatal(err)
	}
	hub.segments = map[string][]hubapi.Item{"s-rich": segItems}
	rec := &entry.Dig{ID: "d-parity", Signal: entry.SigRetry, Ref: "agents/m1/s-rich", Day: day, HitSeq: 2, FromSeq: 2, ThruSeq: 3}
	got := ask(context.Background(), &Options{Hub: hub, Model: noopMineModel{}, Lang: "en", Loc: time.UTC},
		g.Sessions[0], hit{Signal: entry.SigRetry, Ref: "agents/m1/s-rich", sess: g.Sessions[0], Seq: 2, What: "1 error"}, rec)
	if got.err != nil {
		t.Fatalf("ask: %v", got.err)
	}
	if got.bytes != len(segRaw) {
		t.Fatalf("ask SegmentBytes = %d, want %d", got.bytes, len(segRaw))
	}

	// Direct boundary check on jsonItemsBytes against hand-checked lengths and json.Marshal.
	if n := jsonItemsBytes(nil); n != wantNilBytes {
		t.Fatalf("jsonItemsBytes(nil) = %d, want %d", n, wantNilBytes)
	}
	if n := jsonItemsBytes([]hubapi.Item{}); n != wantEmptyBytes {
		t.Fatalf("jsonItemsBytes(empty) = %d, want %d", n, wantEmptyBytes)
	}
	if n := jsonItemsBytes(richFolded); n != len(richRaw) {
		t.Fatalf("jsonItemsBytes(richFolded) = %d, want %d", n, len(richRaw))
	}
	if n := jsonItemsBytes(segItems); n != len(segRaw) {
		t.Fatalf("jsonItemsBytes(segItems) = %d, want %d", n, len(segRaw))
	}
}

// Structural allocation probe (must FAIL on baseline json.Marshal(items) and
// PASS with streaming per-item encoding): pre-builds ~12 MiB of folded items
// and checks monotonic TotalAlloc delta across gather().
func TestGatherFoldBytesBoundedAllocation(t *testing.T) {
	day := "2026-08-15"
	at := func(sec int) time.Time {
		return time.Date(2026, 8, 15, 9, 0, sec, 0, time.UTC)
	}
	bigText := strings.Repeat("bakery-oven-calibration-log-entry-", 720) // ~24.5 KiB
	items := make([]hubapi.Item, 500)
	for i := range items {
		items[i] = hubapi.Item{
			ID:   fmt.Sprintf("a-%d", i+1),
			Seq:  i + 1,
			At:   at(i + 1),
			Kind: kAgent,
			Text: bigText,
		}
	}
	rawRef, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := len(rawRef)
	rawRef = nil

	hub := &preBuiltItemsHub{
		sessions: []hubapi.Session{{Machine: "m1", ID: "s-big-fold", Started: at(0), Updated: at(600)}},
		folded:   map[string][]hubapi.Item{"s-big-fold": items},
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	g, err := gather(context.Background(), Options{Hub: hub, Loc: time.UTC}, day, &side{})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if g.FoldBytes != wantBytes {
		t.Fatalf("FoldBytes = %d, want %d", g.FoldBytes, wantBytes)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	const maxAlloc = 4 << 20 // 4 MiB ceiling (baseline json.Marshal allocates ~24-36 MiB; streaming <1 MiB)
	if allocDelta > maxAlloc {
		t.Fatalf("gather TotalAlloc delta = %.2f MiB (want <= %.2f MiB): full-slice json.Marshal buffer allocated",
			float64(allocDelta)/(1024*1024), float64(maxAlloc)/(1024*1024))
	}
}

// Structural allocation probe (must FAIL on baseline json.Marshal(seg) and
// PASS with streaming per-item encoding): pre-builds ~12 MiB of unfolded
// segment items and checks monotonic TotalAlloc delta across ask().
func TestDigSegmentBytesBoundedAllocation(t *testing.T) {
	day := "2026-08-15"
	at := func(sec int) time.Time {
		return time.Date(2026, 8, 15, 9, 0, sec, 0, time.UTC)
	}
	bigThought := strings.Repeat("carpentry-lathe-spindle-notes-", 800) // ~24 KiB
	seg := make([]hubapi.Item, 0, 502)
	seg = append(seg,
		hubapi.Item{ID: "tu-1", Seq: 1, At: at(1), Kind: kToolUse, Tool: "Bash", Call: "c1", Text: `{"cmd":"echo ok"}`},
		hubapi.Item{ID: "tr-2", Seq: 2, At: at(2), Kind: kToolResult, Call: "c1", Text: "ok"},
	)
	for i := 3; i <= 502; i++ {
		seg = append(seg, hubapi.Item{
			ID:   fmt.Sprintf("th-%d", i),
			Seq:  i,
			At:   at(i),
			Kind: hubapi.KindThinking,
			Text: bigThought,
		})
	}
	rawRef, err := json.Marshal(seg)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := len(rawRef)
	rawRef = nil

	hub := &preBuiltItemsHub{
		segments: map[string][]hubapi.Item{"s-big-seg": seg},
	}
	sess := &session{
		Session: hubapi.Session{Machine: "m1", ID: "s-big-seg", Title: "Carpentry Shop", Started: at(0), Updated: at(600)},
		Ref:     "agents/m1/s-big-seg",
		Source:  entry.SrcAgent,
		Items: []hubapi.Item{
			{ID: "u-0", Seq: 0, At: at(0), Kind: kUser, Text: "Check lathe belt"},
		},
		start: time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC),
		end:   time.Date(2026, 8, 16, 0, 0, 0, 0, time.UTC),
	}
	rec := &entry.Dig{ID: "d-big-seg", Signal: entry.SigRetry, Ref: sess.Ref, Day: day, HitSeq: 1, FromSeq: 1, ThruSeq: 502}
	h := hit{Signal: entry.SigRetry, Ref: sess.Ref, sess: sess, Seq: 1, What: "1 error"}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := ask(context.Background(), &Options{Hub: hub, Model: noopMineModel{}, Lang: "en", Loc: time.UTC}, sess, h, rec)
	runtime.ReadMemStats(&after)
	if got.err != nil {
		t.Fatalf("ask: %v", got.err)
	}
	if got.bytes != wantBytes {
		t.Fatalf("ask bytes = %d, want %d", got.bytes, wantBytes)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	const maxAlloc = 4 << 20 // 4 MiB ceiling (baseline json.Marshal allocates ~24-36 MiB; streaming <1 MiB)
	if allocDelta > maxAlloc {
		t.Fatalf("ask TotalAlloc delta = %.2f MiB (want <= %.2f MiB): full-segment json.Marshal buffer allocated",
			float64(allocDelta)/(1024*1024), float64(maxAlloc)/(1024*1024))
	}
}
