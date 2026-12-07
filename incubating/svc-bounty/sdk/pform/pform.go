// Package pform provides PlatFarm's first-party Laravel-Eloquent-inspired Go ORM
// and dual migration toolkit built on top of GORM with zero CGO dependencies.
//
// Supported drivers (auto-detected from DSN):
//   - PostgreSQL: postgres:// or postgresql:// (via gorm.io/driver/postgres)
//   - SQLite (pure Go, CGO_ENABLED=0): sqlite://path, *.db, *.sqlite, :memory:, or empty DSN
//     (via github.com/glebarez/sqlite with automatic parent dir creation, WAL mode, and busy_timeout=5000ms)
package pform

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// ErrNotFound aliases gorm.ErrRecordNotFound for convenient error checking.
var ErrNotFound = gorm.ErrRecordNotFound

// IsNotFound reports whether err represents a record-not-found error.
func IsNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// TablePrefix returns the active PF_TABLE_PREFIX environment variable (PlatFarm specs/007).
func TablePrefix() string {
	return os.Getenv("PF_TABLE_PREFIX")
}

// TableName prepends PF_TABLE_PREFIX (if any) to a base table name.
func TableName(base string) string {
	return os.Getenv("PF_TABLE_PREFIX") + base
}

var pgIdentRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// AppendSearchPath returns dsn with PostgreSQL search_path=<schema> attached if not already present.
// Non-PostgreSQL DSNs or invalid/public schema names return dsn unchanged.
func AppendSearchPath(dsn, schema string) string {
	trimmed := strings.TrimSpace(dsn)
	schema = strings.TrimSpace(schema)
	if trimmed == "" || schema == "" || strings.EqualFold(schema, "public") || !pgIdentRE.MatchString(schema) {
		return trimmed
	}
	if !isPostgresDSN(trimmed) {
		return trimmed
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return trimmed
		}
		q := u.Query()
		if q.Get("search_path") == "" && !strings.Contains(q.Get("options"), "search_path") {
			q.Set("search_path", schema)
			u.RawQuery = q.Encode()
		}
		return u.String()
	}
	// libpq key=value DSN
	if !strings.Contains(lower, "search_path=") {
		return trimmed + " search_path=" + schema
	}
	return trimmed
}

func extractPostgresSearchPath(dsn string) (schema string, bootstrapDSN string) {
	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", dsn
		}
		q := u.Query()
		sp := strings.TrimSpace(q.Get("search_path"))
		if idx := strings.IndexByte(sp, ','); idx > 0 {
			sp = strings.TrimSpace(sp[:idx])
		}
		if sp == "" || strings.EqualFold(sp, "public") || !pgIdentRE.MatchString(sp) {
			return "", dsn
		}
		q.Del("search_path")
		u.RawQuery = q.Encode()
		return sp, u.String()
	}

	// Keyword/value libpq DSN (e.g. "host=localhost user=platfarm dbname=pf search_path=svc_xxx")
	if strings.Contains(lower, "search_path=") {
		fields := strings.Fields(dsn)
		kept := make([]string, 0, len(fields))
		var foundSchema string
		for _, tok := range fields {
			if len(tok) >= len("search_path=") && strings.EqualFold(tok[:len("search_path=")], "search_path=") {
				rawVal := strings.Trim(tok[len("search_path="):], `'"`)
				if idx := strings.IndexByte(rawVal, ','); idx > 0 {
					rawVal = strings.TrimSpace(rawVal[:idx])
				}
				foundSchema = strings.TrimSpace(rawVal)
				continue
			}
			kept = append(kept, tok)
		}
		if foundSchema != "" && !strings.EqualFold(foundSchema, "public") && pgIdentRE.MatchString(foundSchema) {
			return foundSchema, strings.Join(kept, " ")
		}
	}
	return "", dsn
}

func ensurePostgresSchema(dsn string) error {
	schemaName, bootstrapDSN := extractPostgresSearchPath(dsn)
	if schemaName == "" {
		return nil
	}
	bootDB, err := gorm.Open(postgres.Open(bootstrapDSN), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		return fmt.Errorf("pform: open postgres for schema bootstrap: %w", err)
	}
	sqlDB, sErr := bootDB.DB()
	if sErr == nil {
		defer sqlDB.Close()
	}
	stmt := fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS "%s"`, schemaName)
	if err := bootDB.Exec(stmt).Error; err != nil {
		return fmt.Errorf("pform: ensure schema %q: %w", schemaName, err)
	}
	return nil
}

// EnvDSN resolves a service's database DSN with single-DB multi-schema support:
//  1. Explicit service-specific env var in keys (e.g. CONFIG_DATABASE_URL) — allows dedicated DB override;
//  2. PF_SHARED_DATABASE_URL (injected from root DATABASE_URL by pctl) + PF_DB_SCHEMA (?search_path=<schema>);
//  3. DATABASE_URL (+ PF_DB_SCHEMA if set, e.g. isolated plugin or local single-DB dev).
func EnvDSN(keys ...string) string {
	schema := strings.TrimSpace(os.Getenv("PF_DB_SCHEMA"))
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			if k == "DATABASE_URL" && schema != "" {
				return AppendSearchPath(v, schema)
			}
			return v
		}
	}
	if shared := strings.TrimSpace(os.Getenv("PF_SHARED_DATABASE_URL")); shared != "" {
		return AppendSearchPath(shared, schema)
	}
	if base := strings.TrimSpace(os.Getenv("DATABASE_URL")); base != "" {
		return AppendSearchPath(base, schema)
	}
	return ""
}

// MustEnvDSN resolves EnvDSN(keys...) and exits via log.Fatalf if no database URL is configured.
func MustEnvDSN(keys ...string) string {
	dsn := EnvDSN(keys...)
	if dsn == "" {
		label := "DATABASE_URL"
		if len(keys) > 0 {
			label = strings.Join(keys, " / ") + " (or DATABASE_URL)"
		}
		log.Fatalf("%s is required", label)
	}
	return dsn
}

type openConfig struct {
	tablePrefix    string
	hasTablePrefix bool
	singularTable  bool
	logLevel       logger.LogLevel
	customLogger   logger.Interface
	gormConfig     *gorm.Config
	maxIdleConns   int
	maxOpenConns   int
	connMaxLife    time.Duration
}

// Option configures Open behavior.
type Option func(*openConfig)

// WithTablePrefix overrides the PF_TABLE_PREFIX environment variable for GORM NamingStrategy.
func WithTablePrefix(prefix string) Option {
	return func(c *openConfig) {
		c.tablePrefix = prefix
		c.hasTablePrefix = true
	}
}

// WithSingularTable configures GORM NamingStrategy SingularTable mode.
func WithSingularTable(singular bool) Option {
	return func(c *openConfig) {
		c.singularTable = singular
	}
}

// WithLogger sets a custom GORM logger.
func WithLogger(l logger.Interface) Option {
	return func(c *openConfig) {
		c.customLogger = l
	}
}

// WithLogLevel sets the default GORM logger verbosity level.
func WithLogLevel(level logger.LogLevel) Option {
	return func(c *openConfig) {
		c.logLevel = level
	}
}

// WithGormConfig provides a base *gorm.Config to customize GORM settings.
func WithGormConfig(cfg *gorm.Config) Option {
	return func(c *openConfig) {
		c.gormConfig = cfg
	}
}

// WithMaxConns configures database/sql connection pool limits.
func WithMaxConns(maxIdle, maxOpen int) Option {
	return func(c *openConfig) {
		c.maxIdleConns = maxIdle
		c.maxOpenConns = maxOpen
	}
}

// Open connects to PostgreSQL or pure-Go SQLite based on the DSN and applies
// PlatFarm conventions (PF_TABLE_PREFIX NamingStrategy, SQLite WAL + busy_timeout=5000ms).
func Open(dsn string, opts ...Option) (*gorm.DB, error) {
	cfg := &openConfig{
		tablePrefix: os.Getenv("PF_TABLE_PREFIX"),
		logLevel:    logger.Warn,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}

	var gormCfg gorm.Config
	if cfg.gormConfig != nil {
		gormCfg = *cfg.gormConfig
	}
	if gormCfg.NamingStrategy == nil {
		gormCfg.NamingStrategy = schema.NamingStrategy{
			TablePrefix:   cfg.tablePrefix,
			SingularTable: cfg.singularTable,
		}
	} else if ns, ok := gormCfg.NamingStrategy.(schema.NamingStrategy); ok {
		if ns.TablePrefix == "" && (cfg.hasTablePrefix || cfg.tablePrefix != "") {
			ns.TablePrefix = cfg.tablePrefix
		}
		if cfg.singularTable {
			ns.SingularTable = true
		}
		gormCfg.NamingStrategy = ns
	}
	if cfg.customLogger != nil {
		gormCfg.Logger = cfg.customLogger
	} else if gormCfg.Logger == nil {
		gormCfg.Logger = logger.New(log.New(os.Stderr, "\r\n", log.LstdFlags), logger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  cfg.logLevel,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		})
	}

	trimmed := strings.TrimSpace(dsn)
	if isPostgresDSN(trimmed) {
		if err := ensurePostgresSchema(trimmed); err != nil {
			return nil, err
		}
		db, err := gorm.Open(postgres.Open(trimmed), &gormCfg)
		if err != nil {
			return nil, fmt.Errorf("pform: open postgres: %w", err)
		}
		if err := configurePool(db, cfg, false); err != nil {
			return nil, err
		}
		return db, nil
	}

	sqliteDSN, isMemory, err := prepareSQLiteDSN(trimmed)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(sqlite.Open(sqliteDSN), &gormCfg)
	if err != nil {
		return nil, fmt.Errorf("pform: open sqlite: %w", err)
	}
	if err := configurePool(db, cfg, isMemory); err != nil {
		return nil, err
	}

	// Ensure concurrency pragmas are active on initial connection as well.
	if err := db.Exec("PRAGMA busy_timeout = 5000;").Error; err != nil {
		return nil, fmt.Errorf("pform: set sqlite busy_timeout: %w", err)
	}
	if !isMemory {
		if err := db.Exec("PRAGMA journal_mode = WAL;").Error; err != nil {
			return nil, fmt.Errorf("pform: set sqlite WAL mode: %w", err)
		}
		_ = db.Exec("PRAGMA synchronous = NORMAL;").Error
	}
	_ = db.Exec("PRAGMA foreign_keys = ON;").Error

	return db, nil
}

func isPostgresDSN(dsn string) bool {
	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		return true
	}
	// Support libpq key=value format (e.g. "host=localhost user=platfarm dbname=pf_svc_...")
	return strings.Contains(lower, "host=") && strings.Contains(lower, "dbname=")
}

func prepareSQLiteDSN(dsn string) (finalDSN string, isMemory bool, err error) {
	raw := dsn
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "sqlite3://"):
		raw = raw[len("sqlite3://"):]
	case strings.HasPrefix(lower, "sqlite://"):
		raw = raw[len("sqlite://"):]
	}

	if raw == "" || raw == ":memory:" || strings.HasPrefix(strings.ToLower(raw), "file::memory:") {
		return appendSQLitePragmas(":memory:", true), true, nil
	}

	basePath, query, hasQuery := strings.Cut(raw, "?")
	if strings.Contains(strings.ToLower(query), "mode=memory") || basePath == ":memory:" {
		if hasQuery {
			return appendSQLitePragmas(basePath+"?"+query, true), true, nil
		}
		return appendSQLitePragmas(":memory:", true), true, nil
	}

	fsPath := strings.TrimPrefix(basePath, "file:")
	if fsPath != "" && fsPath != ":memory:" {
		dir := filepath.Dir(fsPath)
		if dir != "" && dir != "." {
			if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
				return "", false, fmt.Errorf("pform: create sqlite parent dir %q: %w", dir, mkErr)
			}
		}
	}

	rebuilt := basePath
	if hasQuery && query != "" {
		rebuilt = basePath + "?" + query
	}
	return appendSQLitePragmas(rebuilt, false), false, nil
}

func appendSQLitePragmas(dsn string, isMemory bool) string {
	base, rawQuery, _ := strings.Cut(dsn, "?")
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		vals = url.Values{}
	}
	existing := strings.ToLower(strings.Join(vals["_pragma"], ","))
	if !strings.Contains(existing, "busy_timeout") {
		vals.Add("_pragma", "busy_timeout(5000)")
	}
	if !isMemory && !strings.Contains(existing, "journal_mode") {
		vals.Add("_pragma", "journal_mode(WAL)")
	}
	if !strings.Contains(existing, "foreign_keys") {
		vals.Add("_pragma", "foreign_keys(1)")
	}
	encoded := vals.Encode()
	if encoded == "" {
		return base
	}
	return base + "?" + encoded
}

func configurePool(db *gorm.DB, cfg *openConfig, isSQLiteMemory bool) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("pform: get sql.DB: %w", err)
	}
	if isSQLiteMemory && cfg.maxOpenConns <= 0 {
		// Standard ":memory:" creates an isolated database per connection in database/sql;
		// pinning MaxOpenConns(1) ensures in-memory tables persist across goroutines/transactions.
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		return nil
	}
	// Ensure bounded connection pools by default in multi-replica / multi-host deployments,
	// with environment variable overrides (PF_DB_MAX_OPEN_CONNS / PF_DB_MAX_IDLE_CONNS / PF_DB_CONN_MAX_LIFETIME)
	// and explicit Option overrides taking highest precedence.
	maxOpen := 25
	if v, err := strconv.Atoi(os.Getenv("PF_DB_MAX_OPEN_CONNS")); err == nil && v > 0 {
		maxOpen = v
	}
	if cfg.maxOpenConns > 0 {
		maxOpen = cfg.maxOpenConns
	}

	maxIdle := 5
	if v, err := strconv.Atoi(os.Getenv("PF_DB_MAX_IDLE_CONNS")); err == nil && v > 0 {
		maxIdle = v
	}
	if cfg.maxIdleConns > 0 {
		maxIdle = cfg.maxIdleConns
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}

	connLife := 30 * time.Minute
	if v := os.Getenv("PF_DB_CONN_MAX_LIFETIME"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			connLife = d
		}
	}
	if cfg.connMaxLife > 0 {
		connLife = cfg.connMaxLife
	}

	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(connLife)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	return nil
}
