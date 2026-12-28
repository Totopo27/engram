package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

const (
	defaultEmbeddingWorkerBatchSize = 16
	maxEmbeddingWorkerBatchSize     = 64
	defaultEmbeddingWorkerDebounce  = 500 * time.Millisecond
	defaultEmbeddingWorkerPoll      = 30 * time.Second
	defaultEmbeddingWorkerTimeout   = 10 * time.Second
	defaultEmbeddingWorkerMinRetry  = 2 * time.Second
	defaultEmbeddingWorkerMaxRetry  = 5 * time.Minute
)

// EmbeddingWorkerConfig configures the optional background embedding worker.
type EmbeddingWorkerConfig struct {
	BatchSize      int
	Debounce       time.Duration
	PollInterval   time.Duration
	BatchTimeout   time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// DefaultEmbeddingWorkerConfig returns conservative defaults for background embedding.
func DefaultEmbeddingWorkerConfig() EmbeddingWorkerConfig {
	return EmbeddingWorkerConfig{
		BatchSize:      defaultEmbeddingWorkerBatchSize,
		Debounce:       defaultEmbeddingWorkerDebounce,
		PollInterval:   defaultEmbeddingWorkerPoll,
		BatchTimeout:   defaultEmbeddingWorkerTimeout,
		InitialBackoff: defaultEmbeddingWorkerMinRetry,
		MaxBackoff:     defaultEmbeddingWorkerMaxRetry,
	}
}

func normalizeEmbeddingWorkerConfig(cfg EmbeddingWorkerConfig) EmbeddingWorkerConfig {
	def := DefaultEmbeddingWorkerConfig()
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = def.BatchSize
	}
	if cfg.BatchSize > maxEmbeddingWorkerBatchSize {
		cfg.BatchSize = maxEmbeddingWorkerBatchSize
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = def.Debounce
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = def.PollInterval
	}
	if cfg.BatchTimeout <= 0 {
		cfg.BatchTimeout = def.BatchTimeout
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = def.InitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = def.MaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}
	return cfg
}

// EmbeddingWorkerStats exposes a thread-safe snapshot of worker progress.
type EmbeddingWorkerStats struct {
	Running             bool      `json:"running"`
	Model               string    `json:"model"`
	BatchesProcessed    int64     `json:"batches_processed"`
	EmbeddedTotal       int64     `json:"embedded_total"`
	StaleSkipped        int64     `json:"stale_skipped"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	LastError           string    `json:"last_error,omitempty"`
	LastRunAt           time.Time `json:"last_run_at,omitempty"`
}

// setEmbeddingWake attaches or clears the post-commit wake callback for the background worker.
func (s *Store) setEmbeddingWake(fn func()) {
	if s == nil {
		return
	}
	s.embedderMu.Lock()
	s.embeddingWake = fn
	s.embedderMu.Unlock()
}

// notifyEmbeddingNeeded invokes the registered wake callback outside s.embedderMu.
func (s *Store) notifyEmbeddingNeeded() {
	if s == nil {
		return
	}
	s.embedderMu.RLock()
	fn := s.embeddingWake
	s.embedderMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// EmbeddingWorker asynchronously embeds active observations missing a vector
// for embedder.Model() using optimistic CAS writes and exponential backoff.
type EmbeddingWorker struct {
	store    *Store
	embedder embed.Embedder
	model    string
	cfg      EmbeddingWorkerConfig

	wakeCh chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	started bool
	stopped bool
	cancel  context.CancelFunc
	stats   EmbeddingWorkerStats
}

// NewEmbeddingWorker constructs an EmbeddingWorker (no goroutines until Start).
func NewEmbeddingWorker(s *Store, embedder embed.Embedder, cfg EmbeddingWorkerConfig) *EmbeddingWorker {
	var model string
	if embedder != nil {
		model = strings.TrimSpace(embedder.Model())
	}
	return &EmbeddingWorker{
		store:    s,
		embedder: embedder,
		model:    model,
		cfg:      normalizeEmbeddingWorkerConfig(cfg),
		wakeCh:   make(chan struct{}, 1),
		stats: EmbeddingWorkerStats{
			Model: model,
		},
	}
}

// Start launches the background loop once. It is a no-op when disabled or misconfigured.
func (w *EmbeddingWorker) Start(ctx context.Context) {
	if w == nil || w.store == nil || w.embedder == nil || w.model == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	if w.started || w.stopped {
		w.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	w.started = true
	w.cancel = cancel
	w.stats.Running = true
	// Register wg and wake hook before unlocking so a concurrent Stop() never leaves a stale callback.
	w.wg.Add(1)
	w.store.setEmbeddingWake(w.Notify)
	w.mu.Unlock()

	go w.run(runCtx)
	// Trigger an initial drain for any pre-existing unembedded observations.
	w.Notify()
}

// Notify wakes the worker without blocking. wakeCh is never closed.
func (w *EmbeddingWorker) Notify() {
	if w == nil || w.wakeCh == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// Stop detaches the store wake hook, cancels the loop, and waits for exit.
func (w *EmbeddingWorker) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		w.wg.Wait()
		return
	}
	w.stopped = true
	cancel := w.cancel
	if w.store != nil && w.started {
		w.store.setEmbeddingWake(nil)
	}
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()

	w.mu.Lock()
	w.stats.Running = false
	w.mu.Unlock()
}

// Stats returns a snapshot of worker counters and health.
func (w *EmbeddingWorker) Stats() EmbeddingWorkerStats {
	if w == nil {
		return EmbeddingWorkerStats{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

func stopAndDrainTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (w *EmbeddingWorker) backoffDelay(failures int) time.Duration {
	if failures <= 1 {
		return w.cfg.InitialBackoff
	}
	shift := failures - 1
	if shift > 16 {
		shift = 16
	}
	delay := w.cfg.InitialBackoff << shift
	if delay <= 0 || delay > w.cfg.MaxBackoff {
		return w.cfg.MaxBackoff
	}
	return delay
}

func (w *EmbeddingWorker) run(ctx context.Context) {
	defer func() {
		w.mu.Lock()
		w.stats.Running = false
		w.mu.Unlock()
		w.wg.Done()
	}()

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
		backoffTimer  *time.Timer
		backoffC      <-chan time.Time
		pollTicker    = time.NewTicker(w.cfg.PollInterval)
		failures      int
	)
	defer pollTicker.Stop()
	defer func() {
		stopAndDrainTimer(debounceTimer)
		stopAndDrainTimer(backoffTimer)
	}()

	armDebounce := func() {
		if debounceC != nil {
			return
		}
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(w.cfg.Debounce)
		} else {
			stopAndDrainTimer(debounceTimer)
			debounceTimer.Reset(w.cfg.Debounce)
		}
		debounceC = debounceTimer.C
	}

	armBackoff := func(d time.Duration) {
		if backoffTimer == nil {
			backoffTimer = time.NewTimer(d)
		} else {
			stopAndDrainTimer(backoffTimer)
			backoffTimer.Reset(d)
		}
		backoffC = backoffTimer.C
	}

	disarmDebounce := func() {
		stopAndDrainTimer(debounceTimer)
		debounceC = nil
	}

	runCycle := func() {
		if ctx.Err() != nil {
			return
		}
		if err := w.drainOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			disarmDebounce()
			armBackoff(w.backoffDelay(failures))
			return
		}
		failures = 0
		stopAndDrainTimer(backoffTimer)
		backoffC = nil
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
			// Suppress wake bursts while backing off to prevent retry storms.
			if failures > 0 {
				continue
			}
			armDebounce()
		case <-debounceC:
			debounceC = nil
			runCycle()
		case <-backoffC:
			backoffC = nil
			runCycle()
		case <-pollTicker.C:
			if failures > 0 {
				continue
			}
			runCycle()
		}
	}
}

func (w *EmbeddingWorker) drainOnce(ctx context.Context) error {
	var dims int
	var existingLen sql.NullInt64
	dimSQL := `SELECT length(embedding) FROM observations WHERE deleted_at IS NULL AND embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ? LIMIT 1`
	if err := w.store.db.QueryRowContext(ctx, dimSQL, w.model).Scan(&existingLen); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return w.recordFailure(ctx, err)
	}
	if existingLen.Valid && existingLen.Int64 > 0 && existingLen.Int64%4 == 0 {
		dims = int(existingLen.Int64 / 4)
	}

	var lastID int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		batchSQL := `SELECT id, title, content, COALESCE(normalized_hash, ''), COALESCE(updated_at, ''), COALESCE(embedding_model, ''), COALESCE(embedding_created_at, '') FROM observations
			WHERE deleted_at IS NULL
			  AND id > ?
			  AND (embedding IS NULL OR length(embedding) = 0 OR embedding_model IS NULL OR embedding_model != ?)
			ORDER BY id ASC LIMIT ?`

		rows, err := w.store.db.QueryContext(ctx, batchSQL, lastID, w.model, w.cfg.BatchSize)
		if err != nil {
			return w.recordFailure(ctx, err)
		}
		batch := make([]backfillRow, 0, w.cfg.BatchSize)
		for rows.Next() {
			var r backfillRow
			if err := rows.Scan(&r.id, &r.title, &r.content, &r.normalizedHash, &r.updatedAt, &r.embeddingModel, &r.embeddingCreatedAt); err != nil {
				_ = rows.Close()
				return w.recordFailure(ctx, err)
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return w.recordFailure(ctx, err)
		}
		_ = rows.Close()

		if len(batch) == 0 {
			w.recordSuccess(0, 0, false)
			return nil
		}
		lastID = batch[len(batch)-1].id

		inputs := make([]string, len(batch))
		for i, r := range batch {
			inputs[i] = formatEmbeddingInput(r.title, r.content)
		}

		// Execute HTTP embedding strictly outside any SQLite transaction or open rows.
		batchCtx, cancel := context.WithTimeout(ctx, w.cfg.BatchTimeout)
		vecs, err := w.embedder.Embed(batchCtx, inputs)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return w.recordFailure(ctx, err)
		}
		if len(vecs) != len(batch) {
			return w.recordFailure(ctx, &embed.EmbedError{
				Reason:  embed.ReasonInvalidResponse,
				Message: fmt.Sprintf("expected %d embeddings, got %d", len(batch), len(vecs)),
			})
		}

		blobs := make([][]byte, len(batch))
		for i, vec := range vecs {
			if len(vec) == 0 {
				return w.recordFailure(ctx, &embed.EmbedError{
					Reason:  embed.ReasonInvalidResponse,
					Message: "empty embedding vector",
				})
			}
			if dims == 0 {
				dims = len(vec)
			} else if len(vec) != dims {
				return w.recordFailure(ctx, &embed.EmbedError{
					Reason:  embed.ReasonDimensionMismatch,
					Message: fmt.Sprintf("expected %d dimensions for model %q, got %d", dims, w.model, len(vec)),
				})
			}
			blob, err := embed.EncodeVector(vec)
			if err != nil {
				return w.recordFailure(ctx, err)
			}
			blobs[i] = blob
		}

		ts := Now()
		var embedded, skipped int64
		if err := w.store.withTx(func(tx *sql.Tx) error {
			embedded, skipped = 0, 0
			for i, r := range batch {
				res, err := w.store.execHook(tx,
					`UPDATE observations
					 SET embedding = ?, embedding_model = ?, embedding_created_at = ?
					 WHERE id = ? AND deleted_at IS NULL
					   AND title = ?
					   AND content = ?
					   AND COALESCE(normalized_hash, '') = ?
					   AND COALESCE(updated_at, '') = ?
					   AND COALESCE(embedding_model, '') = ?
					   AND COALESCE(embedding_created_at, '') = ?`,
					blobs[i], w.model, ts, r.id, r.title, r.content, r.normalizedHash, r.updatedAt, r.embeddingModel, r.embeddingCreatedAt,
				)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				if n > 0 {
					embedded += n
				} else {
					skipped++
				}
			}
			return nil
		}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return w.recordFailure(ctx, err)
		}

		w.recordSuccess(embedded, skipped, true)

		if len(batch) < w.cfg.BatchSize {
			return nil
		}
	}
}

func (w *EmbeddingWorker) recordSuccess(embedded, skipped int64, countBatch bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if countBatch {
		w.stats.BatchesProcessed++
	}
	w.stats.EmbeddedTotal += embedded
	w.stats.StaleSkipped += skipped
	w.stats.ConsecutiveFailures = 0
	w.stats.LastError = ""
	w.stats.LastRunAt = time.Now().UTC()
}

func (w *EmbeddingWorker) recordFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	msg := err.Error()
	w.mu.Lock()
	w.stats.ConsecutiveFailures++
	failures := w.stats.ConsecutiveFailures
	w.stats.LastError = msg
	w.stats.LastRunAt = time.Now().UTC()
	w.mu.Unlock()

	if failures&(failures-1) == 0 {
		log.Printf("[embeddings] background worker failure #%d (model=%s): %s", failures, w.model, msg)
	}
	return err
}
