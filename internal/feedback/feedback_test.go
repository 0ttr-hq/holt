package feedback

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/telemetry"
)

func TestLabelForKind(t *testing.T) {
	cases := []struct {
		kind    string
		want    string
		wantErr bool
	}{
		{kind: "bug", want: "bug"},
		{kind: "BUG", want: "bug"},
		{kind: "feature", want: "enhancement"},
		{kind: "question", want: "question"},
		{kind: "invalid", wantErr: true},
	}
	for _, tc := range cases {
		got, err := LabelForKind(tc.kind)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("LabelForKind(%q) expected error, got %q", tc.kind, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("LabelForKind(%q) unexpected error: %v", tc.kind, err)
		}
		if got != tc.want {
			t.Fatalf("LabelForKind(%q)=%q want %q", tc.kind, got, tc.want)
		}
	}
}

func TestBuildZeroPIIAndURLParams(t *testing.T) {
	tmpDir := t.TempDir()
	secretDBPath := filepath.Join(tmpDir, "alice-private-dir", "top-secret-memory.db")
	if err := os.MkdirAll(filepath.Dir(secretDBPath), 0o700); err != nil {
		t.Fatalf("mkdir db dir: %v", err)
	}
	dbContent := []byte("super secret memory content that must never be read or leaked")
	if err := os.WriteFile(secretDBPath, dbContent, 0o600); err != nil {
		t.Fatalf("write fake db: %v", err)
	}

	report, err := Build(Options{
		Kind:                 "feature",
		Title:                "Support tag negation in search",
		Body:                 "Allow excluding a tag during search queries.",
		DBPath:               secretDBPath,
		HoltVersion:          "1.0.0",
		EmbeddingsConfigured: true,
		TelemetryEnabled:     false,
		IncludeTelemetry:     false,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if report.Repo != DefaultRepo {
		t.Fatalf("repo=%q want %q", report.Repo, DefaultRepo)
	}
	if report.Kind != "feature" {
		t.Fatalf("kind=%q want feature", report.Kind)
	}
	if report.Title != "Support tag negation in search" {
		t.Fatalf("title=%q", report.Title)
	}
	if !report.Diagnostics.DBExists || report.Diagnostics.DBSizeBytes != int64(len(dbContent)) {
		t.Fatalf("unexpected db diagnostics: %+v", report.Diagnostics)
	}
	if !report.Diagnostics.EmbeddingsConfigured {
		t.Fatalf("expected embeddings_configured=true")
	}
	if report.Diagnostics.HoltVersion != "1.0.0" ||
		report.Diagnostics.GoVersion != runtime.Version() ||
		report.Diagnostics.OS != runtime.GOOS ||
		report.Diagnostics.Arch != runtime.GOARCH {
		t.Fatalf("unexpected runtime diagnostics: %+v", report.Diagnostics)
	}
	if report.Diagnostics.TelemetryCounters != nil {
		t.Fatalf("expected nil telemetry_counters when IncludeTelemetry=false, got %+v", report.Diagnostics.TelemetryCounters)
	}

	// Verify IssueURL structure and query parameters.
	if !strings.HasPrefix(report.IssueURL, IssueNewBaseURL+"?") {
		t.Fatalf("issue_url=%q must start with %s?", report.IssueURL, IssueNewBaseURL)
	}
	parsed, err := url.Parse(report.IssueURL)
	if err != nil {
		t.Fatalf("url.Parse(issue_url): %v", err)
	}
	q := parsed.Query()
	if q.Get("labels") != "enhancement" {
		t.Fatalf("labels=%q want enhancement", q.Get("labels"))
	}
	if q.Get("title") != "Support tag negation in search" {
		t.Fatalf("title param=%q", q.Get("title"))
	}
	if !strings.Contains(q.Get("body"), "Allow excluding a tag during search queries.") {
		t.Fatalf("body param missing user text: %q", q.Get("body"))
	}
	if !strings.Contains(q.Get("body"), "embeddings_configured: true") {
		t.Fatalf("body param missing diagnostics: %q", q.Get("body"))
	}

	// Verify zero PII, DB paths, or DB contents leak into markdown, URL, or JSON.
	var jsonBuf bytes.Buffer
	if err := report.FormatJSON(&jsonBuf); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	combined := report.ReportMarkdown + "\n" + report.IssueURL + "\n" + jsonBuf.String()
	for _, forbidden := range []string{
		secretDBPath,
		"alice-private-dir",
		"top-secret-memory.db",
		"super secret memory content",
	} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("feedback output leaked %q:\n%s", forbidden, combined)
		}
	}
}

func TestBuildIncludeTelemetryOptIn(t *testing.T) {
	t.Setenv(telemetry.EnvDoNotTrack, "")
	if err := os.Unsetenv(telemetry.EnvDoNotTrack); err != nil {
		t.Fatalf("unset DO_NOT_TRACK: %v", err)
	}

	tFile := filepath.Join(t.TempDir(), "telemetry.json")
	rec := telemetry.New(telemetry.Config{
		Enabled:     true,
		FilePath:    tFile,
		HoltVersion: "1.0.0",
	})
	if err := rec.Record(telemetry.EventCmdServe); err != nil {
		t.Fatalf("Record cmd.serve: %v", err)
	}
	if err := rec.Record(telemetry.EventAPIMemorySearch); err != nil {
		t.Fatalf("Record api.memory_search: %v", err)
	}

	// Default (IncludeTelemetry=false): counters omitted even when file exists.
	withoutTel, err := Build(Options{
		Kind:             "bug",
		DBPath:           ":memory:",
		HoltVersion:      "1.0.0",
		IncludeTelemetry: false,
		TelemetryFile:    tFile,
	})
	if err != nil {
		t.Fatalf("Build without telemetry: %v", err)
	}
	if len(withoutTel.Diagnostics.TelemetryCounters) != 0 {
		t.Fatalf("expected telemetry_counters omitted when IncludeTelemetry=false, got %+v", withoutTel.Diagnostics.TelemetryCounters)
	}
	var rawJSON bytes.Buffer
	if err := withoutTel.FormatJSON(&rawJSON); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	if strings.Contains(rawJSON.String(), "telemetry_counters") {
		t.Fatalf("JSON must omit telemetry_counters when IncludeTelemetry=false:\n%s", rawJSON.String())
	}

	// Explicit IncludeTelemetry=true: counters included, file path still never leaked.
	withTel, err := Build(Options{
		Kind:             "bug",
		DBPath:           ":memory:",
		HoltVersion:      "1.0.0",
		TelemetryEnabled: true,
		IncludeTelemetry: true,
		TelemetryFile:    tFile,
	})
	if err != nil {
		t.Fatalf("Build with telemetry: %v", err)
	}
	if withTel.Diagnostics.TelemetryCounters[telemetry.EventCmdServe] != 1 ||
		withTel.Diagnostics.TelemetryCounters[telemetry.EventAPIMemorySearch] != 1 {
		t.Fatalf("unexpected telemetry counters: %+v", withTel.Diagnostics.TelemetryCounters)
	}
	if !strings.Contains(withTel.ReportMarkdown, "api.memory_search: 1") {
		t.Fatalf("markdown missing telemetry counters:\n%s", withTel.ReportMarkdown)
	}
	if strings.Contains(withTel.ReportMarkdown, tFile) || strings.Contains(withTel.IssueURL, tFile) {
		t.Fatalf("telemetry file path leaked into feedback output")
	}
}

func TestBuildURLTruncationWithinLimit(t *testing.T) {
	hugeBody := strings.Repeat("Detailed reproduction step with unicode café and #symbols.\n", 200)
	report, err := Build(Options{
		Kind:        "bug",
		Title:       "Long report test",
		Body:        hugeBody,
		DBPath:      ":memory:",
		HoltVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(report.IssueURL) > MaxIssueURLLen {
		t.Fatalf("issue_url length=%d exceeds MaxIssueURLLen=%d", len(report.IssueURL), MaxIssueURLLen)
	}
	parsed, err := url.Parse(report.IssueURL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	bodyParam := parsed.Query().Get("body")
	if !strings.Contains(bodyParam, "Diagnostic report truncated") {
		t.Fatalf("expected truncation note in URL body param, got %q", bodyParam)
	}
	// Full local markdown report must remain untruncated.
	if !strings.Contains(report.ReportMarkdown, hugeBody) {
		t.Fatalf("expected full untruncated body in ReportMarkdown")
	}
}

func TestWriteReportPermissionsAndJSONSchema(t *testing.T) {
	report, err := Build(Options{
		Kind:        "question",
		Title:       "How does WAL checkpoint work?",
		DBPath:      ":memory:",
		HoltVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	outPath := filepath.Join(t.TempDir(), "reports", "feedback.md")
	written, err := WriteReport(outPath, report.ReportMarkdown)
	if err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	report.OutputFile = written

	info, err := os.Stat(written)
	if err != nil {
		t.Fatalf("stat report file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("report file mode=%o want 0600", perm)
	}
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("read report file: %v", err)
	}
	if string(raw) != report.ReportMarkdown {
		t.Fatalf("written report content mismatch")
	}

	var buf bytes.Buffer
	if err := report.FormatJSON(&buf); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}
	for _, key := range []string{"repo", "kind", "title", "issue_url", "diagnostics", "report_markdown", "output_file"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("JSON output missing key %q: %+v", key, decoded)
		}
	}
}
