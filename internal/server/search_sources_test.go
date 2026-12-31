package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestSearchSources_HTTP(t *testing.T) {
	st := newServerTestStore(t)
	if err := st.CreateSession("sess-http-a", "alpha", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession("sess-http-b", "beta", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddObservation(store.AddObservationParams{
		SessionID: "sess-http-a",
		Project:   "alpha",
		Type:      "decision",
		Title:     "Retry strategy",
		Content:   "Use exponential backoff with jitter on upstream timeouts.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPrompt(store.AddPromptParams{
		SessionID: "sess-http-a",
		Project:   "alpha",
		Content:   "Handle ERR_UPSTREAM_4012 by applying exponential backoff",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPrompt(store.AddPromptParams{
		SessionID: "sess-http-b",
		Project:   "beta",
		Content:   "Beta also mentions ERR_UPSTREAM_4012",
	}); err != nil {
		t.Fatal(err)
	}

	srv := New(st, 0)
	defer func() { _ = srv.Close() }()
	h := srv.Handler()

	t.Run("invalid boolean returns 400", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/search?q=backoff&project=alpha&response_format=compact&include_sources=maybe", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
	})

	t.Run("include_sources without compact returns 400", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/search?q=backoff&project=alpha&include_sources=true", nil))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "include_sources requires response_format=compact on GET /search") {
			t.Fatalf("status = %d body=%s, want 400 requiring compact", w.Code, w.Body.String())
		}
	})

	t.Run("compact obs hits includes sources and suffix", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/search?q=backoff&project=alpha&response_format=compact&include_sources=true", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}
		var body struct {
			Result  string               `json:"result"`
			Results []map[string]any     `json:"results"`
			Sources []store.SourcePrompt `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.Result, "(+1 source prompts)") {
			t.Errorf("result = %q, want (+1 source prompts)", body.Result)
		}
		if len(body.Results) != 1 || len(body.Sources) != 1 {
			t.Fatalf("got %d results, %d sources; want 1, 1", len(body.Results), len(body.Sources))
		}
		if body.Sources[0].Project != "alpha" || body.Sources[0].MatchKind != "session" {
			t.Errorf("unexpected source: %+v", body.Sources[0])
		}
	})

	t.Run("compact zero obs rescue", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/search?q=ERR_UPSTREAM_4012&project=alpha&response_format=compact&include_sources=true", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}
		var body struct {
			Result  string               `json:"result"`
			Results []map[string]any     `json:"results"`
			Sources []store.SourcePrompt `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Result != "Found 0 memories and 1 matching source prompts." {
			t.Errorf("result = %q, want zero-obs rescue summary", body.Result)
		}
		if len(body.Results) != 0 || len(body.Sources) != 1 {
			t.Fatalf("got %d results, %d sources; want 0, 1", len(body.Results), len(body.Sources))
		}
		if body.Sources[0].Project != "alpha" || body.Sources[0].MatchKind != "direct" {
			t.Errorf("unexpected source: %+v", body.Sources[0])
		}
	})

	t.Run("compact default omits sources key", func(t *testing.T) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/search?q=backoff&project=alpha&response_format=compact", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if _, has := raw["sources"]; has {
			t.Fatalf("default compact response unexpectedly included sources: %v", raw)
		}
	})
}
