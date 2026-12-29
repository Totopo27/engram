package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestRunEmbeddingsCommand_HelpAndValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runEmbeddingsCommand(store.Config{}, []string{"--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("help failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "engram embeddings backfill") {
		t.Fatalf("unexpected help text: %q", stdout.String())
	}

	cases := [][]string{
		{"unknown"},
		{"backfill", "--batch-size"},
		{"backfill", "--batch-size", "0"},
		{"backfill", "--batch-size=-5"},
		{"backfill", "--batch-size=abc"},
		{"backfill", "--project", "alpha", "--all"},
		{"backfill", "--unknown-flag"},
	}
	for _, args := range cases {
		if err := runEmbeddingsCommand(store.Config{}, args, &stdout, &stderr); err == nil {
			t.Errorf("expected error for args %v, got nil", args)
		}
	}

	t.Setenv("ENGRAM_EMBEDDING_URL", "")
	t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
	if err := runEmbeddingsCommand(store.FallbackConfig(t.TempDir()), []string{"backfill", "--all"}, &stdout, &stderr); err == nil {
		t.Fatal("expected missing env error")
	} else if !strings.Contains(err.Error(), "ENGRAM_EMBEDDING_URL") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunEmbeddingsCommand_BackfillIdempotent(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float64{1, 0, 0, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "cli-test-model",
			"data":  data,
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := store.FallbackConfig(dir)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.CreateSession("s1", "proj-a", dir); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for _, title := range []string{"alpha", "beta", "gamma"} {
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s1",
			Type:      "pattern",
			Title:     title,
			Content:   "content for " + title,
			Project:   "proj-a",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
	}
	_ = s.Close()

	prev := newEmbedderFromEnv
	newEmbedderFromEnv = func() (embed.Embedder, bool) {
		return embed.NewHTTPClient(embed.Config{
			URL:   srv.URL,
			Model: "cli-test-model",
		}), true
	}
	defer func() { newEmbedderFromEnv = prev }()

	var stdout, stderr bytes.Buffer
	if err := runEmbeddingsCommand(cfg, []string{"backfill", "--project", "proj-a", "--batch-size", "2"}, &stdout, &stderr); err != nil {
		t.Fatalf("first backfill: %v", err)
	}
	if !strings.Contains(stdout.String(), "scanned=3 embedded=3 skipped=0") {
		t.Fatalf("unexpected first backfill output: %q", stdout.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("HTTP calls = %d, want 2 (batch size 2 for 3 rows)", calls.Load())
	}

	stdout.Reset()
	if err := runEmbeddingsCommand(cfg, []string{"backfill", "--project", "proj-a", "--batch-size", "2"}, &stdout, &stderr); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if !strings.Contains(stdout.String(), "scanned=0 embedded=0 skipped=3") {
		t.Fatalf("unexpected second backfill output: %q", stdout.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 0 extra HTTP calls on idempotent rerun, got total %d", calls.Load())
	}
}

func TestTryStartEmbeddingWorker(t *testing.T) {
	s, err := store.New(store.FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Unattached embedder -> nil stop func (zero goroutines).
	if stop := tryStartEmbeddingWorker(t.Context(), s); stop != nil {
		stop()
		t.Fatal("expected nil stop func when embedder is not attached")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "cli-worker", "data": []any{}})
	}))
	defer srv.Close()

	s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "cli-worker"}))

	for _, val := range []string{"0", "false", "OFF", "no"} {
		t.Run("disabled_"+val, func(t *testing.T) {
			t.Setenv("ENGRAM_EMBEDDING_ASYNC", val)
			if stop := tryStartEmbeddingWorker(t.Context(), s); stop != nil {
				stop()
				t.Fatalf("expected nil stop func when ENGRAM_EMBEDDING_ASYNC=%q", val)
			}
		})
	}

	t.Run("enabled_by_default_starts_and_stops", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_ASYNC", "")
		stop := tryStartEmbeddingWorker(t.Context(), s)
		if stop == nil {
			t.Fatal("expected non-nil stop func when embedder attached")
		}
		stop()
		stop()
	})
}

func TestAttachEnvEmbedder_MinScoreOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "ovr-cli",
			"data":  []map[string]any{{"index": 0, "embedding": []float64{1, 0, 0, 0}}},
		})
	}))
	defer srv.Close()

	seed := func(t *testing.T) (*store.Store, int64) {
		t.Helper()
		s, err := store.New(store.FallbackConfig(t.TempDir()))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := s.CreateSession("s-ovr", "proj", t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		id, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s-ovr",
			Type:      "pattern",
			Title:     "Override target",
			Content:   "Unrelated body words.",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		// Cosine similarity with [1, 0, 0, 0] is 0.50.
		if err := s.SetObservationEmbedding(id, "ovr-cli", []float32{0.5, 0.8660254, 0, 0}); err != nil {
			t.Fatalf("SetObservationEmbedding: %v", err)
		}
		return s, id
	}

	t.Setenv("ENGRAM_EMBEDDING_URL", srv.URL)
	t.Setenv("ENGRAM_EMBEDDING_MODEL", "ovr-cli")

	t.Run("high_threshold_filters_0.50_hit", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_MIN_SCORE", "0.95")
		s, _ := seed(t)
		attachEnvEmbedder(s)
		hits, meta, err := s.SearchHybridPreviewsContext(t.Context(), "semantic query", store.SearchOptions{
			Project: "proj", Scope: "project", Limit: 5,
		})
		if err != nil || meta.SearchMode != store.SearchModeHybrid {
			t.Fatalf("unexpected meta=%+v err=%v", meta, err)
		}
		if len(hits) != 0 {
			t.Fatalf("expected 0 hits with ENGRAM_EMBEDDING_MIN_SCORE=0.95, got %+v", hits)
		}
	})

	t.Run("lower_threshold_keeps_0.50_hit", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_MIN_SCORE", "0.40")
		s, id := seed(t)
		attachEnvEmbedder(s)
		hits, meta, err := s.SearchHybridPreviewsContext(t.Context(), "semantic query", store.SearchOptions{
			Project: "proj", Scope: "project", Limit: 5,
		})
		if err != nil || meta.SearchMode != store.SearchModeHybrid {
			t.Fatalf("unexpected meta=%+v err=%v", meta, err)
		}
		if len(hits) != 1 || hits[0].ID != id {
			t.Fatalf("expected hit %d with ENGRAM_EMBEDDING_MIN_SCORE=0.40, got %+v", id, hits)
		}
	})
}
