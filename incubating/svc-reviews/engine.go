package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"gorm.io/gorm"
)

type ingestOutcome struct {
	Processed int          `json:"processed"`
	Created   int          `json:"created"`
	Updated   int          `json:"updated"`
	Matched   int          `json:"matched"`
	Rewarded  int          `json:"rewarded"`
	Items     []ReviewItem `json:"items"`
}

// ingestAndRewardReviews upserts parsed Trustpilot reviews under (unit.TenantID, unit.SiteKey),
// links reference_id (order_no) to review_invitations, updates unit aggregate counts when source=="webhook",
// and executes idempotent coin + lottery draw rewards for eligible verified order reviews.
func (s *server) ingestAndRewardReviews(ctx context.Context, unit *ReviewUnit, reviews []tpParsedReview, source string) (*ingestOutcome, error) {
	if unit == nil {
		return nil, errors.New("nil review unit")
	}
	out := &ingestOutcome{
		Items: make([]ReviewItem, 0, len(reviews)),
	}

	now := time.Now().UTC()
	newStarsAdded := make([]int, 0)

	for _, rv := range reviews {
		if strings.TrimSpace(rv.ExternalReviewID) == "" {
			continue
		}
		out.Processed++

		var matchedInv *ReviewInvitation
		if rv.ReferenceID != "" {
			var inv ReviewInvitation
			err := s.db.WithContext(ctx).
				Where("tenant_id = ? AND site_key = ? AND order_no = ?", unit.TenantID, unit.SiteKey, rv.ReferenceID).
				First(&inv).Error
			if err == nil {
				matchedInv = &inv
			}
		}

		var item ReviewItem
		err := s.db.WithContext(ctx).
			Where("tenant_id = ? AND site_key = ? AND external_review_id = ?", unit.TenantID, unit.SiteKey, rv.ExternalReviewID).
			First(&item).Error

		isNew := errors.Is(err, gorm.ErrRecordNotFound)
		if err != nil && !isNew {
			return nil, err
		}

		verified := rv.IsVerified || matchedInv != nil
		buyerUID := 0
		if matchedInv != nil && matchedInv.BuyerUserID > 0 {
			buyerUID = matchedInv.BuyerUserID
		}

		if isNew {
			item = ReviewItem{
				TenantID:         unit.TenantID,
				UnitID:           unit.ID,
				SiteKey:          unit.SiteKey,
				ExternalReviewID: rv.ExternalReviewID,
				Stars:            clampStars(rv.Stars),
				Title:            scrubEmails(rv.Title, 240),
				Content:          scrubEmails(rv.Content, 4000),
				AuthorName:       scrubEmails(rv.AuthorName, 100),
				Locale:           normalizeLocale(rv.Locale, unit.DefaultLocale),
				ReferenceID:      rv.ReferenceID,
				IsVerified:       verified,
				Curated:          false,
				Visible:          true,
				Source:           source,
				ReviewedAt:       rv.ReviewedAt,
				BuyerUserID:      buyerUID,
				RewardStatus:     RewardStatusNone,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			if cErr := s.db.WithContext(ctx).Create(&item).Error; cErr != nil {
				// Handle concurrent insert race gracefully by reloading existing row
				if rErr := s.db.WithContext(ctx).
					Where("tenant_id = ? AND site_key = ? AND external_review_id = ?", unit.TenantID, unit.SiteKey, rv.ExternalReviewID).
					First(&item).Error; rErr != nil {
					return nil, cErr
				}
			} else {
				out.Created++
				newStarsAdded = append(newStarsAdded, item.Stars)
			}
		} else {
			updates := map[string]any{
				"stars":       clampStars(rv.Stars),
				"title":       scrubEmails(rv.Title, 240),
				"content":     scrubEmails(rv.Content, 4000),
				"author_name": scrubEmails(rv.AuthorName, 100),
				"locale":      normalizeLocale(rv.Locale, unit.DefaultLocale),
				"is_verified": item.IsVerified || verified,
				"updated_at":  now,
			}
			if item.ReferenceID == "" && rv.ReferenceID != "" {
				updates["reference_id"] = rv.ReferenceID
				item.ReferenceID = rv.ReferenceID
			}
			if item.BuyerUserID == 0 && buyerUID > 0 {
				updates["buyer_user_id"] = buyerUID
				item.BuyerUserID = buyerUID
			}
			item.Stars = clampStars(rv.Stars)
			item.Title = scrubEmails(rv.Title, 240)
			item.Content = scrubEmails(rv.Content, 4000)
			item.AuthorName = scrubEmails(rv.AuthorName, 100)
			item.Locale = normalizeLocale(rv.Locale, unit.DefaultLocale)
			item.IsVerified = item.IsVerified || verified
			if uErr := s.db.WithContext(ctx).Model(&ReviewItem{}).
				Where("id = ? AND tenant_id = ?", item.ID, unit.TenantID).
				Updates(updates).Error; uErr != nil {
				return nil, uErr
			}
			out.Updated++
		}

		if matchedInv != nil {
			out.Matched++
			if !matchedInv.ReviewMatched || matchedInv.MatchedReviewID != item.ExternalReviewID {
				_ = s.db.WithContext(ctx).Model(&ReviewInvitation{}).
					Where("id = ? AND tenant_id = ?", matchedInv.ID, unit.TenantID).
					Updates(map[string]any{
						"review_matched":    true,
						"matched_review_id": item.ExternalReviewID,
						"updated_at":        now,
					}).Error
			}
		}

		// Evaluate & execute idempotent Verified Review Reward Engine
		rewardedNow, _ := s.evaluateAndGrantReward(ctx, unit, &item, matchedInv)
		if rewardedNow {
			out.Rewarded++
		}
		out.Items = append(out.Items, item)
	}

	// Keep cached storefront metrics fresh immediately after webhook/manual ingestion
	if source == "webhook" && len(newStarsAdded) > 0 {
		s.refreshUnitAggregateFromWebhook(ctx, unit, newStarsAdded)
	}

	return out, nil
}

func (s *server) refreshUnitAggregateFromWebhook(ctx context.Context, unit *ReviewUnit, addedStars []int) {
	if unit == nil || len(addedStars) == 0 {
		return
	}
	prevTotal := unit.TotalReviews
	prevWeighted := unit.TrustScore * float64(prevTotal)
	for _, st := range addedStars {
		switch clampStars(st) {
		case 1:
			unit.Dist1++
		case 2:
			unit.Dist2++
		case 3:
			unit.Dist3++
		case 4:
			unit.Dist4++
		case 5:
			unit.Dist5++
		}
		unit.TotalReviews++
		prevWeighted += float64(clampStars(st))
	}
	if unit.TotalReviews > 0 {
		unit.TrustScore = roundScore1(prevWeighted / float64(unit.TotalReviews))
		unit.Stars = starsFromTrustScore(unit.TrustScore)
	}
	now := time.Now().UTC()
	_ = s.db.WithContext(ctx).Model(&ReviewUnit{}).
		Where("id = ? AND tenant_id = ?", unit.ID, unit.TenantID).
		Updates(map[string]any{
			"trust_score":   unit.TrustScore,
			"stars":         unit.Stars,
			"total_reviews": unit.TotalReviews,
			"dist_1":        unit.Dist1,
			"dist_2":        unit.Dist2,
			"dist_3":        unit.Dist3,
			"dist_4":        unit.Dist4,
			"dist_5":        unit.Dist5,
			"updated_at":    now,
		}).Error
}

func (s *server) computeLocalDistribution(ctx context.Context, tenantID int, siteKey string) (d1, d2, d3, d4, d5 int64) {
	type starRow struct {
		Stars int
		Cnt   int64
	}
	var rows []starRow
	_ = s.db.WithContext(ctx).Model(&ReviewItem{}).
		Select("stars, COUNT(1) AS cnt").
		Where("tenant_id = ? AND site_key = ? AND visible = ?", tenantID, siteKey, true).
		Group("stars").
		Scan(&rows).Error
	for _, r := range rows {
		switch r.Stars {
		case 1:
			d1 = r.Cnt
		case 2:
			d2 = r.Cnt
		case 3:
			d3 = r.Cnt
		case 4:
			d4 = r.Cnt
		case 5:
			d5 = r.Cnt
		}
	}
	return
}

// evaluateAndGrantReward grants fixed coins (svc-billing BillingTopup) and/or lottery draw tickets
// (svc-lottery POST /api/lottery/tickets/grant) idempotently when an order-matched verified review qualifies.
func (s *server) evaluateAndGrantReward(ctx context.Context, unit *ReviewUnit, item *ReviewItem, matchedInv *ReviewInvitation) (bool, error) {
	if unit == nil || item == nil {
		return false, nil
	}
	if item.RewardStatus == RewardStatusRewarded {
		return false, nil
	}
	if !unit.Enabled || !unit.RewardEnabled {
		return false, nil
	}
	if unit.RewardCoins <= 0 && unit.RewardDraws <= 0 {
		return false, nil
	}
	minStars := unit.RewardMinStars
	if minStars < 1 || minStars > 5 {
		minStars = 1
	}
	if item.Stars < minStars {
		return false, nil
	}

	// Must match a genuine order invitation (either passed in or looked up by reference_id == order_no)
	if matchedInv == nil && strings.TrimSpace(item.ReferenceID) != "" {
		var inv ReviewInvitation
		if err := s.db.WithContext(ctx).
			Where("tenant_id = ? AND site_key = ? AND order_no = ?", unit.TenantID, unit.SiteKey, item.ReferenceID).
			First(&inv).Error; err == nil {
			matchedInv = &inv
		}
	}
	if matchedInv == nil || !item.IsVerified {
		return false, nil
	}
	if s.pfc == nil {
		return false, nil
	}

	// Atomic compare-and-set transition ("none"|"pending" -> "claiming") prevents concurrent double-dispatch
	// across simultaneous webhook + API sync or multi-replica workers.
	cas := s.db.WithContext(ctx).Model(&ReviewItem{}).
		Where("id = ? AND tenant_id = ? AND reward_status IN ?", item.ID, unit.TenantID, []string{RewardStatusNone, RewardStatusPending}).
		Updates(map[string]any{
			"reward_status": RewardStatusClaiming,
			"updated_at":    time.Now().UTC(),
		})
	if cas.Error != nil || cas.RowsAffected == 0 {
		_ = s.db.WithContext(ctx).Where("id = ? AND tenant_id = ?", item.ID, unit.TenantID).First(item).Error
		return false, cas.Error
	}

	// Reload fresh state after acquiring CAS claim
	if err := s.db.WithContext(ctx).Where("id = ? AND tenant_id = ?", item.ID, unit.TenantID).First(item).Error; err != nil {
		return false, err
	}
	if item.BuyerUserID == 0 && matchedInv.BuyerUserID > 0 {
		item.BuyerUserID = matchedInv.BuyerUserID
	}
	if item.BuyerUserID <= 0 {
		now := time.Now().UTC()
		const guestNote = "guest review (no buyer_user_id)"
		_ = s.db.WithContext(ctx).Model(&ReviewItem{}).
			Where("id = ? AND tenant_id = ?", item.ID, unit.TenantID).
			Updates(map[string]any{
				"reward_status": RewardStatusPending,
				"reward_note":   guestNote,
				"updated_at":    now,
			}).Error
		item.RewardStatus = RewardStatusPending
		item.RewardNote = guestNote
		return false, nil
	}

	coinDone := item.CoinRewarded
	drawDone := item.DrawRewarded
	rewardedCoins := item.RewardedCoins
	rewardedDraws := item.RewardedDraws
	var notes []string

	// 1. Grant fixed coins via svc-billing (idempotency key: tr-coin-<siteKey>-<extID>)
	if unit.RewardCoins > 0 && !coinDone {
		coinIdemKey := fmt.Sprintf("tr-coin-%s-%s", unit.SiteKey, item.ExternalReviewID)
		subj := fmt.Sprintf("Trustpilot review reward (%s/%s, order %s, user %d)",
			unit.SiteKey, item.ExternalReviewID, matchedInv.OrderNo, item.BuyerUserID)
		bctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, bErr := s.pfc.BillingTopup(bctx, pfclient.LedgerMutationRequest{
			TenantID:       unit.TenantID,
			Amount:         unit.RewardCoins,
			Subject:        subj,
			IdempotencyKey: coinIdemKey,
		})
		cancel()
		if bErr != nil {
			notes = append(notes, "billing: "+clipStr(bErr.Error(), 120))
		} else {
			coinDone = true
			rewardedCoins = unit.RewardCoins
			notes = append(notes, fmt.Sprintf("coins:+%d", unit.RewardCoins))
		}
	}

	// 2. Grant lottery draw tickets via svc-lottery (POST /api/lottery/tickets/grant, idempotency key: tr-draw-<siteKey>-<extID>)
	if unit.RewardDraws > 0 && !drawDone {
		drawIdemKey := fmt.Sprintf("tr-draw-%s-%s", unit.SiteKey, item.ExternalReviewID)
		campaign := strings.TrimSpace(unit.LotteryCampaignCode)
		lotteryReq := map[string]any{
			"tenantId":           unit.TenantID,
			"tenant_id":          unit.TenantID,
			"userId":             item.BuyerUserID,
			"user_id":            item.BuyerUserID,
			"siteKey":            unit.SiteKey,
			"site_key":           unit.SiteKey,
			"count":              unit.RewardDraws,
			"tickets":            unit.RewardDraws,
			"draws":              unit.RewardDraws,
			"orderNo":            matchedInv.OrderNo,
			"order_no":           matchedInv.OrderNo,
			"externalReviewId":   item.ExternalReviewID,
			"external_review_id": item.ExternalReviewID,
			"source":             "reviews",
			"source_ref":         item.ExternalReviewID,
			"sourceRef":          item.ExternalReviewID,
			"reason":             fmt.Sprintf("Trustpilot verified review %s (order %s)", item.ExternalReviewID, matchedInv.OrderNo),
			"idempotencyKey":     drawIdemKey,
			"idempotency_key":    drawIdemKey,
		}
		if campaign != "" {
			lotteryReq["campaignCode"] = campaign
			lotteryReq["campaign_code"] = campaign
		}
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var lotteryResp map[string]any
		lErr := s.pfc.DoJSON(lctx, http.MethodPost, "/api/lottery/tickets/grant", lotteryReq, &lotteryResp)
		cancel()
		if lErr != nil {
			notes = append(notes, "lottery: "+clipStr(lErr.Error(), 120))
		} else {
			drawDone = true
			rewardedDraws = unit.RewardDraws
			if campaign != "" {
				notes = append(notes, fmt.Sprintf("draws:+%d(%s)", unit.RewardDraws, campaign))
			} else {
				notes = append(notes, fmt.Sprintf("draws:+%d", unit.RewardDraws))
			}
		}
	}

	allConfiguredDone := (!(unit.RewardCoins > 0) || coinDone) && (!(unit.RewardDraws > 0) || drawDone)
	now := time.Now().UTC()
	finalStatus := RewardStatusPending
	var rewardedAt *time.Time
	if allConfiguredDone {
		finalStatus = RewardStatusRewarded
		rewardedAt = &now
	}

	noteStr := clipStr(strings.Join(notes, "; "), 240)
	updates := map[string]any{
		"buyer_user_id":  item.BuyerUserID,
		"reward_status":  finalStatus,
		"coin_rewarded":  coinDone,
		"draw_rewarded":  drawDone,
		"rewarded_coins": rewardedCoins,
		"rewarded_draws": rewardedDraws,
		"reward_note":    noteStr,
		"rewarded_at":    rewardedAt,
		"updated_at":     now,
	}
	_ = s.db.WithContext(ctx).Model(&ReviewItem{}).
		Where("id = ? AND tenant_id = ?", item.ID, unit.TenantID).
		Updates(updates).Error

	item.RewardStatus = finalStatus
	item.CoinRewarded = coinDone
	item.DrawRewarded = drawDone
	item.RewardedCoins = rewardedCoins
	item.RewardedDraws = rewardedDraws
	item.RewardNote = noteStr
	item.RewardedAt = rewardedAt
	return finalStatus == RewardStatusRewarded, nil
}

// ── Storefront Widget & Schema.org AggregateRating JSON-LD Builder ───────────

func (s *server) buildWidgetResponse(ctx context.Context, unit *ReviewUnit, locale string, strictLocale bool, limit int) (*WidgetResponse, []byte, string, error) {
	if unit == nil {
		return nil, nil, "", errors.New("nil review unit")
	}
	unit.Hydrate()
	if limit <= 0 {
		limit = 12
	} else if limit > 50 {
		limit = 50
	}

	locFilter := strings.ToLower(strings.TrimSpace(locale))
	baseLang := locFilter
	if dash := strings.IndexByte(baseLang, '-'); dash > 0 {
		baseLang = baseLang[:dash]
	}
	if under := strings.IndexByte(baseLang, '_'); under > 0 {
		baseLang = baseLang[:under]
	}

	var dbItems []ReviewItem
	q := s.db.WithContext(ctx).Model(&ReviewItem{}).
		Where("tenant_id = ? AND site_key = ? AND visible = ?", unit.TenantID, unit.SiteKey, true)
	if baseLang != "" {
		if err := q.Where("(LOWER(locale) = ? OR LOWER(locale) LIKE ?)", baseLang, baseLang+"%").
			Order("curated DESC, is_verified DESC, reviewed_at DESC, id DESC").
			Limit(limit).
			Find(&dbItems).Error; err != nil {
			return nil, nil, "", err
		}
		if len(dbItems) == 0 && !strictLocale {
			_ = s.db.WithContext(ctx).Model(&ReviewItem{}).
				Where("tenant_id = ? AND site_key = ? AND visible = ?", unit.TenantID, unit.SiteKey, true).
				Order("curated DESC, is_verified DESC, reviewed_at DESC, id DESC").
				Limit(limit).
				Find(&dbItems).Error
		}
	} else {
		if err := q.Order("curated DESC, is_verified DESC, reviewed_at DESC, id DESC").
			Limit(limit).
			Find(&dbItems).Error; err != nil {
			return nil, nil, "", err
		}
	}

	widgetReviews := make([]WidgetReviewItem, 0, len(dbItems))
	schemaReviews := make([]map[string]any, 0, min(len(dbItems), 5))
	for i, it := range dbItems {
		widgetReviews = append(widgetReviews, WidgetReviewItem{
			ID:         it.ExternalReviewID,
			Stars:      it.Stars,
			Title:      it.Title,
			Content:    it.Content,
			AuthorName: it.AuthorName,
			Locale:     it.Locale,
			IsVerified: it.IsVerified,
			Curated:    it.Curated,
			ReviewedAt: it.ReviewedAt,
		})
		if i < 5 {
			sr := map[string]any{
				"@type": "Review",
				"author": map[string]any{
					"@type": "Person",
					"name":  it.AuthorName,
				},
				"datePublished": it.ReviewedAt.UTC().Format("2006-01-02"),
				"reviewBody":    it.Content,
				"reviewRating": map[string]any{
					"@type":       "Rating",
					"ratingValue": strconv.Itoa(it.Stars),
					"bestRating":  "5",
					"worstRating": "1",
				},
			}
			if it.Title != "" {
				sr["headline"] = it.Title
			}
			schemaReviews = append(schemaReviews, sr)
		}
	}

	effLocale := locFilter
	if effLocale == "" {
		effLocale = unit.DefaultLocale
	}
	reviewLink := unit.ReviewLink()
	evalLink := unit.EvaluateLink("")

	jsonLD := map[string]any{
		"@context": "https://schema.org",
		"@type":    "Organization",
		"name":     unit.Name,
		"url":      "https://" + unit.Domain,
		"sameAs":   []string{reviewLink},
	}
	if unit.TotalReviews > 0 && unit.TrustScore > 0 {
		jsonLD["aggregateRating"] = map[string]any{
			"@type":       "AggregateRating",
			"ratingValue": strconv.FormatFloat(unit.TrustScore, 'f', 1, 64),
			"bestRating":  "5",
			"worstRating": "1",
			"ratingCount": unit.TotalReviews,
			"reviewCount": unit.TotalReviews,
		}
	}
	if len(schemaReviews) > 0 {
		jsonLD["review"] = schemaReviews
	}

	ldBytes, _ := json.Marshal(jsonLD)
	safeLD := strings.ReplaceAll(string(ldBytes), "</", `<\/`)
	ldScript := `<script type="application/ld+json">` + safeLD + `</script>`

	resp := &WidgetResponse{
		SiteKey:      unit.SiteKey,
		SiteName:     unit.Name,
		Domain:       unit.Domain,
		Locale:       effLocale,
		TrustScore:   unit.TrustScore,
		Stars:        unit.Stars,
		RatingLabel:  ratingLabelFromScore(unit.TrustScore, unit.TotalReviews),
		TotalReviews: unit.TotalReviews,
		Distribution: map[string]int64{
			"1": unit.Dist1,
			"2": unit.Dist2,
			"3": unit.Dist3,
			"4": unit.Dist4,
			"5": unit.Dist5,
		},
		ReviewLink:   reviewLink,
		ReviewURL:    reviewLink,
		EvaluateURL:  evalLink,
		Reviews:      widgetReviews,
		JSONLD:       jsonLD,
		JSONLDScript: ldScript,
		LastSyncedAt: unit.LastSyncedAt,
	}

	bodyBytes, err := json.Marshal(resp)
	if err != nil {
		return nil, nil, "", err
	}
	etag := fmt.Sprintf(`"sha256-%s"`, sha256HexBytes(bodyBytes)[:32])
	return resp, bodyBytes, etag, nil
}
