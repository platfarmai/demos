// wxpay.go — 微信支付 v3 普通直连商户驱动（剥离服务商子商户进件包袱）：
//  - 收款：WX_NATIVE (扫码 code_url) / WX_H5 (手机浏览器 h5_url) / WX_JSAPI (小程序/公众号调起参数)
//  - 退款：/v3/refund/domestic/refunds
//  - 付款：/v3/transfer/batches（商家转账到零钱）
//  - 查单：/v3/pay/transactions/out-trade-no/:orderNo
//  - 回调：APIv3 密钥 AEAD_AES_256_GCM 解密 + 可选微信支付公钥 RSA-SHA256 验签
package channel

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func init() { Register(&wxpayDriver{}) }

type wxpayDriver struct{}

func (*wxpayDriver) Meta() DriverMeta {
	return DriverMeta{
		IfCode:         "wxpay",
		Title:          "微信支付 v3（直连商户）",
		Region:         "cn",
		Desc:           "普通直连商户模式：支持 Native 扫码、H5、小程序/公众号 JSAPI 收款、原路退款与商家转账到零钱。",
		Ways:           []string{"WX_NATIVE", "WX_H5", "WX_JSAPI"},
		SupportsPayout: true,
		Fields: []FieldSpec{
			{Key: "mchid", Label: "微信商户号 (mchid)", Required: true, Placeholder: "10 位数字商户号"},
			{Key: "appid", Label: "关联 AppID", Required: true, Placeholder: "wx 开头的公众号/小程序/移动应用 AppID"},
			{Key: "mch_serial_no", Label: "商户 API 证书序列号", Required: true, Placeholder: "40 位十六进制证书序列号"},
			{Key: "private_key", Label: "商户 API 私钥 (apiclient_key.pem)", Required: true, Secret: true, Multiline: true, Hint: "包含 -----BEGIN PRIVATE KEY----- 的完整 PEM 私钥"},
			{Key: "api_v3_key", Label: "APIv3 密钥 (32 位)", Required: true, Secret: true, Hint: "用于 AEAD_AES_256_GCM 解密微信支付异步回调"},
			{Key: "wx_public_key", Label: "微信支付公钥/平台证书 PEM（选填）", Multiline: true, Hint: "填写后在回调解密前额外校验 Wechatpay-Signature 签名"},
			{Key: "api_base", Label: "自定义网关地址（选填）", Placeholder: "默认 https://api.mch.weixin.qq.com"},
		},
	}
}

func wxBase(cfg map[string]string) string {
	if v := strings.TrimRight(strings.TrimSpace(cfg["api_base"]), "/"); v != "" {
		return v
	}
	return "https://api.mch.weixin.qq.com"
}

func parseRSAPrivateKeyPEM(raw string) (*rsa.PrivateKey, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "BEGIN") {
		raw = "-----BEGIN PRIVATE KEY-----\n" + raw + "\n-----END PRIVATE KEY-----"
	}
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return nil, fmt.Errorf("invalid private key PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
	}
	if rk, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rk, nil
	}
	return nil, fmt.Errorf("unsupported RSA private key format")
}

func parseRSAPublicKeyOrCertPEM(raw string) (*rsa.PublicKey, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "BEGIN") {
		raw = "-----BEGIN PUBLIC KEY-----\n" + raw + "\n-----END PUBLIC KEY-----"
	}
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return nil, fmt.Errorf("invalid public key PEM")
	}
	if block.Type == "CERTIFICATE" {
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if pk, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			return pk, nil
		}
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA public key")
	}
	return pk, nil
}

func wxCall(ctx context.Context, cfg map[string]string, method, pathWithQuery string, bodyObj any) (int, []byte, error) {
	priv, err := parseRSAPrivateKeyPEM(cfg["private_key"])
	if err != nil {
		return 0, nil, fmt.Errorf("wxpay private_key: %w", err)
	}
	mchID := strings.TrimSpace(cfg["mchid"])
	serial := strings.TrimSpace(cfg["mch_serial_no"])
	if mchID == "" || serial == "" {
		return 0, nil, fmt.Errorf("wxpay mchid / mch_serial_no 未配置")
	}

	bodyStr := ""
	var rdr io.Reader
	if bodyObj != nil {
		b, _ := json.Marshal(bodyObj)
		bodyStr = string(b)
		rdr = bytes.NewReader(b)
	}

	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	ts := strconv.FormatInt(time.Now().Unix(), 10)

	signMsg := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n", method, pathWithQuery, ts, nonce, bodyStr)
	digest := sha256.Sum256([]byte(signMsg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return 0, nil, err
	}
	authHeader := fmt.Sprintf(`WECHATPAY2-SHA256-RSA2048 mchid="%s",nonce_str="%s",timestamp="%s",serial_no="%s",signature="%s"`,
		mchID, nonce, ts, serial, base64.StdEncoding.EncodeToString(sig))

	target := wxBase(cfg) + pathWithQuery
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := HTTPClientForURL(target).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, raw, err
}

func (w *wxpayDriver) Pay(ctx context.Context, in PayInput) (PayResult, error) {
	way := strings.ToUpper(nonEmpty(in.WayCode, "WX_NATIVE"))
	notifyURL := nonEmpty(in.NotifyURL, strings.TrimRight(in.PublicBase, "/")+"/api/pay/notify/wxpay")
	payload := map[string]any{
		"appid":        strings.TrimSpace(in.Config["appid"]),
		"mchid":        strings.TrimSpace(in.Config["mchid"]),
		"description":  nonEmpty(in.Subject, "Order "+in.OrderNo),
		"out_trade_no": in.OrderNo,
		"notify_url":   notifyURL,
		"amount": map[string]any{
			"total":    in.Amount,
			"currency": strings.ToUpper(nonEmpty(in.Currency, "CNY")),
		},
	}

	var apiPath string
	switch way {
	case "WX_H5":
		apiPath = "/v3/pay/transactions/h5"
		ip := nonEmpty(in.ClientIP, "127.0.0.1")
		payload["scene_info"] = map[string]any{
			"payer_client_ip": ip,
			"h5_info":         map[string]string{"type": "Wap"},
		}
	case "WX_JSAPI":
		apiPath = "/v3/pay/transactions/jsapi"
		payload["payer"] = map[string]string{"openid": in.Extra["openid"]}
	default:
		apiPath = "/v3/pay/transactions/native"
	}

	status, raw, err := wxCall(ctx, in.Config, http.MethodPost, apiPath, payload)
	if err != nil {
		return PayResult{}, err
	}
	var out struct {
		CodeURL  string `json:"code_url"`
		H5URL    string `json:"h5_url"`
		PrepayID string `json:"prepay_id"`
		Message  string `json:"message"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 {
		return PayResult{}, fmt.Errorf("wxpay HTTP %d: %s", status, nonEmpty(out.Message, string(raw)))
	}
	payURL := nonEmpty(out.CodeURL, out.H5URL)
	cred := map[string]string{}
	if out.CodeURL != "" {
		cred["codeUrl"] = out.CodeURL
	}
	if out.H5URL != "" {
		cred["h5Url"] = out.H5URL
	}
	if out.PrepayID != "" {
		cred["prepayId"] = out.PrepayID
	}
	return PayResult{
		State:      StateWaiting,
		PayURL:     payURL,
		Credential: cred,
	}, nil
}

func (w *wxpayDriver) QueryOrder(ctx context.Context, in QueryOrderInput) (PayResult, error) {
	path := fmt.Sprintf("/v3/pay/transactions/out-trade-no/%s?mchid=%s",
		url.PathEscape(in.OrderNo), url.QueryEscape(strings.TrimSpace(in.Config["mchid"])))
	status, raw, err := wxCall(ctx, in.Config, http.MethodGet, path, nil)
	if err != nil || status >= 500 {
		return PayResult{State: StateWaiting}, err
	}
	var out struct {
		TradeState    string `json:"trade_state"` // SUCCESS | NOTPAY | CLOSED | PAYERROR
		TransactionID string `json:"transaction_id"`
		Amount        struct {
			PayerTotal int64 `json:"payer_total"`
		} `json:"amount"`
	}
	_ = json.Unmarshal(raw, &out)
	switch out.TradeState {
	case "SUCCESS":
		return PayResult{State: StateSuccess, ChannelOrderNo: out.TransactionID, PaidAmount: out.Amount.PayerTotal}, nil
	case "CLOSED", "REVOKED":
		return PayResult{State: StateClosed, ChannelOrderNo: out.TransactionID}, nil
	case "PAYERROR":
		return PayResult{State: StateFail, ChannelOrderNo: out.TransactionID}, nil
	default:
		return PayResult{State: StateWaiting, ChannelOrderNo: out.TransactionID}, nil
	}
}

func (w *wxpayDriver) CloseOrder(ctx context.Context, in QueryOrderInput) error {
	path := fmt.Sprintf("/v3/pay/transactions/out-trade-no/%s/close", url.PathEscape(in.OrderNo))
	_, _, err := wxCall(ctx, in.Config, http.MethodPost, path, map[string]string{"mchid": strings.TrimSpace(in.Config["mchid"])})
	return err
}

func (w *wxpayDriver) Refund(ctx context.Context, in RefundInput) (RefundResult, error) {
	payload := map[string]any{
		"out_trade_no":  in.OrderNo,
		"out_refund_no": in.RefundNo,
		"reason":        nonEmpty(in.Reason, "订单退款"),
		"amount": map[string]any{
			"refund":   in.RefundAmount,
			"total":    in.PayAmount,
			"currency": "CNY",
		},
	}
	status, raw, err := wxCall(ctx, in.Config, http.MethodPost, "/v3/refund/domestic/refunds", payload)
	if err != nil {
		return RefundResult{}, err
	}
	var out struct {
		RefundID string `json:"refund_id"`
		Status   string `json:"status"` // SUCCESS | PROCESSING | CLOSED | ABNORMAL
		Message  string `json:"message"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 {
		return RefundResult{State: StateFail, ErrMsg: nonEmpty(out.Message, fmt.Sprintf("HTTP %d", status))}, nil
	}
	if out.Status == "SUCCESS" {
		return RefundResult{State: StateSuccess, ChannelRefundNo: out.RefundID}, nil
	}
	if out.Status == "CLOSED" || out.Status == "ABNORMAL" {
		return RefundResult{State: StateFail, ChannelRefundNo: out.RefundID}, nil
	}
	return RefundResult{State: StateWaiting, ChannelRefundNo: out.RefundID}, nil
}

func (w *wxpayDriver) QueryRefund(ctx context.Context, in QueryRefundInput) (RefundResult, error) {
	status, raw, err := wxCall(ctx, in.Config, http.MethodGet, "/v3/refund/domestic/refunds/"+url.PathEscape(in.RefundNo), nil)
	if err != nil || status >= 500 {
		return RefundResult{State: StateWaiting}, err
	}
	var out struct {
		RefundID string `json:"refund_id"`
		Status   string `json:"status"`
	}
	_ = json.Unmarshal(raw, &out)
	switch out.Status {
	case "SUCCESS":
		return RefundResult{State: StateSuccess, ChannelRefundNo: out.RefundID}, nil
	case "CLOSED", "ABNORMAL":
		return RefundResult{State: StateFail, ChannelRefundNo: out.RefundID}, nil
	default:
		return RefundResult{State: StateWaiting, ChannelRefundNo: out.RefundID}, nil
	}
}

func (w *wxpayDriver) Transfer(ctx context.Context, in TransferInput) (TransferResult, error) {
	payload := map[string]any{
		"appid":               strings.TrimSpace(in.Config["appid"]),
		"out_batch_no":        in.TransferNo,
		"batch_name":          nonEmpty(in.Remark, "商家转账"),
		"batch_remark":        nonEmpty(in.Remark, "商家转账"),
		"total_amount":        in.Amount,
		"total_num":           1,
		"transfer_detail_list": []map[string]any{
			{
				"out_detail_no":   in.TransferNo,
				"transfer_amount": in.Amount,
				"transfer_remark": nonEmpty(in.Remark, "转账"),
				"openid":          in.PayeeAccount,
			},
		},
	}
	status, raw, err := wxCall(ctx, in.Config, http.MethodPost, "/v3/transfer/batches", payload)
	if err != nil {
		return TransferResult{}, err
	}
	var out struct {
		BatchID     string `json:"batch_id"`
		BatchStatus string `json:"batch_status"`
		Message     string `json:"message"`
	}
	_ = json.Unmarshal(raw, &out)
	if status >= 300 || out.BatchID == "" {
		return TransferResult{State: StateFail, ErrMsg: nonEmpty(out.Message, fmt.Sprintf("HTTP %d", status))}, nil
	}
	if out.BatchStatus == "FINISHED" {
		return TransferResult{State: StateSuccess, ChannelTransferNo: out.BatchID}, nil
	}
	return TransferResult{State: StateWaiting, ChannelTransferNo: out.BatchID}, nil
}

func (w *wxpayDriver) QueryTransfer(ctx context.Context, in QueryTransferInput) (TransferResult, error) {
	path := fmt.Sprintf("/v3/transfer/batches/out-batch-no/%s?need_query_detail=false", url.PathEscape(in.TransferNo))
	status, raw, err := wxCall(ctx, in.Config, http.MethodGet, path, nil)
	if err != nil || status >= 500 {
		return TransferResult{State: StateWaiting}, err
	}
	var out struct {
		TransferBatch struct {
			BatchID     string `json:"batch_id"`
			BatchStatus string `json:"batch_status"` // ACCEPTED | PROCESSING | FINISHED | CLOSED
		} `json:"transfer_batch"`
	}
	_ = json.Unmarshal(raw, &out)
	switch out.TransferBatch.BatchStatus {
	case "FINISHED":
		return TransferResult{State: StateSuccess, ChannelTransferNo: out.TransferBatch.BatchID}, nil
	case "CLOSED":
		return TransferResult{State: StateFail, ChannelTransferNo: out.TransferBatch.BatchID}, nil
	default:
		return TransferResult{State: StateWaiting, ChannelTransferNo: out.TransferBatch.BatchID}, nil
	}
}

func (w *wxpayDriver) ParseNotify(r *http.Request, cfg map[string]string) (NotifyEvent, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return NotifyEvent{}, err
	}
	if pubPEM := strings.TrimSpace(cfg["wx_public_key"]); pubPEM != "" {
		pub, err := parseRSAPublicKeyOrCertPEM(pubPEM)
		if err != nil {
			return NotifyEvent{}, err
		}
		ts := r.Header.Get("Wechatpay-Timestamp")
		nonce := r.Header.Get("Wechatpay-Nonce")
		sigB64 := r.Header.Get("Wechatpay-Signature")
		sig, err := base64.StdEncoding.DecodeString(sigB64)
		if err != nil {
			return NotifyEvent{}, fmt.Errorf("invalid Wechatpay-Signature base64")
		}
		msg := fmt.Sprintf("%s\n%s\n%s\n", ts, nonce, string(body))
		sum := sha256.Sum256([]byte(msg))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
			return NotifyEvent{}, fmt.Errorf("Wechatpay-Signature verify failed: %w", err)
		}
	}

	v3Key := strings.TrimSpace(cfg["api_v3_key"])
	if len(v3Key) != 32 {
		return NotifyEvent{}, fmt.Errorf("wxpay api_v3_key must be 32 bytes")
	}
	var env struct {
		EventType string `json:"event_type"`
		Resource  struct {
			Ciphertext     string `json:"ciphertext"`
			Nonce          string `json:"nonce"`
			AssociatedData string `json:"associated_data"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return NotifyEvent{}, err
	}
	cipherBytes, err := base64.StdEncoding.DecodeString(env.Resource.Ciphertext)
	if err != nil {
		return NotifyEvent{}, err
	}
	block, err := aes.NewCipher([]byte(v3Key))
	if err != nil {
		return NotifyEvent{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return NotifyEvent{}, err
	}
	plain, err := gcm.Open(nil, []byte(env.Resource.Nonce), cipherBytes, []byte(env.Resource.AssociatedData))
	if err != nil {
		return NotifyEvent{}, fmt.Errorf("wxpay AEAD decrypt failed: %w", err)
	}

	if strings.HasPrefix(env.EventType, "TRANSACTION.") {
		var tx struct {
			OutTradeNo    string `json:"out_trade_no"`
			TransactionID string `json:"transaction_id"`
			TradeState    string `json:"trade_state"`
			Amount        struct {
				Total int64 `json:"total"`
			} `json:"amount"`
		}
		if err := json.Unmarshal(plain, &tx); err != nil {
			return NotifyEvent{}, err
		}
		st := StateWaiting
		if tx.TradeState == "SUCCESS" {
			st = StateSuccess
		}
		return NotifyEvent{
			Kind:           "pay",
			OrderNo:        tx.OutTradeNo,
			ChannelNo:      tx.TransactionID,
			State:          st,
			Amount:         tx.Amount.Total,
			AckStatus:      200,
			AckContentType: "application/json",
			AckBody:        `{"code":"SUCCESS","message":"成功"}`,
		}, nil
	}
	return NotifyEvent{Kind: "ignore", AckStatus: 200, AckContentType: "application/json", AckBody: `{"code":"SUCCESS","message":"成功"}`}, nil
}
