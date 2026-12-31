package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func newSearchSourcesTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(Config{
		DataDir:              t.TempDir(),
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
	})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedPromptWithTimestamp(t *testing.T, s *Store, sessionID, project, content, createdAt string) int64 {
	t.Helper()
	id, err := s.AddPrompt(AddPromptParams{
		SessionID: sessionID,
		Project:   project,
		Content:   content,
	})
	if err != nil {
		t.Fatalf("AddPrompt(%s): %v", sessionID, err)
	}
	if createdAt != "" {
		if _, err := s.db.Exec(`UPDATE user_prompts SET created_at = ? WHERE id = ?`, createdAt, id); err != nil {
			t.Fatalf("UPDATE prompt created_at: %v", err)
		}
	}
	return id
}

func TestSearchSources_SessionOrderAndNewestPerSession(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	for _, sid := range []string{"sess-a", "sess-b", "sess-c"} {
		if err := s.CreateSession(sid, "alpha", ""); err != nil {
			t.Fatalf("CreateSession(%s): %v", sid, err)
		}
	}

	obsA, err := s.AddObservation(AddObservationParams{SessionID: "sess-a", Type: "decision", Title: "A", Content: "alpha obs", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	obsB, err := s.AddObservation(AddObservationParams{SessionID: "sess-b", Type: "decision", Title: "B", Content: "beta obs", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	obsA2, err := s.AddObservation(AddObservationParams{SessionID: "sess-a", Type: "decision", Title: "A2", Content: "alpha second obs", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	obsC, err := s.AddObservation(AddObservationParams{SessionID: "sess-c", Type: "decision", Title: "C", Content: "gamma obs", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}

	seedPromptWithTimestamp(t, s, "sess-a", "alpha", "old prompt for session A", "2026-08-01 10:00:00")
	pANew := seedPromptWithTimestamp(t, s, "sess-a", "alpha", "newest prompt for session A", "2026-08-05 10:00:00")
	pB := seedPromptWithTimestamp(t, s, "sess-b", "alpha", "prompt for session B", "2026-08-03 10:00:00")
	pC := seedPromptWithTimestamp(t, s, "sess-c", "alpha", "prompt for session C", "2026-08-04 10:00:00")

	// obsIDs rank order: sess-b, sess-a, sess-a (dup), sess-c
	sources, err := s.SearchSourcePromptsContext(context.Background(), "", []int64{obsB, obsA, obsA2, obsC}, SourcePromptOptions{
		Project:           "alpha",
		MaxSessionSources: 5,
		MaxDirectMatches:  5,
	})
	if err != nil {
		t.Fatalf("SearchSourcePromptsContext: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("got %d sources, want 3: %+v", len(sources), sources)
	}
	wantIDs := []int64{pB, pANew, pC}
	for i, want := range wantIDs {
		if sources[i].ID != want {
			t.Errorf("sources[%d].ID = %d, want %d", i, sources[i].ID, want)
		}
		if sources[i].MatchKind != "session" {
			t.Errorf("sources[%d].MatchKind = %q, want %q", i, sources[i].MatchKind, "session")
		}
	}
}

func TestSearchSources_DirectRescueAndPunctuatedSymbol(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	if err := s.CreateSession("sess-direct", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	pBoth := seedPromptWithTimestamp(t, s, "sess-direct", "alpha", "Use --force-with-lease when rebasing feature branches", "2026-08-10 10:00:00")
	pPartial := seedPromptWithTimestamp(t, s, "sess-direct", "alpha", "Rebasing discussion without the exact flag", "2026-08-09 10:00:00")

	// Default mode ("") tries "all" first, then backfills "any".
	sources, err := s.SearchSourcePromptsContext(context.Background(), "--force-with-lease rebasing", nil, SourcePromptOptions{
		Project:          "alpha",
		MaxDirectMatches: 5,
	})
	if err != nil {
		t.Fatalf("SearchSourcePromptsContext: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("got %d sources, want 2: %+v", len(sources), sources)
	}
	if sources[0].ID != pBoth || sources[0].MatchKind != "direct" {
		t.Errorf("sources[0] = %+v, want ID=%d kind=direct", sources[0], pBoth)
	}
	if sources[1].ID != pPartial || sources[1].MatchKind != "direct" {
		t.Errorf("sources[1] = %+v, want ID=%d kind=direct", sources[1], pPartial)
	}

	// match_mode="all" must only return pBoth.
	allOnly, err := s.SearchSourcePromptsContext(context.Background(), "--force-with-lease rebasing", nil, SourcePromptOptions{
		Project:          "alpha",
		MatchMode:        "all",
		MaxDirectMatches: 5,
	})
	if err != nil {
		t.Fatalf("SearchSourcePromptsContext(all): %v", err)
	}
	if len(allOnly) != 1 || allOnly[0].ID != pBoth {
		t.Fatalf("match_mode=all got %+v, want only ID=%d", allOnly, pBoth)
	}

	// No match returns non-nil empty slice.
	empty, err := s.SearchSourcePromptsContext(context.Background(), "definitely-no-such-prompt-xyz", nil, SourcePromptOptions{
		Project: "alpha",
	})
	if err != nil {
		t.Fatalf("empty SearchSourcePromptsContext: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty got %#v, want non-nil empty slice", empty)
	}
}

func TestSearchSources_DedupePrefersSessionWithoutStarvingDirect(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	if err := s.CreateSession("sess-1", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("sess-2", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	obs1, err := s.AddObservation(AddObservationParams{SessionID: "sess-1", Type: "decision", Title: "Deploy", Content: "deployment notes", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}

	pSessionAndDirect := seedPromptWithTimestamp(t, s, "sess-1", "alpha", "canaryflag rollback notes in session 1", "2026-08-10 10:00:00")
	pDirectOnly := seedPromptWithTimestamp(t, s, "sess-2", "alpha", "canaryflag toggle checklist in session 2", "2026-08-09 10:00:00")

	sources, err := s.SearchSourcePromptsContext(context.Background(), "canaryflag", []int64{obs1}, SourcePromptOptions{
		Project:           "alpha",
		MaxSessionSources: 1,
		MaxDirectMatches:  1,
	})
	if err != nil {
		t.Fatalf("SearchSourcePromptsContext: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("got %d sources, want 2 (1 session + 1 distinct direct): %+v", len(sources), sources)
	}
	if sources[0].ID != pSessionAndDirect || sources[0].MatchKind != "session" {
		t.Errorf("sources[0] = %+v, want ID=%d kind=session", sources[0], pSessionAndDirect)
	}
	if sources[1].ID != pDirectOnly || sources[1].MatchKind != "direct" {
		t.Errorf("sources[1] = %+v, want ID=%d kind=direct", sources[1], pDirectOnly)
	}
}

func TestSearchSources_CapsAndMaxTen(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	var obsIDs []int64
	for i := 0; i < 14; i++ {
		sid := fmt.Sprintf("sess-cap-%02d", i)
		if err := s.CreateSession(sid, "alpha", ""); err != nil {
			t.Fatal(err)
		}
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: sid, Type: "note", Title: fmt.Sprintf("Obs %d", i), Content: "cap test", Project: "alpha",
		})
		if err != nil {
			t.Fatal(err)
		}
		obsIDs = append(obsIDs, obsID)
		seedPromptWithTimestamp(t, s, sid, "alpha", fmt.Sprintf("sessioncap prompt %02d", i), fmt.Sprintf("2026-08-%02d 10:00:00", i+1))
	}
	if err := s.CreateSession("sess-direct-cap", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 14; i++ {
		seedPromptWithTimestamp(t, s, "sess-direct-cap", "alpha", fmt.Sprintf("directonlycap prompt %02d", i), fmt.Sprintf("2026-09-%02d 10:00:00", i+1))
	}

	sources, err := s.SearchSourcePromptsContext(context.Background(), "directonlycap", obsIDs, SourcePromptOptions{
		Project:           "alpha",
		MaxSessionSources: 20,
		MaxDirectMatches:  20,
	})
	if err != nil {
		t.Fatalf("SearchSourcePromptsContext: %v", err)
	}
	var sessionCount, directCount int
	for _, sp := range sources {
		switch sp.MatchKind {
		case "session":
			sessionCount++
		case "direct":
			directCount++
		}
	}
	if sessionCount != MaxSourcesPerKind {
		t.Errorf("sessionCount = %d, want %d", sessionCount, MaxSourcesPerKind)
	}
	if directCount != MaxSourcesPerKind {
		t.Errorf("directCount = %d, want %d", directCount, MaxSourcesPerKind)
	}
}

func TestSearchSources_ProjectIsolationAndGlobal(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	if err := s.CreateSession("sess-alpha", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("sess-beta", "beta", ""); err != nil {
		t.Fatal(err)
	}
	obsAlpha, err := s.AddObservation(AddObservationParams{SessionID: "sess-alpha", Type: "decision", Title: "Alpha", Content: "x", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	obsBeta, err := s.AddObservation(AddObservationParams{SessionID: "sess-beta", Type: "decision", Title: "Beta", Content: "x", Project: "beta"})
	if err != nil {
		t.Fatal(err)
	}
	pAlpha := seedPromptWithTimestamp(t, s, "sess-alpha", "alpha", "sharedmarker in alpha", "2026-08-10 10:00:00")
	pBeta := seedPromptWithTimestamp(t, s, "sess-beta", "beta", "sharedmarker in beta", "2026-08-11 10:00:00")

	// Scoped to alpha must exclude beta in both session and direct paths.
	scoped, err := s.SearchSourcePromptsContext(context.Background(), "sharedmarker", []int64{obsAlpha, obsBeta}, SourcePromptOptions{
		Project: "alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].ID != pAlpha {
		t.Fatalf("scoped alpha got %+v, want only ID=%d", scoped, pAlpha)
	}

	// Global (empty Project) returns both.
	global, err := s.SearchSourcePromptsContext(context.Background(), "sharedmarker", nil, SourcePromptOptions{
		Project: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(global) != 2 {
		t.Fatalf("global got %d, want 2: %+v", len(global), global)
	}
	gotIDs := map[int64]bool{global[0].ID: true, global[1].ID: true}
	if !gotIDs[pAlpha] || !gotIDs[pBeta] {
		t.Fatalf("global IDs = %v, want %d and %d", gotIDs, pAlpha, pBeta)
	}
}

func TestSearchSources_PrivateTagStrippingAndUTF8Truncation(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	if err := s.CreateSession("sess-utf8", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	longPrefix := strings.Repeat("áéíóú🚀", 60) // 360 runes, multi-byte UTF-8
	raw := "  <private>SUPER_SECRET_TOKEN_123</private>  " + longPrefix + "  "
	seedPromptWithTimestamp(t, s, "sess-utf8", "alpha", raw, "2026-08-10 10:00:00")

	// Also inject a raw row with <private> bypassing AddPrompt redaction to confirm defense in depth.
	res, err := s.db.Exec(
		`INSERT INTO user_prompts (session_id, content, project, created_at) VALUES (?, ?, ?, ?)`,
		"sess-utf8", "  <private>RAW_DB_SECRET</private> utf8guard "+longPrefix, "alpha", "2026-08-11 10:00:00",
	)
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	sources, err := s.SearchSourcePromptsContext(context.Background(), "utf8guard", nil, SourcePromptOptions{
		Project: "alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].ID != rawID {
		t.Fatalf("got %+v, want only rawID=%d", sources, rawID)
	}
	sp := sources[0]
	if strings.Contains(sp.Preview, "RAW_DB_SECRET") || strings.Contains(sp.Preview, "<private>") {
		t.Errorf("preview leaked private tag: %q", sp.Preview)
	}
	if !sp.Truncated {
		t.Errorf("Truncated = false, want true")
	}
	if !utf8.ValidString(sp.Preview) {
		t.Errorf("preview is invalid UTF-8: %q", sp.Preview)
	}
	if gotRunes := utf8.RuneCountInString(sp.Preview); gotRunes != sourcePromptPreviewRunes {
		t.Errorf("preview rune count = %d, want %d", gotRunes, sourcePromptPreviewRunes)
	}
}

func TestSearchSources_ContextCanceled(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	if err := s.CreateSession("sess-ctx", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	obsID, err := s.AddObservation(AddObservationParams{SessionID: "sess-ctx", Type: "note", Title: "ctx", Content: "ctx", Project: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	seedPromptWithTimestamp(t, s, "sess-ctx", "alpha", "ctxmarker prompt", "2026-08-10 10:00:00")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.SearchPromptsWithOptionsContext(ctx, "ctxmarker", PromptSearchOptions{Project: "alpha", Limit: 5}); !errors.Is(err, context.Canceled) {
		t.Errorf("SearchPromptsWithOptionsContext err = %v, want context.Canceled", err)
	}
	if _, err := s.SearchSourcePromptsContext(ctx, "ctxmarker", []int64{obsID}, SourcePromptOptions{Project: "alpha"}); !errors.Is(err, context.Canceled) {
		t.Errorf("SearchSourcePromptsContext err = %v, want context.Canceled", err)
	}
}
