package store

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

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
}
