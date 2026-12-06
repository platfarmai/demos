<script setup>
import { computed, onMounted, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  plans: { type: Array, default: () => [] },
  currentSub: { type: Object, default: null },
  orders: { type: Array, default: () => [] },
  redeemCodes: { type: Array, default: () => [] },
  redemptions: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("plans");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const mockPayOrderNo = ref("");
const liveCurrent = ref(null);

const effectiveCurrent = computed(() => liveCurrent.value || props.currentSub);

onMounted(() => {
  if (typeof window !== "undefined") {
    const params = new URLSearchParams(window.location.search);
    const mp = params.get("mockPay");
    if (mp) {
      mockPayOrderNo.value = mp;
      tab.value = "orders";
    }
  }
});

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 4000);
}

function formatPrice(cents, currency = "CNY") {
  const n = Number(cents || 0) / 100;
  const sym = currency === "USD" ? "$" : "¥";
  return `${sym}${n.toFixed(2)}`;
}

function formatTime(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

async function copyText(text, label = "内容") {
  try {
    await navigator.clipboard.writeText(text);
    flashOk(`已复制${label}`);
  } catch {
    flashOk(text);
  }
}

async function refreshLiveCurrent() {
  try {
    const res = await fetch("/api/sub/current", { credentials: "same-origin" });
    if (res.ok) {
      liveCurrent.value = await res.json();
    }
  } catch {
    // Ignore background refresh error
  }
}

function reloadAll() {
  liveCurrent.value = null;
  router.reload({
    only: ["plans", "currentSub", "orders", "redeemCodes", "redemptions"],
  });
}

// ── Tab 1: Plan Tier Management ─────────────────────────────────────

const planForm = reactive({
  code: "",
  name: "",
  interval: "month",
  priceCents: 4900,
  currency: "CNY",
  grantCredits: 5000,
  seatLimit: 5,
  featuresJson: '{"rpm":120,"ragDocs":500,"priorityQueue":true}',
  enabled: true,
  sortOrder: 20,
  editing: false,
});

function resetPlanForm() {
  planForm.code = "";
  planForm.name = "";
  planForm.interval = "month";
  planForm.priceCents = 4900;
  planForm.currency = "CNY";
  planForm.grantCredits = 5000;
  planForm.seatLimit = 5;
  planForm.featuresJson = '{"rpm":120,"ragDocs":500}';
  planForm.enabled = true;
  planForm.sortOrder = 40;
  planForm.editing = false;
}

function editPlan(p) {
  planForm.code = p.code;
  planForm.name = p.name;
  planForm.interval = p.interval || "month";
  planForm.priceCents = Number(p.priceCents || 0);
  planForm.currency = p.currency || "CNY";
  planForm.grantCredits = Number(p.grantCredits || 0);
  planForm.seatLimit = Number(p.seatLimit || 1);
  planForm.featuresJson = p.featuresJson || JSON.stringify(p.features || {}, null, 2);
  planForm.enabled = Boolean(p.enabled);
  planForm.sortOrder = Number(p.sortOrder || 0);
  planForm.editing = true;
  tab.value = "plans";
}

async function savePlan() {
  const code = planForm.code.trim().toLowerCase();
  if (!code) {
    errorMsg.value = "请填写套餐编码（如 enterprise、pro-year）";
    return;
  }
  try {
    JSON.parse(planForm.featuresJson || "{}");
  } catch {
    errorMsg.value = "权益 JSON 格式不合法，请检查括号与引号";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/sub/admin/plans/${encodeURIComponent(code)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: planForm.name || code,
        interval: planForm.interval,
        priceCents: Number(planForm.priceCents) || 0,
        currency: planForm.currency || "CNY",
        grantCredits: Number(planForm.grantCredits) || 0,
        seatLimit: Number(planForm.seatLimit) || 1,
        featuresJson: planForm.featuresJson || "{}",
        enabled: Boolean(planForm.enabled),
        sortOrder: Number(planForm.sortOrder) || 0,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存商业化套餐 ${code}`);
    resetPlanForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removePlan(code) {
  if (!confirm(`确定删除套餐 ${code} 吗？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/sub/admin/plans/${encodeURIComponent(code)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除套餐 ${code}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Checkout & Order Fulfillment ─────────────────────────────

const checkoutForm = reactive({
  planCode: "pro",
  channel: "sandbox",
});

async function createCheckout(planCodeOverride) {
  const planCode = planCodeOverride || checkoutForm.planCode;
  if (!planCode) {
    errorMsg.value = "请选择要订阅的套餐";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/sub/checkout", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        planCode,
        channel: checkoutForm.channel || "sandbox",
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.status === "paid") {
      flashOk(`0 元套餐已自动激活（订单号 ${data.orderNo}）`);
    } else {
      mockPayOrderNo.value = data.orderNo;
      flashOk(`订阅订单 ${data.orderNo} 已创建，可点击「模拟支付到账」测试幂等履约`);
    }
    tab.value = "orders";
    await refreshLiveCurrent();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function simulateFulfill(orderNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/sub/admin/orders/${encodeURIComponent(orderNo)}/fulfill`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (mockPayOrderNo.value === orderNo) {
      mockPayOrderNo.value = "";
    }
    if (data.duplicate) {
      flashOk(`幂等保护生效：订单 ${orderNo} 此前已履约，未重复加款或延期`);
    } else {
      flashOk(
        `✅ 订单 ${orderNo} 履约完成！已激活 ${data.order?.planCode} 并下发 ${data.creditsGranted} 额度`
      );
    }
    await refreshLiveCurrent();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Batch Redeem Code Pool ───────────────────────────────────

const batchForm = reactive({
  prefix: "PF",
  count: 5,
  batchName: "VIP-PROMO-2026",
  planCode: "pro",
  durationDays: 30,
  grantCredits: 2000,
  maxUses: 1,
  validDays: 90,
});

const latestBatchCodes = ref([]);

async function generateBatchCodes() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/sub/admin/redeem-codes/batch", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        prefix: batchForm.prefix || "PF",
        count: Number(batchForm.count) || 5,
        batchName: batchForm.batchName,
        planCode: batchForm.planCode,
        durationDays: Number(batchForm.durationDays) || 0,
        grantCredits: Number(batchForm.grantCredits) || 0,
        maxUses: Number(batchForm.maxUses) || 1,
        validDays: Number(batchForm.validDays) || 0,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    latestBatchCodes.value = data.codes || [];
    flashOk(`成功批量生成 ${data.count} 枚卡密（批次 ${data.batchName}）`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteRedeemCode(code) {
  if (!confirm(`确定作废删除卡密 ${code} 吗？`)) return;
  try {
    const res = await fetch(`/api/sub/admin/redeem-codes/${encodeURIComponent(code)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除卡密 ${code}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

// ── Tab 4: Live Code Redemption Desk ────────────────────────────────

const redeemInput = ref("");
const lastRedeemResult = ref(null);

function jumpRedeemWithCode(code) {
  redeemInput.value = code;
  tab.value = "redeem";
}

async function submitRedeem() {
  const code = redeemInput.value.trim().toUpperCase();
  if (!code) {
    errorMsg.value = "请输入兑换码（格式如 PF-XXXX-XXXX）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/sub/redeem", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ code }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    lastRedeemResult.value = data;
    redeemInput.value = "";
    flashOk(
      `🎉 卡密 ${data.code} 核销成功！获赠额度 +${data.grantedCredits}，套餐延长 +${data.durationDays} 天`
    );
    await refreshLiveCurrent();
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
    <pf-topbar title="商业化套餐阶梯、多租户订阅与卡密核销中心 (svc-sub)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Sandbox MockPay Prompt Banner -->
      <div
        v-if="mockPayOrderNo && isAdmin"
        class="pf-card mb-4 border-2 border-amber-500/60 flex items-center justify-between flex-wrap gap-3"
      >
        <div>
          <strong>🧪 沙箱收银台待确认订单：<code>{{ mockPayOrderNo }}</code></strong>
          <div class="pf-muted text-[12.5px]">
            当前处于零配置本地沙箱模式，点击右侧按钮将触发事务幂等履约、租户有效期顺延与
            <code>svc-billing</code> 钱包充值。
          </div>
        </div>
        <div class="flex gap-2">
          <pf-button
            variant="primary"
            size="sm"
            :loading="busy || undefined"
            @click="simulateFulfill(mockPayOrderNo)"
          >
            ⚡ 模拟支付到账
          </pf-button>
          <pf-button size="sm" @click="mockPayOrderNo = ''">稍后处理</pf-button>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'plans' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'plans'"
        >
          1. 套餐阶梯配置 ({{ plans.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'orders' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'orders'"
        >
          2. 订阅订单与履约 ({{ orders.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'codes' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'codes'"
        >
          3. 批量制卡与兑换码池 ({{ redeemCodes.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'redeem' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'redeem'"
        >
          4. 卡密在线兑换台
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 套餐阶梯配置                                             -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'plans'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div
            v-for="p in plans"
            :key="p.code"
            class="pf-card flex flex-col justify-between gap-3"
          >
            <div>
              <div class="flex items-center justify-between mb-1">
                <span class="font-semibold text-[16px]">{{ p.name }}</span>
                <pf-badge :tone="p.enabled ? 'ok' : 'warn'">
                  {{ p.enabled ? p.code : `${p.code} (停用)` }}
                </pf-badge>
              </div>
              <div class="text-[24px] font-bold my-2">
                {{ formatPrice(p.priceCents, p.currency) }}
                <span class="pf-muted text-[13px] font-normal">/ {{ p.interval }}</span>
              </div>
              <div class="text-[13px] flex flex-col gap-1">
                <div>🎁 获赠算力/积分：<strong>{{ p.grantCredits }}</strong> 额度</div>
                <div>👥 团队席位上限：<strong>{{ p.seatLimit }}</strong> 人</div>
                <div class="pf-muted text-[12px] break-all">
                  权益配额：<code>{{ p.featuresJson }}</code>
                </div>
              </div>
            </div>
            <div class="flex gap-2 flex-wrap pt-2">
              <pf-button size="sm" variant="primary" @click="createCheckout(p.code)">
                立即订阅测试
              </pf-button>
              <pf-button v-if="isAdmin" size="sm" @click="editPlan(p)">编辑</pf-button>
              <pf-button
                v-if="isAdmin && p.code !== 'free'"
                size="sm"
                variant="danger"
                @click="removePlan(p.code)"
              >
                删除
              </pf-button>
            </div>
          </div>
        </div>

        <!-- Admin Plan Form -->
        <div v-if="isAdmin" class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ planForm.editing ? `编辑商业化套餐：${planForm.code}` : "新增 / 更新套餐阶梯" }}
            </h2>
            <pf-button v-if="planForm.editing" size="sm" @click="resetPlanForm">取消编辑</pf-button>
          </div>

          <form class="pf-form" @submit.prevent="savePlan">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>套餐编码 (code)</label>
                <input
                  v-model="planForm.code"
                  :disabled="planForm.editing"
                  placeholder="如 pro / team / enterprise"
                />
              </div>
              <div class="pf-field">
                <label>套餐名称</label>
                <input v-model="planForm.name" placeholder="如 Enterprise 企业尊享年卡" />
              </div>
              <div class="pf-field">
                <label>计费周期</label>
                <select v-model="planForm.interval">
                  <option value="month">按月 (month · 30天)</option>
                  <option value="quarter">按季 (quarter · 90天)</option>
                  <option value="year">按年 (year · 365天)</option>
                  <option value="lifetime">买断永久 (lifetime)</option>
                </select>
              </div>
              <div class="pf-field">
                <label>排序权重 (越小越靠前)</label>
                <input v-model.number="planForm.sortOrder" type="number" />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>价格（分，4900 = ¥49.00）</label>
                <input v-model.number="planForm.priceCents" type="number" min="0" />
              </div>
              <div class="pf-field">
                <label>币种</label>
                <select v-model="planForm.currency">
                  <option value="CNY">CNY (人民币)</option>
                  <option value="USD">USD (美元)</option>
                </select>
              </div>
              <div class="pf-field">
                <label>随单赠送额度 (svc-billing)</label>
                <input v-model.number="planForm.grantCredits" type="number" min="0" />
              </div>
              <div class="pf-field">
                <label>席位上限 (seatLimit)</label>
                <input v-model.number="planForm.seatLimit" type="number" min="1" />
              </div>
            </div>

            <div class="pf-field">
              <label>动态权益配额 JSON（供各业务服务通过 GET /api/sub/current 实时读取）</label>
              <textarea v-model="planForm.featuresJson" rows="2" class="font-mono text-[12.5px]"></textarea>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="planForm.enabled" type="checkbox" />
                <span>对外上架启用</span>
              </label>
              <pf-button variant="primary" :loading="busy || undefined" @click="savePlan">
                保存套餐阶梯
              </pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 订阅订单与履约                                           -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'orders'" class="flex flex-col gap-4">
        <!-- Active Tenant Entitlement Summary Card -->
        <div v-if="effectiveCurrent" class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-3 mb-2">
            <div>
              <div class="pf-muted text-[12px]">
                当前租户 #{{ effectiveCurrent.tenantId }} 生效套餐权益
              </div>
              <div class="text-[20px] font-bold flex items-center gap-2">
                <span>{{ effectiveCurrent.plan?.name || effectiveCurrent.subscription?.planCode }}</span>
                <pf-badge tone="ok">{{ effectiveCurrent.subscription?.status || "active" }}</pf-badge>
              </div>
            </div>
            <div class="flex items-center gap-4 flex-wrap text-[13px]">
              <div>
                <div class="pf-muted text-[12px]">席位上限</div>
                <strong>{{ effectiveCurrent.subscription?.seatLimit }} 席</strong>
              </div>
              <div>
                <div class="pf-muted text-[12px]">当前周期到期日</div>
                <strong>{{ formatTime(effectiveCurrent.subscription?.currentPeriodEnd) }}</strong>
              </div>
              <div>
                <div class="pf-muted text-[12px]">钱包实时余额 (svc-billing)</div>
                <strong class="text-[15px]">{{ effectiveCurrent.walletBalance }}</strong>
                <pf-badge
                  :tone="effectiveCurrent.walletConnected ? 'ok' : 'warn'"
                  class="ml-1"
                >
                  {{ effectiveCurrent.walletConnected ? "已联动" : "离线兜底" }}
                </pf-badge>
              </div>
            </div>
          </div>
          <div class="pf-muted text-[12.5px]">
            生效配额参数：<code>{{ JSON.stringify(effectiveCurrent.features || {}) }}</code>
          </div>
        </div>

        <!-- Quick Checkout Launcher -->
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">发起订阅收单测试</h2>
          <div class="flex items-end gap-3 flex-wrap">
            <div class="pf-field min-w-[200px]">
              <label>目标套餐</label>
              <select v-model="checkoutForm.planCode">
                <option v-for="p in plans" :key="p.code" :value="p.code">
                  {{ p.name }} ({{ formatPrice(p.priceCents, p.currency) }} · 赠 {{ p.grantCredits }} 额度)
                </option>
              </select>
            </div>
            <div class="pf-field min-w-[180px]">
              <label>收款渠道 (svc-pay)</label>
              <select v-model="checkoutForm.channel">
                <option value="sandbox">Sandbox 本地沙箱</option>
                <option value="wechat">微信支付 v3</option>
                <option value="alipay">支付宝直连</option>
                <option value="stripe">Stripe 国际卡</option>
              </select>
            </div>
            <pf-button
              variant="primary"
              :loading="busy || undefined"
              @click="createCheckout()"
            >
              创建订阅订单
            </pf-button>
          </div>
        </div>

        <!-- Orders Table -->
        <div class="pf-card">
          <h2 class="m-0 mb-3 text-[16px] font-semibold">订阅订单与幂等履约流水</h2>
          <table class="pf-table">
            <thead>
              <tr>
                <th>订阅单号</th>
                <th>租户</th>
                <th>套餐 / 时长</th>
                <th>金额 / 赠送额度</th>
                <th>渠道</th>
                <th>状态</th>
                <th>创建时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!orders.length">
                <td colspan="8" class="pf-muted text-center">暂无订阅订单记录</td>
              </tr>
              <tr v-for="ord in orders" :key="ord.orderNo">
                <td><code>{{ ord.orderNo }}</code></td>
                <td>#{{ ord.tenantId }}</td>
                <td>
                  <strong>{{ ord.planCode }}</strong>
                  <span class="pf-muted text-[12px]"> ({{ ord.durationDays }}天)</span>
                </td>
                <td>
                  {{ formatPrice(ord.amountCents) }} /
                  <span class="text-emerald-500">+{{ ord.grantCredits }}</span>
                </td>
                <td><code>{{ ord.channel }}</code></td>
                <td>
                  <pf-badge :tone="ord.status === 'paid' ? 'ok' : 'warn'">
                    {{ ord.status }}
                  </pf-badge>
                </td>
                <td class="pf-muted text-[12px]">{{ formatTime(ord.createdAt) }}</td>
                <td class="flex gap-2">
                  <pf-button
                    v-if="isAdmin && ord.status === 'pending'"
                    size="sm"
                    variant="primary"
                    :loading="busy || undefined"
                    @click="simulateFulfill(ord.orderNo)"
                  >
                    模拟支付到账
                  </pf-button>
                  <span v-else class="pf-muted text-[12px]">
                    {{ ord.paidAt ? `已履约 ${formatTime(ord.paidAt)}` : "-" }}
                  </span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 批量制卡与兑换码池                                        -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'codes'" class="flex flex-col gap-4">
        <div v-if="isAdmin" class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">批量生成促销卡密 / VIP 兑换码</h2>
          <form class="pf-form" @submit.prevent="generateBatchCodes">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>卡密前缀</label>
                <input v-model="batchForm.prefix" placeholder="PF / VIP / PROMO" />
              </div>
              <div class="pf-field">
                <label>生成张数 (1..200)</label>
                <input v-model.number="batchForm.count" type="number" min="1" max="200" />
              </div>
              <div class="pf-field">
                <label>批次标识名称</label>
                <input v-model="batchForm.batchName" placeholder="如 黑五活动批次" />
              </div>
              <div class="pf-field">
                <label>赠送套餐等级（可留空仅赠额度）</label>
                <select v-model="batchForm.planCode">
                  <option value="">不变更套餐（纯充值卡）</option>
                  <option v-for="p in plans" :key="p.code" :value="p.code">
                    {{ p.name }} ({{ p.code }})
                  </option>
                </select>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>赠送套餐天数</label>
                <input v-model.number="batchForm.durationDays" type="number" min="0" />
              </div>
              <div class="pf-field">
                <label>赠送钱包额度 (grantCredits)</label>
                <input v-model.number="batchForm.grantCredits" type="number" min="0" />
              </div>
              <div class="pf-field">
                <label>单码最大核销租户数 (maxUses)</label>
                <input v-model.number="batchForm.maxUses" type="number" min="1" />
              </div>
              <div class="pf-field">
                <label>卡密有效天数（0=永不过期）</label>
                <input v-model.number="batchForm.validDays" type="number" min="0" />
              </div>
            </div>

            <div class="pf-toolbar">
              <pf-button variant="primary" :loading="busy || undefined" @click="generateBatchCodes">
                🎟️ 立即批量制卡
              </pf-button>
            </div>
          </form>

          <!-- Generated Batch Copy Box -->
          <div v-if="latestBatchCodes.length" class="mt-4 pt-3 border-t border-slate-500/20">
            <div class="flex items-center justify-between mb-2">
              <strong>本次新生成卡密（共 {{ latestBatchCodes.length }} 枚）</strong>
              <pf-button
                size="sm"
                variant="primary"
                @click="copyText(latestBatchCodes.join('\n'), `全部 ${latestBatchCodes.length} 枚卡密`)"
              >
                📋 一键复制全部卡密
              </pf-button>
            </div>
            <pre class="p-3 rounded bg-slate-900 text-emerald-400 text-[12.5px] overflow-x-auto">{{
              latestBatchCodes.join("\n")
            }}</pre>
          </div>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <h2 class="m-0 text-[16px] font-semibold">兑换码池与核销进度</h2>
            <pf-button
              v-if="redeemCodes.length"
              size="sm"
              @click="copyText(redeemCodes.map((c) => c.code).join('\n'), '当前列表全部卡密')"
            >
              一键复制列表全部卡密
            </pf-button>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>兑换码</th>
                <th>批次</th>
                <th>权益内容</th>
                <th>核销进度 (used/max)</th>
                <th>到期时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!redeemCodes.length">
                <td colspan="6" class="pf-muted text-center">暂无兑换码数据</td>
              </tr>
              <tr v-for="rc in redeemCodes" :key="rc.code">
                <td><code>{{ rc.code }}</code></td>
                <td>{{ rc.batchName || "-" }}</td>
                <td class="text-[13px]">
                  <span v-if="rc.planCode">{{ rc.planCode }} +{{ rc.durationDays }}天 </span>
                  <span v-if="rc.grantCredits > 0" class="text-emerald-500">
                    +{{ rc.grantCredits }} 额度
                  </span>
                </td>
                <td>
                  <pf-badge :tone="rc.usedCount >= rc.maxUses ? 'warn' : 'ok'">
                    {{ rc.usedCount }} / {{ rc.maxUses }}
                  </pf-badge>
                </td>
                <td class="pf-muted text-[12px]">
                  {{ rc.expiresAt ? formatTime(rc.expiresAt) : "长期有效" }}
                </td>
                <td class="flex gap-2">
                  <pf-button size="sm" @click="copyText(rc.code, rc.code)">复制</pf-button>
                  <pf-button
                    v-if="rc.usedCount < rc.maxUses"
                    size="sm"
                    variant="primary"
                    @click="jumpRedeemWithCode(rc.code)"
                  >
                    去兑换
                  </pf-button>
                  <pf-button
                    v-if="isAdmin"
                    size="sm"
                    variant="danger"
                    @click="deleteRedeemCode(rc.code)"
                  >
                    删除
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: 卡密在线兑换台                                           -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-1 text-[16px] font-semibold">在线卡密兑换核销台</h2>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            输入促销兑换码或 VIP 卡密立即核销，系统将在单事务内校验唯一性、顺延租户订阅有效期并向
            <code>svc-billing</code> 实时充值额度。
          </p>

          <form class="flex items-end gap-3 flex-wrap" @submit.prevent="submitRedeem">
            <div class="pf-field min-w-[280px]">
              <label>输入兑换码</label>
              <input
                v-model="redeemInput"
                class="font-mono uppercase"
                placeholder="PF-XXXX-XXXX"
              />
            </div>
            <pf-button variant="primary" :loading="busy || undefined" @click="submitRedeem">
              ✨ 立即核销兑换
            </pf-button>
          </form>

          <div
            v-if="lastRedeemResult"
            class="mt-4 p-3 rounded border border-emerald-500/50 text-[13px]"
          >
            <strong>最近一次兑换结果：</strong>
            卡密 <code>{{ lastRedeemResult.code }}</code> 已核销，套餐
            <code>{{ lastRedeemResult.planCode || "不变" }}</code> (+{{
              lastRedeemResult.durationDays
            }}天)，获赠额度 <strong>+{{ lastRedeemResult.grantedCredits }}</strong>。
          </div>
        </div>

        <!-- Live Refreshed Entitlement Snapshot -->
        <div v-if="effectiveCurrent" class="pf-card">
          <h3 class="m-0 mb-2 text-[15px] font-semibold">当前租户实时订阅与额度状态</h3>
          <div class="grid grid-cols-1 md:grid-cols-4 gap-3 text-[13px]">
            <div>
              <div class="pf-muted text-[12px]">生效套餐</div>
              <strong>{{ effectiveCurrent.plan?.name }} ({{ effectiveCurrent.subscription?.planCode }})</strong>
            </div>
            <div>
              <div class="pf-muted text-[12px]">套餐到期时间</div>
              <strong>{{ formatTime(effectiveCurrent.subscription?.currentPeriodEnd) }}</strong>
            </div>
            <div>
              <div class="pf-muted text-[12px]">席位上限</div>
              <strong>{{ effectiveCurrent.subscription?.seatLimit }} 人</strong>
            </div>
            <div>
              <div class="pf-muted text-[12px]">当前可用额度 (svc-billing)</div>
              <strong class="text-[16px]">{{ effectiveCurrent.walletBalance }}</strong>
            </div>
          </div>
        </div>

        <!-- Redemption History -->
        <div class="pf-card">
          <h3 class="m-0 mb-2 text-[15px] font-semibold">最近卡密核销记录</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>兑换码</th>
                <th>核销租户</th>
                <th>延长套餐</th>
                <th>获赠额度</th>
                <th>核销时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!redemptions.length">
                <td colspan="6" class="pf-muted text-center">暂无核销流水</td>
              </tr>
              <tr v-for="r in redemptions" :key="r.id">
                <td>#{{ r.id }}</td>
                <td><code>{{ r.code }}</code></td>
                <td>租户 #{{ r.tenantId }}</td>
                <td>{{ r.planCode || "-" }}</td>
                <td class="text-emerald-500">+{{ r.grantedCredits }}</td>
                <td class="pf-muted text-[12px]">{{ formatTime(r.createdAt) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
