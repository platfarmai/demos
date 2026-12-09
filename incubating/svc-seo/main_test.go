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
	"net/url"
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
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	pfauth.Load()
	return priv
}

func generateFakeGoogleSAJSON(t *testing.T, tokenURI string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	raw, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "seo-indexer@test-project.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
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

func newTestSeoServer(t *testing.T, pfc *pfclient.Client) *server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("migrate sql: %v", err)
	}
	srv := newServer(db, pfc)
	// Use standard http.Client in local httptest so loopback mock servers connect fast
	srv.externalHTTP = &http.Client{Timeout: 5 * time.Second}
	srv.internalHTTP = &http.Client{Timeout: 5 * time.Second}
	return srv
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

// 1. Test URL Push: IndexNow batch + /public/indexnow/<key>.txt, Google Indexing JWT cache + Sitemap Ping, and FB OG Scrape.
func TestURLPushAndIndexNowHosting(t *testing.T) {
	priv := setupTestEnv(t)
	adminTok := mintUserJWT(t, priv, 1, "alice", "admin", 10)

	var (
		mu              sync.Mutex
		indexNowBodies  []map[string]any
		googlePubBodies []map[string]any
		sitemapPaths    []string
		fbForms         []url.Values
		googleTokCalls  atomic.Int32
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/indexnow":
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			indexNowBodies = append(indexNowBodies, m)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)

		case r.URL.Path == "/oauth/token":
			googleTokCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"goog-tok-123","expires_in":3600}`))

		case r.URL.Path == "/v3/urlNotifications:publish":
			if r.Header.Get("Authorization") != "Bearer goog-tok-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			googlePubBodies = append(googlePubBodies, m)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"urlNotificationMetadata":{}}`))

		case strings.HasPrefix(r.URL.Path, "/webmasters/v3/sites/"):
			mu.Lock()
			sitemapPaths = append(sitemapPaths, r.Method+" "+r.URL.EscapedPath())
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case r.URL.Path == "/v21.0/":
			vals, _ := url.ParseQuery(string(raw))
			mu.Lock()
			fbForms = append(fbForms, vals)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ok"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	srv := newTestSeoServer(t, nil)
	srv.endpoints.IndexNowURL = upstream.URL + "/indexnow"
	srv.endpoints.GoogleTokenURL = upstream.URL + "/oauth/token"
	srv.endpoints.GoogleIndexingURL = upstream.URL
	srv.endpoints.GoogleWebmasters = upstream.URL
	srv.endpoints.FBGraphURL = upstream.URL
	router := srv.router()

	saJSON := generateFakeGoogleSAJSON(t, upstream.URL+"/oauth/token")

	// Create site with IndexNow + Google Indexing + FB Scrape enabled
	createRec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", adminTok, map[string]any{
		"siteKey":               "clearfell",
		"name":                  "Clearfell Store",
		"mode":                  "hub",
		"origins":               []string{"www.clearfell.gg", "clearfell.gg"},
		"indexnowEnabled":       true,
		"indexnowKey":           "cfindexnowkey2026abcdef",
		"googleIndexingEnabled": true,
		"googleSaJson":          saJSON,
		"fbScrapeEnabled":       true,
		"fbAccessToken":         "EAAB-fb-secret-token",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create site failed (%d): %s", createRec.Code, createRec.Body.String())
	}

	// Verify auto-hosted IndexNow key file at GET /api/seo/public/indexnow/<key>.txt
	keyRec := doJSONReq(t, router, http.MethodGet, "/api/seo/public/indexnow/cfindexnowkey2026abcdef.txt", "", nil)
	if keyRec.Code != http.StatusOK || strings.TrimSpace(keyRec.Body.String()) != "cfindexnowkey2026abcdef" {
		t.Fatalf("unexpected indexnow key response (%d): %q", keyRec.Code, keyRec.Body.String())
	}
	missRec := doJSONReq(t, router, http.MethodGet, "/api/seo/public/indexnow/unknownkey12345.txt", "", nil)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown indexnow key, got %d", missRec.Code)
	}

	// Push 2 URLs on same host -> 1 batched IndexNow call + 2 Google Indexing calls + 2 FB Scrape calls
	// Both Google Indexing calls share the same scope, so OAuth2 token exchange must happen ONLY ONCE!
	pushRec := doJSONReq(t, router, http.MethodPost, "/api/seo/urls", adminTok, map[string]any{
		"site_key": "clearfell",
		"action":   "URL_UPDATED",
		"urls": []string{
			"https://www.clearfell.gg/poe2/currency",
			"https://www.clearfell.gg/diablo4/gold",
		},
	})
	if pushRec.Code != http.StatusOK {
		t.Fatalf("push urls failed (%d): %s", pushRec.Code, pushRec.Body.String())
	}

	mu.Lock()
	if len(indexNowBodies) != 1 {
		t.Fatalf("expected 1 batched IndexNow request, got %d", len(indexNowBodies))
	}
	if indexNowBodies[0]["host"] != "www.clearfell.gg" || indexNowBodies[0]["key"] != "cfindexnowkey2026abcdef" {
		t.Fatalf("unexpected indexnow body: %#v", indexNowBodies[0])
	}
	if len(googlePubBodies) != 2 {
		t.Fatalf("expected 2 google indexing publish calls, got %d", len(googlePubBodies))
	}
	if len(fbForms) != 2 || fbForms[0].Get("scrape") != "true" || fbForms[0].Get("access_token") != "EAAB-fb-secret-token" {
		t.Fatalf("unexpected fb scrape calls: %#v", fbForms)
	}
	mu.Unlock()

	if got := googleTokCalls.Load(); got != 1 {
		t.Fatalf("expected Google OAuth2 token cached across 2 URL calls (1 exchange), got %d", got)
	}

	// Test SITEMAP_PING (uses webmasters scope -> 2nd token exchange for distinct scope)
	smRec := doJSONReq(t, router, http.MethodPost, "/api/seo/urls", adminTok, map[string]any{
		"site_key": "clearfell",
		"action":   "SITEMAP_PING",
		"urls":     []string{"https://www.clearfell.gg/sitemap.xml"},
	})
	if smRec.Code != http.StatusOK {
		t.Fatalf("sitemap ping failed (%d): %s", smRec.Code, smRec.Body.String())
	}
	mu.Lock()
	if len(sitemapPaths) != 1 || !strings.HasPrefix(sitemapPaths[0], "PUT /webmasters/v3/sites/") {
		t.Fatalf("expected 1 PUT sitemap call, got %#v", sitemapPaths)
	}
	mu.Unlock()
}

// 2. Test Multi-Platform CAPI (GA4 MP, Google Ads DM, Bing UET, Meta CAPI fbc synthesis) + Zero-PII & Zero-Secret DB Invariant!
func TestMultiPlatformCAPIAttributionAndZeroPII(t *testing.T) {
	priv := setupTestEnv(t)
	adminTok := mintUserJWT(t, priv, 1, "alice", "admin", 20)

	// Mock svc-config vault + all 4 CAPI providers
	var (
		mu          sync.Mutex
		configStore = map[string]string{}
		ga4Payload  map[string]any
		gadsPayload map[string]any
		bingQuery   url.Values
		bingHeaders http.Header
		fbPayload   map[string]any
	)

	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/config/items/svc-seo/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/config/items/svc-seo/")
			var req pfclient.ConfigUpsertRequest
			_ = json.Unmarshal(raw, &req)
			if !req.Encrypted {
				t.Errorf("expected svc-config secret upsert Encrypted=true for %s", key)
			}
			mu.Lock()
			configStore[key] = req.Value
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/config/compat/nacos/v1/cs/configs":
			key := r.URL.Query().Get("dataId")
			mu.Lock()
			val, ok := configStore[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(val))

		case r.URL.Path == "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"dm-token-xyz","expires_in":3600}`))

		case r.URL.Path == "/mp/collect":
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			ga4Payload = m
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case r.URL.Path == "/v1/events:ingest":
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			gadsPayload = m
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"requestId":"req-dm-999"}`))

		case r.URL.Path == "/bing/action/0":
			mu.Lock()
			bingQuery = r.URL.Query()
			bingHeaders = r.Header.Clone()
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.URL.Path == "/v21.0/987654321/events":
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			fbPayload = m
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"events_received":1,"fbtrace_id":"trace-fb-1"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockGateway.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockGateway.URL,
		StaticToken: "svc-token-test",
		HTTPClient:  mockGateway.Client(),
	})
	srv := newTestSeoServer(t, pfc)
	srv.endpoints.GoogleTokenURL = mockGateway.URL + "/oauth/token"
	srv.endpoints.GA4URL = mockGateway.URL
	srv.endpoints.GoogleDMURL = mockGateway.URL
	srv.endpoints.BingURL = mockGateway.URL + "/bing/action/0"
	srv.endpoints.FBGraphURL = mockGateway.URL
	router := srv.router()

	saJSON := generateFakeGoogleSAJSON(t, mockGateway.URL+"/oauth/token")

	createRec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", adminTok, map[string]any{
		"siteKey":                "mmom",
		"name":                   "MMOM Hub",
		"mode":                   "hub",
		"origins":                []string{"www.mmom.com"},
		"ga4Enabled":             true,
		"ga4MeasurementId":       "G-MMOM12345",
		"ga4ApiSecret":           "ga4-super-secret-val",
		"googleAdsEnabled":       true,
		"googleAdsAccount":       "1122334455",
		"googleConversionAction": "66778899",
		"googleSaJson":           saJSON,
		"bingCapiEnabled":        true,
		"bingUetTagId":           "18700999",
		"fbCapiEnabled":          true,
		"fbPixelId":              "987654321",
		"fbAccessToken":          "EAAB-meta-secret-val",
		"fbTestEventCode":        "TEST999",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create site failed (%d): %s", createRec.Code, createRec.Body.String())
	}
	var createdOut struct {
		IngestToken string `json:"ingestToken"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createdOut)
	if !strings.HasPrefix(createdOut.IngestToken, "pfseo_") {
		t.Fatalf("expected pfseo_ one-time ingestToken, got %q", createdOut.IngestToken)
	}

	// Verify GET /api/seo/sites NEVER leaks raw ingestToken or any secret plaintext
	listRec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", adminTok, nil)
	listBody := listRec.Body.String()
	for _, secret := range []string{createdOut.IngestToken, "ga4-super-secret-val", "EAAB-meta-secret-val", "PRIVATE KEY"} {
		if strings.Contains(listBody, secret) {
			t.Fatalf("SECURITY LEAK: GET /api/seo/sites leaked secret %q", secret)
		}
	}

	// Report a purchase conversion with raw Gmail (+tag & dots), raw E.164 phone, gclid, msclkid, and fbclid (no fbc -> must synthesize!)
	rawEmail := "John.Doe+summer2026@GoogleMail.com"
	rawPhone := "+1 (415) 555-2671"
	occurredMS := int64(1733558400123)

	convRec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/ingest", createdOut.IngestToken, map[string]any{
		"kind":        "conversion",
		"event":       "purchase",
		"order_no":    "ORD-9001",
		"occurred_ms": occurredMS,
		"value":       129.50,
		"currency":    "USD",
		"session_id":  "s_abc123",
		"visitor_id":  "v_xyz789",
		"gclid":       "Cj0KCQiAgclidTest",
		"msclkid":     "msclk_test_888",
		"fbclid":      "IwAR_fbclid_777",
		"fbp":         "fb.1.1733550000000.11223344",
		"email":       rawEmail,
		"phone":       rawPhone,
		"user_ref":    "uid_42",
		"client_ip":   "198.51.100.42",
		"user_agent":  "Mozilla/5.0 TestAgent",
		"page_url":    "https://www.mmom.com/checkout/done",
	})
	if convRec.Code != http.StatusAccepted {
		t.Fatalf("ingest conversion failed (%d): %s", convRec.Code, convRec.Body.String())
	}

	wantEmailHash := sha256Hex("johndoe@gmail.com")
	wantPhoneHash := sha256Hex("14155552671")
	wantFbc := fmt.Sprintf("fb.1.%d.IwAR_fbclid_777", occurredMS)

	mu.Lock()
	// Check GA4 MP
	if ga4Payload == nil || ga4Payload["client_id"] != "v_xyz789" {
		t.Fatalf("unexpected GA4 payload: %#v", ga4Payload)
	}
	ga4UD, _ := ga4Payload["user_data"].(map[string]any)
	if ga4UD["sha256_email_address"] != wantEmailHash {
		t.Fatalf("GA4 email hash mismatch: got %v, want %s", ga4UD["sha256_email_address"], wantEmailHash)
	}

	// Check Google Ads Data Manager
	if gadsPayload == nil || gadsPayload["encoding"] != "HEX" {
		t.Fatalf("unexpected Google Ads DM payload: %#v", gadsPayload)
	}

	// Check Bing UET CAPI
	if bingQuery.Get("ti") != "18700999" || bingQuery.Get("msclkid") != "msclk_test_888" || bingQuery.Get("tId") != "ORD-9001" || bingQuery.Get("em") != wantEmailHash {
		t.Fatalf("unexpected Bing UET query: %v", bingQuery)
	}
	if bingHeaders.Get("X-Forwarded-For") != "198.51.100.42" || bingHeaders.Get("User-Agent") != "Mozilla/5.0 TestAgent" {
		t.Fatalf("unexpected Bing UET headers: %v", bingHeaders)
	}

	// Check Meta / Facebook CAPI (event name Purchase + synthesized fbc + hashed em/ph)
	fbData, _ := fbPayload["data"].([]any)
	if len(fbData) != 1 {
		t.Fatalf("expected 1 Meta CAPI event, got %#v", fbPayload)
	}
	fbEv, _ := fbData[0].(map[string]any)
	if fbEv["event_name"] != "Purchase" {
		t.Fatalf("expected Meta event_name=Purchase, got %v", fbEv["event_name"])
	}
	fbUD, _ := fbEv["user_data"].(map[string]any)
	if fbUD["fbc"] != wantFbc {
		t.Fatalf("expected auto-synthesized fbc %q, got %v", wantFbc, fbUD["fbc"])
	}
	emArr, _ := fbUD["em"].([]any)
	phArr, _ := fbUD["ph"].([]any)
	if len(emArr) != 1 || emArr[0] != wantEmailHash || len(phArr) != 1 || phArr[0] != wantPhoneHash {
		t.Fatalf("Meta hashed em/ph mismatch: em=%v ph=%v", emArr, phArr)
	}
	mu.Unlock()

	// CRITICAL Zero-PII Database Audit: inspect raw payload_json in seo_deliveries
	var rawPayloads []string
	if err := srv.db.Table("seo_deliveries").Pluck("payload_json", &rawPayloads).Error; err != nil {
		t.Fatal(err)
	}
	if len(rawPayloads) != 4 {
		t.Fatalf("expected 4 delivery rows, got %d", len(rawPayloads))
	}
	for _, p := range rawPayloads {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "john.doe") || strings.Contains(lower, "johndoe@") || strings.Contains(lower, "415") || strings.Contains(lower, "2671") {
			t.Fatalf("ZERO-PII VIOLATION: raw PII found in seo_deliveries.payload_json: %s", p)
		}
	}
}

// 3. Test End-to-End Relay Mode (Business Site -> Central Hub /public/ingest) + svc-ads Smart click_src Protection & Customer Step/Dwell Timeline!
func TestRelayToHubAndSvcAdsSmartMirror(t *testing.T) {
	priv := setupTestEnv(t)
	bizAdmin := mintUserJWT(t, priv, 1, "bizadmin", "admin", 100)
	hubAdmin := mintUserJWT(t, priv, 2, "hubadmin", "admin", 200)

	var (
		mu           sync.Mutex
		adsPurchases []map[string]any
		adsTracks    []map[string]any
		adsTrackOrig []string
		indexNowHits int
	)

	mockDownstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/ads/purchase":
			if r.Header.Get("Authorization") != "Bearer ads-purchase-secret-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			adsPurchases = append(adsPurchases, m)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case "/api/ads/track":
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			adsTracks = append(adsTracks, m)
			adsTrackOrig = append(adsTrackOrig, r.Header.Get("Origin"))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case "/indexnow":
			mu.Lock()
			indexNowHits++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockDownstream.Close()

	// Spin up Central Hub (ads.mmom.com) httptest instance
	hubSrvObj := newTestSeoServer(t, nil)
	hubSrvObj.endpoints.IndexNowURL = mockDownstream.URL + "/indexnow"
	hubSrvObj.endpoints.AdsInternalURL = mockDownstream.URL + "/api/ads"
	hubHTTP := httptest.NewServer(hubSrvObj.router())
	defer hubHTTP.Close()

	// Create site on Central Hub with IndexNow + svc-ads mirror enabled
	hubCreate := doJSONReq(t, hubSrvObj.router(), http.MethodPost, "/api/seo/sites", hubAdmin, map[string]any{
		"siteKey":          "clearfell",
		"name":             "Clearfell on Central Hub",
		"mode":             "hub",
		"origins":          []string{"www.clearfell.gg"},
		"indexnowEnabled":  true,
		"adsMirrorEnabled": true,
		"adsMirrorMode":    "internal",
		"adsPurchaseToken": "ads-purchase-secret-token",
	})
	if hubCreate.Code != http.StatusCreated {
		t.Fatalf("hub create site failed: %s", hubCreate.Body.String())
	}
	var hubSiteOut struct {
		IngestToken string `json:"ingestToken"`
	}
	_ = json.Unmarshal(hubCreate.Body.Bytes(), &hubSiteOut)

	// Spin up Business Site (www.clearfell.gg) httptest instance in Relay Mode!
	bizSrvObj := newTestSeoServer(t, nil)
	bizHTTP := httptest.NewServer(bizSrvObj.router())
	defer bizHTTP.Close()

	bizCreate := doJSONReq(t, bizSrvObj.router(), http.MethodPost, "/api/seo/sites", bizAdmin, map[string]any{
		"siteKey":          "clearfell",
		"name":             "Clearfell Business Relay",
		"mode":             "relay",
		"origins":          []string{"www.clearfell.gg"},
		"relayHubUrl":      hubHTTP.URL + "/api/seo",
		"relayIngestToken": hubSiteOut.IngestToken,
	})
	if bizCreate.Code != http.StatusCreated {
		t.Fatalf("biz create relay site failed: %s", bizCreate.Body.String())
	}

	// Step A: Browser on www.clearfell.gg sends page_view (step 1) -> add_to_cart (step 2) -> page_exit (step 3 with active dwell_ms=9420, scroll_pct=82)
	for _, ev := range []map[string]any{
		{
			"event":       "page_view",
			"event_id":    "evt-step000001",
			"session_id":  "s_cust_1",
			"visitor_id":  "v_cust_1",
			"path":        "/poe2/currency",
			"step_seq":    1,
			"msclkid":     "msclk_bing_landing_1",
			"occurred_ms": time.Now().UnixMilli() - 10000,
		},
		{
			"event":                "add_to_cart",
			"event_id":             "evt-step000002",
			"session_id":           "s_cust_1",
			"visitor_id":           "v_cust_1",
			"path":                 "/poe2/currency",
			"step_seq":             2,
			"dwell_ms_since_enter": 4100,
			"value":                35.0,
			"msclkid":              "msclk_bing_landing_1",
			"occurred_ms":          time.Now().UnixMilli() - 5000,
		},
		{
			"event":       "page_exit",
			"event_id":    "evt-step000003",
			"session_id":  "s_cust_1",
			"visitor_id":  "v_cust_1",
			"path":        "/poe2/currency",
			"from_path":   "/",
			"step_seq":    3,
			"dwell_ms":    9420,
			"scroll_pct":  82,
			"msclkid":     "msclk_bing_landing_1",
			"occurred_ms": time.Now().UnixMilli() - 500,
		},
	} {
		rec := doJSONReq(t, bizSrvObj.router(), http.MethodPost, "/api/seo/public/collect", "", ev,
			[2]string{"Origin", "https://www.clearfell.gg"})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("browser collect %v failed (%d): %s", ev["event"], rec.Code, rec.Body.String())
		}
	}

	// Step B: Business backend reports 2 purchases via Relay -> Hub -> svc-ads:
	//   Purchase #1: Google gclid -> MUST forward click_id & click_src="gclid" to /api/ads/purchase
	//   Purchase #2: Facebook fbclid -> MUST OMIT click_id/click_src and set utm_source="facebook"!
	//   Purchase #3: Bing msclkid -> MUST OMIT click_id/click_src and set utm_source="bing"!
	for _, p := range []map[string]any{
		{
			"site_key":   "clearfell",
			"event":      "purchase",
			"order_no":   "ORD-GOOGLE-1",
			"value":      50.0,
			"currency":   "USD",
			"session_id": "s_google_1",
			"gclid":      "Cj0KCQiAGoogleClick123",
			"email":      "gbuyer@gmail.com",
		},
		{
			"site_key":   "clearfell",
			"event":      "purchase",
			"order_no":   "ORD-FB-2",
			"value":      75.0,
			"currency":   "USD",
			"session_id": "s_fb_2",
			"fbclid":     "IwARFacebookClick456",
			"email":      "fbbuyer@gmail.com",
		},
		{
			"site_key":   "clearfell",
			"event":      "purchase",
			"order_no":   "ORD-BING-3",
			"value":      90.0,
			"currency":   "USD",
			"session_id": "s_cust_1",
			"msclkid":    "msclk_bing_landing_1",
		},
	} {
		rec := doJSONReq(t, bizSrvObj.router(), http.MethodPost, "/api/seo/conversions", bizAdmin, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("biz conversion report failed (%d): %s", rec.Code, rec.Body.String())
		}
	}

	// Step C: Business backend pushes URL via Relay -> Hub -> IndexNow
	uRec := doJSONReq(t, bizSrvObj.router(), http.MethodPost, "/api/seo/urls", bizAdmin, map[string]any{
		"site_key": "clearfell",
		"urls":     []string{"https://www.clearfell.gg/poe2/divine-orb"},
	})
	if uRec.Code != http.StatusOK {
		t.Fatalf("biz relay url push failed (%d): %s", uRec.Code, uRec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()

	if indexNowHits != 1 {
		t.Fatalf("expected relayed URL push to reach IndexNow once, got %d", indexNowHits)
	}

	// Verify all 3 customer step/dwell events mirrored to /api/ads/track with Origin & integer dwell_ms!
	if len(adsTracks) != 3 {
		t.Fatalf("expected 3 mirrored /api/ads/track events, got %d", len(adsTracks))
	}
	if adsTrackOrig[0] != "https://www.clearfell.gg" {
		t.Fatalf("expected Origin https://www.clearfell.gg on /api/ads/track, got %q", adsTrackOrig[0])
	}
	// On msclkid browser events, click_id must be empty and utm_source must default to "bing"!
	if adsTracks[0]["click_id"] != "" || adsTracks[0]["utm_source"] != "bing" {
		t.Fatalf("msclkid track event leaked click_id or missed utm_source=bing: %#v", adsTracks[0])
	}
	exitProps, _ := adsTracks[2]["props"].(map[string]any)
	if adsTracks[2]["event"] != "page_exit" || exitProps["dwell_ms"] != float64(9420) || exitProps["step_seq"] != float64(3) || exitProps["max_scroll"] != float64(82) {
		t.Fatalf("page_exit dwell/step/scroll props mismatch: %#v", adsTracks[2])
	}

	// Verify all 3 purchases mirrored to /api/ads/purchase with smart click_src protection!
	if len(adsPurchases) != 3 {
		t.Fatalf("expected 3 mirrored /api/ads/purchase events, got %d", len(adsPurchases))
	}
	// Purchase 1 (Google gclid): click_id & click_src preserved!
	if adsPurchases[0]["click_id"] != "Cj0KCQiAGoogleClick123" || adsPurchases[0]["click_src"] != "gclid" {
		t.Fatalf("Google gclid purchase lost click_id/click_src: %#v", adsPurchases[0])
	}
	// Purchase 2 (Facebook fbclid): click_id & click_src MUST be omitted (""), utm_source == "facebook"!
	if adsPurchases[1]["click_id"] != "" || adsPurchases[1]["click_src"] != "" || adsPurchases[1]["utm_source"] != "facebook" {
		t.Fatalf("Facebook fbclid purchase violated smart click_src protection: %#v", adsPurchases[1])
	}
	// Purchase 3 (Bing msclkid): click_id & click_src MUST be omitted (""), utm_source == "bing"!
	if adsPurchases[2]["click_id"] != "" || adsPurchases[2]["click_src"] != "" || adsPurchases[2]["utm_source"] != "bing" {
		t.Fatalf("Bing msclkid purchase violated smart click_src protection: %#v", adsPurchases[2])
	}
}

// 4. Test Browser Probe Guardrails, Multi-Tenant / RBAC Isolation, Retry Queue, and SSRF Blocking!
func TestSecurityGuardrailsMultiTenantAndRetry(t *testing.T) {
	priv := setupTestEnv(t)
	tenantAAdmin := mintUserJWT(t, priv, 10, "adminA", "admin", 101)
	tenantAOper := mintUserJWT(t, priv, 11, "operA", "operator", 101)
	tenantBAdmin := mintUserJWT(t, priv, 20, "adminB", "admin", 202)
	superAdmin := mintUserJWT(t, priv, 1, "root", "admin", 0)

	var flakyAttempts atomic.Int32
	flakyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := flakyAttempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`upstream overloaded`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer flakyUpstream.Close()

	srv := newTestSeoServer(t, nil)
	srv.endpoints.IndexNowURL = flakyUpstream.URL + "/indexnow"
	router := srv.router()

	// 1) Verify /api/seo/public/init.js ETag, 304 Not Modified, and step/dwell API presence
	jsRec := doJSONReq(t, router, http.MethodGet, "/api/seo/public/init.js", "", nil)
	if jsRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for init.js, got %d", jsRec.Code)
	}
	etag := jsRec.Header().Get("ETag")
	if etag == "" || !strings.Contains(jsRec.Body.String(), "window.pfSeo") || !strings.Contains(jsRec.Body.String(), "dwell_ms") || !strings.Contains(jsRec.Body.String(), "getAttribution") {
		t.Fatalf("init.js missing expected probe logic or ETag (%q)", etag)
	}
	notMod := doJSONReq(t, router, http.MethodGet, "/api/seo/public/init.js", "", nil, [2]string{"If-None-Match", etag})
	if notMod.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified with matching ETag, got %d", notMod.Code)
	}

	// 2) RBAC: operator cannot create site (403), Tenant A admin creates site
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", tenantAOper, map[string]any{
		"siteKey": "site-a",
		"name":    "Site A",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when operator creates site, got %d", rec.Code)
	}

	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", tenantAAdmin, map[string]any{
		"siteKey":         "site-a",
		"name":            "Site A",
		"origins":         []string{"shop-a.example.com"},
		"indexnowEnabled": true,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("tenant A create site failed (%d): %s", rec.Code, rec.Body.String())
	}

	// 3) Browser /public/collect MUST reject unregistered Origin AND MUST reject purchase!
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", map[string]any{
		"event": "page_view",
	}, [2]string{"Origin", "https://evil.attacker.org"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unregistered Origin, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", map[string]any{
		"event":    "purchase",
		"order_no": "FAKE-ORDER-1",
		"value":    9999,
	}, [2]string{"Origin", "https://shop-a.example.com"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for browser fake purchase on /public/collect, got %d", rec.Code)
	}

	// 4) Strict Multi-Tenant Isolation: Tenant B Admin cannot see, mutate, or ?tenantId=101 override Tenant A!
	listB := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", tenantBAdmin, nil)
	if strings.Contains(listB.Body.String(), "site-a") {
		t.Fatalf("MULTI-TENANT LEAK: Tenant B saw Tenant A site: %s", listB.Body.String())
	}
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites?tenantId=101", tenantBAdmin, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when Tenant B admin attempts ?tenantId=101 override, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodDelete, "/api/seo/sites/site-a", tenantBAdmin, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when Tenant B attempts to delete Tenant A site, got %d", rec.Code)
	}
	// Platform Superadmin (tenantId=0, role=admin) CAN inspect ?tenantId=101
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites?tenantId=101", superAdmin, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "site-a") {
		t.Fatalf("expected superadmin ?tenantId=101 lookup to succeed, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5) Operator CAN push URLs (seo.push); first upstream attempt returns 503 -> status=="retry", then manual retry -> status=="success"!
	pushRec := doJSONReq(t, router, http.MethodPost, "/api/seo/urls", tenantAOper, map[string]any{
		"site_key": "site-a",
		"urls":     []string{"https://shop-a.example.com/item-1"},
	})
	if pushRec.Code != http.StatusOK {
		t.Fatalf("operator push url failed (%d): %s", pushRec.Code, pushRec.Body.String())
	}
	var pushOut struct {
		Deliveries []SeoDelivery `json:"deliveries"`
	}
	_ = json.Unmarshal(pushRec.Body.Bytes(), &pushOut)
	if len(pushOut.Deliveries) != 1 || pushOut.Deliveries[0].Status != StatusRetry || pushOut.Deliveries[0].HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("expected status=retry (503) on transient failure, got %#v", pushOut.Deliveries)
	}
	delivID := pushOut.Deliveries[0].ID

	// Tenant B cannot retry Tenant A's delivery
	if rec := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/seo/deliveries/%d/retry", delivID), tenantBAdmin, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when Tenant B retries Tenant A delivery, got %d", rec.Code)
	}

	// Tenant A operator retries delivery -> upstream now returns 200 -> status=="success"!
	retryRec := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/seo/deliveries/%d/retry", delivID), tenantAOper, nil)
	if retryRec.Code != http.StatusOK || !strings.Contains(retryRec.Body.String(), `"status":"success"`) {
		t.Fatalf("expected retry to transition delivery to success, got (%d): %s", retryRec.Code, retryRec.Body.String())
	}

	// 6) Console HTML renders cleanly with pf_access cookie SSO
	consoleReq := httptest.NewRequest(http.MethodGet, "/api/seo/console", nil)
	consoleReq.AddCookie(&http.Cookie{Name: "pf_access", Value: tenantAAdmin})
	consoleRec := httptest.NewRecorder()
	router.ServeHTTP(consoleRec, consoleReq)
	if consoleRec.Code != http.StatusOK || !strings.Contains(consoleRec.Body.String(), "Console/Index") {
		t.Fatalf("expected 200 HTML console with pf_access cookie, got %d", consoleRec.Code)
	}

	// 7) Production SSRF Guard (when PFNET_ALLOW_LOCAL_TEST is disabled)
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badURL := range []string{
		"http://127.0.0.1:8080/api/seo",
		"http://169.254.169.254/latest/meta-data/",
		"http://svc-config:8080/api/config",
	} {
		rec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", tenantAAdmin, map[string]any{
			"siteKey":     "ssrf-test",
			"name":        "SSRF Attempt",
			"mode":        "relay",
			"relayHubUrl": badURL,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("SSRF guard failed to block %q: got status %d (%s)", badURL, rec.Code, rec.Body.String())
		}
	}
}

// 5. Test Single-Customer Step-by-Step Journey Timeline, Active Dwell Merging & AI / Heuristic Fallback Diagnosis!
func TestCustomerSessionTimelineAndAIDiagnosis(t *testing.T) {
	priv := setupTestEnv(t)
	tenantAAdmin := mintUserJWT(t, priv, 10, "adminA", "admin", 301)
	tenantBAdmin := mintUserJWT(t, priv, 20, "adminB", "admin", 302)

	var aiAvailable atomic.Bool
	aiAvailable.Store(true)
	var aiPromptCaptured string
	var aiMu sync.Mutex

	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/ai/v1/chat/completions" {
			if !aiAvailable.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"no Route matched with those values"}`))
				return
			}
			raw, _ := io.ReadAll(r.Body)
			aiMu.Lock()
			aiPromptCaptured = string(raw)
			aiMu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "gpt-4o-cro",
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": "## AI 诊断结论\n客户通过 Google 广告 (`gclid`) 落地 `/poe2/divine-orb` 并活跃阅读 18.5s（滚动 88%），随后进入 `/checkout` 停留 51.0s 未完成支付，属于典型结账页支付方式/手续费犹豫流失。",
					},
				}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockAI.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockAI.URL,
		StaticToken: "svc-seo-internal-tok",
		HTTPClient:  mockAI.Client(),
	})
	srv := newTestSeoServer(t, pfc)
	router := srv.router()

	// Create site for Tenant A
	createRec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", tenantAAdmin, map[string]any{
		"siteKey": "clearfell",
		"name":    "Clearfell Main",
		"mode":    "hub",
		"origins": []string{"www.clearfell.gg"},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create site failed (%d): %s", createRec.Code, createRec.Body.String())
	}

	baseMS := time.Now().UnixMilli() - 120000

	// Session 1 (s_hesitate_1): Paid gclid customer -> page_view -> view_item -> page_exit (18500ms, scroll 88%) -> page_view /checkout -> begin_checkout -> page_exit (51000ms) -> drops off!
	hesitateSteps := []map[string]any{
		{
			"event":       "page_view",
			"event_id":    "evt-s1-step001",
			"session_id":  "s_hesitate_1",
			"visitor_id":  "v_buyer_88",
			"step_seq":    1,
			"path":        "/poe2/divine-orb",
			"gclid":       "Cj0KCQiAHesitate99",
			"utm_source":  "google",
			"utm_campaign":"poe2_currency_us",
			"scroll_pct":  25,
			"occurred_ms": baseMS + 1000,
		},
		{
			"event":                "view_item",
			"event_id":             "evt-s1-step002",
			"session_id":           "s_hesitate_1",
			"visitor_id":           "v_buyer_88",
			"step_seq":             2,
			"path":                 "/poe2/divine-orb",
			"gclid":                "Cj0KCQiAHesitate99",
			"dwell_ms_since_enter": 6200,
			"scroll_pct":           65,
			"props":                map[string]any{"sku": "POE2-DIVINE-10"},
			"occurred_ms":          baseMS + 7200,
		},
		{
			"event":       "page_exit",
			"event_id":    "evt-s1-step003",
			"session_id":  "s_hesitate_1",
			"visitor_id":  "v_buyer_88",
			"step_seq":    3,
			"path":        "/poe2/divine-orb",
			"gclid":       "Cj0KCQiAHesitate99",
			"dwell_ms":    18500,
			"scroll_pct":  88,
			"occurred_ms": baseMS + 19500,
		},
		{
			"event":       "page_view",
			"event_id":    "evt-s1-step004",
			"session_id":  "s_hesitate_1",
			"visitor_id":  "v_buyer_88",
			"step_seq":    4,
			"path":        "/checkout",
			"from_path":   "/poe2/divine-orb",
			"gclid":       "Cj0KCQiAHesitate99",
			"occurred_ms": baseMS + 19600,
		},
		{
			"event":                "begin_checkout",
			"event_id":             "evt-s1-step005",
			"session_id":           "s_hesitate_1",
			"visitor_id":           "v_buyer_88",
			"step_seq":             5,
			"path":                 "/checkout",
			"gclid":                "Cj0KCQiAHesitate99",
			"dwell_ms_since_enter": 8400,
			"value":                45.0,
			"currency":             "USD",
			"occurred_ms":          baseMS + 28000,
		},
		{
			"event":       "page_exit",
			"event_id":    "evt-s1-step006",
			"session_id":  "s_hesitate_1",
			"visitor_id":  "v_buyer_88",
			"step_seq":    6,
			"path":        "/checkout",
			"from_path":   "/poe2/divine-orb",
			"gclid":       "Cj0KCQiAHesitate99",
			"dwell_ms":    51000,
			"scroll_pct":  92,
			"occurred_ms": baseMS + 70600,
		},
	}
	for _, ev := range hesitateSteps {
		rec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", ev,
			[2]string{"Origin", "https://www.clearfell.gg"})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("collect step failed (%d): %s", rec.Code, rec.Body.String())
		}
	}

	// Re-sending duplicate event_id must be idempotent (unique partial index on (tenant_id, site_key, event_id))
	dupRec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", hesitateSteps[2],
		[2]string{"Origin", "https://www.clearfell.gg"})
	if dupRec.Code != http.StatusAccepted {
		t.Fatalf("duplicate step collect should be idempotent 202, got %d", dupRec.Code)
	}

	// Session 2 (s_conv_2): Bing msclkid customer who converts with purchase (verify zero raw email in seo_session_steps!)
	_ = doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", map[string]any{
		"event":       "page_view",
		"event_id":    "evt-s2-step001",
		"session_id":  "s_conv_2",
		"visitor_id":  "v_buyer_99",
		"step_seq":    1,
		"path":        "/d4/gold",
		"msclkid":     "msclk_conv_99",
		"occurred_ms": baseMS + 80000,
	}, [2]string{"Origin", "https://www.clearfell.gg"})
	_ = doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", map[string]any{
		"event":       "page_exit",
		"event_id":    "evt-s2-step002",
		"session_id":  "s_conv_2",
		"visitor_id":  "v_buyer_99",
		"step_seq":    2,
		"path":        "/d4/gold",
		"dwell_ms":    14000,
		"scroll_pct":  80,
		"occurred_ms": baseMS + 94000,
	}, [2]string{"Origin", "https://www.clearfell.gg"})
	convRec := doJSONReq(t, router, http.MethodPost, "/api/seo/conversions", tenantAAdmin, map[string]any{
		"site_key":    "clearfell",
		"event":       "purchase",
		"session_id":  "s_conv_2",
		"visitor_id":  "v_buyer_99",
		"order_no":    "ORD-CONV-2026",
		"value":       88.80,
		"currency":    "USD",
		"path":        "/checkout/success",
		"email":       "vip.customer@gmail.com",
		"phone":       "+14158889999",
		"occurred_ms": baseMS + 98000,
	})
	if convRec.Code != http.StatusOK {
		t.Fatalf("purchase report failed (%d): %s", convRec.Code, convRec.Body.String())
	}

	// Verify ZERO raw PII in seo_session_steps
	var stepProps []string
	if err := srv.db.Table("seo_session_steps").Pluck("props_json", &stepProps).Error; err != nil {
		t.Fatal(err)
	}
	for _, sp := range stepProps {
		if strings.Contains(strings.ToLower(sp), "vip.customer") || strings.Contains(sp, "4158889999") {
			t.Fatalf("ZERO-PII VIOLATION in seo_session_steps: %s", sp)
		}
	}

	// Test GET /api/seo/sessions aggregation & filters
	sessListRec := doJSONReq(t, router, http.MethodGet, "/api/seo/sessions?site_key=clearfell", tenantAAdmin, nil)
	if sessListRec.Code != http.StatusOK {
		t.Fatalf("list sessions failed (%d): %s", sessListRec.Code, sessListRec.Body.String())
	}
	var sessListOut struct {
		Sessions []SessionSummary `json:"sessions"`
	}
	_ = json.Unmarshal(sessListRec.Body.Bytes(), &sessListOut)
	if len(sessListOut.Sessions) != 2 {
		t.Fatalf("expected 2 aggregated sessions, got %d", len(sessListOut.Sessions))
	}

	// Filter click_src=gclid&converted=false -> only s_hesitate_1
	gclidRec := doJSONReq(t, router, http.MethodGet, "/api/seo/sessions?site_key=clearfell&click_src=gclid&converted=false", tenantAAdmin, nil)
	var gclidOut struct {
		Sessions []SessionSummary `json:"sessions"`
	}
	_ = json.Unmarshal(gclidRec.Body.Bytes(), &gclidOut)
	if len(gclidOut.Sessions) != 1 || gclidOut.Sessions[0].SessionID != "s_hesitate_1" {
		t.Fatalf("unexpected filtered sessions: %#v", gclidOut.Sessions)
	}
	if gclidOut.Sessions[0].TotalDwellMS != 69500 || gclidOut.Sessions[0].EntryPath != "/poe2/divine-orb" || gclidOut.Sessions[0].ExitPath != "/checkout" || gclidOut.Sessions[0].MaxScrollPct != 92 {
		t.Fatalf("unexpected aggregated metrics on s_hesitate_1: %#v", gclidOut.Sessions[0])
	}

	// Tenant B CANNOT see or analyze Tenant A's sessions!
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sessions/s_hesitate_1", tenantBAdmin, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant session lookup, got %d", rec.Code)
	}

	// Test GET /api/seo/sessions/s_hesitate_1 merged step timeline
	tlRec := doJSONReq(t, router, http.MethodGet, "/api/seo/sessions/s_hesitate_1?site_key=clearfell", tenantAAdmin, nil)
	if tlRec.Code != http.StatusOK {
		t.Fatalf("get session timeline failed (%d): %s", tlRec.Code, tlRec.Body.String())
	}
	var tlOut struct {
		Summary  SessionSummary        `json:"summary"`
		Timeline []SessionTimelineStep `json:"timeline"`
		Steps    []SEOSessionStep      `json:"steps"`
	}
	_ = json.Unmarshal(tlRec.Body.Bytes(), &tlOut)
	if len(tlOut.Steps) != 6 {
		t.Fatalf("expected 6 raw steps, got %d", len(tlOut.Steps))
	}
	// Merged timeline merges the two page_exit events onto the two page_view anchors -> 4 clean action steps!
	if len(tlOut.Timeline) != 4 {
		t.Fatalf("expected 4 merged timeline steps, got %d: %#v", len(tlOut.Timeline), tlOut.Timeline)
	}
	if tlOut.Timeline[0].Event != "page_view" || tlOut.Timeline[0].Path != "/poe2/divine-orb" || tlOut.Timeline[0].DwellMS != 18500 || tlOut.Timeline[0].ScrollPct != 88 {
		t.Fatalf("page_exit dwell_ms=18500 was not merged onto first page_view step: %#v", tlOut.Timeline[0])
	}
	if tlOut.Timeline[2].Event != "page_view" || tlOut.Timeline[2].Path != "/checkout" || tlOut.Timeline[2].DwellMS != 51000 {
		t.Fatalf("checkout page_exit dwell_ms=51000 was not merged onto /checkout page_view: %#v", tlOut.Timeline[2])
	}

	// Test POST /api/seo/sessions/s_hesitate_1/analyze with svc-ai available -> source == "ai"
	aiRec := doJSONReq(t, router, http.MethodPost, "/api/seo/sessions/s_hesitate_1/analyze", tenantAAdmin, map[string]any{
		"site_key": "clearfell",
	})
	if aiRec.Code != http.StatusOK {
		t.Fatalf("analyze session (svc-ai) failed (%d): %s", aiRec.Code, aiRec.Body.String())
	}
	var aiOut struct {
		Source   string   `json:"source"`
		Model    string   `json:"model"`
		Analysis string   `json:"analysis"`
		Signals  []string `json:"signals"`
	}
	_ = json.Unmarshal(aiRec.Body.Bytes(), &aiOut)
	if aiOut.Source != "ai" || aiOut.Model != "gpt-4o-cro" || !strings.Contains(aiOut.Analysis, "18.5s") {
		t.Fatalf("unexpected svc-ai diagnosis response: %#v", aiOut)
	}
	aiMu.Lock()
	if !strings.Contains(aiPromptCaptured, "18500") || !strings.Contains(aiPromptCaptured, "/poe2/divine-orb") {
		t.Fatalf("svc-ai prompt missing step timeline context: %s", aiPromptCaptured)
	}
	aiMu.Unlock()

	// Disable svc-ai (simulating standalone cluster without svc-ai installed) -> automatic heuristic fallback!
	aiAvailable.Store(false)
	pfc.ClearNegativeCache()

	heurRec := doJSONReq(t, router, http.MethodPost, "/api/seo/sessions/s_hesitate_1/analyze", tenantAAdmin, map[string]any{
		"site_key": "clearfell",
	})
	if heurRec.Code != http.StatusOK {
		t.Fatalf("analyze session (heuristic fallback) failed (%d): %s", heurRec.Code, heurRec.Body.String())
	}
	var heurOut struct {
		Source   string   `json:"source"`
		Stage    string   `json:"stage"`
		Analysis string   `json:"analysis"`
		Signals  []string `json:"signals"`
	}
	_ = json.Unmarshal(heurRec.Body.Bytes(), &heurOut)
	if heurOut.Source != "heuristic" || heurOut.Stage != "checkout_abandon" || !strings.Contains(heurOut.Analysis, "结账") {
		t.Fatalf("unexpected heuristic fallback diagnosis: %#v", heurOut)
	}
}

// 6. Batch 2 Verification:
//   - [C-06] role=="user" gets 403 on /api/seo/sites, /api/seo/sessions, and POST /api/seo/sessions/:id/analyze,
//     while /api/seo/me returns 200 and /api/seo/console lazy props return empty lists!
//     Also verify unscoped app token (403) and wrong-scoped service token (403).
//   - [M-06] OBO CallerScopes isolation.
//   - [H-06] ?tenant_id= query support & JSON body tenant_id / tenantId override for pure service tokens on POST /urls and POST /conversions.
func TestSeoReadRBACUserConsoleGuardCallerScopesAndBodyTenantOverride(t *testing.T) {
	priv := setupTestEnv(t)
	t50Admin := mintUserJWT(t, priv, 1, "admin50", "admin", 50)
	t50Oper := mintUserJWT(t, priv, 2, "oper50", "operator", 50)
	t50User := mintUserJWT(t, priv, 3, "user50", "user", 50)
	t60Admin := mintUserJWT(t, priv, 4, "admin60", "admin", 60)
	superAdmin := mintUserJWT(t, priv, 99, "root", "admin", 0)

	mintCustomJWT := func(claims jwt.MapClaims) string {
		claims["iss"] = "pf-auth"
		claims["aud"] = "platfarm"
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	unscopedAppTok := mintCustomJWT(jwt.MapClaims{"tokenType": "app", "tenantId": 50})
	wrongScopeSvcTok := mintCustomJWT(jwt.MapClaims{"tokenType": "service", "svc": "svc-other", "scopes": []string{"other.read"}})
	purePushSvcTok := mintCustomJWT(jwt.MapClaims{"tokenType": "service", "svc": "svc-pay", "scopes": []string{"seo.push"}})
	adminUserWithScopes := mintCustomJWT(jwt.MapClaims{
		"tokenType": "access",
		"userId":    1,
		"username":  "admin50",
		"role":      "admin",
		"tenantId":  50,
		"scopes":    []string{"seo.admin", "seo.read"},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()

	srv := newTestSeoServer(t, nil)
	srv.endpoints.IndexNowURL = upstream.URL + "/indexnow"
	router := srv.router()

	// Seed site + session in Tenant 50
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/sites", t50Admin, map[string]any{
		"siteKey":         "cf-50",
		"name":            "CF 50",
		"origins":         []string{"cf50.example.com"},
		"indexnowEnabled": true,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create site failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/public/collect", "", map[string]any{
		"event":      "page_view",
		"event_id":   "evt-rbac-1",
		"session_id": "sess_rbac_50",
		"visitor_id": "vis_rbac_50",
		"path":       "/gold",
		"step_seq":   1,
	}, [2]string{"Origin", "https://cf50.example.com"}); rec.Code != http.StatusAccepted {
		t.Fatalf("collect failed: %d", rec.Code)
	}

	// 1) role=="user": /api/seo/me -> 200; /sites, /sessions, /sessions/:id/analyze, /deliveries -> 403!
	if meRec := doJSONReq(t, router, http.MethodGet, "/api/seo/me", t50User, nil); meRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/seo/me for role=user, got %d: %s", meRec.Code, meRec.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/seo/sites"},
		{http.MethodGet, "/api/seo/sessions"},
		{http.MethodGet, "/api/seo/sessions/sess_rbac_50"},
		{http.MethodPost, "/api/seo/sessions/sess_rbac_50/analyze"},
		{http.MethodGet, "/api/seo/deliveries"},
	} {
		rec := doJSONReq(t, router, tc.method, tc.path, t50User, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for role=user on %s %s, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Operator CAN read sites, sessions, and analyze session (200)
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", t50Oper, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for role=operator on GET /sites, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/sessions/sess_rbac_50/analyze", t50Oper, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for role=operator on POST /sessions/:id/analyze, got %d", rec.Code)
	}

	// Unscoped app token & wrong-scoped service token -> 403 on GET /api/seo/sites
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", unscopedAppTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unscoped app token, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", wrongScopeSvcTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong-scoped service token, got %d", rec.Code)
	}

	// [M-06] OBO CallerScopes isolation: wrongScopeSvcTok + adminUserWithScopes -> 403!
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites", wrongScopeSvcTok, nil,
		[2]string{"X-PF-User-Token", adminUserWithScopes}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when OBO CallerScopes lacks seo.read, got %d", rec.Code)
	}

	// Console lazy props guard: role=="user" receives empty lists ([]), whereas admin sees tenant data!
	userConsole := doJSONReq(t, router, http.MethodGet, "/api/seo/console", t50User, nil, [2]string{"X-Inertia", "true"})
	if userConsole.Code != http.StatusOK {
		t.Fatalf("expected 200 Inertia JSON on /console for authenticated user, got %d: %s", userConsole.Code, userConsole.Body.String())
	}
	var ucPage struct {
		Props struct {
			Sites      []any `json:"sites"`
			Deliveries []any `json:"deliveries"`
			Sessions   []any `json:"sessions"`
		} `json:"props"`
	}
	if err := json.Unmarshal(userConsole.Body.Bytes(), &ucPage); err != nil {
		t.Fatal(err)
	}
	if len(ucPage.Props.Sites) != 0 || len(ucPage.Props.Deliveries) != 0 || len(ucPage.Props.Sessions) != 0 {
		t.Fatalf("SECURITY LEAK: role=user console leaked tenant data: %+v", ucPage.Props)
	}

	// [H-06] ?tenant_id= snake_case query param works for superadmin
	if rec := doJSONReq(t, router, http.MethodGet, "/api/seo/sites?tenant_id=50", superAdmin, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cf-50") {
		t.Fatalf("expected ?tenant_id=50 query override to succeed for superadmin, got %d: %s", rec.Code, rec.Body.String())
	}

	// [H-06] Body tenant_id / tenantId override for pure service tokens on POST /urls and POST /conversions (and 403 for cross-tenant admin)
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/urls", t60Admin, map[string]any{
		"tenant_id": 50,
		"site_key":  "cf-50",
		"urls":      []string{"https://cf50.example.com/p1"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 60 admin passes body tenant_id=50, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/urls", purePushSvcTok, map[string]any{
		"tenant_id": 50,
		"site_key":  "cf-50",
		"urls":      []string{"https://cf50.example.com/p1"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("pure service token POST /urls with body tenant_id=50 failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/seo/conversions", purePushSvcTok, map[string]any{
		"tenantId": 50,
		"site_key": "cf-50",
		"event":    "purchase",
		"order_no": "ORD-SVC-50",
		"value":    19.99,
		"currency": "USD",
	}); rec.Code != http.StatusOK {
		t.Fatalf("pure service token POST /conversions with body tenantId=50 failed: %d %s", rec.Code, rec.Body.String())
	}
}
