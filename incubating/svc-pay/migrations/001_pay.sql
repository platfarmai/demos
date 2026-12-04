-- svc-pay 核心数据结构：渠道配置、收款订单、退款单、转账打款单、集群主密钥自举表
CREATE TABLE IF NOT EXISTS pay_channels (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     INTEGER     NOT NULL DEFAULT 0,
    if_code       TEXT        NOT NULL,
    name          TEXT        NOT NULL DEFAULT '',
    enabled       BOOLEAN     NOT NULL DEFAULT TRUE,
    config_cipher TEXT        NOT NULL DEFAULT '',
    updated_by    TEXT        NOT NULL DEFAULT '',
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, if_code)
);

CREATE TABLE IF NOT EXISTS pay_orders (
    order_no          TEXT        PRIMARY KEY,
    tenant_id         INTEGER     NOT NULL DEFAULT 0,
    caller            TEXT        NOT NULL DEFAULT '',
    mch_order_no      TEXT        NOT NULL,
    if_code           TEXT        NOT NULL,
    way_code          TEXT        NOT NULL DEFAULT '',
    amount            BIGINT      NOT NULL,
    refunded_amount   BIGINT      NOT NULL DEFAULT 0,
    currency          TEXT        NOT NULL DEFAULT 'CNY',
    subject           TEXT        NOT NULL DEFAULT '',
    body              TEXT        NOT NULL DEFAULT '',
    state             TEXT        NOT NULL DEFAULT 'WAITING', -- WAITING | SUCCESS | CLOSED | FAIL
    channel_order_no  TEXT        NOT NULL DEFAULT '',
    pay_url           TEXT        NOT NULL DEFAULT '',
    credential_json   TEXT        NOT NULL DEFAULT '{}',
    notify_url        TEXT        NOT NULL DEFAULT '',
    return_url        TEXT        NOT NULL DEFAULT '',
    topup_tenant_id   INTEGER     NOT NULL DEFAULT -1,
    notify_state      TEXT        NOT NULL DEFAULT 'NONE',    -- NONE | PENDING | DELIVERED | FAILED
    err_msg           TEXT        NOT NULL DEFAULT '',
    client_ip         TEXT        NOT NULL DEFAULT '',
    expire_at         TIMESTAMPTZ NOT NULL,
    paid_at           TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, mch_order_no)
);
CREATE INDEX IF NOT EXISTS idx_pay_orders_tenant_time ON pay_orders (tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS pay_refunds (
    refund_no          TEXT        PRIMARY KEY,
    tenant_id          INTEGER     NOT NULL DEFAULT 0,
    order_no           TEXT        NOT NULL,
    mch_refund_no      TEXT        NOT NULL,
    if_code            TEXT        NOT NULL,
    amount             BIGINT      NOT NULL,
    currency           TEXT        NOT NULL DEFAULT 'CNY',
    reason             TEXT        NOT NULL DEFAULT '',
    state              TEXT        NOT NULL DEFAULT 'WAITING', -- WAITING | SUCCESS | FAIL
    channel_refund_no  TEXT        NOT NULL DEFAULT '',
    err_msg            TEXT        NOT NULL DEFAULT '',
    actor              TEXT        NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at       TIMESTAMPTZ,
    UNIQUE (tenant_id, mch_refund_no)
);
CREATE INDEX IF NOT EXISTS idx_pay_refunds_order ON pay_refunds (order_no, created_at DESC);

CREATE TABLE IF NOT EXISTS pay_transfers (
    transfer_no         TEXT        PRIMARY KEY,
    tenant_id           INTEGER     NOT NULL DEFAULT 0,
    mch_transfer_no     TEXT        NOT NULL,
    if_code             TEXT        NOT NULL,
    amount              BIGINT      NOT NULL,
    currency            TEXT        NOT NULL DEFAULT 'CNY',
    payee_type          TEXT        NOT NULL DEFAULT '',
    payee_account       TEXT        NOT NULL,
    payee_name          TEXT        NOT NULL DEFAULT '',
    remark              TEXT        NOT NULL DEFAULT '',
    state               TEXT        NOT NULL DEFAULT 'WAITING', -- WAITING | SUCCESS | FAIL
    channel_transfer_no TEXT        NOT NULL DEFAULT '',
    err_msg             TEXT        NOT NULL DEFAULT '',
    idempotency_key     TEXT        NOT NULL UNIQUE,
    actor               TEXT        NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at        TIMESTAMPTZ,
    UNIQUE (tenant_id, mch_transfer_no)
);
CREATE INDEX IF NOT EXISTS idx_pay_transfers_tenant_time ON pay_transfers (tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS _pf_cluster_kv (
    k          TEXT PRIMARY KEY,
    v          TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
