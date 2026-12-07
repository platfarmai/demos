package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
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
	mu             sync.Mutex
	configs        map[string]string
	configVer      int64
	relaySends     []map[string]any
	realtimeEvents []pfclient.RealtimePushRequest
	payRefunds     []PayRefundRequest
	auditEvents    []pfclient.AuditEvent
	ragQueries     []map[string]any
	aiRequests     []map[string]any
	failAI         bool
	failPay        bool
}

func newMockPlatformServer(t *testing.T) (*httptest.Server, *mockPlatform) {
	t.Helper()
	mp := &mockPlatform{
		configs: map[string]string{
			"desk.require_proof_on_deliver": "true",
			"desk.rag_kb_id":                "42",
			"desk.ai_model":                 "gpt-4o-mini-desk",
		},
		configVer: 3,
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

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/relay/conversations/") && strings.HasSuffix(r.URL.Path, "/send"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["_path"] = r.URL.Path
			mp.relaySends = append(mp.relaySends, body)
			_ = json.NewEncoder(w).Encode(RelaySendResult{
				OK:            true,
				ExternalMsgID: fmt.Sprintf("ext-out-%d", len(mp.relaySends)),
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/realtime/publish":
			var req pfclient.RealtimePushRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.realtimeEvents = append(mp.realtimeEvents, req)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/pay/v1/refunds":
			var req PayRefundRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mp.payRefunds = append(mp.payRefunds, req)
			if mp.failPay {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "upstream payment refund failed"})
				return
			}
			_ = json.NewEncoder(w).Encode(PayRefundResult{
				RefundNo:        fmt.Sprintf("RF-%d", len(mp.payRefunds)),
				OrderNo:         req.OrderNo,
				MchRefundNo:     req.MchRefundNo,
				Amount:          req.Amount,
				State:           "SUCCESS",
				ChannelRefundNo: fmt.Sprintf("CH-RF-%d", len(mp.payRefunds)),
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			mp.auditEvents = append(mp.auditEvents, ev)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/rag/query":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mp.ragQueries = append(mp.ragQueries, body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"collectionId": 42,
				"hits": []map[string]any{
					{
						"docTitle":  "SLA Refund Policy v2",
						"content":   "Undelivered units are eligible for proportional refund within 24h.",
						"score":     0.94,
						"sourceUrl": "https://docs.example.test/sla-refund-v2",
					},
				},
				"contextPrompt": "[SLA Refund Policy v2] Undelivered units are eligible for proportional refund within 24h.",
			})
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/ai/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mp.aiRequests = append(mp.aiRequests, body)
			if mp.failAI {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "ai provider unavailable"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "gpt-4o-mini-desk",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": "Hi Alice, per our SLA Refund Policy v2, we can immediately check your fulfillment progress or refund any undelivered portion.",
						},
					},
				},
			})
			return
		}

		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "mock route not found: " + r.URL.Path})
	}))
	t.Cleanup(srv.Close)
	return srv, mp
}

func setupTestEnv(t *testing.T) (*gin.Engine, *rsa.PrivateKey, *mockPlatform, *DeskConfigProvider) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := initDeskDB(db); err != nil {
		t.Fatalf("init desk db: %v", err)
	}

	srv, mp := newMockPlatformServer(t)
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  srv.URL,
		StaticToken: "test-svc-token",
	})
	cfgProv := newDeskConfigProvider(pfc)
	r := newRouter(db, pfc, cfgProv)
	return r, priv, mp, cfgProv
}

func doReq(t *testing.T, r http.Handler, method, path, token string, body any, headers ...[2]string) *httptest.ResponseRecorder {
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
	for _, h := range headers {
		req.Header.Set(h[0], h[1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode json failed (%d): %v | body=%s", w.Code, err, w.Body.String())
	}
	return out
}

func TestRoutingPresenceClaimTransferResolve(t *testing.T) {
	r, priv, mp, _ := setupTestEnv(t)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	agentATok := mintAccessJWT(t, priv, 101, "alice", "agent", 1)
	agentBTok := mintAccessJWT(t, priv, 102, "bob", "agent", 1)
	agentCTok := mintAccessJWT(t, priv, 103, "charlie", "agent", 1)
	relaySvcTok := mintServiceJWT(t, priv, "svc-relay")

	// 1. Register queue requiring "vip" skill with least_loaded routing
	w := doReq(t, r, http.MethodPost, "/api/desk/queues", adminTok, map[string]any{
		"queueKey":            "vip-support",
		"name":                "VIP Support",
		"routingStrategy":     "least_loaded",
		"requiredSkills":      []string{"vip"},
		"slaFirstResponseSec": 180,
		"slaFulfillSec":       1800,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create queue failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Agent presence & skills setup: Alice (vip, max=1), Bob (vip, max=1), Charlie (general, max=3)
	w = doReq(t, r, http.MethodPost, "/api/desk/agents/me/presence", agentATok, map[string]any{
		"status": "online", "displayName": "Alice", "skills": []string{"vip", "billing"}, "maxConcurrent": 1,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("alice presence failed: %d %s", w.Code, w.Body.String())
	}
	aliceID := int64(decodeJSON(t, w)["agent"].(map[string]any)["id"].(float64))

	w = doReq(t, r, http.MethodPost, "/api/desk/agents/me/presence", agentBTok, map[string]any{
		"status": "online", "displayName": "Bob", "skills": []string{"vip"}, "maxConcurrent": 1,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("bob presence failed: %d %s", w.Code, w.Body.String())
	}
	bobID := int64(decodeJSON(t, w)["agent"].(map[string]any)["id"].(float64))

	w = doReq(t, r, http.MethodPost, "/api/desk/agents/me/presence", agentCTok, map[string]any{
		"status": "online", "displayName": "Charlie", "skills": []string{"general"}, "maxConcurrent": 3,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("charlie presence failed: %d %s", w.Code, w.Body.String())
	}
	charlieID := int64(decodeJSON(t, w)["agent"].(map[string]any)["id"].(float64))

	// 3. First VIP inbound -> routes to Alice (least loaded, lowest ID)
	w = doReq(t, r, http.MethodPost, "/api/desk/internal/inbound", relaySvcTok, map[string]any{
		"eventType": "message.inbound", "tenantId": 1, "convNo": "CONV-VIP-1",
		"channelCode": "wx-1", "channelKind": "wechat_kf", "externalPeerId": "peer-1", "peerName": "Customer 1",
		"queueKey": "vip-support",
		"message":  map[string]any{"externalMsgId": "m-1", "text": "Need VIP help #1"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("inbound 1 failed: %d %s", w.Code, w.Body.String())
	}
	c1 := decodeJSON(t, w)["conversation"].(map[string]any)
	if int64(c1["assignedAgentId"].(float64)) != aliceID {
		t.Fatalf("expected CONV-VIP-1 assigned to Alice (%d), got %v", aliceID, c1["assignedAgentId"])
	}

	// Duplicate externalMsgId should deduplicate without changing assignment
	w = doReq(t, r, http.MethodPost, "/api/desk/internal/inbound", relaySvcTok, map[string]any{
		"eventType": "message.inbound", "tenantId": 1, "convNo": "CONV-VIP-1",
		"queueKey": "vip-support",
		"message":  map[string]any{"externalMsgId": "m-1", "text": "Need VIP help #1"},
	})
	if w.Code != http.StatusOK || decodeJSON(t, w)["deduplicated"] != true {
		t.Fatalf("expected deduplicated=true, got %d %s", w.Code, w.Body.String())
	}

	// 4. Second VIP inbound -> Alice at maxConcurrent=1, so routes to Bob (NOT Charlie who lacks vip skill)
	w = doReq(t, r, http.MethodPost, "/api/desk/internal/inbound", relaySvcTok, map[string]any{
		"eventType": "message.inbound", "tenantId": 1, "convNo": "CONV-VIP-2",
		"channelCode": "fs-1", "channelKind": "feishu", "externalPeerId": "peer-2", "peerName": "Customer 2",
		"queueKey": "vip-support",
		"message":  map[string]any{"externalMsgId": "m-2", "text": "Need VIP help #2"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("inbound 2 failed: %d %s", w.Code, w.Body.String())
	}
	c2 := decodeJSON(t, w)["conversation"].(map[string]any)
	if int64(c2["assignedAgentId"].(float64)) != bobID {
		t.Fatalf("expected CONV-VIP-2 assigned to Bob (%d), got %v", bobID, c2["assignedAgentId"])
	}

	// 5. Third VIP inbound -> Both VIP agents full -> enters Claim Pool (assignedAgentId=0, status=open)
	w = doReq(t, r, http.MethodPost, "/api/desk/internal/inbound", relaySvcTok, map[string]any{
		"eventType": "message.inbound", "tenantId": 1, "convNo": "CONV-VIP-3",
		"channelCode": "dc-1", "channelKind": "discord", "externalPeerId": "peer-3", "peerName": "Customer 3",
		"queueKey": "vip-support",
		"message":  map[string]any{"externalMsgId": "m-3", "text": "Need VIP help #3"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("inbound 3 failed: %d %s", w.Code, w.Body.String())
	}
	c3 := decodeJSON(t, w)["conversation"].(map[string]any)
	if int64(c3["assignedAgentId"].(float64)) != 0 || c3["status"] != "open" {
		t.Fatalf("expected CONV-VIP-3 in claim pool, got %+v", c3)
	}

	// 6. Atomic Claim by Charlie succeeds, competing Claim by Alice gets 409 Conflict
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-VIP-3/claim", agentCTok, map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("charlie claim failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-VIP-3/claim", agentATok, map[string]any{})
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for competing claim, got %d %s", w.Code, w.Body.String())
	}

	// 7. Transfer CONV-VIP-1 from Alice -> Charlie: Alice activeCount 1->0, Charlie activeCount 1->2
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-VIP-1/transfer", agentATok, map[string]any{
		"targetAgentId": charlieID,
		"note":          "Handing off for follow-up",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("transfer failed: %d %s", w.Code, w.Body.String())
	}

	// Verify agent active counts
	checkAgentLoad := func(expected map[int64]int) {
		t.Helper()
		resp := doReq(t, r, http.MethodGet, "/api/desk/agents", adminTok, nil)
		agents := decodeJSON(t, resp)["agents"].([]any)
		for _, item := range agents {
			m := item.(map[string]any)
			id := int64(m["id"].(float64))
			cnt := int(m["activeCount"].(float64))
			if want, ok := expected[id]; ok && cnt != want {
				t.Fatalf("agent %d activeCount = %d, want %d", id, cnt, want)
			}
		}
	}
	checkAgentLoad(map[int64]int{aliceID: 0, bobID: 1, charlieID: 2})

	// 8. Resolve CONV-VIP-1 -> Charlie activeCount decrements 2->1; idempotent second resolve keeps 1
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-VIP-1/resolve", agentCTok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-VIP-1/resolve", agentCTok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("idempotent resolve failed: %d %s", w.Code, w.Body.String())
	}
	checkAgentLoad(map[int64]int{aliceID: 0, bobID: 1, charlieID: 1})

	// Verify realtime events pushed
	mp.mu.Lock()
	rtCount := len(mp.realtimeEvents)
	mp.mu.Unlock()
	if rtCount < 5 {
		t.Fatalf("expected realtime push notifications for presence/inbound/claim/transfer/resolve, got %d", rtCount)
	}
}

func TestOmnichannelReplyInternalNoteAndAICopilot(t *testing.T) {
	r, priv, mp, _ := setupTestEnv(t)
	agentTok := mintAccessJWT(t, priv, 201, "agent1", "agent", 1)
	relaySvcTok := mintServiceJWT(t, priv, "svc-relay")

	// Inbound message
	w := doReq(t, r, http.MethodPost, "/api/desk/internal/inbound", relaySvcTok, map[string]any{
		"eventType": "message.inbound", "tenantId": 1, "convNo": "CONV-AI-1",
		"channelCode": "livechat-1", "channelKind": "livechat", "externalPeerId": "guest-9", "peerName": "Alice",
		"message": map[string]any{"externalMsgId": "in-100", "text": "What is your refund policy for undelivered units?"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("inbound failed: %d %s", w.Code, w.Body.String())
	}

	// 1. AI Copilot Draft calling mock svc-rag + svc-ai
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-AI-1/ai-draft", agentTok, map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("ai-draft failed: %d %s", w.Code, w.Body.String())
	}
	draftOut := decodeJSON(t, w)
	if draftOut["fallback"] != false || draftOut["model"] != "gpt-4o-mini-desk" {
		t.Fatalf("expected live AI draft, got %+v", draftOut)
	}
	cits := draftOut["citations"].([]any)
	if len(cits) != 1 || cits[0].(map[string]any)["sourceUrl"] != "https://docs.example.test/sla-refund-v2" {
		t.Fatalf("expected 1 RAG citation with sourceUrl, got %+v", cits)
	}

	// 2. AI Copilot deterministic fallback when svc-ai is unavailable
	mp.mu.Lock()
	mp.failAI = true
	mp.mu.Unlock()
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-AI-1/ai-draft", agentTok, map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("ai-draft fallback failed: %d %s", w.Code, w.Body.String())
	}
	fbOut := decodeJSON(t, w)
	if fbOut["fallback"] != true || !strings.Contains(fbOut["draft"].(string), "SLA Refund Policy v2") {
		t.Fatalf("expected deterministic fallback with RAG citation, got %+v", fbOut)
	}

	// 3. External reply -> dispatches to svc-relay
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-AI-1/reply", agentTok, map[string]any{
		"text": "Hello Alice, we are reviewing your order now.",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("reply failed: %d %s", w.Code, w.Body.String())
	}
	if decodeJSON(t, w)["relayDispatched"] != true {
		t.Fatalf("expected relayDispatched=true")
	}

	// 4. Internal note -> MUST NOT dispatch to svc-relay
	w = doReq(t, r, http.MethodPost, "/api/desk/conversations/CONV-AI-1/reply", agentTok, map[string]any{
		"text":           "Internal check: verify payment gateway status before issuing refund.",
		"isInternalNote": true,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("internal note failed: %d %s", w.Code, w.Body.String())
	}
	if decodeJSON(t, w)["relayDispatched"] != false {
		t.Fatalf("internal note must not dispatch to svc-relay")
	}

	mp.mu.Lock()
	defer mp.mu.Unlock()
	if len(mp.relaySends) != 1 {
		t.Fatalf("expected exactly 1 svc-relay outbound call (external reply only), got %d", len(mp.relaySends))
	}
	if mp.relaySends[0]["_path"] != "/api/relay/conversations/CONV-AI-1/send" {
		t.Fatalf("unexpected relay path: %v", mp.relaySends[0]["_path"])
	}
	if len(mp.ragQueries) < 2 || len(mp.aiRequests) < 2 {
		t.Fatalf("expected svc-rag and svc-ai calls recorded, got rag=%d ai=%d", len(mp.ragQueries), len(mp.aiRequests))
	}
}

func TestTicketsProofGateGuestTrackAndProportionalRefund(t *testing.T) {
	r, priv, mp, cfgProv := setupTestEnv(t)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// 1. Create fulfillment ticket (10 units, $100.00 = 10000 cents)
	w := doReq(t, r, http.MethodPost, "/api/desk/tickets", adminTok, map[string]any{
		"title":        "Enterprise Provisioning Pack",
		"orderNo":      "ORD-9001",
		"payOrderNo":   "PAY-9001",
		"customerName": "Bob",
		"totalUnits":   10,
		"totalCents":   10000,
		"currency":     "USD",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create ticket failed: %d %s", w.Code, w.Body.String())
	}
	created := decodeJSON(t, w)
	ticketNo := created["ticket"].(map[string]any)["ticketNo"].(string)
	guestToken := created["guestAccessToken"].(string)
	if guestToken == "" {
		t.Fatalf("expected non-empty guestAccessToken")
	}

	// 2. Proof Gate MUST block deliver before any proof is attached (400)
	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+ticketNo+"/deliver", adminTok, map[string]any{})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Proof Gate rejection, got %d %s", w.Code, w.Body.String())
	}
	if decodeJSON(t, w)["code"] != "PROOF_REQUIRED" {
		t.Fatalf("expected PROOF_REQUIRED code")
	}

	// 3. Attach svc-file proof -> Deliver succeeds
	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+ticketNo+"/proofs", adminTok, map[string]any{
		"fileId":  7788,
		"fileUrl": "https://files.example.test/proof-7788.png",
		"caption": "Completion receipt",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("attach proof failed: %d %s", w.Code, w.Body.String())
	}

	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+ticketNo+"/deliver", adminTok, map[string]any{"note": "Done"})
	if w.Code != http.StatusOK {
		t.Fatalf("deliver after proof failed: %d %s", w.Code, w.Body.String())
	}

	// 4. Public guest tracking (no JWT required) + invalid token returns 404
	w = doReq(t, r, http.MethodGet, "/api/desk/public/track/invalid-token-000000000000", "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid guest token, got %d", w.Code)
	}

	w = doReq(t, r, http.MethodGet, "/api/desk/public/track/"+guestToken, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("public track failed: %d %s", w.Code, w.Body.String())
	}
	trackBody := decodeJSON(t, w)
	if trackBody["ticket"].(map[string]any)["status"] != "delivered" {
		t.Fatalf("expected status=delivered on public track, got %+v", trackBody["ticket"])
	}
	if len(trackBody["proofs"].([]any)) != 1 {
		t.Fatalf("expected 1 proof on public track")
	}

	// Customer confirms delivery -> ticket transitions to closed
	w = doReq(t, r, http.MethodPost, "/api/desk/public/track/"+guestToken+"/confirm", "", map[string]any{"note": "Looks great!"})
	if w.Code != http.StatusOK {
		t.Fatalf("public confirm failed: %d %s", w.Code, w.Body.String())
	}
	if decodeJSON(t, w)["ticket"].(map[string]any)["status"] != "closed" {
		t.Fatalf("expected status=closed after confirm")
	}

	// 5. Partial delivery (3/10 units) -> Proportional refund computes 70% = 7000 cents -> calls svc-pay & svc-audit
	w = doReq(t, r, http.MethodPost, "/api/desk/tickets", adminTok, map[string]any{
		"title":      "Batch Fulfillment 10 Units",
		"orderNo":    "ORD-9002",
		"payOrderNo": "PAY-9002",
		"totalUnits": 10,
		"totalCents": 10000,
		"currency":   "USD",
	})
	tk2 := decodeJSON(t, w)["ticket"].(map[string]any)["ticketNo"].(string)

	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tk2+"/progress", adminTok, map[string]any{
		"deliveredUnits": 3,
		"note":           "Completed 3 of 10 units before customer requested cancellation",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("progress update failed: %d %s", w.Code, w.Body.String())
	}

	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tk2+"/refund", adminTok, map[string]any{
		"reason": "Customer cancelled remaining 7 units",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("proportional refund failed: %d %s", w.Code, w.Body.String())
	}
	refBody := decodeJSON(t, w)
	if int64(refBody["refundCents"].(float64)) != 7000 || refBody["proportional"] != true {
		t.Fatalf("expected proportional refundCents=7000, got %+v", refBody)
	}
	if refBody["ticket"].(map[string]any)["status"] != "refunded" {
		t.Fatalf("expected ticket status=refunded")
	}

	mp.mu.Lock()
	payRefunds := append([]PayRefundRequest(nil), mp.payRefunds...)
	audits := append([]pfclient.AuditEvent(nil), mp.auditEvents...)
	mp.mu.Unlock()

	if len(payRefunds) != 1 || payRefunds[0].OrderNo != "PAY-9002" || payRefunds[0].Amount != 7000 {
		t.Fatalf("expected svc-pay refund for PAY-9002 amount 7000, got %+v", payRefunds)
	}
	if payRefunds[0].MchRefundNo != fmt.Sprintf("desk-%s-7000", tk2) {
		t.Fatalf("expected deterministic mchRefundNo desk-%s-7000, got %q", tk2, payRefunds[0].MchRefundNo)
	}
	foundRefundAudit := false
	for _, ev := range audits {
		if ev.Action == "desk.ticket.refund" && ev.Target == tk2 {
			foundRefundAudit = true
			break
		}
	}
	if !foundRefundAudit {
		t.Fatalf("expected svc-audit event for desk.ticket.refund on %s, got %+v", tk2, audits)
	}

	// 6. Dynamic svc-config toggle: disable require_proof_on_deliver -> deliver succeeds without proof
	mp.mu.Lock()
	mp.configs["desk.require_proof_on_deliver"] = "false"
	mp.configVer++
	mp.mu.Unlock()
	cfgProv.Invalidate()

	w = doReq(t, r, http.MethodPost, "/api/desk/tickets", adminTok, map[string]any{
		"title": "Relaxed Proof Ticket", "totalUnits": 1, "totalCents": 500,
	})
	tk3 := decodeJSON(t, w)["ticket"].(map[string]any)["ticketNo"].(string)

	w = doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tk3+"/deliver", adminTok, map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("expected deliver to succeed when svc-config disables proof gate, got %d %s", w.Code, w.Body.String())
	}
}

func TestMultiTenantIsolationAndInertiaConsole(t *testing.T) {
	r, priv, _, _ := setupTestEnv(t)
	t1Tok := mintAccessJWT(t, priv, 10, "t1admin", "admin", 1)
	t2Tok := mintAccessJWT(t, priv, 20, "t2admin", "admin", 2)

	// Tenant 1 creates a ticket
	w := doReq(t, r, http.MethodPost, "/api/desk/tickets", t1Tok, map[string]any{
		"title": "Tenant 1 Secret Ticket", "totalUnits": 5, "totalCents": 2500,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("tenant 1 ticket create failed: %d", w.Code)
	}
	t1TicketNo := decodeJSON(t, w)["ticket"].(map[string]any)["ticketNo"].(string)

	// Tenant 2 MUST NOT see Tenant 1's ticket in list or detail
	w = doReq(t, r, http.MethodGet, "/api/desk/tickets", t2Tok, nil)
	if len(decodeJSON(t, w)["tickets"].([]any)) != 0 {
		t.Fatalf("multi-tenant leak: tenant 2 listed tenant 1 tickets")
	}
	w = doReq(t, r, http.MethodGet, "/api/desk/tickets/"+t1TicketNo, t2Tok, nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("multi-tenant leak: tenant 2 accessed tenant 1 ticket (%d)", w.Code)
	}

	// Inertia /console HTML initial render
	w = doReq(t, r, http.MethodGet, "/api/desk/console", t1Tok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("console HTML render failed: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Type"), "text/html") || !strings.Contains(w.Body.String(), "Console/Index") {
		t.Fatalf("expected Inertia HTML page for Console/Index")
	}

	// Inertia /console X-Inertia JSON partial/full visit
	w = doReq(t, r, http.MethodGet, "/api/desk/console", t1Tok, nil, [2]string{"X-Inertia", "true"})
	if w.Code != http.StatusOK {
		t.Fatalf("console Inertia JSON failed: %d %s", w.Code, w.Body.String())
	}
	page := decodeJSON(t, w)
	if page["component"] != "Console/Index" {
		t.Fatalf("expected Inertia component Console/Index, got %v", page["component"])
	}
	propsMap := page["props"].(map[string]any)
	if len(propsMap["tickets"].([]any)) != 1 {
		t.Fatalf("expected 1 ticket in tenant 1 console props")
	}
}

func TestDeskRBACAndDoubleRefundGuard(t *testing.T) {
	r, priv, mp, _ := setupTestEnv(t)
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	agentTok := mintAccessJWT(t, priv, 10, "agent", "agent", 1)
	userTok := mintAccessJWT(t, priv, 99, "customer", "user", 1)

	w := doReq(t, r, http.MethodPost, "/api/desk/tickets", adminTok, map[string]any{
		"title":      "Double Refund Race Ticket",
		"orderNo":    "ORD-RACE-1",
		"payOrderNo": "PAY-RACE-1",
		"totalUnits": 4,
		"totalCents": 10000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create ticket failed: %d", w.Code)
	}
	tkNo := decodeJSON(t, w)["ticket"].(map[string]any)["ticketNo"].(string)

	// Unprivileged customer blocked from viewing tickets or triggering refunds
	if rw := doReq(t, r, http.MethodGet, "/api/desk/tickets", userTok, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on GET /tickets, got %d", rw.Code)
	}
	if rw := doReq(t, r, http.MethodGet, "/api/desk/tickets/"+tkNo, userTok, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on GET /tickets/:ticketNo, got %d", rw.Code)
	}
	if rw := doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tkNo+"/refund", userTok, map[string]any{"reason": "hack"}); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on POST /refund, got %d", rw.Code)
	}
	// Desk agent can read tickets, but /refund is strictly admin-only!
	if rw := doReq(t, r, http.MethodGet, "/api/desk/tickets/"+tkNo, agentTok, nil); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for role=agent on GET /tickets/:ticketNo, got %d", rw.Code)
	}
	if rw := doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tkNo+"/refund", agentTok, map[string]any{"reason": "agent try"}); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=agent on POST /refund, got %d", rw.Code)
	}

	// Concurrent double-refund race: two simultaneous 8000-cent refund requests on a 10000-cent ticket
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rw := doReq(t, r, http.MethodPost, "/api/desk/tickets/"+tkNo+"/refund", adminTok, map[string]any{
				"refundCents": 8000,
				"reason":      "concurrent test",
			})
			codes[idx] = rw.Code
		}()
	}
	wg.Wait()

	okCount := 0
	for _, code := range codes {
		if code == http.StatusOK {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 concurrent refund to succeed (preventing over-refund), got codes=%v", codes)
	}
	mp.mu.Lock()
	defer mp.mu.Unlock()
	if len(mp.payRefunds) != 1 || mp.payRefunds[0].Amount != 8000 || mp.payRefunds[0].MchRefundNo != fmt.Sprintf("desk-%s-8000", tkNo) {
		t.Fatalf("expected single idempotent pay refund of 8000, got %+v", mp.payRefunds)
	}
}
