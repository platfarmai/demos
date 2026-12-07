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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pform"
)

const (
	RewardStatusNone     = "none"
	RewardStatusPending  = "pending"
	RewardStatusClaiming = "claiming"
	RewardStatusRewarded = "rewarded"

	LinkSourceTrustpilotAPI = "trustpilot_api"
	LinkSourceEvaluateURL   = "evaluate_url"

	NotifyStatusSent    = "sent"
	NotifyStatusSkipped = "skipped"
	NotifyStatusFailed  = "failed"

	WebhookSecretPrefix = "pftr_"
)

var (
	siteKeyRE     = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,47}$`)
	hex64RE       = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	emailInTextRE = regexp.MustCompile(`(?i)[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}`)
)

// ReviewUnit represents a tenant-isolated Trustpilot business unit / storefront configuration.
// Zero-secret invariant: API keys, secrets, access tokens, and raw webhook secrets are NEVER stored here.
type ReviewUnit struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id" json:"tenant_id"`
	SiteKey        string        `gorm:"column:site_key" json:"site_key"`
	Name           string        `gorm:"column:name" json:"name"`
	Domain         string        `gorm:"column:domain" json:"domain"`
	OriginsJSON    pform.RawJSON `gorm:"column:origins_json" json:"-"`
	Origins        []string      `gorm:"-" json:"origins"`
	Enabled        bool          `gorm:"column:enabled" json:"enabled"`
	BusinessUnitID string        `gorm:"column:business_unit_id" json:"business_unit_id"`
	DefaultLocale  string        `gorm:"column:default_locale" json:"default_locale"`

	TPAPIKeySet         bool   `gorm:"column:tp_api_key_set" json:"tp_api_key_set"`
	TPAPISecretSet      bool   `gorm:"column:tp_api_secret_set" json:"tp_api_secret_set"`
	TPAccessTokenSet    bool   `gorm:"column:tp_access_token_set" json:"tp_access_token_set"`
	WebhookSecretHash   string `gorm:"column:webhook_secret_hash" json:"-"`
	WebhookSecretPrefix string `gorm:"column:webhook_secret_prefix" json:"webhook_secret_prefix"`
	WebhookSecretSet    bool   `gorm:"-" json:"webhook_secret_set"`

	AutoEmailEnabled bool   `gorm:"column:auto_email_enabled" json:"auto_email_enabled"`
	EmailSubjectTpl  string `gorm:"column:email_subject_tpl" json:"email_subject_tpl"`
	RedirectURL      string `gorm:"column:redirect_url" json:"redirect_url"`

	RewardEnabled       bool   `gorm:"column:reward_enabled" json:"reward_enabled"`
	RewardMinStars      int    `gorm:"column:reward_min_stars" json:"reward_min_stars"`
	RewardCoins         int64  `gorm:"column:reward_coins" json:"reward_coins"`
	RewardDraws         int    `gorm:"column:reward_draws" json:"reward_draws"`
	LotteryCampaignCode string `gorm:"column:lottery_campaign_code" json:"lottery_campaign_code"`

	TrustScore   float64    `gorm:"column:trust_score" json:"trust_score"`
	Stars        int        `gorm:"column:stars" json:"stars"`
	TotalReviews int64      `gorm:"column:total_reviews" json:"total_reviews"`
	Dist1        int64      `gorm:"column:dist_1" json:"dist_1"`
	Dist2        int64      `gorm:"column:dist_2" json:"dist_2"`
	Dist3        int64      `gorm:"column:dist_3" json:"dist_3"`
	Dist4        int64      `gorm:"column:dist_4" json:"dist_4"`
	Dist5        int64      `gorm:"column:dist_5" json:"dist_5"`
	LastSyncedAt *time.Time `gorm:"column:last_synced_at" json:"last_synced_at,omitempty"`
	LastSyncNote string     `gorm:"column:last_sync_note" json:"last_sync_note"`

	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (ReviewUnit) TableName() string {
	return pform.TableName("review_units")
}

func (u *ReviewUnit) Hydrate() {
	if u == nil {
		return
	}
	var origins []string
	if len(u.OriginsJSON) > 0 {
		_ = json.Unmarshal(u.OriginsJSON, &origins)
	}
	if origins == nil {
		origins = []string{}
	}
	u.Origins = origins
	if u.DefaultLocale == "" {
		u.DefaultLocale = "en"
	}
	if u.RewardMinStars < 1 || u.RewardMinStars > 5 {
		u.RewardMinStars = 1
	}
	u.WebhookSecretSet = u.WebhookSecretHash != ""
}

func (u *ReviewUnit) ReviewLink() string {
	if u == nil || u.Domain == "" {
		return "https://www.trustpilot.com"
	}
	return "https://www.trustpilot.com/review/" + u.Domain
}

func (u *ReviewUnit) EvaluateLink(orderNo string) string {
	if u == nil || u.Domain == "" {
		return "https://www.trustpilot.com"
	}
	base := "https://www.trustpilot.com/evaluate/" + u.Domain
	if strings.TrimSpace(orderNo) == "" {
		return base
	}
	return base + "?ref=" + url.QueryEscape(strings.TrimSpace(orderNo))
}

// ReviewInvitation records a post-order review invitation without storing raw customer email.
type ReviewInvitation struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int       `gorm:"column:tenant_id" json:"tenant_id"`
	UnitID          int64     `gorm:"column:unit_id" json:"unit_id"`
	SiteKey         string    `gorm:"column:site_key" json:"site_key"`
	OrderNo         string    `gorm:"column:order_no" json:"order_no"`
	BuyerUserID     int       `gorm:"column:buyer_user_id" json:"buyer_user_id"`
	EmailHash       string    `gorm:"column:email_hash" json:"email_hash"`
	CustomerDisplay string    `gorm:"column:customer_display" json:"customer_display"`
	Locale          string    `gorm:"column:locale" json:"locale"`
	InvitationURL   string    `gorm:"column:invitation_url" json:"invitation_url"`
	LinkSource      string    `gorm:"column:link_source" json:"link_source"`
	NotifyStatus    string    `gorm:"column:notify_status" json:"notify_status"`
	NotifyNote      string    `gorm:"column:notify_note" json:"notify_note"`
	ReviewMatched   bool      `gorm:"column:review_matched" json:"review_matched"`
	MatchedReviewID string    `gorm:"column:matched_review_id" json:"matched_review_id"`
	CreatedAt       time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (ReviewInvitation) TableName() string {
	return pform.TableName("review_invitations")
}

// ReviewItem stores a synced or webhook-ingested Trustpilot review and tracks idempotent reward payout.
type ReviewItem struct {
	ID               int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID         int       `gorm:"column:tenant_id" json:"tenant_id"`
	UnitID           int64     `gorm:"column:unit_id" json:"unit_id"`
	SiteKey          string    `gorm:"column:site_key" json:"site_key"`
	ExternalReviewID string    `gorm:"column:external_review_id" json:"external_review_id"`
	Stars            int       `gorm:"column:stars" json:"stars"`
	Title            string    `gorm:"column:title" json:"title"`
	Content          string    `gorm:"column:content" json:"content"`
	AuthorName       string    `gorm:"column:author_name" json:"author_name"`
	Locale           string    `gorm:"column:locale" json:"locale"`
	ReferenceID      string    `gorm:"column:reference_id" json:"reference_id"`
	IsVerified       bool      `gorm:"column:is_verified" json:"is_verified"`
	Curated          bool      `gorm:"column:curated" json:"curated"`
	Visible          bool      `gorm:"column:visible" json:"visible"`
	Source           string    `gorm:"column:source" json:"source"`
	ReviewedAt       time.Time `gorm:"column:reviewed_at" json:"reviewed_at"`

	BuyerUserID   int        `gorm:"column:buyer_user_id" json:"buyer_user_id"`
	RewardStatus  string     `gorm:"column:reward_status" json:"reward_status"`
	RewardedCoins int64      `gorm:"column:rewarded_coins" json:"rewarded_coins"`
	RewardedDraws int        `gorm:"column:rewarded_draws" json:"rewarded_draws"`
	CoinRewarded  bool       `gorm:"column:coin_rewarded" json:"coin_rewarded"`
	DrawRewarded  bool       `gorm:"column:draw_rewarded" json:"draw_rewarded"`
	RewardNote    string     `gorm:"column:reward_note" json:"reward_note"`
	RewardedAt    *time.Time `gorm:"column:rewarded_at" json:"rewarded_at,omitempty"`

	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (ReviewItem) TableName() string {
	return pform.TableName("review_items")
}

// ReviewSecretVaultRow stores AES-256-GCM ciphertext fallback when svc-config is unreachable.
type ReviewSecretVaultRow struct {
	VaultKey   string    `gorm:"column:vault_key;primaryKey"`
	Ciphertext string    `gorm:"column:ciphertext"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

func (ReviewSecretVaultRow) TableName() string {
	return pform.TableName("review_secret_vault")
}

// WidgetReviewItem is the lightweight public storefront representation of a verified/curated review.
type WidgetReviewItem struct {
	ID         string    `json:"id"`
	Stars      int       `json:"stars"`
	Title      string    `json:"title"`
	Content    string    `json:"content"`
	AuthorName string    `json:"author_name"`
	Locale     string    `json:"locale"`
	IsVerified bool      `json:"is_verified"`
	Curated    bool      `json:"curated"`
	ReviewedAt time.Time `json:"reviewed_at"`
}

// WidgetResponse is served by GET /api/reviews/public/:siteKey/widget with SHA-256 ETag + CORS.
type WidgetResponse struct {
	SiteKey      string             `json:"site_key"`
	SiteName     string             `json:"site_name"`
	Domain       string             `json:"domain"`
	Locale       string             `json:"locale"`
	TrustScore   float64            `json:"trust_score"`
	Stars        int                `json:"stars"`
	RatingLabel  string             `json:"rating_label"`
	TotalReviews int64              `json:"total_reviews"`
	Distribution map[string]int64   `json:"distribution"`
	ReviewLink   string             `json:"review_link"`
	ReviewURL    string             `json:"review_url"`
	EvaluateURL  string             `json:"evaluate_url"`
	Reviews      []WidgetReviewItem `json:"reviews"`
	JSONLD       map[string]any     `json:"json_ld"`
	JSONLDScript string             `json:"json_ld_script"`
	LastSyncedAt *time.Time         `json:"last_synced_at,omitempty"`
}

// ── Validation, Crypto & Sanitization Helpers ────────────────────────────────

func normalizeSiteKey(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if !siteKeyRE.MatchString(k) {
		return "", errors.New("site_key must be 2..48 chars matching ^[a-z][a-z0-9_-]+$")
	}
	return k, nil
}

func parseDomainHost(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errors.New("domain is required")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", errors.New("invalid domain URL")
		}
		s = u.Host
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		s = h
	}
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 || !strings.Contains(s, ".") || strings.ContainsAny(s, "/\\ \t\r\n?#") {
		return "", errors.New("domain must be a valid public hostname (e.g. www.clearfell.gg)")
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
			host, err := parseDomainHost(part)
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

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// generateWebhookSecret generates "pftr_<32hex>" and returns (rawSecret, sha256Hex, prefix10, error).
func generateWebhookSecret() (raw, hashHex, prefix string, err error) {
	buf := make([]byte, 16)
	if _, err = rand.Read(buf); err != nil {
		return "", "", "", err
	}
	raw = WebhookSecretPrefix + hex.EncodeToString(buf)
	hashHex, prefix = hashAndPrefixSecret(raw)
	return raw, hashHex, prefix, nil
}

func hashAndPrefixSecret(raw string) (hashHex, prefix string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	hashHex = sha256Hex(trimmed)
	if len(trimmed) >= 10 {
		prefix = trimmed[:10]
	} else if len(trimmed) >= 4 {
		prefix = trimmed[:4] + "***"
	} else {
		prefix = "***"
	}
	return hashHex, prefix
}

// verifySecretConstantTime compares rawToken against expectedHashHex (and optional expectedRaw from vault)
// in constant time to prevent timing side-channel attacks on public webhook endpoints.
func verifySecretConstantTime(rawToken, expectedHashHex, expectedRaw string) bool {
	tok := strings.TrimSpace(rawToken)
	if tok == "" {
		return false
	}
	gotHash := sha256Hex(tok)
	expHash := strings.ToLower(strings.TrimSpace(expectedHashHex))
	hashOK := 0
	if len(expHash) == 64 {
		hashOK = subtle.ConstantTimeCompare([]byte(gotHash), []byte(expHash))
	}
	vaultOK := 0
	if expRaw := strings.TrimSpace(expectedRaw); expRaw != "" {
		expRawHash := sha256Hex(expRaw)
		vaultOK = subtle.ConstantTimeCompare([]byte(gotHash), []byte(expRawHash))
	}
	return (hashOK | vaultOK) == 1
}

// NormalizeAndHashEmail normalizes a raw email (trim, lowercase, Gmail/Googlemail +tag & dot canonicalization)
// and returns a lowercase 64-char SHA-256 hex digest. Raw email is NEVER persisted.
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

// scrubEmails removes any accidental email addresses from display names, review titles, or text.
func scrubEmails(s string, maxRunes int) string {
	cleaned := emailInTextRE.ReplaceAllString(strings.TrimSpace(s), "[redacted]")
	return clipStr(cleaned, maxRunes)
}

func clipStr(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func normalizeLocale(raw, fallback string) string {
	loc := strings.TrimSpace(raw)
	if loc == "" {
		loc = strings.TrimSpace(fallback)
	}
	if loc == "" {
		return "en"
	}
	return clipStr(loc, 16)
}

func clampStars(stars int) int {
	if stars < 1 {
		return 1
	}
	if stars > 5 {
		return 5
	}
	return stars
}

func starsFromTrustScore(score float64) int {
	switch {
	case score >= 4.75:
		return 5
	case score >= 3.75:
		return 4
	case score >= 2.75:
		return 3
	case score >= 1.75:
		return 2
	case score > 0:
		return 1
	default:
		return 0
	}
}

func ratingLabelFromScore(score float64, total int64) string {
	if total <= 0 || score <= 0 {
		return "Unrated"
	}
	switch {
	case score >= 4.3:
		return "Excellent"
	case score >= 3.8:
		return "Great"
	case score >= 2.8:
		return "Average"
	case score >= 1.8:
		return "Poor"
	default:
		return "Bad"
	}
}

func roundScore1(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 5 {
		v = 5
	}
	return math.Round(v*10) / 10
}
