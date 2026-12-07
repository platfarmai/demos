<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  apps: { type: Array, default: () => [] },
  routes: { type: Array, default: () => [] },
  events: { type: Array, default: () => [] },
  deliveries: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("apps");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const activeTokenCount = computed(
  () => (props.apps || []).filter((a) => a.tokenStatus?.cached).length
);
const failedDeliveryCount = computed(
  () => (props.deliveries || []).filter((d) => d.status !== "ok").length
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

function providerLabel(p) {
  switch (p) {
    case "wechat_mp":
      return "微信公众号";
    case "wecom":
      return "企业微信 / 微信客服";
    case "feishu":
      return "飞书 / Lark";
    case "discord":
      return "Discord";
    case "sandbox":
      return "Sandbox 沙箱";
    default:
      return p;
  }
}

function reloadAll() {
  router.reload({ only: ["apps", "routes", "events", "deliveries"] });
}

// ── Tab 1: Apps & Shared Token Status ───────────────────────────────

const appForm = reactive({
  appKey: "",
  name: "",
  provider: "wechat_mp",
  configNamespace: "",
  keyMapText: "{}",
  apiBaseUrl: "",
  defaultScopes: "",
});

async function createApp() {
  const key = appForm.appKey.trim();
  if (!key) {
    errorMsg.value = "请填写 appKey（如 wechat_main / wecom_kf / feishu_bot）";
    return;
  }
  let keyMap = {};
  if (appForm.keyMapText.trim()) {
    try {
      keyMap = JSON.parse(appForm.keyMapText);
    } catch {
      errorMsg.value = "keyMap 必须是合法 JSON 对象（如 {\"app_id\":\"WX_APP_ID\"}）";
      return;
    }
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/connect/apps", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        appKey: key,
        name: appForm.name.trim() || key,
        provider: appForm.provider,
        configNamespace: appForm.configNamespace.trim() || `connect.${key}`,
        keyMap,
        apiBaseUrl: appForm.apiBaseUrl.trim(),
        defaultScopes: appForm.defaultScopes.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已注册连接器应用 ${key}（凭证绑定 svc-config: ${data.app?.configNamespace}）`);
    appForm.appKey = "";
    appForm.name = "";
    appForm.configNamespace = "";
    appForm.apiBaseUrl = "";
    appForm.keyMapText = "{}";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function toggleAppEnabled(app) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/apps/${encodeURIComponent(app.appKey)}`, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ enabled: !app.enabled }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`应用 ${app.appKey} 已${!app.enabled ? "启用" : "停用"}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function refreshToken(app, forceRefresh = false) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/apps/${encodeURIComponent(app.appKey)}/token`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ forceRefresh }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(
      `${app.appKey} Token 就绪（v${data.version} · ${data.cached ? "命中缓存" : "已刷新"} · 剩余 ${data.expiresIn}s）`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteApp(app) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/apps/${encodeURIComponent(app.appKey)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除连接器应用 ${app.appKey}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Webhook Fan-Out Routes ───────────────────────────────────

const routeForm = reactive({
  appKey: "",
  name: "",
  eventPattern: "*",
  targetUrl: "http://svc-relay:8080/api/relay/internal/connector-event",
  authMode: "service_token",
  secretConfigKey: "",
  priority: 100,
});

async function createRoute() {
  const key = routeForm.appKey.trim() || props.apps?.[0]?.appKey || "";
  if (!key || !routeForm.targetUrl.trim()) {
    errorMsg.value = "请选择或填写 appKey 及目标 targetUrl";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/connect/routes", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        appKey: key,
        name: routeForm.name.trim() || `${key} -> ${routeForm.eventPattern}`,
        eventPattern: routeForm.eventPattern.trim() || "*",
        targetUrl: routeForm.targetUrl.trim(),
        authMode: routeForm.authMode,
        secretConfigKey: routeForm.secretConfigKey.trim(),
        priority: Number(routeForm.priority) || 100,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已新增扇出路由 #${data.route?.id}`);
    routeForm.name = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteRoute(rt) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/routes/${rt.id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除路由 #${rt.id}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Events & Delivery Replay ─────────────────────────────────

async function replayDelivery(dl) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/deliveries/${dl.id}/replay`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已重放投递 #${dl.id} -> 状态 ${data.delivery?.status} (HTTP ${data.delivery?.httpStatus})`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function replayEvent(ev) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/connect/events/${ev.id}/replay`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已重放事件 #${ev.id}（共投递 ${(data.deliveries || []).length} 条路由）`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Action Tester ────────────────────────────────────────────

const actionSamples = {
  "wechat-menu": JSON.stringify(
    {
      button: [
        { type: "view", name: "进入官网", url: "https://example.com" },
        { type: "click", name: "联系客服", key: "CONTACT_SUPPORT" },
      ],
    },
    null,
    2
  ),
  "wechat-template": JSON.stringify(
    {
      touser: "o6_bmjrPTlm6_2sgVt7hMZOPfL2M",
      template_id: "ngqIpbwh8bUfcSsECmogfXcV14J0tQlEpBO27izEYtY",
      url: "https://example.com/orders/1001",
      data: {
        first: { value: "您的订单已支付成功" },
        keyword1: { value: "ORD-20260101" },
      },
    },
    null,
    2
  ),
  "feishu-message": JSON.stringify(
    {
      receive_id_type: "chat_id",
      receive_id: "oc_a0553eda9014c201e6969b478895c230",
      msg_type: "text",
      content: { text: "PlatFarm svc-connect 连通性测试消息" },
    },
    null,
    2
  ),
  "discord-message": JSON.stringify(
    {
      channel_id: "123456789012345678",
      content: "Hello from PlatFarm svc-connect!",
    },
    null,
    2
  ),
};

const actionForm = reactive({
  appKey: "",
  action: "wechat-menu",
  payloadText: actionSamples["wechat-menu"],
  resultText: "",
});

function selectActionKind(kind) {
  actionForm.action = kind;
  actionForm.payloadText = actionSamples[kind] || "{}";
  actionForm.resultText = "";
}

async function runAction() {
  const key = actionForm.appKey.trim() || props.apps?.[0]?.appKey || "";
  if (!key) {
    errorMsg.value = "请先注册并选择一个连接器应用 appKey";
    return;
  }
  let parsed;
  try {
    parsed = JSON.parse(actionForm.payloadText);
  } catch {
    errorMsg.value = "请求体 JSON 格式不正确";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  actionForm.resultText = "";
  try {
    const res = await fetch(
      `/api/connect/apps/${encodeURIComponent(key)}/actions/${actionForm.action}`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify(parsed),
      }
    );
    const data = await res.json();
    actionForm.resultText = JSON.stringify(data, null, 2);
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`动作 ${actionForm.action} 执行完成（上游 HTTP ${data.status}，Token v${data.tokenVersion}）`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="统一第三方平台连接器与 Webhook 中心 (svc-connect)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <div class="grid grid-cols-1 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">已注册连接器应用</div>
          <div class="text-[22px] font-bold">{{ apps.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">共享 Token 缓存有效</div>
          <div class="text-[22px] font-bold text-emerald-600">{{ activeTokenCount }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">Webhook 扇出路由</div>
          <div class="text-[22px] font-bold">{{ routes.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">近期投递失败数</div>
          <div class="text-[22px] font-bold" :class="failedDeliveryCount > 0 ? 'text-rose-600' : ''">
            {{ failedDeliveryCount }}
          </div>
        </div>
      </div>

      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button :variant="tab === 'apps' ? 'primary' : 'default'" size="sm" @click="tab = 'apps'">
          1. 应用与共享 Token ({{ apps.length }})
        </pf-button>
        <pf-button :variant="tab === 'routes' ? 'primary' : 'default'" size="sm" @click="tab = 'routes'">
          2. Webhook 扇出路由 ({{ routes.length }})
        </pf-button>
        <pf-button :variant="tab === 'logs' ? 'primary' : 'default'" size="sm" @click="tab = 'logs'">
          3. 事件与投递重放 ({{ deliveries.length }})
        </pf-button>
        <pf-button :variant="tab === 'actions' ? 'primary' : 'default'" size="sm" @click="tab = 'actions'">
          4. 平台动作调试台
        </pf-button>
      </div>

      <!-- Tab 1: Apps & Shared Token Status -->
      <div v-if="tab === 'apps'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-1 text-[16px] font-semibold">已注册连接器应用</h2>
          <p class="pf-muted text-[12.5px] mt-0 mb-3">
            本表零明文存储密钥：所有 <code>app_secret / encoding_aes_key / encrypt_key / bot_token</code> 仅在运行时从
            <code>svc-config</code> 命名空间按需拉取，绝不落库或回显。
          </p>
          <table class="pf-table">
            <thead>
              <tr>
                <th>AppKey / 名称</th>
                <th>平台</th>
                <th>svc-config 命名空间</th>
                <th>统一回调地址</th>
                <th>共享 Token 状态</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!apps.length">
                <td colspan="7" class="pf-muted text-center">暂无连接器应用，请在下方注册</td>
              </tr>
              <tr v-for="app in apps" :key="app.id">
                <td>
                  <strong><code>{{ app.appKey }}</code></strong>
                  <div class="pf-muted text-[12px]">{{ app.name }}</div>
                </td>
                <td><pf-badge>{{ providerLabel(app.provider) }}</pf-badge></td>
                <td><code>{{ app.configNamespace }}</code></td>
                <td class="text-[12px]"><code>{{ app.webhookPath }}</code></td>
                <td class="text-[12px]">
                  <pf-badge :tone="app.tokenStatus?.cached ? 'ok' : 'default'">
                    {{ app.tokenStatus?.cached ? `有效 v${app.tokenStatus.version}` : "未缓存" }}
                  </pf-badge>
                  <div v-if="app.tokenStatus?.expiresIn > 0" class="pf-muted text-[11px] mt-0.5">
                    TTL {{ app.tokenStatus.expiresIn }}s
                  </div>
                </td>
                <td>
                  <pf-badge :tone="app.enabled ? 'ok' : 'danger'">
                    {{ app.enabled ? "启用" : "停用" }}
                  </pf-badge>
                </td>
                <td>
                  <div class="flex gap-1.5 flex-wrap">
                    <pf-button size="sm" variant="primary" :disabled="busy" @click="refreshToken(app, true)">
                      测试/强刷 Token
                    </pf-button>
                    <pf-button v-if="isAdmin" size="sm" :disabled="busy" @click="toggleAppEnabled(app)">
                      {{ app.enabled ? "停用" : "启用" }}
                    </pf-button>
                    <pf-button v-if="isAdmin" size="sm" variant="danger" :disabled="busy" @click="deleteApp(app)">
                      删除
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="isAdmin" class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">注册新连接器应用（绑定 svc-config 命名空间）</h2>
          <form class="pf-form" @submit.prevent="createApp">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>应用标识 (appKey)</label>
                <input v-model="appForm.appKey" placeholder="如 wechat_main / feishu_bot" required />
              </div>
              <div class="pf-field">
                <label>显示名称</label>
                <input v-model="appForm.name" placeholder="如 官方公众号 / 企微客服" />
              </div>
              <div class="pf-field">
                <label>第三方平台 (provider)</label>
                <select v-model="appForm.provider">
                  <option value="wechat_mp">微信公众号 (wechat_mp)</option>
                  <option value="wecom">企业微信 / 微信客服 (wecom)</option>
                  <option value="feishu">飞书 / Lark (feishu)</option>
                  <option value="discord">Discord Bot (discord)</option>
                  <option value="sandbox">Sandbox 沙箱 (sandbox)</option>
                </select>
              </div>
              <div class="pf-field">
                <label>svc-config 命名空间</label>
                <input v-model="appForm.configNamespace" placeholder="默认 connect.<appKey>" />
              </div>
            </div>
            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>上游 API Base URL（留空使用平台官方默认地址）</label>
                <input v-model="appForm.apiBaseUrl" placeholder="留空自动使用官方域名，测试可填 mock 地址" />
              </div>
              <div class="pf-field">
                <label>可选键名映射 JSON (keyMap)</label>
                <input v-model="appForm.keyMapText" placeholder='{"app_id":"WX_APP_ID","app_secret":"WX_SECRET"}' />
              </div>
            </div>
            <div class="flex justify-end">
              <pf-button variant="primary" :disabled="busy" @click="createApp">注册连接器应用</pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- Tab 2: Webhook Fan-Out Routes -->
      <div v-else-if="tab === 'routes'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-1 text-[16px] font-semibold">单回调 URL 多下游事件扇出规则</h2>
          <p class="pf-muted text-[12.5px] mt-0 mb-3">
            同一公众号/企微/飞书回调入口收到事件并验签去重后，将按 <code>eventPattern</code>（支持精确、前缀
            <code>message.*</code>、通配 <code>*</code>）扇出标准化 <code>ConnectorEvent</code> JSON 至多个下游微服务。
          </p>
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>所属 AppKey</th>
                <th>名称</th>
                <th>事件匹配模式</th>
                <th>下游目标 URL</th>
                <th>鉴权方式</th>
                <th>优先级</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!routes.length">
                <td colspan="8" class="pf-muted text-center">暂无扇出路由规则</td>
              </tr>
              <tr v-for="rt in routes" :key="rt.id">
                <td>#{{ rt.id }}</td>
                <td><code>{{ rt.appKey }}</code></td>
                <td>{{ rt.name }}</td>
                <td><pf-badge>{{ rt.eventPattern }}</pf-badge></td>
                <td class="text-[12px]"><code>{{ rt.targetUrl }}</code></td>
                <td><pf-badge>{{ rt.authMode }}</pf-badge></td>
                <td>{{ rt.priority }}</td>
                <td>
                  <pf-button v-if="isAdmin" size="sm" variant="danger" :disabled="busy" @click="deleteRoute(rt)">
                    删除
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="isAdmin" class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">新增 Webhook 扇出路由</h2>
          <form class="pf-form" @submit.prevent="createRoute">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>应用 AppKey</label>
                <select v-model="routeForm.appKey">
                  <option value="">请选择已注册应用</option>
                  <option v-for="a in apps" :key="a.appKey" :value="a.appKey">
                    {{ a.appKey }} ({{ a.provider }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>规则名称</label>
                <input v-model="routeForm.name" placeholder="如 转推至客服工作台 svc-desk" />
              </div>
              <div class="pf-field">
                <label>事件匹配模式 (eventPattern)</label>
                <input v-model="routeForm.eventPattern" placeholder="* / message.* / event.kf_msg_or_event" />
              </div>
            </div>
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field md:col-span-2">
                <label>目标下游 URL (targetUrl)</label>
                <input
                  v-model="routeForm.targetUrl"
                  placeholder="http://svc-relay:8080/api/relay/internal/connector-event"
                />
              </div>
              <div class="pf-field">
                <label>下游鉴权模式</label>
                <select v-model="routeForm.authMode">
                  <option value="service_token">PlatFarm Service Token</option>
                  <option value="hmac">HMAC-SHA256 签名</option>
                  <option value="none">无额外鉴权</option>
                </select>
              </div>
              <div class="pf-field">
                <label>HMAC 密钥键名（仅 hmac 模式）</label>
                <input v-model="routeForm.secretConfigKey" placeholder="如 webhook_secret" />
              </div>
            </div>
            <div class="flex justify-end">
              <pf-button variant="primary" :disabled="busy" @click="createRoute">新增路由规则</pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- Tab 3: Events & Delivery Logs -->
      <div v-else-if="tab === 'logs'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">最近收到的 Webhook 事件（已幂等去重）</h2>
          <table class="pf-table">
            <thead>
              <tr>
                <th>事件 ID</th>
                <th>平台 / AppKey</th>
                <th>事件类型</th>
                <th>外部去重 ID</th>
                <th>接收时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!events.length">
                <td colspan="6" class="pf-muted text-center">暂无 Webhook 事件记录</td>
              </tr>
              <tr v-for="ev in events" :key="ev.id">
                <td>#{{ ev.id }}</td>
                <td>
                  <pf-badge>{{ ev.provider }}</pf-badge>
                  <code class="ml-1">{{ ev.appKey }}</code>
                </td>
                <td><code>{{ ev.eventType }}</code></td>
                <td class="text-[12px]"><code>{{ ev.externalEventId }}</code></td>
                <td class="text-[12px]">{{ formatTime(ev.receivedAt) }}</td>
                <td>
                  <pf-button v-if="isAdmin" size="sm" :disabled="busy" @click="replayEvent(ev)">
                    重放全部路由
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">下游投递日志与单条重放</h2>
          <table class="pf-table">
            <thead>
              <tr>
                <th>投递 ID</th>
                <th>事件 / 路由</th>
                <th>目标地址</th>
                <th>状态 / HTTP</th>
                <th>耗时</th>
                <th>错误信息</th>
                <th>时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!deliveries.length">
                <td colspan="8" class="pf-muted text-center">暂无投递日志</td>
              </tr>
              <tr v-for="dl in deliveries" :key="dl.id">
                <td>#{{ dl.id }}</td>
                <td class="text-[12px]">事件 #{{ dl.eventId }} · 路由 #{{ dl.routeId }}</td>
                <td class="text-[12px]"><code>{{ dl.targetUrl }}</code></td>
                <td>
                  <pf-badge :tone="dl.status === 'ok' ? 'ok' : 'danger'">
                    {{ dl.status }} ({{ dl.httpStatus || 0 }})
                  </pf-badge>
                </td>
                <td>{{ dl.latencyMs }}ms</td>
                <td class="text-[12px] text-rose-600 max-w-[220px]">{{ dl.errorMsg || "-" }}</td>
                <td class="text-[12px]">{{ formatTime(dl.createdAt) }}</td>
                <td>
                  <pf-button v-if="isAdmin" size="sm" :disabled="busy" @click="replayDelivery(dl)">
                    重放
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 4: Action Tester -->
      <div v-else-if="tab === 'actions'" class="pf-card">
        <h2 class="m-0 mb-1 text-[16px] font-semibold">高频平台动作调试台（自动附带共享 Token + 失效强刷重试）</h2>
        <p class="pf-muted text-[12.5px] mt-0 mb-3">
          支持微信公众号自定义菜单发布、模板消息推送、飞书消息/卡片发送与 Discord 频道消息发送。
        </p>

        <div class="pf-form">
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div class="pf-field">
              <label>选择连接器应用 (appKey)</label>
              <select v-model="actionForm.appKey">
                <option value="">默认首个应用</option>
                <option v-for="a in apps" :key="a.appKey" :value="a.appKey">
                  {{ a.appKey }} ({{ a.provider }})
                </option>
              </select>
            </div>
            <div class="pf-field">
              <label>选择平台动作</label>
              <div class="flex gap-1.5 flex-wrap">
                <pf-button
                  size="sm"
                  :variant="actionForm.action === 'wechat-menu' ? 'primary' : 'default'"
                  @click="selectActionKind('wechat-menu')"
                >
                  微信自定义菜单
                </pf-button>
                <pf-button
                  size="sm"
                  :variant="actionForm.action === 'wechat-template' ? 'primary' : 'default'"
                  @click="selectActionKind('wechat-template')"
                >
                  微信模板消息
                </pf-button>
                <pf-button
                  size="sm"
                  :variant="actionForm.action === 'feishu-message' ? 'primary' : 'default'"
                  @click="selectActionKind('feishu-message')"
                >
                  飞书消息/卡片
                </pf-button>
                <pf-button
                  size="sm"
                  :variant="actionForm.action === 'discord-message' ? 'primary' : 'default'"
                  @click="selectActionKind('discord-message')"
                >
                  Discord 频道消息
                </pf-button>
              </div>
            </div>
          </div>

          <div class="pf-field">
            <label>动作请求 JSON</label>
            <textarea v-model="actionForm.payloadText" rows="8" class="font-mono text-[12.5px]"></textarea>
          </div>

          <div class="flex justify-end">
            <pf-button variant="primary" :disabled="busy" @click="runAction">执行平台动作</pf-button>
          </div>

          <div v-if="actionForm.resultText" class="pf-field">
            <label>执行响应</label>
            <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12px] overflow-auto">{{ actionForm.resultText }}</pre>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
