package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/eval"
)

type jsonOutput struct {
	Dataset string        `json:"dataset"`
	Passed  bool          `json:"passed"`
	Reports []eval.Report `json:"reports"`
}

func validateOverride(name string, val float64) error {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Errorf("%s must be a finite number", name)
	}
	if val < 0 {
		return nil
	}
	if val == 0 || val > 1 {
		return fmt.Errorf("%s must be in (0, 1] (or < 0 to use dataset threshold)", name)
	}
	return nil
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("holt-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)

	datasetPath := fs.String("dataset", "", "Path to golden query JSON dataset (empty uses embedded dataset)")
	modeFlag := fs.String("mode", "both", "Search mode to evaluate: both, fts5, or hybrid")
	ollamaURL := fs.String("ollama-url", "", "Optional Ollama /api/embed URL for hybrid mode (empty uses deterministic BenchmarkEmbedder)")
	embedModel := fs.String("embed-model", embed.DefaultEmbedModel, "Ollama embedding model name when --ollama-url is set")
	minMRR := fs.Float64("min-mrr", -1, "Override minimum MRR threshold in (0, 1] (< 0 uses dataset threshold)")
	minRecall5 := fs.Float64("min-recall5", -1, "Override minimum Recall@5 threshold in (0, 1] (< 0 uses dataset threshold)")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON output")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if err := validateOverride("--min-mrr", *minMRR); err != nil {
		fmt.Fprintf(stderr, "holt-eval error: %v\n", err)
		return 2
	}
	if err := validateOverride("--min-recall5", *minRecall5); err != nil {
		fmt.Fprintf(stderr, "holt-eval error: %v\n", err)
		return 2
	}

	modeNorm := strings.ToLower(strings.TrimSpace(*modeFlag))
	var modes []string
	switch modeNorm {
	case "both":
		modes = []string{eval.ModeFTS5Only, eval.ModeHybrid}
	case "fts5", eval.ModeFTS5Only:
		modes = []string{eval.ModeFTS5Only}
	case eval.ModeHybrid:
		modes = []string{eval.ModeHybrid}
	default:
		fmt.Fprintf(stderr, "holt-eval error: --mode must be 'both', 'fts5', or 'hybrid' (got %q)\n", *modeFlag)
		return 2
	}

	var (
		ds  *eval.Dataset
		err error
	)
	if trimmedPath := strings.TrimSpace(*datasetPath); trimmedPath != "" {
		ds, err = eval.LoadDataset(trimmedPath)
	} else {
		ds, err = eval.DefaultDataset()
	}
	if err != nil {
		fmt.Fprintf(stderr, "holt-eval error: load dataset: %v\n", err)
		return 1
	}

	opts := eval.EvalOptions{}
	if *minMRR > 0 {
		opts.MinMRR = *minMRR
	}
	if *minRecall5 > 0 {
		opts.MinRecallAt5 = *minRecall5
	}

	var hybridEmbedder embed.Embedder
	if trimmedURL := strings.TrimSpace(*ollamaURL); trimmedURL != "" {
		hybridEmbedder = embed.NewOllamaEmbedder(trimmedURL, strings.TrimSpace(*embedModel), embed.DefaultEmbedTimeout)
	} else {
		hybridEmbedder = eval.NewBenchmarkEmbedder()
	}

	ctx := context.Background()
	reports := make([]eval.Report, 0, len(modes))
	allPassed := true

	for _, m := range modes {
		var emb embed.Embedder
		if m == eval.ModeHybrid {
			emb = hybridEmbedder
		}
		rep, err := eval.Evaluate(ctx, ds, m, emb, opts)
		if err != nil {
			fmt.Fprintf(stderr, "holt-eval error: evaluate %s: %v\n", m, err)
			return 1
		}
		if !rep.Passed {
			allPassed = false
		}
		reports = append(reports, rep)
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(jsonOutput{
			Dataset: ds.Name,
			Passed:  allPassed,
			Reports: reports,
		}); err != nil {
			fmt.Fprintf(stderr, "holt-eval error: encode json: %v\n", err)
			return 1
		}
	} else {
		for i, rep := range reports {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			fmt.Fprint(stdout, eval.FormatReport(rep))
		}
		if len(reports) == 2 {
			fmt.Fprintf(
				stdout,
				"\nSummary: fts5_only MRR=%.4f Recall@5=%.4f | hybrid MRR=%.4f Recall@5=%.4f | overall=%s\n",
				reports[0].MRR, reports[0].RecallAt5,
				reports[1].MRR, reports[1].RecallAt5,
				passLabel(allPassed),
			)
		}
	}

	if !allPassed {
		return 1
	}
	return 0
}

func passLabel(passed bool) string {
	if passed {
		return "PASS"
	}
	return "FAIL"
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
