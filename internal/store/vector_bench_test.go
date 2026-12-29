package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

func makeBenchVectors(n, dims int, seed int64) ([]int64, [][]byte, []float32) {
	rng := rand.New(rand.NewSource(seed))
	ids := make([]int64, n)
	blobs := make([][]byte, n)
	raw := make([]float32, dims)
	for i := range n {
		ids[i] = int64(i + 1)
		for d := range dims {
			raw[d] = float32(rng.NormFloat64())
		}
		blob, err := embed.EncodeVector(raw)
		if err != nil {
			panic(err)
		}
		blobs[i] = blob
	}
	query := make([]float32, dims)
	for d := range dims {
		query[d] = float32(rng.NormFloat64())
	}
	qNorm, err := embed.Normalize(query)
	if err != nil {
		panic(err)
	}
	return ids, blobs, qNorm
}

func bruteForceTopK(ids []int64, blobs [][]byte, query []float32, k int, minCosine float32) []scoredVecHit {
	all := make([]scoredVecHit, 0, len(ids))
	for i, blob := range blobs {
		vec, err := embed.DecodeVector(blob)
		if err != nil {
			panic(err)
		}
		cos, err := embed.DotProduct(query, vec)
		if err != nil {
			panic(err)
		}
		if cos >= minCosine {
			all = append(all, scoredVecHit{id: ids[i], cos: cos})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].cos != all[j].cos {
			return all[i].cos > all[j].cos
		}
		return all[i].id < all[j].id
	})
	if len(all) > k {
		all = all[:k]
	}
	return all
}

// exactVectorScanBytes scans packed little-endian vectors directly in memory and returns
// the exact top-k hits (recall 1.00 against brute-force reference).
func exactVectorScanBytes(ids []int64, blobs [][]byte, queryVec []float32, k int, minCosine float32) ([]scoredVecHit, bool) {
	if k <= 0 || len(ids) == 0 {
		return nil, false
	}
	top := make([]scoredVecHit, 0, min(k, len(ids)))
	for i, blob := range blobs {
		cos, ok := embed.DotProductLEBytes(queryVec, blob)
		if !ok {
			return nil, true
		}
		if math.IsNaN(float64(cos)) || math.IsInf(float64(cos), 0) || cos < minCosine {
			continue
		}
		top = insertTopK(top, scoredVecHit{id: ids[i], cos: cos}, k)
	}
	return top, false
}

func TestVectorExactScanRecall100(t *testing.T) {
	ids, blobs, query := makeBenchVectors(5000, 384, 42)
	const k = 30
	const minCos = float32(0.05)

	want := bruteForceTopK(ids, blobs, query, k, minCos)
	start := time.Now()
	got, dimMismatch := exactVectorScanBytes(ids, blobs, query, k, minCos)
	elapsed := time.Since(start)
	if dimMismatch {
		t.Fatal("unexpected dimension mismatch")
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].id != want[i].id || math.Abs(float64(got[i].cos-want[i].cos)) > 1e-6 {
			t.Fatalf("rank %d mismatch: got=%+v want=%+v", i, got[i], want[i])
		}
	}
	t.Logf("exact recall=1.00 (%d/%d) on 5000x384d scan in %v", len(got), len(want), elapsed)
}

func benchmarkVectorExactScan(b *testing.B, n, dims int) {
	ids, blobs, query := makeBenchVectors(n, dims, 7)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hits, dimMismatch := exactVectorScanBytes(ids, blobs, query, 30, 0.0)
		if dimMismatch || len(hits) != 30 {
			b.Fatalf("unexpected scan result: dimMismatch=%v len=%d", dimMismatch, len(hits))
		}
	}
}

func BenchmarkVectorExactScan_1000_384d(b *testing.B)  { benchmarkVectorExactScan(b, 1000, 384) }
func BenchmarkVectorExactScan_5000_384d(b *testing.B)  { benchmarkVectorExactScan(b, 5000, 384) }
func BenchmarkVectorExactScan_20000_384d(b *testing.B) { benchmarkVectorExactScan(b, 20000, 384) }
func BenchmarkVectorExactScan_5000_768d(b *testing.B)  { benchmarkVectorExactScan(b, 5000, 768) }

func BenchmarkStoreVectorScan_5000_384d(b *testing.B) {
	dir := b.TempDir()
	s, err := New(FallbackConfig(dir))
	if err != nil {
		b.Fatalf("store.New: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("vec-bench-session", "vec-bench", filepath.Join(dir, "workdir")); err != nil {
		b.Fatalf("CreateSession: %v", err)
	}
	_, blobs, query := makeBenchVectors(5000, 384, 99)
	ts := Now()
	if err := s.withTx(func(tx *sql.Tx) error {
		for i, blob := range blobs {
			if _, err := tx.Exec(
				`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at, embedding, embedding_model, embedding_created_at)
				 VALUES (?, 'vec-bench-session', 'pattern', ?, ?, 'vec-bench', 'project', ?, 1, 1, ?, ?, ?, 'bench-model', ?)`,
				fmt.Sprintf("vec-bench-%05d", i),
				fmt.Sprintf("vec title %05d", i),
				fmt.Sprintf("vec content %05d", i),
				fmt.Sprintf("vec-hash-%05d", i),
				ts, ts, blob, ts,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed vec bench store: %v", err)
	}
	ctx := context.Background()
	opts := SearchOptions{Project: "vec-bench", Scope: "project"}
	now := time.Now().UTC()
	// Warm the bounded generation-fenced cache once so steady-state scan latency is measured.
	s.SetEmbedder(&fixtureEmbedder{model: "bench-model"})
	if _, _, _, hits, dimMismatch, _, snap, err := s.scanVectorsWithCache(ctx, opts, "bench-model", query, 30, 0.0, false, now); err != nil || dimMismatch || len(hits) != 30 || snap == nil {
		b.Fatalf("warm scanVectorsWithCache: err=%v dimMismatch=%v len=%d snapNil=%v", err, dimMismatch, len(hits), snap == nil)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, hits, dimMismatch, _, _, err := s.scanVectorsWithCache(ctx, opts, "bench-model", query, 30, 0.0, false, now)
		if err != nil || dimMismatch || len(hits) != 30 {
			b.Fatalf("scanVectorsWithCache: err=%v dimMismatch=%v len=%d", err, dimMismatch, len(hits))
		}
	}
}

func BenchmarkVectorScanSelfCalibrated_5000_384d(b *testing.B) {
	dir := b.TempDir()
	s, err := New(FallbackConfig(dir))
	if err != nil {
		b.Fatalf("store.New: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("vec-cal-session", "vec-cal", filepath.Join(dir, "workdir")); err != nil {
		b.Fatalf("CreateSession: %v", err)
	}
	_, blobs, query := makeBenchVectors(5000, 384, 99)
	ts := Now()
	if err := s.withTx(func(tx *sql.Tx) error {
		for i, blob := range blobs {
			if _, err := tx.Exec(
				`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, normalized_hash, revision_count, duplicate_count, created_at, updated_at, embedding, embedding_model, embedding_created_at)
				 VALUES (?, 'vec-cal-session', 'pattern', ?, ?, 'vec-cal', 'project', ?, 1, 1, ?, ?, ?, 'bench-model', ?)`,
				fmt.Sprintf("vec-cal-%05d", i),
				fmt.Sprintf("vec cal title %05d", i),
				fmt.Sprintf("vec cal content %05d", i),
				fmt.Sprintf("vec-cal-hash-%05d", i),
				ts, ts, blob, ts,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed vec cal bench store: %v", err)
	}
	ctx := context.Background()
	opts := SearchOptions{Project: "vec-cal", Scope: "project"}
	now := time.Now().UTC()
	s.SetEmbedder(&fixtureEmbedder{model: "bench-model"})
	if _, _, _, _, dimMismatch, stats, snap, err := s.scanVectorsWithCache(ctx, opts, "bench-model", query, 30, 0.0, true, now); err != nil || dimMismatch || !stats.calibrated || snap == nil {
		b.Fatalf("warm calibrated scan: err=%v dimMismatch=%v stats=%+v snapNil=%v", err, dimMismatch, stats, snap == nil)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _, _, _, dimMismatch, stats, _, err := s.scanVectorsWithCache(ctx, opts, "bench-model", query, 30, 0.0, true, now)
		if err != nil || dimMismatch || !stats.calibrated {
			b.Fatalf("calibrated scan: err=%v dimMismatch=%v stats=%+v", err, dimMismatch, stats)
		}
	}
}
