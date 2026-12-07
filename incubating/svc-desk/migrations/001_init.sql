-- 001_init.sql: 全渠道客服座席、路由队列、统一会话收件箱、SLA 履约工单、交付凭证与事件轨迹表
-- 100% 兼容 PostgreSQL 与纯 Go SQLite :memory:（通过 pform.MigrateSQL 自动适配方言）

CREATE TABLE IF NOT EXISTS desk_agents (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    user_id          INT NOT NULL,
    display_name     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'offline',
    skills_json      JSONB NOT NULL DEFAULT '[]',
    max_concurrent   INT NOT NULL DEFAULT 5,
    active_count     INT NOT NULL DEFAULT 0,
    last_assigned_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_desk_agents_tenant_status ON desk_agents (tenant_id, status, active_count);

CREATE TABLE IF NOT EXISTS desk_queues (
    id                     BIGSERIAL PRIMARY KEY,
    tenant_id              INT NOT NULL DEFAULT 1,
    queue_key              TEXT NOT NULL,
    name                   TEXT NOT NULL,
    routing_strategy       TEXT NOT NULL DEFAULT 'least_loaded',
    required_skills_json   JSONB NOT NULL DEFAULT '[]',
    sla_first_response_sec INT NOT NULL DEFAULT 300,
    sla_fulfill_sec        INT NOT NULL DEFAULT 3600,
    ai_auto_draft          BOOLEAN NOT NULL DEFAULT FALSE,
    enabled                BOOLEAN NOT NULL DEFAULT TRUE,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, queue_key)
);

CREATE INDEX IF NOT EXISTS idx_desk_queues_tenant ON desk_queues (tenant_id, enabled);

CREATE TABLE IF NOT EXISTS desk_conversations (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         INT NOT NULL DEFAULT 1,
    conv_no           TEXT NOT NULL UNIQUE,
    channel_code      TEXT NOT NULL DEFAULT '',
    channel_kind      TEXT NOT NULL DEFAULT '',
    external_peer_id  TEXT NOT NULL DEFAULT '',
    peer_name         TEXT NOT NULL DEFAULT '',
    queue_key         TEXT NOT NULL DEFAULT 'default',
    assigned_agent_id BIGINT NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'open',
    priority          TEXT NOT NULL DEFAULT 'normal',
    tags_json         JSONB NOT NULL DEFAULT '[]',
    linked_ticket_no  TEXT NOT NULL DEFAULT '',
    first_response_at TIMESTAMPTZ,
    sla_deadline      TIMESTAMPTZ,
    unread_count      INT NOT NULL DEFAULT 0,
    last_msg_preview  TEXT NOT NULL DEFAULT '',
    last_msg_at       TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_desk_convs_tenant_status ON desk_conversations (tenant_id, status, assigned_agent_id);
CREATE INDEX IF NOT EXISTS idx_desk_convs_tenant_queue ON desk_conversations (tenant_id, queue_key, updated_at DESC);

CREATE TABLE IF NOT EXISTS desk_messages (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 1,
    conv_no          TEXT NOT NULL,
    direction        TEXT NOT NULL DEFAULT 'inbound',
    sender_type      TEXT NOT NULL DEFAULT 'customer',
    sender_id        TEXT NOT NULL DEFAULT '',
    sender_name      TEXT NOT NULL DEFAULT '',
    msg_type         TEXT NOT NULL DEFAULT 'text',
    text_content     TEXT NOT NULL DEFAULT '',
    media_json       JSONB NOT NULL DEFAULT '{}',
    external_msg_id  TEXT NOT NULL DEFAULT '',
    is_internal_note BOOLEAN NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_desk_messages_conv ON desk_messages (tenant_id, conv_no, id ASC);
CREATE INDEX IF NOT EXISTS idx_desk_messages_ext_id ON desk_messages (tenant_id, conv_no, external_msg_id);

CREATE TABLE IF NOT EXISTS desk_tickets (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         INT NOT NULL DEFAULT 1,
    ticket_no         TEXT NOT NULL UNIQUE,
    conv_no           TEXT NOT NULL DEFAULT '',
    order_no          TEXT NOT NULL DEFAULT '',
    title             TEXT NOT NULL,
    category          TEXT NOT NULL DEFAULT 'general',
    customer_name     TEXT NOT NULL DEFAULT '',
    customer_contact  TEXT NOT NULL DEFAULT '',
    queue_key         TEXT NOT NULL DEFAULT 'default',
    assigned_agent_id BIGINT NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'open',
    priority          TEXT NOT NULL DEFAULT 'normal',
    total_units       BIGINT NOT NULL DEFAULT 1,
    delivered_units   BIGINT NOT NULL DEFAULT 0,
    total_cents       BIGINT NOT NULL DEFAULT 0,
    refunded_cents    BIGINT NOT NULL DEFAULT 0,
    currency          TEXT NOT NULL DEFAULT 'USD',
    pay_order_no      TEXT NOT NULL DEFAULT '',
    sla_deadline      TIMESTAMPTZ,
    access_token_hash TEXT NOT NULL DEFAULT '',
    metadata_json     JSONB NOT NULL DEFAULT '{}',
    delivered_at      TIMESTAMPTZ,
    closed_at         TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_desk_tickets_tenant_status ON desk_tickets (tenant_id, status, id DESC);
CREATE INDEX IF NOT EXISTS idx_desk_tickets_token_hash ON desk_tickets (access_token_hash);
CREATE INDEX IF NOT EXISTS idx_desk_tickets_order ON desk_tickets (tenant_id, order_no);

CREATE TABLE IF NOT EXISTS desk_proofs (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INT NOT NULL DEFAULT 1,
    ticket_no   TEXT NOT NULL,
    file_id     BIGINT NOT NULL DEFAULT 0,
    file_url    TEXT NOT NULL DEFAULT '',
    caption     TEXT NOT NULL DEFAULT '',
    uploaded_by TEXT NOT NULL DEFAULT '',
    verified    BOOLEAN NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_desk_proofs_ticket ON desk_proofs (tenant_id, ticket_no, id ASC);

CREATE TABLE IF NOT EXISTS desk_ticket_events (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   INT NOT NULL DEFAULT 1,
    ticket_no   TEXT NOT NULL,
    event_type  TEXT NOT NULL,
    actor_id    TEXT NOT NULL DEFAULT '',
    actor_name  TEXT NOT NULL DEFAULT '',
    detail_json JSONB NOT NULL DEFAULT '{}',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_desk_ticket_events_ticket ON desk_ticket_events (tenant_id, ticket_no, id ASC);
