package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	KindWeChatKF = "wechat_kf"
	KindFeishu   = "feishu"
	KindDiscord  = "discord"
	KindLiveChat = "livechat"
	KindWebhook  = "webhook"
	KindSandbox  = "sandbox"
)

const (
	DirectionInbound  = "inbound"
	DirectionOutbound = "outbound"
	DirectionSystem   = "system"
)

const (
	SenderCustomer = "customer"
	SenderAgent    = "agent"
	SenderBot      = "bot"
	SenderSystem   = "system"
)

const (
	MsgTypeText  = "text"
	MsgTypeImage = "image"
	MsgTypeFile  = "file"
	MsgTypeCard  = "card"
	MsgTypeEvent = "event"
)

const (
	DeliveryReceived = "received"
	DeliverySent     = "sent"
	DeliveryFailed   = "failed"
)

const (
	ConvStatusOpen   = "open"
	ConvStatusClosed = "closed"
)

const (
	AuthModeServiceToken = "service_token"
	AuthModeHMAC         = "hmac"
	AuthModeNone         = "none"
)

var channelCodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func ValidChannelKind(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case KindWeChatKF, KindFeishu, KindDiscord, KindLiveChat, KindWebhook, KindSandbox:
		return true
	default:
		return false
	}
}

func NormalizeChannelCode(raw string) (string, error) {
	code := strings.ToLower(strings.TrimSpace(raw))
	if code == "" {
		return "", errors.New("channelCode is required")
	}
	if !channelCodeRe.MatchString(code) {
		return "", errors.New("channelCode must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}
	return code, nil
}

func NormalizeMsgType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case MsgTypeImage, "img":
		return MsgTypeImage
	case MsgTypeFile, "voice", "video", "audio":
		return MsgTypeFile
	case MsgTypeCard, "interactive", "embed", "link", "miniprogram":
		return MsgTypeCard
	case MsgTypeEvent:
		return MsgTypeEvent
	default:
		return MsgTypeText
	}
}

func NormalizeAuthMode(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return AuthModeServiceToken, nil
	}
	switch s {
	case AuthModeServiceToken, AuthModeHMAC, AuthModeNone:
		return s, nil
	default:
		return "", errors.New("authMode must be service_token, hmac, or none")
	}
}

func NormalizeConvStatus(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ConvStatusOpen, nil
	}
	switch s {
	case ConvStatusOpen, ConvStatusClosed:
		return s, nil
	default:
		return "", errors.New("status must be open or closed")
	}
}

func generateConvNo() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("CONV-%s-%s", time.Now().UTC().Format("20060102"), strings.ToUpper(hex.EncodeToString(buf[:])))
}

func ensureJSONObj(raw pform.RawJSON) pform.RawJSON {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return pform.RawJSON(`{}`)
	}
	return raw
}

func marshalJSONObj(v any) pform.RawJSON {
	if v == nil {
		return pform.RawJSON(`{}`)
	}
	if raw, ok := v.(pform.RawJSON); ok {
		return ensureJSONObj(raw)
	}
	if raw, ok := v.(json.RawMessage); ok {
		return ensureJSONObj(pform.RawJSON(raw))
	}
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return pform.RawJSON(`{}`)
	}
	return pform.RawJSON(b)
}

func parseJSONMap(raw pform.RawJSON) map[string]any {
	out := map[string]any{}
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxRunes <= 0 {
		maxRunes = 120
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

// ── GORM Models ─────────────────────────────────────────────────────

type RelayChannel struct {
	ID                int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID          int           `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	ChannelCode       string        `gorm:"column:channel_code;not null" json:"channelCode"`
	Name              string        `gorm:"column:name;not null" json:"name"`
	Kind              string        `gorm:"column:kind;not null" json:"kind"`
	ConnectAppKey     string        `gorm:"column:connect_app_key;not null;default:''" json:"connectAppKey"`
	ExternalAccountID string        `gorm:"column:external_account_id;not null;default:''" json:"externalAccountId"`
	ConfigJSON        pform.RawJSON `gorm:"column:config_json;type:jsonb;not null;default:'{}'" json:"config"`
	Enabled           bool          `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CursorToken       string        `gorm:"column:cursor_token;not null;default:''" json:"cursorToken"`
	LastSyncAt        *time.Time    `gorm:"column:last_sync_at" json:"lastSyncAt,omitempty"`
	CreatedAt         time.Time     `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt         time.Time     `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (RelayChannel) TableName() string {
	return pform.TableName("relay_channels")
}

func (c *RelayChannel) Hydrate() {
	c.ConfigJSON = ensureJSONObj(c.ConfigJSON)
}

func (c *RelayChannel) BeforeSave(_ *gorm.DB) error {
	c.Hydrate()
	return nil
}

func (c *RelayChannel) AfterFind(_ *gorm.DB) error {
	c.Hydrate()
	return nil
}

func (c *RelayChannel) ConfigMap() map[string]any {
	return parseJSONMap(c.ConfigJSON)
}

func isChannelSecretConfigKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "outboundsecret", "outbound_secret", "secret", "webhooksecret", "webhook_secret", "token", "apikey", "api_key":
		return true
	default:
		return false
	}
}

func redactRelayChannel(ch RelayChannel) RelayChannel {
	cfg := ch.ConfigMap()
	if len(cfg) == 0 {
		ch.Hydrate()
		return ch
	}
	changed := false
	for k, v := range cfg {
		if isChannelSecretConfigKey(k) {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				cfg[k] = "********"
				changed = true
			}
		}
	}
	if changed {
		ch.ConfigJSON = marshalJSONObj(cfg)
	} else {
		ch.Hydrate()
	}
	return ch
}

func redactRelayChannels(list []RelayChannel) []RelayChannel {
	out := make([]RelayChannel, len(list))
	for i := range list {
		out[i] = redactRelayChannel(list[i])
	}
	return out
}

func mergeRedactedChannelConfig(existingCfg, incoming map[string]any) map[string]any {
	if incoming == nil {
		return nil
	}
	merged := make(map[string]any, len(incoming))
	for k, v := range incoming {
		if isChannelSecretConfigKey(k) {
			if s, ok := v.(string); ok && s == "********" {
				if prev, exists := existingCfg[k]; exists {
					merged[k] = prev
					continue
				}
			}
		}
		merged[k] = v
	}
	return merged
}

type RelayConversation struct {
	ID               int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID         int           `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	ConvNo           string        `gorm:"column:conv_no;not null;uniqueIndex" json:"convNo"`
	ChannelCode      string        `gorm:"column:channel_code;not null" json:"channelCode"`
	Kind             string        `gorm:"column:kind;not null" json:"kind"`
	ExternalPeerID   string        `gorm:"column:external_peer_id;not null" json:"externalPeerId"`
	ExternalThreadID string        `gorm:"column:external_thread_id;not null;default:''" json:"externalThreadId"`
	PeerName         string        `gorm:"column:peer_name;not null;default:''" json:"peerName"`
	PeerAvatar       string        `gorm:"column:peer_avatar;not null;default:''" json:"peerAvatar"`
	Status           string        `gorm:"column:status;not null;default:'open'" json:"status"`
	MetadataJSON     pform.RawJSON `gorm:"column:metadata_json;type:jsonb;not null;default:'{}'" json:"metadata"`
	LastMsgPreview   string        `gorm:"column:last_msg_preview;not null;default:''" json:"lastMsgPreview"`
	LastMsgAt        *time.Time    `gorm:"column:last_msg_at" json:"lastMsgAt,omitempty"`
	UnreadCount      int           `gorm:"column:unread_count;not null;default:0" json:"unreadCount"`
	CreatedAt        time.Time     `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt        time.Time     `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (RelayConversation) TableName() string {
	return pform.TableName("relay_conversations")
}

func (c *RelayConversation) Hydrate() {
	c.MetadataJSON = ensureJSONObj(c.MetadataJSON)
}

func (c *RelayConversation) BeforeSave(_ *gorm.DB) error {
	c.Hydrate()
	return nil
}

func (c *RelayConversation) AfterFind(_ *gorm.DB) error {
	c.Hydrate()
	return nil
}

type RelayMessage struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	ConvNo         string        `gorm:"column:conv_no;not null" json:"convNo"`
	ChannelCode    string        `gorm:"column:channel_code;not null" json:"channelCode"`
	Direction      string        `gorm:"column:direction;not null" json:"direction"`
	ExternalMsgID  string        `gorm:"column:external_msg_id;not null;default:''" json:"externalMsgId"`
	SenderType     string        `gorm:"column:sender_type;not null;default:'customer'" json:"senderType"`
	SenderID       string        `gorm:"column:sender_id;not null;default:''" json:"senderId"`
	SenderName     string        `gorm:"column:sender_name;not null;default:''" json:"senderName"`
	MsgType        string        `gorm:"column:msg_type;not null;default:'text'" json:"msgType"`
	TextContent    string        `gorm:"column:text_content;not null;default:''" json:"text"`
	MediaJSON      pform.RawJSON `gorm:"column:media_json;type:jsonb;not null;default:'{}'" json:"media"`
	RawJSON        pform.RawJSON `gorm:"column:raw_json;type:jsonb;not null;default:'{}'" json:"raw,omitempty"`
	DeliveryStatus string        `gorm:"column:delivery_status;not null;default:'received'" json:"deliveryStatus"`
	ErrorMsg       string        `gorm:"column:error_msg;not null;default:''" json:"errorMsg,omitempty"`
	CreatedAt      time.Time     `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (RelayMessage) TableName() string {
	return pform.TableName("relay_messages")
}

func (m *RelayMessage) Hydrate() {
	m.MediaJSON = ensureJSONObj(m.MediaJSON)
	m.RawJSON = ensureJSONObj(m.RawJSON)
}

func (m *RelayMessage) BeforeSave(_ *gorm.DB) error {
	m.Hydrate()
	return nil
}

func (m *RelayMessage) AfterFind(_ *gorm.DB) error {
	m.Hydrate()
	return nil
}

type RelayForwardRule struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int       `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	Name           string    `gorm:"column:name;not null" json:"name"`
	ChannelPattern string    `gorm:"column:channel_pattern;not null;default:'*'" json:"channelPattern"`
	EventType      string    `gorm:"column:event_type;not null;default:'message.inbound'" json:"eventType"`
	TargetURL      string    `gorm:"column:target_url;not null" json:"targetUrl"`
	AuthMode       string    `gorm:"column:auth_mode;not null;default:'service_token'" json:"authMode"`
	Priority       int       `gorm:"column:priority;not null;default:100" json:"priority"`
	Enabled        bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt      time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (RelayForwardRule) TableName() string {
	return pform.TableName("relay_forward_rules")
}

type RelayForwardLog struct {
	ID         int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID   int       `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	RuleID     int64     `gorm:"column:rule_id;not null" json:"ruleId"`
	ConvNo     string    `gorm:"column:conv_no;not null" json:"convNo"`
	MsgID      int64     `gorm:"column:msg_id;not null" json:"msgId"`
	TargetURL  string    `gorm:"column:target_url;not null" json:"targetUrl"`
	Status     string    `gorm:"column:status;not null;default:'ok'" json:"status"`
	HTTPStatus int       `gorm:"column:http_status;not null;default:0" json:"httpStatus"`
	ErrorMsg   string    `gorm:"column:error_msg;not null;default:''" json:"errorMsg"`
	CreatedAt  time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (RelayForwardLog) TableName() string {
	return pform.TableName("relay_forward_logs")
}

// matchPattern supports "*", comma-separated patterns, exact matches, "kind:<kind>", and glob matching.
func matchChannelPattern(pattern, channelCode, channelKind string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(channelCode))
	kind := strings.ToLower(strings.TrimSpace(channelKind))
	for _, rawPart := range strings.Split(p, ",") {
		part := strings.ToLower(strings.TrimSpace(rawPart))
		if part == "" {
			continue
		}
		if part == "*" || part == code || part == kind {
			return true
		}
		if strings.HasPrefix(part, "kind:") {
			kp := strings.TrimPrefix(part, "kind:")
			if ok, _ := path.Match(kp, kind); ok {
				return true
			}
			continue
		}
		if ok, _ := path.Match(part, code); ok {
			return true
		}
		if ok, _ := path.Match(part, kind+":"+code); ok {
			return true
		}
	}
	return false
}

func matchEventType(pattern, eventType string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" {
		return true
	}
	ev := strings.ToLower(strings.TrimSpace(eventType))
	for _, rawPart := range strings.Split(p, ",") {
		part := strings.ToLower(strings.TrimSpace(rawPart))
		if part == "" {
			continue
		}
		if part == "*" || part == ev {
			return true
		}
		if ok, _ := path.Match(part, ev); ok {
			return true
		}
	}
	return false
}
