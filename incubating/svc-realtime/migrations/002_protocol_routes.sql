CREATE TABLE IF NOT EXISTS rt_routes (
    id BIGSERIAL PRIMARY KEY,
    tenant_id INT NOT NULL DEFAULT 0,
    event_pattern TEXT NOT NULL,
    target_url TEXT NOT NULL,
    timeout_ms INT NOT NULL DEFAULT 5000,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_rt_routes_tenant_pattern ON rt_routes (tenant_id, event_pattern);
