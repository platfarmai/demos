package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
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
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	pfauth.Load()
	return priv
}

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string, tenantID int, scopes ...string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"tenantId":  tenantID,
		"scopes":    scopes,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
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

type mockConfigStore struct {
	mu      sync.RWMutex
	buckets map[string]map[string]string
	audits  []pfclient.AuditEvent
}

func newMockConfigServer(t *testing.T) (*httptest.Server, *mockConfigStore) {
	t.Helper()
	store := &mockConfigStore{buckets: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/config/watch":
			ns := r.URL.Query().Get("namespace")
			store.mu.RLock()
			kv := map[string]string{}
			for k, v := range store.buckets[ns] {
				kv[k] = v
			}
			store.mu.RUnlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"changed": true,
				"version": 1,
				"configs": kv,
			})
		case r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			store.mu.Lock()
			store.audits = append(store.audits, ev)
			store.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, store
}

func (s *mockConfigStore) SetNamespace(ns string, kv map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]string, len(kv))
	for k, v := range kv {
		cp[k] = v
	}
	s.buckets[ns] = cp
}

type testEnv struct {
	db         *gorm.DB
	router     *gin.Engine
	svc        *ConnectService
	cfgStore   *mockConfigStore
	adminToken string
	svcToken   string
	priv       *rsa.PrivateKey
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	priv := setupTestRSA(t)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initConnectDB(db); err != nil {
		t.Fatal(err)
	}

	cfgSrv, cfgStore := newMockConfigServer(t)
	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  cfgSrv.URL,
		StaticToken: "test-svc-token",
	})
	svc := NewConnectService(db, pfc, nil)
	router := newRouter(svc)

	return &testEnv{
		db:         db,
		router:     router,
		svc:        svc,
		cfgStore:   cfgStore,
		adminToken: mintAccessJWT(t, priv, 1, "admin", "admin", 1),
		svcToken:   mintServiceJWT(t, priv, "svc-relay", 1, "svc-connect:token", "svc-connect:send", "svc-connect:read"),
		priv:       priv,
	}
}

func (e *testEnv) doJSON(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func signWeChat(parts ...string) string {
	cp := append([]string(nil), parts...)
	sort.Strings(cp)
	sum := sha1.Sum([]byte(strings.Join(cp, "")))
	return hex.EncodeToString(sum[:])
}

// ── Test 1: Zero-Secret DB & Credential Resolution via svc-config ───

func TestZeroSecretDBAndConfigResolution(t *testing.T) {
	env := setupTestEnv(t)

	const superSecret = "wx_super_secret_DO_NOT_LEAK_9911"
	env.cfgStore.SetNamespace("connect.wx_main", map[string]string{
		"WX_APP_ID": "wx1234567890",
		"WX_SECRET": superSecret,
		"token":     "wx_cb_tok_secret",
	})

	w := env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "wx_main",
		"name":            "官方公众号",
		"provider":        "wechat_mp",
		"configNamespace": "connect.wx_main",
		"keyMap": map[string]string{
			"app_id":     "WX_APP_ID",
			"app_secret": "WX_SECRET",
		},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create app failed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), superSecret) || strings.Contains(w.Body.String(), "wx_cb_tok_secret") {
		t.Fatalf("API create response leaked secret: %s", w.Body.String())
	}

	// List apps API must NEVER leak secrets.
	lw := env.doJSON(t, http.MethodGet, "/api/connect/apps", env.adminToken, nil)
	if lw.Code != http.StatusOK {
		t.Fatalf("list apps failed: %d %s", lw.Code, lw.Body.String())
	}
	if strings.Contains(lw.Body.String(), superSecret) {
		t.Fatalf("list apps leaked secret: %s", lw.Body.String())
	}

	// Verify DB row contains ZERO plaintext secrets.
	var stored ConnectorApp
	if err := env.db.Where("app_key = ?", "wx_main").First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	dbDump, _ := json.Marshal(stored)
	if strings.Contains(string(dbDump), superSecret) || strings.Contains(string(stored.KeyMapJSON), superSecret) {
		t.Fatalf("database persisted plaintext secret! dump=%s", string(dbDump))
	}

	// Verify runtime resolution via svc-config + keyMap + env fallback.
	t.Setenv("PF_CONNECT_WX_MAIN_WEBHOOK_SECRET", "env_fallback_wh_sec")
	resolved, err := env.svc.Secrets.Resolve(t.Context(), &stored)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if resolved["app_id"] != "wx1234567890" || resolved["app_secret"] != superSecret {
		t.Fatalf("unexpected resolved credentials: %+v", resolved)
	}
	if resolved["webhook_secret"] != "env_fallback_wh_sec" {
		t.Fatalf("expected env fallback webhook_secret, got %q", resolved["webhook_secret"])
	}
}

// ── Test 2: Single-Flight Token Sharing (10 Concurrent -> 1 Upstream) ──

func TestSingleFlightTokenSharingAndForceRefresh(t *testing.T) {
	env := setupTestEnv(t)

	var upstreamCalls atomic.Int32
	wxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cgi-bin/token" {
			n := upstreamCalls.Add(1)
			time.Sleep(40 * time.Millisecond) // allow all 10 goroutines to enter flight simultaneously
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("wx_tok_v%d", n),
				"expires_in":   7200,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(wxSrv.Close)

	env.cfgStore.SetNamespace("connect.wx_sf", map[string]string{
		"app_id":     "wx_appid_sf",
		"app_secret": "wx_secret_sf",
	})

	w := env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "wx_sf",
		"provider":        "wechat_mp",
		"configNamespace": "connect.wx_sf",
		"apiBaseUrl":      wxSrv.URL,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create app: %d %s", w.Code, w.Body.String())
	}

	// Tenant admin (non-superadmin) and regular browser user MUST NOT receive raw access_token!
	if rw := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_sf/token", env.adminToken, map[string]any{}); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-superadmin tenant admin on /token, got %d", rw.Code)
	}

	const workers = 10
	var wg sync.WaitGroup
	tokens := make([]string, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			rw := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_sf/token", env.svcToken, map[string]any{})
			if rw.Code != http.StatusOK {
				t.Errorf("worker %d failed: %d %s", idx, rw.Code, rw.Body.String())
				return
			}
			var out TokenResult
			if err := json.Unmarshal(rw.Body.Bytes(), &out); err != nil {
				t.Errorf("decode worker %d: %v", idx, err)
				return
			}
			tokens[idx] = out.AccessToken
		}()
	}
	wg.Wait()

	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream token call for 10 concurrent callers, got %d", got)
	}
	for i, tok := range tokens {
		if tok != "wx_tok_v1" {
			t.Fatalf("worker %d got unexpected token %q", i, tok)
		}
	}

	// Next call hits cache.
	cw := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_sf/token", env.svcToken, map[string]any{})
	var cachedOut TokenResult
	_ = json.Unmarshal(cw.Body.Bytes(), &cachedOut)
	if !cachedOut.Cached || cachedOut.AccessToken != "wx_tok_v1" || cachedOut.Version != 1 {
		t.Fatalf("expected cached hit v1, got %+v", cachedOut)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("cached hit should not call upstream")
	}

	// forceRefresh: true triggers upstream refresh and bumps version to 2.
	fw := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_sf/token", env.svcToken, map[string]any{"forceRefresh": true})
	var freshOut TokenResult
	_ = json.Unmarshal(fw.Body.Bytes(), &freshOut)
	if freshOut.Cached || freshOut.AccessToken != "wx_tok_v2" || freshOut.Version != 2 {
		t.Fatalf("expected refreshed v2, got %+v", freshOut)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("expected 2 total upstream calls after forceRefresh, got %d", upstreamCalls.Load())
	}
}

// ── Test 3: Proxy Auto-Retry Once on WeChat errcode 40001 ───────────

func TestProxyAutoRetryOnWeChat40001(t *testing.T) {
	env := setupTestEnv(t)

	var tokSeq atomic.Int32
	var apiCalls atomic.Int32
	wxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cgi-bin/token":
			n := tokSeq.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("tok_%d", n),
				"expires_in":   7200,
			})
		case "/cgi-bin/user/info":
			apiCalls.Add(1)
			if r.URL.Query().Get("access_token") == "tok_1" {
				// Simulate stale token kicked out externally.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errcode": 40001,
					"errmsg":  "invalid credential, access_token is invalid or not latest",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errcode":  0,
				"openid":   "o_user_123",
				"nickname": "Alice",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(wxSrv.Close)

	env.cfgStore.SetNamespace("connect.wx_retry", map[string]string{
		"app_id":     "wx_id",
		"app_secret": "wx_sec",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "wx_retry",
		"provider":        "wechat_mp",
		"configNamespace": "connect.wx_retry",
		"apiBaseUrl":      wxSrv.URL,
	})

	pw := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_retry/proxy", env.adminToken, map[string]any{
		"method": "GET",
		"path":   "/cgi-bin/user/info",
		"query":  map[string]string{"openid": "o_user_123"},
	})
	if pw.Code != http.StatusOK {
		t.Fatalf("proxy failed: %d %s", pw.Code, pw.Body.String())
	}
	var out ProxyResponse
	if err := json.Unmarshal(pw.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Retried || out.TokenVersion != 2 {
		t.Fatalf("expected retried=true and tokenVersion=2, got %+v", out)
	}
	bodyMap, _ := out.Body.(map[string]any)
	if bodyMap["nickname"] != "Alice" {
		t.Fatalf("expected retry success payload, got %+v", out.Body)
	}
	if apiCalls.Load() != 2 || tokSeq.Load() != 2 {
		t.Fatalf("expected 2 apiCalls and 2 token fetches, got api=%d tok=%d", apiCalls.Load(), tokSeq.Load())
	}
}

// ── Test 4: WeChat MP GET echostr + POST XML Fan-Out & Dedup ────────

func TestWeChatMPWebhookHandshakeFanOutAndDedup(t *testing.T) {
	env := setupTestEnv(t)

	var (
		mu       sync.Mutex
		received []ConnectorEvent
	)
	targetA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev ConnectorEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		received = append(received, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(targetA.Close)

	var targetBCount atomic.Int32
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetBCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(targetB.Close)

	env.cfgStore.SetNamespace("connect.wx_cb", map[string]string{
		"token": "my_wx_token",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "wx_cb",
		"provider":        "wechat_mp",
		"configNamespace": "connect.wx_cb",
	})

	// Route 1: matches message.* -> targetA
	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":       "wx_cb",
		"name":         "text messages",
		"eventPattern": "message.*",
		"targetUrl":    targetA.URL,
		"authMode":     "none",
	})
	// Route 2: matches event.subscribe -> targetB (should NOT fire for message.text)
	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":       "wx_cb",
		"name":         "subscribe only",
		"eventPattern": "event.subscribe",
		"targetUrl":    targetB.URL,
		"authMode":     "none",
	})

	ts, nonce, echo := "1700000001", "n12345", "echostr_hello_wx"
	sig := signWeChat("my_wx_token", ts, nonce)

	// Invalid signature -> 401
	badReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/connect/webhooks/wechat_mp/wx_cb?signature=bad&timestamp=%s&nonce=%s&echostr=%s", ts, nonce, echo), nil)
	badW := httptest.NewRecorder()
	env.router.ServeHTTP(badW, badReq)
	if badW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad wechat sig, got %d", badW.Code)
	}

	// Valid GET echostr handshake
	getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/connect/webhooks/wechat_mp/wx_cb?signature=%s&timestamp=%s&nonce=%s&echostr=%s", sig, ts, nonce, echo), nil)
	getW := httptest.NewRecorder()
	env.router.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK || getW.Body.String() != echo {
		t.Fatalf("expected echostr %q, got %d %q", echo, getW.Code, getW.Body.String())
	}

	// Valid POST XML message -> fans out to targetA ONLY, then duplicate MsgId is deduplicated!
	xmlBody := `<xml>
		<ToUserName><![CDATA[gh_test]]></ToUserName>
		<FromUserName><![CDATA[oUser1]]></FromUserName>
		<CreateTime>1700000010</CreateTime>
		<MsgType><![CDATA[text]]></MsgType>
		<Content><![CDATA[hello platfarm]]></Content>
		<MsgId>9988776655</MsgId>
	</xml>`
	postURL := fmt.Sprintf("/api/connect/webhooks/wechat_mp/wx_cb?signature=%s&timestamp=%s&nonce=%s", sig, ts, nonce)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, postURL, strings.NewReader(xmlBody))
		req.Header.Set("Content-Type", "application/xml")
		pw := httptest.NewRecorder()
		env.router.ServeHTTP(pw, req)
		if pw.Code != http.StatusOK || pw.Body.String() != "success" {
			t.Fatalf("post #%d failed: %d %s", i, pw.Code, pw.Body.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("expected deduplicated 1 delivery to targetA, got %d", len(received))
	}
	if received[0].EventType != "message.text" || received[0].ExternalEventID != "9988776655" {
		t.Fatalf("unexpected normalized event: %+v", received[0])
	}
	if received[0].Data["Content"] != "hello platfarm" {
		t.Fatalf("unexpected XML data: %+v", received[0].Data)
	}
	if targetBCount.Load() != 0 {
		t.Fatalf("targetB should not have matched message.text")
	}
}

// ── Test 5: WeCom AES-256-CBC Encrypted GET echostr + POST kf_msg_or_event ──

func TestWeComEncryptedWebhookAndKFEvent(t *testing.T) {
	env := setupTestEnv(t)

	// Generate valid 43-char Base64 EncodingAESKey (32 random bytes without '=').
	rawKey := make([]byte, 32)
	_, _ = rand.Read(rawKey)
	encodingAESKey := strings.TrimRight(base64.StdEncoding.EncodeToString(rawKey), "=")
	if len(encodingAESKey) != 43 {
		t.Fatalf("expected 43-char encoding_aes_key, got %d", len(encodingAESKey))
	}

	const wecomToken = "wecom_tok_123"
	const corpID = "wwCorp123456"

	env.cfgStore.SetNamespace("connect.wecom_kf", map[string]string{
		"token":            wecomToken,
		"encoding_aes_key": encodingAESKey,
		"corp_id":          corpID,
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "wecom_kf",
		"provider":        "wecom",
		"configNamespace": "connect.wecom_kf",
	})

	var kfEvents []ConnectorEvent
	var mu sync.Mutex
	kfSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev ConnectorEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		kfEvents = append(kfEvents, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(kfSink.Close)

	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":       "wecom_kf",
		"name":         "kf route",
		"eventPattern": "event.kf_msg_or_event",
		"targetUrl":    kfSink.URL,
		"authMode":     "none",
	})

	// 1) GET echostr encrypted verification
	ts, nonce := "1700000100", "wc_nonce"
	encEcho, err := EncryptWeComMessage(encodingAESKey, []byte("wecom_plain_echo_999"), corpID)
	if err != nil {
		t.Fatal(err)
	}
	echoSig := signWeChat(wecomToken, ts, nonce, encEcho)
	q := url.Values{}
	q.Set("msg_signature", echoSig)
	q.Set("timestamp", ts)
	q.Set("nonce", nonce)
	q.Set("echostr", encEcho)
	getReq := httptest.NewRequest(http.MethodGet, "/api/connect/webhooks/wecom/wecom_kf?"+q.Encode(), nil)
	getW := httptest.NewRecorder()
	env.router.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK || getW.Body.String() != "wecom_plain_echo_999" {
		t.Fatalf("wecom GET echostr failed: %d %q", getW.Code, getW.Body.String())
	}

	// 2) POST encrypted kf_msg_or_event XML
	innerXML := `<xml>
		<ToUserName><![CDATA[wwCorp123456]]></ToUserName>
		<CreateTime>1700000200</CreateTime>
		<MsgType><![CDATA[event]]></MsgType>
		<Event><![CDATA[kf_msg_or_event]]></Event>
		<Token><![CDATA[ENC_KF_TOKEN_XYZ]]></Token>
		<OpenKfId><![CDATA[wk_open_kf_01]]></OpenKfId>
	</xml>`
	encMsg, err := EncryptWeComMessage(encodingAESKey, []byte(innerXML), corpID)
	if err != nil {
		t.Fatal(err)
	}
	msgSig := signWeChat(wecomToken, ts, nonce, encMsg)
	outerXML := fmt.Sprintf("<xml><ToUserName><![CDATA[%s]]></ToUserName><Encrypt><![CDATA[%s]]></Encrypt></xml>", corpID, encMsg)
	pq := url.Values{}
	pq.Set("msg_signature", msgSig)
	pq.Set("timestamp", ts)
	pq.Set("nonce", nonce)
	postReq := httptest.NewRequest(http.MethodPost, "/api/connect/webhooks/wecom/wecom_kf?"+pq.Encode(), strings.NewReader(outerXML))
	postW := httptest.NewRecorder()
	env.router.ServeHTTP(postW, postReq)
	if postW.Code != http.StatusOK || postW.Body.String() != "success" {
		t.Fatalf("wecom POST failed: %d %s", postW.Code, postW.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(kfEvents) != 1 {
		t.Fatalf("expected 1 kf event delivered, got %d", len(kfEvents))
	}
	if kfEvents[0].EventType != "event.kf_msg_or_event" || kfEvents[0].Data["OpenKfId"] != "wk_open_kf_01" {
		t.Fatalf("unexpected kf event: %+v", kfEvents[0])
	}
}

// ── Test 6: Feishu url_verification + X-Lark-Signature Fan-Out ──────

func TestFeishuWebhookHandshakeAndSignedEvent(t *testing.T) {
	env := setupTestEnv(t)

	const encKey = "feishu_encrypt_key_abc"
	env.cfgStore.SetNamespace("connect.fs_bot", map[string]string{
		"encrypt_key":        encKey,
		"verification_token": "fs_verify_tok",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "fs_bot",
		"provider":        "feishu",
		"configNamespace": "connect.fs_bot",
	})

	var got []ConnectorEvent
	var mu sync.Mutex
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev ConnectorEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(sink.Close)

	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":       "fs_bot",
		"name":         "feishu im",
		"eventPattern": "im.message.*",
		"targetUrl":    sink.URL,
		"authMode":     "none",
	})

	// 1) url_verification handshake
	chW := env.doJSON(t, http.MethodPost, "/api/connect/webhooks/feishu/fs_bot", "", map[string]any{
		"type":      "url_verification",
		"token":     "fs_verify_tok",
		"challenge": "fs_challenge_777",
	})
	if chW.Code != http.StatusOK || !strings.Contains(chW.Body.String(), "fs_challenge_777") {
		t.Fatalf("feishu url_verification failed: %d %s", chW.Code, chW.Body.String())
	}

	// 2) Signed event callback
	evPayload := `{"schema":"2.0","header":{"event_id":"ev_fs_001","event_type":"im.message.receive_v1"},"event":{"message":{"text":"hi"}}}`
	ts, nonce := "1700000300", "fs_nonce_1"
	sum := sha256.Sum256([]byte(ts + nonce + encKey + evPayload))
	sig := hex.EncodeToString(sum[:])

	// Bad signature rejected
	badReq := httptest.NewRequest(http.MethodPost, "/api/connect/webhooks/feishu/fs_bot", strings.NewReader(evPayload))
	badReq.Header.Set("X-Lark-Request-Timestamp", ts)
	badReq.Header.Set("X-Lark-Request-Nonce", nonce)
	badReq.Header.Set("X-Lark-Signature", "deadbeef")
	badW := httptest.NewRecorder()
	env.router.ServeHTTP(badW, badReq)
	if badW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad feishu signature, got %d", badW.Code)
	}

	// Valid signature accepted and fanned out
	okReq := httptest.NewRequest(http.MethodPost, "/api/connect/webhooks/feishu/fs_bot", strings.NewReader(evPayload))
	okReq.Header.Set("X-Lark-Request-Timestamp", ts)
	okReq.Header.Set("X-Lark-Request-Nonce", nonce)
	okReq.Header.Set("X-Lark-Signature", sig)
	okW := httptest.NewRecorder()
	env.router.ServeHTTP(okW, okReq)
	if okW.Code != http.StatusOK {
		t.Fatalf("feishu event failed: %d %s", okW.Code, okW.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].EventType != "im.message.receive_v1" || got[0].ExternalEventID != "ev_fs_001" {
		t.Fatalf("unexpected feishu delivered event: %+v", got)
	}
}

// ── Test 7: Discord Ed25519 PING + Event Fan-Out ────────────────────

func TestDiscordEd25519PingAndEventFanOut(t *testing.T) {
	env := setupTestEnv(t)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	env.cfgStore.SetNamespace("connect.dc_bot", map[string]string{
		"public_key": hex.EncodeToString(pub),
		"bot_token":  "discord_bot_secret_tok",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "dc_bot",
		"provider":        "discord",
		"configNamespace": "connect.dc_bot",
	})

	var dcGot []ConnectorEvent
	var mu sync.Mutex
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev ConnectorEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		dcGot = append(dcGot, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(sink.Close)

	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":       "dc_bot",
		"name":         "discord commands",
		"eventPattern": "interaction.*",
		"targetUrl":    sink.URL,
		"authMode":     "none",
	})

	sendDiscord := func(body string, validSig bool) *httptest.ResponseRecorder {
		ts := "1700000400"
		msg := append([]byte(ts), []byte(body)...)
		sig := ed25519.Sign(priv, msg)
		if !validSig {
			sig[0] ^= 0xff
		}
		req := httptest.NewRequest(http.MethodPost, "/api/connect/webhooks/discord/dc_bot", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Signature-Timestamp", ts)
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w
	}

	// Invalid signature -> 401
	if w := sendDiscord(`{"type":1}`, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid discord signature, got %d", w.Code)
	}

	// Valid PING -> {"type":1}
	pingW := sendDiscord(`{"type":1}`, true)
	if pingW.Code != http.StatusOK || !strings.Contains(pingW.Body.String(), `"type":1`) {
		t.Fatalf("discord PING failed: %d %s", pingW.Code, pingW.Body.String())
	}

	// Valid Command Interaction -> fans out
	cmdW := sendDiscord(`{"id":"dc_int_9001","type":2,"data":{"name":"status"}}`, true)
	if cmdW.Code != http.StatusOK {
		t.Fatalf("discord command event failed: %d %s", cmdW.Code, cmdW.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dcGot) != 1 || dcGot[0].EventType != "interaction.command" || dcGot[0].ExternalEventID != "dc_int_9001" {
		t.Fatalf("unexpected discord event: %+v", dcGot)
	}

	// Ensure Discord bot_token is NEVER persisted into connect_token_cache!
	var count int64
	env.db.Model(&TokenCache{}).Where("app_key = ?", "dc_bot").Count(&count)
	if count != 0 {
		t.Fatalf("discord static bot_token must never be persisted to connect_token_cache")
	}
}

// ── Test 8: Platform Action Endpoints (WeChat / Feishu / Discord) ───

func TestPlatformActionEndpoints(t *testing.T) {
	env := setupTestEnv(t)

	var (
		mu       sync.Mutex
		recorded []string
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cgi-bin/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "wx_act_tok", "expires_in": 7200})
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "fs_act_tok", "expire": 7200})
		case "/cgi-bin/menu/create":
			if r.URL.Query().Get("access_token") != "wx_act_tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			recorded = append(recorded, "wechat-menu")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
		case "/cgi-bin/message/template/send":
			if r.URL.Query().Get("access_token") != "wx_act_tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			recorded = append(recorded, "wechat-template")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "msgid": 12345})
		case "/open-apis/im/v1/messages":
			if r.Header.Get("Authorization") != "Bearer fs_act_tok" || r.URL.Query().Get("receive_id_type") != "chat_id" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			recorded = append(recorded, "feishu-message")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"message_id": "om_1"}})
		case "/api/v10/channels/ch_888/messages":
			if r.Header.Get("Authorization") != "Bot dc_bot_tok_xyz" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			recorded = append(recorded, "discord-message")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_888"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mockAPI.Close)

	env.cfgStore.SetNamespace("connect.wx_act", map[string]string{"app_id": "a", "app_secret": "b"})
	env.cfgStore.SetNamespace("connect.fs_act", map[string]string{"app_id": "fa", "app_secret": "fb"})
	env.cfgStore.SetNamespace("connect.dc_act", map[string]string{"bot_token": "dc_bot_tok_xyz"})

	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey": "wx_act", "provider": "wechat_mp", "configNamespace": "connect.wx_act", "apiBaseUrl": mockAPI.URL,
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey": "fs_act", "provider": "feishu", "configNamespace": "connect.fs_act", "apiBaseUrl": mockAPI.URL,
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey": "dc_act", "provider": "discord", "configNamespace": "connect.dc_act", "apiBaseUrl": mockAPI.URL,
	})

	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_act/actions/wechat-menu", env.adminToken, map[string]any{
		"button": []map[string]any{{"type": "click", "name": "Help", "key": "HELP"}},
	}); w.Code != http.StatusOK {
		t.Fatalf("wechat-menu failed: %d %s", w.Code, w.Body.String())
	}

	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/wx_act/actions/wechat-template", env.adminToken, map[string]any{
		"touser": "oUser", "template_id": "tpl_1", "data": map[string]any{"first": map[string]string{"value": "hi"}},
	}); w.Code != http.StatusOK {
		t.Fatalf("wechat-template failed: %d %s", w.Code, w.Body.String())
	}

	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/fs_act/actions/feishu-message", env.adminToken, map[string]any{
		"receive_id_type": "chat_id", "receive_id": "oc_1", "msg_type": "text", "content": map[string]string{"text": "hi"},
	}); w.Code != http.StatusOK {
		t.Fatalf("feishu-message failed: %d %s", w.Code, w.Body.String())
	}

	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/dc_act/actions/discord-message", env.adminToken, map[string]any{
		"channel_id": "ch_888", "content": "hello discord",
	}); w.Code != http.StatusOK {
		t.Fatalf("discord-message failed: %d %s", w.Code, w.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 4 {
		t.Fatalf("expected all 4 actions to hit upstream, got %v", recorded)
	}
}

// ── Test 9: Delivery Log Replay & Inertia Console SSR/JSON Render ───

func TestDeliveryReplayAndInertiaConsole(t *testing.T) {
	env := setupTestEnv(t)

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var lastSig string
	var mu sync.Mutex

	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastSig = r.Header.Get("X-Connect-Signature")
		mu.Unlock()
		if shouldFail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("downstream temporary error"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(sink.Close)

	env.cfgStore.SetNamespace("connect.sbx_replay", map[string]string{
		"webhook_secret": "sbx_hmac_key",
		"route_hmac":     "downstream_hmac_secret",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":          "sbx_replay",
		"provider":        "sandbox",
		"configNamespace": "connect.sbx_replay",
	})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":          "sbx_replay",
		"name":            "replay route",
		"eventPattern":    "*",
		"targetUrl":       sink.URL,
		"authMode":        "hmac",
		"secretConfigKey": "route_hmac",
	})

	payload := `{"eventId":"sbx_ev_1","eventType":"order.paid","amount":100}`
	req := httptest.NewRequest(http.MethodPost, "/api/connect/webhooks/sandbox/sbx_replay", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Connect-Signature", "sha256="+computeHMACSHA256Hex("sbx_hmac_key", []byte(payload)))
	pw := httptest.NewRecorder()
	env.router.ServeHTTP(pw, req)
	if pw.Code != http.StatusOK {
		t.Fatalf("sandbox webhook failed: %d %s", pw.Code, pw.Body.String())
	}

	// Inspect failed delivery log.
	dw := env.doJSON(t, http.MethodGet, "/api/connect/deliveries?status=failed", env.adminToken, nil)
	var dOut struct {
		Deliveries []DeliveryLog `json:"deliveries"`
	}
	_ = json.Unmarshal(dw.Body.Bytes(), &dOut)
	if len(dOut.Deliveries) != 1 || dOut.Deliveries[0].HTTPStatus != 500 {
		t.Fatalf("expected 1 failed delivery log, got %+v", dOut.Deliveries)
	}

	// Recover downstream and replay delivery!
	shouldFail.Store(false)
	rw := env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/connect/deliveries/%d/replay", dOut.Deliveries[0].ID), env.adminToken, nil)
	if rw.Code != http.StatusOK {
		t.Fatalf("replay delivery failed: %d %s", rw.Code, rw.Body.String())
	}
	var rOut struct {
		Delivery DeliveryLog `json:"delivery"`
	}
	_ = json.Unmarshal(rw.Body.Bytes(), &rOut)
	if rOut.Delivery.Status != "ok" || rOut.Delivery.HTTPStatus != 200 {
		t.Fatalf("expected replay delivery ok/200, got %+v", rOut.Delivery)
	}
	mu.Lock()
	if !strings.HasPrefix(lastSig, "sha256=") {
		t.Fatalf("expected HMAC X-Connect-Signature on downstream delivery, got %q", lastSig)
	}
	mu.Unlock()

	// Inertia Console SSR HTML render
	htmlReq := httptest.NewRequest(http.MethodGet, "/api/connect/console", nil)
	htmlReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	htmlW := httptest.NewRecorder()
	env.router.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK || !strings.Contains(htmlW.Body.String(), "Console/Index") {
		t.Fatalf("console HTML render failed: %d %s", htmlW.Code, htmlW.Body.String())
	}

	// Inertia XHR JSON partial reload render
	jsonReq := httptest.NewRequest(http.MethodGet, "/api/connect/console", nil)
	jsonReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	jsonReq.Header.Set("X-Inertia", "true")
	jsonW := httptest.NewRecorder()
	env.router.ServeHTTP(jsonW, jsonReq)
	if jsonW.Code != http.StatusOK || jsonW.Header().Get("X-Inertia") != "true" {
		t.Fatalf("console Inertia JSON render failed: %d %s", jsonW.Code, jsonW.Body.String())
	}
	if strings.Contains(jsonW.Body.String(), "sbx_hmac_key") || strings.Contains(jsonW.Body.String(), "downstream_hmac_secret") {
		t.Fatalf("console Inertia JSON leaked secrets!")
	}
}

func TestSecurityHardeningVaultRBACSSRFAndFeishuFailClosed(t *testing.T) {
	env := setupTestEnv(t)
	userTok := mintAccessJWT(t, env.priv, 99, "enduser", "user", 1)
	opTok := mintAccessJWT(t, env.priv, 50, "op", "operator", 1)
	superTok := mintAccessJWT(t, env.priv, 1, "root", "admin", 0)
	unscopedSvcTok := mintServiceJWT(t, env.priv, "svc-other", 1, "svc-connect:read")

	// 1. Vault Namespace Escape Guard
	for _, badNS := range []string{"domains", "catalog", "connect", "connect.", "connect/../domains"} {
		w := env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
			"appKey":          "esc_test",
			"provider":        "sandbox",
			"configNamespace": badNS,
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for vault escape configNamespace=%q, got %d", badNS, w.Code)
		}
	}

	// Valid empty namespace defaults to "connect.<appKey>"
	cw := env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":   "sbx_sec",
		"provider": "sandbox",
	})
	if cw.Code != http.StatusCreated {
		t.Fatalf("create sbx_sec failed: %d %s", cw.Code, cw.Body.String())
	}
	if pw := env.doJSON(t, http.MethodPatch, "/api/connect/apps/sbx_sec", env.adminToken, map[string]any{
		"configNamespace": "domains",
	}); pw.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on PATCH vault escape, got %d", pw.Code)
	}

	// 2. RBAC & Raw Token Exposure Guard
	if w := env.doJSON(t, http.MethodGet, "/api/connect/apps", userTok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on GET /apps, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodGet, "/api/connect/apps", opTok, nil); w.Code != http.StatusOK {
		t.Fatalf("expected 200 for role=operator on GET /apps, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/sbx_sec/token", userTok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=user on /token, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/sbx_sec/token", opTok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for role=operator on /token, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/sbx_sec/token", unscopedSvcTok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for service token without svc-connect:token scope, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/apps/sbx_sec/token", superTok, nil); w.Code != http.StatusOK {
		t.Fatalf("expected 200 for platform superadmin on /token, got %d %s", w.Code, w.Body.String())
	}

	// 3. External Route Must Reject service_token; Relative /api/... Route Allowed
	if w := env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":    "sbx_sec",
		"targetUrl": "https://hooks.example.com/in",
		"authMode":  "service_token",
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when attaching service_token to external targetUrl, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
		"appKey":    "sbx_sec",
		"targetUrl": "/api/relay/internal/connector-event",
		"authMode":  "service_token",
	}); w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for relative /api/... route with service_token, got %d %s", w.Code, w.Body.String())
	}

	// Strict SSRF block when PFNET_ALLOW_LOCAL_TEST=0
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badURL := range []string{"http://169.254.169.254/latest/meta-data", "http://auth:8080/internal", "http://127.0.0.1:8080"} {
		if w := env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
			"appKey":     "ssrf_app",
			"provider":   "feishu",
			"apiBaseUrl": badURL,
		}); w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF block for apiBaseUrl=%q, got %d", badURL, w.Code)
		}
		if w := env.doJSON(t, http.MethodPost, "/api/connect/routes", env.adminToken, map[string]any{
			"appKey":    "sbx_sec",
			"targetUrl": badURL,
			"authMode":  "none",
		}); w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 SSRF block for route targetUrl=%q, got %d", badURL, w.Code)
		}
	}
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")

	// 4. Feishu Fail-Closed Webhook Verification (empty verification_token & encrypt_key rejected)
	env.cfgStore.SetNamespace("connect.fs_empty", map[string]string{"app_id": "cli_1"})
	_ = env.doJSON(t, http.MethodPost, "/api/connect/apps", env.adminToken, map[string]any{
		"appKey":   "fs_empty",
		"provider": "feishu",
	})
	if w := env.doJSON(t, http.MethodPost, "/api/connect/webhooks/feishu/fs_empty", "", map[string]any{
		"type":      "url_verification",
		"challenge": "should_fail",
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed on unconfigured feishu url_verification, got %d", w.Code)
	}
	if w := env.doJSON(t, http.MethodPost, "/api/connect/webhooks/feishu/fs_empty", "", map[string]any{
		"header": map[string]any{"event_id": "e1", "event_type": "im.message.receive_v1"},
	}); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 fail-closed on unconfigured feishu event, got %d", w.Code)
	}
}
