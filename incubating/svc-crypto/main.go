// svc-crypto — 双向接口加密通信、ECDH/PSK 密钥管理与全密文防重放网关隧道插件。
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
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfcrypto"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/crypto"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var (
	draining atomic.Bool
	slugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,47}$`)
)

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("CRYPTO_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initCryptoDB(db); err != nil {
		log.Fatalf("init crypto db: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db)}
	go func() {
		log.Println("svc-crypto listening on :8080")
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

func initCryptoDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return ensureActiveKeyAndDefaultChannel(db)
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

func requireAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

func listChannelsDecorated(db *gorm.DB, tenantID int) ([]CryptoChannelRow, error) {
	var rows []CryptoChannelRow
	if err := db.Where("tenant_id = ?", tenantID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].HasPSK = strings.TrimSpace(rows[i].PSKSecretEnc) != ""
	}
	return rows, nil
}

func resolveCryptoTenantID(c *gin.Context, claims *pfauth.Claims) (int, bool) {
	if claims == nil {
		return 0, false
	}
	if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
		v, err := strconv.Atoi(q)
		if err != nil || v < 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
			return 0, false
		}
		if v == 0 && !claims.IsSuperAdmin() {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "superadmin required for cluster-wide default tenant"})
			return 0, false
		}
		if v != claims.TenantId && !claims.IsSuperAdmin() {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant crypto management forbidden"})
			return 0, false
		}
		return v, true
	}
	if claims.IsSuperAdmin() {
		return 0, true
	}
	return claims.TenantId, true
}

func newRouter(db *gorm.DB) *gin.Engine {
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "接口加密通信中心 · svc-crypto",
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
			},
		}
	})

	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	// 契约三件套认证探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service": "svc-crypto", "userId": claims.UserId,
			"username": claims.Username, "role": claims.Role, "svc": claims.Svc,
		})
	})

	// 1. 公开握手接口：下发当前活跃 ECDH P-256 公钥与服务端时间（供客户端防时钟漂移校准）
	r.GET(mount+"/public/handshake", func(c *gin.Context) {
		tid := 0
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, err := strconv.Atoi(q); err == nil && v > 0 {
				tid = v
			}
		}
		var keyRow CryptoKeyRow
		err := db.Where("tenant_id = ? AND status = ?", tid, "active").Order("created_at DESC").First(&keyRow).Error
		if err != nil && tid > 0 {
			err = db.Where("tenant_id = ? AND status = ?", 0, "active").Order("created_at DESC").First(&keyRow).Error
		}
		if err != nil {
			c.JSON(500, gin.H{"error": "no active key available"})
			return
		}
		c.JSON(200, gin.H{
			"v":          1,
			"kid":        keyRow.KID,
			"tenantId":   keyRow.TenantID,
			"curve":      keyRow.Curve,
			"alg":        "ECDH-ES+A256GCM",
			"pubKey":     keyRow.PubKeyB64,
			"serverTime": time.Now().Unix(),
		})
	})

	// 2. 公开加密回显沙箱接口：供控制台与客户端直接验证端到端双向加解密与防重放
	r.POST(mount+"/public/echo", func(c *gin.Context) {
		var wire TunnelRequestWire
		if err := c.ShouldBindJSON(&wire); err != nil {
			c.JSON(400, gin.H{"error": "invalid wire envelope"})
			return
		}
		plain, resKey, kid, ch, err := openWireAndDeriveSession(db, wire)
		if err != nil {
			status := http.StatusUnauthorized
			if errors.Is(err, errReplayDetected) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		_ = db.Model(&CryptoChannelRow{}).Where("id = ?", ch.ID).
			UpdateColumn("req_count", gorm.Expr("req_count + 1")).Error

		var decoded any
		_ = json.Unmarshal(plain, &decoded)
		replyPlain, _ := json.Marshal(map[string]any{
			"echo":       decoded,
			"channel":    ch.ID,
			"kid":        kid,
			"verifiedAt": time.Now().UTC().Format(time.RFC3339),
		})
		outEnv, err := pfcrypto.EncryptAESGCM(resKey, kid, replyPlain)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.Header(pfcrypto.HeaderEncrypted, "1")
		c.JSON(200, outEnv)
	})

	// 3. 零侵入全密文网关代理隧道：解密 -> 路由白名单校验 -> 转发网关内部路由 -> 加密返回
	r.POST(mount+"/tunnel", func(c *gin.Context) {
		var wire TunnelRequestWire
		if err := c.ShouldBindJSON(&wire); err != nil {
			c.JSON(400, gin.H{"error": "invalid wire envelope"})
			return
		}
		plain, resKey, kid, ch, err := openWireAndDeriveSession(db, wire)
		if err != nil {
			status := http.StatusUnauthorized
			if errors.Is(err, errReplayDetected) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		if ch.RequireAuth {
			if _, authErr := identity(c); authErr != nil {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "channel requires authenticated JWT"})
				return
			}
		}

		var inner TunnelInnerRequest
		if err := json.Unmarshal(plain, &inner); err != nil {
			c.JSON(400, gin.H{"error": "invalid decrypted inner request json"})
			return
		}
		if !isPathAllowedForChannel(inner.Path, ch.AllowedPrefixes) {
			c.JSON(http.StatusForbidden, gin.H{"error": "target path is not permitted by channel allowlist"})
			return
		}

		_ = db.Model(&CryptoChannelRow{}).Where("id = ?", ch.ID).
			UpdateColumn("req_count", gorm.Expr("req_count + 1")).Error

		innerResp, ferr := forwardInnerRequest(inner, c.GetHeader("Authorization"), c.GetHeader("Cookie"))
		if ferr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": ferr.Error()})
			return
		}
		respBytes, _ := json.Marshal(innerResp)
		outEnv, eerr := pfcrypto.EncryptAESGCM(resKey, kid, respBytes)
		if eerr != nil {
			c.JSON(500, gin.H{"error": eerr.Error()})
			return
		}
		c.Header(pfcrypto.HeaderEncrypted, "1")
		c.JSON(http.StatusOK, outEnv)
	})

	// 4. Inertia + Vue 3 管理后台
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		isAdmin := authErr == nil && claims != nil && claims.Role == "admin"
		tid := 0
		if claims != nil && !claims.IsSuperAdmin() {
			tid = claims.TenantId
		}
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"keys": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if !isAdmin {
					return []CryptoKeyRow{}, nil
				}
				var rows []CryptoKeyRow
				err := db.Where("tenant_id = ?", tid).Order("created_at DESC").Find(&rows).Error
				return rows, err
			}),
			"channels": pfinertia.LazyOnVisit(func(_ *gin.Context) (any, error) {
				if !isAdmin {
					return []CryptoChannelRow{}, nil
				}
				return listChannelsDecorated(db, tid)
			}),
		})
	})

	// 5. 管理员密钥与通道管理接口
	adminAPI := r.Group(mount + "/admin")
	{
		adminAPI.POST("/keys/rotate", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			// Restrict cluster-wide default key rotation to platform superadmin unless tenant explicitly scopes ?scope=tenant or ?tenantId=<own>
			scope := strings.ToLower(strings.TrimSpace(c.Query("scope")))
			tidQuery := strings.TrimSpace(c.Query("tenantId"))
			if !claims.IsSuperAdmin() && scope != "tenant" && tidQuery == "" {
				c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required for cluster-wide default key rotation"})
				return
			}
			tid, okT := resolveCryptoTenantID(c, claims)
			if !okT {
				return
			}
			if tid == 0 && !claims.IsSuperAdmin() {
				c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required for cluster-wide default key rotation"})
				return
			}
			row, rerr := rotateECDHKey(db, tid)
			if rerr != nil {
				c.JSON(500, gin.H{"error": rerr.Error()})
				return
			}
			c.JSON(200, gin.H{"key": row})
		})

		adminAPI.POST("/keys/:kid/revoke", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			kid := strings.TrimSpace(c.Param("kid"))
			var targetKey CryptoKeyRow
			if err := db.Where("kid = ?", kid).First(&targetKey).Error; err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "key not found"})
				return
			}
			if targetKey.TenantID == 0 && !claims.IsSuperAdmin() {
				c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required to revoke cluster-wide key"})
				return
			}
			if !claims.IsSuperAdmin() && targetKey.TenantID != claims.TenantId {
				c.JSON(http.StatusForbidden, gin.H{"error": "cannot revoke another tenant's key"})
				return
			}
			var activeCount int64
			_ = db.Model(&CryptoKeyRow{}).Where("tenant_id = ? AND status = ? AND kid <> ?", targetKey.TenantID, "active", kid).Count(&activeCount).Error
			if activeCount == 0 {
				c.JSON(400, gin.H{"error": "不能吊销唯一活跃主密钥，请先执行轮换生成新密钥"})
				return
			}
			if err := db.Model(&CryptoKeyRow{}).Where("tenant_id = ? AND kid = ?", targetKey.TenantID, kid).Update("status", "revoked").Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"ok": true})
		})

		adminAPI.PUT("/channels/:id", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			id := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if !slugRe.MatchString(id) {
				c.JSON(400, gin.H{"error": "invalid channel id (2-48 chars a-z0-9_-)"})
				return
			}
			if id == "default" && !claims.IsSuperAdmin() {
				c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required to mutate default cluster channel"})
				return
			}
			tid, okT := resolveCryptoTenantID(c, claims)
			if !okT {
				return
			}
			if id == "default" {
				tid = 0
			}
			var in struct {
				Name            string `json:"name"`
				Mode            string `json:"mode"`
				PSKSecret       string `json:"pskSecret"`
				AllowedPrefixes string `json:"allowedPrefixes"`
				MaxSkewSec      int    `json:"maxSkewSec"`
				RequireAuth     bool   `json:"requireAuth"`
				Enabled         bool   `json:"enabled"`
			}
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(400, gin.H{"error": err.Error()})
				return
			}
			mode := strings.ToLower(strings.TrimSpace(in.Mode))
			if mode != "ecdh" && mode != "psk" && mode != "both" {
				mode = "both"
			}
			skew := in.MaxSkewSec
			if skew <= 0 {
				skew = 300
			}
			prefixes := strings.TrimSpace(in.AllowedPrefixes)
			if prefixes == "" {
				prefixes = "/api/,/auth/"
			}

			var existing CryptoChannelRow
			exists := db.Where("id = ?", id).First(&existing).Error == nil
			if exists && existing.TenantID != tid && !claims.IsSuperAdmin() {
				c.JSON(http.StatusForbidden, gin.H{"error": "channel belongs to another tenant"})
				return
			}

			generatedPSK := ""
			encPSK := existing.PSKSecretEnc
			if custom := strings.TrimSpace(in.PSKSecret); custom != "" && !strings.HasPrefix(custom, "••") {
				var eerr error
				encPSK, eerr = encryptAtRest(db, []byte(custom))
				if eerr != nil {
					c.JSON(500, gin.H{"error": eerr.Error()})
					return
				}
			} else if encPSK == "" && (mode == "psk" || mode == "both") {
				generatedPSK = randomHexBytes(32)
				var eerr error
				encPSK, eerr = encryptAtRest(db, []byte(generatedPSK))
				if eerr != nil {
					c.JSON(500, gin.H{"error": eerr.Error()})
					return
				}
			}

			name := strings.TrimSpace(in.Name)
			if name == "" {
				if exists && existing.Name != "" {
					name = existing.Name
				} else {
					name = id
				}
			}

			row := CryptoChannelRow{
				ID:              id,
				TenantID:        tid,
				Name:            name,
				Mode:            mode,
				PSKSecretEnc:    encPSK,
				AllowedPrefixes: prefixes,
				MaxSkewSec:      skew,
				RequireAuth:     in.RequireAuth,
				Enabled:         in.Enabled,
				ReqCount:        existing.ReqCount,
				UpdatedAt:       time.Now(),
			}
			if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			row.HasPSK = encPSK != ""
			resp := gin.H{"channel": row}
			if generatedPSK != "" {
				resp["generatedPsk"] = generatedPSK
			}
			c.JSON(200, resp)
		})

		adminAPI.POST("/channels/:id/rotate-psk", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			id := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if id == "default" && !claims.IsSuperAdmin() {
				c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required to rotate default channel PSK"})
				return
			}
			tid, okT := resolveCryptoTenantID(c, claims)
			if !okT {
				return
			}
			var ch CryptoChannelRow
			q := db.Where("id = ?", id)
			if !claims.IsSuperAdmin() {
				q = q.Where("tenant_id = ?", tid)
			}
			if err := q.First(&ch).Error; err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
				return
			}
			newPSK := randomHexBytes(32)
			encPSK, err := encryptAtRest(db, []byte(newPSK))
			if err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			if err := db.Model(&CryptoChannelRow{}).Where("id = ? AND tenant_id = ?", ch.ID, ch.TenantID).
				Updates(map[string]any{"psk_secret_enc": encPSK, "updated_at": time.Now()}).Error; err != nil {
				c.JSON(500, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"id": id, "generatedPsk": newPSK})
		})

		adminAPI.DELETE("/channels/:id", func(c *gin.Context) {
			claims, ok := requireAdmin(c)
			if !ok {
				return
			}
			id := strings.ToLower(strings.TrimSpace(c.Param("id")))
			if id == "default" {
				c.JSON(400, gin.H{"error": "默认通道不可删除"})
				return
			}
			tid, okT := resolveCryptoTenantID(c, claims)
			if !okT {
				return
			}
			q := db.Where("id = ?", id)
			if !claims.IsSuperAdmin() {
				q = q.Where("tenant_id = ?", tid)
			}
			res := q.Delete(&CryptoChannelRow{})
			if res.Error != nil {
				c.JSON(500, gin.H{"error": res.Error.Error()})
				return
			}
			if res.RowsAffected == 0 {
				c.JSON(http.StatusNotFound, gin.H{"error": "channel not found"})
				return
			}
			c.JSON(200, gin.H{"ok": true})
		})
	}

	return r
}
