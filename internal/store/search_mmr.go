package store

import (
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	mmrDefaultLambda          = 0.75
	mmrSameTopicKeySimilarity = 0.90
	mmrPoolFactor             = 3
	mmrMaxPoolSize            = 60
	mmrPreviewRuneLimit       = 300
	mmrTieEpsilon             = 1e-12
)

type mmrItem struct {
	topicKey string
	tokens   []string
	rel      float64
}

func mmrPoolLimit(limit int) int {
	if limit <= 1 {
		return limit
	}
	pool := limit * mmrPoolFactor
	if pool > mmrMaxPoolSize {
		pool = mmrMaxPoolSize
	}
	if pool < limit {
		return limit
	}
	return pool
}

func mmrPreviewPrefix(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func isMMRStopword(tok string) bool {
	switch tok {
	case "the", "and", "for", "with", "from", "that", "this", "into",
		"los", "las", "del", "con", "por", "para", "una", "que", "como",
		"de", "en", "el", "la", "un", "al",
		"to", "of", "in", "on", "is", "are", "be", "as", "at", "by", "or":
		return true
	}
	return false
}

func mmrTokens(title, preview string) []string {
	var tokens []string
	appendFrom := func(s string) {
		if s == "" {
			return
		}
		start := -1
		for i, r := range s {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				if start < 0 {
					start = i
				}
				continue
			}
			if start >= 0 {
				raw := s[start:i]
				if utf8.RuneCountInString(raw) >= 2 {
					tok := strings.ToLower(raw)
					if !isMMRStopword(tok) {
						tokens = append(tokens, tok)
					}
				}
				start = -1
			}
		}
		if start >= 0 {
			raw := s[start:]
			if utf8.RuneCountInString(raw) >= 2 {
				tok := strings.ToLower(raw)
				if !isMMRStopword(tok) {
					tokens = append(tokens, tok)
				}
			}
		}
	}

	appendFrom(title)
	appendFrom(preview)
	if len(tokens) == 0 {
		return nil
	}
	slices.Sort(tokens)
	return slices.Compact(tokens)
}

func mmrJaccard(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	i, j, inter := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			inter++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func mmrSimilarity(a, b mmrItem) float64 {
	if a.topicKey != "" && a.topicKey == b.topicKey {
		return mmrSameTopicKeySimilarity
	}
	return mmrJaccard(a.tokens, b.tokens)
}

func mmrNormalizedSearchRel(ranks []float64) []float64 {
	n := len(ranks)
	rel := make([]float64, n)
	if n == 0 {
		return rel
	}
	for i, r := range ranks {
		if r < 0 && !math.IsNaN(r) && !math.IsInf(r, 0) {
			rel[i] = -r
		}
		if i > 0 && rel[i] > rel[i-1] {
			rel[i] = rel[i-1]
		}
	}
	if rel[0] == 0 {
		for i := range n {
			rel[i] = 1.0 / (1.0 + 0.05*float64(i))
		}
		return rel
	}
	top := rel[0]
	for i := range n {
		rel[i] /= top
	}
	return rel
}

func mmrContextRel(i, n int) float64 {
	if n <= 0 {
		return 1.0
	}
	return 1.0 - 0.35*(float64(i)/float64(n))
}

func mmrSelect[T any](items []T, limit int, lambda float64, meta []mmrItem) []T {
	n := len(items)
	if limit <= 0 || n == 0 {
		return items[:0]
	}
	if n <= 1 || limit <= 1 {
		return items[:min(n, limit)]
	}
	outLen := min(n, limit)
	out := make([]T, 0, outLen)
	selected := make([]bool, n)
	maxSim := make([]float64, n)

	// Always keep the top-ranked item first to protect Recall@1 / Top-1.
	selected[0] = true
	out = append(out, items[0])
	lastPicked := 0

	for len(out) < outLen {
		bestIdx := -1
		bestScore := 0.0
		for i := 1; i < n; i++ {
			if selected[i] {
				continue
			}
			if sim := mmrSimilarity(meta[i], meta[lastPicked]); sim > maxSim[i] {
				maxSim[i] = sim
			}
			score := lambda*meta[i].rel - (1.0-lambda)*maxSim[i]
			if bestIdx < 0 || score > bestScore+mmrTieEpsilon {
				bestIdx = i
				bestScore = score
			}
		}
		selected[bestIdx] = true
		out = append(out, items[bestIdx])
		lastPicked = bestIdx
	}
	return out
}

func mmrRerankSearchResults(results []SearchResult, limit int) []SearchResult {
	if limit <= 0 {
		return results[:0]
	}
	if len(results) <= 1 || limit <= 1 {
		return results[:min(len(results), limit)]
	}
	ranks := make([]float64, len(results))
	for i := range results {
		ranks[i] = results[i].Rank
	}
	rels := mmrNormalizedSearchRel(ranks)
	meta := make([]mmrItem, len(results))
	for i := range results {
		topicKey := ""
		if results[i].TopicKey != nil {
			topicKey = *results[i].TopicKey
		}
		meta[i] = mmrItem{
			topicKey: topicKey,
			tokens:   mmrTokens(results[i].Title, mmrPreviewPrefix(results[i].Content, mmrPreviewRuneLimit)),
			rel:      rels[i],
		}
	}
	return mmrSelect(results, limit, mmrDefaultLambda, meta)
}

func mmrRerankSearchPreviewResults(results []SearchPreviewResult, limit int) []SearchPreviewResult {
	if limit <= 0 {
		return results[:0]
	}
	if len(results) <= 1 || limit <= 1 {
		return results[:min(len(results), limit)]
	}
	ranks := make([]float64, len(results))
	for i := range results {
		ranks[i] = results[i].Rank
	}
	rels := mmrNormalizedSearchRel(ranks)
	meta := make([]mmrItem, len(results))
	for i := range results {
		topicKey := ""
		if results[i].TopicKey != nil {
			topicKey = *results[i].TopicKey
		}
		meta[i] = mmrItem{
			topicKey: topicKey,
			tokens:   mmrTokens(results[i].Title, results[i].Preview),
			rel:      rels[i],
		}
	}
	return mmrSelect(results, limit, mmrDefaultLambda, meta)
}

func mmrSelectObservations(obs []Observation, limit int) []Observation {
	if limit <= 0 {
		return obs[:0]
	}
	if len(obs) <= 1 || limit <= 1 {
		return obs[:min(len(obs), limit)]
	}
	n := len(obs)
	meta := make([]mmrItem, n)
	for i := range obs {
		topicKey := ""
		if obs[i].TopicKey != nil {
			topicKey = *obs[i].TopicKey
		}
		// Use title + topic_key only so Compact: true and Compact: false keep identical ordering.
		meta[i] = mmrItem{
			topicKey: topicKey,
			tokens:   mmrTokens(obs[i].Title, ""),
			rel:      mmrContextRel(i, n),
		}
	}
	return mmrSelect(obs, limit, mmrDefaultLambda, meta)
}
