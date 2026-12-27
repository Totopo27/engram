package store

import (
	"context"
	"database/sql"
	"encoding/json"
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

func checkpointTruncateStrict(ctx context.Context, db *sql.DB, requireZeroLog bool) error {
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 {
		return fmt.Errorf("wal_checkpoint(TRUNCATE) busy=%d (close other readers such as engram serve/mcp and retry)", busy)
	}
	if logFrames > 0 && checkpointed < logFrames {
		return fmt.Errorf("wal_checkpoint(TRUNCATE) incomplete: checkpointed %d of %d frame(s)", checkpointed, logFrames)
	}
	if requireZeroLog && logFrames > 0 {
		return fmt.Errorf("wal_checkpoint(TRUNCATE) left %d WAL frame(s) on disk", logFrames)
	}
	return nil
}

// ScrubSecrets scans local SQLite records for secrets using scanner and, when
// opts.Apply is true, redacts plaintext findings in place, repopulates FTS5
// indexes (honoring deleted_at IS NULL), clears stale secret_egress_blocked
// sync state, and runs strict WAL checkpoint + VACUUM to purge residual bytes.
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
		if err := checkpointTruncateStrict(ctx, s.db, false); err != nil {
			return report, fmt.Errorf("scrub wal checkpoint (pre-vacuum): %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return report, fmt.Errorf("scrub vacuum: %w", err)
		}
		if err := checkpointTruncateStrict(ctx, s.db, true); err != nil {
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

	var sessionProjectByID map[string]string
	if normProject != "" {
		loaded, err := loadSessionProjects(ctx, q)
		if err != nil {
			return ScrubReport{}, err
		}
		sessionProjectByID = loaded
	}

	unresolvedBlankSecrets := false

	// 1. memory_relations — scan before observations delete so project EXISTS still matches.
	if err := scrubRelations(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 2. observations — all physical rows including soft-deleted and expired, all indexed/text columns.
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

	// 5. user_prompts — content and indexed project column.
	if err := scrubPrompts(ctx, q, scanner, opts, normProject, &report, addDetectors, addUnredactable); err != nil {
		return ScrubReport{}, err
	}

	// 6. sync_mutations — all non-empty rows (including acked and op='delete').
	mutBlankSecrets, err := scrubMutations(ctx, q, scanner, opts, normProject, sessionProjectByID, &report, addDetectors, addUnredactable)
	if err != nil {
		return ScrubReport{}, err
	}
	if mutBlankSecrets {
		unresolvedBlankSecrets = true
	}

	// 7. sync_apply_deferred
	defBlankSecrets, err := scrubDeferred(ctx, q, scanner, opts, normProject, sessionProjectByID, &report, addDetectors, addUnredactable)
	if err != nil {
		return ScrubReport{}, err
	}
	if defBlankSecrets {
		unresolvedBlankSecrets = true
	}

	if opts.Apply && report.totalChangedOrDropped() > 0 {
		// Repopulate FTS5 explicitly to purge old trigram segments without indexing soft-deleted rows.
		if _, err := q.ExecContext(ctx, `INSERT INTO observations_fts(observations_fts) VALUES('delete-all')`); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub clear observations_fts: %w", err)
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO observations_fts(rowid, title, content, tool_name, type, project, topic_key)
			 SELECT id, title, content, tool_name, type, project, topic_key
			 FROM observations
			 WHERE deleted_at IS NULL`,
		); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub repopulate observations_fts: %w", err)
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO prompts_fts(prompts_fts) VALUES('delete-all')`); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub clear prompts_fts: %w", err)
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO prompts_fts(rowid, content, project)
			 SELECT id, content, project
			 FROM user_prompts`,
		); err != nil {
			return ScrubReport{}, fmt.Errorf("scrub repopulate prompts_fts: %w", err)
		}
	}

	if opts.Apply && len(report.Unredactable) == 0 && !unresolvedBlankSecrets {
		if normProject != "" {
			if _, err := q.ExecContext(ctx,
				`UPDATE sync_state
				 SET lifecycle = 'pending', reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
				 WHERE reason_code = ? AND LOWER(target_key) = LOWER('cloud:' || ?)`,
				secretEgressBlockedReason, normProject,
			); err != nil {
				return ScrubReport{}, fmt.Errorf("scrub clear sync_state: %w", err)
			}
		} else {
			if _, err := q.ExecContext(ctx,
				`UPDATE sync_state
				 SET lifecycle = 'pending', reason_code = NULL, reason_message = NULL, last_error = NULL, updated_at = datetime('now')
				 WHERE reason_code = ?`,
				secretEgressBlockedReason,
			); err != nil {
				return ScrubReport{}, fmt.Errorf("scrub clear sync_state: %w", err)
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

func loadSessionProjects(ctx context.Context, q sqlQueryExecutor) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(project, '') FROM sessions`)
	if err != nil {
		return nil, fmt.Errorf("scrub load session projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var id, proj string
		if err := rows.Scan(&id, &proj); err != nil {
			return nil, fmt.Errorf("scrub scan session project: %w", err)
		}
		out[id] = proj
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scrub iterate session projects: %w", err)
	}
	return out, nil
}

func decodeScrubPayloadMeta(payload string) (project string, sessionID string, id string, ok bool) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return "", "", "", false
	}
	raw := []byte(trimmed)
	for i := 0; i < 4 && len(raw) > 0 && raw[0] == '"'; i++ {
		var inner string
		if err := json.Unmarshal(raw, &inner); err != nil {
			return "", "", "", false
		}
		raw = []byte(strings.TrimSpace(inner))
	}
	var meta struct {
		Project   *string `json:"project"`
		SessionID string  `json:"session_id"`
		ID        string  `json:"id"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", "", "", false
	}
	if meta.Project != nil {
		project = strings.TrimSpace(*meta.Project)
	}
	return project, meta.SessionID, meta.ID, true
}

// resolveBlankRowProject resolves ownership for legacy blank-project sync rows.
// Returns (normalizedProject, resolved).
func resolveBlankRowProject(entity, entityKey, payload string, sessionProjectByID map[string]string) (string, bool) {
	proj, sessID, id, ok := decodeScrubPayloadMeta(payload)
	if ok && proj != "" {
		norm, _ := NormalizeProject(proj)
		return strings.TrimSpace(norm), strings.TrimSpace(norm) != ""
	}
	if ok && sessID != "" {
		if sp := strings.TrimSpace(sessionProjectByID[sessID]); sp != "" {
			norm, _ := NormalizeProject(sp)
			return strings.TrimSpace(norm), strings.TrimSpace(norm) != ""
		}
	}
	if entity == SyncEntitySession {
		if ok && id != "" {
			if sp := strings.TrimSpace(sessionProjectByID[id]); sp != "" {
				norm, _ := NormalizeProject(sp)
				return strings.TrimSpace(norm), strings.TrimSpace(norm) != ""
			}
		}
		if entityKey != "" {
			if sp := strings.TrimSpace(sessionProjectByID[entityKey]); sp != "" {
				norm, _ := NormalizeProject(sp)
				return strings.TrimSpace(norm), strings.TrimSpace(norm) != ""
			}
		}
	}
	return "", false
}

// redactTextField runs plaintext double-pass redaction and also checks any
// JSON-looking text value with ScanJSON so JSON-escaped secrets (e.g. \u0041)
// that filterChunkForSecrets holds back are flagged unredactable instead of
// falsely reported clean by engram scrub.
func redactTextField(ctx context.Context, scanner secrets.Scanner, text string) (secrets.RedactResult, error) {
	res, err := secrets.Redact(ctx, scanner, text)
	if err != nil {
		return secrets.RedactResult{}, err
	}
	if res.Unredactable {
		return res, nil
	}
	trimmed := strings.TrimSpace(res.Text)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"') {
		jsonFindings, scanErr := secrets.ScanJSON(ctx, scanner, []byte(res.Text))
		if scanErr != nil {
			return secrets.RedactResult{}, scanErr
		}
		if len(jsonFindings) > 0 {
			return secrets.RedactResult{
				Text:         text,
				Unredactable: true,
				Detectors:    mergeDetectorLists(res.Detectors, secrets.DetectorNames(jsonFindings)),
			}, nil
		}
	}
	return res, nil
}

func redactNullString(ctx context.Context, scanner secrets.Scanner, ns sql.NullString) (out sql.NullString, changed bool, unredactable bool, detectors []string, err error) {
	if !ns.Valid || ns.String == "" {
		return ns, false, false, nil, nil
	}
	res, err := redactTextField(ctx, scanner, ns.String)
	if err != nil {
		return sql.NullString{}, false, false, nil, err
	}
	if res.Unredactable {
		return ns, false, true, res.Detectors, nil
	}
	if res.Changed {
		return sql.NullString{String: res.Text, Valid: true}, true, false, res.Detectors, nil
	}
	return ns, false, false, nil, nil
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
	query := `SELECT o.id, o.title, o.content, o.tool_name, o.topic_key, o.type, o.org, o.project FROM observations o`
	var args []any
	if normProject != "" {
		query += ` LEFT JOIN sessions s ON s.id = o.session_id
			WHERE LOWER(COALESCE(NULLIF(TRIM(o.project), ''), s.project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query observations: %w", err)
	}
	type obsRow struct {
		id       int64
		title    string
		content  string
		toolName sql.NullString
		topicKey sql.NullString
		obsType  string
		org      sql.NullString
		project  sql.NullString
	}
	var items []obsRow
	for rows.Next() {
		var r obsRow
		if err := rows.Scan(&r.id, &r.title, &r.content, &r.toolName, &r.topicKey, &r.obsType, &r.org, &r.project); err != nil {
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
		titleRes, err := redactTextField(ctx, scanner, r.title)
		if err != nil {
			return fmt.Errorf("scrub observation %d title: %w", r.id, err)
		}
		contentRes, err := redactTextField(ctx, scanner, r.content)
		if err != nil {
			return fmt.Errorf("scrub observation %d content: %w", r.id, err)
		}
		typeRes, err := redactTextField(ctx, scanner, r.obsType)
		if err != nil {
			return fmt.Errorf("scrub observation %d type: %w", r.id, err)
		}
		toolOut, toolCh, toolUnred, toolDets, err := redactNullString(ctx, scanner, r.toolName)
		if err != nil {
			return fmt.Errorf("scrub observation %d tool_name: %w", r.id, err)
		}
		topicOut, topicCh, topicUnred, topicDets, err := redactNullString(ctx, scanner, r.topicKey)
		if err != nil {
			return fmt.Errorf("scrub observation %d topic_key: %w", r.id, err)
		}
		orgOut, orgCh, orgUnred, orgDets, err := redactNullString(ctx, scanner, r.org)
		if err != nil {
			return fmt.Errorf("scrub observation %d org: %w", r.id, err)
		}
		projOut, projCh, projUnred, projDets, err := redactNullString(ctx, scanner, r.project)
		if err != nil {
			return fmt.Errorf("scrub observation %d project: %w", r.id, err)
		}

		dets := mergeDetectorLists(
			titleRes.Detectors,
			contentRes.Detectors,
			typeRes.Detectors,
			toolDets,
			topicDets,
			orgDets,
			projDets,
		)
		if titleRes.Unredactable || contentRes.Unredactable || typeRes.Unredactable ||
			toolUnred || topicUnred || orgUnred || projUnred {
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
		if titleRes.Changed || contentRes.Changed || typeRes.Changed || toolCh || topicCh || orgCh || projCh {
			addDetectors(dets)
			report.RedactedObservations++
			if opts.Apply {
				if _, err := q.ExecContext(ctx,
					`UPDATE observations
					 SET title = ?, content = ?, type = ?,
					     tool_name = ?, topic_key = ?, org = ?, project = ?,
					     normalized_hash = ?,
					     embedding = NULL, embedding_model = NULL, embedding_created_at = NULL,
					     updated_at = ?
					 WHERE id = ?`,
					titleRes.Text, contentRes.Text, typeRes.Text,
					toolOut, topicOut, orgOut, projOut,
					hashNormalized(contentRes.Text), Now(), r.id,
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
		query += ` LEFT JOIN sessions s ON s.id = o.session_id
			WHERE LOWER(COALESCE(NULLIF(TRIM(o.project), ''), s.project, '')) = LOWER(?)`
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
		titleRes, err := redactTextField(ctx, scanner, r.title)
		if err != nil {
			return fmt.Errorf("scrub observation_version %d title: %w", r.id, err)
		}
		contentRes, err := redactTextField(ctx, scanner, r.content)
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
		res, err := redactTextField(ctx, scanner, r.summary)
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
	query := `SELECT p.id, p.content, p.project FROM user_prompts p`
	var args []any
	if normProject != "" {
		query += ` LEFT JOIN sessions s ON s.id = p.session_id
			WHERE LOWER(COALESCE(NULLIF(TRIM(p.project), ''), s.project, '')) = LOWER(?)`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("scrub query user_prompts: %w", err)
	}
	type promptRow struct {
		id      int64
		content string
		project sql.NullString
	}
	var items []promptRow
	for rows.Next() {
		var r promptRow
		if err := rows.Scan(&r.id, &r.content, &r.project); err != nil {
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
		res, err := redactTextField(ctx, scanner, r.content)
		if err != nil {
			return fmt.Errorf("scrub prompt %d: %w", r.id, err)
		}
		projOut, projCh, projUnred, projDets, err := redactNullString(ctx, scanner, r.project)
		if err != nil {
			return fmt.Errorf("scrub prompt %d project: %w", r.id, err)
		}
		dets := mergeDetectorLists(res.Detectors, projDets)
		if res.Unredactable || projUnred {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx, `DELETE FROM user_prompts WHERE id = ?`, r.id); err != nil {
					return fmt.Errorf("scrub drop prompt %d: %w", r.id, err)
				}
				report.DroppedUnredactable++
			} else {
				addUnredactable("prompt", strconv.FormatInt(r.id, 10), dets)
			}
			continue
		}
		if res.Changed || projCh {
			addDetectors(dets)
			report.RedactedPrompts++
			if opts.Apply {
				if _, err := q.ExecContext(ctx, `UPDATE user_prompts SET content = ?, project = ? WHERE id = ?`, res.Text, projOut, r.id); err != nil {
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
		query += ` WHERE (
			EXISTS (
				SELECT 1 FROM observations o
				LEFT JOIN sessions s ON s.id = o.session_id
				WHERE (o.sync_id = r.source_id OR o.sync_id = r.target_id)
				  AND LOWER(COALESCE(NULLIF(TRIM(o.project), ''), s.project, '')) = LOWER(?)
			)
			OR EXISTS (
				SELECT 1 FROM sessions s
				WHERE s.id = r.session_id
				  AND LOWER(COALESCE(s.project, '')) = LOWER(?)
			)
		)`
		args = append(args, normProject, normProject)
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
		reasonRes, err := redactTextField(ctx, scanner, r.reason)
		if err != nil {
			return fmt.Errorf("scrub relation %d reason: %w", r.id, err)
		}
		evidenceRes, err := redactTextField(ctx, scanner, r.evidence)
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
	sessionProjectByID map[string]string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) (unresolvedBlankSecrets bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	query := `SELECT seq, COALESCE(project, ''), COALESCE(entity, ''), COALESCE(entity_key, ''), payload, acked_at, disposition FROM sync_mutations WHERE payload != '' AND payload != '{}'`
	var args []any
	if normProject != "" {
		query += ` AND (LOWER(COALESCE(project, '')) = LOWER(?) OR TRIM(COALESCE(project, '')) = '')`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("scrub query sync_mutations: %w", err)
	}
	type mutRow struct {
		seq         int64
		project     string
		entity      string
		entityKey   string
		payload     string
		ackedAt     sql.NullString
		disposition string
	}
	var items []mutRow
	for rows.Next() {
		var r mutRow
		if err := rows.Scan(&r.seq, &r.project, &r.entity, &r.entityKey, &r.payload, &r.ackedAt, &r.disposition); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scrub scan sync_mutation: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("scrub iterate sync_mutations: %w", err)
	}
	_ = rows.Close()

	for _, r := range items {
		if normProject != "" && strings.TrimSpace(r.project) == "" {
			resolved, ok := resolveBlankRowProject(r.entity, r.entityKey, r.payload, sessionProjectByID)
			if !ok {
				// Cannot attribute ownership safely: check read-only so sync_state stays blocked if dirty.
				findings, scanErr := secrets.ScanJSON(ctx, scanner, []byte(r.payload))
				if scanErr != nil {
					return false, fmt.Errorf("scrub inspect unowned sync_mutation seq %d: %w", r.seq, scanErr)
				}
				if len(findings) > 0 {
					unresolvedBlankSecrets = true
				}
				continue
			}
			if !strings.EqualFold(resolved, normProject) {
				continue
			}
		}

		report.ScannedMutations++
		out, changed, unredactable, dets, err := secrets.RedactJSON(ctx, scanner, []byte(r.payload))
		if err != nil {
			return false, fmt.Errorf("scrub sync_mutation seq %d: %w", r.seq, err)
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
						return false, fmt.Errorf("scrub supersede sync_mutation seq %d: %w", r.seq, err)
					}
				} else {
					if _, err := q.ExecContext(ctx, `UPDATE sync_mutations SET payload = '{}' WHERE seq = ?`, r.seq); err != nil {
						return false, fmt.Errorf("scrub clear sync_mutation seq %d: %w", r.seq, err)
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
					return false, fmt.Errorf("scrub update sync_mutation seq %d: %w", r.seq, err)
				}
			}
		}
	}
	return unresolvedBlankSecrets, nil
}

func scrubDeferred(
	ctx context.Context,
	q sqlQueryExecutor,
	scanner secrets.Scanner,
	opts ScrubOptions,
	normProject string,
	sessionProjectByID map[string]string,
	report *ScrubReport,
	addDetectors func([]string),
	addUnredactable func(entity, id string, dets []string),
) (unresolvedBlankSecrets bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	query := `SELECT sync_id, COALESCE(project, ''), COALESCE(entity, ''), COALESCE(entity_key, ''), payload FROM sync_apply_deferred WHERE payload != '' AND payload != '{}'`
	var args []any
	if normProject != "" {
		query += ` AND (LOWER(COALESCE(project, '')) = LOWER(?) OR TRIM(COALESCE(project, '')) = '')`
		args = append(args, normProject)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("scrub query sync_apply_deferred: %w", err)
	}
	type deferredRow struct {
		syncID    string
		project   string
		entity    string
		entityKey string
		payload   string
	}
	var items []deferredRow
	for rows.Next() {
		var r deferredRow
		if err := rows.Scan(&r.syncID, &r.project, &r.entity, &r.entityKey, &r.payload); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scrub scan sync_apply_deferred: %w", err)
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("scrub iterate sync_apply_deferred: %w", err)
	}
	_ = rows.Close()

	for _, r := range items {
		if normProject != "" && strings.TrimSpace(r.project) == "" {
			resolved, ok := resolveBlankRowProject(r.entity, r.entityKey, r.payload, sessionProjectByID)
			if !ok {
				findings, scanErr := secrets.ScanJSON(ctx, scanner, []byte(r.payload))
				if scanErr != nil {
					return false, fmt.Errorf("scrub inspect unowned sync_apply_deferred %q: %w", r.syncID, scanErr)
				}
				if len(findings) > 0 {
					unresolvedBlankSecrets = true
				}
				continue
			}
			if !strings.EqualFold(resolved, normProject) {
				continue
			}
		}

		report.ScannedDeferred++
		out, changed, unredactable, dets, err := secrets.RedactJSON(ctx, scanner, []byte(r.payload))
		if err != nil {
			return false, fmt.Errorf("scrub sync_apply_deferred %q: %w", r.syncID, err)
		}
		if unredactable {
			addDetectors(dets)
			if opts.Apply && opts.DropUnredactable {
				if _, err := q.ExecContext(ctx,
					`UPDATE sync_apply_deferred SET payload = '{}', apply_status = 'dead' WHERE sync_id = ?`,
					r.syncID,
				); err != nil {
					return false, fmt.Errorf("scrub clear sync_apply_deferred %q: %w", r.syncID, err)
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
					return false, fmt.Errorf("scrub update sync_apply_deferred %q: %w", r.syncID, err)
				}
			}
		}
	}
	return unresolvedBlankSecrets, nil
}

func mergeDetectorLists(lists ...[]string) []string {
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, s := range list {
			if s != "" {
				seen[s] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
