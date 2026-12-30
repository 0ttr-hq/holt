package eval

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"unicode"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/vector"
)

const (
	wordHashDims    = 256
	trigramHashDims = 256

	conceptWeight = 2.4
	wordWeight    = 1.0
	trigramWeight = 0.35
)

// semanticConcepts maps domain synonyms and paraphrases onto shared semantic axes
// so deterministic offline evaluation exercises hybrid vector + BM25 RRF fusion.
var semanticConcepts = [][]string{
	// 0: Billing, spend caps, cost, invoices, budgets
	{
		"billing", "cost", "costs", "spend", "spending", "budget", "invoice", "invoices",
		"expense", "expenses", "financial", "charge", "charges", "fee", "fees",
		"overrun", "overruns", "overspend", "overspending", "curb", "curbing", "ceiling", "cap",
	},
	// 1: Nightly batch jobs and pausing automated workers
	{
		"nightly", "overnight", "batch", "pause", "pausing", "halt", "halting",
		"runs", "jobs", "automation", "workers", "utilization", "non-critical",
	},
	// 2: Prompt caching and reusable static prefixes
	{
		"prompt", "cache", "caching", "cached", "prefix", "header", "static", "fixed",
		"stable", "instructions", "repeated", "loops", "frequency", "inference",
		"reusing", "reuse", "lowering", "cuts", "shrinking", "tokens",
	},
	// 3: Payment gateway idempotency and duplicate-charge protection
	{
		"payment", "idempotency", "retry", "retries", "duplicate", "customer", "504", "epoch",
	},
	// 4: Cloud egress, CDN caching, object storage transfer
	{
		"egress", "bandwidth", "transfer", "cdn", "object", "artifacts", "media", "buckets",
	},
	// 5: OS/kernel rollback, GRUB, boot recovery
	{
		"rollback", "revert", "reverting", "recovery", "recovering", "recover",
		"boot", "unbootable", "grub", "kernel", "initramfs", "os", "linux",
		"patch", "upgrade", "upgrades", "host", "emergency",
	},
	// 6: Systemd units, daemons, socket recovery
	{
		"systemd", "daemon", "daemons", "service", "socket", "sockets", "restart",
		"nohup", "tmux", "limitnofile", "units",
	},
	// 7: Docker containers, port binding, firewall/iptables/ufw
	{
		"docker", "container", "containers", "iptables", "ufw", "firewall",
		"loopback", "port", "ports", "bind", "binding", "expose", "isolation",
	},
	// 8: TLS certificates, ACME renewals, zero-downtime reload
	{
		"tls", "ssl", "https", "acme", "certificate", "certificates", "renewal", "renewals",
		"reload", "reloads", "websocket", "websockets", "sse", "reverse", "proxy",
	},
	// 9: Deployment freeze, canary rollout, staged traffic ramp
	{
		"deploy", "deployment", "release", "releases", "shipping", "rollout",
		"canary", "bake", "gradual", "staged", "ramp", "traffic", "promoting",
		"freeze", "embargo", "blackout", "friday", "weekend", "eve", "window", "production",
	},
	// 10: Immutable image digest pinning
	{
		"digest", "digests", "immutable", "sha256", "pinning", "image", "manifests", "mutable",
	},
	// 11: Database migrations, expand-and-contract DDL
	{
		"migration", "migrations", "ddl", "schema", "column", "expand", "contract",
		"rolling", "coexist", "destructive",
	},
	// 12: Fast local staging deploy shortcuts
	{
		"staging", "shortcut", "webpack", "bundling", "turnaround", "workstation", "asset", "rebuild",
	},
	// 13: GPU VRAM, CUDA OOM, Ollama concurrency
	{
		"gpu", "vram", "cuda", "oom", "parallel", "ollama", "quantized", "concurrency", "headroom", "loaded",
	},
	// 14: Model tier routing and task triage
	{
		"routing", "tier", "triage", "frontier", "reasoning", "classification",
		"summarization", "refactors", "lightweight", "small", "fast",
	},
	// 15: Graceful degradation and embedding timeout fallback
	{
		"fallback", "timeout", "timeouts", "degrade", "gracefully", "503", "unavailable", "blocking",
	},
	// 16: Local FIM code completion settings
	{
		"fim", "completion", "completions", "editor", "temperature", "backticks", "commentary",
	},
	// 17: SQLite embedded single-file storage and WAL mode
	{
		"sqlite", "wal", "checkpoint", "vacuum", "embedded", "in-process",
		"single-writer", "file", "storage", "uncheckpointed", "frames",
	},
	// 18: Database backups, pg_dump, encrypted snapshots, restore drills
	{
		"backup", "backups", "snapshot", "snapshots", "pg_dump", "restore",
		"drill", "retention", "encrypted", "archive", "off-site",
	},
	// 19: Checksum verification and alert escalation
	{
		"checksum", "mismatch", "corrupt", "corruption", "integrity", "pruning", "escalation", "p1", "alert",
	},
	// 20: Postgres, PgBouncer pooling, distributed clusters vs embedded
	{
		"postgres", "pgbouncer", "pgvector", "pooling", "pool", "connection",
		"transaction", "orm", "prepared", "cluster", "clustered", "distributed", "external", "server",
	},
	// 21: Editorial tone, changelog voice, technical prose
	{
		"editorial", "voice", "prose", "tone", "changelog", "documentation", "hype", "concise",
	},
	// 22: Design tokens, color palette, dark mode, contrast
	{
		"palette", "color", "dark", "slate", "amber", "contrast", "wcag", "surfaces", "accent", "design",
	},
	// 23: SVG logo, emblem, wordmark, clear-space
	{
		"logo", "svg", "emblem", "wordmark", "monochrome", "padding", "banners", "gradients", "shadows",
	},
	// 24: Git commit messages and PR conventions
	{
		"commit", "git", "pr", "pull", "imperative", "subject", "subjects", "formatting", "conventions",
	},
	// 25: iOS simulator and Keychain testing
	{
		"ios", "simulator", "keychain", "simctl", "xcrun", "erase", "uninstalling",
	},
	// 26: Android emulator, WebView cookies, E2E flakiness
	{
		"android", "emulator", "webview", "cookie", "cookies", "cookiemanager", "flush", "redirects", "e2e",
	},
	// 27: Headless browser testing, Playwright, timezone/clock, reduced motion, visual snapshots
	{
		"playwright", "headless", "browser", "ui", "screenshot", "screenshots", "snapshots",
		"timezone", "timezoneid", "clock", "clocks", "utc", "locale", "motion",
		"reducedmotion", "animation", "animations", "transition", "transitions",
		"deterministic", "stabilizing", "flaky", "effects",
	},
	// 28: Safari private mode and IndexedDB quota
	{
		"safari", "indexeddb", "private", "browsing", "offline", "draft", "quotaexceedederror",
	},
	// 29: Memory retrieval, RRF fusion, BM25, vector cosine search
	{
		"memory", "memories", "recall", "retrieval", "search", "rrf", "bm25",
		"fts5", "cosine", "vector", "ranking", "hybrid", "veccache", "fusion",
	},
	// 30: Two-phase recall, summaries, index and fetch
	{
		"two-phase", "index", "summary", "summaries", "fetch", "fetching", "compact", "browse", "mcp",
	},
	// 31: Passive deduplication, merge vs link modes
	{
		"dedup", "deduplication", "merge", "link", "occurrence", "related", "threshold",
	},
	// 32: Static CGO-free Go binary compilation
	{
		"static", "statically", "cgo", "ldd", "modernc", "binary", "binaries", "compiles", "pure",
	},
	// 33: Secret/token security, constant-time compare, process listing safety
	{
		"bearer", "token", "tokens", "secret", "secrets", "credentials", "timing",
		"side-channel", "side", "channel", "channels", "constant", "constanttimecompare",
		"ps", "process", "listings", "listing", "exposure", "leak", "permissions", "0600",
	},
	// 34: OAuth2 PKCE, JWT access tokens, refresh rotation
	{
		"oauth", "oauth2", "pkce", "s256", "jwt", "refresh", "rotating", "rotation",
		"revoke", "auth", "authenticate", "authentication", "login",
	},
	// 35: Webhook HMAC signatures and replay protection
	{
		"webhook", "webhooks", "hmac", "signature", "signatures", "replay", "sign", "deliveries",
	},
	// 36: SSH key forwarding and ProxyJump
	{
		"ssh", "forwardagent", "proxyjump", "jump", "hardware", "forwarding",
	},
	// 37: Architecture decisions (ADR), Go standardization, rationale
	{
		"adr", "decision", "decisions", "rationale", "architecture", "chose", "adopt",
		"picking", "standardize", "golang", "go", "python", "virtualenv",
	},
	// 38: REST JSON vs GraphQL API design
	{
		"rest", "graphql", "openapi", "json", "endpoints", "versioned", "curl", "rate-limiting",
	},
	// 39: Memory expiry, TTL, ephemeral scratch notes
	{
		"expiry", "expires", "ttl", "ephemeral", "scratch", "permanent", "durable", "archive",
	},
	// 40: Quotas, limits, thresholds, rate controls
	{
		"quota", "quotas", "limit", "limits", "threshold", "alerts", "free", "tier",
	},
}

// BenchmarkEmbedder is a deterministic, zero-network, CGO-free embed.Embedder
// combining curated semantic concept axes with FNV-1a hashed word tokens and
// character trigrams, L2-normalized to unit length.
type BenchmarkEmbedder struct {
	dims          int
	conceptLookup map[string][]int
}

// Compile-time check that BenchmarkEmbedder satisfies embed.Embedder.
var _ embed.Embedder = (*BenchmarkEmbedder)(nil)

// NewBenchmarkEmbedder constructs a deterministic BenchmarkEmbedder.
func NewBenchmarkEmbedder() *BenchmarkEmbedder {
	lookup := make(map[string][]int, 512)
	for axis, terms := range semanticConcepts {
		for _, term := range terms {
			norm := strings.ToLower(strings.TrimSpace(term))
			if norm == "" {
				continue
			}
			lookup[norm] = append(lookup[norm], axis)
		}
	}
	return &BenchmarkEmbedder{
		dims:          len(semanticConcepts) + wordHashDims + trigramHashDims,
		conceptLookup: lookup,
	}
}

// Dimensions returns the fixed output dimensionality of the embedder.
func (e *BenchmarkEmbedder) Dimensions() int {
	return e.dims
}

// Embed computes a deterministic L2-normalized embedding vector for text.
// Blank text returns nil, nil in accordance with the embed.Embedder contract.
func (e *BenchmarkEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}

	rawTokens := tokenizeBenchmark(text)
	if len(rawTokens) == 0 {
		return nil, nil
	}

	vec := make([]float64, e.dims)
	conceptCounts := make(map[int]int)
	wordCounts := make(map[string]int, len(rawTokens))

	for _, tok := range rawTokens {
		wordCounts[tok]++
		if axes, ok := e.conceptLookup[tok]; ok {
			for _, axis := range axes {
				conceptCounts[axis]++
			}
		}
		// Also split hyphen/underscore compounds so sub-tokens activate concept axes.
		if strings.ContainsAny(tok, "-_") {
			parts := strings.FieldsFunc(tok, func(r rune) bool {
				return r == '-' || r == '_'
			})
			for _, part := range parts {
				if len(part) < 2 {
					continue
				}
				wordCounts[part]++
				if axes, ok := e.conceptLookup[part]; ok {
					for _, axis := range axes {
						conceptCounts[axis]++
					}
				}
			}
		}
	}

	for axis, cnt := range conceptCounts {
		vec[axis] += conceptWeight * (1.0 + math.Log(float64(cnt)))
	}

	wordOffset := len(semanticConcepts)
	trigramOffset := wordOffset + wordHashDims

	for tok, cnt := range wordCounts {
		if isStopWord(tok) {
			continue
		}
		tf := 1.0 + math.Log(float64(cnt))
		idx, sign := hashBucket("w:"+tok, wordHashDims)
		vec[wordOffset+idx] += sign * wordWeight * tf

		// Character trigrams for morphological robustness (singular/plural, prefixes).
		if len(tok) >= 4 {
			padded := "^" + tok + "$"
			runes := []rune(padded)
			for i := 0; i <= len(runes)-3; i++ {
				tri := string(runes[i : i+3])
				tIdx, tSign := hashBucket("t:"+tri, trigramHashDims)
				vec[trigramOffset+tIdx] += tSign * trigramWeight * tf
			}
		}
	}

	norm := vector.Norm(vec)
	if norm <= 0 {
		return nil, nil
	}
	for i := range vec {
		vec[i] /= norm
	}
	return vec, nil
}

func tokenizeBenchmark(text string) []string {
	lower := strings.ToLower(text)
	var tokens []string
	var buf strings.Builder

	flush := func() {
		if buf.Len() > 0 {
			tok := strings.Trim(buf.String(), "-_")
			if tok != "" {
				tokens = append(tokens, tok)
			}
			buf.Reset()
		}
	}

	for _, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func hashBucket(s string, buckets int) (int, float64) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	sum := h.Sum32()
	idx := int(sum % uint32(buckets))
	sign := 1.0
	if (sum>>31)&1 == 1 {
		sign = -1.0
	}
	return idx, sign
}

var stopWords = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {},
	"be": {}, "by": {}, "do": {}, "for": {}, "from": {}, "how": {},
	"in": {}, "into": {}, "is": {}, "it": {}, "of": {}, "on": {},
	"or": {}, "our": {}, "should": {}, "so": {}, "that": {}, "the": {},
	"their": {}, "this": {}, "to": {}, "use": {}, "we": {}, "what": {},
	"when": {}, "why": {}, "with": {},
}

func isStopWord(tok string) bool {
	_, ok := stopWords[tok]
	return ok
}
