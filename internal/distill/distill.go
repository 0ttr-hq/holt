package distill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/vector"
)

const (
	// DefaultDedupThreshold is the cosine similarity threshold for near-duplicate
	// detection during nightly distillation.
	DefaultDedupThreshold = 0.85

	// DefaultStaleDays is the inactivity window after which access_count decays.
	DefaultStaleDays = 30

	// DefaultDecayFactor multiplies access_count for stale memories.
	DefaultDecayFactor = 0.5

	// DefaultPruneThreshold is the minimum relevance score required to keep a memory.
	DefaultPruneThreshold = 0.5

	// DefaultVerboseMinChars is the minimum content length considered for concise rewriting.
	DefaultVerboseMinChars = 300

	// DefaultMaxBatchSize limits how many memories are sent per LLM consolidation prompt.
	DefaultMaxBatchSize = 20

	// DefaultMaxInsightsPerBucket caps cross-cutting insights generated per bucket per run.
	DefaultMaxInsightsPerBucket = 3
)

// Config controls memory distillation thresholds and behavior.
type Config struct {
	DedupThreshold       float64
	StaleDays            int
	DecayFactor          float64
	PruneThreshold       float64
	ArchiveInactiveDays  int
	VerboseMinChars      int
	DryRun               bool
	Bucket               string
	MaxBatchSize         int
	MaxInsightsPerBucket int
}

// DefaultConfig returns sensible production defaults for nightly distillation.
func DefaultConfig() Config {
	return Config{
		DedupThreshold:       DefaultDedupThreshold,
		StaleDays:            DefaultStaleDays,
		DecayFactor:          DefaultDecayFactor,
		PruneThreshold:       DefaultPruneThreshold,
		ArchiveInactiveDays:  store.DefaultArchiveInactiveDays,
		VerboseMinChars:      DefaultVerboseMinChars,
		MaxBatchSize:         DefaultMaxBatchSize,
		MaxInsightsPerBucket: DefaultMaxInsightsPerBucket,
	}
}

func (c Config) normalized() Config {
	if c.DedupThreshold <= 0 {
		c.DedupThreshold = DefaultDedupThreshold
	}
	if c.StaleDays <= 0 {
		c.StaleDays = DefaultStaleDays
	}
	if c.DecayFactor <= 0 || c.DecayFactor >= 1 {
		c.DecayFactor = DefaultDecayFactor
	}
	if c.PruneThreshold < 0 {
		c.PruneThreshold = DefaultPruneThreshold
	}
	if c.ArchiveInactiveDays == 0 {
		c.ArchiveInactiveDays = store.DefaultArchiveInactiveDays
	}
	if c.VerboseMinChars <= 0 {
		c.VerboseMinChars = DefaultVerboseMinChars
	}
	if c.MaxBatchSize <= 0 {
		c.MaxBatchSize = DefaultMaxBatchSize
	}
	if c.MaxInsightsPerBucket <= 0 {
		c.MaxInsightsPerBucket = DefaultMaxInsightsPerBucket
	}
	return c
}

// MergeAction describes a near-duplicate or topic consolidation merge.
type MergeAction struct {
	KeptID     string   `json:"kept_id"`
	RemovedIDs []string `json:"removed_ids"`
	Bucket     string   `json:"bucket"`
	Scope      string   `json:"scope"`
	Title      string   `json:"title"`
	Reason     string   `json:"reason,omitempty"`
}

// RewriteAction describes a verbose memory condensed into concise facts.
type RewriteAction struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	OldLen int    `json:"old_len"`
	NewLen int    `json:"new_len"`
}

// ContradictionAction describes a resolved contradiction where the newer memory won.
type ContradictionAction struct {
	KeptID    string   `json:"kept_id"`
	DroppedID []string `json:"dropped_ids"`
	Title     string   `json:"title"`
	Reason    string   `json:"reason,omitempty"`
}

// InsightAction describes a newly synthesized cross-cutting insight memory.
type InsightAction struct {
	ID        string   `json:"id"`
	Bucket    string   `json:"bucket"`
	Scope     string   `json:"scope"`
	Title     string   `json:"title"`
	SourceIDs []string `json:"source_ids"`
}

// DecayAction describes a stale memory whose access_count was decayed.
type DecayAction struct {
	ID              string  `json:"id"`
	Title           string  `json:"title"`
	OldAccessCount  int     `json:"old_access_count"`
	NewAccessCount  int     `json:"new_access_count"`
	DaysSinceAccess float64 `json:"days_since_access"`
}

// PruneAction describes a low-relevance memory pruned from the store.
type PruneAction struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Bucket         string  `json:"bucket"`
	Scope          string  `json:"scope"`
	RelevanceScore float64 `json:"relevance_score"`
}

// Summary reports all actions taken (or planned under --dry-run) by a distill run.
type Summary struct {
	DryRun          bool                  `json:"dry_run"`
	Scanned         int                   `json:"scanned"`
	NearDupMerged   []MergeAction         `json:"near_dup_merged"`
	TopicMerged     []MergeAction         `json:"topic_merged"`
	Rewritten       []RewriteAction       `json:"rewritten"`
	Contradictions  []ContradictionAction `json:"contradictions"`
	InsightsCreated []InsightAction       `json:"insights_created"`
	Decayed         []DecayAction         `json:"decayed"`
	Pruned          []PruneAction         `json:"pruned"`
	Archived        []string              `json:"archived"`
	Warnings        []string              `json:"warnings,omitempty"`
	DurationMS      int64                 `json:"duration_ms"`
}

// FormatJSON writes the summary as indented JSON.
func (s Summary) FormatJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(s)
}

// FormatText writes a human-readable distillation report.
func (s Summary) FormatText(w io.Writer) {
	mode := "applied"
	if s.DryRun {
		mode = "dry-run (no database changes written)"
	}
	fmt.Fprintf(w, "Holt Distill Summary [%s]\n", mode)
	fmt.Fprintf(w, "  Scanned:          %d\n", s.Scanned)
	fmt.Fprintf(w, "  Near-dup merges:  %d\n", len(s.NearDupMerged))
	fmt.Fprintf(w, "  Topic merges:     %d\n", len(s.TopicMerged))
	fmt.Fprintf(w, "  Contradictions:   %d\n", len(s.Contradictions))
	fmt.Fprintf(w, "  Rewritten:        %d\n", len(s.Rewritten))
	fmt.Fprintf(w, "  Insights created: %d\n", len(s.InsightsCreated))
	fmt.Fprintf(w, "  Decayed:          %d\n", len(s.Decayed))
	fmt.Fprintf(w, "  Pruned:           %d\n", len(s.Pruned))
	fmt.Fprintf(w, "  Archived:         %d\n", len(s.Archived))
	fmt.Fprintf(w, "  Duration:         %dms\n", s.DurationMS)

	if len(s.NearDupMerged) > 0 {
		fmt.Fprintln(w, "\nNear-duplicate merges:")
		for _, m := range s.NearDupMerged {
			fmt.Fprintf(w, "  - kept %s (%q), removed %v\n", m.KeptID, m.Title, m.RemovedIDs)
		}
	}
	if len(s.TopicMerged) > 0 {
		fmt.Fprintln(w, "\nTopic merges:")
		for _, m := range s.TopicMerged {
			fmt.Fprintf(w, "  - kept %s (%q), removed %v (%s)\n", m.KeptID, m.Title, m.RemovedIDs, m.Reason)
		}
	}
	if len(s.Contradictions) > 0 {
		fmt.Fprintln(w, "\nResolved contradictions:")
		for _, c := range s.Contradictions {
			fmt.Fprintf(w, "  - kept %s (%q), dropped %v (%s)\n", c.KeptID, c.Title, c.DroppedID, c.Reason)
		}
	}
	if len(s.Rewritten) > 0 {
		fmt.Fprintln(w, "\nRewritten verbose memories:")
		for _, r := range s.Rewritten {
			fmt.Fprintf(w, "  - %s (%q): %d -> %d chars\n", r.ID, r.Title, r.OldLen, r.NewLen)
		}
	}
	if len(s.InsightsCreated) > 0 {
		fmt.Fprintln(w, "\nCross-cutting insights:")
		for _, ins := range s.InsightsCreated {
			fmt.Fprintf(w, "  - %s [%s/%s] %q (from %v)\n", ins.ID, ins.Bucket, ins.Scope, ins.Title, ins.SourceIDs)
		}
	}
	if len(s.Decayed) > 0 {
		fmt.Fprintln(w, "\nDecayed stale memories:")
		for _, d := range s.Decayed {
			fmt.Fprintf(w, "  - %s (%q): access_count %d -> %d (%.0f days stale)\n", d.ID, d.Title, d.OldAccessCount, d.NewAccessCount, d.DaysSinceAccess)
		}
	}
	if len(s.Pruned) > 0 {
		fmt.Fprintln(w, "\nPruned low-relevance memories:")
		for _, p := range s.Pruned {
			fmt.Fprintf(w, "  - %s [%s/%s] %q (relevance=%.3f)\n", p.ID, p.Bucket, p.Scope, p.Title, p.RelevanceScore)
		}
	}
	if len(s.Archived) > 0 {
		fmt.Fprintln(w, "\nArchived inactive memories:")
		for _, id := range s.Archived {
			fmt.Fprintf(w, "  - %s\n", id)
		}
	}
	if len(s.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings:")
		for _, warn := range s.Warnings {
			fmt.Fprintf(w, "  - %s\n", warn)
		}
	}
}

// Distiller orchestrates nightly memory consolidation over a Holt store.
type Distiller struct {
	store *store.Store
	llm   LLMClient
	cfg   Config
	now   func() time.Time
}

// NewDistiller creates a Distiller for st with optional llm client and config.
func NewDistiller(st *store.Store, llm LLMClient, cfg Config) *Distiller {
	return &Distiller{
		store: st,
		llm:   llm,
		cfg:   cfg.normalized(),
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// SetNowFunc overrides the clock for deterministic testing.
func (d *Distiller) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		d.now = fn
	}
}

// RelevanceScore computes a memory's relevance from occurrence_count,
// access_count, and days elapsed since its last activity.
func RelevanceScore(m store.Memory, now time.Time, staleDays int) float64 {
	if staleDays <= 0 {
		staleDays = DefaultStaleDays
	}
	lastAct := memoryLastActivity(m, now)
	days := now.Sub(lastAct).Hours() / 24.0
	if days < 0 {
		days = 0
	}
	base := float64(m.OccurrenceCount) + float64(m.AccessCount)
	if base < 0 {
		base = 0
	}
	score := base / (1.0 + days/float64(staleDays))
	return math.Round(score*1e4) / 1e4
}

func memoryLastActivity(m store.Memory, fallback time.Time) time.Time {
	if m.LastAccessedAt != nil && strings.TrimSpace(*m.LastAccessedAt) != "" {
		if t, err := parseTimestamp(*m.LastAccessedAt); err == nil {
			return t
		}
	}
	if strings.TrimSpace(m.UpdatedAt) != "" {
		if t, err := parseTimestamp(m.UpdatedAt); err == nil {
			return t
		}
	}
	if strings.TrimSpace(m.CreatedAt) != "" {
		if t, err := parseTimestamp(m.CreatedAt); err == nil {
			return t
		}
	}
	return fallback
}

func parseTimestamp(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

type scopeKey struct {
	bucket string
	scope  string
}

// Run executes the full distillation pipeline:
//  1. Scan all memories
//  2. Merge near-duplicates (cosine > DedupThreshold)
//  3. LLM topic merging & contradiction resolution (keeping newer)
//  4. LLM verbose-to-concise rewriting
//  5. LLM cross-cutting insight synthesis
//  6. Decay access_count on stale memories
//  7. Prune memories below PruneThreshold
func (d *Distiller) Run(ctx context.Context) (Summary, error) {
	started := time.Now()
	now := d.now().UTC()

	sum := Summary{
		DryRun:          d.cfg.DryRun,
		NearDupMerged:   make([]MergeAction, 0),
		TopicMerged:     make([]MergeAction, 0),
		Rewritten:       make([]RewriteAction, 0),
		Contradictions:  make([]ContradictionAction, 0),
		InsightsCreated: make([]InsightAction, 0),
		Decayed:         make([]DecayAction, 0),
		Pruned:          make([]PruneAction, 0),
		Archived:        make([]string, 0),
	}

	memories, err := d.store.ListMemoriesWithEmbeddings(ctx, d.cfg.Bucket)
	if err != nil {
		return sum, fmt.Errorf("list memories: %w", err)
	}
	sum.Scanned = len(memories)

	// Stage 1: Near-duplicate clustering and merging (cosine > DedupThreshold).
	memories, err = d.mergeNearDuplicates(ctx, memories, now, &sum)
	if err != nil {
		return sum, err
	}

	// Stage 2: LLM consolidation (topic merges, contradictions, rewrites, insights).
	if d.llm != nil && len(memories) > 0 {
		memories, err = d.consolidateTopicsAndContradictions(ctx, memories, now, &sum)
		if err != nil {
			return sum, err
		}

		memories, err = d.rewriteVerboseMemories(ctx, memories, now, &sum)
		if err != nil {
			return sum, err
		}

		memories, err = d.generateInsights(ctx, memories, now, &sum)
		if err != nil {
			return sum, err
		}
	}

	// Stage 3: Decay access_count on stale memories.
	memories, err = d.decayStaleMemories(ctx, memories, now, &sum)
	if err != nil {
		return sum, err
	}

	// Stage 4: Prune memories below relevance threshold.
	memories, err = d.pruneLowRelevance(ctx, memories, now, &sum)
	if err != nil {
		return sum, err
	}

	// Stage 5: Soft-archive memories inactive beyond ArchiveInactiveDays.
	if err := d.archiveInactive(ctx, memories, now, &sum); err != nil {
		return sum, err
	}

	sum.DurationMS = time.Since(started).Milliseconds()
	return sum, nil
}

// FindNearDuplicateClusters groups memories in the same bucket and scope whose
// cosine similarity with the cluster anchor exceeds threshold.
func FindNearDuplicateClusters(memories []store.MemoryWithEmbedding, threshold float64) [][]store.MemoryWithEmbedding {
	groups := make(map[scopeKey][]store.MemoryWithEmbedding)
	var keys []scopeKey
	for _, m := range memories {
		k := scopeKey{bucket: m.Bucket, scope: m.Scope}
		if _, exists := groups[k]; !exists {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], m)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].bucket != keys[j].bucket {
			return keys[i].bucket < keys[j].bucket
		}
		return keys[i].scope < keys[j].scope
	})

	var clusters [][]store.MemoryWithEmbedding
	for _, k := range keys {
		list := groups[k]
		sort.Slice(list, func(i, j int) bool {
			if list[i].UpdatedAt != list[j].UpdatedAt {
				return list[i].UpdatedAt > list[j].UpdatedAt
			}
			return list[i].ID < list[j].ID
		})

		norms := make([]float64, len(list))
		for i := range list {
			norms[i] = vector.Norm(list[i].Embedding)
		}

		visited := make([]bool, len(list))
		for i := range list {
			if visited[i] || norms[i] <= 0 {
				continue
			}
			visited[i] = true
			cluster := []store.MemoryWithEmbedding{list[i]}
			for j := i + 1; j < len(list); j++ {
				if visited[j] || norms[j] <= 0 {
					continue
				}
				sim := vector.CosineSimilarityWithNorms(list[i].Embedding, norms[i], list[j].Embedding, norms[j])
				if sim > threshold {
					visited[j] = true
					cluster = append(cluster, list[j])
				}
			}
			if len(cluster) >= 2 {
				clusters = append(clusters, cluster)
			}
		}
	}
	return clusters
}

func (d *Distiller) mergeNearDuplicates(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	mutable := filterMutableMemories(memories, now)
	clusters := FindNearDuplicateClusters(mutable, d.cfg.DedupThreshold)
	if len(clusters) == 0 {
		return memories, nil
	}

	removed := make(map[string]bool)
	updatedByID := make(map[string]store.MemoryWithEmbedding)

	for _, cluster := range clusters {
		survivor := pickNewestMemory(cluster)
		mergedTitle, mergedContent, mergedTags, reason := d.mergeClusterContent(ctx, cluster, sum)

		totalOcc, totalAcc, latestAcc := combineClusterStats(cluster)
		var removedIDs []string
		for _, m := range cluster {
			if m.ID != survivor.ID {
				removedIDs = append(removedIDs, m.ID)
				removed[m.ID] = true
			}
		}
		sort.Strings(removedIDs)

		if !d.cfg.DryRun {
			updatedMem, err := d.store.UpdateMemoryConsolidated(
				ctx, survivor.ID, mergedTitle, mergedContent, mergedTags, totalOcc, totalAcc, latestAcc,
			)
			if err != nil {
				return nil, fmt.Errorf("update merged survivor %s: %w", survivor.ID, err)
			}
			survivor.Memory = updatedMem
			for _, delID := range removedIDs {
				if _, err := d.store.DeleteMemory(ctx, delID); err != nil {
					return nil, fmt.Errorf("delete merged duplicate %s: %w", delID, err)
				}
			}
		} else {
			survivor.Title = mergedTitle
			survivor.Content = mergedContent
			survivor.Tags = mergedTags
			survivor.OccurrenceCount = totalOcc
			survivor.AccessCount = totalAcc
			survivor.LastAccessedAt = latestAcc
		}

		updatedByID[survivor.ID] = survivor
		sum.NearDupMerged = append(sum.NearDupMerged, MergeAction{
			KeptID:     survivor.ID,
			RemovedIDs: removedIDs,
			Bucket:     survivor.Bucket,
			Scope:      survivor.Scope,
			Title:      survivor.Title,
			Reason:     reason,
		})
	}

	return applyWorkingUpdates(memories, updatedByID, removed), nil
}

type llmMergeResponse struct {
	Title   string   `json:"title"`
	Content string   `json:"content"`
	Tags    []string `json:"tags"`
}

func (d *Distiller) mergeClusterContent(
	ctx context.Context,
	cluster []store.MemoryWithEmbedding,
	sum *Summary,
) (string, string, []string, string) {
	unionTags := collectClusterTags(cluster)
	survivor := pickNewestMemory(cluster)

	if d.llm != nil {
		payload := make([]map[string]any, 0, len(cluster))
		for _, m := range cluster {
			payload = append(payload, map[string]any{
				"id":         m.ID,
				"title":      m.Title,
				"content":    m.Content,
				"tags":       m.Tags,
				"updated_at": m.UpdatedAt,
			})
		}
		inputJSON, _ := json.Marshal(payload)
		sysPrompt := `You consolidate near-duplicate memories into a single concise, accurate memory.
Return ONLY valid JSON: {"title": "...", "content": "...", "tags": ["..."]}.
Preserve all unique technical facts, prefer newer details when entries disagree, and remove redundancy.`
		userPrompt := "Merge these near-duplicate memories:\n" + string(inputJSON)

		raw, err := d.llm.GenerateJSON(ctx, sysPrompt, userPrompt)
		if err != nil {
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("near-dup LLM merge fallback for %s: %v", survivor.ID, err))
		} else {
			var resp llmMergeResponse
			if uerr := json.Unmarshal([]byte(raw), &resp); uerr == nil &&
				strings.TrimSpace(resp.Title) != "" &&
				strings.TrimSpace(resp.Content) != "" {
				mergedTags := dedupStrings(append(unionTags, resp.Tags...))
				return strings.TrimSpace(resp.Title), strings.TrimSpace(resp.Content), mergedTags, "near-duplicate cosine merge (LLM)"
			}
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("near-dup LLM returned invalid JSON for %s; using deterministic merge", survivor.ID))
		}
	}

	// Deterministic fallback merge: keep newest title, append unique lines from older entries.
	content := deterministicMergeContent(cluster)
	return survivor.Title, content, unionTags, "near-duplicate cosine merge"
}

func deterministicMergeContent(cluster []store.MemoryWithEmbedding) string {
	ordered := make([]store.MemoryWithEmbedding, len(cluster))
	copy(ordered, cluster)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].UpdatedAt != ordered[j].UpdatedAt {
			return ordered[i].UpdatedAt > ordered[j].UpdatedAt
		}
		return ordered[i].ID < ordered[j].ID
	})

	combined := strings.TrimSpace(ordered[0].Content)
	lowerCombined := strings.ToLower(combined)
	for _, m := range ordered[1:] {
		c := strings.TrimSpace(m.Content)
		if c == "" {
			continue
		}
		if strings.Contains(lowerCombined, strings.ToLower(c)) {
			continue
		}
		combined = combined + "\n" + c
		lowerCombined = strings.ToLower(combined)
	}
	return combined
}

type topicConsolidationResponse struct {
	Merges []struct {
		SourceIDs []string `json:"source_ids"`
		Title     string   `json:"title"`
		Content   string   `json:"content"`
		Tags      []string `json:"tags"`
		Reason    string   `json:"reason"`
	} `json:"merges"`
	Contradictions []struct {
		KeepID         string   `json:"keep_id"`
		DropIDs        []string `json:"drop_ids"`
		UpdatedTitle   string   `json:"updated_title"`
		UpdatedContent string   `json:"updated_content"`
		Reason         string   `json:"reason"`
	} `json:"contradictions"`
}

func (d *Distiller) consolidateTopicsAndContradictions(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	byScope := groupByScope(filterMutableMemories(memories, now))
	keys := sortedScopeKeys(byScope)

	removed := make(map[string]bool)
	updatedByID := make(map[string]store.MemoryWithEmbedding)

	sysPrompt := `You consolidate a batch of memories within the same bucket and scope.
Perform two analyses:
1. "merges": identify fragmented memories about the same topic that should be merged into one refined entry.
2. "contradictions": identify contradicting memories where a newer entry supersedes older entries (ALWAYS keep the newer updated_at entry).
Return ONLY valid JSON:
{
  "merges": [{"source_ids": ["id1", "id2"], "title": "...", "content": "...", "tags": ["..."], "reason": "..."}],
  "contradictions": [{"keep_id": "newer_id", "drop_ids": ["older_id"], "updated_title": "", "updated_content": "", "reason": "..."}]
}
If none apply, return empty arrays.`

	for _, k := range keys {
		list := byScope[k]
		if len(list) < 2 {
			continue
		}

		for start := 0; start < len(list); start += d.cfg.MaxBatchSize {
			end := start + d.cfg.MaxBatchSize
			if end > len(list) {
				end = len(list)
			}
			batch := list[start:end]
			if len(batch) < 2 {
				continue
			}

			byID := make(map[string]store.MemoryWithEmbedding, len(batch))
			payload := make([]map[string]any, 0, len(batch))
			for _, m := range batch {
				byID[m.ID] = m
				payload = append(payload, map[string]any{
					"id":         m.ID,
					"title":      m.Title,
					"content":    m.Content,
					"tags":       m.Tags,
					"updated_at": m.UpdatedAt,
				})
			}
			inputJSON, _ := json.Marshal(payload)

			raw, err := d.llm.GenerateJSON(ctx, sysPrompt, "Memories:\n"+string(inputJSON))
			if err != nil {
				sum.Warnings = append(sum.Warnings, fmt.Sprintf("topic consolidation LLM error (%s/%s): %v", k.bucket, k.scope, err))
				continue
			}

			var parsed topicConsolidationResponse
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				sum.Warnings = append(sum.Warnings, fmt.Sprintf("topic consolidation invalid JSON (%s/%s): %v", k.bucket, k.scope, err))
				continue
			}

			consumed := make(map[string]bool)

			// Apply topic merges.
			for _, mg := range parsed.Merges {
				title := strings.TrimSpace(mg.Title)
				content := strings.TrimSpace(mg.Content)
				if title == "" || content == "" {
					continue
				}
				var members []store.MemoryWithEmbedding
				seen := make(map[string]bool)
				for _, id := range mg.SourceIDs {
					if seen[id] || consumed[id] || removed[id] {
						continue
					}
					if m, ok := byID[id]; ok {
						seen[id] = true
						members = append(members, m)
					}
				}
				if len(members) < 2 {
					continue
				}

				survivor := pickNewestMemory(members)
				totalOcc, totalAcc, latestAcc := combineClusterStats(members)
				mergedTags := dedupStrings(append(collectClusterTags(members), mg.Tags...))

				var removedIDs []string
				for _, m := range members {
					consumed[m.ID] = true
					if m.ID != survivor.ID {
						removedIDs = append(removedIDs, m.ID)
						removed[m.ID] = true
					}
				}
				sort.Strings(removedIDs)

				if !d.cfg.DryRun {
					updatedMem, err := d.store.UpdateMemoryConsolidated(
						ctx, survivor.ID, title, content, mergedTags, totalOcc, totalAcc, latestAcc,
					)
					if err != nil {
						return nil, fmt.Errorf("update topic-merged memory %s: %w", survivor.ID, err)
					}
					survivor.Memory = updatedMem
					for _, delID := range removedIDs {
						if _, err := d.store.DeleteMemory(ctx, delID); err != nil {
							return nil, fmt.Errorf("delete topic-merged memory %s: %w", delID, err)
						}
					}
				} else {
					survivor.Title = title
					survivor.Content = content
					survivor.Tags = mergedTags
					survivor.OccurrenceCount = totalOcc
					survivor.AccessCount = totalAcc
					survivor.LastAccessedAt = latestAcc
				}

				updatedByID[survivor.ID] = survivor
				sum.TopicMerged = append(sum.TopicMerged, MergeAction{
					KeptID:     survivor.ID,
					RemovedIDs: removedIDs,
					Bucket:     survivor.Bucket,
					Scope:      survivor.Scope,
					Title:      survivor.Title,
					Reason:     strings.TrimSpace(mg.Reason),
				})
			}

			// Apply contradiction resolutions, always keeping the newest memory.
			for _, ct := range parsed.Contradictions {
				var involved []store.MemoryWithEmbedding
				seen := make(map[string]bool)
				addID := func(id string) {
					if id == "" || seen[id] || consumed[id] || removed[id] {
						return
					}
					if m, ok := byID[id]; ok {
						seen[id] = true
						involved = append(involved, m)
					}
				}
				addID(ct.KeepID)
				for _, id := range ct.DropIDs {
					addID(id)
				}
				if len(involved) < 2 {
					continue
				}

				// Enforce "keep newer" deterministically by updated_at regardless of LLM ordering.
				winner := pickNewestMemory(involved)
				var droppedIDs []string
				for _, m := range involved {
					consumed[m.ID] = true
					if m.ID != winner.ID {
						droppedIDs = append(droppedIDs, m.ID)
						removed[m.ID] = true
					}
				}
				sort.Strings(droppedIDs)

				newTitle := winner.Title
				newContent := winner.Content
				if winner.ID == ct.KeepID {
					if t := strings.TrimSpace(ct.UpdatedTitle); t != "" {
						newTitle = t
					}
					if c := strings.TrimSpace(ct.UpdatedContent); c != "" {
						newContent = c
					}
				}

				if !d.cfg.DryRun {
					if newTitle != winner.Title || newContent != winner.Content {
						updatedMem, err := d.store.UpdateMemoryConsolidated(
							ctx, winner.ID, newTitle, newContent, winner.Tags,
							winner.OccurrenceCount, winner.AccessCount, winner.LastAccessedAt,
						)
						if err != nil {
							return nil, fmt.Errorf("update contradiction winner %s: %w", winner.ID, err)
						}
						winner.Memory = updatedMem
					}
					for _, delID := range droppedIDs {
						if _, err := d.store.DeleteMemory(ctx, delID); err != nil {
							return nil, fmt.Errorf("delete contradicted memory %s: %w", delID, err)
						}
					}
				} else {
					winner.Title = newTitle
					winner.Content = newContent
				}

				updatedByID[winner.ID] = winner
				sum.Contradictions = append(sum.Contradictions, ContradictionAction{
					KeptID:    winner.ID,
					DroppedID: droppedIDs,
					Title:     winner.Title,
					Reason:    strings.TrimSpace(ct.Reason),
				})
			}
		}
	}

	return applyWorkingUpdates(memories, updatedByID, removed), nil
}

type rewriteResponse struct {
	Rewrites []struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Content string `json:"content"`
	} `json:"rewrites"`
}

func (d *Distiller) rewriteVerboseMemories(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	var verbose []store.MemoryWithEmbedding
	for _, m := range memories {
		if m.IsProtectedAt(now) {
			continue
		}
		if len(m.Content) >= d.cfg.VerboseMinChars {
			verbose = append(verbose, m)
		}
	}
	if len(verbose) == 0 {
		return memories, nil
	}

	updatedByID := make(map[string]store.MemoryWithEmbedding)
	sysPrompt := `You rewrite verbose memories into concise, high-signal facts.
Preserve all concrete technical details, commands, paths, numbers, and decisions, while eliminating filler and repetition.
Return ONLY valid JSON: {"rewrites": [{"id": "...", "title": "...", "content": "..."}]}.`

	const rewriteBatchSize = 10
	for start := 0; start < len(verbose); start += rewriteBatchSize {
		end := start + rewriteBatchSize
		if end > len(verbose) {
			end = len(verbose)
		}
		batch := verbose[start:end]

		byID := make(map[string]store.MemoryWithEmbedding, len(batch))
		payload := make([]map[string]any, 0, len(batch))
		for _, m := range batch {
			byID[m.ID] = m
			payload = append(payload, map[string]any{
				"id":      m.ID,
				"title":   m.Title,
				"content": m.Content,
			})
		}
		inputJSON, _ := json.Marshal(payload)

		raw, err := d.llm.GenerateJSON(ctx, sysPrompt, "Verbose memories:\n"+string(inputJSON))
		if err != nil {
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("verbose rewrite LLM error: %v", err))
			continue
		}

		var parsed rewriteResponse
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("verbose rewrite invalid JSON: %v", err))
			continue
		}

		for _, rw := range parsed.Rewrites {
			orig, ok := byID[rw.ID]
			if !ok {
				continue
			}
			newContent := strings.TrimSpace(rw.Content)
			if newContent == "" || len(newContent) >= len(orig.Content) {
				continue
			}
			newTitle := strings.TrimSpace(rw.Title)
			if newTitle == "" {
				newTitle = orig.Title
			}

			oldLen := len(orig.Content)
			if !d.cfg.DryRun {
				updatedMem, err := d.store.UpdateMemoryConsolidated(
					ctx, orig.ID, newTitle, newContent, orig.Tags,
					orig.OccurrenceCount, orig.AccessCount, orig.LastAccessedAt,
				)
				if err != nil {
					return nil, fmt.Errorf("update rewritten memory %s: %w", orig.ID, err)
				}
				orig.Memory = updatedMem
			} else {
				orig.Title = newTitle
				orig.Content = newContent
			}

			updatedByID[orig.ID] = orig
			sum.Rewritten = append(sum.Rewritten, RewriteAction{
				ID:     orig.ID,
				Title:  orig.Title,
				OldLen: oldLen,
				NewLen: len(newContent),
			})
		}
	}

	return applyWorkingUpdates(memories, updatedByID, nil), nil
}

type insightResponse struct {
	Insights []struct {
		Title     string   `json:"title"`
		Content   string   `json:"content"`
		Tags      []string `json:"tags"`
		SourceIDs []string `json:"source_ids"`
	} `json:"insights"`
}

func (d *Distiller) generateInsights(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	byBucket := make(map[string][]store.MemoryWithEmbedding)
	for _, m := range memories {
		byBucket[m.Bucket] = append(byBucket[m.Bucket], m)
	}
	var buckets []string
	for b := range byBucket {
		buckets = append(buckets, b)
	}
	sort.Strings(buckets)

	sysPrompt := fmt.Sprintf(`You synthesize cross-cutting insight memories from a collection of individual memories.
Identify up to %d genuinely useful, recurring patterns or architectural insights that span at least 2 distinct memories.
Do not restate a single memory.
Return ONLY valid JSON:
{"insights": [{"title": "...", "content": "...", "tags": ["insight", "..."], "source_ids": ["id1", "id2"]}]}.
If no strong cross-cutting insight exists, return {"insights": []}.`, d.cfg.MaxInsightsPerBucket)

	result := make([]store.MemoryWithEmbedding, len(memories))
	copy(result, memories)

	for _, bucket := range buckets {
		list := byBucket[bucket]
		if len(list) < 3 {
			continue
		}

		// Limit prompt to the top 30 most recent/relevant memories.
		sample := list
		if len(sample) > 30 {
			sample = sample[:30]
		}

		byID := make(map[string]store.MemoryWithEmbedding, len(sample))
		payload := make([]map[string]any, 0, len(sample))
		for _, m := range sample {
			byID[m.ID] = m
			payload = append(payload, map[string]any{
				"id":      m.ID,
				"scope":   m.Scope,
				"title":   m.Title,
				"content": m.Content,
				"tags":    m.Tags,
			})
		}
		inputJSON, _ := json.Marshal(payload)

		raw, err := d.llm.GenerateJSON(ctx, sysPrompt, fmt.Sprintf("Bucket: %s\nMemories:\n%s", bucket, string(inputJSON)))
		if err != nil {
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("insight generation LLM error (%s): %v", bucket, err))
			continue
		}

		var parsed insightResponse
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			sum.Warnings = append(sum.Warnings, fmt.Sprintf("insight generation invalid JSON (%s): %v", bucket, err))
			continue
		}

		createdCount := 0
		for _, ins := range parsed.Insights {
			if createdCount >= d.cfg.MaxInsightsPerBucket {
				break
			}
			title := strings.TrimSpace(ins.Title)
			content := strings.TrimSpace(ins.Content)
			if title == "" || content == "" {
				continue
			}

			var validSources []string
			seenSrc := make(map[string]bool)
			scopes := make(map[string]bool)
			for _, sid := range ins.SourceIDs {
				if seenSrc[sid] {
					continue
				}
				if m, ok := byID[sid]; ok {
					seenSrc[sid] = true
					validSources = append(validSources, sid)
					scopes[m.Scope] = true
				}
			}
			if len(validSources) < 2 {
				continue
			}

			scope := "global"
			if len(scopes) == 1 {
				for sc := range scopes {
					scope = sc
				}
			}

			tags := dedupStrings(append([]string{"insight"}, ins.Tags...))

			// Avoid generating insights that duplicate an existing memory in the bucket.
			if d.isNearDuplicateOfAny(ctx, title, content, tags, list) {
				continue
			}

			insightID := fmt.Sprintf("dry-run-insight-%s-%d", bucket, createdCount+1)
			nowISO := now.Format(time.RFC3339)
			var newEntry store.MemoryWithEmbedding
			if !d.cfg.DryRun {
				upRes, created, err := d.store.UpsertMemory(ctx, store.UpsertInput{
					Bucket:        bucket,
					Scope:         scope,
					Title:         title,
					Content:       content,
					Tags:          tags,
					SourceHarness: "holt-distill",
				})
				if err != nil {
					return nil, fmt.Errorf("insert insight memory: %w", err)
				}
				if !created {
					// Passive dedup matched an existing memory; skip reporting as new insight.
					continue
				}
				insightID = upRes.ID
				newEntry = store.MemoryWithEmbedding{
					Memory: store.Memory{
						ID:              upRes.ID,
						Bucket:          upRes.Bucket,
						Scope:           upRes.Scope,
						Title:           upRes.Title,
						Content:         upRes.Content,
						Tags:            upRes.Tags,
						SourceHarness:   upRes.SourceHarness,
						OccurrenceCount: upRes.OccurrenceCount,
						AccessCount:     0,
						CreatedAt:       upRes.CreatedAt,
						UpdatedAt:       upRes.UpdatedAt,
					},
				}
			} else {
				newEntry = store.MemoryWithEmbedding{
					Memory: store.Memory{
						ID:              insightID,
						Bucket:          bucket,
						Scope:           scope,
						Title:           title,
						Content:         content,
						Tags:            tags,
						SourceHarness:   "holt-distill",
						OccurrenceCount: 1,
						AccessCount:     0,
						CreatedAt:       nowISO,
						UpdatedAt:       nowISO,
					},
				}
			}

			createdCount++
			result = append(result, newEntry)
			sum.InsightsCreated = append(sum.InsightsCreated, InsightAction{
				ID:        insightID,
				Bucket:    bucket,
				Scope:     scope,
				Title:     title,
				SourceIDs: validSources,
			})
		}
	}

	return result, nil
}

func (d *Distiller) isNearDuplicateOfAny(
	ctx context.Context,
	title, content string,
	tags []string,
	existing []store.MemoryWithEmbedding,
) bool {
	embedder := d.store.Embedder()
	if embedder == nil {
		return false
	}
	text := title + "\n\n" + content
	if len(tags) > 0 {
		text += "\n\n" + strings.Join(tags, " ")
	}
	vec, err := embedder.Embed(ctx, text)
	if err != nil || len(vec) == 0 {
		return false
	}
	norm := vector.Norm(vec)
	if norm <= 0 {
		return false
	}
	for _, m := range existing {
		mNorm := vector.Norm(m.Embedding)
		if mNorm <= 0 {
			continue
		}
		if vector.CosineSimilarityWithNorms(vec, norm, m.Embedding, mNorm) > d.cfg.DedupThreshold {
			return true
		}
	}
	return false
}

func (d *Distiller) decayStaleMemories(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	staleCutoff := now.Add(-time.Duration(d.cfg.StaleDays) * 24 * time.Hour)
	out := make([]store.MemoryWithEmbedding, len(memories))
	copy(out, memories)

	for i := range out {
		m := &out[i]
		if m.IsProtectedAt(now) {
			continue
		}
		if m.AccessCount <= 0 {
			continue
		}
		lastAct := memoryLastActivity(m.Memory, now)
		if !lastAct.Before(staleCutoff) {
			continue
		}

		newCount := int(math.Floor(float64(m.AccessCount) * d.cfg.DecayFactor))
		if newCount >= m.AccessCount {
			continue
		}

		oldCount := m.AccessCount
		daysStale := math.Round(now.Sub(lastAct).Hours()/24.0*10) / 10
		if !d.cfg.DryRun {
			if err := d.store.UpdateMemoryAccessCount(ctx, m.ID, newCount); err != nil {
				return nil, fmt.Errorf("decay access_count for %s: %w", m.ID, err)
			}
		}
		m.AccessCount = newCount
		sum.Decayed = append(sum.Decayed, DecayAction{
			ID:              m.ID,
			Title:           m.Title,
			OldAccessCount:  oldCount,
			NewAccessCount:  newCount,
			DaysSinceAccess: daysStale,
		})
	}
	return out, nil
}

func (d *Distiller) pruneLowRelevance(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) ([]store.MemoryWithEmbedding, error) {
	if d.cfg.PruneThreshold <= 0 {
		return memories, nil
	}
	surviving := make([]store.MemoryWithEmbedding, 0, len(memories))
	for _, m := range memories {
		if m.IsProtectedAt(now) {
			continue
		}
		score := RelevanceScore(m.Memory, now, d.cfg.StaleDays)
		if score >= d.cfg.PruneThreshold {
			surviving = append(surviving, m)
			continue
		}
		if !d.cfg.DryRun {
			if _, err := d.store.DeleteMemory(ctx, m.ID); err != nil {
				return nil, fmt.Errorf("prune memory %s: %w", m.ID, err)
			}
		}
		sum.Pruned = append(sum.Pruned, PruneAction{
			ID:             m.ID,
			Title:          m.Title,
			Bucket:         m.Bucket,
			Scope:          m.Scope,
			RelevanceScore: score,
		})
	}
	return surviving, nil
}

func (d *Distiller) archiveInactive(
	ctx context.Context,
	memories []store.MemoryWithEmbedding,
	now time.Time,
	sum *Summary,
) error {
	if d.cfg.ArchiveInactiveDays < 0 {
		return nil
	}
	inactiveDays := d.cfg.ArchiveInactiveDays
	if inactiveDays == 0 {
		inactiveDays = store.DefaultArchiveInactiveDays
	}

	if d.cfg.DryRun {
		nowISO := now.UTC().Format(time.RFC3339)
		cutoff := now.UTC().Add(-time.Duration(inactiveDays) * 24 * time.Hour).Format(time.RFC3339)
		archived := make([]string, 0)
		for _, m := range memories {
			if m.ArchivedAt != nil && strings.TrimSpace(*m.ArchivedAt) != "" {
				continue
			}
			if m.InvalidAt != nil && strings.TrimSpace(*m.InvalidAt) != "" && *m.InvalidAt <= nowISO {
				continue
			}
			lastAct := ""
			if m.LastAccessedAt != nil && strings.TrimSpace(*m.LastAccessedAt) != "" {
				lastAct = strings.TrimSpace(*m.LastAccessedAt)
			} else if strings.TrimSpace(m.UpdatedAt) != "" {
				lastAct = strings.TrimSpace(m.UpdatedAt)
			} else {
				lastAct = strings.TrimSpace(m.CreatedAt)
			}
			if lastAct != "" && lastAct <= cutoff {
				archived = append(archived, m.ID)
			}
		}
		sort.Strings(archived)
		sum.Archived = archived
		return nil
	}

	res, err := d.store.ArchiveInactiveAt(ctx, inactiveDays, now, d.cfg.Bucket)
	if err != nil {
		return fmt.Errorf("archive inactive memories: %w", err)
	}
	sum.Archived = res.ArchivedIDs
	return nil
}

func pickNewestMemory(items []store.MemoryWithEmbedding) store.MemoryWithEmbedding {
	best := items[0]
	for _, m := range items[1:] {
		if m.UpdatedAt > best.UpdatedAt || (m.UpdatedAt == best.UpdatedAt && m.ID < best.ID) {
			best = m
		}
	}
	return best
}

func combineClusterStats(cluster []store.MemoryWithEmbedding) (int, int, *string) {
	var (
		totalOcc  int
		totalAcc  int
		latestAcc *string
	)
	for _, m := range cluster {
		totalOcc += m.OccurrenceCount
		totalAcc += m.AccessCount
		if m.LastAccessedAt != nil && *m.LastAccessedAt != "" {
			if latestAcc == nil || *m.LastAccessedAt > *latestAcc {
				val := *m.LastAccessedAt
				latestAcc = &val
			}
		}
	}
	if totalOcc < 1 {
		totalOcc = 1
	}
	return totalOcc, totalAcc, latestAcc
}

func collectClusterTags(cluster []store.MemoryWithEmbedding) []string {
	var all []string
	for _, m := range cluster {
		all = append(all, m.Tags...)
	}
	return dedupStrings(all)
}

func dedupStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func filterMutableMemories(memories []store.MemoryWithEmbedding, now time.Time) []store.MemoryWithEmbedding {
	out := make([]store.MemoryWithEmbedding, 0, len(memories))
	for _, m := range memories {
		if m.IsProtectedAt(now) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func groupByScope(memories []store.MemoryWithEmbedding) map[scopeKey][]store.MemoryWithEmbedding {
	groups := make(map[scopeKey][]store.MemoryWithEmbedding)
	for _, m := range memories {
		k := scopeKey{bucket: m.Bucket, scope: m.Scope}
		groups[k] = append(groups[k], m)
	}
	return groups
}

func sortedScopeKeys(groups map[scopeKey][]store.MemoryWithEmbedding) []scopeKey {
	keys := make([]scopeKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].bucket != keys[j].bucket {
			return keys[i].bucket < keys[j].bucket
		}
		return keys[i].scope < keys[j].scope
	})
	return keys
}

func applyWorkingUpdates(
	memories []store.MemoryWithEmbedding,
	updated map[string]store.MemoryWithEmbedding,
	removed map[string]bool,
) []store.MemoryWithEmbedding {
	out := make([]store.MemoryWithEmbedding, 0, len(memories))
	for _, m := range memories {
		if removed != nil && removed[m.ID] {
			continue
		}
		if u, ok := updated[m.ID]; ok {
			out = append(out, u)
		} else {
			out = append(out, m)
		}
	}
	return out
}
