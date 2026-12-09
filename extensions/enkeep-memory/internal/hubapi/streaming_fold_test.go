package hubapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// legacyFoldWorkForParity is a frozen copy of the pre-change FoldWork
// implementation kept strictly in tests as an independent parity reference.
func legacyFoldWorkForParity(items []Item, known bool) []Item {
	var out []Item
	var run []Item
	flush := func() {
		if len(run) == 0 {
			return
		}
		f := &Fold{From: run[0].Seq, To: run[len(run)-1].Seq, Known: known}
		seenFile, seenTool := map[string]bool{}, map[string]bool{}
		for _, it := range run {
			switch it.Kind {
			case KindToolUse:
				f.Calls++
				if p := editedFile(it.Tool, it.Text); p != "" && !seenFile[p] {
					seenFile[p] = true
					f.Files = append(f.Files, p)
				}
				if known && it.Tool != "" && !seenTool[it.Tool] && len(f.Tools) < 10 {
					seenTool[it.Tool] = true
					f.Tools = append(f.Tools, it.Tool)
				}
			case KindToolResult:
				if known && it.Err {
					f.Errors++
				}
			}
		}
		out = append(out, Item{ID: "fold:" + run[0].ID, Seq: run[0].Seq, At: run[0].At, Kind: KindFold, Fold: f})
		run = nil
	}
	for _, it := range items {
		switch it.Kind {
		case KindToolUse, KindToolResult, KindThinking:
			run = append(run, it)
		default:
			flush()
			out = append(out, it)
		}
	}
	flush()
	return out
}

func buildParityHubItems() []hubItem {
	base := time.Date(2026, 8, 15, 9, 0, 0, 0, time.UTC)
	ts := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	intPtr := func(n int) *int { return &n }
	rawJSON := func(v any) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}

	largePayload := strings.Repeat("orchard crate inspection note; ", 80)

	// Covers: user/agent/notice text, multi-tool runs crossing page boundaries,
	// duplicate edited file paths and notebook paths, >10 distinct tool names,
	// is_error and outcome.status=="failed", thinking, and a server-folded
	// KindFold adjacent to raw tool work.
	items := []hubItem{
		{ID: "i1", Seq: 1, TS: ts(1), Role: "user", Kind: "text", Text: "Check orchard irrigation valves"},
		{ID: "i2", Seq: 2, TS: ts(2), Role: "assistant", Kind: "thinking", Text: "Plan valve check sequence " + largePayload},
		{ID: "i3", Seq: 3, TS: ts(3), Role: "assistant", Kind: "tool_use", ToolName: "Read", ToolUse: "call-1", Input: rawJSON(map[string]any{"path": "/orchard/valves.txt", "pad": largePayload})},
		{ID: "i4", Seq: 4, TS: ts(4), Role: "user", Kind: "tool_result", ToolUse: "call-1", Text: "valve pressure ok " + largePayload},
		{ID: "i5", Seq: 5, TS: ts(5), Role: "assistant", Kind: "tool_use", ToolName: "Edit", ToolUse: "call-2", Input: rawJSON(map[string]any{"file_path": "/orchard/shed.go", "old": "a", "new": "b"})},
		{ID: "i6", Seq: 6, TS: ts(6), Role: "user", Kind: "tool_result", ToolUse: "call-2", Text: "failed edit", IsError: true},
		{ID: "i7", Seq: 7, TS: ts(7), Role: "assistant", Kind: "tool_use", ToolName: "Write", ToolUse: "call-3", Input: rawJSON(map[string]any{"file_path": "/orchard/shed.go"})},
		{ID: "i8", Seq: 8, TS: ts(8), Role: "assistant", Kind: "tool_use", ToolName: "NotebookEdit", ToolUse: "call-4", Input: rawJSON(map[string]any{"notebook_path": "/orchard/log.ipynb"})},
		{ID: "i9", Seq: 9, TS: ts(9), Role: "user", Kind: "tool_result", ToolUse: "call-4", Text: "outcome failure", Outcome: &struct {
			Status string `json:"status"`
		}{Status: "failed"}},
		{ID: "i10", Seq: 10, TS: ts(10), Role: "assistant", Kind: "tool_use", ToolName: "Bash", ToolUse: "call-5", Input: rawJSON(map[string]any{"cmd": "echo harvest", "pad": largePayload})},
		{ID: "i11", Seq: 11, TS: ts(11), Role: "assistant", Kind: "tool_use", ToolName: "Grep", ToolUse: "call-6", Input: rawJSON(map[string]any{"pattern": "valve"})},
		{ID: "i12", Seq: 12, TS: ts(12), Role: "assistant", Kind: "tool_use", ToolName: "Glob", ToolUse: "call-7", Input: rawJSON(map[string]any{"glob": "*.go"})},
		{ID: "i13", Seq: 13, TS: ts(13), Role: "assistant", Kind: "tool_use", ToolName: "MultiEdit", ToolUse: "call-8", Input: rawJSON(map[string]any{"file_path": "/orchard/pump.go"})},
		{ID: "i14", Seq: 14, TS: ts(14), Role: "assistant", Kind: "tool_use", ToolName: "ToolAlpha", ToolUse: "call-9", Input: rawJSON(map[string]any{"k": 1})},
		{ID: "i15", Seq: 15, TS: ts(15), Role: "assistant", Kind: "tool_use", ToolName: "ToolBeta", ToolUse: "call-10", Input: rawJSON(map[string]any{"k": 2})},
		{ID: "i16", Seq: 16, TS: ts(16), Role: "assistant", Kind: "tool_use", ToolName: "ToolGamma", ToolUse: "call-11", Input: rawJSON(map[string]any{"k": 3})},
		{ID: "i17", Seq: 17, TS: ts(17), Role: "assistant", Kind: "tool_use", ToolName: "ToolDelta", ToolUse: "call-12", Input: rawJSON(map[string]any{"k": 4})},
		{ID: "i18", Seq: 18, TS: ts(18), Role: "assistant", Kind: "tool_use", ToolName: "ToolEpsilon", ToolUse: "call-13", Input: rawJSON(map[string]any{"k": 5})},
		{ID: "i19", Seq: 19, TS: ts(19), Role: "assistant", Kind: "text", Text: "Valves checked and shed.go updated."},
		{ID: "i20", Seq: 20, TS: ts(20), Role: "user", Kind: "text", Text: "Relayed reminder", Source: &struct {
			Kind string `json:"kind"`
		}{Kind: "supervision"}},
		{ID: "i22", Seq: 22, TS: ts(22), Role: "assistant", Kind: "fold", Fold: &hubFold{
			Items:   3,
			Tools:   2,
			Through: 24,
			Changes: []struct {
				Path string `json:"path"`
			}{{Path: "/bakery/oven.go"}},
			Errors:    intPtr(1),
			ToolNames: []string{"Bash", "Edit"},
		}},
		{ID: "i25", Seq: 25, TS: ts(25), Role: "assistant", Kind: "tool_use", ToolName: "Bash", ToolUse: "call-14", Input: rawJSON(map[string]any{"cmd": "echo after-server-fold"})},
		{ID: "i26", Seq: 26, TS: ts(26), Role: "user", Kind: "tool_result", ToolUse: "call-14", Text: "boom", IsError: true},
		{ID: "i27", Seq: 27, TS: ts(27), Role: "assistant", Kind: "thinking", Text: "trailing thought at session tail"},
	}
	return items
}

func decodeExpectedRawItems(raw []hubItem) []Item {
	var out []Item
	for _, it := range raw {
		if it.Kind == "fold" && it.Fold == nil {
			continue
		}
		out = append(out, it.item())
	}
	return out
}

func servePagedHubItems(t *testing.T, all []hubItem, pageSize int, failAtPage int) *httptest.Server {
	t.Helper()
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/m1/s-parity/items" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		pageNo := int(reqCount.Add(1))
		if failAtPage > 0 && pageNo == failAtPage {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"simulated page error","code":"internal"}`))
			return
		}
		q := r.URL.Query()
		if throughStr := q.Get("through_seq"); throughStr != "" {
			from, _ := strconv.Atoi(q.Get("from_seq"))
			through, _ := strconv.Atoi(throughStr)
			var matched []hubItem
			for _, it := range all {
				if it.Seq >= from && it.Seq <= through {
					matched = append(matched, it)
				}
			}
			more := false
			if len(matched) > pageSize {
				matched = matched[:pageSize]
				more = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": matched, "more": more})
			return
		}
		after, _ := strconv.Atoi(q.Get("after_seq"))
		var rem []hubItem
		for _, it := range all {
			if it.Seq > after {
				rem = append(rem, it)
			}
		}
		moreAfter := false
		if len(rem) > pageSize {
			rem = rem[:pageSize]
			moreAfter = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": rem, "more_after": moreAfter})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Equivalence test (must pass on both baseline and streaming implementations):
// verifies byte-for-byte JSON parity across page-size boundaries, mid-pagination
// errors, page-cap truncation, empty sessions, and unfolded segment reads.
func TestHTTPItemsPagedStreamingFoldEquivalence(t *testing.T) {
	all := buildParityHubItems()
	wantAll := legacyFoldWorkForParity(decodeExpectedRawItems(all), true)
	wantAllJSON, err := json.Marshal(wantAll)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Page-size matrix across cross-page work runs, >10 tools, duplicate files,
	// and server KindFold boundaries.
	for _, pageSize := range []int{1, 2, 3, 7, 500} {
		t.Run(fmt.Sprintf("page_size_%d", pageSize), func(t *testing.T) {
			srv := servePagedHubItems(t, all, pageSize, 0)
			h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
			got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{Fold: true})
			if err != nil {
				t.Fatalf("ItemsPaged(pageSize=%d): %v", pageSize, err)
			}
			if got.Truncated {
				t.Fatalf("ItemsPaged(pageSize=%d): unexpected Truncated=true", pageSize)
			}
			gotJSON, err := json.Marshal(got.Items)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantAllJSON) {
				t.Fatalf("pageSize=%d JSON mismatch:\ngot:  %s\nwant: %s", pageSize, gotJSON, wantAllJSON)
			}
			// Spot-check hand-verified invariants on the folded output:
			// seq 2..18 fold has 13 tool calls, 2 errors, 3 unique files, 10 capped tools;
			// server KindFold at seq 22..24 stays separate from raw fold at seq 25..27.
			if len(got.Items) != 6 {
				t.Fatalf("folded item count = %d, want 6: %s", len(got.Items), gotJSON)
			}
			if got.Items[1].Kind != KindFold || got.Items[1].Fold == nil ||
				got.Items[1].Fold.From != 2 || got.Items[1].Fold.To != 18 ||
				got.Items[1].Fold.Calls != 13 || got.Items[1].Fold.Errors != 2 ||
				len(got.Items[1].Fold.Files) != 3 || len(got.Items[1].Fold.Tools) != 10 {
				t.Fatalf("first fold mismatch: %+v (%+v)", got.Items[1], got.Items[1].Fold)
			}
			if got.Items[4].Kind != KindFold || got.Items[4].Fold == nil ||
				got.Items[4].Fold.From != 22 || got.Items[4].Fold.To != 24 ||
				got.Items[5].Kind != KindFold || got.Items[5].Fold == nil ||
				got.Items[5].Fold.From != 25 || got.Items[5].Fold.To != 27 {
				t.Fatalf("server KindFold must remain separate from trailing raw fold: [4]=%+v [5]=%+v", got.Items[4].Fold, got.Items[5].Fold)
			}
		})
	}

	// 2. Mid-pagination HTTP error returns the exact partial folded items and page count.
	t.Run("mid_pagination_error_partial_folded_parity", func(t *testing.T) {
		const pageSize = 4
		srv := servePagedHubItems(t, all, pageSize, 3) // fails on page 3 after delivering 8 items (with open work run at tail of page 2)
		h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
		got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{Fold: true})
		if err == nil {
			t.Fatal("expected mid-pagination HTTP error, got nil")
		}
		if got.Pages != 2 {
			t.Fatalf("Pages = %d, want 2", got.Pages)
		}
		wantPartial := legacyFoldWorkForParity(decodeExpectedRawItems(all[:8]), true)
		wantPartialJSON, _ := json.Marshal(wantPartial)
		gotJSON, _ := json.Marshal(got.Items)
		if !bytes.Equal(gotJSON, wantPartialJSON) {
			t.Fatalf("partial folded JSON mismatch on error:\ngot:  %s\nwant: %s", gotJSON, wantPartialJSON)
		}
	})

	// 3. Page-cap truncation returns Truncated=true and exact folded items up to cap.
	t.Run("page_cap_truncation_folded_parity", func(t *testing.T) {
		origCap := maxItemPages
		maxItemPages = 3
		t.Cleanup(func() { maxItemPages = origCap })

		const pageSize = 4
		srv := servePagedHubItems(t, all, pageSize, 0)
		h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
		got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{Fold: true})
		if err != nil {
			t.Fatalf("ItemsPaged truncated err = %v, want nil", err)
		}
		if !got.Truncated || got.Pages != 3 {
			t.Fatalf("got Truncated=%v Pages=%d, want true / 3", got.Truncated, got.Pages)
		}
		wantTrunc := legacyFoldWorkForParity(decodeExpectedRawItems(all[:12]), true)
		wantTruncJSON, _ := json.Marshal(wantTrunc)
		gotJSON, _ := json.Marshal(got.Items)
		if !bytes.Equal(gotJSON, wantTruncJSON) {
			t.Fatalf("truncated folded JSON mismatch:\ngot:  %s\nwant: %s", gotJSON, wantTruncJSON)
		}
	})

	// 4. Empty session preserves nil Items slice (marshals to "null", 4 bytes).
	t.Run("empty_session_returns_nil_slice", func(t *testing.T) {
		srv := servePagedHubItems(t, nil, 500, 0)
		h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
		got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{Fold: true})
		if err != nil {
			t.Fatalf("empty ItemsPaged: %v", err)
		}
		if got.Items != nil {
			t.Fatalf("empty session Items = %#v, want nil", got.Items)
		}
		raw, _ := json.Marshal(got.Items)
		if string(raw) != "null" {
			t.Fatalf("empty session JSON = %q, want \"null\"", raw)
		}
	})

	// 5. Unfolded From..Through segment preserves full tool_use/tool_result/thinking text.
	t.Run("unfolded_segment_preserves_full_tool_fields", func(t *testing.T) {
		srv := servePagedHubItems(t, all, 2, 0)
		h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
		got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{From: 2, Through: 6})
		if err != nil {
			t.Fatalf("unfolded ItemsPaged: %v", err)
		}
		wantSeg := decodeExpectedRawItems(all[1:6])
		wantSegJSON, _ := json.Marshal(wantSeg)
		gotJSON, _ := json.Marshal(got.Items)
		if !bytes.Equal(gotJSON, wantSegJSON) {
			t.Fatalf("unfolded segment mismatch:\ngot:  %s\nwant: %s", gotJSON, wantSegJSON)
		}
	})

	// 6. Malformed nil-fold sentinel accompanied by valid items on the same page
	// is skipped cleanly without corrupting surrounding folds.
	t.Run("nil_fold_sentinel_skipped", func(t *testing.T) {
		withNilFold := make([]hubItem, 0, len(all)+1)
		withNilFold = append(withNilFold, all[:20]...)
		withNilFold = append(withNilFold, hubItem{ID: "i21", Seq: 21, TS: all[19].TS.Add(time.Second), Role: "assistant", Kind: "fold", Fold: nil})
		withNilFold = append(withNilFold, all[20:]...)
		srv := servePagedHubItems(t, withNilFold, 5, 0)
		h := &HTTP{Base: srv.URL, Token: "tok-parity", Client: srv.Client()}
		got, err := h.ItemsPaged(context.Background(), "m1", "s-parity", ItemsQuery{Fold: true})
		if err != nil {
			t.Fatalf("nil-fold ItemsPaged: %v", err)
		}
		gotJSON, _ := json.Marshal(got.Items)
		if !bytes.Equal(gotJSON, wantAllJSON) {
			t.Fatalf("nil-fold parity mismatch:\ngot:  %s\nwant: %s", gotJSON, wantAllJSON)
		}
	})
}

// Structural retention probe (must FAIL on baseline upfront accumulation and
// PASS with streaming cross-page folding): serves 40 pages x 500 raw work items
// (~40 MiB of raw tool inputs/outputs) and inspects live reachable HeapAlloc
// after runtime.GC() when page 40 is requested.
func TestHTTPItemsPagedStreamingFoldBoundedLiveHeap(t *testing.T) {
	const (
		totalPages = 40
		pageSize   = 500
		totalItems = totalPages * pageSize // 20,000
	)
	pad := strings.Repeat("greenhouse-bench-tool-payload-", 70) // ~2.1 KiB
	baseTS := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)

	var baseHeap uint64
	var page40HeapDelta int64
	var sawPage40 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/m1/s-big/items" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after_seq"))
		startSeq := after + 1
		endSeq := min(after+pageSize, totalItems)
		if startSeq > totalItems {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "more_after": false})
			return
		}
		if endSeq == totalItems {
			// Pages 1..39 (19,500 raw work items, ~40 MiB raw strings) have already been
			// decoded by HTTP.items. With upfront accumulation they are still live in out;
			// with streaming folding they have already been collapsed into one open fold.
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			page40HeapDelta = int64(ms.HeapAlloc) - int64(baseHeap)
			sawPage40.Store(true)
		}
		pageItems := make([]map[string]any, 0, endSeq-startSeq+1)
		for seq := startSeq; seq <= endSeq; seq++ {
			ts := baseTS.Add(time.Duration(seq) * time.Millisecond).Format(time.RFC3339Nano)
			switch {
			case seq == 1:
				pageItems = append(pageItems, map[string]any{
					"id": "u1", "seq": seq, "ts": ts, "role": "user", "kind": "text", "text": "Inspect greenhouse roof vents",
				})
			case seq == totalItems:
				pageItems = append(pageItems, map[string]any{
					"id": "a-end", "seq": seq, "ts": ts, "role": "assistant", "kind": "text", "text": "All vents inspected.",
				})
			case seq%2 == 0:
				pageItems = append(pageItems, map[string]any{
					"id": fmt.Sprintf("tu-%d", seq), "seq": seq, "ts": ts, "role": "assistant", "kind": "tool_use",
					"tool_name": "Bash", "tool_use_id": fmt.Sprintf("c-%d", seq),
					"tool_input": map[string]any{"cmd": "check-vent", "pad": pad},
				})
			default:
				pageItems = append(pageItems, map[string]any{
					"id": fmt.Sprintf("tr-%d", seq), "seq": seq, "ts": ts, "role": "user", "kind": "tool_result",
					"tool_use_id": fmt.Sprintf("c-%d", seq-1), "text": pad,
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":      pageItems,
			"more_after": endSeq < totalItems,
		})
	}))
	defer srv.Close()

	h := &HTTP{Base: srv.URL, Token: "tok-probe", Client: srv.Client()}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	baseHeap = before.HeapAlloc

	got, err := h.ItemsPaged(context.Background(), "m1", "s-big", ItemsQuery{Fold: true})
	if err != nil {
		t.Fatalf("ItemsPaged(s-big): %v", err)
	}
	if !sawPage40.Load() {
		t.Fatal("probe never reached page 40")
	}
	if len(got.Items) != 3 || got.Items[1].Kind != KindFold || got.Items[1].Fold == nil {
		t.Fatalf("expected [user, single fold, agent], got len=%d items=%+v", len(got.Items), got.Items)
	}
	if got.Items[1].Fold.From != 2 || got.Items[1].Fold.To != totalItems-1 || got.Items[1].Fold.Calls != (totalItems-2)/2 {
		t.Fatalf("unexpected fold summary: %+v", got.Items[1].Fold)
	}
	const maxLiveDelta = 8 << 20 // 8 MiB ceiling (baseline keeps ~40+ MiB live; streaming keeps <1 MiB)
	if page40HeapDelta > maxLiveDelta {
		t.Fatalf("live HeapAlloc delta at page 40 = %.2f MiB (want <= %.2f MiB): raw pages retained before folding",
			float64(page40HeapDelta)/(1024*1024), float64(maxLiveDelta)/(1024*1024))
	}
}
