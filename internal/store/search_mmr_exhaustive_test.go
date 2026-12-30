package store

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestP2_MMRHelpers_BoundariesAndAdversarialInputs(t *testing.T) {
	t.Run("mmrPoolLimit boundaries", func(t *testing.T) {
		cases := []struct {
			limit int
			want  int
		}{
			{-5, -5},
			{0, 0},
			{1, 1},
			{2, 6},
			{10, 30},
			{20, 60},
			{21, 60},
			{60, 60},
			{100, 100},
		}
		for _, tc := range cases {
			if got := mmrPoolLimit(tc.limit); got != tc.want {
				t.Errorf("mmrPoolLimit(%d) = %d, want %d", tc.limit, got, tc.want)
			}
		}
	})

	t.Run("mmrPreviewPrefix ASCII and multibyte UTF-8", func(t *testing.T) {
		if got := mmrPreviewPrefix("", 300); got != "" {
			t.Errorf("empty string = %q, want empty", got)
		}
		for _, maxR := range []int{0, -3} {
			if got := mmrPreviewPrefix("abcdef", maxR); got != "" {
				t.Errorf("maxRunes=%d got %q, want empty", maxR, got)
			}
		}
		if got := mmrPreviewPrefix("short text", 300); got != "short text" {
			t.Errorf("short ASCII got %q", got)
		}
		exact := strings.Repeat("a", 300)
		if got := mmrPreviewPrefix(exact, 300); got != exact {
			t.Errorf("exact 300 ASCII len=%d", len(got))
		}
		longASCII := strings.Repeat("x", 350)
		if got := mmrPreviewPrefix(longASCII, 300); utf8.RuneCountInString(got) != 300 {
			t.Errorf("long ASCII runes=%d, want 300", utf8.RuneCountInString(got))
		}
		for _, tc := range []struct {
			name string
			in   string
		}{
			{"latin_accent", strings.Repeat("é", 310)},
			{"cjk", strings.Repeat("日", 305)},
			{"emoji", strings.Repeat("🚀", 305)},
		} {
			got := mmrPreviewPrefix(tc.in, 300)
			if !utf8.ValidString(got) {
				t.Errorf("%s produced invalid UTF-8", tc.name)
			}
			if rc := utf8.RuneCountInString(got); rc != 300 {
				t.Errorf("%s rune count = %d, want 300", tc.name, rc)
			}
		}
	})

	t.Run("mmrTokens stopwords unicode sorting and dedup", func(t *testing.T) {
		if got := mmrTokens("", ""); got != nil {
			t.Errorf("empty tokens = %v, want nil", got)
		}
		if got := mmrTokens("the and for with de la el los las para por con en al del una que como", ""); got != nil {
			t.Errorf("stopwords-only = %v, want nil", got)
		}
		if got := mmrTokens("a b c 1 2 x", ""); got != nil {
			t.Errorf("single-char-only = %v, want nil", got)
		}
		if got := mmrTokens("🔥🚀 --- !!! ///", ""); got != nil {
			t.Errorf("punctuation/emoji-only = %v, want nil", got)
		}
		upper := mmrTokens("INVALIDACIÓN DE CACHÉ", "")
		lower := mmrTokens("invalidación de caché", "")
		if !slices.Equal(upper, lower) {
			t.Errorf("Spanish accent folding mismatch: upper=%v lower=%v", upper, lower)
		}
		got := mmrTokens("OAuth2 SQLite3 v2 oauth2 sqlite3", "SQLite3 retry")
		if len(got) == 0 {
			t.Fatal("expected non-empty alphanumeric tokens")
		}
		for i := 1; i < len(got); i++ {
			if got[i] <= got[i-1] {
				t.Errorf("tokens not strictly sorted/deduped: %v", got)
				break
			}
		}
		for _, want := range []string{"oauth2", "retry", "sqlite3", "v2"} {
			if !slices.Contains(got, want) {
				t.Errorf("missing expected token %q in %v", want, got)
			}
		}
	})

	t.Run("mmrJaccard invariants", func(t *testing.T) {
		if got := mmrJaccard(nil, nil); got != 0 {
			t.Errorf("empty/empty = %v, want 0", got)
		}
		a := []string{"alpha", "beta", "gamma"}
		b := []string{"beta", "delta"}
		if got := mmrJaccard(a, nil); got != 0 {
			t.Errorf("non-empty/empty = %v, want 0", got)
		}
		if got := mmrJaccard(a, a); got != 1.0 {
			t.Errorf("identical = %v, want 1.0", got)
		}
		if got := mmrJaccard([]string{"alpha"}, []string{"omega"}); got != 0 {
			t.Errorf("disjoint = %v, want 0", got)
		}
		ab := mmrJaccard(a, b)
		ba := mmrJaccard(b, a)
		if ab != ba || ab < 0 || ab > 1 {
			t.Errorf("symmetry/bounds violated: ab=%v ba=%v", ab, ba)
		}
	})

	t.Run("mmrSimilarity topicKey rules", func(t *testing.T) {
		sameKeyDisjoint := mmrSimilarity(
			mmrItem{topicKey: "sync/policy", tokens: []string{"alpha"}},
			mmrItem{topicKey: "sync/policy", tokens: []string{"omega"}},
		)
		if sameKeyDisjoint != mmrSameTopicKeySimilarity {
			t.Errorf("same non-empty topicKey = %v, want %v", sameKeyDisjoint, mmrSameTopicKeySimilarity)
		}
		emptyKeyDisjoint := mmrSimilarity(
			mmrItem{topicKey: "", tokens: []string{"alpha"}},
			mmrItem{topicKey: "", tokens: []string{"omega"}},
		)
		if emptyKeyDisjoint != 0 {
			t.Errorf("both empty topicKey disjoint = %v, want 0", emptyKeyDisjoint)
		}
		emptyKeyIdentical := mmrSimilarity(
			mmrItem{topicKey: "", tokens: []string{"alpha", "beta"}},
			mmrItem{topicKey: "", tokens: []string{"alpha", "beta"}},
		)
		if emptyKeyIdentical != 1.0 {
			t.Errorf("both empty topicKey identical = %v, want 1.0 (not 0.90)", emptyKeyIdentical)
		}
		diffKeyIdentical := mmrSimilarity(
			mmrItem{topicKey: "a/one", tokens: []string{"alpha", "beta"}},
			mmrItem{topicKey: "b/two", tokens: []string{"alpha", "beta"}},
		)
		if diffKeyIdentical != 1.0 {
			t.Errorf("distinct topicKey identical tokens = %v, want 1.0", diffKeyIdentical)
		}
	})

	t.Run("mmrNormalizedSearchRel normal and adversarial ranks", func(t *testing.T) {
		if got := mmrNormalizedSearchRel(nil); len(got) != 0 {
			t.Errorf("nil ranks = %v, want empty", got)
		}
		if got := mmrNormalizedSearchRel([]float64{-4.2}); len(got) != 1 || got[0] != 1.0 {
			t.Errorf("single negative = %v, want [1.0]", got)
		}
		nonMono := mmrNormalizedSearchRel([]float64{-1.5, -3.0, -2.5})
		if nonMono[0] != 1.0 || nonMono[1] > nonMono[0] || nonMono[2] > nonMono[1] {
			t.Errorf("non-monotonic ranks not clamped: %v", nonMono)
		}
		for i, v := range nonMono {
			if v < 0 || v > 1 {
				t.Errorf("nonMono[%d] = %v out of [0,1]", i, v)
			}
		}
		zeros := mmrNormalizedSearchRel([]float64{0, 0, 0, 0})
		if zeros[0] != 1.0 {
			t.Errorf("zeros[0] = %v, want 1.0", zeros[0])
		}
		for i := 1; i < len(zeros); i++ {
			if !(zeros[i] < zeros[i-1] && zeros[i] > 0 && zeros[i] <= 1) {
				t.Errorf("zeros not strictly decreasing in (0,1]: %v", zeros)
				break
			}
		}
		pos := mmrNormalizedSearchRel([]float64{2.0, 5.0})
		for i, v := range pos {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
				t.Errorf("positive rank produced invalid rel[%d]=%v: %v", i, v, pos)
			}
		}
		nonFiniteCases := []struct {
			name  string
			ranks []float64
		}{
			{"leading_nan", []float64{math.NaN(), -5.0, -3.0}},
			{"leading_neg_inf", []float64{math.Inf(-1), -5.0, -3.0}},
			{"leading_pos_inf", []float64{math.Inf(1), -5.0, -3.0}},
			{"middle_neg_inf", []float64{-5.0, math.Inf(-1), -3.0}},
		}
		for _, tc := range nonFiniteCases {
			got := mmrNormalizedSearchRel(tc.ranks)
			for i, v := range got {
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
					t.Errorf("%s rel[%d] = %v (full=%v), want finite value in [0,1]", tc.name, i, v, got)
				}
			}
		}
	})

	t.Run("mmrContextRel boundaries", func(t *testing.T) {
		if got := mmrContextRel(0, 0); got != 1.0 {
			t.Errorf("n=0 got %v, want 1.0", got)
		}
		if got := mmrContextRel(0, -3); got != 1.0 {
			t.Errorf("n=-3 got %v, want 1.0", got)
		}
		prev := mmrContextRel(0, 10)
		if prev != 1.0 {
			t.Errorf("i=0,n=10 got %v, want 1.0", prev)
		}
		for i := 1; i < 10; i++ {
			cur := mmrContextRel(i, 10)
			if !(cur < prev && cur > 0 && cur <= 1) {
				t.Errorf("mmrContextRel(%d,10)=%v prev=%v violates strict decrease in (0,1]", i, cur, prev)
			}
			prev = cur
		}
	})
}

func TestP2_MMRSelectAndWrappers_BoundariesLambdaAndImmutability(t *testing.T) {
	t.Run("empty single zero and negative limits", func(t *testing.T) {
		safeRun := func(label string, fn func() int, want int) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s panicked: %v", label, r)
				}
			}()
			got := fn()
			if got != want {
				t.Errorf("%s returned len=%d, want %d", label, got, want)
			}
		}

		limits := []int{-5, -1, 0, 1, 2, 10}
		sizes := []int{-1, 0, 1, 3} // -1 represents nil slice
		for _, sz := range sizes {
			var sr []SearchResult
			var spr []SearchPreviewResult
			var obs []Observation
			var meta []mmrItem
			actualLen := 0
			if sz >= 0 {
				actualLen = sz
				sr = make([]SearchResult, sz)
				spr = make([]SearchPreviewResult, sz)
				obs = make([]Observation, sz)
				meta = make([]mmrItem, sz)
				for i := range sz {
					id := int64(i + 1)
					title := fmt.Sprintf("item%d topic", i)
					sr[i] = SearchResult{Observation: Observation{ID: id, Title: title, Content: title}, Rank: -float64(sz - i)}
					spr[i] = SearchPreviewResult{ID: id, Title: title, Preview: title, Rank: -float64(sz - i)}
					obs[i] = Observation{ID: id, Title: title}
					meta[i] = mmrItem{tokens: mmrTokens(title, ""), rel: 1.0 - 0.1*float64(i)}
				}
			}
			for _, lim := range limits {
				want := 0
				if lim > 0 {
					want = min(actualLen, lim)
				}
				safeRun(fmt.Sprintf("mmrSelect(sz=%d,lim=%d)", sz, lim), func() int {
					return len(mmrSelect(slices.Clone(sr), lim, mmrDefaultLambda, meta))
				}, want)
				safeRun(fmt.Sprintf("mmrRerankSearchResults(sz=%d,lim=%d)", sz, lim), func() int {
					out := mmrRerankSearchResults(slices.Clone(sr), lim)
					seen := map[int64]bool{}
					for _, x := range out {
						if seen[x.ID] {
							t.Errorf("duplicate ID %d in mmrRerankSearchResults", x.ID)
						}
						seen[x.ID] = true
					}
					return len(out)
				}, want)
				safeRun(fmt.Sprintf("mmrRerankSearchPreviewResults(sz=%d,lim=%d)", sz, lim), func() int {
					out := mmrRerankSearchPreviewResults(slices.Clone(spr), lim)
					seen := map[int64]bool{}
					for _, x := range out {
						if seen[x.ID] {
							t.Errorf("duplicate ID %d in mmrRerankSearchPreviewResults", x.ID)
						}
						seen[x.ID] = true
					}
					return len(out)
				}, want)
				safeRun(fmt.Sprintf("mmrSelectObservations(sz=%d,lim=%d)", sz, lim), func() int {
					out := mmrSelectObservations(slices.Clone(obs), lim)
					seen := map[int64]bool{}
					for _, x := range out {
						if seen[x.ID] {
							t.Errorf("duplicate ID %d in mmrSelectObservations", x.ID)
						}
						seen[x.ID] = true
					}
					return len(out)
				}, want)
			}
		}
	})

	t.Run("input slice immutability", func(t *testing.T) {
		tkDup := "dup/a"
		tkDiv := "div/b"
		sr := []SearchResult{
			{Observation: Observation{ID: 1, TopicKey: &tkDup, Title: "Dup one", Content: "dup payload"}, Rank: -10},
			{Observation: Observation{ID: 2, TopicKey: &tkDup, Title: "Dup two", Content: "dup payload"}, Rank: -9.8},
			{Observation: Observation{ID: 3, TopicKey: &tkDiv, Title: "Distinct", Content: "other words"}, Rank: -9.0},
		}
		srCopy := slices.Clone(sr)
		_ = mmrRerankSearchResults(sr, 3)
		for i := range sr {
			if sr[i].ID != srCopy[i].ID {
				t.Fatalf("mmrRerankSearchResults mutated input slice at %d", i)
			}
		}

		spr := []SearchPreviewResult{
			{ID: 1, TopicKey: &tkDup, Title: "Dup one", Preview: "dup payload", Rank: -10},
			{ID: 2, TopicKey: &tkDup, Title: "Dup two", Preview: "dup payload", Rank: -9.8},
			{ID: 3, TopicKey: &tkDiv, Title: "Distinct", Preview: "other words", Rank: -9.0},
		}
		sprCopy := slices.Clone(spr)
		_ = mmrRerankSearchPreviewResults(spr, 3)
		for i := range spr {
			if spr[i].ID != sprCopy[i].ID {
				t.Fatalf("mmrRerankSearchPreviewResults mutated input slice at %d", i)
			}
		}

		obs := []Observation{
			{ID: 1, TopicKey: &tkDup, Title: "Dup one"},
			{ID: 2, TopicKey: &tkDup, Title: "Dup two"},
			{ID: 3, TopicKey: &tkDiv, Title: "Distinct"},
		}
		obsCopy := slices.Clone(obs)
		_ = mmrSelectObservations(obs, 3)
		for i := range obs {
			if obs[i].ID != obsCopy[i].ID {
				t.Fatalf("mmrSelectObservations mutated input slice at %d", i)
			}
		}
	})

	t.Run("lambda extremes and top1 lock", func(t *testing.T) {
		items := []int{0, 1, 2, 3, 4}
		meta := []mmrItem{
			{topicKey: "dup/cluster", tokens: []string{"sync", "retry"}, rel: 1.00},
			{topicKey: "dup/cluster", tokens: []string{"sync", "retry"}, rel: 0.95},
			{topicKey: "dup/cluster", tokens: []string{"sync", "retry"}, rel: 0.90},
			{topicKey: "dup/cluster", tokens: []string{"sync", "retry"}, rel: 0.85},
			{topicKey: "distinct/topic", tokens: []string{"oauth", "pkce"}, rel: 0.80},
		}
		pureRel := mmrSelect(items, 5, 1.0, meta)
		if !slices.Equal(pureRel, []int{0, 1, 2, 3, 4}) {
			t.Errorf("lambda=1.0 got %v, want [0 1 2 3 4]", pureRel)
		}
		pureDiv := mmrSelect(items, 5, 0.0, meta)
		if pureDiv[0] != 0 || pureDiv[1] != 4 {
			t.Errorf("lambda=0.0 got %v, want [0 4 ...]", pureDiv)
		}
		def := mmrSelect(items, 5, mmrDefaultLambda, meta)
		if def[0] != 0 || def[1] != 4 {
			t.Errorf("lambda=%.2f got %v, want [0 4 ...]", mmrDefaultLambda, def)
		}
	})

	t.Run("determinism under ties", func(t *testing.T) {
		pool := make([]SearchPreviewResult, 8)
		for i := range pool {
			pool[i] = SearchPreviewResult{
				ID:      int64(i + 1),
				Title:   fmt.Sprintf("Topic%d alpha", i+1),
				Preview: fmt.Sprintf("Unique payload%d", i+1),
				Rank:    -5.0,
			}
		}
		want := []int64{1, 2, 3, 4, 5, 6, 7, 8}
		for run := range 10 {
			out := mmrRerankSearchPreviewResults(slices.Clone(pool), 8)
			ids := make([]int64, len(out))
			for i, r := range out {
				ids[i] = r.ID
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("run %d got %v, want %v", run, ids, want)
			}
		}
	})
}

func TestP2_StoreSearchMMR_ParityBypassShortTermsAndUnicode(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p2-store", "engram", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	prefix := strings.Repeat("caché 日本語 🚀 ", 32) // >300 runes, >600 bytes
	for i := range 4 {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p2-store",
			Type:      "architecture",
			Title:     fmt.Sprintf("Go caché cluster retry v%d", i+1),
			Content:   prefix + fmt.Sprintf("unique_tail_marker_%d", i),
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add redundant %d: %v", i, err)
		}
	}
	distinct := []struct {
		key, title, content string
	}{
		{"auth/oauth", "Go caché OAuth verifier", "Token verifier uses caché under go worker."},
		{"db/sqlite", "Go caché SQLite WAL", "Busy timeout uses caché inside go store."},
		{"arch/wal-lock", "SQLite WAL lock architecture", "Direct topic lookup target for wal lock."},
	}
	for _, d := range distinct {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p2-store",
			Type:      "decision",
			Title:     d.title,
			Content:   d.content,
			Project:   "engram",
			Scope:     "project",
			TopicKey:  d.key,
		}); err != nil {
			t.Fatalf("add distinct %s: %v", d.key, err)
		}
	}

	ctx := context.Background()
	idOrderFull := func(res []SearchResult) []int64 {
		ids := make([]int64, len(res))
		for i, r := range res {
			ids[i] = r.ID
		}
		return ids
	}
	idOrderPrev := func(res []SearchPreviewResult) []int64 {
		ids := make([]int64, len(res))
		for i, r := range res {
			ids[i] = r.ID
		}
		return ids
	}

	t.Run("multibyte 300-rune parity all modes", func(t *testing.T) {
		for _, mode := range []string{"", "all", "any"} {
			for _, lim := range []int{1, 2, 5} {
				opts := SearchOptions{Project: "engram", Scope: "project", Limit: lim, MatchMode: mode}
				full, err := s.SearchContext(ctx, "caché", opts)
				if err != nil {
					t.Fatalf("SearchContext mode=%q lim=%d: %v", mode, lim, err)
				}
				prev, err := s.SearchPreviewsContext(ctx, "caché", opts)
				if err != nil {
					t.Fatalf("SearchPreviewsContext mode=%q lim=%d: %v", mode, lim, err)
				}
				if !slices.Equal(idOrderFull(full), idOrderPrev(prev)) {
					t.Errorf("mode=%q lim=%d parity mismatch: full=%v prev=%v", mode, lim, idOrderFull(full), idOrderPrev(prev))
				}
			}
		}
	})

	t.Run("top1 lock invariant all modes", func(t *testing.T) {
		for _, mode := range []string{"", "all", "any"} {
			f1, err := s.SearchContext(ctx, "caché", SearchOptions{Project: "engram", Scope: "project", Limit: 1, MatchMode: mode})
			if err != nil || len(f1) != 1 {
				t.Fatalf("SearchContext lim=1 mode=%q: len=%d err=%v", mode, len(f1), err)
			}
			f5, err := s.SearchContext(ctx, "caché", SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: mode})
			if err != nil || len(f5) == 0 {
				t.Fatalf("SearchContext lim=5 mode=%q: len=%d err=%v", mode, len(f5), err)
			}
			if f1[0].ID != f5[0].ID {
				t.Errorf("SearchContext Top-1 broken mode=%q: lim1=%d lim5=%d", mode, f1[0].ID, f5[0].ID)
			}
			p1, err := s.SearchPreviewsContext(ctx, "caché", SearchOptions{Project: "engram", Scope: "project", Limit: 1, MatchMode: mode})
			if err != nil || len(p1) != 1 {
				t.Fatalf("SearchPreviewsContext lim=1 mode=%q: len=%d err=%v", mode, len(p1), err)
			}
			p5, err := s.SearchPreviewsContext(ctx, "caché", SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: mode})
			if err != nil || len(p5) == 0 {
				t.Fatalf("SearchPreviewsContext lim=5 mode=%q: len=%d err=%v", mode, len(p5), err)
			}
			if p1[0].ID != p5[0].ID {
				t.Errorf("SearchPreviewsContext Top-1 broken mode=%q: lim1=%d lim5=%d", mode, p1[0].ID, p5[0].ID)
			}
		}
	})

	t.Run("short term LIKE fallback parity and diversification", func(t *testing.T) {
		for _, mode := range []string{"all", "any"} {
			opts := SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: mode}
			full, err := s.SearchContext(ctx, "go", opts)
			if err != nil {
				t.Fatalf("SearchContext go mode=%q: %v", mode, err)
			}
			prev, err := s.SearchPreviewsContext(ctx, "go", opts)
			if err != nil {
				t.Fatalf("SearchPreviewsContext go mode=%q: %v", mode, err)
			}
			if !slices.Equal(idOrderFull(full), idOrderPrev(prev)) {
				t.Errorf("short term mode=%q parity mismatch: full=%v prev=%v", mode, idOrderFull(full), idOrderPrev(prev))
			}
			distinctKeys := map[string]bool{}
			for _, r := range prev {
				if r.TopicKey != nil && *r.TopicKey != "" {
					distinctKeys[*r.TopicKey] = true
				}
			}
			if len(distinctKeys) < 2 {
				t.Errorf("short term mode=%q expected >=2 distinct topic keys in top-4, got %v", mode, distinctKeys)
			}
		}
	})

	t.Run("direct topic_key bypass vs nonmatching slash query", func(t *testing.T) {
		full, err := s.SearchContext(ctx, "arch/wal-lock", SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: "all"})
		if err != nil || len(full) == 0 || full[0].TopicKey == nil || *full[0].TopicKey != "arch/wal-lock" {
			t.Fatalf("direct topic_key SearchContext broken: res=%+v err=%v", full, err)
		}
		prev, err := s.SearchPreviewsContext(ctx, "arch/wal-lock", SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: "all"})
		if err != nil || len(prev) == 0 || prev[0].TopicKey == nil || *prev[0].TopicKey != "arch/wal-lock" {
			t.Fatalf("direct topic_key SearchPreviewsContext broken: res=%+v err=%v", prev, err)
		}
		if !slices.Equal(idOrderFull(full), idOrderPrev(prev)) {
			t.Errorf("direct topic_key parity mismatch: full=%v prev=%v", idOrderFull(full), idOrderPrev(prev))
		}
		if _, err := s.SearchPreviewsContext(ctx, "internal/missing/path", SearchOptions{Project: "engram", Scope: "project", Limit: 4}); err != nil {
			t.Fatalf("non-matching slash query failed: %v", err)
		}
	})
}

func TestP2_FormatContextMMR_BypassCompactBudgetAndPinned(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.MaxContextResults = 4
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("p2-ctx", "engram", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	pinID, err := s.AddObservation(AddObservationParams{
		SessionID: "p2-ctx",
		Type:      "architecture",
		Title:     "Pinned invariant",
		Content:   "Always keep pinned note ahead of bursts.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add pinned: %v", err)
	}
	if err := s.PinObservation(pinID); err != nil {
		t.Fatalf("PinObservation: %v", err)
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	addTimed := func(minutes int, title, content, topicKey string) {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p2-ctx",
			Type:      "discovery",
			Title:     title,
			Content:   content,
			Project:   "engram",
			Scope:     "project",
			TopicKey:  topicKey,
		})
		if err != nil {
			t.Fatalf("add %q: %v", title, err)
		}
		ts := baseTime.Add(time.Duration(minutes) * time.Minute).Format("2006-01-02 15:04:05")
		if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, ts, ts, ts, id); err != nil {
			t.Fatalf("set time %q: %v", title, err)
		}
	}

	addTimed(1, "Billing webhook idempotency", "Unique event ID table prevents double charges.", "billing/webhook")
	addTimed(2, "Windows temp cleanup retry", "Exponential backoff handles antivirus file locks.", "windows/cleanup")
	for i := range 5 {
		addTimed(10+i, fmt.Sprintf("Autosync retry iteration %d", i+1), "Redundant burst entry about autosync retry timing.", "")
	}

	extractTitles := func(rendered string) []string {
		var titles []string
		for _, line := range strings.Split(rendered, "\n") {
			if !strings.HasPrefix(line, "- [") {
				continue
			}
			_, rest, ok := strings.Cut(line, "**")
			if !ok {
				continue
			}
			title, _, ok := strings.Cut(rest, "**")
			if ok {
				titles = append(titles, title)
			}
		}
		return titles
	}

	t.Run("default observations=0 diversifies and compact parity", func(t *testing.T) {
		normal, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 16384})
		if err != nil {
			t.Fatalf("normal: %v", err)
		}
		compact, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, Compact: true, MaxBytes: 16384})
		if err != nil {
			t.Fatalf("compact: %v", err)
		}
		for _, want := range []string{"Pinned invariant", "Autosync retry iteration 5", "Billing webhook idempotency", "Windows temp cleanup retry"} {
			if !strings.Contains(normal, want) {
				t.Errorf("normal missing %q:\n%s", want, normal)
			}
			if !strings.Contains(compact, want) {
				t.Errorf("compact missing %q:\n%s", want, compact)
			}
		}
		if !slices.Equal(extractTitles(normal), extractTitles(compact)) {
			t.Errorf("normal vs compact title order mismatch:\nnormal=%v\ncompact=%v", extractTitles(normal), extractTitles(compact))
		}
	})

	t.Run("explicit observations>0 bypasses MMR", func(t *testing.T) {
		explicit, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, Observations: 4, MaxBytes: 16384})
		if err != nil {
			t.Fatalf("explicit: %v", err)
		}
		for _, want := range []string{"Autosync retry iteration 5", "Autosync retry iteration 4", "Autosync retry iteration 3", "Autosync retry iteration 2"} {
			if !strings.Contains(explicit, want) {
				t.Errorf("explicit Observations=4 missing chronological row %q:\n%s", want, explicit)
			}
		}
		for _, forbidden := range []string{"Billing webhook idempotency", "Windows temp cleanup retry"} {
			if strings.Contains(explicit, forbidden) {
				t.Errorf("explicit Observations=4 should have bypassed MMR and omitted %q:\n%s", forbidden, explicit)
			}
		}
	})

	t.Run("negative observations omits section", func(t *testing.T) {
		out, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, Pinned: -1, Observations: -1})
		if err != nil || out != "" {
			t.Fatalf("expected empty context, got err=%v out=%q", err, out)
		}
	})

	t.Run("tight max_bytes and older_history", func(t *testing.T) {
		tight, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 180})
		if err != nil {
			t.Fatalf("tight MaxBytes=180: %v", err)
		}
		if len(tight) == 0 {
			t.Error("expected non-empty truncated output for MaxBytes=180")
		}
		if _, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, OlderHistory: true, MaxBytes: 16384}); err != nil {
			t.Fatalf("OlderHistory=true: %v", err)
		}
	})
}

func TestP2_MMRScale100AndConcurrentRace(t *testing.T) {
	t.Run("scale 100 candidates", func(t *testing.T) {
		pool := make([]SearchPreviewResult, 100)
		// First 12 dominated by clusters 0..1; diverse clusters 2..9 interleaved with competitive ranks.
		for i := range 100 {
			cluster := i / 10
			if i < 10 {
				cluster = 0
			} else if i < 18 {
				cluster = 1
			} else if i < 26 {
				cluster = 2 + (i - 18)
			}
			tk := fmt.Sprintf("scale/cluster-%d", cluster)
			pool[i] = SearchPreviewResult{
				ID:       int64(i + 1),
				TopicKey: &tk,
				Title:    fmt.Sprintf("Cluster %d unique%d decision", cluster, i),
				Preview:  fmt.Sprintf("Payload for cluster %d item %d", cluster, i),
				Rank:     -15.0 + float64(i)*0.05,
			}
		}

		for _, lim := range []int{1, 5, 10, 20, 60, 120} {
			got := mmrRerankSearchPreviewResults(slices.Clone(pool), lim)
			wantLen := min(100, lim)
			if len(got) != wantLen {
				t.Fatalf("limit=%d got len=%d, want %d", lim, len(got), wantLen)
			}
			if got[0].ID != pool[0].ID {
				t.Fatalf("limit=%d Top-1 broken: got %d want %d", lim, got[0].ID, pool[0].ID)
			}
			seen := make(map[int64]bool, len(got))
			for _, r := range got {
				if seen[r.ID] {
					t.Fatalf("limit=%d duplicate ID %d", lim, r.ID)
				}
				seen[r.ID] = true
			}
			if lim == 10 {
				rawTopics := map[string]bool{}
				mmrTopics := map[string]bool{}
				for _, r := range pool[:10] {
					rawTopics[*r.TopicKey] = true
				}
				for _, r := range got {
					mmrTopics[*r.TopicKey] = true
				}
				if len(mmrTopics) <= len(rawTopics) {
					t.Errorf("limit=10 expected MMR unique topics (%d) > raw top-10 (%d)", len(mmrTopics), len(rawTopics))
				}
			}
		}
	})

	t.Run("concurrent search and context race", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p2-race", "engram", t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		for i := range 6 {
			_, _ = s.AddObservation(AddObservationParams{
				SessionID: "p2-race",
				Type:      "pattern",
				Title:     fmt.Sprintf("Concurrent MMR note %d", i),
				Content:   "Shared keyword alpha for concurrent diversification tests.",
				Project:   "engram",
				Scope:     "project",
				TopicKey:  fmt.Sprintf("race/topic-%d", i%3),
			})
		}

		ctx := context.Background()
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for i := range 15 {
					switch (worker + i) % 5 {
					case 0:
						_, _ = s.SearchContext(ctx, "alpha", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
					case 1:
						_, _ = s.SearchPreviewsContext(ctx, "alpha", SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: "any"})
					case 2:
						_, _ = s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 8192})
					case 3:
						_, _ = s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, Compact: true, MaxBytes: 8192})
					case 4:
						_, _ = s.AddObservation(AddObservationParams{
							SessionID: "p2-race",
							Type:      "discovery",
							Title:     fmt.Sprintf("Race burst %d-%d", worker, i),
							Content:   "Added concurrently with alpha token.",
							Project:   "engram",
							Scope:     "project",
						})
					}
				}
			}(g)
		}
		wg.Wait()
	})
}
