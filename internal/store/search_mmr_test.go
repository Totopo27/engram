package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMMRRerank_SameTopicKeyAndDiversePromotion(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-mmr", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Five distinct rows with redundant text (AddObservation upserts identical topic_key).
	for i := range 5 {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-mmr",
			Type:      "architecture",
			Title:     fmt.Sprintf("Sync retry backoff policy v%d", i+1),
			Content:   "Sync retry backoff policy controls queue flush timing after errors.",
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add cluster obs %d: %v", i, err)
		}
	}
	distinctTopics := []struct {
		key, title, content string
	}{
		{"auth/oauth-pkce", "OAuth PKCE sync retry guard", "Sync retry handling prevents duplicate OAuth PKCE exchanges on timeout."},
		{"storage/wal-lock", "SQLite WAL sync retry queue", "Sync retry queue serializes SQLite WAL commits to avoid busy errors."},
	}
	for _, dt := range distinctTopics {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-mmr",
			Type:      "decision",
			Title:     dt.title,
			Content:   dt.content,
			Project:   "engram",
			Scope:     "project",
			TopicKey:  dt.key,
		}); err != nil {
			t.Fatalf("add distinct obs %s: %v", dt.key, err)
		}
	}

	// Test direct MMR unit contract against a redundant top-5 pool.
	tkSame := "sync/retry-policy"
	tkAuth := "auth/oauth-pkce"
	tkWal := "storage/wal-lock"
	pool := []SearchPreviewResult{
		{ID: 1, TopicKey: &tkSame, Title: "Sync retry backoff policy v1", Preview: "Sync retry backoff policy controls queue flush timing.", Rank: -10.0},
		{ID: 2, TopicKey: &tkSame, Title: "Sync retry backoff policy v2", Preview: "Sync retry backoff policy controls queue flush timing.", Rank: -9.8},
		{ID: 3, TopicKey: &tkSame, Title: "Sync retry backoff policy v3", Preview: "Sync retry backoff policy controls queue flush timing.", Rank: -9.6},
		{ID: 4, TopicKey: &tkSame, Title: "Sync retry backoff policy v4", Preview: "Sync retry backoff policy controls queue flush timing.", Rank: -9.4},
		{ID: 5, TopicKey: &tkSame, Title: "Sync retry backoff policy v5", Preview: "Sync retry backoff policy controls queue flush timing.", Rank: -9.2},
		{ID: 6, TopicKey: &tkAuth, Title: "OAuth PKCE exchange timeout", Preview: "OAuth PKCE exchange validates code verifier entropy.", Rank: -8.8},
		{ID: 7, TopicKey: &tkWal, Title: "SQLite WAL busy lock queue", Preview: "SQLite WAL writer queue prevents lock contention.", Rank: -8.6},
	}

	got := mmrRerankSearchPreviewResults(slices.Clone(pool), 5)
	if len(got) != 5 {
		t.Fatalf("len(got) = %d, want 5", len(got))
	}
	if got[0].ID != pool[0].ID {
		t.Fatalf("Top-1 guardrail broken: got %d, want %d", got[0].ID, pool[0].ID)
	}
	top3Topics := map[string]bool{}
	for _, r := range got[:3] {
		top3Topics[*r.TopicKey] = true
	}
	if len(top3Topics) < 3 {
		t.Fatalf("expected 3 distinct topics in top-3, got %v (%+v)", top3Topics, got[:3])
	}

	uniqueRatio := func(items []SearchPreviewResult) float64 {
		seen := map[string]bool{}
		for _, r := range items {
			seen[*r.TopicKey] = true
		}
		return float64(len(seen)) / float64(len(items))
	}
	baseRatio := uniqueRatio(pool[:5])
	mmrRatio := uniqueRatio(got)
	if mmrRatio-baseRatio < 0.25 {
		t.Fatalf("expected UniqueTopicRatio@5 gain >= 0.25, got base=%.2f mmr=%.2f", baseRatio, mmrRatio)
	}

	// Verify store-level SearchPreviewsContext respects the same contract.
	ctx := context.Background()
	res, err := s.SearchPreviewsContext(ctx, "sync retry", SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: "all"})
	if err != nil {
		t.Fatalf("SearchPreviewsContext: %v", err)
	}
	if len(res) != 5 {
		t.Fatalf("SearchPreviewsContext len = %d, want 5", len(res))
	}
	storeTopics := map[string]bool{}
	for _, r := range res[:3] {
		if r.TopicKey != nil {
			storeTopics[*r.TopicKey] = true
		}
	}
	if len(storeTopics) < 2 {
		t.Fatalf("expected diversified topics in top-3 from store, got %v", storeTopics)
	}
}

func TestMMRRerank_DeterminismAndTieBreaking(t *testing.T) {
	pool := make([]SearchPreviewResult, 10)
	for i := range pool {
		pool[i] = SearchPreviewResult{
			ID:      int64(i + 1),
			Title:   fmt.Sprintf("Unique topic token%d alpha", i+1),
			Preview: fmt.Sprintf("Completely distinct payload word%d description.", i+1),
			Rank:    -5.0,
		}
	}

	first := mmrRerankSearchPreviewResults(slices.Clone(pool), 5)
	firstIDs := make([]int64, len(first))
	for i, r := range first {
		firstIDs[i] = r.ID
	}
	for run := range 5 {
		got := mmrRerankSearchPreviewResults(slices.Clone(pool), 5)
		gotIDs := make([]int64, len(got))
		for i, r := range got {
			gotIDs[i] = r.ID
		}
		if !slices.Equal(firstIDs, gotIDs) {
			t.Fatalf("run %d diverged: got %v, want %v", run, gotIDs, firstIDs)
		}
	}
	if !slices.Equal(firstIDs, []int64{1, 2, 3, 4, 5}) {
		t.Fatalf("expected original SQLite tie order [1 2 3 4 5], got %v", firstIDs)
	}
}

func TestMMRRerank_Top1GuardrailAndBypass(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-mmr-bypass", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	for i := range 4 {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-mmr-bypass",
			Type:      "discovery",
			Title:     fmt.Sprintf("Duplicate topic note %d", i+1),
			Content:   "Duplicate topic alpha payload for guardrail check.",
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add note %d: %v", i, err)
		}
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-mmr-bypass",
		Type:      "discovery",
		Title:     "Distinct topic note",
		Content:   "Distinct topic alpha payload for guardrail check.",
		Project:   "engram",
		Scope:     "project",
		TopicKey:  "guard/topic-a",
	}); err != nil {
		t.Fatalf("add distinct note: %v", err)
	}

	ctx := context.Background()
	one, err := s.SearchContext(ctx, "alpha", SearchOptions{Project: "engram", Scope: "project", Limit: 1, MatchMode: "all"})
	if err != nil {
		t.Fatalf("limit=1: %v", err)
	}
	many, err := s.SearchContext(ctx, "alpha", SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: "all"})
	if err != nil {
		t.Fatalf("limit=5: %v", err)
	}
	if len(one) != 1 || len(many) == 0 || one[0].ID != many[0].ID {
		t.Fatalf("Top-1 mismatch: limit=1 got %+v, limit=5 got %+v", one, many)
	}

	// Exact topic_key query must bypass MMR and keep direct topic_key match leading.
	direct, err := s.SearchContext(ctx, "guard/topic-a", SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: "all"})
	if err != nil {
		t.Fatalf("direct topic_key: %v", err)
	}
	if len(direct) == 0 || direct[0].TopicKey == nil || *direct[0].TopicKey != "guard/topic-a" {
		t.Fatalf("direct topic_key bypass broken: %+v", direct)
	}
}

func TestMMRRerank_Properties(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-mmr-props", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Seed 4 items with long bodies (>300 runes) to verify preview-prefix parity.
	tail := strings.Repeat(" trailingunique", 40)
	for i := range 4 {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-mmr-props",
			Type:      "pattern",
			Title:     fmt.Sprintf("Parity pattern %d", i+1),
			Content:   strings.Repeat("shared prefix omega ", 20) + fmt.Sprintf("item%d", i) + tail,
			Project:   "engram",
			Scope:     "project",
			TopicKey:  fmt.Sprintf("parity/topic-%d", i/2),
		}); err != nil {
			t.Fatalf("add parity obs %d: %v", i, err)
		}
	}

	// Pool <= limit must never lose rows or produce duplicates.
	pool := []SearchResult{
		{Observation: Observation{ID: 10, Title: "One alpha", Content: "Same body"}, Rank: -3.0},
		{Observation: Observation{ID: 20, Title: "One alpha", Content: "Same body"}, Rank: -2.9},
		{Observation: Observation{ID: 30, Title: "Two beta", Content: "Other body"}, Rank: -2.8},
	}
	reranked := mmrRerankSearchResults(slices.Clone(pool), 5)
	if len(reranked) != len(pool) {
		t.Fatalf("lost rows: got %d, want %d", len(reranked), len(pool))
	}
	seen := map[int64]bool{}
	for _, r := range reranked {
		if seen[r.ID] {
			t.Fatalf("duplicate ID %d in %+v", r.ID, reranked)
		}
		seen[r.ID] = true
	}

	// SearchContext and SearchPreviewsContext must return identical ID order.
	ctx := context.Background()
	full, err := s.SearchContext(ctx, "omega", SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: "all"})
	if err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	previews, err := s.SearchPreviewsContext(ctx, "omega", SearchOptions{Project: "engram", Scope: "project", Limit: 4, MatchMode: "all"})
	if err != nil {
		t.Fatalf("SearchPreviewsContext: %v", err)
	}
	if len(full) != len(previews) {
		t.Fatalf("length mismatch: full=%d previews=%d", len(full), len(previews))
	}
	for i := range full {
		if full[i].ID != previews[i].ID {
			t.Fatalf("order mismatch at %d: full=%d previews=%d", i, full[i].ID, previews[i].ID)
		}
	}
}

func TestFormatContextMMR_DiversifiesRedundantBurst(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.MaxContextResults = 4
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("s-ctx-mmr", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	pinID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-ctx-mmr",
		Type:      "architecture",
		Title:     "Pinned invariant",
		Content:   "Always preserve pinned notes ahead of recent bursts.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add pinned: %v", err)
	}
	if err := s.PinObservation(pinID); err != nil {
		t.Fatalf("pin: %v", err)
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	addTimed := func(minutes int, title, content, topicKey string) {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "s-ctx-mmr",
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
			t.Fatalf("set time for %q: %v", title, err)
		}
	}

	// Older distinct topics followed by a burst of 5 redundant recent notes
	// (empty topic_key so AddObservation keeps all 5 rows separate).
	addTimed(1, "Billing webhook idempotency", "Unique event ID table prevents double charges.", "billing/webhook")
	addTimed(2, "Windows temp cleanup retry", "Exponential backoff handles antivirus file locks.", "windows/cleanup")
	for i := range 5 {
		addTimed(10+i, fmt.Sprintf("Autosync retry iteration %d", i+1), "Redundant burst entry about autosync retry timing.", "")
	}

	normal, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 16384})
	if err != nil {
		t.Fatalf("FormatContextWithOptions normal: %v", err)
	}
	compact, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, Compact: true, MaxBytes: 16384})
	if err != nil {
		t.Fatalf("FormatContextWithOptions compact: %v", err)
	}

	if !strings.Contains(normal, "Pinned invariant") {
		t.Fatalf("expected pinned note in context:\n%s", normal)
	}
	if !strings.Contains(normal, "Autosync retry iteration 5") {
		t.Fatalf("expected newest observation #1 preserved:\n%s", normal)
	}
	if !strings.Contains(normal, "Billing webhook idempotency") || !strings.Contains(normal, "Windows temp cleanup retry") {
		t.Fatalf("expected older distinct topics promoted over redundant burst:\n%s", normal)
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
	normalTitles := extractTitles(normal)
	compactTitles := extractTitles(compact)
	if !slices.Equal(normalTitles, compactTitles) {
		t.Fatalf("Compact:true vs Compact:false ordering mismatch:\nnormal=%v\ncompact=%v", normalTitles, compactTitles)
	}
}

func BenchmarkMMRRerank_60Candidates(b *testing.B) {
	pool := make([]SearchPreviewResult, 60)
	for i := range pool {
		tk := fmt.Sprintf("bench/cluster-%d", i/4)
		pool[i] = SearchPreviewResult{
			ID:       int64(i + 1),
			TopicKey: &tk,
			Title:    fmt.Sprintf("Benchmark cluster %d iteration %d architecture decision", i/4, i%4),
			Preview:  "Evaluating bounded maximal marginal relevance reranking over sixty FTS5 preview candidates with shared terms and cluster keys.",
			Rank:     -12.0 + float64(i)*0.1,
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := mmrRerankSearchPreviewResults(pool, 20)
		if len(out) != 20 {
			b.Fatalf("len=%d", len(out))
		}
	}
}
