package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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

func newTestReviewsServer(t *testing.T, pfc *pfclient.Client) *server {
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
	srv.externalHTTP = &http.Client{Timeout: 5 * time.Second}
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

// 1. Test Unit Config, Zero-Secret Leak, Post-Order Automatic Invitations (Trustpilot API + Direct Evaluate Fallback + svc-notify), and Zero-PII Email Hashing.
func TestUnitConfigZeroSecretAndInvitationsZeroPII(t *testing.T) {
	priv := setupTestEnv(t)
	adminTok := mintUserJWT(t, priv, 1, "alice", "admin", 10)
	paySvcTok := mintServiceJWT(t, priv, "svc-pay", 10, "svc-reviews:reviews.invite")

	var (
		mu             sync.Mutex
		configVault    = map[string]string{}
		notifyEmails   []pfclient.NotifyRequest
		tpInviteBodies []map[string]any
		tpOAuthHits    atomic.Int32
	)

	mockCluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/config/items/svc-reviews/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/config/items/svc-reviews/")
			var req pfclient.ConfigUpsertRequest
			_ = json.Unmarshal(raw, &req)
			if !req.Encrypted {
				t.Errorf("expected svc-config secret upsert Encrypted=true for %s", key)
			}
			mu.Lock()
			configVault[key] = req.Value
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/config/compat/nacos/v1/cs/configs":
			key := r.URL.Query().Get("dataId")
			mu.Lock()
			val, ok := configVault[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(val))

		case r.Method == http.MethodPost && r.URL.Path == "/api/notify/send":
			var req pfclient.NotifyRequest
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			notifyEmails = append(notifyEmails, req)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/oauth-business-users-for-applications/accesstoken":
			tpOAuthHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tp-oauth-tok-777","expires_in":3600}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1/private/business-units/bu_cf_001/invitation-links":
			if r.Header.Get("Authorization") != "Bearer tp-oauth-tok-777" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			mu.Lock()
			tpInviteBodies = append(tpInviteBodies, m)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"inv-1001","url":"https://www.trustpilot.com/evaluate-link/cf-inv-1001"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockCluster.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockCluster.URL,
		StaticToken: "svc-reviews-internal-tok",
		HTTPClient:  mockCluster.Client(),
	})
	srv := newTestReviewsServer(t, pfc)
	srv.endpoints.APIBaseURL = mockCluster.URL
	srv.endpoints.InvitationsBaseURL = mockCluster.URL
	router := srv.router()

	// Create site #1 ("clearfell") with Trustpilot OAuth key+secret
	createRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", adminTok, map[string]any{
		"site_key":              "clearfell",
		"name":                  "Clearfell",
		"domain":                "www.clearfell.gg",
		"origins":               []string{"www.clearfell.gg", "clearfell.gg"},
		"business_unit_id":      "bu_cf_001",
		"tp_api_key":            "tp-key-super-secret",
		"tp_api_secret":         "tp-sec-ultra-secret",
		"auto_email_enabled":    true,
		"reward_enabled":        true,
		"reward_min_stars":      1,
		"reward_coins":          150,
		"reward_draws":          2,
		"lottery_campaign_code": "cf-wheel",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create unit failed (%d): %s", createRec.Code, createRec.Body.String())
	}
	var createdOut struct {
		WebhookSecret string     `json:"webhook_secret"`
		Unit          ReviewUnit `json:"unit"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createdOut)
	if !strings.HasPrefix(createdOut.WebhookSecret, "pftr_") {
		t.Fatalf("expected pftr_ one-time webhook_secret, got %q", createdOut.WebhookSecret)
	}

	// Verify GET /api/reviews/units & GET /api/reviews/units/clearfell NEVER leak secrets
	for _, ep := range []string{"/api/reviews/units", "/api/reviews/units/clearfell"} {
		rec := doJSONReq(t, router, http.MethodGet, ep, adminTok, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed (%d)", ep, rec.Code)
		}
		bodyStr := rec.Body.String()
		for _, secret := range []string{"tp-key-super-secret", "tp-sec-ultra-secret", createdOut.WebhookSecret} {
			if strings.Contains(bodyStr, secret) {
				t.Fatalf("SECURITY LEAK: %s leaked plaintext secret %q", ep, secret)
			}
		}
	}

	// Inspect local SQLite fallback vault table to ensure ciphertext is NOT plaintext
	var cipherRows []string
	if err := srv.db.Table("review_secret_vault").Pluck("ciphertext", &cipherRows).Error; err != nil {
		t.Fatal(err)
	}
	for _, ciph := range cipherRows {
		if strings.Contains(ciph, "tp-key-super-secret") || strings.Contains(ciph, "tp-sec-ultra-secret") || strings.Contains(ciph, createdOut.WebhookSecret) {
			t.Fatalf("SECURITY LEAK: review_secret_vault stored unencrypted secret: %s", ciph)
		}
	}

	// Post-order automatic invitation via service token (svc-pay -> svc-reviews)
	invRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", paySvcTok, map[string]any{
		"site_key":       "clearfell",
		"order_no":       "ORD-2026-1001",
		"buyer_user_id":  42,
		"customer_email": "Alex.Gamer+poe2@GoogleMail.com",
		"customer_name":  "Alex (Alex.Gamer@gmail.com)",
		"locale":         "en-US",
		"redirect_url":   "https://www.clearfell.gg/orders/ORD-2026-1001",
	})
	if invRec.Code != http.StatusCreated {
		t.Fatalf("create invitation failed (%d): %s", invRec.Code, invRec.Body.String())
	}
	var invOut struct {
		Deduplicated bool             `json:"deduplicated"`
		Invitation   ReviewInvitation `json:"invitation"`
	}
	_ = json.Unmarshal(invRec.Body.Bytes(), &invOut)
	if invOut.Invitation.LinkSource != LinkSourceTrustpilotAPI || invOut.Invitation.InvitationURL != "https://www.trustpilot.com/evaluate-link/cf-inv-1001" {
		t.Fatalf("unexpected invitation result: %#v", invOut.Invitation)
	}
	wantEmailHash := sha256Hex("alexgamer@gmail.com")
	if invOut.Invitation.EmailHash != wantEmailHash {
		t.Fatalf("email_hash mismatch: got %q, want %q", invOut.Invitation.EmailHash, wantEmailHash)
	}
	if invOut.Invitation.NotifyStatus != NotifyStatusSent {
		t.Fatalf("expected notify_status=sent, got %q", invOut.Invitation.NotifyStatus)
	}

	// Duplicate POST /api/reviews/invitations for same order_no must be idempotent and NOT send a 2nd email!
	dupRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", paySvcTok, map[string]any{
		"site_key":       "clearfell",
		"order_no":       "ORD-2026-1001",
		"buyer_user_id":  42,
		"customer_email": "Alex.Gamer+poe2@GoogleMail.com",
	})
	if dupRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on duplicate invitation, got %d: %s", dupRec.Code, dupRec.Body.String())
	}
	mu.Lock()
	if len(notifyEmails) != 1 || len(tpInviteBodies) != 1 || tpInviteBodies[0]["referenceId"] != "ORD-2026-1001" {
		t.Fatalf("expected exactly 1 notify email & 1 TP invite call, got emails=%d tp=%d", len(notifyEmails), len(tpInviteBodies))
	}
	mu.Unlock()
	if tpOAuthHits.Load() != 1 {
		t.Fatalf("expected 1 cached OAuth token exchange, got %d", tpOAuthHits.Load())
	}

	// CRITICAL Zero-PII Database Audit: inspect raw review_invitations row in SQLite
	var dbInv ReviewInvitation
	if err := srv.db.First(&dbInv, invOut.Invitation.ID).Error; err != nil {
		t.Fatal(err)
	}
	rawDump, _ := json.Marshal(dbInv)
	lowerDump := strings.ToLower(string(rawDump))
	for _, pii := range []string{"alex.gamer", "alexgamer@", "googlemail.com", "@gmail.com"} {
		if strings.Contains(lowerDump, pii) {
			t.Fatalf("ZERO-PII VIOLATION: raw email leaked in review_invitations row: %s", string(rawDump))
		}
	}

	// Create site #2 ("gamesites") WITHOUT Trustpilot API credentials -> verify direct evaluate URL fallback
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", adminTok, map[string]any{
		"site_key":           "gamesites",
		"name":               "GameSites",
		"domain":             "www.gamesites.gg",
		"auto_email_enabled": false,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create gamesites failed: %s", rec.Body.String())
	}
	fbInvRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", paySvcTok, map[string]any{
		"site_key":       "gamesites",
		"order_no":       "ORD-GS-2002",
		"customer_email": "bob@example.org",
	})
	if fbInvRec.Code != http.StatusCreated {
		t.Fatalf("fallback invitation failed (%d): %s", fbInvRec.Code, fbInvRec.Body.String())
	}
	var fbOut struct {
		Invitation ReviewInvitation `json:"invitation"`
	}
	_ = json.Unmarshal(fbInvRec.Body.Bytes(), &fbOut)
	if fbOut.Invitation.LinkSource != LinkSourceEvaluateURL || fbOut.Invitation.InvitationURL != "https://www.trustpilot.com/evaluate/www.gamesites.gg?ref=ORD-GS-2002" {
		t.Fatalf("unexpected direct evaluate URL fallback: %#v", fbOut.Invitation)
	}
}

// 2. Test Trustpilot API Sync, Constant-Time Webhook Verification, Neutral Verified Review Reward Engine (Idempotent Billing + Lottery), Buyer Claim, and Storefront Widget ETag + Schema.org JSON-LD.
func TestSyncWebhookIdempotentRewardsAndWidgetJSONLD(t *testing.T) {
	priv := setupTestEnv(t)
	adminTok := mintUserJWT(t, priv, 1, "alice", "admin", 20)
	buyer42Tok := mintUserJWT(t, priv, 42, "buyer42", "user", 20)
	buyer77Tok := mintUserJWT(t, priv, 77, "buyer77", "user", 20)
	attacker88Tok := mintUserJWT(t, priv, 88, "mallory", "user", 20)

	var (
		mu           sync.Mutex
		billingCalls []pfclient.LedgerMutationRequest
		lotteryCalls []map[string]any
	)

	mockBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/business-units/bu_cf_999":
			if r.Header.Get("apikey") != "tp-public-apikey-999" || r.Header.Get("Authorization") != "Bearer tp-access-tok-999" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "bu_cf_999",
				"displayName": "Clearfell",
				"score": { "trustScore": 4.9, "stars": 5 },
				"numberOfReviews": {
					"total": 1280,
					"oneStar": 4,
					"twoStars": 2,
					"threeStars": 14,
					"fourStars": 110,
					"fiveStars": 1150
				}
			}`))

		case r.Method == http.MethodGet && r.URL.Path == "/v1/business-units/bu_cf_999/reviews":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"reviews": [
					{
						"id": "rev_sync_1001",
						"stars": 5,
						"title": "Instant PoE2 Divine Orbs!",
						"text": "Delivered within 2 minutes after checkout. Best trading site!",
						"language": "en",
						"referenceId": "ORD-CF-1001",
						"isVerified": true,
						"createdAt": "2026-12-07T08:00:00Z",
						"consumer": { "displayName": "Marcus K." }
					},
					{
						"id": "rev_uninvited_9999",
						"stars": 5,
						"title": "Random unverified review",
						"text": "No matching order invitation so must not trigger reward",
						"language": "en",
						"referenceId": "FAKE-ORDER-9999",
						"isVerified": true,
						"createdAt": "2026-12-06T12:00:00Z",
						"consumer": { "displayName": "Anon" }
					}
				]
			}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/billing/topup":
			var req pfclient.LedgerMutationRequest
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			billingCalls = append(billingCalls, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":20,"balance":500,"entryId":1}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/lottery/tickets/grant":
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			lotteryCalls = append(lotteryCalls, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"granted":2}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockBackend.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockBackend.URL,
		StaticToken: "svc-reviews-internal-tok",
		HTTPClient:  mockBackend.Client(),
	})
	srv := newTestReviewsServer(t, pfc)
	srv.endpoints.APIBaseURL = mockBackend.URL
	srv.endpoints.InvitationsBaseURL = mockBackend.URL
	router := srv.router()

	// Step 1: Create Clearfell unit with neutral compliance reward_min_stars=1, reward_coins=200, reward_draws=3
	createRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", adminTok, map[string]any{
		"site_key":              "clearfell",
		"name":                  "Clearfell",
		"domain":                "www.clearfell.gg",
		"origins":               []string{"www.clearfell.gg"},
		"business_unit_id":      "bu_cf_999",
		"tp_api_key":            "tp-public-apikey-999",
		"tp_access_token":       "tp-access-tok-999",
		"auto_email_enabled":    false,
		"reward_enabled":        true,
		"reward_min_stars":      1,
		"reward_coins":          200,
		"reward_draws":          3,
		"lottery_campaign_code": "christmas-2026",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create unit failed: %s", createRec.Body.String())
	}
	var unitCreated struct {
		WebhookSecret string `json:"webhook_secret"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &unitCreated)

	// Step 2: Create 2 real order invitations (ORD-CF-1001 for buyer #42, ORD-CF-1002 for buyer #42)
	for _, ord := range []string{"ORD-CF-1001", "ORD-CF-1002"} {
		rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", adminTok, map[string]any{
			"site_key":       "clearfell",
			"order_no":       ord,
			"buyer_user_id":  42,
			"customer_email": "buyer42@clearfell.gg",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create invitation %s failed: %s", ord, rec.Body.String())
		}
	}

	// Step 3: Trigger Trustpilot API Sync -> ORD-CF-1001 matches & rewards ONCE; FAKE-ORDER-9999 MUST NOT reward!
	syncRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units/clearfell/sync", adminTok, nil)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("sync unit failed (%d): %s", syncRec.Code, syncRec.Body.String())
	}
	mu.Lock()
	if len(billingCalls) != 1 || len(lotteryCalls) != 1 {
		t.Fatalf("expected exactly 1 billing & 1 lottery reward after sync, got billing=%d lottery=%d", len(billingCalls), len(lotteryCalls))
	}
	if billingCalls[0].IdempotencyKey != "tr-coin-clearfell-rev_sync_1001" || billingCalls[0].Amount != 200 || billingCalls[0].TenantID != 20 {
		t.Fatalf("unexpected billing call: %#v", billingCalls[0])
	}
	if lotteryCalls[0]["idempotencyKey"] != "tr-draw-clearfell-rev_sync_1001" || lotteryCalls[0]["campaign_code"] != "christmas-2026" || lotteryCalls[0]["count"] != float64(3) {
		t.Fatalf("unexpected lottery call: %#v", lotteryCalls[0])
	}
	mu.Unlock()

	// Step 4: Webhook authentication guardrails (missing token -> 401, wrong token -> 401)
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/clearfell", "", map[string]any{"id": "x"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing webhook token, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/clearfell", "", map[string]any{"id": "x"},
		[2]string{"X-TP-Webhook-Token", "pftr_wrong_token_value_123456"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong webhook token, got %d", rec.Code)
	}

	// Step 5: Valid Trustpilot Webhook (honest 2-star verified review for ORD-CF-1002 -> neutral incentive reward_min_stars=1 rewards!)
	webhookBody := map[string]any{
		"events": []map[string]any{
			{
				"eventName": "service-review-created",
				"version":   "1",
				"eventData": map[string]any{
					"id":          "rev_wh_1002",
					"stars":       2,
					"title":       "Slight delay on weekend",
					"text":        "Took 20 minutes instead of 5, support apologized.",
					"language":    "en",
					"referenceId": "ORD-CF-1002",
					"isVerified":  true,
					"createdAt":   "2026-12-07T09:00:00Z",
					"consumer":    map[string]any{"displayName": "Honest Buyer"},
				},
			},
		},
	}
	whRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/clearfell", "", webhookBody,
		[2]string{"X-TP-Webhook-Token", unitCreated.WebhookSecret})
	if whRec.Code != http.StatusOK {
		t.Fatalf("valid webhook failed (%d): %s", whRec.Code, whRec.Body.String())
	}

	// Deliver duplicate webhook 2 more times AND re-run API sync -> MUST NEVER double-reward!
	for i := 0; i < 2; i++ {
		dupWH := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/clearfell", "", webhookBody,
			[2]string{"X-TP-Webhook-Token", unitCreated.WebhookSecret})
		if dupWH.Code != http.StatusOK {
			t.Fatalf("duplicate webhook %d failed (%d)", i, dupWH.Code)
		}
	}
	if reSync := doJSONReq(t, router, http.MethodPost, "/api/reviews/units/clearfell/sync", adminTok, nil); reSync.Code != http.StatusOK {
		t.Fatalf("re-sync failed (%d)", reSync.Code)
	}

	mu.Lock()
	if len(billingCalls) != 2 || len(lotteryCalls) != 2 {
		t.Fatalf("IDEMPOTENCY FAILURE: expected total 2 billing & 2 lottery calls after duplicate webhooks/syncs, got billing=%d lottery=%d",
			len(billingCalls), len(lotteryCalls))
	}
	if billingCalls[1].IdempotencyKey != "tr-coin-clearfell-rev_wh_1002" || lotteryCalls[1]["idempotencyKey"] != "tr-draw-clearfell-rev_wh_1002" {
		t.Fatalf("unexpected 2nd reward idempotency keys: billing=%s lottery=%v", billingCalls[1].IdempotencyKey, lotteryCalls[1]["idempotencyKey"])
	}
	mu.Unlock()

	// Step 6: Test Buyer Claim (POST /api/reviews/claim) & ownership protection
	// Temporarily pause auto-rewards while review arrives, then re-enable and let buyer #77 claim their own order ORD-CF-1003
	_ = doJSONReq(t, router, http.MethodPut, "/api/reviews/units/clearfell", adminTok, map[string]any{"reward_enabled": false})
	_ = doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", adminTok, map[string]any{
		"site_key":      "clearfell",
		"order_no":      "ORD-CF-1003",
		"buyer_user_id": 77,
	})
	_ = doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/clearfell", "", map[string]any{
		"id":          "rev_claim_1003",
		"stars":       5,
		"title":       "Smooth claimable review",
		"text":        "Awesome service!",
		"referenceId": "ORD-CF-1003",
		"isVerified":  true,
	}, [2]string{"Authorization", "Bearer " + unitCreated.WebhookSecret})
	_ = doJSONReq(t, router, http.MethodPut, "/api/reviews/units/clearfell", adminTok, map[string]any{"reward_enabled": true})

	// Attacker #88 and Buyer #42 MUST NOT be allowed to claim Buyer #77's ORD-CF-1003
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/claim", attacker88Tok, map[string]any{
		"site_key": "clearfell",
		"order_no": "ORD-CF-1003",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when attacker claims another user's order, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/claim", buyer42Tok, map[string]any{
		"site_key": "clearfell",
		"order_no": "ORD-CF-1003",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when buyer42 claims buyer77's order, got %d", rec.Code)
	}

	// Buyer #77 claims ORD-CF-1003 -> succeeds once, second claim is a no-op
	claim1 := doJSONReq(t, router, http.MethodPost, "/api/reviews/claim", buyer77Tok, map[string]any{
		"site_key": "clearfell",
		"order_no": "ORD-CF-1003",
	})
	if claim1.Code != http.StatusOK {
		t.Fatalf("buyer77 claim failed (%d): %s", claim1.Code, claim1.Body.String())
	}
	claim2 := doJSONReq(t, router, http.MethodPost, "/api/reviews/claim", buyer77Tok, map[string]any{
		"site_key": "clearfell",
		"order_no": "ORD-CF-1003",
	})
	if claim2.Code != http.StatusOK {
		t.Fatalf("buyer77 repeat claim failed (%d)", claim2.Code)
	}
	mu.Lock()
	if len(billingCalls) != 3 || len(lotteryCalls) != 3 {
		t.Fatalf("expected total 3 billing & 3 lottery calls after buyer77 claim + repeat claim, got %d / %d", len(billingCalls), len(lotteryCalls))
	}
	mu.Unlock()

	// Step 7: Curate review rev_sync_1001 and verify public storefront widget (/public/:siteKey/widget) ETag, CORS, and Schema.org AggregateRating JSON-LD!
	var syncItem ReviewItem
	if err := srv.db.Where("external_review_id = ?", "rev_sync_1001").First(&syncItem).Error; err != nil {
		t.Fatal(err)
	}
	patchRec := doJSONReq(t, router, http.MethodPatch, "/api/reviews/items/1", adminTok, map[string]any{"curated": true})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch curated failed (%d): %s", patchRec.Code, patchRec.Body.String())
	}

	wRec := doJSONReq(t, router, http.MethodGet, "/api/reviews/public/clearfell/widget?locale=en", "", nil,
		[2]string{"Origin", "https://www.clearfell.gg"})
	if wRec.Code != http.StatusOK {
		t.Fatalf("public widget failed (%d): %s", wRec.Code, wRec.Body.String())
	}
	if gotCORS := wRec.Header().Get("Access-Control-Allow-Origin"); gotCORS != "https://www.clearfell.gg" {
		t.Fatalf("expected CORS origin https://www.clearfell.gg, got %q", gotCORS)
	}
	etag := wRec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"sha256-`) {
		t.Fatalf("expected SHA-256 ETag header, got %q", etag)
	}

	var widget WidgetResponse
	if err := json.Unmarshal(wRec.Body.Bytes(), &widget); err != nil {
		t.Fatalf("decode widget JSON: %v", err)
	}
	if widget.TrustScore != 4.9 || widget.Stars != 5 || widget.ReviewLink != "https://www.trustpilot.com/review/www.clearfell.gg" {
		t.Fatalf("unexpected widget summary: %#v", widget)
	}
	if widget.Distribution["5"] < 1150 || len(widget.Reviews) < 3 || widget.Reviews[0].ID != syncItem.ExternalReviewID || !widget.Reviews[0].Curated {
		t.Fatalf("expected curated review first & distribution populated, got reviews=%#v dist=%v", widget.Reviews, widget.Distribution)
	}
	agg, _ := widget.JSONLD["aggregateRating"].(map[string]any)
	if widget.JSONLD["@context"] != "https://schema.org" || agg["@type"] != "AggregateRating" || agg["ratingValue"] != "4.9" {
		t.Fatalf("invalid Schema.org AggregateRating JSON-LD: %#v", widget.JSONLD)
	}
	if !strings.HasPrefix(widget.JSONLDScript, `<script type="application/ld+json">`) {
		t.Fatalf("missing json_ld_script tag: %s", widget.JSONLDScript)
	}

	// Conditional GET with If-None-Match -> 304 Not Modified
	notMod := doJSONReq(t, router, http.MethodGet, "/api/reviews/public/clearfell/widget?locale=en", "", nil,
		[2]string{"If-None-Match", etag},
		[2]string{"Origin", "https://www.clearfell.gg"})
	if notMod.Code != http.StatusNotModified || notMod.Body.Len() != 0 {
		t.Fatalf("expected 304 Not Modified with empty body, got %d (%d bytes)", notMod.Code, notMod.Body.Len())
	}

	// Disallowed CORS Origin on whitelisted site -> 403 Forbidden
	badOrigin := doJSONReq(t, router, http.MethodGet, "/api/reviews/public/clearfell/widget?locale=en", "", nil,
		[2]string{"Origin", "https://evil-phish.example.org"})
	if badOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed Origin, got %d", badOrigin.Code)
	}
}

// 3. Test Multi-Tenant Isolation (Tenant Admin vs Platform Superadmin), RBAC Guardrails, and Anti-SSRF Validation.
func TestMultiTenantIsolationRBACAndSSRF(t *testing.T) {
	priv := setupTestEnv(t)
	tenantAAdmin := mintUserJWT(t, priv, 10, "adminA", "admin", 101)
	tenantAOper := mintUserJWT(t, priv, 11, "operA", "operator", 101)
	tenantAUser := mintUserJWT(t, priv, 12, "userA", "user", 101)
	tenantBAdmin := mintUserJWT(t, priv, 20, "adminB", "admin", 202)
	superAdmin := mintUserJWT(t, priv, 1, "root", "admin", 0)

	srv := newTestReviewsServer(t, nil)
	router := srv.router()

	// Contract-test probe (/api/reviews/me): unauthenticated -> 401, valid -> 200, tampered -> 401
	if rec := doJSONReq(t, router, http.MethodGet, "/api/reviews/me", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token on /me, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodGet, "/api/reviews/me", tenantAAdmin, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token on /me, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodGet, "/api/reviews/me", tenantAAdmin[:len(tenantAAdmin)-2]+"xx", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with tampered token on /me, got %d", rec.Code)
	}

	// RBAC: operator cannot create units (403); plain user cannot read management units/invitations (403)
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", tenantAOper, map[string]any{
		"site_key": "mmom",
		"name":     "MMOM",
		"domain":   "www.mmom.com",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when operator creates unit, got %d", rec.Code)
	}
	if rec := doJSONReq(t, router, http.MethodGet, "/api/reviews/invitations", tenantAUser, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when plain user lists tenant invitations, got %d", rec.Code)
	}

	// Tenant A Admin creates unit "mmom" + order invitation
	createA := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", tenantAAdmin, map[string]any{
		"site_key": "mmom",
		"name":     "MMOM Tenant A",
		"domain":   "www.mmom.com",
	})
	if createA.Code != http.StatusCreated {
		t.Fatalf("tenant A create unit failed: %s", createA.Body.String())
	}
	// Operator in Tenant A CAN create order invitations and list units
	if rec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", tenantAOper, map[string]any{
		"site_key": "mmom",
		"order_no": "ORD-A-1",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("expected operator to create invitation (201), got %d: %s", rec.Code, rec.Body.String())
	}

	// Tenant B Admin CANNOT see Tenant A's units or override ?tenantId=101!
	listB := doJSONReq(t, router, http.MethodGet, "/api/reviews/units", tenantBAdmin, nil)
	var bUnits struct {
		Units []unitStatsView `json:"units"`
	}
	_ = json.Unmarshal(listB.Body.Bytes(), &bUnits)
	if len(bUnits.Units) != 0 {
		t.Fatalf("TENANT ISOLATION VIOLATION: tenant B saw %d units from tenant A", len(bUnits.Units))
	}
	if crossRec := doJSONReq(t, router, http.MethodGet, "/api/reviews/units?tenantId=101", tenantBAdmin, nil); crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant B admin passes ?tenantId=101, got %d", crossRec.Code)
	}
	if delCross := doJSONReq(t, router, http.MethodDelete, "/api/reviews/units/mmom", tenantBAdmin, nil); delCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant B tries to delete tenant A's unit, got %d", delCross.Code)
	}

	// Platform Superadmin (role="admin" && tenantId=0) CAN inspect ?tenantId=101
	superRec := doJSONReq(t, router, http.MethodGet, "/api/reviews/units?tenantId=101", superAdmin, nil)
	if superRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for platform superadmin ?tenantId=101, got %d", superRec.Code)
	}
	var superUnits struct {
		Units []unitStatsView `json:"units"`
	}
	_ = json.Unmarshal(superRec.Body.Bytes(), &superUnits)
	if len(superUnits.Units) != 1 || superUnits.Units[0].SiteKey != "mmom" {
		t.Fatalf("expected superadmin to inspect tenant 101 unit mmom, got %#v", superUnits.Units)
	}

	// Embedded Inertia Vue 3 + pf-ui Console renders via same-origin pf_access cookie
	cReq := httptest.NewRequest(http.MethodGet, "/api/reviews/console", nil)
	cReq.AddCookie(&http.Cookie{Name: "pf_access", Value: tenantAAdmin})
	cRec := httptest.NewRecorder()
	router.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusOK || !strings.Contains(cRec.Body.String(), "/platform/ui/v1/pf-ui.js") || !strings.Contains(cRec.Body.String(), "Console/Index") {
		t.Fatalf("expected embedded pf-ui console HTML (200), got %d: %s", cRec.Code, clipStr(cRec.Body.String(), 300))
	}

	// Anti-SSRF: disable PFNET_ALLOW_LOCAL_TEST and verify cloud metadata & internal core-net redirect_url are blocked!
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/internal",
		"http://svc-config:8080/api/config/items",
	} {
		ssrfRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", tenantAAdmin, map[string]any{
			"site_key":     "mmom",
			"order_no":     "ORD-SSRF-TEST",
			"redirect_url": badURL,
		})
		if ssrfRec.Code != http.StatusBadRequest {
			t.Fatalf("SSRF GUARD FAILURE: expected 400 for redirect_url=%q, got %d (%s)", badURL, ssrfRec.Code, ssrfRec.Body.String())
		}
	}
}

// 4. Batch 2 Verification:
//   - [C-04] Guest review (buyer_user_id <= 0) skips personal coin & lottery disbursement with note "guest review (no buyer_user_id)";
//     verified buyer review with empty lottery_campaign_code sends source="reviews", source_ref=ExternalReviewID, and omits campaign_code.
//   - [M-06] OBO CallerScopes isolation.
//   - [H-06] Pure service token JSON body tenant_id / tenantId override on POST /api/reviews/invitations.
func TestGuestReviewSkipLotteryGrantContractAndBodyTenantOverride(t *testing.T) {
	priv := setupTestEnv(t)
	t30Admin := mintUserJWT(t, priv, 1, "admin30", "admin", 30)
	t10Admin := mintUserJWT(t, priv, 2, "admin10", "admin", 10)
	pureInviteSvc := mintServiceJWT(t, priv, "svc-pay", 0, "reviews.invite")
	readOnlySvc := mintServiceJWT(t, priv, "svc-mesh", 0, "reviews.read")

	tokWithScopes := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin30",
		"role":      "admin",
		"tenantId":  30,
		"scopes":    []string{"reviews.admin", "reviews.invite"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	adminWithScopesJWT, err := tokWithScopes.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu           sync.Mutex
		billingCalls []pfclient.LedgerMutationRequest
		lotteryCalls []map[string]any
	)
	strictCluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/billing/topup":
			var req pfclient.LedgerMutationRequest
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			billingCalls = append(billingCalls, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":30,"balance":100,"entryId":1}`))
		case "/api/lottery/tickets/grant":
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			if req["source"] != "reviews" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid source"}`))
				return
			}
			if _, hasCamp := req["campaign_code"]; hasCamp {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"unexpected fallback campaign_code"}`))
				return
			}
			mu.Lock()
			lotteryCalls = append(lotteryCalls, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"granted":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer strictCluster.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  strictCluster.URL,
		StaticToken: "svc-reviews-tok",
		HTTPClient:  strictCluster.Client(),
	})
	srv := newTestReviewsServer(t, pfc)
	router := srv.router()

	// [M-06] OBO CallerScopes lacking reviews.admin MUST fail 403 even if user token carries reviews.admin
	oboRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", readOnlySvc, map[string]any{
		"site_key": "blocked",
		"name":     "Blocked",
		"domain":   "blocked.example.com",
	}, [2]string{"X-PF-User-Token", adminWithScopesJWT})
	if oboRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when OBO CallerScopes lacks reviews.admin, got %d", oboRec.Code)
	}

	// Create unit in Tenant 30 WITHOUT lottery_campaign_code
	cRec := doJSONReq(t, router, http.MethodPost, "/api/reviews/units", t30Admin, map[string]any{
		"site_key":           "mmom",
		"name":               "MMOM",
		"domain":             "www.mmom.com",
		"auto_email_enabled": false,
		"reward_enabled":     true,
		"reward_min_stars":   1,
		"reward_coins":       100,
		"reward_draws":       2,
	})
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create unit failed: %d %s", cRec.Code, cRec.Body.String())
	}
	var unitOut struct {
		WebhookSecret string `json:"webhook_secret"`
	}
	_ = json.Unmarshal(cRec.Body.Bytes(), &unitOut)

	// [H-06] Tenant 10 admin passing body tenant_id=30 MUST be rejected with 403
	crossInv := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", t10Admin, map[string]any{
		"tenant_id": 30,
		"site_key":  "mmom",
		"order_no":  "ORD-CROSS-1",
	})
	if crossInv.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-tenant body tenant_id override by tenant admin, got %d", crossInv.Code)
	}

	// [H-06] Pure service token creates guest order invitation (buyer_user_id=0) & member order invitation (buyer_user_id=99) in Tenant 30 via body tenant_id
	guestInv := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", pureInviteSvc, map[string]any{
		"tenant_id":     30,
		"site_key":      "mmom",
		"order_no":      "ORD-GUEST-0",
		"buyer_user_id": 0,
	})
	if guestInv.Code != http.StatusCreated {
		t.Fatalf("guest invitation with body tenant_id=30 failed: %d %s", guestInv.Code, guestInv.Body.String())
	}
	memberInv := doJSONReq(t, router, http.MethodPost, "/api/reviews/invitations", pureInviteSvc, map[string]any{
		"tenantId":      30,
		"site_key":      "mmom",
		"order_no":      "ORD-MEMBER-99",
		"buyer_user_id": 99,
	})
	if memberInv.Code != http.StatusCreated {
		t.Fatalf("member invitation with body tenantId=30 failed: %d %s", memberInv.Code, memberInv.Body.String())
	}

	// 1) Guest webhook review -> skips billing & lottery cleanly, records "guest review (no buyer_user_id)"
	whGuest := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/mmom?tenantId=30", "", map[string]any{
		"id":          "rev_guest_001",
		"stars":       5,
		"title":       "Great guest checkout",
		"text":        "Fast delivery",
		"referenceId": "ORD-GUEST-0",
		"isVerified":  true,
	}, [2]string{"X-TP-Webhook-Token", unitOut.WebhookSecret})
	if whGuest.Code != http.StatusOK {
		t.Fatalf("guest webhook failed: %d %s", whGuest.Code, whGuest.Body.String())
	}
	var guestItem ReviewItem
	if err := srv.db.Where("tenant_id = ? AND external_review_id = ?", 30, "rev_guest_001").First(&guestItem).Error; err != nil {
		t.Fatal(err)
	}
	if guestItem.RewardNote != "guest review (no buyer_user_id)" || guestItem.CoinRewarded || guestItem.DrawRewarded {
		t.Fatalf("expected guest review note and zero rewards, got %+v", guestItem)
	}
	mu.Lock()
	if len(billingCalls) != 0 || len(lotteryCalls) != 0 {
		mu.Unlock()
		t.Fatalf("guest review with buyer_user_id=0 MUST NOT call billing or lottery, got %d / %d", len(billingCalls), len(lotteryCalls))
	}
	mu.Unlock()

	// 2) Member webhook review -> rewards coins & lottery tickets with source="reviews", source_ref="rev_member_099", omitted campaign_code!
	whMember := doJSONReq(t, router, http.MethodPost, "/api/reviews/public/webhook/mmom?tenantId=30", "", map[string]any{
		"id":          "rev_member_099",
		"stars":       5,
		"title":       "Awesome member order",
		"text":        "Instant!",
		"referenceId": "ORD-MEMBER-99",
		"isVerified":  true,
	}, [2]string{"X-TP-Webhook-Token", unitOut.WebhookSecret})
	if whMember.Code != http.StatusOK {
		t.Fatalf("member webhook failed: %d %s", whMember.Code, whMember.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(billingCalls) != 1 || len(lotteryCalls) != 1 {
		t.Fatalf("expected 1 billing & 1 lottery call for member review, got %d / %d", len(billingCalls), len(lotteryCalls))
	}
	lc := lotteryCalls[0]
	if lc["source"] != "reviews" || lc["source_ref"] != "rev_member_099" || lc["sourceRef"] != "rev_member_099" {
		t.Fatalf("unexpected lottery source/source_ref: %+v", lc)
	}
	if _, hasCamp := lc["campaign_code"]; hasCamp {
		t.Fatalf("expected campaign_code omitted when unit.LotteryCampaignCode is empty: %+v", lc)
	}
	if _, hasCampC := lc["campaignCode"]; hasCampC {
		t.Fatalf("expected campaignCode omitted when unit.LotteryCampaignCode is empty: %+v", lc)
	}
}
