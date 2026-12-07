-- 001_init.sql: svc-relay 全渠道消息中转台表结构
-- 兼容 PostgreSQL 与 SQLite :memory:（由 pform.MigrateSQL 自动适配）

CREATE TABLE IF NOT EXISTS relay_channels (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL DEFAULT 1,
    channel_code        TEXT NOT NULL,
    name                TEXT NOT NULL,
    kind                TEXT NOT NULL,
    connect_app_key     TEXT NOT NULL DEFAULT '',
    external_account_id TEXT NOT NULL DEFAULT '',
    config_json         JSONB NOT NULL DEFAULT '{}',
    enabled             BOOLEAN NOT NULL DEFAULT TRUE,
    cursor_token        TEXT NOT NULL DEFAULT '',
    last_sync_at        TIMESTAMPTZ NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, channel_code)
);

CREATE INDEX IF NOT EXISTS idx_relay_channels_tenant_kind
    ON relay_channels (tenant_id, kind, enabled);

CREATE INDEX IF NOT EXISTS idx_relay_channels_connect_app
    ON relay_channels (tenant_id, connect_app_key, kind);

CREATE TABLE IF NOT EXISTS relay_conversations (
    id                 BIGSERIAL PRIMARY KEY,
    tenant_id          INTEGER NOT NULL DEFAULT 1,
    conv_no            TEXT NOT NULL UNIQUE,
    channel_code       TEXT NOT NULL,
    kind               TEXT NOT NULL,
    external_peer_id   TEXT NOT NULL,
    external_thread_id TEXT NOT NULL DEFAULT '',
    peer_name          TEXT NOT NULL DEFAULT '',
    peer_avatar        TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'open',
    metadata_json      JSONB NOT NULL DEFAULT '{}',
    last_msg_preview   TEXT NOT NULL DEFAULT '',
    last_msg_at        TIMESTAMPTZ NULL,
    unread_count       INTEGER NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_relay_convs_tenant_lookup
    ON relay_conversations (tenant_id, channel_code, external_peer_id, external_thread_id);

CREATE INDEX IF NOT EXISTS idx_relay_convs_tenant_status_time
    ON relay_conversations (tenant_id, status, last_msg_at DESC);

CREATE TABLE IF NOT EXISTS relay_messages (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL DEFAULT 1,
    conv_no         TEXT NOT NULL,
    channel_code    TEXT NOT NULL,
    direction       TEXT NOT NULL,
    external_msg_id TEXT NOT NULL DEFAULT '',
    sender_type     TEXT NOT NULL DEFAULT 'customer',
    sender_id       TEXT NOT NULL DEFAULT '',
    sender_name     TEXT NOT NULL DEFAULT '',
    msg_type        TEXT NOT NULL DEFAULT 'text',
    text_content    TEXT NOT NULL DEFAULT '',
    media_json      JSONB NOT NULL DEFAULT '{}',
    raw_json        JSONB NOT NULL DEFAULT '{}',
    delivery_status TEXT NOT NULL DEFAULT 'received',
    error_msg       TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_relay_messages_conv
    ON relay_messages (tenant_id, conv_no, id ASC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_messages_ext_dedup
    ON relay_messages (tenant_id, channel_code, external_msg_id)
    WHERE external_msg_id <> '';

CREATE TABLE IF NOT EXISTS relay_forward_rules (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL DEFAULT 1,
    name            TEXT NOT NULL,
    channel_pattern TEXT NOT NULL DEFAULT '*',
    event_type      TEXT NOT NULL DEFAULT 'message.inbound',
    target_url      TEXT NOT NULL,
    auth_mode       TEXT NOT NULL DEFAULT 'service_token',
    priority        INTEGER NOT NULL DEFAULT 100,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_relay_rules_tenant_enabled
    ON relay_forward_rules (tenant_id, enabled, priority ASC, id ASC);

CREATE TABLE IF NOT EXISTS relay_forward_logs (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INTEGER NOT NULL DEFAULT 1,
    rule_id     BIGINT NOT NULL,
    conv_no     TEXT NOT NULL,
    msg_id      BIGINT NOT NULL,
    target_url  TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'ok',
    http_status INTEGER NOT NULL DEFAULT 0,
    error_msg   TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_relay_fwd_logs_tenant_id
    ON relay_forward_logs (tenant_id, id DESC);
