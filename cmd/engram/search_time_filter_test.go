package main

import (
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func TestSearchTimeFilter_CLI(t *testing.T) {
	cfg := testConfig(t)

	var gotOpts store.SearchOptions
	oldStoreSearch := storeSearch
	storeSearch = func(_ *store.Store, _ string, opts store.SearchOptions) ([]store.SearchResult, error) {
		gotOpts = opts
		return nil, nil
	}
	t.Cleanup(func() { storeSearch = oldStoreSearch })

	t.Run("forwards --since and --until", func(t *testing.T) {
		withArgs(t, "engram", "search", "auth", "--all", "--since", "2026-08-01", "--until", "2026-08-31T23:59:59Z")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
		if recovered != nil || stderr != "" {
			t.Fatalf("search failed, panic=%v stderr=%q", recovered, stderr)
		}
		if gotOpts.Since != "2026-08-01" || gotOpts.Until != "2026-08-31T23:59:59Z" {
			t.Fatalf("got Since=%q Until=%q, want 2026-08-01 / 2026-08-31T23:59:59Z", gotOpts.Since, gotOpts.Until)
		}
	})

	t.Run("missing --since value fails", func(t *testing.T) {
		stubExitWithPanic(t)
		withArgs(t, "engram", "search", "auth", "--since")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
		if recovered == nil || !strings.Contains(stderr, "--since requires a value") {
			t.Fatalf("expected --since error, panic=%v stderr=%q", recovered, stderr)
		}
	})

	t.Run("flag-like --until value fails", func(t *testing.T) {
		stubExitWithPanic(t)
		withArgs(t, "engram", "search", "auth", "--until", "--all")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
		if recovered == nil || !strings.Contains(stderr, "--until requires a value") {
			t.Fatalf("expected --until error, panic=%v stderr=%q", recovered, stderr)
		}
	})
}
