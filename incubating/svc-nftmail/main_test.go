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
	"fmt"
	"io"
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
	"gorm.io/gorm"
)

var testRSAPriv *rsa.PrivateKey

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	testRSAPriv = priv

	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		panic(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})

	tmpDir, err := os.MkdirTemp("", "svc-nftmail-jwt-*")
	if err != nil {
		panic(err)
	}
	pubPath := filepath.Join(tmpDir, "jwt.pub")
	if err := os.WriteFile(pubPath, pubPEM, 0o600); err != nil {
		panic(err)
	}
	_ = os.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	_ = os.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	pfauth.Load()

	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func mintAccessToken(t *testing.T, userID int, username, role string, tenantID int) string {
	t.Helper()
	now := time.Now()
	claims := pfauth.Claims{
		TokenType: "access",
		UserId:    userID,
		Username:  username,
		Role:      role,
		TenantId:  tenantID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "pf-auth",
			Subject:   strconv.Itoa(userID),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(testRSAPriv)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed
}

type mockCluster struct {
	mu             sync.RWMutex
	server         *httptest.Server
	nftOwners      map[string]string
	tokenBalances  map[string]string
	ensRecords     map[string]string
	ssoIdentities  map[int][]pfclient.ExternalIdentity
	walletCredits  map[int]int64
	heldCredits    map[int]int64
	holdsEnabled   bool
	holds          map[string]*pfclient.BillingHold
	nextHoldSeq    int64
	chargeHistory  []pfclient.LedgerMutationRequest
	topupHistory   []pfclient.LedgerMutationRequest
	s3Objects      map[int64][]byte
	nextFileID     int64
	fileOffline    bool
	realtimeEvents []pfclient.RealtimePushRequest
	auditEvents    []pfclient.AuditEvent
}

func newMockCluster(t *testing.T) *mockCluster {
	t.Helper()
	mc := &mockCluster{
		nftOwners:     make(map[string]string),
		tokenBalances: make(map[string]string),
		ensRecords:    make(map[string]string),
		ssoIdentities: make(map[int][]pfclient.ExternalIdentity),
		walletCredits: make(map[int]int64),
		heldCredits:   make(map[int]int64),
		holds:         make(map[string]*pfclient.BillingHold),
		s3Objects:     make(map[int64][]byte),
		nextFileID:    1000,
	}

	mux := http.NewServeMux()

	// platform/auth: GET /auth/identities (OBO X-PF-User-Token)
	mux.HandleFunc("/auth/identities", func(w http.ResponseWriter, r *http.Request) {
		ut := strings.TrimSpace(r.Header.Get("X-PF-User-Token"))
		if ut == "" {
			if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(authz, "Bearer ") {
				ut = strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
			}
		}
		cl, err := pfauth.Verify(ut)
		if err != nil || cl == nil || cl.UserId <= 0 {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing valid user token"})
			return
		}
		mc.mu.RLock()
		list := append([]pfclient.ExternalIdentity(nil), mc.ssoIdentities[cl.UserId]...)
		mc.mu.RUnlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"identities": list})
	})

	// svc-chain: ownerOf
	mux.HandleFunc("/api/chain/query/owner-of", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.ChainOwnerRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		key := fmt.Sprintf("%s|%s|%s", strings.ToLower(req.Chain), strings.ToLower(req.Contract), req.TokenID)
		mc.mu.RLock()
		owner := mc.nftOwners[key]
		mc.mu.RUnlock()
		if owner == "" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "token not minted or unknown"})
			return
		}
		_ = json.NewEncoder(w).Encode(pfclient.ChainOwnerResult{
			Chain:    req.Chain,
			Contract: req.Contract,
			TokenID:  req.TokenID,
			Owner:    owner,
			Source:   "mock-rpc",
		})
	})

	// svc-chain: balanceOf
	mux.HandleFunc("/api/chain/query/balance", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.ChainBalanceRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		key := fmt.Sprintf("%s|%s|%s", strings.ToLower(req.Chain), strings.ToLower(req.Contract), strings.ToLower(req.Address))
		mc.mu.RLock()
		bal := mc.tokenBalances[key]
		mc.mu.RUnlock()
		if bal == "" {
			bal = "0"
		}
		_ = json.NewEncoder(w).Encode(pfclient.ChainBalanceResult{
			Chain:    req.Chain,
			Address:  req.Address,
			Contract: req.Contract,
			Balance:  bal,
		})
	})

	// svc-chain: ENS / SNS resolve
	mux.HandleFunc("/api/chain/query/resolve", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.ChainResolveRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mc.mu.RLock()
		addr := mc.ensRecords[strings.ToLower(req.Name)]
		mc.mu.RUnlock()
		if addr == "" {
			_ = json.NewEncoder(w).Encode(pfclient.ChainResolveResult{Name: req.Name, Resolved: false})
			return
		}
		_ = json.NewEncoder(w).Encode(pfclient.ChainResolveResult{
			Name:     req.Name,
			Chain:    req.Chain,
			Address:  addr,
			Resolved: true,
		})
	})

	// svc-billing: two-phase holds (/api/billing/holds, /release, /capture)
	mux.HandleFunc("/api/billing/holds", func(w http.ResponseWriter, r *http.Request) {
		mc.mu.Lock()
		defer mc.mu.Unlock()
		if !mc.holdsEnabled {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "holds_disabled"})
			return
		}
		var req pfclient.BillingCreateHoldRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		cur := mc.walletCredits[req.TenantID]
		if cur < req.Amount {
			w.WriteHeader(http.StatusPaymentRequired)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "insufficient credits"})
			return
		}
		mc.nextHoldSeq++
		holdNo := fmt.Sprintf("hld_%d", mc.nextHoldSeq)
		mc.walletCredits[req.TenantID] = cur - req.Amount
		mc.heldCredits[req.TenantID] += req.Amount
		h := &pfclient.BillingHold{
			ID:              mc.nextHoldSeq,
			HoldNo:          holdNo,
			TenantID:        req.TenantID,
			IdempotencyKey:  req.IdempotencyKey,
			Amount:          req.Amount,
			RemainingAmount: req.Amount,
			Status:          "held",
			TargetTenantID:  req.TargetTenantID,
			Reason:          req.Reason,
		}
		mc.holds[holdNo] = h
		_ = json.NewEncoder(w).Encode(pfclient.BillingHoldResult{
			OK:          true,
			Balance:     mc.walletCredits[req.TenantID],
			HeldBalance: mc.heldCredits[req.TenantID],
			Hold:        *h,
		})
	})

	mux.HandleFunc("/api/billing/holds/", func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimPrefix(r.URL.Path, "/api/billing/holds/")
		parts := strings.Split(trimmed, "/")
		if len(parts) != 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		holdNo, action := parts[0], parts[1]
		mc.mu.Lock()
		defer mc.mu.Unlock()
		h, ok := mc.holds[holdNo]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "hold not found"})
			return
		}
		switch action {
		case "release":
			if h.Status == "held" {
				mc.heldCredits[h.TenantID] -= h.RemainingAmount
				mc.walletCredits[h.TenantID] += h.RemainingAmount
				h.ReleasedAmount = h.RemainingAmount
				h.RemainingAmount = 0
				h.Status = "released"
			}
		case "capture":
			var req pfclient.BillingCaptureHoldRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if h.Status == "held" {
				mc.heldCredits[h.TenantID] -= h.RemainingAmount
				target := h.TargetTenantID
				if target == 0 && req.TargetTenantID > 0 {
					target = req.TargetTenantID
				}
				if target > 0 {
					mc.walletCredits[target] += h.RemainingAmount
				}
				h.CapturedAmount = h.RemainingAmount
				h.RemainingAmount = 0
				h.Status = "captured"
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(pfclient.BillingHoldResult{
			OK:          true,
			Balance:     mc.walletCredits[h.TenantID],
			HeldBalance: mc.heldCredits[h.TenantID],
			Hold:        *h,
		})
	})

	// svc-billing: charge
	mux.HandleFunc("/api/billing/charge", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.LedgerMutationRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mc.mu.Lock()
		defer mc.mu.Unlock()
		cur := mc.walletCredits[req.TenantID]
		if cur < req.Amount {
			w.WriteHeader(http.StatusPaymentRequired)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "insufficient credits"})
			return
		}
		mc.walletCredits[req.TenantID] = cur - req.Amount
		mc.chargeHistory = append(mc.chargeHistory, req)
		_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
			OK:       true,
			TenantID: req.TenantID,
			Balance:  mc.walletCredits[req.TenantID],
			EntryID:  int64(len(mc.chargeHistory)),
		})
	})

	// svc-billing: topup
	mux.HandleFunc("/api/billing/topup", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.LedgerMutationRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mc.mu.Lock()
		defer mc.mu.Unlock()
		mc.walletCredits[req.TenantID] += req.Amount
		mc.topupHistory = append(mc.topupHistory, req)
		_ = json.NewEncoder(w).Encode(pfclient.LedgerMutationResult{
			OK:       true,
			TenantID: req.TenantID,
			Balance:  mc.walletCredits[req.TenantID],
			EntryID:  int64(len(mc.topupHistory)),
		})
	})

	// svc-file: presign upload & download + S3 object storage
	mux.HandleFunc("/api/file/upload-url", func(w http.ResponseWriter, r *http.Request) {
		mc.mu.Lock()
		if mc.fileOffline {
			mc.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "svc-file offline"})
			return
		}
		mc.nextFileID++
		fid := mc.nextFileID
		mc.mu.Unlock()
		_ = json.NewEncoder(w).Encode(pfclient.FileUploadTicket{
			FileID:    fid,
			UploadURL: fmt.Sprintf("%s/mock-s3/%d", mc.server.URL, fid),
			ExpiresIn: 600,
		})
	})

	mux.HandleFunc("/api/file/", func(w http.ResponseWriter, r *http.Request) {
		trimmed := strings.TrimPrefix(r.URL.Path, "/api/file/")
		idStr := strings.TrimSuffix(trimmed, "/download-url")
		fid, _ := strconv.ParseInt(idStr, 10, 64)
		mc.mu.RLock()
		blob, exists := mc.s3Objects[fid]
		mc.mu.RUnlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "file not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(pfclient.FileDownloadTicket{
			DownloadURL: fmt.Sprintf("%s/mock-s3/%d", mc.server.URL, fid),
			ExpiresIn:   600,
			File: pfclient.FileMeta{
				ID:       fid,
				Filename: fmt.Sprintf("nftmail-%d.json", fid),
				Mime:     "application/json",
				Size:     int64(len(blob)),
			},
		})
	})

	mux.HandleFunc("/mock-s3/", func(w http.ResponseWriter, r *http.Request) {
		idStr := strings.TrimPrefix(r.URL.Path, "/mock-s3/")
		fid, _ := strconv.ParseInt(idStr, 10, 64)
		switch r.Method {
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			mc.mu.Lock()
			mc.s3Objects[fid] = raw
			mc.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mc.mu.RLock()
			raw, ok := mc.s3Objects[fid]
			mc.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		}
	})

	// svc-realtime: publish
	mux.HandleFunc("/api/realtime/publish", func(w http.ResponseWriter, r *http.Request) {
		var req pfclient.RealtimePushRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mc.mu.Lock()
		mc.realtimeEvents = append(mc.realtimeEvents, req)
		mc.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	// svc-audit: events
	mux.HandleFunc("/api/audit/events", func(w http.ResponseWriter, r *http.Request) {
		var ev pfclient.AuditEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mc.mu.Lock()
		mc.auditEvents = append(mc.auditEvents, ev)
		mc.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mc.server = httptest.NewServer(mux)
	t.Cleanup(mc.server.Close)
	return mc
}

func (mc *mockCluster) setNFTOwner(chain, contract, tokenID, owner string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	key := fmt.Sprintf("%s|%s|%s", strings.ToLower(chain), strings.ToLower(contract), tokenID)
	mc.nftOwners[key] = owner
}

func (mc *mockCluster) setTokenBalance(chain, contract, wallet, balance string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	key := fmt.Sprintf("%s|%s|%s", strings.ToLower(chain), strings.ToLower(contract), strings.ToLower(wallet))
	mc.tokenBalances[key] = balance
}

func (mc *mockCluster) setENS(name, address string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.ensRecords[strings.ToLower(name)] = address
}

func (mc *mockCluster) addSSOIdentity(userID int, provider, externalID string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.ssoIdentities[userID] = append(mc.ssoIdentities[userID], pfclient.ExternalIdentity{
		UserID:     userID,
		Provider:   provider,
		ExternalID: externalID,
	})
}

func (mc *mockCluster) setCredits(tenantID int, credits int64) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.walletCredits[tenantID] = credits
}

func (mc *mockCluster) getCredits(tenantID int) int64 {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.walletCredits[tenantID]
}

type testEnv struct {
	db     *gorm.DB
	router *gin.Engine
	mock   *mockCluster
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory: %v", err)
	}
	if err := initNFTMailDB(db); err != nil {
		t.Fatalf("migrate sqlite schema: %v", err)
	}
	mc := newMockCluster(t)
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mc.server.URL,
		StaticToken: "test-service-token",
	})
	return &testEnv{
		db:     db,
		router: newRouter(db, pfc),
		mock:   mc,
	}
}

func doReq(t *testing.T, r http.Handler, method, path, token string, body any) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	rawStr := w.Body.String()
	var parsed map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &parsed)
	return w.Code, parsed, rawStr
}

// 1) Contract Trio (401 missing/tampered JWT, 200 valid JWT, 200 public key lookup) + Console render
func TestContractTrioAndPublicLookup(t *testing.T) {
	t.Parallel()
	env := setupTestEnv(t)

	if code, _, _ := doReq(t, env.router, http.MethodGet, "/healthz", "", nil); code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", code)
	}

	if code, _, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/me", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("missing JWT must return 401, got %d", code)
	}

	adminTok := mintAccessToken(t, 1, "admin", "admin", 1)
	code, body, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/me", adminTok, nil)
	if code != http.StatusOK || body["username"] != "admin" || body["service"] != "svc-nftmail" {
		t.Fatalf("valid JWT failed: code=%d body=%v", code, body)
	}

	tampered := adminTok[:len(adminTok)-3] + "xyz"
	if code, _, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/me", tampered, nil); code != http.StatusUnauthorized {
		t.Fatalf("tampered JWT must return 401, got %d", code)
	}

	// Public key lookup without JWT
	pubCode, pubBody, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/public/keys/0x71C7656EC7ab88b098defB751B7401B5f6d8976F", "", nil)
	if pubCode != http.StatusOK {
		t.Fatalf("public key lookup expected 200, got %d (%v)", pubCode, pubBody)
	}
	if pubBody["canonicalHandle"] != "0x71c7656ec7ab88b098defb751b7401b5f6d8976f" {
		t.Fatalf("unexpected canonicalHandle: %v", pubBody)
	}

	// Console SPA HTML render
	conCode, _, conHTML := doReq(t, env.router, http.MethodGet, "/api/nftmail/console", adminTok, nil)
	if conCode != http.StatusOK || !strings.Contains(conHTML, "Console/Index") {
		t.Fatalf("expected embedded Inertia console HTML 200, got code=%d", conCode)
	}
}

// 2) Dynamic NFT Ownership Transfer Test + E2EE Decryption + EIP-191 Signature Verification
func TestDynamicNFTOwnershipTransferAndE2EE(t *testing.T) {
	t.Parallel()
	env := setupTestEnv(t)

	adminTok := mintAccessToken(t, 1, "admin", "admin", 1)
	aliceTok := mintAccessToken(t, 101, "alice", "member", 1)
	bobTok := mintAccessToken(t, 102, "bob", "member", 1)
	senderTok := mintAccessToken(t, 103, "sender", "member", 1)

	const (
		baycContract = "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
		aliceWallet  = "0x1111111111111111111111111111111111111111"
		bobWallet    = "0x2222222222222222222222222222222222222222"
		senderPriv   = "0x4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"
	)

	// Register "bayc" NFT collection short slug
	colCode, colResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/collections", adminTok, map[string]any{
		"slug":            "bayc",
		"name":            "Bored Ape Yacht Club",
		"chain":           "ethereum",
		"contractAddress": baycContract,
		"tokenStandard":   "erc721",
	})
	if colCode != http.StatusCreated {
		t.Fatalf("register bayc collection failed: %d %v", colCode, colResp)
	}

	// Generate non-custodial P-256 keypairs:
	// assetVaultPub/Priv represents the portable BAYC #8888 vault keypair; bobPersonalPub/Priv is Bob's default keypair.
	assetVaultPub, assetVaultPriv, err := GenerateP256KeyPair()
	if err != nil {
		t.Fatalf("generate vault keypair: %v", err)
	}
	bobPersonalPub, bobPersonalPriv, err := GenerateP256KeyPair()
	if err != nil {
		t.Fatalf("generate bob keypair: %v", err)
	}

	// Bind Alice's wallet (0xAlice) & Bob's wallet (0xBob) via platform/auth SSO bridge & Sender's EVM wallet via EIP-191 signature
	env.mock.addSSOIdentity(101, "web3_evm", aliceWallet)
	env.mock.addSSOIdentity(102, "web3_evm", bobWallet)
	if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", aliceTok, map[string]any{
		"walletAddress": aliceWallet,
		"chainFamily":   "evm",
		"encPublicKey":  assetVaultPub,
	}); code != http.StatusCreated {
		t.Fatalf("bind alice identity failed: %d %v", code, resp)
	}
	if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", bobTok, map[string]any{
		"walletAddress": bobWallet,
		"chainFamily":   "evm",
		"encPublicKey":  bobPersonalPub,
	}); code != http.StatusCreated {
		t.Fatalf("bind bob identity failed: %d %v", code, resp)
	}

	senderBindSig, senderWallet, err := signEVMPersonalMessage(senderPriv, []byte("bind-sender-wallet"))
	if err != nil {
		t.Fatalf("derive sender wallet: %v", err)
	}
	if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", senderTok, map[string]any{
		"walletAddress": senderWallet,
		"chainFamily":   "evm",
		"signedMessage": "bind-sender-wallet",
		"signature":     senderBindSig,
	}); code != http.StatusCreated {
		t.Fatalf("bind sender identity failed: %d %v", code, resp)
	}

	// At T1: mock svc-chain ownerOf(8888) = 0xAlice
	env.mock.setNFTOwner("ethereum", baycContract, "8888", aliceWallet)

	// Lookup public key for bayc-8888@nftmail.local -> resolves live to 0xAlice's registered P-256 public key
	pkCode, pkBody, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/public/keys/bayc-8888@nftmail.local", "", nil)
	if pkCode != http.StatusOK || pkBody["encPublicKey"] != assetVaultPub || pkBody["resolvedWallet"] != aliceWallet {
		t.Fatalf("expected live key lookup for bayc-8888 to return Alice's key, got code=%d body=%v", pkCode, pkBody)
	}

	// Sender encrypts E2EE payload locally and attaches cryptographic EIP-191 wallet signature
	secretPlaintext := "BAYC #8888 Exclusive Club Coordinates: Vault-7788-ZETA"
	sealed, err := SealEnvelopeForPublicKey(assetVaultPub, []byte(secretPlaintext), nil)
	if err != nil {
		t.Fatalf("seal e2ee envelope: %v", err)
	}
	signedPayload := "NFTMail Offer Signed by Sender"
	sigHex, _, err := signEVMPersonalMessage(senderPriv, []byte(signedPayload))
	if err != nil {
		t.Fatalf("sign sender payload: %v", err)
	}

	sendCode, sendResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", senderTok, map[string]any{
		"fromWallet":      senderWallet,
		"to":              "bayc-8888@nftmail.local",
		"subject":         "Welcome Holder of Ape #8888",
		"encryptionMode":  "e2ee_p256_aesgcm",
		"ephemeralPubKey": sealed.EphemeralPubKey,
		"ivHex":           sealed.IVHex,
		"ciphertext":      sealed.Ciphertext,
		"senderSignature": sigHex,
		"signedPayload":   signedPayload,
	})
	if sendCode != http.StatusCreated {
		t.Fatalf("send E2EE NFT mail failed: %d %v", sendCode, sendResp)
	}
	sentMsgMap := sendResp["message"].(map[string]any)
	msgID := int64(sentMsgMap["id"].(float64))

	// Also send a personal-locked message while Alice holds #8888 (to verify strict_post_transfer hides it from Bob!)
	lockedEnv, _ := SealEnvelopeForPublicKey(assetVaultPub, []byte("Alice Personal Tax Note"), nil)
	if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", senderTok, map[string]any{
		"fromWallet":      senderWallet,
		"to":              "bayc#8888",
		"subject":         "Personal Locked Note for Alice",
		"encryptionMode":  "e2ee_p256_aesgcm",
		"ephemeralPubKey": lockedEnv.EphemeralPubKey,
		"ivHex":           lockedEnv.IVHex,
		"ciphertext":      lockedEnv.Ciphertext,
		"personalLocked":  true,
	}); code != http.StatusCreated {
		t.Fatalf("send personal-locked mail failed: %d %v", code, resp)
	}

	// Verify svc-realtime push was emitted
	env.mock.mu.RLock()
	rtCount := len(env.mock.realtimeEvents)
	env.mock.mu.RUnlock()
	if rtCount < 2 {
		t.Fatalf("expected svc-realtime nftmail.received events, got %d", rtCount)
	}

	// T1 Verification: Alice owns bayc#8888 -> Alice gets 200 on list & read; Bob gets 403!
	aListCode, aListBody, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=bayc-8888", aliceTok, nil)
	if aListCode != http.StatusOK {
		t.Fatalf("Alice list bayc-8888 expected 200, got %d (%v)", aListCode, aListBody)
	}
	aMsgs := aListBody["messages"].([]any)
	if len(aMsgs) != 2 {
		t.Fatalf("Alice expected 2 messages at T1, got %d", len(aMsgs))
	}

	aReadCode, aReadBody, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msgID), aliceTok, nil)
	if aReadCode != http.StatusOK {
		t.Fatalf("Alice read bayc-8888 msg expected 200, got %d (%v)", aReadCode, aReadBody)
	}

	if bListCode, _, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=bayc-8888", bobTok, nil); bListCode != http.StatusForbidden {
		t.Fatalf("Bob must get 403 before NFT transfer, got %d", bListCode)
	}
	if bReadCode, _, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msgID), bobTok, nil); bReadCode != http.StatusForbidden {
		t.Fatalf("Bob read must get 403 before NFT transfer, got %d", bReadCode)
	}

	// ── T2: Flip on-chain ownerOf(8888) = 0xBob (Simulating NFT Sale!) ──
	env.mock.setNFTOwner("ethereum", baycContract, "8888", bobWallet)

	// Alice IMMEDIATELY loses access (403 on both list and single message read!)
	if code, _, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=bayc-8888", aliceTok, nil); code != http.StatusForbidden {
		t.Fatalf("Alice must immediately lose list access (403) after NFT transfer, got %d", code)
	}
	if code, _, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msgID), aliceTok, nil); code != http.StatusForbidden {
		t.Fatalf("Alice must immediately lose message read access (403) after NFT transfer, got %d", code)
	}

	// Bob IMMEDIATELY gains access (200) to asset-bound threads while Alice's personalLocked message is filtered out!
	bListCode2, bListBody2, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=bayc-8888", bobTok, nil)
	if bListCode2 != http.StatusOK {
		t.Fatalf("Bob must immediately gain list access (200) after NFT transfer, got %d (%v)", bListCode2, bListBody2)
	}
	bMsgs := bListBody2["messages"].([]any)
	if len(bMsgs) != 1 {
		t.Fatalf("Bob expected 1 asset-bound message (personal-locked filtered), got %d", len(bMsgs))
	}

	bReadCode2, bReadBody2, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msgID), bobTok, nil)
	if bReadCode2 != http.StatusOK {
		t.Fatalf("Bob must immediately read message %d (200), got %d (%v)", msgID, bReadCode2, bReadBody2)
	}
	msgObj := bReadBody2["message"].(map[string]any)
	decryptedBytes, err := OpenEnvelopeWithPrivateKey(assetVaultPriv, SealedEnvelope{
		EncryptionMode:  msgObj["encryptionMode"].(string),
		EphemeralPubKey: msgObj["ephemeralPubKey"].(string),
		IVHex:           msgObj["ivHex"].(string),
		Ciphertext:      msgObj["ciphertext"].(string),
	})
	if err != nil {
		t.Fatalf("decrypt E2EE ciphertext failed: %v", err)
	}
	if string(decryptedBytes) != secretPlaintext {
		t.Fatalf("decrypted plaintext mismatch: got %q, want %q", string(decryptedBytes), secretPlaintext)
	}

	// Verify public key lookup for bayc-8888 now dynamically returns Bob's personal P-256 public key!
	pkCode2, pkBody2, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/public/keys/bayc-8888@nftmail.local", "", nil)
	if pkCode2 != http.StatusOK || pkBody2["encPublicKey"] != bobPersonalPub || pkBody2["resolvedWallet"] != bobWallet {
		t.Fatalf("expected post-transfer public key lookup to return Bob's key, got code=%d body=%v", pkCode2, pkBody2)
	}

	postSalePlain := "Congrats Bob on acquiring BAYC #8888!"
	postSaleEnv, err := SealEnvelopeForPublicKey(pkBody2["encPublicKey"].(string), []byte(postSalePlain), nil)
	if err != nil {
		t.Fatalf("seal post-sale envelope: %v", err)
	}
	sendCode2, sendResp2, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", senderTok, map[string]any{
		"fromWallet":      senderWallet,
		"to":              "ethereum:" + baycContract + ":8888",
		"subject":         "Welcome New Owner Bob",
		"encryptionMode":  "e2ee_p256_aesgcm",
		"ephemeralPubKey": postSaleEnv.EphemeralPubKey,
		"ivHex":           postSaleEnv.IVHex,
		"ciphertext":      postSaleEnv.Ciphertext,
	})
	if sendCode2 != http.StatusCreated {
		t.Fatalf("send post-sale mail failed: %d %v", sendCode2, sendResp2)
	}
	msg2ID := int64(sendResp2["message"].(map[string]any)["id"].(float64))
	_, bRead2, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msg2ID), bobTok, nil)
	m2 := bRead2["message"].(map[string]any)
	dec2, err := OpenEnvelopeWithPrivateKey(bobPersonalPriv, SealedEnvelope{
		EphemeralPubKey: m2["ephemeralPubKey"].(string),
		IVHex:           m2["ivHex"].(string),
		Ciphertext:      m2["ciphertext"].(string),
	})
	if err != nil || string(dec2) != postSalePlain {
		t.Fatalf("Bob personal key decrypt failed: err=%v plain=%q", err, string(dec2))
	}
}

// 3) Token-Gated Bypass vs Stranger Postage Stake (402 / Escrow / Refund-on-Accept / Slash-on-Spam)
func TestTokenGatedAndPostageEscrowLifecycle(t *testing.T) {
	t.Parallel()
	env := setupTestEnv(t)

	recipientTok := mintAccessToken(t, 201, "whale", "member", 1)
	vipSenderTok := mintAccessToken(t, 202, "vip_friend", "member", 2)
	brokeStrangerTok := mintAccessToken(t, 203, "broke_stranger", "member", 3)
	fundedStrangerTok := mintAccessToken(t, 204, "funded_stranger", "member", 4)

	const (
		recipientWallet = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		vipWallet       = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		brokeWallet     = "0xcccccccccccccccccccccccccccccccccccccccc"
		strangerWallet  = "0xdddddddddddddddddddddddddddddddddddddddd"
		gateTokenAddr   = "0x9999999999999999999999999999999999999999"
	)

	recPub, _, _ := GenerateP256KeyPair()
	env.mock.addSSOIdentity(201, "web3_evm", recipientWallet)
	env.mock.addSSOIdentity(202, "web3_evm", vipWallet)
	env.mock.addSSOIdentity(203, "web3_evm", brokeWallet)
	env.mock.addSSOIdentity(204, "web3_evm", strangerWallet)
	for _, item := range []struct {
		tok    string
		wallet string
		pub    string
	}{
		{recipientTok, recipientWallet, recPub},
		{vipSenderTok, vipWallet, ""},
		{brokeStrangerTok, brokeWallet, ""},
		{fundedStrangerTok, strangerWallet, ""},
	} {
		if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", item.tok, map[string]any{
			"walletAddress": item.wallet,
			"chainFamily":   "evm",
			"encPublicKey":  item.pub,
		}); code != http.StatusCreated {
			t.Fatalf("bind identity %s failed: %d %v", item.wallet, code, resp)
		}
	}

	// Recipient configures Token-Gate (balance >= 1 on gateTokenAddr) + Stranger Postage = 50 credits
	polCode, polResp, _ := doReq(t, env.router, http.MethodPut, "/api/nftmail/policies", recipientTok, map[string]any{
		"targetHandle":           recipientWallet,
		"gateChain":              "ethereum",
		"gateContract":           gateTokenAddr,
		"gateTokenStandard":      "erc721",
		"gateMinBalance":         "1",
		"strangerPostageCredits": 50,
		"strictPostTransfer":     true,
	})
	if polCode != http.StatusCreated {
		t.Fatalf("configure policy failed: %d %v", polCode, polResp)
	}

	// Configure on-chain balances & svc-billing tenant credit balances
	env.mock.setTokenBalance("ethereum", gateTokenAddr, vipWallet, "3")
	env.mock.setTokenBalance("ethereum", gateTokenAddr, brokeWallet, "0")
	env.mock.setTokenBalance("ethereum", gateTokenAddr, strangerWallet, "0")
	env.mock.setCredits(3, 15)  // broke stranger: 15 < 50 required
	env.mock.setCredits(4, 200) // funded stranger: 200 credits

	makeEncryptedBody := func(text string) map[string]any {
		sealed, err := SealEnvelopeForPublicKey(recPub, []byte(text), nil)
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		return map[string]any{
			"to":              recipientWallet,
			"subject":         text,
			"encryptionMode":  "e2ee_p256_aesgcm",
			"ephemeralPubKey": sealed.EphemeralPubKey,
			"ivHex":           sealed.IVHex,
			"ciphertext":      sealed.Ciphertext,
		}
	}

	// Case A: VIP holder (balanceOf == 3 >= 1) bypasses postage for FREE -> inbox / none
	vipCode, vipResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", vipSenderTok, makeEncryptedBody("Hello fellow club member!"))
	if vipCode != http.StatusCreated {
		t.Fatalf("VIP send expected 201, got %d %v", vipCode, vipResp)
	}
	vipMsg := vipResp["message"].(map[string]any)
	if vipMsg["folder"] != "inbox" || vipMsg["postageStatus"] != "none" || vipMsg["gatePassed"] != true {
		t.Fatalf("unexpected VIP delivery status: %v", vipMsg)
	}
	if len(env.mock.chargeHistory) != 0 {
		t.Fatalf("VIP holder must not trigger BillingCharge, got %d calls", len(env.mock.chargeHistory))
	}

	// Case B: Underfunded stranger (balanceOf == 0, credits 15 < 50) -> 402 Payment Required
	brokeCode, brokeResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", brokeStrangerTok, makeEncryptedBody("Unsolicited pitch"))
	if brokeCode != http.StatusPaymentRequired || brokeResp["error"] != "postage_required" {
		t.Fatalf("underfunded stranger expected 402 postage_required, got %d %v", brokeCode, brokeResp)
	}

	// Case C: Funded stranger sends legitimate cold outreach #1 -> BillingCharge(50), folder="staked", postage_status="escrowed"
	s1Code, s1Resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", fundedStrangerTok, makeEncryptedBody("Partnership Proposal #1"))
	if s1Code != http.StatusCreated {
		t.Fatalf("funded stranger send #1 failed: %d %v", s1Code, s1Resp)
	}
	s1Msg := s1Resp["message"].(map[string]any)
	s1ID := int64(s1Msg["id"].(float64))
	s1UID := s1Msg["messageUid"].(string)
	if s1Msg["folder"] != "staked" || s1Msg["postageStatus"] != "escrowed" || int64(s1Msg["postageCredits"].(float64)) != 50 {
		t.Fatalf("expected staked/escrowed 50 credits, got %v", s1Msg)
	}
	if got := env.mock.getCredits(4); got != 150 {
		t.Fatalf("expected stranger tenant credits 150 after 50 escrow, got %d", got)
	}
	if env.mock.chargeHistory[0].IdempotencyKey != "nftmail-postage-"+s1UID {
		t.Fatalf("unexpected charge idempotency key: %s", env.mock.chargeHistory[0].IdempotencyKey)
	}

	// Recipient accepts cold outreach #1 -> BillingTopup(50) refund, folder="inbox", postage_status="refunded"
	accCode, accResp, _ := doReq(t, env.router, http.MethodPost, fmt.Sprintf("/api/nftmail/messages/%d/accept", s1ID), recipientTok, nil)
	if accCode != http.StatusOK {
		t.Fatalf("accept message failed: %d %v", accCode, accResp)
	}
	accMsg := accResp["message"].(map[string]any)
	if accMsg["folder"] != "inbox" || accMsg["postageStatus"] != "refunded" {
		t.Fatalf("expected inbox/refunded after accept, got %v", accMsg)
	}
	if got := env.mock.getCredits(4); got != 200 {
		t.Fatalf("expected stranger tenant credits refunded back to 200, got %d", got)
	}
	if len(env.mock.topupHistory) != 1 || env.mock.topupHistory[0].IdempotencyKey != "nftmail-refund-"+s1UID {
		t.Fatalf("expected BillingTopup with idempotency key nftmail-refund-%s, got %+v", s1UID, env.mock.topupHistory)
	}

	// Case D: Funded stranger sends spam mail #2 -> BillingCharge(50), then recipient marks /spam -> postage_status="slashed"
	s2Code, s2Resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", fundedStrangerTok, makeEncryptedBody("Phishing Airdrop Spam #2"))
	if s2Code != http.StatusCreated {
		t.Fatalf("stranger send #2 failed: %d %v", s2Code, s2Resp)
	}
	s2ID := int64(s2Resp["message"].(map[string]any)["id"].(float64))
	if got := env.mock.getCredits(4); got != 150 {
		t.Fatalf("expected stranger credits 150 after second stake, got %d", got)
	}

	spamCode, spamResp, _ := doReq(t, env.router, http.MethodPost, fmt.Sprintf("/api/nftmail/messages/%d/spam", s2ID), recipientTok, nil)
	if spamCode != http.StatusOK {
		t.Fatalf("mark spam failed: %d %v", spamCode, spamResp)
	}
	spamMsg := spamResp["message"].(map[string]any)
	if spamMsg["folder"] != "spam" || spamMsg["postageStatus"] != "slashed" {
		t.Fatalf("expected spam/slashed, got %v", spamMsg)
	}
	if got := env.mock.getCredits(4); got != 150 {
		t.Fatalf("slashed spam must NOT refund sender credits, got %d", got)
	}
}

// 4) ENS Name Routing, Solana Ed25519 Signature Binding & >4KB svc-file S3 Offload + Offline Fallback
func TestENSResolutionSolanaSigAndS3Offload(t *testing.T) {
	t.Parallel()
	env := setupTestEnv(t)

	vitalikTok := mintAccessToken(t, 301, "vitalik", "member", 1)
	solSenderTok := mintAccessToken(t, 302, "sol_user", "member", 1)

	const vitalikAddr = "0xd8da6bf26964af9d7eed9e03e53415d37aa96045"
	env.mock.setENS("vitalik.eth", vitalikAddr)
	env.mock.addSSOIdentity(301, "siwe", vitalikAddr)

	vitPub, vitPriv, err := GenerateP256KeyPair()
	if err != nil {
		t.Fatalf("generate vitalik keypair: %v", err)
	}
	if code, resp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", vitalikTok, map[string]any{
		"walletAddress": vitalikAddr,
		"chainFamily":   "evm",
		"ensName":       "vitalik.eth",
		"encPublicKey":  vitPub,
	}); code != http.StatusCreated {
		t.Fatalf("bind vitalik identity failed: %d %v", code, resp)
	}

	// Solana Ed25519 non-custodial challenge-response wallet binding
	solPubBytes, solPrivBytes, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	solAddrB58 := encodeBase58(solPubBytes)

	chCode, chBody, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities/challenge", solSenderTok, map[string]any{
		"walletAddress": solAddrB58,
		"chainFamily":   "solana",
	})
	if chCode != http.StatusOK {
		t.Fatalf("solana challenge failed: %d %v", chCode, chBody)
	}
	chMsg := chBody["message"].(string)
	solBindSig := ed25519.Sign(solPrivBytes, []byte(chMsg))

	bindCode, bindBody, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", solSenderTok, map[string]any{
		"walletAddress": solAddrB58,
		"chainFamily":   "solana",
		"nonce":         chBody["nonce"],
		"signature":     "0x" + hex.EncodeToString(solBindSig),
	})
	if bindCode != http.StatusCreated || bindBody["identity"].(map[string]any)["verifiedVia"] != "signature" {
		t.Fatalf("solana signature bind failed: %d %v", bindCode, bindBody)
	}

	// Send > 4 KB E2EE payload to vitalik.eth@nftmail.local with Solana Ed25519 signature -> offloads to svc-file!
	largePlaintext := strings.Repeat("Zero-Knowledge Cross-Chain Research Paper Paragraph. ", 120) // > 6 KB
	largeEnv, err := SealEnvelopeForPublicKey(vitPub, []byte(largePlaintext), nil)
	if err != nil {
		t.Fatalf("seal large envelope: %v", err)
	}
	mailSignPayload := "Solana Signed Large Mail to vitalik.eth"
	mailSigHex := "0x" + hex.EncodeToString(ed25519.Sign(solPrivBytes, []byte(mailSignPayload)))

	sendCode, sendResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", solSenderTok, map[string]any{
		"fromWallet":      solAddrB58,
		"to":              "vitalik.eth@nftmail.local",
		"subject":         "6KB Encrypted Research Manuscript",
		"encryptionMode":  "e2ee_p256_aesgcm",
		"ephemeralPubKey": largeEnv.EphemeralPubKey,
		"ivHex":           largeEnv.IVHex,
		"ciphertext":      largeEnv.Ciphertext,
		"senderSignature": mailSigHex,
		"signedPayload":   mailSignPayload,
	})
	if sendCode != http.StatusCreated {
		t.Fatalf("send large ENS mail failed: %d %v", sendCode, sendResp)
	}
	createdMsg := sendResp["message"].(map[string]any)
	msgID := int64(createdMsg["id"].(float64))
	bodyFileID := int64(createdMsg["bodyFileId"].(float64))
	if bodyFileID <= 0 || createdMsg["ciphertext"] != "" {
		t.Fatalf("expected >4KB ciphertext to be offloaded to svc-file (bodyFileId > 0 and inline empty), got %v", createdMsg)
	}

	// Vitalik reads message -> transparently downloads ciphertext from svc-file and decrypts to exact 6 KB plaintext!
	rCode, rBody, _ := doReq(t, env.router, http.MethodGet, fmt.Sprintf("/api/nftmail/messages/%d", msgID), vitalikTok, nil)
	if rCode != http.StatusOK {
		t.Fatalf("vitalik read offloaded mail failed: %d %v", rCode, rBody)
	}
	hydrated := rBody["message"].(map[string]any)
	decLarge, err := OpenEnvelopeWithPrivateKey(vitPriv, SealedEnvelope{
		EphemeralPubKey: hydrated["ephemeralPubKey"].(string),
		IVHex:           hydrated["ivHex"].(string),
		Ciphertext:      hydrated["ciphertext"].(string),
	})
	if err != nil || string(decLarge) != largePlaintext {
		t.Fatalf("decrypt S3-hydrated ciphertext failed: err=%v len=%d", err, len(decLarge))
	}

	// Verify graceful inline fallback when svc-file is offline
	env.mock.mu.Lock()
	env.mock.fileOffline = true
	env.mock.mu.Unlock()

	fbCode, fbResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", solSenderTok, map[string]any{
		"fromWallet":      solAddrB58,
		"to":              "vitalik.eth",
		"subject":         "Fallback Inline Large Mail",
		"encryptionMode":  "e2ee_p256_aesgcm",
		"ephemeralPubKey": largeEnv.EphemeralPubKey,
		"ivHex":           largeEnv.IVHex,
		"ciphertext":      largeEnv.Ciphertext,
	})
	if fbCode != http.StatusCreated {
		t.Fatalf("inline fallback send failed: %d %v", fbCode, fbResp)
	}
	fbMsg := fbResp["message"].(map[string]any)
	if fbMsg["ciphertext"] == "" {
		t.Fatalf("expected inline ciphertext fallback when svc-file is offline, got empty")
	}
}

// 5) P0 Mandatory Wallet Signature / SSO Bridge, Two-Phase Holds Lifecycle & Tenant Override Guard
func TestMandatoryWalletSignatureSSOBridgeAndTwoPhaseHolds(t *testing.T) {
	t.Parallel()
	env := setupTestEnv(t)

	attackerTok := mintAccessToken(t, 401, "attacker", "member", 1)
	ssoUserTok := mintAccessToken(t, 402, "sso_holder", "member", 1)
	strangerTok := mintAccessToken(t, 403, "hold_stranger", "member", 2)
	tenantAdminTok := mintAccessToken(t, 404, "t1_admin", "admin", 1)
	superAdminTok := mintAccessToken(t, 1, "root_admin", "admin", 0)

	const (
		victimWallet   = "0x7777777777777777777777777777777777777777"
		ssoWallet      = "0x8888888888888888888888888888888888888888"
		nftContract    = "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
		strangerPriv   = "0x4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"
	)

	// 1. Unsigned arbitrary wallet claim MUST fail with 401 wallet_signature_required
	unauthCode, unauthBody, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", attackerTok, map[string]any{
		"walletAddress": victimWallet,
		"chainFamily":   "evm",
	})
	if unauthCode != http.StatusUnauthorized || unauthBody["error"] != "wallet_signature_required" {
		t.Fatalf("unsigned claim expected 401 wallet_signature_required, got %d %v", unauthCode, unauthBody)
	}

	// Legacy unverified DB row (verified_via='jwt') MUST NOT grant NFT or wallet access
	if err := env.db.Create(&WalletIdentity{
		TenantID:       1,
		UserID:         401,
		WalletAddress:  victimWallet,
		DisplayAddress: victimWallet,
		ChainFamily:    "evm",
		VerifiedVia:    "jwt",
	}).Error; err != nil {
		t.Fatalf("seed legacy jwt row: %v", err)
	}
	env.mock.setNFTOwner("ethereum", nftContract, "77", victimWallet)
	if code, _, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=ethereum:"+nftContract+":77", attackerTok, nil); code != http.StatusForbidden {
		t.Fatalf("unverified legacy jwt row must NOT grant NFT inbox access, got %d", code)
	}

	// 2. SSO-bound wallet in platform/auth (/auth/identities) works immediately WITHOUT manual POST /identities!
	env.mock.addSSOIdentity(402, "eip155", "eip155:1:"+ssoWallet)
	env.mock.setNFTOwner("ethereum", nftContract, "88", ssoWallet)

	idCode, idBody, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/identities", ssoUserTok, nil)
	if idCode != http.StatusOK {
		t.Fatalf("GET /identities failed: %d %v", idCode, idBody)
	}
	idList, _ := idBody["identities"].([]any)
	if len(idList) != 1 || idList[0].(map[string]any)["verifiedVia"] != "pf_auth_sso" {
		t.Fatalf("expected merged pf_auth_sso identity, got %v", idList)
	}
	if code, body, _ := doReq(t, env.router, http.MethodGet, "/api/nftmail/messages?nft_handle=ethereum:"+nftContract+":88", ssoUserTok, nil); code != http.StatusOK {
		t.Fatalf("SSO wallet owner expected 200 on live NFT inbox, got %d %v", code, body)
	}

	// 3. Two-Phase Billing Holds (CreateHold -> ReleaseHold on accept, CaptureHold on spam)
	env.mock.mu.Lock()
	env.mock.holdsEnabled = true
	env.mock.mu.Unlock()
	env.mock.setCredits(2, 300)

	// SSO holder configures 40-credit stranger postage policy
	if pCode, pBody, _ := doReq(t, env.router, http.MethodPut, "/api/nftmail/policies", ssoUserTok, map[string]any{
		"targetHandle":           ssoWallet,
		"strangerPostageCredits": 40,
	}); pCode != http.StatusCreated {
		t.Fatalf("policy create failed: %d %v", pCode, pBody)
	}

	sigBind, strangerWallet, _ := signEVMPersonalMessage(strangerPriv, []byte("bind-hold-stranger"))
	if bCode, bBody, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/identities", strangerTok, map[string]any{
		"walletAddress": strangerWallet,
		"chainFamily":   "evm",
		"signedMessage": "bind-hold-stranger",
		"signature":     sigBind,
	}); bCode != http.StatusCreated {
		t.Fatalf("bind stranger failed: %d %v", bCode, bBody)
	}

	// Mail #1 -> CreateHold(40), accept -> ReleaseHold(40)
	m1Code, m1Body, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", strangerTok, map[string]any{
		"to":             ssoWallet,
		"subject":        "Two-phase hold legitimate message",
		"encryptionMode": "plaintext",
		"plaintext":      "Hello via two-phase hold",
	})
	if m1Code != http.StatusCreated {
		t.Fatalf("send hold mail #1 failed: %d %v", m1Code, m1Body)
	}
	m1 := m1Body["message"].(map[string]any)
	m1ID := int64(m1["id"].(float64))
	if m1["postageHoldId"] == "" || env.mock.getCredits(2) != 260 {
		t.Fatalf("expected postageHoldId and 260 available credits, got msg=%v credits=%d", m1, env.mock.getCredits(2))
	}
	if aCode, aBody, _ := doReq(t, env.router, http.MethodPost, fmt.Sprintf("/api/nftmail/messages/%d/accept", m1ID), ssoUserTok, nil); aCode != http.StatusOK {
		t.Fatalf("accept hold mail #1 failed: %d %v", aCode, aBody)
	}
	if env.mock.getCredits(2) != 300 {
		t.Fatalf("expected ReleaseHold to restore sender credits to 300, got %d", env.mock.getCredits(2))
	}

	// Mail #2 -> CreateHold(40), spam -> CaptureHold(40) transferring to recipient tenant 1
	m2Code, m2Body, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/messages/send", strangerTok, map[string]any{
		"to":             ssoWallet,
		"subject":        "Two-phase hold spam message",
		"encryptionMode": "plaintext",
		"plaintext":      "Spam via hold",
	})
	if m2Code != http.StatusCreated {
		t.Fatalf("send hold mail #2 failed: %d %v", m2Code, m2Body)
	}
	m2ID := int64(m2Body["message"].(map[string]any)["id"].(float64))
	if sCode, sBody, _ := doReq(t, env.router, http.MethodPost, fmt.Sprintf("/api/nftmail/messages/%d/spam", m2ID), ssoUserTok, nil); sCode != http.StatusOK {
		t.Fatalf("spam hold mail #2 failed: %d %v", sCode, sBody)
	}
	if env.mock.getCredits(2) != 260 || env.mock.getCredits(1) != 40 {
		t.Fatalf("expected CaptureHold to slash sender (260) and credit recipient tenant 1 (40), got t2=%d t1=%d", env.mock.getCredits(2), env.mock.getCredits(1))
	}

	// 4. Tenant Override Guard: Tenant Admin (tenantId=1) cannot create collection in tenantId=2; SuperAdmin (tenantId=0) can!
	tAdminCode, tAdminResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/collections?tenantId=2", tenantAdminTok, map[string]any{
		"tenantId":        2,
		"slug":            "tadmin-col",
		"contractAddress": nftContract,
	})
	if tAdminCode != http.StatusCreated || int(tAdminResp["collection"].(map[string]any)["tenantId"].(float64)) != 1 {
		t.Fatalf("tenant admin must stay confined to tenant 1, got %d %v", tAdminCode, tAdminResp)
	}
	saCode, saResp, _ := doReq(t, env.router, http.MethodPost, "/api/nftmail/collections?tenantId=2", superAdminTok, map[string]any{
		"tenantId":        2,
		"slug":            "superadmin-col",
		"contractAddress": nftContract,
	})
	if saCode != http.StatusCreated || int(saResp["collection"].(map[string]any)["tenantId"].(float64)) != 2 {
		t.Fatalf("superadmin must be able to target tenant 2, got %d %v", saCode, saResp)
	}
}
