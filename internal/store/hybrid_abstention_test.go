package store

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

func abstConeVector(dims int) []float32 {
	out := make([]float32, dims)
	var sum float64
	for i := range dims {
		v := math.Sin(float64(i)*12.9898 + 78.233)
		out[i] = float32(v)
		sum += v * v
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range dims {
		out[i] *= inv
	}
	return out
}

func abstConeAtLastDim(dims int) []float32 {
	c := make([]float32, dims)
	c[dims-1] = 1
	return c
}

func abstShiftUnitVec(v, cone []float32, alpha float64) []float32 {
	out := make([]float32, len(v))
	if alpha == 0 {
		copy(out, v)
		return out
	}
	var sum float64
	for i := range v {
		val := float64(v[i]) + alpha*float64(cone[i])
		out[i] = float32(val)
		sum += val * val
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range out {
		out[i] *= inv
	}
	return out
}

func abstMeanStd(vals []float32) (mean, sd float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	for _, v := range vals {
		mean += float64(v)
	}
	mean /= float64(len(vals))
	var m2 float64
	for _, v := range vals {
		d := float64(v) - mean
		m2 += d * d
	}
	return mean, math.Sqrt(m2 / float64(len(vals)))
}

func abstRandomUnitInSubspace(rng *rand.Rand, dims, effDims int, ortho []float32) []float32 {
	out := make([]float32, dims)
	useDims := min(effDims, dims)
	for i := range useDims {
		out[i] = float32(rng.NormFloat64())
	}
	if len(ortho) == dims {
		var dot float64
		for i := range dims {
			dot += float64(out[i]) * float64(ortho[i])
		}
		for i := range dims {
			out[i] -= float32(dot) * ortho[i]
		}
	}
	var sum float64
	for i := range dims {
		sum += float64(out[i]) * float64(out[i])
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range dims {
		out[i] *= inv
	}
	return out
}

func abstDot(a, b []float32) float32 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return float32(s)
}

func abstTargetDocForCosine(rng *rand.Rand, dims, effDims int, qRaw, cone []float32, alpha, targetRho float64) []float32 {
	t := targetRho*(1.0+alpha*alpha) - alpha*alpha
	if t > 0.999 {
		t = 0.999
	}
	if t < -0.999 {
		t = -0.999
	}
	perp := abstRandomUnitInSubspace(rng, dims, effDims, cone)
	var projQ float64
	for i := range dims {
		projQ += float64(perp[i]) * float64(qRaw[i])
	}
	var normSq float64
	for i := range dims {
		perp[i] -= float32(projQ) * qRaw[i]
		normSq += float64(perp[i]) * float64(perp[i])
	}
	invPerp := float32(1.0 / math.Sqrt(normSq))
	for i := range dims {
		perp[i] *= invPerp
	}
	raw := make([]float32, dims)
	wPerp := math.Sqrt(max(0.0, 1.0-t*t))
	for i := range dims {
		raw[i] = float32(t*float64(qRaw[i]) + wPerp*float64(perp[i]))
	}
	return abstShiftUnitVec(raw, cone, alpha)
}

func TestHybridAbstention_AnisotropicModelRegimes(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	m, bin := loadEvalEmbeddings(t)
	cone := abstConeVector(m.Dims)
	ctx := context.Background()

	for _, alpha := range []float64{0.0, 1.0, 1.5, 2.0} {
		s, byID := loadEvalStore(t, docs)
		docVecs := make([][]float32, 0, len(byID))
		for id, doc := range byID {
			off := m.Docs[doc.DocID]
			shifted := abstShiftUnitVec(sliceFixtureVec(t, bin, off, m.Dims), cone, alpha)
			docVecs = append(docVecs, shifted)
			if err := s.SetObservationEmbedding(id, m.Model, shifted); err != nil {
				t.Fatalf("alpha=%.1f SetObservationEmbedding(%s): %v", alpha, doc.DocID, err)
			}
		}

		qMap := make(map[string][]float32, len(m.Queries))
		for _, q := range qs.SearchQueries {
			qMap[q.Query] = abstShiftUnitVec(sliceFixtureVec(t, bin, m.Queries[q.ID], m.Dims), cone, alpha)
		}
		for _, zq := range m.ZeroOverlap {
			qMap[zq.Query] = abstShiftUnitVec(sliceFixtureVec(t, bin, m.Queries[zq.ID], m.Dims), cone, alpha)
		}
		s.SetEmbedder(&fixtureEmbedder{model: m.Model, byTxt: qMap})

		legacyVecFPR, negCount, hybNegFPR := 0, 0, 0
		var exactR1, proseR5, synR5, xlingR5, redR5, zoR5 float64
		var exactN, proseN, synN, xlingN, redN float64

		for _, q := range qs.SearchQueries {
			limit := q.Limit
			if limit <= 0 {
				limit = 10
			}
			opts := SearchOptions{Project: evalProjectName, Scope: evalScope, Limit: limit, MatchMode: q.MatchMode}
			hits, meta, err := s.SearchHybridPreviewsContext(ctx, q.Query, opts)
			if err != nil || meta.SearchMode != SearchModeHybrid {
				t.Fatalf("alpha=%.1f query=%s meta=%+v err=%v", alpha, q.ID, meta, err)
			}
			if q.Category == "negative_unanswerable" {
				negCount++
				if len(hits) > 0 {
					hybNegFPR++
				}
				qv := qMap[q.Query]
				for _, dv := range docVecs {
					if abstDot(qv, dv) >= minVectorCosine {
						legacyVecFPR++
						break
					}
				}
				continue
			}
			switch q.Category {
			case "exact_symbol":
				exactR1 += computeRecallAtK(hits, byID, q.Relevance, 1)
				exactN++
			case "prose_title":
				proseR5 += computeRecallAtK(hits, byID, q.Relevance, 5)
				proseN++
			case "synonym_paraphrase":
				synR5 += computeRecallAtK(hits, byID, q.Relevance, 5)
				synN++
			case "cross_lingual_en_es":
				xlingR5 += computeRecallAtK(hits, byID, q.Relevance, 5)
				xlingN++
			case "redundant_cluster":
				redR5 += computeRecallAtK(hits, byID, q.Relevance, 5)
				redN++
			}
		}
		for _, zq := range m.ZeroOverlap {
			opts := SearchOptions{Project: evalProjectName, Scope: evalScope, Limit: 10}
			hits, meta, err := s.SearchHybridPreviewsContext(ctx, zq.Query, opts)
			if err != nil || meta.SearchMode != SearchModeHybrid {
				t.Fatalf("alpha=%.1f zero-overlap=%s meta=%+v err=%v", alpha, zq.ID, meta, err)
			}
			zoR5 += computeRecallAtK(hits, byID, map[string]int{zq.TargetID: 3}, 5)
		}
		zoN := float64(len(m.ZeroOverlap))

		t.Logf("alpha=%.1f | legacy_vec_FPR(>=0.25)=%.2f -> hyb_FPR=%.2f | exactR1=%.2f proseR5=%.2f synR5=%.2f xlingR5=%.2f zoR5=%.2f redR5=%.2f",
			alpha, float64(legacyVecFPR)/float64(negCount), float64(hybNegFPR)/float64(negCount),
			exactR1/exactN, proseR5/proseN, synR5/synN, xlingR5/xlingN, zoR5/zoN, redR5/redN)
		if hybNegFPR != 0 {
			t.Errorf("alpha=%.1f hyb_FPR = %d/%d, want 0", alpha, hybNegFPR, negCount)
		}
		if exactR1/exactN < 1.0 || proseR5/proseN < 1.0 || synR5/synN < 1.0 || xlingR5/xlingN < 0.90 || zoR5/zoN < 0.90 {
			t.Errorf("alpha=%.1f answerable recall collapsed", alpha)
		}
	}
}

func TestHybridAbstention_ClusterDominatedCorpus_MeanVsMAD(t *testing.T) {
	const (
		dims       = 384
		effDims    = 100
		clusterN   = 30
		unrelatedN = 90
		totalN     = clusterN + unrelatedN
	)
	alpha := math.Sqrt(0.55 / 0.45)
	cone := abstConeAtLastDim(dims)
	rng := rand.New(rand.NewSource(424242))

	clusterCenterRaw := abstRandomUnitInSubspace(rng, dims, effDims, cone)
	docs := make([][]float32, totalN)
	for i := range clusterN {
		docs[i] = abstTargetDocForCosine(rng, dims, effDims, clusterCenterRaw, cone, alpha, 0.92)
	}
	for i := clusterN; i < totalN; i++ {
		docs[i] = abstShiftUnitVec(abstRandomUnitInSubspace(rng, dims, effDims, cone), cone, alpha)
	}

	kN := normalUpperTailZ(totalN, vectorExtremeTailAlpha)
	naiveClusterHits, robustClusterHits := 0, 0
	const clusterQ = 20
	for range clusterQ {
		qv := abstTargetDocForCosine(rng, dims, effDims, clusterCenterRaw, cone, alpha, 0.92)
		cosines := make([]float32, totalN)
		for i, dv := range docs {
			cosines[i] = abstDot(qv, dv)
		}
		mu, sd := abstMeanStd(cosines)
		naiveThr := float32(mu + kN*sd)
		st := computeAdaptiveVectorThreshold(cosines, minVectorCosine)
		for i := range clusterN {
			if cosines[i] >= naiveThr {
				naiveClusterHits++
				break
			}
		}
		for i := range clusterN {
			if cosines[i] >= st.threshold {
				robustClusterHits++
				break
			}
		}
	}

	const unansQ = 100
	robustFP := 0
	for range unansQ {
		qv := abstShiftUnitVec(abstRandomUnitInSubspace(rng, dims, effDims, cone), cone, alpha)
		cosines := make([]float32, totalN)
		for i, dv := range docs {
			cosines[i] = abstDot(qv, dv)
		}
		st := computeAdaptiveVectorThreshold(cosines, minVectorCosine)
		for _, c := range cosines {
			if c >= st.threshold {
				robustFP++
				break
			}
		}
	}

	naiveRec := float64(naiveClusterHits) / clusterQ
	robRec := float64(robustClusterHits) / clusterQ
	robFPR := float64(robustFP) / unansQ
	t.Logf("cluster-dominated (30/120): Mean+k*SD recall=%.4f | Med+k*MAD/Q16 recall=%.4f unans_FPR=%.4f", naiveRec, robRec, robFPR)

	if naiveRec >= 0.50 {
		t.Errorf("expected naive Mean+k*SD recall collapse (<0.50), got %.4f", naiveRec)
	}
	if robRec != 1.0 {
		t.Errorf("robust cluster recall = %.4f, want 1.0000", robRec)
	}
	if robFPR > 0.10 {
		t.Errorf("robust unanswerable FPR = %.4f, want <= 0.10", robFPR)
	}
}

func TestHybridAbstention_CorpusScaleExtremeValue(t *testing.T) {
	const (
		dims  = 384
		alpha = 1.0
		numQ  = 100
	)
	cone := abstConeVector(dims)
	for si, n := range []int{100, 500, 2000, 5000} {
		rng := rand.New(rand.NewSource(int64(9000 + si*31)))
		docs := make([][]float32, n)
		for i := range n {
			docs[i] = abstShiftUnitVec(abstRandomUnitInSubspace(rng, dims, dims, nil), cone, alpha)
		}
		adapFP := 0
		var kUsed float64
		for range numQ {
			qv := abstShiftUnitVec(abstRandomUnitInSubspace(rng, dims, dims, nil), cone, alpha)
			cosines := make([]float32, n)
			for i, dv := range docs {
				cosines[i] = abstDot(qv, dv)
			}
			st := computeAdaptiveVectorThreshold(cosines, minVectorCosine)
			kUsed = st.kFactor
			for _, c := range cosines {
				if c >= st.threshold {
					adapFP++
					break
				}
			}
		}
		adapFPR := float64(adapFP) / numQ
		t.Logf("N=%4d | k(N)=%.3f | adaptive_FPR=%.2f", n, kUsed, adapFPR)
		if adapFPR > 0.12 {
			t.Errorf("N=%d adaptive k(N) FPR = %.4f, want <= 0.12", n, adapFPR)
		}
	}
}

func TestHybridAbstention_UncachedExactScanParity(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("parity-s1", "parity", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(777))
	cone := abstConeAtLastDim(32)
	for i := range 25 {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "parity-s1",
			Type:      "pattern",
			Title:     fmt.Sprintf("Parity doc %02d", i),
			Content:   "Parity observation body",
			Project:   "parity",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		vec := cone
		if i > 0 {
			vec = abstShiftUnitVec(abstRandomUnitInSubspace(rng, 32, 32, cone), cone, 1.0)
		}
		if err := s.SetObservationEmbedding(id, "parity-model", vec); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	opts := SearchOptions{Project: "parity", Scope: "project"}
	now := time.Now().UTC()

	cTotal, cEmb, cOther, cHits, cDim, cStats, snap, err := s.scanVectorsWithCache(ctx, opts, "parity-model", cone, 10, minVectorCosine, true, now)
	if err != nil || cDim || snap == nil || cTotal != 25 || cEmb != 25 || cOther != 0 {
		t.Fatalf("cached scan unexpected: total=%d emb=%d other=%d dim=%v snapNil=%v err=%v", cTotal, cEmb, cOther, cDim, snap == nil, err)
	}
	uHits, uDim, uStats, err := s.exactVectorScan(ctx, opts, "parity-model", cone, 10, minVectorCosine, true)
	if err != nil || uDim {
		t.Fatalf("uncached scan unexpected: dim=%v err=%v", uDim, err)
	}
	if !cStats.calibrated || cStats != uStats {
		t.Fatalf("stats mismatch: cached=%+v uncached=%+v", cStats, uStats)
	}
	if len(cHits) != len(uHits) {
		t.Fatalf("hits len mismatch: cached=%+v uncached=%+v", cHits, uHits)
	}
	for i := range cHits {
		if cHits[i].id != uHits[i].id || math.Abs(float64(cHits[i].cos-uHits[i].cos)) > 1e-6 {
			t.Fatalf("hit %d mismatch: cached=%+v uncached=%+v", i, cHits[i], uHits[i])
		}
	}
}

func TestHybridAbstention_ManualMinScoreOverride(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("ovr-s1", "ovr", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "ovr-s1",
		Type:      "pattern",
		Title:     "Manual override target",
		Content:   "Unrelated body tokens.",
		Project:   "ovr",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Stored vector has cosine 0.60 with query [1, 0, 0, 0].
	if err := s.SetObservationEmbedding(id, "ovr-model", []float32{0.6, 0.8, 0, 0}); err != nil {
		t.Fatal(err)
	}
	emb := &fixtureEmbedder{model: "ovr-model", byTxt: map[string][]float32{"semantic lookup": {1, 0, 0, 0}}}
	s.SetEmbedder(emb)
	ctx := context.Background()
	opts := SearchOptions{Project: "ovr", Scope: "project", Limit: 5}

	// Override 0.75 rejects cosine 0.60.
	s.SetVectorMinScore(0.75, true)
	hits, meta, err := s.SearchHybridPreviewsContext(ctx, "semantic lookup", opts)
	if err != nil || meta.SearchMode != SearchModeHybrid || len(hits) != 0 {
		t.Fatalf("override 0.75 expected 0 hits, got hits=%+v meta=%+v err=%v", hits, meta, err)
	}

	// Invalid values (NaN, out-of-range) are ignored and preserve active 0.75 override.
	s.SetVectorMinScore(float32(math.NaN()), true)
	s.SetVectorMinScore(1.5, true)
	s.SetVectorMinScore(-1.5, true)
	if got, ok := s.vectorMinScoreOverride(); !ok || got != 0.75 {
		t.Fatalf("invalid override mutated state: got=%v ok=%v, want 0.75/true", got, ok)
	}

	// Disabling override restores default (<20 docs -> minVectorCosine 0.25), returning cosine 0.60 hit.
	s.SetVectorMinScore(0, false)
	hits, meta, err = s.SearchHybridPreviewsContext(ctx, "semantic lookup", opts)
	if err != nil || meta.SearchMode != SearchModeHybrid || len(hits) != 1 || hits[0].ID != id {
		t.Fatalf("cleared override expected hit %d, got hits=%+v meta=%+v err=%v", id, hits, meta, err)
	}

	// SetEmbedder(nil) clears active override.
	s.SetVectorMinScore(0.80, true)
	s.SetEmbedder(nil)
	if _, ok := s.vectorMinScoreOverride(); ok {
		t.Fatal("expected SetEmbedder(nil) to clear min-score override")
	}
}

func TestHybridAbstention_LiveOllamaEval(t *testing.T) {
	rawURL := os.Getenv("ENGRAM_TEST_EMBED_URL")
	model := os.Getenv("ENGRAM_TEST_EMBED_MODEL")
	if rawURL == "" || model == "" {
		t.Skip("set ENGRAM_TEST_EMBED_URL and ENGRAM_TEST_EMBED_MODEL to run live neural eval")
	}
	ctx := context.Background()
	client := embed.NewHTTPClient(embed.Config{
		URL:     rawURL,
		Model:   model,
		APIKey:  os.Getenv("ENGRAM_TEST_EMBED_API_KEY"),
		Timeout: 180 * time.Second,
	})
	docs, qs := loadEvalFixtures(t)
	s, byID := loadEvalStore(t, docs)
	manifest, _ := loadEvalEmbeddings(t)

	if _, err := client.Embed(ctx, []string{"warmup"}); err != nil {
		t.Fatalf("warmup Embed(%s): %v", model, err)
	}
	res, err := s.BackfillEmbeddings(ctx, client, BackfillOptions{Project: evalProjectName, BatchSize: 8})
	if err != nil || res.Embedded != len(docs) {
		t.Fatalf("BackfillEmbeddings(%s): res=%+v err=%v", model, res, err)
	}

	type item struct {
		id, cat, query, mode string
		limit                int
		rel                  map[string]int
	}
	items := make([]item, 0, len(qs.SearchQueries)+len(manifest.ZeroOverlap))
	for _, q := range qs.SearchQueries {
		lim := q.Limit
		if lim <= 0 {
			lim = 10
		}
		items = append(items, item{q.ID, q.Category, q.Query, q.MatchMode, lim, q.Relevance})
	}
	for _, zq := range manifest.ZeroOverlap {
		items = append(items, item{zq.ID, "zero_overlap_en_es", zq.Query, "", 10, map[string]int{zq.TargetID: 3}})
	}

	qMap := make(map[string][]float32, len(items))
	qTexts := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if !seen[it.query] {
			seen[it.query] = true
			qTexts = append(qTexts, it.query)
		}
	}
	for i := 0; i < len(qTexts); i += 8 {
		end := min(i+8, len(qTexts))
		vecs, embErr := client.Embed(ctx, qTexts[i:end])
		if embErr != nil || len(vecs) != end-i {
			t.Fatalf("Embed queries[%d:%d]: len=%d err=%v", i, end, len(vecs), embErr)
		}
		for j, v := range vecs {
			nv, nErr := embed.Normalize(v)
			if nErr != nil {
				t.Fatalf("Normalize %q: %v", qTexts[i+j], nErr)
			}
			qMap[qTexts[i+j]] = nv
		}
	}
	s.SetEmbedder(&fixtureEmbedder{model: model, byTxt: qMap})

	type agg struct {
		n              int
		r5             float64
		legFP, calFP   int
		hybFP          int
	}
	aggs := make(map[string]*agg)
	now := time.Now().UTC()
	for _, it := range items {
		a := aggs[it.cat]
		if a == nil {
			a = &agg{}
			aggs[it.cat] = a
		}
		opts := SearchOptions{Project: evalProjectName, Scope: evalScope, Limit: it.limit, MatchMode: it.mode}
		poolSize := min(max(defaultHybridPoolMin, it.limit*3), maxHybridPoolSize)
		_, _, _, legHits, legDim, _, _, lErr := s.scanVectorsWithCache(ctx, opts, model, qMap[it.query], poolSize, minVectorCosine, false, now)
		if lErr != nil || legDim {
			t.Fatalf("legacy scan %s: dim=%v err=%v", it.id, legDim, lErr)
		}
		_, _, _, calHits, calDim, _, _, cErr := s.scanVectorsWithCache(ctx, opts, model, qMap[it.query], poolSize, minVectorCosine, true, now)
		if cErr != nil || calDim {
			t.Fatalf("calibrated scan %s: dim=%v err=%v", it.id, calDim, cErr)
		}
		hybHits, meta, hErr := s.SearchHybridPreviewsContext(ctx, it.query, opts)
		if hErr != nil || meta.SearchMode != SearchModeHybrid {
			t.Fatalf("hybrid %s: meta=%+v err=%v", it.id, meta, hErr)
		}
		a.n++
		if it.cat == "negative_unanswerable" {
			if len(legHits) > 0 {
				a.legFP++
			}
			if len(calHits) > 0 {
				a.calFP++
			}
			if len(hybHits) > 0 {
				a.hybFP++
			}
			continue
		}
		a.r5 += computeRecallAtK(hybHits, byID, it.rel, 5)
	}

	cats := make([]string, 0, len(aggs))
	for k := range aggs {
		cats = append(cats, k)
	}
	sort.Strings(cats)
	t.Logf("Live Ollama Verification (model=%s, dims=%d, embedded=%d):", res.Model, res.Dims, res.Embedded)
	for _, c := range cats {
		a := aggs[c]
		if c == "negative_unanswerable" {
			t.Logf("  %-22s n=%2d | legVec_FPR=%.4f calVec_FPR=%.4f hyb_FPR=%.4f",
				c, a.n, float64(a.legFP)/float64(a.n), float64(a.calFP)/float64(a.n), float64(a.hybFP)/float64(a.n))
			continue
		}
		t.Logf("  %-22s n=%2d | hyb_R@5=%.4f", c, a.n, a.r5/float64(a.n))
	}
}
