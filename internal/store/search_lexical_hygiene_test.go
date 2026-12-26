package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSearchTitleBoost_Issue2622(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-title", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	targetTitle := "Use local SQLite WAL instead of remote cache"
	targetID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-title",
		Type:      "decision",
		Title:     targetTitle,
		Content:   "Single database simplifies local development.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add target: %v", err)
	}
	oldTS := time.Now().UTC().Add(-60 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, oldTS, oldTS, oldTS, targetID); err != nil {
		t.Fatalf("backdate target: %v", err)
	}

	// Newer pinned distractors repeat the full query phrase multiple times inside content.
	for i := range 5 {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "s-title",
			Type:      "discovery",
			Title:     fmt.Sprintf("Architecture review brainstorm %d", i),
			Content:   strings.Repeat(targetTitle+". ", 4),
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add distractor %d: %v", i, err)
		}
		if i < 2 {
			if err := s.PinObservation(id); err != nil {
				t.Fatalf("pin distractor %d: %v", i, err)
			}
		}
	}

	phraseTargetID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-title",
		Type:      "decision",
		Title:     "Decision: bounded retry queue backoff policy",
		Content:   "Applies to background sync workers.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add phrase target: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, oldTS, oldTS, oldTS, phraseTargetID); err != nil {
		t.Fatalf("backdate phrase target: %v", err)
	}
	for i := range 3 {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-title",
			Type:      "discovery",
			Title:     fmt.Sprintf("Misc worker log %d", i),
			Content:   "Notes mention retry, then unrelated text, then queue, then filler, then backoff, then policy repeated: retry queue backoff policy retry queue backoff policy.",
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add phrase distractor %d: %v", i, err)
		}
	}

	ctx := context.Background()
	cases := []struct {
		name   string
		query  string
		mode   string
		wantID int64
	}{
		{"exact title default mode", targetTitle, "", targetID},
		{"exact title any mode", targetTitle, "any", targetID},
		{"phrase in title default mode", "retry queue backoff policy", "", phraseTargetID},
		{"phrase in title any mode", "retry queue backoff policy", "any", phraseTargetID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			full, err := s.SearchContext(ctx, tc.query, SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: tc.mode})
			if err != nil {
				t.Fatalf("SearchContext: %v", err)
			}
			if len(full) == 0 || full[0].ID != tc.wantID {
				t.Fatalf("SearchContext[0] = %+v, want ID %d", full, tc.wantID)
			}

			previews, err := s.SearchPreviewsContext(ctx, tc.query, SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: tc.mode})
			if err != nil {
				t.Fatalf("SearchPreviewsContext: %v", err)
			}
			if len(previews) == 0 || previews[0].ID != tc.wantID {
				t.Fatalf("SearchPreviewsContext[0] = %+v, want ID %d", previews, tc.wantID)
			}
		})
	}
}

func TestSearchTitleBoostPreservesRelativeOrderAndShortQueryScope(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-title-order", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	newerID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-title-order",
		Type:      "bugfix",
		Title:     "Autosync retry checkpoint iteration 1",
		Content:   "Adjusted autosync retry checkpoint flush timing after daemon sleep wakeup.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add newer sibling: %v", err)
	}
	olderID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-title-order",
		Type:      "bugfix",
		Title:     "Autosync retry checkpoint iteration 2",
		Content:   "Adjusted autosync retry checkpoint flush timing after daemon sleep wakeup.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("add older sibling: %v", err)
	}
	newerTS := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	olderTS := time.Now().UTC().Add(-45 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, newerTS, newerTS, newerTS, newerID); err != nil {
		t.Fatalf("backdate newer sibling: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, olderTS, olderTS, olderTS, olderID); err != nil {
		t.Fatalf("backdate older sibling: %v", err)
	}

	ctx := context.Background()
	res, err := s.SearchContext(ctx, "autosync retry checkpoint", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
	if err != nil {
		t.Fatalf("SearchContext phrase tie-break: %v", err)
	}
	if len(res) < 2 || res[0].ID != newerID || res[1].ID != olderID {
		t.Fatalf("expected newer sibling %d before older %d, got %+v", newerID, olderID, res)
	}

	// Verify 1-word query emits no title boost SQL.
	qSingle, argsSingle := buildSearchFTSQueryForQuery("sanitizeFTS", nil, "sanitizeFTS", SearchOptions{Project: "engram", Scope: "project"}, 5)
	if strings.Contains(qSingle, "COLLATE NOCASE") {
		t.Fatalf("expected 1-word query to skip title boost SQL, got SQL: %s", qSingle)
	}
	// args: ftsQuery, project, scope, limit
	if len(argsSingle) != 4 {
		t.Fatalf("expected 4 SQL args for 1-word query without boost, got %d (%+v)", len(argsSingle), argsSingle)
	}

	// Verify 2-word query substring inside a longer title does not receive the 0.12 phrase boost.
	q, args := buildSearchFTSQueryForQuery("worker queue", nil, "worker queue", SearchOptions{Project: "engram", Scope: "project"}, 5)
	if strings.Contains(q, "o.title LIKE ?") {
		t.Fatalf("expected 2-word query to skip phrase boost, got SQL: %s", q)
	}
	if !strings.Contains(q, "*\n\t\t(1.0 + CASE WHEN TRIM(o.title) = ? COLLATE NOCASE THEN 0.25 ELSE 0.0 END)") {
		t.Fatalf("expected multiplicative exact-only title boost factor, got SQL: %s", q)
	}
	// args: ftsQuery, project, scope, normTitle, limit
	if len(args) != 5 {
		t.Fatalf("expected 5 SQL args for 2-word exact-only boost, got %d (%+v)", len(args), args)
	}

	// Verify 3-word query includes multiplicative exact + LIKE phrase boost.
	qPhrase, argsPhrase := buildSearchFTSQueryForQuery("autosync retry checkpoint", nil, "autosync retry checkpoint", SearchOptions{Project: "engram", Scope: "project"}, 5)
	if !strings.Contains(qPhrase, `WHEN o.title LIKE ? ESCAPE '\' THEN 0.12`) {
		t.Fatalf("expected 3-word query to include phrase boost, got SQL: %s", qPhrase)
	}
	// args: ftsQuery, project, scope, normTitle, likePattern, limit
	if len(argsPhrase) != 6 || argsPhrase[4] != "%autosync retry checkpoint%" {
		t.Fatalf("expected 6 SQL args with LIKE pattern for 3-word exact+phrase boost, got %d (%+v)", len(argsPhrase), argsPhrase)
	}

	// Verify LIKE wildcards and backslashes are escaped in phrase boost arg.
	_, argsEsc := buildSearchFTSQueryForQuery("fix 100% cpu_spike", nil, `fix 100% cpu_spike\x`, SearchOptions{Project: "engram", Scope: "project"}, 5)
	if len(argsEsc) != 6 || argsEsc[4] != `%fix 100\% cpu\_spike\\x%` {
		t.Fatalf("expected escaped LIKE arg, got %+v", argsEsc)
	}

	// Verify case-insensitive matching still promotes exact title with mixed casing.
	mixedRes, err := s.SearchContext(ctx, "AUTOSYNC RETRY CHECKPOINT ITERATION 1", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
	if err != nil {
		t.Fatalf("SearchContext mixed case: %v", err)
	}
	if len(mixedRes) == 0 || mixedRes[0].ID != newerID {
		t.Fatalf("expected mixed-case exact match %d first, got %+v", newerID, mixedRes)
	}
}

func TestSearchPromptsWithOptions_Issue2636(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-prompts", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	for _, content := range []string{
		"fix SQLite lock timeouts in store",
		"audit go CI pipeline",
		"update markdown readme formatting",
	} {
		if _, err := s.AddPrompt(AddPromptParams{
			SessionID: "s-prompts",
			Content:   content,
			Project:   "engram",
		}); err != nil {
			t.Fatalf("add prompt %q: %v", content, err)
		}
	}

	// Legacy SearchPrompts remains strict AND ("all").
	legacy, err := s.SearchPrompts("SQLite absentword", "engram", 10)
	if err != nil {
		t.Fatalf("SearchPrompts legacy: %v", err)
	}
	if len(legacy) != 0 {
		t.Fatalf("legacy SearchPrompts must keep strict AND, got %+v", legacy)
	}

	// MatchMode "any" returns partial matches.
	anyRes, err := s.SearchPromptsWithOptions("SQLite absentword", PromptSearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
	if err != nil {
		t.Fatalf("SearchPromptsWithOptions any: %v", err)
	}
	if len(anyRes) != 1 || !strings.Contains(anyRes[0].Content, "SQLite") {
		t.Fatalf("expected 1 SQLite match in any mode, got %+v", anyRes)
	}

	// Short-term LIKE fallback supports OR in "any" mode vs AND in "all".
	shortAll, err := s.SearchPromptsWithOptions("go zz", PromptSearchOptions{Project: "engram", Limit: 10, MatchMode: "all"})
	if err != nil {
		t.Fatalf("short all: %v", err)
	}
	if len(shortAll) != 0 {
		t.Fatalf("expected 0 short-term AND matches, got %+v", shortAll)
	}
	shortAny, err := s.SearchPromptsWithOptions("go zz", PromptSearchOptions{Project: "engram", Limit: 10, MatchMode: "any"})
	if err != nil {
		t.Fatalf("short any: %v", err)
	}
	if len(shortAny) != 1 || !strings.Contains(shortAny[0].Content, "go CI") {
		t.Fatalf("expected 1 short-term OR match, got %+v", shortAny)
	}

	if _, err := s.SearchPromptsWithOptions("SQLite", PromptSearchOptions{Project: "engram", MatchMode: "fuzzy"}); err == nil {
		t.Fatalf("expected error for invalid MatchMode")
	}
}

func TestSaveCandidateTerms_BilingualENAndES(t *testing.T) {
	cases := []struct {
		name   string
		source string
		target string
		want   bool
	}{
		{
			name:   "Spanish stopword-only overlap rejected",
			source: "Corregir la configuración para el módulo de caché",
			target: "Actualizar la guía para el flujo de migración",
			want:   false,
		},
		{
			name:   "Spanish generic verbs and articles rejected",
			source: "Agregar una validación con los permisos del usuario",
			target: "Implementar una alerta con los tiempos del cron",
			want:   false,
		},
		{
			name:   "Spanish real technical overlap preserved",
			source: "Bloqueo WAL en escrituras SQLite",
			target: "Mitigar bloqueo SQLite durante escrituras",
			want:   true,
		},
		{
			name:   "C++ vs C# remain distinct",
			source: "Optimize C++ allocator",
			target: "Optimize C# runtime",
			want:   false,
		},
		{
			name:   "C++ shared symbol preserved",
			source: "Memory safety in C++ templates",
			target: "Bounds checking for C++ templates",
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded := strings.Join(saveCandidateTerms(tc.source), "\x1f")
			if got := saveCandidateRelevant(encoded, "", tc.target, nil); got != tc.want {
				t.Fatalf("source=%q target=%q got=%v want=%v (encoded=%q)", tc.source, tc.target, got, tc.want, encoded)
			}
		})
	}
}
