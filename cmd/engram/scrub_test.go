package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/cloudconfig"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
)

func captureStdoutStderr(t *testing.T, fn func()) (string, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
	}()

	fn()

	_ = wOut.Close()
	_ = wErr.Close()
	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, rOut)
	_, _ = io.Copy(&errBuf, rErr)
	_ = rOut.Close()
	_ = rErr.Close()
	return outBuf.String(), errBuf.String()
}

func TestCmdScrub_DryRunAndApplyJSON(t *testing.T) {
	secret := "AKIA" + "9X8Y7Z6W5V4U3T2S"
	dir := t.TempDir()
	cfg := store.FallbackConfig(dir)

	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("s-cli", "proj-cli", "/tmp/proj-cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s-cli",
		Type:      "config",
		Title:     "Key note",
		Content:   "AWS_KEY=" + secret,
		Project:   "proj-cli",
		Scope:     "project",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	oldArgs, oldExit := os.Args, exitFunc
	t.Cleanup(func() { os.Args, exitFunc = oldArgs, oldExit })
	exitFunc = func(code int) { t.Fatalf("unexpected exit %d", code) }

	// Dry-run JSON.
	os.Args = []string{"engram", "scrub", "--json"}
	out, errOut := captureStdoutStderr(t, func() { cmdScrub(cfg) })
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("scrub dry-run leaked raw secret: out=%q err=%q", out, errOut)
	}
	var dryReport store.ScrubReport
	if err := json.Unmarshal([]byte(out), &dryReport); err != nil {
		t.Fatalf("decode dry-run report: %v\nraw: %s", err, out)
	}
	if dryReport.Applied || dryReport.RedactedObservations != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}

	// Apply JSON.
	os.Args = []string{"engram", "scrub", "--apply", "--json"}
	out, errOut = captureStdoutStderr(t, func() { cmdScrub(cfg) })
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("scrub apply leaked raw secret: out=%q err=%q", out, errOut)
	}
	var applyReport store.ScrubReport
	if err := json.Unmarshal([]byte(out), &applyReport); err != nil {
		t.Fatalf("decode apply report: %v\nraw: %s", err, out)
	}
	if !applyReport.Applied || !applyReport.Vacuumed || applyReport.RedactedObservations != 1 {
		t.Fatalf("unexpected apply report: %+v", applyReport)
	}
}

func TestResolveCloudSecretScanner(t *testing.T) {
	t.Run("default_enabled_builtin", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_SECRET_SCAN", "")
		t.Setenv("ENGRAM_SECRET_SCANNER", "")
		sc, err := resolveCloudSecretScanner()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sc == nil {
			t.Fatal("expected non-nil default scanner")
		}
	})

	for _, val := range []string{"0", "false", "OFF", "no"} {
		t.Run("disabled_"+val, func(t *testing.T) {
			t.Setenv("ENGRAM_CLOUD_SECRET_SCAN", val)
			sc, err := resolveCloudSecretScanner()
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", val, err)
			}
			if sc != nil {
				t.Fatalf("expected nil scanner for %q, got %T", val, sc)
			}
		})
	}

	t.Run("invalid_cloud_flag", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_SECRET_SCAN", "maybe")
		if _, err := resolveCloudSecretScanner(); err == nil {
			t.Fatal("expected error for invalid ENGRAM_CLOUD_SECRET_SCAN")
		}
	})

	t.Run("invalid_scanner_kind", func(t *testing.T) {
		t.Setenv("ENGRAM_CLOUD_SECRET_SCAN", "1")
		t.Setenv("ENGRAM_SECRET_SCANNER", "unknown-tool")
		if _, err := resolveCloudSecretScanner(); err == nil {
			t.Fatal("expected error for invalid ENGRAM_SECRET_SCANNER")
		}
	})
}

func TestCmdSync_SecretEgressExitCodeAndWarning(t *testing.T) {
	oldArgs, oldExit, oldExport := os.Args, exitFunc, syncExport
	t.Cleanup(func() { os.Args, exitFunc, syncExport = oldArgs, oldExit, oldExport })

	dir := t.TempDir()
	cfg := store.FallbackConfig(dir)
	t.Setenv("ENGRAM_SECRET_SCANNER", "")
	t.Setenv("ENGRAM_CLOUD_SYNC", "")
	t.Setenv("ENGRAM_PROJECT", "proj-sync")

	// All dirty -> exit code 2.
	syncExport = func(_ *engramsync.Syncer, _, _ string) (*engramsync.SyncResult, error) {
		return nil, &engramsync.SecretEgressBlockedError{
			HeldObservations: 1,
			Detectors:        []string{"aws_access_key"},
		}
	}
	exitCode := -1
	exitFunc = func(code int) { exitCode = code }
	os.Args = []string{"engram", "sync", "--project", "proj-sync"}
	_, errOut := captureStdoutStderr(t, func() { cmdSync(cfg) })
	if exitCode != 2 {
		t.Fatalf("exitCode = %d, want 2 (stderr=%q)", exitCode, errOut)
	}
	if !strings.Contains(errOut, "secret egress blocked") || !strings.Contains(errOut, "aws_access_key") {
		t.Fatalf("unexpected stderr: %q", errOut)
	}

	// Partial hold -> warning printed to stderr, exit code unchanged.
	syncExport = func(_ *engramsync.Syncer, _, _ string) (*engramsync.SyncResult, error) {
		return &engramsync.SyncResult{
			ChunkID:              "abcd1234",
			SessionsExported:     1,
			ObservationsExported: 1,
			HeldObservations:     2,
			HeldDetectors:        []string{"github_token"},
		}, nil
	}
	exitCode = -1
	wd := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.MkdirAll(filepath.Join(wd, ".engram"), 0o700); err != nil {
		t.Fatal(err)
	}

	_, errOut = captureStdoutStderr(t, func() { cmdSync(cfg) })
	if exitCode != -1 {
		t.Fatalf("unexpected exit %d on partial hold (stderr=%q)", exitCode, errOut)
	}
	if !strings.Contains(errOut, "held back") || !strings.Contains(errOut, "github_token") || !strings.Contains(errOut, "engram scrub") {
		t.Fatalf("expected partial hold warning in stderr, got %q", errOut)
	}
}

func TestUpgradePaths_InvalidSecretScannerFailsClosed(t *testing.T) {
	t.Setenv("ENGRAM_SECRET_SCANNER", "nonexistent-scanner")
	cc := &cloudconfig.Config{ServerURL: "https://example.invalid", Token: "tok"}

	if _, err := runUpgradeBootstrap(nil, "proj-a", cc); err == nil {
		t.Fatal("expected runUpgradeBootstrap to fail closed on invalid ENGRAM_SECRET_SCANNER")
	}
	if _, err := runUpgradeRemirror(nil, "proj-a", cc); err == nil {
		t.Fatal("expected runUpgradeRemirror to fail closed on invalid ENGRAM_SECRET_SCANNER")
	}
}

func TestCmdSync_CloudImportPreservesSecretBlocked(t *testing.T) {
	dir := t.TempDir()
	cfg := store.FallbackConfig(dir)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkSyncBlocked("cloud:proj-a", "secret_egress_blocked", "held 1 dirty mutation"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	oldArgs, oldExit := os.Args, exitFunc
	oldImport, oldStatus := syncImportWithProgress, syncStatus
	t.Cleanup(func() {
		os.Args, exitFunc = oldArgs, oldExit
		syncImportWithProgress, syncStatus = oldImport, oldStatus
	})
	exitFunc = func(code int) { t.Fatalf("unexpected exit %d", code) }
	syncImportWithProgress = func(_ *engramsync.Syncer, _ func(engramsync.ImportProgress)) (*engramsync.ImportResult, error) {
		return &engramsync.ImportResult{}, nil
	}
	syncStatus = func(_ *engramsync.Syncer) (int, int, int, error) {
		return 0, 0, 0, nil
	}

	t.Setenv("ENGRAM_CLOUD_SYNC", "1")
	t.Setenv("ENGRAM_CLOUD_SERVER", "https://example.invalid")
	t.Setenv("ENGRAM_CLOUD_TOKEN", "tok")
	os.Args = []string{"engram", "sync", "--cloud", "--import", "--project", "proj-a"}

	captureStdoutStderr(t, func() { cmdSync(cfg) })

	s, err = store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	state, err := s.GetSyncState("cloud:proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.ReasonCode == nil || *state.ReasonCode != "secret_egress_blocked" {
		t.Fatalf("expected secret_egress_blocked preserved after cloud import, got %+v", state)
	}
}
