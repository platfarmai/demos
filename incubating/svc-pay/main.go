// svc-pay — 多渠道通用收付退查插件（Stripe / PayPal / 微信支付 v3 / 支付宝 / 易支付 / Sandbox）。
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
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"platfarm/svc-pay/channel"
)

const (
	mount         = "/api/pay"
	consolePrefix = mount + "/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	mustLoadPub()
	dsn := pform.MustEnvDSN("PAY_DATABASE_URL")
	ormDB := openDBWithRetry(dsn)
	if err := runMigrations(ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ormDB)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-pay listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func newRouter(ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	svc := newPayService(ormDB)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm 收付中心",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{
			"service":  "svc-pay",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": claims.TenantId,
		})
	})

	// 公开路由：渠道异步 Webhook 与托管收银页
	r.POST(mount+"/notify/:ifCode", svc.handleChannelWebhook())
	r.POST(mount+"/notify/:ifCode/:tenantId", svc.handleChannelWebhook())
	r.GET(mount+"/checkout/:orderNo", svc.handleCheckoutPage())
	r.POST(mount+"/checkout/:orderNo", svc.handleSandboxAction())

	// 便捷别名路由（兼容 /api/pay/orders 与 /api/pay/refunds）
	r.POST(mount+"/orders", svc.handleCreateOrder())
	r.POST(mount+"/refunds", svc.handleCreateRefund())

	// 标准收付退查 V1 API（同时兼容内部服务 Token、用户 Token 与开放平台 AppToken）
	v1 := r.Group(mount + "/v1")
	v1.POST("/orders", svc.handleCreateOrder())
	v1.GET("/orders/:no", svc.handleQueryOrder())
	v1.POST("/orders/:no/sync", svc.handleSyncOrder())
	v1.POST("/orders/:no/close", svc.handleCloseOrder())
	v1.POST("/refunds", svc.handleCreateRefund())
	v1.GET("/refunds/:no", svc.handleQueryRefund())
	v1.POST("/transfers", svc.handleCreateTransfer())
	v1.GET("/transfers/:no", svc.handleQueryTransfer())
	v1.GET("/summary", svc.handleSummary())

	// 管理台配置接口与 Inertia 视图
	svc.mountAdminAndConsole(r, inertia)

	return r, inertia
}

type channelViewDTO struct {
	channel.DriverMeta
	Configured bool              `json:"configured"`
	Enabled    bool              `json:"enabled"`
	WebhookURL string            `json:"webhookUrl"`
	Values     map[string]string `json:"values"` // secret 字段已脱敏为 ********
}

func (s *payService) buildChannelViews(ctx context.Context, tenantID int, pubBase string) []channelViewDTO {
	var rows []PayChannelConfig
	_ = s.db.WithContext(ctx).Where("tenant_id = ?", tenantID).Find(&rows)
	byCode := map[string]PayChannelConfig{}
	for _, r := range rows {
		byCode[r.IfCode] = r
	}

	metas := channel.AllMetas()
	out := make([]channelViewDTO, 0, len(metas))
	for _, meta := range metas {
		row, exists := byCode[meta.IfCode]
		dec := s.box.openMap(row.ConfigCipher)
		masked := map[string]string{}
		for _, f := range meta.Fields {
			val := dec[f.Key]
			if f.Secret {
				if val != "" {
					masked[f.Key] = "********"
				} else {
					masked[f.Key] = ""
				}
			} else {
				masked[f.Key] = val
			}
		}
		enabled := row.Enabled
		configured := exists
		if meta.IfCode == "sandbox" && !isSandboxEnabled() {
			enabled = false
			configured = false
		} else if meta.ParamsOptional && !exists && isSandboxEnabled() {
			enabled = true
			configured = true
		}
		out = append(out, channelViewDTO{
			DriverMeta: meta,
			Configured: configured,
			Enabled:    enabled,
			WebhookURL: fmt.Sprintf("%s/api/pay/notify/%s/%d", strings.TrimRight(pubBase, "/"), meta.IfCode, tenantID),
			Values:     masked,
		})
	}
	return out
}

func (s *payService) mountAdminAndConsole(r *gin.Engine, inertia *pfinertia.Engine) {
	inertia.MountStatic(r)

	admin := r.Group(mount+"/admin", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		if !canOperateAdmin(claims) {
			c.AbortWithStatusJSON(403, gin.H{"error": "admin required"})
			return
		}
		c.Set("claims", claims)
	})

	admin.PUT("/channels/:ifCode", func(c *gin.Context) {
		claims := c.MustGet("claims").(*Claims)
		ifCode := strings.ToLower(strings.TrimSpace(c.Param("ifCode")))
		drv, err := channel.Get(ifCode)
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		var in struct {
			Enabled bool              `json:"enabled"`
			Values  map[string]string `json:"values"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(400, gin.H{"error": "invalid json"})
			return
		}
		if ifCode == "sandbox" && in.Enabled && !isSandboxEnabled() {
			c.JSON(400, gin.H{"error": "sandbox channel is disabled; set PAY_SANDBOX=on to enable"})
			return
		}

		// 读取旧密文：前端传空或 ******** 的 Secret 字段保留原值不覆盖
		var prev PayChannelConfig
		_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ? AND if_code = ?", claims.TenantId, ifCode).First(&prev)
		merged := s.box.openMap(prev.ConfigCipher)
		for _, f := range drv.Meta().Fields {
			v, ok := in.Values[f.Key]
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			if f.Secret && (v == "" || v == "********") {
				continue
			}
			merged[f.Key] = v
		}
		if in.Enabled {
			for _, f := range drv.Meta().Fields {
				if f.Required && strings.TrimSpace(merged[f.Key]) == "" {
					c.JSON(400, gin.H{"error": fmt.Sprintf("必填项「%s」不能为空", f.Label)})
					return
				}
			}
		}
		cipherStr, err := s.box.sealMap(merged)
		if err != nil {
			c.JSON(500, gin.H{"error": "encrypt failed"})
			return
		}
		now := time.Now().UTC()
		rec := PayChannelConfig{
			TenantID:     claims.TenantId,
			IfCode:       ifCode,
			Name:         drv.Meta().Title,
			Enabled:      in.Enabled,
			ConfigCipher: cipherStr,
			UpdatedBy:    claims.Username,
			UpdatedAt:    now,
		}
		if err := s.db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "if_code"}},
			DoUpdates: clause.Assignments(map[string]any{
				"enabled":       in.Enabled,
				"config_cipher": cipherStr,
				"updated_by":    claims.Username,
				"updated_at":    now,
			}),
		}).Create(&rec).Error; err != nil {
			c.JSON(500, gin.H{"error": "save channel failed"})
			return
		}
		s.emitPayAudit(claims.TenantId, claims.Username, "pay.channel.update", ifCode, fmt.Sprintf("enabled=%v", in.Enabled))
		if pfinertia.IsInertia(c) {
			inertia.SetFlash(c, "success", drv.Meta().Title+" 配置已加密保存")
			inertia.Redirect(c, consolePrefix+"?tab=channels")
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	renderConsole := func(c *gin.Context) {
		claims := consoleClaims(c)
		isAdmin := claims != nil && claims.Role == "admin"
		tab := strings.TrimSpace(c.DefaultQuery("tab", "channels"))
		switch tab {
		case "channels", "orders", "transfers", "playground":
		default:
			tab = "channels"
		}

		authProp := gin.H{
			"authenticated": claims != nil,
			"isAdmin":       isAdmin,
		}
		tid := 0
		if claims != nil {
			tid = claims.TenantId
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
			authProp["tenantId"] = claims.TenantId
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": authProp,
			"tab":  tab,
			"channels": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []channelViewDTO{}, nil
				}
				return s.buildChannelViews(c.Request.Context(), tid, publicBaseURL(c)), nil
			}),
			"orders": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []PayOrder{}, nil
				}
				var list []PayOrder
				_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ?", tid).Order("created_at DESC").Limit(100).Find(&list)
				return list, nil
			}),
			"refunds": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []PayRefund{}, nil
				}
				var list []PayRefund
				_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ?", tid).Order("created_at DESC").Limit(100).Find(&list)
				return list, nil
			}),
			"transfers": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return []PayTransfer{}, nil
				}
				var list []PayTransfer
				_ = s.db.WithContext(c.Request.Context()).Where("tenant_id = ?", tid).Order("created_at DESC").Limit(100).Find(&list)
				return list, nil
			}),
			"summary": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				if !isAdmin {
					return gin.H{}, nil
				}
				return s.computeSummary(c.Request.Context(), tid), nil
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)
}

func openDBWithRetry(dsn string) *gorm.DB {
	for i := 0; i < 30; i++ {
		ormDB, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, dbErr := ormDB.DB(); dbErr == nil && sqlDB.Ping() == nil {
				return ormDB
			}
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("database unreachable")
	return nil
}
