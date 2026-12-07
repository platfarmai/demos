-- svc-domains initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)

CREATE TABLE IF NOT EXISTS domain_sites (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      INTEGER NOT NULL,
    site_key       TEXT NOT NULL,
    name           TEXT NOT NULL,
    tagline        TEXT NOT NULL DEFAULT '',
    theme_preset   TEXT NOT NULL DEFAULT 'default',
    brand_color    TEXT NOT NULL DEFAULT '',
    on_brand_color TEXT NOT NULL DEFAULT '',
    locale         TEXT NOT NULL DEFAULT 'en',
    currency       TEXT NOT NULL DEFAULT 'USD',
    seo_json       JSONB NOT NULL DEFAULT '{}',
    meta_json      JSONB NOT NULL DEFAULT '{}',
    status         TEXT NOT NULL DEFAULT 'active',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_key)
);

CREATE INDEX IF NOT EXISTS idx_domain_sites_tenant_status
    ON domain_sites (tenant_id, status);

CREATE TABLE IF NOT EXISTS custom_domains (
    id                   BIGSERIAL PRIMARY KEY,
    tenant_id            INTEGER NOT NULL,
    site_id              BIGINT NOT NULL REFERENCES domain_sites(id) ON DELETE CASCADE,
    host                 TEXT NOT NULL UNIQUE,
    is_primary           BOOLEAN NOT NULL DEFAULT FALSE,
    tls_status           TEXT NOT NULL DEFAULT 'pending',
    cf_hostname_id       TEXT NOT NULL DEFAULT '',
    verification_records JSONB NOT NULL DEFAULT '[]',
    verified_at          TIMESTAMPTZ NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_custom_domains_tenant_site
    ON custom_domains (tenant_id, site_id);

CREATE INDEX IF NOT EXISTS idx_custom_domains_cf_poll
    ON custom_domains (tls_status, cf_hostname_id);
