package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
)

const (
	defaultConfigNamespace = "relay"
	defaultConfigTTL       = 30 * time.Second
)

type relayConfig struct {
	LiveChatSecret    string
	ForwardHMACSecret string
	ConnectURL        string
	RealtimeURL       string
	PublicBase        string
	ArchiveMedia      bool
	Source            string // "svc-config" | "svc-config+env" | "env" | "ephemeral"
}

// configResolver reads dynamic relay settings from svc-config namespace "relay"
// with a 30s TTL cache and fallback to environment variables.
type configResolver struct {
	pfc             *pfclient.Client
	namespace       string
	ttl             time.Duration
	nowFn           func() time.Time
	ephemeralSecret string

	mu        sync.RWMutex
	fetchedAt time.Time
	cached    relayConfig
}

func newConfigResolver(pfc *pfclient.Client) *configResolver {
	var buf [32]byte
	_, _ = rand.Read(buf[:])
	return &configResolver{
		pfc:             pfc,
		namespace:       defaultConfigNamespace,
		ttl:             defaultConfigTTL,
		nowFn:           time.Now,
		ephemeralSecret: hex.EncodeToString(buf[:]),
	}
}

func (r *configResolver) Invalidate() {
	r.mu.Lock()
	r.fetchedAt = time.Time{}
	r.cached = relayConfig{}
	r.mu.Unlock()
}

func (r *configResolver) Resolve(ctx context.Context) relayConfig {
	now := r.nowFn()
	r.mu.RLock()
	if !r.fetchedAt.IsZero() && now.Sub(r.fetchedAt) < r.ttl {
		cfg := r.cached
		r.mu.RUnlock()
		return cfg
	}
	r.mu.RUnlock()

	cfg := r.loadFresh(ctx)
	r.mu.Lock()
	r.cached = cfg
	r.fetchedAt = r.nowFn()
	r.mu.Unlock()
	return cfg
}

func (r *configResolver) loadFresh(ctx context.Context) relayConfig {
	var remote map[string]string
	if r.pfc != nil {
		fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		kv, _, err := r.pfc.ConfigNamespace(fctx, r.namespace)
		cancel()
		if err == nil && len(kv) > 0 {
			remote = kv
		}
	}

	pick := func(cfgKey, envKey string) (string, bool) {
		if remote != nil {
			if v := strings.TrimSpace(remote[cfgKey]); v != "" {
				return v, true
			}
		}
		return strings.TrimSpace(os.Getenv(envKey)), false
	}

	liveSecret, liveFromCfg := pick("livechat_hmac_secret", "RELAY_LIVECHAT_SECRET")
	fwdSecret, fwdFromCfg := pick("forward_hmac_secret", "RELAY_FORWARD_HMAC_SECRET")
	connectURL, connFromCfg := pick("connect_url", "RELAY_CONNECT_URL")
	realtimeURL, rtFromCfg := pick("realtime_url", "RELAY_REALTIME_URL")
	publicBase, pubFromCfg := pick("public_base", "RELAY_PUBLIC_BASE")
	archiveRaw, archFromCfg := pick("archive_media", "RELAY_ARCHIVE_MEDIA")

	source := "env"
	anyCfg := liveFromCfg || fwdFromCfg || connFromCfg || rtFromCfg || pubFromCfg || archFromCfg
	if liveFromCfg {
		source = "svc-config"
	} else if anyCfg {
		source = "svc-config+env"
	}

	if liveSecret == "" {
		liveSecret = r.ephemeralSecret
		if !anyCfg {
			source = "ephemeral"
		}
	}
	if fwdSecret == "" {
		fwdSecret = liveSecret
	}

	archiveMedia := strings.EqualFold(archiveRaw, "true") || archiveRaw == "1" || strings.EqualFold(archiveRaw, "yes")

	return relayConfig{
		LiveChatSecret:    liveSecret,
		ForwardHMACSecret: fwdSecret,
		ConnectURL:        strings.TrimRight(connectURL, "/"),
		RealtimeURL:       strings.TrimRight(realtimeURL, "/"),
		PublicBase:        strings.TrimRight(publicBase, "/"),
		ArchiveMedia:      archiveMedia,
		Source:            source,
	}
}
