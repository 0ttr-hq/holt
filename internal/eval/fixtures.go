// Package eval scores the search engine against fixed fixtures.
package eval

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
)

//go:embed testdata/*.jsonl
var fixtureFS embed.FS

// Memory is one corpus entry.
type Memory struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Content    string   `json:"content"`
	Tags       []string `json:"tags"`
	Bucket     string   `json:"bucket"`
	Scope      string   `json:"scope"`
	OccurredAt string   `json:"occurred_at"`
	Authority  string   `json:"authority"`
}

// Query is one evaluation query with its gold annotations.
type Query struct {
	ID            string   `json:"id"`
	Dimension     string   `json:"dimension"`
	Query         string   `json:"query"`
	GoldIDs       []string `json:"gold_ids"`
	RequiredFacts []string `json:"required_facts"`
	ForbiddenIDs  []string `json:"forbidden_ids"`
	Expect        string   `json:"expect"`
	MaxTokens     int      `json:"max_tokens"`
	NotStaleIDs   []string `json:"not_stale_ids,omitempty"`
	NotConflict   bool     `json:"not_conflict,omitempty"`
}

func readJSONL[T any](name string) ([]T, error) {
	data, err := fixtureFS.ReadFile("testdata/" + name)
	if err != nil {
		return nil, err
	}
	var out []T
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", name, line, err)
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

// LoadCorpus reads the corpus fixture in file order.
func LoadCorpus() ([]Memory, error) { return readJSONL[Memory]("corpus.jsonl") }

// LoadFreshCorpus reads the corpus the fresh query set runs against.
func LoadFreshCorpus() ([]Memory, error) { return readJSONL[Memory]("fresh_corpus.jsonl") }

// LoadFresh reads the independent fresh query set.
func LoadFresh() ([]Query, error) { return readJSONL[Query]("fresh.jsonl") }

// LoadLooseCorpus reads the corpus the loose query set runs against.
func LoadLooseCorpus() ([]Memory, error) { return readJSONL[Memory]("loose_corpus.jsonl") }

// LoadLoose reads the independently written tuning query set.
func LoadLoose() ([]Query, error) { return readJSONL[Query]("loose.jsonl") }

// LoadFieldCorpus reads the corpus the field query set runs against.
func LoadFieldCorpus() ([]Memory, error) { return readJSONL[Memory]("field_corpus.jsonl") }

// LoadField reads the validation query set written after the outdated-statement
// work. Like fresh, it is never tuned on and reported only in aggregate.
func LoadField() ([]Query, error) { return readJSONL[Query]("field.jsonl") }

// LoadDev reads the development query set.
func LoadDev() ([]Query, error) { return readJSONL[Query]("dev.jsonl") }

// LoadHeldout reads the held-out query set.
func LoadHeldout() ([]Query, error) { return readJSONL[Query]("heldout.jsonl") }
