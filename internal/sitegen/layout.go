package sitegen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"strings"
)

type templateData struct {
	Title        string
	Description  string
	CanonicalURL string
	NoIndex      bool
	OGType       string
	OGImageURL   string
	OGImageAlt   string
	NavSection   string
	Breadcrumbs  []Breadcrumb
	BodyHTML     template.HTML
	FAQs         []FAQItem
	JSONLD       template.JS
	InlineCSS    template.CSS
	CloudURL     string
	CloudSignup  string
	GitHubURL    string
}

var pageTmpl = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<meta name="description" content="{{.Description}}">
{{- if .NoIndex}}
<meta name="robots" content="noindex, nofollow">
{{- else}}
<link rel="canonical" href="{{.CanonicalURL}}">
<meta property="og:site_name" content="Holt">
<meta property="og:type" content="{{.OGType}}">
<meta property="og:title" content="{{.Title}}">
<meta property="og:description" content="{{.Description}}">
<meta property="og:url" content="{{.CanonicalURL}}">
{{- if .OGImageURL}}
<meta property="og:image" content="{{.OGImageURL}}">
<meta property="og:image:type" content="image/png">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="630">
<meta property="og:image:alt" content="{{.OGImageAlt}}">
{{- end}}
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="{{.Title}}">
<meta name="twitter:description" content="{{.Description}}">
{{- if .OGImageURL}}
<meta name="twitter:image" content="{{.OGImageURL}}">
<meta name="twitter:image:alt" content="{{.OGImageAlt}}">
{{- end}}
{{- end}}
<meta name="theme-color" content="#09070E">
<link rel="icon" type="image/svg+xml" href="/favicon.svg">
<style>{{.InlineCSS}}</style>
{{- if .JSONLD}}
<script type="application/ld+json">
{{.JSONLD}}
</script>
{{- end}}
</head>
<body>
<a class="skip-link" href="#main">Skip to main content</a>
<header class="site-header">
  <div class="container header-inner">
    <a class="brand" href="/" aria-label="Holt home">
      <img src="/favicon.svg" alt="" width="28" height="28" class="brand-mark">
      <span class="brand-name">HOLT</span>
      <span class="brand-badge">by 0ttr</span>
    </a>
    <nav class="top-nav" aria-label="Primary">
      <a href="/"{{if eq .NavSection "home"}} aria-current="page"{{end}}>Home</a>
      <a href="/docs/"{{if eq .NavSection "docs"}} aria-current="page"{{end}}>Docs</a>
      <a href="/compare/"{{if eq .NavSection "compare"}} aria-current="page"{{end}}>Compare</a>
      <a href="/benchmarks/"{{if eq .NavSection "benchmarks"}} aria-current="page"{{end}}>Benchmarks</a>
      <a href="{{.CloudURL}}">Holt Cloud</a>
      <a href="{{.GitHubURL}}">GitHub</a>
    </nav>
  </div>
</header>
<main id="main" class="container main-content">
{{- if .Breadcrumbs}}
  <nav class="breadcrumbs" aria-label="Breadcrumb">
    <ol>
      {{- range $i, $crumb := .Breadcrumbs}}
      <li>
        {{- if $crumb.Path}}
        <a href="{{$crumb.Path}}">{{$crumb.Name}}</a>
        {{- else}}
        <span aria-current="page">{{$crumb.Name}}</span>
        {{- end}}
      </li>
      {{- end}}
    </ol>
  </nav>
{{- end}}
{{.BodyHTML}}
{{- if .FAQs}}
  <section id="faq" class="section">
    <h2>Frequently asked questions</h2>
    <div class="faq-list">
      {{- range .FAQs}}
      <article class="faq-item">
        <h3>{{.Question}}</h3>
        <p>{{.Answer}}</p>
      </article>
      {{- end}}
    </div>
  </section>
{{- end}}
</main>
<footer class="site-footer">
  <div class="container footer-inner">
    <p class="footer-note">Holt is an open-source agent memory engine by <a href="https://0ttr.com">0ttr</a>. MIT licensed.</p>
    <nav class="footer-nav" aria-label="Footer">
      <a href="https://0ttr.com">0ttr</a>
      <a href="/docs/">Docs</a>
      <a href="/compare/">Compare</a>
      <a href="/benchmarks/">Benchmarks</a>
      <a href="{{.CloudURL}}">Holt Cloud</a>
      <a href="{{.GitHubURL}}">GitHub</a>
      <a href="{{.GitHubURL}}/blob/main/LICENSE">License</a>
      <a href="{{.GitHubURL}}/issues">Contact</a>
    </nav>
  </div>
</footer>
</body>
</html>
`))

func renderPage(p Page, baseURL, lastMod string) (string, error) {
	canonical := ""
	if !p.NoIndex {
		canonical = p.CanonicalURL(baseURL)
	}

	ogType := "website"
	if p.ArticleType == "TechArticle" {
		ogType = "article"
	}

	var jsonLD string
	if !p.NoIndex {
		raw, err := buildJSONLD(p, baseURL, lastMod)
		if err != nil {
			return "", fmt.Errorf("marshal json-ld: %w", err)
		}
		jsonLD = string(raw)
	}

	ogImageURL := ""
	if p.OGImage != "" {
		base := strings.TrimRight(baseURL, "/")
		if strings.HasPrefix(p.OGImage, "/") {
			ogImageURL = base + p.OGImage
		} else {
			ogImageURL = base + "/" + p.OGImage
		}
	}
	ogImageAlt := p.OGImageAlt
	if ogImageAlt == "" {
		ogImageAlt = p.Title
	}

	data := templateData{
		Title:        p.Title,
		Description:  p.Description,
		CanonicalURL: canonical,
		NoIndex:      p.NoIndex,
		OGType:       ogType,
		OGImageURL:   ogImageURL,
		OGImageAlt:   ogImageAlt,
		NavSection:   p.NavSection,
		Breadcrumbs:  p.Breadcrumbs,
		BodyHTML:     template.HTML(p.BodyHTML),
		FAQs:         p.FAQs,
		JSONLD:       template.JS(jsonLD),
		InlineCSS:    template.CSS(siteCSS),
		CloudURL:     CloudURL,
		CloudSignup:  CloudSignupURL,
		GitHubURL:    GitHubRepoURL,
	}

	var buf bytes.Buffer
	if err := pageTmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func buildJSONLD(p Page, baseURL, lastMod string) ([]byte, error) {
	base := strings.TrimRight(baseURL, "/")
	canonical := p.CanonicalURL(base)
	softwareID := base + "/#software"

	graph := make([]any, 0, 5)

	softwareApp := map[string]any{
		"@type":               "SoftwareApplication",
		"@id":                 softwareID,
		"name":                "Holt",
		"alternateName":       "Holt by 0ttr",
		"applicationCategory": "DeveloperApplication",
		"operatingSystem":     "Linux, macOS, Windows",
		"softwareVersion":     HoltVersion,
		"license":             "https://opensource.org/licenses/MIT",
		"url":                 base + "/",
		"codeRepository":      GitHubRepoURL,
		"description":         "Single static Go binary for durable AI agent memory using pure-Go SQLite FTS5 full-text search, optional Ollama vector embeddings, two-phase recall, and a built-in MCP stdio server.",
		"author": map[string]any{
			"@type": "Organization",
			"name":  "0ttr",
			"url":   "https://0ttr.com",
		},
		"offers": []map[string]any{
			{
				"@type":         "Offer",
				"name":          "Holt Self-Hosted (MIT Open Source)",
				"price":         "0",
				"priceCurrency": "USD",
				"url":           GitHubRepoURL,
			},
			{
				"@type":         "Offer",
				"name":          "Holt Cloud Free",
				"price":         "0",
				"priceCurrency": "USD",
				"url":           CloudSignupURL,
			},
			{
				"@type":         "Offer",
				"name":          "Holt Cloud Pro",
				"price":         "5",
				"priceCurrency": "USD",
				"url":           CloudSignupURL,
			},
			{
				"@type":         "Offer",
				"name":          "Holt Cloud Team",
				"price":         "25",
				"priceCurrency": "USD",
				"url":           CloudSignupURL,
			},
		},
	}
	graph = append(graph, softwareApp)

	switch p.ArticleType {
	case "WebSite":
		graph = append(graph, map[string]any{
			"@type":       "WebSite",
			"@id":         base + "/#website",
			"name":        "Holt",
			"url":         base + "/",
			"description": p.Description,
			"publisher": map[string]any{
				"@type": "Organization",
				"name":  "0ttr",
				"url":   "https://0ttr.com",
			},
		})
	case "WebPage":
		graph = append(graph, map[string]any{
			"@type":        "WebPage",
			"@id":          canonical + "#webpage",
			"url":          canonical,
			"name":         p.Title,
			"description":  p.Description,
			"dateModified": lastMod,
			"about": map[string]any{
				"@id": softwareID,
			},
		})
	case "TechArticle":
		graph = append(graph, map[string]any{
			"@type":            "TechArticle",
			"@id":              canonical + "#article",
			"headline":         p.Title,
			"description":      p.Description,
			"url":              canonical,
			"mainEntityOfPage": canonical,
			"dateModified":     lastMod,
			"author": map[string]any{
				"@type": "Organization",
				"name":  "0ttr",
				"url":   "https://0ttr.com",
			},
			"about": map[string]any{
				"@id": softwareID,
			},
		})
	}

	if len(p.Breadcrumbs) > 0 {
		items := make([]map[string]any, 0, len(p.Breadcrumbs))
		for i, crumb := range p.Breadcrumbs {
			itemURL := canonical
			if crumb.Path != "" {
				if crumb.Path == "/" {
					itemURL = base + "/"
				} else {
					itemURL = base + crumb.Path
				}
			}
			items = append(items, map[string]any{
				"@type":    "ListItem",
				"position": i + 1,
				"name":     crumb.Name,
				"item":     itemURL,
			})
		}
		graph = append(graph, map[string]any{
			"@type":           "BreadcrumbList",
			"@id":             canonical + "#breadcrumb",
			"itemListElement": items,
		})
	}

	if len(p.FAQs) > 0 {
		entities := make([]map[string]any, 0, len(p.FAQs))
		for _, faq := range p.FAQs {
			entities = append(entities, map[string]any{
				"@type": "Question",
				"name":  faq.Question,
				"acceptedAnswer": map[string]any{
					"@type": "Answer",
					"text":  faq.Answer,
				},
			})
		}
		graph = append(graph, map[string]any{
			"@type":      "FAQPage",
			"@id":        canonical + "#faq",
			"mainEntity": entities,
		})
	}

	payload := map[string]any{
		"@context": "https://schema.org",
		"@graph":   graph,
	}
	return json.MarshalIndent(payload, "", "  ")
}

const siteCSS = `
:root {
  --bg: #09070E;
  --surface: #0F0D16;
  --border: #24202E;
  --text: #E8E6ED;
  --muted: #8A8694;
  --cyan: #2DE2E6;
  --cyan-deep: #1BA8AB;
  --coral: #FF3B8D;
  --font-mono: "SF Mono", "Fira Code", "JetBrains Mono", ui-monospace, Menlo, Consolas, monospace;
  --font-sans: Inter, "Helvetica Neue", "Segoe UI", system-ui, -apple-system, sans-serif;
}

*, *::before, *::after {
  box-sizing: border-box;
}

html {
  background: var(--bg);
  color: var(--text);
  font-family: var(--font-sans);
  font-weight: 400;
  line-height: 1.65;
  -webkit-text-size-adjust: 100%;
}

body {
  margin: 0;
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  background: var(--bg);
  color: var(--text);
}

a {
  color: var(--cyan);
  text-decoration: none;
}

a:hover {
  color: var(--cyan-deep);
  text-decoration: underline;
}

:focus-visible {
  outline: 2px solid var(--cyan);
  outline-offset: 2px;
  border-radius: 3px;
}

.skip-link {
  position: absolute;
  left: -9999px;
  top: 0;
  background: var(--cyan);
  color: var(--bg);
  font-family: var(--font-mono);
  font-weight: 700;
  padding: 0.6rem 1rem;
  z-index: 100;
}

.skip-link:focus {
  left: 0.75rem;
  top: 0.75rem;
}

.container {
  width: 100%;
  max-width: 1040px;
  margin: 0 auto;
  padding: 0 1.25rem;
}

.site-header {
  border-bottom: 1px solid var(--border);
  background: var(--bg);
  position: sticky;
  top: 0;
  z-index: 20;
}

.header-inner {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 0.75rem 1.5rem;
  padding-top: 0.9rem;
  padding-bottom: 0.9rem;
}

.brand {
  display: inline-flex;
  align-items: center;
  gap: 0.6rem;
  color: var(--text);
  text-decoration: none;
}

.brand:hover {
  color: var(--cyan);
  text-decoration: none;
}

.brand-mark {
  display: block;
  border-radius: 6px;
}

.brand-name {
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 1rem;
  letter-spacing: 8px;
  color: var(--text);
}

.brand-badge {
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 0.72rem;
  color: var(--coral);
  border: 1px solid var(--border);
  background: var(--surface);
  padding: 0.15rem 0.45rem;
  border-radius: 4px;
}

.top-nav {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.35rem 1.15rem;
  font-family: var(--font-mono);
  font-size: 0.88rem;
}

.top-nav a {
  color: var(--muted);
  padding: 0.2rem 0;
}

.top-nav a:hover,
.top-nav a[aria-current="page"] {
  color: var(--cyan);
  text-decoration: none;
}

.top-nav a[aria-current="page"] {
  border-bottom: 2px solid var(--cyan);
}

.main-content {
  flex: 1 0 auto;
  padding-top: 2.25rem;
  padding-bottom: 4rem;
}

.breadcrumbs {
  margin-bottom: 1.5rem;
  font-family: var(--font-mono);
  font-size: 0.82rem;
  color: var(--muted);
}

.breadcrumbs ol {
  list-style: none;
  display: flex;
  flex-wrap: wrap;
  gap: 0.45rem;
  margin: 0;
  padding: 0;
}

.breadcrumbs li + li::before {
  content: "/";
  margin-right: 0.45rem;
  color: var(--border);
}

.breadcrumbs a {
  color: var(--muted);
}

.breadcrumbs a:hover {
  color: var(--cyan);
}

h1, h2, h3, h4 {
  font-family: var(--font-mono);
  font-weight: 700;
  color: var(--text);
  line-height: 1.25;
  margin-top: 0;
}

h1 {
  font-size: clamp(1.75rem, 3.4vw, 2.5rem);
  margin-bottom: 1rem;
}

h2 {
  font-size: clamp(1.25rem, 2.2vw, 1.55rem);
  margin-bottom: 0.85rem;
  padding-bottom: 0.4rem;
  border-bottom: 1px solid var(--border);
}

h3 {
  font-size: 1.05rem;
  margin-bottom: 0.55rem;
}

p {
  margin-top: 0;
  margin-bottom: 1rem;
}

ul, ol {
  margin-top: 0;
  margin-bottom: 1.1rem;
  padding-left: 1.35rem;
}

li {
  margin-bottom: 0.4rem;
}

.lead {
  font-size: 1.1rem;
  color: var(--text);
  max-width: 72ch;
}

.muted {
  color: var(--muted);
}

.eyebrow {
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 0.78rem;
  text-transform: uppercase;
  letter-spacing: 0.08em;
  color: var(--cyan);
  margin-bottom: 0.65rem;
}

.accent-coral {
  color: var(--coral);
}

.hero {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 2rem;
  margin-bottom: 2.5rem;
}

.cta-row {
  display: flex;
  flex-wrap: wrap;
  gap: 0.75rem;
  margin-top: 1.4rem;
}

.btn {
  display: inline-block;
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 0.9rem;
  padding: 0.65rem 1.15rem;
  border-radius: 6px;
  border: 1px solid var(--border);
  text-decoration: none;
}

.btn:hover {
  text-decoration: none;
}

.btn-primary {
  background: var(--cyan);
  color: var(--bg);
  border-color: var(--cyan);
}

.btn-primary:hover {
  background: var(--cyan-deep);
  border-color: var(--cyan-deep);
  color: var(--bg);
}

.btn-secondary {
  background: var(--bg);
  color: var(--cyan);
  border-color: var(--cyan-deep);
}

.btn-secondary:hover {
  background: var(--surface);
  color: var(--text);
  border-color: var(--cyan);
}

.section {
  margin-top: 2.75rem;
}

.grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(250px, 1fr));
  gap: 1rem;
  margin-top: 1rem;
}

.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 1.25rem;
}

.card h3 {
  margin-bottom: 0.5rem;
}

.card p:last-child {
  margin-bottom: 0;
}

.metric-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(190px, 1fr));
  gap: 0.9rem;
  margin: 1.25rem 0;
}

.metric-card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 1rem 1.15rem;
}

.metric-value {
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 1.5rem;
  color: var(--cyan);
  margin-bottom: 0.25rem;
}

.metric-label {
  font-family: var(--font-mono);
  font-size: 0.8rem;
  color: var(--muted);
}

.table-wrap {
  width: 100%;
  overflow-x: auto;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--surface);
  margin: 1.15rem 0 1.4rem;
}

table {
  width: 100%;
  border-collapse: collapse;
  min-width: 580px;
  font-size: 0.93rem;
}

th, td {
  text-align: left;
  vertical-align: top;
  padding: 0.75rem 0.9rem;
  border-bottom: 1px solid var(--border);
}

tr:last-child td {
  border-bottom: none;
}

th {
  font-family: var(--font-mono);
  font-weight: 700;
  color: var(--text);
  background: #141120;
}

td strong {
  color: var(--text);
}

.col-holt {
  color: var(--text);
  background: rgba(45, 226, 230, 0.05);
}

code {
  font-family: var(--font-mono);
  font-size: 0.88em;
  color: var(--cyan);
  background: var(--surface);
  border: 1px solid var(--border);
  padding: 0.1rem 0.35rem;
  border-radius: 4px;
}

pre {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 1rem 1.15rem;
  overflow-x: auto;
  margin: 0.9rem 0 1.25rem;
}

pre code {
  border: none;
  padding: 0;
  background: transparent;
  color: var(--text);
  font-size: 0.86rem;
  line-height: 1.55;
}

.callout {
  background: var(--surface);
  border: 1px solid var(--border);
  border-left: 3px solid var(--cyan);
  border-radius: 6px;
  padding: 1rem 1.15rem;
  margin: 1.25rem 0;
}

.callout-coral {
  border-left-color: var(--coral);
}

.demo-grid {
  display: grid;
  grid-template-columns: 1fr;
  gap: 1.5rem;
  margin-top: 1.25rem;
}

.demo-figure {
  margin: 0;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 1rem;
}

.demo-figure img {
  display: block;
  width: 100%;
  height: auto;
  border-radius: 8px;
}

.demo-figure figcaption {
  margin-top: 0.75rem;
  font-size: 0.9rem;
  color: var(--muted);
}

.demo-figure figcaption strong {
  color: var(--text);
  font-family: var(--font-mono);
}

.cta-panel {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 1.5rem;
  margin-top: 2.5rem;
}

.faq-list {
  display: grid;
  gap: 0.9rem;
}

.faq-item {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 1.1rem 1.25rem;
}

.faq-item h3 {
  font-size: 0.98rem;
  color: var(--cyan);
  margin-bottom: 0.4rem;
}

.faq-item p:last-child {
  margin-bottom: 0;
}

.site-footer {
  border-top: 1px solid var(--border);
  background: var(--surface);
  padding: 1.5rem 0;
  font-size: 0.88rem;
  color: var(--muted);
}

.footer-inner {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 0.9rem 1.5rem;
}

.footer-note {
  margin: 0;
}

.footer-nav {
  display: flex;
  flex-wrap: wrap;
  gap: 0.5rem 1rem;
  font-family: var(--font-mono);
  font-size: 0.82rem;
}

.footer-nav a {
  color: var(--muted);
}

.footer-nav a:hover {
  color: var(--cyan);
}

@media (max-width: 640px) {
  .hero {
    padding: 1.35rem;
  }
  .header-inner {
    padding-top: 0.75rem;
    padding-bottom: 0.75rem;
  }
}
`
