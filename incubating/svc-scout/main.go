// svc-scout — 合规网页阅读提纯与多源行业资讯情报中心插件 (PlatFarm).
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/scout"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

// ── GORM Domain Models ──────────────────────────────────────────────

type ScoutSource struct {
	ID                int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID          int           `gorm:"column:tenant_id" json:"tenantId"`
	Name              string        `gorm:"column:name" json:"name"`
	Kind              string        `gorm:"column:kind" json:"kind"`
	EntryURL          string        `gorm:"column:entry_url" json:"entryUrl"`
	RenderMode        string        `gorm:"column:render_mode" json:"renderMode"`
	ArticlePathRegex  string        `gorm:"column:article_path_regex" json:"articlePathRegex"`
	WaitSelector      string        `gorm:"column:wait_selector" json:"waitSelector"`
	CaptureAPIPattern string        `gorm:"column:capture_api_pattern" json:"captureApiPattern"`
	ExtractRulesJSON  string        `gorm:"column:extract_rules_json" json:"extractRulesJson"`
	ExtractRules      []ExtractRule `gorm:"-" json:"extractRules"`
	RespectRobots     bool          `gorm:"column:respect_robots" json:"respectRobots"`
	DailyLimit        int           `gorm:"column:daily_limit" json:"dailyLimit"`
	MaxItemsPerRun    int           `gorm:"column:max_items_per_run" json:"maxItemsPerRun"`
	RagCollectionID   int64         `gorm:"column:rag_collection_id" json:"ragCollectionId"`
	ArchiveImages     bool          `gorm:"column:archive_images" json:"archiveImages"`
	ETag              string        `gorm:"column:etag" json:"etag"`
	LastModified      string        `gorm:"column:last_modified" json:"lastModified"`
	Enabled           bool          `gorm:"column:enabled" json:"enabled"`
	LastStatus        string        `gorm:"column:last_status" json:"lastStatus"`
	LastError         string        `gorm:"column:last_error" json:"lastError"`
	LastRunAt         *time.Time    `gorm:"column:last_run_at" json:"lastRunAt,omitempty"`
	CreatedAt         time.Time     `gorm:"column:created_at" json:"createdAt"`

	// v0.2.0 feed metadata & built-in scheduler
	TagsJSON        string     `gorm:"column:tags_json" json:"-"`
	Tags            []string   `gorm:"-" json:"tags"`
	KeywordsJSON    string     `gorm:"column:keywords_json" json:"-"`
	Keywords        []string   `gorm:"-" json:"keywords"`
	Lang            string     `gorm:"column:lang" json:"lang"`
	IntervalMinutes int        `gorm:"column:interval_minutes" json:"intervalMinutes"`
	NextRunAt       *time.Time `gorm:"column:next_run_at" json:"nextRunAt,omitempty"`
}

func (ScoutSource) TableName() string {
	return pform.TableName("scout_sources")
}

type ScoutItem struct {
	ID            int64          `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID      int            `gorm:"column:tenant_id" json:"tenantId"`
	SourceID      int64          `gorm:"column:source_id" json:"sourceId"`
	SourceName    string         `gorm:"column:source_name" json:"sourceName"`
	CanonicalURL  string         `gorm:"column:canonical_url" json:"canonicalUrl"`
	Title         string         `gorm:"column:title" json:"title"`
	Author        string         `gorm:"column:author" json:"author"`
	Summary       string         `gorm:"column:summary" json:"summary"`
	Markdown      string         `gorm:"column:markdown" json:"markdown"`
	ExtractedJSON string         `gorm:"column:extracted_json" json:"extractedJson"`
	Extracted     map[string]any `gorm:"-" json:"extracted"`
	ImagesJSON    string         `gorm:"column:images_json" json:"imagesJson"`
	Images        []string       `gorm:"-" json:"images"`
	ContentHash   string         `gorm:"column:content_hash" json:"contentHash"`
	RagSynced     bool           `gorm:"column:rag_synced" json:"ragSynced"`
	PublishedAt   string         `gorm:"column:published_at" json:"publishedAt"`
	CreatedAt     time.Time      `gorm:"column:created_at" json:"createdAt"`

	// v0.2.0 keyword matches (from the source's keywords) & language
	MatchedKeywordsJSON string   `gorm:"column:matched_keywords_json" json:"-"`
	MatchedKeywords     []string `gorm:"-" json:"matchedKeywords"`
	Lang                string   `gorm:"column:lang" json:"lang"`
	// Tags mirrors the (current) tags of the item's source; filled on listing, not stored per item.
	Tags []string `gorm:"-" json:"tags"`
}

func (ScoutItem) TableName() string {
	return pform.TableName("scout_items")
}

type ScoutQuota struct {
	QuotaKey  string    `gorm:"column:quota_key;primaryKey" json:"quotaKey"`
	ReqCount  int       `gorm:"column:req_count" json:"reqCount"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (ScoutQuota) TableName() string {
	return pform.TableName("scout_quotas")
}

func hydrateSource(s *ScoutSource) {
	if s == nil {
		return
	}
	var rules []ExtractRule
	if strings.TrimSpace(s.ExtractRulesJSON) != "" {
		_ = json.Unmarshal([]byte(s.ExtractRulesJSON), &rules)
	}
	if rules == nil {
		rules = []ExtractRule{}
	}
	s.ExtractRules = rules
	if s.DailyLimit <= 0 {
		s.DailyLimit = 50
	}
	if s.MaxItemsPerRun <= 0 {
		s.MaxItemsPerRun = 10
	}
	if s.RenderMode == "" {
		s.RenderMode = "auto"
	}
	if s.Kind == "" {
		s.Kind = "rss"
	}
	s.Tags = decodeStringList(s.TagsJSON)
	s.Keywords = decodeStringList(s.KeywordsJSON)
}

func hydrateItem(it *ScoutItem) {
	if it == nil {
		return
	}
	var extracted map[string]any
	if strings.TrimSpace(it.ExtractedJSON) != "" {
		_ = json.Unmarshal([]byte(it.ExtractedJSON), &extracted)
	}
	if extracted == nil {
		extracted = map[string]any{}
	}
	it.Extracted = extracted

	var imgs []string
	if strings.TrimSpace(it.ImagesJSON) != "" {
		_ = json.Unmarshal([]byte(it.ImagesJSON), &imgs)
	}
	if imgs == nil {
		imgs = []string{}
	}
	it.Images = imgs
	it.MatchedKeywords = decodeStringList(it.MatchedKeywordsJSON)
	if it.Tags == nil {
		it.Tags = []string{}
	}
}

// ── Startup & Database Bootstrap ────────────────────────────────────

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("SCOUT_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initScoutDB(db); err != nil {
		log.Fatalf("init scout db: %v", err)
	}

	pfc := pfclient.FromEnv()
	engine := NewScoutEngine(db, pfc)

	sched := NewScheduler(db, pfc, engine)
	if schedulerEnabled() {
		sched.Start()
		log.Printf("svc-scout built-in scheduler enabled (tick=%s)", sched.tick)
	} else {
		log.Println("svc-scout built-in scheduler disabled (SCOUT_SCHEDULER=off)")
	}

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc, engine)}
	go func() {
		log.Println("svc-scout listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	schedDone := make(chan struct{})
	go func() {
		sched.Stop(ctx)
		close(schedDone)
	}()
	_ = srv.Shutdown(ctx)
	<-schedDone
}

func openDBWithRetry(dsn string) *gorm.DB {
	var lastErr error
	for i := 0; i < 20; i++ {
		db, err := pform.Open(dsn)
		if err == nil {
			return db
		}
		lastErr = err
		time.Sleep(1500 * time.Millisecond)
	}
	log.Fatalf("database unreachable: %v", lastErr)
	return nil
}

func initScoutDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

// ── Auth & OBO Request Context Helpers ──────────────────────────────

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func extractUserAccessToken(c *gin.Context, claims *pfauth.Claims) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return strings.TrimSpace(strings.TrimPrefix(obo, "Bearer "))
	}
	if claims != nil && claims.TokenType == "access" {
		authz := strings.TrimSpace(c.GetHeader("Authorization"))
		if strings.HasPrefix(authz, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		}
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			return strings.TrimSpace(ck)
		}
	}
	return ""
}

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

// canOverrideTenant restricts cross-tenant ?tenantId= overrides strictly to Platform Superadmin
// (role=="admin" && tenantId==0) or non-OBO internal service tokens.
func canOverrideTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.IsSuperAdmin() {
		return true
	}
	return claims.TokenType == "service" && claims.CallerSvc == ""
}

func resolveTenantID(c *gin.Context, claims *pfauth.Claims) (int, bool) {
	own := effectiveTenantID(claims)
	raw := strings.TrimSpace(c.Query("tenantId"))
	if raw == "" {
		return own, true
	}
	qTid, err := strconv.Atoi(raw)
	if err != nil || qTid <= 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return 0, false
	}
	if !canOverrideTenant(claims) && qTid != own {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant override requires platform superadmin"})
		return 0, false
	}
	return qTid, true
}

func actorName(claims *pfauth.Claims) string {
	if claims == nil {
		return ""
	}
	if claims.Username != "" {
		return claims.Username
	}
	if claims.Svc != "" {
		return "svc:" + claims.Svc
	}
	return fmt.Sprintf("user:%d", claims.UserId)
}

func requestContextWithOBO(c *gin.Context, claims *pfauth.Claims) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	if ut := extractUserAccessToken(c, claims); ut != "" {
		ctx = pfclient.WithUserToken(ctx, ut)
	}
	return ctx
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

// ── HTTP Router & Inertia Console ───────────────────────────────────

type sourcePayload struct {
	Name              string        `json:"name"`
	Kind              string        `json:"kind"`
	EntryURL          string        `json:"entryUrl"`
	RenderMode        string        `json:"renderMode"`
	ArticlePathRegex  string        `json:"articlePathRegex"`
	WaitSelector      string        `json:"waitSelector"`
	CaptureAPIPattern string        `json:"captureApiPattern"`
	ExtractRules      []ExtractRule `json:"extractRules"`
	ExtractRulesJSON  string        `json:"extractRulesJson"`
	RespectRobots     *bool         `json:"respectRobots"`
	DailyLimit        int           `json:"dailyLimit"`
	MaxItemsPerRun    int           `json:"maxItemsPerRun"`
	RagCollectionID   int64         `json:"ragCollectionId"`
	ArchiveImages     *bool         `json:"archiveImages"`
	Enabled           *bool         `json:"enabled"`
	// v0.2.0: pointers so that PUT only updates fields that were provided
	Tags            *[]string `json:"tags"`
	Keywords        *[]string `json:"keywords"`
	Lang            *string   `json:"lang"`
	IntervalMinutes *int      `json:"intervalMinutes"`
}

func validateSourceKind(kind string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return "rss", nil
	}
	switch k {
	case "rss", "sitemap", "list_detail":
		return k, nil
	default:
		return "", fmt.Errorf("kind must be rss, sitemap, or list_detail")
	}
}

func parseAndValidateRules(rules []ExtractRule, rawJSON string) ([]ExtractRule, string, error) {
	resolved := rules
	if len(resolved) == 0 && strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &resolved); err != nil {
			return nil, "", fmt.Errorf("extractRulesJson must be a valid JSON array: %w", err)
		}
	}
	if resolved == nil {
		resolved = []ExtractRule{}
	}
	clean := make([]ExtractRule, 0, len(resolved))
	for _, r := range resolved {
		r.Field = strings.TrimSpace(r.Field)
		r.Selector = strings.TrimSpace(r.Selector)
		r.Attr = strings.TrimSpace(r.Attr)
		r.Regex = strings.TrimSpace(r.Regex)
		if r.Field == "" && r.Selector == "" {
			continue
		}
		if r.Field == "" || r.Selector == "" {
			return nil, "", errors.New("each extract rule requires non-empty field and selector")
		}
		if r.Regex != "" {
			if _, err := regexp.Compile(r.Regex); err != nil {
				return nil, "", fmt.Errorf("invalid regex in field %q: %w", r.Field, err)
			}
		}
		clean = append(clean, r)
	}
	encoded, _ := json.Marshal(clean)
	return clean, string(encoded), nil
}

func respondComplianceOrFetchError(c *gin.Context, err error, extra map[string]any) {
	var cbe *ComplianceBlockError
	if errors.As(err, &cbe) {
		status := cbe.HTTPStatus
		if status <= 0 {
			status = http.StatusUnprocessableEntity
		}
		body := gin.H{
			"status":     cbe.Status,
			"code":       cbe.Code,
			"reason":     cbe.Reason,
			"diagnostic": cbe.Diagnostic,
			"targetUrl":  cbe.TargetURL,
			"error":      cbe.Reason,
		}
		for k, v := range extra {
			body[k] = v
		}
		c.JSON(status, body)
		return
	}
	body := gin.H{
		"status": "failed",
		"reason": err.Error(),
		"error":  err.Error(),
	}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(http.StatusBadGateway, body)
}

func newRouter(db *gorm.DB, pfc *pfclient.Client, engines ...*ScoutEngine) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	var engine *ScoutEngine
	if len(engines) > 0 && engines[0] != nil {
		engine = engines[0]
	} else {
		engine = NewScoutEngine(db, pfc)
	}

	sourceRepo := pform.NewTenantRepo[ScoutSource](db)
	itemRepo := pform.NewTenantRepo[ScoutItem](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "合规网页提纯与行业资讯情报中心 · svc-scout",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfinertia.DefaultPFUIHead,
	})
	inertia.ShareFunc(func(c *gin.Context) map[string]any {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			return map[string]any{"auth": map[string]any{}}
		}
		return map[string]any{
			"auth": map[string]any{
				"userId":   claims.UserId,
				"username": claims.Username,
				"role":     claims.Role,
				"tenantId": effectiveTenantID(claims),
				"canWrite": canWrite(claims),
			},
		}
	})

	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 契约三件套探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":                 "svc-scout",
			"userId":                  claims.UserId,
			"username":                claims.Username,
			"role":                    claims.Role,
			"tenantId":                tenantID,
			"svc":                     claims.Svc,
			"canWrite":                canWrite(claims),
			"browserWorkerConfigured": engine.browserWorkerURL() != "",
			"capabilities": gin.H{
				"rag":      pfc.IsCapabilityAvailable(c.Request.Context(), "/api/rag"),
				"io":       pfc.IsCapabilityAvailable(c.Request.Context(), "/api/io"),
				"realtime": pfc.IsCapabilityAvailable(c.Request.Context(), "/api/realtime"),
			},
		})
	})

	// ── Live Single-URL Clean Markdown & Declarative Extractor ──────

	r.POST(mount+"/extract", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			URL               string        `json:"url"`
			RenderMode        string        `json:"renderMode"`
			WaitSelector      string        `json:"waitSelector"`
			CaptureAPIPattern string        `json:"captureApiPattern"`
			ExtractRules      []ExtractRule `json:"extractRules"`
			ExtractRulesJSON  string        `json:"extractRulesJson"`
			RespectRobots     *bool         `json:"respectRobots"`
			DailyLimit        int           `json:"dailyLimit"`
			SaveItem          bool          `json:"saveItem"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid extract request payload"})
			return
		}
		rules, _, rErr := parseAndValidateRules(in.ExtractRules, in.ExtractRulesJSON)
		if rErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
			return
		}

		respectRobots := true
		if in.RespectRobots != nil {
			respectRobots = *in.RespectRobots
		}
		dailyLimit := in.DailyLimit
		if dailyLimit <= 0 {
			dailyLimit = 100
		}

		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		oboCtx := requestContextWithOBO(c, claims)
		doc, fErr := engine.FetchAndExtract(oboCtx, FetchOptions{
			TargetURL:         in.URL,
			TenantID:          tenantID,
			RenderMode:        in.RenderMode,
			WaitSelector:      in.WaitSelector,
			CaptureAPIPattern: in.CaptureAPIPattern,
			ExtractRules:      rules,
			RespectRobots:     respectRobots,
			DailyLimit:        dailyLimit,
		})
		if fErr != nil {
			respondComplianceOrFetchError(c, fErr, nil)
			return
		}

		var savedItem *ScoutItem
		if in.SaveItem {
			tctx := pform.WithTenantID(c.Request.Context(), tenantID)
			adhocSrc := &ScoutSource{
				ID:       0,
				TenantID: tenantID,
				Name:     "单页即时提取",
				Tags:     []string{},
				Keywords: []string{},
			}
			item, outcome, sErr := engine.persistItem(oboCtx, tctx, itemRepo, adhocSrc, doc)
			if sErr == nil && item != nil {
				if outcome == persistInserted {
					engine.publishItemEvents(oboCtx, adhocSrc, []ScoutItem{*item})
				} else {
					hydrateItem(item)
				}
				savedItem = item
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"status":          "ok",
			"url":             doc.CanonicalURL,
			"canonicalUrl":    doc.CanonicalURL,
			"title":           doc.Title,
			"author":          doc.Author,
			"publishedAt":     doc.PublishedAt,
			"description":     doc.Description,
			"summary":         doc.Summary,
			"markdown":        doc.Markdown,
			"extracted":       doc.Extracted,
			"images":          doc.Images,
			"links":           doc.Links,
			"capturedPackets": doc.CapturedPackets,
			"renderLayer":     doc.RenderLayer,
			"contentHash":     doc.ContentHash,
			"document":        doc,
			"savedItem":       savedItem,
		})
	})

	// ── Multi-Tenant Scout Sources & Pipeline Triggers ──────────────

	r.GET(mount+"/sources", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		sources, sErr := sourceRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("id DESC")
		})
		if sErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": sErr.Error()})
			return
		}
		for i := range sources {
			hydrateSource(&sources[i])
		}
		c.JSON(http.StatusOK, gin.H{"sources": sources})
	})

	r.POST(mount+"/sources", func(c *gin.Context) {
		claims, ok := requireWriteAuth(c)
		if !ok {
			return
		}
		var in sourcePayload
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source payload"})
			return
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "source name is required"})
			return
		}
		kind, kErr := validateSourceKind(in.Kind)
		if kErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": kErr.Error()})
			return
		}
		entryU, uErr := ValidateTargetURL(c.Request.Context(), in.EntryURL)
		if uErr != nil {
			respondComplianceOrFetchError(c, uErr, nil)
			return
		}
		if rx := strings.TrimSpace(in.ArticlePathRegex); rx != "" {
			if _, rErr := regexp.Compile(rx); rErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid articlePathRegex: %v", rErr)})
				return
			}
		}
		_, rulesJSON, rErr := parseAndValidateRules(in.ExtractRules, in.ExtractRulesJSON)
		if rErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
			return
		}

		respectRobots := true
		if in.RespectRobots != nil {
			respectRobots = *in.RespectRobots
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		archiveImages := false
		if in.ArchiveImages != nil {
			archiveImages = *in.ArchiveImages
		}
		dailyLimit := in.DailyLimit
		if dailyLimit <= 0 {
			dailyLimit = 50
		}
		maxItems := in.MaxItemsPerRun
		if maxItems <= 0 {
			maxItems = 10
		}

		var tags, keywords []string
		if in.Tags != nil {
			tags = *in.Tags
		}
		if in.Keywords != nil {
			keywords = *in.Keywords
		}
		tags = normalizeStringList(tags, maxSourceTags)
		keywords = normalizeStringList(keywords, maxSourceKeywords)
		lang := ""
		if in.Lang != nil {
			l, lErr := normalizeLang(*in.Lang)
			if lErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": lErr.Error()})
				return
			}
			lang = l
		}
		interval := 0
		if in.IntervalMinutes != nil {
			if iErr := validateIntervalMinutes(*in.IntervalMinutes); iErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": iErr.Error()})
				return
			}
			interval = *in.IntervalMinutes
		}
		var nextRunAt *time.Time
		if interval > 0 {
			dueNow := schedNow(time.Now()) // first scheduled run on the next scheduler tick
			nextRunAt = &dueNow
		}

		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		src := ScoutSource{
			Name:              name,
			Kind:              kind,
			EntryURL:          entryU.String(),
			RenderMode:        normalizeRenderMode(in.RenderMode),
			ArticlePathRegex:  strings.TrimSpace(in.ArticlePathRegex),
			WaitSelector:      strings.TrimSpace(in.WaitSelector),
			CaptureAPIPattern: strings.TrimSpace(in.CaptureAPIPattern),
			ExtractRulesJSON:  rulesJSON,
			RespectRobots:     respectRobots,
			DailyLimit:        dailyLimit,
			MaxItemsPerRun:    maxItems,
			RagCollectionID:   in.RagCollectionID,
			ArchiveImages:     archiveImages,
			Enabled:           enabled,
			LastStatus:        "idle",
			CreatedAt:         time.Now().UTC(),
			TagsJSON:          encodeStringList(tags),
			KeywordsJSON:      encodeStringList(keywords),
			Lang:              lang,
			IntervalMinutes:   interval,
			NextRunAt:         nextRunAt,
		}
		if err := sourceRepo.Create(tctx, &src); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		hydrateSource(&src)

		_ = pfc.AuditRecord(requestContextWithOBO(c, claims), pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-scout",
			Actor:    actorName(claims),
			Action:   "scout.source.create",
			Target:   fmt.Sprintf("source:%d", src.ID),
			Detail:   fmt.Sprintf("%s (%s) -> %s", src.Name, src.Kind, src.EntryURL),
		})

		c.JSON(http.StatusCreated, gin.H{"source": src})
	})

	r.PUT(mount+"/sources/:id", func(c *gin.Context) {
		claims, ok := requireWriteAuth(c)
		if !ok {
			return
		}
		id, pErr := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source id"})
			return
		}

		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, fErr := sourceRepo.Find(tctx, id)
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "source not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}

		var in sourcePayload
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source payload"})
			return
		}

		updates := make(map[string]any)
		if name := strings.TrimSpace(in.Name); name != "" {
			updates["name"] = name
		}
		if strings.TrimSpace(in.Kind) != "" {
			kind, kErr := validateSourceKind(in.Kind)
			if kErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": kErr.Error()})
				return
			}
			updates["kind"] = kind
		}
		if strings.TrimSpace(in.EntryURL) != "" {
			entryU, uErr := ValidateTargetURL(c.Request.Context(), in.EntryURL)
			if uErr != nil {
				respondComplianceOrFetchError(c, uErr, nil)
				return
			}
			updates["entry_url"] = entryU.String()
			if entryU.String() != existing.EntryURL {
				updates["etag"] = ""
				updates["last_modified"] = ""
			}
		}
		if strings.TrimSpace(in.RenderMode) != "" {
			updates["render_mode"] = normalizeRenderMode(in.RenderMode)
		}
		if rx := strings.TrimSpace(in.ArticlePathRegex); rx != "" {
			if _, rErr := regexp.Compile(rx); rErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid articlePathRegex: %v", rErr)})
				return
			}
			updates["article_path_regex"] = rx
		} else {
			updates["article_path_regex"] = ""
		}
		updates["wait_selector"] = strings.TrimSpace(in.WaitSelector)
		updates["capture_api_pattern"] = strings.TrimSpace(in.CaptureAPIPattern)

		if in.ExtractRules != nil || strings.TrimSpace(in.ExtractRulesJSON) != "" {
			_, rulesJSON, rErr := parseAndValidateRules(in.ExtractRules, in.ExtractRulesJSON)
			if rErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
				return
			}
			updates["extract_rules_json"] = rulesJSON
		}
		if in.RespectRobots != nil {
			updates["respect_robots"] = *in.RespectRobots
		}
		if in.DailyLimit > 0 {
			updates["daily_limit"] = in.DailyLimit
		}
		if in.MaxItemsPerRun > 0 {
			updates["max_items_per_run"] = in.MaxItemsPerRun
		}
		if in.RagCollectionID >= 0 {
			updates["rag_collection_id"] = in.RagCollectionID
		}
		if in.ArchiveImages != nil {
			updates["archive_images"] = *in.ArchiveImages
		}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
		}
		if in.Tags != nil {
			updates["tags_json"] = encodeStringList(normalizeStringList(*in.Tags, maxSourceTags))
		}
		if in.Keywords != nil {
			updates["keywords_json"] = encodeStringList(normalizeStringList(*in.Keywords, maxSourceKeywords))
		}
		if in.Lang != nil {
			l, lErr := normalizeLang(*in.Lang)
			if lErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": lErr.Error()})
				return
			}
			updates["lang"] = l
		}
		if in.IntervalMinutes != nil {
			if iErr := validateIntervalMinutes(*in.IntervalMinutes); iErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": iErr.Error()})
				return
			}
			if *in.IntervalMinutes != existing.IntervalMinutes || (*in.IntervalMinutes > 0 && existing.NextRunAt == nil) {
				updates["interval_minutes"] = *in.IntervalMinutes
				if *in.IntervalMinutes > 0 {
					updates["next_run_at"] = schedNow(time.Now())
				} else {
					updates["next_run_at"] = nil
				}
			}
		}

		if err := db.WithContext(tctx).
			Model(&ScoutSource{}).
			Where("tenant_id = ? AND id = ?", tenantID, id).
			Updates(updates).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updated, _ := sourceRepo.Find(tctx, id)
		hydrateSource(updated)
		c.JSON(http.StatusOK, gin.H{"source": updated})
	})

	r.DELETE(mount+"/sources/:id", func(c *gin.Context) {
		claims, ok := requireWriteAuth(c)
		if !ok {
			return
		}
		id, pErr := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source id"})
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := sourceRepo.Delete(tctx, id); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "source not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	handleRunSource := func(c *gin.Context, sourceID int64) {
		claims, ok := requireWriteAuth(c)
		if !ok {
			return
		}
		if sourceID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid sourceId is required"})
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		src, fErr := sourceRepo.Find(tctx, sourceID)
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "source not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}
		hydrateSource(src)

		oboCtx := requestContextWithOBO(c, claims)
		res, runErr := engine.RunSource(oboCtx, tctx, src)

		_ = pfc.AuditRecord(oboCtx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-scout",
			Actor:    actorName(claims),
			Action:   "scout.source.run",
			Target:   fmt.Sprintf("source:%d", src.ID),
			Detail:   fmt.Sprintf("status=%s new=%d skipped=%d duplicates=%d", res.Status, res.NewItems, res.SkippedExisting, res.SkippedDuplicates),
		})

		if runErr != nil {
			respondComplianceOrFetchError(c, runErr, map[string]any{
				"run":    res,
				"source": src,
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"status": res.Status,
			"run":    res,
			"source": src,
		})
	}

	r.POST(mount+"/sources/:id/run", func(c *gin.Context) {
		id, pErr := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source id"})
			return
		}
		handleRunSource(c, id)
	})

	// MCP Tool compatible endpoint: POST /api/scout/sources/run { "sourceId": 123 }
	r.POST(mount+"/sources/run", func(c *gin.Context) {
		var in struct {
			SourceID int64 `json:"sourceId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.SourceID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sourceId is required"})
			return
		}
		handleRunSource(c, in.SourceID)
	})

	// ── Deduplicated Intelligence Feed Items ────────────────────────

	r.GET(mount+"/items", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)

		var filterSourceID int64
		if rawSID := strings.TrimSpace(c.Query("sourceId")); rawSID != "" {
			if v, sErr := strconv.ParseInt(rawSID, 10, 64); sErr == nil && v > 0 {
				filterSourceID = v
			}
		}
		keyword := strings.TrimSpace(c.Query("q"))
		page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
		perPage, _ := strconv.Atoi(c.DefaultQuery("perPage", "30"))
		if page < 1 {
			page = 1
		}
		if perPage < 1 {
			perPage = 30
		}
		if perPage > 100 {
			perPage = 100
		}

		// v0.2.0 incremental cursor: ?sinceId=N returns items with id > N in ascending id order.
		cursorMode := false
		var sinceID int64
		if rawSince := strings.TrimSpace(c.Query("sinceId")); rawSince != "" {
			v, sErr := strconv.ParseInt(rawSince, 10, 64)
			if sErr != nil || v < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "sinceId must be a non-negative integer"})
				return
			}
			cursorMode = true
			sinceID = v
			page = 1
		}
		matchedOnly := queryFlag(c.Query("matched"))

		// v0.2.0: source tags power both the ?tag= filter and the per-item `tags` field.
		tag := strings.TrimSpace(c.Query("tag"))
		sourceTags, tErr := loadSourceTags(tctx, sourceRepo)
		if tErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": tErr.Error()})
			return
		}
		var tagSourceIDs []int64
		if tag != "" {
			for id, tags := range sourceTags {
				if hasTagFold(tags, tag) {
					tagSourceIDs = append(tagSourceIDs, id)
				}
			}
			if len(tagSourceIDs) == 0 {
				tagSourceIDs = []int64{-1} // no source carries the tag → empty result
			}
		}

		pg, qErr := itemRepo.Paginate(tctx, page, perPage, func(q *gorm.DB) *gorm.DB {
			if filterSourceID > 0 {
				q = q.Where("source_id = ?", filterSourceID)
			}
			if keyword != "" {
				like := "%" + strings.ToLower(keyword) + "%"
				q = q.Where("(LOWER(title) LIKE ? OR LOWER(summary) LIKE ? OR LOWER(markdown) LIKE ?)", like, like, like)
			}
			if tag != "" {
				q = q.Where("source_id IN ?", tagSourceIDs)
			}
			if matchedOnly {
				q = q.Where("matched_keywords_json <> ? AND matched_keywords_json <> ?", "[]", "")
			}
			if cursorMode {
				return q.Where("id > ?", sinceID).Order("id ASC")
			}
			return q.Order("id DESC")
		})
		if qErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": qErr.Error()})
			return
		}
		for i := range pg.Data {
			pg.Data[i].Tags = sourceTags[pg.Data[i].SourceID]
			hydrateItem(&pg.Data[i])
		}
		body := gin.H{
			"items":    pg.Data,
			"total":    pg.Total,
			"page":     pg.CurrentPage,
			"perPage":  pg.PerPage,
			"lastPage": pg.LastPage,
		}
		if cursorMode {
			next := sinceID
			for i := range pg.Data {
				if pg.Data[i].ID > next {
					next = pg.Data[i].ID
				}
			}
			body["sinceId"] = sinceID
			body["nextSinceId"] = next
			body["hasMore"] = pg.Total > int64(len(pg.Data))
		}
		c.JSON(http.StatusOK, body)
	})

	r.DELETE(mount+"/items/:id", func(c *gin.Context) {
		claims, ok := requireWriteAuth(c)
		if !ok {
			return
		}
		id, pErr := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid item id"})
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := itemRepo.Delete(tctx, id); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "item not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	r.GET(mount+"/quotas", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		prefix := fmt.Sprintf("%d:", tenantID)
		var quotas []ScoutQuota
		if err := db.WithContext(c.Request.Context()).
			Where("quota_key LIKE ?", prefix+"%").
			Order("updated_at DESC").
			Limit(50).
			Find(&quotas).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"quotas": quotas})
	})

	// ── Inertia + Vue 3 + pf-ui Embedded Console ────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"browserWorkerEnabled": engine.browserWorkerURL() != "",
			"capabilities": gin.H{
				"rag":      pfc.IsCapabilityAvailable(c.Request.Context(), "/api/rag"),
				"io":       pfc.IsCapabilityAvailable(c.Request.Context(), "/api/io"),
				"realtime": pfc.IsCapabilityAvailable(c.Request.Context(), "/api/realtime"),
			},
			"sources": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				list, sErr := sourceRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC")
				})
				if sErr != nil {
					return []ScoutSource{}, sErr
				}
				for i := range list {
					hydrateSource(&list[i])
				}
				return list, nil
			}),
			"items": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				pg, iErr := itemRepo.Paginate(tctx, 1, 50, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC")
				})
				if iErr != nil || pg == nil {
					return []ScoutItem{}, iErr
				}
				sourceTags, _ := loadSourceTags(tctx, sourceRepo)
				for i := range pg.Data {
					pg.Data[i].Tags = sourceTags[pg.Data[i].SourceID]
					hydrateItem(&pg.Data[i])
				}
				return pg.Data, nil
			}),
			"quotas": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				prefix := fmt.Sprintf("%d:", tenantID)
				var quotas []ScoutQuota
				qErr := db.WithContext(ctx.Request.Context()).
					Where("quota_key LIKE ?", prefix+"%").
					Order("updated_at DESC").
					Limit(30).
					Find(&quotas).Error
				return quotas, qErr
			}),
		})
	})

	return r
}
