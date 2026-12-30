package secrets

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func testAWSAccessKey() string   { return "AKIA" + "9X8Y7Z6W5V4U3T2S" }
func testGitHubToken() string    { return "ghp_" + "aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5" }
func testGitHubFinePat() string  { return "github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnop" }
func testStripeKey() string      { return "sk_live_" + "4eC39HqLyjWDarjtT1zdp7dc" }
func testAnthropicKey() string   { return "sk-ant-" + "api03-AbCdEfGhIjKlMnOpQrStUvWxYz012345" }
func testOpenAIKey() string      { return "sk-proj-" + "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789" }
func testSlackToken() string     { return "xoxb-" + "1234567890-1234567890123-AbCdEfGhIjKlMnOpQrStUvWx" }
func testPEMKey() string         { return "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0123456789\n-----END " + "RSA PRIVATE KEY-----" }
func testJWT() string            { return "eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxMjM0NTY3ODkwIn0" + ".SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c" }
func testBearerSecret() string   { return "qR9vK2mL8xP4wT7zN1bC6fD3hJ5yA0sE" }
func testDBPassword() string     { return "Sup3rS3cretPw" }

func TestBuiltinScanner_DetectorsAndFalsePositives(t *testing.T) {
	scanner := NewBuiltinScanner()
	ctx := context.Background()

	cases := []struct {
		name     string
		input    string
		wantDets []string
		wantEnc  Encoding
	}{
		{"aws_access_key", "key=" + testAWSAccessKey(), []string{"aws_access_key"}, EncodingPlain},
		{"github_classic_token", "token: " + testGitHubToken(), []string{"github_token"}, EncodingPlain},
		{"github_fine_grained_pat", "pat " + testGitHubFinePat(), []string{"github_token"}, EncodingPlain},
		{"stripe_live_key", "stripe " + testStripeKey(), []string{"stripe_key"}, EncodingPlain},
		{"anthropic_key_not_duplicated_as_openai", "cfg " + testAnthropicKey(), []string{"anthropic_api_key"}, EncodingPlain},
		{"openai_key", "cfg " + testOpenAIKey(), []string{"openai_api_key"}, EncodingPlain},
		{"slack_token", "slack " + testSlackToken(), []string{"slack_token"}, EncodingPlain},
		{"private_key_pem", "pem:\n" + testPEMKey(), []string{"private_key_pem"}, EncodingPlain},
		{"jwt_token", "jwt=" + testJWT(), []string{"jwt_token"}, EncodingPlain},
		{"database_uri", "postgres://appuser:" + testDBPassword() + "@db.internal:5432/engram", []string{"database_uri"}, EncodingPlain},
		{"bearer_high_entropy", "Authorization: Bearer " + testBearerSecret(), []string{"bearer_token"}, EncodingPlain},
		{"empty_text", "", nil, ""},
		{"plain_prose", "Fixed retry backoff and SQLite WAL lock handling.", nil, ""},
		{"git_sha_and_uuid", "commit 0308b9c1f7e2a4b6c8d0e1f2a3b4c5d6e7f8a9b0 id=550e8400-e29b-41d4-a716-446655440000", nil, ""},
		{"sync_id", "sync_id=obs-a1b2c3d4e5f60718", nil, ""},
		{"compat_bearer_header_false_positive", "Authorization: Bearer accepted-by-compat-auth", nil, ""},
		{"placeholder_aws_key", "AKIAEXAMPLE123456789", nil, ""},
		{"placeholder_db_uri", "postgres://user:changeme123@localhost:5432/dev", nil, ""},
		{"redacted_db_uri", "postgres://user:[REDACTED:database_uri]@localhost:5432/prod", nil, ""},
		{
			name:     "base64_encoded_secret_flagged_as_encoded",
			input:    "blob=" + base64.StdEncoding.EncodeToString([]byte("aws_key="+testAWSAccessKey()+" padding-bytes-here")),
			wantDets: []string{"aws_access_key"},
			wantEnc:  EncodingEncoded,
		},
		{
			name:     "standalone_28char_base64_aws_key",
			input:    "blob=" + base64.StdEncoding.EncodeToString([]byte(testAWSAccessKey())),
			wantDets: []string{"aws_access_key"},
			wantEnc:  EncodingEncoded,
		},
		{
			name:     "db_password_containing_example_or_dummy_not_skipped",
			input:    "postgres://appuser:prod_example_dummy_99@db.internal:5432/engram",
			wantDets: []string{"database_uri"},
			wantEnc:  EncodingPlain,
		},
		{
			name:     "all_repeated_token_body_is_placeholder",
			input:    "ghp_" + strings.Repeat("x", 36),
			wantDets: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scanner.Scan(ctx, tc.input)
			if err != nil {
				t.Fatalf("Scan error: %v", err)
			}
			gotDets := DetectorNames(got)
			if strings.Join(gotDets, ",") != strings.Join(tc.wantDets, ",") {
				t.Fatalf("detectors = %v, want %v (findings=%+v)", gotDets, tc.wantDets, got)
			}
			if tc.wantEnc != "" {
				for _, f := range got {
					if f.Encoding != tc.wantEnc {
						t.Errorf("finding %+v encoding = %q, want %q", f, f.Encoding, tc.wantEnc)
					}
				}
			}
		})
	}
}

func TestBuiltinScanner_UTF8SpansAndCanceledContext(t *testing.T) {
	scanner := NewBuiltinScanner()
	prefix := "Configuración de producción: clave — "
	key := testAWSAccessKey()
	text := prefix + key + " listo."

	findings, err := scanner.Scan(context.Background(), text)
	if err != nil {
		t.Fatalf("Scan error: %v", err)
	}
	if len(findings) != 1 {
		t.Fatalf("got %d findings, want 1", len(findings))
	}
	if got := text[findings[0].Start:findings[0].End]; got != key {
		t.Fatalf("span slice = %q, want %q", got, key)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := scanner.Scan(ctx, text); err == nil {
		t.Fatal("expected error for canceled context")
	}
}
