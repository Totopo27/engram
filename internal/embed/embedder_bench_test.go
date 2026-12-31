package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func BenchmarkValidateEndpointURL(b *testing.B) {
	cases := []struct {
		name     string
		endpoint string
	}{
		{"valid_plain", "https://api.example.com/v1/embeddings"},
		{"valid_query", "https://example.openai.azure.com/openai/deployments/emb/embeddings?api-version=2024"},
		{"invalid_scheme", "ftp://localhost:11434/v1/embeddings"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = validateEndpointURL(tc.endpoint)
			}
		})
	}
}

func makeLoopbackEmbedPayload(b *testing.B, batch, dims int) []byte {
	b.Helper()
	type item struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	}
	type resp struct {
		Model string `json:"model"`
		Data  []item `json:"data"`
	}
	data := make([]item, batch)
	for i := range batch {
		vec := make([]float64, dims)
		for j := range dims {
			vec[j] = float64((i+j)%13+1) * 0.05
		}
		data[i] = item{Index: i, Embedding: vec}
	}
	raw, err := json.Marshal(resp{Model: "bench-model", Data: data})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}
	return raw
}

func BenchmarkHTTPClient_Embed_Loopback(b *testing.B) {
	ctx := context.Background()
	cases := []struct {
		name  string
		batch int
		dims  int
	}{
		{"batch_1_dim384", 1, 384},
		{"batch_16_dim384", 16, 384},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			payload := makeLoopbackEmbedPayload(b, tc.batch, tc.dims)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(payload)
			}))
			defer srv.Close()

			inputs := make([]string, tc.batch)
			for i := range tc.batch {
				inputs[i] = "benchmark observation text for loopback embedding call"
			}
			client := NewHTTPClient(Config{
				URL:     srv.URL,
				Model:   "bench-model",
				APIKey:  "bench-key",
				Timeout: 5 * time.Second,
			})
			// Warm up keep-alive connection.
			if _, err := client.Embed(ctx, inputs); err != nil {
				b.Fatalf("warmup Embed: %v", err)
			}

			b.ResetTimer()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := client.Embed(ctx, inputs); err != nil {
					b.Fatalf("Embed: %v", err)
				}
			}
		})
	}
}

func BenchmarkHTTPClient_RedirectBlocked(b *testing.B) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://user:secret@redirect.example/next?token=abc#frag")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	client := NewHTTPClient(Config{
		URL:     srv.URL,
		Model:   "bench-model",
		APIKey:  "bench-key",
		Timeout: 5 * time.Second,
	})
	inputs := []string{"redirect test"}

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := client.Embed(ctx, inputs); err == nil {
			b.Fatal("expected redirect error")
		}
	}
}

func BenchmarkFormatHTTPErrorSnippet(b *testing.B) {
	cases := []struct {
		name   string
		status int
		body   []byte
	}{
		{"ascii_500B", http.StatusInternalServerError, []byte(strings.Repeat("E", 500))},
		{"utf8_400B", http.StatusInternalServerError, []byte(strings.Repeat("é", 200))},
		{"html_502", http.StatusBadGateway, []byte("<html><body>Bad Gateway</body></html>")},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = formatHTTPErrorSnippet(tc.status, tc.body)
			}
		})
	}
}
