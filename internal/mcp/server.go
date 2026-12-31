package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/envutil"
	"github.com/0ttr-hq/holt/internal/telemetry"
)

// ServerVersion is reported in initialize serverInfo. Overridden at link time via -ldflags.
var ServerVersion = "1.0.0"

const (
	// ProtocolVersion is the MCP protocol version negotiated during initialize.
	ProtocolVersion = "2024-11-05"
	// ServerName is reported in initialize serverInfo.
	ServerName = "holt"
	// DefaultURL is the default Holt HTTP server address.
	DefaultURL = "http://127.0.0.1:8790"
	// DefaultHarness is the default X-Holt-Caller and source_harness value.
	DefaultHarness = "mcp"
	// DefaultHTTPTimeout is the default timeout for HTTP requests to Holt.
	DefaultHTTPTimeout = 15 * time.Second

	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602

	maxErrorBodyBytes = 64 * 1024
	maxRespBodyBytes  = 32 * 1024 * 1024
)

// Config configures the Holt MCP stdio server.
type Config struct {
	BaseURL    string
	Token      string
	TokenFile  string
	AllowWrite bool
	Harness    string
	Profile    string
	HTTPClient *http.Client
	Telemetry  func(event string)
}

// ConfigFromEnv builds a Config from environment variables with defaults.
func ConfigFromEnv() Config {
	return ConfigFromEnvWithReader(nil)
}

// ConfigFromEnvWithLogger builds a Config from environment variables with
// defaults, emitting a once-per-call structured warning via logger for each
// deprecated legacy variable read.
func ConfigFromEnvWithLogger(logger *slog.Logger) Config {
	return ConfigFromEnvWithReader(envutil.NewReader(logger))
}

// ConfigFromEnvWithReader builds a Config from environment variables using the
// provided envutil.Reader for canonical-first resolution and deprecation
// telemetry.
func ConfigFromEnvWithReader(r *envutil.Reader) Config {
	if r == nil {
		r = envutil.NewReader(nil)
	}
	return Config{
		BaseURL:    r.NonBlank("HOLT_URL", "MEMORY_SERVICE_URL", DefaultURL),
		Token:      r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", ""),
		TokenFile:  r.NonBlank("HOLT_TOKEN_FILE", "MEMORY_SERVICE_TOKEN_FILE", ""),
		AllowWrite: r.Bool("HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE", false),
		Harness:    r.FirstNonBlank([]string{"HOLT_MCP_HARNESS", "HOLT_CALLER"}, "MEMORY_MCP_HARNESS", DefaultHarness),
		Profile:    r.FirstNonBlank([]string{"HOLT_PROFILE", "HOLT_MCP_PROFILE"}, "", ""),
	}
}

// ExpandHome expands a leading ~ or ~/ using os.UserHomeDir.
func ExpandHome(path string) string {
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

// Request represents a JSON-RPC 2.0 request or notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response represents a JSON-RPC 2.0 response.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError represents a JSON-RPC 2.0 protocol-level error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolError struct {
	message string
}

func (e *toolError) Error() string {
	return e.message
}

func newToolError(format string, args ...any) error {
	return &toolError{message: fmt.Sprintf(format, args...)}
}

// Tool describes an MCP tool returned by tools/list.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Tools returns the full list of MCP tool definitions exposed by Holt.
func Tools() []Tool {
	bucketProp := map[string]any{
		"type":        "string",
		"enum":        []string{"personal", "team"},
		"description": "Memory bucket",
	}
	scopeProp := map[string]any{
		"type":        "string",
		"description": "Scope filter such as team, global, profile:<name>, comma-separated scopes (e.g. team,profile:curator), or * for all scopes",
	}
	profileProp := map[string]any{
		"type":        "string",
		"description": "Optional agent profile for namespace isolation (e.g. curator or profile:curator); includes team/shared non-profile scopes plus profile:<name>",
	}
	allScopesProp := map[string]any{
		"type":        "boolean",
		"description": "Return memories across all namespaces including other profile:* buckets (admin/curation override)",
	}
	tierProp := map[string]any{
		"type":        "string",
		"enum":        []string{"world-fact", "operational", "ephemeral"},
		"description": "Memory tier: world-fact (durable), operational (30d half-life), or ephemeral (7d half-life)",
	}
	asOfProp := map[string]any{
		"type":        "string",
		"description": "Optional RFC3339 timestamp for point-in-time historical queries",
	}
	includeInvalidProp := map[string]any{
		"type":        "boolean",
		"description": "Include superseded or invalidated memories in results",
	}
	includeArchivedProp := map[string]any{
		"type":        "boolean",
		"description": "Include archived memories in results",
	}
	domainProp := map[string]any{
		"type":        "string",
		"description": "Optional domain context tag (e.g. domain:ops) for applying domain-scoped downrank penalties",
	}
	downrankWeightProp := map[string]any{
		"type":             "number",
		"exclusiveMinimum": 0,
		"exclusiveMaximum": 1,
		"description":      "Optional multiplicative downrank penalty in (0, 1) overriding stored and server defaults",
	}
	return []Tool{
		{
			Name:        "memory_search",
			Description: "Search shared memories (FTS5 plus embeddings). Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search text",
					},
					"bucket":           bucketProp,
					"scope":            scopeProp,
					"profile":          profileProp,
					"all_scopes":       allScopesProp,
					"tier":             tierProp,
					"as_of":            asOfProp,
					"include_invalid":  includeInvalidProp,
					"include_archived": includeArchivedProp,
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 100,
						"default": 10,
					},
					"rrf_k": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional RRF smoothing constant k (overrides server default)",
					},
					"recency_half_life_days": map[string]any{
						"type":        "number",
						"minimum":     0,
						"description": "Optional recency decay half-life in days (0 disables recency weighting)",
					},
					"domain":          domainProp,
					"downrank_weight": downrankWeightProp,
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "memory_list",
			Description: "List the most recent memories. Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"bucket":     bucketProp,
					"scope":      scopeProp,
					"profile":    profileProp,
					"all_scopes": allScopesProp,
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 100,
						"default": 20,
					},
				},
			},
		},
		{
			Name:        "memory_index",
			Description: "List lightweight single-line memory summaries ('<id> | <YYYY-MM-DD> | <domain_tag> | <distilled_title>', <=180 chars) for two-phase recall (phase 1). Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Optional search text",
					},
					"bucket":           bucketProp,
					"scope":            scopeProp,
					"profile":          profileProp,
					"all_scopes":       allScopesProp,
					"tier":             tierProp,
					"as_of":            asOfProp,
					"include_invalid":  includeInvalidProp,
					"include_archived": includeArchivedProp,
					"tag": map[string]any{
						"type":        "string",
						"description": "Optional exact tag filter",
					},
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 200,
						"default": 50,
					},
					"offset": map[string]any{
						"type":    "integer",
						"minimum": 0,
						"default": 0,
					},
					"domain":          domainProp,
					"downrank_weight": downrankWeightProp,
				},
			},
		},
		{
			Name:        "memory_fetch",
			Description: "Fetch full memory records by ID (two-phase recall, phase 2). Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Memory IDs to fetch",
					},
				},
				"required": []string{"ids"},
			},
		},
		{
			Name: "memory_add",
			Description: "Store or update a memory. Disabled unless the server runs with " +
				"HOLT_MCP_ALLOW_WRITE=1 or -allow-write.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"bucket": bucketProp,
					"scope": map[string]any{
						"type":        "string",
						"default":     "global",
						"description": "Scope such as global, team, profile:<name>, myproject, backend",
					},
					"profile": profileProp,
					"tier":    tierProp,
					"title": map[string]any{
						"type": "string",
					},
					"content": map[string]any{
						"type": "string",
					},
					"tags": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
					"id": map[string]any{
						"type":        "string",
						"description": "Existing id to update in place",
					},
					"ttl_seconds": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional TTL in seconds; sets expires_at relative to now",
					},
					"valid_at": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 timestamp when this fact became valid (defaults to created_at)",
					},
					"invalid_at": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 timestamp when this fact ceased to be valid",
					},
					"supersedes_id": map[string]any{
						"type":        "string",
						"description": "Optional ID of an existing memory superseded by this write",
					},
					"source_ref": map[string]any{
						"type":        "string",
						"description": "Originating source reference (e.g. URL, file path, commit, ticket, or conversation ID)",
					},
					"author_profile": map[string]any{
						"type":        "string",
						"description": "Author or agent profile identifier",
					},
					"verified_at": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 verification timestamp (defaults to current UTC time)",
					},
					"dedup_threshold": map[string]any{
						"type":        "number",
						"minimum":     0,
						"maximum":     1,
						"description": "Optional cosine similarity threshold for deduplication (0 disables)",
					},
					"dedup_mode": map[string]any{
						"type":        "string",
						"enum":        []string{"merge", "link"},
						"description": "Optional deduplication mode: merge into existing memory or link via related_id",
					},
					"pinned": map[string]any{
						"type":        "boolean",
						"description": "Pin memory to protect it from automated overwrites, merges, expiration, pruning, and deletion",
					},
					"locked_until": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 timestamp until which writes and deletes require force; empty string clears an existing lock",
					},
					"correction_lock": map[string]any{
						"type":        "boolean",
						"description": "Apply a 7-day write/delete correction lock when locked_until is not specified",
					},
					"force": map[string]any{
						"type":        "boolean",
						"description": "Override pinned or active lock protection when updating an existing memory",
					},
				},
				"required": []string{"bucket", "title", "content", "source_ref", "author_profile"},
			},
		},
		{
			Name:        "memory_history",
			Description: "List archived revisions of a memory and of texts merged into or replaced by it, newest first. Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Memory ID",
					},
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 500,
						"default": 50,
					},
				},
				"required": []string{"id"},
			},
		},
		{
			Name: "memory_downrank",
			Description: "Record a domain-scoped downrank penalty for a memory so it ranks lower in future queries for that domain. " +
				"Disabled unless the server runs with HOLT_MCP_ALLOW_WRITE=1 or -allow-write.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"description": "Memory ID to downrank",
					},
					"domain": map[string]any{
						"type":        "string",
						"description": "Domain tag such as domain:ops",
					},
					"weight": map[string]any{
						"type":             "number",
						"exclusiveMinimum": 0,
						"exclusiveMaximum": 1,
						"description":      "Optional multiplicative downrank penalty in (0, 1) stored on this downrank record",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Optional reason explaining why the memory was unhelpful in this domain",
					},
				},
				"required": []string{"id", "domain"},
			},
		},
	}
}

// Server serves the Holt MCP protocol over newline-delimited JSON-RPC 2.0 streams.
type Server struct {
	cfg    Config
	client *http.Client
}

// NewServer creates a new MCP Server with normalized configuration defaults.
func NewServer(cfg Config) *Server {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultURL
	}
	harness := strings.TrimSpace(cfg.Harness)
	if harness == "" {
		harness = DefaultHarness
	}
	cfg.BaseURL = base
	cfg.Harness = harness

	client := cfg.HTTPClient
	if client == nil {
		var transport http.RoundTripper
		if baseTransport, ok := http.DefaultTransport.(*http.Transport); ok && baseTransport != nil {
			cloned := baseTransport.Clone()
			cloned.MaxIdleConns = 128
			cloned.MaxIdleConnsPerHost = 64
			transport = cloned
		}
		client = &http.Client{
			Timeout:   DefaultHTTPTimeout,
			Transport: transport,
		}
	}
	return &Server{
		cfg:    cfg,
		client: client,
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 messages from in and writes
// responses to out until EOF or context cancellation.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := s.HandleLine(ctx, line); resp != nil {
				data, merr := json.Marshal(resp)
				if merr != nil {
					return fmt.Errorf("marshal response: %w", merr)
				}
				data = append(data, '\n')
				if _, werr := out.Write(data); werr != nil {
					return fmt.Errorf("write response: %w", werr)
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read input: %w", err)
		}
	}
}

// HandleLine parses a single raw JSON-RPC 2.0 line and dispatches it.
// It returns nil for blank lines and notifications.
func (s *Server) HandleLine(ctx context.Context, raw []byte) *Response {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if !json.Valid(trimmed) {
		return errorResponse(json.RawMessage("null"), codeParseError, "parse error")
	}
	if trimmed[0] != '{' {
		return errorResponse(json.RawMessage("null"), codeInvalidRequest, "invalid request")
	}
	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return errorResponse(json.RawMessage("null"), codeInvalidRequest, "invalid request")
	}
	return s.HandleRequest(ctx, req)
}

// HandleRequest handles a parsed JSON-RPC 2.0 request.
// Notifications (messages without an id) return nil.
func (s *Server) HandleRequest(ctx context.Context, req Request) *Response {
	if len(bytes.TrimSpace(req.ID)) == 0 {
		return nil
	}

	switch req.Method {
	case "initialize":
		return okResponse(req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
		})
	case "ping":
		return okResponse(req.ID, map[string]any{})
	case "tools/list":
		return okResponse(req.ID, map[string]any{"tools": Tools()})
	case "tools/call":
		return s.handleToolCall(ctx, req.ID, req.Params)
	default:
		return errorResponse(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func okResponse(id json.RawMessage, result any) *Response {
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

func errorResponse(id json.RawMessage, code int, message string) *Response {
	return &Response{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	}
}

func toolTextResponse(id json.RawMessage, text string, isError bool) *Response {
	result := map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": text,
			},
		},
	}
	if isError {
		result["isError"] = true
	}
	return okResponse(id, result)
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) handleToolCall(ctx context.Context, id json.RawMessage, rawParams json.RawMessage) *Response {
	trimmedParams := bytes.TrimSpace(rawParams)
	if len(trimmedParams) == 0 || bytes.Equal(trimmedParams, []byte("null")) {
		return errorResponse(id, codeInvalidParams, "params must be an object")
	}
	if trimmedParams[0] != '{' {
		return errorResponse(id, codeInvalidParams, "params must be an object")
	}

	var params callParams
	if err := json.Unmarshal(trimmedParams, &params); err != nil {
		return errorResponse(id, codeInvalidParams, "invalid params: "+err.Error())
	}

	rawArgs := bytes.TrimSpace(params.Arguments)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		rawArgs = []byte("{}")
	} else if rawArgs[0] != '{' {
		return errorResponse(id, codeInvalidParams, "arguments must be an object")
	}

	var (
		payload any
		err     error
		rpcErr  *RPCError
	)

	switch params.Name {
	case "memory_search":
		payload, err, rpcErr = s.callMemorySearch(ctx, rawArgs)
	case "memory_list":
		payload, err, rpcErr = s.callMemoryList(ctx, rawArgs)
	case "memory_index":
		payload, err, rpcErr = s.callMemoryIndex(ctx, rawArgs)
	case "memory_fetch":
		payload, err, rpcErr = s.callMemoryFetch(ctx, rawArgs)
	case "memory_add":
		payload, err, rpcErr = s.callMemoryAdd(ctx, rawArgs)
	case "memory_history":
		payload, err, rpcErr = s.callMemoryHistory(ctx, rawArgs)
	case "memory_downrank":
		payload, err, rpcErr = s.callMemoryDownrank(ctx, rawArgs)
	default:
		return errorResponse(id, codeInvalidParams, "unknown tool: "+params.Name)
	}

	if s.cfg.Telemetry != nil && rpcErr == nil {
		s.cfg.Telemetry(telemetry.EventMCPToolCall)
	}

	if rpcErr != nil {
		return errorResponse(id, rpcErr.Code, rpcErr.Message)
	}
	if err != nil {
		return toolTextResponse(id, err.Error(), true)
	}

	formatted, merr := json.MarshalIndent(payload, "", "  ")
	if merr != nil {
		return toolTextResponse(id, "failed to encode tool response: "+merr.Error(), true)
	}
	return toolTextResponse(id, string(formatted), false)
}

func decodeToolArgs(raw json.RawMessage, dst any) *RPCError {
	if err := json.Unmarshal(raw, dst); err != nil {
		return &RPCError{
			Code:    codeInvalidParams,
			Message: "invalid arguments: " + err.Error(),
		}
	}
	return nil
}

type searchArgs struct {
	Query               string   `json:"query"`
	Bucket              string   `json:"bucket"`
	Scope               string   `json:"scope"`
	Profile             string   `json:"profile"`
	AllScopes           bool     `json:"all_scopes"`
	Tier                string   `json:"tier"`
	AsOf                string   `json:"as_of"`
	IncludeInvalid      bool     `json:"include_invalid"`
	IncludeArchived     bool     `json:"include_archived"`
	Limit               *int     `json:"limit"`
	RRFK                *int     `json:"rrf_k"`
	RecencyHalfLifeDays *float64 `json:"recency_half_life_days"`
	Domain              string   `json:"domain"`
	DownrankWeight      *float64 `json:"downrank_weight"`
}

func (s *Server) callMemorySearch(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args searchArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	if strings.TrimSpace(args.Query) == "" {
		return nil, newToolError("query is required; use memory_list for recent items"), nil
	}
	limit := 10
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > 100 {
			return nil, newToolError("limit must be between 1 and 100"), nil
		}
		limit = *args.Limit
	}
	q := url.Values{}
	q.Set("q", args.Query)
	q.Set("limit", strconv.Itoa(limit))
	if b := strings.TrimSpace(args.Bucket); b != "" {
		q.Set("bucket", b)
	}
	if sc := strings.TrimSpace(args.Scope); sc != "" {
		q.Set("scope", sc)
	}
	if p := strings.TrimSpace(args.Profile); p != "" {
		q.Set("profile", p)
	}
	if args.AllScopes {
		q.Set("all_scopes", "true")
	}
	if tier := strings.TrimSpace(args.Tier); tier != "" {
		q.Set("tier", tier)
	}
	if asOf := strings.TrimSpace(args.AsOf); asOf != "" {
		q.Set("as_of", asOf)
	}
	if args.IncludeInvalid {
		q.Set("include_invalid", "true")
	}
	if args.IncludeArchived {
		q.Set("include_archived", "true")
	}
	if args.RRFK != nil {
		if *args.RRFK < 1 {
			return nil, newToolError("rrf_k must be >= 1"), nil
		}
		q.Set("rrf_k", strconv.Itoa(*args.RRFK))
	}
	if args.RecencyHalfLifeDays != nil {
		if *args.RecencyHalfLifeDays < 0 || math.IsNaN(*args.RecencyHalfLifeDays) || math.IsInf(*args.RecencyHalfLifeDays, 0) {
			return nil, newToolError("recency_half_life_days must be >= 0"), nil
		}
		q.Set("recency_half_life_days", strconv.FormatFloat(*args.RecencyHalfLifeDays, 'f', -1, 64))
	}
	if dom := strings.TrimSpace(args.Domain); dom != "" {
		q.Set("domain", dom)
	}
	if args.DownrankWeight != nil {
		w := *args.DownrankWeight
		if w <= 0 || w >= 1 || math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, newToolError("downrank_weight must be strictly between 0 and 1"), nil
		}
		q.Set("downrank_weight", strconv.FormatFloat(w, 'f', -1, 64))
	}
	res, err := s.httpCall(ctx, http.MethodGet, "/memories/search?"+q.Encode(), nil)
	return res, err, nil
}

type listArgs struct {
	Bucket    string `json:"bucket"`
	Scope     string `json:"scope"`
	Profile   string `json:"profile"`
	AllScopes bool   `json:"all_scopes"`
	Limit     *int   `json:"limit"`
}

func (s *Server) callMemoryList(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args listArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	limit := 20
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > 100 {
			return nil, newToolError("limit must be between 1 and 100"), nil
		}
		limit = *args.Limit
	}
	q := url.Values{}
	q.Set("q", "")
	q.Set("limit", strconv.Itoa(limit))
	if b := strings.TrimSpace(args.Bucket); b != "" {
		q.Set("bucket", b)
	}
	if sc := strings.TrimSpace(args.Scope); sc != "" {
		q.Set("scope", sc)
	}
	if p := strings.TrimSpace(args.Profile); p != "" {
		q.Set("profile", p)
	}
	if args.AllScopes {
		q.Set("all_scopes", "true")
	}
	res, err := s.httpCall(ctx, http.MethodGet, "/memories/search?"+q.Encode(), nil)
	return res, err, nil
}

type indexArgs struct {
	Query           string   `json:"query"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Profile         string   `json:"profile"`
	AllScopes       bool     `json:"all_scopes"`
	Tier            string   `json:"tier"`
	AsOf            string   `json:"as_of"`
	IncludeInvalid  bool     `json:"include_invalid"`
	IncludeArchived bool     `json:"include_archived"`
	Tag             string   `json:"tag"`
	Limit           *int     `json:"limit"`
	Offset          *int     `json:"offset"`
	Domain          string   `json:"domain"`
	DownrankWeight  *float64 `json:"downrank_weight"`
}

func (s *Server) callMemoryIndex(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args indexArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	limit := 50
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > 200 {
			return nil, newToolError("limit must be between 1 and 200"), nil
		}
		limit = *args.Limit
	}
	offset := 0
	if args.Offset != nil {
		if *args.Offset < 0 {
			return nil, newToolError("offset must be >= 0"), nil
		}
		offset = *args.Offset
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	if qs := strings.TrimSpace(args.Query); qs != "" {
		q.Set("q", qs)
	}
	if b := strings.TrimSpace(args.Bucket); b != "" {
		q.Set("bucket", b)
	}
	if sc := strings.TrimSpace(args.Scope); sc != "" {
		q.Set("scope", sc)
	}
	if p := strings.TrimSpace(args.Profile); p != "" {
		q.Set("profile", p)
	}
	if args.AllScopes {
		q.Set("all_scopes", "true")
	}
	if tier := strings.TrimSpace(args.Tier); tier != "" {
		q.Set("tier", tier)
	}
	if asOf := strings.TrimSpace(args.AsOf); asOf != "" {
		q.Set("as_of", asOf)
	}
	if args.IncludeInvalid {
		q.Set("include_invalid", "true")
	}
	if args.IncludeArchived {
		q.Set("include_archived", "true")
	}
	if tg := strings.TrimSpace(args.Tag); tg != "" {
		q.Set("tag", tg)
	}
	if dom := strings.TrimSpace(args.Domain); dom != "" {
		q.Set("domain", dom)
	}
	if args.DownrankWeight != nil {
		w := *args.DownrankWeight
		if w <= 0 || w >= 1 || math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, newToolError("downrank_weight must be strictly between 0 and 1"), nil
		}
		q.Set("downrank_weight", strconv.FormatFloat(w, 'f', -1, 64))
	}
	res, err := s.httpCall(ctx, http.MethodGet, "/memories/index?"+q.Encode(), nil)
	return res, err, nil
}

type fetchArgs struct {
	IDs []string `json:"ids"`
}

func (s *Server) callMemoryFetch(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args fetchArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	if len(args.IDs) == 0 {
		return nil, newToolError("ids must be a non-empty array of strings"), nil
	}
	res, err := s.httpCall(ctx, http.MethodPost, "/memories/batch", map[string]any{
		"ids": args.IDs,
	})
	return res, err, nil
}

type addArgs struct {
	Bucket         string   `json:"bucket"`
	Scope          string   `json:"scope"`
	Profile        string   `json:"profile"`
	Tier           string   `json:"tier"`
	Title          string   `json:"title"`
	Content        string   `json:"content"`
	Tags           []string `json:"tags"`
	ID             string   `json:"id"`
	TTLSeconds     *int     `json:"ttl_seconds"`
	ValidAt        string   `json:"valid_at"`
	InvalidAt      string   `json:"invalid_at"`
	SupersedesID   string   `json:"supersedes_id"`
	SourceRef      string   `json:"source_ref"`
	AuthorProfile  string   `json:"author_profile"`
	VerifiedAt     string   `json:"verified_at"`
	DedupThreshold *float64 `json:"dedup_threshold"`
	DedupMode      string   `json:"dedup_mode"`
	Pinned         *bool    `json:"pinned"`
	LockedUntil    *string  `json:"locked_until"`
	CorrectionLock bool     `json:"correction_lock"`
	Force          bool     `json:"force"`
}

func (s *Server) callMemoryAdd(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args addArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	if !s.cfg.AllowWrite {
		return nil, newToolError(
			"memory_add is disabled: this server is read-only (set HOLT_MCP_ALLOW_WRITE=1 or pass -allow-write to enable)",
		), nil
	}
	bucket := strings.TrimSpace(args.Bucket)
	if bucket == "" {
		return nil, newToolError("bucket is required"), nil
	}
	title := strings.TrimSpace(args.Title)
	if title == "" {
		return nil, newToolError("title is required"), nil
	}
	content := strings.TrimSpace(args.Content)
	if content == "" {
		return nil, newToolError("content is required"), nil
	}
	sourceRef := strings.TrimSpace(args.SourceRef)
	if sourceRef == "" {
		return nil, newToolError("source_ref is required"), nil
	}
	authorProfile := strings.TrimSpace(args.AuthorProfile)
	if authorProfile == "" {
		return nil, newToolError("author_profile is required"), nil
	}
	verifiedAt := strings.TrimSpace(args.VerifiedAt)
	if verifiedAt == "" {
		verifiedAt = time.Now().UTC().Format(time.RFC3339)
	} else {
		var parsed time.Time
		var err error
		if parsed, err = time.Parse(time.RFC3339, verifiedAt); err != nil {
			if parsed, err = time.Parse(time.RFC3339Nano, verifiedAt); err != nil {
				return nil, newToolError("verified_at must be an RFC3339 timestamp"), nil
			}
		}
		verifiedAt = parsed.UTC().Format(time.RFC3339)
	}
	tier := strings.TrimSpace(args.Tier)
	if tier != "" && tier != "world-fact" && tier != "operational" && tier != "ephemeral" {
		return nil, newToolError("tier must be 'world-fact', 'operational', or 'ephemeral'"), nil
	}
	validAt := strings.TrimSpace(args.ValidAt)
	if validAt != "" {
		var parsed time.Time
		var err error
		if parsed, err = time.Parse(time.RFC3339, validAt); err != nil {
			if parsed, err = time.Parse(time.RFC3339Nano, validAt); err != nil {
				return nil, newToolError("valid_at must be an RFC3339 timestamp"), nil
			}
		}
		validAt = parsed.UTC().Format(time.RFC3339)
	}
	invalidAt := strings.TrimSpace(args.InvalidAt)
	if invalidAt != "" {
		var parsed time.Time
		var err error
		if parsed, err = time.Parse(time.RFC3339, invalidAt); err != nil {
			if parsed, err = time.Parse(time.RFC3339Nano, invalidAt); err != nil {
				return nil, newToolError("invalid_at must be an RFC3339 timestamp"), nil
			}
		}
		invalidAt = parsed.UTC().Format(time.RFC3339)
	}
	if args.DedupThreshold != nil {
		th := *args.DedupThreshold
		if th < 0 || th > 1 || math.IsNaN(th) || math.IsInf(th, 0) {
			return nil, newToolError("dedup_threshold must be between 0 and 1"), nil
		}
	}
	dedupMode := strings.ToLower(strings.TrimSpace(args.DedupMode))
	if dedupMode != "" && dedupMode != "merge" && dedupMode != "link" {
		return nil, newToolError("dedup_mode must be 'merge' or 'link'"), nil
	}
	scope := strings.TrimSpace(args.Scope)
	profile := strings.TrimSpace(args.Profile)
	if scope == "" && profile == "" {
		scope = "global"
	}
	tags := args.Tags
	if tags == nil {
		tags = []string{}
	}
	body := map[string]any{
		"bucket":         bucket,
		"title":          title,
		"content":        content,
		"tags":           tags,
		"source_harness": s.cfg.Harness,
		"source_ref":     sourceRef,
		"author_profile": authorProfile,
		"verified_at":    verifiedAt,
	}
	if scope != "" {
		body["scope"] = scope
	}
	if profile != "" {
		body["profile"] = profile
	}
	if id := strings.TrimSpace(args.ID); id != "" {
		body["id"] = id
	}
	if tier != "" {
		body["tier"] = tier
	}
	if validAt != "" {
		body["valid_at"] = validAt
	}
	if invalidAt != "" {
		body["invalid_at"] = invalidAt
	}
	if supID := strings.TrimSpace(args.SupersedesID); supID != "" {
		body["supersedes_id"] = supID
	}
	if args.TTLSeconds != nil && *args.TTLSeconds > 0 {
		ea := time.Now().UTC().Add(time.Duration(*args.TTLSeconds) * time.Second).Format(time.RFC3339)
		body["expires_at"] = ea
	}
	if args.DedupThreshold != nil {
		body["dedup_threshold"] = *args.DedupThreshold
	}
	if dedupMode != "" {
		body["dedup_mode"] = dedupMode
	}
	if args.Pinned != nil {
		body["pinned"] = *args.Pinned
	}
	if args.LockedUntil != nil {
		body["locked_until"] = *args.LockedUntil
	}
	if args.CorrectionLock {
		body["correction_lock"] = true
	}
	if args.Force {
		body["force"] = true
	}
	res, err := s.httpCall(ctx, http.MethodPost, "/memories", body)
	return res, err, nil
}

type historyArgs struct {
	ID    string `json:"id"`
	Limit *int   `json:"limit"`
}

func (s *Server) callMemoryHistory(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args historyArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, newToolError("id is required"), nil
	}
	path := "/memories/" + url.PathEscape(id) + "/history"
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > 500 {
			return nil, newToolError("limit must be between 1 and 500"), nil
		}
		path += "?limit=" + strconv.Itoa(*args.Limit)
	}
	res, err := s.httpCall(ctx, http.MethodGet, path, nil)
	return res, err, nil
}

type downrankArgs struct {
	ID     string   `json:"id"`
	Domain string   `json:"domain"`
	Weight *float64 `json:"weight"`
	Reason string   `json:"reason"`
}

func (s *Server) callMemoryDownrank(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args downrankArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	if !s.cfg.AllowWrite {
		return nil, newToolError(
			"memory_downrank is disabled: this server is read-only (set HOLT_MCP_ALLOW_WRITE=1 or pass -allow-write to enable)",
		), nil
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, newToolError("id is required"), nil
	}
	domain := strings.TrimSpace(args.Domain)
	if domain == "" {
		return nil, newToolError("domain is required"), nil
	}
	body := map[string]any{
		"domain": domain,
	}
	if args.Weight != nil {
		w := *args.Weight
		if w <= 0 || w >= 1 || math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, newToolError("weight must be strictly between 0 and 1"), nil
		}
		body["weight"] = w
	}
	if reason := strings.TrimSpace(args.Reason); reason != "" {
		body["reason"] = reason
	}
	res, err := s.httpCall(ctx, http.MethodPost, "/memories/"+url.PathEscape(id)+"/downrank", body)
	return res, err, nil
}

func (s *Server) resolveToken() (string, error) {
	if tok := strings.TrimSpace(s.cfg.Token); tok != "" {
		return tok, nil
	}
	if tf := strings.TrimSpace(s.cfg.TokenFile); tf != "" {
		raw, err := os.ReadFile(ExpandHome(tf))
		if err != nil {
			return "", newToolError("cannot read token file: %v", err)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", newToolError("token file is empty")
		}
		return tok, nil
	}
	return "", newToolError("HOLT_TOKEN or HOLT_TOKEN_FILE is not set")
}

func (s *Server) httpCall(ctx context.Context, method, path string, body any) (any, error) {
	token, err := s.resolveToken()
	if err != nil {
		return nil, err
	}

	var reader io.Reader
	if body != nil {
		raw, merr := json.Marshal(body)
		if merr != nil {
			return nil, newToolError("failed to encode request: %v", merr)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, s.cfg.BaseURL+path, reader)
	if err != nil {
		return nil, newToolError("failed to construct request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Holt-Caller", s.cfg.Harness)
	if profile := strings.TrimSpace(s.cfg.Profile); profile != "" {
		req.Header.Set("X-Holt-Profile", profile)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, newToolError("service unreachable at %s: %v", s.cfg.BaseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		detail := extractErrorDetail(rawErr)
		if detail != "" {
			return nil, newToolError("service returned %d: %s", resp.StatusCode, detail)
		}
		return nil, newToolError("service returned %d", resp.StatusCode)
	}

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBodyBytes))
	if err != nil {
		return nil, newToolError("failed to read service response: %v", err)
	}

	var decoded any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		return nil, newToolError("service returned invalid JSON: %v", err)
	}
	return decoded, nil
}

func extractErrorDetail(raw []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && payload.Error != "" {
		return payload.Error
	}
	return strings.TrimSpace(string(raw))
}
