package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
)

func setupTestRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubPath)
	t.Setenv("PF_ACCEPT_SERVICE_TOKENS", "*")
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "1")
	pfauth.Load()
	return priv
}

type stubDNSResolver struct {
	cnames map[string]string
	txts   map[string][]string
}

func (r *stubDNSResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if v, ok := r.cnames[h]; ok {
		return v, nil
	}
	return "", fmt.Errorf("cname not found for %s", h)
}

func (r *stubDNSResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	k := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	if v, ok := r.txts[k]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("txt not found for %s", k)
}

func mintAccessJWT(t *testing.T, priv *rsa.PrivateKey, userID int, username, role string, tenantID int) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "access",
		"userId":    userID,
		"username":  username,
		"role":      role,
		"tenantId":  tenantID,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func mintServiceJWT(t *testing.T, priv *rsa.PrivateKey, svc string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"aud":       "platfarm",
		"tokenType": "service",
		"svc":       svc,
		"scopes":    []string{"domains.read", "domains.write"},
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func newTestDB(t *testing.T) *server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	if err := pform.AutoMigrate(db, &DomainSite{}, &CustomDomain{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return newServer(db, nil)
}

func doReq(t *testing.T, r http.Handler, method, path, token string, body any, extraHeaders ...[2]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, h := range extraHeaders {
		req.Header.Set(h[0], h[1])
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestMigrationsSQLiteCompat(t *testing.T) {
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("MigrateSQL failed: %v", err)
	}
	// Idempotent second call
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("second MigrateSQL failed: %v", err)
	}
}

func TestComputeOnBrandAndHostNormalization(t *testing.T) {
	cases := []struct {
		hex  string
		want string
	}{
		{"#111827", "#ffffff"},
		{"#2563eb", "#ffffff"},
		{"#000000", "#ffffff"},
		{"#ffffff", "#17120a"},
		{"#facc15", "#17120a"},
		{"#a3e635", "#17120a"},
		{"", ""},
		{"not-a-hex", ""},
	}
	for _, tc := range cases {
		if got := computeOnBrand(tc.hex); got != tc.want {
			t.Errorf("computeOnBrand(%q) = %q, want %q", tc.hex, got, tc.want)
		}
	}

	hostCases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"Docs.Example.COM:443", "docs.example.com", false},
		{"app.acme.io.", "app.acme.io", false},
		{"  SHOP.TEST.LOCAL:8080  ", "shop.test.local", false},
		{"", "", true},
		{"bad host.com", "", true},
		{"https://acme.com", "", true},
		{"acme.com:99999", "", true},
		{"-bad.com", "", true},
	}
	for _, tc := range hostCases {
		got, err := normalizeHost(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("normalizeHost(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if cfManageable("app.local") || cfManageable("dev.localhost") || cfManageable("foo.test") || cfManageable("127.0.0.1") || cfManageable("localhost") {
		t.Fatal("expected local/reserved/IP hosts to be rejected by cfManageable")
	}
	if !cfManageable("docs.acme.com") {
		t.Fatal("expected public domain docs.acme.com to be manageable")
	}
}

func TestTenantIsolationAndResolve(t *testing.T) {
	priv := setupTestRSA(t)
	s := newTestDB(t)
	r := s.router()

	t1Tok := mintAccessJWT(t, priv, 10, "alice", "admin", 1)
	t2Tok := mintAccessJWT(t, priv, 20, "bob", "admin", 2)
	svcTok := mintServiceJWT(t, priv, "edge-renderer")

	// Contract probe (/me) + health/metrics
	if rec := doReq(t, r, http.MethodGet, "/api/domains/me", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token /me expected 401, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/api/domains/me", t1Tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("valid token /me expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/api/domains/me", t1Tok[:len(t1Tok)-2]+"xx", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered token /me expected 401, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/readyz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("readyz expected 200, got %d", rec.Code)
	}
	if rec := doReq(t, r, http.MethodGet, "/metrics", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("metrics expected 200, got %d", rec.Code)
	}

	// Tenant 1 creates site "portal" with dark brandColor -> onBrandColor = #ffffff
	rec := doReq(t, r, http.MethodPost, "/api/domains/sites", t1Tok, map[string]any{
		"siteKey":     "portal",
		"name":        "Acme Portal",
		"tagline":     "Unified Developer Docs",
		"themePreset": "minimal",
		"brandColor":  "#1d4ed8",
		"locale":      "en-US",
		"currency":    "USD",
		"seo":         map[string]any{"title": "Acme Docs", "description": "API reference"},
		"meta":        map[string]any{"plan": "enterprise"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create site t1: got %d body=%s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Site DomainSite `json:"site"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createResp)
	if createResp.Site.OnBrandColor != "#ffffff" {
		t.Fatalf("expected onBrandColor #ffffff, got %q", createResp.Site.OnBrandColor)
	}

	// Tenant 1 binds primary domain and secondary alias
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/portal/domains", t1Tok, map[string]any{
		"host":      "Docs.Acme.COM.:443",
		"isPrimary": true,
		"tlsStatus": "active",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bind primary domain: got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/portal/domains", t1Tok, map[string]any{
		"host":      "www.acme.com",
		"isPrimary": false,
		"tlsStatus": "active",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bind alias domain: got %d body=%s", rec.Code, rec.Body.String())
	}

	// Tenant 2 cannot see Tenant 1's site
	if rec := doReq(t, r, http.MethodGet, "/api/domains/sites/portal", t2Tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("tenant 2 should not see tenant 1 site, got %d", rec.Code)
	}

	// Tenant 2 can create its OWN site with the same siteKey ("portal")
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites", t2Tok, map[string]any{
		"siteKey":    "portal",
		"name":       "Beta Storefront",
		"brandColor": "#facc15",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("tenant 2 same siteKey expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Tenant 2 CANNOT steal Tenant 1's globally unique host
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/portal/domains", t2Tok, map[string]any{
		"host": "docs.acme.com",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate global host expected 409, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Tenant 2 user token gets 404 when resolving Tenant 1's host
	if rec := doReq(t, r, http.MethodGet, "/api/domains/resolve?host=docs.acme.com", t2Tok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("tenant 2 user resolve of tenant 1 host expected 404, got %d", rec.Code)
	}

	// Service token resolves Tenant 1's alias host globally and returns primaryHost = docs.acme.com
	rec = doReq(t, r, http.MethodGet, "/api/domains/resolve?host=WWW.ACME.COM:443", svcTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("service resolve expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resBody struct {
		Host         string         `json:"host"`
		PrimaryHost  string         `json:"primaryHost"`
		TenantID     int            `json:"tenantId"`
		OnBrandColor string         `json:"onBrandColor"`
		SEO          map[string]any `json:"seo"`
		Meta         map[string]any `json:"meta"`
		Site         DomainSite     `json:"site"`
		Domain       CustomDomain   `json:"domain"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resBody); err != nil {
		t.Fatal(err)
	}
	if resBody.Host != "www.acme.com" || resBody.PrimaryHost != "docs.acme.com" || resBody.TenantID != 1 {
		t.Fatalf("unexpected resolve payload: %+v", resBody)
	}
	if resBody.OnBrandColor != "#ffffff" || resBody.SEO["title"] != "Acme Docs" || resBody.Meta["plan"] != "enterprise" {
		t.Fatalf("unexpected theme/seo/meta: onBrand=%q seo=%v meta=%v", resBody.OnBrandColor, resBody.SEO, resBody.Meta)
	}
}

func TestDynamicConfigAndCloudflareLifecycle(t *testing.T) {
	priv := setupTestRSA(t)
	tok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// 1. Mock Cloudflare for SaaS API server
	var (
		cfMu         sync.Mutex
		cfHostnames  = map[string]*cfHostname{}
		cfDeletedIDs = []string{}
		cfCreatedSeq = 0
		forceDupHost = "adopt.example.com"
	)
	// Pre-seed duplicate hostnames in CF: one with verified CNAME ownership, one owned by an external customer.
	cfHostnames["cf-adopted-1"] = &cfHostname{
		ID:       "cf-adopted-1",
		Hostname: forceDupHost,
		Status:   "pending",
	}
	cfHostnames["cf-adopted-1"].SSL.Status = "pending_validation"
	cfHostnames["cf-foreign-99"] = &cfHostname{
		ID:       "cf-foreign-99",
		Hostname: "foreign-taken.example.com",
		Status:   "active",
	}
	cfHostnames["cf-foreign-99"].SSL.Status = "active"

	cfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cf-secret-token-xyz" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":10000,"message":"bad token"}]}`))
			return
		}
		cfMu.Lock()
		defer cfMu.Unlock()

		prefix := "/zones/zone-999/custom_hostnames"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)

		switch {
		case r.Method == http.MethodPost && rest == "":
			var body struct {
				Hostname string `json:"hostname"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, existing := range cfHostnames {
				if strings.EqualFold(existing.Hostname, body.Hostname) {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1406,"message":"Duplicate custom hostname"}]}`))
					return
				}
			}
			cfCreatedSeq++
			id := fmt.Sprintf("cf-hn-%d", cfCreatedSeq)
			h := &cfHostname{
				ID:       id,
				Hostname: body.Hostname,
				Status:   "pending",
			}
			h.SSL.Status = "pending_validation"
			h.SSL.Method = "http"
			h.SSL.ValidationRecords = []cfValidationRecord{
				{TxtName: "_acme-challenge." + body.Hostname, TxtValue: "dcv-token-123"},
			}
			h.OwnershipVerification = &struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Value string `json:"value"`
			}{Type: "txt", Name: "_cf-custom-hostname." + body.Hostname, Value: "own-val-456"}
			cfHostnames[id] = h
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": h})

		case r.Method == http.MethodGet && rest == "":
			qHost := r.URL.Query().Get("hostname")
			var list []*cfHostname
			for _, h := range cfHostnames {
				if strings.EqualFold(h.Hostname, qHost) {
					list = append(list, h)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": list})

		case r.Method == http.MethodGet && strings.HasPrefix(rest, "/"):
			id := strings.TrimPrefix(rest, "/")
			h, ok := cfHostnames[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":1436,"message":"not found"}]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": h})

		case r.Method == http.MethodDelete && strings.HasPrefix(rest, "/"):
			id := strings.TrimPrefix(rest, "/")
			delete(cfHostnames, id)
			cfDeletedIDs = append(cfDeletedIDs, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]any{"id": id}})
		}
	}))
	defer cfSrv.Close()

	// 2. Mock PlatFarm gateway serving svc-config (/api/config/watch) & svc-audit (/api/audit/events)
	var (
		pfMu        sync.Mutex
		configCalls int
		auditEvents []pfclient.AuditEvent
	)
	pfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/config/watch":
			pfMu.Lock()
			configCalls++
			pfMu.Unlock()
			_ = json.NewEncoder(w).Encode(pfclient.ConfigWatchResponse{
				Changed: true,
				Version: 3,
				Configs: map[string]string{
					"cf_api_token":    "cf-secret-token-xyz",
					"cf_zone_id":      "zone-999",
					"cf_cname_target": "fallback.platfarm.io",
					"cf_ssl_method":   "http",
					"cf_api_base_url": cfSrv.URL,
				},
			})
		case r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			pfMu.Lock()
			auditEvents = append(auditEvents, ev)
			pfMu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pfSrv.Close()

	gin.SetMode(gin.TestMode)
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := pform.AutoMigrate(db, &DomainSite{}, &CustomDomain{}); err != nil {
		t.Fatal(err)
	}
	pfc := pfclient.New(pfclient.Config{GatewayURL: pfSrv.URL, StaticToken: "svc-test-token"})
	s := newServer(db, pfc)
	s.dnsResolver = &stubDNSResolver{
		cnames: map[string]string{
			forceDupHost:                "fallback.platfarm.io.",
			"foreign-taken.example.com": "other-vendor.example.net.",
		},
	}
	r := s.router()

	// 3. Verify GET /api/domains/integrations loads dynamically from svc-config, caches (30s), and NEVER leaks token
	rec := doReq(t, r, http.MethodGet, "/api/domains/integrations", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("integrations expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "cf-secret-token-xyz") {
		t.Fatal("integrations response leaked cf_api_token!")
	}
	var intResp struct {
		Cloudflare struct {
			Enabled     bool   `json:"enabled"`
			CNAMETarget string `json:"cnameTarget"`
			SSLMethod   string `json:"sslMethod"`
			Source      string `json:"source"`
		} `json:"cloudflare"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &intResp)
	if !intResp.Cloudflare.Enabled || intResp.Cloudflare.Source != "svc-config" || intResp.Cloudflare.CNAMETarget != "fallback.platfarm.io" {
		t.Fatalf("unexpected integrations payload: %+v", intResp.Cloudflare)
	}
	// Second call within 30s TTL must hit cache
	_ = doReq(t, r, http.MethodGet, "/api/domains/integrations", tok, nil)
	pfMu.Lock()
	if configCalls != 1 {
		t.Fatalf("expected 1 svc-config call due to 30s TTL cache, got %d", configCalls)
	}
	pfMu.Unlock()

	// 4. Create site and bind fresh domain -> creates CF hostname + extracts routing/ownership/cert records
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites", tok, map[string]any{
		"siteKey": "saas-app",
		"name":    "SaaS App",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create site failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/saas-app/domains", tok, map[string]any{
		"host":      "app.customer.io",
		"isPrimary": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bind domain failed: %d %s", rec.Code, rec.Body.String())
	}
	var bindResp struct {
		Domain CustomDomain `json:"domain"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bindResp)
	if bindResp.Domain.CFHostnameID != "cf-hn-1" || bindResp.Domain.TLSStatus != "pending" {
		t.Fatalf("unexpected bound domain: %+v", bindResp.Domain)
	}
	var verRecs []verificationRecord
	_ = json.Unmarshal(bindResp.Domain.VerificationRecords, &verRecs)
	if len(verRecs) != 3 {
		t.Fatalf("expected 3 verification records (routing/ownership/certificate), got %d: %+v", len(verRecs), verRecs)
	}

	// 5. Bind duplicate-in-CF host (1406):
	//    a) External customer's Cloudflare hostname WITHOUT matching DNS ownership MUST be rejected with 409 domain_already_registered_on_cloudflare!
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/saas-app/domains", tok, map[string]any{
		"host": "foreign-taken.example.com",
	})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "domain_already_registered_on_cloudflare") {
		t.Fatalf("expected 409 domain_already_registered_on_cloudflare for foreign 1406 host, got %d %s", rec.Code, rec.Body.String())
	}

	//    b) Host with verified DNS CNAME pointing to fallback.platfarm.io AND unowned in DB adopts cf-adopted-1!
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/saas-app/domains", tok, map[string]any{
		"host": forceDupHost,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bind 1406-adopt domain failed: %d %s", rec.Code, rec.Body.String())
	}
	var adoptResp struct {
		Domain CustomDomain `json:"domain"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &adoptResp)
	if adoptResp.Domain.CFHostnameID != "cf-adopted-1" {
		t.Fatalf("expected adopted CFHostnameID cf-adopted-1, got %q", adoptResp.Domain.CFHostnameID)
	}

	// 6. Promote app.customer.io in mock CF to active -> manual Refresh promotes DB status + verifiedAt
	cfMu.Lock()
	cfHostnames["cf-hn-1"].Status = "active"
	cfHostnames["cf-hn-1"].SSL.Status = "active"
	cfHostnames["cf-adopted-1"].Status = "active"
	cfHostnames["cf-adopted-1"].SSL.Status = "active"
	cfMu.Unlock()

	rec = doReq(t, r, http.MethodPost, fmt.Sprintf("/api/domains/sites/saas-app/domains/%d/refresh", bindResp.Domain.ID), tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh domain failed: %d %s", rec.Code, rec.Body.String())
	}
	var refResp struct {
		Domain CustomDomain `json:"domain"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &refResp)
	if refResp.Domain.TLSStatus != "active" || refResp.Domain.VerifiedAt == nil {
		t.Fatalf("expected active + verifiedAt, got status=%q verifiedAt=%v", refResp.Domain.TLSStatus, refResp.Domain.VerifiedAt)
	}

	// 7. Background poller promotes adopted domain from pending -> active automatically
	s.pollCloudflare(context.Background())
	polled, err := s.globalDomains.Find(context.Background(), adoptResp.Domain.ID)
	if err != nil || polled.TLSStatus != "active" {
		t.Fatalf("expected background poll to promote adopted domain to active, got err=%v status=%v", err, polled)
	}

	// 7b. Bind a manual domain, then promote it into Cloudflare via ?provision=true
	rec = doReq(t, r, http.MethodPost, "/api/domains/sites/saas-app/domains", tok, map[string]any{
		"host":   "manual-upgrade.customer.io",
		"manual": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bind manual domain failed: %d %s", rec.Code, rec.Body.String())
	}
	var manResp struct {
		Domain CustomDomain `json:"domain"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &manResp)
	if manResp.Domain.CFHostnameID != "" {
		t.Fatalf("expected empty CFHostnameID for manual bind, got %q", manResp.Domain.CFHostnameID)
	}
	rec = doReq(t, r, http.MethodPost, fmt.Sprintf("/api/domains/sites/saas-app/domains/%d/refresh?provision=true", manResp.Domain.ID), tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("provision refresh failed: %d %s", rec.Code, rec.Body.String())
	}
	var provResp struct {
		Domain CustomDomain `json:"domain"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &provResp)
	if provResp.Domain.CFHostnameID == "" {
		t.Fatalf("expected CFHostnameID populated after ?provision=true")
	}

	// 8. Unbind domain -> deletes from Cloudflare & DB
	rec = doReq(t, r, http.MethodDelete, fmt.Sprintf("/api/domains/sites/saas-app/domains/%d", bindResp.Domain.ID), tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete domain failed: %d %s", rec.Code, rec.Body.String())
	}
	cfMu.Lock()
	deletedCount := len(cfDeletedIDs)
	cfMu.Unlock()
	if deletedCount != 1 || cfDeletedIDs[0] != "cf-hn-1" {
		t.Fatalf("expected CF delete of cf-hn-1, got %v", cfDeletedIDs)
	}

	// Give async audit goroutines a brief moment to complete
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pfMu.Lock()
		n := len(auditEvents)
		pfMu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pfMu.Lock()
	if len(auditEvents) < 4 {
		t.Fatalf("expected >=4 async audit events, got %d", len(auditEvents))
	}
	pfMu.Unlock()
}

func TestConfigEnvFallback(t *testing.T) {
	t.Setenv("CF_API_TOKEN", "env-token")
	t.Setenv("CF_ZONE_ID", "env-zone")
	t.Setenv("CF_CNAME_TARGET", "Edge.Fallback.COM.")
	t.Setenv("CF_SSL_METHOD", "txt")

	res := newConfigResolver(nil)
	cfg, cli := res.Resolve(context.Background())
	if !cfg.Enabled || cli == nil || cfg.Source != "env" {
		t.Fatalf("expected env fallback enabled, got %+v", cfg)
	}
	if cfg.CNAMETarget != "edge.fallback.com" || cfg.SSLMethod != "txt" {
		t.Fatalf("unexpected normalized env config: %+v", cfg)
	}
}

func TestInertiaConsoleHTMLAndJSON(t *testing.T) {
	priv := setupTestRSA(t)
	s := newTestDB(t)
	r := s.router()
	tok := mintAccessJWT(t, priv, 1, "admin", "admin", 1)

	// Seed a site so Inertia props are populated
	_ = doReq(t, r, http.MethodPost, "/api/domains/sites", tok, map[string]any{
		"siteKey": "docs",
		"name":    "Docs Hub",
	})

	// 1. Standard browser HTML visit
	rec := doReq(t, r, http.MethodGet, "/api/domains/console", tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("console HTML expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html, got %q", ct)
	}
	html := rec.Body.String()
	if !strings.Contains(html, "Console/Index") || !strings.Contains(html, "/platform/ui/v1/pf-ui.js") {
		t.Fatalf("console HTML missing Inertia component or pf-ui head: %s", html)
	}

	// 2. X-Inertia JSON visit
	rec = doReq(t, r, http.MethodGet, "/api/domains/console", tok, nil, [2]string{"X-Inertia", "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("console X-Inertia JSON expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Inertia") != "true" {
		t.Fatalf("expected X-Inertia: true response header")
	}
	var page struct {
		Component string         `json:"component"`
		Props     map[string]any `json:"props"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode inertia json: %v", err)
	}
	if page.Component != "Console/Index" {
		t.Fatalf("expected component Console/Index, got %q", page.Component)
	}
	for _, key := range []string{"auth", "integrations", "sites", "domains"} {
		if _, ok := page.Props[key]; !ok {
			t.Fatalf("missing inertia prop %q in %v", key, page.Props)
		}
	}
}

func TestDomainsRBACAndCFBaseURLSSRFGuard(t *testing.T) {
	priv := setupTestRSA(t)
	s := newTestDB(t)
	r := s.router()

	userTok := mintAccessJWT(t, priv, 99, "member", "user", 1)
	if rec := doReq(t, r, http.MethodPost, "/api/domains/sites", userTok, map[string]any{
		"siteKey": "unauth-site",
		"name":    "Blocked",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin user on POST /sites, got %d", rec.Code)
	}

	// Custom CF_API_BASE_URL pointing to internal/metadata host must be rejected when PFNET_ALLOW_LOCAL_TEST=0
	t.Setenv("PFNET_ALLOW_LOCAL_TEST", "0")
	for _, badBase := range []string{"http://169.254.169.254/latest", "http://auth:8080", "http://127.0.0.1:8080"} {
		if cli := newCFClient("tok", "zone", badBase, "fallback.platfarm.io", "http"); cli != nil {
			t.Fatalf("expected newCFClient to reject unsafe CF_API_BASE_URL %q", badBase)
		}
	}
}
