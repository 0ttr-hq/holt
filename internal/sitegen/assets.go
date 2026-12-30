package sitegen

import (
	"bytes"
	"embed"
	"encoding/xml"
	"fmt"
	"strings"
)

//go:embed static
var embeddedStatic embed.FS

type xmlURLSet struct {
	XMLName xml.Name `xml:"urlset"`
	Xmlns   string   `xml:"xmlns,attr"`
	URLs    []xmlURL `xml:"url"`
}

type xmlURL struct {
	Loc        string `xml:"loc"`
	LastMod    string `xml:"lastmod"`
	ChangeFreq string `xml:"changefreq"`
	Priority   string `xml:"priority"`
}

func buildSitemapXML(pages []Page, baseURL, lastMod string) ([]byte, error) {
	urlSet := xmlURLSet{
		Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs:  make([]xmlURL, 0, len(pages)),
	}
	for _, p := range pages {
		if p.NoIndex {
			continue
		}
		changeFreq := p.ChangeFreq
		if changeFreq == "" {
			changeFreq = "weekly"
		}
		priority := p.Priority
		if priority == "" {
			priority = "0.8"
		}
		urlSet.URLs = append(urlSet.URLs, xmlURL{
			Loc:        p.CanonicalURL(baseURL),
			LastMod:    lastMod,
			ChangeFreq: changeFreq,
			Priority:   priority,
		})
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(urlSet); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func buildRobotsTxt(baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf("User-agent: *\nAllow: /\n\nSitemap: %s/sitemap.xml\n", base)
}

const headersContent = `/*
  Strict-Transport-Security: max-age=31536000; includeSubDomains; preload
  X-Content-Type-Options: nosniff
  X-Frame-Options: DENY
  Referrer-Policy: strict-origin-when-cross-origin
  Permissions-Policy: camera=(), microphone=(), geolocation=()
  Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; upgrade-insecure-requests

/favicon.svg
  Cache-Control: public, max-age=604800, immutable

/assets/*
  Cache-Control: public, max-age=604800, immutable
`

// faviconSVG is the Holt arch and zero-stone mark in Void (#09070E) and Cyan (#2DE2E6).
const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" width="256" height="256">
  <defs>
    <clipPath id="mark-clip">
      <rect x="0" y="0" width="256" height="256" rx="36"/>
    </clipPath>
    <radialGradient id="mark-bg" cx="50%" cy="38%" r="72%" fx="50%" fy="34%">
      <stop offset="0%" stop-color="#0F0D16"/>
      <stop offset="68%" stop-color="#09070E"/>
      <stop offset="100%" stop-color="#09070E"/>
    </radialGradient>
    <linearGradient id="mark-border" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#2DE2E6" stop-opacity="0.34"/>
      <stop offset="45%" stop-color="#1BA8AB" stop-opacity="0.2"/>
      <stop offset="100%" stop-color="#8A8694" stop-opacity="0.18"/>
    </linearGradient>
    <radialGradient id="mark-aura" cx="50%" cy="50%" r="50%">
      <stop offset="0%" stop-color="#2DE2E6" stop-opacity="0.18"/>
      <stop offset="48%" stop-color="#1BA8AB" stop-opacity="0.06"/>
      <stop offset="100%" stop-color="#09070E" stop-opacity="0"/>
    </radialGradient>
    <radialGradient id="mark-cavern" cx="50%" cy="52%" r="58%">
      <stop offset="0%" stop-color="#1BA8AB" stop-opacity="0.16"/>
      <stop offset="52%" stop-color="#0F0D16" stop-opacity="0.72"/>
      <stop offset="100%" stop-color="#09070E" stop-opacity="0.96"/>
    </radialGradient>
    <linearGradient id="mark-arch-outer" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#2DE2E6"/>
      <stop offset="55%" stop-color="#2DE2E6"/>
      <stop offset="100%" stop-color="#1BA8AB"/>
    </linearGradient>
    <linearGradient id="mark-arch-mid" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#2DE2E6" stop-opacity="0.62"/>
      <stop offset="65%" stop-color="#1BA8AB" stop-opacity="0.3"/>
      <stop offset="100%" stop-color="#1BA8AB" stop-opacity="0.08"/>
    </linearGradient>
    <linearGradient id="mark-arch-inner" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0%" stop-color="#2DE2E6" stop-opacity="0.38"/>
      <stop offset="70%" stop-color="#1BA8AB" stop-opacity="0.16"/>
      <stop offset="100%" stop-color="#1BA8AB" stop-opacity="0.03"/>
    </linearGradient>
    <linearGradient id="mark-waterline" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%" stop-color="#1BA8AB" stop-opacity="0"/>
      <stop offset="18%" stop-color="#1BA8AB" stop-opacity="0.45"/>
      <stop offset="50%" stop-color="#2DE2E6" stop-opacity="0.85"/>
      <stop offset="82%" stop-color="#1BA8AB" stop-opacity="0.45"/>
      <stop offset="100%" stop-color="#1BA8AB" stop-opacity="0"/>
    </linearGradient>
    <linearGradient id="mark-stone-grad" x1="0.15" y1="0" x2="0.85" y2="1">
      <stop offset="0%" stop-color="#2DE2E6"/>
      <stop offset="52%" stop-color="#2DE2E6"/>
      <stop offset="100%" stop-color="#1BA8AB"/>
    </linearGradient>
  </defs>
  <rect x="0" y="0" width="256" height="256" rx="36" fill="url(#mark-bg)"/>
  <g clip-path="url(#mark-clip)">
    <ellipse cx="128" cy="134" rx="116" ry="108" fill="url(#mark-aura)"/>
  </g>
  <path d="M 60 204 L 60 112 A 68 65 0 0 1 196 112 L 196 204 Z" fill="url(#mark-cavern)"/>
  <path d="M 92 195 L 92 124 A 36 36 0 0 1 164 124 L 164 195" fill="none" stroke="url(#mark-arch-inner)" stroke-width="2.5" stroke-linecap="round"/>
  <path d="M 76 200 L 76 118 A 52 50 0 0 1 180 118 L 180 200" fill="none" stroke="url(#mark-arch-mid)" stroke-width="3.8" stroke-linecap="round"/>
  <path d="M 60 204 L 60 112 A 68 65 0 0 1 196 112 L 196 204" fill="none" stroke="url(#mark-arch-outer)" stroke-width="7.5" stroke-linecap="round"/>
  <line x1="38" y1="204" x2="218" y2="204" stroke="url(#mark-waterline)" stroke-width="2.5" stroke-linecap="round"/>
  <path fill-rule="evenodd" d="M 128 107 A 17 17 0 0 1 145 124 V 141 A 17 17 0 0 1 111 141 V 124 A 17 17 0 0 1 128 107 Z M 128 115.5 A 8.5 8.5 0 0 1 136.5 124 V 141 A 8.5 8.5 0 0 1 119.5 141 V 124 A 8.5 8.5 0 0 1 128 115.5 Z" fill="url(#mark-stone-grad)"/>
  <rect x="119.5" y="115.5" width="17" height="34" rx="8.5" fill="#09070E" stroke="#1BA8AB" stroke-width="1" stroke-opacity="0.45"/>
  <circle cx="102" cy="180" r="4" fill="#2DE2E6" fill-opacity="0.92"/>
  <circle cx="128" cy="189" r="4.8" fill="#2DE2E6"/>
  <circle cx="154" cy="180" r="4" fill="#2DE2E6" fill-opacity="0.92"/>
  <rect x="0.75" y="0.75" width="254.5" height="254.5" rx="35.25" fill="none" stroke="url(#mark-border)" stroke-width="1.5"/>
</svg>
`
