package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfcrypto"
	"github.com/platfarmai/sdk/go/pform"
)

func mintAdminJWT(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin",
		"role":      "admin",
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestECDHTunnelKeyRotationGraceAndReplayRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminJWT := mintAdminJWT(t)

	// Mock internal gateway downstream service (/api/pay/orders)
	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/pay/orders" && r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderNo":  "PAY-9001",
				"authHdr":  r.Header.Get("Authorization"),
				"received": json.RawMessage(raw),
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockGateway.Close()

	t.Setenv("GATEWAY_URL", mockGateway.URL)
	origClient := tunnelHTTPClient
	tunnelHTTPClient = mockGateway.Client()
	defer func() { tunnelHTTPClient = origClient }()

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initCryptoDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	// 1. Handshake fetches initial active P-256 public key (kid1)
	hsW := httptest.NewRecorder()
	r.ServeHTTP(hsW, httptest.NewRequest(http.MethodGet, "/api/crypto/public/handshake", nil))
	if hsW.Code != 200 {
		t.Fatalf("handshake failed: %d %s", hsW.Code, hsW.Body.String())
	}
	var hs struct {
		KID        string `json:"kid"`
		PubKey     string `json:"pubKey"`
		ServerTime int64  `json:"serverTime"`
	}
	_ = json.Unmarshal(hsW.Body.Bytes(), &hs)
	srvPubBytes, _ := base64.StdEncoding.DecodeString(hs.PubKey)

	// 2. Rotate key BEFORE client sends request -> kid1 transitions to "retiring", must STILL decrypt seamlessly!
	rotReq := httptest.NewRequest(http.MethodPost, "/api/crypto/admin/keys/rotate", nil)
	rotReq.Header.Set("Authorization", "Bearer "+adminJWT)
	rotW := httptest.NewRecorder()
	r.ServeHTTP(rotW, rotReq)
	if rotW.Code != 200 {
		t.Fatalf("key rotate failed: %d %s", rotW.Code, rotW.Body.String())
	}

	// 3. Client encrypts inner request to /api/pay/orders using retiring kid1
	cliPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	iv := make([]byte, 12)
	_, _ = io.ReadFull(rand.Reader, iv)
	reqKey, resKey, err := pfcrypto.DeriveECDHKeys(cliPriv, srvPubBytes, iv, hs.KID)
	if err != nil {
		t.Fatal(err)
	}
	innerPlain, _ := json.Marshal(TunnelInnerRequest{
		Method: "POST",
		Path:   "/api/pay/orders",
		Body:   json.RawMessage(`{"amount":8800,"currency":"USD"}`),
	})
	encReq, err := pfcrypto.EncryptAESGCM(reqKey, hs.KID, innerPlain)
	if err != nil {
		t.Fatal(err)
	}
	// Note: EncryptAESGCM generates its own random IV; re-derive with encReq's IV so salt matches!
	usedIV, _ := base64.StdEncoding.DecodeString(encReq.IV)
	reqKey2, resKey2, _ := pfcrypto.DeriveECDHKeys(cliPriv, srvPubBytes, usedIV, hs.KID)
	_ = resKey
	// Seal with exact usedIV:
	encReq2, _ := sealWithExplicitIV(reqKey2, usedIV, innerPlain)

	wireBytes, _ := json.Marshal(TunnelRequestWire{
		V:       1,
		Channel: "default",
		Mode:    "ecdh",
		KID:     hs.KID,
		EPK:     base64.StdEncoding.EncodeToString(cliPriv.PublicKey().Bytes()),
		IV:      base64.StdEncoding.EncodeToString(usedIV),
		CT:      encReq2,
		TS:      time.Now().Unix(),
		Nonce:   "unique-tunnel-nonce-001",
	})

	tunReq := httptest.NewRequest(http.MethodPost, "/api/crypto/tunnel", bytes.NewReader(wireBytes))
	tunReq.Header.Set("Content-Type", "application/json")
	tunReq.Header.Set("Authorization", "Bearer "+adminJWT)
	tunW := httptest.NewRecorder()
	r.ServeHTTP(tunW, tunReq)
	if tunW.Code != 200 || tunW.Header().Get(pfcrypto.HeaderEncrypted) != "1" {
		t.Fatalf("tunnel call failed: %d %s", tunW.Code, tunW.Body.String())
	}

	var outEnv pfcrypto.Envelope
	_ = json.Unmarshal(tunW.Body.Bytes(), &outEnv)
	decRespBytes, err := pfcrypto.DecryptAESGCM(resKey2, outEnv)
	if err != nil {
		t.Fatalf("decrypt tunnel response failed: %v", err)
	}
	if !strings.Contains(string(decRespBytes), "PAY-9001") || !strings.Contains(string(decRespBytes), `"amount":8800`) {
		t.Fatalf("unexpected decrypted tunnel response: %s", string(decRespBytes))
	}

	// 4. Replaying identical wire envelope MUST return 409 Conflict
	replayReq := httptest.NewRequest(http.MethodPost, "/api/crypto/tunnel", bytes.NewReader(wireBytes))
	replayReq.Header.Set("Content-Type", "application/json")
	replayW := httptest.NewRecorder()
	r.ServeHTTP(replayW, replayReq)
	if replayW.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on replay, got %d %s", replayW.Code, replayW.Body.String())
	}

	// 5. Internal /internal/* path via tunnel MUST be blocked with 403 Forbidden
	forbidPlain, _ := json.Marshal(TunnelInnerRequest{Method: "POST", Path: "/internal/auth/external-login"})
	ctForbid, _ := sealWithExplicitIV(reqKey2, usedIV, forbidPlain)
	forbidWire, _ := json.Marshal(TunnelRequestWire{
		V: 1, Mode: "ecdh", KID: hs.KID,
		EPK: base64.StdEncoding.EncodeToString(cliPriv.PublicKey().Bytes()),
		IV:  base64.StdEncoding.EncodeToString(usedIV),
		CT:  ctForbid, TS: time.Now().Unix(), Nonce: "unique-tunnel-nonce-002",
	})
	forbidW := httptest.NewRecorder()
	r.ServeHTTP(forbidW, httptest.NewRequest(http.MethodPost, "/api/crypto/tunnel", bytes.NewReader(forbidWire)))
	if forbidW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for /internal/* tunnel attempt, got %d", forbidW.Code)
	}
}

func sealWithExplicitIV(key32, iv12, plaintext []byte) (string, error) {
	block, err := aes.NewCipher(key32)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nil, iv12, plaintext, nil)), nil
}

func TestCryptoTenantIsolationAndSuperAdminKeyRotationGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	_ = os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644)
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	pfauth.Load()

	signTok := func(userID int, role string, tenantID int) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":       "pf-auth",
			"aud":       "platfarm",
			"tokenType": "access",
			"userId":    userID,
			"username":  "u",
			"role":      role,
			"tenantId":  tenantID,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		s, _ := tok.SignedString(priv)
		return s
	}

	superAdminTok := signTok(1, "admin", 0)
	tenant2AdminTok := signTok(2, "admin", 2)
	tenant3AdminTok := signTok(3, "admin", 3)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initCryptoDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	// 1. Tenant admin (tenantId=2) MUST NOT rotate cluster-wide default key!
	rotDeny := httptest.NewRecorder()
	reqDeny := httptest.NewRequest(http.MethodPost, "/api/crypto/admin/keys/rotate", nil)
	reqDeny.Header.Set("Authorization", "Bearer "+tenant2AdminTok)
	r.ServeHTTP(rotDeny, reqDeny)
	if rotDeny.Code != http.StatusForbidden {
		t.Fatalf("tenant admin rotating cluster-wide key got %d, want 403", rotDeny.Code)
	}

	// 2. Superadmin (tenantId=0) CAN rotate cluster-wide default key!
	rotOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPost, "/api/crypto/admin/keys/rotate", nil)
	reqOK.Header.Set("Authorization", "Bearer "+superAdminTok)
	r.ServeHTTP(rotOK, reqOK)
	if rotOK.Code != http.StatusOK {
		t.Fatalf("superadmin key rotate failed: %d %s", rotOK.Code, rotOK.Body.String())
	}

	// 3. Tenant 2 admin CAN rotate its own tenant key (?tenantId=2) and create channel "t2-app", isolated from Tenant 3!
	rotT2 := httptest.NewRecorder()
	reqT2 := httptest.NewRequest(http.MethodPost, "/api/crypto/admin/keys/rotate?tenantId=2", nil)
	reqT2.Header.Set("Authorization", "Bearer "+tenant2AdminTok)
	r.ServeHTTP(rotT2, reqT2)
	if rotT2.Code != http.StatusOK {
		t.Fatalf("tenant 2 scoped key rotate failed: %d %s", rotT2.Code, rotT2.Body.String())
	}

	putCh := httptest.NewRecorder()
	reqPut := httptest.NewRequest(http.MethodPut, "/api/crypto/admin/channels/t2-app", strings.NewReader(`{"name":"T2 App","mode":"both","enabled":true}`))
	reqPut.Header.Set("Content-Type", "application/json")
	reqPut.Header.Set("Authorization", "Bearer "+tenant2AdminTok)
	r.ServeHTTP(putCh, reqPut)
	if putCh.Code != http.StatusOK {
		t.Fatalf("tenant 2 create channel failed: %d %s", putCh.Code, putCh.Body.String())
	}

	// Tenant 3 admin MUST NOT overwrite or delete Tenant 2's channel or default channel!
	hijackW := httptest.NewRecorder()
	reqHijack := httptest.NewRequest(http.MethodPut, "/api/crypto/admin/channels/t2-app", strings.NewReader(`{"name":"Hijack","mode":"both","enabled":true}`))
	reqHijack.Header.Set("Content-Type", "application/json")
	reqHijack.Header.Set("Authorization", "Bearer "+tenant3AdminTok)
	r.ServeHTTP(hijackW, reqHijack)
	if hijackW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 cross-tenant channel overwrite, got %d", hijackW.Code)
	}

	defMutW := httptest.NewRecorder()
	reqDef := httptest.NewRequest(http.MethodPost, "/api/crypto/admin/channels/default/rotate-psk", nil)
	reqDef.Header.Set("Authorization", "Bearer "+tenant2AdminTok)
	r.ServeHTTP(defMutW, reqDef)
	if defMutW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on tenant admin rotating default channel PSK, got %d", defMutW.Code)
	}
}
