package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/verkstaddev/trellis/internal/llm"
)

const (
	maxFetchBytes = 2 << 20
	fetchTimeout  = 20 * time.Second
)

type webFetchTool struct{ rt *Runtime }

func (t *webFetchTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "web_fetch",
		Description: "Fetch an http or https URL and return its text content (HTML is reduced to plain text). Private and loopback addresses are blocked unless the sandbox config allows them.",
		Parameters: objSchema(map[string]any{
			"url":       prop("string", "http or https URL to fetch."),
			"max_chars": prop("integer", "Maximum characters of text to return. Default 8000, max 50000."),
		}, "url"),
	}
}

// CheckFetchURL validates scheme and destination. When allowPrivate is false,
// loopback, private, link-local and unspecified addresses are rejected.
func CheckFetchURL(ctx context.Context, rawURL string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http and https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("URL has no host")
	}
	if allowPrivate {
		return u, nil
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("refusing to fetch private host %q", host)
	}
	ips := []net.IP{}
	if ip := net.ParseIP(host); ip != nil {
		ips = append(ips, ip)
	} else {
		// Resolve with a short bound. Offline or unresolvable names fail
		// closed instead of guessing.
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		addrs, lerr := net.DefaultResolver.LookupIPAddr(rctx, host)
		if lerr != nil {
			return nil, fmt.Errorf("cannot resolve host %q: %w", host, lerr)
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return nil, fmt.Errorf("refusing to fetch private address %s", ip.String())
		}
	}
	return u, nil
}

func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	// IPv4-mapped IPv6 such as ::ffff:127.0.0.1.
	if v4 := ip.To4(); v4 != nil {
		return v4.IsLoopback() || v4.IsPrivate() || v4.IsUnspecified() || v4.IsLinkLocalUnicast()
	}
	return false
}

func (t *webFetchTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	base, err := CheckFetchURL(ctx, a.URL, t.rt.AllowPrivateFetch)
	if err != nil {
		return Result{}, err
	}
	if a.MaxChars <= 0 {
		a.MaxChars = 8000
	}
	if a.MaxChars > 50000 {
		a.MaxChars = 50000
	}
	client := t.rt.HTTP
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	// Copy the client so the redirect guard is per-runtime, not mutation.
	c := *client
	if c.Timeout == 0 {
		c.Timeout = fetchTimeout
	}
	if !t.rt.AllowPrivateFetch {
		// Resolve and check the destination again at connect time, and dial
		// the checked IP directly. This closes the DNS-rebinding gap between
		// the pre-check and the real connection. Proxy environment variables
		// are ignored so the guard always sees the real destination.
		c.Transport = &http.Transport{
			Proxy:               nil,
			TLSHandshakeTimeout: 10 * time.Second,
			DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				ips, err := net.DefaultResolver.LookupIPAddr(dctx, host)
				if err != nil {
					return nil, fmt.Errorf("cannot resolve host %q: %w", host, err)
				}
				dialer := &net.Dialer{Timeout: 10 * time.Second}
				var lastErr error
				for _, a := range ips {
					if isPrivateIP(a.IP) {
						lastErr = fmt.Errorf("refusing to connect to private address %s", a.IP.String())
						continue
					}
					conn, derr := dialer.DialContext(dctx, network, net.JoinHostPort(a.IP.String(), port))
					if derr == nil {
						return conn, nil
					}
					lastErr = derr
				}
				if lastErr == nil {
					lastErr = fmt.Errorf("no addresses for host %q", host)
				}
				return nil, lastErr
			},
		}
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		_, err := CheckFetchURL(req.Context(), req.URL.String(), t.rt.AllowPrivateFetch)
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("User-Agent", "trellis/1.0 (+web_fetch)")
	req.Header.Set("Accept", "text/html, text/plain, application/json, */*;q=0.5")
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, fmt.Errorf("fetch %s: %w", base.Host, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("read response: %w", err)
	}
	truncatedNote := ""
	if len(raw) > maxFetchBytes {
		raw = raw[:maxFetchBytes]
		truncatedNote = "\n...(response body truncated)"
	}
	ctype := resp.Header.Get("Content-Type")
	text := string(raw)
	if strings.Contains(strings.ToLower(ctype), "html") || looksLikeHTML(text) {
		text = HTMLToText(text)
	}
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > a.MaxChars {
		text = string(r[:a.MaxChars]) + "\n...(truncated)"
	}
	out := fmt.Sprintf("URL: %s\nStatus: %d\n\n%s%s", base.String(), resp.StatusCode, text, truncatedNote)
	if resp.StatusCode >= 400 {
		return Result{Output: out, Display: fmt.Sprintf("web_fetch %s -> %d", base.Host, resp.StatusCode)}, fmt.Errorf("fetch returned HTTP %d", resp.StatusCode)
	}
	return Result{
		Output:  out,
		Display: fmt.Sprintf("web_fetch %s -> %d (%d chars)", base.Host, resp.StatusCode, len(text)),
	}, nil
}

func looksLikeHTML(s string) bool {
	head := strings.ToLower(s)
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html") || strings.Contains(head, "<body")
}

var (
	reDropBlocks = regexp.MustCompile(`(?is)<(script|style|noscript|svg|template|head)\b[^>]*>.*?</\s*(script|style|noscript|svg|template|head)\s*>`)
	reBreaks     = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/li|/tr|/h[1-6]|/section|/article|/header|/footer|/blockquote|/pre)\b[^>]*>`)
	reTags       = regexp.MustCompile(`(?s)<[^>]*>`)
	reSpaces     = regexp.MustCompile(`[ \t\f\v]+`)
	reBlankLines = regexp.MustCompile(`\n{3,}`)
)

// HTMLToText reduces an HTML document to readable plain text.
func HTMLToText(doc string) string {
	s := reDropBlocks.ReplaceAllString(doc, " ")
	s = reBreaks.ReplaceAllString(s, "\n")
	s = reTags.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, l := range lines {
		l = reSpaces.ReplaceAllString(l, " ")
		l = strings.TrimFunc(l, func(r rune) bool { return unicode.IsSpace(r) && r != '\n' })
		lines[i] = l
	}
	out := strings.Join(lines, "\n")
	out = reBlankLines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}
