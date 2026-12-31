package store

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"unicode/utf8"
)

func TestLab_IncludeSources_ParaphraseRescue(t *testing.T) {
	s := newSearchSourcesTestStore(t)
	const targetProject = "lab-target"
	const distractorProject = "lab-distractor"

	scenarios := []struct {
		id     string
		query  string
		prompt string
		obsT   string
		obsC   string
	}{
		{"en01", "--force-with-lease", "Rebase branch and push safely with --force-with-lease flag", "Safe branch push", "Prefer guarded history rewrites on feature branches"},
		{"en02", "ERR_POOL_4012", "Database died with ERR_POOL_4012 after burst traffic", "Connection exhaustion", "Add bounded idle pool and circuit breaker after spikes"},
		{"en03", "ENGRAM_SYNC_TTL", "Raise ENGRAM_SYNC_TTL to prevent premature expiry", "Replication window", "Extend sync expiration threshold during flaky networks"},
		{"en04", "pg_stat_statements", "Enable pg_stat_statements extension to profile slow queries", "Slow query audit", "Turn on database profiling metrics before indexing"},
		{"en05", "X-Idempotency-Key", "Require X-Idempotency-Key header on payment POST calls", "Duplicate charge prevention", "Clients send unique request tokens on billing mutations"},
		{"en06", "--no-verify", "Never skip pre-commit checks using --no-verify in CI", "Hook enforcement", "Keep git verification active across automated pipelines"},
		{"en07", "sqlite_busy_timeout", "Bump sqlite_busy_timeout to 5000ms for WAL writers", "Write lock contention", "Give concurrent embedded writers five seconds before failing"},
		{"en08", "HMAC-SHA256", "Sign webhook payloads with HMAC-SHA256 digest header", "Webhook authenticity", "Verify incoming event signatures before processing"},
		{"en09", "MAX_RETRY_BACKOFF_MS", "Cap MAX_RETRY_BACKOFF_MS so workers never sleep forever", "Bounded retry delay", "Limit exponential waiting intervals for background jobs"},
		{"en10", "oom_score_adj", "Adjust oom_score_adj so the sidecar survives pressure", "Memory pressure survival", "Lower container eviction priority for helper daemons"},
		{"es01", "--modo-estricto", "Activar --modo-estricto al validar contratos OpenAPI", "Validación rigurosa", "Rechazar campos desconocidos en esquemas de API"},
		{"es02", "ERR_FACTURA_883", "Falló timbrado con ERR_FACTURA_883 por certificado vencido", "Problema de facturación", "Renovar llaves digitales cuando rechace el proveedor fiscal"},
		{"es03", "PUERTO_GRPC_9443", "Mover servicio interno a PUERTO_GRPC_9443 detrás del proxy", "Reubicación de red", "Separar tráfico RPC interno del balanceador público"},
		{"es04", "cabecera-origen", "Revisar cabecera-origen antes de aceptar peticiones CORS", "Control de acceso web", "Validar dominios permitidos en solicitudes de navegador"},
		{"es05", "reintento_exponencial", "Aplicar reintento_exponencial ante cortes de red breves", "Tolerancia a fallos", "Espaciar llamadas repetidas cuando la conexión parpadea"},
		{"es06", "clave_idempotencia", "Guardar clave_idempotencia en tabla transaccional única", "Prevención de duplicados", "Evitar cobros repetidos usando identificador único por orden"},
		{"es07", "VACUUM_ANALYZE", "Programar VACUUM_ANALYZE cada domingo de madrugada", "Mantenimiento semanal", "Reclamar tuplas muertas y refrescar estadísticas del planificador"},
		{"es08", "limite_cuota_diaria", "Configurar limite_cuota_diaria por inquilino en la pasarela", "Protección de recursos", "Restringir volumen máximo de solicitudes por cliente"},
		{"es09", "traza_distribuida", "Propagar traza_distribuida en colas asíncronas de Kafka", "Observabilidad completa", "Conectar eventos de mensajería con el identificador raíz"},
		{"es10", "cierre_ordenado", "Esperar cierre_ordenado durante treinta segundos en Kubernetes", "Apagado sin pérdida", "Drenar peticiones activas antes de terminar el contenedor"},
	}

	for i, sc := range scenarios {
		sid := fmt.Sprintf("lab-sess-%02d", i)
		if err := s.CreateSession(sid, targetProject, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: sid,
			Project:   targetProject,
			Type:      "decision",
			Title:     sc.obsT,
			Content:   sc.obsC,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddPrompt(AddPromptParams{
			SessionID: sid,
			Project:   targetProject,
			Content:   sc.prompt,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 10 cross-project distractors sharing exact literal tokens from scenarios[0..9].
	for i := 0; i < 10; i++ {
		sid := fmt.Sprintf("lab-dist-%02d", i)
		if err := s.CreateSession(sid, distractorProject, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddPrompt(AddPromptParams{
			SessionID: sid,
			Project:   distractorProject,
			Content:   "Distractor prompt mentioning " + scenarios[i].query,
		}); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	obsHits := 0
	rescueHits := 0
	crossProjectLeaks := 0
	previewChars := make([]int, 0, len(scenarios))

	for _, sc := range scenarios {
		hits, err := s.SearchPreviewsContext(ctx, sc.query, SearchOptions{
			Project: targetProject,
			Limit:   10,
		})
		if err != nil {
			t.Fatalf("%s SearchPreviewsContext: %v", sc.id, err)
		}
		if len(hits) > 0 {
			obsHits++
		}
		obsIDs := make([]int64, 0, len(hits))
		for _, h := range hits {
			obsIDs = append(obsIDs, h.ID)
		}
		sources, err := s.SearchSourcePromptsContext(ctx, sc.query, obsIDs, SourcePromptOptions{
			Project: targetProject,
		})
		if err != nil {
			t.Fatalf("%s SearchSourcePromptsContext: %v", sc.id, err)
		}
		matched := false
		for _, sp := range sources {
			if sp.Project != targetProject {
				crossProjectLeaks++
			}
			previewChars = append(previewChars, utf8.RuneCountInString(sp.Preview))
			if sp.MatchKind == "direct" && sp.Project == targetProject {
				matched = true
			}
		}
		if matched {
			rescueHits++
		} else {
			t.Errorf("scenario %s (%q) was not rescued; sources=%+v", sc.id, sc.query, sources)
		}
	}

	sort.Ints(previewChars)
	medianChars := 0
	if len(previewChars) > 0 {
		medianChars = previewChars[len(previewChars)/2]
	}
	t.Logf("LAB_INCLUDE_SOURCES scenarios=%d obs_only_recall=%d/%d (%.4f) include_sources_recall=%d/%d (%.4f) cross_project_leaks=%d median_preview_chars=%d est_tokens=%.1f",
		len(scenarios),
		obsHits, len(scenarios), float64(obsHits)/float64(len(scenarios)),
		rescueHits, len(scenarios), float64(rescueHits)/float64(len(scenarios)),
		crossProjectLeaks, medianChars, float64(medianChars)/4.0,
	)

	if obsHits != 0 {
		t.Errorf("obs_only_recall = %d, want 0 (paraphrased observations must not contain literal tokens)", obsHits)
	}
	if rescueHits != len(scenarios) {
		t.Errorf("include_sources_recall = %d/%d, want full rescue", rescueHits, len(scenarios))
	}
	if crossProjectLeaks != 0 {
		t.Errorf("cross_project_leaks = %d, want 0", crossProjectLeaks)
	}
}

func seedSourceBenchStore(b *testing.B) *Store {
	b.Helper()
	s, err := New(Config{
		DataDir:              b.TempDir(),
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
	})
	if err != nil {
		b.Fatalf("store.New: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		sid := fmt.Sprintf("bench-sess-%03d", i)
		if _, err := tx.Exec(`INSERT INTO sessions (id, project, directory) VALUES (?, 'benchproj', '')`, sid); err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
	}
	for i := 0; i < 1000; i++ {
		sid := fmt.Sprintf("bench-sess-%03d", i%100)
		obsSync := fmt.Sprintf("bench-obs-sync-%04d", i)
		obsContent := fmt.Sprintf("Architecture decision %d covering latency budgets and caching policy.", i)
		if i%20 == 0 {
			obsContent += " latencybudget hitmarker"
		}
		if _, err := tx.Exec(
			`INSERT INTO observations (sync_id, session_id, type, title, content, project, scope) VALUES (?, ?, 'decision', ?, ?, 'benchproj', 'project')`,
			obsSync, sid, fmt.Sprintf("Bench Obs %d", i), obsContent,
		); err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
		promptSync := fmt.Sprintf("bench-prompt-sync-%04d", i)
		promptContent := fmt.Sprintf("Raw user prompt %d discussing implementation details and rollout safety.", i)
		if i%200 == 0 {
			promptContent += " ONLY_IN_PROMPT_TOKEN_99"
		}
		if _, err := tx.Exec(
			`INSERT INTO user_prompts (sync_id, session_id, content, project) VALUES (?, ?, ?, 'benchproj')`,
			promptSync, sid, promptContent,
		); err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return s
}

func BenchmarkSearchPreviews_WithSources(b *testing.B) {
	s := seedSourceBenchStore(b)
	ctx := context.Background()

	b.Run("sources_false", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := s.SearchPreviewsContext(ctx, "latencybudget hitmarker", SearchOptions{Project: "benchproj", Limit: 10})
			if err != nil || len(hits) == 0 {
				b.Fatalf("unexpected result len=%d err=%v", len(hits), err)
			}
		}
	})

	b.Run("sources_true_with_obs_hits", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := s.SearchPreviewsContext(ctx, "latencybudget hitmarker", SearchOptions{Project: "benchproj", Limit: 10})
			if err != nil || len(hits) == 0 {
				b.Fatalf("unexpected hits len=%d err=%v", len(hits), err)
			}
			obsIDs := make([]int64, len(hits))
			for j, h := range hits {
				obsIDs[j] = h.ID
			}
			sources, err := s.SearchSourcePromptsContext(ctx, "latencybudget hitmarker", obsIDs, SourcePromptOptions{Project: "benchproj"})
			if err != nil || len(sources) == 0 {
				b.Fatalf("unexpected sources len=%d err=%v", len(sources), err)
			}
		}
	})

	b.Run("sources_true_zero_obs_rescue", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := s.SearchPreviewsContext(ctx, "ONLY_IN_PROMPT_TOKEN_99", SearchOptions{Project: "benchproj", Limit: 10})
			if err != nil || len(hits) != 0 {
				b.Fatalf("unexpected hits len=%d err=%v", len(hits), err)
			}
			sources, err := s.SearchSourcePromptsContext(ctx, "ONLY_IN_PROMPT_TOKEN_99", nil, SourcePromptOptions{Project: "benchproj"})
			if err != nil || len(sources) == 0 {
				b.Fatalf("unexpected rescued sources len=%d err=%v", len(sources), err)
			}
		}
	})
}
