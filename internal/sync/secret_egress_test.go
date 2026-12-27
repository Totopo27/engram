package sync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

type failingSecretScanner struct{ err error }

func (f failingSecretScanner) Scan(context.Context, string) ([]secrets.Finding, error) {
	return nil, f.err
}

func syntheticAWSSecret() string { return "AKIA" + "9X8Y7Z6W5V4U3T2S" }
func syntheticGHSecret() string  { return "ghp_" + "aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5" }

func TestGitExport_SecretGate(t *testing.T) {
	secret := syntheticAWSSecret()

	t.Run("mixed_batch_exports_clean_and_holds_dirty", func(t *testing.T) {
		s := newTestStore(t)
		syncDir := t.TempDir()
		if err := s.CreateSession("s-clean", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s-clean", Type: "decision", Title: "Clean obs 1", Content: "Use WAL mode.", Project: "proj-a", Scope: "project",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s-clean", Type: "config", Title: "Dirty obs", Content: "AWS_KEY=" + secret, Project: "proj-a", Scope: "project",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddPrompt(store.AddPromptParams{SessionID: "s-clean", Content: "clean prompt", Project: "proj-a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddPrompt(store.AddPromptParams{SessionID: "s-clean", Content: "dirty prompt " + secret, Project: "proj-a"}); err != nil {
			t.Fatal(err)
		}

		sy := New(s, syncDir)
		res, err := sy.ExportWithOptions("tester", "proj-a", GitExportOptions{IncludePrompts: true})
		if err != nil {
			t.Fatalf("ExportWithOptions error: %v", err)
		}
		if res.ObservationsExported != 1 || res.HeldObservations != 1 {
			t.Fatalf("observations exported=%d held=%d, want 1/1", res.ObservationsExported, res.HeldObservations)
		}
		if res.PromptsExported != 1 || res.HeldPrompts != 1 {
			t.Fatalf("prompts exported=%d held=%d, want 1/1", res.PromptsExported, res.HeldPrompts)
		}
		if strings.Join(res.HeldDetectors, ",") != "aws_access_key" {
			t.Fatalf("held detectors = %v, want [aws_access_key]", res.HeldDetectors)
		}
		resJSON, _ := json.Marshal(res)
		if strings.Contains(string(resJSON), secret) {
			t.Fatalf("SyncResult leaked raw secret: %s", resJSON)
		}
		rawChunk, err := sy.transport.ReadChunk(res.ChunkID)
		if err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
		if strings.Contains(string(rawChunk), secret) {
			t.Fatalf("exported chunk leaked raw secret: %s", rawChunk)
		}
	})

	t.Run("all_dirty_returns_blocked_error_without_writing_manifest_or_chunk", func(t *testing.T) {
		s := newTestStore(t)
		syncDir := t.TempDir()
		if err := s.CreateSession("s-dirty", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		if err := s.EndSession("s-dirty", "summary with "+secret); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s-dirty", Type: "decision", Title: "Dependent obs", Content: "Otherwise clean body.", Project: "proj-a", Scope: "project",
		}); err != nil {
			t.Fatal(err)
		}

		sy := New(s, syncDir)
		_, err := sy.Export("tester", "proj-a")
		var blocked *SecretEgressBlockedError
		if !errors.As(err, &blocked) {
			t.Fatalf("expected *SecretEgressBlockedError, got %T: %v", err, err)
		}
		if blocked.HeldSessions != 1 || blocked.HeldObservations != 1 {
			t.Fatalf("expected dirty session to also hold dependent obs, got %+v", blocked)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked raw secret: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(syncDir, "manifest.json")); !os.IsNotExist(statErr) {
			t.Fatalf("manifest.json should not be created when blocked, statErr=%v", statErr)
		}
		synced, err := s.GetSyncedChunksForTarget(store.LocalChunkTargetKey)
		if err != nil || len(synced) != 0 {
			t.Fatalf("expected 0 synced chunks, got %v err=%v", synced, err)
		}
	})

	t.Run("scanner_error_and_nil_scanner_fail_closed", func(t *testing.T) {
		s := newTestStore(t)
		syncDir := t.TempDir()
		if err := s.CreateSession("s-clean", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(store.AddObservationParams{
			SessionID: "s-clean", Type: "decision", Title: "Clean", Content: "Safe body.", Project: "proj-a", Scope: "project",
		}); err != nil {
			t.Fatal(err)
		}

		boom := errors.New("scanner crashed")
		if _, err := New(s, syncDir).WithSecretScanner(failingSecretScanner{err: boom}).Export("tester", "proj-a"); !errors.Is(err, boom) {
			t.Fatalf("expected scanner error, got %v", err)
		}
		if _, err := New(s, syncDir).WithSecretScanner(nil).Export("tester", "proj-a"); err == nil {
			t.Fatal("expected error for nil scanner")
		}
		if _, statErr := os.Stat(filepath.Join(syncDir, "manifest.json")); !os.IsNotExist(statErr) {
			t.Fatalf("manifest.json should not exist after scanner failure, statErr=%v", statErr)
		}
	})
}

func TestCloudMutationChunks_SecretGateDoesNotAckHeldSeqs(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnrollProject("proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("s-cloud", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	dirtySecret := syntheticGHSecret()
	chunk := &ChunkData{
		Mutations: []store.SyncMutation{
			{Seq: 101, Project: "proj-a", Entity: store.SyncEntityObservation, EntityKey: "o-dirty", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-dirty","project":"proj-a","content":"tok=` + dirtySecret + `"}`},
		},
	}

	var acked []int64
	oldAck := storeAckMutationSeq
	storeAckMutationSeq = func(_ *store.Store, _ string, seqs []int64) error {
		acked = append(acked, seqs...)
		return nil
	}
	t.Cleanup(func() { storeAckMutationSeq = oldAck })

	sy := NewCloudWithTransport(s, NewFileTransport(t.TempDir()), "proj-a")
	_, err := sy.exportCloudMutationChunks(&Manifest{Version: 2}, map[string]bool{}, map[string]bool{}, "cloud:proj-a", "tester", "proj-a", chunk, []int64{101})
	var blocked *SecretEgressBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("expected *SecretEgressBlockedError, got %T: %v", err, err)
	}
	if len(acked) != 0 {
		t.Fatalf("held mutation seqs must never be acked, got %v", acked)
	}
	if strings.Contains(err.Error(), dirtySecret) {
		t.Fatalf("cloud block error leaked raw secret: %v", err)
	}
}

func TestFilterChunkForSecrets_AllFieldsRetroactiveAndCascades(t *testing.T) {
	ctx := context.Background()
	aws := syntheticAWSSecret()
	gh := syntheticGHSecret()
	scanner := secrets.NewBuiltinScanner()

	t.Run("obs_tool_name_and_topic_key_held_from_both_structs_and_mutations", func(t *testing.T) {
		tool := "aws-" + aws
		topic := "topic-" + gh
		chunk := &ChunkData{
			Sessions: []store.Session{{ID: "s-1", Project: "proj-a", Directory: "/tmp"}},
			Observations: []store.Observation{
				{SyncID: "o-tool", SessionID: "s-1", Type: "config", Title: "clean", Content: "clean", ToolName: &tool},
				{SyncID: "o-topic", SessionID: "s-1", Type: "config", Title: "clean", Content: "clean", TopicKey: &topic},
				{SyncID: "o-clean", SessionID: "s-1", Type: "decision", Title: "clean", Content: "clean"},
			},
			Mutations: []store.SyncMutation{
				{Seq: 1, Entity: store.SyncEntityObservation, EntityKey: " o-tool ", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-tool","session_id":"s-1","content":"clean"}`},
				{Seq: 2, Entity: store.SyncEntityObservation, EntityKey: "o-topic", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-topic","session_id":"s-1","content":"clean"}`},
				{Seq: 3, Entity: store.SyncEntityObservation, EntityKey: "o-clean", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-clean","session_id":"s-1","content":"clean"}`},
			},
		}
		held, keptSeqs, err := filterChunkForSecrets(ctx, scanner, chunk, []int64{1, 2, 3})
		if err != nil {
			t.Fatalf("filterChunkForSecrets: %v", err)
		}
		if len(chunk.Observations) != 1 || chunk.Observations[0].SyncID != "o-clean" {
			t.Fatalf("unexpected kept observations: %+v", chunk.Observations)
		}
		if len(chunk.Mutations) != 1 || chunk.Mutations[0].EntityKey != "o-clean" || len(keptSeqs) != 1 || keptSeqs[0] != 3 {
			t.Fatalf("unexpected kept mutations/seqs: muts=%+v seqs=%v", chunk.Mutations, keptSeqs)
		}
		if held.observations != 2 || held.mutations != 2 {
			t.Fatalf("unexpected held counts: %+v", held)
		}
	})

	t.Run("double_encoded_and_padded_keys_cascade_and_mutation_sweeps_typed_struct", func(t *testing.T) {
		chunk := &ChunkData{
			Sessions: []store.Session{{ID: "s-mut-dirty", Project: "proj-a", Directory: "/tmp"}},
			Observations: []store.Observation{
				{SyncID: "o-child", SessionID: "s-mut-dirty", Type: "decision", Title: "clean", Content: "clean"},
				{SyncID: "o-clean", SessionID: "s-clean", Type: "decision", Title: "clean", Content: "clean"},
			},
			Mutations: []store.SyncMutation{
				{Seq: 1, Entity: store.SyncEntitySession, EntityKey: "s-mut-dirty", Op: store.SyncOpUpsert, Payload: `{"id":"s-mut-dirty","summary":"` + aws + `"}`},
				// Double-encoded payload referencing held session s-mut-dirty.
				{Seq: 2, Entity: store.SyncEntityObservation, EntityKey: "o-child", Op: store.SyncOpUpsert, Payload: `"{\"sync_id\":\"o-child\",\"session_id\":\"s-mut-dirty\",\"content\":\"clean\"}"`},
				// Relation with padded whitespace around source_id referencing o-child.
				{Seq: 3, Entity: store.SyncEntityRelation, EntityKey: "r-1", Op: store.SyncOpUpsert, Payload: `{"sync_id":"r-1","source_id":" o-child ","target_id":"o-clean"}`},
				// Delete op carrying a raw secret must still be held back.
				{Seq: 4, Entity: store.SyncEntityObservation, EntityKey: "o-del", Op: store.SyncOpDelete, Payload: `{"sync_id":"o-del","content":"` + gh + `"}`},
				{Seq: 5, Entity: store.SyncEntityObservation, EntityKey: "o-clean", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-clean","session_id":"s-clean","content":"safe"}`},
			},
		}
		_, keptSeqs, err := filterChunkForSecrets(ctx, scanner, chunk, []int64{1, 2, 3, 4, 5})
		if err != nil {
			t.Fatalf("filterChunkForSecrets: %v", err)
		}
		if len(chunk.Sessions) != 0 {
			t.Fatalf("expected s-mut-dirty retroactively dropped, got %+v", chunk.Sessions)
		}
		if len(chunk.Observations) != 1 || chunk.Observations[0].SyncID != "o-clean" {
			t.Fatalf("expected only o-clean observation kept, got %+v", chunk.Observations)
		}
		if len(chunk.Mutations) != 1 || chunk.Mutations[0].Seq != 5 || len(keptSeqs) != 1 || keptSeqs[0] != 5 {
			t.Fatalf("expected only seq 5 kept, muts=%+v seqs=%v", chunk.Mutations, keptSeqs)
		}
	})

	t.Run("blank_entity_key_extracts_id_from_payload_and_cascades", func(t *testing.T) {
		chunk := &ChunkData{
			Sessions: []store.Session{{ID: "s-blank-key", Project: "proj-a", Directory: "/tmp"}},
			Observations: []store.Observation{
				{SyncID: "o-dep", SessionID: "s-blank-key", Type: "decision", Title: "clean", Content: "clean"},
				{SyncID: "o-ok", SessionID: "s-other", Type: "decision", Title: "clean", Content: "clean"},
			},
			Mutations: []store.SyncMutation{
				{Seq: 1, Entity: store.SyncEntitySession, EntityKey: "", Op: store.SyncOpUpsert, Payload: `{"id":"s-blank-key","summary":"` + aws + `"}`},
				{Seq: 2, Entity: store.SyncEntityObservation, EntityKey: "o-dep", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-dep","session_id":"s-blank-key","content":"clean"}`},
				{Seq: 3, Entity: store.SyncEntityObservation, EntityKey: "o-ok", Op: store.SyncOpUpsert, Payload: `{"sync_id":"o-ok","session_id":"s-other","content":"clean"}`},
			},
		}
		_, keptSeqs, err := filterChunkForSecrets(ctx, scanner, chunk, []int64{1, 2, 3})
		if err != nil {
			t.Fatalf("filterChunkForSecrets: %v", err)
		}
		if len(chunk.Sessions) != 0 {
			t.Fatalf("expected s-blank-key retroactively dropped, got %+v", chunk.Sessions)
		}
		if len(chunk.Observations) != 1 || chunk.Observations[0].SyncID != "o-ok" {
			t.Fatalf("expected only o-ok kept, got %+v", chunk.Observations)
		}
		if len(chunk.Mutations) != 1 || chunk.Mutations[0].Seq != 3 || len(keptSeqs) != 1 || keptSeqs[0] != 3 {
			t.Fatalf("expected only seq 3 kept, muts=%+v seqs=%v", chunk.Mutations, keptSeqs)
		}
	})
}
