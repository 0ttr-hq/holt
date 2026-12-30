package sitegen

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the canonical production origin for holt.0ttr.com.
	DefaultBaseURL = "https://holt.0ttr.com"

	// DefaultOutDir is the default build output directory.
	DefaultOutDir = "site/dist"

	// CloudURL is the hosted Holt Cloud root URL.
	CloudURL = "https://holt-cloud.0ttr.com"

	// CloudSignupURL is the hosted Holt Cloud signup URL.
	CloudSignupURL = "https://holt-cloud.0ttr.com/signup"

	// GitHubRepoURL is the public Holt repository URL.
	GitHubRepoURL = "https://github.com/0ttr-hq/holt"

	// HoltVersion is the current documented Holt release version.
	HoltVersion = "1.0.0"
)

// Options configures a static site build.
type Options struct {
	OutDir  string
	BaseURL string
	LastMod string
}

// Result summarizes the generated site output.
type Result struct {
	OutDir string
	Files  []string
}

// FAQItem represents a single question-and-answer pair rendered in both HTML and FAQPage JSON-LD.
type FAQItem struct {
	Question string
	Answer   string
}

// Breadcrumb represents a single step in a page's navigation trail.
type Breadcrumb struct {
	Name string
	Path string
}

// Page describes one generated HTML route.
type Page struct {
	Route       string
	FilePath    string
	Title       string
	Description string
	NavSection  string
	ArticleType string
	ChangeFreq  string
	Priority    string
	NoIndex     bool
	OGImage     string
	OGImageAlt  string
	Breadcrumbs []Breadcrumb
	BodyHTML    string
	FAQs        []FAQItem
}

// CanonicalURL returns the canonical URL for a page relative to baseURL.
func (p Page) CanonicalURL(baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	if p.Route == "/" || p.Route == "" {
		return base + "/"
	}
	if strings.HasPrefix(p.Route, "/") {
		return base + p.Route
	}
	return base + "/" + p.Route
}

// Build renders all HTML routes and static support files into opts.OutDir.
func Build(opts Options) (*Result, error) {
	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		outDir = DefaultOutDir
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	lastMod := strings.TrimSpace(opts.LastMod)
	if lastMod == "" {
		lastMod = time.Now().UTC().Format("2006-01-02")
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir %q: %w", outDir, err)
	}

	pages := allPages()
	written := make([]string, 0, len(pages)+5)

	indexable := make([]Page, 0, len(pages))
	for _, page := range pages {
		htmlDoc, err := renderPage(page, baseURL, lastMod)
		if err != nil {
			return nil, fmt.Errorf("render page %q: %w", page.Route, err)
		}
		target := filepath.Join(outDir, filepath.FromSlash(page.FilePath))
		if err := writeStaticFile(target, []byte(htmlDoc)); err != nil {
			return nil, err
		}
		written = append(written, page.FilePath)
		if !page.NoIndex {
			indexable = append(indexable, page)
		}
	}

	sitemapBytes, err := buildSitemapXML(indexable, baseURL, lastMod)
	if err != nil {
		return nil, fmt.Errorf("build sitemap.xml: %w", err)
	}

	supportFiles := []struct {
		rel  string
		data []byte
	}{
		{rel: "robots.txt", data: []byte(buildRobotsTxt(baseURL))},
		{rel: "sitemap.xml", data: sitemapBytes},
		{rel: "_headers", data: []byte(headersContent)},
		{rel: "favicon.svg", data: []byte(faviconSVG)},
	}

	for _, sf := range supportFiles {
		target := filepath.Join(outDir, filepath.FromSlash(sf.rel))
		if err := writeStaticFile(target, sf.data); err != nil {
			return nil, err
		}
		written = append(written, sf.rel)
	}

	err = fs.WalkDir(embeddedStatic, "static", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "static/")
		data, readErr := embeddedStatic.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read embedded %q: %w", path, readErr)
		}
		target := filepath.Join(outDir, filepath.FromSlash(rel))
		if writeErr := writeStaticFile(target, data); writeErr != nil {
			return writeErr
		}
		written = append(written, rel)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("copy embedded static assets: %w", err)
	}

	return &Result{
		OutDir: outDir,
		Files:  written,
	}, nil
}

func allPages() []Page {
	return []Page{
		homePage(),
		docsPage(),
		migrateFromMem0Page(),
		migrateFromMarkdownPage(),
		comparePage(),
		compareMem0Page(),
		compareZepPage(),
		compareMarkdownPage(),
		benchmarksPage(),
		notFoundPage(),
	}
}

func writeStaticFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %q: %w", path, err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	return nil
}
