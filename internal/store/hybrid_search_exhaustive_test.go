package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

type p5FakeEmbedder struct {
	model string
	fn    func(ctx context.Context, inputs []string) ([][]float32, error)
}

func (f *p5FakeEmbedder) Model() string { return f.model }
func (f *p5FakeEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	return f.fn(ctx, inputs)
}

func p5UnitVec(dim, hot int) []float32 {
	v := make([]float32, dim)
	v[hot%dim] = 1.0
	return v
}

func TestP5_HybridHelpers_TruncationSymbolsAndTopK(t *testing.T) {
	t.Run("formatEmbeddingInput truncation", func(t *testing.T) {
		if got := formatEmbeddingInput("", "  body only  "); got != "body only" {
			t.Errorf("empty title got %q", got)
		}
		if got := formatEmbeddingInput("  title only  ", ""); got != "title only" {
			t.Errorf("empty content got %q", got)
		}
		if got := formatEmbeddingInput("T", "C"); got != "T\nC" {
			t.Errorf("both got %q", got)
		}
		long := strings.Repeat("caché 日本語 🚀 ", 500)
		got := formatEmbeddingInput("Title", long)
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) != maxEmbeddingInputRunes {
			t.Errorf("truncated UTF-8 invalid or wrong rune count: valid=%v runes=%d", utf8.ValidString(got), utf8.RuneCountInString(got))
		}
	})

	t.Run("isCodeOrSymbolQuery matrix", func(t *testing.T) {
		for _, q := range []string{"snake_case", "camelCase", "--batch-size", "pkg::Func", "a/b.go", "HTTP", "SQLITE_BUSY"} {
			if !isCodeOrSymbolQuery(q) {
				t.Errorf("isCodeOrSymbolQuery(%q) = false, want true", q)
			}
		}
		for _, q := range []string{"how does sqlite lock work", "como funciona caché", "", "   "} {
			if isCodeOrSymbolQuery(q) {
				t.Errorf("isCodeOrSymbolQuery(%q) = true, want false", q)
			}
		}
	})

	t.Run("insertTopK ties and ordering", func(t *testing.T) {
		if got := insertTopK(nil, scoredVecHit{id: 1, cos: 0.9}, 0); len(got) != 0 {
			t.Errorf("k=0 returned %v", got)
		}
		var top []scoredVecHit
		for _, h := range []scoredVecHit{{5, 0.5}, {3, 0.8}, {2, 0.8}, {9, 0.9}, {4, 0.8}, {1, 0.4}} {
			top = insertTopK(top, h, 3)
		}
		if len(top) != 3 || top[0].id != 9 || top[1].id != 2 || top[2].id != 3 {
			t.Fatalf("unexpected top-3 tie/order: %+v", top)
		}
	})
}

func TestP5_HybridCacheVsDirectSQLParity_CorruptEmptyAndFilterEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("empty blob X'' parity and backfill", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-empty", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id1, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-empty", Type: "decision", Title: "Valid vec",
			Content: "Has valid vector.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		id2, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-empty", Type: "decision", Title: "Empty blob vec",
			Content: "Has empty blob X''.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetObservationEmbedding(id1, "m1", p5UnitVec(4, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET embedding = X'', embedding_model = 'm1' WHERE id = ?`, id2); err != nil {
			t.Fatal(err)
		}
		opts := SearchOptions{Project: "engram", Scope: "project", Limit: 5}
		sqlTotal, sqlEmb, sqlOther, err := s.countEmbeddingCoverage(ctx, opts, "m1")
		if err != nil {
			t.Fatal(err)
		}
		cTotal, cEmb, cOther, _, _, _, _, err := s.scanVectorsWithCache(ctx, opts, "m1", p5UnitVec(4, 0), 10, minVectorCosine, true, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if sqlTotal != cTotal || sqlEmb != cEmb || sqlOther != cOther {
			t.Errorf("X'' coverage mismatch: sql=(%d,%d,%d) cache=(%d,%d,%d)", sqlTotal, sqlEmb, sqlOther, cTotal, cEmb, cOther)
		}
		if cEmb != 1 || sqlEmb != 1 {
			t.Errorf("X'' counted as embedded: sqlEmb=%d cacheEmb=%d, want 1", sqlEmb, cEmb)
		}
		res, err := s.BackfillEmbeddings(ctx, &p5FakeEmbedder{
			model: "m1",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				out := make([][]float32, len(inputs))
				for i := range inputs {
					out[i] = p5UnitVec(4, 0)
				}
				return out, nil
			},
		}, BackfillOptions{Project: "engram"})
		if err != nil {
			t.Fatalf("BackfillEmbeddings failed: %v", err)
		}
		if res.Embedded != 1 {
			t.Errorf("BackfillEmbeddings skipped X'' row: Embedded=%d Skipped=%d, want Embedded=1", res.Embedded, res.Skipped)
		}
	})

	t.Run("corrupt non-multiple-of-4 and NaN blob", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-corrupt", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-corrupt", Type: "decision", Title: "Corrupt blob note",
			Content: "Corrupt bytes test.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET embedding = ?, embedding_model = 'm1' WHERE id = ?`, []byte{1, 2, 3}, id); err != nil {
			t.Fatal(err)
		}
		s.SetEmbedder(&p5FakeEmbedder{
			model: "m1",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				return [][]float32{p5UnitVec(4, 0)}, nil
			},
		})
		opts := SearchOptions{Project: "engram", Scope: "project", Limit: 5}
		_, meta, err := s.SearchHybridPreviewsContext(ctx, "corrupt", opts)
		if err != nil || meta.SearchMode != SearchModeLexicalFallback || meta.FallbackReason != embed.ReasonDimensionMismatch {
			t.Errorf("cached corrupt blob got meta=%+v err=%v, want dimension_mismatch", meta, err)
		}
		if _, dimErr, _, err := s.exactVectorScan(ctx, opts, "m1", p5UnitVec(4, 0), 5, minVectorCosine, true); err != nil || !dimErr {
			t.Errorf("direct SQL corrupt blob dimMismatch=%v err=%v, want true", dimErr, err)
		}

		// Raw NaN float32 blob must not panic or emit NaN rank.
		nanBlob := make([]byte, 16)
		binary.LittleEndian.PutUint32(nanBlob[0:4], math.Float32bits(float32(math.NaN())))
		if _, err := s.db.Exec(`UPDATE observations SET embedding = ?, embedding_model = 'm1' WHERE id = ?`, nanBlob, id); err != nil {
			t.Fatal(err)
		}
		hits, meta, err := s.SearchHybridPreviewsContext(ctx, "corrupt", opts)
		if err != nil {
			t.Fatalf("NaN blob search failed: %v", err)
		}
		for _, h := range hits {
			if math.IsNaN(h.Rank) || math.IsInf(h.Rank, 0) {
				t.Errorf("NaN blob leaked non-finite rank: %+v (meta=%+v)", h, meta)
			}
		}
		sqlHits, _, _, err := s.exactVectorScan(ctx, opts, "m1", p5UnitVec(4, 0), 5, minVectorCosine, true)
		if err != nil || len(sqlHits) != 0 {
			t.Errorf("exactVectorScan NaN blob returned hits=%+v err=%v", sqlHits, err)
		}
	})

	t.Run("direct SQL filter parity project scope and expiry", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-par", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		addVec := func(title, proj, scope, exp string) int64 {
			id, err := s.AddObservation(AddObservationParams{
				SessionID: "p5-par", Type: "decision", Title: title,
				Content: "Parity body " + title, Project: "engram", Scope: "project",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE observations SET project = ?, scope = ?, expires_at = ? WHERE id = ?`, proj, scope, exp, id); err != nil {
				t.Fatal(err)
			}
			if err := s.SetObservationEmbedding(id, "m1", p5UnitVec(4, 0)); err != nil {
				t.Fatal(err)
			}
			return id
		}
		addVec("active", "engram", "project", "")
		addVec("expired", "engram", "project", "2020-01-01T00:00:00Z")
		addVec("future", "engram", "project", "2099-01-01T00:00:00Z")
		addVec("unparseable", "engram", "project", "not-a-date")
		addVec("padded-proj", "  Engram  ", "project", "")

		opts := SearchOptions{Project: "engram", Scope: "project", Limit: 10}
		sqlTotal, sqlEmb, sqlOther, err := s.countEmbeddingCoverage(ctx, opts, "m1")
		if err != nil {
			t.Fatal(err)
		}
		sqlHits, _, _, err := s.exactVectorScan(ctx, opts, "m1", p5UnitVec(4, 0), 10, minVectorCosine, true)
		if err != nil {
			t.Fatal(err)
		}
		cTotal, cEmb, cOther, cHits, _, _, _, err := s.scanVectorsWithCache(ctx, opts, "m1", p5UnitVec(4, 0), 10, minVectorCosine, true, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if sqlTotal != cTotal || sqlEmb != cEmb || sqlOther != cOther {
			t.Errorf("filter parity coverage mismatch: sql=(%d,%d,%d) cache=(%d,%d,%d)", sqlTotal, sqlEmb, sqlOther, cTotal, cEmb, cOther)
		}
		if len(sqlHits) != len(cHits) {
			t.Errorf("filter parity hits len mismatch: sql=%+v cache=%+v", sqlHits, cHits)
		}
	})

	t.Run("expired observations excluded from direct topic_key and FTS hybrid paths", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-exp-tk", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		v := p5UnitVec(4, 0)
		s.SetEmbedder(&fixtureEmbedder{
			model: "m1",
			byTxt: map[string][]float32{
				"arch/expired-key": v,
				"tokexpfts":        v,
				"arch/active-key":  v,
			},
		})
		addDoc := func(title, content, topicKey, exp string) int64 {
			id, err := s.AddObservation(AddObservationParams{
				SessionID: "p5-exp-tk", Type: "decision", Title: title,
				Content: content, Project: "engram", Scope: "project", TopicKey: topicKey,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE observations SET expires_at = ? WHERE id = ?`, exp, id); err != nil {
				t.Fatal(err)
			}
			if err := s.SetObservationEmbedding(id, "m1", v); err != nil {
				t.Fatal(err)
			}
			return id
		}
		activeID := addDoc("Active Key Doc", "Active token activetok.", "arch/active-key", "")
		expiredTKID := addDoc("Expired Key Doc", "Expired unique tokexpkey.", "arch/expired-key", "2020-01-01T00:00:00Z")
		expiredFTSID := addDoc("Expired FTS Doc", "Expired unique tokexpfts.", "", "2020-01-01T00:00:00Z")

		opts := SearchOptions{Project: "engram", Scope: "project", Limit: 5}
		hasID := func(hits []SearchPreviewResult, want int64) bool {
			for _, h := range hits {
				if h.ID == want {
					return true
				}
			}
			return false
		}

		expTKHits, meta, err := s.SearchHybridPreviewsContext(ctx, "arch/expired-key", opts)
		if err != nil {
			t.Fatal(err)
		}
		if meta.SearchMode != SearchModeHybrid {
			t.Fatalf("expired topic_key search mode = %q (reason=%q), want %q", meta.SearchMode, meta.FallbackReason, SearchModeHybrid)
		}
		if hasID(expTKHits, expiredTKID) {
			t.Errorf("expired topic_key observation %d leaked in hybrid results: %+v", expiredTKID, expTKHits)
		}

		expFTSHits, meta, err := s.SearchHybridPreviewsContext(ctx, "tokexpfts", opts)
		if err != nil {
			t.Fatal(err)
		}
		if meta.SearchMode != SearchModeHybrid {
			t.Fatalf("expired FTS search mode = %q (reason=%q), want %q", meta.SearchMode, meta.FallbackReason, SearchModeHybrid)
		}
		if hasID(expFTSHits, expiredFTSID) {
			t.Errorf("expired FTS observation %d leaked in hybrid results: %+v", expiredFTSID, expFTSHits)
		}

		actHits, meta, err := s.SearchHybridPreviewsContext(ctx, "arch/active-key", opts)
		if err != nil {
			t.Fatal(err)
		}
		if meta.SearchMode != SearchModeHybrid {
			t.Fatalf("active topic_key search mode = %q (reason=%q), want %q", meta.SearchMode, meta.FallbackReason, SearchModeHybrid)
		}
		if !hasID(actHits, activeID) {
			t.Errorf("active topic_key observation %d missing from hybrid results: %+v", activeID, actHits)
		}
	})

	t.Run("coverage threshold boundaries and model mismatch", func(t *testing.T) {
		seed := func(total, sameMod, otherMod int) *Store {
			s := newTestStore(t)
			if err := s.CreateSession("p5-cov", "engram", t.TempDir()); err != nil {
				t.Fatal(err)
			}
			for i := range total {
				id, err := s.AddObservation(AddObservationParams{
					SessionID: "p5-cov", Type: "decision", Title: fmt.Sprintf("Cov %d", i),
					Content: "Coverage token covtok.", Project: "engram", Scope: "project",
				})
				if err != nil {
					t.Fatal(err)
				}
				if i < sameMod {
					_ = s.SetObservationEmbedding(id, "m-cur", p5UnitVec(4, 0))
				} else if i < sameMod+otherMod {
					_ = s.SetObservationEmbedding(id, "m-old", p5UnitVec(4, 0))
				}
			}
			s.SetEmbedder(&p5FakeEmbedder{
				model: "m-cur",
				fn: func(_ context.Context, inputs []string) ([][]float32, error) {
					return [][]float32{p5UnitVec(4, 0)}, nil
				},
			})
			return s
		}
		cases := []struct {
			name, wantMode, wantReason string
			total, same, other         int
		}{
			{"2_of_2_1_hybrid", SearchModeHybrid, "", 2, 1, 0},
			{"3_of_1_insufficient", SearchModeLexicalFallback, embed.ReasonInsufficientCoverage, 3, 1, 0},
			{"3_of_2_hybrid", SearchModeHybrid, "", 3, 2, 0},
			{"0_same_1_other_mismatch", SearchModeLexicalFallback, embed.ReasonModelMismatch, 1, 0, 1},
			{"0_same_0_other_insufficient", SearchModeLexicalFallback, embed.ReasonInsufficientCoverage, 1, 0, 0},
		}
		for _, tc := range cases {
			s := seed(tc.total, tc.same, tc.other)
			_, meta, err := s.SearchHybridPreviewsContext(ctx, "covtok", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
			if err != nil || meta.SearchMode != tc.wantMode || meta.FallbackReason != tc.wantReason {
				t.Errorf("%s got (%+v, %v), want mode=%q reason=%q", tc.name, meta, err, tc.wantMode, tc.wantReason)
			}
		}
	})
}

func TestP5_BackfillAndLifecycle_CrossProjectDimSyncInvalidationAndCancellation(t *testing.T) {
	ctx := context.Background()

	t.Run("cross project dimension drift guard", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-xa", "proj-a", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateSession("p5-xb", "proj-b", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		idA, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-xa", Type: "decision", Title: "A4", Content: "4-dim vec.", Project: "proj-a", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetObservationEmbedding(idA, "m-shared", p5UnitVec(4, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-xb", Type: "decision", Title: "B8", Content: "Unembedded B.", Project: "proj-b", Scope: "project",
		}); err != nil {
			t.Fatal(err)
		}
		_, err = s.BackfillEmbeddings(ctx, &p5FakeEmbedder{
			model: "m-shared",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				return [][]float32{p5UnitVec(8, 0)}, nil
			},
		}, BackfillOptions{Project: "proj-b"})
		if got := embed.FallbackReason(err); got != embed.ReasonDimensionMismatch {
			t.Errorf("cross-project BackfillEmbeddings err=%v (reason=%q), want %q", err, got, embed.ReasonDimensionMismatch)
		}
	})

	t.Run("local-only sync and content vs metadata invalidation", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-life", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if err := s.EnrollProject("engram"); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-life", Type: "decision", Title: "Life note", Content: "Initial body.", Project: "engram", Scope: "project", TopicKey: "p5/life",
		})
		if err != nil {
			t.Fatal(err)
		}
		var beforeMut int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&beforeMut); err != nil {
			t.Fatal(err)
		}
		if err := s.SetObservationEmbedding(id, "m1", p5UnitVec(4, 0)); err != nil {
			t.Fatal(err)
		}
		var afterMut int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&afterMut); err != nil {
			t.Fatal(err)
		}
		if beforeMut != afterMut {
			t.Errorf("SetObservationEmbedding created sync_mutations: before=%d after=%d", beforeMut, afterMut)
		}
		if err := s.SetObservationEmbedding(999999, "m1", p5UnitVec(4, 0)); !errors.Is(err, ErrObservationNotFound) {
			t.Errorf("missing ID err=%v, want ErrObservationNotFound", err)
		}
		hasEmb := func() bool {
			var n int
			_ = s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ? AND embedding IS NOT NULL`, id).Scan(&n)
			return n == 1
		}
		// Metadata-only scope update preserves embedding.
		newScope := "personal"
		if _, err := s.UpdateObservation(id, UpdateObservationParams{Scope: &newScope}); err != nil {
			t.Fatal(err)
		}
		if !hasEmb() {
			t.Error("metadata-only scope update unexpectedly cleared embedding")
		}
		// Content change clears embedding.
		newContent := "Changed body."
		if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: &newContent}); err != nil {
			t.Fatal(err)
		}
		if hasEmb() {
			t.Error("content update failed to clear embedding")
		}
		// Re-embed, then topic_key upsert with same title+content preserves embedding.
		if err := s.SetObservationEmbedding(id, "m1", p5UnitVec(4, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-life", Type: "decision", Title: "Life note", Content: "Changed body.", Project: "engram", Scope: "personal", TopicKey: "p5/life",
		}); err != nil {
			t.Fatal(err)
		}
		if !hasEmb() {
			t.Error("identical topic_key upsert unexpectedly cleared embedding")
		}
		// topic_key upsert with changed content clears embedding.
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-life", Type: "decision", Title: "Life note", Content: "Changed body v2.", Project: "engram", Scope: "personal", TopicKey: "p5/life",
		}); err != nil {
			t.Fatal(err)
		}
		if hasEmb() {
			t.Error("changed topic_key upsert failed to clear embedding")
		}
	})

	t.Run("cache invalidation caller cancel vs provider timeout and disabled goroutines", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p5-inv", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id1, err := s.AddObservation(AddObservationParams{
			SessionID: "p5-inv", Type: "decision", Title: "Inv one", Content: "invtok one.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.SetObservationEmbedding(id1, "m1", p5UnitVec(4, 0))
		// Disabled path check + goroutine baseline.
		g0 := runtime.NumGoroutine()
		_, disMeta, err := s.SearchHybridPreviewsContext(ctx, "invtok", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
		if err != nil || disMeta.SearchMode != SearchModeLexicalFallback || disMeta.FallbackReason != embed.ReasonNotConfigured {
			t.Fatalf("disabled path got (%+v, %v)", disMeta, err)
		}
		if g1 := runtime.NumGoroutine(); g1 > g0+2 {
			t.Errorf("disabled path leaked goroutines: before=%d after=%d", g0, g1)
		}

		s.SetEmbedder(&p5FakeEmbedder{
			model: "m1",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				return [][]float32{p5UnitVec(4, 0)}, nil
			},
		})
		opts := SearchOptions{Project: "engram", Scope: "project", Limit: 5}
		if _, meta, err := s.SearchHybridPreviewsContext(ctx, "invtok", opts); err != nil || meta.SearchMode != SearchModeHybrid {
			t.Fatalf("warm cache got (%+v, %v)", meta, err)
		}
		if err := s.DeleteObservation(id1, false); err != nil {
			t.Fatal(err)
		}
		hits, _, err := s.SearchHybridPreviewsContext(ctx, "invtok", opts)
		if err != nil || len(hits) != 0 {
			t.Errorf("deleted row remained in cached hybrid search: hits=%+v err=%v", hits, err)
		}

		// Provider timeout degrades gracefully while caller ctx is live.
		s.SetEmbedder(&p5FakeEmbedder{
			model: "m1",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				return nil, context.DeadlineExceeded
			},
		})
		if _, meta, err := s.SearchHybridPreviewsContext(ctx, "invtok", opts); err != nil || meta.FallbackReason != embed.ReasonTimeout {
			t.Errorf("provider timeout got (%+v, %v), want timeout fallback", meta, err)
		}

		// Pre-canceled caller ctx returns context.Canceled.
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := s.SearchHybridPreviewsContext(cctx, "invtok", opts); !errors.Is(err, context.Canceled) {
			t.Errorf("pre-canceled ctx err=%v, want context.Canceled", err)
		}
	})
}

func TestP5_ConcurrentHybridSearchSetEmbedderAndBackfillRace(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p5-race", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	seedID, err := s.AddObservation(AddObservationParams{
		SessionID: "p5-race", Type: "decision", Title: "Race seed", Content: "p5racetok payload.", Project: "engram", Scope: "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetObservationEmbedding(seedID, "m1", p5UnitVec(4, 0))
	fake := &p5FakeEmbedder{
		model: "m1",
		fn: func(_ context.Context, inputs []string) ([][]float32, error) {
			out := make([][]float32, len(inputs))
			for i := range inputs {
				out[i] = p5UnitVec(4, i)
			}
			return out, nil
		},
	}
	s.SetEmbedder(fake)

	ctx := context.Background()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 15 {
				switch (worker + i) % 6 {
				case 0:
					_, _, _ = s.SearchHybridPreviewsContext(ctx, "p5racetok", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
				case 1:
					if i%2 == 0 {
						s.SetEmbedder(nil)
					} else {
						s.SetEmbedder(fake)
					}
				case 2:
					_, _ = s.AddObservation(AddObservationParams{
						SessionID: "p5-race", Type: "discovery", Title: fmt.Sprintf("R %d-%d", worker, i),
						Content: "Concurrent p5racetok note.", Project: "engram", Scope: "project",
					})
				case 3:
					sc := "project"
					_, _ = s.UpdateObservation(seedID, UpdateObservationParams{Scope: &sc})
				case 4:
					_ = s.SetObservationEmbedding(seedID, "m1", p5UnitVec(4, worker))
				case 5:
					_, _ = s.BackfillEmbeddings(ctx, fake, BackfillOptions{Project: "engram", BatchSize: 4})
				}
			}
		}(g)
	}
	wg.Wait()

	s.SetEmbedder(nil)
	if s.Embedder() != nil {
		t.Fatal("expected nil embedder after SetEmbedder(nil)")
	}
	s.vectorCacheMu.Lock()
	cache := s.vectorCache
	s.vectorCacheMu.Unlock()
	if cache != nil {
		t.Fatal("expected nil vectorCache after SetEmbedder(nil)")
	}
}
