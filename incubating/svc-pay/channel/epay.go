// epay.go — 彩虹易支付通用兼容协议驱动（3 个字段即可快速接入市面主流聚合/USDT/个人免签收款网关）。
package channel

import (
	"context"
	"crypto/md5"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

func init() { Register(&epayDriver{}) }

type epayDriver struct{}

func (*epayDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "epay",
		Title:          "易支付兼容网关 (EPay)",
		Region:         "cn",
		Desc:           "兼容标准彩虹易支付 MD5 签名协议（submit.php / api.php），填网关地址 + PID + 密钥 30 秒接入。",
		Ways:           []string{"EPAY_ALIPAY", "EPAY_WXPAY", "EPAY_USDT"},
		SupportsPayout: false,
		Fields: []FieldSpec{
			{Key: "api_url", Label: "网关根地址", Required: true, Placeholder: "https://pay.example.com"},
			{Key: "pid", Label: "商户 ID (PID)", Required: true, Placeholder: "如 1001"},
			{Key: "key", Label: "商户密钥 (Key)", Required: true, Secret: true},
		},
	}
}

func epaySign(params map[string]string, secret string) string {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if k == "sign" || k == "sign_type" || v == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k + "=" + params[k])
	}
	b.WriteString(secret)
	sum := md5.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func (e *epayDriver) Pay(_ context.Context, in PayInput) (PayResult, error) {
	base := strings.TrimRight(strings.TrimSpace(in.Config["api_url"]), "/")
	pid := strings.TrimSpace(in.Config["pid"])
	key := strings.TrimSpace(in.Config["key"])
	if base == "" || pid == "" || key == "" {
		return PayResult{}, fmt.Errorf("epay api_url / pid / key 未完整配置")
	}
	payType := "alipay"
	switch strings.ToUpper(in.WayCode) {
	case "EPAY_WXPAY":
		payType = "wxpay"
	case "EPAY_USDT":
		payType = "usdt"
	}
	notifyURL := nonEmpty(in.NotifyURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/notify/epay")
	retURL := nonEmpty(in.ReturnURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/checkout/"+in.OrderNo+"?status=return")

	params := map[string]string{
		"pid":          pid,
		"type":         payType,
		"out_trade_no": in.OrderNo,
		"notify_url":   notifyURL,
		"return_url":   retURL,
		"name":         nonEmpty(in.Subject, "Order "+in.OrderNo),
		"money":        FormatMinorToDecimal(in.Amount, "CNY"),
	}
	params["sign"] = epaySign(params, key)
	params["sign_type"] = "MD5"

	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	payURL := base + "/submit.php?" + q.Encode()
	return PayResult{
		State:      StateWaiting,
		PayURL:     payURL,
		Credential: map[string]string{"submitUrl": payURL},
	}, nil
}

func (e *epayDriver) QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error) {
	base := strings.TrimRight(strings.TrimSpace(in.Config["api_url"]), "/")
	q := url.Values{
		"act":          {"order"},
		"pid":          {strings.TrimSpace(in.Config["pid"])},
		"key":          {strings.TrimSpace(in.Config["key"])},
		"out_trade_no": {in.OrderNo},
	}
	target := base + "/api.php?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return PayResult{State: StateWaiting}, err
	}
	resp, err := HTTPClientForURL(target).Do(req)
	if err != nil {
		return PayResult{State: StateWaiting}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		Code    int    `json:"code"`
		Status  int    `json:"status"` // 1 = 已支付
		TradeNo string `json:"trade_no"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Code == 1 && out.Status == 1 {
		return PayResult{State: StateSuccess, ChannelOrderNo: out.TradeNo}, nil
	}
	return PayResult{State: StateWaiting, ChannelOrderNo: out.TradeNo}, nil
}

func (*epayDriver) CloseOrder(context.Context, QueryOrderInput) error { return nil }

func (*epayDriver) Refund(_ context.Context, _ RefundInput) (RefundResult, error) {
	return RefundResult{}, fmt.Errorf("易支付标准协议不支持 API 自动原路退款，请在网关后台处理")
}

func (*epayDriver) QueryRefund(context.Context, QueryRefundInput) (RefundResult, error) {
	return RefundResult{State: StateWaiting}, nil
}

func (*epayDriver) Transfer(context.Context, TransferInput) (TransferResult, error) {
	return TransferResult{}, fmt.Errorf("易支付通道不支持单笔打款")
}

func (*epayDriver) QueryTransfer(context.Context, QueryTransferInput) (TransferResult, error) {
	return TransferResult{State: StateWaiting}, nil
}

func (e *epayDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	_ = r.ParseForm()
	params := map[string]string{}
	for k := range r.Form {
		params[k] = r.Form.Get(k)
	}
	gotSig := strings.ToLower(strings.TrimSpace(params["sign"]))
	wantSig := strings.ToLower(epaySign(params, strings.TrimSpace(cfg["key"])))
	if gotSig == "" || subtle.ConstantTimeCompare([]byte(gotSig), []byte(wantSig)) != 1 {
		return NotifyEvent{}, fmt.Errorf("epay MD5 signature mismatch")
	}
	st := StateWaiting
	if params["trade_status"] == "TRADE_SUCCESS" {
		st = StateSuccess
	}
	return NotifyEvent{
		Kind:           "pay",
		OrderNo:        params["out_trade_no"],
		ChannelNo:      params["trade_no"],
		State:          st,
		AckStatus:      200,
		AckContentType: "text/plain",
		AckBody:        "success",
	}, nil
}
