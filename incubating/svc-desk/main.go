// svc-desk — 全渠道客服座席与 SLA 履约工单台插件 (PlatFarm，100% 领域无关)。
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
	mount         = "/api/desk"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var (
	draining  atomic.Bool
	slugBadRE = regexp.MustCompile(`[^a-z0-9-]+`)
)

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("DESK_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initDeskDB(db); err != nil {
		log.Fatalf("init desk db: %v", err)
	}

	pfc := pfclient.FromEnv()
	cfgProv := newDeskConfigProvider(pfc)

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc, cfgProv)}
	go func() {
		log.Println("svc-desk listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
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

func initDeskDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

// ── Auth & Identity Helpers ─────────────────────────────────────────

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

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

func actorID(claims *pfauth.Claims) string {
	if claims == nil {
		return "anonymous"
	}
	if claims.UserId > 0 {
		return strconv.Itoa(claims.UserId)
	}
	if claims.Svc != "" {
		return "svc:" + claims.Svc
	}
	return "system"
}

func actorName(claims *pfauth.Claims) string {
	if claims == nil {
		return "anonymous"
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

func requireDeskStaff(c *gin.Context, agentRepo *pform.TenantRepo[DeskAgent], scope string) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) == 0 || scope == "" || claims.HasScope("svc-desk:"+scope) || claims.HasScope(scope) {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing scope: " + scope})
		return nil, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 && scope != "" {
		if !claims.HasScope("svc-desk:"+scope) && !claims.HasScope(scope) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing caller scope: " + scope})
			return nil, false
		}
	}
	if claims.Role == "admin" || claims.Role == "agent" {
		return claims, true
	}
	if claims.UserId > 0 && agentRepo != nil {
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		if ag, err := agentRepo.FirstWhere(tctx, "user_id = ?", claims.UserId); err == nil && ag != nil {
			return claims, true
		}
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or desk agent role required"})
	return nil, false
}

func requireDeskAdmin(c *gin.Context, scope string) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) == 0 || scope == "" || claims.HasScope("svc-desk:"+scope) || claims.HasScope(scope) {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing scope: " + scope})
		return nil, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 && scope != "" {
		if !claims.HasScope("svc-desk:"+scope) && !claims.HasScope(scope) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing caller scope: " + scope})
			return nil, false
		}
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func normalizeKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "_", "-")
	s = slugBadRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 64 {
		s = strings.Trim(s[:64], "-")
	}
	return s
}

func normalizeCurrency(cur string) string {
	c := strings.ToUpper(strings.TrimSpace(cur))
	if len(c) < 3 || len(c) > 6 {
		return "USD"
	}
	return c
}

func ensureAgentForClaims(ctx context.Context, db *gorm.DB, tenantID int, claims *pfauth.Claims, explicitAgentID int64, now time.Time) (*DeskAgent, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	agentRepo := pform.NewTenantRepo[DeskAgent](db)

	if explicitAgentID > 0 {
		ag, err := agentRepo.Find(tctx, explicitAgentID)
		if err != nil {
			if pform.IsNotFound(err) {
				return nil, errAgentNotFound
			}
			return nil, err
		}
		ag.Hydrate()
		return ag, nil
	}

	uid := claims.UserId
	if uid <= 0 {
		return nil, errAgentNotFound
	}
	ag, err := agentRepo.FirstWhere(tctx, "user_id = ?", uid)
	if err == nil {
		ag.Hydrate()
		return ag, nil
	}
	if !pform.IsNotFound(err) {
		return nil, err
	}

	created := DeskAgent{
		TenantID:      tenantID,
		UserID:        uid,
		DisplayName:   firstNonEmpty(claims.Username, fmt.Sprintf("Agent-%d", uid)),
		Status:        "online",
		SkillsJSON:    pform.RawJSON(`[]`),
		MaxConcurrent: 5,
		ActiveCount:   0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := agentRepo.Create(tctx, &created); err != nil {
		// Handle concurrent create race
		if pform.IsUniqueViolation(err) {
			if again, gerr := agentRepo.FirstWhere(tctx, "user_id = ?", uid); gerr == nil {
				again.Hydrate()
				return again, nil
			}
		}
		return nil, err
	}
	created.Hydrate()
	return &created, nil
}

func appendTicketEvent(ctx context.Context, db *gorm.DB, tenantID int, ticketNo, eventType, actID, actName string, detail any, now time.Time) {
	tctx := pform.WithTenantID(ctx, tenantID)
	evRepo := pform.NewTenantRepo[DeskTicketEvent](db)
	_ = evRepo.Create(tctx, &DeskTicketEvent{
		TenantID:   tenantID,
		TicketNo:   ticketNo,
		EventType:  eventType,
		ActorID:    actID,
		ActorName:  actName,
		DetailJSON: marshalJSONObject(detail),
		CreatedAt:  now,
	})
}

// ── Router ──────────────────────────────────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client, cfgProv *DeskConfigProvider) *gin.Engine {
	if cfgProv == nil {
		cfgProv = newDeskConfigProvider(pfc)
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "客服与履约工单 · svc-desk",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfinertia.DefaultPFUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	agentRepo := pform.NewTenantRepo[DeskAgent](db)
	queueRepo := pform.NewTenantRepo[DeskQueue](db)
	convRepo := pform.NewTenantRepo[DeskConversation](db)
	msgRepo := pform.NewTenantRepo[DeskMessage](db)
	ticketRepo := pform.NewTenantRepo[DeskTicket](db)
	proofRepo := pform.NewTenantRepo[DeskProof](db)
	eventRepo := pform.NewTenantRepo[DeskTicketEvent](db)

	// ── Health & Identity ───────────────────────────────────────────

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true, "service": "svc-desk"})
	})
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":   "svc-desk",
			"userId":    claims.UserId,
			"username":  claims.Username,
			"role":      claims.Role,
			"tenantId":  effectiveTenantID(claims),
			"tokenType": claims.TokenType,
		})
	})

	// ── Runtime Config Status ───────────────────────────────────────

	r.GET(mount+"/config/status", func(c *gin.Context) {
		if _, ok := requireDeskStaff(c, agentRepo, "desk.read"); !ok {
			return
		}
		cfg := cfgProv.Get(c.Request.Context())
		c.JSON(http.StatusOK, cfg)
	})

	// ── Agents & Presence ───────────────────────────────────────────

	r.GET(mount+"/agents", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		items, err := agentRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if st := strings.TrimSpace(c.Query("status")); st != "" {
				q = q.Where("status = ?", normalizeAgentStatus(st))
			}
			return q.Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range items {
			items[i].Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"agents": items})
	})

	r.POST(mount+"/agents", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.write")
		if !ok {
			return
		}
		var req struct {
			UserID        int      `json:"userId"`
			DisplayName   string   `json:"displayName"`
			Status        string   `json:"status"`
			Skills        []string `json:"skills"`
			MaxConcurrent int      `json:"maxConcurrent"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		if req.UserID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "positive userId is required"})
			return
		}
		maxConc := req.MaxConcurrent
		if maxConc <= 0 {
			maxConc = 5
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()

		existing, err := agentRepo.FirstWhere(tctx, "user_id = ?", req.UserID)
		if err == nil && existing != nil {
			updates := map[string]any{
				"display_name":   firstNonEmpty(req.DisplayName, existing.DisplayName),
				"status":         normalizeAgentStatus(firstNonEmpty(req.Status, existing.Status)),
				"max_concurrent": maxConc,
				"updated_at":     now,
			}
			if req.Skills != nil {
				updates["skills_json"] = marshalStringSlice(req.Skills)
			}
			if err := agentRepo.Updates(tctx, existing.ID, updates); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			updated, _ := agentRepo.Find(tctx, existing.ID)
			if updated != nil {
				updated.Hydrate()
			}
			c.JSON(http.StatusOK, gin.H{"agent": updated})
			return
		}

		agent := DeskAgent{
			TenantID:      tid,
			UserID:        req.UserID,
			DisplayName:   firstNonEmpty(req.DisplayName, fmt.Sprintf("Agent-%d", req.UserID)),
			Status:        normalizeAgentStatus(firstNonEmpty(req.Status, "online")),
			SkillsJSON:    marshalStringSlice(req.Skills),
			MaxConcurrent: maxConc,
			ActiveCount:   0,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := agentRepo.Create(tctx, &agent); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		agent.Hydrate()
		c.JSON(http.StatusCreated, gin.H{"agent": agent})
	})

	r.PATCH(mount+"/agents/:id", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.write")
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid agent id"})
			return
		}
		var req struct {
			DisplayName   *string  `json:"displayName"`
			Status        *string  `json:"status"`
			Skills        []string `json:"skills"`
			MaxConcurrent *int     `json:"maxConcurrent"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		ag, err := agentRepo.Find(tctx, id)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updates := map[string]any{"updated_at": cfgProv.now().UTC()}
		if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
			updates["display_name"] = strings.TrimSpace(*req.DisplayName)
		}
		if req.Status != nil {
			updates["status"] = normalizeAgentStatus(*req.Status)
		}
		if req.Skills != nil {
			updates["skills_json"] = marshalStringSlice(req.Skills)
		}
		if req.MaxConcurrent != nil && *req.MaxConcurrent > 0 {
			updates["max_concurrent"] = *req.MaxConcurrent
		}
		if err := agentRepo.Updates(tctx, ag.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updated, _ := agentRepo.Find(tctx, ag.ID)
		if updated != nil {
			updated.Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"agent": updated})
	})

	r.POST(mount+"/agents/me/presence", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		if claims.UserId <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user identity required for /agents/me/presence"})
			return
		}
		var req struct {
			Status        string   `json:"status"`
			DisplayName   string   `json:"displayName"`
			Skills        []string `json:"skills"`
			MaxConcurrent *int     `json:"maxConcurrent"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		status := normalizeAgentStatus(req.Status)
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()

		ag, err := agentRepo.FirstWhere(tctx, "user_id = ?", claims.UserId)
		if err != nil {
			if !pform.IsNotFound(err) {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			maxConc := 5
			if req.MaxConcurrent != nil && *req.MaxConcurrent > 0 {
				maxConc = *req.MaxConcurrent
			}
			newAg := DeskAgent{
				TenantID:      tid,
				UserID:        claims.UserId,
				DisplayName:   firstNonEmpty(req.DisplayName, claims.Username, fmt.Sprintf("Agent-%d", claims.UserId)),
				Status:        status,
				SkillsJSON:    marshalStringSlice(req.Skills),
				MaxConcurrent: maxConc,
				ActiveCount:   0,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			if cErr := agentRepo.Create(tctx, &newAg); cErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
				return
			}
			newAg.Hydrate()
			cfg := cfgProv.Get(c.Request.Context())
			pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
				TenantID: tid,
				Topic:    fmt.Sprintf("desk:tenant:%d", tid),
				Event:    "desk.agent.presence",
				Data:     gin.H{"agentId": newAg.ID, "userId": newAg.UserID, "status": newAg.Status},
			})
			c.JSON(http.StatusOK, gin.H{"agent": newAg})
			return
		}

		updates := map[string]any{
			"status":     status,
			"updated_at": now,
		}
		if strings.TrimSpace(req.DisplayName) != "" {
			updates["display_name"] = strings.TrimSpace(req.DisplayName)
		}
		if req.Skills != nil {
			updates["skills_json"] = marshalStringSlice(req.Skills)
		}
		if req.MaxConcurrent != nil && *req.MaxConcurrent > 0 {
			updates["max_concurrent"] = *req.MaxConcurrent
		}
		if err := agentRepo.Updates(tctx, ag.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updated, _ := agentRepo.Find(tctx, ag.ID)
		if updated != nil {
			updated.Hydrate()
		}
		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.agent.presence",
			Data:     gin.H{"agentId": updated.ID, "userId": updated.UserID, "status": updated.Status},
		})
		c.JSON(http.StatusOK, gin.H{"agent": updated})
	})

	// ── Queues ──────────────────────────────────────────────────────

	r.GET(mount+"/queues", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		items, err := queueRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range items {
			items[i].Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"queues": items})
	})

	r.POST(mount+"/queues", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.write")
		if !ok {
			return
		}
		var req struct {
			QueueKey            string   `json:"queueKey"`
			Name                string   `json:"name"`
			RoutingStrategy     string   `json:"routingStrategy"`
			RequiredSkills      []string `json:"requiredSkills"`
			SLAFirstResponseSec int      `json:"slaFirstResponseSec"`
			SLAFulfillSec       int      `json:"slaFulfillSec"`
			AIAutoDraft         bool     `json:"aiAutoDraft"`
			Enabled             *bool    `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		qKey := normalizeKey(firstNonEmpty(req.QueueKey, req.Name))
		if qKey == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "queueKey or name is required"})
			return
		}
		slaResp := req.SLAFirstResponseSec
		if slaResp <= 0 {
			slaResp = 300
		}
		slaFulfill := req.SLAFulfillSec
		if slaFulfill <= 0 {
			slaFulfill = 3600
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()

		queue := DeskQueue{
			TenantID:            tid,
			QueueKey:            qKey,
			Name:                firstNonEmpty(req.Name, qKey),
			RoutingStrategy:     normalizeRoutingStrategy(req.RoutingStrategy),
			RequiredSkillsJSON:  marshalStringSlice(req.RequiredSkills),
			SLAFirstResponseSec: slaResp,
			SLAFulfillSec:       slaFulfill,
			AIAutoDraft:         req.AIAutoDraft,
			Enabled:             enabled,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if err := queueRepo.Create(tctx, &queue); err != nil {
			if pform.IsUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": "queueKey already exists"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		queue.Hydrate()
		c.JSON(http.StatusCreated, gin.H{"queue": queue})
	})

	r.PATCH(mount+"/queues/:queueKey", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.write")
		if !ok {
			return
		}
		qKey := normalizeKey(c.Param("queueKey"))
		var req struct {
			Name                *string  `json:"name"`
			RoutingStrategy     *string  `json:"routingStrategy"`
			RequiredSkills      []string `json:"requiredSkills"`
			SLAFirstResponseSec *int     `json:"slaFirstResponseSec"`
			SLAFulfillSec       *int     `json:"slaFulfillSec"`
			AIAutoDraft         *bool    `json:"aiAutoDraft"`
			Enabled             *bool    `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		existing, err := queueRepo.FirstWhere(tctx, "queue_key = ?", qKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "queue not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updates := map[string]any{"updated_at": cfgProv.now().UTC()}
		if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
			updates["name"] = strings.TrimSpace(*req.Name)
		}
		if req.RoutingStrategy != nil {
			updates["routing_strategy"] = normalizeRoutingStrategy(*req.RoutingStrategy)
		}
		if req.RequiredSkills != nil {
			updates["required_skills_json"] = marshalStringSlice(req.RequiredSkills)
		}
		if req.SLAFirstResponseSec != nil && *req.SLAFirstResponseSec > 0 {
			updates["sla_first_response_sec"] = *req.SLAFirstResponseSec
		}
		if req.SLAFulfillSec != nil && *req.SLAFulfillSec > 0 {
			updates["sla_fulfill_sec"] = *req.SLAFulfillSec
		}
		if req.AIAutoDraft != nil {
			updates["ai_auto_draft"] = *req.AIAutoDraft
		}
		if req.Enabled != nil {
			updates["enabled"] = *req.Enabled
		}
		if err := queueRepo.Updates(tctx, existing.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updated, _ := queueRepo.Find(tctx, existing.ID)
		if updated != nil {
			updated.Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"queue": updated})
	})

	// ── Omnichannel Inbox (svc-relay inbound + agent workflow) ──────

	r.POST(mount+"/internal/inbound", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.write")
		if !ok {
			return
		}
		var req struct {
			EventType      string `json:"eventType"`
			TenantID       int    `json:"tenantId"`
			ConvNo         string `json:"convNo"`
			ChannelCode    string `json:"channelCode"`
			ChannelKind    string `json:"channelKind"`
			ExternalPeerID string `json:"externalPeerId"`
			PeerName       string `json:"peerName"`
			QueueKey       string `json:"queueKey"`
			Priority       string `json:"priority"`
			Message        struct {
				ID            any           `json:"id"`
				ExternalMsgID string        `json:"externalMsgId"`
				Direction     string        `json:"direction"`
				SenderType    string        `json:"senderType"`
				SenderID      string        `json:"senderId"`
				SenderName    string        `json:"senderName"`
				MsgType       string        `json:"msgType"`
				Text          string        `json:"text"`
				Media         pform.RawJSON `json:"media"`
			} `json:"message"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid inbound payload"})
			return
		}
		convNo := strings.TrimSpace(req.ConvNo)
		if convNo == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "convNo is required"})
			return
		}

		tid := effectiveTenantID(claims)
		if req.TenantID > 0 && ((claims.TokenType == "service" && claims.CallerSvc == "") || claims.IsSuperAdmin()) {
			tid = req.TenantID
		}
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()

		extMsgID := strings.TrimSpace(req.Message.ExternalMsgID)
		if extMsgID == "" && req.Message.ID != nil {
			s := strings.TrimSpace(fmt.Sprintf("%v", req.Message.ID))
			if s != "" && s != "<nil>" && s != "0" {
				extMsgID = s
			}
		}

		// Idempotent deduplication by external_msg_id
		if extMsgID != "" {
			if dup, err := msgRepo.FirstWhere(tctx, "conv_no = ? AND external_msg_id = ?", convNo, extMsgID); err == nil && dup != nil {
				conv, _ := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
				if conv != nil {
					conv.Hydrate()
				}
				c.JSON(http.StatusOK, gin.H{
					"ok":           true,
					"deduplicated": true,
					"conversation": conv,
					"message":      dup,
				})
				return
			}
		}

		qKey := normalizeKey(firstNonEmpty(req.QueueKey, "default"))
		queue, err := lookupQueue(c.Request.Context(), db, tid, qKey)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		var outConv DeskConversation
		var outMsg DeskMessage
		var assignedAgent *DeskAgent

		err = pform.Transaction(tctx, db, func(tx *gorm.DB) error {
			txConv := convRepo.WithTx(tx)
			txMsg := msgRepo.WithTx(tx)

			existing, ferr := txConv.FirstWhere(tctx, "conv_no = ?", convNo)
			if ferr != nil && !pform.IsNotFound(ferr) {
				return ferr
			}

			preview := truncatePreview(firstNonEmpty(req.Message.Text, "["+firstNonEmpty(req.Message.MsgType, "message")+"]"), 140)
			slaSec := 300
			if queue != nil && queue.SLAFirstResponseSec > 0 {
				slaSec = queue.SLAFirstResponseSec
			}
			deadline := now.Add(time.Duration(slaSec) * time.Second)

			if existing == nil {
				ag, rErr := selectAndAssignAgent(c.Request.Context(), tx, tid, queue, now)
				if rErr != nil {
					return rErr
				}
				assignedAgent = ag

				status := "open"
				var agID int64
				if ag != nil {
					status = "assigned"
					agID = ag.ID
				}
				conv := DeskConversation{
					TenantID:        tid,
					ConvNo:          convNo,
					ChannelCode:     strings.TrimSpace(req.ChannelCode),
					ChannelKind:     strings.TrimSpace(req.ChannelKind),
					ExternalPeerID:  strings.TrimSpace(req.ExternalPeerID),
					PeerName:        firstNonEmpty(req.PeerName, req.Message.SenderName, req.ExternalPeerID),
					QueueKey:        qKey,
					AssignedAgentID: agID,
					Status:          status,
					Priority:        normalizePriority(req.Priority),
					TagsJSON:        pform.RawJSON(`[]`),
					SLADeadline:     &deadline,
					UnreadCount:     1,
					LastMsgPreview:  preview,
					LastMsgAt:       &now,
					CreatedAt:       now,
					UpdatedAt:       now,
				}
				if err := txConv.Create(tctx, &conv); err != nil {
					return err
				}
				outConv = conv
			} else {
				updates := map[string]any{
					"unread_count":     gorm.Expr("unread_count + 1"),
					"last_msg_preview": preview,
					"last_msg_at":      now,
					"updated_at":       now,
				}
				if req.PeerName != "" && existing.PeerName == "" {
					updates["peer_name"] = req.PeerName
					existing.PeerName = req.PeerName
				}
				if existing.Status == "resolved" {
					// Reopen resolved conversation and run auto-routing
					ag, rErr := selectAndAssignAgent(c.Request.Context(), tx, tid, queue, now)
					if rErr != nil {
						return rErr
					}
					assignedAgent = ag
					if ag != nil {
						updates["assigned_agent_id"] = ag.ID
						updates["status"] = "assigned"
						existing.AssignedAgentID = ag.ID
						existing.Status = "assigned"
					} else {
						updates["assigned_agent_id"] = int64(0)
						updates["status"] = "open"
						existing.AssignedAgentID = 0
						existing.Status = "open"
					}
					updates["sla_deadline"] = deadline
					existing.SLADeadline = &deadline
				}
				if err := txConv.Updates(tctx, existing.ID, updates); err != nil {
					return err
				}
				existing.UnreadCount++
				existing.LastMsgPreview = preview
				existing.LastMsgAt = &now
				existing.UpdatedAt = now
				outConv = *existing
			}

			msg := DeskMessage{
				TenantID:       tid,
				ConvNo:         convNo,
				Direction:      firstNonEmpty(req.Message.Direction, "inbound"),
				SenderType:     firstNonEmpty(req.Message.SenderType, "customer"),
				SenderID:       firstNonEmpty(req.Message.SenderID, req.ExternalPeerID),
				SenderName:     firstNonEmpty(req.Message.SenderName, req.PeerName, "Customer"),
				MsgType:        firstNonEmpty(req.Message.MsgType, "text"),
				TextContent:    req.Message.Text,
				MediaJSON:      ensureJSONObject(req.Message.Media),
				ExternalMsgID:  extMsgID,
				IsInternalNote: false,
				CreatedAt:      now,
			}
			if err := txMsg.Create(tctx, &msg); err != nil {
				return err
			}
			outMsg = msg
			return nil
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		outConv.Hydrate()
		cfg := cfgProv.Get(c.Request.Context())
		var targetUserID int
		if assignedAgent != nil {
			targetUserID = assignedAgent.UserID
		} else if outConv.AssignedAgentID > 0 {
			if ag, err := agentRepo.Find(tctx, outConv.AssignedAgentID); err == nil && ag != nil {
				targetUserID = ag.UserID
			}
		}
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			UserID:   targetUserID,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.inbound.message",
			Data: gin.H{
				"convNo":          outConv.ConvNo,
				"channelKind":     outConv.ChannelKind,
				"peerName":        outConv.PeerName,
				"assignedAgentId": outConv.AssignedAgentID,
				"status":          outConv.Status,
				"message":         outMsg,
			},
		})

		c.JSON(http.StatusCreated, gin.H{
			"ok":           true,
			"deduplicated": false,
			"conversation": outConv,
			"message":      outMsg,
			"routedAgent":  assignedAgent,
		})
	})

	r.GET(mount+"/conversations", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)

		statusFilter := strings.TrimSpace(c.Query("status"))
		queueFilter := normalizeKey(c.Query("queueKey"))
		assignedFilter := strings.TrimSpace(c.Query("assigned"))

		var meAgentID int64
		if strings.EqualFold(assignedFilter, "me") && claims.UserId > 0 {
			if ag, err := agentRepo.FirstWhere(tctx, "user_id = ?", claims.UserId); err == nil && ag != nil {
				meAgentID = ag.ID
			} else {
				c.JSON(http.StatusOK, gin.H{"conversations": []DeskConversation{}})
				return
			}
		}

		items, err := convRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if statusFilter != "" {
				q = q.Where("status = ?", statusFilter)
			}
			if queueFilter != "" {
				q = q.Where("queue_key = ?", queueFilter)
			}
			switch strings.ToLower(assignedFilter) {
			case "":
			case "unassigned", "pool", "0":
				q = q.Where("assigned_agent_id = 0")
			case "assigned":
				q = q.Where("assigned_agent_id > 0")
			case "me":
				q = q.Where("assigned_agent_id = ?", meAgentID)
			default:
				if aid, aErr := strconv.ParseInt(assignedFilter, 10, 64); aErr == nil && aid > 0 {
					q = q.Where("assigned_agent_id = ?", aid)
				}
			}
			return q.Order("updated_at DESC, id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range items {
			items[i].Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"conversations": items})
	})

	r.GET(mount+"/conversations/:convNo/messages", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		conv.Hydrate()
		msgs, err := msgRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("conv_no = ?", convNo).Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"conversation": conv, "messages": msgs})
	})

	r.POST(mount+"/conversations/:convNo/claim", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		var req struct {
			AgentID int64 `json:"agentId"`
		}
		_ = c.ShouldBindJSON(&req)

		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()
		ag, err := ensureAgentForClaims(c.Request.Context(), db, tid, claims, req.AgentID, now)
		if err != nil {
			if errors.Is(err, errAgentNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		conv, updatedAgent, err := claimConversationAtomic(c.Request.Context(), db, tid, convNo, ag.ID, now)
		if err != nil {
			switch {
			case errors.Is(err, errConversationNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			case errors.Is(err, errAlreadyClaimed):
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}
			return
		}

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.conversation.claimed",
			Data:     gin.H{"convNo": conv.ConvNo, "agentId": updatedAgent.ID, "agentName": updatedAgent.DisplayName},
		})
		c.JSON(http.StatusOK, gin.H{"conversation": conv, "agent": updatedAgent})
	})

	r.POST(mount+"/conversations/:convNo/transfer", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		var req struct {
			TargetAgentID int64  `json:"targetAgentId"`
			Note          string `json:"note"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.TargetAgentID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid targetAgentId is required"})
			return
		}

		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()
		conv, target, noteMsg, err := transferConversationAtomic(
			c.Request.Context(), db, tid, convNo, req.TargetAgentID,
			actorID(claims), actorName(claims), req.Note, now,
		)
		if err != nil {
			switch {
			case errors.Is(err, errConversationNotFound), errors.Is(err, errAgentNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}
			return
		}

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			UserID:   target.UserID,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.conversation.transferred",
			Data:     gin.H{"convNo": conv.ConvNo, "targetAgentId": target.ID, "targetAgentName": target.DisplayName},
		})
		c.JSON(http.StatusOK, gin.H{
			"conversation": conv,
			"targetAgent":  target,
			"noteMessage":  noteMsg,
		})
	})

	r.POST(mount+"/conversations/:convNo/reply", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		var req struct {
			Text           string        `json:"text"`
			MsgType        string        `json:"msgType"`
			Media          pform.RawJSON `json:"media"`
			IsInternalNote bool          `json:"isInternalNote"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reply payload"})
			return
		}
		text := strings.TrimSpace(req.Text)
		media := ensureJSONObject(req.Media)
		if text == "" && string(media) == "{}" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "text or media is required"})
			return
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		now := cfgProv.now().UTC()
		cfg := cfgProv.Get(c.Request.Context())
		oboCtx := requestContextWithOBO(c, claims)

		direction := "outbound"
		msgType := firstNonEmpty(req.MsgType, "text")
		var extMsgID string
		relayDispatched := false

		if req.IsInternalNote {
			direction = "internal"
			if strings.TrimSpace(req.MsgType) == "" {
				msgType = "note"
			}
		} else if pfc != nil {
			relayRes, rErr := dispatchToRelay(oboCtx, pfc, cfg, conv.ConvNo, RelaySendRequest{
				MsgType:    msgType,
				Text:       text,
				Media:      media,
				SenderID:   actorID(claims),
				SenderName: actorName(claims),
			})
			if rErr != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": "svc-relay dispatch failed: " + rErr.Error()})
				return
			}
			relayDispatched = true
			if relayRes != nil {
				extMsgID = relayRes.ExternalMsgID
			}
		}

		msg := DeskMessage{
			TenantID:       tid,
			ConvNo:         conv.ConvNo,
			Direction:      direction,
			SenderType:     "agent",
			SenderID:       actorID(claims),
			SenderName:     actorName(claims),
			MsgType:        msgType,
			TextContent:    text,
			MediaJSON:      media,
			ExternalMsgID:  extMsgID,
			IsInternalNote: req.IsInternalNote,
			CreatedAt:      now,
		}
		if err := msgRepo.Create(tctx, &msg); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		if !req.IsInternalNote {
			updates := map[string]any{
				"unread_count":     0,
				"last_msg_preview": truncatePreview(text, 140),
				"last_msg_at":      now,
				"updated_at":       now,
			}
			if conv.FirstResponseAt == nil {
				updates["first_response_at"] = now
				conv.FirstResponseAt = &now
			}
			if conv.Status == "open" || conv.Status == "assigned" {
				updates["status"] = "in_progress"
				conv.Status = "in_progress"
			}
			_ = convRepo.Updates(tctx, conv.ID, updates)
			conv.UnreadCount = 0
			conv.LastMsgPreview = truncatePreview(text, 140)
			conv.LastMsgAt = &now
			conv.UpdatedAt = now
		}
		conv.Hydrate()

		pushRealtimeBestEffort(oboCtx, pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.message.created",
			Data: gin.H{
				"convNo":         conv.ConvNo,
				"isInternalNote": req.IsInternalNote,
				"message":        msg,
			},
		})

		c.JSON(http.StatusCreated, gin.H{
			"message":         msg,
			"conversation":    conv,
			"relayDispatched": relayDispatched,
		})
	})

	r.POST(mount+"/conversations/:convNo/ai-draft", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		var req struct {
			Prompt       string `json:"prompt"`
			CollectionID int64  `json:"collectionId"`
		}
		_ = c.ShouldBindJSON(&req)

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", convNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		msgs, err := msgRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("conv_no = ?", convNo).Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		var linkedTicket *DeskTicket
		if conv.LinkedTicketNo != "" {
			if tk, terr := ticketRepo.FirstWhere(tctx, "ticket_no = ?", conv.LinkedTicketNo); terr == nil {
				linkedTicket = tk
			}
		}

		cfg := cfgProv.Get(c.Request.Context())
		res := generateAICopilotDraft(requestContextWithOBO(c, claims), pfc, cfg, conv, msgs, linkedTicket, req.Prompt, req.CollectionID)
		c.JSON(http.StatusOK, res)
	})

	r.POST(mount+"/conversations/:convNo/resolve", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		convNo := strings.TrimSpace(c.Param("convNo"))
		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()

		conv, err := resolveConversationAtomic(c.Request.Context(), db, tid, convNo, now)
		if err != nil {
			if errors.Is(err, errConversationNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.conversation.resolved",
			Data:     gin.H{"convNo": conv.ConvNo, "assignedAgentId": conv.AssignedAgentID},
		})
		c.JSON(http.StatusOK, gin.H{"conversation": conv})
	})

	// ── SLA Fulfillment Tickets ─────────────────────────────────────

	r.GET(mount+"/tickets", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		items, err := ticketRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if st := strings.TrimSpace(c.Query("status")); st != "" {
				q = q.Where("status = ?", st)
			}
			if qk := normalizeKey(c.Query("queueKey")); qk != "" {
				q = q.Where("queue_key = ?", qk)
			}
			if ord := strings.TrimSpace(c.Query("orderNo")); ord != "" {
				q = q.Where("order_no = ?", ord)
			}
			if cn := strings.TrimSpace(c.Query("convNo")); cn != "" {
				q = q.Where("conv_no = ?", cn)
			}
			if aid := strings.TrimSpace(c.Query("assignedAgentId")); aid != "" {
				if n, err := strconv.ParseInt(aid, 10, 64); err == nil {
					q = q.Where("assigned_agent_id = ?", n)
				}
			}
			if kw := strings.TrimSpace(c.Query("q")); kw != "" {
				like := "%" + kw + "%"
				q = q.Where("ticket_no LIKE ? OR title LIKE ? OR order_no LIKE ? OR customer_name LIKE ?", like, like, like, like)
			}
			return q.Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"tickets": items})
	})

	r.POST(mount+"/tickets", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.write")
		if !ok {
			return
		}
		var req struct {
			ConvNo          string        `json:"convNo"`
			OrderNo         string        `json:"orderNo"`
			Title           string        `json:"title"`
			Category        string        `json:"category"`
			CustomerName    string        `json:"customerName"`
			CustomerContact string        `json:"customerContact"`
			QueueKey        string        `json:"queueKey"`
			Priority        string        `json:"priority"`
			TotalUnits      int64         `json:"totalUnits"`
			TotalCents      int64         `json:"totalCents"`
			Currency        string        `json:"currency"`
			PayOrderNo      string        `json:"payOrderNo"`
			SLAFulfillSec   int           `json:"slaFulfillSec"`
			Metadata        pform.RawJSON `json:"metadata"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ticket payload"})
			return
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "title is required"})
			return
		}
		totalUnits := req.TotalUnits
		if totalUnits <= 0 {
			totalUnits = 1
		}
		if req.TotalCents < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "totalCents cannot be negative"})
			return
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()
		qKey := normalizeKey(firstNonEmpty(req.QueueKey, "default"))

		slaSec := req.SLAFulfillSec
		if slaSec <= 0 {
			if q, err := lookupQueue(c.Request.Context(), db, tid, qKey); err == nil && q != nil && q.SLAFulfillSec > 0 {
				slaSec = q.SLAFulfillSec
			} else {
				slaSec = 3600
			}
		}
		deadline := now.Add(time.Duration(slaSec) * time.Second)

		rawToken := generateRandomHex(24)
		ticket := DeskTicket{
			TenantID:        tid,
			TicketNo:        generateNo("TKT", now),
			ConvNo:          strings.TrimSpace(req.ConvNo),
			OrderNo:         strings.TrimSpace(req.OrderNo),
			Title:           title,
			Category:        firstNonEmpty(req.Category, "general"),
			CustomerName:    strings.TrimSpace(req.CustomerName),
			CustomerContact: strings.TrimSpace(req.CustomerContact),
			QueueKey:        qKey,
			AssignedAgentID: 0,
			Status:          "open",
			Priority:        normalizePriority(req.Priority),
			TotalUnits:      totalUnits,
			DeliveredUnits:  0,
			TotalCents:      req.TotalCents,
			RefundedCents:   0,
			Currency:        normalizeCurrency(req.Currency),
			PayOrderNo:      strings.TrimSpace(req.PayOrderNo),
			SLADeadline:     &deadline,
			AccessTokenHash: sha256Hex(rawToken),
			MetadataJSON:    ensureJSONObject(req.Metadata),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := ticketRepo.Create(tctx, &ticket); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		if ticket.ConvNo != "" {
			if conv, err := convRepo.FirstWhere(tctx, "conv_no = ?", ticket.ConvNo); err == nil && conv != nil {
				_ = convRepo.Updates(tctx, conv.ID, map[string]any{
					"linked_ticket_no": ticket.TicketNo,
					"updated_at":       now,
				})
			}
		}

		appendTicketEvent(c.Request.Context(), db, tid, ticket.TicketNo, "ticket.created", actorID(claims), actorName(claims), map[string]any{
			"title":      ticket.Title,
			"totalUnits": ticket.TotalUnits,
			"totalCents": ticket.TotalCents,
			"currency":   ticket.Currency,
		}, now)

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.ticket.created",
			Data:     gin.H{"ticketNo": ticket.TicketNo, "title": ticket.Title, "status": ticket.Status},
		})

		c.JSON(http.StatusCreated, gin.H{
			"ticket":           ticket,
			"guestAccessToken": rawToken,
			"trackUrl":         mount + "/public/track/" + rawToken,
		})
	})

	r.GET(mount+"/tickets/:ticketNo", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		tk, err := ticketRepo.FirstWhere(tctx, "ticket_no = ?", ticketNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "ticket not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		proofs, err := proofRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("ticket_no = ?", ticketNo).Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		events, err := eventRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("ticket_no = ?", ticketNo).Order("id ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ticket": tk, "proofs": proofs, "events": events})
	})

	r.POST(mount+"/tickets/:ticketNo/claim", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		var req struct {
			AgentID int64 `json:"agentId"`
			Force   bool  `json:"force"`
		}
		_ = c.ShouldBindJSON(&req)

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()

		ag, err := ensureAgentForClaims(c.Request.Context(), db, tid, claims, req.AgentID, now)
		if err != nil {
			if errors.Is(err, errAgentNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		var outTicket DeskTicket
		err = pform.Transaction(tctx, db, func(tx *gorm.DB) error {
			txTk := ticketRepo.WithTx(tx)
			tk, ferr := txTk.FirstWhere(tctx, "ticket_no = ?", ticketNo)
			if ferr != nil {
				if pform.IsNotFound(ferr) {
					return errTicketNotFound
				}
				return ferr
			}
			if tk.AssignedAgentID == ag.ID {
				outTicket = *tk
				return nil
			}
			allowForce := req.Force && (claims.Role == "admin" || claims.TokenType == "service")
			if tk.AssignedAgentID > 0 && !allowForce {
				return errTicketAlreadyClaimed
			}
			nextStatus := tk.Status
			if nextStatus == "open" {
				nextStatus = "claimed"
			}
			q := tx.WithContext(tctx).Model(&DeskTicket{}).Where("id = ? AND tenant_id = ?", tk.ID, tid)
			if !allowForce {
				q = q.Where("assigned_agent_id = 0")
			}
			res := q.Updates(map[string]any{
				"assigned_agent_id": ag.ID,
				"status":            nextStatus,
				"updated_at":        now,
			})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return errTicketAlreadyClaimed
			}
			tk.AssignedAgentID = ag.ID
			tk.Status = nextStatus
			tk.UpdatedAt = now
			outTicket = *tk
			return nil
		})
		if err != nil {
			switch {
			case errors.Is(err, errTicketNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			case errors.Is(err, errTicketAlreadyClaimed):
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}
			return
		}

		appendTicketEvent(c.Request.Context(), db, tid, outTicket.TicketNo, "ticket.claimed", actorID(claims), actorName(claims), map[string]any{
			"agentId":   ag.ID,
			"agentName": ag.DisplayName,
		}, now)

		c.JSON(http.StatusOK, gin.H{"ticket": outTicket, "agent": ag})
	})

	r.POST(mount+"/tickets/:ticketNo/progress", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		var req struct {
			DeliveredUnits int64  `json:"deliveredUnits"`
			Note           string `json:"note"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid progress payload"})
			return
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		tk, err := ticketRepo.FirstWhere(tctx, "ticket_no = ?", ticketNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "ticket not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if tk.Status == "closed" || tk.Status == "refunded" || tk.Status == "cancelled" {
			c.JSON(http.StatusConflict, gin.H{"error": "cannot update progress on terminal ticket status: " + tk.Status})
			return
		}
		if req.DeliveredUnits < 0 || req.DeliveredUnits > tk.TotalUnits {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("deliveredUnits must be between 0 and %d", tk.TotalUnits)})
			return
		}

		now := cfgProv.now().UTC()
		nextStatus := tk.Status
		if nextStatus == "open" || nextStatus == "claimed" {
			nextStatus = "in_progress"
		}
		if err := ticketRepo.Updates(tctx, tk.ID, map[string]any{
			"delivered_units": req.DeliveredUnits,
			"status":          nextStatus,
			"updated_at":      now,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		tk.DeliveredUnits = req.DeliveredUnits
		tk.Status = nextStatus
		tk.UpdatedAt = now

		appendTicketEvent(c.Request.Context(), db, tid, tk.TicketNo, "ticket.progress", actorID(claims), actorName(claims), map[string]any{
			"deliveredUnits": tk.DeliveredUnits,
			"totalUnits":     tk.TotalUnits,
			"note":           strings.TrimSpace(req.Note),
		}, now)

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(requestContextWithOBO(c, claims), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.ticket.progress",
			Data:     gin.H{"ticketNo": tk.TicketNo, "deliveredUnits": tk.DeliveredUnits, "totalUnits": tk.TotalUnits, "status": tk.Status},
		})
		c.JSON(http.StatusOK, gin.H{"ticket": tk})
	})

	r.POST(mount+"/tickets/:ticketNo/proofs", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		var req struct {
			FileID   int64  `json:"fileId"`
			FileURL  string `json:"fileUrl"`
			Caption  string `json:"caption"`
			Verified bool   `json:"verified"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proof payload"})
			return
		}
		fileURL := strings.TrimSpace(req.FileURL)
		if req.FileID <= 0 && fileURL == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "fileId (svc-file) or fileUrl is required"})
			return
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		tk, err := ticketRepo.FirstWhere(tctx, "ticket_no = ?", ticketNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "ticket not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		now := cfgProv.now().UTC()
		proof := DeskProof{
			TenantID:   tid,
			TicketNo:   tk.TicketNo,
			FileID:     req.FileID,
			FileURL:    fileURL,
			Caption:    strings.TrimSpace(req.Caption),
			UploadedBy: actorName(claims),
			Verified:   req.Verified,
			CreatedAt:  now,
		}
		if err := proofRepo.Create(tctx, &proof); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		appendTicketEvent(c.Request.Context(), db, tid, tk.TicketNo, "ticket.proof_attached", actorID(claims), actorName(claims), map[string]any{
			"proofId": proof.ID,
			"fileId":  proof.FileID,
			"fileUrl": proof.FileURL,
			"caption": proof.Caption,
		}, now)

		c.JSON(http.StatusCreated, gin.H{"proof": proof})
	})

	r.POST(mount+"/tickets/:ticketNo/deliver", func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.agent")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		var req struct {
			Note string `json:"note"`
		}
		_ = c.ShouldBindJSON(&req)

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		tk, err := ticketRepo.FirstWhere(tctx, "ticket_no = ?", ticketNo)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "ticket not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if tk.Status == "closed" || tk.Status == "refunded" || tk.Status == "cancelled" {
			c.JSON(http.StatusConflict, gin.H{"error": "cannot deliver ticket in status: " + tk.Status})
			return
		}

		cfg := cfgProv.Get(c.Request.Context())
		if cfg.RequireProofOnDeliver {
			pq, qErr := proofRepo.Query(tctx)
			if qErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": qErr.Error()})
				return
			}
			var proofCount int64
			if cErr := pq.Where("ticket_no = ?", tk.TicketNo).Count(&proofCount).Error; cErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
				return
			}
			if proofCount == 0 {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "at least one fulfillment proof (svc-file fileId or fileUrl) is required before delivering",
					"code":  "PROOF_REQUIRED",
				})
				return
			}
		}

		now := cfgProv.now().UTC()
		if err := ticketRepo.Updates(tctx, tk.ID, map[string]any{
			"status":          "delivered",
			"delivered_units": tk.TotalUnits,
			"delivered_at":    now,
			"updated_at":      now,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		tk.Status = "delivered"
		tk.DeliveredUnits = tk.TotalUnits
		tk.DeliveredAt = &now
		tk.UpdatedAt = now

		appendTicketEvent(c.Request.Context(), db, tid, tk.TicketNo, "ticket.delivered", actorID(claims), actorName(claims), map[string]any{
			"deliveredUnits": tk.DeliveredUnits,
			"totalUnits":     tk.TotalUnits,
			"note":           strings.TrimSpace(req.Note),
		}, now)

		oboCtx := requestContextWithOBO(c, claims)
		recordAuditBestEffort(oboCtx, pfc, claims, "desk.ticket.deliver", tk.TicketNo,
			fmt.Sprintf("delivered %d/%d units", tk.DeliveredUnits, tk.TotalUnits))
		pushRealtimeBestEffort(oboCtx, pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.ticket.delivered",
			Data:     gin.H{"ticketNo": tk.TicketNo, "status": tk.Status, "deliveredAt": tk.DeliveredAt},
		})

		c.JSON(http.StatusOK, gin.H{"ticket": tk})
	})

	r.POST(mount+"/tickets/:ticketNo/refund", func(c *gin.Context) {
		claims, ok := requireDeskAdmin(c, "desk.refund")
		if !ok {
			return
		}
		ticketNo := strings.TrimSpace(c.Param("ticketNo"))
		var req struct {
			RefundCents *int64 `json:"refundCents"`
			Reason      string `json:"reason"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid refund payload"})
			return
		}
		reason := firstNonEmpty(req.Reason, "Fulfillment proportional refund")

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		cfg := cfgProv.Get(c.Request.Context())
		oboCtx := requestContextWithOBO(c, claims)

		var (
			errRefundConflict  = errors.New("ticket refund is already in progress or completed")
			errRefundBadAmount = errors.New("invalid refund amount")
			errRefundUpstream  = errors.New("upstream pay refund failed")
			tk                 *DeskTicket
			refundCents        int64
			proportional       bool
			mchRefundNo        string
			payRes             *PayRefundResult
			doneAt             time.Time
		)

		txErr := pform.Transaction(tctx, db, func(tx *gorm.DB) error {
			var locked DeskTicket
			ferr := pform.LockForUpdate(tx.WithContext(tctx)).
				Where("tenant_id = ? AND ticket_no = ?", tid, ticketNo).
				First(&locked).Error
			if ferr != nil {
				if pform.IsNotFound(ferr) || errors.Is(ferr, gorm.ErrRecordNotFound) {
					return errTicketNotFound
				}
				return ferr
			}
			if locked.Status == "refunding" || (locked.Status == "refunded" && (req.RefundCents == nil || locked.RefundedCents >= locked.TotalCents)) {
				return errRefundConflict
			}

			rc, prop, calcErr := computeProportionalRefund(
				locked.TotalCents, locked.RefundedCents, locked.TotalUnits, locked.DeliveredUnits, req.RefundCents,
			)
			if calcErr != nil {
				return fmt.Errorf("%w: %s", errRefundBadAmount, calcErr.Error())
			}
			if locked.RefundedCents+rc > locked.TotalCents {
				return fmt.Errorf("%w: refund exceeds order amount", errRefundBadAmount)
			}

			targetTotalRefunded := locked.RefundedCents + rc
			mchRefundNo = fmt.Sprintf("desk-%s-%d", locked.TicketNo, targetTotalRefunded)

			pr, payErr := callPayRefund(oboCtx, pfc, cfg, PayRefundRequest{
				OrderNo:     firstNonEmpty(locked.PayOrderNo, locked.OrderNo, locked.TicketNo),
				MchOrderNo:  locked.OrderNo,
				MchRefundNo: mchRefundNo,
				Amount:      rc,
				Reason:      reason,
			})
			if payErr != nil {
				refundCents = rc
				return fmt.Errorf("%w: %s", errRefundUpstream, payErr.Error())
			}

			doneAt = cfgProv.now().UTC()
			if uErr := tx.WithContext(tctx).Model(&DeskTicket{}).
				Where("id = ? AND tenant_id = ?", locked.ID, tid).
				Updates(map[string]any{
					"status":         "refunded",
					"refunded_cents": targetTotalRefunded,
					"updated_at":     doneAt,
				}).Error; uErr != nil {
				return uErr
			}
			locked.Status = "refunded"
			locked.RefundedCents = targetTotalRefunded
			locked.UpdatedAt = doneAt
			tk = &locked
			refundCents = rc
			proportional = prop
			payRes = pr
			return nil
		})
		if txErr != nil {
			switch {
			case errors.Is(txErr, errTicketNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "ticket not found"})
			case errors.Is(txErr, errRefundConflict):
				c.JSON(http.StatusConflict, gin.H{"error": errRefundConflict.Error()})
			case errors.Is(txErr, errRefundBadAmount):
				c.JSON(http.StatusBadRequest, gin.H{"error": strings.TrimPrefix(txErr.Error(), errRefundBadAmount.Error()+": ")})
			case errors.Is(txErr, errRefundUpstream):
				errMsg := strings.TrimPrefix(txErr.Error(), errRefundUpstream.Error()+": ")
				appendTicketEvent(c.Request.Context(), db, tid, ticketNo, "ticket.refund_failed", actorID(claims), actorName(claims), map[string]any{
					"refundCents": refundCents,
					"reason":      reason,
					"error":       errMsg,
				}, cfgProv.now().UTC())
				c.JSON(http.StatusBadGateway, gin.H{"error": "svc-pay refund failed: " + errMsg})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": txErr.Error()})
			}
			return
		}

		evDetail := map[string]any{
			"refundCents":    refundCents,
			"proportional":   proportional,
			"deliveredUnits": tk.DeliveredUnits,
			"totalUnits":     tk.TotalUnits,
			"mchRefundNo":    mchRefundNo,
			"reason":         reason,
		}
		if payRes != nil && payRes.RefundNo != "" {
			evDetail["payRefundNo"] = payRes.RefundNo
		}
		appendTicketEvent(c.Request.Context(), db, tid, tk.TicketNo, "ticket.refunded", actorID(claims), actorName(claims), evDetail, doneAt)

		auditDetail, _ := json.Marshal(evDetail)
		recordAuditBestEffort(oboCtx, pfc, claims, "desk.ticket.refund", tk.TicketNo, string(auditDetail))
		pushRealtimeBestEffort(oboCtx, pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tid,
			Topic:    fmt.Sprintf("desk:tenant:%d", tid),
			Event:    "desk.ticket.refunded",
			Data:     gin.H{"ticketNo": tk.TicketNo, "refundCents": refundCents, "status": tk.Status},
		})

		c.JSON(http.StatusOK, gin.H{
			"ticket":       tk,
			"refundCents":  refundCents,
			"proportional": proportional,
			"payRefund":    payRes,
		})
	})

	// ── Public Guest Capability Token Tracking (NO JWT Required) ────

	r.GET(mount+"/public/track/:token", func(c *gin.Context) {
		rawTok := strings.TrimSpace(c.Param("token"))
		if len(rawTok) < 16 {
			c.JSON(http.StatusNotFound, gin.H{"error": "tracking token not found"})
			return
		}
		var tk DeskTicket
		if err := db.WithContext(c.Request.Context()).Where("access_token_hash = ?", sha256Hex(rawTok)).First(&tk).Error; err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "tracking token not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tk.TenantID)
		proofs, _ := proofRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("ticket_no = ?", tk.TicketNo).Order("id ASC")
		})
		events, _ := eventRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("ticket_no = ?", tk.TicketNo).Order("id ASC")
		})

		pubProofs := make([]PublicProofView, 0, len(proofs))
		for _, p := range proofs {
			pubProofs = append(pubProofs, PublicProofView{
				ID:        p.ID,
				FileID:    p.FileID,
				FileURL:   p.FileURL,
				Caption:   p.Caption,
				Verified:  p.Verified,
				CreatedAt: p.CreatedAt,
			})
		}
		pubEvents := make([]PublicEventView, 0, len(events))
		for _, ev := range events {
			pubEvents = append(pubEvents, PublicEventView{
				EventType: ev.EventType,
				Detail:    ev.DetailJSON,
				CreatedAt: ev.CreatedAt,
			})
		}

		c.JSON(http.StatusOK, gin.H{
			"ticket": toPublicTicketView(&tk),
			"proofs": pubProofs,
			"events": pubEvents,
		})
	})

	r.POST(mount+"/public/track/:token/confirm", func(c *gin.Context) {
		rawTok := strings.TrimSpace(c.Param("token"))
		if len(rawTok) < 16 {
			c.JSON(http.StatusNotFound, gin.H{"error": "tracking token not found"})
			return
		}
		var tk DeskTicket
		if err := db.WithContext(c.Request.Context()).Where("access_token_hash = ?", sha256Hex(rawTok)).First(&tk).Error; err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "tracking token not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if tk.Status == "closed" {
			c.JSON(http.StatusOK, gin.H{"ok": true, "ticket": toPublicTicketView(&tk)})
			return
		}
		if tk.Status != "delivered" {
			c.JSON(http.StatusConflict, gin.H{"error": "ticket must be in delivered status before customer confirmation"})
			return
		}

		var req struct {
			Note string `json:"note"`
		}
		_ = c.ShouldBindJSON(&req)

		now := cfgProv.now().UTC()
		tctx := pform.WithTenantID(c.Request.Context(), tk.TenantID)
		if err := ticketRepo.Updates(tctx, tk.ID, map[string]any{
			"status":     "closed",
			"closed_at":  now,
			"updated_at": now,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		tk.Status = "closed"
		tk.ClosedAt = &now
		tk.UpdatedAt = now

		appendTicketEvent(c.Request.Context(), db, tk.TenantID, tk.TicketNo, "ticket.customer_confirmed", "guest", firstNonEmpty(tk.CustomerName, "Customer"), map[string]any{
			"note": strings.TrimSpace(req.Note),
		}, now)

		cfg := cfgProv.Get(c.Request.Context())
		pushRealtimeBestEffort(c.Request.Context(), pfc, cfg, pfclient.RealtimePushRequest{
			TenantID: tk.TenantID,
			Topic:    fmt.Sprintf("desk:tenant:%d", tk.TenantID),
			Event:    "desk.ticket.confirmed",
			Data:     gin.H{"ticketNo": tk.TicketNo, "status": tk.Status, "closedAt": tk.ClosedAt},
		})

		c.JSON(http.StatusOK, gin.H{"ok": true, "ticket": toPublicTicketView(&tk)})
	})

	// ── Inertia Vue 3 + pf-ui Admin Console ─────────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireDeskStaff(c, agentRepo, "desk.read")
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": gin.H{
				"userId":   claims.UserId,
				"username": claims.Username,
				"role":     claims.Role,
				"tenantId": tid,
			},
			"myAgent": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if claims.UserId <= 0 {
					return nil, nil
				}
				ag, err := agentRepo.FirstWhere(tctx, "user_id = ?", claims.UserId)
				if err != nil {
					if pform.IsNotFound(err) {
						return nil, nil
					}
					return nil, err
				}
				ag.Hydrate()
				return ag, nil
			}),
			"agents": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				list, err := agentRepo.All(tctx, func(q *gorm.DB) *gorm.DB { return q.Order("id ASC") })
				if err != nil {
					return nil, err
				}
				for i := range list {
					list[i].Hydrate()
				}
				return list, nil
			}),
			"queues": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				list, err := queueRepo.All(tctx, func(q *gorm.DB) *gorm.DB { return q.Order("id ASC") })
				if err != nil {
					return nil, err
				}
				for i := range list {
					list[i].Hydrate()
				}
				return list, nil
			}),
			"conversations": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				list, err := convRepo.All(tctx, func(q *gorm.DB) *gorm.DB { return q.Order("updated_at DESC, id DESC").Limit(60) })
				if err != nil {
					return nil, err
				}
				for i := range list {
					list[i].Hydrate()
				}
				return list, nil
			}),
			"tickets": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return ticketRepo.All(tctx, func(q *gorm.DB) *gorm.DB { return q.Order("id DESC").Limit(60) })
			}),
			"runtimeConfig": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return cfgProv.Get(ctx.Request.Context()), nil
			}),
		})
	})

	return r
}
