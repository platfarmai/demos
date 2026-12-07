// handlers.go — 收款 · 付款 · 退款 · 查单核心状态机、异步回调验签入账、托管收银台与底座协同。
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfnet"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"platfarm/svc-pay/channel"
)

type paySigCtxKey struct{}

type paySigRoundTripper struct {
	base http.RoundTripper
}

func (rt *paySigRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if sig, _ := req.Context().Value(paySigCtxKey{}).(string); sig != "" {
		req = req.Clone(req.Context())
		req.Header.Set("X-PF-Pay-Signature", sig)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func withPayWebhookSignature(ctx context.Context, sig string) context.Context {
	if sig == "" {
		return ctx
	}
	return context.WithValue(ctx, paySigCtxKey{}, sig)
}

func buildPayWebhookSignature(payload []byte) string {
	secret := strings.TrimSpace(os.Getenv("PAY_WEBHOOK_SECRET"))
	if secret == "" {
		return ""
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(payload)
	return fmt.Sprintf("t=%s,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

func isSandboxEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PAY_SANDBOX"))) {
	case "on", "true", "1":
		return true
	default:
		return false
	}
}

func isRelativeGatewayWebhookPath(raw string) bool {
	p := strings.TrimSpace(raw)
	return strings.HasPrefix(p, "/api/") &&
		!strings.HasPrefix(p, "//") &&
		!strings.HasPrefix(p, "/\\") &&
		!strings.ContainsAny(p, "\r\n\t")
}

func validatePayNotifyURL(raw string) error {
	u := strings.TrimSpace(raw)
	if u == "" {
		return nil
	}
	if isRelativeGatewayWebhookPath(u) {
		return nil
	}
	lower := strings.ToLower(u)
	allowLocal := os.Getenv("PFNET_ALLOW_LOCAL_TEST") == "1" || os.Getenv("PF_ALLOW_LOCAL_WEBHOOKS") == "1"
	if !strings.HasPrefix(lower, "https://") && !(allowLocal && strings.HasPrefix(lower, "http://")) {
		return errors.New("notifyUrl must be a relative /api/... gateway path or an external https:// URL")
	}
	return pfnet.ValidateExternalURL(u)
}

type payService struct {
	db    *gorm.DB
	box   *secretBox
	pfc   *pfclient.Client
	extHC *http.Client
}

func newPayService(ormDB *gorm.DB) *payService {
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   os.Getenv("GATEWAY_URL"),
		AuthURL:      os.Getenv("AUTH_URL"),
		ClientID:     os.Getenv("PF_CLIENT_ID"),
		ClientSecret: os.Getenv("PF_CLIENT_SECRET"),
		StaticToken:  os.Getenv("PF_SERVICE_TOKEN"),
		HTTPClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &paySigRoundTripper{base: http.DefaultTransport},
		},
	})
	return &payService{
		db:    ormDB,
		box:   mustInitSecretBox(ormDB),
		pfc:   pfc,
		extHC: pfnet.NewSafeExternalClient(8 * time.Second),
	}
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s%s%s", prefix, time.Now().UTC().Format("20060102150405"), hex.EncodeToString(b))
}

func publicBaseURL(c *gin.Context) string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("PAY_PUBLIC_BASE")), "/"); v != "" {
		return v
	}
	scheme := "http"
	if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if host == "" {
		host = c.Request.Host
	}
	if host == "" {
		host = "localhost:18000"
	}
	return scheme + "://" + host
}

func callerTag(claims *Claims, c *gin.Context) string {
	if claims == nil {
		return "anonymous"
	}
	switch claims.TokenType {
	case "service":
		return "svc:" + claims.Svc
	case "app":
		if ak := strings.TrimSpace(c.GetHeader("X-PF-App-Key")); ak != "" {
			return "app:" + ak
		}
		return "app"
	default:
		return "user:" + claims.Username
	}
}

func canOperateAdmin(claims *Claims) bool {
	return claims != nil && claims.Role == "admin"
}

func canTransfer(claims *Claims) bool {
	if claims == nil {
		return false
	}
	if claims.Role == "admin" {
		return true
	}
	return claims.HasScope("pay.transfer.write") || claims.HasScope("svc-pay:pay.transfer.write")
}

// loadChannelForUse 读取并解密某租户的渠道配置；sandbox 仅在显式开启 PAY_SANDBOX=on|true|1 时允许使用。
func (s *payService) loadChannelForUse(ctx context.Context, tenantID int, ifCode string) (channel.Driver, map[string]string, error) {
	ifCode = strings.ToLower(strings.TrimSpace(ifCode))
	if ifCode == "sandbox" && !isSandboxEnabled() {
		return nil, nil, fmt.Errorf("支付渠道 sandbox 默认已关闭（需配置 PAY_SANDBOX=on 开启）")
	}
	drv, err := channel.Get(ifCode)
	if err != nil {
		return nil, nil, err
	}
	var row PayChannelConfig
	qErr := s.db.WithContext(ctx).Where("tenant_id = ? AND if_code = ?", tenantID, ifCode).First(&row).Error
	if qErr != nil {
		if drv.Meta().ParamsOptional && isSandboxEnabled() {
			return drv, map[string]string{}, nil
		}
		return nil, nil, fmt.Errorf("支付渠道 %s 尚未配置", ifCode)
	}
	if !row.Enabled {
		return nil, nil, fmt.Errorf("支付渠道 %s 已停用", ifCode)
	}
	return drv, s.box.openMap(row.ConfigCipher), nil
}

// ── 1. 收款下单、查单、同步、关单 ─────────────────────────────

type createOrderReq struct {
	MchOrderNo    string            `json:"mchOrderNo"`
	IfCode        string            `json:"ifCode"`
	BizOrderNo    string            `json:"bizOrderNo"`
	Channel       string            `json:"channel"`
	WayCode       string            `json:"wayCode"`
	Amount        int64             `json:"amount"`
	Currency      string            `json:"currency"`
	Subject       string            `json:"subject"`
	Body          string            `json:"body"`
	NotifyURL     string            `json:"notifyUrl"`
	ReturnURL     string            `json:"returnUrl"`
	TopupTenantID *int              `json:"topupTenantId"`
	ExpireMinutes int               `json:"expireMinutes"`
	Extra         map[string]string `json:"extra"`
}

func (s *payService) handleCreateOrder() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.write")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var in createOrderReq
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}
		in.MchOrderNo = nonEmptyStr(in.MchOrderNo, in.BizOrderNo)
		in.IfCode = strings.ToLower(nonEmptyStr(in.IfCode, in.Channel))
		in.NotifyURL = strings.TrimSpace(in.NotifyURL)
		if in.MchOrderNo == "" || in.IfCode == "" || in.Amount <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "mchOrderNo, ifCode and positive amount are required"})
			return
		}
		if err := validatePayNotifyURL(in.NotifyURL); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid notifyUrl: " + err.Error()})
			return
		}
		if in.TopupTenantID != nil && *in.TopupTenantID >= 0 {
			isPureService := claims.TokenType == "service" && claims.CallerSvc == ""
			if !claims.IsSuperAdmin() && !isPureService && *in.TopupTenantID != claims.TenantId {
				c.JSON(http.StatusForbidden, gin.H{"error": "non-superadmin can only set topupTenantId to own tenantId"})
				return
			}
		}

		// 幂等重入检查：同租户相同 mchOrderNo 返回已有单据（金额/渠道不一致报 409）
		var existing PayOrder
		if err := s.db.WithContext(c.Request.Context()).
			Where("tenant_id = ? AND mch_order_no = ?", claims.TenantId, in.MchOrderNo).
			First(&existing).Error; err == nil {
			if existing.Amount != in.Amount || existing.IfCode != in.IfCode {
				c.JSON(http.StatusConflict, gin.H{"error": "mchOrderNo already exists with different amount or channel"})
				return
			}
			c.JSON(http.StatusOK, formatOrderResp(&existing, true))
			return
		}

		drv, cfg, err := s.loadChannelForUse(c.Request.Context(), claims.TenantId, in.IfCode)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		cur := strings.ToUpper(strings.TrimSpace(in.Currency))
		if cur == "" {
			if drv.Meta().Region == "global" {
				cur = "USD"
			} else {
				cur = "CNY"
			}
		}
		expMin := in.ExpireMinutes
		if expMin <= 0 || expMin > 1440 {
			expMin = 30
		}
		expireAt := time.Now().UTC().Add(time.Duration(expMin) * time.Minute)
		orderNo := newID("PO")
		topupTID := -1
		if in.TopupTenantID != nil && *in.TopupTenantID >= 0 {
			topupTID = *in.TopupTenantID
		}
		pubBase := publicBaseURL(c)
		channelWebhook := fmt.Sprintf("%s/api/pay/notify/%s/%d", pubBase, in.IfCode, claims.TenantId)

		res, err := drv.Pay(c.Request.Context(), channel.PayInput{
			OrderNo:    orderNo,
			WayCode:    strings.TrimSpace(in.WayCode),
			Amount:     in.Amount,
			Currency:   cur,
			Subject:    strings.TrimSpace(in.Subject),
			Body:       strings.TrimSpace(in.Body),
			ClientIP:   c.ClientIP(),
			NotifyURL:  channelWebhook,
			ReturnURL:  strings.TrimSpace(in.ReturnURL),
			ExpireAt:   expireAt,
			Extra:      in.Extra,
			Config:     cfg,
			PublicBase: pubBase,
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}

		credBytes, _ := json.Marshal(res.Credential)
		if len(credBytes) == 0 || string(credBytes) == "null" {
			credBytes = []byte("{}")
		}
		notifyState := "NONE"
		if strings.TrimSpace(in.NotifyURL) != "" {
			notifyState = "PENDING"
		}
		ord := &PayOrder{
			OrderNo:        orderNo,
			TenantID:       claims.TenantId,
			Caller:         callerTag(claims, c),
			MchOrderNo:     in.MchOrderNo,
			IfCode:         in.IfCode,
			WayCode:        strings.TrimSpace(in.WayCode),
			Amount:         in.Amount,
			Currency:       cur,
			Subject:        strings.TrimSpace(in.Subject),
			Body:           strings.TrimSpace(in.Body),
			State:          channel.StateWaiting,
			ChannelOrderNo: res.ChannelOrderNo,
			PayURL:         res.PayURL,
			CredentialJSON: string(credBytes),
			NotifyURL:      strings.TrimSpace(in.NotifyURL),
			ReturnURL:      strings.TrimSpace(in.ReturnURL),
			TopupTenantID:  topupTID,
			NotifyState:    notifyState,
			ClientIP:       c.ClientIP(),
			ExpireAt:       expireAt,
		}
		if err := s.db.WithContext(c.Request.Context()).Create(ord).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "persist order failed"})
			return
		}
		c.JSON(http.StatusOK, formatOrderResp(ord, false))
	}
}

func (s *payService) findOrder(ctx context.Context, tenantID int, no string) (*PayOrder, error) {
	var ord PayOrder
	err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND (order_no = ? OR mch_order_no = ?)", tenantID, no, no).
		First(&ord).Error
	if err != nil {
		return nil, err
	}
	return &ord, nil
}

func (s *payService) handleQueryOrder() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.read")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		ord, err := s.findOrder(c.Request.Context(), claims.TenantId, strings.TrimSpace(c.Param("no")))
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
			return
		}
		if c.Query("sync") == "1" && ord.State == channel.StateWaiting {
			_ = s.syncOrderFromUpstream(c.Request.Context(), ord)
		}
		c.JSON(http.StatusOK, formatOrderResp(ord, false))
	}
}

func (s *payService) handleSyncOrder() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.read")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		ord, err := s.findOrder(c.Request.Context(), claims.TenantId, strings.TrimSpace(c.Param("no")))
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
			return
		}
		if err := s.syncOrderFromUpstream(c.Request.Context(), ord); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, formatOrderResp(ord, false))
	}
}

func (s *payService) syncOrderFromUpstream(ctx context.Context, ord *PayOrder) error {
	if ord.State != channel.StateWaiting {
		return nil
	}
	drv, cfg, err := s.loadChannelForUse(ctx, ord.TenantID, ord.IfCode)
	if err != nil {
		return err
	}
	res, err := drv.QueryOrder(ctx, channel.QueryOrderInput{
		OrderNo:        ord.OrderNo,
		ChannelOrderNo: ord.ChannelOrderNo,
		Amount:         ord.Amount,
		Currency:       ord.Currency,
		Config:         cfg,
	})
	if err != nil {
		return err
	}
	if res.State == channel.StateSuccess {
		return s.markOrderPaid(ctx, ord.OrderNo, res.ChannelOrderNo, res.PaidAmount)
	}
	if res.State == channel.StateClosed || res.State == channel.StateFail {
		_ = s.db.WithContext(ctx).Model(&PayOrder{}).
			Where("order_no = ? AND state = ?", ord.OrderNo, channel.StateWaiting).
			Updates(map[string]any{"state": res.State, "updated_at": time.Now().UTC()})
		ord.State = res.State
	}
	return nil
}

func (s *payService) handleCloseOrder() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.write")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		ord, err := s.findOrder(c.Request.Context(), claims.TenantId, strings.TrimSpace(c.Param("no")))
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
			return
		}
		if ord.State == channel.StateSuccess {
			c.JSON(http.StatusConflict, gin.H{"error": "order already paid, use refund instead"})
			return
		}
		if ord.State == channel.StateWaiting {
			if drv, cfg, derr := s.loadChannelForUse(c.Request.Context(), ord.TenantID, ord.IfCode); derr == nil {
				_ = drv.CloseOrder(c.Request.Context(), channel.QueryOrderInput{
					OrderNo:        ord.OrderNo,
					ChannelOrderNo: ord.ChannelOrderNo,
					Config:         cfg,
				})
			}
			_ = s.db.WithContext(c.Request.Context()).Model(&PayOrder{}).
				Where("order_no = ? AND state = ?", ord.OrderNo, channel.StateWaiting).
				Updates(map[string]any{"state": channel.StateClosed, "updated_at": time.Now().UTC()})
			ord.State = channel.StateClosed
		}
		c.JSON(http.StatusOK, formatOrderResp(ord, false))
	}
}

// markOrderPaid 在事务 + 行级排他锁内将 WAITING 推进为 SUCCESS，确保异步回调与主动查单并发时绝不重复入账/重复通知。
func (s *payService) markOrderPaid(ctx context.Context, orderNo, channelOrderNo string, reportedAmount int64) error {
	var transitioned bool
	var paidSnapshot PayOrder

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ord PayOrder
		q := tx.Where("order_no = ?", orderNo)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.First(&ord).Error; err != nil {
			return err
		}
		if ord.State == channel.StateSuccess {
			paidSnapshot = ord
			return nil
		}
		if reportedAmount > 0 && reportedAmount != ord.Amount {
			return fmt.Errorf("amount mismatch: order=%d callback=%d", ord.Amount, reportedAmount)
		}
		now := time.Now().UTC()
		updates := map[string]any{
			"state":      channel.StateSuccess,
			"paid_at":    now,
			"updated_at": now,
		}
		if channelOrderNo != "" {
			updates["channel_order_no"] = channelOrderNo
			ord.ChannelOrderNo = channelOrderNo
		}
		if err := tx.Model(&PayOrder{}).Where("order_no = ?", orderNo).Updates(updates).Error; err != nil {
			return err
		}
		ord.State = channel.StateSuccess
		ord.PaidAt = &now
		paidSnapshot = ord
		transitioned = true
		return nil
	})
	if err != nil {
		return err
	}
	if transitioned {
		go s.afterOrderPaid(paidSnapshot)
	}
	return nil
}

func (s *payService) afterOrderPaid(ord PayOrder) {
	// 1. 若绑定了底座 svc-billing 充值租户，通过认证后的 pfclient 触发幂等充值
	if ord.TopupTenantID >= 0 && s.pfc != nil {
		bctx, bcancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = s.pfc.BillingTopup(bctx, pfclient.LedgerMutationRequest{
			TenantID:       ord.TopupTenantID,
			Amount:         ord.Amount,
			Subject:        "pay:" + ord.OrderNo,
			IdempotencyKey: "pay_topup_" + ord.OrderNo,
		})
		bcancel()
	}

	// 2. 若下游业务配置了 notifyUrl：
	//    - 相对网关路径（如 /api/sub/webhook/pay、/api/catalog/webhooks/pay）经 pfclient.DoJSON 携带服务凭证与 X-PF-Pay-Signature 投递；
	//    - 外部 https:// URL 经 pfnet.ValidateExternalURL + pfnet.NewSafeExternalClient 防 SSRF 投递（绝不携带内部令牌）。
	notifyTarget := strings.TrimSpace(ord.NotifyURL)
	if notifyTarget == "" {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"event":          "pay.order.succeeded",
		"orderNo":        ord.OrderNo,
		"mchOrderNo":     ord.MchOrderNo,
		"ifCode":         ord.IfCode,
		"amount":         ord.Amount,
		"currency":       ord.Currency,
		"state":          ord.State,
		"channelOrderNo": ord.ChannelOrderNo,
		"paidAt":         ord.PaidAt,
	})
	state := "FAILED"
	if isRelativeGatewayWebhookPath(notifyTarget) {
		if s.pfc != nil {
			for attempt := 0; attempt < 3; attempt++ {
				if attempt > 0 {
					time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
				}
				sig := buildPayWebhookSignature(payload)
				wctx, wcancel := context.WithTimeout(context.Background(), 6*time.Second)
				err := s.pfc.DoJSON(withPayWebhookSignature(wctx, sig), http.MethodPost, notifyTarget, json.RawMessage(payload), nil)
				wcancel()
				if err == nil {
					state = "DELIVERED"
					break
				}
			}
		}
	} else if err := validatePayNotifyURL(notifyTarget); err == nil {
		extClient := s.extHC
		if extClient == nil {
			extClient = pfnet.NewSafeExternalClient(8 * time.Second)
		}
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
			}
			sig := buildPayWebhookSignature(payload)
			wctx, wcancel := context.WithTimeout(context.Background(), 8*time.Second)
			req, rErr := http.NewRequestWithContext(wctx, http.MethodPost, notifyTarget, bytes.NewReader(payload))
			if rErr != nil {
				wcancel()
				break
			}
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			if sig != "" {
				req.Header.Set("X-PF-Pay-Signature", sig)
			}
			resp, dErr := extClient.Do(req)
			if dErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					state = "DELIVERED"
					wcancel()
					break
				}
			}
			wcancel()
		}
	}
	_ = s.db.Model(&PayOrder{}).Where("order_no = ?", ord.OrderNo).Update("notify_state", state)
}

// ── 2. 原路退款与查退 ────────────────────────────────────────

func (s *payService) handleCreateRefund() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.refund.write")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		var in struct {
			OrderNo      string `json:"orderNo"`
			PayOrderNo   string `json:"payOrderNo"`
			MchOrderNo   string `json:"mchOrderNo"`
			MchRefundNo  string `json:"mchRefundNo"`
			Amount       int64  `json:"amount"`
			RefundAmount int64  `json:"refundAmount"`
			Reason       string `json:"reason"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}
		targetOrderKey := nonEmptyStr(in.OrderNo, in.PayOrderNo, in.MchOrderNo)
		if in.Amount <= 0 && in.RefundAmount > 0 {
			in.Amount = in.RefundAmount
		}
		in.MchRefundNo = strings.TrimSpace(in.MchRefundNo)
		if targetOrderKey == "" || in.MchRefundNo == "" || in.Amount <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "orderNo/mchOrderNo, mchRefundNo and positive amount required"})
			return
		}

		// 幂等重入检查
		var existing PayRefund
		if err := s.db.WithContext(c.Request.Context()).
			Where("tenant_id = ? AND mch_refund_no = ?", claims.TenantId, in.MchRefundNo).
			First(&existing).Error; err == nil {
			c.JSON(http.StatusOK, existing)
			return
		}

		refundNo := newID("RF")
		var ordSnapshot PayOrder

		// 阶段一：事务行锁预占可退额度（防止高并发超额退款！）
		err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			var ord PayOrder
			q := tx.Where("tenant_id = ? AND (order_no = ? OR mch_order_no = ?)", claims.TenantId, targetOrderKey, targetOrderKey)
			if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.First(&ord).Error; err != nil {
				return errors.New("order not found")
			}
			if ord.State != channel.StateSuccess {
				return errors.New("only paid SUCCESS orders can be refunded")
			}
			if ord.RefundedAmount+in.Amount > ord.Amount {
				return fmt.Errorf("refund amount exceeds remaining refundable balance (%d)", ord.Amount-ord.RefundedAmount)
			}
			if err := tx.Model(&PayOrder{}).Where("order_no = ?", ord.OrderNo).
				Update("refunded_amount", ord.RefundedAmount+in.Amount).Error; err != nil {
				return err
			}
			ref := &PayRefund{
				RefundNo:    refundNo,
				TenantID:    claims.TenantId,
				OrderNo:     ord.OrderNo,
				MchRefundNo: in.MchRefundNo,
				IfCode:      ord.IfCode,
				Amount:      in.Amount,
				Currency:    ord.Currency,
				Reason:      strings.TrimSpace(in.Reason),
				State:       channel.StateWaiting,
				Actor:       callerTag(claims, c),
			}
			ordSnapshot = ord
			return tx.Create(ref).Error
		})
		if err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}

		// 阶段二：锁外调用上游退款网关；若明确失败则回滚预占可退额度
		drv, cfg, derr := s.loadChannelForUse(c.Request.Context(), claims.TenantId, ordSnapshot.IfCode)
		var res channel.RefundResult
		if derr != nil {
			res = channel.RefundResult{State: channel.StateFail, ErrMsg: derr.Error()}
		} else {
			res, derr = drv.Refund(c.Request.Context(), channel.RefundInput{
				RefundNo:       refundNo,
				OrderNo:        ordSnapshot.OrderNo,
				ChannelOrderNo: ordSnapshot.ChannelOrderNo,
				PayAmount:      ordSnapshot.Amount,
				RefundAmount:   in.Amount,
				Currency:       ordSnapshot.Currency,
				Reason:         strings.TrimSpace(in.Reason),
				Config:         cfg,
			})
			if derr != nil {
				res = channel.RefundResult{State: channel.StateFail, ErrMsg: derr.Error()}
			}
		}

		now := time.Now().UTC()
		updates := map[string]any{
			"state":             res.State,
			"channel_refund_no": res.ChannelRefundNo,
			"err_msg":           res.ErrMsg,
		}
		if res.State == channel.StateSuccess || res.State == channel.StateFail {
			updates["completed_at"] = now
		}
		_ = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			if res.State == channel.StateFail {
				_ = tx.Model(&PayOrder{}).Where("order_no = ?", ordSnapshot.OrderNo).
					Update("refunded_amount", gorm.Expr("refunded_amount - ?", in.Amount))
			}
			return tx.Model(&PayRefund{}).Where("refund_no = ?", refundNo).Updates(updates).Error
		})

		s.emitPayAudit(claims.TenantId, callerTag(claims, c), "pay.refund.create", refundNo, fmt.Sprintf("order=%s amount=%d state=%s", ordSnapshot.OrderNo, in.Amount, res.State))

		var finalRef PayRefund
		_ = s.db.WithContext(c.Request.Context()).Where("refund_no = ?", refundNo).First(&finalRef)
		c.JSON(http.StatusOK, finalRef)
	}
}

func (s *payService) handleQueryRefund() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.read")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		no := strings.TrimSpace(c.Param("no"))
		var ref PayRefund
		if err := s.db.WithContext(c.Request.Context()).
			Where("tenant_id = ? AND (refund_no = ? OR mch_refund_no = ?)", claims.TenantId, no, no).
			First(&ref).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "refund not found"})
			return
		}
		if c.Query("sync") == "1" && ref.State == channel.StateWaiting {
			if drv, cfg, derr := s.loadChannelForUse(c.Request.Context(), ref.TenantID, ref.IfCode); derr == nil {
				if rres, qerr := drv.QueryRefund(c.Request.Context(), channel.QueryRefundInput{
					RefundNo:        ref.RefundNo,
					OrderNo:         ref.OrderNo,
					ChannelRefundNo: ref.ChannelRefundNo,
					Config:          cfg,
				}); qerr == nil && rres.State != channel.StateWaiting {
					now := time.Now().UTC()
					_ = s.db.WithContext(c.Request.Context()).Model(&PayRefund{}).Where("refund_no = ?", ref.RefundNo).
						Updates(map[string]any{"state": rres.State, "completed_at": now})
					ref.State = rres.State
				}
			}
		}
		c.JSON(http.StatusOK, ref)
	}
}

// ── 3. 付款 / 单笔转账打款 ───────────────────────────────────

func (s *payService) handleCreateTransfer() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.transfer.write")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		if !canTransfer(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin role or pay.transfer.write scope required"})
			return
		}
		var in struct {
			MchTransferNo  string `json:"mchTransferNo"`
			IfCode         string `json:"ifCode"`
			Amount         int64  `json:"amount"`
			Currency       string `json:"currency"`
			PayeeType      string `json:"payeeType"`
			PayeeAccount   string `json:"payeeAccount"`
			PayeeName      string `json:"payeeName"`
			Remark         string `json:"remark"`
			IdempotencyKey string `json:"idempotencyKey"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json"})
			return
		}
		in.MchTransferNo = strings.TrimSpace(in.MchTransferNo)
		in.IfCode = strings.ToLower(strings.TrimSpace(in.IfCode))
		in.PayeeAccount = strings.TrimSpace(in.PayeeAccount)
		idem := nonEmptyStr(in.IdempotencyKey, c.GetHeader("Idempotency-Key"), in.MchTransferNo)
		if in.MchTransferNo == "" || in.IfCode == "" || in.PayeeAccount == "" || in.Amount <= 0 || idem == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "mchTransferNo, ifCode, payeeAccount and positive amount required"})
			return
		}

		tenantScopedIdem := fmt.Sprintf("%d:%s", claims.TenantId, idem)
		var existing PayTransfer
		if err := s.db.WithContext(c.Request.Context()).
			Where("tenant_id = ? AND (idempotency_key = ? OR mch_transfer_no = ?)", claims.TenantId, tenantScopedIdem, in.MchTransferNo).
			First(&existing).Error; err == nil {
			c.JSON(http.StatusOK, existing)
			return
		}

		drv, cfg, err := s.loadChannelForUse(c.Request.Context(), claims.TenantId, in.IfCode)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if !drv.Meta().SupportsPayout {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("渠道 %s 不支持单笔转账打款", in.IfCode)})
			return
		}
		cur := strings.ToUpper(nonEmptyStr(in.Currency, "CNY"))
		if drv.Meta().Region == "global" && in.Currency == "" {
			cur = "USD"
		}

		transferNo := newID("TR")
		tr := &PayTransfer{
			TransferNo:     transferNo,
			TenantID:       claims.TenantId,
			MchTransferNo:  in.MchTransferNo,
			IfCode:         in.IfCode,
			Amount:         in.Amount,
			Currency:       cur,
			PayeeType:      strings.TrimSpace(in.PayeeType),
			PayeeAccount:   in.PayeeAccount,
			PayeeName:      strings.TrimSpace(in.PayeeName),
			Remark:         strings.TrimSpace(in.Remark),
			State:          channel.StateWaiting,
			IdempotencyKey: tenantScopedIdem,
			Actor:          callerTag(claims, c),
		}
		if err := s.db.WithContext(c.Request.Context()).Create(tr).Error; err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "duplicate transfer request"})
			return
		}

		res, derr := drv.Transfer(c.Request.Context(), channel.TransferInput{
			TransferNo:   transferNo,
			Amount:       in.Amount,
			Currency:     cur,
			PayeeType:    tr.PayeeType,
			PayeeAccount: tr.PayeeAccount,
			PayeeName:    tr.PayeeName,
			Remark:       tr.Remark,
			Config:       cfg,
		})
		if derr != nil {
			res = channel.TransferResult{State: channel.StateFail, ErrMsg: derr.Error()}
		}
		now := time.Now().UTC()
		updates := map[string]any{
			"state":               res.State,
			"channel_transfer_no": res.ChannelTransferNo,
			"err_msg":             res.ErrMsg,
		}
		if res.State != channel.StateWaiting {
			updates["completed_at"] = now
		}
		_ = s.db.WithContext(c.Request.Context()).Model(&PayTransfer{}).Where("transfer_no = ?", transferNo).Updates(updates)
		s.emitPayAudit(claims.TenantId, tr.Actor, "pay.transfer.create", transferNo, fmt.Sprintf("to=%s amount=%d %s state=%s", tr.PayeeAccount, tr.Amount, tr.Currency, res.State))

		_ = s.db.WithContext(c.Request.Context()).Where("transfer_no = ?", transferNo).First(tr)
		c.JSON(http.StatusOK, tr)
	}
}

func (s *payService) handleQueryTransfer() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.read")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		no := strings.TrimSpace(c.Param("no"))
		var tr PayTransfer
		if err := s.db.WithContext(c.Request.Context()).
			Where("tenant_id = ? AND (transfer_no = ? OR mch_transfer_no = ?)", claims.TenantId, no, no).
			First(&tr).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
			return
		}
		if c.Query("sync") == "1" && tr.State == channel.StateWaiting {
			if drv, cfg, derr := s.loadChannelForUse(c.Request.Context(), tr.TenantID, tr.IfCode); derr == nil {
				if tres, qerr := drv.QueryTransfer(c.Request.Context(), channel.QueryTransferInput{
					TransferNo:        tr.TransferNo,
					ChannelTransferNo: tr.ChannelTransferNo,
					Config:            cfg,
				}); qerr == nil && tres.State != channel.StateWaiting {
					now := time.Now().UTC()
					_ = s.db.WithContext(c.Request.Context()).Model(&PayTransfer{}).Where("transfer_no = ?", tr.TransferNo).
						Updates(map[string]any{"state": tres.State, "completed_at": now})
					tr.State = tres.State
				}
			}
		}
		c.JSON(http.StatusOK, tr)
	}
}

func (s *payService) handleSummary() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, err := v1Identity(c, "pay.order.read")
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, s.computeSummary(c.Request.Context(), claims.TenantId))
	}
}

func (s *payService) computeSummary(ctx context.Context, tenantID int) gin.H {
	type chAgg struct {
		IfCode         string `gorm:"column:if_code" json:"ifCode"`
		Currency       string `gorm:"column:currency" json:"currency"`
		PaidCount      int64  `gorm:"column:paid_count" json:"paidCount"`
		PaidAmount     int64  `gorm:"column:paid_amount" json:"paidAmount"`
		RefundedAmount int64  `gorm:"column:refunded_amount" json:"refundedAmount"`
	}
	byChannel := make([]chAgg, 0)
	_ = s.db.WithContext(ctx).
		Table((PayOrder{}).TableName()).
		Select("if_code, currency, COUNT(*) AS paid_count, COALESCE(SUM(amount),0) AS paid_amount, COALESCE(SUM(refunded_amount),0) AS refunded_amount").
		Where("tenant_id = ? AND state = ?", tenantID, channel.StateSuccess).
		Group("if_code, currency").
		Scan(&byChannel).Error

	var trTotal int64
	_ = s.db.WithContext(ctx).
		Table((PayTransfer{}).TableName()).
		Select("COALESCE(SUM(amount),0)").
		Where("tenant_id = ? AND state = ?", tenantID, channel.StateSuccess).
		Scan(&trTotal).Error

	return gin.H{
		"byChannel":      byChannel,
		"transferAmount": trTotal,
	}
}

// ── 4. 公开渠道回调与托管收银台 ──────────────────────────────

func (s *payService) handleChannelWebhook() gin.HandlerFunc {
	return func(c *gin.Context) {
		ifCode := strings.ToLower(strings.TrimSpace(c.Param("ifCode")))
		tid, _ := strconv.Atoi(c.DefaultQuery("tenantId", c.Param("tenantId")))

		drv, cfg, err := s.loadChannelForUse(c.Request.Context(), tid, ifCode)
		if err != nil {
			c.String(http.StatusBadRequest, err.Error())
			return
		}
		ev, err := drv.ParseNotify(c.Request, cfg)
		if err != nil {
			c.String(http.StatusUnauthorized, "signature verify failed: "+err.Error())
			return
		}
		if ev.Kind == "pay" && ev.OrderNo != "" && ev.State == channel.StateSuccess {
			if err := s.markOrderPaid(c.Request.Context(), ev.OrderNo, ev.ChannelNo, ev.Amount); err != nil {
				if strings.Contains(err.Error(), "amount mismatch") || errors.Is(err, gorm.ErrRecordNotFound) {
					c.String(http.StatusBadRequest, err.Error())
					return
				}
				c.String(http.StatusInternalServerError, err.Error())
				return
			}
		}
		status := ev.AckStatus
		if status == 0 {
			status = http.StatusOK
		}
		ct := ev.AckContentType
		if ct == "" {
			ct = "text/plain; charset=utf-8"
		}
		c.Data(status, ct, []byte(ev.AckBody))
	}
}

func (s *payService) handleCheckoutPage() gin.HandlerFunc {
	return func(c *gin.Context) {
		orderNo := strings.TrimSpace(c.Param("orderNo"))
		var ord PayOrder
		if err := s.db.WithContext(c.Request.Context()).Where("order_no = ?", orderNo).First(&ord).Error; err != nil {
			c.String(http.StatusNotFound, "订单不存在")
			return
		}
		amtStr := channel.FormatMinorToDecimal(ord.Amount, ord.Currency)
		badge := ord.State
		actions := ""
		if ord.State == channel.StateWaiting && ord.IfCode == "sandbox" && isSandboxEnabled() {
			actions = fmt.Sprintf(`
			<form method="post" action="/api/pay/checkout/%s" style="display:flex;gap:12px;margin-top:20px;">
				<button name="action" value="pay" style="flex:1;padding:12px;border:0;border-radius:8px;background:#16a34a;color:#fff;font-weight:600;cursor:pointer;">✅ 模拟支付成功 (%s %s)</button>
				<button name="action" value="cancel" style="padding:12px 18px;border:1px solid #cbd5e1;border-radius:8px;background:#fff;cursor:pointer;">取消关单</button>
			</form>`, html.EscapeString(ord.OrderNo), html.EscapeString(ord.Currency), html.EscapeString(amtStr))
		} else if ord.State == channel.StateWaiting && ord.PayURL != "" && !strings.Contains(ord.PayURL, "/api/pay/checkout/") {
			actions = fmt.Sprintf(`<div style="margin-top:18px;padding:12px;background:#f8fafc;border-radius:8px;word-break:break-all;font-family:monospace;font-size:13px;">支付链接 / 二维码串：%s</div>`, html.EscapeString(ord.PayURL))
		}
		if ord.ReturnURL != "" && ord.State == channel.StateSuccess {
			actions += fmt.Sprintf(`<p style="margin-top:16px;"><a href="%s" style="color:#2563eb;">返回商户页面 →</a></p>`, html.EscapeString(ord.ReturnURL))
		}

		page := fmt.Sprintf(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>收银台 - %s</title></head>
		<body style="margin:0;font-family:system-ui,-apple-system,sans-serif;background:#f1f5f9;display:flex;justify-content:center;padding:48px 16px;">
		<div style="background:#fff;max-width:460px;width:100%%;border-radius:14px;padding:28px;box-shadow:0 10px 25px rgba(15,23,42,.06);">
			<div style="font-size:13px;color:#64748b;">PlatFarm 统一收银台 · %s</div>
			<h2 style="margin:8px 0 4px;font-size:28px;">%s %s</h2>
			<div style="color:#334155;margin-bottom:16px;">%s</div>
			<div style="border-top:1px solid #e2e8f0;padding-top:14px;font-size:13px;color:#475569;line-height:1.8;">
				<div>平台单号：<code>%s</code></div>
				<div>商户单号：<code>%s</code></div>
				<div>当前状态：<strong>%s</strong></div>
			</div>
			%s
		</div></body></html>`,
			html.EscapeString(ord.OrderNo),
			html.EscapeString(strings.ToUpper(ord.IfCode)),
			html.EscapeString(ord.Currency),
			html.EscapeString(amtStr),
			html.EscapeString(nonEmptyStr(ord.Subject, "订单收款")),
			html.EscapeString(ord.OrderNo),
			html.EscapeString(ord.MchOrderNo),
			html.EscapeString(badge),
			actions,
		)
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(page))
	}
}

func (s *payService) handleSandboxAction() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isSandboxEnabled() {
			c.JSON(http.StatusForbidden, gin.H{"error": "sandbox disabled"})
			return
		}
		orderNo := strings.TrimSpace(c.Param("orderNo"))
		var ord PayOrder
		if err := s.db.WithContext(c.Request.Context()).Where("order_no = ?", orderNo).First(&ord).Error; err != nil || ord.IfCode != "sandbox" {
			c.String(http.StatusNotFound, "sandbox order not found")
			return
		}
		action := strings.TrimSpace(nonEmptyStr(c.PostForm("action"), c.Query("action")))
		if action == "pay" {
			_ = s.markOrderPaid(c.Request.Context(), ord.OrderNo, "sbx_paid_"+ord.OrderNo, ord.Amount)
		} else if action == "cancel" && ord.State == channel.StateWaiting {
			_ = s.db.WithContext(c.Request.Context()).Model(&PayOrder{}).
				Where("order_no = ? AND state = ?", ord.OrderNo, channel.StateWaiting).
				Update("state", channel.StateClosed)
		}
		c.Redirect(http.StatusSeeOther, "/api/pay/checkout/"+ord.OrderNo)
	}
}

func formatOrderResp(ord *PayOrder, deduplicated bool) gin.H {
	var cred map[string]any
	_ = json.Unmarshal([]byte(ord.CredentialJSON), &cred)
	return gin.H{
		"orderNo":        ord.OrderNo,
		"mchOrderNo":     ord.MchOrderNo,
		"ifCode":         ord.IfCode,
		"wayCode":        ord.WayCode,
		"amount":         ord.Amount,
		"amountDecimal":  channel.FormatMinorToDecimal(ord.Amount, ord.Currency),
		"refundedAmount": ord.RefundedAmount,
		"currency":       ord.Currency,
		"subject":        ord.Subject,
		"state":          ord.State,
		"channelOrderNo": ord.ChannelOrderNo,
		"payUrl":         ord.PayURL,
		"credential":     cred,
		"deduplicated":   deduplicated,
		"expireAt":       ord.ExpireAt,
		"paidAt":         ord.PaidAt,
		"createdAt":      ord.CreatedAt,
	}
}

func (s *payService) emitPayAudit(tenantID int, actor, action, target, detail string) {
	go func() {
		if s.pfc == nil {
			return
		}
		actx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		_ = s.pfc.AuditRecord(actx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-pay",
			Actor:    actor,
			Action:   action,
			Target:   target,
			Detail:   detail,
		})
	}()
}

func nonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
