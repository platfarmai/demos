-- 001_init.sql: 通用多租户商品目录、微元定价 SKU、阶梯折扣、原子库存预占、同步规则与 IO 任务表
-- 100% 兼容 PostgreSQL 与纯 Go SQLite :memory:（通过 pform.MigrateSQL 自动适配方言）

CREATE TABLE IF NOT EXISTS catalog_products (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    store_key        TEXT NOT NULL DEFAULT 'default',
    slug             TEXT NOT NULL,
    name             TEXT NOT NULL,
    kind             TEXT NOT NULL DEFAULT 'goods',
    unit_label       TEXT NOT NULL DEFAULT 'Unit',
    unit_short       TEXT NOT NULL DEFAULT 'u',
    currency         TEXT NOT NULL DEFAULT 'USD',
    min_amount       BIGINT NOT NULL DEFAULT 1,
    max_amount       BIGINT NOT NULL DEFAULT 10000,
    step_amount      BIGINT NOT NULL DEFAULT 1,
    image_file_id    BIGINT NOT NULL DEFAULT 0,
    image_url        TEXT NOT NULL DEFAULT '',
    source_channel   TEXT NOT NULL DEFAULT '',
    price_adjust_bps INT,
    tiers_locked     BOOLEAN NOT NULL DEFAULT FALSE,
    status           TEXT NOT NULL DEFAULT 'active',
    meta_json        JSONB NOT NULL DEFAULT '{}',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, store_key, slug)
);

CREATE INDEX IF NOT EXISTS idx_catalog_products_tenant_store ON catalog_products (tenant_id, store_key, status);

CREATE TABLE IF NOT EXISTS catalog_variants (
    id                 BIGSERIAL PRIMARY KEY,
    tenant_id          INT NOT NULL DEFAULT 1,
    product_id         BIGINT NOT NULL,
    sku_key            TEXT NOT NULL,
    name               TEXT NOT NULL,
    unit_price_micros  BIGINT NOT NULL,
    source_unit_micros BIGINT NOT NULL DEFAULT 0,
    price_adjust_bps   INT,
    price_locked       BOOLEAN NOT NULL DEFAULT FALSE,
    available          BIGINT NOT NULL DEFAULT 0,
    source_external_id TEXT NOT NULL DEFAULT '',
    source_version     BIGINT NOT NULL DEFAULT 0,
    source_hash        TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'active',
    sort_order         INT NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, product_id, sku_key)
);

CREATE INDEX IF NOT EXISTS idx_catalog_variants_product ON catalog_variants (tenant_id, product_id, sort_order, id);
CREATE INDEX IF NOT EXISTS idx_catalog_variants_source_ext ON catalog_variants (tenant_id, source_external_id);

CREATE TABLE IF NOT EXISTS catalog_price_tiers (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    INT NOT NULL DEFAULT 1,
    product_id   BIGINT NOT NULL,
    min_amount   BIGINT NOT NULL,
    discount_bps INT NOT NULL,
    UNIQUE (tenant_id, product_id, min_amount)
);

CREATE INDEX IF NOT EXISTS idx_catalog_tiers_product ON catalog_price_tiers (tenant_id, product_id, min_amount);

CREATE TABLE IF NOT EXISTS catalog_reservations (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    INT NOT NULL DEFAULT 1,
    quote_id     TEXT NOT NULL UNIQUE,
    product_id   BIGINT NOT NULL,
    variant_id   BIGINT NOT NULL,
    amount       BIGINT NOT NULL,
    total_cents  BIGINT NOT NULL,
    currency     TEXT NOT NULL DEFAULT 'USD',
    status       TEXT NOT NULL DEFAULT 'reserved',
    pay_order_no TEXT NOT NULL DEFAULT '',
    checkout_url TEXT NOT NULL DEFAULT '',
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_catalog_reservations_tenant ON catalog_reservations (tenant_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_catalog_reservations_status_exp ON catalog_reservations (status, expires_at);

CREATE TABLE IF NOT EXISTS catalog_sync_rules (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    store_key        TEXT NOT NULL DEFAULT 'default',
    source_channel   TEXT NOT NULL,
    price_adjust_bps INT NOT NULL DEFAULT 0,
    default_stock    BIGINT NOT NULL DEFAULT 0,
    enabled          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, store_key, source_channel)
);

CREATE INDEX IF NOT EXISTS idx_catalog_sync_rules_tenant ON catalog_sync_rules (tenant_id, store_key);

CREATE TABLE IF NOT EXISTS catalog_io_jobs (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    kind             TEXT NOT NULL,
    external_task_id BIGINT NOT NULL DEFAULT 0,
    file_id          BIGINT NOT NULL DEFAULT 0,
    status           TEXT NOT NULL DEFAULT 'pending',
    summary_json     JSONB NOT NULL DEFAULT '{}',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_catalog_io_jobs_tenant ON catalog_io_jobs (tenant_id, id DESC);
