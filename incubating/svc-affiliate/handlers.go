package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const refAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var customSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{2,30}$`)

func randomAlphaNum(n int) string {
	if n <= 0 {
		return ""
	}
	buf := make([]byte, n)
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	for i := 0; i < n; i++ {
		buf[i] = refAlphabet[int(raw[i])%len(refAlphabet)]
	}
	return string(buf)
}

func generateRefCode() string {
	return "REF" + randomAlphaNum(5)
}

func generateRewardNo(now time.Time) string {
	return fmt.Sprintf("RWD%s%s", strings.ToUpper(strconv.FormatInt(now.UnixMilli(), 36)), randomAlphaNum(6))
}

// computeCommissionCoins calculates integer coins safely via big.Int with zero floating-point drift.
func computeCommissionCoins(amountMicros int64, amountCoins int64, explicitRewardCoins *int64, coinsPerUnit int64, commissionBps int) int64 {
	if explicitRewardCoins != nil {
		if *explicitRewardCoins < 0 {
			return 0
		}
		return *explicitRewardCoins
	}
	if commissionBps <= 0 {
		return 0
	}
	if amountCoins > 0 {
		num := new(big.Int).Mul(big.NewInt(amountCoins), big.NewInt(int64(commissionBps)))
		return new(big.Int).Div(num, big.NewInt(10_000)).Int64()
	}
	if amountMicros <= 0 || coinsPerUnit <= 0 {
		return 0
	}
	// (amountMicros * coinsPerUnit * commissionBps) / (1_000_000 * 10_000)
	num := new(big.Int).Mul(big.NewInt(amountMicros), big.NewInt(coinsPerUnit))
	num.Mul(num, big.NewInt(int64(commissionBps)))
	den := big.NewInt(1_000_000 * 10_000)
	return new(big.Int).Div(num, den).Int64()
}

// ensureProgram loads or creates the tenant's default AffiliateProgram.
func (s *server) ensureProgram(ctx context.Context, tenantID int) (*AffiliateProgram, error) {
	tCtx := pform.WithTenantID(ctx, tenantID)
	prog, err := s.programs.FirstWhere(tCtx, "1 = 1")
	if err == nil && prog != nil {
		return prog, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	now := time.Now().UTC()
	seed := &AffiliateProgram{
		TenantID:             tenantID,
		Name:                 "默认推广裂变计划",
		Enabled:              true,
		SignupRewardCoins:    50,
		SignupRewardDraws:    1,
		FirstOrderBonusCoins: 100,
		FirstOrderBonusDraws: 1,
		OrderCommissionBps:   500,
		CoinsPerCurrencyUnit: 100,
		MinOrderMicros:       0,
		CooldownHours:        0,
		MaxDailySignupsPerIP: 3,
		LotteryCampaignCode:  "",
		UpdatedAt:            now,
	}
	if cErr := s.programs.Create(tCtx, seed); cErr != nil {
		if pform.IsUniqueViolation(cErr) {
			return s.programs.FirstWhere(tCtx, "1 = 1")
		}
		return nil, cErr
	}
	return seed, nil
}

// ensurePromoter loads or auto-provisions an AffiliatePromoter with a unique ref_code for (tenantID, userID).
func (s *server) ensurePromoter(ctx context.Context, tenantID, userID int) (*AffiliatePromoter, error) {
	tCtx := pform.WithTenantID(ctx, tenantID)
	existing, err := s.promoters.FirstWhere(tCtx, "user_id = ?", userID)
	if err == nil && existing != nil {
		return existing, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	now := time.Now().UTC()
	for attempt := 0; attempt < 10; attempt++ {
		cand := &AffiliatePromoter{
			TenantID:  tenantID,
			UserID:    userID,
			RefCode:   generateRefCode(),
			Status:    PromoterStatusActive,
			CreatedAt: now,
		}
		cErr := s.promoters.Create(tCtx, cand)
		if cErr == nil {
			return cand, nil
		}
		if pform.IsUniqueViolation(cErr) {
			if found, fErr := s.promoters.FirstWhere(tCtx, "user_id = ?", userID); fErr == nil && found != nil {
				return found, nil
			}
			continue
		}
		return nil, cErr
	}
	return nil, errors.New("failed to allocate unique promoter ref_code")
}

func (s *server) findPromoterByCode(ctx context.Context, tx *gorm.DB, tenantID int, code string) (*AffiliatePromoter, error) {
	clean := strings.TrimSpace(code)
	if clean == "" {
		return nil, gorm.ErrRecordNotFound
	}
	repo := s.promoters
	if tx != nil {
		repo = repo.WithTx(tx)
	}
	tCtx := pform.WithTenantID(ctx, tenantID)
	return repo.FirstWhere(
		tCtx,
		"UPPER(ref_code) = ? OR (custom_slug <> '' AND LOWER(custom_slug) = ?)",
		strings.ToUpper(clean),
		strings.ToLower(clean),
	)
}

// ── 1. Promoter Self-Service: GET /api/affiliate/me & PATCH /api/affiliate/me/slug ──

func (s *server) handleMe(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.read", "affiliate.read", "affiliate.bind", "affiliate.write", "affiliate.admin") {
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}

	ctx := c.Request.Context()
	program, err := s.ensureProgram(ctx, tid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load program failed"})
		return
	}

	var (
		promoter        *AffiliatePromoter
		shareParam      string
		recentReferrals = []AffiliateReferral{}
		recentRewards   = []AffiliateReward{}
	)
	if claims.UserId > 0 {
		promoter, err = s.ensurePromoter(ctx, tid, claims.UserId)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "auto-provision promoter failed"})
			return
		}
		shareCode := promoter.RefCode
		if promoter.CustomSlug != "" {
			shareCode = promoter.CustomSlug
		}
		shareParam = "?ref=" + shareCode

		tCtx := pform.WithTenantID(ctx, tid)
		if refs, rErr := s.referrals.All(tCtx, func(db *gorm.DB) *gorm.DB {
			return db.Where("promoter_user_id = ?", claims.UserId).Order("id DESC").Limit(20)
		}); rErr == nil {
			recentReferrals = refs
		}
		if rwds, wErr := s.rewards.All(tCtx, func(db *gorm.DB) *gorm.DB {
			return db.Where("promoter_user_id = ?", claims.UserId).Order("id DESC").Limit(20)
		}); wErr == nil {
			recentRewards = rwds
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"service":          "svc-affiliate",
		"userId":           claims.UserId,
		"username":         claims.Username,
		"role":             claims.Role,
		"tenantId":         tid,
		"isSuperAdmin":     claims.IsSuperAdmin(),
		"promoter":         promoter,
		"share_param":      shareParam,
		"shareParam":       shareParam,
		"program":          program,
		"recent_referrals": recentReferrals,
		"recent_rewards":   recentRewards,
		"capabilities":     s.capabilitiesView(ctx),
	})
}

func (s *server) handleUpdateMySlug(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if claims.UserId <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user identity required"})
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}
	var req struct {
		CustomSlug  string `json:"custom_slug"`
		CustomSlug2 string `json:"customSlug"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(req.CustomSlug))
	if slug == "" {
		slug = strings.ToLower(strings.TrimSpace(req.CustomSlug2))
	}
	if slug != "" && !customSlugRE.MatchString(slug) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "custom_slug must match ^[a-z0-9][a-z0-9_-]{2,30}$"})
		return
	}

	ctx := c.Request.Context()
	promoter, err := s.ensurePromoter(ctx, tid, claims.UserId)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load promoter failed"})
		return
	}
	if promoter.Status == PromoterStatusSuspended {
		c.JSON(http.StatusForbidden, gin.H{"error": "promoter is suspended"})
		return
	}

	tCtx := pform.WithTenantID(ctx, tid)
	if slug != "" {
		if conflict, cErr := s.promoters.FirstWhere(
			tCtx,
			"id <> ? AND (LOWER(custom_slug) = ? OR LOWER(ref_code) = ?)",
			promoter.ID, slug, slug,
		); cErr == nil && conflict != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "custom_slug already taken"})
			return
		}
	}
	if err := s.promoters.Updates(tCtx, promoter.ID, map[string]any{"custom_slug": slug}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "update slug failed"})
		return
	}
	promoter.CustomSlug = slug
	c.JSON(http.StatusOK, gin.H{"ok": true, "promoter": promoter})
}

// ── 2. Public Click Probe: POST /api/affiliate/public/click ──────────────────

func (s *server) handlePublicClick(c *gin.Context) {
	var body struct {
		RefCode   string `json:"ref_code"`
		RefCode2  string `json:"refCode"`
		Ref       string `json:"ref"`
		TenantID  int    `json:"tenant_id"`
		TenantID2 int    `json:"tenantId"`
	}
	if c.Request.ContentLength != 0 {
		_ = c.ShouldBindJSON(&body)
	}

	code := strings.TrimSpace(c.Query("ref"))
	if code == "" {
		code = strings.TrimSpace(c.Query("ref_code"))
	}
	if code == "" {
		code = strings.TrimSpace(c.Query("refCode"))
	}
	if code == "" {
		code = strings.TrimSpace(body.RefCode)
	}
	if code == "" {
		code = strings.TrimSpace(body.RefCode2)
	}
	if code == "" {
		code = strings.TrimSpace(body.Ref)
	}
	if code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "ref_code is required"})
		return
	}

	tid := 0
	if qTid := strings.TrimSpace(c.Query("tenant_id")); qTid != "" {
		if v, err := strconv.Atoi(qTid); err == nil && v > 0 {
			tid = v
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid tenant_id"})
			return
		}
	} else if qTid2 := strings.TrimSpace(c.Query("tenantId")); qTid2 != "" {
		if v, err := strconv.Atoi(qTid2); err == nil && v > 0 {
			tid = v
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid tenantId"})
			return
		}
	} else if body.TenantID > 0 {
		tid = body.TenantID
	} else if body.TenantID2 > 0 {
		tid = body.TenantID2
	}

	ctx := c.Request.Context()
	var (
		promoter *AffiliatePromoter
		err      error
	)
	if tid > 0 {
		promoter, err = s.findPromoterByCode(ctx, nil, tid, code)
	} else {
		// Default tenant 1 first, then fallback to unique code match across tenants when omitted in ?ref=<code>
		promoter, err = s.findPromoterByCode(ctx, nil, 1, code)
		if err != nil {
			var p AffiliatePromoter
			qErr := s.db.WithContext(ctx).
				Where("UPPER(ref_code) = ? OR (custom_slug <> '' AND LOWER(custom_slug) = ?)", strings.ToUpper(code), strings.ToLower(code)).
				Order("id ASC").
				First(&p).Error
			if qErr == nil {
				promoter = &p
				err = nil
			}
		}
	}
	if err != nil || promoter == nil {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "ref_code not found"})
		return
	}
	if promoter.Status == PromoterStatusSuspended {
		c.JSON(http.StatusForbidden, gin.H{"ok": false, "error": "promoter is suspended"})
		return
	}

	if uErr := s.db.WithContext(ctx).
		Model(&AffiliatePromoter{}).
		Where("id = ? AND tenant_id = ?", promoter.ID, promoter.TenantID).
		UpdateColumn("clicks_count", gorm.Expr("clicks_count + 1")).Error; uErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "record click failed"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"ref_code":    promoter.RefCode,
		"tenant_id":   promoter.TenantID,
		"cookie_name": "_pf_ref",
	})
}

// ── 3. Referral Registration Bind: POST /api/affiliate/bind ──────────────────

type bindReferralReq struct {
	RefCode        string `json:"ref_code"`
	RefCode2       string `json:"refCode"`
	Ref            string `json:"ref"`
	InviteeUserID  int    `json:"invitee_user_id"`
	InviteeUserID2 int    `json:"inviteeUserId"`
	ClientIP       string `json:"client_ip"`
	ClientIP2      string `json:"clientIp"`
	UserAgent      string `json:"user_agent"`
	UserAgent2     string `json:"userAgent"`
	TenantID       int    `json:"tenant_id"`
	TenantID2      int    `json:"tenantId"`
}

func (s *server) handleBind(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.bind", "affiliate.bind", "affiliate.write", "affiliate.admin") {
		return
	}

	var req bindReferralReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	bodyTid := req.TenantID
	if bodyTid <= 0 {
		bodyTid = req.TenantID2
	}
	tid, tok := resolveTenantID(c, claims, bodyTid)
	if !tok {
		return
	}

	refCode := strings.TrimSpace(req.RefCode)
	if refCode == "" {
		refCode = strings.TrimSpace(req.RefCode2)
	}
	if refCode == "" {
		refCode = strings.TrimSpace(req.Ref)
	}
	if refCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ref_code is required"})
		return
	}

	reqInvitee := req.InviteeUserID
	if reqInvitee <= 0 {
		reqInvitee = req.InviteeUserID2
	}

	var inviteeUserID int
	switch {
	case claims.TokenType == "service" || claims.TokenType == "app":
		if reqInvitee <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invitee_user_id is required for service calls"})
			return
		}
		inviteeUserID = reqInvitee
	case claims.Role == "admin":
		if reqInvitee > 0 {
			inviteeUserID = reqInvitee
		} else {
			inviteeUserID = claims.UserId
		}
	default:
		if reqInvitee > 0 && reqInvitee != claims.UserId {
			c.JSON(http.StatusForbidden, gin.H{"error": "cannot bind referral for another user"})
			return
		}
		inviteeUserID = claims.UserId
	}
	if inviteeUserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid invitee_user_id required"})
		return
	}

	// Determine client IP without trusting user-spoofed body IP when proxy headers are present
	reqIP := strings.TrimSpace(req.ClientIP)
	if reqIP == "" {
		reqIP = strings.TrimSpace(req.ClientIP2)
	}
	var clientIP string
	if claims.TokenType == "service" || claims.Role == "admin" {
		if reqIP != "" {
			clientIP = reqIP
		} else {
			clientIP = c.ClientIP()
		}
	} else {
		if c.GetHeader("X-Forwarded-For") != "" || c.GetHeader("X-Real-IP") != "" || c.GetHeader("X-Real-Ip") != "" {
			clientIP = c.ClientIP()
		} else if reqIP != "" {
			clientIP = reqIP
		} else {
			clientIP = c.ClientIP()
		}
	}

	userAgent := strings.TrimSpace(req.UserAgent)
	if userAgent == "" {
		userAgent = strings.TrimSpace(req.UserAgent2)
	}
	if userAgent == "" {
		userAgent = c.GetHeader("User-Agent")
	}

	ctx := c.Request.Context()
	program, err := s.ensureProgram(ctx, tid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load program failed"})
		return
	}

	promoter, err := s.findPromoterByCode(ctx, nil, tid, refCode)
	if err != nil || promoter == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "ref_code not found"})
		return
	}
	if promoter.Status == PromoterStatusSuspended {
		c.JSON(http.StatusForbidden, gin.H{"error": "promoter is suspended"})
		return
	}
	// Anti-Fraud Check 1: Block self-referral
	if promoter.UserID == inviteeUserID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "self-referral is not allowed"})
		return
	}

	ipHash := s.hashIP(tid, clientIP)
	uaHash := s.hashUA(tid, userAgent)
	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	var (
		createdRef    *AffiliateReferral
		createdReward *AffiliateReward
		needSettle    bool
		errAlready    = errors.New("already_bound")
	)

	txErr := pform.Transaction(ctx, s.db, func(tx *gorm.DB) error {
		tCtx := pform.WithTenantID(ctx, tid)
		refRepo := s.referrals.WithTx(tx)
		rwdRepo := s.rewards.WithTx(tx)

		// Anti-Fraud Check 2: Single referral per user per tenant
		if existing, fErr := refRepo.FirstWhere(tCtx, "invitee_user_id = ?", inviteeUserID); fErr == nil && existing != nil {
			return errAlready
		}

		// Anti-Fraud Check 3: Salted SHA-256 IP 24h velocity cap
		fraudFlagged := false
		fraudReason := ""
		if ipHash != "" && program.MaxDailySignupsPerIP > 0 {
			var recentSameIP int64
			windowStart := now.Add(-24 * time.Hour)
			if cErr := tx.WithContext(ctx).
				Model(&AffiliateReferral{}).
				Where("tenant_id = ? AND ip_hash = ? AND created_at >= ?", tid, ipHash, windowStart).
				Count(&recentSameIP).Error; cErr != nil {
				return cErr
			}
			if recentSameIP >= int64(program.MaxDailySignupsPerIP) {
				fraudFlagged = true
				fraudReason = fmt.Sprintf("ip_daily_signup_cap_exceeded (%d/%d in 24h)", recentSameIP, program.MaxDailySignupsPerIP)
			}
		}

		refRow := &AffiliateReferral{
			TenantID:            tid,
			InviteeUserID:       inviteeUserID,
			PromoterUserID:      promoter.UserID,
			RefCode:             promoter.RefCode,
			IPHash:              ipHash,
			UAHash:              uaHash,
			FraudFlagged:        fraudFlagged,
			FraudReason:         fraudReason,
			FirstOrderCompleted: false,
			CreatedAt:           now,
		}
		if cErr := refRepo.Create(tCtx, refRow); cErr != nil {
			if pform.IsUniqueViolation(cErr) {
				return errAlready
			}
			return cErr
		}
		createdRef = refRow

		if fraudFlagged {
			rwd := &AffiliateReward{
				TenantID:       tid,
				RewardNo:       generateRewardNo(now),
				IdempotencyKey: fmt.Sprintf("signup:%d", inviteeUserID),
				PromoterUserID: promoter.UserID,
				InviteeUserID:  inviteeUserID,
				TriggerType:    TriggerTypeSignup,
				Currency:       "USD",
				RewardCoins:    0,
				RewardDraws:    0,
				Status:         RewardStatusRejectedFraud,
				AvailableAt:    nowMs,
				Note:           fraudReason,
				CreatedAt:      now,
			}
			if rErr := rwdRepo.Create(tCtx, rwd); rErr != nil {
				return rErr
			}
			createdReward = rwd
			return nil
		}

		// Valid referral increments promoter referrals_count
		if uErr := tx.WithContext(ctx).
			Model(&AffiliatePromoter{}).
			Where("id = ? AND tenant_id = ?", promoter.ID, tid).
			UpdateColumn("referrals_count", gorm.Expr("referrals_count + 1")).Error; uErr != nil {
			return uErr
		}

		if !program.Enabled {
			return nil
		}

		hasReward := program.SignupRewardCoins > 0 || program.SignupRewardDraws > 0
		rwdStatus := RewardStatusSettled
		var settledAt int64 = nowMs
		bSynced := true
		lSynced := true
		note := "signup bound (zero reward configured)"
		if hasReward {
			rwdStatus = RewardStatusPending
			settledAt = 0
			bSynced = false
			lSynced = false
			note = "signup referral reward"
			needSettle = true
		}

		rwd := &AffiliateReward{
			TenantID:       tid,
			RewardNo:       generateRewardNo(now),
			IdempotencyKey: fmt.Sprintf("signup:%d", inviteeUserID),
			PromoterUserID: promoter.UserID,
			InviteeUserID:  inviteeUserID,
			TriggerType:    TriggerTypeSignup,
			Currency:       "USD",
			RewardCoins:    program.SignupRewardCoins,
			RewardDraws:    program.SignupRewardDraws,
			Status:         rwdStatus,
			AvailableAt:    nowMs,
			SettledAt:      settledAt,
			BillingSynced:  bSynced,
			LotterySynced:  lSynced,
			Note:           note,
			CreatedAt:      now,
		}
		if rErr := rwdRepo.Create(tCtx, rwd); rErr != nil {
			return rErr
		}
		createdReward = rwd
		return nil
	})

	if txErr != nil {
		if errors.Is(txErr, errAlready) || pform.IsUniqueViolation(txErr) {
			c.JSON(http.StatusConflict, gin.H{"error": "invitee_user_id already bound"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "bind referral failed"})
		return
	}

	if needSettle && createdReward != nil {
		if settled, sErr := s.settleRewardByID(ctx, createdReward.ID, false); sErr == nil && settled != nil {
			createdReward = settled
		} else if refreshed, fErr := s.globalRewards.Find(ctx, createdReward.ID); fErr == nil && refreshed != nil {
			createdReward = refreshed
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":            true,
		"fraud_flagged": createdRef.FraudFlagged,
		"fraud_reason":  createdRef.FraudReason,
		"referral":      createdRef,
		"reward":        createdReward,
	})
}

// ── 4. Order Paid & Refund Hooks: POST /conversions/order & /conversions/refund ──

type orderConversionReq struct {
	OrderNo            string  `json:"order_no"`
	OrderNo2           string  `json:"orderNo"`
	BuyerUserID        int     `json:"buyer_user_id"`
	BuyerUserID2       int     `json:"buyerUserId"`
	InviteeUserID      int     `json:"invitee_user_id"`
	RefCode            string  `json:"ref_code"`
	RefCode2           string  `json:"refCode"`
	AmountMicros       int64   `json:"amount_micros"`
	AmountMicros2      int64   `json:"amountMicros"`
	OrderAmountMicros  int64   `json:"order_amount_micros"`
	OrderAmountMicros2 int64   `json:"orderAmountMicros"`
	Amount             float64 `json:"amount"`
	AmountCoins        int64   `json:"amount_coins"`
	AmountCoins2       int64   `json:"amountCoins"`
	RewardCoins        *int64  `json:"reward_coins"`
	RewardCoins2       *int64  `json:"rewardCoins"`
	RewardDraws        *int    `json:"reward_draws"`
	RewardDraws2       *int    `json:"rewardDraws"`
	Currency           string  `json:"currency"`
	ClientIP           string  `json:"client_ip"`
	ClientIP2          string  `json:"clientIp"`
	TenantID           int     `json:"tenant_id"`
	TenantID2          int     `json:"tenantId"`
	Note               string  `json:"note"`
}

func (s *server) handleOrderConversion(c *gin.Context) {
	var req orderConversionReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	bodyTid := req.TenantID
	if bodyTid <= 0 {
		bodyTid = req.TenantID2
	}
	_, tid, ok := requireAffiliateWrite(c, bodyTid)
	if !ok {
		return
	}

	orderNo := strings.TrimSpace(req.OrderNo)
	if orderNo == "" {
		orderNo = strings.TrimSpace(req.OrderNo2)
	}
	if orderNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required"})
		return
	}

	buyerUserID := req.BuyerUserID
	if buyerUserID <= 0 {
		buyerUserID = req.BuyerUserID2
	}
	if buyerUserID <= 0 {
		buyerUserID = req.InviteeUserID
	}

	refCode := strings.TrimSpace(req.RefCode)
	if refCode == "" {
		refCode = strings.TrimSpace(req.RefCode2)
	}

	amountMicros := req.AmountMicros
	if amountMicros <= 0 {
		amountMicros = req.AmountMicros2
	}
	if amountMicros <= 0 {
		amountMicros = req.OrderAmountMicros
	}
	if amountMicros <= 0 {
		amountMicros = req.OrderAmountMicros2
	}
	if amountMicros <= 0 && req.Amount > 0 {
		amountMicros = int64(math.Round(req.Amount * 1_000_000))
	}

	amountCoins := req.AmountCoins
	if amountCoins <= 0 {
		amountCoins = req.AmountCoins2
	}

	explicitCoins := req.RewardCoins
	if explicitCoins == nil {
		explicitCoins = req.RewardCoins2
	}
	explicitDraws := req.RewardDraws
	if explicitDraws == nil {
		explicitDraws = req.RewardDraws2
	}

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = "USD"
	}
	clientIP := strings.TrimSpace(req.ClientIP)
	if clientIP == "" {
		clientIP = strings.TrimSpace(req.ClientIP2)
	}

	ctx := c.Request.Context()
	tCtx := pform.WithTenantID(ctx, tid)
	program, err := s.ensureProgram(ctx, tid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load program failed"})
		return
	}

	idemKey := "order:" + orderNo
	if existing, fErr := s.rewards.FirstWhere(tCtx, "idempotency_key = ?", idemKey); fErr == nil && existing != nil {
		c.JSON(http.StatusOK, gin.H{
			"ok":        true,
			"matched":   true,
			"duplicate": true,
			"reward":    existing,
		})
		return
	}

	if !program.Enabled {
		c.JSON(http.StatusOK, gin.H{"ok": true, "matched": false, "reason": "program_disabled"})
		return
	}

	effectiveMicros := amountMicros
	if effectiveMicros <= 0 && amountCoins > 0 && program.CoinsPerCurrencyUnit > 0 {
		effectiveMicros = (amountCoins * 1_000_000) / program.CoinsPerCurrencyUnit
	}
	if program.MinOrderMicros > 0 && effectiveMicros < program.MinOrderMicros {
		c.JSON(http.StatusOK, gin.H{"ok": true, "matched": false, "reason": "below_min_order_micros"})
		return
	}

	now := time.Now().UTC()
	nowMs := now.UnixMilli()

	var (
		matched          bool
		skipReason       string
		duplicate        bool
		createdReward    *AffiliateReward
		firstOrderApplied bool
		settleNow        bool
	)

	txErr := pform.Transaction(ctx, s.db, func(tx *gorm.DB) error {
		rwdRepo := s.rewards.WithTx(tx)
		promRepo := s.promoters.WithTx(tx)

		if existing, fErr := rwdRepo.FirstWhere(tCtx, "idempotency_key = ?", idemKey); fErr == nil && existing != nil {
			matched = true
			duplicate = true
			createdReward = existing
			return nil
		}

		var (
			referral *AffiliateReferral
			promoter *AffiliatePromoter
		)

		if buyerUserID > 0 {
			var refRow AffiliateReferral
			q := pform.LockForUpdate(tx.WithContext(ctx)).
				Where("tenant_id = ? AND invitee_user_id = ?", tid, buyerUserID).
				First(&refRow)
			if q.Error == nil {
				referral = &refRow
			} else if !errors.Is(q.Error, gorm.ErrRecordNotFound) {
				return q.Error
			} else if refCode != "" {
				// First bind via direct ref_code on paid checkout
				candProm, pErr := s.findPromoterByCode(ctx, tx, tid, refCode)
				if pErr == nil && candProm != nil {
					if candProm.Status == PromoterStatusSuspended {
						skipReason = "promoter_suspended"
						return nil
					}
					if candProm.UserID == buyerUserID {
						skipReason = "self_referral_blocked"
						return nil
					}
					ipHash := s.hashIP(tid, clientIP)
					fraudFlagged := false
					fraudReason := ""
					if ipHash != "" && program.MaxDailySignupsPerIP > 0 {
						var cnt int64
						_ = tx.WithContext(ctx).Model(&AffiliateReferral{}).
							Where("tenant_id = ? AND ip_hash = ? AND created_at >= ?", tid, ipHash, now.Add(-24*time.Hour)).
							Count(&cnt).Error
						if cnt >= int64(program.MaxDailySignupsPerIP) {
							fraudFlagged = true
							fraudReason = "ip_daily_signup_cap_exceeded"
						}
					}
					newRef := &AffiliateReferral{
						TenantID:            tid,
						InviteeUserID:       buyerUserID,
						PromoterUserID:      candProm.UserID,
						RefCode:             candProm.RefCode,
						IPHash:              ipHash,
						FraudFlagged:        fraudFlagged,
						FraudReason:         fraudReason,
						FirstOrderCompleted: false,
						CreatedAt:           now,
					}
					if cErr := s.referrals.WithTx(tx).Create(tCtx, newRef); cErr != nil {
						return cErr
					}
					if !fraudFlagged {
						_ = tx.WithContext(ctx).Model(&AffiliatePromoter{}).
							Where("id = ? AND tenant_id = ?", candProm.ID, tid).
							UpdateColumn("referrals_count", gorm.Expr("referrals_count + 1")).Error
					}
					referral = newRef
					promoter = candProm
				}
			}
		} else if refCode != "" {
			// Guest checkout with direct ref_code (commission without user referral row)
			candProm, pErr := s.findPromoterByCode(ctx, tx, tid, refCode)
			if pErr == nil && candProm != nil {
				promoter = candProm
			}
		}

		if referral != nil {
			if referral.FraudFlagged {
				skipReason = "referral_fraud_flagged"
				return nil
			}
			if promoter == nil {
				p, pErr := promRepo.FirstWhere(tCtx, "user_id = ?", referral.PromoterUserID)
				if pErr != nil || p == nil {
					skipReason = "promoter_not_found"
					return nil
				}
				promoter = p
			}
		}

		if promoter == nil {
			skipReason = "not_referred"
			return nil
		}
		if promoter.Status == PromoterStatusSuspended {
			skipReason = "promoter_suspended"
			return nil
		}
		if buyerUserID > 0 && promoter.UserID == buyerUserID {
			skipReason = "self_referral_blocked"
			return nil
		}

		totalCoins := computeCommissionCoins(
			amountMicros,
			amountCoins,
			explicitCoins,
			program.CoinsPerCurrencyUnit,
			program.OrderCommissionBps,
		)
		totalDraws := 0
		if explicitDraws != nil && *explicitDraws > 0 {
			totalDraws = *explicitDraws
		}

		if referral != nil && !referral.FirstOrderCompleted && effectiveMicros >= program.MinOrderMicros {
			totalCoins += program.FirstOrderBonusCoins
			totalDraws += program.FirstOrderBonusDraws
			if uErr := tx.WithContext(ctx).
				Model(&AffiliateReferral{}).
				Where("id = ? AND tenant_id = ?", referral.ID, tid).
				Update("first_order_completed", true).Error; uErr != nil {
				return uErr
			}
			firstOrderApplied = true
		}

		availableAt := nowMs
		if program.CooldownHours > 0 {
			availableAt = nowMs + int64(program.CooldownHours)*int64(time.Hour/time.Millisecond)
		} else {
			settleNow = true
		}

		note := strings.TrimSpace(req.Note)
		if note == "" {
			if firstOrderApplied {
				note = "first order bonus + order commission"
			} else {
				note = "order commission"
			}
		}

		rwd := &AffiliateReward{
			TenantID:          tid,
			RewardNo:          generateRewardNo(now),
			IdempotencyKey:    idemKey,
			PromoterUserID:    promoter.UserID,
			InviteeUserID:     buyerUserID,
			TriggerType:       TriggerTypeOrder,
			OrderNo:           orderNo,
			OrderAmountMicros: effectiveMicros,
			Currency:          currency,
			RewardCoins:       totalCoins,
			RewardDraws:       totalDraws,
			Status:            RewardStatusPending,
			AvailableAt:       availableAt,
			Note:              note,
			CreatedAt:         now,
		}
		if cErr := rwdRepo.Create(tCtx, rwd); cErr != nil {
			if pform.IsUniqueViolation(cErr) {
				if ex, fErr := rwdRepo.FirstWhere(tCtx, "idempotency_key = ?", idemKey); fErr == nil && ex != nil {
					matched = true
					duplicate = true
					createdReward = ex
					settleNow = false
					return nil
				}
			}
			return cErr
		}

		if uErr := tx.WithContext(ctx).
			Model(&AffiliatePromoter{}).
			Where("id = ? AND tenant_id = ?", promoter.ID, tid).
			UpdateColumn("orders_count", gorm.Expr("orders_count + 1")).Error; uErr != nil {
			return uErr
		}

		matched = true
		createdReward = rwd
		return nil
	})

	if txErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "process order conversion failed"})
		return
	}
	if !matched {
		c.JSON(http.StatusOK, gin.H{
			"ok":      true,
			"matched": false,
			"reason":  skipReason,
		})
		return
	}

	if settleNow && !duplicate && createdReward != nil {
		if settled, sErr := s.settleRewardByID(ctx, createdReward.ID, false); sErr == nil && settled != nil {
			createdReward = settled
		} else if refreshed, fErr := s.globalRewards.Find(ctx, createdReward.ID); fErr == nil && refreshed != nil {
			createdReward = refreshed
		}
	} else if !settleNow && !duplicate {
		s.wakeWorker()
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":                  true,
		"matched":             true,
		"duplicate":           duplicate,
		"first_order_applied": firstOrderApplied,
		"reward":              createdReward,
	})
}

func (s *server) handleRefundConversion(c *gin.Context) {
	var req struct {
		OrderNo   string `json:"order_no"`
		OrderNo2  string `json:"orderNo"`
		Reason    string `json:"reason"`
		TenantID  int    `json:"tenant_id"`
		TenantID2 int    `json:"tenantId"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	bodyTid := req.TenantID
	if bodyTid <= 0 {
		bodyTid = req.TenantID2
	}
	claims, tid, ok := requireAffiliateWrite(c, bodyTid)
	if !ok {
		return
	}

	orderNo := strings.TrimSpace(req.OrderNo)
	if orderNo == "" {
		orderNo = strings.TrimSpace(req.OrderNo2)
	}
	if orderNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required"})
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "order refunded during cooldown window"
	}

	ctx := c.Request.Context()
	var (
		found          bool
		clawedBack     bool
		alreadySettled bool
		duplicate      bool
		outReward      *AffiliateReward
	)

	txErr := pform.Transaction(ctx, s.db, func(tx *gorm.DB) error {
		var rwd AffiliateReward
		err := pform.LockForUpdate(tx.WithContext(ctx)).
			Where("tenant_id = ? AND (idempotency_key = ? OR (trigger_type = ? AND order_no = ?))", tid, "order:"+orderNo, TriggerTypeOrder, orderNo).
			First(&rwd).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		found = true
		switch rwd.Status {
		case RewardStatusPending:
			if uErr := tx.WithContext(ctx).
				Model(&AffiliateReward{}).
				Where("id = ? AND tenant_id = ? AND status = ?", rwd.ID, tid, RewardStatusPending).
				Updates(map[string]any{
					"status": RewardStatusClawedBack,
					"note":   reason,
				}).Error; uErr != nil {
				return uErr
			}
			rwd.Status = RewardStatusClawedBack
			rwd.Note = reason
			clawedBack = true
		case RewardStatusClawedBack:
			clawedBack = true
			duplicate = true
		case RewardStatusSettled:
			alreadySettled = true
		}
		outReward = &rwd
		return nil
	})

	if txErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "process refund conversion failed"})
		return
	}
	if !found {
		c.JSON(http.StatusOK, gin.H{"ok": true, "matched": false, "reason": "reward_not_found"})
		return
	}

	if clawedBack && !duplicate {
		s.recordAuditAsync(tid, actorLabel(claims), "affiliate.reward.clawback", outReward.RewardNo, fmt.Sprintf("order=%s reason=%s", orderNo, reason))
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":              true,
		"matched":         true,
		"clawed_back":     clawedBack,
		"duplicate":       duplicate,
		"already_settled": alreadySettled,
		"reward":          outReward,
	})
}

// ── 5. Program, Promoters, Referrals & Rewards Management ────────────────────

func (s *server) handleGetProgram(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.read", "affiliate.read", "affiliate.write", "affiliate.admin") {
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}
	prog, err := s.ensureProgram(c.Request.Context(), tid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load program failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "program": prog})
}

type updateProgramReq struct {
	Name                  *string `json:"name"`
	Enabled               *bool   `json:"enabled"`
	SignupRewardCoins     *int64  `json:"signup_reward_coins"`
	SignupRewardCoins2    *int64  `json:"signupRewardCoins"`
	SignupRewardDraws     *int    `json:"signup_reward_draws"`
	SignupRewardDraws2    *int    `json:"signupRewardDraws"`
	FirstOrderBonusCoins  *int64  `json:"first_order_bonus_coins"`
	FirstOrderBonusCoins2 *int64  `json:"firstOrderBonusCoins"`
	FirstOrderBonusDraws  *int    `json:"first_order_bonus_draws"`
	FirstOrderBonusDraws2 *int    `json:"firstOrderBonusDraws"`
	OrderCommissionBps    *int    `json:"order_commission_bps"`
	OrderCommissionBps2   *int    `json:"orderCommissionBps"`
	CoinsPerCurrencyUnit  *int64  `json:"coins_per_currency_unit"`
	CoinsPerCurrencyUnit2 *int64  `json:"coinsPerCurrencyUnit"`
	MinOrderMicros        *int64  `json:"min_order_micros"`
	MinOrderMicros2       *int64  `json:"minOrderMicros"`
	CooldownHours         *int    `json:"cooldown_hours"`
	CooldownHours2        *int    `json:"cooldownHours"`
	MaxDailySignupsPerIP  *int    `json:"max_daily_signups_per_ip"`
	MaxDailySignupsPerIP2 *int    `json:"maxDailySignupsPerIp"`
	LotteryCampaignCode   *string `json:"lottery_campaign_code"`
	LotteryCampaignCode2  *string `json:"lotteryCampaignCode"`
	TenantID              int     `json:"tenant_id"`
	TenantID2             int     `json:"tenantId"`
}

func pickPtr[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

func (s *server) handleUpdateProgram(c *gin.Context) {
	var req updateProgramReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	bodyTid := req.TenantID
	if bodyTid <= 0 {
		bodyTid = req.TenantID2
	}
	claims, tid, ok := requireAffiliateAdmin(c, bodyTid)
	if !ok {
		return
	}

	ctx := c.Request.Context()
	prog, err := s.ensureProgram(ctx, tid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "load program failed"})
		return
	}

	updates := map[string]any{"updated_at": time.Now().UTC()}
	if req.Name != nil {
		if nm := strings.TrimSpace(*req.Name); nm != "" {
			updates["name"] = nm
		}
	}
	if req.Enabled != nil {
		updates["enabled"] = *req.Enabled
	}
	if v := pickPtr(req.SignupRewardCoins, req.SignupRewardCoins2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "signup_reward_coins cannot be negative"})
			return
		}
		updates["signup_reward_coins"] = *v
	}
	if v := pickPtr(req.SignupRewardDraws, req.SignupRewardDraws2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "signup_reward_draws cannot be negative"})
			return
		}
		updates["signup_reward_draws"] = *v
	}
	if v := pickPtr(req.FirstOrderBonusCoins, req.FirstOrderBonusCoins2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "first_order_bonus_coins cannot be negative"})
			return
		}
		updates["first_order_bonus_coins"] = *v
	}
	if v := pickPtr(req.FirstOrderBonusDraws, req.FirstOrderBonusDraws2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "first_order_bonus_draws cannot be negative"})
			return
		}
		updates["first_order_bonus_draws"] = *v
	}
	if v := pickPtr(req.OrderCommissionBps, req.OrderCommissionBps2); v != nil {
		if *v < 0 || *v > 10_000 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "order_commission_bps must be between 0 and 10000"})
			return
		}
		updates["order_commission_bps"] = *v
	}
	if v := pickPtr(req.CoinsPerCurrencyUnit, req.CoinsPerCurrencyUnit2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "coins_per_currency_unit cannot be negative"})
			return
		}
		updates["coins_per_currency_unit"] = *v
	}
	if v := pickPtr(req.MinOrderMicros, req.MinOrderMicros2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "min_order_micros cannot be negative"})
			return
		}
		updates["min_order_micros"] = *v
	}
	if v := pickPtr(req.CooldownHours, req.CooldownHours2); v != nil {
		if *v < 0 || *v > 24*90 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cooldown_hours must be between 0 and 2160"})
			return
		}
		updates["cooldown_hours"] = *v
	}
	if v := pickPtr(req.MaxDailySignupsPerIP, req.MaxDailySignupsPerIP2); v != nil {
		if *v < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "max_daily_signups_per_ip cannot be negative"})
			return
		}
		updates["max_daily_signups_per_ip"] = *v
	}
	if v := pickPtr(req.LotteryCampaignCode, req.LotteryCampaignCode2); v != nil {
		updates["lottery_campaign_code"] = strings.TrimSpace(*v)
	}

	tCtx := pform.WithTenantID(ctx, tid)
	if err := s.programs.Updates(tCtx, prog.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "update program failed"})
		return
	}
	updated, err := s.programs.Find(tCtx, prog.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "reload program failed"})
		return
	}

	s.recordAuditAsync(tid, actorLabel(claims), "affiliate.program.update", fmt.Sprintf("tenant:%d", tid), fmt.Sprintf("bps=%d cooldown=%dh ipCap=%d", updated.OrderCommissionBps, updated.CooldownHours, updated.MaxDailySignupsPerIP))
	c.JSON(http.StatusOK, gin.H{"ok": true, "program": updated})
}

func (s *server) handleListPromoters(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.read", "affiliate.read", "affiliate.admin") {
		return
	}
	if claims.TokenType != "service" && claims.TokenType != "app" && claims.Role != "admin" {
		c.JSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}

	status := strings.TrimSpace(c.Query("status"))
	q := strings.TrimSpace(c.Query("q"))
	limit := parseLimit(c.Query("limit"), 50, 200)

	tCtx := pform.WithTenantID(c.Request.Context(), tid)
	items, err := s.promoters.All(tCtx, func(db *gorm.DB) *gorm.DB {
		if status != "" {
			db = db.Where("status = ?", status)
		}
		if q != "" {
			if uid, convErr := strconv.Atoi(q); convErr == nil {
				db = db.Where("user_id = ? OR UPPER(ref_code) = ?", uid, strings.ToUpper(q))
			} else {
				db = db.Where("UPPER(ref_code) LIKE ? OR LOWER(custom_slug) LIKE ?", "%"+strings.ToUpper(q)+"%", "%"+strings.ToLower(q)+"%")
			}
		}
		return db.Order("total_coins_earned DESC, referrals_count DESC, id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list promoters failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "items": items})
}

func (s *server) handleUpdatePromoterStatus(c *gin.Context) {
	claims, tid, ok := requireAffiliateAdmin(c, 0)
	if !ok {
		return
	}
	idVal, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || idVal <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid promoter id"})
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	st := strings.ToLower(strings.TrimSpace(req.Status))
	if st != PromoterStatusActive && st != PromoterStatusSuspended {
		c.JSON(http.StatusBadRequest, gin.H{"error": "status must be active or suspended"})
		return
	}

	tCtx := pform.WithTenantID(c.Request.Context(), tid)
	if err := s.promoters.Updates(tCtx, idVal, map[string]any{"status": st}); err != nil {
		if errors.Is(err, pform.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "promoter not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "update promoter status failed"})
		return
	}
	updated, _ := s.promoters.Find(tCtx, idVal)
	s.recordAuditAsync(tid, actorLabel(claims), "affiliate.promoter.status", fmt.Sprintf("promoter:%d", idVal), "status="+st)
	c.JSON(http.StatusOK, gin.H{"ok": true, "promoter": updated})
}

func (s *server) handleListReferrals(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.read", "affiliate.read", "affiliate.admin") {
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}

	isAdmin := claims.Role == "admin" || claims.TokenType == "service" || claims.TokenType == "app"
	limit := parseLimit(c.Query("limit"), 50, 200)
	fraudFilter := strings.TrimSpace(c.Query("fraud_flagged"))
	promoterFilter := strings.TrimSpace(c.Query("promoter_user_id"))

	tCtx := pform.WithTenantID(c.Request.Context(), tid)
	items, err := s.referrals.All(tCtx, func(db *gorm.DB) *gorm.DB {
		if !isAdmin {
			db = db.Where("promoter_user_id = ?", claims.UserId)
		} else if promoterFilter != "" {
			if uid, cErr := strconv.Atoi(promoterFilter); cErr == nil {
				db = db.Where("promoter_user_id = ?", uid)
			}
		}
		if fraudFilter == "true" {
			db = db.Where("fraud_flagged = ?", true)
		} else if fraudFilter == "false" {
			db = db.Where("fraud_flagged = ?", false)
		}
		return db.Order("id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list referrals failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "items": items})
}

func (s *server) handleListRewards(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if !checkCallerScopes(c, claims, "affiliate.read", "affiliate.read", "affiliate.write", "affiliate.admin") {
		return
	}
	tid, tok := resolveTenantID(c, claims, 0)
	if !tok {
		return
	}

	isAdmin := claims.Role == "admin" || claims.TokenType == "service" || claims.TokenType == "app"
	status := strings.TrimSpace(c.Query("status"))
	triggerType := strings.TrimSpace(c.Query("trigger_type"))
	promoterFilter := strings.TrimSpace(c.Query("promoter_user_id"))
	orderNo := strings.TrimSpace(c.Query("order_no"))
	limit := parseLimit(c.Query("limit"), 50, 200)

	tCtx := pform.WithTenantID(c.Request.Context(), tid)
	items, err := s.rewards.All(tCtx, func(db *gorm.DB) *gorm.DB {
		if !isAdmin {
			db = db.Where("promoter_user_id = ?", claims.UserId)
		} else if promoterFilter != "" {
			if uid, cErr := strconv.Atoi(promoterFilter); cErr == nil {
				db = db.Where("promoter_user_id = ?", uid)
			}
		}
		if status != "" {
			db = db.Where("status = ?", status)
		}
		if triggerType != "" {
			db = db.Where("trigger_type = ?", triggerType)
		}
		if orderNo != "" {
			db = db.Where("order_no = ?", orderNo)
		}
		return db.Order("id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "list rewards failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "items": items})
}

func parseLimit(raw string, defVal, maxVal int) int {
	if raw == "" {
		return defVal
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return defVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}
