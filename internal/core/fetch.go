package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

const (
	DefaultFetchMaxChars = 8000
	maxFetchBodyBytes    = 2 << 20 // 2 MiB raw download cap
	maxFetchRedirects    = 10
)

// ErrBlockedAddress is returned when fetch_url resolves to a loopback, private,
// link-local, or otherwise non-global IP address.
var ErrBlockedAddress = errors.New("fetch_url blocked private or non-global address")

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// FetchResult holds extracted plain text from a fetched URL.
type FetchResult struct {
	URL        string `json:"url"`
	StatusCode int    `json:"status_code"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
}

// isBlockedIP reports whether ip is a loopback, private, link-local, CGNAT,
// multicast, unspecified, or otherwise non-global address (including IPv4-mapped IPv6).
func isBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr) {
		return true
	}
	return !addr.IsGlobalUnicast()
}

// NewSafeHTTPClient builds an HTTP client that verifies every resolved IP address
// (including after redirects) before dialing and rejects non-HTTP(S) redirects.
func NewSafeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy: nil, // Never bypass IP validation through an HTTP proxy.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid address %q: %w", addr, err)
			}

			var ips []net.IP
			if literal := net.ParseIP(host); literal != nil {
				ips = []net.IP{literal}
			} else {
				resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, r := range resolved {
					ips = append(ips, r.IP)
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: no IP resolved for %q", ErrBlockedAddress, host)
			}
			for _, ip := range ips {
				if isBlockedIP(ip) {
					return nil, fmt.Errorf("%w: %s (%s)", ErrBlockedAddress, host, ip.String())
				}
			}

			// Dial the already-verified IP directly to prevent DNS rebinding.
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}

	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxFetchRedirects {
				return fmt.Errorf("stopped after %d redirects", maxFetchRedirects)
			}
			if err := validateFetchURL(req.URL); err != nil {
				return err
			}
			return nil
		},
	}
}

func validateFetchURL(u *url.URL) error {
	if u == nil {
		return errors.New("url must not be nil")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported url scheme %q (only http/https allowed)", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("url host must not be empty")
	}
	return nil
}

// FetchURL performs a read-only HTTP GET with SSRF protection, strips HTML markup using
// golang.org/x/net/html, and truncates the result to maxChars runes (default 8000).
func FetchURL(ctx context.Context, client *http.Client, rawURL string, maxChars int) (FetchResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return FetchResult{}, errors.New("url must not be empty")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return FetchResult{}, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	if err := validateFetchURL(parsed); err != nil {
		return FetchResult{}, err
	}
	if maxChars <= 0 {
		maxChars = DefaultFetchMaxChars
	}
	if client == nil {
		client = NewSafeHTTPClient()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return FetchResult{}, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "roboluked/1.0")
	req.Header.Set("Accept", "text/html,text/plain,application/json;q=0.9,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch %q: %w", rawURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBodyBytes+1))
	if err != nil {
		return FetchResult{}, fmt.Errorf("read response %q: %w", rawURL, err)
	}
	bodyTruncated := len(body) > maxFetchBodyBytes
	if bodyTruncated {
		body = body[:maxFetchBodyBytes]
	}

	text := string(body)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "html") || looksLikeHTML(text) {
		text = extractTextFromHTML(text)
	} else {
		text = normalizeWhitespace(text)
	}

	runes := []rune(text)
	truncated := bodyTruncated
	if len(runes) > maxChars {
		text = string(runes[:maxChars])
		truncated = true
	}

	return FetchResult{
		URL:        rawURL,
		StatusCode: resp.StatusCode,
		Content:    text,
		Truncated:  truncated,
	}, nil
}

func looksLikeHTML(s string) bool {
	sample := strings.ToLower(strings.TrimSpace(s))
	if len(sample) > 512 {
		sample = sample[:512]
	}
	return strings.HasPrefix(sample, "<!doctype html") ||
		strings.Contains(sample, "<html") ||
		strings.Contains(sample, "<body") ||
		strings.Contains(sample, "<p>") ||
		strings.Contains(sample, "<div")
}

// extractTextFromHTML uses golang.org/x/net/html to safely strip markup, comments,
// and script/style/noscript blocks across arbitrary Unicode input.
func extractTextFromHTML(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))
	var b strings.Builder
	b.Grow(len(src) / 2)

	skipDepth := 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return normalizeWhitespace(b.String())

		case html.StartTagToken:
			tn, _ := z.TagName()
			tag := string(tn)
			if isIgnoredTag(tag) {
				skipDepth++
				continue
			}
			if skipDepth == 0 {
				if isBlockTag(tag) {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
			}

		case html.EndTagToken:
			tn, _ := z.TagName()
			tag := string(tn)
			if isIgnoredTag(tag) {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth == 0 {
				if isBlockTag(tag) {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
			}

		case html.SelfClosingTagToken:
			if skipDepth == 0 {
				tn, _ := z.TagName()
				if isBlockTag(string(tn)) {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
			}

		case html.TextToken:
			if skipDepth == 0 {
				b.Write(z.Text())
			}
		}
	}
}

func isIgnoredTag(tag string) bool {
	return tag == "script" || tag == "style" || tag == "noscript"
}

func isBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "br", "li", "tr", "td", "th", "section", "article", "header", "footer", "main", "aside", "blockquote", "pre",
		"h1", "h2", "h3", "h4", "h5", "h6", "title":
		return true
	default:
		return false
	}
}

func normalizeWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	prevNewline := false
	for _, r := range s {
		if r == '\r' {
			continue
		}
		if r == '\n' {
			if b.Len() > 0 && !prevNewline {
				b.WriteByte('\n')
				prevNewline = true
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if b.Len() > 0 && !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
		prevNewline = false
	}
	return strings.TrimSpace(b.String())
}
