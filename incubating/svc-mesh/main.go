// svc-mesh — 零 Sidecar 企业级智能体网格与治理中心插件（MCP Server + Google A2A + 四层安全护栏）。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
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
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/mesh"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("MESH_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initMeshDB(db); err != nil {
		log.Fatalf("init mesh db: %v", err)
	}

	pfc := pfclient.FromEnv()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc)}
	go func() {
		log.Println("svc-mesh listening on :8080")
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

func initMeshDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return seedDefaultAgents(db)
}

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func extractRawUserToken(c *gin.Context, claims *pfauth.Claims) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return strings.TrimSpace(strings.TrimPrefix(obo, "Bearer "))
	}
	if claims != nil && claims.TokenType != "service" {
		if authz := strings.TrimSpace(c.GetHeader("Authorization")); authz != "" {
			return strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		}
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			return strings.TrimSpace(ck)
		}
	}
	return ""
}

func actorLabel(claims *pfauth.Claims) string {
	if claims == nil {
		return "anonymous"
	}
	if strings.TrimSpace(claims.Username) != "" {
		return claims.Username
	}
	if strings.TrimSpace(claims.Svc) != "" {
		return "svc:" + claims.Svc
	}
	return "user:" + strconv.Itoa(claims.UserId)
}

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

func canOverrideTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	return claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.CallerSvc == "")
}

func resolveTenantID(c *gin.Context, claims *pfauth.Claims, bodyTenantID int) int {
	if canOverrideTenant(claims) {
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, err := strconv.Atoi(q); err == nil && v > 0 {
				return v
			}
		}
		if bodyTenantID > 0 {
			return bodyTenantID
		}
	}
	return effectiveTenantID(claims)
}

func requestContextWithTrace(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	return ctx
}

func resolvePublicBaseURL(c *gin.Context) string {
	scheme := "http"
	if proto := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); proto != "" {
		scheme = proto
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if host == "" {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" {
		return "http://localhost:18000"
	}
	return scheme + "://" + host
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func listHydratedApprovals(db *gorm.DB, tenantID int, crossTenantAll bool, statusFilter string) ([]MeshApproval, error) {
	var rows []MeshApproval
	q := db.Order("CASE WHEN status = 'pending' THEN 0 ELSE 1 END, id DESC").Limit(100)
	if !crossTenantAll {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if st := strings.TrimSpace(statusFilter); st != "" {
		q = q.Where("status = ?", st)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Hydrate()
	}
	return rows, nil
}

func listHydratedRuns(db *gorm.DB, tenantID int, crossTenantAll bool) ([]MeshRun, error) {
	var rows []MeshRun
	q := db.Order("created_at DESC").Limit(80)
	if !crossTenantAll {
		q = q.Where("tenant_id = ?", tenantID)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Hydrate()
	}
	return rows, nil
}

func newRouter(db *gorm.DB, pfc *pfclient.Client) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "企业级智能体网格与治理中心 · svc-mesh",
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

	// 契约三件套认证探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-mesh",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": effectiveTenantID(claims),
			"svc":      claims.Svc,
		})
	})

	// ── 1. Google A2A Public & Agent-Specific Discovery Cards ───────
	r.GET(mount+"/public/agent-card", func(c *gin.Context) {
		sup, err := loadAgentByID(db, 0, "supervisor")
		if err != nil {
			sup = &MeshAgent{
				ID:            "supervisor",
				Name:          "平台总控路由智能体",
				Description:   "PlatFarm Agent Mesh A2A 总控网关",
				AllowedScopes: "*",
				MaxHops:       5,
				MaxCredits:    1000,
				Enabled:       true,
			}
		}
		allAgents, _ := listAgentsForTenant(db, 0, true)
		c.JSON(http.StatusOK, buildAgentCard(resolvePublicBaseURL(c), *sup, allAgents))
	})

	r.GET(mount+"/agents/:id/card", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		agentID := strings.TrimSpace(c.Param("id"))
		var row MeshAgent
		if err := db.Where("id = ? AND tenant_id IN ?", agentID, []int{0, tenantID}).
			Order("tenant_id DESC").First(&row).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
			return
		}
		allAgents, _ := listAgentsForTenant(db, tenantID, true)
		c.JSON(http.StatusOK, buildAgentCard(resolvePublicBaseURL(c), row, allAgents))
	})

	// ── 2. MCP JSON-RPC 2.0 Streamable HTTP Gateway ─────────────────
	r.POST(mount+"/mcp", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		handleMCPRPC(c, db, pfc, claims)
	})

	// ── 3. Google A2A Task Dispatch & In-Mesh Handoff ───────────────
	r.POST(mount+"/a2a/tasks", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			AgentID    string            `json:"agentId"`
			Task       string            `json:"task"`
			ToolCall   *ExplicitToolCall `json:"toolCall,omitempty"`
			Context    map[string]any    `json:"context,omitempty"`
			MaxHops    int               `json:"maxHops,omitempty"`
			MaxCredits int64             `json:"maxCredits,omitempty"`
			TenantID   int               `json:"tenantId,omitempty"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid a2a task payload"})
			return
		}
		if strings.TrimSpace(in.Task) == "" && (in.ToolCall == nil || strings.TrimSpace(in.ToolCall.Name) == "") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "task or toolCall is required"})
			return
		}

		tenantID := resolveTenantID(c, claims, in.TenantID)
		out, err := executeMeshTask(requestContextWithTrace(c), db, pfc, ExecuteTaskInput{
			TenantID:      tenantID,
			UserID:        claims.UserId,
			RequesterRole: claims.Role,
			Actor:         actorLabel(claims),
			RawUserToken:  extractRawUserToken(c, claims),
			AgentID:       in.AgentID,
			Task:          in.Task,
			ExplicitTool:  in.ToolCall,
			Context:       in.Context,
			IncomingHop:   parseMeshHop(c.GetHeader(pfclient.HeaderMeshHop)),
			IncomingChain: parseMeshChain(c.GetHeader(HeaderMeshChain)),
			ReqMaxHops:    in.MaxHops,
			ReqMaxCredits: in.MaxCredits,
			TraceID:       c.GetHeader(pfclient.HeaderMeshTrace),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(out.HTTPStatus, out)
	})

	// ── 4. Governed Direct Tool Call API (pfclient.MeshCallTool) ────
	r.POST(mount+"/tools/call", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			Name       string         `json:"name"`
			Arguments  map[string]any `json:"arguments"`
			AgentID    string         `json:"agentId"`
			MaxHops    int            `json:"maxHops"`
			MaxCredits int64          `json:"maxCredits"`
			TenantID   int            `json:"tenantId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "tool name is required"})
			return
		}
		agentID := strings.TrimSpace(in.AgentID)
		if agentID == "" {
			agentID = strings.TrimSpace(c.GetHeader(HeaderMeshAgent))
		}
		if agentID == "" {
			agentID = "supervisor"
		}
		tenantID := resolveTenantID(c, claims, in.TenantID)
		out, err := executeMeshTask(requestContextWithTrace(c), db, pfc, ExecuteTaskInput{
			TenantID:      tenantID,
			UserID:        claims.UserId,
			RequesterRole: claims.Role,
			Actor:         actorLabel(claims),
			RawUserToken:  extractRawUserToken(c, claims),
			AgentID:       agentID,
			Task:          "tool:" + in.Name,
			ExplicitTool:  &ExplicitToolCall{Name: in.Name, Arguments: in.Arguments},
			IncomingHop:   parseMeshHop(c.GetHeader(pfclient.HeaderMeshHop)),
			IncomingChain: parseMeshChain(c.GetHeader(HeaderMeshChain)),
			ReqMaxHops:    in.MaxHops,
			ReqMaxCredits: in.MaxCredits,
			TraceID:       c.GetHeader(pfclient.HeaderMeshTrace),
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(out.HTTPStatus, out)
	})

	// ── 5. Registry, Runs & HITL Approvals Query APIs ───────────────
	r.GET(mount+"/agents", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		onlyEnabled := claims.Role != "admin"
		rows, lErr := listAgentsForTenant(db, tenantID, onlyEnabled)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"agents": rows})
	})

	r.GET(mount+"/tools", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		tools, lErr := loadMergedTools(db, tenantID)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"tools": tools})
	})

	r.GET(mount+"/approvals", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		crossTenantAll := canOverrideTenant(claims) && strings.TrimSpace(c.Query("tenantId")) == ""
		rows, lErr := listHydratedApprovals(db, tenantID, crossTenantAll, c.Query("status"))
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"approvals": rows})
	})

	r.POST(mount+"/approvals/:id/decide", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		approvalID, pErr := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if pErr != nil || approvalID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid approval id"})
			return
		}
		var in struct {
			Decision string `json:"decision"`
			Note     string `json:"note"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid decision payload"})
			return
		}

		approval, run, dErr := decideApproval(
			requestContextWithTrace(c),
			db,
			pfc,
			approvalID,
			claims,
			actorLabel(claims),
			extractRawUserToken(c, claims),
			in.Decision,
			in.Note,
		)
		if dErr != nil {
			switch {
			case errors.Is(dErr, errApprovalNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": dErr.Error()})
			case errors.Is(dErr, errApprovalForbidden):
				c.JSON(http.StatusForbidden, gin.H{"error": dErr.Error()})
			case errors.Is(dErr, errApprovalProcessed):
				c.JSON(http.StatusConflict, gin.H{"error": dErr.Error()})
			default:
				c.JSON(http.StatusBadRequest, gin.H{"error": dErr.Error()})
			}
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":        true,
			"status":    approval.Status,
			"runStatus": run.Status,
			"approval":  approval,
			"run":       run,
			"result":    approval.Result,
		})
	})

	r.GET(mount+"/runs", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		crossTenantAll := canOverrideTenant(claims) && strings.TrimSpace(c.Query("tenantId")) == ""
		rows, lErr := listHydratedRuns(db, tenantID, crossTenantAll)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"runs": rows})
	})

	// ── 6. Admin CRUD for Specialist Agents & Custom MCP Tools ──────
	adminAPI := r.Group(mount + "/admin")
	{
		adminAPI.PUT("/agents/:id", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			agentID := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if !slugIdentRE.MatchString(agentID) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid agent id (2-64 chars a-z0-9._-)"})
				return
			}
			var in struct {
				TenantID      int    `json:"tenantId"`
				Name          string `json:"name"`
				Description   string `json:"description"`
				Engine        string `json:"engine"`
				Model         string `json:"model"`
				EndpointURL   string `json:"endpointUrl"`
				SystemPrompt  string `json:"systemPrompt"`
				AllowedScopes string `json:"allowedScopes"`
				SkillsTags    string `json:"skillsTags"`
				MaxHops       int    `json:"maxHops"`
				MaxCredits    int64  `json:"maxCredits"`
				Enabled       *bool  `json:"enabled"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			name := strings.TrimSpace(in.Name)
			if name == "" {
				name = agentID
			}
			engine := strings.ToLower(strings.TrimSpace(in.Engine))
			if engine == "" {
				engine = "llm"
			}
			if engine != "llm" && engine != "cli" && engine != "external-a2a" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "engine must be llm, cli, or external-a2a"})
				return
			}
			model := strings.TrimSpace(in.Model)
			if model == "" {
				model = "auto"
			}
			scopes := strings.TrimSpace(in.AllowedScopes)
			if scopes == "" {
				scopes = "svc-rag:rag.read"
			}
			maxHops := in.MaxHops
			if maxHops <= 0 {
				maxHops = 5
			}
			maxCredits := in.MaxCredits
			if maxCredits <= 0 {
				maxCredits = 500
			}
			enabled := true
			if in.Enabled != nil {
				enabled = *in.Enabled
			}
			if ep := strings.TrimSpace(in.EndpointURL); ep != "" {
				if err := validateCustomToolTarget(ep); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid endpointUrl: " + err.Error()})
					return
				}
			}

			rowTenantID := effectiveTenantID(claims)
			if canOverrideTenant(claims) {
				rowTenantID = in.TenantID
				if q := strings.TrimSpace(c.Query("tenantId")); q != "" && rowTenantID == 0 {
					if v, qErr := strconv.Atoi(q); qErr == nil && v >= 0 {
						rowTenantID = v
					}
				}
			} else if in.TenantID > 0 && in.TenantID != rowTenantID {
				c.JSON(http.StatusForbidden, gin.H{"error": "cannot modify another tenant's agent"})
				return
			}

			row := MeshAgent{
				ID:            agentID,
				TenantID:      rowTenantID,
				Name:          name,
				Description:   strings.TrimSpace(in.Description),
				Engine:        engine,
				Model:         model,
				EndpointURL:   strings.TrimSpace(in.EndpointURL),
				SystemPrompt:  strings.TrimSpace(in.SystemPrompt),
				AllowedScopes: scopes,
				SkillsTags:    strings.TrimSpace(in.SkillsTags),
				MaxHops:       maxHops,
				MaxCredits:    maxCredits,
				Enabled:       enabled,
				UpdatedAt:     time.Now().UTC(),
			}
			if err := db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "id"}},
				UpdateAll: true,
			}).Create(&row).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			if pfc != nil {
				_ = pfc.AuditRecord(requestContextWithTrace(c), pfclient.AuditEvent{
					TenantID: rowTenantID,
					Service:  "svc-mesh",
					Actor:    actorLabel(claims),
					Action:   "mesh.agent.upsert",
					Target:   agentID,
					Detail:   scopes,
				})
			}
			c.JSON(http.StatusOK, gin.H{"agent": row})
		})

		adminAPI.DELETE("/agents/:id", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			agentID := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if canOverrideTenant(claims) {
				delTID := 0
				if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
					if v, qErr := strconv.Atoi(q); qErr == nil && v >= 0 {
						delTID = v
					}
				}
				if delTID == 0 && agentID == "supervisor" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "平台总控路由智能体 supervisor 不可删除，如需调整请直接编辑策略"})
					return
				}
				if err := db.Where("tenant_id = ? AND id = ?", delTID, agentID).Delete(&MeshAgent{}).Error; err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
					return
				}
				c.JSON(http.StatusOK, gin.H{"ok": true})
				return
			}

			ownTID := effectiveTenantID(claims)
			res := db.Where("tenant_id = ? AND id = ?", ownTID, agentID).Delete(&MeshAgent{})
			if res.Error != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": res.Error.Error()})
				return
			}
			if res.RowsAffected == 0 {
				var globalCount int64
				_ = db.Model(&MeshAgent{}).Where("tenant_id = 0 AND id = ?", agentID).Count(&globalCount).Error
				if globalCount > 0 {
					c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot delete global built-in agent"})
					return
				}
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})

		adminAPI.PUT("/tools/:name", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			toolName := strings.TrimSpace(c.Param("name"))
			if !slugIdentRE.MatchString(strings.ToLower(toolName)) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tool name (2-64 chars a-z0-9._-)"})
				return
			}
			var in struct {
				TenantID         int            `json:"tenantId"`
				Service          string         `json:"service"`
				Description      string         `json:"description"`
				Method           string         `json:"method"`
				Path             string         `json:"path"`
				Scope            string         `json:"scope"`
				ApprovalRequired bool           `json:"approvalRequired"`
				InputSchemaJSON  string         `json:"inputSchemaJson"`
				InputSchema      map[string]any `json:"inputSchema"`
				Enabled          *bool          `json:"enabled"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			targetPath := strings.TrimSpace(in.Path)
			if err := validateCustomToolTarget(targetPath); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tool path: " + err.Error()})
				return
			}
			method := strings.ToUpper(strings.TrimSpace(in.Method))
			if method == "" {
				method = http.MethodPost
			}
			svc := strings.TrimSpace(in.Service)
			if svc == "" {
				svc = "custom"
			}
			schemaStr := strings.TrimSpace(in.InputSchemaJSON)
			if schemaStr == "" && in.InputSchema != nil {
				b, _ := json.Marshal(in.InputSchema)
				schemaStr = string(b)
			}
			if schemaStr == "" {
				schemaStr = `{"type":"object","properties":{}}`
			}
			var checkMap map[string]any
			if err := json.Unmarshal([]byte(schemaStr), &checkMap); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "inputSchemaJson 必须是合法的 JSON 对象"})
				return
			}
			enabled := true
			if in.Enabled != nil {
				enabled = *in.Enabled
			}

			rowTenantID := effectiveTenantID(claims)
			if canOverrideTenant(claims) {
				rowTenantID = in.TenantID
				if q := strings.TrimSpace(c.Query("tenantId")); q != "" && rowTenantID == 0 {
					if v, qErr := strconv.Atoi(q); qErr == nil && v >= 0 {
						rowTenantID = v
					}
				}
			} else if in.TenantID > 0 && in.TenantID != rowTenantID {
				c.JSON(http.StatusForbidden, gin.H{"error": "cannot modify another tenant's custom tool"})
				return
			}

			row := MeshCustomTool{
				Name:             toolName,
				TenantID:         rowTenantID,
				Service:          svc,
				Description:      strings.TrimSpace(in.Description),
				Method:           method,
				Path:             targetPath,
				Scope:            strings.TrimSpace(in.Scope),
				ApprovalRequired: in.ApprovalRequired,
				InputSchemaJSON:  schemaStr,
				Enabled:          enabled,
				CreatedAt:        time.Now().UTC(),
			}
			if err := db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "name"}},
				UpdateAll: true,
			}).Create(&row).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			if pfc != nil {
				_ = pfc.AuditRecord(requestContextWithTrace(c), pfclient.AuditEvent{
					TenantID: rowTenantID,
					Service:  "svc-mesh",
					Actor:    actorLabel(claims),
					Action:   "mesh.tool.upsert",
					Target:   toolName,
					Detail:   method + " " + targetPath,
				})
			}
			c.JSON(http.StatusOK, gin.H{"tool": row})
		})

		adminAPI.DELETE("/tools/:name", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			toolName := strings.TrimSpace(c.Param("name"))
			if canOverrideTenant(claims) {
				delTID := 0
				if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
					if v, qErr := strconv.Atoi(q); qErr == nil && v >= 0 {
						delTID = v
					}
				}
				if err := db.Where("tenant_id = ? AND name = ?", delTID, toolName).Delete(&MeshCustomTool{}).Error; err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
					return
				}
				c.JSON(http.StatusOK, gin.H{"ok": true})
				return
			}

			ownTID := effectiveTenantID(claims)
			res := db.Where("tenant_id = ? AND name = ?", ownTID, toolName).Delete(&MeshCustomTool{})
			if res.Error != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": res.Error.Error()})
				return
			}
			if res.RowsAffected == 0 {
				var globalCount int64
				_ = db.Model(&MeshCustomTool{}).Where("tenant_id = 0 AND name = ?", toolName).Count(&globalCount).Error
				if globalCount > 0 {
					c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot delete global custom tool"})
					return
				}
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
	}

	// ── 7. Inertia + Vue 3 + pf-ui 4-Tab Agent Mesh Console ─────────
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isAdmin := authErr == nil && claims != nil && claims.Role == "admin"
		crossTenantAll := authErr == nil && claims != nil && canOverrideTenant(claims) && strings.TrimSpace(c.Query("tenantId")) == ""
		tenantID := resolveTenantID(c, claims, 0)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"agents": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				return listAgentsForTenant(db, tenantID, !isAdmin)
			}),
			"tools": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				return loadMergedTools(db, tenantID)
			}),
			"approvals": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []MeshApproval{}, nil
				}
				return listHydratedApprovals(db, tenantID, crossTenantAll, "")
			}),
			"runs": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []MeshRun{}, nil
				}
				return listHydratedRuns(db, tenantID, crossTenantAll)
			}),
		})
	})

	return r
}
