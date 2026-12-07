-- svc-lottery initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)
-- Zero-Duplicate-Wallet invariant:
--   All coin balances live in PlatFarm foundation svc-billing (BillingTopup / BillingCharge).
--   svc-lottery tracks only lottery campaigns, weighted prize pools, bonus draw tickets, daily draw counters, and draw audit records.

CREATE TABLE IF NOT EXISTS lottery_campaigns (
    id                      BIGSERIAL PRIMARY KEY,
    tenant_id               INTEGER NOT NULL,
    code                    TEXT NOT NULL,
    title                   TEXT NOT NULL,
    description             TEXT NOT NULL DEFAULT '',
    enabled                 BOOLEAN NOT NULL DEFAULT TRUE,
    daily_free_draws        INTEGER NOT NULL DEFAULT 1,
    cost_coins_per_draw     BIGINT NOT NULL DEFAULT 0,
    max_paid_draws_per_day  INTEGER NOT NULL DEFAULT 10,
    timezone                TEXT NOT NULL DEFAULT 'UTC',
    hide_probabilities      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, code)
);

CREATE INDEX IF NOT EXISTS idx_lottery_campaigns_tenant_enabled
    ON lottery_campaigns (tenant_id, enabled, id);

CREATE TABLE IF NOT EXISTS lottery_prizes (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    campaign_id     BIGINT NOT NULL REFERENCES lottery_campaigns(id) ON DELETE CASCADE,
    code            TEXT NOT NULL,
    name            TEXT NOT NULL,
    prize_type      TEXT NOT NULL,
    weight          INTEGER NOT NULL DEFAULT 1,
    total_stock     INTEGER NOT NULL DEFAULT -1,
    remaining_stock INTEGER NOT NULL DEFAULT -1,
    coins_amount    BIGINT NOT NULL DEFAULT 0,
    extra_draws     INTEGER NOT NULL DEFAULT 0,
    reward_value    TEXT NOT NULL DEFAULT '',
    sort_order      INTEGER NOT NULL DEFAULT 0,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, campaign_id, code)
);

CREATE INDEX IF NOT EXISTS idx_lottery_prizes_campaign
    ON lottery_prizes (tenant_id, campaign_id, enabled, sort_order, id);

CREATE TABLE IF NOT EXISTS lottery_ticket_balances (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    campaign_code   TEXT NOT NULL,
    user_id         TEXT NOT NULL,
    bonus_tickets   INTEGER NOT NULL DEFAULT 0,
    total_granted   INTEGER NOT NULL DEFAULT 0,
    total_used      INTEGER NOT NULL DEFAULT 0,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, campaign_code, user_id)
);

CREATE INDEX IF NOT EXISTS idx_lottery_ticket_balances_lookup
    ON lottery_ticket_balances (tenant_id, campaign_code, user_id);

CREATE TABLE IF NOT EXISTS lottery_ticket_grants (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    campaign_code   TEXT NOT NULL,
    user_id         TEXT NOT NULL,
    delta           INTEGER NOT NULL,
    source          TEXT NOT NULL,
    source_ref      TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_lottery_ticket_grants_user
    ON lottery_ticket_grants (tenant_id, campaign_code, user_id, id);

CREATE TABLE IF NOT EXISTS lottery_daily_usages (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    campaign_code   TEXT NOT NULL,
    user_id         TEXT NOT NULL,
    day_key         TEXT NOT NULL,
    free_used       INTEGER NOT NULL DEFAULT 0,
    paid_used       INTEGER NOT NULL DEFAULT 0,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, campaign_code, user_id, day_key)
);

CREATE INDEX IF NOT EXISTS idx_lottery_daily_usages_lookup
    ON lottery_daily_usages (tenant_id, campaign_code, user_id, day_key);

CREATE TABLE IF NOT EXISTS lottery_draws (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL,
    draw_no             TEXT NOT NULL,
    campaign_code       TEXT NOT NULL,
    user_id             TEXT NOT NULL,
    username_masked     TEXT NOT NULL DEFAULT '',
    cost_source         TEXT NOT NULL,
    coins_spent         BIGINT NOT NULL DEFAULT 0,
    prize_id            BIGINT NOT NULL,
    prize_code          TEXT NOT NULL,
    prize_name          TEXT NOT NULL,
    prize_type          TEXT NOT NULL,
    coins_won           BIGINT NOT NULL DEFAULT 0,
    extra_draws_won     INTEGER NOT NULL DEFAULT 0,
    claim_code          TEXT NOT NULL DEFAULT '',
    fulfillment_status  TEXT NOT NULL DEFAULT 'none',
    billing_synced      BOOLEAN NOT NULL DEFAULT FALSE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, draw_no)
);

CREATE INDEX IF NOT EXISTS idx_lottery_draws_tenant_campaign
    ON lottery_draws (tenant_id, campaign_code, id);

CREATE INDEX IF NOT EXISTS idx_lottery_draws_tenant_user
    ON lottery_draws (tenant_id, user_id, id);

CREATE INDEX IF NOT EXISTS idx_lottery_draws_public_winners
    ON lottery_draws (tenant_id, campaign_code, prize_type, id);
