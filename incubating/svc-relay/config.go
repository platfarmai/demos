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

	// Feishu group-thread bidirectional bridge (stored encrypted in svc-config namespace "relay", env fallback).
	FeishuEnabled           bool
	FeishuAppID             string
	FeishuAppSecret         string
	FeishuChatID            string
	FeishuVerificationToken string
	FeishuEncryptKey        string
	FeishuDeskURL           string
	FeishuAPIBase           string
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

	feishuEnabledRaw, fsEnCfg := pick("feishu_enabled", "RELAY_FEISHU_ENABLED")
	feishuAppID, fsAppCfg := pick("feishu_app_id", "RELAY_FEISHU_APP_ID")
	feishuAppSecret, fsSecCfg := pick("feishu_app_secret", "RELAY_FEISHU_APP_SECRET")
	feishuChatID, fsChatCfg := pick("feishu_chat_id", "RELAY_FEISHU_CHAT_ID")
	feishuVerifyTok, fsTokCfg := pick("feishu_verification_token", "RELAY_FEISHU_VERIFICATION_TOKEN")
	feishuEncKey, fsEncCfg := pick("feishu_encrypt_key", "RELAY_FEISHU_ENCRYPT_KEY")
	feishuDeskURL, fsDeskCfg := pick("feishu_desk_url", "RELAY_FEISHU_DESK_URL")
	feishuAPIBase, _ := pick("feishu_api_base", "RELAY_FEISHU_API_BASE")

	source := "env"
	anyCfg := liveFromCfg || fwdFromCfg || connFromCfg || rtFromCfg || pubFromCfg || archFromCfg ||
		fsEnCfg || fsAppCfg || fsSecCfg || fsChatCfg || fsTokCfg || fsEncCfg || fsDeskCfg
	if liveFromCfg || fsAppCfg {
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
	feishuEnabled := strings.EqualFold(feishuEnabledRaw, "true") || feishuEnabledRaw == "1" || strings.EqualFold(feishuEnabledRaw, "yes")
	if feishuEnabledRaw == "" && feishuAppID != "" && feishuAppSecret != "" && feishuChatID != "" {
		feishuEnabled = true
	}
	if feishuAPIBase == "" {
		feishuAPIBase = "https://open.feishu.cn"
	}
	if feishuDeskURL == "" && publicBase != "" {
		feishuDeskURL = strings.TrimRight(publicBase, "/") + "/api/desk/console/"
	}

	return relayConfig{
		LiveChatSecret:          liveSecret,
		ForwardHMACSecret:       fwdSecret,
		ConnectURL:              strings.TrimRight(connectURL, "/"),
		RealtimeURL:             strings.TrimRight(realtimeURL, "/"),
		PublicBase:              strings.TrimRight(publicBase, "/"),
		ArchiveMedia:            archiveMedia,
		Source:                  source,
		FeishuEnabled:           feishuEnabled,
		FeishuAppID:             feishuAppID,
		FeishuAppSecret:         feishuAppSecret,
		FeishuChatID:            feishuChatID,
		FeishuVerificationToken: feishuVerifyTok,
		FeishuEncryptKey:        feishuEncKey,
		FeishuDeskURL:           feishuDeskURL,
		FeishuAPIBase:           strings.TrimRight(feishuAPIBase, "/"),
	}
}
