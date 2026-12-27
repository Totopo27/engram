package store

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSearchEvalMetrics_NDCGMathAndBoundaries(t *testing.T) {
	byID := map[int64]evalCorpusDoc{
		1: {DocID: "d1"},
		2: {DocID: "d2"},
		3: {DocID: "d3"},
		4: {DocID: "d4"},
	}
	rel := map[string]int{"d1": 3, "d2": 2, "d3": 1}

	assertNear := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: got %.10f, want %.10f", name, got, want)
		}
	}

	// Perfect graded order {3, 2, 1} => 1.0
	assertNear("perfect_order", computeNDCGAtK([]SearchPreviewResult{{ID: 1}, {ID: 2}, {ID: 3}}, byID, rel, 10), 1.0)

	// Reversed order {1, 2, 3}
	dcgRev := (math.Pow(2, 1)-1)/math.Log2(2) + (math.Pow(2, 2)-1)/math.Log2(3) + (math.Pow(2, 3)-1)/math.Log2(4)
	idcg := (math.Pow(2, 3)-1)/math.Log2(2) + (math.Pow(2, 2)-1)/math.Log2(3) + (math.Pow(2, 1)-1)/math.Log2(4)
	assertNear("reversed_order", computeNDCGAtK([]SearchPreviewResult{{ID: 3}, {ID: 2}, {ID: 1}}, byID, rel, 10), dcgRev/idcg)

	// Partial match {d4(0), d2(2)} at k=2
	dcgPart := (math.Pow(2, 2) - 1) / math.Log2(3)
	idcg2 := (math.Pow(2, 3)-1)/math.Log2(2) + (math.Pow(2, 2)-1)/math.Log2(3)
	assertNear("partial_k2", computeNDCGAtK([]SearchPreviewResult{{ID: 4}, {ID: 2}}, byID, rel, 2), dcgPart/idcg2)

	// Boundaries
	assertNear("empty_results", computeNDCGAtK(nil, byID, rel, 10), 0.0)
	assertNear("empty_relevance", computeNDCGAtK([]SearchPreviewResult{{ID: 1}}, byID, map[string]int{}, 10), 0.0)
	assertNear("zero_negative_grades", computeNDCGAtK([]SearchPreviewResult{{ID: 1}, {ID: 2}}, byID, map[string]int{"d1": 0, "d2": -1}, 10), 0.0)
	assertNear("k_zero", computeNDCGAtK([]SearchPreviewResult{{ID: 1}}, byID, rel, 0), 0.0)
	assertNear("k_larger_than_len", computeNDCGAtK([]SearchPreviewResult{{ID: 1}}, byID, rel, 50), 7.0/idcg)
	assertNear("unknown_result_id", computeNDCGAtK([]SearchPreviewResult{{ID: 999}}, byID, rel, 10), 0.0)

	// Duplicate result IDs must NOT inflate nDCG above 1.0 (honest bug probe!).
	dup := computeNDCGAtK([]SearchPreviewResult{{ID: 1}, {ID: 1}, {ID: 1}}, byID, map[string]int{"d1": 3}, 3)
	if dup > 1.0+1e-9 {
		t.Errorf("duplicate_results inflated nDCG above 1.0: got %.6f, want <= 1.0", dup)
	}
}

func TestSearchEvalMetrics_RecallMathAndBoundaries(t *testing.T) {
	byID := map[int64]evalCorpusDoc{
		1: {DocID: "d1"},
		2: {DocID: "d2"},
		3: {DocID: "d3"},
		4: {DocID: "d4"},
	}
	rel := map[string]int{"d1": 3, "d2": 1, "d3": 0, "d4": -2}

	cases := []struct {
		name    string
		results []SearchPreviewResult
		rel     map[string]int
		k       int
		want    float64
	}{
		{"k0", []SearchPreviewResult{{ID: 1}}, rel, 0, 0},
		{"k1_hit", []SearchPreviewResult{{ID: 1}, {ID: 2}}, rel, 1, 0.5},
		{"k5_full", []SearchPreviewResult{{ID: 3}, {ID: 1}, {ID: 2}}, rel, 5, 1.0},
		{"k10_partial", []SearchPreviewResult{{ID: 2}, {ID: 3}}, rel, 10, 0.5},
		{"duplicate_dedup", []SearchPreviewResult{{ID: 1}, {ID: 1}, {ID: 1}}, rel, 5, 0.5},
		{"empty_results", nil, rel, 5, 0},
		{"empty_rel", []SearchPreviewResult{{ID: 1}}, map[string]int{}, 5, 0},
		{"non_positive_rel", []SearchPreviewResult{{ID: 3}, {ID: 4}}, rel, 5, 0},
		{"unknown_id", []SearchPreviewResult{{ID: 404}}, rel, 5, 0},
	}
	for _, tc := range cases {
		if got := computeRecallAtK(tc.results, byID, tc.rel, tc.k); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %.6f, want %.6f", tc.name, got, tc.want)
		}
	}
}

func TestSearchEvalMetrics_CandidatePairsAndHelpers(t *testing.T) {
	if got := evaluateCandidatePairs(nil); got["all"].Pairs != 0 || got["all"].F1 != 0 {
		t.Fatalf("empty pairs unexpected: %+v", got)
	}

	allTP := evaluateCandidatePairs([]evalCandidatePair{
		{ID: "p1", Lang: "en", SourceTitle: "SQLite WAL busy timeout", TargetTitle: "SQLite WAL busy timeout", Expected: true},
		{ID: "p2", Lang: "es", SourceTitle: "Cache Redis despliegue", TargetTitle: "Cache Redis despliegue", Expected: true},
	})
	if allTP["all"].Precision != 1 || allTP["all"].Recall != 1 || allTP["all"].F1 != 1 {
		t.Fatalf("allTP expected P/R/F1=1, got %+v", allTP["all"])
	}

	mixed := evaluateCandidatePairs([]evalCandidatePair{
		{ID: "m1", Lang: "fr", SourceTitle: "alpha beta", TargetTitle: "alpha beta", Expected: true},
		{ID: "m2", Lang: "fr", SourceTitle: "alpha beta", TargetTitle: "alpha beta", Expected: false},
		{ID: "m3", Lang: "fr", SourceTitle: "alpha beta", TargetTitle: "gamma delta", Expected: true},
	})
	fr := mixed["fr"]
	if fr.Pairs != 3 || math.Abs(fr.Precision-0.5) > 1e-4 || math.Abs(fr.Recall-0.5) > 1e-4 || math.Abs(fr.F1-0.5) > 1e-4 {
		t.Fatalf("mixed fr unexpected: %+v", fr)
	}

	if got := docClusterKey(evalCorpusDoc{Cluster: "c1", TopicKey: "t1", DocID: "d1"}); got != "c1" {
		t.Errorf("cluster precedence = %q, want c1", got)
	}
	if got := docClusterKey(evalCorpusDoc{TopicKey: "t1", DocID: "d1"}); got != "t1" {
		t.Errorf("topic_key precedence = %q, want t1", got)
	}
	if got := docClusterKey(evalCorpusDoc{DocID: "d1"}); got != "d1" {
		t.Errorf("doc_id fallback = %q, want d1", got)
	}

	if round4(0.12345) != 0.1235 || round4(-0.12345) != -0.1235 || round4(1.00004) != 1.0 {
		t.Errorf("round4 boundary mismatch")
	}
	if safeDiv(5, 0) != 0 || safeDiv(0, 0) != 0 || safeDiv(5, 2) != 2.5 {
		t.Errorf("safeDiv mismatch")
	}
}

func TestSearchEvalBulletRegex_AllFormats(t *testing.T) {
	matched := []struct {
		line    string
		title   string
		id      string
		preview string
	}{
		{"- [pattern] **Plain title**: Preview text", "Plain title", "", "Preview text"},
		{"- [bugfix] **ID title** (#42): Preview text", "ID title", "42", "Preview text"},
		{"- [decision] **Compact title**", "Compact title", "", ""},
		{"- [config] **Compact ID** (#99)", "Compact ID", "99", ""},
		{"- [discovery] **Title: with colon** (#7): Preview: with colon", "Title: with colon", "7", "Preview: with colon"},
	}
	for _, tc := range matched {
		m := evalBulletRegex.FindStringSubmatch(tc.line)
		if m == nil {
			t.Errorf("expected match for %q", tc.line)
			continue
		}
		if m[1] != tc.title || m[2] != tc.id || m[3] != tc.preview {
			t.Errorf("line %q => (%q, %q, %q), want (%q, %q, %q)", tc.line, m[1], m[2], m[3], tc.title, tc.id, tc.preview)
		}
	}

	ignored := []string{"### Pinned", "---", "", "Plain paragraph", "- bullet without type"}
	for _, line := range ignored {
		if evalBulletRegex.MatchString(line) {
			t.Errorf("expected non-match for %q", line)
		}
	}
}

func TestSearchEvalFixtures_DeepAdversarialIntegrity(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	docByID := make(map[string]evalCorpusDoc, len(docs))
	for _, d := range docs {
		docByID[d.DocID] = d
		if strings.TrimSpace(d.Type) == "" {
			t.Errorf("doc %s has empty type", d.DocID)
		}
		if d.AgeDays < 0 {
			t.Errorf("doc %s has negative age_days=%d", d.DocID, d.AgeDays)
		}
		lowerContent := strings.ToLower(d.Content)
		for _, needle := range d.SignalNeedles {
			if !strings.Contains(lowerContent, strings.ToLower(needle)) {
				t.Errorf("doc %s signal_needle %q not found in content", d.DocID, needle)
			}
		}
	}

	// Detect self-references and cycles in superseded_by.
	for _, d := range docs {
		if d.SupersededBy == "" {
			continue
		}
		if d.SupersededBy == d.DocID {
			t.Errorf("doc %s supersedes itself", d.DocID)
			continue
		}
		visited := map[string]bool{d.DocID: true}
		cur := d.SupersededBy
		for cur != "" {
			if visited[cur] {
				t.Errorf("cycle in superseded_by starting at %s", d.DocID)
				break
			}
			visited[cur] = true
			cur = docByID[cur].SupersededBy
		}
	}

	qIDs := make(map[string]bool, len(qs.SearchQueries))
	for _, q := range qs.SearchQueries {
		if qIDs[q.ID] {
			t.Errorf("duplicate search query id %q", q.ID)
		}
		qIDs[q.ID] = true
		switch q.MatchMode {
		case "", "all", "any":
		default:
			t.Errorf("query %s has invalid match_mode %q", q.ID, q.MatchMode)
		}
		if q.Limit < 0 {
			t.Errorf("query %s has negative limit %d", q.ID, q.Limit)
		}
		if q.Category == "negative_unanswerable" {
			if len(q.Relevance) != 0 {
				t.Errorf("negative query %s must have empty relevance, got %v", q.ID, q.Relevance)
			}
			continue
		}
		pos := 0
		for docID, g := range q.Relevance {
			if g < 1 || g > 3 {
				t.Errorf("query %s doc %s has grade %d outside 1..3", q.ID, docID, g)
			}
			if g > 0 {
				pos++
			}
		}
		if pos == 0 {
			t.Errorf("answerable query %s has zero positive relevance entries", q.ID)
		}
	}

	pIDs := make(map[string]bool, len(qs.CandidatePairs))
	for _, p := range qs.CandidatePairs {
		if pIDs[p.ID] {
			t.Errorf("duplicate candidate pair id %q", p.ID)
		}
		pIDs[p.ID] = true
	}

	tIDs := make(map[string]bool, len(qs.TemporalQueries))
	for _, tq := range qs.TemporalQueries {
		if tIDs[tq.ID] {
			t.Errorf("duplicate temporal query id %q", tq.ID)
		}
		tIDs[tq.ID] = true
		if len(tq.ActiveDocIDs) == 0 || len(tq.StaleDocIDs) == 0 {
			t.Errorf("temporal query %s must have non-empty active and stale lists", tq.ID)
		}
		active := make(map[string]bool, len(tq.ActiveDocIDs))
		for _, id := range tq.ActiveDocIDs {
			active[id] = true
		}
		for _, id := range tq.StaleDocIDs {
			if active[id] {
				t.Errorf("temporal query %s lists %s as both active and stale", tq.ID, id)
			}
			d := docByID[id]
			isExpired := d.ExpiresInDays != nil && *d.ExpiresInDays < 0
			if d.SupersededBy == "" && !isExpired {
				t.Errorf("temporal query %s stale doc %s is neither superseded nor expired", tq.ID, id)
			}
		}
	}
}

func TestSearchEvalScorecard_MathematicalInvariantsAndBaselineExactParity(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	s, byID := loadEvalStore(t, docs)
	sc := runEvalSuite(t, s, byID, qs)

	checkUnit := func(label string, v float64) {
		t.Helper()
		if v < -1e-9 || v > 1.0+1e-9 {
			t.Errorf("%s out of [0,1]: %.6f", label, v)
		}
	}
	checkMono := func(label string, r1, r5, r10 float64) {
		t.Helper()
		checkUnit(label+".R@1", r1)
		checkUnit(label+".R@5", r5)
		checkUnit(label+".R@10", r10)
		if r1 > r5+1e-9 || r5 > r10+1e-9 {
			t.Errorf("%s recall not monotonic: R@1=%.4f R@5=%.4f R@10=%.4f", label, r1, r5, r10)
		}
	}

	var macroR1, macroR5, macroR10, macroMRR, macroNDCG float64
	answerableCats := 0
	for name, m := range sc.Categories {
		if name == "negative_unanswerable" {
			checkUnit(name+".FPR", m.FalsePositiveRate)
			continue
		}
		checkMono(name, m.RecallAt1, m.RecallAt5, m.RecallAt10)
		checkUnit(name+".MRR@10", m.MRRAt10)
		checkUnit(name+".nDCG@10", m.NDCGAt10)
		checkUnit(name+".Uniq@5", m.UniqueTopicRatioAt5)
		checkUnit(name+".SigHit", m.PreviewSignalHitRate)
		macroR1 += m.RecallAt1
		macroR5 += m.RecallAt5
		macroR10 += m.RecallAt10
		macroMRR += m.MRRAt10
		macroNDCG += m.NDCGAt10
		answerableCats++
	}
	mf := float64(answerableCats)
	ma := sc.MacroAnswerable
	checkMono("MACRO_ANSWERABLE", ma.RecallAt1, ma.RecallAt5, ma.RecallAt10)
	if math.Abs(ma.RecallAt1-macroR1/mf) > 0.0002 ||
		math.Abs(ma.RecallAt5-macroR5/mf) > 0.0002 ||
		math.Abs(ma.RecallAt10-macroR10/mf) > 0.0002 ||
		math.Abs(ma.MRRAt10-macroMRR/mf) > 0.0002 ||
		math.Abs(ma.NDCGAt10-macroNDCG/mf) > 0.0002 {
		t.Errorf("MACRO_ANSWERABLE mismatch against recomputed category mean: %+v", ma)
	}
	checkUnit("stale_leakage_rate", sc.StaleLeakageRate)
	checkUnit("context.direct_id_rate", sc.Context.DirectIDRate)
	checkUnit("context.preview_signal_hit_rate", sc.Context.PreviewSignalHitRate)
	if sc.Context.Bytes > 16384 {
		t.Errorf("context bytes %d > 16384", sc.Context.Bytes)
	}
	if sc.Context.EstTokens != round4(float64(sc.Context.Bytes)/4.0) {
		t.Errorf("context EstTokens mismatch: got %.4f want %.4f", sc.Context.EstTokens, round4(float64(sc.Context.Bytes)/4.0))
	}
	if sc.Context.UniqueClusters > sc.Context.BulletCount {
		t.Errorf("unique_clusters %d > bullet_count %d", sc.Context.UniqueClusters, sc.Context.BulletCount)
	}

	var baseline evalScorecard
	readEvalJSON(t, filepath.Join("..", "..", evalBaselineFileName), &baseline)
	gotJSON, _ := json.MarshalIndent(sc, "", "  ")
	wantJSON, _ := json.MarshalIndent(baseline, "", "  ")
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("scorecard drifted from .eval-baseline.json:\ngot:\n%s\nwant:\n%s", gotJSON, wantJSON)
	}
}

func TestSearchEvalHarness_ConcurrentDeterminismRace(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	results := make([]string, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			s, byID := loadEvalStore(t, docs)
			sc := runEvalSuite(t, s, byID, qs)
			b, err := json.MarshalIndent(sc, "", "  ")
			if err != nil {
				t.Errorf("goroutine %d marshal: %v", idx, err)
				return
			}
			results[idx] = string(b)
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(results); i++ {
		if results[i] != results[0] {
			t.Fatalf("goroutine %d scorecard differed from goroutine 0", i)
		}
	}
}
