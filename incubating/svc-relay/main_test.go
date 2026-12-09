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
	t.Setenv("RELAY_LIVECHAT_SECRET", "test-livechat-hmac-secret-0123456789")
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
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

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string, scopes ...string) string {
	t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"relay.read", "relay.write", "relay.send"}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"scopes":    scopes,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func newTestServer(t *testing.T, pfc *pfclient.Client) *server {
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

func doReq(t *testing.T, r http.Handler, method, path, token string, body any, extraHeaders ...[2]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, h := range extraHeaders {
		req.Header.Set(h[0], h[1])
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON failed (status=%d body=%s): %v", rec.Code, rec.Body.String(), err)
	}
	return out
}

// ── Test 1: Channel CRUD & Fail-Closed Tenant Isolation ─────────────

func TestChannelCRUDAndTenantIsolation(t *testing.T) {
	priv := setupTestRSA(t)
	srv := newTestServer(t, nil)
	r := srv.router()

	t1Tok := mintAccessJWT(t, priv, 1, "alice", "admin", 1)
	t2Tok := mintAccessJWT(t, priv, 2, "bob", "admin", 2)

	// Unauthenticated blocked
	if rec := doReq(t, r, http.MethodGet, "/api/relay/channels", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Tenant 1 creates channel
	rec := doReq(t, r, http.MethodPost, "/api/relay/channels", t1Tok, map[string]any{
		"channelCode":       "kf_main",
		"name":              "Tenant1 KF",
		"kind":              "wechat_kf",
		"connectAppKey":     "wecom_kf_1",
		"externalAccountId": "wk_tenant1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create channel expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Duplicate channelCode within same tenant -> 409
	rec = doReq(t, r, http.MethodPost, "/api/relay/channels", t1Tok, map[string]any{
		"channelCode": "kf_main",
		"name":        "Duplicate",
		"kind":        "wechat_kf",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate channelCode, got %d", rec.Code)
	}

	// Tenant 2 cannot see Tenant 1's channel and can reuse the same channelCode independently
	rec = doReq(t, r, http.MethodGet, "/api/relay/channels", t2Tok, nil)
	m := decodeMap(t, rec)
	if chs, _ := m["channels"].([]any); len(chs) != 0 {
		t.Fatalf("tenant 2 leaked tenant 1 channels: %v", chs)
	}
	rec = doReq(t, r, http.MethodGet, "/api/relay/channels/kf_main", t2Tok, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant GET channel, got %d", rec.Code)
	}
	rec = doReq(t, r, http.MethodPost, "/api/relay/channels", t2Tok, map[string]any{
		"channelCode": "kf_main",
		"name":        "Tenant2 Sandbox",
		"kind":        "sandbox",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("tenant 2 create same channelCode expected 201, got %d", rec.Code)
	}

	// Tenant 1 updates & deletes its own channel without touching Tenant 2
	rec = doReq(t, r, http.MethodPatch, "/api/relay/channels/kf_main", t1Tok, map[string]any{
		"name":    "Tenant1 KF Updated",
		"enabled": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch channel expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	upd := decodeMap(t, rec)["channel"].(map[string]any)
	if upd["name"] != "Tenant1 KF Updated" || upd["enabled"] != false {
		t.Fatalf("unexpected updated channel: %v", upd)
	}

	if rec = doReq(t, r, http.MethodDelete, "/api/relay/channels/kf_main", t1Tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete channel expected 200, got %d", rec.Code)
	}
	// Tenant 2's channel still exists
	if rec = doReq(t, r, http.MethodGet, "/api/relay/channels/kf_main", t2Tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("tenant 2 channel should still exist, got %d", rec.Code)
	}
}

// ── Test 2: WeChat KF Connector Event -> sync_msg -> Dedup -> Cursor -> Forward to svc-desk -> Send ──

func TestWeChatKFSyncDedupForwardAndSend(t *testing.T) {
	priv := setupTestRSA(t)

	var (
		mu              sync.Mutex
		syncCalls       int
		lastSyncCursor  string
		sendCalls       []map[string]any
		deskReceived    []map[string]any
		realtimeEvents  []map[string]any
	)

	// Mock downstream svc-desk
	deskSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		deskReceived = append(deskReceived, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"ticketNo":"TK-1001"}`))
	}))
	defer deskSrv.Close()

	// Mock PlatFarm gateway hosting svc-connect, svc-realtime, svc-config, svc-audit
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/config/watch":
			_, _ = w.Write([]byte(`{"changed":true,"version":1,"configs":{"livechat_hmac_secret":"cfg-secret-999"}}`))
		case r.URL.Path == "/api/realtime/publish":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			realtimeEvents = append(realtimeEvents, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/audit/events":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/desk/internal/inbound":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			deskReceived = append(deskReceived, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"ticketNo":"TK-1001"}`))
		case r.URL.Path == "/api/connect/apps/wecom_kf/proxy":
			var proxyIn struct {
				Method string         `json:"method"`
				Path   string         `json:"path"`
				Body   map[string]any `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&proxyIn)
			switch proxyIn.Path {
			case "/cgi-bin/kf/sync_msg":
				mu.Lock()
				syncCalls++
				callNum := syncCalls
				lastSyncCursor, _ = proxyIn.Body["cursor"].(string)
				mu.Unlock()

				// Return two messages on call 1, and repeat one message + add 1 new message on call 2 to verify dedup & cursor advance.
				if callNum == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": 200,
						"body": map[string]any{
							"errcode":     0,
							"errmsg":      "ok",
							"next_cursor": "CUR_001",
							"has_more":    0,
							"msg_list": []map[string]any{
								{
									"msgid":           "wxkf_msg_1",
									"open_kfid":       "wk_shop_1",
									"external_userid": "wm_cust_alice",
									"origin":          3,
									"msgtype":         "text",
									"text":            map[string]any{"content": "你好，请问订单什么时候发货？"},
								},
							},
						},
					})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": 200,
						"body": map[string]any{
							"errcode":     0,
							"errmsg":      "ok",
							"next_cursor": "CUR_002",
							"has_more":    0,
							"msg_list": []map[string]any{
								{
									"msgid":           "wxkf_msg_1", // duplicate!
									"open_kfid":       "wk_shop_1",
									"external_userid": "wm_cust_alice",
									"origin":          3,
									"msgtype":         "text",
									"text":            map[string]any{"content": "你好，请问订单什么时候发货？"},
								},
								{
									"msgid":           "wxkf_msg_2",
									"open_kfid":       "wk_shop_1",
									"external_userid": "wm_cust_alice",
									"origin":          3,
									"msgtype":         "text",
									"text":            map[string]any{"content": "订单号是 ORD-888"},
								},
							},
						},
					})
				}
			case "/cgi-bin/kf/send_msg":
				mu.Lock()
				sendCalls = append(sendCalls, proxyIn.Body)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200,
					"body":   map[string]any{"errcode": 0, "errmsg": "ok", "msgid": "wxkf_out_99"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gwSrv.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  gwSrv.URL,
		StaticToken: "svc-tok-test",
	})
	srv := newTestServer(t, pfc)
	r := srv.router()

	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	svcTok := mintServiceJWT(t, priv, "svc-connect")

	// Create WeChat KF channel
	rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
		"channelCode":       "kf_shop",
		"name":              "商城微信客服",
		"kind":              "wechat_kf",
		"connectAppKey":     "wecom_kf",
		"externalAccountId": "wk_shop_1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create kf channel failed: %d %s", rec.Code, rec.Body.String())
	}

	_ = deskSrv
	// Create forward rule pointing to internal gateway route /api/desk/internal/inbound
	rec = doReq(t, r, http.MethodPost, "/api/relay/rules", adminTok, map[string]any{
		"name":           "Forward KF to Desk",
		"channelPattern": "kind:wechat_kf",
		"eventType":      "message.inbound",
		"targetUrl":      "/api/desk/internal/inbound",
		"authMode":       "service_token",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create rule failed: %d %s", rec.Code, rec.Body.String())
	}

	// 1st connector event: kf_msg_or_event -> pulls CUR_001 -> ingests wxkf_msg_1 -> forwards to svc-desk
	rec = doReq(t, r, http.MethodPost, "/api/relay/internal/connector-event", svcTok, map[string]any{
		"eventId":   "ev_kf_1",
		"tenantId":  1,
		"appKey":    "wecom_kf",
		"provider":  "wecom",
		"eventType": "event.kf_msg_or_event",
		"payload": map[string]any{
			"Event":    "kf_msg_or_event",
			"OpenKfId": "wk_shop_1",
			"Token":    "ENC_KF_TOKEN_1",
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("connector-event 1 failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2nd sync (repeat pull): receives CUR_001, deduplicates wxkf_msg_1, ingests wxkf_msg_2, advances cursor to CUR_002
	rec = doReq(t, r, http.MethodPost, "/api/relay/channels/kf_shop/sync-kf", adminTok, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync-kf 2 failed: %d %s", rec.Code, rec.Body.String())
	}
	syncOut := decodeMap(t, rec)["result"].(map[string]any)
	if int(syncOut["duplicates"].(float64)) != 1 || int(syncOut["ingested"].(float64)) != 1 {
		t.Fatalf("expected 1 duplicate + 1 ingested on 2nd pull, got %v", syncOut)
	}
	if syncOut["nextCursor"] != "CUR_002" {
		t.Fatalf("expected nextCursor CUR_002, got %v", syncOut["nextCursor"])
	}

	mu.Lock()
	if lastSyncCursor != "CUR_001" {
		mu.Unlock()
		t.Fatalf("expected 2nd sync_msg call to send cursor CUR_001, got %q", lastSyncCursor)
	}
	if len(deskReceived) != 2 {
		mu.Unlock()
		t.Fatalf("expected exactly 2 forwarded messages to svc-desk (deduped), got %d", len(deskReceived))
	}
	firstDesk := deskReceived[0]
	mu.Unlock()

	if firstDesk["eventType"] != "message.inbound" || firstDesk["channelKind"] != "wechat_kf" || firstDesk["externalPeerId"] != "wm_cust_alice" {
		t.Fatalf("unexpected forward payload to svc-desk: %v", firstDesk)
	}
	convNo, _ := firstDesk["convNo"].(string)
	if convNo == "" {
		t.Fatalf("missing convNo in forward payload")
	}

	// Verify channel cursor persisted
	rec = doReq(t, r, http.MethodGet, "/api/relay/channels/kf_shop", adminTok, nil)
	chData := decodeMap(t, rec)["channel"].(map[string]any)
	if chData["cursorToken"] != "CUR_002" {
		t.Fatalf("expected persisted cursorToken CUR_002, got %v", chData["cursorToken"])
	}

	// Send outbound reply via canonical conversation send endpoint -> dispatches to /cgi-bin/kf/send_msg
	rec = doReq(t, r, http.MethodPost, "/api/relay/conversations/"+convNo+"/send", adminTok, map[string]any{
		"msgType":    "text",
		"text":       "您好，ORD-888 已打包，预计今日发出！",
		"senderName": "客服小王",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("send kf reply failed: %d %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	if len(sendCalls) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 kf/send_msg call, got %d", len(sendCalls))
	}
	sc := sendCalls[0]
	mu.Unlock()
	if sc["touser"] != "wm_cust_alice" || sc["open_kfid"] != "wk_shop_1" {
		t.Fatalf("unexpected kf/send_msg payload: %v", sc)
	}

	// Forward logs recorded
	rec = doReq(t, r, http.MethodGet, "/api/relay/forward-logs?convNo="+convNo, adminTok, nil)
	logs := decodeMap(t, rec)["logs"].([]any)
	if len(logs) != 2 {
		t.Fatalf("expected 2 forward logs, got %d", len(logs))
	}
	_ = realtimeEvents
}

// ── Test 3: Feishu & Discord Inbound Normalization + Outbound Dispatch ──

func TestFeishuAndDiscordInboundOutbound(t *testing.T) {
	priv := setupTestRSA(t)

	var (
		mu          sync.Mutex
		feishuCalls []map[string]any
		discordCalls []map[string]any
	)

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/connect/apps/fs_bot/actions/feishu-message":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			feishuCalls = append(feishuCalls, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":200,"body":{"code":0,"data":{"message_id":"om_out_1"}}}`))
		case "/api/connect/apps/dc_bot/actions/discord-message":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			discordCalls = append(discordCalls, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":200,"body":{"id":"dc_out_1"}}`))
		case "/api/realtime/publish", "/api/audit/events":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/config/watch":
			_, _ = w.Write([]byte(`{"changed":false,"version":0,"configs":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gwSrv.Close()

	pfc := pfclient.New(pfclient.Config{GatewayURL: gwSrv.URL, StaticToken: "svc-tok"})
	srv := newTestServer(t, pfc)
	r := srv.router()

	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	svcTok := mintServiceJWT(t, priv, "svc-connect")

	// Register Feishu & Discord channels
	for _, ch := range []map[string]any{
		{"channelCode": "feishu_support", "name": "飞书工单群", "kind": "feishu", "connectAppKey": "fs_bot"},
		{"channelCode": "discord_help", "name": "Discord 社区", "kind": "discord", "connectAppKey": "dc_bot"},
	} {
		if rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, ch); rec.Code != http.StatusCreated {
			t.Fatalf("create channel %v failed: %d %s", ch["channelCode"], rec.Code, rec.Body.String())
		}
	}

	// Feishu inbound im.message.receive_v1
	rec := doReq(t, r, http.MethodPost, "/api/relay/internal/connector-event", svcTok, map[string]any{
		"eventId":   "fs_ev_1",
		"tenantId":  1,
		"appKey":    "fs_bot",
		"provider":  "feishu",
		"eventType": "im.message.receive_v1",
		"payload": map[string]any{
			"event": map[string]any{
				"sender": map[string]any{
					"sender_id": map[string]any{"open_id": "ou_feishu_user_1"},
				},
				"message": map[string]any{
					"message_id":   "om_in_101",
					"chat_id":      "oc_chat_888",
					"message_type": "text",
					"content":      `{"text":"飞书测试问题：如何重置密码？"}`,
				},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feishu inbound failed: %d %s", rec.Code, rec.Body.String())
	}
	fsRes := decodeMap(t, rec)
	fsConvNo := fsRes["convNo"].(string)
	fsMsg := fsRes["message"].(map[string]any)
	if fsMsg["text"] != "飞书测试问题：如何重置密码？" {
		t.Fatalf("expected parsed Feishu text, got %v", fsMsg["text"])
	}

	// Send Feishu reply
	rec = doReq(t, r, http.MethodPost, "/api/relay/conversations/"+fsConvNo+"/send", adminTok, map[string]any{
		"msgType": "text",
		"text":    "请前往个人设置页面点击重置密码。",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feishu send failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(feishuCalls) != 1 || feishuCalls[0]["receive_id"] != "oc_chat_888" || feishuCalls[0]["receive_id_type"] != "chat_id" {
		mu.Unlock()
		t.Fatalf("unexpected feishu action call: %v", feishuCalls)
	}
	mu.Unlock()

	// Discord inbound MESSAGE_CREATE
	rec = doReq(t, r, http.MethodPost, "/api/relay/internal/connector-event", svcTok, map[string]any{
		"eventId":   "dc_ev_1",
		"tenantId":  1,
		"appKey":    "dc_bot",
		"provider":  "discord",
		"eventType": "MESSAGE_CREATE",
		"payload": map[string]any{
			"id":         "1234567890",
			"channel_id": "9988776655",
			"content":    "Hello from Discord!",
			"author": map[string]any{
				"id":          "u_discord_42",
				"username":    "gamer42",
				"global_name": "Gamer 42",
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("discord inbound failed: %d %s", rec.Code, rec.Body.String())
	}
	dcRes := decodeMap(t, rec)
	dcConvNo := dcRes["convNo"].(string)
	dcMsg := dcRes["message"].(map[string]any)
	if dcMsg["text"] != "Hello from Discord!" || dcMsg["senderName"] != "Gamer 42" {
		t.Fatalf("unexpected discord normalized message: %v", dcMsg)
	}

	// Send Discord reply
	rec = doReq(t, r, http.MethodPost, "/api/relay/conversations/"+dcConvNo+"/send", adminTok, map[string]any{
		"msgType": "text",
		"text":    "Welcome Gamer 42!",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("discord send failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(discordCalls) != 1 || discordCalls[0]["channel_id"] != "9988776655" || discordCalls[0]["content"] != "Welcome Gamer 42!" {
		mu.Unlock()
		t.Fatalf("unexpected discord action call: %v", discordCalls)
	}
	mu.Unlock()
}

// ── Test 4: Public LiveChat Widget + HMAC Session Guard + Desk Forward + Realtime Push ──

func TestPublicLiveChatFlowAndHMACGuard(t *testing.T) {
	priv := setupTestRSA(t)

	var (
		mu           sync.Mutex
		deskPayloads []map[string]any
		rtPushes     []map[string]any
	)

	deskSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		deskPayloads = append(deskPayloads, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer deskSrv.Close()

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/realtime/publish":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			rtPushes = append(rtPushes, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/config/watch":
			_, _ = w.Write([]byte(`{"changed":true,"version":2,"configs":{"livechat_hmac_secret":"svc-config-livechat-secret"}}`))
		case "/api/audit/events":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gwSrv.Close()

	pfc := pfclient.New(pfclient.Config{GatewayURL: gwSrv.URL, StaticToken: "svc-tok"})
	srv := newTestServer(t, pfc)
	r := srv.router()
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// 1. Public widget.js (no JWT)
	rec := doReq(t, r, http.MethodGet, "/api/relay/public/widget.js", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || !strings.Contains(rec.Body.String(), "data-channel") {
		t.Fatalf("unexpected widget.js response: status=%d ct=%s", rec.Code, rec.Header().Get("Content-Type"))
	}

	// Setup livechat channel + forward rule to svc-desk
	if rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
		"channelCode": "web_support",
		"name":        "官网在线客服",
		"kind":        "livechat",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create livechat channel failed: %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodPost, "/api/relay/rules", adminTok, map[string]any{
		"name":           "LiveChat to Desk",
		"channelPattern": "web_support",
		"eventType":      "message.inbound",
		"targetUrl":      deskSrv.URL + "/api/desk/internal/inbound",
		"authMode":       "hmac",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create livechat rule failed: %d", rec.Code)
	}

	// 2. Create two distinct visitor sessions (no PlatFarm JWT)
	rec1 := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode": "web_support",
		"visitorId":   "vis_alice",
		"visitorName": "Alice",
	})
	if rec1.Code != http.StatusOK {
		t.Fatalf("livechat session 1 failed: %d %s", rec1.Code, rec1.Body.String())
	}
	sess1 := decodeMap(t, rec1)
	conv1 := sess1["convNo"].(string)
	tok1 := sess1["sessionToken"].(string)
	if sess1["realtimeTopic"] != "livechat:"+conv1 {
		t.Fatalf("unexpected realtimeTopic: %v", sess1["realtimeTopic"])
	}

	rec2 := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode": "web_support",
		"visitorId":   "vis_bob",
		"visitorName": "Bob",
	})
	sess2 := decodeMap(t, rec2)
	conv2 := sess2["convNo"].(string)
	tok2 := sess2["sessionToken"].(string)

	// 3. HMAC Token Guards: reject missing, tampered, and wrong-conversation token
	if rec := doReq(t, r, http.MethodGet, "/api/relay/public/livechat/messages?convNo="+conv1, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without livechat token, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/api/relay/public/livechat/messages?convNo="+conv1, "", nil, [2]string{"X-LiveChat-Token", tok1 + "tamper"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with tampered token, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/api/relay/public/livechat/messages?convNo="+conv1, "", nil, [2]string{"X-LiveChat-Token", tok2}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when using conv2 token on conv1, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/messages", "", map[string]any{
		"convNo": conv2,
		"text":   "cross-conv attempt",
	}, [2]string{"X-LiveChat-Token", tok1}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on cross-conv POST, got %d", rec.Code)
	}

	// 4. Visitor posts message -> forwards to svc-desk + pushes svc-realtime
	rec = doReq(t, r, http.MethodPost, "/api/relay/public/livechat/messages", "", map[string]any{
		"convNo":      conv1,
		"text":        "Hi, I need help with billing!",
		"clientMsgId": "lc_client_1",
	}, [2]string{"X-LiveChat-Token", tok1})
	if rec.Code != http.StatusOK {
		t.Fatalf("livechat post message failed: %d %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	if len(deskPayloads) != 1 || deskPayloads[0]["convNo"] != conv1 {
		mu.Unlock()
		t.Fatalf("expected livechat message forwarded to svc-desk, got %v", deskPayloads)
	}
	mu.Unlock()

	// 5. Agent replies via /conversations/:convNo/send -> pushes svc-realtime topic livechat:<convNo>
	rec = doReq(t, r, http.MethodPost, "/api/relay/conversations/"+conv1+"/send", adminTok, map[string]any{
		"msgType":    "text",
		"text":       "Sure Alice, let me check your invoice!",
		"senderName": "Support Agent",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("agent reply to livechat failed: %d %s", rec.Code, rec.Body.String())
	}

	// Verify visitor can read both messages via valid HMAC token
	rec = doReq(t, r, http.MethodGet, "/api/relay/public/livechat/messages?convNo="+conv1+"&token="+tok1, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("visitor get messages failed: %d %s", rec.Code, rec.Body.String())
	}
	msgs := decodeMap(t, rec)["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages in livechat thread, got %d", len(msgs))
	}

	// Verify svc-realtime received outbound push on livechat:<conv1>
	mu.Lock()
	foundLiveChatOutbound := false
	for _, p := range rtPushes {
		if p["topic"] == "livechat:"+conv1 && p["event"] == "message.outbound" {
			foundLiveChatOutbound = true
			break
		}
	}
	mu.Unlock()
	if !foundLiveChatOutbound {
		t.Fatalf("expected svc-realtime push on topic livechat:%s event=message.outbound, got %v", conv1, rtPushes)
	}
}

// ── Test 5: Inertia /api/relay/console HTML & JSON Render ───────────

func TestInertiaConsoleHTMLAndJSON(t *testing.T) {
	priv := setupTestRSA(t)
	srv := newTestServer(t, nil)
	r := srv.router()
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// Unauthenticated -> 401
	if rec := doReq(t, r, http.MethodGet, "/api/relay/console", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated console, got %d", rec.Code)
	}

	// Initial full HTML render
	rec := doReq(t, r, http.MethodGet, "/api/relay/console", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("console HTML expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Console/Index") || !strings.Contains(body, "/platform/ui/v1/pf-ui.js") {
		t.Fatalf("console HTML missing Inertia page or pf-ui head: %s", body[:min(len(body), 400)])
	}

	// Inertia XHR JSON render
	rec = doReq(t, r, http.MethodGet, "/api/relay/console", adminTok, nil, [2]string{"X-Inertia", "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("console JSON expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	page := decodeMap(t, rec)
	if page["component"] != "Console/Index" {
		t.Fatalf("expected component Console/Index, got %v", page["component"])
	}
	props, _ := page["props"].(map[string]any)
	for _, key := range []string{"auth", "relayConfig", "channels", "conversations", "rules", "forwardLogs"} {
		if _, exists := props[key]; !exists {
			t.Fatalf("console props missing %q", key)
		}
	}
}

func TestSecurityLiveChatHijackRBACSecretRedactionAndSSRF(t *testing.T) {
	priv := setupTestRSA(t)
	srv := newTestServer(t, nil)
	r := srv.router()

	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)
	opTok := mintAccessJWT(t, priv, 2, "op", "operator", 1)
	userTok := mintAccessJWT(t, priv, 3, "enduser", "user", 1)

	// 1. RBAC: unprivileged role="user" blocked from /api/relay/* user routes
	if rec := doReq(t, r, http.MethodGet, "/api/relay/channels", userTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on GET /channels, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/api/relay/conversations", userTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on GET /conversations, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodPost, "/api/relay/channels", opTok, map[string]any{
		"channelCode": "op_try",
		"kind":        "sandbox",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=operator on POST /channels, got %d", rec.Code)
	}

	// 2. Secret Redaction in GET /api/relay/channels & GET /api/relay/channels/:code
	const whSecret = "super_outbound_secret_xyz"
	rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
		"channelCode": "wh_sec",
		"name":        "Webhook Channel",
		"kind":        "webhook",
		"config": map[string]any{
			"outboundUrl":    "https://hooks.example.com/out",
			"outboundSecret": whSecret,
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create webhook channel failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), whSecret) {
		t.Fatalf("POST /channels leaked outboundSecret: %s", rec.Body.String())
	}
	listRec := doReq(t, r, http.MethodGet, "/api/relay/channels", opTok, nil)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), whSecret) || !strings.Contains(listRec.Body.String(), "********") {
		t.Fatalf("GET /channels must redact outboundSecret to ********: %d %s", listRec.Code, listRec.Body.String())
	}

	// 3. Anonymous LiveChat Session Hijack Prevention
	_ = doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
		"channelCode": "lc_sec",
		"kind":        "livechat",
	})
	s1 := decodeMap(t, doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode": "lc_sec",
		"visitorId":   "attacker_supplied_id",
	}))
	vid1, _ := s1["visitorId"].(string)
	conv1, _ := s1["convNo"].(string)
	tok1, _ := s1["sessionToken"].(string)
	if !strings.HasPrefix(vid1, "visitor_") || len(vid1) != len("visitor_")+32 {
		t.Fatalf("expected server-generated visitor_<32hex>, got %q", vid1)
	}
	// Attacker tries to resume s1 by supplying bare visitorId without sessionToken -> MUST get a fresh visitorId & convNo!
	sHijack := decodeMap(t, doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode": "lc_sec",
		"visitorId":   vid1,
	}))
	if sHijack["visitorId"] == vid1 || sHijack["convNo"] == conv1 {
		t.Fatalf("P0 LiveChat session hijack! Bare visitorId resumed existing session: %v", sHijack)
	}
	// Legitimate caller supplying valid HMAC sessionToken resumes bound visitorId & convNo!
	sResume := decodeMap(t, doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode":  "lc_sec",
		"sessionToken": tok1,
	}))
	if sResume["visitorId"] != vid1 || sResume["convNo"] != conv1 {
		t.Fatalf("expected valid sessionToken to resume %s/%s, got %v", vid1, conv1, sResume)
	}

	// 4. SSRF & External service_token Leak Prevention
	if rec := doReq(t, r, http.MethodPost, "/api/relay/rules", adminTok, map[string]any{
		"targetUrl": "https://hooks.example.com/fwd",
		"authMode":  "service_token",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when setting service_token on external forward rule, got %d", rec.Code)
	}
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badURL := range []string{"http://169.254.169.254/latest/meta-data", "http://auth:8080/internal", "http://127.0.0.1:9000"} {
		if rec := doReq(t, r, http.MethodPost, "/api/relay/rules", adminTok, map[string]any{
			"targetUrl": badURL,
			"authMode":  "none",
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF block for rule targetUrl=%q, got %d", badURL, rec.Code)
		}
		if rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
			"channelCode": "ssrf_wh",
			"kind":        "webhook",
			"config":      map[string]any{"outboundUrl": badURL},
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF block for webhook outboundUrl=%q, got %d", badURL, rec.Code)
		}
	}
}

// ── Test 7: Batch 2 LiveChat Hardening (ETag 304, CSS Color Sanitizer, forwardLogs Omission, requireEmail & Length Caps) ──

func TestLiveChatETagColorSanitizerNoForwardLogsAndInputCaps(t *testing.T) {
	priv := setupTestRSA(t)
	srv := newTestServer(t, nil)
	r := srv.router()
	adminTok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// 1. [M-05] widget.js SHA-256 ETag ("pf-lc-<12hex>"), 304 Not Modified, and CSS data-color hex sanitizer
	wRec := doReq(t, r, http.MethodGet, "/api/relay/public/widget.js", "", nil)
	if wRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on widget.js, got %d", wRec.Code)
	}
	etag := wRec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"pf-lc-`) || len(etag) != len(`"pf-lc-`)+12+1 {
		t.Fatalf("expected ETag \"pf-lc-<12hex>\", got %q", etag)
	}
	if !strings.Contains(wRec.Body.String(), `/^#[0-9a-fA-F]{3,8}$/.test(rawAccent)`) {
		t.Fatalf("widget.js missing data-color hex sanitization regex")
	}
	notMod := doReq(t, r, http.MethodGet, "/api/relay/public/widget.js", "", nil, [2]string{"If-None-Match", etag})
	if notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 {
		t.Fatalf("expected 304 Not Modified on matching If-None-Match, got %d (%d bytes)", notMod.Code, notMod.Body.Len())
	}

	// 2. [LOW-01/02] Create LiveChat channel with config.requireEmail = true
	if rec := doReq(t, r, http.MethodPost, "/api/relay/channels", adminTok, map[string]any{
		"channelCode": "lc_strict",
		"name":        "Strict Email LiveChat",
		"kind":        "livechat",
		"config":      map[string]any{"requireEmail": true},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create lc_strict channel failed: %d %s", rec.Code, rec.Body.String())
	}

	// Missing email when requireEmail=true -> 400
	if rec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode": "lc_strict",
		"visitorName": "Alice",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when requireEmail=true and visitorEmail is empty, got %d", rec.Code)
	}

	// Malformed emails (including display-name injection & missing domain dot) -> 400
	for _, badEmail := range []string{
		"not-an-email",
		"alice@localhost",
		"Alice <alice@example.com>",
		strings.Repeat("a", 245) + "@example.com", // > 254 chars
	} {
		if rec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
			"channelCode":  "lc_strict",
			"visitorEmail": badEmail,
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid visitorEmail=%q, got %d", badEmail, rec.Code)
		}
	}

	// visitorName > 120 chars -> 400
	if rec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode":  "lc_strict",
		"visitorEmail": "alice@example.com",
		"visitorName":  strings.Repeat("N", 121),
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when visitorName > 120 chars, got %d", rec.Code)
	}

	// Valid email & name -> 200
	sessRec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/session", "", map[string]any{
		"channelCode":  "lc_strict",
		"visitorEmail": "alice@example.com",
		"visitorName":  "Alice",
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid lc_strict session, got %d: %s", sessRec.Code, sessRec.Body.String())
	}
	sess := decodeMap(t, sessRec)
	convNo := sess["convNo"].(string)
	sessTok := sess["sessionToken"].(string)

	// Message text > 4000 bytes -> 400
	if rec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/messages", "", map[string]any{
		"convNo": convNo,
		"text":   strings.Repeat("x", 4001),
	}, [2]string{"X-LiveChat-Token", sessTok}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when message text > 4000 bytes, got %d", rec.Code)
	}

	// 3. [H-07] Valid public message POST MUST NOT leak "forwardLogs" in JSON response!
	msgRec := doReq(t, r, http.MethodPost, "/api/relay/public/livechat/messages", "", map[string]any{
		"convNo": convNo,
		"text":   "Hello support!",
	}, [2]string{"X-LiveChat-Token", sessTok})
	if msgRec.Code != http.StatusOK {
		t.Fatalf("valid livechat message failed: %d %s", msgRec.Code, msgRec.Body.String())
	}
	msgMap := decodeMap(t, msgRec)
	if _, leaked := msgMap["forwardLogs"]; leaked {
		t.Fatalf("SECURITY LEAK [H-07]: public POST /public/livechat/messages leaked forwardLogs: %+v", msgMap)
	}
}
