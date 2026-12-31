package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func BenchmarkParseSearchTimeBounds(b *testing.B) {
	cases := []struct {
		name  string
		since string
		until string
	}{
		{"date_only_pair", "2026-08-01", "2026-08-31"},
		{"rfc3339_offset_pair", "2026-08-01T00:00:00-06:00", "2026-08-31T23:59:59+02:00"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := parseSearchTimeBounds(tc.since, tc.until); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func seedTimeFilterBenchStore(b *testing.B) *Store {
	b.Helper()
	s, err := New(Config{DataDir: b.TempDir(), MaxObservationLength: 50000, MaxContextResults: 20, MaxSearchResults: 20})
	if err != nil {
		b.Fatalf("New store: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	projects := []string{"engram", "payments", "infra"}
	for _, p := range projects {
		if err := s.CreateSession("sess-bench-"+p, p, "/tmp/"+p); err != nil {
			b.Fatalf("CreateSession(%s): %v", p, err)
		}
	}

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO observations (session_id, type, title, content, project, scope, topic_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'project', ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		b.Fatalf("prepare insert: %v", err)
	}
	for i := range 1000 {
		p := projects[i%len(projects)]
		ts := base.AddDate(0, 0, i%365).Add(time.Duration(i%24) * time.Hour).Format("2006-01-02 15:04:05")
		title := fmt.Sprintf("Decision %d: SQLite checkpoint latency tuning", i)
		content := fmt.Sprintf("Benchmark observation %d covering checkpoint retry backoff and WAL reader isolation for %s", i, p)
		topic := fmt.Sprintf("arch/topic-%02d", i%50)
		if _, err := stmt.Exec("sess-bench-"+p, "decision", title, content, p, topic, ts, ts); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			b.Fatalf("insert obs %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		b.Fatalf("close stmt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit tx: %v", err)
	}
	return s
}

func BenchmarkSearchContext_TimeFilter(b *testing.B) {
	s := seedTimeFilterBenchStore(b)
	ctx := context.Background()
	cases := []struct {
		name string
		opts SearchOptions
	}{
		{"no_filter", SearchOptions{Project: "engram", Limit: 10}},
		{"since_30d", SearchOptions{Project: "engram", Since: "2026-12-01", Limit: 10}},
		{"window_30d", SearchOptions{Project: "engram", Since: "2026-08-01", Until: "2026-08-31", Limit: 10}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			if _, err := s.SearchContext(ctx, "checkpoint latency", tc.opts); err != nil {
				b.Fatalf("warmup SearchContext: %v", err)
			}
			b.ResetTimer()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.SearchContext(ctx, "checkpoint latency", tc.opts); err != nil {
					b.Fatalf("SearchContext: %v", err)
				}
			}
		})
	}
}

func BenchmarkSearchPreviewsContext_TimeFilter(b *testing.B) {
	s := seedTimeFilterBenchStore(b)
	ctx := context.Background()
	cases := []struct {
		name string
		opts SearchOptions
	}{
		{"no_filter", SearchOptions{Project: "engram", Limit: 10}},
		{"window_30d", SearchOptions{Project: "engram", Since: "2026-08-01", Until: "2026-08-31", Limit: 10}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			if _, err := s.SearchPreviewsContext(ctx, "checkpoint latency", tc.opts); err != nil {
				b.Fatalf("warmup SearchPreviewsContext: %v", err)
			}
			b.ResetTimer()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.SearchPreviewsContext(ctx, "checkpoint latency", tc.opts); err != nil {
					b.Fatalf("SearchPreviewsContext: %v", err)
				}
			}
		})
	}
}
