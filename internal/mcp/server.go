package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// ProtocolVersion is the MCP protocol version negotiated during initialize.
	ProtocolVersion = "2024-11-05"
	// ServerName is reported in initialize serverInfo.
	ServerName = "holt"
	// ServerVersion is reported in initialize serverInfo.
	ServerVersion = "1.0.0"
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
	HTTPClient *http.Client
}

// ConfigFromEnv builds a Config from environment variables with defaults.
func ConfigFromEnv() Config {
	return Config{
		BaseURL:    firstNonBlankEnv("MEMORY_SERVICE_URL", "HOLT_URL", DefaultURL),
		Token:      firstNonBlankEnv("MEMORY_SERVICE_TOKEN", "HOLT_TOKEN", ""),
		TokenFile:  firstNonBlankEnv("MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE", ""),
		AllowWrite: strings.TrimSpace(os.Getenv("MEMORY_MCP_ALLOW_WRITE")) == "1",
		Harness:    firstNonBlankEnv("MEMORY_MCP_HARNESS", "HOLT_CALLER", DefaultHarness),
	}
}

func firstNonBlankEnv(primary, fallback, def string) string {
	if v := strings.TrimSpace(os.Getenv(primary)); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv(fallback)); v != "" {
		return v
	}
	return def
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
		"description": "Scope such as global, myproject, backend",
	}
	return []Tool{
		{
			Name: "memory_search",
			Description: "Search shared memories (FTS5, embeddings, entity graph, time and salience). " +
				"Reports weak, abstain, and conflict statuses. By default, outdated results come back marked, behind their replacement; " +
				"with superseded=exclude they are left out, with exceptions (see that parameter), and REPLACES notes name each one not replaced in full. Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search text",
					},
					"bucket": bucketProp,
					"scope":  scopeProp,
					"limit": map[string]any{
						"type":    "integer",
						"minimum": 1,
						"maximum": 100,
						"default": 10,
					},
					"max_tokens": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional token budget for returned results (estimated at 4 characters per token)",
					},
					"superseded": map[string]any{
						"type":        "string",
						"enum":        []string{"demote", "exclude", "include"},
						"default":     "demote",
						"description": "demote (default): outdated results stay, marked, behind their replacement. exclude: memories replaced in full are dropped unnamed; a result marked outdated is left out and listed in replaces on its replacement, unless the question asks why, a conflict involves either note, the rest of it holds the kind of value asked for, its replacement is itself marked, or one of its replacements is absent. include: outdated results stay in rank order, marked. In demote and exclude, a memory replaced in full that would have made the list gives its place to its current replacement, unless that is already there or is dated after the time the question asks about. For questions about history, include keeps older memories in rank order.",
					},
					"abstain": map[string]any{
						"type":        "string",
						"enum":        []string{"signal", "strict", "off"},
						"default":     "signal",
						"description": "signal flags weak evidence with status weak and still returns results; strict returns no results when the query names something the memories never mention; off skips the check",
					},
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
					"bucket": bucketProp,
					"scope":  scopeProp,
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
			Description: "List lightweight memory summaries (two-phase recall, phase 1). Read-only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Optional search text",
					},
					"bucket": bucketProp,
					"scope":  scopeProp,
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
				"MEMORY_MCP_ALLOW_WRITE=1 or -allow-write.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"bucket": bucketProp,
					"scope": map[string]any{
						"type":        "string",
						"default":     "global",
						"description": "Scope such as global, myproject, backend",
					},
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
					"occurred_at": map[string]any{
						"type":        "string",
						"description": "When the fact became true: RFC3339 or YYYY-MM-DD",
					},
					"authority": map[string]any{
						"type":        "string",
						"enum":        []string{"system", "verified", "user", "inferred"},
						"description": "Source authority; defaults to user",
					},
					"supersedes": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "IDs of memories this one replaces",
					},
				},
				"required": []string{"bucket", "title", "content"},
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
		client = &http.Client{Timeout: DefaultHTTPTimeout}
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
	default:
		return errorResponse(id, codeInvalidParams, "unknown tool: "+params.Name)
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
	Query  string `json:"query"`
	Bucket string `json:"bucket"`
	Scope  string `json:"scope"`
	Limit  *int   `json:"limit"`

	MaxTokens  *int   `json:"max_tokens"`
	Superseded string `json:"superseded"`
	Abstain    string `json:"abstain"`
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
	if args.MaxTokens != nil {
		if *args.MaxTokens < 1 {
			return nil, newToolError("max_tokens must be a positive integer"), nil
		}
		q.Set("max_tokens", strconv.Itoa(*args.MaxTokens))
	}
	if v := strings.ToLower(strings.TrimSpace(args.Superseded)); v != "" {
		if v != "demote" && v != "exclude" && v != "include" {
			return nil, newToolError("superseded must be one of demote, exclude, include"), nil
		}
		q.Set("superseded", v)
	}
	if v := strings.ToLower(strings.TrimSpace(args.Abstain)); v != "" {
		if v != "signal" && v != "strict" && v != "off" {
			return nil, newToolError("abstain must be one of signal, strict, off"), nil
		}
		q.Set("abstain", v)
	}
	res, err := s.httpCall(ctx, http.MethodGet, "/memories/search?"+q.Encode(), nil)
	if err != nil {
		return nil, err, nil
	}
	return annotateSearch(res), nil, nil
}

type listArgs struct {
	Bucket string `json:"bucket"`
	Scope  string `json:"scope"`
	Limit  *int   `json:"limit"`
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
	res, err := s.httpCall(ctx, http.MethodGet, "/memories/search?"+q.Encode(), nil)
	return res, err, nil
}

type indexArgs struct {
	Query  string `json:"query"`
	Bucket string `json:"bucket"`
	Scope  string `json:"scope"`
	Tag    string `json:"tag"`
	Limit  *int   `json:"limit"`
	Offset *int   `json:"offset"`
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
	if tg := strings.TrimSpace(args.Tag); tg != "" {
		q.Set("tag", tg)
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
	Bucket     string   `json:"bucket"`
	Scope      string   `json:"scope"`
	Title      string   `json:"title"`
	Content    string   `json:"content"`
	Tags       []string `json:"tags"`
	ID         string   `json:"id"`
	TTLSeconds *int     `json:"ttl_seconds"`
	OccurredAt string   `json:"occurred_at"`
	Authority  string   `json:"authority"`
	Supersedes []string `json:"supersedes"`
}

func (s *Server) callMemoryAdd(ctx context.Context, raw json.RawMessage) (any, error, *RPCError) {
	var args addArgs
	if rpcErr := decodeToolArgs(raw, &args); rpcErr != nil {
		return nil, nil, rpcErr
	}
	if !s.cfg.AllowWrite {
		return nil, newToolError(
			"memory_add is disabled: this server is read-only (set MEMORY_MCP_ALLOW_WRITE=1 or pass -allow-write to enable)",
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
	scope := strings.TrimSpace(args.Scope)
	if scope == "" {
		scope = "global"
	}
	tags := args.Tags
	if tags == nil {
		tags = []string{}
	}
	body := map[string]any{
		"bucket":         bucket,
		"scope":          scope,
		"title":          title,
		"content":        content,
		"tags":           tags,
		"source_harness": s.cfg.Harness,
	}
	if id := strings.TrimSpace(args.ID); id != "" {
		body["id"] = id
	}
	if args.TTLSeconds != nil && *args.TTLSeconds > 0 {
		ea := time.Now().UTC().Add(time.Duration(*args.TTLSeconds) * time.Second).Format(time.RFC3339)
		body["expires_at"] = ea
	}
	if v := strings.TrimSpace(args.OccurredAt); v != "" {
		body["occurred_at"] = v
	}
	if v := strings.TrimSpace(args.Authority); v != "" {
		body["authority"] = v
	}
	if len(args.Supersedes) > 0 {
		body["supersedes"] = args.Supersedes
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
	return "", newToolError("MEMORY_SERVICE_TOKEN or MEMORY_SERVICE_TOKEN_FILE is not set")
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
