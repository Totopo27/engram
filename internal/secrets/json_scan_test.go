package secrets

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestScanAndRedactJSON(t *testing.T) {
	ctx := context.Background()
	scanner := NewBuiltinScanner()

	t.Run("json_escaped_pem_and_unicode_escaped_aws_key", func(t *testing.T) {
		escapedAWS := `\u0041KIA` + "9X8Y7Z6W5V4U3T2S"
		raw := []byte(`{"nested":[{"pem":"-----BEGIN ` + `RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0123456789\n-----END ` + `RSA PRIVATE KEY-----"}],"aws":"` + escapedAWS + `"}`)

		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "aws_access_key,private_key_pem" {
			t.Fatalf("detectors = %q, want aws_access_key,private_key_pem", got)
		}

		out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("RedactJSON error: %v", err)
		}
		if !changed || unredactable {
			t.Fatalf("unexpected redact flags: changed=%v unredactable=%v", changed, unredactable)
		}
		if got := strings.Join(dets, ","); got != "aws_access_key,private_key_pem" {
			t.Fatalf("dets = %q", got)
		}
		if strings.Contains(string(out), testAWSAccessKey()) || strings.Contains(string(out), "PRIVATE KEY") {
			t.Fatalf("secret leaked in RedactJSON output: %s", out)
		}
	})

	t.Run("invalid_json_fallback_still_detects_secret", func(t *testing.T) {
		raw := []byte(`{broken json ` + testAWSAccessKey())
		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "aws_access_key" {
			t.Fatalf("detectors = %q, want aws_access_key", got)
		}
		out, changed, unredactable, _, err := RedactJSON(ctx, scanner, raw)
		if err != nil || !changed || unredactable || strings.Contains(string(out), testAWSAccessKey()) {
			t.Fatalf("unexpected fallback redact: out=%q changed=%v unredactable=%v err=%v", out, changed, unredactable, err)
		}
	})

	t.Run("unredactable_json_leaf_leaves_input_unchanged", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString([]byte("key=" + testAWSAccessKey() + " padding-data"))
		raw := []byte(`{"ok":"clean","blob":"` + b64 + `"}`)
		out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("RedactJSON error: %v", err)
		}
		if !unredactable || changed || string(out) != string(raw) {
			t.Fatalf("expected unredactable unchanged output, got changed=%v unredactable=%v out=%s", changed, unredactable, out)
		}
		if got := strings.Join(dets, ","); got != "aws_access_key" {
			t.Fatalf("dets = %q", got)
		}
	})

	t.Run("nil_scanner_fails_closed", func(t *testing.T) {
		if _, err := ScanJSON(ctx, nil, []byte(`{"a":"b"}`)); err == nil {
			t.Fatal("expected error for nil scanner in ScanJSON")
		}
		if _, _, _, _, err := RedactJSON(ctx, nil, []byte(`{"a":"b"}`)); err == nil {
			t.Fatal("expected error for nil scanner in RedactJSON")
		}
	})
}
