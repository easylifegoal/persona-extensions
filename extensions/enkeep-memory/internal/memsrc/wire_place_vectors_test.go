package memsrc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// wirePlaceVectors mirrors the schema of the hub's shared synthetic geometry
// vector file (memory_applicability_vectors.json) so that once the SDK sync
// delivers the shared JSON file, loadWirePlaceVectors can switch directly to
// os.ReadFile without rewriting any test logic.
type wirePlaceVectors struct {
	Authority []struct {
		Kind    string `json:"kind"`
		Context string `json:"context"`
		ID      string `json:"id"`
	} `json:"authority"`
	Normalize []struct {
		ID   string `json:"id"`
		Want string `json:"want"`
	} `json:"normalize"`
	Sessions map[string]struct {
		Place []string `json:"place"`
		Main  bool     `json:"main"`
	} `json:"sessions"`
	Provenance []struct {
		Name    string             `json:"name"`
		Session string             `json:"session"`
		Places  []settle.WirePlace `json:"places"`
		Empty   bool               `json:"empty"`
	} `json:"provenance"`
	Coverage []struct {
		Name       string             `json:"name"`
		Session    string             `json:"session"`
		Mode       string             `json:"mode"`
		Places     []settle.WirePlace `json:"places"`
		Excluded   []settle.WirePlace `json:"excluded"`
		Reincluded []settle.WirePlace `json:"reincluded"`
		Allow      bool               `json:"allow"`
	} `json:"coverage"`
}

// syntheticWirePlaceVectorsJSON is an ASCII synthetic vector set matching the
// four categories (authority, normalize, provenance, coverage) of the hub's
// shared memory_applicability_vectors.json pending SDK sync.
const syntheticWirePlaceVectorsJSON = `{
  "authority": [
    {"kind": "system", "context": "this hub", "id": "persona"},
    {"kind": "space", "context": "space slug", "id": "botanical"},
    {"kind": "project", "context": "knowledge-base project slug", "id": "orchard-alpha"},
    {"kind": "task", "context": "bare conversation id", "id": "conv-orchard-1"},
    {"kind": "task", "context": "bare todo id for task hand-off", "id": "todo-7f3a9c21"}
  ],
  "normalize": [
    {"id": "  Orchard / North@A+#1  ", "want": "orchard / north@a+#1"},
    {"id": "MiXeD   Orchard", "want": "mixed orchard"},
    {"id": "\u679c\u56ed\u9879\u76ee", "want": "\u679c\u56ed\u9879\u76ee"},
    {"id": ".dot_start _under", "want": ".dot_start _under"},
    {"id": "nursery@v2 + greenhouse#1", "want": "nursery@v2 + greenhouse#1"}
  ],
  "sessions": {
    "main": {"place": ["persona", "", "", "conv-main"], "main": true},
    "main_space_conversation": {"place": ["persona", "main", "", "conv-space-1"], "main": false},
    "direction_leader": {"place": ["persona", "", "orchard-alpha", "conv-leader-1"], "main": false},
    "project_member": {"place": ["persona", "botanical", "orchard-alpha", "conv-worker-1"], "main": false},
    "task_member": {"place": ["persona", "botanical", "orchard-alpha", "conv-orchard-1"], "main": false},
    "punctuation_project": {"place": ["persona", "", "Orchard / North@A+#1", "conv-punct-1"], "main": false}
  },
  "provenance": [
    {"name": "system root at main", "session": "main", "places": [{"kind": "system", "id": "persona"}], "empty": true},
    {"name": "system root at direction leader", "session": "direction_leader", "places": [{"kind": "system", "id": "persona"}], "empty": true},
    {"name": "space main as provenance is a descendant at main and gets a tail", "session": "main", "places": [{"kind": "space", "id": "main"}], "empty": false}
  ],
  "coverage": [
    {"name": "main space exclusion covers the main conversation", "session": "main", "mode": "unstated",
     "excluded": [{"kind": "space", "id": "main"}], "allow": false},
    {"name": "main space exclusion does not cascade to a direction leader with empty space", "session": "direction_leader", "mode": "unstated",
     "excluded": [{"kind": "space", "id": "main"}], "allow": true},
    {"name": "deeper task reinstatement lifts the project exclusion", "session": "task_member", "mode": "unstated",
     "excluded": [{"kind": "project", "id": "orchard-alpha"}],
     "reincluded": [{"kind": "task", "id": "conv-orchard-1"}], "allow": true},
    {"name": "equal-depth exclusion wins over reinstatement", "session": "task_member", "mode": "unstated",
     "excluded": [{"kind": "task", "id": "conv-orchard-1"}],
     "reincluded": [{"kind": "task", "id": "conv-orchard-1"}], "allow": false}
  ]
}`

func loadWirePlaceVectors(t *testing.T) wirePlaceVectors {
	t.Helper()
	var v wirePlaceVectors
	if err := json.Unmarshal([]byte(syntheticWirePlaceVectorsJSON), &v); err != nil {
		t.Fatalf("decode synthetic vectors: %v", err)
	}
	return v
}

// Category: authority — verifies the extension's wire alignment produces the
// four authoritative coordinate kinds verbatim (system="persona", space slug,
// KB project slug, bare conversation/todo task ID without "/") and passes Hub
// pre-check without mutating IDs.
func TestWirePlaceVectorsAuthority(t *testing.T) {
	v := loadWirePlaceVectors(t)
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}},
		nil,
		nil,
		map[string]WireConversationPlace{
			"conv-orchard-1": {Space: "botanical", Project: ""},
		},
	)
	now := "2026-08-15"
	for _, a := range v.Authority {
		t.Run(a.Kind+"_"+a.ID, func(t *testing.T) {
			if !validWirePlaceID(a.ID) {
				t.Fatalf("authority id %q (%s) rejected by validWirePlaceID", a.ID, a.Context)
			}
			if a.Kind == settle.WirePlaceTask && strings.Contains(a.ID, "/") {
				t.Fatalf("authority task id %q must be bare without '/'", a.ID)
			}
			rawID := a.ID
			switch a.Kind {
			case settle.WirePlaceTask:
				if strings.HasPrefix(a.ID, "todo-") {
					rawID = "todos/" + a.ID
				} else {
					rawID = "chats/persona-" + a.ID
				}
			}
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-auth-"+a.ID, settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:   settle.WireModeLimited,
					Places: []settle.WirePlace{{Kind: a.Kind, ID: rawID}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if res.NoSend || res.Degraded || res.Where == nil || len(res.Where.Places) != 1 {
				t.Fatalf("res=%+v audit=%+v want exact alignment", res, audit)
			}
			if res.Where.Places[0].ID != a.ID {
				t.Fatalf("aligned id = %q, want %q verbatim", res.Where.Places[0].ID, a.ID)
			}
			if audit.AlignedExact != 1 {
				t.Fatalf("AlignedExact=%d, want 1", audit.AlignedExact)
			}
		})
	}
}

// Category: normalize — verifies internal comparison key normalizeWirePlaceID
// matches Hub placeCoord on every vector, while extension wire output never
// transforms valid IDs and conservatively routes outer-whitespace IDs through
// resolveWireWhereIssue pending schema reconciliation.
func TestWirePlaceVectorsNormalize(t *testing.T) {
	v := loadWirePlaceVectors(t)
	now := "2026-08-15"
	var projects []entry.KBProject
	for _, tc := range v.Normalize {
		if got := normalizeWirePlaceID(tc.ID); got != tc.Want {
			t.Errorf("normalizeWirePlaceID(%q) = %q, want %q", tc.ID, got, tc.Want)
		}
		if strings.TrimSpace(tc.ID) == tc.ID {
			projects = append(projects, entry.KBProject{ID: tc.ID, Name: tc.ID})
		}
	}
	idx := BuildWirePlaceIndex(projects, nil, nil, nil)
	for _, tc := range v.Normalize {
		t.Run(tc.Want, func(t *testing.T) {
			var audit WireApplicabilityAudit
			res := finalizeFoldedWireWithContext("e-norm-"+tc.Want, settle.WireApplicability{
				Where: settle.WireWhere{
					Mode:   settle.WireModeLimited,
					Places: []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: tc.ID}},
				},
				Who:  settle.WireWho{Mode: settle.WireModeUnstated},
				When: settle.WireWhen{Mode: settle.WireModeUnstated},
			}, nil, false, WireFoldOptions{Now: now, PlaceIndex: idx}, &audit)
			if strings.TrimSpace(tc.ID) != tc.ID {
				// Outer whitespace conservatively fails pre-check via resolveWireWhereIssue.
				if res.NoSend || !res.Degraded || res.Where == nil || res.Where.Mode != settle.WireModeUnstated {
					t.Fatalf("outer whitespace %q: res=%+v want degraded unstated", tc.ID, res)
				}
				if audit.DegradedReasons[WireDegradeInvalidProjectPlaceID] != 1 {
					t.Fatalf("outer whitespace %q: DegradedReasons=%+v want %s=1", tc.ID, audit.DegradedReasons, WireDegradeInvalidProjectPlaceID)
				}
				return
			}
			// Valid opaque IDs are emitted verbatim without lowercasing or collapsing spaces.
			if res.NoSend || res.Degraded || res.Where == nil || len(res.Where.Places) != 1 {
				t.Fatalf("valid opaque id %q: res=%+v audit=%+v", tc.ID, res, audit)
			}
			if res.Where.Places[0].ID != tc.ID {
				t.Fatalf("emitted id = %q, want %q verbatim (extension must not mutate IDs)", res.Where.Places[0].ID, tc.ID)
			}
		})
	}
}

// Category: provenance — verifies main-conversation provenance emits
// {kind:"system", id:"persona"} (never {kind:"space", id:"main"}) so no false
// provenance tail appears on main or lower conversations, while explicit
// main-space exclusion emits {kind:"space", id:"main"}.
func TestWirePlaceVectorsProvenance(t *testing.T) {
	v := loadWirePlaceVectors(t)
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}},
		nil,
		nil,
		map[string]WireConversationPlace{
			"conv-main":     {Space: "", Project: ""},
			"conv-leader-1": {Space: "", Project: "orchard-alpha"},
		},
	)
	now := "2026-08-15"
	eMain := &entry.Entry{
		ID:     "e-main-prov",
		Facet:  entry.Workflow,
		Text:   "Keep greenhouse logbook updated on Fridays",
		Status: entry.Stable,
		Count:  1,
		First:  "2026-08-01",
		Last:   "2026-08-10",
		Evidence: []entry.Evidence{{
			Source:       entry.SrcAssistant,
			Ref:          "chats/persona-conv-main",
			Day:          "2026-08-10",
			SessionClass: entry.SessionDirectHuman,
		}},
	}
	rMain := settle.ReadEntryClaims(eMain, nil, entry.ClaimBirthChannel(eMain), settle.ClaimsContext{ID: eMain.ID})
	var audit WireApplicabilityAudit
	res := foldReadingForWire(eMain.ID, rMain, nil, []*entry.Entry{eMain}, WireFoldOptions{
		Now:           now,
		HubReincluded: true,
		PlaceIndex:    idx,
	}, &audit, true)
	if res.NoSend || res.Degraded || res.Where == nil {
		t.Fatalf("main provenance fold failed: res=%+v audit=%+v", res, audit)
	}
	if res.Where.Mode != settle.WireModeUnstated || len(res.Where.Places) != 1 ||
		res.Where.Places[0].Kind != settle.WirePlaceSystem || res.Where.Places[0].ID != settle.HubSystemPersona {
		t.Fatalf("main provenance where = %+v, want unstated [{kind:system id:persona}]", res.Where)
	}
	// Cross-check against provenance vector entries: {system:persona} has empty=true,
	// whereas {space:main} has empty=false.
	var sawSystemEmpty, sawMainNonEmpty bool
	for _, tc := range v.Provenance {
		if len(tc.Places) == 1 && tc.Places[0].Kind == settle.WirePlaceSystem && tc.Places[0].ID == "persona" && tc.Empty {
			sawSystemEmpty = true
		}
		if len(tc.Places) == 1 && tc.Places[0].Kind == settle.WirePlaceSpace && tc.Places[0].ID == "main" && !tc.Empty {
			sawMainNonEmpty = true
		}
	}
	if !sawSystemEmpty || !sawMainNonEmpty {
		t.Fatalf("provenance vector invariants missing: systemEmpty=%v mainNonEmpty=%v", sawSystemEmpty, sawMainNonEmpty)
	}
}

// Category: coverage — verifies direction-leader geometry (space="",
// project=<slug>, task=<bare convID>), main-space exclusion preservation
// ({space:main}), deeper reinclusion preservation alongside project exclusion,
// and equal-depth collision routing through resolveWireWhereIssue.
func TestWirePlaceVectorsCoverage(t *testing.T) {
	v := loadWirePlaceVectors(t)
	if len(v.Coverage) < 4 {
		t.Fatalf("expected coverage vectors, got %d", len(v.Coverage))
	}
	idx := BuildWirePlaceIndex(
		[]entry.KBProject{{ID: "orchard-alpha", Name: "Orchard Alpha"}},
		nil,
		nil,
		map[string]WireConversationPlace{
			"conv-leader-1":  {Space: "", Project: "orchard-alpha"},
			"conv-orchard-1": {Space: "botanical", Project: ""},
		},
	)
	now := "2026-08-15"

	// 1. Direction-leader evidence resolves project slug while keeping bare task id.
	leaderEntry := &entry.Entry{
		ID:     "e-cov-leader",
		Facet:  entry.Workflow,
		Text:   "Record weekly soil readings in orchard ledger",
		Status: entry.Stable,
		Evidence: []entry.Evidence{{
			Source:    entry.SrcAssistant,
			Ref:       "chats/persona-conv-leader-1",
			Day:       "2026-08-10",
			Workspace: "local-leader-wt",
		}},
	}
	var auditLeader WireApplicabilityAudit
	resLeader := finalizeFoldedWireWithContext(leaderEntry.ID, settle.WireApplicability{
		Where: settle.WireWhere{
			Mode:     settle.WireModeLimited,
			Places:   []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "local-leader-wt"}},
			Excluded: []settle.WirePlace{{Kind: settle.WirePlaceSpace, ID: "main"}},
		},
		Who:  settle.WireWho{Mode: settle.WireModeUnstated},
		When: settle.WireWhen{Mode: settle.WireModeUnstated},
	}, []*entry.Entry{leaderEntry}, false, WireFoldOptions{Now: now, HubReincluded: true, PlaceIndex: idx}, &auditLeader)
	if resLeader.NoSend || resLeader.Degraded || resLeader.Where == nil {
		t.Fatalf("leader coverage res=%+v audit=%+v", resLeader, auditLeader)
	}
	gotLeaderJSON, _ := json.Marshal(resLeader.Where)
	wantLeaderJSON := `{"mode":"limited","places":[{"kind":"project","id":"orchard-alpha"}],"excluded":[{"kind":"space","id":"main"}]}`
	if string(gotLeaderJSON) != wantLeaderJSON {
		t.Fatalf("leader where = %s, want %s", string(gotLeaderJSON), wantLeaderJSON)
	}

	// 2. Deeper task reinstatement lifts project exclusion cleanly after alignment.
	var auditReinc WireApplicabilityAudit
	resReinc := finalizeFoldedWireWithContext("e-cov-reinc", settle.WireApplicability{
		Where: settle.WireWhere{
			Mode:       settle.WireModeUnstated,
			Excluded:   []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "orchard-alpha"}},
			Reincluded: []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: "chats/persona-conv-orchard-1"}},
		},
		ReincludedParents: []settle.WireReincludeParent{{
			Node:     settle.WirePlace{Kind: settle.WirePlaceTask, ID: "chats/persona-conv-orchard-1"},
			Excluded: []settle.WirePlace{{Kind: settle.WirePlaceProject, ID: "orchard-alpha"}},
		}},
		Who:  settle.WireWho{Mode: settle.WireModeUnstated},
		When: settle.WireWhen{Mode: settle.WireModeUnstated},
	}, nil, false, WireFoldOptions{Now: now, HubReincluded: true, PlaceIndex: idx}, &auditReinc)
	if resReinc.NoSend || resReinc.Degraded || resReinc.Where == nil {
		t.Fatalf("reinc coverage res=%+v audit=%+v", resReinc, auditReinc)
	}
	gotReincJSON, _ := json.Marshal(resReinc.Where)
	wantReincJSON := `{"mode":"unstated","excluded":[{"kind":"project","id":"orchard-alpha"}],"reincluded":[{"kind":"task","id":"conv-orchard-1"}]}`
	if string(gotReincJSON) != wantReincJSON {
		t.Fatalf("reinc where = %s, want %s", string(gotReincJSON), wantReincJSON)
	}

	// 3. Equal-depth user exclusion vs user reinclusion collision routes through
	// resolveWireWhereIssue to NoSend (since Hub equal-depth exclusion wins).
	var auditColl WireApplicabilityAudit
	resColl := finalizeFoldedWireWithContext("e-cov-coll", settle.WireApplicability{
		Where: settle.WireWhere{
			Mode:       settle.WireModeUnstated,
			Excluded:   []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: "chats/persona-conv-orchard-1"}},
			Reincluded: []settle.WirePlace{{Kind: settle.WirePlaceTask, ID: "chats/persona-conv-orchard-1"}},
		},
		Who:  settle.WireWho{Mode: settle.WireModeUnstated},
		When: settle.WireWhen{Mode: settle.WireModeUnstated},
	}, nil, false, WireFoldOptions{Now: now, HubReincluded: true, PlaceIndex: idx}, &auditColl)
	if !resColl.NoSend || auditColl.NoSendReasons[WireNoSendAlignCollisionUser] != 1 {
		t.Fatalf("equal-depth user collision: res=%+v audit=%+v want NoSend(%s)", resColl, auditColl, WireNoSendAlignCollisionUser)
	}
}
