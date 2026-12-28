package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

type serverFakeEmbedder struct {
	model string
	fn    func(ctx context.Context, inputs []string) ([][]float32, error)
}

func (f *serverFakeEmbedder) Model() string { return f.model }

func (f *serverFakeEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	return f.fn(ctx, inputs)
}

func TestHandleSearchHybrid(t *testing.T) {
	setup := func(t *testing.T) (*store.Store, http.Handler, int64) {
		t.Helper()
		st := newServerTestStore(t)
		h := New(st, 0).Handler()
		if err := st.CreateSession("sess-hyb", "proj-hyb", "/tmp/proj-hyb"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := st.AddObservation(store.AddObservationParams{
			SessionID: "sess-hyb",
			Type:      "architecture",
			Title:     "Distributed consensus notes",
			Content:   "Raft leader election quorum timeout settings for production cluster.",
			Project:   "proj-hyb",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		return st, h, id
	}

	t.Run("disabled_preserves_lexical_contract", func(t *testing.T) {
		_, h, _ := setup(t)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=quorum&project=proj-hyb&response_format=compact", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("compact status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var compactBody map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &compactBody); err != nil {
			t.Fatalf("decode compact: %v", err)
		}
		if _, exists := compactBody["search_mode"]; exists {
			t.Fatalf("unexpected search_mode key when embedder disabled: %+v", compactBody)
		}
		if _, exists := compactBody["fallback_reason"]; exists {
			t.Fatalf("unexpected fallback_reason key when embedder disabled: %+v", compactBody)
		}
		hits, ok := compactBody["results"].([]any)
		if !ok || len(hits) != 1 {
			t.Fatalf("expected 1 compact lexical hit, got %+v", compactBody["results"])
		}

		fullRec := httptest.NewRecorder()
		h.ServeHTTP(fullRec, httptest.NewRequest(http.MethodGet, "/search?q=quorum&project=proj-hyb", nil))
		if fullRec.Code != http.StatusOK {
			t.Fatalf("full status = %d, want 200 (body=%s)", fullRec.Code, fullRec.Body.String())
		}
		var fullHits []store.SearchResult
		if err := json.Unmarshal(fullRec.Body.Bytes(), &fullHits); err != nil {
			t.Fatalf("decode full: %v", err)
		}
		if len(fullHits) != 1 || fullHits[0].SessionID != "sess-hyb" {
			t.Fatalf("unexpected full lexical hits: %+v", fullHits)
		}
	})

	t.Run("compact_hybrid_finds_semantic_hit", func(t *testing.T) {
		st, h, obsID := setup(t)
		if err := st.SetObservationEmbedding(obsID, "fake-m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("set embedding: %v", err)
		}
		st.SetEmbedder(&serverFakeEmbedder{
			model: "fake-m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0}}, nil
			},
		})

		q := url.QueryEscape("coordinacion de nodos sin solapamiento")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q="+q+"&project=proj-hyb&response_format=compact", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["search_mode"] != store.SearchModeHybrid {
			t.Fatalf("search_mode = %v, want %q", body["search_mode"], store.SearchModeHybrid)
		}
		if _, exists := body["fallback_reason"]; exists {
			t.Fatalf("unexpected fallback_reason on hybrid hit: %+v", body)
		}
		hits, ok := body["results"].([]any)
		if !ok || len(hits) != 1 {
			t.Fatalf("expected 1 semantic hit, got %+v", body["results"])
		}
		first, _ := hits[0].(map[string]any)
		if int64(first["id"].(float64)) != obsID {
			t.Fatalf("hit id = %v, want %d", first["id"], obsID)
		}
	})

	t.Run("compact_fallback_exposes_reason", func(t *testing.T) {
		st, h, obsID := setup(t)
		if err := st.SetObservationEmbedding(obsID, "fake-m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("set embedding: %v", err)
		}
		st.SetEmbedder(&serverFakeEmbedder{
			model: "fake-m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return nil, context.DeadlineExceeded
			},
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=quorum&project=proj-hyb&response_format=compact", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body["search_mode"] != store.SearchModeLexicalFallback {
			t.Fatalf("search_mode = %v, want %q", body["search_mode"], store.SearchModeLexicalFallback)
		}
		if body["fallback_reason"] != embed.ReasonTimeout {
			t.Fatalf("fallback_reason = %v, want %q", body["fallback_reason"], embed.ReasonTimeout)
		}
		hits, ok := body["results"].([]any)
		if !ok || len(hits) != 1 {
			t.Fatalf("expected 1 lexical fallback hit, got %+v", body["results"])
		}
	})

	t.Run("default_full_results_hybrid_and_fallback", func(t *testing.T) {
		st, h, obsID := setup(t)
		if err := st.SetObservationEmbedding(obsID, "fake-m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("set embedding: %v", err)
		}
		st.SetEmbedder(&serverFakeEmbedder{
			model: "fake-m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0}}, nil
			},
		})

		q := url.QueryEscape("coordinacion de nodos sin solapamiento")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q="+q+"&project=proj-hyb", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("hybrid full status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var hits []store.SearchResult
		if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
			t.Fatalf("decode hybrid full: %v", err)
		}
		if len(hits) != 1 || hits[0].ID != obsID {
			t.Fatalf("expected full hybrid hit %d, got %+v", obsID, hits)
		}
		if hits[0].SessionID != "sess-hyb" || !strings.Contains(hits[0].Content, "Raft leader election") {
			t.Fatalf("expected full observation fields, got %+v", hits[0])
		}
		if hits[0].Rank >= 0 {
			t.Fatalf("expected negative hybrid rank, got %v", hits[0].Rank)
		}

		// When embedder fails, default /search degrades cleanly to lexical full results with HTTP 200.
		st.SetEmbedder(&serverFakeEmbedder{
			model: "fake-m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return nil, context.DeadlineExceeded
			},
		})
		fbRec := httptest.NewRecorder()
		h.ServeHTTP(fbRec, httptest.NewRequest(http.MethodGet, "/search?q=quorum&project=proj-hyb", nil))
		if fbRec.Code != http.StatusOK {
			t.Fatalf("fallback full status = %d, want 200 (body=%s)", fbRec.Code, fbRec.Body.String())
		}
		var fbHits []store.SearchResult
		if err := json.Unmarshal(fbRec.Body.Bytes(), &fbHits); err != nil {
			t.Fatalf("decode fallback full: %v", err)
		}
		if len(fbHits) != 1 || fbHits[0].ID != obsID {
			t.Fatalf("expected lexical fallback hit %d, got %+v", obsID, fbHits)
		}
	})

	t.Run("error_paths_with_embedder", func(t *testing.T) {
		st, h, _ := setup(t)
		st.SetEmbedder(&serverFakeEmbedder{
			model: "fake-m1",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0}}, nil
			},
		})

		badMode := httptest.NewRecorder()
		h.ServeHTTP(badMode, httptest.NewRequest(http.MethodGet, "/search?q=quorum&project=proj-hyb&match_mode=bogus", nil))
		if badMode.Code != http.StatusBadRequest {
			t.Fatalf("invalid match_mode status = %d, want 400", badMode.Code)
		}

		oversized := strings.Repeat("a", 65_537)
		tooLarge := httptest.NewRecorder()
		h.ServeHTTP(tooLarge, httptest.NewRequest(http.MethodGet, "/search?q="+oversized+"&project=proj-hyb", nil))
		if tooLarge.Code != http.StatusBadRequest {
			t.Fatalf("oversized full query status = %d, want 400 (body=%s)", tooLarge.Code, tooLarge.Body.String())
		}

		tooLargeCompact := httptest.NewRecorder()
		h.ServeHTTP(tooLargeCompact, httptest.NewRequest(http.MethodGet, "/search?q="+oversized+"&project=proj-hyb&response_format=compact", nil))
		if tooLargeCompact.Code != http.StatusBadRequest {
			t.Fatalf("oversized compact query status = %d, want 400 (body=%s)", tooLargeCompact.Code, tooLargeCompact.Body.String())
		}
	})
}
