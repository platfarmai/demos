// svc-domains — Multi-Tenant Custom Domains, Cloudflare for SaaS TLS Automation,
// and White-Label Site Theme/SEO Host Resolver for PlatFarm.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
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
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"gorm.io/gorm"
)

const (
	mount         = "/api/domains"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db            *gorm.DB
	sites         *pform.TenantRepo[DomainSite]
	domains       *pform.TenantRepo[CustomDomain]
	globalSites   *pform.Repo[DomainSite]
	globalDomains *pform.Repo[CustomDomain]
	pfc           *pfclient.Client
	cfg           *configResolver
	dnsResolver   dnsOwnershipResolver
	inertia       *pfinertia.Engine
}

type siteView struct {
	DomainSite
	PrimaryHost string `json:"primaryHost"`
	DomainCount int    `json:"domainCount"`
}

type consoleDomainView struct {
	CustomDomain
	SiteKey  string `json:"siteKey"`
	SiteName string `json:"siteName"`
}

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("DOMAINS_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate domains db: %v", err)
	}

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	bgCtx, bgCancel := context.WithCancel(context.Background())
	pollInterval := 2 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("DOMAINS_CF_POLL_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
			pollInterval = d
		}
	}
	go srvObj.runBackground(bgCtx, pollInterval)

	gin.SetMode(gin.ReleaseMode)
	httpSrv := &http.Server{Addr: ":8080", Handler: srvObj.router()}
	go func() {
		log.Println("svc-domains listening on :8080")
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	bgCancel()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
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

func newServer(db *gorm.DB, pfc *pfclient.Client) *server {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "域名与站点管理 · svc-domains",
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
			},
		}
	})

	return &server{
		db:            db,
		sites:         pform.NewTenantRepo[DomainSite](db),
		domains:       pform.NewTenantRepo[CustomDomain](db),
		globalSites:   pform.NewRepo[DomainSite](db),
		globalDomains: pform.NewRepo[CustomDomain](db),
		pfc:           pfc,
		cfg:           newConfigResolver(pfc),
		dnsResolver:   net.DefaultResolver,
		inertia:       inertia,
	}
}

func (s *server) router() *gin.Engine {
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
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	// Contract test probe
	r.GET(mount+"/me", s.handleMe)

	// Integration status (non-secret CF status)
	r.GET(mount+"/integrations", s.handleIntegrations)

	// Host resolver (service token = global lookup; user token = tenant-scoped lookup)
	r.GET(mount+"/resolve", s.handleResolve)

	// Sites CRUD
	r.GET(mount+"/sites", s.handleListSites)
	r.POST(mount+"/sites", s.handleCreateSite)
	r.GET(mount+"/sites/:siteKey", s.handleGetSite)
	r.PUT(mount+"/sites/:siteKey", s.handleUpdateSite)
	r.DELETE(mount+"/sites/:siteKey", s.handleDeleteSite)

	// Custom Domains CRUD & Cloudflare TLS lifecycle
	r.GET(mount+"/sites/:siteKey/domains", s.handleListDomains)
	r.POST(mount+"/sites/:siteKey/domains", s.handleBindDomain)
	r.PUT(mount+"/sites/:siteKey/domains/:id", s.handleUpdateDomain)
	r.DELETE(mount+"/sites/:siteKey/domains/:id", s.handleDeleteDomain)
	r.POST(mount+"/sites/:siteKey/domains/:id/refresh", s.handleRefreshDomain)

	// Inertia Vue 3 + pf-ui Admin Console
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

// ── Auth & Audit Helpers ─────────────────────────────────────────────────────

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireDomainsRead(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" && len(claims.Scopes) > 0 {
		if !claims.HasScope("svc-domains:domains.read") && !claims.HasScope("domains.read") && !claims.HasScope("svc-domains:domains.write") && !claims.HasScope("domains.write") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "domains.read scope required"})
			return nil, false
		}
	}
	return claims, true
}

func requireDomainsWrite(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) == 0 || claims.HasScope("svc-domains:domains.write") || claims.HasScope("domains.write") {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "domains.write scope required"})
		return nil, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !claims.HasScope("svc-domains:domains.write") && !claims.HasScope("domains.write") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller domains.write scope required"})
			return nil, false
		}
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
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

func extractUserAccessToken(c *gin.Context, claims *pfauth.Claims) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return strings.TrimPrefix(obo, "Bearer ")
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

func (s *server) auditAsync(c *gin.Context, claims *pfauth.Claims, action, target, detail string) {
	if s.pfc == nil {
		return
	}
	reqID := strings.TrimSpace(c.GetHeader("X-Request-Id"))
	userTok := extractUserAccessToken(c, claims)
	ip := c.ClientIP()
	ev := pfclient.AuditEvent{
		TenantID:  effectiveTenantID(claims),
		Service:   "svc-domains",
		Actor:     actorName(claims),
		Action:    action,
		Target:    target,
		Detail:    clipRunes(detail, 500),
		IP:        ip,
		RequestID: reqID,
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if reqID != "" {
			ctx = pfclient.WithRequestID(ctx, reqID)
		}
		if userTok != "" {
			ctx = pfclient.WithUserToken(ctx, userTok)
		}
		_ = s.pfc.AuditRecord(ctx, ev)
	}()
}

// ── Core Probe & Integration Handlers ────────────────────────────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, err := identity(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"service":  "svc-domains",
		"userId":   claims.UserId,
		"username": claims.Username,
		"role":     claims.Role,
		"tenantId": effectiveTenantID(claims),
		"svc":      claims.Svc,
	})
}

func (s *server) handleIntegrations(c *gin.Context) {
	if _, ok := requireDomainsRead(c); !ok {
		return
	}
	cfg, _ := s.cfg.Resolve(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{
		"cloudflare": gin.H{
			"enabled":     cfg.Enabled,
			"cnameTarget": cfg.CNAMETarget,
			"sslMethod":   cfg.SSLMethod,
			"source":      cfg.Source,
		},
	})
}

// ── Host Resolution ──────────────────────────────────────────────────────────

func (s *server) handleResolve(c *gin.Context) {
	claims, ok := requireDomainsRead(c)
	if !ok {
		return
	}
	host, err := normalizeHost(c.Query("host"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx := c.Request.Context()
	var (
		dom  *CustomDomain
		site *DomainSite
	)

	if claims.TokenType == "service" && claims.CallerSvc == "" {
		// Service-to-service host resolution is global (hosts are globally unique).
		dom, err = s.globalDomains.FirstWhere(ctx, "host = ?", host)
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve host"})
			return
		}
		site, err = s.globalSites.Find(ctx, dom.SiteID)
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load site"})
			return
		}
	} else {
		// User tokens are strictly tenant-isolated.
		tctx := pform.WithTenantID(ctx, effectiveTenantID(claims))
		dom, err = s.domains.FirstWhere(tctx, "host = ?", host)
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve host"})
			return
		}
		site, err = s.sites.Find(tctx, dom.SiteID)
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load site"})
			return
		}
	}

	primaryHost := dom.Host
	if !dom.IsPrimary {
		if prim, perr := s.globalDomains.FirstWhere(ctx, "site_id = ? AND is_primary = ?", site.ID, true); perr == nil && prim != nil && prim.Host != "" {
			primaryHost = prim.Host
		}
	}

	site.hydrate()
	dom.hydrate()

	c.JSON(http.StatusOK, gin.H{
		"host":         dom.Host,
		"primaryHost":  primaryHost,
		"tenantId":     site.TenantID,
		"onBrandColor": site.OnBrandColor,
		"seo":          site.SEOJSON,
		"meta":         site.MetaJSON,
		"site":         site,
		"domain":       dom,
	})
}

// ── Sites CRUD ───────────────────────────────────────────────────────────────

func (s *server) loadSiteViews(ctx context.Context, tenantID int, statusFilter string) ([]siteView, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	scopes := []func(*gorm.DB) *gorm.DB{
		func(q *gorm.DB) *gorm.DB { return q.Order("id DESC") },
	}
	if statusFilter != "" {
		scopes = append(scopes, func(q *gorm.DB) *gorm.DB { return q.Where("status = ?", statusFilter) })
	}
	sites, err := s.sites.All(tctx, scopes...)
	if err != nil {
		return nil, err
	}
	allDomains, err := s.domains.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("is_primary DESC, id ASC")
	})
	if err != nil {
		return nil, err
	}
	primaryBySite := make(map[int64]string, len(sites))
	countBySite := make(map[int64]int, len(sites))
	for _, d := range allDomains {
		countBySite[d.SiteID]++
		if d.IsPrimary || primaryBySite[d.SiteID] == "" {
			if d.IsPrimary {
				primaryBySite[d.SiteID] = d.Host
			} else if primaryBySite[d.SiteID] == "" {
				primaryBySite[d.SiteID] = d.Host
			}
		}
	}
	views := make([]siteView, 0, len(sites))
	for _, st := range sites {
		views = append(views, siteView{
			DomainSite:  st,
			PrimaryHost: primaryBySite[st.ID],
			DomainCount: countBySite[st.ID],
		})
	}
	return views, nil
}

func (s *server) handleListSites(c *gin.Context) {
	claims, ok := requireDomainsRead(c)
	if !ok {
		return
	}
	statusFilter := strings.ToLower(strings.TrimSpace(c.Query("status")))
	if statusFilter != "" {
		if _, err := validateSiteStatus(statusFilter); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	views, err := s.loadSiteViews(c.Request.Context(), effectiveTenantID(claims), statusFilter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list sites"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"sites": views})
}

func (s *server) handleCreateSite(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	var in struct {
		SiteKey     string          `json:"siteKey"`
		Name        string          `json:"name"`
		Tagline     string          `json:"tagline"`
		ThemePreset string          `json:"themePreset"`
		BrandColor  string          `json:"brandColor"`
		Locale      string          `json:"locale"`
		Currency    string          `json:"currency"`
		SEO         json.RawMessage `json:"seo"`
		Meta        json.RawMessage `json:"meta"`
		Status      string          `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid site payload"})
		return
	}

	siteKey, err := normalizeSiteKey(in.SiteKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := clipRunes(in.Name, 160)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	themePreset, brandColor, err := validateThemeAndBrand(in.ThemePreset, in.BrandColor)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	status, err := validateSiteStatus(in.Status)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	seoRaw, err := ensureJSONObject(in.SEO)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "seo " + err.Error()})
		return
	}
	metaRaw, err := ensureJSONObject(in.Meta)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "meta " + err.Error()})
		return
	}
	locale := strings.TrimSpace(in.Locale)
	if locale == "" {
		locale = "en"
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}

	tenantID := effectiveTenantID(claims)
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	site := DomainSite{
		TenantID:     tenantID,
		SiteKey:      siteKey,
		Name:         name,
		Tagline:      clipRunes(in.Tagline, 240),
		ThemePreset:  themePreset,
		BrandColor:   brandColor,
		OnBrandColor: computeOnBrand(brandColor),
		Locale:       clipRunes(locale, 32),
		Currency:     clipRunes(currency, 16),
		SEOJSON:      seoRaw,
		MetaJSON:     metaRaw,
		Status:       status,
	}
	if err := s.sites.Create(tctx, &site); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "siteKey already exists in this tenant"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create site"})
		return
	}

	s.auditAsync(c, claims, "domains.site.create", site.SiteKey, site.Name)
	c.JSON(http.StatusCreated, gin.H{"site": site})
}

func (s *server) lookupSite(c *gin.Context, tenantID int) (*DomainSite, bool) {
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return nil, false
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	site, err := s.sites.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "site not found"})
		return nil, false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load site"})
		return nil, false
	}
	return site, true
}

func (s *server) handleGetSite(c *gin.Context) {
	claims, ok := requireDomainsRead(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	domains, err := s.domains.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("site_id = ?", site.ID).Order("is_primary DESC, id ASC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load domains"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"site": site, "domains": domains})
}

func (s *server) handleUpdateSite(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}

	var in struct {
		Name        *string          `json:"name"`
		Tagline     *string          `json:"tagline"`
		ThemePreset *string          `json:"themePreset"`
		BrandColor  *string          `json:"brandColor"`
		Locale      *string          `json:"locale"`
		Currency    *string          `json:"currency"`
		SEO         *json.RawMessage `json:"seo"`
		Meta        *json.RawMessage `json:"meta"`
		Status      *string          `json:"status"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
		return
	}

	updates := map[string]any{}
	if in.Name != nil {
		name := clipRunes(*in.Name, 160)
		if name == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name cannot be empty"})
			return
		}
		site.Name = name
		updates["name"] = name
	}
	if in.Tagline != nil {
		site.Tagline = clipRunes(*in.Tagline, 240)
		updates["tagline"] = site.Tagline
	}
	if in.ThemePreset != nil || in.BrandColor != nil {
		tp := site.ThemePreset
		bc := site.BrandColor
		if in.ThemePreset != nil {
			tp = *in.ThemePreset
		}
		if in.BrandColor != nil {
			bc = *in.BrandColor
		}
		vtp, vbc, err := validateThemeAndBrand(tp, bc)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		site.ThemePreset = vtp
		site.BrandColor = vbc
		site.OnBrandColor = computeOnBrand(vbc)
		updates["theme_preset"] = vtp
		updates["brand_color"] = vbc
		updates["on_brand_color"] = site.OnBrandColor
	}
	if in.Locale != nil {
		loc := clipRunes(*in.Locale, 32)
		if loc == "" {
			loc = "en"
		}
		site.Locale = loc
		updates["locale"] = loc
	}
	if in.Currency != nil {
		cur := strings.ToUpper(clipRunes(*in.Currency, 16))
		if cur == "" {
			cur = "USD"
		}
		site.Currency = cur
		updates["currency"] = cur
	}
	if in.SEO != nil {
		seoRaw, err := ensureJSONObject(*in.SEO)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "seo " + err.Error()})
			return
		}
		site.SEOJSON = seoRaw
		updates["seo_json"] = seoRaw
	}
	if in.Meta != nil {
		metaRaw, err := ensureJSONObject(*in.Meta)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "meta " + err.Error()})
			return
		}
		site.MetaJSON = metaRaw
		updates["meta_json"] = metaRaw
	}
	if in.Status != nil {
		st, err := validateSiteStatus(*in.Status)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		site.Status = st
		updates["status"] = st
	}

	if len(updates) > 0 {
		site.UpdatedAt = time.Now().UTC()
		updates["updated_at"] = site.UpdatedAt
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := s.sites.Updates(tctx, site.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update site"})
			return
		}
	}

	s.auditAsync(c, claims, "domains.site.update", site.SiteKey, site.Name)
	c.JSON(http.StatusOK, gin.H{"site": site})
}

func (s *server) handleDeleteSite(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}

	ctx := c.Request.Context()
	tctx := pform.WithTenantID(ctx, tenantID)
	domains, err := s.domains.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("site_id = ?", site.ID)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load site domains"})
		return
	}

	_, cf := s.cfg.Resolve(ctx)
	if cf != nil {
		for _, d := range domains {
			if d.CFHostnameID != "" {
				rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				_ = cf.DeleteHostname(rctx, d.CFHostnameID)
				cancel()
			}
		}
	}

	if err := pform.Transaction(tctx, s.db, func(tx *gorm.DB) error {
		if err := tx.Where("tenant_id = ? AND site_id = ?", tenantID, site.ID).Delete(&CustomDomain{}).Error; err != nil {
			return err
		}
		return s.sites.WithTx(tx).Delete(tctx, site.ID)
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete site"})
		return
	}

	s.auditAsync(c, claims, "domains.site.delete", site.SiteKey, site.Name)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Custom Domains CRUD & Cloudflare Lifecycle ───────────────────────────────

func (s *server) handleListDomains(c *gin.Context) {
	claims, ok := requireDomainsRead(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	domains, err := s.domains.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("site_id = ?", site.ID).Order("is_primary DESC, id ASC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list domains"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"site": site, "domains": domains})
}

func (s *server) handleBindDomain(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}

	var in struct {
		Host      string `json:"host"`
		IsPrimary bool   `json:"isPrimary"`
		TLSStatus string `json:"tlsStatus"`
		Manual    bool   `json:"manual"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain payload"})
		return
	}

	host, err := normalizeHost(in.Host)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	tlsStatus, err := validateTLSStatus(in.TLSStatus)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx := c.Request.Context()
	// Check global host uniqueness before provisioning externally in Cloudflare.
	if exists, eErr := s.globalDomains.Exists(ctx, "host = ?", host); eErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check host availability"})
		return
	} else if exists {
		c.JSON(http.StatusConflict, gin.H{"error": "host is already bound", "code": "host_exists"})
		return
	}

	dom := CustomDomain{
		TenantID:            tenantID,
		SiteID:              site.ID,
		Host:                host,
		IsPrimary:           in.IsPrimary,
		TLSStatus:           tlsStatus,
		VerificationRecords: pform.RawJSON(`[]`),
	}
	if dom.TLSStatus == "active" {
		now := time.Now().UTC()
		dom.VerifiedAt = &now
	}

	var cfSt *cfState
	_, cf := s.cfg.Resolve(ctx)
	provisionedInCF := false
	if cf != nil && !in.Manual && cfManageable(host) {
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		h, cfErr := s.ensureOrAdoptHostname(rctx, cf, tenantID, site, host)
		cancel()
		if cfErr != nil {
			if errors.Is(cfErr, errDomainAlreadyRegisteredOnCF) {
				c.JSON(http.StatusConflict, gin.H{
					"error": "domain is already registered on Cloudflare and DNS ownership does not match this site",
					"code":  "domain_already_registered_on_cloudflare",
				})
				return
			}
			writeCFError(c, cfErr, "custom hostname")
			return
		}
		cf.ApplyCFState(&dom, h)
		cfSt = cfStateOf(h)
		provisionedInCF = true
	}

	tctx := pform.WithTenantID(ctx, tenantID)
	err = pform.Transaction(tctx, s.db, func(tx *gorm.DB) error {
		if dom.IsPrimary {
			if err := tx.Model(&CustomDomain{}).
				Where("tenant_id = ? AND site_id = ? AND is_primary = ?", tenantID, site.ID, true).
				Update("is_primary", false).Error; err != nil {
				return err
			}
		}
		return s.domains.WithTx(tx).Create(tctx, &dom)
	})
	if err != nil {
		if provisionedInCF && cf != nil && dom.CFHostnameID != "" {
			rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cf.DeleteHostname(rctx, dom.CFHostnameID)
			cancel()
		}
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "host is already bound", "code": "host_exists"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to bind domain"})
		return
	}

	s.auditAsync(c, claims, "domains.domain.bind", dom.Host, fmt.Sprintf("site=%s tls=%s", site.SiteKey, dom.TLSStatus))
	resp := gin.H{"domain": dom}
	if cfSt != nil {
		resp["cloudflare"] = cfSt
	}
	c.JSON(http.StatusCreated, resp)
}

func (s *server) handleUpdateDomain(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}
	domainID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || domainID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	var in struct {
		IsPrimary *bool   `json:"isPrimary"`
		TLSStatus *string `json:"tlsStatus"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	dom, err := s.domains.FirstWhere(tctx, "id = ? AND site_id = ?", domainID, site.ID)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load domain"})
		return
	}

	updates := map[string]any{}
	if in.IsPrimary != nil {
		dom.IsPrimary = *in.IsPrimary
		updates["is_primary"] = dom.IsPrimary
	}
	if in.TLSStatus != nil {
		st, verr := validateTLSStatus(*in.TLSStatus)
		if verr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": verr.Error()})
			return
		}
		dom.TLSStatus = st
		updates["tls_status"] = st
		if st == "active" && dom.VerifiedAt == nil {
			now := time.Now().UTC()
			dom.VerifiedAt = &now
			updates["verified_at"] = dom.VerifiedAt
		}
	}

	if len(updates) > 0 {
		dom.UpdatedAt = time.Now().UTC()
		updates["updated_at"] = dom.UpdatedAt
		err = pform.Transaction(tctx, s.db, func(tx *gorm.DB) error {
			if dom.IsPrimary {
				if err := tx.Model(&CustomDomain{}).
					Where("tenant_id = ? AND site_id = ? AND id <> ? AND is_primary = ?", tenantID, site.ID, dom.ID, true).
					Update("is_primary", false).Error; err != nil {
					return err
				}
			}
			return s.domains.WithTx(tx).Updates(tctx, dom.ID, updates)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update domain"})
			return
		}
	}

	s.auditAsync(c, claims, "domains.domain.update", dom.Host, fmt.Sprintf("site=%s primary=%v tls=%s", site.SiteKey, dom.IsPrimary, dom.TLSStatus))
	c.JSON(http.StatusOK, gin.H{"domain": dom})
}

func (s *server) handleDeleteDomain(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}
	domainID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || domainID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	ctx := c.Request.Context()
	tctx := pform.WithTenantID(ctx, tenantID)
	dom, err := s.domains.FirstWhere(tctx, "id = ? AND site_id = ?", domainID, site.ID)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load domain"})
		return
	}

	force := strings.EqualFold(c.Query("force"), "true") || c.Query("force") == "1"
	if dom.CFHostnameID != "" {
		_, cf := s.cfg.Resolve(ctx)
		if cf != nil {
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			derr := cf.DeleteHostname(rctx, dom.CFHostnameID)
			cancel()
			if derr != nil && !force {
				writeCFError(c, derr, "custom hostname deletion")
				return
			}
		}
	}

	if err := s.domains.Delete(tctx, dom.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete domain"})
		return
	}

	s.auditAsync(c, claims, "domains.domain.delete", dom.Host, fmt.Sprintf("site=%s", site.SiteKey))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *server) handleRefreshDomain(c *gin.Context) {
	claims, ok := requireDomainsWrite(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	site, ok := s.lookupSite(c, tenantID)
	if !ok {
		return
	}
	domainID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || domainID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	var in struct {
		Provision bool `json:"provision"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body", "code": "invalid_request"})
			return
		}
	}
	provision := in.Provision || strings.EqualFold(c.Query("provision"), "true") || c.Query("provision") == "1"

	ctx := c.Request.Context()
	_, cf := s.cfg.Resolve(ctx)
	if cf == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Cloudflare is not configured", "code": "cf_not_configured"})
		return
	}

	tctx := pform.WithTenantID(ctx, tenantID)
	dom, err := s.domains.FirstWhere(tctx, "id = ? AND site_id = ?", domainID, site.ID)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load domain"})
		return
	}

	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var h *cfHostname
	if dom.CFHostnameID == "" {
		if !provision {
			c.JSON(http.StatusConflict, gin.H{"error": "domain is not managed by Cloudflare", "code": "not_managed"})
			return
		}
		if !cfManageable(dom.Host) {
			c.JSON(http.StatusConflict, gin.H{"error": "this host cannot be validated publicly", "code": "host_not_manageable"})
			return
		}
		h, err = s.ensureOrAdoptHostname(rctx, cf, tenantID, site, dom.Host)
		if err != nil {
			if errors.Is(err, errDomainAlreadyRegisteredOnCF) {
				c.JSON(http.StatusConflict, gin.H{
					"error": "domain is already registered on Cloudflare and DNS ownership does not match this site",
					"code":  "domain_already_registered_on_cloudflare",
				})
				return
			}
			writeCFError(c, err, "custom hostname")
			return
		}
		dom.VerifiedAt = nil
	} else {
		h, err = cf.GetHostname(rctx, dom.CFHostnameID)
		if cfIsNotFound(err) {
			dom.CFHostnameID = ""
			dom.TLSStatus = "failed"
			dom.VerificationRecords = pform.RawJSON(`[]`)
			if serr := s.saveCFState(ctx, dom); serr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store domain status"})
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"domain": dom,
				"cloudflare": &cfState{
					HostnameStatus: "deleted",
					Errors:         []string{"custom hostname no longer exists in Cloudflare"},
				},
			})
			return
		}
		if err != nil {
			writeCFError(c, err, "status lookup")
			return
		}
	}

	cf.ApplyCFState(dom, h)
	if err := s.saveCFState(ctx, dom); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store domain status"})
		return
	}

	s.auditAsync(c, claims, "domains.domain.refresh", dom.Host, fmt.Sprintf("site=%s tls=%s", site.SiteKey, dom.TLSStatus))
	c.JSON(http.StatusOK, gin.H{
		"domain":     dom,
		"cloudflare": cfStateOf(h),
	})
}

// ── Inertia Vue 3 Admin Console ──────────────────────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"integrations": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			cfg, _ := s.cfg.Resolve(ctx.Request.Context())
			return map[string]any{
				"cloudflare": map[string]any{
					"enabled":     cfg.Enabled,
					"cnameTarget": cfg.CNAMETarget,
					"sslMethod":   cfg.SSLMethod,
					"source":      cfg.Source,
				},
			}, nil
		}),
		"sites": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.loadSiteViews(ctx.Request.Context(), tenantID, "")
		}),
		"domains": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
			sites, err := s.sites.All(tctx)
			if err != nil {
				return nil, err
			}
			siteByID := make(map[int64]DomainSite, len(sites))
			for _, st := range sites {
				siteByID[st.ID] = st
			}
			doms, err := s.domains.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("site_id DESC, is_primary DESC, id ASC")
			})
			if err != nil {
				return nil, err
			}
			out := make([]consoleDomainView, 0, len(doms))
			for _, d := range doms {
				st := siteByID[d.SiteID]
				out = append(out, consoleDomainView{
					CustomDomain: d,
					SiteKey:      st.SiteKey,
					SiteName:     st.Name,
				})
			}
			return out, nil
		}),
	})
}
