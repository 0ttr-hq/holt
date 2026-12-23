package main

import (
	"context"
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
	"time"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/mcp"
	"github.com/0ttr-hq/holt/internal/store"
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

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  holt [serve] [flags]   Run the HTTP memory server")
	fmt.Fprintln(w, "  holt mcp [flags]       Run the MCP JSON-RPC 2.0 stdio server")
	fmt.Fprintln(w, "  holt version           Print version information")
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

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	token, err := resolveToken(*tokenFlag)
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

	handler := api.NewServer(st, token, logger)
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
		logger.Info("holt server listening", "addr", addr, "db", resolvedDB, "embeddings", strings.TrimSpace(*ollamaURL) != "")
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
	if err := st.Close(); err != nil {
		logger.Error("store close error", "err", err)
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

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
