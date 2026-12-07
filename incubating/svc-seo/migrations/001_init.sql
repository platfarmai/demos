-- svc-seo initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)
-- Zero-PII & Zero-Secret invariant:
--   1. Raw email / phone are NEVER stored in any column; only SHA-256 hex hashes are persisted.
--   2. Third-party API keys & Service Account JSON are stored encrypted in svc-config (with AES-256-GCM fallback in seo_secret_vault).
--   3. Site ingest_token (pfseo_<32hex>) stores ONLY SHA-256 hash + 10-char prefix.

CREATE TABLE IF NOT EXISTS seo_sites (
    id                      BIGSERIAL PRIMARY KEY,
    tenant_id               INTEGER NOT NULL,
    site_key                TEXT NOT NULL,
    name                    TEXT NOT NULL,
    enabled                 BOOLEAN NOT NULL DEFAULT TRUE,
    mode                    TEXT NOT NULL DEFAULT 'hub',
    origins_json            JSONB NOT NULL DEFAULT '[]',
    primary_origin          TEXT NOT NULL DEFAULT '',

    ingest_token_hash       TEXT NOT NULL DEFAULT '',
    ingest_token_prefix     TEXT NOT NULL DEFAULT '',

    relay_hub_url           TEXT NOT NULL DEFAULT '',
    relay_ingest_token_set  BOOLEAN NOT NULL DEFAULT FALSE,

    indexnow_enabled        BOOLEAN NOT NULL DEFAULT FALSE,
    indexnow_key            TEXT NOT NULL DEFAULT '',
    indexnow_key_location   TEXT NOT NULL DEFAULT '',

    google_indexing_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    google_sa_set           BOOLEAN NOT NULL DEFAULT FALSE,

    fb_scrape_enabled       BOOLEAN NOT NULL DEFAULT FALSE,

    ga4_enabled             BOOLEAN NOT NULL DEFAULT FALSE,
    ga4_measurement_id      TEXT NOT NULL DEFAULT '',
    ga4_api_secret_set      BOOLEAN NOT NULL DEFAULT FALSE,

    google_ads_enabled      BOOLEAN NOT NULL DEFAULT FALSE,
    google_ads_account      TEXT NOT NULL DEFAULT '',
    google_conversion_action TEXT NOT NULL DEFAULT '',

    bing_capi_enabled       BOOLEAN NOT NULL DEFAULT FALSE,
    bing_uet_tag_id         TEXT NOT NULL DEFAULT '',
    bing_endpoint           TEXT NOT NULL DEFAULT '',
    bing_api_key_set        BOOLEAN NOT NULL DEFAULT FALSE,

    fb_capi_enabled         BOOLEAN NOT NULL DEFAULT FALSE,
    fb_pixel_id             TEXT NOT NULL DEFAULT '',
    fb_test_event_code      TEXT NOT NULL DEFAULT '',
    fb_access_token_set     BOOLEAN NOT NULL DEFAULT FALSE,

    ads_mirror_enabled      BOOLEAN NOT NULL DEFAULT FALSE,
    ads_mirror_mode         TEXT NOT NULL DEFAULT 'internal',
    ads_mirror_url          TEXT NOT NULL DEFAULT '',
    ads_purchase_token_set  BOOLEAN NOT NULL DEFAULT FALSE,

    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_key)
);

CREATE INDEX IF NOT EXISTS idx_seo_sites_tenant_enabled
    ON seo_sites (tenant_id, enabled);

CREATE INDEX IF NOT EXISTS idx_seo_sites_indexnow_key
    ON seo_sites (indexnow_key);

CREATE INDEX IF NOT EXISTS idx_seo_sites_token_hash
    ON seo_sites (ingest_token_hash);

CREATE TABLE IF NOT EXISTS seo_deliveries (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    site_id         BIGINT NOT NULL REFERENCES seo_sites(id) ON DELETE CASCADE,
    site_key        TEXT NOT NULL,
    kind            TEXT NOT NULL,
    channel         TEXT NOT NULL,
    dedup_key       TEXT NOT NULL,
    event_name      TEXT NOT NULL DEFAULT '',
    target_url      TEXT NOT NULL DEFAULT '',
    order_no        TEXT NOT NULL DEFAULT '',
    payload_json    JSONB NOT NULL DEFAULT '{}',
    status          TEXT NOT NULL DEFAULT 'queued',
    attempts        INTEGER NOT NULL DEFAULT 0,
    max_attempts    INTEGER NOT NULL DEFAULT 6,
    http_status     INTEGER NOT NULL DEFAULT 0,
    external_id     TEXT NOT NULL DEFAULT '',
    note            TEXT NOT NULL DEFAULT '',
    next_run_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    delivered_at    TIMESTAMPTZ NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_id, channel, dedup_key)
);

CREATE INDEX IF NOT EXISTS idx_seo_deliveries_tenant_filter
    ON seo_deliveries (tenant_id, site_key, kind, channel, status, id);

CREATE INDEX IF NOT EXISTS idx_seo_deliveries_due
    ON seo_deliveries (status, next_run_at);

CREATE TABLE IF NOT EXISTS seo_secret_vault (
    vault_key   TEXT PRIMARY KEY,
    ciphertext  TEXT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
