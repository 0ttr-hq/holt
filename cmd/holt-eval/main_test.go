package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRunBothModesDefault(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d; stderr=%q; stdout=%q", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "[fts5_only] (PASS)") {
		t.Errorf("expected fts5_only PASS report, got:\n%s", out)
	}
	if !strings.Contains(out, "[hybrid] (PASS)") {
		t.Errorf("expected hybrid PASS report, got:\n%s", out)
	}
	if !strings.Contains(out, "MRR:") || !strings.Contains(out, "Recall@5:") {
		t.Errorf("expected MRR and Recall@5 lines in output, got:\n%s", out)
	}
}

func TestRunJSONOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--mode", "hybrid", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d; stderr=%q", code, stderr.String())
	}

	var parsed jsonOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid json output: %v\nraw:\n%s", err, stdout.String())
	}
	if !parsed.Passed {
		t.Fatalf("expected Passed=true")
	}
	if len(parsed.Reports) != 1 || parsed.Reports[0].Mode != "hybrid" {
		t.Fatalf("expected 1 hybrid report, got %+v", parsed.Reports)
	}
}

func TestRunThresholdFailureExits1(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--mode", "fts5", "--min-mrr", "0.9999"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit code 1 on threshold failure, got %d; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "[fts5_only] (FAIL)") {
		t.Errorf("expected FAIL status in output, got:\n%s", stdout.String())
	}
}

func TestRunInvalidFlagsExit2(t *testing.T) {
	cases := [][]string{
		{"--mode", "invalid"},
		{"--min-mrr", "1.5"},
		{"--min-recall5", "0"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := run(args, &stdout, &stderr)
		if code != 2 {
			t.Errorf("args %v: expected exit code 2, got %d (stderr=%q)", args, code, stderr.String())
		}
	}
}
