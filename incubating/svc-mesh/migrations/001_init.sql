-- 001_init.sql: PlatFarm Agent Mesh (svc-mesh) core tables
-- 100% compatible with PostgreSQL and pure-Go SQLite (:memory:) via pform.MigrateSQL

CREATE TABLE IF NOT EXISTS mesh_agents (
    id              TEXT PRIMARY KEY,
    tenant_id       INT NOT NULL DEFAULT 0,
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    engine          TEXT NOT NULL DEFAULT 'llm',
    model           TEXT NOT NULL DEFAULT 'auto',
    endpoint_url    TEXT NOT NULL DEFAULT '',
    system_prompt   TEXT NOT NULL DEFAULT '',
    allowed_scopes  TEXT NOT NULL DEFAULT '*',
    skills_tags     TEXT NOT NULL DEFAULT '',
    max_hops        INT NOT NULL DEFAULT 5,
    max_credits     BIGINT NOT NULL DEFAULT 500,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_mesh_agents_tenant ON mesh_agents (tenant_id, enabled);

CREATE TABLE IF NOT EXISTS mesh_custom_tools (
    name                TEXT PRIMARY KEY,
    tenant_id           INT NOT NULL DEFAULT 0,
    service             TEXT NOT NULL DEFAULT 'custom',
    description         TEXT NOT NULL DEFAULT '',
    method              TEXT NOT NULL DEFAULT 'POST',
    path                TEXT NOT NULL,
    scope               TEXT NOT NULL DEFAULT '',
    approval_required   BOOLEAN NOT NULL DEFAULT FALSE,
    input_schema_json   TEXT NOT NULL DEFAULT '{}',
    enabled             BOOLEAN NOT NULL DEFAULT TRUE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_mesh_custom_tools_tenant ON mesh_custom_tools (tenant_id, enabled);

CREATE TABLE IF NOT EXISTS mesh_runs (
    run_id          TEXT PRIMARY KEY,
    tenant_id       INT NOT NULL DEFAULT 0,
    user_id         INT NOT NULL DEFAULT 0,
    actor           TEXT NOT NULL DEFAULT '',
    agent_id        TEXT NOT NULL,
    task_input      TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'running',
    output          TEXT NOT NULL DEFAULT '',
    hops_used       INT NOT NULL DEFAULT 0,
    max_hops        INT NOT NULL DEFAULT 5,
    credits_used    BIGINT NOT NULL DEFAULT 0,
    max_credits     BIGINT NOT NULL DEFAULT 500,
    trace_id        TEXT NOT NULL DEFAULT '',
    steps_json      TEXT NOT NULL DEFAULT '[]',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_mesh_runs_tenant_created ON mesh_runs (tenant_id, created_at);
CREATE INDEX IF NOT EXISTS idx_mesh_runs_status ON mesh_runs (status, created_at);

CREATE TABLE IF NOT EXISTS mesh_approvals (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INT NOT NULL DEFAULT 0,
    run_id          TEXT NOT NULL,
    agent_id        TEXT NOT NULL,
    tool_name       TEXT NOT NULL,
    method          TEXT NOT NULL,
    target_path     TEXT NOT NULL,
    arguments_json  TEXT NOT NULL DEFAULT '{}',
    requested_by    TEXT NOT NULL DEFAULT '',
    user_token      TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending',
    decided_by      TEXT NOT NULL DEFAULT '',
    decision_note   TEXT NOT NULL DEFAULT '',
    result_json     TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    decided_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_mesh_approvals_tenant_status ON mesh_approvals (tenant_id, status, created_at);
CREATE INDEX IF NOT EXISTS idx_mesh_approvals_run_id ON mesh_approvals (run_id);
