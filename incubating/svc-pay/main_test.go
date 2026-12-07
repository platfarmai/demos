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

func TestPayPalActiveVerificationSandboxDefaultTenantIsolationAndGatewayWebhooks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupPayTestAuth(t)

	svcTok := signPayToken(t, priv, pfauth.Claims{
		TokenType: "service",
		Svc:       "svc-pay",
		Scopes:    []string{"svc-billing:topup", "svc-audit:write", "svc-sub:sub.write"},
	})
	t.Setenv("PF_SERVICE_TOKEN", svcTok)
	t.Setenv("PAY_WEBHOOK_SECRET", "pay-wh-sec-001")

	var (
		gotBillingAuth string
		gotWebhookAuth string
		gotWebhookSig  string
		gotWebhookMch  string
	)
	webhookDone := make(chan struct{}, 2)
	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/topup":
			gotBillingAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "balance": 2500})
		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/sub/webhook/pay":
			gotWebhookAuth = r.Header.Get("Authorization")
			gotWebhookSig = r.Header.Get("X-PF-Pay-Signature")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotWebhookMch, _ = body["mchOrderNo"].(string)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			select {
			case webhookDone <- struct{}{}:
			default:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockGateway.Close()
	t.Setenv("GATEWAY_URL", mockGateway.URL)

	// Mock PayPal API server
	liveOrderStatus := "CREATED"
	liveOrderValue := "25.00"
	var liveCustomID string
	mockPayPal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth2/token":
			u, p, ok := r.BasicAuth()
			if !ok || u != "pp_cid" || p != "pp_sec" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "pp_tok_123"})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/checkout/orders":
			var reqBody struct {
				PurchaseUnits []struct {
					CustomID string `json:"custom_id"`
				} `json:"purchase_units"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if len(reqBody.PurchaseUnits) > 0 {
				liveCustomID = reqBody.PurchaseUnits[0].CustomID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "PP_ORD_999",
				"links": []map[string]string{
					{"rel": "approve", "href": "https://www.paypal.com/checkoutnow?token=PP_ORD_999"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v2/checkout/orders/PP_ORD_999":
			if r.Header.Get("Authorization") != "Bearer pp_tok_123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "PP_ORD_999",
				"status": liveOrderStatus,
				"purchase_units": []map[string]any{
					{
						"reference_id": liveCustomID,
						"custom_id":    liveCustomID,
						"amount":       map[string]string{"currency_code": "USD", "value": liveOrderValue},
						"payments": map[string]any{
							"captures": []map[string]any{
								{
									"id":        "PP_CAP_999",
									"status":    liveOrderStatus,
									"custom_id": liveCustomID,
									"amount":    map[string]string{"currency_code": "USD", "value": liveOrderValue},
								},
							},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payments/payouts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"batch_header": map[string]string{
					"payout_batch_id": "PP_BATCH_" + fmt.Sprint(time.Now().UnixNano()),
					"batch_status":    "SUCCESS",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockPayPal.Close()

	ormDB, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(ormDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	r, _ := newRouter(ormDB)

	tenant1Admin := signPayToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 11, Username: "t1admin", Role: "admin", TenantId: 1})
	tenant2Admin := signPayToken(t, priv, pfauth.Claims{TokenType: "access", UserId: 22, Username: "t2admin", Role: "admin", TenantId: 2})

	// 1. Sandbox MUST be disabled by default when PAY_SANDBOX is unset
	sbxBody, _ := json.Marshal(map[string]any{"bizOrderNo": "sbx_default_off", "channel": "sandbox", "amount": 500, "subject": "Test"})
	sbxReq := httptest.NewRequest(http.MethodPost, "/api/pay/orders", bytes.NewReader(sbxBody))
	sbxReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	sbxReq.Header.Set("Content-Type", "application/json")
	sbxW := httptest.NewRecorder()
	r.ServeHTTP(sbxW, sbxReq)
	if sbxW.Code != http.StatusBadRequest {
		t.Fatalf("expected sandbox disabled by default (400), got %d: %s", sbxW.Code, sbxW.Body.String())
	}

	// 2. Non-superadmin cannot set topupTenantId to another tenant
	t.Setenv("PAY_SANDBOX", "on")
	otherTenant := 2
	crossTopup, _ := json.Marshal(map[string]any{
		"bizOrderNo":    "sbx_cross_topup",
		"channel":       "sandbox",
		"amount":        500,
		"subject":       "Cross Topup",
		"topupTenantId": otherTenant,
	})
	ctReq := httptest.NewRequest(http.MethodPost, "/api/pay/orders", bytes.NewReader(crossTopup))
	ctReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	ctReq.Header.Set("Content-Type", "application/json")
	ctW := httptest.NewRecorder()
	r.ServeHTTP(ctW, ctReq)
	if ctW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant topupTenantId, got %d: %s", ctW.Code, ctW.Body.String())
	}

	// 3. SSRF internal core-net notifyUrl MUST be rejected
	ssrfBody, _ := json.Marshal(map[string]any{
		"bizOrderNo": "sbx_ssrf",
		"channel":    "sandbox",
		"amount":     500,
		"subject":    "SSRF",
		"notifyUrl":  "http://svc-billing:8080/api/billing/topup",
	})
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/pay/v1/orders", bytes.NewReader(ssrfBody))
	ssrfReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	ssrfReq.Header.Set("Content-Type", "application/json")
	ssrfW := httptest.NewRecorder()
	r.ServeHTTP(ssrfW, ssrfReq)
	if ssrfW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for core-net SSRF notifyUrl, got %d: %s", ssrfW.Code, ssrfW.Body.String())
	}

	// 4. Configure PayPal for Tenant 1 & Tenant 2
	for _, tok := range []string{tenant1Admin, tenant2Admin} {
		ppCfg, _ := json.Marshal(map[string]any{
			"enabled": true,
			"values": map[string]string{
				"client_id":     "pp_cid",
				"client_secret": "pp_sec",
				"api_base":      mockPayPal.URL,
			},
		})
		req := httptest.NewRequest(http.MethodPut, "/api/pay/admin/channels/paypal", bytes.NewReader(ppCfg))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("configure paypal failed: %d %s", w.Code, w.Body.String())
		}
	}

	// 5. Create PayPal order ($25.00 = 2500 cents) with own topupTenantId=1 and relative /api/sub/webhook/pay
	ownTenant := 1
	ppOrdBody, _ := json.Marshal(map[string]any{
		"bizOrderNo":    "SUB-ORD-1001",
		"channel":       "paypal",
		"amount":        2500,
		"currency":      "USD",
		"subject":       "Pro Plan",
		"topupTenantId": ownTenant,
		"notifyUrl":     "/api/sub/webhook/pay",
	})
	ppOrdReq := httptest.NewRequest(http.MethodPost, "/api/pay/orders", bytes.NewReader(ppOrdBody))
	ppOrdReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	ppOrdReq.Header.Set("Content-Type", "application/json")
	ppOrdW := httptest.NewRecorder()
	r.ServeHTTP(ppOrdW, ppOrdReq)
	if ppOrdW.Code != http.StatusOK {
		t.Fatalf("create paypal order failed: %d %s", ppOrdW.Code, ppOrdW.Body.String())
	}
	var ppCreated struct {
		OrderNo string `json:"orderNo"`
	}
	_ = json.Unmarshal(ppOrdW.Body.Bytes(), &ppCreated)

	// Forged PayPal webhook while live order is still CREATED MUST be rejected (401)
	ppWebhook, _ := json.Marshal(map[string]any{
		"event_type": "PAYMENT.CAPTURE.COMPLETED",
		"resource": map[string]any{
			"id":        "PP_CAP_999",
			"custom_id": ppCreated.OrderNo,
			"supplementary_data": map[string]any{
				"related_ids": map[string]string{"order_id": "PP_ORD_999"},
			},
		},
	})
	forgedReq := httptest.NewRequest(http.MethodPost, "/api/pay/notify/paypal/1", bytes.NewReader(ppWebhook))
	forgedW := httptest.NewRecorder()
	r.ServeHTTP(forgedW, forgedReq)
	if forgedW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on forged PayPal webhook while upstream CREATED, got %d: %s", forgedW.Code, forgedW.Body.String())
	}

	// Upstream COMPLETED but wrong amount ($1.00 vs $25.00) MUST be rejected (400)
	liveOrderStatus = "COMPLETED"
	liveOrderValue = "1.00"
	mismatchReq := httptest.NewRequest(http.MethodPost, "/api/pay/notify/paypal/1", bytes.NewReader(ppWebhook))
	mismatchW := httptest.NewRecorder()
	r.ServeHTTP(mismatchW, mismatchReq)
	if mismatchW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on PayPal amount mismatch, got %d: %s", mismatchW.Code, mismatchW.Body.String())
	}

	// Upstream COMPLETED with exact amount ($25.00 = 2500 cents) succeeds and dispatches authenticated pfclient topup + signed relative webhook
	liveOrderValue = "25.00"
	validReq := httptest.NewRequest(http.MethodPost, "/api/pay/notify/paypal/1", bytes.NewReader(ppWebhook))
	validW := httptest.NewRecorder()
	r.ServeHTTP(validW, validReq)
	if validW.Code != http.StatusOK {
		t.Fatalf("expected 200 on verified PayPal webhook, got %d: %s", validW.Code, validW.Body.String())
	}
	select {
	case <-webhookDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for relative /api/sub/webhook/pay delivery")
	}
	if gotBillingAuth != "Bearer "+svcTok {
		t.Fatalf("expected authenticated pfclient BillingTopup token, got %q", gotBillingAuth)
	}
	if gotWebhookAuth != "Bearer "+svcTok || !strings.HasPrefix(gotWebhookSig, "t=") || gotWebhookMch != "SUB-ORD-1001" {
		t.Fatalf("unexpected relative webhook delivery: auth=%q sig=%q mch=%q", gotWebhookAuth, gotWebhookSig, gotWebhookMch)
	}

	// 6. Cross-tenant PayTransfer idempotencyKey isolation: Tenant 2 using same idempotencyKey MUST NOT leak Tenant 1's transfer
	tr1Body, _ := json.Marshal(map[string]any{
		"mchTransferNo":  "tr_t1",
		"ifCode":         "paypal",
		"amount":         900,
		"currency":       "USD",
		"payeeAccount":   "alice-t1@example.com",
		"idempotencyKey": "shared-idem-key",
	})
	tr1Req := httptest.NewRequest(http.MethodPost, "/api/pay/v1/transfers", bytes.NewReader(tr1Body))
	tr1Req.Header.Set("Authorization", "Bearer "+tenant1Admin)
	tr1Req.Header.Set("Content-Type", "application/json")
	tr1W := httptest.NewRecorder()
	r.ServeHTTP(tr1W, tr1Req)
	if tr1W.Code != http.StatusOK {
		t.Fatalf("tenant1 transfer failed: %d %s", tr1W.Code, tr1W.Body.String())
	}

	tr2Body, _ := json.Marshal(map[string]any{
		"mchTransferNo":  "tr_t2",
		"ifCode":         "paypal",
		"amount":         1200,
		"currency":       "USD",
		"payeeAccount":   "bob-t2@example.com",
		"idempotencyKey": "shared-idem-key",
	})
	tr2Req := httptest.NewRequest(http.MethodPost, "/api/pay/v1/transfers", bytes.NewReader(tr2Body))
	tr2Req.Header.Set("Authorization", "Bearer "+tenant2Admin)
	tr2Req.Header.Set("Content-Type", "application/json")
	tr2W := httptest.NewRecorder()
	r.ServeHTTP(tr2W, tr2Req)
	if tr2W.Code != http.StatusOK || strings.Contains(tr2W.Body.String(), "alice-t1@example.com") || !strings.Contains(tr2W.Body.String(), "bob-t2@example.com") {
		t.Fatalf("cross-tenant transfer idempotency leak or collision: %d %s", tr2W.Code, tr2W.Body.String())
	}
}
