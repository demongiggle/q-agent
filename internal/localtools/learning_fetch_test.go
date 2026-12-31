package localtools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"q-agent/internal/learning"
)

type learningTransport func(*http.Request) (*http.Response, error)

func (tr learningTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return tr(req)
}

func TestLearningFetchDeclaredPublication(t *testing.T) {
	const og = `<meta property="article:published_time" content="2026-01-02T12:30:00+08:00">`
	const same = `<meta itemprop="datePublished" content="2026-01-02T04:30:00Z">`
	for _, tc := range []struct {
		name, html, want string
	}{
		{"same instant", "<head>" + og + same + "</head>", "2026-01-02T04:30:00Z"},
		{"schema date", `<head><meta itemprop="datePublished" content="2026-01-02"></head>`, "2026-01-02T00:00:00Z"},
		{"conflict", `<head>` + og + `<meta itemprop="datePublished" content="2025-01-02"></head>`, ""},
		{"malformed", `<head>` + og + `<meta itemprop="datePublished" content="yesterday"></head>`, ""},
		{"future", `<head><meta itemprop="datePublished" content="2999-01-02"></head>`, ""},
		{"body only", "<head></head><body>" + og + "</body>", ""},
		{"head after body", "<body><head>" + og + "</head></body>", ""},
		{"modification only", `<head><meta property="article:modified_time" content="2026-01-02"></head>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: learningTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/robots.txt" {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}},
					Body: io.NopCloser(strings.NewReader(tc.html))}, nil
			})}
			fetcher := LearningFetch{Permissions: learning.PermissionConfig{AllowDomains: []string{"example.org"}}}
			doc, usage, err := fetcher.fetch(context.Background(), client, "https://example.org/document", 1024)
			if err != nil || usage.Requests != 2 {
				t.Fatalf("fetch = %+v, %v", usage, err)
			}
			got := ""
			if doc.Source.PublishedAt != nil {
				got = doc.Source.PublishedAt.Format(time.RFC3339)
			}
			if got != tc.want {
				t.Fatalf("declared publication = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLearningFetchPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		robots     string
		body       string
		status     int
		calls      int64
		ok         bool
		outcome    error
		truncated  bool
		wantTitle  string
		wantOrigin string
	}{
		{"allowed", "User-agent: *\nDisallow:", "<title>Public document</title><link rel='canonical' href='https://news.original.example.net/path'>", 200, 2, true, nil, false, "Public document", "example.net"},
		{"robots exclusion", "User-agent: *\nDisallow: /doc", "", 200, 1, false, nil, false, "", ""},
		{"crawl delay only", "User-agent: *\nCrawl-delay: 5", "<title>Delay page</title>", 200, 2, true, nil, false, "Delay page", ""},
		{"unrelated robots exclusion", "User-agent: *\nAllow: /\nDisallow: /api/\nDisallow: /admin", "<title>Article page</title>", 200, 2, true, nil, false, "Article page", ""},
		{"page opt out", "", "<meta name='robots' content='noindex'>", 200, 2, false, learning.ErrSourceWithdrawn, false, "", ""},
		{"restricted excerpt", "", "<meta name='robots' content='max-snippet:40'>", 200, 2, false, learning.ErrSourceWithdrawn, false, "", ""},
		{"redirect", "", "", 302, 2, false, nil, false, "", ""},
		{"truncated document", "", strings.Repeat("x", 1025), 200, 2, true, nil, true, "", ""},
		{"missing document", "", "", 404, 2, false, learning.ErrSourceGone, false, "", ""},
		{"gone", "", "", 410, 2, false, learning.ErrSourceGone, false, "", ""},
		{"rate limited", "", "", 429, 2, false, nil, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
				Transport: learningTransport(func(r *http.Request) (*http.Response, error) {
					header := make(http.Header)
					status, text := tc.status, tc.body
					switch r.URL.Path {
					case "/robots.txt":
						status, text = http.StatusOK, tc.robots
						header.Set("Content-Type", "text/plain")
					case "/doc":
						header.Set("Content-Type", "text/html")
						header.Set("Location", "https://example.org/other")
					default:
						return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(text))}, nil
				}),
			}
			f := LearningFetch{Permissions: learning.PermissionConfig{AllowDomains: []string{"example.org"}}}
			doc, usage, err := f.fetch(context.Background(), client, "https://example.org/doc", 1024)
			if (err == nil) != tc.ok || usage.Requests != tc.calls {
				t.Fatalf("fetch: %+v, %+v, err=%v", doc, usage, err)
			}
			for _, outcome := range []error{learning.ErrSourceGone, learning.ErrSourceWithdrawn} {
				if errors.Is(err, outcome) != (tc.outcome == outcome) {
					t.Fatalf("fetch classified %v as %v, expected %v", err, outcome, tc.outcome)
				}
			}
			wantBody := tc.body
			if tc.truncated {
				wantBody = tc.body[:1024]
			}
			if tc.ok && (doc.Source.Title != tc.wantTitle || doc.Source.SyndicationOrigin != tc.wantOrigin ||
				len(doc.Source.ContentHash) != 64 || string(doc.Body) != wantBody || doc.Truncated != tc.truncated ||
				doc.Source.Truncated != tc.truncated) {
				t.Fatalf("unexpected source: %+v", doc)
			}
		})
	}

	for _, raw := range []string{"10.0.0.1", "100.100.100.200", "168.63.129.16", "127.0.0.1", "169.254.169.254", "192.168.1.1", "198.18.0.1", "::1"} {
		if publicLearningIP(netip.MustParseAddr(raw)) {
			t.Errorf("accepted non-public address %q", raw)
		}
	}
	if !publicLearningIP(netip.MustParseAddr("1.1.1.1")) {
		t.Error("rejected public IPv4 address")
	}
}

func TestLearningFetchTruncatesAtRuneBoundary(t *testing.T) {
	body := strings.Repeat("界", 400) // 1200 bytes; 1024 splits the third byte of a rune.
	client := &http.Client{Transport: learningTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	f := LearningFetch{Permissions: learning.PermissionConfig{AllowDomains: []string{"example.org"}}}
	doc, _, err := f.fetch(context.Background(), client, "https://example.org/doc", 1024)
	if err != nil || !doc.Truncated || len(doc.Body) > 1024 || len(doc.Body) != 1023 ||
		!utf8.Valid(doc.Body) || !doc.Source.Truncated {
		t.Fatalf("truncation = %+v, err=%v", doc, err)
	}
}

func TestLearningRobotsPathRules(t *testing.T) {
	for _, tc := range []struct {
		name, robots, target string
		allow                bool
	}{
		{"unrelated paths do not block", "User-agent: *\nAllow: /\nDisallow: /api/\nDisallow: /admin", "https://example.org/article", true},
		{"matching path blocks", "User-agent: *\nAllow: /\nDisallow: /api/\nDisallow: /admin", "https://example.org/api/private", false},
		{"query wildcard blocks matching query", "User-agent: *\nDisallow: *?lightbox=", "https://example.org/article?lightbox=1", false},
		{"query wildcard leaves plain path", "User-agent: *\nDisallow: *?lightbox=", "https://example.org/article", true},
		{"other agent rules are ignored", "User-agent: dotbot\nDisallow: /\nUser-agent: *\nAllow: /", "https://example.org/article", true},
		{"crawl delay is not an exclusion", "User-agent: *\nCrawl-delay: 10", "https://example.org/article", true},
		{"longest allow wins", "User-agent: *\nDisallow: /private\nAllow: /private/public", "https://example.org/private/public/page", true},
		{"longest disallow wins", "User-agent: *\nDisallow: /private\nAllow: /private/public", "https://example.org/private/secret", false},
		{"specific agent group wins", "User-agent: q-agent\nDisallow: /agent-only\nUser-agent: *\nDisallow: /", "https://example.org/other", true},
		{"specific agent rule applies", "User-agent: q-agent\nDisallow: /agent-only\nUser-agent: *\nDisallow: /", "https://example.org/agent-only/page", false},
		{"empty disallow allows", "User-agent: *\nDisallow:", "https://example.org/anything", true},
		{"unknown directive is ignored", "User-agent: *\nNo-Vary-Search: key-order\nDisallow: /private", "https://example.org/article", true},
		{"malformed robots fails closed", "User-agent: *\nDisallow /private", "https://example.org/article", false},
		{"rule before agent fails closed", "Disallow: /private\nUser-agent: *\nAllow: /", "https://example.org/article", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}},
				Body: io.NopCloser(strings.NewReader(tc.robots))}
			target, err := url.Parse(tc.target)
			if err != nil {
				t.Fatal(err)
			}
			if got := learningRobotsAllows(resp, target); got != tc.allow {
				t.Fatalf("robots allow = %v, want %v", got, tc.allow)
			}
		})
	}
	target, err := url.Parse("https://example.org/article")
	if err != nil {
		t.Fatal(err)
	}
	failed := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{"Content-Type": {"text/plain"}}, Body: http.NoBody}
	if learningRobotsAllows(failed, target) {
		t.Fatal("server error allowed a fetch")
	}
}
