-- 003_tenant.sql: Multi-tenant isolation for repos
ALTER TABLE repos ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 1;
CREATE INDEX IF NOT EXISTS idx_repos_tenant ON repos (tenant_id, id);
