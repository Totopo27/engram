package store

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func assertPreviewInvariants(t *testing.T, got string, maxRunes int) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 output: %q", got)
	}
	if maxRunes <= 0 {
		if got != "" {
			t.Fatalf("expected empty output for maxRunes=%d, got %q", maxRunes, got)
		}
		return
	}
	if rc := utf8.RuneCountInString(got); rc > maxRunes {
		t.Fatalf("rune count %d exceeds maxRunes=%d: %q", rc, maxRunes, got)
	}
}

func TestBuildSignalPreview_AllPriorityLevelsAndFallbacks(t *testing.T) {
	filler := strings.Repeat("Extensive historical rationale about legacy incidents and operational drift across regions. ", 6)

	cases := []struct {
		name            string
		input           string
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:         "P1 What + Where + Learned",
			input:        "What: Fixed race in session registry\nWhy: " + filler + "\nWhere: internal/store/session.go\nLearned: Hold mutex across check-then-set",
			wantContains: []string{"What: Fixed race in session registry", "| Where: internal/store/session.go", "| Learned: Hold mutex across check-then-set"},
		},
		{
			name:            "P1 What + Learned without Where",
			input:           "What: Normalized project casing\nWhy: " + filler + "\nLearned: Lowercase before indexing",
			wantContains:    []string{"What: Normalized project casing", "| Learned: Lowercase before indexing"},
			wantNotContains: []string{"| Where:"},
		},
		{
			name:         "P2 Goal + Next Steps EN",
			input:        "## Goal\nShip zero-CGO search engine\n\n## Discoveries\n" + filler + "\n\n## Next Steps\n- Run Linux amd64 benchmark",
			wantContains: []string{"Goal: Ship zero-CGO search engine", "| Next: Run Linux amd64 benchmark"},
		},
		{
			name:         "P2 Objetivo + Proximos pasos ES",
			input:        "## Objetivo\nReducir consumo de contexto\n\n## Hallazgos\n" + filler + "\n\n## Próximos pasos\n- Medir impacto en sesiones reales",
			wantContains: []string{"Goal: Reducir consumo de contexto", "| Next: Medir impacto en sesiones reales"},
		},
		{
			name:         "P3 free lead + Where + Learned",
			input:        "Audited flaky Windows rename loop\n" + filler + "\nWhere: internal/identityfile/publish_windows.go\nLearned: Retry only sharing violations",
			wantContains: []string{"Audited flaky Windows rename loop", "| Where: internal/identityfile/publish_windows.go", "| Learned: Retry only sharing violations"},
		},
		{
			name:         "P3 free lead + Learned",
			input:        "Inspected FTS5 tokenizer limits\n" + filler + "\nLearned: Short terms under 3 runes need LIKE",
			wantContains: []string{"Inspected FTS5 tokenizer limits", "| Learned: Short terms under 3 runes need LIKE"},
		},
		{
			name:         "P3 Where + Learned only",
			input:        "Where: cmd/engram/main.go\nWhy: " + filler + "\nLearned: Parse flags before opening SQLite",
			wantContains: []string{"Where: cmd/engram/main.go", "| Learned: Parse flags before opening SQLite"},
		},
		{
			name:         "P3 Why + Learned only",
			input:        "Why: " + filler + "\nLearned: Always close sql.Rows before starting a write tx",
			wantContains: []string{"Why: ", "| Learned: Always close sql.Rows before starting a write tx"},
		},
		{
			name:         "P3 Learned only",
			input:        "Learned: " + strings.Repeat("Keep write transactions short and deterministic under WAL mode. ", 8),
			wantContains: []string{"Learned: Keep write transactions short"},
		},
		{
			name:            "P4 Goal + Accomplished when Next Steps is None",
			input:           "## Goal\nHarden CLI flag parsing\n\n## Discoveries\n" + filler + "\n\n## Accomplished\n- Rejected negative limits immediately\n\n## Next Steps\nNone",
			wantContains:    []string{"Goal: Harden CLI flag parsing", "| Done: Rejected negative limits immediately"},
			wantNotContains: []string{"| Next:"},
		},
		{
			name:            "P4 Goal + Discoveries when Next Steps and Accomplished absent or NA",
			input:           "## Goal\nAudit sync payload size\n\n## Discoveries\n- Local columns stay excluded from sync chunks\n" + filler + "\n\n## Accomplished\nN/A",
			wantContains:    []string{"Goal: Audit sync payload size", "| Found: Local columns stay excluded from sync chunks"},
			wantNotContains: []string{"| Done:", "| Next:"},
		},
		{
			name:         "P5 What + Where",
			input:        "What: Added retry jitter helper\nWhy: " + filler + "\nWhere: internal/cloud/autosync/retry.go",
			wantContains: []string{"What: Added retry jitter helper", "| Where: internal/cloud/autosync/retry.go"},
		},
		{
			name:         "P5 What + Why",
			input:        "What: Capped context bytes\nWhy: " + filler,
			wantContains: []string{"What: Capped context bytes", "| Why: Extensive historical rationale"},
		},
		{
			name:         "P5 What only",
			input:        "What: " + strings.Repeat("Refactored query builder helpers across store package. ", 8),
			wantContains: []string{"What: Refactored query builder helpers"},
		},
		{
			name:         "P5 Goal only",
			input:        "## Goal\n" + strings.Repeat("Migrate legacy configuration format safely without data loss. ", 8),
			wantContains: []string{"Goal: Migrate legacy configuration format"},
		},
		{
			name:         "Fail-open unstructured prose > 300 runes",
			input:        "Unstructured architectural note describing WAL checkpoint cadence. " + filler,
			wantContains: []string{"Unstructured architectural note describing WAL checkpoint cadence."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildSignalPreview(tc.input, DefaultPreviewMaxRunes)
			assertPreviewInvariants(t, got, DefaultPreviewMaxRunes)
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %q", want, got)
				}
			}
			for _, forbid := range tc.wantNotContains {
				if strings.Contains(got, forbid) {
					t.Errorf("unexpected %q in %q", forbid, got)
				}
			}
		})
	}
}

func TestBuildSignalPreview_BoundaryMaxRunesAndWhitespace(t *testing.T) {
	structured := "What: Fixed escaping\nWhy: " + strings.Repeat("rationale ", 50) + "\nWhere: internal/store/store.go\nLearned: Double quotes"

	for _, capRunes := range []int{-10, 0, 1, 2, 3, 4, 8, 15, 24, 30, 50, 100, 300, 1000} {
		t.Run(fmt.Sprintf("maxRunes_%d", capRunes), func(t *testing.T) {
			got := BuildSignalPreview(structured, capRunes)
			assertPreviewInvariants(t, got, capRunes)
			if capRunes > 0 && got == "" {
				t.Fatalf("expected non-empty output for maxRunes=%d", capRunes)
			}
		})
	}

	t.Run("empty and whitespace return empty", func(t *testing.T) {
		for _, in := range []string{"", "   ", "\n\t\r\n  "} {
			if got := BuildSignalPreview(in, 300); got != "" {
				t.Fatalf("expected empty for %q, got %q", in, got)
			}
		}
	})

	t.Run("exact 300 runes unchanged, 301 runes truncated", func(t *testing.T) {
		exact := strings.Repeat("a", 300)
		if got := BuildSignalPreview(exact, 300); got != exact {
			t.Fatalf("exact 300-rune input mutated: len=%d", utf8.RuneCountInString(got))
		}
		over := strings.Repeat("a", 301)
		got := BuildSignalPreview(over, 300)
		assertPreviewInvariants(t, got, 300)
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("expected ellipsis for 301-rune input, got %q", got)
		}
	})
}

func TestBuildSignalPreview_PlaceholdersAndMarkdownStructures(t *testing.T) {
	filler := strings.Repeat("verbose context rationale explaining past decisions ", 8)

	t.Run("all placeholder values treated as empty", func(t *testing.T) {
		for _, ph := range []string{"None", "N/A", "na", "ninguno", "ninguna", "nada", "TBD", "skip", "none yet", "(none)"} {
			in := "What: Built preview engine\nWhy: " + filler + "\nLearned: " + ph + "\nWhere: internal/store/signal_preview.go"
			got := BuildSignalPreview(in, 300)
			assertPreviewInvariants(t, got, 300)
			if strings.Contains(got, "| Learned:") {
				t.Errorf("placeholder %q should have been dropped, got %q", ph, got)
			}
			if !strings.Contains(got, "| Where: internal/store/signal_preview.go") {
				t.Errorf("expected fallback to Where for placeholder %q, got %q", ph, got)
			}
		}
	})

	t.Run("CRLF, bullets, hr, bold+bullet, heading+bold, tilde fence, other section", func(t *testing.T) {
		in := "### **Goal**\r\nStabilize Windows CI\r\n" +
			"---\r\n" +
			"### Notes\r\n" + filler + "\r\n" +
			"***\r\n" +
			"~~~md\r\nLearned: FAKE_IN_TILDE_FENCE\r\n~~~\r\n" +
			"### Context\r\nIGNORE_CONTEXT_BODY\r\n" +
			"- **Next Steps**:\r\n" +
			"- [x] Done item\r\n" +
			"- [ ] Open task\r\n" +
			"1. Verify race detector\r\n" +
			"2) Run static build\r\n" +
			"• Check binary delta"
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if strings.Contains(got, "FAKE_IN_TILDE_FENCE") || strings.Contains(got, "IGNORE_CONTEXT_BODY") {
			t.Fatalf("leaked fenced/other section in %q", got)
		}
		if !strings.Contains(got, "Goal: Stabilize Windows CI") || !strings.Contains(got, "Verify race detector") {
			t.Fatalf("missing expected Goal/Next Steps in %q", got)
		}
	})

	t.Run("duplicate Learned sections preserved and combined", func(t *testing.T) {
		in := "What: Hardened parser\nWhy: " + filler + "\nLearned: First lesson\nLearned: Second lesson"
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if !strings.Contains(got, "First lesson") || !strings.Contains(got, "Second lesson") {
			t.Fatalf("expected both Learned entries in %q", got)
		}
	})
}

func TestBuildSignalPreview_UnicodeEmojisAndCJKTruncation(t *testing.T) {
	filler := strings.Repeat("🚀🔥🧪 日本語テスト العربية e\u0301 İstanbul ", 12)
	inputs := []string{
		"What: Unicode 🚀 audit\nWhy: " + filler + "\nWhere: internal/日本語/file.go\nLearned: Preserve العربية and e\u0301 cleanly",
		filler,
		"bad \xff\xfe bytes \xc3 and İİİ " + filler,
	}
	for i, in := range inputs {
		for _, capRunes := range []int{1, 3, 15, 40, 120, 300} {
			got := BuildSignalPreview(in, capRunes)
			if !utf8.ValidString(got) {
				t.Fatalf("input %d cap %d invalid UTF-8: %q", i, capRunes, got)
			}
			if rc := utf8.RuneCountInString(got); rc > capRunes {
				t.Fatalf("input %d cap %d rune overflow: %d > %d", i, capRunes, rc, capRunes)
			}
		}
	}
}

func TestBuildSignalPreview_AdversarialPrivateTagSecurity(t *testing.T) {
	filler := strings.Repeat("ordinary filler content ", 20)

	cases := []struct {
		name    string
		input   string
		secrets []string
	}{
		{
			name:    "nested private tags must not leak outer trailing secret",
			input:   "What: Summary\nWhy: " + filler + "\nLearned: <private>outer <private>inner</private> OUTER_SECRET_LEAK</private> public",
			secrets: []string{"inner", "OUTER_SECRET_LEAK"},
		},
		{
			name:    "multiple separate private blocks",
			input:   "What: A <private>SEC_A</private>\nWhy: " + filler + " <private>SEC_B</private>\nLearned: C <private>SEC_C</private>",
			secrets: []string{"SEC_A", "SEC_B", "SEC_C"},
		},
		{
			name:    "mixed case private tags",
			input:   "What: Header\nWhy: " + filler + "\nLearned: <PrIvAtE>SEC_MIX</pRiVaTe> safe",
			secrets: []string{"SEC_MIX"},
		},
		{
			name:    "adjacent private blocks",
			input:   "What: Header\nWhy: " + filler + "\nLearned: <private>S1</private><private>S2</private> ok",
			secrets: []string{"S1", "S2"},
		},
		{
			name:    "empty private block stays valid",
			input:   "What: Header\nWhy: " + filler + "\nLearned: <private></private> visible",
			secrets: []string{"<private>", "</private>"},
		},
		{
			name:    "closed private block followed by unclosed private block",
			input:   "What: Header <private>SEC_FIRST</private>\nWhy: " + filler + "\nLearned: <private>SEC_UNCLOSED_TAIL trailing",
			secrets: []string{"SEC_FIRST", "SEC_UNCLOSED_TAIL"},
		},
		{
			name:    "Turkish dotted I and emojis before private tag",
			input:   "İstanbul İİİ 🚀🔥 <private>SEC_UNI</private> " + filler,
			secrets: []string{"SEC_UNI"},
		},
		{
			name:    "short content <= 300 runes still redacts private block",
			input:   "Short note <private>SEC_SHORT</private> end.",
			secrets: []string{"SEC_SHORT"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildSignalPreview(tc.input, 300)
			assertPreviewInvariants(t, got, 300)
			for _, sec := range tc.secrets {
				if strings.Contains(got, sec) {
					t.Errorf("SECURITY LEAK: %q found in preview %q", sec, got)
				}
			}
		})
	}
}

func TestBuildSignalPreview_AdversarialInlineParsing(t *testing.T) {
	filler := strings.Repeat("verbose rationale about migrations and historical trade-offs ", 7)

	t.Run("unmatched single backtick must not suppress Where and Learned", func(t *testing.T) {
		in := "What: Fixed stray ` quote parsing. Why: " + filler + " Where: internal/parser.go Learned: Handle unmatched backticks safely."
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if !strings.Contains(got, "internal/parser.go") || !strings.Contains(got, "Handle unmatched backticks safely") {
			t.Errorf("unmatched backtick broke inline parsing: %q", got)
		}
	})

	t.Run("unclosed code fence inside Why must not swallow Learned", func(t *testing.T) {
		in := "What: Updated SQL query\nWhy: " + filler + "\n```go\nfmt.Println(1)\nLearned: REAL_TAKEAWAY_AFTER_UNCLOSED_FENCE"
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if !strings.Contains(got, "REAL_TAKEAWAY_AFTER_UNCLOSED_FENCE") {
			t.Errorf("unclosed code fence swallowed Learned section: %q", got)
		}
	})

	t.Run("single-line Spanish headers Qué/Por qué/Dónde/Aprendido", func(t *testing.T) {
		in := "Qué: Ajustar timeout WAL. Por qué: " + filler + " Dónde: internal/store/store.go Aprendido: Configurar busy_timeout por conexión."
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if !strings.Contains(got, "internal/store/store.go") || !strings.Contains(got, "Configurar busy_timeout") {
			t.Errorf("Spanish inline headers failed: %q", got)
		}
	})

	t.Run("ALL-CAPS inline and multiline headers", func(t *testing.T) {
		for _, in := range []string{
			"WHAT: Added guard. WHY: " + filler + " WHERE: internal/a.go LEARNED: Always validate inputs.",
			"WHAT: Added guard.\nWHY: " + filler + "\nWHERE: internal/a.go\nLEARNED: Always validate inputs.",
		} {
			got := BuildSignalPreview(in, 300)
			assertPreviewInvariants(t, got, 300)
			if !strings.Contains(got, "internal/a.go") || !strings.Contains(got, "Always validate inputs") {
				t.Errorf("ALL-CAPS headers failed for %q: got %q", in[:24], got)
			}
		}
	})

	t.Run("URLs, struct tags, and lowercase labels do not trigger false splits", func(t *testing.T) {
		in := "What: Checked https://example.com:8443/path and `json:\"where\"` with where: foo and learned: bar. Why: " + filler + " Learned: REAL_END"
		got := BuildSignalPreview(in, 300)
		assertPreviewInvariants(t, got, 300)
		if strings.Contains(got, "| Where: foo") || !strings.Contains(got, "REAL_END") {
			t.Errorf("false inline split detected: %q", got)
		}
	})

	t.Run("15 file paths in Where at maxRunes 300 and 80", func(t *testing.T) {
		paths := make([]string, 15)
		for i := range paths {
			paths[i] = fmt.Sprintf("internal/pkg%02d/handler_%02d.go", i, i)
		}
		in := "What: " + strings.Repeat("Standardized structured logging fields across packages ", 3) +
			"\nWhere: " + strings.Join(paths, ", ") +
			"\nLearned: " + strings.Repeat("Emit correlation IDs once at boundary middleware ", 3)
		for _, capRunes := range []int{300, 80} {
			got := BuildSignalPreview(in, capRunes)
			assertPreviewInvariants(t, got, capRunes)
			if !strings.Contains(got, "What:") || !strings.Contains(got, "Learned:") {
				t.Errorf("cap %d starved core sections: %q", capRunes, got)
			}
		}
	})
}

func TestStore_SignalPreviewAndDirectIDs_BoundaryAndScale(t *testing.T) {
	bulletIDRe := regexp.MustCompile(`^- \[[^\]]+\] \*\*(.+?)\*\* \(#(\d+)\)`)

	t.Run("over 5000 bytes with emoji boundary and raw SQL private tail at byte 4096", func(t *testing.T) {
		s := newTestStore(t)
		if err := s.CreateSession("big-s1", "proj", t.TempDir()); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		pad := strings.Repeat("a", 3900)
		idBig, err := s.AddObservation(AddObservationParams{
			SessionID: "big-s1",
			Type:      "pattern",
			Title:     "big-tail-obs",
			Content:   "What: Early summary\nWhy: " + pad + "🚀🔥\nWhere: internal/store/store.go\nLearned: LATE_BEYOND_4096",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation big: %v", err)
		}
		idPriv, err := s.AddObservation(AddObservationParams{
			SessionID: "big-s1",
			Type:      "discovery",
			Title:     "legacy-priv-4096",
			Content:   "placeholder",
			Project:   "proj",
			Scope:     "project",
		})
		if err != nil {
			t.Fatalf("AddObservation priv: %v", err)
		}
		legacy := "What: Legacy public " + strings.Repeat("x", 3980) + " <private>TAIL_SECRET_4096" + strings.Repeat("z", 200) + "</private>"
		if _, err := s.db.Exec(`UPDATE observations SET content = ? WHERE id = ?`, legacy, idPriv); err != nil {
			t.Fatalf("raw sql update: %v", err)
		}

		ctx := context.Background()
		hits, err := s.SearchPreviewsContext(ctx, "legacy-priv-4096", SearchOptions{Project: "proj", Limit: 5})
		if err != nil || len(hits) == 0 {
			t.Fatalf("search legacy-priv-4096: hits=%d err=%v", len(hits), err)
		}
		assertPreviewInvariants(t, hits[0].Preview, DefaultPreviewMaxRunes)
		if strings.Contains(hits[0].Preview, "TAIL_SECRET_4096") {
			t.Fatalf("leaked private block straddling 4096 byte cut: %q", hits[0].Preview)
		}

		bigHits, err := s.SearchPreviewsContext(ctx, "big-tail-obs", SearchOptions{Project: "proj", Limit: 5})
		if err != nil || len(bigHits) == 0 || bigHits[0].ID != idBig {
			t.Fatalf("search big-tail-obs: hits=%+v err=%v", bigHits, err)
		}
		assertPreviewInvariants(t, bigHits[0].Preview, DefaultPreviewMaxRunes)

		rendered, err := s.FormatContextWithOptions("proj", "project", ContextOptions{Sessions: -1, Prompts: -1})
		if err != nil {
			t.Fatalf("FormatContextWithOptions: %v", err)
		}
		if strings.Contains(rendered, "TAIL_SECRET_4096") {
			t.Fatalf("FormatContextWithOptions leaked TAIL_SECRET_4096")
		}
		if !strings.Contains(rendered, "LATE_BEYOND_4096") {
			t.Logf("note: FormatContextWithOptions also bounded preview before LATE_BEYOND_4096")
		}
	})

	t.Run("context scale 0, 1, 50 observations and tight MaxBytes", func(t *testing.T) {
		for _, count := range []int{0, 1, 50} {
			s := newTestStore(t)
			if err := s.CreateSession("scale-s1", "proj", t.TempDir()); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			idByTitle := make(map[string]int64, count)
			for i := range count {
				title := fmt.Sprintf("Obs title %03d", i)
				id, err := s.AddObservation(AddObservationParams{
					SessionID: "scale-s1",
					Type:      "pattern",
					Title:     title,
					Content:   fmt.Sprintf("What: Action %03d\nWhy: %s\nWhere: internal/p%02d/file.go\nLearned: Takeaway %03d", i, strings.Repeat("filler ", 40), i%10, i),
					Project:   "proj",
					Scope:     "project",
				})
				if err != nil {
					t.Fatalf("AddObservation %d: %v", i, err)
				}
				if i%10 == 0 {
					_ = s.PinObservation(id)
				}
				idByTitle[title] = id
			}

			for _, compact := range []bool{false, true} {
				for _, older := range []bool{false, true} {
					for _, maxBytes := range []int{50, 200, 500, 1024, 16384} {
						out, err := s.FormatContextWithOptions("proj", "project", ContextOptions{
							MaxBytes:     maxBytes,
							Compact:      compact,
							OlderHistory: older,
							Sessions:     -1,
							Prompts:      -1,
						})
						if err != nil {
							t.Fatalf("count=%d compact=%v older=%v maxBytes=%d err=%v", count, compact, older, maxBytes, err)
						}
						if len(out) > maxBytes {
							t.Fatalf("count=%d compact=%v older=%v maxBytes=%d exceeded: %d bytes", count, compact, older, maxBytes, len(out))
						}
						if !utf8.ValidString(out) {
							t.Fatalf("invalid UTF-8 at count=%d maxBytes=%d", count, maxBytes)
						}
						if maxBytes == 16384 {
							for _, line := range strings.Split(out, "\n") {
								if m := bulletIDRe.FindStringSubmatch(line); m != nil {
									gotID, _ := strconv.ParseInt(m[2], 10, 64)
									if want, ok := idByTitle[m[1]]; ok && gotID != want {
										t.Fatalf("ID mismatch for %q: got #%d want #%d", m[1], gotID, want)
									}
								}
							}
						}
					}
				}
			}

			if count > 0 {
				comp, err := s.FormatCompactionContext(context.Background(), "scale-s1")
				if err != nil {
					t.Fatalf("FormatCompactionContext count=%d: %v", count, err)
				}
				if !strings.Contains(comp, "(#") {
					t.Fatalf("FormatCompactionContext missing (#<id>) for count=%d:\n%s", count, comp)
				}
			}
		}
	})
}

func TestStore_SignalPreviewAndDirectIDs_ConcurrentRace(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("race-s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	baseID, err := s.AddObservation(AddObservationParams{
		SessionID: "race-s1",
		Type:      "pattern",
		Title:     "Concurrent signal seed",
		TopicKey:  "race/seed",
		Content:   "What: Initial seed\nWhy: " + strings.Repeat("why ", 80) + "\nWhere: internal/store/store.go\nLearned: Initial takeaway term go",
		Project:   "proj",
		Scope:     "project",
	})
	if err != nil {
		t.Fatalf("AddObservation seed: %v", err)
	}

	var wg sync.WaitGroup
	ctx := context.Background()
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 20 {
				switch (worker + i) % 5 {
				case 0:
					_, _ = s.SearchPreviewsContext(ctx, "race/seed", SearchOptions{Project: "proj", Limit: 5})
				case 1:
					_, _ = s.SearchPreviewsContext(ctx, "Concurrent", SearchOptions{Project: "proj", Limit: 5})
				case 2:
					_, _ = s.SearchPreviewsContext(ctx, "go", SearchOptions{Project: "proj", Limit: 5})
				case 3:
					_, _ = s.FormatContextWithOptions("proj", "project", ContextOptions{Compact: i%2 == 0, Sessions: -1, Prompts: -1})
				case 4:
					if worker%2 == 0 {
						updated := fmt.Sprintf("What: Update %d-%d\nWhy: %s\nWhere: internal/store/store.go\nLearned: Updated %d", worker, i, strings.Repeat("w ", 60), i)
						_, _ = s.UpdateObservation(baseID, UpdateObservationParams{Content: &updated})
					} else {
						_, _ = s.FormatCompactionContext(ctx, "race-s1")
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestBuildSignalPreview_RandomizedPropertyStress(t *testing.T) {
	rng := rand.New(rand.NewSource(20261227))
	tokens := []string{
		"What: ", "Why: ", "Where: ", "Learned: ", "Qué: ", "Por qué: ", "Dónde: ", "Aprendido: ",
		"Gotchas: ", "Learnings: ", "## Goal\n", "## Next Steps\n", "## Accomplished\n",
		"**What**: ", "**Learned:** ", "`code` ", "```go\n", "```\n", "\r\n", "\n", "---\n",
		"🚀", "日本語", "İstanbul", "e\u0301", "internal/a/b.go ", "normal prose word ", "None", "; ", " | ",
	}
	caps := []int{-1, 0, 1, 3, 12, 60, 300}

	for iter := range 500 {
		nTok := 5 + rng.Intn(35)
		var b strings.Builder
		for range nTok {
			b.WriteString(tokens[rng.Intn(len(tokens))])
		}
		// Inject non-nested private secrets in half the iterations.
		expectNoSecret := false
		if iter%2 == 0 {
			expectNoSecret = true
			if iter%4 == 0 {
				b.WriteString(" <private>SECRET_FUZZ_TOKEN</private> tail")
			} else {
				b.WriteString(" <PRIVATE>SECRET_FUZZ_TOKEN unclosed")
			}
		}
		in := b.String()
		for _, capRunes := range caps {
			got1 := BuildSignalPreview(in, capRunes)
			got2 := BuildSignalPreview(in, capRunes)
			if got1 != got2 {
				t.Fatalf("iter=%d cap=%d non-deterministic: %q vs %q", iter, capRunes, got1, got2)
			}
			assertPreviewInvariants(t, got1, capRunes)
			if expectNoSecret && strings.Contains(got1, "SECRET_FUZZ_TOKEN") {
				t.Fatalf("iter=%d cap=%d leaked SECRET_FUZZ_TOKEN in %q", iter, capRunes, got1)
			}
		}
	}
}
