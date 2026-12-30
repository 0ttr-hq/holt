package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func clearTelemetryEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{EnvTelemetry, EnvTelemetryFile, EnvDoNotTrack} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("os.Unsetenv(%q): %v", k, err)
		}
	}
}

func TestOptInResolutionAndDoNotTrack(t *testing.T) {
	clearTelemetryEnv(t)

	if IsEnabled(false) {
		t.Fatalf("expected telemetry disabled by default")
	}
	if !IsEnabled(true) {
		t.Fatalf("expected telemetry enabled when flag is true")
	}

	for _, val := range []string{"1", "true", "TRUE", " True "} {
		clearTelemetryEnv(t)
		t.Setenv(EnvTelemetry, val)
		if !IsEnabled(false) {
			t.Fatalf("expected HOLT_TELEMETRY=%q to enable telemetry", val)
		}
	}

	for _, val := range []string{"0", "false", "FALSE", "yes", ""} {
		clearTelemetryEnv(t)
		t.Setenv(EnvTelemetry, val)
		if IsEnabled(false) {
			t.Fatalf("expected HOLT_TELEMETRY=%q to keep telemetry disabled", val)
		}
	}

	// DO_NOT_TRACK always overrides HOLT_TELEMETRY and CLI flag.
	for _, dnt := range []string{"1", "true", "TRUE", " true "} {
		clearTelemetryEnv(t)
		t.Setenv(EnvTelemetry, "1")
		t.Setenv(EnvDoNotTrack, dnt)
		if !DoNotTrack() {
			t.Fatalf("expected DoNotTrack()=true for %q", dnt)
		}
		if IsEnabled(false) || IsEnabled(true) {
			t.Fatalf("expected DO_NOT_TRACK=%q to override opt-in", dnt)
		}
		rec := New(Config{
			Enabled:     true,
			FilePath:    filepath.Join(t.TempDir(), "nested", "telemetry.json"),
			HoltVersion: "1.0.0",
		})
		if rec.Enabled() {
			t.Fatalf("expected Recorder.Enabled()=false when DO_NOT_TRACK=%q", dnt)
		}
		if err := rec.Record(EventCmdServe); err != nil {
			t.Fatalf("Record under DO_NOT_TRACK returned error: %v", err)
		}
		if _, err := os.Stat(rec.Path()); !os.IsNotExist(err) {
			t.Fatalf("expected no telemetry file created under DO_NOT_TRACK, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Dir(rec.Path())); !os.IsNotExist(err) {
			t.Fatalf("expected no parent directory created under DO_NOT_TRACK, stat err=%v", err)
		}
	}
}

func TestDisabledRecorderIsNoOp(t *testing.T) {
	clearTelemetryEnv(t)

	dir := filepath.Join(t.TempDir(), "never-created")
	path := filepath.Join(dir, "telemetry.json")
	rec := New(Config{
		Enabled:     false,
		FilePath:    path,
		HoltVersion: "1.0.0",
	})
	if rec.Enabled() {
		t.Fatalf("expected disabled recorder")
	}
	if err := rec.Record(EventCmdServe); err != nil {
		t.Fatalf("disabled Record returned error: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("disabled Record must not create file, err=%v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("disabled Record must not create parent directory, err=%v", err)
	}
}

func TestRecordAllowlistPersistenceAndReset(t *testing.T) {
	clearTelemetryEnv(t)

	dir := filepath.Join(t.TempDir(), "holt-state")
	path := filepath.Join(dir, "telemetry.json")
	rec := New(Config{
		Enabled:     true,
		FilePath:    path,
		HoltVersion: "1.0.0",
	})
	fixedTime := time.Date(2026, 12, 30, 14, 35, 59, 0, time.UTC)
	rec.now = func() time.Time { return fixedTime }

	// Disallowed and PII-like event names must be silently ignored and must not create the file.
	for _, bogus := range []string{
		"",
		"api.secret_query",
		"user@example.com",
		"/home/alice/.holt/secret",
		"Bearer sk-secret-token",
		"cmd.serve;rm -rf /",
	} {
		if err := rec.Record(bogus); err != nil {
			t.Fatalf("Record(%q) unexpected error: %v", bogus, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("disallowed events must not create file, err=%v", err)
	}

	// Record all allowlisted events.
	for _, ev := range AllowedEvents() {
		if err := rec.Record(ev); err != nil {
			t.Fatalf("Record(%q): %v", ev, err)
		}
	}
	if err := rec.Record(EventAPIMemorySearch); err != nil {
		t.Fatalf("second Record(api.memory_search): %v", err)
	}

	// Verify file permissions and directory permissions.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat telemetry file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file mode=%o want 0600", perm)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat telemetry dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir mode=%o want 0700", perm)
	}

	// Verify raw JSON schema and zero PII.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read telemetry file: %v", err)
	}
	var rawObj map[string]any
	if err := json.Unmarshal(raw, &rawObj); err != nil {
		t.Fatalf("unmarshal raw telemetry JSON: %v", err)
	}
	for _, forbidden := range []string{"user@example.com", "sk-secret-token", "/home/alice", "14:35:59"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("telemetry JSON leaked %q:\n%s", forbidden, string(raw))
		}
	}

	snap, err := rec.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if snap.SchemaVersion != SchemaVersion {
		t.Fatalf("schema_version=%d want %d", snap.SchemaVersion, SchemaVersion)
	}
	if snap.HoltVersion != "1.0.0" {
		t.Fatalf("holt_version=%q want 1.0.0", snap.HoltVersion)
	}
	if snap.OS != runtime.GOOS || snap.Arch != runtime.GOARCH {
		t.Fatalf("os/arch=%s/%s want %s/%s", snap.OS, snap.Arch, runtime.GOOS, runtime.GOARCH)
	}
	if snap.UpdatedDate != "2026-12-30" {
		t.Fatalf("updated_date=%q want 2026-12-30", snap.UpdatedDate)
	}
	if snap.Counters[EventAPIMemorySearch] != 2 {
		t.Fatalf("api.memory_search=%d want 2", snap.Counters[EventAPIMemorySearch])
	}
	if snap.Counters[EventCmdServe] != 1 {
		t.Fatalf("cmd.serve=%d want 1", snap.Counters[EventCmdServe])
	}
	if len(snap.Counters) != len(AllowedEvents()) {
		t.Fatalf("counter count=%d want %d", len(snap.Counters), len(AllowedEvents()))
	}

	// Reset deletes the file and subsequent Reset/Load succeed cleanly.
	if err := rec.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected file deleted after Reset, err=%v", err)
	}
	if err := rec.Reset(); err != nil {
		t.Fatalf("second Reset should be idempotent, got: %v", err)
	}
	emptySnap, err := rec.Load()
	if err != nil {
		t.Fatalf("Load after Reset: %v", err)
	}
	if len(emptySnap.Counters) != 0 {
		t.Fatalf("expected 0 counters after Reset, got %+v", emptySnap.Counters)
	}
}

func TestConcurrentRecord(t *testing.T) {
	clearTelemetryEnv(t)

	path := filepath.Join(t.TempDir(), "telemetry.json")
	rec := New(Config{
		Enabled:     true,
		FilePath:    path,
		HoltVersion: "1.0.0",
	})

	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				if err := rec.Record(EventAPIMemoryCreate); err != nil {
					t.Errorf("concurrent Record failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	snap, err := rec.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := snap.Counters[EventAPIMemoryCreate]; got != workers*perWorker {
		t.Fatalf("api.memory_create=%d want %d", got, workers*perWorker)
	}
}

func TestResolveFilePathPrecedence(t *testing.T) {
	clearTelemetryEnv(t)

	if def := ResolveFilePath(""); !strings.HasSuffix(def, filepath.Join(".holt", "telemetry.json")) {
		t.Fatalf("unexpected default path: %q", def)
	}

	t.Setenv(EnvTelemetryFile, "/tmp/env-telemetry.json")
	if got := ResolveFilePath(""); got != "/tmp/env-telemetry.json" {
		t.Fatalf("env path=%q want /tmp/env-telemetry.json", got)
	}
	if got := ResolveFilePath("/tmp/flag-telemetry.json"); got != "/tmp/flag-telemetry.json" {
		t.Fatalf("flag path=%q want /tmp/flag-telemetry.json", got)
	}
}
