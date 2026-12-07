package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errOrderNotFound   = errors.New("order not found")
	errAmountMismatch  = errors.New("payment amount mismatch")
	errPlanNotFound    = errors.New("plan not found or disabled")
	errCodeNotFound    = errors.New("兑换码不存在")
	errCodeDisabled    = errors.New("兑换码已停用")
	errCodeExpired     = errors.New("兑换码已过期")
	errCodeExhausted   = errors.New("兑换码核销次数已用尽")
	errAlreadyRedeemed = errors.New("当前租户已兑换过该卡密，不可重复核销")

	planCodeRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,47}$`)
	codePrefixRe = regexp.MustCompile(`^[A-Z0-9]{1,12}$`)
)

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// ── Models ──────────────────────────────────────────────────────────

type SubPlan struct {
	Code         string         `gorm:"primaryKey;column:code" json:"code"`
	Name         string         `gorm:"column:name" json:"name"`
	Interval     string         `gorm:"column:interval" json:"interval"`
	PriceCents   int64          `gorm:"column:price_cents" json:"priceCents"`
	Currency     string         `gorm:"column:currency" json:"currency"`
	GrantCredits int64          `gorm:"column:grant_credits" json:"grantCredits"`
	SeatLimit    int            `gorm:"column:seat_limit" json:"seatLimit"`
	FeaturesJSON string         `gorm:"column:features_json" json:"featuresJson"`
	Features     map[string]any `gorm:"-" json:"features"`
	Enabled      bool           `gorm:"column:enabled" json:"enabled"`
	SortOrder    int            `gorm:"column:sort_order" json:"sortOrder"`
	UpdatedAt    time.Time      `gorm:"column:updated_at" json:"updatedAt"`
}

func (SubPlan) TableName() string { return pform.TableName("sub_plans") }

func (p *SubPlan) HydrateFeatures() {
	out := map[string]any{}
	if raw := strings.TrimSpace(p.FeaturesJSON); raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	p.Features = out
}

type SubSubscription struct {
	TenantID           int       `gorm:"primaryKey;column:tenant_id" json:"tenantId"`
	PlanCode           string    `gorm:"column:plan_code" json:"planCode"`
	Status             string    `gorm:"column:status" json:"status"`
	SeatLimit          int       `gorm:"column:seat_limit" json:"seatLimit"`
	CurrentPeriodStart time.Time `gorm:"column:current_period_start" json:"currentPeriodStart"`
	CurrentPeriodEnd   time.Time `gorm:"column:current_period_end" json:"currentPeriodEnd"`
	UpdatedAt          time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (SubSubscription) TableName() string { return pform.TableName("sub_subscriptions") }

type SubOrder struct {
	OrderNo      string     `gorm:"primaryKey;column:order_no" json:"orderNo"`
	TenantID     int        `gorm:"column:tenant_id" json:"tenantId"`
	UserID       int        `gorm:"column:user_id" json:"userId"`
	PlanCode     string     `gorm:"column:plan_code" json:"planCode"`
	Channel      string     `gorm:"column:channel" json:"channel"`
	AmountCents  int64      `gorm:"column:amount_cents" json:"amountCents"`
	GrantCredits int64      `gorm:"column:grant_credits" json:"grantCredits"`
	DurationDays int        `gorm:"column:duration_days" json:"durationDays"`
	PayOrderNo   string     `gorm:"column:pay_order_no" json:"payOrderNo"`
	PayURL       string     `gorm:"column:pay_url" json:"payUrl"`
	Status       string     `gorm:"column:status" json:"status"`
	PaidAt       *time.Time `gorm:"column:paid_at" json:"paidAt,omitempty"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"createdAt"`
}

func (SubOrder) TableName() string { return pform.TableName("sub_orders") }

type SubRedeemCode struct {
	Code         string     `gorm:"primaryKey;column:code" json:"code"`
	BatchName    string     `gorm:"column:batch_name" json:"batchName"`
	PlanCode     string     `gorm:"column:plan_code" json:"planCode"`
	DurationDays int        `gorm:"column:duration_days" json:"durationDays"`
	GrantCredits int64      `gorm:"column:grant_credits" json:"grantCredits"`
	MaxUses      int        `gorm:"column:max_uses" json:"maxUses"`
	UsedCount    int        `gorm:"column:used_count" json:"usedCount"`
	Enabled      bool       `gorm:"column:enabled" json:"enabled"`
	ExpiresAt    *time.Time `gorm:"column:expires_at" json:"expiresAt,omitempty"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"createdAt"`
}

func (SubRedeemCode) TableName() string { return pform.TableName("sub_redeem_codes") }

type SubRedemption struct {
	ID             int64     `gorm:"primaryKey;autoIncrement;column:id" json:"id"`
	Code           string    `gorm:"column:code" json:"code"`
	TenantID       int       `gorm:"column:tenant_id" json:"tenantId"`
	UserID         int       `gorm:"column:user_id" json:"userId"`
	PlanCode       string    `gorm:"column:plan_code" json:"planCode"`
	GrantedCredits int64     `gorm:"column:granted_credits" json:"grantedCredits"`
	CreatedAt      time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (SubRedemption) TableName() string { return pform.TableName("sub_redemptions") }

// ── Seed & Helpers ──────────────────────────────────────────────────

func defaultFreePlan() SubPlan {
	p := SubPlan{
		Code:         "free",
		Name:         "免费体验版",
		Interval:     "month",
		PriceCents:   0,
		Currency:     "CNY",
		GrantCredits: 100,
		SeatLimit:    1,
		FeaturesJSON: `{"rpm":20,"ragDocs":10}`,
		Enabled:      true,
		SortOrder:    10,
		UpdatedAt:    time.Now().UTC(),
	}
	p.HydrateFeatures()
	return p
}

func seedDefaultPlans(db *gorm.DB) error {
	now := time.Now().UTC()
	seeds := []SubPlan{
		{
			Code:         "free",
			Name:         "免费体验版",
			Interval:     "month",
			PriceCents:   0,
			Currency:     "CNY",
			GrantCredits: 100,
			SeatLimit:    1,
			FeaturesJSON: `{"rpm":20,"ragDocs":10}`,
			Enabled:      true,
			SortOrder:    10,
			UpdatedAt:    now,
		},
		{
			Code:         "pro",
			Name:         "Pro 专业版月卡",
			Interval:     "month",
			PriceCents:   4900,
			Currency:     "CNY",
			GrantCredits: 5000,
			SeatLimit:    5,
			FeaturesJSON: `{"rpm":120,"ragDocs":500,"priorityQueue":true}`,
			Enabled:      true,
			SortOrder:    20,
			UpdatedAt:    now,
		},
		{
			Code:         "team",
			Name:         "Team 团队旗舰版月卡",
			Interval:     "month",
			PriceCents:   19900,
			Currency:     "CNY",
			GrantCredits: 30000,
			SeatLimit:    25,
			FeaturesJSON: `{"rpm":600,"ragDocs":5000,"priorityQueue":true,"sso":true}`,
			Enabled:      true,
			SortOrder:    30,
			UpdatedAt:    now,
		},
	}
	for _, p := range seeds {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "code"}},
			DoNothing: true,
		}).Create(&p).Error; err != nil {
			return err
		}
	}
	return nil
}

func durationDaysForInterval(interval string) int {
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "year", "annual":
		return 365
	case "quarter":
		return 90
	case "week":
		return 7
	case "lifetime", "forever":
		return 36500
	default:
		return 30
	}
}

func generateOrderNo() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("SUB-%s-%s", time.Now().UTC().Format("20060102150405"), strings.ToUpper(hex.EncodeToString(b)))
}

func generateRedeemCode(prefix string) (string, error) {
	p := strings.ToUpper(strings.TrimSpace(prefix))
	if p == "" {
		p = "PF"
	}
	seg := func(n int) (string, error) {
		var sb strings.Builder
		sb.Grow(n)
		max := big.NewInt(int64(len(codeAlphabet)))
		for i := 0; i < n; i++ {
			idx, err := rand.Int(rand.Reader, max)
			if err != nil {
				return "", err
			}
			sb.WriteByte(codeAlphabet[idx.Int64()])
		}
		return sb.String(), nil
	}
	s1, err := seg(4)
	if err != nil {
		return "", err
	}
	s2, err := seg(4)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s-%s", p, s1, s2), nil
}

func listPlans(db *gorm.DB, onlyEnabled bool) ([]SubPlan, error) {
	var rows []SubPlan
	q := db.Order("sort_order ASC, code ASC")
	if onlyEnabled {
		q = q.Where("enabled = ?", true)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].HydrateFeatures()
	}
	return rows, nil
}

// CurrentEntitlementView represents the unified response of GET /api/sub/current.
type CurrentEntitlementView struct {
	TenantID        int             `json:"tenantId"`
	Subscription    SubSubscription `json:"subscription"`
	Plan            SubPlan         `json:"plan"`
	Features        map[string]any  `json:"features"`
	Expired         bool            `json:"expired"`
	WalletBalance   int64           `json:"walletBalance"`
	WalletConnected bool            `json:"walletConnected"`
}

func buildCurrentEntitlement(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, tenantID int) (*CurrentEntitlementView, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	now := time.Now().UTC()

	var sub SubSubscription
	err := db.Where("tenant_id = ?", tenantID).First(&sub).Error
	wasExpired := false

	if errors.Is(err, gorm.ErrRecordNotFound) {
		free := defaultFreePlan()
		_ = db.Where("code = ?", "free").First(&free).Error
		free.HydrateFeatures()
		sub = SubSubscription{
			TenantID:           tenantID,
			PlanCode:           "free",
			Status:             "active",
			SeatLimit:          maxInt(free.SeatLimit, 1),
			CurrentPeriodStart: now,
			CurrentPeriodEnd:   now.Add(3650 * 24 * time.Hour),
			UpdatedAt:          now,
		}
	} else if err != nil {
		return nil, err
	} else if sub.PlanCode != "free" && (sub.Status != "active" || (!sub.CurrentPeriodEnd.IsZero() && !sub.CurrentPeriodEnd.After(now))) {
		wasExpired = true
		free := defaultFreePlan()
		_ = db.Where("code = ?", "free").First(&free).Error
		free.HydrateFeatures()
		sub.PlanCode = "free"
		sub.Status = "active"
		sub.SeatLimit = maxInt(free.SeatLimit, 1)
	}

	var plan SubPlan
	if err := db.Where("code = ?", sub.PlanCode).First(&plan).Error; err != nil {
		plan = defaultFreePlan()
	} else {
		plan.HydrateFeatures()
	}
	if sub.SeatLimit <= 0 {
		sub.SeatLimit = maxInt(plan.SeatLimit, 1)
	}

	var walletBal int64
	walletConnected := false
	if pfc != nil {
		wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if w, werr := pfc.BillingWallet(wCtx, tenantID); werr == nil && w != nil {
			walletBal = w.Balance
			walletConnected = true
		}
		cancel()
	}

	return &CurrentEntitlementView{
		TenantID:        tenantID,
		Subscription:    sub,
		Plan:            plan,
		Features:        plan.Features,
		Expired:         wasExpired,
		WalletBalance:   walletBal,
		WalletConnected: walletConnected,
	}, nil
}

// ── Checkout & Idempotent Order Fulfillment ─────────────────────────

type CheckoutResult struct {
	OrderNo      string           `json:"orderNo"`
	Status       string           `json:"status"`
	AmountCents  int64            `json:"amountCents"`
	GrantCredits int64            `json:"grantCredits"`
	PayURL       string           `json:"payUrl"`
	PayOrderNo   string           `json:"payOrderNo,omitempty"`
	Subscription *SubSubscription `json:"subscription,omitempty"`
}

func createCheckoutOrder(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, tenantID, userID int, actor, planCode, channel string) (*CheckoutResult, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	planCode = strings.ToLower(strings.TrimSpace(planCode))
	var plan SubPlan
	if err := db.Where("code = ? AND enabled = ?", planCode, true).First(&plan).Error; err != nil {
		return nil, errPlanNotFound
	}
	ch := strings.ToLower(strings.TrimSpace(channel))
	if ch == "" {
		ch = "sandbox"
	}

	now := time.Now().UTC()
	orderNo := generateOrderNo()
	durDays := durationDaysForInterval(plan.Interval)

	order := SubOrder{
		OrderNo:      orderNo,
		TenantID:     tenantID,
		UserID:       userID,
		PlanCode:     plan.Code,
		Channel:      ch,
		AmountCents:  plan.PriceCents,
		GrantCredits: plan.GrantCredits,
		DurationDays: durDays,
		Status:       "pending",
		CreatedAt:    now,
	}
	if err := db.WithContext(ctx).Create(&order).Error; err != nil {
		return nil, err
	}

	if plan.PriceCents == 0 {
		fRes, err := fulfillOrder(ctx, db, pfc, orderNo, actor, "FREE-AUTO")
		if err != nil {
			return nil, err
		}
		return &CheckoutResult{
			OrderNo:      orderNo,
			Status:       fRes.Order.Status,
			AmountCents:  0,
			GrantCredits: plan.GrantCredits,
			PayURL:       "",
			Subscription: &fRes.Subscription,
		}, nil
	}

	payURL := consolePrefix + "?mockPay=" + orderNo
	payOrderNo := ""
	if pfc != nil {
		pCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		res, perr := pfc.PayCreateOrder(pCtx, pfclient.PayCreateOrderRequest{
			MchOrderNo: orderNo,
			IfCode:     ch,
			BizOrderNo: orderNo,
			Channel:    ch,
			Amount:     plan.PriceCents,
			Currency:   plan.Currency,
			Subject:    fmt.Sprintf("订阅套餐：%s", plan.Name),
			NotifyURL:  mount + "/webhook/pay",
		})
		cancel()
		if perr == nil && res != nil && strings.TrimSpace(res.PayURL) != "" {
			payURL = strings.TrimSpace(res.PayURL)
			payOrderNo = strings.TrimSpace(res.OrderNo)
		}
	}

	_ = db.WithContext(ctx).Model(&SubOrder{}).Where("order_no = ?", orderNo).Updates(map[string]any{
		"pay_url":      payURL,
		"pay_order_no": payOrderNo,
	}).Error

	return &CheckoutResult{
		OrderNo:      orderNo,
		Status:       "pending",
		AmountCents:  plan.PriceCents,
		GrantCredits: plan.GrantCredits,
		PayURL:       payURL,
		PayOrderNo:   payOrderNo,
	}, nil
}

type FulfillResult struct {
	OK             bool            `json:"ok"`
	Duplicate      bool            `json:"duplicate"`
	Order          SubOrder        `json:"order"`
	Subscription   SubSubscription `json:"subscription"`
	CreditsGranted int64           `json:"creditsGranted"`
	BillingSynced  bool            `json:"billingSynced"`
}

func extendTenantSubscriptionTx(tx *gorm.DB, tenantID int, planCode string, durationDays int, now time.Time) (SubSubscription, error) {
	var plan SubPlan
	hasPlan := tx.Where("code = ?", planCode).First(&plan).Error == nil
	seatLimit := 1
	if hasPlan && plan.SeatLimit > 0 {
		seatLimit = plan.SeatLimit
	}

	var sub SubSubscription
	err := tx.Where("tenant_id = ?", tenantID).First(&sub).Error
	dur := time.Duration(maxInt(durationDays, 1)) * 24 * time.Hour

	if errors.Is(err, gorm.ErrRecordNotFound) {
		sub = SubSubscription{
			TenantID:           tenantID,
			PlanCode:           planCode,
			Status:             "active",
			SeatLimit:          seatLimit,
			CurrentPeriodStart: now,
			CurrentPeriodEnd:   now.Add(dur),
			UpdatedAt:          now,
		}
		if err := tx.Create(&sub).Error; err != nil {
			return sub, err
		}
		return sub, nil
	}
	if err != nil {
		return sub, err
	}

	if sub.CurrentPeriodEnd.After(now) {
		sub.CurrentPeriodEnd = sub.CurrentPeriodEnd.Add(dur)
	} else {
		sub.CurrentPeriodStart = now
		sub.CurrentPeriodEnd = now.Add(dur)
	}
	sub.PlanCode = planCode
	sub.Status = "active"
	if hasPlan && plan.SeatLimit > 0 {
		sub.SeatLimit = plan.SeatLimit
	}
	sub.UpdatedAt = now
	if err := tx.Save(&sub).Error; err != nil {
		return sub, err
	}
	return sub, nil
}

func fulfillOrder(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, orderNo, actor, payOrderNo string) (*FulfillResult, error) {
	return fulfillOrderWithAmountCheck(ctx, db, pfc, orderNo, actor, payOrderNo, 0)
}

func fulfillOrderWithAmountCheck(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, orderNo, actor, payOrderNo string, reportedAmount int64) (*FulfillResult, error) {
	orderNo = strings.TrimSpace(orderNo)
	if orderNo == "" {
		return nil, errOrderNotFound
	}

	var checkOrder SubOrder
	if err := db.WithContext(ctx).Where("order_no = ?", orderNo).First(&checkOrder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errOrderNotFound
		}
		return nil, err
	}
	if reportedAmount > 0 && checkOrder.AmountCents > 0 && reportedAmount != checkOrder.AmountCents {
		return nil, fmt.Errorf("%w: order=%d callback=%d", errAmountMismatch, checkOrder.AmountCents, reportedAmount)
	}

	var (
		alreadyFulfilled bool
		order            SubOrder
		sub              SubSubscription
	)

	err := pform.Transaction(ctx, db, func(tx *gorm.DB) error {
		now := time.Now().UTC()
		updates := map[string]any{
			"status":  "paid",
			"paid_at": &now,
		}
		if strings.TrimSpace(payOrderNo) != "" {
			updates["pay_order_no"] = strings.TrimSpace(payOrderNo)
		}

		res := tx.Model(&SubOrder{}).
			Where("order_no = ? AND status = ?", orderNo, "pending").
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			alreadyFulfilled = true
			if err := tx.Where("order_no = ?", orderNo).First(&order).Error; err != nil {
				return err
			}
			_ = tx.Where("tenant_id = ?", order.TenantID).First(&sub).Error
			return nil
		}

		if err := tx.Where("order_no = ?", orderNo).First(&order).Error; err != nil {
			return err
		}
		var sErr error
		sub, sErr = extendTenantSubscriptionTx(tx, order.TenantID, order.PlanCode, order.DurationDays, now)
		return sErr
	})
	if err != nil {
		return nil, err
	}

	if alreadyFulfilled {
		return &FulfillResult{
			OK:             true,
			Duplicate:      true,
			Order:          order,
			Subscription:   sub,
			CreditsGranted: 0,
			BillingSynced:  false,
		}, nil
	}

	billingSynced := false
	if order.GrantCredits > 0 && pfc != nil {
		tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, bErr := pfc.BillingTopup(tCtx, pfclient.LedgerMutationRequest{
			TenantID:       order.TenantID,
			Amount:         order.GrantCredits,
			Subject:        fmt.Sprintf("订阅套餐获赠额度:%s (%s)", order.PlanCode, order.OrderNo),
			IdempotencyKey: "sub-order:" + order.OrderNo,
		})
		cancel()
		billingSynced = bErr == nil
	}

	// Best-effort audit & realtime push
	if pfc != nil {
		if actor == "" {
			actor = "system"
		}
		aCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = pfc.AuditRecord(aCtx, pfclient.AuditEvent{
			TenantID: order.TenantID,
			Service:  "svc-sub",
			Actor:    actor,
			Action:   "subscription.fulfill",
			Target:   order.OrderNo,
			Detail:   fmt.Sprintf("plan=%s days=%d credits=%d", order.PlanCode, order.DurationDays, order.GrantCredits),
		})
		_ = pfc.RealtimePush(aCtx, pfclient.RealtimePushRequest{
			TenantID: order.TenantID,
			UserID:   order.UserID,
			Event:    "sub.order.fulfilled",
			Data: map[string]any{
				"orderNo":          order.OrderNo,
				"planCode":         order.PlanCode,
				"grantCredits":     order.GrantCredits,
				"currentPeriodEnd": sub.CurrentPeriodEnd,
			},
		})
		cancel()
	}

	return &FulfillResult{
		OK:             true,
		Duplicate:      false,
		Order:          order,
		Subscription:   sub,
		CreditsGranted: order.GrantCredits,
		BillingSynced:  billingSynced,
	}, nil
}

// ── Redeem Code Engine ──────────────────────────────────────────────

type BatchGenerateInput struct {
	Prefix       string `json:"prefix"`
	Count        int    `json:"count"`
	BatchName    string `json:"batchName"`
	PlanCode     string `json:"planCode"`
	DurationDays int    `json:"durationDays"`
	GrantCredits int64  `json:"grantCredits"`
	MaxUses      int    `json:"maxUses"`
	ValidDays    int    `json:"validDays"`
}

func batchCreateRedeemCodes(ctx context.Context, db *gorm.DB, in BatchGenerateInput) ([]SubRedeemCode, error) {
	if in.Count < 1 || in.Count > 200 {
		return nil, errors.New("count must be between 1 and 200")
	}
	prefix := strings.ToUpper(strings.TrimSpace(in.Prefix))
	if prefix == "" {
		prefix = "PF"
	}
	prefix = strings.TrimRight(prefix, "-")
	if !codePrefixRe.MatchString(prefix) {
		return nil, errors.New("invalid prefix (1-12 uppercase alphanumeric chars)")
	}
	planCode := strings.ToLower(strings.TrimSpace(in.PlanCode))
	if planCode != "" {
		var p SubPlan
		if err := db.WithContext(ctx).Where("code = ?", planCode).First(&p).Error; err != nil {
			return nil, fmt.Errorf("plan %q does not exist", planCode)
		}
	}
	if planCode == "" && in.GrantCredits <= 0 {
		return nil, errors.New("兑换码必须至少配置赠送套餐天数或赠送额度之一")
	}
	if planCode != "" && in.DurationDays <= 0 {
		in.DurationDays = 30
	}
	maxUses := in.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}

	now := time.Now().UTC()
	var expiresAt *time.Time
	if in.ValidDays > 0 {
		exp := now.Add(time.Duration(in.ValidDays) * 24 * time.Hour)
		expiresAt = &exp
	}
	batchName := strings.TrimSpace(in.BatchName)
	if batchName == "" {
		batchName = fmt.Sprintf("BATCH-%s", now.Format("20060102-1504"))
	}

	rows := make([]SubRedeemCode, 0, in.Count)
	seen := make(map[string]bool, in.Count)

	err := pform.Transaction(ctx, db, func(tx *gorm.DB) error {
		for len(rows) < in.Count {
			code, gErr := generateRedeemCode(prefix)
			if gErr != nil {
				return gErr
			}
			if seen[code] {
				continue
			}
			var existing int64
			if err := tx.Model(&SubRedeemCode{}).Where("code = ?", code).Count(&existing).Error; err != nil {
				return err
			}
			if existing > 0 {
				continue
			}
			seen[code] = true
			row := SubRedeemCode{
				Code:         code,
				BatchName:    batchName,
				PlanCode:     planCode,
				DurationDays: maxInt(in.DurationDays, 0),
				GrantCredits: maxInt64(in.GrantCredits, 0),
				MaxUses:      maxUses,
				UsedCount:    0,
				Enabled:      true,
				ExpiresAt:    expiresAt,
				CreatedAt:    now,
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return nil
	})
	return rows, err
}

type RedeemResult struct {
	OK             bool             `json:"ok"`
	Code           string           `json:"code"`
	PlanCode       string           `json:"planCode,omitempty"`
	DurationDays   int              `json:"durationDays"`
	GrantedCredits int64            `json:"grantedCredits"`
	BillingSynced  bool             `json:"billingSynced"`
	Subscription   *SubSubscription `json:"subscription,omitempty"`
}

func redeemCodeForTenant(ctx context.Context, db *gorm.DB, pfc *pfclient.Client, tenantID, userID int, actor, rawCode string) (*RedeemResult, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	if code == "" {
		return nil, errCodeNotFound
	}

	var (
		rc      SubRedeemCode
		subPtr  *SubSubscription
		now     = time.Now().UTC()
	)

	err := pform.Transaction(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Where("code = ?", code).First(&rc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errCodeNotFound
			}
			return err
		}
		if !rc.Enabled {
			return errCodeDisabled
		}
		if rc.ExpiresAt != nil && rc.ExpiresAt.Before(now) {
			return errCodeExpired
		}

		// Guard 1: Check duplicate redemption by the same tenant before checking exhaustion so repeat clicks get clear 409 duplicate error
		var dupCount int64
		if err := tx.Model(&SubRedemption{}).
			Where("code = ? AND tenant_id = ?", code, tenantID).
			Count(&dupCount).Error; err != nil {
			return err
		}
		if dupCount > 0 {
			return errAlreadyRedeemed
		}

		// Guard 2: Check remaining quota
		if rc.UsedCount >= rc.MaxUses {
			return errCodeExhausted
		}

		// Guard 3: Insert UNIQUE(code, tenant_id) redemption record
		redemption := SubRedemption{
			Code:           code,
			TenantID:       tenantID,
			UserID:         userID,
			PlanCode:       rc.PlanCode,
			GrantedCredits: rc.GrantCredits,
			CreatedAt:      now,
		}
		if err := tx.Create(&redemption).Error; err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
				return errAlreadyRedeemed
			}
			return err
		}

		// Guard 4: Atomic used_count increment with CAS bound
		upd := tx.Model(&SubRedeemCode{}).
			Where("code = ? AND enabled = ? AND used_count < max_uses", code, true).
			UpdateColumn("used_count", gorm.Expr("used_count + 1"))
		if upd.Error != nil {
			return upd.Error
		}
		if upd.RowsAffected == 0 {
			return errCodeExhausted
		}

		// Extend subscription if planCode & durationDays configured
		if rc.PlanCode != "" && rc.DurationDays > 0 {
			s, sErr := extendTenantSubscriptionTx(tx, tenantID, rc.PlanCode, rc.DurationDays, now)
			if sErr != nil {
				return sErr
			}
			subPtr = &s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	billingSynced := false
	if rc.GrantCredits > 0 && pfc != nil {
		tCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, bErr := pfc.BillingTopup(tCtx, pfclient.LedgerMutationRequest{
			TenantID:       tenantID,
			Amount:         rc.GrantCredits,
			Subject:        fmt.Sprintf("兑换码核销获赠额度:%s", code),
			IdempotencyKey: fmt.Sprintf("sub-redeem:%s:%d", code, tenantID),
		})
		cancel()
		billingSynced = bErr == nil
	}

	if pfc != nil {
		if actor == "" {
			actor = "tenant-user"
		}
		aCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = pfc.AuditRecord(aCtx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-sub",
			Actor:    actor,
			Action:   "redeem.use",
			Target:   code,
			Detail:   fmt.Sprintf("plan=%s days=%d credits=%d", rc.PlanCode, rc.DurationDays, rc.GrantCredits),
		})
		_ = pfc.RealtimePush(aCtx, pfclient.RealtimePushRequest{
			TenantID: tenantID,
			UserID:   userID,
			Event:    "sub.code.redeemed",
			Data: map[string]any{
				"code":           code,
				"planCode":       rc.PlanCode,
				"durationDays":   rc.DurationDays,
				"grantedCredits": rc.GrantCredits,
			},
		})
		cancel()
	}

	return &RedeemResult{
		OK:             true,
		Code:           code,
		PlanCode:       rc.PlanCode,
		DurationDays:   rc.DurationDays,
		GrantedCredits: rc.GrantCredits,
		BillingSynced:  billingSynced,
		Subscription:   subPtr,
	}, nil
}

// ── Webhook Verification (Fail-Closed) ──────────────────────────────

func verifyWebhookSecret(secret, headerVal string, rawBody []byte) bool {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return false
	}
	hdr := strings.TrimSpace(headerVal)
	if hdr == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(hdr), []byte(secret)) == 1 {
		return true
	}
	if strings.Contains(hdr, "v1=") {
		var tsStr, v1Hex string
		for _, part := range strings.Split(hdr, ",") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "t=") {
				tsStr = strings.TrimPrefix(part, "t=")
			} else if strings.HasPrefix(part, "v1=") {
				v1Hex = strings.ToLower(strings.TrimPrefix(part, "v1="))
			}
		}
		if tsStr != "" && v1Hex != "" {
			if ts, err := strconv.ParseInt(tsStr, 10, 64); err == nil {
				diff := time.Now().Unix() - ts
				if diff >= -300 && diff <= 300 {
					mac := hmac.New(sha256.New, []byte(secret))
					_, _ = mac.Write([]byte(tsStr + "."))
					_, _ = mac.Write(rawBody)
					expected := hex.EncodeToString(mac.Sum(nil))
					if subtle.ConstantTimeCompare([]byte(v1Hex), []byte(expected)) == 1 {
						return true
					}
				}
			}
		}
		return false
	}
	trimmedHex := strings.TrimPrefix(strings.ToLower(hdr), "sha256=")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	expectedHex := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(trimmedHex), []byte(expectedHex)) == 1
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
