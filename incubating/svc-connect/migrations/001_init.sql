-- 001_init.sql: svc-connect 连接器应用、分布式共享 Token 缓存、Webhook 扇出路由、事件去重与投递日志表
-- 100% 兼容 PostgreSQL 与 SQLite :memory:（由 pform.MigrateSQL 自动适配）

CREATE TABLE IF NOT EXISTS connect_apps (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    app_key          TEXT NOT NULL,
    name             TEXT NOT NULL,
    provider         TEXT NOT NULL,
    config_namespace TEXT NOT NULL DEFAULT '',
    key_map_json     JSONB NOT NULL DEFAULT '{}',
    api_base_url     TEXT NOT NULL DEFAULT '',
    default_scopes   TEXT NOT NULL DEFAULT '',
    enabled          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, app_key)
);

CREATE INDEX IF NOT EXISTS idx_connect_apps_provider_key ON connect_apps (provider, app_key);

CREATE TABLE IF NOT EXISTS connect_token_cache (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    INT NOT NULL DEFAULT 1,
    app_key      TEXT NOT NULL,
    access_token TEXT NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL,
    version      BIGINT NOT NULL DEFAULT 1,
    refreshed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, app_key)
);

CREATE TABLE IF NOT EXISTS connect_webhook_routes (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         INT NOT NULL DEFAULT 1,
    app_key           TEXT NOT NULL,
    name              TEXT NOT NULL,
    event_pattern     TEXT NOT NULL DEFAULT '*',
    target_url        TEXT NOT NULL,
    auth_mode         TEXT NOT NULL DEFAULT 'service_token',
    secret_config_key TEXT NOT NULL DEFAULT '',
    priority          INT NOT NULL DEFAULT 100,
    enabled           BOOLEAN NOT NULL DEFAULT TRUE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_connect_routes_tenant_app ON connect_webhook_routes (tenant_id, app_key, enabled, priority, id);

CREATE TABLE IF NOT EXISTS connect_webhook_events (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         INT NOT NULL DEFAULT 1,
    app_key           TEXT NOT NULL,
    provider          TEXT NOT NULL,
    external_event_id TEXT NOT NULL,
    event_type        TEXT NOT NULL,
    payload_json      JSONB NOT NULL DEFAULT '{}',
    received_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, app_key, external_event_id)
);

CREATE INDEX IF NOT EXISTS idx_connect_events_tenant_rec ON connect_webhook_events (tenant_id, id DESC);

CREATE TABLE IF NOT EXISTS connect_delivery_logs (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INT NOT NULL DEFAULT 1,
    event_id    BIGINT NOT NULL,
    route_id    BIGINT NOT NULL,
    target_url  TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'ok',
    http_status INT NOT NULL DEFAULT 0,
    latency_ms  BIGINT NOT NULL DEFAULT 0,
    error_msg   TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_connect_deliveries_tenant_id ON connect_delivery_logs (tenant_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_connect_deliveries_event_id ON connect_delivery_logs (tenant_id, event_id, id DESC);
