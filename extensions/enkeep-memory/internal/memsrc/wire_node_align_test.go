package memsrc

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestAlignWireWhereDeterministicFourKindsAndCoarsening(t *testing.T) {
	now := "2026-08-15"
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{
			{ID: "orchard-alpha", Name: "Orchard Alpha", Aliases: []string{"North Orchard", "shared-alias"}, Dirs: []string{"mac-north:/work/trees/orchard-wt/", "mac-north:/work/common-dir"}},
			{ID: "bakery-north", Name: "Bakery North", Aliases: []string{"Sourdough Loft", "shared-alias"}, Dirs: []string{"mac-south:/work/shops/bakery-wt", "mac-south:/other/common-dir"}},
			{ID: "Orchard / North@V2+#1", Name: "Punctuated Orchard", Dirs: []string{"/work/punct-plot"}},
		},
		nil,
		map[string]WireSessionPlace{
			"mac-north/sess-exact":  {Found: true, Space: "botanical", Project: "orchard-alpha"},
			"mac-north/sess-todo":   {Found: true, Space: "botanical", Project: "orchard-alpha", TodoID: "todo-prune-09"},
			"mac-north/sess-unseen": {Found: false},
			"mac-north/sess-cwd":    {Found: false, Project: "bakery-north"},
			"mac-north/sess-a":      {Found: true, Project: "orchard-alpha"},
			"mac-north/sess-b":      {Found: true, Project: "bakery-north"},
		},
		map[string]WireConversationPlace{
			"conv-leader-1": {Space: "", Project: "orchard-alpha"},
			"a1b2c3d4":      {Space: "botanical", Project: "orchard-alpha"},
		},
	)

	// 1. System & space alignment (preserving main conversation {system:persona},
	// explicit {space:main}, and exact ID casing without trimming or lowercasing).
	t.Run("system_and_space", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-sys-space", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeUnstated,
				Places:   []settle.WirePlace{{Kind: settle.WirePlaceSystem, ID: "persona"}},
				Excluded: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: "main"}, {Kind: settle.WirePlaceSpace, ID: "Botanical"}},
			},
			Who:  settle.WireWho{Mode: settle.WireModeUnstated},
			When: settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || res.Degraded || res.Where == nil {
			t.Fatalf("unexpected res=%+v audit=%+v", res, audit)
		}
		gotJSON, _ := json.Marshal(res.Where)
		wantJSON := `{"mode":"unstated","places":[{"kind":"system","id":"persona"}],"excluded":[{"kind":"space","id":"main"},{"kind":"space","id":"Botanical"}]}`
		if string(gotJSON) != wantJSON {
			t.Fatalf("where = %s, want %s", string(gotJSON), wantJSON)
		}
		if audit.AlignedExact != 1 || audit.AlignedCoarsened != 0 || audit.AlignedDegraded != 0 || audit.AlignedNoSend != 0 {
			t.Fatalf("audit = %+v, want AlignedExact=1", audit)
		}
	})

	// 1b. Opaque place IDs match Hub's MemoryPlaceID rule verbatim: 1..128 raw
	// runes, at least one non-whitespace rune, and no Unicode control chars.
	// Leading/trailing whitespace passes and is emitted verbatim without
	// trimming, lowercasing, or whitespace collapsing (the hub's placeCoord
	// owns normalization).
	t.Run("opaque_place_ids_outer_whitespace_verbatim_and_raw_bounds", func(t *testing.T) {
		t.Run("space_outer_whitespace_emitted_verbatim", func(t *testing.T) {
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-ws-space", settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:     settle.WireModeLimited,
					Places:   []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: "  Botanical "}},
					Excluded: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: "  main  "}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if res.NoSend || res.Degraded || res.Where == nil {
				t.Fatalf("expected outer-whitespace space IDs to pass verbatim, got res=%+v audit=%+v", res, audit)
			}
			gotJSON, _ := json.Marshal(res.Where)
			wantJSON := `{"mode":"limited","places":[{"kind":"space","id":"  Botanical "}],"excluded":[{"kind":"space","id":"  main  "}]}`
			if string(gotJSON) != wantJSON {
				t.Fatalf("where = %s, want %s", string(gotJSON), wantJSON)
			}
			if audit.AlignedExact != 1 || audit.AlignedDegraded != 0 {
				t.Fatalf("audit = %+v, want AlignedExact=1 AlignedDegraded=0", audit)
			}
		})

		t.Run("task_conv_outer_whitespace_after_prefix_emitted_verbatim", func(t *testing.T) {
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-ws-task", settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:   settle.WireModeLimited,
					Places: []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: "chats/persona-  conv-orchard-12 "}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if res.NoSend || res.Degraded || res.Where == nil || len(res.Where.Places) != 1 {
				t.Fatalf("res=%+v audit=%+v want verbatim bare conv id", res, audit)
			}
			if res.Where.Places[0].ID != "  conv-orchard-12 " {
				t.Fatalf("task id = %q, want %q verbatim", res.Where.Places[0].ID, "  conv-orchard-12 ")
			}
		})

		t.Run("project_outer_whitespace_kb_slug_emitted_verbatim", func(t *testing.T) {
			wsIdx := BuildWirePlaceIndex(
				[]entry.KBProject{{ID: "  Orchard / North@A+#1  ", Name: "Orchard North"}},
				nil, nil, nil,
			)
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-ws-proj", settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:   settle.WireModeLimited,
					Places: []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "  Orchard / North@A+#1  "}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: wsIdx}, &audit)
			if res.NoSend || res.Degraded || res.Where == nil || len(res.Where.Places) != 1 {
				t.Fatalf("res=%+v audit=%+v want verbatim outer-whitespace project slug", res, audit)
			}
			if res.Where.Places[0].ID != "  Orchard / North@A+#1  " {
				t.Fatalf("project id = %q, want %q verbatim", res.Where.Places[0].ID, "  Orchard / North@A+#1  ")
			}
		})

		t.Run("raw_129_runes_with_outer_spaces_rejected_before_trim", func(t *testing.T) {
			raw129 := "  " + strings.Repeat("a", 125) + "  " // 129 raw runes; would be 125 if trimmed
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-raw129", settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:   settle.WireModeLimited,
					Places: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: raw129}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if res.NoSend || !res.Degraded || res.Where == nil || res.Where.Mode != settle.WireModeUnstated || len(res.Where.Places) != 0 {
				t.Fatalf("129-rune raw id with outer spaces must fail pre-check, got res=%+v", res)
			}
			if audit.DegradedReasons[WireDegradeInvalidOtherPlaceID] != 1 {
				t.Fatalf("DegradedReasons=%+v want %s=1", audit.DegradedReasons, WireDegradeInvalidOtherPlaceID)
			}
		})

		t.Run("user_excluded_whitespace_only_and_control_char_no_send", func(t *testing.T) {
			for _, badID := range []string{"   ", "  bad\nid  "} {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-bad-user-excl", settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:     settle.WireModeUnstated,
						Excluded: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: badID}},
					},
					Who:  settle.WireWho{Mode: settle.WireModeUnstated},
					When: settle.WireWhen{Mode: settle.WireModeUnstated},
				}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
				if !res.NoSend {
					t.Fatalf("badID=%q: expected NoSend for invalid user-grade exclusion, got %+v", badID, res)
				}
				if audit.NoSendReasons[WireNoSendExcludedWhereBounds] != 1 || !slices.Equal(audit.NoSendIDs, []string{"e-bad-user-excl"}) {
					t.Fatalf("badID=%q: audit=%+v want excluded_where_bounds=1", badID, audit)
				}
			}
		})

		t.Run("reading_excluded_whitespace_only_widens", func(t *testing.T) {
			badRead := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "   "}
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-ws-read-excl", settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:     settle.WireModeUnstated,
					Excluded: []settle.WirePlace{badRead},
				},
				ReadingExcluded: []settle.WirePlace{badRead},
				Who:             settle.WireWho{Mode: settle.WireModeUnstated},
				When:            settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if res.NoSend || !res.Degraded || res.Where == nil || len(res.Where.Excluded) != 0 {
				t.Fatalf("expected reading-grade whitespace-only exclusion dropped, got res=%+v", res)
			}
			if audit.DegradedReasons[WireDegradeReadingExclusionBoundsDropped] != 1 {
				t.Fatalf("DegradedReasons=%+v want %s=1", audit.DegradedReasons, WireDegradeReadingExclusionBoundsDropped)
			}
		})
	})

	// 2. All 4 task kinds: chats/persona-, todos/, agents/ (exact vs coarsened vs unfound), external & non-session.
	t.Run("task_kinds", func(t *testing.T) {
		cases := []struct {
			name          string
			rawTaskID     string
			wantMode      string
			wantID        string
			wantExact     int
			wantCoarsened int
			wantDegraded  int
			wantReason    string
		}{
			{
				name:      "persona_chat_bare_id",
				rawTaskID: "chats/persona-conv-orchard-12",
				wantMode:  settle.WireModeLimited,
				wantID:    "conv-orchard-12",
				wantExact: 1,
			},
			{
				name:      "offline_8hex_present_in_index",
				rawTaskID: "chats/persona-a1b2c3d4",
				wantMode:  settle.WireModeLimited,
				wantID:    "a1b2c3d4",
				wantExact: 1,
			},
			{
				name:         "offline_8hex_missing_unaligned",
				rawTaskID:    "chats/persona-deadbeef",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
				wantReason:   WireDegradeUnalignedTask,
			},
			{
				name:      "todo_bare_id",
				rawTaskID: "todos/todo-prune-09",
				wantMode:  settle.WireModeLimited,
				wantID:    "todo-prune-09",
				wantExact: 1,
			},
			{
				name:      "agent_session_exact",
				rawTaskID: "agents/mac-north/sess-exact",
				wantMode:  settle.WireModeLimited,
				wantID:    "sess-exact",
				wantExact: 1,
			},
			{
				name:          "agent_session_coarsened_to_todo",
				rawTaskID:     "agents/mac-north/sess-todo",
				wantMode:      settle.WireModeLimited,
				wantID:        "todo-prune-09",
				wantCoarsened: 1,
			},
			{
				name:         "agent_session_not_found_unaligned",
				rawTaskID:    "agents/mac-north/sess-unseen",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
				wantReason:   WireDegradeUnalignedTask,
			},
			{
				name:         "external_chat_unaligned",
				rawTaskID:    "chats/im-group-77",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
				wantReason:   WireDegradeUnalignedTask,
			},
			{
				name:         "non_session_asks_unaligned",
				rawTaskID:    "asks/2026-08-10",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
				wantReason:   WireDegradeUnalignedTask,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-task-"+tc.name, settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:   settle.WireModeLimited,
						Places: []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: tc.rawTaskID}},
					},
					Who:  settle.WireWho{Mode: settle.WireModeUnstated},
					When: settle.WireWhen{Mode: settle.WireModeUnstated},
				}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
				if res.NoSend || res.Where == nil || res.Where.Mode != tc.wantMode {
					t.Fatalf("res=%+v want mode=%s", res, tc.wantMode)
				}
				if tc.wantMode == settle.WireModeLimited {
					if len(res.Where.Places) != 1 || res.Where.Places[0].ID != tc.wantID {
						t.Fatalf("places = %+v, want [%s]", res.Where.Places, tc.wantID)
					}
					if len(audit.DegradedReasons) != 0 {
						t.Fatalf("DegradedReasons = %+v, want empty on exact/coarsened alignment", audit.DegradedReasons)
					}
				} else {
					if len(res.Where.Places) != 0 {
						t.Fatalf("places = %+v, want empty on degraded unstated", res.Where.Places)
					}
					if audit.DegradedReasons[tc.wantReason] != 1 {
						t.Fatalf("DegradedReasons=%+v want %s=1", audit.DegradedReasons, tc.wantReason)
					}
				}
				if audit.AlignedExact != tc.wantExact || audit.AlignedCoarsened != tc.wantCoarsened || audit.AlignedDegraded != tc.wantDegraded {
					t.Fatalf("audit=%+v want exact=%d coarsened=%d degraded=%d", audit, tc.wantExact, tc.wantCoarsened, tc.wantDegraded)
				}
			})
		}
	})

	// 3. Project 2-tier resolution: session evidence, leader conv evidence, conflict,
	// KB exact keys (ID/Name/Aliases/Dirs/basename), poisoned ambiguity, and no substring.
	t.Run("project_two_tier_and_poisoning", func(t *testing.T) {
		eSessionDir := &entry.Entry{
			ID: "e-proj-sess",
			Evidence: []entry.Evidence{{
				Source: entry.SrcAgent, Ref: "agents/mac-north/sess-exact", Day: "2026-08-10", Workspace: "local-wt-1",
			}},
		}
		eLeaderConv := &entry.Entry{
			ID: "e-proj-leader",
			Evidence: []entry.Evidence{{
				Source: entry.SrcAssistant, Ref: "chats/persona-conv-leader-1", Day: "2026-08-10", Workspace: "leader-work",
			}},
		}
		eConflict := &entry.Entry{
			ID: "e-proj-conflict",
			Evidence: []entry.Evidence{
				{Source: entry.SrcAgent, Ref: "agents/mac-north/sess-a", Day: "2026-08-10", Workspace: "shared-wt"},
				{Source: entry.SrcAgent, Ref: "agents/mac-north/sess-b", Day: "2026-08-11", Workspace: "shared-wt"},
			},
		}
		eCwdFallback := &entry.Entry{
			ID: "e-proj-cwd",
			Evidence: []entry.Evidence{{
				Source: entry.SrcAgent, Ref: "agents/mac-north/sess-cwd", Day: "2026-08-10", Workspace: "expired-wt",
			}},
		}

		cases := []struct {
			name          string
			rawProjectID  string
			backing       []*entry.Entry
			wantMode      string
			wantSlug      string
			wantExact     int
			wantCoarsened int
			wantDegraded  int
		}{
			{
				name:          "tier1_session_worktree_coarsened",
				rawProjectID:  "local-wt-1",
				backing:       []*entry.Entry{eSessionDir},
				wantMode:      settle.WireModeLimited,
				wantSlug:      "orchard-alpha",
				wantCoarsened: 1,
			},
			{
				name:          "tier1_leader_conversation_project",
				rawProjectID:  "leader-work",
				backing:       []*entry.Entry{eLeaderConv},
				wantMode:      settle.WireModeLimited,
				wantSlug:      "orchard-alpha",
				wantCoarsened: 1,
			},
			{
				name:          "tier1_unfound_session_with_cwd_project",
				rawProjectID:  "expired-wt",
				backing:       []*entry.Entry{eCwdFallback},
				wantMode:      settle.WireModeLimited,
				wantSlug:      "bakery-north",
				wantCoarsened: 1,
			},
			{
				name:         "tier1_multi_evidence_conflict_unaligned",
				rawProjectID: "shared-wt",
				backing:      []*entry.Entry{eConflict},
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
			},
			{
				name:         "tier2_exact_slug",
				rawProjectID: "orchard-alpha",
				wantMode:     settle.WireModeLimited,
				wantSlug:     "orchard-alpha",
				wantExact:    1,
			},
			{
				name:          "tier2_alias_coarsened",
				rawProjectID:  "North Orchard",
				wantMode:      settle.WireModeLimited,
				wantSlug:      "orchard-alpha",
				wantCoarsened: 1,
			},
			{
				name:          "tier2_dir_full_path_coarsened",
				rawProjectID:  "/work/trees/orchard-wt",
				wantMode:      settle.WireModeLimited,
				wantSlug:      "orchard-alpha",
				wantCoarsened: 1,
			},
			{
				name:          "tier2_dir_unique_basename_coarsened",
				rawProjectID:  "bakery-wt",
				wantMode:      settle.WireModeLimited,
				wantSlug:      "bakery-north",
				wantCoarsened: 1,
			},
			{
				name:          "tier2_mixed_case_punctuated_slug_preserved_verbatim",
				rawProjectID:  "punct-plot",
				wantMode:      settle.WireModeLimited,
				wantSlug:      "Orchard / North@V2+#1",
				wantCoarsened: 1,
			},
			{
				name:         "tier2_poisoned_shared_alias_unaligned",
				rawProjectID: "shared-alias",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
			},
			{
				name:         "tier2_poisoned_shared_dir_basename_unaligned",
				rawProjectID: "common-dir",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
			},
			{
				name:         "tier2_partial_substring_rejected",
				rawProjectID: "orchard",
				wantMode:     settle.WireModeUnstated,
				wantDegraded: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-proj-"+tc.name, settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:   settle.WireModeLimited,
						Places: []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: tc.rawProjectID}},
					},
					Who:  settle.WireWho{Mode: settle.WireModeUnstated},
					When: settle.WireWhen{Mode: settle.WireModeUnstated},
				}, tc.backing, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
				if res.NoSend || res.Where == nil || res.Where.Mode != tc.wantMode {
					t.Fatalf("res=%+v want mode=%s", res, tc.wantMode)
				}
				if tc.wantMode == settle.WireModeLimited {
					if len(res.Where.Places) != 1 || res.Where.Places[0].ID != tc.wantSlug {
						t.Fatalf("places=%+v want [%s]", res.Where.Places, tc.wantSlug)
					}
				} else {
					if len(res.Where.Places) != 0 {
						t.Fatalf("places=%+v want empty on degraded unstated", res.Where.Places)
					}
					if audit.DegradedReasons[WireDegradeUnalignedProject] != 1 {
						t.Fatalf("DegradedReasons=%+v want %s=1", audit.DegradedReasons, WireDegradeUnalignedProject)
					}
				}
				if audit.AlignedExact != tc.wantExact || audit.AlignedCoarsened != tc.wantCoarsened || audit.AlignedDegraded != tc.wantDegraded {
					t.Fatalf("audit=%+v want exact=%d coarsened=%d degraded=%d", audit, tc.wantExact, tc.wantCoarsened, tc.wantDegraded)
				}
			})
		}
	})
}

func TestResolveWireWhereIssueGradeSeparationAllSixUnalignedCases(t *testing.T) {
	now := "2026-08-15"
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}},
		nil, nil, nil,
	)

	// 1a. limited positive place unaligned + ONLY reading-grade exclusion -> widens to bare unstated, emits!
	t.Run("limited_unaligned_with_reading_only_exclusion_widens_and_emits", func(t *testing.T) {
		var audit WireApplicabilityAudit
		excl := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		res := finalizeFoldedWireWithContext("e-lim-reading-excl", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeLimited,
				Places:   []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "unmapped-shed"}},
				Excluded: []settle.WirePlace{excl},
			},
			ReadingExcluded: []settle.WirePlace{excl},
			Who:             settle.WireWho{Mode: settle.WireModeUnstated},
			When:            settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || !res.Degraded || res.Where == nil || res.Where.Mode != settle.WireModeUnstated || len(res.Where.Excluded) != 0 {
			t.Fatalf("expected bare unstated emission, got res=%+v audit=%+v", res, audit)
		}
		if audit.AlignedDegraded != 1 || audit.AlignedNoSend != 0 || audit.DegradedReasons[WireDegradeUnalignedProject] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	// 1b. limited positive place unaligned + USER-GRADE exclusion -> whole-entry NoSend (never breaks user-said).
	t.Run("limited_unaligned_with_user_exclusion_omits_whole_entry", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-lim-user-excl", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeLimited,
				Places:   []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "unmapped-shed"}},
				Excluded: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: "botanical"}},
			},
			Who:  settle.WireWho{Mode: settle.WireModeUnstated},
			When: settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if !res.NoSend || res.Where != nil {
			t.Fatalf("expected whole-entry NoSend, got res=%+v", res)
		}
		if audit.AlignedNoSend != 1 || !reflect.DeepEqual(audit.AlignedNoSendIDs, []string{"e-lim-user-excl"}) ||
			audit.NoSend != 1 || !reflect.DeepEqual(audit.NoSendIDs, []string{"e-lim-user-excl"}) {
			t.Fatalf("audit = %+v, want AlignedNoSend=1 + ID", audit)
		}
	})

	// 2. unstated provenance places unaligned -> preserved as-is, NOT degraded, NOT error.
	t.Run("unstated_provenance_unaligned_retained_without_degrade", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-prov-unaligned", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:   settle.WireModeUnstated,
				Places: []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: "asks/2026-08-10"}},
			},
			Who:  settle.WireWho{Mode: settle.WireModeUnstated},
			When: settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || res.Degraded || res.Where == nil || len(res.Where.Places) != 1 || res.Where.Places[0].ID != "asks/2026-08-10" {
			t.Fatalf("unstated provenance must be retained without degrade, got res=%+v audit=%+v", res, audit)
		}
		if audit.AlignedExact != 1 || audit.AlignedDegraded != 0 || audit.DegradedEntries != 0 {
			t.Fatalf("audit = %+v, want AlignedExact=1 Degraded=0", audit)
		}
	})

	// 3. Excluded USER-GRADE unaligned -> whole-entry NoSend (unaligned_user_exclusion, ID only).
	t.Run("excluded_user_grade_unaligned_omits_whole_entry", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-excl-user-unaligned", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeAny,
				Excluded: []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "unmapped-barn"}},
			},
			Who:  settle.WireWho{Mode: settle.WireModeUnstated},
			When: settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if !res.NoSend || audit.NoSend != 1 || audit.AlignedNoSend != 1 ||
			audit.NoSendReasons[WireNoSendUnalignedUserExclusion] != 1 ||
			!reflect.DeepEqual(audit.AlignedNoSendIDs, []string{"e-excl-user-unaligned"}) {
			t.Fatalf("user-grade unaligned exclusion must NoSend, got res=%+v audit=%+v", res, audit)
		}
	})

	// 4. Excluded READING-GRADE unaligned -> drop exclusion + orphaned reincluded, keep valid Places & emit!
	t.Run("excluded_reading_grade_unaligned_drops_with_orphan_cleanup", func(t *testing.T) {
		var audit WireApplicabilityAudit
		badReadExcl := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "unmapped-barn"}
		orphanReinc := settle.WirePlace{Kind: settle.WirePlaceTask, ID: "todos/todo-01"}
		res := finalizeFoldedWireWithContext("e-excl-read-unaligned", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeLimited,
				Places:     []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "orchard-alpha"}},
				Excluded:   []settle.WirePlace{badReadExcl},
				Reincluded: []settle.WirePlace{orphanReinc},
			},
			ReadingExcluded:   []settle.WirePlace{badReadExcl},
			ReadingReincluded: []settle.WirePlace{orphanReinc},
			ReincludedParents: []settle.WireReincludeParent{{Node: orphanReinc, Excluded: []settle.WirePlace{badReadExcl}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || !res.Degraded || res.Where == nil {
			t.Fatalf("expected emission with dropped reading exclusion, got res=%+v audit=%+v", res, audit)
		}
		if res.Where.Mode != settle.WireModeLimited || len(res.Where.Places) != 1 || res.Where.Places[0].ID != "orchard-alpha" ||
			len(res.Where.Excluded) != 0 || len(res.Where.Reincluded) != 0 {
			t.Fatalf("expected valid limited places with zero orphan reincluded, got %+v", res.Where)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeUnalignedReadingExclusionDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	// 5. Reincluded USER-GRADE unaligned -> whole-entry NoSend (unaligned_user_reincluded, ID only).
	t.Run("reincluded_user_grade_unaligned_omits_whole_entry", func(t *testing.T) {
		var audit WireApplicabilityAudit
		parentExcl := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		badUserReinc := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "unmapped-greenhouse"}
		res := finalizeFoldedWireWithContext("e-reinc-user-unaligned", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{parentExcl},
				Reincluded: []settle.WirePlace{badUserReinc},
			},
			ReincludedParents: []settle.WireReincludeParent{{Node: badUserReinc, Excluded: []settle.WirePlace{parentExcl}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if !res.NoSend || audit.NoSend != 1 || audit.AlignedNoSend != 1 ||
			audit.NoSendReasons[WireNoSendUnalignedUserReincluded] != 1 ||
			!reflect.DeepEqual(audit.AlignedNoSendIDs, []string{"e-reinc-user-unaligned"}) {
			t.Fatalf("user-grade unaligned reincluded must NoSend, got res=%+v audit=%+v", res, audit)
		}
	})

	// 6a. Reincluded READING-GRADE unaligned with ALL reading-grade parents -> drop BOTH (widen!).
	t.Run("reincluded_reading_unaligned_reading_parent_drops_both", func(t *testing.T) {
		var audit WireApplicabilityAudit
		parentRead := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		badReadReinc := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "unmapped-greenhouse"}
		res := finalizeFoldedWireWithContext("e-reinc-read-read-parent", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{parentRead},
				Reincluded: []settle.WirePlace{badReadReinc},
			},
			ReadingExcluded:   []settle.WirePlace{parentRead},
			ReadingReincluded: []settle.WirePlace{badReadReinc},
			ReincludedParents: []settle.WireReincludeParent{{Node: badReadReinc, Excluded: []settle.WirePlace{parentRead}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || !res.Degraded || res.Where == nil || len(res.Where.Excluded) != 0 || len(res.Where.Reincluded) != 0 {
			t.Fatalf("expected both reading parent & reincluded dropped, got res=%+v audit=%+v", res, audit)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeUnalignedReadingReincludedDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	// 6b. Reincluded READING-GRADE unaligned with USER-GRADE parent -> drop ONLY reincluded, KEEP user parent!
	t.Run("reincluded_reading_unaligned_user_parent_keeps_user_exclusion", func(t *testing.T) {
		var audit WireApplicabilityAudit
		parentUser := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		badReadReinc := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "unmapped-greenhouse"}
		res := finalizeFoldedWireWithContext("e-reinc-read-user-parent", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{parentUser},
				Reincluded: []settle.WirePlace{badReadReinc},
			},
			ReadingReincluded: []settle.WirePlace{badReadReinc},
			ReincludedParents: []settle.WireReincludeParent{{Node: badReadReinc, Excluded: []settle.WirePlace{parentUser}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || !res.Degraded || res.Where == nil ||
			len(res.Where.Excluded) != 1 || res.Where.Excluded[0].ID != "botanical" ||
			len(res.Where.Reincluded) != 0 {
			t.Fatalf("expected user parent kept and reading reincluded dropped, got res=%+v audit=%+v", res, audit)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeUnalignedReadingReincludedDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})
}

func TestResolveWireWhereIssueManyToOneAndFourCrossSetCollisions(t *testing.T) {
	now := "2026-08-15"
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha", Aliases: []string{"North Orchard"}}},
		map[string][]string{"orchard-alpha": {"/work/orchard-wt"}},
		nil, nil,
	)

	// Same-set dedup merges two distinct nodes -> AlignedCoarsened=1; user + reading merge inherits user-grade.
	t.Run("same_set_merge_coarsened_and_inherits_user_grade", func(t *testing.T) {
		nUser := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "North Orchard"}
		nRead := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "orchard-wt"}
		rRead := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "orchard-alpha"}
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-merge-inherit", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{nRead, nUser},
				Reincluded: []settle.WirePlace{rRead},
			},
			ReadingExcluded:   []settle.WirePlace{nRead},
			ReadingReincluded: []settle.WirePlace{rRead},
			ReincludedParents: []settle.WireReincludeParent{{Node: rRead, Excluded: []settle.WirePlace{nRead, nUser}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		// Because merged Excluded inherited USER-GRADE from nUser, colliding reading-grade
		// rRead is dropped while Excluded=[orchard-alpha] is preserved!
		if res.NoSend || res.Where == nil || len(res.Where.Excluded) != 1 || res.Where.Excluded[0].ID != "orchard-alpha" || len(res.Where.Reincluded) != 0 {
			t.Fatalf("merged user-grade Excluded must win over reading Reincluded, got res=%+v audit=%+v", res, audit)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeAlignCollisionReadingDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	// All 4 cross-set collision combinations (Excluded X x Reincluded R mapped to same orchard-alpha):
	xNode := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "North Orchard"}
	rNode := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "orchard-wt"}

	t.Run("collision_user_x_user_omits_whole_entry", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-col-uu", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{xNode},
				Reincluded: []settle.WirePlace{rNode},
			},
			ReincludedParents: []settle.WireReincludeParent{{Node: rNode, Excluded: []settle.WirePlace{xNode}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if !res.NoSend || audit.AlignedNoSend != 1 || audit.NoSendReasons[WireNoSendAlignCollisionUser] != 1 ||
			!reflect.DeepEqual(audit.AlignedNoSendIDs, []string{"e-col-uu"}) {
			t.Fatalf("user x user collision must NoSend, got res=%+v audit=%+v", res, audit)
		}
	})

	t.Run("collision_user_x_reading_keeps_user_exclusion", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-col-ur", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{xNode},
				Reincluded: []settle.WirePlace{rNode},
			},
			ReadingReincluded: []settle.WirePlace{rNode},
			ReincludedParents: []settle.WireReincludeParent{{Node: rNode, Excluded: []settle.WirePlace{xNode}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || res.Where == nil || len(res.Where.Excluded) != 1 || res.Where.Excluded[0].ID != "orchard-alpha" || len(res.Where.Reincluded) != 0 {
			t.Fatalf("user x reading must keep user X and drop R, got res=%+v", res)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeAlignCollisionReadingDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	t.Run("collision_reading_x_user_drops_reading_exclusion_and_orphan_r", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-col-ru", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{xNode},
				Reincluded: []settle.WirePlace{rNode},
			},
			ReadingExcluded:   []settle.WirePlace{xNode},
			ReincludedParents: []settle.WireReincludeParent{{Node: rNode, Excluded: []settle.WirePlace{xNode}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || res.Where == nil || len(res.Where.Excluded) != 0 || len(res.Where.Reincluded) != 0 {
			t.Fatalf("reading x user must drop reading X and orphan R, got res=%+v", res)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeAlignCollisionReadingDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	t.Run("collision_reading_x_reading_drops_both", func(t *testing.T) {
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-col-rr", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:       settle.WireModeAny,
				Excluded:   []settle.WirePlace{xNode},
				Reincluded: []settle.WirePlace{rNode},
			},
			ReadingExcluded:   []settle.WirePlace{xNode},
			ReadingReincluded: []settle.WirePlace{rNode},
			ReincludedParents: []settle.WireReincludeParent{{Node: rNode, Excluded: []settle.WirePlace{xNode}}},
			Who:               settle.WireWho{Mode: settle.WireModeUnstated},
			When:              settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
		if res.NoSend || res.Where == nil || len(res.Where.Excluded) != 0 || len(res.Where.Reincluded) != 0 {
			t.Fatalf("reading x reading must drop both, got res=%+v", res)
		}
		if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeAlignCollisionReadingDropped] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})
}

func TestResolveWireWhereIssuePreCheckAndDroppedExclusionsByGrade(t *testing.T) {
	now := "2026-08-15"

	makeGlobal := func(id string) *entry.Entry {
		e := synthWireEntry(id, "Dry lavender bundles upside down under attic rafters", entry.ScopeGlobal, "", []entry.Evidence{{
			Source: entry.SrcAbout, Ref: "about/" + id, Day: "2026-08-01",
		}})
		e.Origin = entry.SelfReport
		return e
	}

	// 1. Hub pre-check bad node in Excluded: reading-grade drops ONLY bad node & preserves valid user sibling;
	// user-grade omits whole entry (proving pre-check shares resolveWireWhereIssue grade rules).
	t.Run("precheck_bad_excluded_reading_drops_while_user_omits", func(t *testing.T) {
		badRead := settle.WirePlace{Kind: settle.WirePlaceProject, ID: "bad\x07ctrl"}
		goodUser := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		var auditRead WireApplicabilityAudit
		resRead := finalizeFoldedWireWithContext("e-pre-read", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeAny,
				Excluded: []settle.WirePlace{badRead, goodUser},
			},
			ReadingExcluded: []settle.WirePlace{badRead},
			Who:             settle.WireWho{Mode: settle.WireModeUnstated},
			When:            settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now}, &auditRead)
		if resRead.NoSend || !resRead.Degraded || resRead.Where == nil ||
			len(resRead.Where.Excluded) != 1 || resRead.Where.Excluded[0].ID != "botanical" {
			t.Fatalf("reading-grade precheck failure must drop only bad node and keep good user sibling, got res=%+v audit=%+v", resRead, auditRead)
		}
		if auditRead.DegradedReasons[WireDegradeReadingExclusionBoundsDropped] != 1 {
			t.Fatalf("auditRead = %+v", auditRead)
		}

		var auditUser WireApplicabilityAudit
		resUser := finalizeFoldedWireWithContext("e-pre-user", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeAny,
				Excluded: []settle.WirePlace{badRead, goodUser},
			},
			Who:  settle.WireWho{Mode: settle.WireModeUnstated},
			When: settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now}, &auditUser)
		if !resUser.NoSend || auditUser.NoSendReasons[WireNoSendExcludedWhereBounds] != 1 {
			t.Fatalf("user-grade precheck failure must NoSend, got res=%+v audit=%+v", resUser, auditUser)
		}
	})

	// 2. system_mapping_mismatch with ONLY reading-grade exclusion -> degrades to bare unstated & emits!
	t.Run("system_mismatch_with_reading_only_exclusion_degrades_and_emits", func(t *testing.T) {
		exclRead := settle.WirePlace{Kind: settle.WirePlaceSpace, ID: "botanical"}
		var audit WireApplicabilityAudit
		res := finalizeFoldedWireWithContext("e-sys-read-excl", settle.WireApplicability{
			Where: settle.WireWhere{
				Mode:     settle.WireModeAny,
				Excluded: []settle.WirePlace{exclRead},
			},
			ReadingExcluded: []settle.WirePlace{exclRead},
			Who:             settle.WireWho{Mode: settle.WireModeUnstated},
			When:            settle.WireWhen{Mode: settle.WireModeUnstated},
		}, nil, false, WireFoldOptions{Now: now, ExpectedHubSystemID: "other-hub"}, &audit)
		if res.NoSend || !res.Degraded || res.Where == nil || res.Where.Mode != settle.WireModeUnstated || len(res.Where.Excluded) != 0 {
			t.Fatalf("system mismatch with reading-only exclusion must degrade to unstated, got res=%+v audit=%+v", res, audit)
		}
		if audit.SystemMappingMismatch != 1 || audit.DegradedReasons[WireDegradeSystemMapping] != 1 {
			t.Fatalf("audit = %+v", audit)
		}
	})

	// 3. FoldInexactExclusionDrop (exclusion_not_expressible under HubReincluded=false):
	//    - purely reading-grade -> widens and emits!
	//    - user-grade dropped because of reading-grade widening -> whole-entry NoSend!
	//    - user-grade exclusion survives alongside dropped reading-grade exclusion -> emits with user exclusion intact!
	t.Run("exclusion_not_expressible_by_grade", func(t *testing.T) {
		ePureRead := makeGlobal("e-drop-pure-read")
		pureReadCorrs := []settle.ClaimsCorrection{
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-r-excl", At: "2026-08-05", Type: settle.ApplicabilityNotHere,
					Dimension: settle.CorrectionDimensionPlace,
					Place:     &settle.Place{System: settle.SystemPersona, Space: "botanical"},
				},
				Reading: true,
			},
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-r-reinc", At: "2026-08-06", Type: settle.ApplicabilityHereToo,
					Dimension: settle.CorrectionDimensionPlace,
					Place:     &settle.Place{System: settle.SystemPersona, Space: "botanical", Project: "orchard-alpha"},
				},
				Reading: true,
			},
		}
		var auditRead WireApplicabilityAudit
		resRead := FoldEntriesForWire(ePureRead.ID, []*entry.Entry{ePureRead}, WireFoldOptions{
			Now:           now,
			HubReincluded: false,
			Reader:        testPerEntryWireReader(map[string][]settle.ClaimsCorrection{ePureRead.ID: pureReadCorrs}),
		}, &auditRead)
		if resRead.NoSend || !resRead.Degraded || resRead.Where == nil {
			t.Fatalf("pure reading-grade exclusion_not_expressible must widen and emit, got res=%+v audit=%+v", resRead, auditRead)
		}
		if auditRead.DegradedReasons[WireDegradeReadingExclusionNotExpressible] != 1 || auditRead.Inexact[settle.FoldInexactExclusionDrop] != 1 {
			t.Fatalf("auditRead = %+v", auditRead)
		}

		// User-grade exclusion dropped because user-grade reopening sat below it while Hub lacks reincluded -> MUST NoSend!
		eUserDropped := makeGlobal("e-drop-user-by-user-reopen")
		userDropCorrs := []settle.ClaimsCorrection{
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-u-excl", At: "2026-08-05", Type: settle.ApplicabilityNotHere,
					Dimension:  settle.CorrectionDimensionPlace,
					Place:      &settle.Place{System: settle.SystemPersona, Space: "botanical"},
					DirectUser: true,
				},
				Reading: false,
			},
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-u-reinc2", At: "2026-08-06", Type: settle.ApplicabilityHereToo,
					Dimension:  settle.CorrectionDimensionPlace,
					Place:      &settle.Place{System: settle.SystemPersona, Space: "botanical", Project: "orchard-alpha"},
					DirectUser: true,
				},
				Reading: false,
			},
		}
		var auditUserDrop WireApplicabilityAudit
		resUserDrop := FoldEntriesForWire(eUserDropped.ID, []*entry.Entry{eUserDropped}, WireFoldOptions{
			Now:           now,
			HubReincluded: false,
			Reader:        testPerEntryWireReader(map[string][]settle.ClaimsCorrection{eUserDropped.ID: userDropCorrs}),
		}, &auditUserDrop)
		if !resUserDrop.NoSend || auditUserDrop.NoSendReasons[WireNoSendExclusionNotExpressible] != 1 {
			t.Fatalf("dropped user-grade exclusion when hub lacks reincluded must NoSend, got res=%+v audit=%+v", resUserDrop, auditUserDrop)
		}

		// User-grade exclusion on storage survives while reading-grade exclusion on kitchen is dropped -> emits with storage excluded!
		eMixed := makeGlobal("e-drop-mixed-keep-user")
		mixedCorrs := []settle.ClaimsCorrection{
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-u-storage", At: "2026-08-05", Type: settle.ApplicabilityNotHere,
					Dimension:  settle.CorrectionDimensionPlace,
					Place:      &settle.Place{System: settle.SystemPersona, Space: "storage"},
					DirectUser: true,
				},
				Reading: false,
			},
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-r-kitchen", At: "2026-08-05", Type: settle.ApplicabilityNotHere,
					Dimension: settle.CorrectionDimensionPlace,
					Place:     &settle.Place{System: settle.SystemPersona, Space: "kitchen"},
				},
				Reading: true,
			},
			{
				Event: settle.ApplicabilityCorrection{
					ID: "c-r-pantry", At: "2026-08-06", Type: settle.ApplicabilityHereToo,
					Dimension: settle.CorrectionDimensionPlace,
					Place:     &settle.Place{System: settle.SystemPersona, Space: "kitchen", Project: "pantry"},
				},
				Reading: true,
			},
		}
		var auditMixed WireApplicabilityAudit
		resMixed := FoldEntriesForWire(eMixed.ID, []*entry.Entry{eMixed}, WireFoldOptions{
			Now:           now,
			HubReincluded: false,
			Reader:        testPerEntryWireReader(map[string][]settle.ClaimsCorrection{eMixed.ID: mixedCorrs}),
		}, &auditMixed)
		if resMixed.NoSend || resMixed.Where == nil || len(resMixed.Where.Excluded) != 1 || resMixed.Where.Excluded[0].ID != "storage" {
			t.Fatalf("surviving user exclusion must emit while reading drop widens, got res=%+v audit=%+v", resMixed, auditMixed)
		}
		if auditMixed.DegradedReasons[WireDegradeReadingExclusionNotExpressible] != 1 {
			t.Fatalf("auditMixed = %+v", auditMixed)
		}
	})
}

func TestHubPageWithPlaceIndexCacheIsolationAndAuditHelpers(t *testing.T) {
	ClearPagePoolCache()
	now := "2026-08-15"
	e := synthWireEntry(
		"e-cache-align",
		"Check cedar beehive roofs before autumn winds",
		entry.ScopeProject, "orchard-wt",
		[]entry.Evidence{{
			Source: entry.SrcAgent, Ref: "agents/mac-north/sess-1", Day: "2026-08-10", Workspace: "orchard-wt", Space: "botanical",
		}},
	)
	st := &store.State{Entries: map[string]*entry.Entry{e.ID: e}}

	idx1 := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}},
		map[string][]string{"orchard-alpha": {"/work/orchard-wt"}},
		nil, nil,
	)
	idx2 := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-beta", Name: "Orchard Beta"}},
		map[string][]string{"orchard-beta": {"/work/orchard-wt"}},
		nil, nil,
	)
	if idx1.Version == "" || idx2.Version == "" || idx1.Version == idx2.Version {
		t.Fatalf("expected distinct non-empty WirePlaceIndex versions, got %q vs %q", idx1.Version, idx2.Version)
	}

	var a1 WireApplicabilityAudit
	res1, _, err := HubPageWith(st, nil, nil, Params{
		Contribution:      "memory",
		Limit:             20,
		AsOfDay:           now,
		WireApplicability: true,
		WireReader:        testReadyWireReader(),
		WireReaderKey:     "align-cache",
		WirePlaceIndex:    idx1,
		WireAudit:         &a1,
	})
	if err != nil {
		t.Fatalf("HubPageWith idx1: %v", err)
	}
	if len(res1.Entries) != 1 || res1.Entries[0].Where == nil || len(res1.Entries[0].Where.Places) != 1 || res1.Entries[0].Where.Places[0].ID != "orchard-alpha" {
		t.Fatalf("idx1 entry where = %+v, want project:orchard-alpha", res1.Entries)
	}
	if a1.AlignedCoarsened != 1 {
		t.Fatalf("a1 = %+v, want AlignedCoarsened=1", a1)
	}

	// Same state + same WireReaderKey + different WirePlaceIndex must NOT bleed cached idx1 result.
	var a2 WireApplicabilityAudit
	res2, _, err := HubPageWith(st, nil, nil, Params{
		Contribution:      "memory",
		Limit:             20,
		AsOfDay:           now,
		WireApplicability: true,
		WireReader:        testReadyWireReader(),
		WireReaderKey:     "align-cache",
		WirePlaceIndex:    idx2,
		WireAudit:         &a2,
	})
	if err != nil {
		t.Fatalf("HubPageWith idx2: %v", err)
	}
	if len(res2.Entries) != 1 || res2.Entries[0].Where == nil || len(res2.Entries[0].Where.Places) != 1 || res2.Entries[0].Where.Places[0].ID != "orchard-beta" {
		t.Fatalf("idx2 entry where = %+v, want project:orchard-beta (no cache bleed)", res2.Entries)
	}

	// Clone / Merge / FormatStatusSummary preserve alignment counters and IDs without leaking text.
	orig := WireApplicabilityAudit{
		Evaluated:        4,
		Attached:         3,
		NoSend:           1,
		NoSendIDs:        []string{"e-no-1"},
		AlignedExact:     1,
		AlignedCoarsened: 1,
		AlignedDegraded:  1,
		AlignedNoSend:    1,
		AlignedNoSendIDs: []string{"e-no-1"},
	}
	cp := orig.Clone()
	cp.AlignedNoSendIDs[0] = "mutated"
	if orig.AlignedNoSendIDs[0] != "e-no-1" {
		t.Fatalf("Clone aliased AlignedNoSendIDs")
	}
	var merged WireApplicabilityAudit
	merged.Merge(&orig)
	merged.Merge(&orig)
	if merged.AlignedExact != 2 || merged.AlignedCoarsened != 2 || merged.AlignedDegraded != 2 || merged.AlignedNoSend != 2 || !slices.Equal(merged.AlignedNoSendIDs, []string{"e-no-1"}) {
		t.Fatalf("merged = %+v", merged)
	}
	summary := orig.FormatStatusSummary()
	if !strings.Contains(summary, "aligned={exact:1,coarsened:1,degraded:1,no_send:1}") || !strings.Contains(summary, "aligned_no_send_ids=[e-no-1]") {
		t.Fatalf("summary = %q", summary)
	}
}

func TestAlignWireWhereEmptyIndexRejectsOfflineTruncatedConvID(t *testing.T) {
	now := "2026-08-15"
	truncPlace := settle.WirePlace{Kind: settle.WirePlaceTask, ID: "chats/persona-1a2b3c4d"}

	for _, idxCase := range []struct {
		name string
		idx  *WirePlaceIndex
	}{
		{name: "nil_index", idx: nil},
		{name: "empty_index", idx: BuildWirePlaceIndex(nil, nil, nil, nil)},
	} {
		t.Run(idxCase.name, func(t *testing.T) {
			t.Run("user_grade_exclusion_no_send", func(t *testing.T) {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-trunc-user", settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:     settle.WireModeUnstated,
						Excluded: []settle.WirePlace{truncPlace},
					},
					Who:  settle.WireWho{Mode: settle.WireModeUnstated},
					When: settle.WireWhen{Mode: settle.WireModeUnstated},
				}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idxCase.idx}, &audit)
				if !res.NoSend {
					t.Fatalf("empty index must not pass offline truncated 8-hex conv exclusion: res=%+v audit=%+v", res, audit)
				}
				if audit.AlignedNoSend != 1 || audit.NoSend != 1 {
					t.Fatalf("audit = %+v, want AlignedNoSend=1 NoSend=1", audit)
				}
				if audit.NoSendReasons[WireNoSendUnalignedUserExclusion] != 1 {
					t.Fatalf("NoSendReasons = %+v, want %s=1", audit.NoSendReasons, WireNoSendUnalignedUserExclusion)
				}
				if !slices.Equal(audit.NoSendIDs, []string{"e-trunc-user"}) || !slices.Equal(audit.AlignedNoSendIDs, []string{"e-trunc-user"}) {
					t.Fatalf("NoSendIDs=%v AlignedNoSendIDs=%v, want [e-trunc-user]", audit.NoSendIDs, audit.AlignedNoSendIDs)
				}
			})

			t.Run("reading_grade_exclusion_dropped_and_emitted", func(t *testing.T) {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-trunc-reading", settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:     settle.WireModeUnstated,
						Excluded: []settle.WirePlace{truncPlace},
					},
					ReadingExcluded: []settle.WirePlace{truncPlace},
					Who:             settle.WireWho{Mode: settle.WireModeUnstated},
					When:            settle.WireWhen{Mode: settle.WireModeUnstated},
				}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idxCase.idx}, &audit)
				if res.NoSend || !res.Degraded || res.Where == nil || len(res.Where.Excluded) != 0 {
					t.Fatalf("empty index reading-grade truncated exclusion must drop and widen: res=%+v audit=%+v", res, audit)
				}
				if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeUnalignedReadingExclusionDropped] != 1 {
					t.Fatalf("audit = %+v, want AlignedDegraded=1 and %s=1", audit, WireDegradeUnalignedReadingExclusionDropped)
				}
			})

			t.Run("limited_positive_degrades_to_unstated", func(t *testing.T) {
				var audit WireApplicabilityAudit
				res := finalizeFoldedWireWithContext("e-trunc-pos", settle.WireApplicability{
					Where: settle.WireWhere{
						Mode:   settle.WireModeLimited,
						Places: []settle.WirePlace{truncPlace},
					},
					Who:  settle.WireWho{Mode: settle.WireModeUnstated},
					When: settle.WireWhen{Mode: settle.WireModeUnstated},
				}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idxCase.idx}, &audit)
				if res.NoSend || !res.Degraded || res.Where == nil || res.Where.Mode != settle.WireModeUnstated || len(res.Where.Places) != 0 {
					t.Fatalf("empty index limited truncated conv must degrade to unstated: res=%+v audit=%+v", res, audit)
				}
				if audit.AlignedDegraded != 1 || audit.DegradedReasons[WireDegradeUnalignedTask] != 1 {
					t.Fatalf("audit = %+v, want AlignedDegraded=1 and %s=1", audit, WireDegradeUnalignedTask)
				}
			})
		})
	}
}
