-- svc-affiliate initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)
-- Privacy & Security invariants:
--   1. Zero raw IP / User-Agent PII persisted: affiliate_referrals stores ONLY salted SHA-256 hex digests (ip_hash, ua_hash).
--   2. Strict multi-tenant composite UNIQUE constraints across programs, promoters, referrals, and idempotent rewards.

CREATE TABLE IF NOT EXISTS affiliate_programs (
    id                       BIGSERIAL PRIMARY KEY,
    tenant_id                INTEGER NOT NULL,
    name                     TEXT NOT NULL DEFAULT '默认推广裂变计划',
    enabled                  BOOLEAN NOT NULL DEFAULT TRUE,
    signup_reward_coins      BIGINT NOT NULL DEFAULT 0,
    signup_reward_draws      INTEGER NOT NULL DEFAULT 0,
    first_order_bonus_coins  BIGINT NOT NULL DEFAULT 0,
    first_order_bonus_draws  INTEGER NOT NULL DEFAULT 0,
    order_commission_bps     INTEGER NOT NULL DEFAULT 500,
    coins_per_currency_unit  BIGINT NOT NULL DEFAULT 100,
    min_order_micros         BIGINT NOT NULL DEFAULT 0,
    cooldown_hours           INTEGER NOT NULL DEFAULT 0,
    max_daily_signups_per_ip INTEGER NOT NULL DEFAULT 3,
    lottery_campaign_code    TEXT NOT NULL DEFAULT '',
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id)
);

CREATE TABLE IF NOT EXISTS affiliate_promoters (
    id                 BIGSERIAL PRIMARY KEY,
    tenant_id          INTEGER NOT NULL,
    user_id            INTEGER NOT NULL,
    ref_code           TEXT NOT NULL,
    custom_slug        TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'active',
    clicks_count       BIGINT NOT NULL DEFAULT 0,
    referrals_count    BIGINT NOT NULL DEFAULT 0,
    orders_count       BIGINT NOT NULL DEFAULT 0,
    total_coins_earned BIGINT NOT NULL DEFAULT 0,
    total_draws_earned INTEGER NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, user_id),
    UNIQUE (tenant_id, ref_code)
);

CREATE INDEX IF NOT EXISTS idx_affiliate_promoters_tenant_slug
    ON affiliate_promoters (tenant_id, custom_slug);

CREATE INDEX IF NOT EXISTS idx_affiliate_promoters_leaderboard
    ON affiliate_promoters (tenant_id, total_coins_earned, referrals_count);

CREATE TABLE IF NOT EXISTS affiliate_referrals (
    id                    BIGSERIAL PRIMARY KEY,
    tenant_id             INTEGER NOT NULL,
    invitee_user_id       INTEGER NOT NULL,
    promoter_user_id      INTEGER NOT NULL,
    ref_code              TEXT NOT NULL,
    ip_hash               TEXT NOT NULL DEFAULT '',
    ua_hash               TEXT NOT NULL DEFAULT '',
    fraud_flagged         BOOLEAN NOT NULL DEFAULT FALSE,
    fraud_reason          TEXT NOT NULL DEFAULT '',
    first_order_completed BOOLEAN NOT NULL DEFAULT FALSE,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, invitee_user_id)
);

CREATE INDEX IF NOT EXISTS idx_affiliate_referrals_promoter
    ON affiliate_referrals (tenant_id, promoter_user_id, id);

CREATE INDEX IF NOT EXISTS idx_affiliate_referrals_ip_window
    ON affiliate_referrals (tenant_id, ip_hash, created_at);

CREATE TABLE IF NOT EXISTS affiliate_rewards (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL,
    reward_no           TEXT NOT NULL,
    idempotency_key     TEXT NOT NULL,
    promoter_user_id    INTEGER NOT NULL,
    invitee_user_id     INTEGER NOT NULL,
    trigger_type        TEXT NOT NULL,
    order_no            TEXT NOT NULL DEFAULT '',
    order_amount_micros BIGINT NOT NULL DEFAULT 0,
    currency            TEXT NOT NULL DEFAULT 'USD',
    reward_coins        BIGINT NOT NULL DEFAULT 0,
    reward_draws        INTEGER NOT NULL DEFAULT 0,
    status              TEXT NOT NULL DEFAULT 'pending',
    available_at        BIGINT NOT NULL DEFAULT 0,
    settled_at          BIGINT NOT NULL DEFAULT 0,
    billing_synced      BOOLEAN NOT NULL DEFAULT FALSE,
    lottery_synced      BOOLEAN NOT NULL DEFAULT FALSE,
    note                TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, reward_no),
    UNIQUE (tenant_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_affiliate_rewards_tenant_filter
    ON affiliate_rewards (tenant_id, status, trigger_type, promoter_user_id, id);

CREATE INDEX IF NOT EXISTS idx_affiliate_rewards_due
    ON affiliate_rewards (status, available_at);

CREATE INDEX IF NOT EXISTS idx_affiliate_rewards_order_no
    ON affiliate_rewards (tenant_id, order_no);
