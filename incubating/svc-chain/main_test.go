package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type mockPlatformRecorder struct {
	mu             sync.Mutex
	realtimeEvents []pfclient.RealtimePushRequest
	auditEvents    []pfclient.AuditEvent
}

func (m *mockPlatformRecorder) hasRealtimeEvent(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ev := range m.realtimeEvents {
		if ev.Event == name {
			return true
		}
	}
	return false
}

func (m *mockPlatformRecorder) auditCount(action string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	cnt := 0
	for _, ev := range m.auditEvents {
		if ev.Action == action {
			cnt++
		}
	}
	return cnt
}

func newMockPlatform(t *testing.T) (*mockPlatformRecorder, *pfclient.Client) {
	t.Helper()
	rec := &mockPlatformRecorder{}
	const svcTok = "mock-svc-chain-token"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": svcTok,
				"expiresIn":   3600,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/realtime/publish":
			var ev pfclient.RealtimePushRequest
			_ = json.NewDecoder(r.Body).Decode(&ev)
			rec.mu.Lock()
			rec.realtimeEvents = append(rec.realtimeEvents, ev)
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			rec.mu.Lock()
			rec.auditEvents = append(rec.auditEvents, ev)
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unhandled route"})
		}
	}))
	t.Cleanup(srv.Close)

	cli := pfclient.New(pfclient.Config{
		GatewayURL:   srv.URL,
		AuthURL:      srv.URL,
		ClientID:     "svc-chain",
		ClientSecret: "chain-secret",
	})
	return rec, cli
}

func newTestApp(t *testing.T) (*rsa.PrivateKey, *mockPlatformRecorder, http.Handler) {
	t.Helper()
	priv := setupTestRSA(t)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := initChainDB(db); err != nil {
		t.Fatalf("initChainDB: %v", err)
	}
	rec, pfc := newMockPlatform(t)
	gw := NewChainGateway(db)
	idx := NewChainIndexer(db, gw, pfc)
	return priv, rec, newRouter(db, pfc, gw, idx)
}

func doJSONReq(t *testing.T, h http.Handler, method, path, token string, body any) (*httptest.ResponseRecorder, map[string]any) {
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
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestABIEngineAndENSNamehash(t *testing.T) {
	if sel, err := FunctionSelectorHex("ownerOf(uint256)"); err != nil || sel != "0x6352211e" {
		t.Fatalf("ownerOf selector = %q, err = %v", sel, err)
	}
	if sel, err := FunctionSelectorHex("balanceOf(address)"); err != nil || sel != "0x70a08231" {
		t.Fatalf("balanceOf(address) selector = %q, err = %v", sel, err)
	}
	if sel, err := FunctionSelectorHex("balanceOf(address,uint256)"); err != nil || sel != "0x00fdd58e" {
		t.Fatalf("balanceOf(address,uint256) selector = %q, err = %v", sel, err)
	}
	if topic, err := EventTopic0Hex("Transfer(address indexed from, address indexed to, uint256 value)"); err != nil || topic != TopicTransfer {
		t.Fatalf("Transfer topic0 = %q, err = %v", topic, err)
	}

	cs, err := EIP55Checksum("0xd8da6bf26964af9d7eed9e03e53415d37aa96045")
	if err != nil || cs != "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045" {
		t.Fatalf("EIP-55 mismatch: got %q, err=%v", cs, err)
	}

	node, err := ENSNamehash("vitalik.eth")
	if err != nil {
		t.Fatalf("ENSNamehash: %v", err)
	}
	gotHash := "0x" + hex.EncodeToString(node[:])
	const wantVitalikNode = "0xee6c4522aab0003e8d14cd40a6af439055fd2577951148c14b6cea9a53475835"
	if gotHash != wantVitalikNode {
		t.Fatalf("vitalik.eth namehash = %s, want %s", gotHash, wantVitalikNode)
	}
}

func TestContractTrioAndPublicNetworks(t *testing.T) {
	priv, _, router := newTestApp(t)

	// 1. Public route /api/chain/public/networks -> 200 without token
	pubRec, pubBody := doJSONReq(t, router, http.MethodGet, "/api/chain/public/networks", "", nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("public/networks status = %d, want 200", pubRec.Code)
	}
	if pubBody["custodial"] != false {
		t.Fatalf("expected custodial=false, got %v", pubBody["custodial"])
	}
	nets, _ := pubBody["networks"].([]any)
	if len(nets) < 8 {
		t.Fatalf("expected 8 seeded networks, got %d", len(nets))
	}

	// 2. Unauthenticated /api/chain/me -> 401
	unauthRec, _ := doJSONReq(t, router, http.MethodGet, "/api/chain/me", "", nil)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthRec.Code)
	}

	// 3. Valid JWT -> 200 + identity claims
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	okRec, okBody := doJSONReq(t, router, http.MethodGet, "/api/chain/me", adminTok, nil)
	if okRec.Code != http.StatusOK || okBody["username"] != "admin" {
		t.Fatalf("valid JWT failed: code=%d body=%v", okRec.Code, okBody)
	}

	// 4. Tampered JWT -> 401
	tampered := adminTok[:len(adminTok)-2] + "xx"
	badRec, _ := doJSONReq(t, router, http.MethodGet, "/api/chain/me", tampered, nil)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered JWT status = %d, want 401", badRec.Code)
	}

	// 5. Embedded Console HTML shell -> 200
	consoleReq := httptest.NewRequest(http.MethodGet, "/api/chain/console", nil)
	consoleReq.Header.Set("Authorization", "Bearer "+adminTok)
	consoleRec := httptest.NewRecorder()
	router.ServeHTTP(consoleRec, consoleReq)
	if consoleRec.Code != http.StatusOK || !strings.Contains(consoleRec.Body.String(), "data-page=") {
		t.Fatalf("console render failed: status=%d", consoleRec.Code)
	}
}

func TestMultiRPCFailoverAndPFClientContracts(t *testing.T) {
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "1")
	priv, _, router := newTestApp(t)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	var primaryHits atomic.Int32
	primaryRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"upstream 502 bad gateway"}`))
	}))
	t.Cleanup(primaryRPC.Close)

	const (
		nftContract  = "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
		erc20Addr    = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
		expectedEIP55 = "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045"
		mockResolver = "0x231b0Ee14048e9dCcD1d247744d114a4EB5E8E63"
	)

	var secondaryHits atomic.Int32
	secondaryRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		var rpcReq jsonRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")

		switch rpcReq.Method {
		case "eth_call":
			pSlice, _ := rpcReq.Params.([]any)
			callObj, _ := pSlice[0].(map[string]any)
			dataHex, _ := callObj["data"].(string)

			switch {
			case strings.HasPrefix(dataHex, SelectorOwnerOf):
				// Verify tokenId 8888 (0x22b8) encoding
				if !strings.HasSuffix(strings.ToLower(dataHex), "00000000000000000000000000000000000000000000000000000000000022b8") {
					t.Errorf("unexpected ownerOf calldata: %s", dataHex)
				}
				word, _ := EncodeAddressWord(strings.ToLower(expectedEIP55))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  "0x" + hex.EncodeToString(word),
				})
			case strings.HasPrefix(dataHex, SelectorBalanceOfERC20):
				balBig, _ := new(big.Int).SetString("123456789000000000000", 10)
				word, _ := EncodeUint256Word(balBig)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  "0x" + hex.EncodeToString(word),
				})
			case strings.HasPrefix(dataHex, SelectorENSResolver):
				word, _ := EncodeAddressWord(mockResolver)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  "0x" + hex.EncodeToString(word),
				})
			case strings.HasPrefix(dataHex, SelectorENSAddr):
				word, _ := EncodeAddressWord(expectedEIP55)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result":  "0x" + hex.EncodeToString(word),
				})
			}

		case "eth_getBalance":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0xde0b6b3a7640000", // 1 ETH = 10^18 wei
			})
		}
	}))
	t.Cleanup(secondaryRPC.Close)

	// Register custom chain "eth-failover" with Primary (502, priority 10) and Secondary (200, priority 20)
	rec1, _ := doJSONReq(t, router, http.MethodPost, "/api/chain/endpoints", adminTok, map[string]any{
		"chain":    "eth-failover",
		"family":   "evm",
		"chainId":  1,
		"name":     "Primary Broken Node",
		"rpcUrl":   primaryRPC.URL,
		"priority": 10,
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("create primary endpoint failed: %d %s", rec1.Code, rec1.Body.String())
	}
	rec2, _ := doJSONReq(t, router, http.MethodPost, "/api/chain/endpoints", adminTok, map[string]any{
		"chain":    "eth-failover",
		"family":   "evm",
		"chainId":  1,
		"name":     "Secondary Healthy Node",
		"rpcUrl":   secondaryRPC.URL,
		"priority": 20,
	})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("create secondary endpoint failed: %d %s", rec2.Code, rec2.Body.String())
	}

	// Host svc-chain over httptest.Server and invoke via real pfclient SDK helpers!
	chainSrv := httptest.NewServer(router)
	t.Cleanup(chainSrv.Close)

	sdkCli := pfclient.New(pfclient.Config{
		GatewayURL:  chainSrv.URL,
		StaticToken: adminTok,
	})
	ctx := context.Background()

	// 1) ChainOwnerOf(8888): Primary returns 502 -> fails over to Secondary -> returns EIP-55 address
	ownerRes, err := sdkCli.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
		Chain:    "eth-failover",
		Contract: strings.ToLower(nftContract),
		TokenID:  "8888",
	})
	if err != nil {
		t.Fatalf("ChainOwnerOf failed: %v", err)
	}
	if ownerRes.Owner != expectedEIP55 {
		t.Fatalf("owner = %q, want exact EIP-55 %q", ownerRes.Owner, expectedEIP55)
	}
	if ownerRes.Source != "Secondary Healthy Node" || ownerRes.Cached {
		t.Fatalf("unexpected source/cache on first call: %+v", ownerRes)
	}

	// Second call hits 15s read cache
	ownerCached, err := sdkCli.ChainOwnerOf(ctx, pfclient.ChainOwnerRequest{
		Chain:    "eth-failover",
		Contract: nftContract,
		TokenID:  "8888",
	})
	if err != nil || !ownerCached.Cached || ownerCached.Owner != expectedEIP55 {
		t.Fatalf("expected cached owner result, got %+v err=%v", ownerCached, err)
	}

	// 2) ChainBalanceOf ERC-20 uint256 + Native coin
	balERC20, err := sdkCli.ChainBalanceOf(ctx, pfclient.ChainBalanceRequest{
		Chain:         "eth-failover",
		Address:       expectedEIP55,
		Contract:      erc20Addr,
		TokenStandard: "erc20",
	})
	if err != nil || balERC20.Balance != "123456789000000000000" {
		t.Fatalf("ERC-20 balance = %+v, err=%v", balERC20, err)
	}

	balNative, err := sdkCli.ChainBalanceOf(ctx, pfclient.ChainBalanceRequest{
		Chain:   "eth-failover",
		Address: expectedEIP55,
	})
	if err != nil || balNative.Balance != "1000000000000000000" {
		t.Fatalf("native balance = %+v, err=%v", balNative, err)
	}

	// 3)At this point Primary has failed 3 times (ownerOf, balanceOf ERC20, getBalance) -> circuit breaker must be OPEN!
	hitsAfterTrip := primaryHits.Load()
	if hitsAfterTrip != 3 {
		t.Fatalf("expected primary to trip circuit after 3 failures, got %d hits", hitsAfterTrip)
	}

	// 4) ChainResolveName via ENS eth_call: Primary must be skipped immediately due to 30s circuit breaker!
	ensRes, err := sdkCli.ChainResolveName(ctx, pfclient.ChainResolveRequest{
		Name:  "vitalik.eth",
		Chain: "eth-failover",
	})
	if err != nil || !ensRes.Resolved || ensRes.Address != expectedEIP55 || ensRes.Source != "ens" {
		t.Fatalf("ENS resolve failed: %+v, err=%v", ensRes, err)
	}
	if primaryHits.Load() != 3 {
		t.Fatalf("circuit breaker did not skip primary node; primaryHits=%d", primaryHits.Load())
	}
}

func TestNonCustodialGuardrailsAndBroadcast(t *testing.T) {
	priv, platformRec, router := newTestApp(t)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	forbiddenMethods := []string{
		"eth_sendTransaction",
		"eth_sign",
		"personal_sign",
		"eth_accounts",
		"importRawKey",
	}
	for _, m := range forbiddenMethods {
		rec, body := doJSONReq(t, router, http.MethodPost, "/api/chain/rpc/call", adminTok, map[string]any{
			"chain":  "sandbox",
			"method": m,
			"params": []any{},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("method %s returned HTTP %d, want 403 Forbidden (body=%v)", m, rec.Code, body)
		}
	}

	// Allowed read-only RPC call succeeds
	okRec, okBody := doJSONReq(t, router, http.MethodPost, "/api/chain/rpc/call", adminTok, map[string]any{
		"chain":  "sandbox",
		"method": "eth_chainId",
	})
	if okRec.Code != http.StatusOK || okBody["result"] != "0x7a69" {
		t.Fatalf("allowed eth_chainId failed: code=%d body=%v", okRec.Code, okBody)
	}

	// SSRF guard blocks metadata/loopback URLs when CHAIN_ALLOW_LOCAL_RPC is unset
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "0")
	ssrfRec, _ := doJSONReq(t, router, http.MethodPost, "/api/chain/endpoints", adminTok, map[string]any{
		"chain":  "ethereum",
		"name":   "Metadata SSRF Attempt",
		"rpcUrl": "http://169.254.169.254/latest/meta-data/",
	})
	if ssrfRec.Code != http.StatusForbidden {
		t.Fatalf("SSRF guard returned %d, want 403", ssrfRec.Code)
	}

	// Raw pre-signed transaction broadcast succeeds & writes compliance audit record
	rawSignedHex := "0x02f8730180843b9aca00847735940082520894d8da6bf26964af9d7eed9e03e53415d37aa960458080c080a0" + strings.Repeat("a", 64)
	txRec, txBody := doJSONReq(t, router, http.MethodPost, "/api/chain/tx/broadcast-raw", adminTok, map[string]any{
		"chain": "sandbox",
		"rawTx": rawSignedHex,
	})
	if txRec.Code != http.StatusOK || txBody["ok"] != true {
		t.Fatalf("broadcast-raw failed: %d %v", txRec.Code, txBody)
	}
	if platformRec.auditCount("chain.tx.broadcast_raw") != 1 {
		t.Fatalf("expected 1 chain.tx.broadcast_raw audit event")
	}

	// Sandbox seed + query lab
	seedRec, _ := doJSONReq(t, router, http.MethodPost, "/api/chain/sandbox/seed", adminTok, map[string]any{})
	if seedRec.Code != http.StatusOK {
		t.Fatalf("sandbox/seed failed: %d", seedRec.Code)
	}
	ownRec, ownBody := doJSONReq(t, router, http.MethodPost, "/api/chain/query/owner-of", adminTok, map[string]any{
		"chain":    "sandbox",
		"contract": "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D",
		"tokenId":  "9999",
	})
	if ownRec.Code != http.StatusOK || ownBody["owner"] != "0x71C7656EC7ab88b098defB751B7401B5f6d8976F" {
		t.Fatalf("sandbox seeded ownerOf mismatch: %d %v", ownRec.Code, ownBody)
	}
}

func TestReorgSafeEventIndexer(t *testing.T) {
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "1")
	priv, platformRec, router := newTestApp(t)
	tenant1Tok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	tenant2Tok := mintAccessJWT(t, priv, 2, "bob", "viewer", 2)

	const (
		usdcContract = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
		senderAddr   = "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045"
		recipientA   = "0x1111111111111111111111111111111111111111"
		recipientB   = "0x2222222222222222222222222222222222222222"
		hashBefore   = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashAfter    = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		parent99Hash = "0x9999999999999999999999999999999999999999999999999999999999999999"
	)

	var (
		mu       sync.Mutex
		reorged  = false
		headBlk  = int64(106) // safeTarget = 106 - 6 = 100
	)

	fromWord, _ := EncodeAddressWord(senderAddr)
	toWordA, _ := EncodeAddressWord(recipientA)
	toWordB, _ := EncodeAddressWord(recipientB)
	valWordA, _ := EncodeUint256Word(big.NewInt(5000000))
	valWordB, _ := EncodeUint256Word(big.NewInt(9000000))

	chainNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq jsonRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")

		mu.Lock()
		isReorg := reorged
		curHead := headBlk
		mu.Unlock()

		switch rpcReq.Method {
		case "eth_blockNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  FormatHexQuantity(curHead),
			})

		case "eth_getBlockByNumber":
			pSlice, _ := rpcReq.Params.([]any)
			blkHex, _ := pSlice[0].(string)
			blkNum, _ := DecodeInt64Hex(blkHex)
			blkHash := fmt.Sprintf("0x%064x", blkNum)
			if blkNum == 99 {
				blkHash = parent99Hash
			} else if blkNum == 100 {
				if isReorg {
					blkHash = hashAfter
				} else {
					blkHash = hashBefore
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"number":     FormatHexQuantity(blkNum),
					"hash":       blkHash,
					"parentHash": parent99Hash,
				},
			})

		case "eth_getLogs":
			var logItem map[string]any
			if !isReorg {
				logItem = map[string]any{
					"address":         usdcContract,
					"blockNumber":     "0x64", // 100
					"blockHash":       hashBefore,
					"transactionHash": "0x1010101010101010101010101010101010101010101010101010101010101010",
					"logIndex":        "0x0",
					"topics": []string{
						TopicTransfer,
						"0x" + hex.EncodeToString(fromWord),
						"0x" + hex.EncodeToString(toWordA),
					},
					"data": "0x" + hex.EncodeToString(valWordA),
				}
			} else {
				logItem = map[string]any{
					"address":         usdcContract,
					"blockNumber":     "0x64", // 100
					"blockHash":       hashAfter,
					"transactionHash": "0x2020202020202020202020202020202020202020202020202020202020202020",
					"logIndex":        "0x0",
					"topics": []string{
						TopicTransfer,
						"0x" + hex.EncodeToString(fromWord),
						"0x" + hex.EncodeToString(toWordB),
					},
					"data": "0x" + hex.EncodeToString(valWordB),
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []any{logItem},
			})
		}
	}))
	t.Cleanup(chainNode.Close)

	// Add mock chain endpoint
	epRec, _ := doJSONReq(t, router, http.MethodPost, "/api/chain/endpoints", tenant1Tok, map[string]any{
		"chain":    "reorg-test",
		"family":   "evm",
		"chainId":  1,
		"name":     "Reorg Sim Node",
		"rpcUrl":   chainNode.URL,
		"priority": 10,
	})
	if epRec.Code != http.StatusCreated {
		t.Fatalf("add reorg-test endpoint: %d %s", epRec.Code, epRec.Body.String())
	}

	// Create Transfer watcher at start block 99 with confirmations_required = 6
	wRec, wBody := doJSONReq(t, router, http.MethodPost, "/api/chain/watchers", tenant1Tok, map[string]any{
		"name":                  "USDC Transfer Watcher",
		"chain":                 "reorg-test",
		"contractAddress":       usdcContract,
		"eventSignature":        "Transfer(address,address,uint256)",
		"confirmationsRequired": 6,
		"lastSyncedBlock":       99,
	})
	if wRec.Code != http.StatusCreated {
		t.Fatalf("create watcher failed: %d %v", wRec.Code, wBody)
	}
	watcherID := int64(wBody["id"].(float64))

	// Phase 1: Initial Sync at head=106, confirmations=6 -> safeTarget=100
	sync1Rec, sync1Body := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/chain/watchers/%d/sync", watcherID), tenant1Tok, nil)
	if sync1Rec.Code != http.StatusOK {
		t.Fatalf("sync 1 failed: %d %v", sync1Rec.Code, sync1Body)
	}
	if int(sync1Body["confirmedCount"].(float64)) != 1 || sync1Body["reorgDetected"] != false {
		t.Fatalf("unexpected sync 1 body: %v", sync1Body)
	}
	if !platformRec.hasRealtimeEvent("chain.event.confirmed") {
		t.Fatalf("expected chain.event.confirmed realtime push")
	}

	// Phase 2: Simulate chain reorganization at block 100 (hashBefore -> hashAfter & new canonical Transfer log)
	mu.Lock()
	reorged = true
	headBlk = 106 // even at the exact same head height 106, checkpoint mismatch at 100 must trigger reorg rollback!
	mu.Unlock()

	sync2Rec, sync2Body := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/chain/watchers/%d/sync", watcherID), tenant1Tok, nil)
	if sync2Rec.Code != http.StatusOK {
		t.Fatalf("sync 2 failed: %d %v", sync2Rec.Code, sync2Body)
	}
	if sync2Body["reorgDetected"] != true || int(sync2Body["reorgedCount"].(float64)) != 1 || int(sync2Body["confirmedCount"].(float64)) != 1 {
		t.Fatalf("expected reorgDetected=true, reorgedCount=1, confirmedCount=1, got %v", sync2Body)
	}
	if !platformRec.hasRealtimeEvent("chain.event.reorged") {
		t.Fatalf("expected chain.event.reorged realtime push")
	}

	// Verify GET /api/chain/events contains 1 reorged event (recipientA) and 1 confirmed event (recipientB)
	evRec, evBody := doJSONReq(t, router, http.MethodGet, "/api/chain/events?chain=reorg-test", tenant1Tok, nil)
	if evRec.Code != http.StatusOK {
		t.Fatalf("list events failed: %d", evRec.Code)
	}
	items, _ := evBody["data"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 total events (1 reorged + 1 confirmed), got %d: %v", len(items), items)
	}

	statuses := map[string]map[string]any{}
	for _, raw := range items {
		m := raw.(map[string]any)
		st := m["status"].(string)
		statuses[st] = m["decoded"].(map[string]any)
	}
	if statuses["reorged"]["to"] != recipientA || statuses["reorged"]["value"] != "5000000" {
		t.Fatalf("reorged event decoded mismatch: %v", statuses["reorged"])
	}
	if statuses["confirmed"]["to"] != recipientB || statuses["confirmed"]["value"] != "9000000" {
		t.Fatalf("confirmed event decoded mismatch: %v", statuses["confirmed"])
	}

	// Verify multi-tenant isolation: Tenant 2 sees 0 events
	t2Rec, t2Body := doJSONReq(t, router, http.MethodGet, "/api/chain/events", tenant2Tok, nil)
	if t2Rec.Code != http.StatusOK {
		t.Fatalf("tenant 2 list events status = %d", t2Rec.Code)
	}
	t2Items, _ := t2Body["data"].([]any)
	if len(t2Items) != 0 {
		t.Fatalf("tenant isolation breach: tenant 2 saw %d events", len(t2Items))
	}
}

func TestPlatformDefaultEndpointMutationRequiresSuperAdmin(t *testing.T) {
	priv, _, router := newTestApp(t)
	tenantAdminTok := mintAccessJWT(t, priv, 10, "tenant_admin", "admin", 2)
	superAdminTok := mintAccessJWT(t, priv, 1, "superadmin", "admin", 0)

	listRec, listBody := doJSONReq(t, router, http.MethodGet, "/api/chain/endpoints", tenantAdminTok, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list endpoints failed: %d", listRec.Code)
	}
	rows, _ := listBody["data"].([]any)
	var globalEndpointID int64
	for _, r := range rows {
		m, _ := r.(map[string]any)
		if int(m["tenantId"].(float64)) == 0 {
			globalEndpointID = int64(m["id"].(float64))
			break
		}
	}
	if globalEndpointID == 0 {
		t.Fatalf("expected seeded tenant_id=0 platform endpoint")
	}

	// Tenant admin (tenantId=2) must NOT be able to disable or mutate a tenant_id=0 endpoint
	patchForbidden, _ := doJSONReq(t, router, http.MethodPatch, fmt.Sprintf("/api/chain/endpoints/%d", globalEndpointID), tenantAdminTok, map[string]any{
		"enabled":  false,
		"priority": 999,
	})
	if patchForbidden.Code != http.StatusForbidden {
		t.Fatalf("tenant admin PATCH on global endpoint returned %d, want 403", patchForbidden.Code)
	}

	// Platform superadmin (role=admin, tenantId=0) CAN mutate a tenant_id=0 endpoint
	patchOK, patchBody := doJSONReq(t, router, http.MethodPatch, fmt.Sprintf("/api/chain/endpoints/%d", globalEndpointID), superAdminTok, map[string]any{
		"enabled": false,
	})
	if patchOK.Code != http.StatusOK || patchBody["enabled"] != false {
		t.Fatalf("superadmin PATCH on global endpoint failed: %d %v", patchOK.Code, patchBody)
	}
}
