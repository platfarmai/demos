<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  stats: { type: Object, default: () => ({}) },
  history: { type: Array, default: () => [] },
});

const tab = ref("monitor");
const sdkTab = ref("go");
const notice = ref("");
const errorMsg = ref("");
const busy = ref(false);

const liveStats = ref({ ...(props.stats || {}) });
const historyItems = ref([...(props.history || [])]);

watch(
  () => props.stats,
  (val) => {
    if (val) liveStats.value = { ...val };
  }
);
watch(
  () => props.history,
  (val) => {
    if (Array.isArray(val)) {
      historyItems.value = [...val];
      for (const row of val) {
        if (row?.event) attachSSEEventListener(row.event);
      }
    }
  }
);

// ── Live Browser EventSource Listener ──
const subTopics = ref("default,orders,*");
const subSinceId = ref("");
const sseState = ref("disconnected"); // disconnected | connecting | connected
const liveEvents = ref([]);
let esInstance = null;
let boundEventNames = new Set();

const DEFAULT_EVENT_TYPES = [
  "message",
  "order.paid",
  "payment.succeeded",
  "job.completed",
  "system.notice",
  "alert",
  "test.ping",
];

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 3200);
}

async function copyText(t) {
  try {
    await navigator.clipboard.writeText(t);
    flashOk("已复制代码片段");
  } catch {
    flashOk("复制完成");
  }
}

function handleIncomingSSE(rawEv) {
  let parsed = null;
  try {
    parsed = JSON.parse(rawEv.data);
  } catch {
    parsed = { event: rawEv.type || "message", data: rawEv.data };
  }
  const entry = {
    localKey: `${Date.now()}-${Math.random().toString(36).slice(2, 7)}`,
    id: parsed?.id ?? rawEv.lastEventId ?? "-",
    topic: parsed?.topic || "default",
    event: parsed?.event || rawEv.type || "message",
    tenantId: parsed?.tenantId ?? 0,
    userId: parsed?.userId ?? 0,
    sender: parsed?.sender || "",
    receivedAt: new Date().toLocaleTimeString(),
    prettyData: JSON.stringify(parsed?.data ?? parsed, null, 2),
  };
  liveEvents.value.unshift(entry);
  if (liveEvents.value.length > 50) {
    liveEvents.value.length = 50;
  }
}

function attachSSEEventListener(eventName) {
  const clean = (eventName || "").trim();
  if (!esInstance || !clean || boundEventNames.has(clean)) return;
  boundEventNames.add(clean);
  esInstance.addEventListener(clean, handleIncomingSSE);
}

function connectSSE() {
  disconnectSSE();
  const topicsParam = (subTopics.value || "default").trim() || "default";
  let url = `/api/realtime/stream?topics=${encodeURIComponent(topicsParam)}`;
  const since = String(subSinceId.value || "").trim();
  if (since && Number(since) > 0) {
    url += `&sinceId=${encodeURIComponent(since)}`;
  }

  sseState.value = "connecting";
  boundEventNames = new Set();
  const es = new EventSource(url, { withCredentials: true });
  esInstance = es;

  for (const evType of DEFAULT_EVENT_TYPES) {
    attachSSEEventListener(evType);
  }
  if (pubForm.event) {
    attachSSEEventListener(pubForm.event);
  }
  for (const row of historyItems.value) {
    if (row?.event) attachSSEEventListener(row.event);
  }

  es.onopen = () => {
    sseState.value = "connected";
    refreshStatsQuietly();
  };
  es.onerror = () => {
    if (es.readyState === EventSource.CLOSED) {
      sseState.value = "disconnected";
    } else {
      sseState.value = "connecting";
    }
  };
}

function disconnectSSE() {
  if (esInstance) {
    esInstance.close();
    esInstance = null;
  }
  boundEventNames = new Set();
  sseState.value = "disconnected";
  refreshStatsQuietly();
}

// ── Online Broadcast Debugger Form ──
const pubForm = reactive({
  tenantId: props.auth?.tenantId ?? 0,
  userId: 0,
  topic: "orders",
  event: "order.paid",
  dataText: JSON.stringify(
    {
      orderNo: "ORD-2026-8801",
      amount: 19900,
      currency: "CNY",
      message: "订单支付成功，实时推送已送达浏览器！",
    },
    null,
    2
  ),
});

watch(
  () => pubForm.event,
  (evName) => {
    attachSSEEventListener(evName);
  }
);

function applyPreset(preset) {
  if (preset === "order") {
    pubForm.topic = "orders";
    pubForm.event = "order.paid";
    pubForm.userId = 0;
    pubForm.dataText = JSON.stringify(
      { orderNo: "ORD-2026-8801", amount: 19900, currency: "CNY", status: "paid" },
      null,
      2
    );
  } else if (preset === "job") {
    pubForm.topic = "default";
    pubForm.event = "job.completed";
    pubForm.userId = props.auth?.userId || 0;
    pubForm.dataText = JSON.stringify(
      { jobId: 4092, task: "export-monthly-ledger", downloadUrl: "/api/files/presign/report.xlsx" },
      null,
      2
    );
  } else if (preset === "notice") {
    pubForm.topic = "default";
    pubForm.event = "system.notice";
    pubForm.userId = 0;
    pubForm.dataText = JSON.stringify(
      { level: "info", title: "网关零停机热重载已完成", ts: new Date().toISOString() },
      null,
      2
    );
  }
  attachSSEEventListener(pubForm.event);
}

async function publishTestEvent() {
  errorMsg.value = "";
  const evName = (pubForm.event || "").trim();
  if (!evName) {
    errorMsg.value = "请填写事件名称（如 order.paid）";
    return;
  }
  let parsedData = {};
  try {
    parsedData = pubForm.dataText.trim() ? JSON.parse(pubForm.dataText) : {};
  } catch (e) {
    errorMsg.value = `事件 JSON 载荷格式有误：${e.message}`;
    return;
  }

  attachSSEEventListener(evName);
  busy.value = true;
  try {
    const res = await fetch("/api/realtime/publish", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        tenantId: Number(pubForm.tenantId) || 0,
        userId: Number(pubForm.userId) || 0,
        topic: (pubForm.topic || "default").trim() || "default",
        event: evName,
        data: parsedData,
      }),
    });
    const out = await res.json();
    if (!res.ok) throw new Error(out.error || `HTTP ${res.status}`);
    flashOk(`已发布事件 #${out.id}（${out.event}），本节点实时送达 ${out.deliveredLocal} 个连接`);
    await Promise.all([refreshStatsQuietly(), fetchHistory()]);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Stats & History Queries ──
const historyFilter = reactive({
  tenantId: props.auth?.role === "admin" ? "all" : String(props.auth?.tenantId ?? 0),
  topic: "",
});

async function refreshStatsQuietly() {
  try {
    const res = await fetch("/api/realtime/stats", { credentials: "same-origin" });
    if (res.ok) {
      liveStats.value = await res.json();
    }
  } catch {
    // ignore background polling error
  }
}

async function fetchHistory() {
  try {
    const q = new URLSearchParams();
    q.set("limit", "50");
    if (props.auth?.role === "admin" && historyFilter.tenantId.trim() !== "") {
      q.set("tenantId", historyFilter.tenantId.trim());
    }
    if (historyFilter.topic.trim() !== "") {
      q.set("topic", historyFilter.topic.trim());
    }
    const res = await fetch(`/api/realtime/history?${q.toString()}`, {
      credentials: "same-origin",
    });
    const out = await res.json();
    if (!res.ok) throw new Error(out.error || `HTTP ${res.status}`);
    historyItems.value = out.items || [];
    for (const row of historyItems.value) {
      if (row?.event) attachSSEEventListener(row.event);
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

function reloadAll() {
  router.reload({ only: ["stats", "history"] });
  refreshStatsQuietly();
  fetchHistory();
}

const isAdmin = computed(() => props.auth?.role === "admin");

const codeGoBackend = `// 业务微服务（如 svc-orders / svc-pay）一行代码实时推送事件到前端：
import "github.com/platfarmai/sdk/go/pfclient"

// 自动使用容器注入的 PF_CLIENT_ID / PF_CLIENT_SECRET 获取并缓存 service JWT（零配置）
err := pfclient.FromEnv().RealtimePush(ctx, pfclient.RealtimePushRequest{
    TenantID: claims.TenantId, // 严格租户隔离：仅该租户订阅者可见
    UserID:   claims.UserId,   // 0 = 租户内主题广播；>0 = 仅推送给指定用户
    Topic:    "orders",
    Event:    "order.paid",
    Data: map[string]any{
        "orderNo": "ORD-2026-8801",
        "amount":  19900,
    },
})`;

const codeBrowserSSE = `// 浏览器原生 EventSource 接入（同源自动携带 pf_access Cookie，断线自动通过 Last-Event-ID 补偿漏收消息）：
const es = new EventSource("/api/realtime/stream?topics=default,orders", {
  withCredentials: true,
});

es.addEventListener("order.paid", (ev) => {
  const msg = JSON.parse(ev.data); // { id, tenantId, userId, topic, event, data, createdAt }
  console.log("收到实时订单通知 #" + ev.lastEventId, msg.data);
});

// 也可在首次建立连接时显式传入 ?sinceId=<lastSavedId> 回放离线期间错过的持久化事件`;

const codeBrowserWS = `// 浏览器原生 RFC 6455 WebSocket 接入（支持 Ping/Pong 保活与 ?sinceId= 断线消息回放）：
let lastSeenId = Number(localStorage.getItem("pf_rt_last_id") || 0);

function connectRealtimeWS() {
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const ws = new WebSocket(
    \`\${proto}//\${location.host}/api/realtime/ws?topics=default,orders&sinceId=\${lastSeenId}\`
  );
  ws.onmessage = (ev) => {
    const msg = JSON.parse(ev.data);
    if (msg.id > lastSeenId) {
      lastSeenId = msg.id;
      localStorage.setItem("pf_rt_last_id", String(lastSeenId));
    }
    console.log("[WS]", msg.event, msg.data);
  };
  ws.onclose = () => setTimeout(connectRealtimeWS, 2000); // 自动重连并精准续传漏收事件
}`;

onMounted(() => {
  connectSSE();
});

onBeforeUnmount(() => {
  disconnectSSE();
});
</script>

<template>
  <div>
    <pf-topbar title="多租户实时推送中心 (svc-realtime · SSE & WebSocket)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新状态</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Top Live Metrics Summary -->
      <div class="grid grid-cols-2 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card flex flex-col gap-1">
          <span class="pf-muted text-[12px]">当前活跃实时连接</span>
          <div class="flex items-baseline gap-2">
            <strong class="text-[22px]">{{ liveStats.activeConnections ?? 0 }}</strong>
            <span class="pf-muted text-[12px]">
              SSE {{ liveStats.sseConnections ?? 0 }} / WS {{ liveStats.wsConnections ?? 0 }}
            </span>
          </div>
        </div>

        <div class="pf-card flex flex-col gap-1">
          <span class="pf-muted text-[12px]">本节点累计发布 / 投递帧</span>
          <div class="flex items-baseline gap-2">
            <strong class="text-[22px]">{{ liveStats.publishedTotal ?? 0 }}</strong>
            <span class="pf-muted text-[12px]">送达 {{ liveStats.deliveredTotal ?? 0 }} 次</span>
          </div>
        </div>

        <div class="pf-card flex flex-col gap-1">
          <span class="pf-muted text-[12px]">慢消费非阻塞淘汰保护</span>
          <div class="flex items-baseline gap-2">
            <strong class="text-[22px]">{{ liveStats.droppedTotal ?? 0 }}</strong>
            <pf-badge tone="ok">零阻塞发布</pf-badge>
          </div>
        </div>

        <div class="pf-card flex flex-col gap-1">
          <span class="pf-muted text-[12px]">集群广播总线 ({{ liveStats.nodeId || "local" }})</span>
          <div class="flex items-center gap-2 mt-1">
            <pf-badge v-if="liveStats.redisConnected" tone="ok">Redis Pub/Sub 已连通</pf-badge>
            <pf-badge v-else-if="liveStats.redisConfigured" tone="warn">
              Redis 不可达 · 已降级本地 Hub
            </pf-badge>
            <pf-badge v-else tone="info">单机内存 Hub 模式</pf-badge>
          </div>
        </div>
      </div>

      <!-- 3-Tab Switcher -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'monitor' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'monitor'"
        >
          1. 实时连接监控与在线广播调试台
        </pf-button>
        <pf-button
          :variant="tab === 'history' ? 'primary' : 'default'"
          size="sm"
          @click="
            tab = 'history';
            fetchHistory();
          "
        >
          2. 历史事件投递账本 ({{ historyItems.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'sdk' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'sdk'"
        >
          3. 多端接入示例 (SSE / WebSocket / Go SDK)
        </pf-button>
      </div>

      <!-- Tab 1: Live Stream Monitor + Online Broadcast Debugger -->
      <div v-if="tab === 'monitor'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <!-- Left: Native Browser EventSource Live Stream Panel -->
          <div class="pf-card flex flex-col gap-3">
            <div class="flex items-center justify-between flex-wrap gap-2">
              <div class="flex items-center gap-2">
                <h2 class="m-0 text-[16px] font-semibold">实时流监听面板 (EventSource SSE)</h2>
                <pf-badge
                  :tone="
                    sseState === 'connected'
                      ? 'ok'
                      : sseState === 'connecting'
                        ? 'warn'
                        : 'danger'
                  "
                >
                  {{
                    sseState === "connected"
                      ? "● 实时监听中"
                      : sseState === "connecting"
                        ? "连接中..."
                        : "已断开"
                  }}
                </pf-badge>
              </div>
              <div class="flex gap-2">
                <pf-button size="sm" @click="liveEvents = []">清空面板</pf-button>
                <pf-button
                  v-if="sseState !== 'disconnected'"
                  size="sm"
                  variant="danger"
                  @click="disconnectSSE"
                >
                  断开
                </pf-button>
                <pf-button size="sm" variant="primary" @click="connectSSE">
                  {{ sseState === "disconnected" ? "启动监听" : "重连订阅" }}
                </pf-button>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
              <div class="pf-field md:col-span-2">
                <label>订阅主题（逗号分隔，<code>*</code> 订阅当前租户全部主题）</label>
                <input v-model="subTopics" placeholder="default,orders,*" />
              </div>
              <div class="pf-field">
                <label>断线补偿起始 ID (<code>sinceId</code>)</label>
                <input v-model="subSinceId" type="number" min="0" placeholder="可选，如 1" />
              </div>
            </div>

            <div
              class="rounded bg-slate-900 text-slate-100 p-3 min-h-[280px] max-h-[380px] overflow-y-auto flex flex-col gap-2 font-mono text-[12px]"
            >
              <div v-if="liveEvents.length === 0" class="text-slate-400 py-8 text-center">
                正在监听 <code>/api/realtime/stream?topics={{ subTopics }}</code> ...<br />
                点击右侧「立即推送实时事件」即可在此处毫秒级观察实时帧推入！
              </div>

              <div
                v-for="item in liveEvents"
                :key="item.localKey"
                class="p-2 rounded bg-slate-800/90 border border-slate-700 flex flex-col gap-1"
              >
                <div class="flex items-center justify-between flex-wrap gap-1 text-[11.5px]">
                  <div class="flex items-center gap-2">
                    <span class="text-emerald-400 font-semibold">#{{ item.id }}</span>
                    <span class="px-1.5 py-0.5 rounded bg-sky-900/70 text-sky-300">
                      topic={{ item.topic }}
                    </span>
                    <span class="px-1.5 py-0.5 rounded bg-amber-900/60 text-amber-300">
                      event={{ item.event }}
                    </span>
                    <span class="text-slate-400">
                      tenant={{ item.tenantId }} ·
                      {{ item.userId > 0 ? `user=${item.userId}` : "广播" }}
                    </span>
                  </div>
                  <span class="text-slate-400">{{ item.receivedAt }}</span>
                </div>
                <pre class="m-0 text-emerald-200 text-[11.5px] overflow-x-auto">{{
                  item.prettyData
                }}</pre>
              </div>
            </div>
          </div>

          <!-- Right: Online Test Event Publisher -->
          <div class="pf-card flex flex-col gap-3">
            <div class="flex items-center justify-between flex-wrap gap-2">
              <div>
                <h2 class="m-0 text-[16px] font-semibold">在线发送测试事件</h2>
                <p class="pf-muted text-[12.5px] m-0">
                  调用 <code>POST /api/realtime/publish</code> 持久化入库并向匹配订阅连接毫秒级扇出。
                </p>
              </div>
              <div class="flex gap-1 flex-wrap">
                <pf-button size="sm" @click="applyPreset('order')">模板：订单支付</pf-button>
                <pf-button size="sm" @click="applyPreset('job')">模板：任务完成</pf-button>
                <pf-button size="sm" @click="applyPreset('notice')">模板：系统公告</pf-button>
              </div>
            </div>

            <div v-if="!isAdmin" class="text-[12.5px] text-amber-600">
              提示：发布接口要求管理员（<code>role=admin</code>）或持有
              <code>svc-realtime:publish</code> 权限的微服务令牌。
            </div>

            <form class="pf-form flex flex-col gap-3" @submit.prevent="publishTestEvent">
              <div class="grid grid-cols-2 md:grid-cols-4 gap-3">
                <div class="pf-field">
                  <label>目标租户 ID</label>
                  <input v-model.number="pubForm.tenantId" type="number" min="0" />
                </div>
                <div class="pf-field">
                  <label>目标用户 ID（0=广播）</label>
                  <input v-model.number="pubForm.userId" type="number" min="0" />
                </div>
                <div class="pf-field">
                  <label>主题 (Topic)</label>
                  <input v-model="pubForm.topic" placeholder="orders" />
                </div>
                <div class="pf-field">
                  <label>事件名 (Event)</label>
                  <input v-model="pubForm.event" placeholder="order.paid" />
                </div>
              </div>

              <div class="pf-field">
                <label>JSON 事件载荷 (<code>data</code>)</label>
                <textarea
                  v-model="pubForm.dataText"
                  rows="6"
                  class="font-mono text-[12.5px]"
                ></textarea>
              </div>

              <div class="flex justify-end">
                <pf-button
                  variant="primary"
                  :loading="busy || undefined"
                  @click="publishTestEvent"
                >
                  🚀 立即推送实时事件
                </pf-button>
              </div>
            </form>
          </div>
        </div>

        <!-- Active Subscriber Connections Table -->
        <div class="pf-card flex flex-col gap-2">
          <div class="flex items-center justify-between">
            <h3 class="m-0 text-[15px] font-semibold">
              当前在线订阅连接明细 ({{ (liveStats.subscribers || []).length }})
            </h3>
            <pf-button size="sm" @click="refreshStatsQuietly">刷新连接列表</pf-button>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>连接 ID</th>
                <th>协议</th>
                <th>租户 / 用户</th>
                <th>订阅主题</th>
                <th>已投递 / 丢弃</th>
                <th>建立时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!liveStats.subscribers || liveStats.subscribers.length === 0">
                <td colspan="6" class="pf-muted text-center">暂无活跃实时连接</td>
              </tr>
              <tr v-for="sub in liveStats.subscribers" :key="sub.id">
                <td><code>{{ sub.id }}</code></td>
                <td>
                  <pf-badge :tone="sub.protocol === 'ws' ? 'info' : 'ok'">
                    {{ sub.protocol.toUpperCase() }}
                  </pf-badge>
                </td>
                <td>
                  Tenant #{{ sub.tenantId }} · {{ sub.username || `User #${sub.userId}` }}
                </td>
                <td>
                  <code>{{ (sub.topics || []).join(", ") }}</code>
                </td>
                <td>{{ sub.delivered }} / {{ sub.dropped }}</td>
                <td class="pf-muted text-[12px]">{{ sub.connectedAt }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: Persistent Delivery Ledger -->
      <div v-else-if="tab === 'history'" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <div>
            <h2 class="m-0 text-[16px] font-semibold">持久化实时事件投递账本 (rt_messages)</h2>
            <p class="pf-muted text-[13px] m-0">
              所有推送事件均写入数据库，支撑客户端断线重连后通过
              <code>Last-Event-ID</code> 或 <code>?sinceId=</code> 零漏消息补偿。
            </p>
          </div>
          <div class="flex items-center gap-2 flex-wrap">
            <input
              v-if="isAdmin"
              v-model="historyFilter.tenantId"
              placeholder="租户筛选 (all 或租户 ID)"
              class="px-2 py-1 rounded border text-[13px] w-40"
            />
            <input
              v-model="historyFilter.topic"
              placeholder="按主题筛选 (如 orders)"
              class="px-2 py-1 rounded border text-[13px] w-40"
            />
            <pf-button size="sm" variant="primary" @click="fetchHistory">查询刷新</pf-button>
          </div>
        </div>

        <table class="pf-table">
          <thead>
            <tr>
              <th>消息 ID</th>
              <th>目标租户 / 用户</th>
              <th>主题</th>
              <th>事件名</th>
              <th>JSON 载荷</th>
              <th>发送方</th>
              <th>送达连接数</th>
              <th>创建时间</th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="historyItems.length === 0">
              <td colspan="8" class="pf-muted text-center">暂无历史事件记录</td>
            </tr>
            <tr v-for="row in historyItems" :key="row.id">
              <td><code>#{{ row.id }}</code></td>
              <td>
                Tenant #{{ row.tenantId }} ·
                <span v-if="row.userId > 0">User #{{ row.userId }}</span>
                <span v-else class="pf-muted">全员广播</span>
              </td>
              <td><pf-badge tone="info">{{ row.topic }}</pf-badge></td>
              <td><code>{{ row.event }}</code></td>
              <td class="max-w-[300px] truncate font-mono text-[12px]" :title="row.payloadJson">
                {{ row.payloadJson }}
              </td>
              <td><code>{{ row.sender || "-" }}</code></td>
              <td>
                <pf-badge :tone="row.deliveredCount > 0 ? 'ok' : 'default'">
                  {{ row.deliveredCount }}
                </pf-badge>
              </td>
              <td class="pf-muted text-[12px]">{{ row.createdAt }}</td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- Tab 3: Multi-Platform Integration Examples -->
      <div v-else class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <div>
            <h2 class="m-0 text-[16px] font-semibold">多端实时订阅与后端一行推送接入指南</h2>
            <p class="pf-muted text-[13px] m-0">
              零第三方前端 SDK 依赖，直接使用浏览器标准 <code>EventSource</code> /
              <code>WebSocket</code> 与后端 <code>sdk/go/pfclient</code>。
            </p>
          </div>
          <div class="flex gap-2 flex-wrap">
            <pf-button
              size="sm"
              :variant="sdkTab === 'go' ? 'primary' : 'default'"
              @click="sdkTab = 'go'"
            >
              Go 后端一行推送 (pfclient)
            </pf-button>
            <pf-button
              size="sm"
              :variant="sdkTab === 'sse' ? 'primary' : 'default'"
              @click="sdkTab = 'sse'"
            >
              浏览器 EventSource (断线自动续传)
            </pf-button>
            <pf-button
              size="sm"
              :variant="sdkTab === 'ws' ? 'primary' : 'default'"
              @click="sdkTab = 'ws'"
            >
              浏览器 WebSocket (RFC 6455)
            </pf-button>
          </div>
        </div>

        <div v-if="sdkTab === 'go'" class="flex flex-col gap-2">
          <div class="flex justify-end">
            <pf-button size="sm" @click="copyText(codeGoBackend)">复制 Go 代码</pf-button>
          </div>
          <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">{{
            codeGoBackend
          }}</pre>
        </div>

        <div v-else-if="sdkTab === 'sse'" class="flex flex-col gap-2">
          <div class="flex justify-end">
            <pf-button size="sm" @click="copyText(codeBrowserSSE)">复制 SSE 代码</pf-button>
          </div>
          <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">{{
            codeBrowserSSE
          }}</pre>
        </div>

        <div v-else class="flex flex-col gap-2">
          <div class="flex justify-end">
            <pf-button size="sm" @click="copyText(codeBrowserWS)">复制 WebSocket 代码</pf-button>
          </div>
          <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">{{
            codeBrowserWS
          }}</pre>
        </div>
      </div>
    </div>
  </div>
</template>
