-- 001_init.sql: svc-chain non-custodial multi-chain RPC failover pool, name directory,
-- deterministic sandbox ledger, and reorg-safe event indexer tables.
-- Compatible with PostgreSQL and pure-Go SQLite (:memory: unit tests) via pform.MigrateSQL.

CREATE TABLE IF NOT EXISTS chain_endpoints (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INT NOT NULL DEFAULT 0,
    chain           TEXT NOT NULL,
    family          TEXT NOT NULL DEFAULT 'evm',
    chain_id        BIGINT NOT NULL DEFAULT 0,
    name            TEXT NOT NULL,
    rpc_url         TEXT NOT NULL,
    priority        INT NOT NULL DEFAULT 100,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    ewma_ms         DOUBLE PRECISION NOT NULL DEFAULT 0,
    fail_count      INT NOT NULL DEFAULT 0,
    circuit_until   TIMESTAMPTZ,
    last_head_block BIGINT NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, chain, rpc_url)
);

CREATE INDEX IF NOT EXISTS idx_chain_endpoints_routing
    ON chain_endpoints (chain, enabled, tenant_id, priority, ewma_ms);

CREATE TABLE IF NOT EXISTS chain_name_aliases (
    id         BIGSERIAL PRIMARY KEY,
    tenant_id  INT NOT NULL DEFAULT 0,
    name       TEXT NOT NULL,
    chain      TEXT NOT NULL,
    address    TEXT NOT NULL,
    source     TEXT NOT NULL DEFAULT 'alias',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, name, chain)
);

CREATE INDEX IF NOT EXISTS idx_chain_name_aliases_lookup
    ON chain_name_aliases (name, chain, tenant_id);

CREATE TABLE IF NOT EXISTS chain_sandbox_assets (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      INT NOT NULL DEFAULT 0,
    chain          TEXT NOT NULL DEFAULT 'sandbox',
    contract       TEXT NOT NULL DEFAULT '',
    token_id       TEXT NOT NULL DEFAULT '',
    token_standard TEXT NOT NULL DEFAULT 'erc721',
    owner          TEXT NOT NULL,
    balance        TEXT NOT NULL DEFAULT '0',
    decimals       INT NOT NULL DEFAULT 18,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, chain, contract, token_id, owner)
);

CREATE INDEX IF NOT EXISTS idx_chain_sandbox_assets_owner
    ON chain_sandbox_assets (tenant_id, chain, contract, token_id);

CREATE TABLE IF NOT EXISTS chain_watchers (
    id                     BIGSERIAL PRIMARY KEY,
    tenant_id              INT NOT NULL DEFAULT 0,
    name                   TEXT NOT NULL,
    chain                  TEXT NOT NULL,
    contract_address       TEXT NOT NULL,
    event_signature        TEXT NOT NULL,
    topic0                 TEXT NOT NULL,
    confirmations_required INT NOT NULL DEFAULT 6,
    last_synced_block      BIGINT NOT NULL DEFAULT 0,
    enabled                BOOLEAN NOT NULL DEFAULT TRUE,
    last_sync_at           TIMESTAMPTZ,
    last_error             TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chain_watchers_tenant_chain
    ON chain_watchers (tenant_id, chain, enabled);

CREATE TABLE IF NOT EXISTS chain_block_checkpoints (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    INT NOT NULL DEFAULT 0,
    chain        TEXT NOT NULL,
    block_number BIGINT NOT NULL,
    block_hash   TEXT NOT NULL,
    parent_hash  TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, chain, block_number)
);

CREATE INDEX IF NOT EXISTS idx_chain_checkpoints_lookup
    ON chain_block_checkpoints (tenant_id, chain, block_number DESC);

CREATE TABLE IF NOT EXISTS chain_events (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INT NOT NULL DEFAULT 0,
    watcher_id       BIGINT NOT NULL,
    chain            TEXT NOT NULL,
    block_number     BIGINT NOT NULL,
    block_hash       TEXT NOT NULL,
    tx_hash          TEXT NOT NULL,
    log_index        INT NOT NULL DEFAULT 0,
    contract_address TEXT NOT NULL,
    topic0           TEXT NOT NULL,
    topics_json      TEXT NOT NULL DEFAULT '[]',
    data_hex         TEXT NOT NULL DEFAULT '0x',
    decoded_json     TEXT NOT NULL DEFAULT '{}',
    status           TEXT NOT NULL DEFAULT 'confirmed',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, watcher_id, block_hash, tx_hash, log_index)
);

CREATE INDEX IF NOT EXISTS idx_chain_events_tenant_status
    ON chain_events (tenant_id, chain, status, block_number DESC, id DESC);
