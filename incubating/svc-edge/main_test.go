package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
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

func newMockPlatformServer(t *testing.T) (*httptest.Server, *pfclient.Client, *mockPlatformRecorder) {
	t.Helper()
	rec := &mockPlatformRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/realtime/publish", func(w http.ResponseWriter, r *http.Request) {
		var ev pfclient.RealtimePushRequest
		_ = json.NewDecoder(r.Body).Decode(&ev)
		rec.mu.Lock()
		rec.realtimeEvents = append(rec.realtimeEvents, ev)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/audit/events", func(w http.ResponseWriter, r *http.Request) {
		var ev pfclient.AuditEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		rec.mu.Lock()
		rec.auditEvents = append(rec.auditEvents, ev)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  srv.URL,
		StaticToken: "mock-service-token",
		HTTPClient:  &http.Client{Timeout: 2 * time.Second},
	})
	return srv, pfc, rec
}

func openTestEdgeDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "edge_test.db")
	db, err := pform.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	sqlDB, err := db.DB()
	if err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := initEdgeDB(db); err != nil {
		t.Fatalf("initEdgeDB: %v", err)
	}
	return db
}

// 1. Contract Trio & Public Tunnel Auth Guard
func TestContractTrioAndTunnelAuth(t *testing.T) {
	priv := setupTestRSA(t)
	db := openTestEdgeDB(t)
	_, pfc, _ := newMockPlatformServer(t)
	hub := NewEdgeHub(db, pfc)
	t.Cleanup(hub.CloseAll)

	hubSrv := httptest.NewServer(newRouter(db, pfc, hub))
	t.Cleanup(hubSrv.Close)

	// (a) Missing JWT -> 401
	resp1, err := http.Get(hubSrv.URL + "/api/edge/me")
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing JWT expected 401, got %d", resp1.StatusCode)
	}

	// (b) Valid JWT -> 200 + identity match
	adminJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	req2, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/me", nil)
	req2.Header.Set("Authorization", "Bearer "+adminJWT)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var meBody map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&meBody)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || meBody["username"] != "admin" {
		t.Fatalf("valid JWT expected 200 admin, got %d %v", resp2.StatusCode, meBody)
	}

	// (c) Tampered JWT -> 401
	tampered := adminJWT[:len(adminJWT)-3] + "xyz"
	req3, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/me", nil)
	req3.Header.Set("Authorization", "Bearer "+tampered)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered JWT expected 401, got %d", resp3.StatusCode)
	}

	// (d) Invalid edge enrollment token on /api/edge/public/tunnel -> 401 (both HTTP & WebSocket dial)
	wsURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/api/edge/public/tunnel"
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer pf_edge_000000000000000000000000000000000000000000000000")
	wsConn, wsResp, dialErr := dialWebSocket(context.Background(), wsURL, hdr, nil)
	if dialErr == nil || wsConn != nil {
		if wsConn != nil {
			wsConn.Close()
		}
		t.Fatalf("expected invalid edge token WebSocket dial to fail with 401")
	}
	if wsResp == nil || wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 on invalid edge token, got resp=%v err=%v", wsResp, dialErr)
	}
}

// 2. Real End-to-End Hub <-> Edge Agent WebSocket Tunnel, Credential Stripping, Capability Intersection & Concurrent Multiplexing
func TestEndToEndTunnelAndPoolRouting(t *testing.T) {
	priv := setupTestRSA(t)
	db := openTestEdgeDB(t)
	_, pfc, _ := newMockPlatformServer(t)
	hub := NewEdgeHub(db, pfc)
	t.Cleanup(hub.CloseAll)

	hubSrv := httptest.NewServer(newRouter(db, pfc, hub))
	t.Cleanup(hubSrv.Close)

	// Start a mock local Ollama service on 127.0.0.1 that strictly verifies platform credentials were stripped!
	var leakedHeaderMu sync.Mutex
	var leakedHeaders []string
	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, forbidden := range []string{"Authorization", "Cookie", "X-Pf-User-Token", "X-Pf-Edge-Token"} {
			if val := r.Header.Get(forbidden); val != "" {
				leakedHeaderMu.Lock()
				leakedHeaders = append(leakedHeaders, forbidden+"="+val)
				leakedHeaderMu.Unlock()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ollama-Mock", "ready")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "qwen2.5:14b", "owned_by": "campus-lab-4090"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/generate":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":    in["model"],
				"response": fmt.Sprintf("echo:%v", in["prompt"]),
				"done":     true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown mock route"}`))
		}
	}))
	t.Cleanup(mockOllama.Close)

	// Also start a local unapproved service on the agent to verify Hub capability intersection blocks it!
	mockUnapproved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"secret":"should_never_be_reachable"}`))
	}))
	t.Cleanup(mockUnapproved.Close)

	adminJWT := mintAccessJWT(t, priv, 10, "alice_admin", "admin", 1)

	// Step A: Create node lab-4090 via POST /api/edge/nodes (approving ONLY "ollama")
	createBody, _ := json.Marshal(map[string]any{
		"nodeKey":             "lab-4090",
		"name":                "Campus Lab RTX 4090",
		"allowedCapabilities": []string{"ollama"},
	})
	createReq, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+adminJWT)
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Node            EdgeNode          `json:"node"`
		EnrollmentToken string            `json:"enrollmentToken"`
		JoinCommands    map[string]string `json:"joinCommands"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/edge/nodes expected 201, got %d", createResp.StatusCode)
	}
	if !strings.HasPrefix(created.EnrollmentToken, "pf_edge_") || len(created.EnrollmentToken) != len("pf_edge_")+48 {
		t.Fatalf("unexpected enrollmentToken format: %q", created.EnrollmentToken)
	}
	if created.JoinCommands["cli"] == "" || created.JoinCommands["docker"] == "" {
		t.Fatalf("expected non-empty CLI and Docker join commands: %+v", created.JoinCommands)
	}

	// Verify raw token is NEVER stored in DB (only 64-char SHA-256 hex hash)
	var dbRow EdgeNode
	if err := db.Where("node_key = ?", "lab-4090").First(&dbRow).Error; err != nil {
		t.Fatal(err)
	}
	if dbRow.TokenHash == created.EnrollmentToken || len(dbRow.TokenHash) != 64 {
		t.Fatalf("DB must store SHA-256 hash only, got %q", dbRow.TokenHash)
	}

	// Before agent connects, invoking pool must cleanly return 503 edge_capability_offline
	preReq, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", strings.NewReader(`{"method":"GET","path":"/v1/models"}`))
	preReq.Header.Set("Authorization", "Bearer "+adminJWT)
	preReq.Header.Set("Content-Type", "application/json")
	preResp, err := http.DefaultClient.Do(preReq)
	if err != nil {
		t.Fatal(err)
	}
	preBytes, _ := io.ReadAll(preResp.Body)
	preResp.Body.Close()
	if preResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(preBytes), "edge_capability_offline") {
		t.Fatalf("expected 503 edge_capability_offline before agent connect, got %d %s", preResp.StatusCode, string(preBytes))
	}

	// Step B: Start real Go EdgeAgent connecting outbound over WebSocket to Hub
	wsHubURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/api/edge/public/tunnel"
	agent, err := NewEdgeAgent(EdgeAgentConfig{
		HubURL:       wsHubURL,
		Token:        created.EnrollmentToken,
		AgentVersion: "0.1.0-test",
		ExposeSpecs: []string{
			"ollama=" + mockOllama.URL,
			"shadow-admin=" + mockUnapproved.URL, // Not in Hub allowedCapabilities!
		},
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 300 * time.Millisecond,
		Logger:     log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewEdgeAgent: %v", err)
	}

	agentCtx, stopAgent := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx)
	}()
	t.Cleanup(func() {
		stopAgent()
		<-agentDone
	})

	select {
	case <-agent.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for EdgeAgent WebSocket hello_ack")
	}

	// Step C: Invoke Capability Pool POST /api/edge/pool/ollama/invoke with sensitive headers attached
	operatorJWT := mintAccessJWT(t, priv, 11, "bob_operator", "operator", 1)
	invokePayload, _ := json.Marshal(map[string]any{
		"method": "POST",
		"path":   "/api/generate",
		"body": map[string]any{
			"model":  "qwen2.5:14b",
			"prompt": "hello-hybrid-edge",
		},
	})
	invReq, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", bytes.NewReader(invokePayload))
	invReq.Header.Set("Authorization", "Bearer "+operatorJWT)
	invReq.Header.Set("Cookie", "pf_access="+operatorJWT)
	invReq.Header.Set("X-PF-User-Token", operatorJWT)
	invReq.Header.Set("Content-Type", "application/json")

	invResp, err := http.DefaultClient.Do(invReq)
	if err != nil {
		t.Fatal(err)
	}
	var genOut map[string]any
	if err := json.NewDecoder(invResp.Body).Decode(&genOut); err != nil {
		t.Fatal(err)
	}
	invResp.Body.Close()

	if invResp.StatusCode != http.StatusOK {
		t.Fatalf("pool invoke expected 200, got %d (%v)", invResp.StatusCode, genOut)
	}
	if genOut["response"] != "echo:hello-hybrid-edge" {
		t.Fatalf("unexpected round-trip payload: %+v", genOut)
	}
	if invResp.Header.Get("X-Edge-Node") != "lab-4090" {
		t.Fatalf("expected X-Edge-Node=lab-4090, got %q", invResp.Header.Get("X-Edge-Node"))
	}

	// Step D: Direct Node Proxy GET /api/edge/nodes/lab-4090/proxy/ollama/v1/models
	proxyReq, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/nodes/lab-4090/proxy/ollama/v1/models", nil)
	proxyReq.Header.Set("Authorization", "Bearer "+operatorJWT)
	proxyReq.Header.Set("Cookie", "pf_access="+operatorJWT)
	proxyResp, err := http.DefaultClient.Do(proxyReq)
	if err != nil {
		t.Fatal(err)
	}
	var modelsOut struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(proxyResp.Body).Decode(&modelsOut); err != nil {
		t.Fatal(err)
	}
	proxyResp.Body.Close()
	if proxyResp.StatusCode != http.StatusOK || len(modelsOut.Data) != 1 || modelsOut.Data[0]["id"] != "qwen2.5:14b" {
		t.Fatalf("direct node proxy mismatch: status=%d body=%+v", proxyResp.StatusCode, modelsOut)
	}

	// Verify ZERO platform JWTs or Cookies reached the edge service!
	leakedHeaderMu.Lock()
	leaks := append([]string(nil), leakedHeaders...)
	leakedHeaderMu.Unlock()
	if len(leaks) > 0 {
		t.Fatalf("SECURITY VIOLATION: platform headers leaked to edge worker: %v", leaks)
	}

	// Step E: Unapproved capability ("shadow-admin") exposed by Agent MUST be blocked by Hub intersection (503)
	unappReq, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/nodes/lab-4090/proxy/shadow-admin/secret", nil)
	unappReq.Header.Set("Authorization", "Bearer "+adminJWT)
	unappResp, err := http.DefaultClient.Do(unappReq)
	if err != nil {
		t.Fatal(err)
	}
	unappResp.Body.Close()
	if unappResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected unapproved capability to be rejected with 503, got %d", unappResp.StatusCode)
	}

	// Step F: Concurrent Multiplexing over Single WebSocket Connection
	const concurrency = 8
	errCh := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		idx := i
		go func() {
			p, _ := json.Marshal(map[string]any{
				"method": "POST",
				"path":   "/api/generate",
				"body":   map[string]any{"model": "qwen2.5:14b", "prompt": fmt.Sprintf("msg-%d", idx)},
			})
			r, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", bytes.NewReader(p))
			r.Header.Set("Authorization", "Bearer "+operatorJWT)
			r.Header.Set("Content-Type", "application/json")
			res, dErr := http.DefaultClient.Do(r)
			if dErr != nil {
				errCh <- dErr
				return
			}
			defer res.Body.Close()
			var m map[string]any
			_ = json.NewDecoder(res.Body).Decode(&m)
			want := fmt.Sprintf("echo:msg-%d", idx)
			if res.StatusCode != http.StatusOK || m["response"] != want {
				errCh <- fmt.Errorf("goroutine %d expected %q, got status=%d body=%v", idx, want, res.StatusCode, m)
				return
			}
			errCh <- nil
		}()
	}
	for i := 0; i < concurrency; i++ {
		if cErr := <-errCh; cErr != nil {
			t.Fatal(cErr)
		}
	}

	// Verify audit invocations log recorded requests
	auditReq, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/invocations", nil)
	auditReq.Header.Set("Authorization", "Bearer "+adminJWT)
	auditResp, err := http.DefaultClient.Do(auditReq)
	if err != nil {
		t.Fatal(err)
	}
	var auditOut struct {
		Invocations []EdgeInvocation `json:"invocations"`
	}
	_ = json.NewDecoder(auditResp.Body).Decode(&auditOut)
	auditResp.Body.Close()
	if auditResp.StatusCode != http.StatusOK || len(auditOut.Invocations) < concurrency+2 {
		t.Fatalf("expected >= %d invocation logs, got %d", concurrency+2, len(auditOut.Invocations))
	}
}

// 3. Instant Revocation, Token Rotation & Strict Cross-Tenant Isolation
func TestRevocationAndCrossTenantIsolation(t *testing.T) {
	priv := setupTestRSA(t)
	db := openTestEdgeDB(t)
	_, pfc, _ := newMockPlatformServer(t)
	hub := NewEdgeHub(db, pfc)
	t.Cleanup(hub.CloseAll)

	hubSrv := httptest.NewServer(newRouter(db, pfc, hub))
	t.Cleanup(hubSrv.Close)

	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"gpu":"4090"}`))
	}))
	t.Cleanup(mockOllama.Close)

	tenantAAdmin := mintAccessJWT(t, priv, 101, "tenant_a_admin", "admin", 1)
	tenantBAdmin := mintAccessJWT(t, priv, 202, "tenant_b_admin", "admin", 2)

	// Tenant A creates node lab-4090 and connects EdgeAgent
	bodyA, _ := json.Marshal(map[string]any{
		"nodeKey":             "lab-4090",
		"name":                "Tenant A Node",
		"allowedCapabilities": []string{"ollama"},
	})
	reqCreate, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes", bytes.NewReader(bodyA))
	reqCreate.Header.Set("Authorization", "Bearer "+tenantAAdmin)
	reqCreate.Header.Set("Content-Type", "application/json")
	respCreate, err := http.DefaultClient.Do(reqCreate)
	if err != nil {
		t.Fatal(err)
	}
	var createdA struct {
		EnrollmentToken string `json:"enrollmentToken"`
	}
	_ = json.NewDecoder(respCreate.Body).Decode(&createdA)
	respCreate.Body.Close()

	wsHubURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/api/edge/public/tunnel"
	agent, err := NewEdgeAgent(EdgeAgentConfig{
		HubURL:      wsHubURL,
		Token:       createdA.EnrollmentToken,
		ExposeSpecs: []string{"ollama=" + mockOllama.URL},
		MinBackoff:  200 * time.Millisecond,
		MaxBackoff:  500 * time.Millisecond,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	agentCtx, stopAgent := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx)
	}()
	t.Cleanup(func() {
		stopAgent()
		<-agentDone
	})

	select {
	case <-agent.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Tenant A agent ready")
	}

	// (a) Tenant B Admin tries explicit ?tenantId=1 override -> 403 Forbidden
	reqCrossOverride, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes/lab-4090/revoke?tenantId=1", strings.NewReader(`{}`))
	reqCrossOverride.Header.Set("Authorization", "Bearer "+tenantBAdmin)
	respCrossOverride, err := http.DefaultClient.Do(reqCrossOverride)
	if err != nil {
		t.Fatal(err)
	}
	respCrossOverride.Body.Close()
	if respCrossOverride.StatusCode != http.StatusForbidden {
		t.Fatalf("Tenant B explicit cross-tenant override expected 403, got %d", respCrossOverride.StatusCode)
	}

	// (b) Tenant B Admin tries revoking lab-4090 in its own tenant scope -> 404 Not Found
	reqBRevoke, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes/lab-4090/revoke", strings.NewReader(`{}`))
	reqBRevoke.Header.Set("Authorization", "Bearer "+tenantBAdmin)
	respBRevoke, err := http.DefaultClient.Do(reqBRevoke)
	if err != nil {
		t.Fatal(err)
	}
	respBRevoke.Body.Close()
	if respBRevoke.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B revoke of Tenant A node expected 404, got %d", respBRevoke.StatusCode)
	}

	// (c) Tenant B Admin tries direct proxy on lab-4090 -> 404 Not Found
	reqBProxy, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/nodes/lab-4090/proxy/ollama/v1/models", nil)
	reqBProxy.Header.Set("Authorization", "Bearer "+tenantBAdmin)
	respBProxy, err := http.DefaultClient.Do(reqBProxy)
	if err != nil {
		t.Fatal(err)
	}
	respBProxy.Body.Close()
	if respBProxy.StatusCode != http.StatusNotFound {
		t.Fatalf("Tenant B direct proxy of Tenant A node expected 404, got %d", respBProxy.StatusCode)
	}

	// (d) Tenant B Admin tries pool invoke -> 503 edge_capability_offline (isolated from Tenant A pool)
	reqBPool, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", strings.NewReader(`{"method":"GET","path":"/v1/models"}`))
	reqBPool.Header.Set("Authorization", "Bearer "+tenantBAdmin)
	reqBPool.Header.Set("Content-Type", "application/json")
	respBPool, err := http.DefaultClient.Do(reqBPool)
	if err != nil {
		t.Fatal(err)
	}
	respBPool.Body.Close()
	if respBPool.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Tenant B pool invoke expected 503, got %d", respBPool.StatusCode)
	}

	// Verify Tenant A node is completely unaffected and still responds 200 OK
	reqAOk, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/nodes/lab-4090/proxy/ollama/v1/models", nil)
	reqAOk.Header.Set("Authorization", "Bearer "+tenantAAdmin)
	respAOk, err := http.DefaultClient.Do(reqAOk)
	if err != nil {
		t.Fatal(err)
	}
	respAOk.Body.Close()
	if respAOk.StatusCode != http.StatusOK {
		t.Fatalf("Tenant A invoke should still succeed with 200, got %d", respAOk.StatusCode)
	}

	// (e) Tenant A Admin calls POST /api/edge/nodes/lab-4090/revoke -> immediate disconnect!
	reqARevoke, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes/lab-4090/revoke", strings.NewReader(`{}`))
	reqARevoke.Header.Set("Authorization", "Bearer "+tenantAAdmin)
	respARevoke, err := http.DefaultClient.Do(reqARevoke)
	if err != nil {
		t.Fatal(err)
	}
	var revOut struct {
		OK                      bool `json:"ok"`
		ActiveSessionTerminated bool `json:"activeSessionTerminated"`
	}
	_ = json.NewDecoder(respARevoke.Body).Decode(&revOut)
	respARevoke.Body.Close()
	if respARevoke.StatusCode != http.StatusOK || !revOut.ActiveSessionTerminated {
		t.Fatalf("expected 200 with activeSessionTerminated=true, got %d %+v", respARevoke.StatusCode, revOut)
	}

	// Subsequent invoke by Tenant A IMMEDIATELY returns 503 edge_capability_offline
	reqAfterRevoke, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", strings.NewReader(`{"method":"GET","path":"/v1/models"}`))
	reqAfterRevoke.Header.Set("Authorization", "Bearer "+tenantAAdmin)
	reqAfterRevoke.Header.Set("Content-Type", "application/json")
	respAfterRevoke, err := http.DefaultClient.Do(reqAfterRevoke)
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, _ := io.ReadAll(respAfterRevoke.Body)
	respAfterRevoke.Body.Close()
	if respAfterRevoke.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(afterBytes), "edge_capability_offline") {
		t.Fatalf("expected 503 edge_capability_offline immediately after revoke, got %d %s", respAfterRevoke.StatusCode, string(afterBytes))
	}

	// Verify revoked token cannot reconnect (401 Unauthorized)
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer "+createdA.EnrollmentToken)
	wsConn, wsResp, dialErr := dialWebSocket(context.Background(), wsHubURL, hdr, nil)
	if dialErr == nil || wsConn != nil {
		if wsConn != nil {
			wsConn.Close()
		}
		t.Fatal("revoked token must not be allowed to reconnect")
	}
	if wsResp == nil || wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on revoked token reconnect, got %v", wsResp)
	}
}

// 4. Zero-Lateral-Movement Origin Locking & Path-Traversal Defense on EdgeAgent
func TestAgentOriginLockAndPathTraversal(t *testing.T) {
	// Reject arbitrary corporate/campus LAN IPs, unspecified IPs, non-http schemes, and URL credentials
	badSpecs := []string{
		"lan=http://192.168.1.25:8080",
		"corp=http://10.0.0.12:9000",
		"wild=http://0.0.0.0:11434",
		"rawtcp=tcp://127.0.0.1:22",
		"creds=http://user:pass@127.0.0.1:8080",
	}
	for _, spec := range badSpecs {
		if _, err := ParseExposeSpec(spec); err == nil {
			t.Fatalf("expected ParseExposeSpec(%q) to be rejected by zero-lateral-movement policy", spec)
		}
	}

	// Verify path traversal & redirect pivot defense
	var seenPath string
	localSvc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		if r.URL.Path == "/v1/redirect-lan" {
			http.Redirect(w, r, "http://192.168.1.1/router-admin", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("locked-ok"))
	}))
	t.Cleanup(localSvc.Close)

	agent, err := NewEdgeAgent(EdgeAgentConfig{
		HubURL:      "ws://127.0.0.1:18000/api/edge/public/tunnel",
		Token:       "pf_edge_111111111111111111111111111111111111111111111111",
		ExposeSpecs: []string{"ollama=" + localSvc.URL + "/v1"},
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewEdgeAgent valid local spec failed: %v", err)
	}

	// Attempt path traversal out of /v1 prefix
	respTraversal := agent.executeLocalHTTP(context.Background(), TunnelEnvelope{
		Type:       "http_req",
		ReqID:      "r1",
		Capability: "ollama",
		Method:     "GET",
		Path:       "/../../../etc/%2e%2e/models",
		TimeoutMs:  5000,
	})
	if respTraversal.Status != http.StatusOK || seenPath != "/v1/etc/models" {
		t.Fatalf("expected traversal to be sanitized under /v1/etc/models, got status=%d path=%q err=%q", respTraversal.Status, seenPath, respTraversal.Error)
	}

	// Attempt 302 redirect to LAN IP -> must NOT follow redirect, returning 302 directly
	respRedir := agent.executeLocalHTTP(context.Background(), TunnelEnvelope{
		Type:       "http_req",
		ReqID:      "r2",
		Capability: "ollama",
		Method:     "GET",
		Path:       "/redirect-lan",
		TimeoutMs:  5000,
	})
	if respRedir.Status != http.StatusFound {
		t.Fatalf("expected EdgeAgent NOT to follow 302 LAN redirect (status 302), got %d err=%q", respRedir.Status, respRedir.Error)
	}
}

// 5. Lowest-RTT Capability Pool Selection, Token Rotation & Embedded Console Smoke Test
func TestLowestRTTLoadBalancerRotateAndConsole(t *testing.T) {
	priv := setupTestRSA(t)
	db := openTestEdgeDB(t)
	_, pfc, _ := newMockPlatformServer(t)
	hub := NewEdgeHub(db, pfc)
	t.Cleanup(hub.CloseAll)

	hubSrv := httptest.NewServer(newRouter(db, pfc, hub))
	t.Cleanup(hubSrv.Close)

	adminJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	makeWorker := func(nodeKey, tag string) (*EdgeAgent, string) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"worker":%q}`, tag)))
		}))
		t.Cleanup(srv.Close)

		b, _ := json.Marshal(map[string]any{
			"nodeKey":             nodeKey,
			"name":                nodeKey,
			"allowedCapabilities": []string{"ollama"},
		})
		req, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			EnrollmentToken string `json:"enrollmentToken"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()

		wsURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/api/edge/public/tunnel"
		ag, err := NewEdgeAgent(EdgeAgentConfig{
			HubURL:      wsURL,
			Token:       out.EnrollmentToken,
			ExposeSpecs: []string{"ollama=" + srv.URL},
			MinBackoff:  100 * time.Millisecond,
			MaxBackoff:  250 * time.Millisecond,
			Logger:      log.New(io.Discard, "", 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = ag.Run(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		select {
		case <-ag.Ready():
		case <-time.After(5 * time.Second):
			t.Fatalf("worker %s failed to ready", nodeKey)
		}
		return ag, srv.URL
	}

	_, _ = makeWorker("slow-node", "slow")
	_, finishFastURL := makeWorker("fast-node", "fast")

	// Set synthetic RTTs on live sessions: slow-node = 120ms, fast-node = 5ms
	hub.mu.RLock()
	slowSess := hub.sessions[hubSessionKey{TenantID: 1, NodeKey: "slow-node"}]
	fastSess := hub.sessions[hubSessionKey{TenantID: 1, NodeKey: "fast-node"}]
	hub.mu.RUnlock()

	slowSess.mu.Lock()
	slowSess.rttMs = 120
	slowSess.hasRTT = true
	slowSess.mu.Unlock()

	fastSess.mu.Lock()
	fastSess.rttMs = 5
	fastSess.hasRTT = true
	fastSess.mu.Unlock()

	// Pool invoke MUST select fast-node (lowest rtt_ms)
	invReq, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/pool/ollama/invoke", strings.NewReader(`{"method":"GET","path":"/"}`))
	invReq.Header.Set("Authorization", "Bearer "+adminJWT)
	invReq.Header.Set("Content-Type", "application/json")
	invResp, err := http.DefaultClient.Do(invReq)
	if err != nil {
		t.Fatal(err)
	}
	var poolBody map[string]string
	_ = json.NewDecoder(invResp.Body).Decode(&poolBody)
	invResp.Body.Close()
	if invResp.StatusCode != http.StatusOK || invResp.Header.Get("X-Edge-Node") != "fast-node" || poolBody["worker"] != "fast" {
		t.Fatalf("expected lowest-RTT node fast-node, got header=%q body=%v", invResp.Header.Get("X-Edge-Node"), poolBody)
	}

	// Rotate token on fast-node -> closes old session and issues working new token
	rotReq, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/edge/nodes/fast-node/rotate-token", strings.NewReader(`{}`))
	rotReq.Header.Set("Authorization", "Bearer "+adminJWT)
	rotResp, err := http.DefaultClient.Do(rotReq)
	if err != nil {
		t.Fatal(err)
	}
	var rotOut struct {
		EnrollmentToken       string `json:"enrollmentToken"`
		PreviousSessionClosed bool   `json:"previousSessionClosed"`
	}
	_ = json.NewDecoder(rotResp.Body).Decode(&rotOut)
	rotResp.Body.Close()
	if rotResp.StatusCode != http.StatusOK || !rotOut.PreviousSessionClosed || !strings.HasPrefix(rotOut.EnrollmentToken, "pf_edge_") {
		t.Fatalf("unexpected rotate-token response: %d %+v", rotResp.StatusCode, rotOut)
	}

	// Reconnect fast-node using the newly rotated token
	wsURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/api/edge/public/tunnel"
	agRotated, err := NewEdgeAgent(EdgeAgentConfig{
		HubURL:      wsURL,
		Token:       rotOut.EnrollmentToken,
		ExposeSpecs: []string{"ollama=" + finishFastURL},
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	rotCtx, rotCancel := context.WithCancel(context.Background())
	rotDone := make(chan struct{})
	go func() {
		defer close(rotDone)
		_ = agRotated.Run(rotCtx)
	}()
	t.Cleanup(func() {
		rotCancel()
		<-rotDone
	})
	select {
	case <-agRotated.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("rotated agent failed to connect")
	}

	// Embedded Inertia Console smoke check
	conReq, _ := http.NewRequest(http.MethodGet, hubSrv.URL+"/api/edge/console", nil)
	conReq.Header.Set("Authorization", "Bearer "+adminJWT)
	conResp, err := http.DefaultClient.Do(conReq)
	if err != nil {
		t.Fatal(err)
	}
	conHTML, _ := io.ReadAll(conResp.Body)
	conResp.Body.Close()
	if conResp.StatusCode != http.StatusOK || !strings.Contains(string(conHTML), "Console/Index") {
		t.Fatalf("expected 200 Inertia HTML for /api/edge/console, got %d", conResp.StatusCode)
	}
}

