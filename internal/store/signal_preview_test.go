package store

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBuildSignalPreview_ProductionFormats(t *testing.T) {
	longWhy := strings.Repeat("Detailed architectural rationale explaining historical constraints and migration history. ", 5)
	longWhere := "internal/store/store.go, internal/mcp/mcp.go, internal/server/server.go, internal/store/search_projection.go"

	tests := []struct {
		name            string
		input           string
		maxRunes        int
		wantContains    []string
		wantNotContains []string
	}{
		{
			name: "plain What/Why/Where/Learned surfaces buried Learned section",
			input: "What: Fixed FTS5 quote escaping in search queries\n" +
				"Why: " + longWhy + "\n" +
				"Where: " + longWhere + "\n" +
				"Learned: SQLite FTS5 requires doubling interior quotes rather than backslash escaping",
			maxRunes:     300,
			wantContains: []string{"What: Fixed FTS5 quote escaping", "| Learned: SQLite FTS5 requires doubling interior quotes"},
		},
		{
			name: "bold colon outside (**What**: / **Learned**:) surfaces Learned",
			input: "**What**: Added bounded compaction context endpoint\n" +
				"**Why**: " + longWhy + "\n" +
				"**Where**: " + longWhere + "\n" +
				"**Learned**: FormatCompactionContext previously queried pinned rows with limit=0",
			maxRunes:     300,
			wantContains: []string{"What: Added bounded compaction context", "| Learned: FormatCompactionContext previously queried pinned rows"},
		},
		{
			name: "bold colon inside (**What:** / **Learned:**) surfaces Learned",
			input: "**What:** Precompiled passive capture regexps\n" +
				"**Why:** " + longWhy + "\n" +
				"**Learned:** Six regexp.MustCompile calls ran on every ExtractLearnings invocation",
			maxRunes:     300,
			wantContains: []string{"What: Precompiled passive capture regexps", "| Learned: Six regexp.MustCompile calls"},
		},
		{
			name: "session_summary surfaces Goal and buried Next Steps",
			input: "## Goal\nEvaluate deterministic RTK compression patterns for Engram\n\n" +
				"## Discoveries\n" + longWhy + "\n\n" +
				"## Accomplished\n- Audited internal/store/store.go\n\n" +
				"## Next Steps\n- Benchmark linear Go scanner against real corpus",
			maxRunes:     300,
			wantContains: []string{"Goal: Evaluate deterministic RTK", "| Next: Benchmark linear Go scanner"},
		},
		{
			name: "session_summary with Next Steps None falls back to Accomplished",
			input: "## Goal\nMigrate Windows hook launcher to PowerShell\n\n" +
				"## Discoveries\n" + longWhy + "\n\n" +
				"## Accomplished\n- Replaced bash shim with native pwsh wrapper\n\n" +
				"## Next Steps\n- None",
			maxRunes:        300,
			wantContains:    []string{"Goal: Migrate Windows hook launcher", "| Done: Replaced bash shim"},
			wantNotContains: []string{"| Next: None"},
		},
		{
			name: "What without Learned falls back to What + Where",
			input: "What: Added compact search projection for HTTP parity\n" +
				"Why: " + longWhy + "\n" +
				"Where: internal/store/search_projection.go, internal/server/server.go",
			maxRunes:     300,
			wantContains: []string{"What: Added compact search projection", "| Where: internal/store/search_projection.go"},
		},
		{
			name: "Spanish structured headers (Qué / Aprendido)",
			input: "**Qué**: Se auditó el formato de compactación en Engram\n" +
				"**Por qué**: " + longWhy + "\n" +
				"**Aprendido**: El truncado ciego oculta el 89.8 % de las secciones Learned",
			maxRunes:     300,
			wantContains: []string{"What: Se auditó el formato", "| Learned: El truncado ciego oculta"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BuildSignalPreview(tt.input, tt.maxRunes)
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8 output: %q", got)
			}
			if rc := utf8.RuneCountInString(got); rc > tt.maxRunes {
				t.Fatalf("rune count %d exceeds cap %d: %q", rc, tt.maxRunes, got)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("expected output to contain %q\ngot: %q", want, got)
				}
			}
			for _, forbid := range tt.wantNotContains {
				if strings.Contains(got, forbid) {
					t.Errorf("expected output NOT to contain %q\ngot: %q", forbid, got)
				}
			}
		})
	}
}

func TestBuildSignalPreview_SecurityAndUTF8(t *testing.T) {
	longBody := strings.Repeat("Ordinary context filler text for testing boundaries. ", 8)

	t.Run("unclosed private tag straddling substr cut fails closed (#1558)", func(t *testing.T) {
		input := "What: Audited auth config\nWhy: " + longBody + "\nLearned: Check token <PRIVATE>ghp_LEAKED_IF_UNCLOSED"
		got := BuildSignalPreview(input, 300)
		if strings.Contains(got, "LEAKED") || strings.Contains(got, "ghp_") {
			t.Fatalf("leaked unclosed private block: %q", got)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("expected [REDACTED]: %q", got)
		}
	})

	t.Run("Turkish dotted I before private tag preserves byte offsets", func(t *testing.T) {
		input := "What: İstanbul İİİİİ config\nWhy: " + longBody + "\nLearned: Secret <private>TOP_SECRET_123</private> stays hidden"
		got := BuildSignalPreview(input, 300)
		if !utf8.ValidString(got) || strings.Contains(got, "TOP_SECRET_123") || !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("unexpected output: %q", got)
		}
	})

	t.Run("fake Learned inside fenced code block is ignored", func(t *testing.T) {
		input := "What: Documented prompt example\nWhy: " + longBody + "\n```markdown\nLearned: FAKE_INSIDE_CODE\n```\nLearned: REAL_LEARNED_OUTSIDE"
		got := BuildSignalPreview(input, 300)
		if strings.Contains(got, "FAKE_INSIDE_CODE") || !strings.Contains(got, "REAL_LEARNED_OUTSIDE") {
			t.Fatalf("unexpected fence handling: %q", got)
		}
	})

	t.Run("invalid UTF-8 bytes are sanitized", func(t *testing.T) {
		got := BuildSignalPreview("bad byte \xd3 here", 300)
		if !utf8.ValidString(got) {
			t.Fatalf("expected valid UTF-8, got %q", got)
		}
	})
}

func TestSearchPreviewsContext_SignalPreviewAcrossAllQueryPaths(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("sig-sess", "engram", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}

	longWhy := strings.Repeat("Extensive context explaining why the bug occurred in production under heavy load. ", 8)
	obsID, err := s.AddObservation(AddObservationParams{
		SessionID: "sig-sess",
		Type:      "bugfix",
		Title:     "FTS5 quote escaping fix",
		TopicKey:  "search/fts5-quotes",
		Project:   "engram",
		Scope:     "project",
		Content: "**What**: Escaped interior double quotes in sanitizeFTS\n" +
			"**Why**: " + longWhy + "\n" +
			"**Where**: internal/store/store.go\n" +
			"**Learned**: FTS5 requires doubling quotes rather than backslash escaping; term go",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	ctx := context.Background()
	paths := []struct {
		name  string
		query string
	}{
		{name: "topic_key direct path", query: "search/fts5-quotes"},
		{name: "FTS5 path", query: "sanitizeFTS"},
		{name: "LIKE short-term fallback (<3 runes)", query: "go"},
	}

	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			results, err := s.SearchPreviewsContext(ctx, p.query, SearchOptions{Project: "engram", Limit: 5})
			if err != nil {
				t.Fatalf("SearchPreviewsContext(%q): %v", p.query, err)
			}
			if len(results) == 0 {
				t.Fatalf("expected at least 1 hit for %q", p.query)
			}
			hit := results[0]
			if hit.ID != obsID {
				t.Fatalf("got ID %d, want %d", hit.ID, obsID)
			}
			if !hit.Truncated {
				t.Fatalf("expected Truncated=true for >300-rune observation")
			}
			if rc := utf8.RuneCountInString(hit.Preview); rc > DefaultPreviewMaxRunes {
				t.Fatalf("preview rune count %d > %d", rc, DefaultPreviewMaxRunes)
			}
			if !strings.Contains(hit.Preview, "| Learned: FTS5 requires doubling quotes") {
				t.Fatalf("expected buried Learned to surface in %s, got: %q", p.name, hit.Preview)
			}
		})
	}

	// Verify non-compact FormatContextWithOptions surfaces Signal-First preview
	// without coupling this test to observation ID rendering in bullets.
	nonCompact, err := s.FormatContextWithOptions("engram", "project", ContextOptions{Sessions: -1, Prompts: -1})
	if err != nil {
		t.Fatalf("FormatContext non-compact: %v", err)
	}
	if !strings.Contains(nonCompact, "**FTS5 quote escaping fix**") ||
		!strings.Contains(nonCompact, "What: Escaped interior double quotes") ||
		!strings.Contains(nonCompact, "| Learned: FTS5 requires doubling quotes") {
		t.Fatalf("non-compact context missing Signal-First preview:\n%s", nonCompact)
	}
}
