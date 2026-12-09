package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errCampaignNotFound   = errors.New("campaign not found")
	errCampaignDisabled   = errors.New("campaign is currently disabled")
	errNoRemainingDraws   = errors.New("no remaining draws today")
	errPrizePoolExhausted = errors.New("prize pool exhausted")
	errInsufficientCoins  = errors.New("insufficient coins balance")
	errBillingUnavailable = errors.New("billing service unavailable")
)

type drawExecutionInput struct {
	TenantID     int
	CampaignCode string
	UserID       string
	Username     string
	PayWithCoins bool
	RequestID    string
}

type drawExecutionResult struct {
	Draw      LotteryDraw
	Remaining RemainingDrawsSummary
}

type grantTicketsInput struct {
	TenantID       int
	CampaignCode   string
	UserID         string
	Tickets        int
	Source         string
	SourceRef      string
	IdempotencyKey string
}

type grantTicketsResult struct {
	Duplicate    bool
	TenantID     int
	CampaignCode string
	UserID       string
	Granted      int
	BonusTickets int
	Grant        LotteryTicketGrant
}

func (s *server) requireBilling() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("LOTTERY_REQUIRE_BILLING")))
	return v == "1" || v == "true" || v == "yes"
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

// runTx wraps pform.Transaction; on PostgreSQL row-level FOR UPDATE runs concurrently across pool connections,
// while on SQLite single-writer transactions are serialized in-process to prevent read-upgrade SQLITE_BUSY contention.
func (s *server) runTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	if pform.IsSQLite(s.db) {
		s.sqliteTxMu.Lock()
		defer s.sqliteTxMu.Unlock()
	}
	maxTries := 1
	if pform.IsSQLite(s.db) {
		maxTries = 6
	}
	var lastErr error
	for i := 0; i < maxTries; i++ {
		lastErr = pform.Transaction(ctx, s.db, fn)
		if lastErr == nil || !isSQLiteBusyErr(lastErr) {
			return lastErr
		}
		time.Sleep(time.Duration(2*(i+1)) * time.Millisecond)
	}
	return lastErr
}

// executeDraw runs the concurrency-safe, anti-oversell lottery draw transaction:
//  1. Consumes daily_free -> bonus_ticket -> coins (charging svc-billing via idempotencyKey="lottery-spend-"+drawNo)
//  2. Weighted crypto/rand prize selection across enabled in-stock prizes with atomic remaining_stock > 0 decrement & race retry
//  3. Fulfills coins (svc-billing topup), extra_draw (atomic bonus_tickets increment + grant log), coupon/item (LTY-XXXX-XXXX claim_code), or empty.
func (s *server) executeDraw(oboCtx context.Context, in drawExecutionInput) (*drawExecutionResult, error) {
	now := s.nowUTC()
	drawNo, err := generateDrawNo(now)
	if err != nil {
		return nil, fmt.Errorf("generate draw_no: %w", err)
	}

	var (
		out            drawExecutionResult
		chargedBilling bool
		chargedAmount  int64
	)

	txErr := s.runTx(oboCtx, func(tx *gorm.DB) error {
		// Reset per-attempt state in case SQLite busy retry re-runs the closure
		chargedBilling = false
		chargedAmount = 0

		var campaign LotteryCampaign
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND code = ?", in.TenantID, in.CampaignCode).
			First(&campaign).Error; err != nil {
			if pform.IsNotFound(err) {
				return errCampaignNotFound
			}
			return err
		}
		if !campaign.Enabled {
			return errCampaignDisabled
		}

		dayKey := campaignDayKey(now, campaign.Timezone)

		// Ensure daily usage record exists for (tenant_id, campaign_code, user_id, day_key), then row-lock it.
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"},
				{Name: "campaign_code"},
				{Name: "user_id"},
				{Name: "day_key"},
			},
			DoNothing: true,
		}).Create(&LotteryDailyUsage{
			TenantID:     in.TenantID,
			CampaignCode: campaign.Code,
			UserID:       in.UserID,
			DayKey:       dayKey,
			FreeUsed:     0,
			PaidUsed:     0,
			UpdatedAt:    now,
		}).Error; err != nil {
			return err
		}

		var usage LotteryDailyUsage
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND campaign_code = ? AND user_id = ? AND day_key = ?",
				in.TenantID, campaign.Code, in.UserID, dayKey).
			First(&usage).Error; err != nil {
			return err
		}

		// Ensure ticket balance record exists for (tenant_id, campaign_code, user_id), then row-lock it.
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"},
				{Name: "campaign_code"},
				{Name: "user_id"},
			},
			DoNothing: true,
		}).Create(&LotteryTicketBalance{
			TenantID:     in.TenantID,
			CampaignCode: campaign.Code,
			UserID:       in.UserID,
			BonusTickets: 0,
			TotalGranted: 0,
			TotalUsed:    0,
			UpdatedAt:    now,
		}).Error; err != nil {
			return err
		}

		var bal LotteryTicketBalance
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND campaign_code = ? AND user_id = ?",
				in.TenantID, campaign.Code, in.UserID).
			First(&bal).Error; err != nil {
			return err
		}

		// Step 1: Determine draw payment source in strict priority order:
		//   1) daily_free_draws
		//   2) bonus_tickets
		//   3) coins (only when pay_with_coins=true, cost_coins_per_draw > 0, paid_used < max_paid_draws_per_day)
		var (
			costSource    string
			coinsSpent    int64
			billingSynced bool
		)

		switch {
		case campaign.DailyFreeDraws > 0 && usage.FreeUsed < campaign.DailyFreeDraws:
			res := tx.Model(&LotteryDailyUsage{}).
				Where("id = ? AND tenant_id = ? AND free_used < ?", usage.ID, in.TenantID, campaign.DailyFreeDraws).
				Updates(map[string]any{
					"free_used":  gorm.Expr("free_used + 1"),
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errNoRemainingDraws
			}
			usage.FreeUsed++
			costSource = CostSourceDailyFree

		case bal.BonusTickets > 0:
			res := tx.Model(&LotteryTicketBalance{}).
				Where("id = ? AND tenant_id = ? AND bonus_tickets > 0", bal.ID, in.TenantID).
				Updates(map[string]any{
					"bonus_tickets": gorm.Expr("bonus_tickets - 1"),
					"total_used":    gorm.Expr("total_used + 1"),
					"updated_at":    now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errNoRemainingDraws
			}
			bal.BonusTickets--
			bal.TotalUsed++
			costSource = CostSourceBonusTicket

		case in.PayWithCoins && campaign.CostCoinsPerDraw > 0 && campaign.MaxPaidDrawsPerDay > 0 && usage.PaidUsed < campaign.MaxPaidDrawsPerDay:
			// Verify at least one prize is available before charging external svc-billing
			var availCount int64
			if err := tx.Model(&LotteryPrize{}).
				Where("tenant_id = ? AND campaign_id = ? AND enabled = ? AND weight > 0 AND (total_stock = -1 OR remaining_stock > 0)",
					in.TenantID, campaign.ID, true).
				Count(&availCount).Error; err != nil {
				return err
			}
			if availCount == 0 {
				return errPrizePoolExhausted
			}

			res := tx.Model(&LotteryDailyUsage{}).
				Where("id = ? AND tenant_id = ? AND paid_used < ?", usage.ID, in.TenantID, campaign.MaxPaidDrawsPerDay).
				Updates(map[string]any{
					"paid_used":  gorm.Expr("paid_used + 1"),
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errNoRemainingDraws
			}
			usage.PaidUsed++

			if s.pfc == nil {
				return errBillingUnavailable
			}
			chargeCtx, cancel := context.WithTimeout(cleanServiceCallContext(oboCtx, in.RequestID), 5*time.Second)
			_, cErr := s.pfc.BillingCharge(chargeCtx, pfclient.LedgerMutationRequest{
				TenantID:       in.TenantID,
				Amount:         campaign.CostCoinsPerDraw,
				Subject:        fmt.Sprintf("lottery.draw campaign=%s user=%s draw=%s", campaign.Code, in.UserID, drawNo),
				IdempotencyKey: "lottery-spend-" + drawNo,
			})
			cancel()
			if cErr != nil {
				if pfclient.IsInsufficientCredits(cErr) {
					return errInsufficientCoins
				}
				return fmt.Errorf("%w: %v", errBillingUnavailable, cErr)
			}
			chargedBilling = true
			chargedAmount = campaign.CostCoinsPerDraw
			costSource = CostSourceCoins
			coinsSpent = campaign.CostCoinsPerDraw
			billingSynced = true

		default:
			return errNoRemainingDraws
		}

		// Step 2: Weighted crypto/rand prize selection with atomic anti-oversell decrement & race retry.
		var chosen *LotteryPrize
		for attempt := 0; attempt < 16; attempt++ {
			var candidates []LotteryPrize
			if err := tx.Where(
				"tenant_id = ? AND campaign_id = ? AND enabled = ? AND weight > 0 AND (total_stock = -1 OR remaining_stock > 0)",
				in.TenantID, campaign.ID, true,
			).Order("sort_order ASC, id ASC").Find(&candidates).Error; err != nil {
				return err
			}
			if len(candidates) == 0 {
				return errPrizePoolExhausted
			}

			picked, pErr := pickWeightedPrize(candidates)
			if pErr != nil {
				return pErr
			}
			if picked.TotalStock == -1 {
				chosen = &picked
				break
			}

			// Capped inventory: atomic conditional decrement WHERE remaining_stock > 0
			res := tx.Model(&LotteryPrize{}).
				Where("id = ? AND tenant_id = ? AND remaining_stock > 0", picked.ID, in.TenantID).
				Updates(map[string]any{
					"remaining_stock": gorm.Expr("remaining_stock - 1"),
					"updated_at":      now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 {
				picked.RemainingStock--
				chosen = &picked
				break
			}
			// RowsAffected == 0: another concurrent draw claimed the last stock; retry among remaining candidates.
		}
		if chosen == nil {
			return errPrizePoolExhausted
		}

		// Step 3: Fulfill reward according to prize_type.
		var (
			coinsWon          int64
			extraDrawsWon     int
			claimCode         string
			fulfillmentStatus = FulfillmentNone
		)

		switch chosen.PrizeType {
		case PrizeTypeCoins:
			coinsWon = chosen.CoinsAmount
			fulfillmentStatus = FulfillmentFulfilled
			if chosen.CoinsAmount > 0 {
				synced, topupErr := s.topupCoinsReward(cleanServiceCallContext(oboCtx, in.RequestID), in.TenantID, in.UserID, campaign.Code, chosen.Code, drawNo, chosen.CoinsAmount)
				if topupErr != nil {
					return topupErr
				}
				billingSynced = synced
			} else {
				billingSynced = true
			}

		case PrizeTypeExtraDraw:
			extraDrawsWon = chosen.ExtraDraws
			if extraDrawsWon <= 0 {
				extraDrawsWon = 1
			}
			fulfillmentStatus = FulfillmentFulfilled
			if err := tx.Model(&LotteryTicketBalance{}).
				Where("id = ? AND tenant_id = ?", bal.ID, in.TenantID).
				Updates(map[string]any{
					"bonus_tickets": gorm.Expr("bonus_tickets + ?", extraDrawsWon),
					"total_granted": gorm.Expr("total_granted + ?", extraDrawsWon),
					"updated_at":    now,
				}).Error; err != nil {
				return err
			}
			bal.BonusTickets += extraDrawsWon
			bal.TotalGranted += extraDrawsWon

			grant := LotteryTicketGrant{
				TenantID:       in.TenantID,
				CampaignCode:   campaign.Code,
				UserID:         in.UserID,
				Delta:          extraDrawsWon,
				Source:         GrantSourcePrizeExtraDraw,
				SourceRef:      drawNo,
				IdempotencyKey: "draw-extra:" + drawNo,
				CreatedAt:      now,
			}
			if err := tx.Create(&grant).Error; err != nil {
				return err
			}

		case PrizeTypeCoupon, PrizeTypeItem:
			cc, ccErr := generateClaimCode()
			if ccErr != nil {
				return fmt.Errorf("generate claim_code: %w", ccErr)
			}
			claimCode = cc
			fulfillmentStatus = FulfillmentPendingClaim

		case PrizeTypeEmpty:
			fulfillmentStatus = FulfillmentNone
		}

		draw := LotteryDraw{
			TenantID:          in.TenantID,
			DrawNo:            drawNo,
			CampaignCode:      campaign.Code,
			UserID:            in.UserID,
			UsernameMasked:    maskUsername(in.Username, in.UserID),
			CostSource:        costSource,
			CoinsSpent:        coinsSpent,
			PrizeID:           chosen.ID,
			PrizeCode:         chosen.Code,
			PrizeName:         chosen.Name,
			PrizeType:         chosen.PrizeType,
			CoinsWon:          coinsWon,
			ExtraDrawsWon:     extraDrawsWon,
			ClaimCode:         claimCode,
			FulfillmentStatus: fulfillmentStatus,
			BillingSynced:     billingSynced,
			CreatedAt:         now,
		}
		if err := tx.Create(&draw).Error; err != nil {
			return err
		}

		out = drawExecutionResult{
			Draw:      draw,
			Remaining: computeRemainingSummary(&campaign, dayKey, usage.FreeUsed, usage.PaidUsed, bal.BonusTickets),
		}
		return nil
	})

	// If external svc-billing was charged but a post-charge DB step rolled back, compensate immediately.
	if txErr != nil && chargedBilling && chargedAmount > 0 && s.pfc != nil {
		compCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_, rErr := s.pfc.BillingRefund(compCtx, pfclient.LedgerMutationRequest{
			TenantID:       in.TenantID,
			Amount:         chargedAmount,
			Subject:        fmt.Sprintf("lottery.draw.rollback campaign=%s user=%s draw=%s", in.CampaignCode, in.UserID, drawNo),
			IdempotencyKey: "lottery-refund-" + drawNo,
		})
		if rErr != nil {
			// Fallback to idempotent BillingTopup if svc-billing requires original charge ref format
			_, rErr2 := s.pfc.BillingTopup(compCtx, pfclient.LedgerMutationRequest{
				TenantID:       in.TenantID,
				Amount:         chargedAmount,
				Subject:        fmt.Sprintf("lottery.draw.compensate campaign=%s user=%s draw=%s", in.CampaignCode, in.UserID, drawNo),
				IdempotencyKey: "lottery-compensate-" + drawNo,
			})
			if rErr2 != nil {
				log.Printf("svc-lottery warning: failed to compensate draw %s (%d coins): %v / %v", drawNo, chargedAmount, rErr, rErr2)
			}
		}
		cancel()
	}

	if txErr != nil {
		return nil, txErr
	}
	return &out, nil
}

func (s *server) topupCoinsReward(oboCtx context.Context, tenantID int, userID, campaignCode, prizeCode, drawNo string, amount int64) (bool, error) {
	if s.pfc == nil {
		if s.requireBilling() {
			return false, errBillingUnavailable
		}
		return false, nil
	}
	topupCtx, cancel := context.WithTimeout(cleanServiceCallContext(oboCtx), 2500*time.Millisecond)
	defer cancel()

	_, err := s.pfc.BillingTopup(topupCtx, pfclient.LedgerMutationRequest{
		TenantID:       tenantID,
		Amount:         amount,
		Subject:        fmt.Sprintf("lottery.win campaign=%s prize=%s user=%s draw=%s", campaignCode, prizeCode, userID, drawNo),
		IdempotencyKey: "lottery-win-" + drawNo,
	})
	if err == nil {
		return true, nil
	}
	if s.requireBilling() {
		return false, fmt.Errorf("%w: %v", errBillingUnavailable, err)
	}
	// Standalone dev/test graceful degradation when svc-billing is unreachable (404/502/network error)
	return false, nil
}

// cleanServiceCallContext strips any user OBO token (X-PF-User-Token) while preserving
// X-Request-Id, Mesh trace headers, and request deadlines so svc-billing resolves tenantId
// consistently from LedgerMutationRequest.TenantID under svc-lottery's service token.
func cleanServiceCallContext(ctx context.Context, reqID ...string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := pfclient.WithUserToken(ctx, "")
	if len(reqID) > 0 && strings.TrimSpace(reqID[0]) != "" {
		clean = pfclient.WithRequestID(clean, reqID[0])
	}
	return clean
}

func pickWeightedPrize(candidates []LotteryPrize) (LotteryPrize, error) {
	var totalWeight int64
	for _, p := range candidates {
		if p.Weight > 0 {
			totalWeight += int64(p.Weight)
		}
	}
	if totalWeight <= 0 {
		return LotteryPrize{}, errPrizePoolExhausted
	}
	nBig, err := rand.Int(rand.Reader, big.NewInt(totalWeight))
	if err != nil {
		return LotteryPrize{}, fmt.Errorf("crypto/rand draw failed: %w", err)
	}
	target := nBig.Int64()
	var cursor int64
	for _, p := range candidates {
		if p.Weight <= 0 {
			continue
		}
		cursor += int64(p.Weight)
		if target < cursor {
			return p, nil
		}
	}
	return candidates[len(candidates)-1], nil
}

// grantTickets executes an idempotent bonus ticket grant scoped by (tenant_id, idempotency_key).
func (s *server) grantTickets(ctx context.Context, in grantTicketsInput) (*grantTicketsResult, error) {
	now := s.nowUTC()
	var out grantTicketsResult

	err := s.runTx(ctx, func(tx *gorm.DB) error {
		// 1. Check idempotency key first before mutating balances
		var existing LotteryTicketGrant
		if err := tx.Where("tenant_id = ? AND idempotency_key = ?", in.TenantID, in.IdempotencyKey).
			First(&existing).Error; err == nil {
			var bal LotteryTicketBalance
			_ = tx.Where("tenant_id = ? AND campaign_code = ? AND user_id = ?",
				in.TenantID, existing.CampaignCode, existing.UserID).
				First(&bal).Error
			out = grantTicketsResult{
				Duplicate:    true,
				TenantID:     in.TenantID,
				CampaignCode: existing.CampaignCode,
				UserID:       existing.UserID,
				Granted:      existing.Delta,
				BonusTickets: bal.BonusTickets,
				Grant:        existing,
			}
			return nil
		} else if !pform.IsNotFound(err) {
			return err
		}

		// 2. Resolve target campaign (defaults to tenant's primary enabled campaign when omitted)
		var campaign LotteryCampaign
		if in.CampaignCode != "" {
			if err := tx.Where("tenant_id = ? AND code = ?", in.TenantID, in.CampaignCode).
				First(&campaign).Error; err != nil {
				if pform.IsNotFound(err) {
					return errCampaignNotFound
				}
				return err
			}
		} else {
			if err := tx.Where("tenant_id = ? AND enabled = ?", in.TenantID, true).
				Order("id ASC").
				First(&campaign).Error; err != nil {
				if pform.IsNotFound(err) {
					return errCampaignNotFound
				}
				return err
			}
		}

		// 3. Insert idempotent grant record
		grant := LotteryTicketGrant{
			TenantID:       in.TenantID,
			CampaignCode:   campaign.Code,
			UserID:         in.UserID,
			Delta:          in.Tickets,
			Source:         in.Source,
			SourceRef:      in.SourceRef,
			IdempotencyKey: in.IdempotencyKey,
			CreatedAt:      now,
		}
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}

		// 4. Upsert & row-lock user ticket balance, then atomically add tickets
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"},
				{Name: "campaign_code"},
				{Name: "user_id"},
			},
			DoNothing: true,
		}).Create(&LotteryTicketBalance{
			TenantID:     in.TenantID,
			CampaignCode: campaign.Code,
			UserID:       in.UserID,
			BonusTickets: 0,
			TotalGranted: 0,
			TotalUsed:    0,
			UpdatedAt:    now,
		}).Error; err != nil {
			return err
		}

		var bal LotteryTicketBalance
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND campaign_code = ? AND user_id = ?",
				in.TenantID, campaign.Code, in.UserID).
			First(&bal).Error; err != nil {
			return err
		}

		if err := tx.Model(&LotteryTicketBalance{}).
			Where("id = ? AND tenant_id = ?", bal.ID, in.TenantID).
			Updates(map[string]any{
				"bonus_tickets": gorm.Expr("bonus_tickets + ?", in.Tickets),
				"total_granted": gorm.Expr("total_granted + ?", in.Tickets),
				"updated_at":    now,
			}).Error; err != nil {
			return err
		}

		out = grantTicketsResult{
			Duplicate:    false,
			TenantID:     in.TenantID,
			CampaignCode: campaign.Code,
			UserID:       in.UserID,
			Granted:      in.Tickets,
			BonusTickets: bal.BonusTickets + in.Tickets,
			Grant:        grant,
		}
		return nil
	})

	// Handle simultaneous duplicate insert race cleanly without returning 500/409
	if pform.IsUniqueViolation(err, "idempotency_key") {
		var existing LotteryTicketGrant
		if qErr := s.db.WithContext(ctx).
			Where("tenant_id = ? AND idempotency_key = ?", in.TenantID, in.IdempotencyKey).
			First(&existing).Error; qErr == nil {
			var bal LotteryTicketBalance
			_ = s.db.WithContext(ctx).
				Where("tenant_id = ? AND campaign_code = ? AND user_id = ?",
					in.TenantID, existing.CampaignCode, existing.UserID).
				First(&bal).Error
			return &grantTicketsResult{
				Duplicate:    true,
				TenantID:     in.TenantID,
				CampaignCode: existing.CampaignCode,
				UserID:       existing.UserID,
				Granted:      existing.Delta,
				BonusTickets: bal.BonusTickets,
				Grant:        existing,
			}, nil
		}
	}

	if err != nil {
		return nil, err
	}
	return &out, nil
}

func computeRemainingSummary(campaign *LotteryCampaign, dayKey string, freeUsed, paidUsed, bonusTickets int) RemainingDrawsSummary {
	if campaign == nil {
		return RemainingDrawsSummary{DayKey: dayKey}
	}
	freeRem := 0
	paidRem := 0
	if campaign.Enabled {
		if campaign.DailyFreeDraws > freeUsed {
			freeRem = campaign.DailyFreeDraws - freeUsed
		}
		if campaign.CostCoinsPerDraw > 0 && campaign.MaxPaidDrawsPerDay > paidUsed {
			paidRem = campaign.MaxPaidDrawsPerDay - paidUsed
		}
	}
	return RemainingDrawsSummary{
		CampaignCode:       campaign.Code,
		DayKey:             dayKey,
		FreeRemaining:      freeRem,
		FreeUsed:           freeUsed,
		DailyFreeDraws:     campaign.DailyFreeDraws,
		BonusTickets:       bonusTickets,
		CostCoinsPerDraw:   campaign.CostCoinsPerDraw,
		PaidRemaining:      paidRem,
		PaidUsed:           paidUsed,
		MaxPaidDrawsPerDay: campaign.MaxPaidDrawsPerDay,
	}
}
