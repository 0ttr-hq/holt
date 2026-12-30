package cloud

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/store"
)

// deterministicEmbedder maps text tokens into a fixed-dimension normalized
// vector so local and remote stores compute identical cosine similarities.
type deterministicEmbedder struct {
	dims int
}

var embedWordRE = regexp.MustCompile(`[a-z0-9]+`)

func (d deterministicEmbedder) Embed(_ context.Context, text string) ([]float64, error) {
	dims := d.dims
	if dims <= 0 {
		dims = 32
	}
	vec := make([]float64, dims)
	words := embedWordRE.FindAllString(strings.ToLower(text), -1)
	if len(words) == 0 {
		return nil, nil
	}
	for _, w := range words {
		h := fnv.New32a()
		_, _ = h.Write([]byte(w))
		idx := int(h.Sum32() % uint32(dims))
		vec[idx] += 1.0
	}
	var sumSq float64
	for _, v := range vec {
		sumSq += v * v
	}
	norm := math.Sqrt(sumSq)
	if norm == 0 {
		return nil, nil
	}
	for i := range vec {
		vec[i] /= norm
	}
	return vec, nil
}

// mockCloudServer wraps a real store.Store + api.NewServer and adds Holt
// Cloud's POST /api/import NDJSON bulk endpoint.
type mockCloudServer struct {
	store           *store.Store
	apiHandler      *api.Server
	authToken       string
	mu              sync.Mutex
	importBatches   int
	idempotencyKeys []string
	disableImport   bool
}

func newMockCloudServer(t *testing.T, authToken string, embedder deterministicEmbedder, withEmbedder bool) (*mockCloudServer, *httptest.Server) {
	t.Helper()
	remoteDB := filepath.Join(t.TempDir(), "remote-cloud.db")
	var st *store.Store
	var err error
	if withEmbedder {
		st, err = store.Open(remoteDB, embedder)
	} else {
		st, err = store.Open(remoteDB, nil)
	}
	if err != nil {
		t.Fatalf("open remote store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := &mockCloudServer{
		store:      st,
		apiHandler: api.NewServer(st, authToken, nil),
		authToken:  authToken,
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts
}

func (m *mockCloudServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/import" {
		if m.disableImport {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not found"}`)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		const prefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) || subtle.ConstantTimeCompare([]byte(auth[len(prefix):]), []byte(m.authToken)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		key := strings.TrimSpace(r.Header.Get("X-Holt-Idempotency-Key"))
		if key == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"missing X-Holt-Idempotency-Key"}`)
			return
		}

		scanner := bufio.NewScanner(r.Body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		imported := 0
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var rec ExportRecord
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"error":"invalid ndjson line: %s"}`, err.Error()))
				return
			}
			pinned := rec.Pinned
			_, _, err := m.store.UpsertMemory(r.Context(), store.UpsertInput{
				ID:            rec.ID,
				Bucket:        rec.Bucket,
				Scope:         rec.Scope,
				Tier:          rec.Tier,
				Title:         rec.Title,
				Content:       rec.Content,
				Tags:          rec.Tags,
				SourceHarness: rec.SourceHarness,
				SourceRef:     rec.SourceRef,
				AuthorProfile: rec.AuthorProfile,
				VerifiedAt:    rec.VerifiedAt,
				ExpiresAt:     rec.ExpiresAt,
				ValidAt:       rec.ValidAt,
				InvalidAt:     rec.InvalidAt,
				Pinned:        &pinned,
				Force:         rec.Force || rec.Pinned,
			})
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"error":%q}`, err.Error()))
				return
			}
			imported++
		}
		if err := scanner.Err(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		m.mu.Lock()
		m.importBatches++
		m.idempotencyKeys = append(m.idempotencyKeys, key)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"imported": imported,
		})
		return
	}

	m.apiHandler.ServeHTTP(w, r)
}

func seedLocalDB(t *testing.T, withEmbedder bool) (string, deterministicEmbedder, []string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "local.db")
	emb := deterministicEmbedder{dims: 32}

	var st *store.Store
	var err error
	if withEmbedder {
		st, err = store.Open(dbPath, emb)
	} else {
		st, err = store.Open(dbPath, nil)
	}
	if err != nil {
		t.Fatalf("open local store: %v", err)
	}

	ctx := context.Background()
	pinnedTrue := true
	past := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)

	seeds := []store.UpsertInput{
		{
			ID:            "mem-alpha-01",
			Bucket:        "team",
			Scope:         "backend",
			Title:         "Postgres vacuum tuning checklist",
			Content:       "Configure autovacuum scale factor and analyze thresholds for high-churn Postgres tables.",
			Tags:          []string{"postgres", "database", "domain:infra"},
			SourceHarness: "cli",
			SourceRef:     "docs/db.md#vacuum",
			AuthorProfile: "sre",
			Tier:          store.TierWorldFact,
			Pinned:        &pinnedTrue,
		},
		{
			ID:            "mem-beta-02",
			Bucket:        "team",
			Scope:         "frontend",
			Title:         "Canvas rendering frame budget",
			Content:       "Keep WebGL shader compilation off the main frame loop to hold 60fps animations.",
			Tags:          []string{"webgl", "rendering", "domain:ui"},
			SourceHarness: "mcp",
			SourceRef:     "docs/ui.md#canvas",
			AuthorProfile: "frontend-eng",
			Tier:          store.TierOperational,
		},
		{
			ID:            "mem-gamma-03",
			Bucket:        "personal",
			Scope:         "profile:alice",
			Title:         "Kubernetes ingress TLS rotation",
			Content:       "Renew wildcard certificates with cert-manager and verify ingress secret propagation.",
			Tags:          []string{"kubernetes", "tls", "domain:security"},
			SourceHarness: "cli",
			SourceRef:     "runbooks/tls.md",
			AuthorProfile: "alice",
			Tier:          store.TierWorldFact,
		},
		{
			ID:            "mem-delta-04",
			Bucket:        "team",
			Scope:         "search",
			Title:         "SQLite FTS5 tokenizer behavior",
			Content:       "Unicode61 tokenizer folds diacritics and splits punctuation for fast BM25 retrieval.",
			Tags:          []string{"sqlite", "fts5", "domain:search"},
			SourceHarness: "cli",
			SourceRef:     "docs/search.md",
			AuthorProfile: "search-eng",
			Tier:          store.TierWorldFact,
		},
		{
			ID:            "mem-expired-99",
			Bucket:        "team",
			Scope:         "temp",
			Title:         "Expired temporary scratch note",
			Content:       "This expired memory should never be uploaded during sync.",
			Tags:          []string{"temp"},
			SourceHarness: "cli",
			ExpiresAt:     &past,
		},
	}

	var activeIDs []string
	for _, in := range seeds {
		if _, _, err := st.UpsertMemory(ctx, in); err != nil {
			t.Fatalf("seed %s: %v", in.ID, err)
		}
		if in.ExpiresAt == nil {
			activeIDs = append(activeIDs, in.ID)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seeded local store: %v", err)
	}
	return dbPath, emb, activeIDs
}

func TestCredentialsStoragePermissionsAndSchema(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", ".holt")
	path := filepath.Join(dir, "credentials.json")

	saved, err := SaveCredentials(path, Credentials{
		CloudURL: "https://holt-cloud.0ttr.com/",
		Token:    "secret-tok-12345",
		Email:    "dev@example.com",
		Plan:     "Free",
	})
	if err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	if saved != path {
		t.Fatalf("saved path=%q want %q", saved, path)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat parent dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir mode=%o want 0700", perm)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat credentials file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file mode=%o want 0600", perm)
	}

	loaded, err := LoadCredentials(path)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.CloudURL != DefaultCloudURL {
		t.Fatalf("cloud_url=%q want %q", loaded.CloudURL, DefaultCloudURL)
	}
	if loaded.Token != "secret-tok-12345" {
		t.Fatalf("token mismatch: got %q", loaded.Token)
	}
	if loaded.Email != "dev@example.com" || loaded.Plan != "Free" {
		t.Fatalf("unexpected metadata: %+v", loaded)
	}
	if _, err := time.Parse(time.RFC3339, loaded.UpdatedAt); err != nil {
		t.Fatalf("updated_at=%q is not RFC3339: %v", loaded.UpdatedAt, err)
	}

	// Verify UpgradeURLForCloud rules.
	if got := UpgradeURLForCloud(DefaultCloudURL, ""); got != DefaultUpgradeURL {
		t.Fatalf("default upgrade url=%q want %q", got, DefaultUpgradeURL)
	}
	if got := UpgradeURLForCloud("https://custom.holt.example", ""); got != "https://custom.holt.example/dashboard/billing" {
		t.Fatalf("custom cloud upgrade url=%q", got)
	}
	if got := UpgradeURLForCloud("https://custom.holt.example", "https://billing.example/pro"); got != "https://billing.example/pro" {
		t.Fatalf("explicit upgrade url=%q", got)
	}
}

func TestLoginBrowserCallbackEndToEnd(t *testing.T) {
	const secretToken = "holt-secret-bearer-token-do-not-print"

	_, cloudServer := newMockCloudServer(t, secretToken, deterministicEmbedder{dims: 16}, false)
	credsPath := filepath.Join(t.TempDir(), ".holt", "credentials.json")

	var statusBuf bytes.Buffer
	callbackErrCh := make(chan error, 1)

	opener := func(authURL string) error {
		go func() {
			parsed, err := url.Parse(authURL)
			if err != nil {
				callbackErrCh <- fmt.Errorf("parse authURL: %w", err)
				return
			}
			if parsed.Path != "/cli/login" {
				callbackErrCh <- fmt.Errorf("unexpected auth path %q", parsed.Path)
				return
			}
			cbURL := parsed.Query().Get("callback")
			state := parsed.Query().Get("state")
			if cbURL == "" || len(state) != 64 {
				callbackErrCh <- fmt.Errorf("invalid callback=%q stateLen=%d", cbURL, len(state))
				return
			}

			// 1. CSRF state mismatch must return HTTP 400 and keep server listening.
			badStateResp, err := http.Get(cbURL + "?state=wrong-state&token=" + url.QueryEscape(secretToken))
			if err != nil {
				callbackErrCh <- fmt.Errorf("bad state request: %w", err)
				return
			}
			_ = badStateResp.Body.Close()
			if badStateResp.StatusCode != http.StatusBadRequest {
				callbackErrCh <- fmt.Errorf("bad state status=%d want 400", badStateResp.StatusCode)
				return
			}

			// 2. Empty token must return HTTP 400 and keep server listening.
			emptyTokResp, err := http.Get(cbURL + "?state=" + url.QueryEscape(state) + "&token=")
			if err != nil {
				callbackErrCh <- fmt.Errorf("empty token request: %w", err)
				return
			}
			_ = emptyTokResp.Body.Close()
			if emptyTokResp.StatusCode != http.StatusBadRequest {
				callbackErrCh <- fmt.Errorf("empty token status=%d want 400", emptyTokResp.StatusCode)
				return
			}

			// 3. Valid callback must return HTTP 200 HTML page.
			validResp, err := http.Get(cbURL + "?state=" + url.QueryEscape(state) +
				"&token=" + url.QueryEscape(secretToken) +
				"&email=" + url.QueryEscape("user@example.com") +
				"&plan=Free")
			if err != nil {
				callbackErrCh <- fmt.Errorf("valid callback request: %w", err)
				return
			}
			body, _ := io.ReadAll(validResp.Body)
			_ = validResp.Body.Close()
			if validResp.StatusCode != http.StatusOK {
				callbackErrCh <- fmt.Errorf("valid callback status=%d want 200", validResp.StatusCode)
				return
			}
			if !strings.Contains(validResp.Header.Get("Content-Type"), "text/html") {
				callbackErrCh <- fmt.Errorf("expected text/html response, got %q", validResp.Header.Get("Content-Type"))
				return
			}
			if !strings.Contains(string(body), "Authentication succeeded") {
				callbackErrCh <- fmt.Errorf("unexpected HTML body: %s", string(body))
				return
			}
			callbackErrCh <- nil
		}()
		return nil
	}

	res, err := Login(context.Background(), LoginOptions{
		CloudURL:        cloudServer.URL,
		CredentialsFile: credsPath,
		Timeout:         10 * time.Second,
		OpenBrowser:     opener,
		StatusWriter:    &statusBuf,
	})
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if cbErr := <-callbackErrCh; cbErr != nil {
		t.Fatalf("callback assertions failed: %v", cbErr)
	}

	if !res.Authenticated || res.Email != "user@example.com" || res.Plan != "Free" {
		t.Fatalf("unexpected LoginResult: %+v", res)
	}

	// Verify file written with mode 0600 and contains token.
	info, err := os.Stat(credsPath)
	if err != nil {
		t.Fatalf("stat credentials: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credentials mode=%o want 0600", perm)
	}
	loaded, err := LoadCredentials(credsPath)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.Token != secretToken {
		t.Fatalf("saved token mismatch")
	}

	// Verify raw token is NEVER printed to status, text output, or JSON output.
	var textOut, jsonOut bytes.Buffer
	res.FormatText(&textOut)
	if err := res.FormatJSON(&jsonOut); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	for name, content := range map[string]string{
		"status": statusBuf.String(),
		"text":   textOut.String(),
		"json":   jsonOut.String(),
	} {
		if strings.Contains(content, secretToken) {
			t.Fatalf("%s output leaked raw bearer token: %s", name, content)
		}
	}
}

func TestLoginPostJSONCallbackAndRejectedTokenNotSaved(t *testing.T) {
	const validToken = "valid-cloud-token-xyz"
	_, cloudServer := newMockCloudServer(t, validToken, deterministicEmbedder{dims: 16}, false)

	t.Run("POST JSON callback succeeds", func(t *testing.T) {
		credsPath := filepath.Join(t.TempDir(), "creds.json")
		opener := func(authURL string) error {
			go func() {
				parsed, _ := url.Parse(authURL)
				cbURL := parsed.Query().Get("callback")
				state := parsed.Query().Get("state")
				body, _ := json.Marshal(map[string]string{
					"state": state,
					"token": validToken,
					"email": "post@example.com",
					"plan":  "Pro",
				})
				resp, err := http.Post(cbURL, "application/json", bytes.NewReader(body))
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		}
		res, err := Login(context.Background(), LoginOptions{
			CloudURL:        cloudServer.URL,
			CredentialsFile: credsPath,
			Timeout:         10 * time.Second,
			OpenBrowser:     opener,
		})
		if err != nil {
			t.Fatalf("Login POST JSON failed: %v", err)
		}
		if res.Email != "post@example.com" || res.Plan != "Pro" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("invalid token rejected by cloud server is not saved", func(t *testing.T) {
		credsPath := filepath.Join(t.TempDir(), "should-not-exist.json")
		_, err := Login(context.Background(), LoginOptions{
			CloudURL:        cloudServer.URL,
			CredentialsFile: credsPath,
			Token:           "wrong-token",
			Timeout:         10 * time.Second,
		})
		if err == nil {
			t.Fatalf("expected error for unauthorized token")
		}
		if strings.Contains(err.Error(), "wrong-token") {
			t.Fatalf("error leaked raw token: %v", err)
		}
		if _, statErr := os.Stat(credsPath); !os.IsNotExist(statErr) {
			t.Fatalf("credentials file must not be created on failed verification, statErr=%v", statErr)
		}
	})
}

func TestSyncIdempotentUploadWithFTSAndVectorParity(t *testing.T) {
	const authToken = "sync-integration-token"
	localDB, emb, activeIDs := seedLocalDB(t, true)
	mockCloud, cloudServer := newMockCloudServer(t, authToken, emb, true)

	opts := SyncOptions{
		DBPath:    localDB,
		CloudURL:  cloudServer.URL,
		Token:     authToken,
		BatchSize: 2,
		Timeout:   30 * time.Second,
	}

	// First sync run.
	res1, err := Sync(context.Background(), opts)
	if err != nil {
		t.Fatalf("first Sync failed: %v", err)
	}
	if res1.TotalLocal != len(activeIDs) || res1.Uploaded != len(activeIDs) {
		t.Fatalf("first sync counts: total=%d uploaded=%d want %d", res1.TotalLocal, res1.Uploaded, len(activeIDs))
	}
	if res1.WithEmbeddings != len(activeIDs) {
		t.Fatalf("with_embeddings=%d want %d", res1.WithEmbeddings, len(activeIDs))
	}
	if res1.UploadMode != "import" || res1.BatchesUploaded != 2 {
		t.Fatalf("unexpected upload mode/batches: %+v", res1)
	}
	if res1.Parity.Status != "passed" || res1.Parity.FTSStatus != "passed" || res1.Parity.VectorStatus != "passed" {
		t.Fatalf("expected passed parity, got %+v", res1.Parity)
	}
	if res1.Parity.FTSChecked == 0 || res1.Parity.VectorCheck == 0 {
		t.Fatalf("expected non-zero FTS and vector queries checked, got %+v", res1.Parity)
	}

	remoteCount1, err := mockCloud.store.Count(context.Background())
	if err != nil {
		t.Fatalf("remote Count after first sync: %v", err)
	}
	if remoteCount1 != len(activeIDs) {
		t.Fatalf("remote count after first sync=%d want %d (expired must be excluded)", remoteCount1, len(activeIDs))
	}

	// Directly compare local vs remote FTS5 and vector search results.
	localStore, err := store.Open(localDB, emb)
	if err != nil {
		t.Fatalf("reopen local store with embedder: %v", err)
	}
	defer func() { _ = localStore.Close() }()

	for _, query := range []string{"Postgres vacuum", "WebGL shader canvas", "SQLite FTS5 tokenizer"} {
		for _, mode := range []string{"fts", "vector"} {
			localRes, err := localStore.Search(context.Background(), store.SearchParams{
				Query:     query,
				Mode:      mode,
				Limit:     10,
				AllScopes: true,
				NoTrack:   true,
			})
			if err != nil {
				t.Fatalf("local %s search(%q): %v", mode, query, err)
			}
			remoteRes, err := mockCloud.store.Search(context.Background(), store.SearchParams{
				Query:     query,
				Mode:      mode,
				Limit:     10,
				AllScopes: true,
				NoTrack:   true,
			})
			if err != nil {
				t.Fatalf("remote %s search(%q): %v", mode, query, err)
			}
			if len(localRes.Results) == 0 || len(localRes.Results) != len(remoteRes.Results) {
				t.Fatalf("%s search(%q) count mismatch: local=%d remote=%d", mode, query, len(localRes.Results), len(remoteRes.Results))
			}
			for i := range localRes.Results {
				if localRes.Results[i].ID != remoteRes.Results[i].ID {
					t.Fatalf("%s search(%q) rank %d mismatch: local=%s remote=%s", mode, query, i, localRes.Results[i].ID, remoteRes.Results[i].ID)
				}
			}
		}
	}

	// Second sync run on the exact same DB must be completely idempotent.
	mockCloud.mu.Lock()
	firstKeys := append([]string(nil), mockCloud.idempotencyKeys...)
	mockCloud.idempotencyKeys = nil
	mockCloud.mu.Unlock()

	res2, err := Sync(context.Background(), opts)
	if err != nil {
		t.Fatalf("second Sync failed: %v", err)
	}
	if res2.Parity.Status != "passed" || res2.Parity.FTSStatus != "passed" || res2.Parity.VectorStatus != "passed" {
		t.Fatalf("second sync parity failed: %+v", res2.Parity)
	}

	remoteCount2, err := mockCloud.store.Count(context.Background())
	if err != nil {
		t.Fatalf("remote Count after second sync: %v", err)
	}
	if remoteCount2 != remoteCount1 {
		t.Fatalf("duplicate records detected on second sync: before=%d after=%d", remoteCount1, remoteCount2)
	}

	mockCloud.mu.Lock()
	secondKeys := append([]string(nil), mockCloud.idempotencyKeys...)
	mockCloud.mu.Unlock()
	if len(firstKeys) != len(secondKeys) {
		t.Fatalf("idempotency key count mismatch: %v vs %v", firstKeys, secondKeys)
	}
	for i := range firstKeys {
		if firstKeys[i] != secondKeys[i] {
			t.Fatalf("batch %d idempotency key changed between runs: %s vs %s", i, firstKeys[i], secondKeys[i])
		}
	}
}

func TestSyncFallbackToMemoriesEndpointAndNoEmbeddings(t *testing.T) {
	const authToken = "fallback-token"

	t.Run("automatic fallback to POST /memories when /api/import returns 404", func(t *testing.T) {
		localDB, emb, activeIDs := seedLocalDB(t, true)
		mockCloud, cloudServer := newMockCloudServer(t, authToken, emb, true)
		mockCloud.disableImport = true

		opts := SyncOptions{
			DBPath:    localDB,
			CloudURL:  cloudServer.URL,
			Token:     authToken,
			BatchSize: 2,
			Timeout:   30 * time.Second,
		}
		res1, err := Sync(context.Background(), opts)
		if err != nil {
			t.Fatalf("fallback sync 1 failed: %v", err)
		}
		if res1.UploadMode != "memories_fallback" {
			t.Fatalf("upload_mode=%q want memories_fallback", res1.UploadMode)
		}
		if res1.Parity.Status != "passed" || res1.Parity.FTSStatus != "passed" || res1.Parity.VectorStatus != "passed" {
			t.Fatalf("unexpected parity: %+v", res1.Parity)
		}

		// Re-run to verify idempotent fallback (including pinned memory).
		res2, err := Sync(context.Background(), opts)
		if err != nil {
			t.Fatalf("fallback sync 2 failed: %v", err)
		}
		if res2.Parity.Status != "passed" {
			t.Fatalf("fallback sync 2 parity=%+v", res2.Parity)
		}
		cnt, _ := mockCloud.store.Count(context.Background())
		if cnt != len(activeIDs) {
			t.Fatalf("remote count=%d want %d", cnt, len(activeIDs))
		}
	})

	t.Run("local DB with no embeddings skips vector parity and passes FTS5", func(t *testing.T) {
		localDB, emb, activeIDs := seedLocalDB(t, false)
		_, cloudServer := newMockCloudServer(t, authToken, emb, false)

		res, err := Sync(context.Background(), SyncOptions{
			DBPath:   localDB,
			CloudURL: cloudServer.URL,
			Token:    authToken,
			Timeout:  30 * time.Second,
		})
		if err != nil {
			t.Fatalf("no-embedding sync failed: %v", err)
		}
		if res.Uploaded != len(activeIDs) {
			t.Fatalf("uploaded=%d want %d", res.Uploaded, len(activeIDs))
		}
		if res.Parity.Status != "passed" || res.Parity.FTSStatus != "passed" {
			t.Fatalf("expected FTS parity passed, got %+v", res.Parity)
		}
		if res.Parity.VectorStatus != "skipped" || res.Parity.VectorReason != "no local embeddings" {
			t.Fatalf("expected vector skipped (no local embeddings), got status=%q reason=%q", res.Parity.VectorStatus, res.Parity.VectorReason)
		}
	})

	t.Run("missing remote embeddings fails vector parity when local has embeddings", func(t *testing.T) {
		localDB, emb, _ := seedLocalDB(t, true)
		_, cloudServer := newMockCloudServer(t, authToken, emb, false) // remote has NO embedder

		res, err := Sync(context.Background(), SyncOptions{
			DBPath:   localDB,
			CloudURL: cloudServer.URL,
			Token:    authToken,
			Timeout:  30 * time.Second,
		})
		var perr *ParityError
		if !errors.As(err, &perr) {
			t.Fatalf("expected ParityError when remote lacks embeddings, got err=%v res=%+v", err, res)
		}
		if res.Parity.VectorStatus != "failed" {
			t.Fatalf("expected VectorStatus=failed, got %+v", res.Parity)
		}
	})
}

func TestFreeTierQuotaErrorParsingAndFormatting(t *testing.T) {
	t.Run("structured JSON 402", func(t *testing.T) {
		body := []byte(`{
			"error": "Free plan memory limit reached",
			"plan": "Free",
			"resource": "memories",
			"used": 1000,
			"limit": 1000,
			"upgrade_url": "https://holt-cloud.0ttr.com/dashboard/billing"
		}`)
		qerr := ParseQuotaError(http.StatusPaymentRequired, nil, body, DefaultCloudURL, 100, 250)
		if qerr == nil {
			t.Fatalf("expected QuotaError")
		}
		msg := qerr.FormatThreePart()
		lines := strings.Split(msg, "\n")
		if len(lines) != 3 {
			t.Fatalf("expected 3-line message, got %d lines:\n%s", len(lines), msg)
		}
		if !strings.HasPrefix(lines[0], "Limit reached: ") {
			t.Fatalf("line 1=%q", lines[0])
		}
		if lines[1] != "Usage: 1000/1000 memories on the Free plan" {
			t.Fatalf("line 2=%q", lines[1])
		}
		if lines[2] != "Upgrade: https://holt-cloud.0ttr.com/dashboard/billing" {
			t.Fatalf("line 3=%q", lines[2])
		}
	})

	t.Run("standard Holt Cloud 402 memories limit string", func(t *testing.T) {
		body := []byte(`{"error":"limit of 1000 memories reached on the Free plan; delete memories or upgrade"}`)
		qerr := ParseQuotaError(http.StatusPaymentRequired, nil, body, "http://127.0.0.1:9999", 50, 120)
		if qerr == nil {
			t.Fatalf("expected QuotaError")
		}
		msg := qerr.FormatThreePart()
		if !strings.Contains(msg, "Limit reached: limit of 1000 memories reached on the Free plan") {
			t.Fatalf("unexpected reason:\n%s", msg)
		}
		if !strings.Contains(msg, "Usage: 1000/1000 memories on the Free plan") {
			t.Fatalf("unexpected usage:\n%s", msg)
		}
		if !strings.Contains(msg, "Upgrade: https://holt-cloud.0ttr.com/dashboard/billing") {
			t.Fatalf("unexpected upgrade URL:\n%s", msg)
		}
	})

	t.Run("standard Holt Cloud 402 storage limit string falls back to local counts", func(t *testing.T) {
		body := []byte(`{"error":"storage limit reached on the Free plan; delete memories or upgrade"}`)
		qerr := ParseQuotaError(http.StatusPaymentRequired, nil, body, DefaultCloudURL, 12, 40)
		if qerr == nil {
			t.Fatalf("expected QuotaError")
		}
		msg := qerr.FormatThreePart()
		if !strings.Contains(msg, "storage limit reached on the Free plan") {
			t.Fatalf("unexpected reason:\n%s", msg)
		}
		if !strings.Contains(msg, "12/40 local memories") {
			t.Fatalf("expected local count fallback in usage:\n%s", msg)
		}
		if !strings.Contains(msg, "https://holt-cloud.0ttr.com/dashboard/billing") {
			t.Fatalf("unexpected upgrade url:\n%s", msg)
		}
	})

	t.Run("standard Holt Cloud 429 daily request limit string", func(t *testing.T) {
		body := []byte(`{"error":"daily limit of 100 requests reached on the Free plan; it resets at 00:00 UTC"}`)
		qerr := ParseQuotaError(http.StatusTooManyRequests, nil, body, DefaultCloudURL, 10, 50)
		if qerr == nil {
			t.Fatalf("expected QuotaError")
		}
		msg := qerr.FormatThreePart()
		if !strings.Contains(msg, "Usage: 100/100 requests on the Free plan") {
			t.Fatalf("unexpected usage:\n%s", msg)
		}
		if !strings.Contains(msg, "Upgrade: https://holt-cloud.0ttr.com/dashboard/billing") {
			t.Fatalf("unexpected upgrade:\n%s", msg)
		}
	})

	t.Run("403 with plan headers is quota error while plain 403 auth is not", func(t *testing.T) {
		hdr := http.Header{}
		hdr.Set("X-Holt-Usage", "1000")
		hdr.Set("X-Holt-Limit", "1000")
		hdr.Set("X-Holt-Plan", "Free")
		hdr.Set("X-Holt-Upgrade-URL", "https://holt-cloud.0ttr.com/dashboard/billing")
		qerr := ParseQuotaError(http.StatusForbidden, hdr, []byte(`{"error":"plan limit exceeded"}`), DefaultCloudURL, 0, 10)
		if qerr == nil || qerr.UsageText != "1000/1000 memories on the Free plan" {
			t.Fatalf("expected header-parsed QuotaError, got %+v", qerr)
		}

		plain := ParseQuotaError(http.StatusForbidden, nil, []byte(`{"error":"forbidden"}`), DefaultCloudURL, 0, 10)
		if plain != nil {
			t.Fatalf("plain 403 forbidden should not be parsed as quota error, got %+v", plain)
		}
	})
}

func containsEmoji(s string) bool {
	for _, r := range s {
		if (r >= 0x1F300 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) {
			return true
		}
		if unicode.Is(unicode.So, r) && r > 0x7F {
			return true
		}
	}
	return false
}

func TestPublicCopyHygiene(t *testing.T) {
	qerr := ParseQuotaError(
		http.StatusPaymentRequired,
		nil,
		[]byte(`{"error":"limit of 1000 memories reached on the Free plan; delete memories or upgrade"}`),
		DefaultCloudURL,
		10,
		20,
	)

	var loginBuf, syncBuf, dryRunBuf bytes.Buffer
	LoginResult{
		Authenticated:   true,
		CloudURL:        DefaultCloudURL,
		CredentialsFile: "/tmp/credentials.json",
		Email:           "dev@example.com",
		Plan:            "Free",
	}.FormatText(&loginBuf)
	SyncResult{
		CloudURL:        DefaultCloudURL,
		Uploaded:        10,
		BatchesUploaded: 1,
		UploadMode:      "import",
		Parity: ParityCheck{
			Status:       "passed",
			RemoteCount:  10,
			FTSStatus:    "passed",
			FTSChecked:   5,
			VectorStatus: "passed",
			VectorCheck:  5,
		},
	}.FormatText(&syncBuf)
	SyncResult{
		DryRun:         true,
		DBPath:         "/tmp/memory.db",
		CloudURL:       DefaultCloudURL,
		TotalLocal:     10,
		WithEmbeddings: 10,
		BatchSize:      100,
		BatchesPlanned: 1,
	}.FormatText(&dryRunBuf)

	samples := map[string]string{
		"CallbackSuccessHTML": CallbackSuccessHTML,
		"QuotaThreePart":      qerr.FormatThreePart(),
		"LoginText":           loginBuf.String(),
		"SyncText":            syncBuf.String(),
		"SyncDryRunText":      dryRunBuf.String(),
	}

	for name, text := range samples {
		if strings.ContainsRune(text, '\u2014') {
			t.Errorf("%s contains em-dash (U+2014): %q", name, text)
		}
		if containsEmoji(text) {
			t.Errorf("%s contains emoji/symbol: %q", name, text)
		}
	}
}
