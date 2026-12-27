package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestP5_CLIEmbeddingsBackfill_AdversarialFlagsAndEndToEnd(t *testing.T) {
	cfg := store.FallbackConfig(t.TempDir())

	t.Run("help variants succeed without env or store", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
		for _, args := range [][]string{{}, {"--help"}, {"-h"}, {"backfill", "--help"}, {"backfill", "-h"}} {
			var out, errBuf bytes.Buffer
			if err := runEmbeddingsCommand(cfg, args, &out, &errBuf); err != nil {
				t.Errorf("args=%v failed: %v", args, err)
			}
			if !strings.Contains(out.String(), "engram embeddings backfill") {
				t.Errorf("args=%v missing usage text: %q", args, out.String())
			}
		}
	})

	t.Run("flag validation error matrix", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:1")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "m1")
		cases := [][]string{
			{"status"},
			{"backfill", "--unknown"},
			{"backfill", "--all", "--project", "alpha"},
			{"backfill", "--project="},
			{"backfill", "--project", "--all"},
			{"backfill", "--batch-size", "0"},
			{"backfill", "--batch-size", "-1"},
			{"backfill", "--batch-size", "abc"},
			{"backfill", "--batch-size"},
			{"backfill", "--batch-size=0"},
		}
		for _, args := range cases {
			var out, errBuf bytes.Buffer
			if err := runEmbeddingsCommand(cfg, args, &out, &errBuf); err == nil {
				t.Errorf("args=%v expected error, got nil", args)
			}
		}
		t.Setenv("ENGRAM_EMBEDDING_URL", "")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
		var out, errBuf bytes.Buffer
		if err := runEmbeddingsCommand(cfg, []string{"backfill", "--all"}, &out, &errBuf); err == nil {
			t.Error("missing env vars expected error")
		}
	})

	t.Run("end-to-end project and all backfill idempotency", func(t *testing.T) {
		dataDir := t.TempDir()
		sCfg := store.FallbackConfig(dataDir)
		s, err := store.New(sCfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("p5-cli-a", "alpha", "/tmp/alpha"); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("p5-cli-b", "beta", "/tmp/beta"); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			if _, err := s.AddObservation(store.AddObservationParams{
				SessionID: "p5-cli-a", Type: "decision", Title: fmt.Sprintf("Alpha note %d", i+1), Content: fmt.Sprintf("Alpha content %d.", i+1), Project: "alpha", Scope: "project",
			}); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			if _, err := s.AddObservation(store.AddObservationParams{
				SessionID: "p5-cli-b", Type: "decision", Title: fmt.Sprintf("Beta note %d", i+1), Content: fmt.Sprintf("Beta content %d.", i+1), Project: "beta", Scope: "project",
			}); err != nil {
				t.Fatal(err)
			}
		}
		_ = s.Close()

		var batches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			batches.Add(1)
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(req.Input) > 2 {
				t.Errorf("batch size exceeded 2: got %d", len(req.Input))
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float64 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				data[i] = item{Index: i, Embedding: []float64{1, 0, 0, 0}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "data": data})
		}))
		defer srv.Close()

		t.Setenv("ENGRAM_EMBEDDING_URL", srv.URL)
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "m-cli")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "2000")

		var out1, err1 bytes.Buffer
		if err := runEmbeddingsCommand(sCfg, []string{"backfill", "--project=alpha", "--batch-size=2"}, &out1, &err1); err != nil {
			t.Fatalf("first alpha backfill failed: %v", err)
		}
		if !strings.Contains(out1.String(), "scanned=3 embedded=3 skipped=0") || batches.Load() != 2 {
			t.Fatalf("first alpha output=%q batches=%d", out1.String(), batches.Load())
		}

		// Second alpha run is idempotent.
		var out2, err2 bytes.Buffer
		if err := runEmbeddingsCommand(sCfg, []string{"backfill", "--project", "alpha", "--batch-size", "2"}, &out2, &err2); err != nil {
			t.Fatalf("second alpha backfill failed: %v", err)
		}
		if !strings.Contains(out2.String(), "scanned=0 embedded=0 skipped=3") {
			t.Fatalf("second alpha output=%q", out2.String())
		}

		// --all embeds only remaining 2 beta rows and skips 3 alpha rows.
		var out3, err3 bytes.Buffer
		if err := runEmbeddingsCommand(sCfg, []string{"backfill", "--all", "--batch-size", "2"}, &out3, &err3); err != nil {
			t.Fatalf("all backfill failed: %v", err)
		}
		if !strings.Contains(out3.String(), "scanned=2 embedded=2 skipped=3") {
			t.Fatalf("all backfill output=%q", out3.String())
		}
	})
}
