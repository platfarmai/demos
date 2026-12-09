// svc-relay — Omnichannel Message Relay (全渠道消息中转台) for PlatFarm.
// Unifies WeChat KF (wechat_kf), Feishu Bot (feishu), Discord Bot (discord),
// Web LiveChat (livechat), Generic Webhook (webhook), and Sandbox (sandbox)
// into a single canonical Channel / Conversation / Message / ForwardRule model.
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
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"gorm.io/gorm"
)

const (
	mount         = "/api/relay"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type server struct {
	db            *gorm.DB
	channels      *pform.TenantRepo[RelayChannel]
	conversations *pform.TenantRepo[RelayConversation]
	messages      *pform.TenantRepo[RelayMessage]
	rules         *pform.TenantRepo[RelayForwardRule]
	forwardLogs   *pform.TenantRepo[RelayForwardLog]
	pfc           *pfclient.Client
	cfg           *configResolver
	feishu        *feishuBridge
	httpClient    *http.Client
	inertia       *pfinertia.Engine
}

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("RELAY_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		log.Fatalf("migrate relay db: %v", err)
	}
	seedDefaultLiveChatChannels(db)

	pfc := pfclient.FromEnv()
	srvObj := newServer(db, pfc)

	gin.SetMode(gin.ReleaseMode)
	httpSrv := &http.Server{Addr: ":8080", Handler: srvObj.router()}
	go func() {
		log.Println("svc-relay listening on :8080")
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
		RootTitle: "全渠道消息中转台 · svc-relay",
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
		channels:      pform.NewTenantRepo[RelayChannel](db),
		conversations: pform.NewTenantRepo[RelayConversation](db),
		messages:      pform.NewTenantRepo[RelayMessage](db),
		rules:         pform.NewTenantRepo[RelayForwardRule](db),
		forwardLogs:   pform.NewTenantRepo[RelayForwardLog](db),
		pfc:           pfc,
		cfg:           newConfigResolver(pfc),
		feishu:        newFeishuBridge(),
		httpClient:    pfnet.NewSafeExternalClient(12 * time.Second),
		inertia:       inertia,
	}
}

func (s *server) router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	// Health, readiness, metrics
	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "draining"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	// Contract probe
	r.GET(mount+"/me", s.handleMe)

	// Public LiveChat routes (no PlatFarm JWT required; HMAC capability token protects visitor sessions)
	pub := r.Group(mount+"/public", publicCORSMiddleware())
	{
		pub.OPTIONS("/*any", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		pub.GET("/widget.js", s.handlePublicWidgetJS)
		pub.POST("/livechat/session", s.handlePublicLiveChatSession)
		pub.GET("/livechat/messages", s.handlePublicLiveChatGetMessages)
		pub.POST("/livechat/messages", s.handlePublicLiveChatPostMessage)
		pub.POST("/feishu/events", s.handlePublicFeishuEvents)
		pub.POST("/feishu/card", s.handlePublicFeishuCard)
	}

	// Feishu Thread Bridge Admin APIs
	r.GET(mount+"/feishu/status", s.handleFeishuStatus)
	r.GET(mount+"/feishu/chats", s.handleFeishuListChats)
	r.POST(mount+"/feishu/config", s.handleFeishuSaveConfig)
	r.POST(mount+"/feishu/test", s.handleFeishuTestCard)

	// Connector & Inbound Ingestion
	r.POST(mount+"/internal/connector-event", s.handleConnectorEvent)
	r.POST(mount+"/channels/:code/sync-kf", s.handleSyncWeChatKF)
	r.POST(mount+"/channels/:code/inbound", s.handleChannelInbound)

	// Channels CRUD
	r.GET(mount+"/channels", s.handleListChannels)
	r.POST(mount+"/channels", s.handleCreateChannel)
	r.GET(mount+"/channels/:code", s.handleGetChannel)
	r.PATCH(mount+"/channels/:code", s.handleUpdateChannel)
	r.PUT(mount+"/channels/:code", s.handleUpdateChannel)
	r.DELETE(mount+"/channels/:code", s.handleDeleteChannel)

	// Conversations & Outbound Messaging
	r.GET(mount+"/conversations", s.handleListConversations)
	r.GET(mount+"/conversations/:convNo", s.handleGetConversation)
	r.PATCH(mount+"/conversations/:convNo", s.handleUpdateConversation)
	r.GET(mount+"/conversations/:convNo/messages", s.handleListMessages)
	r.POST(mount+"/conversations/:convNo/send", s.handleSendMessage)

	// Forward Rules & Delivery Logs
	r.GET(mount+"/rules", s.handleListRules)
	r.POST(mount+"/rules", s.handleCreateRule)
	r.PATCH(mount+"/rules/:id", s.handleUpdateRule)
	r.PUT(mount+"/rules/:id", s.handleUpdateRule)
	r.DELETE(mount+"/rules/:id", s.handleDeleteRule)
	r.GET(mount+"/forward-logs", s.handleListForwardLogs)

	// Inertia Vue 3 + pf-ui Admin Console
	s.inertia.MountConsole(r, s.handleConsole)

	return r
}

// ── Auth, Context & Audit Helpers ───────────────────────────────────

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

func requireScope(c *gin.Context, needed string) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" {
		if len(claims.Scopes) == 0 || needed == "" || claims.HasScope("svc-relay:"+needed) || claims.HasScope(needed) {
			return claims, true
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing scope: " + needed})
		return nil, false
	}
	if claims.CallerSvc != "" && len(claims.CallerScopes) > 0 && needed != "" {
		if !claims.HasScope("svc-relay:"+needed) && !claims.HasScope(needed) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing caller scope: " + needed})
			return nil, false
		}
	}
	if claims.Role != "admin" && claims.Role != "operator" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
		return nil, false
	}
	return claims, true
}

func requireRelayAdmin(c *gin.Context, needed string) (*pfauth.Claims, bool) {
	claims, ok := requireScope(c, needed)
	if !ok {
		return nil, false
	}
	if claims.TokenType != "service" && claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func validateChannelConfigURLs(cfg map[string]any) error {
	if len(cfg) == 0 {
		return nil
	}
	if u := strFromMap(cfg, "outboundUrl", "outbound_url", "webhookUrl"); u != "" {
		if err := pfnet.ValidateExternalURL(u); err != nil {
			return fmt.Errorf("invalid outboundUrl: %w", err)
		}
	}
	return nil
}

func validateRelayRuleTargetAndAuth(rawTargetURL, rawAuthMode string) (string, string, error) {
	targetURL := strings.TrimSpace(rawTargetURL)
	if targetURL == "" {
		return "", "", fmt.Errorf("targetUrl is required")
	}
	rawMode := strings.TrimSpace(rawAuthMode)
	if isRelativeRelayGatewayPath(targetURL) {
		authMode, err := NormalizeAuthMode(rawMode)
		if err != nil {
			return "", "", err
		}
		return targetURL, authMode, nil
	}
	if err := pfnet.ValidateExternalURL(targetURL); err != nil {
		return "", "", fmt.Errorf("invalid external targetUrl: %w", err)
	}
	if rawMode == "" {
		return targetURL, AuthModeNone, nil
	}
	authMode, err := NormalizeAuthMode(rawMode)
	if err != nil {
		return "", "", err
	}
	if authMode == AuthModeServiceToken {
		return "", "", fmt.Errorf("service_token authMode is only allowed for relative /api/... gateway routes")
	}
	return targetURL, authMode, nil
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

func requestContextWithOBO(c *gin.Context, claims *pfauth.Claims, tenantID int) context.Context {
	ctx := pform.WithTenantID(c.Request.Context(), tenantID)
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	if ut := extractUserAccessToken(c, claims); ut != "" {
		ctx = pfclient.WithUserToken(ctx, ut)
	}
	return ctx
}

func (s *server) auditBestEffort(ctx context.Context, claims *pfauth.Claims, tenantID int, action, target, detail string) {
	if s.pfc == nil {
		return
	}
	go func() {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = s.pfc.AuditRecord(actx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-relay",
			Actor:    actorName(claims),
			Action:   action,
			Target:   target,
			Detail:   detail,
		})
	}()
}

// ── Probe & Console Handlers ────────────────────────────────────────

func (s *server) handleMe(c *gin.Context) {
	claims, ok := requireAuth(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"userId":    claims.UserId,
		"username":  claims.Username,
		"role":      claims.Role,
		"tenantId":  effectiveTenantID(claims),
		"tokenType": claims.TokenType,
		"svc":       claims.Svc,
	})
}

func (s *server) handleConsole(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	cfg := s.cfg.Resolve(tctx)

	s.inertia.Render(c, "Console/Index", pfinertia.Props{
		"relayConfig": map[string]any{
			"publicBase":   cfg.PublicBase,
			"configSource": cfg.Source,
			"archiveMedia": cfg.ArchiveMedia,
		},
		"channels": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
			list, err := s.channels.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("id DESC")
			})
			if err != nil {
				return nil, err
			}
			return redactRelayChannels(list), nil
		}),
		"conversations": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
			return s.conversations.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("last_msg_at DESC, id DESC").Limit(100)
			})
		}),
		"rules": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
			return s.rules.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("priority ASC, id DESC")
			})
		}),
		"forwardLogs": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
			return s.forwardLogs.All(tctx, func(q *gorm.DB) *gorm.DB {
				return q.Order("id DESC").Limit(100)
			})
		}),
	})
}

// ── Connector & Inbound Handlers ────────────────────────────────────

func (s *server) handleConnectorEvent(c *gin.Context) {
	claims, ok := requireScope(c, "relay.write")
	if !ok {
		return
	}
	var ev connectorEventEnvelope
	if err := c.ShouldBindJSON(&ev); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid connector event payload"})
		return
	}
	tenantID := effectiveTenantID(claims)
	if ev.TenantID > 0 && ((claims.TokenType == "service" && claims.CallerSvc == "") || claims.IsSuperAdmin()) {
		tenantID = ev.TenantID
	}
	tctx := requestContextWithOBO(c, claims, tenantID)
	res, err := s.processConnectorEvent(tctx, tenantID, ev)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func (s *server) handleSyncWeChatKF(c *gin.Context) {
	claims, ok := requireScope(c, "relay.write")
	if !ok {
		return
	}
	code, err := NormalizeChannelCode(c.Param("code"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	_ = c.ShouldBindJSON(&in)

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	ch, err := s.channels.FirstWhere(tctx, "channel_code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	res, err := s.syncWechatKF(tctx, ch, in.Token)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.channel.sync_kf", ch.ChannelCode, fmt.Sprintf("ingested=%d dup=%d", res.Ingested, res.Duplicates))
	c.JSON(http.StatusOK, gin.H{"ok": true, "result": res})
}

func (s *server) handleChannelInbound(c *gin.Context) {
	claims, ok := requireScope(c, "relay.write")
	if !ok {
		return
	}
	code, err := NormalizeChannelCode(c.Param("code"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var in struct {
		ExternalPeerID   string         `json:"externalPeerId"`
		ExternalThreadID string         `json:"externalThreadId"`
		PeerName         string         `json:"peerName"`
		PeerAvatar       string         `json:"peerAvatar"`
		ExternalMsgID    string         `json:"externalMsgId"`
		MsgType          string         `json:"msgType"`
		Text             string         `json:"text"`
		Media            map[string]any `json:"media"`
		Metadata         map[string]any `json:"metadata"`
		Raw              any            `json:"raw"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid inbound payload"})
		return
	}
	if strings.TrimSpace(in.ExternalPeerID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "externalPeerId is required"})
		return
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	ch, err := s.channels.FirstWhere(tctx, "channel_code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !ch.Enabled {
		c.JSON(http.StatusConflict, gin.H{"error": "channel is disabled"})
		return
	}

	msg, dup, fwdLogs, err := s.ingestMessage(tctx, ch, inboundMessageInput{
		ExternalPeer:     in.ExternalPeerID,
		ExternalThreadID: in.ExternalThreadID,
		PeerName:         in.PeerName,
		PeerAvatar:       in.PeerAvatar,
		ExternalMsgID:    in.ExternalMsgID,
		Direction:        DirectionInbound,
		SenderType:       SenderCustomer,
		SenderID:         in.ExternalPeerID,
		SenderName:       in.PeerName,
		MsgType:          NormalizeMsgType(in.MsgType),
		Text:             in.Text,
		Media:            in.Media,
		Metadata:         in.Metadata,
		Raw:              in.Raw,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":          true,
		"duplicate":   dup,
		"convNo":      msg.ConvNo,
		"message":     msg,
		"forwardLogs": fwdLogs,
	})
}

// ── Channels CRUD ───────────────────────────────────────────────────

func (s *server) handleListChannels(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	kind := strings.ToLower(strings.TrimSpace(c.Query("kind")))
	list, err := s.channels.All(tctx, func(q *gorm.DB) *gorm.DB {
		if kind != "" {
			q = q.Where("kind = ?", kind)
		}
		return q.Order("id DESC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"channels": redactRelayChannels(list)})
}

func (s *server) handleGetChannel(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	code, err := NormalizeChannelCode(c.Param("code"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	ch, err := s.channels.FirstWhere(tctx, "channel_code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	redacted := redactRelayChannel(*ch)
	c.JSON(http.StatusOK, gin.H{"channel": redacted})
}

func (s *server) handleCreateChannel(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	var in struct {
		ChannelCode       string         `json:"channelCode"`
		Name              string         `json:"name"`
		Kind              string         `json:"kind"`
		ConnectAppKey     string         `json:"connectAppKey"`
		ExternalAccountID string         `json:"externalAccountId"`
		Config            map[string]any `json:"config"`
		Enabled           *bool          `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid channel payload"})
		return
	}
	code, err := NormalizeChannelCode(in.ChannelCode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !ValidChannelKind(kind) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be wechat_kf, feishu, discord, livechat, webhook, or sandbox"})
		return
	}
	if err := validateChannelConfigURLs(in.Config); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = code
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	now := time.Now().UTC()
	ch := &RelayChannel{
		TenantID:          tenantID,
		ChannelCode:       code,
		Name:              name,
		Kind:              kind,
		ConnectAppKey:     strings.TrimSpace(in.ConnectAppKey),
		ExternalAccountID: strings.TrimSpace(in.ExternalAccountID),
		ConfigJSON:        marshalJSONObj(in.Config),
		Enabled:           enabled,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := s.channels.Create(tctx, ch); err != nil {
		if pform.IsUniqueViolation(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "channelCode already exists"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.channel.create", ch.ChannelCode, ch.Kind)
	redacted := redactRelayChannel(*ch)
	c.JSON(http.StatusCreated, gin.H{"channel": redacted})
}

func (s *server) handleUpdateChannel(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	code, err := NormalizeChannelCode(c.Param("code"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var in struct {
		Name              *string        `json:"name"`
		ConnectAppKey     *string        `json:"connectAppKey"`
		ExternalAccountID *string        `json:"externalAccountId"`
		Config            map[string]any `json:"config"`
		Enabled           *bool          `json:"enabled"`
		CursorToken       *string        `json:"cursorToken"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
		return
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	existing, err := s.channels.FirstWhere(tctx, "channel_code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	updates := map[string]any{"updated_at": time.Now().UTC()}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		updates["name"] = strings.TrimSpace(*in.Name)
	}
	if in.ConnectAppKey != nil {
		updates["connect_app_key"] = strings.TrimSpace(*in.ConnectAppKey)
	}
	if in.ExternalAccountID != nil {
		updates["external_account_id"] = strings.TrimSpace(*in.ExternalAccountID)
	}
	if in.Config != nil {
		mergedCfg := mergeRedactedChannelConfig(existing.ConfigMap(), in.Config)
		if err := validateChannelConfigURLs(mergedCfg); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		updates["config_json"] = marshalJSONObj(mergedCfg)
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}
	if in.CursorToken != nil {
		updates["cursor_token"] = strings.TrimSpace(*in.CursorToken)
	}

	if err := s.channels.Updates(tctx, existing.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updated, err := s.channels.Find(tctx, existing.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.channel.update", code, "")
	redacted := redactRelayChannel(*updated)
	c.JSON(http.StatusOK, gin.H{"channel": redacted})
}

func (s *server) handleDeleteChannel(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	code, err := NormalizeChannelCode(c.Param("code"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	existing, err := s.channels.FirstWhere(tctx, "channel_code = ?", code)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := s.channels.Delete(tctx, existing.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.channel.delete", code, "")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Conversations & Messages ────────────────────────────────────────

func (s *server) handleListConversations(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	channelCode := strings.ToLower(strings.TrimSpace(c.Query("channelCode")))
	kind := strings.ToLower(strings.TrimSpace(c.Query("kind")))
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	limit := 100
	if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}

	convs, err := s.conversations.All(tctx, func(q *gorm.DB) *gorm.DB {
		if channelCode != "" {
			q = q.Where("channel_code = ?", channelCode)
		}
		if kind != "" {
			q = q.Where("kind = ?", kind)
		}
		if status != "" {
			q = q.Where("status = ?", status)
		}
		return q.Order("last_msg_at DESC, id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"conversations": convs})
}

func (s *server) handleGetConversation(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	convNo := strings.TrimSpace(c.Param("convNo"))
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	conv, err := s.conversations.FirstWhere(tctx, "conv_no = ?", convNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"conversation": conv})
}

func (s *server) handleUpdateConversation(c *gin.Context) {
	claims, ok := requireScope(c, "relay.write")
	if !ok {
		return
	}
	convNo := strings.TrimSpace(c.Param("convNo"))
	var in struct {
		Status      *string        `json:"status"`
		PeerName    *string        `json:"peerName"`
		UnreadCount *int           `json:"unreadCount"`
		Metadata    map[string]any `json:"metadata"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid conversation update payload"})
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	conv, err := s.conversations.FirstWhere(tctx, "conv_no = ?", convNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updates := map[string]any{"updated_at": time.Now().UTC()}
	if in.Status != nil {
		st, sErr := NormalizeConvStatus(*in.Status)
		if sErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": sErr.Error()})
			return
		}
		updates["status"] = st
	}
	if in.PeerName != nil {
		updates["peer_name"] = strings.TrimSpace(*in.PeerName)
	}
	if in.UnreadCount != nil && *in.UnreadCount >= 0 {
		updates["unread_count"] = *in.UnreadCount
	}
	if in.Metadata != nil {
		updates["metadata_json"] = marshalJSONObj(in.Metadata)
	}
	if err := s.conversations.Updates(tctx, conv.ID, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updated, err := s.conversations.Find(tctx, conv.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"conversation": updated})
}

func (s *server) handleListMessages(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	convNo := strings.TrimSpace(c.Param("convNo"))
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	if _, err := s.conversations.FirstWhere(tctx, "conv_no = ?", convNo); err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	limit := 200
	if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	msgs, err := s.messages.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("conv_no = ?", convNo).Order("id ASC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"convNo": convNo, "messages": msgs})
}

func (s *server) handleSendMessage(c *gin.Context) {
	claims, ok := requireScope(c, "relay.send")
	if !ok {
		return
	}
	convNo := strings.TrimSpace(c.Param("convNo"))
	var in outboundSendInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid send payload"})
		return
	}
	if strings.TrimSpace(in.Text) == "" && len(in.Media) == 0 && len(in.Card) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "text, media, or card is required"})
		return
	}
	if strings.TrimSpace(in.SenderID) == "" {
		in.SenderID = actorName(claims)
	}
	if strings.TrimSpace(in.SenderName) == "" {
		in.SenderName = actorName(claims)
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	conv, err := s.conversations.FirstWhere(tctx, "conv_no = ?", convNo)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "conversation not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ch, err := s.channels.FirstWhere(tctx, "channel_code = ?", conv.ChannelCode)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "channel not found for conversation"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	msg, meta, dispatchErr := s.sendOutboundMessage(tctx, ch, conv, in)
	if dispatchErr != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"ok":       false,
			"error":    dispatchErr.Error(),
			"message":  msg,
			"dispatch": meta,
		})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.message.send", conv.ConvNo, ch.Kind+":"+ch.ChannelCode)
	c.JSON(http.StatusOK, gin.H{
		"ok":       true,
		"message":  msg,
		"dispatch": meta,
	})
}

// ── Forward Rules & Logs ────────────────────────────────────────────

func (s *server) handleListRules(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	rules, err := s.rules.All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("priority ASC, id DESC")
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"rules": rules})
}

func (s *server) handleCreateRule(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	var in struct {
		Name           string `json:"name"`
		ChannelPattern string `json:"channelPattern"`
		EventType      string `json:"eventType"`
		TargetURL      string `json:"targetUrl"`
		AuthMode       string `json:"authMode"`
		Priority       int    `json:"priority"`
		Enabled        *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rule payload"})
		return
	}
	targetURL, authMode, err := validateRelayRuleTargetAndAuth(in.TargetURL, in.AuthMode)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "Forward to " + targetURL
	}
	chPat := strings.TrimSpace(in.ChannelPattern)
	if chPat == "" {
		chPat = "*"
	}
	evType := strings.TrimSpace(in.EventType)
	if evType == "" {
		evType = "message.inbound"
	}
	priority := in.Priority
	if priority == 0 {
		priority = 100
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	now := time.Now().UTC()
	rule := &RelayForwardRule{
		TenantID:       tenantID,
		Name:           name,
		ChannelPattern: chPat,
		EventType:      evType,
		TargetURL:      targetURL,
		AuthMode:       authMode,
		Priority:       priority,
		Enabled:        enabled,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.rules.Create(tctx, rule); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.rule.create", strconv.FormatInt(rule.ID, 10), rule.TargetURL)
	c.JSON(http.StatusCreated, gin.H{"rule": rule})
}

func (s *server) handleUpdateRule(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rule id"})
		return
	}
	var in struct {
		Name           *string `json:"name"`
		ChannelPattern *string `json:"channelPattern"`
		EventType      *string `json:"eventType"`
		TargetURL      *string `json:"targetUrl"`
		AuthMode       *string `json:"authMode"`
		Priority       *int    `json:"priority"`
		Enabled        *bool   `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
		return
	}

	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	existingRule, err := s.rules.Find(tctx, id)
	if err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	updates := map[string]any{"updated_at": time.Now().UTC()}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		updates["name"] = strings.TrimSpace(*in.Name)
	}
	if in.ChannelPattern != nil && strings.TrimSpace(*in.ChannelPattern) != "" {
		updates["channel_pattern"] = strings.TrimSpace(*in.ChannelPattern)
	}
	if in.EventType != nil && strings.TrimSpace(*in.EventType) != "" {
		updates["event_type"] = strings.TrimSpace(*in.EventType)
	}
	if in.TargetURL != nil || in.AuthMode != nil {
		nextTarget := existingRule.TargetURL
		if in.TargetURL != nil {
			nextTarget = *in.TargetURL
		}
		nextAuth := existingRule.AuthMode
		if in.AuthMode != nil {
			nextAuth = *in.AuthMode
		}
		validTarget, validAuth, vErr := validateRelayRuleTargetAndAuth(nextTarget, nextAuth)
		if vErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": vErr.Error()})
			return
		}
		updates["target_url"] = validTarget
		updates["auth_mode"] = validAuth
	}
	if in.Priority != nil {
		updates["priority"] = *in.Priority
	}
	if in.Enabled != nil {
		updates["enabled"] = *in.Enabled
	}

	if err := s.rules.Updates(tctx, id, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	updated, err := s.rules.Find(tctx, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.rule.update", strconv.FormatInt(id, 10), "")
	c.JSON(http.StatusOK, gin.H{"rule": updated})
}

func (s *server) handleDeleteRule(c *gin.Context) {
	claims, ok := requireRelayAdmin(c, "relay.write")
	if !ok {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rule id"})
		return
	}
	tenantID := effectiveTenantID(claims)
	tctx := requestContextWithOBO(c, claims, tenantID)
	if _, err := s.rules.Find(tctx, id); err != nil {
		if pform.IsNotFound(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := s.rules.Delete(tctx, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.auditBestEffort(tctx, claims, tenantID, "relay.rule.delete", strconv.FormatInt(id, 10), "")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *server) handleListForwardLogs(c *gin.Context) {
	claims, ok := requireScope(c, "relay.read")
	if !ok {
		return
	}
	tctx := requestContextWithOBO(c, claims, effectiveTenantID(claims))
	convNo := strings.TrimSpace(c.Query("convNo"))
	limit := 100
	if rawLim := strings.TrimSpace(c.Query("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	logs, err := s.forwardLogs.All(tctx, func(q *gorm.DB) *gorm.DB {
		if convNo != "" {
			q = q.Where("conv_no = ?", convNo)
		}
		return q.Order("id DESC").Limit(limit)
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"logs": logs})
}
