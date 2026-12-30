package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const reportSchemaVersion = "1.0"

// BenchConfig records the benchmark parameters used to produce a report.
type BenchConfig struct {
	Scales        []int `json:"scales"`
	Queries       int   `json:"queries"`
	Warmup        int   `json:"warmup"`
	WriteOps      int   `json:"write_ops"`
	ColdStartRuns int   `json:"cold_start_runs"`
	EmbeddingDim  int   `json:"embedding_dim"`
	Seed          int64 `json:"seed"`
}

// BinaryMetrics captures static binary size metadata.
type BinaryMetrics struct {
	SizeBytes    int64   `json:"size_bytes"`
	SizeMiB      float64 `json:"size_mib"`
	BuildCommand string  `json:"build_command"`
}

// ColdStartMetrics captures CLI and HTTP server cold-start latency distributions.
type ColdStartMetrics struct {
	WarmupRuns int          `json:"warmup_runs"`
	CLI        LatencyStats `json:"cli_ms"`
	Server     LatencyStats `json:"server_ms"`
}

// LatencyStats summarizes a sample of durations in milliseconds.
type LatencyStats struct {
	Samples int     `json:"samples"`
	MinMS   float64 `json:"min_ms"`
	MeanMS  float64 `json:"mean_ms"`
	P50MS   float64 `json:"p50_ms"`
	P95MS   float64 `json:"p95_ms"`
	P99MS   float64 `json:"p99_ms"`
	MaxMS   float64 `json:"max_ms"`
}

// WriteMetrics captures zero-LLM UpsertMemory throughput and latency.
type WriteMetrics struct {
	Ops          int          `json:"ops"`
	TotalMS      float64      `json:"total_ms"`
	WritesPerSec float64      `json:"writes_per_sec"`
	Latency      LatencyStats `json:"latency_ms"`
}

// ScaleResult captures isolated benchmark measurements for one corpus scale.
type ScaleResult struct {
	Scale          int          `json:"scale"`
	DBSizeBytes    int64        `json:"db_size_bytes"`
	DBSizeMiB      float64      `json:"db_size_mib"`
	PeakRSSBytes   int64        `json:"peak_rss_bytes"`
	PeakRSSMiB     float64      `json:"peak_rss_mib"`
	SeedDurationMS float64      `json:"seed_duration_ms"`
	ZeroLLMWrite   WriteMetrics `json:"zero_llm_write"`
	FTS5Search     LatencyStats `json:"fts5_search_ms"`
	HybridSearch   LatencyStats `json:"hybrid_search_ms"`
}

// BenchmarkReport is the top-level hardware-labeled benchmark output.
type BenchmarkReport struct {
	SchemaVersion string           `json:"schema_version"`
	Hardware      HardwareInfo     `json:"hardware"`
	Config        BenchConfig      `json:"config"`
	Binary        BinaryMetrics    `json:"binary"`
	ColdStart     ColdStartMetrics `json:"cold_start"`
	Scales        []ScaleResult    `json:"scales"`
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func bytesToMiB(b int64) float64 {
	if b <= 0 {
		return 0
	}
	return round2(float64(b) / (1024 * 1024))
}

// computeLatencyStats calculates min, mean, p50, p95, p99, and max in milliseconds
// from a slice of durations.
func computeLatencyStats(samples []time.Duration) LatencyStats {
	n := len(samples)
	if n == 0 {
		return LatencyStats{}
	}

	ms := make([]float64, n)
	var sum float64
	for i, d := range samples {
		v := float64(d) / float64(time.Millisecond)
		ms[i] = v
		sum += v
	}
	sort.Float64s(ms)

	return LatencyStats{
		Samples: n,
		MinMS:   round3(ms[0]),
		MeanMS:  round3(sum / float64(n)),
		P50MS:   round3(percentileSorted(ms, 0.50)),
		P95MS:   round3(percentileSorted(ms, 0.95)),
		P99MS:   round3(percentileSorted(ms, 0.99)),
		MaxMS:   round3(ms[n-1]),
	}
}

// percentileSorted computes a linearly interpolated percentile p in [0, 1]
// over a non-empty sorted slice of floats.
func percentileSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	pos := p * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func formatIntCommas(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 && !(neg && b.Len() == 1) {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// renderMarkdown formats a BenchmarkReport as plain GitHub-flavored Markdown tables.
func renderMarkdown(r BenchmarkReport) string {
	var b strings.Builder

	b.WriteString("# Holt Benchmark Report\n\n")

	b.WriteString("## Hardware and Build Metadata\n\n")
	b.WriteString("| Field | Value |\n")
	b.WriteString("| --- | --- |\n")
	fmt.Fprintf(&b, "| OS / Arch | `%s/%s` |\n", r.Hardware.OS, r.Hardware.Arch)
	fmt.Fprintf(&b, "| CPU | %s |\n", r.Hardware.CPUModel)
	fmt.Fprintf(&b, "| CPU Cores | %d |\n", r.Hardware.CPUCores)
	if r.Hardware.RAMBytes > 0 {
		fmt.Fprintf(&b, "| RAM | %.2f GiB (%s bytes) |\n", r.Hardware.RAMGiB, formatIntCommas(r.Hardware.RAMBytes))
	} else {
		b.WriteString("| RAM | unknown |\n")
	}
	fmt.Fprintf(&b, "| Go Version | `%s` |\n", r.Hardware.GoVersion)
	fmt.Fprintf(&b, "| Holt Version | `%s` |\n", r.Hardware.HoltVersion)
	fmt.Fprintf(&b, "| Git Commit | `%s` |\n", r.Hardware.GitCommit)
	fmt.Fprintf(&b, "| Timestamp (UTC) | `%s` |\n", r.Hardware.TimestampUTC)

	b.WriteString("\n## Static Binary Size and Cold Start\n\n")
	b.WriteString("| Metric | Value |\n")
	b.WriteString("| --- | --- |\n")
	fmt.Fprintf(&b, "| Static Binary Size | %.2f MiB (%s bytes) |\n", r.Binary.SizeMiB, formatIntCommas(r.Binary.SizeBytes))
	fmt.Fprintf(&b, "| Build Command | `%s` |\n", r.Binary.BuildCommand)

	b.WriteString("\n| Cold-Start Target | Runs | p50 (ms) | p95 (ms) | p99 (ms) | Mean (ms) |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: |\n")
	fmt.Fprintf(
		&b,
		"| CLI (`holt version`) | %d | %.3f | %.3f | %.3f | %.3f |\n",
		r.ColdStart.CLI.Samples,
		r.ColdStart.CLI.P50MS,
		r.ColdStart.CLI.P95MS,
		r.ColdStart.CLI.P99MS,
		r.ColdStart.CLI.MeanMS,
	)
	fmt.Fprintf(
		&b,
		"| Server (`holt serve` to `/healthz` 200) | %d | %.3f | %.3f | %.3f | %.3f |\n",
		r.ColdStart.Server.Samples,
		r.ColdStart.Server.P50MS,
		r.ColdStart.Server.P95MS,
		r.ColdStart.Server.P99MS,
		r.ColdStart.Server.MeanMS,
	)

	b.WriteString("\n## Zero-LLM Write Throughput\n\n")
	b.WriteString("| Scale (records) | Measured Writes | Writes/sec | p50 (ms) | p95 (ms) | p99 (ms) | Mean (ms) |\n")
	b.WriteString("| ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, s := range r.Scales {
		fmt.Fprintf(
			&b,
			"| %s | %s | %.2f | %.3f | %.3f | %.3f | %.3f |\n",
			formatIntCommas(int64(s.Scale)),
			formatIntCommas(int64(s.ZeroLLMWrite.Ops)),
			s.ZeroLLMWrite.WritesPerSec,
			s.ZeroLLMWrite.Latency.P50MS,
			s.ZeroLLMWrite.Latency.P95MS,
			s.ZeroLLMWrite.Latency.P99MS,
			s.ZeroLLMWrite.Latency.MeanMS,
		)
	}

	b.WriteString("\n## Retrieval Latency (Hybrid FTS5 + Vector vs FTS5-Only)\n\n")
	b.WriteString("| Scale (records) | Queries | Hybrid p50 (ms) | Hybrid p95 (ms) | Hybrid p99 (ms) | FTS5 p50 (ms) | FTS5 p95 (ms) | FTS5 p99 (ms) |\n")
	b.WriteString("| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, s := range r.Scales {
		fmt.Fprintf(
			&b,
			"| %s | %d | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f |\n",
			formatIntCommas(int64(s.Scale)),
			s.HybridSearch.Samples,
			s.HybridSearch.P50MS,
			s.HybridSearch.P95MS,
			s.HybridSearch.P99MS,
			s.FTS5Search.P50MS,
			s.FTS5Search.P95MS,
			s.FTS5Search.P99MS,
		)
	}

	b.WriteString("\n## Memory and Storage Footprint\n\n")
	b.WriteString("| Scale (records) | Peak RSS (MiB) | Peak RSS (bytes) | SQLite DB Size (MiB) | SQLite DB Size (bytes) |\n")
	b.WriteString("| ---: | ---: | ---: | ---: | ---: |\n")
	for _, s := range r.Scales {
		fmt.Fprintf(
			&b,
			"| %s | %.2f | %s | %.2f | %s |\n",
			formatIntCommas(int64(s.Scale)),
			s.PeakRSSMiB,
			formatIntCommas(s.PeakRSSBytes),
			s.DBSizeMiB,
			formatIntCommas(s.DBSizeBytes),
		)
	}

	scaleLabels := make([]string, len(r.Config.Scales))
	for i, sc := range r.Config.Scales {
		scaleLabels[i] = formatIntCommas(int64(sc))
	}
	b.WriteString("\n## Benchmark Configuration\n\n")
	fmt.Fprintf(
		&b,
		"- Scales: %s\n- Queries per mode: %d (warmup: %d)\n- Zero-LLM write ops per scale: %d\n- Cold-start runs: %d (warmup: %d)\n- Embedding dimension: %d\n- Seed: %d\n",
		strings.Join(scaleLabels, ", "),
		r.Config.Queries,
		r.Config.Warmup,
		r.Config.WriteOps,
		r.Config.ColdStartRuns,
		r.ColdStart.WarmupRuns,
		r.Config.EmbeddingDim,
		r.Config.Seed,
	)

	return b.String()
}
