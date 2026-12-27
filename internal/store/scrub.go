package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
)

const secretEgressBlockedReason = "secret_egress_blocked"

// ScrubOptions configures local secret scanning and remediation.
type ScrubOptions struct {
	Project          string
	Apply            bool
	DropUnredactable bool
}

// ScrubUnredactableItem identifies a record whose secret could not be safely
// redacted in place (for example, encoded material or failed second-pass scan).
// It never contains raw secret values.
type ScrubUnredactableItem struct {
	Entity    string   `json:"entity"`
	ID        string   `json:"id"`
	Detectors []string `json:"detectors"`
}

// ScrubReport summarizes a dry-run or applied local secret scrub.
// It never contains raw secret values.
type ScrubReport struct {
	Applied              bool                    `json:"applied"`
	Project              string                  `json:"project,omitempty"`
	ScannedObservations  int                     `json:"scanned_observations"`
	ScannedVersions      int                     `json:"scanned_versions"`
	ScannedSessions      int                     `json:"scanned_sessions"`
	ScannedPrompts       int                     `json:"scanned_prompts"`
	ScannedRelations     int                     `json:"scanned_relations"`
	ScannedMutations     int                     `json:"scanned_mutations"`
	ScannedDeferred      int                     `json:"scanned_deferred"`
	RedactedObservations int                     `json:"redacted_observations"`
	RedactedVersions     int                     `json:"redacted_versions"`
	RedactedSessions     int                     `json:"redacted_sessions"`
	RedactedPrompts      int                     `json:"redacted_prompts"`
	RedactedRelations    int                     `json:"redacted_relations"`
	RedactedMutations    int                     `json:"redacted_mutations"`
	RedactedDeferred     int                     `json:"redacted_deferred"`
	DroppedUnredactable  int                     `json:"dropped_unredactable"`
	Unredactable         []ScrubUnredactableItem `json:"unredactable,omitempty"`
	Detectors            []string                `json:"detectors,omitempty"`
	Vacuumed             bool                    `json:"vacuumed"`
}

func (r ScrubReport) totalChangedOrDropped() int {
	return r.RedactedObservations +
		r.RedactedVersions +
		r.RedactedSessions +
		r.RedactedPrompts +
		r.RedactedRelations +
		r.RedactedMutations +
		r.RedactedDeferred +
		r.DroppedUnredactable
}

type sqlQueryExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ScrubSecrets scans local SQLite records for secrets using scanner and, when
// opts.Apply is true, redacts plaintext findings in place, rebuilds FTS5
// indexes, clears stale secret_egress_blocked sync state, and runs WAL
// checkpoint + VACUUM to purge residual bytes from disk.
//
// Any nil scanner or scan error fails closed without committing partial edits.
func (s *Store) ScrubSecrets(ctx context.Context, scanner secrets.Scanner, opts ScrubOptions) (ScrubReport, error) {
	if scanner == nil {
		return ScrubReport{}, errors.New("secret scanner is nil")
	}
	if err := ctx.Err(); err != nil {
		return ScrubReport{}, err
	}

	normProject := ""
	if strings.TrimSpace(opts.Project) != "" {
		normProject, _ = NormalizeProject(opts.Project)
	}

	if !opts.Apply {
		return s.runScrubPass(ctx, s.db, scanner, opts, normProject)
	}

	var report ScrubReport
	err := s.withTx(func(tx *sql.Tx) error {
		// Reset report on each retry attempt so SQLITE_BUSY retries never double-count.
		report = ScrubReport{}
		passReport, passErr := s.runScrubPass(ctx, tx, scanner, opts, normProject)
		if passErr != nil {
			return passErr
		}
		report = passReport
		return nil
	})
	if err != nil {
		return ScrubReport{}, err
	}

	if report.totalChangedOrDropped() > 0 {
		// Purge WAL frames and unallocated page slack so raw secret bytes do not survive on disk.
		if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return report, fmt.Errorf("scrub wal checkpoint (pre-vacuum): %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return report, fmt.Errorf("scrub vacuum: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return report, fmt.Errorf("scrub wal checkpoint (post-vacuum): %w", err)
		}
		report.Vacuumed = true
	}

	return report, nil
}

func (s *Store) runScrubPass(ctx context.Context, q sqlQueryExecutor, scanner secrets.Scanner, opts ScrubOptions, normProject string) (ScrubReport, error) {
	report := ScrubReport{
		Applied: opts.Apply,
		Project: normProject,
	}
	detectors := make(map[string]struct{})
	addDetectors := func(names []string) {
		for _, n := range names {
			if n != "" {
				detectors[n] = struct{}{}
			}
		}
	}
	addUnredactable := func(entity, id string, dets []string) {
		sort.Strings(dets)
		report.Unredactable = append(report.Unredactable, ScrubUnredactableItem{
			Entity:    entity,
			ID:        id,
			Detectors: dets,
		})
	}

	// 1. memory_relations — scan before observations delete so project EXISTS still matches.
	if err := scrubRelations(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 2. observations — all physical rows including soft-deleted and expired.
	if err := scrubObservations(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 3. observation_versions — rows cascade-deleted in step 2 are naturally skipped.
	if err := scrubObservationVersions(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 4. sessions — only summary is scrubbed; session rows are never deleted to preserve FKs.
	if err := scrubSessions(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 5. user_prompts
	if err := scrubPrompts(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 6. sync_mutations — all non-delete rows (including acked) so zero secret bytes remain locally.
	if err := scrubMutations(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 7. sync_apply_deferred
	if err := scrubDeferred(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	if opts.Apply && report.totalChangedOrDropped() > 0 {
		// Rebuild FTS5 indexes to purge old trigram segments containing secret substrings.
		if _, err := q.ExecContext(ctx, `INSERT INTO observations_fts(observations_fts) VALUES('rebuild')`); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub rebuild observations_fts: %w", err)
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO prompts_fts(prompts_fts) VALUES('rebuild')`); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub rebuild prompts_fts: %w", err)
		}

		if len(report.Unredactable) == 0 {
			if normProject != "" {
				if _, err := q.ExecContext(ctx,
					`UPDATE sync_state
					 SET lifecycle = 'pending', reason_code = NULL, reason_message = NULL, updated_at = datetime('now')
					 WHERE reason_code = ? AND (target_key = 'cloud' OR LOWER(target_key) = LOWER('cloud:' || ?))`,
					secretEgressBlockedReason, normProject,
				); err != nil {
					return ScrubReport{}, fmt.Errorf("scrub clear sync_state: %w", err)
				}
			} else {
				if _, err := q.ExecContext(ctx,
					`UPDATE sync_state
					 SET lifecycle = 'pending', reason_code = NULL, reason_message = NULL, updated_at = datetime('now')
					 WHERE reason_code = ?`,
					secretEgressBlockedReason,
				); err != nil {
					return ScrubReport{}, fmt.Errorf("scrub clear sync_state: %w", err)
				}
			}
		}
	}

	if len(detectors) > 0 {
		report.Detectors = make([]string, 0, len(detectors))
		for d := range detectors {
			report.Detectors = append(report.Detectors, d)
		}
		sort.Strings(report.Detectors)
	}
	return report, nil
}

func scrubObservations(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT id, title, content FROM observations`
	var args []any
	if normProject != "" {
		query += ` WHERE LOWER(COALESCE(project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query observations: %w", err)
	}
	type obsRow struct {
		id      int64
		title   string
		content string
	}
	var items []obsRow
	for rows.Next() {
		var r obsRow
		if err := rows.Scan(&r.id, &r.title, &r.content); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan observation: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate observations: %w", err)
	}
	_ = rows.Close()

	report.ScannedObservations = len(items)
	for _, r := range items {
		titleRes, err := secrets.Redact(ctx, scanner, r.title)
		if err != nil {
			return fmt.Errorf("scrub observation %d title: %w", r.id, err)
		}
		contentRes, err := secrets.Redact(ctx, scanner, r.content)
		if err != nil {
			return fmt.Errorf("scrub observation %d content: %w", r.id, err)
		}
		dets := mergeDetectorLists(titleRes.Detectors, contentRes.Detectors)
		if titleRes.Unredactable || contentRes.Unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx, `DELETE FROM observations WHERE id = ?`, r.id); err != nil {
					return fmt.Errorf("scrub drop observation %d: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("observation", strconv.FormatInt(r.id, 10), dets)
			}
			continue
		}
		if titleRes.Changed || contentRes.Changed {
			addDetectors(dets)
			report.RedactedObservations++
			if opts.Apply {
				if _, err := q.ExecContext(ctx,
					`UPDATE observations
					 SET title = ?, content = ?, normalized_hash = ?,
					     embedding = NULL, embedding_model = NULL, embedding_created_at = NULL,
					     updated_at = ?
					 WHERE id = ?`,
					titleRes.Text, contentRes.Text, hashNormalized(contentRes.Text), Now(), r.id,
				); err != nil {
					return fmt.Errorf("scrub update observation %d: %w", r.id, err)
				}
			}
		}
	}
	return nil
}

func scrubObservationVersions(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT v.id, COALESCE(v.title, ''), v.content
		FROM observation_versions v
		JOIN observations o ON o.id = v.observation_id`
	var args []any
	if normProject != "" {
		query += ` WHERE LOWER(COALESCE(o.project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query observation_versions: %w", err)
	}
	type versionRow struct {
		id      int64
		title   string
		content string
	}
	var items []versionRow
	for rows.Next() {
		var r versionRow
		if err := rows.Scan(&r.id, &r.title, &r.content); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan observation_version: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate observation_versions: %w", err)
	}
	_ = rows.Close()

	report.ScannedVersions = len(items)
	for _, r := range items {
		titleRes, err := secrets.Redact(ctx, scanner, r.title)
		if err != nil {
			return fmt.Errorf("scrub observation_version %d title: %w", r.id, err)
		}
		contentRes, err := secrets.Redact(ctx, scanner, r.content)
		if err != nil {
			return fmt.Errorf("scrub observation_version %d content: %w", r.id, err)
		}
		dets := mergeDetectorLists(titleRes.Detectors, contentRes.Detectors)
		if titleRes.Unredactable || contentRes.Unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx, `DELETE FROM observation_versions WHERE id = ?`, r.id); err != nil {
					return fmt.Errorf("scrub drop observation_version %d: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("observation_version", strconv.FormatInt(r.id, 10), dets)
			}
			continue
		}
		if titleRes.Changed || contentRes.Changed {
			addDetectors(dets)
			report.RedactedVersions++
			if opts.Apply {
				if _, err := q.ExecContext(ctx,
					`UPDATE observation_versions SET title = ?, content = ? WHERE id = ?`,
					titleRes.Text, contentRes.Text, r.id,
				); err != nil {
					return fmt.Errorf("scrub update observation_version %d: %w", r.id, err)
				}
			}
		}
	}
	return nil
}

func scrubSessions(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT id, COALESCE(summary, '') FROM sessions WHERE summary IS NOT NULL AND summary != ''`
	var args []any
	if normProject != "" {
		query += ` AND LOWER(COALESCE(project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query sessions: %w", err)
	}
	type sessionRow struct {
		id      string
		summary string
	}
	var items []sessionRow
	for rows.Next() {
		var r sessionRow
		if err := rows.Scan(&r.id, &r.summary); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan session: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate sessions: %w", err)
	}
	_ = rows.Close()

	report.ScannedSessions = len(items)
	for _, r := range items {
		res, err := secrets.Redact(ctx, scanner, r.summary)
		if err != nil {
			return fmt.Errorf("scrub session %q summary: %w", r.id, err)
		}
		if res.Unredactable {
			addDetectors(res.Detectors)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx, `UPDATE sessions SET summary = NULL WHERE id = ?`, r.id); err != nil {
					return fmt.Errorf("scrub clear session %q summary: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("session", r.id, append([]string(nil), res.Detectors...))
			}
			continue
		}
		if res.Changed {
			addDetectors(res.Detectors)
			report.RedactedSessions++
			if opts.Apply {
				if _, err := q.ExecContext(ctx, `UPDATE sessions SET summary = ? WHERE id = ?`, res.Text, r.id); err != nil {
					return fmt.Errorf("scrub update session %q summary: %w", r.id, err)
				}
			}
		}
	}
	return nil
}

func scrubPrompts(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT id, content FROM user_prompts`
	var args []any
	if normProject != "" {
		query += ` WHERE LOWER(COALESCE(project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query user_prompts: %w", err)
	}
	type promptRow struct {
		id      int64
		content string
	}
	var items []promptRow
	for rows.Next() {
		var r promptRow
		if err := rows.Scan(&r.id, &r.content); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan prompt: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate user_prompts: %w", err)
	}
	_ = rows.Close()

	report.ScannedPrompts = len(items)
	for _, r := range items {
		res, err := secrets.Redact(ctx, scanner, r.content)
		if err != nil {
			return fmt.Errorf("scrub prompt %d: %w", r.id, err)
		}
		if res.Unredactable {
			addDetectors(res.Detectors)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx, `DELETE FROM user_prompts WHERE id = ?`, r.id); err != nil {
					return fmt.Errorf("scrub drop prompt %d: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("prompt", strconv.FormatInt(r.id, 10), append([]string(nil), res.Detectors...))
			}
			continue
		}
		if res.Changed {
			addDetectors(res.Detectors)
			report.RedactedPrompts++
			if opts.Apply {
				if _, err := q.ExecContext(ctx, `UPDATE user_prompts SET content = ? WHERE id = ?`, res.Text, r.id); err != nil {
					return fmt.Errorf("scrub update prompt %d: %w", r.id, err)
				}
			}
		}
	}
	return nil
}

func scrubRelations(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT r.id, COALESCE(r.reason, ''), COALESCE(r.evidence, '') FROM memory_relations r`
	var args []any
	if normProject != "" {
		query += ` WHERE EXISTS (
			SELECT 1 FROM observations o
			WHERE (o.sync_id = r.source_id OR o.sync_id = r.target_id)
			  AND LOWER(COALESCE(o.project, '')) = LOWER(?)
		)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query memory_relations: %w", err)
	}
	type relRow struct {
		id       int64
		reason   string
		evidence string
	}
	var items []relRow
	for rows.Next() {
		var r relRow
		if err := rows.Scan(&r.id, &r.reason, &r.evidence); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan relation: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate memory_relations: %w", err)
	}
	_ = rows.Close()

	report.ScannedRelations = len(items)
	for _, r := range items {
		reasonRes, err := secrets.Redact(ctx, scanner, r.reason)
		if err != nil {
			return fmt.Errorf("scrub relation %d reason: %w", r.id, err)
		}
		evidenceRes, err := secrets.Redact(ctx, scanner, r.evidence)
		if err != nil {
			return fmt.Errorf("scrub relation %d evidence: %w", r.id, err)
		}
		dets := mergeDetectorLists(reasonRes.Detectors, evidenceRes.Detectors)
		if reasonRes.Unredactable || evidenceRes.Unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx,
					`UPDATE memory_relations SET reason = NULL, evidence = NULL, updated_at = ? WHERE id = ?`,
					Now(), r.id,
				); err != nil {
					return fmt.Errorf("scrub clear relation %d: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("relation", strconv.FormatInt(r.id, 10), dets)
			}
			continue
		}
		if reasonRes.Changed || evidenceRes.Changed {
			addDetectors(dets)
			report.RedactedRelations++
			if opts.Apply {
				if _, err := q.ExecContext(ctx,
					`UPDATE memory_relations SET reason = ?, evidence = ?, updated_at = ? WHERE id = ?`,
					reasonRes.Text, evidenceRes.Text, Now(), r.id,
				); err != nil {
					return fmt.Errorf("scrub update relation %d: %w", r.id, err)
				}
			}
		}
	}
	return nil
}

func scrubMutations(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT seq, payload, acked_at, disposition FROM sync_mutations WHERE op != 'delete' AND payload != '' AND payload != '{}'`
	var args []any
	if normProject != "" {
		query += ` AND LOWER(COALESCE(project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query sync_mutations: %w", err)
	}
	type mutRow struct {
		seq         int64
		payload     string
		ackedAt     sql.NullString
		disposition string
	}
	var items []mutRow
	for rows.Next() {
		var r mutRow
		if err := rows.Scan(&r.seq, &r.payload, &r.ackedAt, &r.disposition); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan sync_mutation: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate sync_mutations: %w", err)
	}
	_ = rows.Close()

	report.ScannedMutations = len(items)
	for _, r := range items {
		out, changed, unredactable, dets, err := secrets.RedactJSON(ctx, scanner, []byte(r.payload))
		if err != nil {
			return fmt.Errorf("scrub sync_mutation seq %d: %w", r.seq, err)
		}
		if unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if !r.ackedAt.Valid && r.disposition != "superseded" {
					if _, err := q.ExecContext(ctx,
						`UPDATE sync_mutations
						 SET payload = '{}', disposition = 'superseded',
						     disposition_reason = 'scrubbed_unredactable',
						     disposition_evidence = '{}',
						     disposition_at = datetime('now')
						 WHERE seq = ?`,
						r.seq,
					); err != nil {
						return fmt.Errorf("scrub supersede sync_mutation seq %d: %w", r.seq, err)
					}
				} else {
					if _, err := q.ExecContext(ctx, `UPDATE sync_mutations SET payload = '{}' WHERE seq = ?`, r.seq); err != nil {
						return fmt.Errorf("scrub clear sync_mutation seq %d: %w", r.seq, err)
					}
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("sync_mutation", strconv.FormatInt(r.seq, 10), append([]string(nil), dets...))
			}
			continue
		}
		if changed {
			addDetectors(dets)
			report.RedactedMutations++
			if opts.Apply {
				if _, err := q.ExecContext(ctx, `UPDATE sync_mutations SET payload = ? WHERE seq = ?`, string(out), r.seq); err != nil {
					return fmt.Errorf("scrub update sync_mutation seq %d: %w", r.seq, err)
				}
			}
		}
	}
	return nil
}

func scrubDeferred(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query := `SELECT sync_id, payload FROM sync_apply_deferred WHERE payload != '' AND payload != '{}'`
	var args []any
	if normProject != "" {
		query += ` AND LOWER(COALESCE(project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query sync_apply_deferred: %w", err)
	}
	type deferredRow struct {
		syncID  string
		payload string
	}
	var items []deferredRow
	for rows.Next() {
		var r deferredRow
		if err := rows.Scan(&r.syncID, &r.payload); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scrub scan sync_apply_deferred: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("scrub iterate sync_apply_deferred: %w", err)
	}
	_ = rows.Close()

	report.ScannedDeferred = len(items)
	for _, r := range items {
		out, changed, unredactable, dets, err := secrets.RedactJSON(ctx, scanner, []byte(r.payload))
		if err != nil {
			return fmt.Errorf("scrub sync_apply_deferred %q: %w", r.syncID, err)
		}
		if unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx,
					`UPDATE sync_apply_deferred SET payload = '{}', apply_status = 'dead' WHERE sync_id = ?`,
					r.syncID,
				); err != nil {
					return fmt.Errorf("scrub clear sync_apply_deferred %q: %w", r.syncID, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("sync_apply_deferred", r.syncID, append([]string(nil), dets...))
			}
			continue
		}
		if changed {
			addDetectors(dets)
			report.RedactedDeferred++
			if opts.Apply {
				if _, err := q.ExecContext(ctx, `UPDATE sync_apply_deferred SET payload = ? WHERE sync_id = ?`, string(out), r.syncID); err != nil {
					return fmt.Errorf("scrub update sync_apply_deferred %q: %w", r.syncID, err)
				}
			}
		}
	}
	return nil
}

func mergeDetectorLists(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		if s != "" {
			seen[s] = struct{}{}
		}
	}
	for _, s := range b {
		if s != "" {
			seen[s] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
