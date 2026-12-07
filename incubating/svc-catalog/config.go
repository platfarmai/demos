package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
)

const (
	configNamespace     = "catalog"
	configCacheTTL      = 30 * time.Second
	defaultQuoteTTLSecs = 300
	minQuoteTTLSecs     = 30
	maxQuoteTTLSecs     = 3600
)

type CatalogRuntimeConfig struct {
	QuoteSecret      string
	QuoteTTL         time.Duration
	DefaultMarkupBps int
	IngestSecret     string
	Source           string // "svc-config" | "env" | "ephemeral"
	ConfigVersion    int64
}

type CatalogConfigProvider struct {
	pfc             *pfclient.Client
	ephemeralSecret string
	now             func() time.Time

	mu        sync.RWMutex
	cached    CatalogRuntimeConfig
	expiresAt time.Time
}

func newCatalogConfigProvider(pfc *pfclient.Client) *CatalogConfigProvider {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return &CatalogConfigProvider{
		pfc:             pfc,
		ephemeralSecret: hex.EncodeToString(b), // 64 hex chars (>= 32 bytes)
		now:             time.Now,
	}
}

func (p *CatalogConfigProvider) Invalidate() {
	p.mu.Lock()
	p.expiresAt = time.Time{}
	p.mu.Unlock()
}

func (p *CatalogConfigProvider) Get(ctx context.Context) CatalogRuntimeConfig {
	p.mu.RLock()
	if !p.expiresAt.IsZero() && p.now().Before(p.expiresAt) {
		cfg := p.cached
		p.mu.RUnlock()
		return cfg
	}
	p.mu.RUnlock()

	cfg := p.load(ctx)

	p.mu.Lock()
	p.cached = cfg
	p.expiresAt = p.now().Add(configCacheTTL)
	p.mu.Unlock()
	return cfg
}

func (p *CatalogConfigProvider) Signer(ctx context.Context) (*quoteSigner, CatalogRuntimeConfig, error) {
	cfg := p.Get(ctx)
	s, err := newQuoteSigner(cfg.QuoteSecret, cfg.QuoteTTL)
	if err != nil {
		return nil, cfg, err
	}
	s.now = p.now
	return s, cfg, nil
}

func (p *CatalogConfigProvider) load(ctx context.Context) CatalogRuntimeConfig {
	cfg := CatalogRuntimeConfig{
		QuoteSecret:      strings.TrimSpace(os.Getenv("CATALOG_QUOTE_SECRET")),
		QuoteTTL:         time.Duration(parseIntEnv("CATALOG_QUOTE_TTL_SECONDS", defaultQuoteTTLSecs)) * time.Second,
		DefaultMarkupBps: parseIntEnv("CATALOG_DEFAULT_MARKUP_BPS", 0),
		IngestSecret:     strings.TrimSpace(os.Getenv("CATALOG_INGEST_SECRET")),
		Source:           "env",
	}

	if p.pfc != nil {
		fetchCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		if kv, ver, err := p.pfc.ConfigNamespace(fetchCtx, configNamespace); err == nil && len(kv) > 0 {
			cfg.Source = "svc-config"
			cfg.ConfigVersion = ver
			if v := firstNonEmpty(kv["quote_secret"], kv["CATALOG_QUOTE_SECRET"]); len(v) >= minSecretBytes {
				cfg.QuoteSecret = v
			}
			if v := firstNonEmpty(kv["quote_ttl_seconds"], kv["CATALOG_QUOTE_TTL_SECONDS"]); v != "" {
				if n, nErr := strconv.Atoi(strings.TrimSpace(v)); nErr == nil && n > 0 {
					cfg.QuoteTTL = time.Duration(n) * time.Second
				}
			}
			if v := firstNonEmpty(kv["default_markup_bps"], kv["CATALOG_DEFAULT_MARKUP_BPS"]); v != "" {
				if n, nErr := strconv.Atoi(strings.TrimSpace(v)); nErr == nil && validateAdjustBps(n) == nil {
					cfg.DefaultMarkupBps = n
				}
			}
			if v := firstNonEmpty(kv["ingest_secret"], kv["CATALOG_INGEST_SECRET"]); v != "" {
				cfg.IngestSecret = v
			}
		}
	}

	ttlSecs := int(cfg.QuoteTTL / time.Second)
	if ttlSecs < minQuoteTTLSecs {
		ttlSecs = minQuoteTTLSecs
	}
	if ttlSecs > maxQuoteTTLSecs {
		ttlSecs = maxQuoteTTLSecs
	}
	cfg.QuoteTTL = time.Duration(ttlSecs) * time.Second

	if validateAdjustBps(cfg.DefaultMarkupBps) != nil {
		cfg.DefaultMarkupBps = 0
	}

	if len(cfg.QuoteSecret) < minSecretBytes {
		cfg.QuoteSecret = p.ephemeralSecret
		if cfg.Source != "svc-config" {
			cfg.Source = "ephemeral"
		}
		log.Printf("svc-catalog: CATALOG_QUOTE_SECRET not set (or <32 bytes); using ephemeral dev secret")
	}
	return cfg
}

func parseIntEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
