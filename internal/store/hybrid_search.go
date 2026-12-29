package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
)

const (
	SearchModeHybrid          = "hybrid"
	SearchModeLexicalFallback = "lexical_fallback"

	defaultBackfillBatchSize = 64
	maxBackfillBatchSize     = 256
	maxEmbeddingInputRunes   = 4000
	rrfConstantK             = 60.0
	symbolFTSWeight          = 2.5
	minVectorCosine          = 0.25
	defaultHybridPoolMin     = 30
	maxHybridPoolSize        = 60
	maxCachedVectors         = 25_000
)

// vectorScanCache caches active observation metadata and flat contiguous float32
// vectors for the active embedding model. It is lazily initialized on first hybrid
// search and invalidated via SQLite PRAGMA data_version + total_changes().
type vectorScanCache struct {
	model        string
	dataVersion  int64
	totalChanges int64
	entries      []cachedVecEntry
	vecSlab      []float32
}

type cachedVecEntry struct {
	id         int64
	typ        string
	project    string // normalized lowercase
	scope      string // normalized
	org        string
	hasExpiry  bool
	expiresAt  time.Time
	hasSameMod bool
	hasOther   bool
	vecOffset  int
	vecLen     int
}

// SearchMeta reports how a hybrid search executed and why it fell back, if applicable.
type SearchMeta struct {
	SearchMode     string `json:"search_mode"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	Model          string `json:"model,omitempty"`
	EmbeddedCount  int    `json:"embedded_count,omitempty"`
	CandidateCount int    `json:"candidate_count,omitempty"`
}

// BackfillOptions controls CLI/programmatic embedding backfill runs.
type BackfillOptions struct {
	Project   string
	BatchSize int
}

// BackfillResult summarizes a completed embedding backfill run.
type BackfillResult struct {
	Model    string `json:"model"`
	Scanned  int    `json:"scanned"`
	Embedded int    `json:"embedded"`
	Skipped  int    `json:"skipped"`
	Dims     int    `json:"dims"`
}

// SetEmbedder attaches an optional Embedder for hybrid search.
// Passing nil disables hybrid search, clears any vector min-score override, and drops cached vectors.
func (s *Store) SetEmbedder(e embed.Embedder) {
	s.embedderMu.Lock()
	s.embedder = e
	if e == nil {
		s.hasMinVecScore = false
		s.minVecScore = 0
	}
	s.embedderMu.Unlock()
	if e == nil {
		s.vectorCacheMu.Lock()
		s.vectorCache = nil
		s.vectorCacheMu.Unlock()
	}
}

// SetVectorMinScore configures an optional fixed cosine threshold in [-1, 1]
// overriding self-calibrated vector abstention. Passing enabled=false restores
// self-calibration; non-finite or out-of-range values are ignored when enabled.
func (s *Store) SetVectorMinScore(minScore float32, enabled bool) {
	s.embedderMu.Lock()
	defer s.embedderMu.Unlock()
	if !enabled {
		s.hasMinVecScore = false
		s.minVecScore = 0
		return
	}
	v := float64(minScore)
	if math.IsNaN(v) || math.IsInf(v, 0) || v < -1.0 || v > 1.0 {
		return
	}
	s.hasMinVecScore = true
	s.minVecScore = minScore
}

func (s *Store) vectorMinScoreOverride() (float32, bool) {
	s.embedderMu.RLock()
	defer s.embedderMu.RUnlock()
	return s.minVecScore, s.hasMinVecScore
}

// Embedder returns the currently attached Embedder, or nil when disabled.
func (s *Store) Embedder() embed.Embedder {
	s.embedderMu.RLock()
	e := s.embedder
	s.embedderMu.RUnlock()
	return e
}

// SetObservationEmbedding stores a normalized little-endian float32 embedding locally.
// Embedding columns are strictly local-only and never enqueue sync_mutations.
func (s *Store) SetObservationEmbedding(id int64, model string, vec []float32) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return &embed.EmbedError{Reason: embed.ReasonNotConfigured, Message: "embedding model is required"}
	}
	blob, err := embed.EncodeVector(vec)
	if err != nil {
		return err
	}
	res, err := s.execHook(s.db,
		`UPDATE observations
		 SET embedding = ?, embedding_model = ?, embedding_created_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		blob, model, Now(), id,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrObservationNotFound
	}
	return nil
}

type backfillRow struct {
	id                 int64
	title              string
	content            string
	normalizedHash     string
	updatedAt          string
	embeddingModel     string
	embeddingCreatedAt string
}

// BackfillEmbeddings computes and persists local embeddings for active observations
// missing a vector for embedder.Model(). It is idempotent and never modifies sync_mutations.
func (s *Store) BackfillEmbeddings(ctx context.Context, embedder embed.Embedder, opts BackfillOptions) (*BackfillResult, error) {
	if embedder == nil || strings.TrimSpace(embedder.Model()) == "" {
		return nil, &embed.EmbedError{Reason: embed.ReasonNotConfigured, Message: "embedding provider and model are required"}
	}
	model := strings.TrimSpace(embedder.Model())
	project, _ := NormalizeProject(opts.Project)
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBackfillBatchSize
	}
	if batchSize > maxBackfillBatchSize {
		batchSize = maxBackfillBatchSize
	}

	result := &BackfillResult{Model: model}

	// Inspect any existing vector dimension stored globally under this model to prevent silent drift.
	var existingLen sql.NullInt64
	dimSQL := `SELECT length(embedding) FROM observations WHERE deleted_at IS NULL AND embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ? LIMIT 1`
	if err := s.db.QueryRowContext(ctx, dimSQL, model).Scan(&existingLen); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if existingLen.Valid && existingLen.Int64 > 0 && existingLen.Int64%4 == 0 {
		result.Dims = int(existingLen.Int64 / 4)
	}

	// Count already-embedded active rows for this model.
	skipSQL := `SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL AND embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ?`
	skipArgs := []any{model}
	if project != "" {
		skipSQL += " AND LOWER(project) = ?"
		skipArgs = append(skipArgs, project)
	}
	if err := s.db.QueryRowContext(ctx, skipSQL, skipArgs...).Scan(&result.Skipped); err != nil {
		return nil, err
	}

	var lastID int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batchSQL := `SELECT id, title, content, COALESCE(normalized_hash, ''), COALESCE(updated_at, ''), COALESCE(embedding_model, ''), COALESCE(embedding_created_at, '') FROM observations
			WHERE deleted_at IS NULL
			  AND id > ?
			  AND (embedding IS NULL OR length(embedding) = 0 OR embedding_model IS NULL OR embedding_model != ?)`
		batchArgs := []any{lastID, model}
		if project != "" {
			batchSQL += " AND LOWER(project) = ?"
			batchArgs = append(batchArgs, project)
		}
		batchSQL += " ORDER BY id ASC LIMIT ?"
		batchArgs = append(batchArgs, batchSize)

		rows, err := s.db.QueryContext(ctx, batchSQL, batchArgs...)
		if err != nil {
			return nil, err
		}
		batch := make([]backfillRow, 0, batchSize)
		for rows.Next() {
			var r backfillRow
			if err := rows.Scan(&r.id, &r.title, &r.content, &r.normalizedHash, &r.updatedAt, &r.embeddingModel, &r.embeddingCreatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()

		if len(batch) == 0 {
			break
		}
		lastID = batch[len(batch)-1].id
		result.Scanned += len(batch)

		inputs := make([]string, len(batch))
		for i, r := range batch {
			inputs[i] = formatEmbeddingInput(r.title, r.content)
		}
		vecs, err := embedder.Embed(ctx, inputs)
		if err != nil {
			return nil, err
		}
		if len(vecs) != len(batch) {
			return nil, &embed.EmbedError{
				Reason:  embed.ReasonInvalidResponse,
				Message: fmt.Sprintf("expected %d embeddings, got %d", len(batch), len(vecs)),
			}
		}

		blobs := make([][]byte, len(batch))
		for i, vec := range vecs {
			if len(vec) == 0 {
				return nil, &embed.EmbedError{Reason: embed.ReasonInvalidResponse, Message: "empty embedding vector"}
			}
			if result.Dims == 0 {
				result.Dims = len(vec)
			} else if len(vec) != result.Dims {
				return nil, &embed.EmbedError{
					Reason:  embed.ReasonDimensionMismatch,
					Message: fmt.Sprintf("expected %d dimensions for model %q, got %d", result.Dims, model, len(vec)),
				}
			}
			blob, err := embed.EncodeVector(vec)
			if err != nil {
				return nil, err
			}
			blobs[i] = blob
		}

		ts := Now()
		var embeddedInBatch int
		if err := s.withTx(func(tx *sql.Tx) error {
			embeddedInBatch = 0
			for i, r := range batch {
				res, err := s.execHook(tx,
					`UPDATE observations
					 SET embedding = ?, embedding_model = ?, embedding_created_at = ?
					 WHERE id = ? AND deleted_at IS NULL
					   AND title = ?
					   AND content = ?
					   AND COALESCE(normalized_hash, '') = ?
					   AND COALESCE(updated_at, '') = ?
					   AND COALESCE(embedding_model, '') = ?
					   AND COALESCE(embedding_created_at, '') = ?`,
					blobs[i], model, ts, r.id, r.title, r.content, r.normalizedHash, r.updatedAt, r.embeddingModel, r.embeddingCreatedAt,
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					embeddedInBatch += int(n)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		result.Embedded += embeddedInBatch
	}

	return result, nil
}

func formatEmbeddingInput(title, content string) string {
	title = strings.TrimSpace(title)
	content = strings.TrimSpace(content)
	var combined string
	switch {
	case title == "":
		combined = content
	case content == "":
		combined = title
	default:
		combined = title + "\n" + content
	}
	if utf8.RuneCountInString(combined) <= maxEmbeddingInputRunes {
		return combined
	}
	var count int
	for idx := range combined {
		if count == maxEmbeddingInputRunes {
			return combined[:idx]
		}
		count++
	}
	return combined
}

type scoredVecHit struct {
	id  int64
	cos float32
}

type hybridMetaRow struct {
	preview        SearchPreviewResult
	updatedAt      string
	lastSeenAt     *string
	revisionCount  int
	duplicateCount int
}

// SearchHybridPreviewsContext combines FTS5 lexical candidates with exact linear cosine
// scan over prefiltered local float32 vectors via Reciprocal Rank Fusion (RRF, k=60).
// Every error or coverage gap degrades explicitly to FTS5 with a deterministic fallback_reason.
func (s *Store) SearchHybridPreviewsContext(ctx context.Context, query string, opts SearchOptions) ([]SearchPreviewResult, SearchMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, SearchMeta{}, err
	}
	switch opts.MatchMode {
	case "", "all", "any":
	default:
		return nil, SearchMeta{}, fmt.Errorf("invalid match_mode %q: must be \"all\" or \"any\"", opts.MatchMode)
	}
	if err := validateFTSQueryLength(query); err != nil {
		return nil, SearchMeta{}, err
	}

	opts.Project, _ = NormalizeProject(opts.Project)
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > s.cfg.MaxSearchResults {
		limit = s.cfg.MaxSearchResults
	}

	embedder := s.Embedder()
	if embedder == nil || strings.TrimSpace(embedder.Model()) == "" {
		hits, err := s.SearchPreviewsContext(ctx, query, opts)
		return hits, SearchMeta{
			SearchMode:     SearchModeLexicalFallback,
			FallbackReason: embed.ReasonNotConfigured,
		}, err
	}
	model := strings.TrimSpace(embedder.Model())

	fallback := func(reason string, embeddedCount, candidateCount int) ([]SearchPreviewResult, SearchMeta, error) {
		hits, err := s.SearchPreviewsContext(ctx, query, opts)
		return hits, SearchMeta{
			SearchMode:     SearchModeLexicalFallback,
			FallbackReason: reason,
			Model:          model,
			EmbeddedCount:  embeddedCount,
			CandidateCount: candidateCount,
		}, err
	}

	queryVecs, err := embedder.Embed(ctx, []string{query})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, context.DeadlineExceeded) {
			return nil, SearchMeta{}, ctxErr
		}
		return fallback(embed.FallbackReason(err), 0, 0)
	}
	if len(queryVecs) != 1 || len(queryVecs[0]) == 0 {
		return fallback(embed.ReasonInvalidResponse, 0, 0)
	}
	queryVec, err := embed.Normalize(queryVecs[0])
	if err != nil {
		return fallback(embed.FallbackReason(err), 0, 0)
	}

	poolSize := min(max(defaultHybridPoolMin, limit*3), maxHybridPoolSize)
	now := time.Now().UTC()

	overrideScore, hasOverride := s.vectorMinScoreOverride()
	scanMinCos := float32(minVectorCosine)
	calibrate := true
	if hasOverride {
		scanMinCos = overrideScore
		calibrate = false
	}

	totalEligible, embeddedCount, otherModelCount, vecHits, dimMismatch, vecStats, vecSnap, err := s.scanVectorsWithCache(ctx, opts, model, queryVec, poolSize, scanMinCos, calibrate, now)
	if err != nil {
		return nil, SearchMeta{}, err
	}
	if hasOverride {
		vecStats.calibrated = true
		vecStats.threshold = overrideScore
		vecStats.corrobThreshold = overrideScore
	}
	if embeddedCount == 0 {
		if otherModelCount > 0 {
			return fallback(embed.ReasonModelMismatch, embeddedCount, totalEligible)
		}
		return fallback(embed.ReasonInsufficientCoverage, embeddedCount, totalEligible)
	}
	if totalEligible > 0 && embeddedCount*2 < totalEligible {
		return fallback(embed.ReasonInsufficientCoverage, embeddedCount, totalEligible)
	}
	if dimMismatch {
		return fallback(embed.ReasonDimensionMismatch, embeddedCount, totalEligible)
	}

	ftsIDs, directTopicKey, fullMatchIDs, err := s.searchLexicalIDPool(ctx, query, opts, poolSize)
	if err != nil {
		return nil, SearchMeta{}, err
	}

	vecRank := make(map[int64]int, len(vecHits))
	for i, hit := range vecHits {
		vecRank[hit.id] = i + 1
	}

	isSymbol := isCodeOrSymbolQuery(query)
	if vecStats.calibrated && !isSymbol && len(vecHits) == 0 && len(fullMatchIDs) == 0 && len(directTopicKey) == 0 && len(ftsIDs) > 0 {
		candCos, cosErr := s.lookupCandidateCosines(ctx, vecSnap, model, queryVec, ftsIDs)
		if cosErr != nil {
			return nil, SearchMeta{}, cosErr
		}
		filteredFTS := make([]int64, 0, len(ftsIDs))
		for _, id := range ftsIDs {
			if cos, ok := candCos[id]; ok && cos < vecStats.corrobThreshold {
				continue
			}
			filteredFTS = append(filteredFTS, id)
		}
		ftsIDs = filteredFTS
	}

	// Collect unique candidate IDs from both ranked lists.
	ftsRank := make(map[int64]int, len(ftsIDs))
	candidateIDs := make([]int64, 0, len(ftsIDs)+len(vecHits))
	seen := make(map[int64]bool, len(ftsIDs)+len(vecHits))
	for i, id := range ftsIDs {
		ftsRank[id] = i + 1
		if !seen[id] {
			seen[id] = true
			candidateIDs = append(candidateIDs, id)
		}
	}
	for _, hit := range vecHits {
		if !seen[hit.id] {
			seen[hit.id] = true
			candidateIDs = append(candidateIDs, hit.id)
		}
	}

	meta := SearchMeta{
		SearchMode:     SearchModeHybrid,
		Model:          model,
		EmbeddedCount:  embeddedCount,
		CandidateCount: totalEligible,
	}
	if len(candidateIDs) == 0 {
		return []SearchPreviewResult{}, meta, nil
	}

	hydrated, err := s.hydrateHybridCandidates(ctx, candidateIDs)
	if err != nil {
		return nil, SearchMeta{}, err
	}

	type fusedItem struct {
		result  SearchPreviewResult
		score   float64
		tieKey  string
		exactID int64
	}
	fused := make([]fusedItem, 0, len(hydrated))
	for _, id := range candidateIDs {
		row, ok := hydrated[id]
		if !ok {
			continue
		}
		wFTS := 1.0
		if directTopicKey[id] || (isSymbol && fullMatchIDs[id]) {
			wFTS = symbolFTSWeight
		}
		rrf := 0.0
		if r := ftsRank[id]; r > 0 {
			rrf += wFTS / (rrfConstantK + float64(r))
		}
		if r := vecRank[id]; r > 0 {
			rrf += 1.0 / (rrfConstantK + float64(r))
		}
		finalScore := rrf * hybridMetadataMultiplier(row, now)
		res := row.preview
		res.Rank = -finalScore
		tieKey := res.SyncID
		if tieKey == "" {
			tieKey = fmt.Sprintf("%020d", res.ID)
		}
		fused = append(fused, fusedItem{
			result:  res,
			score:   finalScore,
			tieKey:  tieKey,
			exactID: res.ID,
		})
	}

	sort.Slice(fused, func(i, j int) bool {
		if fused[i].score != fused[j].score {
			return fused[i].score > fused[j].score
		}
		if fused[i].tieKey != fused[j].tieKey {
			return fused[i].tieKey < fused[j].tieKey
		}
		return fused[i].exactID < fused[j].exactID
	})

	if len(fused) > limit {
		fused = fused[:limit]
	}
	results := make([]SearchPreviewResult, len(fused))
	for i, item := range fused {
		results[i] = item.result
	}
	return results, meta, nil
}

// SearchHybridContext mirrors SearchHybridPreviewsContext for full Observation rows
// (used by default non-compact HTTP /search callers). When hybrid search degrades to
// lexical fallback for any reason, it delegates directly to SearchContext so fallback
// behavior matches pure FTS5 identically.
func (s *Store) SearchHybridContext(ctx context.Context, query string, opts SearchOptions) ([]SearchResult, SearchMeta, error) {
	previews, meta, err := s.SearchHybridPreviewsContext(ctx, query, opts)
	if err != nil {
		return nil, meta, err
	}
	if meta.SearchMode != SearchModeHybrid {
		hits, searchErr := s.SearchContext(ctx, query, opts)
		return hits, meta, searchErr
	}
	if len(previews) == 0 {
		return []SearchResult{}, meta, nil
	}

	placeholders := make([]string, len(previews))
	args := make([]any, len(previews))
	for i, p := range previews {
		placeholders[i] = "?"
		args[i] = p.ID
	}
	sqlQ := `SELECT ` + observationSelectColumns + ` FROM observations WHERE deleted_at IS NULL AND id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, sqlQ, args...)
	if err != nil {
		return nil, SearchMeta{}, err
	}
	defer func() { _ = rows.Close() }()

	byID := make(map[int64]SearchResult, len(previews))
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, SearchMeta{}, err
		}
		var sr SearchResult
		if err := rows.Scan(
			&sr.ID, &sr.SyncID, &sr.SessionID, &sr.Type, &sr.Title, &sr.Content,
			&sr.ToolName, &sr.Project, &sr.Scope, &sr.Org, &sr.TopicKey, &sr.RevisionCount, &sr.DuplicateCount,
			&sr.LastSeenAt, &sr.ReviewAfter, &sr.Pinned, &sr.CreatedAt, &sr.UpdatedAt, &sr.DeletedAt, &sr.SupersededBySyncID,
		); err != nil {
			return nil, SearchMeta{}, err
		}
		byID[sr.ID] = sr
	}
	if err := rows.Err(); err != nil {
		return nil, SearchMeta{}, err
	}

	out := make([]SearchResult, 0, len(previews))
	for _, p := range previews {
		sr, ok := byID[p.ID]
		if !ok {
			continue
		}
		sr.Rank = p.Rank
		out = append(out, sr)
	}
	return out, meta, nil
}

func (s *Store) dbVersionPair(ctx context.Context) (dataVersion, totalChanges int64, err error) {
	if err = s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dataVersion); err != nil {
		return 0, 0, err
	}
	if err = s.db.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&totalChanges); err != nil {
		return 0, 0, err
	}
	return dataVersion, totalChanges, nil
}

func (s *Store) loadVectorScanCache(ctx context.Context, model string) (*vectorScanCache, error) {
	dataVersion, totalChanges, err := s.dbVersionPair(ctx)
	if err != nil {
		return nil, err
	}
	s.vectorCacheMu.Lock()
	cached := s.vectorCache
	s.vectorCacheMu.Unlock()
	if cached != nil && cached.model == model && cached.dataVersion == dataVersion && cached.totalChanges == totalChanges {
		return cached, nil
	}

	var activeCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL`).Scan(&activeCount); err != nil {
		return nil, err
	}
	if activeCount > maxCachedVectors {
		// Bypass cache beyond the bounded exact-scan threshold.
		s.vectorCacheMu.Lock()
		s.vectorCache = nil
		s.vectorCacheMu.Unlock()
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, type, project, scope, org, expires_at, embedding, embedding_model
		 FROM observations
		 WHERE deleted_at IS NULL`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	entries := make([]cachedVecEntry, 0, activeCount)
	vecSlab := make([]float32, 0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			id              int64
			typ             string
			proj, org       sql.NullString
			scope           string
			expiresAtRaw    sql.NullString
			blob            []byte
			embeddingModel  sql.NullString
		)
		if err := rows.Scan(&id, &typ, &proj, &scope, &org, &expiresAtRaw, &blob, &embeddingModel); err != nil {
			return nil, err
		}
		normProj, _ := NormalizeProject(proj.String)
		e := cachedVecEntry{
			id:      id,
			typ:     typ,
			project: normProj,
			scope:   normalizeScope(scope),
			org:     org.String,
		}
		if expiresAtRaw.Valid && strings.TrimSpace(expiresAtRaw.String) != "" {
			if ts, ok := parseHybridTimestamp(expiresAtRaw.String); ok {
				e.hasExpiry = true
				e.expiresAt = ts
			}
		}
		if len(blob) > 0 {
			if embeddingModel.Valid && embeddingModel.String == model {
				e.hasSameMod = true
				if len(blob)%4 == 0 {
					if decoded, decErr := embed.DecodeVector(blob); decErr == nil {
						e.vecOffset = len(vecSlab)
						e.vecLen = len(decoded)
						vecSlab = append(vecSlab, decoded...)
					} else {
						// Non-finite float32 values: skip during scoring without triggering dimension_mismatch.
						e.vecOffset = -1
						e.vecLen = len(blob) / 4
					}
				} else {
					e.vecLen = -1 // mark corrupt length for dimension_mismatch detection
				}
			} else if embeddingModel.Valid && embeddingModel.String != "" {
				e.hasOther = true
			}
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	snap := &vectorScanCache{
		model:        model,
		dataVersion:  dataVersion,
		totalChanges: totalChanges,
		entries:      entries,
		vecSlab:      vecSlab,
	}
	s.embedderMu.RLock()
	active := s.embedder != nil && strings.TrimSpace(s.embedder.Model()) == model
	s.vectorCacheMu.Lock()
	if active {
		s.vectorCache = snap
	}
	s.vectorCacheMu.Unlock()
	s.embedderMu.RUnlock()
	return snap, nil
}

func (s *Store) scanVectorsWithCache(
	ctx context.Context,
	opts SearchOptions,
	model string,
	queryVec []float32,
	k int,
	minCosine float32,
	calibrate bool,
	now time.Time,
) (total, embedded, otherModel int, hits []scoredVecHit, dimMismatch bool, stats vectorDistStats, snap *vectorScanCache, err error) {
	snap, err = s.loadVectorScanCache(ctx, model)
	if err != nil {
		return 0, 0, 0, nil, false, vectorDistStats{}, nil, err
	}
	if snap == nil {
		total, embedded, otherModel, err = s.countEmbeddingCoverage(ctx, opts, model)
		if err != nil {
			return 0, 0, 0, nil, false, vectorDistStats{}, nil, err
		}
		if embedded == 0 || (total > 0 && embedded*2 < total) {
			return total, embedded, otherModel, nil, false, vectorDistStats{}, nil, nil
		}
		hits, dimMismatch, stats, err = s.exactVectorScan(ctx, opts, model, queryVec, k, minCosine, calibrate)
		return total, embedded, otherModel, hits, dimMismatch, stats, nil, err
	}

	wantScope := ""
	if opts.Scope != "" {
		wantScope = normalizeScope(opts.Scope)
	}
	qLen := len(queryVec)
	top := make([]scoredVecHit, 0, max(1, min(k, 64)))
	var allCosines []float32
	if calibrate {
		allCosines = make([]float32, 0, len(snap.entries))
	}

	for i := range snap.entries {
		e := &snap.entries[i]
		if e.hasExpiry && !e.expiresAt.After(now) {
			continue
		}
		if opts.Type != "" && e.typ != opts.Type {
			continue
		}
		if opts.Project != "" && e.project != opts.Project {
			continue
		}
		if wantScope != "" && e.scope != wantScope {
			continue
		}
		if opts.Org != "" && e.org != opts.Org {
			continue
		}
		total++
		if e.hasSameMod {
			embedded++
			if e.vecLen != qLen {
				dimMismatch = true
				continue
			}
			if e.vecOffset < 0 {
				continue
			}
			vec := snap.vecSlab[e.vecOffset : e.vecOffset+qLen]
			cos, dotErr := embed.DotProduct(queryVec, vec)
			if dotErr != nil {
				dimMismatch = true
				continue
			}
			if math.IsNaN(float64(cos)) || math.IsInf(float64(cos), 0) {
				continue
			}
			if calibrate {
				allCosines = append(allCosines, cos)
			} else if cos < minCosine {
				continue
			}
			top = insertTopK(top, scoredVecHit{id: e.id, cos: cos}, k)
		} else if e.hasOther {
			otherModel++
		}
	}
	if embedded == 0 || (total > 0 && embedded*2 < total) {
		return total, embedded, otherModel, nil, false, vectorDistStats{}, snap, nil
	}
	if dimMismatch {
		return total, embedded, otherModel, nil, true, vectorDistStats{}, snap, nil
	}
	if calibrate {
		stats = computeAdaptiveVectorThreshold(allCosines, minCosine)
		top = filterTopHitsByThreshold(top, stats.threshold)
	} else {
		stats = vectorDistStats{calibrated: false, n: embedded, threshold: minCosine, corrobThreshold: minCosine}
	}
	return total, embedded, otherModel, top, false, stats, snap, nil
}

func insertTopK(top []scoredVecHit, hit scoredVecHit, k int) []scoredVecHit {
	if k <= 0 {
		return top
	}
	n := len(top)
	if n == k {
		last := top[k-1]
		if hit.cos < last.cos || (hit.cos == last.cos && hit.id >= last.id) {
			return top
		}
		top[k-1] = hit
		i := k - 1
		for i > 0 {
			prev := top[i-1]
			if top[i].cos > prev.cos || (top[i].cos == prev.cos && top[i].id < prev.id) {
				top[i-1], top[i] = top[i], prev
				i--
			} else {
				break
			}
		}
		return top
	}
	top = append(top, hit)
	i := n
	for i > 0 {
		prev := top[i-1]
		if top[i].cos > prev.cos || (top[i].cos == prev.cos && top[i].id < prev.id) {
			top[i-1], top[i] = top[i], prev
			i--
		} else {
			break
		}
	}
	return top
}

func appendHybridFilterSQL(base string, args []any, opts SearchOptions, alias string) (string, []any) {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	base += " AND (" + prefix + "expires_at IS NULL OR " + prefix + "expires_at = '' OR julianday(" + prefix + "expires_at) IS NULL OR julianday(" + prefix + "expires_at) > julianday('now'))"
	if opts.Type != "" {
		base += " AND " + prefix + "type = ?"
		args = append(args, opts.Type)
	}
	if opts.Project != "" {
		base += " AND LOWER(TRIM(" + prefix + "project)) = ?"
		args = append(args, opts.Project)
	}
	if opts.Scope != "" {
		base += " AND " + prefix + "scope = ?"
		args = append(args, normalizeScope(opts.Scope))
	}
	if opts.Org != "" {
		base += " AND " + prefix + "org = ?"
		args = append(args, opts.Org)
	}
	return base, args
}

func (s *Store) countEmbeddingCoverage(ctx context.Context, opts SearchOptions, model string) (total, embedded, otherModel int, err error) {
	sqlQ := `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model IS NOT NULL AND embedding_model != '' AND embedding_model != ? THEN 1 ELSE 0 END), 0)
		FROM observations
		WHERE deleted_at IS NULL`
	args := []any{model, model}
	sqlQ, args = appendHybridFilterSQL(sqlQ, args, opts, "")
	err = s.db.QueryRowContext(ctx, sqlQ, args...).Scan(&total, &embedded, &otherModel)
	return total, embedded, otherModel, err
}

func (s *Store) exactVectorScan(ctx context.Context, opts SearchOptions, model string, queryVec []float32, k int, minCosine float32, calibrate bool) ([]scoredVecHit, bool, vectorDistStats, error) {
	sqlQ := `SELECT id, embedding FROM observations WHERE deleted_at IS NULL AND embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ?`
	args := []any{model}
	sqlQ, args = appendHybridFilterSQL(sqlQ, args, opts, "")

	rows, err := s.db.QueryContext(ctx, sqlQ, args...)
	if err != nil {
		return nil, false, vectorDistStats{}, err
	}
	defer func() { _ = rows.Close() }()

	top := make([]scoredVecHit, 0, max(1, min(k, 64)))
	var allCosines []float32
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, false, vectorDistStats{}, err
		}
		var id int64
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, false, vectorDistStats{}, err
		}
		cos, ok := embed.DotProductLEBytes(queryVec, blob)
		if !ok {
			return nil, true, vectorDistStats{}, nil
		}
		if math.IsNaN(float64(cos)) || math.IsInf(float64(cos), 0) {
			continue
		}
		if calibrate {
			allCosines = append(allCosines, cos)
		} else if cos < minCosine {
			continue
		}
		top = insertTopK(top, scoredVecHit{id: id, cos: cos}, k)
	}
	if err := rows.Err(); err != nil {
		return nil, false, vectorDistStats{}, err
	}
	var stats vectorDistStats
	if calibrate {
		stats = computeAdaptiveVectorThreshold(allCosines, minCosine)
		top = filterTopHitsByThreshold(top, stats.threshold)
	} else {
		stats = vectorDistStats{calibrated: false, n: len(top), threshold: minCosine, corrobThreshold: minCosine}
	}
	return top, false, stats, nil
}

func (s *Store) lookupCandidateCosines(
	ctx context.Context,
	snap *vectorScanCache,
	model string,
	queryVec []float32,
	ids []int64,
) (map[int64]float32, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	want := make(map[int64]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make(map[int64]float32, len(ids))
	if snap != nil {
		qLen := len(queryVec)
		for i := range snap.entries {
			e := &snap.entries[i]
			if !want[e.id] || !e.hasSameMod || e.vecLen != qLen || e.vecOffset < 0 {
				continue
			}
			vec := snap.vecSlab[e.vecOffset : e.vecOffset+qLen]
			cos, err := embed.DotProduct(queryVec, vec)
			if err != nil || math.IsNaN(float64(cos)) || math.IsInf(float64(cos), 0) {
				continue
			}
			out[e.id] = cos
		}
		return out, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, model)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	sqlQ := `SELECT id, embedding FROM observations
		WHERE deleted_at IS NULL AND embedding IS NOT NULL AND length(embedding) > 0 AND embedding_model = ?
		AND id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id int64
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		cos, ok := embed.DotProductLEBytes(queryVec, blob)
		if !ok || math.IsNaN(float64(cos)) || math.IsInf(float64(cos), 0) {
			continue
		}
		out[id] = cos
	}
	return out, rows.Err()
}

func (s *Store) searchLexicalIDPool(ctx context.Context, query string, opts SearchOptions, poolSize int) (ids []int64, directTopicKey map[int64]bool, fullMatchIDs map[int64]bool, err error) {
	directTopicKey = make(map[int64]bool)
	fullMatchIDs = make(map[int64]bool)
	seen := make(map[int64]bool, poolSize)

	add := func(id int64) {
		if len(ids) >= poolSize || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}

	queryMode := func(q, mode string, limit int) ([]int64, error) {
		if strings.Contains(q, "/") {
			tkSQL := `SELECT id FROM observations WHERE topic_key = ? AND deleted_at IS NULL`
			tkArgs := []any{q}
			if opts.Type != "" {
				tkSQL += " AND type = ?"
				tkArgs = append(tkArgs, opts.Type)
			}
			if opts.Project != "" {
				tkSQL += " AND LOWER(project) = ?"
				tkArgs = append(tkArgs, opts.Project)
			}
			if opts.Scope != "" {
				tkSQL += " AND scope = ?"
				tkArgs = append(tkArgs, normalizeScope(opts.Scope))
			}
			if opts.Org != "" {
				tkSQL += " AND org = ?"
				tkArgs = append(tkArgs, opts.Org)
			}
			tkSQL += " ORDER BY updated_at DESC LIMIT ?"
			tkArgs = append(tkArgs, limit)
			tkRows, tkErr := s.db.QueryContext(ctx, tkSQL, tkArgs...)
			if tkErr == nil {
				for tkRows.Next() {
					var id int64
					if scanErr := tkRows.Scan(&id); scanErr == nil {
						directTopicKey[id] = true
						add(id)
					}
				}
				_ = tkRows.Close()
			} else if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}

		ftsQuery, shortTerms, onlyShort, planErr := planSearch(q, mode)
		if planErr != nil {
			return nil, planErr
		}
		modeOpts := opts
		modeOpts.MatchMode = mode
		var sqlQ string
		var args []any
		if onlyShort {
			sqlQ, args = buildSearchPreviewLIKEQuery(shortTerms, modeOpts, limit)
		} else {
			sqlQ, args = buildSearchPreviewFTSQuery(ftsQuery, shortTerms, modeOpts, limit)
		}
		rows, qErr := s.queryItContextHook(ctx, sqlQ, args...)
		if qErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("search: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		var out []int64
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var r SearchPreviewResult
			if err := scanSearchPreviewRow(rows, &r, true); err != nil {
				return nil, err
			}
			out = append(out, r.ID)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}

	if opts.MatchMode == "" {
		terms := distinctTerms(relevanceTerms(query))
		if len(terms) == 0 {
			return nil, directTopicKey, fullMatchIDs, nil
		}
		if len(terms) > maxDefaultRelevanceTerms {
			slices.SortStableFunc(terms, func(a, b string) int {
				return utf8.RuneCountInString(b) - utf8.RuneCountInString(a)
			})
			terms = terms[:maxDefaultRelevanceTerms]
		}
		allIDs, err := queryMode(query, "all", poolSize)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, id := range allIDs {
			fullMatchIDs[id] = true
			add(id)
		}
		anyIDs, err := queryMode(strings.Join(terms, " "), "any", poolSize)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, id := range anyIDs {
			add(id)
		}
		return ids, directTopicKey, fullMatchIDs, nil
	}

	modeIDs, err := queryMode(query, opts.MatchMode, poolSize)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, id := range modeIDs {
		if opts.MatchMode == "all" {
			fullMatchIDs[id] = true
		}
		add(id)
	}
	return ids, directTopicKey, fullMatchIDs, nil
}

func (s *Store) hydrateHybridCandidates(ctx context.Context, ids []int64) (map[int64]hybridMetaRow, error) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	sqlQ := `SELECT id, ifnull(sync_id, ''), type, title,
		substr(content, 1, 300), length(content) > 300,
		project, topic_key, scope, org, review_after, pinned, created_at,
		updated_at, last_seen_at, COALESCE(revision_count, 0), COALESCE(duplicate_count, 0)
		FROM observations
		WHERE deleted_at IS NULL AND id IN (` + strings.Join(placeholders, ",") + `)`

	rows, err := s.db.QueryContext(ctx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]hybridMetaRow, len(ids))
	for rows.Next() {
		var row hybridMetaRow
		if err := rows.Scan(
			&row.preview.ID, &row.preview.SyncID, &row.preview.Type, &row.preview.Title,
			&row.preview.Preview, &row.preview.Truncated,
			&row.preview.Project, &row.preview.TopicKey, &row.preview.Scope, &row.preview.Org,
			&row.preview.ReviewAfter, &row.preview.Pinned, &row.preview.CreatedAt,
			&row.updatedAt, &row.lastSeenAt, &row.revisionCount, &row.duplicateCount,
		); err != nil {
			return nil, err
		}
		out[row.preview.ID] = row
	}
	return out, rows.Err()
}

func hybridMetadataMultiplier(row hybridMetaRow, now time.Time) float64 {
	mult := 1.0
	if row.preview.Pinned {
		mult += searchPinnedBoost
	}
	ageDays := 0.0
	refTS := row.preview.CreatedAt
	if row.updatedAt != "" {
		refTS = row.updatedAt
	}
	if row.lastSeenAt != nil && *row.lastSeenAt != "" {
		refTS = *row.lastSeenAt
	}
	if ts, ok := parseHybridTimestamp(refTS); ok {
		if d := now.Sub(ts).Hours() / 24.0; d > 0 {
			ageDays = d
		}
	}
	mult += searchRecencyBoost * (1.0 / (1.0 + ageDays/searchRecencyHalfScoreDays))
	stability := float64(max(0, row.revisionCount) + max(0, row.duplicateCount))
	mult += searchStabilityBoost * (stability / (stability + searchStabilityDiminishingScale))
	return mult
}

func parseHybridTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// isCodeOrSymbolQuery detects identifier/flag/path-like queries so RRF protects exact_symbol rank #1.
func isCodeOrSymbolQuery(query string) bool {
	q := strings.TrimSpace(query)
	if q == "" {
		return false
	}
	if strings.ContainsAny(q, " \t\n") {
		return false
	}
	if strings.ContainsAny(q, "_=/<>.:") || strings.Contains(q, "--") || strings.Contains(q, "::") || strings.Contains(q, "->") {
		return true
	}
	hasUpper := false
	hasLower := false
	for i, r := range q {
		if unicode.IsUpper(r) && i > 0 {
			hasUpper = true
		}
		if unicode.IsLower(r) {
			hasLower = true
		}
	}
	if hasUpper && hasLower {
		return true
	}
	return len(q) >= 3 && strings.ToUpper(q) == q && strings.IndexFunc(q, unicode.IsLetter) >= 0
}
