-- 001_init.sql: svc-edge 异地边缘算力节点表与调用审计遥测流水表
-- 兼容 PostgreSQL (JSONB / TIMESTAMPTZ / BIGSERIAL) 与纯 Go SQLite (:memory: 单测自动适配)

CREATE TABLE IF NOT EXISTS edge_nodes (
    id                   BIGSERIAL PRIMARY KEY,
    tenant_id            INTEGER NOT NULL DEFAULT 1,
    node_key             VARCHAR(128) NOT NULL,
    name                 VARCHAR(255) NOT NULL DEFAULT '',
    token_hash           VARCHAR(64) NOT NULL,
    token_prefix         VARCHAR(32) NOT NULL DEFAULT '',
    allowed_capabilities JSONB NOT NULL DEFAULT '[]',
    status               VARCHAR(32) NOT NULL DEFAULT 'active',
    online               BOOLEAN NOT NULL DEFAULT FALSE,
    last_seen_at         TIMESTAMPTZ,
    remote_ip            VARCHAR(128) NOT NULL DEFAULT '',
    agent_version        VARCHAR(64) NOT NULL DEFAULT '',
    rtt_ms               INTEGER NOT NULL DEFAULT 0,
    exposed_targets_json JSONB NOT NULL DEFAULT '[]',
    total_requests       BIGINT NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uidx_edge_nodes_tenant_key
    ON edge_nodes (tenant_id, node_key);

CREATE UNIQUE INDEX IF NOT EXISTS uidx_edge_nodes_token_hash
    ON edge_nodes (token_hash);

CREATE INDEX IF NOT EXISTS idx_edge_nodes_tenant_online
    ON edge_nodes (tenant_id, online, status);

CREATE TABLE IF NOT EXISTS edge_invocations (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INTEGER NOT NULL DEFAULT 1,
    req_id      VARCHAR(64) NOT NULL,
    node_key    VARCHAR(128) NOT NULL,
    capability  VARCHAR(128) NOT NULL,
    method      VARCHAR(16) NOT NULL,
    target_path VARCHAR(1024) NOT NULL,
    status_code INTEGER NOT NULL DEFAULT 0,
    duration_ms BIGINT NOT NULL DEFAULT 0,
    caller      VARCHAR(255) NOT NULL DEFAULT '',
    error_msg   TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_edge_invocations_tenant_created
    ON edge_invocations (tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_edge_invocations_tenant_cap
    ON edge_invocations (tenant_id, capability);
