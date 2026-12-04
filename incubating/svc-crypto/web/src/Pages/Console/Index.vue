<script setup>
import { reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  keys: { type: Array, default: () => [] },
  channels: { type: Array, default: () => [] },
});

const tab = ref("keys");
const sdkLang = ref("browser");
const notice = ref("");
const errorMsg = ref("");
const revealedPSK = ref("");
const revealedChannel = ref("");
const busy = ref(false);

const chForm = reactive({
  id: "",
  name: "",
  mode: "both",
  pskSecret: "",
  allowedPrefixes: "/api/,/auth/",
  maxSkewSec: 300,
  requireAuth: false,
  enabled: true,
  editing: false,
});

function resetChannelForm() {
  chForm.id = "";
  chForm.name = "";
  chForm.mode = "both";
  chForm.pskSecret = "";
  chForm.allowedPrefixes = "/api/,/auth/";
  chForm.maxSkewSec = 300;
  chForm.requireAuth = false;
  chForm.enabled = true;
  chForm.editing = false;
}

function editChannel(ch) {
  chForm.id = ch.id;
  chForm.name = ch.name;
  chForm.mode = ch.mode || "both";
  chForm.pskSecret = "";
  chForm.allowedPrefixes = ch.allowedPrefixes || "/api/,/auth/";
  chForm.maxSkewSec = ch.maxSkewSec || 300;
  chForm.requireAuth = Boolean(ch.requireAuth);
  chForm.enabled = Boolean(ch.enabled);
  chForm.editing = true;
  tab.value = "channels";
}

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 3000);
}

async function copyText(t) {
  try {
    await navigator.clipboard.writeText(t);
    flashOk(`已复制：${t}`);
  } catch {
    flashOk(t);
  }
}

function reloadAll() {
  router.reload({ only: ["keys", "channels"] });
}

async function rotateKey() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/crypto/admin/keys/rotate", {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已生成新活跃主密钥 ${data.key?.kid}（旧活跃密钥已自动转入宽限态）`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function revokeKey(kid) {
  if (!confirm(`确定吊销密钥 ${kid} 吗？吊销后将不再接受使用该密钥发起的旧请求。`)) return;
  try {
    const res = await fetch(`/api/crypto/admin/keys/${encodeURIComponent(kid)}/revoke`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已吊销密钥 ${kid}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function saveChannel() {
  const id = chForm.id.trim().toLowerCase();
  if (!id) {
    errorMsg.value = "请填写通道 ID（如 mobile-app、partner-api）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/crypto/admin/channels/${encodeURIComponent(id)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: chForm.name || id,
        mode: chForm.mode,
        pskSecret: chForm.pskSecret,
        allowedPrefixes: chForm.allowedPrefixes,
        maxSkewSec: Number(chForm.maxSkewSec) || 300,
        requireAuth: chForm.requireAuth,
        enabled: chForm.enabled,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.generatedPsk) {
      revealedChannel.value = id;
      revealedPSK.value = data.generatedPsk;
    }
    flashOk(`已保存通道 ${id}`);
    resetChannelForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function rotatePSK(id) {
  if (!confirm(`确定轮换通道 ${id} 的预共享密钥（PSK）吗？`)) return;
  try {
    const res = await fetch(`/api/crypto/admin/channels/${encodeURIComponent(id)}/rotate-psk`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    revealedChannel.value = id;
    revealedPSK.value = data.generatedPsk;
    flashOk(`已轮换通道 ${id} 的 PSK 密钥`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function removeChannel(id) {
  if (!confirm(`确定删除通道 ${id} 吗？`)) return;
  try {
    const res = await fetch(`/api/crypto/admin/channels/${encodeURIComponent(id)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除通道 ${id}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

// ── Live Browser WebCrypto ECDH Sandbox ──
const sandboxPlain = ref(
  JSON.stringify(
    { orderNo: "ORD-2026-001", amount: 9900, cardLast4: "4242", note: "敏感业务参数抓包不可见" },
    null,
    2
  )
);
const sandboxWireReq = ref("");
const sandboxWireRes = ref("");
const sandboxDecrypted = ref("");

function b64Encode(bytes) {
  let bin = "";
  const arr = new Uint8Array(bytes);
  for (let i = 0; i < arr.length; i++) bin += String.fromCharCode(arr[i]);
  return btoa(bin);
}

function b64Decode(b64) {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

async function runLiveECDHSandbox() {
  busy.value = true;
  errorMsg.value = "";
  try {
    // 1. Handshake
    const hs = await fetch("/api/crypto/public/handshake").then((r) => r.json());
    const srvPubRaw = b64Decode(hs.pubKey);
    const srvPub = await crypto.subtle.importKey(
      "raw",
      srvPubRaw,
      { name: "ECDH", namedCurve: "P-256" },
      false,
      []
    );

    // 2. Ephemeral client P-256 keypair + ECDH bits
    const cliKP = await crypto.subtle.generateKey(
      { name: "ECDH", namedCurve: "P-256" },
      true,
      ["deriveBits"]
    );
    const sharedBits = await crypto.subtle.deriveBits(
      { name: "ECDH", public: srvPub },
      cliKP.privateKey,
      256
    );
    const hkdfKey = await crypto.subtle.importKey("raw", sharedBits, "HKDF", false, ["deriveKey"]);

    const iv = crypto.getRandomValues(new Uint8Array(12));
    const enc = new TextEncoder();
    const reqKey = await crypto.subtle.deriveKey(
      { name: "HKDF", hash: "SHA-256", salt: iv, info: enc.encode(`pf-crypto-req:${hs.kid}`) },
      hkdfKey,
      { name: "AES-GCM", length: 256 },
      false,
      ["encrypt"]
    );
    const resKey = await crypto.subtle.deriveKey(
      { name: "HKDF", hash: "SHA-256", salt: iv, info: enc.encode(`pf-crypto-res:${hs.kid}`) },
      hkdfKey,
      { name: "AES-GCM", length: 256 },
      false,
      ["decrypt"]
    );

    // 3. Encrypt request payload
    const ctBuf = await crypto.subtle.encrypt(
      { name: "AES-GCM", iv },
      reqKey,
      enc.encode(sandboxPlain.value)
    );
    const epkRaw = await crypto.subtle.exportKey("raw", cliKP.publicKey);
    const nonce = Array.from(crypto.getRandomValues(new Uint8Array(12)))
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");

    const wirePayload = {
      v: 1,
      channel: "default",
      mode: "ecdh",
      kid: hs.kid,
      epk: b64Encode(epkRaw),
      iv: b64Encode(iv),
      ct: b64Encode(ctBuf),
      ts: hs.serverTime,
      nonce,
    };
    sandboxWireReq.value = JSON.stringify(wirePayload, null, 2);

    // 4. Send encrypted envelope
    const res = await fetch("/api/crypto/public/echo", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: sandboxWireReq.value,
    });
    const resEnv = await res.json();
    sandboxWireRes.value = JSON.stringify(resEnv, null, 2);
    if (!res.ok) throw new Error(resEnv.error || `HTTP ${res.status}`);

    // 5. Decrypt server response with derived resKey
    const plainBuf = await crypto.subtle.decrypt(
      { name: "AES-GCM", iv: b64Decode(resEnv.iv) },
      resKey,
      b64Decode(resEnv.ct)
    );
    sandboxDecrypted.value = JSON.stringify(
      JSON.parse(new TextDecoder().decode(plainBuf)),
      null,
      2
    );
    flashOk("✅ WebCrypto ECDH P-256 双向加解密闭环验证成功！");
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
    <pf-topbar title="接口加密通信与防重放隧道中心 (svc-crypto)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <div
        v-if="revealedPSK"
        class="pf-card mb-4 border-2 border-amber-500/60 flex flex-col gap-2"
      >
        <div class="flex items-center justify-between">
          <strong>🔑 通道 <code>{{ revealedChannel }}</code> 的预共享密钥 PSK（仅本次明文显示）</strong>
          <div class="flex gap-2">
            <pf-button size="sm" variant="primary" @click="copyText(revealedPSK)">复制 PSK</pf-button>
            <pf-button size="sm" @click="revealedPSK = ''">关闭</pf-button>
          </div>
        </div>
        <code class="p-2 rounded bg-slate-900 text-emerald-400 text-[13px] break-all">{{
          revealedPSK
        }}</code>
      </div>

      <!-- Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'keys' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'keys'"
        >
          1. ECDH 非对称密钥环 ({{ keys.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'channels' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'channels'"
        >
          2. 加密通道与白名单策略 ({{ channels.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'sandbox' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'sandbox'"
        >
          3. 在线 WebCrypto 双向联调沙箱
        </pf-button>
        <pf-button
          :variant="tab === 'sdk' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'sdk'"
        >
          4. 多端客户端 & Go 中间件代码
        </pf-button>
      </div>

      <!-- Tab 1: ECDH Keyring -->
      <div v-if="tab === 'keys'" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <div>
            <h2 class="m-0 text-[16px] font-semibold">ECDH P-256 服务端协商密钥环</h2>
            <p class="pf-muted text-[13px] m-0">
              轮换新密钥时，原活跃密钥自动进入
              <code>retiring</code> 宽限态，确保正在访问的客户端平滑过渡零报错。
            </p>
          </div>
          <pf-button variant="primary" :loading="busy || undefined" @click="rotateKey">
            🔄 一键平滑轮换主密钥
          </pf-button>
        </div>

        <table class="pf-table">
          <thead>
            <tr>
              <th>Key ID (kid)</th>
              <th>曲线</th>
              <th>公钥指纹</th>
              <th>状态</th>
              <th>创建时间</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="k in keys" :key="k.kid">
              <td><code>{{ k.kid }}</code></td>
              <td>{{ k.curve }}</td>
              <td><code>{{ k.fingerprint }}</code></td>
              <td>
                <pf-badge
                  :tone="k.status === 'active' ? 'ok' : k.status === 'retiring' ? 'warn' : 'danger'"
                >
                  {{ k.status }}
                </pf-badge>
              </td>
              <td class="pf-muted text-[12px]">{{ k.createdAt }}</td>
              <td class="flex gap-2">
                <pf-button size="sm" @click="copyText(k.pubKey)">复制公钥</pf-button>
                <pf-button
                  v-if="k.status === 'retiring'"
                  size="sm"
                  variant="danger"
                  @click="revokeKey(k.kid)"
                >
                  吊销旧钥
                </pf-button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- Tab 2: Channels -->
      <div v-else-if="tab === 'channels'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ chForm.editing ? `编辑通道：${chForm.id}` : "新增 / 配置加密通信通道" }}
            </h2>
            <pf-button v-if="chForm.editing" size="sm" @click="resetChannelForm">取消编辑</pf-button>
          </div>

          <form class="pf-form" @submit.prevent="saveChannel">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>通道 ID</label>
                <input
                  v-model="chForm.id"
                  :disabled="chForm.editing"
                  placeholder="如 mobile-app / partner-api"
                />
              </div>
              <div class="pf-field">
                <label>通道名称</label>
                <input v-model="chForm.name" placeholder="如 iOS/Android 客户端加密通道" />
              </div>
              <div class="pf-field">
                <label>允许协商模式</label>
                <select v-model="chForm.mode">
                  <option value="both">ECDH 动态协商 + PSK 双支持</option>
                  <option value="ecdh">仅 ECDH P-256 动态前向安全</option>
                  <option value="psk">仅 PSK 预共享密钥</option>
                </select>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>允许隧道转发的目标路由前缀（逗号分隔）</label>
                <input v-model="chForm.allowedPrefixes" placeholder="/api/,/auth/" />
              </div>
              <div class="pf-field">
                <label>防重放最大允许时钟偏差（秒）</label>
                <input v-model.number="chForm.maxSkewSec" type="number" min="10" max="3600" />
              </div>
              <div class="pf-field">
                <label>自定义 PSK（留空自动生成随机 256-bit 密钥）</label>
                <input
                  v-model="chForm.pskSecret"
                  type="password"
                  :placeholder="chForm.editing ? '留空保持原 PSK 不变' : '留空自动生成'"
                />
              </div>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="chForm.enabled" type="checkbox" />
                <span>启用通道</span>
              </label>
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="chForm.requireAuth" type="checkbox" />
                <span>强制要求登录态 JWT</span>
              </label>
              <pf-button variant="primary" @click="saveChannel">保存通道策略</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <table class="pf-table">
            <thead>
              <tr>
                <th>通道 ID</th>
                <th>名称</th>
                <th>模式</th>
                <th>允许路由前缀</th>
                <th>防重放窗口</th>
                <th>已处理请求</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ch in channels" :key="ch.id">
                <td><code>{{ ch.id }}</code></td>
                <td>{{ ch.name }}</td>
                <td><pf-badge tone="info">{{ ch.mode }}</pf-badge></td>
                <td><code>{{ ch.allowedPrefixes }}</code></td>
                <td>{{ ch.maxSkewSec }}s</td>
                <td>{{ ch.reqCount }}</td>
                <td class="flex gap-2">
                  <pf-button size="sm" @click="editChannel(ch)">编辑</pf-button>
                  <pf-button size="sm" @click="rotatePSK(ch.id)">轮换 PSK</pf-button>
                  <pf-button
                    v-if="ch.id !== 'default'"
                    size="sm"
                    variant="danger"
                    @click="removeChannel(ch.id)"
                  >
                    删除
                  </pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 3: Live WebCrypto Sandbox -->
      <div v-else-if="tab === 'sandbox'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">
                在线双向密文传输验证（原生 <code>window.crypto.subtle</code> 零依赖）
              </h2>
              <p class="pf-muted text-[13px] m-0">
                点击按钮将在浏览器本地生成临时 P-256 密钥对，完成加密发送、服务端防重放解密与响应再加密全流程。
              </p>
            </div>
            <pf-button variant="primary" :loading="busy || undefined" @click="runLiveECDHSandbox">
              ⚡ 发送加密报文并验证闭环
            </pf-button>
          </div>

          <div class="pf-field mb-3">
            <label>1. 待发送的敏感业务明文 JSON</label>
            <textarea v-model="sandboxPlain" rows="4" class="font-mono text-[12.5px]"></textarea>
          </div>

          <div v-if="sandboxWireReq" class="grid grid-cols-1 md:grid-cols-3 gap-3">
            <div>
              <div class="text-[12px] font-semibold mb-1">2. 网络抓包可见请求体（全密文）</div>
              <pre class="p-2 rounded bg-slate-900 text-amber-300 text-[11.5px] overflow-x-auto">{{
                sandboxWireReq
              }}</pre>
            </div>
            <div>
              <div class="text-[12px] font-semibold mb-1">3. 网络抓包可见响应体（全密文）</div>
              <pre class="p-2 rounded bg-slate-900 text-sky-300 text-[11.5px] overflow-x-auto">{{
                sandboxWireRes
              }}</pre>
            </div>
            <div>
              <div class="text-[12px] font-semibold mb-1">4. 客户端本地解密还原结果</div>
              <pre class="p-2 rounded bg-slate-900 text-emerald-300 text-[11.5px] overflow-x-auto">{{
                sandboxDecrypted
              }}</pre>
            </div>
          </div>
        </div>
      </div>

      <!-- Tab 4: Polyglot SDK -->
      <div v-else class="pf-card">
        <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
          <h2 class="m-0 text-[16px] font-semibold">零改业务代码接入全密文隧道 & Go 直连中间件</h2>
          <div class="flex gap-2">
            <pf-button
              size="sm"
              :variant="sdkLang === 'browser' ? 'primary' : 'default'"
              @click="sdkLang = 'browser'"
            >
              Browser WebCrypto (零依赖调用任意接口)
            </pf-button>
            <pf-button
              size="sm"
              :variant="sdkLang === 'go' ? 'primary' : 'default'"
              @click="sdkLang = 'go'"
            >
              Go 业务服务直连中间件 (sdk/go/pfcrypto)
            </pf-button>
          </div>
        </div>

        <pre
          v-if="sdkLang === 'browser'"
          class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto"
        >// 浏览器端零依赖全密文调用任意 PlatFarm 接口（如 /api/pay/orders），抓包无法看到路径与参数：
export async function pfTunnelRequest(method, path, bodyObj, token = "") {
  const hs = await fetch("/api/crypto/public/handshake").then((r) => r.json());
  const b64ToBytes = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));
  const bytesToB64 = (b) => btoa(String.fromCharCode(...new Uint8Array(b)));

  const srvPub = await crypto.subtle.importKey("raw", b64ToBytes(hs.pubKey), { name: "ECDH", namedCurve: "P-256" }, false, []);
  const cliKP = await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, true, ["deriveBits"]);
  const shared = await crypto.subtle.deriveBits({ name: "ECDH", public: srvPub }, cliKP.privateKey, 256);
  const hkdf = await crypto.subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]);

  const iv = crypto.getRandomValues(new Uint8Array(12));
  const enc = new TextEncoder();
  const reqKey = await crypto.subtle.deriveKey({ name: "HKDF", hash: "SHA-256", salt: iv, info: enc.encode(`pf-crypto-req:${hs.kid}`) }, hkdf, { name: "AES-GCM", length: 256 }, false, ["encrypt"]);
  const resKey = await crypto.subtle.deriveKey({ name: "HKDF", hash: "SHA-256", salt: iv, info: enc.encode(`pf-crypto-res:${hs.kid}`) }, hkdf, { name: "AES-GCM", length: 256 }, false, ["decrypt"]);

  const inner = JSON.stringify({ method, path, body: bodyObj });
  const ct = await crypto.subtle.encrypt({ name: "AES-GCM", iv }, reqKey, enc.encode(inner));
  const epk = await crypto.subtle.exportKey("raw", cliKP.publicKey);
  const nonce = Array.from(crypto.getRandomValues(new Uint8Array(12)), (x) => x.toString(16).padStart(2, "0")).join("");

  const headers = { "Content-Type": "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;

  const res = await fetch("/api/crypto/tunnel", {
    method: "POST",
    headers,
    credentials: "same-origin",
    body: JSON.stringify({ v: 1, mode: "ecdh", kid: hs.kid, epk: bytesToB64(epk), iv: bytesToB64(iv), ct: bytesToB64(ct), ts: hs.serverTime, nonce }),
  });
  const env = await res.json();
  if (!res.ok) throw new Error(env.error || `HTTP ${res.status}`);
  const plain = await crypto.subtle.decrypt({ name: "AES-GCM", iv: b64ToBytes(env.iv) }, resKey, b64ToBytes(env.ct));
  return JSON.parse(new TextDecoder().decode(plain)); // { status, headers, body }
}</pre>

        <pre
          v-else
          class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto"
        >// Go 微服务进程内双向加解密中间件（南北向对外强制密文 × 东西向内网明文零损耗）：
import "github.com/platfarmai/sdk/go/pfcrypto"

r := gin.New()
r.Use(pfcrypto.Middleware(pfcrypto.Config{
    Secret:                    os.Getenv("CHANNEL_PSK_SECRET"),
    KID:                       "orders-v1",
    MaxSkewSeconds:            300,
    RequireExternalEncryption: true,  // 公网外部调用（经网关 X-Forwarded-*）强制密文+防重放
    AlwaysEncryptResponse:     true,  // 内网东西向直连或 service JWT 自动明文直通，零加解密损耗！
    ExemptPaths:               []string{"/api/orders/console"},
}))</pre>
      </div>
    </div>
  </div>
</template>
