package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
)

const (
	scopeGoogleIndexing    = "https://www.googleapis.com/auth/indexing"
	scopeGoogleWebmasters  = "https://www.googleapis.com/auth/webmasters"
	scopeGoogleDataManager = "https://www.googleapis.com/auth/datamanager"
)

// svcAdsTrackAllowlist mirrors E:\work\platfarm-ads\allowlist.go 100% accurately so
// every funnel step, dwell event (page_exit), scroll_depth, and error event mirrors cleanly.
var svcAdsTrackAllowlist = map[string]bool{
	"page_view": true, "page_exit": true, "scroll_depth": true, "element_click": true,
	"element_view":   true,
	"view_item_list": true, "view_item": true, "product_click": true, "product_preview_open": true,
	"search": true, "search_result": true, "search_suggest_pick": true, "filter_apply": true, "filter_reset": true, "zero_result": true,
	"add_to_cart": true, "remove_from_cart": true, "cart_qty_change": true, "begin_checkout": true,
	"form_progress": true, "payment_redirect": true, "checkout_failed": true,
	"select_item": true, "change_quantity": true, "buy_now_click": true, "view_cart": true,
	"checkout_field": true, "coupon_apply": true,
	"select_payment_method": true, "payment_submit": true, "payment_result": true,
	"contact_click": true, "search_select": true,
	"add_payment_info": true, "form_start": true, "start_purchase_path": true,
	"login_click": true, "sign_up_click": true, "login": true, "sign_up": true,
	"locale_change": true, "trust_click": true,
	"server_switch": true, "server_required": true,
	"coupon_view": true, "coupon_interact": true, "coupon_apply_attempt": true, "coupon_apply_result": true,
	"js_error": true, "unhandled_rejection": true, "resource_error": true, "api_error": true, "telemetry_dropped": true,
	"catalog_load_failed": true, "catalog_load_retry": true, "catalog_load_recovered": true, "catalog_load_final_failed": true,
}

// telemetryOnlyEvents are granular browser session timeline events meant for Relay & svc-ads
// session journey reconstruction, NOT external paid ad conversion bidding endpoints.
var telemetryOnlyEvents = map[string]bool{
	"page_exit": true, "scroll_depth": true, "element_click": true, "element_view": true,
	"form_progress": true, "checkout_field": true, "locale_change": true, "trust_click": true,
	"server_switch": true, "server_required": true,
	"js_error": true, "unhandled_rejection": true, "resource_error": true, "api_error": true, "telemetry_dropped": true,
	"catalog_load_failed": true, "catalog_load_retry": true, "catalog_load_recovered": true, "catalog_load_final_failed": true,
}

// providerEndpoints allows clean mock URL overrides in unit tests while using production endpoints by default.
type providerEndpoints struct {
	IndexNowURL       string
	GoogleTokenURL    string
	GoogleIndexingURL string
	GoogleWebmasters  string
	GoogleDMURL       string
	FBGraphURL        string
	GA4URL            string
	BingURL           string
	AdsInternalURL    string
}

func defaultProviderEndpoints() providerEndpoints {
	adsInternal := strings.TrimRight(strings.TrimSpace(os.Getenv("SEO_ADS_INTERNAL_URL")), "/")
	if adsInternal == "" {
		adsInternal = "http://svc-ads:8080/api/ads"
	}
	return providerEndpoints{
		IndexNowURL:       "https://api.indexnow.org/indexnow",
		GoogleTokenURL:    "https://oauth2.googleapis.com/token",
		GoogleIndexingURL: "https://indexing.googleapis.com",
		GoogleWebmasters:  "https://www.googleapis.com",
		GoogleDMURL:       "https://datamanager.googleapis.com",
		FBGraphURL:        "https://graph.facebook.com",
		GA4URL:            "https://www.google-analytics.com",
		BingURL:           "https://bat.bing.com/action/0",
		AdsInternalURL:    adsInternal,
	}
}

type permanentDeliveryError struct {
	httpStatus int
	msg        string
}

func (e permanentDeliveryError) Error() string { return e.msg }

type dispatchOutcome struct {
	HTTPStatus int
	ExternalID string
	Note       string
}

// ── Google Service Account OAuth2 Token Cache (Cached until 2 min before expiry) ──

type cachedGoogleToken struct {
	token     string
	expiresAt time.Time
}

type googleTokenCache struct {
	mu      sync.Mutex
	entries map[string]cachedGoogleToken
	nowFn   func() time.Time
}

func newGoogleTokenCache() *googleTokenCache {
	return &googleTokenCache{
		entries: make(map[string]cachedGoogleToken),
		nowFn:   time.Now,
	}
}

type googleServiceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

func parseRSAPrivateKeyPEM(rawPEM string) (*rsa.PrivateKey, error) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(rawPEM), `\n`, "\n")
	block, _ := pem.Decode([]byte(cleaned))
	if block == nil {
		return nil, errors.New("google service account private_key is not valid PEM")
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if k, ok := parsed.(*rsa.PrivateKey); ok {
			return k, nil
		}
		return nil, errors.New("google service account PKCS#8 key is not RSA")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("failed to parse google service account RSA private_key")
}

func (c *googleTokenCache) AccessToken(ctx context.Context, httpClient *http.Client, saJSON, scope, fallbackTokenURL string) (string, error) {
	var sa googleServiceAccount
	if err := json.Unmarshal([]byte(saJSON), &sa); err != nil || strings.TrimSpace(sa.ClientEmail) == "" {
		return "", permanentDeliveryError{msg: "invalid google_sa_json credentials"}
	}
	privKey, err := parseRSAPrivateKeyPEM(sa.PrivateKey)
	if err != nil {
		return "", permanentDeliveryError{msg: err.Error()}
	}
	tokenURI := strings.TrimSpace(sa.TokenURI)
	if tokenURI == "" {
		tokenURI = fallbackTokenURL
	}
	if fallbackTokenURL != "" && fallbackTokenURL != "https://oauth2.googleapis.com/token" {
		// Honor unit-test token endpoint override
		tokenURI = fallbackTokenURL
	}
	if err := pfnet.ValidateExternalURL(tokenURI); err != nil {
		return "", permanentDeliveryError{msg: "unsafe google token_uri: " + err.Error()}
	}

	cacheKey := sha256Hex(sa.ClientEmail+"|"+scope+"|"+tokenURI+"|"+sa.PrivateKey[:min(len(sa.PrivateKey), 64)])
	now := c.nowFn()

	c.mu.Lock()
	if ent, ok := c.entries[cacheKey]; ok && ent.token != "" && now.Add(2*time.Minute).Before(ent.expiresAt) {
		tok := ent.token
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	headerB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claimsBytes, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": scope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	signingInput := headerB64 + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign google jwt assertion: %w", err)
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("google oauth2 token exchange: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("google token HTTP %d: %s", resp.StatusCode, clipStr(string(raw), 240))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return "", permanentDeliveryError{httpStatus: resp.StatusCode, msg: msg}
		}
		return "", errors.New(msg)
	}

	var tokResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil || tokResp.AccessToken == "" {
		return "", errors.New("invalid google oauth2 token response")
	}
	ttl := time.Duration(tokResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}

	c.mu.Lock()
	c.entries[cacheKey] = cachedGoogleToken{
		token:     tokResp.AccessToken,
		expiresAt: now.Add(ttl),
	}
	c.mu.Unlock()

	return tokResp.AccessToken, nil
}

// ── Outbound Channel Dispatchers ─────────────────────────────────────────────

func (s *server) dispatchOneDelivery(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	if site == nil || !site.Enabled {
		return dispatchOutcome{Note: "site disabled or deleted"}, permanentDeliveryError{msg: "site disabled or deleted"}
	}

	switch d.Channel {
	case ChannelIndexNow:
		return s.dispatchIndexNow(ctx, site, d)
	case ChannelGoogleIndexing:
		return s.dispatchGoogleIndexing(ctx, site, d)
	case ChannelFBScrape:
		return s.dispatchFBScrape(ctx, site, d)
	case ChannelGoogleMP:
		return s.dispatchGoogleMP(ctx, site, d)
	case ChannelGoogleAds:
		return s.dispatchGoogleAdsDM(ctx, site, d)
	case ChannelBingCAPI:
		return s.dispatchBingCAPI(ctx, site, d)
	case ChannelFBCAPI:
		return s.dispatchFBCAPI(ctx, site, d)
	case ChannelHubRelay:
		return s.dispatchHubRelay(ctx, site, d)
	case ChannelAdsMirror:
		return s.dispatchAdsMirror(ctx, site, d)
	default:
		return dispatchOutcome{}, permanentDeliveryError{msg: "unsupported channel: " + d.Channel}
	}
}

func classifyHTTPResponse(status int, body []byte, okNote string) (dispatchOutcome, error) {
	snippet := clipStr(strings.TrimSpace(string(body)), 260)
	if status >= 200 && status < 300 {
		note := okNote
		if note == "" {
			note = "OK"
		}
		return dispatchOutcome{HTTPStatus: status, Note: note}, nil
	}
	msg := fmt.Sprintf("HTTP %d", status)
	if snippet != "" {
		msg += ": " + snippet
	}
	// 4xx (except 408 Request Timeout & 429 Too Many Requests) are permanent client/payload errors
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
		return dispatchOutcome{HTTPStatus: status, Note: msg}, permanentDeliveryError{httpStatus: status, msg: msg}
	}
	return dispatchOutcome{HTTPStatus: status, Note: msg}, errors.New(msg)
}

// 1. IndexNow (Bing / Yandex / Seznam / Naver)
func (s *server) dispatchIndexNow(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	if strings.TrimSpace(site.IndexNowKey) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "indexnow_key is empty"}
	}
	var p URLDeliveryPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil || len(p.URLs) == 0 {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid indexnow url payload"}
	}
	host := p.Host
	if host == "" {
		if u, err := url.Parse(p.URLs[0]); err == nil {
			host = strings.ToLower(u.Hostname())
		}
	}
	keyLoc := strings.TrimSpace(p.KeyLocation)
	if keyLoc == "" {
		keyLoc = strings.TrimSpace(site.IndexNowKeyLocation)
	}
	if keyLoc == "" && host != "" {
		keyLoc = fmt.Sprintf("https://%s/api/seo/public/indexnow/%s.txt", host, site.IndexNowKey)
	}
	if keyLoc != "" {
		if err := pfnet.ValidateExternalURL(keyLoc); err != nil {
			return dispatchOutcome{}, permanentDeliveryError{msg: "invalid indexnow keyLocation: " + err.Error()}
		}
	}

	reqBody, _ := json.Marshal(map[string]any{
		"host":        host,
		"key":         site.IndexNowKey,
		"keyLocation": keyLoc,
		"urlList":     p.URLs,
	})
	endpoint := s.endpoints.IndexNowURL
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, fmt.Sprintf("IndexNow pushed %d URL(s)", len(p.URLs)))
}

// 2. Google Indexing API v3 & Search Console Sitemap Ping
func (s *server) dispatchGoogleIndexing(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	saJSON, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretGoogleSA)
	if err != nil || strings.TrimSpace(saJSON) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "google_sa_json not configured in vault"}
	}
	var p URLDeliveryPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid google_indexing payload"}
	}
	targetURL := d.TargetURL
	if targetURL == "" && len(p.URLs) > 0 {
		targetURL = p.URLs[0]
	}
	if targetURL == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "missing target URL"}
	}
	action := p.Action
	if action == "" {
		action = ActionURLUpdated
	}

	if action == ActionSitemapPing {
		tok, err := s.googleTokens.AccessToken(ctx, s.externalHTTP, saJSON, scopeGoogleWebmasters, s.endpoints.GoogleTokenURL)
		if err != nil {
			return dispatchOutcome{}, err
		}
		u, err := url.Parse(targetURL)
		if err != nil || u.Host == "" {
			return dispatchOutcome{}, permanentDeliveryError{msg: "invalid sitemap URL"}
		}
		siteRoot := u.Scheme + "://" + u.Host + "/"
		endpoint := fmt.Sprintf("%s/webmasters/v3/sites/%s/sitemaps/%s",
			strings.TrimRight(s.endpoints.GoogleWebmasters, "/"),
			url.PathEscape(siteRoot),
			url.PathEscape(targetURL),
		)
		if err := pfnet.ValidateExternalURL(endpoint); err != nil {
			return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, nil)
		if err != nil {
			return dispatchOutcome{}, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := s.externalHTTP.Do(req)
		if err != nil {
			return dispatchOutcome{}, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return classifyHTTPResponse(resp.StatusCode, raw, "Google Sitemap submitted")
	}

	tok, err := s.googleTokens.AccessToken(ctx, s.externalHTTP, saJSON, scopeGoogleIndexing, s.endpoints.GoogleTokenURL)
	if err != nil {
		return dispatchOutcome{}, err
	}
	endpoint := strings.TrimRight(s.endpoints.GoogleIndexingURL, "/") + "/v3/urlNotifications:publish"
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}
	reqBody, _ := json.Marshal(map[string]string{
		"url":  targetURL,
		"type": action,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "Google Indexing "+action)
}

// 3. Facebook / Meta Graph OpenGraph Scrape
func (s *server) dispatchFBScrape(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	fbToken, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretFBAccessToken)
	if err != nil || strings.TrimSpace(fbToken) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "fb_access_token not configured in vault"}
	}
	targetURL := d.TargetURL
	if targetURL == "" {
		var p URLDeliveryPayload
		_ = json.Unmarshal(d.PayloadJSON, &p)
		if len(p.URLs) > 0 {
			targetURL = p.URLs[0]
		}
	}
	if targetURL == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "missing target URL for fb_scrape"}
	}
	endpoint := strings.TrimRight(s.endpoints.FBGraphURL, "/") + "/v21.0/"
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}
	form := url.Values{
		"id":           {targetURL},
		"scrape":       {"true"},
		"access_token": {fbToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "Facebook OG cache scraped")
}

// 4. Google GA4 Measurement Protocol (google_mp)
func sanitizeGA4EventName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.ReplaceAll(n, "-", "_")
	n = ga4EventSafeRE.ReplaceAllString(n, "_")
	n = strings.Trim(n, "_")
	if n == "" {
		return "conversion_event"
	}
	if n[0] >= '0' && n[0] <= '9' {
		n = "ev_" + n
	}
	if len(n) > 40 {
		n = n[:40]
	}
	return n
}

func (s *server) dispatchGoogleMP(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	if strings.TrimSpace(site.GA4MeasurementID) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "ga4_measurement_id is empty"}
	}
	apiSecret, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretGA4APISecret)
	if err != nil || strings.TrimSpace(apiSecret) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "ga4_api_secret not configured in vault"}
	}
	var p ConversionPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid conversion payload"}
	}

	clientID := firstNonEmpty(p.VisitorID, p.SessionID, p.EventID)
	engagementMS := int64(1)
	if p.DwellMS > 0 {
		engagementMS = p.DwellMS
	} else if p.DwellMSSinceEnter > 0 {
		engagementMS = p.DwellMSSinceEnter
	}

	params := map[string]any{
		"currency":             p.Currency,
		"engagement_time_msec": engagementMS,
	}
	if p.Value > 0 || strings.EqualFold(p.Event, "purchase") {
		params["value"] = p.Value
	}
	if p.OrderNo != "" {
		params["transaction_id"] = p.OrderNo
	}
	if p.SessionID != "" {
		params["session_id"] = p.SessionID
	}
	if p.Gclid != "" {
		params["gclid"] = p.Gclid
	}
	if p.UTMCampaign != "" {
		params["campaign"] = p.UTMCampaign
	}
	if p.UTMSource != "" {
		params["source"] = p.UTMSource
	}
	if p.UTMMedium != "" {
		params["medium"] = p.UTMMedium
	}
	if p.UTMTerm != "" {
		params["term"] = p.UTMTerm
	}
	if p.UTMContent != "" {
		params["content"] = p.UTMContent
	}
	if p.PageURL != "" {
		params["page_location"] = p.PageURL
	}
	if p.StepSeq > 0 {
		params["step_seq"] = p.StepSeq
	}

	bodyMap := map[string]any{
		"client_id":        clientID,
		"timestamp_micros": p.OccurredMS * 1000,
		"events": []map[string]any{{
			"name":   sanitizeGA4EventName(p.Event),
			"params": params,
		}},
	}
	if p.UserRefHash != "" {
		bodyMap["user_id"] = p.UserRefHash
	}
	if p.EmailHash != "" {
		bodyMap["user_data"] = map[string]any{
			"sha256_email_address": p.EmailHash,
		}
	}

	q := url.Values{
		"measurement_id": {strings.TrimSpace(site.GA4MeasurementID)},
		"api_secret":     {apiSecret},
	}
	endpoint := strings.TrimRight(s.endpoints.GA4URL, "/") + "/mp/collect?" + q.Encode()
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}

	reqBody, _ := json.Marshal(bodyMap)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "GA4 MP event collected")
}

// 5. Google Ads Data Manager v1 (google_ads)
func (s *server) dispatchGoogleAdsDM(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	if strings.TrimSpace(site.GoogleAdsAccount) == "" || strings.TrimSpace(site.GoogleConversionAction) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "google_ads_account or google_conversion_action missing"}
	}
	saJSON, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretGoogleSA)
	if err != nil || strings.TrimSpace(saJSON) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "google_sa_json not configured in vault"}
	}
	var p ConversionPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid conversion payload"}
	}

	tok, err := s.googleTokens.AccessToken(ctx, s.externalHTTP, saJSON, scopeGoogleDataManager, s.endpoints.GoogleTokenURL)
	if err != nil {
		return dispatchOutcome{}, err
	}

	txID := firstNonEmpty(p.OrderNo, p.EventID)
	ev := map[string]any{
		"transactionId":   txID,
		"eventTimestamp":  time.UnixMilli(p.OccurredMS).UTC().Format(time.RFC3339),
		"conversionValue": p.Value,
		"currency":        p.Currency,
		"eventSource":     "WEB",
		"consent": map[string]any{
			"adUserData": "CONSENT_GRANTED",
		},
	}
	adIDs := map[string]any{}
	switch {
	case p.Gclid != "":
		adIDs["gclid"] = p.Gclid
	case p.Gbraid != "":
		adIDs["gbraid"] = p.Gbraid
	case p.Wbraid != "":
		adIDs["wbraid"] = p.Wbraid
	}
	if len(adIDs) > 0 {
		ev["adIdentifiers"] = adIDs
	}

	var userIDs []map[string]any
	if p.EmailHash != "" {
		userIDs = append(userIDs, map[string]any{"emailAddress": p.EmailHash})
	}
	if p.PhoneHash != "" {
		userIDs = append(userIDs, map[string]any{"phoneNumber": p.PhoneHash})
	}

	payload := map[string]any{
		"destinations": []map[string]any{{
			"operatingAccount": map[string]any{
				"accountType": "GOOGLE_ADS",
				"accountId":   strings.TrimSpace(site.GoogleAdsAccount),
			},
			"productDestinationId": strings.TrimSpace(site.GoogleConversionAction),
		}},
		"events": []map[string]any{ev},
	}
	if len(userIDs) > 0 {
		ev["userData"] = map[string]any{"userIdentifiers": userIDs}
		payload["encoding"] = "HEX"
	}

	endpoint := strings.TrimRight(s.endpoints.GoogleDMURL, "/") + "/v1/events:ingest"
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}
	reqBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	out, cErr := classifyHTTPResponse(resp.StatusCode, raw, "Google Ads Data Manager ingested")
	if cErr != nil {
		return out, cErr
	}
	var respObj struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(raw, &respObj)
	out.ExternalID = respObj.RequestID
	return out, nil
}

// 6. Bing / Microsoft Ads UET CAPI (bing_capi)
func (s *server) dispatchBingCAPI(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	tagID := strings.TrimSpace(site.BingUETTagID)
	if tagID == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "bing_uet_tag_id is empty"}
	}
	var p ConversionPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid conversion payload"}
	}

	baseURL := strings.TrimSpace(site.BingEndpoint)
	if baseURL == "" {
		baseURL = s.endpoints.BingURL
	}
	if err := pfnet.ValidateExternalURL(baseURL); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid bing endpoint: " + err.Error()}
	}

	rnN, _ := rand.Int(rand.Reader, big.NewInt(9000000))
	rnStr := "1000000"
	if rnN != nil {
		rnStr = strconv.FormatInt(rnN.Int64()+1000000, 10)
	}

	u, err := url.Parse(baseURL)
	if err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid bing endpoint URL"}
	}
	q := u.Query()
	q.Set("ti", tagID)
	q.Set("Ver", "2")
	q.Set("evt", "custom")
	q.Set("ea", p.Event)
	q.Set("ev", strconv.FormatFloat(p.Value, 'f', -1, 64))
	q.Set("gc", p.Currency)
	q.Set("rn", rnStr)
	if p.Msclkid != "" {
		q.Set("msclkid", p.Msclkid)
	}
	if p.OrderNo != "" {
		q.Set("tId", p.OrderNo)
	}
	if p.EmailHash != "" {
		q.Set("em", p.EmailHash)
	}
	if p.PageURL != "" {
		q.Set("p", p.PageURL)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return dispatchOutcome{}, err
	}
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	if p.ClientIP != "" {
		req.Header.Set("X-Forwarded-For", p.ClientIP)
	}
	if bingKey, _ := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretBingAPIKey); strings.TrimSpace(bingKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bingKey))
	}

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "Bing UET CAPI dispatched")
}

// 7. Facebook / Meta Conversions API (fb_capi)
func mapMetaEventName(ev string) string {
	switch strings.ToLower(strings.TrimSpace(ev)) {
	case "purchase":
		return "Purchase"
	case "add_to_cart":
		return "AddToCart"
	case "begin_checkout":
		return "InitiateCheckout"
	case "view_item":
		return "ViewContent"
	case "sign_up":
		return "CompleteRegistration"
	case "lead":
		return "Lead"
	case "page_view":
		return "PageView"
	case "search":
		return "Search"
	case "add_payment_info":
		return "AddPaymentInfo"
	default:
		return strings.TrimSpace(ev)
	}
}

func (s *server) dispatchFBCAPI(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	pixelID := strings.TrimSpace(site.FBPixelID)
	if pixelID == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "fb_pixel_id is empty"}
	}
	fbToken, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretFBAccessToken)
	if err != nil || strings.TrimSpace(fbToken) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "fb_access_token not configured in vault"}
	}
	var p ConversionPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid conversion payload"}
	}

	fbc := p.Fbc
	if fbc == "" && p.Fbclid != "" {
		fbc = fmt.Sprintf("fb.1.%d.%s", p.OccurredMS, p.Fbclid)
	}

	userData := map[string]any{}
	if p.EmailHash != "" {
		userData["em"] = []string{p.EmailHash}
	}
	if p.PhoneHash != "" {
		userData["ph"] = []string{p.PhoneHash}
	}
	if p.UserRefHash != "" {
		userData["external_id"] = []string{p.UserRefHash}
	}
	if p.ClientIP != "" {
		userData["client_ip_address"] = p.ClientIP
	}
	if p.UserAgent != "" {
		userData["client_user_agent"] = p.UserAgent
	}
	if fbc != "" {
		userData["fbc"] = fbc
	}
	if p.Fbp != "" {
		userData["fbp"] = p.Fbp
	}

	customData := map[string]any{
		"currency": p.Currency,
		"value":    p.Value,
	}
	if p.OrderNo != "" {
		customData["order_id"] = p.OrderNo
	}
	if len(p.Items) > 0 {
		var skus []string
		for _, it := range p.Items {
			if it.SKU != "" {
				skus = append(skus, it.SKU)
			}
		}
		if len(skus) > 0 {
			customData["content_ids"] = skus
			customData["content_type"] = "product"
		}
	}

	eventObj := map[string]any{
		"event_name":    mapMetaEventName(p.Event),
		"event_time":    p.OccurredMS / 1000,
		"event_id":      p.EventID,
		"action_source": "website",
		"user_data":     userData,
		"custom_data":   customData,
	}
	if p.PageURL != "" {
		eventObj["event_source_url"] = p.PageURL
	}

	bodyMap := map[string]any{
		"data":         []map[string]any{eventObj},
		"access_token": fbToken,
	}
	if tc := strings.TrimSpace(site.FBTestEventCode); tc != "" {
		bodyMap["test_event_code"] = tc
	}

	endpoint := fmt.Sprintf("%s/v21.0/%s/events", strings.TrimRight(s.endpoints.FBGraphURL, "/"), url.PathEscape(pixelID))
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: err.Error()}
	}

	reqBody, _ := json.Marshal(bodyMap)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	out, cErr := classifyHTTPResponse(resp.StatusCode, raw, "Meta CAPI "+mapMetaEventName(p.Event))
	if cErr == nil {
		var fbOut struct {
			FBTraceID string `json:"fbtrace_id"`
		}
		_ = json.Unmarshal(raw, &fbOut)
		out.ExternalID = fbOut.FBTraceID
	}
	return out, cErr
}

// 8. Relay Mode -> Central Hub (hub_relay)
func (s *server) dispatchHubRelay(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	hubBase := strings.TrimRight(strings.TrimSpace(site.RelayHubURL), "/")
	if hubBase == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "relay_hub_url is empty"}
	}
	relayTok, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretRelayIngestToken)
	if err != nil || strings.TrimSpace(relayTok) == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "relay_ingest_token not configured in vault"}
	}

	endpoint := hubBase
	if !strings.HasSuffix(endpoint, "/public/ingest") {
		endpoint += "/public/ingest"
	}
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "unsafe relay_hub_url: " + err.Error()}
	}

	var bodyBytes []byte
	if d.Kind == KindURL {
		var up URLDeliveryPayload
		if err := json.Unmarshal(d.PayloadJSON, &up); err != nil {
			return dispatchOutcome{}, permanentDeliveryError{msg: "invalid relay url payload"}
		}
		bodyBytes, _ = json.Marshal(map[string]any{
			"kind":     KindURL,
			"urls":     up.URLs,
			"action":   up.Action,
			"channels": up.Channels,
		})
	} else {
		var cp ConversionPayload
		if err := json.Unmarshal(d.PayloadJSON, &cp); err != nil {
			return dispatchOutcome{}, permanentDeliveryError{msg: "invalid relay conversion payload"}
		}
		// Marshal ConversionPayload into a map and stamp kind="conversion" (zero raw PII!)
		rawCP, _ := json.Marshal(cp)
		var m map[string]any
		_ = json.Unmarshal(rawCP, &m)
		if m == nil {
			m = map[string]any{}
		}
		m["kind"] = KindConversion
		bodyBytes, _ = json.Marshal(m)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(relayTok))

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "Relayed to central hub")
}

// 9. Seamless svc-ads (ads.mmom.com) Mirror (ads_mirror)
// CRITICAL invariant:
//   - Only pass click_id & click_src to svc-ads when click_src is "gclid", "gbraid", or "wbraid"!
//   - When click_src is "msclkid", "fbclid", or "ttclid", omit click_id & click_src so old svc-ads
//     never misclassifies non-Google clicks as gclid, and default utm_source to "bing" / "facebook" / "tiktok".
func prepareAdsMirrorAttribution(p ConversionPayload) (clickID, clickSrc, utmSource string) {
	utmSource = p.UTMSource
	switch {
	case p.Gclid != "":
		return p.Gclid, "gclid", utmSource
	case p.Gbraid != "":
		return p.Gbraid, "gbraid", utmSource
	case p.Wbraid != "":
		return p.Wbraid, "wbraid", utmSource
	case p.ClickSrc == "gclid" || p.ClickSrc == "gbraid" || p.ClickSrc == "wbraid":
		return p.ClickID, p.ClickSrc, utmSource
	}

	// Non-Google click identifiers: NEVER pass click_id/click_src to svc-ads!
	if utmSource == "" {
		switch {
		case p.Msclkid != "" || p.ClickSrc == "msclkid":
			utmSource = "bing"
		case p.Fbclid != "" || p.ClickSrc == "fbclid":
			utmSource = "facebook"
		case p.Ttclid != "" || p.ClickSrc == "ttclid":
			utmSource = "tiktok"
		}
	}
	return "", "", utmSource
}

func formatAdsSafeEventID(rawID string) string {
	trimmed := strings.TrimSpace(rawID)
	if adsEventIDRE.MatchString(trimmed) {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "evt-" + hex.EncodeToString(sum[:16])
}

func buildAdsMirrorTrackProps(p ConversionPayload) map[string]any {
	out := make(map[string]any, 10)
	for k, v := range p.Props {
		out[k] = v
	}
	if p.StepSeq > 0 {
		out["step_seq"] = p.StepSeq
	}
	if p.EnterTS > 0 {
		out["enter_ts"] = p.EnterTS
	}
	if p.FromPath != "" {
		out["from_path"] = p.FromPath
	}
	if p.DwellMS > 0 || strings.EqualFold(p.Event, "page_exit") {
		out["dwell_ms"] = p.DwellMS
	}
	if p.DwellMSSinceEnter > 0 {
		out["dwell_ms_since_enter"] = p.DwellMSSinceEnter
	}
	if p.ScrollPct > 0 || strings.EqualFold(p.Event, "page_exit") {
		out["scroll_pct"] = p.ScrollPct
		if strings.EqualFold(p.Event, "page_exit") {
			out["max_scroll"] = p.ScrollPct
		}
	}
	if p.Value > 0 {
		out["value"] = p.Value
		out["currency"] = p.Currency
	}
	// Keep well below svc-ads maxPropsBytes (800 bytes)
	if encoded, err := json.Marshal(out); err == nil && len(encoded) > 760 {
		compact := map[string]any{}
		for _, k := range []string{"step_seq", "dwell_ms", "dwell_ms_since_enter", "scroll_pct", "max_scroll", "from_path", "value", "currency", "depth"} {
			if v, ok := out[k]; ok {
				compact[k] = v
			}
		}
		return compact
	}
	return out
}

func (s *server) resolveAdsMirrorEndpoint(site *SeoSite) (baseURL string, client *http.Client, err error) {
	if site.AdsMirrorMode == AdsMirrorExternal {
		ext := strings.TrimRight(strings.TrimSpace(site.AdsMirrorURL), "/")
		if ext == "" {
			return "", nil, permanentDeliveryError{msg: "ads_mirror_url is required in external mode"}
		}
		if vErr := pfnet.ValidateExternalURL(ext); vErr != nil {
			return "", nil, permanentDeliveryError{msg: "unsafe ads_mirror_url: " + vErr.Error()}
		}
		return ext, s.externalHTTP, nil
	}
	internalBase := strings.TrimRight(strings.TrimSpace(s.endpoints.AdsInternalURL), "/")
	if internalBase == "" {
		internalBase = "http://svc-ads:8080/api/ads"
	}
	if _, ok := pfnet.IsInternalServiceURL(internalBase); !ok && os.Getenv("PFNET_ALLOW_LOCAL_TEST") != "1" {
		return "", nil, permanentDeliveryError{msg: "invalid internal svc-ads URL: " + internalBase}
	}
	return internalBase, s.internalHTTP, nil
}

func (s *server) dispatchAdsMirror(ctx context.Context, site *SeoSite, d *SeoDelivery) (dispatchOutcome, error) {
	var p ConversionPayload
	if err := json.Unmarshal(d.PayloadJSON, &p); err != nil {
		return dispatchOutcome{}, permanentDeliveryError{msg: "invalid conversion payload"}
	}

	adsBase, httpCli, err := s.resolveAdsMirrorEndpoint(site)
	if err != nil {
		return dispatchOutcome{}, err
	}
	clickID, clickSrc, utmSource := prepareAdsMirrorAttribution(p)
	evLower := strings.ToLower(strings.TrimSpace(p.Event))

	// Case 1: Purchase -> POST {adsBase}/purchase
	if evLower == "purchase" {
		purchaseTok, err := s.vault.Get(ctx, site.TenantID, site.SiteKey, SecretAdsPurchaseToken)
		if err != nil || strings.TrimSpace(purchaseTok) == "" {
			return dispatchOutcome{}, permanentDeliveryError{msg: "ads_purchase_token not configured in vault"}
		}
		orderNo := p.OrderNo
		if orderNo == "" {
			orderNo = clipStr(p.EventID, 80)
		}
		bodyMap := map[string]any{
			"session_id":   p.SessionID,
			"visitor_id":   p.VisitorID,
			"site":         site.SiteKey,
			"channel":      "web",
			"click_id":     clickID,
			"click_src":    clickSrc,
			"utm_source":   utmSource,
			"utm_medium":   p.UTMMedium,
			"utm_campaign": p.UTMCampaign,
			"utm_term":     p.UTMTerm,
			"utm_content":  p.UTMContent,
			"path":         p.Path,
			"order_no":     orderNo,
			"total":        p.Value,
			"occurred_ms":  p.OccurredMS,
			"currency":     p.Currency,
			"user_ref":     firstNonEmpty(p.UserRefHash, p.EmailHash),
		}
		if p.PaymentMethod != "" {
			bodyMap["payment_method"] = p.PaymentMethod
		}
		if p.CouponCode != "" {
			bodyMap["coupon_code"] = p.CouponCode
		}
		if len(p.Items) > 0 {
			bodyMap["items"] = p.Items
		}

		reqBody, _ := json.Marshal(bodyMap)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, adsBase+"/purchase", bytes.NewReader(reqBody))
		if err != nil {
			return dispatchOutcome{}, err
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(purchaseTok))
		if p.UserAgent != "" {
			req.Header.Set("User-Agent", p.UserAgent)
		}
		if p.ClientIP != "" {
			req.Header.Set("X-Forwarded-For", p.ClientIP)
		}

		resp, err := httpCli.Do(req)
		if err != nil {
			return dispatchOutcome{}, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return classifyHTTPResponse(resp.StatusCode, raw, "Mirrored purchase to svc-ads")
	}

	// Case 2: Non-purchase allowlisted funnel/dwell events -> POST {adsBase}/track
	if !svcAdsTrackAllowlist[evLower] {
		return dispatchOutcome{Note: "event not in svc-ads track allowlist"}, nil
	}
	primaryOrigin := site.PrimaryOrigin
	if primaryOrigin == "" && len(site.Origins) > 0 {
		primaryOrigin = site.Origins[0]
	}
	if primaryOrigin == "" && p.PageURL != "" {
		if u, uErr := url.Parse(p.PageURL); uErr == nil && u.Hostname() != "" {
			primaryOrigin = strings.ToLower(u.Hostname())
		}
	}
	if primaryOrigin == "" {
		return dispatchOutcome{}, permanentDeliveryError{msg: "site primary_origin/origins required for svc-ads /track mirror"}
	}

	trackBody := map[string]any{
		"event":        evLower,
		"event_id":     formatAdsSafeEventID(p.EventID),
		"session_id":   p.SessionID,
		"visitor_id":   p.VisitorID,
		"site":         site.SiteKey,
		"channel":      "web",
		"occurred_ms":  p.OccurredMS,
		"path":         p.Path,
		"click_id":     clickID,
		"click_src":    clickSrc,
		"utm_source":   utmSource,
		"utm_medium":   p.UTMMedium,
		"utm_campaign": p.UTMCampaign,
		"utm_term":     p.UTMTerm,
		"utm_content":  p.UTMContent,
		"props":        buildAdsMirrorTrackProps(p),
		"user_ref":     firstNonEmpty(p.UserRefHash, p.EmailHash),
	}
	if len(p.DeviceInfo) > 0 {
		trackBody["device_info"] = p.DeviceInfo
	}

	reqBody, _ := json.Marshal(trackBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, adsBase+"/track", bytes.NewReader(reqBody))
	if err != nil {
		return dispatchOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Origin", "https://"+primaryOrigin)
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	if p.ClientIP != "" {
		req.Header.Set("X-Forwarded-For", p.ClientIP)
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return dispatchOutcome{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyHTTPResponse(resp.StatusCode, raw, "Mirrored "+evLower+" to svc-ads /track")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
