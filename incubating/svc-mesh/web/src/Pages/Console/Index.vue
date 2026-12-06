<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  agents: { type: Array, default: () => [] },
  tools: { type: Array, default: () => [] },
  approvals: { type: Array, default: () => [] },
  runs: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("agents");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const pendingCount = computed(
  () => (props.approvals || []).filter((a) => a.status === "pending").length
);
const highRiskToolCount = computed(
  () => (props.tools || []).filter((t) => t.approvalRequired).length
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 4500);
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
    flashOk(`已生成${label}`);
  }
}

function reloadAll() {
  router.reload({
    only: ["agents", "tools", "approvals", "runs"],
  });
}

// ── Tab 1: Agents & Google A2A Card ─────────────────────────────────

const previewCard = ref(null);
const previewCardAgentId = ref("");

const agentForm = reactive({
  id: "",
  name: "",
  description: "",
  engine: "llm",
  model: "auto",
  endpointUrl: "",
  systemPrompt: "",
  allowedScopes: "svc-rag:rag.read",
  skillsTags: "rag,knowledge,search",
  maxHops: 3,
  maxCredits: 300,
  enabled: true,
  editing: false,
});

function resetAgentForm() {
  agentForm.id = "";
  agentForm.name = "";
  agentForm.description = "";
  agentForm.engine = "llm";
  agentForm.model = "auto";
  agentForm.endpointUrl = "";
  agentForm.systemPrompt = "";
  agentForm.allowedScopes = "svc-rag:rag.read";
  agentForm.skillsTags = "rag,knowledge,search";
  agentForm.maxHops = 3;
  agentForm.maxCredits = 300;
  agentForm.enabled = true;
  agentForm.editing = false;
}

function editAgent(a) {
  agentForm.id = a.id;
  agentForm.name = a.name || "";
  agentForm.description = a.description || "";
  agentForm.engine = a.engine || "llm";
  agentForm.model = a.model || "auto";
  agentForm.endpointUrl = a.endpointUrl || "";
  agentForm.systemPrompt = a.systemPrompt || "";
  agentForm.allowedScopes = a.allowedScopes || "*";
  agentForm.skillsTags = a.skillsTags || "";
  agentForm.maxHops = Number(a.maxHops || 5);
  agentForm.maxCredits = Number(a.maxCredits || 500);
  agentForm.enabled = Boolean(a.enabled);
  agentForm.editing = true;
  tab.value = "agents";
}

async function saveAgent() {
  const id = agentForm.id.trim().toLowerCase();
  if (!id) {
    errorMsg.value = "请填写智能体唯一标识 ID（如 ops-specialist）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/mesh/admin/agents/${encodeURIComponent(id)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: agentForm.name || id,
        description: agentForm.description,
        engine: agentForm.engine,
        model: agentForm.model || "auto",
        endpointUrl: agentForm.endpointUrl,
        systemPrompt: agentForm.systemPrompt,
        allowedScopes: agentForm.allowedScopes || "*",
        skillsTags: agentForm.skillsTags,
        maxHops: Number(agentForm.maxHops) || 3,
        maxCredits: Number(agentForm.maxCredits) || 300,
        enabled: Boolean(agentForm.enabled),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存专职智能体 ${id}`);
    resetAgentForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removeAgent(id) {
  if (!confirm(`确定移除智能体 ${id} 吗？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/mesh/admin/agents/${encodeURIComponent(id)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除智能体 ${id}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function inspectAgentCard(agentId) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const url =
      agentId === "supervisor"
        ? "/api/mesh/public/agent-card"
        : `/api/mesh/agents/${encodeURIComponent(agentId)}/card`;
    const res = await fetch(url, { credentials: "same-origin" });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    previewCardAgentId.value = agentId;
    previewCard.value = JSON.stringify(data, null, 2);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Governed MCP Hub & IDE Snippet ───────────────────────────

const gatewayOrigin = computed(() => {
  if (typeof window !== "undefined" && window.location?.origin) {
    return window.location.origin;
  }
  return "http://localhost:18000";
});

const mcpClientSnippet = computed(() =>
  JSON.stringify(
    {
      mcpServers: {
        "platfarm-mesh": {
          type: "streamable-http",
          url: `${gatewayOrigin.value}/api/mesh/mcp`,
          headers: {
            Authorization: "Bearer <YOUR_PLATFARM_ACCESS_OR_APP_TOKEN>",
          },
        },
      },
    },
    null,
    2
  )
);

const toolForm = reactive({
  name: "",
  service: "custom",
  description: "",
  method: "POST",
  path: "/api/",
  scope: "",
  approvalRequired: false,
  inputSchemaJson: '{"type":"object","properties":{"id":{"type":"string"}}}',
  enabled: true,
});

function resetToolForm() {
  toolForm.name = "";
  toolForm.service = "custom";
  toolForm.description = "";
  toolForm.method = "POST";
  toolForm.path = "/api/";
  toolForm.scope = "";
  toolForm.approvalRequired = false;
  toolForm.inputSchemaJson = '{"type":"object","properties":{"id":{"type":"string"}}}';
  toolForm.enabled = true;
}

function editCustomTool(t) {
  toolForm.name = t.name;
  toolForm.service = t.service || "custom";
  toolForm.description = t.description || t.desc || "";
  toolForm.method = t.method || "POST";
  toolForm.path = t.path || "/api/";
  toolForm.scope = t.scope || "";
  toolForm.approvalRequired = Boolean(t.approvalRequired);
  toolForm.inputSchemaJson = JSON.stringify(t.inputSchema || { type: "object", properties: {} }, null, 2);
  toolForm.enabled = true;
  tab.value = "mcp";
}

async function saveCustomTool() {
  const name = toolForm.name.trim();
  if (!name) {
    errorMsg.value = "请填写工具名称（如 crm.delete_customer）";
    return;
  }
  try {
    JSON.parse(toolForm.inputSchemaJson || "{}");
  } catch {
    errorMsg.value = "Input Schema 必须是合法的 JSON 对象";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/mesh/admin/tools/${encodeURIComponent(name)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        service: toolForm.service || "custom",
        description: toolForm.description,
        method: toolForm.method || "POST",
        path: toolForm.path,
        scope: toolForm.scope,
        approvalRequired: Boolean(toolForm.approvalRequired),
        inputSchemaJson: toolForm.inputSchemaJson || "{}",
        enabled: Boolean(toolForm.enabled),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存受控 MCP 工具 ${name}`);
    resetToolForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removeCustomTool(name) {
  if (!confirm(`确定删除自定义工具 ${name} 吗？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/mesh/admin/tools/${encodeURIComponent(name)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已移除自定义工具 ${name}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Human-in-the-Loop (HITL) Approvals ───────────────────────

const approvalFilter = ref("all");
const decisionNotes = reactive({});

const filteredApprovals = computed(() => {
  const list = props.approvals || [];
  if (approvalFilter.value === "all") return list;
  return list.filter((a) => a.status === approvalFilter.value);
});

async function submitDecision(approvalId, decision) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const note = decisionNotes[approvalId] || "";
    const res = await fetch(`/api/mesh/approvals/${approvalId}/decide`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ decision, note }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (decision === "approve") {
      flashOk(`审批单 #${approvalId} 已批准放行，运行状态：${data.runStatus || "succeeded"}`);
    } else {
      flashOk(`审批单 #${approvalId} 已驳回拦截`);
    }
    if (data.run) {
      activeTraceRun.value = data.run;
    }
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Multi-Agent Playground & Waterfall Traces ────────────────

const playForm = reactive({
  agentId: "supervisor",
  task: "请检索企业知识库中关于单库多 Schema 架构与零信任网关的设计规范文档",
  maxHops: 5,
  maxCredits: 500,
});

const activeTraceRun = ref(null);

function applyPreset(preset) {
  if (preset === "rag") {
    playForm.agentId = "supervisor";
    playForm.task = "检索知识库架构文档：查询 PlatFarm 单库多 Schema 与微服务网关规范";
    playForm.maxHops = 5;
    playForm.maxCredits = 500;
  } else if (preset === "refund") {
    playForm.agentId = "supervisor";
    playForm.task = "对订单 ORD-1001 发起 99 元退款，原因：客户重复下单申请原路退回";
    playForm.maxHops = 5;
    playForm.maxCredits = 500;
  } else if (preset === "scope_deny") {
    playForm.agentId = "rag-specialist";
    playForm.task = "对订单 ORD-1001 发起 99 元退款（验证最小权限护栏 403 拦截）";
    playForm.maxHops = 3;
    playForm.maxCredits = 300;
  } else if (preset === "budget_halt") {
    playForm.agentId = "supervisor";
    playForm.task = "检索知识库架构文档（验证单次算力预算 5 额度硬封顶熔断）";
    playForm.maxHops = 5;
    playForm.maxCredits = 5;
  }
}

async function runPlayground(presetKey = "") {
  if (presetKey) {
    applyPreset(presetKey);
  }
  if (!playForm.task.trim()) {
    errorMsg.value = "请输入自然语言协同任务内容";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/mesh/a2a/tasks", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        agentId: playForm.agentId || "supervisor",
        task: playForm.task,
        maxHops: Number(playForm.maxHops) || 5,
        maxCredits: Number(playForm.maxCredits) || 500,
      }),
    });
    const data = await res.json();
    activeTraceRun.value = {
      runId: data.runId || "-",
      agentId: data.agentId || playForm.agentId,
      delegatedTo: data.delegatedTo || "",
      status: data.status || (res.ok ? "succeeded" : "failed"),
      output: data.output || data.error || "",
      hopsUsed: data.hopsUsed ?? 0,
      maxHops: data.maxHops ?? playForm.maxHops,
      creditsUsed: data.creditsConsumed ?? 0,
      maxCredits: data.maxCredits ?? playForm.maxCredits,
      approvalId: data.approvalId || 0,
      steps: data.steps || [],
    };
    if (data.status === "awaiting_approval") {
      flashOk(`高危操作已挂起（审批单 #${data.approvalId}），请前往「高危操作人工审批台」放行或驳回`);
    } else if (res.ok) {
      flashOk(`任务执行完成（状态：${data.status}，消耗 ${data.creditsConsumed || 0} 额度）`);
    } else {
      errorMsg.value = `护栏拦截 [HTTP ${res.status}]：${data.output || data.error}`;
    }
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function selectHistoryRun(r) {
  activeTraceRun.value = {
    runId: r.runId,
    agentId: r.agentId,
    status: r.status,
    output: r.output,
    hopsUsed: r.hopsUsed,
    maxHops: r.maxHops,
    creditsUsed: r.creditsUsed,
    maxCredits: r.maxCredits,
    steps: r.steps || [],
  };
  tab.value = "playground";
}

function statusBadgeTone(st) {
  switch (st) {
    case "succeeded":
    case "approved":
    case "passed":
    case "delegated":
      return "ok";
    case "awaiting_approval":
    case "pending":
      return "warn";
    default:
      return "danger";
  }
}

function stepLabel(stepType) {
  const map = {
    a2a_handoff: "🔀 A2A 路由移交",
    scope_check: "🛡️ 权限核验通过",
    scope_guard: "🚫 最小权限拦截",
    loop_guard: "🔁 环路/跳数熔断",
    budget_guard: "💰 预算硬封顶熔断",
    hitl_gate: "⏳ HITL 人工审批挂起",
    hitl_approved: "✅ 人工批准并执行",
    hitl_rejected: "❌ 人工驳回终止",
    tool_call: "🔧 受控 MCP 工具调用",
    agent_reply: "💬 智能体推理回复",
  };
  return map[stepType] || stepType;
}
</script>

<template>
  <div>
    <pf-topbar title="企业级智能体网格与治理中心" badge="svc-mesh">
      <span v-if="auth?.username" class="pf-muted text-[12.5px]">
        {{ auth.username }} ({{ auth.role }} · 租户 #{{ auth.tenantId || 1 }})
      </span>
      <pf-badge v-if="pendingCount > 0" tone="warn" class="cursor-pointer" @click="tab = 'approvals'">
        ⏳ {{ pendingCount }} 笔待审批
      </pf-badge>
      <pf-button size="sm" @click="reloadAll">刷新状态</pf-button>
    </pf-topbar>

    <main class="pf-container flex flex-col gap-4 py-4">
      <pf-alert v-if="notice" tone="ok">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- Overview Metrics Strip -->
      <div class="grid grid-cols-2 md:grid-cols-4 gap-3">
        <div class="pf-card py-3">
          <div class="pf-muted text-[12px]">专职智能体编队</div>
          <div class="text-[20px] font-bold">{{ agents.length }} 个</div>
          <div class="pf-muted text-[12px]">支持 Google A2A 自动移交</div>
        </div>
        <div class="pf-card py-3">
          <div class="pf-muted text-[12px]">受控 MCP 工具总数</div>
          <div class="text-[20px] font-bold">
            {{ tools.length }} 项
            <span class="text-[12px] font-normal pf-muted">（含 {{ highRiskToolCount }} 项高危审批）</span>
          </div>
          <div class="pf-muted text-[12px]">零 Sidecar 自动汇聚 + OBO 透传</div>
        </div>
        <div class="pf-card py-3">
          <div class="pf-muted text-[12px]">高危待人工审批 (HITL)</div>
          <div class="text-[20px] font-bold">{{ pendingCount }} 笔</div>
          <div class="pf-muted text-[12px]">资金退款/删改操作先挂起后执行</div>
        </div>
        <div class="pf-card py-3">
          <div class="pf-muted text-[12px]">网格调用轨迹 (Runs)</div>
          <div class="text-[20px] font-bold">{{ runs.length }} 条</div>
          <div class="pf-muted text-[12px]">跳数环路检测 + 单次预算封顶</div>
        </div>
      </div>

      <!-- 4-Tab Navigation Bar -->
      <div class="pf-toolbar flex-wrap gap-2">
        <pf-button
          :variant="tab === 'agents' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'agents'"
        >
          1. 智能体编队与 A2A 卡片 ({{ agents.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'mcp' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'mcp'"
        >
          2. 受控 MCP 工具目录与 IDE 接入 ({{ tools.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'approvals' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'approvals'"
        >
          3. 高危操作人工审批台 ({{ pendingCount }} 待审)
        </pf-button>
        <pf-button
          :variant="tab === 'playground' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'playground'"
        >
          4. 多智能体协同演练场与调用瀑布流
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 智能体编队与 A2A 卡片 (Agents)                           -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'agents'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div
            v-for="a in agents"
            :key="a.id"
            class="pf-card flex flex-col justify-between gap-3"
          >
            <div>
              <div class="flex items-center justify-between gap-2 mb-1">
                <span class="font-semibold text-[16px]">{{ a.name }}</span>
                <pf-badge :tone="a.enabled ? 'ok' : 'warn'">
                  {{ a.enabled ? a.id : `${a.id} (停用)` }}
                </pf-badge>
              </div>
              <p class="pf-muted text-[12.5px] my-2">{{ a.description }}</p>
              <div class="text-[12.5px] flex flex-col gap-1">
                <div>
                  ⚙️ 引擎 / 模型：<code>{{ a.engine }}</code> · <code>{{ a.model }}</code>
                </div>
                <div class="break-all">
                  🔐 允许 Scope：<code>{{ a.allowedScopes }}</code>
                </div>
                <div>
                  🏷️ 技能标签：<span class="pf-muted">{{ a.skillsTags || "-" }}</span>
                </div>
                <div>
                  🚧 护栏上限：最大 <strong>{{ a.maxHops }}</strong> 跳 · 单次预算
                  <strong>{{ a.maxCredits }}</strong> 额度
                </div>
              </div>
            </div>

            <div class="flex gap-2 flex-wrap pt-2">
              <pf-button size="sm" variant="primary" @click="inspectAgentCard(a.id)">
                预览 A2A Card
              </pf-button>
              <pf-button
                size="sm"
                @click="
                  playForm.agentId = a.id;
                  tab = 'playground';
                "
              >
                去演练
              </pf-button>
              <pf-button v-if="isAdmin" size="sm" @click="editAgent(a)">编辑</pf-button>
              <pf-button
                v-if="isAdmin && a.id !== 'supervisor'"
                size="sm"
                variant="danger"
                @click="removeAgent(a.id)"
              >
                删除
              </pf-button>
            </div>
          </div>
        </div>

        <!-- Google A2A Agent Card JSON Preview -->
        <div v-if="previewCard" class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h3 class="m-0 text-[15px] font-semibold">
              Google A2A 标准发现卡片预览 ({{ previewCardAgentId }})
            </h3>
            <div class="flex gap-2">
              <pf-button size="sm" variant="primary" @click="copyText(previewCard, 'A2A Agent Card JSON')">
                一键复制 JSON
              </pf-button>
              <pf-button size="sm" @click="previewCard = null">关闭预览</pf-button>
            </div>
          </div>
          <pre class="font-mono text-[12px] overflow-x-auto m-0 p-3 rounded bg-black/5">{{ previewCard }}</pre>
        </div>

        <!-- Admin Agent Upsert Form -->
        <div v-if="isAdmin" class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ agentForm.editing ? `编辑专职智能体：${agentForm.id}` : "注册 / 更新专职智能体" }}
            </h2>
            <pf-button v-if="agentForm.editing" size="sm" @click="resetAgentForm">取消编辑</pf-button>
          </div>

          <form class="pf-form" @submit.prevent="saveAgent">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>智能体标识 (id)</label>
                <input
                  v-model="agentForm.id"
                  :disabled="agentForm.editing"
                  placeholder="如 audit-specialist"
                />
              </div>
              <div class="pf-field">
                <label>中文名称</label>
                <input v-model="agentForm.name" placeholder="如 合规审计专员智能体" />
              </div>
              <div class="pf-field">
                <label>驱动引擎 (engine)</label>
                <select v-model="agentForm.engine">
                  <option value="llm">llm (svc-ai 大模型网关)</option>
                  <option value="cli">cli (持久化 AI CLI 沙箱)</option>
                  <option value="external-a2a">external-a2a (外部远端 A2A 节点)</option>
                </select>
              </div>
              <div class="pf-field">
                <label>模型路由 (model)</label>
                <input v-model="agentForm.model" placeholder="auto / claude-sonnet-4 / gpt-4o" />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field md:col-span-2">
                <label>最小权限白名单 (allowedScopes，逗号分隔)</label>
                <input
                  v-model="agentForm.allowedScopes"
                  placeholder="如 svc-rag:rag.read,svc-sub:sub.read"
                />
              </div>
              <div class="pf-field">
                <label>跳数上限 (maxHops)</label>
                <input v-model.number="agentForm.maxHops" type="number" min="1" max="15" />
              </div>
              <div class="pf-field">
                <label>单次算力预算 (maxCredits)</label>
                <input v-model.number="agentForm.maxCredits" type="number" min="10" />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>A2A 语义路由技能标签 (skillsTags，逗号分隔)</label>
                <input v-model="agentForm.skillsTags" placeholder="如 audit,compliance,风控,日志" />
              </div>
              <div class="pf-field">
                <label>职责描述 (用于生成 Google A2A Agent Card)</label>
                <input v-model="agentForm.description" placeholder="专职处理某类垂直域任务..." />
              </div>
            </div>

            <div class="pf-field">
              <label>系统提示词 (systemPrompt)</label>
              <textarea v-model="agentForm.systemPrompt" rows="2" class="text-[12.5px]"></textarea>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="agentForm.enabled" type="checkbox" />
                <span>启用该智能体参与网格调度</span>
              </label>
              <pf-button variant="primary" :loading="busy || undefined" @click="saveAgent">
                保存智能体策略
              </pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 受控 MCP 工具目录与 IDE 接入 (MCP Hub)                    -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'mcp'" class="flex flex-col gap-4">
        <!-- Streamable HTTP IDE Configuration Card -->
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">
                Claude Desktop / Cursor / Antigravity 一键接入受控 MCP 网关
              </h2>
              <div class="pf-muted text-[12.5px]">
                零 Sidecar 统一入口 <code>POST /api/mesh/mcp</code>（自动执行 OBO 租户隔离与高危操作人工审批挂起）
              </div>
            </div>
            <pf-button
              size="sm"
              variant="primary"
              @click="copyText(mcpClientSnippet, 'mcpServers 配置')"
            >
              复制 mcpServers 配置
            </pf-button>
          </div>
          <pre class="font-mono text-[12px] overflow-x-auto m-0 p-3 rounded bg-black/5">{{ mcpClientSnippet }}</pre>
        </div>

        <!-- Merged Governed Tools Table -->
        <div class="pf-card overflow-x-auto">
          <h2 class="m-0 mb-3 text-[16px] font-semibold">全平台自动发现 + 自定义受控 MCP 工具清单</h2>
          <table class="pf-table w-full">
            <thead>
              <tr>
                <th>工具名称</th>
                <th>所属服务 / 来源</th>
                <th>目标路由</th>
                <th>要求权限 Scope</th>
                <th>安全闸门</th>
                <th>说明</th>
                <th v-if="isAdmin">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="t in tools" :key="t.name">
                <td>
                  <code class="font-semibold">{{ t.name }}</code>
                </td>
                <td>
                  <span>{{ t.service }}</span>
                  <pf-badge class="ml-1" :tone="t.source === 'custom' ? 'info' : 'ok'">
                    {{ t.source }}
                  </pf-badge>
                </td>
                <td>
                  <code>{{ t.method }} {{ t.path }}</code>
                </td>
                <td>
                  <code>{{ t.scope || "-" }}</code>
                </td>
                <td>
                  <pf-badge v-if="t.approvalRequired" tone="warn">⚠️ 需人工审批</pf-badge>
                  <pf-badge v-else tone="ok">自动放行</pf-badge>
                </td>
                <td class="text-[12.5px] pf-muted">{{ t.description || t.desc }}</td>
                <td v-if="isAdmin">
                  <div v-if="t.source === 'custom'" class="flex gap-1">
                    <pf-button size="sm" @click="editCustomTool(t)">编辑</pf-button>
                    <pf-button size="sm" variant="danger" @click="removeCustomTool(t.name)">
                      删除
                    </pf-button>
                  </div>
                  <span v-else class="pf-muted text-[12px]">清单自动汇聚</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Register Custom MCP Tool Form -->
        <div v-if="isAdmin" class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">注册自定义受控 MCP 工具</h2>
          <form class="pf-form" @submit.prevent="saveCustomTool">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>工具名称 (name)</label>
                <input v-model="toolForm.name" placeholder="如 notify.send_alert" />
              </div>
              <div class="pf-field">
                <label>目标服务标识</label>
                <input v-model="toolForm.service" placeholder="如 svc-notify / custom" />
              </div>
              <div class="pf-field">
                <label>HTTP 方法</label>
                <select v-model="toolForm.method">
                  <option value="POST">POST</option>
                  <option value="GET">GET</option>
                  <option value="PUT">PUT</option>
                  <option value="DELETE">DELETE</option>
                </select>
              </div>
              <div class="pf-field">
                <label>网关转发路径 (path)</label>
                <input v-model="toolForm.path" placeholder="/api/notify/send" />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>绑定最小权限 Scope</label>
                <input v-model="toolForm.scope" placeholder="如 svc-notify:write" />
              </div>
              <div class="pf-field">
                <label>工具用途说明（供大模型理解参数语义）</label>
                <input v-model="toolForm.description" placeholder="发送重要告警通知..." />
              </div>
            </div>

            <div class="pf-field">
              <label>JSON Schema 参数契约 (inputSchemaJson)</label>
              <textarea
                v-model="toolForm.inputSchemaJson"
                rows="2"
                class="font-mono text-[12px]"
              ></textarea>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="toolForm.approvalRequired" type="checkbox" />
                <span>高危操作（强制开启 HITL 人工审批挂起）</span>
              </label>
              <pf-button variant="primary" :loading="busy || undefined" @click="saveCustomTool">
                注册受控工具
              </pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 高危操作人工审批台 (HITL Approvals)                       -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'approvals'" class="flex flex-col gap-4">
        <div class="pf-toolbar gap-2">
          <span class="text-[13px] pf-muted">状态筛选：</span>
          <pf-button
            size="sm"
            :variant="approvalFilter === 'all' ? 'primary' : 'default'"
            @click="approvalFilter = 'all'"
          >
            全部 ({{ approvals.length }})
          </pf-button>
          <pf-button
            size="sm"
            :variant="approvalFilter === 'pending' ? 'primary' : 'default'"
            @click="approvalFilter = 'pending'"
          >
            待审批 ({{ pendingCount }})
          </pf-button>
          <pf-button
            size="sm"
            :variant="approvalFilter === 'approved' ? 'primary' : 'default'"
            @click="approvalFilter = 'approved'"
          >
            已批准
          </pf-button>
          <pf-button
            size="sm"
            :variant="approvalFilter === 'rejected' ? 'primary' : 'default'"
            @click="approvalFilter = 'rejected'"
          >
            已驳回
          </pf-button>
        </div>

        <div v-if="filteredApprovals.length === 0" class="pf-card pf-muted text-center py-8">
          暂无匹配的高危工具审批记录。可在「多智能体协同演练场」点击「对订单 ORD-1001 发起 99 元退款」体验挂起拦截。
        </div>

        <div
          v-for="item in filteredApprovals"
          :key="item.id"
          class="pf-card flex flex-col gap-2"
        >
          <div class="flex items-center justify-between flex-wrap gap-2">
            <div class="flex items-center gap-2">
              <strong class="text-[15px]">审批单 #{{ item.id }}</strong>
              <pf-badge :tone="statusBadgeTone(item.status)">{{ item.status }}</pf-badge>
              <code>{{ item.toolName }}</code>
              <span class="pf-muted text-[12.5px]">
                由智能体 <code>{{ item.agentId }}</code> 代表 <strong>{{ item.requestedBy }}</strong> 发起
              </span>
            </div>
            <span class="pf-muted text-[12px]">
              Run: <code>{{ item.runId }}</code> · {{ formatTime(item.createdAt) }}
            </span>
          </div>

          <div class="text-[12.5px]">
            <div>
              目标接口：<code>{{ item.method }} {{ item.targetPath }}</code>（携带原调用人 OBO 租户令牌）
            </div>
            <div class="mt-1">
              请求参数：<code>{{ item.argumentsJson }}</code>
            </div>
          </div>

          <div v-if="item.status === 'pending' && isAdmin" class="flex items-center gap-2 flex-wrap pt-1">
            <input
              v-model="decisionNotes[item.id]"
              class="px-2 py-1 border rounded text-[13px] flex-1 min-w-[220px]"
              placeholder="可选填写审批意见备注（如：核对工单无误准予原路退款）"
            />
            <pf-button
              size="sm"
              variant="primary"
              :loading="busy || undefined"
              @click="submitDecision(item.id, 'approve')"
            >
              ✅ 批准执行
            </pf-button>
            <pf-button
              size="sm"
              variant="danger"
              :loading="busy || undefined"
              @click="submitDecision(item.id, 'reject')"
            >
              ❌ 驳回拦截
            </pf-button>
          </div>

          <div v-else-if="item.status !== 'pending'" class="text-[12.5px] pt-1 border-t">
            <div>
              审批人：<strong>{{ item.decidedBy || "-" }}</strong> · 备注：{{ item.decisionNote || "-" }} ·
              时间：{{ formatTime(item.decidedAt) }}
            </div>
            <div v-if="item.resultJson" class="mt-1">
              <span class="pf-muted">下游真实执行回包：</span>
              <pre class="font-mono text-[12px] overflow-x-auto m-0 mt-1 p-2 rounded bg-black/5">{{ item.resultJson }}</pre>
            </div>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: 多智能体协同演练场与调用瀑布流 (Mesh Playground & Traces) -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'playground'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">多智能体 A2A 协同演练场</h2>
              <div class="pf-muted text-[12.5px]">
                一键演练总控语义路由、最小权限拦截、预算熔断与高危退款人工审批挂起全链路
              </div>
            </div>
            <div class="flex gap-2 flex-wrap">
              <pf-button size="sm" @click="runPlayground('rag')">
                ① 检索知识库架构文档
              </pf-button>
              <pf-button size="sm" variant="primary" @click="runPlayground('refund')">
                ② 对订单 ORD-1001 发起 99 元退款
              </pf-button>
              <pf-button size="sm" @click="runPlayground('scope_deny')">
                ③ 越权调用拦截演练 (403)
              </pf-button>
              <pf-button size="sm" @click="runPlayground('budget_halt')">
                ④ 预算封顶熔断演练 (402)
              </pf-button>
            </div>
          </div>

          <form class="pf-form" @submit.prevent="runPlayground()">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field md:col-span-2">
                <label>入口智能体 (默认 supervisor 自动 A2A 移交专职专家)</label>
                <select v-model="playForm.agentId">
                  <option v-for="a in agents" :key="a.id" :value="a.id">
                    {{ a.id }} — {{ a.name }} (允许: {{ a.allowedScopes }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>单次最大跳数 (maxHops)</label>
                <input v-model.number="playForm.maxHops" type="number" min="1" max="15" />
              </div>
              <div class="pf-field">
                <label>单次预算上限 (maxCredits)</label>
                <input v-model.number="playForm.maxCredits" type="number" min="1" />
              </div>
            </div>

            <div class="pf-field">
              <label>自然语言业务指令</label>
              <textarea
                v-model="playForm.task"
                rows="2"
                placeholder="输入任意跨服务协同任务..."
              ></textarea>
            </div>

            <div class="pf-toolbar">
              <pf-button variant="primary" :loading="busy || undefined" @click="runPlayground()">
                🚀 提交 A2A 网格任务
              </pf-button>
            </div>
          </form>
        </div>

        <!-- Live Execution Waterfall Trace -->
        <div v-if="activeTraceRun" class="pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between flex-wrap gap-2">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="m-0 text-[15px] font-semibold">实时调用瀑布流 (Waterfall Trace)</h3>
              <pf-badge :tone="statusBadgeTone(activeTraceRun.status)">
                {{ activeTraceRun.status }}
              </pf-badge>
              <span class="pf-muted text-[12px]">
                Run: <code>{{ activeTraceRun.runId }}</code> · 执行智能体:
                <code>{{ activeTraceRun.agentId }}</code>
              </span>
            </div>
            <div class="text-[12.5px] flex items-center gap-3">
              <span>跳数: <strong>{{ activeTraceRun.hopsUsed }}</strong> / {{ activeTraceRun.maxHops }}</span>
              <span>算力消耗: <strong>{{ activeTraceRun.creditsUsed }}</strong> / {{ activeTraceRun.maxCredits }}</span>
              <pf-button
                v-if="activeTraceRun.status === 'awaiting_approval'"
                size="sm"
                variant="primary"
                @click="tab = 'approvals'"
              >
                前往审批单 #{{ activeTraceRun.approvalId }} 放行 →
              </pf-button>
            </div>
          </div>

          <div class="p-3 rounded bg-black/5 text-[13px] break-all">
            <strong>执行摘要：</strong>{{ activeTraceRun.output }}
          </div>

          <div class="flex flex-col gap-2">
            <div
              v-for="(st, idx) in activeTraceRun.steps"
              :key="idx"
              class="p-2.5 border rounded flex items-center justify-between flex-wrap gap-2 text-[12.5px]"
            >
              <div class="flex items-center gap-2 flex-wrap">
                <span class="pf-muted font-mono">#{{ idx + 1 }}</span>
                <pf-badge :tone="statusBadgeTone(st.status)">{{ stepLabel(st.stepType) }}</pf-badge>
                <code>{{ st.actor }}</code>
                <span>{{ st.detail }}</span>
              </div>
              <div class="pf-muted text-[12px]">
                <span v-if="st.credits">+{{ st.credits }} 额度 · </span>
                <span>{{ st.durationMs || 0 }}ms</span>
              </div>
            </div>
          </div>
        </div>

        <!-- Historical Mesh Runs Table -->
        <div class="pf-card overflow-x-auto">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">历史网格运行记录 (mesh_runs)</h3>
          <table class="pf-table w-full">
            <thead>
              <tr>
                <th>Run ID</th>
                <th>执行智能体</th>
                <th>输入任务</th>
                <th>状态</th>
                <th>跳数</th>
                <th>消耗额度</th>
                <th>发起人</th>
                <th>时间</th>
                <th>详情</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in runs" :key="r.runId">
                <td><code>{{ r.runId }}</code></td>
                <td><code>{{ r.agentId }}</code></td>
                <td class="max-w-[280px] truncate" :title="r.taskInput">{{ r.taskInput }}</td>
                <td>
                  <pf-badge :tone="statusBadgeTone(r.status)">{{ r.status }}</pf-badge>
                </td>
                <td>{{ r.hopsUsed }} / {{ r.maxHops }}</td>
                <td>{{ r.creditsUsed }} / {{ r.maxCredits }}</td>
                <td>{{ r.actor }}</td>
                <td class="text-[12px] pf-muted">{{ formatTime(r.createdAt) }}</td>
                <td>
                  <pf-button size="sm" @click="selectHistoryRun(r)">查看瀑布流</pf-button>
                </td>
              </tr>
              <tr v-if="runs.length === 0">
                <td colspan="9" class="text-center pf-muted py-4">暂无运行记录</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </main>
  </div>
</template>
