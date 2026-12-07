package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfcrypto"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type CryptoKeyRow struct {
	KID         string    `gorm:"column:kid;primaryKey" json:"kid"`
	TenantID    int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Curve       string    `gorm:"column:curve;not null;default:'P-256'" json:"curve"`
	PrivKeyEnc  string    `gorm:"column:priv_key_enc;not null" json:"-"`
	PubKeyB64   string    `gorm:"column:pub_key_b64;not null" json:"pubKey"`
	Fingerprint string    `gorm:"column:fingerprint;not null" json:"fingerprint"`
	Status      string    `gorm:"column:status;not null;default:'active'" json:"status"` // active | retiring | revoked
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (CryptoKeyRow) TableName() string { return pform.TableName("crypto_keys") }

type CryptoChannelRow struct {
	ID              string    `gorm:"column:id;primaryKey" json:"id"`
	TenantID        int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Name            string    `gorm:"column:name;not null" json:"name"`
	Mode            string    `gorm:"column:mode;not null;default:'both'" json:"mode"` // ecdh | psk | both
	PSKSecretEnc    string    `gorm:"column:psk_secret_enc;not null;default:''" json:"-"`
	HasPSK          bool      `gorm:"-" json:"hasPsk"`
	AllowedPrefixes string    `gorm:"column:allowed_prefixes;not null;default:'/api/,/auth/'" json:"allowedPrefixes"`
	MaxSkewSec      int       `gorm:"column:max_skew_sec;not null;default:300" json:"maxSkewSec"`
	RequireAuth     bool      `gorm:"column:require_auth;not null;default:false" json:"requireAuth"`
	Enabled         bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	ReqCount        int64     `gorm:"column:req_count;not null;default:0" json:"reqCount"`
	UpdatedAt       time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (CryptoChannelRow) TableName() string { return pform.TableName("crypto_channels") }

type CryptoNonceRow struct {
	NonceKey  string `gorm:"column:nonce_key;primaryKey"`
	ExpiresAt int64  `gorm:"column:expires_at;not null"`
}

func (CryptoNonceRow) TableName() string { return pform.TableName("crypto_nonces") }

// TunnelRequestWire 客户端发往 POST /api/crypto/tunnel（或 /api/crypto/public/echo）的外层密文信封。
type TunnelRequestWire struct {
	V       int    `json:"v"`
	Channel string `json:"channel,omitempty"` // 默认 "default"
	Mode    string `json:"mode"`              // "ecdh" | "psk"
	KID     string `json:"kid,omitempty"`     // ECDH 模式下服务端密钥 ID
	EPK     string `json:"epk,omitempty"`     // ECDH 模式下客户端临时公钥（Base64 65B P-256 uncompressed）
	IV      string `json:"iv"`                // Base64 12B GCM IV
	CT      string `json:"ct"`                // Base64 (密文 || 16B GCM Tag)
	TS      int64  `json:"ts"`                // 秒级 Unix 时间戳
	Nonce   string `json:"nonce"`             // 随机防重放 Nonce
}

// TunnelInnerRequest 解密后的内层真实业务请求载荷。
type TunnelInnerRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
}

// TunnelInnerResponse 准备重新加密返回给客户端的内层响应结构。
type TunnelInnerResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body"`
}

var tunnelHTTPClient = &http.Client{Timeout: 25 * time.Second}

func gatewayBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("GATEWAY_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://gateway:8000"
}

func ensureActiveKeyAndDefaultChannel(db *gorm.DB) error {
	var count int64
	if err := db.Model(&CryptoKeyRow{}).Where("tenant_id = ? AND status = ?", 0, "active").Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		if _, err := rotateECDHKey(db, 0); err != nil {
			return err
		}
	}

	pskHex := randomHexBytes(32)
	encPSK, err := encryptAtRest(db, []byte(pskHex))
	if err != nil {
		return err
	}
	defaultCh := CryptoChannelRow{
		ID:              "default",
		TenantID:        0,
		Name:            "默认全栈安全通道 (Web / App)",
		Mode:            "both",
		PSKSecretEnc:    encPSK,
		AllowedPrefixes: "/api/,/auth/",
		MaxSkewSec:      300,
		RequireAuth:     false,
		Enabled:         true,
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).Create(&defaultCh).Error
}

func rotateECDHKey(db *gorm.DB, tenantID int) (*CryptoKeyRow, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pubBytes := priv.PublicKey().Bytes()
	fpSum := sha256.Sum256(pubBytes)
	fp := hex.EncodeToString(fpSum[:8])
	kid := "k-" + time.Now().UTC().Format("20060102") + "-" + fp[:8]

	encPriv, err := encryptAtRest(db, priv.Bytes())
	if err != nil {
		return nil, err
	}
	row := CryptoKeyRow{
		KID:         kid,
		TenantID:    tenantID,
		Curve:       "P-256",
		PrivKeyEnc:  encPriv,
		PubKeyB64:   base64.StdEncoding.EncodeToString(pubBytes),
		Fingerprint: fp,
		Status:      "active",
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if uerr := tx.Model(&CryptoKeyRow{}).
			Where("tenant_id = ? AND status = ?", tenantID, "active").
			Update("status", "retiring").Error; uerr != nil {
			return uerr
		}
		return tx.Create(&row).Error
	})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func randomHexBytes(n int) string {
	b := make([]byte, n)
	_, _ = io.ReadFull(rand.Reader, b)
	return hex.EncodeToString(b)
}

func consumeAntiReplayNonce(db *gorm.DB, channelID, nonce string, ts, now int64, maxSkew int) error {
	nonce = strings.TrimSpace(nonce)
	if len(nonce) < 6 || len(nonce) > 128 {
		return errors.New("nonce must be 6..128 chars")
	}
	if maxSkew <= 0 {
		maxSkew = 300
	}
	if ts == 0 || int64(math.Abs(float64(now-ts))) > int64(maxSkew) {
		return errors.New("request timestamp expired or out of skew window")
	}

	// Prune expired nonces opportunistically
	_ = db.Where("expires_at < ?", now).Delete(&CryptoNonceRow{}).Error

	key := channelID + ":" + nonce
	res := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "nonce_key"}},
		DoNothing: true,
	}).Create(&CryptoNonceRow{
		NonceKey:  key,
		ExpiresAt: now + int64(maxSkew) + 60,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errReplayDetected
	}
	return nil
}

var errReplayDetected = errors.New("replay detected: duplicate nonce")

func isPathAllowedForChannel(rawPath, allowedCSV string) bool {
	p := strings.TrimSpace(rawPath)
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, "..") {
		return false
	}
	// Never allow recursive tunnel loops or internal admin bypass
	if strings.HasPrefix(p, "/internal/") || strings.HasPrefix(p, "/api/crypto/tunnel") {
		return false
	}
	for _, pref := range strings.FieldsFunc(allowedCSV, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	}) {
		pref = strings.TrimSpace(pref)
		if pref != "" && strings.HasPrefix(p, pref) {
			return true
		}
	}
	return false
}

// openWireAndDeriveSession 解密请求载荷并返回 (明文 JSON, 32字节响应加密密钥, kid)。
func openWireAndDeriveSession(db *gorm.DB, wire TunnelRequestWire) ([]byte, []byte, string, *CryptoChannelRow, error) {
	chID := strings.ToLower(strings.TrimSpace(wire.Channel))
	if chID == "" {
		chID = "default"
	}
	var ch CryptoChannelRow
	if err := db.Where("id = ? AND enabled = ?", chID, true).First(&ch).Error; err != nil {
		return nil, nil, "", nil, errors.New("crypto channel not found or disabled")
	}

	now := time.Now().Unix()
	if err := consumeAntiReplayNonce(db, ch.ID, wire.Nonce, wire.TS, now, ch.MaxSkewSec); err != nil {
		return nil, nil, "", &ch, err
	}

	mode := strings.ToLower(strings.TrimSpace(wire.Mode))
	if mode == "" {
		if wire.EPK != "" {
			mode = "ecdh"
		} else {
			mode = "psk"
		}
	}
	if ch.Mode != "both" && ch.Mode != mode {
		return nil, nil, "", &ch, fmt.Errorf("channel %q only allows %s mode", ch.ID, ch.Mode)
	}

	ivBytes, err := decodeBase64Flexible(wire.IV)
	if err != nil || len(ivBytes) != 12 {
		return nil, nil, "", &ch, errors.New("invalid 12-byte iv")
	}

	switch mode {
	case "ecdh":
		var keyRow CryptoKeyRow
		allowedTenants := []int{0}
		if ch.TenantID > 0 {
			allowedTenants = []int{ch.TenantID, 0}
		}
		q := db.Where("tenant_id IN ? AND status IN ?", allowedTenants, []string{"active", "retiring"})
		if strings.TrimSpace(wire.KID) != "" {
			q = q.Where("kid = ?", strings.TrimSpace(wire.KID))
		} else {
			q = q.Order("tenant_id DESC, created_at DESC")
		}
		if err := q.First(&keyRow).Error; err != nil {
			return nil, nil, "", &ch, errors.New("unknown or revoked server key kid")
		}
		privBytes, err := decryptAtRest(db, keyRow.PrivKeyEnc)
		if err != nil {
			return nil, nil, "", &ch, fmt.Errorf("decrypt server key: %w", err)
		}
		privKey, err := ecdh.P256().NewPrivateKey(privBytes)
		if err != nil {
			return nil, nil, "", &ch, err
		}
		epkBytes, err := decodeBase64Flexible(wire.EPK)
		if err != nil {
			return nil, nil, "", &ch, errors.New("invalid client epk")
		}
		reqKey, resKey, err := pfcrypto.DeriveECDHKeys(privKey, epkBytes, ivBytes, keyRow.KID)
		if err != nil {
			return nil, nil, "", &ch, err
		}
		plain, err := pfcrypto.DecryptAESGCM(reqKey, pfcrypto.Envelope{IV: wire.IV, CT: wire.CT})
		if err != nil {
			return nil, nil, "", &ch, errors.New("ecdh payload authentication/decryption failed")
		}
		return plain, resKey, keyRow.KID, &ch, nil

	case "psk":
		if strings.TrimSpace(ch.PSKSecretEnc) == "" {
			return nil, nil, "", &ch, errors.New("channel has no PSK configured")
		}
		pskPlain, err := decryptAtRest(db, ch.PSKSecretEnc)
		if err != nil {
			return nil, nil, "", &ch, err
		}
		reqKey, err := pfcrypto.HKDFSHA256(pskPlain, ivBytes, []byte("pf-crypto-req:"+ch.ID), 32)
		if err != nil {
			return nil, nil, "", &ch, err
		}
		resKey, err := pfcrypto.HKDFSHA256(pskPlain, ivBytes, []byte("pf-crypto-res:"+ch.ID), 32)
		if err != nil {
			return nil, nil, "", &ch, err
		}
		plain, err := pfcrypto.DecryptAESGCM(reqKey, pfcrypto.Envelope{IV: wire.IV, CT: wire.CT})
		if err != nil {
			return nil, nil, "", &ch, errors.New("psk payload authentication/decryption failed")
		}
		return plain, resKey, "psk:" + ch.ID, &ch, nil

	default:
		return nil, nil, "", &ch, fmt.Errorf("unsupported mode %q", mode)
	}
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func forwardInnerRequest(inner TunnelInnerRequest, outerAuth, outerCookie string) (*TunnelInnerResponse, error) {
	method := strings.ToUpper(strings.TrimSpace(inner.Method))
	if method == "" {
		method = http.MethodPost
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil, fmt.Errorf("unsupported inner method %q", method)
	}

	targetURL := gatewayBaseURL() + inner.Path
	var bodyReader io.Reader
	if len(inner.Body) > 0 && string(inner.Body) != "null" {
		bodyReader = bytes.NewReader(inner.Body)
	}
	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if outerAuth != "" {
		req.Header.Set("Authorization", outerAuth)
	}
	if outerCookie != "" {
		req.Header.Set("Cookie", outerCookie)
	}
	for k, v := range inner.Headers {
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl == "host" || kl == "content-length" || strings.HasPrefix(kl, "x-pf-") {
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := tunnelHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream gateway unreachable: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	var bodyJSON json.RawMessage
	if json.Valid(respBytes) {
		bodyJSON = json.RawMessage(respBytes)
	} else {
		wrapped, _ := json.Marshal(map[string]string{"raw": string(respBytes)})
		bodyJSON = wrapped
	}

	return &TunnelInnerResponse{
		Status: resp.StatusCode,
		Headers: map[string]string{
			"content-type": resp.Header.Get("Content-Type"),
		},
		Body: bodyJSON,
	}, nil
}
