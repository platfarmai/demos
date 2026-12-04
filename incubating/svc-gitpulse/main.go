// svc-gitpulse — GitHub 提交分析与项目周期管理（接入约定见 docs/architecture-v2.md §2.2）。
// 定时轮询 commit 元数据 → 规则 + AI 分析 → 中文日报/周报 → issue 修复闭环与 lead time 核验。
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfinertia"
)

const (
	mount         = "/api/gitpulse"
	consolePrefix = mount + "/console"
)

//go:embed all:web/dist
var distFS embed.FS

const pfUIHeadHTML = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">` + "\n  " +
	`<link rel="stylesheet" href="/platform/ui/v1/tw.css">` + "\n  " +
	`<script src="/platform/ui/v1/pf-ui.js" defer></script>`

var draining atomic.Bool

// requireUser：验签并把身份写入 gin context。
func requireUser(c *gin.Context) {
	claims, err := pfauth.Identity(c.GetHeader("Authorization"), c.GetHeader("X-PF-User-Token"))
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	c.Set("userId", strconv.Itoa(claims.UserId))
	c.Set("username", claims.Username)
	c.Set("role", claims.Role)
	c.Next()
}

func requireAdmin(c *gin.Context) {
	if c.GetString("role") != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "需要 admin 角色"})
	}
}

func buildRouter(db *pgxpool.Pool, ai *aiClient) *gin.Engine {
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

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := pfauth.Identity(c.GetHeader("Authorization"), c.GetHeader("X-PF-User-Token"))
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"service": "svc-gitpulse", "userId": claims.UserId,
			"username": claims.Username, "role": claims.Role})
	})

	api := r.Group(mount, requireUser)
	api.GET("/overview", overviewHandler(db))
	api.GET("/repos", listReposHandler(db))
	api.POST("/repos", requireAdmin, createRepoHandler(db))
	api.PATCH("/repos/:id", requireAdmin, updateRepoHandler(db))
	api.DELETE("/repos/:id", requireAdmin, deleteRepoHandler(db))
	api.POST("/repos/:id/poll", pollRepoHandler(db, ai))
	api.POST("/repos/:id/analyze", analyzeRepoHandler(db, ai))
	api.GET("/repos/:id/commits", listCommitsHandler(db))
	api.GET("/repos/:id/analyses", listAnalysesHandler(db))
	api.GET("/repos/:id/trends", trendsHandler(db))
	api.GET("/issues", listIssuesHandler(db))
	api.POST("/issues", createIssueHandler(db, newAIClient()))
	api.GET("/issues/:id", getIssueHandler(db))
	api.PATCH("/issues/:id", patchIssueHandler(db))
	api.POST("/issues/:id/matches/:matchId/confirm", confirmMatchHandler(db))
	api.POST("/issues/:id/matches/:matchId/reject", rejectMatchHandler(db))

	mountConsole(r, db)
	return r
}

func main() {
	pfauth.Load()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dbURL := os.Getenv("GITPULSE_DATABASE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_URL")
	}
	if dbURL == "" {
		log.Fatal("GITPULSE_DATABASE_URL / DATABASE_URL 未配置")
	}
	var err error
	ormDB, err = initORM(ctx, dbURL)
	if err != nil {
		log.Fatalf("orm init & migrations: %v", err)
	}
	if sqlDB, err := ormDB.DB(); err == nil {
		defer sqlDB.Close()
	}

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	defer db.Close()

	ai := newAIClient()
	if ai.enabled() {
		log.Printf("AI enabled: model=%s", ai.model)
	} else {
		log.Printf("AI disabled（未配置 ANTHROPIC_API_KEY）：仅规则分析")
	}
	startPoller(ctx, db, ai)

	gin.SetMode(gin.ReleaseMode)
	r := buildRouter(db, ai)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-gitpulse listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	draining.Store(true)
	n := 25
	if v := os.Getenv("PF_DRAIN_SECONDS"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			n = p
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), time.Duration(n)*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

// ── Inertia.js 管理台控制台 ────────────────────────────

func mountConsole(r *gin.Engine, db *pgxpool.Pool) {
	sub, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}

	engine := pfinertia.New(pfinertia.Config{
		RootTitle: "GitPulse 控制台",
		BasePath:  consolePrefix,
		DistFS:    sub,
		EntryName: "index.html",
		HeadHTML:  pfUIHeadHTML,
	})
	engine.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims, authErr := pfauth.Identity(c.GetHeader("Authorization"), c.GetHeader("X-PF-User-Token"))
		tab := c.DefaultQuery("tab", "overview")

		engine.Render(c, "Console", pfinertia.Props{
			"initialTab": tab,
			"initialMe": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return nil, nil
				}
				return gin.H{
					"service":  "svc-gitpulse",
					"userId":   claims.UserId,
					"username": claims.Username,
					"role":     claims.Role,
				}, nil
			}),
			"initialRepos": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if authErr != nil || claims == nil {
					return nil, nil
				}
				repos, err := loadRepos(ctx.Request.Context(), db, false)
				if err != nil || repos == nil {
					return []Repo{}, nil
				}
				return repos, nil
			}),
		})
	}

	consoleMW := engine.Middleware()
	r.GET(consolePrefix, consoleMW, renderConsole)
	r.GET(consolePrefix+"/", consoleMW, renderConsole)
	r.NoRoute(func(c *gin.Context) {
		if (c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead) &&
			strings.HasPrefix(c.Request.URL.Path, consolePrefix+"/") &&
			!strings.HasPrefix(c.Request.URL.Path, consolePrefix+"/assets/") {
			consoleMW(c)
			if !c.IsAborted() {
				renderConsole(c)
			}
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	})
}
