package main

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

const (
	ProviderWeChatMP = "wechat_mp"
	ProviderWeCom    = "wecom"
	ProviderFeishu   = "feishu"
	ProviderDiscord  = "discord"
	ProviderSandbox  = "sandbox"
)

func ValidProvider(p string) bool {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case ProviderWeChatMP, ProviderWeCom, ProviderFeishu, ProviderDiscord, ProviderSandbox:
		return true
	default:
		return false
	}
}

func DefaultAPIBaseURL(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderWeChatMP:
		return "https://api.weixin.qq.com"
	case ProviderWeCom:
		return "https://qyapi.weixin.qq.com"
	case ProviderFeishu:
		return "https://open.feishu.cn"
	case ProviderDiscord:
		return "https://discord.com"
	case ProviderSandbox:
		return "http://sandbox.local"
	default:
		return ""
	}
}

func DefaultAuthModeForProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderWeChatMP, ProviderWeCom:
		return "query:access_token"
	case ProviderFeishu, ProviderSandbox:
		return "bearer"
	case ProviderDiscord:
		return "bot"
	default:
		return "bearer"
	}
}

// ── GORM Models ─────────────────────────────────────────────────────

// ConnectorApp stores ONLY non-secret metadata and a svc-config namespace pointer.
// Plaintext credentials MUST NEVER be persisted here.
type ConnectorApp struct {
	ID              int64             `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int               `gorm:"column:tenant_id" json:"tenantId"`
	AppKey          string            `gorm:"column:app_key" json:"appKey"`
	Name            string            `gorm:"column:name" json:"name"`
	Provider        string            `gorm:"column:provider" json:"provider"`
	ConfigNamespace string            `gorm:"column:config_namespace" json:"configNamespace"`
	KeyMapJSON      pform.RawJSON     `gorm:"column:key_map_json;type:jsonb" json:"-"`
	KeyMap          map[string]string `gorm:"-" json:"keyMap"`
	APIBaseURL      string            `gorm:"column:api_base_url" json:"apiBaseUrl"`
	DefaultScopes   string            `gorm:"column:default_scopes" json:"defaultScopes"`
	Enabled         bool              `gorm:"column:enabled" json:"enabled"`
	CreatedAt       time.Time         `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt       time.Time         `gorm:"column:updated_at" json:"updatedAt"`

	// Runtime-hydrated non-secret token metadata (never includes accessToken).
	TokenStatus *TokenStatusView `gorm:"-" json:"tokenStatus,omitempty"`
	WebhookPath string           `gorm:"-" json:"webhookPath"`
}

func (ConnectorApp) TableName() string {
	return pform.TableName("connect_apps")
}

func (a *ConnectorApp) Hydrate() {
	if a == nil {
		return
	}
	a.KeyMap = map[string]string{}
	if len(a.KeyMapJSON) > 0 {
		_ = json.Unmarshal(a.KeyMapJSON, &a.KeyMap)
		if a.KeyMap == nil {
			a.KeyMap = map[string]string{}
		}
	}
	if strings.TrimSpace(a.APIBaseURL) == "" {
		a.APIBaseURL = DefaultAPIBaseURL(a.Provider)
	}
	a.WebhookPath = mount + "/webhooks/" + a.Provider + "/" + a.AppKey
}

// TokenStatusView exposes safe cache telemetry without leaking the token string.
type TokenStatusView struct {
	Cached      bool       `json:"cached"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	ExpiresIn   int64      `json:"expiresIn"`
	Version     int64      `json:"version"`
	RefreshedAt *time.Time `json:"refreshedAt,omitempty"`
}

// TokenCache persists ephemeral short-lived OAuth access tokens (never static secrets).
type TokenCache struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int       `gorm:"column:tenant_id" json:"tenantId"`
	AppKey      string    `gorm:"column:app_key" json:"appKey"`
	AccessToken string    `gorm:"column:access_token" json:"-"`
	ExpiresAt   time.Time `gorm:"column:expires_at" json:"expiresAt"`
	Version     int64     `gorm:"column:version" json:"version"`
	RefreshedAt time.Time `gorm:"column:refreshed_at" json:"refreshedAt"`
}

func (TokenCache) TableName() string {
	return pform.TableName("connect_token_cache")
}

type WebhookRoute struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int       `gorm:"column:tenant_id" json:"tenantId"`
	AppKey          string    `gorm:"column:app_key" json:"appKey"`
	Name            string    `gorm:"column:name" json:"name"`
	EventPattern    string    `gorm:"column:event_pattern" json:"eventPattern"`
	TargetURL       string    `gorm:"column:target_url" json:"targetUrl"`
	AuthMode        string    `gorm:"column:auth_mode" json:"authMode"` // service_token | hmac | none
	SecretConfigKey string    `gorm:"column:secret_config_key" json:"secretConfigKey"`
	Priority        int       `gorm:"column:priority" json:"priority"`
	Enabled         bool      `gorm:"column:enabled" json:"enabled"`
	CreatedAt       time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (WebhookRoute) TableName() string {
	return pform.TableName("connect_webhook_routes")
}

type WebhookEvent struct {
	ID              int64          `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int            `gorm:"column:tenant_id" json:"tenantId"`
	AppKey          string         `gorm:"column:app_key" json:"appKey"`
	Provider        string         `gorm:"column:provider" json:"provider"`
	ExternalEventID string         `gorm:"column:external_event_id" json:"externalEventId"`
	EventType       string         `gorm:"column:event_type" json:"eventType"`
	PayloadJSON     pform.RawJSON  `gorm:"column:payload_json;type:jsonb" json:"payloadJson"`
	Payload         map[string]any `gorm:"-" json:"payload,omitempty"`
	ReceivedAt      time.Time      `gorm:"column:received_at" json:"receivedAt"`
}

func (WebhookEvent) TableName() string {
	return pform.TableName("connect_webhook_events")
}

func (e *WebhookEvent) Hydrate() {
	if e == nil {
		return
	}
	if len(e.PayloadJSON) > 0 {
		var m map[string]any
		if err := json.Unmarshal(e.PayloadJSON, &m); err == nil {
			e.Payload = m
		}
	}
}

type DeliveryLog struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID   int       `gorm:"column:tenant_id" json:"tenantId"`
	EventID    int64     `gorm:"column:event_id" json:"eventId"`
	RouteID    int64     `gorm:"column:route_id" json:"routeId"`
	TargetURL  string    `gorm:"column:target_url" json:"targetUrl"`
	Status     string    `gorm:"column:status" json:"status"` // ok | failed
	HTTPStatus int       `gorm:"column:http_status" json:"httpStatus"`
	LatencyMS  int64     `gorm:"column:latency_ms" json:"latencyMs"`
	ErrorMsg   string    `gorm:"column:error_msg" json:"errorMsg"`
	CreatedAt  time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (DeliveryLog) TableName() string {
	return pform.TableName("connect_delivery_logs")
}

// ConnectorEvent is the normalized fan-out JSON envelope dispatched to matching WebhookRoutes.
type ConnectorEvent struct {
	ID              int64          `json:"id"`
	TenantID        int            `json:"tenantId"`
	AppKey          string         `json:"appKey"`
	Provider        string         `json:"provider"`
	ExternalEventID string         `json:"externalEventId"`
	EventType       string         `json:"eventType"`
	ReceivedAt      time.Time      `json:"receivedAt"`
	Data            map[string]any `json:"data"`
	Raw             string         `json:"raw,omitempty"`
}

// TokenResult is returned by POST /api/connect/apps/:appKey/token.
type TokenResult struct {
	AccessToken string    `json:"accessToken"`
	ExpiresAt   time.Time `json:"expiresAt"`
	ExpiresIn   int64     `json:"expiresIn"`
	Cached      bool      `json:"cached"`
	Provider    string    `json:"provider"`
	Version     int64     `json:"version"`
}
