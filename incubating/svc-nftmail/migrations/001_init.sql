-- 001_init.sql: Non-Custodial NFT Ownership-Routed & E2EE Web3 Mailbox Schema

CREATE TABLE IF NOT EXISTS nftmail_collections (
    id               BIGSERIAL PRIMARY KEY,
    tenant_id        INTEGER NOT NULL DEFAULT 1,
    slug             VARCHAR(64) NOT NULL,
    name             VARCHAR(128) NOT NULL,
    chain            VARCHAR(32) NOT NULL DEFAULT 'ethereum',
    contract_address VARCHAR(128) NOT NULL,
    token_standard   VARCHAR(32) NOT NULL DEFAULT 'erc721',
    description      VARCHAR(512) NOT NULL DEFAULT '',
    created_by       INTEGER NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(tenant_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_nftmail_collections_contract
    ON nftmail_collections(tenant_id, chain, contract_address);

CREATE TABLE IF NOT EXISTS nftmail_identities (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       INTEGER NOT NULL DEFAULT 1,
    user_id         INTEGER NOT NULL,
    wallet_address  VARCHAR(128) NOT NULL,
    display_address VARCHAR(128) NOT NULL DEFAULT '',
    chain_family    VARCHAR(32) NOT NULL DEFAULT 'evm',
    ens_name        VARCHAR(128) NOT NULL DEFAULT '',
    enc_public_key  TEXT NOT NULL DEFAULT '',
    enc_key_alg     VARCHAR(64) NOT NULL DEFAULT 'ECDH-P256-SPKI',
    verified_via    VARCHAR(32) NOT NULL DEFAULT 'jwt',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(tenant_id, wallet_address)
);

CREATE INDEX IF NOT EXISTS idx_nftmail_identities_user
    ON nftmail_identities(tenant_id, user_id);

CREATE TABLE IF NOT EXISTS nftmail_policies (
    id                       BIGSERIAL PRIMARY KEY,
    tenant_id                INTEGER NOT NULL DEFAULT 1,
    owner_user_id            INTEGER NOT NULL DEFAULT 0,
    target_handle            VARCHAR(192) NOT NULL,
    gate_chain               VARCHAR(32) NOT NULL DEFAULT '',
    gate_contract            VARCHAR(128) NOT NULL DEFAULT '',
    gate_token_standard      VARCHAR(32) NOT NULL DEFAULT 'erc721',
    gate_min_balance         VARCHAR(78) NOT NULL DEFAULT '1',
    stranger_postage_credits BIGINT NOT NULL DEFAULT 0,
    strict_post_transfer     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(tenant_id, target_handle)
);

CREATE TABLE IF NOT EXISTS nftmail_messages (
    id                        BIGSERIAL PRIMARY KEY,
    tenant_id                 INTEGER NOT NULL DEFAULT 1,
    message_uid               VARCHAR(64) NOT NULL,
    sender_user_id            INTEGER NOT NULL DEFAULT 0,
    sender_tenant_id          INTEGER NOT NULL DEFAULT 1,
    sender_wallet             VARCHAR(128) NOT NULL,
    sender_signature          TEXT NOT NULL DEFAULT '',
    recipient_kind            VARCHAR(16) NOT NULL,
    recipient_handle          VARCHAR(192) NOT NULL,
    recipient_wallet_snapshot VARCHAR(128) NOT NULL DEFAULT '',
    personal_locked           BOOLEAN NOT NULL DEFAULT FALSE,
    nft_chain                 VARCHAR(32) NOT NULL DEFAULT '',
    nft_contract              VARCHAR(128) NOT NULL DEFAULT '',
    nft_token_id              VARCHAR(128) NOT NULL DEFAULT '',
    nft_token_standard        VARCHAR(32) NOT NULL DEFAULT '',
    subject                   VARCHAR(512) NOT NULL DEFAULT '',
    encryption_mode           VARCHAR(32) NOT NULL DEFAULT 'e2ee_p256_aesgcm',
    ephemeral_pub_key         TEXT NOT NULL DEFAULT '',
    iv_hex                    VARCHAR(128) NOT NULL DEFAULT '',
    ciphertext_inline         TEXT NOT NULL DEFAULT '',
    aad_hex                   TEXT NOT NULL DEFAULT '',
    body_file_id              BIGINT NOT NULL DEFAULT 0,
    body_size                 INTEGER NOT NULL DEFAULT 0,
    folder                    VARCHAR(32) NOT NULL DEFAULT 'inbox',
    postage_credits           BIGINT NOT NULL DEFAULT 0,
    postage_status            VARCHAR(32) NOT NULL DEFAULT 'none',
    gate_passed               BOOLEAN NOT NULL DEFAULT FALSE,
    read_at                   TIMESTAMPTZ NULL,
    created_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(tenant_id, message_uid)
);

CREATE INDEX IF NOT EXISTS idx_nftmail_messages_recipient
    ON nftmail_messages(tenant_id, recipient_kind, recipient_handle, created_at);

CREATE INDEX IF NOT EXISTS idx_nftmail_messages_nft
    ON nftmail_messages(tenant_id, nft_chain, nft_contract, nft_token_id, created_at);

CREATE INDEX IF NOT EXISTS idx_nftmail_messages_sender
    ON nftmail_messages(tenant_id, sender_wallet, created_at);
