package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
	_ "modernc.org/sqlite"
)

const (
	benchBucket        = "team"
	benchSourceHarness = "bench"
	seedBatchSize      = 5000
)

var (
	corpusTopics = []string{
		"sqlite", "postgres", "redis", "kubernetes",
		"grpc", "oauth", "terraform", "prometheus",
		"kafka", "docker", "tls", "graphql",
		"nginx", "memcached", "migrations", "webhooks",
		"envoy", "clickhouse", "elasticsearch", "vault",
		"nats", "consul", "nomad", "temporal",
		"duckdb", "airflow", "flink", "parquet",
		"protobuf", "otel", "wireguard", "ebpf",
	}

	corpusSubtopics = []string{
		"latency", "failover", "checkpoint", "indexing",
		"pooling", "backoff", "compaction", "sharding",
		"rotation", "rollback", "throttling", "alerting",
		"snapshot", "replication", "timeout", "partitioning",
		"vacuum", "schema", "audit", "quota",
		"drain", "canary", "batching", "retry",
		"isolation", "telemetry", "compression", "encryption",
		"routing", "recovery", "pruning", "eviction",
	}

	corpusScopes = []string{
		"project:core",
		"project:api",
		"project:storage",
		"project:infra",
		"global",
	}

	corpusComponents = []string{
		"ingestor", "scheduler", "compactor", "dispatcher",
		"validator", "indexer", "coordinator", "planner",
		"replicator", "collector", "forwarder", "archiver",
		"aggregator", "evaluator", "resolver", "monitor",
		"streamer", "serializer", "balancer", "exporter",
		"verifier", "allocator", "cleaner", "migrator",
		"watcher", "broker", "gateway", "proxier",
		"scanner", "loader", "writer", "reader",
	}

	corpusEnvironments = []string{
		"staging",
		"production",
		"ci",
		"local",
	}
)

// Compile-time check that DeterministicEmbedder implements embed.Embedder.
var _ embed.Embedder = (*DeterministicEmbedder)(nil)

// DeterministicEmbedder computes fast, deterministic, unit-normalized vectors
// offline without external services or network access.
type DeterministicEmbedder struct {
	dim  int
	seed uint64
}

// NewDeterministicEmbedder creates a deterministic offline embedder with the
// requested vector dimensionality and PRNG seed.
func NewDeterministicEmbedder(dim int, seed int64) *DeterministicEmbedder {
	if dim <= 0 {
		dim = 768
	}
	return &DeterministicEmbedder{
		dim:  dim,
		seed: uint64(seed) ^ 0x9e3779b97f4a7c15,
	}
}

// Embed returns a deterministic unit-normalized vector for text.
// Blank input returns nil, nil to match Holt's Embedder contract.
func (e *DeterministicEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}

	vec := make([]float64, e.dim)
	tokens := 0

	// Inline ASCII-lowercased alphanumeric tokenizer to avoid regex/map overhead.
	n := len(text)
	i := 0
	for i < n {
		for i < n && !isTokenByte(text[i]) {
			i++
		}
		start := i
		for i < n && isTokenByte(text[i]) {
			i++
		}
		if i > start {
			h := hashTokenFNV1a(text[start:i], e.seed)
			accumulateProjection(vec, h)
			tokens++
		}
	}

	if tokens == 0 {
		h := hashTokenFNV1a(text, e.seed)
		accumulateProjection(vec, h)
	}

	normalizeInPlace(vec, e.seed)
	return vec, nil
}

func isTokenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-'
}

func hashTokenFNV1a(tok string, seed uint64) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64) ^ seed
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

func splitMix64(state *uint64) uint64 {
	*state += 0x9e3779b97f4a7c15
	z := *state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func accumulateProjection(vec []float64, tokenHash uint64) {
	state := tokenHash
	const inv = 1.0 / float64(uint64(1)<<53)
	for i := range vec {
		r := splitMix64(&state)
		// Uniform value in [-1.0, 1.0).
		v := (float64(r>>11)*inv)*2.0 - 1.0
		vec[i] += v
	}
}

func normalizeInPlace(vec []float64, fallbackSeed uint64) {
	var sumSq float64
	for _, v := range vec {
		sumSq += v * v
	}
	if sumSq <= 0 || math.IsNaN(sumSq) || math.IsInf(sumSq, 0) {
		accumulateProjection(vec, fallbackSeed^0x517cc1b727220a95)
		sumSq = 0
		for _, v := range vec {
			sumSq += v * v
		}
	}
	invNorm := 1.0 / math.Sqrt(sumSq)
	for i := range vec {
		vec[i] *= invNorm
	}
}

// formatVectorJSON encodes a float slice as a compact JSON array with 4 decimal places.
func formatVectorJSON(vec []float64) string {
	buf := make([]byte, 0, len(vec)*8+2)
	buf = append(buf, '[')
	for i, v := range vec {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendFloat(buf, v, 'f', 4, 64)
	}
	buf = append(buf, ']')
	return string(buf)
}

// buildEmbeddingPool pre-computes topic/subtopic-aligned normalized vectors
// formatted as compact JSON strings so 100k-row seeding completes in seconds.
func buildEmbeddingPool(ctx context.Context, emb *DeterministicEmbedder) ([]string, error) {
	pool := make([]string, len(corpusTopics)*len(corpusSubtopics))
	idx := 0
	for _, topic := range corpusTopics {
		for _, sub := range corpusSubtopics {
			text := topic + " " + sub + " domain:" + topic
			vec, err := emb.Embed(ctx, text)
			if err != nil {
				return nil, fmt.Errorf("build embedding pool (%s/%s): %w", topic, sub, err)
			}
			pool[idx] = formatVectorJSON(vec)
			idx++
		}
	}
	return pool, nil
}

// seedDatabase initializes a Holt SQLite database using store.Open (ensuring
// full schema, pragmas, indexes, and FTS5 table creation) and bulk-populates
// exact scale records into memories and memories_fts.
func seedDatabase(ctx context.Context, dbPath string, scale, dim int, seed int64) (time.Duration, error) {
	start := time.Now()

	st, err := store.Open(dbPath, nil)
	if err != nil {
		return 0, fmt.Errorf("initialize holt schema: %w", err)
	}
	if err := st.Close(); err != nil {
		return 0, fmt.Errorf("close initialized store: %w", err)
	}

	emb := NewDeterministicEmbedder(dim, seed)
	pool, err := buildEmbeddingPool(ctx, emb)
	if err != nil {
		return 0, err
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return 0, fmt.Errorf("open raw sqlite for seeding: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer func() { _ = db.Close() }()

	seedPragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=OFF;",
		"PRAGMA temp_store=MEMORY;",
		"PRAGMA cache_size=-65536;",
	}
	for _, p := range seedPragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			return 0, fmt.Errorf("apply seed pragma %q: %w", p, err)
		}
	}

	rng := rand.New(rand.NewPCG(uint64(seed)^0x123456789abcdef0, uint64(scale)+0x0fedcba987654321))
	baseTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	const insertMemSQL = `INSERT INTO memories (
		id, bucket, scope, title, content, tags_json,
		source_harness, embedding_json, occurrence_count,
		access_count, last_accessed_at, created_at, updated_at, expires_at, mentions,
		source_ref, author_profile, verified_at, related_id,
		tier, valid_at, invalid_at, archived_at,
		pinned, locked_until
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?, NULL, '[]', '', '', ?, NULL, ?, ?, NULL, NULL, 0, NULL)`

	const insertFTSSQL = `INSERT INTO memories_fts (
		memory_id, title, content, tags, scope, mentions
	) VALUES (?, ?, ?, ?, ?, '')`

	// Pre-encode per-topic/subtopic tag JSON and space-joined tag strings.
	numTopics := len(corpusTopics)
	numSubtopics := len(corpusSubtopics)
	tagsJSONCache := make([]string, numTopics*numSubtopics)
	tagsTextCache := make([]string, numTopics*numSubtopics)
	for ti, topic := range corpusTopics {
		for si, sub := range corpusSubtopics {
			tags := []string{"domain:" + topic, topic, sub}
			raw, _ := json.Marshal(tags)
			idx := ti*numSubtopics + si
			tagsJSONCache[idx] = string(raw)
			tagsTextCache[idx] = strings.Join(tags, " ")
		}
	}

	for offset := 0; offset < scale; offset += seedBatchSize {
		end := offset + seedBatchSize
		if end > scale {
			end = scale
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("begin seed tx at %d: %w", offset, err)
		}

		memStmt, err := tx.PrepareContext(ctx, insertMemSQL)
		if err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("prepare memory insert: %w", err)
		}
		ftsStmt, err := tx.PrepareContext(ctx, insertFTSSQL)
		if err != nil {
			_ = memStmt.Close()
			_ = tx.Rollback()
			return 0, fmt.Errorf("prepare fts insert: %w", err)
		}

		for i := offset; i < end; i++ {
			ti := i % numTopics
			si := (i/numTopics + rng.IntN(numSubtopics)) % numSubtopics
			topic := corpusTopics[ti]
			sub := corpusSubtopics[si]
			scope := corpusScopes[i%len(corpusScopes)]
			component := corpusComponents[rng.IntN(len(corpusComponents))]
			envName := corpusEnvironments[rng.IntN(len(corpusEnvironments))]
			tier := store.TierWorldFact
			if i%5 == 0 {
				tier = store.TierOperational
			}

			id := fmt.Sprintf("bench-%08d", i)
			title := fmt.Sprintf("%s %s %s (%s #%d)", topic, sub, component, envName, i)
			content := fmt.Sprintf(
				"Record %d for %s %s %s in %s: verify settings before rollout and track steady-state thresholds.",
				i, topic, sub, component, envName,
			)
			ts := baseTime.Add(time.Duration(i*37) * time.Second).Format(time.RFC3339)

			poolIdx := ti*numSubtopics + si
			embJSON := pool[poolIdx]
			tagsJSON := tagsJSONCache[poolIdx]
			tagsText := tagsTextCache[poolIdx]

			if _, err := memStmt.ExecContext(
				ctx,
				id, benchBucket, scope, title, content, tagsJSON,
				benchSourceHarness, embJSON, ts, ts, ts, tier, ts,
			); err != nil {
				_ = ftsStmt.Close()
				_ = memStmt.Close()
				_ = tx.Rollback()
				return 0, fmt.Errorf("insert memory row %d: %w", i, err)
			}

			if _, err := ftsStmt.ExecContext(
				ctx,
				id, title, content, tagsText, scope,
			); err != nil {
				_ = ftsStmt.Close()
				_ = memStmt.Close()
				_ = tx.Rollback()
				return 0, fmt.Errorf("insert fts row %d: %w", i, err)
			}
		}

		if err := ftsStmt.Close(); err != nil {
			_ = memStmt.Close()
			_ = tx.Rollback()
			return 0, fmt.Errorf("close fts stmt: %w", err)
		}
		if err := memStmt.Close(); err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("close memory stmt: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("commit seed tx at %d: %w", offset, err)
		}
	}

	var memCount, ftsCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&memCount); err != nil {
		return 0, fmt.Errorf("verify memories count: %w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories_fts").Scan(&ftsCount); err != nil {
		return 0, fmt.Errorf("verify memories_fts count: %w", err)
	}
	if memCount != scale {
		return 0, fmt.Errorf("expected %d rows in memories, got %d", scale, memCount)
	}
	if ftsCount != scale {
		return 0, fmt.Errorf("expected %d rows in memories_fts, got %d", scale, ftsCount)
	}

	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return 0, fmt.Errorf("checkpoint seeded db: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA synchronous=NORMAL;"); err != nil {
		return 0, fmt.Errorf("restore synchronous pragma: %w", err)
	}

	if err := db.Close(); err != nil {
		return 0, fmt.Errorf("close seeded db: %w", err)
	}

	return time.Since(start), nil
}

// buildBenchmarkQueries generates deterministic realistic queries guaranteed to
// match records in both FTS5 and vector search across the seeded corpus.
func buildBenchmarkQueries(count int, scale int, seed int64) []string {
	if count <= 0 {
		return nil
	}
	rng := rand.New(rand.NewPCG(uint64(seed)^0xa5a5a5a5a5a5a5a5, 0x5a5a5a5a5a5a5a5a))
	topicCap := len(corpusTopics)
	if scale > 0 && scale < topicCap {
		topicCap = scale
	}

	queries := make([]string, count)
	for i := 0; i < count; i++ {
		topic := corpusTopics[(i+rng.IntN(topicCap))%topicCap]
		sub := corpusSubtopics[rng.IntN(len(corpusSubtopics))]
		component := corpusComponents[rng.IntN(len(corpusComponents))]
		queries[i] = topic + " " + sub + " " + component
	}
	return queries
}

// buildWriteInputs generates deterministic UpsertInput payloads for zero-LLM
// write throughput benchmarking.
func buildWriteInputs(count int, seed int64) []store.UpsertInput {
	if count <= 0 {
		return nil
	}
	rng := rand.New(rand.NewPCG(uint64(seed)^0x243f6a8885a308d3, 0x13198a2e03707344))
	inputs := make([]store.UpsertInput, count)
	for i := 0; i < count; i++ {
		topic := corpusTopics[i%len(corpusTopics)]
		sub := corpusSubtopics[rng.IntN(len(corpusSubtopics))]
		scope := corpusScopes[i%len(corpusScopes)]
		component := corpusComponents[rng.IntN(len(corpusComponents))]
		envName := corpusEnvironments[rng.IntN(len(corpusEnvironments))]
		inputs[i] = store.UpsertInput{
			Bucket:        benchBucket,
			Scope:         scope,
			Tier:          store.TierWorldFact,
			Title:         fmt.Sprintf("write %s %s %s #%d", topic, sub, component, i),
			Content:       fmt.Sprintf("Benchmark write record %d documenting %s %s %s behavior in %s environment.", i, topic, sub, component, envName),
			Tags:          []string{"domain:" + topic, topic, sub},
			SourceHarness: benchSourceHarness,
		}
	}
	return inputs
}

// sqliteTotalSizeBytes returns the combined on-disk size of a SQLite database
// and its optional WAL/SHM sidecar files.
func sqliteTotalSizeBytes(dbPath string) (int64, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return 0, fmt.Errorf("stat db file: %w", err)
	}
	total := info.Size()
	for _, suffix := range []string{"-wal", "-shm"} {
		if sidecar, err := os.Stat(dbPath + suffix); err == nil {
			total += sidecar.Size()
		}
	}
	return total, nil
}
