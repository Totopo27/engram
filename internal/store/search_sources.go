package store

import (
	"context"
	"fmt"
	"strings"
)

const (
	// DefaultMaxSessionSources bounds prompts attached from matched observation sessions.
	DefaultMaxSessionSources = 5
	// DefaultMaxDirectSources bounds prompts rescued directly via prompts_fts/LIKE.
	DefaultMaxDirectSources = 5
	// MaxSourcesPerKind is the hard ceiling per source match kind.
	MaxSourcesPerKind = 10
	// sourcePromptPreviewRunes matches observation preview bounding.
	sourcePromptPreviewRunes = 300
)

// SourcePromptOptions configures opt-in source prompt rescue for memory search.
type SourcePromptOptions struct {
	Project           string
	MatchMode         string // "" (default: "all" then backfill "any"), "all", or "any"
	MaxSessionSources int
	MaxDirectMatches  int
}

// SourcePrompt is a bounded, privacy-redacted raw prompt returned alongside search results.
type SourcePrompt struct {
	ID        int64  `json:"id"`
	SyncID    string `json:"sync_id,omitempty"`
	SessionID string `json:"session_id"`
	Project   string `json:"project,omitempty"`
	CreatedAt string `json:"created_at"`
	Preview   string `json:"preview"`
	Truncated bool   `json:"truncated"`
	MatchKind string `json:"match_kind"` // "session" | "direct"
}

func clampSourceLimit(n, def int) int {
	if n <= 0 {
		n = def
	}
	if n > MaxSourcesPerKind {
		return MaxSourcesPerKind
	}
	return n
}

func formatSourcePromptPreview(content string) (string, bool) {
	cleaned := strings.TrimSpace(stripPrivateTags(content))
	runes := []rune(cleaned)
	if len(runes) <= sourcePromptPreviewRunes {
		return cleaned, false
	}
	return string(runes[:sourcePromptPreviewRunes]), true
}

func toSourcePrompt(p Prompt, kind string) SourcePrompt {
	preview, truncated := formatSourcePromptPreview(p.Content)
	return SourcePrompt{
		ID:        p.ID,
		SyncID:    p.SyncID,
		SessionID: p.SessionID,
		Project:   p.Project,
		CreatedAt: p.CreatedAt,
		Preview:   preview,
		Truncated: truncated,
		MatchKind: kind,
	}
}

// SearchSourcePromptsContext extracts bounded raw source prompts for a search:
//  1. Phase A attaches the newest prompt per unique session referenced by obsIDs,
//     preserving obsIDs rank order (match_kind="session").
//  2. Phase B rescues distinct prompts matching query directly via
//     SearchPromptsWithOptionsContext (match_kind="direct"). For match_mode ""
//     or "any", full-term ("all") matches run first and "any" backfills up to
//     MaxDirectMatches unseen prompts.
func (s *Store) SearchSourcePromptsContext(ctx context.Context, query string, obsIDs []int64, opts SourcePromptOptions) ([]SourcePrompt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.MatchMode != "" && opts.MatchMode != "all" && opts.MatchMode != "any" {
		return nil, fmt.Errorf("invalid match_mode %q: must be \"all\" or \"any\"", opts.MatchMode)
	}

	project, _ := NormalizeProject(opts.Project)
	projectLower := strings.ToLower(project)
	maxSession := clampSourceLimit(opts.MaxSessionSources, DefaultMaxSessionSources)
	maxDirect := clampSourceLimit(opts.MaxDirectMatches, DefaultMaxDirectSources)

	results := make([]SourcePrompt, 0)
	seenPromptIDs := make(map[int64]bool)

	// Phase A: session source extraction preserving obsIDs rank order.
	if len(obsIDs) > 0 && maxSession > 0 {
		sessionOrder, err := s.orderedObservationSessionsContext(ctx, obsIDs)
		if err != nil {
			return nil, err
		}
		if len(sessionOrder) > 0 {
			newestBySession, err := s.newestPromptsBySessionContext(ctx, sessionOrder, projectLower)
			if err != nil {
				return nil, err
			}
			sessionAdded := 0
			for _, sid := range sessionOrder {
				if sessionAdded >= maxSession {
					break
				}
				p, ok := newestBySession[sid]
				if !ok || seenPromptIDs[p.ID] {
					continue
				}
				seenPromptIDs[p.ID] = true
				results = append(results, toSourcePrompt(p, "session"))
				sessionAdded++
			}
		}
	}

	// Phase B: direct prompt rescue (always runs when query is non-empty, even when obsIDs is empty).
	if maxDirect > 0 && strings.TrimSpace(query) != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fetchLimit := maxDirect + len(seenPromptIDs)
		directAdded := 0
		appendDirect := func(prompts []Prompt) {
			for _, p := range prompts {
				if directAdded >= maxDirect {
					return
				}
				if seenPromptIDs[p.ID] {
					continue
				}
				seenPromptIDs[p.ID] = true
				results = append(results, toSourcePrompt(p, "direct"))
				directAdded++
			}
		}

		allPrompts, err := s.SearchPromptsWithOptionsContext(ctx, query, PromptSearchOptions{
			Project:   project,
			Limit:     fetchLimit,
			MatchMode: "all",
		})
		if err != nil {
			return nil, err
		}
		appendDirect(allPrompts)

		if opts.MatchMode != "all" && directAdded < maxDirect {
			anyPrompts, err := s.SearchPromptsWithOptionsContext(ctx, query, PromptSearchOptions{
				Project:   project,
				Limit:     fetchLimit,
				MatchMode: "any",
			})
			if err != nil {
				return nil, err
			}
			appendDirect(anyPrompts)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Store) orderedObservationSessionsContext(ctx context.Context, obsIDs []int64) ([]string, error) {
	uniqueIDs := make([]int64, 0, len(obsIDs))
	seenID := make(map[int64]bool, len(obsIDs))
	placeholders := make([]string, 0, len(obsIDs))
	args := make([]any, 0, len(obsIDs))
	for _, id := range obsIDs {
		if id <= 0 || seenID[id] {
			continue
		}
		seenID[id] = true
		uniqueIDs = append(uniqueIDs, id)
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	if len(uniqueIDs) == 0 {
		return nil, nil
	}

	sqlQ := `SELECT id, session_id FROM observations WHERE id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.queryItContextHook(ctx, sqlQ, args...)
	if err != nil {
		return nil, fmt.Errorf("lookup observation sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sessionByObs := make(map[int64]string, len(uniqueIDs))
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id int64
		var sid string
		if err := rows.Scan(&id, &sid); err != nil {
			return nil, err
		}
		if sid != "" {
			sessionByObs[id] = sid
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ordered := make([]string, 0, len(uniqueIDs))
	seenSession := make(map[string]bool, len(uniqueIDs))
	for _, id := range uniqueIDs {
		sid, ok := sessionByObs[id]
		if !ok || seenSession[sid] {
			continue
		}
		seenSession[sid] = true
		ordered = append(ordered, sid)
	}
	return ordered, nil
}

func (s *Store) newestPromptsBySessionContext(ctx context.Context, sessionIDs []string, projectLower string) (map[string]Prompt, error) {
	placeholders := make([]string, len(sessionIDs))
	args := make([]any, 0, len(sessionIDs)+1)
	for i, sid := range sessionIDs {
		placeholders[i] = "?"
		args = append(args, sid)
	}

	sqlQ := `SELECT id, ifnull(sync_id, ''), session_id, content, ifnull(project, ''), created_at
		FROM user_prompts
		WHERE session_id IN (` + strings.Join(placeholders, ",") + `)`
	if projectLower != "" {
		sqlQ += ` AND LOWER(ifnull(project, '')) = ?`
		args = append(args, projectLower)
	}
	sqlQ += ` ORDER BY created_at DESC, id DESC`

	rows, err := s.queryItContextHook(ctx, sqlQ, args...)
	if err != nil {
		return nil, fmt.Errorf("lookup session prompts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	newest := make(map[string]Prompt, len(sessionIDs))
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var p Prompt
		if err := rows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt); err != nil {
			return nil, err
		}
		if _, exists := newest[p.SessionID]; !exists {
			newest[p.SessionID] = p
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return newest, nil
}
