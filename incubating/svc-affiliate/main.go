// svc-affiliate — Multi-Tenant Referral Attribution, Anti-Fraud & Commission Settlement Center for PlatFarm.
package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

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
	mount         = "/api/affiliate"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db                *gorm.DB
	programs          *pform.TenantRepo[AffiliateProgram]
	promoters         *pform.TenantRepo[AffiliatePromoter]
	referrals         *pform.TenantRepo[AffiliateReferral]
	rewards           *pform.TenantRepo[AffiliateReward]
	globalPrograms    *pform.Repo[AffiliateProgram]
	globalPromoters   *pform.Repo[AffiliatePromoter]
	globalReferrals   *pform.Repo[AffiliateReferral]
	globalRewards     *pform.Repo[AffiliateReward]
	pfc               *pfclient.Client
	gatewayConfigured bool
	ipHashSalt        string
	inertia           *pfinertia.Engine
	wakeCh            chan struct{}
	sweepMu           sync.Mutex
	settling          sync.Map
}

func main() {
	pfauth.Load()

	otelShutdown, err := otelx.Init(context.Background(), "svc-affiliate")
	if err != nil {
		log.Printf("otel init warning: %v", err)
	}

	dsn := pform.MustEnvDSN("AFFILIATE_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate svc-affiliate db: %v", err)
	}

	var pfc *pfclient.Client
	if hasGatewayEnv() {
		pfc = pfclient.FromEnv()
	}
	srvObj := newServer(db, pfc)

	bgCtx, bgCancel := context.WithCancel(context.Background())
	workerInterval := 15 * time.Second
	if raw := strings.TrimSpace(os.Getenv("AFFILIATE_WORKER_INTERVAL")); raw != "" {
		if d, pErr := time.ParseDuration(raw); pErr == nil && d > 0 {
			workerInterval = d
		}
	}
	srvObj.startWorker(bgCtx, workerInterval)

	gin.SetMode(gin.ReleaseMode)
	handler := metrics.Middleware("svc-affiliate", srvObj.router())
	httpSrv := &http.Server{Addr: ":8080", Handler: handler}
	go func() {
		log.Println("svc-affiliate listening on :8080")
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

func hasGatewayEnv() bool {
	return strings.TrimSpace(os.Getenv("GATEWAY_URL")) != "" ||
		strings.TrimSpace(os.Getenv("PF_CLIENT_ID")) != "" ||
		strings.TrimSpace(os.Getenv("PF_SERVICE_TOKEN")) != ""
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
	gwConfigured := pfc != nil
	if pfc == nil && hasGatewayEnv() {
		pfc = pfclient.FromEnv()
		gwConfigured = true
	}

	salt := strings.TrimSpace(os.Getenv("AFFILIATE_IP_HASH_SALT"))
	if salt == "" {
		salt = "platfarm-affiliate-default-salt-v1"
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "推广裂变与分佣邀请中心 · svc-affiliate",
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
		programs:          pform.NewTenantRepo[AffiliateProgram](db),
		promoters:         pform.NewTenantRepo[AffiliatePromoter](db),
		referrals:         pform.NewTenantRepo[AffiliateReferral](db),
		rewards:           pform.NewTenantRepo[AffiliateReward](db),
		globalPrograms:    pform.NewRepo[AffiliateProgram](db),
		globalPromoters:   pform.NewRepo[AffiliatePromoter](db),
		globalReferrals:   pform.NewRepo[AffiliateReferral](db),
		globalRewards:     pform.NewRepo[AffiliateReward](db),
		pfc:               pfc,
		gatewayConfigured: gwConfigured,
		ipHashSalt:        salt,
		inertia:           inertia,
		wakeCh:            make(chan struct{}, 1),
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

	// Public click tracking probe (listed in mount.public_routes)
	r.OPTIONS(mount+"/public/click", s.publicClickCORSMiddleware())
	r.POST(mount+"/public/click", s.publicClickCORSMiddleware(), s.handlePublicClick)

	// Promoter self-service & contract-test probe
	r.GET(mount+"/me", s.handleMe)
	r.PATCH(mount+"/me/slug", s.handleUpdateMySlug)

	// Referral registration bind & Order / Refund conversion hooks
	r.POST(mount+"/bind", s.handleBind)
	r.POST(mount+"/conversions/order", s.handleOrderConversion)
	r.POST(mount+"/conversions/refund", s.handleRefundConversion)

	// Tenant-isolated Program configuration
	r.GET(mount+"/program", s.handleGetProgram)
	r.PUT(mount+"/program", s.handleUpdateProgram)

	// Tenant-isolated Promoters, Referrals & Rewards management
	r.GET(mount+"/promoters", s.handleListPromoters)
	r.PATCH(mount+"/promoters/:id/status", s.handleUpdatePromoterStatus)
	r.GET(mount+"/referrals", s.handleListReferrals)
	r.GET(mount+"/rewards", s.handleListRewards)
	r.POST(mount+"/rewards/settle-due", s.handleSettleDueRewards)
	r.POST(mount+"/rewards/:rewardNo/settle", s.handleSettleRewardByNo)

	// Embedded Inertia Vue 3 + pf-ui Admin Console (GET /console & GET /console/*)
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

func (s *server) publicClickCORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin != "" {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
		} else {
			c.Header("Access-Control-Allow-Origin", "*")
		}
		c.Header("Access-Control-Allow-Methods", "POST, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// ── Auth, Scope & Strict Multi-Tenant Boundary Helpers ───────────────────────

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

// canOverrideTenant strictly restricts cross-tenant overrides (?tenantId= or body tenant_id)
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

func resolveTenantID(c *gin.Context, claims *pfauth.Claims, bodyTenantID int) (int, bool) {
	own := effectiveTenantID(claims)
	raw := strings.TrimSpace(c.Query("tenantId"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("tenant_id"))
	}
	if raw != "" {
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
	if bodyTenantID > 0 {
		if !canOverrideTenant(claims) && bodyTenantID != own {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant access requires platform superadmin"})
			return 0, false
		}
		return bodyTenantID, true
	}
	return own, true
}

func hasAnyAffiliateScope(claims *pfauth.Claims, allowed ...string) bool {
	for _, sc := range allowed {
		if claims.HasScope("svc-affiliate:"+sc) || claims.HasScope(sc) {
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
	return hasAnyAffiliateScope(probe, allowed...)
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func checkCallerScopes(c *gin.Context, claims *pfauth.Claims, requiredLabel string, allowed ...string) bool {
	if claims.TokenType == "service" || claims.TokenType == "app" {
		if len(claims.Scopes) > 0 && !hasAnyAffiliateScope(claims, allowed...) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": requiredLabel + " scope required"})
			return false
		}
		if claims.TokenType == "app" && len(claims.Scopes) == 0 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": requiredLabel + " scope required"})
			return false
		}
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !hasCallerOnlyScope(claims, allowed...) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "caller " + requiredLabel + " scope required"})
			return false
		}
	}
	return true
}

// requireAffiliateWrite authorizes internal service/app tokens (with affiliate.write / affiliate.admin)
// OR tenant/platform admins (claims.Role == "admin").
func requireAffiliateWrite(c *gin.Context, bodyTenantID int) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if !checkCallerScopes(c, claims, "affiliate.write", "affiliate.write", "affiliate.admin") {
		return nil, 0, false
	}
	if claims.TokenType != "service" && claims.TokenType != "app" && claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role or service token with affiliate.write required"})
		return nil, 0, false
	}
	tid, tok := resolveTenantID(c, claims, bodyTenantID)
	if !tok {
		return nil, 0, false
	}
	return claims, tid, true
}

// requireAffiliateAdmin authorizes tenant/platform admins OR service/app tokens with affiliate.admin.
func requireAffiliateAdmin(c *gin.Context, bodyTenantID int) (*pfauth.Claims, int, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, 0, false
	}
	if !checkCallerScopes(c, claims, "affiliate.admin", "affiliate.admin") {
		return nil, 0, false
	}
	if claims.TokenType != "service" && claims.TokenType != "app" && claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, 0, false
	}
	tid, tok := resolveTenantID(c, claims, bodyTenantID)
	if !tok {
		return nil, 0, false
	}
	return claims, tid, true
}

// ── Zero-PII Salted SHA-256 Hashing Helpers ──────────────────────────────────

func normalizeClientIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.Trim(s, "[]")
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	return s
}

func (s *server) hashIP(tenantID int, rawIP string) string {
	norm := normalizeClientIP(rawIP)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("pf-aff-ip:v1:%s:t:%d:%s", s.ipHashSalt, tenantID, norm)))
	return hex.EncodeToString(sum[:])
}

func (s *server) hashUA(tenantID int, rawUA string) string {
	norm := strings.TrimSpace(rawUA)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("pf-aff-ua:v1:%s:t:%d:%s", s.ipHashSalt, tenantID, norm)))
	return hex.EncodeToString(sum[:])
}

func (s *server) capabilitiesView(ctx context.Context) map[string]any {
	billingOK := false
	lotteryOK := false
	if s.gatewayConfigured && s.pfc != nil {
		pCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		billingOK = s.pfc.IsCapabilityAvailable(pCtx, "/api/billing")
		lotteryOK = s.pfc.IsCapabilityAvailable(pCtx, "/api/lottery")
	}
	return map[string]any{
		"gatewayConfigured": s.gatewayConfigured,
		"billingAvailable":  billingOK,
		"lotteryAvailable":  lotteryOK,
	}
}

// ── Embedded Inertia Vue 3 + pf-ui Admin Console ─────────────────────────────

func (s *server) handleConsole(c *gin.Context) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	tid, ok := resolveTenantID(c, claims, 0)
	if !ok {
		return
	}
	isAdmin := claims.Role == "admin" || claims.TokenType == "service"

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.capabilitiesView(ctx.Request.Context()), nil
		}),
		"program": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			return s.ensureProgram(ctx.Request.Context(), tid)
		}),
		"myProfile": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			if claims.UserId <= 0 {
				return nil, nil
			}
			return s.ensurePromoter(ctx.Request.Context(), tid, claims.UserId)
		}),
		"promoters": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tCtx := pform.WithTenantID(ctx.Request.Context(), tid)
			if !isAdmin {
				if claims.UserId <= 0 {
					return []AffiliatePromoter{}, nil
				}
				return s.promoters.All(tCtx, func(db *gorm.DB) *gorm.DB {
					return db.Where("user_id = ?", claims.UserId)
				})
			}
			return s.promoters.All(tCtx, func(db *gorm.DB) *gorm.DB {
				return db.Order("total_coins_earned DESC, referrals_count DESC, id DESC").Limit(100)
			})
		}),
		"referrals": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tCtx := pform.WithTenantID(ctx.Request.Context(), tid)
			return s.referrals.All(tCtx, func(db *gorm.DB) *gorm.DB {
				if !isAdmin {
					db = db.Where("promoter_user_id = ?", claims.UserId)
				}
				return db.Order("id DESC").Limit(100)
			})
		}),
		"rewards": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
			tCtx := pform.WithTenantID(ctx.Request.Context(), tid)
			return s.rewards.All(tCtx, func(db *gorm.DB) *gorm.DB {
				if !isAdmin {
					db = db.Where("promoter_user_id = ?", claims.UserId)
				}
				return db.Order("id DESC").Limit(100)
			})
		}),
	})
}
