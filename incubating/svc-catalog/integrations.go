package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// ── Errors for Reservation & Checkout ───────────────────────────────

var (
	errInsufficientStock = errors.New("insufficient stock for requested amount")
	errQuoteReplayed     = errors.New("quote has already been redeemed")
	errReservationState  = errors.New("reservation is not in reserved state")
	errVariantNotFound   = errors.New("variant not found")
	errTenantForbidden   = errors.New("quote tenant does not match authenticated tenant")
	errReservationNotFound = errors.New("reservation not found")
	errPayAmountMismatch   = errors.New("payment amount does not match reservation totalCents")
)

// ── Atomic Stock Reservation, Release, Commit & Pay Handoff ─────────

type ReserveRequest struct {
	QuoteToken string `json:"quoteToken"`
	Checkout   bool   `json:"checkout"`
	Channel    string `json:"channel"`
	Subject    string `json:"subject"`
	NotifyURL  string `json:"notifyUrl"`
	HoldSecs   int    `json:"holdSeconds"`
}

type ReserveResult struct {
	Reservation *CatalogReservation          `json:"reservation"`
	Claims      *QuoteClaims                 `json:"claims"`
	Payment     *pfclient.PayCreateOrderResult `json:"payment,omitempty"`
}

func reserveAndMaybeCheckout(
	ctx context.Context,
	db *gorm.DB,
	pfc *pfclient.Client,
	cfgProv *CatalogConfigProvider,
	req ReserveRequest,
	expectedTenantID int,
) (*ReserveResult, int, error) {
	signer, _, err := cfgProv.Signer(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	claims, err := signer.verify(strings.TrimSpace(req.QuoteToken))
	if err != nil {
		if errors.Is(err, errQuoteExpired) {
			return nil, http.StatusGone, err
		}
		return nil, http.StatusBadRequest, err
	}
	if expectedTenantID > 0 && claims.TenantID != expectedTenantID {
		return nil, http.StatusForbidden, errTenantForbidden
	}

	now := cfgProv.now().UTC()
	holdSecs := req.HoldSecs
	if holdSecs <= 0 {
		holdSecs = 900 // default 15 minutes stock hold
	}
	if holdSecs < 60 {
		holdSecs = 60
	}
	if holdSecs > 86400 {
		holdSecs = 86400
	}
	expiresAt := now.Add(time.Duration(holdSecs) * time.Second)
	if quoteExp := time.Unix(claims.ExpiresAt, 0).UTC(); quoteExp.After(expiresAt) {
		expiresAt = quoteExp
	}

	tctx := pform.WithTenantID(ctx, claims.TenantID)
	var reservation CatalogReservation

	txErr := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		// 1. Atomic oversell-safe stock decrement
		res := tx.Model(&CatalogVariant{}).
			Where("id = ? AND tenant_id = ? AND product_id = ? AND status = ? AND available >= ?",
				claims.VariantID, claims.TenantID, claims.ProductID, "active", claims.Amount).
			Updates(map[string]any{
				"available":  gorm.Expr("available - ?", claims.Amount),
				"updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var count int64
			_ = tx.Model(&CatalogVariant{}).
				Where("id = ? AND tenant_id = ? AND product_id = ?", claims.VariantID, claims.TenantID, claims.ProductID).
				Count(&count).Error
			if count == 0 {
				return errVariantNotFound
			}
			return errInsufficientStock
		}

		// 2. Insert reservation with UNIQUE quote_id (prevents quote replay)
		reservation = CatalogReservation{
			TenantID:   claims.TenantID,
			QuoteID:    claims.ID,
			ProductID:  claims.ProductID,
			VariantID:  claims.VariantID,
			Amount:     claims.Amount,
			TotalCents: claims.TotalCents,
			Currency:   claims.Currency,
			Status:     "reserved",
			ExpiresAt:  expiresAt,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		resRepo := pform.NewTenantRepo[CatalogReservation](tx)
		if err := resRepo.Create(tctx, &reservation); err != nil {
			if pform.IsUniqueViolation(err) {
				return errQuoteReplayed
			}
			return err
		}
		return nil
	})
	if txErr != nil {
		switch {
		case errors.Is(txErr, errVariantNotFound):
			return nil, http.StatusNotFound, txErr
		case errors.Is(txErr, errInsufficientStock), errors.Is(txErr, errQuoteReplayed):
			return nil, http.StatusConflict, txErr
		default:
			return nil, http.StatusInternalServerError, txErr
		}
	}

	out := &ReserveResult{
		Reservation: &reservation,
		Claims:      claims,
	}

	// 3. Optional svc-pay multi-channel checkout handoff with automatic stock compensation on failure
	if req.Checkout || strings.TrimSpace(req.Channel) != "" {
		if pfc == nil {
			_, _ = releaseReservationByID(ctx, db, claims.TenantID, reservation.ID, now)
			return nil, http.StatusServiceUnavailable, errors.New("pfclient not configured for checkout")
		}
		channel := strings.TrimSpace(req.Channel)
		if channel == "" {
			channel = "sandbox"
		}
		subject := strings.TrimSpace(req.Subject)
		if subject == "" {
			subject = fmt.Sprintf("%s · %s x%d", claims.ProductName, claims.VariantName, claims.Amount)
		}
		notifyURL := strings.TrimSpace(req.NotifyURL)
		if notifyURL == "" {
			notifyURL = mount + "/webhooks/pay"
		}
		mchOrderNo := "CAT-" + claims.ID
		payRes, payErr := pfc.PayCreateOrder(ctx, pfclient.PayCreateOrderRequest{
			MchOrderNo: mchOrderNo,
			IfCode:     channel,
			BizOrderNo: mchOrderNo,
			Channel:    channel,
			Amount:     claims.TotalCents,
			Currency:   claims.Currency,
			Subject:    subject,
			NotifyURL:  notifyURL,
		})
		if payErr != nil {
			// Compensate: atomically release stock so failed payment initiation never leaks inventory
			_, _ = releaseReservationByID(ctx, db, claims.TenantID, reservation.ID, now)
			return nil, http.StatusBadGateway, fmt.Errorf("svc-pay checkout failed (stock released): %w", payErr)
		}

		resRepo := pform.NewTenantRepo[CatalogReservation](db)
		_ = resRepo.Updates(tctx, reservation.ID, map[string]any{
			"pay_order_no": payRes.OrderNo,
			"checkout_url": payRes.PayURL,
			"updated_at":   now,
		})
		reservation.PayOrderNo = payRes.OrderNo
		reservation.CheckoutURL = payRes.PayURL
		out.Payment = payRes
	}

	return out, http.StatusCreated, nil
}

func releaseReservationByID(ctx context.Context, db *gorm.DB, tenantID int, reservationID int64, now time.Time) (*CatalogReservation, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	var updated *CatalogReservation
	err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		resRepo := pform.NewTenantRepo[CatalogReservation](tx)
		r, err := resRepo.Find(tctx, reservationID)
		if err != nil {
			return err
		}
		if r.Status != "reserved" {
			return errReservationState
		}
		upd := tx.Model(&CatalogReservation{}).
			Where("id = ? AND tenant_id = ? AND status = ?", reservationID, tenantID, "reserved").
			Updates(map[string]any{
				"status":     "released",
				"updated_at": now,
			})
		if upd.Error != nil {
			return upd.Error
		}
		if upd.RowsAffected == 0 {
			return errReservationState
		}
		if err := tx.Model(&CatalogVariant{}).
			Where("id = ? AND tenant_id = ?", r.VariantID, tenantID).
			Updates(map[string]any{
				"available":  gorm.Expr("available + ?", r.Amount),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		r.Status = "released"
		r.UpdatedAt = now
		updated = r
		return nil
	})
	return updated, err
}

func commitReservationByID(ctx context.Context, db *gorm.DB, tenantID int, reservationID int64, now time.Time) (*CatalogReservation, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	var updated *CatalogReservation
	err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		resRepo := pform.NewTenantRepo[CatalogReservation](tx)
		r, err := resRepo.Find(tctx, reservationID)
		if err != nil {
			return err
		}
		if r.Status != "reserved" {
			return errReservationState
		}
		upd := tx.Model(&CatalogReservation{}).
			Where("id = ? AND tenant_id = ? AND status = ?", reservationID, tenantID, "reserved").
			Updates(map[string]any{
				"status":     "committed",
				"updated_at": now,
			})
		if upd.Error != nil {
			return upd.Error
		}
		if upd.RowsAffected == 0 {
			return errReservationState
		}
		r.Status = "committed"
		r.UpdatedAt = now
		updated = r
		return nil
	})
	return updated, err
}

type PayWebhookPayload struct {
	Event         string `json:"event"`
	OrderNo       string `json:"orderNo"`
	PayOrderNo    string `json:"payOrderNo"`
	MchOrderNo    string `json:"mchOrderNo"`
	BizOrderNo    string `json:"bizOrderNo"`
	ReservationNo string `json:"reservationNo"`
	ReservationID int64  `json:"reservationId"`
	State         string `json:"state"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
}

func verifyCatalogPayWebhookSecret(secret, headerVal string, rawBody []byte) bool {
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

func commitReservationFromPayWebhook(ctx context.Context, db *gorm.DB, now time.Time, in PayWebhookPayload) (*CatalogReservation, bool, error) {
	var r CatalogReservation
	found := false

	if in.ReservationID > 0 {
		if err := db.WithContext(ctx).Where("id = ?", in.ReservationID).First(&r).Error; err == nil {
			found = true
		}
	}
	if !found {
		mchKey := firstNonEmpty(in.MchOrderNo, in.BizOrderNo, in.ReservationNo)
		if mchKey != "" {
			quoteKey := strings.TrimPrefix(mchKey, "CAT-")
			if err := db.WithContext(ctx).Where("quote_id = ?", quoteKey).First(&r).Error; err == nil {
				found = true
			} else if strings.HasPrefix(strings.ToUpper(mchKey), "RSV-") {
				if id, nErr := strconv.ParseInt(strings.TrimPrefix(strings.ToUpper(mchKey), "RSV-"), 10, 64); nErr == nil && id > 0 {
					if err := db.WithContext(ctx).Where("id = ?", id).First(&r).Error; err == nil {
						found = true
					}
				}
			}
		}
	}
	payNo := firstNonEmpty(in.PayOrderNo, in.OrderNo)
	if !found && payNo != "" {
		if err := db.WithContext(ctx).Where("pay_order_no = ?", payNo).First(&r).Error; err == nil {
			found = true
		}
	}
	if !found {
		return nil, false, errReservationNotFound
	}
	if in.Amount > 0 && r.TotalCents > 0 && in.Amount != r.TotalCents {
		return nil, false, fmt.Errorf("%w: reservation=%d callback=%d", errPayAmountMismatch, r.TotalCents, in.Amount)
	}
	if r.Status == "committed" {
		return &r, true, nil
	}
	committed, err := commitReservationByID(ctx, db, r.TenantID, r.ID, now)
	if err != nil {
		if errors.Is(err, errReservationState) {
			var latest CatalogReservation
			if fErr := db.WithContext(ctx).Where("id = ? AND tenant_id = ?", r.ID, r.TenantID).First(&latest).Error; fErr == nil && latest.Status == "committed" {
				return &latest, true, nil
			}
		}
		return nil, false, err
	}
	if payNo != "" && committed.PayOrderNo == "" {
		_ = db.WithContext(ctx).Model(&CatalogReservation{}).
			Where("id = ? AND tenant_id = ?", committed.ID, committed.TenantID).
			Update("pay_order_no", payNo).Error
		committed.PayOrderNo = payNo
	}
	return committed, false, nil
}

func sweepExpiredReservations(ctx context.Context, db *gorm.DB, tenantID int, now time.Time) (int, error) {
	var expired []CatalogReservation
	q := db.WithContext(ctx).Where("status = ? AND expires_at < ?", "reserved", now)
	if tenantID > 0 {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if err := q.Limit(200).Find(&expired).Error; err != nil {
		return 0, err
	}
	released := 0
	for _, r := range expired {
		tctx := pform.WithTenantID(ctx, r.TenantID)
		err := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
			upd := tx.Model(&CatalogReservation{}).
				Where("id = ? AND tenant_id = ? AND status = ?", r.ID, r.TenantID, "reserved").
				Updates(map[string]any{
					"status":     "expired",
					"updated_at": now,
				})
			if upd.Error != nil || upd.RowsAffected == 0 {
				return upd.Error
			}
			return tx.Model(&CatalogVariant{}).
				Where("id = ? AND tenant_id = ?", r.VariantID, r.TenantID).
				Updates(map[string]any{
					"available":  gorm.Expr("available + ?", r.Amount),
					"updated_at": now,
				}).Error
		})
		if err == nil {
			released++
		}
	}
	return released, nil
}

// ── Scout / External Catalog Ingest Pipeline ────────────────────────

type IngestVariantInput struct {
	SKUKey            string `json:"skuKey"`
	Name              string `json:"name"`
	SourceUnitMicros  int64  `json:"sourceUnitMicros"`
	SourceUnitDecimal string `json:"sourceUnitDecimal"`
	Available         *int64 `json:"available"`
	SourceExternalID  string `json:"sourceExternalId"`
	SourceVersion     int64  `json:"sourceVersion"`
	Status            string `json:"status"`
	SortOrder         int    `json:"sortOrder"`
}

type IngestProductInput struct {
	Slug       string               `json:"slug"`
	Name       string               `json:"name"`
	Kind       string               `json:"kind"`
	UnitLabel  string               `json:"unitLabel"`
	UnitShort  string               `json:"unitShort"`
	Currency   string               `json:"currency"`
	MinAmount  int64                `json:"minAmount"`
	MaxAmount  int64                `json:"maxAmount"`
	StepAmount int64                `json:"stepAmount"`
	ImageURL   string               `json:"imageUrl"`
	Status     string               `json:"status"`
	Meta       pform.RawJSON        `json:"meta"`
	Tiers      []Tier               `json:"tiers"`
	Variants   []IngestVariantInput `json:"variants"`
}

type IngestBatchRequest struct {
	TenantID      int                  `json:"tenantId"`
	StoreKey      string               `json:"storeKey"`
	SourceChannel string               `json:"sourceChannel"`
	SourceVersion int64                `json:"sourceVersion"`
	ArchiveImages bool                 `json:"archiveImages"`
	Items         []IngestProductInput `json:"items"`
}

type IngestSummary struct {
	StoreKey         string   `json:"storeKey"`
	SourceChannel    string   `json:"sourceChannel"`
	ProductsCreated  int      `json:"productsCreated"`
	ProductsUpdated  int      `json:"productsUpdated"`
	VariantsCreated  int      `json:"variantsCreated"`
	VariantsUpdated  int      `json:"variantsUpdated"`
	SkippedStale     int      `json:"skippedStale"`
	SkippedUnchanged int      `json:"skippedUnchanged"`
	PriceLockedKept  int      `json:"priceLockedKept"`
	ImagesQueued     int      `json:"imagesQueued"`
	Errors           []string `json:"errors,omitempty"`
}

func computeVariantBusinessHash(skuKey, name string, sourceMicros, available int64, status string, sortOrder, adjustBps int, imageURL string) string {
	raw := fmt.Sprintf("%s|%s|%d|%d|%s|%d|%d|%s",
		skuKey, name, sourceMicros, available, status, sortOrder, adjustBps, imageURL)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func verifyIngestSignature(rawBody []byte, headerSig, headerSecret, expectedSecret string) bool {
	if expectedSecret == "" {
		return false
	}
	if headerSecret != "" && hmac.Equal([]byte(headerSecret), []byte(expectedSecret)) {
		return true
	}
	sig := strings.TrimSpace(headerSig)
	sig = strings.TrimPrefix(sig, "sha256=")
	if sig == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(expectedSecret))
	mac.Write(rawBody)
	expectedHex := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(sig)), []byte(expectedHex))
}

func ingestCatalogBatch(
	ctx context.Context,
	db *gorm.DB,
	pfc *pfclient.Client,
	cfgProv *CatalogConfigProvider,
	tenantID int,
	req IngestBatchRequest,
) (*IngestSummary, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	storeKey := normalizeSlug(req.StoreKey)
	if storeKey == "" {
		storeKey = "default"
	}
	sourceChannel := strings.TrimSpace(req.SourceChannel)
	if sourceChannel == "" {
		sourceChannel = "scout"
	}

	tctx := pform.WithTenantID(ctx, tenantID)
	cfg := cfgProv.Get(ctx)
	now := cfgProv.now().UTC()

	prodRepo := pform.NewTenantRepo[CatalogProduct](db)
	varRepo := pform.NewTenantRepo[CatalogVariant](db)
	ruleRepo := pform.NewTenantRepo[CatalogSyncRule](db)
	jobRepo := pform.NewTenantRepo[CatalogIOJob](db)

	var ruleBps *int
	var defaultStock int64
	if rule, err := ruleRepo.FirstWhere(tctx, "store_key = ? AND source_channel = ?", storeKey, sourceChannel); err == nil && rule != nil {
		if !rule.Enabled {
			return nil, fmt.Errorf("sync rule for store %q channel %q is disabled", storeKey, sourceChannel)
		}
		v := rule.PriceAdjustBps
		ruleBps = &v
		defaultStock = rule.DefaultStock
	}

	summary := &IngestSummary{
		StoreKey:      storeKey,
		SourceChannel: sourceChannel,
	}

	for idx, item := range req.Items {
		slug := normalizeSlug(item.Slug)
		if slug == "" {
			slug = normalizeSlug(item.Name)
		}
		if slug == "" {
			summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d]: slug or name is required", idx))
			continue
		}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = slug
		}
		kind := normalizeProductKind(item.Kind)
		currency := normalizeCurrency(item.Currency)
		unitLabel := strings.TrimSpace(item.UnitLabel)
		if unitLabel == "" {
			unitLabel = "Unit"
		}
		unitShort := strings.TrimSpace(item.UnitShort)
		if unitShort == "" {
			unitShort = "u"
		}
		minAmt := item.MinAmount
		if minAmt < 1 {
			minAmt = 1
		}
		maxAmt := item.MaxAmount
		if maxAmt < minAmt {
			maxAmt = max(minAmt, int64(10000))
		}
		if maxAmt > maxAmountLimit {
			maxAmt = maxAmountLimit
		}
		stepAmt := item.StepAmount
		if stepAmt < 1 {
			stepAmt = 1
		}
		prodStatus := normalizeStatus(item.Status, "active")

		prod, err := prodRepo.FirstWhere(tctx, "store_key = ? AND slug = ?", storeKey, slug)
		if err != nil {
			if !pform.IsNotFound(err) {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d] %s: %v", idx, slug, err))
				continue
			}
			newProd := CatalogProduct{
				TenantID:      tenantID,
				StoreKey:      storeKey,
				Slug:          slug,
				Name:          name,
				Kind:          kind,
				UnitLabel:     unitLabel,
				UnitShort:     unitShort,
				Currency:      currency,
				MinAmount:     minAmt,
				MaxAmount:     maxAmt,
				StepAmount:    stepAmt,
				ImageURL:      strings.TrimSpace(item.ImageURL),
				SourceChannel: sourceChannel,
				Status:        prodStatus,
				MetaJSON:      ensureJSONObject(item.Meta),
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			if cErr := prodRepo.Create(tctx, &newProd); cErr != nil {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d] create %s: %v", idx, slug, cErr))
				continue
			}
			prod = &newProd
			summary.ProductsCreated++
		} else {
			updates := map[string]any{
				"name":           name,
				"source_channel": sourceChannel,
				"updated_at":     now,
			}
			if strings.TrimSpace(item.ImageURL) != "" && strings.TrimSpace(item.ImageURL) != prod.ImageURL {
				updates["image_url"] = strings.TrimSpace(item.ImageURL)
				prod.ImageURL = strings.TrimSpace(item.ImageURL)
			}
			if len(item.Meta) > 0 && string(item.Meta) != "null" {
				updates["meta_json"] = ensureJSONObject(item.Meta)
			}
			if uErr := prodRepo.Updates(tctx, prod.ID, updates); uErr != nil {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d] update %s: %v", idx, slug, uErr))
				continue
			}
			summary.ProductsUpdated++
		}

		// Sync bulk discount tiers unless tiers_locked is set
		if len(item.Tiers) > 0 && !prod.TiersLocked {
			if validTiers, tErr := validateTiers(item.Tiers, prod.MaxAmount); tErr == nil {
				_ = replaceProductTiers(tctx, db, tenantID, prod.ID, validTiers)
			}
		}

		// Optional async remote thumbnail archival via svc-io POST /api/io/fetch-url
		if req.ArchiveImages && prod.ImageURL != "" && prod.ImageFileID == 0 && pfc != nil {
			if queued, fileID, taskID := archiveProductImageViaIO(ctx, pfc, prod.Slug, prod.ImageURL); queued {
				summary.ImagesQueued++
				if fileID > 0 {
					_ = prodRepo.Updates(tctx, prod.ID, map[string]any{
						"image_file_id": fileID,
						"updated_at":    now,
					})
					prod.ImageFileID = fileID
				}
				jobSum, _ := json.Marshal(map[string]any{
					"productId": prod.ID,
					"slug":      prod.Slug,
					"sourceUrl": prod.ImageURL,
				})
				status := "queued"
				if fileID > 0 {
					status = "succeeded"
				}
				_ = jobRepo.Create(tctx, &CatalogIOJob{
					TenantID:       tenantID,
					Kind:           "fetch_image",
					ExternalTaskID: taskID,
					FileID:         fileID,
					Status:         status,
					SummaryJSON:    pform.RawJSON(jobSum),
					CreatedAt:      now,
					UpdatedAt:      now,
				})
			}
		}

		// Process variants
		for vIdx, vin := range item.Variants {
			skuKey := normalizeSlug(vin.SKUKey)
			if skuKey == "" {
				skuKey = normalizeSlug(vin.Name)
			}
			if skuKey == "" {
				skuKey = fmt.Sprintf("sku-%d", vIdx+1)
			}
			vName := strings.TrimSpace(vin.Name)
			if vName == "" {
				vName = skuKey
			}

			srcMicros := vin.SourceUnitMicros
			if srcMicros <= 0 && strings.TrimSpace(vin.SourceUnitDecimal) != "" {
				parsed, pErr := parseDecimalMicros(vin.SourceUnitDecimal)
				if pErr != nil {
					summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d].variant[%d] %s: %v", idx, vIdx, skuKey, pErr))
					continue
				}
				srcMicros = parsed
			}
			if srcMicros < 1 || srcMicros > maxUnitPriceMicros {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d].variant[%d] %s: invalid source unit price", idx, vIdx, skuKey))
				continue
			}

			avail := defaultStock
			if vin.Available != nil {
				avail = *vin.Available
				if avail < 0 {
					avail = 0
				}
			}
			vStatus := normalizeStatus(vin.Status, "active")
			incomingVer := vin.SourceVersion
			if incomingVer <= 0 {
				incomingVer = req.SourceVersion
			}

			existing, vErr := varRepo.FirstWhere(tctx, "product_id = ? AND sku_key = ?", prod.ID, skuKey)
			if vErr != nil && !pform.IsNotFound(vErr) {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d].variant[%d] %s: %v", idx, vIdx, skuKey, vErr))
				continue
			}

			var varBps *int
			if existing != nil {
				varBps = existing.PriceAdjustBps
			}
			effectiveBps := resolveAdjustBps(varBps, prod.PriceAdjustBps, ruleBps, cfg.DefaultMarkupBps)
			computedMicros := applyAdjustBps(srcMicros, effectiveBps)
			bHash := computeVariantBusinessHash(skuKey, vName, srcMicros, avail, vStatus, vin.SortOrder, effectiveBps, prod.ImageURL)

			if existing == nil {
				newVar := CatalogVariant{
					TenantID:         tenantID,
					ProductID:        prod.ID,
					SKUKey:           skuKey,
					Name:             vName,
					UnitPriceMicros:  computedMicros,
					SourceUnitMicros: srcMicros,
					PriceLocked:      false,
					Available:        avail,
					SourceExternalID: strings.TrimSpace(vin.SourceExternalID),
					SourceVersion:    incomingVer,
					SourceHash:       bHash,
					Status:           vStatus,
					SortOrder:        vin.SortOrder,
					CreatedAt:        now,
					UpdatedAt:        now,
				}
				if cErr := varRepo.Create(tctx, &newVar); cErr != nil {
					summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d].variant[%d] create %s: %v", idx, vIdx, skuKey, cErr))
					continue
				}
				summary.VariantsCreated++
				continue
			}

			// Monotonic sourceVersion guard: reject stale out-of-order updates
			if existing.SourceVersion > 0 && incomingVer > 0 && incomingVer < existing.SourceVersion {
				summary.SkippedStale++
				continue
			}

			// Business-hash deduplication: skip redundant DB writes when nothing changed
			if existing.SourceHash != "" && existing.SourceHash == bHash && incomingVer <= existing.SourceVersion {
				summary.SkippedUnchanged++
				continue
			}

			updates := map[string]any{
				"name":               vName,
				"source_unit_micros": srcMicros,
				"available":          avail,
				"status":             vStatus,
				"sort_order":         vin.SortOrder,
				"source_hash":        bHash,
				"updated_at":         now,
			}
			if strings.TrimSpace(vin.SourceExternalID) != "" {
				updates["source_external_id"] = strings.TrimSpace(vin.SourceExternalID)
			}
			if incomingVer > existing.SourceVersion {
				updates["source_version"] = incomingVer
			}
			// price_locked guard: preserve manual unit_price_micros when locked!
			if existing.PriceLocked {
				summary.PriceLockedKept++
			} else {
				updates["unit_price_micros"] = computedMicros
			}

			if uErr := varRepo.Updates(tctx, existing.ID, updates); uErr != nil {
				summary.Errors = append(summary.Errors, fmt.Sprintf("item[%d].variant[%d] update %s: %v", idx, vIdx, skuKey, uErr))
				continue
			}
			summary.VariantsUpdated++
		}
	}

	return summary, nil
}

func archiveProductImageViaIO(ctx context.Context, pfc *pfclient.Client, slug, imageURL string) (queued bool, fileID int64, taskID int64) {
	u, err := url.Parse(imageURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false, 0, 0
	}
	ext := path.Ext(u.Path)
	if len(ext) == 0 || len(ext) > 8 {
		ext = ".jpg"
	}
	filename := fmt.Sprintf("catalog-%s%s", slug, ext)
	var resp struct {
		TaskID       int64 `json:"taskId"`
		ResultFileID int64 `json:"resultFileId"`
		FileID       int64 `json:"fileId"`
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pfc.DoJSON(callCtx, http.MethodPost, "/api/io/fetch-url", map[string]any{
		"sourceUrl": imageURL,
		"filename":  filename,
	}, &resp); err != nil {
		return false, 0, 0
	}
	fid := resp.ResultFileID
	if fid == 0 {
		fid = resp.FileID
	}
	return true, fid, resp.TaskID
}

// ── Pull Directly from svc-scout ────────────────────────────────────

type SyncFromScoutRequest struct {
	SourceID      int64  `json:"sourceId"`
	StoreKey      string `json:"storeKey"`
	SourceChannel string `json:"sourceChannel"`
	Query         string `json:"q"`
	Limit         int    `json:"limit"`
	ArchiveImages bool   `json:"archiveImages"`
}

func syncFromScout(
	ctx context.Context,
	db *gorm.DB,
	pfc *pfclient.Client,
	cfgProv *CatalogConfigProvider,
	tenantID int,
	req SyncFromScoutRequest,
) (*IngestSummary, *CatalogIOJob, error) {
	if pfc == nil {
		return nil, nil, errors.New("pfclient not configured")
	}
	limit := req.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := url.Values{}
	if req.SourceID > 0 {
		q.Set("sourceId", strconv.FormatInt(req.SourceID, 10))
	}
	if strings.TrimSpace(req.Query) != "" {
		q.Set("q", strings.TrimSpace(req.Query))
	}
	q.Set("perPage", strconv.Itoa(limit))

	var scoutResp struct {
		Items []struct {
			ID           int64          `json:"id"`
			SourceID     int64          `json:"sourceId"`
			SourceName   string         `json:"sourceName"`
			CanonicalURL string         `json:"canonicalUrl"`
			Title        string         `json:"title"`
			Summary      string         `json:"summary"`
			Extracted    map[string]any `json:"extracted"`
			Images       []string       `json:"images"`
		} `json:"items"`
	}
	if err := pfc.DoJSON(ctx, http.MethodGet, "/api/scout/items?"+q.Encode(), nil, &scoutResp); err != nil {
		return nil, nil, fmt.Errorf("fetch svc-scout items: %w", err)
	}

	batch := IngestBatchRequest{
		TenantID:      tenantID,
		StoreKey:      firstNonEmpty(req.StoreKey, "default"),
		SourceChannel: firstNonEmpty(req.SourceChannel, "svc-scout"),
		SourceVersion: cfgProv.now().Unix(),
		ArchiveImages: req.ArchiveImages,
		Items:         make([]IngestProductInput, 0, len(scoutResp.Items)),
	}

	for _, it := range scoutResp.Items {
		ex := it.Extracted
		if ex == nil {
			ex = map[string]any{}
		}
		slug := firstNonEmpty(asString(ex["slug"]), normalizeSlug(it.Title), fmt.Sprintf("scout-%d", it.ID))
		name := firstNonEmpty(asString(ex["name"]), it.Title, slug)
		skuKey := firstNonEmpty(asString(ex["skuKey"]), asString(ex["sku"]), "standard")
		varName := firstNonEmpty(asString(ex["variantName"]), "Standard")

		srcMicros := asInt64(ex["unitPriceMicros"])
		srcDec := firstNonEmpty(asString(ex["unitPrice"]), asString(ex["price"]))
		if srcMicros <= 0 && srcDec == "" {
			continue // skip non-priced scout articles
		}
		var availPtr *int64
		if _, ok := ex["available"]; ok {
			v := asInt64(ex["available"])
			availPtr = &v
		} else if _, ok := ex["stock"]; ok {
			v := asInt64(ex["stock"])
			availPtr = &v
		}
		imgURL := firstNonEmpty(asString(ex["imageUrl"]), firstString(it.Images))
		ver := asInt64(ex["sourceVersion"])
		if ver <= 0 {
			ver = it.ID
		}
		metaBytes, _ := json.Marshal(map[string]any{
			"scoutItemId":  it.ID,
			"scoutSource":  it.SourceName,
			"canonicalUrl": it.CanonicalURL,
		})

		batch.Items = append(batch.Items, IngestProductInput{
			Slug:     slug,
			Name:     name,
			Kind:     firstNonEmpty(asString(ex["kind"]), "goods"),
			Currency: firstNonEmpty(asString(ex["currency"]), "USD"),
			ImageURL: imgURL,
			Meta:     pform.RawJSON(metaBytes),
			Variants: []IngestVariantInput{
				{
					SKUKey:            skuKey,
					Name:              varName,
					SourceUnitMicros:  srcMicros,
					SourceUnitDecimal: srcDec,
					Available:         availPtr,
					SourceExternalID:  fmt.Sprintf("scout:%d", it.ID),
					SourceVersion:     ver,
				},
			},
		})
	}

	summary, err := ingestCatalogBatch(ctx, db, pfc, cfgProv, tenantID, batch)
	if err != nil {
		return nil, nil, err
	}

	now := cfgProv.now().UTC()
	sumBytes, _ := json.Marshal(summary)
	job := CatalogIOJob{
		TenantID:    tenantID,
		Kind:        "scout_sync",
		Status:      "succeeded",
		SummaryJSON: pform.RawJSON(sumBytes),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	_ = pform.NewTenantRepo[CatalogIOJob](db).Create(tctx, &job)
	return summary, &job, nil
}

// ── Batch Upsert (JSON / CSV) for svc-io Webhook & Console ──────────

type BatchUpsertRow struct {
	StoreKey          string `json:"storeKey"`
	Slug              string `json:"slug"`
	ProductName       string `json:"productName"`
	Kind              string `json:"kind"`
	Currency          string `json:"currency"`
	UnitLabel         string `json:"unitLabel"`
	UnitShort         string `json:"unitShort"`
	SKUKey            string `json:"skuKey"`
	VariantName       string `json:"variantName"`
	UnitPriceDecimal  string `json:"unitPriceDecimal"`
	UnitPriceMicros   int64  `json:"unitPriceMicros"`
	Available         *int64 `json:"available"`
	ImageURL          string `json:"imageUrl"`
	Status            string `json:"status"`
}

func parseBatchUpsertCSV(data []byte) ([]BatchUpsertRow, error) {
	// Strip UTF-8 BOM if present
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read csv header: %w", err)
	}
	colIdx := make(map[string]int, len(header))
	for i, h := range header {
		key := strings.ToLower(strings.TrimSpace(h))
		colIdx[key] = i
	}
	get := func(rec []string, keys ...string) string {
		for _, k := range keys {
			if idx, ok := colIdx[k]; ok && idx < len(rec) {
				if v := strings.TrimSpace(rec[idx]); v != "" {
					return v
				}
			}
		}
		return ""
	}
	var rows []BatchUpsertRow
	for {
		rec, rErr := r.Read()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return nil, fmt.Errorf("read csv row: %w", rErr)
		}
		row := BatchUpsertRow{
			StoreKey:         get(rec, "storekey", "store_key", "store"),
			Slug:             get(rec, "slug", "product_slug"),
			ProductName:      get(rec, "productname", "product_name", "name"),
			Kind:             get(rec, "kind"),
			Currency:         get(rec, "currency"),
			UnitLabel:        get(rec, "unitlabel", "unit_label"),
			UnitShort:        get(rec, "unitshort", "unit_short"),
			SKUKey:           get(rec, "skukey", "sku_key", "sku"),
			VariantName:      get(rec, "variantname", "variant_name"),
			UnitPriceDecimal: get(rec, "unitpricedecimal", "unit_price_decimal", "unitprice", "price"),
			ImageURL:         get(rec, "imageurl", "image_url"),
			Status:           get(rec, "status"),
		}
		if mStr := get(rec, "unitpricemicros", "unit_price_micros"); mStr != "" {
			if n, err := strconv.ParseInt(mStr, 10, 64); err == nil {
				row.UnitPriceMicros = n
			}
		}
		if aStr := get(rec, "available", "stock"); aStr != "" {
			if n, err := strconv.ParseInt(aStr, 10, 64); err == nil {
				row.Available = &n
			}
		}
		if row.Slug == "" && row.ProductName == "" {
			continue
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func upsertBatchRows(
	ctx context.Context,
	db *gorm.DB,
	pfc *pfclient.Client,
	cfgProv *CatalogConfigProvider,
	tenantID int,
	defaultStoreKey string,
	rows []BatchUpsertRow,
) (*IngestSummary, error) {
	// Group flat rows by (storeKey, slug) and feed through ingestCatalogBatch with sourceChannel "io-import"
	type groupKey struct {
		store string
		slug  string
	}
	order := make([]groupKey, 0)
	grouped := make(map[groupKey]*IngestProductInput)
	for _, r := range rows {
		st := normalizeSlug(firstNonEmpty(r.StoreKey, defaultStoreKey, "default"))
		sl := normalizeSlug(firstNonEmpty(r.Slug, r.ProductName))
		if sl == "" {
			continue
		}
		k := groupKey{store: st, slug: sl}
		p, ok := grouped[k]
		if !ok {
			p = &IngestProductInput{
				Slug:      sl,
				Name:      firstNonEmpty(r.ProductName, sl),
				Kind:      r.Kind,
				Currency:  r.Currency,
				UnitLabel: r.UnitLabel,
				UnitShort: r.UnitShort,
				ImageURL:  r.ImageURL,
				Status:    r.Status,
			}
			grouped[k] = p
			order = append(order, k)
		}
		p.Variants = append(p.Variants, IngestVariantInput{
			SKUKey:            firstNonEmpty(r.SKUKey, "default"),
			Name:              firstNonEmpty(r.VariantName, r.SKUKey, "Standard"),
			SourceUnitMicros:  r.UnitPriceMicros,
			SourceUnitDecimal: r.UnitPriceDecimal,
			Available:         r.Available,
			Status:            r.Status,
		})
	}

	// Execute grouped by storeKey
	storeMap := make(map[string][]IngestProductInput)
	for _, k := range order {
		storeMap[k.store] = append(storeMap[k.store], *grouped[k])
	}

	combined := &IngestSummary{
		StoreKey:      firstNonEmpty(defaultStoreKey, "default"),
		SourceChannel: "io-import",
	}
	for storeKey, items := range storeMap {
		sub, err := ingestCatalogBatch(ctx, db, pfc, cfgProv, tenantID, IngestBatchRequest{
			TenantID:      tenantID,
			StoreKey:      storeKey,
			SourceChannel: "io-import",
			Items:         items,
		})
		if err != nil {
			combined.Errors = append(combined.Errors, err.Error())
			continue
		}
		combined.ProductsCreated += sub.ProductsCreated
		combined.ProductsUpdated += sub.ProductsUpdated
		combined.VariantsCreated += sub.VariantsCreated
		combined.VariantsUpdated += sub.VariantsUpdated
		combined.SkippedStale += sub.SkippedStale
		combined.SkippedUnchanged += sub.SkippedUnchanged
		combined.PriceLockedKept += sub.PriceLockedKept
		combined.Errors = append(combined.Errors, sub.Errors...)
	}
	return combined, nil
}

// ── Helper Converters ───────────────────────────────────────────────

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func firstString(s []string) string {
	for _, v := range s {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
