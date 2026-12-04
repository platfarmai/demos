-- 001_crypto.sql: ECDH P-256 keyring, PSK/ECDH channels, and cluster-wide anti-replay nonces.

CREATE TABLE IF NOT EXISTS _pf_cluster_kv (
    k          VARCHAR(128) PRIMARY KEY,
    v          TEXT         NOT NULL,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS crypto_keys (
    kid          VARCHAR(64)  PRIMARY KEY,
    curve        VARCHAR(32)  NOT NULL DEFAULT 'P-256',
    priv_key_enc TEXT         NOT NULL,
    pub_key_b64  TEXT         NOT NULL,
    fingerprint  VARCHAR(64)  NOT NULL,
    status       VARCHAR(16)  NOT NULL DEFAULT 'active', -- active | retiring | revoked
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS crypto_channels (
    id               VARCHAR(64)  PRIMARY KEY,
    name             VARCHAR(128) NOT NULL,
    mode             VARCHAR(16)  NOT NULL DEFAULT 'both', -- ecdh | psk | both
    psk_secret_enc   TEXT         NOT NULL DEFAULT '',
    allowed_prefixes TEXT         NOT NULL DEFAULT '/api/,/auth/',
    max_skew_sec     INTEGER      NOT NULL DEFAULT 300,
    require_auth     BOOLEAN      NOT NULL DEFAULT FALSE,
    enabled          BOOLEAN      NOT NULL DEFAULT TRUE,
    req_count        BIGINT       NOT NULL DEFAULT 0,
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS crypto_nonces (
    nonce_key  VARCHAR(192) PRIMARY KEY,
    expires_at BIGINT       NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_crypto_nonces_exp ON crypto_nonces (expires_at);
