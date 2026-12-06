-- 001_init.sql: svc-scout multi-tenant sources, deduplicated intelligence items, and polite host quotas
-- Compatible with PostgreSQL and pure-Go SQLite (:memory: unit tests) via pform.MigrateSQL.

CREATE TABLE IF NOT EXISTS scout_sources (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INT NOT NULL DEFAULT 0,
    name                TEXT NOT NULL,
    kind                TEXT NOT NULL DEFAULT 'rss',
    entry_url           TEXT NOT NULL,
    render_mode         TEXT NOT NULL DEFAULT 'auto',
    article_path_regex  TEXT NOT NULL DEFAULT '',
    wait_selector       TEXT NOT NULL DEFAULT '',
    capture_api_pattern TEXT NOT NULL DEFAULT '',
    extract_rules_json  TEXT NOT NULL DEFAULT '[]',
    respect_robots      BOOLEAN NOT NULL DEFAULT TRUE,
    daily_limit         INT NOT NULL DEFAULT 50,
    max_items_per_run   INT NOT NULL DEFAULT 10,
    rag_collection_id   BIGINT NOT NULL DEFAULT 0,
    archive_images      BOOLEAN NOT NULL DEFAULT FALSE,
    etag                TEXT NOT NULL DEFAULT '',
    last_modified       TEXT NOT NULL DEFAULT '',
    enabled             BOOLEAN NOT NULL DEFAULT TRUE,
    last_status         TEXT NOT NULL DEFAULT 'idle',
    last_error          TEXT NOT NULL DEFAULT '',
    last_run_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_scout_sources_tenant_id_desc
    ON scout_sources (tenant_id, id DESC);

CREATE TABLE IF NOT EXISTS scout_items (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      INT NOT NULL DEFAULT 0,
    source_id      BIGINT NOT NULL DEFAULT 0,
    source_name    TEXT NOT NULL DEFAULT '',
    canonical_url  TEXT NOT NULL,
    title          TEXT NOT NULL,
    author         TEXT NOT NULL DEFAULT '',
    summary        TEXT NOT NULL DEFAULT '',
    markdown       TEXT NOT NULL DEFAULT '',
    extracted_json TEXT NOT NULL DEFAULT '{}',
    images_json    TEXT NOT NULL DEFAULT '[]',
    content_hash   TEXT NOT NULL DEFAULT '',
    rag_synced     BOOLEAN NOT NULL DEFAULT FALSE,
    published_at   TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, canonical_url)
);

CREATE INDEX IF NOT EXISTS idx_scout_items_tenant_id_desc
    ON scout_items (tenant_id, id DESC);

CREATE TABLE IF NOT EXISTS scout_quotas (
    quota_key  TEXT PRIMARY KEY,
    req_count  INT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
