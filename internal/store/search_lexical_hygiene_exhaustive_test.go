package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP1_SearchPromptsWithOptions_AdversarialInputsAndBoundaries(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p1-sp-a", "proj-a", t.TempDir()); err != nil {
		t.Fatalf("CreateSession a: %v", err)
	}
	if err := s.CreateSession("p1-sp-b", "proj-b", t.TempDir()); err != nil {
		t.Fatalf("CreateSession b: %v", err)
	}
	prompts := []struct {
		sess, proj, content string
	}{
		{"p1-sp-a", "proj-a", "configure go migration pipeline"},
		{"p1-sp-a", "proj-a", "debug io timeout in backup worker"},
		{"p1-sp-a", "proj-a", "alpha beta gamma delta"},
		{"p1-sp-a", "proj-a", "literal 100% _test\\path marker"},
		{"p1-sp-a", "proj-a", "decoy 1000 Xtest\\path marker"},
		{"p1-sp-a", "proj-a", "fts special OR NOT (\"quote\") check"},
		{"p1-sp-b", "proj-b", "configure go migration pipeline in proj-b"},
	}
	for _, p := range prompts {
		if _, err := s.AddPrompt(AddPromptParams{SessionID: p.sess, Project: p.proj, Content: p.content}); err != nil {
			t.Fatalf("AddPrompt %q: %v", p.content, err)
		}
	}

	t.Run("empty whitespace punctuation return cleanly without error", func(t *testing.T) {
		for _, mode := range []string{"", "all", "any"} {
			for _, q := range []string{"", "   \t\n  ", "!!!"} {
				res, err := s.SearchPromptsWithOptions(q, PromptSearchOptions{Project: "proj-a", MatchMode: mode})
				if err != nil {
					t.Errorf("mode=%q q=%q returned unexpected error: %v", mode, q, err)
				} else if len(res) != 0 {
					t.Errorf("mode=%q q=%q expected 0 hits, got %d", mode, q, len(res))
				}
			}
		}
	})

	t.Run("invalid match_mode rejected", func(t *testing.T) {
		for _, bad := range []string{"invalid", "ALL", "ANY", "or"} {
			if _, err := s.SearchPromptsWithOptions("migration", PromptSearchOptions{MatchMode: bad}); err == nil {
				t.Errorf("expected error for invalid match_mode %q", bad)
			}
		}
	})

	t.Run("limit defaults and caps", func(t *testing.T) {
		res0, err := s.SearchPromptsWithOptions("marker", PromptSearchOptions{Project: "proj-a", Limit: 0})
		if err != nil || len(res0) == 0 {
			t.Fatalf("limit=0 failed: len=%d err=%v", len(res0), err)
		}
		res1, err := s.SearchPromptsWithOptions("marker", PromptSearchOptions{Project: "proj-a", Limit: 1})
		if err != nil || len(res1) != 1 {
			t.Fatalf("limit=1 expected 1 hit, got len=%d err=%v", len(res1), err)
		}
	})

	t.Run("project isolation and cross-project empty filter", func(t *testing.T) {
		scoped, err := s.SearchPromptsWithOptions("migration", PromptSearchOptions{Project: "proj-a"})
		if err != nil || len(scoped) != 1 {
			t.Fatalf("proj-a expected 1 hit, got len=%d err=%v", len(scoped), err)
		}
		cross, err := s.SearchPromptsWithOptions("migration", PromptSearchOptions{Project: ""})
		if err != nil || len(cross) != 2 {
			t.Fatalf("cross-project expected 2 hits, got len=%d err=%v", len(cross), err)
		}
	})

	t.Run("short terms, mixed short+long, any vs all, and FTS special syntax", func(t *testing.T) {
		allShort, err := s.SearchPromptsWithOptions("go io", PromptSearchOptions{Project: "proj-a", MatchMode: "all"})
		if err != nil || len(allShort) != 0 {
			t.Fatalf("short all expected 0 hits, got len=%d err=%v", len(allShort), err)
		}
		anyShort, err := s.SearchPromptsWithOptions("go io", PromptSearchOptions{Project: "proj-a", MatchMode: "any"})
		if err != nil || len(anyShort) != 2 {
			t.Fatalf("short any expected 2 hits, got len=%d err=%v", len(anyShort), err)
		}
		mixedAll, err := s.SearchPromptsWithOptions("go migration", PromptSearchOptions{Project: "proj-a", MatchMode: "all"})
		if err != nil || len(mixedAll) != 1 {
			t.Fatalf("mixed all expected 1 hit, got len=%d err=%v", len(mixedAll), err)
		}
		anyMulti, err := s.SearchPromptsWithOptions("migration nonexistent", PromptSearchOptions{Project: "proj-a", MatchMode: "any"})
		if err != nil || len(anyMulti) != 1 {
			t.Fatalf("any multi expected 1 hit, got len=%d err=%v", len(anyMulti), err)
		}
		allMulti, err := s.SearchPromptsWithOptions("migration nonexistent", PromptSearchOptions{Project: "proj-a", MatchMode: "all"})
		if err != nil || len(allMulti) != 0 {
			t.Fatalf("all multi expected 0 hits, got len=%d err=%v", len(allMulti), err)
		}
		if _, err := s.SearchPromptsWithOptions(`OR NOT ("quote") * ^`, PromptSearchOptions{Project: "proj-a", MatchMode: "any"}); err != nil {
			t.Fatalf("FTS special syntax failed in any mode: %v", err)
		}
	})

	t.Run("SQL LIKE wildcards escaped literally in short/any/all modes", func(t *testing.T) {
		for _, mode := range []string{"all", "any"} {
			hits, err := s.SearchPromptsWithOptions(`100% _test\path go`, PromptSearchOptions{Project: "proj-a", MatchMode: mode})
			if err != nil {
				t.Fatalf("wildcard mode=%q err=%v", mode, err)
			}
			for _, h := range hits {
				if strings.Contains(h.Content, "decoy 1000") {
					t.Errorf("mode=%q wildcard leaked decoy prompt: %q", mode, h.Content)
				}
			}
		}
	})

	t.Run("oversized queries return ErrFTSQueryTooLarge", func(t *testing.T) {
		big := strings.Repeat("a", 70000)
		if _, err := s.SearchPromptsWithOptions(big, PromptSearchOptions{MatchMode: "any"}); !errors.Is(err, ErrFTSQueryTooLarge) {
			t.Fatalf("expected ErrFTSQueryTooLarge for >65KB query, got %v", err)
		}
		manyShort := strings.Repeat("go ", 800)
		if _, err := s.SearchPromptsWithOptions(manyShort, PromptSearchOptions{MatchMode: "all"}); !errors.Is(err, ErrFTSQueryTooLarge) {
			t.Fatalf("expected ErrFTSQueryTooLarge for >768 short terms, got %v", err)
		}
	})

	t.Run("SearchPrompts parity with SearchPromptsWithOptions default all", func(t *testing.T) {
		legacy, err1 := s.SearchPrompts("migration", "proj-a", 10)
		opt, err2 := s.SearchPromptsWithOptions("migration", PromptSearchOptions{Project: "proj-a", Limit: 10, MatchMode: "all"})
		if err1 != nil || err2 != nil || len(legacy) != len(opt) || legacy[0].ID != opt[0].ID {
			t.Fatalf("parity mismatch: legacy=(%d,%v) opt=(%d,%v)", len(legacy), err1, len(opt), err2)
		}
	})
}

func TestP1_NormalizeTitleBoostQuery_AllEdgeCases(t *testing.T) {
	cases := []struct {
		in       string
		wantNorm string
		wantSp   int
	}{
		{"", "", 0},
		{"   ", "", 0},
		{"single", "", 0},
		{`  "single"  `, "", 0},
		{"a b", "a b", 1},
		{"a b c", "a b c", 2},
		{"  foo\t\tbar\nbaz  ", "foo bar baz", 2},
		{`"retry queue backoff"`, "retry queue backoff", 2},
		{"Invalidación de caché", "Invalidación de caché", 2},
		{"100% cache_hit rate", "100% cache_hit rate", 2},
	}
	for _, tc := range cases {
		gotNorm, gotSp := normalizeTitleBoostQuery(tc.in)
		if gotNorm != tc.wantNorm || gotSp != tc.wantSp {
			t.Errorf("normalizeTitleBoostQuery(%q) = (%q, %d), want (%q, %d)", tc.in, gotNorm, gotSp, tc.wantNorm, tc.wantSp)
		}
	}
}

func TestP1_TitleBoost_SQLWildcardsUnicodeAndAdversarialRanking(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p1-tb", "proj", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	oldTS := time.Now().UTC().Add(-60 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	backdate := func(id int64) {
		if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, oldTS, oldTS, oldTS, id); err != nil {
			t.Fatalf("backdate %d: %v", id, err)
		}
	}

	// Wildcard test: literal vs wildcard decoy
	idWildLiteral, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "decision", Title: "100% cache_hit rate", Content: "Exact literal title.", Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add wild literal: %v", err)
	}
	backdate(idWildLiteral)
	idWildDecoy, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "decision", Title: "1000 cacheXhit rate", Content: "100% cache_hit rate repeated 100% cache_hit rate.", Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add wild decoy: %v", err)
	}
	_ = s.PinObservation(idWildDecoy)

	// ASCII case-insensitive exact title
	idASCII, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "decision", Title: "Use Local SQLite WAL", Content: "Single local DB.", Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add ascii: %v", err)
	}
	backdate(idASCII)
	idASCIIDecoy, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "discovery", Title: "Brainstorm A", Content: strings.Repeat("Use Local SQLite WAL. ", 4), Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add ascii decoy: %v", err)
	}
	_ = s.PinObservation(idASCIIDecoy)

	// Spanish Unicode case-folding exact title (honest SQLite COLLATE NOCASE probe!)
	idES, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "decision", Title: "Invalidación de caché Redis", Content: "Purgar claves tras deploy.", Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add es: %v", err)
	}
	backdate(idES)
	idESDecoy, err := s.AddObservation(AddObservationParams{
		SessionID: "p1-tb", Type: "discovery", Title: "Notas generales Redis", Content: strings.Repeat("Invalidación de caché Redis. ", 4), Project: "proj", Scope: "project",
	})
	if err != nil {
		t.Fatalf("add es decoy: %v", err)
	}
	_ = s.PinObservation(idESDecoy)

	ctx := context.Background()
	t.Run("SQL wildcards do not falsely boost decoy title", func(t *testing.T) {
		hits, err := s.SearchPreviewsContext(ctx, "100% cache_hit rate", SearchOptions{Project: "proj", Scope: "project", Limit: 5})
		if err != nil || len(hits) == 0 || hits[0].ID != idWildLiteral {
			t.Fatalf("expected literal ID %d at rank 1, got %+v err=%v", idWildLiteral, hits, err)
		}
	})

	t.Run("ASCII case-insensitive exact title beats newer pinned content decoy", func(t *testing.T) {
		hits, err := s.SearchPreviewsContext(ctx, "use local sqlite wal", SearchOptions{Project: "proj", Scope: "project", Limit: 5})
		if err != nil || len(hits) == 0 || hits[0].ID != idASCII {
			t.Fatalf("expected ASCII target ID %d at rank 1, got %+v err=%v", idASCII, hits, err)
		}
	})

	t.Run("Spanish accented uppercase exact title matches lowercase accented title", func(t *testing.T) {
		hits, err := s.SearchPreviewsContext(ctx, "INVALIDACIÓN DE CACHÉ REDIS", SearchOptions{Project: "proj", Scope: "project", Limit: 5})
		if err != nil || len(hits) == 0 || hits[0].ID != idES {
			t.Fatalf("expected ES Unicode target ID %d at rank 1, got %+v err=%v", idES, hits, err)
		}
	})

	t.Run("embedded quotes in query do not error", func(t *testing.T) {
		if _, err := s.SearchPreviewsContext(ctx, `Use "WAL" cache`, SearchOptions{Project: "proj", Scope: "project", Limit: 5}); err != nil {
			t.Fatalf("quoted query failed: %v", err)
		}
	})

	t.Run("SearchContext and SearchPreviewsContext top-5 parity across modes", func(t *testing.T) {
		for _, mode := range []string{"", "all", "any"} {
			full, err1 := s.SearchContext(ctx, "use local sqlite wal", SearchOptions{Project: "proj", Scope: "project", Limit: 5, MatchMode: mode})
			prev, err2 := s.SearchPreviewsContext(ctx, "use local sqlite wal", SearchOptions{Project: "proj", Scope: "project", Limit: 5, MatchMode: mode})
			if err1 != nil || err2 != nil || len(full) != len(prev) {
				t.Fatalf("mode=%q parity len/err mismatch: full=(%d,%v) prev=(%d,%v)", mode, len(full), err1, len(prev), err2)
			}
			for i := range full {
				if full[i].ID != prev[i].ID {
					t.Errorf("mode=%q rank %d mismatch: full=%d prev=%d", mode, i, full[i].ID, prev[i].ID)
				}
			}
		}
	})
}

func TestP1_BilingualCandidateStopwords_AdversarialMatrix(t *testing.T) {
	if terms := saveCandidateTerms("the and for to with use add fix update implement"); len(terms) != 0 {
		t.Fatalf("expected empty EN stopwords, got %v", terms)
	}
	if terms := saveCandidateTerms("el la los las de del al y o en con por para usar agregar añadir actualizar corregir implementar ajustar cambiar eliminar revisar documentar"); len(terms) != 0 {
		t.Fatalf("expected empty ES stopwords, got %v", terms)
	}
	if saveCandidateRelevant("", "", "para el usar redis", nil) {
		t.Fatal("empty encodedTerms must return false")
	}

	gotTech := saveCandidateTerms("Fix C++ and C# plus F# in SQLite3/OAuth2 +++ ### ---")
	wantTech := []string{"c#", "c++", "f#", "oauth2", "plus", "sqlite3"}
	if !slices.Equal(gotTech, wantTech) {
		t.Fatalf("tech terms = %v, want %v", gotTech, wantTech)
	}

	gotUpper := saveCandidateTerms("PARA EL USAR REDIS")
	if !slices.Equal(gotUpper, []string{"redis"}) {
		t.Fatalf("uppercase ES stopwords = %v, want [redis]", gotUpper)
	}

	encSingle := strings.Join(saveCandidateTerms("Fix Redis"), "\x1f")
	if !saveCandidateRelevant(encSingle, "", "Corregir Redis", nil) {
		t.Error("expected single-term equivalence Fix Redis == Corregir Redis")
	}
	if saveCandidateRelevant(encSingle, "", "Corregir Redis cache", nil) {
		t.Error("expected single-term mismatch Fix Redis != Corregir Redis cache")
	}

	// Verify SQLite registered scalar engram_save_candidate_relevant matches Go 100%.
	s := newTestStore(t)
	pairs := []struct {
		src, dst string
	}{
		{"Corregir la configuración para el módulo de caché", "Actualizar la guía para el flujo de migración"},
		{"Bloqueo WAL en escrituras SQLite", "Mitigar bloqueo SQLite durante escrituras"},
		{"Optimize C++ allocator", "Optimize C# runtime"},
		{"Añadir validación OAuth2 en proxy", "Validación OAuth2 añadida al proxy"},
		{"Invalidación de caché en Redis", "Estrategia de caché Redis al desplegar"},
		{"Fix the config for auth middleware", "Update the guide for deploy scripts"},
		{"SQLite WAL busy timeout settings", "Tune SQLite busy timeout on writes"},
		{"Ajustar los límites de conexión", "Cambiar los límites de timeout"},
		{"Implement retry on network errors", "Updated badge on header banner"},
		{"Usar índices para búsqueda rápida", "Documentar pasos para entrega semanal"},
	}
	for _, p := range pairs {
		encoded := strings.Join(saveCandidateTerms(p.src), "\x1f")
		want := saveCandidateRelevant(encoded, "", p.dst, nil)
		var gotInt int64
		if err := s.db.QueryRow(`SELECT engram_save_candidate_relevant(?, '', ?, NULL)`, encoded, p.dst).Scan(&gotInt); err != nil {
			t.Fatalf("SQL scalar error for (%q, %q): %v", p.src, p.dst, err)
		}
		if (gotInt == 1) != want {
			t.Errorf("Go/SQL parity mismatch for (%q, %q): go=%v sql=%d", p.src, p.dst, want, gotInt)
		}
	}
}

func TestP1_ConcurrentSearchAndPromptsRace(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p1-race", "proj", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := range 5 {
		_, _ = s.AddObservation(AddObservationParams{
			SessionID: "p1-race",
			Type:      "pattern",
			Title:     fmt.Sprintf("SQLite WAL tuning note %d", i),
			Content:   "Retry transient locks cleanly under load.",
			Project:   "proj",
			Scope:     "project",
		})
		_, _ = s.AddPrompt(AddPromptParams{
			SessionID: "p1-race",
			Project:   "proj",
			Content:   fmt.Sprintf("tune sqlite wal locks %d", i),
		})
	}

	var wg sync.WaitGroup
	ctx := context.Background()
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 15 {
				switch (worker + i) % 5 {
				case 0:
					_, _ = s.SearchContext(ctx, "sqlite wal tuning", SearchOptions{Project: "proj", Limit: 5})
				case 1:
					_, _ = s.SearchPreviewsContext(ctx, "sqlite wal tuning", SearchOptions{Project: "proj", Limit: 5, MatchMode: "any"})
				case 2:
					_, _ = s.SearchPromptsWithOptions("sqlite locks", PromptSearchOptions{Project: "proj", MatchMode: "all"})
				case 3:
					_, _ = s.SearchPromptsWithOptions("sqlite missing", PromptSearchOptions{Project: "proj", MatchMode: "any"})
				case 4:
					_, _ = s.AddPrompt(AddPromptParams{
						SessionID: "p1-race",
						Project:   "proj",
						Content:   fmt.Sprintf("concurrent prompt %d-%d", worker, i),
					})
				}
			}
		}(g)
	}
	wg.Wait()
}
