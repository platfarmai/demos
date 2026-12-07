-- svc-bounty initial schema (PostgreSQL + SQLite compatible via pform.MigrateSQL)
-- Hard Anti-Fraud & Idempotent Payout Invariants:
--   1. UNIQUE (tenant_id, code) on bounty_campaigns
--   2. UNIQUE (tenant_id, campaign_code, user_id) & UNIQUE (tenant_id, claim_tag) on bounty_claims
--   3. UNIQUE (tenant_id, sub_no) & UNIQUE (tenant_id, canonical_video_key) on bounty_submissions (blocks cross-user or shortlink duplicate video submissions)
--   4. UNIQUE (tenant_id, submission_id, tier_id) on bounty_tier_payouts (guarantees no milestone tier is EVER disbursed twice for the same video)

CREATE TABLE IF NOT EXISTS bounty_campaigns (
    id                      BIGSERIAL PRIMARY KEY,
    tenant_id               INTEGER NOT NULL,
    code                    TEXT NOT NULL,
    title                   TEXT NOT NULL,
    description             TEXT NOT NULL DEFAULT '',
    enabled                 BOOLEAN NOT NULL DEFAULT TRUE,
    allowed_platforms       TEXT NOT NULL DEFAULT 'youtube,tiktok,x,facebook,instagram',
    required_keyword        TEXT NOT NULL DEFAULT '',
    require_claim_tag       BOOLEAN NOT NULL DEFAULT TRUE,
    auto_payout_verified    BOOLEAN NOT NULL DEFAULT FALSE,
    lottery_campaign_code   TEXT NOT NULL DEFAULT '',
    tiers_json              JSONB NOT NULL DEFAULT '[]',
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, code)
);

CREATE INDEX IF NOT EXISTS idx_bounty_campaigns_tenant_enabled
    ON bounty_campaigns (tenant_id, enabled, id);

CREATE TABLE IF NOT EXISTS bounty_claims (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    campaign_code   TEXT NOT NULL,
    user_id         INTEGER NOT NULL,
    username        TEXT NOT NULL DEFAULT '',
    claim_tag       TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, campaign_code, user_id),
    UNIQUE (tenant_id, claim_tag)
);

CREATE INDEX IF NOT EXISTS idx_bounty_claims_tenant_user
    ON bounty_claims (tenant_id, user_id, id);

CREATE TABLE IF NOT EXISTS bounty_submissions (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INTEGER NOT NULL,
    sub_no              TEXT NOT NULL,
    campaign_code       TEXT NOT NULL,
    user_id             INTEGER NOT NULL,
    username            TEXT NOT NULL DEFAULT '',
    claim_tag           TEXT NOT NULL DEFAULT '',
    platform            TEXT NOT NULL,
    video_url           TEXT NOT NULL,
    canonical_video_key TEXT NOT NULL,
    proof_file_id       TEXT NOT NULL DEFAULT '',
    video_title         TEXT NOT NULL DEFAULT '',
    video_description   TEXT NOT NULL DEFAULT '',
    author_handle       TEXT NOT NULL DEFAULT '',
    tag_verified        BOOLEAN NOT NULL DEFAULT FALSE,
    views_count         BIGINT NOT NULL DEFAULT 0,
    likes_count         BIGINT NOT NULL DEFAULT 0,
    shares_count        BIGINT NOT NULL DEFAULT 0,
    metrics_source      TEXT NOT NULL DEFAULT 'pending',
    inspect_note        TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'pending_review',
    reject_reason       TEXT NOT NULL DEFAULT '',
    total_coins_awarded BIGINT NOT NULL DEFAULT 0,
    total_draws_awarded INTEGER NOT NULL DEFAULT 0,
    last_checked_at     TIMESTAMPTZ NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, sub_no),
    UNIQUE (tenant_id, canonical_video_key)
);

CREATE INDEX IF NOT EXISTS idx_bounty_submissions_tenant_filter
    ON bounty_submissions (tenant_id, campaign_code, status, platform, id);

CREATE INDEX IF NOT EXISTS idx_bounty_submissions_tenant_user
    ON bounty_submissions (tenant_id, user_id, id);

CREATE INDEX IF NOT EXISTS idx_bounty_submissions_showcase
    ON bounty_submissions (tenant_id, status, likes_count, shares_count);

CREATE TABLE IF NOT EXISTS bounty_tier_payouts (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL,
    submission_id   BIGINT NOT NULL REFERENCES bounty_submissions(id) ON DELETE CASCADE,
    tier_id         TEXT NOT NULL,
    user_id         INTEGER NOT NULL,
    reward_coins    BIGINT NOT NULL DEFAULT 0,
    reward_draws    INTEGER NOT NULL DEFAULT 0,
    billing_synced  BOOLEAN NOT NULL DEFAULT FALSE,
    lottery_synced  BOOLEAN NOT NULL DEFAULT FALSE,
    sync_note       TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, submission_id, tier_id)
);

CREATE INDEX IF NOT EXISTS idx_bounty_tier_payouts_tenant_sub
    ON bounty_tier_payouts (tenant_id, submission_id, id);

CREATE INDEX IF NOT EXISTS idx_bounty_tier_payouts_tenant_user
    ON bounty_tier_payouts (tenant_id, user_id, id);
