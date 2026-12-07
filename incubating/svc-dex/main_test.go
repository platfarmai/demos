package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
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

func init() {
	gin.SetMode(gin.TestMode)
}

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

type mockDexPlatform struct {
	mu             sync.Mutex
	balances       map[string]string // lower(addr) -> balance decimal
	nftOwners      map[string]string // lower(contract)+"#"+tokenId -> owner
	ssoIdentities  map[int][]pfclient.ExternalIdentity
	realtimeEvents []pfclient.RealtimePushRequest
	auditEvents    []pfclient.AuditEvent
}

func newMockDexPlatform(t *testing.T) (*httptest.Server, *mockDexPlatform, *pfclient.Client) {
	t.Helper()
	st := &mockDexPlatform{
		balances:      make(map[string]string),
		nftOwners:     make(map[string]string),
		ssoIdentities: make(map[int][]pfclient.ExternalIdentity),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/identities", func(w http.ResponseWriter, r *http.Request) {
		ut := strings.TrimSpace(r.Header.Get("X-PF-User-Token"))
		cl, err := pfauth.Verify(ut)
		if err != nil || cl == nil || cl.UserId <= 0 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		st.mu.Lock()
		items := append([]pfclient.ExternalIdentity(nil), st.ssoIdentities[cl.UserId]...)
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"identities": items})
	})
	mux.HandleFunc("/api/chain/query/balance", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.ChainBalanceRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.Lock()
		bal := st.balances[strings.ToLower(req.Address)]
		st.mu.Unlock()
		if bal == "" {
			bal = "0"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pfclient.ChainBalanceResult{
			Chain:    req.Chain,
			Address:  req.Address,
			Contract: req.Contract,
			Balance:  bal,
			Decimals: 18,
		})
	})
	mux.HandleFunc("/api/chain/query/owner-of", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.ChainOwnerRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		key := strings.ToLower(req.Contract) + "#" + req.TokenID
		st.mu.Lock()
		owner := st.nftOwners[key]
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pfclient.ChainOwnerResult{
			Chain:    req.Chain,
			Contract: req.Contract,
			TokenID:  req.TokenID,
			Owner:    owner,
		})
	})
	mux.HandleFunc("/api/realtime/publish", func(w http.ResponseWriter, r *http.Request) {
		var ev pfclient.RealtimePushRequest
		_ = json.NewDecoder(r.Body).Decode(&ev)
		st.mu.Lock()
		st.realtimeEvents = append(st.realtimeEvents, ev)
		st.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/audit/events", func(w http.ResponseWriter, r *http.Request) {
		var ev pfclient.AuditEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		st.mu.Lock()
		st.auditEvents = append(st.auditEvents, ev)
		st.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cli := pfclient.New(pfclient.Config{
		GatewayURL:  srv.URL,
		StaticToken: "test-svc-token",
	})
	return srv, st, cli
}

func newTestDexEngine(t *testing.T, pfc *pfclient.Client) *gin.Engine {
	t.Helper()
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory: %v", err)
	}
	if err := initDexDB(db); err != nil {
		t.Fatalf("initDexDB: %v", err)
	}
	return newRouter(db, pfc)
}

func doJSONRequest(t *testing.T, r *gin.Engine, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func generateTestEVMWallet(t *testing.T) (*big.Int, string) {
	t.Helper()
	nMinusOne := new(big.Int).Sub(secpN, big.NewInt(1))
	k, err := rand.Int(rand.Reader, nMinusOne)
	if err != nil {
		t.Fatal(err)
	}
	priv := new(big.Int).Add(k, big.NewInt(1))
	addr, err := deriveEVMAddressFromPrivKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, addr
}

// 1. Contract Trio (401 no-token, 401 tampered, 200 valid JWT) + Public Markets & Orderbook + Embedded Console
func TestContractTrioAndPublicMarkets(t *testing.T) {
	priv := setupTestRSA(t)
	_, _, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	// Missing JWT -> 401
	if code, _ := doJSONRequest(t, r, http.MethodGet, "/api/dex/me", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without JWT, got %d", code)
	}

	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// Tampered JWT -> 401
	tampered := adminTok[:len(adminTok)-3] + "xyz"
	if code, _ := doJSONRequest(t, r, http.MethodGet, "/api/dex/me", tampered, nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with tampered JWT, got %d", code)
	}

	// Valid JWT -> 200
	code, meBody := doJSONRequest(t, r, http.MethodGet, "/api/dex/me", adminTok, nil)
	if code != http.StatusOK || meBody["username"] != "admin" || meBody["nonCustodial"] != true {
		t.Fatalf("unexpected /api/dex/me response: code=%d body=%v", code, meBody)
	}

	// Public /api/dex/public/markets (no token) -> 200 with seeded multi-chain pools
	pubCode, pubMarkets := doJSONRequest(t, r, http.MethodGet, "/api/dex/public/markets", "", nil)
	if pubCode != http.StatusOK || pubMarkets["custodial"] != false {
		t.Fatalf("unexpected /public/markets: code=%d body=%v", pubCode, pubMarkets)
	}
	pools, _ := pubMarkets["pools"].([]any)
	if len(pools) < 4 {
		t.Fatalf("expected at least 4 seeded default pools across Ethereum/Base/Solana, got %d", len(pools))
	}

	// Public /api/dex/public/orderbook (no token) -> 200
	obCode, obBody := doJSONRequest(t, r, http.MethodGet, "/api/dex/public/orderbook", "", nil)
	if obCode != http.StatusOK || obBody["nonCustodial"] != true {
		t.Fatalf("unexpected /public/orderbook: code=%d body=%v", obCode, obBody)
	}

	// Embedded Inertia Console HTML shell -> 200
	req := httptest.NewRequest(http.MethodGet, "/api/dex/console", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/platform/ui/v1/pf-ui.js") {
		t.Fatalf("expected 200 Inertia console shell, got %d", w.Code)
	}
}

// 2. Real EIP-712 Maker Signature Verification & 1-Wei Tamper Forgery Rejection
func TestEIP712SignedOrderAndForgeryGuard(t *testing.T) {
	priv := setupTestRSA(t)
	_, platformState, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	traderTok := mintAccessJWT(t, priv, 101, "alice", "trader", 1)
	makerKey, makerAddr := generateTestEVMWallet(t)

	// Seed Maker on-chain ETH balance = 5 ETH
	platformState.mu.Lock()
	platformState.balances[strings.ToLower(makerAddr)] = "5000000000000000000"
	platformState.mu.Unlock()

	expiry := time.Now().UTC().Add(30 * time.Minute).Unix()
	tdCode, tdResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/typed-data", traderTok, map[string]any{
		"chain":      "ethereum",
		"chainId":    1,
		"maker":      makerAddr,
		"assetKind":  "erc20",
		"sellToken":  "ETH",
		"sellAmount": "1000000000000000000", // 1 ETH
		"buyToken":   "USDC",
		"buyAmount":  "3250000000", // 3,250 USDC
		"salt":       "987654321",
		"expiry":     expiry,
	})
	if tdCode != http.StatusOK {
		t.Fatalf("typed-data failed (%d): %v", tdCode, tdResp)
	}

	domSepHex, _ := tdResp["domainSeparator"].(string)
	structHashHex, _ := tdResp["structHash"].(string)
	digestHex, _ := tdResp["digestHex"].(string)

	// Independently verify EIP-712 digest == keccak256("\x19\x01" || domainSeparator || structHash)
	domSepBytes, _ := hex.DecodeString(strings.TrimPrefix(domSepHex, "0x"))
	structBytes, _ := hex.DecodeString(strings.TrimPrefix(structHashHex, "0x"))
	expectedDigest := keccak256([]byte{0x19, 0x01}, domSepBytes, structBytes)
	if "0x"+hex.EncodeToString(expectedDigest) != digestHex {
		t.Fatalf("EIP-712 digest mismatch: got %s want 0x%x", digestHex, expectedDigest)
	}

	// Sign real EIP-712 digest with Maker's pure-Go secp256k1 private key
	sigHex, err := signDigestSecp256k1(makerKey, expectedDigest)
	if err != nil {
		t.Fatalf("signDigestSecp256k1: %v", err)
	}

	// Case A: Tamper buyAmount by +1 wei ("3250000001") with same Maker signature -> MUST fail 401 invalid_maker_signature!
	tamperedCode, tamperedResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", traderTok, map[string]any{
		"chain":      "ethereum",
		"chainId":    1,
		"maker":      makerAddr,
		"assetKind":  "erc20",
		"sellToken":  "ETH",
		"sellAmount": "1000000000000000000",
		"buyToken":   "USDC",
		"buyAmount":  "3250000001", // +1 unit tampered!
		"salt":       "987654321",
		"expiry":     expiry,
		"signature":  sigHex,
	})
	if tamperedCode != http.StatusUnauthorized || tamperedResp["error"] != "invalid_maker_signature" {
		t.Fatalf("expected 401 invalid_maker_signature on tampered buyAmount, got %d %v", tamperedCode, tamperedResp)
	}

	// Case B: Submit genuine EIP-712 signed order with verify_onchain=true -> 201 Created!
	createCode, createResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", traderTok, map[string]any{
		"chain":          "ethereum",
		"chainId":        1,
		"maker":          makerAddr,
		"assetKind":      "erc20",
		"sellToken":      "ETH",
		"sellAmount":     "1000000000000000000",
		"buyToken":       "USDC",
		"buyAmount":      "3250000000",
		"salt":           "987654321",
		"expiry":         expiry,
		"signature":      sigHex,
		"verify_onchain": true,
	})
	if createCode != http.StatusCreated {
		t.Fatalf("expected 201 Created for valid EIP-712 order, got %d %v", createCode, createResp)
	}

	// Case C: Duplicate order_hash replay -> 409 duplicate_order
	dupCode, dupResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", traderTok, map[string]any{
		"chain":      "ethereum",
		"chainId":    1,
		"maker":      makerAddr,
		"assetKind":  "erc20",
		"sellToken":  "ETH",
		"sellAmount": "1000000000000000000",
		"buyToken":   "USDC",
		"buyAmount":  "3250000000",
		"salt":       "987654321",
		"expiry":     expiry,
		"signature":  sigHex,
	})
	if dupCode != http.StatusConflict || dupResp["error"] != "duplicate_order" {
		t.Fatalf("expected 409 duplicate_order, got %d %v", dupCode, dupResp)
	}

	platformState.mu.Lock()
	rtCount := len(platformState.realtimeEvents)
	platformState.mu.Unlock()
	if rtCount == 0 {
		t.Fatalf("expected dex.order.created realtime broadcast")
	}
}

// 3. Atomic Match, Unsigned fulfillOrder Calldata, Double-Match Prevention (409) & Settlement Confirmation
func TestAtomicOrderMatchAndDoubleTakePrevention(t *testing.T) {
	priv := setupTestRSA(t)
	_, platformState, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	makerTok := mintAccessJWT(t, priv, 101, "maker_alice", "trader", 1)
	taker1Tok := mintAccessJWT(t, priv, 202, "taker_bob", "trader", 1)
	taker2Tok := mintAccessJWT(t, priv, 303, "taker_carol", "trader", 1)

	makerKey, makerAddr := generateTestEVMWallet(t)
	_, taker1Addr := generateTestEVMWallet(t)
	_, taker2Addr := generateTestEVMWallet(t)

	expiry := time.Now().UTC().Add(45 * time.Minute).Unix()
	_, tdResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/typed-data", makerTok, map[string]any{
		"chain":      "ethereum",
		"chainId":    1,
		"maker":      makerAddr,
		"assetKind":  "erc20",
		"sellToken":  "ETH",
		"sellAmount": "2000000000000000000", // 2 ETH
		"buyToken":   "USDC",
		"buyAmount":  "6400000000", // 6,400 USDC
		"salt":       "777888999",
		"expiry":     expiry,
	})
	digestBytes, _ := hex.DecodeString(strings.TrimPrefix(tdResp["digestHex"].(string), "0x"))
	sigHex, err := signDigestSecp256k1(makerKey, digestBytes)
	if err != nil {
		t.Fatal(err)
	}

	cCode, cResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", makerTok, map[string]any{
		"chain":      "ethereum",
		"chainId":    1,
		"maker":      makerAddr,
		"assetKind":  "erc20",
		"sellToken":  "ETH",
		"sellAmount": "2000000000000000000",
		"buyToken":   "USDC",
		"buyAmount":  "6400000000",
		"salt":       "777888999",
		"expiry":     expiry,
		"signature":  sigHex,
	})
	if cCode != http.StatusCreated {
		t.Fatalf("create order failed: %d %v", cCode, cResp)
	}
	ordMap := cResp["order"].(map[string]any)
	orderID := int64(ordMap["id"].(float64))

	// Taker 1 matches order -> 200 OK with unsigned fulfillOrder calldata
	m1Code, m1Resp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/"+strconv.FormatInt(orderID, 10)+"/match", taker1Tok, map[string]any{
		"taker": taker1Addr,
	})
	if m1Code != http.StatusOK {
		t.Fatalf("taker1 match failed: %d %v", m1Code, m1Resp)
	}
	calldata, _ := m1Resp["data"].(string)
	expectedSelector := "0x" + hex.EncodeToString(keccak256([]byte(fulfillOrderSigStr))[:4])
	if !strings.HasPrefix(calldata, expectedSelector) {
		t.Fatalf("expected fulfillOrder selector %s, got %s", expectedSelector, calldata[:10])
	}
	// Verify Maker's 65-byte signature is embedded in the unsigned settlement calldata
	if !strings.Contains(strings.ToLower(calldata), strings.ToLower(strings.TrimPrefix(sigHex, "0x"))) {
		t.Fatalf("expected unsigned fulfillOrder calldata to contain maker signature")
	}

	// Taker 2 tries to match the SAME reserved order -> rejected with 409 Conflict!
	m2Code, m2Resp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/"+strconv.FormatInt(orderID, 10)+"/match", taker2Tok, map[string]any{
		"taker": taker2Addr,
	})
	if m2Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for double-match attempt, got %d %v", m2Code, m2Resp)
	}

	// Taker 1 confirms on-chain settlement with txHash -> settled!
	fillID := int64(m1Resp["fillId"].(float64))
	txHash := "0x99887766554433221100aabbccddeeff99887766554433221100aabbccddeeff"
	confCode, confResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/fills/"+strconv.FormatInt(fillID, 10)+"/confirm", taker1Tok, map[string]any{
		"txHash": txHash,
	})
	if confCode != http.StatusOK || confResp["status"] != "settled" {
		t.Fatalf("confirm fill failed: %d %v", confCode, confResp)
	}
	settledOrd := confResp["order"].(map[string]any)
	if settledOrd["status"] != "settled" {
		t.Fatalf("expected order status settled, got %v", settledOrd["status"])
	}

	platformState.mu.Lock()
	auditCount := len(platformState.auditEvents)
	platformState.mu.Unlock()
	if auditCount == 0 {
		t.Fatalf("expected svc-audit event recorded on settlement confirmation")
	}
}

// 4. Multi-Hop AMM Swap Routing (WBTC -> USDC -> ETH), 0x38ed1739 Calldata & Safety Guardrails
func TestMultiHopSwapRouterAndGuardrails(t *testing.T) {
	priv := setupTestRSA(t)
	_, _, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	traderTok := mintAccessJWT(t, priv, 55, "trader_dave", "trader", 1)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	_, recipientAddr := generateTestEVMWallet(t)

	// 1. Quote WBTC -> ETH (1 WBTC = 100,000,000 sats) -> discovers 2-hop WBTC -> USDC -> ETH!
	qCode, qResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/swap/quote", traderTok, map[string]any{
		"chain":       "ethereum",
		"tokenIn":     "WBTC",
		"tokenOut":    "ETH",
		"amountIn":    "100000000",
		"slippageBps": 50,
	})
	if qCode != http.StatusOK {
		t.Fatalf("multi-hop swap quote failed: %d %v", qCode, qResp)
	}
	if qResp["routeType"] != "multi_hop" {
		t.Fatalf("expected routeType=multi_hop, got %v", qResp["routeType"])
	}
	syms, _ := qResp["symbols"].([]any)
	if len(syms) != 3 || syms[0] != "WBTC" || syms[1] != "USDC" || syms[2] != "ETH" {
		t.Fatalf("expected 2-hop path [WBTC USDC ETH], got %v", syms)
	}

	// 2. Build unsigned swap transaction -> encodes 0x38ed1739 swapExactTokensForTokens calldata!
	bCode, bResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/swap/build-tx", traderTok, map[string]any{
		"chain":       "ethereum",
		"tokenIn":     "WBTC",
		"tokenOut":    "ETH",
		"amountIn":    "100000000",
		"slippageBps": 50,
		"recipient":   recipientAddr,
	})
	if bCode != http.StatusOK {
		t.Fatalf("build-tx failed: %d %v", bCode, bResp)
	}
	swapCalldata, _ := bResp["data"].(string)
	if !strings.HasPrefix(swapCalldata, "0x38ed1739") {
		t.Fatalf("expected swapExactTokensForTokens selector 0x38ed1739, got %s", swapCalldata[:10])
	}

	// 3. Guardrail A: slippageBps = 900 (> 500 hard cap) -> 400 slippage_too_high!
	sCode, sResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/swap/quote", traderTok, map[string]any{
		"chain":       "ethereum",
		"tokenIn":     "ETH",
		"tokenOut":    "USDC",
		"amountIn":    "1000000000000000000",
		"slippageBps": 900,
	})
	if sCode != http.StatusBadRequest || sResp["error"] != "slippage_too_high" {
		t.Fatalf("expected 400 slippage_too_high for 900 bps, got %d %v", sCode, sResp)
	}

	// 4. Guardrail B: Massive trade (>10% price impact) -> 400 price_impact_too_high!
	piCode, piResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/swap/build-tx", traderTok, map[string]any{
		"chain":       "ethereum",
		"tokenIn":     "WBTC",
		"tokenOut":    "USDC",
		"amountIn":    "10000000000", // 100 WBTC into 250 WBTC pool (~28.5% price impact > 1000 bps)
		"slippageBps": 100,
		"recipient":   recipientAddr,
	})
	if piCode != http.StatusBadRequest || piResp["error"] != "price_impact_too_high" {
		t.Fatalf("expected 400 price_impact_too_high circuit breaker, got %d %v", piCode, piResp)
	}

	// 5. Guardrail C: Non-allowlisted router rejected with 403 router_not_allowlisted!
	unlistedCode, unlistedResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/swap/build-tx", traderTok, map[string]any{
		"chain":         "ethereum",
		"tokenIn":       "ETH",
		"tokenOut":      "USDC",
		"amountIn":      "1000000000000000000",
		"routerAddress": "0x1111111111111111111111111111111111111111",
		"recipient":     recipientAddr,
	})
	if unlistedCode != http.StatusForbidden || unlistedResp["error"] != "router_not_allowlisted" {
		t.Fatalf("expected 403 router_not_allowlisted, got %d %v", unlistedCode, unlistedResp)
	}

	// Verify admin governance endpoint updates partner fee bps cleanly
	cfgCode, cfgResp := doJSONRequest(t, r, http.MethodPut, "/api/dex/config", adminTok, map[string]any{
		"partnerFeeBps": 20,
	})
	if cfgCode != http.StatusOK || cfgResp["ok"] != true {
		t.Fatalf("admin config update failed: %d %v", cfgCode, cfgResp)
	}
}

// 5. Solana Ed25519 Off-Chain Order & ERC-721 NFT On-Chain Ownership Verification
func TestSolanaEd25519AndERC721Order(t *testing.T) {
	priv := setupTestRSA(t)
	_, platformState, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	traderTok := mintAccessJWT(t, priv, 77, "sol_trader", "trader", 1)

	// Solana Ed25519 Maker keypair
	solPub, solPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	makerB58 := encodeBase58(solPub)
	expiry := time.Now().UTC().Add(30 * time.Minute).Unix()

	tdCode, tdResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/typed-data", traderTok, map[string]any{
		"chain":      "solana",
		"chainId":    101,
		"maker":      makerB58,
		"assetKind":  "spl",
		"sellToken":  "SOL",
		"sellAmount": "5000000000", // 5 SOL
		"buyToken":   "USDC",
		"buyAmount":  "1050000000", // 1,050 USDC
		"salt":       "424242",
		"expiry":     expiry,
	})
	if tdCode != http.StatusOK {
		t.Fatalf("solana typed-data failed: %d %v", tdCode, tdResp)
	}
	signMsg := tdResp["signingMessage"].(string)
	solSig := ed25519.Sign(solPriv, []byte(signMsg))
	solSigB58 := encodeBase58(solSig)

	sCode, sResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", traderTok, map[string]any{
		"chain":      "solana",
		"chainId":    101,
		"maker":      makerB58,
		"assetKind":  "spl",
		"sellToken":  "SOL",
		"sellAmount": "5000000000",
		"buyToken":   "USDC",
		"buyAmount":  "1050000000",
		"salt":       "424242",
		"expiry":     expiry,
		"signature":  solSigB58,
	})
	if sCode != http.StatusCreated {
		t.Fatalf("solana order submit failed: %d %v", sCode, sResp)
	}

	// ERC-721 NFT Order with verify_onchain=true via ChainOwnerOf
	nftMakerKey, nftMakerAddr := generateTestEVMWallet(t)
	nftContract := "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
	platformState.mu.Lock()
	platformState.nftOwners[strings.ToLower(nftContract)+"#888"] = nftMakerAddr
	platformState.mu.Unlock()

	_, nftTD := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders/typed-data", traderTok, map[string]any{
		"chain":       "ethereum",
		"chainId":     1,
		"maker":       nftMakerAddr,
		"assetKind":   "erc721",
		"sellToken":   nftContract,
		"sellTokenId": "888",
		"sellAmount":  "1",
		"buyToken":    "ETH",
		"buyAmount":   "12000000000000000000", // 12 ETH
		"salt":        "888001",
		"expiry":      expiry,
	})
	nftDigest, _ := hex.DecodeString(strings.TrimPrefix(nftTD["digestHex"].(string), "0x"))
	nftSig, _ := signDigestSecp256k1(nftMakerKey, nftDigest)

	nftCode, nftResp := doJSONRequest(t, r, http.MethodPost, "/api/dex/orders", traderTok, map[string]any{
		"chain":          "ethereum",
		"chainId":        1,
		"maker":          nftMakerAddr,
		"assetKind":      "erc721",
		"sellToken":      nftContract,
		"sellTokenId":    "888",
		"sellAmount":     "1",
		"buyToken":       "ETH",
		"buyAmount":      "12000000000000000000",
		"salt":           "888001",
		"expiry":         expiry,
		"signature":      nftSig,
		"verify_onchain": true,
	})
	if nftCode != http.StatusCreated {
		t.Fatalf("erc721 signed order failed: %d %v", nftCode, nftResp)
	}
}

// 6. Bound Wallets Prefill via /auth/identities, Tenant Override Guard & DEX_UPSTREAM_QUOTE_URL SSRF Guard
func TestDexBoundWalletsTenantOverrideAndSSRFGuard(t *testing.T) {
	priv := setupTestRSA(t)
	_, platformState, pfc := newMockDexPlatform(t)
	r := newTestDexEngine(t, pfc)

	_, evmAddr := generateTestEVMWallet(t)
	solPub, _, _ := ed25519.GenerateKey(rand.Reader)
	solAddr := encodeBase58(solPub)

	platformState.mu.Lock()
	platformState.ssoIdentities[88] = []pfclient.ExternalIdentity{
		{UserID: 88, Provider: "web3_evm", ExternalID: "eip155:1:" + strings.ToLower(evmAddr)},
		{UserID: 88, Provider: "solana", ExternalID: solAddr},
		{UserID: 88, Provider: "github", ExternalID: "octocat"},
	}
	platformState.mu.Unlock()

	traderTok := mintAccessJWT(t, priv, 88, "web3_trader", "trader", 1)
	meCode, meBody := doJSONRequest(t, r, http.MethodGet, "/api/dex/me", traderTok, nil)
	if meCode != http.StatusOK {
		t.Fatalf("GET /api/dex/me failed: %d %v", meCode, meBody)
	}
	bw, _ := meBody["boundWallets"].([]any)
	if len(bw) != 2 {
		t.Fatalf("expected 2 boundWallets (EVM + Solana, excluding github), got %v", bw)
	}
	if bw[0].(map[string]any)["address"] != evmAddr {
		t.Fatalf("expected EIP-55 EVM address %s, got %v", evmAddr, bw[0])
	}

	// Tenant Admin (tenantId=1) cannot mutate config for tenantId=2; SuperAdmin (tenantId=0) can!
	tenantAdminTok := mintAccessJWT(t, priv, 2, "t1_admin", "admin", 1)
	superAdminTok := mintAccessJWT(t, priv, 1, "root_admin", "admin", 0)

	c1, b1 := doJSONRequest(t, r, http.MethodPut, "/api/dex/config?tenantId=2", tenantAdminTok, map[string]any{
		"partnerFeeBps": 40,
	})
	if c1 != http.StatusOK || int(b1["config"].(map[string]any)["tenantId"].(float64)) != 1 {
		t.Fatalf("tenant admin must NOT override tenantId=2, got %d %v", c1, b1)
	}
	c2, b2 := doJSONRequest(t, r, http.MethodPut, "/api/dex/config?tenantId=2", superAdminTok, map[string]any{
		"partnerFeeBps": 45,
	})
	if c2 != http.StatusOK || int(b2["config"].(map[string]any)["tenantId"].(float64)) != 2 {
		t.Fatalf("superadmin must override tenantId=2, got %d %v", c2, b2)
	}

	// DEX_UPSTREAM_QUOTE_URL SSRF guard blocks metadata / core-net endpoints
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	t.Setenv("DEX_UPSTREAM_QUOTE_URL", "http://169.254.169.254/latest/meta-data/")
	if _, err := fetchExternalAggregatorQuote(
		httptest.NewRequest(http.MethodPost, "/", nil).Context(),
		"ethereum", 1, "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2", "ETH",
		"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", "USDC",
		big.NewInt(1e18), 15, 50, map[string]bool{},
	); err == nil {
		t.Fatalf("expected SSRF validation error on metadata DEX_UPSTREAM_QUOTE_URL")
	}
}
