// svc-dex — 100% 非托管多链 DEX 聚合路由与 EIP-712 免 Gas 链下签名订单簿插件。
package main

import (
	"context"
	"embed"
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
	mount         = "/api/dex"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

// ── GORM Domain Models ──────────────────────────────────────────────

type DexPool struct {
	ID            int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID      int       `gorm:"column:tenant_id" json:"tenantId"`
	ChainID       int       `gorm:"column:chain_id" json:"chainId"`
	Chain         string    `gorm:"column:chain" json:"chain"`
	DexName       string    `gorm:"column:dex_name" json:"dexName"`
	RouterAddress string    `gorm:"column:router_address" json:"routerAddress"`
	PoolAddress   string    `gorm:"column:pool_address" json:"poolAddress"`
	TokenA        string    `gorm:"column:token_a" json:"tokenA"`
	SymbolA       string    `gorm:"column:symbol_a" json:"symbolA"`
	DecimalsA     int       `gorm:"column:decimals_a" json:"decimalsA"`
	ReserveA      string    `gorm:"column:reserve_a" json:"reserveA"`
	TokenB        string    `gorm:"column:token_b" json:"tokenB"`
	SymbolB       string    `gorm:"column:symbol_b" json:"symbolB"`
	DecimalsB     int       `gorm:"column:decimals_b" json:"decimalsB"`
	ReserveB      string    `gorm:"column:reserve_b" json:"reserveB"`
	FeeBps        int       `gorm:"column:fee_bps" json:"feeBps"`
	Allowlisted   bool      `gorm:"column:allowlisted" json:"allowlisted"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt     time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (DexPool) TableName() string {
	return pform.TableName("dex_pools")
}

type DexOrder struct {
	ID                int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID          int       `gorm:"column:tenant_id" json:"tenantId"`
	OrderHash         string    `gorm:"column:order_hash" json:"orderHash"`
	Chain             string    `gorm:"column:chain" json:"chain"`
	ChainID           int       `gorm:"column:chain_id" json:"chainId"`
	VerifyingContract string    `gorm:"column:verifying_contract" json:"verifyingContract"`
	Maker             string    `gorm:"column:maker" json:"maker"`
	Taker             string    `gorm:"column:taker" json:"taker"`
	AssetKind         string    `gorm:"column:asset_kind" json:"assetKind"`
	SellToken         string    `gorm:"column:sell_token" json:"sellToken"`
	SellSymbol        string    `gorm:"column:sell_symbol" json:"sellSymbol"`
	SellTokenID       string    `gorm:"column:sell_token_id" json:"sellTokenId"`
	SellAmount        string    `gorm:"column:sell_amount" json:"sellAmount"`
	BuyToken          string    `gorm:"column:buy_token" json:"buyToken"`
	BuySymbol         string    `gorm:"column:buy_symbol" json:"buySymbol"`
	BuyAmount         string    `gorm:"column:buy_amount" json:"buyAmount"`
	Salt              string    `gorm:"column:salt" json:"salt"`
	Expiry            int64     `gorm:"column:expiry" json:"expiry"`
	FeeBps            int       `gorm:"column:fee_bps" json:"feeBps"`
	Signature         string    `gorm:"column:signature" json:"signature"`
	Status            string    `gorm:"column:status" json:"status"`
	CreatedByUserID   int       `gorm:"column:created_by_user_id" json:"createdByUserId"`
	CreatedAt         time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt         time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (DexOrder) TableName() string {
	return pform.TableName("dex_orders")
}

type DexFill struct {
	ID               int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID         int       `gorm:"column:tenant_id" json:"tenantId"`
	FillUID          string    `gorm:"column:fill_uid" json:"fillUid"`
	OrderID          int64     `gorm:"column:order_id" json:"orderId"`
	OrderHash        string    `gorm:"column:order_hash" json:"orderHash"`
	Maker            string    `gorm:"column:maker" json:"maker"`
	Taker            string    `gorm:"column:taker" json:"taker"`
	TakerUserID      int       `gorm:"column:taker_user_id" json:"takerUserId"`
	SettlementTo     string    `gorm:"column:settlement_to" json:"settlementTo"`
	UnsignedCalldata string    `gorm:"column:unsigned_calldata" json:"unsignedCalldata"`
	TxHash           string    `gorm:"column:tx_hash" json:"txHash"`
	Status           string    `gorm:"column:status" json:"status"`
	ExpiresAt        time.Time `gorm:"column:expires_at" json:"expiresAt"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt        time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (DexFill) TableName() string {
	return pform.TableName("dex_fills")
}

type DexConfig struct {
	TenantID          int       `gorm:"column:tenant_id;primaryKey" json:"tenantId"`
	PartnerFeeBps     int       `gorm:"column:partner_fee_bps" json:"partnerFeeBps"`
	FeeRecipient      string    `gorm:"column:fee_recipient" json:"feeRecipient"`
	SettlementContract string   `gorm:"column:settlement_contract" json:"settlementContract"`
	MaxSlippageBps    int       `gorm:"column:max_slippage_bps" json:"maxSlippageBps"`
	MaxPriceImpactBps int       `gorm:"column:max_price_impact_bps" json:"maxPriceImpactBps"`
	UpdatedAt         time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (DexConfig) TableName() string {
	return pform.TableName("dex_configs")
}

// ── Startup & Seed Bootstrap ────────────────────────────────────────

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("DEX_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initDexDB(db); err != nil {
		log.Fatalf("init dex db: %v", err)
	}

	pfc := pfclient.FromEnv()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc)}
	go func() {
		log.Println("svc-dex listening on :8080")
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

func initDexDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return ensureTenantSeedPools(context.Background(), db, 1)
}

func defaultSeedPoolsForTenant(tenantID int) []DexPool {
	now := time.Now().UTC()
	return []DexPool{
		{
			TenantID:      tenantID,
			ChainID:       1,
			Chain:         "ethereum",
			DexName:       "UniswapV3",
			RouterAddress: "0xE592427A0AEce92De3Edee1F18E0157C05861564",
			PoolAddress:   "0x88e6A0c2dDD26FEEb64F039a2c41296FcB3f5640",
			TokenA:        "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2",
			SymbolA:       "ETH",
			DecimalsA:     18,
			ReserveA:      "5000000000000000000000", // 5,000 ETH
			TokenB:        "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",
			SymbolB:       "USDC",
			DecimalsB:     6,
			ReserveB:      "16000000000000", // 16,000,000 USDC
			FeeBps:        5,
			Allowlisted:   true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		{
			TenantID:      tenantID,
			ChainID:       1,
			Chain:         "ethereum",
			DexName:       "PancakeSwap",
			RouterAddress: "0xEfF92A263d31888d860bD50809A8D171709b7b1c",
			PoolAddress:   "0x2E8135bE71230c6B1B4045696d41C09Db0414226",
			TokenA:        "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2",
			SymbolA:       "ETH",
			DecimalsA:     18,
			ReserveA:      "1200000000000000000000", // 1,200 ETH
			TokenB:        "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",
			SymbolB:       "USDC",
			DecimalsB:     6,
			ReserveB:      "3816000000000", // 3,816,000 USDC
			FeeBps:        25,
			Allowlisted:   true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		{
			TenantID:      tenantID,
			ChainID:       1,
			Chain:         "ethereum",
			DexName:       "UniswapV3",
			RouterAddress: "0xE592427A0AEce92De3Edee1F18E0157C05861564",
			PoolAddress:   "0x99ac8cA7087fA4A2A1FB6357269965A2014ABc35",
			TokenA:        "0x2260FAC5E5542a773Aa44fBCfeDf7C193bc2C599",
			SymbolA:       "WBTC",
			DecimalsA:     8,
			ReserveA:      "25000000000", // 250 WBTC
			TokenB:        "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",
			SymbolB:       "USDC",
			DecimalsB:     6,
			ReserveB:      "24000000000000", // 24,000,000 USDC
			FeeBps:        30,
			Allowlisted:   true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		{
			TenantID:      tenantID,
			ChainID:       8453,
			Chain:         "base",
			DexName:       "Aerodrome",
			RouterAddress: "0xcF77a3Ba9A5CA399B7c97c74d54e5b1Beb874E43",
			PoolAddress:   "0xcDAC0d6c6C59727a65F871236188350531885C43",
			TokenA:        "0x4200000000000000000000000000000000000006",
			SymbolA:       "ETH",
			DecimalsA:     18,
			ReserveA:      "3200000000000000000000", // 3,200 ETH
			TokenB:        "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913",
			SymbolB:       "USDC",
			DecimalsB:     6,
			ReserveB:      "10240000000000", // 10,240,000 USDC
			FeeBps:        5,
			Allowlisted:   true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		{
			TenantID:      tenantID,
			ChainID:       101,
			Chain:         "solana",
			DexName:       "Raydium",
			RouterAddress: "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8",
			PoolAddress:   "58oQChx4yWmvKdwLLZzBi4ChoCc2fqCUWBkwMihLYQo2",
			TokenA:        "So11111111111111111111111111111111111111112",
			SymbolA:       "SOL",
			DecimalsA:     9,
			ReserveA:      "85000000000000", // 85,000 SOL
			TokenB:        "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
			SymbolB:       "USDC",
			DecimalsB:     6,
			ReserveB:      "17850000000000", // 17,850,000 USDC
			FeeBps:        25,
			Allowlisted:   true,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
	}
}

func ensureTenantSeedPools(ctx context.Context, db *gorm.DB, tenantID int) error {
	if tenantID <= 0 {
		tenantID = 1
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	q, err := pform.NewTenantRepo[DexPool](db).Query(tctx)
	if err != nil {
		return err
	}
	var cnt int64
	if err := q.Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return nil
	}
	for _, p := range defaultSeedPoolsForTenant(tenantID) {
		if err := db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain_id"}, {Name: "pool_address"}},
			DoNothing: true,
		}).Create(&p).Error; err != nil {
			return err
		}
	}
	return nil
}

func loadTenantPools(ctx context.Context, db *gorm.DB, tenantID int) ([]DexPool, error) {
	if err := ensureTenantSeedPools(ctx, db, tenantID); err != nil {
		return nil, err
	}
	tctx := pform.WithTenantID(ctx, tenantID)
	return pform.NewTenantRepo[DexPool](db).All(tctx, func(q *gorm.DB) *gorm.DB {
		return q.Order("chain_id ASC, id ASC")
	})
}

func loadTenantConfig(ctx context.Context, db *gorm.DB, tenantID int) DexConfig {
	defaultFee := 15
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DEX_PARTNER_FEE_BPS"))); err == nil && v >= 0 && v <= 500 {
		defaultFee = v
	}
	defaultContract := defaultEVMVerifyingContract
	if v := strings.TrimSpace(os.Getenv("DEX_SETTLEMENT_CONTRACT")); v != "" {
		if cs, err := eip55Checksum(v); err == nil {
			defaultContract = cs
		}
	}
	cfg := DexConfig{
		TenantID:           tenantID,
		PartnerFeeBps:      defaultFee,
		FeeRecipient:       "0x000000000000000000000000000000000000dEaD",
		SettlementContract: defaultContract,
		MaxSlippageBps:     500,
		MaxPriceImpactBps:  1000,
	}
	var stored DexConfig
	if err := db.WithContext(ctx).Where("tenant_id = ?", tenantID).First(&stored).Error; err == nil {
		if stored.MaxSlippageBps <= 0 || stored.MaxSlippageBps > 500 {
			stored.MaxSlippageBps = 500
		}
		if stored.MaxPriceImpactBps <= 0 {
			stored.MaxPriceImpactBps = 1000
		}
		if stored.SettlementContract == "" {
			stored.SettlementContract = defaultContract
		}
		return stored
	}
	return cfg
}

// ── Auth, Scope & Context Helpers ───────────────────────────────────

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func hasRequiredScope(claims *pfauth.Claims, accepted ...string) bool {
	if claims == nil {
		return false
	}
	if claims.TokenType == "access" {
		return true
	}
	if len(claims.Scopes) == 0 {
		return claims.TokenType == "service"
	}
	for _, granted := range claims.Scopes {
		g := strings.TrimSpace(granted)
		if g == "*" || g == "svc-dex" || g == "svc-dex:*" {
			return true
		}
		for _, want := range accepted {
			if g == want || g == "svc-dex:"+want {
				return true
			}
		}
	}
	return false
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireScope(c *gin.Context, scopes ...string) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if !hasRequiredScope(claims, scopes...) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error":          "insufficient_scope",
			"requiredScopes": scopes,
		})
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

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

func canOverrideTenant(claims *pfauth.Claims) bool {
	return claims != nil && claims.IsSuperAdmin()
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

func requestContextWithTrace(c *gin.Context, claims *pfauth.Claims) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		ctx = pfclient.WithUserToken(ctx, obo)
	} else if claims != nil && claims.TokenType == "access" {
		authz := strings.TrimSpace(c.GetHeader("Authorization"))
		if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			ctx = pfclient.WithUserToken(ctx, strings.TrimSpace(authz[7:]))
		} else if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			ctx = pfclient.WithUserToken(ctx, strings.TrimSpace(ck))
		}
	}
	return ctx
}

type BoundWalletView struct {
	Address     string `json:"address"`
	ChainFamily string `json:"chainFamily"`
	Provider    string `json:"provider,omitempty"`
}

func fetchBoundWallets(ctx context.Context, pfc *pfclient.Client, userID int) []BoundWalletView {
	out := []BoundWalletView{}
	if pfc == nil || userID <= 0 {
		return out
	}
	uCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	extList, err := pfc.UserIdentities(uCtx)
	if err != nil || len(extList) == 0 {
		return out
	}
	seen := make(map[string]bool, len(extList))
	for _, ext := range extList {
		if ext.UserID > 0 && ext.UserID != userID {
			continue
		}
		prov := strings.ToLower(strings.TrimSpace(ext.Provider))
		switch prov {
		case "google", "discord", "github", "wechat", "feishu", "lark", "oidc", "oauth2", "password", "email":
			continue
		}
		rawAddr := strings.TrimSpace(ext.ExternalID)
		if rawAddr == "" {
			continue
		}
		if strings.Contains(rawAddr, ":") {
			parts := strings.Split(rawAddr, ":")
			rawAddr = strings.TrimSpace(parts[len(parts)-1])
		}
		if cs, csErr := eip55Checksum(rawAddr); csErr == nil {
			k := "evm:" + strings.ToLower(cs)
			if !seen[k] {
				seen[k] = true
				out = append(out, BoundWalletView{
					Address:     cs,
					ChainFamily: "evm",
					Provider:    ext.Provider,
				})
			}
			continue
		}
		if pub, bErr := decodeBase58(rawAddr); bErr == nil && len(pub) == 32 {
			k := "solana:" + rawAddr
			if !seen[k] {
				seen[k] = true
				out = append(out, BoundWalletView{
					Address:     rawAddr,
					ChainFamily: "solana",
					Provider:    ext.Provider,
				})
			}
		}
	}
	return out
}

// ── HTTP Router & Admin Console Wiring ──────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "非托管 DEX 与链下订单簿 · svc-dex",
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

	// Contract Trio Probe + Web3 SSO Bound Wallet Prefill
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		boundWallets := fetchBoundWallets(requestContextWithTrace(c, claims), pfc, claims.UserId)
		c.JSON(http.StatusOK, gin.H{
			"service":      "svc-dex",
			"nonCustodial": true,
			"userId":       claims.UserId,
			"username":     claims.Username,
			"role":         claims.Role,
			"tenantId":     effectiveTenantID(claims),
			"svc":          claims.Svc,
			"boundWallets": boundWallets,
		})
	})

	// 1. Public Read-Only Market & Orderbook Discovery (No JWT Required)
	r.GET(mount+"/public/markets", func(c *gin.Context) {
		tenantID := 1
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, err := strconv.Atoi(q); err == nil && v > 0 {
				tenantID = v
			}
		}
		pools, err := loadTenantPools(c.Request.Context(), db, tenantID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		allowlisted := make([]DexPool, 0, len(pools))
		for _, p := range pools {
			if p.Allowlisted {
				allowlisted = append(allowlisted, p)
			}
		}
		cfg := loadTenantConfig(c.Request.Context(), db, tenantID)
		c.JSON(http.StatusOK, gin.H{
			"service":            "svc-dex",
			"custodial":          false,
			"nonCustodial":       true,
			"signatureSchemes":   []string{"EIP-712 secp256k1", "Solana Ed25519"},
			"settlementContract": cfg.SettlementContract,
			"partnerFeeBps":      cfg.PartnerFeeBps,
			"maxSlippageBps":     cfg.MaxSlippageBps,
			"pools":              allowlisted,
		})
	})

	r.GET(mount+"/public/orderbook", func(c *gin.Context) {
		tenantID := 1
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, err := strconv.Atoi(q); err == nil && v > 0 {
				tenantID = v
			}
		}
		reclaimExpiredReservations(c.Request.Context(), db, tenantID)
		nowUnix := time.Now().UTC().Unix()

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		orders, err := pform.NewTenantRepo[DexOrder](db).All(tctx, func(q *gorm.DB) *gorm.DB {
			q = q.Where("status = ? AND expiry > ? AND taker IN ?", "open", nowUnix, []string{"", zeroEVMAddress, zeroSolanaAddress})
			if ch := strings.TrimSpace(c.Query("chain")); ch != "" {
				q = q.Where("LOWER(chain) = ?", strings.ToLower(ch))
			}
			if ak := strings.TrimSpace(c.Query("assetKind")); ak != "" {
				q = q.Where("asset_kind = ?", strings.ToLower(ak))
			}
			return q.Order("id DESC").Limit(100)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"nonCustodial": true,
			"orders":       orders,
		})
	})

	// 2. Engine B — Multi-Chain Swap Aggregator & Guardrails
	r.POST(mount+"/swap/quote", func(c *gin.Context) {
		handleSwapQuote(c, db)
	})
	r.POST(mount+"/swap/build-tx", func(c *gin.Context) {
		handleSwapBuildTx(c, db)
	})

	// 3. Engine A — EIP-712 / Solana Off-Chain Signed Orderbook & Atomic Settlement
	r.POST(mount+"/orders/typed-data", func(c *gin.Context) {
		handleBuildOrderTypedData(c, db)
	})
	r.GET(mount+"/orders", func(c *gin.Context) {
		handleListOrders(c, db)
	})
	r.POST(mount+"/orders", func(c *gin.Context) {
		handleCreateSignedOrder(c, db, pfc)
	})
	r.POST(mount+"/orders/:id/cancel", func(c *gin.Context) {
		handleCancelOrder(c, db, pfc)
	})
	r.POST(mount+"/orders/:id/match", func(c *gin.Context) {
		handleMatchOrder(c, db)
	})
	r.GET(mount+"/fills", func(c *gin.Context) {
		handleListFills(c, db)
	})
	r.POST(mount+"/fills/:id/confirm", func(c *gin.Context) {
		handleConfirmFillSettlement(c, db, pfc)
	})

	// 4. Liquidity Pool Registry, Router Allowlist & Partner Fee Governance
	r.GET(mount+"/pools", func(c *gin.Context) {
		claims, ok := requireScope(c, "dex.read", "dex.trade")
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		pools, err := loadTenantPools(c.Request.Context(), db, tenantID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		cfg := loadTenantConfig(c.Request.Context(), db, tenantID)
		c.JSON(http.StatusOK, gin.H{"pools": pools, "config": cfg})
	})

	r.POST(mount+"/pools", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		var in DexPool
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		if in.ChainID <= 0 {
			switch chain {
			case "base":
				in.ChainID = 8453
			case "solana":
				in.ChainID = 101
			default:
				in.ChainID = 1
			}
		}
		if chain != "solana" {
			var err error
			if in.RouterAddress, err = eip55Checksum(in.RouterAddress); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_router_address"})
				return
			}
			if in.PoolAddress, err = eip55Checksum(in.PoolAddress); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_pool_address"})
				return
			}
			if in.TokenA, err = eip55Checksum(in.TokenA); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_token_a"})
				return
			}
			if in.TokenB, err = eip55Checksum(in.TokenB); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_token_b"})
				return
			}
		}
		ra, errA := parseUint256Big(in.ReserveA)
		rb, errB := parseUint256Big(in.ReserveB)
		if errA != nil || errB != nil || ra.Sign() <= 0 || rb.Sign() <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_pool_reserves"})
			return
		}
		if in.FeeBps < 0 || in.FeeBps >= 5000 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_fee_bps"})
			return
		}

		tenantID := resolveTenantID(c, claims, 0)
		in.TenantID = tenantID
		in.Chain = chain
		in.SymbolA = strings.ToUpper(strings.TrimSpace(in.SymbolA))
		in.SymbolB = strings.ToUpper(strings.TrimSpace(in.SymbolB))
		in.DexName = strings.TrimSpace(in.DexName)
		if in.DexName == "" {
			in.DexName = "CustomAMM"
		}
		if in.DecimalsA <= 0 {
			in.DecimalsA = 18
		}
		if in.DecimalsB <= 0 {
			in.DecimalsB = 18
		}
		now := time.Now().UTC()
		in.CreatedAt = now
		in.UpdatedAt = now

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		if err := pform.NewTenantRepo[DexPool](db).Create(tctx, &in); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "pool_already_exists", "detail": err.Error()})
			return
		}
		if pfc != nil {
			_ = pfc.AuditRecord(requestContextWithTrace(c, claims), pfclient.AuditEvent{
				TenantID: tenantID,
				Service:  "svc-dex",
				Actor:    actorLabel(claims),
				Action:   "dex.pool.created",
				Target:   in.PoolAddress,
				Detail:   in.DexName + " " + in.SymbolA + "/" + in.SymbolB,
				IP:       c.ClientIP(),
			})
		}
		c.JSON(http.StatusCreated, gin.H{"pool": in})
	})

	r.PATCH(mount+"/pools/:id", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		poolID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
		if err != nil || poolID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_pool_id"})
			return
		}
		var in struct {
			Allowlisted *bool   `json:"allowlisted"`
			ReserveA    *string `json:"reserveA"`
			ReserveB    *string `json:"reserveB"`
			FeeBps      *int    `json:"feeBps"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json"})
			return
		}
		updates := map[string]any{"updated_at": time.Now().UTC()}
		if in.Allowlisted != nil {
			updates["allowlisted"] = *in.Allowlisted
		}
		if in.ReserveA != nil {
			if v, pErr := parseUint256Big(*in.ReserveA); pErr != nil || v.Sign() <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_reserve_a"})
				return
			}
			updates["reserve_a"] = strings.TrimSpace(*in.ReserveA)
		}
		if in.ReserveB != nil {
			if v, pErr := parseUint256Big(*in.ReserveB); pErr != nil || v.Sign() <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_reserve_b"})
				return
			}
			updates["reserve_b"] = strings.TrimSpace(*in.ReserveB)
		}
		if in.FeeBps != nil {
			if *in.FeeBps < 0 || *in.FeeBps >= 5000 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_fee_bps"})
				return
			}
			updates["fee_bps"] = *in.FeeBps
		}

		tenantID := resolveTenantID(c, claims, 0)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		poolRepo := pform.NewTenantRepo[DexPool](db)
		if err := poolRepo.Updates(tctx, poolID, updates); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "pool_not_found"})
			return
		}
		updated, _ := poolRepo.Find(tctx, poolID)
		if pfc != nil && updated != nil {
			_ = pfc.AuditRecord(requestContextWithTrace(c, claims), pfclient.AuditEvent{
				TenantID: tenantID,
				Service:  "svc-dex",
				Actor:    actorLabel(claims),
				Action:   "dex.pool.updated",
				Target:   updated.PoolAddress,
				IP:       c.ClientIP(),
			})
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "pool": updated})
	})

	r.PUT(mount+"/config", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		var in struct {
			PartnerFeeBps      *int    `json:"partnerFeeBps"`
			FeeRecipient       *string `json:"feeRecipient"`
			SettlementContract *string `json:"settlementContract"`
			MaxSlippageBps     *int    `json:"maxSlippageBps"`
			MaxPriceImpactBps  *int    `json:"maxPriceImpactBps"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_json"})
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		cur := loadTenantConfig(c.Request.Context(), db, tenantID)
		if in.PartnerFeeBps != nil {
			if *in.PartnerFeeBps < 0 || *in.PartnerFeeBps > 500 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_partner_fee_bps"})
				return
			}
			cur.PartnerFeeBps = *in.PartnerFeeBps
		}
		if in.FeeRecipient != nil && strings.TrimSpace(*in.FeeRecipient) != "" {
			cs, err := eip55Checksum(*in.FeeRecipient)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_fee_recipient"})
				return
			}
			cur.FeeRecipient = cs
		}
		if in.SettlementContract != nil && strings.TrimSpace(*in.SettlementContract) != "" {
			cs, err := eip55Checksum(*in.SettlementContract)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_settlement_contract"})
				return
			}
			cur.SettlementContract = cs
		}
		if in.MaxSlippageBps != nil {
			if *in.MaxSlippageBps <= 0 || *in.MaxSlippageBps > 500 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "max_slippage_exceeds_500_bps"})
				return
			}
			cur.MaxSlippageBps = *in.MaxSlippageBps
		}
		if in.MaxPriceImpactBps != nil {
			if *in.MaxPriceImpactBps <= 0 || *in.MaxPriceImpactBps > 5000 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_max_price_impact_bps"})
				return
			}
			cur.MaxPriceImpactBps = *in.MaxPriceImpactBps
		}
		cur.TenantID = tenantID
		cur.UpdatedAt = time.Now().UTC()
		if err := db.WithContext(c.Request.Context()).Save(&cur).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if pfc != nil {
			_ = pfc.AuditRecord(requestContextWithTrace(c, claims), pfclient.AuditEvent{
				TenantID: tenantID,
				Service:  "svc-dex",
				Actor:    actorLabel(claims),
				Action:   "dex.config.updated",
				Target:   "tenant:" + strconv.Itoa(tenantID),
				IP:       c.ClientIP(),
			})
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "config": cur})
	})

	// 5. Embedded 4-Tab Inertia + Vue 3 + pf-ui Admin Console
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims, 0)
		reclaimExpiredReservations(c.Request.Context(), db, tenantID)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"boundWallets": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return fetchBoundWallets(requestContextWithTrace(ctx, claims), pfc, claims.UserId), nil
			}),
			"pools": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return loadTenantPools(ctx.Request.Context(), db, tenantID)
			}),
			"config": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return loadTenantConfig(ctx.Request.Context(), db, tenantID), nil
			}),
			"orders": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				return pform.NewTenantRepo[DexOrder](db).All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(60)
				})
			}),
			"fills": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				return pform.NewTenantRepo[DexFill](db).All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(60)
				})
			}),
		})
	})

	return r
}
