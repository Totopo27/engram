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

func writeSyntheticChunk(t *testing.T, dir, chunkID string, obs []map[string]any) {
	t.Helper()
	chunksDir := filepath.Join(dir, "chunks")
	if err := os.MkdirAll(chunksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"sessions": []map[string]any{
			{"id": "p3-sync-sess", "project": "engram", "directory": "/tmp", "started_at": "2026-01-01 00:00:00"},
		},
		"observations": obs,
	}
	raw, err := json.Marshal(payload)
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
	if err := os.WriteFile(filepath.Join(chunksDir, chunkID+".jsonl.gz"), gzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		Version: 1,
		Chunks: []ChunkEntry{
			{ID: chunkID, CreatedBy: "test", CreatedAt: "2026-01-01T00:00:00Z", Sessions: 1, Memories: len(obs)},
		},
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestRaw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestP3_SyncProvenance_AllFiveValuesCorruptAndPreservation(t *testing.T) {
	src, err := store.New(store.FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	if err := src.CreateSession("p3-sync-all", "engram", "/tmp/engram"); err != nil {
		t.Fatal(err)
	}
	if err := src.EnrollProject("engram"); err != nil {
		t.Fatal(err)
	}

	syncIDs := map[string]string{}
	for _, prov := range store.ValidProvenances {
		id, err := src.AddObservation(store.AddObservationParams{
			SessionID:  "p3-sync-all",
			Type:       "decision",
			Title:      "Sync all " + prov,
			Content:    "Payload for " + prov,
			Project:    "engram",
			Provenance: prov,
		})
		if err != nil {
			t.Fatal(err)
		}
		obs, err := src.GetObservation(id)
		if err != nil {
			t.Fatal(err)
		}
		syncIDs[prov] = obs.SyncID
	}

	syncDir := filepath.Join(t.TempDir(), ".engram")
	if _, err := New(src, syncDir).Export("agent", "engram"); err != nil {
		t.Fatalf("Export: %v", err)
	}

	dst, err := store.New(store.FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dst.Close() })
	if _, err := New(dst, syncDir).Import(); err != nil {
		t.Fatalf("Import: %v", err)
	}
	for wantProv, sid := range syncIDs {
		got, err := dst.GetObservationBySyncID(sid)
		if err != nil || got.Provenance != wantProv {
			t.Errorf("roundtrip %s got %+v err=%v, want %q", sid, got, err, wantProv)
		}
	}

	// Corrupt provenance string in incoming chunk must normalize cleanly to "unknown".
	corruptDir := filepath.Join(t.TempDir(), ".engram-corrupt")
	writeSyntheticChunk(t, corruptDir, "corrupt01", []map[string]any{
		{
			"sync_id":         "obs-p3-forged",
			"session_id":      "p3-sync-sess",
			"type":            "decision",
			"title":           "Forged provenance chunk",
			"content":         "Incoming forged provenance.",
			"project":         "engram",
			"scope":           "project",
			"revision_count":  1,
			"duplicate_count": 1,
			"provenance":      "forged_level",
			"created_at":      "2026-01-01 00:00:00",
			"updated_at":      "2026-01-01 00:00:00",
		},
	})
	corruptDst, err := store.New(store.FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = corruptDst.Close() })
	if _, err := New(corruptDst, corruptDir).Import(); err != nil {
		t.Fatalf("corrupt Import: %v", err)
	}
	gotForged, err := corruptDst.GetObservationBySyncID("obs-p3-forged")
	if err != nil || gotForged.Provenance != store.ProvenanceUnknown {
		t.Fatalf("forged provenance = %+v err=%v, want unknown", gotForged, err)
	}

	// Legacy chunk omitting provenance for an existing tool_verified row must preserve tool_verified.
	verifiedSID := syncIDs[store.ProvenanceToolVerified]
	preserveDir := filepath.Join(t.TempDir(), ".engram-preserve")
	writeSyntheticChunk(t, preserveDir, "preserve01", []map[string]any{
		{
			"sync_id":         verifiedSID,
			"session_id":      "p3-sync-sess",
			"type":            "decision",
			"title":           "Sync all tool_verified updated",
			"content":         "Updated by legacy peer without provenance field.",
			"project":         "engram",
			"scope":           "project",
			"revision_count":  2,
			"duplicate_count": 1,
			"created_at":      "2026-01-01 00:00:00",
			"updated_at":      "2026-01-02 00:00:00",
		},
	})
	if _, err := New(dst, preserveDir).Import(); err != nil {
		t.Fatalf("preserve Import: %v", err)
	}
	preserved, err := dst.GetObservationBySyncID(verifiedSID)
	if err != nil || preserved.Provenance != store.ProvenanceToolVerified {
		t.Fatalf("legacy chunk without provenance clobbered tool_verified: got %+v err=%v", preserved, err)
	}
}
