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

func TestExpiryAnd1HopMCPAndReplayAB(t *testing.T) {
	s := newMCPTestStore(t)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	s.SetNowFunc(func() time.Time { return now })

	if err := s.CreateSession("s-mcp-p4", "engram", "/tmp/engram"); err != nil {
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

	// Reject simultaneous ttl and expires_at.
	bad := call(save, map[string]any{
		"title":      "Conflict expiry",
		"content":    "Should fail.",
		"project":    "engram",
		"session_id": "s-mcp-p4",
		"ttl":        "24h",
		"expires_at": "2026-06-02T12:00:00Z",
	})
	if !bad.IsError {
		t.Fatalf("expected error on ttl+expires_at conflict, got %s", textOf(bad))
	}

	// Save ephemeral note with 24h TTL.
	ephemEnv := decode(call(save, map[string]any{
		"title":      "Ephemeral workaround tempflag99",
		"content":    "Temporary flag tempflag99 for sprint rollout.",
		"type":       "config",
		"project":    "engram",
		"session_id": "s-mcp-p4",
		"ttl":        "24h",
	}))
	ephemID := int64(ephemEnv["id"].(float64))

	// Advance clock past TTL.
	now = t0.Add(24*time.Hour + time.Minute)
	missSearch := textOf(call(search, map[string]any{"query": "tempflag99", "project": "engram", "response_format": "compact"}))
	if strings.Contains(missSearch, "tempflag99") && !strings.Contains(missSearch, "No memories found") {
		t.Fatalf("expired observation leaked into default mem_search: %s", missSearch)
	}
	hitSearch := decode(call(search, map[string]any{"query": "tempflag99", "project": "engram", "response_format": "compact", "include_expired": true}))
	if len(hitSearch["results"].([]any)) != 1 {
		t.Fatalf("include_expired=true failed to recover observation: %#v", hitSearch)
	}

	missCtx := textOf(call(ctxTool, map[string]any{"project": "engram"}))
	if strings.Contains(missCtx, "Ephemeral workaround tempflag99") {
		t.Fatalf("expired observation leaked into default mem_context: %s", missCtx)
	}
	hitCtx := textOf(call(ctxTool, map[string]any{"project": "engram", "include_expired": true}))
	if !strings.Contains(hitCtx, "Ephemeral workaround tempflag99") {
		t.Fatalf("include_expired=true failed to recover observation in mem_context: %s", hitCtx)
	}

	// Clear expiry via mem_update expires_at="".
	updRes := call(update, map[string]any{
		"id":               float64(ephemID),
		"expected_project": "engram",
		"expires_at":       "",
	})
	if updRes.IsError {
		t.Fatalf("clear expires_at failed: %s", textOf(updRes))
	}
	restoredSearch := decode(call(search, map[string]any{"query": "tempflag99", "project": "engram", "response_format": "compact"}))
	if len(restoredSearch["results"].([]any)) != 1 {
		t.Fatalf("cleared observation should reappear in default search: %#v", restoredSearch)
	}

	// Isolated observation omits relations_summary (0 extra bytes).
	isoGet := decode(call(getObs, map[string]any{"id": float64(ephemID)}))
	if _, exists := isoGet["relations_summary"]; exists {
		t.Fatalf("isolated observation must omit relations_summary: %#v", isoGet)
	}

	// Replay A/B: superseded decision A <-supersedes- B.
	envA := decode(call(save, map[string]any{
		"title":      "Staging ingress timeout old",
		"content":    "ingressreplay42 timeout set to 15s.",
		"type":       "decision",
		"project":    "engram",
		"session_id": "s-mcp-p4",
	}))
	envB := decode(call(save, map[string]any{
		"title":      "Staging ingress timeout current",
		"content":    "Timeout raised to 60s after load testing.",
		"type":       "decision",
		"project":    "engram",
		"session_id": "s-mcp-p4",
	}))
	idA := int64(envA["id"].(float64))
	idB := int64(envB["id"].(float64))
	obsA, err := s.GetObservation(idA)
	if err != nil {
		t.Fatal(err)
	}
	obsB, err := s.GetObservation(idB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveRelation(store.SaveRelationParams{SyncID: "rel-replay-ba", SourceID: obsB.SyncID, TargetID: obsA.SyncID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JudgeRelation(store.JudgeRelationParams{JudgmentID: "rel-replay-ba", Relation: store.RelationSupersedes}); err != nil {
		t.Fatal(err)
	}

	// mem_context must NOT expand relations_summary.
	ctxOut := textOf(call(ctxTool, map[string]any{"project": "engram"}))
	if strings.Contains(ctxOut, "relations_summary") {
		t.Fatalf("mem_context must not expand relations_summary: %s", ctxOut)
	}

	// Replay A (without superseded_by hint): agent gets hit A, reads A (call 1), then discovers B and reads B (call 2).
	// Replay B (with superseded_by hint on compact search): agent jumps directly to mem_get_observation(B) (1 follow-up call = -50%).
	searchEnv := decode(call(search, map[string]any{"query": "ingressreplay42", "project": "engram", "response_format": "compact"}))
	items := searchEnv["results"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 compact search hit (A), got %#v", items)
	}
	hitA := items[0].(map[string]any)
	supID := int64(hitA["superseded_by"].(float64))
	if supID != idB {
		t.Fatalf("expected superseded_by=%d on compact search hit A, got %#v", idB, hitA)
	}

	followUpCallsWithHint := 0
	var gotB map[string]any
	if supID > 0 {
		followUpCallsWithHint++
		gotB = decode(call(getObs, map[string]any{"id": float64(supID)}))
	}
	if followUpCallsWithHint != 1 || !strings.Contains(gotB["result"].(string), "60s") {
		t.Fatalf("expected 1-call resolution of B (60s), got calls=%d resp=%#v", followUpCallsWithHint, gotB)
	}

	// mem_get_observation(A) also exposes 1-hop relations_summary pointing to B.
	getA := decode(call(getObs, map[string]any{"id": float64(idA)}))
	if _, exists := getA["relations_summary"]; !exists || !strings.Contains(getA["result"].(string), "Superseded by:") {
		t.Fatalf("mem_get_observation(A) missing 1-hop relations_summary: %#v", getA)
	}
}
