// svc-seo — Lightweight SEO URL Indexing Push & Multi-Platform Server-Side CAPI Hub/Relay Plugin for PlatFarm.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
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
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"platfarm/sdk/go/metrics"
	"platfarm/sdk/go/otelx"
)

const (
	mount         = "/api/seo"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db               *gorm.DB
	sites            *pform.TenantRepo[SeoSite]
	deliveries       *pform.TenantRepo[SeoDelivery]
	sessionSteps     *pform.TenantRepo[SEOSessionStep]
	globalSites      *pform.Repo[SeoSite]
	globalDeliveries *pform.Repo[SeoDelivery]
	pfc              *pfclient.Client
	vault            *secretVault
	googleTokens     *googleTokenCache
	externalHTTP     *http.Client
	internalHTTP     *http.Client
	endpoints        providerEndpoints
	inertia          *pfinertia.Engine
	wakeCh           chan struct{}
	workerActive     atomic.Bool
}

type siteStatsView struct {
	SeoSite
	QueuedCount  int64 `json:"queuedCount"`
	SuccessCount int64 `json:"successCount"`
	FailedCount  int64 `json:"failedCount"`
}

func main() {
	pfauth.Load()

	otelShutdown, err := otelx.Init(context.Background(), "svc-seo")
	if err != nil {
		log.Printf("otel init warning: %v", err)
	}

	dsn := pform.MustEnvDSN("SEO_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate svc-seo db: %v", err)
	}

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	bgCtx, bgCancel := context.WithCancel(context.Background())
	workerInterval := 10 * time.Second
	if raw := strings.TrimSpace(os.Getenv("SEO_WORKER_INTERVAL")); raw != "" {
		if d, pErr := time.ParseDuration(raw); pErr == nil && d > 0 {
			workerInterval = d
		}
	}
	srvObj.startWorker(bgCtx, workerInterval)

	gin.SetMode(gin.ReleaseMode)
	handler := metrics.Middleware("svc-seo", srvObj.router())
	httpSrv := &http.Server{Addr: ":8080", Handler: handler}
	go func() {
		log.Println("svc-seo listening on :8080")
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
	if otelShutdown != nil {
		_ = otelShutdown(ctx)
	}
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
		RootTitle: "SEO 收录与转化上报 · svc-seo",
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
				"userId":       claims.UserId,
				"username":     claims.Username,
				"role":         claims.Role,
				"tenantId":     effectiveTenantID(claims),
				"isSuperAdmin": claims.IsSuperAdmin(),
			},
		}
	})

	return &server{
		db:               db,
		sites:            pform.NewTenantRepo[SeoSite](db),
		deliveries:       pform.NewTenantRepo[SeoDelivery](db),
		sessionSteps:     pform.NewTenantRepo[SEOSessionStep](db),
		globalSites:      pform.NewRepo[SeoSite](db),
		globalDeliveries: pform.NewRepo[SeoDelivery](db),
		pfc:              pfc,
		vault:            newSecretVault(db, pfc),
		googleTokens:     newGoogleTokenCache(),
		externalHTTP:     pfnet.NewSafeExternalClient(12 * time.Second),
		internalHTTP:     &http.Client{Timeout: 8 * time.Second},
		endpoints:        defaultProviderEndpoints(),
		inertia:          inertia,
		wakeCh:           make(chan struct{}, 1),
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
	r.GET("/metrics", gin.WrapH(metrics.Handler()))

	// Contract test probe & capability flags
	r.GET(mount+"/me", s.handleMe)

	// Public endpoints (Kong public_routes)
	r.GET(mount+"/public/init.js", s.handlePublicInitJS)
	r.GET(mount+"/public/indexnow/:keyFile", s.handlePublicIndexNowKey)
	r.OPTIONS(mount+"/public/collect", s.corsCollectMiddleware())
	r.POST(mount+"/public/collect", s.corsCollectMiddleware(), s.handlePublicCollect)
	r.POST(mount+"/public/ingest", s.handlePublicIngest)

	// Tenant-isolated Sites management
	r.GET(mount+"/sites", s.handleListSites)
	r.POST(mount+"/sites", s.handleCreateSite)
	r.GET(mount+"/sites/:siteKey", s.handleGetSite)
	r.PUT(mount+"/sites/:siteKey", s.handleUpdateSite)
	r.DELETE(mount+"/sites/:siteKey", s.handleDeleteSite)

	// Tenant-isolated URL Indexing Push & Multi-Platform CAPI Conversion Report
	r.POST(mount+"/urls", s.handlePushURLs)
	r.POST(mount+"/conversions", s.handleReportConversion)

	// Tenant-isolated Delivery Queue Inspection, Flush & Retry
	r.GET(mount+"/deliveries", s.handleListDeliveries)
	r.POST(mount+"/deliveries/run", s.handleRunDeliveries)
	r.POST(mount+"/deliveries/:id/retry", s.handleRetryDelivery)

	// Tenant-isolated Single-Customer Journey Timeline, Active Dwell & AI Diagnosis
	r.GET(mount+"/sessions", s.handleListSessions)
	r.GET(mount+"/sessions/:sessionId", s.handleGetSessionTimeline)
	r.POST(mount+"/sessions/:sessionId/analyze", s.handleAnalyzeSession)

	// Embedded Inertia Vue 3 + pf-ui Admin Console (GET /console & GET /console/*)
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

// ── Auth, Role & Strict Multi-Tenant Boundary Helpers ────────────────────────

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.IdentityWithApp(authz, c.GetHeader("X-PF-User-Token"))
}

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

// canOverrideTenant strictly restricts cross-tenant ?tenantId= overrides to Platform Superadmin
// (role=="admin" && tenantId==0) or non-OBO internal service tokens.
// A tenant-level admin (role=="admin" && tenantId > 0) can NEVER access another tenant!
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
		raw = strings.TrimSpace(c.Query("tenant_id"))
	}
	if raw == "" {
		return own, true
	}
	qTid, err := strconv.Atoi(raw)
	if err != nil || qTid <= 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return 0, false
	}
	if !canOverrideTenant(claims) && qTid != own {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant access requires platform superadmin"})
		return 0, false
	}
	return qTid, true
}

func applyBodyTenantOverride(c *gin.Context, claims *pfauth.Claims, currentTenantID int, snakePtr, camelPtr *int) (int, bool) {
	ptr := snakePtr
	if ptr == nil {
		ptr = camelPtr
	}
	if ptr == nil {
		return currentTenantID, true
	}
	bTid := *ptr
	if bTid <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
		return 0, false
	}
	if !canOverrideTenant(claims) && bTid != effectiveTenantID(claims) {
		c.JSON(http.StatusForbidden, gin.H{"error": "cross-tenant access requires platform superadmin"})
		return 0, false
	}
	return bTid, true
}

func hasAnySeoScope(claims *pfauth.Claims, allowed ...string) bool {
	for _, sc := range allowed {
		if claims.HasScope("svc-seo:"+sc) || claims.HasScope(sc) {
			return true
		}
	}
	return false
}

func hasCallerOnlyScope(claims *pfauth.Claims, allowed ...string) bool {
	if claims == nil || len(claims.CallerScopes) == 0 {
		return false
	}
	probe := &pfauth.Claims{Scopes: claims.CallerScopes}
	return hasAnySeoScope(probe, allowed...)
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireSeoMeAuth(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnySeoScope(claims, "seo.read", "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.read scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.read scope required"})
			return nil, 0, false
		}
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "seo.read", "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller seo.read scope required"})
			return nil, 0, false
		}
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireSeoRead(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnySeoScope(claims, "seo.read", "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.read scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.read scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "seo.read", "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller seo.read scope required"})
			return nil, 0, false
		}
	}
	if claims.Role != "admin" && claims.Role != "operator" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
		return nil, 0, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireSeoPush(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnySeoScope(claims, "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.push scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.push scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "seo.push", "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller seo.push scope required"})
			return nil, 0, false
		}
	}
	if claims.Role != "admin" && claims.Role != "operator" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
		return nil, 0, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireSeoAdmin(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnySeoScope(claims, "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.admin scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "seo.admin scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "seo.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller seo.admin scope required"})
			return nil, 0, false
		}
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, 0, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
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

func (s *server) requestContextWithOBO(c *gin.Context, claims *pfauth.Claims) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	if ut := extractUserAccessToken(c, claims); ut != "" {
		ctx = pfclient.WithUserToken(ctx, ut)
	}
	return ctx
}

func (s *server) auditAsync(c *gin.Context, claims *pfauth.Claims, tenantID int, action, target, detail string) {
	if s.pfc == nil {
		return
	}
	reqID := strings.TrimSpace(c.GetHeader("X-Request-Id"))
	userTok := extractUserAccessToken(c, claims)
	ip := extractClientIP(c)
	ev := pfclient.AuditEvent{
		TenantID:  tenantID,
		Service:   "svc-seo",
		Actor:     actorName(claims),
		Action:    action,
		Target:    target,
		Detail:    clipStr(detail, 400),
		IP:        ip,
		RequestID: reqID,
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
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

// ── Probe & Site Management Handlers ─────────────────────────────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, tenantID, ok := requireSeoMeAuth(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"service":      "svc-seo",
		"userId":       claims.UserId,
		"username":     claims.Username,
		"role":         claims.Role,
		"tenantId":     tenantID,
		"isSuperAdmin": claims.IsSuperAdmin(),
		"svc":          claims.Svc,
		"capabilities": gin.H{
			"config":   s.pfc != nil && s.pfc.IsCapabilityAvailable(c.Request.Context(), "/api/config"),
			"ads":      s.pfc != nil && s.pfc.IsCapabilityAvailable(c.Request.Context(), "/api/ads"),
			"ai":       s.pfc != nil && s.pfc.IsCapabilityAvailable(c.Request.Context(), "/api/ai"),
			"realtime": s.pfc != nil && s.pfc.IsCapabilityAvailable(c.Request.Context(), "/api/realtime"),
			"audit":    s.pfc != nil && s.pfc.IsCapabilityAvailable(c.Request.Context(), "/api/audit"),
		},
	})
}

type siteUpsertPayload struct {
	SiteKey       string   `json:"siteKey"`
	SiteKeySnake  string   `json:"site_key"`
	Name          *string  `json:"name"`
	Enabled       *bool    `json:"enabled"`
	Mode          *string  `json:"mode"`
	Origins       []string `json:"origins"`
	HasOrigins    bool     `json:"-"`
	PrimaryOrigin *string  `json:"primaryOrigin"`
	PrimarySnake  *string  `json:"primary_origin"`

	RelayHubURL       *string `json:"relayHubUrl"`
	RelayHubURLSnake  *string `json:"relay_hub_url"`
	RelayIngestToken  *string `json:"relayIngestToken"`
	RelayIngestSnake  *string `json:"relay_ingest_token"`

	IndexNowEnabled     *bool   `json:"indexnowEnabled"`
	IndexNowSnake       *bool   `json:"indexnow_enabled"`
	IndexNowKey         *string `json:"indexnowKey"`
	IndexNowKeySnake    *string `json:"indexnow_key"`
	IndexNowKeyLocation *string `json:"indexnowKeyLocation"`
	IndexNowLocSnake    *string `json:"indexnow_key_location"`

	GoogleIndexingEnabled *bool   `json:"googleIndexingEnabled"`
	GoogleIndexingSnake   *bool   `json:"google_indexing_enabled"`
	GoogleSAJSON          *string `json:"googleSaJson"`
	GoogleSASnake         *string `json:"google_sa_json"`

	FBScrapeEnabled *bool `json:"fbScrapeEnabled"`
	FBScrapeSnake   *bool `json:"fb_scrape_enabled"`

	GA4Enabled       *bool   `json:"ga4Enabled"`
	GA4Snake         *bool   `json:"ga4_enabled"`
	GA4MeasurementID *string `json:"ga4MeasurementId"`
	GA4MeasureSnake  *string `json:"ga4_measurement_id"`
	GA4APISecret     *string `json:"ga4ApiSecret"`
	GA4SecretSnake   *string `json:"ga4_api_secret"`

	GoogleAdsEnabled       *bool   `json:"googleAdsEnabled"`
	GoogleAdsSnake         *bool   `json:"google_ads_enabled"`
	GoogleAdsAccount       *string `json:"googleAdsAccount"`
	GoogleAdsAcctSnake     *string `json:"google_ads_account"`
	GoogleConversionAction *string `json:"googleConversionAction"`
	GoogleConvActionSnake  *string `json:"google_conversion_action"`

	BingCAPIEnabled  *bool   `json:"bingCapiEnabled"`
	BingCAPISnake    *bool   `json:"bing_capi_enabled"`
	BingUETTagID     *string `json:"bingUetTagId"`
	BingUETSnake     *string `json:"bing_uet_tag_id"`
	BingEndpoint     *string `json:"bingEndpoint"`
	BingEndpSnake    *string `json:"bing_endpoint"`
	BingAPIKey       *string `json:"bingApiKey"`
	BingAPIKeySnake  *string `json:"bing_api_key"`

	FBCAPIEnabled    *bool   `json:"fbCapiEnabled"`
	FBCAPISnake      *bool   `json:"fb_capi_enabled"`
	FBPixelID        *string `json:"fbPixelId"`
	FBPixelSnake     *string `json:"fb_pixel_id"`
	FBTestEventCode  *string `json:"fbTestEventCode"`
	FBTestCodeSnake  *string `json:"fb_test_event_code"`
	FBAccessToken    *string `json:"fbAccessToken"`
	FBAccessSnake    *string `json:"fb_access_token"`

	AdsMirrorEnabled   *bool   `json:"adsMirrorEnabled"`
	AdsMirrorSnake     *bool   `json:"ads_mirror_enabled"`
	AdsMirrorMode      *string `json:"adsMirrorMode"`
	AdsMirrorModeSnake *string `json:"ads_mirror_mode"`
	AdsMirrorURL       *string `json:"adsMirrorUrl"`
	AdsMirrorURLSnake  *string `json:"ads_mirror_url"`
	AdsPurchaseToken   *string `json:"adsPurchaseToken"`
	AdsPurchaseSnake   *string `json:"ads_purchase_token"`

	RotateToken      bool `json:"rotateToken"`
	RotateTokenSnake bool `json:"rotate_token"`
}

func pickBoolPtr(a, b *bool) *bool {
	if a != nil {
		return a
	}
	return b
}

func pickStrPtr(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

func bindSiteUpsertPayload(c *gin.Context) (siteUpsertPayload, error) {
	var out siteUpsertPayload
	rawBytes, err := c.GetRawData()
	if err != nil {
		return out, err
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
		return out, err
	}
	if err := json.Unmarshal(rawBytes, &out); err != nil {
		return out, err
	}
	_, out.HasOrigins = rawMap["origins"]
	return out, nil
}

func validateSiteMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return ModeHub, nil
	}
	if m != ModeHub && m != ModeRelay {
		return "", fmt.Errorf("mode must be %q or %q", ModeHub, ModeRelay)
	}
	return m, nil
}

func validateAdsMirrorMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return AdsMirrorInternal, nil
	}
	if m != AdsMirrorInternal && m != AdsMirrorExternal {
		return "", fmt.Errorf("ads_mirror_mode must be %q or %q", AdsMirrorInternal, AdsMirrorExternal)
	}
	return m, nil
}

func (s *server) applySiteMutation(ctx context.Context, site *SeoSite, in siteUpsertPayload, isCreate bool) error {
	if in.Name != nil {
		n := clipStr(*in.Name, 160)
		if n == "" {
			return fmt.Errorf("name cannot be empty")
		}
		site.Name = n
	} else if isCreate && site.Name == "" {
		site.Name = site.SiteKey
	}

	if in.Enabled != nil {
		site.Enabled = *in.Enabled
	} else if isCreate {
		site.Enabled = true
	}

	if in.Mode != nil {
		m, err := validateSiteMode(*in.Mode)
		if err != nil {
			return err
		}
		site.Mode = m
	} else if isCreate && site.Mode == "" {
		site.Mode = ModeHub
	}

	if in.HasOrigins || isCreate {
		origins, err := normalizeOrigins(in.Origins)
		if err != nil {
			return err
		}
		rawOrigins, _ := json.Marshal(origins)
		site.OriginsJSON = pform.RawJSON(rawOrigins)
		site.Origins = origins
	}
	if p := pickStrPtr(in.PrimaryOrigin, in.PrimarySnake); p != nil {
		if strings.TrimSpace(*p) == "" {
			site.PrimaryOrigin = ""
		} else {
			h, err := parseOriginHost(*p)
			if err != nil {
				return fmt.Errorf("invalid primary_origin: %w", err)
			}
			site.PrimaryOrigin = h
		}
	}
	if site.PrimaryOrigin == "" && len(site.Origins) > 0 {
		site.PrimaryOrigin = site.Origins[0]
	}

	if rURL := pickStrPtr(in.RelayHubURL, in.RelayHubURLSnake); rURL != nil {
		trimmed := strings.TrimRight(strings.TrimSpace(*rURL), "/")
		if trimmed != "" {
			if err := pfnet.ValidateExternalURL(trimmed); err != nil {
				return fmt.Errorf("invalid relay_hub_url: %w", err)
			}
		}
		site.RelayHubURL = trimmed
	}

	if b := pickBoolPtr(in.IndexNowEnabled, in.IndexNowSnake); b != nil {
		site.IndexNowEnabled = *b
	}
	if k := pickStrPtr(in.IndexNowKey, in.IndexNowKeySnake); k != nil {
		kv := strings.TrimSpace(*k)
		if kv != "" && !indexNowKeyRE.MatchString(kv) {
			return fmt.Errorf("indexnow_key must be 8..128 alphanumeric/hyphen characters")
		}
		site.IndexNowKey = kv
	}
	if site.IndexNowKey == "" {
		genKey, err := generateIndexNowKey()
		if err != nil {
			return err
		}
		site.IndexNowKey = genKey
	}
	if loc := pickStrPtr(in.IndexNowKeyLocation, in.IndexNowLocSnake); loc != nil {
		lv := strings.TrimSpace(*loc)
		if lv != "" {
			if err := pfnet.ValidateExternalURL(lv); err != nil {
				return fmt.Errorf("invalid indexnow_key_location: %w", err)
			}
		}
		site.IndexNowKeyLocation = lv
	}

	if b := pickBoolPtr(in.GoogleIndexingEnabled, in.GoogleIndexingSnake); b != nil {
		site.GoogleIndexingEnabled = *b
	}
	if b := pickBoolPtr(in.FBScrapeEnabled, in.FBScrapeSnake); b != nil {
		site.FBScrapeEnabled = *b
	}

	if b := pickBoolPtr(in.GA4Enabled, in.GA4Snake); b != nil {
		site.GA4Enabled = *b
	}
	if m := pickStrPtr(in.GA4MeasurementID, in.GA4MeasureSnake); m != nil {
		site.GA4MeasurementID = clipStr(*m, 64)
	}

	if b := pickBoolPtr(in.GoogleAdsEnabled, in.GoogleAdsSnake); b != nil {
		site.GoogleAdsEnabled = *b
	}
	if a := pickStrPtr(in.GoogleAdsAccount, in.GoogleAdsAcctSnake); a != nil {
		site.GoogleAdsAccount = clipStr(*a, 64)
	}
	if ca := pickStrPtr(in.GoogleConversionAction, in.GoogleConvActionSnake); ca != nil {
		site.GoogleConversionAction = clipStr(*ca, 128)
	}

	if b := pickBoolPtr(in.BingCAPIEnabled, in.BingCAPISnake); b != nil {
		site.BingCAPIEnabled = *b
	}
	if t := pickStrPtr(in.BingUETTagID, in.BingUETSnake); t != nil {
		site.BingUETTagID = clipStr(*t, 64)
	}
	if ep := pickStrPtr(in.BingEndpoint, in.BingEndpSnake); ep != nil {
		epVal := strings.TrimSpace(*ep)
		if epVal != "" {
			if err := pfnet.ValidateExternalURL(epVal); err != nil {
				return fmt.Errorf("invalid bing_endpoint: %w", err)
			}
		}
		site.BingEndpoint = epVal
	}

	if b := pickBoolPtr(in.FBCAPIEnabled, in.FBCAPISnake); b != nil {
		site.FBCAPIEnabled = *b
	}
	if px := pickStrPtr(in.FBPixelID, in.FBPixelSnake); px != nil {
		site.FBPixelID = clipStr(*px, 64)
	}
	if tc := pickStrPtr(in.FBTestEventCode, in.FBTestCodeSnake); tc != nil {
		site.FBTestEventCode = clipStr(*tc, 64)
	}

	if b := pickBoolPtr(in.AdsMirrorEnabled, in.AdsMirrorSnake); b != nil {
		site.AdsMirrorEnabled = *b
	}
	if mm := pickStrPtr(in.AdsMirrorMode, in.AdsMirrorModeSnake); mm != nil {
		modeVal, err := validateAdsMirrorMode(*mm)
		if err != nil {
			return err
		}
		site.AdsMirrorMode = modeVal
	} else if site.AdsMirrorMode == "" {
		site.AdsMirrorMode = AdsMirrorInternal
	}
	if mu := pickStrPtr(in.AdsMirrorURL, in.AdsMirrorURLSnake); mu != nil {
		uVal := strings.TrimRight(strings.TrimSpace(*mu), "/")
		if uVal != "" {
			if err := pfnet.ValidateExternalURL(uVal); err != nil {
				return fmt.Errorf("invalid ads_mirror_url: %w", err)
			}
		}
		site.AdsMirrorURL = uVal
	}

	// Secret Vault updates (svc-config Encrypted:true + AES-256-GCM fallback; never stored in seo_sites)
	putSecret := func(ptr *string, secretName string, flag *bool, validate func(string) error) error {
		if ptr == nil {
			return nil
		}
		val := strings.TrimSpace(*ptr)
		if val != "" && validate != nil {
			if err := validate(val); err != nil {
				return err
			}
		}
		if err := s.vault.Put(ctx, site.TenantID, site.SiteKey, secretName, val); err != nil {
			return err
		}
		*flag = val != ""
		return nil
	}

	if err := putSecret(pickStrPtr(in.GoogleSAJSON, in.GoogleSASnake), SecretGoogleSA, &site.GoogleSASet, func(raw string) error {
		var sa googleServiceAccount
		if err := json.Unmarshal([]byte(raw), &sa); err != nil || strings.TrimSpace(sa.ClientEmail) == "" {
			return fmt.Errorf("google_sa_json must be valid Service Account JSON containing client_email and private_key")
		}
		if _, err := parseRSAPrivateKeyPEM(sa.PrivateKey); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if err := putSecret(pickStrPtr(in.GA4APISecret, in.GA4SecretSnake), SecretGA4APISecret, &site.GA4APISecretSet, nil); err != nil {
		return err
	}
	if err := putSecret(pickStrPtr(in.BingAPIKey, in.BingAPIKeySnake), SecretBingAPIKey, &site.BingAPIKeySet, nil); err != nil {
		return err
	}
	if err := putSecret(pickStrPtr(in.FBAccessToken, in.FBAccessSnake), SecretFBAccessToken, &site.FBAccessTokenSet, nil); err != nil {
		return err
	}
	if err := putSecret(pickStrPtr(in.RelayIngestToken, in.RelayIngestSnake), SecretRelayIngestToken, &site.RelayIngestTokenSet, nil); err != nil {
		return err
	}
	if err := putSecret(pickStrPtr(in.AdsPurchaseToken, in.AdsPurchaseSnake), SecretAdsPurchaseToken, &site.AdsPurchaseTokenSet, nil); err != nil {
		return err
	}

	return nil
}

func (s *server) loadSiteStatsViews(ctx context.Context, tenantID int) ([]siteStatsView, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	sites, err := s.sites.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("id DESC")
	})
	if err != nil {
		return nil, err
	}

	type countRow struct {
		SiteID int64  `gorm:"column:site_id"`
		Status string `gorm:"column:status"`
		Cnt    int64  `gorm:"column:cnt"`
	}
	var counts []countRow
	_ = s.db.WithContext(ctx).
		Table(pform.TableName("seo_deliveries")).
		Select("site_id, status, COUNT(1) AS cnt").
		Where("tenant_id = ?", tenantID).
		Group("site_id, status").
		Scan(&counts).Error

	queuedBySite := make(map[int64]int64, len(sites))
	okBySite := make(map[int64]int64, len(sites))
	failBySite := make(map[int64]int64, len(sites))
	for _, r := range counts {
		switch r.Status {
		case StatusQueued, StatusRetry:
			queuedBySite[r.SiteID] += r.Cnt
		case StatusSuccess:
			okBySite[r.SiteID] += r.Cnt
		case StatusFailed:
			failBySite[r.SiteID] += r.Cnt
		}
	}

	out := make([]siteStatsView, 0, len(sites))
	for i := range sites {
		sites[i].Hydrate()
		out = append(out, siteStatsView{
			SeoSite:      sites[i],
			QueuedCount:  queuedBySite[sites[i].ID],
			SuccessCount: okBySite[sites[i].ID],
			FailedCount:  failBySite[sites[i].ID],
		})
	}
	return out, nil
}

func (s *server) handleListSites(c *gin.Context) {
	_, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	views, err := s.loadSiteStatsViews(c.Request.Context(), tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list sites"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"sites": views})
}

func (s *server) handleCreateSite(c *gin.Context) {
	claims, tenantID, ok := requireSeoAdmin(c)
	if !ok {
		return
	}
	in, err := bindSiteUpsertPayload(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid site JSON payload"})
		return
	}
	rawKey := firstNonEmpty(in.SiteKey, in.SiteKeySnake)
	siteKey, err := normalizeSiteKey(rawKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	rawIngestToken, tokenHash, tokenPrefix, err := generateIngestToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate ingest token"})
		return
	}

	now := time.Now().UTC()
	site := SeoSite{
		TenantID:          tenantID,
		SiteKey:           siteKey,
		IngestTokenHash:   tokenHash,
		IngestTokenPrefix: tokenPrefix,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	oboCtx := s.requestContextWithOBO(c, claims)
	if err := s.applySiteMutation(oboCtx, &site, in, true); err != nil {
		s.vault.DeleteAllForSite(oboCtx, tenantID, siteKey)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if err := s.sites.Create(tctx, &site); err != nil {
		s.vault.DeleteAllForSite(oboCtx, tenantID, siteKey)
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "site_key already exists in this tenant"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create site"})
		return
	}
	site.Hydrate()

	s.auditAsync(c, claims, tenantID, "seo.site.create", site.SiteKey, fmt.Sprintf("mode=%s origins=%v", site.Mode, site.Origins))
	c.JSON(http.StatusCreated, gin.H{
		"site":        site,
		"ingestToken": rawIngestToken, // Returned ONCE on creation!
	})
}

func (s *server) lookupTenantSite(c *gin.Context, tenantID int, rawSiteKey string) (*SeoSite, bool) {
	siteKey, err := normalizeSiteKey(rawSiteKey)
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
	site.Hydrate()
	return site, true
}

func (s *server) handleGetSite(c *gin.Context) {
	_, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	site, ok := s.lookupTenantSite(c, tenantID, c.Param("siteKey"))
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"site": site})
}

func (s *server) handleUpdateSite(c *gin.Context) {
	claims, tenantID, ok := requireSeoAdmin(c)
	if !ok {
		return
	}
	site, ok := s.lookupTenantSite(c, tenantID, c.Param("siteKey"))
	if !ok {
		return
	}
	in, err := bindSiteUpsertPayload(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update JSON payload"})
		return
	}

	oboCtx := s.requestContextWithOBO(c, claims)
	if err := s.applySiteMutation(oboCtx, site, in, false); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var rotatedPlainToken string
	if in.RotateToken || in.RotateTokenSnake {
		rawTok, hashHex, prefix, tErr := generateIngestToken()
		if tErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to rotate ingest token"})
			return
		}
		rotatedPlainToken = rawTok
		site.IngestTokenHash = hashHex
		site.IngestTokenPrefix = prefix
	}
	site.UpdatedAt = time.Now().UTC()

	updates := map[string]any{
		"name":                    site.Name,
		"enabled":                 site.Enabled,
		"mode":                    site.Mode,
		"origins_json":            site.OriginsJSON,
		"primary_origin":          site.PrimaryOrigin,
		"ingest_token_hash":       site.IngestTokenHash,
		"ingest_token_prefix":     site.IngestTokenPrefix,
		"relay_hub_url":           site.RelayHubURL,
		"relay_ingest_token_set":  site.RelayIngestTokenSet,
		"indexnow_enabled":        site.IndexNowEnabled,
		"indexnow_key":            site.IndexNowKey,
		"indexnow_key_location":   site.IndexNowKeyLocation,
		"google_indexing_enabled": site.GoogleIndexingEnabled,
		"google_sa_set":           site.GoogleSASet,
		"fb_scrape_enabled":       site.FBScrapeEnabled,
		"ga4_enabled":             site.GA4Enabled,
		"ga4_measurement_id":      site.GA4MeasurementID,
		"ga4_api_secret_set":      site.GA4APISecretSet,
		"google_ads_enabled":      site.GoogleAdsEnabled,
		"google_ads_account":      site.GoogleAdsAccount,
		"google_conversion_action": site.GoogleConversionAction,
		"bing_capi_enabled":       site.BingCAPIEnabled,
		"bing_uet_tag_id":         site.BingUETTagID,
		"bing_endpoint":           site.BingEndpoint,
		"bing_api_key_set":        site.BingAPIKeySet,
		"fb_capi_enabled":         site.FBCAPIEnabled,
		"fb_pixel_id":             site.FBPixelID,
		"fb_test_event_code":      site.FBTestEventCode,
		"fb_access_token_set":     site.FBAccessTokenSet,
		"ads_mirror_enabled":      site.AdsMirrorEnabled,
		"ads_mirror_mode":         site.AdsMirrorMode,
		"ads_mirror_url":          site.AdsMirrorURL,
		"ads_purchase_token_set":  site.AdsPurchaseTokenSet,
		"updated_at":              site.UpdatedAt,
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if err := s.sites.Updates(tctx, site.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update site"})
		return
	}
	site.Hydrate()

	s.auditAsync(c, claims, tenantID, "seo.site.update", site.SiteKey, fmt.Sprintf("mode=%s rotateToken=%v", site.Mode, rotatedPlainToken != ""))
	resp := gin.H{"site": site}
	if rotatedPlainToken != "" {
		resp["ingestToken"] = rotatedPlainToken
	}
	c.JSON(http.StatusOK, resp)
}

func (s *server) handleDeleteSite(c *gin.Context) {
	claims, tenantID, ok := requireSeoAdmin(c)
	if !ok {
		return
	}
	site, ok := s.lookupTenantSite(c, tenantID, c.Param("siteKey"))
	if !ok {
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if err := pform.Transaction(tctx, s.db, func(tx *gorm.DB) error {
		if err := tx.Where("tenant_id = ? AND site_id = ?", tenantID, site.ID).Delete(&SeoDelivery{}).Error; err != nil {
			return err
		}
		if err := tx.Where("tenant_id = ? AND site_key = ?", tenantID, site.SiteKey).Delete(&SEOSessionStep{}).Error; err != nil {
			return err
		}
		return s.sites.WithTx(tx).Delete(tctx, site.ID)
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete site"})
		return
	}
	s.vault.DeleteAllForSite(s.requestContextWithOBO(c, claims), tenantID, site.SiteKey)
	s.auditAsync(c, claims, tenantID, "seo.site.delete", site.SiteKey, site.Name)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Authenticated URL Indexing Push & Multi-Platform CAPI Conversion Endpoints ──

func (s *server) handlePushURLs(c *gin.Context) {
	claims, tenantID, ok := requireSeoPush(c)
	if !ok {
		return
	}
	var in struct {
		TenantID      *int     `json:"tenant_id"`
		TenantIDCamel *int     `json:"tenantId"`
		SiteKey       string   `json:"site_key"`
		SiteKeyAlt    string   `json:"siteKey"`
		URL           string   `json:"url"`
		URLs          []string `json:"urls"`
		Action        string   `json:"action"`
		Channels      []string `json:"channels"`
		Async         bool     `json:"async"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid URL push JSON"})
		return
	}
	tenantID, ok = applyBodyTenantOverride(c, claims, tenantID, in.TenantID, in.TenantIDCamel)
	if !ok {
		return
	}
	site, ok := s.lookupTenantSite(c, tenantID, firstNonEmpty(in.SiteKey, in.SiteKeyAlt))
	if !ok {
		return
	}
	action, err := normalizeURLAction(in.Action)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	urls, err := validateTargetURLs(in.URL, in.URLs)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	rows, err := s.enqueueURLDeliveries(c.Request.Context(), site, urls, action, normalizeChannels(in.Channels))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue URL deliveries"})
		return
	}
	if !in.Async && c.Query("async") != "1" {
		rows = s.executeDeliveries(c.Request.Context(), rows)
	} else {
		s.notifyWorker()
	}

	s.auditAsync(c, claims, tenantID, "seo.urls.push", site.SiteKey, fmt.Sprintf("action=%s urls=%d deliveries=%d", action, len(urls), len(rows)))
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"siteKey":    site.SiteKey,
		"action":     action,
		"urlCount":   len(urls),
		"enqueued":   len(rows),
		"deliveries": rows,
	})
}

func (s *server) handleReportConversion(c *gin.Context) {
	claims, tenantID, ok := requireSeoPush(c)
	if !ok {
		return
	}
	var in ConversionInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid conversion JSON"})
		return
	}
	tenantID, ok = applyBodyTenantOverride(c, claims, tenantID, in.TenantID, in.TenantIDCamel)
	if !ok {
		return
	}
	site, ok := s.lookupTenantSite(c, tenantID, in.ResolvedSiteKey())
	if !ok {
		return
	}
	if strings.EqualFold(strings.TrimSpace(in.Event), "purchase") && strings.TrimSpace(in.OrderNo) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required for purchase conversion"})
		return
	}

	payload, err := NormalizeConversionInput(&in, site, extractClientIP(c), c.GetHeader("User-Agent"), time.Now().UnixMilli())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	_ = s.recordSessionStep(c.Request.Context(), site, payload)

	rows, err := s.enqueueConversionDeliveries(c.Request.Context(), site, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue conversion deliveries"})
		return
	}
	if !in.Async && c.Query("async") != "1" {
		rows = s.executeDeliveries(c.Request.Context(), rows)
	} else {
		s.notifyWorker()
	}

	s.auditAsync(c, claims, tenantID, "seo.conversion.report", site.SiteKey, fmt.Sprintf("event=%s orderNo=%s deliveries=%d", payload.Event, payload.OrderNo, len(rows)))
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"siteKey":    site.SiteKey,
		"eventId":    payload.EventID,
		"enqueued":   len(rows),
		"deliveries": rows,
	})
}

// ── Delivery Queue Query, Manual Run & Single-Item Retry ─────────────────────

func (s *server) queryTenantDeliveries(ctx context.Context, tenantID int, siteKey, kind, channel, status string, page, limit int) (*pform.Page[SeoDelivery], error) {
	if page < 1 {
		page = 1
	}
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	scopes := []func(*gorm.DB) *gorm.DB{
		func(q *gorm.DB) *gorm.DB { return q.Order("id DESC") },
	}
	if sk := strings.ToLower(strings.TrimSpace(siteKey)); sk != "" {
		scopes = append(scopes, func(q *gorm.DB) *gorm.DB { return q.Where("site_key = ?", sk) })
	}
	if kd := strings.ToLower(strings.TrimSpace(kind)); kd != "" {
		scopes = append(scopes, func(q *gorm.DB) *gorm.DB { return q.Where("kind = ?", kd) })
	}
	if ch := strings.ToLower(strings.TrimSpace(channel)); ch != "" {
		scopes = append(scopes, func(q *gorm.DB) *gorm.DB { return q.Where("channel = ?", ch) })
	}
	if st := strings.ToLower(strings.TrimSpace(status)); st != "" {
		scopes = append(scopes, func(q *gorm.DB) *gorm.DB { return q.Where("status = ?", st) })
	}
	return s.deliveries.Paginate(tctx, page, limit, scopes...)
}

func (s *server) handleListDeliveries(c *gin.Context) {
	_, tenantID, ok := requireSeoRead(c)
	if !ok {
		return
	}
	siteKey := firstNonEmpty(c.Query("site_key"), c.Query("siteKey"))
	page, _ := strconv.Atoi(c.Query("page"))
	limit, _ := strconv.Atoi(c.Query("limit"))

	pg, err := s.queryTenantDeliveries(c.Request.Context(), tenantID, siteKey, c.Query("kind"), c.Query("channel"), c.Query("status"), page, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to query deliveries"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"deliveries":  pg.Data,
		"total":       pg.Total,
		"currentPage": pg.CurrentPage,
		"perPage":     pg.PerPage,
		"lastPage":    pg.LastPage,
	})
}

func (s *server) handleRunDeliveries(c *gin.Context) {
	claims, tenantID, ok := requireSeoPush(c)
	if !ok {
		return
	}
	var in struct {
		Limit int  `json:"limit"`
		Force bool `json:"force"`
	}
	_ = c.ShouldBindJSON(&in)
	if c.Query("force") == "1" || strings.EqualFold(c.Query("force"), "true") {
		in.Force = true
	}

	processed, err := s.processTenantQueue(c.Request.Context(), tenantID, in.Limit, in.Force)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to run delivery queue"})
		return
	}
	var succeeded, retried, failed int
	for _, d := range processed {
		switch d.Status {
		case StatusSuccess:
			succeeded++
		case StatusRetry:
			retried++
		case StatusFailed:
			failed++
		}
	}
	s.auditAsync(c, claims, tenantID, "seo.deliveries.run", "queue", fmt.Sprintf("processed=%d ok=%d retry=%d fail=%d", len(processed), succeeded, retried, failed))
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"processed":  len(processed),
		"succeeded":  succeeded,
		"retried":    retried,
		"failed":     failed,
		"deliveries": processed,
	})
}

func (s *server) handleRetryDelivery(c *gin.Context) {
	claims, tenantID, ok := requireSeoPush(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid delivery id"})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	d, err := s.deliveries.Find(tctx, id)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "delivery not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load delivery"})
		return
	}

	now := time.Now().UTC()
	d.Status = StatusQueued
	d.NextRunAt = now
	_ = s.deliveries.Updates(tctx, d.ID, map[string]any{
		"status":      StatusQueued,
		"next_run_at": now,
		"updated_at":  now,
	})

	res := s.executeDeliveries(c.Request.Context(), []SeoDelivery{*d})
	updated := *d
	if len(res) > 0 {
		updated = res[0]
	}
	s.auditAsync(c, claims, tenantID, "seo.delivery.retry", fmt.Sprintf("delivery:%d", d.ID), fmt.Sprintf("channel=%s status=%s", updated.Channel, updated.Status))
	c.JSON(http.StatusOK, gin.H{"ok": true, "delivery": updated})
}

// ── Inertia Vue 3 + pf-ui Embedded Admin Console ─────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	claims, tenantID, ok := requireSeoMeAuth(c)
	if !ok {
		return
	}
	canRead := claims.TokenType == "service" || claims.TokenType == "app" || claims.Role == "admin" || claims.Role == "operator"

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return map[string]any{
				"config":   s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx.Request.Context(), "/api/config"),
				"ads":      s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx.Request.Context(), "/api/ads"),
				"ai":       s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx.Request.Context(), "/api/ai"),
				"realtime": s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx.Request.Context(), "/api/realtime"),
			}, nil
		}),
		"sites": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			if !canRead {
				return []siteStatsView{}, nil
			}
			return s.loadSiteStatsViews(ctx.Request.Context(), tenantID)
		}),
		"deliveries": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			if !canRead {
				return []SeoDelivery{}, nil
			}
			pg, err := s.queryTenantDeliveries(ctx.Request.Context(), tenantID, "", "", "", "", 1, 80)
			if err != nil {
				return nil, err
			}
			return pg.Data, nil
		}),
		"sessions": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			if !canRead {
				return []SessionSummary{}, nil
			}
			return s.loadRecentSessions(ctx.Request.Context(), tenantID, "", "", "", 50)
		}),
	})
}
