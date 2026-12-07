package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

var (
	reCodeSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,63}$`)
	reTierID   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$`)
)

const claimTagAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

// BountyTier defines one cumulative milestone tier for a video bounty campaign.
// RewardCoins and RewardDraws specify the incremental fixed reward disbursed
// once upon reaching this milestone.
type BountyTier struct {
	TierID      string `json:"tier_id"`
	Label       string `json:"label"`
	MinViews    int64  `json:"min_views"`
	MinLikes    int64  `json:"min_likes"`
	MinShares   int64  `json:"min_shares"`
	RewardCoins int64  `json:"reward_coins"`
	RewardDraws int    `json:"reward_draws"`
}

// UnmarshalJSON accepts both snake_case and camelCase tier representations.
func (t *BountyTier) UnmarshalJSON(data []byte) error {
	var raw struct {
		TierID       string `json:"tier_id"`
		TierIDCamel  string `json:"tierId"`
		Label        string `json:"label"`
		MinViews     *int64 `json:"min_views"`
		MinViewsC    *int64 `json:"minViews"`
		MinLikes     *int64 `json:"min_likes"`
		MinLikesC    *int64 `json:"minLikes"`
		MinShares    *int64 `json:"min_shares"`
		MinSharesC   *int64 `json:"minShares"`
		RewardCoins  *int64 `json:"reward_coins"`
		RewardCoinsC *int64 `json:"rewardCoins"`
		RewardDraws  *int   `json:"reward_draws"`
		RewardDrawsC *int   `json:"rewardDraws"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.TierID = strings.TrimSpace(raw.TierID)
	if t.TierID == "" {
		t.TierID = strings.TrimSpace(raw.TierIDCamel)
	}
	t.Label = strings.TrimSpace(raw.Label)
	if raw.MinViews != nil {
		t.MinViews = *raw.MinViews
	} else if raw.MinViewsC != nil {
		t.MinViews = *raw.MinViewsC
	}
	if raw.MinLikes != nil {
		t.MinLikes = *raw.MinLikes
	} else if raw.MinLikesC != nil {
		t.MinLikes = *raw.MinLikesC
	}
	if raw.MinShares != nil {
		t.MinShares = *raw.MinShares
	} else if raw.MinSharesC != nil {
		t.MinShares = *raw.MinSharesC
	}
	if raw.RewardCoins != nil {
		t.RewardCoins = *raw.RewardCoins
	} else if raw.RewardCoinsC != nil {
		t.RewardCoins = *raw.RewardCoinsC
	}
	if raw.RewardDraws != nil {
		t.RewardDraws = *raw.RewardDraws
	} else if raw.RewardDrawsC != nil {
		t.RewardDraws = *raw.RewardDrawsC
	}
	return nil
}

type BountyCampaign struct {
	ID                   int64         `gorm:"primaryKey;column:id" json:"id"`
	TenantID             int           `gorm:"column:tenant_id;not null" json:"tenant_id"`
	Code                 string        `gorm:"column:code;not null" json:"code"`
	Title                string        `gorm:"column:title;not null" json:"title"`
	Description          string        `gorm:"column:description;not null" json:"description"`
	Enabled              bool          `gorm:"column:enabled;not null" json:"enabled"`
	AllowedPlatforms     string        `gorm:"column:allowed_platforms;not null" json:"allowed_platforms"`
	RequiredKeyword      string        `gorm:"column:required_keyword;not null" json:"required_keyword"`
	RequireClaimTag      bool          `gorm:"column:require_claim_tag;not null" json:"require_claim_tag"`
	AutoPayoutVerified   bool          `gorm:"column:auto_payout_verified;not null" json:"auto_payout_verified"`
	LotteryCampaignCode  string        `gorm:"column:lottery_campaign_code;not null" json:"lottery_campaign_code"`
	TiersJSON            pform.RawJSON `gorm:"column:tiers_json;type:jsonb;not null" json:"tiers_json"`
	Tiers                []BountyTier  `gorm:"-" json:"tiers"`
	AllowedPlatformsList []string      `gorm:"-" json:"allowed_platforms_list"`
	ClaimsCount          int64         `gorm:"-" json:"claims_count,omitempty"`
	SubmissionsCount     int64         `gorm:"-" json:"submissions_count,omitempty"`
	ApprovedCount        int64         `gorm:"-" json:"approved_count,omitempty"`
	TotalCoinsAwarded    int64         `gorm:"-" json:"total_coins_awarded,omitempty"`
	TotalDrawsAwarded    int           `gorm:"-" json:"total_draws_awarded,omitempty"`
	CreatedAt            time.Time     `gorm:"column:created_at" json:"created_at"`
	UpdatedAt            time.Time     `gorm:"column:updated_at" json:"updated_at"`
}

func (BountyCampaign) TableName() string {
	return pform.TableName("bounty_campaigns")
}

type BountyClaim struct {
	ID           int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID     int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	CampaignCode string    `gorm:"column:campaign_code;not null" json:"campaign_code"`
	UserID       int       `gorm:"column:user_id;not null" json:"user_id"`
	Username     string    `gorm:"column:username;not null" json:"username"`
	ClaimTag     string    `gorm:"column:claim_tag;not null" json:"claim_tag"`
	CreatedAt    time.Time `gorm:"column:created_at" json:"created_at"`
}

func (BountyClaim) TableName() string {
	return pform.TableName("bounty_claims")
}

type BountySubmission struct {
	ID                int64              `gorm:"primaryKey;column:id" json:"id"`
	TenantID          int                `gorm:"column:tenant_id;not null" json:"tenant_id"`
	SubNo             string             `gorm:"column:sub_no;not null" json:"sub_no"`
	CampaignCode      string             `gorm:"column:campaign_code;not null" json:"campaign_code"`
	UserID            int                `gorm:"column:user_id;not null" json:"user_id"`
	Username          string             `gorm:"column:username;not null" json:"username"`
	ClaimTag          string             `gorm:"column:claim_tag;not null" json:"claim_tag"`
	Platform          string             `gorm:"column:platform;not null" json:"platform"`
	VideoURL          string             `gorm:"column:video_url;not null" json:"video_url"`
	CanonicalVideoKey string             `gorm:"column:canonical_video_key;not null" json:"canonical_video_key"`
	ProofFileID       string             `gorm:"column:proof_file_id;not null" json:"proof_file_id"`
	VideoTitle        string             `gorm:"column:video_title;not null" json:"video_title"`
	VideoDescription  string             `gorm:"column:video_description;not null" json:"video_description,omitempty"`
	AuthorHandle      string             `gorm:"column:author_handle;not null" json:"author_handle"`
	TagVerified       bool               `gorm:"column:tag_verified;not null" json:"tag_verified"`
	ViewsCount        int64              `gorm:"column:views_count;not null" json:"views_count"`
	LikesCount        int64              `gorm:"column:likes_count;not null" json:"likes_count"`
	SharesCount       int64              `gorm:"column:shares_count;not null" json:"shares_count"`
	MetricsSource     string             `gorm:"column:metrics_source;not null" json:"metrics_source"`
	InspectNote       string             `gorm:"column:inspect_note;not null" json:"inspect_note"`
	Status            string             `gorm:"column:status;not null" json:"status"`
	RejectReason      string             `gorm:"column:reject_reason;not null" json:"reject_reason"`
	TotalCoinsAwarded int64              `gorm:"column:total_coins_awarded;not null" json:"total_coins_awarded"`
	TotalDrawsAwarded int                `gorm:"column:total_draws_awarded;not null" json:"total_draws_awarded"`
	LastCheckedAt     *time.Time         `gorm:"column:last_checked_at" json:"last_checked_at"`
	CreatedAt         time.Time          `gorm:"column:created_at" json:"created_at"`
	UpdatedAt         time.Time          `gorm:"column:updated_at" json:"updated_at"`
	Payouts           []BountyTierPayout `gorm:"-" json:"payouts,omitempty"`
}

func (BountySubmission) TableName() string {
	return pform.TableName("bounty_submissions")
}

type BountyTierPayout struct {
	ID            int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID      int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	SubmissionID  int64     `gorm:"column:submission_id;not null" json:"submission_id"`
	TierID        string    `gorm:"column:tier_id;not null" json:"tier_id"`
	UserID        int       `gorm:"column:user_id;not null" json:"user_id"`
	RewardCoins   int64     `gorm:"column:reward_coins;not null" json:"reward_coins"`
	RewardDraws   int       `gorm:"column:reward_draws;not null" json:"reward_draws"`
	BillingSynced bool      `gorm:"column:billing_synced;not null" json:"billing_synced"`
	LotterySynced bool      `gorm:"column:lottery_synced;not null" json:"lottery_synced"`
	SyncNote      string    `gorm:"column:sync_note;not null" json:"sync_note,omitempty"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

func (BountyTierPayout) TableName() string {
	return pform.TableName("bounty_tier_payouts")
}

// PublicShowcaseItem exposes only safe public creator showcase attributes on /public/campaigns.
type PublicShowcaseItem struct {
	SubNo             string    `json:"sub_no"`
	CampaignCode      string    `json:"campaign_code"`
	Creator           string    `json:"creator"`
	AuthorHandle      string    `json:"author_handle,omitempty"`
	Platform          string    `json:"platform"`
	VideoURL          string    `json:"video_url"`
	VideoTitle        string    `json:"video_title"`
	ViewsCount        int64     `json:"views_count"`
	LikesCount        int64     `json:"likes_count"`
	SharesCount       int64     `json:"shares_count"`
	TotalCoinsAwarded int64     `json:"total_coins_awarded"`
	TotalDrawsAwarded int       `json:"total_draws_awarded"`
	CreatedAt         time.Time `json:"created_at"`
}

func hydrateCampaign(c *BountyCampaign) {
	if c == nil {
		return
	}
	var tiers []BountyTier
	if len(c.TiersJSON) > 0 {
		_ = json.Unmarshal([]byte(c.TiersJSON), &tiers)
	}
	if tiers == nil {
		tiers = []BountyTier{}
	}
	c.Tiers = tiers
	c.AllowedPlatformsList = parsePlatformsList(c.AllowedPlatforms)
}

func normalizePlatformAlias(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	switch p {
	case "yt", "youtube", "youtu.be":
		return "youtube"
	case "tt", "tiktok":
		return "tiktok"
	case "x", "twitter":
		return "x"
	case "fb", "facebook":
		return "facebook"
	case "ig", "ins", "instagram":
		return "instagram"
	case "other", "*", "all":
		if p == "*" || p == "all" {
			return "*"
		}
		return "other"
	default:
		return p
	}
}

func parsePlatformsList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{"youtube", "tiktok", "x", "facebook", "instagram"}
	}
	var parts []string
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &parts)
	} else {
		parts = strings.Split(trimmed, ",")
	}
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, item := range parts {
		norm := normalizePlatformAlias(item)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return []string{"youtube", "tiktok", "x", "facebook", "instagram"}
	}
	return out
}

func normalizeAllowedPlatformsField(raw any) (string, error) {
	if raw == nil {
		return "youtube,tiktok,x,facebook,instagram", nil
	}
	var tokens []string
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return "youtube,tiktok,x,facebook,instagram", nil
		}
		tokens = parsePlatformsList(v)
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				tokens = append(tokens, s)
			}
		}
	case []string:
		tokens = append(tokens, v...)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", errors.New("invalid allowed_platforms format")
		}
		tokens = parsePlatformsList(string(b))
	}

	validSet := map[string]bool{
		"youtube": true, "tiktok": true, "x": true,
		"facebook": true, "instagram": true, "other": true, "*": true,
	}
	seen := make(map[string]bool)
	clean := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		norm := normalizePlatformAlias(tok)
		if norm == "" || seen[norm] {
			continue
		}
		if !validSet[norm] {
			return "", fmt.Errorf("unsupported platform %q (allowed: youtube,tiktok,x,facebook,instagram,other)", tok)
		}
		seen[norm] = true
		clean = append(clean, norm)
	}
	if len(clean) == 0 {
		return "youtube,tiktok,x,facebook,instagram", nil
	}
	return strings.Join(clean, ","), nil
}

func isPlatformAllowed(allowedCSV, platform string) bool {
	list := parsePlatformsList(allowedCSV)
	platform = normalizePlatformAlias(platform)
	for _, p := range list {
		if p == "*" || p == platform {
			return true
		}
	}
	return false
}

func validateAndNormalizeTiers(tiers []BountyTier, rawJSON pform.RawJSON) ([]BountyTier, pform.RawJSON, error) {
	resolved := tiers
	if len(resolved) == 0 && len(rawJSON) > 0 && string(rawJSON) != "null" {
		if err := json.Unmarshal([]byte(rawJSON), &resolved); err != nil {
			return nil, nil, fmt.Errorf("tiers_json must be a valid JSON array: %w", err)
		}
	}
	if len(resolved) == 0 {
		return nil, nil, errors.New("at least one reward tier is required")
	}
	if len(resolved) > 30 {
		return nil, nil, errors.New("at most 30 reward tiers are supported per campaign")
	}
	seen := make(map[string]bool, len(resolved))
	clean := make([]BountyTier, 0, len(resolved))
	for idx, t := range resolved {
		tid := strings.TrimSpace(t.TierID)
		if tid == "" {
			tid = fmt.Sprintf("t%d", idx+1)
		}
		if !reTierID.MatchString(tid) {
			return nil, nil, fmt.Errorf("invalid tier_id %q (use alphanumeric, underscore, or hyphen)", tid)
		}
		if seen[tid] {
			return nil, nil, fmt.Errorf("duplicate tier_id %q in campaign tiers", tid)
		}
		seen[tid] = true
		if t.MinViews < 0 || t.MinLikes < 0 || t.MinShares < 0 {
			return nil, nil, fmt.Errorf("tier %q thresholds cannot be negative", tid)
		}
		if t.RewardCoins < 0 || t.RewardDraws < 0 {
			return nil, nil, fmt.Errorf("tier %q rewards cannot be negative", tid)
		}
		if t.RewardCoins == 0 && t.RewardDraws == 0 {
			return nil, nil, fmt.Errorf("tier %q must award at least fixed coins or lottery draws", tid)
		}
		lbl := strings.TrimSpace(t.Label)
		if lbl == "" {
			lbl = fmt.Sprintf("Tier %d", idx+1)
		}
		clean = append(clean, BountyTier{
			TierID:      tid,
			Label:       lbl,
			MinViews:    t.MinViews,
			MinLikes:    t.MinLikes,
			MinShares:   t.MinShares,
			RewardCoins: t.RewardCoins,
			RewardDraws: t.RewardDraws,
		})
	}
	encoded, err := json.Marshal(clean)
	if err != nil {
		return nil, nil, err
	}
	return clean, pform.RawJSON(encoded), nil
}

// generateClaimTag generates a cryptographically random anti-spoof tag like "#PF-7X9K2M".
func generateClaimTag() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.Grow(10)
	sb.WriteString("#PF-")
	for _, v := range b {
		sb.WriteByte(claimTagAlphabet[int(v)%len(claimTagAlphabet)])
	}
	return sb.String(), nil
}

// generateSubNo generates a collision-resistant submission number like "SUB-20261207-7F8A9C12".
func generateSubNo() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("SUB-%s-%s", time.Now().UTC().Format("20060102"), strings.ToUpper(hex.EncodeToString(b[:]))), nil
}
