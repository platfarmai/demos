package pform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

var (
	rePgSerialPK   = regexp.MustCompile(`(?i)\b(BIGSERIAL|SERIAL)\s+PRIMARY\s+KEY\b`)
	rePgTimestampt = regexp.MustCompile(`(?i)\bTIMESTAMPTZ\b`)
	rePgJSONB      = regexp.MustCompile(`(?i)\bJSONB\b`)
	rePgNowFunc    = regexp.MustCompile(`(?i)\bNOW\(\)`)
)

func adaptSQLForSQLite(sqlText string) string {
	out := rePgSerialPK.ReplaceAllString(sqlText, "INTEGER PRIMARY KEY AUTOINCREMENT")
	out = rePgTimestampt.ReplaceAllString(out, "TIMESTAMP")
	out = rePgJSONB.ReplaceAllString(out, "TEXT")
	out = rePgNowFunc.ReplaceAllString(out, "CURRENT_TIMESTAMP")
	return out
}

const migrationsTableDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
)`

// AutoMigrate runs GORM schema auto-migration for the provided model structs.
func AutoMigrate(db *gorm.DB, models ...any) error {
	if db == nil {
		return errors.New("pform: nil *gorm.DB passed to AutoMigrate")
	}
	if len(models) == 0 {
		return nil
	}
	return db.AutoMigrate(models...)
}

// MigrateSQL executes append-only NNN_*.sql files from sqlFS/dir in lexical order,
// tracking applied versions in the schema_migrations table (PlatFarm specs/015).
func MigrateSQL(db *gorm.DB, sqlFS fs.FS, dir string) error {
	return MigrateSQLContext(context.Background(), db, sqlFS, dir)
}

// MigrateSQLContext is the context-aware variant of MigrateSQL.
func MigrateSQLContext(ctx context.Context, db *gorm.DB, sqlFS fs.FS, dir string) error {
	if db == nil {
		return errors.New("pform: nil *gorm.DB passed to MigrateSQL")
	}
	if sqlFS == nil {
		return errors.New("pform: nil fs.FS passed to MigrateSQL")
	}
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		cleanDir = "."
	}
	cleanDir = path.Clean(strings.ReplaceAll(cleanDir, "\\", "/"))

	// In multi-host / multi-replica deployments, serialize concurrent startup DDL migrations
	// on PostgreSQL via a session advisory lock pinned to a dedicated *sql.Conn.
	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		sqlDB, err := db.DB()
		if err != nil {
			return fmt.Errorf("pform: get sql.DB for migration lock: %w", err)
		}
		lockConn, err := sqlDB.Conn(ctx)
		if err != nil {
			return fmt.Errorf("pform: acquire conn for migration lock: %w", err)
		}
		if _, err := lockConn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext('pform_migrate:' || current_database() || ':' || COALESCE(current_schema(), 'public')))`); err != nil {
			_ = lockConn.Close()
			return fmt.Errorf("pform: acquire pg_advisory_lock: %w", err)
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = lockConn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtext('pform_migrate:' || current_database() || ':' || COALESCE(current_schema(), 'public')))`)
			_ = lockConn.Close()
		}()
	}

	if err := db.WithContext(ctx).Exec(migrationsTableDDL).Error; err != nil {
		return fmt.Errorf("pform: ensure schema_migrations table: %w", err)
	}

	entries, err := fs.ReadDir(sqlFS, cleanDir)
	if err != nil {
		return fmt.Errorf("pform: read migrations dir %q: %w", cleanDir, err)
	}

	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	type migrationFile struct {
		version int
		name    string
	}
	seenVersions := make(map[int]string, len(names))
	files := make([]migrationFile, 0, len(names))
	for _, name := range names {
		prefix, _, hasUnderscore := strings.Cut(name, "_")
		if !hasUnderscore || prefix == "" {
			return fmt.Errorf("pform: migration %q must follow NNN_description.sql naming", name)
		}
		ver, convErr := strconv.Atoi(prefix)
		if convErr != nil || ver < 0 {
			return fmt.Errorf("pform: migration %q must start with numeric version prefix: %w", name, convErr)
		}
		if prev, dup := seenVersions[ver]; dup {
			return fmt.Errorf("pform: duplicate migration version %d in %q and %q", ver, prev, name)
		}
		seenVersions[ver] = name
		files = append(files, migrationFile{version: ver, name: name})
	}

	for _, mf := range files {
		var count int64
		if err := db.WithContext(ctx).
			Raw("SELECT COUNT(1) FROM schema_migrations WHERE version = ?", mf.version).
			Scan(&count).Error; err != nil {
			return fmt.Errorf("pform: check migration %q: %w", mf.name, err)
		}
		if count > 0 {
			continue
		}

		filePath := mf.name
		if cleanDir != "." {
			filePath = path.Join(cleanDir, mf.name)
		}
		rawSQL, err := fs.ReadFile(sqlFS, filePath)
		if err != nil {
			return fmt.Errorf("pform: read migration %q: %w", filePath, err)
		}

		sqlText := string(rawSQL)
		if db.Dialector != nil && db.Dialector.Name() == "sqlite" {
			sqlText = adaptSQLForSQLite(sqlText)
		}
		stmts := splitSQLStatements(sqlText)
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var innerCount int64
			if err := tx.Raw("SELECT COUNT(1) FROM schema_migrations WHERE version = ?", mf.version).
				Scan(&innerCount).Error; err != nil {
				return err
			}
			if innerCount > 0 {
				return nil
			}
			for _, stmt := range stmts {
				if err := tx.Exec(stmt).Error; err != nil {
					return fmt.Errorf("exec statement: %w", err)
				}
			}
			return tx.Exec(
				"INSERT INTO schema_migrations (version, name) VALUES (?, ?)",
				mf.version, mf.name,
			).Error
		})
		if err != nil {
			return fmt.Errorf("pform: apply migration %q: %w", mf.name, err)
		}
	}

	return nil
}

// splitSQLStatements splits a multi-statement SQL script on top-level semicolons while
// preserving single-quoted strings, double-quoted identifiers, PostgreSQL dollar-quoted
// blocks ($tag$...$tag$), single-line comments (--), and block comments (/* ... */).
func splitSQLStatements(script string) []string {
	var stmts []string
	var cur strings.Builder
	n := len(script)

	inSingle := false
	inDouble := false
	inLineComment := false
	inBlockComment := false
	dollarTag := ""

	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if hasExecutableSQL(s) {
			stmts = append(stmts, s)
		}
	}

	for i := 0; i < n; i++ {
		ch := script[i]

		if inLineComment {
			cur.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			cur.WriteByte(ch)
			if ch == '*' && i+1 < n && script[i+1] == '/' {
				cur.WriteByte('/')
				i++
				inBlockComment = false
			}
			continue
		}
		if dollarTag != "" {
			if ch == '$' && strings.HasPrefix(script[i:], dollarTag) {
				cur.WriteString(dollarTag)
				i += len(dollarTag) - 1
				dollarTag = ""
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && script[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '"' {
				if i+1 < n && script[i+1] == '"' {
					cur.WriteByte('"')
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}

		// Top-level state
		if ch == '-' && i+1 < n && script[i+1] == '-' {
			cur.WriteString("--")
			i++
			inLineComment = true
			continue
		}
		if ch == '/' && i+1 < n && script[i+1] == '*' {
			cur.WriteString("/*")
			i++
			inBlockComment = true
			continue
		}
		if ch == '\'' {
			cur.WriteByte(ch)
			inSingle = true
			continue
		}
		if ch == '"' {
			cur.WriteByte(ch)
			inDouble = true
			continue
		}
		if ch == '$' {
			if tag := matchDollarTag(script[i:]); tag != "" {
				cur.WriteString(tag)
				i += len(tag) - 1
				dollarTag = tag
				continue
			}
		}
		if ch == ';' {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return stmts
}

func matchDollarTag(s string) string {
	if len(s) < 2 || s[0] != '$' {
		return ""
	}
	if s[1] == '$' {
		return "$$"
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			return s[:i+1]
		}
		isIdent := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 1 && c >= '0' && c <= '9')
		if !isIdent {
			return ""
		}
	}
	return ""
}

func hasExecutableSQL(stmt string) bool {
	s := strings.TrimSpace(stmt)
	for s != "" {
		if strings.HasPrefix(s, "--") {
			idx := strings.IndexByte(s, '\n')
			if idx < 0 {
				return false
			}
			s = strings.TrimSpace(s[idx+1:])
			continue
		}
		if strings.HasPrefix(s, "/*") {
			idx := strings.Index(s, "*/")
			if idx < 0 {
				return false
			}
			s = strings.TrimSpace(s[idx+2:])
			continue
		}
		return true
	}
	return false
}
