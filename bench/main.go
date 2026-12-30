package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

const (
	defaultScales        = "1000,10000,100000"
	defaultQueries       = 200
	defaultWarmup        = 10
	defaultWriteOps      = 1000
	defaultColdStartRuns = 10
	defaultEmbeddingDim  = 768
	defaultSeed          = 42
	coldStartWarmupRuns  = 1
	holtBuildCommandDesc = `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o <tmp>/holt ./cmd/holt`
)

type cliOptions struct {
	scalesRaw     string
	scales        []int
	queries       int
	warmup        int
	writeOps      int
	coldStartRuns int
	dim           int
	seed          int64
	jsonOut       string
	mdOut         string
	quiet         bool
	worker        bool
	scale         int
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "bench error: %v\n", err)
		return 2
	}

	ctx := context.Background()

	if opts.worker {
		res, err := runScaleWorker(ctx, opts.scale, opts.writeOps, opts.queries, opts.warmup, opts.dim, opts.seed)
		if err != nil {
			fmt.Fprintf(stderr, "bench worker (scale=%d) error: %v\n", opts.scale, err)
			return 1
		}
		enc := json.NewEncoder(stdout)
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(stderr, "bench worker encode json: %v\n", err)
			return 1
		}
		return 0
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(stderr, "bench error: %v\n", err)
		return 1
	}

	report, err := runOrchestrator(ctx, repoRoot, opts, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "bench error: %v\n", err)
		return 1
	}

	if err := emitOutputs(report, opts, stdout); err != nil {
		fmt.Fprintf(stderr, "bench output error: %v\n", err)
		return 1
	}
	return 0
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	fs := flag.NewFlagSet("holt-bench", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts cliOptions
	fs.StringVar(&opts.scalesRaw, "scales", defaultScales, "Comma-separated corpus sizes to benchmark")
	fs.IntVar(&opts.queries, "queries", defaultQueries, "Number of measured queries per retrieval mode per scale")
	fs.IntVar(&opts.warmup, "warmup", defaultWarmup, "Number of discarded warmup iterations before timed phases")
	fs.IntVar(&opts.writeOps, "write-ops", defaultWriteOps, "Number of measured zero-LLM UpsertMemory calls per scale")
	fs.IntVar(&opts.coldStartRuns, "cold-start-runs", defaultColdStartRuns, "Number of measured cold-start runs (after 1 warmup run)")
	fs.IntVar(&opts.dim, "dim", defaultEmbeddingDim, "Deterministic embedding vector dimensionality")
	fs.Int64Var(&opts.seed, "seed", defaultSeed, "Deterministic PRNG seed")
	fs.StringVar(&opts.jsonOut, "json-out", "", "Path to write hardware-labeled JSON report ('-' for stdout)")
	fs.StringVar(&opts.mdOut, "md-out", "", "Path to write Markdown report ('-' for stdout)")
	fs.BoolVar(&opts.quiet, "quiet", false, "Suppress printing the Markdown report to stdout")
	fs.BoolVar(&opts.worker, "worker", false, "Internal isolated scale worker mode")
	fs.IntVar(&opts.scale, "scale", 0, "Corpus size for internal --worker mode")

	if err := fs.Parse(args); err != nil {
		return opts, err
	}

	if opts.queries <= 0 {
		return opts, errors.New("--queries must be a positive integer")
	}
	if opts.warmup < 0 {
		return opts, errors.New("--warmup must be a non-negative integer")
	}
	if opts.writeOps <= 0 {
		return opts, errors.New("--write-ops must be a positive integer")
	}
	if opts.dim <= 0 {
		return opts, errors.New("--dim must be a positive integer")
	}

	if opts.worker {
		if opts.scale <= 0 {
			return opts, errors.New("--scale must be a positive integer when --worker is set")
		}
		return opts, nil
	}

	if opts.coldStartRuns <= 0 {
		return opts, errors.New("--cold-start-runs must be a positive integer")
	}
	scales, err := parseScales(opts.scalesRaw)
	if err != nil {
		return opts, err
	}
	opts.scales = scales
	return opts, nil
}

func parseScales(raw string) ([]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("--scales must not be empty")
	}
	parts := strings.Split(trimmed, ",")
	scales := make([]int, 0, len(parts))
	for _, p := range parts {
		item := strings.TrimSpace(p)
		if item == "" {
			return nil, fmt.Errorf("invalid empty entry in --scales %q", raw)
		}
		n, err := strconv.Atoi(item)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid scale %q: must be a positive integer", item)
		}
		scales = append(scales, n)
	}
	return scales, nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	for {
		goMod := filepath.Join(dir, "go.mod")
		cmdHolt := filepath.Join(dir, "cmd", "holt")
		if _, err := os.Stat(goMod); err == nil {
			if _, err := os.Stat(cmdHolt); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not locate repository root containing go.mod and cmd/holt")
		}
		dir = parent
	}
}

func runOrchestrator(ctx context.Context, repoRoot string, opts cliOptions, logOut io.Writer) (BenchmarkReport, error) {
	tmpDir, err := os.MkdirTemp("", "holt-bench-*")
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	holtBin := filepath.Join(tmpDir, "holt")
	if runtime.GOOS == "windows" {
		holtBin += ".exe"
	}
	if err := buildStaticBinary(ctx, repoRoot, "./cmd/holt", holtBin, true); err != nil {
		return BenchmarkReport{}, fmt.Errorf("build static holt binary: %w", err)
	}

	holtStat, err := os.Stat(holtBin)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("stat holt binary: %w", err)
	}

	holtVersion, err := readHoltVersion(ctx, holtBin)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("read holt version: %w", err)
	}

	cliStats, err := measureCLIColdStart(ctx, holtBin, opts.coldStartRuns)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("measure cli cold start: %w", err)
	}

	serverStats, err := measureServerColdStart(ctx, holtBin, tmpDir, opts.coldStartRuns)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("measure server cold start: %w", err)
	}

	workerBin := filepath.Join(tmpDir, "holt-bench-worker")
	if runtime.GOOS == "windows" {
		workerBin += ".exe"
	}
	if err := buildStaticBinary(ctx, repoRoot, "./bench", workerBin, false); err != nil {
		return BenchmarkReport{}, fmt.Errorf("build benchmark worker binary: %w", err)
	}

	scaleResults := make([]ScaleResult, 0, len(opts.scales))
	for _, scale := range opts.scales {
		if !opts.quiet && logOut != nil {
			fmt.Fprintf(logOut, "Running isolated scale worker for %s records...\n", formatIntCommas(int64(scale)))
		}
		res, err := invokeScaleWorker(ctx, workerBin, scale, opts)
		if err != nil {
			return BenchmarkReport{}, err
		}
		scaleResults = append(scaleResults, res)
	}

	report := BenchmarkReport{
		SchemaVersion: reportSchemaVersion,
		Hardware:      collectHardwareInfo(repoRoot, holtVersion),
		Config: BenchConfig{
			Scales:        append([]int(nil), opts.scales...),
			Queries:       opts.queries,
			Warmup:        opts.warmup,
			WriteOps:      opts.writeOps,
			ColdStartRuns: opts.coldStartRuns,
			EmbeddingDim:  opts.dim,
			Seed:          opts.seed,
		},
		Binary: BinaryMetrics{
			SizeBytes:    holtStat.Size(),
			SizeMiB:      bytesToMiB(holtStat.Size()),
			BuildCommand: holtBuildCommandDesc,
		},
		ColdStart: ColdStartMetrics{
			WarmupRuns: coldStartWarmupRuns,
			CLI:        cliStats,
			Server:     serverStats,
		},
		Scales: scaleResults,
	}
	return report, nil
}

func buildStaticBinary(ctx context.Context, repoRoot, pkg, outPath string, strip bool) error {
	args := []string{"build", "-trimpath"}
	if strip {
		args = append(args, "-ldflags=-s -w")
	}
	args = append(args, "-o", outPath, pkg)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func readHoltVersion(ctx context.Context, holtBin string) (string, error) {
	cmd := exec.CommandContext(ctx, holtBin, "version")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "unknown", nil
	}
	return version, nil
}

func measureCLIColdStart(ctx context.Context, holtBin string, runs int) (LatencyStats, error) {
	totalRuns := coldStartWarmupRuns + runs
	samples := make([]time.Duration, 0, runs)

	for i := 0; i < totalRuns; i++ {
		start := time.Now()
		cmd := exec.CommandContext(ctx, holtBin, "version")
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil {
			return LatencyStats{}, fmt.Errorf("cli cold-start run %d failed: %w", i, err)
		}
		elapsed := time.Since(start)
		if i >= coldStartWarmupRuns {
			samples = append(samples, elapsed)
		}
	}

	return computeLatencyStats(samples), nil
}

func measureServerColdStart(ctx context.Context, holtBin, tmpDir string, runs int) (LatencyStats, error) {
	totalRuns := coldStartWarmupRuns + runs
	samples := make([]time.Duration, 0, runs)

	client := &http.Client{
		Timeout: 500 * time.Millisecond,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
		},
	}

	usedPorts := make(map[int]bool, totalRuns)
	for i := 0; i < totalRuns; i++ {
		const maxPortAttempts = 5
		var (
			elapsed time.Duration
			lastErr error
		)
		for attempt := 0; attempt < maxPortAttempts; attempt++ {
			port, err := reserveFreeLoopbackPort(usedPorts)
			if err != nil {
				return LatencyStats{}, fmt.Errorf("allocate free port: %w", err)
			}
			usedPorts[port] = true
			dbPath := filepath.Join(tmpDir, fmt.Sprintf("coldstart-%d-%d.db", i, attempt))
			elapsed, lastErr = runSingleServerColdStart(ctx, client, holtBin, port, dbPath)
			cleanupSQLiteFiles(dbPath)
			if lastErr == nil {
				break
			}
			if !strings.Contains(lastErr.Error(), "address already in use") {
				break
			}
		}
		if lastErr != nil {
			return LatencyStats{}, fmt.Errorf("server cold-start run %d failed: %w", i, lastErr)
		}
		if i >= coldStartWarmupRuns {
			samples = append(samples, elapsed)
		}
	}

	return computeLatencyStats(samples), nil
}

func reserveFreeLoopbackPort(used map[int]bool) (int, error) {
	for attempt := 0; attempt < 16; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if err := ln.Close(); err != nil {
			return 0, err
		}
		if !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("failed to reserve unused loopback port")
}

func runSingleServerColdStart(ctx context.Context, client *http.Client, holtBin string, port int, dbPath string) (time.Duration, error) {
	cmd := exec.CommandContext(
		ctx,
		holtBin,
		"serve",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--db", dbPath,
		"--ollama-url", "",
		"--token", "bench-token",
	)
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start holt serve: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	defer func() {
		stopProcess(cmd, waitCh)
	}()

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	deadline := time.Now().Add(15 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case err := <-waitCh:
			return 0, fmt.Errorf("holt serve exited before /healthz became ready: %v (%s)", err, strings.TrimSpace(stderr.String()))
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}

		resp, err := client.Get(healthURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return time.Since(start), nil
			}
		}
		time.Sleep(1 * time.Millisecond)
	}

	return 0, fmt.Errorf("timed out waiting for %s (%s)", healthURL, strings.TrimSpace(stderr.String()))
}

func stopProcess(cmd *exec.Cmd, waitCh <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-waitCh:
		return
	case <-time.After(2 * time.Second):
	}
	_ = cmd.Process.Kill()
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
	}
}

func cleanupSQLiteFiles(dbPath string) {
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
}

func invokeScaleWorker(ctx context.Context, workerBin string, scale int, opts cliOptions) (ScaleResult, error) {
	args := []string{
		"--worker",
		"--scale", strconv.Itoa(scale),
		"--write-ops", strconv.Itoa(opts.writeOps),
		"--queries", strconv.Itoa(opts.queries),
		"--warmup", strconv.Itoa(opts.warmup),
		"--dim", strconv.Itoa(opts.dim),
		"--seed", strconv.FormatInt(opts.seed, 10),
	}
	cmd := exec.CommandContext(ctx, workerBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return ScaleResult{}, fmt.Errorf("scale %d worker failed: %w: %s", scale, err, strings.TrimSpace(stderr.String()))
	}

	var res ScaleResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return ScaleResult{}, fmt.Errorf("decode scale %d worker output: %w", scale, err)
	}
	return res, nil
}

func runScaleWorker(ctx context.Context, scale, writeOps, queries, warmup, dim int, seed int64) (ScaleResult, error) {
	tmpDir, err := os.MkdirTemp("", "holt-bench-scale-*")
	if err != nil {
		return ScaleResult{}, fmt.Errorf("create worker temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	retrievalDB := filepath.Join(tmpDir, "retrieval.db")
	seedDur, err := seedDatabase(ctx, retrievalDB, scale, dim, seed)
	if err != nil {
		return ScaleResult{}, fmt.Errorf("seed database: %w", err)
	}

	dbSizeBytes, err := sqliteTotalSizeBytes(retrievalDB)
	if err != nil {
		return ScaleResult{}, fmt.Errorf("measure db size: %w", err)
	}

	// Copy the checkpointed DB so zero-LLM write throughput runs against a
	// store already populated to scale records without mutating retrieval.db.
	writeDB := filepath.Join(tmpDir, "write.db")
	if err := copyFile(retrievalDB, writeDB); err != nil {
		return ScaleResult{}, fmt.Errorf("clone db for write benchmark: %w", err)
	}

	writeMetrics, err := measureZeroLLMWrites(ctx, writeDB, writeOps, warmup, seed)
	cleanupSQLiteFiles(writeDB)
	if err != nil {
		return ScaleResult{}, fmt.Errorf("measure zero-llm writes: %w", err)
	}

	queryList := buildBenchmarkQueries(warmup+queries, scale, seed)

	ftsStats, err := measureSearchMode(ctx, retrievalDB, nil, "fts5_only", queryList, warmup, queries)
	if err != nil {
		return ScaleResult{}, fmt.Errorf("measure fts5 search: %w", err)
	}

	embedder := NewDeterministicEmbedder(dim, seed)
	hybridStats, peakRSSBytes, err := measureHybridWithRSS(ctx, retrievalDB, embedder, queryList, warmup, queries)
	if err != nil {
		return ScaleResult{}, fmt.Errorf("measure hybrid search: %w", err)
	}

	return ScaleResult{
		Scale:          scale,
		DBSizeBytes:    dbSizeBytes,
		DBSizeMiB:      bytesToMiB(dbSizeBytes),
		PeakRSSBytes:   peakRSSBytes,
		PeakRSSMiB:     bytesToMiB(peakRSSBytes),
		SeedDurationMS: round3(float64(seedDur) / float64(time.Millisecond)),
		ZeroLLMWrite:   writeMetrics,
		FTS5Search:     ftsStats,
		HybridSearch:   hybridStats,
	}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func measureZeroLLMWrites(ctx context.Context, dbPath string, writeOps, warmup int, seed int64) (WriteMetrics, error) {
	st, err := store.Open(dbPath, nil)
	if err != nil {
		return WriteMetrics{}, fmt.Errorf("open write store: %w", err)
	}
	defer func() { _ = st.Close() }()

	st.SetDedupThreshold(0)

	writeWarmup := warmup
	if writeWarmup > 10 {
		writeWarmup = 10
	}
	inputs := buildWriteInputs(writeWarmup+writeOps, seed)

	for i := 0; i < writeWarmup; i++ {
		res, created, err := st.UpsertMemory(ctx, inputs[i])
		if err != nil {
			return WriteMetrics{}, fmt.Errorf("warmup write %d failed: %w", i, err)
		}
		if !created || res.ID == "" {
			return WriteMetrics{}, fmt.Errorf("warmup write %d did not create a memory", i)
		}
	}

	runtime.GC()

	latencies := make([]time.Duration, writeOps)
	totalStart := time.Now()
	for i := 0; i < writeOps; i++ {
		opStart := time.Now()
		res, created, err := st.UpsertMemory(ctx, inputs[writeWarmup+i])
		latencies[i] = time.Since(opStart)
		if err != nil {
			return WriteMetrics{}, fmt.Errorf("measured write %d failed: %w", i, err)
		}
		if !created || res.ID == "" {
			return WriteMetrics{}, fmt.Errorf("measured write %d did not create a memory", i)
		}
	}
	totalDur := time.Since(totalStart)

	writesPerSec := 0.0
	if secs := totalDur.Seconds(); secs > 0 {
		writesPerSec = round2(float64(writeOps) / secs)
	}

	return WriteMetrics{
		Ops:          writeOps,
		TotalMS:      round3(float64(totalDur) / float64(time.Millisecond)),
		WritesPerSec: writesPerSec,
		Latency:      computeLatencyStats(latencies),
	}, nil
}

func measureSearchMode(
	ctx context.Context,
	dbPath string,
	emb *DeterministicEmbedder,
	expectedMode string,
	queryList []string,
	warmup, queries int,
) (LatencyStats, error) {
	var st *store.Store
	var err error
	if emb != nil {
		st, err = store.Open(dbPath, emb)
	} else {
		st, err = store.Open(dbPath, nil)
	}
	if err != nil {
		return LatencyStats{}, fmt.Errorf("open store for %s: %w", expectedMode, err)
	}
	defer func() { _ = st.Close() }()

	return executeTimedSearch(ctx, st, expectedMode, queryList, warmup, queries)
}

func measureHybridWithRSS(
	ctx context.Context,
	dbPath string,
	emb *DeterministicEmbedder,
	queryList []string,
	warmup, queries int,
) (LatencyStats, int64, error) {
	st, err := store.Open(dbPath, emb)
	if err != nil {
		return LatencyStats{}, 0, fmt.Errorf("open store for hybrid: %w", err)
	}
	defer func() { _ = st.Close() }()

	stats, err := executeTimedSearch(ctx, st, "hybrid", queryList, warmup, queries)
	if err != nil {
		return LatencyStats{}, 0, err
	}
	peakRSS := readPeakRSSBytes()
	return stats, peakRSS, nil
}

func executeTimedSearch(
	ctx context.Context,
	st *store.Store,
	expectedMode string,
	queryList []string,
	warmup, queries int,
) (LatencyStats, error) {
	for i := 0; i < warmup; i++ {
		res, err := st.Search(ctx, store.SearchParams{
			Query:   queryList[i],
			Bucket:  benchBucket,
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			return LatencyStats{}, fmt.Errorf("warmup query %d failed: %w", i, err)
		}
		if res.Mode != expectedMode {
			return LatencyStats{}, fmt.Errorf("warmup query %d returned mode %q, expected %q", i, res.Mode, expectedMode)
		}
		if res.Count <= 0 {
			return LatencyStats{}, fmt.Errorf("warmup query %d (%q) returned 0 results", i, queryList[i])
		}
	}

	runtime.GC()

	latencies := make([]time.Duration, queries)
	for i := 0; i < queries; i++ {
		q := queryList[warmup+i]
		start := time.Now()
		res, err := st.Search(ctx, store.SearchParams{
			Query:   q,
			Bucket:  benchBucket,
			Limit:   10,
			NoTrack: true,
		})
		latencies[i] = time.Since(start)
		if err != nil {
			return LatencyStats{}, fmt.Errorf("measured query %d failed: %w", i, err)
		}
		if res.Mode != expectedMode {
			return LatencyStats{}, fmt.Errorf("measured query %d returned mode %q, expected %q", i, res.Mode, expectedMode)
		}
		if res.Count <= 0 {
			return LatencyStats{}, fmt.Errorf("measured query %d (%q) returned 0 results", i, q)
		}
	}

	return computeLatencyStats(latencies), nil
}

func emitOutputs(report BenchmarkReport, opts cliOptions, stdout io.Writer) error {
	var jsonBuf bytes.Buffer
	enc := json.NewEncoder(&jsonBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return fmt.Errorf("marshal report json: %w", err)
	}
	jsonBytes := jsonBuf.Bytes()

	mdText := renderMarkdown(report)

	if opts.jsonOut != "" {
		if opts.jsonOut == "-" {
			if _, err := stdout.Write(jsonBytes); err != nil {
				return fmt.Errorf("write json stdout: %w", err)
			}
		} else {
			if err := writeFileWithDirs(opts.jsonOut, jsonBytes); err != nil {
				return fmt.Errorf("write json file: %w", err)
			}
		}
	}

	if opts.mdOut != "" {
		if opts.mdOut == "-" {
			if _, err := io.WriteString(stdout, mdText); err != nil {
				return fmt.Errorf("write markdown stdout: %w", err)
			}
		} else {
			if err := writeFileWithDirs(opts.mdOut, []byte(mdText)); err != nil {
				return fmt.Errorf("write markdown file: %w", err)
			}
		}
	}

	if !opts.quiet && opts.jsonOut != "-" && opts.mdOut != "-" {
		if _, err := io.WriteString(stdout, mdText); err != nil {
			return fmt.Errorf("write markdown stdout: %w", err)
		}
	}

	return nil
}

func writeFileWithDirs(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}
