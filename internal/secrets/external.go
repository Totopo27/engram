package secrets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const defaultExternalScanTimeout = 30 * time.Second

// ExternalScanner delegates secret detection to an offline external CLI (trufflehog or gitleaks).
// Any binary, timeout, exit-code, or parsing error fails closed without leaking raw secret bytes.
type ExternalScanner struct {
	Kind    string
	Binary  string
	Timeout time.Duration
}

// NewExternalScanner constructs an ExternalScanner for "trufflehog" or "gitleaks".
func NewExternalScanner(kind, binary string) (*ExternalScanner, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k != "trufflehog" && k != "gitleaks" {
		return nil, fmt.Errorf("unsupported secret scanner %q (expected builtin, trufflehog, or gitleaks)", kind)
	}
	b := strings.TrimSpace(binary)
	if b == "" {
		return nil, fmt.Errorf("secret scanner %q binary path is empty", k)
	}
	return &ExternalScanner{
		Kind:    k,
		Binary:  b,
		Timeout: defaultExternalScanTimeout,
	}, nil
}

// ScannerFromEnv resolves the configured secret scanner from ENGRAM_SECRET_SCANNER
// and optional ENGRAM_SECRET_SCANNER_BIN. Defaults to BuiltinScanner when unset.
func ScannerFromEnv() (Scanner, error) {
	kind := strings.ToLower(strings.TrimSpace(os.Getenv("ENGRAM_SECRET_SCANNER")))
	if kind == "" || kind == "builtin" {
		return NewBuiltinScanner(), nil
	}
	if kind != "trufflehog" && kind != "gitleaks" {
		return nil, fmt.Errorf("unsupported ENGRAM_SECRET_SCANNER=%q (expected builtin, trufflehog, or gitleaks)", kind)
	}
	bin := strings.TrimSpace(os.Getenv("ENGRAM_SECRET_SCANNER_BIN"))
	if bin == "" {
		resolved, err := exec.LookPath(kind)
		if err != nil {
			return nil, fmt.Errorf("secret scanner %q not found in PATH: %w", kind, err)
		}
		bin = resolved
	}
	return NewExternalScanner(kind, bin)
}

// Scan stages text into a private temporary directory and runs the configured CLI offline.
func (s *ExternalScanner) Scan(ctx context.Context, text string) ([]Finding, error) {
	if s == nil {
		return nil, errors.New("external secret scanner is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if text == "" {
		return nil, nil
	}

	dir, err := os.MkdirTemp("", "engram-secret-scan-*")
	if err != nil {
		return nil, fmt.Errorf("secret scanner temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	inputPath := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(inputPath, []byte(text), 0o600); err != nil {
		return nil, fmt.Errorf("secret scanner stage input: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if s.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}

	switch s.Kind {
	case "trufflehog":
		return s.runTrufflehog(runCtx, dir, text)
	case "gitleaks":
		return s.runGitleaks(runCtx, dir, text)
	default:
		return nil, fmt.Errorf("unsupported secret scanner %q", s.Kind)
	}
}

func (s *ExternalScanner) runTrufflehog(ctx context.Context, dir, text string) ([]Finding, error) {
	cmd := exec.CommandContext(ctx, s.Binary,
		"filesystem", dir,
		"--json",
		"--no-verification",
		"--no-update",
		"--fail",
		"--fail-on-scan-errors",
		"--results=verified,unknown,unverified",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("trufflehog scan aborted: %w", ctx.Err())
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, fmt.Errorf("trufflehog scan failed to execute: %w", err)
		}
		exitCode = exitErr.ExitCode()
	}

	switch exitCode {
	case 0:
		return nil, nil
	case 183:
		return parseTrufflehogOutput(stdout.Bytes(), text)
	default:
		return nil, fmt.Errorf("trufflehog exited with unexpected code %d", exitCode)
	}
}

func parseTrufflehogOutput(data []byte, text string) ([]Finding, error) {
	type thRecord struct {
		DetectorName string `json:"DetectorName"`
		DecoderName  string `json:"DecoderName"`
		Raw          string `json:"Raw"`
	}
	var findings []Finding
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec thRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, errors.New("trufflehog emitted malformed JSON output")
		}
		if strings.TrimSpace(rec.DetectorName) == "" {
			return nil, errors.New("trufflehog emitted finding without DetectorName")
		}
		decoder := strings.ToUpper(strings.TrimSpace(rec.DecoderName))
		if decoder != "" && decoder != "PLAIN" {
			findings = append(findings, Finding{
				Detector: rec.DetectorName,
				Start:    -1,
				End:      -1,
				Encoding: EncodingEncoded,
				raw:      rec.Raw,
			})
			continue
		}
		findings = append(findings, locatePlainFinding(rec.DetectorName, rec.Raw, text))
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("trufflehog output exceeded scanner buffer")
	}
	if len(findings) == 0 {
		return nil, errors.New("trufflehog reported findings exit code with no parseable records")
	}
	sortFindings(findings)
	return findings, nil
}

func (s *ExternalScanner) runGitleaks(ctx context.Context, dir, text string) ([]Finding, error) {
	reportPath := filepath.Join(dir, "report.json")
	cmd := exec.CommandContext(ctx, s.Binary,
		"detect",
		"--no-git",
		"--source", dir,
		"--report-format", "json",
		"--report-path", reportPath,
		"--exit-code", "2",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("gitleaks scan aborted: %w", ctx.Err())
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, fmt.Errorf("gitleaks scan failed to execute: %w", err)
		}
		exitCode = exitErr.ExitCode()
	}

	switch exitCode {
	case 0:
		return nil, nil
	case 2:
		report, rerr := os.ReadFile(reportPath)
		if rerr != nil {
			return nil, fmt.Errorf("gitleaks report missing: %w", rerr)
		}
		return parseGitleaksReport(report, text)
	default:
		return nil, fmt.Errorf("gitleaks exited with unexpected code %d", exitCode)
	}
}

func parseGitleaksReport(data []byte, text string) ([]Finding, error) {
	type glRecord struct {
		RuleID string `json:"RuleID"`
		Secret string `json:"Secret"`
	}
	var records []glRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, errors.New("gitleaks emitted malformed JSON report")
	}
	if len(records) == 0 {
		return nil, errors.New("gitleaks reported findings exit code with empty report")
	}
	findings := make([]Finding, 0, len(records))
	for _, rec := range records {
		if strings.TrimSpace(rec.RuleID) == "" {
			return nil, errors.New("gitleaks emitted finding without RuleID")
		}
		findings = append(findings, locatePlainFinding(rec.RuleID, rec.Secret, text))
	}
	sortFindings(findings)
	return findings, nil
}

func locatePlainFinding(detector, raw, text string) Finding {
	if raw == "" {
		return Finding{Detector: detector, Start: -1, End: -1, Encoding: EncodingEncoded}
	}
	idx := strings.Index(text, raw)
	if idx < 0 {
		return Finding{Detector: detector, Start: -1, End: -1, Encoding: EncodingEncoded, raw: raw}
	}
	// If the raw secret occurs more than once, locate only the first exact span here;
	// Redact's mandatory second pass catches remaining occurrences and marks unredactable if needed.
	return Finding{
		Detector: detector,
		Start:    idx,
		End:      idx + len(raw),
		Encoding: EncodingPlain,
		raw:      raw,
	}
}
