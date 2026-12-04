<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  tab: { type: String, default: "channels" },
  channels: { type: Array, default: () => [] },
  orders: { type: Array, default: () => [] },
  refunds: { type: Array, default: () => [] },
  transfers: { type: Array, default: () => [] },
  summary: { type: Object, default: () => ({ byChannel: [], transferAmount: 0 }) },
  flash: { type: Object, default: () => ({}) },
});

const TABS = [
  { id: "channels", label: "收付渠道配置", only: ["channels", "tab"] },
  { id: "orders", label: "收款与原路退款", only: ["orders", "refunds", "summary", "tab"] },
  { id: "transfers", label: "付款 / 转账打款", only: ["transfers", "channels", "tab"] },
  { id: "playground", label: "收银联调台", only: ["channels", "orders", "tab"] },
];

const view = ref(props.tab || "channels");
watch(
  () => props.tab,
  (v) => {
    if (v) view.value = v;
  }
);

const localErr = ref("");
const localOk = ref("");
const editingChannel = ref(null);
const channelForm = ref({ enabled: true, values: {} });
const saving = ref(false);

// 退款弹窗状态
const refundTarget = ref(null);
const refundAmount = ref(0);
const refundReason = ref("管理员后台发起退款");

// 转账表单
const showTransferForm = ref(false);
const trForm = ref({
  ifCode: "sandbox",
  payeeAccount: "",
  payeeName: "",
  amount: 100,
  currency: "CNY",
  remark: "单笔打款",
});

// 联调下单表单
const playForm = ref({
  ifCode: "sandbox",
  amount: 990,
  currency: "USD",
  subject: "Pro Plan Subscription",
});
const lastCreatedOrder = ref(null);

const isAuthenticated = computed(() => !!props.auth?.authenticated);
const isAdmin = computed(() => !!props.auth?.isAdmin);
const flashError = computed(() => localErr.value || props.flash?.error || "");
const flashSuccess = computed(() => localOk.value || props.flash?.success || "");

function switchTab(t) {
  localErr.value = "";
  localOk.value = "";
  view.value = t.id;
  router.get("/api/pay/console", { tab: t.id }, { preserveState: true, preserveScroll: true, only: t.only });
}

function refreshCurrent() {
  const cur = TABS.find((x) => x.id === view.value) || TABS[0];
  router.reload({ only: cur.only });
}

function formatMoney(minor, currency = "CNY") {
  const cur = String(currency || "CNY").toUpperCase();
  if (["JPY", "KRW", "VND"].includes(cur)) return `${cur} ${minor}`;
  return `${cur} ${(Number(minor || 0) / 100).toFixed(2)}`;
}

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function regionLabel(r) {
  if (r === "global") return "🌎 全球出海";
  if (r === "cn") return "🇨🇳 国内直连";
  return "🧪 联调模拟";
}

function openChannelConfig(ch) {
  const copy = {};
  for (const f of ch.fields || []) {
    copy[f.key] = f.secret ? "" : ch.values?.[f.key] || "";
  }
  editingChannel.value = ch;
  channelForm.value = { enabled: !!ch.enabled, values: copy };
}

async function saveChannelConfig() {
  if (!editingChannel.value) return;
  localErr.value = "";
  saving.value = true;
  try {
    const resp = await fetch(`/api/pay/admin/channels/${encodeURIComponent(editingChannel.value.ifCode)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(channelForm.value),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "保存失败";
      return;
    }
    localOk.value = `${editingChannel.value.title} 配置已加密保存`;
    editingChannel.value = null;
    refreshCurrent();
  } catch (e) {
    localErr.value = String(e.message || e);
  } finally {
    saving.value = false;
  }
}

async function copyText(txt) {
  try {
    await navigator.clipboard.writeText(txt);
    localOk.value = "已复制到剪贴板";
    setTimeout(() => {
      localOk.value = "";
    }, 2000);
  } catch {
    // ignore
  }
}

async function syncOrder(ord) {
  localErr.value = "";
  try {
    const resp = await fetch(`/api/pay/v1/orders/${encodeURIComponent(ord.orderNo)}/sync`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "同步失败";
      return;
    }
    localOk.value = `订单 ${ord.orderNo} 已同步，当前状态: ${data.state}`;
    refreshCurrent();
  } catch (e) {
    localErr.value = String(e.message || e);
  }
}

async function closeOrder(ord) {
  localErr.value = "";
  const resp = await fetch(`/api/pay/v1/orders/${encodeURIComponent(ord.orderNo)}/close`, {
    method: "POST",
    credentials: "same-origin",
  });
  const data = await resp.json();
  if (!resp.ok) {
    localErr.value = data.error || "关单失败";
    return;
  }
  localOk.value = `订单 ${ord.orderNo} 已关闭`;
  refreshCurrent();
}

function openRefundDialog(ord) {
  refundTarget.value = ord;
  refundAmount.value = ord.amount - (ord.refundedAmount || 0);
  refundReason.value = "后台发起原路退款";
}

async function submitRefund() {
  if (!refundTarget.value) return;
  localErr.value = "";
  saving.value = true;
  try {
    const resp = await fetch("/api/pay/v1/refunds", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        orderNo: refundTarget.value.orderNo,
        mchRefundNo: `mref_${Date.now()}`,
        amount: Number(refundAmount.value),
        reason: refundReason.value,
      }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "退款失败";
      return;
    }
    localOk.value = `退款单 ${data.refundNo} 已提交，状态: ${data.state}`;
    refundTarget.value = null;
    refreshCurrent();
  } catch (e) {
    localErr.value = String(e.message || e);
  } finally {
    saving.value = false;
  }
}

async function submitTransfer() {
  localErr.value = "";
  if (!trForm.value.payeeAccount.trim() || Number(trForm.value.amount) <= 0) {
    localErr.value = "请填写收款方账号与正整数金额（分/cents）";
    return;
  }
  saving.value = true;
  try {
    const resp = await fetch("/api/pay/v1/transfers", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        mchTransferNo: `mtr_${Date.now()}`,
        ifCode: trForm.value.ifCode,
        amount: Number(trForm.value.amount),
        currency: trForm.value.currency,
        payeeAccount: trForm.value.payeeAccount.trim(),
        payeeName: trForm.value.payeeName.trim(),
        remark: trForm.value.remark.trim(),
      }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "打款失败";
      return;
    }
    localOk.value = `转账单 ${data.transferNo} 已提交，状态: ${data.state}`;
    showTransferForm.value = false;
    refreshCurrent();
  } catch (e) {
    localErr.value = String(e.message || e);
  } finally {
    saving.value = false;
  }
}

async function createPlayOrder() {
  localErr.value = "";
  saving.value = true;
  try {
    const resp = await fetch("/api/pay/v1/orders", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        mchOrderNo: `play_${Date.now()}`,
        ifCode: playForm.value.ifCode,
        amount: Number(playForm.value.amount),
        currency: playForm.value.currency,
        subject: playForm.value.subject,
      }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "创建测试单失败";
      return;
    }
    lastCreatedOrder.value = data;
    localOk.value = `测试订单创建成功: ${data.orderNo}`;
    refreshCurrent();
  } catch (e) {
    localErr.value = String(e.message || e);
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="收付中心 (Stripe · PayPal · 微信 · 支付宝 · 易支付)">
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="isAdmin" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="refreshCurrent">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flashError" tone="danger" class="mb-4">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok" class="mb-4">{{ flashSuccess }}</pf-alert>

      <div v-if="!isAuthenticated || !isAdmin" class="pf-card mt-4">
        <p class="m-0 mb-2 font-semibold">需要平台管理员登录态</p>
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）使用管理员账号登录。</p>
      </div>

      <template v-else>
        <!-- 顶部导航页签 -->
        <nav class="pay-nav mb-4" role="tablist">
          <button
            v-for="t in TABS"
            :key="t.id"
            type="button"
            class="pay-nav-btn"
            :class="{ active: view === t.id }"
            @click="switchTab(t)"
          >
            {{ t.label }}
          </button>
        </nav>

        <!-- 1. 收付渠道配置 -->
        <div v-if="view === 'channels'" class="flex flex-col gap-4">
          <div v-if="editingChannel" class="pf-card">
            <h3 class="m-0 mb-3 text-[16px] font-semibold">配置渠道：{{ editingChannel.title }}</h3>
            <form class="pf-form" @submit.prevent="saveChannelConfig">
              <div class="pf-field mb-3">
                <label>启用状态</label>
                <select v-model="channelForm.enabled">
                  <option :value="true">启用该渠道</option>
                  <option :value="false">停用该渠道</option>
                </select>
              </div>
              <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
                <div v-for="f in editingChannel.fields" :key="f.key" class="pf-field" :class="{ 'md:col-span-2': f.multiline }">
                  <label>
                    {{ f.label }}
                    <span v-if="f.required" class="text-red-500">*</span>
                  </label>
                  <textarea
                    v-if="f.multiline"
                    v-model="channelForm.values[f.key]"
                    rows="3"
                    :placeholder="f.secret && editingChannel.values?.[f.key] ? '已加密保存，留空表示不修改' : f.placeholder"
                  ></textarea>
                  <input
                    v-else
                    v-model="channelForm.values[f.key]"
                    :type="f.secret ? 'password' : 'text'"
                    :placeholder="f.secret && editingChannel.values?.[f.key] ? '已加密保存，留空表示不修改' : f.placeholder"
                    autocomplete="off"
                  />
                  <span v-if="f.hint" class="text-[12px] pf-muted">{{ f.hint }}</span>
                </div>
              </div>
              <div class="pf-toolbar mt-4">
                <pf-button variant="primary" :loading="saving || undefined" @click="saveChannelConfig">AES-GCM 加密保存</pf-button>
                <pf-button variant="ghost" @click="editingChannel = null">取消</pf-button>
              </div>
            </form>
          </div>

          <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
            <div v-for="ch in channels" :key="ch.ifCode" class="pf-card flex flex-col justify-between gap-3">
              <div>
                <div class="flex items-center justify-between gap-2">
                  <div>
                    <span class="font-semibold text-[16px]">{{ ch.title }}</span>
                    <span class="pf-code ml-2">{{ ch.ifCode }}</span>
                  </div>
                  <pf-badge :tone="ch.enabled && ch.configured ? 'ok' : 'default'">
                    {{ ch.enabled && ch.configured ? "🟢 已启用" : "⚪ 未启用" }}
                  </pf-badge>
                </div>
                <div class="mt-1.5 text-[12px]">
                  <pf-badge tone="info" class="mr-2">{{ regionLabel(ch.region) }}</pf-badge>
                  <pf-badge v-if="ch.supportsPayout">支持单笔打款</pf-badge>
                </div>
                <p class="pf-muted text-[13px] mt-2 mb-2">{{ ch.desc }}</p>
                <div v-if="ch.ifCode !== 'sandbox'" class="text-[12px] pf-muted break-all">
                  异步回调 URL：<span class="pf-code">{{ ch.webhookUrl }}</span>
                  <pf-button size="sm" variant="ghost" class="ml-1" @click="copyText(ch.webhookUrl)">复制</pf-button>
                </div>
              </div>
              <div class="pf-toolbar pt-2 border-t border-[var(--pf-border)]">
                <pf-button size="sm" variant="primary" @click="openChannelConfig(ch)">
                  {{ ch.fields?.length ? "配置密钥 / 开关" : "启用 / 停用" }}
                </pf-button>
              </div>
            </div>
          </div>
        </div>

        <!-- 2. 收款与原路退款 -->
        <div v-else-if="view === 'orders'" class="flex flex-col gap-4">
          <div v-if="summary?.byChannel?.length" class="pf-card flex flex-wrap gap-6">
            <div v-for="item in summary.byChannel" :key="`${item.ifCode}-${item.currency}`">
              <div class="pf-muted text-[12px]">{{ item.ifCode.toUpperCase() }} ({{ item.currency }}) 已收款 {{ item.paidCount }} 笔</div>
              <div class="text-[20px] font-bold mt-0.5">{{ formatMoney(item.paidAmount, item.currency) }}</div>
              <div class="pf-muted text-[12px]">已退: {{ formatMoney(item.refundedAmount, item.currency) }}</div>
            </div>
          </div>

          <div v-if="refundTarget" class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">发起原路退款：{{ refundTarget.orderNo }}</h3>
            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>退款金额（最小单位 分/cents）</label>
                <input v-model="refundAmount" type="number" min="1" :max="refundTarget.amount - refundTarget.refundedAmount" />
              </div>
              <div class="pf-field">
                <label>退款原因</label>
                <input v-model="refundReason" />
              </div>
            </div>
            <div class="pf-toolbar mt-3">
              <pf-button variant="danger" :loading="saving || undefined" @click="submitRefund">确认原路退回</pf-button>
              <pf-button variant="ghost" @click="refundTarget = null">取消</pf-button>
            </div>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">收款订单流水</h3>
            <table class="pf-table">
              <thead>
                <tr>
                  <th>平台单号 / 商户单号</th>
                  <th>渠道</th>
                  <th>实收 / 已退</th>
                  <th>标题</th>
                  <th>状态</th>
                  <th>创建时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="o in orders" :key="o.orderNo">
                  <td class="text-[12px]">
                    <div class="pf-code">{{ o.orderNo }}</div>
                    <div class="pf-muted">{{ o.mchOrderNo }}</div>
                  </td>
                  <td><pf-badge>{{ o.ifCode }}</pf-badge></td>
                  <td>
                    <div class="font-semibold">{{ formatMoney(o.amount, o.currency) }}</div>
                    <div v-if="o.refundedAmount" class="text-[12px] pf-muted">已退 {{ formatMoney(o.refundedAmount, o.currency) }}</div>
                  </td>
                  <td>{{ o.subject || "—" }}</td>
                  <td>
                    <pf-badge :tone="o.state === 'SUCCESS' ? 'ok' : o.state === 'WAITING' ? 'info' : 'default'">
                      {{ o.state }}
                    </pf-badge>
                  </td>
                  <td class="pf-muted text-[12px]">{{ formatTime(o.createdAt) }}</td>
                  <td class="whitespace-nowrap space-x-1">
                    <a v-if="o.payUrl && o.state === 'WAITING'" :href="o.payUrl" target="_blank" class="text-[12px] mr-1">收银页↗</a>
                    <pf-button v-if="o.state === 'WAITING'" size="sm" variant="default" @click="syncOrder(o)">查单同步</pf-button>
                    <pf-button v-if="o.state === 'WAITING'" size="sm" variant="ghost" @click="closeOrder(o)">关单</pf-button>
                    <pf-button
                      v-if="o.state === 'SUCCESS' && o.refundedAmount < o.amount"
                      size="sm"
                      variant="danger"
                      @click="openRefundDialog(o)"
                    >
                      原路退款
                    </pf-button>
                  </td>
                </tr>
                <tr v-if="!orders.length">
                  <td colspan="7"><span class="pf-muted">（暂无收款订单）</span></td>
                </tr>
              </tbody>
            </table>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">退款单流水</h3>
            <table class="pf-table">
              <thead>
                <tr>
                  <th>退款单号</th>
                  <th>关联支付单</th>
                  <th>渠道</th>
                  <th>退款金额</th>
                  <th>状态</th>
                  <th>时间</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="rf in refunds" :key="rf.refundNo">
                  <td class="pf-code">{{ rf.refundNo }}</td>
                  <td class="pf-code">{{ rf.orderNo }}</td>
                  <td><pf-badge>{{ rf.ifCode }}</pf-badge></td>
                  <td>{{ formatMoney(rf.amount, rf.currency) }}</td>
                  <td><pf-badge :tone="rf.state === 'SUCCESS' ? 'ok' : rf.state === 'FAIL' ? 'danger' : 'info'">{{ rf.state }}</pf-badge></td>
                  <td class="pf-muted text-[12px]">{{ formatTime(rf.createdAt) }}</td>
                </tr>
                <tr v-if="!refunds.length">
                  <td colspan="6"><span class="pf-muted">（暂无退款记录）</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- 3. 付款 / 转账打款 -->
        <div v-else-if="view === 'transfers'" class="flex flex-col gap-4">
          <div class="pf-toolbar">
            <pf-button variant="primary" size="sm" @click="showTransferForm = !showTransferForm">
              {{ showTransferForm ? "收起打款表单" : "💸 发起单笔转账打款" }}
            </pf-button>
          </div>

          <div v-if="showTransferForm" class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">发起单笔打款（幂等防重）</h3>
            <form class="pf-form" @submit.prevent="submitTransfer">
              <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
                <div class="pf-field">
                  <label>打款渠道</label>
                  <select v-model="trForm.ifCode">
                    <option value="sandbox">sandbox (模拟秒到)</option>
                    <option value="stripe">stripe (Connect Transfer / Payout)</option>
                    <option value="paypal">paypal (Payouts 邮箱打款)</option>
                    <option value="wxpay">wxpay (微信商家转账到零钱)</option>
                    <option value="alipay">alipay (单笔转账到支付宝账户)</option>
                  </select>
                </div>
                <div class="pf-field">
                  <label>金额（最小单位 分/cents）</label>
                  <input v-model="trForm.amount" type="number" min="1" />
                </div>
                <div class="pf-field">
                  <label>币种</label>
                  <input v-model="trForm.currency" placeholder="CNY / USD" />
                </div>
                <div class="pf-field">
                  <label>收款账号 (acct_... / 邮箱 / openid / 支付宝号)</label>
                  <input v-model="trForm.payeeAccount" placeholder="必填" />
                </div>
                <div class="pf-field">
                  <label>收款人实名（支付宝可选校验）</label>
                  <input v-model="trForm.payeeName" />
                </div>
                <div class="pf-field">
                  <label>转账备注</label>
                  <input v-model="trForm.remark" />
                </div>
              </div>
              <div class="pf-toolbar mt-3">
                <pf-button variant="primary" :loading="saving || undefined" @click="submitTransfer">确认打款</pf-button>
                <pf-button variant="ghost" @click="showTransferForm = false">取消</pf-button>
              </div>
            </form>
          </div>

          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[15px] font-semibold">付款 / 转账单流水</h3>
            <table class="pf-table">
              <thead>
                <tr>
                  <th>转账单号</th>
                  <th>渠道</th>
                  <th>收款账号</th>
                  <th>金额</th>
                  <th>状态</th>
                  <th>备注</th>
                  <th>时间</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="tr in transfers" :key="tr.transferNo">
                  <td class="pf-code">{{ tr.transferNo }}</td>
                  <td><pf-badge>{{ tr.ifCode }}</pf-badge></td>
                  <td class="pf-code">{{ tr.payeeAccount }}</td>
                  <td class="font-semibold">{{ formatMoney(tr.amount, tr.currency) }}</td>
                  <td><pf-badge :tone="tr.state === 'SUCCESS' ? 'ok' : tr.state === 'FAIL' ? 'danger' : 'info'">{{ tr.state }}</pf-badge></td>
                  <td class="pf-muted">{{ tr.remark || tr.errMsg || "—" }}</td>
                  <td class="pf-muted text-[12px]">{{ formatTime(tr.createdAt) }}</td>
                </tr>
                <tr v-if="!transfers.length">
                  <td colspan="7"><span class="pf-muted">（暂无转账打款记录）</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- 4. 收银联调台 -->
        <div v-else-if="view === 'playground'" class="flex flex-col gap-4">
          <div class="pf-card">
            <h3 class="m-0 mb-3 text-[16px] font-semibold">一键创建联调测试单</h3>
            <form class="pf-form" @submit.prevent="createPlayOrder">
              <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
                <div class="pf-field">
                  <label>收款渠道</label>
                  <select v-model="playForm.ifCode">
                    <option value="sandbox">sandbox (免配置模拟收银)</option>
                    <option value="stripe">stripe (Stripe Checkout)</option>
                    <option value="paypal">paypal (PayPal Checkout)</option>
                    <option value="wxpay">wxpay (微信扫码)</option>
                    <option value="alipay">alipay (支付宝当面付)</option>
                    <option value="epay">epay (易支付)</option>
                  </select>
                </div>
                <div class="pf-field">
                  <label>金额（分 / cents）</label>
                  <input v-model="playForm.amount" type="number" min="1" />
                </div>
                <div class="pf-field">
                  <label>币种</label>
                  <input v-model="playForm.currency" placeholder="USD / CNY" />
                </div>
                <div class="pf-field">
                  <label>订单标题</label>
                  <input v-model="playForm.subject" />
                </div>
              </div>
              <div class="pf-toolbar mt-3">
                <pf-button variant="primary" :loading="saving || undefined" @click="createPlayOrder">生成支付单</pf-button>
              </div>
            </form>

            <div v-if="lastCreatedOrder" class="mt-4 pt-4 border-t border-[var(--pf-border)]">
              <div class="text-[14px] font-semibold mb-2">
                已创建订单 <span class="pf-code">{{ lastCreatedOrder.orderNo }}</span>（{{ lastCreatedOrder.currency }} {{ lastCreatedOrder.amountDecimal }}）
              </div>
              <div v-if="lastCreatedOrder.payUrl" class="flex items-center gap-3 flex-wrap">
                <a
                  :href="lastCreatedOrder.payUrl"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="px-3 py-1.5 rounded bg-blue-600 text-white text-[13px] no-underline"
                >
                  打开收银台完成支付 ↗
                </a>
                <span class="pf-code text-[12px] break-all">{{ lastCreatedOrder.payUrl }}</span>
              </div>
            </div>
          </div>
        </div>
      </template>
    </div>
  </div>
</template>

<style scoped>
.pay-nav {
  display: flex;
  gap: 4px;
  border-bottom: 1px solid var(--pf-border);
  overflow-x: auto;
}
.pay-nav-btn {
  appearance: none;
  background: transparent;
  border: 0;
  border-bottom: 2px solid transparent;
  margin-bottom: -1px;
  padding: 10px 14px;
  font: inherit;
  font-size: 14px;
  color: var(--pf-text-muted);
  cursor: pointer;
  white-space: nowrap;
}
.pay-nav-btn.active {
  color: var(--pf-accent);
  border-bottom-color: var(--pf-accent);
  font-weight: 600;
}
</style>
