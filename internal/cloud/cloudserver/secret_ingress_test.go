package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
)

type errSecretScanner struct{ err error }

func (e errSecretScanner) Scan(context.Context, string) ([]secrets.Finding, error) {
	return nil, e.err
}

func TestMutationPush_SecretIngressGate(t *testing.T) {
	pemSecret := "-----BEGIN " + "RSA PRIVATE KEY-----\\nMIIEpAIBAAKCAQEA0123456789\\n-----END " + "RSA PRIVATE KEY-----"
	body := `{"created_by":"alice","entries":[{"project":"proj-a","entity":"observation","entity_key":"o-1","op":"upsert","payload":{"sync_id":"o-1","project":"proj-a","content":"` + pemSecret + `"}}]}`

	t.Run("rejects_secret_with_422_and_audits_without_leaking", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := newMutationTestServer(ms, "tok", []string{"proj-a"})

		req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ms.mutations) != 0 {
			t.Fatalf("expected 0 stored mutations, got %d", len(ms.mutations))
		}
		if !strings.Contains(rec.Body.String(), `"error_code":"secret_detected"`) {
			t.Fatalf("unexpected error body: %s", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "MIIEpAIBAAKCAQEA0123456789") {
			t.Fatalf("response leaked raw secret: %s", rec.Body.String())
		}
		if len(ms.auditCalls) != 1 || ms.auditCalls[0].Outcome != cloudstore.AuditOutcomeRejectedSecretDetected {
			t.Fatalf("unexpected audit calls: %+v", ms.auditCalls)
		}
		metaJSON, _ := json.Marshal(ms.auditCalls[0].Metadata)
		if strings.Contains(string(metaJSON), "MIIEpAIBAAKCAQEA0123456789") {
			t.Fatalf("audit metadata leaked raw secret: %s", metaJSON)
		}
	})

	t.Run("scanner_error_returns_503_fail_closed", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := New(ms, multiProjectAuth{token: "tok", projects: []string{"proj-a"}}, 0, WithSecretScanner(errSecretScanner{err: errors.New("boom")}))

		req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ms.mutations) != 0 {
			t.Fatalf("expected 0 stored mutations, got %d", len(ms.mutations))
		}
	})

	t.Run("nil_scanner_option_disables_check", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := New(ms, multiProjectAuth{token: "tok", projects: []string{"proj-a"}}, 0, WithSecretScanner(nil))

		req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 when scanner explicitly disabled (body=%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects_delete_op_with_secret_payload", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := newMutationTestServer(ms, "tok", []string{"proj-a"})
		awsKey := "AKIA" + "9X8Y7Z6W5V4U3T2S"
		delBody := `{"created_by":"alice","entries":[{"project":"proj-a","entity":"observation","entity_key":"o-del","op":"delete","payload":{"sync_id":"o-del","title":"leak","content":"` + awsKey + `"}}]}`

		req := httptest.NewRequest(http.MethodPost, "/sync/mutations/push", strings.NewReader(delBody))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 for delete op secret (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ms.mutations) != 0 {
			t.Fatalf("expected 0 stored mutations, got %d", len(ms.mutations))
		}
		if strings.Contains(rec.Body.String(), awsKey) {
			t.Fatalf("response leaked raw secret: %s", rec.Body.String())
		}
	})
}

func TestChunkPush_SecretIngressGate(t *testing.T) {
	awsKey := "AKIA" + "9X8Y7Z6W5V4U3T2S"
	payload := `{"project":"proj-a","created_by":"bob","data":{"sessions":[{"id":"s-1","directory":"/tmp/s-1","started_at":"2026-04-29T10:00:00Z"}],"observations":[{"sync_id":"o-1","session_id":"s-1","type":"config","title":"cfg","content":"key=` + awsKey + `","project":"proj-a","scope":"project"}]}}`

	t.Run("rejects_chunk_with_422_and_audits", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := newMutationTestServer(ms, "tok", []string{"proj-a"})

		req := httptest.NewRequest(http.MethodPost, "/sync/push", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ms.chunks) != 0 {
			t.Fatalf("expected 0 stored chunks, got %d", len(ms.chunks))
		}
		if strings.Contains(rec.Body.String(), awsKey) {
			t.Fatalf("response leaked raw secret: %s", rec.Body.String())
		}
		if len(ms.auditCalls) != 1 || ms.auditCalls[0].Action != cloudstore.AuditActionChunkPush || ms.auditCalls[0].Outcome != cloudstore.AuditOutcomeRejectedSecretDetected {
			t.Fatalf("unexpected audit calls: %+v", ms.auditCalls)
		}
	})

	t.Run("scanner_error_returns_503", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := New(ms, multiProjectAuth{token: "tok", projects: []string{"proj-a"}}, 0, WithSecretScanner(errSecretScanner{err: errors.New("boom")}))

		req := httptest.NewRequest(http.MethodPost, "/sync/push", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		if len(ms.chunks) != 0 {
			t.Fatalf("expected 0 stored chunks, got %d", len(ms.chunks))
		}
	})

	t.Run("rejects_extra_map_key_and_duplicate_key_secrets", func(t *testing.T) {
		ms := newFakeMutationStore()
		srv := newMutationTestServer(ms, "tok", []string{"proj-a"})
		ghKey := "ghp_" + "aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5"

		for name, body := range map[string]string{
			"map_key":       `{"project":"proj-a","created_by":"bob","data":{"` + awsKey + `":"ok","sessions":[],"observations":[]}}`,
			"duplicate_key": `{"project":"proj-a","created_by":"bob","data":{"sessions":[{"id":"s-1","directory":"/tmp/s-1","started_at":"2026-04-29T10:00:00Z"}],"observations":[{"sync_id":"o-1","session_id":"s-1","type":"config","title":"cfg","content":"` + ghKey + `","content":"clean","project":"proj-a","scope":"project"}]}}`,
		} {
			t.Run(name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/sync/push", bytes.NewBufferString(body))
				req.Header.Set("Authorization", "Bearer tok")
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)

				if rec.Code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
				}
				if len(ms.chunks) != 0 {
					t.Fatalf("expected 0 stored chunks, got %d", len(ms.chunks))
				}
			})
		}
	})
}
