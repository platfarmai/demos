-- 001_init.sql: 异步导入导出模板、两阶段租约任务队列与开箱即用暂存记录表（100% 兼容 PostgreSQL 与 SQLite :memory:）

CREATE TABLE IF NOT EXISTS io_profiles (
    code               TEXT PRIMARY KEY,
    tenant_id          INT NOT NULL DEFAULT 0,
    name               TEXT NOT NULL,
    columns_json       TEXT NOT NULL DEFAULT '[]',
    import_webhook     TEXT NOT NULL DEFAULT '',
    export_source_path TEXT NOT NULL DEFAULT '',
    batch_size         INT NOT NULL DEFAULT 100,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS io_tasks (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INT NOT NULL DEFAULT 0,
    user_id             INT NOT NULL DEFAULT 0,
    actor               TEXT NOT NULL DEFAULT '',
    user_token          TEXT NOT NULL DEFAULT '',
    direction           TEXT NOT NULL,
    profile_code        TEXT NOT NULL DEFAULT '',
    format              TEXT NOT NULL DEFAULT 'xlsx',
    status              TEXT NOT NULL DEFAULT 'pending',
    source_file_id      BIGINT NOT NULL DEFAULT 0,
    source_path         TEXT NOT NULL DEFAULT '',
    target_webhook      TEXT NOT NULL DEFAULT '',
    inline_payload_json TEXT NOT NULL DEFAULT '',
    result_file_id      BIGINT NOT NULL DEFAULT 0,
    result_filename     TEXT NOT NULL DEFAULT '',
    error_file_id       BIGINT NOT NULL DEFAULT 0,
    fallback_blob_b64   TEXT NOT NULL DEFAULT '',
    fallback_err_b64    TEXT NOT NULL DEFAULT '',
    total_rows          INT NOT NULL DEFAULT 0,
    processed_rows      INT NOT NULL DEFAULT 0,
    success_rows        INT NOT NULL DEFAULT 0,
    failed_rows         INT NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',
    lease_until         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at         TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_io_tasks_tenant_id ON io_tasks (tenant_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_io_tasks_status_lease ON io_tasks (status, lease_until);

CREATE TABLE IF NOT EXISTS io_staged_records (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    INT NOT NULL DEFAULT 0,
    task_id      BIGINT NOT NULL,
    profile_code TEXT NOT NULL DEFAULT '',
    row_num      INT NOT NULL,
    data_json    TEXT NOT NULL DEFAULT '{}',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_io_staged_tenant_profile ON io_staged_records (tenant_id, profile_code, id DESC);
