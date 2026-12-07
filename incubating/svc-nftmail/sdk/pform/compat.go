package pform

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RawJSON stores raw JSON documents transparently across PostgreSQL (JSONB)
// and pure-Go SQLite (TEXT) without double-encoding or driver scan errors.
type RawJSON json.RawMessage

// GormDataType hints GORM AutoMigrate to use jsonb on PostgreSQL while SQLite
// accepts jsonb as TEXT affinity.
func (RawJSON) GormDataType() string { return "jsonb" }

func (j RawJSON) Value() (driver.Value, error) {
	if len(j) == 0 {
		return "null", nil
	}
	return string(j), nil
}

func (j *RawJSON) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*j = nil
	case []byte:
		*j = append((*j)[:0], v...)
	case string:
		*j = RawJSON(v)
	default:
		return fmt.Errorf("pform: unsupported RawJSON scan type %T", src)
	}
	return nil
}

func (j RawJSON) MarshalJSON() ([]byte, error) {
	if len(j) == 0 {
		return []byte("null"), nil
	}
	return []byte(j), nil
}

func (j *RawJSON) UnmarshalJSON(b []byte) error {
	*j = append((*j)[:0], b...)
	return nil
}

// IsPostgres reports whether db is backed by the PostgreSQL GORM dialector.
func IsPostgres(db *gorm.DB) bool {
	return db != nil && db.Dialector != nil && db.Dialector.Name() == "postgres"
}

// IsSQLite reports whether db is backed by the SQLite GORM dialector.
func IsSQLite(db *gorm.DB) bool {
	return db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite"
}

// LockForUpdate attaches SELECT ... FOR UPDATE row locking on PostgreSQL and
// acts as a safe no-op on SQLite (which does not support FOR UPDATE syntax),
// allowing transactional services to share one code path across prod Postgres
// and :memory: SQLite unit tests.
func LockForUpdate(tx *gorm.DB) *gorm.DB {
	if IsPostgres(tx) {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

// QualifyColumn returns "<TableName(table)>.<col>", which avoids PostgreSQL
// SQLSTATE 42702 ("column reference is ambiguous") inside ON CONFLICT DO UPDATE
// expressions while honoring PF_TABLE_PREFIX and remaining valid on SQLite.
func QualifyColumn(table, col string) string {
	return TableName(table) + "." + col
}

// IsUniqueViolation reports whether err represents a unique-constraint conflict
// on either PostgreSQL (SQLSTATE 23505), GORM (ErrDuplicatedKey), or SQLite
// ("UNIQUE constraint failed"). Optional substr arguments narrow the match to a
// specific constraint or column name.
func IsUniqueViolation(err error, substr ...string) bool {
	if err == nil {
		return false
	}
	matchSubstr := func(haystacks ...string) bool {
		if len(substr) == 0 {
			return true
		}
		for _, want := range substr {
			if want == "" {
				return true
			}
			for _, h := range haystacks {
				if strings.Contains(h, want) {
					return true
				}
			}
		}
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return matchSubstr(pgErr.ConstraintName, pgErr.Detail, pgErr.Message)
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return matchSubstr(err.Error())
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") {
		return matchSubstr(msg)
	}
	return false
}

// IsForeignKeyViolation reports whether err represents a foreign-key violation
// on PostgreSQL (SQLSTATE 23503), GORM (ErrForeignKeyViolated), or SQLite.
func IsForeignKeyViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return true
	}
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return true
	}
	return strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// IsCheckViolation reports whether err represents a CHECK constraint violation
// on PostgreSQL (SQLSTATE 23514) or SQLite.
func IsCheckViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23514" {
		return true
	}
	return strings.Contains(err.Error(), "CHECK constraint failed")
}
