package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/0ttr-hq/holt/internal/sitegen"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("holt-site", flag.ContinueOnError)
	fs.SetOutput(stderr)

	outDir := fs.String("out", sitegen.DefaultOutDir, "Output directory for generated static site files")
	baseURL := fs.String("base-url", sitegen.DefaultBaseURL, "Canonical base URL for links, sitemap, and robots.txt")
	lastMod := fs.String("lastmod", "", "Optional YYYY-MM-DD date for sitemap lastmod and structured data (defaults to UTC today)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	res, err := sitegen.Build(sitegen.Options{
		OutDir:  *outDir,
		BaseURL: *baseURL,
		LastMod: *lastMod,
	})
	if err != nil {
		fmt.Fprintf(stderr, "holt-site: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Generated %d files in %s\n", len(res.Files), res.OutDir)
	return 0
}
