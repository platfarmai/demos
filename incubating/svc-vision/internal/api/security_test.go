package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"

	"platfarm/svc-vision/internal/config"
	"platfarm/svc-vision/internal/database"
	"platfarm/svc-vision/internal/models"
)

func setupVisionSecurityEnv(t *testing.T) (*Server, func(userID int, role string, tenantID int) string) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	t.Setenv("VISION_DATABASE_URL", ":memory:")
	// Explicitly leave VISION_MEDIA_SECRET empty to verify P0 32-byte random key generation!
	t.Setenv("VISION_MEDIA_SECRET", "")
	pfauth.Load()

	cfg := &config.Config{}
	cfg.Server.Name = "vision-sec"
	cfg.Server.HTTPPort = 8080
	cfg.Server.WSPort = 8081
	cfg.Storage.Webdav.Password = "webdav-top-secret-pw"
	cfg.Storage.MinIO.SecretKey = "minio-top-secret-key"
	cfg.Alert.Channels.Email.Password = "smtp-top-secret-pw"
	cfg.Alert.Channels.SMS.SecretKey = "sms-top-secret-key"

	if err := database.Init(cfg); err != nil {
		t.Fatalf("database.Init: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := pform.AutoMigrate(database.GetDB(),
		&models.SystemConfig{},
		&models.Camera{},
		&models.Recording{},
		&models.Snapshot{},
		&models.Alert{},
	); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}

	srv := NewServer(cfg, nil, nil, nil, nil)
	mint := func(userID int, role string, tenantID int) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":       "pf-auth",
			"tokenType": "access",
			"userId":    userID,
			"username":  fmt.Sprintf("u%d", userID),
			"role":      role,
			"tenantId":  tenantID,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		s, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return srv, mint
}

func TestEmptyMediaSecretRandomizationAndAntiForgery(t *testing.T) {
	srv, _ := setupVisionSecurityEnv(t)
	if len(srv.mediaSecret) != 32 {
		t.Fatalf("expected 32-byte random mediaSecret when VISION_MEDIA_SECRET is empty, got %d bytes", len(srv.mediaSecret))
	}

	// Forging a token with a 0-byte HMAC key MUST be rejected (401)!
	exp := time.Now().Add(5 * time.Minute).Unix()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("attacker|admin|0|%d", exp)))
	mac := hmac.New(sha256.New, []byte{})
	mac.Write([]byte(payload))
	forged := payload + "." + hex.EncodeToString(mac.Sum(nil))

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/vision/media/minio/list?token="+forged, nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("forged empty-key HMAC token MUST fail with 401, got %d", w.Code)
	}
}

func TestSecretRedactionAdminGuardProbeSSRFAndTenantIsolation(t *testing.T) {
	srv, mint := setupVisionSecurityEnv(t)
	r := srv.Router()

	viewerT1 := mint(10, "user", 1)
	adminT1 := mint(11, "admin", 1)
	adminT2 := mint(21, "admin", 2)
	superAdmin := mint(1, "admin", 0)

	// 1. Secret Redaction on GET /system/config and GET /alerts/config
	for _, path := range []string{"/api/vision/system/config", "/api/vision/alerts/config"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+viewerT1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", path, w.Code)
		}
		body := w.Body.String()
		for _, leaked := range []string{"webdav-top-secret-pw", "minio-top-secret-key", "smtp-top-secret-pw", "sms-top-secret-key"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("plaintext secret %q leaked in GET %s: %s", leaked, path, body)
			}
		}
		if !strings.Contains(body, "********") {
			t.Fatalf("expected ******** redaction in GET %s, got: %s", path, body)
		}
	}

	// 2. Viewer CANNOT write /system/config or /alerts/config; Admin CAN and "********" preserves secrets
	for _, path := range []string{"/api/vision/system/config", "/api/vision/alerts/config"} {
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+viewerT1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("viewer PUT %s returned %d, want 403", path, w.Code)
		}
	}

	putAlert := httptest.NewRequest(http.MethodPut, "/api/vision/alerts/config", strings.NewReader(`{"enabled":true,"channels":{"email":{"enabled":true,"password":"********"},"sms":{"enabled":true,"secret_key":"********"}}}`))
	putAlert.Header.Set("Content-Type", "application/json")
	putAlert.Header.Set("Authorization", "Bearer "+adminT1)
	wPut := httptest.NewRecorder()
	r.ServeHTTP(wPut, putAlert)
	if wPut.Code != http.StatusOK {
		t.Fatalf("admin PUT /alerts/config failed: %d %s", wPut.Code, wPut.Body.String())
	}
	if srv.cfg.Alert.Channels.Email.Password != "smtp-top-secret-pw" || srv.cfg.Alert.Channels.SMS.SecretKey != "sms-top-secret-key" {
		t.Fatalf("masked update overwrote underlying alert secrets: %+v", srv.cfg.Alert.Channels)
	}

	// 3. /cameras/discover and /cameras/probe restricted strictly to SuperAdmin, blocking core-net & metadata IPs
	for _, tok := range []string{viewerT1, adminT1} {
		for _, path := range []string{"/api/vision/cameras/discover", "/api/vision/cameras/probe?ip=192.168.1.50"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("non-superadmin GET %s returned %d, want 403", path, w.Code)
			}
		}
	}

	for _, blocked := range []string{
		"/api/vision/cameras/probe?ip=169.254.169.254",
		"/api/vision/cameras/probe?ip=auth:8080",
		"/api/vision/cameras/probe?ip=svc-config",
		"/api/vision/cameras/probe?ip=127.0.0.1",
		"/api/vision/cameras/discover?network=169.254.0.0/16",
		"/api/vision/cameras/discover?network=127.0.0.0/8",
	} {
		req := httptest.NewRequest(http.MethodGet, blocked, nil)
		req.Header.Set("Authorization", "Bearer "+superAdmin)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("SSRF target %s returned %d, want 403", blocked, w.Code)
		}
	}

	// Superadmin probing allowed LAN IP passes guard (200 with offline manager)
	okProbe := httptest.NewRequest(http.MethodGet, "/api/vision/cameras/probe?ip=192.168.10.25", nil)
	okProbe.Header.Set("Authorization", "Bearer "+superAdmin)
	wProbe := httptest.NewRecorder()
	r.ServeHTTP(wProbe, okProbe)
	if wProbe.Code != http.StatusOK {
		t.Fatalf("superadmin valid LAN probe returned %d, want 200", wProbe.Code)
	}

	// 4. Multi-tenant scoping across cameras, recordings, and alerts
	db := database.GetDB()
	camT2 := &models.Camera{TenantID: 2, Name: "Tenant2 Vault Cam", Protocol: "onvif", IP: "192.168.20.10", Port: 554}
	if err := db.Create(camT2).Error; err != nil {
		t.Fatal(err)
	}
	recT2 := &models.Recording{TenantID: 2, CameraID: camT2.ID, StartTime: time.Now().Add(-time.Minute), EndTime: time.Now(), FilePath: "t2.mp4"}
	_ = db.Create(recT2).Error
	alertT2 := &models.Alert{TenantID: 2, CameraID: camT2.ID, Type: "motion", Message: "T2 motion"}
	_ = db.Create(alertT2).Error

	// Tenant 1 admin sees 0 cameras, 0 recordings, 0 alerts, and gets 404 on Tenant 2 IDs
	for _, listPath := range []string{"/api/vision/cameras", "/api/vision/recordings", "/api/vision/analytics/alerts"} {
		req := httptest.NewRequest(http.MethodGet, listPath, nil)
		req.Header.Set("Authorization", "Bearer "+adminT1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", listPath, w.Code)
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if int(out["total"].(float64)) != 0 {
			t.Fatalf("tenant 1 leaked tenant 2 rows on %s: %v", listPath, out)
		}
	}

	for _, itemPath := range []string{
		fmt.Sprintf("/api/vision/cameras/%d", camT2.ID),
		fmt.Sprintf("/api/vision/recordings/%d", recT2.ID),
		fmt.Sprintf("/api/vision/analytics/alerts/%d", alertT2.ID),
	} {
		req := httptest.NewRequest(http.MethodGet, itemPath, nil)
		req.Header.Set("Authorization", "Bearer "+adminT1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("tenant 1 GET %s = %d, want 404", itemPath, w.Code)
		}
	}

	// Tenant 2 admin sees its own camera!
	reqT2 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/vision/cameras/%d", camT2.ID), nil)
	reqT2.Header.Set("Authorization", "Bearer "+adminT2)
	wT2 := httptest.NewRecorder()
	r.ServeHTTP(wT2, reqT2)
	if wT2.Code != http.StatusOK {
		t.Fatalf("tenant 2 GET own camera = %d, want 200", wT2.Code)
	}
}
