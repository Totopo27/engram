package secrets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExternalScannerHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SECRET_SCANNER_HELPER") != "1" {
		return
	}
	mode := os.Getenv("HELPER_MODE")
	switch mode {
	case "clean":
		os.Exit(0)
	case "trufflehog_found":
		fmt.Println(`{"DetectorName":"AWS","DecoderName":"PLAIN","Raw":"` + testAWSAccessKey() + `"}`)
		os.Exit(183)
	case "trufflehog_encoded":
		fmt.Println(`{"DetectorName":"AWS","DecoderName":"BASE64","Raw":"` + testAWSAccessKey() + `"}`)
		os.Exit(183)
	case "trufflehog_bad_json":
		fmt.Println(`{not-json`)
		os.Exit(183)
	case "trufflehog_unexpected_exit":
		os.Exit(1)
	case "gitleaks_found":
		reportPath := ""
		for i, a := range os.Args {
			if a == "--report-path" && i+1 < len(os.Args) {
				reportPath = os.Args[i+1]
			}
		}
		payload := `[{"RuleID":"aws-access-token","Secret":"` + testAWSAccessKey() + `"}]`
		if err := os.WriteFile(reportPath, []byte(payload), 0o600); err != nil {
			os.Exit(9)
		}
		os.Exit(2)
	case "gitleaks_bad_json":
		reportPath := ""
		for i, a := range os.Args {
			if a == "--report-path" && i+1 < len(os.Args) {
				reportPath = os.Args[i+1]
			}
		}
		_ = os.WriteFile(reportPath, []byte(`{bad`), 0o600)
		os.Exit(2)
	case "gitleaks_unexpected_exit":
		os.Exit(3)
	case "sleep":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	default:
		os.Exit(99)
	}
}

func newHelperScanner(t *testing.T, kind, mode string) *ExternalScanner {
	t.Helper()
	// Wrap the current test binary through a tiny runner or invoke directly:
	// since ExternalScanner passes tool args directly, set env and point Binary at os.Args[0]
	// is not sufficient for subcommand args unless we use a tiny Go-compiled shim or batch.
	// Using a tiny compiled Go shim avoids shell quoting across Windows, macOS, and Linux.
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, kind+"-helper")
	if os.PathSeparator == '\\' {
		shim += ".bat"
		script := fmt.Sprintf("@echo off\r\nset GO_WANT_SECRET_SCANNER_HELPER=1\r\nset HELPER_MODE=%s\r\n\"%s\" -test.run=^TestExternalScannerHelperProcess$ -- %%*\r\n", mode, os.Args[0])
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatalf("write helper shim: %v", err)
		}
	} else {
		script := fmt.Sprintf("#!/bin/sh\nGO_WANT_SECRET_SCANNER_HELPER=1 HELPER_MODE=%s exec %q -test.run=^TestExternalScannerHelperProcess$ -- \"$@\"\n", mode, os.Args[0])
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatalf("write helper shim: %v", err)
		}
	}
	s, err := NewExternalScanner(kind, shim)
	if err != nil {
		t.Fatalf("NewExternalScanner: %v", err)
	}
	return s
}

func TestExternalScanner_Behaviors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping external scanner subprocess tests in -short")
	}
	ctx := context.Background()
	sample := "key=" + testAWSAccessKey()

	cases := []struct {
		name      string
		kind      string
		mode      string
		timeout   time.Duration
		wantErr   bool
		wantDet   string
		wantEnc   Encoding
	}{
		{"trufflehog_clean", "trufflehog", "clean", 5 * time.Second, false, "", ""},
		{"trufflehog_found_plain", "trufflehog", "trufflehog_found", 5 * time.Second, false, "AWS", EncodingPlain},
		{"trufflehog_found_encoded", "trufflehog", "trufflehog_encoded", 5 * time.Second, false, "AWS", EncodingEncoded},
		{"trufflehog_bad_json_fail_closed", "trufflehog", "trufflehog_bad_json", 5 * time.Second, true, "", ""},
		{"trufflehog_unexpected_exit_fail_closed", "trufflehog", "trufflehog_unexpected_exit", 5 * time.Second, true, "", ""},
		{"trufflehog_timeout_fail_closed", "trufflehog", "sleep", 100 * time.Millisecond, true, "", ""},
		{"gitleaks_clean", "gitleaks", "clean", 5 * time.Second, false, "", ""},
		{"gitleaks_found", "gitleaks", "gitleaks_found", 5 * time.Second, false, "aws-access-token", EncodingPlain},
		{"gitleaks_bad_json_fail_closed", "gitleaks", "gitleaks_bad_json", 5 * time.Second, true, "", ""},
		{"gitleaks_unexpected_exit_fail_closed", "gitleaks", "gitleaks_unexpected_exit", 5 * time.Second, true, "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newHelperScanner(t, tc.kind, tc.mode)
			s.Timeout = tc.timeout
			findings, err := s.Scan(ctx, sample)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got findings=%+v", findings)
				}
				if strings.Contains(err.Error(), testAWSAccessKey()) {
					t.Fatalf("error leaked raw secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantDet == "" {
				if len(findings) != 0 {
					t.Fatalf("expected clean scan, got %+v", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Detector != tc.wantDet || findings[0].Encoding != tc.wantEnc {
				t.Fatalf("findings = %+v, want detector=%q encoding=%q", findings, tc.wantDet, tc.wantEnc)
			}
		})
	}

	t.Run("missing_binary_fails_closed", func(t *testing.T) {
		s, err := NewExternalScanner("trufflehog", filepath.Join(t.TempDir(), "does-not-exist"))
		if err != nil {
			t.Fatalf("NewExternalScanner: %v", err)
		}
		if _, err := s.Scan(ctx, sample); err == nil {
			t.Fatal("expected error for missing binary")
		}
	})
}

func TestScannerFromEnv(t *testing.T) {
	t.Run("default_builtin", func(t *testing.T) {
		t.Setenv("ENGRAM_SECRET_SCANNER", "")
		t.Setenv("ENGRAM_SECRET_SCANNER_BIN", "")
		s, err := ScannerFromEnv()
		if err != nil {
			t.Fatalf("ScannerFromEnv error: %v", err)
		}
		if _, ok := s.(*BuiltinScanner); !ok {
			t.Fatalf("expected *BuiltinScanner, got %T", s)
		}
	})

	t.Run("explicit_builtin", func(t *testing.T) {
		t.Setenv("ENGRAM_SECRET_SCANNER", "builtin")
		s, err := ScannerFromEnv()
		if err != nil {
			t.Fatalf("ScannerFromEnv error: %v", err)
		}
		if _, ok := s.(*BuiltinScanner); !ok {
			t.Fatalf("expected *BuiltinScanner, got %T", s)
		}
	})

	t.Run("unsupported_scanner_fails_closed", func(t *testing.T) {
		t.Setenv("ENGRAM_SECRET_SCANNER", "unknown-tool")
		if _, err := ScannerFromEnv(); err == nil {
			t.Fatal("expected error for unsupported scanner")
		}
	})

	t.Run("missing_external_binary_fails_closed", func(t *testing.T) {
		t.Setenv("ENGRAM_SECRET_SCANNER", "trufflehog")
		t.Setenv("ENGRAM_SECRET_SCANNER_BIN", "")
		t.Setenv("PATH", t.TempDir())
		if _, err := ScannerFromEnv(); err == nil {
			t.Fatal("expected error when trufflehog is not on PATH")
		}
	})
}
