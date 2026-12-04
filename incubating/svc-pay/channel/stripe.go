// stripe.go — Stripe 全球收付渠道：
//  - 收款：Checkout Sessions (支持信用卡 / Apple Pay / Google Pay / Alipay / WeChat Pay 多币种托管收银)
//  - 退款：POST /v1/refunds (按 PaymentIntent 原路退回)
//  - 付款：POST /v1/transfers (Connect 分发打款) 或 POST /v1/payouts (提现至银行卡)
//  - 查单：GET /v1/checkout/sessions/:id 主动同步状态
//  - 回调：严格校验 Stripe-Signature (t=...,v1=... HMAC-SHA256 + 300s 防重放时间窗)
package channel

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func init() { Register(&stripeDriver{}) }

type stripeDriver struct{}

func (*stripeDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "stripe",
		Title:          "Stripe 全球收付",
		Region:         "global",
		Desc:           "支持 USD/EUR/HKD/JPY/CNY 等 135+ 币种信用卡、Apple/Google Pay 托管收银台、原路退款与 Connect 打款。",
		Ways:           []string{"STRIPE_CHECKOUT"},
		SupportsPayout: true,
		Fields: []FieldSpec{
			{Key: "secret_key", Label: "Secret Key", Required: true, Secret: true, Placeholder: "sk_live_... 或 sk_test_...", Hint: "Stripe Dashboard → Developers → API keys 中的 Secret key"},
			{Key: "webhook_secret", Label: "Webhook Signing Secret", Required: true, Secret: true, Placeholder: "whsec_...", Hint: "Developers → Webhooks 添加端点 /api/pay/notify/stripe 后获取的签名密钥（监听 checkout.session.completed 与 charge.refunded）"},
			{Key: "api_base", Label: "自定义 API 网关（选填）", Placeholder: "默认 https://api.stripe.com", Hint: "一般留空；测试桩或企业反代时填写"},
		},
	}
}

func stripeBase(cfg map[string]string) string {
	if v := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/"); v != "" {
		return v
	}
	return "https://api.stripe.com"
}

func stripeCall(ctx context.Context, cfg map[string]string, method, path string, form url.Values, idemKey string) (int, []byte, error) {
	sk := strings.TrimSpace(cfg["secret_key"])
	if sk == "" {
		return 0, nil, fmt.Errorf("stripe secret_key 未配置")
	}
	target := stripeBase(cfg) + path
	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+sk)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := HTTPClientForURL(target).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, raw, err
}

func (s *stripeDriver) Pay(ctx context.Context, in PayInput) (PayResult, error) {
	cur := strings.ToLower(strings.TrimSpace(in.Currency))
	if cur == "" {
		cur = "usd"
	}
	successURL := strings.TrimSpace(in.ReturnURL)
	if successURL == "" {
		successURL = strings.TrimRight(in.PublicBase, "/") + "/api/pay/checkout/" + in.OrderNo + "?status=success"
	}
	cancelURL := strings.TrimRight(in.PublicBase, "/") + "/api/pay/checkout/" + in.OrderNo + "?status=cancel"

	form := url.Values{
		"mode":                                                {"payment"},
		"client_reference_id":                                 {in.OrderNo},
		"metadata[order_no]":                                  {in.OrderNo},
		"payment_intent_data[metadata][order_no]":             {in.OrderNo},
		"line_items[0][quantity]":                             {"1"},
		"line_items[0][price_data][currency]":                 {cur},
		"line_items[0][price_data][unit_amount]":              {strconv.FormatInt(in.Amount, 10)},
		"line_items[0][price_data][product_data][name]":       {nonEmpty(in.Subject, "Order "+in.OrderNo)},
		"success_url":                                         {successURL},
		"cancel_url":                                          {cancelURL},
	}
	if !in.ExpireAt.IsZero() && time.Until(in.ExpireAt) > 31*time.Minute {
		form.Set("expires_at", strconv.FormatInt(in.ExpireAt.Unix(), 10))
	}

	status, raw, err := stripeCall(ctx, in.Config, http.MethodPost, "/v1/checkout/sessions", form, "pay_"+in.OrderNo)
	if err != nil {
		return PayResult{}, err
	}
	var out struct {
		ID    string `json:"id"`
		URL   string `json:"url"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.ID == "" {
		msg := fmt.Sprintf("stripe HTTP %d", status)
		if out.Error != nil && out.Error.Message != "" {
			msg = out.Error.Message
		}
		return PayResult{}, fmt.Errorf("stripe create session: %s", msg)
	}
	return PayResult{
		State:          StateWaiting,
		ChannelOrderNo: out.ID,
		PayURL:         out.URL,
		Credential:     map[string]string{"sessionId": out.ID, "checkoutUrl": out.URL},
	}, nil
}

func (s *stripeDriver) QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error) {
	if strings.TrimSpace(in.ChannelOrderNo) == "" {
		return PayResult{State: StateWaiting}, nil
	}
	status, raw, err := stripeCall(ctx, in.Config, http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(in.ChannelOrderNo), nil, "")
	if err != nil {
		return PayResult{}, err
	}
	if status >= 500 {
		return PayResult{}, fmt.Errorf("stripe query HTTP %d", status)
	}
	var sess struct {
		ID            string `json:"id"`
		Status        string `json:"status"`         // open | complete | expired
		PaymentStatus string `json:"payment_status"` // paid | unpaid | no_payment_required
		AmountTotal   int64  `json:"amount_total"`
		PaymentIntent string `json:"payment_intent"`
	}
	if err := json.Unmarshal(raw, &sess); err != nil {
		return PayResult{}, err
	}
	switch {
	case sess.PaymentStatus == "paid":
		chNo := sess.ID
		if sess.PaymentIntent != "" {
			chNo = sess.PaymentIntent
		}
		return PayResult{State: StateSuccess, ChannelOrderNo: chNo, PaidAmount: sess.AmountTotal}, nil
	case sess.Status == "expired":
		return PayResult{State: StateClosed, ChannelOrderNo: sess.ID}, nil
	default:
		return PayResult{State: StateWaiting, ChannelOrderNo: sess.ID}, nil
	}
}

func (s *stripeDriver) CloseOrder(ctx context.Context, in QueryOrderInput) error {
	if strings.HasPrefix(in.ChannelOrderNo, "cs_") {
		_, _, err := stripeCall(ctx, in.Config, http.MethodPost, "/v1/checkout/sessions/"+url.PathEscape(in.ChannelOrderNo)+"/expire", url.Values{}, "")
		return err
	}
	return nil
}

func (s *stripeDriver) Refund(ctx context.Context, in RefundInput) (RefundResult, error) {
	pi := strings.TrimSpace(in.ChannelOrderNo)
	// 若保存的是 Checkout Session ID (cs_...)，先换取底层 PaymentIntent ID (pi_...)
	if strings.HasPrefix(pi, "cs_") {
		_, raw, err := stripeCall(ctx, in.Config, http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(pi), nil, "")
		if err != nil {
			return RefundResult{}, err
		}
		var sess struct {
			PaymentIntent string `json:"payment_intent"`
		}
		_ = json.Unmarshal(raw, &sess)
		if sess.PaymentIntent != "" {
			pi = sess.PaymentIntent
		}
	}
	if pi == "" {
		return RefundResult{}, fmt.Errorf("缺少 Stripe payment_intent，请先同步订单状态")
	}

	form := url.Values{
		"amount":              {strconv.FormatInt(in.RefundAmount, 10)},
		"metadata[refund_no]": {in.RefundNo},
		"metadata[order_no]":  {in.OrderNo},
	}
	if strings.HasPrefix(pi, "ch_") {
		form.Set("charge", pi)
	} else {
		form.Set("payment_intent", pi)
	}
	status, raw, err := stripeCall(ctx, in.Config, http.MethodPost, "/v1/refunds", form, "ref_"+in.RefundNo)
	if err != nil {
		return RefundResult{}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"` // succeeded | pending | failed | canceled
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.ID == "" {
		msg := fmt.Sprintf("HTTP %d", status)
		if out.Error != nil && out.Error.Message != "" {
			msg = out.Error.Message
		}
		return RefundResult{State: StateFail, ErrMsg: msg}, nil
	}
	st := StateWaiting
	switch out.Status {
	case "succeeded":
		st = StateSuccess
	case "failed", "canceled":
		st = StateFail
	}
	return RefundResult{State: st, ChannelRefundNo: out.ID}, nil
}

func (s *stripeDriver) QueryRefund(ctx context.Context, in QueryRefundInput) (RefundResult, error) {
	if in.ChannelRefundNo == "" {
		return RefundResult{State: StateWaiting}, nil
	}
	status, raw, err := stripeCall(ctx, in.Config, http.MethodGet, "/v1/refunds/"+url.PathEscape(in.ChannelRefundNo), nil, "")
	if err != nil || status >= 500 {
		return RefundResult{State: StateWaiting}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &out)
	switch out.Status {
	case "succeeded":
		return RefundResult{State: StateSuccess, ChannelRefundNo: out.ID}, nil
	case "failed", "canceled":
		return RefundResult{State: StateFail, ChannelRefundNo: out.ID}, nil
	default:
		return RefundResult{State: StateWaiting, ChannelRefundNo: out.ID}, nil
	}
}

func (s *stripeDriver) Transfer(ctx context.Context, in TransferInput) (TransferResult, error) {
	cur := strings.ToLower(strings.TrimSpace(in.Currency))
	if cur == "" {
		cur = "usd"
	}
	var path string
	form := url.Values{
		"amount":                 {strconv.FormatInt(in.Amount, 10)},
		"currency":               {cur},
		"metadata[transfer_no]":  {in.TransferNo},
	}
	if in.Remark != "" {
		form.Set("description", in.Remark)
	}
	if strings.EqualFold(in.PayeeType, "BANK_PAYOUT") {
		path = "/v1/payouts"
		if in.PayeeAccount != "" && in.PayeeAccount != "default" {
			form.Set("destination", in.PayeeAccount)
		}
	} else {
		path = "/v1/transfers"
		form.Set("destination", in.PayeeAccount) // acct_...
	}

	status, raw, err := stripeCall(ctx, in.Config, http.MethodPost, path, form, "tr_"+in.TransferNo)
	if err != nil {
		return TransferResult{}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.ID == "" {
		msg := fmt.Sprintf("HTTP %d", status)
		if out.Error != nil && out.Error.Message != "" {
			msg = out.Error.Message
		}
		return TransferResult{State: StateFail, ErrMsg: msg}, nil
	}
	st := StateSuccess
	if out.Status == "pending" || out.Status == "in_transit" {
		st = StateWaiting
	} else if out.Status == "failed" || out.Status == "canceled" {
		st = StateFail
	}
	return TransferResult{State: st, ChannelTransferNo: out.ID}, nil
}

func (s *stripeDriver) QueryTransfer(ctx context.Context, in QueryTransferInput) (TransferResult, error) {
	if in.ChannelTransferNo == "" {
		return TransferResult{State: StateWaiting}, nil
	}
	path := "/v1/transfers/" + url.PathEscape(in.ChannelTransferNo)
	if strings.HasPrefix(in.ChannelTransferNo, "po_") {
		path = "/v1/payouts/" + url.PathEscape(in.ChannelTransferNo)
	}
	status, raw, err := stripeCall(ctx, in.Config, http.MethodGet, path, nil, "")
	if err != nil || status >= 500 {
		return TransferResult{State: StateWaiting}, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Status == "failed" || out.Status == "canceled" {
		return TransferResult{State: StateFail, ChannelTransferNo: out.ID}, nil
	}
	if out.Status == "pending" || out.Status == "in_transit" {
		return TransferResult{State: StateWaiting, ChannelTransferNo: out.ID}, nil
	}
	return TransferResult{State: StateSuccess, ChannelTransferNo: out.ID}, nil
}

func (s *stripeDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	whSecret := strings.TrimSpace(cfg["webhook_secret"])
	if whSecret == "" {
		return NotifyEvent{}, fmt.Errorf("stripe webhook_secret not configured")
	}
	sigHeader := r.Header.Get("Stripe-Signature")
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return NotifyEvent{}, err
	}
	if err := verifyStripeSignature(body, sigHeader, whSecret, 300*time.Second); err != nil {
		return NotifyEvent{}, err
	}

	var ev struct {
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID                string            `json:"id"`
				ClientReferenceID string            `json:"client_reference_id"`
				PaymentIntent     string            `json:"payment_intent"`
				PaymentStatus     string            `json:"payment_status"`
				AmountTotal       int64             `json:"amount_total"`
				Amount            int64             `json:"amount"`
				Metadata          map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return NotifyEvent{}, err
	}
	obj := ev.Data.Object
	switch ev.Type {
	case "checkout.session.completed":
		orderNo := nonEmpty(obj.ClientReferenceID, obj.Metadata["order_no"])
		chNo := nonEmpty(obj.PaymentIntent, obj.ID)
		st := StateWaiting
		if obj.PaymentStatus == "paid" {
			st = StateSuccess
		}
		return NotifyEvent{
			Kind:           "pay",
			OrderNo:        orderNo,
			ChannelNo:      chNo,
			State:          st,
			Amount:         obj.AmountTotal,
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"received":true}`,
		}, nil
	case "payment_intent.succeeded":
		return NotifyEvent{
			Kind:           "pay",
			OrderNo:        obj.Metadata["order_no"],
			ChannelNo:      obj.ID,
			State:          StateSuccess,
			Amount:         obj.Amount,
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"received":true}`,
		}, nil
	default:
		return NotifyEvent{
			Kind:           "ignore",
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"received":true}`,
		}, nil
	}
}

func verifyStripeSignature(payload []byte, header, secret string, tolerance time.Duration) error {
	var tsStr string
	var v1Sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		if k == "t" {
			tsStr = v
		} else if k == "v1" {
			v1Sigs = append(v1Sigs, v)
		}
	}
	if tsStr == "" || len(v1Sigs) == 0 {
		return fmt.Errorf("invalid Stripe-Signature header")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Stripe-Signature timestamp")
	}
	if tolerance > 0 && math.Abs(time.Since(time.Unix(ts, 0)).Seconds()) > tolerance.Seconds() {
		return fmt.Errorf("Stripe-Signature timestamp outside tolerance")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsStr))
	mac.Write([]byte("."))
	mac.Write(payload)
	expected := mac.Sum(nil)
	for _, cand := range v1Sigs {
		got, err := hex.DecodeString(cand)
		if err == nil && hmac.Equal(got, expected) {
			return nil
		}
	}
	return fmt.Errorf("Stripe-Signature HMAC mismatch")
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
