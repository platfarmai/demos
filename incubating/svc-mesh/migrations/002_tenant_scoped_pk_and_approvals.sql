-- 002_tenant_scoped_pk_and_approvals.sql
-- Scope mesh_agents and mesh_custom_tools primary keys by tenant_id so tenant admins
-- never overwrite global (tenant_id = 0) or sibling-tenant definitions, and replace
-- raw user_token persistence in mesh_approvals with verified requester identity fields.

CREATE TABLE IF NOT EXISTS mesh_agents_v2 (
    id              TEXT NOT NULL,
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
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

INSERT INTO mesh_agents_v2 (id, tenant_id, name, description, engine, model, endpoint_url, system_prompt, allowed_scopes, skills_tags, max_hops, max_credits, enabled, updated_at)
SELECT id, tenant_id, name, description, engine, model, endpoint_url, system_prompt, allowed_scopes, skills_tags, max_hops, max_credits, enabled, updated_at
FROM mesh_agents;

DROP TABLE mesh_agents;
ALTER TABLE mesh_agents_v2 RENAME TO mesh_agents;
CREATE INDEX IF NOT EXISTS idx_mesh_agents_tenant ON mesh_agents (tenant_id, enabled);

CREATE TABLE IF NOT EXISTS mesh_custom_tools_v2 (
    name                TEXT NOT NULL,
    tenant_id           INT NOT NULL DEFAULT 0,
    service             TEXT NOT NULL DEFAULT 'custom',
    description         TEXT NOT NULL DEFAULT '',
    method              TEXT NOT NULL DEFAULT 'POST',
    path                TEXT NOT NULL,
    scope               TEXT NOT NULL DEFAULT '',
    approval_required   BOOLEAN NOT NULL DEFAULT FALSE,
    input_schema_json   TEXT NOT NULL DEFAULT '{}',
    enabled             BOOLEAN NOT NULL DEFAULT TRUE,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, name)
);

INSERT INTO mesh_custom_tools_v2 (name, tenant_id, service, description, method, path, scope, approval_required, input_schema_json, enabled, created_at)
SELECT name, tenant_id, service, description, method, path, scope, approval_required, input_schema_json, enabled, created_at
FROM mesh_custom_tools;

DROP TABLE mesh_custom_tools;
ALTER TABLE mesh_custom_tools_v2 RENAME TO mesh_custom_tools;
CREATE INDEX IF NOT EXISTS idx_mesh_custom_tools_tenant ON mesh_custom_tools (tenant_id, enabled);

ALTER TABLE mesh_approvals ADD COLUMN requester_user_id INT NOT NULL DEFAULT 0;
ALTER TABLE mesh_approvals ADD COLUMN requester_role TEXT NOT NULL DEFAULT '';
UPDATE mesh_approvals SET user_token = '' WHERE user_token <> '';
