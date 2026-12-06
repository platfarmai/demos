<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  pools: { type: Array, default: () => [] },
  config: { type: Object, default: () => ({}) },
  orders: { type: Array, default: () => [] },
  fills: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const activeTab = ref("swap");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const connectedWallet = ref("");

// ── Reactive Data Overrides & Reload ────────────────────────────────
const livePools = ref(null);
const liveOrders = ref(null);
const liveFills = ref(null);
const liveConfig = ref(null);

const effectivePools = computed(() => livePools.value || props.pools || []);
const effectiveOrders = computed(() => liveOrders.value || props.orders || []);
const effectiveFills = computed(() => liveFills.value || props.fills || []);
const effectiveConfig = computed(() => liveConfig.value || props.config || {});

const openOrderCount = computed(
  () => effectiveOrders.value.filter((o) => o.status === "open").length
);
const awaitingFillCount = computed(
  () => effectiveFills.value.filter((f) => f.status === "awaiting_wallet_sig").length
);
const settledFillCount = computed(
  () => effectiveFills.value.filter((f) => f.status === "settled").length
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5500);
}

function reloadAll() {
  livePools.value = null;
  liveOrders.value = null;
  liveFills.value = null;
  liveConfig.value = null;
  router.reload({ only: ["pools", "config", "orders", "fills"] });
}

function shortAddr(v) {
  if (!v) return "-";
  const s = String(v);
  if (s.length <= 14) return s;
  return `${s.slice(0, 6)}...${s.slice(-4)}`;
}

function formatUnix(ts) {
  if (!ts) return "-";
  const d = new Date(Number(ts) * 1000);
  if (Number.isNaN(d.getTime())) return String(ts);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function formatISO(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function statusTone(st) {
  switch (st) {
    case "open":
    case "settled":
      return "ok";
    case "reserved":
    case "awaiting_wallet_sig":
      return "warn";
    case "cancelled":
    case "expired":
      return "danger";
    default:
      return "default";
  }
}

async function connectEVMWallet() {
  errorMsg.value = "";
  if (typeof window === "undefined" || !window.ethereum) {
    errorMsg.value = "未检测到浏览器 EVM 钱包插件（MetaMask / Rabby / OKX Wallet），仍可生成未签名交易载荷或粘贴离线签名。";
    return "";
  }
  try {
    const accounts = await window.ethereum.request({ method: "eth_requestAccounts" });
    if (accounts && accounts[0]) {
      connectedWallet.value = accounts[0];
      if (!swapForm.recipient) swapForm.recipient = accounts[0];
      if (!orderForm.maker) orderForm.maker = accounts[0];
      if (!matchTakerAddr.value) matchTakerAddr.value = accounts[0];
      flashOk(`已连接非托管钱包 ${shortAddr(accounts[0])}（私钥始终保存在您的钱包内）`);
      return accounts[0];
    }
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  }
  return "";
}

// ── Tab 1: Multi-Chain Swap Aggregator ──────────────────────────────
const swapForm = reactive({
  chain: "ethereum",
  tokenIn: "WBTC",
  tokenOut: "ETH",
  amountIn: "100000000", // 1 WBTC (1e8)
  slippageBps: 50,
  recipient: "",
  forceHighImpact: false,
});

const quoteResult = ref(null);
const builtSwapTx = ref(null);

function applySwapPreset(chain, tIn, tOut, amt) {
  swapForm.chain = chain;
  swapForm.tokenIn = tIn;
  swapForm.tokenOut = tOut;
  swapForm.amountIn = amt;
  quoteResult.value = null;
  builtSwapTx.value = null;
}

async function requestSwapQuote() {
  busy.value = true;
  errorMsg.value = "";
  builtSwapTx.value = null;
  try {
    const res = await fetch("/api/dex/swap/quote", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        chain: swapForm.chain,
        tokenIn: swapForm.tokenIn,
        tokenOut: swapForm.tokenOut,
        amountIn: String(swapForm.amountIn).trim(),
        slippageBps: Number(swapForm.slippageBps),
        forceHighImpact: Boolean(swapForm.forceHighImpact),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    quoteResult.value = data;
    flashOk(
      `最优路径寻优完成：${(data.symbols || []).join(" → ")} (${data.routeType === "multi_hop" ? "两跳聚合" : "单跳直连"})`
    );
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function buildUnsignedSwapTx() {
  busy.value = true;
  errorMsg.value = "";
  try {
    let recipient = swapForm.recipient.trim();
    if (!recipient && connectedWallet.value) recipient = connectedWallet.value;
    const res = await fetch("/api/dex/swap/build-tx", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        chain: swapForm.chain,
        tokenIn: swapForm.tokenIn,
        tokenOut: swapForm.tokenOut,
        amountIn: String(swapForm.amountIn).trim(),
        slippageBps: Number(swapForm.slippageBps),
        recipient,
        forceHighImpact: Boolean(swapForm.forceHighImpact),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    builtSwapTx.value = data;
    quoteResult.value = data;
    flashOk("已生成白名单路由未签名 Calldata，可交由非托管钱包签名上链");
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function sendUnsignedTxViaWallet(txObj) {
  errorMsg.value = "";
  if (!txObj?.to || !txObj?.data) return;
  let sender = connectedWallet.value;
  if (!sender) {
    sender = await connectEVMWallet();
  }
  if (!sender || !window.ethereum) return;
  try {
    const txHash = await window.ethereum.request({
      method: "eth_sendTransaction",
      params: [
        {
          from: sender,
          to: txObj.to,
          value: "0x0",
          data: txObj.data,
        },
      ],
    });
    flashOk(`钱包已广播链上交易：${txHash}`);
    return txHash;
  } catch (e) {
    errorMsg.value = e?.message || String(e);
    return "";
  }
}

// ── Tab 2: EIP-712 Gasless Off-Chain Orderbook ──────────────────────
const orderFilterKind = ref("");
const orderFilterStatus = ref("");

const filteredOrders = computed(() =>
  effectiveOrders.value.filter((o) => {
    if (orderFilterKind.value && o.assetKind !== orderFilterKind.value) return false;
    if (orderFilterStatus.value && o.status !== orderFilterStatus.value) return false;
    return true;
  })
);

const orderForm = reactive({
  chain: "ethereum",
  assetKind: "erc20",
  maker: "",
  taker: "0x0000000000000000000000000000000000000000",
  sellToken: "ETH",
  sellTokenId: "0",
  sellAmount: "1000000000000000000", // 1 ETH
  buyToken: "USDC",
  buyAmount: "3250000000", // 3,250 USDC
  expirySeconds: 3600,
  signature: "",
  verifyOnchain: false,
});

const typedDataPreview = ref(null);

async function previewOrderTypedData() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const expiry = Math.floor(Date.now() / 1000) + Number(orderForm.expirySeconds || 3600);
    const res = await fetch("/api/dex/orders/typed-data", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        chain: orderForm.chain,
        maker: orderForm.maker.trim(),
        taker: orderForm.taker.trim(),
        assetKind: orderForm.assetKind,
        sellToken: orderForm.sellToken.trim(),
        sellTokenId: String(orderForm.sellTokenId || "0").trim(),
        sellAmount: String(orderForm.sellAmount).trim(),
        buyToken: orderForm.buyToken.trim(),
        buyAmount: String(orderForm.buyAmount).trim(),
        expiry,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    typedDataPreview.value = data;
    flashOk(`已生成 EIP-712 结构化摘要 ${shortAddr(data.digestHex)}`);
    return data;
  } catch (e) {
    errorMsg.value = e?.message || String(e);
    return null;
  } finally {
    busy.value = false;
  }
}

async function signTypedDataWithWalletAndSubmit() {
  errorMsg.value = "";
  let maker = orderForm.maker.trim();
  if (!maker) {
    maker = await connectEVMWallet();
    orderForm.maker = maker;
  }
  if (!maker) {
    errorMsg.value = "请先连接钱包或填写 Maker 地址";
    return;
  }
  const bundle = typedDataPreview.value || (await previewOrderTypedData());
  if (!bundle) return;

  let sig = orderForm.signature.trim();
  if (!sig) {
    if (!window.ethereum) {
      errorMsg.value = "未检测到 window.ethereum，请连接钱包或在下方粘贴离线 EIP-712 签名";
      return;
    }
    try {
      sig = await window.ethereum.request({
        method: "eth_signTypedData_v4",
        params: [bundle.order.maker, JSON.stringify(bundle.typedData)],
      });
      orderForm.signature = sig;
    } catch (e) {
      errorMsg.value = e?.message || String(e);
      return;
    }
  }
  await submitSignedOrder(bundle.order, sig);
}

async function submitSignedOrder(canonOrder, sigHex) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const payload = {
      ...(canonOrder || {}),
      signature: sigHex || orderForm.signature.trim(),
      verify_onchain: Boolean(orderForm.verifyOnchain),
    };
    const res = await fetch("/api/dex/orders", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    orderForm.signature = "";
    typedDataPreview.value = null;
    flashOk(`免 Gas 签名挂单已验签上簿 (#${data.order?.id})`);
    await refreshOrdersAndFills();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function cancelOrder(ord) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/dex/orders/${ord.id}/cancel`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({}),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    flashOk(`挂单 #${ord.id} 已撤销`);
    await refreshOrdersAndFills();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Atomic Order Match & Settlement Tracking ─────────────────
const matchTakerAddr = ref("");
const activeMatchPayload = ref(null);
const confirmTxMap = reactive({});

async function refreshOrdersAndFills() {
  try {
    const [oRes, fRes] = await Promise.all([
      fetch("/api/dex/orders", { credentials: "same-origin" }),
      fetch("/api/dex/fills", { credentials: "same-origin" }),
    ]);
    if (oRes.ok) {
      const oData = await oRes.json();
      liveOrders.value = oData.orders || [];
    }
    if (fRes.ok) {
      const fData = await fRes.json();
      liveFills.value = fData.fills || [];
    }
  } catch {
    // ignore background error
  }
}

async function prepareOrderMatch(ord) {
  errorMsg.value = "";
  let taker = matchTakerAddr.value.trim() || connectedWallet.value;
  if (!taker) {
    taker = window.prompt("请输入吃单方非托管钱包地址 (0x... 或 Solana Base58)：", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8") || "";
    if (!taker.trim()) return;
    matchTakerAddr.value = taker.trim();
  }
  busy.value = true;
  try {
    const res = await fetch(`/api/dex/orders/${ord.id}/match`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ taker: taker.trim() }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    activeMatchPayload.value = data;
    activeTab.value = "fills";
    flashOk(`已原子锁定挂单 #${ord.id}（10 分钟预留），请使用钱包签名广播 fulfillOrder`);
    await refreshOrdersAndFills();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function broadcastAndConfirmFill(fill) {
  const txHash = await sendUnsignedTxViaWallet({
    to: fill.settlementTo,
    data: fill.unsignedCalldata,
  });
  if (txHash) {
    confirmTxMap[fill.id] = txHash;
    await confirmFillTxHash(fill);
  }
}

async function confirmFillTxHash(fill) {
  const txHash = (confirmTxMap[fill.id] || "").trim();
  if (!txHash) {
    errorMsg.value = "请填写钱包广播后的链上交易哈希 (txHash)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/dex/fills/${fill.id}/confirm`, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ txHash }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    flashOk(`交割单 ${fill.fillUid} 已确认链上结算完成！`);
    await refreshOrdersAndFills();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Liquidity Pools, Allowlist & Fee Governance ──────────────
const cfgForm = reactive({
  partnerFeeBps: props.config?.partnerFeeBps ?? 15,
  feeRecipient: props.config?.feeRecipient || "0x000000000000000000000000000000000000dEaD",
  settlementContract: props.config?.settlementContract || "0xDef1C0ded9bec7F1a1670819833240f027b25EfF",
  maxSlippageBps: props.config?.maxSlippageBps ?? 500,
  maxPriceImpactBps: props.config?.maxPriceImpactBps ?? 1000,
});

const newPoolForm = reactive({
  chain: "ethereum",
  chainId: 1,
  dexName: "UniswapV3",
  routerAddress: "0xE592427A0AEce92De3Edee1F18E0157C05861564",
  poolAddress: "",
  tokenA: "",
  symbolA: "",
  decimalsA: 18,
  reserveA: "",
  tokenB: "",
  symbolB: "",
  decimalsB: 6,
  reserveB: "",
  feeBps: 30,
  allowlisted: true,
});

async function refreshPoolsAndConfig() {
  try {
    const res = await fetch("/api/dex/pools", { credentials: "same-origin" });
    if (res.ok) {
      const data = await res.json();
      livePools.value = data.pools || [];
      if (data.config) liveConfig.value = data.config;
    }
  } catch {
    // ignore
  }
}

async function togglePoolAllowlist(pool) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/dex/pools/${pool.id}`, {
      method: "PATCH",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ allowlisted: !pool.allowlisted }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    flashOk(`池 ${pool.dexName} (${pool.symbolA}/${pool.symbolB}) 白名单状态已切换为 ${data.pool?.allowlisted ? "启用" : "禁用"}`);
    await refreshPoolsAndConfig();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function saveGovernanceConfig() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/dex/config", {
      method: "PUT",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        partnerFeeBps: Number(cfgForm.partnerFeeBps),
        feeRecipient: cfgForm.feeRecipient.trim(),
        settlementContract: cfgForm.settlementContract.trim(),
        maxSlippageBps: Number(cfgForm.maxSlippageBps),
        maxPriceImpactBps: Number(cfgForm.maxPriceImpactBps),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    liveConfig.value = data.config;
    flashOk("分润费率、结算合约与风控阈值已保存并写入审计日志");
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function createLiquidityPool() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/dex/pools", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        ...newPoolForm,
        chainId: Number(newPoolForm.chainId),
        decimalsA: Number(newPoolForm.decimalsA),
        decimalsB: Number(newPoolForm.decimalsB),
        feeBps: Number(newPoolForm.feeBps),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
    flashOk(`新增流动性池 ${data.pool?.symbolA}/${data.pool?.symbolB} 成功`);
    newPoolForm.poolAddress = "";
    await refreshPoolsAndConfig();
  } catch (e) {
    errorMsg.value = e?.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div class="min-h-screen">
    <pf-topbar
      title="非托管 DEX 与 EIP-712 链下订单簿 · svc-dex"
      subtitle="100% 非托管安全边界 · 零私钥触碰 · 多跳 AMM 最优路由 · EIP-712 / Ed25519 免 Gas 签名撮合"
    >
      <div class="flex items-center gap-2">
        <pf-badge tone="ok">100% 非托管 (Non-Custodial)</pf-badge>
        <pf-button variant="ghost" @click="connectEVMWallet">
          {{ connectedWallet ? `钱包 ${shortAddr(connectedWallet)}` : "连接浏览器钱包" }}
        </pf-button>
        <pf-button variant="ghost" @click="reloadAll">刷新盘口</pf-button>
      </div>
    </pf-topbar>

    <main class="max-w-7xl mx-auto p-4 md:p-6 space-y-5">
      <pf-alert v-if="notice" tone="ok">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- KPI Summary Strip -->
      <section class="grid grid-cols-2 md:grid-cols-4 gap-3">
        <div class="pf-card p-4">
          <div class="text-xs opacity-70">白名单流动性池</div>
          <div class="text-2xl font-semibold mt-1">
            {{ effectivePools.filter((p) => p.allowlisted).length }} / {{ effectivePools.length }}
          </div>
          <div class="text-xs opacity-60 mt-1">Ethereum · Base · Solana</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs opacity-70">挂单盘口深度 (Open)</div>
          <div class="text-2xl font-semibold mt-1">{{ openOrderCount }}</div>
          <div class="text-xs opacity-60 mt-1">EIP-712 / Solana 链下验签</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs opacity-70">待钱包签名交割 / 已结算</div>
          <div class="text-2xl font-semibold mt-1">{{ awaitingFillCount }} / {{ settledFillCount }}</div>
          <div class="text-xs opacity-60 mt-1">10 分钟原子防抢单预留</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs opacity-70">分润费率 / 滑点硬上限</div>
          <div class="text-2xl font-semibold mt-1">
            {{ ((effectiveConfig.partnerFeeBps ?? 15) / 100).toFixed(2) }}% /
            {{ ((effectiveConfig.maxSlippageBps ?? 500) / 100).toFixed(2) }}%
          </div>
          <div class="text-xs opacity-60 mt-1">冲击熔断 {{ ((effectiveConfig.maxPriceImpactBps ?? 1000) / 100).toFixed(1) }}%</div>
        </div>
      </section>

      <!-- 4-Tab Navigation -->
      <nav class="flex flex-wrap gap-2 border-b pb-3">
        <pf-button
          :variant="activeTab === 'swap' ? 'primary' : 'ghost'"
          @click="activeTab = 'swap'"
        >
          1. 多链聚合闪兑
        </pf-button>
        <pf-button
          :variant="activeTab === 'orderbook' ? 'primary' : 'ghost'"
          @click="activeTab = 'orderbook'"
        >
          2. EIP-712 免 Gas 链下订单簿 ({{ openOrderCount }})
        </pf-button>
        <pf-button
          :variant="activeTab === 'fills' ? 'primary' : 'ghost'"
          @click="activeTab = 'fills'"
        >
          3. 原子撮合交割与成交追踪 ({{ effectiveFills.length }})
        </pf-button>
        <pf-button
          :variant="activeTab === 'governance' ? 'primary' : 'ghost'"
          @click="activeTab = 'governance'"
        >
          4. 流动性池、路由白名单与分润配置
        </pf-button>
      </nav>

      <!-- TAB 1: Multi-Chain Swap Aggregator -->
      <section v-if="activeTab === 'swap'" class="grid grid-cols-1 lg:grid-cols-12 gap-5">
        <div class="pf-card p-5 lg:col-span-5 space-y-4">
          <div class="flex items-center justify-between">
            <h2 class="text-base font-semibold">多链聚合比价与未签名交易构建</h2>
            <div class="flex gap-1 text-xs">
              <button
                type="button"
                class="px-2 py-1 rounded border opacity-80 hover:opacity-100"
                @click="applySwapPreset('ethereum', 'WBTC', 'ETH', '100000000')"
              >
                WBTC→ETH(两跳)
              </button>
              <button
                type="button"
                class="px-2 py-1 rounded border opacity-80 hover:opacity-100"
                @click="applySwapPreset('ethereum', 'ETH', 'USDC', '1000000000000000000')"
              >
                ETH→USDC
              </button>
              <button
                type="button"
                class="px-2 py-1 rounded border opacity-80 hover:opacity-100"
                @click="applySwapPreset('solana', 'SOL', 'USDC', '10000000000')"
              >
                SOL→USDC
              </button>
            </div>
          </div>

          <div class="pf-form space-y-3">
            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>目标网络</span>
                <select v-model="swapForm.chain" class="w-full mt-1">
                  <option value="ethereum">Ethereum Mainnet (1)</option>
                  <option value="base">Base Mainnet (8453)</option>
                  <option value="solana">Solana Mainnet (101)</option>
                </select>
              </label>
              <label class="block text-xs">
                <span>最大滑点基点 (bps, ≤500)</span>
                <input v-model.number="swapForm.slippageBps" type="number" min="1" max="500" class="w-full mt-1" />
              </label>
            </div>

            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>卖出资产 (合约地址或符号)</span>
                <input v-model="swapForm.tokenIn" type="text" placeholder="WBTC / ETH / 0x..." class="w-full mt-1" />
              </label>
              <label class="block text-xs">
                <span>买入资产 (合约地址或符号)</span>
                <input v-model="swapForm.tokenOut" type="text" placeholder="ETH / USDC / 0x..." class="w-full mt-1" />
              </label>
            </div>

            <label class="block text-xs">
              <span>卖出数量 (最小精度整数：wei / sats / lamports)</span>
              <input v-model="swapForm.amountIn" type="text" class="w-full mt-1 font-mono" />
            </label>

            <label class="block text-xs">
              <span>接收钱包地址 (构建未签名 Calldata 必填)</span>
              <input
                v-model="swapForm.recipient"
                type="text"
                placeholder="0x... 或点击右上角连接浏览器钱包"
                class="w-full mt-1 font-mono"
              />
            </label>

            <div class="flex flex-wrap gap-2 pt-2">
              <pf-button variant="ghost" :disabled="busy" @click="requestSwapQuote">
                实时聚合比价
              </pf-button>
              <pf-button variant="primary" :disabled="busy" @click="buildUnsignedSwapTx">
                生成未签名 Calldata
              </pf-button>
            </div>
          </div>
        </div>

        <div class="pf-card p-5 lg:col-span-7 space-y-4">
          <h2 class="text-base font-semibold">最优路径与风控护栏明细</h2>
          <div v-if="!quoteResult" class="text-sm opacity-65 py-8 text-center">
            点击左侧「实时聚合比价」自动比较单跳直连池与两跳跨池路径（如 WBTC → USDC → ETH）。
          </div>
          <div v-else class="space-y-4">
            <div class="p-3 rounded border space-y-2">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <div class="font-semibold">
                  最优路径：{{ (quoteResult.symbols || []).join(" → ") }}
                  <span class="text-xs opacity-70 ml-1">({{ (quoteResult.dexNames || []).join(" + ") }})</span>
                </div>
                <div class="flex gap-2">
                  <pf-badge :tone="quoteResult.routeType === 'multi_hop' ? 'warn' : 'ok'">
                    {{ quoteResult.routeType === "multi_hop" ? "2-Hop 多跳寻优" : "1-Hop 最优直连" }}
                  </pf-badge>
                  <pf-badge :tone="quoteResult.priceImpactBps > 300 ? 'warn' : 'ok'">
                    价格冲击 {{ (quoteResult.priceImpactBps / 100).toFixed(2) }}% ({{ quoteResult.priceImpactBps }} bps)
                  </pf-badge>
                </div>
              </div>
              <div class="grid grid-cols-2 md:grid-cols-3 gap-2 text-xs pt-1">
                <div>
                  <span class="opacity-65">预计净得 (Net Out)：</span>
                  <div class="font-mono font-semibold break-all">{{ quoteResult.netAmountOut }}</div>
                </div>
                <div>
                  <span class="opacity-65">滑点保底 (Min Out)：</span>
                  <div class="font-mono font-semibold break-all">{{ quoteResult.minAmountOut }}</div>
                </div>
                <div>
                  <span class="opacity-65">平台分润 ({{ quoteResult.partnerFeeBps }} bps)：</span>
                  <div class="font-mono break-all">{{ quoteResult.partnerFeeAmount }}</div>
                </div>
                <div class="col-span-2 md:col-span-3">
                  <span class="opacity-65">白名单授权/路由合约 (allowanceTarget)：</span>
                  <span class="font-mono ml-1">{{ quoteResult.allowanceTarget }}</span>
                </div>
              </div>
            </div>

            <!-- Candidate Comparison Table -->
            <div v-if="quoteResult.candidates?.length" class="overflow-x-auto">
              <table class="pf-table w-full text-xs">
                <thead>
                  <tr>
                    <th>候选路径</th>
                    <th>DEX 协议</th>
                    <th>预计净产出</th>
                    <th>价格冲击</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(cand, idx) in quoteResult.candidates" :key="idx">
                    <td>
                      {{ (cand.symbols || []).join(" → ") }}
                      <pf-badge v-if="idx === 0" tone="ok" class="ml-1">最优</pf-badge>
                    </td>
                    <td>{{ (cand.dexNames || []).join(" → ") }}</td>
                    <td class="font-mono">{{ cand.netAmountOut }}</td>
                    <td>{{ (cand.priceImpactBps / 100).toFixed(2) }}%</td>
                  </tr>
                </tbody>
              </table>
            </div>

            <!-- Unsigned Calldata Box -->
            <div v-if="builtSwapTx?.data" class="p-3 rounded border space-y-2">
              <div class="flex items-center justify-between">
                <span class="text-xs font-semibold">未签名链上交易载荷 (swapExactTokensForTokens · 0x38ed1739)</span>
                <pf-button
                  v-if="builtSwapTx.chain !== 'solana'"
                  variant="primary"
                  @click="sendUnsignedTxViaWallet(builtSwapTx)"
                >
                  唤起 window.ethereum 钱包签名发送
                </pf-button>
              </div>
              <div class="text-xs font-mono space-y-1">
                <div><strong>chainId:</strong> {{ builtSwapTx.chainId }} | <strong>to:</strong> {{ builtSwapTx.to }} | <strong>value:</strong> {{ builtSwapTx.value }}</div>
                <textarea readonly rows="3" class="w-full font-mono text-xs p-2 rounded border" :value="builtSwapTx.data"></textarea>
              </div>
            </div>
          </div>
        </div>
      </section>

      <!-- TAB 2: EIP-712 Gasless Off-Chain Orderbook -->
      <section v-if="activeTab === 'orderbook'" class="grid grid-cols-1 lg:grid-cols-12 gap-5">
        <div class="pf-card p-5 lg:col-span-5 space-y-4">
          <h2 class="text-base font-semibold">免 Gas 签发 EIP-712 限价单 / NFT 挂单</h2>
          <div class="pf-form space-y-3">
            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>网络</span>
                <select v-model="orderForm.chain" class="w-full mt-1">
                  <option value="ethereum">Ethereum (1)</option>
                  <option value="base">Base (8453)</option>
                  <option value="solana">Solana (101)</option>
                </select>
              </label>
              <label class="block text-xs">
                <span>资产类型</span>
                <select v-model="orderForm.assetKind" class="w-full mt-1">
                  <option value="erc20">ERC-20 代币限价单</option>
                  <option value="erc721">ERC-721 NFT 挂单</option>
                  <option value="spl">Solana SPL 限价单</option>
                </select>
              </label>
            </div>

            <label class="block text-xs">
              <span>挂单方钱包地址 (Maker)</span>
              <input v-model="orderForm.maker" type="text" placeholder="0x... (连接钱包自动填入)" class="w-full mt-1 font-mono" />
            </label>

            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>卖出代币/NFT 合约</span>
                <input v-model="orderForm.sellToken" type="text" placeholder="ETH / 0x..." class="w-full mt-1 font-mono" />
              </label>
              <label class="block text-xs">
                <span>NFT TokenID (ERC-20 填 0)</span>
                <input v-model="orderForm.sellTokenId" type="text" class="w-full mt-1 font-mono" />
              </label>
            </div>

            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>卖出数量 (最小单位)</span>
                <input v-model="orderForm.sellAmount" type="text" class="w-full mt-1 font-mono" />
              </label>
              <label class="block text-xs">
                <span>有效期 (秒)</span>
                <input v-model.number="orderForm.expirySeconds" type="number" min="60" class="w-full mt-1" />
              </label>
            </div>

            <div class="grid grid-cols-2 gap-3">
              <label class="block text-xs">
                <span>求购结算代币</span>
                <input v-model="orderForm.buyToken" type="text" placeholder="USDC / 0x..." class="w-full mt-1 font-mono" />
              </label>
              <label class="block text-xs">
                <span>求购数量 (最小单位)</span>
                <input v-model="orderForm.buyAmount" type="text" class="w-full mt-1 font-mono" />
              </label>
            </div>

            <label class="flex items-center gap-2 text-xs">
              <input v-model="orderForm.verifyOnchain" type="checkbox" />
              <span>通过 svc-chain 实时核验链上余额 / NFT 持有人权限 (verify_onchain)</span>
            </label>

            <label class="block text-xs">
              <span>离线签名 (可选：留空则唤起浏览器 eth_signTypedData_v4 签名)</span>
              <input v-model="orderForm.signature" type="text" placeholder="0x... (65 bytes r||s||v)" class="w-full mt-1 font-mono" />
            </label>

            <div class="flex flex-wrap gap-2 pt-1">
              <pf-button variant="ghost" :disabled="busy" @click="previewOrderTypedData">
                预览 EIP-712 TypedData
              </pf-button>
              <pf-button variant="primary" :disabled="busy" @click="signTypedDataWithWalletAndSubmit">
                钱包免 Gas 签名挂单
              </pf-button>
            </div>

            <div v-if="typedDataPreview" class="p-3 rounded border text-xs space-y-1 font-mono">
              <div><strong>domainSeparator:</strong> {{ shortAddr(typedDataPreview.domainSeparator) }}</div>
              <div><strong>structHash:</strong> {{ shortAddr(typedDataPreview.structHash) }}</div>
              <div><strong>digestHex:</strong> {{ typedDataPreview.digestHex }}</div>
            </div>
          </div>
        </div>

        <div class="pf-card p-5 lg:col-span-7 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h2 class="text-base font-semibold">链下签名订单簿盘口</h2>
            <div class="flex gap-2 text-xs">
              <select v-model="orderFilterKind" class="px-2 py-1 rounded border">
                <option value="">全部资产类型</option>
                <option value="erc20">ERC-20</option>
                <option value="erc721">ERC-721 NFT</option>
                <option value="spl">Solana SPL</option>
              </select>
              <select v-model="orderFilterStatus" class="px-2 py-1 rounded border">
                <option value="">全部状态</option>
                <option value="open">Open 可吃单</option>
                <option value="reserved">Reserved 锁单中</option>
                <option value="settled">Settled 已交割</option>
                <option value="cancelled">Cancelled 已撤单</option>
              </select>
            </div>
          </div>

          <div class="overflow-x-auto">
            <table class="pf-table w-full text-xs">
              <thead>
                <tr>
                  <th>ID / 网络</th>
                  <th>类型</th>
                  <th>Maker</th>
                  <th>卖出资产</th>
                  <th>买入对价</th>
                  <th>过期时间</th>
                  <th>状态</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-if="!filteredOrders.length">
                  <td colspan="8" class="text-center py-6 opacity-60">暂无符合筛选条件的链下签名挂单</td>
                </tr>
                <tr v-for="ord in filteredOrders" :key="ord.id">
                  <td>
                    <div class="font-semibold">#{{ ord.id }}</div>
                    <div class="opacity-65">{{ ord.chain }} ({{ ord.chainId }})</div>
                  </td>
                  <td>
                    <pf-badge>{{ ord.assetKind.toUpperCase() }}</pf-badge>
                  </td>
                  <td class="font-mono" :title="ord.maker">{{ shortAddr(ord.maker) }}</td>
                  <td class="font-mono">
                    <div>{{ ord.sellSymbol || shortAddr(ord.sellToken) }}</div>
                    <div class="opacity-70">
                      {{ ord.assetKind === "erc721" ? `#${ord.sellTokenId}` : ord.sellAmount }}
                    </div>
                  </td>
                  <td class="font-mono">
                    <div>{{ ord.buySymbol || shortAddr(ord.buyToken) }}</div>
                    <div class="opacity-70">{{ ord.buyAmount }}</div>
                  </td>
                  <td>{{ formatUnix(ord.expiry) }}</td>
                  <td>
                    <pf-badge :tone="statusTone(ord.status)">{{ ord.status }}</pf-badge>
                  </td>
                  <td>
                    <div class="flex flex-wrap gap-1">
                      <pf-button
                        v-if="ord.status === 'open'"
                        variant="primary"
                        :disabled="busy"
                        @click="prepareOrderMatch(ord)"
                      >
                        吃单交割
                      </pf-button>
                      <pf-button
                        v-if="ord.status === 'open'"
                        variant="ghost"
                        :disabled="busy"
                        @click="cancelOrder(ord)"
                      >
                        撤单
                      </pf-button>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </section>

      <!-- TAB 3: Atomic Order Match & Settlement Tracking -->
      <section v-if="activeTab === 'fills'" class="space-y-4">
        <div class="pf-card p-5 space-y-3">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2 class="text-base font-semibold">原子锁单未签名交割载荷 (fulfillOrder)</h2>
              <p class="text-xs opacity-70">
                吃单后系统在事务内将挂单置为 reserved（防并发双花抢单），并输出未签名 fulfillOrder Calldata 供 Taker 钱包直接上链原子交割。
              </p>
            </div>
            <div class="flex items-center gap-2 text-xs">
              <span>默认吃单钱包：</span>
              <input
                v-model="matchTakerAddr"
                type="text"
                placeholder="0x... Taker 地址"
                class="px-2 py-1 rounded border font-mono w-64"
              />
            </div>
          </div>

          <div v-if="activeMatchPayload" class="p-3 rounded border space-y-2">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="text-xs font-mono">
                <strong>fillUid:</strong> {{ activeMatchPayload.fillUid }} |
                <strong>settlementContract:</strong> {{ activeMatchPayload.to }} |
                <strong>预留截止:</strong> {{ formatISO(activeMatchPayload.expiresAt) }}
              </div>
              <pf-button
                v-if="activeMatchPayload.chain !== 'solana'"
                variant="primary"
                @click="sendUnsignedTxViaWallet(activeMatchPayload)"
              >
                唤起钱包广播交割交易
              </pf-button>
            </div>
            <textarea readonly rows="3" class="w-full font-mono text-xs p-2 rounded border" :value="activeMatchPayload.data"></textarea>
          </div>
        </div>

        <div class="pf-card p-5 space-y-3">
          <h2 class="text-base font-semibold">链上原子交割追踪流水</h2>
          <div class="overflow-x-auto">
            <table class="pf-table w-full text-xs">
              <thead>
                <tr>
                  <th>交割单号</th>
                  <th>挂单 ID</th>
                  <th>Maker → Taker</th>
                  <th>结算合约</th>
                  <th>状态 / 预留到期</th>
                  <th>链上 txHash 回填与确认</th>
                </tr>
              </thead>
              <tbody>
                <tr v-if="!effectiveFills.length">
                  <td colspan="6" class="text-center py-6 opacity-60">暂无原子撮合交割记录</td>
                </tr>
                <tr v-for="f in effectiveFills" :key="f.id">
                  <td class="font-mono">{{ f.fillUid }}</td>
                  <td>#{{ f.orderId }}</td>
                  <td class="font-mono">{{ shortAddr(f.maker) }} → {{ shortAddr(f.taker) }}</td>
                  <td class="font-mono">{{ shortAddr(f.settlementTo) }}</td>
                  <td>
                    <pf-badge :tone="statusTone(f.status)">{{ f.status }}</pf-badge>
                    <div class="opacity-60 mt-1">{{ formatISO(f.expiresAt) }}</div>
                  </td>
                  <td>
                    <div v-if="f.status === 'settled'" class="font-mono text-xs break-all">
                      {{ f.txHash }}
                    </div>
                    <div v-else-if="f.status === 'awaiting_wallet_sig'" class="flex flex-wrap items-center gap-1">
                      <input
                        v-model="confirmTxMap[f.id]"
                        type="text"
                        placeholder="0x... 链上交易哈希"
                        class="px-2 py-1 rounded border font-mono w-44"
                      />
                      <pf-button variant="primary" :disabled="busy" @click="confirmFillTxHash(f)">
                        确认交割
                      </pf-button>
                      <pf-button variant="ghost" :disabled="busy" @click="broadcastAndConfirmFill(f)">
                        钱包直发
                      </pf-button>
                    </div>
                    <span v-else class="opacity-60">-</span>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </section>

      <!-- TAB 4: Liquidity Pools, Allowlist & Fee Governance -->
      <section v-if="activeTab === 'governance'" class="grid grid-cols-1 lg:grid-cols-12 gap-5">
        <div class="pf-card p-5 lg:col-span-8 space-y-4">
          <h2 class="text-base font-semibold">多链 AMM 流动性池与路由合约安全白名单</h2>
          <div class="overflow-x-auto">
            <table class="pf-table w-full text-xs">
              <thead>
                <tr>
                  <th>链 / DEX</th>
                  <th>交易对</th>
                  <th>储备量 (Reserve A / B)</th>
                  <th>池费率</th>
                  <th>路由合约 (Router)</th>
                  <th>安全白名单</th>
                  <th v-if="isAdmin">治理</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="p in effectivePools" :key="p.id">
                  <td>
                    <div class="font-semibold">{{ p.dexName }}</div>
                    <div class="opacity-65">{{ p.chain }} ({{ p.chainId }})</div>
                  </td>
                  <td class="font-semibold">{{ p.symbolA }} / {{ p.symbolB }}</td>
                  <td class="font-mono">
                    <div>A: {{ p.reserveA }}</div>
                    <div>B: {{ p.reserveB }}</div>
                  </td>
                  <td>{{ (p.feeBps / 100).toFixed(2) }}% ({{ p.feeBps }} bps)</td>
                  <td class="font-mono" :title="p.routerAddress">{{ shortAddr(p.routerAddress) }}</td>
                  <td>
                    <pf-badge :tone="p.allowlisted ? 'ok' : 'danger'">
                      {{ p.allowlisted ? "白名单启用" : "已熔断禁用" }}
                    </pf-badge>
                  </td>
                  <td v-if="isAdmin">
                    <pf-button variant="ghost" :disabled="busy" @click="togglePoolAllowlist(p)">
                      {{ p.allowlisted ? "移出白名单" : "恢复白名单" }}
                    </pf-button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <div v-if="isAdmin" class="border-t pt-4 space-y-3">
            <h3 class="text-sm font-semibold">注册新 AMM 流动性池路由</h3>
            <div class="pf-form grid grid-cols-2 md:grid-cols-4 gap-2 text-xs">
              <input v-model="newPoolForm.chain" placeholder="chain (ethereum)" />
              <input v-model.number="newPoolForm.chainId" type="number" placeholder="chainId (1)" />
              <input v-model="newPoolForm.dexName" placeholder="DEX 名称" />
              <input v-model.number="newPoolForm.feeBps" type="number" placeholder="feeBps (30)" />
              <input v-model="newPoolForm.routerAddress" placeholder="Router 合约 0x..." class="col-span-2 font-mono" />
              <input v-model="newPoolForm.poolAddress" placeholder="Pool 合约 0x..." class="col-span-2 font-mono" />
              <input v-model="newPoolForm.tokenA" placeholder="TokenA 地址" class="font-mono" />
              <input v-model="newPoolForm.symbolA" placeholder="SymbolA (如 ARB)" />
              <input v-model="newPoolForm.reserveA" placeholder="ReserveA 整数" class="col-span-2 font-mono" />
              <input v-model="newPoolForm.tokenB" placeholder="TokenB 地址" class="font-mono" />
              <input v-model="newPoolForm.symbolB" placeholder="SymbolB (如 USDC)" />
              <input v-model="newPoolForm.reserveB" placeholder="ReserveB 整数" class="col-span-2 font-mono" />
            </div>
            <pf-button variant="ghost" :disabled="busy" @click="createLiquidityPool">
              添加流动性池白名单
            </pf-button>
          </div>
        </div>

        <div class="pf-card p-5 lg:col-span-4 space-y-4">
          <h2 class="text-base font-semibold">分润费率与风控熔断参数</h2>
          <div class="pf-form space-y-3 text-xs">
            <label class="block">
              <span>聚合器分润费率 (Partner Fee Bps, 默认 15 = 0.15%)</span>
              <input v-model.number="cfgForm.partnerFeeBps" type="number" min="0" max="500" :disabled="!isAdmin" class="w-full mt-1" />
            </label>
            <label class="block">
              <span>分润接收地址 (Fee Recipient)</span>
              <input v-model="cfgForm.feeRecipient" type="text" :disabled="!isAdmin" class="w-full mt-1 font-mono" />
            </label>
            <label class="block">
              <span>EIP-712 链上原子交割合约 (verifyingContract)</span>
              <input v-model="cfgForm.settlementContract" type="text" :disabled="!isAdmin" class="w-full mt-1 font-mono" />
            </label>
            <label class="block">
              <span>最大允许滑点硬上限 (bps, 协议封顶 500 = 5.00%)</span>
              <input v-model.number="cfgForm.maxSlippageBps" type="number" min="1" max="500" :disabled="!isAdmin" class="w-full mt-1" />
            </label>
            <label class="block">
              <span>价格冲击熔断阈值 (bps, 默认 1000 = 10.00%)</span>
              <input v-model.number="cfgForm.maxPriceImpactBps" type="number" min="50" max="5000" :disabled="!isAdmin" class="w-full mt-1" />
            </label>
            <pf-button v-if="isAdmin" variant="primary" :disabled="busy" @click="saveGovernanceConfig">
              保存分润与风控策略
            </pf-button>
            <div v-else class="opacity-65 pt-1">当前账号为只读/交易员角色，仅管理员可调整路由白名单与分润参数。</div>
          </div>
        </div>
      </section>
    </main>
  </div>
</template>
