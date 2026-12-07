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
	"github.com/platfarmai/sdk/go/pfclient"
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
				tenant_id INTEGER NOT NULL DEFAULT 1,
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

func TestGitPulseTenantIsolationTokenRedactionProxyAndDigestPush(t *testing.T) {
	gin.SetMode(gin.TestMode)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	_ = os.WriteFile(pubFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644)
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	pfauth.Load()

	sign := func(userID int, role string, tenantID int) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":       "pf-auth",
			"tokenType": "access",
			"userId":    userID,
			"username":  "lead",
			"role":      role,
			"tenantId":  tenantID,
			"exp":       time.Now().Add(time.Hour).Unix(),
		})
		s, _ := tok.SignedString(priv)
		return s
	}
	t1Admin := sign(1, "admin", 1)
	t2Admin := sign(2, "admin", 2)

	db, err := initORM(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("initORM(:memory:): %v", err)
	}
	ormDB = db
	t.Cleanup(func() { ormDB = nil; pfCli = nil })

	r := buildRouter(nil, newAIClient())

	// 1. Tenant 1 creates repo with secret PAT -> response MUST redact token to "********"
	createReq := httptest.NewRequest(http.MethodPost, "/api/gitpulse/repos", strings.NewReader(`{"owner":"acme","name":"secret-repo","token":"ghp_super_secret_pat_12345"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+t1Admin)
	createW := httptest.NewRecorder()
	r.ServeHTTP(createW, createReq)
	if createW.Code != http.StatusOK {
		t.Fatalf("create repo = %d %s", createW.Code, createW.Body.String())
	}
	if strings.Contains(createW.Body.String(), "ghp_super_secret_pat_12345") || !strings.Contains(createW.Body.String(), `"token":"********"`) {
		t.Fatalf("expected token redacted as ********, got: %s", createW.Body.String())
	}

	// 2. PATCH with "********" preserves real token in DB while still redacting response
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/gitpulse/repos/1", strings.NewReader(`{"token":"********","branch":"develop"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq.Header.Set("Authorization", "Bearer "+t1Admin)
	patchW := httptest.NewRecorder()
	r.ServeHTTP(patchW, patchReq)
	if patchW.Code != http.StatusOK {
		t.Fatalf("patch repo = %d %s", patchW.Code, patchW.Body.String())
	}
	stored, err := getRepoForTenant(context.Background(), nil, 1, 1)
	if err != nil || stored.Token != "ghp_super_secret_pat_12345" || stored.Branch != "develop" {
		t.Fatalf("expected raw token preserved in DB, got %+v err=%v", stored, err)
	}

	// 3. Tenant 2 sees 0 repos and gets 404 trying to PATCH/DELETE Tenant 1's repo
	listT2 := httptest.NewRecorder()
	reqListT2 := httptest.NewRequest(http.MethodGet, "/api/gitpulse/repos", nil)
	reqListT2.Header.Set("Authorization", "Bearer "+t2Admin)
	r.ServeHTTP(listT2, reqListT2)
	if listT2.Code != http.StatusOK || strings.Contains(listT2.Body.String(), "secret-repo") {
		t.Fatalf("tenant isolation breach on GET /repos: %s", listT2.Body.String())
	}
	delT2 := httptest.NewRecorder()
	reqDelT2 := httptest.NewRequest(http.MethodDelete, "/api/gitpulse/repos/1", nil)
	reqDelT2.Header.Set("Authorization", "Bearer "+t2Admin)
	r.ServeHTTP(delT2, reqDelT2)
	if delT2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant 2 deletes tenant 1 repo, got %d", delT2.Code)
	}

	// 4. PF_OUTBOUND_PROXY honored by outbound HTTP client
	t.Setenv("PF_OUTBOUND_PROXY", "http://127.0.0.1:17890")
	ghc := newGHClient("")
	tr, ok := ghc.hc.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatalf("expected proxy-configured transport")
	}
	reqProbe, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/a/b", nil)
	pu, err := tr.Proxy(reqProbe)
	if err != nil || pu == nil || pu.Host != "127.0.0.1:17890" {
		t.Fatalf("expected PF_OUTBOUND_PROXY 127.0.0.1:17890, got %v err=%v", pu, err)
	}

	// 5. Optional digest notifications via svc-realtime & svc-notify
	var gotRealtime, gotNotify bool
	mockGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/realtime/publish":
			gotRealtime = true
		case "/api/notify/send":
			gotNotify = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer mockGW.Close()
	pfCli = pfclient.New(pfclient.Config{GatewayURL: mockGW.URL, StaticToken: "svc-tok"})
	pushDigestNotifications(context.Background(), stored, "daily_digest", "今日提交健康", 5)
	if !gotRealtime || !gotNotify {
		t.Fatalf("expected both realtime and notify digest calls, got realtime=%v notify=%v", gotRealtime, gotNotify)
	}
}
