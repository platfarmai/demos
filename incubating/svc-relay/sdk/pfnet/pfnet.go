// Package pfnet provides PlatFarm's zero-dependency SSRF-safe outbound HTTP client,
// external URL validator, IP range classifier, and internal core-net URL detector.
package pfnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "This host on this network"
		netip.MustParsePrefix("10.0.0.0/8"),      // RFC 1918 Private-Use
		netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 Carrier-Grade NAT (CGNAT)
		netip.MustParsePrefix("127.0.0.0/8"),     // RFC 1122 Loopback
		netip.MustParsePrefix("169.254.0.0/16"),  // RFC 3927 Link-Local / Cloud Metadata
		netip.MustParsePrefix("172.16.0.0/12"),   // RFC 1918 Private-Use
		netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF Protocol Assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1 Documentation
		netip.MustParsePrefix("192.168.0.0/16"),  // RFC 1918 Private-Use
		netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 Benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2 Documentation
		netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3 Documentation
		netip.MustParsePrefix("224.0.0.0/4"),     // RFC 5771 Multicast
		netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 Reserved / Limited Broadcast (255.255.255.255)
		netip.MustParsePrefix("::/128"),          // IPv6 Unspecified
		netip.MustParsePrefix("::1/128"),         // IPv6 Loopback
		netip.MustParsePrefix("100::/64"),        // RFC 6666 Discard-Only
		netip.MustParsePrefix("2001:2::/48"),     // RFC 5180 Benchmarking
		netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 Documentation
		netip.MustParsePrefix("fc00::/7"),        // RFC 4193 Unique Local Address (ULA)
		netip.MustParsePrefix("fe80::/10"),       // RFC 4291 Link-Local Unicast
		netip.MustParsePrefix("ff00::/8"),        // IPv6 Multicast
	}
)

func allowLocalTest() bool {
	return os.Getenv("PFNET_ALLOW_LOCAL_TEST") == "1" ||
		os.Getenv("PF_ALLOW_LOCAL_WEBHOOKS") == "1" ||
		os.Getenv("CHAIN_ALLOW_LOCAL_RPC") == "1"
}

// IsBlockedIP unmaps IPv4-in-IPv6 addresses and reports whether addr belongs to any
// non-public range (loopback, RFC1918, IPv6 ULA, link-local/metadata, CGNAT, multicast,
// unspecified, benchmark, documentation, or broadcast). Invalid addresses fail closed (true).
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	clean := addr.Unmap().WithZone("")
	if clean.IsLoopback() ||
		clean.IsPrivate() ||
		clean.IsLinkLocalUnicast() ||
		clean.IsLinkLocalMulticast() ||
		clean.IsMulticast() ||
		clean.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(clean) {
			return true
		}
	}
	return false
}

// ValidateExternalURL verifies that rawURL is a safe public http(s) URL without embedded
// credentials, internal single-label container names, localhost/.local/.internal domains,
// or blocked private/loopback/metadata IP literals (unless local test env vars are "1").
func ValidateExternalURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("pfnet: empty URL")
	}
	if strings.ContainsAny(trimmed, "\r\n\t\\") {
		return errors.New("pfnet: invalid control or backslash characters in URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("pfnet: invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("pfnet: unsupported URL scheme %q (only http and https allowed)", u.Scheme)
	}
	if u.Opaque != "" || u.Host == "" {
		return errors.New("pfnet: URL host is required")
	}
	if u.User != nil {
		return errors.New("pfnet: userinfo credentials in URL are forbidden")
	}

	rawHostname := u.Hostname()
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rawHostname)), ".")
	if host == "" {
		return errors.New("pfnet: URL hostname is empty")
	}

	// Check IP literals (including IPv6 and IPv4-mapped IPv6).
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if !allowLocalTest() && IsBlockedIP(addr) {
			return fmt.Errorf("pfnet: blocked non-public IP address %s", addr.String())
		}
		return nil
	}

	if allowLocalTest() {
		return nil
	}

	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		host == "host.docker.internal" ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".local") {
		return fmt.Errorf("pfnet: internal or local hostname %q is forbidden", host)
	}

	// Reject single-label hostnames (blocks all Docker core-net names: auth, console, gateway,
	// redis, postgres, minio, loki, ai-cli-worker, svc-*, including trailing-dot auth. / svc-audit.).
	if !strings.Contains(host, ".") {
		return fmt.Errorf("pfnet: single-label internal hostname %q is forbidden", host)
	}

	// Reject non-canonical numeric/hex IPv4 notations (e.g. 0177.0.0.1 or 0x7f.0.0.1) where TLD is numeric/hex.
	labels := strings.Split(host, ".")
	tld := labels[len(labels)-1]
	if tld == "" || isNumericOrHexLabel(tld) {
		return fmt.Errorf("pfnet: invalid or non-canonical IP/hostname %q", host)
	}

	return nil
}

func isNumericOrHexLabel(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "0x") && len(s) > 2 {
		for i := 2; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IsInternalServiceURL strictly reports whether rawURL targets an internal PlatFarm service
// inside core-net: scheme must be http or https, hostname must contain NO dots, and hostname
// must be "auth", "gateway", or "svc-<name>". External domains such as "https://svc-evil.com"
// never match.
func IsInternalServiceURL(rawURL string) (svcName string, ok bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\t\\") {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.Contains(host, ".") || strings.Contains(host, ":") {
		return "", false
	}
	if !isValidDNSLabel(host) {
		return "", false
	}
	if host == "auth" || host == "gateway" {
		return host, true
	}
	if strings.HasPrefix(host, "svc-") && len(host) > len("svc-") {
		return host, true
	}
	return "", false
}

func isValidDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

type safeRoundTripper struct {
	base http.RoundTripper
}

func (rt *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("pfnet: nil request URL")
	}
	if err := ValidateExternalURL(req.URL.String()); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(req)
}

// NewSafeExternalClient constructs an *http.Client hardened against SSRF, DNS Rebinding,
// and cross-origin redirect credential leaks:
//   - Validates URLs before proxy selection and round-trip execution
//   - Resolves DNS at dial time and verifies IsBlockedIP on EVERY resolved IP before dialing
//   - Honors PF_OUTBOUND_PROXY (falling back to http.ProxyFromEnvironment) only for valid external URLs
//   - Caps redirects at 5, re-validates every redirect target, and strips Authorization/Cookie/X-PF-*
//     headers across cross-origin redirects
func NewSafeExternalClient(timeout time.Duration) *http.Client {
	return newSafeExternalClientWithResolver(timeout, net.DefaultResolver)
}

type ipLookupResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func newSafeExternalClientWithResolver(timeout time.Duration, resolver ipLookupResolver) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if err := ValidateExternalURL(req.URL.String()); err != nil {
				return nil, err
			}
			if rawProxy := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); rawProxy != "" {
				pu, err := url.Parse(rawProxy)
				if err != nil {
					return nil, fmt.Errorf("pfnet: invalid PF_OUTBOUND_PROXY: %w", err)
				}
				return pu, nil
			}
			return http.ProxyFromEnvironment(req)
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowLocalTest() {
				return dialer.DialContext(ctx, network, addr)
			}

			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("pfnet: invalid dial address %q: %w", addr, err)
			}
			cleanHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
			if cleanHost == "" {
				return nil, errors.New("pfnet: empty dial host")
			}

			if literalIP, parseErr := netip.ParseAddr(cleanHost); parseErr == nil {
				if IsBlockedIP(literalIP) {
					return nil, fmt.Errorf("pfnet: blocked non-public IP %s", literalIP.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(literalIP.Unmap().String(), port))
			}

			if err := ValidateExternalURL("https://" + cleanHost); err != nil {
				return nil, err
			}

			ips, err := resolver.LookupNetIP(ctx, "ip", cleanHost)
			if err != nil {
				return nil, fmt.Errorf("pfnet: resolve %q: %w", cleanHost, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("pfnet: no IP addresses resolved for %q", cleanHost)
			}

			// Check EVERY resolved IP before dialing any of them (blocks dual-A-record DNS Rebinding).
			for _, ip := range ips {
				if IsBlockedIP(ip) {
					return nil, fmt.Errorf("pfnet: DNS rebinding / non-public IP %s blocked for host %q", ip.String(), cleanHost)
				}
			}

			var lastErr error
			for _, ip := range ips {
				targetAddr := net.JoinHostPort(ip.Unmap().String(), port)
				conn, dErr := dialer.DialContext(ctx, network, targetAddr)
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			return nil, lastErr
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: &safeRoundTripper{base: transport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("pfnet: stopped after 5 redirects")
			}
			if err := ValidateExternalURL(req.URL.String()); err != nil {
				return fmt.Errorf("pfnet: redirect blocked: %w", err)
			}
			if len(via) > 0 && (!sameOrigin(via[0].URL, req.URL) || !sameOrigin(via[len(via)-1].URL, req.URL)) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				for k := range req.Header {
					if strings.HasPrefix(strings.ToLower(k), "x-pf-") {
						req.Header.Del(k)
					}
				}
			}
			return nil
		},
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	hostA := strings.TrimSuffix(strings.ToLower(a.Hostname()), ".")
	hostB := strings.TrimSuffix(strings.ToLower(b.Hostname()), ".")
	if hostA != hostB {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}
