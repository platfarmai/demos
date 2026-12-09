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

func setupBountyTestEnv(t *testing.T) *rsa.PrivateKey {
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
	// Keep PFNET_ALLOW_LOCAL_TEST unset ("0") so pfnet.ValidateExternalURL enforces full SSRF protection!
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	t.Setenv("PF_ALLOW_LOCAL_WEBHOOKS", "0")
	t.Setenv("CHAIN_ALLOW_LOCAL_RPC", "0")
	pfauth.Load()
	return priv
}

func mintJWT(t *testing.T, priv *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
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

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string, scopes []string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"scopes":    scopes,
		"tenantId":  0,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func newTestBountyServer(t *testing.T, pfc *pfclient.Client, extRT http.RoundTripper) *server {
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
	if extRT != nil {
		srv.externalHTTP = &http.Client{
			Timeout:   5 * time.Second,
			Transport: extRT,
		}
	}
	return srv
}

type mockRoundTripper func(*http.Request) (*http.Response, error)

func (fn mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func htmlResponse(req *http.Request, status int, body string, headers map[string]string) *http.Response {
	hdr := make(http.Header)
	hdr.Set("Content-Type", "text/html; charset=utf-8")
	for k, v := range headers {
		hdr.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func doReq(t *testing.T, h http.Handler, method, path, bearer string, body any, headers ...[2]string) *httptest.ResponseRecorder {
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
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, kv := range headers {
		req.Header.Set(kv[0], kv[1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeJSONMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode json (status %d, raw %q): %v", rec.Code, rec.Body.String(), err)
	}
	return m
}

// 1. Test Anti-Spoof Claim Tag Generation, Canonical Duplicate Video Rejection across Shortlinks/Users, and Strict SSRF Blocking.
func TestClaimTagCanonicalDedupAndSSRFGuard(t *testing.T) {
	priv := setupBountyTestEnv(t)
	adminTok := mintJWT(t, priv, 1, "admin", "admin", 1)
	aliceTok := mintJWT(t, priv, 101, "alice", "user", 1)
	bobTok := mintJWT(t, priv, 102, "bob", "user", 1)

	srv := newTestBountyServer(t, pfclient.New(pfclient.Config{GatewayURL: "http://127.0.0.1:9"}), nil)
	r := srv.router()

	// Create campaign allowing youtube, tiktok, x
	createRec := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", adminTok, map[string]any{
		"code":              "clearfell-s1",
		"title":             "Clearfell S1 视频宣发悬赏",
		"allowed_platforms": "youtube,tiktok,x",
		"required_keyword":  "clearfell.gg",
		"require_claim_tag": true,
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "青铜宣发", "min_views": 0, "min_likes": 50, "min_shares": 10, "reward_coins": 100, "reward_draws": 1},
		},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create campaign expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	// Step 1: Alice claims anti-spoof tag (#PF-XXXXXX) — idempotent across calls, distinct from Bob
	claim1 := doReq(t, r, http.MethodPost, "/api/bounty/campaigns/clearfell-s1/claim", aliceTok, nil)
	if claim1.Code != http.StatusOK {
		t.Fatalf("alice claim expected 200, got %d: %s", claim1.Code, claim1.Body.String())
	}
	claim1Body := decodeJSONMap(t, claim1)
	aliceTag, _ := claim1Body["claim_tag"].(string)
	if !strings.HasPrefix(aliceTag, "#PF-") || len(aliceTag) != 10 {
		t.Fatalf("unexpected claim_tag format: %q", aliceTag)
	}

	// Repeat claim by Alice returns identical tag
	claim1Again := doReq(t, r, http.MethodPost, "/api/bounty/campaigns/clearfell-s1/claim", aliceTok, nil)
	if decodeJSONMap(t, claim1Again)["claim_tag"] != aliceTag {
		t.Fatalf("expected idempotent claim_tag for alice")
	}

	// Bob gets a different tag
	claimBob := doReq(t, r, http.MethodPost, "/api/bounty/campaigns/clearfell-s1/claim", bobTok, nil)
	bobTag, _ := decodeJSONMap(t, claimBob)["claim_tag"].(string)
	if bobTag == "" || bobTag == aliceTag {
		t.Fatalf("expected distinct claim_tag for bob, got %q vs %q", bobTag, aliceTag)
	}

	// Step 2a: SSRF Guard — strictly block loopback, RFC1918, cloud metadata, internal Docker service names, and non-http schemes
	ssrfTargets := []string{
		"http://127.0.0.1:8080/watch?v=abc12345",
		"http://localhost/watch?v=abc12345",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.12/video/12345",
		"http://192.168.1.99/video/12345",
		"http://svc-billing:8080/api/billing/wallet",
		"ftp://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"file:///etc/passwd",
		"https://www.youtube.com/", // channel/homepage without video ID
	}
	for _, badURL := range ssrfTargets {
		badRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", aliceTok, map[string]any{
			"campaign_code": "clearfell-s1",
			"video_url":     badURL,
		})
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for unsafe/non-video URL %q, got %d: %s", badURL, badRec.Code, badRec.Body.String())
		}
	}

	// Disallowed platform check (instagram not in youtube,tiktok,x)
	igRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", aliceTok, map[string]any{
		"campaign_code": "clearfell-s1",
		"video_url":     "https://www.instagram.com/reel/C9xYz123AbC/",
	})
	if igRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed platform instagram, got %d", igRec.Code)
	}

	// Step 2b: Alice submits YouTube shortlink https://youtu.be/dQw4w9WgXcQ?si=share123
	subAlice := doReq(t, r, http.MethodPost, "/api/bounty/submissions", aliceTok, map[string]any{
		"campaign_code": "clearfell-s1",
		"video_url":     "https://youtu.be/dQw4w9WgXcQ?si=share123",
	})
	if subAlice.Code != http.StatusCreated {
		t.Fatalf("alice submit expected 201, got %d: %s", subAlice.Code, subAlice.Body.String())
	}
	subObj := decodeJSONMap(t, subAlice)["submission"].(map[string]any)
	if subObj["canonical_video_key"] != "youtube:dQw4w9WgXcQ" {
		t.Fatalf("expected canonical_video_key youtube:dQw4w9WgXcQ, got %v", subObj["canonical_video_key"])
	}
	if subObj["claim_tag"] != aliceTag {
		t.Fatalf("expected submission claim_tag %q, got %v", aliceTag, subObj["claim_tag"])
	}

	// Step 2c: Bob tries to hijack Alice's video via full watch URL & Shorts URL -> MUST return 409 Conflict!
	dupVariants := []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&feature=youtu.be",
		"https://m.youtube.com/shorts/dQw4w9WgXcQ",
	}
	for _, dupURL := range dupVariants {
		dupRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", bobTok, map[string]any{
			"campaign_code": "clearfell-s1",
			"video_url":     dupURL,
		})
		if dupRec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict for duplicate canonical video %q, got %d: %s", dupURL, dupRec.Code, dupRec.Body.String())
		}
	}

	// Step 2d: Also verify twitter.com vs x.com canonical deduplication
	xSub1 := doReq(t, r, http.MethodPost, "/api/bounty/submissions", aliceTok, map[string]any{
		"campaign_code": "clearfell-s1",
		"video_url":     "https://twitter.com/alice_gamer/status/1888999000111222?s=20",
	})
	if xSub1.Code != http.StatusCreated {
		t.Fatalf("alice twitter submit expected 201, got %d: %s", xSub1.Code, xSub1.Body.String())
	}
	xDup := doReq(t, r, http.MethodPost, "/api/bounty/submissions", bobTok, map[string]any{
		"campaign_code": "clearfell-s1",
		"video_url":     "https://x.com/i/web/status/1888999000111222",
	})
	if xDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for twitter.com vs x.com status ID duplicate, got %d", xDup.Code)
	}
}

// 2. Test Compliant Public JSON-LD/OpenGraph Metadata Inspection + Immediate Halt on 403/Turnstile Anti-Bot Challenge + Differential Tier Payouts.
func TestCompliantInspectionAndDifferentialMilestonePayouts(t *testing.T) {
	priv := setupBountyTestEnv(t)
	adminTok := mintJWT(t, priv, 1, "admin", "admin", 1)
	creatorTok := mintJWT(t, priv, 201, "creator_kai", "user", 1)
	svcTok := mintServiceJWT(t, priv, "svc-bounty", []string{"*"})

	// Mock downstream PlatFarm gateway for svc-billing (/api/billing/topup) & svc-lottery (/api/lottery/tickets/grant)
	type billingCall struct {
		TenantID       int    `json:"tenantId"`
		Amount         int64  `json:"amount"`
		Subject        string `json:"subject"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	type lotteryCall struct {
		TenantID       int    `json:"tenant_id"`
		CampaignCode   string `json:"campaign_code"`
		UserID         int    `json:"user_id"`
		Draws          int    `json:"draws"`
		IdempotencyKey string `json:"idempotency_key"`
	}

	var (
		mu           sync.Mutex
		billingCalls []billingCall
		lotteryCalls []lotteryCall
	)

	mockGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/billing/healthz", "/api/lottery/healthz", "/api/audit/healthz", "/api/notify/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		case "/api/scout/healthz":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))

		case "/api/billing/topup":
			var bc billingCall
			_ = json.Unmarshal(raw, &bc)
			mu.Lock()
			billingCalls = append(billingCalls, bc)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":1,"balance":9999,"entryId":1}`))

		case "/api/lottery/tickets/grant":
			var lc lotteryCall
			_ = json.Unmarshal(raw, &lc)
			mu.Lock()
			lotteryCalls = append(lotteryCalls, lc)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"granted":true}`))

		case "/api/audit/events", "/api/notify/send":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
		}
	}))
	defer mockGateway.Close()

	pfc := pfclient.New(pfclient.Config{
		GatewayURL:  mockGateway.URL,
		StaticToken: svcTok,
	})

	var currentCreatorTag string
	extTransport := mockRoundTripper(func(req *http.Request) (*http.Response, error) {
		u := req.URL.String()
		switch {
		case strings.Contains(u, "dQw4w9WgXcQ"):
			// Public YouTube page with JSON-LD WatchAction/LikeAction/ShareAction + creator claim_tag + required_keyword
			page := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
  <meta property="og:title" content="Clearfell S1 Full Raid Gameplay Showcase!" />
  <meta property="og:description" content="Play now at clearfell.gg — my creator verification code is %s" />
  <script type="application/ld+json">
  {
    "@context": "https://schema.org",
    "@type": "VideoObject",
    "name": "Clearfell S1 Full Raid Gameplay Showcase!",
    "author": { "@type": "Person", "name": "@KaiGaming" },
    "interactionStatistic": [
      { "@type": "InteractionCounter", "interactionType": { "@type": "WatchAction" }, "userInteractionCount": 1850 },
      { "@type": "InteractionCounter", "interactionType": "https://schema.org/LikeAction", "userInteractionCount": 80 },
      { "@type": "InteractionCounter", "interactionType": "https://schema.org/ShareAction", "userInteractionCount": 15 }
    ]
  }
  </script>
</head>
<body></body>
</html>`, currentCreatorTag)
			return htmlResponse(req, http.StatusOK, page, nil), nil

		case strings.Contains(u, "7399001122334455"):
			// Anti-bot challenge / 403 Turnstile wall -> inspector MUST halt cleanly without bypass!
			challengeHTML := `<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><div class="cf-turnstile">Verify you are human</div></body></html>`
			return htmlResponse(req, http.StatusForbidden, challengeHTML, map[string]string{"Cf-Mitigated": "challenge"}), nil

		case strings.Contains(u, "9988776655443322"):
			// Public page that shows views/likes but omits public share count
			partialHTML := fmt.Sprintf(`<!DOCTYPE html><html><head>
<meta property="og:title" content="TikTok Clip clearfell.gg %s" />
<script type="application/ld+json">
{"@type":"VideoObject","interactionStatistic":[{"interactionType":"LikeAction","userInteractionCount":120}]}
</script></head></html>`, currentCreatorTag)
			return htmlResponse(req, http.StatusOK, partialHTML, nil), nil

		default:
			return htmlResponse(req, http.StatusNotFound, "not found", nil), nil
		}
	})

	srv := newTestBountyServer(t, pfc, extTransport)
	r := srv.router()

	// Create 3-tier bounty campaign
	cRec := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", adminTok, map[string]any{
		"code":                  "s1-viral",
		"title":                 "S1 全球视频激励计划",
		"allowed_platforms":     "youtube,tiktok,x",
		"required_keyword":      "clearfell.gg",
		"require_claim_tag":     true,
		"auto_payout_verified":  false,
		"lottery_campaign_code": "s1-lucky-wheel",
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "青铜宣发", "min_views": 0, "min_likes": 50, "min_shares": 10, "reward_coins": 100, "reward_draws": 1},
			{"tier_id": "t2", "label": "白银破圈", "min_views": 1000, "min_likes": 300, "min_shares": 50, "reward_coins": 400, "reward_draws": 3},
			{"tier_id": "t3", "label": "黄金爆款", "min_views": 5000, "min_likes": 1000, "min_shares": 200, "reward_coins": 1500, "reward_draws": 10},
		},
	})
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create campaign failed: %d %s", cRec.Code, cRec.Body.String())
	}

	// Creator claims anti-spoof tag
	claimRec := doReq(t, r, http.MethodPost, "/api/bounty/campaigns/s1-viral/claim", creatorTok, nil)
	currentCreatorTag = decodeJSONMap(t, claimRec)["claim_tag"].(string)

	// Case A: Submit TikTok video gated by 403 / Cloudflare Turnstile -> Inspect MUST halt gracefully!
	subBlocked := doReq(t, r, http.MethodPost, "/api/bounty/submissions", creatorTok, map[string]any{
		"campaign_code": "s1-viral",
		"video_url":     "https://www.tiktok.com/@kaigaming/video/7399001122334455",
		"proof_file_id": "file_screenshot_001",
	})
	if subBlocked.Code != http.StatusCreated {
		t.Fatalf("submit tiktok failed: %d %s", subBlocked.Code, subBlocked.Body.String())
	}
	blockedSubNo := decodeJSONMap(t, subBlocked)["submission"].(map[string]any)["sub_no"].(string)

	inspBlocked := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+blockedSubNo+"/inspect", creatorTok, nil)
	if inspBlocked.Code != http.StatusOK {
		t.Fatalf("inspect on 403/challenge should halt cleanly with 200 status payload, got %d: %s", inspBlocked.Code, inspBlocked.Body.String())
	}
	inspBlockedBody := decodeJSONMap(t, inspBlocked)
	if inspBlockedBody["halted_challenge"] != true {
		t.Fatalf("expected halted_challenge=true on anti-bot response, got %v", inspBlockedBody)
	}
	blockedSubAfter := inspBlockedBody["submission"].(map[string]any)
	if blockedSubAfter["metrics_source"] != "pending" {
		t.Fatalf("expected metrics_source=pending after challenge halt, got %v", blockedSubAfter["metrics_source"])
	}
	if !strings.Contains(fmt.Sprint(inspBlockedBody["note"]), "awaiting manual or API verification") {
		t.Fatalf("expected awaiting manual or API verification note, got %v", inspBlockedBody["note"])
	}

	// Case B: Submit TikTok video that omits public share counts -> records metrics_source="pending"
	subPartial := doReq(t, r, http.MethodPost, "/api/bounty/submissions", creatorTok, map[string]any{
		"campaign_code": "s1-viral",
		"video_url":     "https://www.tiktok.com/@kaigaming/video/9988776655443322",
	})
	partialSubNo := decodeJSONMap(t, subPartial)["submission"].(map[string]any)["sub_no"].(string)
	inspPartial := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+partialSubNo+"/inspect", creatorTok, nil)
	partialAfter := decodeJSONMap(t, inspPartial)["submission"].(map[string]any)
	if partialAfter["metrics_source"] != "pending" || partialAfter["tag_verified"] != true {
		t.Fatalf("expected partial metrics to verify tag but keep metrics_source=pending, got %v", partialAfter)
	}

	// Case C: Submit YouTube video with complete JSON-LD & tag -> Inspect -> Tier 1 Approval -> Viral Growth Re-Review paying ONLY Tier 2 delta!
	subYT := doReq(t, r, http.MethodPost, "/api/bounty/submissions", creatorTok, map[string]any{
		"campaign_code": "s1-viral",
		"video_url":     "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
	})
	if subYT.Code != http.StatusCreated {
		t.Fatalf("submit youtube failed: %d %s", subYT.Code, subYT.Body.String())
	}
	ytSubNo := decodeJSONMap(t, subYT)["submission"].(map[string]any)["sub_no"].(string)

	inspYT := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+ytSubNo+"/inspect", creatorTok, nil)
	if inspYT.Code != http.StatusOK {
		t.Fatalf("inspect youtube failed: %d %s", inspYT.Code, inspYT.Body.String())
	}
	ytInspected := decodeJSONMap(t, inspYT)["submission"].(map[string]any)
	if ytInspected["tag_verified"] != true ||
		ytInspected["metrics_source"] != "auto_probe" ||
		int64(ytInspected["views_count"].(float64)) != 1850 ||
		int64(ytInspected["likes_count"].(float64)) != 80 ||
		int64(ytInspected["shares_count"].(float64)) != 15 {
		t.Fatalf("unexpected inspected youtube metrics: %+v", ytInspected)
	}
	if ytInspected["author_handle"] != "@KaiGaming" {
		t.Fatalf("expected author_handle @KaiGaming, got %v", ytInspected["author_handle"])
	}

	// Regular creator cannot self-approve via /review (must be 403 Forbidden)
	forbidRev := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+ytSubNo+"/review", creatorTok, map[string]any{
		"status": "approved",
	})
	if forbidRev.Code != http.StatusForbidden {
		t.Fatalf("creator review should be 403 Forbidden, got %d", forbidRev.Code)
	}

	// Review #1: Admin approves at 80 likes / 15 shares -> unlocks Tier 1 ONLY (+100 coins, +1 draw)
	rev1 := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+ytSubNo+"/review", adminTok, map[string]any{
		"status":       "approved",
		"views_count":  1850,
		"likes_count":  80,
		"shares_count": 15,
		"tag_verified": true,
	})
	if rev1.Code != http.StatusOK {
		t.Fatalf("admin review #1 failed: %d %s", rev1.Code, rev1.Body.String())
	}
	rev1Body := decodeJSONMap(t, rev1)
	out1 := rev1Body["payout_outcome"].(map[string]any)
	if int64(out1["delta_coins"].(float64)) != 100 || int(out1["delta_draws"].(float64)) != 1 {
		t.Fatalf("expected Tier 1 delta (+100 coins, +1 draw), got %+v", out1)
	}

	mu.Lock()
	if len(billingCalls) != 1 || billingCalls[0].Amount != 100 || billingCalls[0].IdempotencyKey != "bounty-coin-"+ytSubNo+"-t1" {
		mu.Unlock()
		t.Fatalf("unexpected billingCalls after Tier 1: %+v", billingCalls)
	}
	if len(lotteryCalls) != 1 || lotteryCalls[0].Draws != 1 || lotteryCalls[0].CampaignCode != "s1-lucky-wheel" || lotteryCalls[0].IdempotencyKey != "bounty-draw-"+ytSubNo+"-t1" {
		mu.Unlock()
		t.Fatalf("unexpected lotteryCalls after Tier 1: %+v", lotteryCalls)
	}
	mu.Unlock()

	// Idempotent Re-Review before reaching Tier 2 (likes: 80 -> 150, shares: 15 -> 25) -> 0 delta calls!
	revSame := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+ytSubNo+"/review", adminTok, map[string]any{
		"status":       "approved",
		"views_count":  2200,
		"likes_count":  150,
		"shares_count": 25,
	})
	outSame := decodeJSONMap(t, revSame)["payout_outcome"].(map[string]any)
	if int64(outSame["delta_coins"].(float64)) != 0 || int(outSame["delta_draws"].(float64)) != 0 {
		t.Fatalf("expected 0 delta when no new tier reached, got %+v", outSame)
	}
	mu.Lock()
	if len(billingCalls) != 1 || len(lotteryCalls) != 1 {
		mu.Unlock()
		t.Fatalf("expected no duplicate downstream calls on idempotent re-review")
	}
	mu.Unlock()

	// Review #2 (Viral Growth! likes: 150 -> 600, shares: 25 -> 80, views: 2200 -> 3500) -> unlocks ONLY Tier 2 (+400 coins, +3 draws)!
	// Also test the MCP-compatible body route POST /api/bounty/submissions/review!
	rev2 := doReq(t, r, http.MethodPost, "/api/bounty/submissions/review", adminTok, map[string]any{
		"sub_no":       ytSubNo,
		"status":       "approved",
		"views_count":  3500,
		"likes_count":  600,
		"shares_count": 80,
		"tag_verified": true,
	})
	if rev2.Code != http.StatusOK {
		t.Fatalf("admin review #2 failed: %d %s", rev2.Code, rev2.Body.String())
	}
	rev2Body := decodeJSONMap(t, rev2)
	out2 := rev2Body["payout_outcome"].(map[string]any)
	if int64(out2["delta_coins"].(float64)) != 400 || int(out2["delta_draws"].(float64)) != 3 {
		t.Fatalf("expected ONLY Tier 2 differential payout (+400 coins, +3 draws), got %+v", out2)
	}
	if int64(out2["total_coins_awarded"].(float64)) != 500 || int(out2["total_draws_awarded"].(float64)) != 4 {
		t.Fatalf("expected cumulative totals (500 coins, 4 draws), got %+v", out2)
	}

	mu.Lock()
	if len(billingCalls) != 2 || billingCalls[1].Amount != 400 || billingCalls[1].IdempotencyKey != "bounty-coin-"+ytSubNo+"-t2" {
		mu.Unlock()
		t.Fatalf("unexpected billingCalls after Tier 2: %+v", billingCalls)
	}
	if len(lotteryCalls) != 2 || lotteryCalls[1].Draws != 3 || lotteryCalls[1].UserID != 201 || lotteryCalls[1].IdempotencyKey != "bounty-draw-"+ytSubNo+"-t2" {
		mu.Unlock()
		t.Fatalf("unexpected lotteryCalls after Tier 2: %+v", lotteryCalls)
	}
	mu.Unlock()

	// Verify GET /api/bounty/me & GET /api/bounty/public/campaigns?tenant_id=1
	meRec := doReq(t, r, http.MethodGet, "/api/bounty/me", creatorTok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /me failed: %d", meRec.Code)
	}
	meBody := decodeJSONMap(t, meRec)
	if meBody["username"] != "creator_kai" {
		t.Fatalf("expected username creator_kai, got %v", meBody["username"])
	}
	summary := meBody["summary"].(map[string]any)
	if int64(summary["total_coins_awarded"].(float64)) != 500 || int(summary["total_draws_awarded"].(float64)) != 4 {
		t.Fatalf("unexpected /me summary: %+v", summary)
	}

	pubRec := doReq(t, r, http.MethodGet, "/api/bounty/public/campaigns?tenant_id=1", "", nil)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET /public/campaigns failed: %d %s", pubRec.Code, pubRec.Body.String())
	}
	pubBody := decodeJSONMap(t, pubRec)
	showcase := pubBody["showcase"].([]any)
	if len(showcase) != 1 {
		t.Fatalf("expected 1 approved showcase video, got %d", len(showcase))
	}
	firstShow := showcase[0].(map[string]any)
	if firstShow["sub_no"] != ytSubNo || firstShow["proof_file_id"] != nil {
		t.Fatalf("unexpected public showcase item: %+v", firstShow)
	}
}

// 3. Test Auto-Payout Mode + Loose-Coupling Graceful Degradation (when svc-lottery is uninstalled) + Strict Multi-Tenant Isolation & Console Render.
func TestMultiTenantIsolationGracefulDegradationAndConsole(t *testing.T) {
	priv := setupBountyTestEnv(t)
	t1Admin := mintJWT(t, priv, 10, "t1_admin", "admin", 1)
	t1User := mintJWT(t, priv, 11, "t1_user", "user", 1)
	t2Admin := mintJWT(t, priv, 20, "t2_admin", "admin", 2)
	superAdmin := mintJWT(t, priv, 1, "root", "admin", 0)
	svcTok := mintServiceJWT(t, priv, "svc-bounty", []string{"*"})

	// Mock gateway where svc-billing works, while svc-lottery is NOT installed (returns Kong 404 unmatched route)
	mockGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/billing/topup" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":1,"balance":250,"entryId":9}`))
			return
		}
		if r.URL.Path == "/api/billing/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		// Simulate uninstalled optional sibling plugins (svc-lottery, svc-scout, etc.)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
	}))
	defer mockGW.Close()

	pfc := pfclient.New(pfclient.Config{GatewayURL: mockGW.URL, StaticToken: svcTok})

	extTransport := mockRoundTripper(func(req *http.Request) (*http.Response, error) {
		html := `<!DOCTYPE html><html><head>
<meta property="og:title" content="Auto Verified Review #mmom" />
<script type="application/ld+json">
{"@type":"VideoObject","interactionStatistic":[
  {"interactionType":"LikeAction","userInteractionCount":120},
  {"interactionType":"ShareAction","userInteractionCount":30}
]}
</script></head></html>`
		return htmlResponse(req, http.StatusOK, html, nil), nil
	})

	srv := newTestBountyServer(t, pfc, extTransport)
	r := srv.router()

	// Tenant 1 creates an auto_payout_verified campaign (require_claim_tag=false, required_keyword="#mmom")
	t1Camp := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", t1Admin, map[string]any{
		"code":                 "auto-bounty",
		"title":                "Tenant 1 Auto Bounty",
		"required_keyword":     "#mmom",
		"require_claim_tag":    false,
		"auto_payout_verified": true,
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "首发奖", "min_views": 0, "min_likes": 100, "min_shares": 20, "reward_coins": 250, "reward_draws": 2},
		},
	})
	if t1Camp.Code != http.StatusCreated {
		t.Fatalf("t1 create campaign failed: %d %s", t1Camp.Code, t1Camp.Body.String())
	}

	// Tenant 1 user submits with auto_inspect=true -> auto-approves, syncs billing_synced=true, degrades lottery_synced=false cleanly!
	subRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", t1User, map[string]any{
		"campaign_code": "auto-bounty",
		"video_url":     "https://www.youtube.com/watch?v=AutoVid999A",
		"auto_inspect":  true,
	})
	if subRec.Code != http.StatusCreated {
		t.Fatalf("auto_inspect submit failed: %d %s", subRec.Code, subRec.Body.String())
	}
	subBody := decodeJSONMap(t, subRec)
	subMap := subBody["submission"].(map[string]any)
	if subMap["status"] != "approved" || int64(subMap["total_coins_awarded"].(float64)) != 250 {
		t.Fatalf("expected auto_payout_verified submission to auto-approve with 250 coins, got %+v", subMap)
	}
	payouts := subMap["payouts"].([]any)
	if len(payouts) != 1 {
		t.Fatalf("expected 1 payout row, got %d", len(payouts))
	}
	p0 := payouts[0].(map[string]any)
	if p0["billing_synced"] != true || p0["lottery_synced"] != false {
		t.Fatalf("expected billing_synced=true and graceful lottery_synced=false when svc-lottery uninstalled, got %+v", p0)
	}

	// Tenant 2 Admin CANNOT access Tenant 1 via ?tenant_id=1 (403 Forbidden)
	crossRead := doReq(t, r, http.MethodGet, "/api/bounty/campaigns?tenant_id=1", t2Admin, nil)
	if crossRead.Code != http.StatusForbidden {
		t.Fatalf("tenant 2 admin overriding ?tenant_id=1 MUST be 403 Forbidden, got %d", crossRead.Code)
	}

	// Tenant 2 sees 0 campaigns in its own tenant
	t2List := doReq(t, r, http.MethodGet, "/api/bounty/campaigns", t2Admin, nil)
	if len(decodeJSONMap(t, t2List)["campaigns"].([]any)) != 0 {
		t.Fatalf("expected 0 campaigns in tenant 2")
	}

	// Platform Superadmin (role="admin", tenantId=0) CAN inspect Tenant 1 via ?tenant_id=1
	superList := doReq(t, r, http.MethodGet, "/api/bounty/campaigns?tenant_id=1", superAdmin, nil)
	if superList.Code != http.StatusOK || len(decodeJSONMap(t, superList)["campaigns"].([]any)) != 1 {
		t.Fatalf("platform superadmin query ?tenant_id=1 failed: %d %s", superList.Code, superList.Body.String())
	}

	// Tenant 2 can create its own campaign with the SAME code "auto-bounty" and submit the SAME video URL independently!
	t2Camp := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", t2Admin, map[string]any{
		"code":              "auto-bounty",
		"title":             "Tenant 2 Independent Bounty",
		"require_claim_tag": false,
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "T2 Tier", "min_views": 0, "min_likes": 10, "min_shares": 1, "reward_coins": 50, "reward_draws": 0},
		},
	})
	if t2Camp.Code != http.StatusCreated {
		t.Fatalf("tenant 2 same campaign code should succeed, got %d: %s", t2Camp.Code, t2Camp.Body.String())
	}
	t2Sub := doReq(t, r, http.MethodPost, "/api/bounty/submissions", t2Admin, map[string]any{
		"campaign_code": "auto-bounty",
		"video_url":     "https://youtu.be/AutoVid999A",
	})
	if t2Sub.Code != http.StatusCreated {
		t.Fatalf("tenant 2 independent submission of same video should succeed, got %d: %s", t2Sub.Code, t2Sub.Body.String())
	}

	// Embedded Inertia Console HTML shell & X-Inertia JSON protocol verification
	consoleHTML := doReq(t, r, http.MethodGet, "/api/bounty/console", t1Admin, nil)
	if consoleHTML.Code != http.StatusOK || !strings.Contains(consoleHTML.Body.String(), "/platform/ui/v1/pf-ui.js") {
		t.Fatalf("console HTML shell check failed: %d", consoleHTML.Code)
	}
	consoleJSON := doReq(t, r, http.MethodGet, "/api/bounty/console", t1Admin, nil, [2]string{"X-Inertia", "true"})
	if consoleJSON.Code != http.StatusOK || decodeJSONMap(t, consoleJSON)["component"] != "Console/Index" {
		t.Fatalf("console Inertia JSON check failed: %d %s", consoleJSON.Code, consoleJSON.Body.String())
	}
}

// 4. Test All Platform Canonical Key Variants, Optional svc-scout Fallback, and Deferred Payout Sync Recovery.
func TestAllPlatformCanonicalizersScoutFallbackAndSyncRecovery(t *testing.T) {
	priv := setupBountyTestEnv(t)
	adminTok := mintJWT(t, priv, 1, "admin", "admin", 1)
	userTok := mintJWT(t, priv, 301, "creator_mia", "user", 1)
	svcTok := mintServiceJWT(t, priv, "svc-bounty", []string{"*"})

	cases := []struct {
		url      string
		platform string
		key      string
	}{
		{"https://www.youtube.com/watch?v=AbCdEf12345&t=30s", "youtube", "youtube:AbCdEf12345"},
		{"https://youtu.be/AbCdEf12345?si=test", "youtube", "youtube:AbCdEf12345"},
		{"https://www.youtube.com/shorts/AbCdEf12345", "youtube", "youtube:AbCdEf12345"},
		{"https://www.tiktok.com/@mia/video/7311223344556677889", "tiktok", "tiktok:7311223344556677889"},
		{"https://vm.tiktok.com/ZM6abcXYZ/", "tiktok", "tiktok:short:ZM6abcXYZ"},
		{"https://x.com/mia/status/1777888999000", "x", "x:1777888999000"},
		{"https://twitter.com/mia/status/1777888999000?s=46", "x", "x:1777888999000"},
		{"https://www.facebook.com/clearfell/videos/554433221100/", "facebook", "facebook:554433221100"},
		{"https://fb.watch/qWeRtYuIoP/", "facebook", "facebook:watch:qWeRtYuIoP"},
		{"https://www.instagram.com/reel/C8aBcDeFgHi/?utm_source=ig_web", "instagram", "instagram:C8aBcDeFgHi"},
		{"https://www.bilibili.com/video/BV1xx411c7mD?spm_id_from=333.999&p=1", "other", "other:bilibili.com/video/BV1xx411c7mD?p=1"},
	}
	for _, tc := range cases {
		_, plat, key, err := ParseAndCanonicalizeVideoURL(tc.url)
		if err != nil {
			t.Fatalf("ParseAndCanonicalizeVideoURL(%q) unexpected error: %v", tc.url, err)
		}
		if plat != tc.platform || key != tc.key {
			t.Fatalf("ParseAndCanonicalizeVideoURL(%q) => (%q, %q), want (%q, %q)", tc.url, plat, key, tc.platform, tc.key)
		}
	}

	var lotteryOnline atomicBool
	mockGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/scout/healthz", "/api/billing/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/scout/extract":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","title":"Scout Extracted FB Video","author":"@MiaFB","description":"Check out clearfell.gg"}`))
		case "/api/billing/topup":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":1,"balance":500,"entryId":1}`))
		case "/api/lottery/tickets/grant":
			if !lotteryOnline.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"maintenance"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
		}
	}))
	defer mockGW.Close()

	pfc := pfclient.New(pfclient.Config{GatewayURL: mockGW.URL, StaticToken: svcTok})
	// Empty HTML shell without meta/JSON-LD triggers optional svc-scout fallback
	extTransport := mockRoundTripper(func(req *http.Request) (*http.Response, error) {
		return htmlResponse(req, http.StatusOK, `<!DOCTYPE html><html><head></head><body><div>SPA placeholder</div></body></html>`, nil), nil
	})
	srv := newTestBountyServer(t, pfc, extTransport)
	r := srv.router()

	doReq(t, r, http.MethodPost, "/api/bounty/campaigns", adminTok, map[string]any{
		"code":              "fb-camp",
		"title":             "FB Promo",
		"allowed_platforms": "facebook",
		"required_keyword":  "clearfell.gg",
		"require_claim_tag": false,
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "Starter", "min_likes": 10, "min_shares": 2, "reward_coins": 80, "reward_draws": 2},
		},
	})

	subRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", userTok, map[string]any{
		"campaign_code": "fb-camp",
		"video_url":     "https://www.facebook.com/clearfell/videos/554433221100/",
	})
	subNo := decodeJSONMap(t, subRec)["submission"].(map[string]any)["sub_no"].(string)

	// Inspect falls back to svc-scout and extracts title/author + verifies keyword
	inspRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+subNo+"/inspect", userTok, nil)
	inspSub := decodeJSONMap(t, inspRec)["submission"].(map[string]any)
	if inspSub["video_title"] != "Scout Extracted FB Video" || inspSub["tag_verified"] != true {
		t.Fatalf("expected svc-scout fallback metadata & tag_verified=true, got %+v", inspSub)
	}

	// Approve while svc-lottery is temporarily down (503) -> billing_synced=true, lottery_synced=false
	revRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+subNo+"/review", adminTok, map[string]any{
		"status":       "approved",
		"likes_count":  25,
		"shares_count": 5,
	})
	p0 := decodeJSONMap(t, revRec)["submission"].(map[string]any)["payouts"].([]any)[0].(map[string]any)
	if p0["billing_synced"] != true || p0["lottery_synced"] != false {
		t.Fatalf("expected deferred lottery_synced=false during 503 outage, got %+v", p0)
	}

	// Bring svc-lottery online and call POST /sync-payouts -> lottery_synced transitions to true!
	lotteryOnline.Store(true)
	syncRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions/"+subNo+"/sync-payouts", adminTok, nil)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("sync-payouts failed: %d %s", syncRec.Code, syncRec.Body.String())
	}
	p0After := decodeJSONMap(t, syncRec)["submission"].(map[string]any)["payouts"].([]any)[0].(map[string]any)
	if p0After["billing_synced"] != true || p0After["lottery_synced"] != true {
		t.Fatalf("expected both billing_synced=true and lottery_synced=true after sync recovery, got %+v", p0After)
	}
}

// 5. Batch 2 Verification:
//   - [C-04] svc-bounty -> svc-lottery /tickets/grant sends source="bounty", source_ref=subNo,
//     and OMITS campaign_code when lottery_campaign_code is empty (never falling back to camp.Code!).
//   - [M-06] OBO CallerScopes isolation (user token scopes cannot bypass under-scoped CallerSvc).
//   - [H-06] Pure service token JSON body tenant_id / tenantId override on POST /submissions and POST /submissions/review.
func TestLotteryGrantContractCallerScopesAndBodyTenantOverride(t *testing.T) {
	priv := setupBountyTestEnv(t)
	t2Admin := mintJWT(t, priv, 20, "t2_admin", "admin", 2)
	t1Admin := mintJWT(t, priv, 10, "t1_admin", "admin", 1)
	pureSvcTok := mintServiceJWT(t, priv, "svc-mesh", []string{"bounty.submit", "bounty.review", "bounty.read"})
	readOnlySvcTok := mintServiceJWT(t, priv, "svc-mesh", []string{"bounty.read"})

	// Mint an access token that ALSO carries bounty.admin in its own scopes to verify M-06 OBO isolation
	tokWithScopes := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    10,
		"username":  "t1_admin",
		"role":      "admin",
		"tenantId":  1,
		"scopes":    []string{"bounty.admin", "bounty.review"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	adminWithScopesJWT, err := tokWithScopes.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		grantPayloads  []map[string]any
	)
	strictLotteryGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/billing/topup":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tenantId":2,"balance":100,"entryId":1}`))
		case "/api/lottery/tickets/grant":
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			// Strictly enforce svc-lottery contract: source must be "bounty" and campaign_code must NOT be "bounty-no-wheel"!
			if req["source"] != "bounty" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid source"}`))
				return
			}
			if _, hasCamp := req["campaign_code"]; hasCamp {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"campaign not found"}`))
				return
			}
			mu.Lock()
			grantPayloads = append(grantPayloads, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"campaign_code":"tenant2-default-wheel","granted":2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route matched with those values"}`))
		}
	}))
	defer strictLotteryGW.Close()

	pfc := pfclient.New(pfclient.Config{GatewayURL: strictLotteryGW.URL, StaticToken: pureSvcTok})
	srv := newTestBountyServer(t, pfc, nil)
	r := srv.router()

	// [M-06] OBO call where CallerSvc only has bounty.read MUST fail 403 on POST /campaigns even if user token has bounty.admin!
	oboRec := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", readOnlySvcTok, map[string]any{
		"code":  "blocked-camp",
		"title": "Should Fail",
	}, [2]string{"X-PF-User-Token", adminWithScopesJWT})
	if oboRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when OBO CallerScopes lacks bounty.admin, got %d: %s", oboRec.Code, oboRec.Body.String())
	}

	// Create campaign in Tenant 2 WITHOUT lottery_campaign_code
	campRec := doReq(t, r, http.MethodPost, "/api/bounty/campaigns", t2Admin, map[string]any{
		"code":              "bounty-no-wheel",
		"title":             "Tenant 2 Bounty Without Explicit Wheel Code",
		"require_claim_tag": false,
		"tiers": []map[string]any{
			{"tier_id": "t1", "label": "Starter", "min_likes": 10, "min_shares": 1, "reward_coins": 50, "reward_draws": 2},
		},
	})
	if campRec.Code != http.StatusCreated {
		t.Fatalf("create tenant 2 campaign failed: %d %s", campRec.Code, campRec.Body.String())
	}

	// [H-06] Tenant 1 admin attempting body tenant_id=2 override MUST be rejected with 403!
	forbidCrossBody := doReq(t, r, http.MethodPost, "/api/bounty/submissions", t1Admin, map[string]any{
		"tenant_id":     2,
		"campaign_code": "bounty-no-wheel",
		"video_url":     "https://www.youtube.com/watch?v=Tenant2Vid01",
	})
	if forbidCrossBody.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 1 admin passes body tenant_id=2, got %d", forbidCrossBody.Code)
	}

	// [H-06] Pure service token creates submission in Tenant 2 using JSON body tenant_id=2 (no query param!)
	subRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions", pureSvcTok, map[string]any{
		"tenant_id":     2,
		"user_id":       505,
		"username":      "creator505",
		"campaign_code": "bounty-no-wheel",
		"video_url":     "https://www.youtube.com/watch?v=Tenant2Vid01",
	})
	if subRec.Code != http.StatusCreated {
		t.Fatalf("pure service token submission with body tenant_id=2 failed: %d %s", subRec.Code, subRec.Body.String())
	}
	subNo := decodeJSONMap(t, subRec)["submission"].(map[string]any)["sub_no"].(string)

	// [H-06] & [C-04] Pure service token reviews submission in Tenant 2 via JSON body tenantId=2 -> triggers strict svc-lottery grant!
	revRec := doReq(t, r, http.MethodPost, "/api/bounty/submissions/review", pureSvcTok, map[string]any{
		"tenantId":     2,
		"sub_no":       subNo,
		"status":       "approved",
		"likes_count":  20,
		"shares_count": 3,
	})
	if revRec.Code != http.StatusOK {
		t.Fatalf("pure service token review with body tenantId=2 failed: %d %s", revRec.Code, revRec.Body.String())
	}
	p0 := decodeJSONMap(t, revRec)["submission"].(map[string]any)["payouts"].([]any)[0].(map[string]any)
	if p0["lottery_synced"] != true {
		t.Fatalf("expected lottery_synced=true against strict svc-lottery contract, got %+v", p0)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(grantPayloads) != 1 {
		t.Fatalf("expected 1 lottery grant call, got %d", len(grantPayloads))
	}
	gp := grantPayloads[0]
	if gp["source"] != "bounty" || gp["source_ref"] != subNo || gp["sourceRef"] != subNo {
		t.Fatalf("unexpected grant source/source_ref: %+v", gp)
	}
	if _, hasCamp := gp["campaign_code"]; hasCamp {
		t.Fatalf("expected campaign_code omitted when lottery_campaign_code is empty: %+v", gp)
	}
	if _, hasCampC := gp["campaignCode"]; hasCampC {
		t.Fatalf("expected campaignCode omitted when lottery_campaign_code is empty: %+v", gp)
	}
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicBool) Load() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.v
}

func (a *atomicBool) Store(val bool) {
	a.mu.Lock()
	a.v = val
	a.mu.Unlock()
}
