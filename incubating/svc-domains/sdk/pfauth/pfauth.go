// Package pfauth 是 Go 服务验签的唯一实现（specs/015 之后的 SDK 收敛）。
// 模板与各服务应调用本包，而不是各自复制 JWT 解析。
package pfauth

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/golang-jwt/jwt/v5"
)

const issuer = "pf-auth"

// Claims 契约：与 platform/auth/token.go 完整对齐（含 OBO 调用方保留字段）。
type Claims struct {
	TokenId         string   `json:"tokenId,omitempty"`
	TokenType       string   `json:"tokenType"` // access | refresh | service | app
	ClientType      string   `json:"clientType,omitempty"`
	UserId          int      `json:"userId,omitempty"`
	Username        string   `json:"username,omitempty"`
	Role            string   `json:"role,omitempty"` // admin | user
	TenantId        int      `json:"tenantId"`
	IsImpersonation bool     `json:"isImpersonation,omitempty"`
	ActingUserId    int      `json:"actingUserId,omitempty"`
	Svc             string   `json:"svc,omitempty"`
	AppKey          string   `json:"appKey,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
	CallerSvc       string   `json:"-"`
	CallerScopes    []string `json:"-"`
	jwt.RegisteredClaims
}

// IsSuperAdmin reports whether c represents a cluster-wide platform superadmin (role="admin" && tenantId==0).
func (c *Claims) IsSuperAdmin() bool {
	return c != nil && c.Role == "admin" && c.TenantId == 0
}

// IsTenantAdmin reports whether c represents a tenant-scoped administrator (role="admin" && tenantId>0).
func (c *Claims) IsTenantAdmin() bool {
	return c != nil && c.Role == "admin" && c.TenantId > 0
}

// EffectiveSvc returns CallerSvc when an OBO service call unwrapped a user token, or Svc otherwise.
func (c *Claims) EffectiveSvc() string {
	if c == nil {
		return ""
	}
	if c.CallerSvc != "" {
		return c.CallerSvc
	}
	return c.Svc
}

// HasScope checks both Scopes and OBO CallerScopes against want.
// It matches exact want (e.g. "svc-billing:charge"), full-service grant (e.g. "svc-billing"
// or "svc-billing:*" when want starts with "svc-billing:"), wildcard "*", or unqualified short scope
// when want contains no colon.
func (c *Claims) HasScope(want string) bool {
	if c == nil {
		return false
	}
	want = strings.TrimSpace(want)
	if want == "" {
		return false
	}
	svcPrefix := ""
	if idx := strings.IndexByte(want, ':'); idx > 0 {
		svcPrefix = want[:idx]
	}
	matches := func(list []string) bool {
		for _, raw := range list {
			g := strings.TrimSpace(raw)
			if g == "" {
				continue
			}
			if g == "*" || g == want {
				return true
			}
			if svcPrefix != "" && (g == svcPrefix || g == svcPrefix+":*") {
				return true
			}
		}
		return false
	}
	return matches(c.Scopes) || matches(c.CallerScopes)
}

var (
	mu        sync.RWMutex
	current   *rsa.PublicKey
	byKID     = map[string]*rsa.PublicKey{}
	acceptSvc = map[string]bool{}
)

// Load 读取当前公钥（JWT_PUBLIC_KEY_FILE）与轮换保留的旧公钥（JWT_EXTRA_PUB_DIR/*.pub，文件名即 kid）。
func Load() {
	path := os.Getenv("JWT_PUBLIC_KEY_FILE")
	if path == "" {
		path = "/pf/jwt.pub"
	}
	newCurrent := mustParse(mustRead(path))
	newByKID := map[string]*rsa.PublicKey{}
	if dir := os.Getenv("JWT_EXTRA_PUB_DIR"); dir != "" {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".pub") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			if pk := parse(raw); pk != nil {
				newByKID[strings.TrimSuffix(e.Name(), ".pub")] = pk
			}
		}
	}
	newAcceptSvc := map[string]bool{}
	for _, s := range strings.Split(os.Getenv("PF_ACCEPT_SERVICE_TOKENS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			newAcceptSvc[s] = true
		}
	}

	mu.Lock()
	current = newCurrent
	byKID = newByKID
	acceptSvc = newAcceptSvc
	mu.Unlock()
}

// Verify 验签并返回 claims。kid 命中旧公钥时用旧钥，否则用当前钥。
func Verify(token string) (*Claims, error) {
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, errors.New("unexpected signing method")
		}
		mu.RLock()
		var key *rsa.PublicKey
		if kid, _ := t.Header["kid"].(string); kid != "" {
			key = byKID[kid]
		}
		if key == nil {
			key = current
		}
		mu.RUnlock()
		if key == nil {
			return nil, errors.New("public key not loaded")
		}
		return key, nil
	}, jwt.WithIssuer(issuer))
	if err != nil || !tok.Valid {
		return nil, errors.New("invalid token")
	}
	if claims.TokenId == "" && claims.ID != "" {
		claims.TokenId = claims.ID
	}
	if claims.ID == "" && claims.TokenId != "" {
		claims.ID = claims.TokenId
	}
	return claims, nil
}

// Identity 六步约定 + OBO：access 直接得身份；service 需在白名单，
// userToken 非空时以其代表用户（保留 CallerSvc / CallerScopes）；
// 当 PF_ACCEPT_APP_TOKENS=1 时同时接纳开放平台 app token。
func Identity(bearer, userToken string) (*Claims, error) {
	return identityInternal(bearer, userToken, os.Getenv("PF_ACCEPT_APP_TOKENS") == "1")
}

// IdentityWithApp 与 Identity 一致，并显式允许 tokenType="app" 的开放平台凭据。
func IdentityWithApp(bearer, userToken string) (*Claims, error) {
	return identityInternal(bearer, userToken, true)
}

func identityInternal(bearer, userToken string, allowApp bool) (*Claims, error) {
	bearer = strings.TrimSpace(bearer)
	if len(bearer) < 7 || !strings.EqualFold(bearer[:7], "Bearer ") {
		return nil, errors.New("missing bearer token")
	}
	rawBearer := strings.TrimSpace(bearer[7:])
	if rawBearer == "" {
		return nil, errors.New("missing bearer token")
	}
	claims, err := Verify(rawBearer)
	if err != nil {
		return nil, err
	}
	switch claims.TokenType {
	case "access":
		return claims, nil
	case "service":
		mu.RLock()
		allowed := acceptSvc[claims.Svc] || acceptSvc["*"]
		mu.RUnlock()
		if !allowed {
			return nil, errors.New("service caller not allowed")
		}
		ut := trimBearerPrefix(userToken)
		if ut != "" {
			uc, uerr := Verify(ut)
			if uerr != nil || uc.TokenType != "access" {
				return nil, errors.New("X-PF-User-Token must be an access token")
			}
			uc.CallerSvc = claims.Svc
			uc.CallerScopes = append([]string(nil), claims.Scopes...)
			return uc, nil
		}
		return claims, nil
	case "app":
		if allowApp {
			return claims, nil
		}
	}
	if allowApp {
		return nil, errors.New("access, service or app token required")
	}
	return nil, errors.New("access or service token required")
}

func trimBearerPrefix(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 7 && strings.EqualFold(s[:7], "Bearer ") {
		return strings.TrimSpace(s[7:])
	}
	return s
}

func mustRead(path string) []byte {
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("read public key: %v", err)
	}
	return raw
}

func mustParse(raw []byte) *rsa.PublicKey {
	pk := parse(raw)
	if pk == nil {
		log.Fatal("invalid RSA public key")
	}
	return pk
}

func parse(raw []byte) *rsa.PublicKey {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil
	}
	if key, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if pk, ok := key.(*rsa.PublicKey); ok {
			return pk
		}
	}
	if pk, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return pk
	}
	return nil
}
