package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func newRestoreTestStore(t *testing.T) *Store {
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

func seedConsolidatedPair(t *testing.T, enrolled bool) (s *Store, srcIDs []int64, srcSyncIDs []string, survivor *Observation) {
	t.Helper()
	s = newRestoreTestStore(t)
	if err := s.CreateSession("ses-r", "proj-r", "/tmp/r"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if enrolled {
		if err := s.EnrollProject("proj-r"); err != nil {
			t.Fatalf("EnrollProject: %v", err)
		}
	}
	idA, err := s.AddObservation(AddObservationParams{
		SessionID: "ses-r", Project: "proj-r", Scope: "project", Type: "decision",
		Title: "Alpha choice", Content: "alphaunique detail from source one",
	})
	if err != nil {
		t.Fatal(err)
	}
	idB, err := s.AddObservation(AddObservationParams{
		SessionID: "ses-r", Project: "proj-r", Scope: "project", Type: "decision",
		Title: "Beta choice", Content: "betaunique detail from source two",
	})
	if err != nil {
		t.Fatal(err)
	}
	obsA, err := s.GetObservation(idA)
	if err != nil {
		t.Fatal(err)
	}
	obsB, err := s.GetObservation(idB)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := s.ConsolidateObservations(ConsolidateParams{
		IDs: []int64{idA, idB},
		Overrides: ConsolidateOverrides{
			Title:   "Merged survivor",
			Content: "survivorunique merged summary",
		},
	})
	if err != nil {
		t.Fatalf("consolidate preview: %v", err)
	}
	res, err := s.ConsolidateObservations(ConsolidateParams{
		IDs:         []int64{idA, idB},
		Overrides:   ConsolidateOverrides{Title: "Merged survivor", Content: "survivorunique merged summary"},
		Confirm:     true,
		Fingerprint: preview.Plan.Fingerprint,
	})
	if err != nil {
		t.Fatalf("consolidate confirm: %v", err)
	}
	return s, []int64{idA, idB}, []string{obsA.SyncID, obsB.SyncID}, res.Survivor
}

func snapshotStoreJSON(t *testing.T, s *Store) string {
	t.Helper()
	data, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	data.ExportedAt = ""
	muts, err := s.ListPendingSyncMutations(DefaultSyncTargetKey, 1000)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]any{data, muts})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRestorePrevious_PreviewNoWritesAndConfirm(t *testing.T) {
	s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
	beforeSnap := snapshotStoreJSON(t, s)

	// Record old deleted_at and revision_count on both sources.
	oldDeleted := make(map[int64]string)
	oldRev := make(map[int64]int)
	for _, id := range srcIDs {
		var del, upd string
		var rev int
		if err := s.db.QueryRow(`SELECT deleted_at, updated_at, revision_count FROM observations WHERE id = ?`, id).Scan(&del, &upd, &rev); err != nil {
			t.Fatal(err)
		}
		oldDeleted[id] = del
		oldRev[id] = rev
	}

	preview, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.SoftDeletedSurvivorID != 0 || len(preview.RestoredSources) != 0 {
		t.Fatalf("preview mutated fields: %+v", preview)
	}
	if preview.Plan == nil || len(preview.Plan.Sources) != 2 || preview.Plan.Fingerprint == "" {
		t.Fatalf("unexpected preview plan: %+v", preview.Plan)
	}
	if preview.Plan.Sources[0].ID != srcIDs[0] || preview.Plan.Sources[1].ID != srcIDs[1] {
		t.Fatalf("plan sources not sorted ID ASC: %+v", preview.Plan.Sources)
	}
	if afterSnap := snapshotStoreJSON(t, s); afterSnap != beforeSnap {
		t.Fatal("preview performed writes")
	}

	owner := "proj-r"
	confirmed, err := s.RestorePrevious(RestorePreviousParams{
		SurvivorID:      survivor.ID,
		Confirm:         true,
		Fingerprint:     preview.Plan.Fingerprint,
		ExpectedProject: &owner,
	})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if confirmed.SoftDeletedSurvivorID != survivor.ID || len(confirmed.RestoredSources) != 2 {
		t.Fatalf("unexpected confirm result: %+v", confirmed)
	}

	// Survivor must be soft-deleted.
	var survDel sql.NullString
	if err := s.db.QueryRow(`SELECT deleted_at FROM observations WHERE id = ?`, survivor.ID).Scan(&survDel); err != nil || !survDel.Valid {
		t.Fatalf("survivor deleted_at = %+v err=%v, want non-null", survDel, err)
	}

	// Sources must be live, revision incremented, updated_at > old deleted_at, and superseded_by_sync_id preserved.
	for _, id := range srcIDs {
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatalf("GetObservation(%d): %v", id, err)
		}
		if obs.DeletedAt != nil {
			t.Errorf("source %d still deleted: %v", id, *obs.DeletedAt)
		}
		if obs.RevisionCount != oldRev[id]+1 {
			t.Errorf("source %d revision_count = %d, want %d", id, obs.RevisionCount, oldRev[id]+1)
		}
		if derefString(obs.SupersededBySyncID) != survivor.SyncID {
			t.Errorf("source %d superseded_by_sync_id = %q, want preserved %q", id, derefString(obs.SupersededBySyncID), survivor.SyncID)
		}
		if normalizeComparableTimestamp(obs.UpdatedAt) <= normalizeComparableTimestamp(oldDeleted[id]) {
			t.Errorf("source %d updated_at %q not > old deleted_at %q", id, obs.UpdatedAt, oldDeleted[id])
		}
	}

	// FTS search immediately reflects restored state.
	ctx := context.Background()
	for _, term := range []string{"alphaunique", "betaunique"} {
		hits, err := s.SearchContext(ctx, term, SearchOptions{Project: "proj-r", Limit: 5})
		if err != nil || len(hits) != 1 {
			t.Errorf("search %q got len=%d err=%v, want 1", term, len(hits), err)
		}
	}
	if hits, err := s.SearchContext(ctx, "survivorunique", SearchOptions{Project: "proj-r", Limit: 5}); err != nil || len(hits) != 0 {
		t.Errorf("search survivorunique got len=%d err=%v, want 0", len(hits), err)
	}
}

func TestRestorePrevious_FingerprintDriftRefusal(t *testing.T) {
	s, _, _, survivor := seedConsolidatedPair(t, true)
	preview, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Mutate survivor title before confirm.
	drifted := "Drifted title"
	if _, err := s.UpdateObservation(survivor.ID, UpdateObservationParams{Title: &drifted}); err != nil {
		t.Fatal(err)
	}
	beforeSnap := snapshotStoreJSON(t, s)

	res, err := s.RestorePrevious(RestorePreviousParams{
		SurvivorID:  survivor.ID,
		Confirm:     true,
		Fingerprint: preview.Plan.Fingerprint,
	})
	if !errors.Is(err, ErrRestoreFingerprintMismatch) {
		t.Fatalf("err = %v, want ErrRestoreFingerprintMismatch", err)
	}
	if res == nil || res.Plan == nil || res.Plan.Fingerprint == "" || res.Plan.Fingerprint == preview.Plan.Fingerprint {
		t.Fatalf("expected fresh replacement plan, got %+v", res)
	}
	if snapshotStoreJSON(t, s) != beforeSnap {
		t.Fatal("drift refusal mutated store")
	}
}

func TestRestorePrevious_ZeroWriteRefusals(t *testing.T) {
	t.Run("missing and invalid survivor id", func(t *testing.T) {
		s := newRestoreTestStore(t)
		for _, id := range []int64{0, -5, 9999} {
			if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: id}); !errors.Is(err, ErrRestoreSurvivorNotFound) {
				t.Errorf("id=%d err=%v, want ErrRestoreSurvivorNotFound", id, err)
			}
		}
	})

	t.Run("non-consolidation observation", func(t *testing.T) {
		s := newRestoreTestStore(t)
		if err := s.CreateSession("s1", "p1", ""); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{SessionID: "s1", Project: "p1", Type: "note", Title: "plain", Content: "plain content"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: id}); !errors.Is(err, ErrRestoreNotConsolidation) {
			t.Fatalf("err=%v, want ErrRestoreNotConsolidation", err)
		}
	})

	t.Run("hard-deleted source", func(t *testing.T) {
		s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
		if err := s.DeleteObservation(srcIDs[0], true); err != nil {
			t.Fatal(err)
		}
		before := snapshotStoreJSON(t, s)
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreSourceMissing) {
			t.Fatalf("err=%v, want ErrRestoreSourceMissing", err)
		}
		if snapshotStoreJSON(t, s) != before {
			t.Fatal("refusal mutated store")
		}
	})

	t.Run("already-live source", func(t *testing.T) {
		s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
		if _, err := s.db.Exec(`UPDATE observations SET deleted_at = NULL WHERE id = ?`, srcIDs[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreSourceNotSuperseded) {
			t.Fatalf("err=%v, want ErrRestoreSourceNotSuperseded", err)
		}
	})

	t.Run("re-consolidated source", func(t *testing.T) {
		s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
		if _, err := s.db.Exec(`UPDATE observations SET superseded_by_sync_id = 'obs-other-survivor' WHERE id = ?`, srcIDs[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreSourceNotSuperseded) {
			t.Fatalf("err=%v, want ErrRestoreSourceNotSuperseded", err)
		}
	})

	t.Run("missing parent session", func(t *testing.T) {
		s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
		if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF; UPDATE observations SET session_id = 'ghost-sess' WHERE id = ?; PRAGMA foreign_keys = ON;`, srcIDs[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreSourceMissing) {
			t.Fatalf("err=%v, want ErrRestoreSourceMissing", err)
		}
	})

	t.Run("cross-project mismatch", func(t *testing.T) {
		s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
		if _, err := s.db.Exec(`UPDATE observations SET project = 'other-proj' WHERE id = ?`, srcIDs[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreCrossProject) {
			t.Fatalf("err=%v, want ErrRestoreCrossProject", err)
		}
	})

	t.Run("expected_project validation and mismatch", func(t *testing.T) {
		s, _, _, survivor := seedConsolidatedPair(t, true)
		blank := "   "
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, ExpectedProject: &blank}); !errors.Is(err, ErrExpectedProjectRequired) {
			t.Fatalf("blank err=%v, want ErrExpectedProjectRequired", err)
		}
		wrong := "wrong-proj"
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, ExpectedProject: &wrong}); !errors.Is(err, ErrObservationProjectMismatch) {
			t.Fatalf("wrong err=%v, want ErrObservationProjectMismatch", err)
		}
	})

	t.Run("double rollback refused", func(t *testing.T) {
		s, _, _, survivor := seedConsolidatedPair(t, true)
		p, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, Confirm: true, Fingerprint: p.Plan.Fingerprint}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID}); !errors.Is(err, ErrRestoreSurvivorNotFound) {
			t.Fatalf("second rollback err=%v, want ErrRestoreSurvivorNotFound", err)
		}
	})
}

func TestRestorePrevious_ChainedTwoLevelAndReconsolidate(t *testing.T) {
	s, abIDs, _, obsC := seedConsolidatedPair(t, true)
	idE, err := s.AddObservation(AddObservationParams{
		SessionID: "ses-r", Project: "proj-r", Scope: "project", Type: "decision",
		Title: "Gamma choice", Content: "gammaunique detail",
	})
	if err != nil {
		t.Fatal(err)
	}
	pD, err := s.ConsolidateObservations(ConsolidateParams{IDs: []int64{obsC.ID, idE}})
	if err != nil {
		t.Fatal(err)
	}
	resD, err := s.ConsolidateObservations(ConsolidateParams{IDs: []int64{obsC.ID, idE}, Confirm: true, Fingerprint: pD.Plan.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	obsD := resD.Survivor

	// Roll back D -> restores only C and E; A and B stay deleted.
	rpD, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: obsD.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: obsD.ID, Confirm: true, Fingerprint: rpD.Plan.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetObservation(obsC.ID); err != nil {
		t.Fatalf("C should be live: %v", err)
	}
	if _, err := s.GetObservation(idE); err != nil {
		t.Fatalf("E should be live: %v", err)
	}
	for _, id := range abIDs {
		if _, err := s.GetObservation(id); err == nil {
			t.Fatalf("source %d should still be deleted after rolling back D", id)
		}
	}

	// Roll back C -> restores A and B.
	rpC, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: obsC.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: obsC.ID, Confirm: true, Fingerprint: rpC.Plan.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	for _, id := range abIDs {
		if _, err := s.GetObservation(id); err != nil {
			t.Fatalf("source %d should be live after rolling back C: %v", id, err)
		}
	}

	// Re-consolidate [A, B] -> C2 succeeds and updates superseded_by_sync_id.
	pC2, err := s.ConsolidateObservations(ConsolidateParams{IDs: abIDs})
	if err != nil {
		t.Fatal(err)
	}
	resC2, err := s.ConsolidateObservations(ConsolidateParams{IDs: abIDs, Confirm: true, Fingerprint: pC2.Plan.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range abIDs {
		var sup string
		if err := s.db.QueryRow(`SELECT superseded_by_sync_id FROM observations WHERE id = ?`, id).Scan(&sup); err != nil {
			t.Fatal(err)
		}
		if sup != resC2.Survivor.SyncID {
			t.Fatalf("source %d superseded_by_sync_id = %q, want %q", id, sup, resC2.Survivor.SyncID)
		}
	}
}

func TestRestorePrevious_TwoStoreCloudSyncAndTombstoneConvergence(t *testing.T) {
	storeA, srcIDs, srcSyncIDs, survivor := seedConsolidatedPair(t, true)
	storeB := newRestoreTestStore(t)
	if err := storeB.CreateSession("ses-r", "proj-r", "/tmp/r"); err != nil {
		t.Fatal(err)
	}

	// Push all mutations produced so far on storeA (creates, survivor upsert, source deletes) to storeB.
	initialMuts, err := storeA.ListPendingSyncMutations(DefaultSyncTargetKey, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var maxFloorBefore int64
	for _, m := range initialMuts {
		if m.Seq > maxFloorBefore {
			maxFloorBefore = m.Seq
		}
		if err := storeB.ApplyPulledMutation(DefaultSyncTargetKey, m); err != nil {
			t.Fatalf("storeB apply initial seq=%d %s/%s: %v", m.Seq, m.Entity, m.Op, err)
		}
	}

	// Verify storeB recorded active tombstones with remote floors for sources.
	for _, sid := range srcSyncIDs {
		var active int
		var floor sql.NullInt64
		if err := storeB.db.QueryRow(`SELECT active, last_remote_mutation_seq FROM sync_delete_tombstones WHERE entity = 'observation' AND entity_key = ?`, sid).Scan(&active, &floor); err != nil {
			t.Fatalf("storeB tombstone %s: %v", sid, err)
		}
		if active != 1 || !floor.Valid {
			t.Fatalf("storeB tombstone %s active=%d floor=%+v, want active=1 with floor", sid, active, floor)
		}
	}

	// Record storeB floors before restore.
	floorsBefore := make(map[string]int64)
	for _, sid := range srcSyncIDs {
		var floor int64
		if err := storeB.db.QueryRow(`SELECT last_remote_mutation_seq FROM sync_delete_tombstones WHERE entity = 'observation' AND entity_key = ?`, sid).Scan(&floor); err != nil {
			t.Fatal(err)
		}
		floorsBefore[sid] = floor
	}

	// Roll back on storeA.
	rp, err := storeA.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, Confirm: true, Fingerprint: rp.Plan.Fingerprint}); err != nil {
		t.Fatal(err)
	}

	// Push only new rollback mutations to storeB.
	allMuts, err := storeA.ListPendingSyncMutations(DefaultSyncTargetKey, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var restoreMuts []SyncMutation
	for _, m := range allMuts {
		if m.Seq > maxFloorBefore {
			restoreMuts = append(restoreMuts, m)
			if err := storeB.ApplyPulledMutation(DefaultSyncTargetKey, m); err != nil {
				t.Fatalf("storeB apply restore seq=%d %s/%s: %v", m.Seq, m.Entity, m.Op, err)
			}
		}
	}
	if len(restoreMuts) != 3 {
		t.Fatalf("expected 3 restore mutations (1 delete survivor + 2 upsert sources), got %d", len(restoreMuts))
	}
	if restoreMuts[0].Op != SyncOpDelete || restoreMuts[0].EntityKey != survivor.SyncID {
		t.Fatalf("first restore mutation = %+v, want delete survivor %s", restoreMuts[0], survivor.SyncID)
	}

	// Store B tombstone floors must be preserved and active flipped to 0; stale low-seq upsert remains blocked.
	for _, sid := range srcSyncIDs {
		var active int
		var floor int64
		if err := storeB.db.QueryRow(`SELECT active, last_remote_mutation_seq FROM sync_delete_tombstones WHERE entity = 'observation' AND entity_key = ?`, sid).Scan(&active, &floor); err != nil {
			t.Fatalf("storeB post-restore tombstone %s: %v", sid, err)
		}
		if active != 0 {
			t.Errorf("storeB tombstone %s active = %d, want 0", sid, active)
		}
		if floor < floorsBefore[sid] {
			t.Errorf("storeB tombstone %s floor lowered: %d < %d", sid, floor, floorsBefore[sid])
		}
		tx, err := storeB.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		blocked, bErr := storeB.cloudUpsertBlockedByTombstoneTx(tx, DefaultSyncTargetKey, SyncEntityObservation, sid, floor-1)
		_ = tx.Rollback()
		if bErr != nil || !blocked {
			t.Errorf("stale upsert for %s (seq=%d) blocked=%v err=%v, want true", sid, floor-1, blocked, bErr)
		}
	}

	// Export parity between storeA and storeB (keyed by SyncID, ignoring local ID & ExportedAt).
	expA, err := storeA.Export()
	if err != nil {
		t.Fatal(err)
	}
	expB, err := storeB.Export()
	if err != nil {
		t.Fatal(err)
	}
	obsMap := func(obs []Observation) map[string][]any {
		m := make(map[string][]any, len(obs))
		for _, o := range obs {
			m[o.SyncID] = []any{o.Title, o.Content, o.RevisionCount, o.DeletedAt == nil, derefString(o.SupersededBySyncID)}
		}
		return m
	}
	if !reflect.DeepEqual(obsMap(expA.Observations), obsMap(expB.Observations)) {
		t.Fatalf("storeA/storeB diverged:\nA=%+v\nB=%+v", obsMap(expA.Observations), obsMap(expB.Observations))
	}

	// Export -> Import into fresh storeC (backup round-trip parity check).
	storeC := newRestoreTestStore(t)
	if _, err := storeC.Import(expA); err != nil {
		t.Fatalf("storeC.Import: %v", err)
	}
	for _, sid := range srcSyncIDs {
		var del sql.NullString
		if err := storeC.db.QueryRow(`SELECT deleted_at FROM observations WHERE sync_id = ?`, sid).Scan(&del); err != nil || del.Valid {
			t.Fatalf("storeC source %s live check failed: deleted_at=%+v err=%v", sid, del, err)
		}
	}
	_ = srcIDs
}

func TestRestorePrevious_LocalChunkRestoreSameSecondAndFutureFractional(t *testing.T) {
	// Direct edge cases for nextRestoreTimestamp.
	const base = "2026-12-30 20:00:00.500000000"
	if got := nextRestoreTimestamp(base, base, base); got != "2026-12-30 20:00:00.500000001" {
		t.Errorf("same-ns nextRestoreTimestamp = %q, want .500000001", got)
	}
	if got := nextRestoreTimestamp("2026-12-30 20:00:00.999999999", "", "2026-12-30 20:00:00.100000000"); got != "2026-12-30 20:00:01.000000000" {
		t.Errorf("sub-second rollover nextRestoreTimestamp = %q, want 20:00:01.000000000", got)
	}
	if got := nextRestoreTimestamp("2026-12-30 20:00:00.100000000", "2026-12-30 20:00:05.000000000", "2026-12-30 20:00:02.000000000"); got != "2026-12-30 20:00:05.000000001" {
		t.Errorf("skewed updated_at nextRestoreTimestamp = %q, want 20:00:05.000000001", got)
	}

	// End-to-end non-cloud chunk replay through localObservationRestoreBlockedTx.
	storeA, srcIDs, srcSyncIDs, survivor := seedConsolidatedPair(t, true)
	storeB := newRestoreTestStore(t)
	if err := storeB.CreateSession("ses-r", "proj-r", "/tmp/r"); err != nil {
		t.Fatal(err)
	}

	// Seed soft-deleted source in storeB with a future fractional deleted_at (.999999999).
	futureDel := "2099-01-01 00:00:00.999999999"
	if _, err := storeA.db.Exec(`UPDATE observations SET deleted_at = ?, updated_at = ? WHERE id = ?`, futureDel, futureDel, srcIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := storeB.db.Exec(
		`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope, created_at, updated_at, deleted_at, superseded_by_sync_id)
		 VALUES (?, 'ses-r', 'decision', 'Alpha choice', 'old', 'proj-r', 'project', '2026-01-01 00:00:00', ?, ?, ?)`,
		srcSyncIDs[0], futureDel, futureDel, survivor.SyncID,
	); err != nil {
		t.Fatal(err)
	}

	rp, err := storeA.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatal(err)
	}
	res, err := storeA.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, Confirm: true, Fingerprint: rp.Plan.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	var restoredSrc Observation
	for _, o := range res.RestoredSources {
		if o.SyncID == srcSyncIDs[0] {
			restoredSrc = o
		}
	}
	if restoredSrc.UpdatedAt != "2099-01-01 00:00:01.000000000" {
		t.Fatalf("restored updated_at = %q, want 2099-01-01 00:00:01.000000000", restoredSrc.UpdatedAt)
	}
	payloadBytes, err := json.Marshal(observationPayloadFromObservation(&restoredSrc))
	if err != nil {
		t.Fatal(err)
	}
	err = storeB.withTx(func(tx *sql.Tx) error {
		return storeB.applyPulledMutationForDomainTx(tx, SyncMutation{
			Seq:       10,
			Entity:    SyncEntityObservation,
			EntityKey: restoredSrc.SyncID,
			Project:   "proj-r",
			Op:        SyncOpUpsert,
			Payload:   string(payloadBytes),
		}, false, "local", pulledSessionDirectoryAdmission(0))
	})
	if err != nil {
		t.Fatalf("local chunk replay failed: %v", err)
	}
	var del sql.NullString
	if err := storeB.db.QueryRow(`SELECT deleted_at FROM observations WHERE sync_id = ?`, restoredSrc.SyncID).Scan(&del); err != nil || del.Valid {
		t.Fatalf("storeB source %s not restored by local chunk replay: deleted_at=%+v err=%v", restoredSrc.SyncID, del, err)
	}
}

func TestRestorePrevious_UnenrolledSupersedesPendingWithoutCloudJournal(t *testing.T) {
	// Enroll -> consolidate (creates pending survivor upsert) -> unenroll -> restore.
	s, _, _, survivor := seedConsolidatedPair(t, true)
	var beforeDisp string
	if err := s.db.QueryRow(`SELECT disposition FROM sync_mutations WHERE entity = 'observation' AND entity_key = ? AND op = 'upsert' ORDER BY seq DESC LIMIT 1`, survivor.SyncID).Scan(&beforeDisp); err != nil {
		t.Fatalf("find pending survivor upsert: %v", err)
	}
	if beforeDisp != "pending" {
		t.Fatalf("survivor upsert disposition before unenroll = %q, want pending", beforeDisp)
	}
	if err := s.UnenrollProject("proj-r"); err != nil {
		t.Fatalf("UnenrollProject: %v", err)
	}
	beforeMut := countAllSyncMutations(t, s)

	rp, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID, Confirm: true, Fingerprint: rp.Plan.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	if afterMut := countAllSyncMutations(t, s); afterMut != beforeMut {
		t.Fatalf("unenrolled rollback added sync mutations: before=%d after=%d", beforeMut, afterMut)
	}
	var afterDisp string
	if err := s.db.QueryRow(`SELECT disposition FROM sync_mutations WHERE entity = 'observation' AND entity_key = ? AND op = 'upsert' ORDER BY seq DESC LIMIT 1`, survivor.SyncID).Scan(&afterDisp); err != nil {
		t.Fatalf("check survivor upsert disposition: %v", err)
	}
	if afterDisp != "superseded" {
		t.Fatalf("survivor upsert disposition after unenrolled restore = %q, want superseded", afterDisp)
	}
}

func TestRestorePrevious_AtomicityFaultInjection(t *testing.T) {
	s, srcIDs, _, survivor := seedConsolidatedPair(t, true)
	rp, err := s.RestorePrevious(RestorePreviousParams{SurvivorID: survivor.ID})
	if err != nil {
		t.Fatal(err)
	}
	beforeSnap := snapshotStoreJSON(t, s)

	origExec := s.hooks.exec
	restoreUpdates := 0
	s.hooks.exec = func(ex execer, query string, args ...any) (sql.Result, error) {
		if strings.Contains(query, "SET deleted_at = NULL") {
			restoreUpdates++
			if restoreUpdates == 2 {
				return nil, errors.New("injected failure on second source")
			}
		}
		return origExec(ex, query, args...)
	}
	t.Cleanup(func() { s.hooks.exec = origExec })

	_, err = s.RestorePrevious(RestorePreviousParams{
		SurvivorID:  survivor.ID,
		Confirm:     true,
		Fingerprint: rp.Plan.Fingerprint,
	})
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("expected injected error, got %v", err)
	}

	// Survivor must still be live and both sources still deleted.
	if _, err := s.GetObservation(survivor.ID); err != nil {
		t.Fatalf("survivor lost after rollback failure: %v", err)
	}
	for _, id := range srcIDs {
		if _, err := s.GetObservation(id); err == nil {
			t.Fatalf("source %d unexpectedly restored after failed tx", id)
		}
	}
	if afterSnap := snapshotStoreJSON(t, s); afterSnap != beforeSnap {
		t.Fatal("failed transaction left partial state or journal mutations")
	}
}
