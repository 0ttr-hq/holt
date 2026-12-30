# Holt Static Site (`holt.0ttr.com`)

Zero-dependency Go static site generator for `https://holt.0ttr.com`, built for $0 deployment on Cloudflare Pages.

## Local Build

Build the complete static site into `site/dist`:

```bash
make site
```

Or invoke the generator directly with custom options:

```bash
CGO_ENABLED=0 go run ./cmd/holt-site -out site/dist -base-url https://holt.0ttr.com
```

Generated routes and root support files:

- `/` (`index.html`)
- `/docs/` (`docs/index.html`)
- `/docs/migrate-from-mem0/` (`docs/migrate-from-mem0/index.html`)
- `/docs/migrate-from-markdown/` (`docs/migrate-from-markdown/index.html`)
- `/compare/` (`compare/index.html`)
- `/compare/holt-vs-mem0/` (`compare/holt-vs-mem0/index.html`)
- `/compare/holt-vs-zep/` (`compare/holt-vs-zep/index.html`)
- `/compare/holt-vs-markdown/` (`compare/holt-vs-markdown/index.html`)
- `/benchmarks/` (`benchmarks/index.html`)
- `404.html`, `robots.txt`, `sitemap.xml`, `_headers`, `favicon.svg`

## Local Preview

Serve `site/dist` locally with Python's built-in HTTP server:

```bash
python3 -m http.server -d site/dist 8080
```

Open `http://127.0.0.1:8080/` in a browser.

## Cloudflare Pages Deployment ($0 Spend)

Connect `0ttr-hq/holt` to Cloudflare Pages on the Free tier ($0/month) with these build settings:

- **Framework preset**: None
- **Build command**: `go run ./cmd/holt-site -out site/dist`
- **Build output directory**: `site/dist`
- **Environment variables**: `CGO_ENABLED=0`

Cloudflare Pages serves directory-based routes cleanly (`/docs/`, `/compare/`, `/benchmarks/`), applies security and cache headers from `site/dist/_headers`, and renders `site/dist/404.html` on missing paths.

## Verification

Run the site generator tests alongside the rest of the repository suite:

```bash
CGO_ENABLED=0 go test -v ./internal/sitegen ./cmd/holt-site
```
