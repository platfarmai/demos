<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  products: { type: Array, default: () => [] },
  reservations: { type: Array, default: () => [] },
  syncRules: { type: Array, default: () => [] },
  ioJobs: { type: Array, default: () => [] },
  runtimeConfig: { type: Object, default: () => ({}) },
});

const tab = ref("catalog");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const allVariants = computed(() => {
  const list = [];
  for (const p of props.products || []) {
    for (const v of p.variants || []) {
      list.push({
        ...v,
        productName: p.name,
        productSlug: p.slug,
        storeKey: p.storeKey,
        currency: p.currency,
        minAmount: p.minAmount,
        maxAmount: p.maxAmount,
        stepAmount: p.stepAmount,
      });
    }
  }
  return list;
});

const activeReservationsCount = computed(
  () => (props.reservations || []).filter((r) => r.status === "reserved").length
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5000);
}

function reloadAll() {
  router.reload({
    only: ["products", "reservations", "syncRules", "ioJobs", "runtimeConfig"],
  });
}

function formatCents(cents, currency = "USD") {
  const val = (Number(cents || 0) / 100).toFixed(2);
  return `${currency} ${val}`;
}

function formatTime(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function statusTone(st) {
  switch (st) {
    case "active":
    case "committed":
    case "succeeded":
      return "ok";
    case "reserved":
    case "pending":
    case "queued":
      return "warn";
    case "archived":
    case "released":
    case "expired":
    case "failed":
      return "danger";
    default:
      return "default";
  }
}

// ── Tab 1: Product & SKU Creation + Quick Lock/Stock Toggle ─────────

const productForm = reactive({
  storeKey: "default",
  slug: "",
  name: "",
  kind: "goods",
  currency: "USD",
  unitLabel: "Unit",
  unitShort: "u",
  minAmount: 1,
  maxAmount: 10000,
  stepAmount: 1,
  imageUrl: "",
  tiersText: "10:500, 50:1000",
});

function parseTiersText(text) {
  const raw = String(text || "").trim();
  if (!raw) return [];
  return raw
    .split(/[\n,;]+/)
    .map((part) => part.trim())
    .filter(Boolean)
    .map((part) => {
      const [m, bps] = part.split(":").map((s) => Number(s.trim()));
      return { minAmount: m, discountBps: bps };
    })
    .filter((t) => Number.isFinite(t.minAmount) && Number.isFinite(t.discountBps) && t.minAmount > 0 && t.discountBps > 0);
}

async function createProduct() {
  if (!productForm.name.trim()) {
    errorMsg.value = "请填写商品名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/products", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        storeKey: productForm.storeKey.trim() || "default",
        slug: productForm.slug.trim(),
        name: productForm.name.trim(),
        kind: productForm.kind,
        currency: productForm.currency.trim() || "USD",
        unitLabel: productForm.unitLabel.trim() || "Unit",
        unitShort: productForm.unitShort.trim() || "u",
        minAmount: Number(productForm.minAmount) || 1,
        maxAmount: Number(productForm.maxAmount) || 10000,
        stepAmount: Number(productForm.stepAmount) || 1,
        imageUrl: productForm.imageUrl.trim(),
        tiers: parseTiersText(productForm.tiersText),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已创建商品 ${data.product?.name} (#${data.product?.id})`);
    productForm.slug = "";
    productForm.name = "";
    productForm.imageUrl = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

const variantForm = reactive({
  productId: "",
  skuKey: "",
  name: "",
  unitPriceDecimal: "0.285",
  available: 500,
  priceLocked: false,
});

async function createVariant() {
  const pid = Number(variantForm.productId);
  if (!pid) {
    errorMsg.value = "请选择所属商品";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/catalog/products/${pid}/variants`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        skuKey: variantForm.skuKey.trim(),
        name: variantForm.name.trim(),
        unitPriceDecimal: variantForm.unitPriceDecimal.trim(),
        available: Number(variantForm.available) || 0,
        priceLocked: Boolean(variantForm.priceLocked),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已新增 SKU ${data.variant?.skuKey} (${data.variant?.unitPriceDecimal})`);
    variantForm.skuKey = "";
    variantForm.name = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function togglePriceLock(v) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/catalog/variants/${v.id}`, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ priceLocked: !v.priceLocked }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`SKU ${v.skuKey} 锁价状态已更新为 ${!v.priceLocked ? "已锁定" : "跟随同步"}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Live Quote Tester, Verify, Reserve & Checkout ────────────

const quoteForm = reactive({
  variantId: "",
  amount: 20,
  channel: "sandbox",
});
const quoteResult = ref(null);
const verifyResult = ref(null);
const reserveResult = ref(null);

async function requestQuote() {
  const vid = Number(quoteForm.variantId || allVariants.value[0]?.id || 0);
  if (!vid) {
    errorMsg.value = "请先创建一个 SKU 后再进行锁价试算";
    return;
  }
  quoteForm.variantId = String(vid);
  busy.value = true;
  errorMsg.value = "";
  verifyResult.value = null;
  reserveResult.value = null;
  try {
    const res = await fetch("/api/catalog/public/quote", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        variantId: vid,
        amount: Number(quoteForm.amount) || 1,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    quoteResult.value = data;
    flashOk(`已签发限时防篡改锁价令牌 (${data.claims?.id})`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function verifyCurrentQuote() {
  if (!quoteResult.value?.quoteToken) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/public/quote/verify", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ quoteToken: quoteResult.value.quoteToken }),
    });
    const data = await res.json();
    verifyResult.value = data;
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk("HMAC-SHA256 签名核验通过，未过期且未被篡改");
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitReservation(withCheckout) {
  if (!quoteResult.value?.quoteToken) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const url = withCheckout ? "/api/catalog/checkout" : "/api/catalog/reservations";
    const res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        quoteToken: quoteResult.value.quoteToken,
        checkout: withCheckout,
        channel: withCheckout ? quoteForm.channel : "",
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    reserveResult.value = data;
    flashOk(
      withCheckout
        ? `已预占库存并创建收银单 ${data.payment?.orderNo || ""}`
        : `已原子预占库存 (预占单 #${data.reservation?.id})`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function releaseReservation(r) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/catalog/reservations/${r.id}/release`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`预占单 #${r.id} 已释放并回补库存 +${r.amount}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Sync Rules & Scout Ingest ────────────────────────────────

const ruleForm = reactive({
  storeKey: "default",
  sourceChannel: "svc-scout",
  priceAdjustBps: 500,
  defaultStock: 200,
  enabled: true,
});

async function saveSyncRule() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/sync-rules", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        storeKey: ruleForm.storeKey.trim() || "default",
        sourceChannel: ruleForm.sourceChannel.trim(),
        priceAdjustBps: Number(ruleForm.priceAdjustBps) || 0,
        defaultStock: Number(ruleForm.defaultStock) || 0,
        enabled: Boolean(ruleForm.enabled),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存同步规则 ${ruleForm.storeKey} / ${ruleForm.sourceChannel}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

const scoutForm = reactive({
  sourceId: "",
  storeKey: "default",
  sourceChannel: "svc-scout",
  archiveImages: true,
});

async function triggerScoutSync() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/sync/from-scout", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        sourceId: Number(scoutForm.sourceId) || 0,
        storeKey: scoutForm.storeKey.trim() || "default",
        sourceChannel: scoutForm.sourceChannel.trim() || "svc-scout",
        archiveImages: Boolean(scoutForm.archiveImages),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(
      `Scout 同步完成：新增商品 ${data.summary?.productsCreated || 0}，更新 SKU ${data.summary?.variantsUpdated || 0}`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: svc-io Batch Import / Export & Direct CSV Upsert ─────────

const ioExportForm = reactive({
  format: "xlsx",
  storeKey: "",
  filename: "catalog-items.xlsx",
});

async function submitIOExport() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/io/export", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        format: ioExportForm.format,
        storeKey: ioExportForm.storeKey.trim(),
        filename: ioExportForm.filename.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已向 svc-io 提交异步导出任务 #${data.ioTaskId}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

const batchCsvText = ref(
  "storeKey,slug,productName,kind,currency,skuKey,variantName,unitPriceDecimal,available\ndefault,cloud-credits,Cloud Compute Credits,digital,USD,tier-std,Standard Pack,0.285,500"
);

async function submitBatchCSV() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/catalog/io/batch-upsert", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ csv: batchCsvText.value }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(
      `批量导入成功：商品 +${data.summary?.productsCreated || 0}，SKU +${data.summary?.variantsCreated || 0} / 更新 ${data.summary?.variantsUpdated || 0}`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="商品目录、微元锁价与原子预占中心 (svc-catalog)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- KPI Summary -->
      <div class="grid grid-cols-1 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">在库商品 / SKU 数</div>
          <div class="text-[22px] font-bold">
            {{ products.length }} <span class="text-[14px] pf-muted">/ {{ allVariants.length }} SKU</span>
          </div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">生效中库存预占单</div>
          <div class="text-[22px] font-bold text-amber-600">{{ activeReservationsCount }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">锁价令牌 TTL / 默认加价</div>
          <div class="text-[18px] font-bold">
            {{ runtimeConfig.quoteTtlSeconds || 300 }}s · {{ runtimeConfig.defaultMarkupBps || 0 }} bps
          </div>
          <div class="pf-muted text-[11px]">配置来源: {{ runtimeConfig.source || "env" }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">同步规则 / IO 任务</div>
          <div class="text-[22px] font-bold">
            {{ syncRules.length }} <span class="text-[14px] pf-muted">/ {{ ioJobs.length }} Jobs</span>
          </div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button :variant="tab === 'catalog' ? 'primary' : 'default'" size="sm" @click="tab = 'catalog'">
          1. 商品与 SKU 目录 ({{ products.length }})
        </pf-button>
        <pf-button :variant="tab === 'quote' ? 'primary' : 'default'" size="sm" @click="tab = 'quote'">
          2. 实时锁价试算与预占 ({{ reservations.length }})
        </pf-button>
        <pf-button :variant="tab === 'sync' ? 'primary' : 'default'" size="sm" @click="tab = 'sync'">
          3. 同步规则与 Scout 入库 ({{ syncRules.length }})
        </pf-button>
        <pf-button :variant="tab === 'io' ? 'primary' : 'default'" size="sm" @click="tab = 'io'">
          4. 批量导入导出与任务 ({{ ioJobs.length }})
        </pf-button>
      </div>

      <!-- Tab 1: Products & SKU Catalog -->
      <div v-if="tab === 'catalog'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-3 text-[16px] font-semibold">商品与微元定价 SKU 清单</h2>
          <table class="pf-table">
            <thead>
              <tr>
                <th>商品 / 门店</th>
                <th>类型 / 阶梯折扣</th>
                <th>SKU 规格</th>
                <th>微元单价 (Micros)</th>
                <th>库存 / 可售上限</th>
                <th>锁价保护</th>
                <th>状态</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!products.length">
                <td colspan="7" class="pf-muted text-center">暂无商品，可在下方表单新建或通过 CSV/Scout 批量入库</td>
              </tr>
              <template v-for="p in products" :key="p.id">
                <tr v-if="!(p.variants && p.variants.length)">
                  <td>
                    <strong>{{ p.name }}</strong>
                    <div class="pf-muted text-[12px]"><code>{{ p.storeKey }}/{{ p.slug }}</code> (#{{ p.id }})</div>
                  </td>
                  <td>
                    <pf-badge>{{ p.kind }}</pf-badge>
                    <div v-if="p.tiers?.length" class="pf-muted text-[11.5px] mt-1">
                      {{ p.tiers.map((t) => `≥${t.minAmount}: -${(t.discountBps / 100).toFixed(1)}%`).join(" · ") }}
                    </div>
                  </td>
                  <td colspan="4" class="pf-muted">尚未添加 SKU 规格</td>
                  <td><pf-badge :tone="statusTone(p.status)">{{ p.status }}</pf-badge></td>
                </tr>
                <tr v-for="v in p.variants || []" :key="v.id">
                  <td>
                    <strong>{{ p.name }}</strong>
                    <div class="pf-muted text-[12px]"><code>{{ p.storeKey }}/{{ p.slug }}</code></div>
                  </td>
                  <td>
                    <pf-badge>{{ p.kind }}</pf-badge>
                    <div v-if="p.tiers?.length" class="pf-muted text-[11.5px] mt-1">
                      {{ p.tiers.map((t) => `≥${t.minAmount}: -${(t.discountBps / 100).toFixed(1)}%`).join(" · ") }}
                    </div>
                  </td>
                  <td>
                    <strong>{{ v.name }}</strong>
                    <div class="pf-muted text-[12px]"><code>{{ v.skuKey }}</code> (#{{ v.id }})</div>
                  </td>
                  <td>
                    <strong>{{ p.currency }} {{ v.unitPriceDecimal }}</strong>
                    <div class="pf-muted text-[11.5px]">{{ v.unitPriceMicros }} micros</div>
                  </td>
                  <td>
                    <strong>{{ v.available }}</strong>
                    <span class="pf-muted text-[12px]"> (上限 {{ v.sellableMax }})</span>
                  </td>
                  <td>
                    <pf-button size="sm" :variant="v.priceLocked ? 'primary' : 'default'" :disabled="busy" @click="togglePriceLock(v)">
                      {{ v.priceLocked ? "🔒 已锁价" : "🔓 跟随同步" }}
                    </pf-button>
                  </td>
                  <td><pf-badge :tone="statusTone(v.status)">{{ v.status }}</pf-badge></td>
                </tr>
              </template>
            </tbody>
          </table>
        </div>

        <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">新建商品与阶梯折扣</h3>
            <form class="pf-form" @submit.prevent="createProduct">
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>门店编码 (storeKey)</label>
                  <input v-model="productForm.storeKey" placeholder="default" />
                </div>
                <div class="pf-field">
                  <label>商品 Slug</label>
                  <input v-model="productForm.slug" placeholder="cloud-gpu-hours" />
                </div>
              </div>
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>商品名称 *</label>
                  <input v-model="productForm.name" placeholder="Cloud Compute Package" required />
                </div>
                <div class="pf-field">
                  <label>商品类型</label>
                  <select v-model="productForm.kind">
                    <option value="goods">实物商品 (goods)</option>
                    <option value="digital">数字商品 (digital)</option>
                    <option value="service">服务订阅 (service)</option>
                    <option value="bundle">组合套餐 (bundle)</option>
                  </select>
                </div>
              </div>
              <div class="grid grid-cols-3 gap-2">
                <div class="pf-field">
                  <label>币种</label>
                  <input v-model="productForm.currency" placeholder="USD" />
                </div>
                <div class="pf-field">
                  <label>起购 / 上限</label>
                  <input v-model.number="productForm.maxAmount" type="number" min="1" />
                </div>
                <div class="pf-field">
                  <label>步长</label>
                  <input v-model.number="productForm.stepAmount" type="number" min="1" />
                </div>
              </div>
              <div class="pf-field">
                <label>批量阶梯折扣 (minAmount:discountBps，逗号分隔，如 10:500 表示满10享95折)</label>
                <input v-model="productForm.tiersText" placeholder="10:500, 50:1000" />
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">创建商品</pf-button>
            </form>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">新增微元定价 SKU</h3>
            <form class="pf-form" @submit.prevent="createVariant">
              <div class="pf-field">
                <label>所属商品 *</label>
                <select v-model="variantForm.productId" required>
                  <option value="">请选择商品...</option>
                  <option v-for="p in products" :key="p.id" :value="String(p.id)">
                    #{{ p.id }} · {{ p.name }} ({{ p.storeKey }}/{{ p.slug }})
                  </option>
                </select>
              </div>
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>SKU 编码 *</label>
                  <input v-model="variantForm.skuKey" placeholder="pro-pack" required />
                </div>
                <div class="pf-field">
                  <label>SKU 名称</label>
                  <input v-model="variantForm.name" placeholder="Pro Pack" />
                </div>
              </div>
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>单价 (支持最多 6 位小数)</label>
                  <input v-model="variantForm.unitPriceDecimal" placeholder="0.285" required />
                </div>
                <div class="pf-field">
                  <label>初始库存</label>
                  <input v-model.number="variantForm.available" type="number" min="0" />
                </div>
              </div>
              <label class="flex items-center gap-2 text-[13px] mb-2">
                <input v-model="variantForm.priceLocked" type="checkbox" />
                启用 price_locked（外部采集同步时不覆盖人工定价）
              </label>
              <pf-button type="submit" variant="primary" :disabled="busy">添加 SKU</pf-button>
            </form>
          </div>
        </div>
      </div>

      <!-- Tab 2: Live Quote Tester & Reservations -->
      <div v-else-if="tab === 'quote'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">实时微元锁价试算 &amp; HMAC-SHA256 核验器</h2>
          <form class="pf-form" @submit.prevent="requestQuote">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>选择商品 SKU</label>
                <select v-model="quoteForm.variantId">
                  <option value="">自动选用首个可用 SKU</option>
                  <option v-for="v in allVariants" :key="v.id" :value="String(v.id)">
                    #{{ v.id }} · {{ v.productName }} / {{ v.name }} ({{ v.currency }} {{ v.unitPriceDecimal }} · 库存 {{ v.available }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>购买数量</label>
                <input v-model.number="quoteForm.amount" type="number" min="1" />
              </div>
              <div class="pf-field">
                <label>收银渠道 (测试 Checkout 用)</label>
                <select v-model="quoteForm.channel">
                  <option value="sandbox">Sandbox 模拟收银</option>
                  <option value="stripe">Stripe</option>
                  <option value="paypal">PayPal</option>
                  <option value="wechat">微信支付</option>
                  <option value="alipay">支付宝</option>
                </select>
              </div>
            </div>
            <div class="flex gap-2 flex-wrap">
              <pf-button type="submit" variant="primary" :disabled="busy">签发锁价令牌 (Quote)</pf-button>
              <pf-button v-if="quoteResult" :disabled="busy" @click="verifyCurrentQuote">核验签名 (Verify)</pf-button>
              <pf-button v-if="quoteResult" :disabled="busy" @click="submitReservation(false)">原子预占库存 (Reserve)</pf-button>
              <pf-button v-if="quoteResult" variant="primary" :disabled="busy" @click="submitReservation(true)">预占并直连 svc-pay 收银</pf-button>
            </div>
          </form>

          <div v-if="quoteResult" class="mt-4 p-3 rounded border border-slate-200 dark:border-slate-700 text-[13px]">
            <div class="flex flex-wrap gap-4 mb-2">
              <div>小计: <strong>{{ formatCents(quoteResult.price?.subtotalCents, quoteResult.claims?.currency) }}</strong></div>
              <div>阶梯折扣: <strong>-{{ formatCents(quoteResult.price?.discountCents, quoteResult.claims?.currency) }} ({{ quoteResult.price?.discountBps || 0 }} bps)</strong></div>
              <div>应付总计: <strong class="text-emerald-600">{{ formatCents(quoteResult.price?.totalCents, quoteResult.claims?.currency) }}</strong></div>
              <div>过期时间: <code>{{ quoteResult.expiresAt }}</code></div>
            </div>
            <div v-if="quoteResult.nextTier" class="pf-muted text-[12px] mb-2">
              凑单提示：满 {{ quoteResult.nextTier.minAmount }} 件可享 {{ (quoteResult.nextTier.discountBps / 100).toFixed(1) }}% 折扣
            </div>
            <div class="pf-muted text-[11.5px] break-all">
              Token: <code>{{ quoteResult.quoteToken }}</code>
            </div>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">库存预占与收银流水</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>预占单 / QuoteID</th>
                <th>SKU / 数量</th>
                <th>锁定金额</th>
                <th>收银单号</th>
                <th>状态</th>
                <th>过期时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!reservations.length">
                <td colspan="7" class="pf-muted text-center">暂无预占记录</td>
              </tr>
              <tr v-for="r in reservations" :key="r.id">
                <td>
                  <strong>#{{ r.id }}</strong>
                  <div class="pf-muted text-[11.5px]"><code>{{ r.quoteId }}</code></div>
                </td>
                <td>SKU #{{ r.variantId }} × <strong>{{ r.amount }}</strong></td>
                <td><strong>{{ formatCents(r.totalCents, r.currency) }}</strong></td>
                <td>
                  <code v-if="r.payOrderNo">{{ r.payOrderNo }}</code>
                  <span v-else class="pf-muted">-</span>
                </td>
                <td><pf-badge :tone="statusTone(r.status)">{{ r.status }}</pf-badge></td>
                <td class="text-[12px]">{{ formatTime(r.expiresAt) }}</td>
                <td>
                  <pf-button v-if="r.status === 'reserved'" size="sm" variant="danger" :disabled="busy" @click="releaseReservation(r)">
                    释放并回补库存
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 3: Sync Rules & Scout Ingest -->
      <div v-else-if="tab === 'sync'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">配置采集加价规则 (Sync Rules)</h3>
            <form class="pf-form" @submit.prevent="saveSyncRule">
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>门店编码</label>
                  <input v-model="ruleForm.storeKey" placeholder="default" />
                </div>
                <div class="pf-field">
                  <label>来源渠道</label>
                  <input v-model="ruleForm.sourceChannel" placeholder="svc-scout" />
                </div>
              </div>
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>加价/让利 (bps，如 500 = +5%)</label>
                  <input v-model.number="ruleForm.priceAdjustBps" type="number" />
                </div>
                <div class="pf-field">
                  <label>默认库存</label>
                  <input v-model.number="ruleForm.defaultStock" type="number" min="0" />
                </div>
              </div>
              <label class="flex items-center gap-2 text-[13px] mb-2">
                <input v-model="ruleForm.enabled" type="checkbox" /> 启用此同步规则
              </label>
              <pf-button type="submit" variant="primary" :disabled="busy">保存同步规则</pf-button>
            </form>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">从 svc-scout 拉取结构化商品入库</h3>
            <form class="pf-form" @submit.prevent="triggerScoutSync">
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>Scout 订阅源 ID (可选)</label>
                  <input v-model="scoutForm.sourceId" placeholder="留空拉取全部已采集条目" />
                </div>
                <div class="pf-field">
                  <label>目标门店</label>
                  <input v-model="scoutForm.storeKey" placeholder="default" />
                </div>
              </div>
              <label class="flex items-center gap-2 text-[13px] mb-2">
                <input v-model="scoutForm.archiveImages" type="checkbox" />
                自动调用 svc-io (/api/io/fetch-url) 将商品主图转存至 svc-file
              </label>
              <pf-button type="submit" variant="primary" :disabled="busy">立即从 svc-scout 同步</pf-button>
            </form>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">已配置同步规则</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>门店 / 渠道</th>
                <th>加价率 (bps)</th>
                <th>默认库存</th>
                <th>状态</th>
                <th>更新时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!syncRules.length">
                <td colspan="5" class="pf-muted text-center">暂无同步规则</td>
              </tr>
              <tr v-for="r in syncRules" :key="r.id">
                <td><code>{{ r.storeKey }}</code> · <strong>{{ r.sourceChannel }}</strong></td>
                <td>{{ r.priceAdjustBps }} bps</td>
                <td>{{ r.defaultStock }}</td>
                <td><pf-badge :tone="r.enabled ? 'ok' : 'danger'">{{ r.enabled ? "启用" : "停用" }}</pf-badge></td>
                <td class="text-[12px]">{{ formatTime(r.updatedAt) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 4: IO Import / Export & Jobs -->
      <div v-else-if="tab === 'io'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">直接批量导入商品 CSV (Batch Upsert)</h3>
            <form class="pf-form" @submit.prevent="submitBatchCSV">
              <div class="pf-field">
                <label>CSV 内容（支持 UTF-8，自动按 storeKey + slug + skuKey 幂等更新）</label>
                <textarea v-model="batchCsvText" rows="5" class="font-mono text-[12px]"></textarea>
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">执行批量写入</pf-button>
            </form>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">联动 svc-io 异步导出至 svc-file</h3>
            <form class="pf-form" @submit.prevent="submitIOExport">
              <div class="grid grid-cols-2 gap-2">
                <div class="pf-field">
                  <label>导出格式</label>
                  <select v-model="ioExportForm.format">
                    <option value="xlsx">Excel (.xlsx)</option>
                    <option value="csv">CSV (.csv)</option>
                    <option value="jsonl">NDJSON (.jsonl)</option>
                  </select>
                </div>
                <div class="pf-field">
                  <label>过滤门店 (可选)</label>
                  <input v-model="ioExportForm.storeKey" placeholder="留空导出全部" />
                </div>
              </div>
              <div class="pf-field">
                <label>文件名</label>
                <input v-model="ioExportForm.filename" placeholder="catalog-items.xlsx" />
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">提交 svc-io 导出任务</pf-button>
            </form>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">导入导出 / 图片归档 / Scout 同步任务记录</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>任务 ID</th>
                <th>类型</th>
                <th>svc-io 任务 ID</th>
                <th>svc-file ID</th>
                <th>状态</th>
                <th>创建时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!ioJobs.length">
                <td colspan="6" class="pf-muted text-center">暂无任务记录</td>
              </tr>
              <tr v-for="j in ioJobs" :key="j.id">
                <td><strong>#{{ j.id }}</strong></td>
                <td><pf-badge>{{ j.kind }}</pf-badge></td>
                <td>{{ j.externalTaskId || "-" }}</td>
                <td>{{ j.fileId || "-" }}</td>
                <td><pf-badge :tone="statusTone(j.status)">{{ j.status }}</pf-badge></td>
                <td class="text-[12px]">{{ formatTime(j.createdAt) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
