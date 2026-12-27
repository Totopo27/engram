package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestProvenanceMigrationFromV390(t *testing.T) {
	cfg := FallbackConfig(t.TempDir())
	db, err := sql.Open("sqlite", storeDSN(filepath.Join(cfg.DataDir, "engram.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(legacyDDLPreMemoryConflictSurfacing); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,project,directory) VALUES('legacy-prov','engram','/synthetic');
		INSERT INTO observations(sync_id,session_id,type,title,content,project) VALUES('legacy-p1','legacy-prov','decision','Legacy WAL choice','Keep local SQLite WAL mode','engram');
		INSERT INTO observations(sync_id,session_id,type,title,content,project) VALUES('legacy-p2','legacy-prov','bugfix','Legacy retry fix','Bounded retry queue backoff','engram');`); err != nil {
		t.Fatal(err)
	}

	s := &Store{db: db, cfg: cfg, hooks: defaultStoreHooks()}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrate legacy v3.9.0 DB: %v", err)
	}

	var total, unknown int
	if err := db.QueryRow(`SELECT COUNT(*), SUM(CASE WHEN provenance = 'unknown' THEN 1 ELSE 0 END) FROM observations`).Scan(&total, &unknown); err != nil {
		t.Fatalf("count migrated provenance: %v", err)
	}
	if total != 2 || unknown != 2 {
		t.Fatalf("migrated provenance: total=%d unknown=%d, want 2/2", total, unknown)
	}

	hits, err := s.SearchContext(context.Background(), "SQLite WAL", SearchOptions{Project: "engram", Limit: 5})
	if err != nil {
		t.Fatalf("SearchContext after migration: %v", err)
	}
	if len(hits) != 1 || hits[0].Provenance != ProvenanceUnknown {
		t.Fatalf("expected 1 legacy hit with provenance=unknown, got %+v", hits)
	}
}

func TestProvenanceValidationAndPassiveDefault(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-prov", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	// Invalid enum rejected without mutating DB.
	if _, err := s.AddObservation(AddObservationParams{
		SessionID:  "s-prov",
		Type:       "decision",
		Title:      "Bad provenance",
		Content:    "Must not persist.",
		Project:    "engram",
		Provenance: "verified_trust_me",
	}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("AddObservation invalid provenance err = %v, want ErrInvalidProvenance", err)
	}
	if count, err := s.CountObservationsForProject("engram"); err != nil || count != 0 {
		t.Fatalf("expected 0 rows after rejected save, got count=%d err=%v", count, err)
	}

	// Omitted defaults to unknown.
	idUnknown, err := s.AddObservation(AddObservationParams{
		SessionID: "s-prov",
		Type:      "decision",
		Title:     "Default provenance",
		Content:   "No explicit provenance provided.",
		Project:   "engram",
	})
	if err != nil {
		t.Fatal(err)
	}
	gotUnknown, err := s.GetObservation(idUnknown)
	if err != nil || gotUnknown.Provenance != ProvenanceUnknown {
		t.Fatalf("default provenance = %+v, err=%v", gotUnknown, err)
	}

	// Invalid update rejected without mutating row.
	bad := "verified_trust_me"
	if _, err := s.UpdateObservation(idUnknown, UpdateObservationParams{Provenance: &bad}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("UpdateObservation invalid provenance err = %v, want ErrInvalidProvenance", err)
	}
	empty := ""
	if _, err := s.UpdateObservation(idUnknown, UpdateObservationParams{Provenance: &empty}); !errors.Is(err, ErrInvalidProvenance) {
		t.Fatalf("UpdateObservation empty provenance err = %v, want ErrInvalidProvenance", err)
	}

	// Topic key upsert preserves provenance when omitted, updates when provided.
	idTopic, err := s.AddObservation(AddObservationParams{
		SessionID:  "s-prov",
		Type:       "decision",
		Title:      "Topic choice v1",
		Content:    "Verified by running tests.",
		Project:    "engram",
		TopicKey:   "arch/prov-upsert",
		Provenance: ProvenanceToolVerified,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-prov",
		Type:      "decision",
		Title:     "Topic choice v2",
		Content:   "Updated wording without specifying provenance.",
		Project:   "engram",
		TopicKey:  "arch/prov-upsert",
	}); err != nil {
		t.Fatal(err)
	}
	obs, err := s.GetObservation(idTopic)
	if err != nil || obs.Provenance != ProvenanceToolVerified {
		t.Fatalf("upsert without provenance should preserve tool_verified, got %+v err=%v", obs, err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID:  "s-prov",
		Type:       "decision",
		Title:      "Topic choice v3",
		Content:    "Explicitly downgraded to user_stated.",
		Project:    "engram",
		TopicKey:   "arch/prov-upsert",
		Provenance: ProvenanceUserStated,
	}); err != nil {
		t.Fatal(err)
	}
	obs, err = s.GetObservation(idTopic)
	if err != nil || obs.Provenance != ProvenanceUserStated {
		t.Fatalf("upsert with explicit provenance should update to user_stated, got %+v err=%v", obs, err)
	}

	// PassiveCapture tags extracted learnings automatically as passive_capture.
	pc, err := s.PassiveCapture(PassiveCaptureParams{
		SessionID: "s-prov",
		Project:   "engram",
		Source:    "test",
		Content:   "## Key Learnings:\n- Always verify passive capture provenance tag automatically",
	})
	if err != nil || pc.Saved != 1 {
		t.Fatalf("PassiveCapture = %+v, err=%v", pc, err)
	}
	hits, err := s.SearchContext(context.Background(), "passive capture provenance", SearchOptions{Project: "engram", Limit: 5, MatchMode: "all"})
	if err != nil || len(hits) != 1 || hits[0].Provenance != ProvenancePassiveCapture {
		t.Fatalf("expected passive_capture provenance, got %+v err=%v", hits, err)
	}
}

func TestProvenanceAdversarialNoiseTop1(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-adv", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	oldTS := time.Now().UTC().Add(-20 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	wins := 0
	const trials = 10
	ctx := context.Background()

	for i := range trials {
		term := fmt.Sprintf("advtoken%02d", i)
		verifiedID, err := s.AddObservation(AddObservationParams{
			SessionID:  "s-adv",
			Type:       "decision",
			Title:      fmt.Sprintf("Verified %s config", term),
			Content:    fmt.Sprintf("Tool output verified %s runtime behavior.", term),
			Project:    "engram",
			Scope:      "project",
			Provenance: ProvenanceToolVerified,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, oldTS, oldTS, oldTS, verifiedID); err != nil {
			t.Fatal(err)
		}
		for j := range 3 {
			prov := ProvenanceAgentInferred
			if j == 2 {
				prov = ProvenancePassiveCapture
			}
			if _, err := s.AddObservation(AddObservationParams{
				SessionID:  "s-adv",
				Type:       "discovery",
				Title:      fmt.Sprintf("Guess %s config", term),
				Content:    fmt.Sprintf("Unverified assumption about %s runtime behavior.", term),
				Project:    "engram",
				Scope:      "project",
				Provenance: prov,
			}); err != nil {
				t.Fatal(err)
			}
		}

		res, err := s.SearchPreviewsContext(ctx, term+" config", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
		if err != nil {
			t.Fatalf("trial %d search: %v", i, err)
		}
		if len(res) > 0 && res[0].ID == verifiedID {
			wins++
		}
	}

	if wins < 9 {
		t.Fatalf("adversarial Top-1 accuracy = %d/%d, want >= 9/10", wins, trials)
	}
}

func TestProvenanceCompactSearchProjectionOverhead(t *testing.T) {
	base := []SearchPreviewResult{{
		ID: 1, SyncID: "obs-1", Type: "decision", Title: "T", Preview: "P", Scope: "project", Provenance: ProvenanceUnknown,
	}}
	unknownJSON, err := json.Marshal(CompactSearchProjection(base, nil))
	if err != nil {
		t.Fatal(err)
	}
	legacy := []SearchPreviewResult{{
		ID: 1, SyncID: "obs-1", Type: "decision", Title: "T", Preview: "P", Scope: "project",
	}}
	legacyJSON, err := json.Marshal(CompactSearchProjection(legacy, nil))
	if err != nil {
		t.Fatal(err)
	}
	if string(unknownJSON) != string(legacyJSON) {
		t.Fatalf("unknown provenance must add 0 bytes:\nunknown=%s\nlegacy =%s", unknownJSON, legacyJSON)
	}

	verified := []SearchPreviewResult{{
		ID: 1, SyncID: "obs-1", Type: "decision", Title: "T", Preview: "P", Scope: "project", Provenance: ProvenanceToolVerified,
	}}
	verifiedJSON, err := json.Marshal(CompactSearchProjection(verified, nil))
	if err != nil {
		t.Fatal(err)
	}
	delta := len(verifiedJSON) - len(legacyJSON)
	if delta <= 0 || delta >= 35 {
		t.Fatalf("unexpected provenance byte delta=%d: %s", delta, verifiedJSON)
	}
}
