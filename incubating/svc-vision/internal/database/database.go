package database

import (
	"fmt"
	"os"

	"github.com/platfarmai/sdk/go/pform"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"platfarm/svc-vision/internal/config"
)

var DB *gorm.DB

// Init 通过 sdk/go/pform 连接 PlatFarm 分配的独立 Postgres 库（或测试 SQLite 库），
// DSN 由环境变量 VISION_DATABASE_URL 提供。
// schema 由 specs/015 迁移运行器（根包 migrate.go 委托 pform.MigrateSQL）在启动时自应用。
func Init(cfg *config.Config) error {
	dsn := os.Getenv("VISION_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		return fmt.Errorf("VISION_DATABASE_URL or DATABASE_URL is required")
	}

	var err error
	DB, err = pform.Open(
		dsn,
		pform.WithGormConfig(&gorm.Config{PrepareStmt: true}),
		pform.WithLogLevel(logLevel(cfg.Logging.Level)),
		pform.WithMaxConns(10, 20),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}

	logrus.Info("database connection established")
	return nil
}

func logLevel(level string) logger.LogLevel {
	switch level {
	case "debug":
		return logger.Info
	case "info":
		return logger.Warn
	case "warn":
		return logger.Warn
	case "error":
		return logger.Error
	default:
		return logger.Warn
	}
}

func GetDB() *gorm.DB {
	return DB
}

func Close() error {
	if DB != nil {
		sqlDB, err := DB.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}
	return nil
}
