package main

import (
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

const (
	PromoterStatusActive    = "active"
	PromoterStatusSuspended = "suspended"

	TriggerTypeSignup = "signup"
	TriggerTypeOrder  = "order"

	RewardStatusPending       = "pending"
	RewardStatusSettled       = "settled"
	RewardStatusClawedBack    = "clawed_back"
	RewardStatusRejectedFraud = "rejected_fraud"
)

// AffiliateProgram configures per-tenant referral rewards, commission bps, cooldown, and anti-fraud rules.
type AffiliateProgram struct {
	ID                   int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID             int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	Name                 string    `gorm:"column:name;not null" json:"name"`
	Enabled              bool      `gorm:"column:enabled;not null" json:"enabled"`
	SignupRewardCoins    int64     `gorm:"column:signup_reward_coins;not null" json:"signup_reward_coins"`
	SignupRewardDraws    int       `gorm:"column:signup_reward_draws;not null" json:"signup_reward_draws"`
	FirstOrderBonusCoins int64     `gorm:"column:first_order_bonus_coins;not null" json:"first_order_bonus_coins"`
	FirstOrderBonusDraws int       `gorm:"column:first_order_bonus_draws;not null" json:"first_order_bonus_draws"`
	OrderCommissionBps   int       `gorm:"column:order_commission_bps;not null" json:"order_commission_bps"`
	CoinsPerCurrencyUnit int64     `gorm:"column:coins_per_currency_unit;not null" json:"coins_per_currency_unit"`
	MinOrderMicros       int64     `gorm:"column:min_order_micros;not null" json:"min_order_micros"`
	CooldownHours        int       `gorm:"column:cooldown_hours;not null" json:"cooldown_hours"`
	MaxDailySignupsPerIP int       `gorm:"column:max_daily_signups_per_ip;not null" json:"max_daily_signups_per_ip"`
	LotteryCampaignCode  string    `gorm:"column:lottery_campaign_code;not null" json:"lottery_campaign_code"`
	UpdatedAt            time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (AffiliateProgram) TableName() string { return pform.TableName("affiliate_programs") }

// AffiliatePromoter tracks a user's referral code, custom slug, funnel metrics, and cumulative settled earnings.
type AffiliatePromoter struct {
	ID               int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID         int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	UserID           int       `gorm:"column:user_id;not null" json:"user_id"`
	RefCode          string    `gorm:"column:ref_code;not null" json:"ref_code"`
	CustomSlug       string    `gorm:"column:custom_slug;not null" json:"custom_slug"`
	Status           string    `gorm:"column:status;not null" json:"status"`
	ClicksCount      int64     `gorm:"column:clicks_count;not null" json:"clicks_count"`
	ReferralsCount   int64     `gorm:"column:referrals_count;not null" json:"referrals_count"`
	OrdersCount      int64     `gorm:"column:orders_count;not null" json:"orders_count"`
	TotalCoinsEarned int64     `gorm:"column:total_coins_earned;not null" json:"total_coins_earned"`
	TotalDrawsEarned int       `gorm:"column:total_draws_earned;not null" json:"total_draws_earned"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"created_at"`
}

func (AffiliatePromoter) TableName() string { return pform.TableName("affiliate_promoters") }

// AffiliateReferral binds an invitee user once per tenant to a promoter with salted SHA-256 IP/UA hashes (zero raw PII).
type AffiliateReferral struct {
	ID                  int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID            int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	InviteeUserID       int       `gorm:"column:invitee_user_id;not null" json:"invitee_user_id"`
	PromoterUserID      int       `gorm:"column:promoter_user_id;not null" json:"promoter_user_id"`
	RefCode             string    `gorm:"column:ref_code;not null" json:"ref_code"`
	IPHash              string    `gorm:"column:ip_hash;not null" json:"ip_hash"`
	UAHash              string    `gorm:"column:ua_hash;not null" json:"ua_hash"`
	FraudFlagged        bool      `gorm:"column:fraud_flagged;not null" json:"fraud_flagged"`
	FraudReason         string    `gorm:"column:fraud_reason;not null" json:"fraud_reason"`
	FirstOrderCompleted bool      `gorm:"column:first_order_completed;not null" json:"first_order_completed"`
	CreatedAt           time.Time `gorm:"column:created_at" json:"created_at"`
}

func (AffiliateReferral) TableName() string { return pform.TableName("affiliate_referrals") }

// AffiliateReward records idempotent signup/order commission payouts, cooldown release timestamps, and billing/lottery sync flags.
type AffiliateReward struct {
	ID                int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID          int       `gorm:"column:tenant_id;not null" json:"tenant_id"`
	RewardNo          string    `gorm:"column:reward_no;not null" json:"reward_no"`
	IdempotencyKey    string    `gorm:"column:idempotency_key;not null" json:"idempotency_key"`
	PromoterUserID    int       `gorm:"column:promoter_user_id;not null" json:"promoter_user_id"`
	InviteeUserID     int       `gorm:"column:invitee_user_id;not null" json:"invitee_user_id"`
	TriggerType       string    `gorm:"column:trigger_type;not null" json:"trigger_type"`
	OrderNo           string    `gorm:"column:order_no;not null" json:"order_no"`
	OrderAmountMicros int64     `gorm:"column:order_amount_micros;not null" json:"order_amount_micros"`
	Currency          string    `gorm:"column:currency;not null" json:"currency"`
	RewardCoins       int64     `gorm:"column:reward_coins;not null" json:"reward_coins"`
	RewardDraws       int       `gorm:"column:reward_draws;not null" json:"reward_draws"`
	Status            string    `gorm:"column:status;not null" json:"status"`
	AvailableAt       int64     `gorm:"column:available_at;not null" json:"available_at"`
	SettledAt         int64     `gorm:"column:settled_at;not null" json:"settled_at"`
	BillingSynced     bool      `gorm:"column:billing_synced;not null" json:"billing_synced"`
	LotterySynced     bool      `gorm:"column:lottery_synced;not null" json:"lottery_synced"`
	Note              string    `gorm:"column:note;not null" json:"note"`
	CreatedAt         time.Time `gorm:"column:created_at" json:"created_at"`
}

func (AffiliateReward) TableName() string { return pform.TableName("affiliate_rewards") }
