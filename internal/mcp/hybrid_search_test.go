package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

func callSearchForHybridTest(t *testing.T, s *store.Store, args map[string]any) (*mcp.CallToolResult, map[string]any, string) {
	t.Helper()
	handler := handleSearch(s, MCPConfig{DefaultProject: "proj"}, NewSessionActivity(time.Hour))
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handleSearch error: %v", err)
	}
	var env map[string]any
	var text string
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(mcp.TextContent); ok {
			text = tc.Text
			if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
				t.Fatalf("unmarshal envelope JSON %q: %v", tc.Text, err)
			}
			if r, ok := env["result"].(string); ok {
				text = r
			}
		}
	}
	return res, env, text
}

func TestMCPSearch_HybridOptInAndFallback(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("mcp-hyb-s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id1, err := s.AddObservation(store.AddObservationParams{
		SessionID: "mcp-hyb-s1",
		Type:      "pattern",
		Title:     "Invalidación de caché en Redis",
		Content:   "Purgar claves obsoletas tras migración de esquema.",
		Project:   "proj",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if err := s.SetObservationEmbedding(id1, "mcp-model", []float32{1, 0, 0, 0}); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	t.Run("disabled default emits zero search_mode keys", func(t *testing.T) {
		_, env, text := callSearchForHybridTest(t, s, map[string]any{
			"query":   "Redis",
			"project": "proj",
		})
		if _, ok := env["search_mode"]; ok {
			t.Fatalf("expected no search_mode key when disabled, got %v", env)
		}
		if _, ok := env["fallback_reason"]; ok {
			t.Fatalf("expected no fallback_reason key when disabled, got %v", env)
		}
		if strings.Contains(text, "search_mode:") {
			t.Fatalf("unexpected fallback banner in text when disabled: %q", text)
		}
	})

	t.Run("enabled hybrid returns zero-overlap semantic match and omits embedding fields", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"model":"mcp-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
		}))
		defer srv.Close()
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "mcp-model", Timeout: time.Second}))
		defer s.SetEmbedder(nil)

		_, env, text := callSearchForHybridTest(t, s, map[string]any{
			"query":   "cache eviction policy",
			"project": "proj",
		})
		if env["search_mode"] != store.SearchModeHybrid {
			t.Fatalf("search_mode = %v, want %q", env["search_mode"], store.SearchModeHybrid)
		}
		if _, ok := env["fallback_reason"]; ok {
			t.Fatalf("unexpected fallback_reason on hybrid hit: %v", env["fallback_reason"])
		}
		if !strings.Contains(text, "Redis") {
			t.Fatalf("expected semantic match in text, got: %q", text)
		}
		raw, _ := json.Marshal(env)
		for _, forbidden := range []string{"embedding", "embedding_model", "embedding_created_at"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("MCP search output leaked %q: %s", forbidden, string(raw))
			}
		}

		// Also check mem_get_observation omits embedding fields.
		getHandler := handleGetObservation(s, MCPConfig{DefaultProject: "proj"}, NewSessionActivity(time.Hour))
		getReq := mcp.CallToolRequest{}
		getReq.Params.Arguments = map[string]any{"id": float64(id1)}
		getRes, err := getHandler(context.Background(), getReq)
		if err != nil {
			t.Fatalf("handleGetObservation: %v", err)
		}
		getRaw, _ := json.Marshal(getRes)
		for _, forbidden := range []string{"embedding", "embedding_model", "embedding_created_at"} {
			if strings.Contains(string(getRaw), forbidden) {
				t.Fatalf("MCP mem_get_observation leaked %q: %s", forbidden, string(getRaw))
			}
		}
	})

	t.Run("enabled timeout falls back explicitly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(120 * time.Millisecond)
			_, _ = w.Write([]byte(`{"model":"mcp-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
		}))
		defer srv.Close()
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "mcp-model", Timeout: 30 * time.Millisecond}))
		defer s.SetEmbedder(nil)

		_, env, text := callSearchForHybridTest(t, s, map[string]any{
			"query":   "Redis",
			"project": "proj",
		})
		if env["search_mode"] != store.SearchModeLexicalFallback || env["fallback_reason"] != embed.ReasonTimeout {
			t.Fatalf("expected lexical_fallback/timeout, got %v", env)
		}
		if !strings.Contains(text, "search_mode: lexical_fallback | reason: timeout") {
			t.Fatalf("expected explicit fallback banner in text, got: %q", text)
		}
	})

	t.Run("enabled http 500 falls back explicitly on compact format", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}))
		defer srv.Close()
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "mcp-model", Timeout: time.Second}))
		defer s.SetEmbedder(nil)

		_, env, text := callSearchForHybridTest(t, s, map[string]any{
			"query":           "Redis",
			"project":         "proj",
			"response_format": "compact",
		})
		if env["search_mode"] != store.SearchModeLexicalFallback || env["fallback_reason"] != embed.ReasonHTTPError {
			t.Fatalf("expected lexical_fallback/http_error, got %v", env)
		}
		if !strings.Contains(text, "search_mode: lexical_fallback | reason: http_error") {
			t.Fatalf("expected explicit fallback banner in compact text, got: %q", text)
		}
	})
}
