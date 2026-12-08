<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  capabilities: { type: Object, default: () => ({}) },
  campaigns: { type: Array, default: () => [] },
  draws: { type: Array, default: () => [] },
  grants: { type: Array, default: () => [] },
});

const tab = ref("campaigns");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const editingCampaignCode = ref("");
const activeCampaignCode = ref(props.campaigns?.[0]?.code || "");
const editingPrizeId = ref(0);

const drawList = ref([...(props.draws || [])]);
const grantList = ref([...(props.grants || [])]);

watch(
  () => props.draws,
  (val) => {
    drawList.value = [...(val || [])];
  }
);
watch(
  () => props.grants,
  (val) => {
    grantList.value = [...(val || [])];
  }
);
watch(
  () => props.campaigns,
  (list) => {
    if (list?.length && !list.some((c) => c.code === activeCampaignCode.value)) {
      activeCampaignCode.value = list[0].code;
    }
    if (list?.length && !grantForm.campaignCode) {
      grantForm.campaignCode = list[0].code;
    }
    if (list?.length && !testDrawForm.campaignCode) {
      testDrawForm.campaignCode = list[0].code;
    }
  },
  { immediate: true }
);

const campaignForm = reactive({
  code: "",
  title: "",
  description: "",
  enabled: true,
  dailyFreeDraws: 1,
  costCoinsPerDraw: 50,
  maxPaidDrawsPerDay: 10,
  timezone: "UTC",
  hideProbabilities: true,
});

const prizeForm = reactive({
  code: "",
  name: "",
  prizeType: "coins",
  weight: 100,
  totalStock: -1,
  remainingStock: -1,
  coinsAmount: 20,
  extraDraws: 1,
  rewardValue: "",
  sortOrder: 0,
  enabled: true,
});

const grantForm = reactive({
  campaignCode: props.campaigns?.[0]?.code || "",
  userId: String(props.auth?.userId || "1"),
  tickets: 2,
  source: "admin",
  sourceRef: "",
  idempotencyKey: `admin:${Date.now().toString(36)}`,
  lastResult: null,
});

const testDrawForm = reactive({
  campaignCode: props.campaigns?.[0]?.code || "",
  payWithCoins: false,
  lastResult: null,
});

const drawFilter = reactive({
  campaignCode: "",
  userId: "",
  prizeType: "",
  fulfillmentStatus: "",
  claimCode: "",
});

const activeCampaign = computed(() =>
  props.campaigns.find((c) => c.code === activeCampaignCode.value) || props.campaigns?.[0] || null
);

const totalDrawsCount = computed(() =>
  props.campaigns.reduce((acc, c) => acc + (c.total_draws || 0), 0)
);

const totalPendingClaims = computed(() =>
  props.campaigns.reduce((acc, c) => acc + (c.pending_claims_count || 0), 0)
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 6000);
}

function reloadAll() {
  router.reload({ only: ["capabilities", "campaigns", "draws", "grants"] });
}

function resetCampaignForm() {
  editingCampaignCode.value = "";
  campaignForm.code = "";
  campaignForm.title = "";
  campaignForm.description = "";
  campaignForm.enabled = true;
  campaignForm.dailyFreeDraws = 1;
  campaignForm.costCoinsPerDraw = 50;
  campaignForm.maxPaidDrawsPerDay = 10;
  campaignForm.timezone = "UTC";
  campaignForm.hideProbabilities = true;
}

function fillDemoCampaign() {
  editingCampaignCode.value = "";
  campaignForm.code = "daily-wheel";
  campaignForm.title = "每日幸运大转盘";
  campaignForm.description = "每日免费抽 1 次，完成悬赏/评价或消耗金币可获额外抽奖机会";
  campaignForm.enabled = true;
  campaignForm.dailyFreeDraws = 1;
  campaignForm.costCoinsPerDraw = 50;
  campaignForm.maxPaidDrawsPerDay = 10;
  campaignForm.timezone = "Asia/Shanghai";
  campaignForm.hideProbabilities = true;
}

function loadCampaignForEdit(c) {
  editingCampaignCode.value = c.code;
  campaignForm.code = c.code;
  campaignForm.title = c.title || "";
  campaignForm.description = c.description || "";
  campaignForm.enabled = Boolean(c.enabled);
  campaignForm.dailyFreeDraws = Number(c.daily_free_draws ?? 1);
  campaignForm.costCoinsPerDraw = Number(c.cost_coins_per_draw ?? 0);
  campaignForm.maxPaidDrawsPerDay = Number(c.max_paid_draws_per_day ?? 10);
  campaignForm.timezone = c.timezone || "UTC";
  campaignForm.hideProbabilities = Boolean(c.hide_probabilities);
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function saveCampaign() {
  if (!campaignForm.code.trim() || !campaignForm.title.trim()) {
    errorMsg.value = "请填写活动编码 (code) 与活动标题";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const isEdit = Boolean(editingCampaignCode.value);
    const payload = {
      code: campaignForm.code.trim(),
      title: campaignForm.title.trim(),
      description: campaignForm.description.trim(),
      enabled: Boolean(campaignForm.enabled),
      daily_free_draws: Number(campaignForm.dailyFreeDraws),
      cost_coins_per_draw: Number(campaignForm.costCoinsPerDraw),
      max_paid_draws_per_day: Number(campaignForm.maxPaidDrawsPerDay),
      timezone: campaignForm.timezone.trim() || "UTC",
      hide_probabilities: Boolean(campaignForm.hideProbabilities),
    };
    const url = isEdit
      ? `/api/lottery/campaigns/${encodeURIComponent(editingCampaignCode.value)}`
      : "/api/lottery/campaigns";
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    activeCampaignCode.value = data.campaign?.code || campaignForm.code.trim();
    flashOk(isEdit ? `活动 ${activeCampaignCode.value} 已更新` : `活动 ${activeCampaignCode.value} 已创建`);
    resetCampaignForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function resetPrizeForm() {
  editingPrizeId.value = 0;
  prizeForm.code = "";
  prizeForm.name = "";
  prizeForm.prizeType = "coins";
  prizeForm.weight = 100;
  prizeForm.totalStock = -1;
  prizeForm.remainingStock = -1;
  prizeForm.coinsAmount = 20;
  prizeForm.extraDraws = 1;
  prizeForm.rewardValue = "";
  prizeForm.sortOrder = 0;
  prizeForm.enabled = true;
}

function loadPrizeForEdit(campaignCode, p) {
  activeCampaignCode.value = campaignCode;
  editingPrizeId.value = p.id;
  prizeForm.code = p.code;
  prizeForm.name = p.name;
  prizeForm.prizeType = p.prize_type;
  prizeForm.weight = Number(p.weight ?? 1);
  prizeForm.totalStock = Number(p.total_stock ?? -1);
  prizeForm.remainingStock = Number(p.remaining_stock ?? -1);
  prizeForm.coinsAmount = Number(p.coins_amount ?? 0);
  prizeForm.extraDraws = Number(p.extra_draws ?? 0);
  prizeForm.rewardValue = p.reward_value || "";
  prizeForm.sortOrder = Number(p.sort_order ?? 0);
  prizeForm.enabled = Boolean(p.enabled);
}

async function savePrize() {
  const camp = activeCampaign.value;
  if (!camp) {
    errorMsg.value = "请先创建或选择一个抽奖活动";
    return;
  }
  if (!prizeForm.code.trim() || !prizeForm.name.trim()) {
    errorMsg.value = "请填写奖品编码 (code) 与奖品名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const totalSt = Number(prizeForm.totalStock);
    const payload = {
      code: prizeForm.code.trim(),
      name: prizeForm.name.trim(),
      prize_type: prizeForm.prizeType,
      weight: Number(prizeForm.weight),
      total_stock: totalSt,
      coins_amount: prizeForm.prizeType === "coins" ? Number(prizeForm.coinsAmount) : 0,
      extra_draws: prizeForm.prizeType === "extra_draw" ? Number(prizeForm.extraDraws) : 0,
      reward_value: prizeForm.rewardValue.trim(),
      sort_order: Number(prizeForm.sortOrder),
      enabled: Boolean(prizeForm.enabled),
    };
    if (totalSt >= 0) {
      const rem = Number(prizeForm.remainingStock);
      payload.remaining_stock = rem >= 0 && rem <= totalSt ? rem : totalSt;
    }
    const isEdit = editingPrizeId.value > 0;
    const url = isEdit
      ? `/api/lottery/campaigns/${encodeURIComponent(camp.code)}/prizes/${editingPrizeId.value}`
      : `/api/lottery/campaigns/${encodeURIComponent(camp.code)}/prizes`;
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(isEdit ? `奖品 ${payload.name} 已更新` : `奖品 ${payload.name} 已加入 ${camp.code}`);
    resetPrizeForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removePrize(campaignCode, p) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/lottery/campaigns/${encodeURIComponent(campaignCode)}/prizes/${p.id}`,
      { method: "DELETE", credentials: "same-origin" }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已移除奖品 ${p.name}`);
    if (editingPrizeId.value === p.id) resetPrizeForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitGrantTickets() {
  if (!grantForm.userId.trim() || !grantForm.idempotencyKey.trim()) {
    errorMsg.value = "请填写用户 ID 与幂等键 (idempotency_key)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/lottery/tickets/grant", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        campaign_code: grantForm.campaignCode.trim(),
        user_id: grantForm.userId.trim(),
        tickets: Number(grantForm.tickets),
        source: grantForm.source,
        source_ref: grantForm.sourceRef.trim(),
        idempotency_key: grantForm.idempotencyKey.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    grantForm.lastResult = data;
    flashOk(
      data.duplicate
        ? `幂等命中 (duplicate=true)：未重复发券，用户 #${data.user_id} 当前券余额 ${data.bonus_tickets}`
        : `发券成功：用户 #${data.user_id} +${data.granted} 张，当前券余额 ${data.bonus_tickets}`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function nextIdempotencyKey() {
  grantForm.idempotencyKey = `${grantForm.source || "admin"}:${Date.now().toString(36)}`;
}

async function executeSandboxDraw() {
  const code = testDrawForm.campaignCode.trim() || activeCampaign.value?.code;
  if (!code) {
    errorMsg.value = "请先选择抽奖活动";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/lottery/campaigns/${encodeURIComponent(code)}/draw`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ pay_with_coins: Boolean(testDrawForm.payWithCoins) }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    testDrawForm.lastResult = data;
    flashOk(
      `抽中「${data.draw?.prize_name}」(${data.draw?.prize_type}) · 消耗方式: ${data.draw?.cost_source}`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function fetchDraws() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = new URLSearchParams();
    if (drawFilter.campaignCode) q.set("campaign_code", drawFilter.campaignCode);
    if (drawFilter.userId.trim()) q.set("user_id", drawFilter.userId.trim());
    if (drawFilter.prizeType) q.set("prize_type", drawFilter.prizeType);
    if (drawFilter.fulfillmentStatus) q.set("fulfillment_status", drawFilter.fulfillmentStatus);
    if (drawFilter.claimCode.trim()) q.set("claim_code", drawFilter.claimCode.trim());
    q.set("limit", "100");
    const res = await fetch(`/api/lottery/draws?${q.toString()}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    drawList.value = data.draws || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function fulfillDraw(d) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/lottery/draws/${encodeURIComponent(d.draw_no)}/fulfill`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`中奖单 ${d.draw_no} (${d.claim_code || d.prize_name}) 已标记核销完成`);
    await fetchDraws();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function calcWinRate(camp, p) {
  if (!p.enabled || p.weight <= 0 || (p.total_stock >= 0 && p.remaining_stock <= 0)) {
    return "0.00%";
  }
  const tw = camp?.total_weight || 0;
  if (tw <= 0) return "0.00%";
  return `${((p.weight / tw) * 100).toFixed(2)}%`;
}

function prizeTypeLabel(pt) {
  switch (pt) {
    case "coins":
      return "金币 (svc-billing)";
    case "extra_draw":
      return "额外抽奖券";
    case "coupon":
      return "优惠券码";
    case "item":
      return "实物/虚拟道具";
    case "empty":
      return "谢谢参与";
    default:
      return pt;
  }
}

function fulfillmentTone(st) {
  switch (st) {
    case "fulfilled":
      return "ok";
    case "pending_claim":
      return "warn";
    default:
      return "default";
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

const integrationSnippet = computed(() => {
  const code = activeCampaign.value?.code || "daily-wheel";
  const tid = props.auth?.tenantId || 1;
  return `# 1) 前台公开加载转盘奖池与最近 20 条脱敏中奖播报
GET /api/lottery/public/campaigns/${code}?tenant_id=${tid}

# 2) 登录用户查询今日免费剩余次数、额外抽奖券与金币单抽额度
GET /api/lottery/me?campaign_code=${code}

# 3) 执行抽奖（自动按 每日免费 -> 抽奖券 -> 金币扣费 顺序执行）
POST /api/lottery/campaigns/${code}/draw
Content-Type: application/json
{ "pay_with_coins": false }

# 4) 跨插件松耦合发放额外抽奖券（svc-affiliate / svc-bounty / svc-reviews 持 lottery.grant scope 调用）
POST /api/lottery/tickets/grant
Content-Type: application/json
{
  "campaign_code": "${code}",
  "user_id": "42",
  "tickets": 2,
  "source": "bounty",
  "source_ref": "sub-123",
  "idempotency_key": "bounty:sub-123:tier-1"
}`;
});
</script>

<template>
  <div>
    <pf-topbar title="每日免费抽奖与奖池次数中心 (svc-lottery)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Summary Metrics -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">抽奖活动数 (租户 #{{ auth.tenantId || 1 }})</div>
          <div class="pf-kpi-value">{{ campaigns.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">累计抽奖流水</div>
          <div class="pf-kpi-value">{{ totalDrawsCount }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">待核销卡券/道具 (pending_claim)</div>
          <div class="pf-kpi-value text-amber-600">{{ totalPendingClaims }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">金币底座联动 (svc-billing)</div>
          <div class="mt-1 flex items-center gap-2">
            <pf-badge :tone="capabilities.billing ? 'ok' : 'warn'">
              {{ capabilities.billing ? "已连接 svc-billing" : "独立降级模式" }}
            </pf-badge>
          </div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-tabs" role="tablist">
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'campaigns' }"
          @click="tab = 'campaigns'"
        >
          活动与加权奖池 ({{ campaigns.length }})
        </button>
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'grant' }"
          @click="tab = 'grant'"
        >
          跨插件发券与试抽调试
        </button>
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'draws' }"
          @click="tab = 'draws'"
        >
          中奖流水与卡券核销 ({{ drawList.length }})
        </button>
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'docs' }"
          @click="tab = 'docs'"
        >
          前台接入与联动契约
        </button>
      </div>

      <!-- TAB 1: Campaigns & Weighted Prize Pool -->
      <div v-if="tab === 'campaigns'" class="space-y-4">
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <h3 class="font-semibold text-[15px]">
              {{ editingCampaignCode ? `编辑抽奖活动：${editingCampaignCode}` : "新建抽奖活动" }}
            </h3>
            <div class="flex gap-2">
              <pf-button v-if="!editingCampaignCode" size="sm" @click="fillDemoCampaign">
                填入大转盘默认模板
              </pf-button>
              <pf-button v-if="editingCampaignCode" size="sm" @click="resetCampaignForm">
                取消编辑
              </pf-button>
            </div>
          </div>

          <form class="pf-form grid grid-cols-1 md:grid-cols-4 gap-3" @submit.prevent="saveCampaign">
            <div>
              <label class="block text-[12px] pf-muted mb-1">活动编码 (code)</label>
              <input
                v-model="campaignForm.code"
                :disabled="Boolean(editingCampaignCode)"
                placeholder="daily-wheel"
                class="w-full"
              />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">活动名称</label>
              <input v-model="campaignForm.title" placeholder="每日幸运大转盘" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">每日免费次数</label>
              <input v-model.number="campaignForm.dailyFreeDraws" type="number" min="0" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">时区 (每日重置基准)</label>
              <input v-model="campaignForm.timezone" placeholder="UTC 或 Asia/Shanghai" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">金币加抽单价 (0=禁用金币抽)</label>
              <input v-model.number="campaignForm.costCoinsPerDraw" type="number" min="0" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">每日金币加抽上限</label>
              <input v-model.number="campaignForm.maxPaidDrawsPerDay" type="number" min="0" class="w-full" />
            </div>
            <div class="md:col-span-2">
              <label class="block text-[12px] pf-muted mb-1">活动说明</label>
              <input v-model="campaignForm.description" placeholder="前台展示说明" class="w-full" />
            </div>
            <div class="md:col-span-4 flex items-center justify-between flex-wrap gap-3 pt-1">
              <div class="flex items-center gap-4 text-[13px]">
                <label class="inline-flex items-center gap-1.5">
                  <input v-model="campaignForm.enabled" type="checkbox" />
                  <span>启用活动</span>
                </label>
                <label class="inline-flex items-center gap-1.5">
                  <input v-model="campaignForm.hideProbabilities" type="checkbox" />
                  <span>对公开接口隐藏内部权重 (hide_probabilities)</span>
                </label>
              </div>
              <pf-button type="submit" variant="primary" :disabled="busy">
                {{ editingCampaignCode ? "保存活动修改" : "创建抽奖活动" }}
              </pf-button>
            </div>
          </form>
        </div>

        <div v-if="campaigns.length === 0" class="pf-card pf-muted text-center py-8">
          当前租户暂无抽奖活动，请先在上方创建一个活动（如 <code>daily-wheel</code>）。
        </div>

        <div v-for="c in campaigns" :key="c.id" class="pf-card space-y-3">
          <div class="flex items-start justify-between flex-wrap gap-2">
            <div>
              <div class="flex items-center gap-2 flex-wrap">
                <span class="font-bold text-[16px]">{{ c.title }}</span>
                <code class="text-[12px] px-1.5 py-0.5 rounded bg-black/5">{{ c.code }}</code>
                <pf-badge :tone="c.enabled ? 'ok' : 'default'">
                  {{ c.enabled ? "启用中" : "已停用" }}
                </pf-badge>
                <pf-badge tone="default">时区 {{ c.timezone }}</pf-badge>
                <pf-badge v-if="c.hide_probabilities" tone="default">隐藏公开权重</pf-badge>
              </div>
              <div class="pf-muted text-[12px] mt-1">
                每日免费 {{ c.daily_free_draws }} 次 ·
                {{
                  c.cost_coins_per_draw > 0
                    ? `金币加抽 ${c.cost_coins_per_draw} 金币/次（日限 ${c.max_paid_draws_per_day} 次）`
                    : "未开启金币加抽"
                }}
                · 有效总权重 {{ c.total_weight || 0 }} · 累计抽奖 {{ c.total_draws || 0 }} 次
              </div>
            </div>
            <div class="flex gap-2">
              <pf-button
                size="sm"
                :variant="activeCampaignCode === c.code ? 'primary' : 'default'"
                @click="activeCampaignCode = c.code"
              >
                管理奖池 ({{ (c.prizes || []).length }})
              </pf-button>
              <pf-button size="sm" @click="loadCampaignForEdit(c)">编辑活动</pf-button>
            </div>
          </div>

          <div class="pf-table-scroll">
            <table class="pf-table w-full text-[13px]">
              <thead>
                <tr>
                  <th>排序</th>
                  <th>奖品编码 / 名称</th>
                  <th>类型</th>
                  <th>奖励面值</th>
                  <th>权重 (综合概率)</th>
                  <th>剩余 / 总库存</th>
                  <th>状态</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-if="!c.prizes || c.prizes.length === 0">
                  <td colspan="8" class="pf-muted text-center py-4">
                    尚未配置奖池项，请在下方为 <code>{{ c.code }}</code> 添加奖品
                  </td>
                </tr>
                <tr v-for="p in c.prizes" :key="p.id">
                  <td>{{ p.sort_order }}</td>
                  <td>
                    <div class="font-medium">{{ p.name }}</div>
                    <code class="text-[11px] pf-muted">{{ p.code }}</code>
                  </td>
                  <td>{{ prizeTypeLabel(p.prize_type) }}</td>
                  <td>
                    <span v-if="p.prize_type === 'coins'">+{{ p.coins_amount }} 金币</span>
                    <span v-else-if="p.prize_type === 'extra_draw'">+{{ p.extra_draws }} 次抽奖券</span>
                    <span v-else-if="p.reward_value">{{ p.reward_value }}</span>
                    <span v-else class="pf-muted">-</span>
                  </td>
                  <td>
                    {{ p.weight }}
                    <span class="pf-muted text-[12px]">({{ calcWinRate(c, p) }})</span>
                  </td>
                  <td>
                    <pf-badge v-if="p.total_stock === -1" tone="ok">不限量 (-1)</pf-badge>
                    <pf-badge v-else :tone="p.remaining_stock > 0 ? 'warn' : 'danger'">
                      {{ p.remaining_stock }} / {{ p.total_stock }}
                    </pf-badge>
                  </td>
                  <td>
                    <pf-badge :tone="p.enabled ? 'ok' : 'default'">
                      {{ p.enabled ? "启用" : "停用" }}
                    </pf-badge>
                  </td>
                  <td>
                    <div class="flex gap-1.5">
                      <pf-button size="sm" @click="loadPrizeForEdit(c.code, p)">编辑</pf-button>
                      <pf-button size="sm" @click="removePrize(c.code, p)">删除</pf-button>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Prize Add/Edit Card for Active Campaign -->
        <div v-if="activeCampaign" class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <h3 class="font-semibold text-[15px]">
              {{
                editingPrizeId
                  ? `编辑活动 [${activeCampaign.code}] 的奖品 #${editingPrizeId}`
                  : `向活动 [${activeCampaign.code}] 添加奖池项`
              }}
            </h3>
            <pf-button v-if="editingPrizeId" size="sm" @click="resetPrizeForm">取消编辑奖品</pf-button>
          </div>

          <form class="pf-form grid grid-cols-1 md:grid-cols-4 gap-3" @submit.prevent="savePrize">
            <div>
              <label class="block text-[12px] pf-muted mb-1">奖品编码 (code)</label>
              <input v-model="prizeForm.code" placeholder="coins-100" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">奖品名称</label>
              <input v-model="prizeForm.name" placeholder="100 金币福袋" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">奖品类型 (prize_type)</label>
              <select v-model="prizeForm.prizeType" class="w-full">
                <option value="coins">coins (自动充值 svc-billing)</option>
                <option value="extra_draw">extra_draw (自动增加抽奖券)</option>
                <option value="coupon">coupon (生成 LTY 兑奖码)</option>
                <option value="item">item (生成实物/道具兑奖码)</option>
                <option value="empty">empty (谢谢参与)</option>
              </select>
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">抽中权重 (> 0)</label>
              <input v-model.number="prizeForm.weight" type="number" min="1" class="w-full" />
            </div>

            <div>
              <label class="block text-[12px] pf-muted mb-1">总库存 (-1 为不限量)</label>
              <input v-model.number="prizeForm.totalStock" type="number" min="-1" class="w-full" />
            </div>
            <div v-if="Number(prizeForm.totalStock) >= 0">
              <label class="block text-[12px] pf-muted mb-1">当前剩余库存</label>
              <input
                v-model.number="prizeForm.remainingStock"
                type="number"
                min="0"
                :max="Number(prizeForm.totalStock)"
                class="w-full"
              />
            </div>

            <div v-if="prizeForm.prizeType === 'coins'">
              <label class="block text-[12px] pf-muted mb-1">发放金币数 (coins_amount)</label>
              <input v-model.number="prizeForm.coinsAmount" type="number" min="1" class="w-full" />
            </div>
            <div v-if="prizeForm.prizeType === 'extra_draw'">
              <label class="block text-[12px] pf-muted mb-1">赠送抽奖次数 (extra_draws)</label>
              <input v-model.number="prizeForm.extraDraws" type="number" min="1" class="w-full" />
            </div>

            <div>
              <label class="block text-[12px] pf-muted mb-1">附加标识 / SKU (reward_value)</label>
              <input v-model="prizeForm.rewardValue" placeholder="如 VIP-COUPON-10" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">盘面排序 (sort_order)</label>
              <input v-model.number="prizeForm.sortOrder" type="number" class="w-full" />
            </div>

            <div class="md:col-span-4 flex items-center justify-between pt-1">
              <label class="inline-flex items-center gap-1.5 text-[13px]">
                <input v-model="prizeForm.enabled" type="checkbox" />
                <span>启用该奖池项</span>
              </label>
              <pf-button type="submit" variant="primary" :disabled="busy">
                {{ editingPrizeId ? "更新奖品" : "添加至奖池" }}
              </pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- TAB 2: Ticket Grant & Live Draw Sandbox -->
      <div v-if="tab === 'grant'" class="space-y-4">
        <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
          <div class="pf-card">
            <h3 class="font-semibold text-[15px] mb-3">幂等发放额外抽奖券 (/tickets/grant)</h3>
            <form class="pf-form space-y-3" @submit.prevent="submitGrantTickets">
              <div class="grid grid-cols-2 gap-3">
                <div>
                  <label class="block text-[12px] pf-muted mb-1">活动编码 (留空默认主活动)</label>
                  <input v-model="grantForm.campaignCode" placeholder="daily-wheel" class="w-full" />
                </div>
                <div>
                  <label class="block text-[12px] pf-muted mb-1">目标用户 ID (user_id)</label>
                  <input v-model="grantForm.userId" placeholder="42" class="w-full" />
                </div>
                <div>
                  <label class="block text-[12px] pf-muted mb-1">发放张数 (tickets)</label>
                  <input v-model.number="grantForm.tickets" type="number" min="1" class="w-full" />
                </div>
                <div>
                  <label class="block text-[12px] pf-muted mb-1">来源 (source)</label>
                  <select v-model="grantForm.source" class="w-full">
                    <option value="admin">admin (后台发放)</option>
                    <option value="affiliate">affiliate (推广返利)</option>
                    <option value="bounty">bounty (悬赏任务)</option>
                    <option value="reviews">reviews (好评奖励)</option>
                  </select>
                </div>
              </div>
              <div class="grid grid-cols-2 gap-3">
                <div>
                  <label class="block text-[12px] pf-muted mb-1">业务关联单号 (source_ref)</label>
                  <input v-model="grantForm.sourceRef" placeholder="sub-123" class="w-full" />
                </div>
                <div>
                  <label class="block text-[12px] pf-muted mb-1">幂等键 (idempotency_key)</label>
                  <div class="flex gap-1">
                    <input v-model="grantForm.idempotencyKey" class="w-full" />
                    <pf-button type="button" size="sm" @click="nextIdempotencyKey">换新</pf-button>
                  </div>
                </div>
              </div>
              <div class="flex justify-end">
                <pf-button type="submit" variant="primary" :disabled="busy">执行幂等发券</pf-button>
              </div>
            </form>
          </div>

          <div class="pf-card">
            <h3 class="font-semibold text-[15px] mb-3">当前账号在线试抽沙盒</h3>
            <form class="pf-form space-y-3" @submit.prevent="executeSandboxDraw">
              <div>
                <label class="block text-[12px] pf-muted mb-1">选择活动编码</label>
                <select v-model="testDrawForm.campaignCode" class="w-full">
                  <option v-for="c in campaigns" :key="c.code" :value="c.code">
                    {{ c.title }} ({{ c.code }})
                  </option>
                </select>
              </div>
              <label class="inline-flex items-center gap-2 text-[13px]">
                <input v-model="testDrawForm.payWithCoins" type="checkbox" />
                <span>当免费次数与抽奖券耗尽时，允许扣除金币购买抽奖 (pay_with_coins)</span>
              </label>
              <div>
                <pf-button type="submit" variant="primary" :disabled="busy || campaigns.length === 0">
                  立即试抽一次
                </pf-button>
              </div>
            </form>

            <div v-if="testDrawForm.lastResult" class="mt-3 p-3 rounded bg-black/5 text-[12px] space-y-1">
              <div>
                <strong>单号：</strong><code>{{ testDrawForm.lastResult.draw?.draw_no }}</code>
                · <strong>消耗：</strong>{{ testDrawForm.lastResult.draw?.cost_source }}
              </div>
              <div>
                <strong>命中奖品：</strong>{{ testDrawForm.lastResult.draw?.prize_name }}
                ({{ testDrawForm.lastResult.draw?.prize_type }})
                <span v-if="testDrawForm.lastResult.draw?.claim_code">
                  · 兑奖码 <code>{{ testDrawForm.lastResult.draw.claim_code }}</code>
                </span>
              </div>
              <div class="pf-muted">
                剩余免费 {{ testDrawForm.lastResult.remaining?.free_remaining }} ·
                剩余抽奖券 {{ testDrawForm.lastResult.remaining?.bonus_tickets }} ·
                今日剩余金币可购 {{ testDrawForm.lastResult.remaining?.paid_remaining }}
              </div>
            </div>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="font-semibold text-[15px] mb-3">最近抽奖券发放审计流水</h3>
          <div class="pf-table-scroll">
            <table class="pf-table w-full text-[13px]">
              <thead>
                <tr>
                  <th>ID</th>
                  <th>活动编码</th>
                  <th>用户 ID</th>
                  <th>数量</th>
                  <th>来源 (source)</th>
                  <th>关联单号</th>
                  <th>幂等键 (idempotency_key)</th>
                </tr>
              </thead>
              <tbody>
                <tr v-if="grantList.length === 0">
                  <td colspan="7" class="pf-muted text-center py-4">暂无抽奖券发放流水</td>
                </tr>
                <tr v-for="g in grantList" :key="g.id">
                  <td>#{{ g.id }}</td>
                  <td><code>{{ g.campaign_code }}</code></td>
                  <td>{{ g.user_id }}</td>
                  <td class="font-semibold">+{{ g.delta }}</td>
                  <td><pf-badge tone="default">{{ g.source }}</pf-badge></td>
                  <td>{{ g.source_ref || "-" }}</td>
                  <td><code class="text-[11px]">{{ g.idempotency_key }}</code></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <!-- TAB 3: Draw Logs & Claim Fulfillment -->
      <div v-if="tab === 'draws'" class="space-y-4">
        <div class="pf-card">
          <form class="pf-form grid grid-cols-2 md:grid-cols-6 gap-2 items-end" @submit.prevent="fetchDraws">
            <div>
              <label class="block text-[12px] pf-muted mb-1">活动编码</label>
              <input v-model="drawFilter.campaignCode" placeholder="全部活动" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">用户 ID</label>
              <input v-model="drawFilter.userId" placeholder="user_id" class="w-full" />
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">奖品类型</label>
              <select v-model="drawFilter.prizeType" class="w-full">
                <option value="">全部类型</option>
                <option value="coins">coins</option>
                <option value="extra_draw">extra_draw</option>
                <option value="coupon">coupon</option>
                <option value="item">item</option>
                <option value="empty">empty</option>
              </select>
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">履约状态</label>
              <select v-model="drawFilter.fulfillmentStatus" class="w-full">
                <option value="">全部状态</option>
                <option value="pending_claim">pending_claim (待核销)</option>
                <option value="fulfilled">fulfilled (已履约)</option>
                <option value="none">none (未中奖)</option>
              </select>
            </div>
            <div>
              <label class="block text-[12px] pf-muted mb-1">兑奖码 (LTY-...)</label>
              <input v-model="drawFilter.claimCode" placeholder="LTY-XXXX-XXXX" class="w-full" />
            </div>
            <div>
              <pf-button type="submit" variant="primary" class="w-full" :disabled="busy">筛选流水</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <div class="pf-table-scroll">
            <table class="pf-table w-full text-[13px]">
            <thead>
              <tr>
                <th>抽奖单号</th>
                <th>活动</th>
                <th>用户 (脱敏)</th>
                <th>消耗渠道</th>
                <th>抽中奖品</th>
                <th>兑奖码 (claim_code)</th>
                <th>账本同步</th>
                <th>履约状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="drawList.length === 0">
                <td colspan="9" class="pf-muted text-center py-6">暂无匹配的抽奖流水</td>
              </tr>
              <tr v-for="d in drawList" :key="d.id">
                <td><code class="text-[11px]">{{ d.draw_no }}</code></td>
                <td><code>{{ d.campaign_code }}</code></td>
                <td>
                  #{{ d.user_id }}
                  <span class="pf-muted text-[12px]">({{ d.username_masked }})</span>
                </td>
                <td>
                  {{ d.cost_source }}
                  <span v-if="d.coins_spent > 0" class="pf-muted text-[11px]">(-{{ d.coins_spent }})</span>
                </td>
                <td>
                  <span class="font-medium">{{ d.prize_name }}</span>
                  <span class="pf-muted text-[11px] ml-1">[{{ d.prize_type }}]</span>
                </td>
                <td>
                  <code
                    v-if="d.claim_code"
                    class="cursor-pointer px-1.5 py-0.5 rounded bg-black/5"
                    @click="copyText(d.claim_code, '兑奖码')"
                  >
                    {{ d.claim_code }}
                  </code>
                  <span v-else class="pf-muted">-</span>
                </td>
                <td>
                  <pf-badge v-if="d.prize_type === 'coins' || d.cost_source === 'coins'" :tone="d.billing_synced ? 'ok' : 'warn'">
                    {{ d.billing_synced ? "已同步" : "未同步" }}
                  </pf-badge>
                  <span v-else class="pf-muted">-</span>
                </td>
                <td>
                  <pf-badge :tone="fulfillmentTone(d.fulfillment_status)">
                    {{ d.fulfillment_status }}
                  </pf-badge>
                </td>
                <td>
                  <pf-button
                    v-if="d.fulfillment_status === 'pending_claim'"
                    size="sm"
                    variant="primary"
                    :disabled="busy"
                    @click="fulfillDraw(d)"
                  >
                    标记已核销
                  </pf-button>
                  <span v-else class="pf-muted text-[12px]">-</span>
                </td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- TAB 4: Storefront & Inter-Plugin Integration Contract -->
      <div v-if="tab === 'docs'" class="pf-card space-y-3">
        <div class="flex items-center justify-between">
          <h3 class="font-semibold text-[15px]">前台大转盘与跨插件发券接口契约</h3>
          <pf-button size="sm" @click="copyText(integrationSnippet, '接口调用示例')">复制示例</pf-button>
        </div>
        <pre class="p-3 rounded bg-black/5 text-[12px] overflow-x-auto leading-relaxed">{{ integrationSnippet }}</pre>
      </div>
    </div>
  </div>
</template>
