// Package feedback builds zero-PII diagnostic reports and pre-filled GitHub
// issue URLs for Holt without making any network calls or reading memory
// contents.
package feedback

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/0ttr-hq/holt/internal/telemetry"
)

const (
	// DefaultRepo is the public GitHub repository for Holt issues.
	DefaultRepo = "0ttr-hq/holt"
	// IssueNewBaseURL is the base URL for pre-filled GitHub issues.
	IssueNewBaseURL = "https://github.com/0ttr-hq/holt/issues/new"
	// MaxIssueURLLen caps the encoded pre-filled GitHub issue URL length so it
	// stays comfortably within browser URL limits.
	MaxIssueURLLen = 4000

	KindBug      = "bug"
	KindFeature  = "feature"
	KindQuestion = "question"
)

const truncationNotice = "\n\n---\n_Diagnostic report truncated to fit URL length limits. Paste the full local report here._\n"

// Options controls diagnostic collection and report generation.
type Options struct {
	Kind                 string
	Title                string
	Body                 string
	DBPath               string
	HoltVersion          string
	EmbeddingsConfigured bool
	TelemetryEnabled     bool
	IncludeTelemetry     bool
	TelemetryFile        string
}

// Diagnostics captures non-sensitive runtime diagnostics for a feedback report.
type Diagnostics struct {
	HoltVersion          string           `json:"holt_version"`
	GoVersion            string           `json:"go_version"`
	OS                   string           `json:"os"`
	Arch                 string           `json:"arch"`
	EmbeddingsConfigured bool             `json:"embeddings_configured"`
	TelemetryEnabled     bool             `json:"telemetry_enabled"`
	DBExists             bool             `json:"db_exists"`
	DBSizeBytes          int64            `json:"db_size_bytes"`
	TelemetryCounters    map[string]int64 `json:"telemetry_counters,omitempty"`
}

// Report is the complete structured output of holt feedback.
type Report struct {
	Repo           string      `json:"repo"`
	Kind           string      `json:"kind"`
	Title          string      `json:"title"`
	IssueURL       string      `json:"issue_url"`
	Diagnostics    Diagnostics `json:"diagnostics"`
	ReportMarkdown string      `json:"report_markdown"`
	OutputFile     string      `json:"output_file,omitempty"`
}

// LabelForKind maps a feedback kind to its GitHub issue label.
func LabelForKind(kind string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindBug:
		return "bug", nil
	case KindFeature:
		return "enhancement", nil
	case KindQuestion:
		return "question", nil
	default:
		return "", fmt.Errorf("invalid kind %q (expected bug, feature, or question)", kind)
	}
}

func defaultTitleForKind(kind string) string {
	switch kind {
	case KindFeature:
		return "Feature request"
	case KindQuestion:
		return "Question"
	default:
		return "Bug report"
	}
}

func defaultBodyPromptForKind(kind string) string {
	switch kind {
	case KindFeature:
		return "Describe the feature and your use case."
	case KindQuestion:
		return "Describe your question and what you have tried."
	default:
		return "Describe the bug, expected behavior, and steps to reproduce."
	}
}

// Build collects zero-PII diagnostics, renders a local Markdown report, and
// constructs a pre-filled GitHub issue URL capped at MaxIssueURLLen bytes.
func Build(opts Options) (Report, error) {
	kind := strings.ToLower(strings.TrimSpace(opts.Kind))
	if kind == "" {
		kind = KindBug
	}
	label, err := LabelForKind(kind)
	if err != nil {
		return Report{}, err
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = defaultTitleForKind(kind)
	}

	dbExists, dbSize := statDB(opts.DBPath)

	diag := Diagnostics{
		HoltVersion:          strings.TrimSpace(opts.HoltVersion),
		GoVersion:            runtime.Version(),
		OS:                   runtime.GOOS,
		Arch:                 runtime.GOARCH,
		EmbeddingsConfigured: opts.EmbeddingsConfigured,
		TelemetryEnabled:     opts.TelemetryEnabled,
		DBExists:             dbExists,
		DBSizeBytes:          dbSize,
	}

	if opts.IncludeTelemetry {
		rec := telemetry.New(telemetry.Config{
			Enabled:     false,
			FilePath:    opts.TelemetryFile,
			HoltVersion: opts.HoltVersion,
		})
		if snap, loadErr := rec.Load(); loadErr == nil && len(snap.Counters) > 0 {
			counters := make(map[string]int64, len(snap.Counters))
			for k, v := range snap.Counters {
				if telemetry.IsAllowedEvent(k) && v > 0 {
					counters[k] = v
				}
			}
			if len(counters) > 0 {
				diag.TelemetryCounters = counters
			}
		}
	}

	markdown := renderMarkdown(kind, strings.TrimSpace(opts.Body), diag)
	issueURL := buildIssueURL(label, title, markdown)

	return Report{
		Repo:           DefaultRepo,
		Kind:           kind,
		Title:          title,
		IssueURL:       issueURL,
		Diagnostics:    diag,
		ReportMarkdown: markdown,
	}, nil
}

// statDB checks only whether a non-memory database file exists and its byte
// size. It never opens or reads the database, and the path is never stored.
func statDB(dbPath string) (bool, int64) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" || trimmed == ":memory:" {
		return false, 0
	}
	expanded := telemetry.ExpandHome(trimmed)
	info, err := os.Stat(expanded)
	if err != nil || info.IsDir() {
		return false, 0
	}
	return true, info.Size()
}

func renderMarkdown(kind, body string, diag Diagnostics) string {
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	if body != "" {
		b.WriteString(body)
		b.WriteString("\n\n")
	} else {
		b.WriteString(defaultBodyPromptForKind(kind))
		b.WriteString("\n\n")
	}

	b.WriteString("## Diagnostics\n\n")
	b.WriteString("```yaml\n")
	fmt.Fprintf(&b, "holt_version: %s\n", diag.HoltVersion)
	fmt.Fprintf(&b, "go_version: %s\n", diag.GoVersion)
	fmt.Fprintf(&b, "os: %s\n", diag.OS)
	fmt.Fprintf(&b, "arch: %s\n", diag.Arch)
	fmt.Fprintf(&b, "embeddings_configured: %t\n", diag.EmbeddingsConfigured)
	fmt.Fprintf(&b, "telemetry_enabled: %t\n", diag.TelemetryEnabled)
	fmt.Fprintf(&b, "db_exists: %t\n", diag.DBExists)
	fmt.Fprintf(&b, "db_size_bytes: %d\n", diag.DBSizeBytes)
	if len(diag.TelemetryCounters) > 0 {
		b.WriteString("telemetry_counters:\n")
		keys := make([]string, 0, len(diag.TelemetryCounters))
		for k := range diag.TelemetryCounters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s: %d\n", k, diag.TelemetryCounters[k])
		}
	}
	b.WriteString("```\n")
	return b.String()
}

func encodeIssueURL(label, title, body string) string {
	q := url.Values{}
	q.Set("labels", label)
	if title != "" {
		q.Set("title", title)
	}
	if body != "" {
		q.Set("body", body)
	}
	return IssueNewBaseURL + "?" + q.Encode()
}

func buildIssueURL(label, title, body string) string {
	full := encodeIssueURL(label, title, body)
	if len(full) <= MaxIssueURLLen {
		return full
	}

	// If title itself makes even an empty-prefix URL exceed MaxIssueURLLen,
	// trim the URL title first so the final URL always stays within budget.
	urlTitle := title
	if len(encodeIssueURL(label, urlTitle, truncationNotice)) > MaxIssueURLLen {
		titleRunes := []rune(urlTitle)
		lo, hi := 0, len(titleRunes)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			candidate := string(titleRunes[:mid])
			if len(encodeIssueURL(label, candidate, truncationNotice)) <= MaxIssueURLLen {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		urlTitle = string(titleRunes[:lo])
	}

	// Binary search the longest rune prefix of body that fits with truncationNotice.
	bodyRunes := []rune(body)
	lo, hi := 0, len(bodyRunes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		candidate := strings.TrimRight(string(bodyRunes[:mid]), " \t\r\n") + truncationNotice
		if len(encodeIssueURL(label, urlTitle, candidate)) <= MaxIssueURLLen {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	trimmedBody := strings.TrimRight(string(bodyRunes[:lo]), " \t\r\n") + truncationNotice
	return encodeIssueURL(label, urlTitle, trimmedBody)
}

// WriteReport writes the local Markdown diagnostic report to path with mode 0600.
func WriteReport(path string, markdown string) (string, error) {
	resolved := telemetry.ExpandHome(strings.TrimSpace(path))
	if resolved == "" {
		return "", fmt.Errorf("output path is empty")
	}
	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create report directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".holt-feedback-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create report temp file: %w", err)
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
		return "", fmt.Errorf("chmod report temp file: %w", err)
	}
	if _, err := tmp.WriteString(markdown); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write report temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync report temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close report temp file: %w", err)
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		return "", fmt.Errorf("rename report file: %w", err)
	}
	cleanup = false
	return resolved, nil
}

// FormatText writes a human-readable diagnostic report and pre-filled GitHub
// issue URL to w.
func (r Report) FormatText(w io.Writer) {
	fmt.Fprintf(w, "Holt Feedback Report (%s)\n\n", r.Kind)
	fmt.Fprint(w, r.ReportMarkdown)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Pre-filled GitHub Issue URL:")
	fmt.Fprintln(w, r.IssueURL)
	if r.OutputFile != "" {
		fmt.Fprintf(w, "\nSaved local report: %s\n", r.OutputFile)
	}
}

// FormatJSON writes the structured feedback report as indented JSON to w.
func (r Report) FormatJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}
