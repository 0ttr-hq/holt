package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/vector"
)

func TestComputeLatencyStats(t *testing.T) {
	empty := computeLatencyStats(nil)
	if empty.Samples != 0 || empty.P50MS != 0 {
		t.Fatalf("expected zero stats for empty input, got %+v", empty)
	}

	single := computeLatencyStats([]time.Duration{5 * time.Millisecond})
	if single.Samples != 1 || single.MinMS != 5 || single.P50MS != 5 || single.P95MS != 5 || single.P99MS != 5 || single.MaxMS != 5 || single.MeanMS != 5 {
		t.Fatalf("unexpected single-sample stats: %+v", single)
	}

	// Unsorted input 1ms..100ms
	samples := make([]time.Duration, 100)
	for i := 0; i < 100; i++ {
		samples[i] = time.Duration(100-i) * time.Millisecond
	}
	stats := computeLatencyStats(samples)
	if stats.Samples != 100 {
		t.Fatalf("expected 100 samples, got %d", stats.Samples)
	}
	if stats.MinMS != 1.0 || stats.MaxMS != 100.0 {
		t.Fatalf("expected min=1 max=100, got min=%v max=%v", stats.MinMS, stats.MaxMS)
	}
	if math.Abs(stats.MeanMS-50.5) > 0.001 {
		t.Fatalf("expected mean 50.5, got %v", stats.MeanMS)
	}
	if math.Abs(stats.P50MS-50.5) > 0.001 {
		t.Fatalf("expected p50 50.5, got %v", stats.P50MS)
	}
	if math.Abs(stats.P95MS-95.05) > 0.001 {
		t.Fatalf("expected p95 95.05, got %v", stats.P95MS)
	}
	if math.Abs(stats.P99MS-99.01) > 0.001 {
		t.Fatalf("expected p99 99.01, got %v", stats.P99MS)
	}
}

func TestDeterministicEmbedder(t *testing.T) {
	ctx := context.Background()
	emb1 := NewDeterministicEmbedder(768, 42)
	emb2 := NewDeterministicEmbedder(768, 42)

	v1, err := emb1.Embed(ctx, "sqlite wal checkpoint latency")
	if err != nil {
		t.Fatalf("embed failed: %v", err)
	}
	v2, err := emb2.Embed(ctx, "sqlite wal checkpoint latency")
	if err != nil {
		t.Fatalf("embed 2 failed: %v", err)
	}
	if len(v1) != 768 || len(v2) != 768 {
		t.Fatalf("expected 768 dims, got %d and %d", len(v1), len(v2))
	}
	for i := range v1 {
		if v1[i] != v2[i] {
			t.Fatalf("non-deterministic vector at dim %d: %v != %v", i, v1[i], v2[i])
		}
	}

	norm := vector.Norm(v1)
	if math.Abs(norm-1.0) > 1e-6 {
		t.Fatalf("expected unit vector norm ~1.0, got %v", norm)
	}

	// Related text should score meaningfully higher than unrelated text.
	vRelated, err := emb1.Embed(ctx, "sqlite checkpoint domain:sqlite")
	if err != nil {
		t.Fatalf("embed related failed: %v", err)
	}
	vUnrelated, err := emb1.Embed(ctx, "graphql schema rotation")
	if err != nil {
		t.Fatalf("embed unrelated failed: %v", err)
	}
	simRelated := vector.CosineSimilarity(v1, vRelated)
	simUnrelated := vector.CosineSimilarity(v1, vUnrelated)
	if simRelated <= simUnrelated {
		t.Fatalf("expected related similarity (%v) > unrelated similarity (%v)", simRelated, simUnrelated)
	}

	// Blank input should return nil, nil.
	blank, err := emb1.Embed(ctx, "   \t\n  ")
	if err != nil || blank != nil {
		t.Fatalf("expected nil, nil for blank input, got %v, %v", blank, err)
	}

	// Cancelled context should propagate error.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := emb1.Embed(cctx, "sqlite"); err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

func TestHardwareParsingAndPrivacy(t *testing.T) {
	cpuSample := "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R)   CPU @ 2.50GHz\n"
	if got := parseLinuxCPUModel(cpuSample); got != "Intel(R) Xeon(R) CPU @ 2.50GHz" {
		t.Fatalf("unexpected parsed cpu model: %q", got)
	}
	if got := parseLinuxCPUModel("no cpu fields here\n"); got != "unknown" {
		t.Fatalf("expected unknown fallback, got %q", got)
	}

	memSample := "MemTotal:       16384000 kB\nMemFree:        123456 kB\n"
	if got := parseLinuxMemTotalBytes(memSample); got != 16384000*1024 {
		t.Fatalf("unexpected parsed mem total: %d", got)
	}

	statusSample := "Name:\tholt-bench\nVmPeak:\t  500000 kB\nVmHWM:\t  123456 kB\n"
	if got := parseLinuxVmHWMBytes(statusSample); got != 123456*1024 {
		t.Fatalf("unexpected parsed VmHWM: %d", got)
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	hw := collectHardwareInfo(repoRoot, "holt 1.0.0")
	if hw.OS != runtime.GOOS || hw.Arch != runtime.GOARCH {
		t.Fatalf("unexpected os/arch: %s/%s", hw.OS, hw.Arch)
	}
	if hw.CPUCores <= 0 {
		t.Fatalf("expected positive cpu_cores, got %d", hw.CPUCores)
	}
	if hw.GoVersion == "" || hw.HoltVersion != "holt 1.0.0" {
		t.Fatalf("unexpected version metadata: %+v", hw)
	}
	if _, err := time.Parse(time.RFC3339, hw.TimestampUTC); err != nil {
		t.Fatalf("invalid RFC3339 timestamp_utc %q: %v", hw.TimestampUTC, err)
	}

	report := sampleReport(hw)
	assertNoPrivacyLeaks(t, report)
}

func TestJSONAndMarkdownFormatting(t *testing.T) {
	hw := HardwareInfo{
		OS:           "linux",
		Arch:         "amd64",
		CPUModel:     "Test CPU Model",
		CPUCores:     8,
		RAMBytes:     16 * 1024 * 1024 * 1024,
		RAMGiB:       16.0,
		GoVersion:    "go1.24.0",
		HoltVersion:  "holt 1.0.0",
		GitCommit:    "abc1234",
		TimestampUTC: "2026-01-01T00:00:00Z",
	}
	report := sampleReport(hw)

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	var decoded BenchmarkReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if decoded.SchemaVersion != reportSchemaVersion {
		t.Fatalf("unexpected schema_version: %q", decoded.SchemaVersion)
	}
	if len(decoded.Scales) != 1 || decoded.Scales[0].Scale != 1000 {
		t.Fatalf("unexpected decoded scales: %+v", decoded.Scales)
	}

	md := renderMarkdown(report)
	requiredSnippets := []string{
		"# Holt Benchmark Report",
		"## Hardware and Build Metadata",
		"## Static Binary Size and Cold Start",
		"## Zero-LLM Write Throughput",
		"## Retrieval Latency (Hybrid FTS5 + Vector vs FTS5-Only)",
		"## Memory and Storage Footprint",
		"Test CPU Model",
		"1,000",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(md, snippet) {
			t.Fatalf("expected markdown to contain %q", snippet)
		}
	}
	if strings.Contains(md, "\u2014") {
		t.Fatal("markdown output must not contain em-dashes")
	}
}

func TestParseFlagsAndScales(t *testing.T) {
	scales, err := parseScales("1000, 10000,100000")
	if err != nil {
		t.Fatalf("parseScales valid failed: %v", err)
	}
	if len(scales) != 3 || scales[0] != 1000 || scales[1] != 10000 || scales[2] != 100000 {
		t.Fatalf("unexpected parsed scales: %v", scales)
	}

	for _, bad := range []string{"", "0", "-5", "100,,200", "abc"} {
		if _, err := parseScales(bad); err == nil {
			t.Fatalf("expected parseScales(%q) to fail", bad)
		}
	}

	var stderr bytes.Buffer
	if _, err := parseFlags([]string{"--worker"}, &stderr); err == nil {
		t.Fatal("expected --worker without --scale to fail")
	}
	if _, err := parseFlags([]string{"--queries", "0"}, &stderr); err == nil {
		t.Fatal("expected --queries 0 to fail")
	}
}

func TestEndToEndSmoke(t *testing.T) {
	tmpDir := t.TempDir()
	jsonPath := filepath.Join(tmpDir, "smoke.json")
	mdPath := filepath.Join(tmpDir, "smoke.md")

	var stdout, stderr bytes.Buffer
	exitCode := runCLI([]string{
		"--scales", "100",
		"--queries", "10",
		"--warmup", "2",
		"--write-ops", "20",
		"--cold-start-runs", "2",
		"--dim", "768",
		"--seed", "42",
		"--json-out", jsonPath,
		"--md-out", mdPath,
		"--quiet",
	}, &stdout, &stderr)
	if exitCode != 0 {
		t.Fatalf("smoke run failed with code %d: stderr=%s", exitCode, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected quiet mode to suppress stdout, got %q", stdout.String())
	}

	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read json output: %v", err)
	}
	var report BenchmarkReport
	if err := json.Unmarshal(rawJSON, &report); err != nil {
		t.Fatalf("unmarshal json output: %v", err)
	}

	if report.Binary.SizeBytes <= 0 || report.Binary.SizeMiB <= 0 {
		t.Fatalf("expected positive binary size, got %+v", report.Binary)
	}
	if report.ColdStart.CLI.Samples != 2 || report.ColdStart.CLI.P50MS <= 0 {
		t.Fatalf("unexpected CLI cold-start stats: %+v", report.ColdStart.CLI)
	}
	if report.ColdStart.Server.Samples != 2 || report.ColdStart.Server.P50MS <= 0 {
		t.Fatalf("unexpected server cold-start stats: %+v", report.ColdStart.Server)
	}
	if len(report.Scales) != 1 {
		t.Fatalf("expected 1 scale result, got %d", len(report.Scales))
	}

	s := report.Scales[0]
	if s.Scale != 100 {
		t.Fatalf("expected scale 100, got %d", s.Scale)
	}
	if s.DBSizeBytes <= 0 {
		t.Fatalf("expected positive db size, got %d", s.DBSizeBytes)
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && s.PeakRSSBytes <= 0 {
		t.Fatalf("expected positive peak RSS on %s, got %d", runtime.GOOS, s.PeakRSSBytes)
	}
	if s.ZeroLLMWrite.Ops != 20 || s.ZeroLLMWrite.WritesPerSec <= 0 {
		t.Fatalf("unexpected write metrics: %+v", s.ZeroLLMWrite)
	}
	if s.FTS5Search.Samples != 10 || s.FTS5Search.P50MS <= 0 {
		t.Fatalf("unexpected FTS5 stats: %+v", s.FTS5Search)
	}
	if s.HybridSearch.Samples != 10 || s.HybridSearch.P50MS <= 0 {
		t.Fatalf("unexpected hybrid stats: %+v", s.HybridSearch)
	}

	rawMD, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read markdown output: %v", err)
	}
	if !strings.Contains(string(rawMD), "# Holt Benchmark Report") {
		t.Fatalf("unexpected markdown content: %s", string(rawMD))
	}

	assertNoPrivacyLeaks(t, report)
}

func sampleReport(hw HardwareInfo) BenchmarkReport {
	return BenchmarkReport{
		SchemaVersion: reportSchemaVersion,
		Hardware:      hw,
		Config: BenchConfig{
			Scales:        []int{1000},
			Queries:       200,
			Warmup:        10,
			WriteOps:      1000,
			ColdStartRuns: 10,
			EmbeddingDim:  768,
			Seed:          42,
		},
		Binary: BinaryMetrics{
			SizeBytes:    14 * 1024 * 1024,
			SizeMiB:      14.0,
			BuildCommand: holtBuildCommandDesc,
		},
		ColdStart: ColdStartMetrics{
			WarmupRuns: 1,
			CLI:        LatencyStats{Samples: 10, MinMS: 1.5, MeanMS: 2.1, P50MS: 2.0, P95MS: 3.0, P99MS: 3.5, MaxMS: 4.0},
			Server:     LatencyStats{Samples: 10, MinMS: 15.0, MeanMS: 20.0, P50MS: 19.5, P95MS: 25.0, P99MS: 28.0, MaxMS: 30.0},
		},
		Scales: []ScaleResult{
			{
				Scale:          1000,
				DBSizeBytes:    8 * 1024 * 1024,
				DBSizeMiB:      8.0,
				PeakRSSBytes:   64 * 1024 * 1024,
				PeakRSSMiB:     64.0,
				SeedDurationMS: 250.0,
				ZeroLLMWrite: WriteMetrics{
					Ops:          1000,
					TotalMS:      500.0,
					WritesPerSec: 2000.0,
					Latency:      LatencyStats{Samples: 1000, MinMS: 0.2, MeanMS: 0.5, P50MS: 0.45, P95MS: 0.9, P99MS: 1.2, MaxMS: 2.5},
				},
				FTS5Search:   LatencyStats{Samples: 200, MinMS: 0.4, MeanMS: 0.8, P50MS: 0.75, P95MS: 1.3, P99MS: 1.6, MaxMS: 2.0},
				HybridSearch: LatencyStats{Samples: 200, MinMS: 1.2, MeanMS: 2.0, P50MS: 1.9, P95MS: 3.1, P99MS: 3.8, MaxMS: 4.5},
			},
		},
	}
}

func assertNoPrivacyLeaks(t *testing.T, report BenchmarkReport) {
	t.Helper()

	rawJSON, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	combined := string(rawJSON) + "\n" + renderMarkdown(report)

	if host, err := os.Hostname(); err == nil && len(host) >= 3 {
		// Guard against hostname leaking into any field.
		if strings.Contains(combined, host) {
			t.Fatalf("report output leaked hostname %q", host)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		if strings.Contains(combined, home) {
			t.Fatalf("report output leaked home directory %q", home)
		}
	}
	if user := strings.TrimSpace(os.Getenv("USER")); len(user) >= 3 && user != "root" && user != "linux" {
		if strings.Contains(combined, user) {
			t.Fatalf("report output leaked username %q", user)
		}
	}
}
