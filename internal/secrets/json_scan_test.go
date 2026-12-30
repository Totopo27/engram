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

	t.Run("trailing_json_token_secret_caught", func(t *testing.T) {
		gh := testGitHubToken()
		raw := []byte(`{"content":"clean"} "` + gh + `"`)
		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "github_token" {
			t.Fatalf("detectors = %q, want github_token", got)
		}
		out, changed, unredactable, _, err := RedactJSON(ctx, scanner, raw)
		if err != nil || !changed || unredactable || strings.Contains(string(out), gh) {
			t.Fatalf("unexpected trailing token redact: out=%q changed=%v unredactable=%v err=%v", out, changed, unredactable, err)
		}

		// Unicode-escaped secret before trailing garbage must fail closed as unredactable.
		escapedRaw := []byte(`{"content":"\u0041KIA9X8Y7Z6W5V4U3T2S"} trailing`)
		out2, changed2, unred2, dets2, err := RedactJSON(ctx, scanner, escapedRaw)
		if err != nil {
			t.Fatalf("RedactJSON escaped trailing error: %v", err)
		}
		if !unred2 || changed2 || string(out2) != string(escapedRaw) {
			t.Fatalf("expected unredactable unchanged output, got changed=%v unredactable=%v out=%s dets=%v", changed2, unred2, out2, dets2)
		}
	})

	t.Run("object_map_key_secret_detected_and_unredactable", func(t *testing.T) {
		aws := testAWSAccessKey()
		raw := []byte(`{"` + aws + `":"ok"}`)
		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "aws_access_key" {
			t.Fatalf("detectors = %q, want aws_access_key", got)
		}
		out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("RedactJSON error: %v", err)
		}
		if !unredactable || changed || string(out) != string(raw) {
			t.Fatalf("expected unredactable for map key secret, got changed=%v unredactable=%v out=%s dets=%v", changed, unredactable, out, dets)
		}
	})

	t.Run("duplicate_json_keys_smuggled_secret_detected_and_unredactable", func(t *testing.T) {
		gh := testGitHubToken()
		raw := []byte(`{"content":"` + gh + `","content":"clean"}`)
		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "github_token" {
			t.Fatalf("detectors = %q, want github_token", got)
		}
		out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("RedactJSON error: %v", err)
		}
		if !unredactable || changed || string(out) != string(raw) {
			t.Fatalf("expected unredactable for duplicate key secret, got changed=%v unredactable=%v out=%s dets=%v", changed, unredactable, out, dets)
		}
	})

	t.Run("double_encoded_json_unicode_escape_detected_and_redacted", func(t *testing.T) {
		raw := []byte(`"{\"content\":\"\\u0041KIA9X8Y7Z6W5V4U3T2S\"}"`)
		findings, err := ScanJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("ScanJSON error: %v", err)
		}
		if got := strings.Join(DetectorNames(findings), ","); got != "aws_access_key" {
			t.Fatalf("detectors = %q, want aws_access_key", got)
		}
		out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
		if err != nil {
			t.Fatalf("RedactJSON error: %v", err)
		}
		if !changed || unredactable {
			t.Fatalf("unexpected redact flags: changed=%v unredactable=%v out=%s dets=%v", changed, unredactable, out, dets)
		}
		if strings.Contains(string(out), testAWSAccessKey()) {
			t.Fatalf("secret survived double-encoded RedactJSON: %s", out)
		}
	})

	t.Run("nested_malformed_and_truncated_json_unicode_escape_fail_closed", func(t *testing.T) {
		cases := map[string]string{
			"trailing_garbage": `{"payload":"{\"k\":\"\\u0041KIA9X8Y7Z6W5V4U3T2S\"} trailing"}`,
			"truncated":        `{"payload":"{\"k\":\"\\u0041KIA9X8Y7Z6W5V4U3T2S\""}`,
		}
		for name, rawStr := range cases {
			t.Run(name, func(t *testing.T) {
				raw := []byte(rawStr)
				findings, err := ScanJSON(ctx, scanner, raw)
				if err != nil {
					t.Fatalf("ScanJSON error: %v", err)
				}
				if got := strings.Join(DetectorNames(findings), ","); got != "aws_access_key" {
					t.Fatalf("ScanJSON detectors = %q, want aws_access_key", got)
				}
				out, changed, unredactable, dets, err := RedactJSON(ctx, scanner, raw)
				if err != nil {
					t.Fatalf("RedactJSON error: %v", err)
				}
				if !unredactable || changed || string(out) != string(raw) {
					t.Fatalf("expected unredactable unchanged output, got changed=%v unredactable=%v dets=%v out=%s", changed, unredactable, dets, out)
				}
			})
		}
	})
}
