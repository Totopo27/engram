package store

import (
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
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
		if q.Category == "synonym_paraphrase" || q.Category == "cross_lingual_en_es" {
			for docID, g := range q.Relevance {
				if g <= 0 {
					continue
				}
				doc := docByID[docID]
				if run := maxConsecutiveSharedWords(q.Query, doc.Title+" "+doc.Content); run >= 4 {
					t.Errorf("query %s (%s) shares %d consecutive words with gold doc %s (max allowed: 3)", q.ID, q.Category, run, docID)
				}
			}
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

	var macroR1, macroR5, macroR10, macroMRR, macroNDCG, macroTokRF, macroMedChr float64
	answerableCats := 0
	for name, m := range sc.Categories {
		if m.MedianReplyChars < 0 {
			t.Errorf("%s.median_reply_chars negative: %.4f", name, m.MedianReplyChars)
		}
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
		macroTokRF += m.TokensPerUniqueRelevantFact
		macroMedChr += m.MedianReplyChars
		answerableCats++
	}
	mf := float64(answerableCats)
	ma := sc.MacroAnswerable
	checkMono("MACRO_ANSWERABLE", ma.RecallAt1, ma.RecallAt5, ma.RecallAt10)
	if math.Abs(ma.RecallAt1-macroR1/mf) > 0.0002 ||
		math.Abs(ma.RecallAt5-macroR5/mf) > 0.0002 ||
		math.Abs(ma.RecallAt10-macroR10/mf) > 0.0002 ||
		math.Abs(ma.MRRAt10-macroMRR/mf) > 0.0002 ||
		math.Abs(ma.NDCGAt10-macroNDCG/mf) > 0.0002 ||
		math.Abs(ma.TokensPerUniqueRelevantFact-macroTokRF/mf) > 0.0002 ||
		math.Abs(ma.MedianReplyChars-macroMedChr/mf) > 0.0002 {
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

func TestSearchEvalMetrics_MedianAndNGramLeakage(t *testing.T) {
	t.Run("medianFloat64", func(t *testing.T) {
		cases := []struct {
			name string
			in   []int
			want float64
		}{
			{"empty", nil, 0},
			{"single", []int{42}, 42},
			{"odd_unsorted", []int{30, 10, 50, 20, 40}, 30},
			{"even_unsorted_midpoint", []int{40, 10, 21, 12}, 16.5},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				orig := slices.Clone(tc.in)
				got := medianFloat64(tc.in)
				if math.Abs(got-tc.want) > 1e-9 {
					t.Errorf("medianFloat64(%v) = %.4f, want %.4f", orig, got, tc.want)
				}
				if !slices.Equal(tc.in, orig) {
					t.Errorf("medianFloat64 mutated input slice: got %v, want %v", tc.in, orig)
				}
			})
		}
	})

	t.Run("maxConsecutiveSharedWords", func(t *testing.T) {
		cases := []struct {
			name  string
			query string
			doc   string
			want  int
		}{
			{"disjoint", "cache eviction policy", "Redis invalidation strategy", 0},
			{"scattered_single_words", "alpha beta gamma", "alpha one beta two gamma", 1},
			{"punctuation_splits_version_and_hyphen", "release 1.4.0 no-arg", "release 1 4 0 no arg", 6},
			{"punctuation_breaks_false_join", "1.4.0 no-arg", "140 noarg", 0},
			{"three_consecutive_words", "single writer sqlite lease", "use single writer sqlite locks", 3},
			{"four_consecutive_words", "single writer sqlite lease", "guard single writer sqlite lease rows", 4},
			{"spanish_diacritics_and_case", "Invalidación de Caché", "estrategia: invalidación de caché en pagos", 3},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := maxConsecutiveSharedWords(tc.query, tc.doc); got != tc.want {
					t.Errorf("maxConsecutiveSharedWords(%q, %q) = %d, want %d", tc.query, tc.doc, got, tc.want)
				}
			})
		}
	})
}

func TestSearchEvalRegressionGates_TokenBudgetAndMetrics(t *testing.T) {
	baseScorecard := func() evalScorecard {
		return evalScorecard{
			SchemaVersion: 1,
			CorpusDocs:    10,
			Categories: map[string]evalCategoryMetrics{
				"synonym_paraphrase": {
					Queries:                     2,
					RecallAt1:                   0.5,
					RecallAt5:                   1.0,
					RecallAt10:                  1.0,
					MRRAt10:                     0.75,
					NDCGAt10:                    0.8,
					UniqueTopicRatioAt5:         0.9,
					TokensPerUniqueRelevantFact: 100.0,
					MedianReplyChars:            500.0,
					PreviewSignalHitRate:        0.5,
				},
				"negative_unanswerable": {
					Queries:           2,
					FalsePositiveRate: 0.2,
					MedianReplyChars:  200.0,
				},
			},
			MacroAnswerable: evalCategoryMetrics{
				Queries:                     2,
				TokensPerUniqueRelevantFact: 100.0,
				MedianReplyChars:            500.0,
			},
			StaleLeakageRate: 0.1,
			CandidateRelevance: map[string]evalCandidateMetrics{
				"all": {Pairs: 4, F1: 0.8},
			},
			Context: evalContextMetrics{
				Bytes:                4000,
				EstTokens:            1000.0,
				DirectIDRate:         0.5,
				PreviewSignalHitRate: 0.5,
			},
		}
	}
	cloneScorecard := func(src evalScorecard) evalScorecard {
		dst := src
		dst.Categories = make(map[string]evalCategoryMetrics, len(src.Categories))
		for k, v := range src.Categories {
			dst.Categories[k] = v
		}
		dst.CandidateRelevance = make(map[string]evalCandidateMetrics, len(src.CandidateRelevance))
		for k, v := range src.CandidateRelevance {
			dst.CandidateRelevance[k] = v
		}
		return dst
	}

	cases := []struct {
		name      string
		setup     func(base, cur *evalScorecard)
		wantCount int
		wantSub   []string
	}{
		{
			name:      "identical_scorecard_passes",
			setup:     func(_, _ *evalScorecard) {},
			wantCount: 0,
		},
		{
			name: "budget_within_10pct_passes",
			setup: func(_, cur *evalScorecard) {
				m := cur.Categories["synonym_paraphrase"]
				m.TokensPerUniqueRelevantFact = 105.0
				m.MedianReplyChars = 525.0
				cur.Categories["synonym_paraphrase"] = m
				neg := cur.Categories["negative_unanswerable"]
				neg.MedianReplyChars = 210.0
				cur.Categories["negative_unanswerable"] = neg
				cur.MacroAnswerable.TokensPerUniqueRelevantFact = 105.0
				cur.MacroAnswerable.MedianReplyChars = 525.0
				cur.Context.EstTokens = 1050.0
				cur.Context.Bytes = 4200
			},
			wantCount: 0,
		},
		{
			name: "category_tokens_per_rf_regression",
			setup: func(_, cur *evalScorecard) {
				m := cur.Categories["synonym_paraphrase"]
				m.TokensPerUniqueRelevantFact = 111.0
				cur.Categories["synonym_paraphrase"] = m
			},
			wantCount: 1,
			wantSub:   []string{"synonym_paraphrase.tokens_per_unique_relevant_fact"},
		},
		{
			name: "category_median_reply_chars_regression",
			setup: func(_, cur *evalScorecard) {
				m := cur.Categories["synonym_paraphrase"]
				m.MedianReplyChars = 551.0
				cur.Categories["synonym_paraphrase"] = m
			},
			wantCount: 1,
			wantSub:   []string{"synonym_paraphrase.median_reply_chars"},
		},
		{
			name: "negative_median_reply_chars_regression",
			setup: func(_, cur *evalScorecard) {
				neg := cur.Categories["negative_unanswerable"]
				neg.MedianReplyChars = 221.0
				cur.Categories["negative_unanswerable"] = neg
			},
			wantCount: 1,
			wantSub:   []string{"negative_unanswerable.median_reply_chars"},
		},
		{
			name: "macro_budget_regressions",
			setup: func(_, cur *evalScorecard) {
				cur.MacroAnswerable.TokensPerUniqueRelevantFact = 111.0
				cur.MacroAnswerable.MedianReplyChars = 551.0
			},
			wantCount: 2,
			wantSub:   []string{"macro_answerable.tokens_per_unique_relevant_fact", "macro_answerable.median_reply_chars"},
		},
		{
			name: "context_budget_regressions",
			setup: func(_, cur *evalScorecard) {
				cur.Context.EstTokens = 1101.0
				cur.Context.Bytes = 4401
			},
			wantCount: 2,
			wantSub:   []string{"context.est_tokens", "context.bytes"},
		},
		{
			name: "zero_baseline_budget_rejects_nonzero",
			setup: func(base, cur *evalScorecard) {
				negBase := base.Categories["negative_unanswerable"]
				negBase.MedianReplyChars = 0
				base.Categories["negative_unanswerable"] = negBase
				negCur := cur.Categories["negative_unanswerable"]
				negCur.MedianReplyChars = 10
				cur.Categories["negative_unanswerable"] = negCur
			},
			wantCount: 1,
			wantSub:   []string{"negative_unanswerable.median_reply_chars"},
		},
		{
			name: "recall_and_mrr_drop_rejected",
			setup: func(_, cur *evalScorecard) {
				m := cur.Categories["synonym_paraphrase"]
				m.RecallAt1 = 0.45
				m.MRRAt10 = 0.70
				cur.Categories["synonym_paraphrase"] = m
			},
			wantCount: 2,
			wantSub:   []string{"synonym_paraphrase.recall_at_1", "synonym_paraphrase.mrr_at_10"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := baseScorecard()
			cur := cloneScorecard(base)
			tc.setup(&base, &cur)
			got := evalRegressions(base, cur)
			if len(got) != tc.wantCount {
				t.Fatalf("got %d regressions %v, want %d", len(got), got, tc.wantCount)
			}
			joined := strings.Join(got, "\n")
			for _, sub := range tc.wantSub {
				if !strings.Contains(joined, sub) {
					t.Errorf("expected regression containing %q, got:\n%s", sub, joined)
				}
			}
		})
	}
}
