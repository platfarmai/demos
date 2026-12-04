package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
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
	"github.com/platfarmai/sdk/go/pform"
)

func setupPayTestAuth(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	_ = os.WriteFile(pubFile, pubPEM, 0o600)
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()
	return priv
}

func signPayToken(t *testing.T, priv *rsa.PrivateKey, claims pfauth.Claims) string {
	t.Helper()
	claims.Issuer = "pf-auth"
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(time.Hour))
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStripeCollectWebhookRefundTransferAndOpenAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupPayTestAuth(t)

	adminTok := signPayToken(t, priv, pfauth.Claims{
		TokenType: "access",
		UserId:    1,
		Username:  "admin",
		Role:      "admin",
		TenantId:  0,
	})
	appTok := signPayToken(t, priv, pfauth.Claims{
		TokenType: "app",
		TenantId:  0,
		Scopes:    []string{"pay.order.write", "pay.order.read", "pay.refund.write"},
	})

	// Mock Stripe API server (Checkout Session + Refunds + Transfers)
	mockStripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":  "cs_test_12345",
				"url": "https://checkout.stripe.com/c/pay/cs_test_12345",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/checkout/sessions/cs_test_12345":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "cs_test_12345",
				"status":         "complete",
				"payment_status": "paid",
				"amount_total":   1990,
				"payment_intent": "pi_test_99999",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "re_test_88888",
				"status": "succeeded",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transfers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "tr_test_77777",
				"status": "paid",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockStripe.Close()

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	r, _ := newRouter(ormDB)

	// 1. Admin configures Stripe channel (encrypted in DB)
	cfgBody, _ := json.Marshal(map[string]any{
		"enabled": true,
		"values": map[string]string{
			"secret_key":     "sk_test_mock123",
			"webhook_secret": "whsec_mock_secret",
			"api_base":       mockStripe.URL,
		},
	})
	cfgReq := httptest.NewRequest(http.MethodPut, "/api/pay/admin/channels/stripe", bytes.NewReader(cfgBody))
	cfgReq.Header.Set("Authorization", "Bearer "+adminTok)
	cfgReq.Header.Set("Content-Type", "application/json")
	cfgW := httptest.NewRecorder()
	r.ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("configure stripe failed: %d %s", cfgW.Code, cfgW.Body.String())
	}

	// 2. External OpenAPI partner creates a Stripe Checkout order ($19.90)
	ordBody, _ := json.Marshal(map[string]any{
		"mchOrderNo": "ext_ord_001",
		"ifCode":     "stripe",
		"amount":     1990,
		"currency":   "USD",
		"subject":    "SaaS Pro Yearly",
	})
	ordReq := httptest.NewRequest(http.MethodPost, "/api/pay/v1/orders", bytes.NewReader(ordBody))
	ordReq.Header.Set("Authorization", "Bearer "+appTok)
	ordReq.Header.Set("Content-Type", "application/json")
	ordW := httptest.NewRecorder()
	r.ServeHTTP(ordW, ordReq)
	if ordW.Code != http.StatusOK {
		t.Fatalf("create stripe order failed: %d %s", ordW.Code, ordW.Body.String())
	}
	var created struct {
		OrderNo string `json:"orderNo"`
		PayURL  string `json:"payUrl"`
		State   string `json:"state"`
	}
	_ = json.Unmarshal(ordW.Body.Bytes(), &created)
	if created.OrderNo == "" || !strings.Contains(created.PayURL, "checkout.stripe.com") {
		t.Fatalf("unexpected stripe order response: %+v", created)
	}

	// 3. Stripe signed webhook arrives (checkout.session.completed) -> transitions WAITING -> SUCCESS
	whPayload, _ := json.Marshal(map[string]any{
		"type": "checkout.session.completed",
		"data": map[string]any{
			"object": map[string]any{
				"id":                  "cs_test_12345",
				"client_reference_id": created.OrderNo,
				"payment_intent":      "pi_test_99999",
				"payment_status":      "paid",
				"amount_total":        1990,
			},
		},
	})
	ts := fmt.Sprintf("%d", time.Now().Unix())
	mac := hmac.New(sha256.New, []byte("whsec_mock_secret"))
	mac.Write([]byte(ts + "."))
	mac.Write(whPayload)
	sig := fmt.Sprintf("t=%s,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))

	whReq := httptest.NewRequest(http.MethodPost, "/api/pay/notify/stripe/0", bytes.NewReader(whPayload))
	whReq.Header.Set("Stripe-Signature", sig)
	whW := httptest.NewRecorder()
	r.ServeHTTP(whW, whReq)
	if whW.Code != http.StatusOK {
		t.Fatalf("stripe webhook failed: %d %s", whW.Code, whW.Body.String())
	}

	// Verify order is now SUCCESS
	qReq := httptest.NewRequest(http.MethodGet, "/api/pay/v1/orders/ext_ord_001", nil)
	qReq.Header.Set("Authorization", "Bearer "+appTok)
	qW := httptest.NewRecorder()
	r.ServeHTTP(qW, qReq)
	if qW.Code != http.StatusOK || !strings.Contains(qW.Body.String(), `"state":"SUCCESS"`) {
		t.Fatalf("expected SUCCESS order, got: %d %s", qW.Code, qW.Body.String())
	}

	// 4. Partial refund ($5.00 = 500 cents) + verify over-refund ($16.00 > remaining $14.90) is rejected!
	ref1, _ := json.Marshal(map[string]any{"orderNo": created.OrderNo, "mchRefundNo": "ref_001", "amount": 500, "reason": "partial"})
	refReq := httptest.NewRequest(http.MethodPost, "/api/pay/v1/refunds", bytes.NewReader(ref1))
	refReq.Header.Set("Authorization", "Bearer "+appTok)
	refReq.Header.Set("Content-Type", "application/json")
	refW := httptest.NewRecorder()
	r.ServeHTTP(refW, refReq)
	if refW.Code != http.StatusOK || !strings.Contains(refW.Body.String(), `"state":"SUCCESS"`) {
		t.Fatalf("partial refund failed: %d %s", refW.Code, refW.Body.String())
	}

	overRef, _ := json.Marshal(map[string]any{"orderNo": created.OrderNo, "mchRefundNo": "ref_over", "amount": 1600})
	overReq := httptest.NewRequest(http.MethodPost, "/api/pay/v1/refunds", bytes.NewReader(overRef))
	overReq.Header.Set("Authorization", "Bearer "+appTok)
	overReq.Header.Set("Content-Type", "application/json")
	overW := httptest.NewRecorder()
	r.ServeHTTP(overW, overReq)
	if overW.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on over-refund, got %d: %s", overW.Code, overW.Body.String())
	}

	// 5. Admin initiates Stripe Connect Transfer ($10.00) with idempotency protection
	trBody, _ := json.Marshal(map[string]any{
		"mchTransferNo":  "tr_001",
		"ifCode":         "stripe",
		"amount":         1000,
		"currency":       "USD",
		"payeeAccount":   "acct_123456",
		"remark":         "Creator payout",
		"idempotencyKey": "idem_tr_001",
	})
	trReq := httptest.NewRequest(http.MethodPost, "/api/pay/v1/transfers", bytes.NewReader(trBody))
	trReq.Header.Set("Authorization", "Bearer "+adminTok)
	trReq.Header.Set("Content-Type", "application/json")
	trW := httptest.NewRecorder()
	r.ServeHTTP(trW, trReq)
	if trW.Code != http.StatusOK || !strings.Contains(trW.Body.String(), `"tr_test_77777"`) {
		t.Fatalf("stripe transfer failed: %d %s", trW.Code, trW.Body.String())
	}

	// 6. Console Inertia HTML check
	cReq := httptest.NewRequest(http.MethodGet, "/api/pay/console", nil)
	cReq.Header.Set("Authorization", "Bearer "+adminTok)
	cW := httptest.NewRecorder()
	r.ServeHTTP(cW, cReq)
	if cW.Code != http.StatusOK || !strings.Contains(cW.Body.String(), `/api/pay/console/assets/`) {
		t.Fatalf("pay console HTML failed: %d", cW.Code)
	}
}
