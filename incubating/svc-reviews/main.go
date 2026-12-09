// svc-reviews — Trustpilot Review Sync, Post-Order Invitation & Verified Review Reward Plugin for PlatFarm.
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
	mount         = "/api/reviews"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db                *gorm.DB
	units             *pform.TenantRepo[ReviewUnit]
	invitations       *pform.TenantRepo[ReviewInvitation]
	items             *pform.TenantRepo[ReviewItem]
	globalUnits       *pform.Repo[ReviewUnit]
	globalInvitations *pform.Repo[ReviewInvitation]
	globalItems       *pform.Repo[ReviewItem]
	pfc               *pfclient.Client
	vault             *secretVault
	tpTokens          *tpTokenCache
	externalHTTP      *http.Client
	endpoints         tpEndpoints
	inertia           *pfinertia.Engine
}

type unitStatsView struct {
	ReviewUnit
	InvitationCount int64 `json:"invitation_count"`
	ReviewCount     int64 `json:"review_count"`
	RewardedCount   int64 `json:"rewarded_count"`
}

func main() {
	pfauth.Load()

	otelShutdown, err := otelx.Init(context.Background(), "svc-reviews")
	if err != nil {
		log.Printf("otel init warning: %v", err)
	}

	dsn := pform.MustEnvDSN("REVIEWS_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate svc-reviews db: %v", err)
	}

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	gin.SetMode(gin.ReleaseMode)
	handler := metrics.Middleware("svc-reviews", srvObj.router())
	httpSrv := &http.Server{Addr: ":8080", Handler: handler}
	go func() {
		log.Println("svc-reviews listening on :8080")
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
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
		RootTitle: "口碑评价中心 (Trustpilot) · svc-reviews",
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
		db:                db,
		units:             pform.NewTenantRepo[ReviewUnit](db),
		invitations:       pform.NewTenantRepo[ReviewInvitation](db),
		items:             pform.NewTenantRepo[ReviewItem](db),
		globalUnits:       pform.NewRepo[ReviewUnit](db),
		globalInvitations: pform.NewRepo[ReviewInvitation](db),
		globalItems:       pform.NewRepo[ReviewItem](db),
		pfc:               pfc,
		vault:             newSecretVault(db, pfc),
		tpTokens:          newTPTokenCache(),
		externalHTTP:      pfnet.NewSafeExternalClient(12 * time.Second),
		endpoints:         defaultTPEndpoints(),
		inertia:           inertia,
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

	// Public Storefront Widget & Trustpilot Webhook endpoints (mount.public_routes)
	r.OPTIONS(mount+"/public/:siteKey/widget", s.handlePublicWidgetOptions)
	r.GET(mount+"/public/:siteKey/widget", s.handlePublicWidget)
	r.POST(mount+"/public/webhook/:siteKey", s.handlePublicWebhook)

	// Tenant-isolated Business Units / Sites CRUD & Trustpilot API Sync
	r.GET(mount+"/units", s.handleListUnits)
	r.POST(mount+"/units", s.handleCreateUnit)
	r.GET(mount+"/units/:siteKey", s.handleGetUnit)
	r.PUT(mount+"/units/:siteKey", s.handleUpdateUnit)
	r.DELETE(mount+"/units/:siteKey", s.handleDeleteUnit)
	r.POST(mount+"/units/:siteKey/sync", s.handleSyncUnit)

	// Tenant-isolated Review Items Moderation & Post-Order Automatic Invitations
	r.GET(mount+"/items", s.handleListItems)
	r.PATCH(mount+"/items/:id", s.handlePatchItem)
	r.GET(mount+"/invitations", s.handleListInvitations)
	r.POST(mount+"/invitations", s.handleCreateInvitation)

	// Authenticated Buyer Claim for Verified Order Review Reward
	r.POST(mount+"/claim", s.handleClaimReviewReward)

	// Embedded Inertia Vue 3 + pf-ui Admin Console (GET /console & GET /console/*)
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

// ── Auth, Role, Scope & Strict Multi-Tenant Boundary Helpers ─────────────────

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

// canOverrideTenant strictly limits ?tenantId= overrides to Platform Superadmin
// (role=="admin" && tenantId==0) or non-OBO internal service tokens.
// A Tenant Admin (role=="admin" && tenantId>0) can NEVER read or mutate another tenant!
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

func hasAnyReviewsScope(claims *pfauth.Claims, allowed ...string) bool {
	for _, sc := range allowed {
		if claims.HasScope("svc-reviews:"+sc) || claims.HasScope(sc) {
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
	return hasAnyReviewsScope(probe, allowed...)
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireReviewsRead(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyReviewsScope(claims, "reviews.read", "reviews.invite", "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.read scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.read scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "reviews.read", "reviews.invite", "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller reviews.read scope required"})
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

func requireReviewsInvite(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyReviewsScope(claims, "reviews.invite", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.invite scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.invite scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "reviews.invite", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller reviews.invite scope required"})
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

func requireReviewsSync(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyReviewsScope(claims, "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.sync scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.sync scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller reviews.sync scope required"})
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

func requireReviewsAdmin(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyReviewsScope(claims, "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.admin scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.admin scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller reviews.admin scope required"})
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

func (s *server) auditAsync(c *gin.Context, claims *pfauth.Claims, tenantID int, action, target, detail string) {
	if s.pfc == nil {
		return
	}
	reqID := strings.TrimSpace(c.GetHeader("X-Request-Id"))
	userTok := extractUserAccessToken(c, claims)
	ip := c.ClientIP()
	ev := pfclient.AuditEvent{
		TenantID:  tenantID,
		Service:   "svc-reviews",
		Actor:     actorName(claims),
		Action:    action,
		Target:    target,
		Detail:    clipStr(scrubEmails(detail, 380), 380),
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

func (s *server) capabilityMap(ctx context.Context) map[string]bool {
	return map[string]bool{
		"config":  s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/config"),
		"billing": s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/billing"),
		"lottery": s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/lottery"),
		"notify":  s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/notify"),
		"audit":   s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/audit"),
	}
}

// ── Probe Handler (/api/reviews/me) ──────────────────────────────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyReviewsScope(claims, "reviews.read", "reviews.invite", "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.read scope required"})
			return
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "reviews.read scope required"})
			return
		}
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "reviews.read", "reviews.invite", "reviews.sync", "reviews.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller reviews.read scope required"})
			return
		}
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"service":      "svc-reviews",
		"userId":       claims.UserId,
		"username":     claims.Username,
		"role":         claims.Role,
		"tenantId":     tid,
		"isSuperAdmin": claims.IsSuperAdmin(),
		"svc":          claims.Svc,
		"capabilities": s.capabilityMap(c.Request.Context()),
	})
}

// ── Public Storefront Widget & Trustpilot Webhook Handlers ───────────────────

func (s *server) applyWidgetCORS(c *gin.Context, unit *ReviewUnit) bool {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	c.Header("Access-Control-Allow-Methods", "GET, OPTIONS")
	c.Header("Access-Control-Allow-Headers", "Content-Type, If-None-Match")
	c.Header("Access-Control-Max-Age", "3600")

	if unit == nil || len(unit.Origins) == 0 {
		c.Header("Access-Control-Allow-Origin", "*")
		return true
	}
	c.Header("Vary", "Origin, If-None-Match")
	if origin == "" {
		return true
	}
	originHost, err := parseDomainHost(origin)
	if err != nil {
		return false
	}
	for _, allowed := range unit.Origins {
		if strings.EqualFold(allowed, originHost) {
			c.Header("Access-Control-Allow-Origin", origin)
			return true
		}
	}
	if strings.EqualFold(unit.Domain, originHost) {
		c.Header("Access-Control-Allow-Origin", origin)
		return true
	}
	return false
}

func (s *server) findPublicUnit(ctx context.Context, siteKey string, tenantIDOpt int) (*ReviewUnit, error) {
	q := s.db.WithContext(ctx).Model(&ReviewUnit{}).Where("site_key = ? AND enabled = ?", siteKey, true)
	if tenantIDOpt > 0 {
		q = q.Where("tenant_id = ?", tenantIDOpt)
	}
	var unit ReviewUnit
	if err := q.Order("id ASC").First(&unit).Error; err != nil {
		return nil, err
	}
	unit.Hydrate()
	return &unit, nil
}

func (s *server) handlePublicWidgetOptions(c *gin.Context) {
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	tid, _ := strconv.Atoi(strings.TrimSpace(c.Query("tenantId")))
	unit, _ := s.findPublicUnit(c.Request.Context(), siteKey, tid)
	if !s.applyWidgetCORS(c, unit) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "origin not allowed"})
		return
	}
	c.Status(http.StatusNoContent)
}

func etagMatches(ifNoneMatch, etag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	cleanTarget := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(ifNoneMatch, ",") {
		cand := strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if cand == cleanTarget {
			return true
		}
	}
	return false
}

func (s *server) handlePublicWidget(c *gin.Context) {
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tid := 0
	if rawTid := strings.TrimSpace(c.Query("tenantId")); rawTid != "" {
		parsed, pErr := strconv.Atoi(rawTid)
		if pErr != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
			return
		}
		tid = parsed
	}

	unit, err := s.findPublicUnit(c.Request.Context(), siteKey, tid)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found or disabled"})
		return
	}
	if !s.applyWidgetCORS(c, unit) {
		c.JSON(http.StatusForbidden, gin.H{"error": "origin not allowed"})
		return
	}

	limit := 12
	if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
		if n, lErr := strconv.Atoi(rawLim); lErr == nil && n > 0 {
			limit = n
		}
	}
	strictLocale := c.Query("strict_locale") == "1" || strings.EqualFold(c.Query("strict_locale"), "true")

	_, bodyBytes, etag, err := s.buildWidgetResponse(c.Request.Context(), unit, c.Query("locale"), strictLocale, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build storefront widget"})
		return
	}

	c.Header("ETag", etag)
	c.Header("Cache-Control", "public, max-age=60, stale-while-revalidate=300")
	if etagMatches(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", bodyBytes)
}

func extractWebhookToken(c *gin.Context) string {
	for _, h := range []string{"X-TP-Webhook-Token", "X-Trustpilot-Webhook-Token", "X-Webhook-Token"} {
		if v := strings.TrimSpace(c.GetHeader(h)); v != "" {
			return v
		}
	}
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

func (s *server) handlePublicWebhook(c *gin.Context) {
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	rawToken := extractWebhookToken(c)
	if rawToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing webhook token"})
		return
	}

	var candidates []ReviewUnit
	q := s.db.WithContext(c.Request.Context()).Where("site_key = ? AND enabled = ?", siteKey, true)
	if rawTid := strings.TrimSpace(c.Query("tenantId")); rawTid != "" {
		if tid, tErr := strconv.Atoi(rawTid); tErr == nil && tid > 0 {
			q = q.Where("tenant_id = ?", tid)
		}
	}
	if err := q.Find(&candidates).Error; err != nil || len(candidates) == 0 {
		// Dummy hash operation preserves constant-time profile when site is absent
		_ = verifySecretConstantTime(rawToken, strings.Repeat("0", 64), "")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid webhook credentials"})
		return
	}

	var matchedUnit *ReviewUnit
	for i := range candidates {
		u := &candidates[i]
		vaultSecret, _ := s.vault.Get(c.Request.Context(), u.TenantID, u.SiteKey, SecretWebhookSecret)
		if verifySecretConstantTime(rawToken, u.WebhookSecretHash, vaultSecret) && matchedUnit == nil {
			matchedUnit = u
		}
	}
	if matchedUnit == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid webhook credentials"})
		return
	}
	matchedUnit.Hydrate()

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	rawBody, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read webhook payload"})
		return
	}

	parsedReviews, err := parseWebhookReviews(rawBody, matchedUnit.DefaultLocale)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	outcome, err := s.ingestAndRewardReviews(c.Request.Context(), matchedUnit, parsedReviews, "webhook")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to process webhook reviews"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"site_key":  matchedUnit.SiteKey,
		"processed": outcome.Processed,
		"created":   outcome.Created,
		"updated":   outcome.Updated,
		"matched":   outcome.Matched,
		"rewarded":  outcome.Rewarded,
		"items":     outcome.Items,
	})
}

// ── Business Units CRUD & Sync Handlers ──────────────────────────────────────

type unitUpsertPayload struct {
	SiteKey      string   `json:"site_key"`
	SiteKeyCamel string   `json:"siteKey"`
	Name         *string  `json:"name"`
	Domain       *string  `json:"domain"`
	Origins      []string `json:"origins"`
	HasOrigins   bool     `json:"-"`
	Enabled      *bool    `json:"enabled"`

	BusinessUnitID      *string `json:"business_unit_id"`
	BusinessUnitIDCamel *string `json:"businessUnitId"`
	DefaultLocale       *string `json:"default_locale"`
	DefaultLocaleCamel  *string `json:"defaultLocale"`

	TPAPIKey           *string `json:"tp_api_key"`
	TPAPIKeyCamel      *string `json:"tpApiKey"`
	TPAPISecret        *string `json:"tp_api_secret"`
	TPAPISecretCamel   *string `json:"tpApiSecret"`
	TPAccessToken      *string `json:"tp_access_token"`
	TPAccessTokenCamel *string `json:"tpAccessToken"`
	WebhookSecret      *string `json:"webhook_secret"`
	WebhookSecretCamel *string `json:"webhookSecret"`

	RotateWebhookSecret      bool `json:"rotate_webhook_secret"`
	RotateWebhookSecretCamel bool `json:"rotateWebhookSecret"`

	AutoEmailEnabled      *bool   `json:"auto_email_enabled"`
	AutoEmailEnabledCamel *bool   `json:"autoEmailEnabled"`
	EmailSubjectTpl       *string `json:"email_subject_tpl"`
	EmailSubjectTplCamel  *string `json:"emailSubjectTpl"`
	RedirectURL           *string `json:"redirect_url"`
	RedirectURLCamel      *string `json:"redirectUrl"`

	RewardEnabled            *bool   `json:"reward_enabled"`
	RewardEnabledCamel       *bool   `json:"rewardEnabled"`
	RewardMinStars           *int    `json:"reward_min_stars"`
	RewardMinStarsCamel      *int    `json:"rewardMinStars"`
	RewardCoins              *int64  `json:"reward_coins"`
	RewardCoinsCamel         *int64  `json:"rewardCoins"`
	RewardDraws              *int    `json:"reward_draws"`
	RewardDrawsCamel         *int    `json:"rewardDraws"`
	LotteryCampaignCode      *string `json:"lottery_campaign_code"`
	LotteryCampaignCodeCamel *string `json:"lotteryCampaignCode"`
}

func pickStr(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

func pickBool(a, b *bool) *bool {
	if a != nil {
		return a
	}
	return b
}

func pickInt(a, b *int) *int {
	if a != nil {
		return a
	}
	return b
}

func pickInt64(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

func bindUnitUpsertPayload(c *gin.Context) (unitUpsertPayload, error) {
	var out unitUpsertPayload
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

func (s *server) applyUnitMutation(ctx context.Context, unit *ReviewUnit, in unitUpsertPayload, isCreate bool) (string, error) {
	if in.Name != nil {
		n := clipStr(*in.Name, 160)
		if n == "" {
			return "", fmt.Errorf("name cannot be empty")
		}
		unit.Name = n
	} else if isCreate && unit.Name == "" {
		unit.Name = unit.SiteKey
	}

	if in.Domain != nil {
		d, err := parseDomainHost(*in.Domain)
		if err != nil {
			return "", err
		}
		unit.Domain = d
	} else if isCreate && unit.Domain == "" {
		return "", fmt.Errorf("domain is required (e.g. www.clearfell.gg)")
	}

	if in.HasOrigins || isCreate {
		origins, err := normalizeOrigins(in.Origins)
		if err != nil {
			return "", err
		}
		rawOrigins, _ := json.Marshal(origins)
		unit.OriginsJSON = pform.RawJSON(rawOrigins)
		unit.Origins = origins
	}

	if in.Enabled != nil {
		unit.Enabled = *in.Enabled
	} else if isCreate {
		unit.Enabled = true
	}

	if bu := pickStr(in.BusinessUnitID, in.BusinessUnitIDCamel); bu != nil {
		unit.BusinessUnitID = clipStr(*bu, 128)
	}
	if dl := pickStr(in.DefaultLocale, in.DefaultLocaleCamel); dl != nil {
		unit.DefaultLocale = normalizeLocale(*dl, "en")
	} else if isCreate && unit.DefaultLocale == "" {
		unit.DefaultLocale = "en"
	}

	if ae := pickBool(in.AutoEmailEnabled, in.AutoEmailEnabledCamel); ae != nil {
		unit.AutoEmailEnabled = *ae
	} else if isCreate {
		unit.AutoEmailEnabled = true
	}
	if tpl := pickStr(in.EmailSubjectTpl, in.EmailSubjectTplCamel); tpl != nil {
		unit.EmailSubjectTpl = clipStr(*tpl, 200)
	}
	if rURL := pickStr(in.RedirectURL, in.RedirectURLCamel); rURL != nil {
		trimmed := strings.TrimSpace(*rURL)
		if trimmed != "" {
			if err := pfnet.ValidateExternalURL(trimmed); err != nil {
				return "", fmt.Errorf("invalid redirect_url: %w", err)
			}
		}
		unit.RedirectURL = trimmed
	}

	if re := pickBool(in.RewardEnabled, in.RewardEnabledCamel); re != nil {
		unit.RewardEnabled = *re
	}
	if rms := pickInt(in.RewardMinStars, in.RewardMinStarsCamel); rms != nil {
		if *rms < 1 || *rms > 5 {
			return "", fmt.Errorf("reward_min_stars must be between 1 and 5")
		}
		unit.RewardMinStars = *rms
	} else if isCreate && unit.RewardMinStars == 0 {
		unit.RewardMinStars = 1
	}
	if rc := pickInt64(in.RewardCoins, in.RewardCoinsCamel); rc != nil {
		if *rc < 0 || *rc > 1_000_000_000 {
			return "", fmt.Errorf("reward_coins must be >= 0")
		}
		unit.RewardCoins = *rc
	}
	if rd := pickInt(in.RewardDraws, in.RewardDrawsCamel); rd != nil {
		if *rd < 0 || *rd > 1000 {
			return "", fmt.Errorf("reward_draws must be between 0 and 1000")
		}
		unit.RewardDraws = *rd
	}
	if lcc := pickStr(in.LotteryCampaignCode, in.LotteryCampaignCodeCamel); lcc != nil {
		unit.LotteryCampaignCode = clipStr(*lcc, 96)
	}

	// Vault secrets (stored encrypted in svc-config + AES-256-GCM fallback; never stored in review_units)
	putVaultSecret := func(ptr *string, secretName string, flag *bool) error {
		if ptr == nil {
			return nil
		}
		val := strings.TrimSpace(*ptr)
		if err := s.vault.Put(ctx, unit.TenantID, unit.SiteKey, secretName, val); err != nil {
			return err
		}
		*flag = val != ""
		return nil
	}

	if err := putVaultSecret(pickStr(in.TPAPIKey, in.TPAPIKeyCamel), SecretTPAPIKey, &unit.TPAPIKeySet); err != nil {
		return "", err
	}
	if err := putVaultSecret(pickStr(in.TPAPISecret, in.TPAPISecretCamel), SecretTPAPISecret, &unit.TPAPISecretSet); err != nil {
		return "", err
	}
	if err := putVaultSecret(pickStr(in.TPAccessToken, in.TPAccessTokenCamel), SecretTPAccessToken, &unit.TPAccessTokenSet); err != nil {
		return "", err
	}

	var revealedWebhookSecret string
	customWH := pickStr(in.WebhookSecret, in.WebhookSecretCamel)
	rotateWH := in.RotateWebhookSecret || in.RotateWebhookSecretCamel

	switch {
	case customWH != nil && strings.TrimSpace(*customWH) != "":
		raw := strings.TrimSpace(*customWH)
		if len(raw) < 8 {
			return "", fmt.Errorf("webhook_secret must be at least 8 characters")
		}
		if err := s.vault.Put(ctx, unit.TenantID, unit.SiteKey, SecretWebhookSecret, raw); err != nil {
			return "", err
		}
		unit.WebhookSecretHash, unit.WebhookSecretPrefix = hashAndPrefixSecret(raw)
		revealedWebhookSecret = raw

	case isCreate || rotateWH || unit.WebhookSecretHash == "":
		raw, hashHex, prefix, err := generateWebhookSecret()
		if err != nil {
			return "", err
		}
		if err := s.vault.Put(ctx, unit.TenantID, unit.SiteKey, SecretWebhookSecret, raw); err != nil {
			return "", err
		}
		unit.WebhookSecretHash = hashHex
		unit.WebhookSecretPrefix = prefix
		revealedWebhookSecret = raw
	}

	unit.Hydrate()
	return revealedWebhookSecret, nil
}

func (s *server) listUnitsWithStats(ctx context.Context, tenantID int) ([]unitStatsView, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	units, err := s.units.All(tctx, func(db *gorm.DB) *gorm.DB {
		return db.Order("id ASC")
	})
	if err != nil {
		return nil, err
	}

	type countRow struct {
		SiteKey string
		Cnt     int64
	}
	invMap := map[string]int64{}
	var invRows []countRow
	_ = s.db.WithContext(ctx).Model(&ReviewInvitation{}).
		Select("site_key, COUNT(1) AS cnt").
		Where("tenant_id = ?", tenantID).
		Group("site_key").
		Scan(&invRows).Error
	for _, r := range invRows {
		invMap[r.SiteKey] = r.Cnt
	}

	type revAggRow struct {
		SiteKey  string
		Total    int64
		Rewarded int64
	}
	revMap := map[string]revAggRow{}
	var revRows []revAggRow
	_ = s.db.WithContext(ctx).Model(&ReviewItem{}).
		Select("site_key, COUNT(1) AS total, SUM(CASE WHEN reward_status = 'rewarded' THEN 1 ELSE 0 END) AS rewarded").
		Where("tenant_id = ?", tenantID).
		Group("site_key").
		Scan(&revRows).Error
	for _, r := range revRows {
		revMap[r.SiteKey] = r
	}

	out := make([]unitStatsView, 0, len(units))
	for i := range units {
		units[i].Hydrate()
		agg := revMap[units[i].SiteKey]
		out = append(out, unitStatsView{
			ReviewUnit:      units[i],
			InvitationCount: invMap[units[i].SiteKey],
			ReviewCount:     agg.Total,
			RewardedCount:   agg.Rewarded,
		})
	}
	return out, nil
}

func (s *server) handleListUnits(c *gin.Context) {
	_, tenantID, ok := requireReviewsRead(c)
	if !ok {
		return
	}
	views, err := s.listUnitsWithStats(c.Request.Context(), tenantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list review units"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"units": views})
}

func (s *server) handleCreateUnit(c *gin.Context) {
	claims, tenantID, ok := requireReviewsAdmin(c)
	if !ok {
		return
	}
	in, err := bindUnitUpsertPayload(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}
	rawKey := in.SiteKey
	if strings.TrimSpace(rawKey) == "" {
		rawKey = in.SiteKeyCamel
	}
	siteKey, err := normalizeSiteKey(rawKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	now := time.Now().UTC()
	unit := &ReviewUnit{
		TenantID:  tenantID,
		SiteKey:   siteKey,
		CreatedAt: now,
		UpdatedAt: now,
	}
	revealedSecret, err := s.applyUnitMutation(c.Request.Context(), unit, in, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if err := s.units.Create(tctx, unit); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("site_key %q already exists in tenant %d", siteKey, tenantID)})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create review unit"})
		return
	}
	unit.Hydrate()
	s.auditAsync(c, claims, tenantID, "reviews.unit.create", siteKey, fmt.Sprintf("domain=%s reward_enabled=%v", unit.Domain, unit.RewardEnabled))
	c.JSON(http.StatusCreated, gin.H{
		"unit":           unit,
		"webhook_secret": revealedSecret,
	})
}

func (s *server) handleGetUnit(c *gin.Context) {
	_, tenantID, ok := requireReviewsRead(c)
	if !ok {
		return
	}
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	unit.Hydrate()

	var invCount, revCount, rewardedCount int64
	_ = s.db.WithContext(c.Request.Context()).Model(&ReviewInvitation{}).
		Where("tenant_id = ? AND site_key = ?", tenantID, siteKey).Count(&invCount).Error
	_ = s.db.WithContext(c.Request.Context()).Model(&ReviewItem{}).
		Where("tenant_id = ? AND site_key = ?", tenantID, siteKey).Count(&revCount).Error
	_ = s.db.WithContext(c.Request.Context()).Model(&ReviewItem{}).
		Where("tenant_id = ? AND site_key = ? AND reward_status = ?", tenantID, siteKey, RewardStatusRewarded).Count(&rewardedCount).Error

	var recent []ReviewItem
	_ = s.db.WithContext(c.Request.Context()).Model(&ReviewItem{}).
		Where("tenant_id = ? AND site_key = ? AND visible = ?", tenantID, siteKey, true).
		Order("curated DESC, is_verified DESC, reviewed_at DESC, id DESC").
		Limit(10).
		Find(&recent).Error

	c.JSON(http.StatusOK, gin.H{
		"unit": unitStatsView{
			ReviewUnit:      *unit,
			InvitationCount: invCount,
			ReviewCount:     revCount,
			RewardedCount:   rewardedCount,
		},
		"recent_reviews": recent,
	})
}

func (s *server) handleUpdateUnit(c *gin.Context) {
	claims, tenantID, ok := requireReviewsAdmin(c)
	if !ok {
		return
	}
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	in, err := bindUnitUpsertPayload(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	unit.Hydrate()

	revealedSecret, err := s.applyUnitMutation(c.Request.Context(), unit, in, false)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().UTC()
	unit.UpdatedAt = now

	updates := map[string]any{
		"name":                  unit.Name,
		"domain":                unit.Domain,
		"origins_json":          unit.OriginsJSON,
		"enabled":               unit.Enabled,
		"business_unit_id":      unit.BusinessUnitID,
		"default_locale":        unit.DefaultLocale,
		"tp_api_key_set":        unit.TPAPIKeySet,
		"tp_api_secret_set":     unit.TPAPISecretSet,
		"tp_access_token_set":   unit.TPAccessTokenSet,
		"webhook_secret_hash":   unit.WebhookSecretHash,
		"webhook_secret_prefix": unit.WebhookSecretPrefix,
		"auto_email_enabled":    unit.AutoEmailEnabled,
		"email_subject_tpl":     unit.EmailSubjectTpl,
		"redirect_url":          unit.RedirectURL,
		"reward_enabled":        unit.RewardEnabled,
		"reward_min_stars":      unit.RewardMinStars,
		"reward_coins":          unit.RewardCoins,
		"reward_draws":          unit.RewardDraws,
		"lottery_campaign_code": unit.LotteryCampaignCode,
		"updated_at":            now,
	}
	if err := s.units.Updates(tctx, unit.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update review unit"})
		return
	}
	unit.Hydrate()
	s.auditAsync(c, claims, tenantID, "reviews.unit.update", siteKey, fmt.Sprintf("reward_enabled=%v min_stars=%d coins=%d draws=%d", unit.RewardEnabled, unit.RewardMinStars, unit.RewardCoins, unit.RewardDraws))

	resp := gin.H{"unit": unit}
	if revealedSecret != "" {
		resp["webhook_secret"] = revealedSecret
	}
	c.JSON(http.StatusOK, resp)
}

func (s *server) handleDeleteUnit(c *gin.Context) {
	claims, tenantID, ok := requireReviewsAdmin(c)
	if !ok {
		return
	}
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	// Clean dependent invitations/items explicitly for SQLite sessions without PRAGMA foreign_keys=ON
	_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ? AND unit_id = ?", tenantID, unit.ID).Delete(&ReviewInvitation{}).Error
	_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ? AND unit_id = ?", tenantID, unit.ID).Delete(&ReviewItem{}).Error
	if err := s.units.Delete(tctx, unit.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete review unit"})
		return
	}
	s.vault.DeleteAllForSite(c.Request.Context(), tenantID, siteKey)
	s.auditAsync(c, claims, tenantID, "reviews.unit.delete", siteKey, "deleted unit and purged vault secrets")
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": siteKey})
}

func (s *server) handleSyncUnit(c *gin.Context) {
	claims, tenantID, ok := requireReviewsSync(c)
	if !ok {
		return
	}
	siteKey, err := normalizeSiteKey(c.Param("siteKey"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	unit.Hydrate()

	summary, reviews, syncErr := s.fetchTrustpilotUnitAndReviews(c.Request.Context(), unit)
	now := time.Now().UTC()
	if syncErr != nil {
		_ = s.units.Updates(tctx, unit.ID, map[string]any{
			"last_sync_note": "error: " + clipStr(syncErr.Error(), 220),
			"updated_at":     now,
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": syncErr.Error()})
		return
	}

	outcome, err := s.ingestAndRewardReviews(c.Request.Context(), unit, reviews, "sync")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save synced reviews"})
		return
	}

	d1, d2, d3, d4, d5 := summary.Dist1, summary.Dist2, summary.Dist3, summary.Dist4, summary.Dist5
	if !summary.HasDistribution {
		d1, d2, d3, d4, d5 = s.computeLocalDistribution(c.Request.Context(), tenantID, siteKey)
	}
	totalReviews := summary.TotalReviews
	if totalReviews == 0 {
		totalReviews = d1 + d2 + d3 + d4 + d5
	}
	trustScore := summary.TrustScore
	if trustScore == 0 && totalReviews > 0 && (d1+d2+d3+d4+d5) > 0 {
		sumStars := float64(d1*1 + d2*2 + d3*3 + d4*4 + d5*5)
		trustScore = roundScore1(sumStars / float64(d1+d2+d3+d4+d5))
	}
	stars := summary.Stars
	if stars == 0 && trustScore > 0 {
		stars = starsFromTrustScore(trustScore)
	}

	note := fmt.Sprintf("ok: synced %d reviews (created=%d, matched=%d, rewarded=%d)",
		outcome.Processed, outcome.Created, outcome.Matched, outcome.Rewarded)
	updates := map[string]any{
		"trust_score":    trustScore,
		"stars":          stars,
		"total_reviews":  totalReviews,
		"dist_1":         d1,
		"dist_2":         d2,
		"dist_3":         d3,
		"dist_4":         d4,
		"dist_5":         d5,
		"last_synced_at": &now,
		"last_sync_note": note,
		"updated_at":     now,
	}
	if err := s.units.Updates(tctx, unit.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update synced metrics"})
		return
	}

	unit.TrustScore = trustScore
	unit.Stars = stars
	unit.TotalReviews = totalReviews
	unit.Dist1, unit.Dist2, unit.Dist3, unit.Dist4, unit.Dist5 = d1, d2, d3, d4, d5
	unit.LastSyncedAt = &now
	unit.LastSyncNote = note
	unit.Hydrate()

	s.auditAsync(c, claims, tenantID, "reviews.unit.sync", siteKey, note)
	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"unit":      unit,
		"processed": outcome.Processed,
		"created":   outcome.Created,
		"updated":   outcome.Updated,
		"matched":   outcome.Matched,
		"rewarded":  outcome.Rewarded,
	})
}

// ── Review Items Moderation Handlers ─────────────────────────────────────────

func (s *server) handleListItems(c *gin.Context) {
	_, tenantID, ok := requireReviewsRead(c)
	if !ok {
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	q := s.db.WithContext(c.Request.Context()).Model(&ReviewItem{}).Where("tenant_id = ?", tenantID)
	if sk := strings.TrimSpace(c.Query("site_key")); sk != "" {
		q = q.Where("site_key = ?", strings.ToLower(sk))
	} else if sk2 := strings.TrimSpace(c.Query("siteKey")); sk2 != "" {
		q = q.Where("site_key = ?", strings.ToLower(sk2))
	}
	if st := strings.TrimSpace(c.Query("stars")); st != "" {
		if n, err := strconv.Atoi(st); err == nil && n >= 1 && n <= 5 {
			q = q.Where("stars = ?", n)
		}
	}
	if rs := strings.TrimSpace(c.Query("reward_status")); rs != "" {
		q = q.Where("reward_status = ?", rs)
	}
	if cur := strings.TrimSpace(c.Query("curated")); cur == "1" || strings.EqualFold(cur, "true") {
		q = q.Where("curated = ?", true)
	}
	if ver := strings.TrimSpace(c.Query("verified")); ver == "1" || strings.EqualFold(ver, "true") {
		q = q.Where("is_verified = ?", true)
	}

	var list []ReviewItem
	if err := q.Order("reviewed_at DESC, id DESC").Limit(limit).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list review items"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": list})
}

type itemPatchPayload struct {
	Curated          *bool `json:"curated"`
	Visible          *bool `json:"visible"`
	RetryReward      bool  `json:"retry_reward"`
	RetryRewardCamel bool  `json:"retryReward"`
}

func (s *server) handlePatchItem(c *gin.Context) {
	claims, tenantID, ok := requireReviewsAdmin(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid review item id"})
		return
	}
	var in itemPatchPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	item, err := s.items.Find(tctx, id)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review item not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review item"})
		return
	}

	updates := map[string]any{"updated_at": time.Now().UTC()}
	if in.Curated != nil {
		updates["curated"] = *in.Curated
		item.Curated = *in.Curated
	}
	if in.Visible != nil {
		updates["visible"] = *in.Visible
		item.Visible = *in.Visible
	}
	if len(updates) > 1 {
		if err := s.items.Updates(tctx, item.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update review item"})
			return
		}
	}

	rewarded := false
	if in.RetryReward || in.RetryRewardCamel {
		if unit, uErr := s.units.FirstWhere(tctx, "site_key = ?", item.SiteKey); uErr == nil && unit != nil {
			unit.Hydrate()
			rewarded, _ = s.evaluateAndGrantReward(c.Request.Context(), unit, item, nil)
		}
	}

	s.auditAsync(c, claims, tenantID, "reviews.item.patch", fmt.Sprintf("item:%d", item.ID), fmt.Sprintf("curated=%v visible=%v rewarded=%v", item.Curated, item.Visible, rewarded))
	c.JSON(http.StatusOK, gin.H{"ok": true, "item": item, "rewarded": rewarded})
}

// ── Post-Order Automatic Invitations & Buyer Claim Handlers ──────────────────

func (s *server) handleListInvitations(c *gin.Context) {
	_, tenantID, ok := requireReviewsRead(c)
	if !ok {
		return
	}
	limit := 50
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	q := s.db.WithContext(c.Request.Context()).Model(&ReviewInvitation{}).Where("tenant_id = ?", tenantID)
	if sk := strings.TrimSpace(c.Query("site_key")); sk != "" {
		q = q.Where("site_key = ?", strings.ToLower(sk))
	} else if sk2 := strings.TrimSpace(c.Query("siteKey")); sk2 != "" {
		q = q.Where("site_key = ?", strings.ToLower(sk2))
	}
	if ord := strings.TrimSpace(c.Query("order_no")); ord != "" {
		q = q.Where("order_no = ?", ord)
	}

	var list []ReviewInvitation
	if err := q.Order("id DESC").Limit(limit).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list invitations"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"invitations": list})
}

type invitationCreatePayload struct {
	TenantID           *int   `json:"tenant_id"`
	TenantIDCamel      *int   `json:"tenantId"`
	SiteKey            string `json:"site_key"`
	SiteKeyCamel       string `json:"siteKey"`
	OrderNo            string `json:"order_no"`
	OrderNoCamel       string `json:"orderNo"`
	BuyerUserID        int    `json:"buyer_user_id"`
	BuyerUserIDCamel   int    `json:"buyerUserId"`
	CustomerEmail      string `json:"customer_email"`
	CustomerEmailCamel string `json:"customerEmail"`
	EmailHash          string `json:"email_hash"`
	EmailHashCamel     string `json:"emailHash"`
	CustomerName       string `json:"customer_name"`
	CustomerNameCamel  string `json:"customerName"`
	Locale             string `json:"locale"`
	RedirectURL        string `json:"redirect_url"`
	RedirectURLCamel   string `json:"redirectUrl"`
	SendEmail          *bool  `json:"send_email"`
	SendEmailCamel     *bool  `json:"sendEmail"`
}

func (s *server) handleCreateInvitation(c *gin.Context) {
	claims, tenantID, ok := requireReviewsInvite(c)
	if !ok {
		return
	}
	var in invitationCreatePayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}
	tenantID, ok = applyBodyTenantOverride(c, claims, tenantID, in.TenantID, in.TenantIDCamel)
	if !ok {
		return
	}

	// Extract raw email strictly into a local stack variable and immediately wipe struct fields
	// so raw customer email can NEVER leak into logs, audit trails, or DB columns.
	rawEmail := strings.TrimSpace(in.CustomerEmail)
	if rawEmail == "" {
		rawEmail = strings.TrimSpace(in.CustomerEmailCamel)
	}
	preHashed := strings.TrimSpace(in.EmailHash)
	if preHashed == "" {
		preHashed = strings.TrimSpace(in.EmailHashCamel)
	}
	emailHash := NormalizeAndHashEmail(rawEmail, preHashed)
	in.CustomerEmail = ""
	in.CustomerEmailCamel = ""

	rawKey := strings.TrimSpace(in.SiteKey)
	if rawKey == "" {
		rawKey = strings.TrimSpace(in.SiteKeyCamel)
	}
	siteKey, err := normalizeSiteKey(rawKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	orderNo := clipStr(strings.TrimSpace(in.OrderNo), 120)
	if orderNo == "" {
		orderNo = clipStr(strings.TrimSpace(in.OrderNoCamel), 120)
	}
	if orderNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required"})
		return
	}

	buyerUID := in.BuyerUserID
	if buyerUID <= 0 {
		buyerUID = in.BuyerUserIDCamel
	}
	if buyerUID < 0 {
		buyerUID = 0
	}

	custName := strings.TrimSpace(in.CustomerName)
	if custName == "" {
		custName = strings.TrimSpace(in.CustomerNameCamel)
	}
	safeDisplay := scrubEmails(custName, 80)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	unit.Hydrate()

	// Idempotent check on UNIQUE(tenant_id, site_key, order_no)
	if existing, fErr := s.invitations.FirstWhere(tctx, "site_key = ? AND order_no = ?", siteKey, orderNo); fErr == nil && existing != nil {
		c.JSON(http.StatusOK, gin.H{
			"ok":           true,
			"deduplicated": true,
			"invitation":   existing,
		})
		return
	}

	locale := normalizeLocale(in.Locale, unit.DefaultLocale)
	redirectURL := strings.TrimSpace(in.RedirectURL)
	if redirectURL == "" {
		redirectURL = strings.TrimSpace(in.RedirectURLCamel)
	}
	if redirectURL != "" {
		if err := pfnet.ValidateExternalURL(redirectURL); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid redirect_url: " + err.Error()})
			return
		}
	} else {
		redirectURL = unit.RedirectURL
	}

	// Prefer Trustpilot Invitation Link API when credentials are configured, else direct evaluate URL
	invURL, usedTPAPI, tpErr := s.createTrustpilotInvitationLink(c.Request.Context(), unit, tpInvitationRequest{
		OrderNo:       orderNo,
		CustomerEmail: rawEmail,
		CustomerName:  safeDisplay,
		Locale:        locale,
		RedirectURL:   redirectURL,
	})
	linkSource := LinkSourceEvaluateURL
	var noteParts []string
	if usedTPAPI && invURL != "" {
		linkSource = LinkSourceTrustpilotAPI
	} else {
		invURL = unit.EvaluateLink(orderNo)
		if tpErr != nil {
			noteParts = append(noteParts, "tp_fallback: "+clipStr(scrubEmails(tpErr.Error(), 120), 120))
		}
	}

	// Optional transactional invitation email via svc-notify
	sendEmailOpt := pickBool(in.SendEmail, in.SendEmailCamel)
	shouldEmail := unit.AutoEmailEnabled
	if sendEmailOpt != nil {
		shouldEmail = *sendEmailOpt
	}
	notifyStatus := NotifyStatusSkipped
	if shouldEmail && rawEmail != "" && s.pfc != nil {
		subj := unit.EmailSubjectTpl
		if subj == "" {
			subj = fmt.Sprintf("How was your order %s on %s?", orderNo, unit.Name)
		} else {
			subj = strings.ReplaceAll(subj, "{{order_no}}", orderNo)
			subj = strings.ReplaceAll(subj, "{{site_name}}", unit.Name)
		}
		greeting := "Hello"
		if safeDisplay != "" {
			greeting = "Hi " + safeDisplay
		}
		rewardHint := ""
		if unit.RewardEnabled && (unit.RewardCoins > 0 || unit.RewardDraws > 0) {
			rewardHint = "\n\nThank you for sharing your honest feedback as a verified customer!"
		}
		body := fmt.Sprintf("%s,\n\nThank you for completing order %s on %s.\nWe would love to hear your honest experience on Trustpilot:\n%s%s\n",
			greeting, orderNo, unit.Name, invURL, rewardHint)

		nctx, cancel := context.WithTimeout(c.Request.Context(), 2500*time.Millisecond)
		nErr := s.pfc.NotifySend(nctx, pfclient.NotifyRequest{
			Channel:  "email",
			To:       rawEmail,
			Subject:  subj,
			Body:     body,
			TenantID: tenantID,
		})
		cancel()
		if nErr != nil {
			notifyStatus = NotifyStatusFailed
			noteParts = append(noteParts, "notify: "+clipStr(scrubEmails(nErr.Error(), 120), 120))
		} else {
			notifyStatus = NotifyStatusSent
		}
	}

	now := time.Now().UTC()
	inv := &ReviewInvitation{
		TenantID:        tenantID,
		UnitID:          unit.ID,
		SiteKey:         siteKey,
		OrderNo:         orderNo,
		BuyerUserID:     buyerUID,
		EmailHash:       emailHash,
		CustomerDisplay: safeDisplay,
		Locale:          locale,
		InvitationURL:   invURL,
		LinkSource:      linkSource,
		NotifyStatus:    notifyStatus,
		NotifyNote:      clipStr(strings.Join(noteParts, "; "), 220),
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	if err := s.invitations.Create(tctx, inv); err != nil {
		if pform.IsUniqueViolation(err) {
			if existing, fErr := s.invitations.FirstWhere(tctx, "site_key = ? AND order_no = ?", siteKey, orderNo); fErr == nil && existing != nil {
				c.JSON(http.StatusOK, gin.H{"ok": true, "deduplicated": true, "invitation": existing})
				return
			}
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store review invitation"})
		return
	}

	// Out-of-order protection: if a review with reference_id == orderNo arrived before the invitation, link & reward now!
	var earlyItem ReviewItem
	if err := s.db.WithContext(c.Request.Context()).
		Where("tenant_id = ? AND site_key = ? AND reference_id = ?", tenantID, siteKey, orderNo).
		First(&earlyItem).Error; err == nil {
		earlyItem.IsVerified = true
		if earlyItem.BuyerUserID == 0 && buyerUID > 0 {
			earlyItem.BuyerUserID = buyerUID
		}
		_ = s.db.WithContext(c.Request.Context()).Model(&ReviewItem{}).
			Where("id = ? AND tenant_id = ?", earlyItem.ID, tenantID).
			Updates(map[string]any{
				"is_verified":   true,
				"buyer_user_id": earlyItem.BuyerUserID,
				"updated_at":    now,
			}).Error
		_ = s.invitations.Updates(tctx, inv.ID, map[string]any{
			"review_matched":    true,
			"matched_review_id": earlyItem.ExternalReviewID,
			"updated_at":        now,
		})
		inv.ReviewMatched = true
		inv.MatchedReviewID = earlyItem.ExternalReviewID
		_, _ = s.evaluateAndGrantReward(c.Request.Context(), unit, &earlyItem, inv)
	}

	s.auditAsync(c, claims, tenantID, "reviews.invitation.create", siteKey+":"+orderNo, fmt.Sprintf("source=%s notify=%s", linkSource, notifyStatus))
	c.JSON(http.StatusCreated, gin.H{
		"ok":           true,
		"deduplicated": false,
		"invitation":   inv,
	})
}

type claimReviewPayload struct {
	SiteKey              string `json:"site_key"`
	SiteKeyCamel         string `json:"siteKey"`
	OrderNo              string `json:"order_no"`
	OrderNoCamel         string `json:"orderNo"`
	ExternalReviewID     string `json:"external_review_id"`
	ExternalReviewIDAlt  string `json:"externalReviewId"`
}

func (s *server) handleClaimReviewReward(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if claims.UserId <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "authenticated user identity required to claim review reward"})
		return
	}
	tenantID, ok := resolveTenantID(c, claims)
	if !ok {
		return
	}

	var in claimReviewPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON payload"})
		return
	}
	rawKey := strings.TrimSpace(in.SiteKey)
	if rawKey == "" {
		rawKey = strings.TrimSpace(in.SiteKeyCamel)
	}
	siteKey, err := normalizeSiteKey(rawKey)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	orderNo := clipStr(strings.TrimSpace(in.OrderNo), 120)
	if orderNo == "" {
		orderNo = clipStr(strings.TrimSpace(in.OrderNoCamel), 120)
	}
	if orderNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "order_no is required"})
		return
	}
	extID := strings.TrimSpace(in.ExternalReviewID)
	if extID == "" {
		extID = strings.TrimSpace(in.ExternalReviewIDAlt)
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	unit, err := s.units.FirstWhere(tctx, "site_key = ?", siteKey)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "review unit not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load review unit"})
		return
	}
	unit.Hydrate()

	inv, err := s.invitations.FirstWhere(tctx, "site_key = ? AND order_no = ?", siteKey, orderNo)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "order invitation not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load order invitation"})
		return
	}
	// Ownership verification: strictly enforce that order_no belongs to claims.UserId!
	if inv.BuyerUserID <= 0 || inv.BuyerUserID != claims.UserId {
		c.JSON(http.StatusForbidden, gin.H{"error": "order does not belong to current user"})
		return
	}

	var item ReviewItem
	q := s.db.WithContext(c.Request.Context()).
		Where("tenant_id = ? AND site_key = ? AND reference_id = ?", tenantID, siteKey, orderNo)
	if extID != "" {
		q = q.Where("external_review_id = ?", extID)
	}
	if err := q.Order("id DESC").First(&item).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "verified review for this order has not been synced yet"})
		return
	}

	now := time.Now().UTC()
	if !item.IsVerified || item.BuyerUserID != claims.UserId {
		item.IsVerified = true
		item.BuyerUserID = claims.UserId
		_ = s.items.Updates(tctx, item.ID, map[string]any{
			"is_verified":   true,
			"buyer_user_id": claims.UserId,
			"updated_at":    now,
		})
	}
	if !inv.ReviewMatched || inv.MatchedReviewID != item.ExternalReviewID {
		_ = s.invitations.Updates(tctx, inv.ID, map[string]any{
			"review_matched":    true,
			"matched_review_id": item.ExternalReviewID,
			"updated_at":        now,
		})
	}

	alreadyRewarded := item.RewardStatus == RewardStatusRewarded
	rewardedNow, _ := s.evaluateAndGrantReward(c.Request.Context(), unit, &item, inv)
	c.JSON(http.StatusOK, gin.H{
		"ok":               true,
		"already_rewarded": alreadyRewarded,
		"rewarded":         rewardedNow || item.RewardStatus == RewardStatusRewarded,
		"item":             item,
	})
}

// ── Inertia Vue 3 + pf-ui Embedded Admin Console ─────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	_, tenantID, ok := requireReviewsRead(c)
	if !ok {
		return
	}

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.capabilityMap(ctx.Request.Context()), nil
		}),
		"units": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.listUnitsWithStats(ctx.Request.Context(), tenantID)
		}),
		"items": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			var list []ReviewItem
			err := s.db.WithContext(ctx.Request.Context()).
				Where("tenant_id = ?", tenantID).
				Order("reviewed_at DESC, id DESC").
				Limit(50).
				Find(&list).Error
			return list, err
		}),
		"invitations": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			var list []ReviewInvitation
			err := s.db.WithContext(ctx.Request.Context()).
				Where("tenant_id = ?", tenantID).
				Order("id DESC").
				Limit(50).
				Find(&list).Error
			return list, err
		}),
	})
}
