// paypal.go — PayPal Orders v2 & Payouts 国际收付渠道驱动。
package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

func init() { Register(&paypalDriver{}) }

type paypalDriver struct{}

func (*paypalDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "paypal",
		Title:          "PayPal 国际钱包",
		Region:         "global",
		Desc:           "基于 PayPal Orders v2 收款自动捕获（Capture）、原路退款与 Payouts 邮箱打款。",
		Ways:           []string{"PAYPAL_CHECKOUT"},
		SupportsPayout: true,
		Fields: []FieldSpec{
			{Key: "client_id", Label: "Client ID", Required: true, Hint: "PayPal Developer Dashboard → Apps & Credentials 获取"},
			{Key: "client_secret", Label: "Client Secret", Required: true, Secret: true, Hint: "与 Client ID 配对的密钥，AES-GCM 加密存储"},
			{Key: "webhook_id", Label: "Webhook ID（选填）", Hint: "配置后调用 PayPal verify-webhook-signature 验签，并叠加 Orders v2 主动查单复核"},
			{Key: "env", Label: "运行环境 (live / sandbox)", Placeholder: "live", Hint: "填 sandbox 连 api-m.sandbox.paypal.com，默认 live 连正式环境"},
			{Key: "api_base", Label: "自定义 API 地址（选填）", Placeholder: "留空按 env 自动选择"},
		},
	}
}

func paypalBase(cfg map[string]string) string {
	if v := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/"); v != "" {
		return v
	}
	if strings.EqualFold(strings.TrimSpace(cfg["env"]), "sandbox") {
		return "https://api-m.sandbox.paypal.com"
	}
	return "https://api-m.paypal.com"
}

func paypalAccessToken(ctx context.Context, cfg map[string]string) (string, error) {
	cid := strings.TrimSpace(cfg["client_id"])
	sec := strings.TrimSpace(cfg["client_secret"])
	if cid == "" || sec == "" {
		return "", fmt.Errorf("paypal client_id / client_secret 未配置")
	}
	target := paypalBase(cfg) + "/v1/oauth2/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(cid, sec)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := HTTPClientForURL(target).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode >= 300 || out.AccessToken == "" {
		return "", fmt.Errorf("paypal oauth HTTP %d", resp.StatusCode)
	}
	return out.AccessToken, nil
}

func paypalJSON(ctx context.Context, cfg map[string]string, method, path string, body any, reqID string) (int, []byte, error) {
	tok, err := paypalAccessToken(ctx, cfg)
	if err != nil {
		return 0, nil, err
	}
	target := paypalBase(cfg) + path
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if reqID != "" {
		req.Header.Set("PayPal-Request-Id", reqID)
	}
	resp, err := HTTPClientForURL(target).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, raw, err
}

func (p *paypalDriver) Pay(ctx context.Context, in PayInput) (PayResult, error) {
	cur := strings.ToUpper(nonEmpty(in.Currency, "USD"))
	retURL := nonEmpty(in.ReturnURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/checkout/"+in.OrderNo+"?status=return")
	cancelURL := strings.TrimRight(in.PublicBase, "/") + "/api/pay/checkout/" + in.OrderNo + "?status=cancel"

	payload := map[string]any{
		"intent": "CAPTURE",
		"purchase_units": []map[string]any{
			{
				"reference_id": in.OrderNo,
				"custom_id":    in.OrderNo,
				"description":  nonEmpty(in.Subject, "Order "+in.OrderNo),
				"amount": map[string]string{
					"currency_code": cur,
					"value":         FormatMinorToDecimal(in.Amount, cur),
				},
			},
		},
		"application_context": map[string]string{
			"return_url": retURL,
			"cancel_url": cancelURL,
		},
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodPost, "/v2/checkout/orders", payload, "pay_"+in.OrderNo)
	if err != nil {
		return PayResult{}, err
	}
	var out struct {
		ID    string `json:"id"`
		Links []struct {
			Href string `json:"href"`
			Rel  string `json:"rel"`
		} `json:"links"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.ID == "" {
		return PayResult{}, fmt.Errorf("paypal create order HTTP %d: %s", status, string(raw))
	}
	var approveURL string
	for _, l := range out.Links {
		if l.Rel == "approve" || l.Rel == "payer-action" {
			approveURL = l.Href
			break
		}
	}
	return PayResult{
		State:          StateWaiting,
		ChannelOrderNo: out.ID,
		PayURL:         approveURL,
		Credential:     map[string]string{"paypalOrderId": out.ID, "approveUrl": approveURL},
	}, nil
}

func (p *paypalDriver) QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error) {
	if in.ChannelOrderNo == "" {
		return PayResult{State: StateWaiting}, nil
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodGet, "/v2/checkout/orders/"+url.PathEscape(in.ChannelOrderNo), nil, "")
	if err != nil || status >= 500 {
		return PayResult{State: StateWaiting}, err
	}
	var ord paypalOrderDetail
	_ = json.Unmarshal(raw, &ord)
	if ord.Status == "APPROVED" {
		// 自动执行 Capture 入账
		cStatus, cRaw, cerr := paypalJSON(ctx, in.Config, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(ord.ID)+"/capture", map[string]any{}, "cap_"+in.OrderNo)
		if cerr == nil && cStatus < 300 {
			_ = json.Unmarshal(cRaw, &ord)
		}
	}
	if ord.Status == "COMPLETED" {
		capID, paidMinor, _ := extractPayPalCompletedCapture(&ord, in.Currency)
		if capID == "" {
			capID = ord.ID
		}
		return PayResult{State: StateSuccess, ChannelOrderNo: capID, PaidAmount: paidMinor}, nil
	}
	if ord.Status == "VOIDED" {
		return PayResult{State: StateClosed, ChannelOrderNo: ord.ID}, nil
	}
	return PayResult{State: StateWaiting, ChannelOrderNo: ord.ID}, nil
}

func (*paypalDriver) CloseOrder(context.Context, QueryOrderInput) error { return nil }

func (p *paypalDriver) Refund(ctx context.Context, in RefundInput) (RefundResult, error) {
	if in.ChannelOrderNo == "" {
		return RefundResult{}, fmt.Errorf("缺少 PayPal capture_id")
	}
	cur := strings.ToUpper(nonEmpty(in.Currency, "USD"))
	payload := map[string]any{
		"invoice_id": in.RefundNo,
		"note_to_payer": nonEmpty(in.Reason, "Refund"),
		"amount": map[string]string{
			"currency_code": cur,
			"value":         FormatMinorToDecimal(in.RefundAmount, cur),
		},
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodPost, "/v2/payments/captures/"+url.PathEscape(in.ChannelOrderNo)+"/refund", payload, "ref_"+in.RefundNo)
	if err != nil {
		return RefundResult{}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"` // COMPLETED | PENDING | FAILED
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.ID == "" {
		return RefundResult{State: StateFail, ErrMsg: fmt.Sprintf("HTTP %d", status)}, nil
	}
	if out.Status == "COMPLETED" {
		return RefundResult{State: StateSuccess, ChannelRefundNo: out.ID}, nil
	}
	return RefundResult{State: StateWaiting, ChannelRefundNo: out.ID}, nil
}

func (p *paypalDriver) QueryRefund(ctx context.Context, in QueryRefundInput) (RefundResult, error) {
	if in.ChannelRefundNo == "" {
		return RefundResult{State: StateWaiting}, nil
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodGet, "/v2/payments/refunds/"+url.PathEscape(in.ChannelRefundNo), nil, "")
	if err != nil || status >= 500 {
		return RefundResult{State: StateWaiting}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Status == "COMPLETED" {
		return RefundResult{State: StateSuccess, ChannelRefundNo: out.ID}, nil
	}
	if out.Status == "FAILED" || out.Status == "CANCELLED" {
		return RefundResult{State: StateFail, ChannelRefundNo: out.ID}, nil
	}
	return RefundResult{State: StateWaiting, ChannelRefundNo: out.ID}, nil
}

func (p *paypalDriver) Transfer(ctx context.Context, in TransferInput) (TransferResult, error) {
	cur := strings.ToUpper(nonEmpty(in.Currency, "USD"))
	payload := map[string]any{
		"sender_batch_header": map[string]string{
			"sender_batch_id": in.TransferNo,
			"email_subject":   nonEmpty(in.Remark, "You have a payout"),
		},
		"items": []map[string]any{
			{
				"recipient_type": "EMAIL",
				"receiver":       in.PayeeAccount,
				"sender_item_id": in.TransferNo,
				"amount": map[string]string{
					"currency": cur,
					"value":    FormatMinorToDecimal(in.Amount, cur),
				},
			},
		},
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodPost, "/v1/payments/payouts", payload, "tr_"+in.TransferNo)
	if err != nil {
		return TransferResult{}, err
	}
	var out struct {
		BatchHeader struct {
			PayoutBatchID string `json:"payout_batch_id"`
			BatchStatus   string `json:"batch_status"`
		} `json:"batch_header"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.BatchHeader.PayoutBatchID == "" {
		return TransferResult{State: StateFail, ErrMsg: fmt.Sprintf("HTTP %d", status)}, nil
	}
	st := StateWaiting
	if out.BatchHeader.BatchStatus == "SUCCESS" {
		st = StateSuccess
	}
	return TransferResult{State: st, ChannelTransferNo: out.BatchHeader.PayoutBatchID}, nil
}

func (p *paypalDriver) QueryTransfer(ctx context.Context, in QueryTransferInput) (TransferResult, error) {
	if in.ChannelTransferNo == "" {
		return TransferResult{State: StateWaiting}, nil
	}
	status, raw, err := paypalJSON(ctx, in.Config, http.MethodGet, "/v1/payments/payouts/"+url.PathEscape(in.ChannelTransferNo), nil, "")
	if err != nil || status >= 500 {
		return TransferResult{State: StateWaiting}, err
	}
	var out struct {
		BatchHeader struct {
			PayoutBatchID string `json:"payout_batch_id"`
			BatchStatus   string `json:"batch_status"`
		} `json:"batch_header"`
	}
	_ = json.Unmarshal(raw, &out)
	switch out.BatchHeader.BatchStatus {
	case "SUCCESS":
		return TransferResult{State: StateSuccess, ChannelTransferNo: out.BatchHeader.PayoutBatchID}, nil
	case "DENIED", "CANCELED":
		return TransferResult{State: StateFail, ChannelTransferNo: out.BatchHeader.PayoutBatchID}, nil
	default:
		return TransferResult{State: StateWaiting, ChannelTransferNo: out.BatchHeader.PayoutBatchID}, nil
	}
}

type paypalMoney struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

type paypalOrderDetail struct {
	ID            string `json:"id"`
	Status        string `json:"status"` // CREATED | APPROVED | COMPLETED | VOIDED
	PurchaseUnits []struct {
		ReferenceID string      `json:"reference_id"`
		CustomID    string      `json:"custom_id"`
		Amount      paypalMoney `json:"amount"`
		Payments    struct {
			Captures []struct {
				ID       string      `json:"id"`
				Status   string      `json:"status"`
				CustomID string      `json:"custom_id"`
				Amount   paypalMoney `json:"amount"`
			} `json:"captures"`
		} `json:"payments"`
	} `json:"purchase_units"`
}

func extractPayPalCompletedCapture(ord *paypalOrderDetail, fallbackCurrency string) (capID string, paidMinor int64, customID string) {
	if ord == nil || len(ord.PurchaseUnits) == 0 {
		return "", 0, ""
	}
	pu := ord.PurchaseUnits[0]
	customID = nonEmpty(pu.CustomID, pu.ReferenceID)
	cur := nonEmpty(pu.Amount.CurrencyCode, fallbackCurrency)
	if len(pu.Payments.Captures) > 0 {
		for _, c := range pu.Payments.Captures {
			if strings.EqualFold(c.Status, "COMPLETED") {
				capID = c.ID
				if customID == "" {
					customID = c.CustomID
				}
				cCur := nonEmpty(c.Amount.CurrencyCode, cur)
				if c.Amount.Value != "" {
					if amt, err := ParseDecimalToMinor(c.Amount.Value, cCur); err == nil {
						paidMinor = amt
					}
				}
				break
			}
		}
	}
	if paidMinor <= 0 && pu.Amount.Value != "" {
		if amt, err := ParseDecimalToMinor(pu.Amount.Value, cur); err == nil {
			paidMinor = amt
		}
	}
	return capID, paidMinor, strings.TrimSpace(customID)
}

func verifyPayPalWebhookSignature(ctx context.Context, hdr http.Header, rawBody []byte, cfg map[string]string, webhookID string) error {
	authAlgo := strings.TrimSpace(hdr.Get("PAYPAL-AUTH-ALGO"))
	certURL := strings.TrimSpace(hdr.Get("PAYPAL-CERT-URL"))
	transmissionID := strings.TrimSpace(hdr.Get("PAYPAL-TRANSMISSION-ID"))
	transmissionSig := strings.TrimSpace(hdr.Get("PAYPAL-TRANSMISSION-SIG"))
	transmissionTime := strings.TrimSpace(hdr.Get("PAYPAL-TRANSMISSION-TIME"))
	if authAlgo == "" || certURL == "" || transmissionID == "" || transmissionSig == "" || transmissionTime == "" {
		return fmt.Errorf("missing PayPal webhook signature headers")
	}
	verifyPayload := map[string]any{
		"auth_algo":         authAlgo,
		"cert_url":          certURL,
		"transmission_id":   transmissionID,
		"transmission_sig":  transmissionSig,
		"transmission_time": transmissionTime,
		"webhook_id":        webhookID,
		"webhook_event":     json.RawMessage(rawBody),
	}
	status, respRaw, err := paypalJSON(ctx, cfg, http.MethodPost, "/v1/notifications/verify-webhook-signature", verifyPayload, "")
	if err != nil {
		return fmt.Errorf("paypal verify-webhook-signature error: %w", err)
	}
	var out struct {
		VerificationStatus string `json:"verification_status"`
	}
	_ = json.Unmarshal(respRaw, &out)
	if status < 200 || status >= 300 || !strings.EqualFold(out.VerificationStatus, "SUCCESS") {
		return fmt.Errorf("paypal webhook signature verification failed (status=%d verification=%s)", status, out.VerificationStatus)
	}
	return nil
}

func resolvePayPalOrderIDFromWebhook(evType string, resID, explicitOrderID, relatedOrderID string, links []struct {
	Href string `json:"href"`
	Rel  string `json:"rel"`
}) string {
	if strings.HasPrefix(evType, "CHECKOUT.ORDER.") {
		return strings.TrimSpace(resID)
	}
	if v := strings.TrimSpace(relatedOrderID); v != "" {
		return v
	}
	if v := strings.TrimSpace(explicitOrderID); v != "" {
		return v
	}
	for _, l := range links {
		if strings.EqualFold(l.Rel, "up") {
			if idx := strings.Index(l.Href, "/v2/checkout/orders/"); idx >= 0 {
				rest := l.Href[idx+len("/v2/checkout/orders/"):]
				if slash := strings.IndexAny(rest, "/?"); slash >= 0 {
					rest = rest[:slash]
				}
				if strings.TrimSpace(rest) != "" {
					return strings.TrimSpace(rest)
				}
			}
		}
	}
	return strings.TrimSpace(resID)
}

func (p *paypalDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	if strings.TrimSpace(cfg["client_id"]) == "" || strings.TrimSpace(cfg["client_secret"]) == "" {
		return NotifyEvent{}, fmt.Errorf("paypal client_id / client_secret 未配置")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return NotifyEvent{}, err
	}
	var ev struct {
		EventType string `json:"event_type"`
		Resource  struct {
			ID                string `json:"id"`
			OrderID           string `json:"order_id"`
			CustomID          string `json:"custom_id"`
			SupplementaryData struct {
				RelatedIDs struct {
					OrderID string `json:"order_id"`
				} `json:"related_ids"`
			} `json:"supplementary_data"`
			PurchaseUnits []struct {
				ReferenceID string `json:"reference_id"`
				CustomID    string `json:"custom_id"`
			} `json:"purchase_units"`
			Links []struct {
				Href string `json:"href"`
				Rel  string `json:"rel"`
			} `json:"links"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return NotifyEvent{}, fmt.Errorf("invalid paypal webhook json: %w", err)
	}

	if webhookID := strings.TrimSpace(cfg["webhook_id"]); webhookID != "" {
		if err := verifyPayPalWebhookSignature(r.Context(), r.Header, body, cfg, webhookID); err != nil {
			return NotifyEvent{}, err
		}
	}

	evType := strings.ToUpper(strings.TrimSpace(ev.EventType))
	switch evType {
	case "PAYMENT.CAPTURE.COMPLETED", "CHECKOUT.ORDER.COMPLETED", "CHECKOUT.ORDER.APPROVED":
		paypalOrderID := resolvePayPalOrderIDFromWebhook(
			evType,
			ev.Resource.ID,
			ev.Resource.OrderID,
			ev.Resource.SupplementaryData.RelatedIDs.OrderID,
			ev.Resource.Links,
		)
		if paypalOrderID == "" {
			return NotifyEvent{}, fmt.Errorf("paypal webhook missing order id")
		}
		status, liveRaw, err := paypalJSON(r.Context(), cfg, http.MethodGet, "/v2/checkout/orders/"+url.PathEscape(paypalOrderID), nil, "")
		if err != nil {
			return NotifyEvent{}, fmt.Errorf("paypal active order verification failed: %w", err)
		}
		if status < 200 || status >= 300 {
			return NotifyEvent{}, fmt.Errorf("paypal active order query HTTP %d", status)
		}
		var liveOrd paypalOrderDetail
		if err := json.Unmarshal(liveRaw, &liveOrd); err != nil {
			return NotifyEvent{}, fmt.Errorf("paypal decode live order: %w", err)
		}
		if strings.EqualFold(liveOrd.Status, "APPROVED") && evType == "CHECKOUT.ORDER.APPROVED" {
			webhookCustom := strings.TrimSpace(ev.Resource.CustomID)
			if webhookCustom == "" && len(ev.Resource.PurchaseUnits) > 0 {
				webhookCustom = nonEmpty(ev.Resource.PurchaseUnits[0].CustomID, ev.Resource.PurchaseUnits[0].ReferenceID)
			}
			cStatus, cRaw, cerr := paypalJSON(r.Context(), cfg, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(paypalOrderID)+"/capture", map[string]any{}, "cap_"+nonEmpty(webhookCustom, paypalOrderID))
			if cerr != nil || cStatus >= 300 {
				return NotifyEvent{}, fmt.Errorf("paypal auto-capture failed (HTTP %d)", cStatus)
			}
			_ = json.Unmarshal(cRaw, &liveOrd)
		}
		if !strings.EqualFold(liveOrd.Status, "COMPLETED") {
			return NotifyEvent{}, fmt.Errorf("paypal live order %s status is %q, expected COMPLETED", paypalOrderID, liveOrd.Status)
		}
		if len(liveOrd.PurchaseUnits) > 0 && len(liveOrd.PurchaseUnits[0].Payments.Captures) > 0 {
			capID, _, _ := extractPayPalCompletedCapture(&liveOrd, "USD")
			if capID == "" {
				return NotifyEvent{}, fmt.Errorf("paypal live order %s has no COMPLETED capture", paypalOrderID)
			}
		}
		capID, paidMinor, liveCustomID := extractPayPalCompletedCapture(&liveOrd, "USD")
		if paidMinor <= 0 {
			return NotifyEvent{}, fmt.Errorf("paypal live order %s missing valid paid amount", paypalOrderID)
		}
		claimCustomID := strings.TrimSpace(ev.Resource.CustomID)
		if claimCustomID == "" && len(ev.Resource.PurchaseUnits) > 0 {
			claimCustomID = nonEmpty(ev.Resource.PurchaseUnits[0].CustomID, ev.Resource.PurchaseUnits[0].ReferenceID)
		}
		if liveCustomID != "" && claimCustomID != "" && liveCustomID != claimCustomID {
			return NotifyEvent{}, fmt.Errorf("paypal order custom_id mismatch: webhook=%q live=%q", claimCustomID, liveCustomID)
		}
		orderNo := nonEmpty(liveCustomID, claimCustomID)
		if orderNo == "" {
			return NotifyEvent{}, fmt.Errorf("paypal live order %s missing merchant order reference", paypalOrderID)
		}
		channelNo := nonEmpty(capID, ev.Resource.ID, liveOrd.ID)
		return NotifyEvent{
			Kind:           "pay",
			OrderNo:        orderNo,
			ChannelNo:      channelNo,
			State:          StateSuccess,
			Amount:         paidMinor,
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"ok":true}`,
		}, nil
	default:
		return NotifyEvent{Kind: "ignore", AckStatus: 200, AckContentType: "application/json", AckBody: `{"ok":true}`}, nil
	}
}
