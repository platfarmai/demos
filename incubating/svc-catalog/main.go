// svc-catalog — 通用多租户商品目录、微元阶梯锁价与原子库存预占插件 (PlatFarm)。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/catalog"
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

// ── Startup & Database Bootstrap ────────────────────────────────────

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("CATALOG_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initCatalogDB(db); err != nil {
		log.Fatalf("init catalog db: %v", err)
	}

	pfc := pfclient.FromEnv()
	cfgProv := newCatalogConfigProvider(pfc)

	stopSweeper := startReservationSweeper(db, cfgProv)

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc, cfgProv)}
	go func() {
		log.Println("svc-catalog listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	stopSweeper()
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

func initCatalogDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

func startReservationSweeper(db *gorm.DB, cfgProv *CatalogConfigProvider) func() {
	stopCh := make(chan struct{})
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				_, _ = sweepExpiredReservations(context.Background(), db, 0, cfgProv.now().UTC())
			}
		}
	}()
	return func() { close(stopCh) }
}

// ── Auth & Normalization Helpers ────────────────────────────────────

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

func canOverrideTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	return claims.IsSuperAdmin() || (claims.TokenType == "service" && claims.CallerSvc == "")
}

func resolveTenantID(c *gin.Context, claims *pfauth.Claims, explicitTenantID int) int {
	if canOverrideTenant(claims) {
		if explicitTenantID > 0 {
			return explicitTenantID
		}
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n > 0 {
				return n
			}
		}
	}
	return effectiveTenantID(claims)
}

func probeCatalogCapabilities(ctx context.Context, pfc *pfclient.Client) map[string]bool {
	if pfc == nil {
		return map[string]bool{"pay": false, "io": false, "scout": false}
	}
	return map[string]bool{
		"pay":   pfc.IsCapabilityAvailable(ctx, "/api/pay"),
		"io":    pfc.IsCapabilityAvailable(ctx, "/api/io"),
		"scout": pfc.IsCapabilityAvailable(ctx, "/api/scout"),
	}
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

func requireWriteRole(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.TokenType == "service" || claims.Role == "admin" || claims.Role == "operator" {
		return claims, true
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
	return nil, false
}

func resolvePublicTenantID(c *gin.Context, explicitTenantID int) int {
	if claims, err := identity(c); err == nil && claims != nil {
		if !canOverrideTenant(claims) {
			return effectiveTenantID(claims)
		}
	}
	if explicitTenantID > 0 {
		return explicitTenantID
	}
	if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			return n
		}
	}
	return 1
}

func normalizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "_", "-")
	s = slugBadRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 80 {
		s = strings.Trim(s[:80], "-")
	}
	return s
}

func normalizeProductKind(k string) string {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "goods", "digital", "service", "bundle":
		return strings.ToLower(strings.TrimSpace(k))
	default:
		return "goods"
	}
}

func normalizeStatus(s, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "active", "draft", "archived":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return fallback
	}
}

func normalizeCurrency(cur string) string {
	c := strings.ToUpper(strings.TrimSpace(cur))
	if len(c) < 3 || len(c) > 6 {
		return "USD"
	}
	return c
}

func recordAuditBestEffort(ctx context.Context, pfc *pfclient.Client, claims *pfauth.Claims, action, target, detail string) {
	if pfc == nil {
		return
	}
	tid := effectiveTenantID(claims)
	actor := actorName(claims)
	go func() {
		aCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = pfc.AuditRecord(aCtx, pfclient.AuditEvent{
			TenantID: tid,
			Service:  "svc-catalog",
			Actor:    actor,
			Action:   action,
			Target:   target,
			Detail:   detail,
		})
	}()
}

// ── Repository Helpers ──────────────────────────────────────────────

func loadProductsWithDetails(ctx context.Context, db *gorm.DB, tenantID int, storeKey, kind, status, q string) ([]CatalogProduct, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	prodRepo := pform.NewTenantRepo[CatalogProduct](db)
	varRepo := pform.NewTenantRepo[CatalogVariant](db)
	tierRepo := pform.NewTenantRepo[CatalogPriceTier](db)

	products, err := prodRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
		if storeKey != "" {
			tx = tx.Where("store_key = ?", storeKey)
		}
		if kind != "" {
			tx = tx.Where("kind = ?", kind)
		}
		if status != "" {
			tx = tx.Where("status = ?", status)
		}
		if q != "" {
			like := "%" + strings.ToLower(q) + "%"
			tx = tx.Where("LOWER(name) LIKE ? OR LOWER(slug) LIKE ?", like, like)
		}
		return tx.Order("id DESC")
	})
	if err != nil {
		return nil, err
	}
	if len(products) == 0 {
		return products, nil
	}

	pids := make([]int64, len(products))
	for i := range products {
		pids[i] = products[i].ID
		products[i].Variants = []CatalogVariant{}
		products[i].Tiers = []CatalogPriceTier{}
	}

	variants, err := varRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
		tx = tx.Where("product_id IN ?", pids)
		if status == "active" {
			tx = tx.Where("status = ?", "active")
		}
		return tx.Order("sort_order ASC, id ASC")
	})
	if err != nil {
		return nil, err
	}

	tiers, err := tierRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("product_id IN ?", pids).Order("min_amount ASC")
	})
	if err != nil {
		return nil, err
	}

	prodByID := make(map[int64]*CatalogProduct, len(products))
	for i := range products {
		prodByID[products[i].ID] = &products[i]
	}
	for i := range variants {
		if p, ok := prodByID[variants[i].ProductID]; ok {
			hydrateVariant(&variants[i], p)
			p.Variants = append(p.Variants, variants[i])
		}
	}
	for i := range tiers {
		if p, ok := prodByID[tiers[i].ProductID]; ok {
			p.Tiers = append(p.Tiers, tiers[i])
		}
	}
	return products, nil
}

func replaceProductTiers(ctx context.Context, db *gorm.DB, tenantID int, productID int64, tiers []Tier) error {
	tctx := pform.WithTenantID(ctx, tenantID)
	return pform.Transaction(tctx, db, func(tx *gorm.DB) error {
		if err := tx.Where("tenant_id = ? AND product_id = ?", tenantID, productID).Delete(&CatalogPriceTier{}).Error; err != nil {
			return err
		}
		repo := pform.NewTenantRepo[CatalogPriceTier](tx)
		for _, t := range tiers {
			row := CatalogPriceTier{
				TenantID:    tenantID,
				ProductID:   productID,
				MinAmount:   t.MinAmount,
				DiscountBps: t.DiscountBps,
			}
			if err := repo.Create(tctx, &row); err != nil {
				return err
			}
		}
		return nil
	})
}

func toTierSlice(rows []CatalogPriceTier) []Tier {
	out := make([]Tier, len(rows))
	for i, r := range rows {
		out[i] = Tier{MinAmount: r.MinAmount, DiscountBps: r.DiscountBps}
	}
	return out
}

// ── HTTP Router & Inertia Console ───────────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client, cfgProv *CatalogConfigProvider) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	if cfgProv == nil {
		cfgProv = newCatalogConfigProvider(pfc)
	}

	prodRepo := pform.NewTenantRepo[CatalogProduct](db)
	varRepo := pform.NewTenantRepo[CatalogVariant](db)
	tierRepo := pform.NewTenantRepo[CatalogPriceTier](db)
	resRepo := pform.NewTenantRepo[CatalogReservation](db)
	ruleRepo := pform.NewTenantRepo[CatalogSyncRule](db)
	jobRepo := pform.NewTenantRepo[CatalogIOJob](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "商品目录与锁价引擎 · svc-catalog",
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
			"service":      "svc-catalog",
			"userId":       claims.UserId,
			"username":     claims.Username,
			"role":         claims.Role,
			"tenantId":     resolveTenantID(c, claims, 0),
			"svc":          claims.Svc,
			"capabilities": probeCatalogCapabilities(c.Request.Context(), pfc),
		})
	})

	// ── Public Catalog & Tamper-Proof Quote APIs ────────────────────

	r.GET(mount+"/public/items", func(c *gin.Context) {
		tid := resolvePublicTenantID(c, 0)
		storeKey := normalizeSlug(c.Query("storeKey"))
		kind := strings.TrimSpace(c.Query("kind"))
		q := strings.TrimSpace(c.Query("q"))
		items, lErr := loadProductsWithDetails(c.Request.Context(), db, tid, storeKey, kind, "active", q)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"tenantId": tid,
			"items":    items,
		})
	})

	r.GET(mount+"/public/items/:slug", func(c *gin.Context) {
		tid := resolvePublicTenantID(c, 0)
		storeKey := normalizeSlug(firstNonEmpty(c.Query("storeKey"), "default"))
		slug := normalizeSlug(c.Param("slug"))
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		prod, err := prodRepo.FirstWhere(tctx, "store_key = ? AND slug = ? AND status = ?", storeKey, slug, "active")
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		variants, _ := varRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			return tx.Where("product_id = ? AND status = ?", prod.ID, "active").Order("sort_order ASC, id ASC")
		})
		for i := range variants {
			hydrateVariant(&variants[i], prod)
		}
		tiers, _ := tierRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			return tx.Where("product_id = ?", prod.ID).Order("min_amount ASC")
		})
		prod.Variants = variants
		prod.Tiers = tiers
		c.JSON(http.StatusOK, gin.H{"item": prod})
	})

	r.POST(mount+"/public/quote", func(c *gin.Context) {
		var in struct {
			TenantID    int    `json:"tenantId"`
			StoreKey    string `json:"storeKey"`
			ProductSlug string `json:"productSlug"`
			VariantID   int64  `json:"variantId"`
			SKUKey      string `json:"skuKey"`
			Amount      int64  `json:"amount"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid quote request"})
			return
		}
		tid := resolvePublicTenantID(c, in.TenantID)
		tctx := pform.WithTenantID(c.Request.Context(), tid)

		var variant *CatalogVariant
		var product *CatalogProduct
		var err error

		if in.VariantID > 0 {
			variant, err = varRepo.Find(tctx, in.VariantID)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "variant not found"})
				return
			}
			product, err = prodRepo.Find(tctx, variant.ProductID)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
				return
			}
		} else {
			storeKey := normalizeSlug(firstNonEmpty(in.StoreKey, "default"))
			slug := normalizeSlug(in.ProductSlug)
			skuKey := normalizeSlug(in.SKUKey)
			if slug == "" || skuKey == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "variantId or (productSlug + skuKey) is required"})
				return
			}
			product, err = prodRepo.FirstWhere(tctx, "store_key = ? AND slug = ?", storeKey, slug)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
				return
			}
			variant, err = varRepo.FirstWhere(tctx, "product_id = ? AND sku_key = ?", product.ID, skuKey)
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "variant not found"})
				return
			}
		}

		if product.Status != "active" || variant.Status != "active" {
			c.JSON(http.StatusConflict, gin.H{"error": "item is not active for quoting"})
			return
		}
		if err := validateAmount(product.MinAmount, product.MaxAmount, product.StepAmount, in.Amount); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if in.Amount > variant.Available {
			c.JSON(http.StatusConflict, gin.H{
				"error":       errInsufficientStock.Error(),
				"available":   variant.Available,
				"sellableMax": sellableMax(product.MinAmount, product.MaxAmount, product.StepAmount, variant.Available),
			})
			return
		}

		tierRows, _ := tierRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			return tx.Where("product_id = ?", product.ID).Order("min_amount ASC")
		})
		tiers := toTierSlice(tierRows)

		price, err := computePrice(variant.UnitPriceMicros, in.Amount, tiers)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		signer, cfg, err := cfgProv.Signer(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		claims := QuoteClaims{
			TenantID:        tid,
			StoreKey:        product.StoreKey,
			ProductID:       product.ID,
			ProductSlug:     product.Slug,
			ProductName:     product.Name,
			VariantID:       variant.ID,
			SKUKey:          variant.SKUKey,
			VariantName:     variant.Name,
			Amount:          price.Amount,
			Currency:        product.Currency,
			UnitPriceMicros: price.UnitPriceMicros,
			SubtotalCents:   price.SubtotalCents,
			DiscountBps:     price.DiscountBps,
			DiscountCents:   price.DiscountCents,
			TotalCents:      price.TotalCents,
		}
		token, err := signer.issue(&claims)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		resp := gin.H{
			"quoteToken":       token,
			"claims":           claims,
			"price":            price,
			"unitPriceDecimal": formatMicros(price.UnitPriceMicros),
			"ttlSeconds":       int(cfg.QuoteTTL / time.Second),
			"expiresAt":        time.Unix(claims.ExpiresAt, 0).UTC().Format(time.RFC3339),
		}
		if nt, ok := nextTier(tiers, in.Amount); ok {
			resp["nextTier"] = nt
		}
		c.JSON(http.StatusOK, resp)
	})

	r.POST(mount+"/public/quote/verify", func(c *gin.Context) {
		var in struct {
			QuoteToken string `json:"quoteToken"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.QuoteToken) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "quoteToken is required"})
			return
		}
		signer, _, err := cfgProv.Signer(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		claims, err := signer.verify(strings.TrimSpace(in.QuoteToken))
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errQuoteExpired) {
				status = http.StatusGone
			}
			c.JSON(status, gin.H{"valid": false, "error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"valid":  true,
			"claims": claims,
		})
	})

	// ── Authenticated Product / Variant / Tier CRUD ─────────────────

	r.GET(mount+"/products", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		items, err := loadProductsWithDetails(
			c.Request.Context(),
			db,
			resolveTenantID(c, claims, 0),
			normalizeSlug(c.Query("storeKey")),
			strings.TrimSpace(c.Query("kind")),
			strings.TrimSpace(c.Query("status")),
			strings.TrimSpace(c.Query("q")),
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"products": items})
	})

	r.POST(mount+"/products", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		var in struct {
			StoreKey       string        `json:"storeKey"`
			Slug           string        `json:"slug"`
			Name           string        `json:"name"`
			Kind           string        `json:"kind"`
			UnitLabel      string        `json:"unitLabel"`
			UnitShort      string        `json:"unitShort"`
			Currency       string        `json:"currency"`
			MinAmount      int64         `json:"minAmount"`
			MaxAmount      int64         `json:"maxAmount"`
			StepAmount     int64         `json:"stepAmount"`
			ImageFileID    int64         `json:"imageFileId"`
			ImageURL       string        `json:"imageUrl"`
			SourceChannel  string        `json:"sourceChannel"`
			PriceAdjustBps *int          `json:"priceAdjustBps"`
			TiersLocked    bool          `json:"tiersLocked"`
			Status         string        `json:"status"`
			Meta           pform.RawJSON `json:"meta"`
			Tiers          []Tier        `json:"tiers"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid product payload"})
			return
		}
		name := strings.TrimSpace(in.Name)
		slug := normalizeSlug(firstNonEmpty(in.Slug, name))
		if name == "" || slug == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name and slug are required"})
			return
		}
		if in.PriceAdjustBps != nil {
			if err := validateAdjustBps(*in.PriceAdjustBps); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		}
		minAmt := in.MinAmount
		if minAmt < 1 {
			minAmt = 1
		}
		maxAmt := in.MaxAmount
		if maxAmt < minAmt {
			maxAmt = max(minAmt, int64(10000))
		}
		if maxAmt > maxAmountLimit {
			maxAmt = maxAmountLimit
		}
		stepAmt := in.StepAmount
		if stepAmt < 1 {
			stepAmt = 1
		}
		var validTiers []Tier
		if len(in.Tiers) > 0 {
			var tErr error
			validTiers, tErr = validateTiers(in.Tiers, maxAmt)
			if tErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": tErr.Error()})
				return
			}
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		now := cfgProv.now().UTC()
		prod := CatalogProduct{
			TenantID:       tid,
			StoreKey:       normalizeSlug(firstNonEmpty(in.StoreKey, "default")),
			Slug:           slug,
			Name:           name,
			Kind:           normalizeProductKind(in.Kind),
			UnitLabel:      firstNonEmpty(in.UnitLabel, "Unit"),
			UnitShort:      firstNonEmpty(in.UnitShort, "u"),
			Currency:       normalizeCurrency(in.Currency),
			MinAmount:      minAmt,
			MaxAmount:      maxAmt,
			StepAmount:     stepAmt,
			ImageFileID:    in.ImageFileID,
			ImageURL:       strings.TrimSpace(in.ImageURL),
			SourceChannel:  strings.TrimSpace(in.SourceChannel),
			PriceAdjustBps: in.PriceAdjustBps,
			TiersLocked:    in.TiersLocked,
			Status:         normalizeStatus(in.Status, "active"),
			MetaJSON:       ensureJSONObject(in.Meta),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := prodRepo.Create(tctx, &prod); err != nil {
			if pform.IsUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": "product slug already exists in this store"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if len(validTiers) > 0 {
			if err := replaceProductTiers(tctx, db, tid, prod.ID, validTiers); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		recordAuditBestEffort(c.Request.Context(), pfc, claims, "product.create", fmt.Sprintf("product:%d", prod.ID), prod.Slug)
		c.JSON(http.StatusCreated, gin.H{"product": prod})
	})

	r.PATCH(mount+"/products/:id", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		pid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || pid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid product id"})
			return
		}
		var in map[string]any
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid update payload"})
			return
		}
		updates := map[string]any{"updated_at": cfgProv.now().UTC()}
		if v, ok := in["name"].(string); ok && strings.TrimSpace(v) != "" {
			updates["name"] = strings.TrimSpace(v)
		}
		if v, ok := in["kind"].(string); ok {
			updates["kind"] = normalizeProductKind(v)
		}
		if v, ok := in["status"].(string); ok {
			updates["status"] = normalizeStatus(v, "active")
		}
		if v, ok := in["currency"].(string); ok {
			updates["currency"] = normalizeCurrency(v)
		}
		if v, ok := in["imageUrl"].(string); ok {
			updates["image_url"] = strings.TrimSpace(v)
		}
		if v, ok := in["imageFileId"]; ok {
			updates["image_file_id"] = asInt64(v)
		}
		if v, ok := in["tiersLocked"].(bool); ok {
			updates["tiers_locked"] = v
		}
		if v, ok := in["priceAdjustBps"]; ok {
			if v == nil {
				updates["price_adjust_bps"] = nil
			} else {
				bps := int(asInt64(v))
				if err := validateAdjustBps(bps); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
					return
				}
				updates["price_adjust_bps"] = bps
			}
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		if err := prodRepo.Updates(tctx, pid, updates); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		prod, _ := prodRepo.Find(tctx, pid)
		c.JSON(http.StatusOK, gin.H{"product": prod})
	})

	r.POST(mount+"/products/:id/variants", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		pid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || pid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid product id"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		prod, err := prodRepo.Find(tctx, pid)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
			return
		}

		var in struct {
			SKUKey           string `json:"skuKey"`
			Name             string `json:"name"`
			UnitPriceMicros  int64  `json:"unitPriceMicros"`
			UnitPriceDecimal string `json:"unitPriceDecimal"`
			PriceAdjustBps   *int   `json:"priceAdjustBps"`
			PriceLocked      bool   `json:"priceLocked"`
			Available        int64  `json:"available"`
			SourceExternalID string `json:"sourceExternalId"`
			Status           string `json:"status"`
			SortOrder        int    `json:"sortOrder"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid variant payload"})
			return
		}
		skuKey := normalizeSlug(firstNonEmpty(in.SKUKey, in.Name))
		if skuKey == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "skuKey or name is required"})
			return
		}
		micros := in.UnitPriceMicros
		if micros <= 0 && strings.TrimSpace(in.UnitPriceDecimal) != "" {
			micros, err = parseDecimalMicros(in.UnitPriceDecimal)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		}
		if micros < 1 || micros > maxUnitPriceMicros {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unitPriceMicros or unitPriceDecimal is required and must be positive"})
			return
		}
		if in.PriceAdjustBps != nil {
			if err := validateAdjustBps(*in.PriceAdjustBps); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		}
		if in.Available < 0 {
			in.Available = 0
		}

		now := cfgProv.now().UTC()
		v := CatalogVariant{
			TenantID:         tid,
			ProductID:        prod.ID,
			SKUKey:           skuKey,
			Name:             firstNonEmpty(in.Name, skuKey),
			UnitPriceMicros:  micros,
			SourceUnitMicros: micros,
			PriceAdjustBps:   in.PriceAdjustBps,
			PriceLocked:      in.PriceLocked,
			Available:        in.Available,
			SourceExternalID: strings.TrimSpace(in.SourceExternalID),
			Status:           normalizeStatus(in.Status, "active"),
			SortOrder:        in.SortOrder,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := varRepo.Create(tctx, &v); err != nil {
			if pform.IsUniqueViolation(err) {
				c.JSON(http.StatusConflict, gin.H{"error": "skuKey already exists for this product"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		hydrateVariant(&v, prod)
		c.JSON(http.StatusCreated, gin.H{"variant": v})
	})

	r.PATCH(mount+"/variants/:id", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		vid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || vid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid variant id"})
			return
		}
		var in map[string]any
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid variant update"})
			return
		}
		updates := map[string]any{"updated_at": cfgProv.now().UTC()}
		if v, ok := in["name"].(string); ok && strings.TrimSpace(v) != "" {
			updates["name"] = strings.TrimSpace(v)
		}
		if v, ok := in["unitPriceDecimal"].(string); ok && strings.TrimSpace(v) != "" {
			micros, pErr := parseDecimalMicros(v)
			if pErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": pErr.Error()})
				return
			}
			updates["unit_price_micros"] = micros
		} else if v, ok := in["unitPriceMicros"]; ok {
			micros := asInt64(v)
			if micros < 1 || micros > maxUnitPriceMicros {
				c.JSON(http.StatusBadRequest, gin.H{"error": "unitPriceMicros out of range"})
				return
			}
			updates["unit_price_micros"] = micros
		}
		if v, ok := in["priceLocked"].(bool); ok {
			updates["price_locked"] = v
		}
		if v, ok := in["available"]; ok {
			avail := asInt64(v)
			if avail < 0 {
				avail = 0
			}
			updates["available"] = avail
		}
		if v, ok := in["status"].(string); ok {
			updates["status"] = normalizeStatus(v, "active")
		}
		if v, ok := in["priceAdjustBps"]; ok {
			if v == nil {
				updates["price_adjust_bps"] = nil
			} else {
				bps := int(asInt64(v))
				if err := validateAdjustBps(bps); err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
					return
				}
				updates["price_adjust_bps"] = bps
			}
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		if err := varRepo.Updates(tctx, vid, updates); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "variant not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		v, _ := varRepo.Find(tctx, vid)
		if v != nil {
			p, _ := prodRepo.Find(tctx, v.ProductID)
			hydrateVariant(v, p)
		}
		c.JSON(http.StatusOK, gin.H{"variant": v})
	})

	r.PUT(mount+"/products/:id/tiers", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		pid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || pid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid product id"})
			return
		}
		var in struct {
			Tiers       []Tier `json:"tiers"`
			TiersLocked *bool  `json:"tiersLocked"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tiers payload"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		prod, err := prodRepo.Find(tctx, pid)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "product not found"})
			return
		}
		validTiers, err := validateTiers(in.Tiers, prod.MaxAmount)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := replaceProductTiers(tctx, db, tid, prod.ID, validTiers); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if in.TiersLocked != nil {
			_ = prodRepo.Updates(tctx, prod.ID, map[string]any{
				"tiers_locked": *in.TiersLocked,
				"updated_at":   cfgProv.now().UTC(),
			})
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "tiers": validTiers})
	})

	// ── Stock Reservation, Release, Commit & svc-pay Checkout ───────

	r.GET(mount+"/reservations", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), resolveTenantID(c, claims, 0))
		items, err := resRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			if st := strings.TrimSpace(c.Query("status")); st != "" {
				tx = tx.Where("status = ?", st)
			}
			return tx.Order("id DESC").Limit(100)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"reservations": items})
	})

	r.POST(mount+"/reservations", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in ReserveRequest
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.QuoteToken) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "quoteToken is required"})
			return
		}
		expectedTID := effectiveTenantID(claims)
		if canOverrideTenant(claims) {
			if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
				if n, nErr := strconv.Atoi(q); nErr == nil && n > 0 {
					expectedTID = n
				}
			} else {
				expectedTID = 0 // superadmin or non-OBO service token without tenant pin trusts signed quote's tid
			}
		}
		ctx := requestContextWithOBO(c, claims)
		res, status, err := reserveAndMaybeCheckout(ctx, db, pfc, cfgProv, in, expectedTID)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, claims, "reservation.create", fmt.Sprintf("reservation:%d", res.Reservation.ID), res.Reservation.QuoteID)
		c.JSON(status, res)
	})

	// Dedicated checkout route matching MCP tool catalog.checkout_quote
	r.POST(mount+"/checkout", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in ReserveRequest
		if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.QuoteToken) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "quoteToken is required"})
			return
		}
		in.Checkout = true
		expectedTID := effectiveTenantID(claims)
		if canOverrideTenant(claims) {
			if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
				if n, nErr := strconv.Atoi(q); nErr == nil && n > 0 {
					expectedTID = n
				}
			} else {
				expectedTID = 0
			}
		}
		ctx := requestContextWithOBO(c, claims)
		res, status, err := reserveAndMaybeCheckout(ctx, db, pfc, cfgProv, in, expectedTID)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, claims, "checkout.create", fmt.Sprintf("reservation:%d", res.Reservation.ID), res.Reservation.PayOrderNo)
		c.JSON(status, res)
	})

	r.POST(mount+"/reservations/:id/release", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		rid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || rid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reservation id"})
			return
		}
		updated, err := releaseReservationByID(c.Request.Context(), db, effectiveTenantID(claims), rid, cfgProv.now().UTC())
		if err != nil {
			switch {
			case pform.IsNotFound(err):
				c.JSON(http.StatusNotFound, gin.H{"error": "reservation not found"})
			case errors.Is(err, errReservationState):
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "reservation": updated})
	})

	r.POST(mount+"/reservations/:id/commit", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		rid, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || rid < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid reservation id"})
			return
		}
		updated, err := commitReservationByID(c.Request.Context(), db, effectiveTenantID(claims), rid, cfgProv.now().UTC())
		if err != nil {
			switch {
			case pform.IsNotFound(err):
				c.JSON(http.StatusNotFound, gin.H{"error": "reservation not found"})
			case errors.Is(err, errReservationState):
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "reservation": updated})
	})

	r.POST(mount+"/reservations/sweep-expired", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		count, err := sweepExpiredReservations(c.Request.Context(), db, effectiveTenantID(claims), cfgProv.now().UTC())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "releasedCount": count})
	})

	// ── Sync Rules & Scout Ingest ───────────────────────────────────

	r.GET(mount+"/sync-rules", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		rules, err := ruleRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			return tx.Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"rules": rules})
	})

	r.PUT(mount+"/sync-rules", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		var in struct {
			StoreKey       string `json:"storeKey"`
			SourceChannel  string `json:"sourceChannel"`
			PriceAdjustBps int    `json:"priceAdjustBps"`
			DefaultStock   int64  `json:"defaultStock"`
			Enabled        *bool  `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sync rule payload"})
			return
		}
		channel := strings.TrimSpace(in.SourceChannel)
		if channel == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sourceChannel is required"})
			return
		}
		if err := validateAdjustBps(in.PriceAdjustBps); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		if in.DefaultStock < 0 {
			in.DefaultStock = 0
		}
		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()
		rule := CatalogSyncRule{
			TenantID:       tid,
			StoreKey:       normalizeSlug(firstNonEmpty(in.StoreKey, "default")),
			SourceChannel:  channel,
			PriceAdjustBps: in.PriceAdjustBps,
			DefaultStock:   in.DefaultStock,
			Enabled:        enabled,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		err := db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "store_key"}, {Name: "source_channel"}},
			DoUpdates: clause.Assignments(map[string]any{
				"price_adjust_bps": rule.PriceAdjustBps,
				"default_stock":    rule.DefaultStock,
				"enabled":          rule.Enabled,
				"updated_at":       now,
			}),
		}).Create(&rule).Error
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"rule": rule})
	})

	// Public-routed svc-pay payment completion webhook: commits stock reservation permanently upon payment
	r.POST(mount+"/webhooks/pay", func(c *gin.Context) {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read body failed"})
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
				c.GetHeader("X-PF-Pay-Signature"),
				c.GetHeader("X-PF-Webhook-Secret"),
				c.GetHeader("X-Catalog-Signature"),
				c.GetHeader("X-Pay-Signature"),
			}
			secrets := []string{
				os.Getenv("CATALOG_PAY_WEBHOOK_SECRET"),
				os.Getenv("PAY_WEBHOOK_SECRET"),
			}
			for _, sec := range secrets {
				if strings.TrimSpace(sec) == "" {
					continue
				}
				for _, hdr := range headers {
					if strings.TrimSpace(hdr) != "" && verifyCatalogPayWebhookSecret(sec, hdr, raw) {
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
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized payment webhook"})
			return
		}

		var in PayWebhookPayload
		if err := json.Unmarshal(raw, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid webhook JSON payload"})
			return
		}
		effState := strings.ToLower(firstNonEmpty(in.State, in.Status))
		if effState == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing payment state/status"})
			return
		}
		if effState != "success" && effState != "paid" && effState != "succeeded" && effState != "completed" {
			c.JSON(http.StatusOK, gin.H{"ok": true, "ignored": true})
			return
		}

		committed, dup, cErr := commitReservationFromPayWebhook(c.Request.Context(), db, cfgProv.now().UTC(), in)
		if cErr != nil {
			switch {
			case errors.Is(cErr, errReservationNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": cErr.Error()})
			case errors.Is(cErr, errPayAmountMismatch):
				c.JSON(http.StatusBadRequest, gin.H{"error": cErr.Error()})
			case errors.Is(cErr, errReservationState):
				c.JSON(http.StatusConflict, gin.H{"error": cErr.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			}
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":          true,
			"duplicate":   dup,
			"reservation": committed,
		})
	})

	// Public-routed webhook ingest (guarded by JWT OR HMAC/shared ingest_secret from svc-config)
	r.POST(mount+"/webhooks/ingest", func(c *gin.Context) {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read body failed"})
			return
		}
		claims, authErr := identity(c)
		cfg := cfgProv.Get(c.Request.Context())
		if authErr != nil || claims == nil {
			if !verifyIngestSignature(raw, c.GetHeader("X-Catalog-Signature"), c.GetHeader("X-Ingest-Secret"), cfg.IngestSecret) {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid ingest authentication or signature"})
				return
			}
		} else if !canOverrideTenant(claims) && claims.Role != "admin" && claims.Role != "operator" {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin or operator role required"})
			return
		}

		var in IngestBatchRequest
		if err := json.Unmarshal(raw, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid ingest JSON payload"})
			return
		}
		tid := in.TenantID
		if claims != nil && !canOverrideTenant(claims) {
			tid = effectiveTenantID(claims)
		}
		if tid <= 0 {
			tid = 1
		}

		ctx := requestContextWithOBO(c, claims)
		summary, err := ingestCatalogBatch(ctx, db, pfc, cfgProv, tid, in)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "summary": summary})
	})

	r.POST(mount+"/sync/from-scout", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		var in SyncFromScoutRequest
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid scout sync payload"})
			return
		}
		ctx := requestContextWithOBO(c, claims)
		summary, job, err := syncFromScout(ctx, db, pfc, cfgProv, effectiveTenantID(claims), in)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "summary": summary, "job": job})
	})

	// ── File Import / Export & Direct Batch Upsert (svc-io + svc-file) ─

	r.GET(mount+"/io/jobs", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		jobs, err := jobRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
			return tx.Order("id DESC").Limit(100)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"jobs": jobs})
	})

	r.POST(mount+"/io/import", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		var in struct {
			SourceFileID  int64  `json:"sourceFileId"`
			Format        string `json:"format"`
			StoreKey      string `json:"storeKey"`
			Filename      string `json:"filename"`
			RawContentB64 string `json:"rawContentB64"`
			ProfileCode   string `json:"profileCode"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid io import payload"})
			return
		}
		format := strings.ToLower(strings.TrimSpace(in.Format))
		if format == "" {
			format = "xlsx"
		}
		storeKey := normalizeSlug(firstNonEmpty(in.StoreKey, "default"))
		targetWebhook := fmt.Sprintf("%s/io/batch-upsert?storeKey=%s", mount, storeKey)

		ctx := requestContextWithOBO(c, claims)
		var ioResp struct {
			TaskID       int64  `json:"taskId"`
			SourceFileID int64  `json:"sourceFileId"`
			Status       string `json:"status"`
		}
		if err := pfc.DoJSON(ctx, http.MethodPost, "/api/io/imports", map[string]any{
			"profileCode":   firstNonEmpty(in.ProfileCode, "catalog_items"),
			"sourceFileId":  in.SourceFileID,
			"format":        format,
			"targetWebhook": targetWebhook,
			"filename":      strings.TrimSpace(in.Filename),
			"rawContentB64": in.RawContentB64,
		}, &ioResp); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("svc-io import failed: %v", err)})
			return
		}

		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()
		sumBytes, _ := json.Marshal(map[string]any{
			"format":        format,
			"storeKey":      storeKey,
			"targetWebhook": targetWebhook,
		})
		job := CatalogIOJob{
			TenantID:       tid,
			Kind:           "import",
			ExternalTaskID: ioResp.TaskID,
			FileID:         ioResp.SourceFileID,
			Status:         firstNonEmpty(ioResp.Status, "pending"),
			SummaryJSON:    pform.RawJSON(sumBytes),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		_ = jobRepo.Create(pform.WithTenantID(c.Request.Context(), tid), &job)
		c.JSON(http.StatusAccepted, gin.H{"ok": true, "job": job, "ioTaskId": ioResp.TaskID})
	})

	r.POST(mount+"/io/export", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		var in struct {
			Format      string `json:"format"`
			StoreKey    string `json:"storeKey"`
			Filename    string `json:"filename"`
			ProfileCode string `json:"profileCode"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid io export payload"})
			return
		}
		format := strings.ToLower(strings.TrimSpace(in.Format))
		if format == "" {
			format = "xlsx"
		}
		sourcePath := mount + "/io/export-source"
		if sk := normalizeSlug(in.StoreKey); sk != "" {
			sourcePath += "?storeKey=" + sk
		}
		filename := strings.TrimSpace(in.Filename)
		if filename == "" {
			filename = fmt.Sprintf("catalog-export.%s", format)
		}

		ctx := requestContextWithOBO(c, claims)
		var ioResp struct {
			TaskID       int64  `json:"taskId"`
			ResultFileID int64  `json:"resultFileId"`
			Status       string `json:"status"`
		}
		if err := pfc.DoJSON(ctx, http.MethodPost, "/api/io/exports", map[string]any{
			"profileCode": strings.TrimSpace(in.ProfileCode),
			"format":      format,
			"sourcePath":  sourcePath,
			"filename":    filename,
		}, &ioResp); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("svc-io export failed: %v", err)})
			return
		}

		tid := effectiveTenantID(claims)
		now := cfgProv.now().UTC()
		sumBytes, _ := json.Marshal(map[string]any{
			"format":     format,
			"sourcePath": sourcePath,
			"filename":   filename,
		})
		job := CatalogIOJob{
			TenantID:       tid,
			Kind:           "export",
			ExternalTaskID: ioResp.TaskID,
			FileID:         ioResp.ResultFileID,
			Status:         firstNonEmpty(ioResp.Status, "pending"),
			SummaryJSON:    pform.RawJSON(sumBytes),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		_ = jobRepo.Create(pform.WithTenantID(c.Request.Context(), tid), &job)
		c.JSON(http.StatusAccepted, gin.H{"ok": true, "job": job, "ioTaskId": ioResp.TaskID})
	})

	// Flat JSON source consumed by svc-io export pipeline
	r.GET(mount+"/io/export-source", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		products, err := loadProductsWithDetails(c.Request.Context(), db, effectiveTenantID(claims), normalizeSlug(c.Query("storeKey")), "", "", "")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		rows := make([]map[string]any, 0)
		for _, p := range products {
			for _, v := range p.Variants {
				rows = append(rows, map[string]any{
					"storeKey":         p.StoreKey,
					"slug":             p.Slug,
					"productName":      p.Name,
					"kind":             p.Kind,
					"currency":         p.Currency,
					"skuKey":           v.SKUKey,
					"variantName":      v.Name,
					"unitPriceDecimal": formatMicros(v.UnitPriceMicros),
					"unitPriceMicros":  v.UnitPriceMicros,
					"available":        v.Available,
					"priceLocked":      v.PriceLocked,
					"status":           v.Status,
				})
			}
		}
		c.JSON(http.StatusOK, gin.H{"items": rows})
	})

	// Direct batch JSON/CSV upsert endpoint (callable by svc-io import webhook or Admin Console)
	r.POST(mount+"/io/batch-upsert", func(c *gin.Context) {
		claims, ok := requireWriteRole(c)
		if !ok {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "read body failed"})
			return
		}

		storeKey := normalizeSlug(c.Query("storeKey"))
		var rows []BatchUpsertRow
		ct := strings.ToLower(c.GetHeader("Content-Type"))
		if strings.Contains(ct, "text/csv") {
			rows, err = parseBatchUpsertCSV(raw)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		} else {
			var payload struct {
				StoreKey string           `json:"storeKey"`
				CSV      string           `json:"csv"`
				Rows     []BatchUpsertRow `json:"rows"`
				Records  []BatchUpsertRow `json:"records"`
				Items    []BatchUpsertRow `json:"items"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid batch upsert payload"})
				return
			}
			if payload.StoreKey != "" {
				storeKey = normalizeSlug(payload.StoreKey)
			}
			switch {
			case strings.TrimSpace(payload.CSV) != "":
				rows, err = parseBatchUpsertCSV([]byte(payload.CSV))
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
					return
				}
			case len(payload.Rows) > 0:
				rows = payload.Rows
			case len(payload.Records) > 0:
				rows = payload.Records
			default:
				rows = payload.Items
			}
		}
		if len(rows) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "at least one row is required"})
			return
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		summary, err := upsertBatchRows(ctx, db, pfc, cfgProv, tid, storeKey, rows)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		now := cfgProv.now().UTC()
		sumBytes, _ := json.Marshal(summary)
		job := CatalogIOJob{
			TenantID:    tid,
			Kind:        "import",
			Status:      "succeeded",
			SummaryJSON: pform.RawJSON(sumBytes),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		_ = jobRepo.Create(pform.WithTenantID(c.Request.Context(), tid), &job)
		c.JSON(http.StatusOK, gin.H{"ok": true, "summary": summary, "job": job})
	})

	// Runtime config diagnostics (non-sensitive fields only)
	r.GET(mount+"/config/status", func(c *gin.Context) {
		if _, ok := requireAuth(c); !ok {
			return
		}
		cfg := cfgProv.Get(c.Request.Context())
		c.JSON(http.StatusOK, gin.H{
			"source":           cfg.Source,
			"configVersion":    cfg.ConfigVersion,
			"quoteTtlSeconds":  int(cfg.QuoteTTL / time.Second),
			"defaultMarkupBps": cfg.DefaultMarkupBps,
			"ingestSecretSet":  cfg.IngestSecret != "",
		})
	})

	// ── Inertia Vue 3 + pf-ui Admin Console ─────────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		tctx := pform.WithTenantID(c.Request.Context(), tid)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"capabilities": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return probeCatalogCapabilities(ctx.Request.Context(), pfc), nil
			}),
			"products": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return loadProductsWithDetails(ctx.Request.Context(), db, tid, "", "", "", "")
			}),
			"reservations": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return resRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
					return tx.Order("id DESC").Limit(50)
				})
			}),
			"syncRules": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return ruleRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
					return tx.Order("id DESC")
				})
			}),
			"ioJobs": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return jobRepo.All(tctx, func(tx *gorm.DB) *gorm.DB {
					return tx.Order("id DESC").Limit(50)
				})
			}),
			"runtimeConfig": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				cfg := cfgProv.Get(ctx.Request.Context())
				return map[string]any{
					"source":           cfg.Source,
					"configVersion":    cfg.ConfigVersion,
					"quoteTtlSeconds":  int(cfg.QuoteTTL / time.Second),
					"defaultMarkupBps": cfg.DefaultMarkupBps,
					"ingestSecretSet":  cfg.IngestSecret != "",
				}, nil
			}),
		})
	})

	return r
}
