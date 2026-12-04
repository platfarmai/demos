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
	var ord struct {
		ID            string `json:"id"`
		Status        string `json:"status"` // CREATED | APPROVED | COMPLETED | VOIDED
		PurchaseUnits []struct {
			Payments struct {
				Captures []struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				} `json:"captures"`
			} `json:"payments"`
		} `json:"purchase_units"`
	}
	_ = json.Unmarshal(raw, &ord)
	if ord.Status == "APPROVED" {
		// 自动执行 Capture 入账
		cStatus, cRaw, cerr := paypalJSON(ctx, in.Config, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(ord.ID)+"/capture", map[string]any{}, "cap_"+in.OrderNo)
		if cerr == nil && cStatus < 300 {
			_ = json.Unmarshal(cRaw, &ord)
		}
	}
	if ord.Status == "COMPLETED" {
		capID := ord.ID
		if len(ord.PurchaseUnits) > 0 && len(ord.PurchaseUnits[0].Payments.Captures) > 0 {
			capID = ord.PurchaseUnits[0].Payments.Captures[0].ID
		}
		return PayResult{State: StateSuccess, ChannelOrderNo: capID}, nil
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

func (p *paypalDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return NotifyEvent{}, err
	}
	var ev struct {
		EventType string `json:"event_type"`
		Resource  struct {
			ID       string `json:"id"`
			CustomID string `json:"custom_id"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return NotifyEvent{}, err
	}
	if ev.EventType == "PAYMENT.CAPTURE.COMPLETED" && ev.Resource.CustomID != "" {
		// 为防伪造回调，拿到 custom_id 后再走一次主动查单复核或校验 Webhook ID
		return NotifyEvent{
			Kind:           "pay",
			OrderNo:        ev.Resource.CustomID,
			ChannelNo:      ev.Resource.ID,
			State:          StateSuccess,
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"ok":true}`,
		}, nil
	}
	return NotifyEvent{Kind: "ignore", AckStatus: 200, AckContentType: "application/json", AckBody: `{"ok":true}`}, nil
}
