// Package telemetry provides strictly opt-in, local-only usage counters for
// Holt. It is disabled by default, honors DO_NOT_TRACK, makes zero network
// calls, and records only coarse allowlisted event names without PII or memory
// contents.
package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// SchemaVersion identifies the local telemetry JSON schema version.
	SchemaVersion = 1

	// EnvTelemetry enables local telemetry when set to "1" or "true" (unless DO_NOT_TRACK is set).
	EnvTelemetry = "HOLT_TELEMETRY"
	// EnvTelemetryFile overrides the default local telemetry file path.
	EnvTelemetryFile = "HOLT_TELEMETRY_FILE"
	// EnvDoNotTrack disables telemetry unconditionally when set to "1" or "true".
	EnvDoNotTrack = "DO_NOT_TRACK"

	// Allowlisted coarse event names.
	EventCmdServe           = "cmd.serve"
	EventCmdMCP             = "cmd.mcp"
	EventCmdDistill         = "cmd.distill"
	EventCmdFeedback        = "cmd.feedback"
	EventCmdLogin           = "cmd.login"
	EventCmdSync            = "cmd.sync"
	EventAPIMemoryCreate    = "api.memory_create"
	EventAPIMemoryUpdate    = "api.memory_update"
	EventAPIMemoryDelete    = "api.memory_delete"
	EventAPIMemorySearch    = "api.memory_search"
	EventAPIMemoryIndex     = "api.memory_index"
	EventAPIMemoryBatch     = "api.memory_batch"
	EventAPIMemoryThrottled = "api.memory_throttled"
	EventAPIAnalytics       = "api.analytics"
	EventAPISyncSnapshot    = "api.sync_snapshot"
	EventMCPToolCall        = "mcp.tool_call"
)

var allowedEvents = map[string]struct{}{
	EventCmdServe:           {},
	EventCmdMCP:             {},
	EventCmdDistill:         {},
	EventCmdFeedback:        {},
	EventCmdLogin:           {},
	EventCmdSync:            {},
	EventAPIMemoryCreate:    {},
	EventAPIMemoryUpdate:    {},
	EventAPIMemoryDelete:    {},
	EventAPIMemorySearch:    {},
	EventAPIMemoryIndex:     {},
	EventAPIMemoryBatch:     {},
	EventAPIMemoryThrottled: {},
	EventAPIAnalytics:       {},
	EventAPISyncSnapshot:    {},
	EventMCPToolCall:        {},
}

// AllowedEvents returns a sorted copy of all allowlisted telemetry event names.
func AllowedEvents() []string {
	out := make([]string, 0, len(allowedEvents))
	for name := range allowedEvents {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// IsAllowedEvent reports whether event is in the strict coarse event allowlist.
func IsAllowedEvent(event string) bool {
	_, ok := allowedEvents[event]
	return ok
}

func isTruthyEnv(key string) bool {
	val, ok := os.LookupEnv(key)
	if !ok {
		return false
	}
	trimmed := strings.TrimSpace(val)
	return trimmed == "1" || strings.EqualFold(trimmed, "true")
}

// DoNotTrack reports whether the standard DO_NOT_TRACK environment variable is
// enabled ("1" or case-insensitive "true").
func DoNotTrack() bool {
	return isTruthyEnv(EnvDoNotTrack)
}

// EnvEnabled reports whether HOLT_TELEMETRY is set to an opt-in value ("1" or
// case-insensitive "true"), independent of DO_NOT_TRACK.
func EnvEnabled() bool {
	return isTruthyEnv(EnvTelemetry)
}

// IsEnabled resolves whether telemetry is enabled given an optional CLI flag.
// Telemetry is disabled by default and is always disabled when DO_NOT_TRACK is
// active, even if flagEnabled or HOLT_TELEMETRY is set.
func IsEnabled(flagEnabled bool) bool {
	if DoNotTrack() {
		return false
	}
	return flagEnabled || EnvEnabled()
}

// DefaultFilePath returns the default local telemetry JSON path (~/.holt/telemetry.json).
func DefaultFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".holt", "telemetry.json")
	}
	return filepath.Join(home, ".holt", "telemetry.json")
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

// ResolveFilePath returns the telemetry storage path, preferring flagPath,
// then HOLT_TELEMETRY_FILE, then DefaultFilePath.
func ResolveFilePath(flagPath string) string {
	if trimmed := strings.TrimSpace(flagPath); trimmed != "" {
		return ExpandHome(trimmed)
	}
	if envPath := strings.TrimSpace(os.Getenv(EnvTelemetryFile)); envPath != "" {
		return ExpandHome(envPath)
	}
	return DefaultFilePath()
}

// Config configures a local telemetry Recorder.
type Config struct {
	Enabled     bool
	FilePath    string
	HoltVersion string
}

// ConfigFromEnv constructs a Config from environment variables and defaults.
func ConfigFromEnv(holtVersion string) Config {
	return Config{
		Enabled:     IsEnabled(false),
		FilePath:    ResolveFilePath(""),
		HoltVersion: holtVersion,
	}
}

// Snapshot represents the on-disk local telemetry JSON schema.
// It contains only coarse metadata (day-level UTC date, OS, architecture,
// version) and allowlisted event counters.
type Snapshot struct {
	SchemaVersion int              `json:"schema_version"`
	HoltVersion   string           `json:"holt_version"`
	OS            string           `json:"os"`
	Arch          string           `json:"arch"`
	UpdatedDate   string           `json:"updated_date"`
	Counters      map[string]int64 `json:"counters"`
}

// Recorder manages thread-safe, local-only opt-in telemetry counters.
type Recorder struct {
	mu          sync.Mutex
	enabled     bool
	path        string
	holtVersion string
	now         func() time.Time
}

// New creates a new Recorder from cfg. If DO_NOT_TRACK is active, the recorder
// is forced disabled regardless of cfg.Enabled.
func New(cfg Config) *Recorder {
	path := strings.TrimSpace(cfg.FilePath)
	if path == "" {
		path = ResolveFilePath("")
	} else {
		path = ExpandHome(path)
	}
	enabled := cfg.Enabled && !DoNotTrack()
	return &Recorder{
		enabled:     enabled,
		path:        path,
		holtVersion: strings.TrimSpace(cfg.HoltVersion),
		now:         time.Now,
	}
}

// Enabled reports whether telemetry recording is currently active.
func (r *Recorder) Enabled() bool {
	if r == nil {
		return false
	}
	return r.enabled && !DoNotTrack()
}

// Path returns the resolved local telemetry JSON file path.
func (r *Recorder) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// Record increments the counter for an allowlisted event and persists the
// updated snapshot atomically. When telemetry is disabled or event is not in
// the allowlist, Record is a complete no-op and never touches the filesystem.
func (r *Recorder) Record(event string) error {
	if !r.Enabled() || !IsAllowedEvent(event) {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	snap, err := r.loadLocked()
	if err != nil {
		return err
	}

	snap.SchemaVersion = SchemaVersion
	if r.holtVersion != "" {
		snap.HoltVersion = r.holtVersion
	}
	snap.OS = runtime.GOOS
	snap.Arch = runtime.GOARCH
	snap.UpdatedDate = r.now().UTC().Format("2006-01-02")
	snap.Counters[event]++

	return r.writeAtomicLocked(snap)
}

// RecordBestEffort records an event and discards any I/O errors so telemetry
// never interrupts Holt operation.
func (r *Recorder) RecordBestEffort(event string) {
	_ = r.Record(event)
}

// Load reads the local telemetry snapshot from disk. If no file exists yet, it
// returns an empty Snapshot with a nil error. Disallowed counter keys are
// stripped if present.
func (r *Recorder) Load() (Snapshot, error) {
	if r == nil {
		return Snapshot{
			SchemaVersion: SchemaVersion,
			OS:            runtime.GOOS,
			Arch:          runtime.GOARCH,
			Counters:      map[string]int64{},
		}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loadLocked()
}

// Reset removes the local telemetry file if present. Missing files are not an
// error.
func (r *Recorder) Reset() error {
	if r == nil || r.path == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	err := os.Remove(r.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove telemetry file: %w", err)
	}
	return nil
}

func (r *Recorder) emptySnapshot() Snapshot {
	return Snapshot{
		SchemaVersion: SchemaVersion,
		HoltVersion:   r.holtVersion,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Counters:      map[string]int64{},
	}
}

func (r *Recorder) loadLocked() (Snapshot, error) {
	snap := r.emptySnapshot()
	if r.path == "" {
		return snap, nil
	}

	raw, err := os.ReadFile(r.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return Snapshot{}, fmt.Errorf("read telemetry file: %w", err)
	}

	var decoded Snapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return Snapshot{}, fmt.Errorf("decode telemetry file: %w", err)
	}

	if decoded.SchemaVersion == 0 {
		decoded.SchemaVersion = SchemaVersion
	}
	if decoded.HoltVersion == "" {
		decoded.HoltVersion = r.holtVersion
	}
	if decoded.OS == "" {
		decoded.OS = runtime.GOOS
	}
	if decoded.Arch == "" {
		decoded.Arch = runtime.GOARCH
	}

	filtered := make(map[string]int64, len(decoded.Counters))
	for k, v := range decoded.Counters {
		if IsAllowedEvent(k) && v > 0 {
			filtered[k] = v
		}
	}
	decoded.Counters = filtered
	return decoded, nil
}

func (r *Recorder) writeAtomicLocked(snap Snapshot) error {
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create telemetry directory: %w", err)
	}

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal telemetry snapshot: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".telemetry-*.tmp")
	if err != nil {
		return fmt.Errorf("create telemetry temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod telemetry temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write telemetry temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync telemetry temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close telemetry temp file: %w", err)
	}
	if err := os.Rename(tmpPath, r.path); err != nil {
		return fmt.Errorf("rename telemetry file: %w", err)
	}
	cleanup = false
	return nil
}
