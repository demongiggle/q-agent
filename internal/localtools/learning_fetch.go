package localtools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
	"q-agent/internal/learning"
)

type LearningFetch struct {
	Permissions learning.PermissionConfig
}

func (f LearningFetch) Fetch(ctx context.Context, uri string, maxBytes int64) (learning.FetchedDocument, learning.Budget, error) {
	client := newWebClient()
	client.Transport.(*http.Transport).DialContext = DialPublicHTTPS
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return f.fetch(ctx, client, uri, maxBytes)
}

func (f LearningFetch) fetch(ctx context.Context, client *http.Client, uri string, maxBytes int64) (doc learning.FetchedDocument, usage learning.Budget, err error) {
	if !f.Permissions.ResearchURI(uri) || maxBytes <= 0 || maxBytes > webBodyLimit {
		return doc, usage, learning.ErrDenied
	}
	u, err := url.Parse(uri)
	if err != nil {
		return doc, usage, learning.ErrDenied
	}
	request := func(uri string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "q-agent/1.0")
		usage.Requests++
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("research source request failed")
		}
		if retryableLearningHTTP(resp.StatusCode, resp.Header.Get("Retry-After") != "") {
			resp.Body.Close()
			return nil, learning.ErrRetryableHTTP
		}
		return resp, nil
	}
	robots, err := request((&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/robots.txt"}).String())
	if err != nil {
		return doc, usage, err
	}
	allowed := learningRobotsAllows(robots, u)
	robots.Body.Close()
	if !allowed {
		return doc, usage, learning.ErrDenied
	}

	resp, err := request(uri)
	if err != nil {
		return doc, usage, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return doc, usage, fmt.Errorf("%w: %w", learning.ErrDenied, learning.ErrSourceGone)
	case http.StatusOK:
	default:
		return doc, usage, learning.ErrDenied
	}
	if learningRobotsOptOut(strings.Join(resp.Header.Values("X-Robots-Tag"), ",")) {
		return doc, usage, fmt.Errorf("%w: %w", learning.ErrDenied, learning.ErrSourceWithdrawn)
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (media != "text/html" && media != "text/plain") {
		return doc, usage, learning.ErrDenied
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(body) == 0 {
		return doc, usage, learning.ErrDenied
	}
	truncated := int64(len(body)) > maxBytes
	if truncated {
		body = body[:maxBytes]
		// A byte cap can split a UTF-8 rune. Drop only the incomplete
		// trailing rune; invalid bytes earlier in the prefix still fail.
		for range utf8.UTFMax {
			r, size := utf8.DecodeLastRune(body)
			if r != utf8.RuneError || size > 1 {
				break
			}
			body = body[:len(body)-1]
		}
	}
	if !utf8.Valid(body) {
		return doc, usage, learning.ErrDenied
	}
	usage.Documents = 1
	title, syndicationOrigin := "", ""
	var published time.Time
	ambiguousPublication := false
	if media == "text/html" {
		z := html.NewTokenizer(bytes.NewReader(body))
		inHead, headClosed := false, false
		for kind := z.Next(); kind != html.ErrorToken; kind = z.Next() {
			if kind == html.EndTagToken {
				name, _ := z.TagName()
				if string(name) == "head" {
					inHead, headClosed = false, true
				}
				continue
			}
			if kind == html.StartTagToken || kind == html.SelfClosingTagToken {
				tag := z.Token()
				switch tag.Data {
				case "head":
					inHead = !headClosed && kind == html.StartTagToken
				case "body":
					inHead, headClosed = false, true
				case "meta":
					content := attr(tag, "content")
					name := attr(tag, "name")
					if (strings.EqualFold(name, "robots") || strings.EqualFold(name, "q-agent")) && learningRobotsOptOut(content) {
						return doc, usage, fmt.Errorf("%w: %w", learning.ErrDenied, learning.ErrSourceWithdrawn)
					}
					if inHead && (strings.EqualFold(attr(tag, "property"), "article:published_time") ||
						strings.EqualFold(attr(tag, "itemprop"), "datePublished")) {
						declared := parseLearningPublication(content)
						ambiguousPublication = ambiguousPublication || declared.IsZero() ||
							(!published.IsZero() && !published.Equal(declared))
						published = declared
					}
				}
				if tag.Data == "link" && strings.EqualFold(attr(tag, "rel"), "canonical") && syndicationOrigin == "" {
					canonical, err := u.Parse(attr(tag, "href"))
					if err == nil && (canonical.Scheme == "https" || canonical.Scheme == "http") && canonical.User == nil {
						host := strings.ToLower(strings.TrimSuffix(canonical.Hostname(), "."))
						if len(host) <= 253 {
							syndicationOrigin, _ = publicsuffix.EffectiveTLDPlusOne(host)
						}
					}
				}
			}
		}
		title, _ = readableHTML(body, uri)
		if len(title) > 256 {
			title = ""
		}
	}
	now := time.Now().UTC()
	var publishedAt *time.Time
	if !ambiguousPublication && !published.IsZero() && !published.After(now) {
		publishedAt = &published
	}
	hash := sha256.Sum256(body)
	contentHash := hex.EncodeToString(hash[:])
	id := sha256.Sum256([]byte(uri + ":" + contentHash))
	return learning.FetchedDocument{
		MediaType: media, Body: body, Truncated: truncated,
		Source: learning.Source{
			Record: learning.Record{SchemaVersion: learning.SchemaVersion, CreatedAt: now, UpdatedAt: now},
			ID:     hex.EncodeToString(id[:]), CanonicalURI: uri, SyndicationOrigin: syndicationOrigin, Title: title, Publisher: u.Hostname(),
			PublishedAt: publishedAt, FetchedAt: now, ContentHash: contentHash, Truncated: truncated, TrustClass: "public_reference",
		},
	}, usage, nil
}

func parseLearningPublication(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC()
	}
	if day, err := time.Parse(time.DateOnly, raw); err == nil {
		return day
	}
	return time.Time{}
}

// An absent robots file allows every path. A present file is interpreted per
// requested path and product token: unrelated Disallow rules, crawl delays and
// unknown extension directives do not block an allowed page. Malformed agent or
// rule sections fail closed.
func learningRobotsAllows(resp *http.Response, target *url.URL) bool {
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return true
	case http.StatusOK:
	default:
		return false
	}
	const limit = 16 << 10
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "text/plain" {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || !utf8.Valid(body) {
		return false
	}
	groups, ok := parseLearningRobots(string(body))
	if !ok {
		return false
	}
	rules := learningRobotsRules(groups, "q-agent")
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	if target.RawQuery != "" {
		path += "?" + target.RawQuery
	}
	allowed, matched := true, -1
	for _, rule := range rules {
		if !learningRobotsPatternMatches(rule.pattern, path) {
			continue
		}
		// The longest matching rule wins; Allow wins a tie.
		if len(rule.pattern) > matched || (len(rule.pattern) == matched && rule.allow) {
			allowed, matched = rule.allow, len(rule.pattern)
		}
	}
	return allowed
}

type learningRobotsGroup struct {
	agents []string
	rules  []learningRobotsRule
}

type learningRobotsRule struct {
	allow   bool
	pattern string
}

func parseLearningRobots(body string) ([]learningRobotsGroup, bool) {
	var groups []learningRobotsGroup
	current := -1
	agentsOpen := false
	for line := range strings.SplitSeq(strings.TrimPrefix(body, "\uFEFF"), "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, false
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "user-agent":
			if value == "" {
				return nil, false
			}
			if current < 0 || !agentsOpen {
				groups = append(groups, learningRobotsGroup{})
				current = len(groups) - 1
			}
			groups[current].agents = append(groups[current].agents, strings.ToLower(value))
			agentsOpen = true
		case "allow", "disallow":
			if current < 0 {
				return nil, false
			}
			agentsOpen = false
			if value == "" {
				// An empty Disallow grants every path; an empty Allow is a no-op.
				continue
			}
			groups[current].rules = append(groups[current].rules, learningRobotsRule{allow: key == "allow", pattern: value})
		case "crawl-delay", "sitemap", "host", "clean-param", "request-rate", "visit-time":
			// Recognized extensions do not restrict a single document fetch.
			agentsOpen = false
		default:
			// Unknown directives are ignored per robots.txt extension rules.
			agentsOpen = false
		}
	}
	return groups, true
}

func learningRobotsRules(groups []learningRobotsGroup, product string) []learningRobotsRule {
	specific := false
	for _, group := range groups {
		for _, agent := range group.agents {
			if agent == product {
				specific = true
			}
		}
	}
	var rules []learningRobotsRule
	for _, group := range groups {
		match := false
		for _, agent := range group.agents {
			if (specific && agent == product) || (!specific && agent == "*") {
				match = true
			}
		}
		if match {
			rules = append(rules, group.rules...)
		}
	}
	return rules
}

// learningRobotsPatternMatches applies the robots.txt path grammar: '*' matches
// any sequence, a trailing '$' anchors the end, and a pattern without '$'
// matches a path prefix.
func learningRobotsPatternMatches(pattern, path string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	if anchored {
		pattern = strings.TrimSuffix(pattern, "$")
	}
	pi, si, star, retry := 0, 0, -1, 0
	for si < len(path) {
		if pi < len(pattern) {
			switch pattern[pi] {
			case '*':
				star, retry = pi, si
				pi++
				continue
			case path[si]:
				pi++
				si++
				continue
			}
		} else if !anchored {
			return true
		}
		if star < 0 {
			return false
		}
		pi = star + 1
		retry++
		si = retry
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func learningRobotsOptOut(value string) bool {
	directives := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return r == ',' || r == ':' || unicode.IsSpace(r)
	})
	for i, directive := range directives {
		switch directive {
		case "none", "noindex", "noarchive", "nosnippet":
			return true
		case "max-snippet":
			if i+1 == len(directives) || directives[i+1] != "-1" {
				return true
			}
		}
	}
	return false
}

// DialPublicHTTPS resolves once and connects only to a public IPv4 address on port 443.
func DialPublicHTTPS(ctx context.Context, _ string, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != "443" {
		return nil, learning.ErrDenied
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if publicLearningIP(ip) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		}
	}
	return nil, learning.ErrDenied
}

var specialLearningIPs = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform virtual IP
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func publicLearningIP(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, prefix := range specialLearningIPs {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
