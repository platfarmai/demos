package main

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
)

const (
	configNamespace = "desk"
	configCacheTTL  = 30 * time.Second
	defaultAIModel  = "gpt-4o-mini"
)

type DeskRuntimeConfig struct {
	RequireProofOnDeliver bool   `json:"requireProofOnDeliver"`
	RelayURL              string `json:"relayUrl"`
	PayURL                string `json:"payUrl"`
	RagURL                string `json:"ragUrl"`
	AIURL                 string `json:"aiUrl"`
	RealtimeURL           string `json:"realtimeUrl"`
	RagKBID               int64  `json:"ragKbId"`
	AIModel               string `json:"aiModel"`
	Source                string `json:"source"` // "svc-config" | "env"
	ConfigVersion         int64  `json:"configVersion"`
}

type DeskConfigProvider struct {
	pfc *pfclient.Client
	now func() time.Time

	mu        sync.RWMutex
	cached    DeskRuntimeConfig
	expiresAt time.Time
}

func newDeskConfigProvider(pfc *pfclient.Client) *DeskConfigProvider {
	return &DeskConfigProvider{
		pfc: pfc,
		now: time.Now,
	}
}

func (p *DeskConfigProvider) Invalidate() {
	p.mu.Lock()
	p.expiresAt = time.Time{}
	p.mu.Unlock()
}

func (p *DeskConfigProvider) Get(ctx context.Context) DeskRuntimeConfig {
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

func (p *DeskConfigProvider) load(ctx context.Context) DeskRuntimeConfig {
	cfg := DeskRuntimeConfig{
		RequireProofOnDeliver: parseBoolEnv("DESK_REQUIRE_PROOF", true),
		RelayURL:              strings.TrimRight(strings.TrimSpace(os.Getenv("DESK_RELAY_URL")), "/"),
		PayURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("DESK_PAY_URL")), "/"),
		RagURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("DESK_RAG_URL")), "/"),
		AIURL:                 strings.TrimRight(strings.TrimSpace(os.Getenv("DESK_AI_URL")), "/"),
		RealtimeURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("DESK_REALTIME_URL")), "/"),
		RagKBID:               parseInt64Env("DESK_RAG_KB_ID", 0),
		AIModel:               firstNonEmpty(os.Getenv("DESK_AI_MODEL"), defaultAIModel),
		Source:                "env",
	}

	if p.pfc != nil {
		fetchCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		if kv, ver, err := p.pfc.ConfigNamespace(fetchCtx, configNamespace); err == nil && len(kv) > 0 {
			cfg.Source = "svc-config"
			cfg.ConfigVersion = ver

			if v := firstNonEmpty(kv["desk.require_proof_on_deliver"], kv["require_proof_on_deliver"], kv["DESK_REQUIRE_PROOF"]); v != "" {
				if b, ok := parseBoolStrict(v); ok {
					cfg.RequireProofOnDeliver = b
				}
			}
			if v := firstNonEmpty(kv["desk.relay_url"], kv["relay_url"], kv["DESK_RELAY_URL"]); v != "" {
				cfg.RelayURL = strings.TrimRight(v, "/")
			}
			if v := firstNonEmpty(kv["desk.pay_url"], kv["pay_url"], kv["DESK_PAY_URL"]); v != "" {
				cfg.PayURL = strings.TrimRight(v, "/")
			}
			if v := firstNonEmpty(kv["desk.rag_url"], kv["rag_url"], kv["DESK_RAG_URL"]); v != "" {
				cfg.RagURL = strings.TrimRight(v, "/")
			}
			if v := firstNonEmpty(kv["desk.ai_url"], kv["ai_url"], kv["DESK_AI_URL"]); v != "" {
				cfg.AIURL = strings.TrimRight(v, "/")
			}
			if v := firstNonEmpty(kv["desk.realtime_url"], kv["realtime_url"], kv["DESK_REALTIME_URL"]); v != "" {
				cfg.RealtimeURL = strings.TrimRight(v, "/")
			}
			if v := firstNonEmpty(kv["desk.rag_kb_id"], kv["rag_kb_id"], kv["DESK_RAG_KB_ID"]); v != "" {
				if n, nErr := strconv.ParseInt(v, 10, 64); nErr == nil && n >= 0 {
					cfg.RagKBID = n
				}
			}
			if v := firstNonEmpty(kv["desk.ai_model"], kv["ai_model"], kv["DESK_AI_MODEL"]); v != "" {
				cfg.AIModel = v
			}
		}
	}

	return cfg
}

func parseBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if b, ok := parseBoolStrict(raw); ok {
		return b
	}
	return fallback
}

func parseBoolStrict(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func parseInt64Env(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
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
