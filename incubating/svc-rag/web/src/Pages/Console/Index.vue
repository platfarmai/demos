<script setup>
import { computed, onMounted, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  collections: { type: Array, default: () => [] },
  defaultEmbedMode: { type: String, default: "local-hash" },
});

const tab = ref("collections");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const selectedColId = ref(0);
const documents = ref([]);
const docsLoading = ref(false);

const colForm = reactive({
  name: "",
  description: "",
  chunkSize: 500,
  chunkOverlap: 80,
  embedMode: props.defaultEmbedMode || "local-hash",
});

const docForm = reactive({
  title: "",
  sourceUrl: "",
  content: "",
});

const queryForm = reactive({
  query: "",
  topK: 5,
  alpha: 0.5,
});

const queryResult = ref(null);

const totalDocs = computed(() =>
  props.collections.reduce((sum, c) => sum + (Number(c.docCount) || 0), 0)
);
const totalChunks = computed(() =>
  props.collections.reduce((sum, c) => sum + (Number(c.chunkCount) || 0), 0)
);
const activeCollection = computed(() =>
  props.collections.find((c) => Number(c.id) === Number(selectedColId.value)) || null
);

function syncSelectedCollection() {
  if (!props.collections.length) {
    selectedColId.value = 0;
    documents.value = [];
    return;
  }
  const exists = props.collections.some((c) => Number(c.id) === Number(selectedColId.value));
  if (!exists) {
    selectedColId.value = props.collections[0].id;
  }
}

watch(
  () => props.collections,
  () => {
    syncSelectedCollection();
  },
  { immediate: true }
);

watch(selectedColId, (newId) => {
  if (newId > 0 && tab.value === "documents") {
    loadDocuments(newId);
  }
});

onMounted(() => {
  syncSelectedCollection();
});

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 3500);
}

function reloadCollections() {
  router.reload({
    only: ["collections"],
    onSuccess: () => {
      syncSelectedCollection();
      if (tab.value === "documents" && selectedColId.value > 0) {
        loadDocuments(selectedColId.value);
      }
    },
  });
}

async function copyText(t, label = "内容") {
  try {
    await navigator.clipboard.writeText(t);
    flashOk(`已复制${label}`);
  } catch {
    flashOk(`已就绪：${label}`);
  }
}

function formatTime(iso) {
  if (!iso) return "-";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("zh-CN", { hour12: false });
}

async function createCollection() {
  const name = colForm.name.trim();
  if (!name) {
    errorMsg.value = "请填写知识库集合名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/rag/collections", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name,
        description: colForm.description.trim(),
        chunkSize: Number(colForm.chunkSize) || 500,
        chunkOverlap: Number(colForm.chunkOverlap) || 80,
        embedMode: colForm.embedMode,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    colForm.name = "";
    colForm.description = "";
    selectedColId.value = data.collection?.id || selectedColId.value;
    flashOk(`已创建知识库集合「${data.collection?.name}」`);
    reloadCollections();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteCollection(col) {
  if (!confirm(`确定删除知识库集合「${col.name}」及其下属全部文档和切片吗？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/rag/collections/${col.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (Number(selectedColId.value) === Number(col.id)) {
      selectedColId.value = 0;
      documents.value = [];
      queryResult.value = null;
    }
    flashOk(`已删除集合「${col.name}」`);
    reloadCollections();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function goIngestFor(col) {
  selectedColId.value = col.id;
  tab.value = "documents";
  loadDocuments(col.id);
}

function goQueryFor(col) {
  selectedColId.value = col.id;
  tab.value = "lab";
}

async function loadDocuments(colId = selectedColId.value) {
  if (!colId) {
    documents.value = [];
    return;
  }
  docsLoading.value = true;
  try {
    const res = await fetch(`/api/rag/collections/${colId}/documents`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    documents.value = data.documents || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    docsLoading.value = false;
  }
}

function fillSampleDoc() {
  docForm.title = "PlatFarm 架构与多租户计费技术规范";
  docForm.sourceUrl = "https://docs.platfarm.local/architecture";
  docForm.content = `# 网关与零停机热重载架构
PlatFarm 使用 Kong DB-less 网关统一承载 :18000 公网入口，通过 :8001/config 内存热更新实现插件安装与路由变更零停机切换，所有微服务统一监听内部 :8080 端口并校验 RS256 JWT。

# 单库多 Schema 与多租户行级隔离
每个服务默认共享单个 PostgreSQL 实例，由 pform.Open 自动按 search_path 创建独立 Schema，并通过 pform.NewTenantRepo 强制绑定 tenant_id，彻底杜绝跨租户越权读写。

# 原子额度扣费与分布式锁
svc-billing 采用 PostgreSQL SELECT FOR UPDATE 行锁与幂等键（idempotencyKey）实现零超扣钱包账本；pform.MigrateSQL 使用 pg_advisory_lock 保障多机多副本并发启动 DDL 迁移安全。`;
}

async function ingestDocument() {
  if (!selectedColId.value) {
    errorMsg.value = "请先创建并选择一个知识库集合";
    return;
  }
  if (!docForm.title.trim() || !docForm.content.trim()) {
    errorMsg.value = "请填写文档标题与正文内容";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/rag/collections/${selectedColId.value}/documents`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        title: docForm.title.trim(),
        sourceUrl: docForm.sourceUrl.trim(),
        content: docForm.content,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    docForm.title = "";
    docForm.sourceUrl = "";
    docForm.content = "";
    flashOk(
      `导入成功：已切分为 ${data.chunkCount} 个重叠片段并完成向量入库（引擎：${data.embedModeUsed}）`
    );
    reloadCollections();
    await loadDocuments(selectedColId.value);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteDocument(doc) {
  if (!confirm(`确定删除文档「${doc.title}」及其全部向量切片吗？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/rag/documents/${doc.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除文档「${doc.title}」`);
    reloadCollections();
    await loadDocuments(selectedColId.value);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function runHybridQuery() {
  if (!selectedColId.value) {
    errorMsg.value = "请先选择一个知识库集合";
    return;
  }
  const q = queryForm.query.trim();
  if (!q) {
    errorMsg.value = "请输入要检索的问题或关键词";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/rag/query", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        collectionId: Number(selectedColId.value),
        query: q,
        topK: Number(queryForm.topK) || 5,
        alpha: Number(queryForm.alpha),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    queryResult.value = data;
    flashOk(`混合检索完成：从 ${data.totalChunks} 个切片中召回 Top ${data.hits?.length || 0} 条`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="多租户知识库与混合检索中心 (svc-rag)">
      <pf-badge tone="info">租户 #{{ auth?.tenantId ?? 0 }}</pf-badge>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadCollections">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Overview Metrics -->
      <div class="grid grid-cols-1 md:grid-cols-3 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">知识库集合总数</div>
          <div class="text-[22px] font-bold mt-1">{{ collections.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">已导入源文档数</div>
          <div class="text-[22px] font-bold mt-1">{{ totalDocs }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">向量与倒排切片总数</div>
          <div class="text-[22px] font-bold mt-1">{{ totalChunks }}</div>
        </div>
      </div>

      <!-- 3-Tab Switcher -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'collections' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'collections'"
        >
          1. 知识库集合管理 ({{ collections.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'documents' ? 'primary' : 'default'"
          size="sm"
          @click="
            tab = 'documents';
            loadDocuments();
          "
        >
          2. 文档导入与自动切片
        </pf-button>
        <pf-button
          :variant="tab === 'lab' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'lab'"
        >
          3. 混合检索实验室 (BM25 × Vector RRF)
        </pf-button>
      </div>

      <!-- Tab 1: Collections Management -->
      <div v-if="tab === 'collections'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">新建知识库集合</h2>
          <form class="pf-form" @submit.prevent="createCollection">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>集合名称 *</label>
                <input v-model="colForm.name" placeholder="如 产品技术手册 / 客服问答库" />
              </div>
              <div class="pf-field">
                <label>切片目标长度 (字符数)</label>
                <input v-model.number="colForm.chunkSize" type="number" min="64" max="4000" />
              </div>
              <div class="pf-field">
                <label>上下文重叠度 (Overlap)</label>
                <input v-model.number="colForm.chunkOverlap" type="number" min="0" max="1000" />
              </div>
              <div class="pf-field">
                <label>Embedding 向量模式</label>
                <select v-model="colForm.embedMode">
                  <option value="local-hash">local-hash (零依赖 256 维中英双语特征哈希)</option>
                  <option value="openai">openai (/v1/embeddings 兼容接口，未配置自动回退)</option>
                </select>
              </div>
            </div>
            <div class="pf-field mt-2">
              <label>用途描述</label>
              <input
                v-model="colForm.description"
                placeholder="选填：说明该集合收录的业务文档范围与适用场景"
              />
            </div>
            <div class="mt-3">
              <pf-button type="submit" variant="primary" :loading="busy || undefined" @click="createCollection">
                + 创建集合
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h2 class="m-0 mb-3 text-[16px] font-semibold">当前租户集合列表</h2>
          <div v-if="!collections.length" class="pf-muted text-[13px] py-4">
            暂无知识库集合，请在上方创建一个集合后导入文档。
          </div>
          <table v-else class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>集合名称</th>
                <th>切片策略</th>
                <th>Embedding 模式</th>
                <th>文档 / 切片</th>
                <th>创建时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="c in collections" :key="c.id">
                <td><code>#{{ c.id }}</code></td>
                <td>
                  <div class="font-semibold">{{ c.name }}</div>
                  <div v-if="c.description" class="pf-muted text-[12px]">{{ c.description }}</div>
                </td>
                <td>
                  <code>{{ c.chunkSize }}</code> 字 / 重叠 <code>{{ c.chunkOverlap }}</code>
                </td>
                <td>
                  <pf-badge :tone="c.embedMode === 'openai' ? 'info' : 'ok'">
                    {{ c.embedMode }}
                  </pf-badge>
                </td>
                <td>
                  <strong>{{ c.docCount }}</strong> 篇 / <strong>{{ c.chunkCount }}</strong> 片
                </td>
                <td class="pf-muted text-[12px]">{{ formatTime(c.createdAt) }}</td>
                <td class="flex gap-2 flex-wrap">
                  <pf-button size="sm" @click="goIngestFor(c)">导入文档</pf-button>
                  <pf-button size="sm" variant="primary" @click="goQueryFor(c)">检索测试</pf-button>
                  <pf-button size="sm" variant="danger" @click="deleteCollection(c)">删除</pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: Document Ingestion & Auto-Chunking -->
      <div v-else-if="tab === 'documents'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">文档导入与智能重叠切片</h2>
              <p class="pf-muted text-[13px] m-0">
                自动识别 Markdown 标题层级与中英文句界，按集合设定生成重叠切片并同步写入词法索引与向量。
              </p>
            </div>
            <pf-button size="sm" @click="fillSampleDoc">填入示例技术文档</pf-button>
          </div>

          <form class="pf-form" @submit.prevent="ingestDocument">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>目标知识库集合 *</label>
                <select v-model.number="selectedColId">
                  <option :value="0" disabled>请选择集合</option>
                  <option v-for="c in collections" :key="c.id" :value="c.id">
                    #{{ c.id }} {{ c.name }} ({{ c.chunkSize }}/{{ c.chunkOverlap }}, {{ c.embedMode }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>文档标题 *</label>
                <input v-model="docForm.title" placeholder="如 退款风控与对账SOP v2.1" />
              </div>
              <div class="pf-field">
                <label>原文链接 (Source URL)</label>
                <input v-model="docForm.sourceUrl" placeholder="https://..." />
              </div>
            </div>

            <div class="pf-field mt-3">
              <label>
                Markdown / 纯文本正文 *
                <span class="pf-muted text-[12px] ml-2">当前 {{ docForm.content.length }} 字符</span>
              </label>
              <textarea
                v-model="docForm.content"
                rows="8"
                placeholder="在此粘贴 Markdown 文档、FAQ 或技术规范文本..."
              ></textarea>
            </div>

            <div class="mt-3">
              <pf-button variant="primary" :loading="busy || undefined" @click="ingestDocument">
                ⚡ 一键切片并向量入库
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3">
            <h2 class="m-0 text-[16px] font-semibold">
              已导入文档列表
              <span v-if="activeCollection" class="pf-muted text-[13px] font-normal">
                （集合：{{ activeCollection.name }}）
              </span>
            </h2>
            <pf-button size="sm" @click="loadDocuments()">刷新列表</pf-button>
          </div>

          <div v-if="docsLoading" class="pf-muted text-[13px] py-3">加载中...</div>
          <div v-else-if="!documents.length" class="pf-muted text-[13px] py-3">
            当前集合暂无文档，请在上方录入或点击「填入示例技术文档」一键导入。
          </div>
          <table v-else class="pf-table">
            <thead>
              <tr>
                <th>文档 ID</th>
                <th>标题</th>
                <th>来源链接</th>
                <th>原始字数</th>
                <th>生成切片数</th>
                <th>导入时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="d in documents" :key="d.id">
                <td><code>#{{ d.id }}</code></td>
                <td class="font-semibold">{{ d.title }}</td>
                <td>
                  <a
                    v-if="d.sourceUrl"
                    :href="d.sourceUrl"
                    target="_blank"
                    rel="noreferrer"
                    class="text-sky-500 underline text-[12px]"
                  >
                    {{ d.sourceUrl }}
                  </a>
                  <span v-else class="pf-muted text-[12px]">-</span>
                </td>
                <td>{{ d.rawChars }}</td>
                <td><pf-badge tone="ok">{{ d.chunkCount }} 片</pf-badge></td>
                <td class="pf-muted text-[12px]">{{ formatTime(d.createdAt) }}</td>
                <td>
                  <pf-button size="sm" variant="danger" @click="deleteDocument(d)">删除</pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 3: Hybrid Retrieval Lab -->
      <div v-else-if="tab === 'lab'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-1 text-[16px] font-semibold">BM25 × Vector Cosine × RRF 混合检索实验室</h2>
          <p class="pf-muted text-[13px] m-0 mb-3">
            同时计算中英文双字节词法 BM25 得分与向量余弦相似度，经倒数排名融合（Reciprocal Rank Fusion）输出精准召回切片与即插即用 RAG Prompt。
          </p>

          <form class="pf-form" @submit.prevent="runHybridQuery">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>检索集合 *</label>
                <select v-model.number="selectedColId">
                  <option :value="0" disabled>请选择集合</option>
                  <option v-for="c in collections" :key="c.id" :value="c.id">
                    #{{ c.id }} {{ c.name }} ({{ c.chunkCount }} 片)
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>召回数量 (Top-K: 1~20)</label>
                <input v-model.number="queryForm.topK" type="number" min="1" max="20" />
              </div>
              <div class="pf-field">
                <label>
                  向量权重 Alpha = <code>{{ Number(queryForm.alpha).toFixed(2) }}</code>
                  <span class="pf-muted text-[11px] ml-1">(0=纯BM25, 0.5=均衡融合, 1=纯向量)</span>
                </label>
                <input
                  v-model.number="queryForm.alpha"
                  type="range"
                  min="0"
                  max="1"
                  step="0.05"
                />
              </div>
            </div>

            <div class="pf-field mt-3">
              <label>检索问题 (Query) *</label>
              <div class="flex gap-2">
                <input
                  v-model="queryForm.query"
                  class="flex-1"
                  placeholder="例如：svc-billing 是如何防止并发超扣的？ / pg_advisory_lock 有什么作用？"
                />
                <pf-button variant="primary" :loading="busy || undefined" @click="runHybridQuery">
                  🔍 执行混合检索
                </pf-button>
              </div>
            </div>
          </form>
        </div>

        <div v-if="queryResult" class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <!-- Left: Ranked Hits -->
          <div class="pf-card flex flex-col gap-3">
            <div class="flex items-center justify-between flex-wrap gap-2">
              <h3 class="m-0 text-[15px] font-semibold">
                Top-{{ queryResult.hits?.length || 0 }} 召回切片明细
              </h3>
              <div class="flex gap-2 items-center text-[12px]">
                <pf-badge tone="info">扫描 {{ queryResult.totalChunks }} 片</pf-badge>
                <pf-badge tone="ok">引擎 {{ queryResult.embedModeUsed }}</pf-badge>
              </div>
            </div>

            <div v-if="!queryResult.hits?.length" class="pf-muted text-[13px] py-4">
              未匹配到相关切片，请尝试调整关键词或确认集合已导入文档。
            </div>

            <div
              v-for="(h, idx) in queryResult.hits"
              :key="h.chunkId"
              class="p-3 rounded border border-slate-500/25 flex flex-col gap-2"
            >
              <div class="flex items-center justify-between flex-wrap gap-2">
                <div class="font-semibold text-[13px]">
                  <pf-badge tone="ok" class="mr-1">#{{ idx + 1 }}</pf-badge>
                  {{ h.docTitle }}
                  <span class="pf-muted text-[12px]">(切片 #{{ h.seq }} · ID {{ h.chunkId }})</span>
                </div>
                <div class="flex gap-1 flex-wrap text-[12px]">
                  <pf-badge tone="ok">RRF {{ h.rrfScore }}</pf-badge>
                  <pf-badge tone="info">BM25 {{ h.bm25Score }}</pf-badge>
                  <pf-badge tone="warn">Vector {{ h.vectorScore }}</pf-badge>
                </div>
              </div>
              <pre class="m-0 whitespace-pre-wrap text-[13px] leading-relaxed font-sans">{{
                h.content
              }}</pre>
            </div>
          </div>

          <!-- Right: Generated RAG Context Prompt -->
          <div class="pf-card flex flex-col gap-3">
            <div class="flex items-center justify-between">
              <h3 class="m-0 text-[15px] font-semibold">生成的 LLM RAG 上下文 Prompt</h3>
              <pf-button
                size="sm"
                variant="primary"
                @click="copyText(queryResult.contextPrompt, 'RAG Prompt')"
              >
                复制 Prompt
              </pf-button>
            </div>
            <textarea
              readonly
              rows="18"
              class="w-full font-mono text-[12px] p-2 rounded border border-slate-500/30 bg-slate-950/5"
              :value="queryResult.contextPrompt"
            ></textarea>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
