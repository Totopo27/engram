package embed

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestP5_EmbedURLAndEnvConfig_AdversarialMatrix(t *testing.T) {
	t.Run("normalizeEndpointURL cases", func(t *testing.T) {
		cases := []struct {
			in, want string
		}{
			{"", ""},
			{"   ", ""},
			{"http://localhost:11434", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/v1", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/v1/", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/v1/embeddings", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/v1/embeddings/", "http://localhost:11434/v1/embeddings"},
			{"http://localhost:11434/custom/path", "http://localhost:11434/custom/path"},
			{"http://localhost:11434/v1?api-version=2024", "http://localhost:11434/v1/embeddings?api-version=2024"},
		}
		for _, tc := range cases {
			if got := normalizeEndpointURL(tc.in); got != tc.want {
				t.Errorf("normalizeEndpointURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("ConfigFromEnv matrix", func(t *testing.T) {
		t.Setenv("ENGRAM_EMBEDDING_URL", "")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "")
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "")
		t.Setenv("ENGRAM_EMBEDDING_API_KEY", "")
		if _, ok := ConfigFromEnv(); ok {
			t.Fatal("expected ok=false when unset")
		}
		t.Setenv("ENGRAM_EMBEDDING_URL", "   ")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "m1")
		if _, ok := ConfigFromEnv(); ok {
			t.Fatal("expected ok=false when URL blank")
		}
		t.Setenv("ENGRAM_EMBEDDING_URL", "http://localhost:11434")
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "   ")
		if _, ok := ConfigFromEnv(); ok {
			t.Fatal("expected ok=false when model blank")
		}
		t.Setenv("ENGRAM_EMBEDDING_MODEL", "nomic-embed-text")
		for _, badTimeout := range []string{"0", "-10", "abc"} {
			t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", badTimeout)
			cfg, ok := ConfigFromEnv()
			if !ok || cfg.Timeout != DefaultTimeout {
				t.Errorf("timeout=%q got (%+v, ok=%v), want DefaultTimeout=%v", badTimeout, cfg, ok, DefaultTimeout)
			}
		}
		t.Setenv("ENGRAM_EMBEDDING_TIMEOUT_MS", "750")
		t.Setenv("ENGRAM_EMBEDDING_API_KEY", "  secret-key  ")
		cfg, ok := ConfigFromEnv()
		if !ok || cfg.Timeout != 750*time.Millisecond || cfg.APIKey != "secret-key" || cfg.Model != "nomic-embed-text" {
			t.Fatalf("unexpected valid cfg: %+v ok=%v", cfg, ok)
		}
	})
}

func TestP5_HTTPClient_AdversarialResponsesAndLimits(t *testing.T) {
	ctx := context.Background()

	t.Run("nil receiver blank config and empty inputs", func(t *testing.T) {
		var nilClient *HTTPClient
		if _, err := nilClient.Embed(ctx, []string{"x"}); FallbackReason(err) != ReasonNotConfigured {
			t.Errorf("nil client err=%v, want %s", err, ReasonNotConfigured)
		}
		if nilClient.Model() != "" {
			t.Errorf("nil client Model()=%q, want empty", nilClient.Model())
		}
		empty := NewHTTPClient(Config{})
		if vecs, err := empty.Embed(ctx, nil); err != nil || vecs != nil {
			t.Errorf("empty inputs = (%v, %v), want (nil, nil)", vecs, err)
		}
		if _, err := empty.Embed(ctx, []string{"x"}); FallbackReason(err) != ReasonNotConfigured {
			t.Errorf("blank cfg err=%v, want %s", err, ReasonNotConfigured)
		}
	})

	t.Run("out of order index reassembly and optional auth header", func(t *testing.T) {
		var sawAuth string
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			sawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "m-test",
				"data": [
					{"index": 2, "embedding": [0, 0, 3]},
					{"index": 0, "embedding": [3, 0, 0]},
					{"index": 1, "embedding": [0, 3, 0]}
				]
			}`))
		}))
		defer srv.Close()

		c := NewHTTPClient(Config{URL: srv.URL, Model: "m-test", APIKey: "tok-123", Timeout: time.Second})
		vecs, err := c.Embed(ctx, []string{"a", "b", "c"})
		if err != nil {
			t.Fatalf("Embed failed: %v", err)
		}
		if sawAuth != "Bearer tok-123" || calls.Load() != 1 {
			t.Fatalf("auth=%q calls=%d", sawAuth, calls.Load())
		}
		if math.Abs(float64(vecs[0][0]-1)) > 1e-5 || math.Abs(float64(vecs[1][1]-1)) > 1e-5 || math.Abs(float64(vecs[2][2]-1)) > 1e-5 {
			t.Fatalf("out-of-order reassembly failed: %+v", vecs)
		}

		noAuth := NewHTTPClient(Config{URL: srv.URL, Model: "m-test", Timeout: time.Second})
		if _, err := noAuth.Embed(ctx, []string{"a", "b", "c"}); err != nil {
			t.Fatalf("noAuth Embed failed: %v", err)
		}
		if sawAuth != "" {
			t.Fatalf("expected no Authorization header when APIKey empty, got %q", sawAuth)
		}
	})

	t.Run("invalid response matrix", func(t *testing.T) {
		cases := []struct {
			name   string
			body   string
			want   string
			inputs []string
		}{
			{"duplicate_index", `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`, ReasonInvalidResponse, []string{"a", "b"}},
			{"negative_index", `{"data":[{"index":-1,"embedding":[1,0]}]}`, ReasonInvalidResponse, []string{"a"}},
			{"oob_index", `{"data":[{"index":1,"embedding":[1,0]}]}`, ReasonInvalidResponse, []string{"a"}},
			{"wrong_count", `{"data":[{"index":0,"embedding":[1,0]}]}`, ReasonInvalidResponse, []string{"a", "b"}},
			{"empty_embedding", `{"data":[{"index":0,"embedding":[]}]}`, ReasonInvalidResponse, []string{"a"}},
			{"zero_norm", `{"data":[{"index":0,"embedding":[0,0,0]}]}`, ReasonInvalidResponse, []string{"a"}},
			{"float32_overflow", `{"data":[{"index":0,"embedding":[1e308,0]}]}`, ReasonInvalidResponse, []string{"a"}},
			{"invalid_json", `{not-json`, ReasonInvalidResponse, []string{"a"}},
			{"mixed_dims", `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0,0]}]}`, ReasonDimensionMismatch, []string{"a", "b"}},
			{"model_mismatch", `{"model":"other-model","data":[{"index":0,"embedding":[1,0]}]}`, ReasonModelMismatch, []string{"a"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()
				c := NewHTTPClient(Config{URL: srv.URL, Model: "m-want", Timeout: time.Second})
				_, err := c.Embed(ctx, tc.inputs)
				if got := FallbackReason(err); got != tc.want {
					t.Errorf("%s reason = %q (err=%v), want %q", tc.name, got, err, tc.want)
				}
			})
		}

		// Empty model in response is accepted.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
		}))
		defer srv.Close()
		c := NewHTTPClient(Config{URL: srv.URL, Model: "m-want", Timeout: time.Second})
		if vecs, err := c.Embed(ctx, []string{"a"}); err != nil || len(vecs) != 1 {
			t.Fatalf("empty response model should be accepted: vecs=%v err=%v", vecs, err)
		}
	})

	t.Run("HTTP errors capped snippet", func(t *testing.T) {
		longBody := strings.Repeat("E", 500)
		for _, code := range []int{401, 429, 500, 503} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(longBody))
			}))
			c := NewHTTPClient(Config{URL: srv.URL, Model: "m-want", Timeout: time.Second})
			_, err := c.Embed(ctx, []string{"a"})
			srv.Close()
			var ee *EmbedError
			if !errors.As(err, &ee) || ee.Reason != ReasonHTTPError || ee.StatusCode != code || len(ee.Message) > 256 {
				t.Errorf("status=%d got err=%+v", code, err)
			}
		}
	})

	t.Run("oversized body >16 MiB rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			chunk := make([]byte, 1<<20)
			for i := range chunk {
				chunk[i] = 'a'
			}
			for range 17 {
				_, _ = w.Write(chunk)
			}
		}))
		defer srv.Close()
		c := NewHTTPClient(Config{URL: srv.URL, Model: "m-want", Timeout: 5 * time.Second})
		_, err := c.Embed(ctx, []string{"a"})
		if got := FallbackReason(err); got != ReasonInvalidResponse {
			t.Fatalf("oversized body reason = %q (err=%v), want %q", got, err, ReasonInvalidResponse)
		}
	})

	t.Run("timeout returns ReasonTimeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
		}))
		defer srv.Close()
		c := NewHTTPClient(Config{URL: srv.URL, Model: "m-want", Timeout: 40 * time.Millisecond})
		_, err := c.Embed(ctx, []string{"a"})
		if got := FallbackReason(err); got != ReasonTimeout {
			t.Fatalf("timeout reason = %q (err=%v), want %q", got, err, ReasonTimeout)
		}
	})
}

func TestP5_VectorMath_PrecisionBoundariesAndSubnormals(t *testing.T) {
	t.Run("invalid inputs", func(t *testing.T) {
		for _, bad := range [][]float32{nil, {}, {0, 0}, {float32(math.NaN()), 1}, {float32(math.Inf(1)), 0}, {float32(math.Inf(-1)), 0}} {
			if _, err := Normalize(bad); err == nil {
				t.Errorf("Normalize(%v) expected error", bad)
			}
			if _, err := EncodeVector(bad); err == nil {
				t.Errorf("EncodeVector(%v) expected error", bad)
			}
		}
		for _, n := range []int{0, 1, 2, 3, 5, 7} {
			if _, err := DecodeVector(make([]byte, n)); err == nil {
				t.Errorf("DecodeVector(len=%d) expected error", n)
			}
		}
		nanBlob := make([]byte, 4)
		binary.LittleEndian.PutUint32(nanBlob, math.Float32bits(float32(math.NaN())))
		if _, err := DecodeVector(nanBlob); err == nil {
			t.Error("DecodeVector(NaN) expected error")
		}
		if _, err := DotProduct([]float32{1, 2}, []float32{1}); err == nil {
			t.Error("DotProduct mismatch expected error")
		}
		if _, ok := DotProductLEBytes([]float32{1, 2}, make([]byte, 4)); ok {
			t.Error("DotProductLEBytes mismatch expected ok=false")
		}
	})

	t.Run("subnormal tiny vector stays finite and unit-norm", func(t *testing.T) {
		tiny := []float32{1e-40, 1e-40}
		norm, err := Normalize(tiny)
		if err != nil {
			return // clean rejection is safe
		}
		var normSq float64
		for i, v := range norm {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Errorf("Normalize(subnormal)[%d] = %v (full=%v), want finite", i, v, norm)
			}
			normSq += float64(v) * float64(v)
		}
		if math.Abs(math.Sqrt(normSq)-1.0) > 1e-4 {
			t.Errorf("Normalize(subnormal) L2 norm = %v, want ~1.0 (%v)", math.Sqrt(normSq), norm)
		}
		blob, err := EncodeVector(tiny)
		if err != nil {
			t.Errorf("EncodeVector(subnormal) failed when Normalize succeeded: %v", err)
			return
		}
		if _, err := DecodeVector(blob); err != nil {
			t.Errorf("DecodeVector(EncodeVector(subnormal)) failed: %v", err)
		}
	})

	t.Run("DotProduct and DotProductLEBytes parity across lengths", func(t *testing.T) {
		for _, n := range []int{1, 2, 3, 4, 5, 7, 8, 9, 384} {
			a := make([]float32, n)
			b := make([]float32, n)
			for i := range n {
				a[i] = float32((i%7)+1) * 0.1
				b[i] = float32((i%5)+1) * 0.2
			}
			blob, err := EncodeVector(b)
			if err != nil {
				t.Fatalf("len=%d EncodeVector: %v", n, err)
			}
			decB, err := DecodeVector(blob)
			if err != nil {
				t.Fatalf("len=%d DecodeVector: %v", n, err)
			}
			normA, err := Normalize(a)
			if err != nil {
				t.Fatalf("len=%d Normalize: %v", n, err)
			}
			dp, err := DotProduct(normA, decB)
			if err != nil {
				t.Fatalf("len=%d DotProduct: %v", n, err)
			}
			dpb, ok := DotProductLEBytes(normA, blob)
			if !ok || math.Abs(float64(dp-dpb)) > 1e-5 {
				t.Errorf("len=%d parity mismatch: dp=%v dpb=%v ok=%v", n, dp, dpb, ok)
			}
		}
	})
}
