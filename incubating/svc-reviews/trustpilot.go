package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
)

type tpEndpoints struct {
	APIBaseURL         string
	InvitationsBaseURL string
}

func defaultTPEndpoints() tpEndpoints {
	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("REVIEWS_TP_API_BASE_URL")), "/")
	if apiBase == "" {
		apiBase = "https://api.trustpilot.com"
	}
	invBase := strings.TrimRight(strings.TrimSpace(os.Getenv("REVIEWS_TP_INVITATIONS_BASE_URL")), "/")
	if invBase == "" {
		invBase = "https://invitations-api.trustpilot.com"
	}
	return tpEndpoints{
		APIBaseURL:         apiBase,
		InvitationsBaseURL: invBase,
	}
}

type cachedOAuthToken struct {
	token     string
	expiresAt time.Time
}

type tpTokenCache struct {
	mu    sync.Mutex
	items map[string]cachedOAuthToken
}

func newTPTokenCache() *tpTokenCache {
	return &tpTokenCache{items: make(map[string]cachedOAuthToken)}
}

type tpUnitCredentials struct {
	APIKey      string
	APISecret   string
	AccessToken string
}

func (s *server) loadTPCredentials(ctx context.Context, unit *ReviewUnit) tpUnitCredentials {
	if unit == nil || s.vault == nil {
		return tpUnitCredentials{}
	}
	var creds tpUnitCredentials
	if unit.TPAPIKeySet {
		creds.APIKey, _ = s.vault.Get(ctx, unit.TenantID, unit.SiteKey, SecretTPAPIKey)
	}
	if unit.TPAPISecretSet {
		creds.APISecret, _ = s.vault.Get(ctx, unit.TenantID, unit.SiteKey, SecretTPAPISecret)
	}
	if unit.TPAccessTokenSet {
		creds.AccessToken, _ = s.vault.Get(ctx, unit.TenantID, unit.SiteKey, SecretTPAccessToken)
	}
	return creds
}

// resolveTPAccessToken returns an explicit tp_access_token if configured, or exchanges
// tp_api_key + tp_api_secret via Trustpilot OAuth2 client_credentials with in-memory caching.
func (s *server) resolveTPAccessToken(ctx context.Context, creds tpUnitCredentials) (string, error) {
	if tok := strings.TrimSpace(creds.AccessToken); tok != "" {
		return tok, nil
	}
	apiKey := strings.TrimSpace(creds.APIKey)
	apiSecret := strings.TrimSpace(creds.APISecret)
	if apiKey == "" || apiSecret == "" {
		return "", nil
	}

	apiBase := strings.TrimRight(strings.TrimSpace(s.endpoints.APIBaseURL), "/")
	cacheKey := sha256Hex(apiBase + "\x00" + apiKey + "\x00" + apiSecret)

	s.tpTokens.mu.Lock()
	if hit, ok := s.tpTokens.items[cacheKey]; ok && hit.token != "" && time.Now().Add(45*time.Second).Before(hit.expiresAt) {
		tok := hit.token
		s.tpTokens.mu.Unlock()
		return tok, nil
	}
	s.tpTokens.mu.Unlock()

	tokenURL := apiBase + "/v1/oauth/oauth-business-users-for-applications/accesstoken"
	if err := pfnet.ValidateExternalURL(tokenURL); err != nil {
		return "", err
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	basic := base64.StdEncoding.EncodeToString([]byte(apiKey + ":" + apiSecret))
	req.Header.Set("Authorization", "Basic "+basic)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("trustpilot oauth exchange failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("trustpilot oauth HTTP %d: %s", resp.StatusCode, clipStr(string(raw), 200))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("invalid trustpilot oauth token response")
	}

	ttl := 55 * time.Minute
	switch v := parsed.ExpiresIn.(type) {
	case float64:
		if v > 60 {
			ttl = time.Duration(v) * time.Second
		}
	case string:
		if d, pErr := time.ParseDuration(strings.TrimSpace(v) + "s"); pErr == nil && d > time.Minute {
			ttl = d
		}
	}

	tok := strings.TrimSpace(parsed.AccessToken)
	s.tpTokens.mu.Lock()
	s.tpTokens.items[cacheKey] = cachedOAuthToken{
		token:     tok,
		expiresAt: time.Now().Add(ttl),
	}
	s.tpTokens.mu.Unlock()
	return tok, nil
}

type tpInvitationRequest struct {
	OrderNo       string
	CustomerEmail string // Held strictly in stack memory; never persisted
	CustomerName  string
	Locale        string
	RedirectURL   string
}

// createTrustpilotInvitationLink calls POST {InvitationsBaseURL}/v1/private/business-units/{businessUnitId}/invitation-links
// when Trustpilot Business Unit + OAuth/Access credentials are configured.
func (s *server) createTrustpilotInvitationLink(ctx context.Context, unit *ReviewUnit, in tpInvitationRequest) (string, bool, error) {
	if unit == nil || strings.TrimSpace(unit.BusinessUnitID) == "" {
		return "", false, nil
	}
	creds := s.loadTPCredentials(ctx, unit)
	accessTok, err := s.resolveTPAccessToken(ctx, creds)
	if err != nil {
		return "", false, err
	}
	if accessTok == "" {
		return "", false, nil
	}

	invBase := strings.TrimRight(strings.TrimSpace(s.endpoints.InvitationsBaseURL), "/")
	endpoint := fmt.Sprintf("%s/v1/private/business-units/%s/invitation-links",
		invBase, url.PathEscape(strings.TrimSpace(unit.BusinessUnitID)))
	if err := pfnet.ValidateExternalURL(endpoint); err != nil {
		return "", false, err
	}

	bodyMap := map[string]any{
		"referenceId": in.OrderNo,
		"locale":      in.Locale,
	}
	if strings.TrimSpace(in.CustomerEmail) != "" {
		bodyMap["email"] = strings.TrimSpace(in.CustomerEmail)
	}
	if strings.TrimSpace(in.CustomerName) != "" {
		bodyMap["name"] = strings.TrimSpace(in.CustomerName)
	}
	if strings.TrimSpace(in.RedirectURL) != "" {
		bodyMap["redirectUri"] = strings.TrimSpace(in.RedirectURL)
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return "", false, err
	}

	tctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(tctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+accessTok)
	if strings.TrimSpace(creds.APIKey) != "" {
		req.Header.Set("apikey", strings.TrimSpace(creds.APIKey))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.externalHTTP.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("trustpilot invitation-links request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("trustpilot invitation-links HTTP %d: %s", resp.StatusCode, clipStr(scrubEmails(string(raw), 180), 180))
	}

	var out struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.URL) == "" {
		return "", false, errors.New("trustpilot invitation-links response missing url")
	}
	link := strings.TrimSpace(out.URL)
	if err := pfnet.ValidateExternalURL(link); err != nil {
		return "", false, fmt.Errorf("invalid trustpilot invitation url: %w", err)
	}
	return link, true, nil
}

// ── Trustpilot Sync & Webhook Parsing Structures ─────────────────────────────

type tpParsedSummary struct {
	TrustScore      float64
	Stars           int
	TotalReviews    int64
	HasDistribution bool
	Dist1           int64
	Dist2           int64
	Dist3           int64
	Dist4           int64
	Dist5           int64
}

type tpParsedReview struct {
	ExternalReviewID string
	Stars            int
	Title            string
	Content          string
	AuthorName       string
	Locale           string
	ReferenceID      string
	IsVerified       bool
	ReviewedAt       time.Time
}

func attachTPAuthHeaders(req *http.Request, apiKey, accessToken string) {
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("apikey", strings.TrimSpace(apiKey))
	}
	if strings.TrimSpace(accessToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	}
	req.Header.Set("Accept", "application/json")
}

func (s *server) fetchTrustpilotUnitAndReviews(ctx context.Context, unit *ReviewUnit) (*tpParsedSummary, []tpParsedReview, error) {
	if unit == nil || strings.TrimSpace(unit.BusinessUnitID) == "" {
		return nil, nil, errors.New("business_unit_id is required to sync from Trustpilot API")
	}
	creds := s.loadTPCredentials(ctx, unit)
	accessTok, _ := s.resolveTPAccessToken(ctx, creds)
	if strings.TrimSpace(creds.APIKey) == "" && strings.TrimSpace(accessTok) == "" {
		return nil, nil, errors.New("Trustpilot credentials (tp_api_key or tp_access_token) are not configured for this site")
	}

	apiBase := strings.TrimRight(strings.TrimSpace(s.endpoints.APIBaseURL), "/")
	buID := url.PathEscape(strings.TrimSpace(unit.BusinessUnitID))

	unitURL := fmt.Sprintf("%s/v1/business-units/%s", apiBase, buID)
	if err := pfnet.ValidateExternalURL(unitURL); err != nil {
		return nil, nil, err
	}

	sctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	// 1. Fetch Business Unit Summary
	uReq, err := http.NewRequestWithContext(sctx, http.MethodGet, unitURL, nil)
	if err != nil {
		return nil, nil, err
	}
	attachTPAuthHeaders(uReq, creds.APIKey, accessTok)

	uResp, err := s.externalHTTP.Do(uReq)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch trustpilot business unit: %w", err)
	}
	uRaw, _ := io.ReadAll(io.LimitReader(uResp.Body, 256<<10))
	uResp.Body.Close()
	if uResp.StatusCode < 200 || uResp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("trustpilot business-unit HTTP %d: %s", uResp.StatusCode, clipStr(scrubEmails(string(uRaw), 200), 200))
	}
	summary, err := parseTPBusinessUnitSummary(uRaw)
	if err != nil {
		return nil, nil, err
	}

	// 2. Fetch Business Unit Reviews (/v1/business-units/{id}/reviews)
	revURL := fmt.Sprintf("%s/v1/business-units/%s/reviews?perPage=50", apiBase, buID)
	if err := pfnet.ValidateExternalURL(revURL); err != nil {
		return nil, nil, err
	}
	rReq, err := http.NewRequestWithContext(sctx, http.MethodGet, revURL, nil)
	if err != nil {
		return nil, nil, err
	}
	attachTPAuthHeaders(rReq, creds.APIKey, accessTok)

	rResp, err := s.externalHTTP.Do(rReq)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch trustpilot reviews: %w", err)
	}
	rRaw, _ := io.ReadAll(io.LimitReader(rResp.Body, 2<<20))
	rResp.Body.Close()
	if rResp.StatusCode < 200 || rResp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("trustpilot reviews HTTP %d: %s", rResp.StatusCode, clipStr(scrubEmails(string(rRaw), 200), 200))
	}
	reviews, err := parseTPReviewsList(rRaw, unit.DefaultLocale)
	if err != nil {
		return nil, nil, err
	}

	// 3. Optional enrichment from /v1/private/business-units/{id}/reviews when accessToken is available
	// and public reviews response omitted referenceId (gracefully ignores 404/non-200 on mocks or public keys).
	hasRef := false
	for _, rv := range reviews {
		if rv.ReferenceID != "" {
			hasRef = true
			break
		}
	}
	if accessTok != "" && !hasRef {
		privURL := fmt.Sprintf("%s/v1/private/business-units/%s/reviews?perPage=50", apiBase, buID)
		if pfnet.ValidateExternalURL(privURL) == nil {
			if pReq, pErr := http.NewRequestWithContext(sctx, http.MethodGet, privURL, nil); pErr == nil {
				attachTPAuthHeaders(pReq, creds.APIKey, accessTok)
				if pResp, dErr := s.externalHTTP.Do(pReq); dErr == nil {
					pRaw, _ := io.ReadAll(io.LimitReader(pResp.Body, 2<<20))
					pResp.Body.Close()
					if pResp.StatusCode >= 200 && pResp.StatusCode < 300 {
						if privList, lErr := parseTPReviewsList(pRaw, unit.DefaultLocale); lErr == nil && len(privList) > 0 {
							reviews = mergeParsedReviews(reviews, privList)
						}
					}
				}
			}
		}
	}

	return summary, reviews, nil
}

func mergeParsedReviews(base, extra []tpParsedReview) []tpParsedReview {
	byID := make(map[string]int, len(base)+len(extra))
	out := make([]tpParsedReview, 0, len(base)+len(extra))
	for _, r := range base {
		byID[r.ExternalReviewID] = len(out)
		out = append(out, r)
	}
	for _, r := range extra {
		if idx, ok := byID[r.ExternalReviewID]; ok {
			if out[idx].ReferenceID == "" && r.ReferenceID != "" {
				out[idx].ReferenceID = r.ReferenceID
			}
			if r.IsVerified {
				out[idx].IsVerified = true
			}
		} else {
			byID[r.ExternalReviewID] = len(out)
			out = append(out, r)
		}
	}
	return out
}

func parseTPBusinessUnitSummary(raw []byte) (*tpParsedSummary, error) {
	var doc struct {
		Score struct {
			TrustScore *float64 `json:"trustScore"`
			Stars      *int     `json:"stars"`
		} `json:"score"`
		TrustScore      *float64 `json:"trustScore"`
		TrustScoreSnake *float64 `json:"trust_score"`
		Stars           *int     `json:"stars"`
		NumberOfReviews struct {
			Total      *int64 `json:"total"`
			OneStar    *int64 `json:"oneStar"`
			TwoStars   *int64 `json:"twoStars"`
			ThreeStars *int64 `json:"threeStars"`
			FourStars  *int64 `json:"fourStars"`
			FiveStars  *int64 `json:"fiveStars"`
		} `json:"numberOfReviews"`
		TotalReviews      *int64           `json:"totalReviews"`
		TotalReviewsSnake *int64           `json:"total_reviews"`
		Distribution      map[string]int64 `json:"distribution"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode trustpilot business-unit JSON: %w", err)
	}

	var score float64
	switch {
	case doc.Score.TrustScore != nil:
		score = *doc.Score.TrustScore
	case doc.TrustScore != nil:
		score = *doc.TrustScore
	case doc.TrustScoreSnake != nil:
		score = *doc.TrustScoreSnake
	}
	score = roundScore1(score)

	stars := 0
	switch {
	case doc.Score.Stars != nil:
		stars = *doc.Score.Stars
	case doc.Stars != nil:
		stars = *doc.Stars
	default:
		stars = starsFromTrustScore(score)
	}
	if stars < 0 {
		stars = 0
	} else if stars > 5 {
		stars = 5
	}

	var total int64
	switch {
	case doc.NumberOfReviews.Total != nil:
		total = *doc.NumberOfReviews.Total
	case doc.TotalReviews != nil:
		total = *doc.TotalReviews
	case doc.TotalReviewsSnake != nil:
		total = *doc.TotalReviewsSnake
	}
	if total < 0 {
		total = 0
	}

	out := &tpParsedSummary{
		TrustScore:   score,
		Stars:        stars,
		TotalReviews: total,
	}
	if doc.NumberOfReviews.OneStar != nil || doc.NumberOfReviews.FiveStars != nil {
		out.HasDistribution = true
		if doc.NumberOfReviews.OneStar != nil && *doc.NumberOfReviews.OneStar > 0 {
			out.Dist1 = *doc.NumberOfReviews.OneStar
		}
		if doc.NumberOfReviews.TwoStars != nil && *doc.NumberOfReviews.TwoStars > 0 {
			out.Dist2 = *doc.NumberOfReviews.TwoStars
		}
		if doc.NumberOfReviews.ThreeStars != nil && *doc.NumberOfReviews.ThreeStars > 0 {
			out.Dist3 = *doc.NumberOfReviews.ThreeStars
		}
		if doc.NumberOfReviews.FourStars != nil && *doc.NumberOfReviews.FourStars > 0 {
			out.Dist4 = *doc.NumberOfReviews.FourStars
		}
		if doc.NumberOfReviews.FiveStars != nil && *doc.NumberOfReviews.FiveStars > 0 {
			out.Dist5 = *doc.NumberOfReviews.FiveStars
		}
	} else if len(doc.Distribution) > 0 {
		out.HasDistribution = true
		out.Dist1 = max(0, doc.Distribution["1"])
		out.Dist2 = max(0, doc.Distribution["2"])
		out.Dist3 = max(0, doc.Distribution["3"])
		out.Dist4 = max(0, doc.Distribution["4"])
		out.Dist5 = max(0, doc.Distribution["5"])
	}
	if out.TotalReviews == 0 && out.HasDistribution {
		out.TotalReviews = out.Dist1 + out.Dist2 + out.Dist3 + out.Dist4 + out.Dist5
	}
	return out, nil
}

type rawTPReviewWire struct {
	ID            string `json:"id"`
	ReviewID      string `json:"reviewId"`
	ExtReviewID   string `json:"external_review_id"`
	Stars         int    `json:"stars"`
	Rating        int    `json:"rating"`
	Title         string `json:"title"`
	Text          string `json:"text"`
	Content       string `json:"content"`
	Language      string `json:"language"`
	Locale        string `json:"locale"`
	ReferenceID   string `json:"referenceId"`
	ReferenceAlt  string `json:"reference_id"`
	OrderNo       string `json:"order_no"`
	IsVerified    *bool  `json:"isVerified"`
	IsVerifiedAlt *bool  `json:"is_verified"`
	Verification  struct {
		IsVerified         bool   `json:"isVerified"`
		VerificationSource string `json:"verificationSource"`
	} `json:"verification"`
	Consumer struct {
		DisplayName string `json:"displayName"`
		Name        string `json:"name"`
	} `json:"consumer"`
	AuthorName    string `json:"authorName"`
	AuthorNameAlt string `json:"author_name"`
	CreatedAt     string `json:"createdAt"`
	CreatedAtAlt  string `json:"created_at"`
}

func convertRawTPReview(w rawTPReviewWire, defaultLocale string) (tpParsedReview, bool) {
	extID := strings.TrimSpace(w.ID)
	if extID == "" {
		extID = strings.TrimSpace(w.ReviewID)
	}
	if extID == "" {
		extID = strings.TrimSpace(w.ExtReviewID)
	}
	if extID == "" {
		return tpParsedReview{}, false
	}

	stars := w.Stars
	if stars <= 0 {
		stars = w.Rating
	}
	if stars <= 0 {
		stars = 5
	}
	stars = clampStars(stars)

	content := strings.TrimSpace(w.Text)
	if content == "" {
		content = strings.TrimSpace(w.Content)
	}

	author := strings.TrimSpace(w.Consumer.DisplayName)
	if author == "" {
		author = strings.TrimSpace(w.Consumer.Name)
	}
	if author == "" {
		author = strings.TrimSpace(w.AuthorName)
	}
	if author == "" {
		author = strings.TrimSpace(w.AuthorNameAlt)
	}
	if author == "" {
		author = "Verified Customer"
	}

	loc := strings.TrimSpace(w.Language)
	if loc == "" {
		loc = strings.TrimSpace(w.Locale)
	}
	loc = normalizeLocale(loc, defaultLocale)

	refID := strings.TrimSpace(w.ReferenceID)
	if refID == "" {
		refID = strings.TrimSpace(w.ReferenceAlt)
	}
	if refID == "" {
		refID = strings.TrimSpace(w.OrderNo)
	}

	verified := w.Verification.IsVerified || strings.EqualFold(w.Verification.VerificationSource, "invitation")
	if w.IsVerified != nil && *w.IsVerified {
		verified = true
	}
	if w.IsVerifiedAlt != nil && *w.IsVerifiedAlt {
		verified = true
	}

	reviewedAt := time.Now().UTC()
	tsRaw := strings.TrimSpace(w.CreatedAt)
	if tsRaw == "" {
		tsRaw = strings.TrimSpace(w.CreatedAtAlt)
	}
	if tsRaw != "" {
		if t, err := time.Parse(time.RFC3339, tsRaw); err == nil {
			reviewedAt = t.UTC()
		} else if t2, err2 := time.Parse("2006-01-02T15:04:05", tsRaw); err2 == nil {
			reviewedAt = t2.UTC()
		}
	}

	return tpParsedReview{
		ExternalReviewID: clipStr(extID, 128),
		Stars:            stars,
		Title:            scrubEmails(w.Title, 240),
		Content:          scrubEmails(content, 4000),
		AuthorName:       scrubEmails(author, 100),
		Locale:           loc,
		ReferenceID:      clipStr(refID, 120),
		IsVerified:       verified,
		ReviewedAt:       reviewedAt,
	}, true
}

func parseTPReviewsList(raw []byte, defaultLocale string) ([]tpParsedReview, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []tpParsedReview{}, nil
	}
	var wires []rawTPReviewWire
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &wires); err != nil {
			return nil, fmt.Errorf("decode trustpilot reviews array: %w", err)
		}
	} else {
		var env struct {
			Reviews []rawTPReviewWire `json:"reviews"`
			Items   []rawTPReviewWire `json:"items"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("decode trustpilot reviews envelope: %w", err)
		}
		if len(env.Reviews) > 0 {
			wires = env.Reviews
		} else {
			wires = env.Items
		}
	}
	out := make([]tpParsedReview, 0, len(wires))
	for _, w := range wires {
		if rv, ok := convertRawTPReview(w, defaultLocale); ok {
			out = append(out, rv)
		}
	}
	return out, nil
}

// parseWebhookReviews parses Trustpilot official webhook envelopes ({"events":[{"eventName":"...","eventData":{...}}]}),
// single-event wrappers ({"eventData":{...}} / {"review":{...}} / {"data":{...}}), and flat review payloads.
func parseWebhookReviews(raw []byte, defaultLocale string) ([]tpParsedReview, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty webhook payload")
	}

	var batch struct {
		Events []struct {
			EventName string          `json:"eventName"`
			Event     string          `json:"event"`
			EventData json.RawMessage `json:"eventData"`
			Review    json.RawMessage `json:"review"`
			Data      json.RawMessage `json:"data"`
		} `json:"events"`
		EventName string          `json:"eventName"`
		Event     string          `json:"event"`
		EventData json.RawMessage `json:"eventData"`
		Review    json.RawMessage `json:"review"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &batch); err != nil {
		return nil, fmt.Errorf("invalid webhook JSON: %w", err)
	}

	var rawItems []json.RawMessage
	if len(batch.Events) > 0 {
		for _, ev := range batch.Events {
			evName := strings.ToLower(strings.TrimSpace(ev.EventName))
			if evName == "" {
				evName = strings.ToLower(strings.TrimSpace(ev.Event))
			}
			if strings.Contains(evName, "deleted") {
				continue
			}
			switch {
			case len(ev.EventData) > 0 && string(ev.EventData) != "null":
				rawItems = append(rawItems, ev.EventData)
			case len(ev.Review) > 0 && string(ev.Review) != "null":
				rawItems = append(rawItems, ev.Review)
			case len(ev.Data) > 0 && string(ev.Data) != "null":
				rawItems = append(rawItems, ev.Data)
			}
		}
	} else {
		switch {
		case len(batch.EventData) > 0 && string(batch.EventData) != "null":
			rawItems = append(rawItems, batch.EventData)
		case len(batch.Review) > 0 && string(batch.Review) != "null":
			rawItems = append(rawItems, batch.Review)
		case len(batch.Data) > 0 && string(batch.Data) != "null":
			rawItems = append(rawItems, batch.Data)
		default:
			rawItems = append(rawItems, trimmed)
		}
	}

	out := make([]tpParsedReview, 0, len(rawItems))
	for _, itemBytes := range rawItems {
		var w rawTPReviewWire
		if err := json.Unmarshal(itemBytes, &w); err != nil {
			continue
		}
		if rv, ok := convertRawTPReview(w, defaultLocale); ok {
			out = append(out, rv)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no valid review entries found in webhook payload")
	}
	return out, nil
}
