-- 002_feeds.sql: v0.2.0 incremental feeds — source tags/lang/keywords/schedule, item keyword matches & language,
-- plus indexes for cross-source content-hash dedupe and the built-in multi-replica scheduler.
-- Append-only (never edit 001). Lists are stored as JSON text, consistent with extract_rules_json / images_json.
-- Compatible with PostgreSQL and pure-Go SQLite (:memory: unit tests) via pform.MigrateSQL.

ALTER TABLE scout_sources ADD COLUMN tags_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE scout_sources ADD COLUMN keywords_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE scout_sources ADD COLUMN lang TEXT NOT NULL DEFAULT '';
ALTER TABLE scout_sources ADD COLUMN interval_minutes INT NOT NULL DEFAULT 0;
ALTER TABLE scout_sources ADD COLUMN next_run_at TIMESTAMPTZ;

ALTER TABLE scout_items ADD COLUMN matched_keywords_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE scout_items ADD COLUMN lang TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_scout_items_tenant_content_hash
    ON scout_items (tenant_id, content_hash);

CREATE INDEX IF NOT EXISTS idx_scout_sources_schedule_due
    ON scout_sources (interval_minutes, next_run_at);
