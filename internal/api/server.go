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
	"sync"

	"github.com/0ttr-hq/holt/internal/store"
	holtsync "github.com/0ttr-hq/holt/internal/sync"
	"github.com/0ttr-hq/holt/internal/tenant"
)

// MaxBodyBytes limits JSON request bodies to 2 MiB.
const MaxBodyBytes int64 = 2 * 1024 * 1024

// Option configures optional Server behavior.
type Option func(*serverConfig)

type serverConfig struct {
	webhookURL    string
	webhookClient *http.Client
	rateLimiter   *tenant.Limiter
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

// WithRateLimiter overrides the per-tenant rate limiter used in multi-tenant mode.
func WithRateLimiter(limiter *tenant.Limiter) Option {
	return func(cfg *serverConfig) {
		cfg.rateLimiter = limiter
	}
}

// Server implements Holt's HTTP API in single-tenant or multi-tenant mode.
type Server struct {
	store     *store.Store
	syncMgr   *holtsync.Manager
	authToken string

	multiTenant bool
	tenantMgr   *tenant.Manager
	adminToken  string
	limiter     *tenant.Limiter
	writeMu     sync.Mutex
	tenantWrite map[string]*sync.Mutex

	logger   *slog.Logger
	webhooks *webhookDispatcher
}

// NewServer creates a new single-tenant HTTP API handler backed by st and authToken.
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
		store:     st,
		syncMgr:   holtsync.NewManager(st),
		authToken: authToken,
		logger:    logger,
		webhooks:  newWebhookDispatcher(cfg.webhookURL, cfg.webhookClient, logger),
	}
}

// NewMultiTenantServer creates a multi-tenant HTTP API handler backed by mgr and adminToken.
func NewMultiTenantServer(mgr *tenant.Manager, adminToken string, logger *slog.Logger, opts ...Option) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	var cfg serverConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	limiter := cfg.rateLimiter
	if limiter == nil {
		limiter = tenant.NewLimiter()
	}
	return &Server{
		multiTenant: true,
		tenantMgr:   mgr,
		adminToken:  adminToken,
		limiter:     limiter,
		tenantWrite: make(map[string]*sync.Mutex),
		logger:      logger,
		webhooks:    newWebhookDispatcher(cfg.webhookURL, cfg.webhookClient, logger),
	}
}

// WaitWebhooks blocks until all in-flight webhook deliveries finish or ctx expires.
func (s *Server) WaitWebhooks(ctx context.Context) error {
	return s.webhooks.Wait(ctx)
}

type requestContext struct {
	store   *store.Store
	syncMgr *holtsync.Manager
	tenant  *tenant.Tenant
}

func (s *Server) getTenantWriteLock(tenantID string) *sync.Mutex {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	mu, ok := s.tenantWrite[tenantID]
	if !ok {
		mu = &sync.Mutex{}
		s.tenantWrite[tenantID] = mu
	}
	return mu
}

func (s *Server) deleteTenantWriteLock(tenantID string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	delete(s.tenantWrite, tenantID)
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

	if s.multiTenant && (path == "/admin/tenants" || strings.HasPrefix(path, "/admin/tenants/")) {
		s.serveAdmin(w, r, path)
		return
	}

	switch path {
	case "/memories":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleUpsertMemory(w, r, rc)
		return

	case "/memories/search":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleSearch(w, r, rc)
		return

	case "/memories/index":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleIndex(w, r, rc)
		return

	case "/memories/batch":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleBatchGet(w, r, rc)
		return

	case "/analytics":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleAnalytics(w, r, rc)
		return

	case "/sync/status":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleSyncStatus(w, r, rc)
		return

	case "/sync/snapshot":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleSyncSnapshot(w, r, rc)
		return

	case "/sync/checkpoint":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		s.handleSyncCheckpoint(w, r, rc)
		return
	}

	if strings.HasPrefix(path, "/memories/") {
		rc, ok := s.authorizeRequest(w, r)
		if !ok {
			return
		}
		memID := strings.TrimPrefix(path, "/memories/")
		if memID == "" || strings.Contains(memID, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid memory id"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleGetMemory(w, r, rc, memID)
		case http.MethodDelete:
			s.handleDeleteMemory(w, r, rc, memID)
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

func extractBearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	tok := header[len(prefix):]
	if tok == "" {
		return "", false
	}
	return tok, true
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.authToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "MEMORY_SERVICE_TOKEN is not configured",
		})
		return false
	}
	provided, ok := extractBearerToken(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.authToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	return true
}

func (s *Server) authorizeRequest(w http.ResponseWriter, r *http.Request) (*requestContext, bool) {
	if !s.multiTenant {
		if !s.requireAuth(w, r) {
			return nil, false
		}
		return &requestContext{
			store:   s.store,
			syncMgr: s.syncMgr,
		}, true
	}

	token, ok := extractBearerToken(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return nil, false
	}

	t, _, err := s.tenantMgr.Authenticate(token)
	if err != nil {
		switch {
		case errors.Is(err, tenant.ErrInvalidAPIKey):
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid api key"})
		case errors.Is(err, tenant.ErrAPIKeyRevoked):
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "api key revoked"})
		case errors.Is(err, tenant.ErrTenantDisabled):
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "tenant is disabled"})
		default:
			s.logger.Error("tenant authentication error", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		}
		return nil, false
	}

	rl := s.limiter.Allow(t.ID, t.RateLimitRPM, t.RateLimitBurst)
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(rl.Limit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(rl.Remaining))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(rl.ResetUnix, 10))
	if !rl.Allowed {
		retryAfter := int(math.Ceil(rl.RetryAfter.Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return nil, false
	}

	st, err := s.tenantMgr.GetStore(t.ID)
	if err != nil {
		s.logger.Error("failed to open tenant store", "tenant_id", t.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return nil, false
	}

	return &requestContext{
		store:   st,
		syncMgr: holtsync.NewManager(st),
		tenant:  t,
	}, true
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

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	var valErr *store.ValidationError
	if errors.As(err, &valErr) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": valErr.Message})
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
	if s.multiTenant {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"mode":   "multi-tenant",
		})
		return
	}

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
	ID            string   `json:"id"`
	Bucket        string   `json:"bucket"`
	Scope         string   `json:"scope"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Tags          []string `json:"tags"`
	SourceHarness string   `json:"source_harness"`
	ExpiresAt     *string  `json:"expires_at"`
}

func (s *Server) handleUpsertMemory(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	var req upsertRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}

	if rc.tenant != nil && rc.tenant.MaxMemories > 0 {
		mu := s.getTenantWriteLock(rc.tenant.ID)
		mu.Lock()
		defer mu.Unlock()

		isUpdate := false
		if trimmedID := strings.TrimSpace(req.ID); trimmedID != "" {
			if _, err := rc.store.GetMemory(r.Context(), trimmedID, "", store.WithNoTrack(true)); err == nil {
				isUpdate = true
			} else if !errors.Is(err, store.ErrNotFound) {
				s.writeStoreError(w, err)
				return
			}
		}

		if !isUpdate {
			current, err := rc.store.Count(r.Context())
			if err != nil {
				s.writeStoreError(w, err)
				return
			}
			if current >= rc.tenant.MaxMemories {
				writeJSON(w, http.StatusPaymentRequired, map[string]any{
					"error":   "memory quota exceeded",
					"limit":   rc.tenant.MaxMemories,
					"current": current,
					"plan":    rc.tenant.Plan,
				})
				return
			}
		}
	}

	res, created, err := rc.store.UpsertMemory(r.Context(), store.UpsertInput{
		ID:            req.ID,
		Bucket:        req.Bucket,
		Scope:         req.Scope,
		Title:         req.Title,
		Content:       req.Content,
		Tags:          req.Tags,
		SourceHarness: req.SourceHarness,
		ExpiresAt:     req.ExpiresAt,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}

	status := http.StatusOK
	eventType := "update"
	if created {
		status = http.StatusCreated
		eventType = "create"
	}
	var tenantID string
	if rc.tenant != nil {
		tenantID = rc.tenant.ID
	}
	s.webhooks.Emit(WebhookEvent{
		Event:     eventType,
		TenantID:  tenantID,
		MemoryID:  res.ID,
		Title:     res.Title,
		Bucket:    res.Bucket,
		Timestamp: res.UpdatedAt,
	})
	writeJSON(w, status, res)
}

func parseIntQueryParam(raw string, defaultVal int) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultVal, nil
	}
	return strconv.Atoi(strings.TrimSpace(raw))
}

func isNoTrack(r *http.Request) bool {
	v := strings.TrimSpace(r.Header.Get("X-Holt-No-Track"))
	return v == "1" || strings.EqualFold(v, "true")
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 10)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}

	res, err := rc.store.Search(r.Context(), store.SearchParams{
		Query:   q.Get("q"),
		Bucket:  q.Get("bucket"),
		Scope:   q.Get("scope"),
		Limit:   limit,
		Caller:  strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		NoTrack: isNoTrack(r),
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request, rc *requestContext) {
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

	res, err := rc.store.Index(r.Context(), store.IndexParams{
		Query:  q.Get("q"),
		Bucket: q.Get("bucket"),
		Scope:  q.Get("scope"),
		Tag:    q.Get("tag"),
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetMemory(w http.ResponseWriter, r *http.Request, rc *requestContext, id string) {
	mem, err := rc.store.GetMemory(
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

func (s *Server) handleBatchGet(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	var req batchRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}
	if req.IDs == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids must be an array of strings"})
		return
	}

	res, err := rc.store.BatchGetMemories(
		r.Context(),
		req.IDs,
		strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		store.WithNoTrack(isNoTrack(r)),
	)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request, rc *requestContext, id string) {
	deletedMem, deleted, err := rc.store.DeleteMemoryReturning(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !deleted {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory not found"})
		return
	}
	var tenantID string
	if rc.tenant != nil {
		tenantID = rc.tenant.ID
	}
	s.webhooks.Emit(WebhookEvent{
		Event:     "delete",
		TenantID:  tenantID,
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

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}

	res, err := rc.store.Analytics(r.Context(), store.AnalyticsParams{
		Bucket: q.Get("bucket"),
		Scope:  q.Get("scope"),
		Since:  q.Get("since"),
		Limit:  limit,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSyncStatus(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	status, err := rc.syncMgr.Status(r.Context())
	if err != nil {
		s.logger.Error("sync status error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleSyncCheckpoint(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	res, err := rc.syncMgr.Checkpoint(r.Context())
	if err != nil {
		s.logger.Error("sync checkpoint error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSyncSnapshot(w http.ResponseWriter, r *http.Request, rc *requestContext) {
	snap, err := rc.syncMgr.CreateSnapshot(r.Context())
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
