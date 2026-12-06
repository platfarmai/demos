// svc-realtime — 多租户实时事件推送插件（SSE 断线重放 + 零依赖 RFC 6455 WebSocket + 可选 Redis Pub/Sub 跨副本广播）。
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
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
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/realtime"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var (
	draining             atomic.Bool
	sseHeartbeatInterval = 20 * time.Second
	wsPingInterval       = 25 * time.Second
)

// RealtimeMessageRow maps to the append-only rt_messages ledger table.
type RealtimeMessageRow struct {
	ID             int64     `gorm:"primaryKey;column:id" json:"id"`
	TenantID       int       `gorm:"column:tenant_id" json:"tenantId"`
	UserID         int       `gorm:"column:user_id" json:"userId"`
	Topic          string    `gorm:"column:topic" json:"topic"`
	Event          string    `gorm:"column:event" json:"event"`
	PayloadJSON    string    `gorm:"column:payload_json" json:"payloadJson"`
	Sender         string    `gorm:"column:sender" json:"sender"`
	DeliveredCount int       `gorm:"column:delivered_count" json:"deliveredCount"`
	CreatedAt      time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (RealtimeMessageRow) TableName() string {
	return pform.TableName("rt_messages")
}

// PublishRequest represents the JSON body accepted by POST /api/realtime/publish.
type PublishRequest struct {
	TenantID *int            `json:"tenantId"`
	UserID   int             `json:"userId"`
	Topic    string          `json:"topic"`
	Event    string          `json:"event"`
	Data     json.RawMessage `json:"data"`
	Payload  json.RawMessage `json:"payload"`
}

func main() {
	if strings.TrimSpace(os.Getenv("PF_ACCEPT_SERVICE_TOKENS")) == "" {
		_ = os.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	}
	pfauth.Load()

	dsn := pform.MustEnvDSN("REALTIME_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initRealtimeDB(db); err != nil {
		log.Fatalf("init realtime db: %v", err)
	}

	hub := NewHub()
	bus := NewRedisBus(os.Getenv("PF_REDIS_URL"), hub.NodeID(), func(ev OutboundEvent) {
		if n := hub.DeliverLocal(ev); n > 0 && ev.ID > 0 {
			_ = db.Model(&RealtimeMessageRow{}).
				Where("id = ?", ev.ID).
				UpdateColumn("delivered_count", gorm.Expr("delivered_count + ?", n)).Error
		}
	})
	defer func() {
		if bus != nil {
			bus.Close()
		}
	}()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, hub, bus)}
	go func() {
		log.Println("svc-realtime listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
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

func initRealtimeDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

func bearerHeader(c *gin.Context) string {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return authz
}

func identity(c *gin.Context) (*pfauth.Claims, error) {
	return pfauth.Identity(bearerHeader(c), c.GetHeader("X-PF-User-Token"))
}

func hasServicePublishScope(claims *pfauth.Claims) bool {
	if claims == nil || claims.TokenType != "service" {
		return false
	}
	for _, raw := range claims.Scopes {
		for _, sc := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
			sc = strings.TrimSpace(sc)
			if sc == "*" || sc == "svc-realtime" || sc == "svc-realtime:publish" || sc == "publish" {
				return true
			}
		}
	}
	return false
}

// authorizePublisher enforces:
//   - claims.Role == "admin", OR
//   - claims.TokenType == "service" with scope "svc-realtime", "svc-realtime:publish", or "*"
func authorizePublisher(c *gin.Context) (*pfauth.Claims, bool) {
	authz := bearerHeader(c)
	claims, err := pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	if claims.Role == "admin" || hasServicePublishScope(claims) {
		return claims, true
	}
	// If OBO X-PF-User-Token was attached to an authorized service token, also check direct service caller.
	if c.GetHeader("X-PF-User-Token") != "" {
		if svcClaims, sErr := pfauth.Identity(authz, ""); sErr == nil && hasServicePublishScope(svcClaims) {
			return claims, true
		}
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
		"error": "admin role or service token with svc-realtime:publish scope required",
	})
	return nil, false
}

func normalizePayloadJSON(dataRaw, payloadAlias json.RawMessage) string {
	raw := bytes.TrimSpace(dataRaw)
	if len(raw) == 0 {
		raw = bytes.TrimSpace(payloadAlias)
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "{}"
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err == nil {
		return compact.String()
	}
	quoted, _ := json.Marshal(string(raw))
	return string(quoted)
}

func sanitizeSSEField(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

func parseSinceID(c *gin.Context) int64 {
	raw := strings.TrimSpace(c.GetHeader("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("sinceId"))
	}
	if raw == "" {
		return 0
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

func rowToOutboundEvent(row RealtimeMessageRow) OutboundEvent {
	payload := strings.TrimSpace(row.PayloadJSON)
	if payload == "" || !json.Valid([]byte(payload)) {
		payload = "{}"
	}
	return OutboundEvent{
		ID:        row.ID,
		TenantID:  row.TenantID,
		UserID:    row.UserID,
		Topic:     row.Topic,
		Event:     row.Event,
		Data:      json.RawMessage(payload),
		Sender:    row.Sender,
		CreatedAt: row.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func loadMissedMessages(db *gorm.DB, sinceID int64, sub *Subscriber) ([]OutboundEvent, error) {
	if sinceID <= 0 {
		return nil, nil
	}
	q := db.Model(&RealtimeMessageRow{}).
		Where("tenant_id = ? AND id > ? AND (user_id = 0 OR user_id = ?)", sub.TenantID, sinceID, sub.UserID)
	if !sub.Wildcard {
		topics := make([]string, 0, len(sub.Topics))
		for t := range sub.Topics {
			topics = append(topics, t)
		}
		q = q.Where("topic IN ?", topics)
	}
	var rows []RealtimeMessageRow
	if err := q.Order("id ASC").Limit(500).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]OutboundEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowToOutboundEvent(r))
	}
	return out, nil
}

func writeSSEEvent(w io.Writer, flusher http.Flusher, ev OutboundEvent, muxAsMessage bool) error {
	wire, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	evName := sanitizeSSEField(ev.Event)
	if evName == "" || muxAsMessage {
		evName = "message"
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, evName, string(wire)); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

type historyItemView struct {
	ID             int64           `json:"id"`
	TenantID       int             `json:"tenantId"`
	UserID         int             `json:"userId"`
	Topic          string          `json:"topic"`
	Event          string          `json:"event"`
	PayloadJSON    string          `json:"payloadJson"`
	Data           json.RawMessage `json:"data"`
	Sender         string          `json:"sender"`
	DeliveredCount int             `json:"deliveredCount"`
	CreatedAt      string          `json:"createdAt"`
}

func queryHistory(db *gorm.DB, claims *pfauth.Claims, tenantFilterRaw, topicFilter string, limit int) ([]historyItemView, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	q := db.Model(&RealtimeMessageRow{})
	if claims.Role == "admin" {
		tf := strings.TrimSpace(tenantFilterRaw)
		if tf != "" && !strings.EqualFold(tf, "all") {
			if tid, err := strconv.Atoi(tf); err == nil && tid >= 0 {
				q = q.Where("tenant_id = ?", tid)
			}
		}
	} else {
		q = q.Where("tenant_id = ? AND (user_id = 0 OR user_id = ?)", claims.TenantId, claims.UserId)
	}
	if topic := strings.TrimSpace(topicFilter); topic != "" {
		q = q.Where("topic = ?", topic)
	}

	var rows []RealtimeMessageRow
	if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]historyItemView, 0, len(rows))
	for _, r := range rows {
		raw := strings.TrimSpace(r.PayloadJSON)
		if raw == "" || !json.Valid([]byte(raw)) {
			raw = "{}"
		}
		items = append(items, historyItemView{
			ID:             r.ID,
			TenantID:       r.TenantID,
			UserID:         r.UserID,
			Topic:          r.Topic,
			Event:          r.Event,
			PayloadJSON:    raw,
			Data:           json.RawMessage(raw),
			Sender:         r.Sender,
			DeliveredCount: r.DeliveredCount,
			CreatedAt:      r.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return items, nil
}

func newRouter(db *gorm.DB, hub *Hub, bus *RedisBus) *gin.Engine {
	if hub == nil {
		hub = NewHub()
	}
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "实时推送中心 · svc-realtime",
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
				"tenantId": claims.TenantId,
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
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":   "svc-realtime",
			"userId":    claims.UserId,
			"username":  claims.Username,
			"role":      claims.Role,
			"tenantId":  claims.TenantId,
			"tokenType": claims.TokenType,
			"svc":       claims.Svc,
		})
	})

	// 1. SSE 实时流订阅（支持 Last-Event-ID / ?sinceId= 断线消息补偿回放）
	r.GET(mount+"/stream", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		flusher, ok := c.Writer.(http.Flusher)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unsupported"})
			return
		}

		sinceID := parseSinceID(c)
		muxAsMessage := c.Query("mux") == "1"

		// 先注册订阅再查询补偿账本，确保高并发下零漏消息、零重复投递
		sub := hub.Register(claims.TenantId, claims.UserId, claims.Username, "sse", c.Query("topics"))
		defer hub.Unregister(sub.ID)

		c.Writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		c.Writer.Header().Set("Cache-Control", "no-cache, no-transform")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Status(http.StatusOK)

		if _, err := fmt.Fprintf(c.Writer, ": connected sub=%s tenant=%d\n\n", sub.ID, sub.TenantID); err != nil {
			return
		}
		flusher.Flush()

		var maxReplayedID int64
		if sinceID > 0 {
			missed, rErr := loadMissedMessages(db, sinceID, sub)
			if rErr == nil {
				for _, ev := range missed {
					if err := writeSSEEvent(c.Writer, flusher, ev, muxAsMessage); err != nil {
						return
					}
					if ev.ID > maxReplayedID {
						maxReplayedID = ev.ID
					}
				}
			}
		}

		ticker := time.NewTicker(sseHeartbeatInterval)
		defer ticker.Stop()

		reqCtx := c.Request.Context()
		for {
			select {
			case <-reqCtx.Done():
				return
			case ev := <-sub.Ch:
				if ev.ID > 0 && ev.ID <= maxReplayedID {
					continue
				}
				if err := writeSSEEvent(c.Writer, flusher, ev, muxAsMessage); err != nil {
					return
				}
			case <-ticker.C:
				if _, err := io.WriteString(c.Writer, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})

	// 2. 零依赖 RFC 6455 标准 WebSocket 实时通道
	r.GET(mount+"/ws", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		sinceID := parseSinceID(c)

		ws, err := upgradeWebSocket(c)
		if err != nil {
			return
		}
		defer ws.Close()

		sub := hub.Register(claims.TenantId, claims.UserId, claims.Username, "ws", c.Query("topics"))
		defer hub.Unregister(sub.ID)

		var maxReplayedID int64
		if sinceID > 0 {
			if missed, rErr := loadMissedMessages(db, sinceID, sub); rErr == nil {
				for _, ev := range missed {
					wire, _ := json.Marshal(ev)
					if err := ws.WriteText(wire); err != nil {
						return
					}
					if ev.ID > maxReplayedID {
						maxReplayedID = ev.ID
					}
				}
			}
		}

		clientClosed := make(chan struct{})
		go ws.PumpClientControlLoop(clientClosed)

		pingTicker := time.NewTicker(wsPingInterval)
		defer pingTicker.Stop()

		for {
			select {
			case <-clientClosed:
				return
			case ev := <-sub.Ch:
				if ev.ID > 0 && ev.ID <= maxReplayedID {
					continue
				}
				wire, mErr := json.Marshal(ev)
				if mErr != nil {
					continue
				}
				if err := ws.WriteText(wire); err != nil {
					return
				}
			case <-pingTicker.C:
				if err := ws.WriteFrame(wsOpcodePing, []byte("ping")); err != nil {
					return
				}
			}
		}
	})

	// 3. 发布实时事件接口（管理员或携带 svc-realtime:publish 权限的内部微服务）
	r.POST(mount+"/publish", func(c *gin.Context) {
		claims, ok := authorizePublisher(c)
		if !ok {
			return
		}
		var in PublishRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid publish JSON body"})
			return
		}

		evName := sanitizeSSEField(in.Event)
		if evName == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "event name is required"})
			return
		}
		topic := sanitizeSSEField(in.Topic)
		if topic == "" || topic == "*" {
			topic = "default"
		}

		targetTenant := claims.TenantId
		if in.TenantID != nil {
			if *in.TenantID < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "tenantId must be >= 0"})
				return
			}
			targetTenant = *in.TenantID
		}
		if in.UserID < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "userId must be >= 0"})
			return
		}

		sender := claims.Username
		if claims.TokenType == "service" && claims.Svc != "" {
			sender = "svc:" + claims.Svc
		} else if sender == "" && claims.UserId > 0 {
			sender = fmt.Sprintf("user:%d", claims.UserId)
		}

		payloadJSON := normalizePayloadJSON(in.Data, in.Payload)
		row := RealtimeMessageRow{
			TenantID:    targetTenant,
			UserID:      in.UserID,
			Topic:       topic,
			Event:       evName,
			PayloadJSON: payloadJSON,
			Sender:      sender,
			CreatedAt:   time.Now().UTC(),
		}
		if err := db.Create(&row).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		hub.RecordPublished()
		outEv := rowToOutboundEvent(row)
		deliveredLocal := hub.DeliverLocal(outEv)
		if deliveredLocal > 0 {
			_ = db.Model(&RealtimeMessageRow{}).
				Where("id = ?", row.ID).
				UpdateColumn("delivered_count", gorm.Expr("delivered_count + ?", deliveredLocal)).Error
		}
		if bus != nil && bus.Enabled() {
			_ = bus.Publish(outEv)
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":             true,
			"id":             row.ID,
			"deliveredLocal": deliveredLocal,
			"tenantId":       row.TenantID,
			"userId":         row.UserID,
			"topic":          row.Topic,
			"event":          row.Event,
		})
	})

	// 4. 实时连接指标与历史事件账本查询
	r.GET(mount+"/stats", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		snap := hub.Snapshot(claims.TenantId, claims.Role == "admin", bus.Enabled(), bus.Connected())
		c.JSON(http.StatusOK, snap)
	})

	r.GET(mount+"/history", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
		items, qErr := queryHistory(db, claims, c.Query("tenantId"), c.Query("topic"), limit)
		if qErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": qErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"items":    items,
			"tenantId": claims.TenantId,
			"isAdmin":  claims.Role == "admin",
		})
	})

	// 5. Inertia + Vue 3 + pf-ui 管理后台
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isAdmin := authErr == nil && claims != nil && claims.Role == "admin"
		callerTenant := 0
		if claims != nil {
			callerTenant = claims.TenantId
		}
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"stats": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return HubStats{}, nil
				}
				return hub.Snapshot(callerTenant, isAdmin, bus.Enabled(), bus.Connected()), nil
			}),
			"history": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []historyItemView{}, nil
				}
				return queryHistory(db, claims, ctx.Query("tenantId"), ctx.Query("topic"), 50)
			}),
		})
	})

	return r
}
