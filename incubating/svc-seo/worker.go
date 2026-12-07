package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const defaultMaxDeliveryAttempts = 6

func channelAllowed(filter []string, ch string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, item := range filter {
		if strings.EqualFold(item, ch) {
			return true
		}
	}
	return false
}

// enqueueURLDeliveries plans and persists URL indexing / OG scrape / Relay deliveries for site.
func (s *server) enqueueURLDeliveries(ctx context.Context, site *SeoSite, urls []string, action string, channels []string) ([]SeoDelivery, error) {
	now := time.Now().UTC()
	site.Hydrate()

	var planned []SeoDelivery

	if site.Mode == ModeRelay {
		up := URLDeliveryPayload{
			Action:   action,
			URLs:     urls,
			Channels: channels,
		}
		raw, _ := json.Marshal(up)
		dedup := "relay-url-" + sha256Hex(action+"|"+strings.Join(urls, "\n")+"|"+fmt.Sprintf("%d", now.Unix()/10))[:24]
		planned = append(planned, SeoDelivery{
			TenantID:    site.TenantID,
			SiteID:      site.ID,
			SiteKey:     site.SiteKey,
			Kind:        KindURL,
			Channel:     ChannelHubRelay,
			DedupKey:    dedup,
			EventName:   action,
			TargetURL:   urls[0],
			PayloadJSON: pform.RawJSON(raw),
			Status:      StatusQueued,
			MaxAttempts: defaultMaxDeliveryAttempts,
			NextRunAt:   now,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		return s.insertPlannedDeliveries(ctx, site.TenantID, planned)
	}

	// Hub Mode:
	// 1) IndexNow (grouped by hostname for batch efficiency)
	if site.IndexNowEnabled && action != ActionSitemapPing && channelAllowed(channels, ChannelIndexNow) {
		byHost := make(map[string][]string)
		var hostOrder []string
		for _, uStr := range urls {
			u, err := url.Parse(uStr)
			if err != nil || u.Hostname() == "" {
				continue
			}
			h := strings.ToLower(u.Hostname())
			if _, exists := byHost[h]; !exists {
				hostOrder = append(hostOrder, h)
			}
			byHost[h] = append(byHost[h], uStr)
		}
		sort.Strings(hostOrder)
		for _, h := range hostOrder {
			list := byHost[h]
			keyLoc := site.IndexNowKeyLocation
			if keyLoc == "" {
				keyLoc = fmt.Sprintf("https://%s/api/seo/public/indexnow/%s.txt", h, site.IndexNowKey)
			}
			up := URLDeliveryPayload{
				Action:      action,
				URLs:        list,
				Host:        h,
				KeyLocation: keyLoc,
			}
			raw, _ := json.Marshal(up)
			dedup := "inow-" + sha256Hex(h+"|"+action+"|"+strings.Join(list, "\n")+"|"+fmt.Sprintf("%d", now.Unix()/10))[:24]
			planned = append(planned, SeoDelivery{
				TenantID:    site.TenantID,
				SiteID:      site.ID,
				SiteKey:     site.SiteKey,
				Kind:        KindURL,
				Channel:     ChannelIndexNow,
				DedupKey:    dedup,
				EventName:   action,
				TargetURL:   list[0],
				PayloadJSON: pform.RawJSON(raw),
				Status:      StatusQueued,
				MaxAttempts: defaultMaxDeliveryAttempts,
				NextRunAt:   now,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
		}
	}

	// 2) Google Indexing API v3 / Search Console Sitemap Ping
	if site.GoogleIndexingEnabled && channelAllowed(channels, ChannelGoogleIndexing) {
		for _, uStr := range urls {
			up := URLDeliveryPayload{
				Action: action,
				URLs:   []string{uStr},
			}
			raw, _ := json.Marshal(up)
			dedup := "gidx-" + sha256Hex(action+"|"+uStr+"|"+fmt.Sprintf("%d", now.Unix()/10))[:24]
			planned = append(planned, SeoDelivery{
				TenantID:    site.TenantID,
				SiteID:      site.ID,
				SiteKey:     site.SiteKey,
				Kind:        KindURL,
				Channel:     ChannelGoogleIndexing,
				DedupKey:    dedup,
				EventName:   action,
				TargetURL:   uStr,
				PayloadJSON: pform.RawJSON(raw),
				Status:      StatusQueued,
				MaxAttempts: defaultMaxDeliveryAttempts,
				NextRunAt:   now,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
		}
	}

	// 3) Facebook / Meta Graph OpenGraph Scrape
	if site.FBScrapeEnabled && action != ActionURLDeleted && action != ActionSitemapPing && channelAllowed(channels, ChannelFBScrape) {
		for _, uStr := range urls {
			up := URLDeliveryPayload{
				Action: action,
				URLs:   []string{uStr},
			}
			raw, _ := json.Marshal(up)
			dedup := "fbog-" + sha256Hex(uStr+"|"+fmt.Sprintf("%d", now.Unix()/10))[:24]
			planned = append(planned, SeoDelivery{
				TenantID:    site.TenantID,
				SiteID:      site.ID,
				SiteKey:     site.SiteKey,
				Kind:        KindURL,
				Channel:     ChannelFBScrape,
				DedupKey:    dedup,
				EventName:   action,
				TargetURL:   uStr,
				PayloadJSON: pform.RawJSON(raw),
				Status:      StatusQueued,
				MaxAttempts: defaultMaxDeliveryAttempts,
				NextRunAt:   now,
				CreatedAt:   now,
				UpdatedAt:   now,
			})
		}
	}

	return s.insertPlannedDeliveries(ctx, site.TenantID, planned)
}

// enqueueConversionDeliveries plans and persists zero-PII CAPI / Relay / svc-ads mirror tasks.
func (s *server) enqueueConversionDeliveries(ctx context.Context, site *SeoSite, p ConversionPayload) ([]SeoDelivery, error) {
	now := time.Now().UTC()
	site.Hydrate()

	rawPayload, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}

	dedupBase := p.EventID
	if strings.EqualFold(p.Event, "purchase") && p.OrderNo != "" {
		dedupBase = "purchase:" + p.OrderNo
	}
	evLower := strings.ToLower(strings.TrimSpace(p.Event))
	isTelemetryOnly := telemetryOnlyEvents[evLower]
	explicitChannels := len(p.Channels) > 0

	makeRow := func(ch string) SeoDelivery {
		return SeoDelivery{
			TenantID:    site.TenantID,
			SiteID:      site.ID,
			SiteKey:     site.SiteKey,
			Kind:        KindConversion,
			Channel:     ch,
			DedupKey:    dedupBase,
			EventName:   p.Event,
			TargetURL:   p.PageURL,
			OrderNo:     p.OrderNo,
			PayloadJSON: pform.RawJSON(rawPayload),
			Status:      StatusQueued,
			MaxAttempts: defaultMaxDeliveryAttempts,
			NextRunAt:   now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
	}

	var planned []SeoDelivery

	if site.Mode == ModeRelay {
		planned = append(planned, makeRow(ChannelHubRelay))
		return s.insertPlannedDeliveries(ctx, site.TenantID, planned)
	}

	// Hub Mode:
	// 1) Google GA4 Measurement Protocol
	if site.GA4Enabled && channelAllowed(p.Channels, ChannelGoogleMP) && (!isTelemetryOnly || explicitChannels) {
		planned = append(planned, makeRow(ChannelGoogleMP))
	}

	// 2) Google Ads Data Manager (requires ad click identifier or hashed email/phone)
	hasGoogleSignal := p.Gclid != "" || p.Gbraid != "" || p.Wbraid != "" || p.EmailHash != "" || p.PhoneHash != ""
	if site.GoogleAdsEnabled && channelAllowed(p.Channels, ChannelGoogleAds) &&
		((!isTelemetryOnly && evLower != "page_view" && hasGoogleSignal) || explicitChannels) {
		planned = append(planned, makeRow(ChannelGoogleAds))
	}

	// 3) Bing / Microsoft Ads UET CAPI
	if site.BingCAPIEnabled && channelAllowed(p.Channels, ChannelBingCAPI) && (!isTelemetryOnly || explicitChannels) {
		planned = append(planned, makeRow(ChannelBingCAPI))
	}

	// 4) Facebook / Meta Conversions API
	if site.FBCAPIEnabled && channelAllowed(p.Channels, ChannelFBCAPI) && (!isTelemetryOnly || explicitChannels) {
		planned = append(planned, makeRow(ChannelFBCAPI))
	}

	// 5) Seamless svc-ads (ads.mmom.com) Mirror (accepts purchase + all 50 funnel/step/dwell events!)
	if site.AdsMirrorEnabled && channelAllowed(p.Channels, ChannelAdsMirror) {
		if evLower == "purchase" || svcAdsTrackAllowlist[evLower] {
			planned = append(planned, makeRow(ChannelAdsMirror))
		}
	}

	return s.insertPlannedDeliveries(ctx, site.TenantID, planned)
}

func (s *server) insertPlannedDeliveries(ctx context.Context, tenantID int, planned []SeoDelivery) ([]SeoDelivery, error) {
	if len(planned) == 0 {
		return []SeoDelivery{}, nil
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	out := make([]SeoDelivery, 0, len(planned))
	for i := range planned {
		row := planned[i]
		if err := s.deliveries.Create(tctx, &row); err != nil {
			if pform.IsUniqueViolation(err) {
				if existing, fErr := s.deliveries.FirstWhere(tctx,
					"site_id = ? AND channel = ? AND dedup_key = ?",
					row.SiteID, row.Channel, row.DedupKey); fErr == nil && existing != nil {
					out = append(out, *existing)
					continue
				}
			}
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

func retryBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return 30 * time.Second
	}
	shift := attempts - 1
	if shift > 8 {
		shift = 8
	}
	d := (30 * time.Second) << uint(shift)
	if d > 2*time.Hour {
		return 2 * time.Hour
	}
	return d
}

// executeDeliveries executes a slice of deliveries immediately and persists updated status/HTTP codes.
func (s *server) executeDeliveries(ctx context.Context, rows []SeoDelivery) []SeoDelivery {
	if len(rows) == 0 {
		return rows
	}
	siteCache := make(map[int64]*SeoSite)
	out := make([]SeoDelivery, 0, len(rows))

	for _, d := range rows {
		if d.Status == StatusSuccess || d.Status == StatusSkipped {
			out = append(out, d)
			continue
		}
		site, ok := siteCache[d.SiteID]
		if !ok {
			st, err := s.globalSites.Find(ctx, d.SiteID)
			if err == nil && st != nil {
				st.Hydrate()
				site = st
			}
			siteCache[d.SiteID] = site
		}

		dCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		res, err := s.dispatchOneDelivery(dCtx, site, &d)
		cancel()

		now := time.Now().UTC()
		d.Attempts++
		d.HTTPStatus = res.HTTPStatus
		if res.ExternalID != "" {
			d.ExternalID = res.ExternalID
		}
		d.UpdatedAt = now

		if err == nil {
			d.Status = StatusSuccess
			d.Note = clipStr(res.Note, 300)
			d.DeliveredAt = &now
		} else {
			d.Note = clipStr(err.Error(), 300)
			var perm permanentDeliveryError
			if errors.As(err, &perm) || d.Attempts >= max(d.MaxAttempts, 1) {
				d.Status = StatusFailed
			} else {
				d.Status = StatusRetry
				d.NextRunAt = now.Add(retryBackoff(d.Attempts))
			}
		}

		updates := map[string]any{
			"status":       d.Status,
			"attempts":     d.Attempts,
			"http_status":  d.HTTPStatus,
			"external_id":  d.ExternalID,
			"note":         d.Note,
			"next_run_at":  d.NextRunAt,
			"delivered_at": d.DeliveredAt,
			"updated_at":   d.UpdatedAt,
		}
		tctx := pform.WithTenantID(ctx, d.TenantID)
		_ = s.deliveries.Updates(tctx, d.ID, updates)
		out = append(out, d)
	}
	return out
}

// processTenantQueue runs pending/retry deliveries for a specific tenant (used by POST /api/seo/deliveries/run).
func (s *server) processTenantQueue(ctx context.Context, tenantID int, limit int, includeFutureRetry bool) ([]SeoDelivery, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	now := time.Now().UTC()
	tctx := pform.WithTenantID(ctx, tenantID)
	due, err := s.deliveries.All(tctx, func(q *gorm.DB) *gorm.DB {
		q = q.Where("status IN ?", []string{StatusQueued, StatusRetry})
		if !includeFutureRetry {
			q = q.Where("next_run_at <= ?", now)
		}
		return q.Order("id ASC").Limit(limit)
	})
	if err != nil {
		return nil, err
	}
	return s.executeDeliveries(ctx, due), nil
}

// processGlobalDue runs due deliveries across all tenants in the background worker.
func (s *server) processGlobalDue(ctx context.Context, limit int) {
	if limit <= 0 {
		limit = 40
	}
	now := time.Now().UTC()
	due, err := s.globalDeliveries.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("status IN ? AND next_run_at <= ?", []string{StatusQueued, StatusRetry}, now).
			Order("next_run_at ASC, id ASC").
			Limit(limit)
	})
	if err != nil || len(due) == 0 {
		return
	}
	_ = s.executeDeliveries(ctx, due)
}

func (s *server) startWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	s.workerActive.Store(true)
	go func() {
		defer s.workerActive.Store(false)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.wakeCh:
				s.processGlobalDue(ctx, 40)
			case <-ticker.C:
				s.processGlobalDue(ctx, 40)
			}
		}
	}()
}

func (s *server) notifyWorker() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}
