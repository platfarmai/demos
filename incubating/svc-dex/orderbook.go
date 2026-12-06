package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const defaultMatchReservationTTL = 10 * time.Minute

func randomSaltDecimal() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	n := new(big.Int).SetBytes(raw[:])
	if n.Sign() == 0 {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return n.String()
}

func randomFillUID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return fmt.Sprintf("fill_%d_%s", time.Now().UTC().Unix(), hex.EncodeToString(raw[:]))
}

// reclaimExpiredReservations transitions timed-out reservations back to open (or expired)
// and marks open orders past their expiry timestamp as expired.
func reclaimExpiredReservations(ctx context.Context, db *gorm.DB, tenantID int) {
	now := time.Now().UTC()
	nowUnix := now.Unix()

	// 1. Mark open orders whose unix expiry has elapsed.
	_ = db.WithContext(ctx).Model(&DexOrder{}).
		Where("tenant_id = ? AND status = ? AND expiry <= ?", tenantID, "open", nowUnix).
		Updates(map[string]any{"status": "expired", "updated_at": now})

	// 2. Reclaim fills whose 10-min wallet signature window elapsed.
	var staleFills []DexFill
	if err := db.WithContext(ctx).
		Where("tenant_id = ? AND status = ? AND expires_at <= ?", tenantID, "awaiting_wallet_sig", now).
		Find(&staleFills).Error; err != nil || len(staleFills) == 0 {
		return
	}
	for _, f := range staleFills {
		_ = pform.Transaction(ctx, db, func(tx *gorm.DB) error {
			res := tx.Model(&DexFill{}).
				Where("tenant_id = ? AND id = ? AND status = ?", tenantID, f.ID, "awaiting_wallet_sig").
				Updates(map[string]any{"status": "expired", "updated_at": now})
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			var ord DexOrder
			if err := tx.Where("tenant_id = ? AND id = ?", tenantID, f.OrderID).First(&ord).Error; err != nil {
				return nil
			}
			if ord.Status == "reserved" {
				nextStatus := "open"
				if ord.Expiry <= nowUnix {
					nextStatus = "expired"
				}
				return tx.Model(&DexOrder{}).
					Where("tenant_id = ? AND id = ? AND status = ?", tenantID, ord.ID, "reserved").
					Updates(map[string]any{"status": nextStatus, "updated_at": now}).Error
			}
			return nil
		})
	}
}

func resolveTokenOrSymbol(pools []DexPool, chain, tokenInput string) (addr string, symbol string) {
	raw := strings.TrimSpace(tokenInput)
	if raw == "" {
		return "", ""
	}
	upper := strings.ToUpper(raw)
	if upper == "WETH" {
		upper = "ETH"
	}
	for _, p := range pools {
		if !strings.EqualFold(p.Chain, chain) {
			continue
		}
		if equalAddress(chain, p.TokenA, raw) || strings.EqualFold(p.SymbolA, raw) || strings.EqualFold(p.SymbolA, upper) {
			return p.TokenA, p.SymbolA
		}
		if equalAddress(chain, p.TokenB, raw) || strings.EqualFold(p.SymbolB, raw) || strings.EqualFold(p.SymbolB, upper) {
			return p.TokenB, p.SymbolB
		}
	}
	return raw, ""
}

func verifyMakerOnChainAssets(ctx context.Context, pfc *pfclient.Client, ord OrderSignParams) error {
	if pfc == nil {
		return errors.New("svc-chain client unavailable for on-chain verification")
	}
	if ord.AssetKind == "erc721" {
		res, err := pfc.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
			Chain:         ord.Chain,
			Contract:      ord.SellToken,
			TokenID:       ord.SellTokenID,
			TokenStandard: "erc721",
		})
		if err != nil {
			return fmt.Errorf("chain owner-of query failed: %w", err)
		}
		if !equalAddress(ord.Chain, res.Owner, ord.Maker) {
			return fmt.Errorf("maker %s is not on-chain owner of NFT %s #%s (owner=%s)", ord.Maker, ord.SellToken, ord.SellTokenID, res.Owner)
		}
		return nil
	}

	std := "erc20"
	if ord.Chain == "solana" {
		std = "spl"
	}
	balRes, err := pfc.ChainBalanceOf(ctx, pfclient.ChainBalanceRequest{
		Chain:         ord.Chain,
		Address:       ord.Maker,
		Contract:      ord.SellToken,
		TokenStandard: std,
	})
	if err != nil {
		return fmt.Errorf("chain balance query failed: %w", err)
	}
	onchainBal, err := parseUint256Big(balRes.Balance)
	if err != nil {
		return errors.New("invalid balance returned from svc-chain")
	}
	requiredAmt, _ := parseUint256Big(ord.SellAmount)
	if onchainBal.Cmp(requiredAmt) < 0 {
		return fmt.Errorf("maker on-chain balance %s is below order sellAmount %s", onchainBal.String(), requiredAmt.String())
	}
	return nil
}

type typedDataRequest struct {
	Chain             string `json:"chain"`
	ChainID           int    `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
	Maker             string `json:"maker"`
	Taker             string `json:"taker"`
	AssetKind         string `json:"assetKind"`
	SellToken         string `json:"sellToken"`
	SellSymbol        string `json:"sellSymbol"`
	SellTokenID       string `json:"sellTokenId"`
	SellAmount        string `json:"sellAmount"`
	BuyToken          string `json:"buyToken"`
	BuySymbol         string `json:"buySymbol"`
	BuyAmount         string `json:"buyAmount"`
	Salt              string `json:"salt"`
	Expiry            int64  `json:"expiry"`
	FeeBps            *int   `json:"feeBps"`
}

func prepareOrderBundleFromReq(ctx context.Context, db *gorm.DB, tenantID int, in typedDataRequest, fillDefaults bool) (*EIP712Bundle, error) {
	cfg := loadTenantConfig(ctx, db, tenantID)
	pools, _ := loadTenantPools(ctx, db, tenantID)

	chain := strings.ToLower(strings.TrimSpace(in.Chain))
	if chain == "" {
		switch in.ChainID {
		case 8453:
			chain = "base"
		case 101:
			chain = "solana"
		default:
			chain = "ethereum"
		}
	}
	sellTok, sellSym := resolveTokenOrSymbol(pools, chain, in.SellToken)
	if strings.TrimSpace(in.SellSymbol) != "" {
		sellSym = strings.TrimSpace(in.SellSymbol)
	}
	buyTok, buySym := resolveTokenOrSymbol(pools, chain, in.BuyToken)
	if strings.TrimSpace(in.BuySymbol) != "" {
		buySym = strings.TrimSpace(in.BuySymbol)
	}

	verifying := strings.TrimSpace(in.VerifyingContract)
	if verifying == "" && chain != "solana" {
		verifying = cfg.SettlementContract
	}
	salt := strings.TrimSpace(in.Salt)
	if salt == "" && fillDefaults {
		salt = randomSaltDecimal()
	}
	expiry := in.Expiry
	if expiry <= 0 && fillDefaults {
		expiry = time.Now().UTC().Add(time.Hour).Unix()
	}
	feeBps := cfg.PartnerFeeBps
	if in.FeeBps != nil {
		feeBps = *in.FeeBps
	}

	return buildOrderSigningBundle(OrderSignParams{
		Chain:             chain,
		ChainID:           in.ChainID,
		VerifyingContract: verifying,
		Maker:             in.Maker,
		Taker:             in.Taker,
		AssetKind:         in.AssetKind,
		SellToken:         sellTok,
		SellSymbol:        sellSym,
		SellTokenID:       in.SellTokenID,
		SellAmount:        in.SellAmount,
		BuyToken:          buyTok,
		BuySymbol:         buySym,
		BuyAmount:         in.BuyAmount,
		Salt:              salt,
		Expiry:            expiry,
		FeeBps:            feeBps,
	})
}

func handleBuildOrderTypedData(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.read", "dex.trade")
	if !ok {
		return
	}
	var in typedDataRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json", "detail": err.Error()})
		return
	}
	tenantID := resolveTenantID(c, claims, 0)
	bundle, err := prepareOrderBundleFromReq(c.Request.Context(), db, tenantID, in, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_params", "detail": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"nonCustodial":      true,
		"chain":             bundle.Chain,
		"chainId":           bundle.ChainID,
		"verifyingContract": bundle.VerifyingContract,
		"typedData":         bundle.TypedData,
		"signingMessage":    bundle.SigningMessage,
		"assetKindHash":     bundle.AssetKindHashHex,
		"domainSeparator":   bundle.DomainSeparator,
		"structHash":        bundle.StructHash,
		"digestHex":         bundle.DigestHex,
		"orderHash":         bundle.OrderHash,
		"order":             bundle.CanonicalOrder,
	})
}

func handleListOrders(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.read")
	if !ok {
		return
	}
	tenantID := resolveTenantID(c, claims, 0)
	reclaimExpiredReservations(c.Request.Context(), db, tenantID)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	orderRepo := pform.NewTenantRepo[DexOrder](db)
	orders, err := orderRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		if st := strings.TrimSpace(c.Query("status")); st != "" {
			q = q.Where("status = ?", st)
		}
		if ch := strings.TrimSpace(c.Query("chain")); ch != "" {
			q = q.Where("LOWER(chain) = ?", strings.ToLower(ch))
		}
		if ak := strings.TrimSpace(c.Query("assetKind")); ak != "" {
			q = q.Where("asset_kind = ?", strings.ToLower(ak))
		}
		if mk := strings.TrimSpace(c.Query("maker")); mk != "" {
			q = q.Where("LOWER(maker) = ?", strings.ToLower(mk))
		}
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"nonCustodial": true,
		"orders":       orders,
	})
}

func handleCreateSignedOrder(c *gin.Context, db *gorm.DB, pfc *pfclient.Client) {
	claims, ok := requireScope(c, "dex.trade")
	if !ok {
		return
	}
	var in struct {
		typedDataRequest
		Signature      string `json:"signature"`
		VerifyOnchain  bool   `json:"verify_onchain"`
		VerifyOnchain2 bool   `json:"verifyOnchain"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json", "detail": err.Error()})
		return
	}
	tenantID := resolveTenantID(c, claims, 0)

	if in.Expiry <= time.Now().UTC().Unix() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_expired", "detail": "order expiry must be in the future"})
		return
	}

	bundle, err := prepareOrderBundleFromReq(c.Request.Context(), db, tenantID, in.typedDataRequest, false)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_params", "detail": err.Error()})
		return
	}
	if err := verifyMakerOrderSignature(bundle, in.Signature); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error":  "invalid_maker_signature",
			"detail": err.Error(),
		})
		return
	}

	rctx := requestContextWithTrace(c, claims)
	if in.VerifyOnchain || in.VerifyOnchain2 {
		if err := verifyMakerOnChainAssets(rctx, pfc, bundle.CanonicalOrder); err != nil {
			code := "insufficient_onchain_balance"
			if bundle.CanonicalOrder.AssetKind == "erc721" {
				code = "not_nft_owner"
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": code, "detail": err.Error()})
			return
		}
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	orderRepo := pform.NewTenantRepo[DexOrder](db)
	if existing, fErr := orderRepo.FirstWhere(tctx, "chain_id = ? AND order_hash = ?", bundle.ChainID, bundle.OrderHash); fErr == nil && existing != nil {
		c.JSON(http.StatusConflict, gin.H{
			"error":     "duplicate_order",
			"orderHash": bundle.OrderHash,
			"orderId":   existing.ID,
		})
		return
	}

	canon := bundle.CanonicalOrder
	now := time.Now().UTC()
	row := DexOrder{
		TenantID:          tenantID,
		OrderHash:         bundle.OrderHash,
		Chain:             canon.Chain,
		ChainID:           canon.ChainID,
		VerifyingContract: canon.VerifyingContract,
		Maker:             canon.Maker,
		Taker:             canon.Taker,
		AssetKind:         canon.AssetKind,
		SellToken:         canon.SellToken,
		SellSymbol:        canon.SellSymbol,
		SellTokenID:       canon.SellTokenID,
		SellAmount:        canon.SellAmount,
		BuyToken:          canon.BuyToken,
		BuySymbol:         canon.BuySymbol,
		BuyAmount:         canon.BuyAmount,
		Salt:              canon.Salt,
		Expiry:            canon.Expiry,
		FeeBps:            canon.FeeBps,
		Signature:         strings.TrimSpace(in.Signature),
		Status:            "open",
		CreatedByUserID:   claims.UserId,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := orderRepo.Create(tctx, &row); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			c.JSON(http.StatusConflict, gin.H{"error": "duplicate_order", "orderHash": bundle.OrderHash})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if pfc != nil {
		_ = pfc.RealtimePush(rctx, pfclient.RealtimePushRequest{
			TenantID: tenantID,
			Topic:    "dex",
			Event:    "dex.order.created",
			Data: map[string]any{
				"orderId":    row.ID,
				"orderHash":  row.OrderHash,
				"chain":      row.Chain,
				"chainId":    row.ChainID,
				"maker":      row.Maker,
				"assetKind":  row.AssetKind,
				"sellToken":  row.SellToken,
				"sellSymbol": row.SellSymbol,
				"sellAmount": row.SellAmount,
				"buyToken":   row.BuyToken,
				"buySymbol":  row.BuySymbol,
				"buyAmount":  row.BuyAmount,
				"expiry":     row.Expiry,
			},
		})
	}

	c.JSON(http.StatusCreated, gin.H{
		"nonCustodial":    true,
		"order":           row,
		"domainSeparator": bundle.DomainSeparator,
		"structHash":      bundle.StructHash,
		"digestHex":       bundle.DigestHex,
	})
}

func handleCancelOrder(c *gin.Context, db *gorm.DB, pfc *pfclient.Client) {
	claims, ok := requireScope(c, "dex.trade")
	if !ok {
		return
	}
	orderID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || orderID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
		return
	}
	var in struct {
		CancelSignature string `json:"cancelSignature"`
	}
	_ = c.ShouldBindJSON(&in)

	tenantID := resolveTenantID(c, claims, 0)
	reclaimExpiredReservations(c.Request.Context(), db, tenantID)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	orderRepo := pform.NewTenantRepo[DexOrder](db)
	ord, err := orderRepo.Find(tctx, orderID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
		return
	}
	if ord.Status != "open" {
		c.JSON(http.StatusConflict, gin.H{"error": "order_not_open", "status": ord.Status})
		return
	}

	authorized := claims.Role == "admin" || (claims.UserId > 0 && ord.CreatedByUserID == claims.UserId)
	if strings.TrimSpace(in.CancelSignature) != "" {
		cancelMsg := fmt.Sprintf("PlatFarmDEX:CancelOrder:%s", ord.OrderHash)
		if ord.Chain == "solana" {
			if verifySolanaSignMessage(ord.Maker, []byte(cancelMsg), in.CancelSignature) == nil {
				authorized = true
			}
		} else {
			if rec, rErr := recoverEVMPersonalSignAddress([]byte(cancelMsg), in.CancelSignature); rErr == nil && equalAddress(ord.Chain, rec, ord.Maker) {
				authorized = true
			}
		}
	}
	if !authorized {
		c.JSON(http.StatusForbidden, gin.H{"error": "not_maker_or_admin"})
		return
	}

	now := time.Now().UTC()
	res := db.WithContext(c.Request.Context()).Model(&DexOrder{}).
		Where("tenant_id = ? AND id = ? AND status = ?", tenantID, ord.ID, "open").
		Updates(map[string]any{"status": "cancelled", "updated_at": now})
	if res.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": res.Error.Error()})
		return
	}
	if res.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "order_state_changed"})
		return
	}
	ord.Status = "cancelled"
	ord.UpdatedAt = now

	rctx := requestContextWithTrace(c, claims)
	if pfc != nil {
		_ = pfc.RealtimePush(rctx, pfclient.RealtimePushRequest{
			TenantID: tenantID,
			Topic:    "dex",
			Event:    "dex.order.cancelled",
			Data: map[string]any{
				"orderId":   ord.ID,
				"orderHash": ord.OrderHash,
				"maker":     ord.Maker,
			},
		})
		_ = pfc.AuditRecord(rctx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-dex",
			Actor:    actorLabel(claims),
			Action:   "dex.order.cancelled",
			Target:   ord.OrderHash,
			IP:       c.ClientIP(),
		})
	}

	c.JSON(http.StatusOK, gin.H{"ok": true, "order": ord})
}

func handleMatchOrder(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.trade")
	if !ok {
		return
	}
	orderID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || orderID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_order_id"})
		return
	}
	var in struct {
		Taker string `json:"taker"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json", "detail": err.Error()})
		return
	}

	tenantID := resolveTenantID(c, claims, 0)
	reclaimExpiredReservations(c.Request.Context(), db, tenantID)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	orderRepo := pform.NewTenantRepo[DexOrder](db)
	ordCheck, err := orderRepo.Find(tctx, orderID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "order_not_found"})
		return
	}

	var takerFormatted string
	if ordCheck.Chain == "solana" {
		pub, dErr := decodeBase58(in.Taker)
		if dErr != nil || len(pub) != 32 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_taker_address"})
			return
		}
		takerFormatted = strings.TrimSpace(in.Taker)
	} else {
		cs, csErr := eip55Checksum(in.Taker)
		if csErr != nil || strings.EqualFold(cs, zeroEVMAddress) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_taker_address"})
			return
		}
		takerFormatted = cs
	}

	if !isZeroTakerAddress(ordCheck.Chain, ordCheck.Taker) && !equalAddress(ordCheck.Chain, ordCheck.Taker, takerFormatted) {
		c.JSON(http.StatusForbidden, gin.H{"error": "taker_not_authorized", "expectedTaker": ordCheck.Taker})
		return
	}

	now := time.Now().UTC()
	nowUnix := now.Unix()
	if ordCheck.Expiry <= nowUnix {
		_ = orderRepo.Updates(tctx, ordCheck.ID, map[string]any{"status": "expired", "updated_at": now})
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_expired"})
		return
	}

	calldata, err := encodeFulfillOrderCalldata(*ordCheck)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "encode_fulfill_calldata_failed", "detail": err.Error()})
		return
	}

	var createdFill DexFill
	fillUID := randomFillUID()
	expiresAt := now.Add(defaultMatchReservationTTL)

	txErr := pform.Transaction(c.Request.Context(), db, func(tx *gorm.DB) error {
		res := tx.Model(&DexOrder{}).
			Where("tenant_id = ? AND id = ? AND status = ? AND expiry > ?", tenantID, orderID, "open", nowUnix).
			Updates(map[string]any{"status": "reserved", "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("conflict_not_open")
		}

		fillTxRepo := pform.NewTenantRepo[DexFill](db).WithTx(tx)
		createdFill = DexFill{
			TenantID:         tenantID,
			FillUID:          fillUID,
			OrderID:          ordCheck.ID,
			OrderHash:        ordCheck.OrderHash,
			Maker:            ordCheck.Maker,
			Taker:            takerFormatted,
			TakerUserID:      claims.UserId,
			SettlementTo:     ordCheck.VerifyingContract,
			UnsignedCalldata: calldata,
			TxHash:           "",
			Status:           "awaiting_wallet_sig",
			ExpiresAt:        expiresAt,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		return fillTxRepo.Create(tctx, &createdFill)
	})
	if txErr != nil {
		if txErr.Error() == "conflict_not_open" {
			latest, _ := orderRepo.Find(tctx, orderID)
			st := "unknown"
			if latest != nil {
				st = latest.Status
			}
			c.JSON(http.StatusConflict, gin.H{
				"error":  "order_not_available",
				"status": st,
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": txErr.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"nonCustodial":    true,
		"fillId":          createdFill.ID,
		"fillUid":         createdFill.FillUID,
		"orderId":         ordCheck.ID,
		"orderHash":       ordCheck.OrderHash,
		"chain":           ordCheck.Chain,
		"chainId":         ordCheck.ChainID,
		"to":              ordCheck.VerifyingContract,
		"value":           "0",
		"data":            calldata,
		"allowanceTarget": ordCheck.VerifyingContract,
		"makerSignature":  ordCheck.Signature,
		"expiresAt":       expiresAt.Format(time.RFC3339),
		"fill":            createdFill,
		"tx": gin.H{
			"chain":           ordCheck.Chain,
			"chainId":         ordCheck.ChainID,
			"to":              ordCheck.VerifyingContract,
			"value":           "0",
			"data":            calldata,
			"allowanceTarget": ordCheck.VerifyingContract,
		},
	})
}

func handleListFills(c *gin.Context, db *gorm.DB) {
	claims, ok := requireScope(c, "dex.read", "dex.trade")
	if !ok {
		return
	}
	tenantID := resolveTenantID(c, claims, 0)
	reclaimExpiredReservations(c.Request.Context(), db, tenantID)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	fillRepo := pform.NewTenantRepo[DexFill](db)
	fills, err := fillRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("id DESC").Limit(100)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"fills": fills})
}

func handleConfirmFillSettlement(c *gin.Context, db *gorm.DB, pfc *pfclient.Client) {
	claims, ok := requireScope(c, "dex.trade")
	if !ok {
		return
	}
	idParam := strings.TrimSpace(c.Param("id"))
	var in struct {
		TxHash  string `json:"txHash"`
		TxHash2 string `json:"tx_hash"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json"})
		return
	}
	txHash := strings.TrimSpace(in.TxHash)
	if txHash == "" {
		txHash = strings.TrimSpace(in.TxHash2)
	}
	if len(txHash) < 10 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_tx_hash"})
		return
	}

	tenantID := resolveTenantID(c, claims, 0)
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	fillRepo := pform.NewTenantRepo[DexFill](db)
	orderRepo := pform.NewTenantRepo[DexOrder](db)

	var fill *DexFill
	var err error
	if numID, pErr := strconv.ParseInt(idParam, 10, 64); pErr == nil && numID > 0 {
		fill, err = fillRepo.Find(tctx, numID)
	} else {
		fill, err = fillRepo.FirstWhere(tctx, "fill_uid = ?", idParam)
	}
	if err != nil || fill == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "fill_not_found"})
		return
	}
	if fill.Status == "settled" {
		ord, _ := orderRepo.Find(tctx, fill.OrderID)
		c.JSON(http.StatusOK, gin.H{"ok": true, "fill": fill, "order": ord})
		return
	}
	if fill.Status != "awaiting_wallet_sig" && fill.Status != "submitted" {
		c.JSON(http.StatusConflict, gin.H{"error": "fill_not_confirmable", "status": fill.Status})
		return
	}
	if claims.Role != "admin" && fill.TakerUserID > 0 && claims.UserId > 0 && fill.TakerUserID != claims.UserId {
		c.JSON(http.StatusForbidden, gin.H{"error": "not_fill_taker"})
		return
	}

	now := time.Now().UTC()
	err = pform.Transaction(c.Request.Context(), db, func(tx *gorm.DB) error {
		if err := fillRepo.WithTx(tx).Updates(tctx, fill.ID, map[string]any{
			"tx_hash":    txHash,
			"status":     "settled",
			"updated_at": now,
		}); err != nil {
			return err
		}
		return orderRepo.WithTx(tx).Updates(tctx, fill.OrderID, map[string]any{
			"status":     "settled",
			"updated_at": now,
		})
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	fill.TxHash = txHash
	fill.Status = "settled"
	fill.UpdatedAt = now
	settledOrder, _ := orderRepo.Find(tctx, fill.OrderID)

	rctx := requestContextWithTrace(c, claims)
	if pfc != nil {
		_ = pfc.AuditRecord(rctx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-dex",
			Actor:    actorLabel(claims),
			Action:   "dex.order.settled",
			Target:   fill.OrderHash,
			Detail:   fmt.Sprintf("fillUid=%s taker=%s txHash=%s", fill.FillUID, fill.Taker, txHash),
			IP:       c.ClientIP(),
		})
		_ = pfc.RealtimePush(rctx, pfclient.RealtimePushRequest{
			TenantID: tenantID,
			Topic:    "dex",
			Event:    "dex.order.settled",
			Data: map[string]any{
				"fillId":    fill.ID,
				"fillUid":   fill.FillUID,
				"orderId":   fill.OrderID,
				"orderHash": fill.OrderHash,
				"maker":     fill.Maker,
				"taker":     fill.Taker,
				"txHash":    txHash,
				"status":    "settled",
			},
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":           true,
		"nonCustodial": true,
		"status":       "settled",
		"fill":         fill,
		"order":        settledOrder,
	})
}
