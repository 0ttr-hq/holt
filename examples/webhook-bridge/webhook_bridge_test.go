package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFormatEvent(t *testing.T) {
	tests := []struct {
		name    string
		event   WebhookEvent
		want    string
		wantErr string
	}{
		{
			name: "create full",
			event: WebhookEvent{
				Event:     "create",
				MemoryID:  "abc123",
				Title:     "Deploy checklist",
				Bucket:    "team",
				Timestamp: "2026-12-23T09:16:18Z",
			},
			want: "📝 **Created memory** · `team`\nTitle: Deploy checklist\nID: `abc123` · 2026-12-23T09:16:18Z",
		},
		{
			name: "update normalized case and whitespace",
			event: WebhookEvent{
				Event:     " UPDATE ",
				MemoryID:  "mem-42",
				Title:     "Line one\nline   two",
				Bucket:    "personal",
				Timestamp: "2026-12-23T10:00:00Z",
			},
			want: "✏️ **Updated memory** · `personal`\nTitle: Line one line two\nID: `mem-42` · 2026-12-23T10:00:00Z",
		},
		{
			name: "delete without optional fields",
			event: WebhookEvent{
				Event:    "delete",
				MemoryID: "deadbeef",
			},
			want: "🗑️ **Deleted memory**\nID: `deadbeef`",
		},
		{
			name: "create without title defaults to untitled",
			event: WebhookEvent{
				Event:  "create",
				Bucket: "team",
			},
			want: "📝 **Created memory** · `team`\nTitle: (untitled)",
		},
		{
			name: "backticks sanitized inside code spans",
			event: WebhookEvent{
				Event:    "create",
				MemoryID: "id`1",
				Bucket:   "team`prod",
				Title:    "Keep `inline`",
			},
			want: "📝 **Created memory** · `team'prod`\nTitle: Keep `inline`\nID: `id'1`",
		},
		{
			name:    "missing event",
			event:   WebhookEvent{Title: "No event"},
			wantErr: "missing required field: event",
		},
		{
			name:    "unsupported event",
			event:   WebhookEvent{Event: "archive"},
			wantErr: "unsupported event",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := formatEvent(tc.event)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("formatEvent mismatch:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestFormatEventTruncatesLongTitle(t *testing.T) {
	got, err := formatEvent(WebhookEvent{
		Event: "create",
		Title: strings.Repeat("é", 2500),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := utf8.RuneCountInString(got); n != maxMessageRunes {
		t.Fatalf("expected %d runes, got %d", maxMessageRunes, n)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected truncated message to end with ...")
	}
}

const testChannelID = "123456789012345678"

func TestBuildMessagesURL(t *testing.T) {
	got, err := buildMessagesURL("https://chat.example.com/", testChannelID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "https://chat.example.com/api/v1/channels/" + testChannelID + "/messages"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	for _, bad := range []struct {
		url string
		ch  string
	}{
		{"", "123"},
		{"ftp://chat.example.com", "123"},
		{"chat.example.com", "123"},
		{"https://chat.example.com", ""},
		{"https://chat.example.com", "../admin"},
	} {
		if _, err := buildMessagesURL(bad.url, bad.ch); err == nil {
			t.Errorf("expected error for url=%q channel=%q", bad.url, bad.ch)
		}
	}
}

func TestServerForwardsWebhookToFluxer(t *testing.T) {
	var (
		gotMethod  string
		gotPath    string
		gotAuth    string
		gotCT      string
		gotPayload struct {
			Content string `json:"content"`
		}
	)

	fluxerStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode fluxer payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg-1"}`))
	}))
	defer fluxerStub.Close()

	client, err := NewFluxerClient(fluxerStub.URL, testChannelID, "secret-token", 5*time.Second)
	if err != nil {
		t.Fatalf("NewFluxerClient: %v", err)
	}
	srv := NewServer(client, testChannelID, nil)

	body := `{"event":"create","memory_id":"m1","title":"Hello world","bucket":"team","timestamp":"2026-12-23T09:16:18Z"}`
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("expected POST to fluxer, got %s", gotMethod)
	}
	wantPath := "/api/v1/channels/" + testChannelID + "/messages"
	if gotPath != wantPath {
		t.Fatalf("expected path %q, got %q", wantPath, gotPath)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("expected Bearer secret-token, got %q", gotAuth)
	}
	if gotCT != "application/json" {
		t.Fatalf("expected application/json, got %q", gotCT)
	}
	if !strings.Contains(gotPayload.Content, "📝") || !strings.Contains(gotPayload.Content, "Hello world") {
		t.Fatalf("unexpected formatted message: %q", gotPayload.Content)
	}
}

func TestServerRootEndpointAcceptsPost(t *testing.T) {
	calls := 0
	fluxerStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusCreated)
	}))
	defer fluxerStub.Close()

	client, err := NewFluxerClient(fluxerStub.URL, testChannelID, "tok", 5*time.Second)
	if err != nil {
		t.Fatalf("NewFluxerClient: %v", err)
	}
	srv := NewServer(client, testChannelID, nil)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"event":"delete","memory_id":"m9"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if calls != 1 {
		t.Fatalf("expected 1 fluxer call, got %d", calls)
	}
}

func TestServerFluxerFailureReturns502WithoutLeakingToken(t *testing.T) {
	const secret = "super-secret-bot-token"
	fluxerStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"unauthorized"}`))
	}))
	defer fluxerStub.Close()

	client, err := NewFluxerClient(fluxerStub.URL, testChannelID, secret, 5*time.Second)
	if err != nil {
		t.Fatalf("NewFluxerClient: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	srv := NewServer(client, testChannelID, logger)

	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"event":"update","memory_id":"m2","title":"t"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("response leaked bot token")
	}
	if strings.Contains(logBuf.String(), secret) {
		t.Fatalf("logs leaked bot token")
	}
}

func TestServerRoutesAndValidation(t *testing.T) {
	client, err := NewFluxerClient("http://127.0.0.1:1", testChannelID, "tok", 5*time.Second)
	if err != nil {
		t.Fatalf("NewFluxerClient: %v", err)
	}
	srv := NewServer(client, testChannelID, nil)

	tests := []struct {
		name   string
		method string
		path   string
		body   io.Reader
		want   int
	}{
		{"healthz get", http.MethodGet, "/healthz", nil, http.StatusOK},
		{"healthz post", http.MethodPost, "/healthz", nil, http.StatusMethodNotAllowed},
		{"webhook get", http.MethodGet, "/webhook", nil, http.StatusMethodNotAllowed},
		{"root get", http.MethodGet, "/", nil, http.StatusMethodNotAllowed},
		{"unknown path", http.MethodPost, "/nope", strings.NewReader(`{}`), http.StatusNotFound},
		{"invalid json", http.MethodPost, "/webhook", strings.NewReader(`{`), http.StatusBadRequest},
		{"trailing json", http.MethodPost, "/webhook", strings.NewReader(`{"event":"create"}{}`), http.StatusBadRequest},
		{"unsupported event", http.MethodPost, "/webhook", strings.NewReader(`{"event":"noop"}`), http.StatusBadRequest},
		{"oversized body", http.MethodPost, "/webhook", strings.NewReader(`{"event":"create","title":"` + strings.Repeat("a", int(maxRequestBodyBytes)+10) + `"}`), http.StatusRequestEntityTooLarge},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, tc.body)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "tok") {
				t.Fatalf("response unexpectedly contained token")
			}
		})
	}
}

func TestResolveToken(t *testing.T) {
	tok, err := resolveToken("  direct-token  ", "")
	if err != nil || tok != "direct-token" {
		t.Fatalf("expected direct-token, got %q, err=%v", tok, err)
	}

	tmp := t.TempDir()
	path := filepath.Join(tmp, "token")
	if err := os.WriteFile(path, []byte("file-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	tok, err = resolveToken("", path)
	if err != nil || tok != "file-token" {
		t.Fatalf("expected file-token, got %q, err=%v", tok, err)
	}

	emptyPath := filepath.Join(tmp, "empty")
	if err := os.WriteFile(emptyPath, []byte("  \n"), 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if _, err := resolveToken("", emptyPath); err == nil {
		t.Fatalf("expected error for empty token file")
	}

	if _, err := resolveToken("", ""); err == nil {
		t.Fatalf("expected error when no token configured")
	}
}

func TestRunRequiresToken(t *testing.T) {
	t.Setenv("FLUXER_BOT_TOKEN", "")
	t.Setenv("FLUXER_BOT_TOKEN_FILE", "")
	var stderr bytes.Buffer
	code := run([]string{"--port", "8793"}, &stderr)
	if code != 1 {
		t.Fatalf("expected exit code 1, got %d (stderr=%s)", code, stderr.String())
	}
}
