package sitegen

import (
	"encoding/json"
	"encoding/xml"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	indexableRoutes = []struct {
		route        string
		file         string
		expectedType string
		needsCrumbs  bool
		isTechPage   bool
	}{
		{route: "/", file: "index.html", expectedType: "WebSite", needsCrumbs: false, isTechPage: false},
		{route: "/docs/", file: "docs/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/docs/migrate-from-mem0/", file: "docs/migrate-from-mem0/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/docs/migrate-from-markdown/", file: "docs/migrate-from-markdown/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/compare/", file: "compare/index.html", expectedType: "WebPage", needsCrumbs: true, isTechPage: true},
		{route: "/compare/holt-vs-mem0/", file: "compare/holt-vs-mem0/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/compare/holt-vs-zep/", file: "compare/holt-vs-zep/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/compare/holt-vs-markdown/", file: "compare/holt-vs-markdown/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
		{route: "/benchmarks/", file: "benchmarks/index.html", expectedType: "TechArticle", needsCrumbs: true, isTechPage: true},
	}

	reTitle      = regexp.MustCompile(`(?s)<title>(.*?)</title>`)
	reMetaDesc   = regexp.MustCompile(`<meta\s+name="description"\s+content="([^"]+)"`)
	reCanonical  = regexp.MustCompile(`<link\s+rel="canonical"\s+href="([^"]+)"`)
	reOGImage    = regexp.MustCompile(`<meta\s+property="og:image"\s+content="([^"]+)"`)
	reTwitterImg = regexp.MustCompile(`<meta\s+name="twitter:image"\s+content="([^"]+)"`)
	reJSONLD     = regexp.MustCompile(`(?s)<script\s+type="application/ld\+json">\s*(.*?)\s*</script>`)
	reHref       = regexp.MustCompile(`href="([^"]+)"`)
	reID         = regexp.MustCompile(`id="([^"]+)"`)
	rePrivSuffix = regexp.MustCompile(`(?i)\b[a-z0-9-]+\.(local|internal|lan)\b`)
)

func buildTestSite(t *testing.T) (string, *Result) {
	t.Helper()
	outDir := t.TempDir()
	res, err := Build(Options{
		OutDir:  outDir,
		BaseURL: DefaultBaseURL,
		LastMod: "2026-12-30",
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	return outDir, res
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestBuildGeneratesAllRequiredFiles(t *testing.T) {
	outDir, _ := buildTestSite(t)

	expectedFiles := []string{
		"index.html",
		"docs/index.html",
		"docs/migrate-from-mem0/index.html",
		"docs/migrate-from-markdown/index.html",
		"compare/index.html",
		"compare/holt-vs-mem0/index.html",
		"compare/holt-vs-zep/index.html",
		"compare/holt-vs-markdown/index.html",
		"benchmarks/index.html",
		"404.html",
		"robots.txt",
		"sitemap.xml",
		"_headers",
		"favicon.svg",
	}

	if len(indexableRoutes) < 5 {
		t.Fatalf("expected at least 5 indexable pages, got %d", len(indexableRoutes))
	}

	for _, rel := range expectedFiles {
		full := filepath.Join(outDir, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			t.Errorf("missing expected output file %s: %v", rel, err)
			continue
		}
		if info.Size() == 0 {
			t.Errorf("output file %s is empty", rel)
		}
	}
}

func TestSEOMetadataCanonicalAndJSONLD(t *testing.T) {
	outDir, _ := buildTestSite(t)

	for _, tc := range indexableRoutes {
		t.Run(tc.route, func(t *testing.T) {
			html := readFileString(t, filepath.Join(outDir, filepath.FromSlash(tc.file)))

			titleMatch := reTitle.FindStringSubmatch(html)
			if len(titleMatch) < 2 || strings.TrimSpace(titleMatch[1]) == "" {
				t.Errorf("%s: missing or empty <title>", tc.file)
			}

			descMatch := reMetaDesc.FindStringSubmatch(html)
			if len(descMatch) < 2 || strings.TrimSpace(descMatch[1]) == "" {
				t.Errorf("%s: missing or empty meta description", tc.file)
			}

			wantCanonical := DefaultBaseURL + tc.route
			canonMatch := reCanonical.FindStringSubmatch(html)
			if len(canonMatch) < 2 || canonMatch[1] != wantCanonical {
				t.Errorf("%s: canonical = %v, want %q", tc.file, canonMatch, wantCanonical)
			}

			for _, og := range []string{
				`property="og:site_name"`,
				`property="og:type"`,
				`property="og:title"`,
				`property="og:description"`,
				`property="og:url" content="` + wantCanonical + `"`,
			} {
				if !strings.Contains(html, og) {
					t.Errorf("%s: missing Open Graph tag %s", tc.file, og)
				}
			}

			// Verify zero external stylesheet, script, or font requests.
			for _, forbidden := range []string{`rel="stylesheet"`, `<script src=`, `fonts.googleapis.com`} {
				if strings.Contains(html, forbidden) {
					t.Errorf("%s: unexpected external asset reference %q", tc.file, forbidden)
				}
			}

			// Validate JSON-LD payload and required @graph types.
			ldMatch := reJSONLD.FindStringSubmatch(html)
			if len(ldMatch) < 2 {
				t.Fatalf("%s: missing JSON-LD script block", tc.file)
			}
			var doc struct {
				Context string                   `json:"@context"`
				Graph   []map[string]interface{} `json:"@graph"`
			}
			if err := json.Unmarshal([]byte(ldMatch[1]), &doc); err != nil {
				t.Fatalf("%s: invalid JSON-LD: %v", tc.file, err)
			}
			if doc.Context != "https://schema.org" {
				t.Errorf("%s: JSON-LD @context = %q, want https://schema.org", tc.file, doc.Context)
			}

			types := make(map[string]map[string]interface{}, len(doc.Graph))
			for _, node := range doc.Graph {
				if typ, ok := node["@type"].(string); ok {
					types[typ] = node
				}
			}

			swNode, ok := types["SoftwareApplication"]
			if !ok {
				t.Errorf("%s: JSON-LD @graph missing SoftwareApplication", tc.file)
			} else if offers, ok := swNode["offers"].([]interface{}); !ok || len(offers) < 4 {
				t.Errorf("%s: SoftwareApplication offers missing expected MIT and Holt Cloud plans", tc.file)
			}

			if _, ok := types["FAQPage"]; !ok {
				t.Errorf("%s: JSON-LD @graph missing FAQPage", tc.file)
			}
			if _, ok := types[tc.expectedType]; !ok {
				t.Errorf("%s: JSON-LD @graph missing %s", tc.file, tc.expectedType)
			}
			if tc.needsCrumbs {
				if _, ok := types["BreadcrumbList"]; !ok {
					t.Errorf("%s: JSON-LD @graph missing BreadcrumbList", tc.file)
				}
			}
		})
	}

	// Verify 404.html is noindex and links to core routes.
	notFound := readFileString(t, filepath.Join(outDir, "404.html"))
	if !strings.Contains(notFound, `<meta name="robots" content="noindex, nofollow">`) {
		t.Errorf("404.html missing noindex, nofollow meta tag")
	}
	for _, href := range []string{`href="/"`, `href="/docs/"`, `href="/compare/"`, `href="/benchmarks/"`} {
		if !strings.Contains(notFound, href) {
			t.Errorf("404.html missing link %s", href)
		}
	}
}

func TestTechnicalPagesLinkToInstallAndCloudSignup(t *testing.T) {
	outDir, _ := buildTestSite(t)

	for _, tc := range indexableRoutes {
		html := readFileString(t, filepath.Join(outDir, filepath.FromSlash(tc.file)))
		if !strings.Contains(html, `href="/docs/#install"`) {
			t.Errorf("%s: missing link to /docs/#install", tc.file)
		}
		if !strings.Contains(html, `href="`+CloudSignupURL+`"`) {
			t.Errorf("%s: missing link to %s", tc.file, CloudSignupURL)
		}
	}

	homeHTML := readFileString(t, filepath.Join(outDir, "index.html"))
	for _, required := range []string{`href="/docs/"`, `href="/compare/"`, `href="/benchmarks/"`} {
		if !strings.Contains(homeHTML, required) {
			t.Errorf("index.html missing link %s", required)
		}
	}
}

func TestSitemapRobotsAndHeaders(t *testing.T) {
	outDir, _ := buildTestSite(t)

	sitemapRaw := readFileString(t, filepath.Join(outDir, "sitemap.xml"))
	var parsed xmlURLSet
	if err := xml.Unmarshal([]byte(sitemapRaw), &parsed); err != nil {
		t.Fatalf("sitemap.xml XML parse failed: %v", err)
	}

	seen := make(map[string]bool, len(parsed.URLs))
	for _, u := range parsed.URLs {
		if strings.Contains(u.Loc, "404.html") {
			t.Errorf("sitemap.xml must not include 404.html, found %q", u.Loc)
		}
		if u.LastMod == "" || u.ChangeFreq == "" || u.Priority == "" {
			t.Errorf("sitemap entry %q missing lastmod, changefreq, or priority", u.Loc)
		}
		seen[u.Loc] = true
	}

	if len(parsed.URLs) != len(indexableRoutes) {
		t.Errorf("sitemap.xml has %d entries, want %d", len(parsed.URLs), len(indexableRoutes))
	}
	for _, tc := range indexableRoutes {
		want := DefaultBaseURL + tc.route
		if !seen[want] {
			t.Errorf("sitemap.xml missing canonical URL %q", want)
		}
	}

	robotsRaw := readFileString(t, filepath.Join(outDir, "robots.txt"))
	wantSitemapLine := "Sitemap: " + DefaultBaseURL + "/sitemap.xml"
	if !strings.Contains(robotsRaw, wantSitemapLine) {
		t.Errorf("robots.txt missing %q", wantSitemapLine)
	}

	headersRaw := readFileString(t, filepath.Join(outDir, "_headers"))
	for _, header := range []string{
		"Strict-Transport-Security:",
		"X-Content-Type-Options: nosniff",
		"X-Frame-Options: DENY",
		"Referrer-Policy:",
		"Permissions-Policy:",
		"Content-Security-Policy:",
		"/favicon.svg",
		"Cache-Control:",
	} {
		if !strings.Contains(headersRaw, header) {
			t.Errorf("_headers missing %q", header)
		}
	}
}

func TestZeroBrokenInternalLinks(t *testing.T) {
	outDir, _ := buildTestSite(t)

	// Load all HTML files and index their id="..." attributes.
	htmlFiles := make(map[string]string)
	fileIDs := make(map[string]map[string]bool)

	err := filepath.Walk(outDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || filepath.Ext(path) != ".html" {
			return nil
		}
		rel, err := filepath.Rel(outDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		content := readFileString(t, path)
		htmlFiles[rel] = content

		ids := make(map[string]bool)
		for _, m := range reID.FindAllStringSubmatch(content, -1) {
			ids[m[1]] = true
		}
		fileIDs[rel] = ids
		return nil
	})
	if err != nil {
		t.Fatalf("walk output dir: %v", err)
	}

	for rel, content := range htmlFiles {
		matches := reHref.FindAllStringSubmatch(content, -1)
		for _, m := range matches {
			href := m[1]
			if strings.HasPrefix(href, "https://") || strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "mailto:") {
				continue
			}

			var targetRel string
			var anchor string

			if strings.HasPrefix(href, "#") {
				targetRel = rel
				anchor = strings.TrimPrefix(href, "#")
			} else if strings.HasPrefix(href, "/") {
				pathPart := href
				if idx := strings.IndexByte(href, '#'); idx >= 0 {
					pathPart = href[:idx]
					anchor = href[idx+1:]
				}
				switch {
				case pathPart == "/":
					targetRel = "index.html"
				case strings.HasSuffix(pathPart, "/"):
					targetRel = strings.TrimPrefix(pathPart, "/") + "index.html"
				default:
					targetRel = strings.TrimPrefix(pathPart, "/")
				}
			} else {
				t.Errorf("%s: unexpected relative non-root href %q", rel, href)
				continue
			}

			targetPath := filepath.Join(outDir, filepath.FromSlash(targetRel))
			if _, statErr := os.Stat(targetPath); statErr != nil {
				t.Errorf("%s: broken internal link %q (missing %s)", rel, href, targetRel)
				continue
			}
			if anchor != "" {
				ids, ok := fileIDs[targetRel]
				if !ok || !ids[anchor] {
					t.Errorf("%s: broken anchor link %q (missing id=%q in %s)", rel, href, anchor, targetRel)
				}
			}
		}
	}
}

func TestContentHygieneAcrossAllGeneratedFiles(t *testing.T) {
	outDir, _ := buildTestSite(t)

	bannedBuzzwords := []string{
		"lev" + "erage",
		"facil" + "itate",
		"un" + "pack",
		"syn" + "ergy",
		"ele" + "vate",
		"re" + "imagine",
		"seam" + "less",
		"em" + "power",
		"game-" + "changer",
		"del" + "ve",
	}
	buzzwordRegexes := make([]*regexp.Regexp, 0, len(bannedBuzzwords))
	for _, word := range bannedBuzzwords {
		buzzwordRegexes = append(buzzwordRegexes, regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(word)+`\b`))
	}

	emDashEntity := "&" + "mdash;"
	emDashNumeric := "&#" + "8212;"

	err := filepath.Walk(outDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".png" || ext == ".webp" {
			return nil
		}
		rel, err := filepath.Rel(outDir, path)
		if err != nil {
			return err
		}
		content := readFileString(t, path)

		if strings.ContainsRune(content, '\u2014') || strings.Contains(content, emDashEntity) || strings.Contains(content, emDashNumeric) {
			t.Errorf("%s: contains forbidden em-dash", rel)
		}

		for _, r := range content {
			if isEmojiRune(r) {
				t.Errorf("%s: contains forbidden emoji rune U+%04X", rel, r)
				break
			}
		}

		for i, re := range buzzwordRegexes {
			if re.FindStringIndex(content) != nil {
				t.Errorf("%s: contains banned buzzword %q", rel, bannedBuzzwords[i])
			}
		}

		if match := rePrivSuffix.FindString(content); match != "" {
			t.Errorf("%s: contains private hostname suffix %q", rel, match)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk output dir: %v", err)
	}
}

func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F300 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0xFE00 && r <= 0xFE0F:
		return true
	case r == 0x200D:
		return true
	default:
		return false
	}
}

func TestSVGTerminalWalkthroughs(t *testing.T) {
	outDir, _ := buildTestSite(t)

	demos := []string{
		"assets/demos/install-and-write.svg",
		"assets/demos/supersession-and-mcp.svg",
	}

	for _, rel := range demos {
		full := filepath.Join(outDir, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			t.Fatalf("missing SVG walkthrough %s: %v", rel, err)
		}
		if info.Size() == 0 {
			t.Errorf("%s is empty", rel)
		}
		if info.Size() >= 400*1024 {
			t.Errorf("%s size = %d bytes, want < 409600 bytes (400 KB)", rel, info.Size())
		}

		raw := readFileString(t, full)
		if !strings.HasPrefix(strings.TrimSpace(raw), "<svg") {
			t.Errorf("%s does not start with <svg", rel)
		}
		// Verify valid XML.
		var doc any
		if err := xml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Errorf("%s invalid XML: %v", rel, err)
		}
		// Verify light/dark legibility and reduced-motion support.
		for _, token := range []string{
			"#09070E",
			"prefers-color-scheme: light",
			"prefers-reduced-motion: reduce",
		} {
			if !strings.Contains(raw, token) {
				t.Errorf("%s missing %q for light/dark or reduced-motion support", rel, token)
			}
		}
		// Verify zero script tags or external stylesheet/image references.
		for _, forbidden := range []string{"<script", "xlink:href=\"http", "href=\"http", "@import"} {
			if strings.Contains(strings.ToLower(raw), forbidden) {
				t.Errorf("%s contains forbidden external/script token %q", rel, forbidden)
			}
		}
		// Verify neutral sample data (no private hostnames).
		lower := strings.ToLower(raw)
		for _, suffix := range []string{".local", ".internal", ".lan", "10.0.", "192.168."} {
			if strings.Contains(lower, suffix) {
				t.Errorf("%s contains private network/hostname token %q", rel, suffix)
			}
		}
	}

	// Verify both SVG walkthroughs are embedded on the homepage and docs index.
	for _, pageFile := range []string{"index.html", "docs/index.html"} {
		html := readFileString(t, filepath.Join(outDir, filepath.FromSlash(pageFile)))
		for _, rel := range demos {
			want := `src="/` + rel + `"`
			if !strings.Contains(html, want) {
				t.Errorf("%s missing embedded walkthrough %s", pageFile, want)
			}
		}
	}
}

func TestUniqueOpenGraphAndTwitterCards(t *testing.T) {
	outDir, _ := buildTestSite(t)

	seenOG := make(map[string]string, len(indexableRoutes))
	for _, tc := range indexableRoutes {
		html := readFileString(t, filepath.Join(outDir, filepath.FromSlash(tc.file)))

		if !strings.Contains(html, `<meta name="twitter:card" content="summary_large_image">`) {
			t.Errorf("%s: missing twitter:card=summary_large_image", tc.file)
		}
		if !strings.Contains(html, `<meta property="og:image:width" content="1200">`) ||
			!strings.Contains(html, `<meta property="og:image:height" content="630">`) {
			t.Errorf("%s: missing 1200x630 og:image dimensions", tc.file)
		}

		ogMatch := reOGImage.FindStringSubmatch(html)
		if len(ogMatch) < 2 || ogMatch[1] == "" {
			t.Errorf("%s: missing og:image meta tag", tc.file)
			continue
		}
		ogURL := ogMatch[1]
		if prev, dup := seenOG[ogURL]; dup {
			t.Errorf("%s: duplicate og:image %q already used by %s", tc.file, ogURL, prev)
		}
		seenOG[ogURL] = tc.route

		twMatch := reTwitterImg.FindStringSubmatch(html)
		if len(twMatch) < 2 || twMatch[1] != ogURL {
			t.Errorf("%s: twitter:image = %v, want %q", tc.file, twMatch, ogURL)
		}

		if !strings.HasPrefix(ogURL, DefaultBaseURL+"/") {
			t.Errorf("%s: og:image %q must be self-hosted under %s/", tc.file, ogURL, DefaultBaseURL)
			continue
		}
		relPath := strings.TrimPrefix(ogURL, DefaultBaseURL+"/")
		imgPath := filepath.Join(outDir, filepath.FromSlash(relPath))
		f, err := os.Open(imgPath)
		if err != nil {
			t.Errorf("%s: og:image target %s missing: %v", tc.file, relPath, err)
			continue
		}
		cfg, err := png.DecodeConfig(f)
		_ = f.Close()
		if err != nil {
			t.Errorf("%s: og:image %s is not a valid PNG: %v", tc.file, relPath, err)
			continue
		}
		if cfg.Width != 1200 || cfg.Height != 630 {
			t.Errorf("%s: og:image %s dimensions = %dx%d, want 1200x630", tc.file, relPath, cfg.Width, cfg.Height)
		}
	}
}
