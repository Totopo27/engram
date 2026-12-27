package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestP3_MCPProvenance_AdversarialInputsAndHandlers(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("p3-mcp", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	cfg := MCPConfig{DefaultProject: "engram"}
	activity := NewSessionActivity(time.Hour)
	ctx := context.Background()

	save := handleSave(s, cfg, activity)
	update := handleUpdate(s, cfg)
	getObs := handleGetObservation(s, cfg, activity)
	search := handleSearch(s, cfg, activity)
	compare := handleCompare(s, activity)
	judge := handleJudge(s, activity)
	judgeMany := handleJudgeMany(s, activity)

	call := func(h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := h(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil {
			t.Fatalf("handler err: %v", err)
		}
		return res
	}
	textOf := func(res *mcp.CallToolResult) string {
		t.Helper()
		if len(res.Content) == 0 {
			return ""
		}
		tc, ok := res.Content[0].(mcp.TextContent)
		if !ok {
			t.Fatalf("unexpected content %#v", res.Content[0])
		}
		return tc.Text
	}
	decodeJSON := func(res *mcp.CallToolResult) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &out); err != nil {
			t.Fatalf("invalid JSON %q: %v", textOf(res), err)
		}
		return out
	}

	t.Run("mem_save rejects non-string and invalid provenance", func(t *testing.T) {
		for _, bad := range []any{123, true, []any{"tool_verified"}, nil, "TOOL_VERIFIED", "trusted", "user-stated"} {
			res := call(save, map[string]any{
				"title":      "Bad prov save",
				"content":    "Must not persist.",
				"project":    "engram",
				"session_id": "p3-mcp",
				"provenance": bad,
			})
			if !res.IsError {
				t.Errorf("mem_save accepted invalid provenance %#v: %s", bad, textOf(res))
			}
		}
		count, err := s.CountObservationsForProject("engram")
		if err != nil || count != 0 {
			t.Fatalf("expected 0 rows after rejected saves, got count=%d err=%v", count, err)
		}
	})

	saveAndGetID := func(title, content string, prov any, include bool) (int64, string) {
		t.Helper()
		args := map[string]any{
			"title":      title,
			"content":    content,
			"type":       "decision",
			"project":    "engram",
			"session_id": "p3-mcp",
		}
		if include {
			args["provenance"] = prov
		}
		res := call(save, args)
		if res.IsError {
			t.Fatalf("mem_save(%q, %#v) failed: %s", title, prov, textOf(res))
		}
		env := decodeJSON(res)
		id := int64(env["id"].(float64))
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatal(err)
		}
		return id, obs.SyncID
	}

	idOmitted, _ := saveAndGetID("Omitted prov", "Unique marker omitprov.", nil, false)
	if obs, err := s.GetObservation(idOmitted); err != nil || obs.Provenance != store.ProvenanceUnknown {
		t.Fatalf("omitted provenance = %+v err=%v, want unknown", obs, err)
	}
	idEmpty, _ := saveAndGetID("Empty prov", "Unique marker emptyprov.", "", true)
	if obs, err := s.GetObservation(idEmpty); err != nil || obs.Provenance != store.ProvenanceUnknown {
		t.Fatalf("empty provenance = %+v err=%v, want unknown", obs, err)
	}

	ids := map[string]int64{}
	syncIDs := map[string]string{}
	for _, prov := range store.ValidProvenances {
		id, sid := saveAndGetID("Valid "+prov, "Unique mcpprovsearch marker "+prov, "  "+prov+"  ", true)
		obs, err := s.GetObservation(id)
		if err != nil || obs.Provenance != prov {
			t.Fatalf("saved trimmed provenance %q got %+v err=%v", prov, obs, err)
		}
		ids[prov] = id
		syncIDs[prov] = sid
	}

	t.Run("mem_update validation and provenance-only update", func(t *testing.T) {
		target := ids[store.ProvenanceUnknown]
		for _, bad := range []any{42, false, nil, "", "TOOL_VERIFIED"} {
			res := call(update, map[string]any{
				"id":               float64(target),
				"expected_project": "engram",
				"provenance":       bad,
			})
			if !res.IsError {
				t.Errorf("mem_update accepted invalid provenance %#v: %s", bad, textOf(res))
			}
		}
		obs, err := s.GetObservation(target)
		if err != nil || obs.Provenance != store.ProvenanceUnknown {
			t.Fatalf("invalid updates mutated row: %+v err=%v", obs, err)
		}

		okRes := call(update, map[string]any{
			"id":               float64(target),
			"expected_project": "engram",
			"provenance":       "user_stated",
		})
		if okRes.IsError {
			t.Fatalf("provenance-only update failed: %s", textOf(okRes))
		}
		after, err := s.GetObservation(target)
		if err != nil || after.Provenance != store.ProvenanceUserStated {
			t.Fatalf("after provenance-only update = %+v err=%v", after, err)
		}
		back := "unknown"
		if _, err := s.UpdateObservation(target, store.UpdateObservationParams{Provenance: &back}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("mem_get_observation omits unknown and exposes non-unknown", func(t *testing.T) {
		unkRes := call(getObs, map[string]any{"id": float64(idOmitted)})
		if unkRes.IsError {
			t.Fatalf("get unknown failed: %s", textOf(unkRes))
		}
		unkEnv := decodeJSON(unkRes)
		if strings.Contains(textOf(unkRes), "Provenance:") {
			t.Errorf("unknown mem_get_observation should omit Provenance line: %s", textOf(unkRes))
		}
		if _, exists := unkEnv["provenance"]; exists {
			t.Errorf("unknown mem_get_observation envelope should omit provenance key: %#v", unkEnv)
		}

		for _, prov := range []string{store.ProvenanceToolVerified, store.ProvenancePassiveCapture} {
			res := call(getObs, map[string]any{"id": float64(ids[prov])})
			if res.IsError {
				t.Fatalf("get %s failed: %s", prov, textOf(res))
			}
			env := decodeJSON(res)
			if !strings.Contains(textOf(res), "Provenance: "+prov) || env["provenance"] != prov {
				t.Errorf("mem_get_observation(%s) missing provenance: %s", prov, textOf(res))
			}
		}
	})

	t.Run("mem_search compact omits unknown and includes tool_verified", func(t *testing.T) {
		res := call(search, map[string]any{
			"query":           "mcpprovsearch",
			"project":         "engram",
			"response_format": "compact",
			"limit":           10,
		})
		if res.IsError {
			t.Fatalf("mem_search compact failed: %s", textOf(res))
		}
		env := decodeJSON(res)
		rawResults, ok := env["results"].([]any)
		if !ok || len(rawResults) == 0 {
			t.Fatalf("unexpected compact search results: %#v", env)
		}
		sawUnknown, sawVerified := false, false
		for _, item := range rawResults {
			m := item.(map[string]any)
			switch int64(m["id"].(float64)) {
			case ids[store.ProvenanceUnknown]:
				sawUnknown = true
				if _, exists := m["provenance"]; exists {
					t.Errorf("compact search included provenance for unknown item: %#v", m)
				}
			case ids[store.ProvenanceToolVerified]:
				sawVerified = true
				if m["provenance"] != store.ProvenanceToolVerified {
					t.Errorf("compact search missing tool_verified provenance: %#v", m)
				}
			}
		}
		if !sawUnknown || !sawVerified {
			t.Fatalf("expected both unknown and tool_verified in results: sawUnknown=%v sawVerified=%v", sawUnknown, sawVerified)
		}
	})

	t.Run("mem_compare downgrade_warning matrix", func(t *testing.T) {
		cases := []struct {
			src, dst, rel string
			wantWarn      bool
		}{
			{store.ProvenanceAgentInferred, store.ProvenanceToolVerified, "supersedes", true},
			{store.ProvenancePassiveCapture, store.ProvenanceToolVerified, "supersedes", true},
			{store.ProvenanceAgentInferred, store.ProvenanceToolVerified, "conflicts_with", false},
			{store.ProvenanceUserStated, store.ProvenanceToolVerified, "supersedes", false},
			{store.ProvenanceUnknown, store.ProvenanceToolVerified, "supersedes", false},
			{store.ProvenanceToolVerified, store.ProvenanceToolVerified, "supersedes", false},
		}
		for _, tc := range cases {
			res := call(compare, map[string]any{
				"memory_id_a": float64(ids[tc.src]),
				"memory_id_b": float64(ids[tc.dst]),
				"relation":    tc.rel,
				"confidence":  0.9,
				"reasoning":   "Matrix test",
			})
			if res.IsError {
				t.Fatalf("mem_compare(%s %s %s) failed: %s", tc.src, tc.rel, tc.dst, textOf(res))
			}
			env := decodeJSON(res)
			gotWarn := env["downgrade_warning"] == true
			if gotWarn != tc.wantWarn {
				t.Errorf("mem_compare(%s %s %s) downgrade_warning=%v, want %v (env=%#v)", tc.src, tc.rel, tc.dst, gotWarn, tc.wantWarn, env)
			}
			if env["source_provenance"] != tc.src || env["target_provenance"] != tc.dst {
				t.Errorf("mem_compare(%s %s %s) provenance fields mismatch: %#v", tc.src, tc.rel, tc.dst, env)
			}
		}
	})

	t.Run("mem_judge and mem_judge_many batch warning propagation", func(t *testing.T) {
		mkPending := func(syncID, srcProv, dstProv string) {
			t.Helper()
			if _, err := s.SaveRelation(store.SaveRelationParams{
				SyncID:   syncID,
				SourceID: syncIDs[srcProv],
				TargetID: syncIDs[dstProv],
			}); err != nil {
				t.Fatal(err)
			}
		}
		mkPending("rel-p3-single", store.ProvenanceAgentInferred, store.ProvenanceToolVerified)
		single := call(judge, map[string]any{
			"judgment_id": "rel-p3-single",
			"relation":    "supersedes",
			"reason":      "Single downgrade test",
		})
		if single.IsError || decodeJSON(single)["downgrade_warning"] != true {
			t.Fatalf("mem_judge downgrade_warning missing: err=%v text=%s", single.IsError, textOf(single))
		}

		mkPending("rel-p3-b0", store.ProvenanceAgentInferred, store.ProvenanceToolVerified)
		mkPending("rel-p3-b1", store.ProvenanceAgentInferred, store.ProvenanceToolVerified)
		mkPending("rel-p3-b2", store.ProvenanceToolVerified, store.ProvenanceAgentInferred)
		batch := call(judgeMany, map[string]any{
			"judgments": []any{
				map[string]any{"judgment_id": "rel-p3-b0", "relation": "supersedes", "reason": "downgrade"},
				map[string]any{"judgment_id": "rel-p3-b1", "relation": "related", "reason": "non-supersedes"},
				map[string]any{"judgment_id": "rel-p3-b2", "relation": "supersedes", "reason": "upgrade"},
			},
		})
		if batch.IsError {
			t.Fatalf("mem_judge_many failed: %s", textOf(batch))
		}
		outcomes := decodeJSON(batch)["outcomes"].([]any)
		if len(outcomes) != 3 {
			t.Fatalf("expected 3 outcomes, got %d", len(outcomes))
		}
		if outcomes[0].(map[string]any)["downgrade_warning"] != true {
			t.Errorf("outcome 0 expected downgrade_warning=true: %#v", outcomes[0])
		}
		if _, exists := outcomes[1].(map[string]any)["downgrade_warning"]; exists {
			t.Errorf("outcome 1 (related) must omit downgrade_warning: %#v", outcomes[1])
		}
		if _, exists := outcomes[2].(map[string]any)["downgrade_warning"]; exists {
			t.Errorf("outcome 2 (upgrade) must omit downgrade_warning: %#v", outcomes[2])
		}
	})

	t.Run("core profile remains strictly 6 tools", func(t *testing.T) {
		if got := len(NewServerWithTools(s, ProfileCore).ListTools()); got != 6 {
			t.Fatalf("core profile tool count = %d, want 6", got)
		}
	})
}
