package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestRestorePrevious_HTTP(t *testing.T) {
	st := newServerTestStore(t)
	if err := st.CreateSession("hs", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.EnrollProject("alpha"); err != nil {
		t.Fatal(err)
	}
	id1, err := st.AddObservation(store.AddObservationParams{SessionID: "hs", Project: "alpha", Scope: "project", Type: "decision", Title: "A", Content: "one"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.AddObservation(store.AddObservationParams{SessionID: "hs", Project: "alpha", Scope: "project", Type: "decision", Title: "B", Content: "two"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := st.ConsolidateObservations(store.ConsolidateParams{IDs: []int64{id1, id2}})
	if err != nil {
		t.Fatal(err)
	}
	cons, err := st.ConsolidateObservations(store.ConsolidateParams{IDs: []int64{id1, id2}, Confirm: true, Fingerprint: plan.Plan.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	survivorID := cons.Survivor.ID

	srv := New(st, 0)
	defer func() { _ = srv.Close() }()
	writes := 0
	srv.SetOnWrite(func() { writes++ })
	h := srv.Handler()

	post := func(body any, wantStatus int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/observations/restore-previous", bytes.NewReader(raw)))
		if w.Code != wantStatus {
			t.Fatalf("status=%d want=%d body=%s", w.Code, wantStatus, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 400 invalid args
	err400 := post(map[string]any{"survivor_id": 0, "expected_project": "alpha"}, http.StatusBadRequest)
	if err400["code"] != "invalid_arguments" {
		t.Fatalf("want invalid_arguments, got %+v", err400)
	}

	// 404 missing survivor
	err404 := post(map[string]any{"survivor_id": 999999, "expected_project": "alpha"}, http.StatusNotFound)
	if err404["code"] != "restore_refused" {
		t.Fatalf("want restore_refused, got %+v", err404)
	}

	// 403 project mismatch
	err403 := post(map[string]any{"survivor_id": survivorID, "expected_project": "beta"}, http.StatusForbidden)
	if err403["code"] != "project_mismatch" {
		t.Fatalf("want project_mismatch, got %+v", err403)
	}

	// 200 preview (no write notification)
	prev := post(map[string]any{"survivor_id": survivorID, "expected_project": "alpha"}, http.StatusOK)
	if writes != 0 || prev["status"] != "preview" {
		t.Fatalf("preview writes=%d body=%+v", writes, prev)
	}
	fp := prev["plan"].(map[string]any)["fingerprint"].(string)

	// 409 fingerprint mismatch with fresh plan
	err409 := post(map[string]any{"survivor_id": survivorID, "expected_project": "alpha", "confirm": true, "fingerprint": "stale"}, http.StatusConflict)
	if err409["code"] != "fingerprint_mismatch" || err409["plan"] == nil {
		t.Fatalf("want fingerprint_mismatch with plan, got %+v", err409)
	}

	// 201 confirmed restore
	res := post(map[string]any{"survivor_id": survivorID, "expected_project": "alpha", "confirm": true, "fingerprint": fp}, http.StatusCreated)
	if writes != 1 || res["status"] != "restored" {
		t.Fatalf("restore writes=%d body=%+v", writes, res)
	}

	// 401 when ENGRAM_HTTP_TOKEN is configured and bearer token is missing.
	t.Run("requires auth when token configured", func(t *testing.T) {
		t.Setenv("ENGRAM_HTTP_TOKEN", "test-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/observations/restore-previous", bytes.NewReader([]byte(`{"survivor_id":1,"expected_project":"alpha"}`))))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d want=401 body=%s", w.Code, w.Body.String())
		}
	})
}
