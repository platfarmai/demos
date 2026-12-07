package main

import (
	"bytes"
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
	"sync/atomic"
	"testing"
	"time"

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
	pfauth.Load()
	return priv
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

type ragIngestedDoc struct {
	CollectionPath string
	TenantID       int
	Title          string `json:"title"`
	Content        string `json:"content"`
	SourceURL      string `json:"sourceUrl"`
}

type ioFetchedAsset struct {
	SourceURL string `json:"sourceUrl"`
	Filename  string `json:"filename"`
}

type mockScoutPlatform struct {
	mu             sync.Mutex
	ragDocs        []ragIngestedDoc
	ioFetches      []ioFetchedAsset
	realtimeEvents []pfclient.RealtimePushRequest
	auditEvents    []pfclient.AuditEvent
}

func (m *mockScoutPlatform) snapshotRagDocs() []ragIngestedDoc {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ragIngestedDoc, len(m.ragDocs))
	copy(out, m.ragDocs)
	return out
}

func (m *mockScoutPlatform) hasRealtimeEvent(eventName string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ev := range m.realtimeEvents {
		if ev.Event == eventName {
			return true
		}
	}
	return false
}

func newMockPlatformServer(t *testing.T) (*httptest.Server, *mockScoutPlatform, *pfclient.Client) {
	t.Helper()
	state := &mockScoutPlatform{}
	const svcTok = "mock-svc-scout-token"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken": svcTok,
				"expiresIn":   3600,
			})

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/rag/collections/") && strings.HasSuffix(r.URL.Path, "/documents"):
			if r.Header.Get("Authorization") != "Bearer "+svcTok {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "missing service token"})
				return
			}
			var doc ragIngestedDoc
			if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			doc.CollectionPath = r.URL.Path
			if obo := strings.TrimSpace(r.Header.Get("X-PF-User-Token")); obo != "" {
				if claims, err := pfauth.Verify(obo); err == nil {
					doc.TenantID = claims.TenantId
				}
			}
			state.mu.Lock()
			state.ragDocs = append(state.ragDocs, doc)
			state.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/io/fetch-url":
			var in ioFetchedAsset
			_ = json.NewDecoder(r.Body).Decode(&in)
			state.mu.Lock()
			state.ioFetches = append(state.ioFetches, in)
			state.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"taskId": 901, "status": "pending"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/realtime/publish":
			var ev pfclient.RealtimePushRequest
			_ = json.NewDecoder(r.Body).Decode(&ev)
			state.mu.Lock()
			state.realtimeEvents = append(state.realtimeEvents, ev)
			state.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
			var ev pfclient.AuditEvent
			_ = json.NewDecoder(r.Body).Decode(&ev)
			state.mu.Lock()
			state.auditEvents = append(state.auditEvents, ev)
			state.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unhandled mock route " + r.URL.Path})
		}
	}))
	t.Cleanup(srv.Close)

	cli := pfclient.New(pfclient.Config{
		GatewayURL:   srv.URL,
		AuthURL:      srv.URL,
		ClientID:     "svc-scout",
		ClientSecret: "scout-secret",
	})
	return srv, state, cli
}

func doJSONReq(t *testing.T, handler http.Handler, method, path, bearer string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestSvcScoutEndToEnd(t *testing.T) {
	priv := setupTestRSA(t)
	t.Setenv("SCOUT_ALLOW_PRIVATE_FETCH", "1")
	t.Setenv("SCOUT_MIN_HOST_INTERVAL_MS", "5")

	tenantAToken := mintAccessJWT(t, priv, 10, "alice", "admin", 101)
	tenantBToken := mintAccessJWT(t, priv, 20, "bob", "admin", 202)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	if err := initScoutDB(db); err != nil {
		t.Fatalf("migrate scout db: %v", err)
	}

	_, platformState, pfc := newMockPlatformServer(t)

	// Mock Target Website (robots.txt, rich article, RSS 2.0 w/ ETag, list_detail, challenge gate, SPA shell)
	var challengeHits atomic.Int32
	var rssConditional304Hits atomic.Int32
	var targetBaseURL string

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprint(w, "User-agent: *\nDisallow: /private/\nAllow: /public/\n")

		case "/private/secret-roadmap":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, "<html><body><article><h1>Confidential</h1></article></body></html>")

		case "/challenge-gate":
			challengeHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>Just a moment...</title></head><body><div class="cf-turnstile" data-sitekey="demo"></div></body></html>`)

		case "/public/deep-dive":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html>
<html>
<head>
  <title>Zero-Sidecar Agent Mesh Architecture</title>
  <meta name="author" content="Dr. Lin" />
  <meta property="article:published_time" content="2026-12-01T08:00:00Z" />
  <meta name="description" content="Production blueprint for governed multi-agent execution." />
  <script>window.__TRACKER__ = "noise-must-be-stripped";</script>
  <style>.hidden-noise { display:none; }</style>
</head>
<body>
  <nav><a href="/login">Top Navigation Noise</a></nav>
  <div class="meta-bar">
    <span class="price">Enterprise Plan: $299.00/mo</span>
    <span class="author-badge">Verified Fellow · Dr. Lin</span>
  </div>
  <article>
    <h1>Zero-Sidecar Agent Mesh Architecture</h1>
    <p>Modern SaaS platforms require <strong>strict tenant isolation</strong> and <a href="/docs/spec">governed MCP tools</a>.</p>
    <h2>Core Highlights</h2>
    <ul>
      <li>Least-privilege OBO token propagation</li>
      <li>Deterministic credit budget caps</li>
    </ul>
    <table>
      <thead><tr><th>Layer</th><th>Latency</th></tr></thead>
      <tbody><tr><td>East-West Plaintext</td><td>0.4ms</td></tr></tbody>
    </table>
    <img src="/assets/mesh-topology.png" alt="Mesh Topology" />
  </article>
  <footer>Copyright 2026 Footer Noise</footer>
</body>
</html>`)

		case "/feed.xml":
			if r.Header.Get("If-None-Match") == `"rss-etag-v1"` {
				rssConditional304Hits.Add(1)
				w.Header().Set("ETag", `"rss-etag-v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
			w.Header().Set("ETag", `"rss-etag-v1"`)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>PlatFarm Engineering Feed</title>
    <item>
      <title>Agent Mesh 1.0 Released</title>
      <link>%s/public/deep-dive</link>
      <pubDate>Tue, 01 Dec 2026 08:00:00 GMT</pubDate>
      <description>Short teaser triggers full-article Clean Markdown fetch.</description>
    </item>
    <item>
      <title>SQLite Zero-CGO Migrations</title>
      <link>%s/news/post-1</link>
      <pubDate>Wed, 02 Dec 2026 09:00:00 GMT</pubDate>
      <description>Brief summary for post 1.</description>
    </item>
  </channel>
</rss>`, targetBaseURL, targetBaseURL)

		case "/news":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html>
<html><body>
  <main>
    <h1>Industry Intelligence Index</h1>
    <ul>
      <li><a href="/news/post-1">SQLite Zero-CGO Migrations</a></li>
      <li><a href="/news/post-2">Declarative Web Extraction Patterns</a></li>
      <li><a href="/about">About Us Non-Article Link</a></li>
    </ul>
  </main>
</body></html>`)

		case "/news/post-1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>SQLite Zero-CGO Migrations</title></head><body><article><h1>SQLite Zero-CGO Migrations</h1><span class="category-tag">Database</span><p>Run full integration suites in milliseconds without CGO or external containers while keeping PostgreSQL parity.</p></article></body></html>`)

		case "/news/post-2":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>Declarative Web Extraction Patterns</title></head><body><article><h1>Declarative Web Extraction Patterns</h1><span class="category-tag">Intelligence</span><p>Combine clean HTML readability pruning with CSS selector and regex capture rules for structured knowledge ingestion.</p></article></body></html>`)

		case "/spa-app":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>Dynamic SPA Shell</title></head><body><div id="app"></div><script src="/bundle.js"></script></body></html>`)

		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/docs/guide-1</loc></url>
  <url><loc>%s/about</loc></url>
</urlset>`, targetBaseURL, targetBaseURL)

		case "/docs/guide-1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<!doctype html><html><head><title>Sitemap Discovered Guide</title></head><body><article><h1>Sitemap Discovered Guide</h1><p>Structured documentation indexed directly from sitemap XML with path regex filtering.</p></article></body></html>`)

		case "/feed.json":
			w.Header().Set("Content-Type", "application/feed+json; charset=utf-8")
			_, _ = fmt.Fprintf(w, `{
  "version": "https://jsonfeed.org/version/1.1",
  "title": "PlatFarm JSON Feed",
  "items": [
    {
      "id": "jf-1",
      "url": "%s/json-item-1",
      "title": "JSON Feed Intelligence Entry",
      "author": { "name": "JSON Bot" },
      "content_html": "<p>Rich inline JSON Feed body content exceeding one hundred and sixty characters so no secondary HTTP request is required during fast syndication ingestion across multi-tenant clusters.</p>"
    }
  ]
}`, targetBaseURL)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer targetSrv.Close()
	targetBaseURL = targetSrv.URL

	// Mock Optional L2 Browser Worker (SCOUT_BROWSER_URL)
	var browserWorkerCalls atomic.Int32
	browserWorkerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/render" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		browserWorkerCalls.Add(1)
		targetURL := r.URL.Query().Get("url")
		waitSel := r.URL.Query().Get("selector")
		capAPI := r.URL.Query().Get("captureApi")

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":    targetURL,
			"status": 200,
			"headers": map[string]string{
				"content-type": "text/html; charset=utf-8",
			},
			"html": fmt.Sprintf(`<!doctype html><html><head><title>Hydrated Market Dashboard</title></head><body><div id="app"><article id="hydrated"><h1>Hydrated Market Dashboard</h1><span class="ticker-symbol">PF-AI</span><p>Rendered dynamically via browser sandbox (waited=%s, capture=%s) with full telemetry metrics and structured insights.</p></article></div></body></html>`, waitSel, capAPI),
			"capturedPackets": []map[string]any{
				{"endpoint": "/api/v1/metrics", "qps": 1280, "healthy": true},
			},
		})
	}))
	defer browserWorkerSrv.Close()
	t.Setenv("SCOUT_BROWSER_URL", browserWorkerSrv.URL)

	router := newRouter(db, pfc)

	// ── (a) /api/scout/me Contract Trio ─────────────────────────────
	t.Run("AuthContractTrio", func(t *testing.T) {
		code, _ := doJSONReq(t, router, http.MethodGet, "/api/scout/me", "", nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("expected 401 without token, got %d", code)
		}

		code, body := doJSONReq(t, router, http.MethodGet, "/api/scout/me", tenantAToken, nil)
		if code != http.StatusOK {
			t.Fatalf("expected 200 with valid token, got %d (%v)", code, body)
		}
		if body["service"] != "svc-scout" || body["username"] != "alice" || int(body["tenantId"].(float64)) != 101 {
			t.Fatalf("unexpected /me identity payload: %+v", body)
		}

		tampered := tenantAToken[:len(tenantAToken)-2] + "zz"
		code, _ = doJSONReq(t, router, http.MethodGet, "/api/scout/me", tampered, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with tampered token, got %d", code)
		}
	})

	// ── (b) L1 Clean Markdown + Declarative CSS/Regex Extraction ────
	t.Run("L1CleanMarkdownAndDeclarativeRules", func(t *testing.T) {
		code, body := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantAToken, map[string]any{
			"url":        targetSrv.URL + "/public/deep-dive",
			"renderMode": "http",
			"extractRules": []map[string]any{
				{"field": "price", "selector": ".price", "attr": "text", "regex": `\$([0-9.]+)`},
				{"field": "authorBadge", "selector": ".author-badge", "attr": "text"},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("expected 200 on /extract, got %d: %+v", code, body)
		}

		md, _ := body["markdown"].(string)
		if strings.Contains(md, "Top Navigation Noise") || strings.Contains(md, "noise-must-be-stripped") || strings.Contains(md, "Footer Noise") {
			t.Fatalf("expected <nav>, <script>, and <footer> stripped from Clean Markdown, got:\n%s", md)
		}
		for _, wantFragment := range []string{
			"# Zero-Sidecar Agent Mesh Architecture",
			"## Core Highlights",
			"- Least-privilege OBO token propagation",
			"| Layer | Latency |",
			"| East-West Plaintext | 0.4ms |",
			"[governed MCP tools](" + targetSrv.URL + "/docs/spec)",
		} {
			if !strings.Contains(md, wantFragment) {
				t.Fatalf("Clean Markdown missing expected fragment %q; got:\n%s", wantFragment, md)
			}
		}

		extracted, _ := body["extracted"].(map[string]any)
		if extracted["price"] != "299.00" {
			t.Fatalf("expected extracted.price == '299.00', got %v", extracted["price"])
		}
		if extracted["authorBadge"] != "Verified Fellow · Dr. Lin" {
			t.Fatalf("expected extracted.authorBadge == 'Verified Fellow · Dr. Lin', got %v", extracted["authorBadge"])
		}

		imgs, _ := body["images"].([]any)
		if len(imgs) == 0 || imgs[0] != targetSrv.URL+"/assets/mesh-topology.png" {
			t.Fatalf("expected resolved absolute image URL, got %+v", imgs)
		}
	})

	// ── (c) RSS 2.0 + list_detail + Dedup + svc-rag Sync + 304 ETag ─
	var tenantASourceID int64
	t.Run("PipelinesDedupRagSyncAndETag304", func(t *testing.T) {
		// 1. Create RSS 2.0 source with RagCollectionID=42 & ArchiveImages=true
		code, createBody := doJSONReq(t, router, http.MethodPost, "/api/scout/sources", tenantAToken, map[string]any{
			"name":            "PlatFarm RSS Weekly",
			"kind":            "rss",
			"entryUrl":        targetSrv.URL + "/feed.xml",
			"renderMode":      "http",
			"respectRobots":   true,
			"dailyLimit":      50,
			"maxItemsPerRun":  10,
			"ragCollectionId": 42,
			"archiveImages":   true,
		})
		if code != http.StatusCreated {
			t.Fatalf("create RSS source failed (%d): %+v", code, createBody)
		}
		srcMap := createBody["source"].(map[string]any)
		tenantASourceID = int64(srcMap["id"].(float64))

		// First RSS run: should ingest 2 items (enriching short teaser via full-text fetch) & sync both to svc-rag
		code, run1 := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", tenantASourceID), tenantAToken, nil)
		if code != http.StatusOK {
			t.Fatalf("RSS run #1 failed (%d): %+v", code, run1)
		}
		run1Data := run1["run"].(map[string]any)
		if int(run1Data["newItems"].(float64)) != 2 {
			t.Fatalf("expected 2 newItems on RSS run #1, got %+v", run1Data)
		}
		if int(run1Data["ragSyncedCount"].(float64)) != 2 {
			t.Fatalf("expected 2 ragSyncedCount on RSS run #1, got %+v", run1Data)
		}

		ragDocs := platformState.snapshotRagDocs()
		if len(ragDocs) != 2 {
			t.Fatalf("expected 2 documents pushed to mock svc-rag, got %d", len(ragDocs))
		}
		if ragDocs[0].CollectionPath != "/api/rag/collections/42/documents" || ragDocs[0].TenantID != 101 {
			t.Fatalf("unexpected svc-rag OBO/path metadata: %+v", ragDocs[0])
		}
		if !strings.Contains(ragDocs[0].Content, "Least-privilege OBO token propagation") {
			t.Fatalf("expected short RSS summary enriched with full-article Clean Markdown, got: %s", ragDocs[0].Content)
		}
		if !platformState.hasRealtimeEvent("scout.run.completed") {
			t.Fatalf("expected scout.run.completed pushed to svc-realtime")
		}

		// Second RSS run via MCP-compatible POST /api/scout/sources/run: should hit ETag 304 Not Modified and insert 0 duplicates
		code, run2 := doJSONReq(t, router, http.MethodPost, "/api/scout/sources/run", tenantAToken, map[string]any{
			"sourceId": tenantASourceID,
		})
		if code != http.StatusOK {
			t.Fatalf("RSS run #2 failed (%d): %+v", code, run2)
		}
		run2Data := run2["run"].(map[string]any)
		if run2Data["status"] != "not_modified" || run2Data["notModified"] != true || int(run2Data["newItems"].(float64)) != 0 {
			t.Fatalf("expected 304 not_modified with 0 newItems on RSS run #2, got %+v", run2Data)
		}
		if rssConditional304Hits.Load() != 1 {
			t.Fatalf("expected mock RSS server to record 1 conditional 304 hit, got %d", rssConditional304Hits.Load())
		}

		// 2. Create Octoparse list_detail source (/news -> /news/post-1, /news/post-2; /news/post-1 already exists!)
		code, ldCreate := doJSONReq(t, router, http.MethodPost, "/api/scout/sources", tenantAToken, map[string]any{
			"name":            "Industry News List->Detail",
			"kind":            "list_detail",
			"entryUrl":        targetSrv.URL + "/news",
			"renderMode":      "http",
			"ragCollectionId": 42,
			"extractRules": []map[string]any{
				{"field": "category", "selector": ".category-tag", "attr": "text"},
			},
		})
		if code != http.StatusCreated {
			t.Fatalf("create list_detail source failed (%d): %+v", code, ldCreate)
		}
		ldSourceID := int64(ldCreate["source"].(map[string]any)["id"].(float64))

		// Run #1 of list_detail: /news/post-1 is skipped (already ingested via RSS!), only /news/post-2 is newly ingested!
		code, ldRun1 := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", ldSourceID), tenantAToken, nil)
		if code != http.StatusOK {
			t.Fatalf("list_detail run #1 failed (%d): %+v", code, ldRun1)
		}
		ldRun1Data := ldRun1["run"].(map[string]any)
		if int(ldRun1Data["newItems"].(float64)) != 1 || int(ldRun1Data["skippedExisting"].(float64)) != 1 {
			t.Fatalf("expected list_detail run #1 newItems=1 skippedExisting=1, got %+v", ldRun1Data)
		}

		// Run #2 of list_detail: both post-1 and post-2 already exist -> 0 new items!
		code, ldRun2 := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", ldSourceID), tenantAToken, nil)
		if code != http.StatusOK {
			t.Fatalf("list_detail run #2 failed (%d): %+v", code, ldRun2)
		}
		ldRun2Data := ldRun2["run"].(map[string]any)
		if int(ldRun2Data["newItems"].(float64)) != 0 || int(ldRun2Data["skippedExisting"].(float64)) != 2 {
			t.Fatalf("expected list_detail run #2 newItems=0 skippedExisting=2, got %+v", ldRun2Data)
		}

		// Verify total unique items in Tenant A feed == 3 and ragSynced == true
		code, itemsResp := doJSONReq(t, router, http.MethodGet, "/api/scout/items", tenantAToken, nil)
		if code != http.StatusOK {
			t.Fatalf("list items failed (%d): %+v", code, itemsResp)
		}
		if int(itemsResp["total"].(float64)) != 3 {
			t.Fatalf("expected exactly 3 deduplicated items for Tenant A, got %v", itemsResp["total"])
		}
		if len(platformState.snapshotRagDocs()) != 3 {
			t.Fatalf("expected 3 total RAG documents synced across runs, got %d", len(platformState.snapshotRagDocs()))
		}
	})

	// ── (d) Compliance Guards: robots.txt, Turnstile Stop, Tenant Isolation ──
	t.Run("ComplianceGuardsAndTenantIsolation", func(t *testing.T) {
		// 1. Disallowed by /robots.txt
		code, robotsBody := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantAToken, map[string]any{
			"url":           targetSrv.URL + "/private/secret-roadmap",
			"respectRobots": true,
		})
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 for robots-disallowed path, got %d: %+v", code, robotsBody)
		}
		if robotsBody["status"] != "disallowed_by_robots" {
			t.Fatalf("expected status == 'disallowed_by_robots', got %+v", robotsBody)
		}

		// 2. Cloudflare Turnstile / Challenge Gate: MUST immediately stop without retry and emit scout.challenge_blocked
		challengeHits.Store(0)
		code, challBody := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantAToken, map[string]any{
			"url": targetSrv.URL + "/challenge-gate",
		})
		if code != http.StatusUnprocessableEntity && code != http.StatusForbidden {
			t.Fatalf("expected 422/403 on challenge gate, got %d: %+v", code, challBody)
		}
		if challBody["status"] != "blocked_by_challenge" || challBody["code"] != "human_or_official_feed_required" {
			t.Fatalf("expected blocked_by_challenge (human_or_official_feed_required), got %+v", challBody)
		}
		if challengeHits.Load() != 1 {
			t.Fatalf("compliance violation: expected exactly 1 fetch with ZERO retries on challenge gate, got %d hits", challengeHits.Load())
		}
		if !platformState.hasRealtimeEvent("scout.challenge_blocked") {
			t.Fatalf("expected scout.challenge_blocked realtime event emitted on challenge gate")
		}

		// 3. Cross-Tenant Isolation: Tenant B cannot see or trigger Tenant A's sources or items
		code, bSources := doJSONReq(t, router, http.MethodGet, "/api/scout/sources", tenantBToken, nil)
		if code != http.StatusOK || len(bSources["sources"].([]any)) != 0 {
			t.Fatalf("Tenant B should see 0 sources, got %+v", bSources)
		}

		code, bItems := doJSONReq(t, router, http.MethodGet, "/api/scout/items", tenantBToken, nil)
		if code != http.StatusOK || int(bItems["total"].(float64)) != 0 {
			t.Fatalf("Tenant B should see 0 items, got %+v", bItems)
		}

		code, bRun := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", tenantASourceID), tenantBToken, nil)
		if code != http.StatusNotFound {
			t.Fatalf("Tenant B running Tenant A source must fail with 404, got %d (%+v)", code, bRun)
		}

		// 4. SSRF Guard when SCOUT_ALLOW_PRIVATE_FETCH=0
		t.Setenv("SCOUT_ALLOW_PRIVATE_FETCH", "0")
		code, ssrfBody := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantAToken, map[string]any{
			"url": "http://127.0.0.1:8080/internal-admin",
		})
		t.Setenv("SCOUT_ALLOW_PRIVATE_FETCH", "1")
		if code != http.StatusForbidden || ssrfBody["status"] != "ssrf_blocked" {
			t.Fatalf("expected 403 ssrf_blocked on loopback URL when SCOUT_ALLOW_PRIVATE_FETCH=0, got %d: %+v", code, ssrfBody)
		}
	})

	// ── (e) L2 Browser Worker Auto-Fallback on SPA Shell ────────────
	t.Run("L2BrowserWorkerAutoFallbackAndPacketCapture", func(t *testing.T) {
		beforeCalls := browserWorkerCalls.Load()
		code, spaBody := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantAToken, map[string]any{
			"url":               targetSrv.URL + "/spa-app",
			"renderMode":        "auto",
			"waitSelector":      "#hydrated",
			"captureApiPattern": "/api/v1/metrics",
			"saveItem":          true,
			"extractRules": []map[string]any{
				{"field": "ticker", "selector": ".ticker-symbol", "attr": "text"},
			},
		})
		if code != http.StatusOK {
			t.Fatalf("expected 200 on SPA auto-fallback extract, got %d: %+v", code, spaBody)
		}
		if browserWorkerCalls.Load() <= beforeCalls {
			t.Fatalf("expected auto mode to delegate SPA shell to SCOUT_BROWSER_URL /render")
		}
		if spaBody["renderLayer"] != "browser" {
			t.Fatalf("expected renderLayer == 'browser', got %v", spaBody["renderLayer"])
		}
		md, _ := spaBody["markdown"].(string)
		if !strings.Contains(md, "# Hydrated Market Dashboard") || !strings.Contains(md, "waited=#hydrated, capture=/api/v1/metrics") {
			t.Fatalf("expected hydrated Markdown from browser worker, got:\n%s", md)
		}
		extracted, _ := spaBody["extracted"].(map[string]any)
		if extracted["ticker"] != "PF-AI" {
			t.Fatalf("expected extracted.ticker == 'PF-AI', got %v", extracted["ticker"])
		}
		packets, _ := spaBody["capturedPackets"].([]any)
		if len(packets) != 1 {
			t.Fatalf("expected 1 captured API packet from browser worker, got %+v", spaBody["capturedPackets"])
		}
	})

	// ── (f) Sitemap XML, JSON Feed, Daily Quota, and Inertia Console ─
	t.Run("SitemapJSONFeedQuotaAndConsole", func(t *testing.T) {
		// Sitemap source filtered by ^/docs/
		code, smCreate := doJSONReq(t, router, http.MethodPost, "/api/scout/sources", tenantBToken, map[string]any{
			"name":             "Docs Sitemap",
			"kind":             "sitemap",
			"entryUrl":         targetSrv.URL + "/sitemap.xml",
			"articlePathRegex": `^/docs/`,
			"renderMode":       "http",
		})
		if code != http.StatusCreated {
			t.Fatalf("create sitemap source failed (%d): %+v", code, smCreate)
		}
		smID := int64(smCreate["source"].(map[string]any)["id"].(float64))

		code, smRun := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", smID), tenantBToken, nil)
		if code != http.StatusOK {
			t.Fatalf("sitemap run failed (%d): %+v", code, smRun)
		}
		if int(smRun["run"].(map[string]any)["newItems"].(float64)) != 1 {
			t.Fatalf("expected 1 filtered sitemap item, got %+v", smRun["run"])
		}

		// JSON Feed source
		code, jfCreate := doJSONReq(t, router, http.MethodPost, "/api/scout/sources", tenantBToken, map[string]any{
			"name":       "JSON Feed Source",
			"kind":       "rss",
			"entryUrl":   targetSrv.URL + "/feed.json",
			"renderMode": "http",
		})
		if code != http.StatusCreated {
			t.Fatalf("create json feed source failed (%d): %+v", code, jfCreate)
		}
		jfID := int64(jfCreate["source"].(map[string]any)["id"].(float64))
		code, jfRun := doJSONReq(t, router, http.MethodPost, fmt.Sprintf("/api/scout/sources/%d/run", jfID), tenantBToken, nil)
		if code != http.StatusOK || int(jfRun["run"].(map[string]any)["newItems"].(float64)) != 1 {
			t.Fatalf("json feed run failed (%d): %+v", code, jfRun)
		}

		// Keyword search on Tenant B items
		code, searchBody := doJSONReq(t, router, http.MethodGet, "/api/scout/items?q=JSON%20Feed", tenantBToken, nil)
		if code != http.StatusOK || int(searchBody["total"].(float64)) != 1 {
			t.Fatalf("keyword search expected 1 item, got %d: %+v", code, searchBody)
		}

		// Daily quota enforcement (Tenant B already made 3 requests to targetSrv host today; dailyLimit=2 must trigger 429 daily_quota_exceeded)
		code, quotaBody := doJSONReq(t, router, http.MethodPost, "/api/scout/extract", tenantBToken, map[string]any{
			"url":        targetSrv.URL + "/public/deep-dive",
			"dailyLimit": 2,
		})
		if code != http.StatusTooManyRequests || quotaBody["status"] != "daily_quota_exceeded" {
			t.Fatalf("expected 429 daily_quota_exceeded, got %d: %+v", code, quotaBody)
		}

		// Embedded Inertia Console HTML shell
		req := httptest.NewRequest(http.MethodGet, "/api/scout/console", nil)
		req.Header.Set("Authorization", "Bearer "+tenantBToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Console/Index") {
			t.Fatalf("expected 200 Inertia Console HTML page, got %d", rec.Code)
		}
	})

	// ── (g) Cross-Tenant Override Guard & Standalone Optional Sink Degradation ──
	t.Run("SuperAdminOverrideGuardAndOptionalSinkDegradation", func(t *testing.T) {
		superAdminToken := mintAccessJWT(t, priv, 1, "root", "admin", 0)

		// Tenant B admin (tenantId=202) CANNOT override ?tenantId=101 -> 403 Forbidden
		code, denyItems := doJSONReq(t, router, http.MethodGet, "/api/scout/items?tenantId=101", tenantBToken, nil)
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 when tenant admin overrides ?tenantId=101, got %d (%+v)", code, denyItems)
		}
		code, denySources := doJSONReq(t, router, http.MethodGet, "/api/scout/sources?tenantId=101", tenantBToken, nil)
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 when tenant admin overrides sources ?tenantId=101, got %d (%+v)", code, denySources)
		}

		// Platform Superadmin (role="admin", tenantId=0) CAN inspect ?tenantId=101
		code, superItems := doJSONReq(t, router, http.MethodGet, "/api/scout/items?tenantId=101", superAdminToken, nil)
		if code != http.StatusOK || int(superItems["total"].(float64)) < 3 {
			t.Fatalf("expected superadmin ?tenantId=101 to see Tenant A items, got %d (%+v)", code, superItems)
		}

		// Standalone cluster where optional svc-rag, svc-io, svc-realtime return Kong 404
		standaloneGw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/auth/service-token":
				_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "standalone-tok", "expiresIn": 3600})
			case r.Method == http.MethodPost && r.URL.Path == "/api/audit/events":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			default:
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "no Route matched with those values"})
			}
		}))
		defer standaloneGw.Close()

		standalonePfc := pfclient.New(pfclient.Config{
			GatewayURL:   standaloneGw.URL,
			AuthURL:      standaloneGw.URL,
			ClientID:     "svc-scout",
			ClientSecret: "scout-secret",
		})
		standaloneRouter := newRouter(db, standalonePfc)
		tenantCToken := mintAccessJWT(t, priv, 30, "carol", "admin", 303)

		code, meStandalone := doJSONReq(t, standaloneRouter, http.MethodGet, "/api/scout/me", tenantCToken, nil)
		if code != http.StatusOK {
			t.Fatalf("expected 200 on standalone /me, got %d", code)
		}
		caps, _ := meStandalone["capabilities"].(map[string]any)
		if caps["rag"] != false || caps["io"] != false || caps["realtime"] != false {
			t.Fatalf("expected optional capabilities=false when siblings uninstalled, got %+v", caps)
		}

		code, extStandalone := doJSONReq(t, standaloneRouter, http.MethodPost, "/api/scout/extract", tenantCToken, map[string]any{
			"url":      targetSrv.URL + "/public/deep-dive",
			"saveItem": true,
		})
		if code != http.StatusOK {
			t.Fatalf("expected 200 on standalone /extract even without optional siblings, got %d: %+v", code, extStandalone)
		}
	})
}
