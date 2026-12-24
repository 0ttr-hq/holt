package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/mcp"
	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/tenant"
)

const (
	// Version identifies this Holt release.
	Version = "1.0.0"

	defaultHost = "127.0.0.1"
	defaultPort = 8790
)

func defaultDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".memory-service", "memory.db")
	}
	return filepath.Join(home, ".memory-service", "memory.db")
}

func defaultTenantsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".memory-service", "tenants")
	}
	return filepath.Join(home, ".memory-service", "tenants")
}

func envOrDefault(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "t", "yes":
		return true
	case "0", "false", "f", "no":
		return false
	default:
		return fallback
	}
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

func resolveToken(flagToken string) (string, error) {
	if tok := strings.TrimSpace(flagToken); tok != "" {
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv("MEMORY_SERVICE_TOKEN")); tok != "" {
		return tok, nil
	}
	if tokenFile := strings.TrimSpace(os.Getenv("MEMORY_SERVICE_TOKEN_FILE")); tokenFile != "" {
		raw, err := os.ReadFile(mcp.ExpandHome(tokenFile))
		if err != nil {
			return "", fmt.Errorf("read MEMORY_SERVICE_TOKEN_FILE: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

func resolveAdminToken(flagToken string) (string, error) {
	if tok := strings.TrimSpace(flagToken); tok != "" {
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv("HOLT_ADMIN_TOKEN")); tok != "" {
		return tok, nil
	}
	if tokenFile := strings.TrimSpace(os.Getenv("HOLT_ADMIN_TOKEN_FILE")); tokenFile != "" {
		raw, err := os.ReadFile(mcp.ExpandHome(tokenFile))
		if err != nil {
			return "", fmt.Errorf("read HOLT_ADMIN_TOKEN_FILE: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  holt [serve] [flags]         Run the HTTP memory server")
	fmt.Fprintln(w, "  holt mcp [flags]             Run the MCP JSON-RPC 2.0 stdio server")
	fmt.Fprintln(w, "  holt distill [flags]         Run nightly memory consolidation")
	fmt.Fprintln(w, "  holt tenant <cmd> [flags]    Manage multi-tenant registry and API keys")
	fmt.Fprintln(w, "  holt version                 Print version information")
}

func printTenantUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  holt tenant create [flags]       Create a tenant and initial API key")
	fmt.Fprintln(w, "  holt tenant list [flags]         List all tenants")
	fmt.Fprintln(w, "  holt tenant key-create [flags]   Create a new API key for a tenant")
	fmt.Fprintln(w, "  holt tenant key-revoke [flags]   Revoke an existing tenant API key")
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
	case "tenant":
		return runTenant(args[1:], stdout, stderr)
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

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	host := fs.String("host", envOrDefault("MEMORY_SERVICE_HOST", defaultHost), "Bind host")
	port := fs.Int("port", envIntOrDefault("MEMORY_SERVICE_PORT", defaultPort), "Bind port")
	dbPath := fs.String("db", envOrDefault("MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path or :memory:")
	ollamaURL := fs.String("ollama-url", envOrDefault("OLLAMA_EMBED_URL", embed.DefaultOllamaURL), "Ollama embed endpoint URL (empty disables embeddings)")
	embedModel := fs.String("embed-model", envOrDefault("OLLAMA_EMBED_MODEL", embed.DefaultEmbedModel), "Ollama embedding model name")
	embedTimeout := fs.Float64("embed-timeout", envFloatOrDefault("OLLAMA_EMBED_TIMEOUT", embed.DefaultEmbedTimeout.Seconds()), "Ollama request timeout in seconds")
	tokenFlag := fs.String("token", os.Getenv("MEMORY_SERVICE_TOKEN"), "Bearer auth token")
	webhookURL := fs.String("webhook-url", envOrDefault("MEMORY_SERVICE_WEBHOOK_URL", ""), "Webhook URL for memory create/update/delete events (empty disables webhooks)")

	multiTenant := fs.Bool("multi-tenant", envBoolOrDefault("HOLT_MULTI_TENANT", false), "Enable multi-tenant mode")
	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", defaultTenantsDir()), "Directory for multi-tenant registry and per-tenant databases")
	adminTokenFlag := fs.String("admin-token", os.Getenv("HOLT_ADMIN_TOKEN"), "Admin bearer token for /admin/tenants routes in multi-tenant mode")
	defaultRPM := fs.Int("default-rpm", envIntOrDefault("HOLT_DEFAULT_RPM", tenant.DefaultRateLimitRPM), "Default per-tenant rate limit in requests per minute")
	defaultBurst := fs.Int("default-burst", envIntOrDefault("HOLT_DEFAULT_BURST", tenant.DefaultRateLimitBurst), "Default per-tenant rate limit burst capacity")
	defaultMaxMemories := fs.Int("default-max-memories", envIntOrDefault("HOLT_DEFAULT_MAX_MEMORIES", tenant.DefaultMaxMemories), "Default per-tenant max memories quota (0 = unlimited)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	timeoutDur := time.Duration(*embedTimeout * float64(time.Second))
	if timeoutDur <= 0 {
		timeoutDur = embed.DefaultEmbedTimeout
	}
	embedder := embed.NewOllamaEmbedder(*ollamaURL, *embedModel, timeoutDur)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var (
		handler *api.Server
		closer  func() error
		logArgs []any
	)

	if *multiTenant {
		adminToken, err := resolveAdminToken(*adminTokenFlag)
		if err != nil {
			logger.Error("failed to resolve admin token", "err", err)
			return 1
		}
		resolvedTenantsDir := mcp.ExpandHome(strings.TrimSpace(*tenantsDir))
		mgr, err := tenant.Open(tenant.Config{
			TenantsDir:         resolvedTenantsDir,
			Embedder:           embedder,
			DefaultMaxMemories: *defaultMaxMemories,
			DefaultUnlimited:   *defaultMaxMemories == 0,
			DefaultRPM:         *defaultRPM,
			DefaultBurst:       *defaultBurst,
		})
		if err != nil {
			logger.Error("failed to open tenant manager", "tenants_dir", resolvedTenantsDir, "err", err)
			return 1
		}
		mgr.StartCleanup(ctx, 1*time.Hour, logger)
		handler = api.NewMultiTenantServer(mgr, adminToken, logger, api.WithWebhookURL(*webhookURL))
		closer = mgr.Close
		logArgs = []any{
			"mode", "multi-tenant",
			"tenants_dir", resolvedTenantsDir,
			"embeddings", strings.TrimSpace(*ollamaURL) != "",
			"webhook", strings.TrimSpace(*webhookURL) != "",
		}
	} else {
		token, err := resolveToken(*tokenFlag)
		if err != nil {
			logger.Error("failed to resolve auth token", "err", err)
			return 1
		}
		resolvedDB := mcp.ExpandHome(strings.TrimSpace(*dbPath))
		st, err := store.Open(resolvedDB, embedder)
		if err != nil {
			logger.Error("failed to open sqlite store", "db", resolvedDB, "err", err)
			return 1
		}
		st.StartCleanup(ctx, 1*time.Hour, logger)
		handler = api.NewServer(st, token, logger, api.WithWebhookURL(*webhookURL))
		closer = st.Close
		logArgs = []any{
			"db", resolvedDB,
			"embeddings", strings.TrimSpace(*ollamaURL) != "",
			"webhook", strings.TrimSpace(*webhookURL) != "",
		}
	}

	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		fields := append([]any{"addr", addr}, logArgs...)
		logger.Info("holt server listening", fields...)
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
	if err := closer(); err != nil {
		logger.Error("storage close error", "err", err)
	}

	if serveErr != nil {
		return 1
	}
	return 0
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	envCfg := mcp.ConfigFromEnv()

	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	baseURL := fs.String("url", envCfg.BaseURL, "Holt HTTP service URL")
	token := fs.String("token", envCfg.Token, "Bearer auth token")
	tokenFile := fs.String("token-file", envCfg.TokenFile, "Path to file containing bearer auth token")
	allowWrite := fs.Bool("allow-write", envCfg.AllowWrite, "Enable memory_add write tool")
	harness := fs.String("harness", envCfg.Harness, "Caller name sent in X-Holt-Caller and source_harness")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfg := mcp.Config{
		BaseURL:    *baseURL,
		Token:      *token,
		TokenFile:  *tokenFile,
		AllowWrite: *allowWrite,
		Harness:    *harness,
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

func runTenant(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printTenantUsage(stdout)
		if len(args) == 0 {
			return 2
		}
		return 0
	}

	switch args[0] {
	case "create":
		return runTenantCreate(args[1:], stdout, stderr)
	case "list":
		return runTenantList(args[1:], stdout, stderr)
	case "key-create":
		return runTenantKeyCreate(args[1:], stdout, stderr)
	case "key-revoke":
		return runTenantKeyRevoke(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown tenant subcommand: %s\n\n", args[0])
		printTenantUsage(stderr)
		return 2
	}
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func runTenantCreate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant create", flag.ContinueOnError)
	fs.SetOutput(stderr)

	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", defaultTenantsDir()), "Tenants directory")
	id := fs.String("id", "", "Tenant ID (^[a-z0-9][a-z0-9_-]{0,62}$)")
	name := fs.String("name", "", "Display name (defaults to tenant ID)")
	plan := fs.String("plan", "free", "Plan name")
	maxMemories := fs.Int("max-memories", tenant.DefaultMaxMemories, "Max memories quota (0 = unlimited)")
	rpm := fs.Int("rpm", tenant.DefaultRateLimitRPM, "Rate limit requests per minute")
	burst := fs.Int("burst", tenant.DefaultRateLimitBurst, "Rate limit burst capacity")
	keyName := fs.String("key-name", "default", "Initial API key name")
	jsonOut := fs.Bool("json", false, "Output as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	tenantID := strings.TrimSpace(*id)
	if tenantID == "" && fs.NArg() > 0 {
		tenantID = strings.TrimSpace(fs.Arg(0))
	}
	if tenantID == "" {
		fmt.Fprintln(stderr, "holt tenant create error: --id is required")
		return 2
	}

	mgr, err := tenant.Open(tenant.Config{
		TenantsDir: mcp.ExpandHome(strings.TrimSpace(*tenantsDir)),
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant create error: %v\n", err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	t, err := mgr.CreateTenant(tenant.CreateTenantInput{
		ID:             tenantID,
		Name:           *name,
		Plan:           *plan,
		MaxMemories:    maxMemories,
		RateLimitRPM:   rpm,
		RateLimitBurst: burst,
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant create error: %v\n", err)
		return 1
	}

	key, err := mgr.CreateAPIKey(t.ID, *keyName)
	if err != nil {
		_ = mgr.DeleteTenant(t.ID)
		fmt.Fprintf(stderr, "holt tenant create error: %v\n", err)
		return 1
	}

	if *jsonOut {
		if err := writeIndentedJSON(stdout, map[string]any{
			"tenant":  t,
			"api_key": key,
		}); err != nil {
			fmt.Fprintf(stderr, "holt tenant create error: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Created tenant %q (%s)\n", t.ID, t.Name)
	fmt.Fprintf(stdout, "  Plan:         %s\n", t.Plan)
	fmt.Fprintf(stdout, "  Max memories: %d\n", t.MaxMemories)
	fmt.Fprintf(stdout, "  Rate limit:   %d rpm (burst %d)\n", t.RateLimitRPM, t.RateLimitBurst)
	fmt.Fprintf(stdout, "  API Key ID:   %s\n", key.ID)
	fmt.Fprintf(stdout, "  API Key:      %s\n", key.Key)
	fmt.Fprintln(stdout, "Store this API key securely; it will not be shown again.")
	return 0
}

func runTenantList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", defaultTenantsDir()), "Tenants directory")
	jsonOut := fs.Bool("json", false, "Output as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr, err := tenant.Open(tenant.Config{
		TenantsDir: mcp.ExpandHome(strings.TrimSpace(*tenantsDir)),
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant list error: %v\n", err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	tenants, err := mgr.ListTenants()
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant list error: %v\n", err)
		return 1
	}

	if *jsonOut {
		if err := writeIndentedJSON(stdout, map[string]any{
			"count":   len(tenants),
			"tenants": tenants,
		}); err != nil {
			fmt.Fprintf(stderr, "holt tenant list error: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(tenants) == 0 {
		fmt.Fprintln(stdout, "No tenants found.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tPLAN\tMAX_MEMORIES\tRPM\tBURST\tDISABLED")
	for _, t := range tenants {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%t\n",
			t.ID, t.Name, t.Plan, t.MaxMemories, t.RateLimitRPM, t.RateLimitBurst, t.Disabled)
	}
	_ = tw.Flush()
	return 0
}

func runTenantKeyCreate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant key-create", flag.ContinueOnError)
	fs.SetOutput(stderr)

	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", defaultTenantsDir()), "Tenants directory")
	tenantFlag := fs.String("tenant", "", "Tenant ID")
	name := fs.String("name", "default", "API key name")
	jsonOut := fs.Bool("json", false, "Output as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	tenantID := strings.TrimSpace(*tenantFlag)
	if tenantID == "" && fs.NArg() > 0 {
		tenantID = strings.TrimSpace(fs.Arg(0))
	}
	if tenantID == "" {
		fmt.Fprintln(stderr, "holt tenant key-create error: --tenant is required")
		return 2
	}

	mgr, err := tenant.Open(tenant.Config{
		TenantsDir: mcp.ExpandHome(strings.TrimSpace(*tenantsDir)),
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant key-create error: %v\n", err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	key, err := mgr.CreateAPIKey(tenantID, *name)
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant key-create error: %v\n", err)
		return 1
	}

	if *jsonOut {
		if err := writeIndentedJSON(stdout, key); err != nil {
			fmt.Fprintf(stderr, "holt tenant key-create error: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Created API key for tenant %q\n", key.TenantID)
	fmt.Fprintf(stdout, "  Key ID:  %s\n", key.ID)
	fmt.Fprintf(stdout, "  Name:    %s\n", key.Name)
	fmt.Fprintf(stdout, "  Prefix:  %s\n", key.KeyPrefix)
	fmt.Fprintf(stdout, "  API Key: %s\n", key.Key)
	fmt.Fprintln(stdout, "Store this API key securely; it will not be shown again.")
	return 0
}

func runTenantKeyRevoke(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tenant key-revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)

	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", defaultTenantsDir()), "Tenants directory")
	tenantFlag := fs.String("tenant", "", "Tenant ID")
	keyIDFlag := fs.String("key-id", "", "API key ID to revoke")
	jsonOut := fs.Bool("json", false, "Output as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	tenantID := strings.TrimSpace(*tenantFlag)
	keyID := strings.TrimSpace(*keyIDFlag)
	posArgs := fs.Args()
	if tenantID == "" && len(posArgs) > 0 {
		tenantID = strings.TrimSpace(posArgs[0])
		posArgs = posArgs[1:]
	}
	if keyID == "" && len(posArgs) > 0 {
		keyID = strings.TrimSpace(posArgs[0])
	}
	if tenantID == "" || keyID == "" {
		fmt.Fprintln(stderr, "holt tenant key-revoke error: --tenant and --key-id are required")
		return 2
	}

	mgr, err := tenant.Open(tenant.Config{
		TenantsDir: mcp.ExpandHome(strings.TrimSpace(*tenantsDir)),
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt tenant key-revoke error: %v\n", err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	if err := mgr.RevokeAPIKey(tenantID, keyID); err != nil {
		fmt.Fprintf(stderr, "holt tenant key-revoke error: %v\n", err)
		return 1
	}

	if *jsonOut {
		if err := writeIndentedJSON(stdout, map[string]any{
			"revoked":   true,
			"tenant_id": tenantID,
			"id":        keyID,
		}); err != nil {
			fmt.Fprintf(stderr, "holt tenant key-revoke error: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Revoked API key %q for tenant %q\n", keyID, tenantID)
	return 0
}

type tenantDistillResult struct {
	TenantID string          `json:"tenant_id"`
	Summary  distill.Summary `json:"summary"`
}

func runDistill(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("distill", flag.ContinueOnError)
	fs.SetOutput(stderr)

	ollamaURL := fs.String("ollama-url", envOrDefault("OLLAMA_URL", distill.DefaultOllamaBaseURL), "Ollama base URL (empty disables LLM consolidation and re-embedding)")
	model := fs.String("model", envOrDefault("HOLT_DISTILL_MODEL", distill.DefaultModel), "Ollama LLM model name")
	embedModel := fs.String("embed-model", envOrDefault("OLLAMA_EMBED_MODEL", embed.DefaultEmbedModel), "Ollama embedding model name")
	dryRun := fs.Bool("dry-run", false, "Preview consolidation changes without modifying the database")
	dbPath := fs.String("db", envOrDefault("MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path or :memory:")
	tokenFlag := fs.String("token", os.Getenv("MEMORY_SERVICE_TOKEN"), "Bearer auth token")
	format := fs.String("format", "text", "Output format: text or json")
	jsonOut := fs.Bool("json", false, "Output summary as JSON (shorthand for --format json)")
	bucket := fs.String("bucket", "", "Optional bucket filter (personal or team)")
	dedupThreshold := fs.Float64("dedup-threshold", distill.DefaultDedupThreshold, "Cosine similarity threshold for near-duplicate merging")
	staleDays := fs.Int("stale-days", distill.DefaultStaleDays, "Days without access before decaying access_count")
	decayFactor := fs.Float64("decay-factor", distill.DefaultDecayFactor, "Multiplicative decay factor for stale access_count")
	pruneThreshold := fs.Float64("prune-threshold", distill.DefaultPruneThreshold, "Minimum relevance score to keep a memory (0 disables pruning)")
	llmTimeout := fs.Float64("llm-timeout", distill.DefaultLLMTimeout.Seconds(), "Ollama LLM request timeout in seconds")
	embedTimeout := fs.Float64("embed-timeout", envFloatOrDefault("OLLAMA_EMBED_TIMEOUT", embed.DefaultEmbedTimeout.Seconds()), "Ollama embed timeout in seconds")

	tenantsDir := fs.String("tenants-dir", envOrDefault("HOLT_TENANTS_DIR", ""), "Tenants directory for multi-tenant distillation")
	tenantIDFlag := fs.String("tenant", "", "Single tenant ID to distill")
	allTenants := fs.Bool("all-tenants", false, "Distill all enabled tenants in --tenants-dir")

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
		fmt.Fprintf(stderr, "holt distill error: invalid format %q (expected text or json)\n", outFormat)
		return 2
	}

	bucketClean := strings.TrimSpace(*bucket)
	if bucketClean != "" && !store.IsValidBucket(bucketClean) {
		fmt.Fprintf(stderr, "holt distill error: bucket must be 'personal' or 'team'\n")
		return 2
	}

	tenantID := strings.TrimSpace(*tenantIDFlag)
	if tenantID != "" && *allTenants {
		fmt.Fprintln(stderr, "holt distill error: --tenant and --all-tenants are mutually exclusive")
		return 2
	}

	if _, err := resolveToken(*tokenFlag); err != nil {
		fmt.Fprintf(stderr, "holt distill error: failed to resolve token: %v\n", err)
		return 1
	}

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

	cfg := distill.Config{
		DedupThreshold: *dedupThreshold,
		StaleDays:      *staleDays,
		DecayFactor:    *decayFactor,
		PruneThreshold: *pruneThreshold,
		DryRun:         *dryRun,
		Bucket:         bucketClean,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if tenantID != "" || *allTenants {
		dir := strings.TrimSpace(*tenantsDir)
		if dir == "" {
			dir = defaultTenantsDir()
		}
		mgr, err := tenant.Open(tenant.Config{
			TenantsDir: mcp.ExpandHome(dir),
			Embedder:   embedder,
		})
		if err != nil {
			fmt.Fprintf(stderr, "holt distill error: failed to open tenant manager: %v\n", err)
			return 1
		}
		defer func() { _ = mgr.Close() }()

		if tenantID != "" {
			if _, err := mgr.GetTenant(tenantID); err != nil {
				fmt.Fprintf(stderr, "holt distill error: %v\n", err)
				return 1
			}
			st, err := mgr.GetStore(tenantID)
			if err != nil {
				fmt.Fprintf(stderr, "holt distill error: open tenant store: %v\n", err)
				return 1
			}
			d := distill.NewDistiller(st, llmClient, cfg)
			summary, err := d.Run(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "holt distill error: %v\n", err)
				return 1
			}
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

		tenants, err := mgr.ListTenants()
		if err != nil {
			fmt.Fprintf(stderr, "holt distill error: list tenants: %v\n", err)
			return 1
		}

		results := make([]tenantDistillResult, 0, len(tenants))
		for _, t := range tenants {
			if t.Disabled {
				continue
			}
			st, err := mgr.GetStore(t.ID)
			if err != nil {
				fmt.Fprintf(stderr, "holt distill error: open tenant store %q: %v\n", t.ID, err)
				return 1
			}
			d := distill.NewDistiller(st, llmClient, cfg)
			summary, err := d.Run(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "holt distill error: distill tenant %q: %v\n", t.ID, err)
				return 1
			}
			results = append(results, tenantDistillResult{
				TenantID: t.ID,
				Summary:  summary,
			})
		}

		if outFormat == "json" {
			if err := writeIndentedJSON(stdout, map[string]any{"tenants": results}); err != nil {
				fmt.Fprintf(stderr, "holt distill error: encode json summary: %v\n", err)
				return 1
			}
			return 0
		}

		if len(results) == 0 {
			fmt.Fprintln(stdout, "No enabled tenants found.")
			return 0
		}
		for i, res := range results {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			fmt.Fprintf(stdout, "=== Tenant: %s ===\n", res.TenantID)
			res.Summary.FormatText(stdout)
		}
		return 0
	}

	resolvedDB := mcp.ExpandHome(strings.TrimSpace(*dbPath))
	st, err := store.Open(resolvedDB, embedder)
	if err != nil {
		fmt.Fprintf(stderr, "holt distill error: failed to open sqlite store: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	d := distill.NewDistiller(st, llmClient, cfg)
	summary, err := d.Run(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "holt distill error: %v\n", err)
		return 1
	}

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

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
