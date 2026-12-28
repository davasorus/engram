// Package httpx provides shared HTTP transport hardening for the outbound
// provider clients (embed and complete). Provider URLs are configuration,
// not necessarily trustworthy input: these helpers bound redirects and
// keep credentialed requests away from link-local/metadata addresses.
package httpx

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NormalizeBaseURL accepts a provider base URL in the forms operators
// commonly paste from gateway documentation. The embed and complete clients
// append "/v1/..." themselves, so a trailing "/v1" (or "/v1/") would produce
// a broken "/v1/v1/embeddings" path. Strip it once, after trailing slashes,
// while leaving unrelated paths such as "/openai" untouched.
func NormalizeBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(strings.ToLower(u), "/v1") {
		u = strings.TrimRight(u[:len(u)-len("/v1")], "/")
	}
	return u
}

// NewProviderClient builds the HTTP client used for embedding/completion
// requests. Redirects are limited to a handful and must stay on the same
// host; a redirect may not downgrade https to http, point at a
// link-local/unspecified address (cloud metadata lives at
// 169.254.169.254), or carry credentials to a different host.
func NewProviderClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: checkProviderRedirect,
	}
}

func checkProviderRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("stopped after 5 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	prev := via[len(via)-1].URL
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
	}
	if prev.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("redirect downgrades https to %q", req.URL.Scheme)
	}
	if !sameHost(prev, req.URL) {
		return fmt.Errorf("redirect to different host %q", req.URL.Host)
	}
	return checkProviderAddress(req.URL)
}

func sameHost(a, b *url.URL) bool {
	return strings.EqualFold(a.Hostname(), b.Hostname()) &&
		portOf(a) == portOf(b)
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// checkProviderAddress blocks redirect targets that resolve to link-local or
// unspecified addresses. Loopback is deliberately allowed: the default
// deployment talks to a local LM Studio. Private LAN addresses are also
// allowed because local inference hosts commonly use them; the check exists
// to stop the classic 169.254.169.254 metadata pivot.
func checkProviderAddress(u *url.URL) error {
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("missing host")
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", host, err)
	}
	for _, ip := range ips {
		if blockedIP(ip) {
			return fmt.Errorf("provider host %q resolves to blocked address %s", host, ip)
		}
	}
	return nil
}

func blockedIP(ip net.IP) bool {
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}
