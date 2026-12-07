// svc-nftmail — 100% 非托管 NFT 身份动态所有权路由与端到端加密 (E2EE) Web3 邮箱插件。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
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
	mount         = "/api/nftmail"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

type bindChallenge struct {
	TenantID      int
	UserID        int
	WalletAddress string
	ChainFamily   string
	Message       string
	ExpiresAt     time.Time
}

type challengeStore struct {
	mu    sync.Mutex
	items map[string]bindChallenge
}

func newChallengeStore() *challengeStore {
	return &challengeStore{items: make(map[string]bindChallenge)}
}

func (s *challengeStore) put(nonce string, ch bindChallenge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.items {
		if now.After(v.ExpiresAt) {
			delete(s.items, k)
		}
	}
	s.items[nonce] = ch
}

func (s *challengeStore) take(nonce string) (bindChallenge, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.items[nonce]
	if !ok {
		return bindChallenge{}, false
	}
	delete(s.items, nonce)
	if time.Now().After(ch.ExpiresAt) {
		return bindChallenge{}, false
	}
	return ch, true
}

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("NFTMAIL_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initNFTMailDB(db); err != nil {
		log.Fatalf("init nftmail db: %v", err)
	}

	pfc := pfclient.FromEnv()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc)}
	go func() {
		log.Println("svc-nftmail listening on :8080")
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

func initNFTMailDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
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
	return claims != nil && claims.IsSuperAdmin()
}

func extractUserAccessToken(c *gin.Context) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return obo
	}
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		raw := strings.TrimSpace(authz[7:])
		if cl, err := pfauth.Verify(raw); err == nil && cl != nil && cl.TokenType == "access" {
			return raw
		}
	}
	if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
		raw := strings.TrimSpace(ck)
		if cl, err := pfauth.Verify(raw); err == nil && cl != nil && cl.TokenType == "access" {
			return raw
		}
	}
	return ""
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

func tenantContext(c *gin.Context, tenantID int) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	if ut := extractUserAccessToken(c); ut != "" {
		ctx = pfclient.WithUserToken(ctx, ut)
	}
	return pform.WithTenantID(ctx, tenantID)
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.Role != "admin" && claims.TokenType != "service" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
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
	return fmt.Sprintf("user:%d", claims.UserId)
}

func randomHexID(prefix string, byteLen int) string {
	b := make([]byte, byteLen)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func newRouter(db *gorm.DB, pfc *pfclient.Client) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	rp := newRepos(db)
	challenges := newChallengeStore()

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "NFT 身份动态路由与端到端加密邮箱 · svc-nftmail",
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

	// 契约测试三件套认证探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-nftmail",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": effectiveTenantID(claims),
			"svc":      claims.Svc,
		})
	})

	// ── 1. Public Routes: Key Lookup & Collection Directory ──────────

	r.GET(mount+"/public/collections", func(c *gin.Context) {
		tid := 1
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, pErr := strconv.Atoi(q); pErr == nil && v > 0 {
				tid = v
			}
		} else if claims, authErr := identity(c); authErr == nil && claims != nil {
			tid = effectiveTenantID(claims)
		}
		ctx := tenantContext(c, tid)
		cols, lErr := rp.collections.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("slug ASC")
		})
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"collections": cols})
	})

	r.GET(mount+"/public/keys/:handle", func(c *gin.Context) {
		rawHandle := c.Param("handle")
		tid := 1
		explicitTenant := false
		if q := strings.TrimSpace(c.Query("tenantId")); q != "" {
			if v, pErr := strconv.Atoi(q); pErr == nil && v > 0 {
				tid = v
				explicitTenant = true
			}
		} else if claims, authErr := identity(c); authErr == nil && claims != nil {
			tid = effectiveTenantID(claims)
		}
		if !explicitTenant {
			tid = ResolveRecipientTenantID(c.Request.Context(), db, tid, rawHandle)
		}
		ctx := tenantContext(c, tid)

		resolved, rErr := ResolveRecipientHandle(ctx, rp, pfc, rawHandle, true)
		if rErr != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": rErr.Error()})
			return
		}

		var encPubKey, encKeyAlg, ensName string
		if resolved.ResolvedWallet != "" {
			if ident, iErr := rp.identities.FirstWhere(ctx, "wallet_address = ? AND verified_via IN ?", resolved.ResolvedWallet, verifiedIdentitySources); iErr == nil && ident != nil {
				encPubKey = ident.EncPublicKey
				encKeyAlg = ident.EncKeyAlg
				ensName = ident.ENSName
			}
		}

		var policySummary any
		if pol, pErr := FindApplicablePolicy(ctx, rp, resolved); pErr == nil && pol != nil {
			policySummary = gin.H{
				"targetHandle":           pol.TargetHandle,
				"gateChain":              pol.GateChain,
				"gateContract":           pol.GateContract,
				"gateTokenStandard":      pol.GateTokenStandard,
				"gateMinBalance":         pol.GateMinBalance,
				"strangerPostageCredits": pol.StrangerPostageCredits,
				"strictPostTransfer":     pol.StrictPostTransfer,
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"handle":           rawHandle,
			"canonicalHandle":  resolved.CanonicalHandle,
			"recipientKind":    resolved.RecipientKind,
			"chainFamily":      resolved.ChainFamily,
			"resolvedWallet":   resolved.ResolvedWallet,
			"resolvedFromName": resolved.ResolvedFromName,
			"ensName":          ensName,
			"collectionSlug":   resolved.CollectionSlug,
			"nftChain":         resolved.NFTChain,
			"nftContract":      resolved.NFTContract,
			"nftTokenId":       resolved.NFTTokenID,
			"hasEncryptionKey": encPubKey != "",
			"encPublicKey":     encPubKey,
			"encKeyAlg":        encKeyAlg,
			"policy":           policySummary,
		})
	})

	// ── 2. NFT Collection Domain Mappings ────────────────────────────

	r.GET(mount+"/collections", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		cols, lErr := rp.collections.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("slug ASC")
		})
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"collections": cols})
	})

	r.POST(mount+"/collections", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		var in struct {
			TenantID        int    `json:"tenantId"`
			Slug            string `json:"slug"`
			Name            string `json:"name"`
			Chain           string `json:"chain"`
			ContractAddress string `json:"contractAddress"`
			TokenStandard   string `json:"tokenStandard"`
			Description     string `json:"description"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		slug := strings.ToLower(strings.TrimSpace(in.Slug))
		if !slugRE.MatchString(slug) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid collection slug (expected lowercase letters, digits, - or _)"})
			return
		}
		chain := strings.ToLower(strings.TrimSpace(in.Chain))
		if chain == "" {
			chain = "ethereum"
		}
		contract := normalizeContractForChain(chain, in.ContractAddress)
		if contract == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "contractAddress is required"})
			return
		}
		if chain != "solana" && !evmAddrRE.MatchString(contract) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid EVM NFT contract address"})
			return
		}
		standard := strings.ToLower(strings.TrimSpace(in.TokenStandard))
		if standard == "" {
			if chain == "solana" {
				standard = "spl"
			} else {
				standard = "erc721"
			}
		}
		if standard != "erc721" && standard != "spl" && standard != "erc1155" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported tokenStandard (allowed: erc721, spl, erc1155)"})
			return
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = strings.ToUpper(slug)
		}

		tid := resolveTenantID(c, claims, in.TenantID)
		ctx := tenantContext(c, tid)

		existing, fErr := rp.collections.FirstWhere(ctx, "slug = ?", slug)
		if fErr == nil && existing != nil {
			uErr := rp.collections.Updates(ctx, existing.ID, map[string]any{
				"name":             name,
				"chain":            chain,
				"contract_address": contract,
				"token_standard":   standard,
				"description":      strings.TrimSpace(in.Description),
			})
			if uErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": uErr.Error()})
				return
			}
			updated, _ := rp.collections.Find(ctx, existing.ID)
			c.JSON(http.StatusOK, gin.H{"collection": updated})
			return
		}

		col := &NFTCollection{
			TenantID:        tid,
			Slug:            slug,
			Name:            name,
			Chain:           chain,
			ContractAddress: contract,
			TokenStandard:   standard,
			Description:     strings.TrimSpace(in.Description),
			CreatedBy:       claims.UserId,
		}
		if cErr := rp.collections.Create(ctx, col); cErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.collection.upsert", slug, fmt.Sprintf("%s:%s", chain, contract), c.ClientIP())
		c.JSON(http.StatusCreated, gin.H{"collection": col})
	})

	r.DELETE(mount+"/collections/:slug", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		slug := strings.ToLower(strings.TrimSpace(c.Param("slug")))
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		col, err := rp.collections.FirstWhere(ctx, "slug = ?", slug)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if dErr := rp.collections.Delete(ctx, col.ID); dErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": dErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── 3. Wallet Identity Binding & Non-Custodial E2EE Key Registry ─

	r.GET(mount+"/identities", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		items, lErr := listVerifiedUserIdentities(ctx, rp, pfc, tid, claims.UserId)
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"identities": items})
	})

	r.POST(mount+"/identities/challenge", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			WalletAddress string `json:"walletAddress"`
			ChainFamily   string `json:"chainFamily"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		canonical, display, cf, wErr := normalizeWalletAddress(in.WalletAddress, in.ChainFamily)
		if wErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": wErr.Error()})
			return
		}
		tid := resolveTenantID(c, claims, 0)
		nonce := randomHexID("w3m_", 12)
		exp := time.Now().UTC().Add(5 * time.Minute)
		msg := fmt.Sprintf("PlatFarm NFTMail Identity Binding\nUser ID: %d\nTenant ID: %d\nWallet: %s\nNonce: %s\nExpires At: %s",
			claims.UserId, tid, display, nonce, exp.Format(time.RFC3339))
		challenges.put(nonce, bindChallenge{
			TenantID:      tid,
			UserID:        claims.UserId,
			WalletAddress: canonical,
			ChainFamily:   cf,
			Message:       msg,
			ExpiresAt:     exp,
		})
		c.JSON(http.StatusOK, gin.H{
			"nonce":         nonce,
			"walletAddress": display,
			"chainFamily":   cf,
			"message":       msg,
			"expiresAt":     exp.Format(time.RFC3339),
		})
	})

	r.POST(mount+"/identities", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			WalletAddress string `json:"walletAddress"`
			ChainFamily   string `json:"chainFamily"`
			ENSName       string `json:"ensName"`
			EncPublicKey  string `json:"encPublicKey"`
			Nonce         string `json:"nonce"`
			SignedMessage string `json:"signedMessage"`
			Signature     string `json:"signature"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}

		canonical, display, cf, wErr := normalizeWalletAddress(in.WalletAddress, in.ChainFamily)
		if wErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": wErr.Error()})
			return
		}

		var canonicalPubSPKI string
		if strings.TrimSpace(in.EncPublicKey) != "" {
			_, normPub, pErr := ParseP256PublicKey(in.EncPublicKey)
			if pErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid E2EE P-256 public key: " + pErr.Error()})
				return
			}
			canonicalPubSPKI = normPub
		}

		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)

		verifiedVia := ""
		if strings.TrimSpace(in.Signature) != "" {
			msgToVerify := in.SignedMessage
			if strings.TrimSpace(in.Nonce) != "" {
				ch, okCh := challenges.take(strings.TrimSpace(in.Nonce))
				if !okCh || ch.TenantID != tid || ch.UserID != claims.UserId || ch.WalletAddress != canonical {
					c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired wallet challenge nonce"})
					return
				}
				msgToVerify = ch.Message
			}
			if strings.TrimSpace(msgToVerify) == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "signedMessage or challenge nonce required with signature"})
				return
			}
			if sErr := verifySenderWalletSignature(cf, canonical, []byte(msgToVerify), in.Signature); sErr != nil {
				c.JSON(http.StatusUnauthorized, gin.H{"error": sErr.Error()})
				return
			}
			verifiedVia = "signature"
		} else {
			for _, sso := range fetchSSOUserWallets(ctx, pfc, claims.UserId) {
				if normalizeOwnerString(sso.Canonical) == normalizeOwnerString(canonical) {
					verifiedVia = "pf_auth_sso"
					break
				}
			}
			if verifiedVia == "" {
				c.JSON(http.StatusUnauthorized, gin.H{
					"error":   "wallet_signature_required",
					"code":    "wallet_signature_required",
					"message": "cryptographic wallet signature (EIP-191 / Ed25519) or platform/auth SSO bound wallet is required",
				})
				return
			}
		}

		existing, fErr := rp.identities.FirstWhere(ctx, "wallet_address = ?", canonical)
		if fErr == nil && existing != nil {
			if existing.UserID != claims.UserId && !claims.IsSuperAdmin() {
				c.JSON(http.StatusConflict, gin.H{"error": "wallet address is already bound to another user in this tenant"})
				return
			}
			updates := map[string]any{
				"display_address": display,
				"chain_family":    cf,
				"verified_via":    verifiedVia,
			}
			if strings.TrimSpace(in.ENSName) != "" {
				updates["ens_name"] = strings.ToLower(strings.TrimSpace(in.ENSName))
			}
			if canonicalPubSPKI != "" {
				updates["enc_public_key"] = canonicalPubSPKI
				updates["enc_key_alg"] = "ECDH-P256-SPKI"
			}
			if uErr := rp.identities.Updates(ctx, existing.ID, updates); uErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": uErr.Error()})
				return
			}
			updated, _ := rp.identities.Find(ctx, existing.ID)
			c.JSON(http.StatusOK, gin.H{"identity": updated})
			return
		}

		ident := &WalletIdentity{
			TenantID:       tid,
			UserID:         claims.UserId,
			WalletAddress:  canonical,
			DisplayAddress: display,
			ChainFamily:    cf,
			ENSName:        strings.ToLower(strings.TrimSpace(in.ENSName)),
			EncPublicKey:   canonicalPubSPKI,
			EncKeyAlg:      "ECDH-P256-SPKI",
			VerifiedVia:    verifiedVia,
		}
		if cErr := rp.identities.Create(ctx, ident); cErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.identity.bind", canonical, verifiedVia, c.ClientIP())
		c.JSON(http.StatusCreated, gin.H{"identity": ident})
	})

	r.DELETE(mount+"/identities/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		id, pErr := strconv.ParseInt(c.Param("id"), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid identity id"})
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		ident, fErr := rp.identities.Find(ctx, id)
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "identity not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}
		if ident.UserID != claims.UserId && claims.Role != "admin" {
			c.JSON(http.StatusForbidden, gin.H{"error": "cannot delete another user's wallet identity"})
			return
		}
		if dErr := rp.identities.Delete(ctx, id); dErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": dErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── 4. Token-Gated & Stranger Postage Policies ───────────────────

	r.GET(mount+"/policies", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		items, lErr := rp.policies.All(ctx, func(q *gorm.DB) *gorm.DB {
			if claims.Role != "admin" {
				q = q.Where("owner_user_id = ?", claims.UserId)
			}
			return q.Order("id DESC")
		})
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"policies": items})
	})

	upsertPolicyHandler := func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			TargetHandle           string `json:"targetHandle"`
			GateChain              string `json:"gateChain"`
			GateContract           string `json:"gateContract"`
			GateTokenStandard      string `json:"gateTokenStandard"`
			GateMinBalance         string `json:"gateMinBalance"`
			StrangerPostageCredits int64  `json:"strangerPostageCredits"`
			StrictPostTransfer     *bool  `json:"strictPostTransfer"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		if in.StrangerPostageCredits < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "strangerPostageCredits must be >= 0"})
			return
		}

		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)

		resolved, rErr := ResolveRecipientHandle(ctx, rp, pfc, in.TargetHandle, false)
		if rErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
			return
		}

		// Authorization: non-admin must own the wallet or currently hold the NFT on-chain.
		if claims.Role != "admin" && claims.TokenType != "service" {
			if resolved.RecipientKind == "nft" {
				_, isOwner, oErr := VerifyLiveNFTOwnership(ctx, rp, pfc, claims.UserId, resolved.NFTChain, resolved.NFTContract, resolved.NFTTokenID, resolved.NFTTokenStandard)
				if oErr != nil || !isOwner {
					c.JSON(http.StatusForbidden, gin.H{"error": "must be current live NFT owner to configure policy"})
					return
				}
			} else {
				walletMap, iErr := verifiedWalletSetForUser(ctx, rp, pfc, claims.UserId)
				if iErr != nil || len(walletMap) == 0 {
					c.JSON(http.StatusForbidden, gin.H{"error": "must bind wallet before configuring its policy"})
					return
				}
				if _, okW := walletMap[normalizeOwnerString(resolved.CanonicalHandle)]; !okW {
					c.JSON(http.StatusForbidden, gin.H{"error": "must bind wallet before configuring its policy"})
					return
				}
			}
		}

		gateChain := strings.ToLower(strings.TrimSpace(in.GateChain))
		gateContract := strings.TrimSpace(in.GateContract)
		if gateContract != "" {
			if gateChain == "" {
				gateChain = "ethereum"
			}
			gateContract = normalizeContractForChain(gateChain, gateContract)
		}
		gateStd := strings.ToLower(strings.TrimSpace(in.GateTokenStandard))
		if gateStd == "" {
			if gateChain == "solana" {
				gateStd = "spl"
			} else {
				gateStd = "erc721"
			}
		}
		minBal := strings.TrimSpace(in.GateMinBalance)
		if minBal == "" {
			minBal = "1"
		}
		strictPost := true
		if in.StrictPostTransfer != nil {
			strictPost = *in.StrictPostTransfer
		}

		existing, fErr := rp.policies.FirstWhere(ctx, "target_handle = ?", resolved.CanonicalHandle)
		if fErr == nil && existing != nil {
			uErr := rp.policies.Updates(ctx, existing.ID, map[string]any{
				"owner_user_id":            claims.UserId,
				"gate_chain":               gateChain,
				"gate_contract":            gateContract,
				"gate_token_standard":      gateStd,
				"gate_min_balance":         minBal,
				"stranger_postage_credits": in.StrangerPostageCredits,
				"strict_post_transfer":     strictPost,
			})
			if uErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": uErr.Error()})
				return
			}
			updated, _ := rp.policies.Find(ctx, existing.ID)
			c.JSON(http.StatusOK, gin.H{"policy": updated})
			return
		}

		pol := &MailPolicy{
			TenantID:               tid,
			OwnerUserID:            claims.UserId,
			TargetHandle:           resolved.CanonicalHandle,
			GateChain:              gateChain,
			GateContract:           gateContract,
			GateTokenStandard:      gateStd,
			GateMinBalance:         minBal,
			StrangerPostageCredits: in.StrangerPostageCredits,
			StrictPostTransfer:     strictPost,
		}
		if cErr := rp.policies.Create(ctx, pol); cErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.policy.upsert", resolved.CanonicalHandle, fmt.Sprintf("gate=%s postage=%d", gateContract, in.StrangerPostageCredits), c.ClientIP())
		c.JSON(http.StatusCreated, gin.H{"policy": pol})
	}
	r.POST(mount+"/policies", upsertPolicyHandler)
	r.PUT(mount+"/policies", upsertPolicyHandler)

	r.DELETE(mount+"/policies/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		id, pErr := strconv.ParseInt(c.Param("id"), 10, 64)
		if pErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid policy id"})
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		pol, fErr := rp.policies.Find(ctx, id)
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "policy not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}
		if pol.OwnerUserID != claims.UserId && claims.Role != "admin" {
			c.JSON(http.StatusForbidden, gin.H{"error": "cannot delete another user's policy"})
			return
		}
		if dErr := rp.policies.Delete(ctx, id); dErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": dErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── 5. Messages: Send, Dynamic NFT List, Read, Accept & Spam ─────

	r.POST(mount+"/messages/send", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			TenantID        int    `json:"tenantId"`
			FromWallet      string `json:"fromWallet"`
			To              string `json:"to"`
			Subject         string `json:"subject"`
			EncryptionMode  string `json:"encryptionMode"`
			EphemeralPubKey string `json:"ephemeralPubKey"`
			IVHex           string `json:"ivHex"`
			Ciphertext      string `json:"ciphertext"`
			AADHex          string `json:"aadHex"`
			Plaintext       string `json:"plaintext"`
			SenderSignature string `json:"senderSignature"`
			SignedPayload   string `json:"signedPayload"`
			PersonalLocked  bool   `json:"personalLocked"`
			OffloadToS3     bool   `json:"offloadToS3"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		if strings.TrimSpace(in.To) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "recipient 'to' handle is required"})
			return
		}

		senderTenantID := effectiveTenantID(claims)
		senderCtx := tenantContext(c, senderTenantID)

		// Resolve sender wallet from verified bound/SSO identities (in sender's tenant) or cryptographic signature
		senderWallet := strings.TrimSpace(in.FromWallet)
		senderChainFamily := ""
		if senderWallet == "" {
			verifiedList, fErr := listVerifiedUserIdentities(senderCtx, rp, pfc, senderTenantID, claims.UserId)
			if fErr != nil || len(verifiedList) == 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no bound sender wallet found; bind a wallet identity or specify fromWallet"})
				return
			}
			senderWallet = verifiedList[0].WalletAddress
			senderChainFamily = verifiedList[0].ChainFamily
		} else {
			normSender, _, cf, wErr := normalizeWalletAddress(senderWallet, "")
			if wErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid fromWallet: " + wErr.Error()})
				return
			}
			senderWallet = normSender
			senderChainFamily = cf

			// Verify caller either verified-bound this wallet or supplied a valid wallet signature
			if strings.TrimSpace(in.SenderSignature) == "" && claims.TokenType != "service" {
				walletMap, iErr := verifiedWalletSetForUser(senderCtx, rp, pfc, claims.UserId)
				if iErr != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": iErr.Error()})
					return
				}
				if _, okW := walletMap[normalizeOwnerString(senderWallet)]; !okW {
					c.JSON(http.StatusForbidden, gin.H{"error": "fromWallet is not bound to current user"})
					return
				}
			}
		}

		tid := resolveTenantID(c, claims, in.TenantID)
		if !canOverrideTenant(claims) || in.TenantID <= 0 {
			tid = ResolveRecipientTenantID(c.Request.Context(), db, tid, in.To)
		}
		ctx := tenantContext(c, tid)

		// Resolve recipient handle & live owner snapshot
		resolved, rErr := ResolveRecipientHandle(ctx, rp, pfc, in.To, true)
		if rErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
			return
		}

		// Validate or seal E2EE / plaintext body
		encMode := strings.ToLower(strings.TrimSpace(in.EncryptionMode))
		if encMode == "" {
			if strings.TrimSpace(in.Ciphertext) != "" {
				encMode = "e2ee_p256_aesgcm"
			} else {
				encMode = "plaintext"
			}
		}

		var normEphPub, normIVHex, finalCiphertext, normAADHex string
		var bodySize int

		switch encMode {
		case "e2ee_p256_aesgcm":
			if strings.TrimSpace(in.Ciphertext) != "" {
				eph, iv, ct, ctLen, vErr := VerifyEnvelopeStructure(in.EphemeralPubKey, in.IVHex, in.Ciphertext)
				if vErr != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": vErr.Error()})
					return
				}
				normEphPub = eph
				normIVHex = iv
				finalCiphertext = ct
				normAADHex = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(in.AADHex), "0x"), "0X")
				bodySize = ctLen
			} else if strings.TrimSpace(in.Plaintext) != "" {
				// Server-assisted ephemeral E2EE sealing for governed MCP agent calls when recipient has public key
				var recipientPub string
				if resolved.ResolvedWallet != "" {
					if ident, iErr := rp.identities.FirstWhere(ctx, "wallet_address = ? AND verified_via IN ?", resolved.ResolvedWallet, verifiedIdentitySources); iErr == nil && ident != nil {
						recipientPub = ident.EncPublicKey
					}
				}
				if recipientPub == "" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "recipient has no registered E2EE P-256 public key"})
					return
				}
				sealed, sErr := SealEnvelopeForPublicKey(recipientPub, []byte(in.Plaintext), nil)
				if sErr != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": sErr.Error()})
					return
				}
				normEphPub = sealed.EphemeralPubKey
				normIVHex = sealed.IVHex
				finalCiphertext = sealed.Ciphertext
				bodySize = len(finalCiphertext)
			} else {
				c.JSON(http.StatusBadRequest, gin.H{"error": "ciphertext envelope (ephemeralPubKey, ivHex, ciphertext) is required for e2ee_p256_aesgcm"})
				return
			}
		case "plaintext":
			plain := in.Plaintext
			if plain == "" {
				plain = in.Ciphertext
			}
			if strings.TrimSpace(plain) == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "message content is required"})
				return
			}
			finalCiphertext = plain
			bodySize = len(plain)
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported encryptionMode (allowed: e2ee_p256_aesgcm, plaintext)"})
			return
		}

		// Optional cryptographic sender wallet signature verification (EIP-191 / Ed25519)
		if strings.TrimSpace(in.SenderSignature) != "" {
			sigPayload := in.SignedPayload
			if strings.TrimSpace(sigPayload) == "" {
				sum := sha256.Sum256([]byte(finalCiphertext))
				sigPayload = buildCanonicalMailSignPayload(senderWallet, in.To, in.Subject, hex.EncodeToString(sum[:]))
			}
			if vErr := verifySenderWalletSignature(senderChainFamily, senderWallet, []byte(sigPayload), in.SenderSignature); vErr != nil {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid sender wallet signature: " + vErr.Error()})
				return
			}
		}

		msgUID := randomHexID("nfm_", 12)

		// Enforce recipient Token-Gated free-pass or Stranger Postage credit escrow
		decision, pErr := EvaluateDeliveryPolicy(ctx, rp, pfc, senderTenantID, senderWallet, msgUID, resolved)
		if pErr != nil {
			var blockErr *PolicyBlockError
			if errors.As(pErr, &blockErr) {
				resp := gin.H{
					"error":   blockErr.Code,
					"message": blockErr.Message,
				}
				if blockErr.RequiredCredits > 0 {
					resp["requiredCredits"] = blockErr.RequiredCredits
				}
				c.JSON(blockErr.HTTPStatus, resp)
				return
			}
			c.JSON(http.StatusBadGateway, gin.H{"error": pErr.Error()})
			return
		}

		subj := strings.TrimSpace(in.Subject)
		if subj == "" {
			subj = "(Encrypted Web3 Mail)"
		}

		msg := &MailMessage{
			TenantID:                tid,
			MessageUID:              msgUID,
			SenderUserID:            claims.UserId,
			SenderTenantID:          senderTenantID,
			SenderWallet:            senderWallet,
			SenderSignature:         strings.TrimSpace(in.SenderSignature),
			RecipientKind:           resolved.RecipientKind,
			RecipientHandle:         resolved.CanonicalHandle,
			RecipientWalletSnapshot: resolved.ResolvedWallet,
			PersonalLocked:          in.PersonalLocked,
			NFTChain:                resolved.NFTChain,
			NFTContract:             resolved.NFTContract,
			NFTTokenID:              resolved.NFTTokenID,
			NFTTokenStandard:        resolved.NFTTokenStandard,
			Subject:                 subj,
			EncryptionMode:          encMode,
			EphemeralPubKey:         normEphPub,
			IVHex:                   normIVHex,
			CiphertextInline:        finalCiphertext,
			AADHex:                  normAADHex,
			BodySize:                bodySize,
			Folder:                  decision.Folder,
			PostageCredits:          decision.PostageCredits,
			PostageStatus:           decision.PostageStatus,
			PostageHoldID:           decision.PostageHoldID,
			GatePassed:              decision.GatePassed,
		}

		// Offload ciphertext > 4 KB (or explicit offloadToS3) to svc-file S3/MinIO with graceful inline fallback
		maybeOffloadMessageBody(ctx, pfc, msg, in.OffloadToS3)

		if cErr := rp.messages.Create(ctx, msg); cErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": cErr.Error()})
			return
		}

		// Resolve live recipient userId (if bound) for svc-realtime targeted SSE/WS notification
		recipientUserID := 0
		if resolved.ResolvedWallet != "" {
			if recIdent, iErr := rp.identities.FirstWhere(ctx, "wallet_address = ? AND verified_via IN ?", resolved.ResolvedWallet, verifiedIdentitySources); iErr == nil && recIdent != nil {
				recipientUserID = recIdent.UserID
			}
		}

		pushRealtimeBestEffort(ctx, pfc, pfclient.RealtimePushRequest{
			TenantID: tid,
			UserID:   recipientUserID,
			Topic:    "nftmail:" + resolved.CanonicalHandle,
			Event:    "nftmail.received",
			Data: map[string]any{
				"id":              msg.ID,
				"messageUid":      msg.MessageUID,
				"senderWallet":    msg.SenderWallet,
				"recipientKind":   msg.RecipientKind,
				"recipientHandle": msg.RecipientHandle,
				"subject":         msg.Subject,
				"encryptionMode":  msg.EncryptionMode,
				"folder":          msg.Folder,
				"postageCredits":  msg.PostageCredits,
				"postageStatus":   msg.PostageStatus,
				"gatePassed":      msg.GatePassed,
			},
		})
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.message.send", msg.RecipientHandle, fmt.Sprintf("uid=%s folder=%s postage=%d(%s)", msg.MessageUID, msg.Folder, msg.PostageCredits, msg.PostageStatus), c.ClientIP())

		c.JSON(http.StatusCreated, gin.H{"message": msg})
	})

	// List inbox messages (wallet inbox OR dynamically ownerOf-verified NFT asset inbox)
	r.GET(mount+"/messages", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		folder := strings.ToLower(strings.TrimSpace(c.Query("folder")))
		nftHandle := strings.TrimSpace(c.Query("nft_handle"))
		if nftHandle == "" {
			nftHandle = strings.TrimSpace(c.Query("nftHandle"))
		}

		// Branch A: Dynamic NFT Asset Mailbox (live on-chain ownerOf check every request!)
		if nftHandle != "" {
			resolved, rErr := ResolveRecipientHandle(ctx, rp, pfc, nftHandle, false)
			if rErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": rErr.Error()})
				return
			}
			if resolved.RecipientKind != "nft" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "nft_handle must reference an NFT asset (e.g. bayc-8888 or bayc#8888)"})
				return
			}

			liveOwner, isOwner, oErr := VerifyLiveNFTOwnership(ctx, rp, pfc, claims.UserId, resolved.NFTChain, resolved.NFTContract, resolved.NFTTokenID, resolved.NFTTokenStandard)
			if oErr != nil || !isOwner {
				c.JSON(http.StatusForbidden, gin.H{
					"error":     "not current NFT owner",
					"nftHandle": resolved.CanonicalHandle,
					"liveOwner": liveOwner,
				})
				return
			}

			strict := true
			if pol, pErr := FindApplicablePolicy(ctx, rp, resolved); pErr == nil && pol != nil {
				strict = pol.StrictPostTransfer
			}

			rawItems, lErr := rp.messages.All(ctx, func(q *gorm.DB) *gorm.DB {
				q = q.Where("recipient_kind = ? AND nft_chain = ? AND nft_contract = ? AND nft_token_id = ?",
					"nft", resolved.NFTChain, resolved.NFTContract, resolved.NFTTokenID)
				if folder != "" && folder != "all" {
					q = q.Where("folder = ?", folder)
				} else if folder == "" {
					q = q.Where("folder IN ?", []string{"inbox", "staked"})
				}
				return q.Order("id DESC")
			})
			if lErr != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
				return
			}

			filtered := make([]MailMessage, 0, len(rawItems))
			for _, m := range rawItems {
				if strict && m.PersonalLocked && m.RecipientWalletSnapshot != "" && normalizeOwnerString(m.RecipientWalletSnapshot) != liveOwner {
					continue
				}
				filtered = append(filtered, m)
			}

			c.JSON(http.StatusOK, gin.H{
				"mailboxKind": "nft",
				"nftHandle":   resolved.CanonicalHandle,
				"liveOwner":   liveOwner,
				"messages":    filtered,
			})
			return
		}

		// Branch B: Personal Bound Wallet Inbox (merging DB verified identities + platform/auth SSO wallets)
		idents, iErr := listVerifiedUserIdentities(ctx, rp, pfc, tid, claims.UserId)
		if iErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": iErr.Error()})
			return
		}
		walletSet := make(map[string]bool, len(idents))
		wallets := make([]string, 0, len(idents))
		for _, id := range idents {
			w := normalizeOwnerString(id.WalletAddress)
			if w != "" && !walletSet[w] {
				walletSet[w] = true
				wallets = append(wallets, w)
			}
		}

		if filterWallet := strings.TrimSpace(c.Query("wallet")); filterWallet != "" {
			normFilter := normalizeOwnerString(filterWallet)
			if !walletSet[normFilter] {
				c.JSON(http.StatusForbidden, gin.H{"error": "wallet is not bound to current user"})
				return
			}
			wallets = []string{normFilter}
		}

		if len(wallets) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"mailboxKind": "wallet",
				"messages":    []MailMessage{},
			})
			return
		}

		items, lErr := rp.messages.All(ctx, func(q *gorm.DB) *gorm.DB {
			q = q.Where("recipient_kind = ? AND recipient_handle IN ?", "wallet", wallets)
			if folder != "" && folder != "all" {
				q = q.Where("folder = ?", folder)
			} else if folder == "" {
				q = q.Where("folder IN ?", []string{"inbox", "staked"})
			}
			return q.Order("id DESC")
		})
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"mailboxKind": "wallet",
			"wallets":     wallets,
			"messages":    items,
		})
	})

	// List sent messages
	r.GET(mount+"/messages/sent", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)
		items, lErr := rp.messages.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("sender_user_id = ?", claims.UserId).Order("id DESC")
		})
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"messages": items})
	})

	// Read single message & hydrate S3-offloaded E2EE ciphertext envelope (enforcing live NFT ownership!)
	r.GET(mount+"/messages/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)

		msg, fErr := findMessageByIDOrUID(ctx, rp, c.Param("id"))
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "message not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}

		liveOwner, allowed, reason := VerifyMessageRecipientAccess(ctx, rp, pfc, claims.UserId, msg)
		if !allowed {
			// For wallet-to-wallet mail (non-NFT), sender may also view their own sent copy.
			if msg.RecipientKind != "nft" && msg.SenderUserID > 0 && msg.SenderUserID == claims.UserId {
				allowed = true
			}
		}
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{
				"error":     reason,
				"liveOwner": liveOwner,
			})
			return
		}

		if hErr := hydrateMessageBody(ctx, pfc, msg); hErr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": hErr.Error()})
			return
		}

		if msg.ReadAt == nil {
			now := time.Now().UTC()
			_ = rp.messages.Updates(ctx, msg.ID, map[string]any{"read_at": now})
			msg.ReadAt = &now
		}

		c.JSON(http.StatusOK, gin.H{
			"message":   msg,
			"liveOwner": liveOwner,
		})
	})

	// Accept message & refund escrowed stranger postage back to sender via svc-billing
	r.POST(mount+"/messages/:id/accept", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)

		msg, fErr := findMessageByIDOrUID(ctx, rp, c.Param("id"))
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "message not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}

		_, allowed, reason := VerifyMessageRecipientAccess(ctx, rp, pfc, claims.UserId, msg)
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": reason})
			return
		}

		if aErr := AcceptAndRefundMessage(ctx, rp, pfc, msg); aErr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": aErr.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.message.accept", msg.MessageUID, fmt.Sprintf("postage=%d status=%s", msg.PostageCredits, msg.PostageStatus), c.ClientIP())
		c.JSON(http.StatusOK, gin.H{"ok": true, "message": msg})
	})

	// Mark message as spam & slash escrowed stranger postage
	r.POST(mount+"/messages/:id/spam", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)
		ctx := tenantContext(c, tid)

		msg, fErr := findMessageByIDOrUID(ctx, rp, c.Param("id"))
		if fErr != nil {
			if pform.IsNotFound(fErr) {
				c.JSON(http.StatusNotFound, gin.H{"error": "message not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": fErr.Error()})
			return
		}

		_, allowed, reason := VerifyMessageRecipientAccess(ctx, rp, pfc, claims.UserId, msg)
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": reason})
			return
		}

		if sErr := SlashSpamMessage(ctx, rp, pfc, msg); sErr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": sErr.Error()})
			return
		}
		recordAuditBestEffort(ctx, pfc, tid, actorLabel(claims), "nftmail.message.spam", msg.MessageUID, fmt.Sprintf("postage=%d status=%s", msg.PostageCredits, msg.PostageStatus), c.ClientIP())
		c.JSON(http.StatusOK, gin.H{"ok": true, "message": msg})
	})

	// ── 6. Inertia + Vue 3 + pf-ui Admin Console ─────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tid := resolveTenantID(c, claims, 0)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"identities": pfinertia.LazyOnVisit(func(gc *gin.Context) (any, error) {
				ctx := tenantContext(gc, tid)
				return listVerifiedUserIdentities(ctx, rp, pfc, tid, claims.UserId)
			}),
			"collections": pfinertia.LazyOnVisit(func(gc *gin.Context) (any, error) {
				ctx := tenantContext(gc, tid)
				return rp.collections.All(ctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("slug ASC")
				})
			}),
			"policies": pfinertia.LazyOnVisit(func(gc *gin.Context) (any, error) {
				ctx := tenantContext(gc, tid)
				return rp.policies.All(ctx, func(q *gorm.DB) *gorm.DB {
					if claims.Role != "admin" {
						q = q.Where("owner_user_id = ?", claims.UserId)
					}
					return q.Order("id DESC")
				})
			}),
			"walletMessages": pfinertia.LazyOnVisit(func(gc *gin.Context) (any, error) {
				ctx := tenantContext(gc, tid)
				idents, err := listVerifiedUserIdentities(ctx, rp, pfc, tid, claims.UserId)
				if err != nil || len(idents) == 0 {
					return []MailMessage{}, err
				}
				wallets := make([]string, 0, len(idents))
				for _, id := range idents {
					wallets = append(wallets, normalizeOwnerString(id.WalletAddress))
				}
				return rp.messages.All(ctx, func(q *gorm.DB) *gorm.DB {
					return q.Where("recipient_kind = ? AND recipient_handle IN ?", "wallet", wallets).Order("id DESC").Limit(100)
				})
			}),
			"sentMessages": pfinertia.LazyOnVisit(func(gc *gin.Context) (any, error) {
				ctx := tenantContext(gc, tid)
				return rp.messages.All(ctx, func(q *gorm.DB) *gorm.DB {
					return q.Where("sender_user_id = ?", claims.UserId).Order("id DESC").Limit(50)
				})
			}),
		})
	})

	return r
}

func findMessageByIDOrUID(ctx context.Context, rp *repos, rawID string) (*MailMessage, error) {
	trimmed := strings.TrimSpace(rawID)
	if numID, err := strconv.ParseInt(trimmed, 10, 64); err == nil && numID > 0 {
		return rp.messages.Find(ctx, numID)
	}
	return rp.messages.FirstWhere(ctx, "message_uid = ?", trimmed)
}

func pushRealtimeBestEffort(ctx context.Context, pfc *pfclient.Client, req pfclient.RealtimePushRequest) {
	if pfc == nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	_ = pfc.RealtimePush(rCtx, req)
}

func recordAuditBestEffort(ctx context.Context, pfc *pfclient.Client, tenantID int, actor, action, target, detail, ip string) {
	if pfc == nil {
		return
	}
	aCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	_ = pfc.AuditRecord(aCtx, pfclient.AuditEvent{
		TenantID: tenantID,
		Service:  "svc-nftmail",
		Actor:    actor,
		Action:   action,
		Target:   target,
		Detail:   detail,
		IP:       ip,
	})
}
