package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunGeneratesSite(t *testing.T) {
	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"-out", outDir, "-base-url", "https://holt.0ttr.com", "-lastmod", "2026-12-30"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run exited with %d, stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Generated") {
		t.Errorf("expected summary in stdout, got %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(outDir, "index.html")); err != nil {
		t.Errorf("expected index.html in output dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "sitemap.xml")); err != nil {
		t.Errorf("expected sitemap.xml in output dir: %v", err)
	}
}

func TestRunInvalidFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"-unknown-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit code 2 on unknown flag, got %d", code)
	}
}
