package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
	holtsync "github.com/0ttr-hq/holt/internal/sync"
	"github.com/0ttr-hq/holt/internal/telemetry"
)

// MaxBodyBytes limits JSON request bodies to 2 MiB.
const MaxBodyBytes int64 = 2 * 1024 * 1024

// Option configures optional Server behavior.
type Option func(*serverConfig)

type serverConfig struct {
	webhookURL      string
	webhookClient   *http.Client
	telemetryFn     func(event string)
	writeRateLimit  WriteRateLimitConfig
	throttleStatsFn func() ThrottleMetrics
}

// WithWriteRateLimit configures per-profile sliding-window hourly write quotas
// and burst rate limiting for POST /memories.
func WithWriteRateLimit(cfg WriteRateLimitConfig) Option {
	return func(c *serverConfig) {
		c.writeRateLimit = cfg
	}
}

// WithWebhookURL configures an HTTP endpoint that receives POSTed JSON events
// on every memory create, update, or delete.
func WithWebhookURL(url string) Option {
	return func(cfg *serverConfig) {
		cfg.webhookURL = strings.TrimSpace(url)
	}
}

// WithWebhookClient overrides the *http.Client used for webhook deliveries.
func WithWebhookClient(client *http.Client) Option {
	return func(cfg *serverConfig) {
		cfg.webhookClient = client
	}
}

// WithTelemetry configures an optional callback invoked with coarse allowlisted
// event names when API requests succeed. No request body, query, ID, or header
// value is ever passed to fn.
func WithTelemetry(fn func(event string)) Option {
	return func(cfg *serverConfig) {
		cfg.telemetryFn = fn
	}
}

// Server implements Holt's HTTP API.
type Server struct {
	store           *store.Store
	syncMgr         *holtsync.Manager
	authToken       string
	logger          *slog.Logger
	webhooks        *webhookDispatcher
	telemetryFn     func(event string)
	limiter         *WriteLimiter
	latency         *latencyTracker
	throttles       *throttleTracker
	throttleStatsFn func() ThrottleMetrics
}

// NewServer creates a new HTTP API handler backed by st and authToken.
func NewServer(st *store.Store, authToken string, logger *slog.Logger, opts ...Option) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	var cfg serverConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Server{
		store:           st,
		syncMgr:         holtsync.NewManager(st),
		authToken:       authToken,
		logger:          logger,
		webhooks:        newWebhookDispatcher(cfg.webhookURL, cfg.webhookClient, logger),
		telemetryFn:     cfg.telemetryFn,
		limiter:         NewWriteLimiter(cfg.writeRateLimit),
		latency:         newLatencyTracker(defaultLatencyBufferCapacity),
		throttles:       newThrottleTracker(),
		throttleStatsFn: cfg.throttleStatsFn,
	}
}

// ThrottleStats returns a snapshot of in-memory POST /memories throttle counters.
func (s *Server) ThrottleStats() ThrottleStats {
	return s.limiter.Stats()
}

func (s *Server) recordTelemetry(event string) {
	if s.telemetryFn != nil {
		s.telemetryFn(event)
	}
}

// WaitWebhooks blocks until all in-flight webhook deliveries finish or ctx expires.
func (s *Server) WaitWebhooks(ctx context.Context) error {
	return s.webhooks.Wait(ctx)
}

// ServeHTTP dispatches all Holt HTTP routes with consistent JSON error handling.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}

	if path == "/healthz" {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleHealthz(w, r)
		return
	}

	switch path {
	case "/memories":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleUpsertMemory(w, r)
		return

	case "/memories/search":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleSearch(w, r)
		return

	case "/memories/index":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleIndex(w, r)
		return

	case "/memories/batch":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleBatchGet(w, r)
		return

	case "/memories/archive":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleArchiveInactive(w, r)
		return

	case "/analytics":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleAnalytics(w, r)
		return

	case "/metrics":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleMetrics(w, r)
		return

	case "/sync/status":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleSyncStatus(w, r)
		return

	case "/sync/snapshot":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleSyncSnapshot(w, r)
		return

	case "/sync/checkpoint":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if !s.requireAuth(w, r) {
			return
		}
		s.handleSyncCheckpoint(w, r)
		return
	}

	if strings.HasPrefix(path, "/memories/") {
		if !s.requireAuth(w, r) {
			return
		}
		rest := strings.TrimPrefix(path, "/memories/")
		if strings.HasSuffix(rest, "/history") {
			memID := strings.TrimSuffix(rest, "/history")
			if memID == "" || strings.Contains(memID, "/") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid memory id"})
				return
			}
			if r.Method != http.MethodGet {
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
				return
			}
			s.handleHistory(w, r, memID)
			return
		}
		if strings.HasSuffix(rest, "/supersede") {
			memID := strings.TrimSuffix(rest, "/supersede")
			if memID == "" || strings.Contains(memID, "/") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid memory id"})
				return
			}
			if r.Method != http.MethodPost {
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
				return
			}
			s.handleSupersedeMemory(w, r, memID)
			return
		}
		if strings.HasSuffix(rest, "/downrank") {
			memID := strings.TrimSuffix(rest, "/downrank")
			if memID == "" || strings.Contains(memID, "/") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid memory id"})
				return
			}
			switch r.Method {
			case http.MethodPost:
				s.handleDownrankMemory(w, r, memID)
			case http.MethodDelete:
				s.handleClearDownrank(w, r, memID)
			case http.MethodGet:
				s.handleListDownranks(w, r, memID)
			default:
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
			return
		}
		memID := rest
		if memID == "" || strings.Contains(memID, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid memory id"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleGetMemory(w, r, memID)
		case http.MethodDelete:
			s.handleDeleteMemory(w, r, memID)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
		return
	}

	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to encode response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.authToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "MEMORY_SERVICE_TOKEN is not configured",
		})
		return false
	}
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	provided := header[len(prefix):]
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.authToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	return true
}

func (s *Server) decodeJSONObject(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.ContentLength > MaxBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": "request body exceeds maximum size",
		})
		return false
	}

	limited := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error": "request body exceeds maximum size",
			})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return false
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body size"})
		return false
	}
	if !strings.HasPrefix(trimmed, "{") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON body must be an object"})
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return false
	}
	return true
}

func (s *Server) decodeOptionalJSONObject(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	if r.ContentLength > MaxBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": "request body exceeds maximum size",
		})
		return false
	}

	limited := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error": "request body exceeds maximum size",
			})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return false
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return true
	}
	if !strings.HasPrefix(trimmed, "{") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON body must be an object"})
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return false
	}
	return true
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	var valErr *store.ValidationError
	if errors.As(err, &valErr) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": valErr.Message})
		return
	}
	if errors.Is(err, store.ErrProtected) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory not found"})
		return
	}
	s.logger.Error("store error", "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.Count(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"db":             s.store.DBPath(),
		"memories_count": count,
	})
}

type upsertRequest struct {
	ID             string   `json:"id"`
	Bucket         string   `json:"bucket"`
	Scope          string   `json:"scope"`
	Profile        string   `json:"profile"`
	Tier           string   `json:"tier"`
	Title          string   `json:"title"`
	Content        string   `json:"content"`
	Tags           []string `json:"tags"`
	SourceHarness  string   `json:"source_harness"`
	SourceRef      string   `json:"source_ref"`
	AuthorProfile  string   `json:"author_profile"`
	VerifiedAt     *string  `json:"verified_at"`
	ExpiresAt      *string  `json:"expires_at"`
	ValidAt        *string  `json:"valid_at"`
	InvalidAt      *string  `json:"invalid_at"`
	SupersedesID   string   `json:"supersedes_id"`
	DedupThreshold *float64 `json:"dedup_threshold"`
	DedupMode      string   `json:"dedup_mode"`
	Pinned         *bool    `json:"pinned"`
	LockedUntil    *string  `json:"locked_until"`
	CorrectionLock bool     `json:"correction_lock"`
	Force          bool     `json:"force"`
}

func (s *Server) handleUpsertMemory(w http.ResponseWriter, r *http.Request) {
	var req upsertRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}

	if s.limiter.Enabled() {
		profile := ExtractAgentProfile(req.Tags, req.AuthorProfile, r)
		if rl := s.limiter.Allow(profile); !rl.Allowed {
			retryAfterStr := strconv.Itoa(rl.RetryAfterSeconds)
			w.Header().Set("Retry-After", retryAfterStr)
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(rl.Limit))
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(rl.ResetUnix, 10))
			s.logger.Warn("memory write rate limit exceeded",
				"profile", rl.Profile,
				"reason", rl.Reason,
				"limit", rl.Limit,
				"retry_after_seconds", rl.RetryAfterSeconds,
			)
			s.RecordThrottledWrite(rl.Profile, rl.Reason)
			s.recordTelemetry(telemetry.EventAPIMemoryThrottled)
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "write rate limit exceeded",
				"reason":              rl.Reason,
				"profile":             rl.Profile,
				"retry_after_seconds": rl.RetryAfterSeconds,
			})
			return
		}
	}

	res, created, err := s.store.UpsertMemory(r.Context(), store.UpsertInput{
		ID:             req.ID,
		Bucket:         req.Bucket,
		Scope:          req.Scope,
		Profile:        req.Profile,
		Tier:           req.Tier,
		Title:          req.Title,
		Content:        req.Content,
		Tags:           req.Tags,
		SourceHarness:  req.SourceHarness,
		SourceRef:      req.SourceRef,
		AuthorProfile:  req.AuthorProfile,
		VerifiedAt:     req.VerifiedAt,
		ExpiresAt:      req.ExpiresAt,
		ValidAt:        req.ValidAt,
		InvalidAt:      req.InvalidAt,
		SupersedesID:   req.SupersedesID,
		DedupThreshold: req.DedupThreshold,
		DedupMode:      req.DedupMode,
		Pinned:         req.Pinned,
		LockedUntil:    req.LockedUntil,
		CorrectionLock: req.CorrectionLock,
		Force:          req.Force || isForce(r),
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	status := http.StatusOK
	eventType := "update"
	telemetryEvent := telemetry.EventAPIMemoryUpdate
	if created {
		status = http.StatusCreated
		eventType = "create"
		telemetryEvent = telemetry.EventAPIMemoryCreate
	}
	s.recordTelemetry(telemetryEvent)
	s.webhooks.Emit(WebhookEvent{
		Event:     eventType,
		MemoryID:  res.ID,
		Title:     res.Title,
		Bucket:    res.Bucket,
		Timestamp: res.UpdatedAt,
	})
	writeJSON(w, status, res)
}

type supersedeRequest struct {
	InvalidAt *string `json:"invalid_at"`
}

func (s *Server) handleSupersedeMemory(w http.ResponseWriter, r *http.Request, id string) {
	var req supersedeRequest
	if !s.decodeOptionalJSONObject(w, r, &req) {
		return
	}

	mem, err := s.store.SupersedeMemory(r.Context(), id, req.InvalidAt)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mem)
}

type archiveRequest struct {
	InactiveDays int `json:"inactive_days"`
}

func (s *Server) handleArchiveInactive(w http.ResponseWriter, r *http.Request) {
	var req archiveRequest
	if !s.decodeOptionalJSONObject(w, r, &req) {
		return
	}

	res, err := s.store.ArchiveInactive(r.Context(), req.InactiveDays)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func parseIntQueryParam(raw string, defaultVal int) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultVal, nil
	}
	return strconv.Atoi(strings.TrimSpace(raw))
}

func parsePositiveIntQueryParam(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n <= 0 {
		return 0, errors.New("must be a positive integer")
	}
	return n, nil
}

func parseNonNegativeFloatQueryParam(raw string) (*float64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, errors.New("must be a non-negative number")
	}
	return &f, nil
}

func parseDownrankWeightQueryParam(raw string) (*float64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || f <= 0 || f >= 1 || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, errors.New("must be a finite number strictly between 0 and 1")
	}
	return &f, nil
}

func parseBoolQueryParam(raw string) bool {
	return isTruthyFlag(raw)
}

func isTruthyFlag(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "1" || strings.EqualFold(v, "true")
}

func isNoTrack(r *http.Request) bool {
	return isTruthyFlag(r.Header.Get("X-Holt-No-Track"))
}

func isForce(r *http.Request) bool {
	return isTruthyFlag(r.URL.Query().Get("force")) || isTruthyFlag(r.Header.Get("X-Holt-Force"))
}

func resolveRequestProfile(r *http.Request) string {
	if p := strings.TrimSpace(r.URL.Query().Get("profile")); p != "" {
		return p
	}
	if p := strings.TrimSpace(r.Header.Get("X-Holt-Profile")); p != "" {
		return p
	}
	caller := strings.TrimSpace(r.Header.Get("X-Holt-Caller"))
	const profilePrefix = "profile:"
	if len(caller) >= len(profilePrefix) && strings.EqualFold(caller[:len(profilePrefix)], profilePrefix) {
		return caller
	}
	return ""
}

func resolveAllScopes(r *http.Request) bool {
	return parseBoolQueryParam(r.URL.Query().Get("all_scopes")) || isTruthyFlag(r.Header.Get("X-Holt-All-Scopes"))
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 10)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}
	rrfK, err := parsePositiveIntQueryParam(q.Get("rrf_k"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rrf_k must be a positive integer"})
		return
	}
	halfLifeDays, err := parseNonNegativeFloatQueryParam(q.Get("recency_half_life_days"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recency_half_life_days must be a non-negative number"})
		return
	}
	downrankWeight, err := parseDownrankWeightQueryParam(q.Get("downrank_weight"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "downrank_weight must be a finite number strictly between 0 and 1"})
		return
	}

	start := time.Now()
	res, err := s.store.Search(r.Context(), store.SearchParams{
		Query:               q.Get("q"),
		Mode:                q.Get("mode"),
		Bucket:              q.Get("bucket"),
		Scope:               q.Get("scope"),
		Profile:             resolveRequestProfile(r),
		AllScopes:           resolveAllScopes(r),
		Tier:                q.Get("tier"),
		AsOf:                q.Get("as_of"),
		IncludeInvalid:      parseBoolQueryParam(q.Get("include_invalid")),
		IncludeArchived:     parseBoolQueryParam(q.Get("include_archived")),
		Limit:               limit,
		Caller:              strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		NoTrack:             isNoTrack(r),
		RRFK:                rrfK,
		RecencyHalfLifeDays: halfLifeDays,
		Domain:              q.Get("domain"),
		DownrankWeight:      downrankWeight,
	})
	elapsed := time.Since(start)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.latency.Record(elapsed)
	s.recordTelemetry(telemetry.EventAPIMemorySearch)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 50)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}
	offset, err := parseIntQueryParam(q.Get("offset"), 0)
	if err != nil || offset < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset must be a non-negative integer"})
		return
	}
	rrfK, err := parsePositiveIntQueryParam(q.Get("rrf_k"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rrf_k must be a positive integer"})
		return
	}
	halfLifeDays, err := parseNonNegativeFloatQueryParam(q.Get("recency_half_life_days"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recency_half_life_days must be a non-negative number"})
		return
	}
	downrankWeight, err := parseDownrankWeightQueryParam(q.Get("downrank_weight"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "downrank_weight must be a finite number strictly between 0 and 1"})
		return
	}

	start := time.Now()
	res, err := s.store.Index(r.Context(), store.IndexParams{
		Query:               q.Get("q"),
		Bucket:              q.Get("bucket"),
		Scope:               q.Get("scope"),
		Profile:             resolveRequestProfile(r),
		AllScopes:           resolveAllScopes(r),
		Tier:                q.Get("tier"),
		AsOf:                q.Get("as_of"),
		IncludeInvalid:      parseBoolQueryParam(q.Get("include_invalid")),
		IncludeArchived:     parseBoolQueryParam(q.Get("include_archived")),
		Tag:                 q.Get("tag"),
		Limit:               limit,
		Offset:              offset,
		RRFK:                rrfK,
		RecencyHalfLifeDays: halfLifeDays,
		Domain:              q.Get("domain"),
		DownrankWeight:      downrankWeight,
	})
	elapsed := time.Since(start)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.latency.Record(elapsed)
	s.recordTelemetry(telemetry.EventAPIMemoryIndex)
	writeJSON(w, http.StatusOK, res)
}

type downrankRequest struct {
	Domain string   `json:"domain"`
	Weight *float64 `json:"weight"`
	Reason string   `json:"reason"`
}

func (s *Server) handleDownrankMemory(w http.ResponseWriter, r *http.Request, id string) {
	var req downrankRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}
	rec, err := s.store.DownrankMemory(r.Context(), store.DownrankInput{
		MemoryID: id,
		Domain:   req.Domain,
		Weight:   req.Weight,
		Reason:   req.Reason,
		Caller:   strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleClearDownrank(w http.ResponseWriter, r *http.Request, id string) {
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	deleted, err := s.store.ClearDownrank(r.Context(), id, domain)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":   deleted,
		"memory_id": id,
		"domain":    domain,
	})
}

func (s *Server) handleListDownranks(w http.ResponseWriter, r *http.Request, id string) {
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	records, err := s.store.ListDownranks(r.Context(), id, domain)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memory_id": id,
		"count":     len(records),
		"downranks": records,
	})
}

const maxHistoryLimit = 500

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request, id string) {
	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be a positive integer"})
			return
		}
		limit = min(n, maxHistoryLimit)
	}

	revisions, err := s.store.ListRevisions(r.Context(), id, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(revisions) == 0 {
		if _, err := s.store.GetMemory(r.Context(), id, "", store.WithNoTrack(true)); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memory_id": id,
		"count":     len(revisions),
		"revisions": revisions,
	})
}

func (s *Server) handleGetMemory(w http.ResponseWriter, r *http.Request, id string) {
	mem, err := s.store.GetMemory(
		r.Context(),
		id,
		strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		store.WithNoTrack(isNoTrack(r)),
	)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mem)
}

type batchRequest struct {
	IDs []string `json:"ids"`
}

func (s *Server) handleBatchGet(w http.ResponseWriter, r *http.Request) {
	var req batchRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}
	if req.IDs == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids must be an array of strings"})
		return
	}

	res, err := s.store.BatchGetMemories(
		r.Context(),
		req.IDs,
		strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		store.WithNoTrack(isNoTrack(r)),
	)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.recordTelemetry(telemetry.EventAPIMemoryBatch)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request, id string) {
	deletedMem, deleted, err := s.store.DeleteMemoryReturning(r.Context(), id, store.WithForce(isForce(r)))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !deleted {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory not found"})
		return
	}
	s.recordTelemetry(telemetry.EventAPIMemoryDelete)
	s.webhooks.Emit(WebhookEvent{
		Event:     "delete",
		MemoryID:  deletedMem.ID,
		Title:     deletedMem.Title,
		Bucket:    deletedMem.Bucket,
		Timestamp: store.UTCNowISO(),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      id,
	})
}

type analyticsAPIResponse struct {
	store.AnalyticsResponse
	WriteThrottles ThrottleStats `json:"write_throttles"`
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}

	res, err := s.store.Analytics(r.Context(), store.AnalyticsParams{
		Bucket: q.Get("bucket"),
		Scope:  q.Get("scope"),
		Since:  q.Get("since"),
		Limit:  limit,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.recordTelemetry(telemetry.EventAPIAnalytics)
	writeJSON(w, http.StatusOK, analyticsAPIResponse{
		AnalyticsResponse: res,
		WriteThrottles:    s.ThrottleStats(),
	})
}

func (s *Server) handleSyncStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.syncMgr.Status(r.Context())
	if err != nil {
		s.logger.Error("sync status error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleSyncCheckpoint(w http.ResponseWriter, r *http.Request) {
	res, err := s.syncMgr.Checkpoint(r.Context())
	if err != nil {
		s.logger.Error("sync checkpoint error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSyncSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.syncMgr.CreateSnapshot(r.Context())
	if err != nil {
		if errors.Is(err, holtsync.ErrInMemorySnapshot) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.logger.Error("sync snapshot error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}
	defer func() {
		if cerr := snap.Cleanup(); cerr != nil {
			s.logger.Warn("failed to cleanup snapshot temp dir", "err", cerr)
		}
	}()

	f, err := os.Open(snap.Path)
	if err != nil {
		s.logger.Error("open snapshot file", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read snapshot"})
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		s.logger.Error("stat snapshot file", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to stat snapshot"})
		return
	}

	s.recordTelemetry(telemetry.EventAPISyncSnapshot)
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", `attachment; filename="holt-snapshot.db"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("X-Holt-Memories-Count", strconv.Itoa(snap.MemoriesCount))
	w.Header().Set("X-Holt-Snapshot-Time", snap.SnapshotTime)
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, f); err != nil {
		s.logger.Warn("stream snapshot interrupted", "err", fmt.Errorf("copy snapshot: %w", err))
	}
}
