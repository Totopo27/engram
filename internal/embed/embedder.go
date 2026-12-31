package embed

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ReasonNotConfigured        = "not_configured"
	ReasonTimeout              = "timeout"
	ReasonHTTPError            = "http_error"
	ReasonModelMismatch        = "model_mismatch"
	ReasonDimensionMismatch    = "dimension_mismatch"
	ReasonInvalidResponse      = "invalid_response"
	ReasonInsufficientCoverage = "insufficient_coverage"

	DefaultTimeout       = 300 * time.Millisecond
	maxResponseBody      = 16 << 20
	maxErrorSnippetBytes = 256
)

// EmbedError classifies embedding failures into deterministic fallback reasons.
type EmbedError struct {
	Reason     string
	StatusCode int
	Message    string
	Err        error
}

func (e *EmbedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString("embed: ")
	if e.Reason != "" {
		b.WriteString(e.Reason)
	} else {
		b.WriteString("error")
	}
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, " (status %d)", e.StatusCode)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *EmbedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// FallbackReason maps an error from an Embedder into an explicit search fallback reason.
func FallbackReason(err error) string {
	if err == nil {
		return ""
	}
	var ee *EmbedError
	if errors.As(err, &ee) && ee.Reason != "" {
		return ee.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ReasonTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ReasonTimeout
	}
	return ReasonHTTPError
}

// Embedder produces unit-normalized dense vectors for text inputs.
type Embedder interface {
	Model() string
	Embed(ctx context.Context, inputs []string) ([][]float32, error)
}

// Config configures the optional OpenAI-compatible HTTP embedding client.
type Config struct {
	URL         string
	Model       string
	APIKey      string
	Timeout     time.Duration
	MinScore    float32
	HasMinScore bool
}

// ConfigFromEnv loads opt-in embedding configuration from environment variables.
// It returns ok=false when either ENGRAM_EMBEDDING_URL or ENGRAM_EMBEDDING_MODEL is blank.
func ConfigFromEnv() (Config, bool) {
	rawURL := strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_URL"))
	model := strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_MODEL"))
	if rawURL == "" || model == "" {
		return Config{}, false
	}
	timeout := DefaultTimeout
	if rawTimeout := strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_TIMEOUT_MS")); rawTimeout != "" {
		if ms, err := strconv.Atoi(rawTimeout); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}
	var minScore float32
	hasMinScore := false
	if rawMin := strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_MIN_SCORE")); rawMin != "" {
		if v, err := strconv.ParseFloat(rawMin, 32); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= -1.0 && v <= 1.0 {
			minScore = float32(v)
			hasMinScore = true
		}
	}
	return Config{
		URL:         rawURL,
		Model:       model,
		APIKey:      strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_API_KEY")),
		Timeout:     timeout,
		MinScore:    minScore,
		HasMinScore: hasMinScore,
	}, true
}

func normalizeEndpointURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	path := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(path, "/embeddings"):
		u.Path = path
	case strings.HasSuffix(path, "/v1"):
		u.Path = path + "/embeddings"
	case path == "":
		u.Path = "/v1/embeddings"
	default:
		u.Path = path
	}
	return u.String()
}

func noRedirectPolicy(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func validateEndpointURL(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
		return &EmbedError{
			Reason:  ReasonNotConfigured,
			Message: "embedding endpoint must be a valid http or https URL",
		}
	}
	return nil
}

func unwrapTransportError(err error) error {
	var urlErr *url.Error
	for errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	return err
}

func sanitizeRedirectMessage(location string) string {
	const suffix = ": embedding client does not follow redirects"
	if parsed, err := url.Parse(location); err == nil {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.Fragment = ""
		if target := parsed.String(); target != "" {
			return "redirect blocked to " + target + suffix
		}
	}
	return "redirect blocked" + suffix
}

func formatHTTPErrorSnippet(status int, body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || strings.HasPrefix(trimmed, "<") {
		return fmt.Sprintf("HTTP %d error", status)
	}
	return truncateUTF8Bytes(trimmed, maxErrorSnippetBytes)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// HTTPClient calls an OpenAI-compatible POST /v1/embeddings endpoint using stdlib net/http.
type HTTPClient struct {
	endpoint  string
	model     string
	authorize func(*http.Request)
	client    *http.Client
}

// NewHTTPClient constructs an HTTPClient with strict timeout and validation defaults.
func NewHTTPClient(cfg Config) *HTTPClient {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	var authorize func(*http.Request)
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		headerValue := "Bearer " + key
		authorize = func(req *http.Request) {
			req.Header.Set("Authorization", headerValue)
		}
	}
	return &HTTPClient{
		endpoint:  normalizeEndpointURL(cfg.URL),
		model:     strings.TrimSpace(cfg.Model),
		authorize: authorize,
		client:    &http.Client{Timeout: timeout, CheckRedirect: noRedirectPolicy},
	}
}

func (c *HTTPClient) Model() string {
	if c == nil {
		return ""
	}
	return c.model
}

// WithTimeout returns a shallow copy of c using a new http.Client with timeout.
// It does not mutate c. Non-positive timeouts fall back to DefaultTimeout.
func (c *HTTPClient) WithTimeout(timeout time.Duration) *HTTPClient {
	if c == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &HTTPClient{
		endpoint:  c.endpoint,
		model:     c.model,
		authorize: c.authorize,
		client:    &http.Client{Timeout: timeout, CheckRedirect: noRedirectPolicy},
	}
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Model string `json:"model"`
	Data  []struct {
		Index     *int      `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
}

// Embed requests embeddings for inputs, validates model/dimensions/finiteness,
// and returns L2-normalized vectors in input order.
func (c *HTTPClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if c == nil || c.endpoint == "" || c.model == "" {
		return nil, &EmbedError{Reason: ReasonNotConfigured, Message: "embedding endpoint and model are required"}
	}
	if err := validateEndpointURL(c.endpoint); err != nil {
		return nil, err
	}

	payload, err := json.Marshal(embedRequest{
		Model: c.model,
		Input: inputs,
	})
	if err != nil {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "marshal request", Err: err}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, &EmbedError{Reason: ReasonNotConfigured, Message: "invalid embedding request"}
	}
	req.Header.Set("Content-Type", "application/json")
	if c.authorize != nil {
		c.authorize(req)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		cause := unwrapTransportError(err)
		reason := FallbackReason(cause)
		return nil, &EmbedError{Reason: reason, Message: "request failed", Err: cause}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		cause := unwrapTransportError(err)
		reason := FallbackReason(cause)
		return nil, &EmbedError{Reason: reason, Message: "read response body", Err: cause}
	}
	if len(body) > maxResponseBody {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "response body exceeds 16 MiB limit"}
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, &EmbedError{
			Reason:     ReasonHTTPError,
			StatusCode: resp.StatusCode,
			Message:    sanitizeRedirectMessage(resp.Header.Get("Location")),
		}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, &EmbedError{
			Reason:     ReasonHTTPError,
			StatusCode: resp.StatusCode,
			Message:    formatHTTPErrorSnippet(resp.StatusCode, body),
		}
	}

	var decoded embedResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "invalid JSON response", Err: err}
	}
	if decoded.Model != "" && strings.TrimSpace(decoded.Model) != c.model {
		return nil, &EmbedError{
			Reason:  ReasonModelMismatch,
			Message: fmt.Sprintf("expected model %q, got %q", c.model, decoded.Model),
		}
	}
	if len(decoded.Data) != len(inputs) {
		return nil, &EmbedError{
			Reason:  ReasonInvalidResponse,
			Message: fmt.Sprintf("expected %d embeddings, got %d", len(inputs), len(decoded.Data)),
		}
	}

	out := make([][]float32, len(inputs))
	seen := make([]bool, len(inputs))
	dims := 0

	for pos, item := range decoded.Data {
		idx := pos
		if item.Index != nil {
			idx = *item.Index
		}
		if idx < 0 || idx >= len(inputs) {
			return nil, &EmbedError{
				Reason:  ReasonInvalidResponse,
				Message: fmt.Sprintf("embedding index %d out of bounds for %d inputs", idx, len(inputs)),
			}
		}
		if seen[idx] {
			return nil, &EmbedError{
				Reason:  ReasonInvalidResponse,
				Message: fmt.Sprintf("duplicate embedding index %d", idx),
			}
		}
		seen[idx] = true

		if len(item.Embedding) == 0 {
			return nil, &EmbedError{
				Reason:  ReasonInvalidResponse,
				Message: fmt.Sprintf("empty embedding at index %d", idx),
			}
		}
		if dims == 0 {
			dims = len(item.Embedding)
		} else if len(item.Embedding) != dims {
			return nil, &EmbedError{
				Reason:  ReasonDimensionMismatch,
				Message: fmt.Sprintf("expected %d dimensions, got %d at index %d", dims, len(item.Embedding), idx),
			}
		}

		vec := make([]float32, dims)
		var normSq float64
		for i, v := range item.Embedding {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, &EmbedError{
					Reason:  ReasonInvalidResponse,
					Message: fmt.Sprintf("non-finite value at index %d[%d]", idx, i),
				}
			}
			f := float32(v)
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return nil, &EmbedError{
					Reason:  ReasonInvalidResponse,
					Message: fmt.Sprintf("float32 overflow at index %d[%d]", idx, i),
				}
			}
			vec[i] = f
			normSq += float64(f) * float64(f)
		}
		if normSq == 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
			return nil, &EmbedError{
				Reason:  ReasonInvalidResponse,
				Message: fmt.Sprintf("zero-norm embedding at index %d", idx),
			}
		}
		norm := math.Sqrt(normSq)
		for i := range vec {
			vec[i] = float32(float64(vec[i]) / norm)
		}
		out[idx] = vec
	}

	return out, nil
}

// Normalize validates vec and returns a unit-norm (L2=1.0) copy.
func Normalize(vec []float32) ([]float32, error) {
	if len(vec) == 0 {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "empty vector"}
	}
	var normSq float64
	for i, v := range vec {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: fmt.Sprintf("non-finite value at [%d]", i)}
		}
		normSq += fv * fv
	}
	if normSq == 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "zero-norm vector"}
	}
	norm := math.Sqrt(normSq)
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = float32(float64(v) / norm)
	}
	return out, nil
}

// EncodeVector L2-normalizes vec and encodes it as packed little-endian float32 bytes.
func EncodeVector(vec []float32) ([]byte, error) {
	norm, err := Normalize(vec)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, len(norm)*4)
	for i, v := range norm {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf, nil
}

// DecodeVector decodes packed little-endian float32 bytes and rejects non-finite values.
func DecodeVector(blob []byte) ([]float32, error) {
	if len(blob) == 0 || len(blob)%4 != 0 {
		return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: "invalid vector byte length"}
	}
	n := len(blob) / 4
	out := make([]float32, n)
	for i := range n {
		v := math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return nil, &EmbedError{Reason: ReasonInvalidResponse, Message: fmt.Sprintf("non-finite value at [%d]", i)}
		}
		out[i] = v
	}
	return out, nil
}

// DotProduct computes the inner product of two equal-length float32 vectors.
func DotProduct(a, b []float32) (float32, error) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, &EmbedError{
			Reason:  ReasonDimensionMismatch,
			Message: fmt.Sprintf("vector length mismatch: %d vs %d", len(a), len(b)),
		}
	}
	var s0, s1, s2, s3 float32
	i := 0
	n := len(a)
	for ; i+3 < n; i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		sum += a[i] * b[i]
	}
	return sum, nil
}

// DotProductLEBytes computes the dot product of query against a packed little-endian
// float32 byte slice with zero heap allocations. Returns ok=false on length mismatch.
func DotProductLEBytes(query []float32, blob []byte) (float32, bool) {
	n := len(query)
	if n == 0 || len(blob) != n*4 {
		return 0, false
	}
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		off := i * 4
		b0 := math.Float32frombits(binary.LittleEndian.Uint32(blob[off : off+4]))
		b1 := math.Float32frombits(binary.LittleEndian.Uint32(blob[off+4 : off+8]))
		b2 := math.Float32frombits(binary.LittleEndian.Uint32(blob[off+8 : off+12]))
		b3 := math.Float32frombits(binary.LittleEndian.Uint32(blob[off+12 : off+16]))
		s0 += query[i] * b0
		s1 += query[i+1] * b1
		s2 += query[i+2] * b2
		s3 += query[i+3] * b3
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		off := i * 4
		sum += query[i] * math.Float32frombits(binary.LittleEndian.Uint32(blob[off:off+4]))
	}
	return sum, true
}
