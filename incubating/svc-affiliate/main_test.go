package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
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

func setupTestEnv(t *testing.T) *rsa.PrivateKey {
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
	t.Setenv("AFFILIATE_IP_HASH_SALT", "unit-test-fixed-salt")
	pfauth.Load()
	return priv
}

func mintUserJWT(t *testing.T, priv *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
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

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string, scopes []string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"exp":       time.Now().Add(time.Hour).Unix(),
	}
	if len(scopes) > 0 {
		claims["scopes"] = scopes
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

type mockDownstream struct {
	mu           sync.Mutex
	billingCalls []pfclient.LedgerMutationRequest
	lotteryCalls []map[string]any
	lottery404   bool
}

func startMockGateway(t *testing.T, priv *rsa.PrivateKey, lotteryNotInstalled bool) (*httptest.Server, *pfclient.Client, *mockDownstream) {
	t.Helper()
	md := &mockDownstream{lottery404: lotteryNotInstalled}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/api/billing/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.URL.Path == "/api/lottery/healthz":
			if md.lottery404 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.URL.Path == "/api/billing/topup" && r.Method == http.MethodPost:
			var req pfclient.LedgerMutationRequest
			_ = json.Unmarshal(raw, &req)
			md.mu.Lock()
			md.billingCalls = append(md.billingCalls, req)
			entryID := int64(len(md.billingCalls))
			md.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:       true,
				TenantID: req.TenantID,
				Balance:  req.Amount,
				EntryID:  entryID,
			})

		case r.URL.Path == "/api/lottery/tickets/grant" && r.Method == http.MethodPost:
			if md.lottery404 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
				return
			}
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			md.mu.Lock()
			md.lotteryCalls = append(md.lotteryCalls, req)
			md.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.URL.Path == "/api/audit/events":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
		}
	}))
	t.Cleanup(srv.Close)

	svcTok := mintServiceJWT(t, priv, "svc-affiliate", []string{"*"})
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  srv.URL,
		StaticToken: svcTok,
		HTTPClient:  &http.Client{Timeout: 5 * time.Second},
	})
	return srv, pfc, md
}

func newTestAffiliateServer(t *testing.T, pfc *pfclient.Client) *server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("migrate sql: %v", err)
	}
	return newServer(db, pfc)
}

func doJSONReq(t *testing.T, h http.Handler, method, path, bearer string, body any, headers ...[2]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		if strings.HasPrefix(bearer, "Bearer ") {
			req.Header.Set("Authorization", bearer)
		} else {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
	}
	for _, kv := range headers {
		req.Header.Set(kv[0], kv[1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode json failed (%d): %v body=%s", rec.Code, err, rec.Body.String())
	}
	return m
}

// 1. Click -> Signup Bind -> Self-Referral Block -> Duplicate Block -> Same-IP 24h Fraud Cap Block -> Immediate Billing & Lottery Settlement.
func TestClickSignupBindAndAntiFraudGuardrails(t *testing.T) {
	priv := setupTestEnv(t)
	_, pfc, md := startMockGateway(t, priv, false)
	srv := newTestAffiliateServer(t, pfc)
	router := srv.router()

	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 10)
	promoterTok := mintUserJWT(t, priv, 100, "alice", "user", 10)
	user201Tok := mintUserJWT(t, priv, 201, "bob", "user", 10)
	svcBindTok := mintServiceJWT(t, priv, "svc-users", []string{"svc-affiliate:affiliate.bind", "svc-affiliate:affiliate.write"})

	// Configure tenant 10 program with max_daily_signups_per_ip = 2
	progRec := doJSONReq(t, router, http.MethodPut, "/api/affiliate/program", adminTok, map[string]any{
		"name":                     "春季裂变激励",
		"enabled":                  true,
		"signup_reward_coins":      60,
		"signup_reward_draws":      2,
		"first_order_bonus_coins":  150,
		"first_order_bonus_draws":  1,
		"order_commission_bps":     500,
		"coins_per_currency_unit":  100,
		"min_order_micros":         10_000_000,
		"cooldown_hours":           0,
		"max_daily_signups_per_ip": 2,
		"lottery_campaign_code":    "spring-wheel",
	})
	if progRec.Code != http.StatusOK {
		t.Fatalf("update program failed (%d): %s", progRec.Code, progRec.Body.String())
	}

	// Promoter auto-provisioning via GET /api/affiliate/me
	meRec := doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /me failed (%d): %s", meRec.Code, meRec.Body.String())
	}
	meBody := decodeMap(t, meRec)
	if meBody["username"] != "alice" {
		t.Fatalf("expected username alice, got %v", meBody["username"])
	}
	promObj := meBody["promoter"].(map[string]any)
	refCode := promObj["ref_code"].(string)
	if !strings.HasPrefix(refCode, "REF") {
		t.Fatalf("expected REF prefix, got %q", refCode)
	}

	// Public click probe (both query ?ref= and JSON body)
	click1 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/public/click?ref="+refCode+"&tenant_id=10", "", nil)
	if click1.Code != http.StatusOK {
		t.Fatalf("public click 1 failed (%d): %s", click1.Code, click1.Body.String())
	}
	click2 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/public/click", "", map[string]any{
		"ref_code":  refCode,
		"tenant_id": 10,
	})
	if click2.Code != http.StatusOK {
		t.Fatalf("public click 2 failed (%d): %s", click2.Code, click2.Body.String())
	}

	// Anti-Fraud 1: Self-referral MUST return 400
	selfRec := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", promoterTok, map[string]any{
		"ref_code": refCode,
	})
	if selfRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on self-referral, got %d: %s", selfRec.Code, selfRec.Body.String())
	}

	// Valid Signup #1 (User 201 from IP 203.0.113.88) -> settles 60 coins + 2 draws immediately!
	bind1 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", user201Tok, map[string]any{
		"ref_code": refCode,
	}, [2]string{"X-Forwarded-For", "203.0.113.88"})
	if bind1.Code != http.StatusOK {
		t.Fatalf("bind user 201 failed (%d): %s", bind1.Code, bind1.Body.String())
	}
	b1Body := decodeMap(t, bind1)
	if b1Body["fraud_flagged"].(bool) {
		t.Fatalf("expected fraud_flagged=false on 1st signup")
	}
	ref1 := b1Body["referral"].(map[string]any)
	ipHash1 := ref1["ip_hash"].(string)
	if len(ipHash1) != 64 || strings.Contains(ipHash1, "203.0.113.88") {
		t.Fatalf("expected 64-char SHA-256 ip_hash with zero raw PII, got %q", ipHash1)
	}
	rwd1 := b1Body["reward"].(map[string]any)
	if rwd1["status"] != RewardStatusSettled || rwd1["billing_synced"] != true || rwd1["lottery_synced"] != true {
		t.Fatalf("expected immediate settled + synced signup reward, got %+v", rwd1)
	}

	// Anti-Fraud 2: Re-binding User 201 MUST return 409 Conflict
	dupBind := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", user201Tok, map[string]any{
		"ref_code": refCode,
	})
	if dupBind.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate invitee bind, got %d: %s", dupBind.Code, dupBind.Body.String())
	}

	// Valid Signup #2 via internal service token (User 202 from same IP 203.0.113.88, still within cap=2)
	bind2 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind?tenantId=10", svcBindTok, map[string]any{
		"ref_code":        refCode,
		"invitee_user_id": 202,
		"client_ip":       "203.0.113.88",
	})
	if bind2.Code != http.StatusOK || decodeMap(t, bind2)["fraud_flagged"].(bool) {
		t.Fatalf("expected 2nd signup from same IP to pass within cap=2, got %d %s", bind2.Code, bind2.Body.String())
	}

	// Anti-Fraud 3: Signup #3 from same IP 203.0.113.88 exceeds max_daily_signups_per_ip (2) -> fraud_flagged + rejected_fraud!
	md.mu.Lock()
	billingBeforeFraud := len(md.billingCalls)
	lotteryBeforeFraud := len(md.lotteryCalls)
	md.mu.Unlock()

	bind3 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind?tenantId=10", svcBindTok, map[string]any{
		"ref_code":        refCode,
		"invitee_user_id": 203,
		"client_ip":       "203.0.113.88",
	})
	if bind3.Code != http.StatusOK {
		t.Fatalf("expected 200 fraud-recorded response on IP cap hit, got %d: %s", bind3.Code, bind3.Body.String())
	}
	b3Body := decodeMap(t, bind3)
	if !b3Body["fraud_flagged"].(bool) {
		t.Fatalf("expected fraud_flagged=true on 3rd signup from same IP")
	}
	rwd3 := b3Body["reward"].(map[string]any)
	if rwd3["status"] != RewardStatusRejectedFraud || int64(rwd3["reward_coins"].(float64)) != 0 || int(rwd3["reward_draws"].(float64)) != 0 {
		t.Fatalf("expected rejected_fraud with 0 coins/draws, got %+v", rwd3)
	}

	md.mu.Lock()
	if len(md.billingCalls) != billingBeforeFraud || len(md.lotteryCalls) != lotteryBeforeFraud {
		t.Fatalf("fraud-rejected signup MUST NOT call svc-billing or svc-lottery")
	}
	if md.billingCalls[0].IdempotencyKey != "aff-coin-"+rwd1["reward_no"].(string) || md.billingCalls[0].Amount != 60 {
		t.Fatalf("unexpected billing topup payload: %+v", md.billingCalls[0])
	}
	if md.lotteryCalls[0]["idempotency_key"] != "aff-draw-"+rwd1["reward_no"].(string) || md.lotteryCalls[0]["campaign_code"] != "spring-wheel" {
		t.Fatalf("unexpected lottery grant payload: %+v", md.lotteryCalls[0])
	}
	md.mu.Unlock()

	// Fraud-flagged user placing an order MUST be skipped cleanly (matched: false)
	fraudOrder := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcBindTok, map[string]any{
		"order_no":      "ORD-FRAUD-203",
		"buyer_user_id": 203,
		"amount_micros": 50_000_000,
	})
	if fraudOrder.Code != http.StatusOK || decodeMap(t, fraudOrder)["matched"].(bool) {
		t.Fatalf("expected matched=false for fraud-flagged buyer, got %s", fraudOrder.Body.String())
	}

	// Verify promoter totals: 2 clicks, 2 valid referrals, 120 coins, 4 draws
	meAfter := decodeMap(t, doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil))
	pAfter := meAfter["promoter"].(map[string]any)
	if int64(pAfter["clicks_count"].(float64)) != 2 ||
		int64(pAfter["referrals_count"].(float64)) != 2 ||
		int64(pAfter["total_coins_earned"].(float64)) != 120 ||
		int(pAfter["total_draws_earned"].(float64)) != 4 {
		t.Fatalf("unexpected promoter stats after signups: %+v", pAfter)
	}
}

// 2. First-Order Bonus + Percentage Commission + Min-Order Threshold + Order Idempotency.
func TestFirstOrderBonusAndCommissionCalculation(t *testing.T) {
	priv := setupTestEnv(t)
	_, pfc, _ := startMockGateway(t, priv, false)
	srv := newTestAffiliateServer(t, pfc)
	router := srv.router()

	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 10)
	promoterTok := mintUserJWT(t, priv, 100, "alice", "user", 10)
	buyerTok := mintUserJWT(t, priv, 301, "charlie", "user", 10)
	svcWriteTok := mintServiceJWT(t, priv, "svc-pay", []string{"svc-affiliate:affiliate.write"})

	doJSONReq(t, router, http.MethodPut, "/api/affiliate/program", adminTok, map[string]any{
		"enabled":                 true,
		"signup_reward_coins":     0,
		"signup_reward_draws":     0,
		"first_order_bonus_coins": 150,
		"first_order_bonus_draws": 2,
		"order_commission_bps":    500, // 5%
		"coins_per_currency_unit": 100, // $1 = 100 coins
		"min_order_micros":        10_000_000,
		"cooldown_hours":          0,
	})

	refCode := decodeMap(t, doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil))["promoter"].(map[string]any)["ref_code"].(string)

	bindRec := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", buyerTok, map[string]any{"ref_code": refCode})
	if bindRec.Code != http.StatusOK {
		t.Fatalf("bind failed: %s", bindRec.Body.String())
	}

	// Sub-minimum order ($5 < $10 min_order_micros) -> matched=false and does NOT burn first-order bonus!
	smallRec := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-SMALL-1",
		"buyer_user_id": 301,
		"amount_micros": 5_000_000,
	})
	if decodeMap(t, smallRec)["matched"].(bool) {
		t.Fatalf("expected below-minimum order to skip commission")
	}

	// First qualifying order: $20.00 -> 20*100*5% = 100 commission coins + 150 first-order bonus = 250 coins, +2 draws!
	ord1 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-QUAL-1",
		"buyer_user_id": 301,
		"amount_micros": 20_000_000,
		"currency":      "USD",
	})
	if ord1.Code != http.StatusOK {
		t.Fatalf("order 1 failed (%d): %s", ord1.Code, ord1.Body.String())
	}
	o1Body := decodeMap(t, ord1)
	if !o1Body["matched"].(bool) || !o1Body["first_order_applied"].(bool) {
		t.Fatalf("expected matched=true and first_order_applied=true, got %+v", o1Body)
	}
	rwd1 := o1Body["reward"].(map[string]any)
	if int64(rwd1["reward_coins"].(float64)) != 250 || int(rwd1["reward_draws"].(float64)) != 2 || rwd1["status"] != RewardStatusSettled {
		t.Fatalf("expected 250 coins & 2 draws settled, got %+v", rwd1)
	}

	// Idempotent duplicate order webhook replay
	ord1Dup := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-QUAL-1",
		"buyer_user_id": 301,
		"amount_micros": 20_000_000,
	})
	if !decodeMap(t, ord1Dup)["duplicate"].(bool) {
		t.Fatalf("expected duplicate=true on replayed order_no")
	}

	// Second qualifying order: $40.00 -> ONLY 5% percentage commission (40*100*5% = 200 coins, 0 draws)
	ord2 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-QUAL-2",
		"buyer_user_id": 301,
		"amount_micros": 40_000_000,
	})
	o2Body := decodeMap(t, ord2)
	if o2Body["first_order_applied"].(bool) {
		t.Fatalf("second order must NOT re-apply first-order bonus")
	}
	rwd2 := o2Body["reward"].(map[string]any)
	if int64(rwd2["reward_coins"].(float64)) != 200 || int(rwd2["reward_draws"].(float64)) != 0 {
		t.Fatalf("expected 200 coins & 0 draws on 2nd order, got %+v", rwd2)
	}
}

// 3. Cooldown Hold -> Refund Clawback -> Due Settlement Calling Mocked svc-billing & svc-lottery.
func TestCooldownHoldRefundClawbackAndDueSettlement(t *testing.T) {
	priv := setupTestEnv(t)
	_, pfc, md := startMockGateway(t, priv, false)
	srv := newTestAffiliateServer(t, pfc)
	router := srv.router()

	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 10)
	promoterTok := mintUserJWT(t, priv, 100, "alice", "user", 10)
	buyerTok := mintUserJWT(t, priv, 401, "dave", "user", 10)
	svcWriteTok := mintServiceJWT(t, priv, "svc-pay", []string{"svc-affiliate:affiliate.write"})

	// Enable 24-hour cooldown window
	doJSONReq(t, router, http.MethodPut, "/api/affiliate/program", adminTok, map[string]any{
		"enabled":                 true,
		"signup_reward_coins":     0,
		"signup_reward_draws":     0,
		"first_order_bonus_coins": 50,
		"first_order_bonus_draws": 1,
		"order_commission_bps":    1000, // 10%
		"coins_per_currency_unit": 100,
		"cooldown_hours":          24,
	})

	refCode := decodeMap(t, doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil))["promoter"].(map[string]any)["ref_code"].(string)
	doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", buyerTok, map[string]any{"ref_code": refCode})

	// Order A ($30.00 -> 300 + 50 = 350 coins, 1 draw) enters pending cooldown
	ordA := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-REFUND-ME",
		"buyer_user_id": 401,
		"amount_micros": 30_000_000,
	})
	rwdA := decodeMap(t, ordA)["reward"].(map[string]any)
	rewardNoA := rwdA["reward_no"].(string)
	if rwdA["status"] != RewardStatusPending {
		t.Fatalf("expected pending status during cooldown, got %v", rwdA["status"])
	}

	// settle-due right now must settle 0 rewards because available_at is +24h in future
	due0 := decodeMap(t, doJSONReq(t, router, http.MethodPost, "/api/affiliate/rewards/settle-due", adminTok, map[string]any{}))
	if int(due0["settled"].(float64)) != 0 {
		t.Fatalf("expected 0 settled before cooldown expires, got %+v", due0)
	}

	// Refund Order A during cooldown -> clawed_back!
	refRec := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/refund?tenantId=10", svcWriteTok, map[string]any{
		"order_no": "ORD-REFUND-ME",
		"reason":   "buyer requested full refund",
	})
	if refRec.Code != http.StatusOK {
		t.Fatalf("refund hook failed (%d): %s", refRec.Code, refRec.Body.String())
	}
	refBody := decodeMap(t, refRec)
	if !refBody["clawed_back"].(bool) || refBody["reward"].(map[string]any)["status"] != RewardStatusClawedBack {
		t.Fatalf("expected clawed_back=true, got %+v", refBody)
	}

	// Attempting manual settle on clawed-back reward must return 409 Conflict and issue 0 coins
	manualClawed := doJSONReq(t, router, http.MethodPost, "/api/affiliate/rewards/"+rewardNoA+"/settle", adminTok, map[string]any{})
	if manualClawed.Code != http.StatusConflict {
		t.Fatalf("expected 409 settling clawed_back reward, got %d", manualClawed.Code)
	}

	// Order B ($50.00 -> 500 coins, 1 explicit bonus draw) enters pending cooldown, then matures
	ordB := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order?tenantId=10", svcWriteTok, map[string]any{
		"order_no":      "ORD-MATURE-OK",
		"buyer_user_id": 401,
		"amount_micros": 50_000_000,
		"reward_draws":  1,
	})
	rwdB := decodeMap(t, ordB)["reward"].(map[string]any)
	rewardNoB := rwdB["reward_no"].(string)

	// Fast-forward Order B's available_at in SQLite to simulate 24h elapsed
	pastMs := time.Now().UTC().Add(-time.Minute).UnixMilli()
	if err := srv.db.WithContext(context.Background()).
		Model(&AffiliateReward{}).
		Where("reward_no = ?", rewardNoB).
		Update("available_at", pastMs).Error; err != nil {
		t.Fatal(err)
	}

	// Trigger settle-due -> settles ONLY Order B (never Order A!)
	due1 := doJSONReq(t, router, http.MethodPost, "/api/affiliate/rewards/settle-due", adminTok, map[string]any{})
	if due1.Code != http.StatusOK {
		t.Fatalf("settle-due failed (%d): %s", due1.Code, due1.Body.String())
	}
	due1Body := decodeMap(t, due1)
	if int(due1Body["settled"].(float64)) != 1 {
		t.Fatalf("expected 1 due reward settled, got %+v", due1Body)
	}

	md.mu.Lock()
	if len(md.billingCalls) != 1 || md.billingCalls[0].IdempotencyKey != "aff-coin-"+rewardNoB || md.billingCalls[0].Amount != 500 {
		t.Fatalf("expected exactly 1 billing topup for matured Order B (500 coins), got %+v", md.billingCalls)
	}
	if len(md.lotteryCalls) != 1 || md.lotteryCalls[0]["idempotency_key"] != "aff-draw-"+rewardNoB {
		t.Fatalf("expected exactly 1 lottery grant for matured Order B, got %+v", md.lotteryCalls)
	}
	md.mu.Unlock()
}

// 4. Loose-Coupling Graceful Degradation when svc-lottery is NOT installed + Multi-Tenant Isolation.
func TestGracefulDegradationWithoutLotteryAndMultiTenantIsolation(t *testing.T) {
	priv := setupTestEnv(t)
	_, pfcNoLottery, md := startMockGateway(t, priv, true) // svc-lottery returns Kong 404
	srv := newTestAffiliateServer(t, pfcNoLottery)
	router := srv.router()

	t10Admin := mintUserJWT(t, priv, 10, "t10admin", "admin", 10)
	t20Admin := mintUserJWT(t, priv, 20, "t20admin", "admin", 20)
	superAdmin := mintUserJWT(t, priv, 1, "root", "admin", 0)
	t10Promoter := mintUserJWT(t, priv, 101, "p10", "user", 10)
	t10Invitee := mintUserJWT(t, priv, 102, "u10", "user", 10)

	// Signup in Tenant 10 when svc-lottery is absent -> BillingTopup succeeds, reward settles cleanly with lottery_synced=false!
	ref10 := decodeMap(t, doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", t10Promoter, nil))["promoter"].(map[string]any)["ref_code"].(string)
	bindRec := doJSONReq(t, router, http.MethodPost, "/api/affiliate/bind", t10Invitee, map[string]any{"ref_code": ref10})
	if bindRec.Code != http.StatusOK {
		t.Fatalf("bind without svc-lottery failed (%d): %s", bindRec.Code, bindRec.Body.String())
	}
	rwd := decodeMap(t, bindRec)["reward"].(map[string]any)
	if rwd["status"] != RewardStatusSettled || rwd["billing_synced"] != true || rwd["lottery_synced"] != false {
		t.Fatalf("expected graceful degradation (settled=true, billing_synced=true, lottery_synced=false), got %+v", rwd)
	}
	md.mu.Lock()
	if len(md.billingCalls) != 1 {
		t.Fatalf("expected billing topup to succeed even without svc-lottery")
	}
	md.mu.Unlock()

	// Strict Multi-Tenant Isolation: Tenant 20 Admin MUST NOT override ?tenantId=10 (403 Forbidden)
	crossGet := doJSONReq(t, router, http.MethodGet, "/api/affiliate/promoters?tenantId=10", t20Admin, nil)
	if crossGet.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 20 admin queries tenantId=10, got %d", crossGet.Code)
	}
	crossPut := doJSONReq(t, router, http.MethodPut, "/api/affiliate/program?tenantId=10", t20Admin, map[string]any{
		"signup_reward_coins": 999999,
	})
	if crossPut.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 20 admin mutates tenantId=10 program, got %d", crossPut.Code)
	}

	// Tenant 20 Admin listing their own promoters sees 0 rows (cannot see Tenant 10's promoter!)
	t20List := decodeMap(t, doJSONReq(t, router, http.MethodGet, "/api/affiliate/promoters", t20Admin, nil))
	if len(t20List["items"].([]any)) != 0 {
		t.Fatalf("tenant 20 must not see tenant 10 promoters, got %+v", t20List["items"])
	}

	// Regular user cannot update program or post fake order conversions (403 Forbidden)
	userPut := doJSONReq(t, router, http.MethodPut, "/api/affiliate/program", t10Promoter, map[string]any{"enabled": false})
	if userPut.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin updates program, got %d", userPut.Code)
	}
	userOrd := doJSONReq(t, router, http.MethodPost, "/api/affiliate/conversions/order", t10Promoter, map[string]any{
		"order_no":      "FAKE-1",
		"buyer_user_id": 102,
		"amount_micros": 10_000_000,
	})
	if userOrd.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin posts order conversion, got %d", userOrd.Code)
	}

	// Platform Superadmin (role=="admin" && tenantId==0) CAN inspect Tenant 10 via ?tenantId=10
	superGet := doJSONReq(t, router, http.MethodGet, "/api/affiliate/promoters?tenantId=10", superAdmin, nil)
	if superGet.Code != http.StatusOK || len(decodeMap(t, superGet)["items"].([]any)) != 1 {
		t.Fatalf("expected platform superadmin to view tenant 10 promoters, got %d %s", superGet.Code, superGet.Body.String())
	}

	// Embedded Console check: unauthenticated -> 401; authenticated -> 200 HTML containing Inertia data-page
	unauthConsole := doJSONReq(t, router, http.MethodGet, "/api/affiliate/console", "", nil)
	if unauthConsole.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /console, got %d", unauthConsole.Code)
	}
	authConsole := doJSONReq(t, router, http.MethodGet, "/api/affiliate/console", t10Admin, nil)
	if authConsole.Code != http.StatusOK || !strings.Contains(authConsole.Body.String(), "Console/Index") {
		t.Fatalf("expected 200 Inertia HTML on /console, got %d", authConsole.Code)
	}
}

// 5. Batch 2 Verification: CustomSlug shareParam (?ref=<customSlug>) & [M-06] OBO CallerScopes Isolation.
func TestCustomSlugShareParamAndCallerScopesIsolation(t *testing.T) {
	priv := setupTestEnv(t)
	srv := newTestAffiliateServer(t, nil)
	router := srv.router()

	promoterTok := mintUserJWT(t, priv, 501, "kai", "user", 10)
	readOnlySvc := mintServiceJWT(t, priv, "svc-mesh", []string{"affiliate.read"})

	// 1) Set custom slug via PATCH /api/affiliate/me/slug and verify GET /api/affiliate/me returns ?ref=<customSlug>!
	_ = doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil)
	slugRec := doJSONReq(t, router, http.MethodPatch, "/api/affiliate/me/slug", promoterTok, map[string]any{
		"custom_slug": "kai-vip",
	})
	if slugRec.Code != http.StatusOK {
		t.Fatalf("update custom slug failed (%d): %s", slugRec.Code, slugRec.Body.String())
	}
	meRec := doJSONReq(t, router, http.MethodGet, "/api/affiliate/me", promoterTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /me failed (%d): %s", meRec.Code, meRec.Body.String())
	}
	meMap := decodeMap(t, meRec)
	if meMap["shareParam"] != "?ref=kai-vip" || meMap["share_param"] != "?ref=kai-vip" {
		t.Fatalf("expected shareParam=?ref=kai-vip when custom_slug is set, got %v / %v", meMap["shareParam"], meMap["share_param"])
	}

	// 2) [M-06] OBO CallerScopes isolation: user token carries affiliate.admin scope, but CallerSvc only has affiliate.read -> 403 on PUT /program!
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin10",
		"role":      "admin",
		"tenantId":  10,
		"scopes":    []string{"affiliate.admin"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	adminWithScopes, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	oboRec := doJSONReq(t, router, http.MethodPut, "/api/affiliate/program", readOnlySvc, map[string]any{
		"signup_reward_coins": 999,
	}, [2]string{"X-PF-User-Token", adminWithScopes})
	if oboRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when OBO CallerScopes lacks affiliate.admin, got %d: %s", oboRec.Code, oboRec.Body.String())
	}
}
