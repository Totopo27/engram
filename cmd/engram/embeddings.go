package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/embed"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const defaultWorkerBatchTimeout = 10 * time.Second

var newEmbedderFromEnv = func() (embed.Embedder, bool) {
	cfg, ok := embed.ConfigFromEnv()
	if !ok {
		return nil, false
	}
	return embed.NewHTTPClient(cfg), true
}

func attachEnvEmbedder(s *store.Store) {
	if s == nil {
		return
	}
	if e, ok := newEmbedderFromEnv(); ok {
		s.SetEmbedder(e)
		if cfg, ok := embed.ConfigFromEnv(); ok && cfg.HasMinScore {
			s.SetVectorMinScore(cfg.MinScore, true)
		}
	}
}

// tryStartEmbeddingWorker starts the background embedding worker when an embedder
// is attached and ENGRAM_EMBEDDING_ASYNC is not explicitly disabled ("0"/"false"/"off"/"no").
// Returns nil when disabled (zero goroutines).
func tryStartEmbeddingWorker(ctx context.Context, s *store.Store) func() {
	if s == nil || s.Embedder() == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ENGRAM_EMBEDDING_ASYNC"))) {
	case "0", "false", "off", "no":
		return nil
	}
	workerEmbedder := s.Embedder()
	if hc, ok := workerEmbedder.(*embed.HTTPClient); ok {
		timeout := defaultWorkerBatchTimeout
		if cfg, ok := embed.ConfigFromEnv(); ok && cfg.Timeout > timeout {
			timeout = cfg.Timeout
		}
		workerEmbedder = hc.WithTimeout(timeout)
	}
	w := store.NewEmbeddingWorker(s, workerEmbedder, store.DefaultEmbeddingWorkerConfig())
	w.Start(ctx)
	return w.Stop
}

func printEmbeddingsUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage:
  engram embeddings backfill [--project PROJECT | --all] [--batch-size N]

Options:
  --project PROJECT  Backfill only active observations in PROJECT (default: current project)
  --all              Backfill active observations across every project
  --batch-size N     Batch size per HTTP embedding call (default: 64, max: 256)
  --help, -h         Show this help

Environment:
  ENGRAM_EMBEDDING_URL         OpenAI-compatible POST /v1/embeddings endpoint (required)
  ENGRAM_EMBEDDING_MODEL       Embedding model identifier (required)
  ENGRAM_EMBEDDING_TIMEOUT_MS  HTTP timeout per request in ms (default: 300)
  ENGRAM_EMBEDDING_API_KEY     Optional Bearer token
  ENGRAM_EMBEDDING_ASYNC       Background embedding worker in serve/mcp (default: enabled when URL+model set; 0/false disables)
  ENGRAM_EMBEDDING_MIN_SCORE   Optional fixed minimum cosine in [-1, 1] overriding self-calibrated abstention`)
}

func cmdEmbeddings(cfg store.Config) {
	if err := runEmbeddingsCommand(cfg, os.Args[2:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		exitFunc(1)
	}
}

func runEmbeddingsCommand(cfg store.Config, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printEmbeddingsUsage(stdout)
		return nil
	}
	if args[0] != "backfill" {
		return fmt.Errorf("unknown embeddings subcommand %q (expected: backfill)", args[0])
	}

	var project string
	allProjects := false
	batchSize := 64

	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--help" || arg == "-h":
			printEmbeddingsUsage(stdout)
			return nil
		case arg == "--all":
			allProjects = true
		case arg == "--project":
			val, err := requiredProjectValue(args, i)
			if err != nil {
				return err
			}
			project = val
			i++
		case strings.HasPrefix(arg, "--project="):
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--project="))
			if val == "" || strings.HasPrefix(val, "-") {
				return fmt.Errorf("--project requires a non-empty value")
			}
			project = val
		case arg == "--batch-size":
			if i+1 >= len(args) {
				return fmt.Errorf("--batch-size requires a positive integer")
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				return fmt.Errorf("--batch-size must be a positive integer")
			}
			batchSize = n
			i++
		case strings.HasPrefix(arg, "--batch-size="):
			n, err := strconv.Atoi(strings.TrimPrefix(arg, "--batch-size="))
			if err != nil || n <= 0 {
				return fmt.Errorf("--batch-size must be a positive integer")
			}
			batchSize = n
		default:
			return fmt.Errorf("unknown flag %q for embeddings backfill", arg)
		}
	}

	if allProjects && strings.TrimSpace(project) != "" {
		return fmt.Errorf("--all and --project cannot be used together")
	}

	embedder, ok := newEmbedderFromEnv()
	if !ok {
		return fmt.Errorf("ENGRAM_EMBEDDING_URL and ENGRAM_EMBEDDING_MODEL must be set to backfill embeddings")
	}

	s, err := storeNew(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	resolvedProject := ""
	if !allProjects {
		resolvedProject, err = resolveCLIProjectScope(s, project, false, true)
		if err != nil {
			return err
		}
	}

	res, err := s.BackfillEmbeddings(context.Background(), embedder, store.BackfillOptions{
		Project:   resolvedProject,
		BatchSize: batchSize,
	})
	if err != nil {
		return err
	}

	scopeLabel := "all projects"
	if resolvedProject != "" {
		scopeLabel = fmt.Sprintf("project %q", resolvedProject)
	}
	_, _ = fmt.Fprintf(stdout, "embeddings backfill (%s, model=%s, dims=%d): scanned=%d embedded=%d skipped=%d\n",
		scopeLabel, res.Model, res.Dims, res.Scanned, res.Embedded, res.Skipped)
	_ = stderr
	return nil
}
