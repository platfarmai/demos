// svc-bounty — UGC Video Promotion Bounty, Anti-Spoof Tagging, Compliant Metadata Inspection & Differential Milestone Payout Center.
package main

import (
	"context"
	"embed"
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
	mount         = "/api/bounty"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db           *gorm.DB
	campaigns    *pform.TenantRepo[BountyCampaign]
	claims       *pform.TenantRepo[BountyClaim]
	submissions  *pform.TenantRepo[BountySubmission]
	payouts      *pform.TenantRepo[BountyTierPayout]
	pfc          *pfclient.Client
	externalHTTP *http.Client
	inertia      *pfinertia.Engine
}

func main() {
	pfauth.Load()

	otelShutdown, err := otelx.Init(context.Background(), "svc-bounty")
	if err != nil {
		log.Printf("otel init warning: %v", err)
	}

	dsn := pform.MustEnvDSN("BOUNTY_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate svc-bounty db: %v", err)
	}

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	gin.SetMode(gin.ReleaseMode)
	handler := metrics.Middleware("svc-bounty", srvObj.router())
	httpSrv := &http.Server{Addr: ":8080", Handler: handler}
	go func() {
		log.Println("svc-bounty listening on :8080")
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
		RootTitle: "视频宣发悬赏 · svc-bounty",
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
				"canReview":    isReviewerOrAdminClaims(claims),
				"canAdmin":     isAdminClaims(claims),
			},
		}
	})

	return &server{
		db:           db,
		campaigns:    pform.NewTenantRepo[BountyCampaign](db),
		claims:       pform.NewTenantRepo[BountyClaim](db),
		submissions:  pform.NewTenantRepo[BountySubmission](db),
		payouts:      pform.NewTenantRepo[BountyTierPayout](db),
		pfc:          pfc,
		externalHTTP: pfnet.NewSafeExternalClient(10 * time.Second),
		inertia:      inertia,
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

	// Public storefront showcase (Kong public_routes: GET /public/*)
	r.GET(mount+"/public/campaigns", s.handlePublicCampaigns)

	// Contract test probe & creator dashboard
	r.GET(mount+"/me", s.handleMe)

	// Campaigns CRUD & Creator Anti-Spoof Tag Claim
	r.GET(mount+"/campaigns", s.handleListCampaigns)
	r.POST(mount+"/campaigns", s.handleCreateCampaign)
	r.GET(mount+"/campaigns/:code", s.handleGetCampaign)
	r.PUT(mount+"/campaigns/:code", s.handleUpdateCampaign)
	r.DELETE(mount+"/campaigns/:code", s.handleDeleteCampaign)
	r.POST(mount+"/campaigns/:code/claim", s.handleClaimCampaign)

	// Video Submissions, Compliant Inspection & Differential Milestone Review
	r.GET(mount+"/submissions", s.handleListSubmissions)
	r.POST(mount+"/submissions", s.handleCreateSubmission)
	r.POST(mount+"/submissions/review", s.handleReviewSubmissionBody) // MCP tool compatible route
	r.GET(mount+"/submissions/:subNo", s.handleGetSubmission)
	r.POST(mount+"/submissions/:subNo/inspect", s.handleInspectSubmission)
	r.POST(mount+"/submissions/:subNo/review", s.handleReviewSubmissionParam)
	r.POST(mount+"/submissions/:subNo/sync-payouts", s.handleSyncSubmissionPayouts)

	// Embedded Inertia Vue 3 + pf-ui Admin & Creator Console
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

// canOverrideTenant strictly restricts cross-tenant ?tenant_id= / ?tenantId= overrides
// to Platform Superadmin (role=="admin" && tenantId==0) or non-OBO internal service tokens.
// A tenant-level admin (role=="admin" && tenantId > 0) can NEVER access or mutate another tenant!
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
	raw := strings.TrimSpace(c.Query("tenant_id"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("tenantId"))
	}
	if raw == "" {
		return own, true
	}
	qTid, err := strconv.Atoi(raw)
	if err != nil || qTid <= 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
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

func hasAnyBountyScope(claims *pfauth.Claims, allowed ...string) bool {
	for _, sc := range allowed {
		if claims.HasScope("svc-bounty:"+sc) || claims.HasScope(sc) {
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
	return hasAnyBountyScope(probe, allowed...)
}

func isAdminClaims(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) == 0 && claims.TokenType == "service" {
			return true
		}
		return hasAnyBountyScope(claims, "bounty.admin")
	}
	return claims.Role == "admin"
}

func isReviewerOrAdminClaims(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) == 0 && claims.TokenType == "service" {
			return true
		}
		return hasAnyBountyScope(claims, "bounty.review", "bounty.admin")
	}
	return claims.Role == "admin" || claims.Role == "reviewer"
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireBountyRead(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if (claims.TokenType == "service" || claims.TokenType == "app") && len(claims.Scopes) > 0 {
		if !hasAnyBountyScope(claims, "bounty.read", "bounty.submit", "bounty.review", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.read scope required"})
			return nil, 0, false
		}
	}
	if claims.TokenType == "app" && len(claims.Scopes) == 0 {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.read scope required"})
		return nil, 0, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "bounty.read", "bounty.submit", "bounty.review", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller bounty.read scope required"})
			return nil, 0, false
		}
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireBountySubmit(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyBountyScope(claims, "bounty.submit", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.submit scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.submit scope required"})
			return nil, 0, false
		}
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "bounty.submit", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller bounty.submit scope required"})
			return nil, 0, false
		}
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireBountyReview(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyBountyScope(claims, "bounty.review", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.review scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.review scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "bounty.review", "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller bounty.review scope required"})
			return nil, 0, false
		}
	}
	if claims.Role != "admin" && claims.Role != "reviewer" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or reviewer role required"})
		return nil, 0, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func requireBountyAdmin(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyBountyScope(claims, "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.admin scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "bounty.admin scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "bounty.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller bounty.admin scope required"})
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
	ip := c.ClientIP()
	ev := pfclient.AuditEvent{
		TenantID:  tenantID,
		Service:   "svc-bounty",
		Actor:     actorName(claims),
		Action:    action,
		Target:    target,
		Detail:    clipRunes(detail, 400),
		IP:        ip,
		RequestID: reqID,
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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

func (s *server) capabilitiesMap(ctx context.Context) map[string]bool {
	if s.pfc == nil {
		return map[string]bool{}
	}
	cCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return map[string]bool{
		"billing": s.pfc.IsCapabilityAvailable(cCtx, "/api/billing"),
		"lottery": s.pfc.IsCapabilityAvailable(cCtx, "/api/lottery"),
		"scout":   s.pfc.IsCapabilityAvailable(cCtx, "/api/scout"),
		"file":    s.pfc.IsCapabilityAvailable(cCtx, "/api/file"),
		"audit":   s.pfc.IsCapabilityAvailable(cCtx, "/api/audit"),
		"notify":  s.pfc.IsCapabilityAvailable(cCtx, "/api/notify"),
	}
}

// ── Public Storefront Showcase ───────────────────────────────────────────────

func (s *server) handlePublicCampaigns(c *gin.Context) {
	rawTid := strings.TrimSpace(c.Query("tenant_id"))
	if rawTid == "" {
		rawTid = strings.TrimSpace(c.Query("tenantId"))
	}
	tenantID := 1
	if rawTid != "" {
		parsed, err := strconv.Atoi(rawTid)
		if err != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
			return
		}
		tenantID = parsed
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	camps, err := s.campaigns.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true).Order("id DESC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaigns"})
		return
	}
	for i := range camps {
		hydrateCampaign(&camps[i])
	}

	topSubs, _ := s.submissions.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("status = ?", "approved").
			Order("likes_count DESC, shares_count DESC, views_count DESC, id DESC").
			Limit(20)
	})
	showcase := make([]PublicShowcaseItem, 0, len(topSubs))
	for _, sub := range topSubs {
		creator := sub.AuthorHandle
		if creator == "" {
			creator = maskUsername(sub.Username, sub.UserID)
		}
		showcase = append(showcase, PublicShowcaseItem{
			SubNo:             sub.SubNo,
			CampaignCode:      sub.CampaignCode,
			Creator:           creator,
			AuthorHandle:      sub.AuthorHandle,
			Platform:          sub.Platform,
			VideoURL:          sub.VideoURL,
			VideoTitle:        sub.VideoTitle,
			ViewsCount:        sub.ViewsCount,
			LikesCount:        sub.LikesCount,
			SharesCount:       sub.SharesCount,
			TotalCoinsAwarded: sub.TotalCoinsAwarded,
			TotalDrawsAwarded: sub.TotalDrawsAwarded,
			CreatedAt:         sub.CreatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"tenant_id": tenantID,
		"campaigns": camps,
		"showcase":  showcase,
	})
}

func maskUsername(username string, userID int) string {
	u := strings.TrimSpace(username)
	if u == "" {
		return fmt.Sprintf("Creator#%d", userID)
	}
	runes := []rune(u)
	if len(runes) <= 2 {
		return string(runes[0]) + "***"
	}
	return string(runes[:2]) + "***"
}

// ── Creator Self-Service & Contract Probe (/api/bounty/me) ──────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)

	myClaims := make([]BountyClaim, 0)
	mySubs := make([]BountySubmission, 0)
	var totalCoins int64
	var totalDraws int
	var approvedCount int

	if claims.UserId > 0 {
		if cl, err := s.claims.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("user_id = ?", claims.UserId).Order("id DESC")
		}); err == nil {
			myClaims = cl
		}
		if subs, err := s.submissions.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("user_id = ?", claims.UserId).Order("id DESC")
		}); err == nil {
			s.attachPayoutsBatch(c.Request.Context(), tenantID, subs)
			mySubs = subs
			for _, sub := range mySubs {
				totalCoins += sub.TotalCoinsAwarded
				totalDraws += sub.TotalDrawsAwarded
				if sub.Status == "approved" {
					approvedCount++
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"user_id":        claims.UserId,
		"userId":         claims.UserId,
		"username":       claims.Username,
		"role":           claims.Role,
		"tenant_id":      tenantID,
		"tenantId":       tenantID,
		"is_super_admin": claims.IsSuperAdmin(),
		"capabilities":   s.capabilitiesMap(c.Request.Context()),
		"claims":         myClaims,
		"submissions":    mySubs,
		"summary": gin.H{
			"claimed_campaigns":   len(myClaims),
			"submission_count":    len(mySubs),
			"approved_count":      approvedCount,
			"total_coins_awarded": totalCoins,
			"total_draws_awarded": totalDraws,
		},
	})
}

// ── Campaign Management ──────────────────────────────────────────────────────

type campaignPayload struct {
	Code                 string        `json:"code"`
	Title                string        `json:"title"`
	Description          string        `json:"description"`
	Enabled              *bool         `json:"enabled"`
	AllowedPlatforms     any           `json:"allowed_platforms"`
	AllowedPlatformsC    any           `json:"allowedPlatforms"`
	RequiredKeyword      *string       `json:"required_keyword"`
	RequiredKeywordC     *string       `json:"requiredKeyword"`
	RequireClaimTag      *bool         `json:"require_claim_tag"`
	RequireClaimTagC     *bool         `json:"requireClaimTag"`
	AutoPayoutVerified   *bool         `json:"auto_payout_verified"`
	AutoPayoutVerifiedC  *bool         `json:"autoPayoutVerified"`
	LotteryCampaignCode  *string       `json:"lottery_campaign_code"`
	LotteryCampaignCodeC *string       `json:"lotteryCampaignCode"`
	Tiers                []BountyTier  `json:"tiers"`
	TiersJSON            pform.RawJSON `json:"tiers_json"`
}

func (s *server) handleListCampaigns(c *gin.Context) {
	_, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)

	var enabledFilter *bool
	if rawE := strings.TrimSpace(c.Query("enabled")); rawE != "" {
		val := strings.EqualFold(rawE, "true") || rawE == "1"
		enabledFilter = &val
	}

	list, err := s.campaigns.All(tctx, func(q *gorm.DB) *gorm.DB {
		if enabledFilter != nil {
			q = q.Where("enabled = ?", *enabledFilter)
		}
		return q.Order("id DESC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.hydrateCampaignsWithStats(c.Request.Context(), tenantID, list)
	c.JSON(http.StatusOK, gin.H{"campaigns": list})
}

func (s *server) hydrateCampaignsWithStats(ctx context.Context, tenantID int, list []BountyCampaign) {
	for i := range list {
		hydrateCampaign(&list[i])
	}
	if len(list) == 0 {
		return
	}

	type claimCountRow struct {
		CampaignCode string
		Cnt          int64
	}
	var claimCounts []claimCountRow
	_ = s.db.WithContext(ctx).Model(&BountyClaim{}).
		Select("campaign_code, COUNT(1) AS cnt").
		Where("tenant_id = ?", tenantID).
		Group("campaign_code").
		Scan(&claimCounts).Error
	claimMap := make(map[string]int64, len(claimCounts))
	for _, r := range claimCounts {
		claimMap[r.CampaignCode] = r.Cnt
	}

	type subAggRow struct {
		CampaignCode string
		TotalCnt     int64
		ApprovedCnt  int64
		CoinsSum     int64
		DrawsSum     int64
	}
	var subAggs []subAggRow
	_ = s.db.WithContext(ctx).Model(&BountySubmission{}).
		Select("campaign_code, COUNT(1) AS total_cnt, COALESCE(SUM(CASE WHEN status = 'approved' THEN 1 ELSE 0 END), 0) AS approved_cnt, COALESCE(SUM(total_coins_awarded), 0) AS coins_sum, COALESCE(SUM(total_draws_awarded), 0) AS draws_sum").
		Where("tenant_id = ?", tenantID).
		Group("campaign_code").
		Scan(&subAggs).Error
	subMap := make(map[string]subAggRow, len(subAggs))
	for _, r := range subAggs {
		subMap[r.CampaignCode] = r
	}

	for i := range list {
		list[i].ClaimsCount = claimMap[list[i].Code]
		if agg, ok := subMap[list[i].Code]; ok {
			list[i].SubmissionsCount = agg.TotalCnt
			list[i].ApprovedCount = agg.ApprovedCnt
			list[i].TotalCoinsAwarded = agg.CoinsSum
			list[i].TotalDrawsAwarded = int(agg.DrawsSum)
		}
	}
}

func (s *server) handleCreateCampaign(c *gin.Context) {
	claims, tenantID, ok := requireBountyAdmin(c)
	if !ok {
		return
	}
	var in campaignPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid campaign payload"})
		return
	}

	code := strings.ToLower(strings.TrimSpace(in.Code))
	if !reCodeSlug.MatchString(code) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required (2-64 alphanumeric/hyphen/underscore chars)"})
		return
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "title is required"})
		return
	}

	rawPlatforms := in.AllowedPlatforms
	if rawPlatforms == nil {
		rawPlatforms = in.AllowedPlatformsC
	}
	platformsCSV, pErr := normalizeAllowedPlatformsField(rawPlatforms)
	if pErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": pErr.Error()})
		return
	}

	_, tiersJSON, tErr := validateAndNormalizeTiers(in.Tiers, in.TiersJSON)
	if tErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": tErr.Error()})
		return
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	requireClaimTag := true
	if in.RequireClaimTag != nil {
		requireClaimTag = *in.RequireClaimTag
	} else if in.RequireClaimTagC != nil {
		requireClaimTag = *in.RequireClaimTagC
	}
	autoPayout := false
	if in.AutoPayoutVerified != nil {
		autoPayout = *in.AutoPayoutVerified
	} else if in.AutoPayoutVerifiedC != nil {
		autoPayout = *in.AutoPayoutVerifiedC
	}
	reqKeyword := ""
	if in.RequiredKeyword != nil {
		reqKeyword = strings.TrimSpace(*in.RequiredKeyword)
	} else if in.RequiredKeywordC != nil {
		reqKeyword = strings.TrimSpace(*in.RequiredKeywordC)
	}
	lotteryCode := ""
	if in.LotteryCampaignCode != nil {
		lotteryCode = strings.TrimSpace(*in.LotteryCampaignCode)
	} else if in.LotteryCampaignCodeC != nil {
		lotteryCode = strings.TrimSpace(*in.LotteryCampaignCodeC)
	}

	now := time.Now().UTC()
	camp := BountyCampaign{
		TenantID:            tenantID,
		Code:                code,
		Title:               title,
		Description:         strings.TrimSpace(in.Description),
		Enabled:             enabled,
		AllowedPlatforms:    platformsCSV,
		RequiredKeyword:     reqKeyword,
		RequireClaimTag:     requireClaimTag,
		AutoPayoutVerified:  autoPayout,
		LotteryCampaignCode: lotteryCode,
		TiersJSON:           tiersJSON,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if err := s.campaigns.Create(tctx, &camp); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("campaign code %q already exists in this tenant", code)})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	hydrateCampaign(&camp)

	s.auditAsync(c, claims, tenantID, "bounty.campaign.create", "campaign:"+camp.Code, camp.Title)
	c.JSON(http.StatusCreated, gin.H{"campaign": camp})
}

func (s *server) handleGetCampaign(c *gin.Context) {
	_, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	code := strings.ToLower(strings.TrimSpace(c.Param("code")))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	camp, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	hydrateCampaign(camp)
	c.JSON(http.StatusOK, gin.H{"campaign": camp})
}

func (s *server) handleUpdateCampaign(c *gin.Context) {
	claims, tenantID, ok := requireBountyAdmin(c)
	if !ok {
		return
	}
	code := strings.ToLower(strings.TrimSpace(c.Param("code")))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	existing, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var in campaignPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid campaign update payload"})
		return
	}

	updates := map[string]any{
		"updated_at": time.Now().UTC(),
	}
	if strings.TrimSpace(in.Title) != "" {
		updates["title"] = strings.TrimSpace(in.Title)
	}
	if in.Description != "" || c.Request.ContentLength > 0 {
		if strings.TrimSpace(in.Description) != "" {
			updates["description"] = strings.TrimSpace(in.Description)
		}
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}
	rawPlatforms := in.AllowedPlatforms
	if rawPlatforms == nil {
		rawPlatforms = in.AllowedPlatformsC
	}
	if rawPlatforms != nil {
		platformsCSV, pErr := normalizeAllowedPlatformsField(rawPlatforms)
		if pErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": pErr.Error()})
			return
		}
		updates["allowed_platforms"] = platformsCSV
	}
	if in.RequiredKeyword != nil {
		updates["required_keyword"] = strings.TrimSpace(*in.RequiredKeyword)
	} else if in.RequiredKeywordC != nil {
		updates["required_keyword"] = strings.TrimSpace(*in.RequiredKeywordC)
	}
	if in.RequireClaimTag != nil {
		updates["require_claim_tag"] = *in.RequireClaimTag
	} else if in.RequireClaimTagC != nil {
		updates["require_claim_tag"] = *in.RequireClaimTagC
	}
	if in.AutoPayoutVerified != nil {
		updates["auto_payout_verified"] = *in.AutoPayoutVerified
	} else if in.AutoPayoutVerifiedC != nil {
		updates["auto_payout_verified"] = *in.AutoPayoutVerifiedC
	}
	if in.LotteryCampaignCode != nil {
		updates["lottery_campaign_code"] = strings.TrimSpace(*in.LotteryCampaignCode)
	} else if in.LotteryCampaignCodeC != nil {
		updates["lottery_campaign_code"] = strings.TrimSpace(*in.LotteryCampaignCodeC)
	}
	if len(in.Tiers) > 0 || (len(in.TiersJSON) > 0 && string(in.TiersJSON) != "null") {
		_, tiersJSON, tErr := validateAndNormalizeTiers(in.Tiers, in.TiersJSON)
		if tErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": tErr.Error()})
			return
		}
		updates["tiers_json"] = tiersJSON
	}

	if err := s.campaigns.Updates(tctx, existing.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updated, _ := s.campaigns.Find(tctx, existing.ID)
	hydrateCampaign(updated)

	s.auditAsync(c, claims, tenantID, "bounty.campaign.update", "campaign:"+code, updated.Title)
	c.JSON(http.StatusOK, gin.H{"campaign": updated})
}

func (s *server) handleDeleteCampaign(c *gin.Context) {
	claims, tenantID, ok := requireBountyAdmin(c)
	if !ok {
		return
	}
	code := strings.ToLower(strings.TrimSpace(c.Param("code")))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	existing, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := s.campaigns.Delete(tctx, existing.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditAsync(c, claims, tenantID, "bounty.campaign.delete", "campaign:"+code, existing.Title)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Step 1: Creator Claims Anti-Spoof Tag ────────────────────────────────────

func (s *server) getOrCreateClaim(ctx context.Context, tenantID int, campaignCode string, userID int, username string) (*BountyClaim, bool, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	existing, err := s.claims.FirstWhere(tctx, "campaign_code = ? AND user_id = ?", campaignCode, userID)
	if err == nil && existing != nil {
		return existing, false, nil
	}
	if err != nil && !pform.IsNotFound(err) {
		return nil, false, err
	}

	for attempt := 0; attempt < 6; attempt++ {
		tag, gErr := generateClaimTag()
		if gErr != nil {
			return nil, false, gErr
		}
		claim := BountyClaim{
			TenantID:     tenantID,
			CampaignCode: campaignCode,
			UserID:       userID,
			Username:     username,
			ClaimTag:     tag,
			CreatedAt:    time.Now().UTC(),
		}
		cErr := s.claims.Create(tctx, &claim)
		if cErr == nil {
			return &claim, true, nil
		}
		if pform.IsUniqueViolation(cErr) {
			// Check if concurrent request already created the (tenant_id, campaign_code, user_id) row
			if again, fErr := s.claims.FirstWhere(tctx, "campaign_code = ? AND user_id = ?", campaignCode, userID); fErr == nil && again != nil {
				return again, false, nil
			}
			// Otherwise claim_tag collided — retry with a fresh random tag
			continue
		}
		return nil, false, cErr
	}
	return nil, false, fmt.Errorf("failed to allocate unique claim_tag")
}

func (s *server) handleClaimCampaign(c *gin.Context) {
	claims, tenantID, ok := requireBountySubmit(c)
	if !ok {
		return
	}
	var optBody struct {
		UserID   int    `json:"user_id"`
		UserIDC  int    `json:"userId"`
		Username string `json:"username"`
	}
	_ = c.ShouldBindJSON(&optBody)

	userID := claims.UserId
	username := claims.Username
	if userID <= 0 && claims.TokenType == "service" && claims.CallerSvc == "" {
		if optBody.UserID > 0 {
			userID = optBody.UserID
		} else if optBody.UserIDC > 0 {
			userID = optBody.UserIDC
		}
		username = strings.TrimSpace(optBody.Username)
	}
	if userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "authenticated user identity is required to claim a creator tag"})
		return
	}

	code := strings.ToLower(strings.TrimSpace(c.Param("code")))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	camp, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !camp.Enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "campaign is disabled"})
		return
	}
	hydrateCampaign(camp)

	claim, created, cErr := s.getOrCreateClaim(c.Request.Context(), tenantID, camp.Code, userID, username)
	if cErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
		return
	}

	instructions := fmt.Sprintf("请将专属防冒领标签 %s 粘贴在您的宣发视频简介或标题中", claim.ClaimTag)
	if camp.RequiredKeyword != "" {
		instructions += fmt.Sprintf("，并同时包含活动关键词 %q", camp.RequiredKeyword)
	}

	c.JSON(http.StatusOK, gin.H{
		"created":      created,
		"claim_tag":    claim.ClaimTag,
		"claim":        claim,
		"campaign":     camp,
		"instructions": instructions,
	})
}

// ── Step 2: Creator Submits Video ────────────────────────────────────────────

type submissionPayload struct {
	TenantID      *int   `json:"tenant_id"`
	TenantIDC     *int   `json:"tenantId"`
	CampaignCode  string `json:"campaign_code"`
	CampaignCodeC string `json:"campaignCode"`
	VideoURL      string `json:"video_url"`
	VideoURLC     string `json:"videoUrl"`
	ClaimTag      string `json:"claim_tag"`
	ClaimTagC     string `json:"claimTag"`
	ProofFileID   string `json:"proof_file_id"`
	ProofFileIDC  string `json:"proofFileId"`
	VideoTitle    string `json:"video_title"`
	VideoTitleC   string `json:"videoTitle"`
	AuthorHandle  string `json:"author_handle"`
	AuthorHandleC string `json:"authorHandle"`
	AutoInspect   bool   `json:"auto_inspect"`
	AutoInspectC  bool   `json:"autoInspect"`
	UserID        int    `json:"user_id"`
	UserIDC       int    `json:"userId"`
	Username      string `json:"username"`
}

func (s *server) handleCreateSubmission(c *gin.Context) {
	claims, tenantID, ok := requireBountySubmit(c)
	if !ok {
		return
	}
	var in submissionPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid submission payload"})
		return
	}
	tenantID, ok = applyBodyTenantOverride(c, claims, tenantID, in.TenantID, in.TenantIDC)
	if !ok {
		return
	}

	userID := claims.UserId
	username := claims.Username
	if userID <= 0 && claims.TokenType == "service" && claims.CallerSvc == "" {
		if in.UserID > 0 {
			userID = in.UserID
		} else if in.UserIDC > 0 {
			userID = in.UserIDC
		}
		username = strings.TrimSpace(in.Username)
	}
	if userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "authenticated user identity is required to submit a video"})
		return
	}

	campCode := strings.ToLower(strings.TrimSpace(firstNonEmpty(in.CampaignCode, in.CampaignCodeC)))
	if campCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "campaign_code is required"})
		return
	}
	rawVideoURL := strings.TrimSpace(firstNonEmpty(in.VideoURL, in.VideoURLC))
	if rawVideoURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "video_url is required"})
		return
	}

	// 1. Validate SSRF & extract platform + canonical_video_key first!
	cleanURL, platform, canonicalKey, vErr := ParseAndCanonicalizeVideoURL(rawVideoURL)
	if vErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": vErr.Error()})
		return
	}

	// 2. Verify campaign exists & is enabled & allows this platform
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	camp, err := s.campaigns.FirstWhere(tctx, "code = ?", campCode)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !camp.Enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "campaign is disabled"})
		return
	}
	hydrateCampaign(camp)

	if !isPlatformAllowed(camp.AllowedPlatforms, platform) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("platform %q is not allowed for campaign %q (allowed: %s)", platform, camp.Code, camp.AllowedPlatforms),
		})
		return
	}

	// 3. Fast pre-check for duplicate canonical_video_key across ANY user in this tenant
	if existingSub, dErr := s.submissions.FirstWhere(tctx, "canonical_video_key = ?", canonicalKey); dErr == nil && existingSub != nil {
		c.JSON(http.StatusConflict, gin.H{
			"error":               "this video has already been submitted and cannot be claimed twice",
			"canonical_video_key": canonicalKey,
		})
		return
	}

	// 4. Resolve creator's anti-spoof claim_tag for this campaign
	claimTag := ""
	suppliedTag := strings.TrimSpace(firstNonEmpty(in.ClaimTag, in.ClaimTagC))
	if camp.RequireClaimTag {
		claimObj, _, cErr := s.getOrCreateClaim(c.Request.Context(), tenantID, camp.Code, userID, username)
		if cErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}
		if suppliedTag != "" && !strings.EqualFold(suppliedTag, claimObj.ClaimTag) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "supplied claim_tag does not match your issued tag"})
			return
		}
		claimTag = claimObj.ClaimTag
	} else if existingClaim, fErr := s.claims.FirstWhere(tctx, "campaign_code = ? AND user_id = ?", camp.Code, userID); fErr == nil && existingClaim != nil {
		claimTag = existingClaim.ClaimTag
	} else if suppliedTag != "" {
		claimTag = suppliedTag
	}

	subNo, sErr := generateSubNo()
	if sErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate submission number"})
		return
	}
	now := time.Now().UTC()
	sub := BountySubmission{
		TenantID:          tenantID,
		SubNo:             subNo,
		CampaignCode:      camp.Code,
		UserID:            userID,
		Username:          username,
		ClaimTag:          claimTag,
		Platform:          platform,
		VideoURL:          cleanURL,
		CanonicalVideoKey: canonicalKey,
		ProofFileID:       strings.TrimSpace(firstNonEmpty(in.ProofFileID, in.ProofFileIDC)),
		VideoTitle:        clipRunes(firstNonEmpty(in.VideoTitle, in.VideoTitleC), 300),
		AuthorHandle:      clipRunes(firstNonEmpty(in.AuthorHandle, in.AuthorHandleC), 120),
		TagVerified:       false,
		MetricsSource:     "pending",
		InspectNote:       "submitted; awaiting inspection or review",
		Status:            "pending_review",
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	if err := s.submissions.Create(tctx, &sub); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{
				"error":               "this video has already been submitted and cannot be claimed twice",
				"canonical_video_key": canonicalKey,
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var outcome *PayoutOutcome
	var inspectRes *InspectResult
	if in.AutoInspect || in.AutoInspectC {
		oboCtx := s.requestContextWithOBO(c, claims)
		if updated, iRes, out, iErr := s.executeInspection(oboCtx, tenantID, camp, &sub); iErr == nil && updated != nil {
			sub = *updated
			inspectRes = iRes
			outcome = out
		}
	}

	s.auditAsync(c, claims, tenantID, "bounty.submission.create", "submission:"+sub.SubNo,
		fmt.Sprintf("campaign=%s key=%s user=%d", sub.CampaignCode, sub.CanonicalVideoKey, sub.UserID))

	resp := gin.H{"submission": sub}
	if inspectRes != nil {
		resp["inspect"] = inspectRes
	}
	if outcome != nil {
		resp["payout_outcome"] = outcome
	}
	c.JSON(http.StatusCreated, resp)
}

func (s *server) handleListSubmissions(c *gin.Context) {
	claims, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)

	campCode := strings.ToLower(strings.TrimSpace(firstNonEmpty(c.Query("campaign_code"), c.Query("campaignCode"))))
	statusFilter := strings.ToLower(strings.TrimSpace(c.Query("status")))
	platformFilter := strings.ToLower(strings.TrimSpace(c.Query("platform")))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	canSeeAll := isReviewerOrAdminClaims(claims) ||
		((claims.TokenType == "service" || claims.TokenType == "app") && hasAnyBountyScope(claims, "bounty.read", "bounty.review", "bounty.admin") && claims.CallerSvc == "")

	list, err := s.submissions.All(tctx, func(q *gorm.DB) *gorm.DB {
		if !canSeeAll {
			q = q.Where("user_id = ?", claims.UserId)
		} else if rawUID := strings.TrimSpace(firstNonEmpty(c.Query("user_id"), c.Query("userId"))); rawUID != "" {
			if uid, uErr := strconv.Atoi(rawUID); uErr == nil && uid > 0 {
				q = q.Where("user_id = ?", uid)
			}
		}
		if campCode != "" {
			q = q.Where("campaign_code = ?", campCode)
		}
		if statusFilter != "" {
			q = q.Where("status = ?", statusFilter)
		}
		if platformFilter != "" {
			q = q.Where("platform = ?", normalizePlatformAlias(platformFilter))
		}
		return q.Order("id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.attachPayoutsBatch(c.Request.Context(), tenantID, list)
	c.JSON(http.StatusOK, gin.H{"submissions": list})
}

func (s *server) handleGetSubmission(c *gin.Context) {
	claims, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	subNo := strings.TrimSpace(c.Param("subNo"))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	sub, err := s.submissions.FirstWhere(tctx, "sub_no = ?", subNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "submission not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !isReviewerOrAdminClaims(claims) && sub.UserID != claims.UserId {
		c.JSON(http.StatusForbidden, gin.H{"error": "not authorized to view this submission"})
		return
	}
	slice := []BountySubmission{*sub}
	s.attachPayoutsBatch(c.Request.Context(), tenantID, slice)
	*sub = slice[0]

	var camp *BountyCampaign
	if cObj, cErr := s.campaigns.FirstWhere(tctx, "code = ?", sub.CampaignCode); cErr == nil && cObj != nil {
		hydrateCampaign(cObj)
		camp = cObj
	}
	c.JSON(http.StatusOK, gin.H{"submission": sub, "campaign": camp})
}

func (s *server) attachPayoutsBatch(ctx context.Context, tenantID int, subs []BountySubmission) {
	if len(subs) == 0 {
		return
	}
	ids := make([]int64, 0, len(subs))
	for _, sub := range subs {
		ids = append(ids, sub.ID)
	}
	var allPayouts []BountyTierPayout
	_ = s.db.WithContext(ctx).
		Where("tenant_id = ? AND submission_id IN ?", tenantID, ids).
		Order("id ASC").
		Find(&allPayouts).Error

	bySub := make(map[int64][]BountyTierPayout, len(subs))
	for _, p := range allPayouts {
		bySub[p.SubmissionID] = append(bySub[p.SubmissionID], p)
	}
	for i := range subs {
		if list, ok := bySub[subs[i].ID]; ok {
			subs[i].Payouts = list
		} else {
			subs[i].Payouts = []BountyTierPayout{}
		}
	}
}

// ── Step 3: Compliant Metrics Inspection ─────────────────────────────────────

func (s *server) executeInspection(
	oboCtx context.Context,
	tenantID int,
	camp *BountyCampaign,
	sub *BountySubmission,
) (*BountySubmission, *InspectResult, *PayoutOutcome, error) {
	res := s.inspectSubmissionMetadata(oboCtx, camp, sub)
	now := time.Now().UTC()

	updatedSub, outcome, err := s.evaluateAndDisburseSubmission(oboCtx, tenantID, camp, sub.ID, func(locked *BountySubmission) {
		locked.LastCheckedAt = &now
		locked.InspectNote = res.Note

		if res.HaltedChallenge {
			if locked.MetricsSource != "admin_verified" {
				locked.MetricsSource = "pending"
			}
			return
		}

		if res.VideoTitle != "" {
			locked.VideoTitle = res.VideoTitle
		}
		if res.VideoDescription != "" {
			locked.VideoDescription = res.VideoDescription
		}
		if res.AuthorHandle != "" {
			locked.AuthorHandle = res.AuthorHandle
		}
		if locked.MetricsSource != "admin_verified" {
			locked.TagVerified = res.TagVerified
			locked.MetricsSource = res.MetricsSource
		} else if res.TagVerified {
			locked.TagVerified = true
		}
		if res.HasViewMetric && res.ViewsCount > locked.ViewsCount {
			locked.ViewsCount = res.ViewsCount
		}
		if res.HasLikeMetric && res.LikesCount > locked.LikesCount {
			locked.LikesCount = res.LikesCount
		}
		if res.HasShareMetric && res.SharesCount > locked.SharesCount {
			locked.SharesCount = res.SharesCount
		}

		// Auto-disburse when campaign enables auto_payout_verified AND ownership tag + metrics are verified
		if camp.AutoPayoutVerified &&
			locked.Status != "rejected" &&
			locked.TagVerified &&
			(res.MetricsSource == "auto_probe" || res.MetricsSource == "scout") &&
			res.HasLikeMetric && res.HasShareMetric {
			locked.Status = "approved"
		}
	})
	return updatedSub, &res, outcome, err
}

func (s *server) handleInspectSubmission(c *gin.Context) {
	claims, tenantID, ok := requireBountySubmit(c)
	if !ok {
		return
	}

	subNo := strings.TrimSpace(c.Param("subNo"))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	sub, err := s.submissions.FirstWhere(tctx, "sub_no = ?", subNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "submission not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if !isReviewerOrAdminClaims(claims) && sub.UserID != claims.UserId {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the creator or a reviewer/admin may inspect this submission"})
		return
	}
	if sub.Status == "rejected" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rejected submissions cannot be re-inspected unless reopened by a reviewer"})
		return
	}

	camp, cErr := s.campaigns.FirstWhere(tctx, "code = ?", sub.CampaignCode)
	if cErr != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "associated campaign not found"})
		return
	}

	oboCtx := s.requestContextWithOBO(c, claims)
	updatedSub, inspectRes, outcome, iErr := s.executeInspection(oboCtx, tenantID, camp, sub)
	if iErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": iErr.Error()})
		return
	}

	s.auditAsync(c, claims, tenantID, "bounty.submission.inspect", "submission:"+sub.SubNo,
		fmt.Sprintf("source=%s tag_verified=%v halted=%v delta_coins=%d delta_draws=%d",
			inspectRes.MetricsSource, inspectRes.TagVerified, inspectRes.HaltedChallenge, outcome.DeltaCoins, outcome.DeltaDraws))

	c.JSON(http.StatusOK, gin.H{
		"submission":      updatedSub,
		"inspect":         inspectRes,
		"halted_challenge": inspectRes.HaltedChallenge,
		"note":            inspectRes.Note,
		"payout_outcome":  outcome,
	})
}

// ── Step 4: Operator Review / Re-check & Differential Milestone Payout ───────

type reviewPayload struct {
	TenantID      *int    `json:"tenant_id"`
	TenantIDC     *int    `json:"tenantId"`
	SubNo         string  `json:"sub_no"`
	SubNoC        string  `json:"subNo"`
	Status        string  `json:"status"`
	ViewsCount    *int64  `json:"views_count"`
	ViewsCountC   *int64  `json:"viewsCount"`
	LikesCount    *int64  `json:"likes_count"`
	LikesCountC   *int64  `json:"likesCount"`
	SharesCount   *int64  `json:"shares_count"`
	SharesCountC  *int64  `json:"sharesCount"`
	TagVerified   *bool   `json:"tag_verified"`
	TagVerifiedC  *bool   `json:"tagVerified"`
	RejectReason  *string `json:"reject_reason"`
	RejectReasonC *string `json:"rejectReason"`
	ProofFileID   *string `json:"proof_file_id"`
	ProofFileIDC  *string `json:"proofFileId"`
}

func (s *server) handleReviewSubmissionParam(c *gin.Context) {
	s.handleReviewSubmissionCommon(c, strings.TrimSpace(c.Param("subNo")))
}

func (s *server) handleReviewSubmissionBody(c *gin.Context) {
	s.handleReviewSubmissionCommon(c, "")
}

func (s *server) handleReviewSubmissionCommon(c *gin.Context, paramSubNo string) {
	claims, tenantID, ok := requireBountyReview(c)
	if !ok {
		return
	}
	var in reviewPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid review payload"})
		return
	}
	tenantID, ok = applyBodyTenantOverride(c, claims, tenantID, in.TenantID, in.TenantIDC)
	if !ok {
		return
	}

	subNo := paramSubNo
	if subNo == "" {
		subNo = strings.TrimSpace(firstNonEmpty(in.SubNo, in.SubNoC))
	}
	if subNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sub_no is required"})
		return
	}

	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "approved"
	}
	if status != "approved" && status != "rejected" && status != "pending_review" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "status must be approved, rejected, or pending_review"})
		return
	}

	views := firstInt64Ptr(in.ViewsCount, in.ViewsCountC)
	likes := firstInt64Ptr(in.LikesCount, in.LikesCountC)
	shares := firstInt64Ptr(in.SharesCount, in.SharesCountC)
	if (views != nil && *views < 0) || (likes != nil && *likes < 0) || (shares != nil && *shares < 0) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "views_count, likes_count, and shares_count cannot be negative"})
		return
	}
	tagVer := firstBoolPtr(in.TagVerified, in.TagVerifiedC)
	rejReason := firstStringPtr(in.RejectReason, in.RejectReasonC)
	proofID := firstStringPtr(in.ProofFileID, in.ProofFileIDC)

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	sub, err := s.submissions.FirstWhere(tctx, "sub_no = ?", subNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "submission not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	camp, cErr := s.campaigns.FirstWhere(tctx, "code = ?", sub.CampaignCode)
	if cErr != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "associated campaign not found"})
		return
	}

	if status == "approved" && camp.RequireClaimTag && tagVer != nil && !*tagVer {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot approve submission with tag_verified=false when campaign requires claim_tag"})
		return
	}

	oboCtx := s.requestContextWithOBO(c, claims)
	now := time.Now().UTC()
	updatedSub, outcome, rErr := s.evaluateAndDisburseSubmission(oboCtx, tenantID, camp, sub.ID, func(locked *BountySubmission) {
		locked.Status = status
		locked.LastCheckedAt = &now
		if views != nil {
			locked.ViewsCount = *views
		}
		if likes != nil {
			locked.LikesCount = *likes
		}
		if shares != nil {
			locked.SharesCount = *shares
		}
		if proofID != nil {
			locked.ProofFileID = strings.TrimSpace(*proofID)
		}
		if tagVer != nil {
			locked.TagVerified = *tagVer
		} else if status == "approved" {
			locked.TagVerified = true
		}
		if status == "approved" {
			locked.MetricsSource = "admin_verified"
			locked.RejectReason = ""
			locked.InspectNote = "verified by reviewer"
		} else if status == "rejected" {
			if rejReason != nil {
				locked.RejectReason = strings.TrimSpace(*rejReason)
			}
			locked.InspectNote = "rejected by reviewer"
		} else if rejReason != nil {
			locked.RejectReason = strings.TrimSpace(*rejReason)
		}
	})
	if rErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": rErr.Error()})
		return
	}

	s.auditAsync(c, claims, tenantID, "bounty.submission.review", "submission:"+updatedSub.SubNo,
		fmt.Sprintf("status=%s views=%d likes=%d shares=%d delta_coins=%d delta_draws=%d",
			updatedSub.Status, updatedSub.ViewsCount, updatedSub.LikesCount, updatedSub.SharesCount, outcome.DeltaCoins, outcome.DeltaDraws))

	c.JSON(http.StatusOK, gin.H{
		"submission":     updatedSub,
		"payout_outcome": outcome,
	})
}

func (s *server) handleSyncSubmissionPayouts(c *gin.Context) {
	claims, tenantID, ok := requireBountyReview(c)
	if !ok {
		return
	}
	subNo := strings.TrimSpace(c.Param("subNo"))
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	sub, err := s.submissions.FirstWhere(tctx, "sub_no = ?", subNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "submission not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	camp, cErr := s.campaigns.FirstWhere(tctx, "code = ?", sub.CampaignCode)
	if cErr != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "associated campaign not found"})
		return
	}
	hydrateCampaign(camp)

	oboCtx := s.requestContextWithOBO(c, claims)
	warnings := s.syncPendingTierPayouts(oboCtx, tenantID, camp, sub)
	slice := []BountySubmission{*sub}
	s.attachPayoutsBatch(c.Request.Context(), tenantID, slice)

	c.JSON(http.StatusOK, gin.H{
		"submission":          slice[0],
		"downstream_warnings": warnings,
	})
}

// ── Embedded Inertia + Vue 3 + pf-ui Console ─────────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	claims, tenantID, ok := requireBountyRead(c)
	if !ok {
		return
	}
	canSeeAll := isReviewerOrAdminClaims(claims)

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.capabilitiesMap(ctx.Request.Context()), nil
		}),
		"campaigns": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
			list, err := s.campaigns.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("id DESC")
			})
			if err != nil {
				return []BountyCampaign{}, err
			}
			s.hydrateCampaignsWithStats(ctx.Request.Context(), tenantID, list)
			return list, nil
		}),
		"myClaims": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			if claims.UserId <= 0 {
				return []BountyClaim{}, nil
			}
			tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
			list, err := s.claims.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Where("user_id = ?", claims.UserId).Order("id DESC")
			})
			if err != nil {
				return []BountyClaim{}, err
			}
			return list, nil
		}),
		"submissions": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
			list, err := s.submissions.All(tctx, func(q *gorm.DB) *gorm.DB {
				if !canSeeAll {
					q = q.Where("user_id = ?", claims.UserId)
				}
				return q.Order("id DESC").Limit(100)
			})
			if err != nil {
				return []BountySubmission{}, err
			}
			s.attachPayoutsBatch(ctx.Request.Context(), tenantID, list)
			return list, nil
		}),
	})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstInt64Ptr(vals ...*int64) *int64 {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstBoolPtr(vals ...*bool) *bool {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstStringPtr(vals ...*string) *string {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}
