-- 002_tenant_scoped_profiles.sql: 租户级复合主键隔离 (tenant_id, code) 并清除历史明文 user_token

CREATE TABLE IF NOT EXISTS io_profiles_v2 (
    tenant_id          INT NOT NULL DEFAULT 0,
    code               TEXT NOT NULL,
    name               TEXT NOT NULL,
    columns_json       TEXT NOT NULL DEFAULT '[]',
    import_webhook     TEXT NOT NULL DEFAULT '',
    export_source_path TEXT NOT NULL DEFAULT '',
    batch_size         INT NOT NULL DEFAULT 100,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, code)
);

INSERT INTO io_profiles_v2 (tenant_id, code, name, columns_json, import_webhook, export_source_path, batch_size, updated_at)
SELECT tenant_id, code, name, columns_json, import_webhook, export_source_path, batch_size, updated_at
FROM io_profiles;

DROP TABLE io_profiles;
ALTER TABLE io_profiles_v2 RENAME TO io_profiles;

UPDATE io_tasks SET user_token = '' WHERE user_token <> '';
