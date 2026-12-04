// specs/015 迁移规范：委托 sdk/go/pform 按序自应用 migrations/NNN_name.sql（append-only）。
package main

import (
	"embed"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func runMigrations(db *gorm.DB) error {
	return pform.MigrateSQL(db, migrationsFS, "migrations")
}
