# 多租户知识库与混合检索插件 (`svc-rag`)

为企业级 AI 应用与智能客服提供**开箱即用的多租户知识库集合管理、Markdown 智能重叠切片、双模向量化引擎（零依赖本地 256 维特征哈希 × OpenAI 兼容 `/v1/embeddings`）与 BM25 × Vector RRF 混合检索**。

## 核心能力

1. **严格多租户隔离（Fail-Closed）**
   - 基于 `sdk/go/pform` 的 `NewTenantRepo` 与 `WithTenantID(ctx, claims.TenantId)`，对集合、文档、切片的全部增删改查强制施加行级 `tenant_id` 隔离，跨租户访问直接返回 `404`。
   - 原生支持 PlatFarm 单数据库多 Schema（`?search_path=svc_rag`）与 `:memory:` SQLite 零容器毫秒级单测。
2. **Markdown / 段落感知重叠切片（`ChunkText`）**
   - 自动识别 Markdown 标题层级与中英文句界（`。！？；. ! ?`），将独立标题与其正文合并防孤立，并在跨块处保留 `chunkOverlap` 上下文窗口，避免跨段语义断裂。
3. **双模向量化引擎（零外部依赖开箱即用 + 云端平滑升级）**
   - **`local-hash`（默认）**：确定性 256 维 L2 归一化有符号双哈希投影向量，融合中文双字词（CJK Bigrams）、去停用词单字、英文词干与字符三元组（3-grams），无需外部 GPU 或 API Key 即可实现中英双语高召回余弦匹配。
   - **`openai`**：支持配置 `EMBEDDING_BASE_URL` / `EMBEDDING_API_KEY` / `EMBEDDING_MODEL` 或通过 `pfclient` 对接平台 `svc-ai`（`/api/ai/v1/embeddings`）；未配置凭证时自动优雅回退至 `local-hash`。
4. **BM25 × Vector Cosine × RRF 倒数排名融合检索**
   - `POST /api/rag/query` 同时计算词法 **BM25** 得分与向量 **Cosine** 余弦相似度，经 **Reciprocal Rank Fusion (RRF)** 与可调权重 `alpha`（`0..1`）融合排序，返回 Top-K 命中切片明细及可直接注入 LLM 的格式化 `contextPrompt`。
   - 已声明 `open_api` 路由映射（scope: `rag.read`），支持合作方应用通过平台网关按配额安全调用。

## 核心接口

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /api/rag/me` | 身份探针与契约测试端点 |
| `GET /api/rag/collections` | 查询当前租户的知识库集合列表 |
| `POST /api/rag/collections` | 创建知识库集合（配置 `chunkSize`、`chunkOverlap`、`embedMode`） |
| `DELETE /api/rag/collections/:id` | 事务级级联删除集合及其全部文档与切片 |
| `GET /api/rag/collections/:id/documents` | 查询集合下已导入的文档列表 |
| `POST /api/rag/collections/:id/documents` | 导入文档并事务化完成自动切片、向量化与计数更新 |
| `DELETE /api/rag/documents/:docId` | 删除单篇文档并同步回退集合统计计数 |
| `POST /api/rag/query` | 执行 BM25 × Vector RRF 混合检索并生成 `contextPrompt` |
| `GET /api/rag/console` | Inertia + Vue 3 + `pf-ui` 三页签可视化管理与检索实验室 |

## 一键安装

```bash
./tools/pctl/pctl.exe install ../demos/incubating/svc-rag
```
