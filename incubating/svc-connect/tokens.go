package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const proactiveRefreshWindow = 300 * time.Second

type tokenFlightCall struct {
	done chan struct{}
	res  *TokenResult
	err  error
}

// TokenManager provides DB-backed + per-(tenant_id, app_key) single-flight shared token caching
// to eliminate multi-service token mutual invalidation across WeChat/WeCom/Feishu.
type TokenManager struct {
	db       *gorm.DB
	secrets  SecretResolver
	directHC *http.Client
	proxyHC  *http.Client
	nowFunc  func() time.Time

	mu      sync.Mutex
	flights map[string]*tokenFlightCall
}

func NewTokenManager(db *gorm.DB, secrets SecretResolver) *TokenManager {
	return &TokenManager{
		db:       db,
		secrets:  secrets,
		directHC: newUpstreamHTTPClient(false),
		proxyHC:  newUpstreamHTTPClient(true),
		nowFunc:  func() time.Time { return time.Now().UTC() },
		flights:  make(map[string]*tokenFlightCall),
	}
}

func newUpstreamHTTPClient(_ bool) *http.Client {
	return pfnet.NewSafeExternalClient(20 * time.Second)
}

func (m *TokenManager) httpClientFor(provider string) *http.Client {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderWeChatMP, ProviderWeCom:
		return m.directHC
	default:
		return m.proxyHC
	}
}

func (m *TokenManager) now() time.Time {
	if m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now().UTC()
}

// GetToken fetches a valid shared access token for app.
// Concurrent callers for the same (tenant_id, app_key) coalesce onto a single upstream call.
func (m *TokenManager) GetToken(ctx context.Context, app *ConnectorApp, forceRefresh bool) (*TokenResult, error) {
	if app == nil {
		return nil, errors.New("connector app not found")
	}
	app.Hydrate()
	if !app.Enabled {
		return nil, fmt.Errorf("connector app %q is disabled", app.AppKey)
	}

	// Discord uses a static bot_token credential stored in svc-config.
	// Never persist static credentials into connect_token_cache.
	if app.Provider == ProviderDiscord {
		sec, err := m.secrets.Resolve(ctx, app)
		if err != nil {
			return nil, err
		}
		botTok := strings.TrimSpace(sec["bot_token"])
		if botTok == "" {
			return nil, fmt.Errorf("discord app %q missing bot_token in svc-config namespace %q", app.AppKey, app.ConfigNamespace)
		}
		now := m.now()
		exp := now.Add(24 * time.Hour)
		return &TokenResult{
			AccessToken: botTok,
			ExpiresAt:   exp,
			ExpiresIn:   int64(exp.Sub(now).Seconds()),
			Cached:      !forceRefresh,
			Provider:    app.Provider,
			Version:     1,
		}, nil
	}

	// Fast path: check DB cache when not forcing refresh.
	if !forceRefresh {
		if cached, ok := m.loadValidCachedToken(ctx, app); ok {
			return cached, nil
		}
	}

	flightKey := fmt.Sprintf("%d:%s", app.TenantID, app.AppKey)
	m.mu.Lock()
	if existing, ok := m.flights[flightKey]; ok {
		m.mu.Unlock()
		select {
		case <-existing.done:
			if existing.err != nil {
				return nil, existing.err
			}
			cp := *existing.res
			cp.ExpiresIn = maxInt64(0, int64(cp.ExpiresAt.Sub(m.now()).Seconds()))
			return &cp, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &tokenFlightCall{done: make(chan struct{})}
	m.flights[flightKey] = call
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.flights, flightKey)
		m.mu.Unlock()
		close(call.done)
	}()

	// Double-check cache as the single-flight leader in case another caller/replica just refreshed it.
	if !forceRefresh {
		if cached, ok := m.loadValidCachedToken(ctx, app); ok {
			call.res = cached
			return cached, nil
		}
	}

	// Fetch fresh token from upstream provider using a background-detached timeout so one caller cancelling
	// does not break coalesced waiters.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()

	accessToken, ttlSec, err := m.fetchUpstreamToken(fetchCtx, app)
	if err != nil {
		call.err = err
		return nil, err
	}
	if ttlSec <= 0 {
		ttlSec = 7200
	}

	now := m.now()
	expiresAt := now.Add(time.Duration(ttlSec) * time.Second)
	ver, err := m.upsertCachedToken(fetchCtx, app.TenantID, app.AppKey, accessToken, expiresAt, now)
	if err != nil {
		call.err = err
		return nil, err
	}

	res := &TokenResult{
		AccessToken: accessToken,
		ExpiresAt:   expiresAt,
		ExpiresIn:   maxInt64(0, int64(expiresAt.Sub(now).Seconds())),
		Cached:      false,
		Provider:    app.Provider,
		Version:     ver,
	}
	call.res = res
	cp := *res
	return &cp, nil
}

func (m *TokenManager) loadValidCachedToken(ctx context.Context, app *ConnectorApp) (*TokenResult, bool) {
	var row TokenCache
	err := m.db.WithContext(ctx).
		Where("tenant_id = ? AND app_key = ?", app.TenantID, app.AppKey).
		First(&row).Error
	if err != nil || strings.TrimSpace(row.AccessToken) == "" {
		return nil, false
	}
	now := m.now()
	if row.ExpiresAt.Sub(now) < proactiveRefreshWindow {
		return nil, false
	}
	return &TokenResult{
		AccessToken: row.AccessToken,
		ExpiresAt:   row.ExpiresAt,
		ExpiresIn:   maxInt64(0, int64(row.ExpiresAt.Sub(now).Seconds())),
		Cached:      true,
		Provider:    app.Provider,
		Version:     row.Version,
	}, true
}

func (m *TokenManager) upsertCachedToken(ctx context.Context, tenantID int, appKey, token string, expiresAt, refreshedAt time.Time) (int64, error) {
	var nextVer int64 = 1
	err := pform.Transaction(ctx, m.db, func(tx *gorm.DB) error {
		var existing TokenCache
		q := pform.LockForUpdate(tx.Where("tenant_id = ? AND app_key = ?", tenantID, appKey))
		findErr := q.First(&existing).Error
		if findErr == nil {
			nextVer = existing.Version + 1
			return tx.Model(&TokenCache{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"access_token": token,
					"expires_at":   expiresAt,
					"version":      nextVer,
					"refreshed_at": refreshedAt,
				}).Error
		}
		if !errors.Is(findErr, gorm.ErrRecordNotFound) {
			return findErr
		}
		rec := TokenCache{
			TenantID:    tenantID,
			AppKey:      appKey,
			AccessToken: token,
			ExpiresAt:   expiresAt,
			Version:     1,
			RefreshedAt: refreshedAt,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "app_key"}},
			DoUpdates: clause.Assignments(map[string]any{
				"access_token": token,
				"expires_at":   expiresAt,
				"version":      gorm.Expr(pform.QualifyColumn("connect_token_cache", "version") + " + 1"),
				"refreshed_at": refreshedAt,
			}),
		}).Create(&rec).Error; err != nil {
			return err
		}
		var updated TokenCache
		if err := tx.Where("tenant_id = ? AND app_key = ?", tenantID, appKey).First(&updated).Error; err == nil {
			nextVer = updated.Version
		}
		return nil
	})
	return nextVer, err
}

func (m *TokenManager) fetchUpstreamToken(ctx context.Context, app *ConnectorApp) (string, int64, error) {
	base := strings.TrimRight(strings.TrimSpace(app.APIBaseURL), "/")
	if base == "" {
		base = DefaultAPIBaseURL(app.Provider)
	}

	if app.Provider == ProviderSandbox {
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		return fmt.Sprintf("sbx_%s_%s", app.AppKey, hex.EncodeToString(rnd[:])), 7200, nil
	}
	if err := pfnet.ValidateExternalURL(base); err != nil {
		return "", 0, fmt.Errorf("invalid connector apiBaseUrl: %w", err)
	}

	sec, err := m.secrets.Resolve(ctx, app)
	if err != nil {
		return "", 0, err
	}

	hc := m.httpClientFor(app.Provider)
	switch app.Provider {
	case ProviderWeChatMP:
		appID := strings.TrimSpace(sec["app_id"])
		appSecret := strings.TrimSpace(sec["app_secret"])
		if appID == "" || appSecret == "" {
			return "", 0, fmt.Errorf("wechat_mp app %q missing app_id or app_secret in svc-config namespace %q", app.AppKey, app.ConfigNamespace)
		}
		q := url.Values{}
		q.Set("grant_type", "client_credential")
		q.Set("appid", appID)
		q.Set("secret", appSecret)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/cgi-bin/token?"+q.Encode(), nil)
		if err != nil {
			return "", 0, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return "", 0, fmt.Errorf("wechat_mp token request: %w", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		var out struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
			ErrCode     int    `json:"errcode"`
			ErrMsg      string `json:"errmsg"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", 0, fmt.Errorf("wechat_mp token decode (HTTP %d): %w", resp.StatusCode, err)
		}
		if out.ErrCode != 0 || strings.TrimSpace(out.AccessToken) == "" {
			return "", 0, fmt.Errorf("wechat_mp token error %d: %s", out.ErrCode, out.ErrMsg)
		}
		return out.AccessToken, out.ExpiresIn, nil

	case ProviderWeCom:
		corpID := strings.TrimSpace(sec["corp_id"])
		corpSecret := strings.TrimSpace(sec["corp_secret"])
		if corpID == "" || corpSecret == "" {
			return "", 0, fmt.Errorf("wecom app %q missing corp_id/app_id or corp_secret/app_secret in svc-config namespace %q", app.AppKey, app.ConfigNamespace)
		}
		q := url.Values{}
		q.Set("corpid", corpID)
		q.Set("corpsecret", corpSecret)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/cgi-bin/gettoken?"+q.Encode(), nil)
		if err != nil {
			return "", 0, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return "", 0, fmt.Errorf("wecom token request: %w", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		var out struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
			ErrCode     int    `json:"errcode"`
			ErrMsg      string `json:"errmsg"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", 0, fmt.Errorf("wecom token decode (HTTP %d): %w", resp.StatusCode, err)
		}
		if out.ErrCode != 0 || strings.TrimSpace(out.AccessToken) == "" {
			return "", 0, fmt.Errorf("wecom token error %d: %s", out.ErrCode, out.ErrMsg)
		}
		return out.AccessToken, out.ExpiresIn, nil

	case ProviderFeishu:
		appID := strings.TrimSpace(sec["app_id"])
		appSecret := strings.TrimSpace(sec["app_secret"])
		if appID == "" || appSecret == "" {
			return "", 0, fmt.Errorf("feishu app %q missing app_id or app_secret in svc-config namespace %q", app.AppKey, app.ConfigNamespace)
		}
		body, _ := json.Marshal(map[string]string{
			"app_id":     appID,
			"app_secret": appSecret,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
		if err != nil {
			return "", 0, err
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := hc.Do(req)
		if err != nil {
			return "", 0, fmt.Errorf("feishu token request: %w", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		var out struct {
			Code              int    `json:"code"`
			Msg               string `json:"msg"`
			TenantAccessToken string `json:"tenant_access_token"`
			Expire            int64  `json:"expire"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", 0, fmt.Errorf("feishu token decode (HTTP %d): %w", resp.StatusCode, err)
		}
		if out.Code != 0 || strings.TrimSpace(out.TenantAccessToken) == "" {
			return "", 0, fmt.Errorf("feishu token error %d: %s", out.Code, out.Msg)
		}
		return out.TenantAccessToken, out.Expire, nil

	default:
		return "", 0, fmt.Errorf("unsupported provider %q", app.Provider)
	}
}

// LoadTokenStatuses loads safe non-secret token cache status for a list of apps in one query.
func (m *TokenManager) LoadTokenStatuses(ctx context.Context, tenantID int, apps []ConnectorApp) {
	if len(apps) == 0 {
		return
	}
	var rows []TokenCache
	_ = m.db.WithContext(ctx).Where("tenant_id = ?", tenantID).Find(&rows).Error
	byKey := make(map[string]TokenCache, len(rows))
	for _, r := range rows {
		byKey[r.AppKey] = r
	}
	now := m.now()
	for i := range apps {
		apps[i].Hydrate()
		if tc, ok := byKey[apps[i].AppKey]; ok {
			exp := tc.ExpiresAt
			ref := tc.RefreshedAt
			ttl := maxInt64(0, int64(exp.Sub(now).Seconds()))
			apps[i].TokenStatus = &TokenStatusView{
				Cached:      ttl >= int64(proactiveRefreshWindow.Seconds()),
				ExpiresAt:   &exp,
				ExpiresIn:   ttl,
				Version:     tc.Version,
				RefreshedAt: &ref,
			}
		} else {
			apps[i].TokenStatus = &TokenStatusView{Cached: false}
		}
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
