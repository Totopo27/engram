package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestEphemeralExpiryWithInjectableClock(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	s.SetNowFunc(func() time.Time { return now })

	if err := s.CreateSession("s-exp", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	ephemID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-exp",
		Type:      "decision",
		Title:     "Temp sprint flag expflag",
		Content:   "Temporary workaround expflag active for one day.",
		Project:   "engram",
		Scope:     "project",
		TTL:       "24h",
	})
	if err != nil {
		t.Fatalf("save ephemeral: %v", err)
	}
	permID, err := s.AddObservation(AddObservationParams{
		SessionID: "s-exp",
		Type:      "architecture",
		Title:     "Permanent note expflag",
		Content:   "Permanent design expflag never expires.",
		Project:   "engram",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("save permanent: %v", err)
	}

	ctx := context.Background()
	checkVisibility := func(label string, wantEphem bool, includeExpired bool) {
		t.Helper()
		full, err := s.SearchContext(ctx, "expflag", SearchOptions{Project: "engram", Scope: "project", Limit: 10, IncludeExpired: includeExpired})
		if err != nil {
			t.Fatalf("%s SearchContext: %v", label, err)
		}
		previews, err := s.SearchPreviewsContext(ctx, "expflag", SearchOptions{Project: "engram", Scope: "project", Limit: 10, IncludeExpired: includeExpired})
		if err != nil {
			t.Fatalf("%s SearchPreviewsContext: %v", label, err)
		}
		rendered, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1, IncludeExpired: includeExpired, MaxBytes: 16384})
		if err != nil {
			t.Fatalf("%s FormatContextWithOptions: %v", label, err)
		}

		hasID := func(ids []int64, target int64) bool {
			for _, id := range ids {
				if id == target {
					return true
				}
			}
			return false
		}
		var fullIDs, prevIDs []int64
		for _, r := range full {
			fullIDs = append(fullIDs, r.ID)
		}
		for _, r := range previews {
			prevIDs = append(prevIDs, r.ID)
		}
		if hasID(fullIDs, ephemID) != wantEphem || hasID(prevIDs, ephemID) != wantEphem || strings.Contains(rendered, "Temp sprint flag expflag") != wantEphem {
			t.Fatalf("%s: ephem visibility mismatch (want %v) full=%v prev=%v ctx=%q", label, wantEphem, fullIDs, prevIDs, rendered)
		}
		if !hasID(fullIDs, permID) || !hasID(prevIDs, permID) || !strings.Contains(rendered, "Permanent note expflag") {
			t.Fatalf("%s: permanent note missing", label)
		}
	}

	checkVisibility("t0", true, false)
	now = t0.Add(23*time.Hour + 59*time.Minute)
	checkVisibility("t0+23h59m", true, false)
	now = t0.Add(24*time.Hour + time.Minute)
	checkVisibility("t0+24h01m default", false, false)
	checkVisibility("t0+24h01m include_expired", true, true)
	// Row must never be physically deleted.
	obs, err := s.GetObservation(ephemID)
	if err != nil || obs.ExpiresAt == nil || obs.DeletedAt != nil {
		t.Fatalf("expired row must remain readable for audit: obs=%+v err=%v", obs, err)
	}
	now = t0.Add(10 * 365 * 24 * time.Hour)
	checkVisibility("t0+10y", false, false)
}

func TestExpiryValidationErrors(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetNowFunc(func() time.Time { return t0 })
	if err := s.CreateSession("s-exp-val", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		ttl       string
		expiresAt string
		wantErr   error
	}{
		{"negative ttl", "-1h", "", ErrInvalidTTL},
		{"zero ttl", "0s", "", ErrInvalidTTL},
		{"malformed ttl", "tomorrow", "", ErrInvalidTTL},
		{"negative days ttl", "-7d", "", ErrInvalidTTL},
		{"malformed expires_at", "", "not-a-timestamp", ErrInvalidExpiresAt},
		{"both ttl and expires_at", "24h", "2026-06-02T12:00:00Z", ErrTTLExpiresAtConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.AddObservation(AddObservationParams{
				SessionID: "s-exp-val",
				Type:      "decision",
				Title:     "Should fail",
				Content:   "Must not persist.",
				Project:   "engram",
				TTL:       tc.ttl,
				ExpiresAt: tc.expiresAt,
			}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
		})
	}
	if n, err := s.CountObservationsForProject("engram"); err != nil || n != 0 {
		t.Fatalf("expected 0 persisted rows after invalid saves, got %d err=%v", n, err)
	}

	// UpdateObservation supports day shorthand ("7d") and clearing via "".
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s-exp-val",
		Type:      "decision",
		Title:     "Update expiry",
		Content:   "Test update.",
		Project:   "engram",
	})
	if err != nil {
		t.Fatal(err)
	}
	sevenDays := "7d"
	updated, err := s.UpdateObservation(id, UpdateObservationParams{TTL: &sevenDays})
	if err != nil || updated.ExpiresAt == nil || *updated.ExpiresAt != "2026-06-08T12:00:00Z" {
		t.Fatalf("UpdateObservation(7d) = %+v err=%v", updated, err)
	}
	empty := ""
	cleared, err := s.UpdateObservation(id, UpdateObservationParams{ExpiresAt: &empty})
	if err != nil || cleared.ExpiresAt != nil {
		t.Fatalf("UpdateObservation(clear) = %+v err=%v", cleared, err)
	}
}

func TestRelations1HopSummaryAndAntiExplosion(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s-1hop", "engram", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(title string) *Observation {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "s-1hop",
			Type:      "decision",
			Title:     title,
			Content:   "Body for " + title,
			Project:   "engram",
			Scope:     "project",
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
	linkJudged := func(relID, srcSync, dstSync, verb string) {
		if _, err := s.SaveRelation(SaveRelationParams{SyncID: relID, SourceID: srcSync, TargetID: dstSync}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.JudgeRelation(JudgeRelationParams{JudgmentID: relID, Relation: verb}); err != nil {
			t.Fatal(err)
		}
	}

	// Chain: A <-supersedes- B <-supersedes- C.
	obsA := add("Decision A")
	obsB := add("Decision B")
	obsC := add("Decision C")
	obsIsolated := add("Isolated D")
	linkJudged("rel-b-sup-a", obsB.SyncID, obsA.SyncID, RelationSupersedes)
	linkJudged("rel-c-sup-b", obsC.SyncID, obsB.SyncID, RelationSupersedes)

	relMap, err := s.GetRelationsForObservations([]string{obsA.SyncID, obsC.SyncID, obsIsolated.SyncID})
	if err != nil {
		t.Fatal(err)
	}
	sumA := BuildRelationsSummary(relMap[obsA.SyncID], MaxRelationsSummaryTotal)
	if sumA == nil || len(sumA.SupersededBy) != 1 || sumA.SupersededBy[0].ID != obsB.ID || len(sumA.Supersedes) != 0 {
		t.Fatalf("expected strictly 1-hop superseded_by=[B] for A, got %+v", sumA)
	}
	if sumIso := BuildRelationsSummary(relMap[obsIsolated.SyncID], MaxRelationsSummaryTotal); sumIso != nil {
		t.Fatalf("expected nil summary for isolated node, got %+v", sumIso)
	}

	// CompactSearchProjection emits superseded_by on A and omits on C.
	projA := CompactSearchProjection([]SearchPreviewResult{{ID: obsA.ID, SyncID: obsA.SyncID, Title: obsA.Title, Type: obsA.Type, Scope: obsA.Scope}}, relMap)
	if projA[0]["superseded_by"] != obsB.ID {
		t.Fatalf("expected superseded_by=%d on A projection, got %+v", obsB.ID, projA[0])
	}
	projC := CompactSearchProjection([]SearchPreviewResult{{ID: obsC.ID, SyncID: obsC.SyncID, Title: obsC.Title, Type: obsC.Type, Scope: obsC.Scope}}, relMap)
	if _, exists := projC[0]["superseded_by"]; exists {
		t.Fatalf("unexpected superseded_by on C projection: %+v", projC[0])
	}

	// Anti-explosion: 50 related neighbors cap at 10 with truncated=true and no content.
	hub := add("Hub observation")
	for i := range 50 {
		n := add(fmt.Sprintf("Neighbor %02d", i))
		linkJudged(fmt.Sprintf("rel-hub-%02d", i), hub.SyncID, n.SyncID, RelationRelated)
	}
	hubMap, err := s.GetRelationsForObservations([]string{hub.SyncID})
	if err != nil {
		t.Fatal(err)
	}
	hubSum := BuildRelationsSummary(hubMap[hub.SyncID], MaxRelationsSummaryTotal)
	if hubSum == nil || !hubSum.Truncated || len(hubSum.RelatedIDs) != MaxRelationsSummaryTotal {
		t.Fatalf("expected capped truncated=true len=10 summary, got %+v", hubSum)
	}
	raw, err := json.Marshal(hubSum)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Body for") {
		t.Fatalf("relations_summary must not hydrate content: %s", raw)
	}
}
