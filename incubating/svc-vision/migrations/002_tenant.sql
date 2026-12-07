-- 002_tenant.sql: Multi-tenant scoping for cameras, recordings, snapshots, and alerts
ALTER TABLE cameras ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE recordings ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshots ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alerts ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_cameras_tenant_id ON cameras (tenant_id);
CREATE INDEX IF NOT EXISTS idx_recordings_tenant_id ON recordings (tenant_id);
CREATE INDEX IF NOT EXISTS idx_snapshots_tenant_id ON snapshots (tenant_id);
CREATE INDEX IF NOT EXISTS idx_alerts_tenant_id ON alerts (tenant_id);
