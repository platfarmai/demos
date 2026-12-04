// specs/015 迁移规范：委托 sdk/go/pform 打开数据库并按序应用 migrations/NNN_name.sql。
package main

import (
	"context"
	"embed"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func initORM(ctx context.Context, dsn string, opts ...pform.Option) (*gorm.DB, error) {
	ormDB, err := pform.Open(dsn, opts...)
	if err != nil {
		return nil, err
	}
	if err := pform.MigrateSQLContext(ctx, ormDB, migrationsFS, "migrations"); err != nil {
		return nil, err
	}
	return ormDB, nil
}
