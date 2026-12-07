<script setup>
import { computed, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  integrations: { type: Object, default: () => ({ cloudflare: {} }) },
  sites: { type: Array, default: () => [] },
  domains: { type: Array, default: () => [] },
});

const tab = ref("domains");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const siteFilter = ref("");

const cf = computed(() => props.integrations?.cloudflare || {});
const activeSiteCount = computed(() => props.sites.filter((s) => s.status === "active").length);
const activeDomainCount = computed(() => props.domains.filter((d) => d.tlsStatus === "active").length);
const filteredDomains = computed(() => {
  if (!siteFilter.value) return props.domains;
  return props.domains.filter((d) => d.siteKey === siteFilter.value);
});

const siteForm = reactive({
  siteKey: "",
  name: "",
  tagline: "",
  themePreset: "default",
  brandColor: "#2563eb",
  locale: "en",
  currency: "USD",
  status: "active",
  seoTitle: "",
  seoDescription: "",
});

const domainForm = reactive({
  siteKey: props.sites?.[0]?.siteKey || "",
  host: "",
  isPrimary: true,
});

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5000);
}

function reloadAll() {
  router.reload({ only: ["integrations", "sites", "domains"] });
}

function computeOnBrand(hex) {
  if (!/^#[0-9a-fA-F]{6}$/.test(hex || "")) return "#ffffff";
  const n = parseInt(hex.slice(1), 16);
  const lin = (c) => {
    const v = c / 255;
    return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4);
  };
  const lum = 0.2126 * lin((n >> 16) & 255) + 0.7152 * lin((n >> 8) & 255) + 0.0722 * lin(n & 255);
  return lum > 0.2 ? "#17120a" : "#ffffff";
}

function tlsTone(status) {
  switch (status) {
    case "active":
      return "ok";
    case "verifying":
    case "pending":
      return "warn";
    case "failed":
      return "danger";
    default:
      return "default";
  }
}

function siteStatusTone(status) {
  switch (status) {
    case "active":
      return "ok";
    case "draft":
      return "warn";
    case "paused":
      return "danger";
    default:
      return "default";
  }
}

function sourceLabel(src) {
  switch (src) {
    case "svc-config":
      return "svc-config 动态凭证库";
    case "svc-config+env":
      return "svc-config + 环境变量";
    case "env":
      return "环境变量回退";
    default:
      return "未配置（手动 TLS 模式）";
  }
}

function parseRecords(recs) {
  if (Array.isArray(recs)) return recs;
  if (typeof recs === "string" && recs.trim()) {
    try {
      const parsed = JSON.parse(recs);
      return Array.isArray(parsed) ? parsed : [];
    } catch {
      return [];
    }
  }
  return [];
}

async function createSite() {
  if (!siteForm.siteKey.trim() || !siteForm.name.trim()) {
    errorMsg.value = "请填写站点标识 (siteKey) 和站点名称";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const seo = {};
    if (siteForm.seoTitle.trim()) seo.title = siteForm.seoTitle.trim();
    if (siteForm.seoDescription.trim()) seo.description = siteForm.seoDescription.trim();

    const res = await fetch("/api/domains/sites", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        siteKey: siteForm.siteKey.trim(),
        name: siteForm.name.trim(),
        tagline: siteForm.tagline.trim(),
        themePreset: siteForm.themePreset.trim() || "default",
        brandColor: siteForm.brandColor.trim(),
        locale: siteForm.locale.trim() || "en",
        currency: siteForm.currency.trim() || "USD",
        status: siteForm.status,
        seo,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已创建站点 ${data.site?.siteKey || siteForm.siteKey}`);
    if (!domainForm.siteKey && data.site?.siteKey) {
      domainForm.siteKey = data.site.siteKey;
    }
    siteForm.siteKey = "";
    siteForm.name = "";
    siteForm.tagline = "";
    siteForm.seoTitle = "";
    siteForm.seoDescription = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteSite(site) {
  if (!confirm(`确定删除站点「${site.name} (${site.siteKey})」及其所有绑定域名？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/domains/sites/${encodeURIComponent(site.siteKey)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除站点 ${site.siteKey}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function bindDomain() {
  const sk = domainForm.siteKey || props.sites?.[0]?.siteKey || "";
  if (!sk) {
    errorMsg.value = "请先创建一个站点后再绑定自定义域名";
    return;
  }
  if (!domainForm.host.trim()) {
    errorMsg.value = "请输入要绑定的自定义域名（如 docs.example.com）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/domains/sites/${encodeURIComponent(sk)}/domains`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        host: domainForm.host.trim(),
        isPrimary: Boolean(domainForm.isPrimary),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已绑定域名 ${data.domain?.host || domainForm.host}（TLS 状态: ${data.domain?.tlsStatus}）`);
    domainForm.host = "";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function refreshDomain(dom, provision = false) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = provision ? "?provision=true" : "";
    const res = await fetch(
      `/api/domains/sites/${encodeURIComponent(dom.siteKey)}/domains/${dom.id}/refresh${q}`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({ provision }),
      }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`域名 ${dom.host} TLS 状态已同步：${data.domain?.tlsStatus}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function setPrimaryDomain(dom) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/domains/sites/${encodeURIComponent(dom.siteKey)}/domains/${dom.id}`,
      {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify({ isPrimary: true }),
      }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已将 ${dom.host} 设为 ${dom.siteKey} 主域名`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteDomain(dom) {
  if (!confirm(`确定解绑域名 ${dom.host}？（如已托管在 Cloudflare 将同步删除）`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/domains/sites/${encodeURIComponent(dom.siteKey)}/domains/${dom.id}`,
      {
        method: "DELETE",
        credentials: "same-origin",
      }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已解绑域名 ${dom.host}`);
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
    <pf-topbar title="域名与白标站点中心 (svc-domains)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新状态</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Cloudflare for SaaS Integration Status Banner -->
      <div class="pf-card mb-4">
        <div class="flex items-center justify-between flex-wrap gap-3">
          <div>
            <div class="flex items-center gap-2 mb-1">
              <h2 class="m-0 text-[15px] font-semibold">Cloudflare for SaaS TLS 自动化状态</h2>
              <pf-badge :tone="cf.enabled ? 'ok' : 'warn'">
                {{ cf.enabled ? "已启用" : "未配置（手动模式）" }}
              </pf-badge>
              <pf-badge>{{ sourceLabel(cf.source) }}</pf-badge>
            </div>
            <div class="pf-muted text-[12.5px]">
              凭证实时从 <code>svc-config</code> 命名空间 <code>domains</code>（30s 缓存）读取，本地数据库零明文密钥持久化。
              <span v-if="cf.cnameTarget">
                CNAME 目标：<code>{{ cf.cnameTarget }}</code> · DCV 校验方式：<code>{{ cf.sslMethod || "http" }}</code>
              </span>
              <span v-else>
                可在配置中心 <code>domains</code> 命名空间配置 <code>cf_api_token</code>、<code>cf_zone_id</code>、<code>cf_cname_target</code>。
              </span>
            </div>
          </div>
          <div class="text-[12px] pf-muted">
            租户 #{{ auth.tenantId || 1 }} · {{ auth.username || "user" }}
          </div>
        </div>
      </div>

      <!-- Summary Metrics -->
      <div class="grid grid-cols-1 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">白标站点总数</div>
          <div class="text-[22px] font-bold">{{ sites.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">在线站点 (Active)</div>
          <div class="text-[22px] font-bold text-emerald-600">{{ activeSiteCount }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">绑定自定义域名</div>
          <div class="text-[22px] font-bold">{{ domains.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">TLS 已签发就绪</div>
          <div class="text-[22px] font-bold text-emerald-600">{{ activeDomainCount }}</div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button :variant="tab === 'domains' ? 'primary' : 'default'" size="sm" @click="tab = 'domains'">
          1. 自定义域名与 TLS 生命周期 ({{ domains.length }})
        </pf-button>
        <pf-button :variant="tab === 'sites' ? 'primary' : 'default'" size="sm" @click="tab = 'sites'">
          2. 白标站点、主题与 SEO 配置 ({{ sites.length }})
        </pf-button>
      </div>

      <!-- Tab 1: Custom Domains -->
      <div v-if="tab === 'domains'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">绑定新自定义域名</h3>
          <form class="pf-form" @submit.prevent="bindDomain">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3 items-end">
              <div class="pf-field">
                <label>目标站点 (siteKey)</label>
                <select v-model="domainForm.siteKey">
                  <option value="" disabled>请选择站点</option>
                  <option v-for="s in sites" :key="s.siteKey" :value="s.siteKey">
                    {{ s.name }} ({{ s.siteKey }})
                  </option>
                </select>
              </div>
              <div class="pf-field">
                <label>自定义域名 (Host)</label>
                <input v-model="domainForm.host" placeholder="如 docs.acme.com 或 shop.example.org" />
              </div>
              <div class="flex items-center gap-3 pb-1">
                <label class="flex items-center gap-1.5 text-[13px] cursor-pointer">
                  <input type="checkbox" v-model="domainForm.isPrimary" />
                  设为主域名
                </label>
                <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
                  绑定域名
                </pf-button>
              </div>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <h3 class="m-0 text-[15px] font-semibold">自定义域名列表</h3>
            <div class="flex items-center gap-2">
              <select v-model="siteFilter" class="text-[13px] px-2 py-1 rounded border">
                <option value="">全部站点</option>
                <option v-for="s in sites" :key="s.siteKey" :value="s.siteKey">
                  {{ s.siteKey }}
                </option>
              </select>
            </div>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>域名 (Host)</th>
                <th>归属站点</th>
                <th>TLS 状态</th>
                <th>DNS 校验记录</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!filteredDomains.length">
                <td colspan="5" class="pf-muted text-center">
                  暂无绑定域名，请在上方绑定或先创建白标站点
                </td>
              </tr>
              <tr v-for="d in filteredDomains" :key="d.id">
                <td>
                  <div class="flex items-center gap-1.5 flex-wrap">
                    <strong><code>{{ d.host }}</code></strong>
                    <pf-badge v-if="d.isPrimary" tone="ok">Primary</pf-badge>
                  </div>
                  <div v-if="d.cfHostnameId" class="pf-muted text-[11.5px]">
                    CF: <code>{{ d.cfHostnameId }}</code>
                  </div>
                </td>
                <td>
                  <div>{{ d.siteName || d.siteKey }}</div>
                  <div class="pf-muted text-[11.5px]"><code>{{ d.siteKey }}</code></div>
                </td>
                <td>
                  <pf-badge :tone="tlsTone(d.tlsStatus)">{{ d.tlsStatus }}</pf-badge>
                </td>
                <td class="text-[12px]">
                  <div v-if="!parseRecords(d.verificationRecords).length" class="pf-muted">-</div>
                  <div v-for="(rec, idx) in parseRecords(d.verificationRecords)" :key="idx" class="mb-1">
                    <pf-badge>{{ rec.type }}</pf-badge>
                    <span class="mx-1 pf-muted">[{{ rec.purpose }}]</span>
                    <code>{{ rec.name }}</code> → <code>{{ rec.value }}</code>
                  </div>
                </td>
                <td>
                  <div class="flex gap-1.5 flex-wrap">
                    <pf-button
                      v-if="cf.enabled && d.cfHostnameId"
                      size="sm"
                      variant="primary"
                      :disabled="busy"
                      @click="refreshDomain(d, false)"
                    >
                      刷新 TLS
                    </pf-button>
                    <pf-button
                      v-else-if="cf.enabled && !d.cfHostnameId"
                      size="sm"
                      :disabled="busy"
                      @click="refreshDomain(d, true)"
                    >
                      启用 CF TLS
                    </pf-button>
                    <pf-button
                      v-if="!d.isPrimary"
                      size="sm"
                      :disabled="busy"
                      @click="setPrimaryDomain(d)"
                    >
                      设为主域
                    </pf-button>
                    <pf-button
                      size="sm"
                      variant="danger"
                      :disabled="busy"
                      @click="deleteDomain(d)"
                    >
                      删除
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: Sites -->
      <div v-else class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">创建白标站点</h3>
          <form class="pf-form" @submit.prevent="createSite">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>站点标识 (siteKey)</label>
                <input v-model="siteForm.siteKey" placeholder="如 docs-portal、acme-store" />
              </div>
              <div class="pf-field">
                <label>站点名称</label>
                <input v-model="siteForm.name" placeholder="如 Acme Developer Portal" />
              </div>
              <div class="pf-field">
                <label>副标题 / Tagline</label>
                <input v-model="siteForm.tagline" placeholder="可选标语" />
              </div>
              <div class="pf-field">
                <label>主题预设 (themePreset)</label>
                <input v-model="siteForm.themePreset" placeholder="default / minimal / editorial" />
              </div>
              <div class="pf-field">
                <label>品牌主色 (自动计算 WCAG 前景色)</label>
                <div class="flex items-center gap-2">
                  <input v-model="siteForm.brandColor" placeholder="#2563eb" class="flex-1" />
                  <span
                    class="px-2 py-1 rounded text-[11.5px] font-semibold border"
                    :style="{
                      background: /^#[0-9a-fA-F]{6}$/.test(siteForm.brandColor) ? siteForm.brandColor : '#2563eb',
                      color: computeOnBrand(siteForm.brandColor),
                    }"
                  >
                    {{ computeOnBrand(siteForm.brandColor) }}
                  </span>
                </div>
              </div>
              <div class="pf-field">
                <label>语言 / 币种 / 状态</label>
                <div class="flex gap-2">
                  <input v-model="siteForm.locale" placeholder="en" class="w-20" />
                  <input v-model="siteForm.currency" placeholder="USD" class="w-20" />
                  <select v-model="siteForm.status" class="flex-1">
                    <option value="active">active</option>
                    <option value="draft">draft</option>
                    <option value="paused">paused</option>
                  </select>
                </div>
              </div>
              <div class="pf-field">
                <label>SEO Title (可选)</label>
                <input v-model="siteForm.seoTitle" placeholder="默认页面标题" />
              </div>
              <div class="pf-field md:col-span-2">
                <label>SEO Description (可选)</label>
                <input v-model="siteForm.seoDescription" placeholder="站点默认 Meta Description" />
              </div>
            </div>
            <div class="mt-3">
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
                创建站点
              </pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">租户白标站点列表</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>站点</th>
                <th>主题与品牌色</th>
                <th>区域/币种</th>
                <th>主域名 / 绑定数</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!sites.length">
                <td colspan="6" class="pf-muted text-center">暂无白标站点，请先在上方创建</td>
              </tr>
              <tr v-for="s in sites" :key="s.id">
                <td>
                  <strong>{{ s.name }}</strong>
                  <div class="pf-muted text-[12px]"><code>{{ s.siteKey }}</code> · {{ s.tagline || "-" }}</div>
                </td>
                <td>
                  <div class="flex items-center gap-2">
                    <pf-badge>{{ s.themePreset }}</pf-badge>
                    <span
                      v-if="s.brandColor"
                      class="px-2 py-0.5 rounded text-[11px] font-semibold"
                      :style="{ background: s.brandColor, color: s.onBrandColor || '#ffffff' }"
                    >
                      {{ s.brandColor }}
                    </span>
                  </div>
                </td>
                <td class="text-[12.5px]">{{ s.locale }} / {{ s.currency }}</td>
                <td class="text-[12.5px]">
                  <code v-if="s.primaryHost">{{ s.primaryHost }}</code>
                  <span v-else class="pf-muted">未绑定</span>
                  <span class="pf-muted ml-1">({{ s.domainCount || 0 }})</span>
                </td>
                <td>
                  <pf-badge :tone="siteStatusTone(s.status)">{{ s.status }}</pf-badge>
                </td>
                <td>
                  <div class="flex gap-1.5">
                    <pf-button
                      size="sm"
                      @click="
                        siteFilter = s.siteKey;
                        domainForm.siteKey = s.siteKey;
                        tab = 'domains';
                      "
                    >
                      管理域名
                    </pf-button>
                    <pf-button size="sm" variant="danger" :disabled="busy" @click="deleteSite(s)">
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
  </div>
</template>
