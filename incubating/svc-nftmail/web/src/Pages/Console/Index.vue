<script setup>
import { computed, onMounted, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  identities: { type: Array, default: () => [] },
  collections: { type: Array, default: () => [] },
  policies: { type: Array, default: () => [] },
  walletMessages: { type: Array, default: () => [] },
  sentMessages: { type: Array, default: () => [] },
});

const KEYVAULT_STORAGE_KEY = "pf_nftmail_keyvault_v1";
const HKDF_INFO_BYTES = new TextEncoder().encode("platfarm-nftmail-e2ee-v1");

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("inbox");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

// ── Local Non-Custodial WebCrypto P-256 KeyVault ────────────────────

const localVault = ref([]);
const importVaultJson = ref("");

function loadLocalVault() {
  if (typeof window === "undefined") return;
  try {
    const raw = window.localStorage.getItem(KEYVAULT_STORAGE_KEY);
    localVault.value = raw ? JSON.parse(raw) : [];
  } catch {
    localVault.value = [];
  }
}

function saveLocalVault() {
  if (typeof window === "undefined") return;
  window.localStorage.setItem(KEYVAULT_STORAGE_KEY, JSON.stringify(localVault.value));
}

function bytesToBase64(bytes) {
  let binary = "";
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  for (let i = 0; i < u8.length; i++) {
    binary += String.fromCharCode(u8[i]);
  }
  return btoa(binary);
}

function base64ToBytes(b64) {
  const clean = String(b64 || "").trim().replace(/-/g, "+").replace(/_/g, "/");
  const pad = clean.length % 4 === 0 ? clean : clean + "=".repeat(4 - (clean.length % 4));
  const bin = atob(pad);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

function bytesToHex(bytes) {
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  return Array.from(u8)
    .map((b) => b.toString(16).padStart(2, "0"))
    .join("");
}

function hexToBytes(hexStr) {
  const clean = String(hexStr || "").trim().replace(/^0x/i, "");
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

async function sha256Hex(str) {
  const buf = await window.crypto.subtle.digest("SHA-256", new TextEncoder().encode(str));
  return bytesToHex(buf);
}

async function generateLocalP256KeyPair(label) {
  const kp = await window.crypto.subtle.generateKey(
    { name: "ECDH", namedCurve: "P-256" },
    true,
    ["deriveBits"]
  );
  const spkiBuf = await window.crypto.subtle.exportKey("spki", kp.publicKey);
  const pkcs8Buf = await window.crypto.subtle.exportKey("pkcs8", kp.privateKey);
  const entry = {
    id: `key_${Date.now().toString(36)}`,
    label: label || "Web3 E2EE Key",
    pubSPKI: bytesToBase64(spkiBuf),
    privPKCS8: bytesToBase64(pkcs8Buf),
    createdAt: new Date().toISOString(),
  };
  localVault.value = [entry, ...localVault.value.filter((k) => k.pubSPKI !== entry.pubSPKI)];
  saveLocalVault();
  return entry;
}

async function sealWebCryptoEnvelope(recipientPubSPKI, plaintext) {
  const recipientPub = await window.crypto.subtle.importKey(
    "spki",
    base64ToBytes(recipientPubSPKI),
    { name: "ECDH", namedCurve: "P-256" },
    false,
    []
  );
  const ephKP = await window.crypto.subtle.generateKey(
    { name: "ECDH", namedCurve: "P-256" },
    true,
    ["deriveBits"]
  );
  const ephPubSPKI = bytesToBase64(await window.crypto.subtle.exportKey("spki", ephKP.publicKey));
  const iv = window.crypto.getRandomValues(new Uint8Array(12));
  const sharedBits = await window.crypto.subtle.deriveBits(
    { name: "ECDH", public: recipientPub },
    ephKP.privateKey,
    256
  );
  const hkdfKey = await window.crypto.subtle.importKey("raw", sharedBits, "HKDF", false, ["deriveKey"]);
  const aesKey = await window.crypto.subtle.deriveKey(
    { name: "HKDF", hash: "SHA-256", salt: iv, info: HKDF_INFO_BYTES },
    hkdfKey,
    { name: "AES-GCM", length: 256 },
    false,
    ["encrypt"]
  );
  const ctBuf = await window.crypto.subtle.encrypt(
    { name: "AES-GCM", iv },
    aesKey,
    new TextEncoder().encode(plaintext)
  );
  return {
    ephemeralPubKey: ephPubSPKI,
    ivHex: bytesToHex(iv),
    ciphertext: bytesToBase64(ctBuf),
  };
}

async function openWebCryptoEnvelopeWithKey(privPKCS8, ephemeralPubSPKI, ivHex, ciphertextB64) {
  const privKey = await window.crypto.subtle.importKey(
    "pkcs8",
    base64ToBytes(privPKCS8),
    { name: "ECDH", namedCurve: "P-256" },
    false,
    ["deriveBits"]
  );
  const ephPub = await window.crypto.subtle.importKey(
    "spki",
    base64ToBytes(ephemeralPubSPKI),
    { name: "ECDH", namedCurve: "P-256" },
    false,
    []
  );
  const iv = hexToBytes(ivHex);
  const ctBytes = base64ToBytes(ciphertextB64);
  const sharedBits = await window.crypto.subtle.deriveBits(
    { name: "ECDH", public: ephPub },
    privKey,
    256
  );
  const hkdfKey = await window.crypto.subtle.importKey("raw", sharedBits, "HKDF", false, ["deriveKey"]);
  const aesKey = await window.crypto.subtle.deriveKey(
    { name: "HKDF", hash: "SHA-256", salt: iv, info: HKDF_INFO_BYTES },
    hkdfKey,
    { name: "AES-GCM", length: 256 },
    false,
    ["decrypt"]
  );
  const plainBuf = await window.crypto.subtle.decrypt({ name: "AES-GCM", iv }, aesKey, ctBytes);
  return new TextDecoder().decode(plainBuf);
}

// ── UI Helpers ──────────────────────────────────────────────────────

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 4500);
}

function shorten(s, head = 8, tail = 6) {
  if (!s) return "-";
  const str = String(s);
  if (str.length <= head + tail + 3) return str;
  return `${str.slice(0, head)}...${str.slice(-tail)}`;
}

function formatTime(val) {
  if (!val) return "-";
  const d = new Date(val);
  if (Number.isNaN(d.getTime())) return String(val);
  return d.toLocaleString("zh-CN", { hour12: false });
}

function reloadAll() {
  router.reload({
    only: ["identities", "collections", "policies", "walletMessages", "sentMessages"],
  });
}

onMounted(() => {
  loadLocalVault();
  if (props.identities?.length > 0 && !composeForm.fromWallet) {
    composeForm.fromWallet = props.identities[0].walletAddress;
  }
});

// ── Tab 1: Dynamic Asset & Wallet Inbox ─────────────────────────────

const inboxView = reactive({
  source: "wallet", // "wallet" | "nft" | "sent"
  walletFilter: "",
  nftHandle: "bayc-8888",
  folder: "",
  liveMessages: null,
  liveOwner: "",
  selectedMsg: null,
  decryptedText: "",
  decryptStatus: "",
  manualPrivKey: "",
});

const displayedMessages = computed(() => {
  if (inboxView.source === "sent") {
    return props.sentMessages || [];
  }
  if (inboxView.liveMessages !== null) {
    return inboxView.liveMessages;
  }
  return props.walletMessages || [];
});

async function fetchInboxMessages() {
  if (inboxView.source === "sent") {
    reloadAll();
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  inboxView.selectedMsg = null;
  try {
    const q = new URLSearchParams();
    if (inboxView.folder) q.set("folder", inboxView.folder);
    if (inboxView.source === "nft") {
      const h = inboxView.nftHandle.trim();
      if (!h) throw new Error("请输入 NFT 资产句柄（如 bayc-8888 或 bayc#8888）");
      q.set("nft_handle", h);
    } else if (inboxView.walletFilter) {
      q.set("wallet", inboxView.walletFilter);
    }
    const res = await fetch(`/api/nftmail/messages?${q.toString()}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) {
      throw new Error(
        data.liveOwner
          ? `${data.error}（链上当前持有者：${data.liveOwner}）`
          : data.error || `HTTP ${res.status}`
      );
    }
    inboxView.liveMessages = data.messages || [];
    inboxView.liveOwner = data.liveOwner || "";
    if (inboxView.source === "nft") {
      flashOk(`链上实时核验通过（Owner: ${shorten(inboxView.liveOwner)}），共 ${inboxView.liveMessages.length} 封信件`);
    }
  } catch (e) {
    inboxView.liveMessages = [];
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function openMessageDetail(msgSummary) {
  busy.value = true;
  errorMsg.value = "";
  inboxView.decryptedText = "";
  inboxView.decryptStatus = "";
  try {
    const res = await fetch(`/api/nftmail/messages/${encodeURIComponent(msgSummary.id)}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    inboxView.selectedMsg = data.message;
    if (data.liveOwner) inboxView.liveOwner = data.liveOwner;

    if (inboxView.selectedMsg.encryptionMode === "plaintext") {
      inboxView.decryptedText = inboxView.selectedMsg.ciphertext;
      inboxView.decryptStatus = "plaintext";
    } else {
      await tryLocalDecrypt();
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function tryLocalDecrypt() {
  const m = inboxView.selectedMsg;
  if (!m) return;
  if (m.encryptionMode === "plaintext") {
    inboxView.decryptedText = m.ciphertext;
    inboxView.decryptStatus = "plaintext";
    return;
  }
  const candidates = [];
  if (inboxView.manualPrivKey.trim()) {
    candidates.push({ label: "手动输入私钥", privPKCS8: inboxView.manualPrivKey.trim() });
  }
  for (const k of localVault.value) {
    candidates.push(k);
  }
  if (candidates.length === 0) {
    inboxView.decryptStatus = "no_key";
    return;
  }
  for (const item of candidates) {
    try {
      const plain = await openWebCryptoEnvelopeWithKey(
        item.privPKCS8,
        m.ephemeralPubKey,
        m.ivHex,
        m.ciphertext
      );
      inboxView.decryptedText = plain;
      inboxView.decryptStatus = `ok:${item.label}`;
      return;
    } catch {
      // Try next local key
    }
  }
  inboxView.decryptStatus = "failed";
}

async function acceptMessage(msg) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/nftmail/messages/${encodeURIComponent(msg.id)}/accept`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    inboxView.selectedMsg = data.message;
    flashOk("已认可信件并将质押邮资全额退还发件人");
    await fetchInboxMessages();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function markSpamMessage(msg) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/nftmail/messages/${encodeURIComponent(msg.id)}/spam`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    inboxView.selectedMsg = data.message;
    flashOk("已标记垃圾信件并罚没陌生人质押邮资");
    await fetchInboxMessages();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Compose & Browser-Local E2EE Encryption ──────────────────

const composeForm = reactive({
  fromWallet: "",
  to: "",
  subject: "",
  body: "",
  encryptionMode: "e2ee_p256_aesgcm",
  personalLocked: false,
  offloadToS3: false,
  signWithWallet: false,
  lookupResult: null,
});

async function lookupRecipientKey() {
  const handle = composeForm.to.trim();
  if (!handle) {
    errorMsg.value = "请先输入收件人地址、ENS 域名或 NFT 资产句柄（如 bayc-8888）";
    return null;
  }
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/nftmail/public/keys/${encodeURIComponent(handle)}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    composeForm.lookupResult = data;
    if (!data.hasEncryptionKey && composeForm.encryptionMode === "e2ee_p256_aesgcm") {
      notice.value = "提示：该收件地址尚未登记 P-256 加密公钥，请通知对方上传公钥或改用明文模式";
    }
    return data;
  } catch (e) {
    composeForm.lookupResult = null;
    errorMsg.value = e.message || String(e);
    return null;
  }
}

async function maybeSignMailWithBrowserWallet(fromWallet, toHandle, subject, ciphertextStr) {
  const bodyHash = await sha256Hex(ciphertextStr);
  const signedPayload = `PlatFarm NFTMail Dispatch\nFrom: ${fromWallet}\nTo: ${toHandle}\nSubject: ${subject}\nBodySHA256: ${bodyHash}`;

  if (fromWallet.startsWith("0x")) {
    if (!window.ethereum) throw new Error("未检测到浏览器 EVM 钱包插件 (MetaMask / Rabby)");
    await window.ethereum.request({ method: "eth_requestAccounts" });
    const sig = await window.ethereum.request({
      method: "personal_sign",
      params: [signedPayload, fromWallet],
    });
    return { senderSignature: sig, signedPayload };
  }
  if (!window.solana?.signMessage) {
    throw new Error("未检测到浏览器 Solana 钱包插件 (Phantom)");
  }
  await window.solana.connect();
  const res = await window.solana.signMessage(new TextEncoder().encode(signedPayload), "utf8");
  const sigBytes = res.signature || res;
  return { senderSignature: "0x" + bytesToHex(sigBytes), signedPayload };
}

async function sendComposedMail() {
  if (!composeForm.to.trim()) {
    errorMsg.value = "请填写收件人地址或 NFT 资产句柄";
    return;
  }
  if (!composeForm.body.trim()) {
    errorMsg.value = "请填写信件正文内容";
    return;
  }

  busy.value = true;
  errorMsg.value = "";
  try {
    const fromWallet =
      composeForm.fromWallet || props.identities?.[0]?.walletAddress || "";
    if (!fromWallet) {
      throw new Error("请先在「钱包身份与 E2EE 密钥」页绑定至少一个发件钱包地址");
    }

    let payload = {
      fromWallet,
      to: composeForm.to.trim(),
      subject: composeForm.subject.trim() || "(Encrypted Web3 Mail)",
      encryptionMode: composeForm.encryptionMode,
      personalLocked: Boolean(composeForm.personalLocked),
      offloadToS3: Boolean(composeForm.offloadToS3),
    };

    let ciphertextForSig = composeForm.body;
    if (composeForm.encryptionMode === "e2ee_p256_aesgcm") {
      const info = composeForm.lookupResult || (await lookupRecipientKey());
      if (!info || !info.encPublicKey) {
        throw new Error("收件人尚未上传 E2EE P-256 加密公钥，无法在浏览器端完成端到端加密");
      }
      const env = await sealWebCryptoEnvelope(info.encPublicKey, composeForm.body);
      payload.ephemeralPubKey = env.ephemeralPubKey;
      payload.ivHex = env.ivHex;
      payload.ciphertext = env.ciphertext;
      ciphertextForSig = env.ciphertext;
    } else {
      payload.plaintext = composeForm.body;
    }

    if (composeForm.signWithWallet) {
      const sigData = await maybeSignMailWithBrowserWallet(
        fromWallet,
        payload.to,
        payload.subject,
        ciphertextForSig
      );
      payload.senderSignature = sigData.senderSignature;
      payload.signedPayload = sigData.signedPayload;
    }

    const res = await fetch("/api/nftmail/messages/send", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) {
      throw new Error(data.message || data.error || `HTTP ${res.status}`);
    }
    const m = data.message;
    flashOk(
      `发送成功（UID: ${m.messageUid}，投递箱：${m.folder}，邮资状态：${m.postageStatus}）`
    );
    composeForm.subject = "";
    composeForm.body = "";
    composeForm.lookupResult = null;
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Wallet Binding, Local KeyPair & NFT Collection Slugs ─────

const identityForm = reactive({
  walletAddress: "",
  chainFamily: "evm",
  ensName: "",
  encPublicKey: "",
  verifySignature: false,
});

const collectionForm = reactive({
  slug: "",
  name: "",
  chain: "ethereum",
  contractAddress: "",
  tokenStandard: "erc721",
  description: "",
});

async function connectInjectedWallet(kind) {
  errorMsg.value = "";
  try {
    if (kind === "evm") {
      if (!window.ethereum) throw new Error("未检测到浏览器 EVM 钱包 (MetaMask / OKX / Rabby)");
      const accounts = await window.ethereum.request({ method: "eth_requestAccounts" });
      if (accounts?.[0]) {
        identityForm.walletAddress = accounts[0];
        identityForm.chainFamily = "evm";
      }
    } else {
      if (!window.solana) throw new Error("未检测到浏览器 Solana 钱包 (Phantom)");
      const resp = await window.solana.connect();
      identityForm.walletAddress = resp.publicKey.toString();
      identityForm.chainFamily = "solana";
    }
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function generateAndFillKeyPair() {
  errorMsg.value = "";
  try {
    const label = identityForm.walletAddress
      ? `Wallet ${shorten(identityForm.walletAddress)}`
      : `Vault Key ${new Date().toLocaleTimeString("zh-CN", { hour12: false })}`;
    const entry = await generateLocalP256KeyPair(label);
    identityForm.encPublicKey = entry.pubSPKI;
    flashOk("已在浏览器本地生成 P-256 密钥对（私钥仅保存在当前浏览器 LocalStorage）");
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function bindIdentitySubmit() {
  const addr = identityForm.walletAddress.trim();
  if (!addr) {
    errorMsg.value = "请输入或连接 EVM / Solana 钱包地址";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    let pubKey = identityForm.encPublicKey.trim();
    if (!pubKey) {
      const generated = await generateLocalP256KeyPair(`Wallet ${shorten(addr)}`);
      pubKey = generated.pubSPKI;
      identityForm.encPublicKey = pubKey;
    }

    const reqBody = {
      walletAddress: addr,
      chainFamily: identityForm.chainFamily,
      ensName: identityForm.ensName.trim(),
      encPublicKey: pubKey,
    };

    if (identityForm.verifySignature) {
      const chRes = await fetch("/api/nftmail/identities/challenge", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({
          walletAddress: addr,
          chainFamily: identityForm.chainFamily,
        }),
      });
      const chData = await chRes.json();
      if (!chRes.ok) throw new Error(chData.error || "挑战获取失败");
      reqBody.nonce = chData.nonce;
      reqBody.signedMessage = chData.message;

      if (chData.chainFamily === "evm") {
        if (!window.ethereum) throw new Error("签名需要浏览器 EVM 钱包插件");
        await window.ethereum.request({ method: "eth_requestAccounts" });
        reqBody.signature = await window.ethereum.request({
          method: "personal_sign",
          params: [chData.message, addr],
        });
      } else {
        if (!window.solana?.signMessage) throw new Error("签名需要浏览器 Solana 钱包插件");
        await window.solana.connect();
        const s = await window.solana.signMessage(new TextEncoder().encode(chData.message), "utf8");
        reqBody.signature = "0x" + bytesToHex(s.signature || s);
      }
    }

    const res = await fetch("/api/nftmail/identities", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(reqBody),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已绑定钱包身份 ${shorten(data.identity.walletAddress)} 并同步 E2EE 公钥`);
    if (!composeForm.fromWallet) composeForm.fromWallet = data.identity.walletAddress;
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removeIdentity(id) {
  if (!confirm("确定解绑该钱包地址吗？")) return;
  busy.value = true;
  try {
    const res = await fetch(`/api/nftmail/identities/${id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    if (!res.ok) {
      const d = await res.json();
      throw new Error(d.error || `HTTP ${res.status}`);
    }
    flashOk("已解绑钱包身份");
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function exportLocalVault() {
  const json = JSON.stringify(localVault.value, null, 2);
  try {
    await navigator.clipboard.writeText(json);
    flashOk("已复制本地非托管密钥保险箱 JSON 到剪贴板，请妥善离线备份");
  } catch {
    importVaultJson.value = json;
    flashOk("已在下方文本框生成密钥备份 JSON");
  }
}

function importLocalVaultSubmit() {
  try {
    const parsed = JSON.parse(importVaultJson.value.trim());
    const arr = Array.isArray(parsed) ? parsed : [parsed];
    for (const item of arr) {
      if (item.pubSPKI && item.privPKCS8) {
        localVault.value = [
          {
            id: item.id || `key_${Date.now().toString(36)}`,
            label: item.label || "Imported E2EE Key",
            pubSPKI: item.pubSPKI,
            privPKCS8: item.privPKCS8,
            createdAt: item.createdAt || new Date().toISOString(),
          },
          ...localVault.value.filter((k) => k.pubSPKI !== item.pubSPKI),
        ];
      }
    }
    saveLocalVault();
    importVaultJson.value = "";
    flashOk("已导入本地 E2EE 私钥条目");
  } catch {
    errorMsg.value = "密钥 JSON 格式无效，请粘贴包含 pubSPKI 与 privPKCS8 的备份对象";
  }
}

async function saveCollection() {
  if (!collectionForm.slug.trim() || !collectionForm.contractAddress.trim()) {
    errorMsg.value = "请填写短域名标识（如 bayc）与链上合约地址";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/nftmail/collections", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(collectionForm),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存 NFT 集合短域名 ${data.collection.slug}（如 ${data.collection.slug}-8888@nftmail.local）`);
    collectionForm.slug = "";
    collectionForm.name = "";
    collectionForm.contractAddress = "";
    collectionForm.description = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteCollection(slug) {
  if (!confirm(`确定移除集合映射 ${slug} 吗？`)) return;
  busy.value = true;
  try {
    const res = await fetch(`/api/nftmail/collections/${encodeURIComponent(slug)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    if (!res.ok) {
      const d = await res.json();
      throw new Error(d.error || `HTTP ${res.status}`);
    }
    flashOk(`已删除集合 ${slug}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Token-Gated & Stranger Postage Anti-Spam Policies ────────

const policyForm = reactive({
  targetHandle: "",
  gateChain: "ethereum",
  gateContract: "",
  gateTokenStandard: "erc721",
  gateMinBalance: "1",
  strangerPostageCredits: 50,
  strictPostTransfer: true,
});

function editPolicy(pol) {
  policyForm.targetHandle = pol.targetHandle;
  policyForm.gateChain = pol.gateChain || "ethereum";
  policyForm.gateContract = pol.gateContract || "";
  policyForm.gateTokenStandard = pol.gateTokenStandard || "erc721";
  policyForm.gateMinBalance = pol.gateMinBalance || "1";
  policyForm.strangerPostageCredits = Number(pol.strangerPostageCredits || 0);
  policyForm.strictPostTransfer = Boolean(pol.strictPostTransfer);
  tab.value = "policies";
}

async function savePolicySubmit() {
  if (!policyForm.targetHandle.trim()) {
    errorMsg.value = "请填写受保护的目标钱包地址或 NFT 句柄（如 bayc#8888）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/nftmail/policies", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        targetHandle: policyForm.targetHandle.trim(),
        gateChain: policyForm.gateChain,
        gateContract: policyForm.gateContract.trim(),
        gateTokenStandard: policyForm.gateTokenStandard,
        gateMinBalance: String(policyForm.gateMinBalance || "1"),
        strangerPostageCredits: Number(policyForm.strangerPostageCredits) || 0,
        strictPostTransfer: Boolean(policyForm.strictPostTransfer),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存门禁与微额邮资规则：${data.policy.targetHandle}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function removePolicy(id) {
  if (!confirm("确定移除该门禁规则吗？")) return;
  busy.value = true;
  try {
    const res = await fetch(`/api/nftmail/policies/${id}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    if (!res.ok) {
      const d = await res.json();
      throw new Error(d.error || `HTTP ${res.status}`);
    }
    flashOk("已移除门禁规则");
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div class="min-h-screen flex flex-col">
    <pf-topbar title="NFT 身份动态路由与端到端加密邮箱 · svc-nftmail">
      <div class="flex items-center gap-2">
        <pf-badge tone="ok">100% Non-Custodial E2EE</pf-badge>
        <pf-badge tone="info">
          {{ auth?.username || "user" }} · 租户 #{{ auth?.tenantId || 1 }}
        </pf-badge>
        <pf-button size="sm" @click="reloadAll">刷新状态</pf-button>
      </div>
    </pf-topbar>

    <main class="p-4 max-w-[1280px] w-full mx-auto flex flex-col gap-4">
      <pf-alert v-if="notice" tone="ok">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- Navigation Tabs -->
      <div class="pf-toolbar flex-wrap">
        <pf-button
          :variant="tab === 'inbox' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'inbox'"
        >
          1. 动态资产收件箱 ({{ walletMessages.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'compose' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'compose'"
        >
          2. 撰写加密信件
        </pf-button>
        <pf-button
          :variant="tab === 'identities' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'identities'"
        >
          3. 钱包身份与本地 E2EE 密钥 ({{ identities.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'policies' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'policies'"
        >
          4. Token-Gated 持仓与邮资门禁 ({{ policies.length }})
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 动态资产收件箱                                           -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'inbox'" class="grid grid-cols-1 lg:grid-cols-12 gap-4">
        <div class="lg:col-span-7 pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between flex-wrap gap-2">
            <div class="flex gap-2 flex-wrap">
              <pf-button
                size="sm"
                :variant="inboxView.source === 'wallet' ? 'primary' : 'default'"
                @click="
                  inboxView.source = 'wallet';
                  inboxView.liveMessages = null;
                "
              >
                个人钱包收件箱
              </pf-button>
              <pf-button
                size="sm"
                :variant="inboxView.source === 'nft' ? 'primary' : 'default'"
                @click="
                  inboxView.source = 'nft';
                  fetchInboxMessages();
                "
              >
                NFT 资产动态收件箱
              </pf-button>
              <pf-button
                size="sm"
                :variant="inboxView.source === 'sent' ? 'primary' : 'default'"
                @click="inboxView.source = 'sent'"
              >
                已发信件 ({{ sentMessages.length }})
              </pf-button>
            </div>

            <select
              v-if="inboxView.source !== 'sent'"
              v-model="inboxView.folder"
              class="border rounded px-2 py-1 text-[13px]"
              @change="fetchInboxMessages"
            >
              <option value="">收件箱 + 质押待审</option>
              <option value="inbox">仅正常收件箱 (inbox)</option>
              <option value="staked">仅质押待审 (staked)</option>
              <option value="spam">垃圾罚没箱 (spam)</option>
              <option value="all">全部信件 (all)</option>
            </select>
          </div>

          <!-- Dynamic NFT Handle Selector -->
          <div
            v-if="inboxView.source === 'nft'"
            class="flex items-end gap-2 flex-wrap bg-slate-50 p-3 rounded border"
          >
            <div class="pf-field flex-1 min-w-[220px]">
              <label>NFT 资产收件句柄（实时核验链上 ownerOf）</label>
              <input
                v-model="inboxView.nftHandle"
                placeholder="如 bayc-8888、bayc#8888 或 ethereum:0xBC4CA0...:8888"
                @keyup.enter="fetchInboxMessages"
              />
            </div>
            <pf-button variant="primary" size="sm" :disabled="busy" @click="fetchInboxMessages">
              实时验权并读取收件箱
            </pf-button>
            <pf-badge v-if="inboxView.liveOwner" tone="ok">
              当前链上持有者: {{ shorten(inboxView.liveOwner) }}
            </pf-badge>
          </div>

          <!-- Bound Wallet Filter -->
          <div v-else-if="inboxView.source === 'wallet'" class="flex items-center gap-2 flex-wrap">
            <span class="pf-muted text-[13px]">筛选绑定钱包：</span>
            <select
              v-model="inboxView.walletFilter"
              class="border rounded px-2 py-1 text-[13px]"
              @change="fetchInboxMessages"
            >
              <option value="">全部已绑定钱包 ({{ identities.length }})</option>
              <option v-for="id in identities" :key="id.id" :value="id.walletAddress">
                {{ id.displayAddress || id.walletAddress }} {{ id.ensName ? `(${id.ensName})` : "" }}
              </option>
            </select>
            <pf-button size="sm" :disabled="busy" @click="fetchInboxMessages">查询</pf-button>
          </div>

          <!-- Messages Table -->
          <table class="pf-table">
            <thead>
              <tr>
                <th>主题 / 收件目标</th>
                <th>发件钱包</th>
                <th>加密 / 邮资状态</th>
                <th>时间</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="m in displayedMessages"
                :key="m.id"
                class="cursor-pointer hover:bg-slate-50"
                @click="openMessageDetail(m)"
              >
                <td>
                  <div class="font-semibold text-[13px]">{{ m.subject }}</div>
                  <div class="pf-muted text-[12px]">
                    → {{ m.recipientHandle }}
                    <span v-if="m.recipientKind === 'nft'">[NFT]</span>
                  </div>
                </td>
                <td class="text-[12px] font-mono">{{ shorten(m.senderWallet) }}</td>
                <td>
                  <div class="flex gap-1 flex-wrap">
                    <pf-badge :tone="m.encryptionMode === 'e2ee_p256_aesgcm' ? 'ok' : 'warn'">
                      {{ m.encryptionMode === "e2ee_p256_aesgcm" ? "E2EE" : "Plain" }}
                    </pf-badge>
                    <pf-badge
                      :tone="
                        m.folder === 'inbox' ? 'info' : m.folder === 'staked' ? 'warn' : 'danger'
                      "
                    >
                      {{ m.folder }}
                    </pf-badge>
                    <pf-badge v-if="m.postageCredits > 0" tone="warn">
                      邮资 {{ m.postageCredits }} ({{ m.postageStatus }})
                    </pf-badge>
                    <pf-badge v-if="m.gatePassed" tone="ok">VIP 免邮</pf-badge>
                  </div>
                </td>
                <td class="text-[12px] pf-muted">{{ formatTime(m.createdAt) }}</td>
              </tr>
              <tr v-if="displayedMessages.length === 0">
                <td colspan="4" class="text-center pf-muted py-6">当前收件箱暂无信件</td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Message Reader & Browser-Local WebCrypto Decryptor -->
        <div class="lg:col-span-5 pf-card flex flex-col gap-3">
          <h3 class="m-0 text-[15px] font-semibold">信件内容与本地零知识解密</h3>
          <div v-if="!inboxView.selectedMsg" class="pf-muted text-[13px] py-8 text-center">
            点击左侧任意加密信件，在浏览器本地使用 P-256 私钥解密阅读
          </div>
          <div v-else class="flex flex-col gap-3">
            <div class="text-[13px] flex flex-col gap-1 border-b pb-2">
              <div class="font-bold text-[15px]">{{ inboxView.selectedMsg.subject }}</div>
              <div>
                <span class="pf-muted">发件钱包：</span>
                <code>{{ inboxView.selectedMsg.senderWallet }}</code>
              </div>
              <div>
                <span class="pf-muted">收件句柄：</span>
                <code>{{ inboxView.selectedMsg.recipientHandle }}</code>
                <pf-badge v-if="inboxView.selectedMsg.bodyFileId" tone="info" class="ml-2">
                  S3 密文 #{{ inboxView.selectedMsg.bodyFileId }}
                </pf-badge>
              </div>
              <div v-if="inboxView.selectedMsg.senderSignature" class="break-all text-[12px]">
                <pf-badge tone="ok">已附带钱包密码学签名</pf-badge>
                <span class="pf-muted ml-1">{{ shorten(inboxView.selectedMsg.senderSignature, 12, 10) }}</span>
              </div>
            </div>

            <!-- Postage Escrow Actions -->
            <div
              v-if="inboxView.source !== 'sent'"
              class="flex items-center justify-between gap-2 flex-wrap bg-slate-50 p-2 rounded border"
            >
              <div class="text-[12px]">
                当前目录：<strong>{{ inboxView.selectedMsg.folder }}</strong>
                <span v-if="inboxView.selectedMsg.postageCredits > 0">
                  · 质押 {{ inboxView.selectedMsg.postageCredits }} 积分 ({{
                    inboxView.selectedMsg.postageStatus
                  }})
                </span>
              </div>
              <div class="flex gap-2">
                <pf-button
                  size="sm"
                  variant="primary"
                  :disabled="busy || inboxView.selectedMsg.postageStatus === 'refunded'"
                  @click="acceptMessage(inboxView.selectedMsg)"
                >
                  认可并退还邮资
                </pf-button>
                <pf-button
                  size="sm"
                  variant="danger"
                  :disabled="busy || inboxView.selectedMsg.folder === 'spam'"
                  @click="markSpamMessage(inboxView.selectedMsg)"
                >
                  标记垃圾罚没邮资
                </pf-button>
              </div>
            </div>

            <!-- Decrypted Plaintext Output -->
            <div v-if="inboxView.decryptedText" class="p-3 rounded bg-emerald-50 border">
              <div class="text-[12px] font-semibold mb-1 text-emerald-800">
                🔓 浏览器本地解密正文（{{ inboxView.decryptStatus }}）：
              </div>
              <pre class="whitespace-pre-wrap text-[13px] m-0 font-sans">{{
                inboxView.decryptedText
              }}</pre>
            </div>
            <div v-else class="p-3 rounded bg-amber-50 border text-[12px] flex flex-col gap-2">
              <div>
                🔒 当前为 ECDH P-256 + AES-256-GCM 密文信封（服务端零知识，需匹配的本地私钥解密）。
              </div>
              <div class="pf-field">
                <label>临时粘贴 PKCS#8 Base64 私钥解密（如受让 NFT 资产保险箱密钥）</label>
                <input v-model="inboxView.manualPrivKey" placeholder="MIGHAgEAMBMGByqGSM49..." />
              </div>
              <pf-button size="sm" @click="tryLocalDecrypt">使用本地/输入私钥重新解密</pf-button>
            </div>

            <details class="text-[12px] pf-muted">
              <summary class="cursor-pointer">查看原始 E2EE 密码学信封参数</summary>
              <div class="mt-2 break-all font-mono bg-slate-50 p-2 rounded">
                <div>mode: {{ inboxView.selectedMsg.encryptionMode }}</div>
                <div>ephemeralPubKey: {{ inboxView.selectedMsg.ephemeralPubKey || "-" }}</div>
                <div>ivHex: {{ inboxView.selectedMsg.ivHex || "-" }}</div>
                <div>ciphertext: {{ shorten(inboxView.selectedMsg.ciphertext, 32, 24) }}</div>
              </div>
            </details>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 撰写加密信件                                             -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'compose'" class="pf-card">
        <h2 class="m-0 mb-3 text-[16px] font-semibold">
          撰写端到端加密 Web3 / NFT 邮件（浏览器本地 ECDH P-256 + AES-256-GCM 封装）
        </h2>
        <form class="pf-form flex flex-col gap-3" @submit.prevent="sendComposedMail">
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div class="pf-field">
              <label>发件钱包身份 (From Wallet)</label>
              <select v-model="composeForm.fromWallet">
                <option v-if="identities.length === 0" value="">
                  -- 请先在 Tab 3 绑定钱包身份 --
                </option>
                <option v-for="id in identities" :key="id.id" :value="id.walletAddress">
                  {{ id.displayAddress || id.walletAddress }}
                  {{ id.ensName ? `(${id.ensName})` : "" }}
                </option>
              </select>
            </div>

            <div class="pf-field">
              <label>收件地址 / ENS / NFT 资产句柄 (To)</label>
              <div class="flex gap-2">
                <input
                  v-model="composeForm.to"
                  class="flex-1"
                  placeholder="如 0x71C...、vitalik.eth 或 bayc-8888@nftmail.local"
                />
                <pf-button type="button" size="sm" @click="lookupRecipientKey">
                  解析公钥与门禁
                </pf-button>
              </div>
            </div>
          </div>

          <!-- Live Key & Policy Preview -->
          <div
            v-if="composeForm.lookupResult"
            class="p-3 rounded bg-slate-50 border text-[13px] flex flex-col gap-1"
          >
            <div class="flex items-center gap-2 flex-wrap">
              <strong>句柄解析成功：</strong>
              <code>{{ composeForm.lookupResult.canonicalHandle }}</code>
              <pf-badge tone="info">{{ composeForm.lookupResult.recipientKind }}</pf-badge>
              <span v-if="composeForm.lookupResult.resolvedWallet">
                实时目标钱包: <code>{{ composeForm.lookupResult.resolvedWallet }}</code>
              </span>
              <pf-badge :tone="composeForm.lookupResult.hasEncryptionKey ? 'ok' : 'warn'">
                {{
                  composeForm.lookupResult.hasEncryptionKey
                    ? "已就绪 P-256 E2EE 公钥"
                    : "未登记加密公钥"
                }}
              </pf-badge>
            </div>
            <div v-if="composeForm.lookupResult.policy" class="text-[12px] pf-muted">
              门禁策略：
              <span v-if="composeForm.lookupResult.policy.gateContract">
                持仓免邮合约
                <code>
                  {{ composeForm.lookupResult.policy.gateChain }}:{{
                    composeForm.lookupResult.policy.gateContract
                  }}
                </code>
                (&gt;= {{ composeForm.lookupResult.policy.gateMinBalance }})；
              </span>
              陌生人质押邮资：
              <strong>{{ composeForm.lookupResult.policy.strangerPostageCredits }}</strong> 积分（认可即全额退还）
            </div>
          </div>

          <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
            <div class="pf-field md:col-span-2">
              <label>邮件主题 (Subject)</label>
              <input v-model="composeForm.subject" placeholder="如 Acquisition Offer for BAYC #8888" />
            </div>
            <div class="pf-field">
              <label>加密模式</label>
              <select v-model="composeForm.encryptionMode">
                <option value="e2ee_p256_aesgcm">
                  浏览器端 E2EE (ECDH P-256 + AES-256-GCM)
                </option>
                <option value="plaintext">明文信封 (Plaintext)</option>
              </select>
            </div>
          </div>

          <div class="pf-field">
            <label>信件正文（E2EE 模式下仅在浏览器内加密，服务端永不接触明文）</label>
            <textarea
              v-model="composeForm.body"
              rows="5"
              placeholder="输入加密邮件正文..."
            ></textarea>
          </div>

          <div class="flex items-center justify-between flex-wrap gap-3">
            <div class="flex items-center gap-4 flex-wrap text-[13px]">
              <label class="flex items-center gap-1 cursor-pointer">
                <input v-model="composeForm.signWithWallet" type="checkbox" />
                唤起浏览器钱包附加 EIP-191 / Ed25519 发件签名
              </label>
              <label class="flex items-center gap-1 cursor-pointer">
                <input v-model="composeForm.personalLocked" type="checkbox" />
                锁定当前持有人（NFT 转手后对新买家隐藏）
              </label>
              <label class="flex items-center gap-1 cursor-pointer">
                <input v-model="composeForm.offloadToS3" type="checkbox" />
                强制卸载密文至 svc-file (S3/MinIO)
              </label>
            </div>
            <pf-button type="submit" variant="primary" :disabled="busy">
              本地加密并投递邮件
            </pf-button>
          </div>
        </form>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 钱包身份绑定、本地密钥对与集合短域名                         -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'identities'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
          <!-- Bind Wallet & Upload E2EE Public Key -->
          <div class="pf-card flex flex-col gap-3">
            <div class="flex items-center justify-between flex-wrap gap-2">
              <h2 class="m-0 text-[16px] font-semibold">绑定 Web3 钱包与上传 E2EE 公钥</h2>
              <div class="flex gap-2">
                <pf-button size="sm" @click="connectInjectedWallet('evm')">连接 EVM 钱包</pf-button>
                <pf-button size="sm" @click="connectInjectedWallet('solana')">
                  连接 Solana 钱包
                </pf-button>
              </div>
            </div>

            <form class="pf-form flex flex-col gap-3" @submit.prevent="bindIdentitySubmit">
              <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
                <div class="pf-field md:col-span-2">
                  <label>钱包地址 (0x... 或 Solana Base58)</label>
                  <input v-model="identityForm.walletAddress" placeholder="0x71C... 或 Base58 公钥" />
                </div>
                <div class="pf-field">
                  <label>链族 (Chain Family)</label>
                  <select v-model="identityForm.chainFamily">
                    <option value="evm">EVM (Ethereum/Base/Polygon)</option>
                    <option value="solana">Solana (Ed25519)</option>
                  </select>
                </div>
              </div>

              <div class="pf-field">
                <label>关联 ENS / SNS 域名（可选，如 alice.eth）</label>
                <input v-model="identityForm.ensName" placeholder="可选，如 vitalik.eth" />
              </div>

              <div class="pf-field">
                <div class="flex items-center justify-between">
                  <label>E2EE P-256 加密公钥 (SPKI Base64)</label>
                  <pf-button type="button" size="sm" @click="generateAndFillKeyPair">
                    浏览器本地生成 P-256 密钥对
                  </pf-button>
                </div>
                <textarea
                  v-model="identityForm.encPublicKey"
                  rows="2"
                  placeholder="留空保存时将自动在浏览器本地生成 P-256 公私钥对并仅上传公钥"
                ></textarea>
              </div>

              <div class="flex items-center justify-between flex-wrap gap-2">
                <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                  <input v-model="identityForm.verifySignature" type="checkbox" />
                  启用挑战消息签名核验 (verified_via = signature)
                </label>
                <pf-button type="submit" variant="primary" :disabled="busy">
                  绑定钱包并同步公钥
                </pf-button>
              </div>
            </form>

            <!-- Bound Wallets Table -->
            <table class="pf-table mt-2">
              <thead>
                <tr>
                  <th>钱包地址 / ENS</th>
                  <th>链</th>
                  <th>核验 / E2EE 公钥</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="id in identities" :key="id.id">
                  <td>
                    <div class="font-mono text-[12px]">{{ id.displayAddress || id.walletAddress }}</div>
                    <div v-if="id.ensName" class="pf-muted text-[12px]">{{ id.ensName }}</div>
                  </td>
                  <td><pf-badge tone="info">{{ id.chainFamily }}</pf-badge></td>
                  <td>
                    <pf-badge :tone="id.encPublicKey ? 'ok' : 'warn'">
                      {{ id.encPublicKey ? "P-256 已登记" : "无公钥" }}
                    </pf-badge>
                    <span class="pf-muted text-[12px] ml-1">({{ id.verifiedVia }})</span>
                  </td>
                  <td>
                    <pf-button size="sm" variant="danger" @click="removeIdentity(id.id)">
                      解绑
                    </pf-button>
                  </td>
                </tr>
                <tr v-if="identities.length === 0">
                  <td colspan="4" class="text-center pf-muted py-4">尚未绑定任何 Web3 钱包</td>
                </tr>
              </tbody>
            </table>
          </div>

          <!-- Browser Local KeyVault & NFT Collection Slugs -->
          <div class="flex flex-col gap-4">
            <div class="pf-card flex flex-col gap-3">
              <div class="flex items-center justify-between">
                <h2 class="m-0 text-[16px] font-semibold">
                  浏览器本地非托管密钥保险箱 ({{ localVault.length }})
                </h2>
                <pf-button size="sm" @click="exportLocalVault">导出备份 JSON</pf-button>
              </div>
              <div class="pf-muted text-[12px]">
                私钥严格保存在当前浏览器 <code>localStorage</code>，绝不上传至任何服务器。交易转让 NFT 资产邮箱时可导出对应资产密钥交付买方。
              </div>
              <div v-if="localVault.length > 0" class="flex flex-col gap-1 max-h-[160px] overflow-auto">
                <div
                  v-for="k in localVault"
                  :key="k.id"
                  class="flex items-center justify-between text-[12px] bg-slate-50 p-2 rounded border"
                >
                  <div>
                    <strong>{{ k.label }}</strong>
                    <div class="font-mono pf-muted">Pub: {{ shorten(k.pubSPKI, 18, 12) }}</div>
                  </div>
                  <pf-button
                    size="sm"
                    @click="
                      identityForm.encPublicKey = k.pubSPKI;
                      flashOk('已填入公钥，可点击绑定同步至钱包');
                    "
                  >
                    设为当前公钥
                  </pf-button>
                </div>
              </div>
              <div class="flex gap-2">
                <input
                  v-model="importVaultJson"
                  class="flex-1 border rounded px-2 py-1 text-[12px]"
                  placeholder="粘贴备份的密钥 JSON 进行恢复或导入..."
                />
                <pf-button size="sm" @click="importLocalVaultSubmit">导入私钥</pf-button>
              </div>
            </div>

            <!-- NFT Collection Domain Mappings -->
            <div class="pf-card flex flex-col gap-3">
              <h2 class="m-0 text-[16px] font-semibold">
                NFT 集合短域名注册表 ({{ collections.length }})
              </h2>
              <form v-if="isAdmin" class="pf-form flex flex-col gap-2" @submit.prevent="saveCollection">
                <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
                  <div class="pf-field">
                    <label>短域名标识 (slug)</label>
                    <input v-model="collectionForm.slug" placeholder="如 bayc / azuki" />
                  </div>
                  <div class="pf-field">
                    <label>集合名称</label>
                    <input v-model="collectionForm.name" placeholder="Bored Ape Yacht Club" />
                  </div>
                  <div class="pf-field">
                    <label>所属链 / 标准</label>
                    <div class="flex gap-1">
                      <select v-model="collectionForm.chain">
                        <option value="ethereum">ethereum</option>
                        <option value="base">base</option>
                        <option value="polygon">polygon</option>
                        <option value="solana">solana</option>
                      </select>
                      <select v-model="collectionForm.tokenStandard">
                        <option value="erc721">erc721</option>
                        <option value="spl">spl</option>
                      </select>
                    </div>
                  </div>
                </div>
                <div class="flex gap-2 items-end">
                  <div class="pf-field flex-1">
                    <label>NFT 合约地址 / Mint 地址</label>
                    <input
                      v-model="collectionForm.contractAddress"
                      placeholder="0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
                    />
                  </div>
                  <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
                    注册集合短域名
                  </pf-button>
                </div>
              </form>

              <table class="pf-table">
                <thead>
                  <tr>
                    <th>短域名示例</th>
                    <th>链 / 标准</th>
                    <th>合约地址</th>
                    <th v-if="isAdmin">操作</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="col in collections" :key="col.id">
                    <td>
                      <strong>{{ col.slug }}#8888</strong>
                      <div class="pf-muted text-[12px]">{{ col.name }}</div>
                    </td>
                    <td>
                      <pf-badge tone="info">{{ col.chain }} / {{ col.tokenStandard }}</pf-badge>
                    </td>
                    <td class="font-mono text-[12px]">{{ shorten(col.contractAddress, 10, 8) }}</td>
                    <td v-if="isAdmin">
                      <pf-button size="sm" variant="danger" @click="deleteCollection(col.slug)">
                        删除
                      </pf-button>
                    </td>
                  </tr>
                  <tr v-if="collections.length === 0">
                    <td :colspan="isAdmin ? 4 : 3" class="text-center pf-muted py-4">
                      暂未注册 NFT 集合短域名
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: Token-Gated 持仓白名单与陌生人质押邮资门禁配置               -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'policies'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-3 text-[16px] font-semibold">
            配置 Token-Gated 持仓免邮白名单与陌生人微额质押防垃圾策略
          </h2>
          <form class="pf-form flex flex-col gap-3" @submit.prevent="savePolicySubmit">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>受保护收件目标 (已绑定钱包或持有的 NFT 句柄)</label>
                <input
                  v-model="policyForm.targetHandle"
                  placeholder="如 0x71C... 或 bayc-8888 / bayc#8888"
                />
              </div>
              <div class="pf-field">
                <label>免邮持仓验资链 (Gate Chain)</label>
                <select v-model="policyForm.gateChain">
                  <option value="ethereum">ethereum</option>
                  <option value="base">base</option>
                  <option value="polygon">polygon</option>
                  <option value="solana">solana</option>
                </select>
              </div>
              <div class="pf-field">
                <label>免邮持仓代币标准</label>
                <select v-model="policyForm.gateTokenStandard">
                  <option value="erc721">ERC-721 NFT</option>
                  <option value="erc20">ERC-20 Token</option>
                  <option value="spl">Solana SPL</option>
                </select>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>Token-Gate 合约地址（留空表示不启用链上持仓白名单）</label>
                <input
                  v-model="policyForm.gateContract"
                  placeholder="0xBC4CA0EdA7647A8aB7C2061c2E118A18a936f13D"
                />
              </div>
              <div class="pf-field">
                <label>最低持仓数量门槛 (Gate Min Balance)</label>
                <input v-model="policyForm.gateMinBalance" placeholder="1" />
              </div>
              <div class="pf-field">
                <label>陌生人质押邮资积分 (0 = 拒绝未达标陌生人 / 无门槛)</label>
                <input v-model.number="policyForm.strangerPostageCredits" type="number" min="0" />
              </div>
            </div>

            <div class="flex items-center justify-between flex-wrap gap-2">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="policyForm.strictPostTransfer" type="checkbox" />
                启用交易后隐私隔离 (strict_post_transfer：NFT 易主后自动向新买家隐藏标记了个人锁定的历史私密信件)
              </label>
              <pf-button type="submit" variant="primary" :disabled="busy">
                保存门禁与质押规则
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-2 text-[15px] font-semibold">生效中的门禁策略</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>目标句柄</th>
                <th>Token-Gate 持仓免邮条件</th>
                <th>陌生人质押邮资</th>
                <th>交易隐私隔离</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="p in policies" :key="p.id">
                <td><code>{{ p.targetHandle }}</code></td>
                <td>
                  <span v-if="p.gateContract" class="text-[12px]">
                    {{ p.gateChain }} · <code>{{ shorten(p.gateContract, 10, 8) }}</code> &gt;=
                    <strong>{{ p.gateMinBalance }}</strong>
                  </span>
                  <span v-else class="pf-muted text-[12px]">未配置持仓白名单</span>
                </td>
                <td>
                  <pf-badge :tone="p.strangerPostageCredits > 0 ? 'warn' : 'info'">
                    {{ p.strangerPostageCredits }} 积分
                  </pf-badge>
                </td>
                <td>
                  <pf-badge :tone="p.strictPostTransfer ? 'ok' : 'default'">
                    {{ p.strictPostTransfer ? "开启" : "关闭" }}
                  </pf-badge>
                </td>
                <td class="flex gap-2">
                  <pf-button size="sm" @click="editPolicy(p)">编辑</pf-button>
                  <pf-button size="sm" variant="danger" @click="removePolicy(p.id)">移除</pf-button>
                </td>
              </tr>
              <tr v-if="policies.length === 0">
                <td colspan="5" class="text-center pf-muted py-6">
                  尚未配置门禁策略（默认允许免费投递至 inbox）
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </main>
  </div>
</template>
