package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

func setupTestAuth(t *testing.T) *rsa.PrivateKey {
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

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string, scopes ...string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"scopes":    scopes,
		"tenantId":  0,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func newTestLotteryServer(t *testing.T, pfc *pfclient.Client) *server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open :memory: sqlite: %v", err)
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
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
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

func mustDecodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode JSON (%d: %s): %v", rec.Code, rec.Body.String(), err)
	}
	return m
}

type mockBillingLedger struct {
	mu       sync.Mutex
	balances map[int]int64
	idemSeen map[string]int64
	charges  []pfclient.LedgerMutationRequest
	topups   []pfclient.LedgerMutationRequest
}

func newMockBillingServer(t *testing.T, initialBalances map[int]int64) (*httptest.Server, *mockBillingLedger) {
	t.Helper()
	state := &mockBillingLedger{
		balances: make(map[int]int64),
		idemSeen: make(map[string]int64),
	}
	for k, v := range initialBalances {
		state.balances[k] = v
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/billing/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/charge":
			var req pfclient.LedgerMutationRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			idemKey := fmt.Sprintf("%d:%s", req.TenantID, req.IdempotencyKey)
			if balAfter, dup := state.idemSeen[idemKey]; dup {
				_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
					OK:        true,
					Duplicate: true,
					TenantID:  req.TenantID,
					Balance:   balAfter,
					EntryID:   1,
				})
				return
			}
			if state.balances[req.TenantID] < req.Amount {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"error":"insufficient credits"}`))
				return
			}
			state.balances[req.TenantID] -= req.Amount
			balAfter := state.balances[req.TenantID]
			state.idemSeen[idemKey] = balAfter
			state.charges = append(state.charges, req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:       true,
				TenantID: req.TenantID,
				Balance:  balAfter,
				EntryID:  int64(len(state.charges)),
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/topup":
			var req pfclient.LedgerMutationRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			state.mu.Lock()
			defer state.mu.Unlock()
			idemKey := fmt.Sprintf("%d:%s", req.TenantID, req.IdempotencyKey)
			if balAfter, dup := state.idemSeen[idemKey]; dup {
				_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
					OK:        true,
					Duplicate: true,
					TenantID:  req.TenantID,
					Balance:   balAfter,
					EntryID:   1,
				})
				return
			}
			state.balances[req.TenantID] += req.Amount
			balAfter := state.balances[req.TenantID]
			state.idemSeen[idemKey] = balAfter
			state.topups = append(state.topups, req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:       true,
				TenantID: req.TenantID,
				Balance:  balAfter,
				EntryID:  int64(len(state.topups)),
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/refund":
			var req pfclient.LedgerMutationRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			state.mu.Lock()
			state.balances[req.TenantID] += req.Amount
			balAfter := state.balances[req.TenantID]
			state.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:       true,
				TenantID: req.TenantID,
				Balance:  balAfter,
			})

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, state
}

// 1. End-to-End Draw Lifecycle:
// daily free draw exhaustion -> idempotent bonus ticket grant -> bonus draws -> coin-paid draws (svc-billing mock + 402 guard) -> timezone day rollover.
func TestDrawLifecycle_Free_IdempotentGrant_Bonus_And_CoinDraws(t *testing.T) {
	priv := setupTestAuth(t)
	adminTok := mintUserJWT(t, priv, 1, "alice", "admin", 10)
	playerTok := mintUserJWT(t, priv, 42, "user9", "user", 10)
	bountySvcTok := mintServiceJWT(t, priv, "svc-bounty", "svc-lottery:lottery.grant")
	reviewsSvcTok := mintServiceJWT(t, priv, "svc-reviews", "lottery.grant")
	readOnlySvcTok := mintServiceJWT(t, priv, "svc-readonly", "svc-lottery:lottery.read")
	lotteryInternalTok := mintServiceJWT(t, priv, "svc-lottery", "svc-billing:charge", "svc-billing:topup")

	billingSrv, ledger := newMockBillingServer(t, map[int]int64{10: 0})
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  billingSrv.URL,
		StaticToken: lotteryInternalTok,
		HTTPClient:  &http.Client{Timeout: 3 * time.Second},
	})
	srv := newTestLotteryServer(t, pfc)
	fixedNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	srv.clockFn = func() time.Time { return fixedNow }
	r := srv.router()

	// Create campaign daily-wheel with 1 daily free draw, 50 coins per paid draw, max 2 paid draws/day, and a 20-coin prize
	rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns", adminTok, map[string]any{
		"code":                   "daily-wheel",
		"title":                  "每日幸运转盘",
		"daily_free_draws":       1,
		"cost_coins_per_draw":    50,
		"max_paid_draws_per_day": 2,
		"timezone":               "Asia/Shanghai",
		"hide_probabilities":     true,
		"prizes": []map[string]any{
			{
				"code":         "coins-20",
				"name":         "20 金币奖励",
				"prize_type":   "coins",
				"weight":       100,
				"total_stock":  -1,
				"coins_amount": 20,
			},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create campaign expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify /me initial allowance
	meRec := doJSONReq(t, r, http.MethodGet, "/api/lottery/me?campaign_code=daily-wheel", playerTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /me expected 200, got %d: %s", meRec.Code, meRec.Body.String())
	}
	meBody := mustDecodeMap(t, meRec)
	if meBody["username"] != "user9" || int(meBody["free_remaining"].(float64)) != 1 || int(meBody["bonus_tickets"].(float64)) != 0 || int(meBody["paid_remaining"].(float64)) != 2 {
		t.Fatalf("unexpected initial /me response: %+v", meBody)
	}

	// Step A: Consume the 1 daily free draw -> wins 20 coins topped up to svc-billing
	draw1 := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{})
	if draw1.Code != http.StatusOK {
		t.Fatalf("1st free draw expected 200, got %d: %s", draw1.Code, draw1.Body.String())
	}
	d1Body := mustDecodeMap(t, draw1)
	d1Obj := d1Body["draw"].(map[string]any)
	if d1Obj["cost_source"] != CostSourceDailyFree || d1Obj["prize_type"] != PrizeTypeCoins || d1Obj["billing_synced"] != true {
		t.Fatalf("unexpected 1st draw payload: %+v", d1Obj)
	}
	if d1Obj["username_masked"] != "u***9" {
		t.Fatalf("expected username_masked u***9, got %v", d1Obj["username_masked"])
	}
	ledger.mu.Lock()
	if ledger.balances[10] != 20 || len(ledger.topups) != 1 || !strings.HasPrefix(ledger.topups[0].IdempotencyKey, "lottery-win-") {
		t.Fatalf("expected svc-billing topup of 20 coins, got balance=%d topups=%+v", ledger.balances[10], ledger.topups)
	}
	ledger.mu.Unlock()

	// Daily free draw is now exhausted -> 2nd draw without bonus tickets or pay_with_coins returns 409
	exhaustRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{"pay_with_coins": false})
	if exhaustRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when daily free draw exhausted, got %d: %s", exhaustRec.Code, exhaustRec.Body.String())
	}

	// Step B: Authorization & Idempotency on POST /api/lottery/tickets/grant
	// 1) Regular user cannot self-grant tickets
	if forbidUser := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", playerTok, map[string]any{
		"user_id":         "42",
		"tickets":         5,
		"source":          "bounty",
		"idempotency_key": "hack:1",
	}); forbidUser.Code != http.StatusForbidden {
		t.Fatalf("regular user grant should 403, got %d", forbidUser.Code)
	}
	// 2) Service token lacking lottery.grant scope cannot grant tickets
	if forbidSvc := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant?tenantId=10", readOnlySvcTok, map[string]any{
		"user_id":         "42",
		"tickets":         2,
		"source":          "bounty",
		"idempotency_key": "ro:1",
	}); forbidSvc.Code != http.StatusForbidden {
		t.Fatalf("read-only service grant should 403, got %d", forbidSvc.Code)
	}

	// 3) Authorized svc-bounty grants 2 tickets WITHOUT campaign_code (auto-resolves tenant 10's primary enabled campaign!)
	grantPayload := map[string]any{
		"tenant_id":       10,
		"user_id":         "42",
		"tickets":         2,
		"source":          "bounty",
		"source_ref":      "sub-123",
		"idempotency_key": "bounty:sub-123:tier-1",
	}
	grant1 := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", bountySvcTok, grantPayload)
	if grant1.Code != http.StatusOK {
		t.Fatalf("ticket grant expected 200, got %d: %s", grant1.Code, grant1.Body.String())
	}
	g1Body := mustDecodeMap(t, grant1)
	if g1Body["duplicate"] != false || g1Body["campaign_code"] != "daily-wheel" || int(g1Body["bonus_tickets"].(float64)) != 2 {
		t.Fatalf("unexpected grant1 body: %+v", g1Body)
	}

	// 4) Duplicate retry with identical (tenant_id, idempotency_key) -> 200 duplicate=true, still 2 tickets!
	grantDup := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", bountySvcTok, grantPayload)
	if grantDup.Code != http.StatusOK {
		t.Fatalf("duplicate ticket grant expected 200, got %d: %s", grantDup.Code, grantDup.Body.String())
	}
	gDupBody := mustDecodeMap(t, grantDup)
	if gDupBody["duplicate"] != true || int(gDupBody["bonus_tickets"].(float64)) != 2 {
		t.Fatalf("expected duplicate=true and bonus_tickets=2, got %+v", gDupBody)
	}

	// 5) OBO service call (svc-reviews forwarding X-PF-User-Token of regular player) grants +1 ticket
	grantOBO := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", reviewsSvcTok, map[string]any{
		"user_id":         42, // also verify integer user_id JSON resilience
		"tickets":         1,
		"source":          "reviews",
		"source_ref":      "rev-999",
		"idempotency_key": "reviews:rev-999",
	}, [2]string{"X-PF-User-Token", playerTok})
	if grantOBO.Code != http.StatusOK {
		t.Fatalf("OBO ticket grant expected 200, got %d: %s", grantOBO.Code, grantOBO.Body.String())
	}
	if int(mustDecodeMap(t, grantOBO)["bonus_tickets"].(float64)) != 3 {
		t.Fatalf("expected bonus_tickets=3 after OBO grant")
	}

	// Step C: Consume all 3 bonus tickets
	for i := 1; i <= 3; i++ {
		bDraw := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{"pay_with_coins": true})
		if bDraw.Code != http.StatusOK {
			t.Fatalf("bonus draw #%d expected 200, got %d: %s", i, bDraw.Code, bDraw.Body.String())
		}
		bd := mustDecodeMap(t, bDraw)["draw"].(map[string]any)
		// Even though pay_with_coins=true was passed, bonus_ticket MUST take priority over coins!
		if bd["cost_source"] != CostSourceBonusTicket || int(bd["coins_spent"].(float64)) != 0 {
			t.Fatalf("bonus draw #%d should consume bonus_ticket before coins, got %+v", i, bd)
		}
	}

	// Step D: Bonus tickets now 0. Check svc-billing balance: 4 wins * 20 coins = 80 coins.
	// Let's first set balance to 30 (< 50 cost_coins_per_draw) to verify 402 insufficient funds abort!
	ledger.mu.Lock()
	ledger.balances[10] = 30
	chargesBefore := len(ledger.charges)
	ledger.mu.Unlock()

	insuffRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{"pay_with_coins": true})
	if insuffRec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 when insufficient coins, got %d: %s", insuffRec.Code, insuffRec.Body.String())
	}

	// Verify paid_used was rolled back cleanly (still paid_remaining == 2)
	meAfter402 := mustDecodeMap(t, doJSONReq(t, r, http.MethodGet, "/api/lottery/me?campaign_code=daily-wheel", playerTok, nil))
	if int(meAfter402["paid_remaining"].(float64)) != 2 || len(meAfter402["recent_draws"].([]any)) != 4 {
		t.Fatalf("402 draw should roll back cleanly without recording draw or consuming paid quota: %+v", meAfter402)
	}

	// Fund tenant wallet to 150 coins and execute 2 coin-paid draws (max_paid_draws_per_day = 2)
	ledger.mu.Lock()
	ledger.balances[10] = 150
	ledger.mu.Unlock()

	for i := 1; i <= 2; i++ {
		cDraw := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{"pay_with_coins": true})
		if cDraw.Code != http.StatusOK {
			t.Fatalf("coin draw #%d expected 200, got %d: %s", i, cDraw.Code, cDraw.Body.String())
		}
		cd := mustDecodeMap(t, cDraw)["draw"].(map[string]any)
		if cd["cost_source"] != CostSourceCoins || int(cd["coins_spent"].(float64)) != 50 {
			t.Fatalf("expected cost_source=coins and coins_spent=50, got %+v", cd)
		}
	}

	ledger.mu.Lock()
	if len(ledger.charges)-chargesBefore != 2 || !strings.HasPrefix(ledger.charges[len(ledger.charges)-1].IdempotencyKey, "lottery-spend-") {
		t.Fatalf("expected 2 lottery-spend-* charges in svc-billing, got %+v", ledger.charges)
	}
	// 150 - 2*50 (spent) + 2*20 (won) = 90
	if ledger.balances[10] != 90 {
		t.Fatalf("expected net billing balance 90, got %d", ledger.balances[10])
	}
	ledger.mu.Unlock()

	// 3rd coin draw on same day exceeds max_paid_draws_per_day=2 -> 409 Conflict
	capRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", playerTok, map[string]any{"pay_with_coins": true})
	if capRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when max_paid_draws_per_day reached, got %d: %s", capRec.Code, capRec.Body.String())
	}

	// Step E: Advance clock to next day in Asia/Shanghai -> daily free & paid quotas reset
	fixedNow = fixedNow.Add(24 * time.Hour)
	meNextDay := mustDecodeMap(t, doJSONReq(t, r, http.MethodGet, "/api/lottery/me?campaign_code=daily-wheel", playerTok, nil))
	if int(meNextDay["free_remaining"].(float64)) != 1 || int(meNextDay["paid_remaining"].(float64)) != 2 {
		t.Fatalf("expected next-day quota reset, got %+v", meNextDay)
	}
}

// 2. Capped Prize Anti-Oversell Concurrency Test:
// remaining_stock=1 prize MUST NEVER issue more than 1 time across concurrent draws,
// and simultaneous double-click draws by a single user with daily_free_draws=1 MUST NEVER draw twice.
func TestConcurrentDraws_CappedStockNeverOversells(t *testing.T) {
	priv := setupTestAuth(t)
	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 1)

	runSuite := func(t *testing.T, label string, dbDSN string, opts ...pform.Option) {
		t.Helper()
		gin.SetMode(gin.TestMode)
		db, err := pform.Open(dbDSN, opts...)
		if err != nil {
			t.Fatalf("[%s] open db: %v", label, err)
		}
		if sqlDB, sErr := db.DB(); sErr == nil {
			t.Cleanup(func() { _ = sqlDB.Close() })
		}
		if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
			t.Fatalf("[%s] migrate: %v", label, err)
		}
		srv := newServer(db, nil)
		r := srv.router()

		// Create flash-drop campaign where grand-item has ultra-high weight (100,000) and remaining_stock=1,
		// plus an unlimited consolation prize (weight 1).
		cRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns", adminTok, map[string]any{
			"code":             "flash-drop",
			"title":            "限量秒杀抽奖",
			"daily_free_draws": 1,
			"prizes": []map[string]any{
				{
					"code":        "grand-item",
					"name":        "典藏版显卡",
					"prize_type":  "item",
					"weight":      100000,
					"total_stock": 1,
				},
				{
					"code":        "consolation",
					"name":        "谢谢参与",
					"prize_type":  "empty",
					"weight":      1,
					"total_stock": -1,
				},
			},
		})
		if cRec.Code != http.StatusCreated {
			t.Fatalf("[%s] create campaign failed: %d %s", label, cRec.Code, cRec.Body.String())
		}

		// Launch 30 concurrent users + 10 duplicate concurrent requests for user #100 (40 goroutines total)
		const distinctUsers = 30
		const dupRequestsForUser100 = 10

		tokens := make([]string, 0, distinctUsers+dupRequestsForUser100-1)
		user100Tok := mintUserJWT(t, priv, 100, "racer100", "user", 1)
		for i := 0; i < dupRequestsForUser100; i++ {
			tokens = append(tokens, user100Tok)
		}
		for uid := 101; uid < 100+distinctUsers; uid++ {
			tokens = append(tokens, mintUserJWT(t, priv, uid, fmt.Sprintf("user%d", uid), "user", 1))
		}

		var (
			wg           sync.WaitGroup
			startBarrier = make(chan struct{})
			grandWins    atomic.Int32
			emptyWins    atomic.Int32
			conflicts409 atomic.Int32
			otherErrors  atomic.Int32
		)

		for _, tok := range tokens {
			wg.Add(1)
			go func(bearer string) {
				defer wg.Done()
				<-startBarrier
				rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/flash-drop/draw", bearer, map[string]any{})
				switch rec.Code {
				case http.StatusOK:
					var out struct {
						Draw LotteryDraw `json:"draw"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
						otherErrors.Add(1)
						return
					}
					switch out.Draw.PrizeCode {
					case "grand-item":
						grandWins.Add(1)
					case "consolation":
						emptyWins.Add(1)
					default:
						otherErrors.Add(1)
					}
				case http.StatusConflict:
					conflicts409.Add(1)
				default:
					otherErrors.Add(1)
				}
			}(tok)
		}

		close(startBarrier)
		wg.Wait()

		if otherErrors.Load() != 0 {
			t.Fatalf("[%s] expected 0 unexpected errors, got %d", label, otherErrors.Load())
		}
		if grandWins.Load() != 1 {
			t.Fatalf("[%s] ANTI-OVERSELL VIOLATION: expected grand-item won EXACTLY 1 time, got %d", label, grandWins.Load())
		}
		if emptyWins.Load() != distinctUsers-1 {
			t.Fatalf("[%s] expected %d consolation wins, got %d", label, distinctUsers-1, emptyWins.Load())
		}
		if conflicts409.Load() != dupRequestsForUser100-1 {
			t.Fatalf("[%s] expected %d duplicate-user 409 rejections, got %d", label, dupRequestsForUser100-1, conflicts409.Load())
		}

		// Verify DB remaining_stock is strictly 0 (never negative) and user 100 has exactly 1 draw
		var prizeRow LotteryPrize
		if err := db.Where("code = ?", "grand-item").First(&prizeRow).Error; err != nil {
			t.Fatalf("[%s] query grand-item: %v", label, err)
		}
		if prizeRow.RemainingStock != 0 {
			t.Fatalf("[%s] expected remaining_stock=0, got %d", label, prizeRow.RemainingStock)
		}
		var user100Draws int64
		db.Model(&LotteryDraw{}).Where("user_id = ?", "100").Count(&user100Draws)
		if user100Draws != 1 {
			t.Fatalf("[%s] expected user 100 to have exactly 1 draw, got %d", label, user100Draws)
		}
	}

	t.Run("MemorySQLite", func(t *testing.T) {
		runSuite(t, "memory", ":memory:")
	})
	t.Run("MultiConnWALSQLite", func(t *testing.T) {
		dbFile := filepath.Join(t.TempDir(), "lottery_concurrent.db")
		runSuite(t, "wal-multiconn", dbFile, pform.WithMaxConns(4, 8))
	})
}

// 3. Reward Fulfillment (extra_draw, coupon claim & admin fulfill), Public Wheel HideProbabilities, and Standalone Billing Degradation.
func TestRewardTypes_PublicWheel_Fulfill_And_BillingDegradation(t *testing.T) {
	priv := setupTestAuth(t)
	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 5)
	userTok := mintUserJWT(t, priv, 9, "u9", "user", 5)

	// Start with nil pfclient (standalone mode without svc-billing)
	srv := newTestLotteryServer(t, nil)
	r := srv.router()

	// Create campaign with extra_draw prize first
	rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns", adminTok, map[string]any{
		"code":               "festival",
		"title":              "周年庆转盘",
		"daily_free_draws":   1,
		"hide_probabilities": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create campaign: %d %s", rec.Code, rec.Body.String())
	}

	// Add extra_draw prize (stock=1) via POST /campaigns/:code/prizes
	p1Rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/prizes", adminTok, map[string]any{
		"code":        "plus-two",
		"name":        "再来两次",
		"prize_type":  "extra_draw",
		"weight":      100,
		"total_stock": 1,
		"extra_draws": 2,
		"sort_order":  1,
	})
	if p1Rec.Code != http.StatusCreated {
		t.Fatalf("add extra_draw prize: %d %s", p1Rec.Code, p1Rec.Body.String())
	}

	// Draw 1: consumes daily_free -> wins extra_draw (+2 bonus_tickets!)
	d1 := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/draw", userTok, nil)
	if d1.Code != http.StatusOK {
		t.Fatalf("draw extra_draw failed: %d %s", d1.Code, d1.Body.String())
	}
	d1Map := mustDecodeMap(t, d1)
	if int(d1Map["remaining"].(map[string]any)["bonus_tickets"].(float64)) != 2 {
		t.Fatalf("expected +2 bonus_tickets from extra_draw win, got %+v", d1Map)
	}

	// Add coupon prize (stock=1) and coins prize (stock=1)
	p2Rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/prizes", adminTok, map[string]any{
		"code":         "vip-coupon",
		"name":         "8折神券",
		"prize_type":   "coupon",
		"weight":       50,
		"total_stock":  1,
		"reward_value": "VIP80",
		"sort_order":   2,
	})
	if p2Rec.Code != http.StatusCreated {
		t.Fatalf("add coupon prize: %d %s", p2Rec.Code, p2Rec.Body.String())
	}

	// Draw 2: consumes 1 bonus_ticket -> wins coupon with LTY-XXXX-XXXX claim_code & pending_claim
	d2 := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/draw", userTok, nil)
	if d2.Code != http.StatusOK {
		t.Fatalf("draw coupon failed: %d %s", d2.Code, d2.Body.String())
	}
	d2Draw := mustDecodeMap(t, d2)["draw"].(map[string]any)
	claimCode, _ := d2Draw["claim_code"].(string)
	drawNo, _ := d2Draw["draw_no"].(string)
	if !strings.HasPrefix(claimCode, "LTY-") || len(claimCode) != 13 || d2Draw["fulfillment_status"] != FulfillmentPendingClaim {
		t.Fatalf("expected LTY-XXXX-XXXX pending_claim, got %+v", d2Draw)
	}

	// Admin marks coupon draw fulfilled via POST /api/lottery/draws/:drawNo/fulfill
	fulfillRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/draws/"+drawNo+"/fulfill", adminTok, nil)
	if fulfillRec.Code != http.StatusOK {
		t.Fatalf("fulfill draw failed: %d %s", fulfillRec.Code, fulfillRec.Body.String())
	}
	if mustDecodeMap(t, fulfillRec)["draw"].(map[string]any)["fulfillment_status"] != FulfillmentFulfilled {
		t.Fatalf("expected fulfillment_status=fulfilled")
	}

	// Add coins prize and test standalone degradation (billing_synced=false) vs LOTTERY_REQUIRE_BILLING=true (fail closed 502)
	p3Rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/prizes", adminTok, map[string]any{
		"code":         "coins-88",
		"name":         "88 金币",
		"prize_type":   "coins",
		"weight":       50,
		"total_stock":  -1,
		"coins_amount": 88,
		"sort_order":   3,
	})
	if p3Rec.Code != http.StatusCreated {
		t.Fatalf("add coins prize: %d %s", p3Rec.Code, p3Rec.Body.String())
	}

	// With LOTTERY_REQUIRE_BILLING=true and unreachable billing, draw fails closed (502) without consuming remaining bonus ticket!
	t.Setenv("LOTTERY_REQUIRE_BILLING", "true")
	failClosed := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/draw", userTok, nil)
	if failClosed.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 fail-closed when LOTTERY_REQUIRE_BILLING=true and billing unreachable, got %d: %s", failClosed.Code, failClosed.Body.String())
	}

	// With LOTTERY_REQUIRE_BILLING=false (default standalone), draw degrades gracefully with billing_synced=false
	t.Setenv("LOTTERY_REQUIRE_BILLING", "false")
	d3 := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/festival/draw", userTok, nil)
	if d3.Code != http.StatusOK {
		t.Fatalf("standalone coins draw expected 200, got %d: %s", d3.Code, d3.Body.String())
	}
	d3Draw := mustDecodeMap(t, d3)["draw"].(map[string]any)
	if d3Draw["prize_type"] != PrizeTypeCoins || d3Draw["billing_synced"] != false {
		t.Fatalf("expected standalone coins draw with billing_synced=false, got %+v", d3Draw)
	}

	// Verify Public Wheel Endpoint hides weights when hide_probabilities=true and never exposes claim_code/user_id
	pubRec := doJSONReq(t, r, http.MethodGet, "/api/lottery/public/campaigns/festival?tenant_id=5", "", nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public campaign expected 200, got %d: %s", pubRec.Code, pubRec.Body.String())
	}
	pubMap := mustDecodeMap(t, pubRec)
	pubPrizes := pubMap["prizes"].([]any)
	if len(pubPrizes) != 3 {
		t.Fatalf("expected 3 public prizes, got %d", len(pubPrizes))
	}
	for _, rawP := range pubPrizes {
		pm := rawP.(map[string]any)
		if _, leaked := pm["weight"]; leaked {
			t.Fatalf("weight leaked when hide_probabilities=true: %+v", pm)
		}
		if _, leaked := pm["probability_bps"]; leaked {
			t.Fatalf("probability_bps leaked when hide_probabilities=true: %+v", pm)
		}
	}
	winners := pubMap["recent_winners"].([]any)
	if len(winners) != 3 {
		t.Fatalf("expected 3 non-empty recent winners, got %d", len(winners))
	}
	for _, rawW := range winners {
		wm := rawW.(map[string]any)
		if _, leaked := wm["claim_code"]; leaked {
			t.Fatalf("claim_code leaked in public recent_winners: %+v", wm)
		}
		if _, leaked := wm["user_id"]; leaked {
			t.Fatalf("user_id leaked in public recent_winners: %+v", wm)
		}
		if wm["username_masked"] != "u***9" {
			t.Fatalf("expected masked winner u***9, got %v", wm["username_masked"])
		}
	}

	// Update campaign hide_probabilities=false via PUT /campaigns/:code and verify weights are exposed
	updCamp := doJSONReq(t, r, http.MethodPut, "/api/lottery/campaigns/festival", adminTok, map[string]any{
		"hide_probabilities": false,
	})
	if updCamp.Code != http.StatusOK {
		t.Fatalf("update campaign: %d %s", updCamp.Code, updCamp.Body.String())
	}
	pubOpen := mustDecodeMap(t, doJSONReq(t, r, http.MethodGet, "/api/lottery/public/campaigns/festival?tenant_id=5", "", nil))
	firstOpenPrize := pubOpen["prizes"].([]any)[0].(map[string]any)
	if _, ok := firstOpenPrize["weight"]; !ok {
		t.Fatalf("expected weight present when hide_probabilities=false: %+v", firstOpenPrize)
	}
}

// 4. Multi-Tenant Isolation, Tenant Admin vs Platform Superadmin Boundary, Prize Update/Delete, and Console Render.
func TestMultiTenantIsolation_And_ConsoleRender(t *testing.T) {
	priv := setupTestAuth(t)
	superAdminTok := mintUserJWT(t, priv, 1, "root", "admin", 0)
	t1AdminTok := mintUserJWT(t, priv, 11, "t1admin", "admin", 1)
	t2AdminTok := mintUserJWT(t, priv, 22, "t2admin", "admin", 2)
	t1UserTok := mintUserJWT(t, priv, 101, "t1player", "user", 1)
	t2UserTok := mintUserJWT(t, priv, 202, "t2player", "user", 2)

	srv := newTestLotteryServer(t, nil)
	r := srv.router()

	// Both Tenant 1 and Tenant 2 create a campaign with identical code "daily-wheel"
	for _, tc := range []struct {
		tok       string
		prizeName string
	}{
		{t1AdminTok, "租户一专属大奖"},
		{t2AdminTok, "租户二专属大奖"},
	} {
		rec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns", tc.tok, map[string]any{
			"code":             "daily-wheel",
			"title":            tc.prizeName,
			"daily_free_draws": 1,
			"prizes": []map[string]any{
				{
					"code":        "only-prize",
					"name":        tc.prizeName,
					"prize_type":  "item",
					"weight":      10,
					"total_stock": 1,
				},
			},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create campaign failed: %d %s", rec.Code, rec.Body.String())
		}
	}

	// Tenant 1 admin MUST NOT read, mutate, or grant tickets in Tenant 2!
	if crossRead := doJSONReq(t, r, http.MethodGet, "/api/lottery/campaigns?tenantId=2", t1AdminTok, nil); crossRead.Code != http.StatusForbidden {
		t.Fatalf("tenant 1 admin reading tenant 2 should 403, got %d", crossRead.Code)
	}
	if crossGrant := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", t1AdminTok, map[string]any{
		"tenant_id":       2,
		"user_id":         "202",
		"tickets":         5,
		"idempotency_key": "cross-attempt",
	}); crossGrant.Code != http.StatusForbidden {
		t.Fatalf("tenant 1 admin granting to tenant 2 should 403, got %d", crossGrant.Code)
	}

	// Regular user MUST NOT access admin campaign list, full draw list, or embedded admin console
	if uCamp := doJSONReq(t, r, http.MethodGet, "/api/lottery/campaigns", t1UserTok, nil); uCamp.Code != http.StatusForbidden {
		t.Fatalf("regular user listing admin campaigns should 403, got %d", uCamp.Code)
	}
	if uDraws := doJSONReq(t, r, http.MethodGet, "/api/lottery/draws", t1UserTok, nil); uDraws.Code != http.StatusForbidden {
		t.Fatalf("regular user listing tenant draws should 403, got %d", uDraws.Code)
	}
	if uConsole := doJSONReq(t, r, http.MethodGet, "/api/lottery/console", t1UserTok, nil); uConsole.Code != http.StatusForbidden {
		t.Fatalf("regular user accessing admin console should 403, got %d", uConsole.Code)
	}

	// Tenant 2 user draws Tenant 2's single stock item; Tenant 1's single stock item remains untouched!
	t2DrawRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", t2UserTok, nil)
	if t2DrawRec.Code != http.StatusOK {
		t.Fatalf("t2 draw failed: %d %s", t2DrawRec.Code, t2DrawRec.Body.String())
	}
	t2Draw := mustDecodeMap(t, t2DrawRec)["draw"].(map[string]any)
	if t2Draw["prize_name"] != "租户二专属大奖" {
		t.Fatalf("t2 user won wrong tenant prize: %+v", t2Draw)
	}

	// Tenant 1 admin cannot fulfill Tenant 2's drawNo
	t2DrawNo := t2Draw["draw_no"].(string)
	if crossFulfill := doJSONReq(t, r, http.MethodPost, "/api/lottery/draws/"+t2DrawNo+"/fulfill", t1AdminTok, nil); crossFulfill.Code != http.StatusNotFound {
		t.Fatalf("tenant 1 admin fulfilling tenant 2 draw should 404, got %d", crossFulfill.Code)
	}

	// Tenant 1 user still wins Tenant 1's single stock item cleanly
	t1DrawRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/daily-wheel/draw", t1UserTok, nil)
	if t1DrawRec.Code != http.StatusOK {
		t.Fatalf("t1 draw failed: %d %s", t1DrawRec.Code, t1DrawRec.Body.String())
	}
	if mustDecodeMap(t, t1DrawRec)["draw"].(map[string]any)["prize_name"] != "租户一专属大奖" {
		t.Fatalf("t1 user won wrong prize")
	}

	// Platform Superadmin (tenantId == 0) CAN inspect Tenant 2 via ?tenantId=2
	saRec := doJSONReq(t, r, http.MethodGet, "/api/lottery/draws?tenantId=2", superAdminTok, nil)
	if saRec.Code != http.StatusOK || int(mustDecodeMap(t, saRec)["total"].(float64)) != 1 {
		t.Fatalf("superadmin cross-tenant draws query failed: %d %s", saRec.Code, saRec.Body.String())
	}

	// Prize PUT & DELETE within Tenant 1
	t1List := mustDecodeMap(t, doJSONReq(t, r, http.MethodGet, "/api/lottery/campaigns", t1AdminTok, nil))
	t1Prizes := t1List["campaigns"].([]any)[0].(map[string]any)["prizes"].([]any)
	pID := int64(t1Prizes[0].(map[string]any)["id"].(float64))

	putPrize := doJSONReq(t, r, http.MethodPut, fmt.Sprintf("/api/lottery/campaigns/daily-wheel/prizes/%d", pID), t1AdminTok, map[string]any{
		"total_stock":     5,
		"remaining_stock": 5,
		"weight":          25,
	})
	if putPrize.Code != http.StatusOK {
		t.Fatalf("PUT prize failed: %d %s", putPrize.Code, putPrize.Body.String())
	}
	delPrize := doJSONReq(t, r, http.MethodDelete, fmt.Sprintf("/api/lottery/campaigns/daily-wheel/prizes/%d", pID), t1AdminTok, nil)
	if delPrize.Code != http.StatusOK {
		t.Fatalf("DELETE prize failed: %d %s", delPrize.Code, delPrize.Body.String())
	}

	// Embedded Inertia Console renders HTML shell with pf-ui and Console/Index page for Tenant 1 Admin
	consoleRec := doJSONReq(t, r, http.MethodGet, "/api/lottery/console", t1AdminTok, nil)
	if consoleRec.Code != http.StatusOK || !strings.Contains(consoleRec.Body.String(), "Console/Index") || !strings.Contains(consoleRec.Body.String(), "/platform/ui/v1/pf-ui.js") {
		t.Fatalf("console HTML render failed: %d", consoleRec.Code)
	}
}

// 5. Batch 2 Verification:
//   - [C-04] validateGrantSource backwards-compatibility ("svc-bounty"/"svc-reviews" -> "bounty"/"reviews")
//     and end-to-end httptest payload compatibility with svc-bounty & svc-reviews (omitted campaign_code auto-resolving primary campaign).
//   - [H-05] Single-tenant user (claims.TenantId == 0 -> tenantID = 1) BillingCharge & BillingTopup send
//     clean service-call context (preserving X-Request-Id WITHOUT X-PF-User-Token OBO header) to Wallet(tenant_id = 1).
func TestGrantSourceCompatAndBillingCleanServiceContext(t *testing.T) {
	priv := setupTestAuth(t)
	adminTok := mintUserJWT(t, priv, 1, "admin", "admin", 0)         // single-tenant admin (tenantId=0 -> effective 1)
	singleTenantUser := mintUserJWT(t, priv, 77, "solo", "user", 0)  // single-tenant player (tenantId=0 -> effective 1)
	bountySvcTok := mintServiceJWT(t, priv, "svc-bounty", "lottery.grant")
	reviewsSvcTok := mintServiceJWT(t, priv, "svc-reviews", "lottery.grant")
	lotteryInternalTok := mintServiceJWT(t, priv, "svc-lottery", "svc-billing:charge", "svc-billing:topup")

	var (
		mu             sync.Mutex
		seenUserTokens []string
		seenReqIDs     []string
		seenTenantIDs  []int
	)
	billingHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/billing/charge" || r.URL.Path == "/api/billing/topup" {
			var req pfclient.LedgerMutationRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			seenUserTokens = append(seenUserTokens, r.Header.Get("X-PF-User-Token"))
			seenReqIDs = append(seenReqIDs, r.Header.Get("X-Request-Id"))
			seenTenantIDs = append(seenTenantIDs, req.TenantID)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
				OK:       true,
				TenantID: req.TenantID,
				Balance:  500,
				EntryID:  1,
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer billingHTTP.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  billingHTTP.URL,
		StaticToken: lotteryInternalTok,
		HTTPClient:  billingHTTP.Client(),
	})
	srv := newTestLotteryServer(t, pfc)
	r := srv.router()

	// Create primary enabled campaign in tenant 1 (daily_free_draws=0, cost_coins_per_draw=25, max_paid_draws_per_day=2)
	cRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns", adminTok, map[string]any{
		"code":                   "main-wheel",
		"title":                  "主幸运转盘",
		"daily_free_draws":       0,
		"cost_coins_per_draw":    25,
		"max_paid_draws_per_day": 2,
		"prizes": []map[string]any{
			{
				"code":         "coins-10",
				"name":         "10 金币",
				"prize_type":   "coins",
				"weight":       100,
				"total_stock":  -1,
				"coins_amount": 10,
			},
		},
	})
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create campaign failed: %d %s", cRec.Code, cRec.Body.String())
	}

	// 1) Exact svc-bounty grantReq shape (source="bounty", source_ref="SUB-...", omitted campaign_code)
	bountyGrant := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", bountySvcTok, map[string]any{
		"tenant_id":       1,
		"tenantId":        1,
		"user_id":         77,
		"userId":          77,
		"username":        "solo",
		"draws":           1,
		"count":           1,
		"tickets":         1,
		"source":          "bounty",
		"source_ref":      "SUB-20261209-AAAA1111",
		"sourceRef":       "SUB-20261209-AAAA1111",
		"idempotency_key": "bounty-draw-SUB-20261209-AAAA1111-t1",
		"idempotencyKey":  "bounty-draw-SUB-20261209-AAAA1111-t1",
	})
	if bountyGrant.Code != http.StatusOK {
		t.Fatalf("bounty grant payload rejected: %d %s", bountyGrant.Code, bountyGrant.Body.String())
	}
	bgMap := mustDecodeMap(t, bountyGrant)
	if bgMap["campaign_code"] != "main-wheel" || bgMap["grant"].(map[string]any)["source"] != "bounty" || bgMap["grant"].(map[string]any)["source_ref"] != "SUB-20261209-AAAA1111" {
		t.Fatalf("unexpected bounty grant result: %+v", bgMap)
	}

	// 2) Exact svc-reviews lotteryReq shape (source="reviews", source_ref="rev_...", omitted campaign_code)
	reviewsGrant := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", reviewsSvcTok, map[string]any{
		"tenantId":           1,
		"tenant_id":          1,
		"userId":             77,
		"user_id":            77,
		"siteKey":            "clearfell",
		"site_key":           "clearfell",
		"count":              1,
		"tickets":            1,
		"draws":              1,
		"orderNo":            "ORD-9001",
		"order_no":           "ORD-9001",
		"externalReviewId":   "rev_9001",
		"external_review_id": "rev_9001",
		"source":             "reviews",
		"source_ref":         "rev_9001",
		"sourceRef":          "rev_9001",
		"idempotencyKey":     "tr-draw-clearfell-rev_9001",
		"idempotency_key":    "tr-draw-clearfell-rev_9001",
	})
	if reviewsGrant.Code != http.StatusOK {
		t.Fatalf("reviews grant payload rejected: %d %s", reviewsGrant.Code, reviewsGrant.Body.String())
	}
	rgMap := mustDecodeMap(t, reviewsGrant)
	if rgMap["campaign_code"] != "main-wheel" || rgMap["grant"].(map[string]any)["source"] != "reviews" || rgMap["grant"].(map[string]any)["source_ref"] != "rev_9001" {
		t.Fatalf("unexpected reviews grant result: %+v", rgMap)
	}

	// 3) Defensive legacy "svc-" prefix normalization in validateGrantSource
	legacyGrant := doJSONReq(t, r, http.MethodPost, "/api/lottery/tickets/grant", bountySvcTok, map[string]any{
		"tenant_id":       1,
		"user_id":         77,
		"tickets":         1,
		"source":          "svc-bounty",
		"idempotency_key": "legacy-svc-prefix-1",
	})
	if legacyGrant.Code != http.StatusOK || mustDecodeMap(t, legacyGrant)["grant"].(map[string]any)["source"] != "bounty" {
		t.Fatalf("expected legacy svc-bounty source to normalize to bounty: %d %s", legacyGrant.Code, legacyGrant.Body.String())
	}

	// 4) Consume all 3 bonus tickets + 1 coin-paid draw with X-Request-Id header as single-tenant user (tenantId=0 -> effective 1)
	// Every coins win (BillingTopup) and coin spend (BillingCharge) MUST strip X-PF-User-Token while keeping X-Request-Id & TenantID=1!
	for i := 0; i < 4; i++ {
		dRec := doJSONReq(t, r, http.MethodPost, "/api/lottery/campaigns/main-wheel/draw", singleTenantUser,
			map[string]any{"pay_with_coins": true},
			[2]string{"X-Request-Id", "req-wallet-ctx-001"})
		if dRec.Code != http.StatusOK {
			t.Fatalf("draw #%d failed: %d %s", i+1, dRec.Code, dRec.Body.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	// 4 draws * 1 BillingTopup + 1 BillingCharge on the 4th draw = 5 billing calls total
	if len(seenUserTokens) != 5 {
		t.Fatalf("expected 5 billing calls (4 topups + 1 charge), got %d", len(seenUserTokens))
	}
	for idx := range seenUserTokens {
		if seenUserTokens[idx] != "" {
			t.Fatalf("H-05 VIOLATION: billing call #%d leaked X-PF-User-Token=%q", idx, seenUserTokens[idx])
		}
		if seenReqIDs[idx] != "req-wallet-ctx-001" {
			t.Fatalf("expected X-Request-Id preserved as req-wallet-ctx-001 on billing call #%d, got %q", idx, seenReqIDs[idx])
		}
		if seenTenantIDs[idx] != 1 {
			t.Fatalf("expected TenantID=1 on billing call #%d, got %d", idx, seenTenantIDs[idx])
		}
	}
}
