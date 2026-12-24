// Command holt-webhook-bridge receives Holt webhook events over HTTP and posts
// formatted status messages to a Fluxer channel using its Discord-compatible API.
//
// This file is self-contained (Go standard library only) and can be built
// directly with: go build -o holt-webhook-bridge webhook_bridge.go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultHost      = "127.0.0.1"
	defaultPort      = 8793
	defaultFluxerURL = "https://chat.example.com"
	defaultChannelID = "example-channel-id"
	defaultTimeout   = 10 * time.Second

	maxRequestBodyBytes  int64 = 1 << 20 // 1 MiB
	maxResponseBodyBytes int64 = 4096
	maxMessageRunes            = 2000 // Discord-compatible message length limit
	userAgent                  = "holt-webhook-bridge/1.0"
)

// WebhookEvent is the JSON payload emitted by Holt's --webhook-url notifier.
type WebhookEvent struct {
	Event     string `json:"event"`
	MemoryID  string `json:"memory_id"`
	Title     string `json:"title"`
	Bucket    string `json:"bucket"`
	Timestamp string `json:"timestamp"`
}

// FluxerClient posts formatted messages to a Fluxer channel endpoint.
type FluxerClient struct {
	messagesURL string
	token       string
	httpClient  *http.Client
}

// NewFluxerClient builds a FluxerClient targeting the channel's messages endpoint.
func NewFluxerClient(baseURL, channelID, token string, timeout time.Duration) (*FluxerClient, error) {
	messagesURL, err := buildMessagesURL(baseURL, channelID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("FLUXER_BOT_TOKEN is required")
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &FluxerClient{
		messagesURL: messagesURL,
		token:       strings.TrimSpace(token),
		httpClient:  &http.Client{Timeout: timeout},
	}, nil
}

func buildMessagesURL(baseURL, channelID string) (string, error) {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		return "", errors.New("fluxer URL must not be empty")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid fluxer URL: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("invalid fluxer URL %q: expected http or https URL with host", base)
	}
	ch := strings.TrimSpace(channelID)
	if ch == "" || !isASCIIAlphaNumDashUnderscore(ch) {
		return "", fmt.Errorf("invalid channel ID %q", channelID)
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/api/v1/channels/" + url.PathEscape(ch) + "/messages"
	return parsed.String(), nil
}

func isASCIIAlphaNumDashUnderscore(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// PostMessage sends a plain message payload to Fluxer using Bearer authentication.
func (c *FluxerClient) PostMessage(ctx context.Context, content string) error {
	payload, err := json.Marshal(struct {
		Content string `json:"content"`
	}{
		Content: content,
	})
	if err != nil {
		return fmt.Errorf("marshal fluxer payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messagesURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build fluxer request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send fluxer request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := collapseWhitespace(string(body))
		if detail != "" {
			detail = truncateRunes(detail, 240)
			return fmt.Errorf("fluxer returned HTTP %d: %s", resp.StatusCode, detail)
		}
		return fmt.Errorf("fluxer returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// Server handles incoming Holt webhook requests and forwards them to Fluxer.
type Server struct {
	fluxer    *FluxerClient
	channelID string
	logger    *slog.Logger
}

// NewServer creates a new webhook bridge HTTP handler.
func NewServer(fluxer *FluxerClient, channelID string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{
		fluxer:    fluxer,
		channelID: channelID,
		logger:    logger,
	}
}

// ServeHTTP routes webhook and health check requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}

	switch path {
	case "/healthz":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "ok",
			"channel_id": s.channelID,
		})

	case "/", "/webhook":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleWebhook(w, r)

	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer r.Body.Close()

	dec := json.NewDecoder(r.Body)
	var ev WebhookEvent
	if err := dec.Decode(&ev); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unexpected trailing data in JSON payload"})
		return
	}

	message, err := formatEvent(ev)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if err := s.fluxer.PostMessage(r.Context(), message); err != nil {
		s.logger.Error("failed to forward webhook event to fluxer",
			"event", strings.ToLower(strings.TrimSpace(ev.Event)),
			"memory_id", strings.TrimSpace(ev.MemoryID),
			"err", err,
		)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to deliver message to fluxer"})
		return
	}

	s.logger.Info("forwarded webhook event to fluxer",
		"event", strings.ToLower(strings.TrimSpace(ev.Event)),
		"memory_id", strings.TrimSpace(ev.MemoryID),
		"bucket", strings.TrimSpace(ev.Bucket),
	)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func formatEvent(ev WebhookEvent) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(ev.Event))
	var emoji, label string
	switch kind {
	case "create":
		emoji, label = "📝", "Created memory"
	case "update":
		emoji, label = "✏️", "Updated memory"
	case "delete":
		emoji, label = "🗑️", "Deleted memory"
	default:
		if kind == "" {
			return "", errors.New("missing required field: event")
		}
		return "", fmt.Errorf("unsupported event %q: expected create, update, or delete", kind)
	}

	bucket := collapseWhitespace(ev.Bucket)
	title := collapseWhitespace(ev.Title)
	memoryID := collapseWhitespace(ev.MemoryID)
	timestamp := collapseWhitespace(ev.Timestamp)

	header := fmt.Sprintf("%s **%s**", emoji, label)
	if bucket != "" {
		header += fmt.Sprintf(" · `%s`", sanitizeCodeSpan(bucket))
	}

	lines := []string{header}
	if title != "" {
		lines = append(lines, "Title: "+title)
	} else if kind != "delete" {
		lines = append(lines, "Title: (untitled)")
	}

	var meta []string
	if memoryID != "" {
		meta = append(meta, fmt.Sprintf("ID: `%s`", sanitizeCodeSpan(memoryID)))
	}
	if timestamp != "" {
		meta = append(meta, timestamp)
	}
	if len(meta) > 0 {
		lines = append(lines, strings.Join(meta, " · "))
	}

	return truncateRunes(strings.Join(lines, "\n"), maxMessageRunes), nil
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func sanitizeCodeSpan(s string) string {
	return strings.ReplaceAll(s, "`", "'")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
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

func resolveToken(envToken, envTokenFile string) (string, error) {
	if tok := strings.TrimSpace(envToken); tok != "" {
		return tok, nil
	}
	if file := strings.TrimSpace(envTokenFile); file != "" {
		raw, err := os.ReadFile(expandHome(file))
		if err != nil {
			return "", fmt.Errorf("read FLUXER_BOT_TOKEN_FILE: %w", err)
		}
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok, nil
		}
		return "", errors.New("FLUXER_BOT_TOKEN_FILE is empty")
	}
	return "", errors.New("FLUXER_BOT_TOKEN (or FLUXER_BOT_TOKEN_FILE) is required")
}

func run(args []string, stderr io.Writer) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	fs := flag.NewFlagSet("holt-webhook-bridge", flag.ContinueOnError)
	fs.SetOutput(stderr)

	host := fs.String("host", envOrDefault("BRIDGE_HOST", defaultHost), "Bind host")
	port := fs.Int("port", envIntOrDefault("BRIDGE_PORT", defaultPort), "Bind port")
	fluxerURL := fs.String("fluxer-url", envOrDefault("FLUXER_URL", defaultFluxerURL), "Fluxer base URL")
	channelID := fs.String("channel-id", envOrDefault("FLUXER_CHANNEL_ID", defaultChannelID), "Fluxer target channel ID")
	timeoutSec := fs.Float64("timeout", envFloatOrDefault("FLUXER_TIMEOUT", defaultTimeout.Seconds()), "Fluxer HTTP request timeout in seconds")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *port < 1 || *port > 65535 {
		logger.Error("invalid bind port", "port", *port)
		return 2
	}

	token, err := resolveToken(os.Getenv("FLUXER_BOT_TOKEN"), os.Getenv("FLUXER_BOT_TOKEN_FILE"))
	if err != nil {
		logger.Error("failed to resolve fluxer bot token", "err", err)
		return 1
	}

	clientTimeout := time.Duration(*timeoutSec * float64(time.Second))
	if clientTimeout <= 0 {
		clientTimeout = defaultTimeout
	}

	fluxer, err := NewFluxerClient(*fluxerURL, *channelID, token, clientTimeout)
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		return 2
	}

	handler := NewServer(fluxer, strings.TrimSpace(*channelID), logger)
	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      clientTimeout + 10*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("holt webhook bridge listening",
			"addr", addr,
			"channel_id", strings.TrimSpace(*channelID),
			"fluxer_url", strings.TrimSpace(*fluxerURL),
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

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "err", err)
	}
	if serveErr != nil {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}
