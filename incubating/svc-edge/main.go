// svc-edge — 零 VPN 应用层异地边缘算力连接器与安全中继中心插件 (Cloud Hub + Built-In Edge Agent)。
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
)

const (
	mount         = "/api/edge"
	consolePrefix = mount + "/console"
	ociImageRef   = "ghcr.io/platfarmai/svc-edge:0.1.0"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

// ── Startup: Dual-Mode Entrypoint (Cloud Hub OR --agent) ────────────

func main() {
	var (
		agentMode    bool
		hubURL       string
		edgeToken    string
		agentVersion string
		exposeFlags  stringSliceFlag
	)
	flag.BoolVar(&agentMode, "agent", os.Getenv("EDGE_MODE") == "agent", "Run in lightweight Edge Agent mode connecting outbound to Cloud Hub")
	flag.StringVar(&hubURL, "hub", os.Getenv("EDGE_HUB_URL"), "Cloud Hub WebSocket tunnel URL (e.g. wss://gw.example.com/api/edge/public/tunnel)")
	flag.StringVar(&edgeToken, "token", os.Getenv("EDGE_TOKEN"), "Enrollment token (pf_edge_...)")
	flag.StringVar(&agentVersion, "agent-version", defaultAgentVersion, "Reported Edge Agent version")
	flag.Var(&exposeFlags, "expose", "Explicit local target binding <name>=http://127.0.0.1:<port> (repeatable)")
	flag.Parse()

	if agentMode {
		if len(exposeFlags) == 0 {
			for _, item := range strings.Split(os.Getenv("EDGE_EXPOSE"), ",") {
				if trimmed := strings.TrimSpace(item); trimmed != "" {
					exposeFlags = append(exposeFlags, trimmed)
				}
			}
		}
		agent, err := NewEdgeAgent(EdgeAgentConfig{
			HubURL:       hubURL,
			Token:        edgeToken,
			AgentVersion: agentVersion,
			ExposeSpecs:  exposeFlags,
		})
		if err != nil {
			log.Fatalf("edge agent config error: %v", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		log.Printf("starting svc-edge agent -> %s (exposing %d local bindings)", hubURL, len(exposeFlags))
		if err := agent.Run(ctx); err != nil {
			log.Fatalf("edge agent stopped: %v", err)
		}
		return
	}

	pfauth.Load()

	dsn := pform.MustEnvDSN("EDGE_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initEdgeDB(db); err != nil {
		log.Fatalf("init edge db: %v", err)
	}

	pfc := pfclient.FromEnv()
	hub := NewEdgeHub(db, pfc)

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{
		Addr:    ":8080",
		Handler: newRouter(db, pfc, hub),
	}
	go func() {
		log.Println("svc-edge hub listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	draining.Store(true)
	hub.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

func initEdgeDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return resetStaleOnlineNodes(db)
}

// ── Auth, RBAC, Scopes & Multi-Tenant Guardrails ────────────────────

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

// canCrossTenant reports whether claims represent a cluster-wide Platform Superadmin
// (role="admin" && tenantId==0) or a root non-OBO internal service token.
func canCrossTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.IsSuperAdmin() {
		return true
	}
	return claims.TokenType == "service" && claims.CallerSvc == "" && claims.TenantId == 0
}

// resolveTargetTenantID enforces strict tenant isolation: a tenant admin (tenantId > 0)
// can NEVER override tenantId to inspect, invoke, or revoke another tenant's nodes.
func resolveTargetTenantID(c *gin.Context, claims *pfauth.Claims, explicitBodyTenantID int) (int, bool) {
	requested := explicitBodyTenantID
	if requested <= 0 {
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			v, err := strconv.Atoi(q)
			if err != nil || v <= 0 {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
				return 0, false
			}
			requested = v
		}
	}
	ownTenant := effectiveTenantID(claims)
	if requested <= 0 {
		return ownTenant, true
	}
	if requested != ownTenant && !canCrossTenant(claims) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant access forbidden"})
		return 0, false
	}
	return requested, true
}

func actorLabel(claims *pfauth.Claims) string {
	if claims == nil {
		return ""
	}
	if claims.Username != "" {
		if claims.CallerSvc != "" {
			return claims.Username + " (via " + claims.CallerSvc + ")"
		}
		return claims.Username
	}
	if claims.AppKey != "" {
		return "app:" + claims.AppKey
	}
	if claims.Svc != "" {
		return "svc:" + claims.Svc
	}
	return fmt.Sprintf("user:%d", claims.UserId)
}

func hasEdgeScope(claims *pfauth.Claims, want string) bool {
	if want == "" {
		return true
	}
	if claims.HasScope("svc-edge:"+want) || claims.HasScope(want) ||
		claims.HasScope("svc-edge:edge.admin") || claims.HasScope("edge.admin") {
		return true
	}
	return false
}

func requireEdgeAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

// requireEdgeOperator authorizes admin & operator human roles, or service/app tokens with matching scope.
func requireEdgeOperator(c *gin.Context, scope string) (*pfauth.Claims, bool) {
	claims, ok := requireEdgeAuth(c)
	if !ok {
		return nil, false
	}
	switch claims.TokenType {
	case "app":
		if !hasEdgeScope(claims, scope) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing openapi scope: " + scope})
			return nil, false
		}
		return claims, true
	case "service":
		if len(claims.Scopes) > 0 && !hasEdgeScope(claims, scope) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing service scope: " + scope})
			return nil, false
		}
		return claims, true
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 && !hasEdgeScope(claims, scope) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing caller scope: " + scope})
		return nil, false
	}
	if claims.Role == "admin" || claims.Role == "operator" {
		return claims, true
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
	return nil, false
}

// requireEdgeAdmin authorizes admin role (or service/app token with edge.admin scope).
func requireEdgeAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireEdgeAuth(c)
	if !ok {
		return nil, false
	}
	switch claims.TokenType {
	case "app":
		if !hasEdgeScope(claims, "edge.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing openapi scope: edge.admin"})
			return nil, false
		}
		return claims, true
	case "service":
		if len(claims.Scopes) > 0 && !hasEdgeScope(claims, "edge.admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing service scope: edge.admin"})
			return nil, false
		}
		return claims, true
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 && !hasEdgeScope(claims, "edge.admin") {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing caller scope: edge.admin"})
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

// ── Join Command Generator ──────────────────────────────────────────

func defaultLocalPortForCap(capName string) int {
	switch capName {
	case "ollama":
		return 11434
	case "vllm", "sglang", "xinference":
		return 8000
	case "comfyui":
		return 8188
	case "sd-webui", "stable-diffusion":
		return 7860
	case "vision":
		return 8082
	default:
		return 8081
	}
}

func resolvePublicTunnelWSURL(c *gin.Context) string {
	if explicit := strings.TrimRight(strings.TrimSpace(os.Getenv("EDGE_PUBLIC_HUB_WS_URL")), "/"); explicit != "" {
		return explicit
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if comma := strings.IndexByte(host, ','); comma >= 0 {
		host = strings.TrimSpace(host[:comma])
	}
	if host == "" && c.Request != nil {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" {
		host = "127.0.0.1:18000"
	}
	proto := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")))
	if comma := strings.IndexByte(proto, ','); comma >= 0 {
		proto = strings.TrimSpace(proto[:comma])
	}
	wsScheme := "ws"
	if proto == "https" || proto == "wss" || (c.Request != nil && c.Request.TLS != nil) {
		wsScheme = "wss"
	}
	return wsScheme + "://" + host + mount + "/public/tunnel"
}

func buildJoinCommands(hubWSURL, nodeKey, rawToken string, caps []string) (cliCmd, dockerCmd string) {
	effective := normalizeCapabilities(caps)
	if len(effective) == 0 {
		effective = []string{"ollama"}
	}
	cliExpose := make([]string, 0, len(effective))
	dockerExpose := make([]string, 0, len(effective))
	for _, cp := range effective {
		port := defaultLocalPortForCap(cp)
		cliExpose = append(cliExpose, fmt.Sprintf("--expose %s=http://127.0.0.1:%d", cp, port))
		dockerExpose = append(dockerExpose, fmt.Sprintf("--expose %s=http://host.docker.internal:%d", cp, port))
	}

	cliCmd = fmt.Sprintf(
		"./svc-edge --agent --hub %s --token %s %s",
		hubWSURL, rawToken, strings.Join(cliExpose, " "),
	)
	dockerCmd = fmt.Sprintf(
		"docker run -d --name pf-edge-%s --restart unless-stopped --add-host=host.docker.internal:host-gateway %s --agent --hub %s --token %s %s",
		nodeKey, ociImageRef, hubWSURL, rawToken, strings.Join(dockerExpose, " "),
	)
	return cliCmd, dockerCmd
}

// ── HTTP Router & Embedded Console ──────────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client, hubs ...*EdgeHub) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	var hub *EdgeHub
	if len(hubs) > 0 && hubs[0] != nil {
		hub = hubs[0]
	} else {
		hub = NewEdgeHub(db, pfc)
	}

	nodeRepo := pform.NewTenantRepo[EdgeNode](db)
	invRepo := pform.NewTenantRepo[EdgeInvocation](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "异地边缘算力连接器 · svc-edge",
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
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-edge",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": effectiveTenantID(claims),
			"svc":      claims.Svc,
		})
	})

	// 1. Public Edge Agent Outbound WebSocket Tunnel Endpoint (SHA-256 Token Authenticated)
	r.GET(mount+"/public/tunnel", hub.ServeTunnel)

	// 2. Node Inventory & Telemetry
	r.GET(mount+"/nodes", func(c *gin.Context) {
		claims, ok := requireEdgeOperator(c, "edge.read")
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		rows, err := nodeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("created_at DESC, id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		onlineOnly := strings.EqualFold(strings.TrimSpace(c.Query("onlineOnly")), "true") || c.Query("onlineOnly") == "1"
		capFilter := strings.ToLower(strings.TrimSpace(c.Query("capability")))

		out := make([]EdgeNode, 0, len(rows))
		onlineCount := 0
		capPool := make(map[string]int)
		for i := range rows {
			hub.OverlayLiveState(&rows[i])
			if rows[i].Online {
				onlineCount++
				for _, cp := range rows[i].EffectiveCapabilities {
					capPool[cp]++
				}
			}
			if onlineOnly && !rows[i].Online {
				continue
			}
			if capFilter != "" {
				matched := false
				for _, cp := range rows[i].EffectiveCapabilities {
					if cp == capFilter {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			out = append(out, rows[i])
		}

		c.JSON(http.StatusOK, gin.H{
			"tenantId":        tenantID,
			"nodes":           out,
			"onlineCount":     onlineCount,
			"capabilityPool":  capPool,
			"hubWsUrl":        resolvePublicTunnelWSURL(c),
		})
	})

	// 3. Create Node & Issue One-Time Scoped Enrollment Token (admin)
	r.POST(mount+"/nodes", func(c *gin.Context) {
		claims, ok := requireEdgeAdmin(c)
		if !ok {
			return
		}
		var in struct {
			TenantID            int      `json:"tenantId"`
			NodeKey             string   `json:"nodeKey"`
			Name                string   `json:"name"`
			AllowedCapabilities []string `json:"allowedCapabilities"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, in.TenantID)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(in.NodeKey)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		allowed := normalizeCapabilities(in.AllowedCapabilities)
		if len(allowed) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "allowedCapabilities must include at least one capability (e.g. [\"ollama\"])"})
			return
		}
		rawTok, tokHash, tokPrefix, err := generateEnrollmentToken()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "generate token failed"})
			return
		}
		displayName := strings.TrimSpace(in.Name)
		if displayName == "" {
			displayName = nodeKey
		}

		entity := EdgeNode{
			TenantID:               tenantID,
			NodeKey:                nodeKey,
			Name:                   displayName,
			TokenHash:              tokHash,
			TokenPrefix:            tokPrefix,
			AllowedCapabilitiesRaw: marshalCapJSON(allowed),
			Status:                 "active",
			Online:                 false,
			ExposedTargetsRaw:      pform.RawJSON(`[]`),
			CreatedAt:              time.Now().UTC(),
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := nodeRepo.Create(tctx, &entity); err != nil {
			if pform.IsUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("nodeKey %q already exists in tenant %d", nodeKey, tenantID)})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		entity.Hydrate()

		hubWSURL := resolvePublicTunnelWSURL(c)
		cliCmd, dockerCmd := buildJoinCommands(hubWSURL, nodeKey, rawTok, allowed)

		hub.emitAuditAsync(pfclient.AuditEvent{
			TenantID:  tenantID,
			Service:   "svc-edge",
			Actor:     actorLabel(claims),
			Action:    "edge.node.create",
			Target:    nodeKey,
			Detail:    "allowedCapabilities=" + strings.Join(allowed, ","),
			IP:        c.ClientIP(),
			RequestID: c.GetHeader("X-Request-Id"),
		})

		c.JSON(http.StatusCreated, gin.H{
			"node":            entity,
			"enrollmentToken": rawTok, // Returned ONCE; only SHA-256 hash is stored in DB!
			"hubWsUrl":        hubWSURL,
			"joinCommands": gin.H{
				"cli":    cliCmd,
				"docker": dockerCmd,
			},
		})
	})

	// 4. Update Node Policy / Allowed Capabilities (admin)
	r.PATCH(mount+"/nodes/:nodeKey", func(c *gin.Context) {
		claims, ok := requireEdgeAdmin(c)
		if !ok {
			return
		}
		var in struct {
			TenantID            int      `json:"tenantId"`
			Name                *string  `json:"name"`
			AllowedCapabilities []string `json:"allowedCapabilities"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, in.TenantID)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(c.Param("nodeKey"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := nodeRepo.FirstWhere(tctx, "node_key = ?", nodeKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "edge node not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		updates := map[string]any{}
		if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
			updates["name"] = strings.TrimSpace(*in.Name)
		}
		var newAllowed []string
		if in.AllowedCapabilities != nil {
			newAllowed = normalizeCapabilities(in.AllowedCapabilities)
			if len(newAllowed) == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "allowedCapabilities cannot be empty"})
				return
			}
			updates["allowed_capabilities"] = marshalCapJSON(newAllowed)
		}
		if len(updates) > 0 {
			if err := nodeRepo.Updates(tctx, existing.ID, updates); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		if newAllowed != nil {
			hub.RefreshAllowedCapabilities(tenantID, nodeKey, newAllowed)
		}

		updated, _ := nodeRepo.Find(tctx, existing.ID)
		if updated != nil {
			hub.OverlayLiveState(updated)
		}
		c.JSON(http.StatusOK, gin.H{"node": updated})
	})

	// 5. Instant Revocation — Revoke Token & Immediately Terminate Active WebSocket Session (admin)
	r.POST(mount+"/nodes/:nodeKey/revoke", func(c *gin.Context) {
		claims, ok := requireEdgeAdmin(c)
		if !ok {
			return
		}
		var in struct {
			TenantID int `json:"tenantId"`
		}
		_ = c.ShouldBindJSON(&in)
		tenantID, ok := resolveTargetTenantID(c, claims, in.TenantID)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(c.Param("nodeKey"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := nodeRepo.FirstWhere(tctx, "node_key = ?", nodeKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "edge node not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		if err := nodeRepo.Updates(tctx, existing.ID, map[string]any{
			"status": "revoked",
			"online": false,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		disconnected := hub.DisconnectNode(tenantID, nodeKey, "revoked_by_admin")

		hub.emitRealtimeAsync(tenantID, "edge.node.revoked", map[string]any{
			"nodeKey":      nodeKey,
			"disconnected": disconnected,
		})
		hub.emitAuditAsync(pfclient.AuditEvent{
			TenantID:  tenantID,
			Service:   "svc-edge",
			Actor:     actorLabel(claims),
			Action:    "edge.node.revoke",
			Target:    nodeKey,
			Detail:    fmt.Sprintf("activeSessionTerminated=%v", disconnected),
			IP:        c.ClientIP(),
			RequestID: c.GetHeader("X-Request-Id"),
		})

		updated, _ := nodeRepo.Find(tctx, existing.ID)
		if updated != nil {
			hub.OverlayLiveState(updated)
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":                      true,
			"activeSessionTerminated": disconnected,
			"node":                    updated,
		})
	})

	// 6. Rotate Token — Re-enable / Issue Fresh Enrollment Token & Disconnect Old Session (admin)
	r.POST(mount+"/nodes/:nodeKey/rotate-token", func(c *gin.Context) {
		claims, ok := requireEdgeAdmin(c)
		if !ok {
			return
		}
		var in struct {
			TenantID int `json:"tenantId"`
		}
		_ = c.ShouldBindJSON(&in)
		tenantID, ok := resolveTargetTenantID(c, claims, in.TenantID)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(c.Param("nodeKey"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := nodeRepo.FirstWhere(tctx, "node_key = ?", nodeKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "edge node not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		existing.Hydrate()

		rawTok, tokHash, tokPrefix, err := generateEnrollmentToken()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "generate token failed"})
			return
		}

		if err := nodeRepo.Updates(tctx, existing.ID, map[string]any{
			"token_hash":   tokHash,
			"token_prefix": tokPrefix,
			"status":       "active",
			"online":       false,
		}); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		disconnected := hub.DisconnectNode(tenantID, nodeKey, "token_rotated")

		hubWSURL := resolvePublicTunnelWSURL(c)
		cliCmd, dockerCmd := buildJoinCommands(hubWSURL, nodeKey, rawTok, existing.AllowedCapabilities)

		hub.emitAuditAsync(pfclient.AuditEvent{
			TenantID:  tenantID,
			Service:   "svc-edge",
			Actor:     actorLabel(claims),
			Action:    "edge.node.rotate_token",
			Target:    nodeKey,
			IP:        c.ClientIP(),
			RequestID: c.GetHeader("X-Request-Id"),
		})

		updated, _ := nodeRepo.Find(tctx, existing.ID)
		if updated != nil {
			hub.OverlayLiveState(updated)
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":                      true,
			"previousSessionClosed":   disconnected,
			"node":                    updated,
			"enrollmentToken":         rawTok,
			"hubWsUrl":                hubWSURL,
			"joinCommands": gin.H{
				"cli":    cliCmd,
				"docker": dockerCmd,
			},
		})
	})

	// 7. Delete Node (admin)
	r.DELETE(mount+"/nodes/:nodeKey", func(c *gin.Context) {
		claims, ok := requireEdgeAdmin(c)
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(c.Param("nodeKey"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := nodeRepo.FirstWhere(tctx, "node_key = ?", nodeKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "edge node not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		hub.DisconnectNode(tenantID, nodeKey, "node_deleted")
		if err := nodeRepo.Delete(tctx, existing.ID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// 8. Invocation Audit & Telemetry Log
	r.GET(mount+"/invocations", func(c *gin.Context) {
		claims, ok := requireEdgeOperator(c, "edge.read")
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		limit := 100
		if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 && v <= 500 {
			limit = v
		}
		nodeFilter := strings.ToLower(strings.TrimSpace(c.Query("nodeKey")))
		capFilter := strings.ToLower(strings.TrimSpace(c.Query("capability")))

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		items, err := invRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if nodeFilter != "" {
				q = q.Where("node_key = ?", nodeFilter)
			}
			if capFilter != "" {
				q = q.Where("capability = ?", capFilter)
			}
			return q.Order("id DESC").Limit(limit)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"tenantId":    tenantID,
			"invocations": items,
		})
	})

	// 9. Capability Pool Load-Balanced Invoke (Lowest RTT Selection)
	r.POST(mount+"/pool/:capability/invoke", func(c *gin.Context) {
		claims, ok := requireEdgeOperator(c, "edge.invoke")
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		capKey := strings.ToLower(strings.TrimSpace(c.Param("capability")))
		if !capNameRE.MatchString(capKey) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid capability name"})
			return
		}

		rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, maxEdgeBodyBytes+1))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read request body failed"})
			return
		}
		if len(rawBody) > maxEdgeBodyBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body exceeds 8 MiB limit"})
			return
		}

		dispatchReq, parseErr := buildInvokeDispatch(c, tenantID, "", capKey, rawBody, actorLabel(claims))
		if parseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": parseErr.Error()})
			return
		}
		executeAndWriteProxyResponse(c, hub, dispatchReq)
	})

	// 10. Transparent Capability Pool Proxy (ANY /api/edge/pool/:capability/proxy/*subpath)
	r.Any(mount+"/pool/:capability/proxy/*subpath", func(c *gin.Context) {
		claims, ok := requireEdgeOperator(c, "edge.invoke")
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		capKey := strings.ToLower(strings.TrimSpace(c.Param("capability")))
		if !capNameRE.MatchString(capKey) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid capability name"})
			return
		}
		handleRawProxy(c, hub, tenantID, "", capKey, c.Param("subpath"), actorLabel(claims))
	})

	// 11. Direct Node Proxy (ANY /api/edge/nodes/:nodeKey/proxy/:capability/*subpath)
	r.Any(mount+"/nodes/:nodeKey/proxy/:capability/*subpath", func(c *gin.Context) {
		claims, ok := requireEdgeOperator(c, "edge.invoke")
		if !ok {
			return
		}
		tenantID, ok := resolveTargetTenantID(c, claims, 0)
		if !ok {
			return
		}
		nodeKey, err := normalizeNodeKey(c.Param("nodeKey"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		capKey := strings.ToLower(strings.TrimSpace(c.Param("capability")))
		if !capNameRE.MatchString(capKey) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid capability name"})
			return
		}
		handleRawProxy(c, hub, tenantID, nodeKey, capKey, c.Param("subpath"), actorLabel(claims))
	})

	// 12. Embedded 4-Tab Admin Console (pfinertia + Vue 3 + pf-ui)
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		tenantID := effectiveTenantID(claims)
		canView := authErr == nil && claims != nil && (claims.Role == "admin" || claims.Role == "operator")

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"hubWsUrl": resolvePublicTunnelWSURL(c),
			"capabilities": map[string]any{
				"zeroVpn":      true,
				"realtimePush": os.Getenv("GATEWAY_URL") != "" || os.Getenv("PF_CLIENT_ID") != "",
				"auditTrail":   true,
			},
			"nodes": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if !canView {
					return []EdgeNode{}, nil
				}
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				rows, err := nodeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("created_at DESC, id DESC")
				})
				if err != nil {
					return []EdgeNode{}, nil
				}
				for i := range rows {
					hub.OverlayLiveState(&rows[i])
				}
				return rows, nil
			}),
			"invocations": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if !canView {
					return []EdgeInvocation{}, nil
				}
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				rows, err := invRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(100)
				})
				if err != nil {
					return []EdgeInvocation{}, nil
				}
				return rows, nil
			}),
		})
	})

	return r
}

// buildInvokeDispatch parses structured JSON invoke envelopes (`{method, path, query, headers, body, bodyB64, timeoutMs}`)
// while seamlessly falling back to raw body pass-through when callers POST arbitrary payloads directly.
func buildInvokeDispatch(c *gin.Context, tenantID int, nodeKey, capKey string, rawBody []byte, caller string) (EdgeDispatchRequest, error) {
	cleanHeaders := sanitizeOutboundRequestHeaders(c.Request.Header)
	method := http.MethodPost
	targetPath := strings.TrimSpace(c.Query("path"))
	rawQuery := ""
	payload := rawBody
	timeout := defaultInvokeTimeout

	if tq := strings.TrimSpace(c.Query("timeoutMs")); tq != "" {
		if ms, err := strconv.ParseInt(tq, 10, 64); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}

	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rawMap); err == nil {
			_, hasPath := rawMap["path"]
			_, hasSubpath := rawMap["subpath"]
			_, hasMethod := rawMap["method"]
			if hasPath || hasSubpath || hasMethod {
				var env struct {
					Method    string            `json:"method"`
					Path      string            `json:"path"`
					Subpath   string            `json:"subpath"`
					Query     string            `json:"query"`
					Headers   map[string]string `json:"headers"`
					Body      json.RawMessage   `json:"body"`
					BodyB64   string            `json:"bodyB64"`
					TimeoutMs int64             `json:"timeoutMs"`
				}
				if err := json.Unmarshal(trimmed, &env); err != nil {
					return EdgeDispatchRequest{}, fmt.Errorf("invalid invoke envelope: %w", err)
				}
				if env.Path != "" {
					targetPath = env.Path
				} else if env.Subpath != "" {
					targetPath = env.Subpath
				}
				if idx := strings.IndexByte(targetPath, '?'); idx >= 0 && env.Query == "" {
					rawQuery = targetPath[idx+1:]
					targetPath = targetPath[:idx]
				} else {
					rawQuery = env.Query
				}
				if env.TimeoutMs > 0 {
					timeout = time.Duration(env.TimeoutMs) * time.Millisecond
				}
				// Merge caller custom headers (still strictly sanitized against platform tokens).
				cleanHeaders = sanitizeOutboundRequestHeaders(c.Request.Header)
				delete(cleanHeaders, "Content-Type")
				for hk, hvals := range sanitizeCustomHeaderMap(env.Headers) {
					cleanHeaders[hk] = hvals
				}

				switch {
				case env.BodyB64 != "":
					dec, decErr := base64.StdEncoding.DecodeString(env.BodyB64)
					if decErr != nil {
						return EdgeDispatchRequest{}, errors.New("invalid bodyB64 in invoke envelope")
					}
					payload = dec
				case len(env.Body) > 0 && string(bytes.TrimSpace(env.Body)) != "null":
					var strBody string
					if json.Unmarshal(env.Body, &strBody) == nil {
						payload = []byte(strBody)
					} else {
						payload = env.Body
						if _, ok := cleanHeaders["Content-Type"]; !ok {
							cleanHeaders["Content-Type"] = []string{"application/json"}
						}
					}
				default:
					payload = nil
				}

				if env.Method != "" {
					method = strings.ToUpper(strings.TrimSpace(env.Method))
				} else if len(payload) == 0 {
					method = http.MethodGet
				} else {
					method = http.MethodPost
				}
			}
		}
	} else if len(trimmed) == 0 && targetPath != "" {
		method = http.MethodGet
	}

	if targetPath == "" {
		targetPath = "/"
	}

	return EdgeDispatchRequest{
		TenantID:   tenantID,
		NodeKey:    nodeKey,
		Capability: capKey,
		Method:     method,
		Path:       targetPath,
		Query:      rawQuery,
		Headers:    cleanHeaders,
		Body:       payload,
		Timeout:    timeout,
		Caller:     caller,
	}, nil
}

func handleRawProxy(c *gin.Context, hub *EdgeHub, tenantID int, nodeKey, capKey, subpath, caller string) {
	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, maxEdgeBodyBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read request body failed"})
		return
	}
	if len(rawBody) > maxEdgeBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body exceeds 8 MiB limit"})
		return
	}

	timeout := defaultInvokeTimeout
	if hdrMs := strings.TrimSpace(c.GetHeader("X-Edge-Timeout-Ms")); hdrMs != "" {
		if ms, err := strconv.ParseInt(hdrMs, 10, 64); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}

	cleanHeaders := sanitizeOutboundRequestHeaders(c.Request.Header)
	delete(cleanHeaders, "X-Edge-Timeout-Ms")

	// Strip only internal ?tenantId= admin override if superadmin passed it, preserving real upstream query params.
	rawQuery := c.Request.URL.RawQuery
	if strings.Contains(rawQuery, "tenantId=") {
		qVals := c.Request.URL.Query()
		qVals.Del("tenantId")
		rawQuery = qVals.Encode()
	}

	executeAndWriteProxyResponse(c, hub, EdgeDispatchRequest{
		TenantID:   tenantID,
		NodeKey:    nodeKey,
		Capability: capKey,
		Method:     c.Request.Method,
		Path:       subpath,
		Query:      rawQuery,
		Headers:    cleanHeaders,
		Body:       rawBody,
		Timeout:    timeout,
		Caller:     caller,
	})
}

func executeAndWriteProxyResponse(c *gin.Context, hub *EdgeHub, req EdgeDispatchRequest) {
	resp, err := hub.Dispatch(c.Request.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, errEdgeNodeNotFound):
			c.JSON(http.StatusNotFound, gin.H{
				"error":   "edge_node_not_found",
				"nodeKey": req.NodeKey,
			})
		case errors.Is(err, errEdgeCapabilityOffline):
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error":      "edge_capability_offline",
				"code":       "edge_capability_offline",
				"capability": req.Capability,
				"nodeKey":    req.NodeKey,
			})
		case errors.Is(err, errEdgeInvokeTimeout):
			c.JSON(http.StatusGatewayTimeout, gin.H{
				"error":      "edge_invoke_timeout",
				"capability": req.Capability,
			})
		default:
			c.JSON(http.StatusBadGateway, gin.H{
				"error":   "edge_tunnel_error",
				"message": err.Error(),
			})
		}
		return
	}

	for hk, hvals := range resp.Headers {
		for _, hv := range hvals {
			c.Writer.Header().Add(hk, hv)
		}
	}
	c.Header("X-Edge-Node", resp.NodeKey)
	c.Header("X-Edge-Req-Id", resp.ReqID)
	c.Header("X-Edge-Duration-Ms", strconv.FormatInt(resp.DurationMs, 10))
	if resp.NodeRTTMs > 0 {
		c.Header("X-Edge-RTT-Ms", strconv.Itoa(resp.NodeRTTMs))
	}

	contentType := c.Writer.Header().Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	c.Data(resp.Status, contentType, resp.Body)
}
