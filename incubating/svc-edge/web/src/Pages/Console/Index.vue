<script setup>
import { computed, onMounted, onUnmounted, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  hubWsUrl: { type: String, default: "" },
  capabilities: { type: Object, default: () => ({}) },
  nodes: { type: Array, default: () => [] },
  invocations: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("nodes");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const liveNodes = ref(null);
const liveInvocations = ref(null);

const effectiveNodes = computed(() => liveNodes.value || props.nodes || []);
const effectiveInvocations = computed(() => liveInvocations.value || props.invocations || []);

const onlineNodes = computed(() => effectiveNodes.value.filter((n) => n.online && n.status === "active"));
const revokedNodeCount = computed(() => effectiveNodes.value.filter((n) => n.status === "revoked").length);

const activeCapabilityMap = computed(() => {
  const map = {};
  for (const n of onlineNodes.value) {
    for (const c of n.effectiveCapabilities || []) {
      if (!map[c]) {
        map[c] = { count: 0, bestRtt: n.rttMs || 0, bestNode: n.nodeKey };
      }
      map[c].count += 1;
      if ((n.rttMs || 999999) < (map[c].bestRtt || 999999)) {
        map[c].bestRtt = n.rttMs;
        map[c].bestNode = n.nodeKey;
      }
    }
  }
  return map;
});

const allCapabilities = computed(() => {
  const set = new Set(["ollama", "vllm", "vision"]);
  for (const n of effectiveNodes.value) {
    for (const c of n.allowedCapabilities || []) set.add(c);
    for (const c of n.effectiveCapabilities || []) set.add(c);
  }
  return Array.from(set);
});

const createForm = reactive({
  nodeKey: "lab-4090-01",
  name: "校内实验室 RTX 4090 推理机",
  capsText: "ollama, vllm",
});

// One-time enrollment credential banner (shown right after create / rotate-token)
const issuedBundle = ref(null);

// Tab 2: Capability Pool Test Bench
const bench = reactive({
  mode: "pool", // "pool" | "direct"
  capability: "ollama",
  nodeKey: "",
  method: "GET",
  path: "/v1/models",
  headersJson: '{\n  "Accept": "application/json"\n}',
  bodyText: "",
  timeoutMs: 15000,
});
const benchResult = ref(null);

// Tab 4: Audit Filters
const auditFilter = reactive({
  nodeKey: "",
  capability: "",
});

let pollTimer = null;

onMounted(() => {
  pollTimer = setInterval(() => {
    if (tab.value === "nodes") {
      fetchNodesQuietly();
    } else if (tab.value === "audit") {
      fetchInvocationsQuietly();
    }
  }, 5000);
});

onUnmounted(() => {
  if (pollTimer) clearInterval(pollTimer);
});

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

function rttTone(ms, online) {
  if (!online) return "default";
  if (!ms || ms <= 50) return "ok";
  if (ms <= 180) return "warn";
  return "danger";
}

function httpStatusTone(code) {
  if (code >= 200 && code < 300) return "ok";
  if (code >= 400 && code < 500) return "warn";
  return "danger";
}

async function copyText(text, label = "命令") {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    flashOk(`已复制${label}到剪贴板`);
  } catch {
    flashOk(`请手动复制${label}`);
  }
}

function reloadAll() {
  router.reload({ only: ["nodes", "invocations"] });
  fetchNodesQuietly();
  fetchInvocationsQuietly();
}

async function fetchNodesQuietly() {
  try {
    const res = await fetch("/api/edge/nodes", { credentials: "same-origin" });
    if (res.ok) {
      const data = await res.json();
      liveNodes.value = data.nodes || [];
    }
  } catch {
    // ignore background polling errors
  }
}

async function fetchInvocationsQuietly() {
  try {
    const params = new URLSearchParams();
    if (auditFilter.nodeKey.trim()) params.set("nodeKey", auditFilter.nodeKey.trim());
    if (auditFilter.capability.trim()) params.set("capability", auditFilter.capability.trim());
    const qs = params.toString() ? `?${params.toString()}` : "";
    const res = await fetch(`/api/edge/invocations${qs}`, { credentials: "same-origin" });
    if (res.ok) {
      const data = await res.json();
      liveInvocations.value = data.invocations || [];
    }
  } catch {
    // ignore background polling errors
  }
}

async function createEdgeNode() {
  const nodeKey = createForm.nodeKey.trim().toLowerCase();
  const caps = createForm.capsText
    .split(/[,\s]+/)
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean);
  if (!nodeKey) {
    errorMsg.value = "请填写节点唯一标识 nodeKey（如 lab-4090-01）";
    return;
  }
  if (!caps.length) {
    errorMsg.value = "请至少填写一项允许暴露的能力标签（如 ollama）";
    return;
  }

  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/edge/nodes", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        nodeKey,
        name: createForm.name.trim() || nodeKey,
        allowedCapabilities: caps,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    issuedBundle.value = {
      nodeKey: data.node?.nodeKey || nodeKey,
      token: data.enrollmentToken,
      cli: data.joinCommands?.cli || "",
      docker: data.joinCommands?.docker || "",
    };
    flashOk(`已签发边缘节点 ${nodeKey} 准入令牌（明文仅展示一次，服务端仅存 SHA-256 哈希）`);
    await fetchNodesQuietly();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function revokeNode(nodeKey) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/edge/nodes/${encodeURIComponent(nodeKey)}/revoke`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: "{}",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (issuedBundle.value?.nodeKey === nodeKey) {
      issuedBundle.value = null;
    }
    flashOk(
      `已吊销节点 ${nodeKey} 令牌` +
        (data.activeSessionTerminated ? "，并已实时强制断开其活跃 WebSocket 隧道" : "")
    );
    await fetchNodesQuietly();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function rotateToken(nodeKey) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/edge/nodes/${encodeURIComponent(nodeKey)}/rotate-token`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: "{}",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    issuedBundle.value = {
      nodeKey,
      token: data.enrollmentToken,
      cli: data.joinCommands?.cli || "",
      docker: data.joinCommands?.docker || "",
    };
    flashOk(`已轮换节点 ${nodeKey} 准入令牌，请复制新的一行接入命令更新边缘端`);
    await fetchNodesQuietly();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function applyPreset(preset) {
  if (preset === "ollama_models") {
    bench.capability = "ollama";
    bench.method = "GET";
    bench.path = "/v1/models";
    bench.bodyText = "";
  } else if (preset === "ollama_chat") {
    bench.capability = "ollama";
    bench.method = "POST";
    bench.path = "/v1/chat/completions";
    bench.bodyText = JSON.stringify(
      {
        model: "qwen2.5:7b",
        messages: [{ role: "user", content: "你好，请返回边缘算力节点自检状态。" }],
        stream: false,
      },
      null,
      2
    );
  } else if (preset === "vllm_health") {
    bench.capability = "vllm";
    bench.method = "GET";
    bench.path = "/health";
    bench.bodyText = "";
  }
}

async function runBenchInvoke() {
  const cap = bench.capability.trim().toLowerCase();
  if (!cap) {
    errorMsg.value = "请选择或输入目标能力名称（如 ollama）";
    return;
  }
  let parsedHeaders = {};
  if (bench.headersJson.trim()) {
    try {
      parsedHeaders = JSON.parse(bench.headersJson);
    } catch {
      errorMsg.value = "自定义请求头 JSON 格式有误";
      return;
    }
  }

  busy.value = true;
  errorMsg.value = "";
  benchResult.value = null;
  const started = performance.now();

  try {
    let res;
    if (bench.mode === "direct") {
      const nk = bench.nodeKey.trim().toLowerCase();
      if (!nk) throw new Error("直连模式下请选择目标节点 nodeKey");
      const sub = bench.path.startsWith("/") ? bench.path : `/${bench.path}`;
      const fetchOpts = {
        method: bench.method,
        headers: {
          ...parsedHeaders,
          "X-Edge-Timeout-Ms": String(bench.timeoutMs || 15000),
        },
        credentials: "same-origin",
      };
      if (bench.method !== "GET" && bench.method !== "HEAD" && bench.bodyText.trim()) {
        fetchOpts.body = bench.bodyText;
        if (!fetchOpts.headers["Content-Type"]) {
          fetchOpts.headers["Content-Type"] = "application/json";
        }
      }
      res = await fetch(
        `/api/edge/nodes/${encodeURIComponent(nk)}/proxy/${encodeURIComponent(cap)}${sub}`,
        fetchOpts
      );
    } else {
      let bodyVal = null;
      if (bench.method !== "GET" && bench.method !== "HEAD" && bench.bodyText.trim()) {
        try {
          bodyVal = JSON.parse(bench.bodyText);
        } catch {
          bodyVal = bench.bodyText;
        }
      }
      res = await fetch(`/api/edge/pool/${encodeURIComponent(cap)}/invoke`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({
          method: bench.method,
          path: bench.path || "/",
          headers: parsedHeaders,
          body: bodyVal,
          timeoutMs: Number(bench.timeoutMs) || 15000,
        }),
      });
    }

    const rawText = await res.text();
    let pretty = rawText;
    try {
      pretty = JSON.stringify(JSON.parse(rawText), null, 2);
    } catch {
      // plain text body
    }

    benchResult.value = {
      status: res.status,
      routedNode: res.headers.get("X-Edge-Node") || "-",
      nodeRttMs: res.headers.get("X-Edge-RTT-Ms") || "-",
      hubDurationMs: res.headers.get("X-Edge-Duration-Ms") || Math.round(performance.now() - started),
      reqId: res.headers.get("X-Edge-Req-Id") || "-",
      body: pretty || "(empty body)",
    };
    fetchInvocationsQuietly();
    fetchNodesQuietly();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="异地边缘算力连接器 (svc-edge · Zero-VPN Hybrid Relay)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新集群状态</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Top Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'nodes' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'nodes'"
        >
          1. 边缘算力节点池与 RTT 监控 ({{ onlineNodes.length }}/{{ effectiveNodes.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'bench' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'bench'"
        >
          2. 能力池负载均衡与在线联调台
        </pf-button>
        <pf-button
          :variant="tab === 'guide' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'guide'"
        >
          3. 异地安全接入向导 (Zero-VPN)
        </pf-button>
        <pf-button
          :variant="tab === 'audit' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'audit'; fetchInvocationsQuietly()"
        >
          4. 边缘调用审计流水 ({{ effectiveInvocations.length }})
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 边缘算力节点池与实时 RTT 监控                            -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'nodes'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
          <div class="pf-card">
            <div class="pf-muted text-[12px]">已注册边缘节点总数</div>
            <div class="text-[22px] font-bold">{{ effectiveNodes.length }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">实时在线隧道 (WSS 活跃)</div>
            <div class="text-[22px] font-bold text-emerald-600">{{ onlineNodes.length }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">可用边缘能力池种类</div>
            <div class="text-[22px] font-bold">{{ Object.keys(activeCapabilityMap).length }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">已吊销隔离节点</div>
            <div class="text-[22px] font-bold text-amber-600">{{ revokedNodeCount }}</div>
          </div>
        </div>

        <!-- One-time Enrollment Token Banner -->
        <div v-if="issuedBundle" class="pf-card border-2 border-emerald-500/60">
          <div class="flex items-center justify-between mb-2 flex-wrap gap-2">
            <div class="font-semibold text-[15px]">
              🔑 节点 <code>{{ issuedBundle.nodeKey }}</code> 准入凭证已生成（仅本次可见，数据库仅存储 SHA-256 哈希）
            </div>
            <pf-button size="sm" variant="default" @click="issuedBundle = null">我已妥善保存</pf-button>
          </div>
          <div class="grid grid-cols-1 gap-3 text-[13px]">
            <div>
              <div class="pf-muted mb-1">Enrollment Token：</div>
              <div class="flex items-center gap-2 flex-wrap">
                <code class="px-2 py-1 rounded bg-slate-900 text-emerald-300 break-all">{{ issuedBundle.token }}</code>
                <pf-button size="sm" @click="copyText(issuedBundle.token, '准入 Token')">复制 Token</pf-button>
              </div>
            </div>
            <div>
              <div class="pf-muted mb-1">方式 A · 校内/异地宿主机单二进制一行接入（免 root / 免 NET_ADMIN）：</div>
              <div class="flex items-center gap-2 flex-wrap">
                <code class="px-2 py-1.5 rounded bg-slate-900 text-sky-200 break-all flex-1">{{ issuedBundle.cli }}</code>
                <pf-button size="sm" variant="primary" @click="copyText(issuedBundle.cli, 'CLI 一行接入命令')">
                  复制 CLI 命令
                </pf-button>
              </div>
            </div>
            <div>
              <div class="pf-muted mb-1">方式 B · Docker 容器零特权守护运行命令：</div>
              <div class="flex items-center gap-2 flex-wrap">
                <code class="px-2 py-1.5 rounded bg-slate-900 text-amber-200 break-all flex-1">{{ issuedBundle.docker }}</code>
                <pf-button size="sm" @click="copyText(issuedBundle.docker, 'Docker 一行接入命令')">
                  复制 Docker 命令
                </pf-button>
              </div>
            </div>
          </div>
        </div>

        <!-- Admin Create Node Form -->
        <div v-if="isAdmin" class="pf-card">
          <h2 class="m-0 mb-2 text-[15px] font-semibold">签发异地边缘算力节点准入令牌</h2>
          <div class="pf-muted text-[12.5px] mb-3">
            节点仅允许暴露在下方显式授权的 <code>allowedCapabilities</code> 白名单能力，且与边缘 Agent 本地 <code>--expose</code> 具名服务取严格交集。
          </div>
          <div class="pf-form grid grid-cols-1 md:grid-cols-4 gap-3 items-end">
            <label class="flex flex-col gap-1 text-[13px]">
              <span>节点标识 (nodeKey)</span>
              <input v-model="createForm.nodeKey" class="pf-input" placeholder="lab-4090-01" />
            </label>
            <label class="flex flex-col gap-1 text-[13px]">
              <span>节点备注名称</span>
              <input v-model="createForm.name" class="pf-input" placeholder="校内实验室 4090 节点" />
            </label>
            <label class="flex flex-col gap-1 text-[13px]">
              <span>授权能力白名单 (逗号分隔)</span>
              <input v-model="createForm.capsText" class="pf-input" placeholder="ollama, vllm, vision" />
            </label>
            <div>
              <pf-button variant="primary" :disabled="busy" @click="createEdgeNode">
                + 生成入网 Token 与接入命令
              </pf-button>
            </div>
          </div>
        </div>

        <!-- Nodes Table -->
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">边缘算力节点实时状态与能力交集</h2>
              <div class="pf-muted text-[12.5px]">
                隧道入口：<code>{{ hubWsUrl || "/api/edge/public/tunnel" }}</code> · 每 15 秒自动测量双向 WebSocket RTT
              </div>
            </div>
            <pf-button size="sm" @click="fetchNodesQuietly">⚡ 刷新实时 RTT</pf-button>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>节点标识 / 名称</th>
                <th>在线与状态</th>
                <th>实时 RTT</th>
                <th>云端授权白名单</th>
                <th>实际生效能力交集</th>
                <th>来源出口 IP / 版本</th>
                <th>累计调用 / 最近心跳</th>
                <th v-if="isAdmin">安全管控</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveNodes.length">
                <td :colspan="isAdmin ? 8 : 7" class="pf-muted text-center py-6">
                  暂无边缘节点。管理员可在上方一键签发入网 Token，复制一行命令在实验室/异地机器启动连接器。
                </td>
              </tr>
              <tr v-for="n in effectiveNodes" :key="n.nodeKey">
                <td>
                  <div class="font-semibold"><code>{{ n.nodeKey }}</code></div>
                  <div class="pf-muted text-[12px]">{{ n.name }} · <code>{{ n.tokenPrefix }}</code></div>
                </td>
                <td>
                  <div class="flex gap-1.5 items-center flex-wrap">
                    <pf-badge v-if="n.status === 'revoked'" tone="danger">已吊销</pf-badge>
                    <pf-badge v-else-if="n.online" tone="ok">在线 (WSS)</pf-badge>
                    <pf-badge v-else tone="default">离线待连</pf-badge>
                  </div>
                </td>
                <td>
                  <pf-badge :tone="rttTone(n.rttMs, n.online)">
                    {{ n.online ? `${n.rttMs || 1} ms` : "-" }}
                  </pf-badge>
                </td>
                <td>
                  <div class="flex gap-1 flex-wrap">
                    <pf-badge v-for="c in n.allowedCapabilities || []" :key="c" tone="default">
                      {{ c }}
                    </pf-badge>
                  </div>
                </td>
                <td>
                  <div v-if="(n.effectiveCapabilities || []).length" class="flex gap-1 flex-wrap">
                    <pf-badge v-for="c in n.effectiveCapabilities" :key="c" tone="ok">
                      ✓ {{ c }}
                    </pf-badge>
                  </div>
                  <span v-else class="pf-muted text-[12px]">无就绪交集</span>
                </td>
                <td class="text-[12.5px]">
                  <div>{{ n.remoteIp || "-" }}</div>
                  <div class="pf-muted">{{ n.agentVersion ? `v${n.agentVersion}` : "-" }}</div>
                </td>
                <td class="text-[12.5px]">
                  <div>{{ n.totalRequests || 0 }} 次</div>
                  <div class="pf-muted">{{ formatTime(n.lastSeenAt) }}</div>
                </td>
                <td v-if="isAdmin">
                  <div class="flex gap-1.5 flex-wrap">
                    <pf-button
                      size="sm"
                      variant="default"
                      :disabled="busy"
                      @click="rotateToken(n.nodeKey)"
                    >
                      轮换令牌
                    </pf-button>
                    <pf-button
                      v-if="n.status === 'active'"
                      size="sm"
                      variant="danger"
                      :disabled="busy"
                      @click="revokeNode(n.nodeKey)"
                    >
                      立即吊销断连
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 能力池负载均衡与在线联调台                              -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'bench'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">能力池最低 RTT 路由与在线联调台</h2>
              <div class="pf-muted text-[12.5px]">
                网关在向边缘隧道下发请求前，强制剥离 <code>Authorization</code>、<code>Cookie</code> 与全部 <code>X-PF-*</code> 平台敏感凭证。
              </div>
            </div>
            <div class="flex gap-2 flex-wrap">
              <pf-button size="sm" @click="applyPreset('ollama_models')">预设：Ollama 模型列表</pf-button>
              <pf-button size="sm" @click="applyPreset('ollama_chat')">预设：Ollama 对话推理</pf-button>
              <pf-button size="sm" @click="applyPreset('vllm_health')">预设：vLLM 健康检查</pf-button>
            </div>
          </div>

          <div class="pf-form grid grid-cols-1 md:grid-cols-4 gap-3 mb-3">
            <label class="flex flex-col gap-1 text-[13px]">
              <span>路由模式</span>
              <select v-model="bench.mode" class="pf-input">
                <option value="pool">能力池自动选路 (最低 RTT)</option>
                <option value="direct">指定边缘节点直连</option>
              </select>
            </label>
            <label class="flex flex-col gap-1 text-[13px]">
              <span>目标能力 (capability)</span>
              <input v-model="bench.capability" list="cap-list" class="pf-input" placeholder="ollama" />
              <datalist id="cap-list">
                <option v-for="c in allCapabilities" :key="c" :value="c"></option>
              </datalist>
            </label>
            <label v-if="bench.mode === 'direct'" class="flex flex-col gap-1 text-[13px]">
              <span>目标节点 (nodeKey)</span>
              <select v-model="bench.nodeKey" class="pf-input">
                <option value="">-- 选择节点 --</option>
                <option v-for="n in effectiveNodes" :key="n.nodeKey" :value="n.nodeKey">
                  {{ n.nodeKey }} ({{ n.online ? `${n.rttMs || 1}ms 在线` : "离线" }})
                </option>
              </select>
            </label>
            <label class="flex flex-col gap-1 text-[13px]">
              <span>HTTP 方法与边缘子路径</span>
              <div class="flex gap-1.5">
                <select v-model="bench.method" class="pf-input w-28">
                  <option>GET</option>
                  <option>POST</option>
                  <option>PUT</option>
                  <option>DELETE</option>
                </select>
                <input v-model="bench.path" class="pf-input flex-1" placeholder="/v1/models" />
              </div>
            </label>
          </div>

          <div class="grid grid-cols-1 md:grid-cols-2 gap-3 mb-3">
            <label class="flex flex-col gap-1 text-[13px]">
              <span>业务请求头 JSON（平台令牌自动剥离）</span>
              <textarea v-model="bench.headersJson" rows="4" class="pf-input font-mono text-[12px]"></textarea>
            </label>
            <label class="flex flex-col gap-1 text-[13px]">
              <span>请求体 Payload（POST/PUT 时发送，上限 8 MiB）</span>
              <textarea
                v-model="bench.bodyText"
                rows="4"
                class="pf-input font-mono text-[12px]"
                placeholder='{"model": "qwen2.5:7b", "prompt": "Hello Edge"}'
              ></textarea>
            </label>
          </div>

          <pf-button variant="primary" :disabled="busy" @click="runBenchInvoke">
            🚀 通过反向 WebSocket 隧道发送测试请求
          </pf-button>
        </div>

        <div v-if="benchResult" class="pf-card">
          <div class="flex items-center justify-between mb-2 flex-wrap gap-2">
            <div class="flex items-center gap-2 flex-wrap">
              <span class="font-semibold text-[15px]">边缘响应结果</span>
              <pf-badge :tone="httpStatusTone(benchResult.status)">HTTP {{ benchResult.status }}</pf-badge>
              <pf-badge tone="default">命中节点: {{ benchResult.routedNode }}</pf-badge>
              <pf-badge tone="default">节点心跳 RTT: {{ benchResult.nodeRttMs }} ms</pf-badge>
              <pf-badge tone="ok">端到端总耗时: {{ benchResult.hubDurationMs }} ms</pf-badge>
            </div>
            <span class="pf-muted text-[12px]">ReqID: <code>{{ benchResult.reqId }}</code></span>
          </div>
          <pre class="p-3 rounded bg-slate-950 text-slate-100 text-[12.5px] overflow-x-auto m-0">{{ benchResult.body }}</pre>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 异地安全接入向导 (Zero-VPN 合规架构对比)                -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'guide'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">
            为什么采用应用层单向 443 WSS 连接器（Kubernetes Konnectivity / Azure Hybrid Connection 模式）？
          </h2>
          <p class="pf-muted text-[13px] m-0 mb-4">
            在高校实验室 NAT、企业办公网与异地私有 GPU 机房接入云端平台时，传统三层 VPN 会将整个内网网段桥接暴露。
            <code>svc-edge</code> 采用纯应用层单向标准 WebSocket (RFC 6455) 多路复用隧道，兼顾开箱即用与企业信息安全合规。
          </p>

          <table class="pf-table">
            <thead>
              <tr>
                <th>安全与运维维度</th>
                <th>传统 L3 VPN (WireGuard / OpenVPN)</th>
                <th>传统端口穿透工具</th>
                <th>PlatFarm svc-edge (应用层混合连接器)</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td class="font-semibold">防火墙与网络协议</td>
                <td>需开放 UDP 端口或 STUN 打洞，易被校园网/企业防火墙阻断</td>
                <td>需额外维护中继端口池与复杂自定义协议</td>
                <td><pf-badge tone="ok">仅单向出站标准 TCP 443 WSS</pf-badge> 兼容标准网关与企业正向代理</td>
              </tr>
              <tr>
                <td class="font-semibold">系统与容器特权要求</td>
                <td>需创建虚拟网卡 <code>TUN/TAP</code>，强制要求 <code>root</code> / <code>CAP_NET_ADMIN</code></td>
                <td>通常无需网卡，但缺乏统一平台级 RBAC 与审计</td>
                <td><pf-badge tone="ok">100% 普通用户态进程</pf-badge> 零 <code>privileged</code>、零 <code>NET_ADMIN</code></td>
              </tr>
              <tr>
                <td class="font-semibold">内网横向移动风险</td>
                <td>三层网段互通，一旦云端凭据泄露可扫描整个实验室/公司内网</td>
                <td>任意 TCP 端口映射易误暴露 SSH / 数据库端口</td>
                <td>
                  <pf-badge tone="ok">零内网暴露</pf-badge> 仅锁定转发显式绑定的本地 <code>127.0.0.1</code> 具名服务且与云端白名单取交集
                </td>
              </tr>
              <tr>
                <td class="font-semibold">凭据隔离与秒级吊销</td>
                <td>静态密钥分发难回收，云端请求可能透传内部 Token</td>
                <td>共享静态 secret，缺少租户隔离与细粒度审计</td>
                <td>
                  <pf-badge tone="ok">SHA-256 哈希入库 + 自动剥离平台 JWT</pf-badge> 支持一键秒级断连与 <code>svc-mesh</code> 人工审批
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
          <div class="pf-card">
            <div class="font-semibold mb-1">第 1 步：云端签发受限准入令牌</div>
            <div class="pf-muted text-[13px]">
              租户管理员在「节点池」页指定节点名（如 <code>lab-4090-01</code>）与允许的能力白名单（如 <code>ollama, vllm</code>），系统生成一次性 <code>pf_edge_...</code> 令牌。
            </div>
          </div>
          <div class="pf-card">
            <div class="font-semibold mb-1">第 2 步：异地算力机一行启动连接器</div>
            <div class="pf-muted text-[13px]">
              在校内或异地 GPU 服务器运行同一个 <code>svc-edge --agent</code> 二进制，通过 <code>--expose ollama=http://127.0.0.1:11434</code> 显式绑定本机服务。
            </div>
          </div>
          <div class="pf-card">
            <div class="font-semibold mb-1">第 3 步：按最低 RTT 安全调用与审计</div>
            <div class="pf-muted text-[13px]">
              业务服务、OpenAPI 伙伴或 <code>svc-mesh</code> 智能体直接调用 <code>POST /api/edge/pool/ollama/invoke</code>，自动路由至延迟最低的在线节点。
            </div>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: 边缘调用审计流水                                        -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'audit'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">边缘算力反向调用审计与性能诊断流水</h2>
              <div class="pf-muted text-[12.5px]">
                记录每一次经由多路复用隧道转发的调用方身份、命中节点、HTTP 状态码、端到端耗时与异常原因。
              </div>
            </div>
            <div class="flex gap-2 items-center flex-wrap">
              <input
                v-model="auditFilter.nodeKey"
                class="pf-input w-40"
                placeholder="按 nodeKey 过滤"
                @keyup.enter="fetchInvocationsQuietly"
              />
              <input
                v-model="auditFilter.capability"
                class="pf-input w-36"
                placeholder="按 capability 过滤"
                @keyup.enter="fetchInvocationsQuietly"
              />
              <pf-button size="sm" variant="primary" @click="fetchInvocationsQuietly">查询流水</pf-button>
            </div>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>时间</th>
                <th>请求 ID</th>
                <th>能力池 / 命中节点</th>
                <th>方法与目标路径</th>
                <th>状态码</th>
                <th>耗时</th>
                <th>调用主体</th>
                <th>异常诊断</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveInvocations.length">
                <td colspan="8" class="pf-muted text-center py-6">暂无边缘调用流水记录。</td>
              </tr>
              <tr v-for="inv in effectiveInvocations" :key="inv.id">
                <td class="text-[12.5px]">{{ formatTime(inv.createdAt) }}</td>
                <td><code class="text-[12px]">{{ inv.reqId }}</code></td>
                <td>
                  <pf-badge tone="default">{{ inv.capability }}</pf-badge>
                  <span class="ml-1 text-[12.5px]"><code>{{ inv.nodeKey || "(offline)" }}</code></span>
                </td>
                <td>
                  <code>{{ inv.method }} {{ inv.targetPath }}</code>
                </td>
                <td>
                  <pf-badge :tone="httpStatusTone(inv.statusCode)">{{ inv.statusCode }}</pf-badge>
                </td>
                <td>{{ inv.durationMs }} ms</td>
                <td class="text-[12.5px]">{{ inv.caller || "-" }}</td>
                <td class="text-[12px] text-rose-500">{{ inv.errorMsg || "-" }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
