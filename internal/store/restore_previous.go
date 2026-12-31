package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Sentinel errors returned by RestorePrevious so transports can map refusals cleanly.
var (
	// ErrRestoreSurvivorNotFound reports a missing, non-positive, or already soft-deleted survivor.
	ErrRestoreSurvivorNotFound = errors.New("restore survivor observation not found or already deleted")
	// ErrRestoreNotConsolidation reports a live observation with no consolidation provenance links.
	ErrRestoreNotConsolidation = errors.New("observation has no consolidation provenance to restore")
	// ErrRestoreSourceMissing reports a listed source that is missing (e.g. hard-deleted) or lacks a parent session.
	ErrRestoreSourceMissing = errors.New("restore source observation or parent session is missing")
	// ErrRestoreSourceNotSuperseded reports a source that is already live or superseded by a different observation.
	ErrRestoreSourceNotSuperseded = errors.New("restore source is not soft-deleted by this survivor")
	// ErrRestoreCrossProject reports a source whose canonical project differs from the survivor's project.
	ErrRestoreCrossProject = errors.New("restore sources span multiple projects")
	// ErrRestoreFingerprintMismatch refuses confirmation after state drift; the fresh plan is returned alongside.
	ErrRestoreFingerprintMismatch = errors.New("restore state changed since preview; re-plan required")
)

const restoreFingerprintVersion = "restore:v1"

// RestorePreviousParams configures preview (Confirm=false) or confirmed transactional rollback.
type RestorePreviousParams struct {
	SurvivorID      int64
	Confirm         bool
	Fingerprint     string
	ExpectedProject *string
}

// RestorePreviousPlan captures the resolved survivor, sources (ID ASC), canonical owner, and drift fingerprint.
type RestorePreviousPlan struct {
	Survivor    Observation
	Sources     []Observation
	Project     string
	Fingerprint string
}

// RestorePreviousResult carries the plan and, after confirmed execution, the rollback outcome.
type RestorePreviousResult struct {
	Plan                  *RestorePreviousPlan
	SoftDeletedSurvivorID int64
	RestoredSources       []Observation
}

// RestorePrevious atomically rolls back a consolidation survivor by soft-deleting
// the survivor and restoring its soft-deleted source observations in one transaction.
//
// Invariants preserved:
//   - SupersededBySyncID stays intact on restored rows as historical audit provenance
//     (matching TestProvenanceReceivingLifecycle and preventing peer divergence).
//   - sync_delete_tombstones rows are deactivated (active=0) without deleting rows or
//     lowering last_mutation_seq / last_remote_mutation_seq floors.
//   - Restored updated_at strictly advances past max(src.DeletedAt, src.UpdatedAt)
//     so local chunk replay (localObservationRestoreBlockedTx) and Import admit
//     restored rows even within the same second or under fractional-second skew.
func (s *Store) RestorePrevious(p RestorePreviousParams) (*RestorePreviousResult, error) {
	var expected *string
	if p.ExpectedProject != nil {
		owner, err := ValidateExpectedProject(*p.ExpectedProject)
		if err != nil {
			return nil, err
		}
		expected = &owner
	}
	if p.SurvivorID <= 0 {
		return nil, ErrRestoreSurvivorNotFound
	}

	if !p.Confirm {
		tx, err := s.db.Begin()
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		plan, err := s.buildRestorePreviousPlanTx(tx, p.SurvivorID)
		if err != nil {
			return nil, err
		}
		if expected != nil && plan.Project != *expected {
			return nil, ErrObservationProjectMismatch
		}
		return &RestorePreviousResult{Plan: plan}, nil
	}

	var out *RestorePreviousResult
	err := s.withTx(func(tx *sql.Tx) error {
		out = nil
		plan, err := s.buildRestorePreviousPlanTx(tx, p.SurvivorID)
		if err != nil {
			return err
		}
		if expected != nil && plan.Project != *expected {
			return ErrObservationProjectMismatch
		}
		if plan.Fingerprint != p.Fingerprint {
			out = &RestorePreviousResult{Plan: plan}
			return ErrRestoreFingerprintMismatch
		}
		restored, err := s.executeRestorePreviousTx(tx, plan)
		if err != nil {
			return err
		}
		out = &RestorePreviousResult{
			Plan:                  plan,
			SoftDeletedSurvivorID: plan.Survivor.ID,
			RestoredSources:       restored,
		}
		return nil
	})
	return out, err
}

func (s *Store) buildRestorePreviousPlanTx(tx *sql.Tx, survivorID int64) (*RestorePreviousPlan, error) {
	survivor, err := s.getObservationTx(tx, survivorID)
	if err == sql.ErrNoRows {
		return nil, ErrRestoreSurvivorNotFound
	}
	if err != nil {
		return nil, err
	}

	canonical, err := s.canonicalObservationProjectTx(tx, survivor)
	if err != nil {
		return nil, err
	}
	survivor.Project = nullableString(canonical)

	if survivor.SyncID == "" {
		return nil, ErrRestoreNotConsolidation
	}

	union := make(map[string]struct{})
	for _, sid := range consolidateSyncIDPattern.FindAllString(lastConsolidateProvenanceSection(survivor.Content), -1) {
		union[sid] = struct{}{}
	}
	rows, err := tx.Query(`SELECT ifnull(sync_id, '') FROM observations WHERE superseded_by_sync_id = ? ORDER BY id ASC`, survivor.SyncID)
	if err != nil {
		return nil, fmt.Errorf("restore previous: lookup superseded sources: %w", err)
	}
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("restore previous: scan superseded source: %w", err)
		}
		if sid != "" {
			union[sid] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("restore previous: iterate superseded sources: %w", err)
	}
	_ = rows.Close()
	if len(union) == 0 {
		return nil, ErrRestoreNotConsolidation
	}

	sources := make([]Observation, 0, len(union))
	for sid := range union {
		src, err := s.getObservationBySyncIDTx(tx, sid, true)
		if err == sql.ErrNoRows {
			return nil, ErrRestoreSourceMissing
		}
		if err != nil {
			return nil, err
		}
		if src.DeletedAt == nil || derefString(src.SupersededBySyncID) != survivor.SyncID {
			return nil, ErrRestoreSourceNotSuperseded
		}
		var sessionExists int
		if err := tx.QueryRow(`SELECT 1 FROM sessions WHERE id = ? LIMIT 1`, src.SessionID).Scan(&sessionExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrRestoreSourceMissing
			}
			return nil, fmt.Errorf("restore previous: verify parent session: %w", err)
		}
		srcProject, err := s.canonicalObservationProjectTx(tx, src)
		if err != nil {
			return nil, err
		}
		if srcProject != canonical {
			return nil, ErrRestoreCrossProject
		}
		src.Project = nullableString(srcProject)
		sources = append(sources, *src)
	}

	sort.Slice(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })

	fp, err := restoreFingerprint(*survivor, sources)
	if err != nil {
		return nil, err
	}
	return &RestorePreviousPlan{
		Survivor:    *survivor,
		Sources:     sources,
		Project:     canonical,
		Fingerprint: fp,
	}, nil
}

func lastConsolidateProvenanceSection(content string) string {
	idx := strings.LastIndex(content, consolidatedFromMarker)
	if idx < 0 {
		return ""
	}
	return content[idx+len(consolidatedFromMarker):]
}

func (s *Store) canonicalObservationProjectTx(tx *sql.Tx, obs *Observation) (string, error) {
	project := derefString(obs.Project)
	if project == "" {
		resolved, err := s.resolveSessionProjectTx(tx, obs.SessionID)
		if err != nil {
			return "", err
		}
		project = resolved
	}
	project, _ = NormalizeProject(project)
	if project == "" {
		return "", ErrProjectRequired
	}
	return project, nil
}

func restoreFingerprint(survivor Observation, sources []Observation) (string, error) {
	type snapshot struct {
		Observation
		Pinned bool `json:"pinned"`
	}
	ordered := make([]snapshot, len(sources))
	for i, src := range sources {
		ordered[i] = snapshot{Observation: src, Pinned: src.Pinned}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	payload, err := json.Marshal(struct {
		Version  string
		Survivor snapshot
		Sources  []snapshot
	}{
		Version:  restoreFingerprintVersion,
		Survivor: snapshot{Observation: survivor, Pinned: survivor.Pinned},
		Sources:  ordered,
	})
	if err != nil {
		return "", fmt.Errorf("encode restore fingerprint: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

func nextRestoreTimestamp(deletedAt, updatedAt, now string) string {
	nowT, nowErr := parseObservationTime(now)
	var floor time.Time
	hasFloor := false
	for _, raw := range []string{deletedAt, updatedAt} {
		t, err := parseObservationTime(raw)
		if err != nil {
			continue
		}
		if !hasFloor || t.After(floor) {
			floor = t
			hasFloor = true
		}
	}
	if hasFloor && nowErr == nil && !nowT.After(floor) {
		return floor.Add(time.Nanosecond).UTC().Format("2006-01-02 15:04:05.000000000")
	}
	return now
}

func (s *Store) executeRestorePreviousTx(tx *sql.Tx, plan *RestorePreviousPlan) ([]Observation, error) {
	enrolled, err := isProjectEnrolledTx(tx, plan.Project)
	if err != nil {
		return nil, err
	}

	now := Now()
	deletedAt := now
	res, err := s.execHook(tx,
		`UPDATE observations
		 SET deleted_at = ?,
		     updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		deletedAt, deletedAt, plan.Survivor.ID,
	)
	if err != nil {
		return nil, err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if affected != 1 {
		return nil, ErrRestoreSurvivorNotFound
	}
	if !enrolled {
		changed, err := s.supersedeDeletedEntityMutationTx(tx, SyncEntityObservation, plan.Survivor.SyncID, plan.Project)
		if err != nil {
			return nil, fmt.Errorf("supersede survivor mutation: %w", err)
		}
		if err := s.refreshSupersededProjectLifecycleTx(tx, plan.Project, changed); err != nil {
			return nil, err
		}
	} else {
		if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, plan.Survivor.SyncID, SyncOpDelete, syncObservationPayload{
			SyncID:    plan.Survivor.SyncID,
			SessionID: plan.Survivor.SessionID,
			Project:   plan.Survivor.Project,
			Deleted:   true,
			DeletedAt: &deletedAt,
		}); err != nil {
			return nil, err
		}
	}

	restoredSources := make([]Observation, 0, len(plan.Sources))
	for i := range plan.Sources {
		src := plan.Sources[i]
		restoredAt := nextRestoreTimestamp(derefString(src.DeletedAt), src.UpdatedAt, now)
		res, err := s.execHook(tx,
			`UPDATE observations
			 SET deleted_at = NULL,
			     revision_count = revision_count + 1,
			     updated_at = ?
			 WHERE id = ? AND deleted_at IS NOT NULL`,
			restoredAt, src.ID,
		)
		if err != nil {
			return nil, err
		}
		if affected, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if affected != 1 {
			return nil, ErrRestoreSourceNotSuperseded
		}
		if err := s.clearSyncDeleteTombstoneForUpsertTx(tx, SyncEntityObservation, src.SyncID); err != nil {
			return nil, err
		}
		restored, err := s.getObservationTx(tx, src.ID)
		if err != nil {
			return nil, err
		}
		restored.Project = nullableString(plan.Project)
		if enrolled {
			if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, restored.SyncID, SyncOpUpsert, observationPayloadFromObservation(restored)); err != nil {
				return nil, err
			}
		}
		restoredSources = append(restoredSources, *restored)
	}
	return restoredSources, nil
}
