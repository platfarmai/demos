package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

func (s *server) startWorker(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.wakeCh:
				if s.sweepMu.TryLock() {
					s.sweepDueRewardsLocked(ctx, 0, 50)
					s.sweepMu.Unlock()
				}
			case <-ticker.C:
				if s.sweepMu.TryLock() {
					s.sweepDueRewardsLocked(ctx, 0, 50)
					s.sweepMu.Unlock()
				}
			}
		}
	}()
}

func (s *server) wakeWorker() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func isCapabilityNotInstalled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, pfclient.ErrCapabilityUnavailable) {
		return true
	}
	var apiErr *pfclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusNotImplemented
	}
	return false
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 160 {
		return msg[:160]
	}
	return msg
}

func actorLabel(claims *pfauth.Claims) string {
	if claims == nil {
		return "system"
	}
	if claims.Username != "" {
		return claims.Username
	}
	if claims.EffectiveSvc() != "" {
		return "svc:" + claims.EffectiveSvc()
	}
	if claims.UserId > 0 {
		return fmt.Sprintf("user:%d", claims.UserId)
	}
	return "system"
}

func (s *server) recordAuditAsync(tenantID int, actor, action, target, detail string) {
	if !s.gatewayConfigured || s.pfc == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.pfc.AuditRecord(ctx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-affiliate",
			Actor:    actor,
			Action:   action,
			Target:   target,
			Detail:   detail,
		})
	}()
}

// settleRewardByID settles a pending AffiliateReward by crediting coins via svc-billing (BillingTopup,
// idempotency key "aff-coin-<reward_no>") and lottery tickets via svc-lottery (POST /api/lottery/tickets/grant,
// idempotency key "aff-draw-<reward_no>", degrading gracefully if svc-lottery is not installed).
func (s *server) settleRewardByID(ctx context.Context, rewardID int64, allowEarly bool) (*AffiliateReward, error) {
	if _, loaded := s.settling.LoadOrStore(rewardID, struct{}{}); loaded {
		return s.globalRewards.Find(ctx, rewardID)
	}
	defer s.settling.Delete(rewardID)

	rwd, err := s.globalRewards.Find(ctx, rewardID)
	if err != nil {
		return nil, err
	}

	// Allow manual admin re-sync of unsynced downstream calls on an already-settled reward without double-counting totals
	resyncOnly := false
	if rwd.Status == RewardStatusSettled && allowEarly {
		needBilling := rwd.RewardCoins > 0 && !rwd.BillingSynced
		needLottery := rwd.RewardDraws > 0 && !rwd.LotterySynced
		if !needBilling && !needLottery {
			return rwd, nil
		}
		resyncOnly = true
	} else if rwd.Status != RewardStatusPending {
		return rwd, nil
	}

	nowMs := time.Now().UTC().UnixMilli()
	if !allowEarly && rwd.AvailableAt > nowMs {
		return rwd, nil
	}

	tCtx := pform.WithTenantID(ctx, rwd.TenantID)
	promoter, _ := s.promoters.FirstWhere(tCtx, "user_id = ?", rwd.PromoterUserID)
	if !allowEarly && promoter != nil && promoter.Status == PromoterStatusSuspended {
		_ = s.rewards.Updates(tCtx, rwd.ID, map[string]any{"note": "settlement paused: promoter suspended"})
		rwd.Note = "settlement paused: promoter suspended"
		return rwd, errors.New("promoter is suspended")
	}

	program, _ := s.ensureProgram(ctx, rwd.TenantID)
	campaignCode := ""
	if program != nil {
		campaignCode = strings.TrimSpace(program.LotteryCampaignCode)
	}

	billingSynced := rwd.BillingSynced || rwd.RewardCoins <= 0
	lotterySynced := rwd.LotterySynced || rwd.RewardDraws <= 0
	var notes []string

	if s.gatewayConfigured && s.pfc != nil {
		// 1) Credit coins via PlatFarm foundation svc-billing (idempotent on aff-coin-<reward_no>)
		if rwd.RewardCoins > 0 && !rwd.BillingSynced {
			bCtx, bCancel := context.WithTimeout(ctx, 3*time.Second)
			_, bErr := s.pfc.BillingTopup(bCtx, pfclient.LedgerMutationRequest{
				TenantID:       rwd.TenantID,
				Amount:         rwd.RewardCoins,
				Subject:        fmt.Sprintf("affiliate:%s:promoter:%d:reward:%s", rwd.TriggerType, rwd.PromoterUserID, rwd.RewardNo),
				IdempotencyKey: "aff-coin-" + rwd.RewardNo,
			})
			bCancel()
			if bErr == nil {
				billingSynced = true
			} else if isCapabilityNotInstalled(bErr) {
				billingSynced = false
				notes = append(notes, "svc-billing not installed")
			} else {
				failNote := "billing topup failed: " + shortErr(bErr)
				_ = s.rewards.Updates(tCtx, rwd.ID, map[string]any{"note": failNote})
				rwd.Note = failNote
				return rwd, bErr
			}
		}

		// 2) Credit bonus lottery draws via svc-lottery (optional_calls: [svc-lottery:lottery.grant], graceful degradation!)
		if rwd.RewardDraws > 0 && !rwd.LotterySynced {
			lCtx, lCancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			grantPayload := map[string]any{
				"tenant_id":       rwd.TenantID,
				"tenantId":        rwd.TenantID,
				"user_id":         rwd.PromoterUserID,
				"userId":          rwd.PromoterUserID,
				"draws":           rwd.RewardDraws,
				"count":           rwd.RewardDraws,
				"tickets":         rwd.RewardDraws,
				"idempotency_key": "aff-draw-" + rwd.RewardNo,
				"idempotencyKey":  "aff-draw-" + rwd.RewardNo,
				"source":          "affiliate",
				"source_ref":      rwd.RewardNo,
				"reason":          fmt.Sprintf("affiliate:%s:%s", rwd.TriggerType, rwd.RewardNo),
			}
			if campaignCode != "" {
				grantPayload["campaign_code"] = campaignCode
				grantPayload["campaignCode"] = campaignCode
			}
			var grantResp map[string]any
			lErr := s.pfc.DoJSON(
				lCtx,
				http.MethodPost,
				fmt.Sprintf("/api/lottery/tickets/grant?tenantId=%d", rwd.TenantID),
				grantPayload,
				&grantResp,
			)
			lCancel()
			if lErr == nil {
				lotterySynced = true
			} else {
				// Graceful degradation when svc-lottery is not installed or unavailable
				lotterySynced = false
				notes = append(notes, "svc-lottery degraded: "+shortErr(lErr))
			}
		}
	} else {
		billingSynced = rwd.RewardCoins <= 0
		lotterySynced = rwd.RewardDraws <= 0
	}

	finalNote := rwd.Note
	if len(notes) > 0 {
		finalNote = strings.Join(notes, "; ")
	}

	if resyncOnly {
		_ = s.rewards.Updates(tCtx, rwd.ID, map[string]any{
			"billing_synced": billingSynced,
			"lottery_synced": lotterySynced,
			"note":           finalNote,
		})
		return s.globalRewards.Find(ctx, rwd.ID)
	}

	settledAt := time.Now().UTC().UnixMilli()
	txErr := pform.Transaction(ctx, s.db, func(tx *gorm.DB) error {
		res := tx.WithContext(ctx).
			Model(&AffiliateReward{}).
			Where("id = ? AND tenant_id = ? AND status = ?", rwd.ID, rwd.TenantID, RewardStatusPending).
			Updates(map[string]any{
				"status":         RewardStatusSettled,
				"settled_at":     settledAt,
				"billing_synced": billingSynced,
				"lottery_synced": lotterySynced,
				"note":           finalNote,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if rwd.RewardCoins > 0 || rwd.RewardDraws > 0 {
			if uErr := tx.WithContext(ctx).
				Model(&AffiliatePromoter{}).
				Where("tenant_id = ? AND user_id = ?", rwd.TenantID, rwd.PromoterUserID).
				Updates(map[string]any{
					"total_coins_earned": gorm.Expr("total_coins_earned + ?", rwd.RewardCoins),
					"total_draws_earned": gorm.Expr("total_draws_earned + ?", rwd.RewardDraws),
				}).Error; uErr != nil {
				return uErr
			}
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return s.globalRewards.Find(ctx, rwd.ID)
}

type settleSummary struct {
	Processed int               `json:"processed"`
	Settled   int               `json:"settled"`
	Failed    int               `json:"failed"`
	Rewards   []AffiliateReward `json:"rewards"`
}

func (s *server) sweepDueRewards(ctx context.Context, tenantID int, limit int) settleSummary {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	return s.sweepDueRewardsLocked(ctx, tenantID, limit)
}

func (s *server) sweepDueRewardsLocked(ctx context.Context, tenantID int, limit int) settleSummary {

	if limit <= 0 || limit > 200 {
		limit = 50
	}
	nowMs := time.Now().UTC().UnixMilli()

	var due []AffiliateReward
	q := s.db.WithContext(ctx).
		Where("status = ? AND available_at <= ?", RewardStatusPending, nowMs)
	if tenantID > 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if err := q.Order("available_at ASC, id ASC").Limit(limit).Find(&due).Error; err != nil {
		log.Printf("svc-affiliate sweep query error: %v", err)
		return settleSummary{Rewards: []AffiliateReward{}}
	}

	out := settleSummary{
		Processed: len(due),
		Rewards:   make([]AffiliateReward, 0, len(due)),
	}
	for _, item := range due {
		updated, err := s.settleRewardByID(ctx, item.ID, false)
		if err != nil {
			out.Failed++
			if updated != nil {
				out.Rewards = append(out.Rewards, *updated)
			}
			continue
		}
		if updated != nil {
			if updated.Status == RewardStatusSettled {
				out.Settled++
			} else {
				out.Failed++
			}
			out.Rewards = append(out.Rewards, *updated)
		}
	}
	return out
}

// POST /api/affiliate/rewards/settle-due
func (s *server) handleSettleDueRewards(c *gin.Context) {
	var req struct {
		Limit     int `json:"limit"`
		TenantID  int `json:"tenant_id"`
		TenantID2 int `json:"tenantId"`
	}
	if c.Request.ContentLength != 0 {
		_ = c.ShouldBindJSON(&req)
	}
	bodyTid := req.TenantID
	if bodyTid <= 0 {
		bodyTid = req.TenantID2
	}
	claims, tid, ok := requireAffiliateWrite(c, bodyTid)
	if !ok {
		return
	}

	summary := s.sweepDueRewards(c.Request.Context(), tid, req.Limit)
	if summary.Settled > 0 {
		s.recordAuditAsync(tid, actorLabel(claims), "affiliate.rewards.settle_due", fmt.Sprintf("tenant:%d", tid), fmt.Sprintf("settled=%d failed=%d", summary.Settled, summary.Failed))
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"processed": summary.Processed,
		"settled":   summary.Settled,
		"failed":    summary.Failed,
		"rewards":   summary.Rewards,
	})
}

// POST /api/affiliate/rewards/:rewardNo/settle
func (s *server) handleSettleRewardByNo(c *gin.Context) {
	claims, tid, ok := requireAffiliateWrite(c, 0)
	if !ok {
		return
	}
	rewardNo := strings.TrimSpace(c.Param("rewardNo"))
	if rewardNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rewardNo is required"})
		return
	}

	ctx := c.Request.Context()
	tCtx := pform.WithTenantID(ctx, tid)
	rwd, err := s.rewards.FirstWhere(tCtx, "reward_no = ?", rewardNo)
	if err != nil || rwd == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "reward not found"})
		return
	}
	if rwd.Status == RewardStatusClawedBack || rwd.Status == RewardStatusRejectedFraud {
		c.JSON(http.StatusConflict, gin.H{
			"error":  fmt.Sprintf("cannot settle reward in %s state", rwd.Status),
			"reward": rwd,
		})
		return
	}

	settled, sErr := s.settleRewardByID(ctx, rwd.ID, true)
	if sErr != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":  "downstream settlement failed: " + sErr.Error(),
			"reward": settled,
		})
		return
	}
	s.recordAuditAsync(tid, actorLabel(claims), "affiliate.reward.settle", rewardNo, fmt.Sprintf("coins=%d draws=%d", settled.RewardCoins, settled.RewardDraws))
	c.JSON(http.StatusOK, gin.H{"ok": true, "reward": settled})
}
