package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

type p5MCPFakeEmbedder struct {
	model string
	fn    func(ctx context.Context, inputs []string) ([][]float32, error)
}

func (f *p5MCPFakeEmbedder) Model() string { return f.model }
func (f *p5MCPFakeEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	return f.fn(ctx, inputs)
}

func TestP5_MCPHybridSearch_DisabledHybridAndAllFallbackReasons(t *testing.T) {
	s := newMCPTestStore(t)
	if err := s.CreateSession("p5-mcp", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	id1, err := s.AddObservation(store.AddObservationParams{
		SessionID: "p5-mcp", Type: "decision", Title: "Hybrid target note",
		Content: "mcpp5tok payload for hybrid test.", Project: "engram", Scope: "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := MCPConfig{DefaultProject: "engram"}
	activity := NewSessionActivity(time.Hour)
	search := handleSearch(s, cfg, activity)
	ctx := context.Background()

	call := func(args map[string]any) (map[string]any, string) {
		t.Helper()
		res, err := search(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil {
			t.Fatalf("search err: %v", err)
		}
		if res.IsError {
			t.Fatalf("search tool error: %s", res.Content[0].(mcp.TextContent).Text)
		}
		raw := res.Content[0].(mcp.TextContent).Text
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
		return env, env["result"].(string)
	}

	t.Run("disabled omits search_mode and fallback_reason", func(t *testing.T) {
		for _, tc := range []map[string]any{
			{"query": "mcpp5tok", "project": "engram"},
			{"query": "mcpp5tok", "project": "engram", "response_format": "compact"},
			{"query": "nonexistentxyz999", "project": "engram"},
		} {
			env, txt := call(tc)
			if _, ok := env["search_mode"]; ok {
				t.Errorf("disabled search leaked search_mode: %#v", env)
			}
			if _, ok := env["fallback_reason"]; ok {
				t.Errorf("disabled search leaked fallback_reason: %#v", env)
			}
			if strings.Contains(txt, "search_mode:") {
				t.Errorf("disabled search text leaked tag: %s", txt)
			}
		}
	})

	t.Run("hybrid success emits search_mode=hybrid without fallback_reason", func(t *testing.T) {
		if err := s.SetObservationEmbedding(id1, "m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
		s.SetEmbedder(&p5MCPFakeEmbedder{
			model: "m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0}}, nil
			},
		})
		for _, tc := range []map[string]any{
			{"query": "mcpp5tok", "project": "engram"},
			{"query": "mcpp5tok", "project": "engram", "response_format": "compact"},
		} {
			env, txt := call(tc)
			if env["search_mode"] != store.SearchModeHybrid {
				t.Errorf("expected search_mode=hybrid, got %#v", env)
			}
			if _, ok := env["fallback_reason"]; ok {
				t.Errorf("hybrid success leaked fallback_reason: %#v", env)
			}
			if strings.Contains(txt, "[search_mode: lexical_fallback") {
				t.Errorf("hybrid success leaked fallback tag: %s", txt)
			}
		}
	})

	t.Run("all fallback reasons on hit and 0-hit queries", func(t *testing.T) {
		id2, err := s.AddObservation(store.AddObservationParams{
			SessionID: "p5-mcp", Type: "decision", Title: "Unembedded note A",
			Content: "No vec A.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		id3, err := s.AddObservation(store.AddObservationParams{
			SessionID: "p5-mcp", Type: "decision", Title: "Unembedded note B",
			Content: "No vec B.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = id2
		_ = id3

		cases := []struct {
			name   string
			model  string
			fn     func(context.Context, []string) ([][]float32, error)
			reason string
		}{
			{"timeout", "m1", func(context.Context, []string) ([][]float32, error) { return nil, context.DeadlineExceeded }, embed.ReasonTimeout},
			{"http_error", "m1", func(context.Context, []string) ([][]float32, error) { return nil, &embed.EmbedError{Reason: embed.ReasonHTTPError, StatusCode: 503} }, embed.ReasonHTTPError},
			{"model_mismatch", "m-other", func(context.Context, []string) ([][]float32, error) { return [][]float32{{1, 0, 0, 0}}, nil }, embed.ReasonModelMismatch},
			{"insufficient_coverage", "m1", func(context.Context, []string) ([][]float32, error) { return [][]float32{{1, 0, 0, 0}}, nil }, embed.ReasonInsufficientCoverage},
		}
		for _, tc := range cases {
			s.SetEmbedder(&p5MCPFakeEmbedder{model: tc.model, fn: tc.fn})
			for _, q := range []string{"mcpp5tok", "nonexistentxyz999"} {
				env, txt := call(map[string]any{"query": q, "project": "engram", "response_format": "compact"})
				wantTag := "[search_mode: lexical_fallback | reason: " + tc.reason + "]"
				if env["search_mode"] != store.SearchModeLexicalFallback || env["fallback_reason"] != tc.reason || !strings.Contains(txt, wantTag) {
					t.Errorf("%s q=%q got mode=%v reason=%v txt=%q, want tag %q", tc.name, q, env["search_mode"], env["fallback_reason"], txt, wantTag)
				}
			}
		}

		// Dimension mismatch needs >=50% coverage so test with 2 embedded rows of wrong dim.
		_ = s.SetObservationEmbedding(id2, "m1", []float32{1, 0, 0, 0})
		s.SetEmbedder(&p5MCPFakeEmbedder{
			model: "m1",
			fn: func(context.Context, []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0, 0, 0, 0, 0}}, nil
			},
		})
		for _, q := range []string{"mcpp5tok", "nonexistentxyz999"} {
			env, txt := call(map[string]any{"query": q, "project": "engram", "response_format": "compact"})
			wantTag := "[search_mode: lexical_fallback | reason: " + embed.ReasonDimensionMismatch + "]"
			if env["search_mode"] != store.SearchModeLexicalFallback || env["fallback_reason"] != embed.ReasonDimensionMismatch || !strings.Contains(txt, wantTag) {
				t.Errorf("dimension_mismatch q=%q got mode=%v reason=%v txt=%q", q, env["search_mode"], env["fallback_reason"], txt)
			}
		}
	})

	t.Run("core profile remains strictly 6 tools", func(t *testing.T) {
		if got := len(NewServerWithTools(s, ProfileCore).ListTools()); got != 6 {
			t.Fatalf("core profile tool count = %d, want 6", got)
		}
	})
}
