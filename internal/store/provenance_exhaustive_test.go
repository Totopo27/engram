package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP3_ProvenanceValidationMatrix_AllEnumAndAdversarialValues(t *testing.T) {
	t.Run("all valid enum values exact and trimmed", func(t *testing.T) {
		for _, v := range ValidProvenances {
			gotNorm, err := NormalizeProvenance(v)
			if err != nil || gotNorm != v {
				t.Errorf("NormalizeProvenance(%q) = (%q, %v), want (%q, nil)", v, gotNorm, err, v)
			}
			padded := "  " + v + "\t\n"
			gotPad, err := NormalizeProvenance(padded)
			if err != nil || gotPad != v {
				t.Errorf("NormalizeProvenance(%q) = (%q, %v), want (%q, nil)", padded, gotPad, err, v)
			}
			gotExp, err := ValidateExplicitProvenance(padded)
			if err != nil || gotExp != v {
				t.Errorf("ValidateExplicitProvenance(%q) = (%q, %v), want (%q, nil)", padded, gotExp, err, v)
			}
		}
	})

	t.Run("empty and whitespace handling", func(t *testing.T) {
		for _, blank := range []string{"", "   \t "} {
			got, err := NormalizeProvenance(blank)
			if err != nil || got != ProvenanceUnknown {
				t.Errorf("NormalizeProvenance(%q) = (%q, %v), want (%q, nil)", blank, got, err, ProvenanceUnknown)
			}
			if _, err := ValidateExplicitProvenance(blank); !errors.Is(err, ErrInvalidProvenance) {
				t.Errorf("ValidateExplicitProvenance(%q) err = %v, want ErrInvalidProvenance", blank, err)
			}
		}
	})

	t.Run("case-sensitive and adversarial rejections", func(t *testing.T) {
		invalid := []string{
			"TOOL_VERIFIED",
			"Tool_Verified",
			"user-stated",
			"agent inferred",
			"auto",
			"tool_verified; DROP TABLE observations;--",
			"unknown\x00",
			"tool_verified\r\nextra",
		}
		for _, bad := range invalid {
			if _, err := NormalizeProvenance(bad); !errors.Is(err, ErrInvalidProvenance) {
				t.Errorf("NormalizeProvenance(%q) err = %v, want ErrInvalidProvenance", bad, err)
			}
			if _, err := ValidateExplicitProvenance(bad); !errors.Is(err, ErrInvalidProvenance) {
				t.Errorf("ValidateExplicitProvenance(%q) err = %v, want ErrInvalidProvenance", bad, err)
			}
		}
	})

	t.Run("full 5x5 IsProvenanceDowngrade truth table", func(t *testing.T) {
		for _, src := range ValidProvenances {
			for _, dst := range ValidProvenances {
				want := (src == ProvenanceAgentInferred || src == ProvenancePassiveCapture) && dst == ProvenanceToolVerified
				if got := IsProvenanceDowngrade(src, dst); got != want {
					t.Errorf("IsProvenanceDowngrade(%q, %q) = %v, want %v", src, dst, got, want)
				}
			}
		}
		for _, extra := range [][2]string{{"", ProvenanceToolVerified}, {"bogus", ProvenanceToolVerified}, {ProvenanceAgentInferred, ""}, {ProvenancePassiveCapture, "bogus"}} {
			if IsProvenanceDowngrade(extra[0], extra[1]) {
				t.Errorf("IsProvenanceDowngrade(%q, %q) = true, want false", extra[0], extra[1])
			}
		}
	})

	t.Run("ProvenanceDowngradeWarning edge cases", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-warn", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		add := func(title, prov string) *Observation {
			t.Helper()
			id, err := s.AddObservation(AddObservationParams{
				SessionID:  "p3-warn",
				Type:       "decision",
				Title:      title,
				Content:    "Body for " + title,
				Project:    "engram",
				Provenance: prov,
			})
			if err != nil {
				t.Fatal(err)
			}
			obs, err := s.GetObservation(id)
			if err != nil {
				t.Fatal(err)
			}
			return obs
		}
		verified := add("Verified node", ProvenanceToolVerified)
		inferred := add("Inferred node", ProvenanceAgentInferred)
		passive := add("Passive node", ProvenancePassiveCapture)
		emptyRow := add("Empty prov row", ProvenanceUnknown)
		if _, err := s.db.Exec(`UPDATE observations SET provenance = '' WHERE id = ?`, emptyRow.ID); err != nil {
			t.Fatal(err)
		}

		if s.ProvenanceDowngradeWarning("", verified.SyncID) {
			t.Error("expected false for empty sourceSyncID")
		}
		if s.ProvenanceDowngradeWarning(inferred.SyncID, "") {
			t.Error("expected false for empty targetSyncID")
		}
		if s.ProvenanceDowngradeWarning("obs-does-not-exist", verified.SyncID) {
			t.Error("expected false for nonexistent source")
		}
		if s.ProvenanceDowngradeWarning(inferred.SyncID, "obs-does-not-exist") {
			t.Error("expected false for nonexistent target")
		}
		if s.ProvenanceDowngradeWarning(emptyRow.SyncID, verified.SyncID) {
			t.Error("expected false for legacy empty provenance row")
		}
		if !s.ProvenanceDowngradeWarning(inferred.SyncID, verified.SyncID) {
			t.Error("expected true for agent_inferred -> tool_verified")
		}
		if !s.ProvenanceDowngradeWarning(passive.SyncID, verified.SyncID) {
			t.Error("expected true for passive_capture -> tool_verified")
		}
	})
}

func TestP3_ProvenancePersistence_DedupeUpsertUpdateReplayAndMigration(t *testing.T) {
	t.Run("migration idempotency and null backfill", func(t *testing.T) {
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
		if _, err := db.Exec(`INSERT INTO sessions(id,project,directory) VALUES('p3-mig','engram','/synthetic');
			INSERT INTO observations(sync_id,session_id,type,title,content,project) VALUES('p3-m1','p3-mig','decision','Legacy WAL migtoken','Keep WAL mode enabled','engram');
			INSERT INTO observations(sync_id,session_id,type,title,content,project) VALUES('p3-m2','p3-mig','bugfix','Legacy retry migtoken','Retry transient locks','engram');`); err != nil {
			t.Fatal(err)
		}

		s := &Store{db: db, cfg: cfg, hooks: defaultStoreHooks()}
		if err := s.migrate(); err != nil {
			t.Fatalf("first migrate failed: %v", err)
		}
		if err := s.migrate(); err != nil {
			t.Fatalf("second migrate (idempotency) failed: %v", err)
		}

		obs, err := s.GetObservationBySyncID("p3-m1")
		if err != nil || obs.Provenance != ProvenanceUnknown {
			t.Fatalf("GetObservationBySyncID = %+v, err=%v", obs, err)
		}
		full, err := s.SearchContext(context.Background(), "migtoken", SearchOptions{Project: "engram", Limit: 5})
		if err != nil || len(full) != 2 || full[0].Provenance != ProvenanceUnknown {
			t.Fatalf("SearchContext = %+v, err=%v", full, err)
		}
		prev, err := s.SearchPreviewsContext(context.Background(), "migtoken", SearchOptions{Project: "engram", Limit: 5})
		if err != nil || len(prev) != 2 || prev[0].Provenance != ProvenanceUnknown {
			t.Fatalf("SearchPreviewsContext = %+v, err=%v", prev, err)
		}
		recent, err := s.RecentObservations("engram", "project", 5)
		if err != nil || len(recent) != 2 || recent[0].Provenance != ProvenanceUnknown {
			t.Fatalf("RecentObservations = %+v, err=%v", recent, err)
		}
		tl, err := s.Timeline(obs.ID, 2, 2)
		if err != nil || tl.Focus.Provenance != ProvenanceUnknown {
			t.Fatalf("Timeline = %+v, err=%v", tl, err)
		}
		exp, err := s.Export()
		if err != nil || len(exp.Observations) != 2 {
			t.Fatalf("Export = %+v, err=%v", exp, err)
		}
		for _, o := range exp.Observations {
			if o.Provenance != ProvenanceUnknown {
				t.Errorf("exported observation %d provenance = %q, want unknown", o.ID, o.Provenance)
			}
		}
	})

	t.Run("operation_id replay with distinct provenance", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-op", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		base := AddObservationParams{
			SessionID:   "p3-op",
			Type:        "decision",
			Title:       "Replay provenance check",
			Content:     "Testing operation ID fingerprint sensitivity.",
			Project:     "engram",
			Scope:       "project",
			OperationID: "op-prov-1",
			Provenance:  ProvenanceToolVerified,
		}
		r1, err := s.AddObservationWithResult(base)
		if err != nil || r1.Replayed {
			t.Fatalf("first save = (%+v, %v)", r1, err)
		}
		r2, err := s.AddObservationWithResult(base)
		if err != nil || !r2.Replayed || r2.ID != r1.ID {
			t.Fatalf("identical replay = (%+v, %v), want replayed ID %d", r2, err, r1.ID)
		}
		mutated := base
		mutated.Provenance = ProvenanceAgentInferred
		if _, err := s.AddObservationWithResult(mutated); !errors.Is(err, ErrObservationOperationConflict) {
			t.Fatalf("replayed op with distinct provenance err = %v, want ErrObservationOperationConflict", err)
		}
	})

	t.Run("dedupe window same content explicit provenance", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-dedupe", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		idA, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-dedupe",
			Type:       "decision",
			Title:      "Preserve verified dedupe",
			Content:    "Exact body for preserve dedupe test.",
			Project:    "engram",
			Provenance: ProvenanceToolVerified,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p3-dedupe",
			Type:      "decision",
			Title:     "Preserve verified dedupe",
			Content:   "Exact body for preserve dedupe test.",
			Project:   "engram",
		}); err != nil {
			t.Fatal(err)
		}
		obsA, err := s.GetObservation(idA)
		if err != nil || obsA.DuplicateCount != 2 || obsA.Provenance != ProvenanceToolVerified {
			t.Fatalf("omitted dedupe should preserve tool_verified: obs=%+v err=%v", obsA, err)
		}

		idB, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-dedupe",
			Type:       "decision",
			Title:      "Same dedupe note",
			Content:    "Exact body for dedupe test",
			Project:    "engram",
			Provenance: ProvenanceAgentInferred,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-dedupe",
			Type:       "decision",
			Title:      "Same dedupe note",
			Content:    "Exact body for dedupe test",
			Project:    "engram",
			Provenance: ProvenanceToolVerified,
		}); err != nil {
			t.Fatal(err)
		}
		obsB, err := s.GetObservation(idB)
		if err != nil {
			t.Fatal(err)
		}
		if obsB.DuplicateCount != 2 {
			t.Fatalf("expected DuplicateCount=2, got %d", obsB.DuplicateCount)
		}
		if obsB.Provenance != ProvenanceToolVerified {
			t.Errorf("dedupe with explicit tool_verified dropped provenance: got %q, want %q", obsB.Provenance, ProvenanceToolVerified)
		}
	})

	t.Run("update observation metadata and validation", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-upd", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-upd",
			Type:       "decision",
			Title:      "Initial title",
			Content:    "Initial content body",
			Project:    "engram",
			Provenance: ProvenanceUnknown,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", "   ", "TOOL_VERIFIED", "invalid"} {
			v := bad
			if _, err := s.UpdateObservation(id, UpdateObservationParams{Provenance: &v}); !errors.Is(err, ErrInvalidProvenance) {
				t.Errorf("UpdateObservation(%q) err = %v, want ErrInvalidProvenance", bad, err)
			}
		}
		before, err := s.GetObservation(id)
		if err != nil || before.Provenance != ProvenanceUnknown || before.RevisionCount != 1 {
			t.Fatalf("invalid updates mutated row: %+v err=%v", before, err)
		}

		padded := "  tool_verified  "
		updated, err := s.UpdateObservation(id, UpdateObservationParams{Provenance: &padded})
		if err != nil {
			t.Fatalf("valid trimmed UpdateObservation: %v", err)
		}
		if updated.Provenance != ProvenanceToolVerified || updated.RevisionCount != 2 || updated.Title != "Initial title" || updated.Content != "Initial content body" {
			t.Fatalf("unexpected updated observation: %+v", updated)
		}
		var versions int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observation_versions WHERE observation_id = ?`, id).Scan(&versions); err != nil {
			t.Fatal(err)
		}
		if versions != 0 {
			t.Errorf("metadata-only provenance update captured %d version snapshots, want 0", versions)
		}
	})

	t.Run("search LIKE and direct topic_key readback", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-read", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-read",
			Type:       "architecture",
			Title:      "Go direct readback",
			Content:    "Short go lookup with direct topic key.",
			Project:    "engram",
			TopicKey:   "prov/direct",
			Provenance: ProvenanceToolVerified,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		for _, q := range []string{"readback", "go", "prov/direct"} {
			full, err := s.SearchContext(ctx, q, SearchOptions{Project: "engram", Limit: 5, MatchMode: "all"})
			if err != nil || len(full) != 1 || full[0].Provenance != ProvenanceToolVerified {
				t.Errorf("SearchContext(%q) = %+v, err=%v", q, full, err)
			}
			prev, err := s.SearchPreviewsContext(ctx, q, SearchOptions{Project: "engram", Limit: 5, MatchMode: "all"})
			if err != nil || len(prev) != 1 || prev[0].Provenance != ProvenanceToolVerified {
				t.Errorf("SearchPreviewsContext(%q) = %+v, err=%v", q, prev, err)
			}
		}
		recent, err := s.RecentObservations("engram", "project", 5)
		if err != nil || len(recent) != 1 || recent[0].Provenance != ProvenanceToolVerified {
			t.Errorf("RecentObservations = %+v, err=%v", recent, err)
		}
		tl, err := s.Timeline(id, 1, 1)
		if err != nil || tl.Focus.Provenance != ProvenanceToolVerified {
			t.Errorf("Timeline = %+v, err=%v", tl, err)
		}
		exp, err := s.Export()
		if err != nil || len(exp.Observations) != 1 || exp.Observations[0].Provenance != ProvenanceToolVerified {
			t.Errorf("Export = %+v, err=%v", exp, err)
		}
	})

	t.Run("export import roundtrip and invalid import fallback", func(t *testing.T) {
		src := newTestStore(t)
		if err := src.CreateSession("p3-exp", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		syncByProv := map[string]string{}
		for _, prov := range ValidProvenances {
			id, err := src.AddObservation(AddObservationParams{
				SessionID:  "p3-exp",
				Type:       "decision",
				Title:      "Roundtrip " + prov,
				Content:    "Body for provenance " + prov,
				Project:    "engram",
				Provenance: prov,
			})
			if err != nil {
				t.Fatal(err)
			}
			obs, err := src.GetObservation(id)
			if err != nil {
				t.Fatal(err)
			}
			syncByProv[prov] = obs.SyncID
		}
		data, err := src.Export()
		if err != nil {
			t.Fatal(err)
		}

		dst := newTestStore(t)
		if _, err := dst.Import(data); err != nil {
			t.Fatalf("Import roundtrip: %v", err)
		}
		for wantProv, sid := range syncByProv {
			got, err := dst.GetObservationBySyncID(sid)
			if err != nil || got.Provenance != wantProv {
				t.Errorf("imported %s provenance = %+v, err=%v", sid, got, err)
			}
		}

		proj := "engram"
		synthetic := &ExportData{
			Sessions: []Session{{ID: "p3-syn", Project: "engram", Directory: "/tmp", StartedAt: "2026-01-01 00:00:00"}},
			Observations: []Observation{
				{
					SyncID: "obs-p3-corrupt", SessionID: "p3-syn", Type: "decision",
					Title: "Corrupt import", Content: "Bad provenance string.", Project: &proj, Scope: "project",
					RevisionCount: 1, DuplicateCount: 1, Provenance: "corrupt_value",
					CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00",
				},
				{
					SyncID: "obs-p3-empty", SessionID: "p3-syn", Type: "decision",
					Title: "Empty import", Content: "Empty provenance string.", Project: &proj, Scope: "project",
					RevisionCount: 1, DuplicateCount: 1, Provenance: "",
					CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00",
				},
			},
		}
		if _, err := dst.Import(synthetic); err != nil {
			t.Fatalf("Import synthetic invalid/empty: %v", err)
		}
		for _, sid := range []string{"obs-p3-corrupt", "obs-p3-empty"} {
			got, err := dst.GetObservationBySyncID(sid)
			if err != nil || got.Provenance != ProvenanceUnknown {
				t.Errorf("%s provenance = %+v, want unknown (err=%v)", sid, got, err)
			}
		}

		// Re-importing empty provenance over an existing tool_verified row must preserve tool_verified.
		verifiedSID := syncByProv[ProvenanceToolVerified]
		overwrite := &ExportData{
			Sessions: data.Sessions,
			Observations: []Observation{
				{
					SyncID: verifiedSID, SessionID: "p3-exp", Type: "decision",
					Title: "Roundtrip tool_verified updated", Content: "Updated body without provenance.", Project: &proj, Scope: "project",
					RevisionCount: 2, DuplicateCount: 1, Provenance: "",
					CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-02 00:00:00",
				},
			},
		}
		if _, err := dst.Import(overwrite); err != nil {
			t.Fatalf("Import overwrite without provenance: %v", err)
		}
		kept, err := dst.GetObservationBySyncID(verifiedSID)
		if err != nil || kept.Provenance != ProvenanceToolVerified {
			t.Errorf("re-import without provenance clobbered tool_verified: got %+v err=%v", kept, err)
		}
	})
}

func TestP3_ProvenanceRanking_BoundedWeightsNeverOverrideStrongBM25(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p3-rank", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	t.Run("exact BM25 beats weak tool_verified", func(t *testing.T) {
		strongID, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-rank",
			Type:       "bugfix",
			Title:      "QuantumFluxAllocator deadlock fix",
			Content:    "QuantumFluxAllocator deadlock fix prevents QuantumFluxAllocator mutex inversion in scheduler.",
			Project:    "engram",
			Scope:      "project",
			Provenance: ProvenanceAgentInferred,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-rank",
			Type:       "discovery",
			Title:      "General notes",
			Content:    "Mentions QuantumFluxAllocator once in passing.",
			Project:    "engram",
			Scope:      "project",
			Provenance: ProvenanceToolVerified,
		}); err != nil {
			t.Fatal(err)
		}
		hits, err := s.SearchPreviewsContext(ctx, "QuantumFluxAllocator deadlock fix", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
		if err != nil || len(hits) == 0 || hits[0].ID != strongID {
			t.Fatalf("expected strong BM25 agent_inferred ID %d at rank 1, got %+v err=%v", strongID, hits, err)
		}
	})

	t.Run("equal BM25 orders verified over user over unknown over inferred", func(t *testing.T) {
		ts := "2026-06-01 12:00:00"
		provs := []string{ProvenanceAgentInferred, ProvenanceUnknown, ProvenanceUserStated, ProvenanceToolVerified}
		idsByProv := map[string]int64{}
		for _, prov := range provs {
			id, err := s.AddObservation(AddObservationParams{
				SessionID:  "p3-rank",
				Type:       "decision",
				Title:      "Note rankprov99",
				Content:    "Identical payload containing rankprov99 token for ranking check.",
				Project:    "engram",
				Scope:      "project",
				Provenance: prov,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE observations SET created_at=?, updated_at=?, last_seen_at=? WHERE id=?`, ts, ts, ts, id); err != nil {
				t.Fatal(err)
			}
			idsByProv[prov] = id
		}
		full, err := s.SearchContext(ctx, "rankprov99", SearchOptions{Project: "engram", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		prev, err := s.SearchPreviewsContext(ctx, "rankprov99", SearchOptions{Project: "engram", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(full) != 4 || len(prev) != 4 {
			t.Fatalf("expected 4 hits, got full=%d prev=%d", len(full), len(prev))
		}
		for i := range full {
			if full[i].ID != prev[i].ID {
				t.Errorf("full vs preview mismatch at %d: full=%d prev=%d", i, full[i].ID, prev[i].ID)
			}
		}
		if prev[0].ID != idsByProv[ProvenanceToolVerified] {
			t.Errorf("rank 1 = %q (id=%d), want tool_verified (id=%d)", prev[0].Provenance, prev[0].ID, idsByProv[ProvenanceToolVerified])
		}
		if prev[3].ID != idsByProv[ProvenanceAgentInferred] {
			t.Errorf("rank 4 = %q (id=%d), want agent_inferred (id=%d)", prev[3].Provenance, prev[3].ID, idsByProv[ProvenanceAgentInferred])
		}
	})
}

func TestP3_ProvenanceCompactProjectionAndConcurrentRace(t *testing.T) {
	t.Run("compact projection all five values", func(t *testing.T) {
		for _, omitted := range []string{"", ProvenanceUnknown} {
			proj := CompactSearchProjection([]SearchPreviewResult{{
				ID: 1, SyncID: "obs-1", Type: "decision", Title: "T", Preview: "P", Scope: "project", Provenance: omitted,
			}}, nil)
			raw, err := json.Marshal(proj)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"provenance"`) {
				t.Errorf("provenance=%q must be omitted from compact projection: %s", omitted, raw)
			}
		}
		for _, present := range []string{ProvenanceToolVerified, ProvenanceUserStated, ProvenanceAgentInferred, ProvenancePassiveCapture} {
			proj := CompactSearchProjection([]SearchPreviewResult{{
				ID: 1, SyncID: "obs-1", Type: "decision", Title: "T", Preview: "P", Scope: "project", Provenance: present,
			}}, nil)
			if proj[0]["provenance"] != present {
				t.Errorf("compact projection provenance = %v, want %q", proj[0]["provenance"], present)
			}
		}
	})

	t.Run("concurrent save update search downgrade race", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("p3-race", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		seedID, err := s.AddObservation(AddObservationParams{
			SessionID:  "p3-race",
			Type:       "decision",
			Title:      "Race seed target",
			Content:    "Race seed content with provrace token.",
			Project:    "engram",
			Scope:      "project",
			Provenance: ProvenanceToolVerified,
		})
		if err != nil {
			t.Fatal(err)
		}
		seedObs, err := s.GetObservation(seedID)
		if err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for i := range 15 {
					prov := ValidProvenances[(worker+i)%len(ValidProvenances)]
					switch (worker + i) % 6 {
					case 0:
						_, _ = s.AddObservation(AddObservationParams{
							SessionID:  "p3-race",
							Type:       "discovery",
							Title:      fmt.Sprintf("Race obs %d-%d", worker, i),
							Content:    "Concurrent provrace observation payload.",
							Project:    "engram",
							Scope:      "project",
							Provenance: prov,
						})
					case 1:
						p := prov
						_, _ = s.UpdateObservation(seedID, UpdateObservationParams{Provenance: &p})
					case 2:
						_, _ = s.SearchContext(ctx, "provrace", SearchOptions{Project: "engram", Limit: 5})
					case 3:
						_, _ = s.SearchPreviewsContext(ctx, "provrace", SearchOptions{Project: "engram", Limit: 5})
					case 4:
						_ = s.ProvenanceDowngradeWarning(seedObs.SyncID, seedObs.SyncID)
					case 5:
						_, _ = s.PassiveCapture(PassiveCaptureParams{
							SessionID: "p3-race",
							Project:   "engram",
							Source:    "race",
							Content:   fmt.Sprintf("## Key Learnings:\n- Concurrent passive provrace learning %d %d", worker, i),
						})
					}
				}
			}(g)
		}
		wg.Wait()
	})
}
