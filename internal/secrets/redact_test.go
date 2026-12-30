package secrets

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type funcScanner func(ctx context.Context, text string) ([]Finding, error)

func (f funcScanner) Scan(ctx context.Context, text string) ([]Finding, error) {
	return f(ctx, text)
}

func TestRedact_PlainMultipleOverlappingAndEncoded(t *testing.T) {
	ctx := context.Background()
	scanner := NewBuiltinScanner()

	t.Run("multiple_secrets_redacted_cleanly", func(t *testing.T) {
		aws := testAWSAccessKey()
		gh := testGitHubToken()
		in := "aws=" + aws + " and gh=" + gh
		res, err := Redact(ctx, scanner, in)
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		if !res.Changed || res.Unredactable {
			t.Fatalf("unexpected result flags: %+v", res)
		}
		if strings.Contains(res.Text, aws) || strings.Contains(res.Text, gh) {
			t.Fatalf("raw secret remained in redacted text: %q", res.Text)
		}
		if !strings.Contains(res.Text, "[REDACTED:aws_access_key]") || !strings.Contains(res.Text, "[REDACTED:github_token]") {
			t.Fatalf("expected detector markers in %q", res.Text)
		}
		if got := strings.Join(res.Detectors, ","); got != "aws_access_key,github_token" {
			t.Fatalf("detectors = %q", got)
		}
	})

	t.Run("database_uri_replaces_only_password_and_passes_rescan", func(t *testing.T) {
		pw := testDBPassword()
		in := "DSN=postgres://appuser:" + pw + "@db.internal:5432/engram?sslmode=require"
		res, err := Redact(ctx, scanner, in)
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		if !res.Changed || res.Unredactable {
			t.Fatalf("unexpected result: %+v", res)
		}
		want := "DSN=postgres://appuser:[REDACTED:database_uri]@db.internal:5432/engram?sslmode=require"
		if res.Text != want {
			t.Fatalf("redacted = %q, want %q", res.Text, want)
		}
	})

	t.Run("overlapping_spans_merged_deterministically", func(t *testing.T) {
		calls := 0
		s := funcScanner(func(_ context.Context, text string) ([]Finding, error) {
			calls++
			if calls == 1 {
				return []Finding{
					{Detector: "d1", Start: 4, End: 10, Encoding: EncodingPlain, raw: text[4:10]},
					{Detector: "d2", Start: 8, End: 14, Encoding: EncodingPlain, raw: text[8:14]},
				}, nil
			}
			return nil, nil
		})
		res, err := Redact(ctx, s, "0123456789abcdef")
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		if res.Text != "0123[REDACTED:d1]ef" || !res.Changed || res.Unredactable {
			t.Fatalf("unexpected merged result: %+v", res)
		}
	})

	t.Run("encoded_secret_is_unredactable_without_mutation", func(t *testing.T) {
		in := "payload=" + base64.StdEncoding.EncodeToString([]byte("aws="+testAWSAccessKey()+" extra-padding"))
		res, err := Redact(ctx, scanner, in)
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		if !res.Unredactable || res.Changed || res.Text != in {
			t.Fatalf("expected unredactable unchanged text, got %+v", res)
		}
	})

	t.Run("second_pass_exposure_marks_unredactable", func(t *testing.T) {
		calls := 0
		s := funcScanner(func(_ context.Context, _ string) ([]Finding, error) {
			calls++
			if calls == 1 {
				return []Finding{{Detector: "first", Start: 0, End: 4, Encoding: EncodingPlain}}, nil
			}
			return []Finding{{Detector: "second", Start: 0, End: 4, Encoding: EncodingPlain}}, nil
		})
		in := "abcd-secret"
		res, err := Redact(ctx, s, in)
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		if !res.Unredactable || res.Changed || res.Text != in {
			t.Fatalf("expected unredactable on dirty rescan, got %+v", res)
		}
		if got := strings.Join(res.Detectors, ","); got != "first,second" {
			t.Fatalf("detectors = %q, want first,second", got)
		}
	})

	t.Run("nil_scanner_and_scan_error_fail_closed", func(t *testing.T) {
		if _, err := Redact(ctx, nil, "hello"); err == nil {
			t.Fatal("expected error for nil scanner")
		}
		boom := errors.New("boom")
		s := funcScanner(func(context.Context, string) ([]Finding, error) { return nil, boom })
		if _, err := Redact(ctx, s, "hello"); !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
	})

	t.Run("finding_json_and_redact_output_never_leak_raw_secret", func(t *testing.T) {
		secret := testStripeKey()
		findings, err := scanner.Scan(ctx, "stripe="+secret)
		if err != nil {
			t.Fatalf("Scan error: %v", err)
		}
		rawJSON, err := json.Marshal(findings)
		if err != nil {
			t.Fatalf("marshal findings: %v", err)
		}
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("serialized findings leaked raw secret: %s", rawJSON)
		}
		res, err := Redact(ctx, scanner, "stripe="+secret)
		if err != nil {
			t.Fatalf("Redact error: %v", err)
		}
		resJSON, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("marshal redact result: %v", err)
		}
		if strings.Contains(string(resJSON), secret) {
			t.Fatalf("serialized redact result leaked raw secret: %s", resJSON)
		}
	})
}
