package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestLocalAccess_HTTP(t *testing.T) {
	st := newServerTestStore(t)
	if err := st.CreateSession("la-http", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	id, err := st.AddObservation(store.AddObservationParams{
		SessionID: "la-http",
		Project:   "alpha",
		Type:      "decision",
		Title:     "HTTP usage signal",
		Content:   "Verify local-only usage tracking across HTTP.",
	})
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")
	if _, err := st.DB().Exec(`UPDATE observations SET review_after = ? WHERE id = ?`, past, id); err != nil {
		t.Fatal(err)
	}

	srv := New(st, 0)
	defer func() { _ = srv.Close() }()
	h := srv.Handler()

	// Before any explicit GET, review list reports unused / 0.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/review?project=alpha&limit=5", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /review status=%d body=%s", w.Code, w.Body.String())
	}
	var before struct {
		Observations []map[string]any `json:"observations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if len(before.Observations) != 1 || before.Observations[0]["access_count"] != float64(0) || before.Observations[0]["usage_signal"] != store.UsageSignalUnused {
		t.Fatalf("unexpected initial review payload: %+v", before.Observations)
	}
	if _, has := before.Observations[0]["last_accessed_at"]; has {
		t.Fatalf("unused row should omit last_accessed_at: %+v", before.Observations[0])
	}

	// Invalid history_cursor (400) must NOT increment access_count.
	bad := httptest.NewRecorder()
	h.ServeHTTP(bad, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/observations/%d?include_history=true&history_cursor=bad", id), nil))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("bad history_cursor status=%d want=400", bad.Code)
	}
	if stats, err := st.GetObservationLocalAccess([]int64{id}); err != nil || len(stats) != 0 {
		t.Fatalf("failed history_cursor request incremented access stats: stats=%+v err=%v", stats, err)
	}

	// Three explicit GET /observations/{id} calls increment access_count to 3 (active_local).
	for i := 0; i < 3; i++ {
		gw := httptest.NewRecorder()
		h.ServeHTTP(gw, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/observations/%d", id), nil))
		if gw.Code != http.StatusOK {
			t.Fatalf("GET /observations/%d #%d status=%d", id, i, gw.Code)
		}
	}

	// GET /review still surfaces the needs_review row with enriched telemetry.
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/review?project=alpha&limit=5", nil))
	if w2.Code != http.StatusOK {
		t.Fatalf("GET /review status=%d body=%s", w2.Code, w2.Body.String())
	}
	var after struct {
		Observations []map[string]any `json:"observations"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Observations) != 1 {
		t.Fatalf("expected 1 review item, got %d", len(after.Observations))
	}
	entry := after.Observations[0]
	if entry["state"] != store.ObservationStateNeedsReview || entry["access_count"] != float64(3) || entry["usage_signal"] != store.UsageSignalActiveLocal {
		t.Fatalf("unexpected enriched review entry: %+v", entry)
	}
	if entry["last_accessed_at"] == "" || entry["last_accessed_at"] == nil {
		t.Fatalf("missing last_accessed_at: %+v", entry)
	}
}
