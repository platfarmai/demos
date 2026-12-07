<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  capabilities: { type: Object, default: () => ({}) },
  sites: { type: Array, default: () => [] },
  deliveries: { type: Array, default: () => [] },
});

const tab = ref("sites");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const revealedToken = ref("");
const revealedSiteKey = ref("");
const snippetSite = ref(null);
const editingKey = ref("");

const deliveryList = ref([...(props.deliveries || [])]);
watch(
  () => props.deliveries,
  (val) => {
    deliveryList.value = [...(val || [])];
  }
);

const siteForm = reactive({
  siteKey: "",
  name: "",
  enabled: true,
  mode: "hub",
  originsText: "",
  relayHubUrl: "",
  relayIngestToken: "",
  indexnowEnabled: true,
  indexnowKey: "",
  indexnowKeyLocation: "",
  googleIndexingEnabled: false,
  googleSaJson: "",
  fbScrapeEnabled: false,
  ga4Enabled: false,
  ga4MeasurementId: "",
  ga4ApiSecret: "",
  googleAdsEnabled: false,
  googleAdsAccount: "",
  googleConversionAction: "",
  bingCapiEnabled: false,
  bingUetTagId: "",
  bingEndpoint: "",
  bingApiKey: "",
  fbCapiEnabled: false,
  fbPixelId: "",
  fbTestEventCode: "",
  fbAccessToken: "",
  adsMirrorEnabled: false,
  adsMirrorMode: "internal",
  adsMirrorUrl: "",
  adsPurchaseToken: "",
});

const urlPushForm = reactive({
  siteKey: props.sites?.[0]?.siteKey || "",
  action: "URL_UPDATED",
  urlsText: "",
  results: [],
});

const convTestForm = reactive({
  siteKey: props.sites?.[0]?.siteKey || "",
  event: "purchase",
  orderNo: `TEST-${Date.now().toString(36).toUpperCase()}`,
  value: 29.99,
  currency: "USD",
  gclid: "",
  msclkid: "",
  fbclid: "",
  email: "",
  phone: "",
  pageUrl: "",
  results: [],
});

const filter = reactive({
  siteKey: "",
  kind: "",
  channel: "",
  status: "",
});

watch(
  () => props.sites,
  (list) => {
    if (list?.length) {
      if (!urlPushForm.siteKey) urlPushForm.siteKey = list[0].siteKey;
      if (!convTestForm.siteKey) convTestForm.siteKey = list[0].siteKey;
    }
  },
  { immediate: true }
);

const totalQueued = computed(() =>
  props.sites.reduce((acc, s) => acc + (s.queuedCount || 0), 0)
);
const totalSuccess = computed(() =>
  props.sites.reduce((acc, s) => acc + (s.successCount || 0), 0)
);
const totalFailed = computed(() =>
  props.sites.reduce((acc, s) => acc + (s.failedCount || 0), 0)
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 6000);
}

function reloadAll() {
  router.reload({ only: ["capabilities", "sites", "deliveries"] });
}

function resetSiteForm() {
  editingKey.value = "";
  siteForm.siteKey = "";
  siteForm.name = "";
  siteForm.enabled = true;
  siteForm.mode = "hub";
  siteForm.originsText = "";
  siteForm.relayHubUrl = "";
  siteForm.relayIngestToken = "";
  siteForm.indexnowEnabled = true;
  siteForm.indexnowKey = "";
  siteForm.indexnowKeyLocation = "";
  siteForm.googleIndexingEnabled = false;
  siteForm.googleSaJson = "";
  siteForm.fbScrapeEnabled = false;
  siteForm.ga4Enabled = false;
  siteForm.ga4MeasurementId = "";
  siteForm.ga4ApiSecret = "";
  siteForm.googleAdsEnabled = false;
  siteForm.googleAdsAccount = "";
  siteForm.googleConversionAction = "";
  siteForm.bingCapiEnabled = false;
  siteForm.bingUetTagId = "";
  siteForm.bingEndpoint = "";
  siteForm.bingApiKey = "";
  siteForm.fbCapiEnabled = false;
  siteForm.fbPixelId = "";
  siteForm.fbTestEventCode = "";
  siteForm.fbAccessToken = "";
  siteForm.adsMirrorEnabled = false;
  siteForm.adsMirrorMode = "internal";
  siteForm.adsMirrorUrl = "";
  siteForm.adsPurchaseToken = "";
}

function loadSiteForEdit(s) {
  editingKey.value = s.siteKey;
  siteForm.siteKey = s.siteKey;
  siteForm.name = s.name || "";
  siteForm.enabled = Boolean(s.enabled);
  siteForm.mode = s.mode || "hub";
  siteForm.originsText = (s.origins || []).join(", ");
  siteForm.relayHubUrl = s.relayHubUrl || "";
  siteForm.relayIngestToken = "";
  siteForm.indexnowEnabled = Boolean(s.indexnowEnabled);
  siteForm.indexnowKey = s.indexnowKey || "";
  siteForm.indexnowKeyLocation = s.indexnowKeyLocation || "";
  siteForm.googleIndexingEnabled = Boolean(s.googleIndexingEnabled);
  siteForm.googleSaJson = "";
  siteForm.fbScrapeEnabled = Boolean(s.fbScrapeEnabled);
  siteForm.ga4Enabled = Boolean(s.ga4Enabled);
  siteForm.ga4MeasurementId = s.ga4MeasurementId || "";
  siteForm.ga4ApiSecret = "";
  siteForm.googleAdsEnabled = Boolean(s.googleAdsEnabled);
  siteForm.googleAdsAccount = s.googleAdsAccount || "";
  siteForm.googleConversionAction = s.googleConversionAction || "";
  siteForm.bingCapiEnabled = Boolean(s.bingCapiEnabled);
  siteForm.bingUetTagId = s.bingUetTagId || "";
  siteForm.bingEndpoint = s.bingEndpoint || "";
  siteForm.bingApiKey = "";
  siteForm.fbCapiEnabled = Boolean(s.fbCapiEnabled);
  siteForm.fbPixelId = s.fbPixelId || "";
  siteForm.fbTestEventCode = s.fbTestEventCode || "";
  siteForm.fbAccessToken = "";
  siteForm.adsMirrorEnabled = Boolean(s.adsMirrorEnabled);
  siteForm.adsMirrorMode = s.adsMirrorMode || "internal";
  siteForm.adsMirrorUrl = s.adsMirrorUrl || "";
  siteForm.adsPurchaseToken = "";
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function saveSite() {
  if (!siteForm.siteKey.trim() || !siteForm.name.trim()) {
    errorMsg.value = "请填写站点标识 (siteKey) 与站点名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const origins = siteForm.originsText
      .split(/[\n,]+/)
      .map((x) => x.trim())
      .filter(Boolean);
    const payload = {
      siteKey: siteForm.siteKey.trim(),
      name: siteForm.name.trim(),
      enabled: siteForm.enabled,
      mode: siteForm.mode,
      origins,
      relayHubUrl: siteForm.relayHubUrl.trim(),
      indexnowEnabled: siteForm.indexnowEnabled,
      indexnowKey: siteForm.indexnowKey.trim(),
      indexnowKeyLocation: siteForm.indexnowKeyLocation.trim(),
      googleIndexingEnabled: siteForm.googleIndexingEnabled,
      fbScrapeEnabled: siteForm.fbScrapeEnabled,
      ga4Enabled: siteForm.ga4Enabled,
      ga4MeasurementId: siteForm.ga4MeasurementId.trim(),
      googleAdsEnabled: siteForm.googleAdsEnabled,
      googleAdsAccount: siteForm.googleAdsAccount.trim(),
      googleConversionAction: siteForm.googleConversionAction.trim(),
      bingCapiEnabled: siteForm.bingCapiEnabled,
      bingUetTagId: siteForm.bingUetTagId.trim(),
      bingEndpoint: siteForm.bingEndpoint.trim(),
      fbCapiEnabled: siteForm.fbCapiEnabled,
      fbPixelId: siteForm.fbPixelId.trim(),
      fbTestEventCode: siteForm.fbTestEventCode.trim(),
      adsMirrorEnabled: siteForm.adsMirrorEnabled,
      adsMirrorMode: siteForm.adsMirrorMode,
      adsMirrorUrl: siteForm.adsMirrorUrl.trim(),
    };
    // Only send secret fields when non-empty on edit so existing vault secrets are preserved
    if (!editingKey.value || siteForm.relayIngestToken.trim()) {
      if (siteForm.relayIngestToken.trim()) payload.relayIngestToken = siteForm.relayIngestToken.trim();
    }
    if (siteForm.googleSaJson.trim()) payload.googleSaJson = siteForm.googleSaJson.trim();
    if (siteForm.ga4ApiSecret.trim()) payload.ga4ApiSecret = siteForm.ga4ApiSecret.trim();
    if (siteForm.bingApiKey.trim()) payload.bingApiKey = siteForm.bingApiKey.trim();
    if (siteForm.fbAccessToken.trim()) payload.fbAccessToken = siteForm.fbAccessToken.trim();
    if (siteForm.adsPurchaseToken.trim()) payload.adsPurchaseToken = siteForm.adsPurchaseToken.trim();

    const isEdit = Boolean(editingKey.value);
    const url = isEdit
      ? `/api/seo/sites/${encodeURIComponent(editingKey.value)}`
      : "/api/seo/sites";
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);

    if (data.ingestToken) {
      revealedToken.value = data.ingestToken;
      revealedSiteKey.value = data.site?.siteKey || siteForm.siteKey;
    }
    flashOk(isEdit ? `站点 ${siteForm.siteKey} 配置已更新` : `站点 ${siteForm.siteKey} 已创建`);
    resetSiteForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function rotateSiteToken(s) {
  if (!confirm(`确定为站点「${s.siteKey}」轮换新的 pfseo_ 上报令牌？旧令牌将立即失效。`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/seo/sites/${encodeURIComponent(s.siteKey)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ rotateToken: true }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.ingestToken) {
      revealedToken.value = data.ingestToken;
      revealedSiteKey.value = s.siteKey;
    }
    flashOk(`已为站点 ${s.siteKey} 签发新令牌（仅本次显示，请立即复制）`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteSite(s) {
  if (!confirm(`确定删除站点「${s.name} (${s.siteKey})」及其投递记录与加密凭证？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/seo/sites/${encodeURIComponent(s.siteKey)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除站点 ${s.siteKey}`);
    if (snippetSite.value?.siteKey === s.siteKey) snippetSite.value = null;
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitURLPush() {
  if (!urlPushForm.siteKey) {
    errorMsg.value = "请选择目标站点";
    return;
  }
  const urls = urlPushForm.urlsText
    .split(/\r?\n/)
    .map((u) => u.trim())
    .filter(Boolean);
  if (!urls.length) {
    errorMsg.value = "请粘贴至少 1 条完整的 http(s):// URL";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/seo/urls", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        site_key: urlPushForm.siteKey,
        action: urlPushForm.action,
        urls,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    urlPushForm.results = data.deliveries || [];
    flashOk(`已推送 ${urls.length} 条 URL，生成 ${data.enqueued || 0} 条渠道投递任务`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitConversionTest() {
  if (!convTestForm.siteKey || !convTestForm.event.trim()) {
    errorMsg.value = "请选择站点并填写转化事件名";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/seo/conversions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        site_key: convTestForm.siteKey,
        event: convTestForm.event.trim(),
        order_no: convTestForm.orderNo.trim(),
        value: Number(convTestForm.value) || 0,
        currency: convTestForm.currency.trim() || "USD",
        gclid: convTestForm.gclid.trim(),
        msclkid: convTestForm.msclkid.trim(),
        fbclid: convTestForm.fbclid.trim(),
        email: convTestForm.email.trim(),
        phone: convTestForm.phone.trim(),
        page_url: convTestForm.pageUrl.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    convTestForm.results = data.deliveries || [];
    convTestForm.email = "";
    convTestForm.phone = "";
    convTestForm.orderNo = `TEST-${Date.now().toString(36).toUpperCase()}`;
    flashOk(`测试转化已上报 (eventId: ${data.eventId})，触发 ${data.enqueued || 0} 条渠道回传`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function fetchDeliveries() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = new URLSearchParams();
    if (filter.siteKey) q.set("site_key", filter.siteKey);
    if (filter.kind) q.set("kind", filter.kind);
    if (filter.channel) q.set("channel", filter.channel);
    if (filter.status) q.set("status", filter.status);
    q.set("limit", "100");
    const res = await fetch(`/api/seo/deliveries?${q.toString()}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    deliveryList.value = data.deliveries || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function runQueueNow() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/seo/deliveries/run?force=1", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ force: true, limit: 80 }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`队列执行完成：处理 ${data.processed} 条（成功 ${data.succeeded} / 待重试 ${data.retried} / 失败 ${data.failed}）`);
    await fetchDeliveries();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function retrySingle(d) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/seo/deliveries/${d.id}/retry`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`投递 #${d.id} (${d.channel}) 重试结果：${data.delivery?.status} (HTTP ${data.delivery?.httpStatus || 0})`);
    await fetchDeliveries();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function copyText(txt, label = "内容") {
  try {
    await navigator.clipboard.writeText(txt);
    flashOk(`${label}已复制到剪贴板`);
  } catch {
    errorMsg.value = "复制失败，请手动选中复制";
  }
}

function statusTone(st) {
  switch (st) {
    case "success":
      return "ok";
    case "queued":
    case "retry":
      return "warn";
    case "failed":
      return "danger";
    default:
      return "default";
  }
}

function buildScriptSnippet(s) {
  const origin = typeof window !== "undefined" ? window.location.origin : "https://your-gateway.example.com";
  return `<!-- 1. 免屏蔽归因 + 客户步序与真实停留时长探针 (${s.siteKey}) -->
<script src="${origin}/api/seo/public/init.js" defer><\/script>
<script>
  // 自动采集 page_view / SPA 跳页 / page_exit(活跃 dwell_ms + scroll_pct)
  // 业务漏斗动作埋点：自动附带 step_seq 与 dwell_ms_since_enter
  // window.pfSeo?.step('add_to_cart', { sku: 'POE2-DIV', value: 19.9, currency: 'USD' });
  // 下单时提取全平台点击标识 (gclid/msclkid/fbclid/fbp/fbc/utm/session_id)：
  // const attr = window.pfSeo?.getAttribution();
<\/script>`;
}

function buildCurlSnippet(s) {
  const origin = typeof window !== "undefined" ? window.location.origin : "https://your-gateway.example.com";
  const host = s.primaryOrigin || s.origins?.[0] || "www.example.com";
  return `# A) 服务端订单成交转化回传 (零明文 PII 存储：email/phone 内存即刻 SHA-256)
curl -X POST "${origin}/api/seo/public/ingest" \\
  -H "Authorization: Bearer ${revealedSiteKey === s.siteKey && revealedToken ? revealedToken : (s.ingestTokenPrefix || "pfseo_xxxx") + "..."}" \\
  -H "Content-Type: application/json" \\
  -d '{
    "kind": "conversion",
    "event": "purchase",
    "order_no": "ORD-20261207-001",
    "value": 49.90,
    "currency": "USD",
    "gclid": "Cj0KCQiA...",
    "email": "buyer@gmail.com",
    "page_url": "https://${host}/checkout/success"
  }'

# B) 新商品/文章发布即时推送 Google + Bing IndexNow + FB 分享卡片刷新
curl -X POST "${origin}/api/seo/public/ingest" \\
  -H "Authorization: Bearer ${revealedSiteKey === s.siteKey && revealedToken ? revealedToken : (s.ingestTokenPrefix || "pfseo_xxxx") + "..."}" \\
  -H "Content-Type: application/json" \\
  -d '{
    "kind": "url",
    "action": "URL_UPDATED",
    "urls": ["https://${host}/products/new-item"]
  }'`;
}

function enabledChannelsSummary(s) {
  if (s.mode === "relay") {
    return [`Relay → ${s.relayHubUrl || "未填中心地址"}`];
  }
  const list = [];
  if (s.indexnowEnabled) list.push("IndexNow");
  if (s.googleIndexingEnabled) list.push("Google收录");
  if (s.fbScrapeEnabled) list.push("FB预热");
  if (s.ga4Enabled) list.push("GA4 MP");
  if (s.googleAdsEnabled) list.push("Google Ads");
  if (s.bingCapiEnabled) list.push("Bing UET");
  if (s.fbCapiEnabled) list.push("Meta CAPI");
  if (s.adsMirrorEnabled) list.push(`svc-ads(${s.adsMirrorMode})`);
  return list;
}
</script>

<template>
  <div>
    <pf-topbar title="SEO 收录推送 & 多平台转化回传中心 (svc-seo)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- One-Time Ingest Token Reveal Banner -->
      <pf-alert v-if="revealedToken" tone="warn" class="mb-4">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <div>
            <strong>站点 <code>{{ revealedSiteKey }}</code> 专属上报令牌（仅显示一次，数据库仅保存 SHA-256 哈希）：</strong>
            <code class="ml-2 px-2 py-0.5 rounded bg-black/10 select-all">{{ revealedToken }}</code>
          </div>
          <div class="flex gap-2">
            <pf-button size="sm" variant="primary" @click="copyText(revealedToken, '上报令牌')">复制令牌</pf-button>
            <pf-button size="sm" @click="revealedToken = ''">我已保存，关闭</pf-button>
          </div>
        </div>
      </pf-alert>

      <!-- Summary Cards -->
      <div class="grid grid-cols-2 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">管理站点数 (租户 #{{ auth.tenantId || 1 }})</div>
          <div class="text-[22px] font-bold">{{ sites.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">投递成功 (Success)</div>
          <div class="text-[22px] font-bold text-emerald-600">{{ totalSuccess }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">排队 / 待重试 (Queued)</div>
          <div class="text-[22px] font-bold text-amber-600">{{ totalQueued }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">失败需排查 (Failed)</div>
          <div class="text-[22px] font-bold text-rose-600">{{ totalFailed }}</div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button :variant="tab === 'sites' ? 'primary' : 'default'" size="sm" @click="tab = 'sites'">
          1. 站点与渠道配置 ({{ sites.length }})
        </pf-button>
        <pf-button :variant="tab === 'push' ? 'primary' : 'default'" size="sm" @click="tab = 'push'">
          2. URL 收录与转化测试上报
        </pf-button>
        <pf-button
          :variant="tab === 'deliveries' ? 'primary' : 'default'"
          size="sm"
          @click="
            tab = 'deliveries';
            fetchDeliveries();
          "
        >
          3. 投递队列与重试记录 ({{ deliveryList.length }})
        </pf-button>
      </div>

      <!-- TAB 1: Sites & Channel Configuration -->
      <div v-if="tab === 'sites'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <h3 class="m-0 text-[15px] font-semibold">
              {{ editingKey ? `编辑站点：${editingKey}` : "新建站点与回传渠道" }}
            </h3>
            <div class="flex items-center gap-2 text-[12px] pf-muted">
              <span>所有密钥统一加密存入 <code>svc-config</code> 命名空间 <code>svc-seo</code>，零明文落库</span>
              <pf-button v-if="editingKey" size="sm" @click="resetSiteForm">取消编辑</pf-button>
            </div>
          </div>

          <form class="pf-form" @submit.prevent="saveSite">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>站点标识 (siteKey)</label>
                <input v-model="siteForm.siteKey" :disabled="Boolean(editingKey)" placeholder="如 clearfell 或 mmom" />
              </div>
              <div class="pf-field">
                <label>站点名称</label>
                <input v-model="siteForm.name" placeholder="如 Clearfell 主站" />
              </div>
              <div class="pf-field">
                <label>工作模式 (Hub vs Relay)</label>
                <select v-model="siteForm.mode">
                  <option value="hub">Hub 中心直推（直接分发 Google/Bing/FB/svc-ads）</option>
                  <option value="relay">Relay 业务站转发（加密汇聚至中心如 ads.mmom.com）</option>
                </select>
              </div>
              <div class="pf-field">
                <label>允许的浏览器域名 (Origins)</label>
                <input v-model="siteForm.originsText" placeholder="www.clearfell.gg, clearfell.gg" />
              </div>
            </div>

            <!-- Relay Mode Panel -->
            <div v-if="siteForm.mode === 'relay'" class="mt-3 p-3 rounded border">
              <div class="font-semibold text-[13.5px] mb-2">Relay 转发至中心配置（业务站仅需填此两项，无需持有各广告平台密钥）</div>
              <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
                <div class="pf-field">
                  <label>中心 Hub 地址 (relayHubUrl)</label>
                  <input v-model="siteForm.relayHubUrl" placeholder="https://ads.mmom.com/api/seo" />
                </div>
                <div class="pf-field">
                  <label>中心站点 Ingest Token (加密存储，留空保持不变)</label>
                  <input type="password" v-model="siteForm.relayIngestToken" placeholder="pfseo_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" />
                </div>
              </div>
            </div>

            <!-- Hub Mode Panels -->
            <div v-else class="mt-3 grid grid-cols-1 md:grid-cols-2 gap-3">
              <!-- URL Push Channels -->
              <div class="p-3 rounded border">
                <div class="font-semibold text-[13.5px] mb-2">A. SEO URL 收录推送 & 社媒卡片预热</div>
                <div class="flex flex-wrap gap-4 mb-2 text-[13px]">
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.indexnowEnabled" />
                    Bing / Yandex IndexNow
                  </label>
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.googleIndexingEnabled" />
                    Google Indexing / Sitemap
                  </label>
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.fbScrapeEnabled" />
                    Facebook OG Scrape
                  </label>
                </div>
                <div class="grid grid-cols-1 gap-2">
                  <div v-if="siteForm.indexnowEnabled" class="pf-field">
                    <label>IndexNow Key（留空自动生成并托管于 /api/seo/public/indexnow/&lt;key&gt;.txt）</label>
                    <input v-model="siteForm.indexnowKey" placeholder="自动生成 32 位校验密钥" />
                  </div>
                  <div v-if="siteForm.googleIndexingEnabled || siteForm.googleAdsEnabled" class="pf-field">
                    <label>Google Service Account JSON（加密存储，编辑时留空保持原密钥）</label>
                    <textarea
                      v-model="siteForm.googleSaJson"
                      rows="2"
                      placeholder='{"client_email":"...@....iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\n..."}'
                    ></textarea>
                  </div>
                </div>
              </div>

              <!-- Multi-Platform CAPI Channels -->
              <div class="p-3 rounded border">
                <div class="font-semibold text-[13.5px] mb-2">B. 多平台广告服务端转化回传 (CAPI)</div>
                <div class="flex flex-wrap gap-4 mb-2 text-[13px]">
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.ga4Enabled" />
                    GA4 MP
                  </label>
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.googleAdsEnabled" />
                    Google Ads DM
                  </label>
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.bingCapiEnabled" />
                    Bing UET CAPI
                  </label>
                  <label class="flex items-center gap-1.5 cursor-pointer">
                    <input type="checkbox" v-model="siteForm.fbCapiEnabled" />
                    Meta / FB CAPI
                  </label>
                </div>

                <div v-if="siteForm.ga4Enabled" class="grid grid-cols-2 gap-2 mb-2">
                  <div class="pf-field">
                    <label>GA4 Measurement ID</label>
                    <input v-model="siteForm.ga4MeasurementId" placeholder="G-XXXXXXXXXX" />
                  </div>
                  <div class="pf-field">
                    <label>GA4 API Secret (加密)</label>
                    <input type="password" v-model="siteForm.ga4ApiSecret" placeholder="留空不修改" />
                  </div>
                </div>

                <div v-if="siteForm.googleAdsEnabled" class="grid grid-cols-2 gap-2 mb-2">
                  <div class="pf-field">
                    <label>Google Ads Account ID</label>
                    <input v-model="siteForm.googleAdsAccount" placeholder="1234567890" />
                  </div>
                  <div class="pf-field">
                    <label>Conversion Action ID</label>
                    <input v-model="siteForm.googleConversionAction" placeholder="789012345" />
                  </div>
                </div>

                <div v-if="siteForm.bingCapiEnabled" class="grid grid-cols-2 gap-2 mb-2">
                  <div class="pf-field">
                    <label>Bing UET Tag ID</label>
                    <input v-model="siteForm.bingUetTagId" placeholder="187001234" />
                  </div>
                  <div class="pf-field">
                    <label>自定义 Bing CAPI 端点 (可选)</label>
                    <input v-model="siteForm.bingEndpoint" placeholder="默认 https://bat.bing.com/action/0" />
                  </div>
                </div>

                <div v-if="siteForm.fbCapiEnabled || siteForm.fbScrapeEnabled" class="grid grid-cols-3 gap-2">
                  <div v-if="siteForm.fbCapiEnabled" class="pf-field">
                    <label>Meta Pixel ID</label>
                    <input v-model="siteForm.fbPixelId" placeholder="123456789012345" />
                  </div>
                  <div class="pf-field">
                    <label>Meta Access Token (加密)</label>
                    <input type="password" v-model="siteForm.fbAccessToken" placeholder="EAAB..." />
                  </div>
                  <div v-if="siteForm.fbCapiEnabled" class="pf-field">
                    <label>Test Event Code (可选)</label>
                    <input v-model="siteForm.fbTestEventCode" placeholder="TEST12345" />
                  </div>
                </div>
              </div>

              <!-- svc-ads Mirror Panel -->
              <div class="p-3 rounded border md:col-span-2">
                <div class="flex items-center justify-between flex-wrap gap-2">
                  <label class="flex items-center gap-2 font-semibold text-[13.5px] cursor-pointer">
                    <input type="checkbox" v-model="siteForm.adsMirrorEnabled" />
                    C. 旁路同步至 svc-ads（如 ads.mmom.com 漏斗、客户步序/停留时长与订单归因，自动隔离非 Google click_id 防误标 gclid）
                  </label>
                </div>
                <div v-if="siteForm.adsMirrorEnabled" class="grid grid-cols-1 md:grid-cols-3 gap-3 mt-2">
                  <div class="pf-field">
                    <label>同步连接方式</label>
                    <select v-model="siteForm.adsMirrorMode">
                      <option value="internal">同集群内网直连 (http://svc-ads:8080/api/ads)</option>
                      <option value="external">跨机房公网 HTTPS (如 https://ads.mmom.com/api/ads)</option>
                    </select>
                  </div>
                  <div v-if="siteForm.adsMirrorMode === 'external'" class="pf-field">
                    <label>外部 svc-ads 地址 (adsMirrorUrl)</label>
                    <input v-model="siteForm.adsMirrorUrl" placeholder="https://ads.mmom.com/api/ads" />
                  </div>
                  <div class="pf-field">
                    <label>svc-ads Purchase Token (加密存储)</label>
                    <input type="password" v-model="siteForm.adsPurchaseToken" placeholder="对应 ads_sites 的 purchase_token" />
                  </div>
                </div>
              </div>
            </div>

            <div class="mt-3 flex items-center gap-3">
              <label class="flex items-center gap-1.5 text-[13px] cursor-pointer">
                <input type="checkbox" v-model="siteForm.enabled" />
                启用站点
              </label>
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
                {{ editingKey ? "保存站点配置" : "创建站点并生成令牌" }}
              </pf-button>
            </div>
          </form>
        </div>

        <!-- Snippet Drawer -->
        <div v-if="snippetSite" class="pf-card">
          <div class="flex items-center justify-between mb-2 flex-wrap gap-2">
            <h3 class="m-0 text-[15px] font-semibold">
              站点 <code>{{ snippetSite.siteKey }}</code> 前端探针与服务端上报接入代码
            </h3>
            <pf-button size="sm" @click="snippetSite = null">收起代码</pf-button>
          </div>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div>
              <div class="flex items-center justify-between mb-1">
                <span class="text-[12.5px] font-semibold">1. 浏览器免屏蔽归因 + 步序停留探针 (&lt;head&gt;)</span>
                <pf-button size="sm" @click="copyText(buildScriptSnippet(snippetSite), '前端探针代码')">复制 HTML</pf-button>
              </div>
              <pre class="p-2.5 rounded bg-black/5 text-[11.5px] overflow-x-auto">{{ buildScriptSnippet(snippetSite) }}</pre>
            </div>
            <div>
              <div class="flex items-center justify-between mb-1">
                <span class="text-[12.5px] font-semibold">2. 服务端订单转化 & URL 收录推送 (cURL)</span>
                <pf-button size="sm" @click="copyText(buildCurlSnippet(snippetSite), 'cURL 示例')">复制 cURL</pf-button>
              </div>
              <pre class="p-2.5 rounded bg-black/5 text-[11.5px] overflow-x-auto">{{ buildCurlSnippet(snippetSite) }}</pre>
            </div>
          </div>
        </div>

        <!-- Sites Table -->
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">已配置站点列表</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>站点</th>
                <th>模式</th>
                <th>绑定域名 / IndexNow 校验文件</th>
                <th>已启用渠道 & 密钥状态</th>
                <th>成功 / 排队 / 失败</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!sites.length">
                <td colspan="6" class="pf-muted text-center">暂无站点，请在上方创建第一个站点</td>
              </tr>
              <tr v-for="s in sites" :key="s.id">
                <td>
                  <div class="flex items-center gap-1.5">
                    <strong>{{ s.name }}</strong>
                    <pf-badge :tone="s.enabled ? 'ok' : 'danger'">{{ s.enabled ? "启用" : "停用" }}</pf-badge>
                  </div>
                  <div class="pf-muted text-[12px]">
                    <code>{{ s.siteKey }}</code> · Token: <code>{{ s.ingestTokenPrefix }}...</code>
                  </div>
                </td>
                <td>
                  <pf-badge :tone="s.mode === 'relay' ? 'warn' : 'ok'">
                    {{ s.mode === "relay" ? "Relay 转发" : "Hub 中心" }}
                  </pf-badge>
                </td>
                <td class="text-[12px]">
                  <div v-if="s.origins?.length">{{ s.origins.join(", ") }}</div>
                  <div v-else class="pf-muted">未绑定浏览器域名</div>
                  <div v-if="s.indexnowEnabled && s.indexnowKey" class="pf-muted mt-0.5">
                    IndexNow:
                    <a :href="`/api/seo/public/indexnow/${s.indexnowKey}.txt`" target="_blank">
                      <code>{{ s.indexnowKey.slice(0, 10) }}...txt</code>
                    </a>
                  </div>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1">
                    <pf-badge v-for="ch in enabledChannelsSummary(s)" :key="ch" tone="ok">{{ ch }}</pf-badge>
                    <span v-if="!enabledChannelsSummary(s).length" class="pf-muted text-[12px]">未启用下游渠道</span>
                  </div>
                  <div class="pf-muted text-[11px] mt-1">
                    密钥：
                    <span v-if="s.googleSaSet">GoogleSA✓ </span>
                    <span v-if="s.ga4ApiSecretSet">GA4✓ </span>
                    <span v-if="s.fbAccessTokenSet">FB✓ </span>
                    <span v-if="s.bingApiKeySet">Bing✓ </span>
                    <span v-if="s.relayIngestTokenSet">RelayToken✓ </span>
                    <span v-if="s.adsPurchaseTokenSet">AdsToken✓</span>
                  </div>
                </td>
                <td class="text-[12.5px]">
                  <span class="text-emerald-600 font-semibold">{{ s.successCount || 0 }}</span> /
                  <span class="text-amber-600">{{ s.queuedCount || 0 }}</span> /
                  <span class="text-rose-600">{{ s.failedCount || 0 }}</span>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1.5">
                    <pf-button size="sm" @click="snippetSite = s">接入代码</pf-button>
                    <pf-button size="sm" @click="loadSiteForEdit(s)">编辑</pf-button>
                    <pf-button size="sm" @click="rotateSiteToken(s)">轮换Token</pf-button>
                    <pf-button size="sm" variant="danger" :disabled="busy" @click="deleteSite(s)">删除</pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- TAB 2: URL Indexing Push & Conversion Test -->
      <div v-else-if="tab === 'push'" class="grid grid-cols-1 md:grid-cols-2 gap-4">
        <!-- Left: URL Push -->
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">URL 批量收录推送 & 社媒卡片预热</h3>
          <form class="pf-form" @submit.prevent="submitURLPush">
            <div class="grid grid-cols-2 gap-3 mb-3">
              <div class="pf-field">
                <label>目标站点</label>
                <select v-model="urlPushForm.siteKey">
                  <option v-for="s in sites" :key="s.siteKey" :value="s.siteKey">
                    {{ s.name }} ({{ s.siteKey }} · {{ s.mode }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>推送动作</label>
                <select v-model="urlPushForm.action">
                  <option value="URL_UPDATED">URL_UPDATED（新增/更新收录 + FB 刷新）</option>
                  <option value="URL_DELETED">URL_DELETED（删除死链通知）</option>
                  <option value="SITEMAP_PING">SITEMAP_PING（提交 Sitemap 至 Google）</option>
                </select>
              </div>
            </div>
            <div class="pf-field mb-3">
              <label>URL 列表（每行 1 条，单次支持 1~50 条）</label>
              <textarea
                v-model="urlPushForm.urlsText"
                rows="6"
                placeholder="https://www.clearfell.gg/poe2/currency&#10;https://www.clearfell.gg/diablo-4/gold"
              ></textarea>
            </div>
            <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
              立即推送收录
            </pf-button>
          </form>

          <div v-if="urlPushForm.results.length" class="mt-4">
            <div class="text-[13px] font-semibold mb-2">本次推送渠道回执：</div>
            <table class="pf-table">
              <thead>
                <tr>
                  <th>渠道</th>
                  <th>状态</th>
                  <th>HTTP</th>
                  <th>回执说明</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="r in urlPushForm.results" :key="r.id">
                  <td><code>{{ r.channel }}</code></td>
                  <td><pf-badge :tone="statusTone(r.status)">{{ r.status }}</pf-badge></td>
                  <td>{{ r.httpStatus || "-" }}</td>
                  <td class="text-[12px]">{{ r.note || "-" }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Right: Conversion Test -->
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">多平台服务端转化 CAPI 测试上报</h3>
          <form class="pf-form" @submit.prevent="submitConversionTest">
            <div class="grid grid-cols-2 gap-3 mb-2">
              <div class="pf-field">
                <label>目标站点</label>
                <select v-model="convTestForm.siteKey">
                  <option v-for="s in sites" :key="s.siteKey" :value="s.siteKey">
                    {{ s.name }} ({{ s.siteKey }} · {{ s.mode }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>标准事件名</label>
                <select v-model="convTestForm.event">
                  <option value="purchase">purchase (Purchase 成交)</option>
                  <option value="begin_checkout">begin_checkout (发起结账)</option>
                  <option value="add_to_cart">add_to_cart (加入购物车)</option>
                  <option value="sign_up">sign_up (注册成功)</option>
                  <option value="lead">lead (线索提交)</option>
                </select>
              </div>
              <div class="pf-field">
                <label>订单号 / 幂等单号 (order_no)</label>
                <input v-model="convTestForm.orderNo" placeholder="TEST-001" />
              </div>
              <div class="pf-field">
                <label>金额 & 币种</label>
                <div class="flex gap-2">
                  <input type="number" step="0.01" v-model="convTestForm.value" class="flex-1" />
                  <input v-model="convTestForm.currency" class="w-20" placeholder="USD" />
                </div>
              </div>
              <div class="pf-field">
                <label>Google gclid (可选)</label>
                <input v-model="convTestForm.gclid" placeholder="Cj0KCQiA..." />
              </div>
              <div class="pf-field">
                <label>Bing msclkid (可选)</label>
                <input v-model="convTestForm.msclkid" placeholder="f8a1b2c3..." />
              </div>
              <div class="pf-field">
                <label>Meta fbclid (自动合成 fbc)</label>
                <input v-model="convTestForm.fbclid" placeholder="IwAR0x..." />
              </div>
              <div class="pf-field">
                <label>落地页 URL (可选)</label>
                <input v-model="convTestForm.pageUrl" placeholder="https://www.example.com/checkout" />
              </div>
              <div class="pf-field">
                <label>测试邮箱（内存 SHA-256，绝不落库）</label>
                <input v-model="convTestForm.email" placeholder="buyer@gmail.com" />
              </div>
              <div class="pf-field">
                <label>测试手机号（内存 SHA-256，绝不落库）</label>
                <input v-model="convTestForm.phone" placeholder="+14155552671" />
              </div>
            </div>
            <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
              发送测试转化
            </pf-button>
          </form>

          <div v-if="convTestForm.results.length" class="mt-4">
            <div class="text-[13px] font-semibold mb-2">本次转化回传渠道回执：</div>
            <table class="pf-table">
              <thead>
                <tr>
                  <th>渠道</th>
                  <th>状态</th>
                  <th>HTTP</th>
                  <th>回执说明</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="r in convTestForm.results" :key="r.id">
                  <td><code>{{ r.channel }}</code></td>
                  <td><pf-badge :tone="statusTone(r.status)">{{ r.status }}</pf-badge></td>
                  <td>{{ r.httpStatus || "-" }}</td>
                  <td class="text-[12px]">{{ r.note || "-" }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <!-- TAB 3: Delivery Queue & Retry Logs -->
      <div v-else class="pf-card">
        <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
          <h3 class="m-0 text-[15px] font-semibold">投递队列与重试诊断记录</h3>
          <div class="flex items-center gap-2 flex-wrap">
            <select v-model="filter.siteKey" class="text-[13px] px-2 py-1 rounded border" @change="fetchDeliveries">
              <option value="">全部站点</option>
              <option v-for="s in sites" :key="s.siteKey" :value="s.siteKey">{{ s.siteKey }}</option>
            </select>
            <select v-model="filter.kind" class="text-[13px] px-2 py-1 rounded border" @change="fetchDeliveries">
              <option value="">全部类型</option>
              <option value="url">URL 收录/预热</option>
              <option value="conversion">转化回传 CAPI</option>
            </select>
            <select v-model="filter.channel" class="text-[13px] px-2 py-1 rounded border" @change="fetchDeliveries">
              <option value="">全部渠道</option>
              <option value="indexnow">indexnow</option>
              <option value="google_indexing">google_indexing</option>
              <option value="fb_scrape">fb_scrape</option>
              <option value="google_mp">google_mp</option>
              <option value="google_ads">google_ads</option>
              <option value="bing_capi">bing_capi</option>
              <option value="fb_capi">fb_capi</option>
              <option value="hub_relay">hub_relay</option>
              <option value="ads_mirror">ads_mirror</option>
            </select>
            <select v-model="filter.status" class="text-[13px] px-2 py-1 rounded border" @change="fetchDeliveries">
              <option value="">全部状态</option>
              <option value="success">success</option>
              <option value="queued">queued</option>
              <option value="retry">retry</option>
              <option value="failed">failed</option>
            </select>
            <pf-button size="sm" @click="fetchDeliveries" :disabled="busy">筛选</pf-button>
            <pf-button size="sm" variant="primary" @click="runQueueNow" :disabled="busy">立即执行队列</pf-button>
          </div>
        </div>

        <table class="pf-table">
          <thead>
            <tr>
              <th>ID</th>
              <th>站点 / 类型</th>
              <th>渠道</th>
              <th>事件 / 目标 URL / 单号</th>
              <th>状态 / 尝试</th>
              <th>HTTP & 诊断说明</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="!deliveryList.length">
              <td colspan="7" class="pf-muted text-center">暂无匹配的投递记录</td>
            </tr>
            <tr v-for="d in deliveryList" :key="d.id">
              <td><code>#{{ d.id }}</code></td>
              <td class="text-[12.5px]">
                <strong><code>{{ d.siteKey }}</code></strong>
                <div class="pf-muted">{{ d.kind }}</div>
              </td>
              <td><code>{{ d.channel }}</code></td>
              <td class="text-[12px]">
                <div><strong>{{ d.eventName }}</strong> <span v-if="d.orderNo" class="pf-muted">· {{ d.orderNo }}</span></div>
                <div v-if="d.targetUrl" class="pf-muted truncate max-w-[280px]">{{ d.targetUrl }}</div>
              </td>
              <td>
                <pf-badge :tone="statusTone(d.status)">{{ d.status }}</pf-badge>
                <span class="pf-muted text-[11.5px] ml-1">({{ d.attempts }}/{{ d.maxAttempts }})</span>
              </td>
              <td class="text-[12px]">
                <span v-if="d.httpStatus" class="font-semibold mr-1">[HTTP {{ d.httpStatus }}]</span>
                <span>{{ d.note || "-" }}</span>
              </td>
              <td>
                <pf-button size="sm" :disabled="busy" @click="retrySingle(d)">立即重试</pf-button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>
