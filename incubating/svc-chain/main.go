// svc-chain — 100% 非托管多链 RPC 容灾网关与防区块重组 (Reorg-Safe) 事件索引中心插件 (PlatFarm).
package main

import (
	"context"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math/big"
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
	mount         = "/api/chain"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("CHAIN_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initChainDB(db); err != nil {
		log.Fatalf("init chain db: %v", err)
	}

	pfc := pfclient.FromEnv()
	gw := NewChainGateway(db)
	idx := NewChainIndexer(db, gw, pfc)

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{
		Addr:    ":8080",
		Handler: newRouter(db, pfc, gw, idx),
	}
	go func() {
		log.Println("svc-chain listening on :8080")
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

func initChainDB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return seedBuiltinDefaults(db)
}

// ── Auth & OBO Helpers ──────────────────────────────────────────────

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
		return strings.TrimSpace(strings.TrimPrefix(obo, "Bearer "))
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
		return "anonymous"
	}
	if strings.TrimSpace(claims.Username) != "" {
		return claims.Username
	}
	if strings.TrimSpace(claims.Svc) != "" {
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

func isAdminOrService(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	return claims.Role == "admin" || claims.TokenType == "service"
}

func resolveChainFamily(ctx context.Context, db *gorm.DB, tenantID int, chain string) string {
	c := strings.ToLower(strings.TrimSpace(chain))
	if spec, ok := lookupNetworkSpec(c); ok {
		return spec.Family
	}
	var ep ChainEndpoint
	if err := db.WithContext(ctx).
		Where("chain = ? AND tenant_id IN ?", c, []int{tenantID, 0}).
		Order("tenant_id DESC, priority ASC").
		First(&ep).Error; err == nil && ep.Family != "" {
		return ep.Family
	}
	if c == "solana" {
		return "solana"
	}
	return "evm"
}

// ── Router & Handlers ───────────────────────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client, gw *ChainGateway, idx *ChainIndexer) *gin.Engine {
	if gw == nil {
		gw = NewChainGateway(db)
	}
	if idx == nil {
		idx = NewChainIndexer(db, gw, pfc)
	}

	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "draining": true})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "service": "svc-chain"})
	})

	// Public unauthenticated network & capability metadata (mount.public_routes: ["GET /public/*"])
	r.GET(mount+"/public/networks", func(c *gin.Context) {
		methods := make([]string, 0, len(allowedReadRPCMethods))
		for m := range allowedReadRPCMethods {
			methods = append(methods, m)
		}
		c.JSON(http.StatusOK, gin.H{
			"service":            "svc-chain",
			"custodial":          false,
			"networks":           builtinNetworks,
			"allowedReadMethods": methods,
		})
	})

	// Contract test identity endpoint
	r.GET(mount+"/me", func(c *gin.Context) {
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
	})

	// Inertia + Vue 3 + pf-ui Admin Console
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "多链网关与区块索引 · svc-chain",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfinertia.DefaultPFUIHead,
	})
	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": gin.H{
				"userId":   claims.UserId,
				"username": claims.Username,
				"role":     claims.Role,
				"tenantId": tid,
			},
			"networks": builtinNetworks,
			"endpoints": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				var rows []ChainEndpoint
				if err := db.WithContext(ctx.Request.Context()).
					Where("tenant_id IN ?", []int{tid, 0}).
					Order("chain ASC, priority ASC, ewma_ms ASC, id ASC").
					Find(&rows).Error; err != nil {
					return nil, err
				}
				for i := range rows {
					hydrateEndpoint(&rows[i])
				}
				return rows, nil
			}),
			"aliases": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				var rows []ChainNameAlias
				if err := db.WithContext(ctx.Request.Context()).
					Where("tenant_id IN ?", []int{tid, 0}).
					Order("tenant_id DESC, id DESC").
					Limit(100).
					Find(&rows).Error; err != nil {
					return nil, err
				}
				return rows, nil
			}),
			"sandboxAssets": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				var rows []ChainSandboxAsset
				if err := db.WithContext(ctx.Request.Context()).
					Where("tenant_id IN ?", []int{tid, 0}).
					Order("tenant_id DESC, id DESC").
					Limit(100).
					Find(&rows).Error; err != nil {
					return nil, err
				}
				return rows, nil
			}),
			"watchers": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				wRepo := pform.NewTenantRepo[ChainWatcher](db)
				return wRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC")
				})
			}),
			"events": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				evRepo := pform.NewTenantRepo[ChainEvent](db)
				rows, err := evRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("block_number DESC, id DESC").Limit(100)
				})
				if err != nil {
					return nil, err
				}
				for i := range rows {
					hydrateEvent(&rows[i])
				}
				return rows, nil
			}),
		})
	})

	// ── RPC Pool Endpoints CRUD ─────────────────────────────────────

	r.GET(mount+"/endpoints", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		chainFilter := strings.ToLower(strings.TrimSpace(c.Query("chain")))

		q := db.WithContext(c.Request.Context()).Where("tenant_id IN ?", []int{tid, 0})
		if chainFilter != "" {
			q = q.Where("chain = ?", chainFilter)
		}
		var rows []ChainEndpoint
		if err := q.Order("chain ASC, priority ASC, ewma_ms ASC, id ASC").Find(&rows).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range rows {
			hydrateEndpoint(&rows[i])
		}
		c.JSON(http.StatusOK, gin.H{"data": rows})
	})

	r.POST(mount+"/endpoints", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		if !isAdminOrService(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin role required to manage RPC pool"})
			return
		}
		var in struct {
			Chain    string `json:"chain"`
			Family   string `json:"family"`
			ChainID  int64  `json:"chainId"`
			Name     string `json:"name"`
			RPCURL   string `json:"rpcUrl"`
			Priority int    `json:"priority"`
			Enabled  *bool  `json:"enabled"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		rpcURL := strings.TrimSpace(in.RPCURL)
		if chain == "" || rpcURL == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "chain and rpcUrl are required"})
			return
		}
		if err := ValidateRPCURL(rpcURL); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrSSRFBlocked) {
				status = http.StatusForbidden
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		family := strings.ToLower(strings.TrimSpace(in.Family))
		if family == "" {
			if spec, ok := lookupNetworkSpec(chain); ok {
				family = spec.Family
				if in.ChainID == 0 {
					in.ChainID = spec.ChainID
				}
			} else {
				family = "evm"
			}
		}
		if family != "evm" && family != "solana" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "family must be evm or solana"})
			return
		}
		priority := in.Priority
		if priority <= 0 {
			priority = 50
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = strings.ToUpper(chain) + " Custom RPC"
		}

		tid := effectiveTenantID(claims)
		now := time.Now().UTC()
		ep := ChainEndpoint{
			TenantID:  tid,
			Chain:     chain,
			Family:    family,
			ChainID:   in.ChainID,
			Name:      name,
			RPCURL:    rpcURL,
			Priority:  priority,
			Enabled:   enabled,
			UpdatedAt: now,
			CreatedAt: now,
		}
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		epRepo := pform.NewTenantRepo[ChainEndpoint](db)
		if err := epRepo.Create(tctx, &ep); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		hydrateEndpoint(&ep)
		if pfc != nil {
			_ = pfc.AuditRecord(requestContextWithOBO(c, claims), pfclient.AuditEvent{
				TenantID: tid,
				Service:  "svc-chain",
				Actor:    actorName(claims),
				Action:   "chain.endpoint.create",
				Target:   fmt.Sprintf("%s:%s", chain, name),
				Detail:   rpcURL,
			})
		}
		c.JSON(http.StatusCreated, ep)
	})

	r.PATCH(mount+"/endpoints/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		if !isAdminOrService(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid endpoint id"})
			return
		}
		var in struct {
			Enabled      *bool `json:"enabled"`
			Priority     *int  `json:"priority"`
			ResetCircuit bool  `json:"resetCircuit"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		tid := effectiveTenantID(claims)
		var ep ChainEndpoint
		if err := db.WithContext(c.Request.Context()).
			Where("id = ? AND tenant_id IN ?", id, []int{tid, 0}).
			First(&ep).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "endpoint not found"})
			return
		}
		if ep.TenantID == 0 && !claims.IsSuperAdmin() {
			c.JSON(http.StatusForbidden, gin.H{"error": "superadmin required to mutate platform-default RPC endpoints"})
			return
		}
		updates := map[string]any{"updated_at": time.Now().UTC()}
		if in.Enabled != nil {
			updates["enabled"] = *in.Enabled
		}
		if in.Priority != nil && *in.Priority > 0 {
			updates["priority"] = *in.Priority
		}
		if in.ResetCircuit {
			updates["fail_count"] = 0
			updates["circuit_until"] = nil
			updates["last_error"] = ""
		}
		if err := db.WithContext(c.Request.Context()).Model(&ChainEndpoint{}).Where("id = ?", ep.ID).Updates(updates).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		_ = db.WithContext(c.Request.Context()).First(&ep, ep.ID).Error
		hydrateEndpoint(&ep)
		c.JSON(http.StatusOK, ep)
	})

	r.DELETE(mount+"/endpoints/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		if !isAdminOrService(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid endpoint id"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		epRepo := pform.NewTenantRepo[ChainEndpoint](db)
		if err := epRepo.Delete(tctx, id); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "custom tenant endpoint not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── High-Level Non-Custodial Queries (pfclient Compatible) ──────

	// 1. POST /api/chain/query/owner-of -> pfclient.ChainOwnerRequest / ChainOwnerResult
	r.POST(mount+"/query/owner-of", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var req pfclient.ChainOwnerRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(req.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		contract := strings.TrimSpace(req.Contract)
		tokenID := strings.TrimSpace(req.TokenID)
		if contract == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "contract is required"})
			return
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		family := resolveChainFamily(ctx, db, tid, chain)

		cacheKey := fmt.Sprintf("t:%d:owner:%s:%s:%s", tid, chain, strings.ToLower(contract), tokenID)
		if cachedVal, hit := gw.cache.Get(cacheKey); hit {
			if out, ok := cachedVal.(pfclient.ChainOwnerResult); ok {
				out.Cached = true
				c.JSON(http.StatusOK, out)
				return
			}
		}

		if chain == "sandbox" {
			owner, err := gw.lookupSandboxOwner(ctx, tid, contract, tokenID)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					c.JSON(http.StatusNotFound, gin.H{"error": "token owner not found in sandbox ledger"})
					return
				}
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			csContract := contract
			if cs, csErr := EIP55Checksum(contract); csErr == nil {
				csContract = cs
			}
			res := pfclient.ChainOwnerResult{
				Chain:    chain,
				Contract: csContract,
				TokenID:  tokenID,
				Owner:    owner,
				Cached:   false,
				Source:   "sandbox",
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		if family == "solana" {
			if !IsValidSolanaAddress(contract) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid Solana SPL mint address"})
				return
			}
			rawLargest, ep, err := gw.CallRPC(ctx, tid, chain, "getTokenLargestAccounts", []any{contract})
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
			var largest struct {
				Value []struct {
					Address string `json:"address"`
					Amount  string `json:"amount"`
				} `json:"value"`
			}
			if err := json.Unmarshal(rawLargest, &largest); err != nil || len(largest.Value) == 0 || largest.Value[0].Amount == "0" {
				c.JSON(http.StatusNotFound, gin.H{"error": "no active SPL token holder found"})
				return
			}
			tokenAcct := largest.Value[0].Address
			rawAcct, _, err := gw.CallRPC(ctx, tid, chain, "getAccountInfo", []any{tokenAcct, map[string]any{"encoding": "jsonParsed"}})
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
			var acctInfo struct {
				Value struct {
					Data struct {
						Parsed struct {
							Info struct {
								Owner string `json:"owner"`
							} `json:"info"`
						} `json:"parsed"`
					} `json:"data"`
				} `json:"value"`
			}
			_ = json.Unmarshal(rawAcct, &acctInfo)
			owner := acctInfo.Value.Data.Parsed.Info.Owner
			if owner == "" {
				owner = tokenAcct
			}
			src := chain
			if ep != nil {
				src = ep.Name
			}
			res := pfclient.ChainOwnerResult{
				Chain:    chain,
				Contract: contract,
				TokenID:  tokenID,
				Owner:    owner,
				Cached:   false,
				Source:   src,
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		// EVM ERC-721 ownerOf(uint256)
		csContract, err := EIP55Checksum(contract)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM contract address"})
			return
		}
		if tokenID == "" {
			tokenID = "0"
		}
		calldata, err := EncodeOwnerOfCall(tokenID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		rawHexJSON, ep, err := gw.CallRPC(ctx, tid, chain, "eth_call", []any{
			map[string]string{"to": csContract, "data": calldata},
			"latest",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		var hexReturn string
		if err := json.Unmarshal(rawHexJSON, &hexReturn); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "invalid eth_call hex response"})
			return
		}
		ownerEIP55, err := DecodeAddressWord(hexReturn)
		if err != nil {
			if errors.Is(err, ErrZeroAddress) {
				c.JSON(http.StatusNotFound, gin.H{"error": "token has zero-address owner (unminted or burned)"})
				return
			}
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		src := chain
		if ep != nil {
			src = ep.Name
		}
		res := pfclient.ChainOwnerResult{
			Chain:    chain,
			Contract: csContract,
			TokenID:  tokenID,
			Owner:    ownerEIP55,
			Cached:   false,
			Source:   src,
		}
		gw.cache.Set(cacheKey, res)
		c.JSON(http.StatusOK, res)
	})

	// 2. POST /api/chain/query/balance -> pfclient.ChainBalanceRequest / ChainBalanceResult
	r.POST(mount+"/query/balance", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var req pfclient.ChainBalanceRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(req.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		addr := strings.TrimSpace(req.Address)
		contract := strings.TrimSpace(req.Contract)
		tokenID := strings.TrimSpace(req.TokenID)
		std := strings.ToLower(strings.TrimSpace(req.TokenStandard))
		if addr == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "address is required"})
			return
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		family := resolveChainFamily(ctx, db, tid, chain)

		cacheKey := fmt.Sprintf("t:%d:bal:%s:%s:%s:%s:%s",
			tid, chain, strings.ToLower(addr), strings.ToLower(contract), tokenID, std)
		if cachedVal, hit := gw.cache.Get(cacheKey); hit {
			if out, ok := cachedVal.(pfclient.ChainBalanceResult); ok {
				out.Cached = true
				c.JSON(http.StatusOK, out)
				return
			}
		}

		if chain == "sandbox" {
			csAddr := addr
			if cs, err := EIP55Checksum(addr); err == nil {
				csAddr = cs
			}
			csContract := contract
			if contract != "" {
				if cs, err := EIP55Checksum(contract); err == nil {
					csContract = cs
				}
			}
			bal, dec, err := gw.lookupSandboxBalance(ctx, tid, addr, contract, tokenID)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			res := pfclient.ChainBalanceResult{
				Chain:    chain,
				Address:  csAddr,
				Contract: csContract,
				Balance:  bal,
				Decimals: dec,
				Cached:   false,
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		if family == "solana" {
			if !IsValidSolanaAddress(addr) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid Solana wallet address"})
				return
			}
			if contract == "" || std == "native" {
				rawBal, _, err := gw.CallRPC(ctx, tid, chain, "getBalance", []any{addr})
				if err != nil {
					c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
					return
				}
				var solBal struct {
					Value uint64 `json:"value"`
				}
				if err := json.Unmarshal(rawBal, &solBal); err != nil {
					c.JSON(http.StatusBadGateway, gin.H{"error": "invalid Solana getBalance response"})
					return
				}
				res := pfclient.ChainBalanceResult{
					Chain:    chain,
					Address:  addr,
					Balance:  strconv.FormatUint(solBal.Value, 10),
					Decimals: 9,
					Cached:   false,
				}
				gw.cache.Set(cacheKey, res)
				c.JSON(http.StatusOK, res)
				return
			}

			rawAccts, _, err := gw.CallRPC(ctx, tid, chain, "getTokenAccountsByOwner", []any{
				addr,
				map[string]string{"mint": contract},
				map[string]string{"encoding": "jsonParsed"},
			})
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
			var splOut struct {
				Value []struct {
					Account struct {
						Data struct {
							Parsed struct {
								Info struct {
									TokenAmount struct {
										Amount   string `json:"amount"`
										Decimals int    `json:"decimals"`
									} `json:"tokenAmount"`
								} `json:"info"`
							} `json:"parsed"`
						} `json:"data"`
					} `json:"account"`
				} `json:"value"`
			}
			_ = json.Unmarshal(rawAccts, &splOut)
			total := big.NewInt(0)
			decimals := 0
			for _, v := range splOut.Value {
				amtStr := v.Account.Data.Parsed.Info.TokenAmount.Amount
				decimals = v.Account.Data.Parsed.Info.TokenAmount.Decimals
				if bi, ok := new(big.Int).SetString(amtStr, 10); ok {
					total.Add(total, bi)
				}
			}
			res := pfclient.ChainBalanceResult{
				Chain:    chain,
				Address:  addr,
				Contract: contract,
				Balance:  total.String(),
				Decimals: decimals,
				Cached:   false,
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		// EVM balance query (native eth_getBalance, ERC-20/721 balanceOf(address), or ERC-1155 balanceOf(address,uint256))
		csAddr, err := EIP55Checksum(addr)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM wallet address"})
			return
		}

		if contract == "" || std == "native" {
			rawBal, _, err := gw.CallRPC(ctx, tid, chain, "eth_getBalance", []any{csAddr, "latest"})
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
			var hexQty string
			if err := json.Unmarshal(rawBal, &hexQty); err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": "invalid eth_getBalance response"})
				return
			}
			bi, err := DecodeUint256Hex(hexQty)
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
				return
			}
			res := pfclient.ChainBalanceResult{
				Chain:    chain,
				Address:  csAddr,
				Balance:  bi.String(),
				Decimals: 18,
				Cached:   false,
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		csContract, err := EIP55Checksum(contract)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM contract address"})
			return
		}

		var calldata string
		decimals := 18
		if std == "erc1155" || (tokenID != "" && std != "erc20" && std != "erc721") {
			calldata, err = EncodeBalanceOfERC1155Call(csAddr, tokenID)
			decimals = 0
		} else {
			calldata, err = EncodeBalanceOfERC20Call(csAddr)
			if std == "erc721" {
				decimals = 0
			}
		}
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		rawCall, _, err := gw.CallRPC(ctx, tid, chain, "eth_call", []any{
			map[string]string{"to": csContract, "data": calldata},
			"latest",
		})
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		var hexWord string
		if err := json.Unmarshal(rawCall, &hexWord); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "invalid eth_call balanceOf response"})
			return
		}
		bi, err := DecodeUint256Hex(hexWord)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		res := pfclient.ChainBalanceResult{
			Chain:    chain,
			Address:  csAddr,
			Contract: csContract,
			Balance:  bi.String(),
			Decimals: decimals,
			Cached:   false,
		}
		gw.cache.Set(cacheKey, res)
		c.JSON(http.StatusOK, res)
	})

	// 3. POST /api/chain/query/resolve -> pfclient.ChainResolveRequest / ChainResolveResult
	r.POST(mount+"/query/resolve", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var req pfclient.ChainResolveRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		rawName := strings.TrimSpace(req.Name)
		if rawName == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
			return
		}
		lowerName := strings.ToLower(rawName)
		chain := strings.ToLower(strings.TrimSpace(req.Chain))
		if chain == "" {
			switch {
			case strings.HasSuffix(lowerName, ".sol"):
				chain = "solana"
			case !strings.Contains(rawName, ".") && !strings.HasPrefix(lowerName, "0x") && IsValidSolanaAddress(rawName):
				chain = "solana"
			default:
				chain = "ethereum"
			}
		}

		// Step 1: Direct valid 0x / Solana address passthrough
		if cs, err := EIP55Checksum(rawName); err == nil && chain != "solana" {
			c.JSON(http.StatusOK, pfclient.ChainResolveResult{
				Name:     rawName,
				Chain:    chain,
				Address:  cs,
				Resolved: true,
				Source:   "passthrough",
			})
			return
		}
		if (chain == "solana" || (!strings.Contains(rawName, ".") && !strings.HasPrefix(lowerName, "0x"))) && IsValidSolanaAddress(rawName) {
			c.JSON(http.StatusOK, pfclient.ChainResolveResult{
				Name:     rawName,
				Chain:    chain,
				Address:  rawName,
				Resolved: true,
				Source:   "passthrough",
			})
			return
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		cacheKey := fmt.Sprintf("t:%d:resolve:%s:%s", tid, chain, lowerName)
		if cachedVal, hit := gw.cache.Get(cacheKey); hit {
			if out, ok := cachedVal.(pfclient.ChainResolveResult); ok {
				c.JSON(http.StatusOK, out)
				return
			}
		}

		// Step 2: Tenant & platform Web3 name alias directory (chain_name_aliases)
		var aliasRow ChainNameAlias
		if err := db.WithContext(ctx).
			Where("name = ? AND chain IN ? AND tenant_id IN ?", lowerName, []string{chain, "*"}, []int{tid, 0}).
			Order("tenant_id DESC, id DESC").
			First(&aliasRow).Error; err == nil {
			resolvedAddr := aliasRow.Address
			if chain != "solana" {
				if cs, csErr := EIP55Checksum(resolvedAddr); csErr == nil {
					resolvedAddr = cs
				}
			}
			src := aliasRow.Source
			if src == "" {
				src = "alias"
			}
			res := pfclient.ChainResolveResult{
				Name:     rawName,
				Chain:    chain,
				Address:  resolvedAddr,
				Resolved: true,
				Source:   src,
			}
			gw.cache.Set(cacheKey, res)
			c.JSON(http.StatusOK, res)
			return
		}

		// Step 3: Live ENS eth_call lookup (namehash + resolver(bytes32) + addr(bytes32))
		family := resolveChainFamily(ctx, db, tid, chain)
		if chain != "sandbox" && family == "evm" && strings.Contains(lowerName, ".") {
			if node, nErr := ENSNamehash(lowerName); nErr == nil {
				resolvedAddr := resolveENSOnChain(ctx, gw, tid, chain, node)
				if resolvedAddr != "" {
					res := pfclient.ChainResolveResult{
						Name:     rawName,
						Chain:    chain,
						Address:  resolvedAddr,
						Resolved: true,
						Source:   "ens",
					}
					gw.cache.Set(cacheKey, res)
					c.JSON(http.StatusOK, res)
					return
				}
			}
		}

		c.JSON(http.StatusOK, pfclient.ChainResolveResult{
			Name:     rawName,
			Chain:    chain,
			Address:  "",
			Resolved: false,
			Source:   "none",
		})
	})

	// Tenant Name Directory Management
	r.POST(mount+"/aliases", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		if !isAdminOrService(claims) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		var in struct {
			Name    string `json:"name"`
			Chain   string `json:"chain"`
			Address string `json:"address"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		name := strings.ToLower(strings.TrimSpace(in.Name))
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		addr := strings.TrimSpace(in.Address)
		if name == "" || addr == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name and address are required"})
			return
		}
		if chain == "" {
			if strings.HasSuffix(name, ".sol") {
				chain = "solana"
			} else {
				chain = "sandbox"
			}
		}
		if chain == "solana" {
			if !IsValidSolanaAddress(addr) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid Solana Base58 address"})
				return
			}
		} else {
			cs, err := EIP55Checksum(addr)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM 0x address"})
				return
			}
			addr = cs
		}

		tid := effectiveTenantID(claims)
		row := ChainNameAlias{
			TenantID:  tid,
			Name:      name,
			Chain:     chain,
			Address:   addr,
			Source:    "tenant-alias",
			CreatedAt: time.Now().UTC(),
		}
		if err := db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "name"}, {Name: "chain"}},
			DoUpdates: clause.AssignmentColumns([]string{"address", "source"}),
		}).Create(&row).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		gw.cache.InvalidatePrefix(fmt.Sprintf("t:%d:resolve:", tid))
		c.JSON(http.StatusCreated, row)
	})

	// ── Deterministic Sandbox Lab Seeding ───────────────────────────

	r.POST(mount+"/sandbox/seed", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			Contract      string `json:"contract"`
			TokenID       string `json:"tokenId"`
			TokenStandard string `json:"tokenStandard"`
			Owner         string `json:"owner"`
			Balance       string `json:"balance"`
			Decimals      *int   `json:"decimals"`
			AliasName     string `json:"aliasName"`
		}
		_ = c.ShouldBindJSON(&in)

		tid := effectiveTenantID(claims)
		now := time.Now().UTC()

		// If caller sent custom asset parameters, upsert that exact sandbox asset; otherwise seed a rich demo pack!
		if strings.TrimSpace(in.Owner) != "" {
			csOwner, err := EIP55Checksum(in.Owner)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM owner address"})
				return
			}
			cLower := strings.ToLower(strings.TrimSpace(in.Contract))
			if cLower != "" && !IsValidEVMAddress(cLower) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM contract address"})
				return
			}
			bal := strings.TrimSpace(in.Balance)
			if bal == "" {
				bal = "1"
			}
			if _, err := ParseUint256(bal); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid uint256 balance"})
				return
			}
			std := strings.ToLower(strings.TrimSpace(in.TokenStandard))
			if std == "" {
				if cLower == "" {
					std = "native"
				} else if strings.TrimSpace(in.TokenID) != "" {
					std = "erc721"
				} else {
					std = "erc20"
				}
			}
			dec := 18
			if std == "erc721" || std == "erc1155" {
				dec = 0
			}
			if in.Decimals != nil {
				dec = *in.Decimals
			}

			asset := ChainSandboxAsset{
				TenantID:      tid,
				Chain:         "sandbox",
				Contract:      cLower,
				TokenID:       strings.TrimSpace(in.TokenID),
				TokenStandard: std,
				Owner:         strings.ToLower(csOwner),
				Balance:       bal,
				Decimals:      dec,
				UpdatedAt:     now,
				CreatedAt:     now,
			}
			if err := db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain"}, {Name: "contract"}, {Name: "token_id"}, {Name: "owner"}},
				DoUpdates: clause.AssignmentColumns([]string{"token_standard", "balance", "decimals", "updated_at"}),
			}).Create(&asset).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}

			if alias := strings.ToLower(strings.TrimSpace(in.AliasName)); alias != "" {
				al := ChainNameAlias{
					TenantID:  tid,
					Name:      alias,
					Chain:     "sandbox",
					Address:   csOwner,
					Source:    "sandbox-seed",
					CreatedAt: now,
				}
				_ = db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "name"}, {Name: "chain"}},
					DoUpdates: clause.AssignmentColumns([]string{"address", "source"}),
				}).Create(&al).Error
			}
			gw.cache.InvalidatePrefix(fmt.Sprintf("t:%d:", tid))
			c.JSON(http.StatusOK, gin.H{"ok": true, "seeded": 1, "asset": asset})
			return
		}

		// Preset tenant sandbox pack
		demoOwner := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
		demoAssets := []ChainSandboxAsset{
			{
				TenantID:      tid,
				Chain:         "sandbox",
				Contract:      "",
				TokenID:       "",
				TokenStandard: "native",
				Owner:         strings.ToLower(demoOwner),
				Balance:       "100000000000000000000", // 100 ETH
				Decimals:      18,
				UpdatedAt:     now,
				CreatedAt:     now,
			},
			{
				TenantID:      tid,
				Chain:         "sandbox",
				Contract:      "0xbc4ca0eda7647a8ab7c2061c2e118a18a936f13d",
				TokenID:       "9999",
				TokenStandard: "erc721",
				Owner:         strings.ToLower(demoOwner),
				Balance:       "1",
				Decimals:      0,
				UpdatedAt:     now,
				CreatedAt:     now,
			},
			{
				TenantID:      tid,
				Chain:         "sandbox",
				Contract:      "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48",
				TokenID:       "",
				TokenStandard: "erc20",
				Owner:         strings.ToLower(demoOwner),
				Balance:       "88800000000", // 88,800 USDC
				Decimals:      6,
				UpdatedAt:     now,
				CreatedAt:     now,
			},
		}
		for i := range demoAssets {
			if err := db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain"}, {Name: "contract"}, {Name: "token_id"}, {Name: "owner"}},
				DoUpdates: clause.AssignmentColumns([]string{"balance", "decimals", "updated_at"}),
			}).Create(&demoAssets[i]).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		demoAlias := ChainNameAlias{
			TenantID:  tid,
			Name:      "founder.pf.eth",
			Chain:     "sandbox",
			Address:   demoOwner,
			Source:    "sandbox-seed",
			CreatedAt: now,
		}
		_ = db.WithContext(c.Request.Context()).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "name"}, {Name: "chain"}},
			DoUpdates: clause.AssignmentColumns([]string{"address", "source"}),
		}).Create(&demoAlias).Error

		gw.cache.InvalidatePrefix(fmt.Sprintf("t:%d:", tid))
		c.JSON(http.StatusOK, gin.H{
			"ok":     true,
			"seeded": len(demoAssets),
			"owner":  demoOwner,
			"alias":  "founder.pf.eth",
		})
	})

	// ── 4. Non-Custodial Read RPC Proxy & Raw Signed Tx Broadcast ───

	r.POST(mount+"/rpc/call", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var req pfclient.ChainReadCallRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(req.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		method := strings.TrimSpace(req.Method)
		if method == "" && strings.TrimSpace(req.To) != "" {
			method = "eth_call"
		}

		// Strict 100% Non-Custodial Method Allowlist Guardrail!
		if err := ValidateReadRPCMethod(method); err != nil {
			c.JSON(http.StatusForbidden, gin.H{
				"error":     err.Error(),
				"custodial": false,
			})
			return
		}

		params := req.Params
		if method == "eth_call" && params == nil && strings.TrimSpace(req.To) != "" {
			tag := strings.TrimSpace(req.BlockTag)
			if tag == "" {
				tag = "latest"
			}
			callObj := map[string]string{
				"to": strings.TrimSpace(req.To),
			}
			if d := strings.TrimSpace(req.Data); d != "" {
				callObj["data"] = d
			}
			params = []any{callObj, tag}
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		rawRes, ep, err := gw.CallRPC(ctx, tid, chain, method, params)
		if err != nil {
			if errors.Is(err, ErrSSRFBlocked) {
				c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		epName := ""
		if ep != nil {
			epName = ep.Name
		}
		c.JSON(http.StatusOK, pfclient.ChainReadCallResult{
			Chain:    chain,
			Endpoint: epName,
			Result:   rawRes,
			Cached:   false,
		})
	})

	r.POST(mount+"/tx/broadcast-raw", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			Chain    string `json:"chain"`
			RawTx    string `json:"rawTx"`
			Encoding string `json:"encoding,omitempty"` // "hex" | "base64" | "base58"
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		rawTx := strings.TrimSpace(in.RawTx)
		if rawTx == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "rawTx (client-signed raw transaction) is required"})
			return
		}
		if strings.HasPrefix(rawTx, "{") {
			c.JSON(http.StatusForbidden, gin.H{
				"error": "non-custodial guardrail: unsigned transaction JSON objects are rejected; sign on client and submit rawTx bytes",
			})
			return
		}

		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)
		family := resolveChainFamily(ctx, db, tid, chain)

		var rpcMethod string
		var rpcParams []any
		if family == "solana" {
			enc := strings.ToLower(strings.TrimSpace(in.Encoding))
			if enc == "" {
				enc = "base64"
			}
			rpcMethod = "sendTransaction"
			rpcParams = []any{rawTx, map[string]any{"encoding": enc}}
		} else {
			if !strings.HasPrefix(rawTx, "0x") && !strings.HasPrefix(rawTx, "0X") {
				c.JSON(http.StatusBadRequest, gin.H{"error": "EVM signed rawTx must be 0x-prefixed hex"})
				return
			}
			decodedBytes, err := hex.DecodeString(rawTx[2:])
			if err != nil || len(decodedBytes) < 16 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid signed EVM rawTx hex payload"})
				return
			}
			rpcMethod = "eth_sendRawTransaction"
			rpcParams = []any{rawTx}
		}

		rawRes, ep, err := gw.CallRPC(ctx, tid, chain, rpcMethod, rpcParams)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		var txHash string
		if uErr := json.Unmarshal(rawRes, &txHash); uErr != nil {
			txHash = strings.Trim(string(rawRes), `"`)
		}
		epName := ""
		if ep != nil {
			epName = ep.Name
		}

		if pfc != nil {
			_ = pfc.AuditRecord(ctx, pfclient.AuditEvent{
				TenantID:  tid,
				Service:   "svc-chain",
				Actor:     actorName(claims),
				Action:    "chain.tx.broadcast_raw",
				Target:    fmt.Sprintf("%s:%s", chain, txHash),
				Detail:    fmt.Sprintf("relayed pre-signed raw transaction via %s", epName),
				IP:        c.ClientIP(),
				RequestID: c.GetHeader("X-Request-Id"),
			})
		}

		c.JSON(http.StatusOK, gin.H{
			"ok":       true,
			"chain":    chain,
			"txHash":   txHash,
			"endpoint": epName,
		})
	})

	// ── 5. Reorg-Safe Contract Event Watchers & Indexed Events ──────

	r.GET(mount+"/watchers", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		wRepo := pform.NewTenantRepo[ChainWatcher](db)
		rows, err := wRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": rows})
	})

	r.POST(mount+"/watchers", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			Name                  string `json:"name"`
			Chain                 string `json:"chain"`
			ContractAddress       string `json:"contractAddress"`
			EventSignature        string `json:"eventSignature"`
			ConfirmationsRequired *int   `json:"confirmationsRequired"`
			LastSyncedBlock       int64  `json:"lastSyncedBlock"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		csContract, err := EIP55Checksum(in.ContractAddress)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM contractAddress"})
			return
		}
		evSig := strings.TrimSpace(in.EventSignature)
		if evSig == "" {
			evSig = "Transfer(address,address,uint256)"
		}
		_, _, canonicalSig, sigErr := CanonicalizeABISignature(evSig)
		if sigErr == nil {
			evSig = canonicalSig
		}
		topic0, err := EventTopic0Hex(evSig)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		confs := 6
		if in.ConfirmationsRequired != nil && *in.ConfirmationsRequired >= 0 {
			confs = *in.ConfirmationsRequired
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = fmt.Sprintf("%s %s", strings.ToUpper(chain), evSig)
		}

		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		wRepo := pform.NewTenantRepo[ChainWatcher](db)

		w := ChainWatcher{
			TenantID:              tid,
			Name:                  name,
			Chain:                 chain,
			ContractAddress:       csContract,
			EventSignature:        evSig,
			Topic0:                topic0,
			ConfirmationsRequired: confs,
			LastSyncedBlock:       in.LastSyncedBlock,
			Enabled:               true,
			CreatedAt:             time.Now().UTC(),
		}
		if err := wRepo.Create(tctx, &w); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, w)
	})

	r.DELETE(mount+"/watchers/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid watcher id"})
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		wRepo := pform.NewTenantRepo[ChainWatcher](db)
		if err := wRepo.Delete(tctx, id); err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "watcher not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	r.POST(mount+"/watchers/:id/sync", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid watcher id"})
			return
		}
		tid := effectiveTenantID(claims)
		ctx := requestContextWithOBO(c, claims)

		res, err := idx.SyncWatcher(ctx, tid, id, actorName(claims))
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "watcher not found"})
				return
			}
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, res)
	})

	r.GET(mount+"/events", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tid)
		evRepo := pform.NewTenantRepo[ChainEvent](db)

		page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
		perPage, _ := strconv.Atoi(c.DefaultQuery("perPage", "50"))
		if perPage > 200 {
			perPage = 200
		}
		chainFilter := strings.ToLower(strings.TrimSpace(c.Query("chain")))
		statusFilter := strings.ToLower(strings.TrimSpace(c.Query("status")))
		watcherIDStr := strings.TrimSpace(c.Query("watcherId"))

		paged, err := evRepo.Paginate(tctx, page, perPage, func(q *gorm.DB) *gorm.DB {
			if chainFilter != "" {
				q = q.Where("chain = ?", chainFilter)
			}
			if statusFilter != "" {
				q = q.Where("status = ?", statusFilter)
			}
			if watcherIDStr != "" {
				if wid, wErr := strconv.ParseInt(watcherIDStr, 10, 64); wErr == nil && wid > 0 {
					q = q.Where("watcher_id = ?", wid)
				}
			}
			return q.Order("block_number DESC, id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range paged.Data {
			hydrateEvent(&paged.Data[i])
		}
		c.JSON(http.StatusOK, paged)
	})

	return r
}

func resolveENSOnChain(ctx context.Context, gw *ChainGateway, tenantID int, chain string, node [32]byte) string {
	// Step A: Ask ENS Registry for resolver(bytes32 node)
	resolverAddr := ""
	rawReg, _, err := gw.CallRPC(ctx, tenantID, chain, "eth_call", []any{
		map[string]string{"to": ENSRegistryMainnet, "data": EncodeENSResolverCall(node)},
		"latest",
	})
	if err == nil {
		var hexStr string
		if json.Unmarshal(rawReg, &hexStr) == nil {
			if addr, dErr := DecodeAddressWord(hexStr); dErr == nil {
				resolverAddr = addr
			}
		}
	}
	targetResolver := resolverAddr
	if targetResolver == "" {
		targetResolver = ENSPublicResolver
	}

	// Step B: Ask Resolver for addr(bytes32 node)
	rawAddr, _, err := gw.CallRPC(ctx, tenantID, chain, "eth_call", []any{
		map[string]string{"to": targetResolver, "data": EncodeENSAddrCall(node)},
		"latest",
	})
	if err != nil {
		return ""
	}
	var hexStr string
	if json.Unmarshal(rawAddr, &hexStr) != nil {
		return ""
	}
	resolved, err := DecodeAddressWord(hexStr)
	if err != nil {
		return ""
	}
	return resolved
}
