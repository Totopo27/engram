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

func TestP4_MCPExpiryAnd1Hop_AdversarialInputsAndContracts(t *testing.T) {
	s := newMCPTestStore(t)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	s.SetNowFunc(func() time.Time { return now })

	if err := s.CreateSession("p4-mcp", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	cfg := MCPConfig{DefaultProject: "engram"}
	activity := NewSessionActivity(time.Hour)
	ctx := context.Background()

	save := handleSave(s, cfg, activity)
	update := handleUpdate(s, cfg)
	search := handleSearch(s, cfg, activity)
	ctxTool := handleContext(s, cfg, activity)
	getObs := handleGetObservation(s, cfg, activity)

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
		return res.Content[0].(mcp.TextContent).Text
	}
	decode := func(res *mcp.CallToolResult) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(textOf(res)), &out); err != nil {
			t.Fatalf("decode %q: %v", textOf(res), err)
		}
		return out
	}

	t.Run("mem_save rejects invalid types conflicts and values", func(t *testing.T) {
		badCases := []map[string]any{
			{"ttl": 123},
			{"ttl": true},
			{"ttl": nil},
			{"expires_at": 456},
			{"expires_at": false},
			{"expires_at": nil},
			{"ttl": "24h", "expires_at": "2026-06-02T12:00:00Z"},
			{"ttl": "-1h"},
			{"ttl": "0s"},
			{"ttl": "notaduration"},
			{"expires_at": "2026-06-02"},
		}
		for _, extra := range badCases {
			args := map[string]any{
				"title":      "Bad expiry save",
				"content":    "Must not persist.",
				"project":    "engram",
				"session_id": "p4-mcp",
			}
			for k, v := range extra {
				args[k] = v
			}
			if res := call(save, args); !res.IsError {
				t.Errorf("mem_save accepted invalid args %#v: %s", extra, textOf(res))
			}
		}
		if n, err := s.CountObservationsForProject("engram"); err != nil || n != 0 {
			t.Fatalf("expected 0 rows after rejected saves, got %d err=%v", n, err)
		}
	})

	saveNote := func(title, content string, extra map[string]any) (int64, string) {
		t.Helper()
		args := map[string]any{
			"title":      title,
			"content":    content,
			"type":       "config",
			"project":    "engram",
			"session_id": "p4-mcp",
		}
		for k, v := range extra {
			args[k] = v
		}
		res := call(save, args)
		if res.IsError {
			t.Fatalf("mem_save(%q) failed: %s", title, textOf(res))
		}
		id := int64(decode(res)["id"].(float64))
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatal(err)
		}
		return id, obs.SyncID
	}

	ephemID, _ := saveNote("MCP ephemeral note", "mcpp4exp99 temporary note body.", map[string]any{"ttl": "2h"})
	pinID, _ := saveNote("MCP pinned ephemeral", "mcpp4pin99 pinned temporary body.", map[string]any{"ttl": "2h"})
	if err := s.PinObservation(pinID); err != nil {
		t.Fatal(err)
	}

	t.Run("mem_update validation offset canonicalization and clear", func(t *testing.T) {
		badCases := []map[string]any{
			{"ttl": 10},
			{"expires_at": true},
			{"ttl": ""},
			{"ttl": "1h", "expires_at": "2026-06-05T12:00:00Z"},
		}
		for _, extra := range badCases {
			args := map[string]any{"id": float64(ephemID), "expected_project": "engram"}
			for k, v := range extra {
				args[k] = v
			}
			if res := call(update, args); !res.IsError {
				t.Errorf("mem_update accepted invalid args %#v: %s", extra, textOf(res))
			}
		}

		// ttl-only update
		if res := call(update, map[string]any{"id": float64(ephemID), "expected_project": "engram", "ttl": "3h"}); res.IsError {
			t.Fatalf("ttl-only update failed: %s", textOf(res))
		}
		o, err := s.GetObservation(ephemID)
		if err != nil || o.ExpiresAt == nil || *o.ExpiresAt != "2026-06-01T15:00:00Z" {
			t.Fatalf("ttl-only update got %+v err=%v", o, err)
		}

		// non-UTC offset expires_at canonicalized to UTC
		if res := call(update, map[string]any{"id": float64(ephemID), "expected_project": "engram", "expires_at": "2026-06-01T16:00:00+02:00"}); res.IsError {
			t.Fatalf("offset expires_at update failed: %s", textOf(res))
		}
		o, err = s.GetObservation(ephemID)
		if err != nil || o.ExpiresAt == nil || *o.ExpiresAt != "2026-06-01T14:00:00Z" {
			t.Fatalf("offset expires_at canonicalization got %+v err=%v", o, err)
		}

		// expires_at="" alone clears expiry (not rejected as empty update)
		if res := call(update, map[string]any{"id": float64(ephemID), "expected_project": "engram", "expires_at": ""}); res.IsError {
			t.Fatalf("clear expires_at failed: %s", textOf(res))
		}
		o, err = s.GetObservation(ephemID)
		if err != nil || o.ExpiresAt != nil {
			t.Fatalf("expected nil ExpiresAt after clear, got %+v err=%v", o, err)
		}

		// Restore 2h expiry for search/context expiry checks.
		if res := call(update, map[string]any{"id": float64(ephemID), "expected_project": "engram", "ttl": "2h"}); res.IsError {
			t.Fatalf("restore ttl failed: %s", textOf(res))
		}
	})

	t.Run("mem_search default and compact plus mem_context expiry", func(t *testing.T) {
		now = t0.Add(3 * time.Hour)

		for _, format := range []string{"", "compact"} {
			args := map[string]any{"query": "mcpp4exp99", "project": "engram"}
			if format != "" {
				args["response_format"] = format
			}
			miss := textOf(call(search, args))
			if strings.Contains(miss, "MCP ephemeral note") {
				t.Errorf("format=%q leaked expired note: %s", format, miss)
			}
			args["include_expired"] = true
			hit := textOf(call(search, args))
			if !strings.Contains(hit, "MCP ephemeral note") {
				t.Errorf("format=%q include_expired failed to recover note: %s", format, hit)
			}
		}

		for _, extra := range []map[string]any{
			{},
			{"compact": true},
			{"older_history": true},
		} {
			args := map[string]any{"project": "engram"}
			for k, v := range extra {
				args[k] = v
			}
			hidden := textOf(call(ctxTool, args))
			if strings.Contains(hidden, "MCP ephemeral note") || strings.Contains(hidden, "MCP pinned ephemeral") {
				t.Errorf("mem_context(%#v) leaked expired note: %s", extra, hidden)
			}
			if strings.Contains(hidden, "relations_summary") {
				t.Errorf("mem_context(%#v) must never emit relations_summary: %s", extra, hidden)
			}
			args["include_expired"] = true
			shown := textOf(call(ctxTool, args))
			if !strings.Contains(shown, "MCP ephemeral note") || !strings.Contains(shown, "MCP pinned ephemeral") {
				t.Errorf("mem_context(%#v, include_expired=true) missing expired notes: %s", extra, shown)
			}
		}

		// Expired observation stays directly readable via mem_get_observation.
		getExp := call(getObs, map[string]any{"id": float64(ephemID)})
		if getExp.IsError || !strings.Contains(textOf(getExp), "MCP ephemeral note") {
			t.Fatalf("expired note must stay directly readable: %s", textOf(getExp))
		}
		if _, exists := decode(getExp)["relations_summary"]; exists {
			t.Errorf("isolated observation must omit relations_summary: %s", textOf(getExp))
		}
	})

	t.Run("mem_get_observation and mem_search 1-hop contracts", func(t *testing.T) {
		nodeA, syncA := saveNote("Node A target", "p4reltoken99 body A SECRET_NEIGHBOR_CONTENT_A", nil)
		nodeB, syncB := saveNote("Node B superseder", "body B SECRET_NEIGHBOR_CONTENT_B", nil)
		_, syncC := saveNote("Node C conflict", "body C SECRET_NEIGHBOR_CONTENT_C", nil)
		nodeR, syncR := saveNote("Node R related", "body R SECRET_NEIGHBOR_CONTENT_R", nil)

		link := func(id, src, dst, verb string) {
			if _, err := s.SaveRelation(store.SaveRelationParams{SyncID: id, SourceID: src, TargetID: dst}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.JudgeRelation(store.JudgeRelationParams{JudgmentID: id, Relation: verb}); err != nil {
				t.Fatal(err)
			}
		}
		link("rel-p4-mcp-sup", syncB, syncA, store.RelationSupersedes)
		link("rel-p4-mcp-conf", syncC, syncA, store.RelationConflictsWith)
		link("rel-p4-mcp-rel", syncR, syncA, store.RelationRelated)
		_ = nodeR

		getA := decode(call(getObs, map[string]any{"id": float64(nodeA)}))
		textA := getA["result"].(string)
		if !strings.Contains(textA, "Superseded by:") || !strings.Contains(textA, "Conflicts with:") {
			t.Errorf("expected both Superseded by and Conflicts with lines: %s", textA)
		}
		rawSum, err := json.Marshal(getA["relations_summary"])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawSum), "SECRET_NEIGHBOR_CONTENT") {
			t.Errorf("relations_summary hydrated neighbor body content: %s", rawSum)
		}

		// Compact search emits superseded_by=B; after deleting B, it omits superseded_by.
		s1 := decode(call(search, map[string]any{"query": "p4reltoken99", "project": "engram", "response_format": "compact"}))
		hit1 := s1["results"].([]any)[0].(map[string]any)
		if int64(hit1["superseded_by"].(float64)) != nodeB {
			t.Errorf("expected superseded_by=%d, got %#v", nodeB, hit1)
		}
		if err := s.DeleteObservation(nodeB, false); err != nil {
			t.Fatal(err)
		}
		s2 := decode(call(search, map[string]any{"query": "p4reltoken99", "project": "engram", "response_format": "compact"}))
		hit2 := s2["results"].([]any)[0].(map[string]any)
		if _, exists := hit2["superseded_by"]; exists {
			t.Errorf("deleted superseder leaked superseded_by: %#v", hit2)
		}

		// Related-only node omits Superseded by / Conflicts with lines.
		nodeRelOnly, syncRelOnly := saveNote("Node RelOnly", "body relonly", nil)
		link("rel-p4-mcp-only", syncRelOnly, syncC, store.RelationRelated)
		getRel := decode(call(getObs, map[string]any{"id": float64(nodeRelOnly)}))
		textRel := getRel["result"].(string)
		if strings.Contains(textRel, "Superseded by:") || strings.Contains(textRel, "Conflicts with:") {
			t.Errorf("related-only node should not render Superseded/Conflicts lines: %s", textRel)
		}
		rs := getRel["relations_summary"].(map[string]any)
		if len(rs["related_ids"].([]any)) != 1 {
			t.Errorf("expected 1 related_id, got %#v", rs)
		}
	})

	t.Run("core profile remains strictly 6 tools", func(t *testing.T) {
		if got := len(NewServerWithTools(s, ProfileCore).ListTools()); got != 6 {
			t.Fatalf("core profile tool count = %d, want 6", got)
		}
	})
}
