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
			if !strings.Contains(hit.Preview, "| Where: internal/store/store.go") {
				t.Fatalf("expected Where path to surface in %s, got: %q", p.name, hit.Preview)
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
		!strings.Contains(nonCompact, "| Where: internal/store/store.go") ||
		!strings.Contains(nonCompact, "| Learned: FTS5 requires doubling quotes") {
		t.Fatalf("non-compact context missing Signal-First preview:\n%s", nonCompact)
	}
}

func TestBuildSignalPreview_SingleLineInlineAndLeadAliases(t *testing.T) {
	longWhy := strings.Repeat("Detailed architectural rationale explaining historical constraints and migration history. ", 5)

	tests := []struct {
		name            string
		input           string
		maxRunes        int
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:         "plain single-line What/Why/Where/Learned",
			input:        "What: Fixed N+1 query in UserList. Why: " + longWhy + " Where: internal/repo/user_list.go. Learned: preload() avoids the N+1.",
			maxRunes:     300,
			wantContains: []string{"What: Fixed N+1 query in UserList.", "| Where: internal/repo/user_list.go.", "| Learned: preload() avoids the N+1."},
		},
		{
			name:         "bold single-line **What**/**Why**/**Where**/**Learned**",
			input:        "**What**: Guarded shared cache map. **Why**: " + longWhy + " **Where**: internal/store/store.go. **Learned**: Hold mutex across read-modify-write.",
			maxRunes:     300,
			wantContains: []string{"What: Guarded shared cache map.", "| Where: internal/store/store.go.", "| Learned: Hold mutex across read-modify-write."},
		},
		{
			name:         "single-line core labels without punctuation boundaries",
			input:        "What: Fixed bug Why: " + longWhy + " Where: internal/a.go Learned: Always lock before mutating shared state",
			maxRunes:     300,
			wantContains: []string{"What: Fixed bug", "| Where: internal/a.go", "| Learned: Always lock before mutating shared state"},
		},
		{
			name:            "single-line semicolon and pipe delimiters strip trailing separators",
			input:           "What: Escaped FTS5 quotes; Why: " + longWhy + " | Where: internal/store/store.go | Learned: Double quotes work cleanly",
			maxRunes:        300,
			wantContains:    []string{"What: Escaped FTS5 quotes | Where: internal/store/store.go | Learned: Double quotes work cleanly"},
			wantNotContains: []string{"quotes;", "store.go | |"},
		},
		{
			name:            "inline backticks and lowercase prose do not trigger false splits",
			input:           "What: Documented `Where: fake` and checked why: not a header in parser. Why: " + longWhy + " Learned: backticks stay intact",
			maxRunes:        300,
			wantContains:    []string{"What: Documented Where: fake and checked why: not a header in parser.", "| Learned: backticks stay intact"},
			wantNotContains: []string{"| Where: fake"},
		},
		{
			name:         "multiline free lead with Aprendido alias",
			input:        "Audited SQLite WAL lock timeouts under concurrent writes.\n" + longWhy + "\nAprendido: Set busy_timeout per connection rather than once globally.",
			maxRunes:     300,
			wantContains: []string{"Audited SQLite WAL lock timeouts under concurrent writes.", "| Learned: Set busy_timeout per connection"},
		},
		{
			name:         "multiline free lead with Gotchas alias",
			input:        "Investigated Windows file lock behavior during atomic rename.\n" + longWhy + "\nGotchas: Open antivirus handles require MoveFileEx retries.",
			maxRunes:     300,
			wantContains: []string{"Investigated Windows file lock behavior during atomic rename.", "| Learned: Open antivirus handles require MoveFileEx retries."},
		},
		{
			name:         "multiline free lead with Learnings and Key Learnings aliases",
			input:        "Refactored FTS5 tokenizer normalization.\n" + longWhy + "\nKey Learnings: Preserve hyphenated identifiers before token splitting.",
			maxRunes:     300,
			wantContains: []string{"Refactored FTS5 tokenizer normalization.", "| Learned: Preserve hyphenated identifiers"},
		},
		{
			name:            "lead containing literal word learned before **Learned**: preserves full lead without stray markdown",
			input:           "We learned that WAL checkpoints stall readers when writers hold long transactions.\n" + longWhy + "\n**Learned**: Set busy_timeout per connection.",
			maxRunes:        300,
			wantContains:    []string{"We learned that WAL checkpoints stall readers", "| Learned: Set busy_timeout per connection."},
			wantNotContains: []string{"**"},
		},
		{
			name:         "single-line free lead with Aprendido:",
			input:        "Se corrigió el query N+1 en la consulta de usuarios tras revisar trazas lentas. " + longWhy + " Aprendido: preload() evita el N+1.",
			maxRunes:     300,
			wantContains: []string{"Se corrigió el query N+1", "| Learned: preload() evita el N+1."},
		},
		{
			name:         "Where and Gotchas without What or free lead",
			input:        "Where: internal/store/signal_preview.go\nWhy: " + longWhy + "\nGotchas: Single-line observations require inline boundary detection.",
			maxRunes:     300,
			wantContains: []string{"Where: internal/store/signal_preview.go", "| Learned: Single-line observations require inline boundary detection."},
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

func TestBuildSignalPreview_Priority1WhereSlot(t *testing.T) {
	longWhy := strings.Repeat("Detailed architectural rationale explaining historical constraints and migration history. ", 5)

	t.Run("What + long Why + Where + Learned preserves all three", func(t *testing.T) {
		input := "What: Escaped search query delimiters\n" +
			"Why: " + longWhy + "\n" +
			"Where: internal/store/store.go, internal/mcp/mcp.go\n" +
			"Learned: FTS5 requires doubling quotes"
		got := BuildSignalPreview(input, 300)
		for _, want := range []string{
			"What: Escaped search query delimiters",
			"| Where: internal/store/store.go, internal/mcp/mcp.go",
			"| Learned: FTS5 requires doubling quotes",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
	})

	t.Run("all three long keeps total <= 300, bounds Where, and avoids starving What or Learned", func(t *testing.T) {
		longWhat := strings.Repeat("Implemented deterministic structured preview ranking across context and search endpoints ", 3)
		longWhere := "internal/store/signal_preview.go, internal/store/store.go, internal/store/context_observations.go, internal/mcp/mcp.go, internal/server/server.go"
		longLearned := strings.Repeat("Preserving file paths alongside high-signal learnings prevents blind retrieval misses during code reviews ", 3)
		input := "What: " + longWhat + "\nWhere: " + longWhere + "\nLearned: " + longLearned

		got := BuildSignalPreview(input, 300)
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8: %q", got)
		}
		if rc := utf8.RuneCountInString(got); rc > 300 {
			t.Fatalf("rune count %d > 300: %q", rc, got)
		}
		if !strings.Contains(got, "What: Implemented deterministic") ||
			!strings.Contains(got, "| Where: internal/store/signal_preview.go") ||
			!strings.Contains(got, "| Learned: Preserving file paths") {
			t.Fatalf("missing required sections in %q", got)
		}

		whereIdx := strings.Index(got, "| Where: ")
		learnedIdx := strings.Index(got, " | Learned: ")
		if whereIdx < 0 || learnedIdx <= whereIdx {
			t.Fatalf("unexpected ordering in %q", got)
		}
		whereVal := got[whereIdx+len("| Where: ") : learnedIdx]
		if wc := utf8.RuneCountInString(whereVal); wc > 60 {
			t.Fatalf("expected bounded Where slot <= 60 runes, got %d (%q)", wc, whereVal)
		}
		if wc := utf8.RuneCountInString(got[:whereIdx]); wc < 50 {
			t.Fatalf("expected substantial What segment, got %q", got[:whereIdx])
		}
		if lc := utf8.RuneCountInString(got[learnedIdx:]); lc < 70 {
			t.Fatalf("expected substantial Learned segment, got %q", got[learnedIdx:])
		}
	})

	t.Run("short What and Learned let surplus flow to long Where", func(t *testing.T) {
		longWhere := "internal/store/signal_preview.go, internal/store/store.go, internal/store/context_observations.go, internal/mcp/mcp.go"
		input := "What: Fixed preview parser\n" +
			"Why: " + longWhy + "\n" +
			"Where: " + longWhere + "\n" +
			"Learned: Keep Where bounded"

		got := BuildSignalPreview(input, 300)
		if rc := utf8.RuneCountInString(got); rc > 300 {
			t.Fatalf("rune count %d > 300: %q", rc, got)
		}
		if !strings.Contains(got, "internal/store/context_observations.go") || !strings.Contains(got, "internal/mcp/mcp.go") {
			t.Fatalf("expected surplus budget to reveal additional paths in Where, got: %q", got)
		}
	})

	t.Run("What + long Why + Learned without Where omits Where", func(t *testing.T) {
		input := "What: Precompiled passive capture regexps\nWhy: " + longWhy + "\nLearned: Regexps must be compiled at package init"
		got := BuildSignalPreview(input, 300)
		if strings.Contains(got, "| Where:") {
			t.Fatalf("unexpected Where in %q", got)
		}
		if !strings.Contains(got, "What: Precompiled passive capture regexps") || !strings.Contains(got, "| Learned: Regexps must be compiled") {
			t.Fatalf("unexpected output: %q", got)
		}
	})

	t.Run("tiny maxRunes degrades safely with valid UTF-8", func(t *testing.T) {
		input := "What: Escaped quotes in FTS5 queries\nWhy: " + longWhy + "\nWhere: internal/store/store.go\nLearned: Double interior quotes"
		got := BuildSignalPreview(input, 60)
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8: %q", got)
		}
		if rc := utf8.RuneCountInString(got); rc > 60 {
			t.Fatalf("rune count %d > 60: %q", rc, got)
		}
		if got == "" {
			t.Fatalf("expected non-empty output")
		}
	})
}
