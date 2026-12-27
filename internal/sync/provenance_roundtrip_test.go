package sync

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestProvenanceGitSyncRoundTripAndLegacyFallback(t *testing.T) {
	srcDir := t.TempDir()
	srcCfg := store.FallbackConfig(srcDir)
	src, err := store.New(srcCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })

	if err := src.CreateSession("s-prov-sync", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	if err := src.EnrollProject("engram"); err != nil {
		t.Fatal(err)
	}
	idVerified, err := src.AddObservation(store.AddObservationParams{
		SessionID:  "s-prov-sync",
		Type:       "decision",
		Title:      "Verified sync choice",
		Content:    "Backed by test suite output.",
		Project:    "engram",
		Provenance: store.ProvenanceToolVerified,
	})
	if err != nil {
		t.Fatal(err)
	}
	idPassive, err := src.AddObservation(store.AddObservationParams{
		SessionID:  "s-prov-sync",
		Type:       "passive",
		Title:      "Passive sync note",
		Content:    "Extracted from transcript.",
		Project:    "engram",
		Provenance: store.ProvenancePassiveCapture,
	})
	if err != nil {
		t.Fatal(err)
	}
	obsVerified, err := src.GetObservation(idVerified)
	if err != nil {
		t.Fatal(err)
	}
	obsPassive, err := src.GetObservation(idPassive)
	if err != nil {
		t.Fatal(err)
	}

	syncDir := filepath.Join(t.TempDir(), ".engram")
	srcSync := New(src, syncDir)
	if _, err := srcSync.Export("agent", "engram"); err != nil {
		t.Fatalf("Export: %v", err)
	}

	// Import into an empty store and confirm provenance survives verbatim.
	dstCfg := store.FallbackConfig(t.TempDir())
	dst, err := store.New(dstCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	dstSync := New(dst, syncDir)
	if _, err := dstSync.Import(); err != nil {
		t.Fatalf("Import: %v", err)
	}

	gotVerified, err := dst.GetObservationBySyncID(obsVerified.SyncID)
	if err != nil || gotVerified.Provenance != store.ProvenanceToolVerified {
		t.Fatalf("imported verified provenance = %+v, err=%v", gotVerified, err)
	}
	gotPassive, err := dst.GetObservationBySyncID(obsPassive.SyncID)
	if err != nil || gotPassive.Provenance != store.ProvenancePassiveCapture {
		t.Fatalf("imported passive provenance = %+v, err=%v", gotPassive, err)
	}

	// Legacy chunk omitting provenance must import cleanly as "unknown".
	legacySyncDir := filepath.Join(t.TempDir(), ".engram-legacy")
	chunksDir := filepath.Join(legacySyncDir, "chunks")
	if err := os.MkdirAll(chunksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chunkPayload := map[string]any{
		"sessions": []map[string]any{
			{"id": "legacy-sess", "project": "engram", "directory": "/legacy", "started_at": "2026-01-01 00:00:00"},
		},
		"observations": []map[string]any{
			{
				"sync_id":         "obs-legacy-no-prov",
				"session_id":      "legacy-sess",
				"type":            "decision",
				"title":           "Legacy observation",
				"content":         "Pre-provenance chunk record.",
				"project":         "engram",
				"scope":           "project",
				"revision_count":  1,
				"duplicate_count": 1,
				"created_at":      "2026-01-01 00:00:00",
				"updated_at":      "2026-01-01 00:00:00",
			},
		},
	}
	raw, err := json.Marshal(chunkPayload)
	if err != nil {
		t.Fatal(err)
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chunksDir, "legacy01.jsonl.gz"), gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		Version: 1,
		Chunks: []ChunkEntry{
			{ID: "legacy01", CreatedBy: "legacy", CreatedAt: "2026-01-01T00:00:00Z", Sessions: 1, Memories: 1},
		},
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySyncDir, "manifest.json"), manifestRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	legacyDst, err := store.New(store.FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacyDst.Close() })
	if _, err := New(legacyDst, legacySyncDir).Import(); err != nil {
		t.Fatalf("legacy Import: %v", err)
	}
	gotLegacy, err := legacyDst.GetObservationBySyncID("obs-legacy-no-prov")
	if err != nil || gotLegacy.Provenance != store.ProvenanceUnknown {
		t.Fatalf("legacy observation provenance = %+v, err=%v", gotLegacy, err)
	}
}
