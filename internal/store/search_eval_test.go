package store

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
)

const (
	evalProjectName          = "eval-repo"
	evalScope                = "project"
	evalBaselineFileName     = ".eval-baseline.json"
	evalTolerance            = 0.01
	evalTokenBudgetTolerance = 0.10
)

var (
	updateEval      = flag.Bool("update-eval", false, "regenerate ../../.eval-baseline.json from current store behavior")
	evalBulletRegex = regexp.MustCompile(`^- \[[^\]]+\] \*\*(.+?)\*\*(?: \(#(\d+)\))?(?:: (.*))?$`)
)

type evalCorpusDoc struct {
	DocID         string   `json:"doc_id"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	TopicKey      string   `json:"topic_key"`
	Cluster       string   `json:"cluster"`
	AgeDays       int      `json:"age_days"`
	Pinned        bool     `json:"pinned"`
	Provenance    string   `json:"provenance"`
	ExpiresInDays *int     `json:"expires_in_days"`
	SupersededBy  string   `json:"superseded_by"`
	SignalNeedles []string `json:"signal_needles"`
}

type evalQuerySet struct {
	SearchQueries   []evalSearchQuery   `json:"search_queries"`
	CandidatePairs  []evalCandidatePair `json:"candidate_pairs"`
	TemporalQueries []evalTemporalQuery `json:"temporal_queries"`
}

type evalSearchQuery struct {
	ID        string         `json:"id"`
	Category  string         `json:"category"`
	Query     string         `json:"query"`
	MatchMode string         `json:"match_mode"`
	Limit     int            `json:"limit"`
	Relevance map[string]int `json:"relevance"`
}

type evalCandidatePair struct {
	ID          string `json:"id"`
	Lang        string `json:"lang"`
	SourceTitle string `json:"source_title"`
	TargetTitle string `json:"target_title"`
	Expected    bool   `json:"expected"`
}

type evalTemporalQuery struct {
	ID           string   `json:"id"`
	Query        string   `json:"query"`
	ActiveDocIDs []string `json:"active_doc_ids"`
	StaleDocIDs  []string `json:"stale_doc_ids"`
}

type evalCategoryMetrics struct {
	Queries                     int     `json:"queries"`
	RecallAt1                   float64 `json:"recall_at_1"`
	RecallAt5                   float64 `json:"recall_at_5"`
	RecallAt10                  float64 `json:"recall_at_10"`
	MRRAt10                     float64 `json:"mrr_at_10"`
	NDCGAt10                    float64 `json:"ndcg_at_10"`
	UniqueTopicRatioAt5         float64 `json:"unique_topic_ratio_at_5"`
	FalsePositiveRate           float64 `json:"false_positive_rate"`
	TokensPerUniqueRelevantFact float64 `json:"tokens_per_unique_relevant_fact"`
	MedianReplyChars            float64 `json:"median_reply_chars"`
	PreviewSignalHitRate        float64 `json:"preview_signal_hit_rate"`
}

type evalCandidateMetrics struct {
	Pairs     int     `json:"pairs"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

type evalContextMetrics struct {
	Bytes                int     `json:"bytes"`
	EstTokens            float64 `json:"est_tokens"`
	BulletCount          int     `json:"bullet_count"`
	UniqueClusters       int     `json:"unique_clusters"`
	DirectIDRate         float64 `json:"direct_id_rate"`
	PreviewSignalHitRate float64 `json:"preview_signal_hit_rate"`
}

type evalScorecard struct {
	SchemaVersion      int                             `json:"schema_version"`
	CorpusDocs         int                             `json:"corpus_docs"`
	Categories         map[string]evalCategoryMetrics  `json:"categories"`
	MacroAnswerable    evalCategoryMetrics             `json:"macro_answerable"`
	StaleLeakageRate   float64                         `json:"stale_leakage_rate"`
	CandidateRelevance map[string]evalCandidateMetrics `json:"candidate_relevance"`
	Context            evalContextMetrics              `json:"context"`
}

func loadEvalFixtures(t *testing.T) ([]evalCorpusDoc, evalQuerySet) {
	t.Helper()
	var docs []evalCorpusDoc
	readEvalJSON(t, filepath.Join("testdata", "eval_corpus.json"), &docs)
	var qs evalQuerySet
	readEvalJSON(t, filepath.Join("testdata", "eval_queries.json"), &qs)
	return docs, qs
}

func readEvalJSON(t *testing.T, path string, dst any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
}

func loadEvalStore(t *testing.T, docs []evalCorpusDoc) (*Store, map[int64]evalCorpusDoc) {
	t.Helper()
	s := newTestStore(t)
	if err := s.CreateSession("eval-session", evalProjectName, t.TempDir()); err != nil {
		t.Fatalf("create eval session: %v", err)
	}

	// Anchor relative timestamps to the current UTC hour so recency and expiry
	// behave consistently against SQLite's julianday('now').
	now := time.Now().UTC().Truncate(time.Hour)
	byID := make(map[int64]evalCorpusDoc, len(docs))

	for _, doc := range docs {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "eval-session",
			Type:      doc.Type,
			Title:     doc.Title,
			Content:   doc.Content,
			Project:   evalProjectName,
			Scope:     evalScope,
			TopicKey:  doc.TopicKey,
		})
		if err != nil {
			t.Fatalf("add observation %s: %v", doc.DocID, err)
		}
		if doc.Pinned {
			if err := s.PinObservation(id); err != nil {
				t.Fatalf("pin observation %s: %v", doc.DocID, err)
			}
		}

		ts := now.Add(-time.Duration(doc.AgeDays) * 24 * time.Hour).Format("2006-01-02 15:04:05")
		var expiresAt any
		if doc.ExpiresInDays != nil {
			expiresAt = now.Add(time.Duration(*doc.ExpiresInDays) * 24 * time.Hour).Format(time.RFC3339)
		}
		syncID := "eval-" + doc.DocID
		if _, err := s.db.Exec(
			`UPDATE observations SET sync_id = ?, created_at = ?, updated_at = ?, last_seen_at = ?, expires_at = ? WHERE id = ?`,
			syncID, ts, ts, ts, expiresAt, id,
		); err != nil {
			t.Fatalf("update metadata for %s: %v", doc.DocID, err)
		}
		byID[id] = doc
	}

	if len(byID) != len(docs) {
		t.Fatalf("loaded %d unique rows from %d corpus docs (possible topic_key collision)", len(byID), len(docs))
	}

	nowStr := now.Format("2006-01-02 15:04:05")
	for _, doc := range docs {
		if doc.SupersededBy == "" {
			continue
		}
		if _, err := s.db.Exec(
			`INSERT INTO memory_relations (sync_id, source_id, target_id, relation, reason, confidence, judgment_status, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"eval-rel-"+doc.DocID,
			"eval-"+doc.SupersededBy,
			"eval-"+doc.DocID,
			RelationSupersedes,
			"fixture supersession",
			1.0,
			JudgmentStatusJudged,
			nowStr,
			nowStr,
		); err != nil {
			t.Fatalf("insert supersedes relation for %s: %v", doc.DocID, err)
		}
	}

	return s, byID
}

func docClusterKey(doc evalCorpusDoc) string {
	if doc.Cluster != "" {
		return doc.Cluster
	}
	if doc.TopicKey != "" {
		return doc.TopicKey
	}
	return doc.DocID
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func safeDiv(num, den float64) float64 {
	if den == 0 {
		return 0
	}
	return num / den
}

func medianFloat64(vals []int) float64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := make([]int, len(vals))
	copy(sorted, vals)
	sort.Ints(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return float64(sorted[n/2])
	}
	return round4(float64(sorted[n/2-1]+sorted[n/2]) / 2.0)
}

func evalWordRuns(s string) []string {
	var words []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			words = append(words, buf.String())
			buf.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return words
}

func maxConsecutiveSharedWords(query, doc string) int {
	qw := evalWordRuns(query)
	dw := evalWordRuns(doc)
	if len(qw) == 0 || len(dw) == 0 {
		return 0
	}
	maxRun := 0
	for i := range qw {
		for j := range dw {
			r := 0
			for i+r < len(qw) && j+r < len(dw) && qw[i+r] == dw[j+r] {
				r++
			}
			if r > maxRun {
				maxRun = r
			}
		}
	}
	return maxRun
}

func computeNDCGAtK(results []SearchPreviewResult, byID map[int64]evalCorpusDoc, rel map[string]int, k int) float64 {
	if len(rel) == 0 {
		return 0
	}
	limit := min(k, len(results))
	dcg := 0.0
	seen := make(map[string]bool, limit)
	for i := range limit {
		doc := byID[results[i].ID]
		if seen[doc.DocID] {
			continue
		}
		if grade := rel[doc.DocID]; grade > 0 {
			seen[doc.DocID] = true
			dcg += (math.Pow(2, float64(grade)) - 1) / math.Log2(float64(i+2))
		}
	}
	grades := make([]int, 0, len(rel))
	for _, g := range rel {
		if g > 0 {
			grades = append(grades, g)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(grades)))
	idealLimit := min(k, len(grades))
	idcg := 0.0
	for i := range idealLimit {
		idcg += (math.Pow(2, float64(grades[i])) - 1) / math.Log2(float64(i+2))
	}
	return safeDiv(dcg, idcg)
}

func computeRecallAtK(results []SearchPreviewResult, byID map[int64]evalCorpusDoc, rel map[string]int, k int) float64 {
	totalRel := 0
	for _, g := range rel {
		if g > 0 {
			totalRel++
		}
	}
	if totalRel == 0 {
		return 0
	}
	limit := min(k, len(results))
	hits := 0
	seen := make(map[string]bool, limit)
	for i := range limit {
		docID := byID[results[i].ID].DocID
		if !seen[docID] && rel[docID] > 0 {
			seen[docID] = true
			hits++
		}
	}
	return float64(hits) / float64(totalRel)
}

func runEvalSuite(t *testing.T, s *Store, byID map[int64]evalCorpusDoc, qs evalQuerySet) evalScorecard {
	t.Helper()

	type catAccum struct {
		queries       int
		recall1       float64
		recall5       float64
		recall10      float64
		mrr10         float64
		ndcg10        float64
		uniqueRatio5  float64
		uniqueRatioN  int
		fpHits        int
		tokFactSum    float64
		tokFactN      int
		replyChars    []int
		signalHitSum  int
		signalNeedles int
	}

	accums := make(map[string]*catAccum)
	ctx := context.Background()

	for _, q := range qs.SearchQueries {
		acc := accums[q.Category]
		if acc == nil {
			acc = &catAccum{}
			accums[q.Category] = acc
		}
		limit := q.Limit
		if limit <= 0 {
			limit = 10
		}
		results, err := s.SearchPreviewsContext(ctx, q.Query, SearchOptions{
			Project:   evalProjectName,
			Scope:     evalScope,
			Limit:     limit,
			MatchMode: q.MatchMode,
		})
		if err != nil {
			t.Fatalf("search query %s (%q): %v", q.ID, q.Query, err)
		}

		replyChars := 0
		for _, r := range results {
			replyChars += len(r.Title) + len(r.Preview)
		}
		acc.replyChars = append(acc.replyChars, replyChars)

		acc.queries++
		if q.Category == "negative_unanswerable" {
			if len(results) > 0 {
				acc.fpHits++
			}
			continue
		}

		acc.recall1 += computeRecallAtK(results, byID, q.Relevance, 1)
		acc.recall5 += computeRecallAtK(results, byID, q.Relevance, 5)
		acc.recall10 += computeRecallAtK(results, byID, q.Relevance, 10)
		acc.ndcg10 += computeNDCGAtK(results, byID, q.Relevance, 10)

		rankLimit := min(10, len(results))
		for i := range rankLimit {
			if q.Relevance[byID[results[i].ID].DocID] > 0 {
				acc.mrr10 += 1.0 / float64(i+1)
				break
			}
		}

		top5 := min(5, len(results))
		if top5 > 0 {
			clusters := make(map[string]bool, top5)
			relClusters := make(map[string]bool, top5)
			previewBytes := 0
			for i := range top5 {
				doc := byID[results[i].ID]
				ck := docClusterKey(doc)
				clusters[ck] = true
				if q.Relevance[doc.DocID] > 0 {
					relClusters[ck] = true
				}
				previewBytes += len(results[i].Preview)
				if len(doc.SignalNeedles) > 0 {
					lowerPrev := strings.ToLower(results[i].Preview)
					for _, needle := range doc.SignalNeedles {
						acc.signalNeedles++
						if strings.Contains(lowerPrev, strings.ToLower(needle)) {
							acc.signalHitSum++
						}
					}
				}
			}
			acc.uniqueRatio5 += float64(len(clusters)) / float64(top5)
			acc.uniqueRatioN++
			if len(relClusters) > 0 {
				acc.tokFactSum += (float64(previewBytes) / 4.0) / float64(len(relClusters))
				acc.tokFactN++
			}
		}
	}

	catNames := make([]string, 0, len(accums))
	for name := range accums {
		catNames = append(catNames, name)
	}
	sort.Strings(catNames)

	categories := make(map[string]evalCategoryMetrics, len(catNames))
	var macro evalCategoryMetrics
	macroCats := 0
	for _, name := range catNames {
		a := accums[name]
		var m evalCategoryMetrics
		m.Queries = a.queries
		m.MedianReplyChars = medianFloat64(a.replyChars)
		if name == "negative_unanswerable" {
			m.FalsePositiveRate = round4(safeDiv(float64(a.fpHits), float64(a.queries)))
		} else {
			qf := float64(a.queries)
			m.RecallAt1 = round4(safeDiv(a.recall1, qf))
			m.RecallAt5 = round4(safeDiv(a.recall5, qf))
			m.RecallAt10 = round4(safeDiv(a.recall10, qf))
			m.MRRAt10 = round4(safeDiv(a.mrr10, qf))
			m.NDCGAt10 = round4(safeDiv(a.ndcg10, qf))
			m.UniqueTopicRatioAt5 = round4(safeDiv(a.uniqueRatio5, float64(a.uniqueRatioN)))
			m.TokensPerUniqueRelevantFact = round4(safeDiv(a.tokFactSum, float64(a.tokFactN)))
			m.PreviewSignalHitRate = round4(safeDiv(float64(a.signalHitSum), float64(a.signalNeedles)))

			macro.Queries += a.queries
			macro.RecallAt1 += m.RecallAt1
			macro.RecallAt5 += m.RecallAt5
			macro.RecallAt10 += m.RecallAt10
			macro.MRRAt10 += m.MRRAt10
			macro.NDCGAt10 += m.NDCGAt10
			macro.UniqueTopicRatioAt5 += m.UniqueTopicRatioAt5
			macro.TokensPerUniqueRelevantFact += m.TokensPerUniqueRelevantFact
			macro.MedianReplyChars += m.MedianReplyChars
			macro.PreviewSignalHitRate += m.PreviewSignalHitRate
			macroCats++
		}
		categories[name] = m
	}
	if macroCats > 0 {
		mf := float64(macroCats)
		macro.RecallAt1 = round4(macro.RecallAt1 / mf)
		macro.RecallAt5 = round4(macro.RecallAt5 / mf)
		macro.RecallAt10 = round4(macro.RecallAt10 / mf)
		macro.MRRAt10 = round4(macro.MRRAt10 / mf)
		macro.NDCGAt10 = round4(macro.NDCGAt10 / mf)
		macro.UniqueTopicRatioAt5 = round4(macro.UniqueTopicRatioAt5 / mf)
		macro.TokensPerUniqueRelevantFact = round4(macro.TokensPerUniqueRelevantFact / mf)
		macro.MedianReplyChars = round4(macro.MedianReplyChars / mf)
		macro.PreviewSignalHitRate = round4(macro.PreviewSignalHitRate / mf)
	}

	staleHits := 0
	totalTempHits := 0
	for _, tq := range qs.TemporalQueries {
		staleSet := make(map[string]bool, len(tq.StaleDocIDs))
		for _, id := range tq.StaleDocIDs {
			staleSet[id] = true
		}
		results, err := s.SearchPreviewsContext(ctx, tq.Query, SearchOptions{
			Project: evalProjectName,
			Scope:   evalScope,
			Limit:   5,
		})
		if err != nil {
			t.Fatalf("temporal query %s (%q): %v", tq.ID, tq.Query, err)
		}
		for _, r := range results {
			totalTempHits++
			if staleSet[byID[r.ID].DocID] {
				staleHits++
			}
		}
	}

	candMetrics := evaluateCandidatePairs(qs.CandidatePairs)
	ctxMetrics := evaluateContextMetrics(t, s, byID)

	return evalScorecard{
		SchemaVersion:      1,
		CorpusDocs:         len(byID),
		Categories:         categories,
		MacroAnswerable:    macro,
		StaleLeakageRate:   round4(safeDiv(float64(staleHits), float64(totalTempHits))),
		CandidateRelevance: candMetrics,
		Context:            ctxMetrics,
	}
}

func evaluateCandidatePairs(pairs []evalCandidatePair) map[string]evalCandidateMetrics {
	type counts struct {
		pairs, tp, fp, fn int
	}
	buckets := map[string]*counts{
		"all": {},
		"en":  {},
		"es":  {},
	}
	for _, p := range pairs {
		encoded := strings.Join(saveCandidateTerms(p.SourceTitle), "\x1f")
		got := saveCandidateRelevant(encoded, "", p.TargetTitle, nil)
		for _, key := range []string{"all", p.Lang} {
			b := buckets[key]
			if b == nil {
				b = &counts{}
				buckets[key] = b
			}
			b.pairs++
			switch {
			case got && p.Expected:
				b.tp++
			case got && !p.Expected:
				b.fp++
			case !got && p.Expected:
				b.fn++
			}
		}
	}
	out := make(map[string]evalCandidateMetrics, len(buckets))
	for k, b := range buckets {
		prec := safeDiv(float64(b.tp), float64(b.tp+b.fp))
		rec := safeDiv(float64(b.tp), float64(b.tp+b.fn))
		f1 := safeDiv(2*prec*rec, prec+rec)
		out[k] = evalCandidateMetrics{
			Pairs:     b.pairs,
			Precision: round4(prec),
			Recall:    round4(rec),
			F1:        round4(f1),
		}
	}
	return out
}

func evaluateContextMetrics(t *testing.T, s *Store, byID map[int64]evalCorpusDoc) evalContextMetrics {
	t.Helper()
	rendered, err := s.FormatContextWithOptions(evalProjectName, evalScope, ContextOptions{
		Sessions: -1,
		Prompts:  -1,
		MaxBytes: 16384,
	})
	if err != nil {
		t.Fatalf("FormatContextWithOptions: %v", err)
	}

	byTitle := make(map[string]evalCorpusDoc, len(byID))
	for _, doc := range byID {
		byTitle[doc.Title] = doc
	}

	clusters := make(map[string]bool)
	bullets := 0
	directIDs := 0
	signalHits := 0
	signalTotal := 0

	for _, line := range strings.Split(rendered, "\n") {
		m := evalBulletRegex.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		bullets++
		title, idStr, preview := m[1], m[2], m[3]
		if idStr != "" {
			directIDs++
		}
		if doc, ok := byTitle[title]; ok {
			clusters[docClusterKey(doc)] = true
			if len(doc.SignalNeedles) > 0 {
				lowerPrev := strings.ToLower(preview)
				for _, needle := range doc.SignalNeedles {
					signalTotal++
					if strings.Contains(lowerPrev, strings.ToLower(needle)) {
						signalHits++
					}
				}
			}
		}
	}

	return evalContextMetrics{
		Bytes:                len(rendered),
		EstTokens:            round4(float64(len(rendered)) / 4.0),
		BulletCount:          bullets,
		UniqueClusters:       len(clusters),
		DirectIDRate:         round4(safeDiv(float64(directIDs), float64(bullets))),
		PreviewSignalHitRate: round4(safeDiv(float64(signalHits), float64(signalTotal))),
	}
}

func evalRegressions(baseline, current evalScorecard) []string {
	var regressions []string
	checkMin := func(label string, base, got float64) {
		if got+1e-9 < base-evalTolerance {
			regressions = append(regressions, fmt.Sprintf("regression in %s: got %.4f, baseline %.4f (tol %.2f)", label, got, base, evalTolerance))
		}
	}
	checkMax := func(label string, base, got float64) {
		if got-1e-9 > base+evalTolerance {
			regressions = append(regressions, fmt.Sprintf("regression in %s: got %.4f, baseline %.4f (tol %.2f)", label, got, base, evalTolerance))
		}
	}
	checkMaxBudget := func(label string, base, got float64) {
		if base <= 0 {
			if got > 0 {
				regressions = append(regressions, fmt.Sprintf("token budget regression in %s: got %.4f, baseline %.4f", label, got, base))
			}
			return
		}
		if got > base*(1.0+evalTokenBudgetTolerance)+1e-9 {
			regressions = append(regressions, fmt.Sprintf("token budget regression in %s: got %.4f, baseline %.4f (tol +%.0f%%)", label, got, base, evalTokenBudgetTolerance*100))
		}
	}

	catNames := make([]string, 0, len(baseline.Categories))
	for name := range baseline.Categories {
		catNames = append(catNames, name)
	}
	sort.Strings(catNames)

	for _, name := range catNames {
		b := baseline.Categories[name]
		c, ok := current.Categories[name]
		if !ok {
			regressions = append(regressions, fmt.Sprintf("missing category %q in current scorecard", name))
			continue
		}
		if name == "negative_unanswerable" {
			checkMax(name+".false_positive_rate", b.FalsePositiveRate, c.FalsePositiveRate)
			checkMaxBudget(name+".median_reply_chars", b.MedianReplyChars, c.MedianReplyChars)
			continue
		}
		checkMin(name+".recall_at_1", b.RecallAt1, c.RecallAt1)
		checkMin(name+".recall_at_5", b.RecallAt5, c.RecallAt5)
		checkMin(name+".recall_at_10", b.RecallAt10, c.RecallAt10)
		checkMin(name+".mrr_at_10", b.MRRAt10, c.MRRAt10)
		checkMin(name+".ndcg_at_10", b.NDCGAt10, c.NDCGAt10)
		checkMin(name+".unique_topic_ratio_at_5", b.UniqueTopicRatioAt5, c.UniqueTopicRatioAt5)
		checkMin(name+".preview_signal_hit_rate", b.PreviewSignalHitRate, c.PreviewSignalHitRate)
		checkMaxBudget(name+".tokens_per_unique_relevant_fact", b.TokensPerUniqueRelevantFact, c.TokensPerUniqueRelevantFact)
		checkMaxBudget(name+".median_reply_chars", b.MedianReplyChars, c.MedianReplyChars)
	}

	checkMaxBudget("macro_answerable.tokens_per_unique_relevant_fact", baseline.MacroAnswerable.TokensPerUniqueRelevantFact, current.MacroAnswerable.TokensPerUniqueRelevantFact)
	checkMaxBudget("macro_answerable.median_reply_chars", baseline.MacroAnswerable.MedianReplyChars, current.MacroAnswerable.MedianReplyChars)
	checkMax("stale_leakage_rate", baseline.StaleLeakageRate, current.StaleLeakageRate)

	for _, lang := range []string{"all", "en", "es"} {
		b, ok := baseline.CandidateRelevance[lang]
		if !ok {
			continue
		}
		c := current.CandidateRelevance[lang]
		checkMin("candidate_relevance."+lang+".f1", b.F1, c.F1)
	}

	checkMin("context.direct_id_rate", baseline.Context.DirectIDRate, current.Context.DirectIDRate)
	checkMin("context.preview_signal_hit_rate", baseline.Context.PreviewSignalHitRate, current.Context.PreviewSignalHitRate)
	checkMaxBudget("context.est_tokens", baseline.Context.EstTokens, current.Context.EstTokens)
	checkMaxBudget("context.bytes", float64(baseline.Context.Bytes), float64(current.Context.Bytes))
	return regressions
}

func assertNoEvalRegression(t *testing.T, baseline, current evalScorecard) {
	t.Helper()
	for _, msg := range evalRegressions(baseline, current) {
		t.Error(msg)
	}
}

func logEvalScorecard(t *testing.T, sc evalScorecard) {
	t.Helper()
	catNames := make([]string, 0, len(sc.Categories))
	for name := range sc.Categories {
		catNames = append(catNames, name)
	}
	sort.Strings(catNames)

	t.Logf("Eval Scorecard (%d corpus docs):", sc.CorpusDocs)
	t.Logf("  %-22s %3s %6s %6s %6s %6s %6s %6s %7s %8s %6s", "category", "n", "R@1", "R@5", "R@10", "MRR10", "nDCG10", "Uniq@5", "Tok/RF", "MedChr", "SigHit")
	for _, name := range catNames {
		m := sc.Categories[name]
		if name == "negative_unanswerable" {
			t.Logf("  %-22s %3d FPR=%.4f MedChr=%.2f", name, m.Queries, m.FalsePositiveRate, m.MedianReplyChars)
			continue
		}
		t.Logf("  %-22s %3d %6.4f %6.4f %6.4f %6.4f %6.4f %6.4f %7.2f %8.2f %6.4f",
			name, m.Queries, m.RecallAt1, m.RecallAt5, m.RecallAt10, m.MRRAt10, m.NDCGAt10,
			m.UniqueTopicRatioAt5, m.TokensPerUniqueRelevantFact, m.MedianReplyChars, m.PreviewSignalHitRate)
	}
	ma := sc.MacroAnswerable
	t.Logf("  %-22s %3d %6.4f %6.4f %6.4f %6.4f %6.4f %6.4f %7.2f %8.2f %6.4f",
		"MACRO_ANSWERABLE", ma.Queries, ma.RecallAt1, ma.RecallAt5, ma.RecallAt10, ma.MRRAt10, ma.NDCGAt10,
		ma.UniqueTopicRatioAt5, ma.TokensPerUniqueRelevantFact, ma.MedianReplyChars, ma.PreviewSignalHitRate)
	t.Logf("  stale_leakage_rate=%.4f", sc.StaleLeakageRate)
	for _, k := range []string{"all", "en", "es"} {
		cm := sc.CandidateRelevance[k]
		t.Logf("  candidate_%s: n=%d P=%.4f R=%.4f F1=%.4f", k, cm.Pairs, cm.Precision, cm.Recall, cm.F1)
	}
	cx := sc.Context
	t.Logf("  context: bytes=%d est_tokens=%.2f bullets=%d unique_clusters=%d direct_id_rate=%.4f signal_hit_rate=%.4f",
		cx.Bytes, cx.EstTokens, cx.BulletCount, cx.UniqueClusters, cx.DirectIDRate, cx.PreviewSignalHitRate)
}

func TestSearchEvalFixtureIntegrity(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	docIDs := make(map[string]bool, len(docs))
	topicKeys := make(map[string]bool, len(docs))
	titles := make(map[string]bool, len(docs))

	for _, doc := range docs {
		if doc.DocID == "" {
			t.Fatal("corpus doc has empty doc_id")
		}
		if docIDs[doc.DocID] {
			t.Fatalf("duplicate doc_id %q", doc.DocID)
		}
		docIDs[doc.DocID] = true

		if doc.TopicKey != "" {
			if topicKeys[doc.TopicKey] {
				t.Fatalf("duplicate topic_key %q (AddObservation would upsert)", doc.TopicKey)
			}
			topicKeys[doc.TopicKey] = true
		}
		if doc.Title == "" {
			t.Fatalf("corpus doc %q has empty title", doc.DocID)
		}
		if titles[doc.Title] {
			t.Fatalf("duplicate title %q (breaks context bullet lookup)", doc.Title)
		}
		titles[doc.Title] = true
	}

	for _, doc := range docs {
		if doc.SupersededBy != "" && !docIDs[doc.SupersededBy] {
			t.Fatalf("doc %q references missing superseded_by %q", doc.DocID, doc.SupersededBy)
		}
	}

	catCounts := make(map[string]int)
	for _, q := range qs.SearchQueries {
		catCounts[q.Category]++
		for docID := range q.Relevance {
			if !docIDs[docID] {
				t.Fatalf("query %q references missing doc_id %q", q.ID, docID)
			}
		}
	}
	for cat, minCount := range map[string]int{
		"exact_symbol":          15,
		"prose_title":           12,
		"synonym_paraphrase":    12,
		"cross_lingual_en_es":   10,
		"redundant_cluster":     10,
		"negative_unanswerable": 10,
	} {
		if catCounts[cat] < minCount {
			t.Errorf("category %q has %d queries, want >= %d", cat, catCounts[cat], minCount)
		}
	}

	langCounts := make(map[string]int)
	for _, p := range qs.CandidatePairs {
		langCounts[p.Lang]++
	}
	if langCounts["en"] < 10 || langCounts["es"] < 10 {
		t.Errorf("candidate_pairs counts = %v, want >= 10 en and >= 10 es", langCounts)
	}
	if len(qs.TemporalQueries) < 6 {
		t.Errorf("temporal_queries count = %d, want >= 6", len(qs.TemporalQueries))
	}
	for _, tq := range qs.TemporalQueries {
		for _, id := range append(append([]string{}, tq.ActiveDocIDs...), tq.StaleDocIDs...) {
			if !docIDs[id] {
				t.Fatalf("temporal query %q references missing doc_id %q", tq.ID, id)
			}
		}
	}
}

func TestSearchEvalBaseline(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	s, byID := loadEvalStore(t, docs)
	sc := runEvalSuite(t, s, byID, qs)
	logEvalScorecard(t, sc)

	baselinePath := filepath.Join("..", "..", evalBaselineFileName)
	if *updateEval {
		data, err := json.MarshalIndent(sc, "", "  ")
		if err != nil {
			t.Fatalf("marshal baseline: %v", err)
		}
		data = append(data, '\n')
		if err := os.WriteFile(baselinePath, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", baselinePath, err)
		}
		t.Logf("wrote %s (%d bytes)", baselinePath, len(data))
		return
	}

	var baseline evalScorecard
	readEvalJSON(t, baselinePath, &baseline)
	assertNoEvalRegression(t, baseline, sc)
}

func TestSearchEvalDeterminism(t *testing.T) {
	docs, qs := loadEvalFixtures(t)
	s1, byID1 := loadEvalStore(t, docs)
	sc1 := runEvalSuite(t, s1, byID1, qs)

	s2, byID2 := loadEvalStore(t, docs)
	sc2 := runEvalSuite(t, s2, byID2, qs)

	b1, err := json.MarshalIndent(sc1, "", "  ")
	if err != nil {
		t.Fatalf("marshal run 1: %v", err)
	}
	b2, err := json.MarshalIndent(sc2, "", "  ")
	if err != nil {
		t.Fatalf("marshal run 2: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("non-deterministic scorecard:\nrun1:\n%s\nrun2:\n%s", b1, b2)
	}
}
