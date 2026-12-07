package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultAgentVersion     = "0.1.0"
	defaultAgentConcurrency = 64
	defaultAgentMinBackoff  = 1 * time.Second
	defaultAgentMaxBackoff  = 30 * time.Second
)

// ExposeBinding represents an explicit named local service target bound on the Edge Agent
// (e.g. ollama -> http://127.0.0.1:11434). The Edge Agent NEVER proxies arbitrary IPs or LAN subnets.
type ExposeBinding struct {
	Name    string
	RawURL  string
	BaseURL *url.URL
}

// ParseExposeSpec validates a single "<capability>=http(s)://<host>:<port>[/prefix]" binding.
// Security rules:
//   - Capability name must match ^[a-z0-9][a-z0-9_-]{0,63}$.
//   - Scheme must be explicit http or https; userinfo, wildcards, and unspecified IPs (0.0.0.0 / ::) are rejected.
//   - Host must be loopback (127.0.0.1, ::1, localhost), host.docker.internal, or an explicit single-label local container endpoint
//     (unless EDGE_AGENT_ALLOW_EXPLICIT_HOST=1 is explicitly enabled by the edge operator).
func ParseExposeSpec(spec string) (ExposeBinding, error) {
	nameRaw, urlRaw, ok := strings.Cut(strings.TrimSpace(spec), "=")
	if !ok {
		return ExposeBinding{}, fmt.Errorf("invalid --expose %q: expected <name>=http://127.0.0.1:<port>", spec)
	}
	name := strings.ToLower(strings.TrimSpace(nameRaw))
	if !capNameRE.MatchString(name) {
		return ExposeBinding{}, fmt.Errorf("invalid capability name %q: must match ^[a-z0-9][a-z0-9_-]{0,63}$", nameRaw)
	}
	trimmedURL := strings.TrimSpace(urlRaw)
	if trimmedURL == "" || strings.ContainsAny(trimmedURL, "* \t\r\n\\") {
		return ExposeBinding{}, fmt.Errorf("invalid target URL for %q", name)
	}
	u, err := url.Parse(trimmedURL)
	if err != nil {
		return ExposeBinding{}, fmt.Errorf("invalid target URL for %q: %w", name, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ExposeBinding{}, fmt.Errorf("target %q must use explicit http:// or https:// scheme", name)
	}
	if u.Opaque != "" || u.Host == "" {
		return ExposeBinding{}, fmt.Errorf("target %q host is required", name)
	}
	if u.User != nil {
		return ExposeBinding{}, fmt.Errorf("target %q must not embed userinfo credentials in URL", name)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return ExposeBinding{}, fmt.Errorf("target %q base URL must not contain query or fragment", name)
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ExposeBinding{}, fmt.Errorf("target %q hostname is empty", name)
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		clean := addr.Unmap()
		if clean.IsUnspecified() || clean.IsMulticast() {
			return ExposeBinding{}, fmt.Errorf("target %q cannot bind unspecified/multicast IP %s", name, clean.String())
		}
		if !clean.IsLoopback() && os.Getenv("EDGE_AGENT_ALLOW_EXPLICIT_HOST") != "1" {
			return ExposeBinding{}, fmt.Errorf("target %q non-loopback IP %s blocked by zero-lateral-movement policy (bind 127.0.0.1 or set EDGE_AGENT_ALLOW_EXPLICIT_HOST=1)", name, clean.String())
		}
	} else {
		isLocalAllowed := host == "localhost" ||
			host == "host.docker.internal" ||
			!strings.Contains(host, ".") // local Docker compose service name on the edge host
		if !isLocalAllowed && os.Getenv("EDGE_AGENT_ALLOW_EXPLICIT_HOST") != "1" {
			return ExposeBinding{}, fmt.Errorf("target %q non-local hostname %q blocked by zero-lateral-movement policy", name, host)
		}
	}

	u.Scheme = scheme
	u.Path = cleanLockedSubpath(u.Path)
	if u.Path == "/" {
		u.Path = ""
	}
	u.RawPath = ""

	return ExposeBinding{
		Name:    name,
		RawURL:  u.String(),
		BaseURL: u,
	}, nil
}

func ParseExposeList(specs []string) (map[string]ExposeBinding, error) {
	if len(specs) == 0 {
		return nil, errors.New("at least one --expose <name>=http://127.0.0.1:<port> binding is required")
	}
	out := make(map[string]ExposeBinding, len(specs))
	for _, s := range specs {
		if strings.TrimSpace(s) == "" {
			continue
		}
		b, err := ParseExposeSpec(s)
		if err != nil {
			return nil, err
		}
		out[b.Name] = b
	}
	if len(out) == 0 {
		return nil, errors.New("at least one valid --expose binding is required")
	}
	return out, nil
}

// cleanLockedSubpath strips any "." / ".." traversal segments, backslashes, and control characters
// so incoming subpath strings can NEVER escape the pre-bound target base path.
func cleanLockedSubpath(rawPath string) string {
	cleaned := strings.ReplaceAll(rawPath, "\\", "/")
	var safe strings.Builder
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if ch >= 0x20 && ch != 0x7f {
			safe.WriteByte(ch)
		}
	}
	parts := strings.Split(safe.String(), "/")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || trimmed == "." || trimmed == ".." {
			continue
		}
		// Also decode percent-encoded traversal (%2e%2e) so encoded dot-segments are stripped too.
		if decoded, err := url.PathUnescape(trimmed); err == nil {
			dTrim := strings.TrimSpace(decoded)
			if dTrim == "." || dTrim == ".." || strings.Contains(dTrim, "/") || strings.Contains(dTrim, "\\") {
				continue
			}
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return "/"
	}
	return "/" + strings.Join(kept, "/")
}

func joinLockedPath(basePrefix, incomingPath string) string {
	sub := cleanLockedSubpath(incomingPath)
	if basePrefix == "" || basePrefix == "/" {
		return sub
	}
	bp := "/" + strings.Trim(basePrefix, "/")
	if sub == "/" {
		if strings.HasSuffix(incomingPath, "/") {
			return bp + "/"
		}
		return bp
	}
	return bp + sub
}

func sanitizeQueryString(rawQuery string) string {
	return strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(strings.TrimPrefix(strings.TrimSpace(rawQuery), "?"))
}

// ── EdgeAgent Runtime ───────────────────────────────────────────────

type EdgeAgentConfig struct {
	HubURL       string
	Token        string
	AgentVersion string
	ExposeSpecs  []string
	TLSConfig    *tls.Config
	Concurrency  int
	MinBackoff   time.Duration
	MaxBackoff   time.Duration
	Logger       *log.Logger
}

type EdgeAgent struct {
	cfg        EdgeAgentConfig
	targets    map[string]ExposeBinding
	targetKeys []string
	httpClient *http.Client
	sem        chan struct{}

	readyCh   chan struct{}
	readyOnce sync.Once

	mu         sync.RWMutex
	allowedSet map[string]bool
	hasAllowed bool
}

func NewEdgeAgent(cfg EdgeAgentConfig) (*EdgeAgent, error) {
	if strings.TrimSpace(cfg.HubURL) == "" {
		return nil, errors.New("--hub websocket URL is required")
	}
	tok := strings.TrimSpace(cfg.Token)
	if !strings.HasPrefix(tok, edgeTokenPrefix) {
		return nil, errors.New("--token must start with pf_edge_")
	}
	targets, err := ParseExposeList(cfg.ExposeSpecs)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(targets))
	for k := range targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if strings.TrimSpace(cfg.AgentVersion) == "" {
		cfg.AgentVersion = defaultAgentVersion
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultAgentConcurrency
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = defaultAgentMinBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultAgentMaxBackoff
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "[svc-edge-agent] ", log.LstdFlags)
	}
	cfg.Token = tok

	// Local HTTP transport NEVER uses external HTTP_PROXY and NEVER follows HTTP redirects
	// (preventing local 302 redirect pivoting into internal corporate/campus LANs).
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	localClient := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &EdgeAgent{
		cfg:        cfg,
		targets:    targets,
		targetKeys: keys,
		httpClient: localClient,
		sem:        make(chan struct{}, cfg.Concurrency),
		readyCh:    make(chan struct{}),
		allowedSet: make(map[string]bool),
	}, nil
}

// Ready returns a channel closed once the EdgeAgent completes its first WebSocket hello_ack handshake.
func (a *EdgeAgent) Ready() <-chan struct{} {
	return a.readyCh
}

// Run maintains a persistent outbound WebSocket tunnel to Hub, reconnecting with jittered
// exponential backoff (1s -> 30s) until ctx is canceled.
func (a *EdgeAgent) Run(ctx context.Context) error {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		connectedAt := time.Now()
		err := a.serveSingleSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(connectedAt) > 10*time.Second {
			attempt = 0
		}
		wait := computeJitteredBackoff(attempt, a.cfg.MinBackoff, a.cfg.MaxBackoff)
		attempt++
		a.cfg.Logger.Printf("tunnel disconnected (%v); reconnecting in %s", err, wait.Round(time.Millisecond))

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func computeJitteredBackoff(attempt int, minDur, maxDur time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	base := minDur * time.Duration(1<<attempt)
	if base > maxDur || base <= 0 {
		base = maxDur
	}
	// Apply +-20% CSPRNG jitter so fleet reconnects never synchronize into a thundering herd.
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	frac := float64(binary.BigEndian.Uint32(rnd[:])) / float64(^uint32(0)) // [0.0, 1.0]
	factor := 0.8 + 0.4*frac                                              // [0.8, 1.2]
	jittered := time.Duration(float64(base) * factor)
	if jittered < minDur/2 {
		jittered = minDur / 2
	}
	if jittered > maxDur {
		jittered = maxDur
	}
	return jittered
}

// serveSingleSession dials Hub once, sends hello, and multiplexes ping/pong + http_req until socket close.
func (a *EdgeAgent) serveSingleSession(ctx context.Context) error {
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer "+a.cfg.Token)
	hdr.Set("X-PF-Edge-Token", a.cfg.Token)

	ws, resp, err := dialWebSocket(ctx, a.cfg.HubURL, hdr, a.cfg.TLSConfig)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	defer ws.Close()

	// Ensure context cancellation unblocks ws.ReadJSON immediately.
	doneSession := make(chan struct{})
	defer close(doneSession)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.sendCloseCode(1000)
			ws.Close()
		case <-doneSession:
		}
	}()

	// Send initial hello frame declaring ONLY logical capability names (never internal LAN IPs).
	if err := ws.WriteJSON(TunnelEnvelope{
		Type:         "hello",
		AgentVersion: a.cfg.AgentVersion,
		Targets:      a.targetKeys,
	}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		var env TunnelEnvelope
		if err := ws.ReadJSON(90*time.Second, &env); err != nil {
			return err
		}

		switch env.Type {
		case "hello_ack":
			allow := make(map[string]bool, len(env.Allowed))
			for _, cp := range env.Allowed {
				allow[strings.ToLower(strings.TrimSpace(cp))] = true
			}
			a.mu.Lock()
			a.allowedSet = allow
			a.hasAllowed = true
			a.mu.Unlock()

			a.readyOnce.Do(func() {
				close(a.readyCh)
			})
			a.cfg.Logger.Printf("connected to hub as node=%s allowed=%v", env.NodeKey, env.Allowed)

		case "ping":
			if err := ws.WriteJSON(TunnelEnvelope{
				Type:         "pong",
				PingID:       env.PingID,
				SentAtUnixMs: env.SentAtUnixMs,
			}); err != nil {
				return err
			}

		case "revoke":
			return fmt.Errorf("revoked by hub: %s", env.Error)

		case "http_req":
			if env.ReqID == "" {
				continue
			}
			reqCopy := env
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case a.sem <- struct{}{}:
					defer func() { <-a.sem }()
				case <-ctx.Done():
					return
				case <-doneSession:
					return
				}
				respEnv := a.executeLocalHTTP(ctx, reqCopy)
				_ = ws.WriteJSON(respEnv)
			}()
		}
	}
}

func (a *EdgeAgent) executeLocalHTTP(parentCtx context.Context, env TunnelEnvelope) TunnelEnvelope {
	capName := strings.ToLower(strings.TrimSpace(env.Capability))
	binding, exists := a.targets[capName]
	if !exists {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusForbidden,
			Error:  "capability not exposed on edge agent",
		}
	}

	a.mu.RLock()
	allowed := !a.hasAllowed || a.allowedSet[capName]
	a.mu.RUnlock()
	if !allowed {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusForbidden,
			Error:  "capability not approved by hub policy",
		}
	}

	var reqBody []byte
	if env.BodyB64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(env.BodyB64)
		if err != nil {
			return TunnelEnvelope{
				Type:   "http_resp",
				ReqID:  env.ReqID,
				Status: http.StatusBadRequest,
				Error:  "invalid base64 request body",
			}
		}
		if len(decoded) > maxEdgeBodyBytes {
			return TunnelEnvelope{
				Type:   "http_resp",
				ReqID:  env.ReqID,
				Status: http.StatusRequestEntityTooLarge,
				Error:  "request body exceeds 8 MiB limit",
			}
		}
		reqBody = decoded
	}

	// Strict URL host/prefix locking: clone pre-bound BaseURL struct directly so incoming
	// path/query strings can NEVER alter Scheme, Host, or Userinfo.
	lockedURL := *binding.BaseURL
	lockedURL.Opaque = ""
	lockedURL.User = nil
	lockedURL.Path = joinLockedPath(binding.BaseURL.Path, env.Path)
	lockedURL.RawPath = ""
	lockedURL.RawQuery = sanitizeQueryString(env.Query)
	lockedURL.Fragment = ""

	if lockedURL.Scheme != binding.BaseURL.Scheme || lockedURL.Host != binding.BaseURL.Host {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusForbidden,
			Error:  "origin lock violation blocked",
		}
	}

	timeout := time.Duration(env.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultInvokeTimeout
	} else if timeout > maxInvokeTimeout {
		timeout = maxInvokeTimeout
	}

	reqCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	method := strings.ToUpper(strings.TrimSpace(env.Method))
	if method == "" {
		method = http.MethodGet
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, method, lockedURL.String(), bytes.NewReader(reqBody))
	if err != nil {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusBadRequest,
			Error:  "build local request failed: " + err.Error(),
		}
	}

	// Defense-in-depth: re-strip platform credentials/hop-by-hop headers on the edge side too.
	for k, vals := range env.Headers {
		if isSensitiveOrHopHeader(k) {
			continue
		}
		for _, v := range vals {
			httpReq.Header.Add(k, strings.NewReplacer("\r", "", "\n", "").Replace(v))
		}
	}

	resp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusBadGateway,
			Error:  "local target unreachable: " + err.Error(),
		}
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxEdgeBodyBytes+1))
	if err != nil {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusBadGateway,
			Error:  "read local target response failed: " + err.Error(),
		}
	}
	if len(respBytes) > maxEdgeBodyBytes {
		return TunnelEnvelope{
			Type:   "http_resp",
			ReqID:  env.ReqID,
			Status: http.StatusBadGateway,
			Error:  "local target response exceeds 8 MiB limit",
		}
	}

	var outB64 string
	if len(respBytes) > 0 {
		outB64 = base64.StdEncoding.EncodeToString(respBytes)
	}

	return TunnelEnvelope{
		Type:    "http_resp",
		ReqID:   env.ReqID,
		Status:  resp.StatusCode,
		Headers: sanitizeInboundResponseHeaders(resp.Header),
		BodyB64: outB64,
	}
}
