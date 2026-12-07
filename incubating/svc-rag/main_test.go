package main

import (
	"bytes"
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
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pform"
)

type testKeyRing struct {
	priv *rsa.PrivateKey
}

func setupTestKeyRing(t *testing.T) *testKeyRing {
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
	return &testKeyRing{priv: priv}
}

func (kr *testKeyRing) mintUserJWT(t *testing.T, userID int, username, role string, tenantID int) string {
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
	signed, err := tok.SignedString(kr.priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func doJSONReq(t *testing.T, r http.Handler, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMeAuthContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	kr := setupTestKeyRing(t)
	token := kr.mintUserJWT(t, 7, "alice", "admin", 101)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRagDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	// 1. Missing token -> 401
	wNoAuth := doJSONReq(t, r, http.MethodGet, "/api/rag/me", "", nil)
	if wNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d: %s", wNoAuth.Code, wNoAuth.Body.String())
	}

	// 2. Valid token -> 200 with identity claims
	wOK := doJSONReq(t, r, http.MethodGet, "/api/rag/me", token, nil)
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d: %s", wOK.Code, wOK.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(wOK.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["service"] != "svc-rag" || me["username"] != "alice" || int(me["tenantId"].(float64)) != 101 {
		t.Fatalf("unexpected /api/rag/me payload: %#v", me)
	}

	// 3. Tampered token -> 401
	tampered := token[:len(token)-2] + "xx"
	wBad := doJSONReq(t, r, http.MethodGet, "/api/rag/me", tampered, nil)
	if wBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with tampered token, got %d: %s", wBad.Code, wBad.Body.String())
	}
}

func TestCollectionIngestHybridQueryAndTenantIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	kr := setupTestKeyRing(t)
	tenantAToken := kr.mintUserJWT(t, 10, "tenantA_admin", "admin", 101)
	tenantBToken := kr.mintUserJWT(t, 20, "tenantB_admin", "admin", 202)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRagDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	// 1. Tenant A creates a collection
	wCol := doJSONReq(t, r, http.MethodPost, "/api/rag/collections", tenantAToken, map[string]any{
		"name":         "平台架构与计费知识库",
		"description":  "收录 PlatFarm 微服务网关、账本扣费与数据库迁移规范",
		"chunkSize":    220,
		"chunkOverlap": 40,
		"embedMode":    "local-hash",
	})
	if wCol.Code != http.StatusCreated {
		t.Fatalf("create collection failed: %d %s", wCol.Code, wCol.Body.String())
	}
	var colResp struct {
		Collection RagCollection `json:"collection"`
	}
	_ = json.Unmarshal(wCol.Body.Bytes(), &colResp)
	colID := colResp.Collection.ID
	if colID <= 0 || colResp.Collection.TenantID != 101 {
		t.Fatalf("invalid created collection: %+v", colResp.Collection)
	}

	// 2. Tenant A ingests 2 distinct Chinese/English technical documents
	docBilling := `# 多租户钱包与幂等扣费规范 (svc-billing)
svc-billing 采用 PostgreSQL SELECT FOR UPDATE 悲观行锁保护租户额度钱包余额，彻底杜绝高并发请求下的余额超扣与负值风险。
每次调用 POST /api/billing/charge 扣减积分时必须传入全局唯一的 idempotencyKey 幂等键，重复重试会安全返回原始流水而不会二次扣款。`

	docGateway := `# Zero-Downtime Gateway & Schema Migration Guide
PlatFarm uses Kong DB-less gateway listening on port 18000 with hot memory reload via /config on port 8001 so installing plugins never drops active HTTP connections.
On startup, pform.MigrateSQL acquires a PostgreSQL session pg_advisory_lock to serialize concurrent DDL migrations across multi-host replicas.`

	wDoc1 := doJSONReq(t, r, http.MethodPost, "/api/rag/collections/1/documents", tenantAToken, map[string]any{
		"title":     "多租户钱包与幂等扣费规范",
		"sourceUrl": "https://docs.platfarm.local/svc-billing",
		"content":   docBilling,
	})
	if wDoc1.Code != http.StatusCreated {
		t.Fatalf("ingest doc1 failed: %d %s", wDoc1.Code, wDoc1.Body.String())
	}

	wDoc2 := doJSONReq(t, r, http.MethodPost, "/api/rag/collections/1/documents", tenantAToken, map[string]any{
		"title":     "Zero-Downtime Gateway & Schema Migration Guide",
		"sourceUrl": "https://docs.platfarm.local/gateway-migrations",
		"content":   docGateway,
	})
	if wDoc2.Code != http.StatusCreated {
		t.Fatalf("ingest doc2 failed: %d %s", wDoc2.Code, wDoc2.Body.String())
	}

	// Verify collection doc_count & chunk_count updated transactionally
	wListA := doJSONReq(t, r, http.MethodGet, "/api/rag/collections", tenantAToken, nil)
	if wListA.Code != http.StatusOK {
		t.Fatalf("list collections failed: %d %s", wListA.Code, wListA.Body.String())
	}
	var listAResp struct {
		Collections []RagCollection `json:"collections"`
	}
	_ = json.Unmarshal(wListA.Body.Bytes(), &listAResp)
	if len(listAResp.Collections) != 1 || listAResp.Collections[0].DocCount != 2 || listAResp.Collections[0].ChunkCount < 2 {
		t.Fatalf("expected docCount=2 and chunkCount>=2, got %+v", listAResp.Collections)
	}

	// 3. Hybrid Query #1 (Chinese + technical identifier -> must rank Doc 1 #1 with rrfScore > 0)
	wQ1 := doJSONReq(t, r, http.MethodPost, "/api/rag/query", tenantAToken, map[string]any{
		"collectionId": colID,
		"query":        "svc-billing 如何通过 FOR UPDATE 行锁和 idempotencyKey 防止并发超扣？",
		"topK":         3,
		"alpha":        0.5,
	})
	if wQ1.Code != http.StatusOK {
		t.Fatalf("query 1 failed: %d %s", wQ1.Code, wQ1.Body.String())
	}
	var q1Resp struct {
		Hits          []QueryHit `json:"hits"`
		ContextPrompt string     `json:"contextPrompt"`
	}
	_ = json.Unmarshal(wQ1.Body.Bytes(), &q1Resp)
	if len(q1Resp.Hits) == 0 {
		t.Fatalf("expected non-empty hits for query 1")
	}
	top1 := q1Resp.Hits[0]
	if top1.DocTitle != "多租户钱包与幂等扣费规范" {
		t.Fatalf("expected billing doc ranked #1, got %q (hits=%+v)", top1.DocTitle, q1Resp.Hits)
	}
	if top1.RRFScore <= 0 || top1.BM25Score <= 0 || top1.VectorScore <= 0 {
		t.Fatalf("expected positive RRF/BM25/Vector scores, got %+v", top1)
	}
	if !strings.Contains(q1Resp.ContextPrompt, "多租户钱包与幂等扣费规范") {
		t.Fatalf("expected contextPrompt to include top hit title, got: %s", q1Resp.ContextPrompt)
	}

	// 4. Hybrid Query #2 (English technical query -> must rank Doc 2 #1 with rrfScore > 0)
	wQ2 := doJSONReq(t, r, http.MethodPost, "/api/rag/query", tenantAToken, map[string]any{
		"collectionId": colID,
		"query":        "How does pg_advisory_lock protect concurrent schema migrations behind Kong gateway?",
		"topK":         3,
		"alpha":        0.5,
	})
	if wQ2.Code != http.StatusOK {
		t.Fatalf("query 2 failed: %d %s", wQ2.Code, wQ2.Body.String())
	}
	var q2Resp struct {
		Hits []QueryHit `json:"hits"`
	}
	_ = json.Unmarshal(wQ2.Body.Bytes(), &q2Resp)
	if len(q2Resp.Hits) == 0 || q2Resp.Hits[0].DocTitle != "Zero-Downtime Gateway & Schema Migration Guide" || q2Resp.Hits[0].RRFScore <= 0 {
		t.Fatalf("expected gateway migration doc ranked #1 with rrfScore > 0, got %+v", q2Resp.Hits)
	}

	// 5. Strict Cross-Tenant Isolation: Tenant B cannot list, read, ingest into, delete, or query Tenant A's collection!
	wListB := doJSONReq(t, r, http.MethodGet, "/api/rag/collections", tenantBToken, nil)
	if wListB.Code != http.StatusOK {
		t.Fatalf("tenant B list failed: %d", wListB.Code)
	}
	var listBResp struct {
		Collections []RagCollection `json:"collections"`
	}
	_ = json.Unmarshal(wListB.Body.Bytes(), &listBResp)
	if len(listBResp.Collections) != 0 {
		t.Fatalf("tenant B must see 0 collections, got %+v", listBResp.Collections)
	}

	wDocsB := doJSONReq(t, r, http.MethodGet, "/api/rag/collections/1/documents", tenantBToken, nil)
	if wDocsB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant B reads tenant A documents, got %d", wDocsB.Code)
	}

	wQueryB := doJSONReq(t, r, http.MethodPost, "/api/rag/query", tenantBToken, map[string]any{
		"collectionId": colID,
		"query":        "svc-billing FOR UPDATE",
	})
	if wQueryB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant B queries tenant A collection, got %d: %s", wQueryB.Code, wQueryB.Body.String())
	}

	wDelB := doJSONReq(t, r, http.MethodDelete, "/api/rag/collections/1", tenantBToken, nil)
	if wDelB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when tenant B deletes tenant A collection, got %d", wDelB.Code)
	}

	// 6. Verify Inertia Console SSR entry renders cleanly
	reqConsole := httptest.NewRequest(http.MethodGet, "/api/rag/console", nil)
	reqConsole.Header.Set("Authorization", "Bearer "+tenantAToken)
	wConsole := httptest.NewRecorder()
	r.ServeHTTP(wConsole, reqConsole)
	if wConsole.Code != http.StatusOK || !strings.Contains(wConsole.Body.String(), "data-page") {
		t.Fatalf("expected console SSR 200 with data-page, got %d", wConsole.Code)
	}
}

func TestOpenAIEmbedderFallbackAndDocDeleteLifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	kr := setupTestKeyRing(t)
	tokenA := kr.mintUserJWT(t, 11, "opsA", "admin", 301)
	tokenB := kr.mintUserJWT(t, 22, "opsB", "admin", 302)

	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer sk-test-rag" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req openAIEmbeddingReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		out := make([]item, len(req.Input))
		for i, text := range req.Input {
			out[i] = item{Index: i, Embedding: LocalHashEmbed(text)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
	}))
	defer mockOpenAI.Close()

	t.Setenv("EMBEDDING_BASE_URL", mockOpenAI.URL+"/v1")
	t.Setenv("EMBEDDING_API_KEY", "sk-test-rag")
	origHTTP := embedHTTPClient
	embedHTTPClient = mockOpenAI.Client()
	defer func() { embedHTTPClient = origHTTP }()

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRagDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	wCol := doJSONReq(t, r, http.MethodPost, "/api/rag/collections", tokenA, map[string]any{
		"name":         "OpenAI 双模向量库",
		"chunkSize":    120,
		"chunkOverlap": 25,
		"embedMode":    "openai",
	})
	if wCol.Code != http.StatusCreated {
		t.Fatalf("create openai collection failed: %d %s", wCol.Code, wCol.Body.String())
	}

	longDoc := strings.Repeat("PlatFarm 分布式任务队列 svc-jobs 基于 FOR UPDATE SKIP LOCKED 租约机制实现多副本零重跑调度。\n\n", 4)
	wIngest := doJSONReq(t, r, http.MethodPost, "/api/rag/collections/1/documents", tokenA, map[string]any{
		"title":   "svc-jobs 租约调度设计",
		"content": longDoc,
	})
	if wIngest.Code != http.StatusCreated {
		t.Fatalf("ingest failed: %d %s", wIngest.Code, wIngest.Body.String())
	}
	var ingestResp struct {
		Document      RagDocument `json:"document"`
		ChunkCount    int         `json:"chunkCount"`
		EmbedModeUsed string      `json:"embedModeUsed"`
	}
	_ = json.Unmarshal(wIngest.Body.Bytes(), &ingestResp)
	if ingestResp.EmbedModeUsed != "openai" || ingestResp.ChunkCount < 2 {
		t.Fatalf("expected openai mode with >=2 chunks, got %+v", ingestResp)
	}

	// Tenant B cannot delete Tenant A's document
	wCrossDel := doJSONReq(t, r, http.MethodDelete, "/api/rag/documents/1", tokenB, nil)
	if wCrossDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-tenant doc delete, got %d", wCrossDel.Code)
	}

	// Tenant A deletes document -> docCount and chunkCount return to 0
	wDel := doJSONReq(t, r, http.MethodDelete, "/api/rag/documents/1", tokenA, nil)
	if wDel.Code != http.StatusOK {
		t.Fatalf("delete doc failed: %d %s", wDel.Code, wDel.Body.String())
	}
	wCols := doJSONReq(t, r, http.MethodGet, "/api/rag/collections", tokenA, nil)
	var colsOut struct {
		Collections []RagCollection `json:"collections"`
	}
	_ = json.Unmarshal(wCols.Body.Bytes(), &colsOut)
	if len(colsOut.Collections) != 1 || colsOut.Collections[0].DocCount != 0 || colsOut.Collections[0].ChunkCount != 0 {
		t.Fatalf("expected docCount=0 and chunkCount=0 after delete, got %+v", colsOut.Collections)
	}
}

func TestSourceURLIdempotentUpsertAndSuperAdminTenantOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	kr := setupTestKeyRing(t)

	superAdminTok := kr.mintUserJWT(t, 1, "root", "admin", 0)
	tenant101AdminTok := kr.mintUserJWT(t, 10, "t101admin", "admin", 101)
	tenant202AdminTok := kr.mintUserJWT(t, 20, "t202admin", "admin", 202)

	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := initRagDB(db); err != nil {
		t.Fatal(err)
	}
	r := newRouter(db)

	wCol := doJSONReq(t, r, http.MethodPost, "/api/rag/collections", tenant101AdminTok, map[string]any{
		"name":         "Scout 资讯同步知识库",
		"chunkSize":    160,
		"chunkOverlap": 25,
		"embedMode":    "local-hash",
	})
	if wCol.Code != http.StatusCreated {
		t.Fatalf("create collection failed: %d %s", wCol.Code, wCol.Body.String())
	}
	var colOut struct {
		Collection RagCollection `json:"collection"`
	}
	_ = json.Unmarshal(wCol.Body.Bytes(), &colOut)
	colID := colOut.Collection.ID

	// 1. First ingest with sourceUrl -> 201 Created, upserted=false
	wV1 := doJSONReq(t, r, http.MethodPost, "/api/rag/collections/1/documents", tenant101AdminTok, map[string]any{
		"title":     "Release Note v1",
		"sourceUrl": "https://platfarm.ai/blog/agent-mesh-release",
		"content":   "Legacy alpha codename OBSIDIAN_V1_DEPRECATED was used in early prototypes before zero-sidecar Agent Mesh.",
	})
	if wV1.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first sourceUrl ingest, got %d: %s", wV1.Code, wV1.Body.String())
	}
	var v1Resp struct {
		Document RagDocument `json:"document"`
		Upserted bool        `json:"upserted"`
	}
	_ = json.Unmarshal(wV1.Body.Bytes(), &v1Resp)
	if v1Resp.Upserted {
		t.Fatalf("expected upserted=false on initial insert")
	}

	// 2. Second ingest of the SAME sourceUrl with revised content -> 200 OK, upserted=true, replaces old chunks without duplicating!
	wV2 := doJSONReq(t, r, http.MethodPost, "/api/rag/collections/1/documents", tenant101AdminTok, map[string]any{
		"title":     "Release Note v2 (Updated)",
		"sourceUrl": "https://platfarm.ai/blog/agent-mesh-release",
		"content":   "Production release SAPPHIRE_V2_GA introduces MCP Streamable HTTP and HITL budget guardrails across all tenants.",
	})
	if wV2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on idempotent sourceUrl upsert, got %d: %s", wV2.Code, wV2.Body.String())
	}
	var v2Resp struct {
		Document   RagDocument `json:"document"`
		ChunkCount int         `json:"chunkCount"`
		Upserted   bool        `json:"upserted"`
	}
	_ = json.Unmarshal(wV2.Body.Bytes(), &v2Resp)
	if !v2Resp.Upserted || v2Resp.Document.ID != v1Resp.Document.ID || v2Resp.Document.Title != "Release Note v2 (Updated)" {
		t.Fatalf("expected in-place document upsert keeping same ID, got v1=%+v v2=%+v", v1Resp.Document, v2Resp)
	}

	// Verify docCount == 1 and chunkCount == v2Resp.ChunkCount (zero duplicate docs or stale chunks!)
	wCols := doJSONReq(t, r, http.MethodGet, "/api/rag/collections", tenant101AdminTok, nil)
	var colsList struct {
		Collections []RagCollection `json:"collections"`
	}
	_ = json.Unmarshal(wCols.Body.Bytes(), &colsList)
	if len(colsList.Collections) != 1 || colsList.Collections[0].DocCount != 1 || colsList.Collections[0].ChunkCount != v2Resp.ChunkCount {
		t.Fatalf("expected docCount=1 and chunkCount=%d after upsert, got %+v", v2Resp.ChunkCount, colsList.Collections)
	}

	// Querying old token OBSIDIAN_V1_DEPRECATED must return zero matching content; querying SAPPHIRE_V2_GA must hit!
	wQueryNew := doJSONReq(t, r, http.MethodPost, "/api/rag/query", tenant101AdminTok, map[string]any{
		"collectionId": colID,
		"query":        "SAPPHIRE_V2_GA MCP Streamable HTTP",
	})
	if wQueryNew.Code != http.StatusOK || !strings.Contains(wQueryNew.Body.String(), "SAPPHIRE_V2_GA") || strings.Contains(wQueryNew.Body.String(), "OBSIDIAN_V1_DEPRECATED") {
		t.Fatalf("expected updated chunk hit without stale v1 chunk, got %s", wQueryNew.Body.String())
	}

	// 3. Cross-tenant ?tenantId= override guard: Tenant 202 Admin blocked (403), Platform Superadmin allowed (200)
	wHijack := doJSONReq(t, r, http.MethodGet, "/api/rag/collections?tenantId=101", tenant202AdminTok, nil)
	if wHijack.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 202 admin overrides ?tenantId=101, got %d %s", wHijack.Code, wHijack.Body.String())
	}
	wHijackQuery := doJSONReq(t, r, http.MethodPost, "/api/rag/query?tenantId=101", tenant202AdminTok, map[string]any{
		"collectionId": colID,
		"query":        "SAPPHIRE_V2_GA",
	})
	if wHijackQuery.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when tenant 202 admin queries ?tenantId=101, got %d %s", wHijackQuery.Code, wHijackQuery.Body.String())
	}

	wSuper := doJSONReq(t, r, http.MethodGet, "/api/rag/collections?tenantId=101", superAdminTok, nil)
	if wSuper.Code != http.StatusOK || !strings.Contains(wSuper.Body.String(), "Scout 资讯同步知识库") {
		t.Fatalf("expected 200 for platform superadmin ?tenantId=101 inspection, got %d %s", wSuper.Code, wSuper.Body.String())
	}
}

