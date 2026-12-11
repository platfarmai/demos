package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

// SourceRunResult summarizes an incremental execution of a ScoutSource pipeline.
type SourceRunResult struct {
	SourceID        int64  `json:"sourceId"`
	SourceName      string `json:"sourceName"`
	Kind            string `json:"kind"`
	Status          string `json:"status"`
	NotModified     bool   `json:"notModified"`
	DiscoveredCount int    `json:"discoveredCount"`
	NewItems        int    `json:"newItems"`
	SkippedExisting int    `json:"skippedExisting"`
	// SkippedDuplicates counts items skipped because another item of the same tenant already has the
	// same non-empty content hash (cross-source dedupe, v0.2.0).
	SkippedDuplicates int `json:"skippedDuplicates"`
	// ItemEventsPublished counts `scout.item.created` realtime pushes attempted (capped per run).
	ItemEventsPublished int         `json:"itemEventsPublished"`
	RagSyncedCount      int         `json:"ragSyncedCount"`
	ArchivedImages      int         `json:"archivedImages"`
	Items               []ScoutItem `json:"items,omitempty"`
	Error               string      `json:"error,omitempty"`
}

// RunSource executes an incremental RSS/Atom/JSONFeed, Sitemap, or Octoparse list_detail pipeline.
func (e *ScoutEngine) RunSource(oboCtx, tctx context.Context, src *ScoutSource) (*SourceRunResult, error) {
	if src == nil {
		return nil, errors.New("nil source")
	}
	hydrateSource(src)

	sourceRepo := pform.NewTenantRepo[ScoutSource](e.db)
	itemRepo := pform.NewTenantRepo[ScoutItem](e.db)

	maxItems := src.MaxItemsPerRun
	if maxItems <= 0 {
		maxItems = 10
	}
	if maxItems > 100 {
		maxItems = 100
	}
	dailyLimit := src.DailyLimit
	if dailyLimit <= 0 {
		dailyLimit = 50
	}

	res := &SourceRunResult{
		SourceID:   src.ID,
		SourceName: src.Name,
		Kind:       src.Kind,
		Status:     "succeeded",
		Items:      []ScoutItem{},
	}

	var (
		newETag    = src.ETag
		newLastMod = src.LastModified
		runErr     error
	)

	switch strings.ToLower(strings.TrimSpace(src.Kind)) {
	case "rss", "":
		newETag, newLastMod, runErr = e.runRSSPipeline(oboCtx, tctx, src, itemRepo, maxItems, dailyLimit, res)
	case "sitemap":
		newETag, newLastMod, runErr = e.runSitemapPipeline(oboCtx, tctx, src, itemRepo, maxItems, dailyLimit, res)
	case "list_detail":
		newETag, newLastMod, runErr = e.runListDetailPipeline(oboCtx, tctx, src, itemRepo, maxItems, dailyLimit, res)
	default:
		runErr = fmt.Errorf("unsupported source kind %q", src.Kind)
	}

	now := time.Now().UTC()
	updates := map[string]any{
		"last_run_at": now,
	}
	if newETag != "" {
		updates["etag"] = newETag
	}
	if newLastMod != "" {
		updates["last_modified"] = newLastMod
	}

	if runErr != nil {
		var cbe *ComplianceBlockError
		if errors.As(runErr, &cbe) {
			res.Status = cbe.Status
			if cbe.Code != "" {
				res.Error = cbe.Code + ": " + cbe.Reason
			} else {
				res.Error = cbe.Reason
			}
		} else {
			res.Status = "failed"
			res.Error = runErr.Error()
		}
		updates["last_status"] = res.Status
		updates["last_error"] = res.Error
		_ = sourceRepo.Updates(tctx, src.ID, updates)
		src.LastStatus = res.Status
		src.LastError = res.Error
		src.LastRunAt = &now
		// Items persisted before the failure are real: still announce them (best-effort).
		res.ItemEventsPublished = e.publishItemEvents(oboCtx, src, res.Items)
		return res, runErr
	}

	updates["last_status"] = res.Status
	updates["last_error"] = ""
	_ = sourceRepo.Updates(tctx, src.ID, updates)
	src.LastStatus = res.Status
	src.LastError = ""
	src.ETag = newETag
	src.LastModified = newLastMod
	src.LastRunAt = &now

	res.ItemEventsPublished = e.publishItemEvents(oboCtx, src, res.Items)

	if e.pfc != nil {
		rtCtx, rtCancel := context.WithTimeout(oboCtx, 3*time.Second)
		_ = e.pfc.RealtimePush(rtCtx, pfclient.RealtimePushRequest{
			TenantID: src.TenantID,
			Topic:    "scout",
			Event:    "scout.run.completed",
			Data: map[string]any{
				"sourceId":          src.ID,
				"sourceName":        src.Name,
				"kind":              src.Kind,
				"status":            res.Status,
				"notModified":       res.NotModified,
				"discoveredCount":   res.DiscoveredCount,
				"newItems":          res.NewItems,
				"skippedExisting":   res.SkippedExisting,
				"skippedDuplicates": res.SkippedDuplicates,
				"ragSyncedCount":    res.RagSyncedCount,
				"archivedImages":    res.ArchivedImages,
			},
		})
		rtCancel()
	}

	return res, nil
}

// ── Mode 1: RSS 2.0 / Atom 1.0 / JSON Feed Pipeline ─────────────────

type feedEntry struct {
	Title       string
	Link        string
	Author      string
	PublishedAt string
	Summary     string
	ContentHTML string
	Images      []string
}

func (e *ScoutEngine) runRSSPipeline(
	oboCtx, tctx context.Context,
	src *ScoutSource,
	itemRepo *pform.TenantRepo[ScoutItem],
	maxItems, dailyLimit int,
	res *SourceRunResult,
) (string, string, error) {
	raw, err := e.FetchRawPolite(oboCtx, FetchOptions{
		TargetURL:       src.EntryURL,
		TenantID:        src.TenantID,
		RespectRobots:   src.RespectRobots,
		DailyLimit:      dailyLimit,
		IfNoneMatch:     src.ETag,
		IfModifiedSince: src.LastModified,
	})
	if err != nil {
		return src.ETag, src.LastModified, err
	}
	if raw.NotModified {
		res.Status = "not_modified"
		res.NotModified = true
		return raw.ETag, raw.LastModified, nil
	}

	entries, err := ParseSyndicationFeed(raw.FinalURL, raw.Body)
	if err != nil {
		return raw.ETag, raw.LastModified, err
	}
	res.DiscoveredCount = len(entries)

	for _, entry := range entries {
		if res.NewItems >= maxItems {
			break
		}
		rawLink := strings.TrimSpace(entry.Link)
		if rawLink == "" {
			continue
		}
		canonURL := canonicalizeURLString(rawLink)
		if itemExists(tctx, itemRepo, canonURL) {
			res.SkippedExisting++
			continue
		}

		htmlFrag := entry.ContentHTML
		if strings.TrimSpace(htmlFrag) == "" {
			htmlFrag = entry.Summary
		}
		doc := ExtractReadable(rawLink, wrapFeedFragment(htmlFrag))
		if entry.Title != "" {
			doc.Title = cleanInlineWhitespace(entry.Title)
		}
		if entry.Author != "" && doc.Author == "" {
			doc.Author = cleanInlineWhitespace(entry.Author)
		}
		if entry.PublishedAt != "" && doc.PublishedAt == "" {
			doc.PublishedAt = strings.TrimSpace(entry.PublishedAt)
		}
		if entry.Summary != "" && doc.Description == "" {
			plainSum := ExtractReadable(rawLink, wrapFeedFragment(entry.Summary)).Markdown
			doc.Summary = truncateRunes(cleanInlineWhitespace(plainSum), 200)
		}
		for _, img := range entry.Images {
			if img != "" && !containsString(doc.Images, img) {
				doc.Images = append(doc.Images, img)
			}
		}
		doc.CanonicalURL = canonURL

		// Optional full-article enrichment when feed entry only contains a short summary (< 160 runes) and within quota
		if utf8.RuneCountInString(strings.TrimSpace(doc.Markdown)) < 160 {
			fullDoc, fErr := e.FetchAndExtract(oboCtx, FetchOptions{
				TargetURL:         rawLink,
				TenantID:          src.TenantID,
				RenderMode:        src.RenderMode,
				WaitSelector:      src.WaitSelector,
				CaptureAPIPattern: src.CaptureAPIPattern,
				ExtractRules:      src.ExtractRules,
				RespectRobots:     src.RespectRobots,
				DailyLimit:        dailyLimit,
			})
			if fErr != nil {
				var cbe *ComplianceBlockError
				if errors.As(fErr, &cbe) && cbe.Status == "blocked_by_challenge" {
					// Strict compliance: halt immediately on challenge gate
					return raw.ETag, raw.LastModified, fErr
				}
				// On quota_exceeded or robots/transient error on optional enrichment, keep RSS feed summary gracefully
			} else if fullDoc != nil && utf8.RuneCountInString(fullDoc.Markdown) > utf8.RuneCountInString(doc.Markdown) {
				if doc.Title != "" && fullDoc.Title == "" {
					fullDoc.Title = doc.Title
				}
				if doc.Author != "" && fullDoc.Author == "" {
					fullDoc.Author = doc.Author
				}
				if doc.PublishedAt != "" && fullDoc.PublishedAt == "" {
					fullDoc.PublishedAt = doc.PublishedAt
				}
				fullDoc.CanonicalURL = canonURL
				doc = fullDoc
			}
		}

		item, outcome, pErr := e.persistItem(oboCtx, tctx, itemRepo, src, doc)
		if pErr != nil {
			return raw.ETag, raw.LastModified, pErr
		}
		if outcome != persistInserted {
			res.countSkip(outcome)
			continue
		}
		res.NewItems++
		if item.RagSynced {
			res.RagSyncedCount++
		}
		if src.ArchiveImages && len(item.Images) > 0 {
			res.ArchivedImages++
		}
		res.Items = append(res.Items, *item)
	}

	return raw.ETag, raw.LastModified, nil
}

func wrapFeedFragment(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "<") && strings.Contains(trimmed, ">") {
		return "<!doctype html><html><body><article>" + trimmed + "</article></body></html>"
	}
	return "<!doctype html><html><body><article><p>" + htmlEscapeText(trimmed) + "</p></article></body></html>"
}

func htmlEscapeText(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// ParseSyndicationFeed parses RSS 2.0, Atom 1.0, and JSON Feed 1.0/1.1 documents.
func ParseSyndicationFeed(baseURLStr string, raw []byte) ([]feedEntry, error) {
	baseURL, _ := url.Parse(strings.TrimSpace(baseURLStr))
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty feed response")
	}

	// 1. JSON Feed (https://www.jsonfeed.org/)
	if trimmed[0] == '{' {
		var jf struct {
			Title string `json:"title"`
			Items []struct {
				ID            string `json:"id"`
				URL           string `json:"url"`
				ExternalURL   string `json:"external_url"`
				Title         string `json:"title"`
				ContentHTML   string `json:"content_html"`
				ContentText   string `json:"content_text"`
				Summary       string `json:"summary"`
				Image         string `json:"image"`
				DatePublished string `json:"date_published"`
				Author        struct {
					Name string `json:"name"`
				} `json:"author"`
				Authors []struct {
					Name string `json:"name"`
				} `json:"authors"`
			} `json:"items"`
		}
		if err := json.Unmarshal(trimmed, &jf); err != nil {
			return nil, fmt.Errorf("parse JSON feed: %w", err)
		}
		out := make([]feedEntry, 0, len(jf.Items))
		for _, it := range jf.Items {
			link := strings.TrimSpace(it.URL)
			if link == "" {
				link = strings.TrimSpace(it.ExternalURL)
			}
			link = resolveRef(baseURL, link)
			author := strings.TrimSpace(it.Author.Name)
			if author == "" && len(it.Authors) > 0 {
				author = strings.TrimSpace(it.Authors[0].Name)
			}
			content := it.ContentHTML
			if content == "" {
				content = it.ContentText
			}
			var imgs []string
			if img := resolveRef(baseURL, it.Image); img != "" {
				imgs = append(imgs, img)
			}
			title := strings.TrimSpace(it.Title)
			if title == "" {
				title = link
			}
			out = append(out, feedEntry{
				Title:       title,
				Link:        link,
				Author:      author,
				PublishedAt: strings.TrimSpace(it.DatePublished),
				Summary:     strings.TrimSpace(it.Summary),
				ContentHTML: content,
				Images:      imgs,
			})
		}
		return out, nil
	}

	// 2. XML RSS 2.0 / RDF / Atom 1.0 (namespace-agnostic streaming decoder)
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false

	var entries []feedEntry
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse XML feed: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(se.Name.Local)
		if local == "item" {
			if e, iErr := decodeRSSItem(dec, se, baseURL); iErr == nil {
				entries = append(entries, e)
			}
		} else if local == "entry" {
			if e, eErr := decodeAtomEntry(dec, se, baseURL); eErr == nil {
				entries = append(entries, e)
			}
		}
	}
	return entries, nil
}

func decodeRSSItem(dec *xml.Decoder, start xml.StartElement, baseURL *url.URL) (feedEntry, error) {
	var fe feedEntry
	var guidLink string
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return fe, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "title":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.Title = strings.TrimSpace(s)
			case "link":
				var s string
				_ = dec.DecodeElement(&s, &t)
				if s = strings.TrimSpace(s); s != "" && fe.Link == "" {
					fe.Link = resolveRef(baseURL, s)
				}
			case "guid":
				var s string
				_ = dec.DecodeElement(&s, &t)
				s = strings.TrimSpace(s)
				if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
					guidLink = s
				}
			case "description":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.Summary = strings.TrimSpace(s)
			case "encoded":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.ContentHTML = strings.TrimSpace(s)
			case "author", "creator":
				var s string
				_ = dec.DecodeElement(&s, &t)
				if fe.Author == "" {
					fe.Author = strings.TrimSpace(s)
				}
			case "pubdate", "date", "published":
				var s string
				_ = dec.DecodeElement(&s, &t)
				if fe.PublishedAt == "" {
					fe.PublishedAt = strings.TrimSpace(s)
				}
			case "enclosure", "content":
				for _, a := range t.Attr {
					if strings.EqualFold(a.Name.Local, "url") {
						u := resolveRef(baseURL, a.Value)
						if u != "" && isLikelyImageURL(u, t.Attr) {
							fe.Images = append(fe.Images, u)
						}
					}
				}
				_ = dec.Skip()
			default:
				depth++
			}
		case xml.EndElement:
			depth--
		}
	}
	if fe.Link == "" && guidLink != "" {
		fe.Link = resolveRef(baseURL, guidLink)
	}
	if fe.Title == "" {
		fe.Title = fe.Link
	}
	return fe, nil
}

func decodeAtomEntry(dec *xml.Decoder, start xml.StartElement, baseURL *url.URL) (feedEntry, error) {
	var fe feedEntry
	var fallbackHref string
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return fe, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "title":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.Title = strings.TrimSpace(s)
			case "link":
				var href, rel string
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "href":
						href = strings.TrimSpace(a.Value)
					case "rel":
						rel = strings.ToLower(strings.TrimSpace(a.Value))
					}
				}
				resolved := resolveRef(baseURL, href)
				if resolved != "" {
					if rel == "" || rel == "alternate" {
						fe.Link = resolved
					} else if fallbackHref == "" {
						fallbackHref = resolved
					}
				}
				_ = dec.Skip()
			case "summary":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.Summary = strings.TrimSpace(s)
			case "content":
				var s string
				_ = dec.DecodeElement(&s, &t)
				fe.ContentHTML = strings.TrimSpace(s)
			case "published", "updated":
				var s string
				_ = dec.DecodeElement(&s, &t)
				if fe.PublishedAt == "" || local == "published" {
					fe.PublishedAt = strings.TrimSpace(s)
				}
			case "author":
				var aStruct struct {
					Name string `xml:"name"`
				}
				_ = dec.DecodeElement(&aStruct, &t)
				if fe.Author == "" && strings.TrimSpace(aStruct.Name) != "" {
					fe.Author = strings.TrimSpace(aStruct.Name)
				}
			default:
				depth++
			}
		case xml.EndElement:
			depth--
		}
	}
	if fe.Link == "" {
		fe.Link = fallbackHref
	}
	if fe.Title == "" {
		fe.Title = fe.Link
	}
	return fe, nil
}

func isLikelyImageURL(u string, attrs []xml.Attr) bool {
	for _, a := range attrs {
		if strings.EqualFold(a.Name.Local, "type") && strings.HasPrefix(strings.ToLower(a.Value), "image/") {
			return true
		}
	}
	lower := strings.ToLower(u)
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif"} {
		if strings.Contains(lower, ext) {
			return true
		}
	}
	return false
}

// ── Mode 2: Sitemap XML Pipeline ────────────────────────────────────

func (e *ScoutEngine) runSitemapPipeline(
	oboCtx, tctx context.Context,
	src *ScoutSource,
	itemRepo *pform.TenantRepo[ScoutItem],
	maxItems, dailyLimit int,
	res *SourceRunResult,
) (string, string, error) {
	raw, err := e.FetchRawPolite(oboCtx, FetchOptions{
		TargetURL:       src.EntryURL,
		TenantID:        src.TenantID,
		RespectRobots:   src.RespectRobots,
		DailyLimit:      dailyLimit,
		IfNoneMatch:     src.ETag,
		IfModifiedSince: src.LastModified,
	})
	if err != nil {
		return src.ETag, src.LastModified, err
	}
	if raw.NotModified {
		res.Status = "not_modified"
		res.NotModified = true
		return raw.ETag, raw.LastModified, nil
	}

	locs, err := ParseSitemapURLs(raw.FinalURL, raw.Body)
	if err != nil {
		return raw.ETag, raw.LastModified, err
	}

	var pathRE *regexp.Regexp
	if rx := strings.TrimSpace(src.ArticlePathRegex); rx != "" {
		pathRE, err = regexp.Compile(rx)
		if err != nil {
			return raw.ETag, raw.LastModified, fmt.Errorf("invalid article_path_regex: %w", err)
		}
	}

	var candidates []string
	for _, loc := range locs {
		if pathRE != nil {
			u, uErr := url.Parse(loc)
			if uErr != nil || (!pathRE.MatchString(u.Path) && !pathRE.MatchString(u.RequestURI()) && !pathRE.MatchString(loc)) {
				continue
			}
		}
		candidates = append(candidates, loc)
	}
	res.DiscoveredCount = len(candidates)

	if err := e.fetchDetailBatch(oboCtx, tctx, src, itemRepo, candidates, maxItems, dailyLimit, res); err != nil {
		return raw.ETag, raw.LastModified, err
	}
	return raw.ETag, raw.LastModified, nil
}

func ParseSitemapURLs(baseURLStr string, raw []byte) ([]string, error) {
	baseURL, _ := url.Parse(strings.TrimSpace(baseURLStr))
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false

	var urls []string
	seen := make(map[string]bool)
	inURL := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse sitemap XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if local == "url" {
				inURL = true
			} else if inURL && local == "loc" {
				var loc string
				_ = dec.DecodeElement(&loc, &t)
				resolved := resolveRef(baseURL, loc)
				if resolved != "" && !seen[resolved] {
					seen[resolved] = true
					urls = append(urls, resolved)
				}
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "url") {
				inURL = false
			}
		}
	}
	return urls, nil
}

// ── Mode 3: Octoparse List -> Detail Pipeline ───────────────────────

func (e *ScoutEngine) runListDetailPipeline(
	oboCtx, tctx context.Context,
	src *ScoutSource,
	itemRepo *pform.TenantRepo[ScoutItem],
	maxItems, dailyLimit int,
	res *SourceRunResult,
) (string, string, error) {
	listDoc, err := e.FetchAndExtract(oboCtx, FetchOptions{
		TargetURL:         src.EntryURL,
		TenantID:          src.TenantID,
		RenderMode:        src.RenderMode,
		WaitSelector:      src.WaitSelector,
		CaptureAPIPattern: src.CaptureAPIPattern,
		RespectRobots:     src.RespectRobots,
		DailyLimit:        dailyLimit,
		IfNoneMatch:       src.ETag,
		IfModifiedSince:   src.LastModified,
	})
	if err != nil {
		return src.ETag, src.LastModified, err
	}
	if listDoc.NotModified {
		res.Status = "not_modified"
		res.NotModified = true
		return listDoc.ETag, listDoc.LastModified, nil
	}

	candidates, err := filterListDetailLinks(src.EntryURL, listDoc.Links, src.ArticlePathRegex)
	if err != nil {
		return listDoc.ETag, listDoc.LastModified, err
	}
	res.DiscoveredCount = len(candidates)

	if err := e.fetchDetailBatch(oboCtx, tctx, src, itemRepo, candidates, maxItems, dailyLimit, res); err != nil {
		return listDoc.ETag, listDoc.LastModified, err
	}
	return listDoc.ETag, listDoc.LastModified, nil
}

var staticAssetExtRE = regexp.MustCompile(`(?i)\.(css|js|mjs|png|jpe?g|gif|webp|svg|ico|woff2?|ttf|eot|pdf|zip|gz|mp4|mp3|xml|json)$`)

func filterListDetailLinks(entryURLStr string, links []string, customRegex string) ([]string, error) {
	entryCanon := canonicalizeURLString(entryURLStr)
	entryURL, err := url.Parse(strings.TrimSpace(entryURLStr))
	if err != nil {
		return nil, err
	}

	var explicitRE *regexp.Regexp
	if rx := strings.TrimSpace(customRegex); rx != "" {
		explicitRE, err = regexp.Compile(rx)
		if err != nil {
			return nil, fmt.Errorf("invalid article_path_regex: %w", err)
		}
	}

	autoRE, fallbackParentRE := autoCompileDetailRegexes(entryURL)

	matchWith := func(re *regexp.Regexp) []string {
		var matched []string
		seen := make(map[string]bool)
		for _, link := range links {
			canon := canonicalizeURLString(link)
			if canon == "" || canon == entryCanon || seen[canon] {
				continue
			}
			lu, pErr := url.Parse(link)
			if pErr != nil || staticAssetExtRE.MatchString(lu.Path) {
				continue
			}
			if re.MatchString(lu.Path) || re.MatchString(lu.RequestURI()) {
				seen[canon] = true
				matched = append(matched, link)
			}
		}
		return matched
	}

	if explicitRE != nil {
		return matchWith(explicitRE), nil
	}
	primary := matchWith(autoRE)
	if len(primary) > 0 || fallbackParentRE == nil {
		return primary, nil
	}
	return matchWith(fallbackParentRE), nil
}

func autoCompileDetailRegexes(entryURL *url.URL) (primary *regexp.Regexp, fallbackParent *regexp.Regexp) {
	cleanPath := strings.TrimSpace(entryURL.Path)
	if cleanPath == "" || cleanPath == "/" {
		return regexp.MustCompile(`^/[^/]+.*`), nil
	}

	// If entry path ends with a file extension like /news/index.html, use its directory /news/
	baseDir := cleanPath
	if strings.Contains(path.Base(cleanPath), ".") {
		baseDir = path.Dir(cleanPath)
	}
	baseDir = "/" + strings.Trim(baseDir, "/")
	if baseDir == "/" {
		return regexp.MustCompile(`^/[^/]+.*`), nil
	}

	primary = regexp.MustCompile(`^` + regexp.QuoteMeta(baseDir+"/") + `.+`)
	parentDir := path.Dir(baseDir)
	if parentDir != "." && parentDir != "/" {
		fallbackParent = regexp.MustCompile(`^` + regexp.QuoteMeta(parentDir+"/") + `.+`)
	}
	return primary, fallbackParent
}

func (e *ScoutEngine) fetchDetailBatch(
	oboCtx, tctx context.Context,
	src *ScoutSource,
	itemRepo *pform.TenantRepo[ScoutItem],
	candidates []string,
	maxItems, dailyLimit int,
	res *SourceRunResult,
) error {
	for _, candidateURL := range candidates {
		if res.NewItems >= maxItems {
			break
		}
		canonCandidate := canonicalizeURLString(candidateURL)
		if itemExists(tctx, itemRepo, canonCandidate) {
			res.SkippedExisting++
			continue
		}

		doc, err := e.FetchAndExtract(oboCtx, FetchOptions{
			TargetURL:         candidateURL,
			TenantID:          src.TenantID,
			RenderMode:        src.RenderMode,
			WaitSelector:      src.WaitSelector,
			CaptureAPIPattern: src.CaptureAPIPattern,
			ExtractRules:      src.ExtractRules,
			RespectRobots:     src.RespectRobots,
			DailyLimit:        dailyLimit,
		})
		if err != nil {
			var cbe *ComplianceBlockError
			if errors.As(err, &cbe) {
				if cbe.Status == "daily_quota_exceeded" && res.NewItems > 0 {
					// Polite daily quota reached mid-batch: keep already ingested items and stop fetching further pages.
					break
				}
				return err
			}
			continue
		}
		if doc == nil {
			continue
		}
		if doc.CanonicalURL == "" {
			doc.CanonicalURL = canonCandidate
		}
		if itemExists(tctx, itemRepo, doc.CanonicalURL) {
			res.SkippedExisting++
			continue
		}

		item, outcome, pErr := e.persistItem(oboCtx, tctx, itemRepo, src, doc)
		if pErr != nil {
			return pErr
		}
		if outcome != persistInserted {
			res.countSkip(outcome)
			continue
		}
		res.NewItems++
		if item.RagSynced {
			res.RagSyncedCount++
		}
		if src.ArchiveImages && len(item.Images) > 0 {
			res.ArchivedImages++
		}
		res.Items = append(res.Items, *item)
	}
	return nil
}

func itemExists(tctx context.Context, itemRepo *pform.TenantRepo[ScoutItem], canonicalURL string) bool {
	if canonicalURL == "" {
		return false
	}
	existing, err := itemRepo.FirstWhere(tctx, "canonical_url = ?", canonicalURL)
	return err == nil && existing != nil && existing.ID > 0
}

// persistOutcome describes why persistItem did or did not insert a new item.
type persistOutcome int

const (
	persistSkippedURL     persistOutcome = iota // canonical URL already ingested (or empty)
	persistSkippedContent                       // same non-empty content hash already ingested (cross-source dedupe)
	persistInserted
)

func (res *SourceRunResult) countSkip(outcome persistOutcome) {
	if outcome == persistSkippedContent {
		res.SkippedDuplicates++
		return
	}
	res.SkippedExisting++
}

// itemContentHash is the dedupe fingerprint stored in content_hash. It hashes the final item title and
// Clean Markdown (same formula as ExtractReadable). Empty bodies keep the extractor hash but never dedupe.
func itemContentHash(title string, doc *ReadableDocument) (hash string, dedupable bool) {
	if strings.TrimSpace(doc.Markdown) == "" {
		return doc.ContentHash, false
	}
	return hashContent(title + "\n" + doc.Markdown), true
}

// persistAndSinkItem is the v0.1 compatible wrapper: inserted == false for any skip reason.
func (e *ScoutEngine) persistAndSinkItem(
	oboCtx, tctx context.Context,
	itemRepo *pform.TenantRepo[ScoutItem],
	src *ScoutSource,
	doc *ReadableDocument,
) (*ScoutItem, bool, error) {
	item, outcome, err := e.persistItem(oboCtx, tctx, itemRepo, src, doc)
	if err != nil || outcome != persistInserted {
		return nil, false, err
	}
	return item, true, nil
}

// persistItem dedupes (canonical URL, then tenant-wide content hash), stores keyword matches and lang,
// inserts the item and runs ecosystem sinks. On skip it returns the already existing item when known.
func (e *ScoutEngine) persistItem(
	oboCtx, tctx context.Context,
	itemRepo *pform.TenantRepo[ScoutItem],
	src *ScoutSource,
	doc *ReadableDocument,
) (*ScoutItem, persistOutcome, error) {
	canonURL := canonicalizeURLString(doc.CanonicalURL)
	if canonURL == "" {
		return nil, persistSkippedURL, nil
	}
	if existing, err := itemRepo.FirstWhere(tctx, "canonical_url = ?", canonURL); err == nil && existing != nil && existing.ID > 0 {
		return existing, persistSkippedURL, nil
	}

	title := strings.TrimSpace(doc.Title)
	if title == "" {
		title = canonURL
	}
	contentHash, dedupable := itemContentHash(title, doc)
	if dedupable && contentHash != "" {
		if existing, err := itemRepo.FirstWhere(tctx, "content_hash = ?", contentHash); err == nil && existing != nil && existing.ID > 0 {
			return existing, persistSkippedContent, nil
		}
	}
	extractedBytes, _ := json.Marshal(nonNilMap(doc.Extracted))
	imagesBytes, _ := json.Marshal(nonNilStrings(doc.Images))

	var sourceID int64
	var sourceName string
	var ragCollectionID int64
	var archiveImages bool
	var keywords, tags []string
	var lang string
	if src != nil {
		tags = src.Tags
		sourceID = src.ID
		sourceName = src.Name
		ragCollectionID = src.RagCollectionID
		archiveImages = src.ArchiveImages
		keywords = src.Keywords
		lang = src.Lang
	}
	if lang == "" {
		lang = detectLang(title + "\n" + doc.Markdown)
	}
	matched := matchKeywords(keywords, title, doc.Markdown)

	item := &ScoutItem{
		TenantID:            0, // Stamped from tctx by TenantRepo.Create
		SourceID:            sourceID,
		SourceName:          sourceName,
		CanonicalURL:        canonURL,
		Title:               title,
		Author:              doc.Author,
		Summary:             doc.Summary,
		Markdown:            doc.Markdown,
		ExtractedJSON:       string(extractedBytes),
		ImagesJSON:          string(imagesBytes),
		ContentHash:         contentHash,
		RagSynced:           false,
		PublishedAt:         doc.PublishedAt,
		CreatedAt:           time.Now().UTC(),
		Lang:                lang,
		MatchedKeywordsJSON: encodeStringList(matched),
	}

	if err := itemRepo.Create(tctx, item); err != nil {
		// Unique constraint race guard across replicas
		if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil, persistSkippedURL, nil
		}
		return nil, persistSkippedURL, err
	}
	item.Tags = nonNilStrings(tags)
	hydrateItem(item)

	// Ecosystem Sink 1: Auto-ingest Clean Markdown into svc-rag Collection (optional sibling, 3s short timeout)
	if ragCollectionID > 0 && e.pfc != nil && strings.TrimSpace(item.Markdown) != "" {
		ragCtx, ragCancel := context.WithTimeout(oboCtx, 3*time.Second)
		ragErr := e.pfc.DoJSON(
			ragCtx,
			http.MethodPost,
			fmt.Sprintf("/api/rag/collections/%d/documents", ragCollectionID),
			map[string]any{
				"title":     item.Title,
				"content":   item.Markdown,
				"sourceUrl": item.CanonicalURL,
			},
			nil,
		)
		ragCancel()
		if ragErr == nil {
			item.RagSynced = true
			_ = itemRepo.Updates(tctx, item.ID, map[string]any{"rag_synced": true})
		}
	}

	// Ecosystem Sink 2: Dispatch primary image to svc-io /api/io/fetch-url (optional sibling, 3s short timeout)
	if archiveImages && len(item.Images) > 0 && e.pfc != nil {
		ioCtx, ioCancel := context.WithTimeout(oboCtx, 3*time.Second)
		_ = e.pfc.DoJSON(
			ioCtx,
			http.MethodPost,
			"/api/io/fetch-url",
			map[string]any{
				"sourceUrl": item.Images[0],
				"filename":  deriveImageFilename(item.Images[0], item.ID),
			},
			nil,
		)
		ioCancel()
	}

	return item, persistInserted, nil
}

func deriveImageFilename(rawImgURL string, itemID int64) string {
	u, err := url.Parse(rawImgURL)
	if err == nil {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." && strings.Contains(base, ".") {
			return fmt.Sprintf("scout_%d_%s", itemID, base)
		}
	}
	return fmt.Sprintf("scout_%d_cover.jpg", itemID)
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
