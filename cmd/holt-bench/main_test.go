package main

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComputePercentile(t *testing.T) {
	t.Run("empty slice", func(t *testing.T) {
		if got := computePercentile(nil, 50); got != 0 {
			t.Fatalf("expected 0 for empty slice, got %v", got)
		}
	})

	t.Run("single element", func(t *testing.T) {
		for _, p := range []float64{0, 50, 95, 99, 100} {
			if got := computePercentile([]float64{4.25}, p); got != 4.25 {
				t.Fatalf("p=%v: expected 4.25, got %v", p, got)
			}
		}
	})

	t.Run("even length interpolation", func(t *testing.T) {
		vals := []float64{1, 2, 3, 4}
		if got := computePercentile(vals, 0); got != 1 {
			t.Errorf("p0: expected 1, got %v", got)
		}
		if got := computePercentile(vals, 50); math.Abs(got-2.5) > 1e-9 {
			t.Errorf("p50: expected 2.5, got %v", got)
		}
		if got := computePercentile(vals, 100); got != 4 {
			t.Errorf("p100: expected 4, got %v", got)
		}
	})

	t.Run("hundred samples p50 p95 p99", func(t *testing.T) {
		vals := make([]float64, 100)
		for i := range vals {
			vals[i] = float64(i + 1)
		}
		p50 := computePercentile(vals, 50)
		p95 := computePercentile(vals, 95)
		p99 := computePercentile(vals, 99)

		if math.Abs(p50-50.5) > 1e-9 {
			t.Errorf("p50: expected 50.5, got %v", p50)
		}
		if math.Abs(p95-95.05) > 1e-9 {
			t.Errorf("p95: expected 95.05, got %v", p95)
		}
		if math.Abs(p99-99.01) > 1e-9 {
			t.Errorf("p99: expected 99.01, got %v", p99)
		}
		if !(p50 <= p95 && p95 <= p99) {
			t.Errorf("percentiles not monotonic: p50=%v p95=%v p99=%v", p50, p95, p99)
		}
	})
}

func TestSummarizeSamples(t *testing.T) {
	s := summarizeSamples("fts5_search", 250, []float64{5.0, 1.0, 3.0, 2.0, 4.0})
	if s.Name != "fts5_search" || s.Docs != 250 || s.Iterations != 5 {
		t.Fatalf("unexpected metadata: %+v", s)
	}
	if s.TotalMS != 15.0 || s.MinMS != 1.0 || s.MeanMS != 3.0 || s.P50MS != 3.0 || s.MaxMS != 5.0 {
		t.Fatalf("unexpected summary metrics: %+v", s)
	}
	if s.P95MS < s.P50MS || s.P99MS < s.P95MS || s.MaxMS < s.P99MS {
		t.Fatalf("non-monotonic percentiles: %+v", s)
	}
	if s.QPS <= 0 {
		t.Fatalf("expected positive QPS, got %v", s.QPS)
	}

	empty := summarizeSamples("empty", 10, nil)
	if empty.Iterations != 0 || empty.TotalMS != 0 || empty.QPS != 0 {
		t.Fatalf("unexpected empty summary: %+v", empty)
	}
}

func TestParseArgsAndValidation(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		var stderr bytes.Buffer
		cfg, help, err := parseArgs(nil, &stderr)
		if err != nil || help {
			t.Fatalf("unexpected err=%v help=%v", err, help)
		}
		if cfg.docs != defaultDocs || cfg.warmup != defaultWarmup || cfg.iterations != defaultIterations || cfg.maxP95MS != 0 || cfg.asJSON || cfg.jsonOut != "" {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("help returns 0", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--help"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0 for --help, got %d", code)
		}
	})

	invalidCases := [][]string{
		{"--docs", "0"},
		{"--docs", "-5"},
		{"--warmup", "-1"},
		{"--iterations", "0"},
		{"--max-p95-ms", "-1"},
		{"--max-p95-ms", "NaN"},
		{"--unknown-flag"},
		{"extra-positional"},
	}
	for _, args := range invalidCases {
		var stdout, stderr bytes.Buffer
		code := run(args, &stdout, &stderr)
		if code != 2 {
			t.Errorf("args %v: expected exit code 2, got %d (stderr=%q)", args, code, stderr.String())
		}
	}
}

func TestRunEndToEndJSONAndRuntime(t *testing.T) {
	var stdout, stderr bytes.Buffer
	start := time.Now()
	code := run([]string{"--docs", "60", "--warmup", "3", "--iterations", "20", "--json"}, &stdout, &stderr)
	wall := time.Since(start)

	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr.String())
	}
	if wall >= 30*time.Second {
		t.Fatalf("benchmark exceeded 30s runtime limit: %v", wall)
	}

	var report BenchmarkReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid json output: %v\nraw:\n%s", err, stdout.String())
	}
	if report.SchemaVersion != 1 {
		t.Errorf("expected schema_version=1, got %d", report.SchemaVersion)
	}
	if report.Benchmark != "holt_search" {
		t.Errorf("expected benchmark=holt_search, got %q", report.Benchmark)
	}
	if report.Docs != 60 || report.Warmup != 3 || report.Iterations != 20 {
		t.Errorf("unexpected config fields: %+v", report)
	}
	if report.ElapsedS <= 0 || report.ElapsedS >= 30 {
		t.Errorf("unexpected elapsed_s: %v", report.ElapsedS)
	}
	if !report.Passed {
		t.Errorf("expected passed=true")
	}

	wantScenarios := []string{"fts5_search", "hybrid_search", "filtered_search"}
	if len(report.Scenarios) != len(wantScenarios) {
		t.Fatalf("expected %d scenarios, got %d", len(wantScenarios), len(report.Scenarios))
	}
	for i, wantName := range wantScenarios {
		sc := report.Scenarios[i]
		if sc.Name != wantName {
			t.Errorf("scenario[%d]: expected name %q, got %q", i, wantName, sc.Name)
		}
		if sc.Iterations != 20 || sc.Docs != 60 {
			t.Errorf("scenario %s: unexpected counts: %+v", sc.Name, sc)
		}
		if sc.TotalMS <= 0 || sc.MinMS <= 0 || sc.MeanMS <= 0 || sc.P50MS <= 0 || sc.P95MS <= 0 || sc.P99MS <= 0 || sc.MaxMS <= 0 || sc.QPS <= 0 {
			t.Errorf("scenario %s: expected all positive metrics, got %+v", sc.Name, sc)
		}
		if !(sc.MinMS <= sc.P50MS && sc.P50MS <= sc.P95MS && sc.P95MS <= sc.P99MS && sc.P99MS <= sc.MaxMS) {
			t.Errorf("scenario %s: non-monotonic latencies: %+v", sc.Name, sc)
		}
	}
}

func TestRunMaxP95PassAndFail(t *testing.T) {
	t.Run("passes generous ceiling", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--docs", "20", "--warmup", "1", "--iterations", "5", "--max-p95-ms", "10000", "--json"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr.String())
		}
		var report BenchmarkReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if !report.Passed || report.MaxP95MS != 10000 {
			t.Fatalf("expected passed=true and max_p95_ms=10000, got %+v", report)
		}
	})

	t.Run("fails impossible ceiling", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--docs", "20", "--warmup", "1", "--iterations", "5", "--max-p95-ms", "0.00001", "--json"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit 1, got %d; stderr=%q", code, stderr.String())
		}
		var report BenchmarkReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if report.Passed {
			t.Fatalf("expected passed=false, got %+v", report)
		}
		if !strings.Contains(stderr.String(), "--max-p95-ms") {
			t.Errorf("expected threshold failure message in stderr, got %q", stderr.String())
		}
	})
}

func TestRunJSONOutAndTableOutput(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "nested", "bench.json")
	var stdout, stderr bytes.Buffer
	code := run([]string{"--docs", "25", "--warmup", "2", "--iterations", "10", "--json-out", outPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr.String())
	}

	table := stdout.String()
	for _, want := range []string{"Holt Critical-Path Search Microbenchmark (PASS)", "fts5_search", "hybrid_search", "filtered_search"} {
		if !strings.Contains(table, want) {
			t.Errorf("expected %q in table output, got:\n%s", want, table)
		}
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read --json-out file: %v", err)
	}
	var report BenchmarkReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("invalid json in --json-out file: %v\nraw:\n%s", err, string(raw))
	}
	if report.SchemaVersion != 1 || report.Benchmark != "holt_search" || !report.Passed || len(report.Scenarios) != 3 {
		t.Fatalf("unexpected report in --json-out: %+v", report)
	}
}
