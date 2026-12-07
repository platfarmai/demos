package main

import (
	"errors"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

type Claims = pfauth.Claims

func mustLoadPub() { pfauth.Load() }

func bearerTokenFromRequest(c *gin.Context) string {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	if authHeader == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authHeader = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return authHeader
}

func identity(c *gin.Context) (*Claims, error) {
	return pfauth.Identity(bearerTokenFromRequest(c), c.GetHeader("X-PF-User-Token"))
}

// v1Identity 同时支持平台用户 (access)、内部服务 (service) 以及开放平台合作方 (app token + scope)。
func v1Identity(c *gin.Context, requiredScope string) (*Claims, error) {
	hdr := bearerTokenFromRequest(c)
	if claims, err := pfauth.Identity(hdr, c.GetHeader("X-PF-User-Token")); err == nil {
		if claims.TokenType == "access" {
			return claims, nil
		}
		if claims.TokenType == "service" {
			return claims, nil
		}
	}
	// 开放平台 app token 验签与 scope 校验
	if strings.HasPrefix(hdr, "Bearer ") {
		claims, err := pfauth.Verify(strings.TrimPrefix(hdr, "Bearer "))
		if err == nil && claims.TokenType == "app" {
			if requiredScope == "" || claims.HasScope(requiredScope) || claims.HasScope("svc-pay:"+requiredScope) {
				return claims, nil
			}
			return nil, errors.New("missing required open_api scope: " + requiredScope)
		}
	}
	return nil, errors.New("valid access, service, or app token required")
}

func consoleClaims(c *gin.Context) *Claims {
	claims, err := identity(c)
	if err != nil {
		return nil
	}
	return claims
}
