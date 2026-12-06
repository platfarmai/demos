-- 001_init.sql: SaaS 套餐阶梯、租户订阅权益、订阅收单与卡密核销表结构（兼容 PostgreSQL 与 SQLite :memory:）

CREATE TABLE IF NOT EXISTS sub_plans (
    code          TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    interval      TEXT NOT NULL DEFAULT 'month',
    price_cents   BIGINT NOT NULL DEFAULT 0,
    currency      TEXT NOT NULL DEFAULT 'CNY',
    grant_credits BIGINT NOT NULL DEFAULT 0,
    seat_limit    INT NOT NULL DEFAULT 1,
    features_json TEXT NOT NULL DEFAULT '{}',
    enabled       BOOLEAN NOT NULL DEFAULT TRUE,
    sort_order    INT NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS sub_subscriptions (
    tenant_id            INT PRIMARY KEY,
    plan_code            TEXT NOT NULL,
    status               TEXT NOT NULL DEFAULT 'active',
    seat_limit           INT NOT NULL DEFAULT 1,
    current_period_start TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    current_period_end   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS sub_orders (
    order_no      TEXT PRIMARY KEY,
    tenant_id     INT NOT NULL,
    user_id       INT NOT NULL DEFAULT 0,
    plan_code     TEXT NOT NULL,
    channel       TEXT NOT NULL DEFAULT 'sandbox',
    amount_cents  BIGINT NOT NULL DEFAULT 0,
    grant_credits BIGINT NOT NULL DEFAULT 0,
    duration_days INT NOT NULL DEFAULT 30,
    pay_order_no  TEXT NOT NULL DEFAULT '',
    pay_url       TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    paid_at       TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sub_orders_tenant ON sub_orders (tenant_id);
CREATE INDEX IF NOT EXISTS idx_sub_orders_status ON sub_orders (status);

CREATE TABLE IF NOT EXISTS sub_redeem_codes (
    code          TEXT PRIMARY KEY,
    batch_name    TEXT NOT NULL DEFAULT '',
    plan_code     TEXT NOT NULL DEFAULT '',
    duration_days INT NOT NULL DEFAULT 0,
    grant_credits BIGINT NOT NULL DEFAULT 0,
    max_uses      INT NOT NULL DEFAULT 1,
    used_count    INT NOT NULL DEFAULT 0,
    enabled       BOOLEAN NOT NULL DEFAULT TRUE,
    expires_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sub_redeem_codes_batch ON sub_redeem_codes (batch_name);

CREATE TABLE IF NOT EXISTS sub_redemptions (
    id              BIGSERIAL PRIMARY KEY,
    code            TEXT NOT NULL,
    tenant_id       INT NOT NULL,
    user_id         INT NOT NULL DEFAULT 0,
    plan_code       TEXT NOT NULL DEFAULT '',
    granted_credits BIGINT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(code, tenant_id)
);

CREATE INDEX IF NOT EXISTS idx_sub_redemptions_tenant ON sub_redemptions (tenant_id);
