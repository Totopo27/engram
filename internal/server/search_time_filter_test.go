package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	_ "modernc.org/sqlite"
)

func setObsCreatedAtServer(t *testing.T, dataDir string, id int64, createdAt string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE observations SET created_at = ?, updated_at = ? WHERE id = ?`, createdAt, createdAt, id); err != nil {
		t.Fatalf("update created_at: %v", err)
	}
}

func TestSearchTimeFilter_HTTP(t *testing.T) {
	dir := t.TempDir()
	s, err := store.New(store.Config{DataDir: dir, MaxObservationLength: 50000, MaxContextResults: 20, MaxSearchResults: 20})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("s-http-time", "engram", "/tmp/engram"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	oldID, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-http-time",
		Type:      "decision",
		Title:     "Old httpchrono rule",
		Content:   "httpchrono february entry",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("AddObservation old: %v", err)
	}
	newID, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-http-time",
		Type:      "decision",
		Title:     "New httpchrono rule",
		Content:   "httpchrono august entry",
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("AddObservation new: %v", err)
	}
	setObsCreatedAtServer(t, dir, oldID, "2026-02-10 09:00:00")
	setObsCreatedAtServer(t, dir, newID, "2026-08-12 23:45:00")

	h := New(s, 0).Handler()

	t.Run("full JSON filters by since/until", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=httpchrono&project=engram&since=2026-08-12&until=2026-08-12", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var rows []store.SearchResult
		if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(rows) != 1 || rows[0].ID != newID {
			t.Fatalf("rows=%+v, want only ID=%d", rows, newID)
		}
	})

	t.Run("compact JSON filters by since/until", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=httpchrono&project=engram&since=2026-02-01&until=2026-02-28&response_format=compact", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Results []struct {
				ID int64 `json:"id"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(body.Results) != 1 || body.Results[0].ID != oldID {
			t.Fatalf("results=%+v, want only ID=%d", body.Results, oldID)
		}
	})

	t.Run("invalid and inverted bounds return 400 in both formats", func(t *testing.T) {
		for _, path := range []string{
			"/search?q=httpchrono&project=engram&since=invalid",
			"/search?q=httpchrono&project=engram&since=2026-09-01&until=2026-08-01",
			"/search?q=httpchrono&project=engram&until=invalid&response_format=compact",
			"/search?q=httpchrono&project=engram&since=2026-09-01&until=2026-08-01&response_format=compact",
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s status=%d body=%s, want 400", path, rec.Code, rec.Body.String())
			}
		}
	})
}
