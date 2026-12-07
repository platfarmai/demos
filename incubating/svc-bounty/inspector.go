package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfnet"
)

const (
	maxInspectBodyBytes = 1 << 20 // 1 MiB max public metadata read
	inspectorUserAgent  = "PlatFarm-BountyInspector/0.1 (+compliant-public-metadata)"
)

var (
	reScriptJSONLD = regexp.MustCompile(`(?is)<script[^>]+type\s*=\s*["']application/ld\+json["'][^>]*>(.*?)</script>`)
	reTitleTag     = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reMetaTag      = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	reLinkTag      = regexp.MustCompile(`(?is)<link\s+[^>]*>`)
	reAttrPair     = regexp.MustCompile(`(?i)([a-zA-Z0-9_:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>"']+))`)
	reHTMLTags     = regexp.MustCompile(`(?is)<[^>]+>`)
)

// InspectResult summarizes a strictly compliant public metadata inspection run.
type InspectResult struct {
	VideoTitle       string `json:"video_title"`
	VideoDescription string `json:"video_description"`
	AuthorHandle     string `json:"author_handle"`
	ViewsCount       int64  `json:"views_count"`
	LikesCount       int64  `json:"likes_count"`
	SharesCount      int64  `json:"shares_count"`
	HasViewMetric    bool   `json:"has_view_metric"`
	HasLikeMetric    bool   `json:"has_like_metric"`
	HasShareMetric   bool   `json:"has_share_metric"`
	TagVerified      bool   `json:"tag_verified"`
	MetricsSource    string `json:"metrics_source"` // "auto_probe" | "scout" | "pending"
	HaltedChallenge  bool   `json:"halted_challenge"`
	Note             string `json:"note"`
}

// isAntiBotOrLoginWall detects HTTP challenge codes, Cloudflare Turnstile, CAPTCHA gates,
// or login walls. MANDATORY COMPLIANCE: When detected, automated inspection stops immediately
// without attempting any bypass, retry, headless workaround, or alternate URL.
func isAntiBotOrLoginWall(resp *http.Response, body []byte) (bool, string) {
	if resp == nil {
		return true, "no HTTP response"
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return true, fmt.Sprintf("remote returned HTTP %d; awaiting manual or API verification", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return true, fmt.Sprintf("remote returned HTTP %d; awaiting manual or API verification", resp.StatusCode)
	}
	if strings.TrimSpace(resp.Header.Get("Cf-Mitigated")) != "" {
		return true, "remote presented Cloudflare challenge header; awaiting manual or API verification"
	}
	if resp.Request != nil && resp.Request.URL != nil {
		p := strings.ToLower(resp.Request.URL.Path)
		if p == "/login" || strings.HasPrefix(p, "/accounts/login") || strings.HasPrefix(p, "/i/flow/login") {
			return true, "remote redirected to login wall; awaiting manual or API verification"
		}
	}

	lower := strings.ToLower(string(body))
	challengeMarkers := []string{
		"challenges.cloudflare.com/turnstile",
		"cf-turnstile",
		"_cf_chl_opt",
		"cf-chl-bypass",
		"<title>just a moment...</title>",
		"verify you are human",
		"are you a robot",
		"g-recaptcha",
		"hcaptcha.com/1/api.js",
		"captcha-delivery.com",
		"arkoselabs.com",
	}
	for _, marker := range challengeMarkers {
		if strings.Contains(lower, marker) {
			return true, "remote presented anti-bot challenge; halted immediately — awaiting manual or API verification"
		}
	}
	return false, ""
}

// inspectSubmissionMetadata performs an SSRF-safe, strictly compliant public metadata inspection
// (JSON-LD interactionStatistic, OpenGraph meta tags, public oEmbed link, and optional svc-scout fallback).
func (s *server) inspectSubmissionMetadata(ctx context.Context, camp *BountyCampaign, sub *BountySubmission) InspectResult {
	res := InspectResult{
		MetricsSource: "pending",
		Note:          "awaiting manual or API verification",
	}
	if err := pfnet.ValidateExternalURL(sub.VideoURL); err != nil {
		res.HaltedChallenge = true
		res.Note = "blocked external URL: " + err.Error()
		return res
	}

	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, sub.VideoURL, nil)
	if err != nil {
		res.Note = "build request failed; awaiting manual or API verification"
		return res
	}
	req.Header.Set("User-Agent", inspectorUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json;q=0.9")
	req.Header.Set("Accept-Language", "en-US,en;q=0.8,zh-CN;q=0.7")

	var extraKeywords []string
	resp, err := s.externalHTTP.Do(req)
	if err == nil && resp != nil {
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxInspectBodyBytes))
		resp.Body.Close()

		if halted, reason := isAntiBotOrLoginWall(resp, rawBody); halted {
			// MANDATORY COMPLIANCE: Stop immediately on 401/403/429 or any anti-bot/CAPTCHA gate!
			// Do NOT call svc-scout or any alternate URL when a challenge or access block is encountered.
			res.HaltedChallenge = true
			res.MetricsSource = "pending"
			res.Note = reason
			return res
		}

		var oembedURL string
		parsePublicHTMLMetadata(rawBody, sub.VideoURL, &res, &extraKeywords, &oembedURL)

		// Optional public oEmbed discovery if title or author is still empty and link is advertised
		if (res.VideoTitle == "" || res.AuthorHandle == "") && oembedURL != "" {
			if pfnet.ValidateExternalURL(oembedURL) == nil {
				s.fetchPublicOEmbed(probeCtx, oembedURL, &res)
			}
		}
	} else {
		res.Note = "public HTTP fetch unreachable; awaiting manual or API verification"
	}

	// Optional loose-coupled fallback to svc-scout (/api/scout/extract) ONLY when no anti-bot wall was encountered
	// and public HTML lacked title/description metadata.
	if !res.HaltedChallenge && res.VideoTitle == "" && res.VideoDescription == "" && s.pfc != nil {
		scoutCtx, sCancel := context.WithTimeout(ctx, 3500*time.Millisecond)
		defer sCancel()
		if s.pfc.IsCapabilityAvailable(scoutCtx, "/api/scout") {
			var scoutResp struct {
				Status      string `json:"status"`
				Title       string `json:"title"`
				Author      string `json:"author"`
				Description string `json:"description"`
				Summary     string `json:"summary"`
				Markdown    string `json:"markdown"`
			}
			sErr := s.pfc.DoJSON(scoutCtx, http.MethodPost, "/api/scout/extract", map[string]any{
				"url":           sub.VideoURL,
				"renderMode":    "http",
				"respectRobots": true,
			}, &scoutResp)
			if sErr == nil && scoutResp.Status == "ok" {
				if res.VideoTitle == "" {
					res.VideoTitle = strings.TrimSpace(scoutResp.Title)
				}
				if res.AuthorHandle == "" {
					res.AuthorHandle = strings.TrimSpace(scoutResp.Author)
				}
				descParts := []string{strings.TrimSpace(scoutResp.Description), strings.TrimSpace(scoutResp.Summary), clipRunes(strings.TrimSpace(scoutResp.Markdown), 1000)}
				res.VideoDescription = strings.TrimSpace(strings.Join(filterNonEmpty(descParts), "\n"))
				if res.VideoTitle != "" || res.VideoDescription != "" {
					res.MetricsSource = "scout"
				}
			}
		}
	}

	// Evaluate anti-spoof ownership claim_tag and campaign required_keyword
	haystack := strings.ToLower(strings.Join([]string{
		res.VideoTitle,
		res.VideoDescription,
		res.AuthorHandle,
		strings.Join(extraKeywords, " "),
	}, "\n"))

	claimOK := true
	if camp != nil && camp.RequireClaimTag {
		claimOK = sub.ClaimTag != "" && strings.Contains(haystack, strings.ToLower(strings.TrimSpace(sub.ClaimTag)))
	}
	kwOK := true
	if camp != nil && strings.TrimSpace(camp.RequiredKeyword) != "" {
		kwOK = strings.Contains(haystack, strings.ToLower(strings.TrimSpace(camp.RequiredKeyword)))
	}
	res.TagVerified = claimOK && kwOK

	// Classify metrics_source:
	// Only mark "auto_probe" (or "scout") as fully verified metrics if public like & share metrics
	// (or all required non-zero tier metrics) were present; if share counts are omitted by the platform,
	// record metrics_source = "pending" and note = "awaiting manual or API verification".
	if res.HasLikeMetric && res.HasShareMetric {
		if res.MetricsSource != "scout" {
			res.MetricsSource = "auto_probe"
		}
		if res.TagVerified {
			res.Note = "public metadata, ownership tag, and interaction metrics verified"
		} else {
			res.Note = "public metrics extracted, but required claim_tag or keyword was not found in title/description"
		}
	} else {
		res.MetricsSource = "pending"
		if !res.HasShareMetric && res.HasLikeMetric {
			res.Note = "public share count omitted by platform; awaiting manual or API verification"
		} else {
			res.Note = "awaiting manual or API verification"
		}
	}

	return res
}

func (s *server) fetchPublicOEmbed(ctx context.Context, oembedURL string, res *InspectResult) {
	oCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(oCtx, http.MethodGet, oembedURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", inspectorUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := s.externalHTTP.Do(req)
	if err != nil || resp == nil {
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	resp.Body.Close()
	if halted, _ := isAntiBotOrLoginWall(resp, raw); halted {
		return
	}
	var payload struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
	}
	if json.Unmarshal(raw, &payload) == nil {
		if res.VideoTitle == "" && strings.TrimSpace(payload.Title) != "" {
			res.VideoTitle = strings.TrimSpace(payload.Title)
		}
		if res.AuthorHandle == "" && strings.TrimSpace(payload.AuthorName) != "" {
			res.AuthorHandle = strings.TrimSpace(payload.AuthorName)
		}
	}
}

func parsePublicHTMLMetadata(rawHTML []byte, baseURL string, res *InspectResult, extraKeywords *[]string, oembedOut *string) {
	text := string(rawHTML)

	// 1. Parse JSON-LD (<script type="application/ld+json">) blocks first (richest schema.org VideoObject / SocialMediaPosting data)
	matches := reScriptJSONLD.FindAllStringSubmatch(text, 8)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		rawBlock := strings.TrimSpace(m[1])
		if rawBlock == "" {
			continue
		}
		var node any
		dec := json.NewDecoder(bytes.NewReader([]byte(rawBlock)))
		dec.UseNumber()
		if err := dec.Decode(&node); err != nil {
			// Try unescaping HTML entities if script contents were entity-encoded
			dec2 := json.NewDecoder(strings.NewReader(html.UnescapeString(rawBlock)))
			dec2.UseNumber()
			if err2 := dec2.Decode(&node); err2 != nil {
				continue
			}
		}
		extractFromJSONLDNode(node, res, extraKeywords)
	}

	// 2. Parse OpenGraph / Twitter / standard <meta> tags
	metaTags := reMetaTag.FindAllString(text, 120)
	for _, tag := range metaTags {
		attrs := parseTagAttributes(tag)
		key := strings.ToLower(strings.TrimSpace(attrs["property"]))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(attrs["name"]))
		}
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(attrs["itemprop"]))
		}
		content := strings.TrimSpace(html.UnescapeString(attrs["content"]))
		if key == "" || content == "" {
			continue
		}
		switch key {
		case "og:title", "twitter:title", "name", "headline":
			if res.VideoTitle == "" {
				res.VideoTitle = content
			}
		case "og:description", "twitter:description", "description":
			if res.VideoDescription == "" {
				res.VideoDescription = content
			} else if !strings.Contains(res.VideoDescription, content) && len(res.VideoDescription) < 2000 {
				res.VideoDescription += "\n" + content
			}
		case "author", "twitter:creator", "og:video:actor":
			if res.AuthorHandle == "" {
				res.AuthorHandle = content
			}
		case "og:video:tag", "keywords":
			*extraKeywords = append(*extraKeywords, content)
		case "interactioncount":
			applySchemaInteractionString(content, res)
		}
	}

	// 3. Fallback <title>
	if res.VideoTitle == "" {
		if tm := reTitleTag.FindStringSubmatch(text); len(tm) >= 2 {
			cleanT := strings.TrimSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(tm[1], "")))
			if cleanT != "" {
				res.VideoTitle = cleanT
			}
		}
	}

	// 4. Discover <link rel="alternate" type="application/json+oembed" href="...">
	if oembedOut != nil {
		baseU, _ := url.Parse(baseURL)
		for _, ltag := range reLinkTag.FindAllString(text, 40) {
			attrs := parseTagAttributes(ltag)
			typ := strings.ToLower(strings.TrimSpace(attrs["type"]))
			href := strings.TrimSpace(html.UnescapeString(attrs["href"]))
			if typ == "application/json+oembed" && href != "" {
				if u, err := url.Parse(href); err == nil {
					if baseU != nil {
						u = baseU.ResolveReference(u)
					}
					*oembedOut = u.String()
					break
				}
			}
		}
	}

	res.VideoTitle = clipRunes(res.VideoTitle, 300)
	res.VideoDescription = clipRunes(res.VideoDescription, 2000)
	res.AuthorHandle = clipRunes(res.AuthorHandle, 120)
}

func extractFromJSONLDNode(node any, res *InspectResult, extraKeywords *[]string) {
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			extractFromJSONLDNode(item, res, extraKeywords)
		}
	case map[string]any:
		if graph, ok := v["@graph"]; ok {
			extractFromJSONLDNode(graph, res, extraKeywords)
		}
		if res.VideoTitle == "" {
			if s := jsonString(v["name"]); s != "" {
				res.VideoTitle = s
			} else if s := jsonString(v["headline"]); s != "" {
				res.VideoTitle = s
			}
		}
		for _, descKey := range []string{"description", "articleBody", "text"} {
			if s := jsonString(v[descKey]); s != "" {
				if res.VideoDescription == "" {
					res.VideoDescription = s
				} else if !strings.Contains(res.VideoDescription, s) && len(res.VideoDescription) < 2000 {
					res.VideoDescription += "\n" + s
				}
			}
		}
		if res.AuthorHandle == "" {
			if a := extractAuthorName(v["author"]); a != "" {
				res.AuthorHandle = a
			} else if a := extractAuthorName(v["creator"]); a != "" {
				res.AuthorHandle = a
			}
		}
		if kw := jsonString(v["keywords"]); kw != "" {
			*extraKeywords = append(*extraKeywords, kw)
		} else if kwArr, ok := v["keywords"].([]any); ok {
			for _, elem := range kwArr {
				if s := jsonString(elem); s != "" {
					*extraKeywords = append(*extraKeywords, s)
				}
			}
		}
		if stats, ok := v["interactionStatistic"]; ok {
			extractInteractionStatistics(stats, res)
		}
		if ic := jsonString(v["interactionCount"]); ic != "" {
			applySchemaInteractionString(ic, res)
		}
		// Inspect nested mainEntity / video / sharedContent objects
		for _, subKey := range []string{"mainEntity", "video", "subjectOf"} {
			if child, ok := v[subKey]; ok {
				extractFromJSONLDNode(child, res, extraKeywords)
			}
		}
	}
}

func extractAuthorName(raw any) string {
	switch a := raw.(type) {
	case string:
		return strings.TrimSpace(a)
	case []any:
		for _, item := range a {
			if s := extractAuthorName(item); s != "" {
				return s
			}
		}
	case map[string]any:
		if alt := jsonString(a["alternateName"]); alt != "" {
			return alt
		}
		if n := jsonString(a["name"]); n != "" {
			return n
		}
	}
	return ""
}

func extractInteractionStatistics(node any, res *InspectResult) {
	switch v := node.(type) {
	case []any:
		for _, elem := range v {
			extractInteractionStatistics(elem, res)
		}
	case map[string]any:
		rawType := extractInteractionType(v["interactionType"])
		if rawType == "" {
			rawType = jsonString(v["name"])
		}
		count, ok := parseJSONInt64(v["userInteractionCount"])
		if !ok {
			return
		}
		classifyInteractionMetric(rawType, count, res)
	}
}

func extractInteractionType(raw any) string {
	switch t := raw.(type) {
	case string:
		return t
	case map[string]any:
		if s := jsonString(t["@type"]); s != "" {
			return s
		}
		if s := jsonString(t["@id"]); s != "" {
			return s
		}
		if s := jsonString(t["name"]); s != "" {
			return s
		}
	}
	return ""
}

func applySchemaInteractionString(s string, res *InspectResult) {
	// Legacy schema.org format e.g. "UserPlays:12500" or "UserLikes:320"
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return
	}
	cnt, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(parts[1]), ",", ""), 10, 64)
	if err != nil || cnt < 0 {
		return
	}
	classifyInteractionMetric(parts[0], cnt, res)
}

func classifyInteractionMetric(rawType string, count int64, res *InspectResult) {
	if count < 0 {
		return
	}
	lt := strings.ToLower(strings.TrimSpace(rawType))
	switch {
	case strings.Contains(lt, "watchaction") || strings.Contains(lt, "viewaction") || strings.Contains(lt, "userplays") || strings.Contains(lt, "userviews"):
		res.HasViewMetric = true
		if count > res.ViewsCount {
			res.ViewsCount = count
		}
	case strings.Contains(lt, "likeaction") || strings.Contains(lt, "agreeaction") || strings.Contains(lt, "favoriteaction") || strings.Contains(lt, "userlikes"):
		res.HasLikeMetric = true
		if count > res.LikesCount {
			res.LikesCount = count
		}
	case strings.Contains(lt, "shareaction") || strings.Contains(lt, "retweetaction") || strings.Contains(lt, "repostaction") || strings.Contains(lt, "usershares"):
		res.HasShareMetric = true
		if count > res.SharesCount {
			res.SharesCount = count
		}
	}
}

func parseJSONInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
		if f, err := v.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case string:
		clean := strings.ReplaceAll(strings.TrimSpace(v), ",", "")
		if n, err := strconv.ParseInt(clean, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func jsonString(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(html.UnescapeString(v))
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func parseTagAttributes(tag string) map[string]string {
	out := make(map[string]string, 4)
	matches := reAttrPair.FindAllStringSubmatch(tag, 16)
	for _, m := range matches {
		if len(m) < 5 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(m[1]))
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		out[k] = val
	}
	return out
}

func filterNonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func clipRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes])
}
