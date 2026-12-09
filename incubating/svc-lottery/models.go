package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

const (
	PrizeTypeCoins     = "coins"
	PrizeTypeExtraDraw = "extra_draw"
	PrizeTypeCoupon    = "coupon"
	PrizeTypeItem      = "item"
	PrizeTypeEmpty     = "empty"

	CostSourceDailyFree   = "daily_free"
	CostSourceBonusTicket = "bonus_ticket"
	CostSourceCoins       = "coins"

	GrantSourceAffiliate      = "affiliate"
	GrantSourceBounty         = "bounty"
	GrantSourceReviews        = "reviews"
	GrantSourceAdmin          = "admin"
	GrantSourcePrizeExtraDraw = "prize_extra_draw"

	FulfillmentFulfilled    = "fulfilled"
	FulfillmentPendingClaim = "pending_claim"
	FulfillmentNone         = "none"
)

var (
	codeSlugRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)
	claimAlphabet  = []byte("ABCDEFGHJKLMNPQRSTUVWXYZ23456789")
	drawNoAlphabet = []byte("0123456789ABCDEF")
)

type LotteryCampaign struct {
	ID                 int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID           int       `json:"tenant_id" gorm:"column:tenant_id"`
	Code               string    `json:"code" gorm:"column:code"`
	Title              string    `json:"title" gorm:"column:title"`
	Description        string    `json:"description" gorm:"column:description"`
	Enabled            bool      `json:"enabled" gorm:"column:enabled"`
	DailyFreeDraws     int       `json:"daily_free_draws" gorm:"column:daily_free_draws"`
	CostCoinsPerDraw   int64     `json:"cost_coins_per_draw" gorm:"column:cost_coins_per_draw"`
	MaxPaidDrawsPerDay int       `json:"max_paid_draws_per_day" gorm:"column:max_paid_draws_per_day"`
	Timezone           string    `json:"timezone" gorm:"column:timezone"`
	HideProbabilities  bool      `json:"hide_probabilities" gorm:"column:hide_probabilities"`
	CreatedAt          time.Time `json:"created_at" gorm:"column:created_at"`
	UpdatedAt          time.Time `json:"updated_at" gorm:"column:updated_at"`
}

func (LotteryCampaign) TableName() string {
	return pform.TableName("lottery_campaigns")
}

type LotteryPrize struct {
	ID             int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID       int       `json:"tenant_id" gorm:"column:tenant_id"`
	CampaignID     int64     `json:"campaign_id" gorm:"column:campaign_id"`
	Code           string    `json:"code" gorm:"column:code"`
	Name           string    `json:"name" gorm:"column:name"`
	PrizeType      string    `json:"prize_type" gorm:"column:prize_type"`
	Weight         int       `json:"weight" gorm:"column:weight"`
	TotalStock     int       `json:"total_stock" gorm:"column:total_stock"`
	RemainingStock int       `json:"remaining_stock" gorm:"column:remaining_stock"`
	CoinsAmount    int64     `json:"coins_amount" gorm:"column:coins_amount"`
	ExtraDraws     int       `json:"extra_draws" gorm:"column:extra_draws"`
	RewardValue    string    `json:"reward_value" gorm:"column:reward_value"`
	SortOrder      int       `json:"sort_order" gorm:"column:sort_order"`
	Enabled        bool      `json:"enabled" gorm:"column:enabled"`
	CreatedAt      time.Time `json:"created_at" gorm:"column:created_at"`
	UpdatedAt      time.Time `json:"updated_at" gorm:"column:updated_at"`
}

func (LotteryPrize) TableName() string {
	return pform.TableName("lottery_prizes")
}

type LotteryTicketBalance struct {
	ID           int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID     int       `json:"tenant_id" gorm:"column:tenant_id"`
	CampaignCode string    `json:"campaign_code" gorm:"column:campaign_code"`
	UserID       string    `json:"user_id" gorm:"column:user_id"`
	BonusTickets int       `json:"bonus_tickets" gorm:"column:bonus_tickets"`
	TotalGranted int       `json:"total_granted" gorm:"column:total_granted"`
	TotalUsed    int       `json:"total_used" gorm:"column:total_used"`
	UpdatedAt    time.Time `json:"updated_at" gorm:"column:updated_at"`
}

func (LotteryTicketBalance) TableName() string {
	return pform.TableName("lottery_ticket_balances")
}

type LotteryTicketGrant struct {
	ID             int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID       int       `json:"tenant_id" gorm:"column:tenant_id"`
	CampaignCode   string    `json:"campaign_code" gorm:"column:campaign_code"`
	UserID         string    `json:"user_id" gorm:"column:user_id"`
	Delta          int       `json:"delta" gorm:"column:delta"`
	Source         string    `json:"source" gorm:"column:source"`
	SourceRef      string    `json:"source_ref" gorm:"column:source_ref"`
	IdempotencyKey string    `json:"idempotency_key" gorm:"column:idempotency_key"`
	CreatedAt      time.Time `json:"created_at" gorm:"column:created_at"`
}

func (LotteryTicketGrant) TableName() string {
	return pform.TableName("lottery_ticket_grants")
}

type LotteryDailyUsage struct {
	ID           int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID     int       `json:"tenant_id" gorm:"column:tenant_id"`
	CampaignCode string    `json:"campaign_code" gorm:"column:campaign_code"`
	UserID       string    `json:"user_id" gorm:"column:user_id"`
	DayKey       string    `json:"day_key" gorm:"column:day_key"`
	FreeUsed     int       `json:"free_used" gorm:"column:free_used"`
	PaidUsed     int       `json:"paid_used" gorm:"column:paid_used"`
	UpdatedAt    time.Time `json:"updated_at" gorm:"column:updated_at"`
}

func (LotteryDailyUsage) TableName() string {
	return pform.TableName("lottery_daily_usages")
}

type LotteryDraw struct {
	ID                int64     `json:"id" gorm:"primaryKey;column:id"`
	TenantID          int       `json:"tenant_id" gorm:"column:tenant_id"`
	DrawNo            string    `json:"draw_no" gorm:"column:draw_no"`
	CampaignCode      string    `json:"campaign_code" gorm:"column:campaign_code"`
	UserID            string    `json:"user_id" gorm:"column:user_id"`
	UsernameMasked    string    `json:"username_masked" gorm:"column:username_masked"`
	CostSource        string    `json:"cost_source" gorm:"column:cost_source"`
	CoinsSpent        int64     `json:"coins_spent" gorm:"column:coins_spent"`
	PrizeID           int64     `json:"prize_id" gorm:"column:prize_id"`
	PrizeCode         string    `json:"prize_code" gorm:"column:prize_code"`
	PrizeName         string    `json:"prize_name" gorm:"column:prize_name"`
	PrizeType         string    `json:"prize_type" gorm:"column:prize_type"`
	CoinsWon          int64     `json:"coins_won" gorm:"column:coins_won"`
	ExtraDrawsWon     int       `json:"extra_draws_won" gorm:"column:extra_draws_won"`
	ClaimCode         string    `json:"claim_code" gorm:"column:claim_code"`
	FulfillmentStatus string    `json:"fulfillment_status" gorm:"column:fulfillment_status"`
	BillingSynced     bool      `json:"billing_synced" gorm:"column:billing_synced"`
	CreatedAt         time.Time `json:"created_at" gorm:"column:created_at"`
}

func (LotteryDraw) TableName() string {
	return pform.TableName("lottery_draws")
}

// CampaignDetailView bundles a campaign with its ordered prize list and draw metrics for Admin UI & API.
type CampaignDetailView struct {
	LotteryCampaign
	Prizes             []LotteryPrize `json:"prizes"`
	TotalWeight        int            `json:"total_weight"`
	TotalDraws         int64          `json:"total_draws"`
	PendingClaimsCount int64          `json:"pending_claims_count"`
}

// PublicCampaignView is the storefront-safe campaign representation.
type PublicCampaignView struct {
	Code               string `json:"code"`
	TenantID           int    `json:"tenant_id"`
	Title              string `json:"title"`
	Description        string `json:"description"`
	DailyFreeDraws     int    `json:"daily_free_draws"`
	CostCoinsPerDraw   int64  `json:"cost_coins_per_draw"`
	MaxPaidDrawsPerDay int    `json:"max_paid_draws_per_day"`
	Timezone           string `json:"timezone"`
	HideProbabilities  bool   `json:"hide_probabilities"`
}

// PublicPrizeView omits internal weight & probability when campaign.HideProbabilities is true.
type PublicPrizeView struct {
	ID             int64  `json:"id"`
	Code           string `json:"code"`
	Name           string `json:"name"`
	PrizeType      string `json:"prize_type"`
	CoinsAmount    int64  `json:"coins_amount"`
	ExtraDraws     int    `json:"extra_draws"`
	RewardValue    string `json:"reward_value"`
	SortOrder      int    `json:"sort_order"`
	InStock        bool   `json:"in_stock"`
	UnlimitedStock bool   `json:"unlimited_stock"`
	RemainingStock int    `json:"remaining_stock"`
	Weight         *int   `json:"weight,omitempty"`
	ProbabilityBps *int   `json:"probability_bps,omitempty"`
}

// PublicWinnerView exposes only masked winner info without user_id or claim_code.
type PublicWinnerView struct {
	DrawNo         string    `json:"draw_no"`
	UsernameMasked string    `json:"username_masked"`
	PrizeCode      string    `json:"prize_code"`
	PrizeName      string    `json:"prize_name"`
	PrizeType      string    `json:"prize_type"`
	CoinsWon       int64     `json:"coins_won"`
	ExtraDrawsWon  int       `json:"extra_draws_won"`
	CreatedAt      time.Time `json:"created_at"`
}

type RemainingDrawsSummary struct {
	CampaignCode       string `json:"campaign_code"`
	DayKey             string `json:"day_key"`
	FreeRemaining      int    `json:"free_remaining"`
	FreeUsed           int    `json:"free_used"`
	DailyFreeDraws     int    `json:"daily_free_draws"`
	BonusTickets       int    `json:"bonus_tickets"`
	CostCoinsPerDraw   int64  `json:"cost_coins_per_draw"`
	PaidRemaining      int    `json:"paid_remaining"`
	PaidUsed           int    `json:"paid_used"`
	MaxPaidDrawsPerDay int    `json:"max_paid_draws_per_day"`
}

// flexString accepts either a JSON string ("42") or JSON integer (42) for inter-plugin user_id resilience.
type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = flexString(strings.TrimSpace(str))
		return nil
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return fmt.Errorf("invalid string or integer identifier")
	}
	*s = flexString(strings.TrimSpace(num.String()))
	return nil
}

func normalizeCodeSlug(raw, fieldName string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !codeSlugRE.MatchString(s) {
		return "", fmt.Errorf("%s must match [a-z0-9][a-z0-9_-]{1,62}", fieldName)
	}
	return s, nil
}

func validatePrizeType(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case PrizeTypeCoins, PrizeTypeExtraDraw, PrizeTypeCoupon, PrizeTypeItem, PrizeTypeEmpty:
		return v, nil
	default:
		return "", fmt.Errorf("prize_type must be one of: coins, extra_draw, coupon, item, empty")
	}
}

func validateGrantSource(raw string) (string, error) {
	v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "svc-")
	switch v {
	case GrantSourceAffiliate, GrantSourceBounty, GrantSourceReviews, GrantSourceAdmin, GrantSourcePrizeExtraDraw:
		return v, nil
	default:
		return "", fmt.Errorf("source must be one of: affiliate, bounty, reviews, admin, prize_extra_draw")
	}
}

func normalizeTimezone(raw string) (string, *time.Location, error) {
	tz := strings.TrimSpace(raw)
	if tz == "" {
		return "UTC", time.UTC, nil
	}
	if strings.EqualFold(tz, "utc") {
		return "UTC", time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, fmt.Errorf("invalid IANA timezone %q", tz)
	}
	return tz, loc, nil
}

func campaignDayKey(now time.Time, tz string) string {
	if strings.TrimSpace(tz) == "" || strings.EqualFold(strings.TrimSpace(tz), "UTC") {
		return now.UTC().Format("2006-01-02")
	}
	loc, err := time.LoadLocation(strings.TrimSpace(tz))
	if err != nil || loc == nil {
		return now.UTC().Format("2006-01-02")
	}
	return now.In(loc).Format("2006-01-02")
}

// maskUsername produces storefront-safe masked handles like "u***9" without leaking raw PII.
func maskUsername(username, userID string) string {
	raw := strings.TrimSpace(username)
	if at := strings.IndexByte(raw, '@'); at > 0 {
		raw = raw[:at]
	}
	if raw == "" {
		uid := strings.TrimSpace(userID)
		if uid == "" {
			return "u***0"
		}
		raw = "u" + uid
	}
	runes := []rune(raw)
	if len(runes) == 0 {
		return "u***0"
	}
	if len(runes) == 1 {
		return string(runes[0]) + "***"
	}
	return string(runes[0]) + "***" + string(runes[len(runes)-1])
}

func generateDrawNo(now time.Time) (string, error) {
	buf := make([]byte, 12)
	maxIdx := big.NewInt(int64(len(drawNoAlphabet)))
	for i := range buf {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		buf[i] = drawNoAlphabet[n.Int64()]
	}
	return fmt.Sprintf("DRW-%s-%s", now.UTC().Format("20060102"), string(buf)), nil
}

// generateClaimCode generates an unguessable LTY-XXXX-XXXX claim token via crypto/rand.
func generateClaimCode() (string, error) {
	buf := make([]byte, 8)
	maxIdx := big.NewInt(int64(len(claimAlphabet)))
	for i := range buf {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		buf[i] = claimAlphabet[n.Int64()]
	}
	return fmt.Sprintf("LTY-%s-%s", string(buf[:4]), string(buf[4:])), nil
}

func pickStrPtr(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

func pickBoolPtr(a, b *bool) *bool {
	if a != nil {
		return a
	}
	return b
}

func pickIntPtr(a, b *int) *int {
	if a != nil {
		return a
	}
	return b
}

func pickInt64Ptr(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

func parsePositiveInt(raw string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return def
	}
	return v
}
