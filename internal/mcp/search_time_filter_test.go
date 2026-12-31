package mcp

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcppkg "github.com/mark3labs/mcp-go/mcp"
	_ "modernc.org/sqlite"
)

func setObsCreatedAtMCP(t *testing.T, dataDir string, id int64, createdAt string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE observations SET created_at = ?, updated_at = ? WHERE id = ?`, createdAt, createdAt, id); err != nil {
		t.Fatalf("update created_at: %v", err)
	}
}

func TestSearchTimeFilter_MCP(t *testing.T) {
	s, dir := newMCPTestStoreWithDataDir(t)
	if err := s.CreateSession("s-mcp-time", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	oldID, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-mcp-time",
		Type:      "decision",
		Title:     "Old chronofilter rule",
		Content:   "chronofilter january decision",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("AddObservation old: %v", err)
	}
	newID, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-mcp-time",
		Type:      "decision",
		Title:     "New chronofilter rule",
		Content:   "chronofilter august decision",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("AddObservation new: %v", err)
	}
	setObsCreatedAtMCP(t, dir, oldID, "2026-01-15 10:00:00")
	setObsCreatedAtMCP(t, dir, newID, "2026-08-12 22:30:00")

	handler := handleSearch(s, MCPConfig{}, NewSessionActivity(10*time.Minute))

	t.Run("legacy format filters to same-day UTC window", func(t *testing.T) {
		req := mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: map[string]any{
			"query":   "chronofilter",
			"project": "engram",
			"since":   "2026-08-12",
			"until":   "2026-08-12",
		}}}
		res, err := handler(context.Background(), req)
		if err != nil || res.IsError {
			t.Fatalf("search failed: err=%v res=%v", err, callResultText(t, res))
		}
		text := callResultText(t, res)
		if !strings.Contains(text, "New chronofilter rule") || strings.Contains(text, "Old chronofilter rule") {
			t.Fatalf("unexpected legacy results: %s", text)
		}
	})

	t.Run("compact format filters cleanly", func(t *testing.T) {
		req := mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: map[string]any{
			"query":           "chronofilter",
			"project":         "engram",
			"since":           "2026-01-01",
			"until":           "2026-01-31",
			"response_format": "compact",
		}}}
		res, err := handler(context.Background(), req)
		if err != nil || res.IsError {
			t.Fatalf("search compact failed: err=%v res=%v", err, callResultText(t, res))
		}
		body := callResultJSON(t, res)
		results, ok := body["results"].([]any)
		if !ok || len(results) != 1 {
			t.Fatalf("expected 1 compact result, got %+v", body["results"])
		}
		first, _ := results[0].(map[string]any)
		if first["title"] != "Old chronofilter rule" {
			t.Fatalf("got title %v, want Old chronofilter rule", first["title"])
		}
	})

	t.Run("invalid and inverted bounds return Invalid arguments", func(t *testing.T) {
		for _, args := range []map[string]any{
			{"query": "chronofilter", "project": "engram", "since": "not-a-date"},
			{"query": "chronofilter", "project": "engram", "since": "2026-09-01", "until": "2026-08-01"},
		} {
			req := mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}}
			res, err := handler(context.Background(), req)
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			text := callResultText(t, res)
			if !res.IsError || !strings.HasPrefix(text, "Invalid arguments:") {
				t.Fatalf("args=%v got IsError=%v text=%q, want Invalid arguments prefix", args, res.IsError, text)
			}
		}
	})
}
