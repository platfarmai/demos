// svc-connect — 统一第三方平台连接器、共享 Token 中心与单 URL Webhook 扇出路由器。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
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
	"github.com/platfarmai/sdk/go/pfnet"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/connect"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var (
	draining  atomic.Bool
	appKeyRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,63}$`)
)

// ConnectService bundles the database, inter-service client, secret resolver,
// single-flight token manager, and webhook fan-out hub.
type ConnectService struct {
	DB       *gorm.DB
	PFC      *pfclient.Client
	Secrets  SecretResolver
	Tokens   *TokenManager
	Webhooks *WebhookHub

	appRepo   *pform.TenantRepo[ConnectorApp]
	routeRepo *pform.TenantRepo[WebhookRoute]
	eventRepo *pform.TenantRepo[WebhookEvent]
	logRepo   *pform.TenantRepo[DeliveryLog]
}

func NewConnectService(db *gorm.DB, pfc *pfclient.Client, resolver SecretResolver) *ConnectService {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	if resolver == nil {
		resolver = NewConfigSecretResolver(pfc)
	}
	return &ConnectService{
		DB:        db,
		PFC:       pfc,
		Secrets:   resolver,
		Tokens:    NewTokenManager(db, resolver),
		Webhooks:  NewWebhookHub(db, pfc, resolver),
		appRepo:   pform.NewTenantRepo[ConnectorApp](db),
		routeRepo: pform.NewTenantRepo[WebhookRoute](db),
		eventRepo: pform.NewTenantRepo[WebhookEvent](db),
		logRepo:   pform.NewTenantRepo[DeliveryLog](db),
	}
}

// ── Startup & Database Bootstrap ────────────────────────────────────

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("CONNECT_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initConnectDB(db); err != nil {
		log.Fatalf("init connect db: %v", err)
	}

	pfc := pfclient.FromEnv()
	svc := NewConnectService(db, pfc, nil)

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(svc)}
	go func() {
		log.Println("svc-connect listening on :8080")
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

func initConnectDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

// ── Auth & Request Context Helpers ──────────────────────────────────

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

func requireScope(c *gin.Context, scope string) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if scope == "token" {
		// Raw 3rd-party access_tokens are strictly restricted to scoped service tokens or platform superadmins.
		if claims.TokenType == "service" && (claims.HasScope("svc-connect:token") || claims.HasScope("token") || claims.HasScope("svc-connect:admin") || claims.HasScope("admin")) {
			return claims, true
		}
		if claims.IsSuperAdmin() {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "raw connector token requires service token with svc-connect:token scope or platform superadmin"})
		return nil, false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) == 0 || claims.HasScope("svc-connect:"+scope) || claims.HasScope(scope) || claims.HasScope("svc-connect:admin") || claims.HasScope("admin") {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("scope %q required", scope)})
		return nil, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 {
		if !claims.HasScope("svc-connect:"+scope) && !claims.HasScope(scope) && !claims.HasScope("svc-connect:admin") && !claims.HasScope("admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("caller scope %q required", scope)})
			return nil, false
		}
	}
	if scope == "admin" {
		if claims.Role != "admin" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return nil, false
		}
		return claims, true
	}
	if claims.Role != "admin" && claims.Role != "operator" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
		return nil, false
	}
	return claims, true
}

func validateConnectorAPIBaseURL(provider, rawBaseURL string) (string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if baseURL == "" {
		return DefaultAPIBaseURL(provider), nil
	}
	if strings.EqualFold(provider, ProviderSandbox) && strings.EqualFold(baseURL, "http://sandbox.local") {
		return "http://sandbox.local", nil
	}
	if err := pfnet.ValidateExternalURL(baseURL); err != nil {
		return "", err
	}
	return baseURL, nil
}

func validateConnectRouteTargetAndAuth(rawTargetURL, rawAuthMode string) (string, string, error) {
	targetURL := strings.TrimSpace(rawTargetURL)
	if targetURL == "" {
		return "", "", fmt.Errorf("targetUrl is required")
	}
	authMode := strings.ToLower(strings.TrimSpace(rawAuthMode))
	if isRelativeConnectGatewayPath(targetURL) {
		if authMode == "" {
			authMode = "service_token"
		}
		if authMode != "service_token" && authMode != "hmac" && authMode != "none" {
			return "", "", fmt.Errorf("authMode must be service_token, hmac, or none")
		}
		return targetURL, authMode, nil
	}
	if err := pfnet.ValidateExternalURL(targetURL); err != nil {
		return "", "", fmt.Errorf("invalid external targetUrl: %w", err)
	}
	if authMode == "" {
		authMode = "none"
	}
	if authMode == "service_token" {
		return "", "", fmt.Errorf("service_token authMode is only allowed for relative /api/... gateway routes")
	}
	if authMode != "hmac" && authMode != "none" {
		return "", "", fmt.Errorf("authMode must be hmac or none for external targetUrl")
	}
	return targetURL, authMode, nil
}

func auditBestEffort(pfc *pfclient.Client, ctx context.Context, claims *pfauth.Claims, action, target, detail string) {
	if pfc == nil {
		return
	}
	_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
		TenantID: effectiveTenantID(claims),
		Service:  "svc-connect",
		Actor:    actorName(claims),
		Action:   action,
		Target:   target,
		Detail:   detail,
	})
}

// ── HTTP Router & Inertia Console ───────────────────────────────────

func newRouter(svc *ConnectService) *gin.Engine {
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "平台连接器与 Webhook 中心 · svc-connect",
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

	// 契约三件套探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-connect",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": effectiveTenantID(claims),
			"svc":      claims.Svc,
		})
	})

	// ── Public Unified Single-URL Webhook Receiver ──────────────────
	r.GET(mount+"/webhooks/:provider/:appKey", svc.Webhooks.HandleWebhook)
	r.POST(mount+"/webhooks/:provider/:appKey", svc.Webhooks.HandleWebhook)

	// ── Connector Apps CRUD (Zero-Secret Metadata Only) ─────────────
	r.GET(mount+"/apps", func(c *gin.Context) {
		claims, ok := requireScope(c, "read")
		if !ok {
			return
		}
		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		apps, err := svc.appRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		svc.Tokens.LoadTokenStatuses(c.Request.Context(), tenantID, apps)
		c.JSON(http.StatusOK, gin.H{"apps": apps})
	})

	r.POST(mount+"/apps", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		var in struct {
			AppKey          string            `json:"appKey"`
			Name            string            `json:"name"`
			Provider        string            `json:"provider"`
			ConfigNamespace string            `json:"configNamespace"`
			KeyMap          map[string]string `json:"keyMap"`
			APIBaseURL      string            `json:"apiBaseUrl"`
			DefaultScopes   string            `json:"defaultScopes"`
			Enabled         *bool             `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid connector app payload"})
			return
		}
		appKey := strings.TrimSpace(in.AppKey)
		if !appKeyRE.MatchString(appKey) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "appKey must be 2..64 chars of [a-zA-Z0-9_.-]"})
			return
		}
		provider := strings.ToLower(strings.TrimSpace(in.Provider))
		if !ValidProvider(provider) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "provider must be one of wechat_mp, wecom, feishu, discord, sandbox"})
			return
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = appKey
		}
		cfgNS, nsErr := validateConfigNamespace(in.ConfigNamespace, appKey)
		if nsErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": nsErr.Error()})
			return
		}
		baseURL, baseErr := validateConnectorAPIBaseURL(provider, in.APIBaseURL)
		if baseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid apiBaseUrl: " + baseErr.Error()})
			return
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		km := in.KeyMap
		if km == nil {
			km = map[string]string{}
		}
		kmBytes, _ := json.Marshal(km)

		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		now := time.Now().UTC()
		app := ConnectorApp{
			TenantID:        tenantID,
			AppKey:          appKey,
			Name:            name,
			Provider:        provider,
			ConfigNamespace: cfgNS,
			KeyMapJSON:      pform.RawJSON(kmBytes),
			APIBaseURL:      baseURL,
			DefaultScopes:   strings.TrimSpace(in.DefaultScopes),
			Enabled:         enabled,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := svc.appRepo.Create(tctx, &app); err != nil {
			if pform.IsUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("appKey %q already exists in this tenant", appKey)})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		app.Hydrate()
		app.TokenStatus = &TokenStatusView{Cached: false}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.app.create", appKey, provider+" -> "+cfgNS)
		c.JSON(http.StatusCreated, gin.H{"app": app})
	})

	updateAppHandler := func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		appKey := strings.TrimSpace(c.Param("appKey"))
		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := svc.appRepo.FirstWhere(tctx, "app_key = ?", appKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "connector app not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		var in struct {
			Name            *string            `json:"name"`
			Provider        *string            `json:"provider"`
			ConfigNamespace *string            `json:"configNamespace"`
			KeyMap          *map[string]string `json:"keyMap"`
			APIBaseURL      *string            `json:"apiBaseUrl"`
			DefaultScopes   *string            `json:"defaultScopes"`
			Enabled         *bool              `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
			return
		}

		updates := map[string]any{"updated_at": time.Now().UTC()}
		if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
			updates["name"] = strings.TrimSpace(*in.Name)
		}
		effectiveProvider := existing.Provider
		if in.Provider != nil && strings.TrimSpace(*in.Provider) != "" {
			p := strings.ToLower(strings.TrimSpace(*in.Provider))
			if !ValidProvider(p) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid provider"})
				return
			}
			effectiveProvider = p
			updates["provider"] = p
		}
		if in.ConfigNamespace != nil {
			cfgNS, nsErr := validateConfigNamespace(*in.ConfigNamespace, existing.AppKey)
			if nsErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": nsErr.Error()})
				return
			}
			updates["config_namespace"] = cfgNS
		}
		if in.KeyMap != nil {
			kmBytes, _ := json.Marshal(*in.KeyMap)
			updates["key_map_json"] = pform.RawJSON(kmBytes)
		}
		if in.APIBaseURL != nil {
			baseURL, baseErr := validateConnectorAPIBaseURL(effectiveProvider, *in.APIBaseURL)
			if baseErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid apiBaseUrl: " + baseErr.Error()})
				return
			}
			updates["api_base_url"] = baseURL
		}
		if in.DefaultScopes != nil {
			updates["default_scopes"] = strings.TrimSpace(*in.DefaultScopes)
		}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
		}

		if err := svc.appRepo.Updates(tctx, existing.ID, updates); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updated, err := svc.appRepo.Find(tctx, existing.ID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		apps := []ConnectorApp{*updated}
		svc.Tokens.LoadTokenStatuses(c.Request.Context(), tenantID, apps)
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.app.update", appKey, "")
		c.JSON(http.StatusOK, gin.H{"app": apps[0]})
	}
	r.PUT(mount+"/apps/:appKey", updateAppHandler)
	r.PATCH(mount+"/apps/:appKey", updateAppHandler)

	r.DELETE(mount+"/apps/:appKey", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		appKey := strings.TrimSpace(c.Param("appKey"))
		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		existing, err := svc.appRepo.FirstWhere(tctx, "app_key = ?", appKey)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "connector app not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if err := svc.appRepo.Delete(tctx, existing.ID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		_ = svc.DB.WithContext(c.Request.Context()).Where("tenant_id = ? AND app_key = ?", tenantID, appKey).Delete(&TokenCache{}).Error
		_ = svc.DB.WithContext(c.Request.Context()).Where("tenant_id = ? AND app_key = ?", tenantID, appKey).Delete(&WebhookRoute{}).Error
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.app.delete", appKey, "")
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── Shared Single-Flight Token Endpoint ─────────────────────────
	r.POST(mount+"/apps/:appKey/token", func(c *gin.Context) {
		claims, ok := requireScope(c, "token")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var in struct {
			ForceRefresh bool `json:"forceRefresh"`
		}
		_ = c.ShouldBindJSON(&in)

		res, err := svc.Tokens.GetToken(requestContextWithOBO(c, claims), app, in.ForceRefresh)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, res)
	})

	// ── Authenticated Upstream Proxy (Auto-Refresh & Retry Once) ────
	r.POST(mount+"/apps/:appKey/proxy", func(c *gin.Context) {
		claims, ok := requireScope(c, "send")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var in ProxyRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy request payload"})
			return
		}
		res, err := svc.Tokens.ExecuteProxy(requestContextWithOBO(c, claims), app, in)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, res)
	})

	// ── Common Platform Actions (Built on Proxy Engine) ─────────────

	// WeChat MP Custom Menu Publish -> POST /cgi-bin/menu/create
	r.POST(mount+"/apps/:appKey/actions/wechat-menu", func(c *gin.Context) {
		claims, ok := requireScope(c, "send")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var body map[string]any
		if err := c.ShouldBindJSON(&body); err != nil || len(body) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid WeChat menu JSON payload is required"})
			return
		}
		res, err := svc.Tokens.ExecuteProxy(requestContextWithOBO(c, claims), app, ProxyRequest{
			Method:   http.MethodPost,
			Path:     "/cgi-bin/menu/create",
			Body:     body,
			AuthMode: "query:access_token",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.action.wechat_menu", app.AppKey, "")
		c.JSON(http.StatusOK, res)
	})

	// WeChat MP Template Message Send -> POST /cgi-bin/message/template/send
	r.POST(mount+"/apps/:appKey/actions/wechat-template", func(c *gin.Context) {
		claims, ok := requireScope(c, "send")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var body map[string]any
		if err := c.ShouldBindJSON(&body); err != nil || len(body) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid WeChat template message JSON is required"})
			return
		}
		if firstNonEmptyString(body, "touser", "toUser") == "" || firstNonEmptyString(body, "template_id", "templateId") == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "touser and template_id are required"})
			return
		}
		// Normalize camelCase convenience keys if caller sent them.
		if _, ok := body["touser"]; !ok {
			body["touser"] = body["toUser"]
			delete(body, "toUser")
		}
		if _, ok := body["template_id"]; !ok {
			body["template_id"] = body["templateId"]
			delete(body, "templateId")
		}

		res, err := svc.Tokens.ExecuteProxy(requestContextWithOBO(c, claims), app, ProxyRequest{
			Method:   http.MethodPost,
			Path:     "/cgi-bin/message/template/send",
			Body:     body,
			AuthMode: "query:access_token",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.action.wechat_template", app.AppKey, "")
		c.JSON(http.StatusOK, res)
	})

	// Feishu IM Message / Card Send -> POST /open-apis/im/v1/messages
	r.POST(mount+"/apps/:appKey/actions/feishu-message", func(c *gin.Context) {
		claims, ok := requireScope(c, "send")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var in struct {
			ReceiveIDType string `json:"receive_id_type"`
			ReceiveIDTypeC string `json:"receiveIdType"`
			ReceiveID     string `json:"receive_id"`
			ReceiveIDC    string `json:"receiveId"`
			MsgType       string `json:"msg_type"`
			MsgTypeC      string `json:"msgType"`
			Content       any    `json:"content"`
			UUID          string `json:"uuid"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid feishu message payload"})
			return
		}
		recvType := strings.TrimSpace(in.ReceiveIDType)
		if recvType == "" {
			recvType = strings.TrimSpace(in.ReceiveIDTypeC)
		}
		if recvType == "" {
			recvType = "chat_id"
		}
		recvID := strings.TrimSpace(in.ReceiveID)
		if recvID == "" {
			recvID = strings.TrimSpace(in.ReceiveIDC)
		}
		msgType := strings.TrimSpace(in.MsgType)
		if msgType == "" {
			msgType = strings.TrimSpace(in.MsgTypeC)
		}
		if msgType == "" {
			msgType = "text"
		}
		if recvID == "" || in.Content == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "receive_id and content are required"})
			return
		}

		var contentStr string
		switch v := in.Content.(type) {
		case string:
			contentStr = v
		default:
			b, _ := json.Marshal(v)
			contentStr = string(b)
		}
		payload := map[string]any{
			"receive_id": recvID,
			"msg_type":   msgType,
			"content":    contentStr,
		}
		if strings.TrimSpace(in.UUID) != "" {
			payload["uuid"] = strings.TrimSpace(in.UUID)
		}

		res, err := svc.Tokens.ExecuteProxy(requestContextWithOBO(c, claims), app, ProxyRequest{
			Method:   http.MethodPost,
			Path:     "/open-apis/im/v1/messages",
			Query:    map[string]string{"receive_id_type": recvType},
			Body:     payload,
			AuthMode: "bearer",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.action.feishu_message", app.AppKey, recvType+":"+recvID)
		c.JSON(http.StatusOK, res)
	})

	// Discord Channel Message Send -> POST /api/v10/channels/{channel_id}/messages
	r.POST(mount+"/apps/:appKey/actions/discord-message", func(c *gin.Context) {
		claims, ok := requireScope(c, "send")
		if !ok {
			return
		}
		app, found := findTenantApp(c, svc, claims, c.Param("appKey"))
		if !found {
			return
		}
		var body map[string]any
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid discord message payload"})
			return
		}
		channelID := firstNonEmptyString(body, "channel_id", "channelId")
		if channelID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "channel_id is required"})
			return
		}
		delete(body, "channel_id")
		delete(body, "channelId")

		res, err := svc.Tokens.ExecuteProxy(requestContextWithOBO(c, claims), app, ProxyRequest{
			Method:   http.MethodPost,
			Path:     "/api/v10/channels/" + url.PathEscape(channelID) + "/messages",
			Body:     body,
			AuthMode: "bot",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.action.discord_message", app.AppKey, channelID)
		c.JSON(http.StatusOK, res)
	})

	// ── Webhook Fan-Out Routes CRUD ─────────────────────────────────
	r.GET(mount+"/routes", func(c *gin.Context) {
		claims, ok := requireScope(c, "read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		appKey := strings.TrimSpace(c.Query("appKey"))
		routes, err := svc.routeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if appKey != "" {
				q = q.Where("app_key = ?", appKey)
			}
			return q.Order("priority ASC, id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"routes": routes})
	})

	r.POST(mount+"/routes", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		var in struct {
			AppKey          string `json:"appKey"`
			Name            string `json:"name"`
			EventPattern    string `json:"eventPattern"`
			TargetURL       string `json:"targetUrl"`
			AuthMode        string `json:"authMode"`
			SecretConfigKey string `json:"secretConfigKey"`
			Priority        int    `json:"priority"`
			Enabled         *bool  `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid route payload"})
			return
		}
		appKey := strings.TrimSpace(in.AppKey)
		if appKey == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "appKey and targetUrl are required"})
			return
		}
		targetURL, authMode, rtErr := validateConnectRouteTargetAndAuth(in.TargetURL, in.AuthMode)
		if rtErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rtErr.Error()})
			return
		}
		pattern := strings.TrimSpace(in.EventPattern)
		if pattern == "" {
			pattern = "*"
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = appKey + " -> " + pattern
		}
		priority := in.Priority
		if priority <= 0 {
			priority = 100
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}

		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		now := time.Now().UTC()
		rt := WebhookRoute{
			TenantID:        tenantID,
			AppKey:          appKey,
			Name:            name,
			EventPattern:    pattern,
			TargetURL:       targetURL,
			AuthMode:        authMode,
			SecretConfigKey: strings.TrimSpace(in.SecretConfigKey),
			Priority:        priority,
			Enabled:         enabled,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := svc.routeRepo.Create(tctx, &rt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		auditBestEffort(svc.PFC, requestContextWithOBO(c, claims), claims, "connect.route.create", fmt.Sprintf("%s:%d", appKey, rt.ID), pattern+" -> "+targetURL)
		c.JSON(http.StatusCreated, gin.H{"route": rt})
	})

	r.PATCH(mount+"/routes/:id", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid route id"})
			return
		}
		var in struct {
			Name            *string `json:"name"`
			EventPattern    *string `json:"eventPattern"`
			TargetURL       *string `json:"targetUrl"`
			AuthMode        *string `json:"authMode"`
			SecretConfigKey *string `json:"secretConfigKey"`
			Priority        *int    `json:"priority"`
			Enabled         *bool   `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid route update payload"})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		existingRoute, err := svc.routeRepo.Find(tctx, id)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "route not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		updates := map[string]any{"updated_at": time.Now().UTC()}
		if in.Name != nil {
			updates["name"] = strings.TrimSpace(*in.Name)
		}
		if in.EventPattern != nil {
			updates["event_pattern"] = strings.TrimSpace(*in.EventPattern)
		}
		if in.TargetURL != nil || in.AuthMode != nil {
			nextTarget := existingRoute.TargetURL
			if in.TargetURL != nil {
				nextTarget = *in.TargetURL
			}
			nextAuth := existingRoute.AuthMode
			if in.AuthMode != nil {
				nextAuth = *in.AuthMode
			}
			validTarget, validAuth, rtErr := validateConnectRouteTargetAndAuth(nextTarget, nextAuth)
			if rtErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": rtErr.Error()})
				return
			}
			updates["target_url"] = validTarget
			updates["auth_mode"] = validAuth
		}
		if in.SecretConfigKey != nil {
			updates["secret_config_key"] = strings.TrimSpace(*in.SecretConfigKey)
		}
		if in.Priority != nil {
			updates["priority"] = *in.Priority
		}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
		}

		if err := svc.routeRepo.Updates(tctx, id, updates); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "route not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		rt, _ := svc.routeRepo.Find(tctx, id)
		c.JSON(http.StatusOK, gin.H{"route": rt})
	})

	r.DELETE(mount+"/routes/:id", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid route id"})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		if err := svc.routeRepo.Delete(tctx, id); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "route not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── Recent Events, Delivery Logs & Replay ───────────────────────
	r.GET(mount+"/events", func(c *gin.Context) {
		claims, ok := requireScope(c, "read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		appKey := strings.TrimSpace(c.Query("appKey"))
		events, err := svc.eventRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if appKey != "" {
				q = q.Where("app_key = ?", appKey)
			}
			return q.Order("id DESC").Limit(100)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range events {
			events[i].Hydrate()
		}
		c.JSON(http.StatusOK, gin.H{"events": events})
	})

	r.GET(mount+"/deliveries", func(c *gin.Context) {
		claims, ok := requireScope(c, "read")
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		status := strings.TrimSpace(c.Query("status"))
		eventID, _ := strconv.ParseInt(strings.TrimSpace(c.Query("eventId")), 10, 64)
		logs, err := svc.logRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if status != "" {
				q = q.Where("status = ?", status)
			}
			if eventID > 0 {
				q = q.Where("event_id = ?", eventID)
			}
			return q.Order("id DESC").Limit(150)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"deliveries": logs})
	})

	r.POST(mount+"/deliveries/:id/replay", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid delivery id"})
			return
		}
		dl, err := svc.Webhooks.ReplayDelivery(requestContextWithOBO(c, claims), effectiveTenantID(claims), id)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "delivery log or route not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"delivery": dl})
	})

	r.POST(mount+"/events/:id/replay", func(c *gin.Context) {
		claims, ok := requireScope(c, "admin")
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid event id"})
			return
		}
		logs, err := svc.Webhooks.ReplayEvent(requestContextWithOBO(c, claims), effectiveTenantID(claims), id)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"deliveries": logs})
	})

	// ── Inertia + Vue 3 + pf-ui Admin Console ───────────────────────
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireScope(c, "read")
		if !ok {
			return
		}
		tenantID := effectiveTenantID(claims)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"apps": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				apps, err := svc.appRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC")
				})
				if err != nil {
					return []ConnectorApp{}, err
				}
				svc.Tokens.LoadTokenStatuses(ctx.Request.Context(), tenantID, apps)
				return apps, nil
			}),
			"routes": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				return svc.routeRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("priority ASC, id DESC")
				})
			}),
			"events": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				evs, err := svc.eventRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(60)
				})
				if err != nil {
					return []WebhookEvent{}, err
				}
				for i := range evs {
					evs[i].Hydrate()
				}
				return evs, nil
			}),
			"deliveries": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				return svc.logRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(100)
				})
			}),
		})
	})

	return r
}

func findTenantApp(c *gin.Context, svc *ConnectService, claims *pfauth.Claims, rawKey string) (*ConnectorApp, bool) {
	appKey := strings.TrimSpace(rawKey)
	if appKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "appKey is required"})
		return nil, false
	}
	tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
	app, err := svc.appRepo.FirstWhere(tctx, "app_key = ?", appKey)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("connector app %q not found", appKey)})
			return nil, false
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return nil, false
	}
	app.Hydrate()
	return app, true
}
