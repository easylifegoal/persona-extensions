package portrait

// Pre-change baseline recording test for internal/portrait (recorded on
// unmodified origin/main before any applicability_merge changes). Pins Build,
// Normalize, and ExportView behavior including guardrail OriginSpace handling.
// Synthetic English fixtures only, zero real model calls.

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

type portraitMergeBaselineSnapshot struct {
	Sections   []DimensionSection       `json:"sections"`
	ExportView entry.PortraitExportView `json:"export_view"`
}

func emitOrCompareBaselineGolden(t *testing.T, tag, relPath string, got []byte) {
	t.Helper()
	want, err := os.ReadFile(relPath)
	if err == nil {
		if string(want) != string(got) {
			t.Fatalf("%s baseline mismatch (got %d bytes, want %d bytes)", tag, len(got), len(want))
		}
		return
	}
	if !os.IsNotExist(err) {
		t.Fatalf("read golden %s: %v", relPath, err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(got)
	_ = gz.Close()
	enc := base64.StdEncoding.EncodeToString(buf.Bytes())
	const chunkSize = 420
	total := (len(enc) + chunkSize - 1) / chunkSize
	for i := 0; i < total; i++ {
		start := i * chunkSize
		end := min(start+chunkSize, len(enc))
		part := enc[start:end]
		idx := i
		t.Run(fmt.Sprintf("chunk_%02d", idx), func(t *testing.T) {
			t.Fatalf("GOLDREC|%s|%02d|%02d|%s", tag, idx, total, part)
		})
	}
}

func TestApplicabilityMergePortraitBaselineGolden(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := &store.State{
		Entries: map[string]*entry.Entry{
			"pt-guard-1": {
				ID: "pt-guard-1", Facet: entry.Persona, Grain: entry.Class, Type: "boundary",
				Text:            "Do not bring unrelated side topics into technical architecture discussions.",
				Status:          entry.Stable,
				Origin:          entry.SelfReport,
				GuardrailExempt: true,
				OriginSpace:     "synth-life",
				Count:           2,
				First:           "2026-11-10",
				Last:            "2026-12-01",
				Evidence: []entry.Evidence{{
					Source: entry.SrcAssistant, Ref: "chats/pt-1", Day: "2026-12-01",
					Who: entry.WhoSelf, Role: "user", Authority: entry.AuthDirectSelfStatement,
					Space: "synth-life",
					Quote: "Keep unrelated side topics out of technical architecture discussions.",
				}},
			},
			"pt-gen-1": {
				ID: "pt-gen-1", Facet: entry.Persona, Grain: entry.Class, Type: "thinking",
				Text:   "Prefers evaluating primary evidence before adopting third-party summaries.",
				Status: entry.Stable, Origin: entry.SelfReport,
				Count: 2, First: "2026-11-12", Last: "2026-12-02",
				Evidence: []entry.Evidence{{
					Source: entry.SrcAssistant, Ref: "chats/pt-2", Day: "2026-12-02",
					Who: entry.WhoSelf, Role: "user", Authority: entry.AuthDirectSelfStatement,
					Quote: "Always verify primary evidence before trusting summaries.",
				}},
			},
			"pt-sens-1": {
				ID: "pt-sens-1", Facet: entry.Persona, Grain: entry.Class, Type: "health",
				Text:        "Maintains a consistent evening sleep schedule.",
				Status:      entry.Stable,
				Origin:      entry.Behavior,
				OriginSpace: "synth-health",
				Categories:  []entry.Category{{Name: entry.CatHealth, By: entry.ByUser}},
				Count:       2,
				First:       "2026-11-15",
				Last:        "2026-12-03",
				Evidence: []entry.Evidence{{
					Source: entry.SrcAssistant, Ref: "chats/pt-3", Day: "2026-12-03",
					Who: entry.WhoSelf, Role: "user", Space: "synth-health",
					Quote: "I keep a fixed evening sleep schedule.",
				}},
			},
		},
	}

	ledgerItems := []entry.ResidentLedgerItem{{
		ID: "lg-synth-1", Kind: entry.LedgerKindGuardrail, Status: entry.LedgerStatusActive,
		Text: "Keep lifestyle reminders out of engineering reviews.", GuardrailExempt: true,
		OriginSpace: "synth-life", EvidenceCount: 2, LastEvidenceAt: "2026-12-04",
		CoveredIDs: []string{"pt-guard-1"},
	}}

	p := Build(st, BuildOptions{
		Now:         fixedNow,
		Lang:        "en",
		DataThrough: "2026-12-06",
		LedgerItems: ledgerItems,
	})
	p.Normalize()

	snap := portraitMergeBaselineSnapshot{
		Sections:   p.Sections,
		ExportView: p.ExportView(),
	}

	got, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	emitOrCompareBaselineGolden(t, "portrait", filepath.Join("testdata", "applicability_merge_portrait_baseline.json"), got)
}
