-- 001_init.sql: 多租户知识库集合、原始文档与向量切片表（兼容 PostgreSQL 与 SQLite :memory:）

CREATE TABLE IF NOT EXISTS rag_collections (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     INT NOT NULL DEFAULT 0,
    name          TEXT NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    chunk_size    INT NOT NULL DEFAULT 500,
    chunk_overlap INT NOT NULL DEFAULT 80,
    embed_mode    TEXT NOT NULL DEFAULT 'local-hash',
    doc_count     INT NOT NULL DEFAULT 0,
    chunk_count   INT NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rag_collections_tenant
    ON rag_collections (tenant_id);

CREATE TABLE IF NOT EXISTS rag_documents (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     INT NOT NULL DEFAULT 0,
    collection_id BIGINT NOT NULL,
    title         TEXT NOT NULL,
    source_url    TEXT NOT NULL DEFAULT '',
    raw_chars     INT NOT NULL DEFAULT 0,
    chunk_count   INT NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rag_documents_tenant_col
    ON rag_documents (tenant_id, collection_id);

CREATE TABLE IF NOT EXISTS rag_chunks (
    id             BIGSERIAL PRIMARY KEY,
    tenant_id      INT NOT NULL DEFAULT 0,
    collection_id  BIGINT NOT NULL,
    document_id    BIGINT NOT NULL,
    doc_title      TEXT NOT NULL DEFAULT '',
    seq            INT NOT NULL DEFAULT 0,
    content        TEXT NOT NULL,
    tokens_text    TEXT NOT NULL DEFAULT '',
    embedding_json TEXT NOT NULL DEFAULT '[]',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rag_chunks_tenant_col
    ON rag_chunks (tenant_id, collection_id);

CREATE INDEX IF NOT EXISTS idx_rag_chunks_doc
    ON rag_chunks (document_id);
