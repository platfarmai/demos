package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var sessionErrorEvents = map[string]bool{
	"js_error":                  true,
	"unhandled_rejection":       true,
	"resource_error":            true,
	"api_error":                 true,
	"checkout_failed":           true,
	"catalog_load_failed":       true,
	"catalog_load_final_failed": true,
}

// SessionSummary aggregates a single customer's visit & conversion journey.
type SessionSummary struct {
	SessionID      string  `json:"session_id"`
	VisitorID      string  `json:"visitor_id"`
	SiteKey        string  `json:"site_key"`
	EntryPath      string  `json:"entry_path"`
	ExitPath       string  `json:"exit_path"`
	ClickSrc       string  `json:"click_src"`
	ClickID        string  `json:"click_id,omitempty"`
	UTMSource      string  `json:"utm_source"`
	UTMMedium      string  `json:"utm_medium,omitempty"`
	UTMCampaign    string  `json:"utm_campaign"`
	StepsCount     int     `json:"steps_count"`
	RawEventsCount int     `json:"raw_events_count"`
	TotalDwellMS   int64   `json:"total_dwell_ms"`
	MaxScrollPct   int64   `json:"max_scroll_pct"`
	HasError       bool    `json:"has_error"`
	Converted      bool    `json:"converted"`
	Stage          string  `json:"stage"`
	OrderNo        string  `json:"order_no"`
	Revenue        float64 `json:"revenue"`
	Currency       string  `json:"currency"`
	StartedMS      int64   `json:"started_ms"`
	LastSeenMS     int64   `json:"last_seen_ms"`
}

// SessionTimelineStep represents one ordered customer step with page_exit dwell_ms merged cleanly.
type SessionTimelineStep struct {
	StepNo            int            `json:"step_no"`
	StepSeq           int64          `json:"step_seq"`
	Event             string         `json:"event"`
	Path              string         `json:"path"`
	FromPath          string         `json:"from_path,omitempty"`
	DwellMS           int64          `json:"dwell_ms"`
	DwellMSSinceEnter int64          `json:"dwell_ms_since_enter,omitempty"`
	ScrollPct         int64          `json:"scroll_pct"`
	ClickSrc          string         `json:"click_src,omitempty"`
	OrderNo           string         `json:"order_no,omitempty"`
	Value             float64        `json:"value,omitempty"`
	Currency          string         `json:"currency,omitempty"`
	Props             map[string]any `json:"props,omitempty"`
	OccurredMS        int64          `json:"occurred_ms"`
}

// recordSessionStep persists a zero-PII customer step into seo_session_steps.
func (s *server) recordSessionStep(ctx context.Context, site *SeoSite, p ConversionPayload) error {
	if site == nil || s.sessionSteps == nil {
		return nil
	}
	tctx := pform.WithTenantID(ctx, site.TenantID)

	sessionID := strings.TrimSpace(p.SessionID)
	if sessionID == "" && p.VisitorID != "" {
		// Link server-side purchase/conversion without session_id to visitor's latest active session within 24h
		cutoff := p.OccurredMS - (24 * time.Hour).Milliseconds()
		if recent, err := s.sessionSteps.FirstWhere(tctx,
			"site_key = ? AND visitor_id = ? AND occurred_ms >= ?",
			site.SiteKey, p.VisitorID, cutoff); err == nil && recent != nil && recent.SessionID != "" {
			sessionID = recent.SessionID
		}
	}
	if sessionID == "" {
		sessionID = firstNonEmpty(p.VisitorID, p.OrderNo, p.EventID)
	}
	if sessionID == "" {
		return nil
	}

	propsBytes := []byte("{}")
	if len(p.Props) > 0 {
		if encoded, err := json.Marshal(p.Props); err == nil {
			propsBytes = encoded
		}
	}

	pathVal := p.Path
	if pathVal == "" {
		pathVal = "/"
	}

	row := SEOSessionStep{
		TenantID:    site.TenantID,
		SiteKey:     site.SiteKey,
		EventID:     p.EventID,
		SessionID:   clipStr(sessionID, 64),
		VisitorID:   clipStr(p.VisitorID, 64),
		StepSeq:     p.StepSeq,
		Event:       p.Event,
		Path:        pathVal,
		FromPath:    p.FromPath,
		DwellMS:     p.DwellMS,
		ScrollPct:   p.ScrollPct,
		ClickSrc:    p.ClickSrc,
		ClickID:     p.ClickID,
		UTMSource:   p.UTMSource,
		UTMMedium:   p.UTMMedium,
		UTMCampaign: p.UTMCampaign,
		OrderNo:     p.OrderNo,
		Value:       p.Value,
		Currency:    p.Currency,
		PropsJSON:   pform.RawJSON(propsBytes),
		OccurredMS:  p.OccurredMS,
		CreatedAt:   time.Now().UTC(),
	}
	if err := s.sessionSteps.Create(tctx, &row); err != nil {
		if pform.IsUniqueViolation(err) {
			return nil
		}
		return err
	}
	return nil
}

func sortSessionSteps(steps []SEOSessionStep) {
	sort.SliceStable(steps, func(i, j int) bool {
		a, b := steps[i], steps[j]
		if a.StepSeq > 0 && b.StepSeq > 0 && a.StepSeq != b.StepSeq {
			return a.StepSeq < b.StepSeq
		}
		if a.OccurredMS != b.OccurredMS {
			return a.OccurredMS < b.OccurredMS
		}
		if a.StepSeq != b.StepSeq {
			return a.StepSeq < b.StepSeq
		}
		return a.ID < b.ID
	})
}

// buildSessionDetail orders raw steps, merges page_exit dwell_ms & scroll_pct onto the matching
// active path step, and computes accurate non-double-counted total_dwell_ms & funnel stage.
func buildSessionDetail(raw []SEOSessionStep) (SessionSummary, []SessionTimelineStep) {
	if len(raw) == 0 {
		return SessionSummary{}, []SessionTimelineStep{}
	}
	steps := append([]SEOSessionStep(nil), raw...)
	sortSessionSteps(steps)

	summary := SessionSummary{
		SessionID:      steps[0].SessionID,
		SiteKey:        steps[0].SiteKey,
		Currency:       "USD",
		RawEventsCount: len(steps),
		StartedMS:      steps[0].OccurredMS,
		LastSeenMS:     steps[0].OccurredMS,
	}

	timeline := make([]SessionTimelineStep, 0, len(steps))

	type pathSegment struct {
		path           string
		anchorIdx      int
		maxExitDwellMS int64
		maxSinceEnter  int64
	}
	var segments []pathSegment
	curSegIdx := -1

	var hasViewItem, hasCart, hasCheckout bool

	for _, st := range steps {
		if st.OccurredMS < summary.StartedMS {
			summary.StartedMS = st.OccurredMS
		}
		if st.OccurredMS > summary.LastSeenMS {
			summary.LastSeenMS = st.OccurredMS
		}
		if summary.VisitorID == "" && st.VisitorID != "" {
			summary.VisitorID = st.VisitorID
		}
		if summary.EntryPath == "" && st.Path != "" {
			summary.EntryPath = st.Path
		}
		if st.Path != "" {
			summary.ExitPath = st.Path
		}
		if summary.ClickSrc == "" && st.ClickSrc != "" {
			summary.ClickSrc = st.ClickSrc
			summary.ClickID = st.ClickID
		}
		if summary.UTMSource == "" && st.UTMSource != "" {
			summary.UTMSource = st.UTMSource
		}
		if summary.UTMMedium == "" && st.UTMMedium != "" {
			summary.UTMMedium = st.UTMMedium
		}
		if summary.UTMCampaign == "" && st.UTMCampaign != "" {
			summary.UTMCampaign = st.UTMCampaign
		}
		if st.ScrollPct > summary.MaxScrollPct {
			summary.MaxScrollPct = st.ScrollPct
		}

		evLower := strings.ToLower(strings.TrimSpace(st.Event))
		if sessionErrorEvents[evLower] {
			summary.HasError = true
		}
		switch evLower {
		case "view_item", "select_item", "product_click":
			hasViewItem = true
		case "add_to_cart", "buy_now_click":
			hasCart = true
		case "begin_checkout", "add_payment_info", "payment_submit":
			hasCheckout = true
		case "purchase":
			summary.Converted = true
			if st.OrderNo != "" {
				summary.OrderNo = st.OrderNo
			}
			if st.Value > 0 {
				summary.Revenue += st.Value
			}
			if len(st.Currency) == 3 {
				summary.Currency = st.Currency
			}
		}

		var props map[string]any
		if len(st.PropsJSON) > 0 {
			_ = json.Unmarshal(st.PropsJSON, &props)
		}
		sinceEnter, _ := extractInt64Prop(props, "dwell_ms_since_enter")
		if maxSc, ok := extractInt64Prop(props, "max_scroll"); ok && maxSc > summary.MaxScrollPct {
			summary.MaxScrollPct = maxSc
		}

		// Start a new contiguous path visit segment when path changes or on explicit page_view
		if curSegIdx < 0 || segments[curSegIdx].path != st.Path || (evLower == "page_view" && segments[curSegIdx].anchorIdx >= 0 && timeline[segments[curSegIdx].anchorIdx].Event == "page_view") {
			segments = append(segments, pathSegment{
				path:      st.Path,
				anchorIdx: -1,
			})
			curSegIdx = len(segments) - 1
		}
		seg := &segments[curSegIdx]
		if sinceEnter > seg.maxSinceEnter {
			seg.maxSinceEnter = sinceEnter
		}

		if evLower == "page_exit" {
			dwell := st.DwellMS
			if dwell <= 0 {
				if dProp, ok := extractInt64Prop(props, "dwell_ms"); ok && dProp > 0 {
					dwell = dProp
				}
			}
			if dwell > seg.maxExitDwellMS {
				seg.maxExitDwellMS = dwell
			}
			// Merge page_exit dwell_ms & scroll_pct cleanly onto the active path's anchor step!
			if seg.anchorIdx >= 0 && seg.anchorIdx < len(timeline) {
				anchor := &timeline[seg.anchorIdx]
				if dwell > anchor.DwellMS {
					anchor.DwellMS = dwell
				}
				if st.ScrollPct > anchor.ScrollPct {
					anchor.ScrollPct = st.ScrollPct
				}
				if anchor.FromPath == "" && st.FromPath != "" {
					anchor.FromPath = st.FromPath
				}
				continue
			}
		}

		item := SessionTimelineStep{
			StepNo:            len(timeline) + 1,
			StepSeq:           st.StepSeq,
			Event:             st.Event,
			Path:              st.Path,
			FromPath:          st.FromPath,
			DwellMS:           st.DwellMS,
			DwellMSSinceEnter: sinceEnter,
			ScrollPct:         st.ScrollPct,
			ClickSrc:          st.ClickSrc,
			OrderNo:           st.OrderNo,
			Value:             st.Value,
			Currency:          st.Currency,
			Props:             props,
			OccurredMS:        st.OccurredMS,
		}
		timeline = append(timeline, item)
		if seg.anchorIdx < 0 || evLower == "page_view" {
			seg.anchorIdx = len(timeline) - 1
		}
	}

	var totalDwell int64
	for _, seg := range segments {
		segDwell := seg.maxExitDwellMS
		if segDwell <= 0 && seg.maxSinceEnter > 0 {
			segDwell = seg.maxSinceEnter
			if seg.anchorIdx >= 0 && seg.anchorIdx < len(timeline) && timeline[seg.anchorIdx].DwellMS == 0 {
				timeline[seg.anchorIdx].DwellMS = segDwell
			}
		}
		totalDwell += segDwell
	}

	if summary.UTMSource == "" && summary.ClickSrc != "" {
		switch summary.ClickSrc {
		case "gclid", "gbraid", "wbraid":
			summary.UTMSource = "google"
		case "msclkid":
			summary.UTMSource = "bing"
		case "fbclid":
			summary.UTMSource = "facebook"
		case "ttclid":
			summary.UTMSource = "tiktok"
		}
	}

	summary.TotalDwellMS = totalDwell
	summary.StepsCount = len(timeline)

	switch {
	case summary.Converted:
		summary.Stage = "converted"
	case hasCheckout || strings.Contains(strings.ToLower(summary.ExitPath), "checkout"):
		summary.Stage = "checkout_abandon"
	case hasCart:
		summary.Stage = "cart_abandon"
	case hasViewItem || summary.StepsCount > 1 || summary.TotalDwellMS >= 8000:
		summary.Stage = "browsed"
	default:
		summary.Stage = "bounced"
	}

	return summary, timeline
}

func (s *server) loadRecentSessions(ctx context.Context, tenantID int, siteKey, clickSrcFilter, convertedFilter string, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}

	candidateCap := limit
	if clickSrcFilter != "" || convertedFilter != "" {
		candidateCap = max(limit*6, 240)
	}

	type sessKeyRow struct {
		SiteKey   string `gorm:"column:site_key"`
		SessionID string `gorm:"column:session_id"`
		LastMS    int64  `gorm:"column:last_ms"`
	}
	q := s.db.WithContext(ctx).
		Table(pform.TableName("seo_session_steps")).
		Select("site_key, session_id, MAX(occurred_ms) AS last_ms").
		Where("tenant_id = ?", tenantID)
	if sk := strings.ToLower(strings.TrimSpace(siteKey)); sk != "" {
		q = q.Where("site_key = ?", sk)
	}
	var cand []sessKeyRow
	if err := q.Group("site_key, session_id").
		Order("last_ms DESC").
		Limit(candidateCap).
		Scan(&cand).Error; err != nil {
		return nil, err
	}
	if len(cand) == 0 {
		return []SessionSummary{}, nil
	}

	sessIDs := make([]string, 0, len(cand))
	seenSID := make(map[string]bool, len(cand))
	for _, c := range cand {
		if !seenSID[c.SessionID] {
			seenSID[c.SessionID] = true
			sessIDs = append(sessIDs, c.SessionID)
		}
	}

	tctx := pform.WithTenantID(ctx, tenantID)
	allSteps, err := s.sessionSteps.All(tctx, func(db *gorm.DB) *gorm.DB {
		db = db.Where("session_id IN ?", sessIDs)
		if sk := strings.ToLower(strings.TrimSpace(siteKey)); sk != "" {
			db = db.Where("site_key = ?", sk)
		}
		return db.Order("occurred_ms ASC, id ASC")
	})
	if err != nil {
		return nil, err
	}

	grouped := make(map[string][]SEOSessionStep, len(cand))
	for _, st := range allSteps {
		k := st.SiteKey + "\x00" + st.SessionID
		grouped[k] = append(grouped[k], st)
	}

	clickFilter := strings.ToLower(strings.TrimSpace(clickSrcFilter))
	convFilter := strings.ToLower(strings.TrimSpace(convertedFilter))

	out := make([]SessionSummary, 0, min(len(cand), limit))
	for _, c := range cand {
		rows := grouped[c.SiteKey+"\x00"+c.SessionID]
		if len(rows) == 0 {
			continue
		}
		sum, _ := buildSessionDetail(rows)

		if clickFilter != "" {
			switch clickFilter {
			case "paid":
				if sum.ClickSrc == "" {
					continue
				}
			case "organic":
				if sum.ClickSrc != "" {
					continue
				}
			default:
				if !strings.EqualFold(sum.ClickSrc, clickFilter) {
					continue
				}
			}
		}
		if convFilter != "" {
			wantConv := convFilter == "true" || convFilter == "1" || convFilter == "yes"
			if sum.Converted != wantConv {
				continue
			}
		}

		out = append(out, sum)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *server) loadSingleSessionSteps(ctx context.Context, tenantID int, sessionID, siteKey string) ([]SEOSessionStep, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	return s.sessionSteps.All(tctx, func(q *gorm.DB) *gorm.DB {
		q = q.Where("session_id = ?", sessionID)
		if sk := strings.ToLower(strings.TrimSpace(siteKey)); sk != "" {
			q = q.Where("site_key = ?", sk)
		}
		return q.Order("occurred_ms ASC, id ASC")
	})
}

// GET /api/seo/sessions?site_key=&click_src=&converted=&limit=50
func (s *server) handleListSessions(c *gin.Context) {
	_, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	siteKey := firstNonEmpty(c.Query("site_key"), c.Query("siteKey"))
	clickSrc := firstNonEmpty(c.Query("click_src"), c.Query("clickSrc"))
	converted := c.Query("converted")
	limit, _ := strconv.Atoi(c.Query("limit"))

	list, err := s.loadRecentSessions(c.Request.Context(), tenantID, siteKey, clickSrc, converted, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query customer sessions"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"sessions": list,
		"total":    len(list),
	})
}

// GET /api/seo/sessions/:sessionId?site_key=
func (s *server) handleGetSessionTimeline(c *gin.Context) {
	_, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(c.Param("sessionId"))
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sessionId is required"})
		return
	}
	siteKey := firstNonEmpty(c.Query("site_key"), c.Query("siteKey"))

	rawSteps, err := s.loadSingleSessionSteps(c.Request.Context(), tenantID, sessionID, siteKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load session timeline"})
		return
	}
	if len(rawSteps) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	sortSessionSteps(rawSteps)
	summary, timeline := buildSessionDetail(rawSteps)

	c.JSON(http.StatusOK, gin.H{
		"summary":  summary,
		"timeline": timeline,
		"steps":    rawSteps,
	})
}

// ── AI Session Diagnosis (svc-ai) + Deterministic Heuristic Fallback ─────────

const sessionDiagnosisSystemPrompt = `你是资深数字营销与电商转化率优化（CRO）诊断专家。请根据输入的单客完整访问轨迹（含广告点击来源、每一步的真实前台活跃停留时长 dwell_ms、页面滚动深度 scroll_pct、交互事件与成交状态），输出简洁、专业、证据驱动的中文 Markdown 复盘诊断：

1. **流量来源与落地意图**：判断付费广告（Google gclid / Bing msclkid / Meta fbclid）或自然流量意图与落地页匹配度。
2. **逐页停留与犹豫点分析**：指出用户在哪个页面停留最久、哪个步骤犹豫或流失（引用具体路径、停留秒数与滚动深度）。
3. **技术与交互阻碍**：排查是否存在 JS 报错、接口失败或结账卡顿。
4. **根因结论与可执行优化建议**：给出 2~4 条可直接落地的产品/投放优化动作。
严禁编造输入数据中不存在的事实。`

func buildHeuristicSessionDiagnosis(sum SessionSummary, timeline []SessionTimelineStep) (analysis string, signals []string) {
	var (
		hasCart           bool
		hasCheckout       bool
		checkoutDwellMS   int64
		longestPath       string
		longestPathDwell  int64
		errorDescriptions []string
	)

	for _, st := range timeline {
		ev := strings.ToLower(st.Event)
		if st.DwellMS > longestPathDwell {
			longestPathDwell = st.DwellMS
			longestPath = st.Path
		}
		switch ev {
		case "add_to_cart", "buy_now_click":
			hasCart = true
		case "begin_checkout", "add_payment_info", "payment_submit":
			hasCheckout = true
		}
		if strings.Contains(strings.ToLower(st.Path), "checkout") || ev == "begin_checkout" {
			if st.DwellMS > checkoutDwellMS {
				checkoutDwellMS = st.DwellMS
			}
			if st.DwellMSSinceEnter > checkoutDwellMS {
				checkoutDwellMS = st.DwellMSSinceEnter
			}
		}
		if sessionErrorEvents[ev] {
			errorDescriptions = append(errorDescriptions, fmt.Sprintf("`%s` @ `%s`", st.Event, st.Path))
		}
	}

	channelDesc := "自然/直接访问流量"
	switch sum.ClickSrc {
	case "gclid", "gbraid", "wbraid":
		channelDesc = fmt.Sprintf("Google Ads 付费点击 (`%s`)", sum.ClickSrc)
		signals = append(signals, "paid_google")
	case "msclkid":
		channelDesc = "Bing / Microsoft Ads 付费点击 (`msclkid`)"
		signals = append(signals, "paid_bing")
	case "fbclid":
		channelDesc = "Meta / Facebook Ads 付费点击 (`fbclid`)"
		signals = append(signals, "paid_meta")
	case "ttclid":
		channelDesc = "TikTok Ads 付费点击 (`ttclid`)"
		signals = append(signals, "paid_tiktok")
	default:
		if sum.UTMSource != "" {
			channelDesc = fmt.Sprintf("UTM 归因流量 (`%s` / `%s`)", sum.UTMSource, firstNonEmpty(sum.UTMCampaign, "-"))
		}
	}

	var rootCause string
	var advice []string

	switch {
	case sum.HasError:
		signals = append(signals, "technical_friction")
		rootCause = fmt.Sprintf("会话期间捕获前端/接口异常（%s），技术故障极可能直接打断了客户操作链路。", strings.Join(errorDescriptions, "、"))
		advice = append(advice,
			"优先修复报错页面的脚本/接口异常，避免付费点击预算因技术报错白白损耗。",
			"在结账与商品加载失败处增加自动降级重试与客服快捷兜底入口。")

	case sum.Converted:
		signals = append(signals, "high_intent_converted")
		rootCause = fmt.Sprintf("高意向成交路径！客户从 `%s` 落地后历经 %d 个关键步骤、累计活跃停留 %.1fs 完成订单 `%s`（金额 %.2f %s）。",
			sum.EntryPath, sum.StepsCount, float64(sum.TotalDwellMS)/1000.0, firstNonEmpty(sum.OrderNo, "-"), sum.Revenue, sum.Currency)
		advice = append(advice,
			"将该成交会话对应的落地页路径与广告词组/受众信号回传广告平台（CAPI 已自动入队），放大同类高转化人群权重。",
			"保持当前落地页首屏价格与核心购买按钮路径简洁度。")

	case !sum.Converted && sum.TotalDwellMS < 5000 && sum.StepsCount <= 2:
		signals = append(signals, "fast_bounce")
		rootCause = fmt.Sprintf("秒跳流失（总活跃停留仅 %.1fs，最大滚动深度 %d%%）：客户落地 `%s` 后未发生深层交互即离开。",
			float64(sum.TotalDwellMS)/1000.0, sum.MaxScrollPct, sum.EntryPath)
		advice = append(advice,
			"核对广告文案承诺（价格/库存/游戏区服）与落地页首屏展示是否一致，消除预期落差。",
			"检查落地页在目标地区的首屏加载速度（LCP）与移动端首屏 CTA 可见性。")

	case !sum.Converted && (hasCheckout || checkoutDwellMS > 45000):
		signals = append(signals, "checkout_hesitation")
		hesSec := float64(max(checkoutDwellMS, sum.TotalDwellMS)) / 1000.0
		rootCause = fmt.Sprintf("结账页高意向犹豫弃单（结账环节活跃停留 %.1fs 仍未完成支付，流失于 `%s`）。", hesSec, sum.ExitPath)
		advice = append(advice,
			"排查结账页是否存在隐藏手续费、优惠码校验受阻或缺少客户常用本地支付方式。",
			"在结账停留超过 30 秒时展示履约时效担保（如极速发货/退款保障徽章）或在线客服浮窗。")

	case !sum.Converted && !hasCart && sum.MaxScrollPct >= 75 && sum.TotalDwellMS >= 10000:
		signals = append(signals, "deep_scroll_no_cart")
		rootCause = fmt.Sprintf("深度浏览未加购（活跃停留 %.1fs，页面滚动达 %d%%，但未触发加购/下单）。客户对内容有明确兴趣但缺乏临门一脚转化动力。",
			float64(sum.TotalDwellMS)/1000.0, sum.MaxScrollPct)
		advice = append(advice,
			"在长页面滚动过程中增加吸底/悬浮「立即购买 / 加入购物车」快捷栏与规格速选。",
			"强化页面中下部的真实买家评价、库存状态与价格竞争力对比。")

	case !sum.Converted && hasCart:
		signals = append(signals, "cart_abandon")
		rootCause = fmt.Sprintf("加购后未进入支付完成（累计活跃停留 %.1fs，最终停留在 `%s`）。", float64(sum.TotalDwellMS)/1000.0, sum.ExitPath)
		advice = append(advice,
			"简化加购到一键直达结账的跳转路径，减少非必要的强制注册拦截。",
			"检查多件凑单门槛或运费/税费提示是否过早劝退。")

	default:
		signals = append(signals, "browse_dropoff")
		rootCause = fmt.Sprintf("普通浏览后离开（共 %d 步，累计活跃停留 %.1fs，最大滚动 %d%%，退出页 `%s`）。",
			sum.StepsCount, float64(sum.TotalDwellMS)/1000.0, sum.MaxScrollPct, sum.ExitPath)
		advice = append(advice,
			"在着陆页首屏突出热门 SKU 分类筛选与站内搜索引导，缩短找货路径。",
			"结合广告搜索词报表收紧宽泛匹配词，提升进站流量精准度。")
	}

	var sb strings.Builder
	sb.WriteString("### 1. 流量来源与落地概览\n")
	sb.WriteString(fmt.Sprintf("- **流量归因**：%s\n", channelDesc))
	sb.WriteString(fmt.Sprintf("- **访问路径**：从 `%s` 进入 → 最终停留 `%s`（共 **%d** 个关键步骤，前台真实活跃停留 **%.1fs**，最大滚动深度 **%d%%**）\n",
		sum.EntryPath, sum.ExitPath, sum.StepsCount, float64(sum.TotalDwellMS)/1000.0, sum.MaxScrollPct))
	if longestPath != "" && longestPathDwell > 0 {
		sb.WriteString(fmt.Sprintf("- **核心关注页**：在 `%s` 活跃驻留最久（**%.1fs**）\n", longestPath, float64(longestPathDwell)/1000.0))
	}

	sb.WriteString("\n### 2. 步序与转化诊断结论\n")
	sb.WriteString("- " + rootCause + "\n")

	sb.WriteString("\n### 3. 可执行优化建议\n")
	for i, item := range advice {
		sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, item))
	}
	return strings.TrimSpace(sb.String()), signals
}

// POST /api/seo/sessions/:sessionId/analyze
func (s *server) handleAnalyzeSession(c *gin.Context) {
	claims, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(c.Param("sessionId"))
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sessionId is required"})
		return
	}

	var in struct {
		SiteKey    string `json:"site_key"`
		SiteKeyAlt string `json:"siteKey"`
		Model      string `json:"model"`
	}
	_ = c.ShouldBindJSON(&in)
	siteKey := firstNonEmpty(in.SiteKey, in.SiteKeyAlt, c.Query("site_key"), c.Query("siteKey"))

	rawSteps, err := s.loadSingleSessionSteps(c.Request.Context(), tenantID, sessionID, siteKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load session steps"})
		return
	}
	if len(rawSteps) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	sortSessionSteps(rawSteps)
	summary, timeline := buildSessionDetail(rawSteps)
	heuristicText, signals := buildHeuristicSessionDiagnosis(summary, timeline)

	model := firstNonEmpty(in.Model, os.Getenv("SEO_AI_MODEL"), "default")

	if s.pfc != nil {
		promptPayload, _ := json.Marshal(map[string]any{
			"summary":  summary,
			"timeline": timeline,
		})
		aiCtx, cancel := context.WithTimeout(s.requestContextWithOBO(c, claims), 15*time.Second)
		var aiResp struct {
			Model   string `json:"model"`
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Output string `json:"output"`
		}
		aiErr := s.pfc.DoJSON(aiCtx, http.MethodPost, "/api/ai/v1/chat/completions", map[string]any{
			"model":       model,
			"temperature": 0.2,
			"messages": []map[string]string{
				{"role": "system", "content": sessionDiagnosisSystemPrompt},
				{"role": "user", "content": "请复盘以下单客完整访问与停留轨迹 JSON：\n```json\n" + string(promptPayload) + "\n```"},
			},
		}, &aiResp)
		cancel()

		if aiErr == nil {
			aiText := ""
			if len(aiResp.Choices) > 0 {
				aiText = strings.TrimSpace(aiResp.Choices[0].Message.Content)
			}
			if aiText == "" {
				aiText = strings.TrimSpace(aiResp.Output)
			}
			if aiText != "" {
				c.JSON(http.StatusOK, gin.H{
					"ok":         true,
					"session_id": summary.SessionID,
					"site_key":   summary.SiteKey,
					"source":     "ai",
					"model":      firstNonEmpty(aiResp.Model, model),
					"stage":      summary.Stage,
					"signals":    signals,
					"analysis":   aiText,
					"summary":    summary,
				})
				return
			}
		}
	}

	// Deterministic standalone fallback when svc-ai is not installed or unconfigured
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"session_id": summary.SessionID,
		"site_key":   summary.SiteKey,
		"source":     "heuristic",
		"model":      "heuristic-cro-v1",
		"stage":      summary.Stage,
		"signals":    signals,
		"analysis":   heuristicText,
		"summary":    summary,
	})
}
