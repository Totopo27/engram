package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	mcppkg "github.com/mark3labs/mcp-go/mcp"
)

const (
	replayEvalProject  = "eval-repo"
	replayEvalScope    = "project"
	replayMaxCtxBytes  = 16384
	replayMaxPrevRunes = 303
)

var replayBulletRegex = regexp.MustCompile(`^- \[[^\]]+\] \*\*(.+?)\*\*(?: \(#(\d+)\))?(?:: (.*))?$`)

type replayCorpusDoc struct {
	DocID         string   `json:"doc_id"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	TopicKey      string   `json:"topic_key"`
	Cluster       string   `json:"cluster"`
	AgeDays       int      `json:"age_days"`
	Pinned        bool     `json:"pinned"`
	Provenance    string   `json:"provenance"`
	ExpiresInDays *int     `json:"expires_in_days"`
	SupersededBy  string   `json:"superseded_by"`
	SignalNeedles []string `json:"signal_needles"`
}

type replayQuerySet struct {
	SearchQueries []struct {
		ID        string         `json:"id"`
		Category  string         `json:"category"`
		Query     string         `json:"query"`
		Relevance map[string]int `json:"relevance"`
	} `json:"search_queries"`
}

type replayBullet struct {
	Title   string
	ID      int64
	HasID   bool
	Preview string
	HasPrev bool
}

type replaySearchHit struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	Preview string `json:"preview"`
}

type replayEnv struct {
	Result  string            `json:"result"`
	Results []replaySearchHit `json:"results"`
}

type replayGroupStats struct {
	Tasks              int
	FirstTurnHits      int
	RoundTrips         int
	SearchCalls        int
	GetCalls           int
	DirectGetSkipsSrch int
	ExtraFollowupBytes int
	NeedlesHit         int
	NeedlesTotal       int
}

func loadReplayFixtures(t *testing.T) ([]replayCorpusDoc, replayQuerySet) {
	t.Helper()
	var docs []replayCorpusDoc
	readReplayJSON(t, filepath.Join("..", "store", "testdata", "eval_corpus.json"), &docs)
	var qs replayQuerySet
	readReplayJSON(t, filepath.Join("..", "store", "testdata", "eval_queries.json"), &qs)
	return docs, qs
}

func readReplayJSON(t *testing.T, path string, dst any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
}

func loadReplayStore(t *testing.T, docs []replayCorpusDoc) (*store.Store, string, map[string]int64, map[string]replayCorpusDoc) {
	t.Helper()
	s, dataDir := newMCPTestStoreWithDataDir(t)
	if err := s.CreateSession("eval-session", replayEvalProject, t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Hour)
	idByDoc := make(map[string]int64, len(docs))
	docByID := make(map[string]replayCorpusDoc, len(docs))

	for _, doc := range docs {
		id, err := s.AddObservation(store.AddObservationParams{
			SessionID: "eval-session",
			Type:      doc.Type,
			Title:     doc.Title,
			Content:   doc.Content,
			Project:   replayEvalProject,
			Scope:     replayEvalScope,
			TopicKey:  doc.TopicKey,
		})
		if err != nil {
			t.Fatalf("AddObservation %s: %v", doc.DocID, err)
		}
		if doc.Pinned {
			if err := s.PinObservation(id); err != nil {
				t.Fatalf("PinObservation %s: %v", doc.DocID, err)
			}
		}
		idByDoc[doc.DocID] = id
		docByID[doc.DocID] = doc
	}

	rawDB, err := sql.Open("sqlite", filepath.Join(dataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	tx, err := rawDB.Begin()
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("begin tx: %v", err)
	}
	for _, doc := range docs {
		ts := now.Add(-time.Duration(doc.AgeDays) * 24 * time.Hour).Format("2006-01-02 15:04:05")
		var expiresAt any
		if doc.ExpiresInDays != nil {
			expiresAt = now.Add(time.Duration(*doc.ExpiresInDays) * 24 * time.Hour).Format(time.RFC3339)
		}
		if _, err := tx.Exec(
			`UPDATE observations SET sync_id = ?, created_at = ?, updated_at = ?, last_seen_at = ?, expires_at = ? WHERE id = ?`,
			"eval-"+doc.DocID, ts, ts, ts, expiresAt, idByDoc[doc.DocID],
		); err != nil {
			_ = tx.Rollback()
			_ = rawDB.Close()
			t.Fatalf("update metadata %s: %v", doc.DocID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = rawDB.Close()
		t.Fatalf("commit metadata tx: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw sqlite: %v", err)
	}

	return s, dataDir, idByDoc, docByID
}

func invokeReplayHandler(t *testing.T, handler func(context.Context, mcppkg.CallToolRequest) (*mcppkg.CallToolResult, error), args map[string]any) (string, replayEnv) {
	t.Helper()
	var req mcppkg.CallToolRequest
	req.Params.Arguments = args
	res, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("handler returned error result: %+v", res)
	}
	raw := callResultText(t, res)
	var env replayEnv
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", raw, err)
	}
	return raw, env
}

func parseReplayBullets(text string) []replayBullet {
	var bullets []replayBullet
	for _, line := range strings.Split(text, "\n") {
		m := replayBulletRegex.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		b := replayBullet{
			Title:   m[1],
			Preview: m[3],
			HasPrev: m[3] != "",
		}
		if m[2] != "" {
			if id, err := strconv.ParseInt(m[2], 10, 64); err == nil {
				b.ID = id
				b.HasID = true
			}
		}
		bullets = append(bullets, b)
	}
	return bullets
}

func countNeedlesHit(text string, needles []string) int {
	lower := strings.ToLower(text)
	hits := 0
	for _, n := range needles {
		if strings.Contains(lower, strings.ToLower(n)) {
			hits++
		}
	}
	return hits
}

func hasAllNeedles(text string, needles []string) bool {
	return len(needles) > 0 && countNeedlesHit(text, needles) == len(needles)
}

func logReplayGroup(t *testing.T, label string, st replayGroupStats) {
	t.Helper()
	ftRate := 0.0
	avgRT := 0.0
	if st.Tasks > 0 {
		ftRate = float64(st.FirstTurnHits) / float64(st.Tasks)
		avgRT = float64(st.RoundTrips) / float64(st.Tasks)
	}
	needleRate := 0.0
	if st.NeedlesTotal > 0 {
		needleRate = float64(st.NeedlesHit) / float64(st.NeedlesTotal)
	}
	t.Logf("  %-26s tasks=%2d first_turn_hit=%.4f avg_rt=%.2f mcp_calls=%d (search=%d get=%d direct_get_skips=%d) extra_bytes=%d est_extra_tok=%.1f needles=%d/%d (%.4f)",
		label, st.Tasks, ftRate, avgRT, st.SearchCalls+st.GetCalls,
		st.SearchCalls, st.GetCalls, st.DirectGetSkipsSrch,
		st.ExtraFollowupBytes, float64(st.ExtraFollowupBytes)/4.0,
		st.NeedlesHit, st.NeedlesTotal, needleRate)
}

func TestReplayAB_ContextRecallWorkflow(t *testing.T) {
	docs, qs := loadReplayFixtures(t)
	s, _, idByDoc, _ := loadReplayStore(t, docs)
	cfg := MCPConfig{DefaultProject: replayEvalProject}
	act := NewSessionActivity(time.Hour)

	ctxHandler := handleContext(s, cfg, act)
	srchHandler := handleSearch(s, cfg, act)
	getHandler := handleGetObservation(s, cfg, act)

	var signalDocs []replayCorpusDoc
	signalByID := make(map[string]replayCorpusDoc)
	for _, d := range docs {
		if len(d.SignalNeedles) > 0 {
			signalDocs = append(signalDocs, d)
			signalByID[d.DocID] = d
		}
	}
	if len(signalDocs) == 0 {
		t.Fatal("expected signal_needles docs in eval_corpus.json")
	}

	// Turn 1: Default mem_context
	_, ctxEnv := invokeReplayHandler(t, ctxHandler, map[string]any{
		"project": replayEvalProject,
		"scope":   replayEvalScope,
	})
	if len(ctxEnv.Result) > replayMaxCtxBytes {
		t.Fatalf("default mem_context result exceeds %d bytes: %d", replayMaxCtxBytes, len(ctxEnv.Result))
	}
	ctxBullets := parseReplayBullets(ctxEnv.Result)
	bulletByTitle := make(map[string]replayBullet, len(ctxBullets))
	directIDs := 0
	for _, b := range ctxBullets {
		if !utf8.ValidString(b.Preview) {
			t.Fatalf("invalid UTF-8 in mem_context preview for %q", b.Title)
		}
		if utf8.RuneCountInString(b.Preview) > replayMaxPrevRunes {
			t.Fatalf("mem_context preview for %q exceeds %d runes: %d", b.Title, replayMaxPrevRunes, utf8.RuneCountInString(b.Preview))
		}
		if b.HasID {
			directIDs++
		}
		bulletByTitle[b.Title] = b
	}

	// Turn 1: Compact mem_context
	_, compactEnv := invokeReplayHandler(t, ctxHandler, map[string]any{
		"project": replayEvalProject,
		"scope":   replayEvalScope,
		"compact": true,
	})
	if len(compactEnv.Result) > replayMaxCtxBytes {
		t.Fatalf("compact mem_context result exceeds %d bytes: %d", replayMaxCtxBytes, len(compactEnv.Result))
	}
	compactBullets := parseReplayBullets(compactEnv.Result)
	compactByTitle := make(map[string]replayBullet, len(compactBullets))
	compactDirectIDs := 0
	for _, b := range compactBullets {
		if b.HasID {
			compactDirectIDs++
		}
		compactByTitle[b.Title] = b
	}

	// Verify any emitted (#<id>) matches the exact database primary key.
	for _, d := range signalDocs {
		wantID := idByDoc[d.DocID]
		b, ok := bulletByTitle[d.Title]
		if !ok {
			t.Fatalf("signal doc %s (%q) missing from default mem_context", d.DocID, d.Title)
		}
		if b.HasID && b.ID != wantID {
			t.Fatalf("default mem_context ID mismatch for %q: got #%d, want #%d", d.Title, b.ID, wantID)
		}
		cb2, ok := compactByTitle[d.Title]
		if !ok {
			t.Fatalf("signal doc %s (%q) missing from compact mem_context", d.DocID, d.Title)
		}
		if cb2.HasID && cb2.ID != wantID {
			t.Fatalf("compact mem_context ID mismatch for %q: got #%d, want #%d", d.Title, cb2.ID, wantID)
		}
	}

	// Group A: Actionable signal recall from default mem_context.
	var grpA replayGroupStats
	for _, d := range signalDocs {
		grpA.Tasks++
		grpA.NeedlesTotal += len(d.SignalNeedles)
		b := bulletByTitle[d.Title]
		grpA.NeedlesHit += countNeedlesHit(b.Preview, d.SignalNeedles)
		if hasAllNeedles(b.Preview, d.SignalNeedles) {
			grpA.FirstTurnHits++
			grpA.RoundTrips++
			continue
		}
		if b.HasID {
			grpA.DirectGetSkipsSrch++
			grpA.GetCalls++
			grpA.RoundTrips += 2
			rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(b.ID)})
			grpA.ExtraFollowupBytes += len(rawGet)
			if !hasAllNeedles(getEnv.Result, d.SignalNeedles) {
				t.Fatalf("Group A direct get missing needles for %s", d.DocID)
			}
			continue
		}
		grpA.SearchCalls++
		rawSrch, srchEnv := invokeReplayHandler(t, srchHandler, map[string]any{
			"query":           d.Title,
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		grpA.ExtraFollowupBytes += len(rawSrch)
		var matched replaySearchHit
		found := false
		for _, h := range srchEnv.Results {
			if h.ID == idByDoc[d.DocID] {
				matched = h
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Group A search fallback failed to find %s (%q)", d.DocID, d.Title)
		}
		if hasAllNeedles(matched.Preview, d.SignalNeedles) {
			grpA.RoundTrips += 2
			continue
		}
		grpA.GetCalls++
		grpA.RoundTrips += 3
		rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(matched.ID)})
		grpA.ExtraFollowupBytes += len(rawGet)
		if !hasAllNeedles(getEnv.Result, d.SignalNeedles) {
			t.Fatalf("Group A search+get missing needles for %s", d.DocID)
		}
	}

	// Group B: Full-body drill-down from default mem_context.
	var grpB replayGroupStats
	for _, d := range signalDocs {
		grpB.Tasks++
		b := bulletByTitle[d.Title]
		if b.HasID {
			grpB.DirectGetSkipsSrch++
			grpB.GetCalls++
			grpB.RoundTrips += 2
			rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(b.ID)})
			grpB.ExtraFollowupBytes += len(rawGet)
			if !strings.Contains(getEnv.Result, d.Content) {
				t.Fatalf("Group B direct get missing full content for %s", d.DocID)
			}
			continue
		}
		grpB.SearchCalls++
		rawSrch, srchEnv := invokeReplayHandler(t, srchHandler, map[string]any{
			"query":           d.Title,
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		grpB.ExtraFollowupBytes += len(rawSrch)
		var targetID int64
		for _, h := range srchEnv.Results {
			if h.ID == idByDoc[d.DocID] {
				targetID = h.ID
				break
			}
		}
		if targetID == 0 {
			t.Fatalf("Group B search failed to find %s", d.DocID)
		}
		grpB.GetCalls++
		grpB.RoundTrips += 3
		rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(targetID)})
		grpB.ExtraFollowupBytes += len(rawGet)
		if !strings.Contains(getEnv.Result, d.Content) {
			t.Fatalf("Group B search+get missing full content for %s", d.DocID)
		}
	}

	// Group C: Full-body drill-down from compact mem_context.
	var grpC replayGroupStats
	for _, d := range signalDocs {
		grpC.Tasks++
		b := compactByTitle[d.Title]
		if b.HasID {
			grpC.DirectGetSkipsSrch++
			grpC.GetCalls++
			grpC.RoundTrips += 2
			rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(b.ID)})
			grpC.ExtraFollowupBytes += len(rawGet)
			if !strings.Contains(getEnv.Result, d.Content) {
				t.Fatalf("Group C direct get missing full content for %s", d.DocID)
			}
			continue
		}
		grpC.SearchCalls++
		rawSrch, srchEnv := invokeReplayHandler(t, srchHandler, map[string]any{
			"query":           d.Title,
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		grpC.ExtraFollowupBytes += len(rawSrch)
		var targetID int64
		for _, h := range srchEnv.Results {
			if h.ID == idByDoc[d.DocID] {
				targetID = h.ID
				break
			}
		}
		if targetID == 0 {
			t.Fatalf("Group C search failed to find %s", d.DocID)
		}
		grpC.GetCalls++
		grpC.RoundTrips += 3
		rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(targetID)})
		grpC.ExtraFollowupBytes += len(rawGet)
		if !strings.Contains(getEnv.Result, d.Content) {
			t.Fatalf("Group C search+get missing full content for %s", d.DocID)
		}
	}

	// Group D: Search-first signal recall on exact_symbol queries targeting signal_needles docs.
	var grpD replayGroupStats
	for _, q := range qs.SearchQueries {
		if q.Category != "exact_symbol" {
			continue
		}
		var doc replayCorpusDoc
		ok := false
		for relID := range q.Relevance {
			if d, exists := signalByID[relID]; exists {
				doc = d
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		grpD.Tasks++
		grpD.NeedlesTotal += len(doc.SignalNeedles)
		_, srchEnv := invokeReplayHandler(t, srchHandler, map[string]any{
			"query":           q.Query,
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		var matched replaySearchHit
		found := false
		for _, h := range srchEnv.Results {
			if h.ID == idByDoc[doc.DocID] {
				matched = h
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Group D search %s (%q) missed %s", q.ID, q.Query, doc.DocID)
		}
		if !utf8.ValidString(matched.Preview) || utf8.RuneCountInString(matched.Preview) > replayMaxPrevRunes {
			t.Fatalf("Group D preview invalid/oversized for %s: len=%d", doc.DocID, utf8.RuneCountInString(matched.Preview))
		}
		grpD.NeedlesHit += countNeedlesHit(matched.Preview, doc.SignalNeedles)
		if hasAllNeedles(matched.Preview, doc.SignalNeedles) {
			grpD.FirstTurnHits++
			grpD.RoundTrips++
			continue
		}
		grpD.GetCalls++
		grpD.RoundTrips += 2
		rawGet, getEnv := invokeReplayHandler(t, getHandler, map[string]any{"id": float64(matched.ID)})
		grpD.ExtraFollowupBytes += len(rawGet)
		if !hasAllNeedles(getEnv.Result, doc.SignalNeedles) {
			t.Fatalf("Group D get missing needles for %s", doc.DocID)
		}
	}

	t.Logf("Replay A/B Scorecard:")
	t.Logf("  context_bytes=%d est_tokens=%.1f bullets=%d direct_id_rate=%.4f (%d/%d)",
		len(ctxEnv.Result), float64(len(ctxEnv.Result))/4.0, len(ctxBullets),
		float64(directIDs)/float64(len(ctxBullets)), directIDs, len(ctxBullets))
	t.Logf("  compact_context_bytes=%d est_tokens=%.1f bullets=%d direct_id_rate=%.4f (%d/%d)",
		len(compactEnv.Result), float64(len(compactEnv.Result))/4.0, len(compactBullets),
		float64(compactDirectIDs)/float64(len(compactBullets)), compactDirectIDs, len(compactBullets))
	logReplayGroup(t, "GroupA_ctx_signal", grpA)
	logReplayGroup(t, "GroupB_ctx_drilldown", grpB)
	logReplayGroup(t, "GroupC_compact_drilldown", grpC)
	logReplayGroup(t, "GroupD_search_signal", grpD)
}

func TestReplayAB_SignalPreviewProperties(t *testing.T) {
	t.Run("direct_id_in_mem_context", func(t *testing.T) {
		docs, _ := loadReplayFixtures(t)
		s, _, idByDoc, _ := loadReplayStore(t, docs)
		byTitle := make(map[string]int64, len(docs))
		for _, d := range docs {
			byTitle[d.Title] = idByDoc[d.DocID]
		}
		h := handleContext(s, MCPConfig{DefaultProject: replayEvalProject}, NewSessionActivity(time.Hour))
		for _, compact := range []bool{false, true} {
			_, env := invokeReplayHandler(t, h, map[string]any{
				"project": replayEvalProject,
				"scope":   replayEvalScope,
				"compact": compact,
			})
			bullets := parseReplayBullets(env.Result)
			if len(bullets) == 0 {
				t.Fatalf("compact=%v: expected bullets", compact)
			}
			for _, b := range bullets {
				if !b.HasID {
					t.Errorf("compact=%v: missing (#<id>) on bullet %q", compact, b.Title)
					continue
				}
				if want, ok := byTitle[b.Title]; ok && b.ID != want {
					t.Errorf("compact=%v: ID mismatch for %q: got #%d want #%d", compact, b.Title, b.ID, want)
				}
			}
		}
	})

	t.Run("corpus_signal_hit_rate", func(t *testing.T) {
		docs, qs := loadReplayFixtures(t)
		s, _, idByDoc, _ := loadReplayStore(t, docs)
		cfg := MCPConfig{DefaultProject: replayEvalProject}
		act := NewSessionActivity(time.Hour)
		ctxHandler := handleContext(s, cfg, act)
		srchHandler := handleSearch(s, cfg, act)

		_, ctxEnv := invokeReplayHandler(t, ctxHandler, map[string]any{
			"project": replayEvalProject,
			"scope":   replayEvalScope,
		})
		byTitle := make(map[string]replayBullet)
		for _, b := range parseReplayBullets(ctxEnv.Result) {
			byTitle[b.Title] = b
		}
		ctxHit, ctxTot := 0, 0
		for _, d := range docs {
			if len(d.SignalNeedles) == 0 {
				continue
			}
			ctxTot += len(d.SignalNeedles)
			ctxHit += countNeedlesHit(byTitle[d.Title].Preview, d.SignalNeedles)
		}
		ctxRate := float64(ctxHit) / float64(ctxTot)
		t.Logf("corpus mem_context signal_hit_rate=%d/%d (%.4f)", ctxHit, ctxTot, ctxRate)
		if ctxRate < 0.80 {
			t.Errorf("mem_context signal_hit_rate = %.4f, want >= 0.80", ctxRate)
		}

		srchHit, srchTot := 0, 0
		for _, d := range docs {
			if len(d.SignalNeedles) == 0 {
				continue
			}
			var query string
			for _, q := range qs.SearchQueries {
				if q.Category == "exact_symbol" && q.Relevance[d.DocID] > 0 {
					query = q.Query
					break
				}
			}
			if query == "" {
				continue
			}
			_, env := invokeReplayHandler(t, srchHandler, map[string]any{
				"query":           query,
				"project":         replayEvalProject,
				"scope":           replayEvalScope,
				"response_format": "compact",
				"limit":           float64(5),
			})
			var prev string
			for _, h := range env.Results {
				if h.ID == idByDoc[d.DocID] {
					prev = h.Preview
					break
				}
			}
			srchTot += len(d.SignalNeedles)
			srchHit += countNeedlesHit(prev, d.SignalNeedles)
		}
		srchRate := float64(srchHit) / float64(srchTot)
		t.Logf("corpus mem_search(compact) signal_hit_rate=%d/%d (%.4f)", srchHit, srchTot, srchRate)
		if srchRate < 0.80 {
			t.Errorf("mem_search(compact) signal_hit_rate = %.4f, want >= 0.80", srchRate)
		}
	})

	t.Run("bilingual_inline_and_alias_headers", func(t *testing.T) {
		s, _ := newMCPTestStoreWithDataDir(t)
		if err := s.CreateSession("alias-s1", replayEvalProject, t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		fillerEN := strings.Repeat("verbose background rationale about legacy middleware drift and operational incidents across clusters ", 4)
		fillerES := strings.Repeat("contexto extenso sobre incidentes operativos previos y decisiones historicas de arquitectura interna ", 4)
		cases := []struct {
			title   string
			content string
			needles []string
		}{
			{
				title:   "Inline EN JWT validation",
				content: "What: Enforce RS256 verification on incoming bearer tokens. Why: " + fillerEN + "Where: internal/auth/jwt.go Learned: Always reject alg=none tokens.",
				needles: []string{"internal/auth/jwt.go", "Always reject alg=none tokens"},
			},
			{
				title:   "Inline ES sync retries",
				content: "Qué: Limitar reintentos de sincronización con backoff exponencial. Por qué: " + fillerES + "Dónde: internal/sync/worker.go Aprendido: Reintentar solo errores transitorios.",
				needles: []string{"internal/sync/worker.go", "Reintentar solo errores transitorios"},
			},
			{
				title:   "Multiline Gotchas PowerShell",
				content: "What: Documented Windows shell command chaining differences.\nWhy: " + fillerEN + "\nWhere: cmd/engram/main.go\nGotchas: PowerShell 5.1 rejects double ampersands.",
				needles: []string{"cmd/engram/main.go", "PowerShell 5.1 rejects double ampersands"},
			},
			{
				title:   "Multiline Learnings MCP Core",
				content: "What: Audited MCP tool registration profiles.\nWhy: " + fillerEN + "\nWhere: internal/mcp/mcp.go\nLearnings: Keep core profile fixed at six tools.",
				needles: []string{"internal/mcp/mcp.go", "Keep core profile fixed at six tools"},
			},
		}
		for _, tc := range cases {
			if _, err := s.AddObservation(store.AddObservationParams{
				SessionID: "alias-s1",
				Type:      "pattern",
				Title:     tc.title,
				Content:   tc.content,
				Project:   replayEvalProject,
				Scope:     replayEvalScope,
			}); err != nil {
				t.Fatalf("AddObservation %q: %v", tc.title, err)
			}
		}

		cfg := MCPConfig{DefaultProject: replayEvalProject}
		act := NewSessionActivity(time.Hour)
		ctxHandler := handleContext(s, cfg, act)
		srchHandler := handleSearch(s, cfg, act)

		_, ctxEnv := invokeReplayHandler(t, ctxHandler, map[string]any{
			"project": replayEvalProject,
			"scope":   replayEvalScope,
		})
		byTitle := make(map[string]replayBullet)
		for _, b := range parseReplayBullets(ctxEnv.Result) {
			byTitle[b.Title] = b
		}
		for _, tc := range cases {
			ctxPrev := byTitle[tc.title].Preview
			for _, needle := range tc.needles {
				if !strings.Contains(strings.ToLower(ctxPrev), strings.ToLower(needle)) {
					t.Errorf("mem_context missing %q for %q; preview=%q", needle, tc.title, ctxPrev)
				}
			}
			_, sEnv := invokeReplayHandler(t, srchHandler, map[string]any{
				"query":           tc.title,
				"project":         replayEvalProject,
				"scope":           replayEvalScope,
				"response_format": "compact",
				"limit":           float64(5),
			})
			var srchPrev string
			for _, h := range sEnv.Results {
				if h.Title == tc.title {
					srchPrev = h.Preview
					break
				}
			}
			for _, needle := range tc.needles {
				if !strings.Contains(strings.ToLower(srchPrev), strings.ToLower(needle)) {
					t.Errorf("mem_search(compact) missing %q for %q; preview=%q", needle, tc.title, srchPrev)
				}
			}
		}
	})

	t.Run("private_preview_defense_fail_closed", func(t *testing.T) {
		s, dataDir := newMCPTestStoreWithDataDir(t)
		if err := s.CreateSession("priv-s1", replayEvalProject, t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		tailPad := strings.Repeat("a", 3940)
		rows := []struct {
			title   string
			content string
			secrets []string
		}{
			{
				title:   "priv-case-1-token",
				content: "What: Public summary <private>SECRET_LOW_111</private> and <PRIVATE>SECRET_UP_222</PRIVATE> end.",
				secrets: []string{"SECRET_LOW_111", "SECRET_UP_222"},
			},
			{
				title:   "priv-case-2-unicode",
				content: "İstanbul prefix <private>SECRET_UNICODE_333</private> visible trailing text.",
				secrets: []string{"SECRET_UNICODE_333"},
			},
			{
				title:   "priv-tail-token",
				content: "What: Long legacy entry " + tailPad + "\nLearned: <private>SECRET_TAIL_444" + strings.Repeat("z", 220) + "</private>",
				secrets: []string{"SECRET_TAIL_444"},
			},
		}
		ids := make([]int64, len(rows))
		for i, r := range rows {
			id, err := s.AddObservation(store.AddObservationParams{
				SessionID: "priv-s1",
				Type:      "discovery",
				Title:     r.title,
				Content:   "placeholder",
				Project:   replayEvalProject,
				Scope:     replayEvalScope,
			})
			if err != nil {
				t.Fatalf("AddObservation %q: %v", r.title, err)
			}
			ids[i] = id
		}

		// Simulate pre-existing legacy rows stored before write-time stripping.
		rawDB, err := sql.Open("sqlite", filepath.Join(dataDir, "engram.db"))
		if err != nil {
			t.Fatalf("open raw sqlite: %v", err)
		}
		for i, r := range rows {
			if _, err := rawDB.Exec(`UPDATE observations SET content = ? WHERE id = ?`, r.content, ids[i]); err != nil {
				_ = rawDB.Close()
				t.Fatalf("raw update %q: %v", r.title, err)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close raw sqlite: %v", err)
		}

		cfg := MCPConfig{DefaultProject: replayEvalProject}
		act := NewSessionActivity(time.Hour)
		ctxRaw, _ := invokeReplayHandler(t, handleContext(s, cfg, act), map[string]any{
			"project": replayEvalProject,
			"scope":   replayEvalScope,
		})
		for _, r := range rows {
			srchCompactRaw, _ := invokeReplayHandler(t, handleSearch(s, cfg, act), map[string]any{
				"query":           r.title,
				"project":         replayEvalProject,
				"scope":           replayEvalScope,
				"response_format": "compact",
				"limit":           float64(5),
			})
			srchFullRaw, _ := invokeReplayHandler(t, handleSearch(s, cfg, act), map[string]any{
				"query":   r.title,
				"project": replayEvalProject,
				"scope":   replayEvalScope,
				"limit":   float64(5),
			})
			for _, sec := range r.secrets {
				if strings.Contains(ctxRaw, sec) {
					t.Errorf("mem_context leaked %s for %q", sec, r.title)
				}
				if strings.Contains(srchCompactRaw, sec) {
					t.Errorf("mem_search(compact) leaked %s for %q", sec, r.title)
				}
				if strings.Contains(srchFullRaw, sec) {
					t.Errorf("mem_search leaked %s for %q", sec, r.title)
				}
			}
		}
	})

	t.Run("plain_prose_no_corruption", func(t *testing.T) {
		s, _ := newMCPTestStoreWithDataDir(t)
		if err := s.CreateSession("plain-s1", replayEvalProject, t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		prose := "Opening architectural paragraph explaining local SQLite WAL durability guarantees. " + strings.Repeat("Additional unstructured sentence without section markers. ", 12)
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "plain-s1",
			Type:      "decision",
			Title:     "plain-prose-check",
			Content:   prose,
			Project:   replayEvalProject,
			Scope:     replayEvalScope,
		}); err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		cfg := MCPConfig{DefaultProject: replayEvalProject}
		act := NewSessionActivity(time.Hour)
		_, ctxEnv := invokeReplayHandler(t, handleContext(s, cfg, act), map[string]any{
			"project": replayEvalProject,
			"scope":   replayEvalScope,
		})
		bullets := parseReplayBullets(ctxEnv.Result)
		if len(bullets) != 1 {
			t.Fatalf("expected 1 bullet, got %d", len(bullets))
		}
		if !utf8.ValidString(bullets[0].Preview) || utf8.RuneCountInString(bullets[0].Preview) > replayMaxPrevRunes {
			t.Fatalf("invalid/oversized context preview: %q", bullets[0].Preview)
		}
		if !strings.Contains(bullets[0].Preview, "Opening architectural paragraph") {
			t.Fatalf("context preview lost opening prose: %q", bullets[0].Preview)
		}
		_, sEnv := invokeReplayHandler(t, handleSearch(s, cfg, act), map[string]any{
			"query":           "plain-prose-check",
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		if len(sEnv.Results) != 1 || !strings.Contains(sEnv.Results[0].Preview, "Opening architectural paragraph") {
			t.Fatalf("search preview corrupted plain prose: %+v", sEnv.Results)
		}
	})

	t.Run("tradeoff_why_only_observation", func(t *testing.T) {
		s, _ := newMCPTestStoreWithDataDir(t)
		if err := s.CreateSession("why-s1", replayEvalProject, t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		content := "What: Switched session lock cleanup to explicit defer.\nWhy: UNIQUE_WHY_DETAIL_999 triggered orphaned lock files during SIGTERM races on busy Windows runners " + strings.Repeat("with repeated retry diagnostics ", 10) + "\nWhere: internal/store/store.go\nLearned: Keep previews concise."
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "why-s1",
			Type:      "bugfix",
			Title:     "why-tradeoff-probe",
			Content:   content,
			Project:   replayEvalProject,
			Scope:     replayEvalScope,
		}); err != nil {
			t.Fatalf("AddObservation: %v", err)
		}
		cfg := MCPConfig{DefaultProject: replayEvalProject}
		act := NewSessionActivity(time.Hour)
		_, ctxEnv := invokeReplayHandler(t, handleContext(s, cfg, act), map[string]any{
			"project": replayEvalProject,
			"scope":   replayEvalScope,
		})
		_, sEnv := invokeReplayHandler(t, handleSearch(s, cfg, act), map[string]any{
			"query":           "why-tradeoff-probe",
			"project":         replayEvalProject,
			"scope":           replayEvalScope,
			"response_format": "compact",
			"limit":           float64(5),
		})
		ctxHasWhy := strings.Contains(ctxEnv.Result, "UNIQUE_WHY_DETAIL_999")
		srchHasWhy := len(sEnv.Results) > 0 && strings.Contains(sEnv.Results[0].Preview, "UNIQUE_WHY_DETAIL_999")
		t.Logf("OBSERVATIONAL tradeoff_why_only: mem_context_has_why=%v mem_search_has_why=%v", ctxHasWhy, srchHasWhy)
	})
}
