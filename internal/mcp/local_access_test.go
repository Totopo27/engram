package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcppkg "github.com/mark3labs/mcp-go/mcp"
)

func TestLocalAccess_MCP(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("la-mcp", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddObservation(store.AddObservationParams{
		SessionID: "la-mcp",
		Project:   "engram",
		Type:      "decision",
		Title:     "Review usage signal",
		Content:   "Verify local-only usage tracking across MCP.",
	})
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.DB().Exec(`UPDATE observations SET review_after = ? WHERE id = ?`, past, id); err != nil {
		t.Fatal(err)
	}

	// Internal pin must NOT increment access counts.
	pinRes, err := handlePin(s, true)(context.Background(), mcppkg.CallToolRequest{
		Params: mcppkg.CallToolParams{Arguments: map[string]any{"id": float64(id)}},
	})
	if err != nil || pinRes.IsError {
		t.Fatalf("handlePin failed: err=%v res=%+v", err, pinRes)
	}
	stats, err := s.GetObservationLocalAccess([]int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 0 {
		t.Fatalf("mem_pin must not record local access, got %+v", stats)
	}

	// Three explicit mem_get_observation calls promote usage_signal to active_local.
	getObs := handleGetObservation(s, MCPConfig{})
	for i := 0; i < 3; i++ {
		res, err := getObs(context.Background(), mcppkg.CallToolRequest{
			Params: mcppkg.CallToolParams{Arguments: map[string]any{"id": float64(id), "project": "engram"}},
		})
		if err != nil || res.IsError {
			t.Fatalf("handleGetObservation #%d failed: err=%v res=%+v", i, err, res)
		}
	}

	// mem_review action=list must still show the needs_review item with access telemetry.
	revRes, err := handleReview(s, MCPConfig{})(context.Background(), mcppkg.CallToolRequest{
		Params: mcppkg.CallToolParams{Arguments: map[string]any{"action": "list", "project": "engram", "limit": 5.0}},
	})
	if err != nil || revRes.IsError {
		t.Fatalf("handleReview list failed: err=%v res=%+v", err, revRes)
	}
	raw := callResultText(t, revRes)
	var body struct {
		Result       string           `json:"result"`
		Observations []map[string]any `json:"observations"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Observations) != 1 {
		t.Fatalf("expected 1 needs_review observation (must not auto-hide), got %d", len(body.Observations))
	}
	entry := body.Observations[0]
	if entry["state"] != store.ObservationStateNeedsReview {
		t.Errorf("state = %v, want needs_review", entry["state"])
	}
	if entry["access_count"] != float64(3) {
		t.Errorf("access_count = %v, want 3", entry["access_count"])
	}
	if entry["usage_signal"] != store.UsageSignalActiveLocal {
		t.Errorf("usage_signal = %v, want %s", entry["usage_signal"], store.UsageSignalActiveLocal)
	}
	if entry["last_accessed_at"] == "" || entry["last_accessed_at"] == nil {
		t.Errorf("missing last_accessed_at in %+v", entry)
	}
	if !strings.Contains(body.Result, "accesses: 3 (active_local)") {
		t.Errorf("review text missing access suffix: %q", body.Result)
	}
}
