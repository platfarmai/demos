-- svc-seo customer step-by-step session timeline & active dwell duration table
-- Zero-PII invariant: stores only opaque session_id / visitor_id, sanitized non-PII props,
-- click source, UTM attribution, path transitions, active dwell_ms, and scroll_pct.

CREATE TABLE IF NOT EXISTS seo_session_steps (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      INTEGER NOT NULL,
    site_key       TEXT NOT NULL,
    event_id       TEXT NOT NULL DEFAULT '',
    session_id     TEXT NOT NULL,
    visitor_id     TEXT NOT NULL DEFAULT '',
    step_seq       BIGINT NOT NULL DEFAULT 0,
    event          TEXT NOT NULL,
    path           TEXT NOT NULL DEFAULT '/',
    from_path      TEXT NOT NULL DEFAULT '',
    dwell_ms       BIGINT NOT NULL DEFAULT 0,
    scroll_pct     BIGINT NOT NULL DEFAULT 0,
    click_src      TEXT NOT NULL DEFAULT '',
    click_id       TEXT NOT NULL DEFAULT '',
    utm_source     TEXT NOT NULL DEFAULT '',
    utm_medium     TEXT NOT NULL DEFAULT '',
    utm_campaign   TEXT NOT NULL DEFAULT '',
    order_no       TEXT NOT NULL DEFAULT '',
    value          DOUBLE PRECISION NOT NULL DEFAULT 0,
    currency       TEXT NOT NULL DEFAULT 'USD',
    props_json     JSONB NOT NULL DEFAULT '{}',
    occurred_ms    BIGINT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_seo_session_steps_event_dedup
    ON seo_session_steps (tenant_id, site_key, event_id)
    WHERE event_id <> '';

CREATE INDEX IF NOT EXISTS idx_seo_session_steps_tenant_session
    ON seo_session_steps (tenant_id, site_key, session_id, step_seq, occurred_ms);

CREATE INDEX IF NOT EXISTS idx_seo_session_steps_tenant_recent
    ON seo_session_steps (tenant_id, site_key, occurred_ms);
