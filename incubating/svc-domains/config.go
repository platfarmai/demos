package main

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
)

const (
	defaultConfigNamespace = "domains"
	defaultConfigTTL       = 30 * time.Second
)

// cfConfig holds the resolved Cloudflare for SaaS settings without persisting secrets in svc-domains DB.
type cfConfig struct {
	Enabled     bool
	APIToken    string
	ZoneID      string
	CNAMETarget string
	SSLMethod   string
	APIBaseURL  string
	Source      string // "svc-config" | "svc-config+env" | "env" | "unconfigured"
}

// configResolver reads dynamic Cloudflare credentials from svc-config namespace "domains"
// with a 30s TTL cache and seamless fallback to environment variables.
type configResolver struct {
	pfc       *pfclient.Client
	namespace string
	ttl       time.Duration
	nowFn     func() time.Time

	mu           sync.RWMutex
	fetchedAt    time.Time
	cached       cfConfig
	cachedClient *cfClient
}

func newConfigResolver(pfc *pfclient.Client) *configResolver {
	return &configResolver{
		pfc:       pfc,
		namespace: defaultConfigNamespace,
		ttl:       defaultConfigTTL,
		nowFn:     time.Now,
	}
}

// Invalidate forces the next Resolve call to fetch fresh config from svc-config / env.
func (r *configResolver) Invalidate() {
	r.mu.Lock()
	r.fetchedAt = time.Time{}
	r.cached = cfConfig{}
	r.cachedClient = nil
	r.mu.Unlock()
}

// Resolve returns the active Cloudflare config and client (nil when unconfigured).
func (r *configResolver) Resolve(ctx context.Context) (cfConfig, *cfClient) {
	now := r.nowFn()
	r.mu.RLock()
	if !r.fetchedAt.IsZero() && now.Sub(r.fetchedAt) < r.ttl {
		cfg, cli := r.cached, r.cachedClient
		r.mu.RUnlock()
		return cfg, cli
	}
	r.mu.RUnlock()

	cfg := r.loadFresh(ctx)
	cli := newCFClient(cfg.APIToken, cfg.ZoneID, cfg.APIBaseURL, cfg.CNAMETarget, cfg.SSLMethod)
	cfg.Enabled = cli != nil
	if cli != nil {
		cfg.CNAMETarget = cli.cnameTarget
		cfg.SSLMethod = cli.sslMethod
		cfg.APIBaseURL = cli.baseURL
	} else {
		cfg.Source = "unconfigured"
	}

	r.mu.Lock()
	r.cached = cfg
	r.cachedClient = cli
	r.fetchedAt = r.nowFn()
	r.mu.Unlock()

	return cfg, cli
}

func (r *configResolver) loadFresh(ctx context.Context) cfConfig {
	var remote map[string]string
	if r.pfc != nil {
		fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		kv, _, err := r.pfc.ConfigNamespace(fctx, r.namespace)
		cancel()
		if err == nil && len(kv) > 0 {
			remote = kv
		}
	}

	pick := func(cfgKey, envKey string) (val string, fromConfig bool) {
		if remote != nil {
			if v := strings.TrimSpace(remote[cfgKey]); v != "" {
				return v, true
			}
		}
		return strings.TrimSpace(os.Getenv(envKey)), false
	}

	token, tokFromCfg := pick("cf_api_token", "CF_API_TOKEN")
	zoneID, zoneFromCfg := pick("cf_zone_id", "CF_ZONE_ID")
	cnameTarget, cnameFromCfg := pick("cf_cname_target", "CF_CNAME_TARGET")
	sslMethod, sslFromCfg := pick("cf_ssl_method", "CF_SSL_METHOD")
	apiBaseURL, baseFromCfg := pick("cf_api_base_url", "CF_API_BASE_URL")

	if sslMethod == "" {
		sslMethod = "http"
	}
	sslMethod = strings.ToLower(sslMethod)
	if sslMethod != "txt" {
		sslMethod = "http"
	}

	source := "unconfigured"
	if token != "" && zoneID != "" {
		switch {
		case tokFromCfg && zoneFromCfg:
			source = "svc-config"
		case tokFromCfg || zoneFromCfg || cnameFromCfg || sslFromCfg || baseFromCfg:
			source = "svc-config+env"
		default:
			source = "env"
		}
	}

	return cfConfig{
		Enabled:     token != "" && zoneID != "",
		APIToken:    token,
		ZoneID:      zoneID,
		CNAMETarget: strings.TrimSuffix(strings.ToLower(cnameTarget), "."),
		SSLMethod:   sslMethod,
		APIBaseURL:  strings.TrimRight(apiBaseURL, "/"),
		Source:      source,
	}
}
