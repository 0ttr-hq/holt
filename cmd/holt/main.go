package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	"github.com/0ttr-hq/holt/internal/store"
)

const (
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

func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, path[2:])
		}
	}
	return path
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
		raw, err := os.ReadFile(expandHome(tokenFile))
		if err != nil {
			return "", fmt.Errorf("read MEMORY_SERVICE_TOKEN_FILE: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	host := flag.String("host", envOrDefault("MEMORY_SERVICE_HOST", defaultHost), "Bind host")
	port := flag.Int("port", envIntOrDefault("MEMORY_SERVICE_PORT", defaultPort), "Bind port")
	dbPath := flag.String("db", envOrDefault("MEMORY_SERVICE_DB", defaultDBPath()), "SQLite database path or :memory:")
	ollamaURL := flag.String("ollama-url", envOrDefault("OLLAMA_EMBED_URL", embed.DefaultOllamaURL), "Ollama embed endpoint URL (empty disables embeddings)")
	embedModel := flag.String("embed-model", envOrDefault("OLLAMA_EMBED_MODEL", embed.DefaultEmbedModel), "Ollama embedding model name")
	embedTimeout := flag.Float64("embed-timeout", envFloatOrDefault("OLLAMA_EMBED_TIMEOUT", embed.DefaultEmbedTimeout.Seconds()), "Ollama request timeout in seconds")
	tokenFlag := flag.String("token", os.Getenv("MEMORY_SERVICE_TOKEN"), "Bearer auth token")
	flag.Parse()

	token, err := resolveToken(*tokenFlag)
	if err != nil {
		logger.Error("failed to resolve auth token", "err", err)
		os.Exit(1)
	}

	resolvedDB := expandHome(strings.TrimSpace(*dbPath))
	timeoutDur := time.Duration(*embedTimeout * float64(time.Second))
	if timeoutDur <= 0 {
		timeoutDur = embed.DefaultEmbedTimeout
	}

	embedder := embed.NewOllamaEmbedder(*ollamaURL, *embedModel, timeoutDur)
	st, err := store.Open(resolvedDB, embedder)
	if err != nil {
		logger.Error("failed to open sqlite store", "db", resolvedDB, "err", err)
		os.Exit(1)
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

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "err", err)
	}
	if err := st.Close(); err != nil {
		logger.Error("store close error", "err", err)
	}

	if serveErr != nil {
		os.Exit(1)
	}
}
