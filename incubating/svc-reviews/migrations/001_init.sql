-- svc-reviews initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)
-- Security & Privacy Invariants:
--   1. Zero-PII: Raw customer emails are NEVER stored in review_invitations or review_items; only SHA-256 hex (email_hash) is persisted.
--   2. Zero-Secret: Trustpilot API keys/secrets/tokens & webhook secrets are stored encrypted in svc-config (with AES-256-GCM fallback in review_secret_vault).
--   3. Idempotent Rewards: UNIQUE (tenant_id, site_key, external_review_id) + coin_rewarded/draw_rewarded guard against duplicate webhook or sync payouts.

CREATE TABLE IF NOT EXISTS review_units (
    id                      BIGSERIAL PRIMARY KEY,
    tenant_id               INTEGER NOT NULL,
    site_key                TEXT NOT NULL,
    name                    TEXT NOT NULL,
    domain                  TEXT NOT NULL,
    origins_json            JSONB NOT NULL DEFAULT '[]',
    enabled                 BOOLEAN NOT NULL DEFAULT TRUE,
    business_unit_id        TEXT NOT NULL DEFAULT '',
    default_locale          TEXT NOT NULL DEFAULT 'en',

    tp_api_key_set          BOOLEAN NOT NULL DEFAULT FALSE,
    tp_api_secret_set       BOOLEAN NOT NULL DEFAULT FALSE,
    tp_access_token_set     BOOLEAN NOT NULL DEFAULT FALSE,
    webhook_secret_hash     TEXT NOT NULL DEFAULT '',
    webhook_secret_prefix   TEXT NOT NULL DEFAULT '',

    auto_email_enabled      BOOLEAN NOT NULL DEFAULT TRUE,
    email_subject_tpl       TEXT NOT NULL DEFAULT '',
    redirect_url            TEXT NOT NULL DEFAULT '',

    reward_enabled          BOOLEAN NOT NULL DEFAULT FALSE,
    reward_min_stars        INTEGER NOT NULL DEFAULT 1,
    reward_coins            BIGINT NOT NULL DEFAULT 0,
    reward_draws            INTEGER NOT NULL DEFAULT 0,
    lottery_campaign_code   TEXT NOT NULL DEFAULT '',

    trust_score             DOUBLE PRECISION NOT NULL DEFAULT 0,
    stars                   INTEGER NOT NULL DEFAULT 0,
    total_reviews           BIGINT NOT NULL DEFAULT 0,
    dist_1                  BIGINT NOT NULL DEFAULT 0,
    dist_2                  BIGINT NOT NULL DEFAULT 0,
    dist_3                  BIGINT NOT NULL DEFAULT 0,
    dist_4                  BIGINT NOT NULL DEFAULT 0,
    dist_5                  BIGINT NOT NULL DEFAULT 0,
    last_synced_at          TIMESTAMPTZ NULL,
    last_sync_note          TEXT NOT NULL DEFAULT '',

    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_key)
);

CREATE INDEX IF NOT EXISTS idx_review_units_site_enabled
    ON review_units (site_key, enabled);

CREATE INDEX IF NOT EXISTS idx_review_units_tenant
    ON review_units (tenant_id, enabled);

CREATE TABLE IF NOT EXISTS review_invitations (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL,
    unit_id             BIGINT NOT NULL REFERENCES review_units(id) ON DELETE CASCADE,
    site_key            TEXT NOT NULL,
    order_no            TEXT NOT NULL,
    buyer_user_id       INTEGER NOT NULL DEFAULT 0,
    email_hash          TEXT NOT NULL DEFAULT '',
    customer_display    TEXT NOT NULL DEFAULT '',
    locale              TEXT NOT NULL DEFAULT 'en',
    invitation_url      TEXT NOT NULL DEFAULT '',
    link_source         TEXT NOT NULL DEFAULT 'evaluate_url',
    notify_status       TEXT NOT NULL DEFAULT 'skipped',
    notify_note         TEXT NOT NULL DEFAULT '',
    review_matched      BOOLEAN NOT NULL DEFAULT FALSE,
    matched_review_id   TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_key, order_no)
);

CREATE INDEX IF NOT EXISTS idx_review_invitations_buyer
    ON review_invitations (tenant_id, site_key, buyer_user_id);

CREATE INDEX IF NOT EXISTS idx_review_invitations_email_hash
    ON review_invitations (tenant_id, site_key, email_hash);

CREATE TABLE IF NOT EXISTS review_items (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL,
    unit_id             BIGINT NOT NULL REFERENCES review_units(id) ON DELETE CASCADE,
    site_key            TEXT NOT NULL,
    external_review_id  TEXT NOT NULL,
    stars               INTEGER NOT NULL,
    title               TEXT NOT NULL DEFAULT '',
    content             TEXT NOT NULL DEFAULT '',
    author_name         TEXT NOT NULL DEFAULT '',
    locale              TEXT NOT NULL DEFAULT 'en',
    reference_id        TEXT NOT NULL DEFAULT '',
    is_verified         BOOLEAN NOT NULL DEFAULT FALSE,
    curated             BOOLEAN NOT NULL DEFAULT FALSE,
    visible             BOOLEAN NOT NULL DEFAULT TRUE,
    source              TEXT NOT NULL DEFAULT 'sync',
    reviewed_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    buyer_user_id       INTEGER NOT NULL DEFAULT 0,
    reward_status       TEXT NOT NULL DEFAULT 'none',
    rewarded_coins      BIGINT NOT NULL DEFAULT 0,
    rewarded_draws      INTEGER NOT NULL DEFAULT 0,
    coin_rewarded       BOOLEAN NOT NULL DEFAULT FALSE,
    draw_rewarded       BOOLEAN NOT NULL DEFAULT FALSE,
    reward_note         TEXT NOT NULL DEFAULT '',
    rewarded_at         TIMESTAMPTZ NULL,

    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, site_key, external_review_id)
);

CREATE INDEX IF NOT EXISTS idx_review_items_widget
    ON review_items (tenant_id, site_key, visible, curated, reviewed_at);

CREATE INDEX IF NOT EXISTS idx_review_items_reference
    ON review_items (tenant_id, site_key, reference_id);

CREATE TABLE IF NOT EXISTS review_secret_vault (
    vault_key   TEXT PRIMARY KEY,
    ciphertext  TEXT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
