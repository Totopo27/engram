package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

// Stats returns a snapshot of worker counters and health.
func (w *EmbeddingWorker) Stats() EmbeddingWorkerStats {
	if w == nil {
		return EmbeddingWorkerStats{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

type fakeWorkerEmbedder struct {
	model string
	fn    func(ctx context.Context, inputs []string) ([][]float32, error)
	calls atomic.Int32
}

func (f *fakeWorkerEmbedder) Model() string { return f.model }

func (f *fakeWorkerEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(ctx, inputs)
	}
	out := make([][]float32, len(inputs))
	for i := range inputs {
		out[i] = []float32{1, 0, 0, 0}
	}
	return out, nil
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, msg)
}

func fastWorkerConfig() EmbeddingWorkerConfig {
	return EmbeddingWorkerConfig{
		BatchSize:      16,
		Debounce:       5 * time.Millisecond,
		PollInterval:   50 * time.Millisecond,
		BatchTimeout:   2 * time.Second,
		InitialBackoff: 40 * time.Millisecond,
		MaxBackoff:     120 * time.Millisecond,
	}
}

func TestEmbeddingWorker_EndToEndCoverageRecovery(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-emb", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"alpha note", "beta note", "gamma note"} {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-emb",
			Type:      "decision",
			Title:     title,
			Content:   "detailed body about " + title,
			Project:   "proj-a",
			Scope:     "project",
		}); err != nil {
			t.Fatal(err)
		}
	}

	var mutBefore int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&mutBefore); err != nil {
		t.Fatal(err)
	}

	emb := &fakeWorkerEmbedder{model: "worker-test-model"}
	s.SetEmbedder(emb)

	// Before worker drains, hybrid search must degrade explicitly with insufficient_coverage.
	_, metaBefore, err := s.SearchHybridPreviewsContext(context.Background(), "alpha", SearchOptions{Project: "proj-a", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if metaBefore.SearchMode != SearchModeLexicalFallback || metaBefore.FallbackReason != embed.ReasonInsufficientCoverage {
		t.Fatalf("expected insufficient_coverage before worker runs, got %+v", metaBefore)
	}

	w := NewEmbeddingWorker(s, emb, fastWorkerConfig())
	w.Start(context.Background())
	defer w.Stop()

	waitForCondition(t, 2*time.Second, func() bool {
		return w.Stats().EmbeddedTotal == 3
	}, "all 3 observations embedded")

	_, metaAfter, err := s.SearchHybridPreviewsContext(context.Background(), "alpha", SearchOptions{Project: "proj-a", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if metaAfter.SearchMode != SearchModeHybrid || metaAfter.EmbeddedCount != 3 {
		t.Fatalf("expected hybrid mode after worker drain, got %+v", metaAfter)
	}

	var mutAfter int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sync_mutations`).Scan(&mutAfter); err != nil {
		t.Fatal(err)
	}
	if mutAfter != mutBefore {
		t.Fatalf("background worker must never enqueue sync_mutations: before=%d after=%d", mutBefore, mutAfter)
	}
}

func TestEmbeddingWorker_BurstDebouncing(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-burst", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}

	emb := &fakeWorkerEmbedder{model: "burst-model"}
	cfg := fastWorkerConfig()
	cfg.Debounce = 200 * time.Millisecond
	cfg.PollInterval = 5 * time.Second
	w := NewEmbeddingWorker(s, emb, cfg)
	w.Start(context.Background())
	defer w.Stop()

	// Wait for the initial empty drain so only the burst is measured.
	waitForCondition(t, time.Second, func() bool {
		return !w.Stats().LastRunAt.IsZero()
	}, "initial empty drain")
	baseCalls := emb.calls.Load()

	for i := 0; i < 10; i++ {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-burst",
			Type:      "note",
			Title:     "Burst item " + string(rune('A'+i)),
			Content:   "Distinct burst body " + string(rune('a'+i)),
			Project:   "proj-a",
			Scope:     "project",
		}); err != nil {
			t.Fatal(err)
		}
	}

	waitForCondition(t, 2*time.Second, func() bool {
		return w.Stats().EmbeddedTotal == 10
	}, "all 10 burst observations embedded")

	deltaCalls := emb.calls.Load() - baseCalls
	if deltaCalls > 2 {
		t.Fatalf("expected burst coalesced into <= 2 Embed calls, got %d", deltaCalls)
	}
}

func TestEmbeddingWorker_OptimisticCASStaleEditRace(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-cas", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-cas",
		Type:      "decision",
		Title:     "CAS title",
		Content:   "original text v1",
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once
	emb := &fakeWorkerEmbedder{
		model: "cas-model",
		fn: func(_ context.Context, inputs []string) ([][]float32, error) {
			if len(inputs) == 1 && inputs[0] == "CAS title\noriginal text v1" {
				once.Do(func() { close(firstEntered) })
				<-releaseFirst
				return [][]float32{{1, 0, 0, 0}}, nil
			}
			// Updated content receives orthogonal vector [0, 1, 0, 0].
			return [][]float32{{0, 1, 0, 0}}, nil
		},
	}

	cfg := fastWorkerConfig()
	cfg.PollInterval = 5 * time.Second
	w := NewEmbeddingWorker(s, emb, cfg)
	w.Start(context.Background())
	defer w.Stop()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first Embed call")
	}

	newContent := "updated text v2"
	if _, err := s.UpdateObservation(obsID, UpdateObservationParams{Content: &newContent}); err != nil {
		t.Fatal(err)
	}
	close(releaseFirst)

	waitForCondition(t, 2*time.Second, func() bool {
		st := w.Stats()
		return st.StaleSkipped >= 1 && st.EmbeddedTotal >= 1
	}, "stale write skipped and updated content re-embedded")

	var blob []byte
	if err := s.db.QueryRow(`SELECT embedding FROM observations WHERE id = ?`, obsID).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	vec, err := embed.DecodeVector(blob)
	if err != nil {
		t.Fatalf("DecodeVector: %v", err)
	}
	if math.Abs(float64(vec[1]-1.0)) > 1e-5 {
		t.Fatalf("expected updated content vector [0 1 0 0], got %v", vec)
	}
}

func TestEmbeddingWorker_OutageBackoffAndRecovery(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-retry", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s-retry",
		Type:      "note",
		Title:     "Retry me",
		Content:   "Should embed after outage",
		Project:   "proj-a",
		Scope:     "project",
	}); err != nil {
		t.Fatal(err)
	}

	var attempt atomic.Int32
	emb := &fakeWorkerEmbedder{
		model: "retry-model",
		fn: func(_ context.Context, inputs []string) ([][]float32, error) {
			if attempt.Add(1) <= 2 {
				return nil, errors.New("endpoint temporarily down")
			}
			out := make([][]float32, len(inputs))
			for i := range inputs {
				out[i] = []float32{1, 0, 0, 0}
			}
			return out, nil
		},
	}

	cfg := fastWorkerConfig()
	cfg.Debounce = 5 * time.Millisecond
	cfg.InitialBackoff = 120 * time.Millisecond
	cfg.MaxBackoff = 240 * time.Millisecond
	cfg.PollInterval = 10 * time.Second
	w := NewEmbeddingWorker(s, emb, cfg)
	w.Start(context.Background())
	defer w.Stop()

	waitForCondition(t, 2*time.Second, func() bool {
		return w.Stats().ConsecutiveFailures == 1
	}, "first failure recorded")

	// Rapid Notify() bursts during active backoff must NOT cause a retry storm.
	callsAtBackoff := emb.calls.Load()
	for i := 0; i < 20; i++ {
		w.Notify()
	}
	time.Sleep(50 * time.Millisecond)
	if got := emb.calls.Load(); got != callsAtBackoff {
		t.Fatalf("wake bursts bypassed backoff: calls before=%d after=%d", callsAtBackoff, got)
	}

	waitForCondition(t, 3*time.Second, func() bool {
		st := w.Stats()
		return st.EmbeddedTotal == 1 && st.ConsecutiveFailures == 0 && st.LastError == ""
	}, "worker recovered after backoff")
}

func TestEmbeddingWorker_DimensionMismatchEntersBackoff(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-dim", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	existingID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-dim",
		Type:      "note",
		Title:     "Seeded 4d",
		Content:   "Existing 4d vector",
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetObservationEmbedding(existingID, "dim-model", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	pendingID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-dim",
		Type:      "note",
		Title:     "New obs",
		Content:   "Needs 4d vector",
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}

	emb := &fakeWorkerEmbedder{
		model: "dim-model",
		fn: func(_ context.Context, _ []string) ([][]float32, error) {
			return [][]float32{{1, 0, 0}}, nil // Wrong 3d vector.
		},
	}
	cfg := fastWorkerConfig()
	cfg.PollInterval = 10 * time.Second
	w := NewEmbeddingWorker(s, emb, cfg)
	w.Start(context.Background())
	defer w.Stop()

	waitForCondition(t, 2*time.Second, func() bool {
		return w.Stats().ConsecutiveFailures >= 1
	}, "dimension mismatch failure")

	var blob []byte
	if err := s.db.QueryRow(`SELECT embedding FROM observations WHERE id = ?`, pendingID).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if len(blob) != 0 {
		t.Fatalf("dimension-mismatched vector must not be persisted, got %d bytes", len(blob))
	}
}

func TestEmbeddingWorker_LifecycleAndDisabledSafety(t *testing.T) {
	s := newTestStore(t)
	nilWorker := NewEmbeddingWorker(s, nil, DefaultEmbeddingWorkerConfig())
	nilWorker.Start(context.Background())
	if nilWorker.Stats().Running {
		t.Fatal("nil embedder worker must remain stopped")
	}
	nilWorker.Stop()
	nilWorker.Stop()

	emb := &fakeWorkerEmbedder{model: "life-model"}
	w := NewEmbeddingWorker(s, emb, fastWorkerConfig())
	w.Start(context.Background())
	// Immediate Stop and double Stop must never panic or race.
	w.Stop()
	w.Stop()
	if w.Stats().Running {
		t.Fatal("expected Running=false after Stop")
	}

	// Concurrent Start/Stop iterations must never leave s.embeddingWake pointing to a stopped worker.
	for i := 0; i < 50; i++ {
		cw := NewEmbeddingWorker(s, emb, fastWorkerConfig())
		var g sync.WaitGroup
		g.Add(2)
		go func() { defer g.Done(); cw.Start(context.Background()) }()
		go func() { defer g.Done(); cw.Stop() }()
		g.Wait()
		s.embedderMu.RLock()
		wake := s.embeddingWake
		s.embedderMu.RUnlock()
		if wake != nil {
			t.Fatalf("iteration %d: s.embeddingWake remained non-nil after concurrent Start/Stop", i)
		}
	}
}

func TestEmbeddingWorker_ImportSyncAndStrengthenedCAS(t *testing.T) {
	t.Run("import_and_pulled_mutation_clear_stale_embeddings", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-sync", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-sync",
			Type:      "decision",
			Title:     "Original",
			Content:   "original body",
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&syncID); err != nil {
			t.Fatal(err)
		}
		if err := s.SetObservationEmbedding(obsID, "m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}

		proj := "proj-a"
		if _, err := s.Import(&ExportData{
			Sessions: []Session{{ID: "s-sync", Project: "proj-a", Directory: "/tmp/proj-a", StartedAt: "2026-01-01 00:00:00"}},
			Observations: []Observation{{
				SyncID:    syncID,
				SessionID: "s-sync",
				Type:      "decision",
				Title:     "Imported Title",
				Content:   "imported updated body",
				Project:   &proj,
				Scope:     "project",
				CreatedAt: "2026-01-01 00:00:00",
				UpdatedAt: "2099-01-01 00:00:00",
			}},
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		var embLen sql.NullInt64
		if err := s.db.QueryRow(`SELECT length(embedding) FROM observations WHERE id = ?`, obsID).Scan(&embLen); err != nil {
			t.Fatal(err)
		}
		if embLen.Valid && embLen.Int64 > 0 {
			t.Fatalf("expected Import content edit to clear embedding, got %d bytes", embLen.Int64)
		}

		// Re-seed embedding and verify ApplyPulledMutation content change also clears it.
		if err := s.SetObservationEmbedding(obsID, "m1", []float32{1, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, last_pulled_seq) VALUES ('cloud:proj-a', 'idle', 0)`); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyPulledMutation("cloud:proj-a", SyncMutation{
			Seq:       1,
			Entity:    SyncEntityObservation,
			EntityKey: syncID,
			Op:        SyncOpUpsert,
			Project:   "proj-a",
			Payload:   `{"sync_id":"` + syncID + `","session_id":"s-sync","type":"decision","title":"Synced Title","content":"synced updated body","project":"proj-a","scope":"project","updated_at":"2099-01-02 00:00:00"}`,
		}); err != nil {
			t.Fatalf("ApplyPulledMutation: %v", err)
		}
		if err := s.db.QueryRow(`SELECT length(embedding) FROM observations WHERE id = ?`, obsID).Scan(&embLen); err != nil {
			t.Fatal(err)
		}
		if embLen.Valid && embLen.Int64 > 0 {
			t.Fatalf("expected ApplyPulledMutation content edit to clear embedding, got %d bytes", embLen.Int64)
		}
	})

	t.Run("cas_rejects_concurrent_set_embedding_and_case_whitespace_edit", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-cas2", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-cas2",
			Type:      "note",
			Title:     "Same Title",
			Content:   "hello world",
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Part A: concurrent SetObservationEmbedding with a different model must not be overwritten.
		enteredA := make(chan struct{})
		releaseA := make(chan struct{})
		var onceA sync.Once
		embA := &fakeWorkerEmbedder{
			model: "model-a",
			fn: func(_ context.Context, _ []string) ([][]float32, error) {
				onceA.Do(func() { close(enteredA) })
				<-releaseA
				return [][]float32{{1, 0, 0, 0}}, nil
			},
		}
		cfg := fastWorkerConfig()
		cfg.PollInterval = 10 * time.Second
		wA := NewEmbeddingWorker(s, embA, cfg)
		wA.Start(context.Background())
		<-enteredA
		if err := s.SetObservationEmbedding(obsID, "model-b", []float32{0, 1, 0, 0}); err != nil {
			t.Fatal(err)
		}
		close(releaseA)
		waitForCondition(t, 2*time.Second, func() bool {
			return wA.Stats().StaleSkipped >= 1
		}, "CAS skipped overwrite after concurrent SetObservationEmbedding")
		wA.Stop()
		var gotModel string
		if err := s.db.QueryRow(`SELECT embedding_model FROM observations WHERE id = ?`, obsID).Scan(&gotModel); err != nil {
			t.Fatal(err)
		}
		if gotModel != "model-b" {
			t.Fatalf("expected concurrent model-b preserved, got %q", gotModel)
		}

		// Part B: case/whitespace-only edit preserves normalized_hash but updates updated_at and clears embedding.
		if _, err := s.db.Exec(`UPDATE observations SET embedding = NULL, embedding_model = NULL, embedding_created_at = NULL WHERE id = ?`, obsID); err != nil {
			t.Fatal(err)
		}
		enteredB := make(chan struct{})
		releaseB := make(chan struct{})
		var onceB sync.Once
		embB := &fakeWorkerEmbedder{
			model: "model-a",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				if len(inputs) == 1 && inputs[0] == "Same Title\nhello world" {
					onceB.Do(func() { close(enteredB) })
					<-releaseB
					return [][]float32{{1, 0, 0, 0}}, nil
				}
				return [][]float32{{0, 0, 1, 0}}, nil
			},
		}
		wB := NewEmbeddingWorker(s, embB, cfg)
		wB.Start(context.Background())
		<-enteredB
		time.Sleep(15 * time.Millisecond)
		newText := "HELLO   WORLD"
		if _, err := s.UpdateObservation(obsID, UpdateObservationParams{Content: &newText}); err != nil {
			t.Fatal(err)
		}
		close(releaseB)
		waitForCondition(t, 2*time.Second, func() bool {
			st := wB.Stats()
			return st.StaleSkipped >= 1 && st.EmbeddedTotal >= 1
		}, "CAS skipped stale case/whitespace edit and re-embedded")
		wB.Stop()
		var blob []byte
		if err := s.db.QueryRow(`SELECT embedding FROM observations WHERE id = ?`, obsID).Scan(&blob); err != nil {
			t.Fatal(err)
		}
		vec, err := embed.DecodeVector(blob)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(float64(vec[2]-1.0)) > 1e-5 {
			t.Fatalf("expected updated vector [0 0 1 0], got %v", vec)
		}
	})

	t.Run("cas_rejects_pulled_case_whitespace_edit_with_omitted_updated_at", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-cas3", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-cas3",
			Type:      "note",
			Title:     "Sync CAS",
			Content:   "hello world",
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		var syncID string
		if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&syncID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, last_pulled_seq) VALUES ('cloud:proj-a', 'idle', 0)`); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		emb := &fakeWorkerEmbedder{
			model: "model-c",
			fn: func(_ context.Context, inputs []string) ([][]float32, error) {
				if len(inputs) == 1 && inputs[0] == "Sync CAS\nhello world" {
					once.Do(func() { close(entered) })
					<-release
					return [][]float32{{1, 0, 0, 0}}, nil
				}
				return [][]float32{{0, 0, 0, 1}}, nil
			},
		}
		cfg := fastWorkerConfig()
		cfg.PollInterval = 10 * time.Second
		w := NewEmbeddingWorker(s, emb, cfg)
		w.Start(context.Background())
		<-entered
		// Omitted updated_at preserves existing.UpdatedAt while normalized_hash stays identical.
		if err := s.ApplyPulledMutation("cloud:proj-a", SyncMutation{
			Seq:       1,
			Entity:    SyncEntityObservation,
			EntityKey: syncID,
			Op:        SyncOpUpsert,
			Project:   "proj-a",
			Payload:   `{"sync_id":"` + syncID + `","session_id":"s-cas3","type":"note","title":"Sync CAS","content":"HELLO   WORLD","project":"proj-a","scope":"project"}`,
		}); err != nil {
			t.Fatalf("ApplyPulledMutation: %v", err)
		}
		close(release)
		waitForCondition(t, 2*time.Second, func() bool {
			st := w.Stats()
			return st.StaleSkipped >= 1 && st.EmbeddedTotal >= 1
		}, "CAS skipped stale pulled case/whitespace edit with omitted updated_at")
		w.Stop()
		var blob []byte
		if err := s.db.QueryRow(`SELECT embedding FROM observations WHERE id = ?`, obsID).Scan(&blob); err != nil {
			t.Fatal(err)
		}
		vec, err := embed.DecodeVector(blob)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(float64(vec[3]-1.0)) > 1e-5 {
			t.Fatalf("expected updated vector [0 0 0 1], got %v", vec)
		}
	})
}
