package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pfclient"
	"golang.org/x/net/html"
	"gorm.io/gorm"
)

const scoutUserAgent = "PlatFarmScout/0.1 (+https://platfarm.ai/scout; polite-reader)"

// ExtractRule defines an Octoparse-style declarative CSS selector + attribute + regex rule.
type ExtractRule struct {
	Field    string `json:"field"`
	Selector string `json:"selector"`
	Attr     string `json:"attr,omitempty"`
	Regex    string `json:"regex,omitempty"`
}

// ReadableDocument holds the cleaned Markdown, metadata, links, images, and structured fields.
type ReadableDocument struct {
	CanonicalURL    string            `json:"canonicalUrl"`
	Title           string            `json:"title"`
	Author          string            `json:"author"`
	PublishedAt     string            `json:"publishedAt"`
	Description     string            `json:"description"`
	Summary         string            `json:"summary"`
	Markdown        string            `json:"markdown"`
	Images          []string          `json:"images"`
	Links           []string          `json:"links"`
	Extracted       map[string]any    `json:"extracted"`
	CapturedPackets []json.RawMessage `json:"capturedPackets,omitempty"`
	RenderLayer     string            `json:"renderLayer"`
	ETag            string            `json:"etag,omitempty"`
	LastModified    string            `json:"lastModified,omitempty"`
	NotModified     bool              `json:"notModified,omitempty"`
	ContentHash     string            `json:"contentHash"`
}

type FetchOptions struct {
	TargetURL         string
	TenantID          int
	RenderMode        string // "auto" | "http" | "browser"
	WaitSelector      string
	CaptureAPIPattern string
	ExtractRules      []ExtractRule
	RespectRobots     bool
	DailyLimit        int
	IfNoneMatch       string
	IfModifiedSince   string
}

type RawFetchResult struct {
	FinalURL     string
	StatusCode   int
	Headers      http.Header
	Body         []byte
	ETag         string
	LastModified string
	NotModified  bool
}

type BrowserRenderResponse struct {
	URL             string            `json:"url"`
	Status          int               `json:"status"`
	Headers         map[string]string `json:"headers"`
	HTML            string            `json:"html"`
	CapturedPackets []json.RawMessage `json:"capturedPackets"`
}

// ScoutEngine coordinates compliant L1/L2 fetching, Readability extraction, and source pipelines.
type ScoutEngine struct {
	db           *gorm.DB
	pfc          *pfclient.Client
	httpClient   *http.Client
	workerClient *http.Client
	robots       *RobotsChecker
	pacer        *HostPacer
}

func NewScoutEngine(db *gorm.DB, pfc *pfclient.Client) *ScoutEngine {
	safeClient := newSafeHTTPClient(15 * time.Second)
	return &ScoutEngine{
		db:           db,
		pfc:          pfc,
		httpClient:   safeClient,
		workerClient: &http.Client{Timeout: 25 * time.Second},
		robots:       NewRobotsChecker(safeClient, 15*time.Minute),
		pacer:        NewHostPacer(),
	}
}

func (e *ScoutEngine) browserWorkerURL() string {
	return strings.TrimRight(strings.TrimSpace(os.Getenv("SCOUT_BROWSER_URL")), "/")
}

func normalizeRenderMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "http":
		return "http"
	case "browser":
		return "browser"
	default:
		return "auto"
	}
}

func (e *ScoutEngine) emitChallengeBlocked(ctx context.Context, tenantID int, targetURL, reason string) {
	if e.pfc == nil {
		return
	}
	rtCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = e.pfc.RealtimePush(rtCtx, pfclient.RealtimePushRequest{
		TenantID: tenantID,
		Topic:    "scout",
		Event:    "scout.challenge_blocked",
		Data: map[string]any{
			"url":    targetURL,
			"status": "blocked_by_challenge",
			"code":   "human_or_official_feed_required",
			"reason": reason,
			"advice": "请改用目标站点官方 RSS / Sitemap / OpenAPI 数据源或人工授权访问，svc-scout 绝不绕过验证码与反爬挑战。",
		},
	})
}

// FetchRawPolite executes a compliant L1 HTTP GET (SSRF guard + robots.txt + host pace + daily quota + challenge stop).
func (e *ScoutEngine) FetchRawPolite(ctx context.Context, opts FetchOptions) (*RawFetchResult, error) {
	u, err := ValidateTargetURL(ctx, opts.TargetURL)
	if err != nil {
		return nil, err
	}
	if opts.RespectRobots {
		if rErr := e.robots.CheckAllowed(ctx, u); rErr != nil {
			return nil, rErr
		}
	}
	if pErr := e.pacer.Wait(ctx, u.Host); pErr != nil {
		return nil, pErr
	}
	if _, qErr := ConsumeHostQuota(ctx, e.db, opts.TenantID, u.Hostname(), opts.DailyLimit); qErr != nil {
		return nil, qErr
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", scoutUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,application/atom+xml,application/rss+xml,application/json;q=0.8,*/*;q=0.7")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	if etag := strings.TrimSpace(opts.IfNoneMatch); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lm := strings.TrimSpace(opts.IfModifiedSince); lm != "" {
		req.Header.Set("If-Modified-Since", lm)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s failed: %w", u.String(), err)
	}
	defer resp.Body.Close()

	finalURL := u.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	lastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))

	if resp.StatusCode == http.StatusNotModified {
		if etag == "" {
			etag = opts.IfNoneMatch
		}
		if lastMod == "" {
			lastMod = opts.IfModifiedSince
		}
		return &RawFetchResult{
			FinalURL:     finalURL,
			StatusCode:   http.StatusNotModified,
			Headers:      resp.Header,
			ETag:         etag,
			LastModified: lastMod,
			NotModified:  true,
		}, nil
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read response %s: %w", finalURL, err)
	}

	// Strict Stop-and-Report on Challenge Gate (ZERO retries, ZERO bypass attempts)
	if blocked, reason := detectChallengeGate(resp.StatusCode, resp.Header, string(rawBody)); blocked {
		e.emitChallengeBlocked(ctx, opts.TenantID, finalURL, reason)
		return nil, newChallengeBlockError(finalURL, reason)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream HTTP %d from %s", resp.StatusCode, finalURL)
	}

	return &RawFetchResult{
		FinalURL:     finalURL,
		StatusCode:   resp.StatusCode,
		Headers:      resp.Header,
		Body:         rawBody,
		ETag:         etag,
		LastModified: lastMod,
	}, nil
}

// FetchAndExtract performs dual-layer (L1 HTTP + optional L2 Browser Worker) compliant extraction.
func (e *ScoutEngine) FetchAndExtract(ctx context.Context, opts FetchOptions) (*ReadableDocument, error) {
	mode := normalizeRenderMode(opts.RenderMode)
	workerBase := e.browserWorkerURL()

	// Explicit L2 Browser mode when SCOUT_BROWSER_URL is configured (gracefully falls back to L1 when empty)
	if mode == "browser" && workerBase != "" {
		u, err := ValidateTargetURL(ctx, opts.TargetURL)
		if err != nil {
			return nil, err
		}
		if opts.RespectRobots {
			if rErr := e.robots.CheckAllowed(ctx, u); rErr != nil {
				return nil, rErr
			}
		}
		if pErr := e.pacer.Wait(ctx, u.Host); pErr != nil {
			return nil, pErr
		}
		if _, qErr := ConsumeHostQuota(ctx, e.db, opts.TenantID, u.Hostname(), opts.DailyLimit); qErr != nil {
			return nil, qErr
		}
		return e.renderAndExtractViaWorker(ctx, workerBase, u.String(), opts)
	}

	// L1 Fast HTTP Mode
	raw, err := e.FetchRawPolite(ctx, opts)
	if err != nil {
		return nil, err
	}
	if raw.NotModified {
		return &ReadableDocument{
			CanonicalURL: canonicalizeURLString(raw.FinalURL),
			RenderLayer:  "http",
			ETag:         raw.ETag,
			LastModified: raw.LastModified,
			NotModified:  true,
			Extracted:    map[string]any{},
			Images:       []string{},
			Links:        []string{},
		}, nil
	}

	htmlStr := string(raw.Body)
	doc := ExtractReadable(raw.FinalURL, htmlStr)
	doc.Extracted = ApplyExtractRulesFromHTML(htmlStr, opts.ExtractRules)
	doc.RenderLayer = "http"
	doc.ETag = raw.ETag
	doc.LastModified = raw.LastModified

	// Auto L2 escalation when L1 body is an unrendered SPA shell (< 80 runes with #app / #root) and SCOUT_BROWSER_URL is set
	if mode == "auto" && workerBase != "" && isSPAShell(htmlStr, doc.Markdown) {
		bwDoc, bwErr := e.renderAndExtractViaWorker(ctx, workerBase, raw.FinalURL, opts)
		if bwErr != nil {
			// Propagate compliance blocks immediately without fallback/retry; degrade gracefully only on worker transport error
			var cbe *ComplianceBlockError
			if ok := isComplianceBlock(bwErr, &cbe); ok {
				return nil, bwErr
			}
		} else if bwDoc != nil {
			bwDoc.ETag = raw.ETag
			bwDoc.LastModified = raw.LastModified
			return bwDoc, nil
		}
	}

	return doc, nil
}

func isComplianceBlock(err error, out **ComplianceBlockError) bool {
	if err == nil {
		return false
	}
	var cbe *ComplianceBlockError
	if errors.As(err, &cbe) {
		if out != nil {
			*out = cbe
		}
		return true
	}
	return false
}

func isSPAShell(rawHTML, extractedMarkdown string) bool {
	if utf8.RuneCountInString(strings.TrimSpace(extractedMarkdown)) >= 80 {
		return false
	}
	lower := strings.ToLower(rawHTML)
	spaMarkers := []string{
		`id="app"`,
		`id='app'`,
		`id=app`,
		`id="root"`,
		`id='root'`,
		`id=root`,
		`id="__next"`,
		`id="__nuxt"`,
	}
	for _, m := range spaMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

func (e *ScoutEngine) renderAndExtractViaWorker(ctx context.Context, workerBase, targetURL string, opts FetchOptions) (*ReadableDocument, error) {
	q := url.Values{}
	q.Set("url", targetURL)
	if ws := strings.TrimSpace(opts.WaitSelector); ws != "" {
		q.Set("selector", ws)
	}
	if capAPI := strings.TrimSpace(opts.CaptureAPIPattern); capAPI != "" {
		q.Set("captureApi", capAPI)
	}

	endpoint := workerBase + "/render?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/html;q=0.8")

	resp, err := e.workerClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("browser worker request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("browser worker HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var bw BrowserRenderResponse
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") || bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		if uErr := json.Unmarshal(raw, &bw); uErr != nil {
			return nil, fmt.Errorf("decode browser worker response: %w", uErr)
		}
	} else {
		bw.URL = targetURL
		bw.Status = resp.StatusCode
		bw.HTML = string(raw)
	}

	finalURL := strings.TrimSpace(bw.URL)
	if finalURL == "" {
		finalURL = targetURL
	}
	pageStatus := bw.Status
	if pageStatus == 0 {
		pageStatus = http.StatusOK
	}
	hdr := make(http.Header)
	for k, v := range bw.Headers {
		hdr.Set(k, v)
	}

	if blocked, reason := detectChallengeGate(pageStatus, hdr, bw.HTML); blocked {
		e.emitChallengeBlocked(ctx, opts.TenantID, finalURL, reason)
		return nil, newChallengeBlockError(finalURL, reason)
	}

	doc := ExtractReadable(finalURL, bw.HTML)
	doc.Extracted = ApplyExtractRulesFromHTML(bw.HTML, opts.ExtractRules)
	doc.CapturedPackets = bw.CapturedPackets
	if len(bw.CapturedPackets) > 0 {
		parsedPackets := make([]any, 0, len(bw.CapturedPackets))
		for _, pkt := range bw.CapturedPackets {
			var decoded any
			if json.Unmarshal(pkt, &decoded) == nil {
				parsedPackets = append(parsedPackets, decoded)
			} else {
				parsedPackets = append(parsedPackets, string(pkt))
			}
		}
		doc.Extracted["capturedPackets"] = parsedPackets
	}
	doc.RenderLayer = "browser"
	return doc, nil
}

// ── Readability Pruning & Clean Markdown Converter ──────────────────

var noiseTags = map[string]bool{
	"script":   true,
	"style":    true,
	"noscript": true,
	"svg":      true,
	"iframe":   true,
	"nav":      true,
	"footer":   true,
	"aside":    true,
	"form":     true,
	"canvas":   true,
	"template": true,
	"button":   true,
}

var noiseClassTokens = []string{
	"cookie-banner",
	"cookie-consent",
	"popup",
	"modal",
	"newsletter",
	"breadcrumb",
	"advertisement",
	"ad-slot",
	"social-share",
}

// ExtractReadable parses raw HTML, extracts metadata + same-origin links + resolved images,
// prunes noise tags, selects the primary content container, and renders Clean Markdown.
func ExtractReadable(baseURLStr, rawHTML string) *ReadableDocument {
	baseURL, _ := url.Parse(strings.TrimSpace(baseURLStr))
	doc := &ReadableDocument{
		CanonicalURL: canonicalizeURL(baseURL),
		Images:       []string{},
		Links:        []string{},
		Extracted:    map[string]any{},
		RenderLayer:  "http",
	}

	root, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil || root == nil {
		clean := strings.TrimSpace(rawHTML)
		doc.Markdown = clean
		doc.Summary = truncateRunes(clean, 180)
		doc.ContentHash = hashContent(clean)
		return doc
	}

	// 1. Metadata & Same-Origin Link Discovery (before stripping nav/layout containers)
	meta := collectPageMetadata(root, baseURL)
	if meta.canonicalURL != "" {
		doc.CanonicalURL = meta.canonicalURL
	}
	doc.Title = meta.title
	doc.Author = meta.author
	doc.PublishedAt = meta.publishedAt
	doc.Description = meta.description
	doc.Links = meta.sameOriginLinks

	// 2. Prune noisy DOM elements in-place on parsed tree
	pruneNoiseNodes(root)

	// 3. Pick best content container (<article>, <main>, or highest text-density block)
	bodyNode := findFirstElement(root, "body")
	if bodyNode == nil {
		bodyNode = root
	}
	contentRoot := selectMainContainer(bodyNode)

	// Fallback title from first <h1> if <title>/og:title was absent
	if doc.Title == "" {
		if h1 := findFirstElement(contentRoot, "h1"); h1 != nil {
			doc.Title = cleanInlineWhitespace(extractNodeText(h1))
		}
	}

	// 4. Collect resolved absolute images & render Clean Markdown
	seenImages := make(map[string]bool)
	collectImages(contentRoot, baseURL, seenImages, &doc.Images)
	if meta.ogImage != "" && !seenImages[meta.ogImage] {
		seenImages[meta.ogImage] = true
		doc.Images = append(doc.Images, meta.ogImage)
	}

	md := renderNodeToMarkdown(contentRoot, baseURL, seenImages, &doc.Images)
	doc.Markdown = normalizeMarkdown(md)
	if doc.Description != "" {
		doc.Summary = doc.Description
	} else {
		doc.Summary = buildPlainSummary(doc.Markdown, 180)
	}
	doc.ContentHash = hashContent(doc.Title + "\n" + doc.Markdown)
	return doc
}

type pageMetadata struct {
	canonicalURL    string
	title           string
	ogTitle         string
	author          string
	publishedAt     string
	description     string
	ogDescription   string
	ogImage         string
	sameOriginLinks []string
}

func collectPageMetadata(root *html.Node, baseURL *url.URL) pageMetadata {
	var m pageMetadata
	seenLinks := make(map[string]bool)

	var walk func(n *html.Node, inHidden bool)
	walk = func(n *html.Node, inHidden bool) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "script" || tag == "style" || tag == "noscript" {
				return
			}
			switch tag {
			case "title":
				if m.title == "" {
					m.title = cleanInlineWhitespace(extractNodeText(n))
				}
			case "link":
				rel := strings.ToLower(strings.TrimSpace(getAttr(n, "rel")))
				href := strings.TrimSpace(getAttr(n, "href"))
				if (rel == "canonical" || strings.Contains(rel, "canonical")) && href != "" {
					if resolved := resolveRef(baseURL, href); resolved != "" {
						m.canonicalURL = canonicalizeURLString(resolved)
					}
				}
			case "meta":
				name := strings.ToLower(strings.TrimSpace(getAttr(n, "name")))
				prop := strings.ToLower(strings.TrimSpace(getAttr(n, "property")))
				key := name
				if key == "" {
					key = prop
				}
				content := strings.TrimSpace(getAttr(n, "content"))
				if content != "" {
					switch key {
					case "og:title", "twitter:title":
						if m.ogTitle == "" {
							m.ogTitle = cleanInlineWhitespace(content)
						}
					case "author", "article:author", "og:article:author", "dc.creator", "byl":
						if m.author == "" {
							m.author = cleanInlineWhitespace(content)
						}
					case "description":
						if m.description == "" {
							m.description = cleanInlineWhitespace(content)
						}
					case "og:description", "twitter:description":
						if m.ogDescription == "" {
							m.ogDescription = cleanInlineWhitespace(content)
						}
					case "article:published_time", "og:published_time", "pubdate", "publishdate", "date", "dc.date":
						if m.publishedAt == "" {
							m.publishedAt = content
						}
					case "og:image":
						if m.ogImage == "" {
							m.ogImage = resolveRef(baseURL, content)
						}
					}
				}
			case "time":
				if m.publishedAt == "" {
					if dt := strings.TrimSpace(getAttr(n, "datetime")); dt != "" {
						m.publishedAt = dt
					} else if txt := cleanInlineWhitespace(extractNodeText(n)); txt != "" {
						m.publishedAt = txt
					}
				}
			case "a":
				href := strings.TrimSpace(getAttr(n, "href"))
				if resolved := resolveSameOriginLink(baseURL, href); resolved != "" && !seenLinks[resolved] {
					seenLinks[resolved] = true
					m.sameOriginLinks = append(m.sameOriginLinks, resolved)
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inHidden)
		}
	}
	walk(root, false)

	if m.ogTitle != "" && m.title == "" {
		m.title = m.ogTitle
	}
	if m.description == "" && m.ogDescription != "" {
		m.description = m.ogDescription
	}
	return m
}

func pruneNoiseNodes(n *html.Node) {
	if n == nil {
		return
	}
	var next *html.Node
	for child := n.FirstChild; child != nil; child = next {
		next = child.NextSibling
		if shouldRemoveNode(child) {
			n.RemoveChild(child)
			continue
		}
		pruneNoiseNodes(child)
	}
}

func shouldRemoveNode(n *html.Node) bool {
	if n.Type == html.CommentNode {
		return true
	}
	if n.Type != html.ElementNode {
		return false
	}
	tag := strings.ToLower(n.Data)
	if noiseTags[tag] {
		return true
	}
	if hasAttr(n, "hidden") || strings.EqualFold(getAttr(n, "aria-hidden"), "true") {
		return true
	}
	style := strings.ToLower(strings.ReplaceAll(getAttr(n, "style"), " ", ""))
	if strings.Contains(style, "display:none") || strings.Contains(style, "visibility:hidden") {
		return true
	}
	clsAndID := strings.ToLower(getAttr(n, "class") + " " + getAttr(n, "id"))
	for _, token := range noiseClassTokens {
		if strings.Contains(clsAndID, token) {
			return true
		}
	}
	return false
}

func selectMainContainer(body *html.Node) *html.Node {
	if body == nil {
		return nil
	}

	// 1. Prefer <article> with highest text score
	articles := findAllElements(body, "article")
	var bestArticle *html.Node
	bestArticleScore := 0.0
	for _, a := range articles {
		sc := scoreContentContainer(a)
		if sc > bestArticleScore {
			bestArticleScore = sc
			bestArticle = a
		}
	}
	if bestArticle != nil && utf8.RuneCountInString(strings.TrimSpace(extractNodeText(bestArticle))) >= 30 {
		return bestArticle
	}

	// 2. Prefer <main>
	if mainEl := findFirstElement(body, "main"); mainEl != nil {
		if utf8.RuneCountInString(strings.TrimSpace(extractNodeText(mainEl))) >= 20 {
			return mainEl
		}
	}

	// 3. Score candidate block containers (div / section / td) by text density
	bestNode := body
	bestScore := scoreContentContainer(body)
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode {
				tag := strings.ToLower(c.Data)
				if tag == "div" || tag == "section" {
					sc := scoreContentContainer(c)
					if sc > bestScore*1.08 && utf8.RuneCountInString(strings.TrimSpace(extractNodeText(c))) >= 40 {
						bestScore = sc
						bestNode = c
					}
				}
				walk(c)
			}
		}
	}
	walk(body)
	return bestNode
}

func scoreContentContainer(n *html.Node) float64 {
	totalText := utf8.RuneCountInString(cleanInlineWhitespace(extractNodeText(n)))
	if totalText == 0 {
		return 0
	}
	var linkText int
	var pCount int
	var headingCount int
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.ElementNode {
			switch strings.ToLower(cur.Data) {
			case "a":
				linkText += utf8.RuneCountInString(cleanInlineWhitespace(extractNodeText(cur)))
			case "p", "pre", "table", "blockquote":
				pCount++
			case "h1", "h2", "h3":
				headingCount++
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)

	score := float64(totalText) - float64(linkText)*0.65 + float64(pCount)*30 + float64(headingCount)*18
	hint := strings.ToLower(getAttr(n, "class") + " " + getAttr(n, "id"))
	if strings.Contains(hint, "article") || strings.Contains(hint, "content") || strings.Contains(hint, "post") || strings.Contains(hint, "markdown") || strings.Contains(hint, "entry") {
		score += 45
	}
	if strings.Contains(hint, "sidebar") || strings.Contains(hint, "comment") || strings.Contains(hint, "related") {
		score -= 60
	}
	return score
}

func collectImages(root *html.Node, baseURL *url.URL, seen map[string]bool, out *[]string) {
	if root == nil {
		return
	}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "img") {
			src := strings.TrimSpace(getAttr(n, "src"))
			if src == "" || strings.HasPrefix(strings.ToLower(src), "data:") {
				src = strings.TrimSpace(getAttr(n, "data-src"))
			}
			if resolved := resolveRef(baseURL, src); resolved != "" && !seen[resolved] {
				seen[resolved] = true
				*out = append(*out, resolved)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
}

func renderNodeToMarkdown(root *html.Node, baseURL *url.URL, seenImages map[string]bool, images *[]string) string {
	var buf strings.Builder
	renderWalk(&buf, root, baseURL, 0, seenImages, images)
	return buf.String()
}

func renderWalk(buf *strings.Builder, n *html.Node, baseURL *url.URL, listDepth int, seenImages map[string]bool, images *[]string) {
	if n == nil {
		return
	}
	if n.Type == html.TextNode {
		txt := collapseInlineSpaces(n.Data)
		if txt != "" {
			buf.WriteString(txt)
		}
		return
	}
	if n.Type != html.ElementNode {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderWalk(buf, c, baseURL, listDepth, seenImages, images)
		}
		return
	}

	tag := strings.ToLower(n.Data)
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		level := int(tag[1] - '0')
		heading := strings.TrimSpace(renderInlineChildren(n, baseURL, seenImages, images))
		if heading != "" {
			ensureBlankLine(buf)
			buf.WriteString(strings.Repeat("#", level) + " " + heading + "\n\n")
		}

	case "p":
		inner := strings.TrimSpace(renderInlineChildren(n, baseURL, seenImages, images))
		if inner != "" {
			ensureBlankLine(buf)
			buf.WriteString(inner + "\n\n")
		}

	case "br":
		buf.WriteString("  \n")

	case "hr":
		ensureBlankLine(buf)
		buf.WriteString("---\n\n")

	case "strong", "b":
		inner := strings.TrimSpace(renderInlineChildren(n, baseURL, seenImages, images))
		if inner != "" {
			buf.WriteString("**" + inner + "**")
		}

	case "em", "i":
		inner := strings.TrimSpace(renderInlineChildren(n, baseURL, seenImages, images))
		if inner != "" {
			buf.WriteString("*" + inner + "*")
		}

	case "code":
		rawCode := strings.TrimSpace(extractRawText(n))
		if rawCode != "" {
			buf.WriteString("`" + strings.ReplaceAll(rawCode, "`", "'") + "`")
		}

	case "pre":
		lang := detectCodeLang(n)
		codeText := strings.TrimRight(extractRawText(n), "\r\n ")
		codeText = strings.TrimLeft(codeText, "\r\n")
		if codeText != "" {
			ensureBlankLine(buf)
			buf.WriteString("```" + lang + "\n" + codeText + "\n```\n\n")
		}

	case "blockquote":
		var sub strings.Builder
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderWalk(&sub, c, baseURL, listDepth, seenImages, images)
		}
		cleaned := normalizeMarkdown(sub.String())
		if cleaned != "" {
			ensureBlankLine(buf)
			for _, line := range strings.Split(cleaned, "\n") {
				if strings.TrimSpace(line) == "" {
					buf.WriteString(">\n")
				} else {
					buf.WriteString("> " + line + "\n")
				}
			}
			buf.WriteString("\n")
		}

	case "ul", "ol":
		if listDepth == 0 {
			ensureBlankLine(buf)
		} else {
			ensureNewline(buf)
		}
		idx := 1
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && strings.EqualFold(c.Data, "li") {
				renderListItem(buf, c, baseURL, listDepth, tag == "ol", idx, seenImages, images)
				idx++
			}
		}
		if listDepth == 0 {
			buf.WriteString("\n")
		}

	case "table":
		tbl := renderMarkdownTable(n, baseURL, seenImages, images)
		if tbl != "" {
			ensureBlankLine(buf)
			buf.WriteString(tbl + "\n\n")
		}

	case "a":
		href := resolveRef(baseURL, getAttr(n, "href"))
		label := strings.TrimSpace(renderInlineChildren(n, baseURL, seenImages, images))
		if href == "" {
			buf.WriteString(label)
		} else if label == "" {
			buf.WriteString("<" + href + ">")
		} else {
			buf.WriteString("[" + label + "](" + href + ")")
		}

	case "img":
		src := strings.TrimSpace(getAttr(n, "src"))
		if src == "" || strings.HasPrefix(strings.ToLower(src), "data:") {
			src = strings.TrimSpace(getAttr(n, "data-src"))
		}
		resolved := resolveRef(baseURL, src)
		if resolved != "" {
			if seenImages != nil && !seenImages[resolved] {
				seenImages[resolved] = true
				*images = append(*images, resolved)
			}
			alt := cleanInlineWhitespace(getAttr(n, "alt"))
			buf.WriteString("![" + alt + "](" + resolved + ")")
		}

	case "div", "section", "article", "main", "header", "figure", "figcaption", "dd", "dt", "dl":
		ensureNewline(buf)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderWalk(buf, c, baseURL, listDepth, seenImages, images)
		}
		ensureNewline(buf)

	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderWalk(buf, c, baseURL, listDepth, seenImages, images)
		}
	}
}

func renderInlineChildren(parent *html.Node, baseURL *url.URL, seenImages map[string]bool, images *[]string) string {
	var sub strings.Builder
	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		renderWalk(&sub, c, baseURL, 0, seenImages, images)
	}
	return collapseInlineLines(sub.String())
}

func renderListItem(buf *strings.Builder, li *html.Node, baseURL *url.URL, depth int, ordered bool, index int, seenImages map[string]bool, images *[]string) {
	indent := strings.Repeat("  ", depth)
	prefix := "- "
	if ordered {
		prefix = fmt.Sprintf("%d. ", index)
	}

	var inlinePart strings.Builder
	var nestedLists []*html.Node
	for c := li.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && (strings.EqualFold(c.Data, "ul") || strings.EqualFold(c.Data, "ol")) {
			nestedLists = append(nestedLists, c)
			continue
		}
		renderWalk(&inlinePart, c, baseURL, depth+1, seenImages, images)
	}

	itemText := strings.TrimSpace(collapseInlineLines(inlinePart.String()))
	if itemText != "" || len(nestedLists) > 0 {
		buf.WriteString(indent + prefix + itemText + "\n")
	}
	for _, nl := range nestedLists {
		renderWalk(buf, nl, baseURL, depth+1, seenImages, images)
	}
}

func renderMarkdownTable(tableNode *html.Node, baseURL *url.URL, seenImages map[string]bool, images *[]string) string {
	var rows [][]string
	var walkRows func(n *html.Node)
	walkRows = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "tr") {
			var cells []string
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (strings.EqualFold(c.Data, "th") || strings.EqualFold(c.Data, "td")) {
					cellTxt := strings.TrimSpace(renderInlineChildren(c, baseURL, seenImages, images))
					cellTxt = strings.ReplaceAll(cellTxt, "|", "\\|")
					cellTxt = strings.ReplaceAll(cellTxt, "\n", " ")
					cells = append(cells, cellTxt)
				}
			}
			if len(cells) > 0 {
				rows = append(rows, cells)
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && strings.EqualFold(c.Data, "table") {
				continue
			}
			walkRows(c)
		}
	}
	walkRows(tableNode)
	if len(rows) == 0 {
		return ""
	}

	colCount := 0
	for _, r := range rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	if colCount == 0 {
		return ""
	}

	var out strings.Builder
	writeRow := func(r []string) {
		out.WriteString("|")
		for i := 0; i < colCount; i++ {
			val := ""
			if i < len(r) {
				val = r[i]
			}
			out.WriteString(" " + val + " |")
		}
		out.WriteString("\n")
	}

	writeRow(rows[0])
	out.WriteString("|")
	for i := 0; i < colCount; i++ {
		out.WriteString(" --- |")
	}
	out.WriteString("\n")
	for _, r := range rows[1:] {
		writeRow(r)
	}
	return strings.TrimRight(out.String(), "\n")
}

func detectCodeLang(pre *html.Node) string {
	for c := pre.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, "code") {
			for _, cls := range strings.Fields(getAttr(c, "class")) {
				if strings.HasPrefix(cls, "language-") {
					return strings.TrimPrefix(cls, "language-")
				}
				if strings.HasPrefix(cls, "lang-") {
					return strings.TrimPrefix(cls, "lang-")
				}
			}
		}
	}
	return ""
}

// ── Octoparse-Style Declarative Field Rules Engine ──────────────────

func ApplyExtractRulesFromHTML(rawHTML string, rules []ExtractRule) map[string]any {
	if len(rules) == 0 {
		return map[string]any{}
	}
	root, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil || root == nil {
		return map[string]any{}
	}
	return ApplyExtractRules(root, rules)
}

// ApplyExtractRules evaluates declarative CSS selectors (tag, #id, .class, tag.class, [attr=val],
// plus descendant and > child combinators) and optional regex capture groups over root.
func ApplyExtractRules(root *html.Node, rules []ExtractRule) map[string]any {
	out := make(map[string]any)
	if root == nil || len(rules) == 0 {
		return out
	}

	for _, rule := range rules {
		rawField := strings.TrimSpace(rule.Field)
		forceSlice := strings.HasSuffix(rawField, "[]")
		field := strings.TrimSuffix(rawField, "[]")
		selStr := strings.TrimSpace(rule.Selector)
		if field == "" || selStr == "" {
			continue
		}

		var compiledRE *regexp.Regexp
		if rx := strings.TrimSpace(rule.Regex); rx != "" {
			re, err := regexp.Compile(rx)
			if err != nil {
				continue
			}
			compiledRE = re
		}

		chain := parseSelectorChain(selStr)
		if len(chain) == 0 {
			continue
		}

		matches := querySelectorAll(root, chain)
		attr := strings.TrimSpace(rule.Attr)
		var values []string
		seenVals := make(map[string]bool)

		for _, node := range matches {
			var val string
			switch strings.ToLower(attr) {
			case "", "text":
				val = cleanInlineWhitespace(extractNodeText(node))
			case "html":
				val = renderInnerHTML(node)
			default:
				val = strings.TrimSpace(getAttr(node, attr))
			}

			if compiledRE != nil {
				sub := compiledRE.FindStringSubmatch(val)
				if len(sub) == 0 {
					continue
				}
				if len(sub) > 1 {
					val = strings.TrimSpace(sub[1])
				} else {
					val = strings.TrimSpace(sub[0])
				}
			}

			if val != "" && !seenVals[val] {
				seenVals[val] = true
				values = append(values, val)
			}
		}

		if forceSlice {
			if values == nil {
				values = []string{}
			}
			out[field] = values
		} else if len(values) == 1 {
			out[field] = values[0]
		} else if len(values) > 1 {
			out[field] = values
		}
	}

	return out
}

type attrMatcher struct {
	name string
	op   string // "" (exists), "=", "^=", "$=", "*="
	val  string
}

type compoundSelector struct {
	combinator byte // 0 (root/descendant) or '>' (direct child)
	tag        string
	id         string
	classes    []string
	attrs      []attrMatcher
}

func parseSelectorChain(raw string) []compoundSelector {
	// Tokenize respecting [...] brackets and '>' child combinator.
	var tokens []string
	var cur strings.Builder
	inBracket := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '[' {
			inBracket = true
			cur.WriteByte(ch)
			continue
		}
		if ch == ']' {
			inBracket = false
			cur.WriteByte(ch)
			continue
		}
		if !inBracket {
			if ch == '>' {
				if cur.Len() > 0 {
					tokens = append(tokens, cur.String())
					cur.Reset()
				}
				tokens = append(tokens, ">")
				continue
			}
			if unicode.IsSpace(rune(ch)) {
				if cur.Len() > 0 {
					tokens = append(tokens, cur.String())
					cur.Reset()
				}
				continue
			}
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}

	var chain []compoundSelector
	var nextComb byte
	for _, tok := range tokens {
		if tok == ">" {
			nextComb = '>'
			continue
		}
		cs := parseCompoundSelector(tok)
		cs.combinator = nextComb
		nextComb = 0
		chain = append(chain, cs)
	}
	return chain
}

func parseCompoundSelector(tok string) compoundSelector {
	var cs compoundSelector
	i := 0
	n := len(tok)

	readIdent := func() string {
		start := i
		for i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
			i++
		}
		return tok[start:i]
	}

	if i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
		t := strings.ToLower(strings.TrimSpace(readIdent()))
		if t != "*" {
			cs.tag = t
		}
	}

	for i < n {
		switch tok[i] {
		case '#':
			i++
			if id := strings.TrimSpace(readIdent()); id != "" {
				cs.id = id
			}
		case '.':
			i++
			if cls := strings.TrimSpace(readIdent()); cls != "" {
				cs.classes = append(cs.classes, cls)
			}
		case '[':
			i++
			start := i
			for i < n && tok[i] != ']' {
				i++
			}
			expr := strings.TrimSpace(tok[start:i])
			if i < n && tok[i] == ']' {
				i++
			}
			if am, ok := parseAttrMatcher(expr); ok {
				cs.attrs = append(cs.attrs, am)
			}
		default:
			i++
		}
	}
	return cs
}

func parseAttrMatcher(expr string) (attrMatcher, bool) {
	if expr == "" {
		return attrMatcher{}, false
	}
	for _, op := range []string{"^=", "$=", "*=", "="} {
		if idx := strings.Index(expr, op); idx > 0 {
			name := strings.ToLower(strings.TrimSpace(expr[:idx]))
			val := strings.TrimSpace(expr[idx+len(op):])
			val = strings.Trim(val, `"'`)
			return attrMatcher{name: name, op: op, val: val}, name != ""
		}
	}
	return attrMatcher{name: strings.ToLower(strings.TrimSpace(expr))}, true
}

func querySelectorAll(root *html.Node, chain []compoundSelector) []*html.Node {
	var results []*html.Node
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && matchesSelectorChain(n, chain, len(chain)-1) {
			results = append(results, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return results
}

func matchesSelectorChain(n *html.Node, chain []compoundSelector, idx int) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	if !matchesCompound(n, chain[idx]) {
		return false
	}
	if idx == 0 {
		return true
	}
	if chain[idx].combinator == '>' {
		return matchesSelectorChain(n.Parent, chain, idx-1)
	}
	for p := n.Parent; p != nil; p = p.Parent {
		if p.Type == html.ElementNode && matchesSelectorChain(p, chain, idx-1) {
			return true
		}
	}
	return false
}

func matchesCompound(n *html.Node, cs compoundSelector) bool {
	if cs.tag != "" && !strings.EqualFold(n.Data, cs.tag) {
		return false
	}
	if cs.id != "" && getAttr(n, "id") != cs.id {
		return false
	}
	if len(cs.classes) > 0 {
		nodeClasses := strings.Fields(getAttr(n, "class"))
		for _, want := range cs.classes {
			found := false
			for _, have := range nodeClasses {
				if have == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	for _, am := range cs.attrs {
		val, exists := lookupAttr(n, am.name)
		if !exists {
			return false
		}
		switch am.op {
		case "=":
			if val != am.val {
				return false
			}
		case "^=":
			if !strings.HasPrefix(val, am.val) {
				return false
			}
		case "$=":
			if !strings.HasSuffix(val, am.val) {
				return false
			}
		case "*=":
			if !strings.Contains(val, am.val) {
				return false
			}
		}
	}
	return true
}

// ── DOM & Text Utility Helpers ──────────────────────────────────────

func getAttr(n *html.Node, key string) string {
	v, _ := lookupAttr(n, key)
	return v
}

func hasAttr(n *html.Node, key string) bool {
	_, ok := lookupAttr(n, key)
	return ok
}

func lookupAttr(n *html.Node, key string) (string, bool) {
	if n == nil {
		return "", false
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val, true
		}
	}
	return "", false
}

func findFirstElement(n *html.Node, tag string) *html.Node {
	if n == nil {
		return nil
	}
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, tag) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findFirstElement(c, tag); found != nil {
			return found
		}
	}
	return nil
}

func findAllElements(n *html.Node, tag string) []*html.Node {
	var out []*html.Node
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.ElementNode && strings.EqualFold(cur.Data, tag) {
			out = append(out, cur)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return out
}

func extractNodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		if cur.Type == html.ElementNode {
			tag := strings.ToLower(cur.Data)
			if tag == "script" || tag == "style" || tag == "noscript" {
				return
			}
			if tag == "br" || tag == "p" || tag == "div" || tag == "li" || tag == "tr" {
				b.WriteByte(' ')
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func extractRawText(n *html.Node) string {
	var b strings.Builder
	var walk func(cur *html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func renderInnerHTML(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b bytes.Buffer
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		_ = html.Render(&b, c)
	}
	return strings.TrimSpace(b.String())
}

func resolveRef(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "#") {
		return ""
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "tel:") || strings.HasPrefix(lower, "data:") {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func resolveSameOriginLink(base *url.URL, ref string) string {
	resolved := resolveRef(base, ref)
	if resolved == "" || base == nil {
		return ""
	}
	u, err := url.Parse(resolved)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Host, base.Host) {
		return ""
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func canonicalizeURLString(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return canonicalizeURL(u)
}

func canonicalizeURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	cp.Fragment = ""
	cp.Host = strings.ToLower(cp.Host)
	cp.Scheme = strings.ToLower(cp.Scheme)
	if cp.Path == "" {
		cp.Path = "/"
	} else if len(cp.Path) > 1 {
		cp.Path = strings.TrimRight(cp.Path, "/")
	}
	return cp.String()
}

func cleanInlineWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func collapseInlineSpaces(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
		} else {
			b.WriteRune(r)
			inSpace = false
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		if strings.ContainsAny(s, " \t") {
			return " "
		}
		return ""
	}
	return b.String()
}

func collapseInlineLines(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, " ")
}

func ensureNewline(buf *strings.Builder) {
	if buf.Len() == 0 {
		return
	}
	str := buf.String()
	if !strings.HasSuffix(str, "\n") {
		buf.WriteByte('\n')
	}
}

func ensureBlankLine(buf *strings.Builder) {
	if buf.Len() == 0 {
		return
	}
	str := buf.String()
	if strings.HasSuffix(str, "\n\n") {
		return
	}
	if strings.HasSuffix(str, "\n") {
		buf.WriteByte('\n')
		return
	}
	buf.WriteString("\n\n")
}

var multiBlankLineRE = regexp.MustCompile(`\n{3,}`)

func normalizeMarkdown(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	lines := strings.Split(md, "\n")
	for i, l := range lines {
		if !strings.HasSuffix(l, "  ") {
			lines[i] = strings.TrimRight(l, " \t")
		}
	}
	joined := strings.Join(lines, "\n")
	joined = multiBlankLineRE.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

func buildPlainSummary(markdown string, maxRunes int) string {
	var words []string
	for _, line := range strings.Split(markdown, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "| ---") {
			continue
		}
		t = strings.TrimLeft(t, ">-* ")
		words = append(words, t)
		if utf8.RuneCountInString(strings.Join(words, " ")) >= maxRunes {
			break
		}
	}
	return truncateRunes(cleanInlineWhitespace(strings.Join(words, " ")), maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}

func hashContent(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
