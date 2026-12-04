// alipay.go — 支付宝开放平台普通直连商户驱动（剥离直付通二级商户进件包袱）：
//  - 收款：ALI_QR (当面付扫码 precreate) / ALI_PAGE (电脑网站跳转) / ALI_WAP (手机网站跳转)
//  - 退款：alipay.trade.refund
//  - 付款：alipay.fund.trans.uni.transfer（单笔转账到支付宝登录号/实名账户）
//  - 查单：alipay.trade.query
//  - 回调：RSA2 (SHA256WithRSA) 排序参数验签
package channel

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

func init() { Register(&alipayDriver{}) }

type alipayDriver struct{}

var alipayCST = time.FixedZone("CST", 8*3600)

func (*alipayDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "alipay",
		Title:          "支付宝（开放平台直连）",
		Region:         "cn",
		Desc:           "普通直连应用模式：支持当面付扫码、电脑/手机网页支付、原路退款与单笔转账到支付宝账户。",
		Ways:           []string{"ALI_QR", "ALI_PAGE", "ALI_WAP"},
		SupportsPayout: true,
		Fields: []FieldSpec{
			{Key: "app_id", Label: "应用 AppID", Required: true, Placeholder: "2021 开头的 16 位数字"},
			{Key: "private_key", Label: "应用私钥 (RSA2 2048)", Required: true, Secret: true, Multiline: true, Hint: "开放平台密钥工具生成的 RSA2 应用私钥"},
			{Key: "alipay_public_key", Label: "支付宝公钥", Required: true, Multiline: true, Hint: "注意填「支付宝公钥」而非应用公钥，用于校验异步回调签名"},
			{Key: "gateway_url", Label: "网关地址（选填）", Placeholder: "默认 https://openapi.alipay.com/gateway.do（沙箱可填 openapi-sandbox.dl.alipaydev.com）"},
		},
	}
}

func alipayGateway(cfg map[string]string) string {
	if v := strings.TrimSpace(cfg["gateway_url"]); v != "" {
		return v
	}
	return "https://openapi.alipay.com/gateway.do"
}

func alipaySignParams(params map[string]string, priv *rsa.PrivateKey) (string, error) {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if k == "sign" || v == "" {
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
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(params[k])
	}
	sum := sha256.Sum256([]byte(b.String()))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

func alipayBuildSignedForm(cfg map[string]string, method, notifyURL, returnURL string, biz any) (url.Values, error) {
	priv, err := parseRSAPrivateKeyPEM(cfg["private_key"])
	if err != nil {
		return nil, fmt.Errorf("alipay private_key: %w", err)
	}
	appID := strings.TrimSpace(cfg["app_id"])
	if appID == "" {
		return nil, fmt.Errorf("alipay app_id 未配置")
	}
	bizBytes, _ := json.Marshal(biz)
	params := map[string]string{
		"app_id":      appID,
		"method":      method,
		"format":      "JSON",
		"charset":     "utf-8",
		"sign_type":   "RSA2",
		"timestamp":   time.Now().In(alipayCST).Format("2006-01-02 15:04:05"),
		"version":     "1.0",
		"biz_content": string(bizBytes),
	}
	if notifyURL != "" {
		params["notify_url"] = notifyURL
	}
	if returnURL != "" {
		params["return_url"] = returnURL
	}
	sig, err := alipaySignParams(params, priv)
	if err != nil {
		return nil, err
	}
	params["sign"] = sig
	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	return form, nil
}

func alipayRPC(ctx context.Context, cfg map[string]string, method, respKey, notifyURL string, biz any) (map[string]any, error) {
	form, err := alipayBuildSignedForm(cfg, method, notifyURL, "", biz)
	if err != nil {
		return nil, err
	}
	gw := alipayGateway(cfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=utf-8")
	resp, err := HTTPClientForURL(gw).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var envelope map[string]map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("alipay decode error: %w", err)
	}
	sub, ok := envelope[respKey]
	if !ok {
		return nil, fmt.Errorf("missing %s in alipay response", respKey)
	}
	return sub, nil
}

func (a *alipayDriver) Pay(ctx context.Context, in PayInput) (PayResult, error) {
	way := strings.ToUpper(nonEmpty(in.WayCode, "ALI_QR"))
	notifyURL := nonEmpty(in.NotifyURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/notify/alipay")
	retURL := nonEmpty(in.ReturnURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/checkout/"+in.OrderNo+"?status=return")
	amtStr := FormatMinorToDecimal(in.Amount, "CNY")

	switch way {
	case "ALI_PAGE", "ALI_WAP":
		method := "alipay.trade.page.pay"
		prodCode := "FAST_INSTANT_TRADE_PAY"
		if way == "ALI_WAP" {
			method = "alipay.trade.wap.pay"
			prodCode = "QUICK_WAP_WAY"
		}
		form, err := alipayBuildSignedForm(in.Config, method, notifyURL, retURL, map[string]any{
			"out_trade_no": in.OrderNo,
			"total_amount": amtStr,
			"subject":      nonEmpty(in.Subject, "Order "+in.OrderNo),
			"product_code": prodCode,
		})
		if err != nil {
			return PayResult{}, err
		}
		sep := "?"
		gw := alipayGateway(in.Config)
		if strings.Contains(gw, "?") {
			sep = "&"
		}
		payURL := gw + sep + form.Encode()
		return PayResult{
			State:      StateWaiting,
			PayURL:     payURL,
			Credential: map[string]string{"payUrl": payURL},
		}, nil
	default: // ALI_QR 当面付预下单
		res, err := alipayRPC(ctx, in.Config, "alipay.trade.precreate", "alipay_trade_precreate_response", notifyURL, map[string]any{
			"out_trade_no": in.OrderNo,
			"total_amount": amtStr,
			"subject":      nonEmpty(in.Subject, "Order "+in.OrderNo),
		})
		if err != nil {
			return PayResult{}, err
		}
		if fmt.Sprint(res["code"]) != "10000" {
			return PayResult{}, fmt.Errorf("alipay precreate: %v (%v)", res["sub_msg"], res["msg"])
		}
		qr := fmt.Sprint(res["qr_code"])
		return PayResult{
			State:      StateWaiting,
			PayURL:     qr,
			Credential: map[string]string{"qrCode": qr},
		}, nil
	}
}

func (a *alipayDriver) QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error) {
	res, err := alipayRPC(ctx, in.Config, "alipay.trade.query", "alipay_trade_query_response", "", map[string]any{
		"out_trade_no": in.OrderNo,
	})
	if err != nil {
		return PayResult{State: StateWaiting}, err
	}
	tradeNo := strVal(res["trade_no"])
	switch strVal(res["trade_status"]) {
	case "TRADE_SUCCESS", "TRADE_FINISHED":
		return PayResult{State: StateSuccess, ChannelOrderNo: tradeNo}, nil
	case "TRADE_CLOSED":
		return PayResult{State: StateClosed, ChannelOrderNo: tradeNo}, nil
	default:
		return PayResult{State: StateWaiting, ChannelOrderNo: tradeNo}, nil
	}
}

func (a *alipayDriver) CloseOrder(ctx context.Context, in QueryOrderInput) error {
	_, err := alipayRPC(ctx, in.Config, "alipay.trade.close", "alipay_trade_close_response", "", map[string]any{
		"out_trade_no": in.OrderNo,
	})
	return err
}

func (a *alipayDriver) Refund(ctx context.Context, in RefundInput) (RefundResult, error) {
	res, err := alipayRPC(ctx, in.Config, "alipay.trade.refund", "alipay_trade_refund_response", "", map[string]any{
		"out_trade_no":   in.OrderNo,
		"out_request_no": in.RefundNo,
		"refund_amount":  FormatMinorToDecimal(in.RefundAmount, "CNY"),
		"refund_reason":  nonEmpty(in.Reason, "订单退款"),
	})
	if err != nil {
		return RefundResult{}, err
	}
	if strVal(res["code"]) != "10000" {
		return RefundResult{State: StateFail, ErrMsg: strVal(res["sub_msg"])}, nil
	}
	if strVal(res["fund_change"]) == "Y" {
		return RefundResult{State: StateSuccess, ChannelRefundNo: strVal(res["trade_no"])}, nil
	}
	return RefundResult{State: StateWaiting, ChannelRefundNo: strVal(res["trade_no"])}, nil
}

func (a *alipayDriver) QueryRefund(ctx context.Context, in QueryRefundInput) (RefundResult, error) {
	res, err := alipayRPC(ctx, in.Config, "alipay.trade.fastpay.refund.query", "alipay_trade_fastpay_refund_query_response", "", map[string]any{
		"out_trade_no":   in.OrderNo,
		"out_request_no": in.RefundNo,
	})
	if err != nil {
		return RefundResult{State: StateWaiting}, err
	}
	if strVal(res["refund_status"]) == "REFUND_SUCCESS" {
		return RefundResult{State: StateSuccess, ChannelRefundNo: strVal(res["trade_no"])}, nil
	}
	return RefundResult{State: StateWaiting}, nil
}

func (a *alipayDriver) Transfer(ctx context.Context, in TransferInput) (TransferResult, error) {
	identityType := "ALIPAY_LOGON_ID"
	if strings.EqualFold(in.PayeeType, "ALIPAY_USER_ID") {
		identityType = "ALIPAY_USER_ID"
	}
	payeeInfo := map[string]string{
		"identity":      in.PayeeAccount,
		"identity_type": identityType,
	}
	if in.PayeeName != "" {
		payeeInfo["name"] = in.PayeeName
	}
	res, err := alipayRPC(ctx, in.Config, "alipay.fund.trans.uni.transfer", "alipay_fund_trans_uni_transfer_response", "", map[string]any{
		"out_biz_no":   in.TransferNo,
		"trans_amount": FormatMinorToDecimal(in.Amount, "CNY"),
		"product_code": "TRANS_ACCOUNT_NO_PWD",
		"biz_scene":    "DIRECT_TRANSFER",
		"order_title":  nonEmpty(in.Remark, "单笔转账"),
		"payee_info":   payeeInfo,
	})
	if err != nil {
		return TransferResult{}, err
	}
	if strVal(res["code"]) != "10000" {
		return TransferResult{State: StateFail, ErrMsg: strVal(res["sub_msg"])}, nil
	}
	st := StateWaiting
	if strVal(res["status"]) == "SUCCESS" {
		st = StateSuccess
	}
	return TransferResult{State: st, ChannelTransferNo: strVal(res["order_id"])}, nil
}

func (a *alipayDriver) QueryTransfer(ctx context.Context, in QueryTransferInput) (TransferResult, error) {
	res, err := alipayRPC(ctx, in.Config, "alipay.fund.trans.common.query", "alipay_fund_trans_common_query_response", "", map[string]any{
		"out_biz_no":   in.TransferNo,
		"product_code": "TRANS_ACCOUNT_NO_PWD",
		"biz_scene":    "DIRECT_TRANSFER",
	})
	if err != nil {
		return TransferResult{State: StateWaiting}, err
	}
	switch strVal(res["status"]) {
	case "SUCCESS":
		return TransferResult{State: StateSuccess, ChannelTransferNo: strVal(res["order_id"])}, nil
	case "FAIL", "REFUND":
		return TransferResult{State: StateFail, ChannelTransferNo: strVal(res["order_id"])}, nil
	default:
		return TransferResult{State: StateWaiting}, nil
	}
}

func (a *alipayDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	if err := r.ParseForm(); err != nil {
		return NotifyEvent{}, err
	}
	pub, err := parseRSAPublicKeyOrCertPEM(cfg["alipay_public_key"])
	if err != nil || pub == nil {
		return NotifyEvent{}, fmt.Errorf("alipay_public_key 未配置或格式错误")
	}
	sigB64 := r.PostForm.Get("sign")
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return NotifyEvent{}, fmt.Errorf("invalid alipay sign")
	}

	keys := make([]string, 0, len(r.PostForm))
	for k := range r.PostForm {
		if k == "sign" || k == "sign_type" {
			continue
		}
		if v := r.PostForm.Get(k); v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k + "=" + r.PostForm.Get(k))
	}
	sum := sha256.Sum256([]byte(b.String()))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return NotifyEvent{}, fmt.Errorf("alipay RSA2 verify failed: %w", err)
	}

	status := r.PostForm.Get("trade_status")
	st := StateWaiting
	if status == "TRADE_SUCCESS" || status == "TRADE_FINISHED" {
		st = StateSuccess
	}
	return NotifyEvent{
		Kind:           "pay",
		OrderNo:        r.PostForm.Get("out_trade_no"),
		ChannelNo:      r.PostForm.Get("trade_no"),
		State:          st,
		AckStatus:      200,
		AckContentType: "text/plain",
		AckBody:        "success",
	}, nil
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}
