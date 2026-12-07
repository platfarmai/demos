// svc-io — 统一数据与文件 I/O 流水线中心插件 (Source -> Transform/Mask -> Sink)。
package main

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	mount         = "/api/io"
	consolePrefix = mount + "/console"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

var draining atomic.Bool

// ── GORM Domain Models ──────────────────────────────────────────────

type IOProfile struct {
	TenantID         int          `gorm:"column:tenant_id;primaryKey" json:"tenantId"`
	Code             string       `gorm:"column:code;primaryKey" json:"code"`
	Name             string       `gorm:"column:name" json:"name"`
	ColumnsJSON      string       `gorm:"column:columns_json" json:"columnsJson"`
	Columns          []ColumnSpec `gorm:"-" json:"columns"`
	ImportWebhook    string       `gorm:"column:import_webhook" json:"importWebhook"`
	ExportSourcePath string       `gorm:"column:export_source_path" json:"exportSourcePath"`
	BatchSize        int          `gorm:"column:batch_size" json:"batchSize"`
	UpdatedAt        time.Time    `gorm:"column:updated_at" json:"updatedAt"`
}

func (IOProfile) TableName() string {
	return pform.TableName("io_profiles")
}

type IOTask struct {
	ID                int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID          int        `gorm:"column:tenant_id" json:"tenantId"`
	UserID            int        `gorm:"column:user_id" json:"userId"`
	Actor             string     `gorm:"column:actor" json:"actor"`
	UserToken         string     `gorm:"column:user_token" json:"-"`
	Direction         string     `gorm:"column:direction" json:"direction"`
	ProfileCode       string     `gorm:"column:profile_code" json:"profileCode"`
	Format            string     `gorm:"column:format" json:"format"`
	Status            string     `gorm:"column:status" json:"status"`
	SourceFileID      int64      `gorm:"column:source_file_id" json:"sourceFileId"`
	SourcePath        string     `gorm:"column:source_path" json:"sourcePath"`
	TargetWebhook     string     `gorm:"column:target_webhook" json:"targetWebhook"`
	InlinePayloadJSON string     `gorm:"column:inline_payload_json" json:"-"`
	ResultFileID      int64      `gorm:"column:result_file_id" json:"resultFileId"`
	ResultFilename    string     `gorm:"column:result_filename" json:"resultFilename"`
	ErrorFileID       int64      `gorm:"column:error_file_id" json:"errorFileId"`
	FallbackBlobB64   string     `gorm:"column:fallback_blob_b64" json:"-"`
	FallbackErrB64    string     `gorm:"column:fallback_err_b64" json:"-"`
	HasResult         bool       `gorm:"-" json:"hasResult"`
	HasErrorReport    bool       `gorm:"-" json:"hasErrorReport"`
	TotalRows         int        `gorm:"column:total_rows" json:"totalRows"`
	ProcessedRows     int        `gorm:"column:processed_rows" json:"processedRows"`
	SuccessRows       int        `gorm:"column:success_rows" json:"successRows"`
	FailedRows        int        `gorm:"column:failed_rows" json:"failedRows"`
	LastError         string     `gorm:"column:last_error" json:"lastError"`
	LeaseUntil        *time.Time `gorm:"column:lease_until" json:"leaseUntil,omitempty"`
	CreatedAt         time.Time  `gorm:"column:created_at" json:"createdAt"`
	FinishedAt        *time.Time `gorm:"column:finished_at" json:"finishedAt,omitempty"`
}

func (IOTask) TableName() string {
	return pform.TableName("io_tasks")
}

type IOStagedRecord struct {
	ID          int64          `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int            `gorm:"column:tenant_id" json:"tenantId"`
	TaskID      int64          `gorm:"column:task_id" json:"taskId"`
	ProfileCode string         `gorm:"column:profile_code" json:"profileCode"`
	RowNum      int            `gorm:"column:row_num" json:"rowNum"`
	DataJSON    string         `gorm:"column:data_json" json:"dataJson"`
	Data        map[string]any `gorm:"-" json:"data"`
	CreatedAt   time.Time      `gorm:"column:created_at" json:"createdAt"`
}

func (IOStagedRecord) TableName() string {
	return pform.TableName("io_staged_records")
}

func hydrateProfile(p *IOProfile) {
	if p == nil {
		return
	}
	var cols []ColumnSpec
	_ = json.Unmarshal([]byte(p.ColumnsJSON), &cols)
	if cols == nil {
		cols = []ColumnSpec{}
	}
	p.Columns = cols
	if p.BatchSize <= 0 {
		p.BatchSize = 100
	}
}

func hydrateTask(t *IOTask) {
	if t == nil {
		return
	}
	t.HasResult = t.ResultFileID > 0 || t.FallbackBlobB64 != ""
	t.HasErrorReport = t.ErrorFileID > 0 || t.FallbackErrB64 != ""
}

func hydrateStaged(r *IOStagedRecord) {
	if r == nil {
		return
	}
	dec := json.NewDecoder(strings.NewReader(r.DataJSON))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err == nil && m != nil {
		r.Data = m
	} else {
		r.Data = map[string]any{}
	}
}

// ── Startup & Database Bootstrap ────────────────────────────────────

func main() {
	pfauth.Load()

	dsn := pform.MustEnvDSN("IO_DATABASE_URL")
	db := openDBWithRetry(dsn)
	if err := initIODB(db); err != nil {
		log.Fatalf("init io db: %v", err)
	}

	pfc := pfclient.FromEnv()
	worker := newWorker(db, pfc)
	worker.Start()

	gin.SetMode(gin.ReleaseMode)
	srv := &http.Server{Addr: ":8080", Handler: newRouter(db, pfc, worker)}
	go func() {
		log.Println("svc-io listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	worker.Stop()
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

func initIODB(db *gorm.DB) error {
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		return err
	}
	return seedDefaultProfiles(db)
}

func seedDefaultProfiles(db *gorm.DB) error {
	contactsCols, _ := json.Marshal([]ColumnSpec{
		{Key: "name", Header: "姓名", Required: true, Type: "string"},
		{Key: "email", Header: "邮箱", Required: true, Type: "email"},
		{Key: "quota", Header: "初始额度", Required: false, Type: "int"},
	})
	ordersCols, _ := json.Marshal([]ColumnSpec{
		{Key: "orderNo", Header: "订单号", Required: true, Type: "string"},
		{Key: "amountCents", Header: "金额(分)", Required: true, Type: "int"},
		{Key: "channel", Header: "渠道", Required: false, Type: "string"},
	})

	now := time.Now().UTC()
	seeds := []IOProfile{
		{
			Code:        "contacts",
			TenantID:    0,
			Name:        "客户/成员名录标准模板",
			ColumnsJSON: string(contactsCols),
			BatchSize:   100,
			UpdatedAt:   now,
		},
		{
			Code:        "orders",
			TenantID:    0,
			Name:        "商业订单流水模板",
			ColumnsJSON: string(ordersCols),
			BatchSize:   100,
			UpdatedAt:   now,
		},
	}

	for _, p := range seeds {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "code"}},
			DoNothing: true,
		}).Create(&p).Error; err != nil {
			return err
		}
	}
	return nil
}

// ── Auth & Request Context Helpers ──────────────────────────────────

func identity(c *gin.Context) (*pfauth.Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func extractUserAccessToken(c *gin.Context, claims *pfauth.Claims) string {
	if obo := strings.TrimSpace(c.GetHeader("X-PF-User-Token")); obo != "" {
		return strings.TrimPrefix(obo, "Bearer ")
	}
	if claims != nil && claims.TokenType == "access" {
		authz := strings.TrimSpace(c.GetHeader("Authorization"))
		if strings.HasPrefix(authz, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		}
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			return strings.TrimSpace(ck)
		}
	}
	return ""
}

func effectiveTenantID(claims *pfauth.Claims) int {
	if claims != nil && claims.TenantId > 0 {
		return claims.TenantId
	}
	return 1
}

// canOverrideTenant restricts cross-tenant and global (tenant_id=0) profile governance strictly
// to cluster-wide Platform Superadmins (role=="admin" && tenantId==0) or non-OBO internal service tokens.
func canOverrideTenant(claims *pfauth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.IsSuperAdmin() {
		return true
	}
	return claims.TokenType == "service" && claims.CallerSvc == ""
}

func resolveTenantID(c *gin.Context, claims *pfauth.Claims) int {
	if canOverrideTenant(claims) {
		if raw := strings.TrimSpace(c.Query("tenantId")); raw != "" {
			if tid, err := strconv.Atoi(raw); err == nil && tid > 0 {
				return tid
			}
		}
	}
	return effectiveTenantID(claims)
}

// validateInternalGatewayAPIPath ensures sourcePath / targetWebhook is a relative internal gateway API route
// starting with "/api/" and never an external URL, scheme-relative URL, path traversal, or /auth/internal route.
func validateInternalGatewayAPIPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, "\r\n\t \\") {
		return "", errors.New("gateway path contains illegal control or backslash characters")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(s, "//") {
		return "", errors.New("external or scheme-relative URLs are forbidden; must be a relative /api/* gateway path")
	}
	if strings.HasPrefix(lower, "/auth/internal") || !strings.HasPrefix(s, "/api/") {
		return "", errors.New("gateway path must start with /api/")
	}
	if strings.Contains(s, "..") {
		return "", errors.New("path traversal segments (..) are forbidden in gateway path")
	}
	u, err := url.ParseRequestURI(s)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "", errors.New("invalid relative gateway API path")
	}
	cleaned := path.Clean(u.Path)
	if !strings.HasPrefix(cleaned, "/api/") {
		return "", errors.New("normalized gateway path must remain under /api/")
	}
	return s, nil
}

func rejectCrossTenantQueryInPath(rawPath string, claims *pfauth.Claims, tenantID int) error {
	if rawPath == "" || canOverrideTenant(claims) {
		return nil
	}
	u, err := url.ParseRequestURI(rawPath)
	if err != nil {
		return errors.New("invalid relative gateway API path")
	}
	if qTid := strings.TrimSpace(u.Query().Get("tenantId")); qTid != "" && qTid != strconv.Itoa(tenantID) {
		return errors.New("cross-tenant tenantId query parameter is forbidden")
	}
	return nil
}

func actorName(claims *pfauth.Claims) string {
	if claims == nil {
		return ""
	}
	if claims.Username != "" {
		return claims.Username
	}
	if claims.Svc != "" {
		return "svc:" + claims.Svc
	}
	return fmt.Sprintf("user:%d", claims.UserId)
}

func requestContextWithOBO(c *gin.Context, claims *pfauth.Claims, fallbackUserToken string) context.Context {
	ctx := c.Request.Context()
	if reqID := strings.TrimSpace(c.GetHeader("X-Request-Id")); reqID != "" {
		ctx = pfclient.WithRequestID(ctx, reqID)
	}
	ut := extractUserAccessToken(c, claims)
	if ut == "" {
		ut = strings.TrimSpace(fallbackUserToken)
	}
	if ut != "" {
		ctx = pfclient.WithUserToken(ctx, ut)
	}
	return ctx
}

func requireAuth(c *gin.Context) (*pfauth.Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	return claims, true
}

func requireAdmin(c *gin.Context) (*pfauth.Claims, bool) {
	claims, ok := requireAuth(c)
	if !ok {
		return nil, false
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
		return nil, false
	}
	return claims, true
}

// ── HTTP Router & Inertia Console ───────────────────────────────────

func newRouter(db *gorm.DB, pfc *pfclient.Client, workers ...*Worker) *gin.Engine {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	var worker *Worker
	if len(workers) > 0 && workers[0] != nil {
		worker = workers[0]
	} else {
		worker = newWorker(db, pfc)
		worker.Start()
	}

	taskRepo := pform.NewTenantRepo[IOTask](db)
	stagedRepo := pform.NewTenantRepo[IOStagedRecord](db)

	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "数据导入导出与文件流水线 · svc-io",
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
				"tenantId": effectiveTenantID(claims),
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

	// 契约三件套探针
	r.GET(mount+"/me", func(c *gin.Context) {
		claims, authErr := identity(c)
		if authErr != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": authErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"service":  "svc-io",
			"userId":   claims.UserId,
			"username": claims.Username,
			"role":     claims.Role,
			"tenantId": resolveTenantID(c, claims),
			"svc":      claims.Svc,
			"capabilities": gin.H{
				"realtime": pfc.IsCapabilityAvailable(c.Request.Context(), "/api/realtime"),
			},
		})
	})

	// ── Profiles & Blank Header Templates ───────────────────────────

	r.GET(mount+"/profiles", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		profiles, lErr := listProfilesForTenant(c.Request.Context(), db, resolveTenantID(c, claims))
		if lErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": lErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"profiles": profiles})
	})

	r.PUT(mount+"/admin/profiles/:code", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		code := strings.ToLower(strings.TrimSpace(c.Param("code")))
		if code == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "profile code is required"})
			return
		}

		var in struct {
			TenantID         *int         `json:"tenantId"`
			Name             string       `json:"name"`
			Columns          []ColumnSpec `json:"columns"`
			ColumnsJSON      string       `json:"columnsJson"`
			ImportWebhook    string       `json:"importWebhook"`
			ExportSourcePath string       `json:"exportSourcePath"`
			BatchSize        int          `json:"batchSize"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile payload"})
			return
		}

		var targetTenantID int
		if canOverrideTenant(claims) {
			if in.TenantID != nil {
				if *in.TenantID < 0 {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
					return
				}
				targetTenantID = *in.TenantID
			} else if qRaw := strings.TrimSpace(c.Query("tenantId")); qRaw != "" {
				if qTid, qErr := strconv.Atoi(qRaw); qErr == nil && qTid >= 0 {
					targetTenantID = qTid
				}
			} else {
				targetTenantID = 0
			}
		} else {
			ownTenantID := effectiveTenantID(claims)
			if qRaw := strings.TrimSpace(c.Query("tenantId")); qRaw != "" && qRaw != strconv.Itoa(ownTenantID) {
				c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot mutate global or cross-tenant profiles"})
				return
			}
			if in.TenantID != nil && *in.TenantID != ownTenantID {
				c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot mutate global or cross-tenant profiles"})
				return
			}
			targetTenantID = ownTenantID
		}

		importWebhook, wErr := validateInternalGatewayAPIPath(in.ImportWebhook)
		if wErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid importWebhook: " + wErr.Error()})
			return
		}
		exportSourcePath, sErr := validateInternalGatewayAPIPath(in.ExportSourcePath)
		if sErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid exportSourcePath: " + sErr.Error()})
			return
		}
		if err := rejectCrossTenantQueryInPath(importWebhook, claims, targetTenantID); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
		if err := rejectCrossTenantQueryInPath(exportSourcePath, claims, targetTenantID); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}

		cols := in.Columns
		if len(cols) == 0 && strings.TrimSpace(in.ColumnsJSON) != "" {
			if err := json.Unmarshal([]byte(in.ColumnsJSON), &cols); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "columnsJson must be a valid JSON array of column specs"})
				return
			}
		}
		for i := range cols {
			cols[i].Key = strings.TrimSpace(cols[i].Key)
			if cols[i].Key == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "each column must define a non-empty key"})
				return
			}
			if cols[i].Header == "" {
				cols[i].Header = cols[i].Key
			}
			if cols[i].Type == "" {
				cols[i].Type = "string"
			}
		}
		colsBytes, _ := json.Marshal(cols)
		batchSize := in.BatchSize
		if batchSize <= 0 {
			batchSize = 100
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = code
		}
		prof := IOProfile{
			Code:             code,
			TenantID:         targetTenantID,
			Name:             name,
			ColumnsJSON:      string(colsBytes),
			ImportWebhook:    importWebhook,
			ExportSourcePath: exportSourcePath,
			BatchSize:        batchSize,
			UpdatedAt:        time.Now().UTC(),
		}
		if err := db.WithContext(c.Request.Context()).Save(&prof).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		hydrateProfile(&prof)

		_ = pfc.AuditRecord(requestContextWithOBO(c, claims, ""), pfclient.AuditEvent{
			TenantID: targetTenantID,
			Service:  "svc-io",
			Actor:    actorName(claims),
			Action:   "io.profile.upsert",
			Target:   code,
			Detail:   name,
		})
		c.JSON(http.StatusOK, gin.H{"profile": prof})
	})

	r.DELETE(mount+"/admin/profiles/:code", func(c *gin.Context) {
		claims, ok := requireAdmin(c)
		if !ok {
			return
		}
		code := strings.ToLower(strings.TrimSpace(c.Param("code")))
		if code == "contacts" || code == "orders" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "内置标准模板不可删除"})
			return
		}
		if canOverrideTenant(claims) {
			q := db.WithContext(c.Request.Context()).Where("code = ?", code)
			if qRaw := strings.TrimSpace(c.Query("tenantId")); qRaw != "" {
				qTid, qErr := strconv.Atoi(qRaw)
				if qErr != nil || qTid < 0 {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenantId"})
					return
				}
				q = q.Where("tenant_id = ?", qTid)
			} else {
				q = q.Where("tenant_id = 0")
			}
			res := q.Delete(&IOProfile{})
			if res.Error != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": res.Error.Error()})
				return
			}
			if res.RowsAffected == 0 {
				c.JSON(http.StatusNotFound, gin.H{"error": "profile not found"})
				return
			}
			c.JSON(http.StatusOK, gin.H{"ok": true})
			return
		}

		ownTenantID := effectiveTenantID(claims)
		if qRaw := strings.TrimSpace(c.Query("tenantId")); qRaw != "" && qRaw != strconv.Itoa(ownTenantID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot delete global or cross-tenant profiles"})
			return
		}
		res := db.WithContext(c.Request.Context()).Where("tenant_id = ? AND code = ?", ownTenantID, code).Delete(&IOProfile{})
		if res.Error != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": res.Error.Error()})
			return
		}
		if res.RowsAffected == 0 {
			var globalOrOther int64
			_ = db.WithContext(c.Request.Context()).Model(&IOProfile{}).Where("tenant_id = 0 AND code = ?", code).Count(&globalOrOther)
			if globalOrOther > 0 {
				c.JSON(http.StatusForbidden, gin.H{"error": "tenant admin cannot delete global profile"})
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "profile not found"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	r.GET(mount+"/profiles/:code/template", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		code := strings.TrimSpace(c.Param("code"))
		var prof IOProfile
		if err := db.WithContext(c.Request.Context()).
			Where("code = ? AND (tenant_id = 0 OR tenant_id = ?)", code, effectiveTenantID(claims)).
			Order("tenant_id DESC").
			First(&prof).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "profile not found"})
			return
		}
		hydrateProfile(&prof)

		format := strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", "xlsx")))
		if format != "csv" {
			format = "xlsx"
		}

		var (
			raw []byte
			err error
		)
		if format == "csv" {
			raw, err = EncodeCSV(prof.Columns, nil)
		} else {
			raw, err = EncodeXLSX(prof.Name, prof.Columns, nil)
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		filename := fmt.Sprintf("%s_template%s", prof.Code, extForFormat(format))
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
		c.Data(http.StatusOK, mimeForFormat(format), raw)
	})

	// ── Async Export / Import / Archive ZIP / Remote URL Fetch ──────

	r.POST(mount+"/exports", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			ProfileCode string            `json:"profileCode"`
			Format      string            `json:"format"`
			SourcePath  string            `json:"sourcePath"`
			Rows        []map[string]any  `json:"rows"`
			Columns     []ColumnSpec      `json:"columns"`
			MaskColumns map[string]string `json:"maskColumns"`
			Filename    string            `json:"filename"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid export request payload"})
			return
		}

		format := strings.ToLower(strings.TrimSpace(in.Format))
		if format == "" {
			format = "xlsx"
		}
		if format != "xlsx" && format != "csv" && format != "jsonl" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "format must be xlsx, csv, or jsonl"})
			return
		}

		tenantID := resolveTenantID(c, claims)
		sourcePath, spErr := validateInternalGatewayAPIPath(in.SourcePath)
		if spErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sourcePath: " + spErr.Error()})
			return
		}
		if err := rejectCrossTenantQueryInPath(sourcePath, claims, tenantID); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}

		var inlineJSON string
		if len(in.Columns) > 0 || len(in.MaskColumns) > 0 {
			b, _ := json.Marshal(exportInlineEnvelope{
				Rows:        in.Rows,
				Columns:     in.Columns,
				MaskColumns: in.MaskColumns,
			})
			inlineJSON = string(b)
		} else if in.Rows != nil {
			b, _ := json.Marshal(in.Rows)
			inlineJSON = string(b)
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		task := IOTask{
			TenantID:          tenantID,
			UserID:            claims.UserId,
			Actor:             actorName(claims),
			UserToken:         "",
			Direction:         "export",
			ProfileCode:       strings.TrimSpace(in.ProfileCode),
			Format:            format,
			Status:            "pending",
			SourcePath:        sourcePath,
			InlinePayloadJSON: inlineJSON,
			ResultFilename:    sanitizeFilename(in.Filename),
			CreatedAt:         time.Now().UTC(),
		}
		if err := taskRepo.Create(tctx, &task); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		worker.Wake()
		c.JSON(http.StatusAccepted, gin.H{
			"taskId": task.ID,
			"status": task.Status,
		})
	})

	r.POST(mount+"/imports", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			ProfileCode   string           `json:"profileCode"`
			SourceFileID  int64            `json:"sourceFileId"`
			Format        string           `json:"format"`
			TargetWebhook string           `json:"targetWebhook"`
			Filename      string           `json:"filename"`
			RawContentB64 string           `json:"rawContentB64"`
			Rows          []map[string]any `json:"rows"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid import request payload"})
			return
		}

		tenantID := resolveTenantID(c, claims)
		targetWebhook, whErr := validateInternalGatewayAPIPath(in.TargetWebhook)
		if whErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid targetWebhook: " + whErr.Error()})
			return
		}
		if err := rejectCrossTenantQueryInPath(targetWebhook, claims, tenantID); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}

		sourceFileID := in.SourceFileID
		format := strings.ToLower(strings.TrimSpace(in.Format))
		var (
			fallbackBlobB64 string
			inlineJSON      string
		)

		rawB64 := strings.TrimSpace(in.RawContentB64)
		if idx := strings.Index(rawB64, ";base64,"); idx >= 0 {
			rawB64 = rawB64[idx+len(";base64,"):]
		}

		if sourceFileID <= 0 && rawB64 != "" {
			rawBytes, bErr := base64.StdEncoding.DecodeString(rawB64)
			if bErr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid rawContentB64"})
				return
			}
			detected := DetectFormat(rawBytes, format)
			if format == "" {
				format = detected
			}
			upName := sanitizeFilename(in.Filename)
			if upName == "" {
				upName = fmt.Sprintf("import_source_%d%s", time.Now().UnixNano(), extForFormat(detected))
			}
			oboCtx := requestContextWithOBO(c, claims, "")
			if ticket, upErr := pfc.FileUploadBytes(oboCtx, upName, mimeForFormat(detected), rawBytes, "private"); upErr == nil && ticket != nil && ticket.FileID > 0 {
				sourceFileID = ticket.FileID
			} else {
				fallbackBlobB64 = base64.StdEncoding.EncodeToString(rawBytes)
			}
		} else if len(in.Rows) > 0 {
			b, _ := json.Marshal(in.Rows)
			inlineJSON = string(b)
		}

		if sourceFileID <= 0 && fallbackBlobB64 == "" && inlineJSON == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sourceFileId or rawContentB64 is required"})
			return
		}
		if format == "" {
			format = "xlsx"
		}

		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		task := IOTask{
			TenantID:          tenantID,
			UserID:            claims.UserId,
			Actor:             actorName(claims),
			UserToken:         "",
			Direction:         "import",
			ProfileCode:       strings.TrimSpace(in.ProfileCode),
			Format:            format,
			Status:            "pending",
			SourceFileID:      sourceFileID,
			TargetWebhook:     targetWebhook,
			InlinePayloadJSON: inlineJSON,
			FallbackBlobB64:   fallbackBlobB64,
			CreatedAt:         time.Now().UTC(),
		}
		if err := taskRepo.Create(tctx, &task); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		worker.Wake()
		c.JSON(http.StatusAccepted, gin.H{
			"taskId":       task.ID,
			"sourceFileId": task.SourceFileID,
			"status":       task.Status,
		})
	})

	r.POST(mount+"/archives", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			FileIDs     []int64 `json:"fileIds"`
			ArchiveName string  `json:"archiveName"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid archive request payload"})
			return
		}

		cleanIDs := make([]int64, 0, len(in.FileIDs))
		for _, id := range in.FileIDs {
			if id > 0 {
				cleanIDs = append(cleanIDs, id)
			}
		}
		if len(cleanIDs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "at least one positive fileId is required"})
			return
		}
		if len(cleanIDs) > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "maximum 200 fileIds per archive task"})
			return
		}

		archiveName := sanitizeFilename(in.ArchiveName)
		if archiveName == "" {
			archiveName = fmt.Sprintf("bundle_%d.zip", time.Now().Unix())
		} else if !strings.HasSuffix(strings.ToLower(archiveName), ".zip") {
			archiveName += ".zip"
		}

		payloadBytes, _ := json.Marshal(archiveTaskPayload{FileIDs: cleanIDs})
		tenantID := resolveTenantID(c, claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		task := IOTask{
			TenantID:          tenantID,
			UserID:            claims.UserId,
			Actor:             actorName(claims),
			UserToken:         "",
			Direction:         "archive_zip",
			Format:            "zip",
			Status:            "pending",
			InlinePayloadJSON: string(payloadBytes),
			ResultFilename:    archiveName,
			TotalRows:         len(cleanIDs),
			CreatedAt:         time.Now().UTC(),
		}
		if err := taskRepo.Create(tctx, &task); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		worker.Wake()
		c.JSON(http.StatusAccepted, gin.H{
			"taskId":      task.ID,
			"archiveName": archiveName,
			"status":      task.Status,
		})
	})

	r.POST(mount+"/fetch-url", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		var in struct {
			SourceURL string `json:"sourceUrl"`
			Filename  string `json:"filename"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid fetch-url payload"})
			return
		}
		u, vErr := ValidateRemoteFetchURL(c.Request.Context(), in.SourceURL)
		if vErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": vErr.Error()})
			return
		}

		tenantID := resolveTenantID(c, claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		task := IOTask{
			TenantID:       tenantID,
			UserID:         claims.UserId,
			Actor:          actorName(claims),
			UserToken:      "",
			Direction:      "fetch_url",
			Format:         "bin",
			Status:         "pending",
			SourcePath:     u.String(),
			ResultFilename: sanitizeFilename(in.Filename),
			TotalRows:      1,
			CreatedAt:      time.Now().UTC(),
		}
		if err := taskRepo.Create(tctx, &task); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		worker.Wake()
		c.JSON(http.StatusAccepted, gin.H{
			"taskId":    task.ID,
			"sourceUrl": u.String(),
			"status":    task.Status,
		})
	})

	// ── Tenant-Isolated Tasks & Presigned Downloads ─────────────────

	r.GET(mount+"/tasks", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := effectiveTenantID(claims)
		tctx := pform.WithTenantID(c.Request.Context(), tenantID)
		direction := strings.TrimSpace(c.Query("direction"))
		status := strings.TrimSpace(c.Query("status"))

		tasks, err := taskRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if direction != "" {
				q = q.Where("direction = ?", direction)
			}
			if status != "" {
				q = q.Where("status = ?", status)
			}
			return q.Order("id DESC").Limit(100)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range tasks {
			hydrateTask(&tasks[i])
		}
		c.JSON(http.StatusOK, gin.H{"tasks": tasks})
	})

	r.GET(mount+"/tasks/:id", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		taskID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || taskID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		task, err := taskRepo.Find(tctx, taskID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		hydrateTask(task)
		c.JSON(http.StatusOK, gin.H{"task": task})
	})

	r.POST(mount+"/tasks/:id/cancel", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		taskID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || taskID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		task, err := taskRepo.Find(tctx, taskID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if task.Status == "succeeded" || task.Status == "partial_failed" || task.Status == "failed" || task.Status == "canceled" {
			hydrateTask(task)
			c.JSON(http.StatusOK, gin.H{"task": task})
			return
		}
		fin := time.Now().UTC()
		if uErr := taskRepo.Updates(tctx, task.ID, map[string]any{
			"status":      "canceled",
			"lease_until": nil,
			"finished_at": &fin,
		}); uErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": uErr.Error()})
			return
		}
		task.Status = "canceled"
		task.FinishedAt = &fin
		hydrateTask(task)
		c.JSON(http.StatusOK, gin.H{"task": task})
	})

	r.GET(mount+"/tasks/:id/download", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		taskID, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || taskID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		task, err := taskRepo.Find(tctx, taskID)
		if err != nil {
			if pform.IsNotFound(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		kind := strings.ToLower(strings.TrimSpace(c.DefaultQuery("kind", "result")))
		var (
			fileID      int64
			filename    string
			mime        string
			fallbackB64 string
		)
		if kind == "error" {
			fileID = task.ErrorFileID
			filename = fmt.Sprintf("error_report_task_%d.csv", task.ID)
			mime = "text/csv; charset=utf-8"
			fallbackB64 = task.FallbackErrB64
		} else {
			fileID = task.ResultFileID
			filename = task.ResultFilename
			if filename == "" {
				filename = fmt.Sprintf("task_%d%s", task.ID, extForFormat(task.Format))
			}
			mime = mimeForFormat(task.Format)
			fallbackB64 = task.FallbackBlobB64
		}

		if fileID > 0 {
			oboCtx := requestContextWithOBO(c, claims, "")
			ticket, pErr := pfc.FilePresignDownload(oboCtx, fileID)
			if pErr == nil && ticket != nil && ticket.DownloadURL != "" {
				if ticket.File.Filename != "" {
					filename = ticket.File.Filename
				}
				if ticket.File.Mime != "" {
					mime = ticket.File.Mime
				}
				c.JSON(http.StatusOK, gin.H{
					"fileId":      fileID,
					"filename":    filename,
					"mime":        mime,
					"downloadUrl": ticket.DownloadURL,
					"expiresIn":   ticket.ExpiresIn,
				})
				return
			}
			if fallbackB64 == "" {
				c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("presign download from svc-file failed: %v", pErr)})
				return
			}
		}

		if fallbackB64 != "" {
			if c.Query("raw") == "1" {
				raw, bErr := base64.StdEncoding.DecodeString(fallbackB64)
				if bErr != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"error": "corrupted fallback blob"})
					return
				}
				c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
				c.Data(http.StatusOK, mime, raw)
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"fileId":      0,
				"filename":    filename,
				"mime":        mime,
				"downloadUrl": fmt.Sprintf("%s/tasks/%d/download?kind=%s&raw=1", mount, task.ID, kind),
				"dataUrl":     fmt.Sprintf("data:%s;base64,%s", mime, fallbackB64),
				"fallback":    true,
			})
			return
		}

		c.JSON(http.StatusNotFound, gin.H{"error": "requested file artifact is not available yet"})
	})

	// ── Staged Imported Records (Out-of-the-Box Local Sink/Source) ──

	r.GET(mount+"/staged", func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tctx := pform.WithTenantID(c.Request.Context(), effectiveTenantID(claims))
		profileCode := strings.TrimSpace(c.Query("profileCode"))
		records, err := stagedRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
			if profileCode != "" {
				q = q.Where("profile_code = ?", profileCode)
			}
			return q.Order("id DESC").Limit(200)
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		for i := range records {
			hydrateStaged(&records[i])
		}
		c.JSON(http.StatusOK, gin.H{"records": records})
	})

	// ── Inertia + Vue 3 + pf-ui Admin Console ───────────────────────

	inertia.MountConsole(r, func(c *gin.Context) {
		claims, ok := requireAuth(c)
		if !ok {
			return
		}
		tenantID := resolveTenantID(c, claims)

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"capabilities": gin.H{
				"realtime": pfc.IsCapabilityAvailable(c.Request.Context(), "/api/realtime"),
			},
			"profiles": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return listProfilesForTenant(ctx.Request.Context(), db, tenantID)
			}),
			"tasks": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				items, err := taskRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(80)
				})
				if err != nil {
					return []IOTask{}, err
				}
				for i := range items {
					hydrateTask(&items[i])
				}
				return items, nil
			}),
			"stagedRecords": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				tctx := pform.WithTenantID(ctx.Request.Context(), tenantID)
				items, err := stagedRepo.All(tctx, func(q *gorm.DB) *gorm.DB {
					return q.Order("id DESC").Limit(100)
				})
				if err != nil {
					return []IOStagedRecord{}, err
				}
				for i := range items {
					hydrateStaged(&items[i])
				}
				return items, nil
			}),
		})
	})

	return r
}

func listProfilesForTenant(ctx context.Context, db *gorm.DB, tenantID int) ([]IOProfile, error) {
	var list []IOProfile
	if err := db.WithContext(ctx).
		Where("tenant_id = 0 OR tenant_id = ?", tenantID).
		Order("tenant_id ASC, code ASC").
		Find(&list).Error; err != nil {
		return nil, err
	}
	byCode := make(map[string]int, len(list))
	dedup := make([]IOProfile, 0, len(list))
	for i := range list {
		hydrateProfile(&list[i])
		if idx, exists := byCode[list[i].Code]; exists {
			dedup[idx] = list[i]
		} else {
			byCode[list[i].Code] = len(dedup)
			dedup = append(dedup, list[i])
		}
	}
	return dedup, nil
}
