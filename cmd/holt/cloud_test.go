package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	"testing"
	"unicode"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/cloud"
	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
)

type cliDetEmbedder struct{}

var cliWordRE = regexp.MustCompile(`[a-z0-9]+`)

func (cliDetEmbedder) Embed(_ context.Context, text string) ([]float64, error) {
	const dims = 32
	vec := make([]float64, dims)
	words := cliWordRE.FindAllString(strings.ToLower(text), -1)
	if len(words) == 0 {
		return nil, nil
	}
	for _, w := range words {
		h := fnv.New32a()
		_, _ = h.Write([]byte(w))
		vec[int(h.Sum32()%dims)] += 1.0
	}
	var sum float64
	for _, v := range vec {
		sum += v * v
	}
	n := math.Sqrt(sum)
	if n == 0 {
		return nil, nil
	}
	for i := range vec {
		vec[i] /= n
	}
	return vec, nil
}

func startCLIMockCloud(t *testing.T, authToken string) (*store.Store, *httptest.Server) {
	t.Helper()
	remoteDB := filepath.Join(t.TempDir(), "remote.db")
	st, err := store.Open(remoteDB, cliDetEmbedder{})
	if err != nil {
		t.Fatalf("open remote store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	apiSrv := api.NewServer(st, authToken, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/import" && r.Method == http.MethodPost {
			if r.Header.Get("Authorization") != "Bearer "+authToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sc := bufio.NewScanner(r.Body)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			count := 0
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var rec cloud.ExportRecord
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				pinned := rec.Pinned
				if _, _, err := st.UpsertMemory(r.Context(), store.UpsertInput{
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
				}); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				count++
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"imported": count})
			return
		}
		apiSrv.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return st, ts
}

func seedCLILocalDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "local-cli.db")
	st, err := store.Open(dbPath, cliDetEmbedder{})
	if err != nil {
		t.Fatalf("open local db: %v", err)
	}
	ctx := context.Background()
	for _, m := range []store.UpsertInput{
		{
			ID:            "cli-mem-1",
			Bucket:        "team",
			Scope:         "infra",
			Title:         "Redis eviction policy notes",
			Content:       "Use allkeys-lru for cache clusters and monitor evicted_keys metric.",
			Tags:          []string{"redis", "cache"},
			SourceHarness: "cli",
		},
		{
			ID:            "cli-mem-2",
			Bucket:        "team",
			Scope:         "backend",
			Title:         "Go HTTP client timeout defaults",
			Content:       "Always configure explicit DialContext and ResponseHeaderTimeout on http.Transport.",
			Tags:          []string{"golang", "http"},
			SourceHarness: "cli",
		},
		{
			ID:            "cli-mem-3",
			Bucket:        "personal",
			Scope:         "notes",
			Title:         "SQLite WAL checkpoint schedule",
			Content:       "Run TRUNCATE checkpoint after bulk migrations to keep WAL files compact.",
			Tags:          []string{"sqlite", "wal"},
			SourceHarness: "cli",
		},
	} {
		if _, _, err := st.UpsertMemory(ctx, m); err != nil {
			t.Fatalf("seed %s: %v", m.ID, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close local db: %v", err)
	}
	return dbPath
}

func TestLoginAndSyncSubcommandsEndToEnd(t *testing.T) {
	clearAllEnvVars(t)
	t.Setenv("HOLT_CLOUD_URL", "")
	t.Setenv("HOLT_CLOUD_TOKEN", "")
	t.Setenv("HOLT_CREDENTIALS_FILE", "")

	const secretToken = "cli-secret-token-never-log-me"
	remoteStore, cloudSrv := startCLIMockCloud(t, secretToken)
	credsPath := filepath.Join(t.TempDir(), ".holt", "credentials.json")
	telPath := filepath.Join(t.TempDir(), "telemetry.json")

	prevOpener := loginBrowserOpener
	t.Cleanup(func() { loginBrowserOpener = prevOpener })

	loginBrowserOpener = func(authURL string) error {
		go func() {
			parsed, err := url.Parse(authURL)
			if err != nil {
				return
			}
			cbURL := parsed.Query().Get("callback")
			state := parsed.Query().Get("state")

			// Send a bad state first to prove CSRF mismatch is rejected while continuing.
			resp1, err := http.Get(cbURL + "?state=bad-csrf&token=" + url.QueryEscape(secretToken))
			if err == nil {
				_ = resp1.Body.Close()
			}
			// Now send valid callback.
			resp2, err := http.Get(cbURL + "?state=" + url.QueryEscape(state) +
				"&token=" + url.QueryEscape(secretToken) +
				"&email=cli@example.com&plan=Free")
			if err == nil {
				_ = resp2.Body.Close()
			}
		}()
		return nil
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"login",
		"--cloud-url", cloudSrv.URL,
		"--credentials-file", credsPath,
		"--telemetry",
		"--telemetry-file", telPath,
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt login exit=%d want 0; stderr=%s", code, stderr.String())
	}

	// Token must never appear in stdout or stderr.
	if strings.Contains(stdout.String(), secretToken) || strings.Contains(stderr.String(), secretToken) {
		t.Fatalf("holt login leaked bearer token; stdout=%s stderr=%s", stdout.String(), stderr.String())
	}

	var loginOut cloud.LoginResult
	if err := json.Unmarshal(stdout.Bytes(), &loginOut); err != nil {
		t.Fatalf("decode login JSON: %v; out=%s", err, stdout.String())
	}
	if !loginOut.Authenticated || loginOut.Email != "cli@example.com" {
		t.Fatalf("unexpected login JSON output: %+v", loginOut)
	}

	info, err := os.Stat(credsPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode=%v err=%v want 0600", info, err)
	}

	// Seed a local SQLite DB and run holt sync using saved credentials file.
	localDB := seedCLILocalDB(t)

	// Dry-run works without uploading.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"sync",
		"--db", localDB,
		"--credentials-file", credsPath,
		"--dry-run",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt sync --dry-run exit=%d want 0; stderr=%s", code, stderr.String())
	}
	var dryOut cloud.SyncResult
	if err := json.Unmarshal(stdout.Bytes(), &dryOut); err != nil {
		t.Fatalf("decode dry-run JSON: %v", err)
	}
	if !dryOut.DryRun || dryOut.TotalLocal != 3 || dryOut.Uploaded != 0 {
		t.Fatalf("unexpected dry-run result: %+v", dryOut)
	}

	// Run 1: upload and verify FTS5 + vector parity.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"sync",
		"--db", localDB,
		"--credentials-file", credsPath,
		"--telemetry",
		"--telemetry-file", telPath,
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt sync run 1 exit=%d want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var syncOut1 cloud.SyncResult
	if err := json.Unmarshal(stdout.Bytes(), &syncOut1); err != nil {
		t.Fatalf("decode sync JSON: %v; out=%s", err, stdout.String())
	}
	if syncOut1.Uploaded != 3 || syncOut1.Parity.Status != "passed" || syncOut1.Parity.FTSStatus != "passed" || syncOut1.Parity.VectorStatus != "passed" {
		t.Fatalf("unexpected sync 1 result: %+v", syncOut1)
	}

	// Run 2: idempotent re-sync produces zero duplicates.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"sync",
		"--db", localDB,
		"--credentials-file", credsPath,
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt sync run 2 exit=%d want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Holt Sync Complete") {
		t.Fatalf("unexpected text output: %s", stdout.String())
	}
	cnt, err := remoteStore.Count(context.Background())
	if err != nil || cnt != 3 {
		t.Fatalf("remote count after 2 sync runs=%d err=%v want 3", cnt, err)
	}

	// Verify local opt-in telemetry recorded cmd.login and cmd.sync.
	telRec := telemetry.New(telemetry.Config{Enabled: true, FilePath: telPath, HoltVersion: Version})
	snap, err := telRec.Load()
	if err != nil {
		t.Fatalf("load telemetry: %v", err)
	}
	if snap.Counters[telemetry.EventCmdLogin] != 1 || snap.Counters[telemetry.EventCmdSync] != 1 {
		t.Fatalf("expected cmd.login=1 and cmd.sync=1, got %+v", snap.Counters)
	}
}

func TestSyncQuotaExceededThreePartCLIMessage(t *testing.T) {
	clearAllEnvVars(t)
	localDB := seedCLILocalDB(t)

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantUsage  string
	}{
		{
			name:       "structured 402 JSON",
			statusCode: http.StatusPaymentRequired,
			body:       `{"error":"Free plan memory limit reached","plan":"Free","resource":"memories","used":1000,"limit":1000,"upgrade_url":"https://holt-cloud.0ttr.com/dashboard/billing"}`,
			wantUsage:  "1000/1000 memories on the Free plan",
		},
		{
			name:       "standard 402 Holt Cloud error string",
			statusCode: http.StatusPaymentRequired,
			body:       `{"error":"limit of 1000 memories reached on the Free plan; delete memories or upgrade"}`,
			wantUsage:  "1000/1000 memories on the Free plan",
		},
		{
			name:       "standard 429 daily request limit",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":"daily limit of 100 requests reached on the Free plan; it resets at 00:00 UTC"}`,
			wantUsage:  "100/100 requests on the Free plan",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer quotaSrv.Close()

			// Text mode: exit 3 and clean three-part CLI message on stderr.
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"sync",
				"--db", localDB,
				"--cloud-url", quotaSrv.URL,
				"--token", "tok",
				"--credentials-file", filepath.Join(t.TempDir(), "none.json"),
			}, strings.NewReader(""), &stdout, &stderr)
			if code != cloud.ExitCodeQuotaExceeded {
				t.Fatalf("exit=%d want %d; stdout=%s stderr=%s", code, cloud.ExitCodeQuotaExceeded, stdout.String(), stderr.String())
			}

			msg := strings.TrimSpace(stderr.String())
			lines := strings.Split(msg, "\n")
			if len(lines) != 3 {
				t.Fatalf("expected 3-part CLI message, got %d lines:\n%s", len(lines), msg)
			}
			if !strings.HasPrefix(lines[0], "Limit reached: ") {
				t.Fatalf("line 1=%q", lines[0])
			}
			if !strings.Contains(lines[1], "Usage: "+tc.wantUsage) {
				t.Fatalf("line 2=%q want %q", lines[1], tc.wantUsage)
			}
			if lines[2] != "Upgrade: https://holt-cloud.0ttr.com/dashboard/billing" {
				t.Fatalf("line 3=%q", lines[2])
			}

			// JSON mode: exit 3 and structured quota fields on stdout.
			stdout.Reset()
			stderr.Reset()
			code = run([]string{
				"sync",
				"--db", localDB,
				"--cloud-url", quotaSrv.URL,
				"--token", "tok",
				"--credentials-file", filepath.Join(t.TempDir(), "none.json"),
				"--json",
			}, strings.NewReader(""), &stdout, &stderr)
			if code != cloud.ExitCodeQuotaExceeded {
				t.Fatalf("json mode exit=%d want %d", code, cloud.ExitCodeQuotaExceeded)
			}
			var jsonResp map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &jsonResp); err != nil {
				t.Fatalf("decode quota JSON: %v; out=%s", err, stdout.String())
			}
			if jsonResp["quota_exceeded"] != true {
				t.Fatalf("expected quota_exceeded=true, got %+v", jsonResp)
			}
			quotaObj, ok := jsonResp["quota"].(map[string]any)
			if !ok || quotaObj["upgrade_url"] != "https://holt-cloud.0ttr.com/dashboard/billing" {
				t.Fatalf("unexpected quota object: %+v", jsonResp["quota"])
			}
		})
	}
}

func TestSyncRequiresTokenWithoutDryRun(t *testing.T) {
	clearAllEnvVars(t)
	t.Setenv("HOLT_CLOUD_TOKEN", "")
	localDB := seedCLILocalDB(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{
		"sync",
		"--db", localDB,
		"--credentials-file", filepath.Join(t.TempDir(), "missing-creds.json"),
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit=%d want 1; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "holt login") {
		t.Fatalf("expected guidance to run holt login, got: %s", stderr.String())
	}
}

func TestCLICopyHygiene(t *testing.T) {
	var helpOut, loginHelp, syncHelp, discard bytes.Buffer
	if code := run([]string{"help"}, strings.NewReader(""), &helpOut, &discard); code != 0 {
		t.Fatalf("holt help exit=%d", code)
	}
	if code := run([]string{"login", "--help"}, strings.NewReader(""), &discard, &loginHelp); code != 0 {
		t.Fatalf("holt login --help exit=%d", code)
	}
	if code := run([]string{"sync", "--help"}, strings.NewReader(""), &discard, &syncHelp); code != 0 {
		t.Fatalf("holt sync --help exit=%d", code)
	}

	if !strings.Contains(helpOut.String(), "holt login") || !strings.Contains(helpOut.String(), "holt sync") {
		t.Fatalf("usage missing login/sync:\n%s", helpOut.String())
	}

	qerr := cloud.ParseQuotaError(
		http.StatusPaymentRequired,
		nil,
		[]byte(`{"error":"limit of 1000 memories reached on the Free plan; delete memories or upgrade"}`),
		cloud.DefaultCloudURL,
		10,
		10,
	)

	texts := map[string]string{
		"holt help":         helpOut.String(),
		"holt login --help": loginHelp.String(),
		"holt sync --help":  syncHelp.String(),
		"callback html":     cloud.CallbackSuccessHTML,
		"quota message":     qerr.FormatThreePart(),
	}

	for name, content := range texts {
		if strings.ContainsRune(content, '\u2014') {
			t.Errorf("%s contains em-dash (U+2014): %q", name, content)
		}
		for _, r := range content {
			if (r >= 0x1F300 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) || (unicode.Is(unicode.So, r) && r > 0x7F) {
				t.Errorf("%s contains emoji/non-ASCII symbol %U", name, r)
				break
			}
		}
	}
}
