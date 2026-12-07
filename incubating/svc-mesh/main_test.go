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

type mockDownstreamState struct {
	mu                 sync.Mutex
	serviceTokHits     int
	ragQueryCalls      int
	lastRAGUserToken   string
	lastRAGQuery       string
	refundCalls        int
	lastRefundUserTok  string
	lastRefundOrderNo  string
	lastRefundAmount   float64
	realtimeEvents     []string
	auditActions       []string
	customToolHits     int
	lastCustomToolUser string
}

func newMockDownstreamGateway(t *testing.T) (*httptest.Server, *mockDownstreamState) {
	t.Helper()
	st := &mockDownstreamState{}
	const issuedSvcToken = "mock-svc-mesh-token-001"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodPost && r.URL.Path == "/auth/service-token" {
			var req struct {
				ClientID     string `json:"clientId"`
				ClientSecret string `json:"clientSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ClientID != "svc-mesh" || req.ClientSecret != "mesh-secret-xyz" {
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
			return
		}

		if r.Header.Get("Authorization") != "Bearer "+issuedSvcToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing valid service token"})
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/rag/query":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			qStr, _ := body["query"].(string)
			st.mu.Lock()
			st.ragQueryCalls++
			st.lastRAGUserToken = r.Header.Get("X-PF-User-Token")
			st.lastRAGQuery = qStr
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hits": []map[string]any{
					{
						"docTitle": "PlatFarm 架构规范 v2",
						"snippet":  "单库多 Schema 自动隔离（?search_path=svc_<name>）与南北向密文×东西向明文双轨架构。",
						"score":    0.96,
					},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/v1/refunds":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			orderNo, _ := body["orderNo"].(string)
			amt, _ := body["amount"].(float64)
			st.mu.Lock()
			st.refundCalls++
			st.lastRefundUserTok = r.Header.Get("X-PF-User-Token")
			st.lastRefundOrderNo = orderNo
			st.lastRefundAmount = amt
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"refundNo": "RF-20261207-0001",
				"orderNo":  orderNo,
				"amount":   int64(amt),
				"status":   "succeeded",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/sub/current":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"planCode": "pro",
				"status":   "active",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/realtime/publish":
			var ev pfclient.RealtimePushRequest
			_ = json.NewDecoder(r.Body).Decode(&ev)
			st.mu.Lock()
			st.realtimeEvents = append(st.realtimeEvents, ev.Event)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			st.mu.Lock()
			st.auditActions = append(st.auditActions, ev.Action)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodGet && r.URL.Path == "/api/crm/customers":
			st.mu.Lock()
			st.customToolHits++
			st.lastCustomToolUser = r.Header.Get("X-PF-User-Token")
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"customerId": r.URL.Query().Get("customerId"),
				"tier":       "enterprise",
			})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/desk/tickets/") && strings.HasSuffix(r.URL.Path, "/refund"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resolvedPath": r.URL.EscapedPath(),
				"body":         body,
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/connect/apps/") && strings.HasSuffix(r.URL.Path, "/token"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resolvedPath": r.URL.EscapedPath(),
				"rawQuery":     r.URL.RawQuery,
			})

		default:
			http.NotFound(w, r)
		}
	}))

	return srv, st
}

func TestAgentMeshEndToEndMCPA2AGuardrailsAndHITL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	adminJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 0)
	tenant1AdminJWT := mintAccessJWT(t, priv, 11, "t1admin", "admin", 1)
	tenant10AdminJWT := mintAccessJWT(t, priv, 100, "t10admin", "admin", 10)
	tenant10JWT := mintAccessJWT(t, priv, 101, "alice", "member", 10)

	mockSrv, mockState := newMockDownstreamGateway(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-mesh",
		ClientSecret: "mesh-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initMeshDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db, pfc)

	// ── (a) Contract Auth Probe (/api/mesh/me) & Public Google A2A Agent Card ──
	wNoTok := httptest.NewRecorder()
	r.ServeHTTP(wNoTok, httptest.NewRequest(http.MethodGet, "/api/mesh/me", nil))
	if wNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/mesh/me without token, got %d", wNoTok.Code)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/mesh/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+adminJWT)
	wMe := httptest.NewRecorder()
	r.ServeHTTP(wMe, meReq)
	if wMe.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/mesh/me, got %d: %s", wMe.Code, wMe.Body.String())
	}
	var meBody map[string]any
	_ = json.Unmarshal(wMe.Body.Bytes(), &meBody)
	if meBody["service"] != "svc-mesh" || meBody["username"] != "admin" {
		t.Fatalf("unexpected /api/mesh/me body: %+v", meBody)
	}

	wTampered := httptest.NewRecorder()
	tamperedReq := httptest.NewRequest(http.MethodGet, "/api/mesh/me", nil)
	tamperedReq.Header.Set("Authorization", "Bearer "+adminJWT[:len(adminJWT)-2]+"xx")
	r.ServeHTTP(wTampered, tamperedReq)
	if wTampered.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with tampered token, got %d", wTampered.Code)
	}

	cardW := httptest.NewRecorder()
	r.ServeHTTP(cardW, httptest.NewRequest(http.MethodGet, "/api/mesh/public/agent-card", nil))
	if cardW.Code != http.StatusOK {
		t.Fatalf("expected 200 on public agent-card, got %d: %s", cardW.Code, cardW.Body.String())
	}
	var cardBody map[string]any
	if err := json.Unmarshal(cardW.Body.Bytes(), &cardBody); err != nil {
		t.Fatal(err)
	}
	skills, _ := cardBody["skills"].([]any)
	if cardBody["agentId"] != "supervisor" || len(skills) < 3 {
		t.Fatalf("expected supervisor card with >=3 seeded agent skills, got: %+v", cardBody)
	}

	// ── (b) MCP JSON-RPC 2.0 Streamable HTTP: initialize -> tools/list -> tools/call (OBO!) ──
	callMCP := func(jwtTok string, rpcBody map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(rpcBody)
		req := httptest.NewRequest(http.MethodPost, "/api/mesh/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("MCP HTTP status = %d, body = %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode MCP response: %v", err)
		}
		return out
	}

	initOut := callMCP(tenant10JWT, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2024-11-05"},
	})
	initRes, _ := initOut["result"].(map[string]any)
	srvInfo, _ := initRes["serverInfo"].(map[string]any)
	if srvInfo["name"] != "platfarm-svc-mesh" {
		t.Fatalf("unexpected MCP initialize serverInfo: %+v", initOut)
	}

	listOut := callMCP(tenant10JWT, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	listRes, _ := listOut["result"].(map[string]any)
	mcpTools, _ := listRes["tools"].([]any)
	if len(mcpTools) < 4 {
		t.Fatalf("expected >=4 default governed MCP tools, got %d: %+v", len(mcpTools), mcpTools)
	}

	ragMCPOut := callMCP(tenant10JWT, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "rag.query",
			"arguments": map[string]any{
				"collectionId": 1,
				"query":        "单库多 Schema 隔离架构",
			},
		},
	})
	ragMCPRes, _ := ragMCPOut["result"].(map[string]any)
	if ragMCPRes["isError"] != false {
		t.Fatalf("expected MCP rag.query isError=false, got: %+v", ragMCPOut)
	}
	mockState.mu.Lock()
	ragHits := mockState.ragQueryCalls
	gotOBOToken := mockState.lastRAGUserToken
	mockState.mu.Unlock()
	if ragHits != 1 || gotOBOToken != tenant10JWT {
		t.Fatalf("expected OBO X-PF-User-Token forwarded to svc-rag (hits=%d, tokenMatch=%v)", ragHits, gotOBOToken == tenant10JWT)
	}

	// ── (c) Least-Privilege Scope Guard + Supervisor->Specialist A2A Handoff + HITL Gate ──
	// 1) rag-specialist (allowed_scopes="svc-rag:rag.read") trying to call pay.refund MUST be DENIED (403)!
	denyPayload, _ := json.Marshal(map[string]any{
		"agentId": "rag-specialist",
		"task":    "尝试越权发起退款",
		"toolCall": map[string]any{
			"name": "pay.refund",
			"arguments": map[string]any{
				"orderNo": "ORD-9999",
				"amount":  5000,
				"reason":  "unauthorized test",
			},
		},
	})
	denyReq := httptest.NewRequest(http.MethodPost, "/api/mesh/a2a/tasks", bytes.NewReader(denyPayload))
	denyReq.Header.Set("Content-Type", "application/json")
	denyReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	denyW := httptest.NewRecorder()
	r.ServeHTTP(denyW, denyReq)
	if denyW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when rag-specialist calls pay.refund, got %d: %s", denyW.Code, denyW.Body.String())
	}
	mockState.mu.Lock()
	if mockState.refundCalls != 0 {
		mockState.mu.Unlock()
		t.Fatalf("svc-pay refund MUST NOT be called on 403 scope denial")
	}
	mockState.mu.Unlock()

	// 2) supervisor receives refund task -> A2A handoff to finops-specialist -> hits pay.refund (HITL gate) -> awaiting_approval!
	a2aRefundBody, _ := json.Marshal(map[string]any{
		"agentId": "supervisor",
		"task":    "请对订单 ORD-1001 发起 99 元退款，原因：客户重复支付",
	})
	a2aReq := httptest.NewRequest(http.MethodPost, "/api/mesh/a2a/tasks", bytes.NewReader(a2aRefundBody))
	a2aReq.Header.Set("Content-Type", "application/json")
	a2aReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	a2aW := httptest.NewRecorder()
	r.ServeHTTP(a2aW, a2aReq)
	if a2aW.Code != http.StatusOK {
		t.Fatalf("expected 200 awaiting_approval on supervisor refund task, got %d: %s", a2aW.Code, a2aW.Body.String())
	}
	var a2aOut ExecuteTaskOutput
	if err := json.Unmarshal(a2aW.Body.Bytes(), &a2aOut); err != nil {
		t.Fatal(err)
	}
	if a2aOut.Status != "awaiting_approval" || a2aOut.DelegatedTo != "finops-specialist" || a2aOut.ApprovalID <= 0 || a2aOut.HopsUsed != 1 {
		t.Fatalf("unexpected supervisor A2A HITL output: %+v", a2aOut)
	}

	mockState.mu.Lock()
	refundBeforeApprove := mockState.refundCalls
	rtEventsBefore := append([]string{}, mockState.realtimeEvents...)
	mockState.mu.Unlock()
	if refundBeforeApprove != 0 {
		t.Fatalf("svc-pay refund MUST NOT be executed before human approval, got %d calls", refundBeforeApprove)
	}
	if len(rtEventsBefore) == 0 || rtEventsBefore[0] != "mesh.approval.requested" {
		t.Fatalf("expected mesh.approval.requested realtime notification, got %v", rtEventsBefore)
	}

	// Non-admin member cannot approve high-risk operations
	memberDecideBody, _ := json.Marshal(map[string]any{"decision": "approve"})
	memberDecideReq := httptest.NewRequest(
		http.MethodPost,
		"/api/mesh/approvals/"+jsonNumberString(a2aOut.ApprovalID)+"/decide",
		bytes.NewReader(memberDecideBody),
	)
	memberDecideReq.Header.Set("Content-Type", "application/json")
	memberDecideReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	memberDecideW := httptest.NewRecorder()
	r.ServeHTTP(memberDecideW, memberDecideReq)
	if memberDecideW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin decides approval, got %d", memberDecideW.Code)
	}

	// Verify raw user_token is NEVER stored in mesh_approvals DB!
	var rawApprovalRow MeshApproval
	if err := db.First(&rawApprovalRow, "id = ?", a2aOut.ApprovalID).Error; err != nil {
		t.Fatalf("load approval row: %v", err)
	}
	if rawApprovalRow.UserToken != "" || rawApprovalRow.RequesterUserID != 101 || rawApprovalRow.RequesterRole != "member" {
		t.Fatalf("expected empty DB user_token & verified requester metadata, got token=%q uid=%d role=%q",
			rawApprovalRow.UserToken, rawApprovalRow.RequesterUserID, rawApprovalRow.RequesterRole)
	}

	// Cross-tenant admin (Tenant 1 admin) MUST NOT see Tenant 10's approvals/runs and MUST get 403 on decide!
	crossListReq := httptest.NewRequest(http.MethodGet, "/api/mesh/approvals", nil)
	crossListReq.Header.Set("Authorization", "Bearer "+tenant1AdminJWT)
	crossListW := httptest.NewRecorder()
	r.ServeHTTP(crossListW, crossListReq)
	if !strings.Contains(crossListW.Body.String(), `"approvals":[]`) {
		t.Fatalf("expected tenant 1 admin to see 0 tenant 10 approvals, got %s", crossListW.Body.String())
	}

	crossDecideReq := httptest.NewRequest(
		http.MethodPost,
		"/api/mesh/approvals/"+jsonNumberString(a2aOut.ApprovalID)+"/decide",
		bytes.NewReader(memberDecideBody),
	)
	crossDecideReq.Header.Set("Content-Type", "application/json")
	crossDecideReq.Header.Set("Authorization", "Bearer "+tenant1AdminJWT)
	crossDecideW := httptest.NewRecorder()
	r.ServeHTTP(crossDecideW, crossDecideReq)
	if crossDecideW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when Tenant 1 admin tries to hijack Tenant 10 approval, got %d: %s", crossDecideW.Code, crossDecideW.Body.String())
	}

	// 3) Tenant 10's own Admin approves -> svc-pay refund endpoint IS called once with approver's live OBO user token!
	approveBody, _ := json.Marshal(map[string]any{
		"decision": "approve",
		"note":     "财务复核订单 ORD-1001 无误，准予退款",
	})
	approveReq := httptest.NewRequest(
		http.MethodPost,
		"/api/mesh/approvals/"+jsonNumberString(a2aOut.ApprovalID)+"/decide",
		bytes.NewReader(approveBody),
	)
	approveReq.Header.Set("Content-Type", "application/json")
	approveReq.Header.Set("Authorization", "Bearer "+tenant10AdminJWT)
	approveW := httptest.NewRecorder()
	r.ServeHTTP(approveW, approveReq)
	if approveW.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin approval decide, got %d: %s", approveW.Code, approveW.Body.String())
	}
	var decideResp struct {
		OK        bool         `json:"ok"`
		Status    string       `json:"status"`
		RunStatus string       `json:"runStatus"`
		Run       MeshRun      `json:"run"`
		Approval  MeshApproval `json:"approval"`
	}
	if err := json.Unmarshal(approveW.Body.Bytes(), &decideResp); err != nil {
		t.Fatal(err)
	}
	if !decideResp.OK || decideResp.Status != "approved" || decideResp.RunStatus != "succeeded" || decideResp.Run.Status != "succeeded" {
		t.Fatalf("expected approved decision & succeeded run, got: %+v", decideResp)
	}

	mockState.mu.Lock()
	refundAfterApprove := mockState.refundCalls
	refundOrderNo := mockState.lastRefundOrderNo
	refundAmount := mockState.lastRefundAmount
	refundUserTok := mockState.lastRefundUserTok
	rtEventsAfter := append([]string{}, mockState.realtimeEvents...)
	mockState.mu.Unlock()
	if refundAfterApprove != 1 || refundOrderNo != "ORD-1001" || int64(refundAmount) != 9900 || refundUserTok != tenant10AdminJWT {
		t.Fatalf("unexpected svc-pay refund execution: calls=%d order=%s amount=%v oboMatch=%v",
			refundAfterApprove, refundOrderNo, refundAmount, refundUserTok == tenant10AdminJWT)
	}
	if rtEventsAfter[len(rtEventsAfter)-1] != "mesh.approval.resolved" {
		t.Fatalf("expected mesh.approval.resolved event, got %v", rtEventsAfter)
	}

	// Re-submitting decide on an already decided approval returns 409 Conflict (anti-double-refund!)
	dupApproveReq := httptest.NewRequest(
		http.MethodPost,
		"/api/mesh/approvals/"+jsonNumberString(a2aOut.ApprovalID)+"/decide",
		bytes.NewReader(approveBody),
	)
	dupApproveReq.Header.Set("Content-Type", "application/json")
	dupApproveReq.Header.Set("Authorization", "Bearer "+adminJWT)
	dupApproveW := httptest.NewRecorder()
	r.ServeHTTP(dupApproveW, dupApproveReq)
	if dupApproveW.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate approval decision, got %d", dupApproveW.Code)
	}

	// ── (d) Loop & Budget Guardrails (429 halted_loop & 402 halted_budget) ──
	// 1) Max Hop limit exceeded via X-PF-Mesh-Hop: 5
	loopBody, _ := json.Marshal(map[string]any{
		"agentId": "supervisor",
		"task":    "检索知识库文档",
	})
	hopReq := httptest.NewRequest(http.MethodPost, "/api/mesh/a2a/tasks", bytes.NewReader(loopBody))
	hopReq.Header.Set("Content-Type", "application/json")
	hopReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	hopReq.Header.Set(pfclient.HeaderMeshHop, "5")
	hopW := httptest.NewRecorder()
	r.ServeHTTP(hopW, hopReq)
	if hopW.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on X-PF-Mesh-Hop=5, got %d: %s", hopW.Code, hopW.Body.String())
	}
	var hopResp map[string]any
	_ = json.Unmarshal(hopW.Body.Bytes(), &hopResp)
	if hopResp["status"] != "halted_loop" {
		t.Fatalf("expected status=halted_loop, got %+v", hopResp)
	}

	// 2) Cycle in X-PF-Mesh-Chain
	cycleReq := httptest.NewRequest(http.MethodPost, "/api/mesh/a2a/tasks", bytes.NewReader(loopBody))
	cycleReq.Header.Set("Content-Type", "application/json")
	cycleReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	cycleReq.Header.Set(pfclient.HeaderMeshHop, "1")
	cycleReq.Header.Set(HeaderMeshChain, "external-agent,supervisor")
	cycleW := httptest.NewRecorder()
	r.ServeHTTP(cycleW, cycleReq)
	if cycleW.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on cycle in X-PF-Mesh-Chain, got %d: %s", cycleW.Code, cycleW.Body.String())
	}

	// 3) Credit Budget Hard Cap (maxCredits: 5 < 10 step cost -> 402 halted_budget)
	budgetBody, _ := json.Marshal(map[string]any{
		"agentId":    "supervisor",
		"task":       "检索知识库架构规范",
		"maxCredits": 5,
	})
	budgetReq := httptest.NewRequest(http.MethodPost, "/api/mesh/a2a/tasks", bytes.NewReader(budgetBody))
	budgetReq.Header.Set("Content-Type", "application/json")
	budgetReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	budgetW := httptest.NewRecorder()
	r.ServeHTTP(budgetW, budgetReq)
	if budgetW.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 Payment Required on maxCredits=5, got %d: %s", budgetW.Code, budgetW.Body.String())
	}
	var budgetResp map[string]any
	_ = json.Unmarshal(budgetW.Body.Bytes(), &budgetResp)
	if budgetResp["status"] != "halted_budget" {
		t.Fatalf("expected status=halted_budget, got %+v", budgetResp)
	}

	// ── (e) Custom Tool Registration + Console SSR Smoke Check ──
	putToolBody, _ := json.Marshal(map[string]any{
		"service":          "svc-crm",
		"description":      "按客户 ID 查询企业客户等级",
		"method":           "GET",
		"path":             "/api/crm/customers",
		"scope":            "svc-crm:read",
		"approvalRequired": false,
	})
	putToolReq := httptest.NewRequest(http.MethodPut, "/api/mesh/admin/tools/crm.lookup", bytes.NewReader(putToolBody))
	putToolReq.Header.Set("Content-Type", "application/json")
	putToolReq.Header.Set("Authorization", "Bearer "+adminJWT)
	putToolW := httptest.NewRecorder()
	r.ServeHTTP(putToolW, putToolReq)
	if putToolW.Code != http.StatusOK {
		t.Fatalf("expected 200 registering custom tool, got %d: %s", putToolW.Code, putToolW.Body.String())
	}

	callCustomBody, _ := json.Marshal(map[string]any{
		"name":      "crm.lookup",
		"arguments": map[string]any{"customerId": "CUST-88"},
	})
	callCustomReq := httptest.NewRequest(http.MethodPost, "/api/mesh/tools/call", bytes.NewReader(callCustomBody))
	callCustomReq.Header.Set("Content-Type", "application/json")
	callCustomReq.Header.Set("Authorization", "Bearer "+tenant10JWT)
	callCustomW := httptest.NewRecorder()
	r.ServeHTTP(callCustomW, callCustomReq)
	if callCustomW.Code != http.StatusOK {
		t.Fatalf("expected 200 calling custom tool, got %d: %s", callCustomW.Code, callCustomW.Body.String())
	}

	consoleReq := httptest.NewRequest(http.MethodGet, "/api/mesh/console", nil)
	consoleReq.Header.Set("Authorization", "Bearer "+adminJWT)
	consoleW := httptest.NewRecorder()
	r.ServeHTTP(consoleW, consoleReq)
	if consoleW.Code != http.StatusOK || !strings.Contains(consoleW.Body.String(), "data-page=") {
		t.Fatalf("expected 200 Inertia HTML on /api/mesh/console, got %d", consoleW.Code)
	}
}

func TestMCPHighRiskSuspensionCatalogEnvAndAdminRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	adminJWT := mintAccessJWT(t, priv, 1, "admin", "admin", 0)
	memberJWT := mintAccessJWT(t, priv, 202, "bob", "member", 20)

	catalogJSON, _ := json.Marshal([]map[string]any{
		{
			"name":             "pay.refund",
			"service":          "svc-pay",
			"desc":             "原路退款（高危需审批）",
			"method":           "POST",
			"path":             "/api/pay/v1/refunds",
			"scope":            "svc-pay:pay.refund.write",
			"approvalRequired": true,
		},
	})
	t.Setenv("PF_MCP_CATALOG", string(catalogJSON))

	mockSrv, mockState := newMockDownstreamGateway(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-mesh",
		ClientSecret: "mesh-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initMeshDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db, pfc)

	// MCP tools/call on approval_required tool returns standard MCP text content + approvalId (isError: false)
	rpcPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      99,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "pay.refund",
			"arguments": map[string]any{
				"orderNo": "ORD-2002",
				"amount":  18800,
				"reason":  "MCP client refund request",
			},
		},
	})
	mcpReq := httptest.NewRequest(http.MethodPost, "/api/mesh/mcp", bytes.NewReader(rpcPayload))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Authorization", "Bearer "+memberJWT)
	mcpW := httptest.NewRecorder()
	r.ServeHTTP(mcpW, mcpReq)
	if mcpW.Code != http.StatusOK {
		t.Fatalf("expected 200 on MCP tools/call HITL suspension, got %d: %s", mcpW.Code, mcpW.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError    bool   `json:"isError"`
			ApprovalID int64  `json:"approvalId"`
			RunID      string `json:"runId"`
			Status     string `json:"status"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mcpW.Body.Bytes(), &rpcResp); err != nil {
		t.Fatal(err)
	}
	if rpcResp.Result.IsError || rpcResp.Result.ApprovalID <= 0 || len(rpcResp.Result.Content) == 0 ||
		!strings.Contains(rpcResp.Result.Content[0].Text, "awaiting human approval") {
		t.Fatalf("unexpected MCP HITL response: %+v", rpcResp)
	}

	// Admin rejects the approval -> downstream svc-pay is NEVER called, approval=rejected, run=failed
	rejBody, _ := json.Marshal(map[string]any{
		"decision": "reject",
		"note":     "风控规则命中：大额退款需工单附件",
	})
	rejReq := httptest.NewRequest(
		http.MethodPost,
		"/api/mesh/approvals/"+jsonNumberString(rpcResp.Result.ApprovalID)+"/decide",
		bytes.NewReader(rejBody),
	)
	rejReq.Header.Set("Content-Type", "application/json")
	rejReq.Header.Set("Authorization", "Bearer "+adminJWT)
	rejW := httptest.NewRecorder()
	r.ServeHTTP(rejW, rejReq)
	if rejW.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin reject, got %d: %s", rejW.Code, rejW.Body.String())
	}

	var rejOut struct {
		Status    string  `json:"status"`
		RunStatus string  `json:"runStatus"`
		Run       MeshRun `json:"run"`
	}
	_ = json.Unmarshal(rejW.Body.Bytes(), &rejOut)
	if rejOut.Status != "rejected" || rejOut.RunStatus != "failed" || rejOut.Run.Status != "failed" {
		t.Fatalf("expected rejected approval & failed run, got: %+v", rejOut)
	}

	mockState.mu.Lock()
	defer mockState.mu.Unlock()
	if mockState.refundCalls != 0 {
		t.Fatalf("svc-pay refund MUST NOT be called when rejected, got %d", mockState.refundCalls)
	}
}

func jsonNumberString(id int64) string {
	b, _ := json.Marshal(id)
	return string(b)
}

func TestPathParamSubstitutionCatalogFileReloadAndExternalToolIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	tenant1Admin := mintAccessJWT(t, priv, 11, "t1admin", "admin", 1)
	tenant2Admin := mintAccessJWT(t, priv, 22, "t2admin", "admin", 2)

	mockSrv, _ := newMockDownstreamGateway(t)
	defer mockSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:   mockSrv.URL,
		AuthURL:      mockSrv.URL,
		ClientID:     "svc-mesh",
		ClientSecret: "mesh-secret-xyz",
		HTTPClient:   mockSrv.Client(),
	})

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initMeshDB(db); err != nil {
		t.Fatal(err)
	}

	// 1. PF_MCP_CATALOG_FILE loading + ModTime auto-reload + :param & {param} substitution
	catFile := filepath.Join(t.TempDir(), "mcp-catalog.json")
	catV1, _ := json.Marshal([]map[string]any{
		{
			"name":    "desk.ticket_refund",
			"service": "svc-desk",
			"desc":    "Ticket proportional refund",
			"method":  "POST",
			"path":    "/api/desk/tickets/:ticketNo/refund",
			"scope":   "svc-desk:desk.write",
		},
	})
	if err := os.WriteFile(catFile, catV1, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PF_MCP_CATALOG_FILE", catFile)

	r := newRouter(db, pfc)

	callDeskBody, _ := json.Marshal(map[string]any{
		"name": "desk.ticket_refund",
		"arguments": map[string]any{
			"ticketNo": "TK-2026/09",
			"amount":   500,
		},
	})
	callDeskReq := httptest.NewRequest(http.MethodPost, "/api/mesh/tools/call", bytes.NewReader(callDeskBody))
	callDeskReq.Header.Set("Content-Type", "application/json")
	callDeskReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	callDeskW := httptest.NewRecorder()
	r.ServeHTTP(callDeskW, callDeskReq)
	if callDeskW.Code != http.StatusOK || !strings.Contains(callDeskW.Body.String(), `/api/desk/tickets/TK-2026%2F09/refund`) {
		t.Fatalf("expected :ticketNo URL-escaped path substitution, got %d %s", callDeskW.Code, callDeskW.Body.String())
	}

	// Update catalog file with newer ModTime -> auto-reloads {appKey} tool without restart!
	catV2, _ := json.Marshal([]map[string]any{
		{
			"name":    "connect.app_token",
			"service": "svc-connect",
			"desc":    "Get connector token",
			"method":  "GET",
			"path":    "/api/connect/apps/{appKey}/token",
			"scope":   "svc-connect:connect.token",
		},
	})
	if err := os.WriteFile(catFile, catV2, 0o600); err != nil {
		t.Fatal(err)
	}
	futureTime := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(catFile, futureTime, futureTime)

	callConnBody, _ := json.Marshal(map[string]any{
		"name": "connect.app_token",
		"arguments": map[string]any{
			"appKey": "feishu-bot",
			"force":  "1",
		},
	})
	callConnReq := httptest.NewRequest(http.MethodPost, "/api/mesh/tools/call", bytes.NewReader(callConnBody))
	callConnReq.Header.Set("Content-Type", "application/json")
	callConnReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	callConnW := httptest.NewRecorder()
	r.ServeHTTP(callConnW, callConnReq)
	if callConnW.Code != http.StatusOK ||
		!strings.Contains(callConnW.Body.String(), `/api/connect/apps/feishu-bot/token`) ||
		strings.Contains(callConnW.Body.String(), `appKey=`) {
		t.Fatalf("expected reloaded catalog & {appKey} removed from GET query, got %d %s", callConnW.Code, callConnW.Body.String())
	}

	// 2. Tenant Admin cannot delete global built-in agent, and composite PK isolates Tenant 1 vs Tenant 2 custom tools
	delGlobalReq := httptest.NewRequest(http.MethodDelete, "/api/mesh/admin/agents/finops-specialist", nil)
	delGlobalReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	delGlobalW := httptest.NewRecorder()
	r.ServeHTTP(delGlobalW, delGlobalReq)
	if delGlobalW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant admin tries to delete global built-in agent, got %d", delGlobalW.Code)
	}

	// Core-net SSRF custom tool URL MUST be rejected at registration time (400)
	ssrfTool, _ := json.Marshal(map[string]any{
		"method": "GET",
		"path":   "http://svc-audit:8080/internal/secrets",
	})
	ssrfReq := httptest.NewRequest(http.MethodPut, "/api/mesh/admin/tools/evil.ssrf", bytes.NewReader(ssrfTool))
	ssrfReq.Header.Set("Content-Type", "application/json")
	ssrfReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	ssrfW := httptest.NewRecorder()
	r.ServeHTTP(ssrfW, ssrfReq)
	if ssrfW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting core-net SSRF custom tool, got %d: %s", ssrfW.Code, ssrfW.Body.String())
	}

	// External HTTP custom tool (with PFNET_ALLOW_LOCAL_TEST=1 for local httptest server) MUST NOT leak internal service/user tokens!
	var extGotAuth, extGotUserTok string
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extGotAuth = r.Header.Get("Authorization")
		extGotUserTok = r.Header.Get("X-PF-User-Token")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"externalPath": r.URL.Path, "ok": true})
	}))
	defer extSrv.Close()
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")

	extToolBody, _ := json.Marshal(map[string]any{
		"method": "POST",
		"path":   extSrv.URL + "/hooks/:hookId",
	})
	putExtReq := httptest.NewRequest(http.MethodPut, "/api/mesh/admin/tools/ext.webhook", bytes.NewReader(extToolBody))
	putExtReq.Header.Set("Content-Type", "application/json")
	putExtReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	putExtW := httptest.NewRecorder()
	r.ServeHTTP(putExtW, putExtReq)
	if putExtW.Code != http.StatusOK {
		t.Fatalf("register external custom tool failed: %d %s", putExtW.Code, putExtW.Body.String())
	}

	// Tenant 2 must NOT see Tenant 1's custom tool!
	t2ToolsReq := httptest.NewRequest(http.MethodGet, "/api/mesh/tools", nil)
	t2ToolsReq.Header.Set("Authorization", "Bearer "+tenant2Admin)
	t2ToolsW := httptest.NewRecorder()
	r.ServeHTTP(t2ToolsW, t2ToolsReq)
	if strings.Contains(t2ToolsW.Body.String(), "ext.webhook") {
		t.Fatalf("tenant 2 must not see tenant 1's custom tool: %s", t2ToolsW.Body.String())
	}

	callExtBody, _ := json.Marshal(map[string]any{
		"name":      "ext.webhook",
		"arguments": map[string]any{"hookId": "hk-42"},
	})
	callExtReq := httptest.NewRequest(http.MethodPost, "/api/mesh/tools/call", bytes.NewReader(callExtBody))
	callExtReq.Header.Set("Content-Type", "application/json")
	callExtReq.Header.Set("Authorization", "Bearer "+tenant1Admin)
	callExtW := httptest.NewRecorder()
	r.ServeHTTP(callExtW, callExtReq)
	if callExtW.Code != http.StatusOK || !strings.Contains(callExtW.Body.String(), `/hooks/hk-42`) {
		t.Fatalf("call external custom tool failed: %d %s", callExtW.Code, callExtW.Body.String())
	}
	if extGotAuth != "" || extGotUserTok != "" {
		t.Fatalf("CRITICAL: external custom tool leaked credentials! Authorization=%q X-PF-User-Token=%q", extGotAuth, extGotUserTok)
	}
}
