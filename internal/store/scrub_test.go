package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/secrets"
)

type scrubFailingScanner struct {
	failAfter int
	calls     int
	inner     secrets.Scanner
	err       error
}

func (f *scrubFailingScanner) Scan(ctx context.Context, text string) ([]secrets.Finding, error) {
	f.calls++
	if f.calls > f.failAfter {
		return nil, f.err
	}
	return f.inner.Scan(ctx, text)
}

func scrubSyntheticAWS() string { return "AKIA" + "9X8Y7Z6W5V4U3T2S" }
func scrubSyntheticGH() string  { return "ghp_" + "aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5" }

func TestScrubSecrets_DryRunAndApplyAcrossTables(t *testing.T) {
	secret := scrubSyntheticAWS()
	s := newTestStore(t)

	if err := s.CreateSession("s-scrub", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession("s-scrub", "Session summary leaked "+secret); err != nil {
		t.Fatal(err)
	}

	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-scrub",
		Type:      "config",
		Title:     "Config " + secret,
		Content:   "AWS_ACCESS_KEY_ID=" + secret,
		Project:   "proj-a",
		Scope:     "project",
		TopicKey:  "aws/config",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed reserved embedding metadata and pinned flag to confirm scrub clears embeddings while preserving lifecycle metadata.
	if _, err := s.db.Exec(
		`UPDATE observations SET embedding = X'01020304', embedding_model = 'bge-small', embedding_created_at = '2026-01-01T00:00:00Z', pinned = 1 WHERE id = ?`,
		obsID,
	); err != nil {
		t.Fatal(err)
	}

	// Capture an observation_versions row containing the secret via direct update.
	if _, err := s.db.Exec(
		`INSERT INTO observation_versions (observation_id, title, content, version) VALUES (?, ?, ?, 1)`,
		obsID, "Old title "+secret, "Old content "+secret,
	); err != nil {
		t.Fatal(err)
	}

	// Soft-deleted observation must still be scrubbed.
	deletedObsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-scrub",
		Type:      "note",
		Title:     "Deleted secret note",
		Content:   "Deleted body " + secret,
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE id = ?`, deletedObsID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "s-scrub",
		Content:   "Use token " + secret,
		Project:   "proj-a",
	}); err != nil {
		t.Fatal(err)
	}

	// Relation row with secret in reason and evidence.
	var syncID string
	if err := s.db.QueryRow(`SELECT sync_id FROM observations WHERE id = ?`, obsID).Scan(&syncID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO memory_relations (sync_id, source_id, target_id, relation, reason, evidence, judgment_status)
		 VALUES ('rel-scrub-1', ?, ?, 'supersedes', ?, ?, 'confirmed')`,
		syncID, syncID, "reason "+secret, "evidence "+secret,
	); err != nil {
		t.Fatal(err)
	}

	// Both pending and acked sync_mutations rows must be scrubbed.
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle, reason_code, reason_message) VALUES ('cloud:proj-a', 'blocked', 'secret_egress_blocked', 'held 1 record')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project, acked_at)
		 VALUES ('cloud:proj-a', 'observation', 'obs-pending', 'upsert', ?, 'proj-a', NULL)`,
		`{"content":"pending ` + secret + `"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project, acked_at)
		 VALUES ('cloud:proj-a', 'observation', 'obs-acked', 'upsert', ?, 'proj-a', datetime('now'))`,
		`{"content":"acked ` + secret + `"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_apply_deferred (sync_id, entity, payload, project, apply_status)
		 VALUES ('def-scrub-1', 'observation', ?, 'proj-a', 'deferred')`,
		`{"content":"deferred ` + secret + `"}`,
	); err != nil {
		t.Fatal(err)
	}

	// Other project must remain untouched when filtering by proj-a.
	if err := s.CreateSession("s-other", "proj-b", "/tmp/proj-b"); err != nil {
		t.Fatal(err)
	}
	otherObsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-other",
		Type:      "config",
		Title:     "Other project secret",
		Content:   "KEY=" + secret,
		Project:   "proj-b",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}

	scanner := secrets.NewBuiltinScanner()

	// 1. Dry-run finds everything in proj-a without mutating DB or vacuuming.
	dry, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: false})
	if err != nil {
		t.Fatalf("dry-run ScrubSecrets: %v", err)
	}
	if dry.Applied || dry.Vacuumed {
		t.Fatalf("dry-run mutated flags: %+v", dry)
	}
	if dry.RedactedObservations != 2 || dry.RedactedVersions != 1 || dry.RedactedSessions != 1 ||
		dry.RedactedPrompts != 1 || dry.RedactedRelations != 1 || dry.RedactedMutations != 2 || dry.RedactedDeferred != 1 {
		t.Fatalf("unexpected dry-run counts: %+v", dry)
	}
	var stillDirty string
	if err := s.db.QueryRow(`SELECT content FROM observations WHERE id = ?`, obsID).Scan(&stillDirty); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stillDirty, secret) {
		t.Fatalf("dry-run mutated observation content: %q", stillDirty)
	}

	// 2. Apply mode scrubs all proj-a rows, clears embeddings, rebuilds FTS5, clears sync_state, leaves proj-b intact.
	applied, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: true})
	if err != nil {
		t.Fatalf("apply ScrubSecrets: %v", err)
	}
	if !applied.Applied || !applied.Vacuumed {
		t.Fatalf("expected Applied=true Vacuumed=true, got %+v", applied)
	}
	reportJSON, err := json.Marshal(applied)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reportJSON), secret) {
		t.Fatalf("ScrubReport leaked raw secret: %s", reportJSON)
	}

	var (
		gotTitle, gotContent, gotHash string
		gotEmb                        []byte
		gotEmbModel, gotEmbCreated    *string
		gotTopicKey, gotScope         string
		gotPinned                     bool
	)
	if err := s.db.QueryRow(
		`SELECT title, content, normalized_hash, embedding, embedding_model, embedding_created_at, topic_key, scope, pinned
		 FROM observations WHERE id = ?`, obsID,
	).Scan(&gotTitle, &gotContent, &gotHash, &gotEmb, &gotEmbModel, &gotEmbCreated, &gotTopicKey, &gotScope, &gotPinned); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotTitle, secret) || strings.Contains(gotContent, secret) {
		t.Fatalf("observation still contains secret: title=%q content=%q", gotTitle, gotContent)
	}
	if gotHash != hashNormalized(gotContent) {
		t.Fatalf("normalized_hash not recomputed: got=%q want=%q", gotHash, hashNormalized(gotContent))
	}
	if gotEmb != nil || gotEmbModel != nil || gotEmbCreated != nil {
		t.Fatalf("expected embedding columns cleared, got len=%d model=%v created=%v", len(gotEmb), gotEmbModel, gotEmbCreated)
	}
	if gotTopicKey != "aws/config" || gotScope != "project" || !gotPinned {
		t.Fatalf("metadata lost: topic=%q scope=%q pinned=%t", gotTopicKey, gotScope, gotPinned)
	}

	// Verify FTS5 no longer finds the secret in proj-a.
	hits, err := s.Search(secret, SearchOptions{Project: "proj-a", Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 FTS observation hits for scrubbed secret, got %d", len(hits))
	}
	promptHits, err := s.SearchPrompts(secret, "proj-a", 10)
	if err != nil {
		t.Fatalf("SearchPrompts: %v", err)
	}
	if len(promptHits) != 0 {
		t.Fatalf("expected 0 FTS prompt hits for scrubbed secret, got %d", len(promptHits))
	}

	// Verify soft-deleted observation was also scrubbed.
	var delContent string
	if err := s.db.QueryRow(`SELECT content FROM observations WHERE id = ?`, deletedObsID).Scan(&delContent); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(delContent, secret) {
		t.Fatalf("soft-deleted observation still contains secret: %q", delContent)
	}

	// Verify sync_state secret_egress_blocked cleared.
	var reasonCode *string
	if err := s.db.QueryRow(`SELECT reason_code FROM sync_state WHERE target_key = 'cloud:proj-a'`).Scan(&reasonCode); err != nil {
		t.Fatal(err)
	}
	if reasonCode != nil {
		t.Fatalf("expected sync_state reason_code cleared, got %q", *reasonCode)
	}

	// Verify proj-b was untouched.
	var otherContent string
	if err := s.db.QueryRow(`SELECT content FROM observations WHERE id = ?`, otherObsID).Scan(&otherContent); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(otherContent, secret) {
		t.Fatalf("expected proj-b observation untouched, got %q", otherContent)
	}
}

func TestScrubSecrets_UnredactableAndDrop(t *testing.T) {
	rawSecret := scrubSyntheticGH()
	encoded := base64.StdEncoding.EncodeToString([]byte(rawSecret))
	s := newTestStore(t)

	if err := s.CreateSession("s-enc", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession("s-enc", "enc="+encoded); err != nil {
		t.Fatal(err)
	}
	cleanObsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-enc",
		Type:      "decision",
		Title:     "Clean child obs",
		Content:   "Safe decision text.",
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	dirtyObsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-enc",
		Type:      "config",
		Title:     "Encoded secret",
		Content:   "payload=" + encoded,
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	dirtyPromptID, err := s.AddPrompt(AddPromptParams{
		SessionID: "s-enc",
		Content:   "payload=" + encoded,
		Project:   "proj-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle) VALUES ('cloud:proj-a', 'idle')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
		 VALUES ('cloud:proj-a', 'observation', 'obs-enc', 'upsert', ?, 'proj-a')`,
		`{"content":"payload=` + encoded + `"}`,
	); err != nil {
		t.Fatal(err)
	}

	scanner := secrets.NewBuiltinScanner()

	// Without DropUnredactable, records stay untouched and are reported without raw secrets.
	rep, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Apply: true, DropUnredactable: false})
	if err != nil {
		t.Fatalf("ScrubSecrets apply without drop: %v", err)
	}
	if len(rep.Unredactable) < 4 {
		t.Fatalf("expected unredactable items for session, obs, prompt, mutation; got %+v", rep.Unredactable)
	}
	repJSON, _ := json.Marshal(rep)
	if strings.Contains(string(repJSON), rawSecret) || strings.Contains(string(repJSON), encoded) {
		t.Fatalf("report leaked secret or encoded secret: %s", repJSON)
	}

	// With DropUnredactable, obs/prompt are deleted, session only nulls summary (keeping clean child obs FK intact), mutation is superseded.
	dropped, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Apply: true, DropUnredactable: true})
	if err != nil {
		t.Fatalf("ScrubSecrets apply with drop: %v", err)
	}
	if dropped.DroppedUnredactable < 4 {
		t.Fatalf("expected >=4 dropped unredactable items, got %+v", dropped)
	}
	if len(dropped.Unredactable) != 0 {
		t.Fatalf("expected no remaining unredactable items, got %+v", dropped.Unredactable)
	}

	var cnt int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ?`, dirtyObsID).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("expected dirty observation deleted, count=%d", cnt)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ?`, cleanObsID).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("expected clean child observation preserved, count=%d", cnt)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE id = ?`, dirtyPromptID).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("expected dirty prompt deleted, count=%d", cnt)
	}
	var sessSummary *string
	if err := s.db.QueryRow(`SELECT summary FROM sessions WHERE id = 's-enc'`).Scan(&sessSummary); err != nil {
		t.Fatal(err)
	}
	if sessSummary != nil {
		t.Fatalf("expected session summary cleared to NULL, got %q", *sessSummary)
	}
	var disp, payload string
	if err := s.db.QueryRow(`SELECT disposition, payload FROM sync_mutations WHERE entity_key = 'obs-enc'`).Scan(&disp, &payload); err != nil {
		t.Fatal(err)
	}
	if disp != "superseded" || payload != "{}" {
		t.Fatalf("expected mutation superseded with empty payload, got disposition=%q payload=%q", disp, payload)
	}
}

func TestScrubSecrets_ScannerErrorRollsBackTransaction(t *testing.T) {
	secret := scrubSyntheticAWS()
	s := newTestStore(t)

	if err := s.CreateSession("s-err", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	obs1, err := s.AddObservation(AddObservationParams{
		SessionID: "s-err",
		Type:      "config",
		Title:     "First",
		Content:   "first=" + secret,
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	obs2, err := s.AddObservation(AddObservationParams{
		SessionID: "s-err",
		Type:      "config",
		Title:     "Second",
		Content:   "second=" + secret,
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Allow first observation's title+content (2 scans) and fail on second observation.
	failing := &scrubFailingScanner{
		failAfter: 2,
		inner:     secrets.NewBuiltinScanner(),
		err:       errors.New("scanner boom"),
	}
	if _, err := s.ScrubSecrets(context.Background(), failing, ScrubOptions{Apply: true}); err == nil {
		t.Fatal("expected error from failing scanner")
	}

	var c1, c2 string
	if err := s.db.QueryRow(`SELECT content FROM observations WHERE id = ?`, obs1).Scan(&c1); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT content FROM observations WHERE id = ?`, obs2).Scan(&c2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c1, secret) || !strings.Contains(c2, secret) {
		t.Fatalf("expected full rollback on scanner error, got c1=%q c2=%q", c1, c2)
	}
}

func TestScrubSecrets_ForensicDiskPurge(t *testing.T) {
	secret := scrubSyntheticAWS()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "engram.db")

	s, err := New(FallbackConfig(dir))
	if err != nil {
		t.Fatalf("New store: %v", err)
	}
	if err := s.CreateSession("s-forensic", "proj-a", "/tmp/proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession("s-forensic", "summary "+secret); err != nil {
		t.Fatal(err)
	}
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-forensic",
		Type:      "config",
		Title:     "Forensic",
		Content:   "secret=" + secret,
		Project:   "proj-a",
		Scope:     "project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO observation_versions (observation_id, title, content, version) VALUES (?, 'ver', ?, 1)`,
		obsID, "old="+secret,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPrompt(AddPromptParams{
		SessionID: "s-forensic",
		Content:   "prompt=" + secret,
		Project:   "proj-a",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
		 VALUES ('cloud', 'observation', 'obs-f', 'upsert', ?, 'proj-a')`,
		`{"content":"mut=` + secret + `"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}

	preBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(preBytes, []byte(secret)) {
		t.Fatal("precondition failed: expected raw secret bytes in engram.db before scrub")
	}

	report, err := s.ScrubSecrets(context.Background(), secrets.NewBuiltinScanner(), ScrubOptions{Apply: true})
	if err != nil {
		t.Fatalf("ScrubSecrets: %v", err)
	}
	if !report.Vacuumed {
		t.Fatalf("expected Vacuumed=true, got %+v", report)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"engram.db", "engram.db-wal", "engram.db-shm"} {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("raw secret bytes survived on disk in %s after scrub + VACUUM", name)
		}
	}
}

func TestScrubSecrets_HardeningRegressions(t *testing.T) {
	secret := scrubSyntheticAWS()
	scanner := secrets.NewBuiltinScanner()

	t.Run("secret_egress_blocked_survives_ack_sync_mutation_seqs", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.EnrollProject("proj-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO sync_state (target_key, lifecycle) VALUES ('cloud:proj-a', 'idle')`); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkSyncBlocked("cloud:proj-a", secretEgressBlockedReason, "held 1 dirty mutation"); err != nil {
			t.Fatal(err)
		}
		res, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
			 VALUES ('cloud:proj-a', 'observation', 'obs-clean', 'upsert', '{"sync_id":"obs-clean","content":"ok"}', 'proj-a')`,
		)
		if err != nil {
			t.Fatal(err)
		}
		seq, _ := res.LastInsertId()
		if err := s.AckSyncMutationSeqs("cloud:proj-a", []int64{seq}); err != nil {
			t.Fatal(err)
		}
		var lifecycle string
		var reasonCode *string
		if err := s.db.QueryRow(`SELECT lifecycle, reason_code FROM sync_state WHERE target_key = 'cloud:proj-a'`).Scan(&lifecycle, &reasonCode); err != nil {
			t.Fatal(err)
		}
		if lifecycle != SyncLifecycleDegraded || reasonCode == nil || *reasonCode != secretEgressBlockedReason {
			t.Fatalf("secret_egress_blocked wiped by AckSyncMutationSeqs: lifecycle=%q reason_code=%v", lifecycle, reasonCode)
		}
	})

	t.Run("tool_name_topic_key_soft_deleted_fts_blank_project_and_delete_op", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-h", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		obsID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-h",
			Type:      "config",
			Title:     "Clean title",
			Content:   "Clean body",
			ToolName:  "tool-" + secret,
			TopicKey:  "topic-" + secret,
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		softDelID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-h",
			Type:      "note",
			Title:     "GhostlyDeletedToken",
			Content:   "Should stay out of FTS after scrub " + secret,
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET deleted_at = datetime('now') WHERE id = ?`, softDelID); err != nil {
			t.Fatal(err)
		}
		// Legacy blank-project row belonging to proj-a via payload $.project.
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
			 VALUES ('cloud', 'observation', 'obs-legacy', 'upsert', ?, '')`,
			`{"sync_id":"obs-legacy","project":"proj-a","content":"legacy ` + secret + `"}`,
		); err != nil {
			t.Fatal(err)
		}
		// op=delete mutation carrying a secret payload.
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
			 VALUES ('cloud', 'observation', 'obs-del', 'delete', ?, 'proj-a')`,
			`{"sync_id":"obs-del","content":"del ` + secret + `"}`,
		); err != nil {
			t.Fatal(err)
		}

		rep, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: true})
		if err != nil {
			t.Fatalf("ScrubSecrets: %v", err)
		}
		if rep.RedactedObservations != 2 || rep.RedactedMutations != 2 {
			t.Fatalf("unexpected counts: %+v", rep)
		}
		var gotTool, gotTopic string
		if err := s.db.QueryRow(`SELECT tool_name, topic_key FROM observations WHERE id = ?`, obsID).Scan(&gotTool, &gotTopic); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(gotTool, secret) || strings.Contains(gotTopic, secret) {
			t.Fatalf("tool_name/topic_key still contained secret: tool=%q topic=%q", gotTool, gotTopic)
		}
		// Soft-deleted observation must not be indexed in observations_fts.
		var ftsCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations_fts WHERE observations_fts MATCH '"GhostlyDeletedToken"'`).Scan(&ftsCount); err != nil {
			t.Fatal(err)
		}
		if ftsCount != 0 {
			t.Fatalf("soft-deleted observation was re-indexed into observations_fts (count=%d)", ftsCount)
		}
		var legacyPayload, delPayload string
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity_key = 'obs-legacy'`).Scan(&legacyPayload); err != nil {
			t.Fatal(err)
		}
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity_key = 'obs-del'`).Scan(&delPayload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(legacyPayload, secret) || strings.Contains(delPayload, secret) {
			t.Fatalf("legacy/delete mutation still contained secret: legacy=%q del=%q", legacyPayload, delPayload)
		}
	})

	t.Run("scoped_zero_change_scrub_clears_only_project_state_and_last_error", func(t *testing.T) {
		s := newTestStore(t)
		for _, target := range []string{"cloud", "cloud:proj-a", "cloud:proj-b"} {
			if _, err := s.db.Exec(
				`INSERT OR REPLACE INTO sync_state (target_key, lifecycle, reason_code, reason_message, last_error)
				 VALUES (?, 'degraded', 'secret_egress_blocked', 'blocked msg', 'stale last error')`,
				target,
			); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: true}); err != nil {
			t.Fatalf("ScrubSecrets: %v", err)
		}
		for _, tc := range []struct {
			target  string
			cleared bool
		}{
			{"cloud:proj-a", true},
			{"cloud", false},
			{"cloud:proj-b", false},
		} {
			var rc, le *string
			if err := s.db.QueryRow(`SELECT reason_code, last_error FROM sync_state WHERE target_key = ?`, tc.target).Scan(&rc, &le); err != nil {
				t.Fatal(err)
			}
			if tc.cleared && (rc != nil || le != nil) {
				t.Fatalf("expected %s cleared, got reason_code=%v last_error=%v", tc.target, rc, le)
			}
			if !tc.cleared && (rc == nil || *rc != secretEgressBlockedReason || le == nil) {
				t.Fatalf("expected %s untouched, got reason_code=%v last_error=%v", tc.target, rc, le)
			}
		}
	})

	t.Run("busy_wal_checkpoint_returns_error_and_vacuumed_false", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "engram.db")
		s, err := New(FallbackConfig(dir))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if err := s.CreateSession("s-wal", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "s-wal",
			Type:      "config",
			Title:     "WAL busy",
			Content:   "secret=" + secret,
			Project:   "proj-a",
			Scope:     "project",
		}); err != nil {
			t.Fatal(err)
		}

		// Hold an open read transaction on a second connection to force wal_checkpoint(TRUNCATE) busy=1.
		reader, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		tx, err := reader.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		var cnt int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}

		rep, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Apply: true})
		if err == nil {
			t.Fatalf("expected error when WAL checkpoint is busy, got report=%+v", rep)
		}
		if rep.Vacuumed {
			t.Fatalf("Vacuumed must be false when WAL checkpoint is busy, got %+v", rep)
		}
	})

	t.Run("json_escaped_text_column_and_legacy_blank_project_session_fallback", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("s-leg", "proj-a", "/tmp/proj-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO sync_state (target_key, lifecycle, reason_code) VALUES ('cloud:proj-a', 'degraded', 'secret_egress_blocked')`); err != nil {
			t.Fatal(err)
		}
		// JSON-escaped secret stored directly in an observation content column.
		escapedObsID, err := s.AddObservation(AddObservationParams{
			SessionID: "s-leg",
			Type:      "config",
			Title:     "JSON escaped",
			Content:   `{"k":"\u0041KIA9X8Y7Z6W5V4U3T2S"}`,
			Project:   "proj-a",
			Scope:     "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Legacy blank-project observation, version, prompt, and relation owned by session s-leg (proj-a).
		res, err := s.db.Exec(
			`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope)
			 VALUES ('obs-blank', 's-leg', 'config', 'Blank', ?, '', 'project')`,
			"key="+secret,
		)
		if err != nil {
			t.Fatal(err)
		}
		blankObsID, _ := res.LastInsertId()
		if _, err := s.db.Exec(
			`INSERT INTO observation_versions (observation_id, title, content, version) VALUES (?, 'v', ?, 1)`,
			blankObsID, "ver="+secret,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(
			`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES ('p-blank', 's-leg', ?, '')`,
			"prompt="+secret,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(
			`INSERT INTO memory_relations (sync_id, source_id, target_id, relation, reason, judgment_status)
			 VALUES ('rel-blank', 'obs-blank', 'obs-blank', 'supersedes', ?, 'confirmed')`,
			"reason="+secret,
		); err != nil {
			t.Fatal(err)
		}
		// Legacy blank-project session mutation carrying only JSON "id" (no "project").
		if _, err := s.db.Exec(
			`INSERT INTO sync_mutations (target_key, entity, entity_key, op, payload, project)
			 VALUES ('cloud', 'session', 's-leg', 'upsert', ?, '')`,
			`{"id":"s-leg","summary":"sum=` + secret + `"}`,
		); err != nil {
			t.Fatal(err)
		}

		// Without DropUnredactable: JSON-escaped obs stays Unredactable so sync_state stays blocked, while blank-project rows are redacted.
		rep, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: true})
		if err != nil {
			t.Fatalf("ScrubSecrets: %v", err)
		}
		if rep.RedactedObservations != 1 || rep.RedactedVersions != 1 || rep.RedactedPrompts != 1 || rep.RedactedRelations != 1 || rep.RedactedMutations != 1 {
			t.Fatalf("expected legacy blank-project rows redacted, got %+v", rep)
		}
		if len(rep.Unredactable) != 1 || rep.Unredactable[0].Entity != "observation" {
			t.Fatalf("expected JSON-escaped observation flagged unredactable, got %+v", rep.Unredactable)
		}
		var rc *string
		if err := s.db.QueryRow(`SELECT reason_code FROM sync_state WHERE target_key = 'cloud:proj-a'`).Scan(&rc); err != nil {
			t.Fatal(err)
		}
		if rc == nil || *rc != secretEgressBlockedReason {
			t.Fatalf("expected sync_state to remain blocked while unredactable exists, got %v", rc)
		}

		// With DropUnredactable: JSON-escaped obs is removed and sync_state clears.
		rep2, err := s.ScrubSecrets(context.Background(), scanner, ScrubOptions{Project: "proj-a", Apply: true, DropUnredactable: true})
		if err != nil {
			t.Fatalf("ScrubSecrets drop: %v", err)
		}
		if rep2.DroppedUnredactable != 1 || len(rep2.Unredactable) != 0 {
			t.Fatalf("expected JSON-escaped obs dropped, got %+v", rep2)
		}
		var cnt int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE id = ?`, escapedObsID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected JSON-escaped observation deleted, count=%d", cnt)
		}
		if err := s.db.QueryRow(`SELECT reason_code FROM sync_state WHERE target_key = 'cloud:proj-a'`).Scan(&rc); err != nil {
			t.Fatal(err)
		}
		if rc != nil {
			t.Fatalf("expected sync_state cleared after dropping unredactable, got %q", *rc)
		}
	})
}
