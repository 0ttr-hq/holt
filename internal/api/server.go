package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
	holtsync "github.com/0ttr-hq/holt/internal/sync"
)

// MaxBodyBytes limits JSON request bodies to 2 MiB.
const MaxBodyBytes int64 = 2 * 1024 * 1024

// Option configures optional Server behavior.
type Option func(*serverConfig)

type serverConfig struct {
	webhookURL    string
	webhookClient *http.Client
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

// Server implements Holt's HTTP API.
type Server struct {
	store     *store.Store
	syncMgr   *holtsync.Manager
	authToken string
	logger    *slog.Logger
	webhooks  *webhookDispatcher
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
		store:     st,
		syncMgr:   holtsync.NewManager(st),
		authToken: authToken,
		logger:    logger,
		webhooks:  newWebhookDispatcher(cfg.webhookURL, cfg.webhookClient, logger),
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
		memID := strings.TrimPrefix(path, "/memories/")
		if histID, ok := strings.CutSuffix(memID, "/history"); ok && histID != "" && !strings.Contains(histID, "/") {
			if r.Method != http.MethodGet {
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
				return
			}
			s.handleHistory(w, r, histID)
			return
		}
		if linkedID, rest, ok := strings.Cut(memID, "/links"); ok && linkedID != "" && !strings.Contains(linkedID, "/") &&
			(rest == "" || strings.HasPrefix(rest, "/") && !strings.Contains(rest[1:], "/")) {
			s.handleLinks(w, r, linkedID, strings.TrimPrefix(rest, "/"))
			return
		}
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
	OccurredAt    *string  `json:"occurred_at"`
	Authority     *string  `json:"authority"`
	Supersedes    []string `json:"supersedes"`
}

const maxSupersedes = 100

func validateOccurredAt(raw *string) (*string, string) {
	if raw == nil {
		return nil, ""
	}
	v := strings.TrimSpace(*raw)
	if _, err := time.Parse(time.RFC3339Nano, v); err != nil {
		if _, err := time.Parse(time.DateOnly, v); err != nil {
			return nil, "occurred_at must be RFC3339 (2025-03-01T12:00:00Z) or YYYY-MM-DD"
		}
	}
	return &v, ""
}

func validateAuthority(raw *string) (string, string) {
	if raw == nil {
		return "", ""
	}
	v := strings.ToLower(strings.TrimSpace(*raw))
	switch v {
	case "system", "verified", "user", "inferred":
		return v, ""
	}
	return "", "authority must be one of system, verified, user, inferred"
}

func validateSupersedes(ids []string, selfID string) ([]string, string) {
	if len(ids) == 0 {
		return nil, ""
	}
	if len(ids) > maxSupersedes {
		return nil, "supersedes must contain at most 100 memory ids"
	}
	self := strings.TrimSpace(selfID)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, "supersedes must contain non-empty memory ids"
		}
		if id == self {
			return nil, "supersedes must not contain the memory's own id"
		}
		out = append(out, id)
	}
	return out, ""
}

func (s *Server) handleUpsertMemory(w http.ResponseWriter, r *http.Request) {
	var req upsertRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}

	occurredAt, msg := validateOccurredAt(req.OccurredAt)
	if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	authority, msg := validateAuthority(req.Authority)
	if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	supersedes, msg := validateSupersedes(req.Supersedes, req.ID)
	if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	res, created, err := s.store.UpsertMemory(r.Context(), store.UpsertInput{
		ID:            req.ID,
		Bucket:        req.Bucket,
		Scope:         req.Scope,
		Title:         req.Title,
		Content:       req.Content,
		Tags:          req.Tags,
		SourceHarness: req.SourceHarness,
		ExpiresAt:     req.ExpiresAt,
		OccurredAt:    occurredAt,
		Authority:     authority,
		Supersedes:    supersedes,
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
	s.webhooks.Emit(WebhookEvent{
		Event:     eventType,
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

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseIntQueryParam(q.Get("limit"), 10)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be an integer"})
		return
	}

	maxTokens := 0
	if raw := strings.TrimSpace(q.Get("max_tokens")); raw != "" {
		maxTokens, err = strconv.Atoi(raw)
		if err != nil || maxTokens < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_tokens must be a positive integer"})
			return
		}
	}
	superseded := strings.ToLower(strings.TrimSpace(q.Get("superseded")))
	switch superseded {
	case "", "demote", "exclude", "include":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "superseded must be one of demote, exclude, include"})
		return
	}
	abstain := strings.ToLower(strings.TrimSpace(q.Get("abstain")))
	switch abstain {
	case "", "signal", "strict", "off":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "abstain must be one of signal, strict, off"})
		return
	}

	res, err := s.store.Search(r.Context(), store.SearchParams{
		Query:      q.Get("q"),
		Bucket:     q.Get("bucket"),
		Scope:      q.Get("scope"),
		Limit:      limit,
		Caller:     strings.TrimSpace(r.Header.Get("X-Holt-Caller")),
		NoTrack:    isNoTrack(r),
		MaxTokens:  maxTokens,
		Superseded: superseded,
		Abstain:    abstain,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleLinks lists the statement links that quote a memory, or, for DELETE
// with a link id, withdraws one of them for good.
func (s *Server) handleLinks(w http.ResponseWriter, r *http.Request, id, link string) {
	links, err := s.store.ListStatementLinks(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(links) == 0 {
		if _, err := s.store.GetMemory(r.Context(), id, "", store.WithNoTrack(true)); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	switch {
	case link == "" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"memory_id": id, "count": len(links), "links": links})
	case link != "" && r.Method == http.MethodDelete:
		linkID, err := strconv.ParseInt(link, 10, 64)
		if err != nil || !slices.ContainsFunc(links, func(l store.StatementLink) bool { return l.ID == linkID }) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "link not found"})
			return
		}
		if err := s.store.RejectStatementLink(r.Context(), linkID, "caller"); err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rejected": linkID})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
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

	res, err := s.store.Index(r.Context(), store.IndexParams{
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
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request, id string) {
	deletedMem, deleted, err := s.store.DeleteMemoryReturning(r.Context(), id)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if !deleted {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "memory not found"})
		return
	}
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
	writeJSON(w, http.StatusOK, res)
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
