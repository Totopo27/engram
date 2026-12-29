package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func seedIDFTestStore(t *testing.T, count int) *Store {
	t.Helper()
	s := newTestStore(t)
	if err := s.CreateSession("s-idf", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := range count {
		title := fmt.Sprintf("Filler observation %02d", i)
		content := fmt.Sprintf("Routine maintenance entry number %d.", i)
		if i < 10 {
			title = fmt.Sprintf("General notes %02d", i)
			content = fmt.Sprintf("Routine state notes for module %d.", i)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-idf",
			Type:      "note",
			Title:     title,
			Content:   content,
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("AddObservation %d: %v", i, err)
		}
	}
	return s
}

func TestIDFCoverageGate(t *testing.T) {
	ctx := context.Background()

	t.Run("small_store_bypasses_gate", func(t *testing.T) {
		s := seedIDFTestStore(t, 5)
		hits, err := s.SearchContext(ctx, "kubernetes terraform ansible notes", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext: %v", err)
		}
		if len(hits) == 0 {
			t.Fatal("expected hits on small store (< 20 docs) because gate must be bypassed")
		}
	})

	t.Run("two_term_query_bypasses_gate", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		hits, err := s.SearchContext(ctx, "kubernetes notes", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext: %v", err)
		}
		if len(hits) == 0 {
			t.Fatal("expected hits on 2-term query because gate requires >= 3 content terms")
		}
	})

	t.Run("rejects_single_generic_body_hit", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		for _, mode := range []string{"", "any"} {
			fullHits, err := s.SearchContext(ctx, "kubernetes terraform ansible notes", SearchOptions{
				Project: "engram", Limit: 10, MatchMode: mode,
			})
			if err != nil {
				t.Fatalf("SearchContext(mode=%q): %v", mode, err)
			}
			if len(fullHits) != 0 {
				t.Fatalf("SearchContext(mode=%q) returned %d hits, want 0 (first=%q)", mode, len(fullHits), fullHits[0].Title)
			}

			previewHits, err := s.SearchPreviewsContext(ctx, "kubernetes terraform ansible notes", SearchOptions{
				Project: "engram", Limit: 10, MatchMode: mode,
			})
			if err != nil {
				t.Fatalf("SearchPreviewsContext(mode=%q): %v", mode, err)
			}
			if len(previewHits) != 0 {
				t.Fatalf("SearchPreviewsContext(mode=%q) returned %d hits, want 0 (first=%q)", mode, len(previewHits), previewHits[0].Title)
			}
		}
	})

	t.Run("preserves_rare_title_anchor_cross_lingual", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-idf",
			Type:      "pattern",
			Title:     "Idempotent webhook handler",
			Content:   "Deduplicates incoming payment event IDs safely.",
			Project:   "engram",
			Scope:     "project",
		}); err != nil {
			t.Fatalf("add webhook observation: %v", err)
		}

		// Rare title anchor ("webhook", df=1 of 31 <= 5%) survives Spanish paraphrase query.
		hits, err := s.SearchContext(ctx, "evitar cobros duplicados cuando se repite un webhook", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "",
		})
		if err != nil {
			t.Fatalf("SearchContext webhook: %v", err)
		}
		if len(hits) != 1 || hits[0].Title != "Idempotent webhook handler" {
			t.Fatalf("expected webhook hit via rare title anchor, got %+v", hits)
		}

		// Common title word ("notes", df=10 of 31 > 5%) does NOT qualify as rare anchor.
		negHits, err := s.SearchContext(ctx, "kubernetes GPU migraion notes", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "",
		})
		if err != nil {
			t.Fatalf("SearchContext neg notes: %v", err)
		}
		if len(negHits) != 0 {
			t.Fatalf("expected 0 hits for common title token 'notes', got %d (first=%q)", len(negHits), negHits[0].Title)
		}
	})

	t.Run("preserves_match_beyond_300_char_preview", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		longPrefix := strings.Repeat("background context word ", 25) // > 500 runes
		targetID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-idf",
			Type:      "decision",
			Title:     "Deep body observation",
			Content:   longPrefix + "zephyr quartz meridian calibration details",
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add long observation: %v", err)
		}

		hits, err := s.SearchPreviewsContext(ctx, "zephyr quartz meridian unrelated", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchPreviewsContext: %v", err)
		}
		if len(hits) != 1 || hits[0].ID != targetID {
			t.Fatalf("expected deep-body hit %d to pass IDF gate, got %+v", targetID, hits)
		}
	})

	t.Run("all_mode_and_topic_key_untouched", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		topicID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-idf",
			Type:      "architecture",
			Title:     "Topic owner",
			Content:   "Owner content without query terms.",
			Project:   "engram",
			Scope:     "project",
			TopicKey:  "decision/alpha-beta-gamma",
		})
		if err != nil {
			t.Fatalf("add topic observation: %v", err)
		}
		hits, err := s.SearchContext(ctx, "decision/alpha-beta-gamma", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "all",
		})
		if err != nil {
			t.Fatalf("SearchContext topic_key all: %v", err)
		}
		if len(hits) != 1 || hits[0].ID != topicID {
			t.Fatalf("expected topic_key hit %d in all mode, got %+v", topicID, hits)
		}
	})

	t.Run("diacritics_folding", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		targetID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-idf",
			Type:      "pattern",
			Title:     "Invalidacion de cache distribuida",
			Content:   "Politica de expiracion para entradas paginadas.",
			Project:   "engram",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("add accented observation: %v", err)
		}
		hits, err := s.SearchContext(ctx, "invalidación paginación expiración ausente", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext diacritics: %v", err)
		}
		if len(hits) == 0 || hits[0].ID != targetID {
			t.Fatalf("expected accented hit %d, got %+v", targetID, hits)
		}
	})

	t.Run("project_isolation_and_limit_cap", func(t *testing.T) {
		s := seedIDFTestStore(t, 30)
		if err := s.CreateSession("s-small", "small-proj", "/tmp/small-proj"); err != nil {
			t.Fatalf("CreateSession small-proj: %v", err)
		}
		for i := range 5 {
			if _, err := s.AddObservation(AddObservationParams{
				SessionID: "s-small",
				Type:      "note",
				Title:     fmt.Sprintf("Small project notes %02d", i),
				Content:   fmt.Sprintf("General notes entry %d.", i),
				Project:   "small-proj",
				Scope:     "project",
			}); err != nil {
				t.Fatalf("AddObservation small-proj %d: %v", i, err)
			}
		}

		// small-proj (5 < 20 docs) bypasses the gate while engram (30 >= 20 docs) rejects.
		smallHits, err := s.SearchContext(ctx, "kubernetes terraform ansible notes", SearchOptions{
			Project: "small-proj", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext small-proj: %v", err)
		}
		if len(smallHits) == 0 {
			t.Fatal("expected hits in small-proj (< 20 docs) because gate must be bypassed per project")
		}
		engramHits, err := s.SearchContext(ctx, "kubernetes terraform ansible notes", SearchOptions{
			Project: "engram", Limit: 10, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext engram: %v", err)
		}
		if len(engramHits) != 0 {
			t.Fatalf("expected 0 hits in engram (>= 20 docs), got %d", len(engramHits))
		}

		// Widened fetchLimit must still obey caller Limit cap.
		for i := range 4 {
			if _, err := s.AddObservation(AddObservationParams{
				SessionID: "s-idf",
				Type:      "decision",
				Title:     fmt.Sprintf("Zephyr calibration %02d", i),
				Content:   fmt.Sprintf("Detailed zephyr quartz meridian note %d.", i),
				Project:   "engram",
				Scope:     "project",
			}); err != nil {
				t.Fatalf("AddObservation zephyr %d: %v", i, err)
			}
		}
		fullCapped, err := s.SearchContext(ctx, "zephyr quartz meridian", SearchOptions{
			Project: "engram", Limit: 2, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchContext capped: %v", err)
		}
		if len(fullCapped) != 2 {
			t.Fatalf("SearchContext Limit=2 returned %d hits, want 2", len(fullCapped))
		}
		previewCapped, err := s.SearchPreviewsContext(ctx, "zephyr quartz meridian", SearchOptions{
			Project: "engram", Limit: 2, MatchMode: "any",
		})
		if err != nil {
			t.Fatalf("SearchPreviewsContext capped: %v", err)
		}
		if len(previewCapped) != 2 {
			t.Fatalf("SearchPreviewsContext Limit=2 returned %d hits, want 2", len(previewCapped))
		}
	})
}
