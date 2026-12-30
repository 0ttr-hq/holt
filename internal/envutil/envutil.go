// Package envutil provides canonical-first environment variable lookup with
// once-per-startup structured deprecation telemetry for legacy aliases.
package envutil

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

type deprecation struct {
	legacy      string
	replacement string
}

// Reader resolves environment variables with canonical-first precedence over
// deprecated legacy aliases, emitting at most one structured warning per
// legacy variable name per startup. It never logs environment variable values.
type Reader struct {
	mu       sync.Mutex
	logger   *slog.Logger
	buffered bool
	seen     map[string]struct{}
	pending  []deprecation
}

// NewReader creates a Reader that emits deprecation warnings immediately to
// logger. If logger is nil, warnings are suppressed while deduplication state
// is still maintained.
func NewReader(logger *slog.Logger) *Reader {
	return &Reader{
		logger: logger,
		seen:   make(map[string]struct{}),
	}
}

// NewBufferedReader creates a Reader that buffers deprecation warnings until
// Flush is called, preventing warnings from being emitted on --help or flag
// parse errors.
func NewBufferedReader() *Reader {
	return &Reader{
		buffered: true,
		seen:     make(map[string]struct{}),
	}
}

// Flush switches the Reader to immediate mode using logger and emits any
// buffered deprecation warnings in the order they were recorded. Subsequent
// reads of already-warned legacy variable names remain deduplicated.
func (r *Reader) Flush(logger *slog.Logger) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.logger = logger
	r.buffered = false
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()

	if logger == nil {
		return
	}
	for _, dep := range pending {
		emitWarning(logger, dep.legacy, dep.replacement)
	}
}

func emitWarning(logger *slog.Logger, legacyName, replacementName string) {
	logger.Warn("deprecated environment variable read",
		"legacy_var", legacyName,
		"replacement_var", replacementName,
	)
}

func (r *Reader) recordLegacy(legacyName, replacementName string) {
	if r == nil || legacyName == "" {
		return
	}
	r.mu.Lock()
	if r.seen == nil {
		r.seen = make(map[string]struct{})
	}
	if _, exists := r.seen[legacyName]; exists {
		r.mu.Unlock()
		return
	}
	r.seen[legacyName] = struct{}{}
	if r.buffered {
		r.pending = append(r.pending, deprecation{
			legacy:      legacyName,
			replacement: replacementName,
		})
		r.mu.Unlock()
		return
	}
	logger := r.logger
	r.mu.Unlock()

	if logger != nil {
		emitWarning(logger, legacyName, replacementName)
	}
}

// String resolves canonical first, falling back to legacy, using os.LookupEnv
// semantics so an explicit empty string "" is honored as a set value.
func (r *Reader) String(canonical, legacy, fallback string) string {
	if canonical != "" {
		if val, ok := os.LookupEnv(canonical); ok {
			return val
		}
	}
	if legacy != "" {
		if val, ok := os.LookupEnv(legacy); ok {
			r.recordLegacy(legacy, canonical)
			return val
		}
	}
	return fallback
}

// NonBlank resolves canonical first, falling back to legacy, treating unset or
// whitespace-only values as unset so blank legacy variables do not warn.
func (r *Reader) NonBlank(canonical, legacy, fallback string) string {
	if canonical == "" {
		return r.FirstNonBlank(nil, legacy, fallback)
	}
	return r.FirstNonBlank([]string{canonical}, legacy, fallback)
}

// FirstNonBlank checks canonicals in order and returns the first trimmed
// non-blank value without warning. If all canonicals are unset or blank, it
// checks legacy; if legacy is non-blank, it records one deprecation warning
// pointing to canonicals[0] and returns the trimmed value.
func (r *Reader) FirstNonBlank(canonicals []string, legacy, fallback string) string {
	for _, key := range canonicals {
		if key == "" {
			continue
		}
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			return val
		}
	}
	if legacy != "" {
		if val := strings.TrimSpace(os.Getenv(legacy)); val != "" {
			replacement := ""
			if len(canonicals) > 0 {
				replacement = canonicals[0]
			}
			r.recordLegacy(legacy, replacement)
			return val
		}
	}
	return fallback
}

// Int resolves an integer environment variable using non-blank canonical-first
// precedence, returning fallback if unset, blank, or not a valid integer.
func (r *Reader) Int(canonical, legacy string, fallback int) int {
	raw := r.NonBlank(canonical, legacy, "")
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

// Float64 resolves a float64 environment variable using non-blank
// canonical-first precedence, returning fallback if unset, blank, or invalid.
func (r *Reader) Float64(canonical, legacy string, fallback float64) float64 {
	raw := r.NonBlank(canonical, legacy, "")
	if raw == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return f
}

// Bool resolves a boolean environment variable using non-blank canonical-first
// precedence. "1" and case-insensitive "true" return true; "0" and
// case-insensitive "false" return false; all other values return fallback.
func (r *Reader) Bool(canonical, legacy string, fallback bool) bool {
	raw := r.NonBlank(canonical, legacy, "")
	if raw == "" {
		return fallback
	}
	if raw == "1" || strings.EqualFold(raw, "true") {
		return true
	}
	if raw == "0" || strings.EqualFold(raw, "false") {
		return false
	}
	return fallback
}
