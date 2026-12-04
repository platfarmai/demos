package main

import (
	"context"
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
)

func setupGitPulseAuth(t *testing.T) string {
	t.Helper()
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
	pfauth.Load()

	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"tokenType": "access",
		"userId":    7,
		"username":  "devlead",
		"role":      "admin",
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestGitPulsePformAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := setupGitPulseAuth(t)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open: %v", err)
	}
	sqlFS := fstest.MapFS{
		"001_repos.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE repos (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				owner TEXT NOT NULL,
				name TEXT NOT NULL,
				token TEXT NOT NULL DEFAULT '',
				branch TEXT NOT NULL DEFAULT '',
				default_branch TEXT NOT NULL DEFAULT 'main',
				poll_enabled BOOLEAN NOT NULL DEFAULT 1,
				last_polled_at DATETIME,
				last_commit_at DATETIME,
				created_by TEXT NOT NULL DEFAULT '',
				created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
			);`),
		},
	}
	if err := pform.MigrateSQL(db, sqlFS, "."); err != nil {
		t.Fatalf("pform.MigrateSQL: %v", err)
	}
	ormDB = db
	t.Cleanup(func() { ormDB = nil })

	repoStore := newRepoRepository(db)
	seed := &Repo{Owner: "platfarmai", Name: "core", PollEnabled: true}
	if err := repoStore.Create(context.Background(), seed); err != nil {
		t.Fatalf("repoStore.Create: %v", err)
	}

	r := buildRouter(nil, newAIClient())

	// 1. Initial HTML visit
	req := httptest.NewRequest(http.MethodGet, "/api/gitpulse/console", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/gitpulse/console = %d", rec.Code)
	}
	html := rec.Body.String()
	if !strings.Contains(html, "data-page=") || !strings.Contains(html, "platfarmai") {
		t.Fatalf("expected Inertia HTML with initialRepos containing platfarmai, got:\n%s", html)
	}
	if !strings.Contains(html, "/api/gitpulse/console/assets/") {
		t.Fatalf("expected Vite manifest asset tag, got:\n%s", html)
	}

	// 2. X-Inertia JSON visit
	ireq := httptest.NewRequest(http.MethodGet, "/api/gitpulse/console?tab=trends", nil)
	ireq.Header.Set("Authorization", "Bearer "+token)
	ireq.Header.Set(pfinertia.HeaderInertia, "true")
	irec := httptest.NewRecorder()
	r.ServeHTTP(irec, ireq)
	if irec.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET = %d", irec.Code)
	}
	var page pfinertia.Page
	if err := json.Unmarshal(irec.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal Inertia page: %v", err)
	}
	if page.Component != "Console" || page.Props["initialTab"] != "trends" {
		t.Fatalf("unexpected Inertia page: %+v", page)
	}
}
