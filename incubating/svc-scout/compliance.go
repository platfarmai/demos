package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

var (
	ErrSSRFBlocked      = errors.New("ssrf_blocked")
	ErrRobotsDisallowed = errors.New("disallowed_by_robots")
	ErrQuotaExceeded    = errors.New("daily_quota_exceeded")
	ErrChallengeBlocked = errors.New("blocked_by_challenge")
)

// ComplianceBlockError represents a deterministic, non-retriable compliance gate decision.
type ComplianceBlockError struct {
	Status     string `json:"status"`
	Code       string `json:"code"`
	Reason     string `json:"reason"`
	Diagnostic string `json:"diagnostic"`
	TargetURL  string `json:"targetUrl"`
	HTTPStatus int    `json:"-"`
	Cause      error  `json:"-"`
}

func (e *ComplianceBlockError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s (%s): %s", e.Status, e.Code, e.Reason)
}

func (e *ComplianceBlockError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func allowPrivateFetch() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SCOUT_ALLOW_PRIVATE_FETCH")))
	return v == "1" || v == "true" || v == "yes"
}

var blockedInternalHostnames = map[string]bool{
	"localhost":            true,
	"host.docker.internal": true,
	"gateway":              true,
	"open-gateway":         true,
	"auth":                 true,
	"postgres":             true,
	"redis":                true,
	"minio":                true,
	"kong":                 true,
	"squid":                true,
	"metadata":             true,
	"metadata.google.internal": true,
}

// ValidateTargetURL enforces HTTP(S) scheme and SSRF protections against loopback,
// RFC1918 private networks, link-local metadata endpoints (169.254.0.0/16), and internal Docker hosts
// unless SCOUT_ALLOW_PRIVATE_FETCH=1 is explicitly enabled for local httptest unit tests.
func ValidateTargetURL(ctx context.Context, rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, &ComplianceBlockError{
			Status:     "invalid_url",
			Code:       "empty_url",
			Reason:     "url is required",
			Diagnostic: "请提供完整的 http:// 或 https:// 公开网页地址。",
			HTTPStatus: http.StatusBadRequest,
			Cause:      ErrSSRFBlocked,
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, &ComplianceBlockError{
			Status:     "invalid_url",
			Code:       "unsupported_scheme",
			Reason:     "only valid http:// and https:// URLs are allowed",
			Diagnostic: "仅允许抓取 http:// 或 https:// 协议的公开互联网地址。",
			TargetURL:  trimmed,
			HTTPStatus: http.StatusBadRequest,
			Cause:      ErrSSRFBlocked,
		}
	}
	if u.User != nil {
		return nil, &ComplianceBlockError{
			Status:     "ssrf_blocked",
			Code:       "credentials_in_url_forbidden",
			Reason:     "embedded URL user credentials are not allowed",
			Diagnostic: "禁止在采集 URL 中携带内嵌凭据信息。",
			TargetURL:  trimmed,
			HTTPStatus: http.StatusForbidden,
			Cause:      ErrSSRFBlocked,
		}
	}

	if allowPrivateFetch() {
		return u, nil
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if blockedInternalHostnames[host] ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".svc") ||
		strings.HasSuffix(host, ".cluster.local") {
		return nil, newSSRFError(trimmed, fmt.Sprintf("host %q is internal or loopback", host))
	}

	// Single-label hostnames without dots (e.g. svc-rag, svc-io, db) are internal container names.
	if net.ParseIP(host) == nil && !strings.Contains(host, ".") {
		return nil, newSSRFError(trimmed, fmt.Sprintf("single-label internal service hostname %q is forbidden", host))
	}

	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		if isForbiddenAddr(ip) {
			return nil, newSSRFError(trimmed, fmt.Sprintf("IP %s is private, loopback, or link-local", ip.String()))
		}
		return u, nil
	}

	lookupCtx := ctx
	if lookupCtx == nil {
		lookupCtx = context.Background()
	}
	resolveCtx, cancel := context.WithTimeout(lookupCtx, 5*time.Second)
	defer cancel()

	addrs, lErr := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
	if lErr != nil || len(addrs) == 0 {
		return nil, &ComplianceBlockError{
			Status:     "ssrf_blocked",
			Code:       "dns_resolution_failed",
			Reason:     fmt.Sprintf("unable to resolve public host %q", host),
			Diagnostic: "目标域名 DNS 解析失败或不可达，请检查域名拼写或出站网络配置。",
			TargetURL:  trimmed,
			HTTPStatus: http.StatusBadGateway,
			Cause:      ErrSSRFBlocked,
		}
	}
	for _, addr := range addrs {
		if isForbiddenAddr(addr) {
			return nil, newSSRFError(trimmed, fmt.Sprintf("host %q resolved to non-public IP %s", host, addr.String()))
		}
	}

	return u, nil
}

func newSSRFError(targetURL, reason string) *ComplianceBlockError {
	return &ComplianceBlockError{
		Status:     "ssrf_blocked",
		Code:       "private_network_forbidden",
		Reason:     reason,
		Diagnostic: "安全护栏已阻断内网/回环/元数据地址访问（防 SSRF）。仅允许采集公网公开数据源。",
		TargetURL:  targetURL,
		HTTPStatus: http.StatusForbidden,
		Cause:      ErrSSRFBlocked,
	}
}

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

func isForbiddenAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() && (cgnatPrefix.Contains(addr) || benchPrefix.Contains(addr)) {
		return true
	}
	return false
}

// newSafeHTTPClient builds an outbound HTTP client that honors PF_OUTBOUND_PROXY / HTTP(S)_PROXY,
// re-validates redirect hops against SSRF, and enforces dial-time IP checks when private fetch is disabled.
func newSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   8 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	proxyFn := http.ProxyFromEnvironment
	if rawProxy := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); rawProxy != "" {
		if pu, err := url.Parse(rawProxy); err == nil && pu.Host != "" {
			proxyFn = http.ProxyURL(pu)
		}
	}

	transport := &http.Transport{
		Proxy:                 proxyFn,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivateFetch() {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("ssrf guard: lookup %q failed: %w", host, err)
			}
			for _, ip := range ips {
				if isForbiddenAddr(ip) {
					return nil, fmt.Errorf("%w: dial to non-public IP %s blocked", ErrSSRFBlocked, ip.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return errors.New("too many redirects")
			}
			_, err := ValidateTargetURL(req.Context(), req.URL.String())
			return err
		},
	}
}

// ── Challenge Gate Detector (Strict Stop-and-Report, NEVER Bypass) ──

// detectChallengeGate inspects HTTP status, headers, and HTML body for anti-bot challenges,
// CAPTCHAs, Cloudflare Turnstile, reCAPTCHA, hCaptcha, or proof-of-work gates.
// When blocked == true, svc-scout MUST immediately stop automated fetching without retrying.
func detectChallengeGate(statusCode int, headers http.Header, htmlBody string) (blocked bool, reason string) {
	if headers != nil {
		if strings.EqualFold(strings.TrimSpace(headers.Get("cf-mitigated")), "challenge") {
			return true, "Cloudflare challenge header (cf-mitigated: challenge)"
		}
		wafAction := strings.ToLower(strings.TrimSpace(headers.Get("x-amzn-waf-action")))
		if wafAction == "challenge" || wafAction == "captcha" {
			return true, fmt.Sprintf("AWS WAF %s gate (x-amzn-waf-action)", wafAction)
		}
	}

	sample := htmlBody
	if len(sample) > 256<<10 {
		sample = sample[:256<<10]
	}
	lower := strings.ToLower(sample)

	titleMarkers := []struct {
		pattern string
		desc    string
	}{
		{"<title>just a moment...</title>", "Cloudflare interstitial (<title>Just a moment...</title>)"},
		{"<title>attention required! | cloudflare</title>", "Cloudflare Attention Required challenge page"},
		{"<title>verify you are human</title>", "Anti-bot human verification gate (<title>Verify you are human</title>)"},
		{"<title>are you a robot?</title>", "Anti-bot verification gate (<title>Are you a robot?</title>)"},
		{"<title>security check</title>", "Security check challenge page"},
	}
	for _, m := range titleMarkers {
		if strings.Contains(lower, m.pattern) {
			return true, m.desc
		}
	}

	widgetMarkers := []struct {
		pattern string
		desc    string
	}{
		{"cf-turnstile", "Cloudflare Turnstile challenge widget (cf-turnstile)"},
		{"challenges.cloudflare.com/turnstile", "Cloudflare Turnstile challenge script"},
		{"/cdn-cgi/challenge-platform/", "Cloudflare challenge platform script"},
		{"g-recaptcha", "Google reCAPTCHA challenge widget (g-recaptcha)"},
		{"google.com/recaptcha/api.js", "Google reCAPTCHA challenge script"},
		{"h-captcha", "hCaptcha challenge widget (h-captcha)"},
		{"hcaptcha.com/1/api.js", "hCaptcha challenge script"},
		{"data-hcaptcha-", "hCaptcha challenge attribute"},
		{"<altcha-widget", "Altcha proof-of-work challenge widget"},
	}
	for _, m := range widgetMarkers {
		if strings.Contains(lower, m.pattern) {
			return true, m.desc
		}
	}

	// Detect bare "hcaptcha" challenge forms or explicit human-verification prompts on 403/429/503 gates.
	if strings.Contains(lower, "hcaptcha") && (statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable || strings.Contains(lower, "challenge") || strings.Contains(lower, "captcha")) {
		return true, "hCaptcha verification challenge gate"
	}
	if (statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable) &&
		(strings.Contains(lower, "verify you are human") || strings.Contains(lower, "enable javascript and cookies to continue")) {
		return true, fmt.Sprintf("HTTP %d anti-bot human verification gate", statusCode)
	}

	return false, ""
}

func newChallengeBlockError(targetURL, reason string) *ComplianceBlockError {
	return &ComplianceBlockError{
		Status: "blocked_by_challenge",
		Code:   "human_or_official_feed_required",
		Reason: reason,
		Diagnostic: "检测到目标页面触发人机验证或反爬挑战门禁（human_or_official_feed_required）。" +
			"根据严格合规策略，svc-scout 已立即终止抓取且绝不重试或绕过。建议改用站点官方 RSS / Sitemap / OpenAPI 接口，或由人工授权获取。",
		TargetURL:  targetURL,
		HTTPStatus: http.StatusUnprocessableEntity,
		Cause:      ErrChallengeBlocked,
	}
}

// ── robots.txt Parser & 15-Minute Origin Cache ──────────────────────

type robotsRule struct {
	allow   bool
	pattern string
}

type robotsGroup struct {
	agents []string
	rules  []robotsRule
}

type cachedRobots struct {
	groups    []robotsGroup
	expiresAt time.Time
}

type RobotsChecker struct {
	client *http.Client
	ttl    time.Duration

	mu    sync.Mutex
	cache map[string]*cachedRobots
}

func NewRobotsChecker(client *http.Client, ttl time.Duration) *RobotsChecker {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	return &RobotsChecker{
		client: client,
		ttl:    ttl,
		cache:  make(map[string]*cachedRobots),
	}
}

// CheckAllowed fetches (or reads from 15m cache) <origin>/robots.txt and evaluates
// User-agent: PlatFarmScout and User-agent: * rules against targetURL.
func (rc *RobotsChecker) CheckAllowed(ctx context.Context, targetURL *url.URL) error {
	if targetURL == nil {
		return nil
	}
	origin := strings.ToLower(targetURL.Scheme) + "://" + strings.ToLower(targetURL.Host)

	groups, err := rc.getOriginGroups(ctx, origin)
	if err != nil {
		// Unreachable robots.txt network error falls back to conservative allow per standard crawler conventions unless explicitly disallowed.
		return nil
	}

	reqPath := targetURL.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}
	if targetURL.RawQuery != "" {
		reqPath += "?" + targetURL.RawQuery
	}

	if !evaluateRobotsGroups(groups, "platfarmscout", reqPath) {
		return &ComplianceBlockError{
			Status:     "disallowed_by_robots",
			Code:       "robots_disallow",
			Reason:     fmt.Sprintf("path %q is disallowed by %s/robots.txt", targetURL.Path, origin),
			Diagnostic: fmt.Sprintf("目标站点 %s/robots.txt 明确禁止自动化访问路径 %q，svc-scout 严格遵守君子协定已放弃采集。", origin, targetURL.Path),
			TargetURL:  targetURL.String(),
			HTTPStatus: http.StatusForbidden,
			Cause:      ErrRobotsDisallowed,
		}
	}
	return nil
}

func (rc *RobotsChecker) getOriginGroups(ctx context.Context, origin string) ([]robotsGroup, error) {
	now := time.Now()
	rc.mu.Lock()
	if entry, ok := rc.cache[origin]; ok && now.Before(entry.expiresAt) {
		groups := entry.groups
		rc.mu.Unlock()
		return groups, nil
	}
	rc.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, origin+"/robots.txt", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", scoutUserAgent)

	resp, err := rc.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var groups []robotsGroup
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		groups = parseRobotsTxt(string(raw))
	}

	rc.mu.Lock()
	rc.cache[origin] = &cachedRobots{
		groups:    groups,
		expiresAt: time.Now().Add(rc.ttl),
	}
	rc.mu.Unlock()
	return groups, nil
}

func parseRobotsTxt(content string) []robotsGroup {
	var groups []robotsGroup
	var cur *robotsGroup
	lastWasAgent := false

	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			lastWasAgent = false
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)

		switch key {
		case "user-agent":
			ua := strings.ToLower(val)
			if ua == "" {
				continue
			}
			if cur == nil || !lastWasAgent {
				groups = append(groups, robotsGroup{agents: []string{ua}})
				cur = &groups[len(groups)-1]
			} else {
				cur.agents = append(cur.agents, ua)
			}
			lastWasAgent = true
		case "disallow":
			lastWasAgent = false
			if cur == nil {
				continue
			}
			if val == "" {
				// Empty Disallow means allow everything.
				cur.rules = append(cur.rules, robotsRule{allow: true, pattern: "/"})
			} else {
				cur.rules = append(cur.rules, robotsRule{allow: false, pattern: val})
			}
		case "allow":
			lastWasAgent = false
			if cur == nil || val == "" {
				continue
			}
			cur.rules = append(cur.rules, robotsRule{allow: true, pattern: val})
		default:
			lastWasAgent = false
		}
	}
	return groups
}

func evaluateRobotsGroups(groups []robotsGroup, botAgent, reqPath string) bool {
	botAgent = strings.ToLower(botAgent)
	var specificRules []robotsRule
	var wildcardRules []robotsRule

	for _, g := range groups {
		for _, ua := range g.agents {
			if ua == botAgent || strings.HasPrefix(botAgent, ua) && ua != "*" {
				specificRules = append(specificRules, g.rules...)
			} else if ua == "*" {
				wildcardRules = append(wildcardRules, g.rules...)
			}
		}
	}

	active := wildcardRules
	if len(specificRules) > 0 {
		active = specificRules
	}
	if len(active) == 0 {
		return true
	}

	bestLen := -1
	allowed := true
	for _, r := range active {
		if robotsPatternMatches(r.pattern, reqPath) {
			l := len(r.pattern)
			if l > bestLen || (l == bestLen && r.allow) {
				bestLen = l
				allowed = r.allow
			}
		}
	}
	return allowed
}

func robotsPatternMatches(pattern, path string) bool {
	if pattern == "" {
		return false
	}
	endAnchored := strings.HasSuffix(pattern, "$")
	if endAnchored {
		pattern = strings.TrimSuffix(pattern, "$")
	}
	parts := strings.Split(pattern, "*")
	pos := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		if i == 0 {
			if !strings.HasPrefix(path[pos:], part) {
				return false
			}
			pos += len(part)
			continue
		}
		idx := strings.Index(path[pos:], part)
		if idx < 0 {
			return false
		}
		pos += idx + len(part)
	}
	if endAnchored {
		return pos == len(path)
	}
	return true
}

// ── Polite Per-Host Pace & Daily Tenant Host Quota ──────────────────

type HostPacer struct {
	mu       sync.Mutex
	lastSeen map[string]time.Time
}

func NewHostPacer() *HostPacer {
	return &HostPacer{
		lastSeen: make(map[string]time.Time),
	}
}

func minHostInterval() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("SCOUT_MIN_HOST_INTERVAL_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	if allowPrivateFetch() {
		return 15 * time.Millisecond
	}
	return 200 * time.Millisecond
}

// Wait blocks politely so consecutive requests to the same host respect a minimum interval.
func (hp *HostPacer) Wait(ctx context.Context, host string) error {
	interval := minHostInterval()
	if interval <= 0 || host == "" {
		return nil
	}
	key := strings.ToLower(host)

	hp.mu.Lock()
	now := time.Now()
	nextAllowed := now
	if prev, ok := hp.lastSeen[key]; ok {
		if candidate := prev.Add(interval); candidate.After(now) {
			nextAllowed = candidate
		}
	}
	hp.lastSeen[key] = nextAllowed
	waitDur := nextAllowed.Sub(now)
	hp.mu.Unlock()

	if waitDur <= 0 {
		return nil
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ConsumeHostQuota atomically enforces and increments scout_quotas (<tenant_id>:<host>:<YYYY-MM-DD>).
func ConsumeHostQuota(ctx context.Context, db *gorm.DB, tenantID int, host string, dailyLimit int) (int, error) {
	if dailyLimit <= 0 {
		dailyLimit = 50
	}
	cleanHost := strings.ToLower(strings.TrimSpace(host))
	day := time.Now().UTC().Format("2006-01-02")
	quotaKey := fmt.Sprintf("%d:%s:%s", tenantID, cleanHost, day)

	var newCount int
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var q ScoutQuota
		fErr := tx.Where("quota_key = ?", quotaKey).First(&q).Error
		if fErr != nil && !errors.Is(fErr, gorm.ErrRecordNotFound) {
			return fErr
		}
		if errors.Is(fErr, gorm.ErrRecordNotFound) {
			q = ScoutQuota{
				QuotaKey:  quotaKey,
				ReqCount:  1,
				UpdatedAt: time.Now().UTC(),
			}
			newCount = 1
			return tx.Create(&q).Error
		}
		if q.ReqCount >= dailyLimit {
			return &ComplianceBlockError{
				Status:     "daily_quota_exceeded",
				Code:       "quota_exceeded",
				Reason:     fmt.Sprintf("daily host quota exhausted for %s (%d/%d)", cleanHost, q.ReqCount, dailyLimit),
				Diagnostic: fmt.Sprintf("当前租户今日对域名 %s 的礼貌采集配额已达上限（%d/%d），请明日再试或在采集源策略中调高日配额。", cleanHost, q.ReqCount, dailyLimit),
				HTTPStatus: http.StatusTooManyRequests,
				Cause:      ErrQuotaExceeded,
			}
		}
		newCount = q.ReqCount + 1
		return tx.Model(&ScoutQuota{}).
			Where("quota_key = ?", quotaKey).
			Updates(map[string]any{
				"req_count":  newCount,
				"updated_at": time.Now().UTC(),
			}).Error
	})
	return newCount, err
}
