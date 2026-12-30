package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
	"github.com/0ttr-hq/holt/internal/vector"
)

const (
	// DefaultBatchSize is the default number of memories per NDJSON upload batch.
	DefaultBatchSize = 100

	// DefaultSyncTimeout is the default overall timeout for holt sync.
	DefaultSyncTimeout = 2 * time.Minute

	maxSampleQueries = 5
)

// SyncOptions configures holt sync execution.
type SyncOptions struct {
	DBPath          string
	CloudURL        string
	Token           string
	CredentialsFile string
	BatchSize       int
	DryRun          bool
	SkipVerify      bool
	Timeout         time.Duration
	HTTPClient      *http.Client
}

// ExportRecord is the deterministic JSON payload uploaded for each local memory.
type ExportRecord struct {
	ID            string    `json:"id"`
	Bucket        string    `json:"bucket"`
	Scope         string    `json:"scope"`
	Title         string    `json:"title"`
	Content       string    `json:"content"`
	Tags          []string  `json:"tags"`
	SourceHarness string    `json:"source_harness"`
	ExpiresAt     *string   `json:"expires_at,omitempty"`
	Mentions      []string  `json:"mentions,omitempty"`
	SourceRef     string    `json:"source_ref,omitempty"`
	AuthorProfile string    `json:"author_profile,omitempty"`
	VerifiedAt    *string   `json:"verified_at,omitempty"`
	Tier          string    `json:"tier,omitempty"`
	ValidAt       *string   `json:"valid_at,omitempty"`
	InvalidAt     *string   `json:"invalid_at,omitempty"`
	Pinned        bool      `json:"pinned,omitempty"`
	Force         bool      `json:"force,omitempty"`
	Embedding     []float64 `json:"embedding,omitempty"`
	CreatedAt     string    `json:"created_at,omitempty"`
	UpdatedAt     string    `json:"updated_at,omitempty"`
}

// ParityCheck summarizes post-transfer remote index, FTS5, and vector parity checks.
type ParityCheck struct {
	Status       string   `json:"status"`
	IndexChecked bool     `json:"index_checked"`
	RemoteCount  int      `json:"remote_count"`
	MissingIDs   []string `json:"missing_ids,omitempty"`
	SampleCount  int      `json:"sample_count"`
	FTSStatus    string   `json:"fts_status"`
	FTSChecked   int      `json:"fts_checked"`
	VectorStatus string   `json:"vector_status"`
	VectorReason string   `json:"vector_reason,omitempty"`
	VectorCheck  int      `json:"vector_checked"`
	Failures     []string `json:"failures,omitempty"`
}

// SyncResult is the structured summary returned by holt sync.
type SyncResult struct {
	DryRun          bool        `json:"dry_run"`
	DBPath          string      `json:"db_path"`
	CloudURL        string      `json:"cloud_url"`
	TotalLocal      int         `json:"total_local"`
	WithEmbeddings  int         `json:"with_embeddings"`
	BatchSize       int         `json:"batch_size"`
	BatchesPlanned  int         `json:"batches_planned"`
	Uploaded        int         `json:"uploaded"`
	BatchesUploaded int         `json:"batches_uploaded"`
	UploadMode      string      `json:"upload_mode,omitempty"`
	Parity          ParityCheck `json:"parity"`
	DurationMS      int64       `json:"duration_ms"`
}

// ParityError indicates post-transfer parity verification detected missing IDs
// or mismatched search results.
type ParityError struct {
	Parity ParityCheck
}

func (e *ParityError) Error() string {
	if e == nil || len(e.Parity.Failures) == 0 {
		return "post-transfer parity verification failed"
	}
	return "post-transfer parity verification failed: " + strings.Join(e.Parity.Failures, "; ")
}

// FormatText writes a concise human-readable sync summary to w.
func (r SyncResult) FormatText(w io.Writer) {
	if r.DryRun {
		fmt.Fprintf(w, "Holt Sync Plan (dry-run)\n")
		fmt.Fprintf(w, "Local DB: %s\n", r.DBPath)
		fmt.Fprintf(w, "Cloud URL: %s\n", r.CloudURL)
		fmt.Fprintf(w, "Memories to sync: %d (%d with embeddings)\n", r.TotalLocal, r.WithEmbeddings)
		fmt.Fprintf(w, "Batches: %d (batch size %d)\n", r.BatchesPlanned, r.BatchSize)
		return
	}

	fmt.Fprintf(w, "Holt Sync Complete\n")
	fmt.Fprintf(w, "Cloud URL: %s\n", r.CloudURL)
	fmt.Fprintf(w, "Uploaded: %d memories in %d batches (%s)\n", r.Uploaded, r.BatchesUploaded, r.UploadMode)
	fmt.Fprintf(w, "Parity verification: %s\n", r.Parity.Status)
	if r.Parity.Status != "skipped" {
		fmt.Fprintf(w, "  Index: %d remote records, %d missing\n", r.Parity.RemoteCount, len(r.Parity.MissingIDs))
		fmt.Fprintf(w, "  FTS5: %s (%d queries)\n", r.Parity.FTSStatus, r.Parity.FTSChecked)
		if r.Parity.VectorReason != "" {
			fmt.Fprintf(w, "  Vector: %s (%s)\n", r.Parity.VectorStatus, r.Parity.VectorReason)
		} else {
			fmt.Fprintf(w, "  Vector: %s (%d queries)\n", r.Parity.VectorStatus, r.Parity.VectorCheck)
		}
	}
}

// FormatJSON writes the sync summary as indented JSON to w.
func (r SyncResult) FormatJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

// ResolveSyncConfig resolves the target cloud URL and bearer token for holt sync.
// Cloud URL precedence: --cloud-url > credentials file > HOLT_CLOUD_URL > DefaultCloudURL.
// Token precedence: --token > HOLT_CLOUD_TOKEN > credentials file > HOLT_TOKEN.
func ResolveSyncConfig(flagCloudURL, flagToken, credsFile string) (string, string, error) {
	creds, err := LoadCredentials(credsFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("load credentials file: %w", err)
	}

	rawURL := strings.TrimSpace(flagCloudURL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(creds.CloudURL)
	}
	if rawURL == "" {
		rawURL = strings.TrimSpace(os.Getenv(EnvCloudURL))
	}
	if rawURL == "" {
		rawURL = DefaultCloudURL
	}
	cloudURL, err := NormalizeCloudURL(rawURL)
	if err != nil {
		return "", "", err
	}

	token := strings.TrimSpace(flagToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv(EnvCloudToken))
	}
	if token == "" {
		token = strings.TrimSpace(creds.Token)
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("HOLT_TOKEN"))
	}

	return cloudURL, token, nil
}

func toExportRecord(m store.MemoryWithEmbedding) ExportRecord {
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	rec := ExportRecord{
		ID:            m.ID,
		Bucket:        m.Bucket,
		Scope:         m.Scope,
		Title:         m.Title,
		Content:       m.Content,
		Tags:          tags,
		SourceHarness: m.SourceHarness,
		ExpiresAt:     m.ExpiresAt,
		Mentions:      m.Mentions,
		SourceRef:     m.SourceRef,
		AuthorProfile: m.AuthorProfile,
		VerifiedAt:    m.VerifiedAt,
		Tier:          m.Tier,
		ValidAt:       m.ValidAt,
		InvalidAt:     m.InvalidAt,
		Pinned:        m.Pinned,
		Force:         m.Pinned,
		CreatedAt:     m.CreatedAt,
		UpdatedAt:     m.UpdatedAt,
	}
	if len(m.Embedding) > 0 {
		rec.Embedding = m.Embedding
	}
	return rec
}

func hasValidEmbedding(vec []float64) bool {
	if len(vec) == 0 {
		return false
	}
	vec32 := vector.ToFloat32(vec)
	return vector.Norm32(vec32) > 0
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func buildNDJSONBatch(batch []ExportRecord) ([]byte, error) {
	var buf bytes.Buffer
	for _, rec := range batch {
		line, err := json.Marshal(rec)
		if err != nil {
			return nil, fmt.Errorf("marshal export record %s: %w", rec.ID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// Sync reads all non-expired memories from the local SQLite database, uploads
// them idempotently to Holt Cloud, and verifies remote index, FTS5, and vector
// search parity.
func Sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	start := time.Now()

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultSyncTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cloudURL, token, err := ResolveSyncConfig(opts.CloudURL, opts.Token, opts.CredentialsFile)
	if err != nil {
		return SyncResult{}, err
	}

	if !opts.DryRun && token == "" {
		return SyncResult{}, errors.New("no authentication token found; run 'holt login' first or pass --token")
	}

	resolvedDB := telemetry.ExpandHome(strings.TrimSpace(opts.DBPath))
	if resolvedDB == "" {
		return SyncResult{}, errors.New("database path must not be empty")
	}
	if resolvedDB != ":memory:" {
		if _, statErr := os.Stat(resolvedDB); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return SyncResult{}, fmt.Errorf("local database not found: %s", resolvedDB)
			}
			return SyncResult{}, fmt.Errorf("stat local database: %w", statErr)
		}
	}

	st, err := store.Open(resolvedDB, nil)
	if err != nil {
		return SyncResult{}, fmt.Errorf("open local sqlite store: %w", err)
	}
	defer func() { _ = st.Close() }()

	exported, err := st.ExportNonExpiredMemories(runCtx)
	if err != nil {
		return SyncResult{}, fmt.Errorf("export local memories: %w", err)
	}

	records := make([]ExportRecord, 0, len(exported))
	embeddedCount := 0
	for _, m := range exported {
		if hasValidEmbedding(m.Embedding) {
			embeddedCount++
		}
		records = append(records, toExportRecord(m))
	}

	batchesPlanned := 0
	if len(records) > 0 {
		batchesPlanned = (len(records) + batchSize - 1) / batchSize
	}

	result := SyncResult{
		DryRun:         opts.DryRun,
		DBPath:         resolvedDB,
		CloudURL:       cloudURL,
		TotalLocal:     len(records),
		WithEmbeddings: embeddedCount,
		BatchSize:      batchSize,
		BatchesPlanned: batchesPlanned,
		Parity: ParityCheck{
			Status: "skipped",
		},
	}

	if opts.DryRun {
		result.DurationMS = time.Since(start).Milliseconds()
		return result, nil
	}

	if len(records) == 0 {
		result.UploadMode = "import"
		result.Parity = ParityCheck{
			Status:       "skipped",
			FTSStatus:    "skipped",
			VectorStatus: "skipped",
			VectorReason: "no local memories",
		}
		result.DurationMS = time.Since(start).Milliseconds()
		return result, nil
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	useFallback := false
	result.UploadMode = "import"

	for i := 0; i < len(records); i += batchSize {
		end := i + batchSize
		if end > len(records) {
			end = len(records)
		}
		batch := records[i:end]

		if !useFallback {
			usedFallback, err := uploadNDJSONBatch(runCtx, client, cloudURL, token, batch, result.Uploaded, len(records))
			if err != nil {
				result.DurationMS = time.Since(start).Milliseconds()
				return result, err
			}
			if usedFallback {
				useFallback = true
				result.UploadMode = "memories_fallback"
			} else {
				result.Uploaded += len(batch)
				result.BatchesUploaded++
				continue
			}
		}

		for _, rec := range batch {
			if err := uploadSingleMemory(runCtx, client, cloudURL, token, rec, result.Uploaded, len(records)); err != nil {
				result.DurationMS = time.Since(start).Milliseconds()
				return result, err
			}
			result.Uploaded++
		}
		result.BatchesUploaded++
	}

	if opts.SkipVerify {
		result.Parity = ParityCheck{
			Status:       "skipped",
			FTSStatus:    "skipped",
			VectorStatus: "skipped",
			VectorReason: "verification skipped via --skip-verify",
		}
		result.DurationMS = time.Since(start).Milliseconds()
		return result, nil
	}

	parity, err := verifyRemoteParity(runCtx, client, st, cloudURL, token, exported)
	result.Parity = parity
	result.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		return result, err
	}
	return result, nil
}

func uploadNDJSONBatch(
	ctx context.Context,
	client *http.Client,
	cloudURL, token string,
	batch []ExportRecord,
	uploadedSoFar, totalAttempted int,
) (bool, error) {
	payload, err := buildNDJSONBatch(batch)
	if err != nil {
		return false, err
	}
	idempotencyKey := sha256Hex(payload)

	endpoint := strings.TrimRight(cloudURL, "/") + "/api/import"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, fmt.Errorf("create import request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Holt-Idempotency-Key", idempotencyKey)

	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("upload batch to %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))

	if resp.StatusCode == http.StatusNotFound {
		return true, nil
	}
	if qerr := ParseQuotaError(resp.StatusCode, resp.Header, body, cloudURL, uploadedSoFar, totalAttempted); qerr != nil {
		return false, qerr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, fmt.Errorf("authentication failed during sync (HTTP %d); run 'holt login' again", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return false, fmt.Errorf("import batch failed (HTTP %d): %s", resp.StatusCode, msg)
		}
		return false, fmt.Errorf("import batch failed (HTTP %d)", resp.StatusCode)
	}
	return false, nil
}

func uploadSingleMemory(
	ctx context.Context,
	client *http.Client,
	cloudURL, token string,
	rec ExportRecord,
	uploadedSoFar, totalAttempted int,
) error {
	payload, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal memory %s: %w", rec.ID, err)
	}
	idempotencyKey := sha256Hex(payload)

	endpoint := strings.TrimRight(cloudURL, "/") + "/memories"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create memory upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Holt-Idempotency-Key", idempotencyKey)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("upload memory %s to %s: %w", rec.ID, endpoint, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))

	if qerr := ParseQuotaError(resp.StatusCode, resp.Header, body, cloudURL, uploadedSoFar, totalAttempted); qerr != nil {
		return qerr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("authentication failed during sync (HTTP %d); run 'holt login' again", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return fmt.Errorf("upload memory %s failed (HTTP %d): %s", rec.ID, resp.StatusCode, msg)
		}
		return fmt.Errorf("upload memory %s failed (HTTP %d)", rec.ID, resp.StatusCode)
	}
	return nil
}

type sampleQuery struct {
	MemoryID  string
	Query     string
	Embedding []float64
}

func isMemorySearchableNow(m store.Memory, now string) bool {
	if m.ArchivedAt != nil && strings.TrimSpace(*m.ArchivedAt) != "" {
		return false
	}
	if m.ValidAt != nil && strings.TrimSpace(*m.ValidAt) != "" && *m.ValidAt > now {
		return false
	}
	if m.InvalidAt != nil && strings.TrimSpace(*m.InvalidAt) != "" && *m.InvalidAt <= now {
		return false
	}
	return true
}

func queryFromMemory(m store.Memory) string {
	title := strings.TrimSpace(m.Title)
	if title != "" && store.BuildFTSQuery(title) != "" {
		return title
	}
	fields := strings.Fields(strings.TrimSpace(m.Content))
	if len(fields) > 8 {
		fields = fields[:8]
	}
	candidate := strings.Join(fields, " ")
	if store.BuildFTSQuery(candidate) != "" {
		return candidate
	}
	return ""
}

func selectSampleQueries(exported []store.MemoryWithEmbedding, maxSamples int) []sampleQuery {
	now := time.Now().UTC().Format(time.RFC3339)
	var withEmb, withoutEmb []sampleQuery
	seenQuery := make(map[string]struct{})

	for _, item := range exported {
		if !isMemorySearchableNow(item.Memory, now) {
			continue
		}
		q := queryFromMemory(item.Memory)
		if q == "" {
			continue
		}
		normQ := strings.ToLower(q)
		if _, dup := seenQuery[normQ]; dup {
			continue
		}
		seenQuery[normQ] = struct{}{}
		sq := sampleQuery{
			MemoryID: item.ID,
			Query:    q,
		}
		if hasValidEmbedding(item.Embedding) {
			sq.Embedding = item.Embedding
			withEmb = append(withEmb, sq)
		} else {
			withoutEmb = append(withoutEmb, sq)
		}
	}

	pickEvenly := func(pool []sampleQuery, want int) []sampleQuery {
		if len(pool) <= want || want <= 0 {
			return pool
		}
		out := make([]sampleQuery, 0, want)
		for i := 0; i < want; i++ {
			idx := (i * len(pool)) / want
			out = append(out, pool[idx])
		}
		return out
	}

	if len(withEmb) >= maxSamples {
		return pickEvenly(withEmb, maxSamples)
	}
	samples := append([]sampleQuery(nil), withEmb...)
	remaining := maxSamples - len(samples)
	if remaining > 0 && len(withoutEmb) > 0 {
		samples = append(samples, pickEvenly(withoutEmb, remaining)...)
	}
	return samples
}

func fetchRemoteIndexIDs(
	ctx context.Context,
	client *http.Client,
	cloudURL, token string,
	expectedCount int,
) (map[string]struct{}, int, error) {
	pageLimit := expectedCount
	if pageLimit < 50 {
		pageLimit = 50
	}
	if pageLimit > 200 {
		pageLimit = 200
	}

	remoteIDs := make(map[string]struct{}, expectedCount)
	offset := 0
	total := 0

	for {
		u := fmt.Sprintf(
			"%s/memories/index?limit=%d&offset=%d&all_scopes=1&include_invalid=1&include_archived=1",
			strings.TrimRight(cloudURL, "/"),
			pageLimit,
			offset,
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, 0, fmt.Errorf("create index verification request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, fmt.Errorf("fetch remote index: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, 0, fmt.Errorf("read remote index response: %w", readErr)
		}

		if qerr := ParseQuotaError(resp.StatusCode, resp.Header, body, cloudURL, expectedCount, expectedCount); qerr != nil {
			return nil, 0, qerr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, 0, fmt.Errorf("remote index returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var idx store.IndexResponse
		if err := json.Unmarshal(body, &idx); err != nil {
			return nil, 0, fmt.Errorf("decode remote index response: %w", err)
		}
		total = idx.Total
		for _, item := range idx.Items {
			remoteIDs[item.ID] = struct{}{}
		}
		if len(idx.Items) == 0 || offset+len(idx.Items) >= idx.Total || len(idx.Items) < pageLimit {
			break
		}
		offset += len(idx.Items)
	}

	if total < len(remoteIDs) {
		total = len(remoteIDs)
	}
	return remoteIDs, total, nil
}

func remoteSearch(
	ctx context.Context,
	client *http.Client,
	cloudURL, token, query, mode string,
	limit int,
	expectedCount int,
) (store.SearchResponse, int, error) {
	q := url.Values{}
	q.Set("q", query)
	if mode != "" {
		q.Set("mode", mode)
	}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("all_scopes", "1")

	u := strings.TrimRight(cloudURL, "/") + "/memories/search?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return store.SearchResponse{}, 0, fmt.Errorf("create remote search request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Holt-No-Track", "1")

	resp, err := client.Do(req)
	if err != nil {
		return store.SearchResponse{}, 0, fmt.Errorf("remote search (%s) failed: %w", mode, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return store.SearchResponse{}, resp.StatusCode, fmt.Errorf("read remote search response: %w", readErr)
	}

	if qerr := ParseQuotaError(resp.StatusCode, resp.Header, body, cloudURL, expectedCount, expectedCount); qerr != nil {
		return store.SearchResponse{}, resp.StatusCode, qerr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return store.SearchResponse{}, resp.StatusCode, fmt.Errorf("remote search (%s) returned HTTP %d: %s", mode, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed store.SearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return store.SearchResponse{}, resp.StatusCode, fmt.Errorf("decode remote search response: %w", err)
	}
	return parsed, resp.StatusCode, nil
}

func localVectorNeighbors(sampleVec []float64, exported []store.MemoryWithEmbedding, limit int) []string {
	type scored struct {
		id  string
		sim float64
	}
	now := time.Now().UTC().Format(time.RFC3339)
	sample32 := vector.ToFloat32(sampleVec)
	sampleNorm := vector.Norm32(sample32)
	if sampleNorm == 0 {
		return nil
	}

	var matches []scored
	for _, item := range exported {
		if !isMemorySearchableNow(item.Memory, now) || !hasValidEmbedding(item.Embedding) {
			continue
		}
		cand32 := vector.ToFloat32(item.Embedding)
		candNorm := vector.Norm32(cand32)
		sim := vector.CosineSimilarityWithNorms32(sample32, sampleNorm, cand32, candNorm)
		if sim > 0 {
			matches = append(matches, scored{id: item.ID, sim: sim})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].sim != matches[j].sim {
			return matches[i].sim > matches[j].sim
		}
		return matches[i].id < matches[j].id
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.id)
	}
	return out
}

func verifyRemoteParity(
	ctx context.Context,
	client *http.Client,
	st *store.Store,
	cloudURL, token string,
	exported []store.MemoryWithEmbedding,
) (ParityCheck, error) {
	parity := ParityCheck{
		Status:       "passed",
		IndexChecked: true,
		FTSStatus:    "passed",
		VectorStatus: "passed",
	}

	syncedIDs := make(map[string]struct{}, len(exported))
	hasLocalEmb := false
	for _, m := range exported {
		syncedIDs[m.ID] = struct{}{}
		if hasValidEmbedding(m.Embedding) {
			hasLocalEmb = true
		}
	}

	remoteIDs, remoteCount, err := fetchRemoteIndexIDs(ctx, client, cloudURL, token, len(exported))
	if err != nil {
		parity.Status = "failed"
		parity.FTSStatus = "failed"
		if !hasLocalEmb {
			parity.VectorStatus = "skipped"
			parity.VectorReason = "no local embeddings"
		} else {
			parity.VectorStatus = "failed"
		}
		if _, ok := AsQuotaError(err); ok {
			return parity, err
		}
		parity.Failures = append(parity.Failures, err.Error())
		return parity, &ParityError{Parity: parity}
	}
	parity.RemoteCount = remoteCount

	var missing []string
	for _, m := range exported {
		if _, ok := remoteIDs[m.ID]; !ok {
			missing = append(missing, m.ID)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		parity.MissingIDs = missing
		parity.Failures = append(parity.Failures, fmt.Sprintf("remote index missing %d uploaded memories: %v", len(missing), missing))
	}

	samples := selectSampleQueries(exported, maxSampleQueries)
	parity.SampleCount = len(samples)

	if !hasLocalEmb {
		parity.VectorStatus = "skipped"
		parity.VectorReason = "no local embeddings"
	}

	const searchLimit = 10

	for _, sample := range samples {
		// 1. FTS5 parity check.
		localFTS, err := st.Search(ctx, store.SearchParams{
			Query:     sample.Query,
			Mode:      "fts",
			Limit:     searchLimit,
			AllScopes: true,
			NoTrack:   true,
		})
		if err != nil {
			parity.FTSStatus = "failed"
			parity.Failures = append(parity.Failures, fmt.Sprintf("local fts search for %q failed: %v", sample.Query, err))
			continue
		}

		remoteFTS, _, err := remoteSearch(ctx, client, cloudURL, token, sample.Query, "fts", searchLimit, len(exported))
		if err != nil {
			if _, ok := AsQuotaError(err); ok {
				parity.Status = "failed"
				parity.FTSStatus = "failed"
				return parity, err
			}
			parity.FTSStatus = "failed"
			parity.Failures = append(parity.Failures, fmt.Sprintf("remote fts search for %q failed: %v", sample.Query, err))
			continue
		}
		parity.FTSChecked++

		localFTSIDs := make(map[string]struct{}, len(localFTS.Results))
		for _, r := range localFTS.Results {
			localFTSIDs[r.ID] = struct{}{}
		}
		remoteFTSIDs := make(map[string]struct{}, len(remoteFTS.Results))
		remoteExtraCount := 0
		for _, r := range remoteFTS.Results {
			remoteFTSIDs[r.ID] = struct{}{}
			if _, isSynced := syncedIDs[r.ID]; !isSynced {
				remoteExtraCount++
			}
		}

		if _, expectedInLocal := localFTSIDs[sample.MemoryID]; expectedInLocal {
			if _, foundInRemote := remoteFTSIDs[sample.MemoryID]; !foundInRemote {
				parity.FTSStatus = "failed"
				parity.Failures = append(parity.Failures, fmt.Sprintf("fts parity mismatch for %q: expected memory %s not found in remote results", sample.Query, sample.MemoryID))
			}
		}

		if remoteExtraCount == 0 {
			var missingFTS []string
			for id := range localFTSIDs {
				if _, ok := remoteFTSIDs[id]; !ok {
					missingFTS = append(missingFTS, id)
				}
			}
			sort.Strings(missingFTS)
			if len(missingFTS) > 0 {
				parity.FTSStatus = "failed"
				parity.Failures = append(parity.Failures, fmt.Sprintf("fts parity mismatch for %q: remote missing local result IDs %v", sample.Query, missingFTS))
			}
		} else if len(localFTSIDs) > 0 {
			overlap := 0
			for id := range localFTSIDs {
				if _, ok := remoteFTSIDs[id]; ok {
					overlap++
				}
			}
			minNeeded := len(localFTSIDs)
			if slots := searchLimit - remoteExtraCount; slots < minNeeded {
				minNeeded = slots
			}
			if minNeeded < 1 {
				minNeeded = 1
			}
			if overlap < minNeeded {
				parity.FTSStatus = "failed"
				parity.Failures = append(parity.Failures, fmt.Sprintf("fts parity mismatch for %q: only %d/%d local IDs matched remote results", sample.Query, overlap, minNeeded))
			}
		}

		// 2. Vector / hybrid parity check when this sample has a local embedding.
		if !hasLocalEmb || len(sample.Embedding) == 0 {
			continue
		}

		localVecIDs := localVectorNeighbors(sample.Embedding, exported, searchLimit)
		localVecSet := make(map[string]struct{}, len(localVecIDs))
		for _, id := range localVecIDs {
			localVecSet[id] = struct{}{}
		}

		remoteVec, statusCode, err := remoteSearch(ctx, client, cloudURL, token, sample.Query, "vector", searchLimit, len(exported))
		if err != nil {
			if _, ok := AsQuotaError(err); ok {
				parity.Status = "failed"
				parity.VectorStatus = "failed"
				return parity, err
			}
			if statusCode == http.StatusBadRequest {
				remoteVec, _, err = remoteSearch(ctx, client, cloudURL, token, sample.Query, "hybrid", searchLimit, len(exported))
			}
		}
		if err != nil {
			if _, ok := AsQuotaError(err); ok {
				parity.Status = "failed"
				parity.VectorStatus = "failed"
				return parity, err
			}
			parity.VectorStatus = "failed"
			parity.Failures = append(parity.Failures, fmt.Sprintf("remote vector search for %q failed: %v", sample.Query, err))
			continue
		}
		parity.VectorCheck++

		if remoteVec.Mode == "fts5_only" {
			parity.VectorStatus = "failed"
			parity.Failures = append(parity.Failures, fmt.Sprintf("vector parity failed for %q: remote search fell back to fts5_only", sample.Query))
			continue
		}

		hasPositiveVectorScore := false
		remoteVecIDs := make(map[string]struct{}, len(remoteVec.Results))
		for _, r := range remoteVec.Results {
			remoteVecIDs[r.ID] = struct{}{}
			if r.VectorScore > 0 {
				hasPositiveVectorScore = true
			}
		}

		if len(remoteVec.Results) == 0 || !hasPositiveVectorScore {
			parity.VectorStatus = "failed"
			parity.Failures = append(parity.Failures, fmt.Sprintf("vector parity failed for %q: remote returned no vector-scored results", sample.Query))
			continue
		}

		if _, expectedLocal := localVecSet[sample.MemoryID]; expectedLocal {
			if _, foundRemote := remoteVecIDs[sample.MemoryID]; !foundRemote {
				parity.VectorStatus = "failed"
				parity.Failures = append(parity.Failures, fmt.Sprintf("vector parity mismatch for %q: expected memory %s not found in remote vector results", sample.Query, sample.MemoryID))
			}
		}
	}

	if hasLocalEmb && parity.VectorCheck == 0 && len(parity.Failures) == 0 {
		parity.VectorStatus = "skipped"
		parity.VectorReason = "no searchable embedded sample memories"
	}

	if len(parity.Failures) > 0 {
		parity.Status = "failed"
		return parity, &ParityError{Parity: parity}
	}
	return parity, nil
}
