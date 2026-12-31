package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestSearchTimeFilter_ParseBounds(t *testing.T) {
	t.Run("valid inputs", func(t *testing.T) {
		cases := []struct {
			name        string
			since       string
			until       string
			hasSince    bool
			wantSince   string
			hasUntil    bool
			wantUntil   string
			wantExcl    bool
		}{
			{"empty", "", "", false, "", false, "", false},
			{"whitespace", "  \t ", "  ", false, "", false, "", false},
			{"date-only since", "2026-08-12", "", true, "2026-08-12T00:00:00Z", false, "", false},
			{"date-only until inclusive day", "", "2026-08-12", false, "", true, "2026-08-13T00:00:00Z", true},
			{"same-day date-only window", "2026-08-12", "2026-08-12", true, "2026-08-12T00:00:00Z", true, "2026-08-13T00:00:00Z", true},
			{"rfc3339 utc", "2026-08-12T09:30:00Z", "2026-08-12T18:00:00Z", true, "2026-08-12T09:30:00Z", true, "2026-08-12T18:00:00Z", false},
			{"rfc3339 offsets normalized to utc", "2026-08-12T15:00:00+05:30", "2026-08-12T08:00:00-06:00", true, "2026-08-12T09:30:00Z", true, "2026-08-12T14:00:00Z", false},
			{"rfc3339nano", "2026-08-12T09:30:00.25Z", "2026-08-12T09:30:00.75Z", true, "2026-08-12T09:30:00.25Z", true, "2026-08-12T09:30:00.75Z", false},
			{"sqlite utc", "2026-08-12 09:30:00", "2026-08-12 18:00:00", true, "2026-08-12T09:30:00Z", true, "2026-08-12T18:00:00Z", false},
			{"timestamp since inside date-only until", "2026-08-12T23:59:59Z", "2026-08-12", true, "2026-08-12T23:59:59Z", true, "2026-08-13T00:00:00Z", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := parseSearchTimeBounds(tc.since, tc.until)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got.hasSince != tc.hasSince || got.hasUntil != tc.hasUntil || got.untilExclusive != tc.wantExcl {
					t.Fatalf("flags mismatch: got %+v, want hasSince=%v hasUntil=%v excl=%v", got, tc.hasSince, tc.hasUntil, tc.wantExcl)
				}
				if tc.hasSince {
					wantT, _ := time.Parse(time.RFC3339Nano, tc.wantSince)
					if !got.since.Equal(wantT) {
						t.Errorf("since = %v, want %v", got.since, wantT)
					}
				}
				if tc.hasUntil {
					wantT, _ := time.Parse(time.RFC3339Nano, tc.wantUntil)
					if !got.until.Equal(wantT) {
						t.Errorf("until = %v, want %v", got.until, wantT)
					}
				}
			})
		}
	})

	t.Run("invalid and inverted inputs", func(t *testing.T) {
		cases := []struct {
			name  string
			since string
			until string
		}{
			{"bad since", "not-a-date", ""},
			{"bad until", "", "2026/08/12"},
			{"sql injection since", "2026-01-01' OR 1=1--", ""},
			{"sql injection until", "", "2026-01-01'; DROP TABLE observations;--"},
			{"inverted date-only", "2026-08-13", "2026-08-12"},
			{"inverted timestamp", "2026-08-12T10:00:01Z", "2026-08-12T10:00:00Z"},
			{"since next day start vs date-only until", "2026-08-13T00:00:00Z", "2026-08-12"},
			{"inverted across timezone offsets", "2026-08-12T12:00:00-06:00", "2026-08-12T17:59:59Z"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := parseSearchTimeBounds(tc.since, tc.until)
				if !errors.Is(err, ErrInvalidTimeRange) {
					t.Fatalf("err = %v, want ErrInvalidTimeRange", err)
				}
			})
		}
	})
}

func seedObservationAt(t *testing.T, s *Store, title, content, topicKey, createdAt string) int64 {
	t.Helper()
	if err := s.CreateSession("sess-time", "engram", "/tmp/engram"); err != nil {
		// Session may already exist for subsequent inserts.
		_ = err
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-time",
		Type:      "decision",
		Title:     title,
		Content:   content,
		Project:   "engram",
	})
	if err != nil {
		t.Fatalf("AddObservation(%q): %v", title, err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET topic_key = ?, created_at = ?, updated_at = ? WHERE id = ?`, topicKey, createdAt, createdAt, id); err != nil {
		t.Fatalf("update observation metadata for %d: %v", id, err)
	}
	return id
}

func TestSearchTimeFilter_AllPathsAndFormats(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), MaxObservationLength: 50000, MaxContextResults: 20, MaxSearchResults: 20})
	if err != nil {
		t.Fatalf("New store: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Seed observations with mixed SQLite, RFC3339Z, offset, and sub-second created_at formats.
	idBefore := seedObservationAt(t, s, "Go auth baseline before", "chronowindow go baseline notes", "arch/auth-window", "2026-08-11 23:59:59")
	idStart := seedObservationAt(t, s, "Go auth window start", "chronowindow go exact start", "arch/auth-window", "2026-08-12 00:00:00")
	idMidSQL := seedObservationAt(t, s, "Go auth sqlite mid", "chronowindow go sqlite mid", "arch/auth-window", "2026-08-12 09:30:00")
	idMidOff := seedObservationAt(t, s, "Go auth offset mid", "chronowindow go offset mid", "arch/auth-window", "2026-08-12T11:30:00+02:00") // 09:30:00Z
	idMidSub := seedObservationAt(t, s, "Go auth subsecond mid", "chronowindow go subsecond mid", "arch/auth-window", "2026-08-12T09:30:00.500Z")
	idEndDay := seedObservationAt(t, s, "Go auth end of day", "chronowindow go end of day", "arch/auth-window", "2026-08-12T23:59:59Z")
	idAfter := seedObservationAt(t, s, "Go auth next day start", "chronowindow go next day start", "arch/auth-window", "2026-08-13T00:00:00Z")

	wantIDs := func(ids ...int64) []int64 {
		out := append([]int64(nil), ids...)
		slices.Sort(out)
		return out
	}

	cases := []struct {
		name      string
		query     string
		matchMode string
		since     string
		until     string
		want      []int64
	}{
		{"default same-day date-only inclusive", "chronowindow", "", "2026-08-12", "2026-08-12", wantIDs(idStart, idMidSQL, idMidOff, idMidSub, idEndDay)},
		{"all mode exact UTC window", "chronowindow", "all", "2026-08-12T09:30:00Z", "2026-08-12T09:30:00Z", wantIDs(idMidSQL, idMidOff)},
		{"any mode since lower bound", "chronowindow missingterm", "any", "2026-08-12T23:59:59Z", "", wantIDs(idEndDay, idAfter)},
		{"short-term LIKE path", "go", "all", "2026-08-12", "2026-08-12", wantIDs(idStart, idMidSQL, idMidOff, idMidSub, idEndDay)},
		{"direct topic_key path", "arch/auth-window", "all", "2026-08-12", "2026-08-12", wantIDs(idStart, idMidSQL, idMidOff, idMidSub, idEndDay)},
		{"until only excludes after", "chronowindow", "all", "", "2026-08-12T00:00:00Z", wantIDs(idBefore, idStart)},
		{"subsecond boundary after mid", "chronowindow", "all", "2026-08-12T09:30:00.500Z", "2026-08-12T09:30:00.500Z", wantIDs(idMidSub)},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := SearchOptions{
				Project:   "engram",
				MatchMode: tc.matchMode,
				Since:     tc.since,
				Until:     tc.until,
				Limit:     20,
			}

			full, err := s.SearchContext(ctx, tc.query, opts)
			if err != nil {
				t.Fatalf("SearchContext: %v", err)
			}
			gotFull := make([]int64, 0, len(full))
			for _, r := range full {
				gotFull = append(gotFull, r.ID)
			}
			slices.Sort(gotFull)
			if !reflect.DeepEqual(gotFull, tc.want) {
				t.Errorf("SearchContext IDs = %v, want %v", gotFull, tc.want)
			}

			previews, err := s.SearchPreviewsContext(ctx, tc.query, opts)
			if err != nil {
				t.Fatalf("SearchPreviewsContext: %v", err)
			}
			gotPrev := make([]int64, 0, len(previews))
			for _, r := range previews {
				gotPrev = append(gotPrev, r.ID)
			}
			slices.Sort(gotPrev)
			if !reflect.DeepEqual(gotPrev, tc.want) {
				t.Errorf("SearchPreviewsContext IDs = %v, want %v", gotPrev, tc.want)
			}
		})
	}

	t.Run("invalid bounds fail even on empty query", func(t *testing.T) {
		for _, tc := range []struct{ since, until string }{
			{"bad", ""},
			{"", "bad"},
			{"2026-09-01", "2026-08-01"},
		} {
			_, err1 := s.SearchContext(ctx, "", SearchOptions{Since: tc.since, Until: tc.until})
			_, err2 := s.SearchPreviewsContext(ctx, "   ", SearchOptions{Since: tc.since, Until: tc.until})
			if !errors.Is(err1, ErrInvalidTimeRange) || !errors.Is(err2, ErrInvalidTimeRange) {
				t.Errorf("bounds (%q, %q) errs = (%v, %v), want ErrInvalidTimeRange", tc.since, tc.until, err1, err2)
			}
		}
	})
}

func TestLab_TemporalWindowPrecision(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir(), MaxObservationLength: 50000, MaxContextResults: 20, MaxSearchResults: 20})
	if err != nil {
		t.Fatalf("New store: %v", err)
	}
	defer func() { _ = s.Close() }()

	eras := []struct {
		name  string
		since string
		until string
		ids   []int64
	}{
		{name: "Q1_legacy", since: "2026-01-01", until: "2026-03-31"},
		{name: "Q2_migration", since: "2026-04-01", until: "2026-06-30"},
		{name: "Q3_current", since: "2026-07-01", until: "2026-09-30"},
	}

	topics := []struct {
		slug  string
		query string
	}{
		{"ingress", "staging ingress timeout"},
		{"webhook", "billing webhook secret"},
		{"worker", "search worker pool"},
		{"runtime", "CI node runtime"},
	}

	for _, era := range eras {
		eraIdx := 0
		switch era.name {
		case "Q1_legacy":
			eraIdx = 1
		case "Q2_migration":
			eraIdx = 2
		case "Q3_current":
			eraIdx = 3
		}
		for i, tp := range topics {
			day := fmt.Sprintf("2026-%02d-%02d 12:00:00", eraIdx*3-1, 10+i)
			id := seedObservationAt(t, s, fmt.Sprintf("%s %s policy", era.name, tp.query), fmt.Sprintf("Era %s rule for %s", era.name, tp.query), "ops/"+tp.slug, day)
			for e := range eras {
				if eras[e].name == era.name {
					eras[e].ids = append(eras[e].ids, id)
				}
			}
		}
	}

	ctx := context.Background()
	for _, era := range eras {
		wantSet := make(map[int64]bool)
		for _, id := range era.ids {
			wantSet[id] = true
		}
		for _, tp := range topics {
			res, err := s.SearchContext(ctx, tp.query, SearchOptions{
				Project: "engram",
				Since:   era.since,
				Until:   era.until,
				Limit:   10,
			})
			if err != nil {
				t.Fatalf("%s/%s: %v", era.name, tp.slug, err)
			}
			if len(res) != 1 || !wantSet[res[0].ID] {
				t.Fatalf("%s/%s got %d hits (%+v), want exactly 1 in-era hit", era.name, tp.slug, len(res), res)
			}
			prev, err := s.SearchPreviewsContext(ctx, tp.query, SearchOptions{
				Project: "engram",
				Since:   era.since,
				Until:   era.until,
				Limit:   10,
			})
			if err != nil {
				t.Fatalf("preview %s/%s: %v", era.name, tp.slug, err)
			}
			if len(prev) != 1 || !wantSet[prev[0].ID] {
				t.Fatalf("preview %s/%s got %d hits, want exactly 1 in-era hit", era.name, tp.slug, len(prev))
			}
		}
	}
	t.Logf("TemporalWindowPrecision: 3 eras x 4 topics x 2 paths = 24 queries, precision=1.0000, recall=1.0000, cross_era_leakage=0.0000")
}
