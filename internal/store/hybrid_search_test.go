package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

type evalEmbeddingsManifest struct {
	SchemaVersion int            `json:"schema_version"`
	Model         string         `json:"model"`
	Dims          int            `json:"dims"`
	Source        string         `json:"source"`
	Docs          map[string]int `json:"docs"`
	Queries       map[string]int `json:"queries"`
	ZeroOverlap   []struct {
		ID       string `json:"id"`
		Lang     string `json:"lang"`
		Query    string `json:"query"`
		TargetID string `json:"target_doc_id"`
	} `json:"zero_overlap_queries"`
}

type fixtureEmbedder struct {
	model string
	byTxt map[string][]float32
}

func (f *fixtureEmbedder) Model() string { return f.model }

func (f *fixtureEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i, txt := range inputs {
		v, ok := f.byTxt[txt]
		if !ok {
			return nil, &embed.EmbedError{Reason: embed.ReasonInvalidResponse, Message: "missing fixture vector for " + txt}
		}
		out[i] = v
	}
	return out, nil
}

func loadEvalEmbeddings(t *testing.T) (evalEmbeddingsManifest, []byte) {
	t.Helper()
	var m evalEmbeddingsManifest
	readEvalJSON(t, filepath.Join("testdata", "eval_embeddings_384.json"), &m)
	bin, err := os.ReadFile(filepath.Join("testdata", "eval_embeddings_384.bin"))
	if err != nil {
		t.Fatalf("read eval_embeddings_384.bin: %v", err)
	}
	return m, bin
}

func sliceFixtureVec(t *testing.T, bin []byte, offset, dims int) []float32 {
	t.Helper()
	end := offset + dims*4
	if offset < 0 || end > len(bin) {
		t.Fatalf("fixture offset [%d:%d] out of range (len=%d)", offset, end, len(bin))
	}
	v, err := embed.DecodeVector(bin[offset:end])
	if err != nil {
		t.Fatalf("DecodeVector fixture offset %d: %v", offset, err)
	}
	return v
}

func TestStoreDisabledEmbeddingsSpawnsZeroGoroutines(t *testing.T) {
	s := newTestStore(t)
	if s.Embedder() != nil {
		t.Fatal("expected nil embedder by default")
	}
	// Measure after database/sql opens its connectionOpener goroutines for s.db and readinessDB.
	runtime.GC()
	before := runtime.NumGoroutine()

	if err := s.CreateSession("goroutine-s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "goroutine-s1",
		Type:      "pattern",
		Title:     "Zero goroutine baseline",
		Content:   "Hybrid embeddings stay completely inert when unconfigured.",
		Project:   "proj",
		Scope:     "project",
	}); err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if _, err := s.SearchPreviewsContext(context.Background(), "goroutine", SearchOptions{Project: "proj", Scope: "project"}); err != nil {
		t.Fatalf("SearchPreviewsContext: %v", err)
	}
	if _, meta, err := s.SearchHybridPreviewsContext(context.Background(), "goroutine", SearchOptions{Project: "proj", Scope: "project"}); err != nil {
		t.Fatalf("SearchHybridPreviewsContext: %v", err)
	} else if meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != embed.ReasonNotConfigured {
		t.Fatalf("unexpected meta when disabled: %+v", meta)
	}

	after := runtime.NumGoroutine()
	if after > before {
		t.Fatalf("goroutines increased with embeddings disabled: before=%d after=%d", before, after)
	}
}

func TestSearchEvalHybrid(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	s, byID := loadEvalStore(t, docs)
	m, bin := loadEvalEmbeddings(t)

	for id, doc := range byID {
		off, ok := m.Docs[doc.DocID]
		if !ok {
			t.Fatalf("missing embedding for corpus doc %s", doc.DocID)
		}
		if err := s.SetObservationEmbedding(id, m.Model, sliceFixtureVec(t, bin, off, m.Dims)); err != nil {
			t.Fatalf("SetObservationEmbedding(%s): %v", doc.DocID, err)
		}
	}

	qMap := make(map[string][]float32, len(m.Queries))
	for _, q := range qs.SearchQueries {
		off, ok := m.Queries[q.ID]
		if !ok {
			t.Fatalf("missing embedding for query %s", q.ID)
		}
		qMap[q.Query] = sliceFixtureVec(t, bin, off, m.Dims)
	}
	for _, zq := range m.ZeroOverlap {
		off, ok := m.Queries[zq.ID]
		if !ok {
			t.Fatalf("missing embedding for zero-overlap query %s", zq.ID)
		}
		qMap[zq.Query] = sliceFixtureVec(t, bin, off, m.Dims)
	}
	s.SetEmbedder(&fixtureEmbedder{model: m.Model, byTxt: qMap})

	type catAgg struct {
		n              int
		r1, r5, mrr10  float64
		fpHits         int
	}
	runMode := func(hybrid bool) map[string]*catAgg {
		out := make(map[string]*catAgg)
		ctx := context.Background()
		for _, q := range qs.SearchQueries {
			agg := out[q.Category]
			if agg == nil {
				agg = &catAgg{}
				out[q.Category] = agg
			}
			limit := q.Limit
			if limit <= 0 {
				limit = 10
			}
			opts := SearchOptions{Project: evalProjectName, Scope: evalScope, Limit: limit, MatchMode: q.MatchMode}
			var hits []SearchPreviewResult
			var err error
			if hybrid {
				var meta SearchMeta
				hits, meta, err = s.SearchHybridPreviewsContext(ctx, q.Query, opts)
				if err == nil && meta.SearchMode != SearchModeHybrid {
					t.Fatalf("query %s expected search_mode=hybrid, got %+v", q.ID, meta)
				}
			} else {
				hits, err = s.SearchPreviewsContext(ctx, q.Query, opts)
			}
			if err != nil {
				t.Fatalf("query %s (hybrid=%v): %v", q.ID, hybrid, err)
			}
			agg.n++
			if q.Category == "negative_unanswerable" {
				if len(hits) > 0 {
					agg.fpHits++
				}
				continue
			}
			agg.r1 += computeRecallAtK(hits, byID, q.Relevance, 1)
			agg.r5 += computeRecallAtK(hits, byID, q.Relevance, 5)
			for i := range min(10, len(hits)) {
				if q.Relevance[byID[hits[i].ID].DocID] > 0 {
					agg.mrr10 += 1.0 / float64(i+1)
					break
				}
			}
		}
		return out
	}

	ftsAgg := runMode(false)
	hybAgg := runMode(true)

	cats := make([]string, 0, len(ftsAgg))
	for k := range ftsAgg {
		cats = append(cats, k)
	}
	sort.Strings(cats)

	t.Logf("Offline Hybrid Eval (fixture=%s, dims=%d, source=%s):", m.Model, m.Dims, m.Source)
	t.Logf("  %-22s %3s | %13s | %13s | %13s", "category", "n", "R@1 FTS->Hyb", "R@5 FTS->Hyb", "MRR FTS->Hyb")
	for _, cat := range cats {
		fa, ha := ftsAgg[cat], hybAgg[cat]
		if cat == "negative_unanswerable" {
			fFPR := float64(fa.fpHits) / float64(fa.n)
			hFPR := float64(ha.fpHits) / float64(ha.n)
			t.Logf("  %-22s %3d | FPR %.4f -> %.4f", cat, fa.n, fFPR, hFPR)
			if hFPR > fFPR+1e-9 {
				t.Errorf("negative_unanswerable FPR regressed: fts=%.4f hybrid=%.4f", fFPR, hFPR)
			}
			continue
		}
		fn := float64(fa.n)
		t.Logf("  %-22s %3d | %.4f->%.4f | %.4f->%.4f | %.4f->%.4f",
			cat, fa.n, fa.r1/fn, ha.r1/fn, fa.r5/fn, ha.r5/fn, fa.mrr10/fn, ha.mrr10/fn)
	}

	// Gate 1: exact_symbol MRR@10 delta >= -0.02 (even against adversarial higher-cosine distractors).
	exactDelta := (hybAgg["exact_symbol"].mrr10 - ftsAgg["exact_symbol"].mrr10) / float64(ftsAgg["exact_symbol"].n)
	if exactDelta < -0.02 {
		t.Errorf("exact_symbol MRR@10 regressed by %.4f (gate >= -0.02)", exactDelta)
	}

	// Gate 2: Zero-lexical-overlap EN/ES paraphrase slice Recall@5 gain >= +0.35.
	ctx := context.Background()
	zoFTS5, zoHyb5, zoHyb1 := 0.0, 0.0, 0.0
	for _, zq := range m.ZeroOverlap {
		opts := SearchOptions{Project: evalProjectName, Scope: evalScope, Limit: 10}
		rel := map[string]int{zq.TargetID: 3}

		ftsHits, err := s.SearchPreviewsContext(ctx, zq.Query, opts)
		if err != nil {
			t.Fatalf("zero-overlap fts %s: %v", zq.ID, err)
		}
		hybHits, meta, err := s.SearchHybridPreviewsContext(ctx, zq.Query, opts)
		if err != nil {
			t.Fatalf("zero-overlap hybrid %s: %v", zq.ID, err)
		}
		if meta.SearchMode != SearchModeHybrid {
			t.Fatalf("zero-overlap %s expected hybrid mode, got %+v", zq.ID, meta)
		}
		zoFTS5 += computeRecallAtK(ftsHits, byID, rel, 5)
		zoHyb5 += computeRecallAtK(hybHits, byID, rel, 5)
		zoHyb1 += computeRecallAtK(hybHits, byID, rel, 1)
	}
	zn := float64(len(m.ZeroOverlap))
	zoGain := (zoHyb5 - zoFTS5) / zn
	t.Logf("  %-22s %3d | R@1 Hyb=%.4f | R@5 %.4f->%.4f (delta %+.4f)",
		"zero_overlap_en_es", len(m.ZeroOverlap), zoHyb1/zn, zoFTS5/zn, zoHyb5/zn, zoGain)
	if zoGain < 0.35 {
		t.Errorf("zero_overlap_en_es Recall@5 gain = %+.4f, want >= +0.35", zoGain)
	}
}

func TestHybridSearch_HTTPFailureMatrix(t *testing.T) {
	newSeeded := func(t *testing.T) (*Store, int64, int64) {
		t.Helper()
		s := newTestStore(t)
		if err := s.CreateSession("hm-s1", "proj", t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		id1, err := s.AddObservation(AddObservationParams{
			SessionID: "hm-s1",
			Type:      "pattern",
			Title:     "Redis cache eviction strategy",
			Content:   "Use Redis TTL and versioned keys to invalidate stale entries after deploy.",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation id1: %v", err)
		}
		id2, err := s.AddObservation(AddObservationParams{
			SessionID: "hm-s1",
			Type:      "decision",
			Title:     "Postgres socket pooling",
			Content:   "Cap max open database connections per container.",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation id2: %v", err)
		}
		if err := s.SetObservationEmbedding(id1, "test-model", []float32{1, 0, 0, 0}); err != nil {
			t.Fatalf("SetObservationEmbedding id1: %v", err)
		}
		if err := s.SetObservationEmbedding(id2, "test-model", []float32{0, 1, 0, 0}); err != nil {
			t.Fatalf("SetObservationEmbedding id2: %v", err)
		}
		return s, id1, id2
	}

	cases := []struct {
		name       string
		handler    http.HandlerFunc
		timeout    time.Duration
		wantReason string
	}{
		{
			name: "timeout",
			handler: func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(120 * time.Millisecond)
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
			},
			timeout:    30 * time.Millisecond,
			wantReason: embed.ReasonTimeout,
		},
		{
			name: "http 500",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
			timeout:    time.Second,
			wantReason: embed.ReasonHTTPError,
		},
		{
			name: "malformed json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{broken`))
			},
			timeout:    time.Second,
			wantReason: embed.ReasonInvalidResponse,
		},
		{
			name: "float32 overflow inf",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1e308,0,0,1]}]}`))
			},
			timeout:    time.Second,
			wantReason: embed.ReasonInvalidResponse,
		},
		{
			name: "model mismatch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"wrong-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
			},
			timeout:    time.Second,
			wantReason: embed.ReasonModelMismatch,
		},
		{
			name: "dimension mismatch vs stored",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0]}]}`))
			},
			timeout:    time.Second,
			wantReason: embed.ReasonDimensionMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			s, _, _ := newSeeded(t)
			s.SetEmbedder(embed.NewHTTPClient(embed.Config{
				URL:     srv.URL,
				Model:   "test-model",
				Timeout: tc.timeout,
			}))
			hits, meta, err := s.SearchHybridPreviewsContext(context.Background(), "Redis", SearchOptions{Project: "proj", Scope: "project"})
			if err != nil {
				t.Fatalf("SearchHybridPreviewsContext: %v", err)
			}
			if len(hits) == 0 {
				t.Fatal("expected valid FTS5 fallback hit")
			}
			if meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != tc.wantReason {
				t.Fatalf("meta = %+v, want mode=%s reason=%s", meta, SearchModeLexicalFallback, tc.wantReason)
			}
		})
	}

	t.Run("connection refused and non-blocking writes", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		deadURL := srv.URL
		srv.Close()

		s, id1, _ := newSeeded(t)
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: deadURL, Model: "test-model", Timeout: 300 * time.Millisecond}))

		start := time.Now()
		id3, err := s.AddObservation(AddObservationParams{
			SessionID: "hm-s1",
			Type:      "discovery",
			Title:     "Dead provider write test",
			Content:   "Must commit immediately without blocking.",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("AddObservation took %v with dead provider, expected synchronous SQLite write", elapsed)
		}

		// Metadata-only update preserves existing embedding.
		newScope := "personal"
		if _, err := s.UpdateObservation(id1, UpdateObservationParams{Scope: &newScope}); err != nil {
			t.Fatalf("metadata UpdateObservation: %v", err)
		}
		var embCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND embedding IS NOT NULL`, id1).Scan(&embCount); err != nil || embCount != 1 {
			t.Fatalf("expected metadata-only update to preserve embedding, count=%d err=%v", embCount, err)
		}

		// Content edit clears stale embedding so backfill recomputes it.
		newContent := "Updated Redis eviction policy."
		if _, err := s.UpdateObservation(id1, UpdateObservationParams{Content: &newContent}); err != nil {
			t.Fatalf("content UpdateObservation: %v", err)
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND embedding IS NULL`, id1).Scan(&embCount); err != nil || embCount != 1 {
			t.Fatalf("expected content update to clear embedding, count=%d err=%v", embCount, err)
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND embedding IS NULL`, id3).Scan(&embCount); err != nil || embCount != 1 {
			t.Fatalf("expected new observation embedding to stay NULL, count=%d err=%v", embCount, err)
		}

		hits, meta, err := s.SearchHybridPreviewsContext(context.Background(), "Redis", SearchOptions{Project: "proj"})
		if err != nil || len(hits) == 0 {
			t.Fatalf("expected fallback hit, len=%d err=%v", len(hits), err)
		}
		if meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != embed.ReasonHTTPError {
			t.Fatalf("meta = %+v, want lexical_fallback/http_error", meta)
		}
	})

	t.Run("stored model mismatch and insufficient coverage", func(t *testing.T) {
		s, id1, _ := newSeeded(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"model":"other-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
		}))
		defer srv.Close()

		// Stored rows are test-model, active embedder is other-model -> model_mismatch.
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "other-model", Timeout: time.Second}))
		_, meta, err := s.SearchHybridPreviewsContext(context.Background(), "Redis", SearchOptions{Project: "proj", Scope: "project"})
		if err != nil {
			t.Fatalf("SearchHybridPreviewsContext model mismatch: %v", err)
		}
		if meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != embed.ReasonModelMismatch {
			t.Fatalf("meta = %+v, want model_mismatch", meta)
		}

		// Clear embeddings on id1 and add 2 unembedded rows -> 1/4 embedded -> insufficient_coverage.
		if _, err := s.db.Exec(`UPDATE observations SET embedding = NULL, embedding_model = NULL WHERE id = ?`, id1); err != nil {
			t.Fatalf("clear embedding: %v", err)
		}
		for i := range 2 {
			if _, err := s.AddObservation(AddObservationParams{
				SessionID: "hm-s1",
				Type:      "pattern",
				Title:     fmt.Sprintf("Unembedded row %d", i),
				Content:   "No vector yet",
				Project:   "proj",
				Scope:     "project",
			}); err != nil {
				t.Fatalf("AddObservation: %v", err)
			}
		}
		srvSame := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0,0,0]}]}`))
		}))
		defer srvSame.Close()
		s.SetEmbedder(embed.NewHTTPClient(embed.Config{URL: srvSame.URL, Model: "test-model", Timeout: time.Second}))
		_, meta, err = s.SearchHybridPreviewsContext(context.Background(), "Redis", SearchOptions{Project: "proj", Scope: "project"})
		if err != nil {
			t.Fatalf("SearchHybridPreviewsContext insufficient coverage: %v", err)
		}
		if meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != embed.ReasonInsufficientCoverage {
			t.Fatalf("meta = %+v, want insufficient_coverage", meta)
		}
	})

	t.Run("backfill idempotency, dimension rejection, and sync isolation", func(t *testing.T) {
		var calls atomic.Int32
		var badDim atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			type item struct {
				Index     int       `json:"index"`
				Embedding []float64 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				if badDim.Load() {
					data[i] = item{Index: i, Embedding: []float64{1, 0}}
				} else {
					data[i] = item{Index: i, Embedding: []float64{1, 0, 0, 0}}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "sync-model", "data": data})
		}))
		defer srv.Close()

		s := newTestStore(t)
		if err := s.CreateSession("iso-s1", "iso", t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		id1, err := s.AddObservation(AddObservationParams{
			SessionID: "iso-s1",
			Type:      "pattern",
			Title:     "Sync isolation check",
			Content:   "Embedding columns must never enqueue sync mutations.",
			Project:   "iso",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		if _, err := s.db.Exec(`DELETE FROM sync_mutations`); err != nil {
			t.Fatalf("clear sync_mutations: %v", err)
		}

		client := embed.NewHTTPClient(embed.Config{URL: srv.URL, Model: "sync-model", Timeout: time.Second})
		res1, err := s.BackfillEmbeddings(context.Background(), client, BackfillOptions{Project: "iso", BatchSize: 64})
		if err != nil {
			t.Fatalf("BackfillEmbeddings 1: %v", err)
		}
		if res1.Embedded != 1 || res1.Skipped != 0 || res1.Dims != 4 || calls.Load() != 1 {
			t.Fatalf("unexpected backfill 1 result: %+v calls=%d", res1, calls.Load())
		}

		res2, err := s.BackfillEmbeddings(context.Background(), client, BackfillOptions{Project: "iso", BatchSize: 64})
		if err != nil {
			t.Fatalf("BackfillEmbeddings 2: %v", err)
		}
		if res2.Embedded != 0 || res2.Skipped != 1 || calls.Load() != 1 {
			t.Fatalf("expected idempotent rerun with 0 HTTP calls: %+v calls=%d", res2, calls.Load())
		}

		// Adding a row and returning wrong dim must fail without persisting.
		id2, err := s.AddObservation(AddObservationParams{
			SessionID: "iso-s1",
			Type:      "pattern",
			Title:     "Dim mismatch row",
			Content:   "Should not persist wrong vector length.",
			Project:   "iso",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation id2: %v", err)
		}
		if _, err := s.db.Exec(`DELETE FROM sync_mutations`); err != nil {
			t.Fatalf("clear sync_mutations: %v", err)
		}
		badDim.Store(true)
		if _, err := s.BackfillEmbeddings(context.Background(), client, BackfillOptions{Project: "iso"}); err == nil {
			t.Fatal("expected dimension mismatch error")
		} else if embed.FallbackReason(err) != embed.ReasonDimensionMismatch {
			t.Fatalf("unexpected reason: %v", err)
		}
		var nullCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND embedding IS NULL`, id2).Scan(&nullCount); err != nil || nullCount != 1 {
			t.Fatalf("wrong-dim embedding should never persist: count=%d err=%v", nullCount, err)
		}

		// SetObservationEmbedding produces zero sync_mutations.
		if err := s.SetObservationEmbedding(id1, "sync-model", []float32{0, 1, 0, 0}); err != nil {
			t.Fatalf("SetObservationEmbedding: %v", err)
		}
		var mutCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&mutCount); err != nil || mutCount != 0 {
			t.Fatalf("expected 0 sync_mutations from embedding writes, got %d (err=%v)", mutCount, err)
		}
		obs, err := s.GetObservation(id1)
		if err != nil {
			t.Fatalf("GetObservation: %v", err)
		}
		payloadBytes, err := json.Marshal(obs)
		if err != nil {
			t.Fatalf("marshal observation: %v", err)
		}
		payloadStr := string(payloadBytes)
		for _, forbidden := range []string{"embedding", "embedding_model", "embedding_created_at"} {
			if strings.Contains(payloadStr, forbidden) {
				t.Fatalf("observation JSON leaked %q: %s", forbidden, payloadStr)
			}
		}
	})

	t.Run("cache invalidates on delete and update", func(t *testing.T) {
		s, id1, id2 := newSeeded(t)
		qVec := []float32{1, 0, 0, 0}
		s.SetEmbedder(&fixtureEmbedder{
			model: "test-model",
			byTxt: map[string][]float32{"semantic-only query": qVec},
		})
		hits, meta, err := s.SearchHybridPreviewsContext(context.Background(), "semantic-only query", SearchOptions{Project: "proj", Scope: "project"})
		if err != nil || meta.SearchMode != SearchModeHybrid || len(hits) != 1 || hits[0].ID != id1 {
			t.Fatalf("initial hybrid hits=%+v meta=%+v err=%v", hits, meta, err)
		}
		if err := s.DeleteObservation(id1, false); err != nil {
			t.Fatalf("DeleteObservation: %v", err)
		}
		if err := s.SetObservationEmbedding(id2, "test-model", qVec); err != nil {
			t.Fatalf("SetObservationEmbedding id2: %v", err)
		}
		hits, meta, err = s.SearchHybridPreviewsContext(context.Background(), "semantic-only query", SearchOptions{Project: "proj", Scope: "project"})
		if err != nil || meta.SearchMode != SearchModeHybrid || len(hits) != 1 || hits[0].ID != id2 {
			t.Fatalf("post-mutation hybrid hits=%+v meta=%+v err=%v", hits, meta, err)
		}
	})
}
