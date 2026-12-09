package signals_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/hubapi"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/signals"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// Equal-scale synthetic corpus matching daily signals-stage workload shape:
//   - 220 sessions total served via local httptest.Server HTTP pagination:
//       * 30 long tool sessions (6 pages x 500 raw tool_use/tool_result items)
//       * 170 ordinary folded sessions (~90 KiB folded each)
//       * 20 hit+fold sessions (8 error folds each -> up to 160 dig segments)
//   - 16 synthetic ask_user cards, 10 todos, 140 memory summaries, ~160 unfolded
//     dig segments (~60 KiB each, ~9.5 MiB segment bytes), ~17-18 MiB fold bytes.
//
// Uses only exported package APIs (package signals_test) so this file copies
// verbatim onto baseline commits for apples-to-apples before/after comparison.
const (
	benchToolSessions  = 30
	benchToolPages     = 6
	benchPageSize      = 500
	benchPlainSessions = 170
	benchHitSessions   = 20
	benchTotalSessions = benchToolSessions + benchPlainSessions + benchHitSessions // 220
	benchCardCount     = 16
	benchMemoryCount   = 140
)

type benchSignalsStagePeak struct {
	vmRSS     uint64
	heapInuse uint64
}

func (p *benchSignalsStagePeak) record(rss, heap uint64) {
	if rss > p.vmRSS {
		p.vmRSS = rss
	}
	if heap > p.heapInuse {
		p.heapInuse = heap
	}
}

func benchSignalsReadProcBytes() (vmHWM, vmRSS uint64) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		var kb uint64
		if _, err := fmt.Sscanf(line, "VmHWM:\t%d kB", &kb); err == nil {
			vmHWM = kb * 1024
		}
		if _, err := fmt.Sscanf(line, "VmRSS:\t%d kB", &kb); err == nil {
			vmRSS = kb * 1024
		}
	}
	return vmHWM, vmRSS
}

func benchSignalsMiB(n uint64) float64 {
	return float64(n) / (1024 * 1024)
}

type benchSignalsModel struct {
	onFirstCall func()
	firstOnce   sync.Once
	correctCall atomic.Int64
	digCall     atomic.Int64
	mineCall    atomic.Int64
}

func (m *benchSignalsModel) Complete(_ context.Context, req model.Request) (model.Response, error) {
	if m.onFirstCall != nil {
		m.firstOnce.Do(m.onFirstCall)
	}
	switch req.Step {
	case "signals_correct":
		m.correctCall.Add(1)
		return model.Response{Text: `{"verdicts":[]}`, InTokens: 200, OutTokens: 10}, nil
	case "signals_dig":
		m.digCall.Add(1)
		var in struct {
			Hits []struct {
				H int `json:"h"`
			} `json:"hits"`
		}
		_ = json.Unmarshal([]byte(req.User), &in)
		type dec struct {
			H       int    `json:"h"`
			Dig     bool   `json:"dig"`
			Reason  string `json:"reason"`
			From    int    `json:"from_seq"`
			Through int    `json:"through_seq"`
		}
		out := struct {
			Decisions []dec `json:"decisions"`
		}{Decisions: make([]dec, 0, len(in.Hits))}
		for _, h := range in.Hits {
			out.Decisions = append(out.Decisions, dec{H: h.H, Dig: true, Reason: "bench synthetic dig"})
		}
		raw, _ := json.Marshal(out)
		return model.Response{Text: string(raw), InTokens: 200, OutTokens: 40}, nil
	case "signals_mine":
		m.mineCall.Add(1)
		return model.Response{Text: `{"entries":[]}`, InTokens: 200, OutTokens: 10}, nil
	default:
		return model.Response{Text: `{}`, InTokens: 20, OutTokens: 10}, nil
	}
}

func newBenchSignalsServer(b *testing.B, dayStart time.Time) *httptest.Server {
	b.Helper()
	// Shared synthetic payload templates (~2.0 to 4.5 KiB each) so the local
	// test server generates pages lazily without inflating benchmark RSS.
	toolPad := strings.Repeat("orchard-bench-tool-payload-data-", 64)
	plainPad := strings.Repeat("bakery-bench-folded-summary-line-", 135)
	hitPad := strings.Repeat("carpentry-bench-session-notes-log-", 125)
	segPad := strings.Repeat("greenhouse-bench-segment-output--", 62)

	// Precompute session metadata list once (~30 KiB total).
	sessionsList := make([]map[string]any, 0, benchTotalSessions)
	addSess := func(id, title string, idx int) {
		st := dayStart.Add(time.Duration(idx) * time.Minute)
		sessionsList = append(sessionsList, map[string]any{
			"machine_id": "bench-host",
			"session_id": id,
			"title":      title,
			"agent":      "synth",
			"started_at": st.Format(time.RFC3339),
			"updated_at": st.Add(5 * time.Minute).Format(time.RFC3339),
			"status":     "done",
		})
	}
	for i := 1; i <= benchToolSessions; i++ {
		addSess(fmt.Sprintf("s-tool-%03d", i), fmt.Sprintf("Orchard Tool Bench %03d", i), i)
	}
	for i := 1; i <= benchPlainSessions; i++ {
		addSess(fmt.Sprintf("s-plain-%03d", i), fmt.Sprintf("Bakery Fold Bench %03d", i), benchToolSessions+i)
	}
	for i := 1; i <= benchHitSessions; i++ {
		addSess(fmt.Sprintf("s-hit-%03d", i), fmt.Sprintf("Carpentry Hit Bench %03d", i), benchToolSessions+benchPlainSessions+i)
	}

	cardsList := make([]map[string]any, 0, benchCardCount)
	for i := 1; i <= benchCardCount; i++ {
		at := dayStart.Add(time.Duration(10+i) * time.Minute).Format(time.RFC3339)
		cardsList = append(cardsList, map[string]any{
			"interaction": map[string]any{
				"id":         fmt.Sprintf("card-%02d", i),
				"machine_id": "bench-host",
				"session_id": fmt.Sprintf("s-plain-%03d", i),
				"kind":       "ask_user",
				"created_at": at,
				"questions": []map[string]any{{
					"question": fmt.Sprintf("Bench question %02d about orchard shed crates?", i),
				}},
			},
			"status": "resolved",
			"resolution": map[string]any{
				"answered_by": "user",
				"answers":     map[string]string{fmt.Sprintf("Bench question %02d about orchard shed crates?", i): "Keep wooden crates dry"},
			},
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/sessions":
			offset := 0
			if c := r.URL.Query().Get("cursor"); c != "" {
				offset, _ = strconv.Atoi(c)
			}
			end := min(offset+200, len(sessionsList))
			hasMore := end < len(sessionsList)
			nextCursor := ""
			if hasMore {
				nextCursor = strconv.Itoa(end)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions":    sessionsList[offset:end],
				"has_more":    hasMore,
				"next_cursor": nextCursor,
			})
			return

		case r.URL.Path == "/api/v1/interactions/history":
			if r.URL.Query().Get("before_id") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"interactions": []any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"interactions": cardsList})
			return

		case r.URL.Path == "/api/v1/todos":
			_ = json.NewEncoder(w).Encode(map[string]any{"todos": []any{}})
			return

		case strings.HasPrefix(r.URL.Path, "/api/v1/sessions/bench-host/") && strings.HasSuffix(r.URL.Path, "/items"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/bench-host/"), "/items")
			q := r.URL.Query()
			if throughStr := q.Get("through_seq"); throughStr != "" {
				from, _ := strconv.Atoi(q.Get("from_seq"))
				through, _ := strconv.Atoi(throughStr)
				// Unfolded dig segment (~30 items x ~2 KiB ~= 60 KiB per dig).
				count := min(through-from+1, 30)
				items := make([]map[string]any, 0, count)
				for k := 0; k < count; k++ {
					seq := from + k
					ts := dayStart.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
					if k%2 == 0 {
						items = append(items, map[string]any{
							"id": fmt.Sprintf("%s-tu-%d", id, seq), "seq": seq, "ts": ts,
							"role": "assistant", "kind": "tool_use", "tool_name": "Bash",
							"tool_use_id": fmt.Sprintf("c-%d", seq),
							"tool_input":  map[string]any{"cmd": "check-greenhouse", "pad": segPad},
						})
					} else {
						items = append(items, map[string]any{
							"id": fmt.Sprintf("%s-tr-%d", id, seq), "seq": seq, "ts": ts,
							"role": "user", "kind": "tool_result",
							"tool_use_id": fmt.Sprintf("c-%d", seq-1), "text": segPad, "is_error": k == 1,
						})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "more": false})
				return
			}

			after, _ := strconv.Atoi(q.Get("after_seq"))
			switch {
			case strings.HasPrefix(id, "s-tool-"):
				total := benchToolPages * benchPageSize
				startSeq := after + 1
				endSeq := min(after+benchPageSize, total)
				if startSeq > total {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "more_after": false})
					return
				}
				items := make([]map[string]any, 0, endSeq-startSeq+1)
				for seq := startSeq; seq <= endSeq; seq++ {
					ts := dayStart.Add(time.Duration(seq) * time.Millisecond).Format(time.RFC3339Nano)
					switch {
					case seq == 1:
						items = append(items, map[string]any{
							"id": "u1", "seq": seq, "ts": ts, "role": "user", "kind": "text",
							"text": "Review orchard drip line notes.",
						})
					case seq == total:
						items = append(items, map[string]any{
							"id": "a-end", "seq": seq, "ts": ts, "role": "assistant", "kind": "text",
							"text": "Drip line notes reviewed.",
						})
					case seq%2 == 0:
						items = append(items, map[string]any{
							"id": fmt.Sprintf("tu-%d", seq), "seq": seq, "ts": ts,
							"role": "assistant", "kind": "tool_use", "tool_name": "Bash",
							"tool_use_id": fmt.Sprintf("c-%d", seq),
							"tool_input":  map[string]any{"cmd": "inspect-line", "pad": toolPad},
						})
					default:
						items = append(items, map[string]any{
							"id": fmt.Sprintf("tr-%d", seq), "seq": seq, "ts": ts,
							"role": "user", "kind": "tool_result",
							"tool_use_id": fmt.Sprintf("c-%d", seq-1), "text": toolPad,
						})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "more_after": endSeq < total})
				return

			case strings.HasPrefix(id, "s-plain-"):
				if after > 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "more_after": false})
					return
				}
				items := make([]map[string]any, 0, 20)
				for seq := 1; seq <= 20; seq++ {
					ts := dayStart.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
					role := "assistant"
					if seq%2 == 1 {
						role = "user"
					}
					items = append(items, map[string]any{
						"id": fmt.Sprintf("%s-%d", id, seq), "seq": seq, "ts": ts,
						"role": role, "kind": "text", "text": plainPad,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "more_after": false})
				return

			case strings.HasPrefix(id, "s-hit-"):
				if after > 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "more_after": false})
					return
				}
				// 8 folds with errors (hitsPerSession = 8) plus folded context lines (~100 KiB/session).
				items := make([]map[string]any, 0, 32)
				for f := 0; f < 8; f++ {
					base := f*50 + 1
					ts0 := dayStart.Add(time.Duration(base) * time.Second).Format(time.RFC3339)
					ts1 := dayStart.Add(time.Duration(base+5) * time.Second).Format(time.RFC3339)
					ts2 := dayStart.Add(time.Duration(base+45) * time.Second).Format(time.RFC3339)
					userText := "Please check carpentry bench clamp again. " + hitPad
					if f > 0 {
						userText = "Continuing bench calibration step. " + hitPad
					}
					items = append(items,
						map[string]any{
							"id": fmt.Sprintf("%s-u-%d", id, base), "seq": base, "ts": ts0,
							"role": "user", "kind": "text", "text": userText,
						},
						map[string]any{
							"id": fmt.Sprintf("%s-f-%d", id, base+5), "seq": base + 5, "ts": ts1,
							"role": "assistant", "kind": "fold",
							"fold": map[string]any{
								"items": 30, "tools": 3, "through_seq": base + 40,
								"errors": 1, "tool_names": []string{"Bash", "Edit"},
								"changes": []map[string]any{{"path": "/carpentry/bench.go"}},
							},
						},
						map[string]any{
							"id": fmt.Sprintf("%s-a-%d", id, base+45), "seq": base + 45, "ts": ts2,
							"role": "assistant", "kind": "text", "text": "Bench clamp recalibrated. " + hitPad,
						},
					)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "more_after": false})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	b.Cleanup(srv.Close)
	return srv
}

// BenchmarkSignalsRunMemory runs one equal-scale synthetic signals.Run pass
// (220 sessions via real hubapi.HTTP pagination against httptest.Server,
// ~17-18 MiB folded bytes, ~9.5 MiB dig segment bytes, Workers=4).
// Splits memory sampling at the first Model.Complete call (shared identically
// by baseline and optimized implementations with zero production hooks):
//   - gather_{vmrss,heapinuse}_MiB (signals.gather + HTTP pagination)
//   - post_gather_{vmrss,heapinuse}_MiB (ledger + screen + dig)
//   - total_vmhwm_MiB, total_{vmrss,heapinuse,alloc}_MiB
//
// Intended for explicit manual invocation with -benchtime=1x; default go test skips benchmarks.
func BenchmarkSignalsRunMemory(b *testing.B) {
	const (
		day     = "2026-08-15"
		workers = 4
	)
	dayStart := time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)
	now := time.Date(2026, 8, 16, 4, 0, 0, 0, time.UTC)

	srv := newBenchSignalsServer(b, dayStart)
	memories := make([]hubapi.MemoryFile, benchMemoryCount)
	for i := range memories {
		memories[i] = hubapi.MemoryFile{
			Name:        fmt.Sprintf("orchard-note-%03d.md", i+1),
			Description: fmt.Sprintf("Synthetic orchard bench memory note %03d", i+1),
			Created:     dayStart.Add(-24 * time.Hour),
		}
	}

	var (
		lastGather     benchSignalsStagePeak
		lastPostGather benchSignalsStagePeak
		lastTotal      benchSignalsStagePeak
		lastTotalHWM   uint64
		lastTotalAlloc uint64
		lastFoldBytes  int
		lastSegBytes   int
		lastDigs       int
	)

	runtime.GC()
	debug.FreeOSMemory()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		dir := b.TempDir()
		st := &store.State{
			Entries: map[string]*entry.Entry{},
		}
		h := &hubapi.HTTP{
			Base:   srv.URL,
			Token:  "tok-bench",
			Client: srv.Client(),
			Call: func(_ context.Context, method string, _ any, out any) error {
				if method == "assistant.memory" {
					raw, _ := json.Marshal(map[string]any{"entries": memories})
					return json.Unmarshal(raw, out)
				}
				return &hubapi.WaitingHub{Change: "H2"}
			},
		}

		var (
			mu          sync.Mutex
			phase       int32 // 0 = gather, 1 = post_gather (ledger + screen + dig)
			sawBoundary atomic.Bool
			gatherPeak  benchSignalsStagePeak
			postPeak    benchSignalsStagePeak
			totalPeak   benchSignalsStagePeak
			totalHWM    uint64
		)
		sample := func(ph int32) {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			hwm, rss := benchSignalsReadProcBytes()
			mu.Lock()
			if hwm > totalHWM {
				totalHWM = hwm
			}
			totalPeak.record(rss, ms.HeapInuse)
			if ph == 0 {
				gatherPeak.record(rss, ms.HeapInuse)
			} else {
				postPeak.record(rss, ms.HeapInuse)
			}
			mu.Unlock()
		}

		stubM := &benchSignalsModel{
			onFirstCall: func() {
				sample(0)
				sawBoundary.Store(true)
				atomic.StoreInt32(&phase, 1)
				sample(1)
			},
		}

		stopSample := make(chan struct{})
		sampleDone := make(chan struct{})
		go func() {
			defer close(sampleDone)
			tk := time.NewTicker(5 * time.Millisecond)
			defer tk.Stop()
			for {
				sample(atomic.LoadInt32(&phase))
				select {
				case <-stopSample:
					return
				case <-tk.C:
				}
			}
		}()

		var msBefore, msAfter runtime.MemStats
		runtime.ReadMemStats(&msBefore)
		sample(0)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		res, err := signals.Run(ctx, st, day, signals.Options{
			Hub:     h,
			Model:   stubM,
			Lang:    "en",
			Loc:     time.UTC,
			Now:     func() time.Time { return now },
			Dir:     dir,
			Workers: workers,
		})
		cancel()
		sample(atomic.LoadInt32(&phase))
		runtime.ReadMemStats(&msAfter)
		close(stopSample)
		<-sampleDone

		if err != nil {
			b.Fatalf("signals.Run: %v", err)
		}
		if !sawBoundary.Load() {
			b.Fatal("did not observe first Model.Complete boundary between gather and post_gather")
		}
		if res.FoldBytes < 14<<20 {
			b.Fatalf("synthetic FoldBytes = %d (< 14 MiB), corpus scale too small", res.FoldBytes)
		}
		if res.Digs < 100 || res.SegmentBytes < 6<<20 {
			b.Fatalf("synthetic digs=%d SegmentBytes=%d, want >=100 digs and >=6 MiB", res.Digs, res.SegmentBytes)
		}

		lastGather, lastPostGather, lastTotal = gatherPeak, postPeak, totalPeak
		lastTotalHWM = totalHWM
		lastTotalAlloc = msAfter.TotalAlloc - msBefore.TotalAlloc
		lastFoldBytes, lastSegBytes, lastDigs = res.FoldBytes, res.SegmentBytes, res.Digs
	}

	b.ReportMetric(benchSignalsMiB(lastGather.vmRSS), "gather_vmrss_MiB")
	b.ReportMetric(benchSignalsMiB(lastGather.heapInuse), "gather_heapinuse_MiB")
	b.ReportMetric(benchSignalsMiB(lastPostGather.vmRSS), "post_gather_vmrss_MiB")
	b.ReportMetric(benchSignalsMiB(lastPostGather.heapInuse), "post_gather_heapinuse_MiB")
	b.ReportMetric(benchSignalsMiB(lastTotalHWM), "total_vmhwm_MiB")
	b.ReportMetric(benchSignalsMiB(lastTotal.vmRSS), "total_vmrss_MiB")
	b.ReportMetric(benchSignalsMiB(lastTotal.heapInuse), "total_heapinuse_MiB")
	b.ReportMetric(benchSignalsMiB(lastTotalAlloc), "total_alloc_MiB")
	b.ReportMetric(benchSignalsMiB(uint64(lastFoldBytes)), "fold_bytes_MiB")
	b.ReportMetric(benchSignalsMiB(uint64(lastSegBytes)), "segment_bytes_MiB")
	b.ReportMetric(float64(lastDigs), "digs")
}
