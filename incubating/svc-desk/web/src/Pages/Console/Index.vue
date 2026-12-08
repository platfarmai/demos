<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  myAgent: { type: Object, default: null },
  agents: { type: Array, default: () => [] },
  queues: { type: Array, default: () => [] },
  conversations: { type: Array, default: () => [] },
  tickets: { type: Array, default: () => [] },
  runtimeConfig: { type: Object, default: () => ({}) },
});

const tab = ref("inbox");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const currentPresence = ref(props.myAgent?.status || "offline");

const onlineAgentsCount = computed(
  () => (props.agents || []).filter((a) => a.status === "online").length
);
const poolConversationsCount = computed(
  () => (props.conversations || []).filter((c) => !c.assignedAgentId && c.status !== "resolved").length
);
const activeTicketsCount = computed(
  () => (props.tickets || []).filter((t) => !["closed", "refunded", "cancelled"].includes(t.status)).length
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
    only: ["myAgent", "agents", "queues", "conversations", "tickets", "runtimeConfig"],
  });
}

function formatCents(cents, currency = "USD") {
  return `${currency} ${(Number(cents || 0) / 100).toFixed(2)}`;
}

function formatTime(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function statusTone(st) {
  switch (st) {
    case "online":
    case "delivered":
    case "closed":
    case "resolved":
      return "ok";
    case "busy":
    case "away":
    case "assigned":
    case "claimed":
    case "in_progress":
    case "open":
    case "refunding":
      return "warn";
    case "offline":
    case "refunded":
    case "cancelled":
      return "danger";
    default:
      return "default";
  }
}

function agentLabel(agentId) {
  if (!agentId) return "抢单池（未分配）";
  const found = (props.agents || []).find((a) => a.id === agentId);
  return found ? `${found.displayName} (#${found.id})` : `座席 #${agentId}`;
}

async function apiJson(url, options = {}) {
  const res = await fetch(url, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(options.headers || {}) },
    ...options,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data.error || `HTTP ${res.status}`);
  }
  return data;
}

// ── Agent Presence Switcher ─────────────────────────────────────────

async function updateMyPresence(nextStatus) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson("/api/desk/agents/me/presence", {
      method: "POST",
      body: JSON.stringify({ status: nextStatus }),
    });
    currentPresence.value = data.agent?.status || nextStatus;
    flashOk(`当前座席状态已切换为 ${currentPresence.value}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 1: Omnichannel Inbox ────────────────────────────────────────

const inboxFilter = ref("all");
const selectedConvNo = ref("");
const activeConv = ref(null);
const convMessages = ref([]);
const replyText = ref("");
const replyInternal = ref(false);
const transferTargetId = ref("");
const transferNote = ref("");
const aiDraftMeta = ref(null);

const filteredConversations = computed(() => {
  const list = props.conversations || [];
  switch (inboxFilter.value) {
    case "pool":
      return list.filter((c) => !c.assignedAgentId && c.status !== "resolved");
    case "mine":
      return list.filter((c) => props.myAgent && c.assignedAgentId === props.myAgent.id && c.status !== "resolved");
    case "resolved":
      return list.filter((c) => c.status === "resolved");
    default:
      return list;
  }
});

async function selectConversation(conv) {
  selectedConvNo.value = conv.convNo;
  aiDraftMeta.value = null;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(conv.convNo)}/messages`);
    activeConv.value = data.conversation || conv;
    convMessages.value = data.messages || [];
  } catch (e) {
    errorMsg.value = e.message;
  }
}

async function claimConversation(convNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(convNo)}/claim`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    activeConv.value = data.conversation;
    flashOk(`已原子认领会话 ${convNo}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function transferConversation(convNo) {
  const targetId = Number(transferTargetId.value);
  if (!targetId) {
    errorMsg.value = "请选择目标转单座席";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(convNo)}/transfer`, {
      method: "POST",
      body: JSON.stringify({ targetAgentId: targetId, note: transferNote.value.trim() }),
    });
    activeConv.value = data.conversation;
    transferNote.value = "";
    flashOk(`会话 ${convNo} 已转交至 ${data.targetAgent?.displayName || targetId}`);
    await selectConversation(data.conversation);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function requestAIDraft(convNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(convNo)}/ai-draft`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    replyText.value = data.draft || "";
    replyInternal.value = false;
    aiDraftMeta.value = data;
    flashOk(`AI 草稿已生成（模型: ${data.model}${data.fallback ? " · 降级模式" : ""}）`);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function sendReply(convNo) {
  if (!replyText.value.trim()) {
    errorMsg.value = "回复内容不能为空";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(convNo)}/reply`, {
      method: "POST",
      body: JSON.stringify({
        text: replyText.value.trim(),
        isInternalNote: Boolean(replyInternal.value),
      }),
    });
    replyText.value = "";
    aiDraftMeta.value = null;
    if (data.message) convMessages.value.push(data.message);
    if (data.conversation) activeConv.value = data.conversation;
    flashOk(replyInternal.value ? "已保存内部备注（未下发给客户）" : "回复已发送至 svc-relay");
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function resolveConversation(convNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/conversations/${encodeURIComponent(convNo)}/resolve`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    activeConv.value = data.conversation;
    flashOk(`会话 ${convNo} 已结单并释放座席并发额度`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: SLA Fulfillment Tickets ──────────────────────────────────

const ticketForm = reactive({
  title: "",
  orderNo: "",
  payOrderNo: "",
  convNo: "",
  customerName: "",
  customerContact: "",
  queueKey: "default",
  priority: "normal",
  totalUnits: 10,
  totalCents: 10000,
  currency: "USD",
});
const lastCreatedTrack = ref(null);

const selectedTicketDetail = ref(null);
const progressForm = reactive({ deliveredUnits: 0, note: "" });
const proofForm = reactive({ fileId: "", fileUrl: "", caption: "" });
const refundForm = reactive({ refundCents: "", reason: "未完全履约按比例退款" });

async function createTicket() {
  if (!ticketForm.title.trim()) {
    errorMsg.value = "请填写工单标题";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson("/api/desk/tickets", {
      method: "POST",
      body: JSON.stringify({
        title: ticketForm.title.trim(),
        orderNo: ticketForm.orderNo.trim(),
        payOrderNo: ticketForm.payOrderNo.trim(),
        convNo: ticketForm.convNo.trim(),
        customerName: ticketForm.customerName.trim(),
        customerContact: ticketForm.customerContact.trim(),
        queueKey: ticketForm.queueKey.trim() || "default",
        priority: ticketForm.priority,
        totalUnits: Number(ticketForm.totalUnits) || 1,
        totalCents: Number(ticketForm.totalCents) || 0,
        currency: ticketForm.currency.trim() || "USD",
      }),
    });
    lastCreatedTrack.value = {
      ticketNo: data.ticket?.ticketNo,
      token: data.guestAccessToken,
      trackUrl: data.trackUrl,
    };
    ticketForm.title = "";
    ticketForm.orderNo = "";
    ticketForm.payOrderNo = "";
    flashOk(`已创建履约工单 ${data.ticket?.ticketNo}，已生成访客免登录追踪令牌`);
    reloadAll();
    if (data.ticket?.ticketNo) {
      await openTicket(data.ticket.ticketNo);
    }
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function openTicket(ticketNo) {
  errorMsg.value = "";
  try {
    const data = await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}`);
    selectedTicketDetail.value = data;
    progressForm.deliveredUnits = data.ticket?.deliveredUnits || 0;
  } catch (e) {
    errorMsg.value = e.message;
  }
}

async function claimTicket(ticketNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}/claim`, {
      method: "POST",
      body: JSON.stringify({}),
    });
    flashOk(`已认领工单 ${ticketNo}`);
    await openTicket(ticketNo);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function updateTicketProgress(ticketNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}/progress`, {
      method: "POST",
      body: JSON.stringify({
        deliveredUnits: Number(progressForm.deliveredUnits) || 0,
        note: progressForm.note.trim(),
      }),
    });
    progressForm.note = "";
    flashOk(`工单 ${ticketNo} 履约进度已更新`);
    await openTicket(ticketNo);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function attachProof(ticketNo) {
  const fid = Number(proofForm.fileId) || 0;
  const furl = proofForm.fileUrl.trim();
  if (!fid && !furl) {
    errorMsg.value = "请填写 svc-file 的 fileId 或凭证 URL";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}/proofs`, {
      method: "POST",
      body: JSON.stringify({ fileId: fid, fileUrl: furl, caption: proofForm.caption.trim() }),
    });
    proofForm.fileId = "";
    proofForm.fileUrl = "";
    proofForm.caption = "";
    flashOk(`已为工单 ${ticketNo} 挂载交付凭证`);
    await openTicket(ticketNo);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function deliverTicket(ticketNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}/deliver`, {
      method: "POST",
      body: JSON.stringify({ note: "Console deliver" }),
    });
    flashOk(`工单 ${ticketNo} 已标记交付完成`);
    await openTicket(ticketNo);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function triggerRefund(ticketNo) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const payload = { reason: refundForm.reason.trim() || "Proportional refund" };
    if (String(refundForm.refundCents).trim() !== "") {
      payload.refundCents = Number(refundForm.refundCents);
    }
    const data = await apiJson(`/api/desk/tickets/${encodeURIComponent(ticketNo)}/refund`, {
      method: "POST",
      body: JSON.stringify(payload),
    });
    refundForm.refundCents = "";
    flashOk(
      `已通过 svc-pay 退款 ${formatCents(data.refundCents, data.ticket?.currency)}${
        data.proportional ? "（按未交付比例自动核算）" : ""
      }`
    );
    await openTicket(ticketNo);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Agents & Queues Setup ────────────────────────────────────

const agentForm = reactive({
  userId: "",
  displayName: "",
  status: "online",
  skillsText: "billing, vip, technical",
  maxConcurrent: 5,
});

const queueForm = reactive({
  queueKey: "",
  name: "",
  routingStrategy: "least_loaded",
  requiredSkillsText: "",
  slaFirstResponseSec: 300,
  slaFulfillSec: 3600,
  aiAutoDraft: true,
});

function splitSkills(raw) {
  return String(raw || "")
    .split(/[,，\n]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

async function saveAgent() {
  const uid = Number(agentForm.userId);
  if (!uid) {
    errorMsg.value = "请填写座席用户 ID (userId)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson("/api/desk/agents", {
      method: "POST",
      body: JSON.stringify({
        userId: uid,
        displayName: agentForm.displayName.trim(),
        status: agentForm.status,
        skills: splitSkills(agentForm.skillsText),
        maxConcurrent: Number(agentForm.maxConcurrent) || 5,
      }),
    });
    flashOk(`已保存座席 ${data.agent?.displayName} (#${data.agent?.id})`);
    agentForm.userId = "";
    agentForm.displayName = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function saveQueue() {
  if (!queueForm.queueKey.trim() && !queueForm.name.trim()) {
    errorMsg.value = "请填写队列标识或名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const data = await apiJson("/api/desk/queues", {
      method: "POST",
      body: JSON.stringify({
        queueKey: queueForm.queueKey.trim(),
        name: queueForm.name.trim(),
        routingStrategy: queueForm.routingStrategy,
        requiredSkills: splitSkills(queueForm.requiredSkillsText),
        slaFirstResponseSec: Number(queueForm.slaFirstResponseSec) || 300,
        slaFulfillSec: Number(queueForm.slaFulfillSec) || 3600,
        aiAutoDraft: Boolean(queueForm.aiAutoDraft),
      }),
    });
    flashOk(`已创建路由队列 ${data.queue?.queueKey}`);
    queueForm.queueKey = "";
    queueForm.name = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar
      title="全渠道客服与 SLA 履约工单台"
      subtitle="svc-desk · 座席技能路由 · AI Copilot · 交付凭证闸门 · 比例退款"
    >
      <div slot="actions" class="flex items-center gap-2">
        <span class="text-xs pf-muted">我的座席状态:</span>
        <select
          class="w-40"
          :value="currentPresence"
          :disabled="busy"
          @change="updateMyPresence($event.target.value)"
        >
          <option value="online">online · 在线接单</option>
          <option value="busy">busy · 忙碌</option>
          <option value="away">away · 离开</option>
          <option value="offline">offline · 离线</option>
        </select>
        <pf-theme-toggle></pf-theme-toggle>
        <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
      </div>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="notice" tone="ok">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- KPI Summary -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">在线座席</div>
          <div class="pf-kpi-value text-emerald-600">{{ onlineAgentsCount }} / {{ agents.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">待认领抢单池</div>
          <div class="pf-kpi-value text-amber-600">{{ poolConversationsCount }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">进行中履约工单</div>
          <div class="pf-kpi-value text-blue-600">{{ activeTicketsCount }} / {{ tickets.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">交付凭证闸门 (svc-config)</div>
          <div class="mt-1 flex items-center gap-2">
            <pf-badge :tone="runtimeConfig.requireProofOnDeliver ? 'ok' : 'warn'">
              {{ runtimeConfig.requireProofOnDeliver ? "强制凭证" : "宽松模式" }}
            </pf-badge>
            <span class="text-xs pf-muted">{{ runtimeConfig.source || "env" }}</span>
          </div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'inbox' }" @click="tab = 'inbox'">
          全渠道收件箱 ({{ conversations.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'tickets' }" @click="tab = 'tickets'">
          SLA 履约工单 ({{ tickets.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'setup' }" @click="tab = 'setup'">
          座席与路由队列 ({{ agents.length }} / {{ queues.length }})
        </button>
      </div>

      <!-- TAB 1: Omnichannel Inbox -->
      <section v-if="tab === 'inbox'" class="grid grid-cols-1 lg:grid-cols-12 gap-5">
        <div class="lg:col-span-5 pf-card p-4 space-y-3">
          <div class="flex items-center justify-between gap-2">
            <h2 class="font-semibold text-sm">会话列表</h2>
            <select v-model="inboxFilter" class="pf-select text-xs py-1 px-2">
              <option value="all">全部会话</option>
              <option value="pool">抢单池（未分配）</option>
              <option value="mine">我的会话</option>
              <option value="resolved">已结单</option>
            </select>
          </div>
          <div v-if="filteredConversations.length === 0" class="text-sm text-slate-500 py-8 text-center">
            暂无会话（等待 svc-relay 接入消息）
          </div>
          <div class="space-y-2 max-h-[600px] overflow-y-auto">
            <div
              v-for="conv in filteredConversations"
              :key="conv.convNo"
              class="p-3 rounded-lg border cursor-pointer transition"
              :class="
                selectedConvNo === conv.convNo
                  ? 'border-blue-500 bg-blue-50/50'
                  : 'border-slate-200 hover:bg-slate-50'
              "
              @click="selectConversation(conv)"
            >
              <div class="flex items-center justify-between gap-2">
                <div class="font-medium text-sm truncate">
                  {{ conv.peerName || conv.externalPeerId || conv.convNo }}
                </div>
                <pf-badge :tone="statusTone(conv.status)">{{ conv.status }}</pf-badge>
              </div>
              <div class="text-xs text-slate-500 mt-1 flex items-center gap-2 flex-wrap">
                <span>{{ conv.channelKind || "channel" }}/{{ conv.channelCode || "-" }}</span>
                <span>·</span>
                <span>队列: {{ conv.queueKey }}</span>
                <span>·</span>
                <span>{{ agentLabel(conv.assignedAgentId) }}</span>
              </div>
              <div class="text-xs text-slate-700 mt-1 truncate">
                {{ conv.lastMsgPreview || "(空)" }}
              </div>
            </div>
          </div>
        </div>

        <div class="lg:col-span-7 pf-card p-4 flex flex-col gap-4">
          <div v-if="!activeConv" class="text-sm text-slate-500 py-16 text-center">
            选择左侧会话查看对话线程、使用 AI Copilot 草稿或回复客户
          </div>
          <template v-else>
            <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 pb-3">
              <div>
                <div class="font-semibold text-base">
                  {{ activeConv.peerName || activeConv.convNo }}
                  <span class="text-xs font-mono text-slate-500 ml-2">{{ activeConv.convNo }}</span>
                </div>
                <div class="text-xs text-slate-500 mt-0.5">
                  负责人: {{ agentLabel(activeConv.assignedAgentId) }} · 首响 SLA: {{ formatTime(activeConv.slaDeadline) }}
                </div>
              </div>
              <div class="flex flex-wrap items-center gap-2">
                <pf-button
                  v-if="!activeConv.assignedAgentId"
                  size="sm"
                  variant="primary"
                  :disabled="busy"
                  @click="claimConversation(activeConv.convNo)"
                >
                  原子抢单
                </pf-button>
                <pf-button
                  v-if="activeConv.status !== 'resolved'"
                  size="sm"
                  variant="ghost"
                  :disabled="busy"
                  @click="resolveConversation(activeConv.convNo)"
                >
                  结单
                </pf-button>
              </div>
            </div>

            <!-- Transfer bar -->
            <div class="flex flex-wrap items-center gap-2 bg-slate-50 p-2.5 rounded-lg border border-slate-200">
              <select v-model="transferTargetId" class="pf-select text-xs py-1 px-2">
                <option value="">转单给其他座席...</option>
                <option v-for="ag in agents" :key="ag.id" :value="ag.id">
                  {{ ag.displayName }} ({{ ag.status }} · {{ ag.activeCount }}/{{ ag.maxConcurrent }})
                </option>
              </select>
              <input
                v-model="transferNote"
                class="pf-input text-xs py-1 px-2 flex-1 min-w-[160px]"
                placeholder="可选转单内部说明"
              />
              <pf-button size="sm" variant="ghost" :disabled="busy" @click="transferConversation(activeConv.convNo)">
                确认转单
              </pf-button>
            </div>

            <!-- Messages Thread -->
            <div class="space-y-2.5 max-h-[340px] overflow-y-auto pr-1">
              <div
                v-for="m in convMessages"
                :key="m.id"
                class="p-3 rounded-lg border text-sm"
                :class="
                  m.isInternalNote
                    ? 'bg-amber-50 border-amber-200'
                    : m.direction === 'outbound'
                    ? 'bg-blue-50 border-blue-200 ml-8'
                    : 'bg-white border-slate-200 mr-8'
                "
              >
                <div class="flex items-center justify-between text-xs text-slate-500 mb-1">
                  <span class="font-medium">
                    {{ m.senderName || m.senderType }}
                    <pf-badge v-if="m.isInternalNote" tone="warn" class="ml-1">内部备注</pf-badge>
                  </span>
                  <span>{{ formatTime(m.createdAt) }}</span>
                </div>
                <div class="whitespace-pre-wrap text-slate-800">{{ m.text }}</div>
              </div>
            </div>

            <!-- AI Draft Citations -->
            <div v-if="aiDraftMeta" class="p-3 rounded-lg bg-indigo-50 border border-indigo-200 text-xs space-y-1">
              <div class="font-semibold text-indigo-900">
                AI Copilot 草稿 · {{ aiDraftMeta.model }}
                <span v-if="aiDraftMeta.fallback" class="text-amber-700 ml-1">(离线降级)</span>
              </div>
              <div v-for="(cit, idx) in aiDraftMeta.citations || []" :key="idx" class="text-indigo-800">
                [{{ cit.docTitle }}] {{ cit.snippet }}
              </div>
            </div>

            <!-- Reply Composer -->
            <div class="space-y-2 pt-2 border-t border-slate-200">
              <textarea
                v-model="replyText"
                rows="3"
                class="pf-input w-full text-sm p-2.5"
                placeholder="输入回复内容，或点击下方「AI Copilot 草稿」自动生成..."
              ></textarea>
              <div class="flex flex-wrap items-center justify-between gap-2">
                <label class="flex items-center gap-2 text-xs text-slate-600">
                  <input v-model="replyInternal" type="checkbox" />
                  仅内部备注（不下发至 svc-relay 外部渠道）
                </label>
                <div class="flex items-center gap-2">
                  <pf-button size="sm" variant="ghost" :disabled="busy" @click="requestAIDraft(activeConv.convNo)">
                    AI Copilot 草稿
                  </pf-button>
                  <pf-button size="sm" variant="primary" :disabled="busy" @click="sendReply(activeConv.convNo)">
                    {{ replyInternal ? "保存内部备注" : "发送回复" }}
                  </pf-button>
                </div>
              </div>
            </div>
          </template>
        </div>
      </section>

      <!-- TAB 2: SLA Fulfillment Tickets -->
      <section v-if="tab === 'tickets'" class="space-y-5">
        <div class="pf-card p-4 space-y-3">
          <h2 class="font-semibold text-sm">新建 SLA 履约工单</h2>
          <div class="grid grid-cols-1 md:grid-cols-4 gap-3 pf-form">
            <input v-model="ticketForm.title" class="pf-input text-sm" placeholder="工单标题 *" />
            <input v-model="ticketForm.orderNo" class="pf-input text-sm" placeholder="业务订单号 (orderNo)" />
            <input v-model="ticketForm.payOrderNo" class="pf-input text-sm" placeholder="svc-pay 支付单号 (payOrderNo)" />
            <input v-model="ticketForm.convNo" class="pf-input text-sm" placeholder="关联会话号 (可选)" />
            <input v-model="ticketForm.customerName" class="pf-input text-sm" placeholder="客户称呼" />
            <input v-model="ticketForm.totalUnits" type="number" min="1" class="pf-input text-sm" placeholder="总履约单位数" />
            <input v-model="ticketForm.totalCents" type="number" min="0" class="pf-input text-sm" placeholder="总金额（分）" />
            <div class="flex gap-2">
              <input v-model="ticketForm.currency" class="pf-input text-sm w-24" placeholder="USD" />
              <pf-button variant="primary" size="sm" :disabled="busy" @click="createTicket">创建工单</pf-button>
            </div>
          </div>
          <div v-if="lastCreatedTrack" class="p-3 rounded-lg bg-emerald-50 border border-emerald-200 text-xs space-y-1">
            <div class="font-semibold text-emerald-900">
              一次性访客追踪链接（{{ lastCreatedTrack.ticketNo }} · 数据库仅保存 SHA-256 哈希）:
            </div>
            <div class="font-mono break-all text-emerald-800">{{ lastCreatedTrack.trackUrl }}</div>
          </div>
        </div>

        <div class="grid grid-cols-1 lg:grid-cols-12 gap-5">
          <div class="lg:col-span-6 pf-card p-4">
            <h2 class="font-semibold text-sm mb-3">工单列表</h2>
            <div class="pf-table-scroll">
            <table class="pf-table w-full text-xs">
              <thead>
                <tr>
                  <th>工单号 / 标题</th>
                  <th>进度</th>
                  <th>金额</th>
                  <th>状态</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="tk in tickets" :key="tk.ticketNo">
                  <td>
                    <div class="font-mono font-medium">{{ tk.ticketNo }}</div>
                    <div class="text-slate-600">{{ tk.title }}</div>
                  </td>
                  <td>{{ tk.deliveredUnits }} / {{ tk.totalUnits }}</td>
                  <td>
                    <div>{{ formatCents(tk.totalCents, tk.currency) }}</div>
                    <div v-if="tk.refundedCents > 0" class="text-rose-600">
                      已退 {{ formatCents(tk.refundedCents, tk.currency) }}
                    </div>
                  </td>
                  <td><pf-badge :tone="statusTone(tk.status)">{{ tk.status }}</pf-badge></td>
                  <td>
                    <pf-button size="sm" variant="ghost" @click="openTicket(tk.ticketNo)">详情</pf-button>
                  </td>
                </tr>
              </tbody>
            </table>
            </div>
          </div>

          <div class="lg:col-span-6 pf-card p-4 space-y-4">
            <div v-if="!selectedTicketDetail" class="text-sm text-slate-500 py-14 text-center">
              点击左侧工单「详情」管理履约进度、svc-file 凭证闸门与 svc-pay 比例退款
            </div>
            <template v-else>
              <div class="flex items-center justify-between border-b border-slate-200 pb-3">
                <div>
                  <div class="font-semibold">
                    {{ selectedTicketDetail.ticket.title }}
                    <span class="font-mono text-xs text-slate-500 ml-2">{{ selectedTicketDetail.ticket.ticketNo }}</span>
                  </div>
                  <div class="text-xs text-slate-500 mt-0.5">
                    负责人: {{ agentLabel(selectedTicketDetail.ticket.assignedAgentId) }} ·
                    进度: {{ selectedTicketDetail.ticket.deliveredUnits }}/{{ selectedTicketDetail.ticket.totalUnits }} ·
                    SLA: {{ formatTime(selectedTicketDetail.ticket.slaDeadline) }}
                  </div>
                </div>
                <div class="flex gap-2">
                  <pf-button
                    v-if="!selectedTicketDetail.ticket.assignedAgentId"
                    size="sm"
                    variant="ghost"
                    :disabled="busy"
                    @click="claimTicket(selectedTicketDetail.ticket.ticketNo)"
                  >
                    认领
                  </pf-button>
                  <pf-button
                    size="sm"
                    variant="primary"
                    :disabled="busy"
                    @click="deliverTicket(selectedTicketDetail.ticket.ticketNo)"
                  >
                    交付完成
                  </pf-button>
                </div>
              </div>

              <!-- Progress Update -->
              <div class="bg-slate-50 p-3 rounded-lg space-y-2">
                <div class="text-xs font-semibold">更新履约进度</div>
                <div class="flex flex-wrap gap-2">
                  <input
                    v-model="progressForm.deliveredUnits"
                    type="number"
                    min="0"
                    :max="selectedTicketDetail.ticket.totalUnits"
                    class="pf-input text-xs w-28"
                  />
                  <input v-model="progressForm.note" class="pf-input text-xs flex-1" placeholder="阶段备注" />
                  <pf-button size="sm" variant="ghost" :disabled="busy" @click="updateTicketProgress(selectedTicketDetail.ticket.ticketNo)">
                    保存进度
                  </pf-button>
                </div>
              </div>

              <!-- Proof Gate (svc-file) -->
              <div class="bg-slate-50 p-3 rounded-lg space-y-2">
                <div class="text-xs font-semibold">
                  交付凭证（svc-file）· 已挂载 {{ (selectedTicketDetail.proofs || []).length }} 份
                </div>
                <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
                  <input v-model="proofForm.fileId" type="number" class="pf-input text-xs" placeholder="svc-file ID" />
                  <input v-model="proofForm.fileUrl" class="pf-input text-xs" placeholder="或文件 URL" />
                  <input v-model="proofForm.caption" class="pf-input text-xs" placeholder="凭证说明" />
                </div>
                <pf-button size="sm" variant="ghost" :disabled="busy" @click="attachProof(selectedTicketDetail.ticket.ticketNo)">
                  挂载交付凭证
                </pf-button>
                <ul v-if="(selectedTicketDetail.proofs || []).length" class="text-xs space-y-1 pt-1">
                  <li v-for="p in selectedTicketDetail.proofs" :key="p.id" class="text-slate-700">
                    #{{ p.id }} · fileId={{ p.fileId }} · {{ p.fileUrl || "-" }} · {{ p.caption }}
                  </li>
                </ul>
              </div>

              <!-- Proportional Refund (svc-pay) -->
              <div class="bg-rose-50 border border-rose-200 p-3 rounded-lg space-y-2">
                <div class="text-xs font-semibold text-rose-900">按未履约比例退款（直连 svc-pay + svc-audit）</div>
                <div class="flex flex-wrap gap-2">
                  <input
                    v-model="refundForm.refundCents"
                    type="number"
                    min="1"
                    class="pf-input text-xs w-40"
                    placeholder="留空自动按未交付比例算"
                  />
                  <input v-model="refundForm.reason" class="pf-input text-xs flex-1" placeholder="退款原因" />
                  <pf-button size="sm" variant="danger" :disabled="busy" @click="triggerRefund(selectedTicketDetail.ticket.ticketNo)">
                    发起退款
                  </pf-button>
                </div>
              </div>

              <!-- Events -->
              <div class="space-y-1">
                <div class="text-xs font-semibold text-slate-600">事件轨迹</div>
                <div
                  v-for="ev in selectedTicketDetail.events || []"
                  :key="ev.id"
                  class="text-xs text-slate-600 flex justify-between border-b border-slate-100 py-1"
                >
                  <span>
                    <strong class="text-slate-800">{{ ev.eventType }}</strong> · {{ ev.actorName }}
                  </span>
                  <span>{{ formatTime(ev.createdAt) }}</span>
                </div>
              </div>
            </template>
          </div>
        </div>
      </section>

      <!-- TAB 3: Agents & Queues Setup -->
      <section v-if="tab === 'setup'" class="grid grid-cols-1 lg:grid-cols-2 gap-5">
        <div class="pf-card p-4 space-y-4">
          <h2 class="font-semibold text-sm">座席管理与技能负载</h2>
          <div class="grid grid-cols-2 gap-2 pf-form">
            <input v-model="agentForm.userId" type="number" class="pf-input text-xs" placeholder="用户 ID (userId) *" />
            <input v-model="agentForm.displayName" class="pf-input text-xs" placeholder="座席昵称" />
            <select v-model="agentForm.status" class="pf-select text-xs">
              <option value="online">online</option>
              <option value="busy">busy</option>
              <option value="away">away</option>
              <option value="offline">offline</option>
            </select>
            <input v-model="agentForm.maxConcurrent" type="number" min="1" class="pf-input text-xs" placeholder="最大并发数" />
            <input
              v-model="agentForm.skillsText"
              class="pf-input text-xs col-span-2"
              placeholder="技能标签（逗号分隔，如 billing, vip, en）"
            />
          </div>
          <pf-button size="sm" variant="primary" :disabled="busy" @click="saveAgent">新增 / 更新座席</pf-button>

          <div class="pf-table-scroll">
          <table class="pf-table w-full text-xs">
            <thead>
              <tr>
                <th>座席</th>
                <th>状态</th>
                <th>技能</th>
                <th>并发负载</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ag in agents" :key="ag.id">
                <td>{{ ag.displayName }} (uid:{{ ag.userId }})</td>
                <td><pf-badge :tone="statusTone(ag.status)">{{ ag.status }}</pf-badge></td>
                <td>{{ (ag.skills || []).join(", ") || "-" }}</td>
                <td>{{ ag.activeCount }} / {{ ag.maxConcurrent }}</td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>

        <div class="pf-card p-4 space-y-4">
          <h2 class="font-semibold text-sm">路由队列与 SLA 策略</h2>
          <div class="grid grid-cols-2 gap-2 pf-form">
            <input v-model="queueForm.queueKey" class="pf-input text-xs" placeholder="队列 Key (如 vip-billing)" />
            <input v-model="queueForm.name" class="pf-input text-xs" placeholder="队列名称" />
            <select v-model="queueForm.routingStrategy" class="pf-select text-xs">
              <option value="least_loaded">least_loaded（最少并发优先）</option>
              <option value="round_robin">round_robin（轮询分配）</option>
              <option value="manual">manual（人工抢单池）</option>
            </select>
            <input
              v-model="queueForm.requiredSkillsText"
              class="pf-input text-xs"
              placeholder="必需技能（逗号分隔）"
            />
            <input
              v-model="queueForm.slaFirstResponseSec"
              type="number"
              class="pf-input text-xs"
              placeholder="首响 SLA 秒数"
            />
            <input
              v-model="queueForm.slaFulfillSec"
              type="number"
              class="pf-input text-xs"
              placeholder="履约 SLA 秒数"
            />
          </div>
          <label class="flex items-center gap-2 text-xs text-slate-600">
            <input v-model="queueForm.aiAutoDraft" type="checkbox" />
            启用 AI Copilot 自动草稿建议
          </label>
          <pf-button size="sm" variant="primary" :disabled="busy" @click="saveQueue">创建路由队列</pf-button>

          <div class="pf-table-scroll">
          <table class="pf-table w-full text-xs">
            <thead>
              <tr>
                <th>队列</th>
                <th>策略</th>
                <th>技能要求</th>
                <th>SLA (首响/履约)</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="q in queues" :key="q.id">
                <td>{{ q.name }} ({{ q.queueKey }})</td>
                <td>{{ q.routingStrategy }}</td>
                <td>{{ (q.requiredSkills || []).join(", ") || "无" }}</td>
                <td>{{ q.slaFirstResponseSec }}s / {{ q.slaFulfillSec }}s</td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </section>
    </div>
  </div>
</template>
