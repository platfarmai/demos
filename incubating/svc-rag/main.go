// svc-rag — 多租户知识库自动切片、双模向量化与 BM25 × Vector RRF 混合检索插件。
package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

const (
	mount         = "/api/rag"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("RAG_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initRagDB(db); err != nil {
		log.Fatalf("init rag db: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db)}
	go func() {
		log.Println("svc-rag listening on :8080")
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

func initRagDB(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}

func bearerHeader(c *gin.Context) string {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return authz
}

func identity(c *gin.Context) (*pfauth.Claims, error) {
	return pfauth.Identity(bearerHeader(c), c.GetHeader("X-PF-User-Token"))
}

// identityAllowOpenAPI supports user/service tokens plus OpenAPI partner app tokens carrying requiredScope.
func identityAllowOpenAPI(c *gin.Context, requiredScope string) (*pfauth.Claims, error) {
	authz := bearerHeader(c)
	claims, err := pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
	if err == nil {
		return claims, nil
	}
	if strings.HasPrefix(authz, "Bearer ") {
		appClaims, verr := pfauth.Verify(strings.TrimPrefix(authz, "Bearer "))
		if verr == nil && appClaims.TokenType == "app" && slices.Contains(appClaims.Scopes, requiredScope) {
			return appClaims, nil
		}
	}
	return nil, err
}

// canOverrideTenant restricts cross-tenant ?tenantId= overrides strictly to Platform Superadmin
// (role=="admin" && tenantId==0) or non-OBO internal service tokens.
func canOverrideTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.IsSuperAdmin() {
		return true
	}
	return claims.TokenType == "service" && claims.CallerSvc == ""
}

func resolveTenantID(c *gin.Context, claims *pfauth.Claims) (int, bool) {
	tid := 0
	if claims != nil && claims.TenantId > 0 {
		tid = claims.TenantId
	}
	raw := strings.TrimSpace(c.Query("tenantId"))
	if raw == "" {
		return tid, true
	}
	qTid, err := strconv.Atoi(raw)
	if err != nil || qTid < 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
		return 0, false
	}
	if !canOverrideTenant(claims) && qTid != tid {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-tenant override requires platform superadmin"})
		return 0, false
	}
	return qTid, true
}

func requireUserContext(c *gin.Context) (*pfauth.Claims, context.Context, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, nil, false
	}
	tid, ok := resolveTenantID(c, claims)
	if !ok {
		return nil, nil, false
	}
	return claims, pform.WithTenantID(c.Request.Context(), tid), true
}

func parsePositiveID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

type createCollectionReq struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	ChunkSize    int    `json:"chunkSize"`
	ChunkOverlap int    `json:"chunkOverlap"`
	EmbedMode    string `json:"embedMode"`
}

type ingestDocumentReq struct {
	Title     string `json:"title"`
	SourceURL string `json:"sourceUrl"`
	Content   string `json:"content"`
}

type ragQueryReq struct {
	CollectionID int64    `json:"collectionId"`
	Query        string   `json:"query"`
	TopK         int      `json:"topK"`
	Alpha        *float64 `json:"alpha"`
}

func newRouter(db *gorm.DB) *gin.Engine {
	colRepo := pform.NewTenantRepo[RagCollection](db)
	docRepo := pform.NewTenantRepo[RagDocument](db)
	chunkRepo := pform.NewTenantRepo[RagChunk](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "知识库 RAG 引擎 · svc-rag",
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
				"tenantId": claims.TenantId,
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

	// 契约三件套认证探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		tid, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-rag",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": tid,
			"svc":      claims.Svc,
		})
	})

	// ── 1. 知识库集合管理（严格按租户隔离） ─────────────────────────

	r.GET(mount+"/collections", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		cols, err := colRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"collections": cols})
	})

	r.POST(mount+"/collections", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		var req createCollectionReq
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "collection name is required"})
			return
		}
		chunkSize, overlap := NormalizeChunkParams(req.ChunkSize, req.ChunkOverlap)
		col := RagCollection{
			Name:         name,
			Description:  strings.TrimSpace(req.Description),
			ChunkSize:    chunkSize,
			ChunkOverlap: overlap,
			EmbedMode:    NormalizeEmbedMode(req.EmbedMode),
		}
		if err := colRepo.Create(ctx, &col); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusCreated, gin.H{"collection": col})
	})

	r.DELETE(mount+"/collections/:id", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		colID, valid := parsePositiveID(c.Param("id"))
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid collection id"})
			return
		}

		err := pform.Transaction(ctx, db, func(tx *gorm.DB) error {
			txCols := colRepo.WithTx(tx)
			if _, ferr := txCols.Find(ctx, colID); ferr != nil {
				return ferr
			}
			tid, _ := pform.TenantIDFromContext(ctx)
			if derr := tx.WithContext(ctx).
				Where("tenant_id = ? AND collection_id = ?", tid, colID).
				Delete(&RagChunk{}).Error; derr != nil {
				return derr
			}
			if derr := tx.WithContext(ctx).
				Where("tenant_id = ? AND collection_id = ?", tid, colID).
				Delete(&RagDocument{}).Error; derr != nil {
				return derr
			}
			return txCols.Delete(ctx, colID)
		})
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── 2. 文档导入、自动重叠切片与向量入库 ──────────────────────────

	r.GET(mount+"/collections/:id/documents", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		colID, valid := parsePositiveID(c.Param("id"))
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid collection id"})
			return
		}
		col, err := colRepo.Find(ctx, colID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		docs, err := docRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("collection_id = ?", colID).Order("id DESC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"collection": col, "documents": docs})
	})

	r.POST(mount+"/collections/:id/documents", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		colID, valid := parsePositiveID(c.Param("id"))
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid collection id"})
			return
		}
		var req ingestDocumentReq
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		title := strings.TrimSpace(req.Title)
		content := strings.TrimSpace(req.Content)
		if title == "" || content == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "title and content are required"})
			return
		}

		col, err := colRepo.Find(ctx, colID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		pieces := ChunkText(content, col.ChunkSize, col.ChunkOverlap)
		if len(pieces) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "document produced zero chunks"})
			return
		}

		vecs, usedMode := EmbedTexts(ctx, col.EmbedMode, pieces)
		sourceURL := strings.TrimSpace(req.SourceURL)
		rawChars := utf8.RuneCountInString(content)

		var (
			createdDoc RagDocument
			upserted   bool
		)
		err = pform.Transaction(ctx, db, func(tx *gorm.DB) error {
			txCols := colRepo.WithTx(tx)
			txDocs := docRepo.WithTx(tx)
			txChunks := chunkRepo.WithTx(tx)

			if _, ferr := txCols.Find(ctx, colID); ferr != nil {
				return ferr
			}
			tid, _ := pform.TenantIDFromContext(ctx)

			var existingDocs []RagDocument
			if sourceURL != "" {
				if qErr := tx.WithContext(ctx).
					Where("tenant_id = ? AND collection_id = ? AND source_url = ?", tid, colID, sourceURL).
					Order("id ASC").
					Find(&existingDocs).Error; qErr != nil {
					return qErr
				}
			}

			var doc RagDocument
			if len(existingDocs) > 0 {
				upserted = true
				oldIDs := make([]int64, 0, len(existingDocs))
				for _, d := range existingDocs {
					oldIDs = append(oldIDs, d.ID)
				}
				if dErr := tx.WithContext(ctx).
					Where("tenant_id = ? AND collection_id = ? AND document_id IN ?", tid, colID, oldIDs).
					Delete(&RagChunk{}).Error; dErr != nil {
					return dErr
				}
				if len(existingDocs) > 1 {
					if dErr := tx.WithContext(ctx).
						Where("tenant_id = ? AND collection_id = ? AND id IN ?", tid, colID, oldIDs[1:]).
						Delete(&RagDocument{}).Error; dErr != nil {
						return dErr
					}
				}
				primary := existingDocs[0]
				if uErr := tx.WithContext(ctx).Model(&RagDocument{}).
					Where("tenant_id = ? AND id = ?", tid, primary.ID).
					Updates(map[string]any{
						"title":       title,
						"source_url":  sourceURL,
						"raw_chars":   rawChars,
						"chunk_count": len(pieces),
					}).Error; uErr != nil {
					return uErr
				}
				primary.Title = title
				primary.SourceURL = sourceURL
				primary.RawChars = rawChars
				primary.ChunkCount = len(pieces)
				doc = primary
			} else {
				doc = RagDocument{
					CollectionID: colID,
					Title:        title,
					SourceURL:    sourceURL,
					RawChars:     rawChars,
					ChunkCount:   len(pieces),
				}
				if cerr := txDocs.Create(ctx, &doc); cerr != nil {
					return cerr
				}
			}

			for i, piece := range pieces {
				toks := strings.Join(TokenizeRAG(piece), " ")
				embBytes, _ := json.Marshal(vecs[i])
				ch := RagChunk{
					CollectionID:  colID,
					DocumentID:    doc.ID,
					DocTitle:      title,
					Seq:           i,
					Content:       piece,
					TokensText:    toks,
					EmbeddingJSON: string(embBytes),
				}
				if cerr := txChunks.Create(ctx, &ch); cerr != nil {
					return cerr
				}
			}

			var exactDocs, exactChunks int64
			if cErr := tx.WithContext(ctx).Model(&RagDocument{}).
				Where("tenant_id = ? AND collection_id = ?", tid, colID).
				Count(&exactDocs).Error; cErr != nil {
				return cErr
			}
			if cErr := tx.WithContext(ctx).Model(&RagChunk{}).
				Where("tenant_id = ? AND collection_id = ?", tid, colID).
				Count(&exactChunks).Error; cErr != nil {
				return cErr
			}
			if uerr := tx.WithContext(ctx).Model(&RagCollection{}).
				Where("tenant_id = ? AND id = ?", tid, colID).
				Updates(map[string]any{
					"doc_count":   int(exactDocs),
					"chunk_count": int(exactChunks),
				}).Error; uerr != nil {
				return uerr
			}

			createdDoc = doc
			return nil
		})
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		status := http.StatusCreated
		if upserted {
			status = http.StatusOK
		}
		c.JSON(status, gin.H{
			"document":      createdDoc,
			"chunkCount":    len(pieces),
			"embedModeUsed": usedMode,
			"upserted":      upserted,
		})
	})

	r.DELETE(mount+"/documents/:docId", func(c *gin.Context) {
		_, ctx, ok := requireUserContext(c)
		if !ok {
			return
		}
		docID, valid := parsePositiveID(c.Param("docId"))
		if !valid {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid document id"})
			return
		}

		err := pform.Transaction(ctx, db, func(tx *gorm.DB) error {
			txDocs := docRepo.WithTx(tx)
			doc, ferr := txDocs.Find(ctx, docID)
			if ferr != nil {
				return ferr
			}
			tid, _ := pform.TenantIDFromContext(ctx)
			res := tx.WithContext(ctx).
				Where("tenant_id = ? AND document_id = ?", tid, doc.ID).
				Delete(&RagChunk{})
			if res.Error != nil {
				return res.Error
			}
			removedChunks := int(res.RowsAffected)
			if removedChunks == 0 {
				removedChunks = doc.ChunkCount
			}
			if derr := txDocs.Delete(ctx, doc.ID); derr != nil {
				return derr
			}
			return tx.Model(&RagCollection{}).
				Where("tenant_id = ? AND id = ?", tid, doc.CollectionID).
				Updates(map[string]any{
					"doc_count":   gorm.Expr("CASE WHEN doc_count > 0 THEN doc_count - 1 ELSE 0 END"),
					"chunk_count": gorm.Expr("CASE WHEN chunk_count >= ? THEN chunk_count - ? ELSE 0 END", removedChunks, removedChunks),
				}).Error
		})
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "document not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// ── 3. BM25 × Vector RRF 混合检索与上下文 Prompt 构造 ────────────

	r.POST(mount+"/query", func(c *gin.Context) {
		claims, authErr := identityAllowOpenAPI(c, "rag.read")
		if authErr != nil || claims == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		tid, ok := resolveTenantID(c, claims)
		if !ok {
			return
		}
		ctx := pform.WithTenantID(c.Request.Context(), tid)

		var req ragQueryReq
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request json"})
			return
		}
		query := strings.TrimSpace(req.Query)
		if req.CollectionID <= 0 || query == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "collectionId and query are required"})
			return
		}

		col, err := colRepo.Find(ctx, req.CollectionID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		alpha := 0.5
		if req.Alpha != nil {
			alpha = *req.Alpha
		}
		topK := req.TopK
		if topK <= 0 {
			topK = 5
		}
		if topK > 20 {
			topK = 20
		}

		chunks, err := chunkRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
			return q.Where("collection_id = ?", col.ID).Order("document_id ASC, seq ASC")
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		res := HybridSearch(ctx, query, col.EmbedMode, chunks, topK, alpha)
		c.JSON(http.StatusOK, gin.H{
			"collectionId":   col.ID,
			"collectionName": col.Name,
			"query":          query,
			"topK":           topK,
			"alpha":          alpha,
			"totalChunks":    res.TotalChunks,
			"embedModeUsed":  res.EmbedModeUsed,
			"hits":           res.Hits,
			"contextPrompt":  res.ContextPrompt,
		})
	})

	// ── 4. Inertia + Vue 3 + pf-ui 管理控制台 ────────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, authErr := identity(c)
		var resolvedTid int
		if authErr == nil && claims != nil {
			var ok bool
			resolvedTid, ok = resolveTenantID(c, claims)
			if !ok {
				return
			}
		}
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"defaultEmbedMode": NormalizeEmbedMode(""),
			"collections": pfinertia.LazyOnVisit(func(vc *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return []RagCollection{}, nil
				}
				ctx := pform.WithTenantID(vc.Request.Context(), resolvedTid)
				return colRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC")
				})
			}),
		})
	})

	return r
}
