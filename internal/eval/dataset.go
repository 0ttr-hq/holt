package eval

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/0ttr-hq/holt/internal/store"
)

// MinQueryCount is the minimum number of golden queries required in a dataset.
const MinQueryCount = 25

//go:embed testdata/golden_queries.json
var embeddedGoldenDataset []byte

// ModeThresholds defines minimum acceptable retrieval quality metrics for a search mode.
type ModeThresholds struct {
	MinMRR       float64 `json:"min_mrr"`
	MinRecallAt5 float64 `json:"min_recall_at_5"`
}

// Thresholds holds calibrated pass thresholds for each search mode.
type Thresholds struct {
	FTS5Only ModeThresholds `json:"fts5_only"`
	Hybrid   ModeThresholds `json:"hybrid"`
}

// MemorySeed represents a single anonymized memory entry in the benchmark corpus.
type MemorySeed struct {
	ID            string   `json:"id"`
	Bucket        string   `json:"bucket"`
	Scope         string   `json:"scope"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Tags          []string `json:"tags,omitempty"`
	SourceHarness string   `json:"source_harness,omitempty"`
}

// GoldenQuery represents a benchmark query and its expected relevant memory IDs.
type GoldenQuery struct {
	ID          string   `json:"id"`
	Query       string   `json:"query"`
	Bucket      string   `json:"bucket,omitempty"`
	Scope       string   `json:"scope,omitempty"`
	Category    string   `json:"category"`
	ExpectedIDs []string `json:"expected_ids"`
	Notes       string   `json:"notes,omitempty"`
}

// Dataset encapsulates the corpus memories, golden queries, and pass thresholds.
type Dataset struct {
	Name        string        `json:"name"`
	Version     string        `json:"version,omitempty"`
	Description string        `json:"description,omitempty"`
	Thresholds  Thresholds    `json:"thresholds"`
	Memories    []MemorySeed  `json:"memories"`
	Queries     []GoldenQuery `json:"queries"`
}

// DefaultDataset returns the embedded golden query benchmark dataset.
func DefaultDataset() (*Dataset, error) {
	return parseDataset(embeddedGoldenDataset)
}

// LoadDataset loads and validates a benchmark dataset from a JSON file on disk.
func LoadDataset(path string) (*Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %q: %w", path, err)
	}
	return parseDataset(raw)
}

func parseDataset(raw []byte) (*Dataset, error) {
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("decode dataset json: %w", err)
	}
	if err := ds.Validate(); err != nil {
		return nil, err
	}
	return &ds, nil
}

func validThreshold(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= 1
}

// Validate checks dataset structural invariants, ID uniqueness, referential integrity,
// minimum query count, and threshold bounds.
func (d *Dataset) Validate() error {
	if d == nil {
		return errors.New("dataset is nil")
	}
	if len(d.Memories) == 0 {
		return errors.New("dataset must contain at least one memory")
	}
	if len(d.Queries) < MinQueryCount {
		return fmt.Errorf("dataset has %d queries; minimum required is %d", len(d.Queries), MinQueryCount)
	}

	if !validThreshold(d.Thresholds.FTS5Only.MinMRR) {
		return fmt.Errorf("invalid fts5_only.min_mrr %v: must be in (0, 1]", d.Thresholds.FTS5Only.MinMRR)
	}
	if !validThreshold(d.Thresholds.FTS5Only.MinRecallAt5) {
		return fmt.Errorf("invalid fts5_only.min_recall_at_5 %v: must be in (0, 1]", d.Thresholds.FTS5Only.MinRecallAt5)
	}
	if !validThreshold(d.Thresholds.Hybrid.MinMRR) {
		return fmt.Errorf("invalid hybrid.min_mrr %v: must be in (0, 1]", d.Thresholds.Hybrid.MinMRR)
	}
	if !validThreshold(d.Thresholds.Hybrid.MinRecallAt5) {
		return fmt.Errorf("invalid hybrid.min_recall_at_5 %v: must be in (0, 1]", d.Thresholds.Hybrid.MinRecallAt5)
	}

	memoryIDs := make(map[string]struct{}, len(d.Memories))
	for i, m := range d.Memories {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			return fmt.Errorf("memory at index %d has empty id", i)
		}
		if _, dup := memoryIDs[id]; dup {
			return fmt.Errorf("duplicate memory id %q", id)
		}
		memoryIDs[id] = struct{}{}

		if !store.IsValidBucket(strings.TrimSpace(m.Bucket)) {
			return fmt.Errorf("memory %q has invalid bucket %q", id, m.Bucket)
		}
		if strings.TrimSpace(m.Title) == "" {
			return fmt.Errorf("memory %q has empty title", id)
		}
		if strings.TrimSpace(m.Content) == "" {
			return fmt.Errorf("memory %q has empty content", id)
		}
	}

	queryIDs := make(map[string]struct{}, len(d.Queries))
	for i, q := range d.Queries {
		id := strings.TrimSpace(q.ID)
		if id == "" {
			return fmt.Errorf("query at index %d has empty id", i)
		}
		if _, dup := queryIDs[id]; dup {
			return fmt.Errorf("duplicate query id %q", id)
		}
		queryIDs[id] = struct{}{}

		if strings.TrimSpace(q.Query) == "" {
			return fmt.Errorf("query %q has empty query text", id)
		}
		if b := strings.TrimSpace(q.Bucket); b != "" && !store.IsValidBucket(b) {
			return fmt.Errorf("query %q has invalid bucket %q", id, q.Bucket)
		}
		if len(q.ExpectedIDs) == 0 {
			return fmt.Errorf("query %q must specify at least one expected_id", id)
		}
		seenExp := make(map[string]struct{}, len(q.ExpectedIDs))
		for _, expID := range q.ExpectedIDs {
			expClean := strings.TrimSpace(expID)
			if expClean == "" {
				return fmt.Errorf("query %q contains empty expected_id", id)
			}
			if _, ok := memoryIDs[expClean]; !ok {
				return fmt.Errorf("query %q references unknown expected_id %q", id, expClean)
			}
			if _, dup := seenExp[expClean]; dup {
				return fmt.Errorf("query %q contains duplicate expected_id %q", id, expClean)
			}
			seenExp[expClean] = struct{}{}
		}
	}

	return nil
}
