package embed

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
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

func TestP5_HTTPClient_SecurityHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("redirects blocked without contacting target or leaking location secrets", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
		}))
		defer target.Close()

		for _, status := range []int{
			http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect,
		} {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				locations := []string{
					target.URL + "/steal?secret=1#frag",
					"https://user:supersecret@evil.example/steal?token=tok_leak#frag",
				}
				for _, loc := range locations {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Location", loc)
						w.WriteHeader(status)
					}))
					orig := NewHTTPClient(Config{URL: srv.URL, Model: "m-test", APIKey: "tok-auth-secret", Timeout: time.Second})
					clients := []struct {
						name string
						c    *HTTPClient
					}{
						{"orig", orig},
						{"with_timeout", orig.WithTimeout(time.Second)},
					}
					for _, tc := range clients {
						_, err := tc.c.Embed(ctx, []string{"hello"})
						if targetHits.Load() != 0 {
							srv.Close()
							t.Fatalf("%s followed redirect to target (%d hits)", tc.name, targetHits.Load())
						}
						var ee *EmbedError
						if !errors.As(err, &ee) || ee.Reason != ReasonHTTPError || ee.StatusCode != status {
							srv.Close()
							t.Fatalf("%s err=%v, want EmbedError{Reason:%s StatusCode:%d}", tc.name, err, ReasonHTTPError, status)
						}
						msg := err.Error()
						if !strings.Contains(strings.ToLower(msg), "redirect") {
							t.Errorf("%s error %q should mention redirect", tc.name, msg)
						}
						for _, forbidden := range []string{"supersecret", "tok_leak", "secret=1", "#frag", "tok-auth-secret"} {
							if strings.Contains(msg, forbidden) {
								t.Errorf("%s error %q leaked %q", tc.name, msg, forbidden)
							}
						}
					}
					srv.Close()
				}
			})
		}
	})

	t.Run("transport errors unwrap url.Error and omit URL credentials", func(t *testing.T) {
		closedSrv := httptest.NewServer(http.NotFoundHandler())
		closedParsed, err := url.Parse(closedSrv.URL)
		if err != nil {
			t.Fatalf("parse closed url: %v", err)
		}
		closedSrv.Close()

		closedURL := fmt.Sprintf("http://user:topsecret@%s/v1?api_key=leak123", closedParsed.Host)
		cClosed := NewHTTPClient(Config{URL: closedURL, Model: "m-test", Timeout: time.Second})
		_, err = cClosed.Embed(ctx, []string{"hello"})
		if got := FallbackReason(err); got != ReasonHTTPError {
			t.Fatalf("closed reason = %q (err=%v), want %q", got, err, ReasonHTTPError)
		}
		for _, forbidden := range []string{"topsecret", "leak123", "api_key"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Errorf("connection error %q leaked %q", err.Error(), forbidden)
			}
		}

		stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer stalledSrv.Close()
		stalledParsed, err := url.Parse(stalledSrv.URL)
		if err != nil {
			t.Fatalf("parse stalled url: %v", err)
		}
		stalledURL := fmt.Sprintf("http://user:topsecret@%s/v1?api_key=leak123", stalledParsed.Host)

		cTimeout := NewHTTPClient(Config{URL: stalledURL, Model: "m-test", Timeout: 40 * time.Millisecond})
		_, err = cTimeout.Embed(ctx, []string{"hello"})
		if got := FallbackReason(err); got != ReasonTimeout {
			t.Fatalf("timeout reason = %q (err=%v), want %q", got, err, ReasonTimeout)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("timeout err=%v should satisfy errors.Is(context.DeadlineExceeded)", err)
		}
		for _, forbidden := range []string{"topsecret", "leak123", "api_key"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Errorf("timeout error %q leaked %q", err.Error(), forbidden)
			}
		}

		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = cTimeout.WithTimeout(time.Second).Embed(cancelCtx, []string{"hello"})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled err=%v should satisfy errors.Is(context.Canceled)", err)
		}
		for _, forbidden := range []string{"topsecret", "leak123", "api_key"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Errorf("canceled error %q leaked %q", err.Error(), forbidden)
			}
		}
	})

	t.Run("invalid endpoint URL rejected without echoing input while query params stay valid", func(t *testing.T) {
		badURLs := []string{
			"ftp://localhost:11434/v1",
			"file:///etc/passwd",
			"https://",
			"sk-pasted-secret-key",
			"http://localhost:11434/v1#frag",
		}
		for _, raw := range badURLs {
			c := NewHTTPClient(Config{URL: raw, Model: "m-test", Timeout: time.Second})
			_, err := c.Embed(ctx, []string{"hello"})
			if got := FallbackReason(err); got != ReasonNotConfigured {
				t.Errorf("url=%q reason=%q (err=%v), want %q", raw, got, err, ReasonNotConfigured)
			}
			if err != nil && strings.Contains(err.Error(), raw) {
				t.Errorf("error %q echoed raw invalid URL %q", err.Error(), raw)
			}
		}

		var gotRequestURI string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRequestURI = r.URL.RequestURI()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
		}))
		defer srv.Close()

		c := NewHTTPClient(Config{URL: srv.URL + "/v1?api-version=2024", Model: "m-test", Timeout: time.Second})
		if vecs, err := c.Embed(ctx, []string{"hello"}); err != nil || len(vecs) != 1 {
			t.Fatalf("Azure-style query URL failed: vecs=%v err=%v", vecs, err)
		}
		if gotRequestURI != "/v1/embeddings?api-version=2024" {
			t.Fatalf("RequestURI = %q, want /v1/embeddings?api-version=2024", gotRequestURI)
		}
	})

	t.Run("apiKey is not exposed in formatted client structs", func(t *testing.T) {
		const secret = "tok-super-secret-xyz"
		c := NewHTTPClient(Config{URL: "http://127.0.0.1:11434", Model: "m", APIKey: secret})
		c2 := c.WithTimeout(2 * time.Second)
		for name, v := range map[string]string{
			"c +%v":  fmt.Sprintf("%+v", c),
			"c %#v":  fmt.Sprintf("%#v", c),
			"c2 +%v": fmt.Sprintf("%+v", c2),
			"c2 %#v": fmt.Sprintf("%#v", c2),
		} {
			if strings.Contains(v, secret) {
				t.Errorf("%s leaked API key: %s", name, v)
			}
		}
	})

	t.Run("non-200 error snippet is UTF-8 safe and hides HTML edge bodies", func(t *testing.T) {
		utf8Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("é", 200)))
		}))
		defer utf8Srv.Close()

		cUTF8 := NewHTTPClient(Config{URL: utf8Srv.URL, Model: "m-test", Timeout: time.Second})
		_, err := cUTF8.Embed(ctx, []string{"hello"})
		var ee *EmbedError
		if !errors.As(err, &ee) || ee.StatusCode != http.StatusInternalServerError {
			t.Fatalf("utf8 err=%v", err)
		}
		if !utf8.ValidString(ee.Message) || len(ee.Message) > 256 {
			t.Errorf("invalid or oversized UTF-8 snippet: valid=%v len=%d msg=%q", utf8.ValidString(ee.Message), len(ee.Message), ee.Message)
		}

		htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html><body>Bad Gateway</body></html>"))
		}))
		defer htmlSrv.Close()

		cHTML := NewHTTPClient(Config{URL: htmlSrv.URL, Model: "m-test", Timeout: time.Second})
		_, err = cHTML.Embed(ctx, []string{"hello"})
		if !errors.As(err, &ee) || ee.Message != "HTTP 502 error" {
			t.Errorf("html err=%v, want Message=%q", err, "HTTP 502 error")
		}
	})
}
