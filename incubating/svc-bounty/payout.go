package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// PayoutOutcome summarizes newly unlocked milestone payouts and downstream sync results.
type PayoutOutcome struct {
	NewPayouts       []BountyTierPayout `json:"new_payouts"`
	AllPayouts       []BountyTierPayout `json:"all_payouts"`
	DeltaCoins       int64              `json:"delta_coins"`
	DeltaDraws       int                `json:"delta_draws"`
	TotalCoins       int64              `json:"total_coins_awarded"`
	TotalDraws       int                `json:"total_draws_awarded"`
	DownstreamErrors []string           `json:"downstream_warnings,omitempty"`
}

// evaluateAndDisburseSubmission atomically evaluates all qualifying tiers for an approved submission,
// inserts any newly reached tiers into bounty_tier_payouts (protected by UNIQUE(tenant_id, submission_id, tier_id)),
// updates total_coins_awarded & total_draws_awarded, and then idempotently disburses fixed coins via
// svc-billing (BillingTopup, idempotency key bounty-coin-<subNo>-<tierID>) and lottery tickets via
// svc-lottery (POST /api/lottery/tickets/grant, idempotency key bounty-draw-<subNo>-<tierID>).
func (s *server) evaluateAndDisburseSubmission(
	oboCtx context.Context,
	tenantID int,
	camp *BountyCampaign,
	subID int64,
	applyUpdate func(locked *BountySubmission),
) (*BountySubmission, *PayoutOutcome, error) {
	hydrateCampaign(camp)

	var (
		updatedSub BountySubmission
		newRows    []BountyTierPayout
		deltaCoins int64
		deltaDraws int
	)

	// Phase 1: Atomic DB lock, metric/status update, and differential tier claim
	err := pform.Transaction(oboCtx, s.db, func(tx *gorm.DB) error {
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND id = ?", tenantID, subID).
			First(&updatedSub).Error; err != nil {
			return err
		}

		if applyUpdate != nil {
			applyUpdate(&updatedSub)
		}
		now := time.Now().UTC()
		updatedSub.UpdatedAt = now

		var existing []BountyTierPayout
		if err := tx.Where("tenant_id = ? AND submission_id = ?", tenantID, updatedSub.ID).
			Order("id ASC").
			Find(&existing).Error; err != nil {
			return err
		}
		paidTiers := make(map[string]bool, len(existing))
		totalCoins := int64(0)
		totalDraws := 0
		for _, p := range existing {
			paidTiers[p.TierID] = true
			totalCoins += p.RewardCoins
			totalDraws += p.RewardDraws
		}

		if updatedSub.Status == "approved" {
			for _, tier := range camp.Tiers {
				if paidTiers[tier.TierID] {
					continue
				}
				if updatedSub.ViewsCount >= tier.MinViews &&
					updatedSub.LikesCount >= tier.MinLikes &&
					updatedSub.SharesCount >= tier.MinShares {
					payout := BountyTierPayout{
						TenantID:      tenantID,
						SubmissionID:  updatedSub.ID,
						TierID:        tier.TierID,
						UserID:        updatedSub.UserID,
						RewardCoins:   tier.RewardCoins,
						RewardDraws:   tier.RewardDraws,
						BillingSynced: tier.RewardCoins <= 0,
						LotterySynced: tier.RewardDraws <= 0,
						CreatedAt:     now,
					}
					if cErr := tx.Create(&payout).Error; cErr != nil {
						if pform.IsUniqueViolation(cErr) {
							paidTiers[tier.TierID] = true
							continue
						}
						return cErr
					}
					paidTiers[tier.TierID] = true
					newRows = append(newRows, payout)
					deltaCoins += tier.RewardCoins
					deltaDraws += tier.RewardDraws
					totalCoins += tier.RewardCoins
					totalDraws += tier.RewardDraws
				}
			}
		}

		updatedSub.TotalCoinsAwarded = totalCoins
		updatedSub.TotalDrawsAwarded = totalDraws

		return tx.Model(&BountySubmission{}).
			Where("tenant_id = ? AND id = ?", tenantID, updatedSub.ID).
			Updates(map[string]any{
				"video_title":         updatedSub.VideoTitle,
				"video_description":   updatedSub.VideoDescription,
				"author_handle":       updatedSub.AuthorHandle,
				"proof_file_id":       updatedSub.ProofFileID,
				"tag_verified":        updatedSub.TagVerified,
				"views_count":         updatedSub.ViewsCount,
				"likes_count":         updatedSub.LikesCount,
				"shares_count":        updatedSub.SharesCount,
				"metrics_source":      updatedSub.MetricsSource,
				"inspect_note":        updatedSub.InspectNote,
				"status":              updatedSub.Status,
				"reject_reason":       updatedSub.RejectReason,
				"total_coins_awarded": updatedSub.TotalCoinsAwarded,
				"total_draws_awarded": updatedSub.TotalDrawsAwarded,
				"last_checked_at":     updatedSub.LastCheckedAt,
				"updated_at":          updatedSub.UpdatedAt,
			}).Error
	})
	if err != nil {
		return nil, nil, err
	}

	// Phase 2: Downstream idempotent disbursement outside DB lock (syncs newly earned + any previously unsynced rows)
	warnings := s.syncPendingTierPayouts(oboCtx, tenantID, camp, &updatedSub)

	var allPayouts []BountyTierPayout
	_ = s.db.WithContext(oboCtx).
		Where("tenant_id = ? AND submission_id = ?", tenantID, updatedSub.ID).
		Order("id ASC").
		Find(&allPayouts).Error
	updatedSub.Payouts = allPayouts

	// Refresh newRows sync flags from allPayouts
	if len(newRows) > 0 {
		byID := make(map[int64]BountyTierPayout, len(allPayouts))
		for _, p := range allPayouts {
			byID[p.ID] = p
		}
		for i := range newRows {
			if refreshed, ok := byID[newRows[i].ID]; ok {
				newRows[i] = refreshed
			}
		}
	} else {
		newRows = []BountyTierPayout{}
	}

	// Optional creator inbox notification when new milestones unlock
	if (deltaCoins > 0 || deltaDraws > 0) && s.pfc != nil {
		go func(tid, uid int, subNo, campTitle string, coins int64, draws int) {
			nCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.pfc.NotifySend(nCtx, pfclient.NotifyRequest{
				TenantID: tid,
				Channel:  "inbox",
				To:       fmt.Sprintf("user:%d", uid),
				Subject:  fmt.Sprintf("视频宣发悬赏达标发奖：%s", campTitle),
				Body:     fmt.Sprintf("您的投稿 %s 解锁新互动梯度，已发放 +%d 金币、+%d 抽奖次数！", subNo, coins, draws),
			})
		}(tenantID, updatedSub.UserID, updatedSub.SubNo, camp.Title, deltaCoins, deltaDraws)
	}

	return &updatedSub, &PayoutOutcome{
		NewPayouts:       newRows,
		AllPayouts:       allPayouts,
		DeltaCoins:       deltaCoins,
		DeltaDraws:       deltaDraws,
		TotalCoins:       updatedSub.TotalCoinsAwarded,
		TotalDraws:       updatedSub.TotalDrawsAwarded,
		DownstreamErrors: warnings,
	}, nil
}

func (s *server) syncPendingTierPayouts(oboCtx context.Context, tenantID int, camp *BountyCampaign, sub *BountySubmission) []string {
	var pending []BountyTierPayout
	if err := s.db.WithContext(oboCtx).
		Where("tenant_id = ? AND submission_id = ? AND (billing_synced = ? OR lottery_synced = ?)",
			tenantID, sub.ID, false, false).
		Order("id ASC").
		Find(&pending).Error; err != nil || len(pending) == 0 {
		return nil
	}

	// NOTE: Downstream coin topups and lottery ticket grants are system-authorized payouts
	// triggered after review/auto-verification. Use a clean non-OBO context (preserving Request-Id
	// and Mesh trace headers, without forwarding the end-user token as X-PF-User-Token because
	// end-users do not hold billing:topup or lottery.grant admin roles).
	sysCtx := context.Background()
	if oboCtx != nil {
		sysCtx = cleanServiceCallContext(oboCtx)
	}

	var warnings []string
	for _, p := range pending {
		billingSynced := p.BillingSynced || p.RewardCoins <= 0
		lotterySynced := p.LotterySynced || p.RewardDraws <= 0
		var notes []string

		// 1. Fixed Coins via svc-billing (BillingTopup, idempotency key: bounty-coin-<subNo>-<tierID>)
		if !billingSynced {
			if s.pfc == nil {
				notes = append(notes, "svc-billing client not configured")
			} else {
				bCtx, cancel := context.WithTimeout(sysCtx, 3*time.Second)
				coinIdempKey := fmt.Sprintf("bounty-coin-%s-%s", sub.SubNo, p.TierID)
				_, bErr := s.pfc.BillingTopup(bCtx, pfclient.LedgerMutationRequest{
					TenantID:       tenantID,
					Amount:         p.RewardCoins,
					Subject:        fmt.Sprintf("bounty:%s:%s:%s:user:%d", camp.Code, sub.SubNo, p.TierID, sub.UserID),
					IdempotencyKey: coinIdempKey,
				})
				cancel()
				if bErr == nil {
					billingSynced = true
				} else {
					msg := fmt.Sprintf("tier %s billing topup deferred: %v", p.TierID, bErr)
					notes = append(notes, msg)
					warnings = append(warnings, msg)
				}
			}
		}

		// 2. Lottery Draw Tickets via svc-lottery (POST /api/lottery/tickets/grant, idempotency key: bounty-draw-<subNo>-<tierID>)
		if !lotterySynced {
			if s.pfc == nil {
				notes = append(notes, "svc-lottery client not configured")
			} else {
				lCtx, cancel := context.WithTimeout(sysCtx, 3*time.Second)
				drawIdempKey := fmt.Sprintf("bounty-draw-%s-%s", sub.SubNo, p.TierID)
				wheelCode := strings.TrimSpace(camp.LotteryCampaignCode)
				grantReq := map[string]any{
					"tenant_id":       tenantID,
					"tenantId":        tenantID,
					"user_id":         sub.UserID,
					"userId":          sub.UserID,
					"username":        sub.Username,
					"draws":           p.RewardDraws,
					"count":           p.RewardDraws,
					"tickets":         p.RewardDraws,
					"source":          "bounty",
					"source_ref":      sub.SubNo,
					"sourceRef":       sub.SubNo,
					"reason":          fmt.Sprintf("bounty:%s:%s:%s", camp.Code, sub.SubNo, p.TierID),
					"ref_no":          sub.SubNo,
					"idempotency_key": drawIdempKey,
					"idempotencyKey":  drawIdempKey,
				}
				if wheelCode != "" {
					grantReq["campaign_code"] = wheelCode
					grantReq["campaignCode"] = wheelCode
				}
				var grantOut map[string]any
				lErr := s.pfc.DoJSON(lCtx, http.MethodPost, "/api/lottery/tickets/grant", grantReq, &grantOut)
				cancel()
				if lErr == nil {
					lotterySynced = true
				} else {
					msg := fmt.Sprintf("tier %s lottery ticket grant deferred: %v", p.TierID, lErr)
					notes = append(notes, msg)
					warnings = append(warnings, msg)
				}
			}
		}

		syncNote := clipRunes(strings.Join(notes, "; "), 400)
		_ = s.db.WithContext(sysCtx).
			Model(&BountyTierPayout{}).
			Where("tenant_id = ? AND id = ?", tenantID, p.ID).
			Updates(map[string]any{
				"billing_synced": billingSynced,
				"lottery_synced": lotterySynced,
				"sync_note":      syncNote,
			}).Error
	}

	return warnings
}

func cleanServiceCallContext(_ context.Context) context.Context {
	// Return a fresh context detached from client disconnect / user OBO token
	// so service-to-service payouts execute under svc-bounty's service token.
	return context.Background()
}
