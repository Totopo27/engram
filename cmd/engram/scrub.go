package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func cmdScrub(cfg store.Config) {
	var opts store.ScrubOptions
	asJSON := false

	for i := 2; i < len(os.Args); i++ {
		arg := os.Args[i]
		switch {
		case arg == "--help" || arg == "-h" || arg == "help":
			printScrubUsage()
			return
		case arg == "--apply":
			opts.Apply = true
		case arg == "--drop-unredactable":
			opts.DropUnredactable = true
		case arg == "--json":
			asJSON = true
		case arg == "--project":
			val, err := requiredProjectValue(os.Args, i)
			if err != nil {
				fatal(err)
				return
			}
			opts.Project = val
			i++
		case strings.HasPrefix(arg, "--project="):
			val := strings.TrimPrefix(arg, "--project=")
			if strings.TrimSpace(val) == "" {
				fatal(fmt.Errorf("--project requires a non-empty value"))
				return
			}
			opts.Project = val
		default:
			fatal(fmt.Errorf("unknown scrub flag %q (run 'engram scrub --help' for usage)", arg))
			return
		}
	}

	scanner, err := secrets.ScannerFromEnv()
	if err != nil {
		fatal(fmt.Errorf("scrub secret scanner: %w", err))
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer func() { _ = s.Close() }()

	report, err := s.ScrubSecrets(context.Background(), scanner, opts)
	if err != nil {
		fatal(err)
		return
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fatal(err)
		}
		return
	}

	mode := "Dry run (no changes written; pass --apply to redact)"
	if report.Applied {
		mode = "Applied"
	}
	fmt.Printf("Secret scrub: %s\n", mode)
	if report.Project != "" {
		fmt.Printf("  Project:              %s\n", report.Project)
	}
	fmt.Printf("  Observations:         %d scanned, %d matched\n", report.ScannedObservations, report.RedactedObservations)
	fmt.Printf("  Observation versions: %d scanned, %d matched\n", report.ScannedVersions, report.RedactedVersions)
	fmt.Printf("  Sessions (summary):   %d scanned, %d matched\n", report.ScannedSessions, report.RedactedSessions)
	fmt.Printf("  Prompts:              %d scanned, %d matched\n", report.ScannedPrompts, report.RedactedPrompts)
	fmt.Printf("  Relations:            %d scanned, %d matched\n", report.ScannedRelations, report.RedactedRelations)
	fmt.Printf("  Sync mutations:       %d scanned, %d matched\n", report.ScannedMutations, report.RedactedMutations)
	fmt.Printf("  Deferred applies:     %d scanned, %d matched\n", report.ScannedDeferred, report.RedactedDeferred)
	if report.DroppedUnredactable > 0 {
		fmt.Printf("  Dropped unredactable: %d\n", report.DroppedUnredactable)
	}
	if len(report.Detectors) > 0 {
		fmt.Printf("  Detectors:            %s\n", strings.Join(report.Detectors, ", "))
	}
	if len(report.Unredactable) > 0 {
		fmt.Printf("  Unredactable items (%d):\n", len(report.Unredactable))
		for _, item := range report.Unredactable {
			fmt.Printf("    - %s %s (detectors: %s)\n", item.Entity, item.ID, strings.Join(item.Detectors, ", "))
		}
		fmt.Println("  Re-run with --apply --drop-unredactable to remove or clear unredactable records.")
	}
	if report.Applied {
		fmt.Printf("  WAL checkpoint/VACUUM: %t\n", report.Vacuumed)
	}

	findingsTotal := report.RedactedObservations +
		report.RedactedVersions +
		report.RedactedSessions +
		report.RedactedPrompts +
		report.RedactedRelations +
		report.RedactedMutations +
		report.RedactedDeferred +
		report.DroppedUnredactable +
		len(report.Unredactable)
	if findingsTotal > 0 {
		fmt.Println()
		fmt.Println("Note: engram scrub only cleans local SQLite storage.")
		fmt.Println("It does NOT rewrite secrets already committed to Git history (.engram/) or pushed to Cloud.")
		fmt.Println("Rotate or revoke any credential that may have been exposed.")
	}
}

func printScrubUsage() {
	fmt.Println("usage: engram scrub [--project PROJECT] [--apply] [--drop-unredactable] [--json]")
	fmt.Println("Scans local SQLite tables (observations, versions, session summaries, prompts, relations, sync queues) for secrets.")
	fmt.Println("Runs as a dry run by default; pass --apply to redact plaintext findings, rebuild FTS5, and VACUUM.")
	fmt.Println("Pass --drop-unredactable with --apply to remove or clear encoded/unredactable records.")
	fmt.Println("Local scrub does not rewrite Git history or previously pushed Cloud data.")
}
