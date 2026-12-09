<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  relayConfig: { type: Object, default: () => ({}) },
  channels: { type: Array, default: () => [] },
  conversations: { type: Array, default: () => [] },
  rules: { type: Array, default: () => [] },
  forwardLogs: { type: Array, default: () => [] },
});

const tab = ref("channels");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

// Conversations inspector state
const convFilterKind = ref("");
const convFilterStatus = ref("");
const selectedConvNo = ref("");
const threadMessages = ref([]);
const loadingMessages = ref(false);
const replyText = ref("");

// Channel create form
const channelForm = reactive({
  channelCode: "",
  name: "",
  kind: "wechat_kf",
  connectAppKey: "",
  externalAccountId: "",
  outboundUrl: "",
});

// Sandbox/manual inbound simulator
const inboundForm = reactive({
  channelCode: "",
  externalPeerId: "visitor_001",
  peerName: "测试访客",
  text: "",
});

// Forward rule form
const ruleForm = reactive({
  name: "转发到智能客服工单 (svc-desk)",
  channelPattern: "*",
  eventType: "message.inbound",
  targetUrl: "http://svc-desk:8080/api/desk/internal/inbound",
  authMode: "service_token",
  priority: 100,
});

const enabledChannelCount = computed(() => props.channels.filter((c) => c.enabled).length);
const openConvCount = computed(() => props.conversations.filter((c) => c.status === "open").length);
const okForwardCount = computed(() => props.forwardLogs.filter((l) => l.status === "ok").length);

const filteredConvs = computed(() =>
  props.conversations.filter((c) => {
    if (convFilterKind.value && c.kind !== convFilterKind.value) return false;
    if (convFilterStatus.value && c.status !== convFilterStatus.value) return false;
    return true;
  })
);

const selectedConv = computed(
  () => props.conversations.find((c) => c.convNo === selectedConvNo.value) || null
);

watch(
  () => props.channels,
  (list) => {
    if (!inboundForm.channelCode && list?.length) {
      inboundForm.channelCode = list[0].channelCode;
    }
  },
  { immediate: true }
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5000);
}

function reloadAll() {
  router.reload({ only: ["relayConfig", "channels", "conversations", "rules", "forwardLogs"] });
  if (selectedConvNo.value) {
    loadMessages(selectedConvNo.value);
  }
}

function kindLabel(kind) {
  switch (kind) {
    case "wechat_kf":
      return "微信客服";
    case "feishu":
      return "飞书机器人";
    case "discord":
      return "Discord Bot";
    case "livechat":
      return "网页 LiveChat";
    case "webhook":
      return "Webhook";
    case "sandbox":
      return "沙箱 Sandbox";
    default:
      return kind;
  }
}

function liveChatSnippet(ch) {
  const origin =
    props.relayConfig?.publicBase ||
    (typeof window !== "undefined" ? window.location.origin : "https://your-gateway.example.com");
  const apiBase = `${origin.replace(/\/+$/, "")}/api/relay`;
  return `<script src="${apiBase}/public/widget.js" data-channel="${ch.channelCode}" data-api-base="${apiBase}" data-title="${ch.name || "在线客服"}"><\/script>`;
}

async function copyText(txt, label) {
  try {
    await navigator.clipboard.writeText(txt);
    flashOk(`已复制 ${label}`);
  } catch {
    flashOk(txt);
  }
}

async function createChannel() {
  if (!channelForm.channelCode.trim()) {
    errorMsg.value = "请填写渠道编码 (channelCode)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const config = {};
    if (channelForm.kind === "webhook" && channelForm.outboundUrl.trim()) {
      config.outboundUrl = channelForm.outboundUrl.trim();
    }
    const res = await fetch("/api/relay/channels", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        channelCode: channelForm.channelCode.trim(),
        name: channelForm.name.trim() || channelForm.channelCode.trim(),
        kind: channelForm.kind,
        connectAppKey: channelForm.connectAppKey.trim(),
        externalAccountId: channelForm.externalAccountId.trim(),
        config,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    channelForm.channelCode = "";
    channelForm.name = "";
    channelForm.connectAppKey = "";
    channelForm.externalAccountId = "";
    channelForm.outboundUrl = "";
    flashOk(`已创建渠道 ${data.channel.channelCode}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function toggleChannel(ch) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/channels/${encodeURIComponent(ch.channelCode)}`, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ enabled: !ch.enabled }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`渠道 ${ch.channelCode} 已${data.channel.enabled ? "启用" : "停用"}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteChannel(ch) {
  if (!confirm(`确定删除渠道 ${ch.channelCode}？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/channels/${encodeURIComponent(ch.channelCode)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除渠道 ${ch.channelCode}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function syncWeChatKF(ch) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/channels/${encodeURIComponent(ch.channelCode)}/sync-kf`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({}),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    const r = data.result || {};
    flashOk(
      `微信客服同步完成 (${ch.channelCode})：拉取 ${r.fetched || 0} 条，新增 ${r.ingested || 0} 条，去重 ${r.duplicates || 0} 条，转发 ${r.forwarded || 0} 次`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function loadMessages(convNo) {
  selectedConvNo.value = convNo;
  loadingMessages.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/conversations/${encodeURIComponent(convNo)}/messages`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    threadMessages.value = data.messages || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    loadingMessages.value = false;
  }
}

async function sendReply() {
  if (!selectedConvNo.value || !replyText.value.trim()) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/relay/conversations/${encodeURIComponent(selectedConvNo.value)}/send`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({
          msgType: "text",
          text: replyText.value.trim(),
          senderName: props.auth?.username || "客服",
        }),
      }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    replyText.value = "";
    flashOk("回复消息已发送");
    await loadMessages(selectedConvNo.value);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function simulateInbound() {
  if (!inboundForm.channelCode || !inboundForm.text.trim()) {
    errorMsg.value = "请选择渠道并填写模拟入站消息内容";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/relay/channels/${encodeURIComponent(inboundForm.channelCode)}/inbound`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({
          externalPeerId: inboundForm.externalPeerId.trim() || "visitor_001",
          peerName: inboundForm.peerName.trim() || "测试访客",
          externalMsgId: `sim_${Date.now()}`,
          text: inboundForm.text.trim(),
        }),
      }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    inboundForm.text = "";
    flashOk(`已注入入站消息到会话 ${data.convNo}`);
    reloadAll();
    if (data.convNo) {
      await loadMessages(data.convNo);
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function createRule() {
  if (!ruleForm.targetUrl.trim()) {
    errorMsg.value = "请填写目标 URL (targetUrl)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/relay/rules", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: ruleForm.name.trim(),
        channelPattern: ruleForm.channelPattern.trim() || "*",
        eventType: ruleForm.eventType.trim() || "message.inbound",
        targetUrl: ruleForm.targetUrl.trim(),
        authMode: ruleForm.authMode,
        priority: Number(ruleForm.priority) || 100,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已创建转发规则 #${data.rule.id}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function toggleRule(rule) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/rules/${rule.id}`, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ enabled: !rule.enabled }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`规则 #${rule.id} 已${data.rule.enabled ? "启用" : "停用"}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteRule(rule) {
  if (!confirm(`确定删除转发规则「${rule.name}」？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/relay/rules/${rule.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除转发规则 #${rule.id}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function formatTime(v) {
  if (!v) return "-";
  try {
    return new Date(v).toLocaleString();
  } catch {
    return String(v);
  }
}

// ── Feishu Thread Bidirectional Bridge ──────────────────────────────
const feishuStatus = ref(null);
const feishuChats = ref([]);
const feishuLoading = ref(false);
const feishuForm = reactive({
  enabled: true,
  appId: "",
  appSecret: "",
  chatId: "",
  verificationToken: "",
  encryptKey: "",
  deskUrl: "",
});

async function loadFeishuStatus() {
  feishuLoading.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/relay/feishu/status", { credentials: "same-origin" });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    feishuStatus.value = data;
    feishuForm.enabled = Boolean(data.enabled);
    feishuForm.appId = data.appId || "";
    feishuForm.appSecret = "";
    feishuForm.chatId = data.chatId || "";
    feishuForm.verificationToken = "";
    feishuForm.encryptKey = "";
    feishuForm.deskUrl = data.deskUrl || "";
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    feishuLoading.value = false;
  }
}

async function fetchFeishuChats() {
  feishuLoading.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/relay/feishu/chats", { credentials: "same-origin" });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    feishuChats.value = data.items || [];
    if (!feishuChats.value.length) {
      flashOk("已连接飞书，但机器人尚未被拉入任何群聊，请先在飞书群中添加「客服中台」机器人后再拉取");
    } else {
      flashOk(`已拉取到 ${feishuChats.value.length} 个机器人所在飞书群聊`);
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    feishuLoading.value = false;
  }
}

async function saveFeishuConfig() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/relay/feishu/config", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        enabled: Boolean(feishuForm.enabled),
        appId: feishuForm.appId.trim(),
        appSecret: feishuForm.appSecret.trim(),
        chatId: feishuForm.chatId.trim(),
        verificationToken: feishuForm.verificationToken.trim(),
        encryptKey: feishuForm.encryptKey.trim(),
        deskUrl: feishuForm.deskUrl.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk("飞书桥接配置已加密保存至 svc-config 并立即生效");
    await loadFeishuStatus();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function sendFeishuTestCard() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/relay/feishu/test", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ chatId: feishuForm.chatId.trim() }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`测试卡片已发送至飞书群！（message_id: ${data.messageId || "ok"}）`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function openFeishuTab() {
  tab.value = "feishu";
  if (!feishuStatus.value) loadFeishuStatus();
}
</script>

<template>
  <div>
    <pf-topbar title="全渠道消息中转台 (svc-relay)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Architecture Banner -->
      <div class="pf-card mb-4">
        <div class="flex items-center justify-between flex-wrap gap-3">
          <div>
            <div class="flex items-center gap-2 mb-1">
              <h2 class="m-0 text-[15px] font-semibold">全渠道统一消息中转引擎</h2>
              <pf-badge tone="ok">零重复密钥 · 委托 svc-connect</pf-badge>
              <pf-badge>配置源：{{ relayConfig.configSource || "env" }}</pf-badge>
            </div>
            <div class="pf-muted text-[12.5px]">
              支持微信客服 (WeCom KF)、飞书、Discord、嵌入式 LiveChat、Webhook 与沙箱；实时事件经 <code>svc-realtime</code> 推送，入站消息按规则扇出到 <code>svc-desk</code> 等下游消费方。
            </div>
          </div>
          <div class="text-[12px] pf-muted">
            租户 #{{ auth.tenantId || 1 }} · {{ auth.username || "user" }}
          </div>
        </div>
      </div>

      <!-- KPI Summary -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">已启用渠道 / 总数</div>
          <div class="pf-kpi-value">
            <span class="text-emerald-600">{{ enabledChannelCount }}</span>
            <span class="text-[14px] pf-muted"> / {{ channels.length }}</span>
          </div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">进行中会话 (Open)</div>
          <div class="pf-kpi-value text-blue-600">{{ openConvCount }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">入站转发规则</div>
          <div class="pf-kpi-value">{{ rules.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">最近转发成功 / 总记录</div>
          <div class="pf-kpi-value">
            <span class="text-emerald-600">{{ okForwardCount }}</span>
            <span class="text-[14px] pf-muted"> / {{ forwardLogs.length }}</span>
          </div>
        </div>
      </div>

      <!-- Tabs -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'channels' }" @click="tab = 'channels'">
          1. 渠道接入与 LiveChat 嵌入 ({{ channels.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'conversations' }" @click="tab = 'conversations'">
          2. 会话与消息检视 ({{ conversations.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'rules' }" @click="tab = 'rules'">
          3. 转发规则与投递日志 ({{ rules.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'feishu' }" @click="openFeishuTab">
          4. 飞书群话题双向桥接
        </button>
      </div>

      <!-- Tab 1: Channels -->
      <div v-if="tab === 'channels'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">新建接入渠道</h3>
          <form class="pf-form" @submit.prevent="createChannel">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>渠道编码 (channelCode)</label>
                <input v-model="channelForm.channelCode" placeholder="如 kf_main / web_support / fs_bot" />
              </div>
              <div class="pf-field">
                <label>显示名称</label>
                <input v-model="channelForm.name" placeholder="如 官方微信客服" />
              </div>
              <div class="pf-field">
                <label>渠道类型 (kind)</label>
                <select v-model="channelForm.kind">
                  <option value="wechat_kf">微信客服 (wechat_kf)</option>
                  <option value="feishu">飞书机器人 (feishu)</option>
                  <option value="discord">Discord Bot (discord)</option>
                  <option value="livechat">网页 LiveChat (livechat)</option>
                  <option value="webhook">通用 Webhook (webhook)</option>
                  <option value="sandbox">零配置沙箱 (sandbox)</option>
                </select>
              </div>
              <div class="pf-field" v-if="['wechat_kf', 'feishu', 'discord'].includes(channelForm.kind)">
                <label>绑定 svc-connect 应用 (connectAppKey)</label>
                <input v-model="channelForm.connectAppKey" placeholder="如 wecom_kf / feishu_main / discord_bot" />
              </div>
              <div class="pf-field" v-if="['wechat_kf', 'feishu', 'discord'].includes(channelForm.kind)">
                <label>外部账号 ID（微信客服填 open_kfid）</label>
                <input v-model="channelForm.externalAccountId" placeholder="如 wk_xxxx" />
              </div>
              <div class="pf-field" v-if="channelForm.kind === 'webhook'">
                <label>出站回调地址 (outboundUrl)</label>
                <input v-model="channelForm.outboundUrl" placeholder="https://partner.example.com/relay/outbound" />
              </div>
            </div>
            <div class="mt-3">
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">创建渠道</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">渠道列表</h3>
          <div class="pf-table-scroll">
            <table class="pf-table">
            <thead>
              <tr>
                <th>编码 / 名称</th>
                <th>类型</th>
                <th>连接器 / 账号</th>
                <th>游标 / 状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!channels.length">
                <td colspan="5" class="pf-muted text-center">暂无接入渠道，请在上方创建</td>
              </tr>
              <tr v-for="ch in channels" :key="ch.id">
                <td>
                  <div class="font-semibold">{{ ch.name }}</div>
                  <div class="pf-muted text-[12px]"><code>{{ ch.channelCode }}</code></div>
                </td>
                <td><pf-badge>{{ kindLabel(ch.kind) }}</pf-badge></td>
                <td class="text-[12.5px]">
                  <div v-if="ch.connectAppKey">app: <code>{{ ch.connectAppKey }}</code></div>
                  <div v-if="ch.externalAccountId" class="pf-muted">id: <code>{{ ch.externalAccountId }}</code></div>
                  <div v-if="ch.kind === 'livechat'" class="mt-1">
                    <div class="pf-muted text-[11px] mb-1">嵌入脚本：</div>
                    <code class="text-[11px] break-all block bg-slate-100 p-1.5 rounded">{{ liveChatSnippet(ch) }}</code>
                    <pf-button size="sm" variant="default" class="mt-1" @click="copyText(liveChatSnippet(ch), 'LiveChat 嵌入代码')">
                      复制嵌入代码
                    </pf-button>
                  </div>
                </td>
                <td class="text-[12px]">
                  <pf-badge :tone="ch.enabled ? 'ok' : 'warn'">{{ ch.enabled ? "已启用" : "已停用" }}</pf-badge>
                  <div v-if="ch.cursorToken" class="pf-muted mt-1">cursor: <code>{{ ch.cursorToken }}</code></div>
                  <div v-if="ch.lastSyncAt" class="pf-muted">同步：{{ formatTime(ch.lastSyncAt) }}</div>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1.5">
                    <pf-button
                      v-if="ch.kind === 'wechat_kf'"
                      size="sm"
                      variant="primary"
                      :disabled="busy"
                      @click="syncWeChatKF(ch)"
                    >
                      同步微信客服
                    </pf-button>
                    <pf-button size="sm" variant="default" :disabled="busy" @click="toggleChannel(ch)">
                      {{ ch.enabled ? "停用" : "启用" }}
                    </pf-button>
                    <pf-button size="sm" variant="danger" :disabled="busy" @click="deleteChannel(ch)">
                      删除
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- Tab 2: Conversations & Message Inspector -->
      <div v-if="tab === 'conversations'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-2 text-[14px] font-semibold">快速模拟入站消息（测试沙箱 / Webhook / 转发规则）</h3>
          <form class="grid grid-cols-1 md:grid-cols-5 gap-2 items-end" @submit.prevent="simulateInbound">
            <div class="pf-field">
              <label>渠道</label>
              <select v-model="inboundForm.channelCode">
                <option v-for="ch in channels" :key="ch.channelCode" :value="ch.channelCode">
                  {{ ch.channelCode }} ({{ ch.kind }})
                </option>
              </select>
            </div>
            <div class="pf-field">
              <label>外部访客 ID</label>
              <input v-model="inboundForm.externalPeerId" placeholder="visitor_001" />
            </div>
            <div class="pf-field">
              <label>访客昵称</label>
              <input v-model="inboundForm.peerName" placeholder="测试访客" />
            </div>
            <div class="pf-field">
              <label>消息内容</label>
              <input v-model="inboundForm.text" placeholder="你好，想咨询套餐价格" />
            </div>
            <div>
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">注入入站</pf-button>
            </div>
          </form>
        </div>

        <div class="grid grid-cols-1 md:grid-cols-12 gap-4">
          <!-- Left: Conversations List -->
          <div class="pf-card md:col-span-5">
            <div class="flex items-center justify-between gap-2 mb-3 flex-wrap">
              <h3 class="m-0 text-[15px] font-semibold">会话列表</h3>
              <div class="flex gap-1.5">
                <select v-model="convFilterKind" class="text-[12px] px-2 py-1 rounded border">
                  <option value="">全部类型</option>
                  <option value="wechat_kf">wechat_kf</option>
                  <option value="feishu">feishu</option>
                  <option value="discord">discord</option>
                  <option value="livechat">livechat</option>
                  <option value="webhook">webhook</option>
                  <option value="sandbox">sandbox</option>
                </select>
                <select v-model="convFilterStatus" class="text-[12px] px-2 py-1 rounded border">
                  <option value="">全部状态</option>
                  <option value="open">open</option>
                  <option value="closed">closed</option>
                </select>
              </div>
            </div>

            <div class="flex flex-col gap-2 max-h-[520px] overflow-y-auto">
              <div v-if="!filteredConvs.length" class="pf-muted text-[13px] text-center py-6">
                暂无会话记录
              </div>
              <div
                v-for="conv in filteredConvs"
                :key="conv.convNo"
                @click="loadMessages(conv.convNo)"
                class="p-2.5 rounded border cursor-pointer transition"
                :class="selectedConvNo === conv.convNo ? 'border-blue-500 bg-blue-50/60' : 'border-slate-200 hover:bg-slate-50'"
              >
                <div class="flex items-center justify-between gap-2">
                  <span class="font-semibold text-[13.5px]">{{ conv.peerName || conv.externalPeerId }}</span>
                  <div class="flex items-center gap-1">
                    <pf-badge v-if="conv.unreadCount > 0" tone="warn">{{ conv.unreadCount }}</pf-badge>
                    <pf-badge>{{ conv.kind }}</pf-badge>
                  </div>
                </div>
                <div class="pf-muted text-[12px] mt-0.5 truncate">{{ conv.lastMsgPreview || "(无预览)" }}</div>
                <div class="flex items-center justify-between text-[11px] pf-muted mt-1">
                  <code>{{ conv.convNo }}</code>
                  <span>{{ conv.channelCode }}</span>
                </div>
              </div>
            </div>
          </div>

          <!-- Right: Message Thread & Quick Reply -->
          <div class="pf-card md:col-span-7 flex flex-col">
            <div class="flex items-center justify-between border-b pb-2 mb-3">
              <div v-if="selectedConv">
                <div class="font-semibold text-[14.5px]">
                  {{ selectedConv.peerName || selectedConv.externalPeerId }}
                  <pf-badge class="ml-1">{{ selectedConv.channelCode }}</pf-badge>
                </div>
                <div class="pf-muted text-[12px]">
                  <code>{{ selectedConv.convNo }}</code> · peer: <code>{{ selectedConv.externalPeerId }}</code>
                </div>
              </div>
              <div v-else class="pf-muted text-[13px]">请从左侧选择一个会话查看消息流</div>
            </div>

            <div class="flex-1 min-h-[340px] max-h-[420px] overflow-y-auto flex flex-col gap-2.5 pr-1">
              <div v-if="loadingMessages" class="pf-muted text-center py-8 text-[13px]">加载消息中...</div>
              <div v-else-if="selectedConv && !threadMessages.length" class="pf-muted text-center py-8 text-[13px]">
                该会话暂无消息
              </div>
              <div
                v-for="m in threadMessages"
                :key="m.id"
                class="p-2.5 rounded-lg border text-[13px] max-w-[85%]"
                :class="m.direction === 'outbound' ? 'self-end bg-blue-50 border-blue-200' : 'self-start bg-slate-50 border-slate-200'"
              >
                <div class="flex items-center gap-1.5 text-[11.5px] pf-muted mb-1">
                  <span class="font-semibold text-slate-700">{{ m.senderName || m.senderType }}</span>
                  <pf-badge :tone="m.direction === 'outbound' ? 'ok' : 'default'">{{ m.direction }}</pf-badge>
                  <pf-badge v-if="m.deliveryStatus === 'failed'" tone="danger">failed</pf-badge>
                  <span>{{ formatTime(m.createdAt) }}</span>
                </div>
                <div class="whitespace-pre-wrap break-words">{{ m.text || `[${m.msgType}]` }}</div>
                <div v-if="m.errorMsg" class="text-[11.5px] text-red-600 mt-1">错误：{{ m.errorMsg }}</div>
              </div>
            </div>

            <form v-if="selectedConv" class="flex gap-2 mt-3 pt-3 border-t" @submit.prevent="sendReply">
              <input
                v-model="replyText"
                class="flex-1 px-3 py-1.5 rounded border text-[13px]"
                placeholder="输入回复内容并通过当前渠道发送..."
              />
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy || !replyText.trim()">
                发送回复
              </pf-button>
            </form>
          </div>
        </div>
      </div>

      <!-- Tab 3: Forward Rules & Logs -->
      <div v-if="tab === 'rules'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">新增入站消息转发规则</h3>
          <form class="pf-form" @submit.prevent="createRule">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>规则名称</label>
                <input v-model="ruleForm.name" placeholder="如 转发到 svc-desk" />
              </div>
              <div class="pf-field">
                <label>渠道匹配模式 (channelPattern)</label>
                <input v-model="ruleForm.channelPattern" placeholder="* / kind:wechat_kf / web_support" />
              </div>
              <div class="pf-field">
                <label>事件类型 (eventType)</label>
                <input v-model="ruleForm.eventType" placeholder="message.inbound" />
              </div>
              <div class="pf-field md:col-span-2">
                <label>下游目标 URL (targetUrl)</label>
                <input v-model="ruleForm.targetUrl" placeholder="http://svc-desk:8080/api/desk/internal/inbound" />
              </div>
              <div class="pf-field">
                <label>鉴权方式 (authMode)</label>
                <select v-model="ruleForm.authMode">
                  <option value="service_token">service_token (PlatFarm 服务令牌)</option>
                  <option value="hmac">hmac (X-Relay-Signature)</option>
                  <option value="none">none (无鉴权)</option>
                </select>
              </div>
            </div>
            <div class="mt-3">
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">添加转发规则</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">转发规则列表</h3>
          <div class="pf-table-scroll">
            <table class="pf-table">
            <thead>
              <tr>
                <th>名称 / 优先级</th>
                <th>匹配模式</th>
                <th>目标地址</th>
                <th>鉴权 / 状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!rules.length">
                <td colspan="5" class="pf-muted text-center">暂无转发规则</td>
              </tr>
              <tr v-for="r in rules" :key="r.id">
                <td>
                  <div class="font-semibold">{{ r.name }}</div>
                  <div class="pf-muted text-[12px]">#{{ r.id }} · priority {{ r.priority }}</div>
                </td>
                <td class="text-[12.5px]">
                  <div>channel: <code>{{ r.channelPattern }}</code></div>
                  <div class="pf-muted">event: <code>{{ r.eventType }}</code></div>
                </td>
                <td class="text-[12.5px] break-all"><code>{{ r.targetUrl }}</code></td>
                <td>
                  <pf-badge>{{ r.authMode }}</pf-badge>
                  <pf-badge class="ml-1" :tone="r.enabled ? 'ok' : 'warn'">{{ r.enabled ? "启用" : "停用" }}</pf-badge>
                </td>
                <td>
                  <div class="flex gap-1.5">
                    <pf-button size="sm" variant="default" :disabled="busy" @click="toggleRule(r)">
                      {{ r.enabled ? "停用" : "启用" }}
                    </pf-button>
                    <pf-button size="sm" variant="danger" :disabled="busy" @click="deleteRule(r)">删除</pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">最近转发投递日志 (Forward Logs)</h3>
          <div class="pf-table-scroll">
            <table class="pf-table">
            <thead>
              <tr>
                <th>时间</th>
                <th>会话 / 消息</th>
                <th>目标地址</th>
                <th>状态 / HTTP</th>
                <th>错误信息</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!forwardLogs.length">
                <td colspan="5" class="pf-muted text-center">暂无转发日志</td>
              </tr>
              <tr v-for="l in forwardLogs" :key="l.id">
                <td class="text-[12px]">{{ formatTime(l.createdAt) }}</td>
                <td class="text-[12px]">
                  <code>{{ l.convNo }}</code>
                  <div class="pf-muted">msg #{{ l.msgId }} · rule #{{ l.ruleId }}</div>
                </td>
                <td class="text-[12px] break-all"><code>{{ l.targetUrl }}</code></td>
                <td>
                  <pf-badge :tone="l.status === 'ok' ? 'ok' : 'danger'">{{ l.status }}</pf-badge>
                  <span class="ml-1 text-[12px]">{{ l.httpStatus || "-" }}</span>
                </td>
                <td class="text-[12px] text-rose-600">{{ l.errorMsg || "-" }}</td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- Tab 4: Feishu Group Thread Bidirectional Bridge -->
      <div v-if="tab === 'feishu'" class="flex flex-col gap-4">
        <div class="pf-kpi-grid">
          <div class="pf-kpi">
            <div class="pf-kpi-label">飞书桥接状态</div>
            <div class="mt-1">
              <pf-badge :tone="feishuStatus?.enabled ? 'ok' : 'default'">
                {{ feishuStatus?.enabled ? "已开启双向桥接" : "未开启" }}
              </pf-badge>
            </div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">飞书机器人连通性</div>
            <div class="mt-1 flex items-center gap-2">
              <pf-badge :tone="feishuStatus?.tokenOk ? 'ok' : 'warn'">
                {{ feishuStatus?.tokenOk ? `在线 · ${feishuStatus.botName || "Bot"}` : "待配置/检测" }}
              </pf-badge>
            </div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">绑定客服群 (chat_id)</div>
            <div class="mt-1">
              <span class="pf-code">{{ feishuStatus?.chatId || "尚未选择群聊" }}</span>
            </div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">密钥存储方式</div>
            <div class="mt-1">
              <pf-badge tone="info">svc-config AES-256-GCM</pf-badge>
            </div>
          </div>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <div>
              <h3 class="m-0 text-[15px] font-semibold">飞书机器人与客服话题群配置</h3>
              <p class="pf-muted text-[12px] m-0 mt-1">
                买家发消息 → 自动向飞书群发交互卡片（后续追问自动归拢到同一 Thread 话题）；客服在飞书里回复该卡片 → 实时推回买家网页聊天框并自动打 ✅ 确认。
              </p>
            </div>
            <div class="flex gap-2">
              <pf-button size="sm" variant="default" :disabled="feishuLoading" @click="loadFeishuStatus">
                检测机器人状态
              </pf-button>
              <pf-button size="sm" variant="default" :disabled="feishuLoading" @click="fetchFeishuChats">
                一键拉取机器人所在群聊
              </pf-button>
            </div>
          </div>

          <form class="pf-form" @submit.prevent="saveFeishuConfig">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>飞书 App ID</label>
                <input v-model="feishuForm.appId" placeholder="cli_xxxxxxxxxxxx" />
              </div>
              <div class="pf-field">
                <label>
                  飞书 App Secret
                  <span v-if="feishuStatus?.hasSecret" class="pf-muted">（已加密托管，留空不变）</span>
                </label>
                <input
                  v-model="feishuForm.appSecret"
                  type="password"
                  :placeholder="feishuStatus?.hasSecret ? '••••••••••••（留空保持不变）' : '输入 App Secret，将加密入 svc-config'"
                />
              </div>
              <div class="pf-field">
                <label>目标飞书客服群 ID (chat_id)</label>
                <input v-model="feishuForm.chatId" placeholder="oc_xxxxxxxx（或点右上角一键拉取群聊）" />
              </div>
            </div>

            <div v-if="feishuChats.length" class="pf-field">
              <label>从机器人已加入的飞书群中快速选择</label>
              <select v-model="feishuForm.chatId">
                <option value="">-- 请选择目标客服群 --</option>
                <option v-for="ch in feishuChats" :key="ch.chatId" :value="ch.chatId">
                  {{ ch.name || "(未命名群)" }} · {{ ch.chatId }}
                </option>
              </select>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>
                  Verification Token（可选）
                  <span v-if="feishuStatus?.hasVerificationToken" class="pf-muted">（已设置）</span>
                </label>
                <input
                  v-model="feishuForm.verificationToken"
                  type="password"
                  :placeholder="feishuStatus?.hasVerificationToken ? '••••••••（留空不变）' : '飞书事件订阅页的 Verification Token'"
                />
              </div>
              <div class="pf-field">
                <label>
                  Encrypt Key（可选，开启消息加密时填写）
                  <span v-if="feishuStatus?.hasEncryptKey" class="pf-muted">（已设置）</span>
                </label>
                <input
                  v-model="feishuForm.encryptKey"
                  type="password"
                  :placeholder="feishuStatus?.hasEncryptKey ? '••••••••（留空不变）' : '留空表示明文事件'"
                />
              </div>
              <div class="pf-field">
                <label>工单台跳转地址（卡片按钮直达）</label>
                <input v-model="feishuForm.deskUrl" placeholder="https://sites.mmom.com/api/desk/console/" />
              </div>
            </div>

            <div class="pf-toolbar mt-2">
              <label class="inline-flex items-center gap-2 text-[13px] cursor-pointer mr-3">
                <input v-model="feishuForm.enabled" type="checkbox" />
                <span>启用飞书群话题双向桥接</span>
              </label>
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">保存飞书配置</pf-button>
              <pf-button type="button" variant="default" size="sm" :disabled="busy || !feishuForm.chatId" @click="sendFeishuTestCard">
                发送测试卡片到飞书群
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card flex flex-col gap-3">
          <h3 class="m-0 text-[15px] font-semibold">飞书开放平台回调地址配置（一键复制）</h3>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div class="pf-kpi">
              <div class="pf-kpi-label">1. 事件订阅请求地址（订阅 im.message.receive_v1）</div>
              <div class="flex items-center justify-between gap-2 mt-1">
                <code class="pf-code truncate">{{ feishuStatus?.eventWebhookUrl || "https://sites.mmom.com/api/relay/public/feishu/events" }}</code>
                <pf-button
                  size="sm"
                  variant="default"
                  @click="copyText(feishuStatus?.eventWebhookUrl || 'https://sites.mmom.com/api/relay/public/feishu/events', '事件回调地址')"
                >复制</pf-button>
              </div>
            </div>
            <div class="pf-kpi">
              <div class="pf-kpi-label">2. 卡片交互回调地址（认领 / 标记已解决按钮）</div>
              <div class="flex items-center justify-between gap-2 mt-1">
                <code class="pf-code truncate">{{ feishuStatus?.cardWebhookUrl || "https://sites.mmom.com/api/relay/public/feishu/card" }}</code>
                <pf-button
                  size="sm"
                  variant="default"
                  @click="copyText(feishuStatus?.cardWebhookUrl || 'https://sites.mmom.com/api/relay/public/feishu/card', '卡片回调地址')"
                >复制</pf-button>
              </div>
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
