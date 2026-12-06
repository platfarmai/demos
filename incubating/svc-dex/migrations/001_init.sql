-- 001_init.sql: 多链非托管 DEX 流动性池白名单、EIP-712/Solana 链下签名订单簿与原子撮合交割追踪表
-- 100% 兼容 PostgreSQL 单库多 Schema 与 SQLite :memory: 零 CGO 单元测试

CREATE TABLE IF NOT EXISTS dex_pools (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INT NOT NULL DEFAULT 1,
    chain_id        INT NOT NULL DEFAULT 1,
    chain           TEXT NOT NULL DEFAULT 'ethereum',
    dex_name        TEXT NOT NULL,
    router_address  TEXT NOT NULL,
    pool_address    TEXT NOT NULL,
    token_a         TEXT NOT NULL,
    symbol_a        TEXT NOT NULL,
    decimals_a      INT NOT NULL DEFAULT 18,
    reserve_a       TEXT NOT NULL,
    token_b         TEXT NOT NULL,
    symbol_b        TEXT NOT NULL,
    decimals_b      INT NOT NULL DEFAULT 18,
    reserve_b       TEXT NOT NULL,
    fee_bps         INT NOT NULL DEFAULT 30,
    allowlisted     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, chain_id, pool_address)
);

CREATE INDEX IF NOT EXISTS idx_dex_pools_tenant_chain ON dex_pools (tenant_id, chain_id, allowlisted);

CREATE TABLE IF NOT EXISTS dex_orders (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INT NOT NULL DEFAULT 1,
    order_hash          TEXT NOT NULL,
    chain               TEXT NOT NULL DEFAULT 'ethereum',
    chain_id            INT NOT NULL DEFAULT 1,
    verifying_contract  TEXT NOT NULL,
    maker               TEXT NOT NULL,
    taker               TEXT NOT NULL DEFAULT '0x0000000000000000000000000000000000000000',
    asset_kind          TEXT NOT NULL DEFAULT 'erc20',
    sell_token          TEXT NOT NULL,
    sell_symbol         TEXT NOT NULL DEFAULT '',
    sell_token_id       TEXT NOT NULL DEFAULT '0',
    sell_amount         TEXT NOT NULL,
    buy_token           TEXT NOT NULL,
    buy_symbol          TEXT NOT NULL DEFAULT '',
    buy_amount          TEXT NOT NULL,
    salt                TEXT NOT NULL,
    expiry              BIGINT NOT NULL,
    fee_bps             INT NOT NULL DEFAULT 15,
    signature           TEXT NOT NULL,
    status              TEXT NOT NULL DEFAULT 'open',
    created_by_user_id  INT NOT NULL DEFAULT 0,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, chain_id, order_hash)
);

CREATE INDEX IF NOT EXISTS idx_dex_orders_tenant_status ON dex_orders (tenant_id, status, expiry);
CREATE INDEX IF NOT EXISTS idx_dex_orders_maker ON dex_orders (tenant_id, maker, id DESC);

CREATE TABLE IF NOT EXISTS dex_fills (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           INT NOT NULL DEFAULT 1,
    fill_uid            TEXT NOT NULL,
    order_id            BIGINT NOT NULL,
    order_hash          TEXT NOT NULL,
    maker               TEXT NOT NULL,
    taker               TEXT NOT NULL,
    taker_user_id       INT NOT NULL DEFAULT 0,
    settlement_to       TEXT NOT NULL,
    unsigned_calldata   TEXT NOT NULL,
    tx_hash             TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'awaiting_wallet_sig',
    expires_at          TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, fill_uid)
);

CREATE INDEX IF NOT EXISTS idx_dex_fills_tenant_order ON dex_fills (tenant_id, order_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_dex_fills_status_exp ON dex_fills (status, expires_at);

CREATE TABLE IF NOT EXISTS dex_configs (
    tenant_id               INT PRIMARY KEY,
    partner_fee_bps         INT NOT NULL DEFAULT 15,
    fee_recipient           TEXT NOT NULL DEFAULT '0x000000000000000000000000000000000000dEaD',
    settlement_contract     TEXT NOT NULL DEFAULT '0xDef1C0ded9bec7F1a1670819833240f027b25EfF',
    max_slippage_bps        INT NOT NULL DEFAULT 500,
    max_price_impact_bps    INT NOT NULL DEFAULT 1000,
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
