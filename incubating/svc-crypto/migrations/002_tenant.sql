-- 002_tenant.sql: Multi-tenant isolation for crypto keys and channels (tenant_id = 0 for cluster-wide defaults).
ALTER TABLE crypto_keys ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE crypto_channels ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_crypto_keys_tenant_status ON crypto_keys (tenant_id, status);
CREATE INDEX IF NOT EXISTS idx_crypto_channels_tenant ON crypto_channels (tenant_id, id);
