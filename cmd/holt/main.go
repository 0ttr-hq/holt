package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/cloud"
	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/envutil"
	"github.com/0ttr-hq/holt/internal/feedback"
	"github.com/0ttr-hq/holt/internal/mcp"
	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
)

// Version identifies this Holt release. Overridden at link time via -ldflags.
var Version = "1.0.0"

const (
	defaultHost = "127.0.0.1"
	defaultPort = 8790
)

var loginBrowserOpener cloud.BrowserOpener

func defaultDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".memory-service", "memory.db")
	}
	return filepath.Join(home, ".memory-service", "memory.db")
}

func envOrDefault(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return fallback
}

func envIntOrDefault(key string, fallback int) int {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil {
		return fallback
	}
	return n
}

func envFloatOrDefault(key string, fallback float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil {
		return fallback
	}
	return f
}

func envBoolOrDefault(key string, fallback bool) bool {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "1" || strings.EqualFold(trimmed, "true") {
		return true
	}
	if trimmed == "0" || strings.EqualFold(trimmed, "false") {
		return false
	}
	return fallback
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(val))
	if err != nil {
		return fallback
	}
	return d
}

func parseProfileHourlyLimits(raw string) (map[string]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	out := make(map[string]int, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, fmt.Errorf("empty entry in profile hourly limits %q", raw)
		}
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("invalid entry %q (expected profile=limit)", entry)
		}
		profile := strings.ToLower(strings.TrimSpace(key))
		if profile == "" {
			return nil, fmt.Errorf("empty profile name in entry %q", entry)
		}
		limit, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || limit < 0 {
			return nil, fmt.Errorf("invalid limit for profile %q in entry %q (expected non-negative integer)", profile, entry)
		}
		out[profile] = limit
	}
	return out, nil
}

func resolveToken(flagToken string, env *envutil.Reader) (string, error) {
	if tok := strings.TrimSpace(flagToken); tok != "" {
		return tok, nil
	}
	if env == nil {
		env = envutil.NewReader(nil)
	}
	if tok := env.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", ""); tok != "" {
		return tok, nil
	}
	if tokenFile := env.NonBlank("HOLT_TOKEN_FILE", "MEMORY_SERVICE_TOKEN_FILE", ""); tokenFile != "" {
		raw, err := os.ReadFile(mcp.ExpandHome(tokenFile))
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  holt [serve] [flags]               Run the HTTP memory server")
	fmt.Fprintln(w, "  holt mcp [flags]                   Run the MCP JSON-RPC 2.0 stdio server")
	fmt.Fprintln(w, "  holt distill [flags]               Run nightly memory consolidation")
	fmt.Fprintln(w, "  holt login [flags]                 Authenticate with Holt Cloud via browser callback or token")
	fmt.Fprintln(w, "  holt sync [flags]                  Upload local SQLite memories to Holt Cloud and verify parity")
	fmt.Fprintln(w, "  holt telemetry [status|show|reset] Inspect or reset opt-in local telemetry")
	fmt.Fprintln(w, "  holt feedback [flags]              Generate a pre-filled GitHub issue URL and diagnostic report")
	fmt.Fprintln(w, "  holt version                       Print version information")
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runServe(args, stderr)
	}

	switch args[0] {
	case "serve":
		return runServe(args[1:], stderr)
	case "mcp":
		return runMCP(args[1:], stdin, stdout, stderr)
	case "distill":
		return runDistill(args[1:], stdout, stderr)
	case "login":
		return runLogin(args[1:], stdout, stderr)
	case "sync":
		return runSync(args[1:], stdout, stderr)
	case "telemetry":
		return runTelemetry(args[1:], stdout, stderr)
	case "feedback":
		return runFeedback(args[1:], stdout, stderr)
	case "version":
		fmt.Fprintf(stdout, "holt %s\n", Version)
		return 0
	case "help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand: %s\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func runServe(args []string, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	env := envutil.NewBufferedReader()

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultDedupMode := strings.TrimSpace(os.Getenv("HOLT_DEDUP_MODE"))
	if defaultDedupMode == "" {
		defaultDedupMode = store.DefaultDedupMode
	}

	host := fs.String("host", env.NonBlank("HOLT_HOST", "MEMORY_SERVICE_HOST", defaultHost), "Bind host")
	port := fs.Int("port", env.Int("HOLT_PORT", "MEMORY_SERVICE_PORT", defaultPort), "Bind port")
	dbPath := fs.String("db", env.NonBlank("HOLT_DB", "MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path or :memory:")
	ollamaURL := fs.String("ollama-url", env.String("HOLT_EMBED_URL", "OLLAMA_EMBED_URL", embed.DefaultOllamaURL), "Ollama embed endpoint URL (empty disables embeddings)")
	embedModel := fs.String("embed-model", env.NonBlank("HOLT_EMBED_MODEL", "OLLAMA_EMBED_MODEL", embed.DefaultEmbedModel), "Ollama embedding model name")
	embedTimeout := fs.Float64("embed-timeout", env.Float64("HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT", embed.DefaultEmbedTimeout.Seconds()), "Ollama request timeout in seconds")
	tokenFlag := fs.String("token", env.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", ""), "Bearer auth token")
	webhookURL := fs.String("webhook-url", env.NonBlank("HOLT_WEBHOOK_URL", "MEMORY_SERVICE_WEBHOOK_URL", ""), "Webhook URL for memory create/update/delete events (empty disables webhooks)")
	rrfK := fs.Int("rrf-k", envIntOrDefault("HOLT_RRF_K", store.DefaultRRFK), "Reciprocal Rank Fusion smoothing constant k (must be > 0)")
	recencyHalfLifeDays := fs.Float64("recency-half-life-days", envFloatOrDefault("HOLT_RECENCY_HALF_LIFE_DAYS", store.DefaultRecencyHalfLifeDays), "Temporal recency decay half-life in days (0 disables)")
	downrankWeight := fs.Float64("downrank-weight", envFloatOrDefault("HOLT_DOWNRANK_WEIGHT", store.DefaultDownrankWeight), "Domain-scoped downrank score multiplier per signal (must be strictly between 0 and 1)")
	dedupThreshold := fs.Float64("dedup-threshold", envFloatOrDefault("HOLT_DEDUP_THRESHOLD", store.DefaultDedupThreshold), "Cosine similarity threshold for passive deduplication on write (0 disables, range 0..1)")
	dedupMode := fs.String("dedup-mode", defaultDedupMode, "Passive deduplication mode on write: merge or link")
	requireProvenance := fs.Bool("require-provenance", envBoolOrDefault("HOLT_REQUIRE_PROVENANCE", false), "Require source_ref and author_profile provenance metadata on writes")
	writeHourlyLimit := fs.Int("write-hourly-limit", envIntOrDefault("HOLT_WRITE_HOURLY_LIMIT", 0), "Default max POST /memories writes per agent profile per hour (0 disables)")
	writeProfileHourlyLimits := fs.String("write-profile-hourly-limits", envOrDefault("HOLT_WRITE_PROFILE_HOURLY_LIMITS", ""), "Comma-separated profile=limit hourly write overrides (e.g. planner=100,curator=60)")
	writeBurstLimit := fs.Int("write-burst-limit", envIntOrDefault("HOLT_WRITE_BURST_LIMIT", 0), "Max POST /memories writes per agent profile per burst window (0 disables)")
	writeBurstWindow := fs.Duration("write-burst-window", envDurationOrDefault("HOLT_WRITE_BURST_WINDOW", time.Minute), "Sliding window duration for burst write rate limiting (e.g. 1m, 30s)")
	telemetryEnabled := fs.Bool("telemetry", telemetry.IsEnabled(false), "Enable opt-in local-only usage telemetry (disabled by default; overridden by DO_NOT_TRACK=1)")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	env.Flush(logger)

	if *rrfK <= 0 {
		fmt.Fprintln(stderr, "holt serve error: --rrf-k / HOLT_RRF_K must be a positive integer")
		return 2
	}
	if *recencyHalfLifeDays < 0 || math.IsNaN(*recencyHalfLifeDays) || math.IsInf(*recencyHalfLifeDays, 0) {
		fmt.Fprintln(stderr, "holt serve error: --recency-half-life-days / HOLT_RECENCY_HALF_LIFE_DAYS must be a non-negative number")
		return 2
	}
	if *downrankWeight <= 0 || *downrankWeight >= 1 || math.IsNaN(*downrankWeight) || math.IsInf(*downrankWeight, 0) {
		fmt.Fprintln(stderr, "holt serve error: --downrank-weight / HOLT_DOWNRANK_WEIGHT must be a finite number strictly between 0 and 1")
		return 2
	}
	if *dedupThreshold < 0 || *dedupThreshold > 1 || math.IsNaN(*dedupThreshold) || math.IsInf(*dedupThreshold, 0) {
		fmt.Fprintln(stderr, "holt serve error: --dedup-threshold / HOLT_DEDUP_THRESHOLD must be a finite number between 0 and 1")
		return 2
	}
	normalizedDedupMode := strings.ToLower(strings.TrimSpace(*dedupMode))
	if normalizedDedupMode != store.DedupModeMerge && normalizedDedupMode != store.DedupModeLink {
		fmt.Fprintln(stderr, "holt serve error: --dedup-mode / HOLT_DEDUP_MODE must be 'merge' or 'link'")
		return 2
	}
	if *writeHourlyLimit < 0 {
		fmt.Fprintln(stderr, "holt serve error: --write-hourly-limit / HOLT_WRITE_HOURLY_LIMIT must be a non-negative integer")
		return 2
	}
	if *writeBurstLimit < 0 {
		fmt.Fprintln(stderr, "holt serve error: --write-burst-limit / HOLT_WRITE_BURST_LIMIT must be a non-negative integer")
		return 2
	}
	if *writeBurstWindow <= 0 {
		fmt.Fprintln(stderr, "holt serve error: --write-burst-window / HOLT_WRITE_BURST_WINDOW must be a positive duration")
		return 2
	}
	profileHourlyLimits, err := parseProfileHourlyLimits(*writeProfileHourlyLimits)
	if err != nil {
		fmt.Fprintf(stderr, "holt serve error: --write-profile-hourly-limits / HOLT_WRITE_PROFILE_HOURLY_LIMITS: %v\n", err)
		return 2
	}

	token, err := resolveToken(*tokenFlag, env)
	if err != nil {
		logger.Error("failed to resolve auth token", "err", err)
		return 1
	}

	resolvedDB := mcp.ExpandHome(strings.TrimSpace(*dbPath))
	timeoutDur := time.Duration(*embedTimeout * float64(time.Second))
	if timeoutDur <= 0 {
		timeoutDur = embed.DefaultEmbedTimeout
	}

	embedder := embed.NewOllamaEmbedder(*ollamaURL, *embedModel, timeoutDur)
	st, err := store.Open(resolvedDB, embedder)
	if err != nil {
		logger.Error("failed to open sqlite store", "db", resolvedDB, "err", err)
		return 1
	}
	st.SetRRFK(*rrfK)
	st.SetRecencyHalfLifeDays(*recencyHalfLifeDays)
	st.SetDownrankWeight(*downrankWeight)
	st.SetDedupThreshold(*dedupThreshold)
	st.SetDedupMode(normalizedDedupMode)
	st.SetRequireProvenance(*requireProvenance)

	telRec := telemetry.New(telemetry.Config{
		Enabled:     *telemetryEnabled,
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})
	telRec.RecordBestEffort(telemetry.EventCmdServe)

	handler := api.NewServer(st, token, logger,
		api.WithWebhookURL(*webhookURL),
		api.WithTelemetry(telRec.RecordBestEffort),
		api.WithWriteRateLimit(api.WriteRateLimitConfig{
			HourlyLimit:         *writeHourlyLimit,
			ProfileHourlyLimits: profileHourlyLimits,
			BurstLimit:          *writeBurstLimit,
			BurstWindow:         *writeBurstWindow,
		}),
	)
	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st.StartCleanup(ctx, 1*time.Hour, logger)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("holt server listening",
			"addr", addr,
			"db", resolvedDB,
			"embeddings", strings.TrimSpace(*ollamaURL) != "",
			"webhook", strings.TrimSpace(*webhookURL) != "",
			"rrf_k", *rrfK,
			"recency_half_life_days", *recencyHalfLifeDays,
			"downrank_weight", *downrankWeight,
			"dedup_threshold", *dedupThreshold,
			"dedup_mode", normalizedDedupMode,
			"require_provenance", *requireProvenance,
			"write_hourly_limit", *writeHourlyLimit,
			"write_burst_limit", *writeBurstLimit,
			"write_burst_window", writeBurstWindow.String(),
			"write_profile_hourly_limits", len(profileHourlyLimits),
			"telemetry", telRec.Enabled(),
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case serveErr = <-errCh:
		if serveErr != nil {
			logger.Error("http server exited unexpectedly", "err", serveErr)
		}
	}

	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "err", err)
	}
	if err := handler.WaitWebhooks(shutdownCtx); err != nil {
		logger.Warn("timed out waiting for in-flight webhooks", "err", err)
	}
	if err := st.Close(); err != nil {
		logger.Error("store close error", "err", err)
	}

	if serveErr != nil {
		return 1
	}
	return 0
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	env := envutil.NewBufferedReader()
	envCfg := mcp.ConfigFromEnvWithReader(env)

	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	baseURL := fs.String("url", envCfg.BaseURL, "Holt HTTP service URL")
	token := fs.String("token", envCfg.Token, "Bearer auth token")
	tokenFile := fs.String("token-file", envCfg.TokenFile, "Path to file containing bearer auth token")
	allowWrite := fs.Bool("allow-write", envCfg.AllowWrite, "Enable memory_add and memory_downrank write tools")
	harness := fs.String("harness", envCfg.Harness, "Caller name sent in X-Holt-Caller and source_harness")
	profile := fs.String("profile", envCfg.Profile, "Default profile sent in X-Holt-Profile for namespace isolation")
	telemetryEnabled := fs.Bool("telemetry", telemetry.IsEnabled(false), "Enable opt-in local-only usage telemetry (disabled by default; overridden by DO_NOT_TRACK=1)")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	env.Flush(logger)

	telRec := telemetry.New(telemetry.Config{
		Enabled:     *telemetryEnabled,
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})
	telRec.RecordBestEffort(telemetry.EventCmdMCP)

	cfg := mcp.Config{
		BaseURL:    *baseURL,
		Token:      *token,
		TokenFile:  *tokenFile,
		AllowWrite: *allowWrite,
		Harness:    *harness,
		Profile:    *profile,
		Telemetry:  telRec.RecordBestEffort,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := mcp.NewServer(cfg)
	if err := srv.Serve(ctx, stdin, stdout); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "holt mcp error: %v\n", err)
		return 1
	}
	return 0
}

func runDistill(args []string, stdout, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	env := envutil.NewBufferedReader()

	fs := flag.NewFlagSet("distill", flag.ContinueOnError)
	fs.SetOutput(stderr)

	ollamaURL := fs.String("ollama-url", env.String("HOLT_OLLAMA_URL", "OLLAMA_URL", distill.DefaultOllamaBaseURL), "Ollama base URL (empty disables LLM consolidation and re-embedding)")
	model := fs.String("model", envOrDefault("HOLT_DISTILL_MODEL", distill.DefaultModel), "Ollama LLM model name")
	embedModel := fs.String("embed-model", env.NonBlank("HOLT_EMBED_MODEL", "OLLAMA_EMBED_MODEL", embed.DefaultEmbedModel), "Ollama embedding model name")
	dryRun := fs.Bool("dry-run", false, "Preview consolidation changes without modifying the database")
	dbPath := fs.String("db", env.NonBlank("HOLT_DB", "MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path or :memory:")
	tokenFlag := fs.String("token", env.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", ""), "Bearer auth token")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output summary as JSON (shorthand for --format json)")
	bucket := fs.String("bucket", "", "Optional bucket filter (personal or team)")
	dedupThreshold := fs.Float64("dedup-threshold", distill.DefaultDedupThreshold, "Cosine similarity threshold for near-duplicate merging")
	staleDays := fs.Int("stale-days", distill.DefaultStaleDays, "Days without access before decaying access_count")
	decayFactor := fs.Float64("decay-factor", distill.DefaultDecayFactor, "Multiplicative decay factor for stale access_count")
	pruneThreshold := fs.Float64("prune-threshold", distill.DefaultPruneThreshold, "Minimum relevance score to keep a memory (0 disables pruning)")
	archiveInactiveDays := fs.Int("archive-inactive-days", store.DefaultArchiveInactiveDays, "Days of inactivity before soft-archiving memories (<0 disables archival)")
	llmTimeout := fs.Float64("llm-timeout", distill.DefaultLLMTimeout.Seconds(), "Ollama LLM request timeout in seconds")
	embedTimeout := fs.Float64("embed-timeout", env.Float64("HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT", embed.DefaultEmbedTimeout.Seconds()), "Ollama embed timeout in seconds")
	telemetryEnabled := fs.Bool("telemetry", telemetry.IsEnabled(false), "Enable opt-in local-only usage telemetry (disabled by default; overridden by DO_NOT_TRACK=1)")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	env.Flush(logger)

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	if outFormat != "text" && outFormat != "json" {
		fmt.Fprintf(stderr, "holt distill error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}

	bucketClean := strings.TrimSpace(*bucket)
	if bucketClean != "" && !store.IsValidBucket(bucketClean) {
		fmt.Fprintf(stderr, "holt distill error: bucket must be 'personal' or 'team'\n")
		return 2
	}

	if _, err := resolveToken(*tokenFlag, env); err != nil {
		fmt.Fprintf(stderr, "holt distill error: failed to resolve token: %v\n", err)
		return 1
	}

	resolvedDB := mcp.ExpandHome(strings.TrimSpace(*dbPath))
	embedDur := time.Duration(*embedTimeout * float64(time.Second))
	if embedDur <= 0 {
		embedDur = embed.DefaultEmbedTimeout
	}
	llmDur := time.Duration(*llmTimeout * float64(time.Second))
	if llmDur <= 0 {
		llmDur = distill.DefaultLLMTimeout
	}

	var embedder embed.Embedder
	var llmClient distill.LLMClient
	if strings.TrimSpace(*ollamaURL) != "" {
		embedder = embed.NewOllamaEmbedder(distill.EmbedEndpointFromURL(*ollamaURL), *embedModel, embedDur)
		llmClient = distill.NewOllamaClient(*ollamaURL, *model, llmDur)
	}

	st, err := store.Open(resolvedDB, embedder)
	if err != nil {
		fmt.Fprintf(stderr, "holt distill error: failed to open sqlite store: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	cfg := distill.Config{
		DedupThreshold:      *dedupThreshold,
		StaleDays:           *staleDays,
		DecayFactor:         *decayFactor,
		PruneThreshold:      *pruneThreshold,
		ArchiveInactiveDays: *archiveInactiveDays,
		DryRun:              *dryRun,
		Bucket:              bucketClean,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d := distill.NewDistiller(st, llmClient, cfg)
	summary, err := d.Run(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "holt distill error: %v\n", err)
		return 1
	}

	telRec := telemetry.New(telemetry.Config{
		Enabled:     *telemetryEnabled,
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})
	telRec.RecordBestEffort(telemetry.EventCmdDistill)

	if outFormat == "json" {
		if err := summary.FormatJSON(stdout); err != nil {
			fmt.Fprintf(stderr, "holt distill error: encode json summary: %v\n", err)
			return 1
		}
	} else {
		summary.FormatText(stdout)
	}
	return 0
}

func printTelemetryUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  holt telemetry [status] [flags]  Show local telemetry opt-in status and file path")
	fmt.Fprintln(w, "  holt telemetry show [flags]      Display current local telemetry counters")
	fmt.Fprintln(w, "  holt telemetry reset [flags]     Delete the local telemetry file")
}

func runTelemetry(args []string, stdout, stderr io.Writer) int {
	subcmd := "status"
	subArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		subcmd = args[0]
		subArgs = args[1:]
	}

	if subcmd == "help" {
		printTelemetryUsage(stdout)
		return 0
	}
	if subcmd != "status" && subcmd != "show" && subcmd != "reset" {
		fmt.Fprintf(stderr, "holt telemetry error: unknown action %q (expected status, show, or reset)\n\n", subcmd)
		printTelemetryUsage(stderr)
		return 2
	}

	fs := flag.NewFlagSet("telemetry "+subcmd, flag.ContinueOnError)
	fs.SetOutput(stderr)

	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output as JSON (shorthand for --format json)")

	if err := fs.Parse(subArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	if outFormat != "text" && outFormat != "json" {
		fmt.Fprintf(stderr, "holt telemetry error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}

	rec := telemetry.New(telemetry.Config{
		Enabled:     telemetry.IsEnabled(false),
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})

	switch subcmd {
	case "status":
		dnt := telemetry.DoNotTrack()
		envOptIn := telemetry.EnvEnabled()
		enabled := rec.Enabled()
		_, statErr := os.Stat(rec.Path())
		fileExists := statErr == nil

		if outFormat == "json" {
			payload := map[string]any{
				"enabled":       enabled,
				"do_not_track":  dnt,
				"env_opt_in":    envOptIn,
				"file_path":     rec.Path(),
				"file_exists":   fileExists,
				"network_calls": false,
			}
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(payload); err != nil {
				fmt.Fprintf(stderr, "holt telemetry error: encode json: %v\n", err)
				return 1
			}
			return 0
		}

		state := "disabled"
		if enabled {
			state = "enabled"
		}
		fmt.Fprintf(stdout, "Telemetry: %s (local-only, zero network calls)\n", state)
		if dnt {
			fmt.Fprintln(stdout, "DO_NOT_TRACK: active (telemetry is forced disabled)")
		}
		fmt.Fprintf(stdout, "File: %s\n", rec.Path())
		if !enabled {
			fmt.Fprintln(stdout, "Opt-in: set HOLT_TELEMETRY=1 or pass --telemetry (unless DO_NOT_TRACK=1 is set).")
		} else {
			fmt.Fprintln(stdout, "Opt-out: unset HOLT_TELEMETRY or set DO_NOT_TRACK=1.")
		}
		fmt.Fprintln(stdout, "Reset: run 'holt telemetry reset' to delete local counters.")
		return 0

	case "show":
		snap, err := rec.Load()
		if err != nil {
			fmt.Fprintf(stderr, "holt telemetry error: %v\n", err)
			return 1
		}
		if outFormat == "json" {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(snap); err != nil {
				fmt.Fprintf(stderr, "holt telemetry error: encode json: %v\n", err)
				return 1
			}
			return 0
		}

		fmt.Fprintf(stdout, "Telemetry file: %s\n", rec.Path())
		if snap.UpdatedDate != "" {
			fmt.Fprintf(stdout, "Updated date: %s\n", snap.UpdatedDate)
		}
		if len(snap.Counters) == 0 {
			fmt.Fprintln(stdout, "No local telemetry counters recorded.")
			return 0
		}
		keys := make([]string, 0, len(snap.Counters))
		for k := range snap.Counters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintln(stdout, "Counters:")
		for _, k := range keys {
			fmt.Fprintf(stdout, "  %s: %d\n", k, snap.Counters[k])
		}
		return 0

	case "reset":
		if err := rec.Reset(); err != nil {
			fmt.Fprintf(stderr, "holt telemetry error: %v\n", err)
			return 1
		}
		if outFormat == "json" {
			payload := map[string]any{
				"reset":     true,
				"file_path": rec.Path(),
			}
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(payload); err != nil {
				fmt.Fprintf(stderr, "holt telemetry error: encode json: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(stdout, "Local telemetry reset (%s).\n", rec.Path())
		return 0
	}
	return 0
}

func runFeedback(args []string, stdout, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	env := envutil.NewBufferedReader()

	fs := flag.NewFlagSet("feedback", flag.ContinueOnError)
	fs.SetOutput(stderr)

	kind := fs.String("kind", feedback.KindBug, "Feedback kind: bug, feature, or question")
	title := fs.String("title", "", "Optional pre-filled GitHub issue title")
	body := fs.String("body", "", "Optional description or reproduction notes")
	dbPath := fs.String("db", env.NonBlank("HOLT_DB", "MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path checked for existence and size only (never opened or included in output)")
	includeTelemetry := fs.Bool("include-telemetry", false, "Include local telemetry counters (if any exist) in diagnostics")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Optional override for local telemetry JSON file path")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output report as JSON (shorthand for --format json)")
	outPath := fs.String("out", "", "Optional path to write the local Markdown diagnostic report (mode 0600)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	env.Flush(logger)

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	if outFormat != "text" && outFormat != "json" {
		fmt.Fprintf(stderr, "holt feedback error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}

	if _, err := feedback.LabelForKind(*kind); err != nil {
		fmt.Fprintf(stderr, "holt feedback error: %v\n", err)
		return 2
	}

	embedURL := env.String("HOLT_EMBED_URL", "OLLAMA_EMBED_URL", "")
	embeddingsConfigured := strings.TrimSpace(embedURL) != ""
	telEnabled := telemetry.IsEnabled(false)

	report, err := feedback.Build(feedback.Options{
		Kind:                 *kind,
		Title:                *title,
		Body:                 *body,
		DBPath:               *dbPath,
		HoltVersion:          Version,
		EmbeddingsConfigured: embeddingsConfigured,
		TelemetryEnabled:     telEnabled,
		IncludeTelemetry:     *includeTelemetry,
		TelemetryFile:        *telemetryFile,
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt feedback error: %v\n", err)
		return 2
	}

	if trimmedOut := strings.TrimSpace(*outPath); trimmedOut != "" {
		written, err := feedback.WriteReport(trimmedOut, report.ReportMarkdown)
		if err != nil {
			fmt.Fprintf(stderr, "holt feedback error: write local report: %v\n", err)
			return 1
		}
		report.OutputFile = written
	}

	if telEnabled {
		telRec := telemetry.New(telemetry.Config{
			Enabled:     true,
			FilePath:    *telemetryFile,
			HoltVersion: Version,
		})
		telRec.RecordBestEffort(telemetry.EventCmdFeedback)
	}

	if outFormat == "json" {
		if err := report.FormatJSON(stdout); err != nil {
			fmt.Fprintf(stderr, "holt feedback error: encode json: %v\n", err)
			return 1
		}
	} else {
		report.FormatText(stdout)
	}
	return 0
}

func runLogin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultCloudURL := strings.TrimSpace(os.Getenv(cloud.EnvCloudURL))
	if defaultCloudURL == "" {
		defaultCloudURL = cloud.DefaultCloudURL
	}

	cloudURL := fs.String("cloud-url", defaultCloudURL, "Holt Cloud base URL")
	credsFile := fs.String("credentials-file", cloud.ResolveCredentialsPath(""), "Path to local credentials JSON file")
	token := fs.String("token", "", "Optional bearer token for non-interactive or headless authentication")
	noBrowser := fs.Bool("no-browser", false, "Print the login URL without opening a browser")
	timeout := fs.Duration("timeout", cloud.DefaultLoginTimeout, "Maximum time to wait for browser callback")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output as JSON (shorthand for --format json)")
	telemetryEnabled := fs.Bool("telemetry", telemetry.IsEnabled(false), "Enable opt-in local-only usage telemetry (disabled by default; overridden by DO_NOT_TRACK=1)")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	if outFormat != "text" && outFormat != "json" {
		fmt.Fprintf(stderr, "holt login error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "holt login error: --timeout must be a positive duration")
		return 2
	}

	statusWriter := stdout
	if outFormat == "json" {
		statusWriter = stderr
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := cloud.Login(ctx, cloud.LoginOptions{
		CloudURL:        *cloudURL,
		CredentialsFile: *credsFile,
		Token:           *token,
		NoBrowser:       *noBrowser,
		Timeout:         *timeout,
		OpenBrowser:     loginBrowserOpener,
		StatusWriter:    statusWriter,
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt login error: %v\n", err)
		return 1
	}

	telRec := telemetry.New(telemetry.Config{
		Enabled:     *telemetryEnabled,
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})
	telRec.RecordBestEffort(telemetry.EventCmdLogin)

	if outFormat == "json" {
		if err := res.FormatJSON(stdout); err != nil {
			fmt.Fprintf(stderr, "holt login error: encode json: %v\n", err)
			return 1
		}
	} else {
		res.FormatText(stdout)
	}
	return 0
}

func runSync(args []string, stdout, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	env := envutil.NewBufferedReader()

	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", env.NonBlank("HOLT_DB", "MEMORY_SERVICE_DB", defaultDBPath()), "Local SQLite database path")
	cloudURL := fs.String("cloud-url", "", "Holt Cloud base URL (overrides saved credentials)")
	token := fs.String("token", "", "Bearer auth token (overrides saved credentials)")
	credsFile := fs.String("credentials-file", cloud.ResolveCredentialsPath(""), "Path to local credentials JSON file")
	batchSize := fs.Int("batch-size", cloud.DefaultBatchSize, "Memories per upload batch")
	dryRun := fs.Bool("dry-run", false, "Inspect local database and report sync plan without uploading")
	skipVerify := fs.Bool("skip-verify", false, "Skip post-transfer remote FTS5 and vector parity verification")
	timeout := fs.Duration("timeout", cloud.DefaultSyncTimeout, "Overall sync timeout")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output as JSON (shorthand for --format json)")
	telemetryEnabled := fs.Bool("telemetry", telemetry.IsEnabled(false), "Enable opt-in local-only usage telemetry (disabled by default; overridden by DO_NOT_TRACK=1)")
	telemetryFile := fs.String("telemetry-file", telemetry.ResolveFilePath(""), "Path to local telemetry JSON file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	env.Flush(logger)

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	if outFormat != "text" && outFormat != "json" {
		fmt.Fprintf(stderr, "holt sync error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}
	if *batchSize < 1 {
		fmt.Fprintln(stderr, "holt sync error: --batch-size must be a positive integer")
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "holt sync error: --timeout must be a positive duration")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := cloud.Sync(ctx, cloud.SyncOptions{
		DBPath:          *dbPath,
		CloudURL:        *cloudURL,
		Token:           *token,
		CredentialsFile: *credsFile,
		BatchSize:       *batchSize,
		DryRun:          *dryRun,
		SkipVerify:      *skipVerify,
		Timeout:         *timeout,
	})
	if err != nil {
		if qerr, ok := cloud.AsQuotaError(err); ok {
			if outFormat == "json" {
				enc := json.NewEncoder(stdout)
				enc.SetIndent("", "  ")
				enc.SetEscapeHTML(false)
				_ = enc.Encode(map[string]any{
					"error":          qerr.Reason,
					"quota_exceeded": true,
					"quota":          qerr,
					"sync":           res,
				})
			} else {
				fmt.Fprintln(stderr, qerr.FormatThreePart())
			}
			return cloud.ExitCodeQuotaExceeded
		}
		var perr *cloud.ParityError
		if errors.As(err, &perr) && outFormat == "json" {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			enc.SetEscapeHTML(false)
			_ = enc.Encode(map[string]any{
				"error": perr.Error(),
				"sync":  res,
			})
			return 1
		}
		fmt.Fprintf(stderr, "holt sync error: %v\n", err)
		return 1
	}

	telRec := telemetry.New(telemetry.Config{
		Enabled:     *telemetryEnabled,
		FilePath:    *telemetryFile,
		HoltVersion: Version,
	})
	telRec.RecordBestEffort(telemetry.EventCmdSync)

	if outFormat == "json" {
		if err := res.FormatJSON(stdout); err != nil {
			fmt.Fprintf(stderr, "holt sync error: encode json: %v\n", err)
			return 1
		}
	} else {
		res.FormatText(stdout)
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
