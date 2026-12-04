package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"

	"platfarm/svc-vision/internal/api"
	"platfarm/svc-vision/internal/config"
	"platfarm/svc-vision/internal/database"
	"platfarm/svc-vision/internal/models"
)

func TestVisionPformAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	t.Setenv("VISION_DATABASE_URL", ":memory:")
	t.Setenv("VISION_MEDIA_SECRET", "test-media-secret")
	pfauth.Load()

	cfg := &config.Config{}
	cfg.Server.Name = "svc-vision-test"
	if err := database.Init(cfg); err != nil {
		t.Fatalf("database.Init: %v", err)
	}
	defer database.Close()

	if err := pform.AutoMigrate(database.GetDB(), &models.SystemConfig{}, &models.Camera{}); err != nil {
		t.Fatalf("pform.AutoMigrate: %v", err)
	}
	sqlFS := fstest.MapFS{
		"001_seed.sql": &fstest.MapFile{
			Data: []byte(`INSERT INTO system_configs (key, value, desc, created_at, updated_at)
				VALUES ('settings.server', '{"name":"vision-orm"}', 'test', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);`),
		},
	}
	if err := pform.MigrateSQL(database.GetDB(), sqlFS, "."); err != nil {
		t.Fatalf("pform.MigrateSQL: %v", err)
	}
	database.OverlaySettings(cfg)
	if cfg.Server.Name != "vision-orm" {
		t.Fatalf("expected OverlaySettings to load vision-orm via pform, got %q", cfg.Server.Name)
	}

	dist, err := consoleDist()
	if err != nil {
		t.Fatalf("consoleDist: %v", err)
	}
	srv := api.NewServer(cfg, nil, nil, nil, dist)
	router := srv.Router()

	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"tokenType": "access",
		"userId":    1,
		"username":  "operator",
		"role":      "admin",
		"tenantId":  1,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial HTML shell on /api/vision/console/dashboard (Vue Router subpath)
	req := httptest.NewRequest(http.MethodGet, "/api/vision/console/dashboard", nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/vision/console/dashboard = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data-page=") || !strings.Contains(body, "operator") {
		t.Fatalf("expected Inertia HTML with operator initialUser, got:\n%s", body)
	}
	if !strings.Contains(body, "/api/vision/console/assets/") {
		t.Fatalf("expected Vite manifest asset script tag, got:\n%s", body)
	}

	// 2. X-Inertia JSON visit
	ireq := httptest.NewRequest(http.MethodGet, "/api/vision/console/", nil)
	ireq.Header.Set("Authorization", "Bearer "+signed)
	ireq.Header.Set(pfinertia.HeaderInertia, "true")
	irec := httptest.NewRecorder()
	router.ServeHTTP(irec, ireq)
	if irec.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET = %d", irec.Code)
	}
	var page pfinertia.Page
	if err := json.Unmarshal(irec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode Inertia JSON: %v", err)
	}
	if page.Component != "Console" {
		t.Fatalf("component = %q, want Console", page.Component)
	}
}
