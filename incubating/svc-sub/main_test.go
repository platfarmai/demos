package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

type mockPlatformState struct {
	mu             sync.Mutex
	serviceTokHits int
	topupCalls     int
	seenIdempKeys  map[string]bool
	balances       map[int]int64
}

func newMockPlatformServer(t *testing.T) (*httptest.Server, *mockPlatformState) {
	t.Helper()
	st := &mockPlatformState{
		seenIdempKeys: make(map[string]bool),
		balances:      make(map[int]int64),
	}

	const issuedSvcToken = "mock-svc-sub-token-001"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
			var req struct {
				ClientID     string `json:"clientId"`
				ClientSecret string `json:"clientSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ClientID != "svc-sub" || req.ClientSecret != "sub-secret-xyz" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid client credentials"})
				return
			}
			st.mu.Lock()
			st.serviceTokHits++
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": issuedSvcToken,
				"expiresIn":   3600,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/billing/wallet":
			if r.Header.Get("Authorization") != "Bearer "+issuedSvcToken {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing service token"})
				return
			}
			tid, _ := strconv.Atoi(r.URL.Query().Get("tenantId"))
			st.mu.Lock()
			bal := st.balances[tid]
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(pfclient.WalletView{
				TenantID: tid,
				Balance:  bal,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/topup":
			if r.Header.Get("Authorization") != "Bearer "+issuedSvcToken {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing service token"})
				return
			}
			var in pfclient.LedgerMutationRequest
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.mu.Lock()
			st.topupCalls++
			dup := false
			if in.IdempotencyKey != "" && st.seenIdempKeys[in.IdempotencyKey] {
				dup = true
			} else {
				if in.IdempotencyKey != "" {
					st.seenIdempKeys[in.IdempotencyKey] = true
				}
				st.balances[in.TenantID] += in.Amount
			}
			bal := st.balances[in.TenantID]
			entryID := int64(st.topupCalls)
			st.mu.Unlock()

			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:        true,
				Duplicate: dup,
				TenantID:  in.TenantID,
				Balance:   bal,
				EntryID:   entryID,
			})

		case r.Method == http.MethodPost && (r.URL.Path == "/api/audit/events" || r.URL.Path == "/api/realtime/publish"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		default:
			// /api/pay/orders intentionally returns 404 to test clean sandbox fallback
			http.NotFound(w, r)
		}
	}))
	return srv, st
}

func TestSubscriptionPlansCheckoutIdempotencyAndRedeemEngine(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	adminJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 0)
	tenant10AdminJWT := mintAccessJWT(t, priv, 100, "t10admin", "admin", 10)
	tenant10JWT := mintAccessJWT(t, priv, 101, "alice", "member", 10)
	tenant20JWT := mintAccessJWT(t, priv, 202, "bob", "member", 20)
	paySvcJWT := mintServiceJWT(t, priv, "svc-pay")

	mockSrv, mockState := newMockPlatformServer(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-sub",
		ClientSecret: "sub-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initSubDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db, pfc)

	// ── (a) Verify /api/sub/me & /api/sub/public/plans ──────────────────
	meNoTok := httptest.NewRecorder()
	r.ServeHTTP(meNoTok, httptest.NewRequest(http.MethodGet, "/api/sub/me", nil))
	if meNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", meNoTok.Code)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/sub/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+adminJWT)
	meW := httptest.NewRecorder()
	r.ServeHTTP(meW, meReq)
	if meW.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/sub/me, got %d %s", meW.Code, meW.Body.String())
	}
	var meBody map[string]any
	_ = json.Unmarshal(meW.Body.Bytes(), &meBody)
	if meBody["service"] != "svc-sub" || meBody["username"] != "admin" {
		t.Fatalf("unexpected /me body: %v", meBody)
	}

	plansW := httptest.NewRecorder()
	r.ServeHTTP(plansW, httptest.NewRequest(http.MethodGet, "/api/sub/public/plans", nil))
	if plansW.Code != http.StatusOK {
		t.Fatalf("expected 200 on /public/plans, got %d %s", plansW.Code, plansW.Body.String())
	}
	var plansResp struct {
		Plans []SubPlan `json:"plans"`
	}
	if err := json.Unmarshal(plansW.Body.Bytes(), &plansResp); err != nil {
		t.Fatal(err)
	}
	if len(plansResp.Plans) != 3 ||
		plansResp.Plans[0].Code != "free" ||
		plansResp.Plans[1].Code != "pro" ||
		plansResp.Plans[2].Code != "team" {
		t.Fatalf("unexpected seeded plans order: %+v", plansResp.Plans)
	}

	// Default /api/sub/current before subscription defaults to "free"
	curReq0 := httptest.NewRequest(http.MethodGet, "/api/sub/current", nil)
	curReq0.Header.Set("Authorization", "Bearer "+adminJWT)
	curW0 := httptest.NewRecorder()
	r.ServeHTTP(curW0, curReq0)
	if curW0.Code != http.StatusOK {
		t.Fatalf("expected 200 on /current, got %d %s", curW0.Code, curW0.Body.String())
	}
	var cur0 CurrentEntitlementView
	_ = json.Unmarshal(curW0.Body.Bytes(), &cur0)
	if cur0.Plan.Code != "free" || !cur0.WalletConnected || cur0.WalletBalance != 0 {
		t.Fatalf("unexpected initial current entitlement: %+v", cur0)
	}

	// ── (b) Checkout "pro" -> Fulfill -> Idempotency (ONLY ONCE!) ───────
	coBody, _ := json.Marshal(map[string]any{"planCode": "pro", "channel": "sandbox"})
	coReq := httptest.NewRequest(http.MethodPost, "/api/sub/checkout", bytes.NewReader(coBody))
	coReq.Header.Set("Content-Type", "application/json")
	coReq.Header.Set("Authorization", "Bearer "+adminJWT)
	coW := httptest.NewRecorder()
	r.ServeHTTP(coW, coReq)
	if coW.Code != http.StatusOK {
		t.Fatalf("checkout failed: %d %s", coW.Code, coW.Body.String())
	}
	var coRes CheckoutResult
	_ = json.Unmarshal(coW.Body.Bytes(), &coRes)
	if coRes.OrderNo == "" || coRes.Status != "pending" || coRes.AmountCents != 4900 {
		t.Fatalf("unexpected checkout response: %+v", coRes)
	}
	if !strings.HasPrefix(coRes.PayURL, "/api/sub/console?mockPay="+coRes.OrderNo) {
		t.Fatalf("expected sandbox fallback payUrl, got %q", coRes.PayURL)
	}

	// Fulfill #1
	fulReq1 := httptest.NewRequest(http.MethodPost, "/api/sub/admin/orders/"+coRes.OrderNo+"/fulfill", nil)
	fulReq1.Header.Set("Authorization", "Bearer "+adminJWT)
	fulW1 := httptest.NewRecorder()
	r.ServeHTTP(fulW1, fulReq1)
	if fulW1.Code != http.StatusOK {
		t.Fatalf("first fulfill failed: %d %s", fulW1.Code, fulW1.Body.String())
	}
	var fulRes1 FulfillResult
	_ = json.Unmarshal(fulW1.Body.Bytes(), &fulRes1)
	if fulRes1.Duplicate || fulRes1.CreditsGranted != 5000 || fulRes1.Subscription.PlanCode != "pro" {
		t.Fatalf("unexpected first fulfill result: %+v", fulRes1)
	}
	periodEndAfterFirst := fulRes1.Subscription.CurrentPeriodEnd

	// Fulfill #2 (repeat admin call) -> must NOT grant credits again or extend period again!
	fulReq2 := httptest.NewRequest(http.MethodPost, "/api/sub/admin/orders/"+coRes.OrderNo+"/fulfill", nil)
	fulReq2.Header.Set("Authorization", "Bearer "+adminJWT)
	fulW2 := httptest.NewRecorder()
	r.ServeHTTP(fulW2, fulReq2)
	if fulW2.Code != http.StatusOK {
		t.Fatalf("second fulfill failed: %d %s", fulW2.Code, fulW2.Body.String())
	}
	var fulRes2 FulfillResult
	_ = json.Unmarshal(fulW2.Body.Bytes(), &fulRes2)
	if !fulRes2.Duplicate || fulRes2.CreditsGranted != 0 {
		t.Fatalf("expected duplicate=true & creditsGranted=0 on second fulfill, got %+v", fulRes2)
	}

	// Fail-closed check: when SUB_WEBHOOK_SECRET is empty and no svc-pay token is sent -> MUST reject 401!
	whBody, _ := json.Marshal(map[string]any{"bizOrderNo": coRes.OrderNo, "status": "paid"})
	unauthWhW := httptest.NewRecorder()
	r.ServeHTTP(unauthWhW, httptest.NewRequest(http.MethodPost, "/api/sub/webhook/pay", bytes.NewReader(whBody)))
	if unauthWhW.Code != http.StatusUnauthorized {
		t.Fatalf("expected fail-closed 401 on unauthenticated webhook with empty secret, got %d %s", unauthWhW.Code, unauthWhW.Body.String())
	}

	// Also replay via /api/sub/webhook/pay with SUB_WEBHOOK_SECRET -> still idempotent!
	t.Setenv("SUB_WEBHOOK_SECRET", "test-sec")
	whReq := httptest.NewRequest(http.MethodPost, "/api/sub/webhook/pay", bytes.NewReader(whBody))
	whReq.Header.Set("Content-Type", "application/json")
	whReq.Header.Set("X-PF-Webhook-Secret", "test-sec")
	whW := httptest.NewRecorder()
	r.ServeHTTP(whW, whReq)
	if whW.Code != http.StatusOK {
		t.Fatalf("webhook replay failed: %d %s", whW.Code, whW.Body.String())
	}

	mockState.mu.Lock()
	tenant1Bal := mockState.balances[1]
	topupCount := mockState.topupCalls
	svcTokHits := mockState.serviceTokHits
	mockState.mu.Unlock()

	if tenant1Bal != 5000 || topupCount != 1 {
		t.Fatalf("expected 5000 credits granted ONLY ONCE (topupCalls=1), got balance=%d topupCalls=%d", tenant1Bal, topupCount)
	}
	if svcTokHits < 1 {
		t.Fatalf("expected pfclient to fetch /auth/service-token, got %d hits", svcTokHits)
	}

	// Verify /api/sub/current reflects exact periodEndAfterFirst and 5000 wallet balance
	curReq1 := httptest.NewRequest(http.MethodGet, "/api/sub/current", nil)
	curReq1.Header.Set("Authorization", "Bearer "+adminJWT)
	curW1 := httptest.NewRecorder()
	r.ServeHTTP(curW1, curReq1)
	var cur1 CurrentEntitlementView
	_ = json.Unmarshal(curW1.Body.Bytes(), &cur1)
	if cur1.Plan.Code != "pro" || cur1.WalletBalance != 5000 {
		t.Fatalf("expected active pro plan with 5000 walletBalance, got %+v", cur1)
	}
	if !cur1.Subscription.CurrentPeriodEnd.Equal(periodEndAfterFirst) {
		t.Fatalf("expected currentPeriodEnd %v to be extended ONLY ONCE, got %v",
			periodEndAfterFirst, cur1.Subscription.CurrentPeriodEnd)
	}

	// ── (c) Batch Redeem Codes -> Tenant 10 Redeems -> Duplicate & Exhaustion Guards ──
	batchPayload, _ := json.Marshal(BatchGenerateInput{
		Prefix:       "PF",
		Count:        2,
		BatchName:    "VIP-SINGLE-USE",
		PlanCode:     "team",
		DurationDays: 15,
		GrantCredits: 8800,
		MaxUses:      1,
		ValidDays:    30,
	})
	batchReq := httptest.NewRequest(http.MethodPost, "/api/sub/admin/redeem-codes/batch", bytes.NewReader(batchPayload))
	batchReq.Header.Set("Content-Type", "application/json")
	batchReq.Header.Set("Authorization", "Bearer "+adminJWT)
	batchW := httptest.NewRecorder()
	r.ServeHTTP(batchW, batchReq)
	if batchW.Code != http.StatusOK {
		t.Fatalf("batch generate redeem codes failed: %d %s", batchW.Code, batchW.Body.String())
	}
	var batchOut struct {
		Count int      `json:"count"`
		Codes []string `json:"codes"`
	}
	_ = json.Unmarshal(batchW.Body.Bytes(), &batchOut)
	if batchOut.Count != 2 || len(batchOut.Codes) != 2 || !strings.HasPrefix(batchOut.Codes[0], "PF-") {
		t.Fatalf("unexpected batch codes output: %+v", batchOut)
	}
	targetCode := batchOut.Codes[0]

	// Tenant 10 redeems targetCode (send lowercase to verify normalization)
	redPayload, _ := json.Marshal(map[string]string{"code": strings.ToLower(targetCode)})
	redReq1 := httptest.NewRequest(http.MethodPost, "/api/sub/redeem", bytes.NewReader(redPayload))
	redReq1.Header.Set("Content-Type", "application/json")
	redReq1.Header.Set("Authorization", "Bearer "+tenant10JWT)
	redW1 := httptest.NewRecorder()
	r.ServeHTTP(redW1, redReq1)
	if redW1.Code != http.StatusOK {
		t.Fatalf("tenant 10 redeem failed: %d %s", redW1.Code, redW1.Body.String())
	}
	var redRes1 RedeemResult
	_ = json.Unmarshal(redW1.Body.Bytes(), &redRes1)
	if redRes1.GrantedCredits != 8800 || redRes1.PlanCode != "team" || redRes1.Subscription == nil {
		t.Fatalf("unexpected tenant 10 redeem result: %+v", redRes1)
	}

	// Verify Tenant 10 subscription & wallet balance via /api/sub/current
	t10CurReq := httptest.NewRequest(http.MethodGet, "/api/sub/current", nil)
	t10CurReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	t10CurW := httptest.NewRecorder()
	r.ServeHTTP(t10CurW, t10CurReq)
	var t10Cur CurrentEntitlementView
	_ = json.Unmarshal(t10CurW.Body.Bytes(), &t10Cur)
	if t10Cur.TenantID != 10 || t10Cur.Plan.Code != "team" || t10Cur.WalletBalance != 8800 || t10Cur.Subscription.SeatLimit != 25 {
		t.Fatalf("unexpected tenant 10 current entitlement after redeem: %+v", t10Cur)
	}

	// Tenant 10 tries to redeem the SAME code again -> MUST return 409/400 duplicate error!
	redReqDup := httptest.NewRequest(http.MethodPost, "/api/sub/redeem", bytes.NewReader(redPayload))
	redReqDup.Header.Set("Content-Type", "application/json")
	redReqDup.Header.Set("Authorization", "Bearer "+tenant10JWT)
	redWDup := httptest.NewRecorder()
	r.ServeHTTP(redWDup, redReqDup)
	if redWDup.Code != http.StatusConflict && redWDup.Code != http.StatusBadRequest {
		t.Fatalf("expected 409/400 when tenant 10 redeems same code twice, got %d %s", redWDup.Code, redWDup.Body.String())
	}

	// Tenant 20 tries to redeem the exhausted code (maxUses=1) -> MUST be rejected!
	redReqT20 := httptest.NewRequest(http.MethodPost, "/api/sub/redeem", bytes.NewReader(redPayload))
	redReqT20.Header.Set("Content-Type", "application/json")
	redReqT20.Header.Set("Authorization", "Bearer "+tenant20JWT)
	redWT20 := httptest.NewRecorder()
	r.ServeHTTP(redWT20, redReqT20)
	if redWT20.Code < 400 {
		t.Fatalf("expected non-2xx rejection when tenant 20 redeems exhausted code, got %d %s", redWT20.Code, redWT20.Body.String())
	}

	mockState.mu.Lock()
	t10Bal := mockState.balances[10]
	t20Bal := mockState.balances[20]
	mockState.mu.Unlock()
	if t10Bal != 8800 || t20Bal != 0 {
		t.Fatalf("expected tenant10=8800 and tenant20=0 wallet balances, got t10=%d t20=%d", t10Bal, t20Bal)
	}

	// ── (d) Offline svc-billing graceful degradation check ──────────────
	offlineRouter := newRouter(db, pfclient.New(pfclient.Config{
		GatewayURL: "http://127.0.0.1:1",
		HTTPClient: &http.Client{Timeout: 100 * time.Millisecond},
	}))
	offReq := httptest.NewRequest(http.MethodGet, "/api/sub/current?tenantId=10", nil)
	offReq.Header.Set("Authorization", "Bearer "+adminJWT)
	offW := httptest.NewRecorder()
	offlineRouter.ServeHTTP(offW, offReq)
	if offW.Code != http.StatusOK {
		t.Fatalf("expected 200 even when svc-billing is offline, got %d", offW.Code)
	}
	var offCur CurrentEntitlementView
	_ = json.Unmarshal(offW.Body.Bytes(), &offCur)
	if offCur.WalletConnected || offCur.Plan.Code != "team" {
		t.Fatalf("expected walletConnected=false & plan=team when offline, got %+v", offCur)
	}

	// ── (e) Webhook Secret Guard, Admin Plan Upsert/Delete & Inertia Console Shell ──
	t.Setenv("SUB_WEBHOOK_SECRET", "wh-secret-999")
	badWhReq := httptest.NewRequest(http.MethodPost, "/api/sub/webhook/pay", bytes.NewReader(whBody))
	badWhW := httptest.NewRecorder()
	r.ServeHTTP(badWhW, badWhReq)
	if badWhW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when SUB_WEBHOOK_SECRET is set and X-Sub-Secret missing, got %d", badWhW.Code)
	}

	goodWhReq := httptest.NewRequest(http.MethodPost, "/api/sub/webhook/pay", bytes.NewReader(whBody))
	goodWhReq.Header.Set("X-Sub-Secret", "wh-secret-999")
	goodWhW := httptest.NewRecorder()
	r.ServeHTTP(goodWhW, goodWhReq)
	if goodWhW.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid X-Sub-Secret, got %d", goodWhW.Code)
	}

	// Admin plan upsert + delete
	entBody, _ := json.Marshal(map[string]any{
		"name":         "Enterprise 年卡",
		"interval":     "year",
		"priceCents":   99900,
		"grantCredits": 200000,
		"seatLimit":    100,
		"featuresJson": `{"rpm":2000,"dedicated":true}`,
		"enabled":      true,
		"sortOrder":    40,
	})
	putPlanReq := httptest.NewRequest(http.MethodPut, "/api/sub/admin/plans/enterprise", bytes.NewReader(entBody))
	putPlanReq.Header.Set("Content-Type", "application/json")
	putPlanReq.Header.Set("Authorization", "Bearer "+adminJWT)
	putPlanW := httptest.NewRecorder()
	r.ServeHTTP(putPlanW, putPlanReq)
	if putPlanW.Code != http.StatusOK {
		t.Fatalf("PUT /admin/plans/enterprise failed: %d %s", putPlanW.Code, putPlanW.Body.String())
	}

	delPlanReq := httptest.NewRequest(http.MethodDelete, "/api/sub/admin/plans/enterprise", nil)
	delPlanReq.Header.Set("Authorization", "Bearer "+adminJWT)
	delPlanW := httptest.NewRecorder()
	r.ServeHTTP(delPlanW, delPlanReq)
	if delPlanW.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/plans/enterprise failed: %d %s", delPlanW.Code, delPlanW.Body.String())
	}

	// Inertia Console HTML Shell & Vite manifest resolution
	conReq := httptest.NewRequest(http.MethodGet, "/api/sub/console", nil)
	conReq.Header.Set("Authorization", "Bearer "+adminJWT)
	conW := httptest.NewRecorder()
	r.ServeHTTP(conW, conReq)
	if conW.Code != http.StatusOK || !strings.Contains(conW.Body.String(), "/api/sub/console/assets/") {
		t.Fatalf("expected Inertia console HTML with embedded Vite asset tag, got %d %s", conW.Code, conW.Body.String())
	}

	// ── (f) Tenant Admin Privilege Escalation Guard & svc-pay /v1 Bridge ──
	escPlanW := httptest.NewRecorder()
	escPlanReq := httptest.NewRequest(http.MethodPut, "/api/sub/admin/plans/pro", bytes.NewReader(entBody))
	escPlanReq.Header.Set("Content-Type", "application/json")
	escPlanReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	r.ServeHTTP(escPlanW, escPlanReq)
	if escPlanW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant admin mutates global SubPlan, got %d", escPlanW.Code)
	}

	escFulW := httptest.NewRecorder()
	escFulReq := httptest.NewRequest(http.MethodPost, "/api/sub/admin/orders/"+coRes.OrderNo+"/fulfill", nil)
	escFulReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	r.ServeHTTP(escFulW, escFulReq)
	if escFulW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant admin calls /admin/orders/:no/fulfill, got %d", escFulW.Code)
	}

	escCurW := httptest.NewRecorder()
	escCurReq := httptest.NewRequest(http.MethodGet, "/api/sub/current?tenantId=1", nil)
	escCurReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	r.ServeHTTP(escCurW, escCurReq)
	var escCur CurrentEntitlementView
	_ = json.Unmarshal(escCurW.Body.Bytes(), &escCur)
	if escCur.TenantID != 10 {
		t.Fatalf("expected tenant admin tenantId override ignored (stay 10), got %d", escCur.TenantID)
	}

	// Verify svc-pay /api/pay/v1/orders checkout + svc-pay service token webhook {state: "SUCCESS", mchOrderNo}
	var gotPayNotifyURL, gotPayMchNo string
	payV1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/v1/orders":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotPayNotifyURL, _ = body["notifyUrl"].(string)
			gotPayMchNo, _ = body["mchOrderNo"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"orderNo": "PO_V1_777",
				"state":   "WAITING",
				"payUrl":  "https://pay.example.com/checkout/PO_V1_777",
			})
		case r.Method == http.MethodPost && (r.URL.Path == "/api/billing/topup" || r.URL.Path == "/api/audit/events" || r.URL.Path == "/api/realtime/publish"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer payV1Srv.Close()

	rV1 := newRouter(db, pfclient.New(pfclient.Config{
		GatewayURL:  payV1Srv.URL,
		StaticToken: "svc-sub-tok",
		HTTPClient:  payV1Srv.Client(),
	}))
	t20CoBody, _ := json.Marshal(map[string]any{"planCode": "pro", "channel": "stripe"})
	t20CoReq := httptest.NewRequest(http.MethodPost, "/api/sub/checkout", bytes.NewReader(t20CoBody))
	t20CoReq.Header.Set("Content-Type", "application/json")
	t20CoReq.Header.Set("Authorization", "Bearer "+tenant20JWT)
	t20CoW := httptest.NewRecorder()
	rV1.ServeHTTP(t20CoW, t20CoReq)
	if t20CoW.Code != http.StatusOK {
		t.Fatalf("v1 checkout failed: %d %s", t20CoW.Code, t20CoW.Body.String())
	}
	var t20Co CheckoutResult
	_ = json.Unmarshal(t20CoW.Body.Bytes(), &t20Co)
	if gotPayNotifyURL != "/api/sub/webhook/pay" || gotPayMchNo != t20Co.OrderNo || t20Co.PayOrderNo != "PO_V1_777" {
		t.Fatalf("unexpected v1 pay request/response: notify=%q mch=%q res=%+v", gotPayNotifyURL, gotPayMchNo, t20Co)
	}

	// Clear webhook secrets and send authenticated svc-pay service token with {state:"SUCCESS", orderNo:"PO_V1_777", mchOrderNo: t20Co.OrderNo}
	t.Setenv("SUB_WEBHOOK_SECRET", "")
	t.Setenv("PAY_WEBHOOK_SECRET", "")
	svcPayWhBody, _ := json.Marshal(map[string]any{
		"event":      "pay.order.succeeded",
		"orderNo":    "PO_V1_777",
		"mchOrderNo": t20Co.OrderNo,
		"state":      "SUCCESS",
		"amount":     4900,
	})
	svcPayWhReq := httptest.NewRequest(http.MethodPost, "/api/sub/webhook/pay", bytes.NewReader(svcPayWhBody))
	svcPayWhReq.Header.Set("Content-Type", "application/json")
	svcPayWhReq.Header.Set("Authorization", "Bearer "+paySvcJWT)
	svcPayWhW := httptest.NewRecorder()
	rV1.ServeHTTP(svcPayWhW, svcPayWhReq)
	if svcPayWhW.Code != http.StatusOK {
		t.Fatalf("svc-pay service token webhook failed: %d %s", svcPayWhW.Code, svcPayWhW.Body.String())
	}
	var svcPayFul FulfillResult
	_ = json.Unmarshal(svcPayWhW.Body.Bytes(), &svcPayFul)
	if svcPayFul.Order.Status != "paid" || svcPayFul.Subscription.PlanCode != "pro" {
		t.Fatalf("expected paid pro subscription after svc-pay v1 webhook, got %+v", svcPayFul)
	}
}
