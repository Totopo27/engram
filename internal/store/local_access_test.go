package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newLocalAccessTestStore(t *testing.T) *Store {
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

func TestLocalAccess_RecordLookupCascadeAndIgnoresInvalid(t *testing.T) {
	s := newLocalAccessTestStore(t)
	if err := s.CreateSession("la-s1", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	liveID, err := s.AddObservation(AddObservationParams{SessionID: "la-s1", Project: "alpha", Type: "decision", Title: "Live", Content: "body"})
	if err != nil {
		t.Fatal(err)
	}
	softDelID, err := s.AddObservation(AddObservationParams{SessionID: "la-s1", Project: "alpha", Type: "note", Title: "SoftDel", Content: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteObservation(softDelID, false); err != nil {
		t.Fatal(err)
	}

	// Non-positive, missing, and soft-deleted IDs must be ignored without creating rows.
	for _, id := range []int64{0, -3, 999999, softDelID} {
		if err := s.RecordObservationAccess(id); err != nil {
			t.Fatalf("RecordObservationAccess(%d): %v", id, err)
		}
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observation_local_access`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan rows created: count=%d err=%v", count, err)
	}

	// Monotonic increment on live observation.
	for i := 0; i < 3; i++ {
		if err := s.RecordObservationAccess(liveID); err != nil {
			t.Fatalf("RecordObservationAccess #%d: %v", i, err)
		}
	}
	got, err := s.GetObservationLocalAccess([]int64{liveID, liveID, softDelID, 0})
	if err != nil {
		t.Fatalf("GetObservationLocalAccess: %v", err)
	}
	stats, ok := got[liveID]
	if !ok {
		t.Fatalf("missing stats for liveID=%d: %+v", liveID, got)
	}
	if stats.AccessCount != 3 || stats.LastAccessedAt == "" || stats.UsageSignal != UsageSignalActiveLocal {
		t.Fatalf("unexpected stats for liveID=%d: %+v", liveID, stats)
	}
	if _, exists := got[softDelID]; exists {
		t.Fatalf("soft-deleted observation should have no access row: %+v", got)
	}

	// Hard-delete cascades and removes the local access row.
	if err := s.DeleteObservation(liveID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observation_local_access WHERE observation_id = ?`, liveID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ON DELETE CASCADE did not clean row: count=%d err=%v", count, err)
	}
}

func TestLocalAccess_UsageSignalClassification(t *testing.T) {
	s := newLocalAccessTestStore(t)
	if err := s.CreateSession("la-sig", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	idUnused, err := s.AddObservation(AddObservationParams{SessionID: "la-sig", Project: "alpha", Type: "note", Title: "Unused", Content: "u"})
	if err != nil {
		t.Fatal(err)
	}
	idMod, err := s.AddObservation(AddObservationParams{SessionID: "la-sig", Project: "alpha", Type: "note", Title: "Moderate", Content: "m"})
	if err != nil {
		t.Fatal(err)
	}
	idActive, err := s.AddObservation(AddObservationParams{SessionID: "la-sig", Project: "alpha", Type: "note", Title: "Active", Content: "a"})
	if err != nil {
		t.Fatal(err)
	}
	idOldActive, err := s.AddObservation(AddObservationParams{SessionID: "la-sig", Project: "alpha", Type: "note", Title: "OldActive", Content: "o"})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := s.RecordObservationAccess(idMod); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := s.RecordObservationAccess(idActive); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordObservationAccess(idOldActive); err != nil {
			t.Fatal(err)
		}
	}
	oldTS := time.Now().UTC().AddDate(0, 0, -45).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`UPDATE observation_local_access SET last_accessed_at = ? WHERE observation_id = ?`, oldTS, idOldActive); err != nil {
		t.Fatal(err)
	}

	stats, err := s.GetObservationLocalAccess([]int64{idUnused, idMod, idActive, idOldActive})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := stats[idUnused]; present {
		t.Errorf("unused ID unexpectedly present: %+v", stats[idUnused])
	}
	if stats[idMod].UsageSignal != UsageSignalModerate {
		t.Errorf("idMod signal = %q, want %q", stats[idMod].UsageSignal, UsageSignalModerate)
	}
	if stats[idActive].UsageSignal != UsageSignalActiveLocal {
		t.Errorf("idActive signal = %q, want %q", stats[idActive].UsageSignal, UsageSignalActiveLocal)
	}
	if stats[idOldActive].UsageSignal != UsageSignalModerate {
		t.Errorf("idOldActive (>30d) signal = %q, want %q", stats[idOldActive].UsageSignal, UsageSignalModerate)
	}
}

func TestLocalAccess_StrictSyncAndExportExclusion(t *testing.T) {
	s := newLocalAccessTestStore(t)
	if err := s.CreateSession("la-sync", "synced-proj", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("synced-proj"); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "la-sync", Project: "synced-proj", Type: "decision", Title: "Stay local", Content: "no sync leak",
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeObs, err := s.GetObservation(id)
	if err != nil {
		t.Fatal(err)
	}
	var beforeMuts int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&beforeMuts); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 25; i++ {
		if err := s.RecordObservationAccess(id); err != nil {
			t.Fatalf("access %d: %v", i, err)
		}
	}

	var afterMuts int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&afterMuts); err != nil {
		t.Fatal(err)
	}
	if afterMuts != beforeMuts {
		t.Fatalf("sync_mutations grew from %d to %d after local access", beforeMuts, afterMuts)
	}
	afterObs, err := s.GetObservation(id)
	if err != nil {
		t.Fatal(err)
	}
	if afterObs.UpdatedAt != beforeObs.UpdatedAt || afterObs.RevisionCount != beforeObs.RevisionCount {
		t.Fatalf("observation mutated by local access: before=(%s,%d) after=(%s,%d)",
			beforeObs.UpdatedAt, beforeObs.RevisionCount, afterObs.UpdatedAt, afterObs.RevisionCount)
	}

	exp, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(exp)
	if err != nil {
		t.Fatal(err)
	}
	sRaw := string(raw)
	for _, forbidden := range []string{"access_count", "last_accessed_at", "observation_local_access", "usage_signal"} {
		if strings.Contains(sRaw, forbidden) {
			t.Fatalf("Export() JSON leaked %q", forbidden)
		}
	}

	fresh := newLocalAccessTestStore(t)
	if _, err := fresh.Import(exp); err != nil {
		t.Fatalf("fresh.Import: %v", err)
	}
	importedStats, err := fresh.GetObservationLocalAccess([]int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(importedStats) != 0 {
		t.Fatalf("fresh imported store must start with zero access stats, got %+v", importedStats)
	}
}

func TestLab_LocalAccess_WALConcurrency(t *testing.T) {
	s := newLocalAccessTestStore(t)
	if err := s.CreateSession("wal-s", "wal-proj", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("wal-proj"); err != nil {
		t.Fatal(err)
	}
	obsIDs := make([]int64, 0, 200)
	for i := 0; i < 200; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "wal-s", Project: "wal-proj", Type: "decision",
			Title:   fmt.Sprintf("WAL Obs %d", i),
			Content: fmt.Sprintf("concurrency benchmark token walmarker %d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		obsIDs = append(obsIDs, id)
	}

	const opsPerWorker = 50
	const readerWorkers = 8
	const searchWorkers = 4
	const writerWorkers = 4

	var (
		wg             sync.WaitGroup
		recordedOK     atomic.Int64
		busyErrors     atomic.Int64
		otherErrors    atomic.Int64
		latMu          sync.Mutex
		accessLat      []time.Duration
		start          = time.Now()
	)

	// 8 reader+access workers
	for w := 0; w < readerWorkers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			localLat := make([]time.Duration, 0, opsPerWorker)
			for i := 0; i < opsPerWorker; i++ {
				id := obsIDs[(worker*opsPerWorker+i)%len(obsIDs)]
				t0 := time.Now()
				if _, err := s.GetObservation(id); err != nil {
					if isRetryableSQLiteLockError(err) {
						busyErrors.Add(1)
					} else {
						otherErrors.Add(1)
					}
					continue
				}
				if err := s.RecordObservationAccess(id); err != nil {
					if isRetryableSQLiteLockError(err) {
						busyErrors.Add(1)
					} else {
						otherErrors.Add(1)
					}
					continue
				}
				recordedOK.Add(1)
				localLat = append(localLat, time.Since(t0))
			}
			latMu.Lock()
			accessLat = append(accessLat, localLat...)
			latMu.Unlock()
		}(w)
	}

	// 4 search workers
	for w := 0; w < searchWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			for i := 0; i < opsPerWorker; i++ {
				if _, err := s.SearchPreviewsContext(ctx, "walmarker", SearchOptions{Project: "wal-proj", Limit: 10}); err != nil {
					if isRetryableSQLiteLockError(err) {
						busyErrors.Add(1)
					} else {
						otherErrors.Add(1)
					}
				}
			}
		}()
	}

	// 4 writer workers
	for w := 0; w < writerWorkers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < opsPerWorker; i++ {
				if i%2 == 0 {
					if _, err := s.AddObservation(AddObservationParams{
						SessionID: "wal-s", Project: "wal-proj", Type: "note",
						Title:   fmt.Sprintf("Writer %d-%d", worker, i),
						Content: "walmarker concurrent write",
					}); err != nil {
						if isRetryableSQLiteLockError(err) {
							busyErrors.Add(1)
						} else {
							otherErrors.Add(1)
						}
					}
				} else {
					id := obsIDs[(worker*opsPerWorker+i)%len(obsIDs)]
					c := fmt.Sprintf("updated walmarker %d-%d", worker, i)
					if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: &c}); err != nil {
						if isRetryableSQLiteLockError(err) {
							busyErrors.Add(1)
						} else {
							otherErrors.Add(1)
						}
					}
				}
			}
		}(w)
	}

	wg.Wait()
	elapsed := time.Since(start)

	var totalAccess int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(access_count), 0) FROM observation_local_access`).Scan(&totalAccess); err != nil {
		t.Fatal(err)
	}

	sort.Slice(accessLat, func(i, j int) bool { return accessLat[i] < accessLat[j] })
	var p50, p95 time.Duration
	if len(accessLat) > 0 {
		p50 = accessLat[len(accessLat)/2]
		p95 = accessLat[(len(accessLat)*95)/100]
	}
	totalOps := (readerWorkers + searchWorkers + writerWorkers) * opsPerWorker
	t.Logf("LAB_WAL_LOCAL_ACCESS total_ops=%d elapsed=%s ops_per_sec=%.1f recorded_ok=%d sum_access=%d busy_errors=%d other_errors=%d access_p50=%s access_p95=%s",
		totalOps, elapsed.Round(time.Millisecond), float64(totalOps)/elapsed.Seconds(),
		recordedOK.Load(), totalAccess, busyErrors.Load(), otherErrors.Load(), p50, p95)

	if busyErrors.Load() != 0 || otherErrors.Load() != 0 {
		t.Fatalf("unexpected concurrency errors: busy=%d other=%d", busyErrors.Load(), otherErrors.Load())
	}
	if totalAccess != recordedOK.Load() || totalAccess != readerWorkers*opsPerWorker {
		t.Fatalf("access sum mismatch: sum=%d recorded_ok=%d want=%d", totalAccess, recordedOK.Load(), readerWorkers*opsPerWorker)
	}
}
