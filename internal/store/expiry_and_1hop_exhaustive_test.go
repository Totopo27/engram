package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestP4_ExpiryParsingAndResolution_AdversarialMatrix(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("ParseTTLDuration valid and invalid", func(t *testing.T) {
		valid := map[string]time.Duration{
			"1s":      time.Second,
			"24h":     24 * time.Hour,
			"1h30m":   90 * time.Minute,
			"1d":      24 * time.Hour,
			"7D":      7 * 24 * time.Hour,
			"30d":     30 * 24 * time.Hour,
			"  48h  ": 48 * time.Hour,
		}
		for in, want := range valid {
			got, err := ParseTTLDuration(in)
			if err != nil || got != want {
				t.Errorf("ParseTTLDuration(%q) = (%v, %v), want (%v, nil)", in, got, err, want)
			}
		}
		invalid := []string{"", "   ", "0s", "0d", "-1s", "-7d", "7.5d", "99999999999999d", "abc", "24h; DROP TABLE"}
		for _, in := range invalid {
			if _, err := ParseTTLDuration(in); !errors.Is(err, ErrInvalidTTL) {
				t.Errorf("ParseTTLDuration(%q) err = %v, want ErrInvalidTTL", in, err)
			}
		}
	})

	t.Run("sub-second TTL must not expire immediately at t0", func(t *testing.T) {
		exp, err := ResolveExpiresAt("500ms", "", t0)
		if err != nil {
			// Rejecting sub-second TTLs is also safe if documented/enforced.
			if !errors.Is(err, ErrInvalidTTL) {
				t.Fatalf("unexpected err for 500ms TTL: %v", err)
			}
			return
		}
		if exp == nil || *exp <= t0.Format(time.RFC3339) {
			t.Errorf("ResolveExpiresAt(500ms, t0=%s) = %v, which is already expired at t0", t0.Format(time.RFC3339), exp)
		}
	})

	t.Run("ResolveExpiresAt offsets nano malformed conflict empty", func(t *testing.T) {
		if exp, err := ResolveExpiresAt("", "", t0); err != nil || exp != nil {
			t.Errorf("empty inputs = (%v, %v), want (nil, nil)", exp, err)
		}
		if _, err := ResolveExpiresAt("24h", "2026-06-02T12:00:00Z", t0); !errors.Is(err, ErrTTLExpiresAtConflict) {
			t.Errorf("conflict err = %v, want ErrTTLExpiresAtConflict", err)
		}
		for _, in := range []string{"2026-06-01T14:00:00+02:00", "2026-06-01T07:00:00-05:00", "2026-06-01T12:00:00.999999999Z"} {
			got, err := ResolveExpiresAt("", in, t0)
			if err != nil || got == nil || *got != "2026-06-01T12:00:00Z" {
				t.Errorf("ResolveExpiresAt(%q) = (%v, %v), want 2026-06-01T12:00:00Z", in, got, err)
			}
		}
		for _, bad := range []string{"2026-06-01", "2026-06-01 12:00:00", "not-a-date", "2026-13-45T99:00:00Z"} {
			if _, err := ResolveExpiresAt("", bad, t0); !errors.Is(err, ErrInvalidExpiresAt) {
				t.Errorf("ResolveExpiresAt(%q) err = %v, want ErrInvalidExpiresAt", bad, err)
			}
		}
	})

	t.Run("ResolveUpdateExpiresAt full matrix", func(t *testing.T) {
		strPtr := func(s string) *string { return &s }
		if set, val, err := ResolveUpdateExpiresAt(nil, nil, t0); set || val != nil || err != nil {
			t.Errorf("both nil = (%v, %v, %v), want (false, nil, nil)", set, val, err)
		}
		if _, _, err := ResolveUpdateExpiresAt(strPtr(""), nil, t0); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("ttl=\"\" alone err = %v, want ErrInvalidTTL", err)
		}
		if set, val, err := ResolveUpdateExpiresAt(nil, strPtr(""), t0); !set || val != nil || err != nil {
			t.Errorf("expires_at=\"\" alone = (%v, %v, %v), want (true, nil, nil)", set, val, err)
		}
		if _, _, err := ResolveUpdateExpiresAt(strPtr("1h"), strPtr("2026-06-02T12:00:00Z"), t0); !errors.Is(err, ErrTTLExpiresAtConflict) {
			t.Errorf("both non-empty err = %v, want ErrTTLExpiresAtConflict", err)
		}
		if set, val, err := ResolveUpdateExpiresAt(strPtr("1d"), strPtr(""), t0); !set || err != nil || val == nil || *val != "2026-06-02T12:00:00Z" {
			t.Errorf("ttl=1d, expires_at=\"\" = (%v, %v, %v), want 2026-06-02T12:00:00Z", set, val, err)
		}
		if _, _, err := ResolveUpdateExpiresAt(strPtr("-1h"), nil, t0); !errors.Is(err, ErrInvalidTTL) {
			t.Errorf("negative ttl err = %v, want ErrInvalidTTL", err)
		}
		if _, _, err := ResolveUpdateExpiresAt(nil, strPtr("bad"), t0); !errors.Is(err, ErrInvalidExpiresAt) {
			t.Errorf("bad expires_at err = %v, want ErrInvalidExpiresAt", err)
		}
		if set, val, err := ResolveUpdateExpiresAt(nil, strPtr("2026-06-02T14:00:00+02:00"), t0); !set || err != nil || val == nil || *val != "2026-06-02T12:00:00Z" {
			t.Errorf("offset expires_at = (%v, %v, %v), want 2026-06-02T12:00:00Z", set, val, err)
		}
	})
}

func TestP4_ExpiryFilteringBoundaries_ExactClockPathsSyncAndPersistence(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()

	t.Run("exact boundary and timezone offset across all search paths", func(t *testing.T) {
		s := newTestStore(t)
		now := t0
		s.SetNowFunc(func() time.Time { return now })
		if err := s.CreateSession("p4-bound", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-bound",
			Type:      "config",
			Title:     "Go tzbound99 note",
			Content:   "Short go tzbound99 body.",
			Project:   "engram",
			Scope:     "project",
			TopicKey:  "ephem/direct",
			ExpiresAt: "2026-06-01T15:00:00+02:00", // 13:00:00Z
		})
		if err != nil {
			t.Fatal(err)
		}

		checkAll := func(label string, includeExpired bool, wantFound bool) {
			t.Helper()
			for _, tc := range []struct {
				q, mode string
			}{
				{"tzbound99", ""},
				{"tzbound99", "all"},
				{"tzbound99", "any"},
				{"go", "all"},
				{"ephem/direct", "all"},
			} {
				opts := SearchOptions{Project: "engram", Scope: "project", Limit: 5, MatchMode: tc.mode, IncludeExpired: includeExpired}
				full, err := s.SearchContext(ctx, tc.q, opts)
				if err != nil {
					t.Fatalf("%s SearchContext(%q,%q): %v", label, tc.q, tc.mode, err)
				}
				prev, err := s.SearchPreviewsContext(ctx, tc.q, opts)
				if err != nil {
					t.Fatalf("%s SearchPreviewsContext(%q,%q): %v", label, tc.q, tc.mode, err)
				}
				foundFull := false
				for _, r := range full {
					if r.ID == id {
						foundFull = true
					}
				}
				foundPrev := false
				for _, r := range prev {
					if r.ID == id {
						foundPrev = true
					}
				}
				if foundFull != wantFound || foundPrev != wantFound {
					t.Errorf("%s q=%q mode=%q includeExpired=%v: foundFull=%v foundPrev=%v, want %v",
						label, tc.q, tc.mode, includeExpired, foundFull, foundPrev, wantFound)
				}
			}
		}

		now = time.Date(2026, 6, 1, 12, 59, 59, 0, time.UTC)
		checkAll("12:59:59Z", false, true)

		now = time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
		checkAll("exact 13:00:00Z default", false, false)
		checkAll("exact 13:00:00Z include_expired", true, true)

		obs, err := s.GetObservation(id)
		if err != nil || obs.DeletedAt != nil || obs.ExpiresAt == nil || *obs.ExpiresAt != "2026-06-01T13:00:00Z" {
			t.Fatalf("expired observation must remain intact: obs=%+v err=%v", obs, err)
		}
	})

	t.Run("pinned and older_history context expiry", func(t *testing.T) {
		s := newTestStore(t)
		now := t0
		s.SetNowFunc(func() time.Time { return now })
		if err := s.CreateSession("p4-ctx", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		pinID, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-ctx", Type: "decision", Title: "Pinned ephemeral token",
			Content: "Pinned ephemeral body.", Project: "engram", Scope: "project", TTL: "1h",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PinObservation(pinID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-ctx", Type: "discovery", Title: "Unpinned ephemeral token",
			Content: "Unpinned ephemeral body.", Project: "engram", Scope: "project", TTL: "1h",
		}); err != nil {
			t.Fatal(err)
		}

		now = t0.Add(2 * time.Hour)
		for _, tc := range []struct {
			name string
			opts ContextOptions
		}{
			{"normal", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 16384}},
			{"compact", ContextOptions{Sessions: -1, Prompts: -1, Compact: true, MaxBytes: 16384}},
			{"older_history", ContextOptions{Sessions: -1, Prompts: -1, OlderHistory: true, MaxBytes: 16384}},
		} {
			hidden, err := s.FormatContextWithOptions("engram", "project", tc.opts)
			if err != nil {
				t.Fatalf("%s default: %v", tc.name, err)
			}
			if strings.Contains(hidden, "Pinned ephemeral token") || strings.Contains(hidden, "Unpinned ephemeral token") {
				t.Errorf("%s leaked expired note:\n%s", tc.name, hidden)
			}
			tc.opts.IncludeExpired = true
			shown, err := s.FormatContextWithOptions("engram", "project", tc.opts)
			if err != nil {
				t.Fatalf("%s include_expired: %v", tc.name, err)
			}
			if !strings.Contains(shown, "Pinned ephemeral token") || !strings.Contains(shown, "Unpinned ephemeral token") {
				t.Errorf("%s include_expired missing note:\n%s", tc.name, shown)
			}
		}
	})

	t.Run("sync_mutations exclude expires_at", func(t *testing.T) {
		s := newTestStore(t)
		s.SetNowFunc(func() time.Time { return t0 })
		if err := s.CreateSession("p4-sync", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if err := s.EnrollProject("engram"); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-sync", Type: "config", Title: "Local ephemeral sync check",
			Content: "expires_at must remain local.", Project: "engram", Scope: "project", TTL: "24h",
		})
		if err != nil {
			t.Fatal(err)
		}
		obs, err := s.GetObservation(id)
		if err != nil {
			t.Fatal(err)
		}
		var payload string
		if err := s.db.QueryRow(`SELECT payload FROM sync_mutations WHERE entity = 'observation' AND entity_key = ? ORDER BY seq DESC LIMIT 1`, obs.SyncID).Scan(&payload); err != nil {
			t.Fatalf("read sync_mutations for %s: %v", obs.SyncID, err)
		}
		if strings.Contains(payload, `"expires_at"`) {
			t.Errorf("sync_mutations payload leaked expires_at: %s", payload)
		}
	})

	t.Run("topic_key upsert dedupe and operation_id replay", func(t *testing.T) {
		s := newTestStore(t)
		s.SetNowFunc(func() time.Time { return t0 })
		if err := s.CreateSession("p4-write", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}

		// topic_key upsert preserves when omitted, extends when supplied.
		idTopic, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-write", Type: "config", Title: "Topic expiry v1",
			Content: "Initial TTL 24h.", Project: "engram", Scope: "project", TopicKey: "exp/topic", TTL: "24h",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-write", Type: "config", Title: "Topic expiry v2",
			Content: "Omitted TTL preserves.", Project: "engram", Scope: "project", TopicKey: "exp/topic",
		}); err != nil {
			t.Fatal(err)
		}
		o1, err := s.GetObservation(idTopic)
		if err != nil || o1.ExpiresAt == nil || *o1.ExpiresAt != "2026-06-02T12:00:00Z" {
			t.Fatalf("upsert omitted TTL failed to preserve: obs=%+v err=%v", o1, err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-write", Type: "config", Title: "Topic expiry v3",
			Content: "Extended TTL 48h.", Project: "engram", Scope: "project", TopicKey: "exp/topic", TTL: "48h",
		}); err != nil {
			t.Fatal(err)
		}
		o2, err := s.GetObservation(idTopic)
		if err != nil || o2.ExpiresAt == nil || *o2.ExpiresAt != "2026-06-03T12:00:00Z" {
			t.Fatalf("upsert explicit TTL failed to extend: obs=%+v err=%v", o2, err)
		}

		// Dedupe window with explicit TTL should apply expiry instead of silently dropping it.
		idDed, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-write", Type: "decision", Title: "Dedupe expiry title",
			Content: "Identical dedupe expiry body.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-write", Type: "decision", Title: "Dedupe expiry title",
			Content: "Identical dedupe expiry body.", Project: "engram", Scope: "project", TTL: "24h",
		}); err != nil {
			t.Fatal(err)
		}
		oDed, err := s.GetObservation(idDed)
		if err != nil {
			t.Fatal(err)
		}
		if oDed.DuplicateCount != 2 {
			t.Fatalf("expected DuplicateCount=2, got %d", oDed.DuplicateCount)
		}
		if oDed.ExpiresAt == nil {
			t.Errorf("dedupe with explicit TTL=24h silently dropped expires_at")
		}

		// OperationID replay with distinct expires_at must return ErrObservationOperationConflict.
		base := AddObservationParams{
			SessionID:   "p4-write",
			Type:        "config",
			Title:       "Op replay expiry",
			Content:     "Testing operation ID expiry conflict.",
			Project:     "engram",
			Scope:       "project",
			OperationID: "op-p4-1",
			ExpiresAt:   "2026-06-02T12:00:00Z",
		}
		r1, err := s.AddObservationWithResult(base)
		if err != nil || r1.Replayed {
			t.Fatalf("first op save = (%+v, %v)", r1, err)
		}
		r2, err := s.AddObservationWithResult(base)
		if err != nil || !r2.Replayed || r2.ID != r1.ID {
			t.Fatalf("identical op replay = (%+v, %v)", r2, err)
		}
		mutated := base
		mutated.ExpiresAt = "2026-06-09T12:00:00Z"
		if _, err := s.AddObservationWithResult(mutated); !errors.Is(err, ErrObservationOperationConflict) {
			t.Errorf("op replay with distinct expires_at err = %v, want ErrObservationOperationConflict", err)
		}
	})

	t.Run("legacy empty string expires_at treated as non-expiring", func(t *testing.T) {
		s := newTestStore(t)
		s.SetNowFunc(func() time.Time { return t0 })
		if err := s.CreateSession("p4-emptyexp", "engram", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-emptyexp", Type: "decision", Title: "Legacy emptyexp99 note",
			Content: "Legacy row emptyexp99 body.", Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET expires_at = '' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		full, err := s.SearchContext(ctx, "emptyexp99", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
		if err != nil || len(full) != 1 {
			t.Errorf("SearchContext hid empty-string expires_at row: len=%d err=%v", len(full), err)
		}
		prev, err := s.SearchPreviewsContext(ctx, "emptyexp99", SearchOptions{Project: "engram", Scope: "project", Limit: 5})
		if err != nil || len(prev) != 1 {
			t.Errorf("SearchPreviewsContext hid empty-string expires_at row: len=%d err=%v", len(prev), err)
		}
		rendered, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 16384})
		if err != nil || !strings.Contains(rendered, "Legacy emptyexp99 note") {
			t.Errorf("FormatContextWithOptions hid empty-string expires_at row: err=%v out=%q", err, rendered)
		}
	})
}

func TestP4_Relations1Hop_GraphTopologiesDeletedPriorityAndBoundaries(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("p4-rel", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(title string) *Observation {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "p4-rel", Type: "decision", Title: title,
			Content: "Body for " + title, Project: "engram", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		o, err := s.GetObservation(id)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	saveRel := func(relID, src, dst string) {
		t.Helper()
		if _, err := s.SaveRelation(SaveRelationParams{SyncID: relID, SourceID: src, TargetID: dst}); err != nil {
			t.Fatal(err)
		}
	}
	judgeRel := func(relID, src, dst, verb string) {
		t.Helper()
		saveRel(relID, src, dst)
		if _, err := s.JudgeRelation(JudgeRelationParams{JudgmentID: relID, Relation: verb}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("deleted pending and not_conflict excluded", func(t *testing.T) {
		obsA := add("Del target A")
		obsB := add("Del superseder B")
		judgeRel("rel-p4-del", obsB.SyncID, obsA.SyncID, RelationSupersedes)
		if err := s.DeleteObservation(obsB.ID, false); err != nil {
			t.Fatal(err)
		}
		obsP := add("Pending superseder P")
		saveRel("rel-p4-pend", obsP.SyncID, obsA.SyncID)
		obsNC := add("Not conflict N")
		judgeRel("rel-p4-nc", obsNC.SyncID, obsA.SyncID, RelationNotConflict)

		rm, err := s.GetRelationsForObservations([]string{obsA.SyncID})
		if err != nil {
			t.Fatal(err)
		}
		if got := ActiveSupersededByID(rm[obsA.SyncID]); got != 0 {
			t.Errorf("expected ActiveSupersededByID=0, got %d", got)
		}
		if sum := BuildRelationsSummary(rm[obsA.SyncID], MaxRelationsSummaryTotal); sum != nil {
			t.Errorf("expected nil summary, got %+v", sum)
		}
		proj := CompactSearchProjection([]SearchPreviewResult{{ID: obsA.ID, SyncID: obsA.SyncID, Title: obsA.Title, Type: obsA.Type, Scope: obsA.Scope}}, rm)
		if _, exists := proj[0]["superseded_by"]; exists {
			t.Errorf("expected superseded_by omitted, got %+v", proj[0])
		}
	})

	t.Run("multiple superseders picks highest ID and sorts ascending", func(t *testing.T) {
		target := add("Multi target")
		s1 := add("Multi sup 1")
		s2 := add("Multi sup 2")
		judgeRel("rel-p4-ms2", s2.SyncID, target.SyncID, RelationSupersedes)
		judgeRel("rel-p4-ms1", s1.SyncID, target.SyncID, RelationSupersedes)

		rm, err := s.GetRelationsForObservations([]string{target.SyncID})
		if err != nil {
			t.Fatal(err)
		}
		wantMax := max(s1.ID, s2.ID)
		if got := ActiveSupersededByID(rm[target.SyncID]); got != wantMax {
			t.Errorf("ActiveSupersededByID = %d, want %d", got, wantMax)
		}
		sum := BuildRelationsSummary(rm[target.SyncID], MaxRelationsSummaryTotal)
		if sum == nil || len(sum.SupersededBy) != 2 || sum.SupersededBy[0].ID >= sum.SupersededBy[1].ID {
			t.Errorf("expected 2 superseders sorted ascending, got %+v", sum)
		}
	})

	t.Run("strict 1-hop diamond bidirectional dedup and self-relation", func(t *testing.T) {
		obsA := add("Diamond A")
		obsB := add("Diamond B")
		obsC := add("Diamond C")
		obsD := add("Diamond D")
		judgeRel("rel-p4-ab", obsA.SyncID, obsB.SyncID, RelationRelated)
		judgeRel("rel-p4-ac", obsA.SyncID, obsC.SyncID, RelationRelated)
		judgeRel("rel-p4-bd", obsB.SyncID, obsD.SyncID, RelationRelated)
		judgeRel("rel-p4-cd", obsC.SyncID, obsD.SyncID, RelationRelated)
		judgeRel("rel-p4-conf1", obsA.SyncID, obsB.SyncID, RelationConflictsWith)
		judgeRel("rel-p4-conf2", obsB.SyncID, obsA.SyncID, RelationConflictsWith)
		judgeRel("rel-p4-self", obsA.SyncID, obsA.SyncID, RelationRelated)

		rm, err := s.GetRelationsForObservations([]string{obsA.SyncID})
		if err != nil {
			t.Fatal(err)
		}
		sum := BuildRelationsSummary(rm[obsA.SyncID], MaxRelationsSummaryTotal)
		if sum == nil {
			t.Fatal("expected non-nil summary")
		}
		for _, n := range sum.RelatedIDs {
			if n.ID == obsD.ID {
				t.Errorf("2-hop node D leaked into 1-hop summary: %+v", sum)
			}
		}
		if len(sum.ConflictsWith) != 1 || sum.ConflictsWith[0].ID != obsB.ID {
			t.Errorf("expected bidirectional conflicts_with deduplicated to [B], got %+v", sum.ConflictsWith)
		}
	})

	t.Run("priority order and cap truncation", func(t *testing.T) {
		mkIn := func(id int64, rel string) Relation {
			return Relation{JudgmentStatus: "judged", Relation: rel, SourceIntID: id, SourceTitle: fmt.Sprintf("S%d", id)}
		}
		mkOut := func(id int64, rel string) Relation {
			return Relation{JudgmentStatus: "judged", Relation: rel, TargetIntID: id, TargetTitle: fmt.Sprintf("T%d", id)}
		}
		rels := ObservationRelations{
			AsTarget: []Relation{
				mkIn(1, RelationSupersedes),
				mkIn(2, RelationSupersedes),
				mkIn(3, RelationConflictsWith),
				mkIn(4, RelationConflictsWith),
			},
			AsSource: []Relation{
				mkOut(5, RelationSupersedes),
				mkOut(6, RelationSupersedes),
				mkOut(7, RelationRelated),
				mkOut(8, RelationRelated),
				mkOut(9, RelationRelated),
				mkOut(10, RelationRelated),
				mkOut(11, RelationRelated),
			},
		}
		s5 := BuildRelationsSummary(rels, 5)
		if s5 == nil || !s5.Truncated || len(s5.SupersededBy) != 2 || len(s5.ConflictsWith) != 2 || len(s5.Supersedes) != 1 || len(s5.RelatedIDs) != 0 {
			t.Errorf("maxTotal=5 priority mismatch: %+v", s5)
		}
		for _, def := range []int{0, -1} {
			sd := BuildRelationsSummary(rels, def)
			if sd == nil || !sd.Truncated || len(sd.SupersededBy) != 2 || len(sd.ConflictsWith) != 2 || len(sd.Supersedes) != 2 || len(sd.RelatedIDs) != 4 {
				t.Errorf("maxTotal=%d default cap mismatch: %+v", def, sd)
			}
		}
	})
}

func TestP4_ConcurrentExpiryClockAnd1HopRace(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return base })
	if err := s.CreateSession("p4-race", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	seedID, err := s.AddObservation(AddObservationParams{
		SessionID: "p4-race", Type: "decision", Title: "Race p4 seed",
		Content: "Shared p4race token.", Project: "engram", Scope: "project", TTL: "1h",
	})
	if err != nil {
		t.Fatal(err)
	}
	seedObs, err := s.GetObservation(seedID)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 15 {
				switch (worker + i) % 7 {
				case 0:
					ttl := ""
					if i%2 == 0 {
						ttl = "2h"
					}
					_, _ = s.AddObservation(AddObservationParams{
						SessionID: "p4-race", Type: "config",
						Title:   fmt.Sprintf("Race obs %d-%d", worker, i),
						Content: "Concurrent p4race body.", Project: "engram", Scope: "project", TTL: ttl,
					})
				case 1:
					exp := ""
					if i%2 == 0 {
						exp = base.Add(time.Duration(i+1) * time.Hour).Format(time.RFC3339)
					}
					_, _ = s.UpdateObservation(seedID, UpdateObservationParams{ExpiresAt: &exp})
				case 2:
					_, _ = s.SearchContext(ctx, "p4race", SearchOptions{Project: "engram", Limit: 5})
				case 3:
					_, _ = s.SearchPreviewsContext(ctx, "p4race", SearchOptions{Project: "engram", Limit: 5})
				case 4:
					_, _ = s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, MaxBytes: 8192})
				case 5:
					if rm, err := s.GetRelationsForObservations([]string{seedObs.SyncID}); err == nil {
						_ = BuildRelationsSummary(rm[seedObs.SyncID], MaxRelationsSummaryTotal)
					}
				case 6:
					offset := time.Duration(worker+i) * time.Minute
					s.SetNowFunc(func() time.Time { return base.Add(offset) })
				}
			}
		}(g)
	}
	wg.Wait()
}
