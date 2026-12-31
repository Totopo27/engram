package store

import (
	"fmt"
	"strings"
	"time"
)

const (
	// UsageSignalUnused indicates zero recorded explicit local reads.
	UsageSignalUnused = "unused"
	// UsageSignalModerate indicates recorded local reads below the active threshold or older than 30 days.
	UsageSignalModerate = "moderate_local"
	// UsageSignalActiveLocal indicates at least 3 explicit local reads within the last 30 days.
	UsageSignalActiveLocal = "active_local"

	activeLocalMinCount   = 3
	activeLocalWindowDays = 30
	localAccessBatchChunk = 500
)

// LocalAccessStats holds strictly local-only usage reinforcement telemetry for an observation.
// It is never exported, imported, or enqueued in sync_mutations.
type LocalAccessStats struct {
	AccessCount    int64  `json:"access_count"`
	LastAccessedAt string `json:"last_accessed_at,omitempty"`
	UsageSignal    string `json:"usage_signal"`
}

func classifyUsageSignal(count int64, lastAccessedAt string, now time.Time) string {
	if count <= 0 {
		return UsageSignalUnused
	}
	if count >= activeLocalMinCount {
		if ts, err := parseObservationTime(lastAccessedAt); err == nil {
			cutoff := now.UTC().AddDate(0, 0, -activeLocalWindowDays)
			if !ts.Before(cutoff) {
				return UsageSignalActiveLocal
			}
		}
	}
	return UsageSignalModerate
}

// LocalAccessStatsFor returns stats for id, defaulting to unused when no local row exists.
func LocalAccessStatsFor(m map[int64]LocalAccessStats, id int64) LocalAccessStats {
	if stats, ok := m[id]; ok {
		return stats
	}
	return LocalAccessStats{UsageSignal: UsageSignalUnused}
}

// RecordObservationAccess atomically records one explicit local read for a live observation.
// Missing, soft-deleted, or non-positive IDs are ignored without creating orphan rows.
// This helper never mutates observations or enqueues sync_mutations.
func (s *Store) RecordObservationAccess(id int64) error {
	if id <= 0 {
		return nil
	}
	ts := Now()
	return withSQLiteWriteRetry(func() error {
		_, err := s.execHook(s.db, `
			INSERT INTO observation_local_access (observation_id, access_count, last_accessed_at)
			SELECT id, 1, ? FROM observations WHERE id = ? AND deleted_at IS NULL
			ON CONFLICT(observation_id) DO UPDATE SET
				access_count = observation_local_access.access_count + 1,
				last_accessed_at = excluded.last_accessed_at
		`, ts, id)
		return err
	})
}

// GetObservationLocalAccess batch-loads local-only access telemetry for the supplied IDs.
// IDs without recorded accesses are omitted from the returned map.
func (s *Store) GetObservationLocalAccess(ids []int64) (map[int64]LocalAccessStats, error) {
	out := make(map[int64]LocalAccessStats)
	if len(ids) == 0 {
		return out, nil
	}
	seen := make(map[int64]bool, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return out, nil
	}
	now := time.Now().UTC()
	for start := 0; start < len(unique); start += localAccessBatchChunk {
		end := start + localAccessBatchChunk
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		query := fmt.Sprintf(
			`SELECT observation_id, access_count, last_accessed_at FROM observation_local_access WHERE observation_id IN (%s)`,
			strings.Join(placeholders, ","),
		)
		rows, err := s.queryItHook(s.db, query, args...)
		if err != nil {
			return nil, fmt.Errorf("load observation local access: %w", err)
		}
		for rows.Next() {
			var id, count int64
			var last string
			if err := rows.Scan(&id, &count, &last); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan observation local access: %w", err)
			}
			out[id] = LocalAccessStats{
				AccessCount:    count,
				LastAccessedAt: last,
				UsageSignal:    classifyUsageSignal(count, last, now),
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate observation local access: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}
