// svc-lottery — Daily Free Lottery, Weighted Anti-Oversell Prize Pool & Inter-Plugin Bonus Ticket Center for PlatFarm.
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"platfarm/sdk/go/metrics"
	"platfarm/sdk/go/otelx"
)

const (
	mount         = "/api/lottery"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db        *gorm.DB
	campaigns *pform.TenantRepo[LotteryCampaign]
	prizes    *pform.TenantRepo[LotteryPrize]
	balances  *pform.TenantRepo[LotteryTicketBalance]
	grants    *pform.TenantRepo[LotteryTicketGrant]
	usages    *pform.TenantRepo[LotteryDailyUsage]
	draws     *pform.TenantRepo[LotteryDraw]
	pfc        *pfclient.Client
	inertia    *pfinertia.Engine
	clockFn    func() time.Time
	sqliteTxMu sync.Mutex
}

func (s *server) nowUTC() time.Time {
	if s.clockFn != nil {
		return s.clockFn().UTC()
	}
	return time.Now().UTC()
}

func main() {
	pfauth.Load()

	otelShutdown, err := otelx.Init(context.Background(), "svc-lottery")
	if err != nil {
		log.Printf("otel init warning: %v", err)
	}

	dsn := pform.MustEnvDSN("LOTTERY_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate svc-lottery db: %v", err)
	}

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	gin.SetMode(gin.ReleaseMode)
	handler := metrics.Middleware("svc-lottery", srvObj.router())
	httpSrv := &http.Server{Addr: ":8080", Handler: handler}
	go func() {
		log.Println("svc-lottery listening on :8080")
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
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "抽奖与奖池中心 · svc-lottery",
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
		db:        db,
		campaigns: pform.NewTenantRepo[LotteryCampaign](db),
		prizes:    pform.NewTenantRepo[LotteryPrize](db),
		balances:  pform.NewTenantRepo[LotteryTicketBalance](db),
		grants:    pform.NewTenantRepo[LotteryTicketGrant](db),
		usages:    pform.NewTenantRepo[LotteryDailyUsage](db),
		draws:     pform.NewTenantRepo[LotteryDraw](db),
		pfc:       pfc,
		inertia:   inertia,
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

	// Public storefront endpoints (Kong public_routes: GET /public/*)
	r.GET(mount+"/public/campaigns", s.handlePublicListCampaigns)
	r.GET(mount+"/public/campaigns/:code", s.handlePublicGetCampaign)

	// Contract test probe & authenticated user draw allowance summary
	r.GET(mount+"/me", s.handleMe)

	// Concurrency-safe user draw execution
	r.POST(mount+"/campaigns/:code/draw", s.handleDraw)

	// Loose-coupling inter-plugin & admin idempotent ticket grant
	r.POST(mount+"/tickets/grant", s.handleGrantTickets)
	r.GET(mount+"/tickets/grants", s.handleListTicketGrants)

	// Admin campaign & prize pool CRUD
	r.GET(mount+"/campaigns", s.handleListCampaigns)
	r.POST(mount+"/campaigns", s.handleCreateCampaign)
	r.PUT(mount+"/campaigns/:code", s.handleUpdateCampaign)
	r.DELETE(mount+"/campaigns/:code", s.handleDeleteCampaign)

	r.POST(mount+"/campaigns/:code/prizes", s.handleCreatePrize)
	r.PUT(mount+"/campaigns/:code/prizes/:prizeId", s.handleUpdatePrize)
	r.DELETE(mount+"/campaigns/:code/prizes/:prizeId", s.handleDeletePrize)

	// Admin draw history & claim fulfillment
	r.GET(mount+"/draws", s.handleListDraws)
	r.POST(mount+"/draws/:drawNo/fulfill", s.handleFulfillDraw)

	// Embedded Inertia Vue 3 + pf-ui Admin Console (GET /console & GET /console/*)
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

// ── Auth, Scopes & Strict Multi-Tenant Isolation Helpers ─────────────────────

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

// canOverrideTenant strictly limits cross-tenant ?tenantId= / tenant_id overrides
// to Platform Superadmin (role=="admin" && tenantId==0) or non-OBO internal service tokens.
// Tenant-scoped admins (role=="admin" && tenantId > 0) can NEVER access another tenant.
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
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
		return 0, false
	}
	if !canOverrideTenant(claims) && qTid != own {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant access requires platform superadmin"})
		return 0, false
	}
	return qTid, true
}

func hasAnyLotteryScope(claims *pfauth.Claims, allowed ...string) bool {
	for _, sc := range allowed {
		if claims.HasScope("svc-lottery:"+sc) || claims.HasScope(sc) {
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
	return hasAnyLotteryScope(probe, allowed...)
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

// requireLotteryMeAuth allows any authenticated user (access token) as well as
// service/app tokens carrying lottery.read / lottery.draw / lottery.admin.
func requireLotteryMeAuth(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyLotteryScope(claims, "lottery.read", "lottery.draw", "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.read scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.read scope required"})
			return nil, 0, false
		}
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "lottery.read", "lottery.draw", "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller lottery.read scope required"})
			return nil, 0, false
		}
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

// requireLotteryStaffRead protects admin/operator read endpoints (internal weights, full draw logs)
// while allowing authorized service/app tokens (OpenAPI & MCP lottery.read).
func requireLotteryStaffRead(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyLotteryScope(claims, "lottery.read", "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.read scope required"})
			return nil, 0, false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.read scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "lottery.read", "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller lottery.read scope required"})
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

func requireLotteryAdmin(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if !hasAnyLotteryScope(claims, "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.admin scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller lottery.admin scope required"})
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

func requireLotteryFulfill(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if !hasAnyLotteryScope(claims, "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.admin scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller lottery.admin scope required"})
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

// requireLotteryGrant authorizes inter-plugin service tokens (scope: lottery.grant / lottery.admin),
// OBO service tokens carrying user tokens, OR tenant/platform admin JWTs.
func requireLotteryGrant(c *gin.Context) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if !hasAnyLotteryScope(claims, "lottery.grant", "lottery.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.grant scope required"})
			return nil, 0, false
		}
		tid, tok := resolveTenantID(c, claims)
		return claims, tid, tok
	}
	if claims.CallerSvc != "" {
		// OBO service call (e.g. svc-bounty / svc-reviews / svc-affiliate forwarding X-PF-User-Token)
		if hasCallerOnlyScope(claims, "lottery.grant", "lottery.admin") {
			tid, tok := resolveTenantID(c, claims)
			return claims, tid, tok
		}
		if len(claims.CallerScopes) > 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller lottery.grant scope required"})
			return nil, 0, false
		}
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "lottery.grant service scope or admin role required"})
		return nil, 0, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, 0, false
	}
	return claims, tid, true
}

func extractUserAccessToken(c *gin.Context, claims *pfauth.Claims) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return strings.TrimSpace(strings.TrimPrefix(obo, "Bearer "))
	}
	if claims != nil && claims.TokenType == "access" {
		authz := strings.TrimSpace(c.GetHeader("Authorization"))
		if len(authz) >= 7 && strings.EqualFold(authz[:7], "Bearer ") {
			return strings.TrimSpace(authz[7:])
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

func (s *server) auditAsync(c *gin.Context, claims *pfauth.Claims, tenantID int, action, target, detail string) {
	if s.pfc == nil {
		return
	}
	reqID := strings.TrimSpace(c.GetHeader("X-Request-Id"))
	userTok := extractUserAccessToken(c, claims)
	ip := c.ClientIP()
	if len(detail) > 400 {
		detail = detail[:400]
	}
	ev := pfclient.AuditEvent{
		TenantID:  tenantID,
		Service:   "svc-lottery",
		Actor:     actorName(claims),
		Action:    action,
		Target:    target,
		Detail:    detail,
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

func (s *server) capabilitiesMap(ctx context.Context) map[string]any {
	return map[string]any{
		"billing": s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/billing"),
		"sub":     s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/sub"),
		"audit":   s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/audit"),
		"notify":  s.pfc != nil && s.pfc.IsCapabilityAvailable(ctx, "/api/notify"),
	}
}

// ── Public Storefront Endpoints ──────────────────────────────────────────────

func parsePublicTenantID(c *gin.Context) (int, bool) {
	raw := strings.TrimSpace(c.Query("tenant_id"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("tenantId"))
	}
	if raw == "" {
		return 1, true
	}
	tid, err := strconv.Atoi(raw)
	if err != nil || tid <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
		return 0, false
	}
	return tid, true
}

func (s *server) handlePublicListCampaigns(c *gin.Context) {
	tenantID, ok := parsePublicTenantID(c)
	if !ok {
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	list, err := s.campaigns.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true).Order("id ASC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list public campaigns"})
		return
	}
	out := make([]PublicCampaignView, 0, len(list))
	for _, cp := range list {
		out = append(out, PublicCampaignView{
			Code:               cp.Code,
			TenantID:           cp.TenantID,
			Title:              cp.Title,
			Description:        cp.Description,
			DailyFreeDraws:     cp.DailyFreeDraws,
			CostCoinsPerDraw:   cp.CostCoinsPerDraw,
			MaxPaidDrawsPerDay: cp.MaxPaidDrawsPerDay,
			Timezone:           cp.Timezone,
			HideProbabilities:  cp.HideProbabilities,
		})
	}
	c.JSON(http.StatusOK, gin.H{"campaigns": out})
}

func (s *server) handlePublicGetCampaign(c *gin.Context) {
	tenantID, ok := parsePublicTenantID(c)
	if !ok {
		return
	}
	code, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	campaign, err := s.campaigns.FirstWhere(tctx, "code = ? AND enabled = ?", code, true)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
		return
	}

	prizes, err := s.prizes.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("campaign_id = ? AND enabled = ?", campaign.ID, true).Order("sort_order ASC, id ASC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign prizes"})
		return
	}

	totalWeight := 0
	for _, p := range prizes {
		if p.Weight > 0 && (p.TotalStock == -1 || p.RemainingStock > 0) {
			totalWeight += p.Weight
		}
	}

	pubPrizes := make([]PublicPrizeView, 0, len(prizes))
	for _, p := range prizes {
		inStock := p.TotalStock == -1 || p.RemainingStock > 0
		pv := PublicPrizeView{
			ID:             p.ID,
			Code:           p.Code,
			Name:           p.Name,
			PrizeType:      p.PrizeType,
			CoinsAmount:    p.CoinsAmount,
			ExtraDraws:     p.ExtraDraws,
			RewardValue:    p.RewardValue,
			SortOrder:      p.SortOrder,
			InStock:        inStock,
			UnlimitedStock: p.TotalStock == -1,
			RemainingStock: p.RemainingStock,
		}
		if !campaign.HideProbabilities {
			w := p.Weight
			bps := 0
			if inStock && totalWeight > 0 && p.Weight > 0 {
				bps = int((int64(p.Weight) * 10000) / int64(totalWeight))
			}
			pv.Weight = &w
			pv.ProbabilityBps = &bps
		}
		pubPrizes = append(pubPrizes, pv)
	}

	draws, err := s.draws.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("campaign_code = ? AND prize_type <> ?", campaign.Code, PrizeTypeEmpty).
			Order("id DESC").
			Limit(20)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load recent winners"})
		return
	}

	winners := make([]PublicWinnerView, 0, len(draws))
	for _, d := range draws {
		winners = append(winners, PublicWinnerView{
			DrawNo:         d.DrawNo,
			UsernameMasked: d.UsernameMasked,
			PrizeCode:      d.PrizeCode,
			PrizeName:      d.PrizeName,
			PrizeType:      d.PrizeType,
			CoinsWon:       d.CoinsWon,
			ExtraDrawsWon:  d.ExtraDrawsWon,
			CreatedAt:      d.CreatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"campaign": PublicCampaignView{
			Code:               campaign.Code,
			TenantID:           campaign.TenantID,
			Title:              campaign.Title,
			Description:        campaign.Description,
			DailyFreeDraws:     campaign.DailyFreeDraws,
			CostCoinsPerDraw:   campaign.CostCoinsPerDraw,
			MaxPaidDrawsPerDay: campaign.MaxPaidDrawsPerDay,
			Timezone:           campaign.Timezone,
			HideProbabilities:  campaign.HideProbabilities,
		},
		"prizes":         pubPrizes,
		"recent_winners": winners,
	})
}

// ── User Status & Draw Execution Endpoints ───────────────────────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, tenantID, ok := requireLotteryMeAuth(c)
	if !ok {
		return
	}

	userID := ""
	if claims.UserId > 0 {
		userID = strconv.Itoa(claims.UserId)
	}
	if qUID := strings.TrimSpace(c.Query("user_id")); qUID != "" {
		if claims.Role == "admin" || claims.Role == "operator" || claims.TokenType == "service" || claims.TokenType == "app" {
			userID = qUID
		}
	}

	reqCode := strings.TrimSpace(c.Query("campaign_code"))
	if reqCode == "" {
		reqCode = strings.TrimSpace(c.Query("campaignCode"))
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	var campaign *LotteryCampaign
	if reqCode != "" {
		normCode, err := normalizeCodeSlug(reqCode, "campaign_code")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		cp, err := s.campaigns.FirstWhere(tctx, "code = ?", normCode)
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
			return
		}
		campaign = cp
	} else {
		// Default to tenant's primary enabled campaign (or first campaign if none enabled)
		if cp, err := s.campaigns.FirstWhere(tctx, "enabled = ?", true); err == nil {
			campaign = cp
		} else if cp2, err2 := s.campaigns.FirstWhere(tctx, "1 = 1"); err2 == nil {
			campaign = cp2
		}
	}

	now := s.nowUTC()
	dayKey := now.Format("2006-01-02")
	var summary RemainingDrawsSummary
	recentDraws := make([]LotteryDraw, 0)

	if campaign != nil {
		dayKey = campaignDayKey(now, campaign.Timezone)
		var freeUsed, paidUsed, bonusTickets int
		if userID != "" {
			if u, err := s.usages.FirstWhere(tctx, "campaign_code = ? AND user_id = ? AND day_key = ?", campaign.Code, userID, dayKey); err == nil && u != nil {
				freeUsed = u.FreeUsed
				paidUsed = u.PaidUsed
			}
			if b, err := s.balances.FirstWhere(tctx, "campaign_code = ? AND user_id = ?", campaign.Code, userID); err == nil && b != nil {
				bonusTickets = b.BonusTickets
			}
			if list, err := s.draws.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Where("campaign_code = ? AND user_id = ?", campaign.Code, userID).
					Order("id DESC").
					Limit(20)
			}); err == nil && list != nil {
				recentDraws = list
			}
		}
		summary = computeRemainingSummary(campaign, dayKey, freeUsed, paidUsed, bonusTickets)
	} else {
		summary = RemainingDrawsSummary{DayKey: dayKey}
		if userID != "" {
			if list, err := s.draws.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Where("user_id = ?", userID).Order("id DESC").Limit(20)
			}); err == nil && list != nil {
				recentDraws = list
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"service":                "svc-lottery",
		"userId":                 claims.UserId,
		"user_id":                userID,
		"username":               claims.Username,
		"role":                   claims.Role,
		"tenantId":               tenantID,
		"tenant_id":              tenantID,
		"isSuperAdmin":           claims.IsSuperAdmin(),
		"svc":                    claims.Svc,
		"campaign_code":          summary.CampaignCode,
		"day_key":                summary.DayKey,
		"free_remaining":         summary.FreeRemaining,
		"free_used":              summary.FreeUsed,
		"daily_free_draws":       summary.DailyFreeDraws,
		"bonus_tickets":          summary.BonusTickets,
		"cost_coins_per_draw":    summary.CostCoinsPerDraw,
		"paid_remaining":         summary.PaidRemaining,
		"paid_used":              summary.PaidUsed,
		"max_paid_draws_per_day": summary.MaxPaidDrawsPerDay,
		"recent_draws":           recentDraws,
		"capabilities":           s.capabilitiesMap(c.Request.Context()),
	})
}

func (s *server) handleDraw(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	if claims.UserId <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "authenticated user required to draw"})
		return
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, "lottery.draw", "lottery.admin") {
			c.JSON(http.StatusForbidden, gin.H{"error": "caller lottery.draw scope required"})
			return
		}
	}
	tenantID, ok := resolveTenantID(c, claims)
	if !ok {
		return
	}

	code, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var in struct {
		PayWithCoins      *bool `json:"pay_with_coins"`
		PayWithCoinsCamel *bool `json:"payWithCoins"`
	}
	if c.Request.ContentLength > 0 {
		if bErr := c.ShouldBindJSON(&in); bErr != nil && !errors.Is(bErr, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid draw JSON payload"})
			return
		}
	}
	payWithCoins := false
	if ptr := pickBoolPtr(in.PayWithCoins, in.PayWithCoinsCamel); ptr != nil {
		payWithCoins = *ptr
	}

	userID := strconv.Itoa(claims.UserId)
	oboCtx := s.requestContextWithOBO(c, claims)

	res, err := s.executeDraw(oboCtx, drawExecutionInput{
		TenantID:     tenantID,
		CampaignCode: code,
		UserID:       userID,
		Username:     claims.Username,
		PayWithCoins: payWithCoins,
		RequestID:    strings.TrimSpace(c.GetHeader("X-Request-Id")),
	})
	if err != nil {
		switch {
		case errors.Is(err, errCampaignNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, errCampaignDisabled):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		case errors.Is(err, errNoRemainingDraws):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		case errors.Is(err, errPrizePoolExhausted):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		case errors.Is(err, errInsufficientCoins):
			c.JSON(http.StatusPaymentRequired, gin.H{"error": err.Error()})
		case errors.Is(err, errBillingUnavailable):
			c.JSON(http.StatusBadGateway, gin.H{"error": "billing service unavailable"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "draw failed"})
		}
		return
	}

	s.auditAsync(c, claims, tenantID, "lottery.draw", res.Draw.DrawNo,
		fmt.Sprintf("campaign=%s cost=%s prize=%s(%s) coins_spent=%d coins_won=%d",
			res.Draw.CampaignCode, res.Draw.CostSource, res.Draw.PrizeCode, res.Draw.PrizeType, res.Draw.CoinsSpent, res.Draw.CoinsWon))

	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"draw":      res.Draw,
		"remaining": res.Remaining,
	})
}

// ── Inter-Plugin & Admin Idempotent Ticket Grant Endpoint ────────────────────

func (s *server) handleGrantTickets(c *gin.Context) {
	claims, tenantID, ok := requireLotteryGrant(c)
	if !ok {
		return
	}

	var in struct {
		TenantID         *int       `json:"tenant_id"`
		TenantIDCamel    *int       `json:"tenantId"`
		CampaignCode     string     `json:"campaign_code"`
		CampaignCamel    string     `json:"campaignCode"`
		UserID           flexString `json:"user_id"`
		UserIDCamel      flexString `json:"userId"`
		Tickets          *int       `json:"tickets"`
		Delta            *int       `json:"delta"`
		Source           string     `json:"source"`
		SourceRef        string     `json:"source_ref"`
		SourceRefCamel   string     `json:"sourceRef"`
		IdempotencyKey   string     `json:"idempotency_key"`
		IdempotencyCamel string     `json:"idempotencyKey"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ticket grant JSON payload"})
		return
	}

	if bodyTidPtr := pickIntPtr(in.TenantID, in.TenantIDCamel); bodyTidPtr != nil {
		bTid := *bodyTidPtr
		if bTid <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
			return
		}
		if !canOverrideTenant(claims) && bTid != effectiveTenantID(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "cross-tenant ticket grant requires platform superadmin or internal service token"})
			return
		}
		tenantID = bTid
	}

	userID := strings.TrimSpace(string(in.UserID))
	if userID == "" {
		userID = strings.TrimSpace(string(in.UserIDCamel))
	}
	if userID == "" || len(userID) > 128 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id is required"})
		return
	}

	tickets := 0
	if ptr := pickIntPtr(in.Tickets, in.Delta); ptr != nil {
		tickets = *ptr
	}
	if tickets <= 0 || tickets > 10000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tickets must be between 1 and 10000"})
		return
	}

	rawCampaign := strings.TrimSpace(in.CampaignCode)
	if rawCampaign == "" {
		rawCampaign = strings.TrimSpace(in.CampaignCamel)
	}
	var campaignCode string
	if rawCampaign != "" {
		normCode, err := normalizeCodeSlug(rawCampaign, "campaign_code")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		campaignCode = normCode
	}

	rawSource := strings.TrimSpace(in.Source)
	if rawSource == "" {
		switch strings.TrimPrefix(claims.EffectiveSvc(), "svc-") {
		case GrantSourceAffiliate, GrantSourceBounty, GrantSourceReviews:
			rawSource = strings.TrimPrefix(claims.EffectiveSvc(), "svc-")
		default:
			rawSource = GrantSourceAdmin
		}
	}
	source, err := validateGrantSource(rawSource)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	sourceRef := strings.TrimSpace(in.SourceRef)
	if sourceRef == "" {
		sourceRef = strings.TrimSpace(in.SourceRefCamel)
	}
	if len(sourceRef) > 190 {
		sourceRef = sourceRef[:190]
	}

	idemKey := strings.TrimSpace(in.IdempotencyKey)
	if idemKey == "" {
		idemKey = strings.TrimSpace(in.IdempotencyCamel)
	}
	if idemKey == "" || len(idemKey) > 190 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "idempotency_key is required (max 190 chars)"})
		return
	}

	res, err := s.grantTickets(c.Request.Context(), grantTicketsInput{
		TenantID:       tenantID,
		CampaignCode:   campaignCode,
		UserID:         userID,
		Tickets:        tickets,
		Source:         source,
		SourceRef:      sourceRef,
		IdempotencyKey: idemKey,
	})
	if err != nil {
		if errors.Is(err, errCampaignNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "target campaign not found for tenant"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to grant tickets"})
		return
	}

	if !res.Duplicate {
		s.auditAsync(c, claims, tenantID, "lottery.tickets.grant", fmt.Sprintf("user:%s", res.UserID),
			fmt.Sprintf("campaign=%s delta=%d source=%s ref=%s idem=%s", res.CampaignCode, res.Granted, source, sourceRef, idemKey))
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":            true,
		"duplicate":     res.Duplicate,
		"tenant_id":     res.TenantID,
		"campaign_code": res.CampaignCode,
		"user_id":       res.UserID,
		"granted":       res.Granted,
		"bonus_tickets": res.BonusTickets,
		"grant":         res.Grant,
	})
}

func (s *server) handleListTicketGrants(c *gin.Context) {
	_, tenantID, ok := requireLotteryStaffRead(c)
	if !ok {
		return
	}
	campaignCode := strings.ToLower(strings.TrimSpace(c.Query("campaign_code")))
	userID := strings.TrimSpace(c.Query("user_id"))
	source := strings.ToLower(strings.TrimSpace(c.Query("source")))
	page := parsePositiveInt(c.Query("page"), 1)
	perPage := parsePositiveInt(c.Query("per_page"), parsePositiveInt(c.Query("limit"), 50))
	if perPage > 200 {
		perPage = 200
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	pg, err := s.grants.Paginate(tctx, page, perPage, func(q *gorm.DB) *gorm.DB {
		if campaignCode != "" {
			q = q.Where("campaign_code = ?", campaignCode)
		}
		if userID != "" {
			q = q.Where("user_id = ?", userID)
		}
		if source != "" {
			q = q.Where("source = ?", source)
		}
		return q.Order("id DESC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list ticket grants"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"grants":       pg.Data,
		"total":        pg.Total,
		"current_page": pg.CurrentPage,
		"per_page":     pg.PerPage,
		"last_page":    pg.LastPage,
	})
}

// ── Admin Campaign & Prize Pool CRUD Endpoints ───────────────────────────────

func (s *server) loadCampaignDetailViews(ctx context.Context, tenantID int, enabledOnly bool) ([]CampaignDetailView, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	campaigns, err := s.campaigns.All(tctx, func(q *gorm.DB) *gorm.DB {
		if enabledOnly {
			q = q.Where("enabled = ?", true)
		}
		return q.Order("id ASC")
	})
	if err != nil {
		return nil, err
	}
	if len(campaigns) == 0 {
		return []CampaignDetailView{}, nil
	}

	prizes, err := s.prizes.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("sort_order ASC, id ASC")
	})
	if err != nil {
		return nil, err
	}
	prizesByCamp := make(map[int64][]LotteryPrize, len(campaigns))
	weightByCamp := make(map[int64]int, len(campaigns))
	for _, p := range prizes {
		prizesByCamp[p.CampaignID] = append(prizesByCamp[p.CampaignID], p)
		if p.Enabled && p.Weight > 0 && (p.TotalStock == -1 || p.RemainingStock > 0) {
			weightByCamp[p.CampaignID] += p.Weight
		}
	}

	type drawAggRow struct {
		CampaignCode string `gorm:"column:campaign_code"`
		Status       string `gorm:"column:fulfillment_status"`
		Cnt          int64  `gorm:"column:cnt"`
	}
	var aggs []drawAggRow
	_ = s.db.WithContext(ctx).
		Table(pform.TableName("lottery_draws")).
		Select("campaign_code, fulfillment_status, COUNT(1) AS cnt").
		Where("tenant_id = ?", tenantID).
		Group("campaign_code, fulfillment_status").
		Scan(&aggs).Error

	totalDrawsByCode := make(map[string]int64, len(campaigns))
	pendingByCode := make(map[string]int64, len(campaigns))
	for _, r := range aggs {
		totalDrawsByCode[r.CampaignCode] += r.Cnt
		if r.Status == FulfillmentPendingClaim {
			pendingByCode[r.CampaignCode] += r.Cnt
		}
	}

	views := make([]CampaignDetailView, 0, len(campaigns))
	for _, cp := range campaigns {
		plist := prizesByCamp[cp.ID]
		if plist == nil {
			plist = []LotteryPrize{}
		}
		views = append(views, CampaignDetailView{
			LotteryCampaign:    cp,
			Prizes:             plist,
			TotalWeight:        weightByCamp[cp.ID],
			TotalDraws:         totalDrawsByCode[cp.Code],
			PendingClaimsCount: pendingByCode[cp.Code],
		})
	}
	return views, nil
}

func (s *server) handleListCampaigns(c *gin.Context) {
	_, tenantID, ok := requireLotteryStaffRead(c)
	if !ok {
		return
	}
	enabledOnly := c.Query("enabled_only") == "1" || strings.EqualFold(c.Query("enabled_only"), "true")
	views, err := s.loadCampaignDetailViews(c.Request.Context(), tenantID, enabledOnly)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list campaigns"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"campaigns": views})
}

type prizeUpsertPayload struct {
	Code                string  `json:"code"`
	Name                *string `json:"name"`
	PrizeType           *string `json:"prize_type"`
	PrizeTypeCamel      *string `json:"prizeType"`
	Weight              *int    `json:"weight"`
	TotalStock          *int    `json:"total_stock"`
	TotalStockCamel     *int    `json:"totalStock"`
	RemainingStock      *int    `json:"remaining_stock"`
	RemainingStockCamel *int    `json:"remainingStock"`
	CoinsAmount         *int64  `json:"coins_amount"`
	CoinsAmountCamel    *int64  `json:"coinsAmount"`
	ExtraDraws          *int    `json:"extra_draws"`
	ExtraDrawsCamel     *int    `json:"extraDraws"`
	RewardValue         *string `json:"reward_value"`
	RewardValueCamel    *string `json:"rewardValue"`
	SortOrder           *int    `json:"sort_order"`
	SortOrderCamel      *int    `json:"sortOrder"`
	Enabled             *bool   `json:"enabled"`
}

type campaignUpsertPayload struct {
	Code                    string               `json:"code"`
	Title                   *string              `json:"title"`
	Description             *string              `json:"description"`
	Enabled                 *bool                `json:"enabled"`
	DailyFreeDraws          *int                 `json:"daily_free_draws"`
	DailyFreeDrawsCamel     *int                 `json:"dailyFreeDraws"`
	CostCoinsPerDraw        *int64               `json:"cost_coins_per_draw"`
	CostCoinsPerDrawCamel   *int64               `json:"costCoinsPerDraw"`
	MaxPaidDrawsPerDay      *int                 `json:"max_paid_draws_per_day"`
	MaxPaidDrawsPerDayCamel *int                 `json:"maxPaidDrawsPerDay"`
	Timezone                *string              `json:"timezone"`
	HideProbabilities       *bool                `json:"hide_probabilities"`
	HideProbabilitiesCamel  *bool                `json:"hideProbabilities"`
	Prizes                  []prizeUpsertPayload `json:"prizes"`
}

func buildNewPrizeFromPayload(tenantID int, campaignID int64, in prizeUpsertPayload, now time.Time) (*LotteryPrize, error) {
	code, err := normalizeCodeSlug(in.Code, "prize code")
	if err != nil {
		return nil, err
	}
	name := ""
	if in.Name != nil {
		name = strings.TrimSpace(*in.Name)
	}
	if name == "" {
		return nil, errors.New("prize name is required")
	}
	rawType := ""
	if ptr := pickStrPtr(in.PrizeType, in.PrizeTypeCamel); ptr != nil {
		rawType = *ptr
	}
	pType, err := validatePrizeType(rawType)
	if err != nil {
		return nil, err
	}
	weight := 1
	if in.Weight != nil {
		weight = *in.Weight
	}
	if weight <= 0 || weight > 1_000_000 {
		return nil, errors.New("prize weight must be > 0")
	}

	totalStock := -1
	if ptr := pickIntPtr(in.TotalStock, in.TotalStockCamel); ptr != nil {
		totalStock = *ptr
	}
	if totalStock < -1 {
		return nil, errors.New("total_stock must be -1 (unlimited) or >= 0")
	}
	remainingStock := totalStock
	if ptr := pickIntPtr(in.RemainingStock, in.RemainingStockCamel); ptr != nil {
		remainingStock = *ptr
	}
	if totalStock == -1 {
		remainingStock = -1
	} else if remainingStock < 0 || remainingStock > totalStock {
		return nil, errors.New("remaining_stock must be between 0 and total_stock")
	}

	coinsAmount := int64(0)
	if ptr := pickInt64Ptr(in.CoinsAmount, in.CoinsAmountCamel); ptr != nil {
		coinsAmount = *ptr
	}
	if coinsAmount < 0 {
		return nil, errors.New("coins_amount cannot be negative")
	}
	if pType == PrizeTypeCoins && coinsAmount <= 0 {
		return nil, errors.New("coins_amount must be > 0 when prize_type is coins")
	}

	extraDraws := 0
	if ptr := pickIntPtr(in.ExtraDraws, in.ExtraDrawsCamel); ptr != nil {
		extraDraws = *ptr
	}
	if extraDraws < 0 {
		return nil, errors.New("extra_draws cannot be negative")
	}
	if pType == PrizeTypeExtraDraw && extraDraws <= 0 {
		return nil, errors.New("extra_draws must be > 0 when prize_type is extra_draw")
	}

	rewardVal := ""
	if ptr := pickStrPtr(in.RewardValue, in.RewardValueCamel); ptr != nil {
		rewardVal = strings.TrimSpace(*ptr)
	}
	sortOrder := 0
	if ptr := pickIntPtr(in.SortOrder, in.SortOrderCamel); ptr != nil {
		sortOrder = *ptr
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	return &LotteryPrize{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		Code:           code,
		Name:           name,
		PrizeType:      pType,
		Weight:         weight,
		TotalStock:     totalStock,
		RemainingStock: remainingStock,
		CoinsAmount:    coinsAmount,
		ExtraDraws:     extraDraws,
		RewardValue:    rewardVal,
		SortOrder:      sortOrder,
		Enabled:        enabled,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

func (s *server) handleCreateCampaign(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	var in campaignUpsertPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid campaign JSON payload"})
		return
	}

	code, err := normalizeCodeSlug(in.Code, "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	title := ""
	if in.Title != nil {
		title = strings.TrimSpace(*in.Title)
	}
	if title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "title is required"})
		return
	}
	desc := ""
	if in.Description != nil {
		desc = strings.TrimSpace(*in.Description)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	dailyFree := 1
	if ptr := pickIntPtr(in.DailyFreeDraws, in.DailyFreeDrawsCamel); ptr != nil {
		dailyFree = *ptr
	}
	if dailyFree < 0 || dailyFree > 1000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "daily_free_draws must be between 0 and 1000"})
		return
	}
	costCoins := int64(0)
	if ptr := pickInt64Ptr(in.CostCoinsPerDraw, in.CostCoinsPerDrawCamel); ptr != nil {
		costCoins = *ptr
	}
	if costCoins < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cost_coins_per_draw cannot be negative"})
		return
	}
	maxPaid := 10
	if ptr := pickIntPtr(in.MaxPaidDrawsPerDay, in.MaxPaidDrawsPerDayCamel); ptr != nil {
		maxPaid = *ptr
	}
	if maxPaid < 0 || maxPaid > 10000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "max_paid_draws_per_day must be between 0 and 10000"})
		return
	}
	rawTZ := "UTC"
	if in.Timezone != nil && strings.TrimSpace(*in.Timezone) != "" {
		rawTZ = *in.Timezone
	}
	tz, _, err := normalizeTimezone(rawTZ)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	hideProbs := true
	if ptr := pickBoolPtr(in.HideProbabilities, in.HideProbabilitiesCamel); ptr != nil {
		hideProbs = *ptr
	}

	now := s.nowUTC()
	campaign := LotteryCampaign{
		TenantID:           tenantID,
		Code:               code,
		Title:              title,
		Description:        desc,
		Enabled:            enabled,
		DailyFreeDraws:     dailyFree,
		CostCoinsPerDraw:   costCoins,
		MaxPaidDrawsPerDay: maxPaid,
		Timezone:           tz,
		HideProbabilities:  hideProbs,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	createdPrizes := make([]LotteryPrize, 0, len(in.Prizes))

	err = s.runTx(c.Request.Context(), func(tx *gorm.DB) error {
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := s.campaigns.WithTx(tx).Create(tctx, &campaign); err != nil {
			return err
		}
		for _, pIn := range in.Prizes {
			pr, pErr := buildNewPrizeFromPayload(tenantID, campaign.ID, pIn, now)
			if pErr != nil {
				return pErr
			}
			if err := s.prizes.WithTx(tx).Create(tctx, pr); err != nil {
				return err
			}
			createdPrizes = append(createdPrizes, *pr)
		}
		return nil
	})
	if err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "campaign code or prize code already exists in tenant"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	totalWeight := 0
	for _, p := range createdPrizes {
		if p.Enabled && p.Weight > 0 && (p.TotalStock == -1 || p.RemainingStock > 0) {
			totalWeight += p.Weight
		}
	}
	s.auditAsync(c, claims, tenantID, "lottery.campaign.create", campaign.Code, fmt.Sprintf("title=%s prizes=%d", campaign.Title, len(createdPrizes)))
	c.JSON(http.StatusCreated, gin.H{
		"ok": true,
		"campaign": CampaignDetailView{
			LotteryCampaign: campaign,
			Prizes:          createdPrizes,
			TotalWeight:     totalWeight,
		},
	})
}

func (s *server) handleUpdateCampaign(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	code, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var in campaignUpsertPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid campaign JSON payload"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	existing, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
		return
	}

	updates := map[string]any{"updated_at": s.nowUTC()}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "title cannot be empty"})
			return
		}
		updates["title"] = t
		existing.Title = t
	}
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		updates["description"] = d
		existing.Description = d
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
		existing.Enabled = *in.Enabled
	}
	if ptr := pickIntPtr(in.DailyFreeDraws, in.DailyFreeDrawsCamel); ptr != nil {
		if *ptr < 0 || *ptr > 1000 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "daily_free_draws must be between 0 and 1000"})
			return
		}
		updates["daily_free_draws"] = *ptr
		existing.DailyFreeDraws = *ptr
	}
	if ptr := pickInt64Ptr(in.CostCoinsPerDraw, in.CostCoinsPerDrawCamel); ptr != nil {
		if *ptr < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cost_coins_per_draw cannot be negative"})
			return
		}
		updates["cost_coins_per_draw"] = *ptr
		existing.CostCoinsPerDraw = *ptr
	}
	if ptr := pickIntPtr(in.MaxPaidDrawsPerDay, in.MaxPaidDrawsPerDayCamel); ptr != nil {
		if *ptr < 0 || *ptr > 10000 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "max_paid_draws_per_day must be between 0 and 10000"})
			return
		}
		updates["max_paid_draws_per_day"] = *ptr
		existing.MaxPaidDrawsPerDay = *ptr
	}
	if in.Timezone != nil {
		tz, _, tzErr := normalizeTimezone(*in.Timezone)
		if tzErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": tzErr.Error()})
			return
		}
		updates["timezone"] = tz
		existing.Timezone = tz
	}
	if ptr := pickBoolPtr(in.HideProbabilities, in.HideProbabilitiesCamel); ptr != nil {
		updates["hide_probabilities"] = *ptr
		existing.HideProbabilities = *ptr
	}

	if err := s.campaigns.Updates(tctx, existing.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update campaign"})
		return
	}

	prizes, _ := s.prizes.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("campaign_id = ?", existing.ID).Order("sort_order ASC, id ASC")
	})
	totalWeight := 0
	for _, p := range prizes {
		if p.Enabled && p.Weight > 0 && (p.TotalStock == -1 || p.RemainingStock > 0) {
			totalWeight += p.Weight
		}
	}

	s.auditAsync(c, claims, tenantID, "lottery.campaign.update", existing.Code, fmt.Sprintf("enabled=%v free=%d coins=%d", existing.Enabled, existing.DailyFreeDraws, existing.CostCoinsPerDraw))
	c.JSON(http.StatusOK, gin.H{
		"ok": true,
		"campaign": CampaignDetailView{
			LotteryCampaign: *existing,
			Prizes:          prizes,
			TotalWeight:     totalWeight,
		},
	})
}

func (s *server) handleDeleteCampaign(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	code, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	existing, err := s.campaigns.FirstWhere(tctx, "code = ?", code)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
		return
	}
	if err := s.campaigns.Delete(tctx, existing.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete campaign"})
		return
	}
	s.auditAsync(c, claims, tenantID, "lottery.campaign.delete", existing.Code, "")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *server) handleCreatePrize(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	campCode, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	campaign, err := s.campaigns.FirstWhere(tctx, "code = ?", campCode)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
		return
	}

	var in prizeUpsertPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prize JSON payload"})
		return
	}
	prize, err := buildNewPrizeFromPayload(tenantID, campaign.ID, in, s.nowUTC())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := s.prizes.Create(tctx, prize); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "prize code already exists in campaign"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create prize"})
		return
	}

	s.auditAsync(c, claims, tenantID, "lottery.prize.create", fmt.Sprintf("%s/%s", campaign.Code, prize.Code),
		fmt.Sprintf("type=%s weight=%d stock=%d", prize.PrizeType, prize.Weight, prize.TotalStock))
	c.JSON(http.StatusCreated, gin.H{"ok": true, "prize": prize})
}

func (s *server) handleUpdatePrize(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	campCode, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	prizeID, err := strconv.ParseInt(strings.TrimSpace(c.Param("prizeId")), 10, 64)
	if err != nil || prizeID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prizeId"})
		return
	}

	var in prizeUpsertPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prize JSON payload"})
		return
	}

	var updated LotteryPrize
	var badReqErr error
	var notFound bool
	var conflict bool

	txErr := s.runTx(c.Request.Context(), func(tx *gorm.DB) error {
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		campaign, cErr := s.campaigns.WithTx(tx).FirstWhere(tctx, "code = ?", campCode)
		if pform.IsNotFound(cErr) {
			notFound = true
			return cErr
		}
		if cErr != nil {
			return cErr
		}

		var existing LotteryPrize
		if err := pform.LockForUpdate(tx).
			Where("tenant_id = ? AND campaign_id = ? AND id = ?", tenantID, campaign.ID, prizeID).
			First(&existing).Error; err != nil {
			if pform.IsNotFound(err) {
				notFound = true
			}
			return err
		}

		now := s.nowUTC()
		updates := map[string]any{"updated_at": now}

		if strings.TrimSpace(in.Code) != "" {
			normCode, nErr := normalizeCodeSlug(in.Code, "prize code")
			if nErr != nil {
				badReqErr = nErr
				return nErr
			}
			updates["code"] = normCode
			existing.Code = normCode
		}
		if in.Name != nil {
			nm := strings.TrimSpace(*in.Name)
			if nm == "" {
				badReqErr = errors.New("prize name cannot be empty")
				return badReqErr
			}
			updates["name"] = nm
			existing.Name = nm
		}
		if ptr := pickStrPtr(in.PrizeType, in.PrizeTypeCamel); ptr != nil {
			pt, vErr := validatePrizeType(*ptr)
			if vErr != nil {
				badReqErr = vErr
				return vErr
			}
			updates["prize_type"] = pt
			existing.PrizeType = pt
		}
		if in.Weight != nil {
			if *in.Weight <= 0 || *in.Weight > 1_000_000 {
				badReqErr = errors.New("prize weight must be > 0")
				return badReqErr
			}
			updates["weight"] = *in.Weight
			existing.Weight = *in.Weight
		}
		if ptr := pickInt64Ptr(in.CoinsAmount, in.CoinsAmountCamel); ptr != nil {
			if *ptr < 0 {
				badReqErr = errors.New("coins_amount cannot be negative")
				return badReqErr
			}
			updates["coins_amount"] = *ptr
			existing.CoinsAmount = *ptr
		}
		if ptr := pickIntPtr(in.ExtraDraws, in.ExtraDrawsCamel); ptr != nil {
			if *ptr < 0 {
				badReqErr = errors.New("extra_draws cannot be negative")
				return badReqErr
			}
			updates["extra_draws"] = *ptr
			existing.ExtraDraws = *ptr
		}
		if existing.PrizeType == PrizeTypeCoins && existing.CoinsAmount <= 0 {
			badReqErr = errors.New("coins_amount must be > 0 when prize_type is coins")
			return badReqErr
		}
		if existing.PrizeType == PrizeTypeExtraDraw && existing.ExtraDraws <= 0 {
			badReqErr = errors.New("extra_draws must be > 0 when prize_type is extra_draw")
			return badReqErr
		}

		totalPtr := pickIntPtr(in.TotalStock, in.TotalStockCamel)
		remPtr := pickIntPtr(in.RemainingStock, in.RemainingStockCamel)
		if totalPtr != nil {
			if *totalPtr < -1 {
				badReqErr = errors.New("total_stock must be -1 or >= 0")
				return badReqErr
			}
			existing.TotalStock = *totalPtr
			updates["total_stock"] = *totalPtr
			if *totalPtr == -1 {
				existing.RemainingStock = -1
				updates["remaining_stock"] = -1
			} else if remPtr == nil && existing.RemainingStock < 0 {
				existing.RemainingStock = *totalPtr
				updates["remaining_stock"] = *totalPtr
			}
		}
		if remPtr != nil && existing.TotalStock >= 0 {
			if *remPtr < 0 || *remPtr > existing.TotalStock {
				badReqErr = errors.New("remaining_stock must be between 0 and total_stock")
				return badReqErr
			}
			existing.RemainingStock = *remPtr
			updates["remaining_stock"] = *remPtr
		}

		if ptr := pickStrPtr(in.RewardValue, in.RewardValueCamel); ptr != nil {
			rv := strings.TrimSpace(*ptr)
			updates["reward_value"] = rv
			existing.RewardValue = rv
		}
		if ptr := pickIntPtr(in.SortOrder, in.SortOrderCamel); ptr != nil {
			updates["sort_order"] = *ptr
			existing.SortOrder = *ptr
		}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
			existing.Enabled = *in.Enabled
		}

		if err := s.prizes.WithTx(tx).Updates(tctx, existing.ID, updates); err != nil {
			if pform.IsUniqueViolation(err) {
				conflict = true
			}
			return err
		}
		existing.UpdatedAt = now
		updated = existing
		return nil
	})
	if txErr != nil {
		switch {
		case notFound:
			c.JSON(http.StatusNotFound, gin.H{"error": "campaign or prize not found"})
		case badReqErr != nil:
			c.JSON(http.StatusBadRequest, gin.H{"error": badReqErr.Error()})
		case conflict:
			c.JSON(http.StatusConflict, gin.H{"error": "prize code already exists in campaign"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update prize"})
		}
		return
	}

	s.auditAsync(c, claims, tenantID, "lottery.prize.update", fmt.Sprintf("%s/%s", campCode, updated.Code),
		fmt.Sprintf("weight=%d stock=%d/%d enabled=%v", updated.Weight, updated.RemainingStock, updated.TotalStock, updated.Enabled))
	c.JSON(http.StatusOK, gin.H{"ok": true, "prize": updated})
}

func (s *server) handleDeletePrize(c *gin.Context) {
	claims, tenantID, ok := requireLotteryAdmin(c)
	if !ok {
		return
	}
	campCode, err := normalizeCodeSlug(c.Param("code"), "code")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	prizeID, err := strconv.ParseInt(strings.TrimSpace(c.Param("prizeId")), 10, 64)
	if err != nil || prizeID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prizeId"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	campaign, err := s.campaigns.FirstWhere(tctx, "code = ?", campCode)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "campaign not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load campaign"})
		return
	}

	prize, err := s.prizes.FirstWhere(tctx, "campaign_id = ? AND id = ?", campaign.ID, prizeID)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "prize not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load prize"})
		return
	}

	if err := s.prizes.Delete(tctx, prize.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete prize"})
		return
	}
	s.auditAsync(c, claims, tenantID, "lottery.prize.delete", fmt.Sprintf("%s/%s", campCode, prize.Code), "")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Admin Draw Logs & Claim Fulfillment ──────────────────────────────────────

func (s *server) queryTenantDraws(ctx context.Context, tenantID int, campaignCode, userID, prizeType, status, claimCode string, page, perPage int) (*pform.Page[LotteryDraw], error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	return s.draws.Paginate(tctx, page, perPage, func(q *gorm.DB) *gorm.DB {
		if campaignCode != "" {
			q = q.Where("campaign_code = ?", campaignCode)
		}
		if userID != "" {
			q = q.Where("user_id = ?", userID)
		}
		if prizeType != "" {
			q = q.Where("prize_type = ?", prizeType)
		}
		if status != "" {
			q = q.Where("fulfillment_status = ?", status)
		}
		if claimCode != "" {
			q = q.Where("claim_code = ?", claimCode)
		}
		return q.Order("id DESC")
	})
}

func (s *server) handleListDraws(c *gin.Context) {
	_, tenantID, ok := requireLotteryStaffRead(c)
	if !ok {
		return
	}
	campaignCode := strings.ToLower(strings.TrimSpace(c.Query("campaign_code")))
	userID := strings.TrimSpace(c.Query("user_id"))
	prizeType := strings.ToLower(strings.TrimSpace(c.Query("prize_type")))
	status := strings.ToLower(strings.TrimSpace(c.Query("fulfillment_status")))
	claimCode := strings.ToUpper(strings.TrimSpace(c.Query("claim_code")))
	page := parsePositiveInt(c.Query("page"), 1)
	perPage := parsePositiveInt(c.Query("per_page"), parsePositiveInt(c.Query("limit"), 50))
	if perPage > 200 {
		perPage = 200
	}

	pg, err := s.queryTenantDraws(c.Request.Context(), tenantID, campaignCode, userID, prizeType, status, claimCode, page, perPage)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list draws"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"draws":        pg.Data,
		"total":        pg.Total,
		"current_page": pg.CurrentPage,
		"per_page":     pg.PerPage,
		"last_page":    pg.LastPage,
	})
}

func (s *server) handleFulfillDraw(c *gin.Context) {
	claims, tenantID, ok := requireLotteryFulfill(c)
	if !ok {
		return
	}
	drawNo := strings.TrimSpace(c.Param("drawNo"))
	if drawNo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "drawNo is required"})
		return
	}

	tctx := pform.WithTenantID(c.Request.Context(), tenantID)
	draw, err := s.draws.FirstWhere(tctx, "draw_no = ?", drawNo)
	if pform.IsNotFound(err) {
		c.JSON(http.StatusNotFound, gin.H{"error": "draw record not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load draw record"})
		return
	}

	if draw.FulfillmentStatus == FulfillmentFulfilled {
		c.JSON(http.StatusOK, gin.H{"ok": true, "already_fulfilled": true, "draw": draw})
		return
	}
	if draw.FulfillmentStatus == FulfillmentNone || draw.PrizeType == PrizeTypeEmpty {
		c.JSON(http.StatusConflict, gin.H{"error": "empty draw has no claimable reward to fulfill"})
		return
	}

	if err := s.draws.Updates(tctx, draw.ID, map[string]any{
		"fulfillment_status": FulfillmentFulfilled,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fulfill draw"})
		return
	}
	draw.FulfillmentStatus = FulfillmentFulfilled

	s.auditAsync(c, claims, tenantID, "lottery.draw.fulfill", draw.DrawNo,
		fmt.Sprintf("user=%s prize=%s claim_code=%s", draw.UserID, draw.PrizeCode, draw.ClaimCode))
	c.JSON(http.StatusOK, gin.H{"ok": true, "draw": draw})
}

// ── Embedded Inertia Vue 3 + pf-ui Admin Console ─────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	_, tenantID, ok := requireLotteryStaffRead(c)
	if !ok {
		return
	}

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.capabilitiesMap(ctx.Request.Context()), nil
		}),
		"campaigns": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.loadCampaignDetailViews(ctx.Request.Context(), tenantID, false)
		}),
		"draws": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			pg, err := s.queryTenantDraws(ctx.Request.Context(), tenantID, "", "", "", "", "", 1, 80)
			if err != nil {
				return nil, err
			}
			return pg.Data, nil
		}),
		"grants": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
			pg, err := s.grants.Paginate(tctx, 1, 50, func(q *gorm.DB) *gorm.DB {
				return q.Order("id DESC")
			})
			if err != nil {
				return nil, err
			}
			return pg.Data, nil
		}),
	})
}
