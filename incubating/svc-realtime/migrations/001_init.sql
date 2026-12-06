CREATE TABLE IF NOT EXISTS rt_messages (
    id BIGSERIAL PRIMARY KEY,
    tenant_id INT NOT NULL DEFAULT 0,
    user_id INT NOT NULL DEFAULT 0,
    topic TEXT NOT NULL DEFAULT 'default',
    event TEXT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    sender TEXT NOT NULL DEFAULT '',
    delivered_count INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rt_messages_tenant_id ON rt_messages (tenant_id, id DESC);
