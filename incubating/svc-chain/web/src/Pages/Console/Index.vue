<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  networks: { type: Array, default: () => [] },
  endpoints: { type: Array, default: () => [] },
  aliases: { type: Array, default: () => [] },
  sandboxAssets: { type: Array, default: () => [] },
  watchers: { type: Array, default: () => [] },
  events: { type: Array, default: () => [] },
});

const tab = ref("pool");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const liveEvents = ref(null);
const eventStatusFilter = ref("");
const eventChainFilter = ref("");

const effectiveEvents = computed(() => {
  const base = liveEvents.value ?? props.events ?? [];
  return base.filter((ev) => {
    if (eventStatusFilter.value && ev.status !== eventStatusFilter.value) return false;
    if (eventChainFilter.value && ev.chain !== eventChainFilter.value) return false;
    return true;
  });
});

const healthyCount = computed(
  () => (props.endpoints ?? []).filter((ep) => ep.enabled && !ep.circuitOpen).length
);
const circuitOpenCount = computed(
  () => (props.endpoints ?? []).filter((ep) => ep.circuitOpen).length
);
const confirmedEventsCount = computed(
  () => (liveEvents.value ?? props.events ?? []).filter((ev) => ev.status === "confirmed").length
);
const reorgedEventsCount = computed(
  () => (liveEvents.value ?? props.events ?? []).filter((ev) => ev.status === "reorged").length
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5000);
}

function reloadConsole(keys = ["endpoints", "aliases", "sandboxAssets", "watchers", "events"]) {
  liveEvents.value = null;
  router.reload({ only: keys });
}

function shortHex(s, head = 8, tail = 6) {
  if (!s) return "-";
  const str = String(s);
  if (str.length <= head + tail + 3) return str;
  return `${str.slice(0, head)}...${str.slice(-tail)}`;
}

async function apiJSON(path, method = "GET", body = null) {
  const opts = {
    method,
    credentials: "same-origin",
    headers: {},
  };
  if (body !== null) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data.error || `HTTP ${res.status}`);
  }
  return data;
}

// ── Tab 1: Multi-Chain RPC Failover Pool ─────────────────────────────

const epForm = reactive({
  chain: "ethereum",
  family: "evm",
  chainId: 1,
  name: "",
  rpcUrl: "",
  priority: 50,
});

function onEpChainChange() {
  const found = (props.networks ?? []).find((n) => n.chain === epForm.chain);
  if (found) {
    epForm.family = found.family;
    epForm.chainId = found.chainId;
  }
}

async function addEndpoint() {
  errorMsg.value = "";
  if (!epForm.rpcUrl.trim()) {
    errorMsg.value = "请输入自定义上游 JSON-RPC 节点地址（https://...）";
    return;
  }
  busy.value = true;
  try {
    await apiJSON("/api/chain/endpoints", "POST", {
      chain: epForm.chain,
      family: epForm.family,
      chainId: Number(epForm.chainId) || 0,
      name: epForm.name.trim(),
      rpcUrl: epForm.rpcUrl.trim(),
      priority: Number(epForm.priority) || 50,
    });
    epForm.name = "";
    epForm.rpcUrl = "";
    flashOk("已新增自定义 RPC 容灾节点");
    reloadConsole(["endpoints"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function resetCircuit(ep) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON(`/api/chain/endpoints/${ep.id}`, "PATCH", { resetCircuit: true });
    flashOk(`节点 ${ep.name} 熔断器与错误计数已重置`);
    reloadConsole(["endpoints"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function deleteEndpoint(ep) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON(`/api/chain/endpoints/${ep.id}`, "DELETE");
    flashOk(`已移除租户节点 ${ep.name}`);
    reloadConsole(["endpoints"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Asset Ownership, Balance & Name Verification Lab ──────────

const ownerForm = reactive({
  chain: "sandbox",
  contract: "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D",
  tokenId: "8888",
  tokenStandard: "erc721",
});
const ownerResult = ref(null);

const balanceForm = reactive({
  chain: "sandbox",
  address: "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045",
  contract: "",
  tokenId: "",
  tokenStandard: "native",
});
const balanceResult = ref(null);

const resolveForm = reactive({
  name: "vitalik.eth",
  chain: "sandbox",
});
const resolveResult = ref(null);

const rpcLabForm = reactive({
  chain: "sandbox",
  method: "eth_blockNumber",
});
const rpcLabResult = ref(null);

async function seedSandboxPreset() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await apiJSON("/api/chain/sandbox/seed", "POST", {});
    flashOk(`沙箱确定性测试资产预置成功（新增/更新 ${res.seeded} 项，测试域名 ${res.alias}）`);
    reloadConsole(["sandboxAssets", "aliases"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runOwnerQuery() {
  busy.value = true;
  errorMsg.value = "";
  ownerResult.value = null;
  try {
    ownerResult.value = await apiJSON("/api/chain/query/owner-of", "POST", {
      chain: ownerForm.chain,
      contract: ownerForm.contract.trim(),
      tokenId: ownerForm.tokenId.trim(),
      tokenStandard: ownerForm.tokenStandard,
    });
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runBalanceQuery() {
  busy.value = true;
  errorMsg.value = "";
  balanceResult.value = null;
  try {
    balanceResult.value = await apiJSON("/api/chain/query/balance", "POST", {
      chain: balanceForm.chain,
      address: balanceForm.address.trim(),
      contract: balanceForm.contract.trim(),
      tokenId: balanceForm.tokenId.trim(),
      tokenStandard: balanceForm.tokenStandard,
    });
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runResolveQuery() {
  busy.value = true;
  errorMsg.value = "";
  resolveResult.value = null;
  try {
    resolveResult.value = await apiJSON("/api/chain/query/resolve", "POST", {
      name: resolveForm.name.trim(),
      chain: resolveForm.chain,
    });
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runReadRPCCall() {
  busy.value = true;
  errorMsg.value = "";
  rpcLabResult.value = null;
  try {
    rpcLabResult.value = await apiJSON("/api/chain/rpc/call", "POST", {
      chain: rpcLabForm.chain,
      method: rpcLabForm.method.trim(),
      params: [],
    });
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Reorg-Safe Contract Event Watchers ────────────────────────

const watcherForm = reactive({
  name: "ERC-20 / NFT Transfer 监听",
  chain: "sandbox",
  contractAddress: "0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D",
  eventSignature: "Transfer(address,address,uint256)",
  confirmationsRequired: 6,
  lastSyncedBlock: 0,
});
const lastSyncReport = ref(null);

async function createWatcher() {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON("/api/chain/watchers", "POST", {
      name: watcherForm.name.trim(),
      chain: watcherForm.chain,
      contractAddress: watcherForm.contractAddress.trim(),
      eventSignature: watcherForm.eventSignature.trim(),
      confirmationsRequired: Number(watcherForm.confirmationsRequired) || 6,
      lastSyncedBlock: Number(watcherForm.lastSyncedBlock) || 0,
    });
    flashOk("已注册 Reorg-Safe 合约事件监听器");
    reloadConsole(["watchers"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function syncWatcher(w) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const rep = await apiJSON(`/api/chain/watchers/${w.id}/sync`, "POST", {});
    lastSyncReport.value = rep;
    const reorgTag = rep.reorgDetected
      ? `⚠️ 检测到分叉重组！已回滚 ${rep.reorgedCount} 条分叉事件，`
      : "";
    flashOk(
      `${reorgTag}同步完成：Head #${rep.headBlock}，安全高度 #${rep.safeTargetBlock}，新确认 ${rep.confirmedCount} 条事件`
    );
    reloadConsole(["watchers", "events", "endpoints"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function removeWatcher(w) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON(`/api/chain/watchers/${w.id}`, "DELETE");
    flashOk(`已删除监听器 ${w.name}`);
    reloadConsole(["watchers"]);
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Confirmed & Reorged Event Stream ──────────────────────────

async function fetchEventsFiltered() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = new URLSearchParams();
    if (eventChainFilter.value) q.set("chain", eventChainFilter.value);
    if (eventStatusFilter.value) q.set("status", eventStatusFilter.value);
    q.set("perPage", "100");
    const res = await apiJSON(`/api/chain/events?${q.toString()}`);
    liveEvents.value = res.data || [];
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div class="min-h-screen bg-slate-50 text-slate-900">
    <pf-topbar title="多链网关与区块索引 · svc-chain">
      <div class="flex items-center gap-2">
        <pf-badge tone="ok">100% 非托管 (Non-Custodial)</pf-badge>
        <pf-badge>租户 #{{ auth.tenantId || 1 }} · {{ auth.username || "user" }}</pf-badge>
        <pf-button size="sm" variant="secondary" :disabled="busy" @click="reloadConsole()">
          刷新数据
        </pf-button>
      </div>
    </pf-topbar>

    <main class="max-w-7xl mx-auto p-4 md:p-6 space-y-5">
      <pf-alert v-if="notice" tone="ok">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- Summary KPI Strip -->
      <section class="grid grid-cols-2 md:grid-cols-4 gap-3">
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">内置多链网络</div>
          <div class="text-2xl font-bold mt-1">{{ networks.length }}</div>
          <div class="text-xs text-slate-500 mt-1">EVM 6 链 + Solana + Sandbox</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">健康 / 熔断 RPC 节点</div>
          <div class="text-2xl font-bold mt-1">
            <span class="text-emerald-600">{{ healthyCount }}</span>
            <span class="text-slate-400 text-base"> / </span>
            <span :class="circuitOpenCount > 0 ? 'text-rose-600' : 'text-slate-500'">
              {{ circuitOpenCount }}
            </span>
          </div>
          <div class="text-xs text-slate-500 mt-1">按 Priority + EWMA 延迟自动选路</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">活跃合约监听器</div>
          <div class="text-2xl font-bold mt-1">{{ watchers.length }}</div>
          <div class="text-xs text-slate-500 mt-1">Checkpoint 防区块重组</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">已确认 / 分叉回滚事件</div>
          <div class="text-2xl font-bold mt-1">
            <span class="text-emerald-600">{{ confirmedEventsCount }}</span>
            <span class="text-slate-400 text-base"> / </span>
            <span class="text-amber-600">{{ reorgedEventsCount }}</span>
          </div>
          <div class="text-xs text-slate-500 mt-1">联动 svc-realtime 实时推送</div>
        </div>
      </section>

      <!-- 4-Tab Navigation -->
      <div class="flex flex-wrap gap-2 border-b border-slate-200 pb-3">
        <pf-button
          :variant="tab === 'pool' ? 'primary' : 'secondary'"
          @click="tab = 'pool'"
        >
          1. 多链网络与 RPC 容灾节点池
        </pf-button>
        <pf-button
          :variant="tab === 'lab' ? 'primary' : 'secondary'"
          @click="tab = 'lab'"
        >
          2. 链上资产持有权与域名核验实验室
        </pf-button>
        <pf-button
          :variant="tab === 'watchers' ? 'primary' : 'secondary'"
          @click="tab = 'watchers'"
        >
          3. Reorg-Safe 合约事件监听器
        </pf-button>
        <pf-button
          :variant="tab === 'events' ? 'primary' : 'secondary'"
          @click="tab = 'events'"
        >
          4. 已确认事件流与分叉回滚日志
        </pf-button>
      </div>

      <!-- TAB 1: Multi-Chain RPC Pool -->
      <section v-if="tab === 'pool'" class="space-y-5">
        <div class="pf-card p-5">
          <h2 class="text-base font-semibold mb-3">新增租户专属 RPC 容灾节点</h2>
          <div class="pf-form grid grid-cols-1 md:grid-cols-6 gap-3 items-end">
            <div>
              <label class="block text-xs font-medium text-slate-600 mb-1">目标链</label>
              <select
                v-model="epForm.chain"
                class="w-full border rounded px-2.5 py-1.5 text-sm"
                @change="onEpChainChange"
              >
                <option v-for="n in networks" :key="n.chain" :value="n.chain">
                  {{ n.chain }} ({{ n.chainId || n.family }})
                </option>
              </select>
            </div>
            <div>
              <label class="block text-xs font-medium text-slate-600 mb-1">虚拟机族</label>
              <select v-model="epForm.family" class="w-full border rounded px-2.5 py-1.5 text-sm">
                <option value="evm">EVM</option>
                <option value="solana">Solana</option>
              </select>
            </div>
            <div>
              <label class="block text-xs font-medium text-slate-600 mb-1">节点别名</label>
              <input
                v-model="epForm.name"
                type="text"
                placeholder="如 Alchemy Primary"
                class="w-full border rounded px-2.5 py-1.5 text-sm"
              />
            </div>
            <div class="md:col-span-2">
              <label class="block text-xs font-medium text-slate-600 mb-1">JSON-RPC URL (自动防 SSRF)</label>
              <input
                v-model="epForm.rpcUrl"
                type="text"
                placeholder="https://eth-mainnet.g.alchemy.com/v2/..."
                class="w-full border rounded px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div class="flex gap-2 items-end">
              <div class="w-20">
                <label class="block text-xs font-medium text-slate-600 mb-1">优先级</label>
                <input
                  v-model.number="epForm.priority"
                  type="number"
                  min="1"
                  class="w-full border rounded px-2 py-1.5 text-sm"
                />
              </div>
              <pf-button variant="primary" :disabled="busy" @click="addEndpoint">添加</pf-button>
            </div>
          </div>
        </div>

        <div class="pf-card p-5 overflow-x-auto">
          <h2 class="text-base font-semibold mb-3">RPC 节点健康度与熔断实时视图</h2>
          <table class="pf-table w-full text-sm">
            <thead>
              <tr class="text-left border-b">
                <th class="py-2">网络 / ChainID</th>
                <th class="py-2">节点名称</th>
                <th class="py-2">RPC 地址</th>
                <th class="py-2">优先级</th>
                <th class="py-2">EWMA 延迟</th>
                <th class="py-2">连续失败</th>
                <th class="py-2">状态</th>
                <th class="py-2">最新块高</th>
                <th class="py-2">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ep in endpoints" :key="ep.id" class="border-b last:border-0">
                <td class="py-2 font-medium">
                  {{ ep.chain }}
                  <span class="text-xs text-slate-400">({{ ep.chainId || ep.family }})</span>
                </td>
                <td class="py-2">
                  {{ ep.name }}
                  <pf-badge v-if="ep.tenantId === 0" class="ml-1">平台默认</pf-badge>
                </td>
                <td class="py-2 font-mono text-xs text-slate-600">{{ shortHex(ep.rpcUrl, 28, 12) }}</td>
                <td class="py-2">{{ ep.priority }}</td>
                <td class="py-2 font-mono">{{ ep.ewmaMs ? ep.ewmaMs.toFixed(1) + " ms" : "-" }}</td>
                <td class="py-2">{{ ep.failCount }}</td>
                <td class="py-2">
                  <pf-badge v-if="ep.circuitOpen" tone="danger">熔断保护中 (30s)</pf-badge>
                  <pf-badge v-else-if="!ep.enabled" tone="warn">已停用</pf-badge>
                  <pf-badge v-else tone="ok">健康在线</pf-badge>
                </td>
                <td class="py-2 font-mono">{{ ep.lastHeadBlock || "-" }}</td>
                <td class="py-2 space-x-1">
                  <pf-button
                    v-if="ep.failCount > 0 || ep.circuitOpen"
                    size="sm"
                    variant="secondary"
                    :disabled="busy"
                    @click="resetCircuit(ep)"
                  >
                    恢复熔断
                  </pf-button>
                  <pf-button
                    v-if="ep.tenantId > 0"
                    size="sm"
                    variant="danger"
                    :disabled="busy"
                    @click="deleteEndpoint(ep)"
                  >
                    删除
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- TAB 2: Asset Ownership & Name Verification Lab -->
      <section v-if="tab === 'lab'" class="space-y-5">
        <div class="pf-card p-4 flex flex-wrap items-center justify-between gap-3">
          <div>
            <div class="font-semibold text-sm">零配置离线沙箱链 (sandbox · ChainID 31337)</div>
            <div class="text-xs text-slate-500">
              无需外部公网节点即可全流程验证 ERC-721 ownerOf、原生币/ERC-20/1155 balanceOf、域名解析与 15 秒读缓存。
            </div>
          </div>
          <pf-button variant="primary" :disabled="busy" @click="seedSandboxPreset">
            一键预置沙箱资产 (sandbox/seed)
          </pf-button>
        </div>

        <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
          <!-- NFT OwnerOf Card -->
          <div class="pf-card p-5 space-y-3">
            <h3 class="font-semibold text-sm">NFT 持有权核验 (ownerOf · 0x6352211e)</h3>
            <div class="pf-form grid grid-cols-2 gap-2">
              <div>
                <label class="block text-xs text-slate-500 mb-1">网络</label>
                <select v-model="ownerForm.chain" class="w-full border rounded px-2 py-1.5 text-sm">
                  <option v-for="n in networks" :key="n.chain" :value="n.chain">{{ n.chain }}</option>
                </select>
              </div>
              <div>
                <label class="block text-xs text-slate-500 mb-1">Token ID</label>
                <input
                  v-model="ownerForm.tokenId"
                  type="text"
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
              <div class="col-span-2">
                <label class="block text-xs text-slate-500 mb-1">合约地址 / SPL Mint</label>
                <input
                  v-model="ownerForm.contract"
                  type="text"
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
            </div>
            <pf-button variant="primary" :disabled="busy" @click="runOwnerQuery">
              查询当前持有者
            </pf-button>
            <pre
              v-if="ownerResult"
              class="bg-slate-900 text-emerald-300 p-3 rounded text-xs overflow-x-auto"
            >{{ JSON.stringify(ownerResult, null, 2) }}</pre>
          </div>

          <!-- BalanceOf Card -->
          <div class="pf-card p-5 space-y-3">
            <h3 class="font-semibold text-sm">原生币 / ERC-20 / ERC-1155 余额核验 (balanceOf)</h3>
            <div class="pf-form grid grid-cols-2 gap-2">
              <div>
                <label class="block text-xs text-slate-500 mb-1">网络</label>
                <select v-model="balanceForm.chain" class="w-full border rounded px-2 py-1.5 text-sm">
                  <option v-for="n in networks" :key="n.chain" :value="n.chain">{{ n.chain }}</option>
                </select>
              </div>
              <div>
                <label class="block text-xs text-slate-500 mb-1">资产标准</label>
                <select v-model="balanceForm.tokenStandard" class="w-full border rounded px-2 py-1.5 text-sm">
                  <option value="native">原生币 (ETH/SOL/BNB)</option>
                  <option value="erc20">ERC-20</option>
                  <option value="erc721">ERC-721</option>
                  <option value="erc1155">ERC-1155</option>
                  <option value="spl">Solana SPL</option>
                </select>
              </div>
              <div class="col-span-2">
                <label class="block text-xs text-slate-500 mb-1">钱包地址</label>
                <input
                  v-model="balanceForm.address"
                  type="text"
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
              <div>
                <label class="block text-xs text-slate-500 mb-1">合约地址 (原生币留空)</label>
                <input
                  v-model="balanceForm.contract"
                  type="text"
                  placeholder="可选 0x..."
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
              <div>
                <label class="block text-xs text-slate-500 mb-1">Token ID (ERC-1155)</label>
                <input
                  v-model="balanceForm.tokenId"
                  type="text"
                  placeholder="可选"
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
            </div>
            <pf-button variant="primary" :disabled="busy" @click="runBalanceQuery">
              查询链上余额
            </pf-button>
            <pre
              v-if="balanceResult"
              class="bg-slate-900 text-emerald-300 p-3 rounded text-xs overflow-x-auto"
            >{{ JSON.stringify(balanceResult, null, 2) }}</pre>
          </div>

          <!-- ENS / Name Resolve Card -->
          <div class="pf-card p-5 space-y-3">
            <h3 class="font-semibold text-sm">ENS (.eth) / .sol / 域名目录解析</h3>
            <div class="pf-form grid grid-cols-3 gap-2">
              <div>
                <label class="block text-xs text-slate-500 mb-1">网络</label>
                <select v-model="resolveForm.chain" class="w-full border rounded px-2 py-1.5 text-sm">
                  <option v-for="n in networks" :key="n.chain" :value="n.chain">{{ n.chain }}</option>
                </select>
              </div>
              <div class="col-span-2">
                <label class="block text-xs text-slate-500 mb-1">域名或钱包地址</label>
                <input
                  v-model="resolveForm.name"
                  type="text"
                  placeholder="vitalik.eth / alice.sol / 0x..."
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
            </div>
            <pf-button variant="primary" :disabled="busy" @click="runResolveQuery">
              解析地址
            </pf-button>
            <pre
              v-if="resolveResult"
              class="bg-slate-900 text-emerald-300 p-3 rounded text-xs overflow-x-auto"
            >{{ JSON.stringify(resolveResult, null, 2) }}</pre>
          </div>

          <!-- Non-Custodial RPC Guardrail Tester -->
          <div class="pf-card p-5 space-y-3">
            <h3 class="font-semibold text-sm">非托管只读 RPC 护栏验证 (/api/chain/rpc/call)</h3>
            <div class="pf-form grid grid-cols-3 gap-2">
              <div>
                <label class="block text-xs text-slate-500 mb-1">网络</label>
                <select v-model="rpcLabForm.chain" class="w-full border rounded px-2 py-1.5 text-sm">
                  <option v-for="n in networks" :key="n.chain" :value="n.chain">{{ n.chain }}</option>
                </select>
              </div>
              <div class="col-span-2">
                <label class="block text-xs text-slate-500 mb-1">JSON-RPC Method (尝试 personal_sign 将触发 403)</label>
                <input
                  v-model="rpcLabForm.method"
                  type="text"
                  class="w-full border rounded px-2 py-1.5 text-sm font-mono"
                />
              </div>
            </div>
            <div class="flex gap-2">
              <pf-button variant="primary" :disabled="busy" @click="runReadRPCCall">
                执行 RPC 调用
              </pf-button>
              <pf-button
                variant="secondary"
                :disabled="busy"
                @click="rpcLabForm.method = 'personal_sign'; runReadRPCCall()"
              >
                测试拦截 personal_sign (403)
              </pf-button>
            </div>
            <pre
              v-if="rpcLabResult"
              class="bg-slate-900 text-emerald-300 p-3 rounded text-xs overflow-x-auto"
            >{{ JSON.stringify(rpcLabResult, null, 2) }}</pre>
          </div>
        </div>
      </section>

      <!-- TAB 3: Reorg-Safe Watchers -->
      <section v-if="tab === 'watchers'" class="space-y-5">
        <div class="pf-card p-5 space-y-3">
          <h2 class="text-base font-semibold">新建 Reorg-Safe 合约事件监听器</h2>
          <div class="pf-form grid grid-cols-1 md:grid-cols-6 gap-3 items-end">
            <div>
              <label class="block text-xs text-slate-600 mb-1">规则名称</label>
              <input
                v-model="watcherForm.name"
                type="text"
                class="w-full border rounded px-2.5 py-1.5 text-sm"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">目标链</label>
              <select v-model="watcherForm.chain" class="w-full border rounded px-2.5 py-1.5 text-sm">
                <option v-for="n in networks.filter((x) => x.family === 'evm')" :key="n.chain" :value="n.chain">
                  {{ n.chain }}
                </option>
              </select>
            </div>
            <div class="md:col-span-2">
              <label class="block text-xs text-slate-600 mb-1">EVM 合约地址</label>
              <input
                v-model="watcherForm.contractAddress"
                type="text"
                class="w-full border rounded px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">ABI 事件签名</label>
              <input
                v-model="watcherForm.eventSignature"
                type="text"
                class="w-full border rounded px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div class="flex gap-2 items-end">
              <div class="w-24">
                <label class="block text-xs text-slate-600 mb-1">安全确认块数</label>
                <input
                  v-model.number="watcherForm.confirmationsRequired"
                  type="number"
                  min="0"
                  class="w-full border rounded px-2 py-1.5 text-sm"
                />
              </div>
              <pf-button variant="primary" :disabled="busy" @click="createWatcher">注册监听</pf-button>
            </div>
          </div>
        </div>

        <div v-if="lastSyncReport" class="pf-card p-4 bg-slate-900 text-slate-100 text-xs font-mono">
          最近同步结果：{{ JSON.stringify(lastSyncReport) }}
        </div>

        <div class="pf-card p-5 overflow-x-auto">
          <h2 class="text-base font-semibold mb-3">当前租户监听规则列表</h2>
          <table class="pf-table w-full text-sm">
            <thead>
              <tr class="text-left border-b">
                <th class="py-2">ID / 名称</th>
                <th class="py-2">链</th>
                <th class="py-2">合约地址</th>
                <th class="py-2">事件签名 / Topic0</th>
                <th class="py-2">确认深度</th>
                <th class="py-2">已同步安全块高</th>
                <th class="py-2">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!watchers.length">
                <td colspan="7" class="py-6 text-center text-slate-400">暂无监听规则，请在上方创建</td>
              </tr>
              <tr v-for="w in watchers" :key="w.id" class="border-b last:border-0">
                <td class="py-2 font-medium">#{{ w.id }} {{ w.name }}</td>
                <td class="py-2">{{ w.chain }}</td>
                <td class="py-2 font-mono text-xs">{{ shortHex(w.contractAddress, 10, 8) }}</td>
                <td class="py-2">
                  <div class="font-mono text-xs">{{ w.eventSignature }}</div>
                  <div class="font-mono text-[11px] text-slate-400">{{ shortHex(w.topic0, 14, 10) }}</div>
                </td>
                <td class="py-2">{{ w.confirmationsRequired }} blocks</td>
                <td class="py-2 font-mono">#{{ w.lastSyncedBlock }}</td>
                <td class="py-2 space-x-1">
                  <pf-button size="sm" variant="primary" :disabled="busy" @click="syncWatcher(w)">
                    立即同步
                  </pf-button>
                  <pf-button size="sm" variant="danger" :disabled="busy" @click="removeWatcher(w)">
                    删除
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- TAB 4: Confirmed & Reorged Events -->
      <section v-if="tab === 'events'" class="space-y-4">
        <div class="pf-card p-4 flex flex-wrap items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-3">
            <select v-model="eventChainFilter" class="border rounded px-2.5 py-1.5 text-sm">
              <option value="">全部网络</option>
              <option v-for="n in networks" :key="n.chain" :value="n.chain">{{ n.chain }}</option>
            </select>
            <select v-model="eventStatusFilter" class="border rounded px-2.5 py-1.5 text-sm">
              <option value="">全部状态 (confirmed + reorged)</option>
              <option value="confirmed">仅 confirmed (已安全确认)</option>
              <option value="reorged">仅 reorged (分叉已回滚)</option>
            </select>
            <pf-button size="sm" variant="secondary" :disabled="busy" @click="fetchEventsFiltered">
              按条件检索
            </pf-button>
          </div>
          <div class="text-xs text-slate-500">共展示 {{ effectiveEvents.length }} 条事件记录</div>
        </div>

        <div class="pf-card p-5 overflow-x-auto">
          <table class="pf-table w-full text-sm">
            <thead>
              <tr class="text-left border-b">
                <th class="py-2">状态</th>
                <th class="py-2">链 / 区块高度</th>
                <th class="py-2">区块哈希</th>
                <th class="py-2">交易哈希 / LogIdx</th>
                <th class="py-2">合约地址</th>
                <th class="py-2">ABI 解码参数 (decoded)</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveEvents.length">
                <td colspan="6" class="py-6 text-center text-slate-400">暂无已索引的链上事件</td>
              </tr>
              <tr v-for="ev in effectiveEvents" :key="ev.id" class="border-b last:border-0">
                <td class="py-2">
                  <pf-badge v-if="ev.status === 'confirmed'" tone="ok">confirmed</pf-badge>
                  <pf-badge v-else tone="danger">reorged (分叉作废)</pf-badge>
                </td>
                <td class="py-2 font-mono">{{ ev.chain }} #{{ ev.blockNumber }}</td>
                <td class="py-2 font-mono text-xs text-slate-500">{{ shortHex(ev.blockHash, 10, 8) }}</td>
                <td class="py-2 font-mono text-xs">
                  {{ shortHex(ev.txHash, 10, 8) }} : {{ ev.logIndex }}
                </td>
                <td class="py-2 font-mono text-xs">{{ shortHex(ev.contractAddress, 10, 8) }}</td>
                <td class="py-2 font-mono text-xs text-slate-700">
                  {{ JSON.stringify(ev.decoded || {}) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>
    </main>
  </div>
</template>
