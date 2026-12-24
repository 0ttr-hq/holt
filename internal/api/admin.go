package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/0ttr-hq/holt/internal/tenant"
)

func (s *Server) requireAdminAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.adminToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "admin token is not configured",
		})
		return false
	}
	provided, ok := extractBearerToken(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.adminToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	return true
}

func (s *Server) writeTenantError(w http.ResponseWriter, err error) {
	var valErr *tenant.ValidationError
	if errors.As(err, &valErr) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": valErr.Message})
		return
	}
	switch {
	case errors.Is(err, tenant.ErrInvalidTenantID):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, tenant.ErrTenantNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
	case errors.Is(err, tenant.ErrAPIKeyNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "api key not found"})
	case errors.Is(err, tenant.ErrTenantExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant already exists"})
	default:
		s.logger.Error("tenant manager error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
	}
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request, path string) {
	if !s.requireAdminAuth(w, r) {
		return
	}

	if path == "/admin/tenants" {
		switch r.Method {
		case http.MethodPost:
			s.handleAdminCreateTenant(w, r)
		case http.MethodGet:
			s.handleAdminListTenants(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
		return
	}

	// Preserve encoded slashes if present so path traversal attempts like %2F are rejected.
	rawPath := strings.TrimRight(r.URL.RawPath, "/")
	if rawPath != "" && strings.HasPrefix(rawPath, "/admin/tenants/") {
		rawRest := strings.TrimPrefix(rawPath, "/admin/tenants/")
		if strings.Contains(strings.ToLower(rawRest), "%2f") || strings.Contains(strings.ToLower(rawRest), "%5c") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": tenant.ErrInvalidTenantID.Error()})
			return
		}
	}

	rest := strings.TrimPrefix(path, "/admin/tenants/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": tenant.ErrInvalidTenantID.Error()})
		return
	}

	tenantID := parts[0]
	if err := tenant.ValidateTenantID(tenantID); err != nil {
		s.writeTenantError(w, err)
		return
	}

	switch len(parts) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleAdminGetTenant(w, r, tenantID)
		case http.MethodPatch:
			s.handleAdminUpdateTenant(w, r, tenantID)
		case http.MethodDelete:
			s.handleAdminDeleteTenant(w, r, tenantID)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	case 2:
		if parts[1] != "keys" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			s.handleAdminCreateAPIKey(w, r, tenantID)
		case http.MethodGet:
			s.handleAdminListAPIKeys(w, r, tenantID)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	case 3:
		if parts[1] != "keys" || parts[2] == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleAdminRevokeAPIKey(w, r, tenantID, parts[2])
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

type adminCreateTenantRequest struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Plan           string `json:"plan"`
	MaxMemories    *int   `json:"max_memories"`
	RateLimitRPM   *int   `json:"rate_limit_rpm"`
	RateLimitBurst *int   `json:"rate_limit_burst"`
	KeyName        string `json:"key_name"`
}

func (s *Server) handleAdminCreateTenant(w http.ResponseWriter, r *http.Request) {
	var req adminCreateTenantRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}

	t, err := s.tenantMgr.CreateTenant(tenant.CreateTenantInput{
		ID:             req.ID,
		Name:           req.Name,
		Plan:           req.Plan,
		MaxMemories:    req.MaxMemories,
		RateLimitRPM:   req.RateLimitRPM,
		RateLimitBurst: req.RateLimitBurst,
	})
	if err != nil {
		s.writeTenantError(w, err)
		return
	}

	key, err := s.tenantMgr.CreateAPIKey(t.ID, req.KeyName)
	if err != nil {
		_ = s.tenantMgr.DeleteTenant(t.ID)
		s.writeTenantError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"tenant":  t,
		"api_key": key,
	})
}

func (s *Server) handleAdminListTenants(w http.ResponseWriter, _ *http.Request) {
	tenants, err := s.tenantMgr.ListTenants()
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":   len(tenants),
		"tenants": tenants,
	})
}

type tenantWithUsage struct {
	tenant.Tenant
	Usage *tenant.Usage `json:"usage"`
}

func (s *Server) handleAdminGetTenant(w http.ResponseWriter, _ *http.Request, tenantID string) {
	t, err := s.tenantMgr.GetTenant(tenantID)
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	usage, err := s.tenantMgr.TenantUsage(tenantID)
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tenantWithUsage{
		Tenant: *t,
		Usage:  usage,
	})
}

type adminUpdateTenantRequest struct {
	Name           *string `json:"name"`
	Plan           *string `json:"plan"`
	MaxMemories    *int    `json:"max_memories"`
	RateLimitRPM   *int    `json:"rate_limit_rpm"`
	RateLimitBurst *int    `json:"rate_limit_burst"`
	Disabled       *bool   `json:"disabled"`
}

func (s *Server) handleAdminUpdateTenant(w http.ResponseWriter, r *http.Request, tenantID string) {
	var req adminUpdateTenantRequest
	if !s.decodeJSONObject(w, r, &req) {
		return
	}

	t, err := s.tenantMgr.UpdateTenant(tenantID, tenant.UpdateTenantInput{
		Name:           req.Name,
		Plan:           req.Plan,
		MaxMemories:    req.MaxMemories,
		RateLimitRPM:   req.RateLimitRPM,
		RateLimitBurst: req.RateLimitBurst,
		Disabled:       req.Disabled,
	})
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleAdminDeleteTenant(w http.ResponseWriter, _ *http.Request, tenantID string) {
	if err := s.tenantMgr.DeleteTenant(tenantID); err != nil {
		s.writeTenantError(w, err)
		return
	}
	s.limiter.Remove(tenantID)
	s.deleteTenantWriteLock(tenantID)
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      tenantID,
	})
}

type adminCreateKeyRequest struct {
	Name string `json:"name"`
}

func (s *Server) handleAdminCreateAPIKey(w http.ResponseWriter, r *http.Request, tenantID string) {
	var req adminCreateKeyRequest
	if r.Body != nil {
		if r.ContentLength > MaxBodyBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
				"error": "request body exceeds maximum size",
			})
			return
		}
		limited := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		raw, err := io.ReadAll(limited)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
					"error": "request body exceeds maximum size",
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
			return
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" {
			if !strings.HasPrefix(trimmed, "{") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON body must be an object"})
				return
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
				return
			}
		}
	}

	key, err := s.tenantMgr.CreateAPIKey(tenantID, req.Name)
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, key)
}

func (s *Server) handleAdminListAPIKeys(w http.ResponseWriter, _ *http.Request, tenantID string) {
	keys, err := s.tenantMgr.ListAPIKeys(tenantID)
	if err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(keys),
		"keys":  keys,
	})
}

func (s *Server) handleAdminRevokeAPIKey(w http.ResponseWriter, _ *http.Request, tenantID, keyID string) {
	if err := s.tenantMgr.RevokeAPIKey(tenantID, keyID); err != nil {
		s.writeTenantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"revoked":   true,
		"id":        keyID,
		"tenant_id": tenantID,
	})
}
