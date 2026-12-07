package main

import (
	"bytes"
	"context"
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
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

func setupTestRSA(t *testing.T) *rsa.PrivateKey {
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
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()
	return priv
}

func mintAccessJWT(t *testing.T, priv *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    userID,
		"username":  username,
		"role":      role,
		"tenantId":  tenantID,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

type mockPlatform struct {
	mu           sync.Mutex
	configs      map[string]string
	configVer    int64
	failPay      bool
	payOrders    []pfclient.PayCreateOrderRequest
	fetchURLReqs []map[string]any
	ioImportReqs []map[string]any
	ioExportReqs []map[string]any
	scoutItems   []map[string]any
}

func newMockPlatformServer(t *testing.T) (*httptest.Server, *mockPlatform) {
	t.Helper()
	mp := &mockPlatform{
		configs: map[string]string{
			"quote_secret":       "0123456789abcdef0123456789abcdef0123456789abcdef",
			"quote_ttl_seconds":  "180",
			"default_markup_bps": "500", // +5%
			"ingest_secret":      "ingest-hmac-secret-key-for-tests",
		},
		configVer: 7,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mp.mu.Lock()
		defer mp.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/config/watch"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"changed": true,
				"version": mp.configVer,
				"configs": mp.configs,
			})
			return

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/healthz"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return

		case r.Method == http.MethodPost && (r.URL.Path == "/api/pay/v1/orders" || r.URL.Path == "/api/pay/orders"):
			var req pfclient.PayCreateOrderRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.payOrders = append(mp.payOrders, req)
			if mp.failPay {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "upstream payment provider unavailable"})
				return
			}
			_ = json.NewEncoder(w).Encode(pfclient.PayCreateOrderResult{
				OrderNo: fmt.Sprintf("PAY-%d", len(mp.payOrders)),
				State:   "WAITING",
				Status:  "WAITING",
				PayURL:  fmt.Sprintf("https://pay.example.test/checkout/PAY-%d", len(mp.payOrders)),
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/io/fetch-url":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.fetchURLReqs = append(mp.fetchURLReqs, req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"taskId":       int64(700 + len(mp.fetchURLReqs)),
				"resultFileId": int64(900 + len(mp.fetchURLReqs)),
				"status":       "succeeded",
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/io/imports":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.ioImportReqs = append(mp.ioImportReqs, req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"taskId":       int64(800 + len(mp.ioImportReqs)),
				"sourceFileId": int64(55),
				"status":       "pending",
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/io/exports":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.ioExportReqs = append(mp.ioExportReqs, req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"taskId": int64(850 + len(mp.ioExportReqs)),
				"status": "pending",
			})
			return

		case r.Method == http.MethodGet && r.URL.Path == "/api/scout/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": mp.scoutItems,
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return

		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "mock route not found: " + r.URL.Path})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, mp
}

func doReq(t *testing.T, r http.Handler, method, path, token string, body any, extraHeaders ...map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	var ct string
	switch v := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case []byte:
		reader = bytes.NewReader(v)
	case string:
		reader = bytes.NewReader([]byte(v))
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
		ct = "application/json"
	}
	req := httptest.NewRequest(method, path, reader)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, h := range extraHeaders {
		for k, val := range h {
			req.Header.Set(k, val)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// ── 1. Exact Micros Integer Pricing & Tier Math Tests ───────────────

func TestExactMicrosPricingAndTiers(t *testing.T) {
	micros, err := parseDecimalMicros("0.285")
	if err != nil || micros != 285_000 {
		t.Fatalf("parseDecimalMicros(0.285) = %d, %v", micros, err)
	}
	if got := formatMicros(285_000); got != "0.285" {
		t.Fatalf("formatMicros(285000) = %q, want 0.285", got)
	}
	if got := formatMicros(12_000_000); got != "12.00" {
		t.Fatalf("formatMicros(12000000) = %q, want 12.00", got)
	}

	tiers := []Tier{
		{MinAmount: 10, DiscountBps: 500},  // 5%
		{MinAmount: 50, DiscountBps: 1000}, // 10%
	}
	// 0.285 * 15 = 4.275 -> round half-up = 428 cents; 5% discount = round(428*500/10000) = round(21.4) = 21 cents -> 407 cents
	p, err := computePrice(285_000, 15, tiers)
	if err != nil {
		t.Fatalf("computePrice failed: %v", err)
	}
	if p.SubtotalCents != 428 || p.DiscountBps != 500 || p.DiscountCents != 21 || p.TotalCents != 407 {
		t.Fatalf("unexpected price breakdown: %+v", p)
	}
	if nt, ok := nextTier(tiers, 15); !ok || nt.MinAmount != 50 {
		t.Fatalf("expected next tier 50, got %+v (%v)", nt, ok)
	}

	// Markup bps math: 1000000 micros * +500 bps (+5%) = 1050000
	if adj := applyAdjustBps(1_000_000, 500); adj != 1_050_000 {
		t.Fatalf("applyAdjustBps = %d, want 1050000", adj)
	}
	if sm := sellableMax(5, 100, 10, 47); sm != 40 {
		t.Fatalf("sellableMax = %d, want 40", sm)
	}
}

// ── 2. Quote Signing, Tampering & Expiry Tests ──────────────────────

func TestQuoteSigningTamperingAndExpiry(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	s, err := newQuoteSigner("0123456789abcdef0123456789abcdef", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	claims := QuoteClaims{
		TenantID:        1,
		StoreKey:        "default",
		ProductID:       10,
		ProductSlug:     "cloud-pack",
		ProductName:     "Cloud Pack",
		VariantID:       20,
		SKUKey:          "std",
		VariantName:     "Standard",
		Amount:          10,
		Currency:        "USD",
		UnitPriceMicros: 285_000,
		SubtotalCents:   285,
		DiscountBps:     500,
		DiscountCents:   14,
		TotalCents:      271,
	}
	tok, err := s.issue(&claims)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "q1.") {
		t.Fatalf("expected q1. prefix, got %q", tok)
	}

	verified, err := s.verify(tok)
	if err != nil {
		t.Fatalf("verify valid token failed: %v", err)
	}
	if verified.TotalCents != 271 || verified.ID != claims.ID {
		t.Fatalf("unexpected verified claims: %+v", verified)
	}

	// Tampered signature must fail
	tampered := tok[:len(tok)-3] + "xxx"
	if _, err := s.verify(tampered); err != errQuoteInvalid {
		t.Fatalf("expected errQuoteInvalid for tampered token, got %v", err)
	}

	// Expired token must fail with errQuoteExpired
	now = now.Add(61 * time.Second)
	if _, err := s.verify(tok); err != errQuoteExpired {
		t.Fatalf("expected errQuoteExpired after TTL, got %v", err)
	}
}

// ── 3. End-to-End Catalog, Atomic Reservation, Replay Guard, Pay, Scout, IO & Inertia ──

func TestCatalogEndToEndFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)
	adminT1 := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	adminT2 := mintAccessJWT(t, priv, 2, "tenant2-admin", "admin", 2)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initCatalogDB(db); err != nil {
		t.Fatal(err)
	}

	mockSrv, mp := newMockPlatformServer(t)
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockSrv.URL,
		StaticToken: "svc-test-token",
	})
	cfgProv := newCatalogConfigProvider(pfc)
	baseNow := time.Now().UTC()
	cfgProv.now = func() time.Time { return baseNow }

	r := newRouter(db, pfc, cfgProv)

	// 3.1 Verify /me & capabilities & dynamic svc-config loading
	w := doReq(t, r, http.MethodGet, "/api/catalog/me", adminT1, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"capabilities":{"io":true,"pay":true,"scout":true}`) {
		t.Fatalf("GET /me status=%d body=%s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodGet, "/api/catalog/config/status", adminT1, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"svc-config"`) || !strings.Contains(w.Body.String(), `"quoteTtlSeconds":180`) {
		t.Fatalf("config/status unexpected: code=%d body=%s", w.Code, w.Body.String())
	}

	// 3.2 Create Product + Bulk Tiers + Micros SKU
	w = doReq(t, r, http.MethodPost, "/api/catalog/products", adminT1, map[string]any{
		"storeKey":   "main",
		"slug":       "api-credits",
		"name":       "API Compute Credits",
		"kind":       "digital",
		"currency":   "USD",
		"minAmount":  1,
		"maxAmount":  500,
		"stepAmount": 1,
		"tiers": []Tier{
			{MinAmount: 10, DiscountBps: 500},
			{MinAmount: 50, DiscountBps: 1000},
		},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create product failed: %d %s", w.Code, w.Body.String())
	}
	var prodResp struct {
		Product CatalogProduct `json:"product"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &prodResp)
	prodID := prodResp.Product.ID

	w = doReq(t, r, http.MethodPost, fmt.Sprintf("/api/catalog/products/%d/variants", prodID), adminT1, map[string]any{
		"skuKey":           "standard",
		"name":             "Standard Unit",
		"unitPriceDecimal": "0.285",
		"available":        25,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create variant failed: %d %s", w.Code, w.Body.String())
	}
	var varResp struct {
		Variant CatalogVariant `json:"variant"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &varResp)
	varID := varResp.Variant.ID

	// Tenant 2 must NOT see Tenant 1's product
	w = doReq(t, r, http.MethodGet, "/api/catalog/products", adminT2, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"products":[]`) {
		t.Fatalf("tenant isolation failed: %d %s", w.Code, w.Body.String())
	}

	// 3.3 Public Quote + Verify
	w = doReq(t, r, http.MethodPost, "/api/catalog/public/quote", "", map[string]any{
		"tenantId":  1,
		"variantId": varID,
		"amount":    15,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("public/quote failed: %d %s", w.Code, w.Body.String())
	}
	var qResp struct {
		QuoteToken string      `json:"quoteToken"`
		Claims     QuoteClaims `json:"claims"`
		Price      Price       `json:"price"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &qResp)
	if qResp.Price.TotalCents != 407 || qResp.Claims.DiscountBps != 500 {
		t.Fatalf("unexpected quote price: %+v", qResp.Price)
	}

	w = doReq(t, r, http.MethodPost, "/api/catalog/public/quote/verify", "", map[string]any{"quoteToken": qResp.QuoteToken})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"valid":true`) {
		t.Fatalf("quote/verify failed: %d %s", w.Code, w.Body.String())
	}

	// 3.4 Atomic Stock Reservation + Quote Replay Prevention + Oversell Guard + Release
	w = doReq(t, r, http.MethodPost, "/api/catalog/reservations", adminT1, map[string]any{
		"quoteToken": qResp.QuoteToken,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("reserve failed: %d %s", w.Code, w.Body.String())
	}
	var resResp ReserveResult
	_ = json.Unmarshal(w.Body.Bytes(), &resResp)

	// Remaining stock should now be 25 - 15 = 10
	var vCheck CatalogVariant
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 10 {
		t.Fatalf("stock after reserve = %d, want 10", vCheck.Available)
	}

	// Replaying the exact same quoteToken must return 409 Conflict AND keep stock at 10!
	// First issue a second quote for 15 units -> should fail oversell (stock is 10)
	w = doReq(t, r, http.MethodPost, "/api/catalog/reservations", adminT1, map[string]any{
		"quoteToken": qResp.QuoteToken,
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on replay/oversell, got %d %s", w.Code, w.Body.String())
	}

	// Test true quote replay when stock IS sufficient: quote for 5 units, reserve once (stock 10->5), replay -> 409 (stock stays 5)
	w = doReq(t, r, http.MethodPost, "/api/catalog/public/quote", "", map[string]any{
		"tenantId":  1,
		"variantId": varID,
		"amount":    5,
	})
	var q5 struct{ QuoteToken string `json:"quoteToken"` }
	_ = json.Unmarshal(w.Body.Bytes(), &q5)

	w = doReq(t, r, http.MethodPost, "/api/catalog/reservations", adminT1, map[string]any{"quoteToken": q5.QuoteToken})
	if w.Code != http.StatusCreated {
		t.Fatalf("reserve 5 failed: %d %s", w.Code, w.Body.String())
	}
	var res5 ReserveResult
	_ = json.Unmarshal(w.Body.Bytes(), &res5)

	w = doReq(t, r, http.MethodPost, "/api/catalog/reservations", adminT1, map[string]any{"quoteToken": q5.QuoteToken})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already been redeemed") {
		t.Fatalf("expected quote replay 409, got %d %s", w.Code, w.Body.String())
	}
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 5 {
		t.Fatalf("stock after rejected replay = %d, want 5", vCheck.Available)
	}

	// Release first reservation (15 units) -> stock 5 -> 20; double-release -> 409 & stock stays 20!
	w = doReq(t, r, http.MethodPost, fmt.Sprintf("/api/catalog/reservations/%d/release", resResp.Reservation.ID), adminT1, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("release failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodPost, fmt.Sprintf("/api/catalog/reservations/%d/release", resResp.Reservation.ID), adminT1, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("double release should be 409, got %d", w.Code)
	}
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 20 {
		t.Fatalf("stock after release = %d, want 20", vCheck.Available)
	}

	// 3.5 svc-pay Checkout Handoff (Success + Failure Stock Compensation)
	w = doReq(t, r, http.MethodPost, "/api/catalog/public/quote", "", map[string]any{
		"tenantId":  1,
		"variantId": varID,
		"amount":    10,
	})
	var qPay struct{ QuoteToken string `json:"quoteToken"` }
	_ = json.Unmarshal(w.Body.Bytes(), &qPay)

	w = doReq(t, r, http.MethodPost, "/api/catalog/checkout", adminT1, map[string]any{
		"quoteToken": qPay.QuoteToken,
		"channel":    "stripe",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("checkout failed: %d %s", w.Code, w.Body.String())
	}
	var payRes ReserveResult
	_ = json.Unmarshal(w.Body.Bytes(), &payRes)
	if payRes.Payment == nil || payRes.Payment.OrderNo != "PAY-1" || payRes.Reservation.PayOrderNo != "PAY-1" {
		t.Fatalf("unexpected pay handoff result: %+v", payRes)
	}
	mp.mu.Lock()
	firstPayReq := mp.payOrders[0]
	mp.mu.Unlock()
	if firstPayReq.NotifyURL != "/api/catalog/webhooks/pay" || firstPayReq.MchOrderNo != "CAT-"+payRes.Reservation.QuoteID {
		t.Fatalf("expected /api/catalog/webhooks/pay & CAT-quoteId, got %+v", firstPayReq)
	}
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 10 {
		t.Fatalf("stock after checkout = %d, want 10", vCheck.Available)
	}

	// Verify /api/catalog/webhooks/pay rejects unauthenticated webhook (401)
	payWhBody := map[string]any{
		"event":      "pay.order.succeeded",
		"orderNo":    "PAY-1",
		"mchOrderNo": "CAT-" + payRes.Reservation.QuoteID,
		"state":      "SUCCESS",
		"amount":     payRes.Reservation.TotalCents,
	}
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/pay", "", payWhBody)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /webhooks/pay, got %d %s", w.Code, w.Body.String())
	}

	// Authenticate via svc-pay service token -> commits reservation permanently & idempotently!
	paySvcTok := mintServiceJWT(t, priv, "svc-pay")
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/pay", paySvcTok, payWhBody)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"committed"`) {
		t.Fatalf("expected committed reservation from /webhooks/pay, got %d %s", w.Code, w.Body.String())
	}
	// Replay via PAY_WEBHOOK_SECRET X-PF-Pay-Signature -> duplicate:true, still 200!
	t.Setenv("PAY_WEBHOOK_SECRET", "cat-pay-wh-sec")
	rawPayWh, _ := json.Marshal(payWhBody)
	tsStr := fmt.Sprintf("%d", time.Now().Unix())
	whMac := hmac.New(sha256.New, []byte("cat-pay-wh-sec"))
	whMac.Write([]byte(tsStr + "."))
	whMac.Write(rawPayWh)
	paySig := fmt.Sprintf("t=%s,v1=%s", tsStr, hex.EncodeToString(whMac.Sum(nil)))
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/pay", "", rawPayWh, map[string]string{
		"Content-Type":       "application/json",
		"X-PF-Pay-Signature": paySig,
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"duplicate":true`) {
		t.Fatalf("expected idempotent duplicate:true on /webhooks/pay replay, got %d %s", w.Code, w.Body.String())
	}
	// Advance clock by 20 minutes (>15m hold) and run sweep-expired: committed reservation MUST NOT release stock (res5 of 5 units was still reserved, so res5 expires: 10 + 5 = 15, while paid 10 units remain permanently deducted!)
	baseNow = baseNow.Add(20 * time.Minute)
	w = doReq(t, r, http.MethodPost, "/api/catalog/reservations/sweep-expired", adminT1, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("sweep-expired failed: %d %s", w.Code, w.Body.String())
	}
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 15 {
		t.Fatalf("expected available=15 (unpaid 5 swept back, paid 10 permanently committed), got %d", vCheck.Available)
	}
	// Reset stock back to 10 so subsequent assertions stay unchanged
	_ = db.Model(&CatalogVariant{}).Where("id = ?", varID).Update("available", 10).Error

	// Simulate svc-pay failure -> stock MUST be compensated back to 10!
	mp.mu.Lock()
	mp.failPay = true
	mp.mu.Unlock()
	w = doReq(t, r, http.MethodPost, "/api/catalog/public/quote", "", map[string]any{
		"tenantId":  1,
		"variantId": varID,
		"amount":    4,
	})
	var qFail struct{ QuoteToken string `json:"quoteToken"` }
	_ = json.Unmarshal(w.Body.Bytes(), &qFail)
	w = doReq(t, r, http.MethodPost, "/api/catalog/checkout", adminT1, map[string]any{
		"quoteToken": qFail.QuoteToken,
		"channel":    "stripe",
	})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on svc-pay failure, got %d %s", w.Code, w.Body.String())
	}
	_ = db.First(&vCheck, varID).Error
	if vCheck.Available != 10 {
		t.Fatalf("stock must be compensated to 10 after pay failure, got %d", vCheck.Available)
	}
	mp.mu.Lock()
	mp.failPay = false
	mp.mu.Unlock()

	// 3.6 Scout Webhook Ingest: HMAC auth, markup bps, monotonic version guard, dedup, price_locked & svc-io fetch-url archival
	avail100 := int64(100)
	ingestPayload := IngestBatchRequest{
		TenantID:      1,
		StoreKey:      "default",
		SourceChannel: "partner-feed",
		SourceVersion: 10,
		ArchiveImages: true,
		Items: []IngestProductInput{
			{
				Slug:     "wireless-keyboard",
				Name:     "Mechanical Keyboard",
				Kind:     "goods",
				Currency: "USD",
				ImageURL: "https://cdn.example.test/kb.png",
				Variants: []IngestVariantInput{
					{
						SKUKey:            "tkl-black",
						Name:              "TKL Black",
						SourceUnitDecimal: "100.00",
						Available:         &avail100,
						SourceExternalID:  "ext-kb-1",
					},
				},
			},
		},
	}
	rawIngest, _ := json.Marshal(ingestPayload)
	mac := hmac.New(sha256.New, []byte("ingest-hmac-secret-key-for-tests"))
	mac.Write(rawIngest)
	sigHeader := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	// Unsigned request must be rejected 401
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/ingest", "", rawIngest)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook should be 401, got %d", w.Code)
	}

	// Signed request succeeds; +5% default markup from svc-config => 100.00 -> 105.00 (105_000_000 micros)
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/ingest", "", rawIngest, map[string]string{
		"Content-Type":        "application/json",
		"X-Catalog-Signature": sigHeader,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("signed webhook ingest failed: %d %s", w.Code, w.Body.String())
	}
	var kbVar CatalogVariant
	if err := db.Where("sku_key = ?", "tkl-black").First(&kbVar).Error; err != nil {
		t.Fatalf("ingested variant missing: %v", err)
	}
	if kbVar.UnitPriceMicros != 105_000_000 {
		t.Fatalf("expected +5%% markup -> 105000000 micros, got %d", kbVar.UnitPriceMicros)
	}
	var kbProd CatalogProduct
	_ = db.First(&kbProd, kbVar.ProductID).Error
	if kbProd.ImageFileID != 901 {
		t.Fatalf("expected archived image_file_id=901 from svc-io fetch-url, got %d", kbProd.ImageFileID)
	}

	// Re-sending identical payload triggers business-hash dedup
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/ingest", adminT1, ingestPayload)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skippedUnchanged":1`) {
		t.Fatalf("expected skippedUnchanged=1, got %d %s", w.Code, w.Body.String())
	}

	// Stale version (sourceVersion: 5 < 10) must be rejected as skippedStale
	stalePayload := ingestPayload
	stalePayload.SourceVersion = 5
	stalePayload.Items = append([]IngestProductInput(nil), ingestPayload.Items...)
	stalePayload.Items[0].Variants = []IngestVariantInput{{
		SKUKey:            "tkl-black",
		Name:              "TKL Black Stale",
		SourceUnitDecimal: "50.00",
		Available:         &avail100,
	}}
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/ingest", adminT1, stalePayload)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skippedStale":1`) {
		t.Fatalf("expected skippedStale=1, got %d %s", w.Code, w.Body.String())
	}

	// Lock price manually to 120.00, then ingest newer version 12 with source 200.00 -> unitPriceMicros MUST remain 120_000_000!
	w = doReq(t, r, http.MethodPatch, fmt.Sprintf("/api/catalog/variants/%d", kbVar.ID), adminT1, map[string]any{
		"unitPriceDecimal": "120.00",
		"priceLocked":      true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("lock variant price failed: %d %s", w.Code, w.Body.String())
	}
	newerPayload := ingestPayload
	newerPayload.SourceVersion = 12
	avail88 := int64(88)
	newerPayload.Items = []IngestProductInput{{
		Slug:     "wireless-keyboard",
		Name:     "Mechanical Keyboard",
		Kind:     "goods",
		Currency: "USD",
		ImageURL: "https://cdn.example.test/kb.png",
		Variants: []IngestVariantInput{{
			SKUKey:            "tkl-black",
			Name:              "TKL Black",
			SourceUnitDecimal: "200.00",
			Available:         &avail88,
		}},
	}}
	w = doReq(t, r, http.MethodPost, "/api/catalog/webhooks/ingest", adminT1, newerPayload)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"priceLockedKept":1`) {
		t.Fatalf("expected priceLockedKept=1, got %d %s", w.Code, w.Body.String())
	}
	_ = db.First(&kbVar, kbVar.ID).Error
	if kbVar.UnitPriceMicros != 120_000_000 || kbVar.SourceUnitMicros != 200_000_000 || kbVar.Available != 88 {
		t.Fatalf("price_locked invariant broken: %+v", kbVar)
	}

	// 3.7 Pull from svc-scout (/sync/from-scout)
	mp.mu.Lock()
	mp.scoutItems = []map[string]any{
		{
			"id":           42,
			"sourceId":     3,
			"sourceName":   "Tech Vendor Feed",
			"canonicalUrl": "https://vendor.example.test/usb-dock",
			"title":        "Thunderbolt Dock",
			"extracted": map[string]any{
				"slug":        "usb-dock",
				"sku":         "dock-pro",
				"variantName": "Pro 12-in-1",
				"price":       "80.00",
				"stock":       40,
			},
			"images": []string{"https://vendor.example.test/dock.jpg"},
		},
	}
	mp.mu.Unlock()
	w = doReq(t, r, http.MethodPost, "/api/catalog/sync/from-scout", adminT1, map[string]any{
		"sourceId":      3,
		"archiveImages": true,
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"productsCreated":1`) {
		t.Fatalf("sync/from-scout failed: %d %s", w.Code, w.Body.String())
	}

	// 3.8 svc-io Import / Export & Direct Batch CSV Upsert
	w = doReq(t, r, http.MethodPost, "/api/catalog/io/import", adminT1, map[string]any{
		"sourceFileId": 55,
		"format":       "xlsx",
		"storeKey":     "default",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("io/import failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodPost, "/api/catalog/io/export", adminT1, map[string]any{
		"format":   "csv",
		"filename": "catalog.csv",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("io/export failed: %d %s", w.Code, w.Body.String())
	}

	csvBody := "storeKey,slug,productName,kind,currency,skuKey,variantName,unitPriceDecimal,available\ndefault,saas-seat,Team Seat Addon,service,USD,monthly,Monthly Seat,10.00,100\n"
	w = doReq(t, r, http.MethodPost, "/api/catalog/io/batch-upsert", adminT1, []byte(csvBody), map[string]string{
		"Content-Type": "text/csv",
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"productsCreated":1`) {
		t.Fatalf("io/batch-upsert CSV failed: %d %s", w.Code, w.Body.String())
	}

	w = doReq(t, r, http.MethodGet, "/api/catalog/io/export-source", adminT1, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"saas-seat"`) {
		t.Fatalf("io/export-source failed: %d %s", w.Code, w.Body.String())
	}

	// 3.9 Inertia Console Render (HTML & X-Inertia JSON)
	w = doReq(t, r, http.MethodGet, "/api/catalog/console", adminT1, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Console/Index") {
		t.Fatalf("GET /console HTML failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodGet, "/api/catalog/console", adminT1, nil, map[string]string{
		"X-Inertia": "true",
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"component":"Console/Index"`) || !strings.Contains(w.Body.String(), `"products"`) || !strings.Contains(w.Body.String(), `"capabilities"`) {
		t.Fatalf("GET /console X-Inertia JSON failed: %d %s", w.Code, w.Body.String())
	}

	// Verify Tenant 2 admin cannot override ?tenantId=1, while Superadmin (tenantId=0) can
	w = doReq(t, r, http.MethodGet, "/api/catalog/products?tenantId=1", adminT2, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"products":[]`) {
		t.Fatalf("tenant admin must not override tenantId, got: %d %s", w.Code, w.Body.String())
	}
	superAdmin := mintAccessJWT(t, priv, 99, "root", "admin", 0)
	w = doReq(t, r, http.MethodGet, "/api/catalog/products?tenantId=1", superAdmin, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"api-credits"`) {
		t.Fatalf("superadmin should inspect tenantId=1 products, got: %d %s", w.Code, w.Body.String())
	}
	_ = context.Background()
}
