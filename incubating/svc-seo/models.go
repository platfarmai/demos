package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
)

const (
	KindURL        = "url"
	KindConversion = "conversion"

	ModeHub   = "hub"
	ModeRelay = "relay"

	ChannelIndexNow       = "indexnow"
	ChannelGoogleIndexing = "google_indexing"
	ChannelFBScrape       = "fb_scrape"
	ChannelGoogleMP       = "google_mp"
	ChannelGoogleAds      = "google_ads"
	ChannelBingCAPI       = "bing_capi"
	ChannelFBCAPI         = "fb_capi"
	ChannelHubRelay       = "hub_relay"
	ChannelAdsMirror      = "ads_mirror"

	StatusQueued  = "queued"
	StatusRetry   = "retry"
	StatusSuccess = "success"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"

	ActionURLUpdated  = "URL_UPDATED"
	ActionURLDeleted  = "URL_DELETED"
	ActionSitemapPing = "SITEMAP_PING"

	AdsMirrorInternal = "internal"
	AdsMirrorExternal = "external"

	IngestTokenPrefix = "pfseo_"
)

var (
	siteKeyRE      = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,47}$`)
	hex64RE        = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	hex32To64RE    = regexp.MustCompile(`^[0-9a-fA-F]{32,64}$`)
	indexNowKeyRE  = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)
	adsEventIDRE   = regexp.MustCompile(`^evt-[A-Za-z0-9_-]{8,48}$`)
	ga4EventSafeRE = regexp.MustCompile(`[^a-zA-Z0-9_]`)
	sensitiveKeyRE = regexp.MustCompile(`(?i)^(email|e_mail|phone|mobile|tel|password|passwd|token|authorization|cookie|secret|credit_card)$`)
	emailInTextRE  = regexp.MustCompile(`(?i)[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}`)
)

// SeoSite represents a tenant-isolated site configuration in seo_sites.
// No raw third-party API secrets or raw ingest tokens are ever stored here.
type SeoSite struct {
	ID       int64  `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID int    `gorm:"column:tenant_id" json:"tenantId"`
	SiteKey  string `gorm:"column:site_key" json:"siteKey"`
	Name     string `gorm:"column:name" json:"name"`
	Enabled  bool   `gorm:"column:enabled" json:"enabled"`
	Mode     string `gorm:"column:mode" json:"mode"` // "hub" | "relay"

	OriginsJSON   pform.RawJSON `gorm:"column:origins_json" json:"-"`
	Origins       []string      `gorm:"-" json:"origins"`
	PrimaryOrigin string        `gorm:"column:primary_origin" json:"primaryOrigin"`

	IngestTokenHash   string `gorm:"column:ingest_token_hash" json:"-"`
	IngestTokenPrefix string `gorm:"column:ingest_token_prefix" json:"ingestTokenPrefix"`
	IngestTokenSet    bool   `gorm:"-" json:"ingestTokenSet"`

	RelayHubURL         string `gorm:"column:relay_hub_url" json:"relayHubUrl"`
	RelayIngestTokenSet bool   `gorm:"column:relay_ingest_token_set" json:"relayIngestTokenSet"`

	IndexNowEnabled     bool   `gorm:"column:indexnow_enabled" json:"indexnowEnabled"`
	IndexNowKey         string `gorm:"column:indexnow_key" json:"indexnowKey"`
	IndexNowKeyLocation string `gorm:"column:indexnow_key_location" json:"indexnowKeyLocation"`

	GoogleIndexingEnabled bool `gorm:"column:google_indexing_enabled" json:"googleIndexingEnabled"`
	GoogleSASet           bool `gorm:"column:google_sa_set" json:"googleSaSet"`

	FBScrapeEnabled bool `gorm:"column:fb_scrape_enabled" json:"fbScrapeEnabled"`

	GA4Enabled       bool   `gorm:"column:ga4_enabled" json:"ga4Enabled"`
	GA4MeasurementID string `gorm:"column:ga4_measurement_id" json:"ga4MeasurementId"`
	GA4APISecretSet  bool   `gorm:"column:ga4_api_secret_set" json:"ga4ApiSecretSet"`

	GoogleAdsEnabled       bool   `gorm:"column:google_ads_enabled" json:"googleAdsEnabled"`
	GoogleAdsAccount       string `gorm:"column:google_ads_account" json:"googleAdsAccount"`
	GoogleConversionAction string `gorm:"column:google_conversion_action" json:"googleConversionAction"`

	BingCAPIEnabled bool   `gorm:"column:bing_capi_enabled" json:"bingCapiEnabled"`
	BingUETTagID    string `gorm:"column:bing_uet_tag_id" json:"bingUetTagId"`
	BingEndpoint    string `gorm:"column:bing_endpoint" json:"bingEndpoint"`
	BingAPIKeySet   bool   `gorm:"column:bing_api_key_set" json:"bingApiKeySet"`

	FBCAPIEnabled    bool   `gorm:"column:fb_capi_enabled" json:"fbCapiEnabled"`
	FBPixelID        string `gorm:"column:fb_pixel_id" json:"fbPixelId"`
	FBTestEventCode  string `gorm:"column:fb_test_event_code" json:"fbTestEventCode"`
	FBAccessTokenSet bool   `gorm:"column:fb_access_token_set" json:"fbAccessTokenSet"`

	AdsMirrorEnabled     bool   `gorm:"column:ads_mirror_enabled" json:"adsMirrorEnabled"`
	AdsMirrorMode        string `gorm:"column:ads_mirror_mode" json:"adsMirrorMode"` // "internal" | "external"
	AdsMirrorURL         string `gorm:"column:ads_mirror_url" json:"adsMirrorUrl"`
	AdsPurchaseTokenSet  bool   `gorm:"column:ads_purchase_token_set" json:"adsPurchaseTokenSet"`

	CreatedAt time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (SeoSite) TableName() string {
	return pform.TableName("seo_sites")
}

func (s *SeoSite) Hydrate() {
	if s == nil {
		return
	}
	var origins []string
	if len(s.OriginsJSON) > 0 {
		_ = json.Unmarshal(s.OriginsJSON, &origins)
	}
	if origins == nil {
		origins = []string{}
	}
	s.Origins = origins
	if s.PrimaryOrigin == "" && len(origins) > 0 {
		s.PrimaryOrigin = origins[0]
	}
	if s.Mode == "" {
		s.Mode = ModeHub
	}
	if s.AdsMirrorMode == "" {
		s.AdsMirrorMode = AdsMirrorInternal
	}
	s.IngestTokenSet = s.IngestTokenHash != ""
}

// SeoDelivery represents one queued/executed delivery task in seo_deliveries.
// PayloadJSON is strictly scrubbed of raw PII before persistence.
type SeoDelivery struct {
	ID          int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int           `gorm:"column:tenant_id" json:"tenantId"`
	SiteID      int64         `gorm:"column:site_id" json:"siteId"`
	SiteKey     string        `gorm:"column:site_key" json:"siteKey"`
	Kind        string        `gorm:"column:kind" json:"kind"`       // "url" | "conversion"
	Channel     string        `gorm:"column:channel" json:"channel"` // indexnow | google_indexing | fb_scrape | google_mp | google_ads | bing_capi | fb_capi | hub_relay | ads_mirror
	DedupKey    string        `gorm:"column:dedup_key" json:"dedupKey"`
	EventName   string        `gorm:"column:event_name" json:"eventName"`
	TargetURL   string        `gorm:"column:target_url" json:"targetUrl"`
	OrderNo     string        `gorm:"column:order_no" json:"orderNo"`
	PayloadJSON pform.RawJSON `gorm:"column:payload_json" json:"payload"`
	Status      string        `gorm:"column:status" json:"status"`
	Attempts    int           `gorm:"column:attempts" json:"attempts"`
	MaxAttempts int           `gorm:"column:max_attempts" json:"maxAttempts"`
	HTTPStatus  int           `gorm:"column:http_status" json:"httpStatus"`
	ExternalID  string        `gorm:"column:external_id" json:"externalId"`
	Note        string        `gorm:"column:note" json:"note"`
	NextRunAt   time.Time     `gorm:"column:next_run_at" json:"nextRunAt"`
	DeliveredAt *time.Time    `gorm:"column:delivered_at" json:"deliveredAt,omitempty"`
	CreatedAt   time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt   time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (SeoDelivery) TableName() string {
	return pform.TableName("seo_deliveries")
}

// SeoSecretVaultRow stores AES-256-GCM ciphertext fallback when svc-config is unreachable.
type SeoSecretVaultRow struct {
	VaultKey   string    `gorm:"column:vault_key;primaryKey"`
	Ciphertext string    `gorm:"column:ciphertext"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

func (SeoSecretVaultRow) TableName() string {
	return pform.TableName("seo_secret_vault")
}

// SEOSessionStep stores a single zero-PII customer step & active foreground dwell record.
type SEOSessionStep struct {
	ID          int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int           `gorm:"column:tenant_id" json:"tenant_id"`
	SiteKey     string        `gorm:"column:site_key" json:"site_key"`
	EventID     string        `gorm:"column:event_id" json:"event_id,omitempty"`
	SessionID   string        `gorm:"column:session_id" json:"session_id"`
	VisitorID   string        `gorm:"column:visitor_id" json:"visitor_id"`
	StepSeq     int64         `gorm:"column:step_seq" json:"step_seq"`
	Event       string        `gorm:"column:event" json:"event"`
	Path        string        `gorm:"column:path" json:"path"`
	FromPath    string        `gorm:"column:from_path" json:"from_path,omitempty"`
	DwellMS     int64         `gorm:"column:dwell_ms" json:"dwell_ms"`
	ScrollPct   int64         `gorm:"column:scroll_pct" json:"scroll_pct"`
	ClickSrc    string        `gorm:"column:click_src" json:"click_src,omitempty"`
	ClickID     string        `gorm:"column:click_id" json:"click_id,omitempty"`
	UTMSource   string        `gorm:"column:utm_source" json:"utm_source,omitempty"`
	UTMMedium   string        `gorm:"column:utm_medium" json:"utm_medium,omitempty"`
	UTMCampaign string        `gorm:"column:utm_campaign" json:"utm_campaign,omitempty"`
	OrderNo     string        `gorm:"column:order_no" json:"order_no,omitempty"`
	Value       float64       `gorm:"column:value" json:"value,omitempty"`
	Currency    string        `gorm:"column:currency" json:"currency,omitempty"`
	PropsJSON   pform.RawJSON `gorm:"column:props_json" json:"props"`
	OccurredMS  int64         `gorm:"column:occurred_ms" json:"occurred_ms"`
	CreatedAt   time.Time     `gorm:"column:created_at" json:"created_at"`
}

func (SEOSessionStep) TableName() string {
	return pform.TableName("seo_session_steps")
}

// URLDeliveryPayload is stored inside SeoDelivery.PayloadJSON for kind="url".
type URLDeliveryPayload struct {
	Action      string   `json:"action"`
	URLs        []string `json:"urls"`
	Host        string   `json:"host,omitempty"`
	KeyLocation string   `json:"key_location,omitempty"`
	Channels    []string `json:"channels,omitempty"`
}

// OrderItem captures product line items for conversions & svc-ads mirror.
type OrderItem struct {
	SKU      string  `json:"sku,omitempty"`
	Title    string  `json:"title,omitempty"`
	Channel  string  `json:"channel,omitempty"`
	Game     string  `json:"game,omitempty"`
	Category string  `json:"category,omitempty"`
	Server   string  `json:"server,omitempty"`
	Qty      int64   `json:"qty,omitempty"`
	Price    float64 `json:"price,omitempty"`
	Subtotal float64 `json:"subtotal,omitempty"`
}

// ConversionPayload is the zero-PII normalized representation persisted in SeoDelivery.PayloadJSON
// and forwarded across Relay -> Hub and Hub -> CAPI / svc-ads.
type ConversionPayload struct {
	Event      string `json:"event"`
	EventID    string `json:"event_id"`
	OccurredMS int64  `json:"occurred_ms"`

	SessionID string `json:"session_id,omitempty"`
	VisitorID string `json:"visitor_id,omitempty"`

	// Click & browser attribution identifiers
	Gclid    string `json:"gclid,omitempty"`
	Gbraid   string `json:"gbraid,omitempty"`
	Wbraid   string `json:"wbraid,omitempty"`
	Msclkid  string `json:"msclkid,omitempty"`
	Fbclid   string `json:"fbclid,omitempty"`
	Ttclid   string `json:"ttclid,omitempty"`
	ClickID  string `json:"click_id,omitempty"`
	ClickSrc string `json:"click_src,omitempty"`
	Fbp      string `json:"fbp,omitempty"`
	Fbc      string `json:"fbc,omitempty"`

	// UTM parameters
	UTMSource   string `json:"utm_source,omitempty"`
	UTMMedium   string `json:"utm_medium,omitempty"`
	UTMCampaign string `json:"utm_campaign,omitempty"`
	UTMTerm     string `json:"utm_term,omitempty"`
	UTMContent  string `json:"utm_content,omitempty"`

	// Context, step timeline & dwell metrics
	ClientIP          string         `json:"client_ip,omitempty"`
	UserAgent         string         `json:"user_agent,omitempty"`
	PageURL           string         `json:"page_url,omitempty"`
	Path              string         `json:"path,omitempty"`
	FromPath          string         `json:"from_path,omitempty"`
	StepSeq           int64          `json:"step_seq,omitempty"`
	EnterTS           int64          `json:"enter_ts,omitempty"`
	DwellMS           int64          `json:"dwell_ms,omitempty"`
	DwellMSSinceEnter int64          `json:"dwell_ms_since_enter,omitempty"`
	ScrollPct         int64          `json:"scroll_pct,omitempty"`
	DeviceInfo        map[string]any `json:"device_info,omitempty"`
	Props             map[string]any `json:"props,omitempty"`

	// Commerce fields
	OrderNo       string      `json:"order_no,omitempty"`
	Value         float64     `json:"value,omitempty"`
	Currency      string      `json:"currency,omitempty"`
	PaymentMethod string      `json:"payment_method,omitempty"`
	CouponCode    string      `json:"coupon_code,omitempty"`
	Items         []OrderItem `json:"items,omitempty"`

	// Strictly SHA-256 hashed PII (NEVER raw email/phone!)
	EmailHash   string `json:"email_hash,omitempty"`
	PhoneHash   string `json:"phone_hash,omitempty"`
	UserRefHash string `json:"user_ref_hash,omitempty"`

	// Optional target channel filter when pushed via API
	Channels []string `json:"channels,omitempty"`
}

// ConversionInput accepts incoming browser/server JSON payloads (both snake_case and camelCase friendly).
// Raw Email / Phone / UserRef are hashed immediately in NormalizeConversionInput and never stored.
type ConversionInput struct {
	TenantID      *int   `json:"tenant_id"`
	TenantIDCamel *int   `json:"tenantId"`
	SiteKey       string `json:"site_key"`
	SiteKeyAlt    string `json:"siteKey"`
	Kind          string `json:"kind"`

	// URL fields (used by unified /public/ingest when kind == "url" or urls is non-empty)
	URL      string   `json:"url"`
	URLs     []string `json:"urls"`
	Action   string   `json:"action"`
	Channels []string `json:"channels"`
	Sync     *bool    `json:"sync"`
	Async    bool     `json:"async"`

	// Conversion & step telemetry fields
	Event      string `json:"event"`
	EventID    string `json:"event_id"`
	OccurredMS int64  `json:"occurred_ms"`

	SessionID string `json:"session_id"`
	VisitorID string `json:"visitor_id"`

	Gclid    string `json:"gclid"`
	Gbraid   string `json:"gbraid"`
	Wbraid   string `json:"wbraid"`
	Msclkid  string `json:"msclkid"`
	Fbclid   string `json:"fbclid"`
	Ttclid   string `json:"ttclid"`
	ClickID  string `json:"click_id"`
	ClickSrc string `json:"click_src"`
	Fbp      string `json:"fbp"`
	Fbc      string `json:"fbc"`

	UTMSource   string `json:"utm_source"`
	UTMMedium   string `json:"utm_medium"`
	UTMCampaign string `json:"utm_campaign"`
	UTMTerm     string `json:"utm_term"`
	UTMContent  string `json:"utm_content"`

	ClientIP          string          `json:"client_ip"`
	UserAgent         string          `json:"user_agent"`
	PageURL           string          `json:"page_url"`
	Path              string          `json:"path"`
	FromPath          string          `json:"from_path"`
	StepSeq           int64           `json:"step_seq"`
	EnterTS           int64           `json:"enter_ts"`
	DwellMS           int64           `json:"dwell_ms"`
	DwellMSSinceEnter int64           `json:"dwell_ms_since_enter"`
	ScrollPct         int64           `json:"scroll_pct"`
	DeviceInfo        json.RawMessage `json:"device_info"`
	Props             json.RawMessage `json:"props"`

	OrderNo       string          `json:"order_no"`
	Value         *float64        `json:"value"`
	Total         json.RawMessage `json:"total"`
	Currency      string          `json:"currency"`
	PaymentMethod string          `json:"payment_method"`
	CouponCode    string          `json:"coupon_code"`
	Items         json.RawMessage `json:"items"`

	// Raw PII (immediately normalized & SHA-256 hashed in memory, never written to DB or logs)
	Email   string `json:"email"`
	Phone   string `json:"phone"`
	UserRef string `json:"user_ref"`

	// Pre-hashed PII (e.g. from business backend or Relay -> Hub)
	EmailHash   string `json:"email_hash"`
	PhoneHash   string `json:"phone_hash"`
	UserRefHash string `json:"user_ref_hash"`
}

func (in ConversionInput) ResolvedSiteKey() string {
	if s := strings.TrimSpace(in.SiteKey); s != "" {
		return s
	}
	return strings.TrimSpace(in.SiteKeyAlt)
}

// ── Validation, Token & Zero-PII Hashing Helpers ─────────────────────────────

func normalizeSiteKey(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if !siteKeyRE.MatchString(k) {
		return "", errors.New("site_key must be 2..48 chars matching ^[a-z][a-z0-9_-]+$")
	}
	return k, nil
}

func parseOriginHost(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errors.New("empty origin host")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", errors.New("invalid origin URL")
		}
		s = u.Host
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		s = h
	}
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 || strings.ContainsAny(s, "/\\ \t\r\n?#") {
		return "", errors.New("invalid origin hostname")
	}
	return s, nil
}

func normalizeOrigins(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			host, err := parseOriginHost(part)
			if err != nil {
				return nil, fmt.Errorf("invalid origin %q: %w", part, err)
			}
			if _, dup := seen[host]; dup {
				continue
			}
			seen[host] = struct{}{}
			out = append(out, host)
		}
	}
	return out, nil
}

// generateIngestToken generates "pfseo_<32hex>" and returns (rawToken, sha256Hex, prefix10, error).
func generateIngestToken() (raw string, hashHex string, prefix string, err error) {
	buf := make([]byte, 16)
	if _, err = rand.Read(buf); err != nil {
		return "", "", "", err
	}
	raw = IngestTokenPrefix + hex.EncodeToString(buf)
	hashHex = sha256Hex(raw)
	if len(raw) >= 10 {
		prefix = raw[:10]
	} else {
		prefix = raw
	}
	return raw, hashHex, prefix, nil
}

func generateIndexNowKey() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func verifyIngestTokenHash(rawToken, expectedHashHex string) bool {
	rawToken = strings.TrimSpace(rawToken)
	expectedHashHex = strings.ToLower(strings.TrimSpace(expectedHashHex))
	if rawToken == "" || len(expectedHashHex) != 64 {
		return false
	}
	gotHash := sha256Hex(rawToken)
	return subtle.ConstantTimeCompare([]byte(gotHash), []byte(expectedHashHex)) == 1
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// NormalizeAndHashEmail normalizes an email per Google Enhanced Conversions & Meta CAPI rules
// (trim, lowercase, Gmail/Googlemail dot & +tag stripping) and returns lowercase 64-char SHA-256 hex.
// Non-email strings return "".
func NormalizeAndHashEmail(rawEmail, preHashed string) string {
	raw := strings.ToLower(strings.TrimSpace(rawEmail))
	if raw != "" {
		at := strings.LastIndexByte(raw, '@')
		if at <= 0 {
			return ""
		}
		local, domain := raw[:at], raw[at+1:]
		if !strings.Contains(domain, ".") {
			return ""
		}
		if domain == "gmail.com" || domain == "googlemail.com" {
			if plus := strings.IndexByte(local, '+'); plus >= 0 {
				local = local[:plus]
			}
			local = strings.ReplaceAll(local, ".", "")
			domain = "gmail.com"
		}
		if local == "" {
			return ""
		}
		return sha256Hex(local + "@" + domain)
	}
	ph := strings.ToLower(strings.TrimSpace(preHashed))
	if hex64RE.MatchString(ph) {
		return ph
	}
	return ""
}

// NormalizeAndHashPhone strips non-digits (converting E.164 +1-415-555-2671 -> 14155552671,
// stripping leading 00 international prefix) and returns lowercase 64-char SHA-256 hex.
func NormalizeAndHashPhone(rawPhone, preHashed string) string {
	raw := strings.TrimSpace(rawPhone)
	if raw != "" {
		var b strings.Builder
		b.Grow(len(raw))
		for i := 0; i < len(raw); i++ {
			c := raw[i]
			if c >= '0' && c <= '9' {
				b.WriteByte(c)
			}
		}
		digits := strings.TrimPrefix(b.String(), "00")
		if len(digits) < 7 || len(digits) > 16 {
			return ""
		}
		return sha256Hex(digits)
	}
	ph := strings.ToLower(strings.TrimSpace(preHashed))
	if hex64RE.MatchString(ph) {
		return ph
	}
	return ""
}

// NormalizeAndHashUserRef hashes an opaque user ID in memory (or accepts a valid pre-hashed hex digest).
func NormalizeAndHashUserRef(rawUserRef, preHashed string) string {
	raw := strings.ToLower(strings.TrimSpace(rawUserRef))
	if raw != "" {
		return sha256Hex(raw)
	}
	ph := strings.ToLower(strings.TrimSpace(preHashed))
	if hex32To64RE.MatchString(ph) {
		return ph
	}
	return ""
}

func parseFlexibleFloat(valPtr *float64, rawTotal json.RawMessage) float64 {
	if valPtr != nil && !math.IsNaN(*valPtr) && !math.IsInf(*valPtr, 0) {
		return *valPtr
	}
	if len(rawTotal) > 0 {
		var f float64
		if err := json.Unmarshal(rawTotal, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
		var s string
		if err := json.Unmarshal(rawTotal, &s); err == nil {
			if parsed, pErr := strconv.ParseFloat(strings.TrimSpace(s), 64); pErr == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
				return parsed
			}
		}
	}
	return 0
}

func sanitizeMapNoPII(raw json.RawMessage, maxEntries int) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil || len(in) == 0 {
		return nil
	}
	out := make(map[string]any, min(len(in), maxEntries))
	count := 0
	for k, v := range in {
		if count >= maxEntries {
			break
		}
		kTrim := strings.TrimSpace(k)
		if kTrim == "" || sensitiveKeyRE.MatchString(kTrim) {
			continue
		}
		switch tv := v.(type) {
		case string:
			cleaned := emailInTextRE.ReplaceAllString(tv, "[redacted]")
			out[kTrim] = clipStr(cleaned, 240)
			count++
		case float64, bool, nil:
			out[kTrim] = tv
			count++
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractInt64Prop(m map[string]any, key string) (int64, bool) {
	if len(m) == 0 {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch tv := v.(type) {
	case float64:
		return int64(math.Round(tv)), true
	case int64:
		return tv, true
	case int:
		return int64(tv), true
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(tv), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func parseOrderItems(raw json.RawMessage) ([]OrderItem, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var list []OrderItem
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, errors.New("items must be a JSON array")
	}
	if len(list) > 50 {
		list = list[:50]
	}
	for i := range list {
		list[i].SKU = clipStr(list[i].SKU, 120)
		list[i].Title = clipStr(list[i].Title, 200)
		list[i].Channel = clipStr(list[i].Channel, 160)
		list[i].Game = clipStr(list[i].Game, 120)
		list[i].Category = clipStr(list[i].Category, 120)
		list[i].Server = clipStr(list[i].Server, 120)
		if list[i].Game == "" && list[i].Category == "" && list[i].Channel != "" {
			g, cat, found := strings.Cut(list[i].Channel, "/")
			list[i].Game = strings.TrimSpace(g)
			if found {
				list[i].Category = strings.TrimSpace(cat)
			}
		}
	}
	return list, nil
}

// NormalizeConversionInput transforms ConversionInput into a strictly Zero-PII ConversionPayload.
func NormalizeConversionInput(in *ConversionInput, site *SeoSite, fallbackIP, fallbackUA string, nowMS int64) (ConversionPayload, error) {
	if in == nil {
		return ConversionPayload{}, errors.New("empty conversion payload")
	}
	// Hash PII immediately and wipe raw fields on input struct in memory
	emailHash := NormalizeAndHashEmail(in.Email, in.EmailHash)
	phoneHash := NormalizeAndHashPhone(in.Phone, in.PhoneHash)
	userRefHash := NormalizeAndHashUserRef(in.UserRef, in.UserRefHash)
	in.Email = ""
	in.Phone = ""
	in.UserRef = ""

	event := clipStr(strings.TrimSpace(in.Event), 64)
	if event == "" {
		return ConversionPayload{}, errors.New("event name is required")
	}

	occurredMS := in.OccurredMS
	if occurredMS <= 0 || occurredMS > nowMS+5*time.Minute.Milliseconds() {
		occurredMS = nowMS
	}

	orderNo := clipStr(in.OrderNo, 80)
	siteKey := ""
	primaryOrigin := ""
	if site != nil {
		siteKey = site.SiteKey
		primaryOrigin = site.PrimaryOrigin
	}

	eventID := clipStr(in.EventID, 64)
	if eventID == "" {
		if strings.EqualFold(event, "purchase") && orderNo != "" {
			cand := "evt-purchase-" + siteKey + "-" + orderNo
			if adsEventIDRE.MatchString(cand) {
				eventID = cand
			} else {
				eventID = "evt-p-" + sha256Hex(siteKey+"\x00"+orderNo)[:24]
			}
		} else {
			buf := make([]byte, 12)
			_, _ = rand.Read(buf)
			eventID = "evt-" + hex.EncodeToString(buf)
		}
	}

	// Unify specific click fields & generic click_id / click_src
	gclid := clipStr(in.Gclid, 160)
	gbraid := clipStr(in.Gbraid, 160)
	wbraid := clipStr(in.Wbraid, 160)
	msclkid := clipStr(in.Msclkid, 160)
	fbclid := clipStr(in.Fbclid, 200)
	ttclid := clipStr(in.Ttclid, 160)
	clickID := clipStr(in.ClickID, 200)
	clickSrc := strings.ToLower(clipStr(in.ClickSrc, 24))

	if clickID != "" {
		switch clickSrc {
		case "gclid", "":
			if gclid == "" && (clickSrc == "gclid" || (gbraid == "" && wbraid == "" && msclkid == "" && fbclid == "" && ttclid == "")) {
				gclid = clickID
				clickSrc = "gclid"
			}
		case "gbraid":
			if gbraid == "" {
				gbraid = clickID
			}
		case "wbraid":
			if wbraid == "" {
				wbraid = clickID
			}
		case "msclkid":
			if msclkid == "" {
				msclkid = clickID
			}
		case "fbclid":
			if fbclid == "" {
				fbclid = clickID
			}
		case "ttclid":
			if ttclid == "" {
				ttclid = clickID
			}
		}
	}
	switch {
	case gclid != "":
		clickID, clickSrc = gclid, "gclid"
	case gbraid != "":
		clickID, clickSrc = gbraid, "gbraid"
	case wbraid != "":
		clickID, clickSrc = wbraid, "wbraid"
	case msclkid != "":
		clickID, clickSrc = msclkid, "msclkid"
	case fbclid != "":
		clickID, clickSrc = fbclid, "fbclid"
	case ttclid != "":
		clickID, clickSrc = ttclid, "ttclid"
	}

	fbp := clipStr(in.Fbp, 160)
	fbc := clipStr(in.Fbc, 240)
	// Per Meta CAPI specification: if _fbc is empty and fbclid is present, synthesize fb.1.<occurred_ms>.<fbclid>
	if fbc == "" && fbclid != "" {
		fbc = fmt.Sprintf("fb.1.%d.%s", occurredMS, fbclid)
	}

	pageURL := clipStr(in.PageURL, 500)
	pathVal := clipStr(in.Path, 120)
	if pathVal == "" && pageURL != "" {
		if u, err := url.Parse(pageURL); err == nil && u.Path != "" {
			pathVal = clipStr(u.Path, 120)
		}
	}
	if pathVal == "" {
		pathVal = "/"
	}
	if pageURL == "" && primaryOrigin != "" {
		p := pathVal
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		pageURL = "https://" + primaryOrigin + p
	}

	props := sanitizeMapNoPII(in.Props, 24)
	deviceInfo := sanitizeMapNoPII(in.DeviceInfo, 12)

	stepSeq := in.StepSeq
	if stepSeq <= 0 {
		if n, ok := extractInt64Prop(props, "step_seq"); ok && n > 0 {
			stepSeq = n
		}
	}
	enterTS := in.EnterTS
	if enterTS <= 0 {
		if n, ok := extractInt64Prop(props, "enter_ts"); ok && n > 0 {
			enterTS = n
		}
	}
	dwellMS := in.DwellMS
	if dwellMS <= 0 {
		if n, ok := extractInt64Prop(props, "dwell_ms"); ok && n >= 0 {
			dwellMS = n
		}
	}
	if dwellMS < 0 {
		dwellMS = 0
	}
	dwellSinceEnter := in.DwellMSSinceEnter
	if dwellSinceEnter <= 0 {
		if n, ok := extractInt64Prop(props, "dwell_ms_since_enter"); ok && n >= 0 {
			dwellSinceEnter = n
		}
	}
	if dwellSinceEnter < 0 {
		dwellSinceEnter = 0
	}
	scrollPct := in.ScrollPct
	if scrollPct <= 0 {
		if n, ok := extractInt64Prop(props, "scroll_pct"); ok && n >= 0 {
			scrollPct = n
		} else if n2, ok2 := extractInt64Prop(props, "max_scroll"); ok2 && n2 >= 0 {
			scrollPct = n2
		}
	}
	if scrollPct < 0 {
		scrollPct = 0
	} else if scrollPct > 100 {
		scrollPct = 100
	}
	fromPath := clipStr(in.FromPath, 120)
	if fromPath == "" && props != nil {
		if fp, ok := props["from_path"].(string); ok {
			fromPath = clipStr(fp, 120)
		}
	}

	// Ensure step & dwell metrics are present inside props for unified timeline & svc-ads compatibility
	if stepSeq > 0 || dwellMS > 0 || dwellSinceEnter > 0 || scrollPct > 0 || fromPath != "" || enterTS > 0 {
		if props == nil {
			props = make(map[string]any, 8)
		}
		if stepSeq > 0 {
			props["step_seq"] = stepSeq
		}
		if enterTS > 0 {
			props["enter_ts"] = enterTS
		}
		if fromPath != "" {
			props["from_path"] = fromPath
		}
		if dwellMS > 0 || strings.EqualFold(event, "page_exit") {
			props["dwell_ms"] = dwellMS
		}
		if dwellSinceEnter > 0 {
			props["dwell_ms_since_enter"] = dwellSinceEnter
		}
		if scrollPct > 0 || strings.EqualFold(event, "page_exit") {
			props["scroll_pct"] = scrollPct
			if strings.EqualFold(event, "page_exit") {
				props["max_scroll"] = scrollPct
			}
		}
	}

	val := parseFlexibleFloat(in.Value, in.Total)
	if val == 0 && props != nil {
		if pv, ok := props["value"].(float64); ok && pv > 0 {
			val = pv
		}
	}

	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if len(currency) != 3 {
		currency = "USD"
	}

	items, err := parseOrderItems(in.Items)
	if err != nil {
		return ConversionPayload{}, err
	}

	clientIP := clipStr(in.ClientIP, 64)
	if clientIP == "" {
		clientIP = clipStr(fallbackIP, 64)
	}
	ua := clipStr(in.UserAgent, 400)
	if ua == "" {
		ua = clipStr(fallbackUA, 400)
	}

	return ConversionPayload{
		Event:             event,
		EventID:           eventID,
		OccurredMS:        occurredMS,
		SessionID:         clipStr(in.SessionID, 50),
		VisitorID:         clipStr(in.VisitorID, 50),
		Gclid:             gclid,
		Gbraid:            gbraid,
		Wbraid:            wbraid,
		Msclkid:           msclkid,
		Fbclid:            fbclid,
		Ttclid:            ttclid,
		ClickID:           clickID,
		ClickSrc:          clickSrc,
		Fbp:               fbp,
		Fbc:               fbc,
		UTMSource:         clipStr(in.UTMSource, 80),
		UTMMedium:         clipStr(in.UTMMedium, 80),
		UTMCampaign:       clipStr(in.UTMCampaign, 80),
		UTMTerm:           clipStr(in.UTMTerm, 80),
		UTMContent:        clipStr(in.UTMContent, 80),
		ClientIP:          clientIP,
		UserAgent:         ua,
		PageURL:           pageURL,
		Path:              pathVal,
		FromPath:          fromPath,
		StepSeq:           stepSeq,
		EnterTS:           enterTS,
		DwellMS:           dwellMS,
		DwellMSSinceEnter: dwellSinceEnter,
		ScrollPct:         scrollPct,
		DeviceInfo:        deviceInfo,
		Props:             props,
		OrderNo:           orderNo,
		Value:             val,
		Currency:          currency,
		PaymentMethod:     clipStr(in.PaymentMethod, 40),
		CouponCode:        clipStr(in.CouponCode, 40),
		Items:             items,
		EmailHash:         emailHash,
		PhoneHash:         phoneHash,
		UserRefHash:       userRefHash,
		Channels:          normalizeChannels(in.Channels),
	}, nil
}

func normalizeURLAction(raw string) (string, error) {
	act := strings.ToUpper(strings.TrimSpace(raw))
	if act == "" {
		return ActionURLUpdated, nil
	}
	switch act {
	case ActionURLUpdated, ActionURLDeleted, ActionSitemapPing:
		return act, nil
	default:
		return "", fmt.Errorf("action must be %s, %s, or %s", ActionURLUpdated, ActionURLDeleted, ActionSitemapPing)
	}
}

func validateTargetURLs(rawSingle string, rawList []string) ([]string, error) {
	combined := make([]string, 0, len(rawList)+1)
	if strings.TrimSpace(rawSingle) != "" {
		combined = append(combined, rawSingle)
	}
	combined = append(combined, rawList...)

	seen := make(map[string]struct{}, len(combined))
	out := make([]string, 0, len(combined))
	for _, raw := range combined {
		for _, line := range strings.Split(raw, "\n") {
			uStr := strings.TrimSpace(line)
			if uStr == "" {
				continue
			}
			if err := pfnet.ValidateExternalURL(uStr); err != nil {
				return nil, fmt.Errorf("invalid or non-public URL %q: %w", uStr, err)
			}
			u, err := url.Parse(uStr)
			if err != nil || u.Host == "" {
				return nil, fmt.Errorf("invalid URL %q", uStr)
			}
			norm := u.String()
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one valid http(s) URL is required")
	}
	if len(out) > 100 {
		return nil, errors.New("at most 100 URLs allowed per request")
	}
	return out, nil
}

func normalizeChannels(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, ch := range raw {
		c := strings.ToLower(strings.TrimSpace(ch))
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func clipStr(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
