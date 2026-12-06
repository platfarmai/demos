<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  browserWorkerEnabled: { type: Boolean, default: false },
  sources: { type: Array, default: () => [] },
  items: { type: Array, default: () => [] },
  quotas: { type: Array, default: () => [] },
});

const tab = ref("reader");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const liveSources = ref(null);
const liveItems = ref(null);
const liveQuotas = ref(null);

const effectiveSources = computed(() => liveSources.value ?? props.sources ?? []);
const effectiveItems = computed(() => liveItems.value ?? props.items ?? []);
const effectiveQuotas = computed(() => liveQuotas.value ?? props.quotas ?? []);

const ragSyncedCount = computed(
  () => effectiveItems.value.filter((it) => it.ragSynced).length
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5000);
}

function formatTime(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function statusTone(status) {
  switch (status) {
    case "succeeded":
    case "ok":
      return "ok";
    case "not_modified":
      return "default";
    case "blocked_by_challenge":
    case "disallowed_by_robots":
    case "daily_quota_exceeded":
      return "warn";
    case "failed":
      return "danger";
    default:
      return "default";
  }
}

function kindLabel(kind) {
  switch (kind) {
    case "rss":
      return "📡 RSS / Atom / JSONFeed";
    case "sitemap":
      return "🗺️ Sitemap XML";
    case "list_detail":
      return "🐙 列表→详情 (list_detail)";
    default:
      return kind;
  }
}

function reloadAll() {
  liveSources.value = null;
  liveItems.value = null;
  liveQuotas.value = null;
  router.reload({ only: ["sources", "items", "quotas", "browserWorkerEnabled"] });
}

// ── Tab 1: Single-URL Reader & Declarative Rules ────────────────────

const readerForm = reactive({
  url: "",
  renderMode: "auto",
  waitSelector: "",
  captureApiPattern: "",
  respectRobots: true,
  saveItem: false,
  rules: [],
});

const extractResult = ref(null);
const complianceBlock = ref(null);

function addReaderRule() {
  readerForm.rules.push({
    field: "",
    selector: "",
    attr: "text",
    regex: "",
  });
}

function removeReaderRule(idx) {
  readerForm.rules.splice(idx, 1);
}

function fillSampleRules() {
  readerForm.rules = [
    { field: "price", selector: ".price", attr: "text", regex: "([0-9.,]+)" },
    { field: "authorBadge", selector: ".author-badge", attr: "text", regex: "" },
  ];
}

async function runLiveExtract() {
  errorMsg.value = "";
  extractResult.value = null;
  complianceBlock.value = null;

  if (!readerForm.url.trim()) {
    errorMsg.value = "请输入需要提纯抽取的公开网页 URL";
    return;
  }

  busy.value = true;
  try {
    const cleanRules = readerForm.rules.filter(
      (r) => r.field.trim() && r.selector.trim()
    );
    const res = await fetch("/api/scout/extract", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        url: readerForm.url.trim(),
        renderMode: readerForm.renderMode,
        waitSelector: readerForm.waitSelector.trim(),
        captureApiPattern: readerForm.captureApiPattern.trim(),
        respectRobots: readerForm.respectRobots,
        saveItem: readerForm.saveItem,
        extractRules: cleanRules,
      }),
    });
    const data = await res.json();
    if (!res.ok) {
      if (
        data.status === "blocked_by_challenge" ||
        data.status === "disallowed_by_robots" ||
        data.status === "daily_quota_exceeded" ||
        data.status === "ssrf_blocked"
      ) {
        complianceBlock.value = data;
        return;
      }
      throw new Error(data.error || data.reason || `HTTP ${res.status}`);
    }
    extractResult.value = data;
    if (readerForm.saveItem) {
      await fetchItemsQuietly();
      flashOk("网页提纯完成并已去重入库至情报资讯库");
    } else {
      flashOk(`网页提纯完成（渲染引擎：${data.renderLayer || "http"}）`);
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Sources & Pipelines CRUD + Run ───────────────────────────

const editingSourceId = ref(null);
const lastRunBanner = ref(null);

const sourceForm = reactive({
  name: "",
  kind: "rss",
  entryUrl: "",
  renderMode: "auto",
  articlePathRegex: "",
  waitSelector: "",
  captureApiPattern: "",
  extractRulesJson: "[]",
  respectRobots: true,
  dailyLimit: 50,
  maxItemsPerRun: 10,
  ragCollectionId: 0,
  archiveImages: false,
  enabled: true,
});

function resetSourceForm() {
  editingSourceId.value = null;
  sourceForm.name = "";
  sourceForm.kind = "rss";
  sourceForm.entryUrl = "";
  sourceForm.renderMode = "auto";
  sourceForm.articlePathRegex = "";
  sourceForm.waitSelector = "";
  sourceForm.captureApiPattern = "";
  sourceForm.extractRulesJson = "[]";
  sourceForm.respectRobots = true;
  sourceForm.dailyLimit = 50;
  sourceForm.maxItemsPerRun = 10;
  sourceForm.ragCollectionId = 0;
  sourceForm.archiveImages = false;
  sourceForm.enabled = true;
}

function loadSourceIntoForm(src) {
  editingSourceId.value = src.id;
  sourceForm.name = src.name || "";
  sourceForm.kind = src.kind || "rss";
  sourceForm.entryUrl = src.entryUrl || "";
  sourceForm.renderMode = src.renderMode || "auto";
  sourceForm.articlePathRegex = src.articlePathRegex || "";
  sourceForm.waitSelector = src.waitSelector || "";
  sourceForm.captureApiPattern = src.captureApiPattern || "";
  sourceForm.extractRulesJson = src.extractRulesJson || "[]";
  sourceForm.respectRobots = Boolean(src.respectRobots);
  sourceForm.dailyLimit = Number(src.dailyLimit || 50);
  sourceForm.maxItemsPerRun = Number(src.maxItemsPerRun || 10);
  sourceForm.ragCollectionId = Number(src.ragCollectionId || 0);
  sourceForm.archiveImages = Boolean(src.archiveImages);
  sourceForm.enabled = Boolean(src.enabled);
}

async function fetchSourcesQuietly() {
  const res = await fetch("/api/scout/sources", { credentials: "same-origin" });
  if (res.ok) {
    const data = await res.json();
    liveSources.value = data.sources || [];
  }
}

async function fetchQuotasQuietly() {
  const res = await fetch("/api/scout/quotas", { credentials: "same-origin" });
  if (res.ok) {
    const data = await res.json();
    liveQuotas.value = data.quotas || [];
  }
}

async function saveSource() {
  errorMsg.value = "";
  if (!sourceForm.name.trim() || !sourceForm.entryUrl.trim()) {
    errorMsg.value = "请填写采集源名称与入口 URL";
    return;
  }

  let parsedRules = [];
  try {
    parsedRules = JSON.parse(sourceForm.extractRulesJson || "[]");
    if (!Array.isArray(parsedRules)) {
      throw new Error("抽取规则必须是 JSON 数组");
    }
  } catch (e) {
    errorMsg.value = `抽取规则 JSON 格式错误：${e.message}`;
    return;
  }

  busy.value = true;
  try {
    const isEdit = editingSourceId.value !== null;
    const url = isEdit
      ? `/api/scout/sources/${editingSourceId.value}`
      : "/api/scout/sources";
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        name: sourceForm.name.trim(),
        kind: sourceForm.kind,
        entryUrl: sourceForm.entryUrl.trim(),
        renderMode: sourceForm.renderMode,
        articlePathRegex: sourceForm.articlePathRegex.trim(),
        waitSelector: sourceForm.waitSelector.trim(),
        captureApiPattern: sourceForm.captureApiPattern.trim(),
        extractRules: parsedRules,
        respectRobots: sourceForm.respectRobots,
        dailyLimit: Number(sourceForm.dailyLimit || 50),
        maxItemsPerRun: Number(sourceForm.maxItemsPerRun || 10),
        ragCollectionId: Number(sourceForm.ragCollectionId || 0),
        archiveImages: sourceForm.archiveImages,
        enabled: sourceForm.enabled,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || data.reason || `HTTP ${res.status}`);

    await fetchSourcesQuietly();
    flashOk(isEdit ? "采集源配置已更新" : "已新增合规采集源");
    resetSourceForm();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function triggerSourceRun(src) {
  errorMsg.value = "";
  lastRunBanner.value = null;
  busy.value = true;
  try {
    const res = await fetch(`/api/scout/sources/${src.id}/run`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    await Promise.all([
      fetchSourcesQuietly(),
      fetchItemsQuietly(),
      fetchQuotasQuietly(),
    ]);
    if (!res.ok) {
      lastRunBanner.value = {
        ok: false,
        status: data.status || "failed",
        title: `采集源「${src.name}」触发合规停机 (${data.status})`,
        detail: data.diagnostic || data.reason || data.error || `HTTP ${res.status}`,
      };
      return;
    }
    const run = data.run || {};
    lastRunBanner.value = {
      ok: true,
      status: run.status,
      title: run.notModified
        ? `采集源「${src.name}」命中 304 Not Modified 缓存，无新增变更`
        : `采集源「${src.name}」巡检完成：新增入库 ${run.newItems || 0} 篇，跳过已存在 ${run.skippedExisting || 0} 篇，同步 RAG ${run.ragSyncedCount || 0} 篇`,
      detail: `共发现候选链接 ${run.discoveredCount || 0} 条`,
    };
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteSource(src) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/scout/sources/${src.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    await fetchSourcesQuietly();
    if (editingSourceId.value === src.id) resetSourceForm();
    flashOk(`已删除采集源「${src.name}」`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Intelligence Feed Search & Preview ───────────────────────

const feedFilter = reactive({
  sourceId: "",
  q: "",
});
const expandedItemId = ref(null);

function toggleExpandItem(id) {
  expandedItemId.value = expandedItemId.value === id ? null : id;
}

async function fetchItemsQuietly() {
  const params = new URLSearchParams();
  if (feedFilter.sourceId) params.set("sourceId", feedFilter.sourceId);
  if (feedFilter.q.trim()) params.set("q", feedFilter.q.trim());
  params.set("perPage", "50");
  const qs = params.toString();
  const res = await fetch(`/api/scout/items?${qs}`, { credentials: "same-origin" });
  if (res.ok) {
    const data = await res.json();
    liveItems.value = data.items || [];
  }
}

async function deleteItem(item) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/scout/items/${item.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    await fetchItemsQuietly();
    if (expandedItemId.value === item.id) expandedItemId.value = null;
    flashOk("已移除该条资讯记录");
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function hasExtractedKeys(obj) {
  return obj && typeof obj === "object" && Object.keys(obj).length > 0;
}
</script>

<template>
  <div>
    <pf-topbar title="合规网页提纯与行业资讯情报中心 (svc-scout)">
      <pf-badge :tone="browserWorkerEnabled ? 'ok' : 'default'">
        {{ browserWorkerEnabled ? "L2 浏览器渲染已就绪" : "L1 极速 HTTP 模式" }}
      </pf-badge>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Top 4-Tab Navigation -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'reader' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'reader'"
        >
          1. 单页提纯与结构化抽取台 (URL Reader)
        </pf-button>
        <pf-button
          :variant="tab === 'sources' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'sources'"
        >
          2. 资讯源与采集流水线 ({{ effectiveSources.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'feed' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'feed'"
        >
          3. 情报资讯库 ({{ effectiveItems.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'docs' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'docs'"
        >
          4. MCP 工具与浏览器 Worker 规范
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 单页提纯与结构化抽取台（URL Reader）                     -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'reader'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">公开网页高纯度 Clean Markdown 提纯与八爪鱼式字段抽取</h2>
              <div class="pf-muted text-[12.5px]">
                内置防 SSRF、<code>robots.txt</code> 协议缓存校验与反爬挑战门即刻停机保护（绝不绕过验证码）。
              </div>
            </div>
            <pf-button size="sm" variant="default" @click="fillSampleRules">
              填入示例抽取规则
            </pf-button>
          </div>

          <form class="pf-form flex flex-col gap-3" @submit.prevent="runLiveExtract">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="md:col-span-3">
                <label class="block text-[12.5px] font-medium mb-1">目标公开网页 URL *</label>
                <input
                  v-model="readerForm.url"
                  type="url"
                  placeholder="https://example.com/blog/ai-engineering-2026"
                  required
                />
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">双层渲染策略</label>
                <select v-model="readerForm.renderMode">
                  <option value="auto">auto（L1 优先，SPA 空壳自动转 L2）</option>
                  <option value="http">http（仅 L1 极速静态抓取）</option>
                  <option value="browser">browser（优先 L2 浏览器沙箱）</option>
                </select>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div>
                <label class="block text-[12.5px] font-medium mb-1">
                  可选等待 CSS 选择器（L2 动态渲染就绪标记）
                </label>
                <input
                  v-model="readerForm.waitSelector"
                  type="text"
                  placeholder="例如：article.post-content 或 #main-feed"
                />
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">
                  可选接口数据包捕获匹配（L2 CDP Network JSON/SSE）
                </label>
                <input
                  v-model="readerForm.captureApiPattern"
                  type="text"
                  placeholder="例如：/api/v1/articles"
                />
              </div>
            </div>

            <!-- Octoparse-style declarative field rules -->
            <div class="border rounded p-3">
              <div class="flex items-center justify-between mb-2">
                <span class="text-[13px] font-semibold">
                  🐙 八爪鱼式声明式结构化字段规则（可选）
                </span>
                <pf-button type="button" size="sm" @click="addReaderRule">
                  + 添加字段规则
                </pf-button>
              </div>

              <div v-if="!readerForm.rules.length" class="pf-muted text-[12px]">
                未配置自定义字段时，仅执行正文去噪提纯（Clean Markdown + 标题/作者/发布时间/图片提取）。
              </div>

              <div
                v-for="(rule, idx) in readerForm.rules"
                :key="idx"
                class="grid grid-cols-1 md:grid-cols-9 gap-2 mb-2 items-center"
              >
                <input
                  v-model="rule.field"
                  class="md:col-span-2"
                  type="text"
                  placeholder="字段名 (如 price)"
                />
                <input
                  v-model="rule.selector"
                  class="md:col-span-3"
                  type="text"
                  placeholder="CSS 选择器 (如 .price, meta[name=author])"
                />
                <input
                  v-model="rule.attr"
                  class="md:col-span-2"
                  type="text"
                  placeholder="属性 (text / href / content)"
                />
                <input
                  v-model="rule.regex"
                  class="md:col-span-1"
                  type="text"
                  placeholder="正则捕获组"
                />
                <pf-button
                  type="button"
                  size="sm"
                  variant="danger"
                  @click="removeReaderRule(idx)"
                >
                  移除
                </pf-button>
              </div>
            </div>

            <div class="flex items-center justify-between flex-wrap gap-3 pt-1">
              <div class="flex items-center gap-4 text-[13px]">
                <label class="flex items-center gap-1.5 cursor-pointer">
                  <input v-model="readerForm.respectRobots" type="checkbox" />
                  <span>严格遵守目标站 <code>robots.txt</code></span>
                </label>
                <label class="flex items-center gap-1.5 cursor-pointer">
                  <input v-model="readerForm.saveItem" type="checkbox" />
                  <span>提取后自动去重保存至情报资讯库</span>
                </label>
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">
                {{ busy ? "正在合规提纯..." : "🚀 立即提纯并抽取" }}
              </pf-button>
            </div>
          </form>
        </div>

        <!-- Compliance Gate Block Diagnostic Card -->
        <div v-if="complianceBlock" class="pf-card border-amber-500">
          <div class="flex items-center gap-2 mb-2">
            <pf-badge tone="warn">{{ complianceBlock.status }}</pf-badge>
            <code v-if="complianceBlock.code" class="text-[12px]">{{ complianceBlock.code }}</code>
          </div>
          <h3 class="m-0 mb-1 text-[15px] font-semibold">
            🛑 合规护栏已主动终止自动化抓取（零重试 · 零绕过）
          </h3>
          <p class="m-0 mb-2 text-[13px]">
            <strong>触发原因：</strong>{{ complianceBlock.reason }}
          </p>
          <p v-if="complianceBlock.diagnostic" class="m-0 pf-muted text-[12.5px]">
            {{ complianceBlock.diagnostic }}
          </p>
        </div>

        <!-- Extraction Result Preview -->
        <div v-if="extractResult" class="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div class="md:col-span-2 pf-card">
            <div class="flex items-center justify-between mb-2 flex-wrap gap-2">
              <h3 class="m-0 text-[15px] font-semibold">
                {{ extractResult.title || "（无标题网页）" }}
              </h3>
              <div class="flex gap-1.5">
                <pf-badge tone="ok">渲染层: {{ extractResult.renderLayer }}</pf-badge>
                <pf-badge v-if="extractResult.savedItem" tone="ok">
                  已入库 #{{ extractResult.savedItem.id }}
                </pf-badge>
              </div>
            </div>
            <div class="pf-muted text-[12px] mb-3 flex flex-wrap gap-3">
              <span>URL: <code>{{ extractResult.canonicalUrl }}</code></span>
              <span v-if="extractResult.author">作者: {{ extractResult.author }}</span>
              <span v-if="extractResult.publishedAt">发布于: {{ extractResult.publishedAt }}</span>
            </div>
            <div class="text-[12px] font-semibold mb-1">Clean Markdown 正文：</div>
            <pre class="p-3 rounded bg-slate-100 dark:bg-slate-800 text-[12.5px] whitespace-pre-wrap overflow-x-auto max-h-[480px]">{{ extractResult.markdown || "（空正文）" }}</pre>
          </div>

          <div class="flex flex-col gap-4">
            <div class="pf-card">
              <h4 class="m-0 mb-2 text-[14px] font-semibold">结构化抽取字段 (JSON)</h4>
              <pre class="p-2.5 rounded bg-slate-100 dark:bg-slate-800 text-[12px] overflow-x-auto">{{ JSON.stringify(extractResult.extracted || {}, null, 2) }}</pre>
            </div>

            <div class="pf-card">
              <h4 class="m-0 mb-2 text-[14px] font-semibold">
                提取图片列表 ({{ (extractResult.images || []).length }})
              </h4>
              <div v-if="!(extractResult.images || []).length" class="pf-muted text-[12px]">
                正文中未包含图片资源
              </div>
              <ul v-else class="m-0 pl-4 text-[12px] flex flex-col gap-1">
                <li v-for="(img, i) in extractResult.images" :key="i" class="break-all">
                  <a :href="img" target="_blank" rel="noopener noreferrer">{{ img }}</a>
                </li>
              </ul>
            </div>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 资讯源与采集流水线（Sources & Pipelines）                -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'sources'" class="flex flex-col gap-4">
        <pf-alert
          v-if="lastRunBanner"
          :tone="lastRunBanner.ok ? 'ok' : 'warn'"
        >
          <strong>{{ lastRunBanner.title }}</strong>
          <span v-if="lastRunBanner.detail" class="ml-2">{{ lastRunBanner.detail }}</span>
        </pf-alert>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ editingSourceId ? `编辑采集源 #${editingSourceId}` : "新建多模式合规采集源" }}
            </h2>
            <pf-button v-if="editingSourceId" size="sm" @click="resetSourceForm">
              取消编辑
            </pf-button>
          </div>

          <form class="pf-form flex flex-col gap-3" @submit.prevent="saveSource">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div>
                <label class="block text-[12.5px] font-medium mb-1">采集源名称 *</label>
                <input
                  v-model="sourceForm.name"
                  type="text"
                  placeholder="例如：AI 行业工程技术周刊"
                  required
                />
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">流水线模式 *</label>
                <select v-model="sourceForm.kind">
                  <option value="rss">rss（RSS 2.0 / Atom 1.0 / JSON Feed）</option>
                  <option value="sitemap">sitemap（站点地图增量发现）</option>
                  <option value="list_detail">list_detail（八爪鱼式列表→详情）</option>
                </select>
              </div>
              <div class="md:col-span-2">
                <label class="block text-[12.5px] font-medium mb-1">入口地址 (Entry URL) *</label>
                <input
                  v-model="sourceForm.entryUrl"
                  type="url"
                  placeholder="https://example.com/feed.xml 或 https://example.com/news"
                  required
                />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div>
                <label class="block text-[12.5px] font-medium mb-1">渲染策略</label>
                <select v-model="sourceForm.renderMode">
                  <option value="auto">auto（智能双层）</option>
                  <option value="http">http（仅静态 HTTP）</option>
                  <option value="browser">browser（浏览器 Worker）</option>
                </select>
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">
                  详情页路径正则 (Sitemap / 列表→详情)
                </label>
                <input
                  v-model="sourceForm.articlePathRegex"
                  type="text"
                  placeholder="留空则按入口目录自动推导，如 ^/news/.+"
                />
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">单域名日配额上限</label>
                <input v-model.number="sourceForm.dailyLimit" type="number" min="1" max="5000" />
              </div>
              <div>
                <label class="block text-[12.5px] font-medium mb-1">单次巡检最多入库篇数</label>
                <input v-model.number="sourceForm.maxItemsPerRun" type="number" min="1" max="100" />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div>
                <label class="block text-[12.5px] font-medium mb-1">
                  自动灌入 <code>svc-rag</code> 知识库集合 ID（0 为不启用）
                </label>
                <input v-model.number="sourceForm.ragCollectionId" type="number" min="0" />
              </div>
              <div class="md:col-span-2">
                <label class="block text-[12.5px] font-medium mb-1">
                  声明式字段抽取规则 JSON (<code>[{"field","selector","attr","regex"}]</code>)
                </label>
                <input
                  v-model="sourceForm.extractRulesJson"
                  type="text"
                  placeholder='[{"field":"category","selector":".tag","attr":"text"}]'
                />
              </div>
            </div>

            <div class="flex items-center justify-between flex-wrap gap-3">
              <div class="flex items-center gap-4 text-[13px]">
                <label class="flex items-center gap-1.5 cursor-pointer">
                  <input v-model="sourceForm.respectRobots" type="checkbox" />
                  <span>遵守 <code>robots.txt</code></span>
                </label>
                <label class="flex items-center gap-1.5 cursor-pointer">
                  <input v-model="sourceForm.archiveImages" type="checkbox" />
                  <span>自动归档首图至 <code>svc-io</code></span>
                </label>
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">
                {{ editingSourceId ? "保存采集源变更" : "+ 创建采集源" }}
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">已配置采集源与流水线状态</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID / 名称</th>
                <th>模式 / 入口</th>
                <th>配额与生态联动</th>
                <th>最近巡检状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveSources.length">
                <td colspan="5" class="pf-muted text-center">
                  暂无资讯采集源，可在上方表单添加 RSS、Sitemap 或列表→详情采集规则
                </td>
              </tr>
              <tr v-for="s in effectiveSources" :key="s.id">
                <td>
                  <strong>#{{ s.id }} {{ s.name }}</strong>
                  <div class="pf-muted text-[11.5px]">
                    渲染: <code>{{ s.renderMode }}</code> ·
                    {{ s.respectRobots ? "遵守 robots.txt" : "跳过 robots" }}
                  </div>
                </td>
                <td>
                  <div>{{ kindLabel(s.kind) }}</div>
                  <div class="pf-muted text-[12px] break-all max-w-[320px]">
                    <code>{{ s.entryUrl }}</code>
                  </div>
                  <div v-if="s.articlePathRegex" class="text-[11.5px] pf-muted">
                    路径正则: <code>{{ s.articlePathRegex }}</code>
                  </div>
                </td>
                <td class="text-[12px]">
                  <div>日配额: {{ s.dailyLimit }} / 单次上限: {{ s.maxItemsPerRun }}</div>
                  <div v-if="s.ragCollectionId > 0" class="text-emerald-600 font-medium">
                    📚 自动入库 RAG #{{ s.ragCollectionId }}
                  </div>
                  <div v-if="s.etag" class="pf-muted text-[11px]">
                    ETag: <code>{{ s.etag }}</code>
                  </div>
                </td>
                <td>
                  <pf-badge :tone="statusTone(s.lastStatus)">{{ s.lastStatus }}</pf-badge>
                  <div class="pf-muted text-[11.5px] mt-1">{{ formatTime(s.lastRunAt) }}</div>
                  <div v-if="s.lastError" class="text-rose-600 text-[11.5px] max-w-[240px]">
                    {{ s.lastError }}
                  </div>
                </td>
                <td>
                  <div class="flex gap-1.5 flex-wrap">
                    <pf-button
                      size="sm"
                      variant="primary"
                      :disabled="busy"
                      @click="triggerSourceRun(s)"
                    >
                      ⚡ 立即巡检采集
                    </pf-button>
                    <pf-button size="sm" @click="loadSourceIntoForm(s)">编辑</pf-button>
                    <pf-button size="sm" variant="danger" @click="deleteSource(s)">
                      删除
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="effectiveQuotas.length" class="pf-card">
          <h4 class="m-0 mb-2 text-[14px] font-semibold">今日礼貌域名请求配额账本 (scout_quotas)</h4>
          <div class="flex flex-wrap gap-2">
            <pf-badge v-for="q in effectiveQuotas" :key="q.quotaKey">
              {{ q.quotaKey }} → {{ q.reqCount }} 次
            </pf-badge>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 情报资讯库（Intelligence Feed）                         -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'feed'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">已去重入库情报资讯流</h2>
              <div class="pf-muted text-[12.5px]">
                按 <code>(tenant_id, canonical_url)</code> 唯一去重，当前已同步至
                <code>svc-rag</code> 共 {{ ragSyncedCount }} 篇。
              </div>
            </div>
            <form class="flex gap-2 flex-wrap items-center" @submit.prevent="fetchItemsQuietly">
              <select v-model="feedFilter.sourceId" class="text-[13px]" @change="fetchItemsQuietly">
                <option value="">全部采集源</option>
                <option v-for="s in effectiveSources" :key="s.id" :value="String(s.id)">
                  #{{ s.id }} {{ s.name }}
                </option>
              </select>
              <input
                v-model="feedFilter.q"
                type="text"
                placeholder="检索标题或 Markdown 正文关键词..."
              />
              <pf-button type="submit" size="sm" variant="primary">🔍 检索</pf-button>
            </form>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>标题与规范化 URL</th>
                <th>来源</th>
                <th>RAG 知识库</th>
                <th>入库时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveItems.length">
                <td colspan="6" class="pf-muted text-center">
                  暂无资讯情报记录，请前往「单页提纯」或「资讯源与采集流水线」执行采集
                </td>
              </tr>
              <template v-for="it in effectiveItems" :key="it.id">
                <tr>
                  <td><strong>#{{ it.id }}</strong></td>
                  <td>
                    <div class="font-semibold">{{ it.title }}</div>
                    <div class="pf-muted text-[12px] break-all">
                      <a :href="it.canonicalUrl" target="_blank" rel="noopener noreferrer">
                        {{ it.canonicalUrl }}
                      </a>
                    </div>
                    <div v-if="it.summary" class="pf-muted text-[12px] mt-0.5">
                      {{ it.summary }}
                    </div>
                  </td>
                  <td class="text-[12.5px]">
                    <div>{{ it.sourceName || "单页提取" }}</div>
                    <div v-if="it.author" class="pf-muted text-[11.5px]">作者: {{ it.author }}</div>
                  </td>
                  <td>
                    <pf-badge :tone="it.ragSynced ? 'ok' : 'default'">
                      {{ it.ragSynced ? "✓ 已同步 svc-rag" : "本地入库" }}
                    </pf-badge>
                  </td>
                  <td class="text-[12px]">
                    <div>{{ formatTime(it.createdAt) }}</div>
                    <div v-if="it.publishedAt" class="pf-muted text-[11px]">
                      发布: {{ it.publishedAt }}
                    </div>
                  </td>
                  <td>
                    <div class="flex gap-1.5">
                      <pf-button size="sm" @click="toggleExpandItem(it.id)">
                        {{ expandedItemId === it.id ? "收起正文" : "展开阅读" }}
                      </pf-button>
                      <pf-button size="sm" variant="danger" @click="deleteItem(it)">
                        删除
                      </pf-button>
                    </div>
                  </td>
                </tr>
                <tr v-if="expandedItemId === it.id">
                  <td colspan="6" class="bg-slate-50 dark:bg-slate-900 p-3">
                    <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
                      <div class="md:col-span-2">
                        <div class="text-[12px] font-semibold mb-1">Clean Markdown 正文预览：</div>
                        <pre class="p-3 rounded bg-white dark:bg-slate-800 text-[12.5px] whitespace-pre-wrap max-h-[360px] overflow-y-auto">{{ it.markdown }}</pre>
                      </div>
                      <div class="flex flex-col gap-2">
                        <div>
                          <div class="text-[12px] font-semibold mb-1">提取结构化字段 (extractedJson)：</div>
                          <pre class="p-2.5 rounded bg-white dark:bg-slate-800 text-[12px] overflow-x-auto">{{ hasExtractedKeys(it.extracted) ? JSON.stringify(it.extracted, null, 2) : "{}" }}</pre>
                        </div>
                        <div v-if="(it.images || []).length">
                          <div class="text-[12px] font-semibold mb-1">
                            关联图片 ({{ it.images.length }})：
                          </div>
                          <ul class="m-0 pl-4 text-[12px]">
                            <li v-for="(img, idx) in it.images" :key="idx" class="break-all">
                              <a :href="img" target="_blank" rel="noopener noreferrer">{{ img }}</a>
                            </li>
                          </ul>
                        </div>
                      </div>
                    </div>
                  </td>
                </tr>
              </template>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: MCP 工具与可选浏览器 Worker 规范（Docs & MCP）           -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'docs'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">
            🤖 智能体网格 (`svc-mesh`) 自动注册 MCP 工具契约
          </h2>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            安装 <code>svc-scout</code> 后，<code>pctl sync</code> 会自动向全集群暴露以下 3 个受控 MCP 工具（遵循 OBO 租户隔离与最小 Scope 护栏）：
          </p>
          <pre class="p-3 rounded bg-slate-100 dark:bg-slate-800 text-[12.5px] overflow-x-auto">// 1. 即时提纯公开网页为 Clean Markdown + 八爪鱼式结构化字段
POST /api/mesh/tools/call
{
  "name": "scout.extract_url",
  "arguments": {
    "url": "https://blog.golang.org/go1.25",
    "renderMode": "auto",
    "saveItem": true
  }
}

// 2. 触发指定订阅源（RSS / Sitemap / 列表→详情）增量巡检并自动同步 svc-rag
POST /api/mesh/tools/call
{
  "name": "scout.run_source",
  "arguments": { "sourceId": 1 }
}

// 3. 检索当前租户已采集去重的行业资讯情报库
POST /api/mesh/tools/call
{
  "name": "scout.list_items",
  "arguments": { "q": "Agent Mesh", "perPage": 10 }
}</pre>
        </div>

        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">
            🌐 可选动态渲染沙箱桥接协议 (`SCOUT_BROWSER_URL`) 与合规红线
          </h2>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            默认情况下 <code>svc-scout</code> 以纯零 CGO 的 L1 条件 HTTP 引擎极速运行；当面向重度前端 SPA 页面时，可通过环境变量挂载独立的无状态浏览器渲染沙箱：
          </p>
          <pre class="p-3 rounded bg-slate-100 dark:bg-slate-800 text-[12.5px] overflow-x-auto">GET &lt;SCOUT_BROWSER_URL&gt;/render?url=https%3A%2F%2Fexample.com%2Fapp&amp;selector=%23app-loaded&amp;captureApi=%2Fapi%2Ffeed

// 标准响应契约 (JSON):
{
  "url": "https://example.com/app",
  "status": 200,
  "headers": { "content-type": "text/html; charset=utf-8" },
  "html": "&lt;!doctype html&gt;&lt;html&gt;...渲染后完整 DOM...&lt;/html&gt;",
  "capturedPackets": [
    { "endpoint": "/api/feed", "items": [{ "id": 101, "title": "..." }] }
  ]
}</pre>
          <pf-alert tone="warn" class="mt-3">
            <strong>严格合规护栏声明：</strong>
            无论是 L1 HTTP 还是 L2 Browser Worker，一旦检测到目标页面返回 Cloudflare Turnstile、reCAPTCHA、hCaptcha 或人机验证门禁，<code>svc-scout</code> 均立即终止请求（<code>blocked_by_challenge</code> / <code>human_or_official_feed_required</code>），通过 <code>svc-realtime</code> 推送告警并引导改用官方 RSS/Sitemap/API 或人工授权，绝不执行任何绕过、点击或破解动作。
          </pf-alert>
        </div>
      </div>
    </div>
  </div>
</template>
