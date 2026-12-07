// svc-sub — SaaS 商业化套餐阶梯、多租户订阅权益配额与促销卡密核销引擎插件。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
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
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/sub"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("SUB_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initSubDB(db); err != nil {
		log.Fatalf("init sub db: %v", err)
	}

	pfc := pfclient.FromEnv()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc)}
	go func() {
		log.Println("svc-sub listening on :8080")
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

func initSubDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return seedDefaultPlans(db)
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

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireSuperAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if !canOverrideTenant(claims) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "platform superadmin required"})
		return nil, false
	}
	return claims, true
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
		RootTitle: "套餐阶梯与订阅权益中心 · svc-sub",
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
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-sub",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": effectiveTenantID(claims),
			"svc":      claims.Svc,
		})
	})

	// 1. 公开套餐阶梯列表（按 sort_order ASC 排序）
	r.GET(mount+"/public/plans", func(c *gin.Context) {
		plans, lErr := listPlans(db, true)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"plans": plans})
	})

	// 2. 查询租户当前有效套餐、权益配额与实时钱包余额
	r.GET(mount+"/current", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		view, bErr := buildCurrentEntitlement(requestContextWithTrace(c), db, pfc, tenantID)
		if bErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": bErr.Error()})
			return
		}
		c.JSON(http.StatusOK, view)
	})

	// 3. 发起套餐订阅收单（0 元套餐立即履约；付费套餐优先调用 svc-pay，离线自动降级本地沙箱）
	r.POST(mount+"/checkout", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			PlanCode string `json:"planCode"`
			Channel  string `json:"channel"`
			TenantID int    `json:"tenantId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid checkout payload"})
			return
		}
		tenantID := resolveTenantID(c, claims, in.TenantID)
		res, cErr := createCheckoutOrder(
			requestContextWithTrace(c),
			db,
			pfc,
			tenantID,
			claims.UserId,
			claims.Username,
			in.PlanCode,
			in.Channel,
		)
		if cErr != nil {
			if errors.Is(cErr, errPlanNotFound) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "目标套餐不存在或未启用"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}
		c.JSON(http.StatusOK, res)
	})

	// 4. 支付网关异步回调（仅放行认证的 svc-pay 服务令牌，或非空 SUB_WEBHOOK_SECRET / PAY_WEBHOOK_SECRET 签名头，严禁空密钥放行！）
	r.POST(mount+"/webhook/pay", func(c *gin.Context) {
		rawBody, rErr := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
		if rErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read webhook body failed"})
			return
		}

		authorized := false
		if claims, authErr := identity(c); authErr == nil && claims != nil {
			if (claims.TokenType == "service" && claims.CallerSvc == "" && claims.Svc == "svc-pay") || claims.IsSuperAdmin() {
				authorized = true
			}
		}
		if !authorized {
			headers := []string{
				c.GetHeader("X-PF-Webhook-Secret"),
				c.GetHeader("X-PF-Pay-Signature"),
				c.GetHeader("X-Sub-Secret"),
				c.GetHeader("X-Pay-Signature"),
			}
			secrets := []string{
				os.Getenv("SUB_WEBHOOK_SECRET"),
				os.Getenv("PAY_WEBHOOK_SECRET"),
			}
			for _, sec := range secrets {
				if strings.TrimSpace(sec) == "" {
					continue
				}
				for _, hdr := range headers {
					if strings.TrimSpace(hdr) != "" && verifyWebhookSecret(sec, hdr, rawBody) {
						authorized = true
						break
					}
				}
				if authorized {
					break
				}
			}
		}
		if !authorized {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized webhook: valid svc-pay service token or webhook secret required"})
			return
		}

		var payload struct {
			OrderNo    string `json:"orderNo"`
			MchOrderNo string `json:"mchOrderNo"`
			BizOrderNo string `json:"bizOrderNo"`
			PayOrderNo string `json:"payOrderNo"`
			State      string `json:"state"`
			Status     string `json:"status"`
			Amount     int64  `json:"amount"`
		}
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid webhook json"})
			return
		}
		effStatus := strings.ToLower(strings.TrimSpace(payload.State))
		if effStatus == "" {
			effStatus = strings.ToLower(strings.TrimSpace(payload.Status))
		}
		if effStatus == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing payment state/status"})
			return
		}
		if effStatus != "paid" && effStatus != "succeeded" && effStatus != "success" && effStatus != "completed" {
			c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": true})
			return
		}

		targetOrderNo := strings.TrimSpace(payload.MchOrderNo)
		if targetOrderNo == "" {
			targetOrderNo = strings.TrimSpace(payload.BizOrderNo)
		}
		upstreamPayNo := strings.TrimSpace(payload.PayOrderNo)
		if targetOrderNo == "" {
			targetOrderNo = strings.TrimSpace(payload.OrderNo)
		} else if upstreamPayNo == "" {
			upstreamPayNo = strings.TrimSpace(payload.OrderNo)
		}

		fRes, fErr := fulfillOrderWithAmountCheck(requestContextWithTrace(c), db, pfc, targetOrderNo, "webhook:svc-pay", upstreamPayNo, payload.Amount)
		if fErr != nil {
			if errors.Is(fErr, errOrderNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": fErr.Error()})
				return
			}
			if errors.Is(fErr, errAmountMismatch) {
				c.JSON(http.StatusBadRequest, gin.H{"error": fErr.Error()})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}
		c.JSON(http.StatusOK, fRes)
	})

	// 5. 租户卡密兑换核销（防同租户重复核销 UNIQUE(code, tenant_id) + 原子扣减次数 + 幂等充值与续期）
	r.POST(mount+"/redeem", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			Code     string `json:"code"`
			TenantID int    `json:"tenantId"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid redeem payload"})
			return
		}
		tenantID := resolveTenantID(c, claims, in.TenantID)
		res, rErr := redeemCodeForTenant(
			requestContextWithTrace(c),
			db,
			pfc,
			tenantID,
			claims.UserId,
			claims.Username,
			in.Code,
		)
		if rErr != nil {
			switch {
			case errors.Is(rErr, errCodeNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": rErr.Error()})
			case errors.Is(rErr, errAlreadyRedeemed):
				c.JSON(http.StatusConflict, gin.H{"error": rErr.Error()})
			case errors.Is(rErr, errCodeExhausted), errors.Is(rErr, errCodeDisabled), errors.Is(rErr, errCodeExpired):
				c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": rErr.Error()})
			}
			return
		}
		c.JSON(http.StatusOK, res)
	})

	// 6. Inertia + Vue 3 套餐与订阅控制台
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isSuperAdmin := authErr == nil && claims != nil && canOverrideTenant(claims)
		hasExplicitTenant := strings.TrimSpace(c.Query("tenantId")) != ""
		tenantID := resolveTenantID(c, claims, 0)
		reqCtx := requestContextWithTrace(c)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"plans": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				return listPlans(db, !isSuperAdmin)
			}),
			"currentSub": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return nil, nil
				}
				return buildCurrentEntitlement(reqCtx, db, pfc, tenantID)
			}),
			"orders": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []SubOrder{}, nil
				}
				var rows []SubOrder
				q := db.Order("created_at DESC").Limit(100)
				if !isSuperAdmin || hasExplicitTenant {
					q = q.Where("tenant_id = ?", tenantID)
				}
				err := q.Find(&rows).Error
				return rows, err
			}),
			"redeemCodes": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if !isSuperAdmin {
					return []SubRedeemCode{}, nil
				}
				var rows []SubRedeemCode
				err := db.Order("created_at DESC").Limit(200).Find(&rows).Error
				return rows, err
			}),
			"redemptions": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []SubRedemption{}, nil
				}
				var rows []SubRedemption
				q := db.Order("created_at DESC").Limit(50)
				if !isSuperAdmin || hasExplicitTenant {
					q = q.Where("tenant_id = ?", tenantID)
				}
				err := q.Find(&rows).Error
				return rows, err
			}),
		})
	})

	// 7. 平台超管接口（商业化套餐维护、订单人工确认/沙箱模拟履约、批量制卡与吊销）
	adminAPI := r.Group(mount + "/admin")
	{
		adminAPI.PUT("/plans/:code", func(c *gin.Context) {
			if _, ok := requireSuperAdmin(c); !ok {
				return
			}
			code := strings.ToLower(strings.TrimSpace(c.Param("code")))
			if !planCodeRe.MatchString(code) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid plan code (2-48 chars a-z0-9_-)"})
				return
			}
			var in struct {
				Name         string         `json:"name"`
				Interval     string         `json:"interval"`
				PriceCents   int64          `json:"priceCents"`
				Currency     string         `json:"currency"`
				GrantCredits int64          `json:"grantCredits"`
				SeatLimit    int            `json:"seatLimit"`
				FeaturesJSON string         `json:"featuresJson"`
				Features     map[string]any `json:"features"`
				Enabled      *bool          `json:"enabled"`
				SortOrder    int            `json:"sortOrder"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			name := strings.TrimSpace(in.Name)
			if name == "" {
				name = code
			}
			interval := strings.ToLower(strings.TrimSpace(in.Interval))
			if interval == "" {
				interval = "month"
			}
			currency := strings.ToUpper(strings.TrimSpace(in.Currency))
			if currency == "" {
				currency = "CNY"
			}
			seatLimit := in.SeatLimit
			if seatLimit <= 0 {
				seatLimit = 1
			}
			featStr := strings.TrimSpace(in.FeaturesJSON)
			if featStr == "" && in.Features != nil {
				b, _ := json.Marshal(in.Features)
				featStr = string(b)
			}
			if featStr == "" {
				featStr = "{}"
			}
			var parsedMap map[string]any
			if err := json.Unmarshal([]byte(featStr), &parsedMap); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "featuresJson 必须是合法的 JSON 对象"})
				return
			}
			enabled := true
			if in.Enabled != nil {
				enabled = *in.Enabled
			}

			row := SubPlan{
				Code:         code,
				Name:         name,
				Interval:     interval,
				PriceCents:   maxInt64(in.PriceCents, 0),
				Currency:     currency,
				GrantCredits: maxInt64(in.GrantCredits, 0),
				SeatLimit:    seatLimit,
				FeaturesJSON: featStr,
				Enabled:      enabled,
				SortOrder:    in.SortOrder,
				UpdatedAt:    time.Now().UTC(),
			}
			if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			row.HydrateFeatures()
			c.JSON(http.StatusOK, gin.H{"plan": row})
		})

		adminAPI.DELETE("/plans/:code", func(c *gin.Context) {
			if _, ok := requireSuperAdmin(c); !ok {
				return
			}
			code := strings.ToLower(strings.TrimSpace(c.Param("code")))
			if code == "free" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "默认兜底套餐 free 不可删除，如需调整请直接编辑权益参数"})
				return
			}
			if err := db.Where("code = ?", code).Delete(&SubPlan{}).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})

		adminAPI.POST("/orders/:orderNo/fulfill", func(c *gin.Context) {
			claims, ok := requireSuperAdmin(c)
			if !ok {
				return
			}
			orderNo := strings.TrimSpace(c.Param("orderNo"))
			fRes, fErr := fulfillOrder(requestContextWithTrace(c), db, pfc, orderNo, claims.Username, "ADMIN-SANDBOX")
			if fErr != nil {
				if errors.Is(fErr, errOrderNotFound) {
					c.JSON(http.StatusNotFound, gin.H{"error": fErr.Error()})
					return
				}
				c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
				return
			}
			c.JSON(http.StatusOK, fRes)
		})

		adminAPI.POST("/redeem-codes/batch", func(c *gin.Context) {
			if _, ok := requireSuperAdmin(c); !ok {
				return
			}
			var in BatchGenerateInput
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			rows, bErr := batchCreateRedeemCodes(requestContextWithTrace(c), db, in)
			if bErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": bErr.Error()})
				return
			}
			codes := make([]string, 0, len(rows))
			for _, r := range rows {
				codes = append(codes, r.Code)
			}
			c.JSON(http.StatusOK, gin.H{
				"count":     len(rows),
				"batchName": rows[0].BatchName,
				"codes":     codes,
				"items":     rows,
			})
		})

		adminAPI.DELETE("/redeem-codes/:code", func(c *gin.Context) {
			if _, ok := requireSuperAdmin(c); !ok {
				return
			}
			code := strings.ToUpper(strings.TrimSpace(c.Param("code")))
			if err := db.Where("code = ?", code).Delete(&SubRedeemCode{}).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
	}

	return r
}
