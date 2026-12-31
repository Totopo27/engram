package embed

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestConfigFromEnv(t *testing.T) {
	t.Run("disabled when unset", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "")
		if _, ok := ConfigFromEnv(); ok {
			t.Fatal("expected ConfigFromEnv to return false when env vars are unset")
		}
	})

	t.Run("disabled when model missing", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:11434")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
		if _, ok := ConfigFromEnv(); ok {
			t.Fatal("expected ConfigFromEnv to return false when model is missing")
		}
	})

	t.Run("default timeout and api key", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:11434")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "all-minilm")
		t.Setenv("ENGRAM_EMBEDDING_API_KEY", "secret-token")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "invalid")
		cfg, ok := ConfigFromEnv()
		if !ok {
			t.Fatal("expected ConfigFromEnv to succeed")
		}
		if cfg.Timeout != DefaultTimeout {
			t.Fatalf("Timeout = %v, want %v", cfg.Timeout, DefaultTimeout)
		}
		if cfg.APIKey != "secret-token" {
			t.Fatalf("APIKey = %q, want secret-token", cfg.APIKey)
		}
	})

	t.Run("custom positive timeout", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:11434/v1")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "bge-m3")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "450")
		cfg, ok := ConfigFromEnv()
		if !ok {
			t.Fatal("expected ConfigFromEnv to succeed")
		}
		if cfg.Timeout != 450*time.Millisecond {
			t.Fatalf("Timeout = %v, want 450ms", cfg.Timeout)
		}
	})

	t.Run("non-positive timeout falls back to default", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:11434")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "bge-m3")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "0")
		cfg, ok := ConfigFromEnv()
		if !ok {
			t.Fatal("expected ConfigFromEnv to succeed")
		}
		if cfg.Timeout != DefaultTimeout {
			t.Fatalf("Timeout = %v, want %v", cfg.Timeout, DefaultTimeout)
		}
	})
}

func TestNormalizeEndpointURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://127.0.0.1:11434", "http://127.0.0.1:11434/v1/embeddings"},
		{"http://127.0.0.1:11434/", "http://127.0.0.1:11434/v1/embeddings"},
		{"http://127.0.0.1:11434/v1", "http://127.0.0.1:11434/v1/embeddings"},
		{"http://127.0.0.1:11434/v1/", "http://127.0.0.1:11434/v1/embeddings"},
		{"http://127.0.0.1:11434/v1/embeddings", "http://127.0.0.1:11434/v1/embeddings"},
		{"http://127.0.0.1:8080/custom/embeddings", "http://127.0.0.1:8080/custom/embeddings"},
		{"http://127.0.0.1:8080/custom/embed", "http://127.0.0.1:8080/custom/embed"},
	}
	for _, tc := range cases {
		if got := normalizeEndpointURL(tc.in); got != tc.want {
			t.Errorf("normalizeEndpointURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVectorCodecAndDotProduct(t *testing.T) {
	vec := []float32{3, 4, 0, 0, 0}
	blob, err := EncodeVector(vec)
	if err != nil {
		t.Fatalf("EncodeVector: %v", err)
	}
	if len(blob) != len(vec)*4 {
		t.Fatalf("encoded len = %d, want %d", len(blob), len(vec)*4)
	}
	decoded, err := DecodeVector(blob)
	if err != nil {
		t.Fatalf("DecodeVector: %v", err)
	}
	if math.Abs(float64(decoded[0]-0.6)) > 1e-6 || math.Abs(float64(decoded[1]-0.8)) > 1e-6 {
		t.Fatalf("decoded normalized values = %v, want [0.6 0.8 ...]", decoded)
	}
	dotSlice, err := DotProduct(decoded, decoded)
	if err != nil {
		t.Fatalf("DotProduct: %v", err)
	}
	dotBytes, ok := DotProductLEBytes(decoded, blob)
	if !ok {
		t.Fatal("DotProductLEBytes returned ok=false")
	}
	if math.Abs(float64(dotSlice-1.0)) > 1e-5 || math.Abs(float64(dotBytes-dotSlice)) > 1e-6 {
		t.Fatalf("dot mismatch: slice=%f bytes=%f", dotSlice, dotBytes)
	}
	if _, ok := DotProductLEBytes(decoded[:3], blob); ok {
		t.Fatal("expected length mismatch in DotProductLEBytes")
	}
	if _, err := EncodeVector([]float32{0, 0, 0}); err == nil {
		t.Fatal("expected zero-norm error")
	}
	if _, err := EncodeVector([]float32{float32(math.NaN()), 1}); err == nil {
		t.Fatal("expected NaN error")
	}
	if _, err := DecodeVector(blob[:5]); err == nil {
		t.Fatal("expected invalid byte length error")
	}
}

func TestHTTPClient_WithTimeout(t *testing.T) {
	var nilClient *HTTPClient
	if nilClient.WithTimeout(time.Second) != nil {
		t.Fatal("expected nil client WithTimeout to return nil")
	}

	orig := NewHTTPClient(Config{
		URL:     "http://127.0.0.1:11434",
		Model:   "all-minilm",
		APIKey:  "tok-123",
		Timeout: 250 * time.Millisecond,
	})
	longer := orig.WithTimeout(5 * time.Second)
	if longer == orig {
		t.Fatal("expected WithTimeout to return a distinct client")
	}
	if orig.client.Timeout != 250*time.Millisecond {
		t.Fatalf("original client timeout mutated to %v", orig.client.Timeout)
	}
	if longer.client.Timeout != 5*time.Second {
		t.Fatalf("derived timeout = %v, want 5s", longer.client.Timeout)
	}
	if longer.endpoint != orig.endpoint || longer.model != orig.model || (longer.authorize != nil) != (orig.authorize != nil) {
		t.Fatalf("derived client lost config fields: %+v vs %+v", longer, orig)
	}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer srv.Close()
	authOrig := NewHTTPClient(Config{URL: srv.URL, Model: "all-minilm", APIKey: "tok-123", Timeout: 250 * time.Millisecond})
	if _, err := authOrig.WithTimeout(time.Second).Embed(context.Background(), []string{"ping"}); err != nil {
		t.Fatalf("derived client Embed: %v", err)
	}
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("derived client Authorization = %q, want %q", gotAuth, "Bearer tok-123")
	}
	fallback := orig.WithTimeout(0)
	if fallback.client.Timeout != DefaultTimeout {
		t.Fatalf("non-positive timeout = %v, want %v", fallback.client.Timeout, DefaultTimeout)
	}
}

func TestHTTPClient_SuccessAndOutOfOrderIndices(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "test-model",
			"data": [
				{"index": 1, "embedding": [0, 5]},
				{"index": 0, "embedding": [3, 4]}
			]
		}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(Config{
		URL:     srv.URL,
		Model:   "test-model",
		APIKey:  "k123",
		Timeout: time.Second,
	})
	vecs, err := c.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("path = %q, want /v1/embeddings", gotPath)
	}
	if gotAuth != "Bearer k123" {
		t.Fatalf("auth = %q, want Bearer k123", gotAuth)
	}
	if math.Abs(float64(vecs[0][0]-0.6)) > 1e-6 || math.Abs(float64(vecs[1][1]-1.0)) > 1e-6 {
		t.Fatalf("unexpected reordered normalized vectors: %v", vecs)
	}
}

func TestHTTPClient_FailureMatrix(t *testing.T) {
	cases := []struct {
		name       string
		handler    http.HandlerFunc
		inputs     []string
		timeout    time.Duration
		wantReason string
	}{
		{
			name: "timeout",
			handler: func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(120 * time.Millisecond)
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0]}]}`))
			},
			inputs:     []string{"hello"},
			timeout:    30 * time.Millisecond,
			wantReason: ReasonTimeout,
		},
		{
			name: "http 500",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonHTTPError,
		},
		{
			name: "malformed json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{not-json`))
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
		{
			name: "model mismatch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"other-model","data":[{"index":0,"embedding":[1,0]}]}`))
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonModelMismatch,
		},
		{
			name: "dimension mismatch across batch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0,0]}]}`))
			},
			inputs:     []string{"a", "b"},
			timeout:    time.Second,
			wantReason: ReasonDimensionMismatch,
		},
		{
			name: "float32 overflow inf",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1e308,1]}]}`))
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
		{
			name: "zero norm",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[0,0]}]}`))
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
		{
			name: "literal NaN rejected",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[NaN,1]}]}`))
			},
			inputs:     []string{"hello"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
		{
			name: "duplicate index",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`))
			},
			inputs:     []string{"a", "b"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
		{
			name: "wrong count",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"test-model","data":[{"index":0,"embedding":[1,0]}]}`))
			},
			inputs:     []string{"a", "b"},
			timeout:    time.Second,
			wantReason: ReasonInvalidResponse,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			c := NewHTTPClient(Config{
				URL:     srv.URL,
				Model:   "test-model",
				Timeout: tc.timeout,
			})
			_, err := c.Embed(context.Background(), tc.inputs)
			if err == nil {
				t.Fatalf("expected error with reason %q, got nil", tc.wantReason)
			}
			if got := FallbackReason(err); got != tc.wantReason {
				t.Fatalf("FallbackReason(%v) = %q, want %q", err, got, tc.wantReason)
			}
			var ee *EmbedError
			if !errors.As(err, &ee) {
				t.Fatalf("expected *EmbedError, got %T", err)
			}
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		deadURL := srv.URL
		srv.Close()

		c := NewHTTPClient(Config{URL: deadURL, Model: "test-model", Timeout: time.Second})
		_, err := c.Embed(context.Background(), []string{"hello"})
		if err == nil {
			t.Fatal("expected connection refused error")
		}
		if got := FallbackReason(err); got != ReasonHTTPError {
			t.Fatalf("FallbackReason(%v) = %q, want %q", err, got, ReasonHTTPError)
		}
	})
}

func TestEmbedderLiveProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("requires live embedding endpoint")
	}
	rawURL := os.Getenv("ENGRAM_TEST_EMBED_URL")
	if rawURL == "" {
		t.Skip("ENGRAM_TEST_EMBED_URL not set")
	}
	model := os.Getenv("ENGRAM_TEST_EMBED_MODEL")
	if model == "" {
		model = "all-minilm"
	}
	c := NewHTTPClient(Config{
		URL:     rawURL,
		Model:   model,
		APIKey:  os.Getenv("ENGRAM_TEST_EMBED_API_KEY"),
		Timeout: 5 * time.Second,
	})
	vecs, err := c.Embed(context.Background(), []string{"cache invalidation policy", "politica de invalidacion de cache"})
	if err != nil {
		t.Fatalf("live Embed: %v", err)
	}
	if len(vecs) != 2 || len(vecs[0]) == 0 || len(vecs[0]) != len(vecs[1]) {
		t.Fatalf("unexpected live embedding shapes: %d vectors", len(vecs))
	}
	cos, err := DotProduct(vecs[0], vecs[1])
	if err != nil {
		t.Fatalf("DotProduct: %v", err)
	}
	t.Logf("live model=%s dims=%d cross-lingual cosine=%.4f", model, len(vecs[0]), cos)
}

func TestConfigFromEnvMinScore(t *testing.T) {
	t.Setenv("ENGRAM_EMBEDDING_URL", "http://127.0.0.1:11434")
	t.Setenv("ENGRAM_EMBEDDING_MODEL", "bge-m3")

	cases := []struct {
		name    string
		raw     string
		wantHas bool
		wantVal float32
	}{
		{name: "unset", raw: "", wantHas: false},
		{name: "valid_0.55", raw: "0.55", wantHas: true, wantVal: 0.55},
		{name: "valid_zero", raw: "0", wantHas: true, wantVal: 0},
		{name: "valid_neg_0.2", raw: "-0.2", wantHas: true, wantVal: -0.2},
		{name: "valid_one", raw: "1", wantHas: true, wantVal: 1},
		{name: "valid_neg_one", raw: "-1", wantHas: true, wantVal: -1},
		{name: "invalid_text", raw: "abc", wantHas: false},
		{name: "out_of_range_high", raw: "1.5", wantHas: false},
		{name: "out_of_range_low", raw: "-1.5", wantHas: false},
		{name: "invalid_nan", raw: "NaN", wantHas: false},
		{name: "invalid_inf", raw: "Inf", wantHas: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENGRAM_EMBEDDING_MIN_SCORE", tc.raw)
			cfg, ok := ConfigFromEnv()
			if !ok {
				t.Fatal("expected ConfigFromEnv ok=true")
			}
			if cfg.HasMinScore != tc.wantHas {
				t.Fatalf("HasMinScore = %v, want %v (raw=%q)", cfg.HasMinScore, tc.wantHas, tc.raw)
			}
			if tc.wantHas && cfg.MinScore != tc.wantVal {
				t.Fatalf("MinScore = %v, want %v (raw=%q)", cfg.MinScore, tc.wantVal, tc.raw)
			}
		})
	}
}
