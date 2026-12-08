<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  capabilities: { type: Object, default: () => ({}) },
  units: { type: Array, default: () => [] },
  items: { type: Array, default: () => [] },
  invitations: { type: Array, default: () => [] },
});

const tab = ref("units");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const revealedWebhookSecret = ref("");
const revealedSiteKey = ref("");
const snippetUnit = ref(null);
const editingKey = ref("");
const lastInvitationResult = ref(null);

const itemList = ref([...(props.items || [])]);
const invitationList = ref([...(props.invitations || [])]);

watch(
  () => props.items,
  (val) => {
    itemList.value = [...(val || [])];
  }
);
watch(
  () => props.invitations,
  (val) => {
    invitationList.value = [...(val || [])];
  }
);

const unitForm = reactive({
  site_key: "",
  name: "",
  domain: "",
  originsText: "",
  enabled: true,
  business_unit_id: "",
  default_locale: "en",
  tp_api_key: "",
  tp_api_secret: "",
  tp_access_token: "",
  auto_email_enabled: true,
  email_subject_tpl: "",
  redirect_url: "",
  reward_enabled: false,
  reward_min_stars: 1,
  reward_coins: 100,
  reward_draws: 1,
  lottery_campaign_code: "trustpilot-review",
});

const inviteForm = reactive({
  site_key: props.units?.[0]?.site_key || "",
  order_no: `ORD-${Date.now().toString(36).toUpperCase()}`,
  buyer_user_id: 0,
  customer_email: "",
  customer_name: "",
  locale: "en",
  redirect_url: "",
});

const itemFilter = reactive({
  site_key: "",
  stars: "",
  reward_status: "",
  verified: "",
});

watch(
  () => props.units,
  (list) => {
    if (list?.length && !inviteForm.site_key) {
      inviteForm.site_key = list[0].site_key;
    }
  },
  { immediate: true }
);

const totalSyncedReviews = computed(() =>
  props.units.reduce((acc, u) => acc + Number(u.total_reviews || u.review_count || 0), 0)
);
const totalInvitations = computed(() =>
  props.units.reduce((acc, u) => acc + Number(u.invitation_count || 0), 0)
);
const totalRewarded = computed(() =>
  props.units.reduce((acc, u) => acc + Number(u.rewarded_count || 0), 0)
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 6000);
}

function reloadAll() {
  router.reload({ only: ["capabilities", "units", "items", "invitations"] });
}

function resetUnitForm() {
  editingKey.value = "";
  unitForm.site_key = "";
  unitForm.name = "";
  unitForm.domain = "";
  unitForm.originsText = "";
  unitForm.enabled = true;
  unitForm.business_unit_id = "";
  unitForm.default_locale = "en";
  unitForm.tp_api_key = "";
  unitForm.tp_api_secret = "";
  unitForm.tp_access_token = "";
  unitForm.auto_email_enabled = true;
  unitForm.email_subject_tpl = "";
  unitForm.redirect_url = "";
  unitForm.reward_enabled = false;
  unitForm.reward_min_stars = 1;
  unitForm.reward_coins = 100;
  unitForm.reward_draws = 1;
  unitForm.lottery_campaign_code = "trustpilot-review";
}

function loadUnitForEdit(u) {
  editingKey.value = u.site_key;
  unitForm.site_key = u.site_key;
  unitForm.name = u.name || "";
  unitForm.domain = u.domain || "";
  unitForm.originsText = (u.origins || []).join(", ");
  unitForm.enabled = Boolean(u.enabled);
  unitForm.business_unit_id = u.business_unit_id || "";
  unitForm.default_locale = u.default_locale || "en";
  unitForm.tp_api_key = "";
  unitForm.tp_api_secret = "";
  unitForm.tp_access_token = "";
  unitForm.auto_email_enabled = Boolean(u.auto_email_enabled);
  unitForm.email_subject_tpl = u.email_subject_tpl || "";
  unitForm.redirect_url = u.redirect_url || "";
  unitForm.reward_enabled = Boolean(u.reward_enabled);
  unitForm.reward_min_stars = Number(u.reward_min_stars || 1);
  unitForm.reward_coins = Number(u.reward_coins || 0);
  unitForm.reward_draws = Number(u.reward_draws || 0);
  unitForm.lottery_campaign_code = u.lottery_campaign_code || "";
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function saveUnit() {
  if (!unitForm.site_key.trim() || !unitForm.name.trim() || !unitForm.domain.trim()) {
    errorMsg.value = "请完整填写站点标识 (site_key)、站点名称与主域名 (domain)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const origins = unitForm.originsText
      .split(/[\n,]+/)
      .map((s) => s.trim())
      .filter(Boolean);
    const payload = {
      site_key: unitForm.site_key.trim(),
      name: unitForm.name.trim(),
      domain: unitForm.domain.trim(),
      origins,
      enabled: unitForm.enabled,
      business_unit_id: unitForm.business_unit_id.trim(),
      default_locale: unitForm.default_locale.trim() || "en",
      auto_email_enabled: unitForm.auto_email_enabled,
      email_subject_tpl: unitForm.email_subject_tpl.trim(),
      redirect_url: unitForm.redirect_url.trim(),
      reward_enabled: unitForm.reward_enabled,
      reward_min_stars: Number(unitForm.reward_min_stars) || 1,
      reward_coins: Number(unitForm.reward_coins) || 0,
      reward_draws: Number(unitForm.reward_draws) || 0,
      lottery_campaign_code: unitForm.lottery_campaign_code.trim(),
    };
    if (unitForm.tp_api_key.trim()) payload.tp_api_key = unitForm.tp_api_key.trim();
    if (unitForm.tp_api_secret.trim()) payload.tp_api_secret = unitForm.tp_api_secret.trim();
    if (unitForm.tp_access_token.trim()) payload.tp_access_token = unitForm.tp_access_token.trim();

    const isEdit = Boolean(editingKey.value);
    const url = isEdit
      ? `/api/reviews/units/${encodeURIComponent(editingKey.value)}`
      : "/api/reviews/units";
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(payload),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);

    if (data.webhook_secret) {
      revealedWebhookSecret.value = data.webhook_secret;
      revealedSiteKey.value = data.unit?.site_key || unitForm.site_key.trim();
    }
    flashOk(isEdit ? `站点 ${unitForm.site_key} 配置已保存` : `站点 ${unitForm.site_key} 已创建`);
    resetUnitForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function syncUnitNow(u) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/reviews/units/${encodeURIComponent(u.site_key)}/sync`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(
      `站点 ${u.site_key} 同步完成：TrustScore ${data.unit?.trust_score || 0} (${data.unit?.total_reviews || 0} 条)，本次处理 ${data.processed || 0} 条，核验发奖 ${data.rewarded || 0} 笔`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function rotateWebhook(u) {
  if (!confirm(`确定为站点「${u.site_key}」轮换新的 Trustpilot Webhook 验签密钥？旧密钥将立即失效。`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/reviews/units/${encodeURIComponent(u.site_key)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ rotate_webhook_secret: true }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.webhook_secret) {
      revealedWebhookSecret.value = data.webhook_secret;
      revealedSiteKey.value = u.site_key;
    }
    flashOk(`已轮换站点 ${u.site_key} Webhook 密钥（仅本次显示，请立即复制配置到 Trustpilot）`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteUnit(u) {
  if (!confirm(`确定删除站点「${u.name} (${u.site_key})」及全部缓存评价与加密凭证？`)) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/reviews/units/${encodeURIComponent(u.site_key)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (snippetUnit.value?.site_key === u.site_key) snippetUnit.value = null;
    flashOk(`已删除站点 ${u.site_key}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitInvitation() {
  if (!inviteForm.site_key || !inviteForm.order_no.trim()) {
    errorMsg.value = "请选择站点并填写订单号 (order_no)";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/reviews/invitations", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        site_key: inviteForm.site_key,
        order_no: inviteForm.order_no.trim(),
        buyer_user_id: Number(inviteForm.buyer_user_id) || 0,
        customer_email: inviteForm.customer_email.trim(),
        customer_name: inviteForm.customer_name.trim(),
        locale: inviteForm.locale.trim() || "en",
        redirect_url: inviteForm.redirect_url.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    lastInvitationResult.value = data.invitation || null;
    inviteForm.customer_email = "";
    inviteForm.order_no = `ORD-${Date.now().toString(36).toUpperCase()}`;
    flashOk(
      data.deduplicated
        ? "订单邀评已存在（幂等返回既有邀评链接）"
        : `邀评链接已生成 (${data.invitation?.link_source})，邮箱已 SHA-256 脱敏`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function fetchItems() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = new URLSearchParams();
    if (itemFilter.site_key) q.set("site_key", itemFilter.site_key);
    if (itemFilter.stars) q.set("stars", itemFilter.stars);
    if (itemFilter.reward_status) q.set("reward_status", itemFilter.reward_status);
    if (itemFilter.verified) q.set("verified", itemFilter.verified);
    q.set("limit", "100");
    const res = await fetch(`/api/reviews/items?${q.toString()}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    itemList.value = data.items || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function patchItem(it, body, okMsg) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/reviews/items/${it.id}`, {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(body),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(okMsg);
    await fetchItems();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function copyText(txt, label = "内容") {
  try {
    await navigator.clipboard.writeText(txt);
    flashOk(`${label}已复制到剪贴板`);
  } catch {
    errorMsg.value = "复制失败，请手动选中复制";
  }
}

function rewardTone(status) {
  switch (status) {
    case "rewarded":
      return "ok";
    case "pending":
    case "claiming":
      return "warn";
    default:
      return "default";
  }
}

function starString(n) {
  const s = Math.max(0, Math.min(5, Number(n) || 0));
  return "★".repeat(s) + "☆".repeat(5 - s);
}

function buildWidgetSnippet(u) {
  const origin = typeof window !== "undefined" ? window.location.origin : "https://gateway.example.com";
  return `// 零第三方 iframe 阻塞 LCP！前台直拉 ETag 缓存口碑数据 + Schema.org AggregateRating JSON-LD
const res = await fetch("${origin}/api/reviews/public/${u.site_key}/widget?locale=${u.default_locale || "en"}");
const data = await res.json();
// data.trust_score (${u.trust_score || 4.9}), data.stars (${u.stars || 5}), data.total_reviews, data.distribution
// data.review_link -> https://www.trustpilot.com/review/${u.domain}
// SSR / Head 直接注入 SEO 结构化富结果脚本：
// head.innerHTML += data.json_ld_script;`;
}

function buildWebhookSnippet(u) {
  const origin = typeof window !== "undefined" ? window.location.origin : "https://gateway.example.com";
  const tok =
    revealedSiteKey.value === u.site_key && revealedWebhookSecret.value
      ? revealedWebhookSecret.value
      : `${u.webhook_secret_prefix || "pftr_xxxx"}...`;
  return `POST ${origin}/api/reviews/public/webhook/${u.site_key}
X-TP-Webhook-Token: ${tok}
Content-Type: application/json`;
}
</script>

<template>
  <div>
    <pf-topbar title="口碑评价中心 · Trustpilot 同步、自动邀评与核验发奖 (svc-reviews)">
      <div class="flex items-center gap-2">
        <pf-badge :tone="capabilities.config ? 'ok' : 'default'">svc-config</pf-badge>
        <pf-badge :tone="capabilities.billing ? 'ok' : 'default'">svc-billing</pf-badge>
        <pf-badge :tone="capabilities.lottery ? 'ok' : 'default'">svc-lottery</pf-badge>
        <pf-badge :tone="capabilities.notify ? 'ok' : 'default'">svc-notify</pf-badge>
        <pf-theme-toggle></pf-theme-toggle>
        <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
      </div>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- One-Time Webhook Secret Reveal Banner -->
      <pf-alert v-if="revealedWebhookSecret" tone="warn" class="mb-4">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <div>
            <strong>站点 <code>{{ revealedSiteKey }}</code> Webhook 验签密钥（仅显示一次，请配置至 Trustpilot Webhook Header <code>X-TP-Webhook-Token</code>）：</strong>
            <code class="ml-2 px-2 py-0.5 rounded bg-black/10 select-all">{{ revealedWebhookSecret }}</code>
          </div>
          <div class="flex gap-2">
            <pf-button size="sm" variant="primary" @click="copyText(revealedWebhookSecret, 'Webhook 密钥')">复制密钥</pf-button>
            <pf-button size="sm" @click="revealedWebhookSecret = ''">我已保存，关闭</pf-button>
          </div>
        </div>
      </pf-alert>

      <!-- Summary Metric Cards -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">管理海外站点数 (租户 #{{ auth.tenantId || 1 }})</div>
          <div class="pf-kpi-value">{{ units.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">累计 Trustpilot 评价</div>
          <div class="pf-kpi-value text-emerald-600">{{ totalSyncedReviews }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">订单自动邀评单数</div>
          <div class="pf-kpi-value text-sky-600">{{ totalInvitations }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">已核验幂等发奖笔数</div>
          <div class="pf-kpi-value text-amber-600">{{ totalRewarded }}</div>
        </div>
      </div>

      <!-- Tabs -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'units' }" @click="tab = 'units'">
          1. 站点与核验发奖配置 ({{ units.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'invitations' }" @click="tab = 'invitations'">
          2. 订单自动邀评与流水 ({{ invitationList.length }})
        </button>
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'items' }"
          @click="
            tab = 'items';
            fetchItems();
          "
        >
          3. 评价精选管理与发奖台账 ({{ itemList.length }})
        </button>
      </div>

      <!-- TAB 1: Business Units & Reward Configuration -->
      <div v-if="tab === 'units'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <h3 class="m-0 text-[15px] font-semibold">
              {{ editingKey ? `编辑 Trustpilot 站点：${editingKey}` : "新建海外站点 Trustpilot 配置" }}
            </h3>
            <div class="flex items-center gap-2 text-[12px] pf-muted">
              <span>所有 API 凭证统一加密托管于 <code>svc-config</code>，业务表零明文密钥</span>
              <pf-button v-if="editingKey" size="sm" @click="resetUnitForm">取消编辑</pf-button>
            </div>
          </div>

          <form class="pf-form" @submit.prevent="saveUnit">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>站点标识 (site_key)</label>
                <input v-model="unitForm.site_key" :disabled="Boolean(editingKey)" placeholder="如 clearfell / mmom" />
              </div>
              <div class="pf-field">
                <label>站点品牌名 (Schema.org Name)</label>
                <input v-model="unitForm.name" placeholder="如 Clearfell" />
              </div>
              <div class="pf-field">
                <label>Trustpilot 绑定主域名 (domain)</label>
                <input v-model="unitForm.domain" placeholder="如 www.clearfell.gg" />
              </div>
              <div class="pf-field">
                <label>CORS 允许的前台域名 (可选)</label>
                <input v-model="unitForm.originsText" placeholder="留空允许公开跨域读取 Widget" />
              </div>
            </div>

            <div class="mt-3 grid grid-cols-1 md:grid-cols-2 gap-3">
              <!-- Trustpilot Vault Credentials & Invitation Config -->
              <div class="p-3 rounded border">
                <div class="font-semibold text-[13.5px] mb-2">A. Trustpilot API 凭证（加密入 Vault）与邀评通知</div>
                <div class="grid grid-cols-1 md:grid-cols-2 gap-2">
                  <div class="pf-field">
                    <label>Business Unit ID</label>
                    <input v-model="unitForm.business_unit_id" placeholder="Trustpilot Business Unit ID" />
                  </div>
                  <div class="pf-field">
                    <label>默认语言 (default_locale)</label>
                    <input v-model="unitForm.default_locale" placeholder="en / en-US / de" />
                  </div>
                  <div class="pf-field">
                    <label>TP API Key (加密，留空不修改)</label>
                    <input type="password" v-model="unitForm.tp_api_key" placeholder="Public API Key" />
                  </div>
                  <div class="pf-field">
                    <label>TP API Secret (加密，留空不修改)</label>
                    <input type="password" v-model="unitForm.tp_api_secret" placeholder="OAuth Client Secret" />
                  </div>
                  <div class="pf-field md:col-span-2">
                    <label>TP Business Access Token (可选直填长期/托管令牌，留空自动用 Key+Secret 换取)</label>
                    <input type="password" v-model="unitForm.tp_access_token" placeholder="Bearer Access Token" />
                  </div>
                  <div class="pf-field">
                    <label>评价后回跳地址 (redirect_url，可选)</label>
                    <input v-model="unitForm.redirect_url" placeholder="https://www.clearfell.gg/thank-you" />
                  </div>
                  <div class="pf-field">
                    <label>邀评邮件标题模板 (可选)</label>
                    <input v-model="unitForm.email_subject_tpl" placeholder="How was your order {{order_no}} on {{site_name}}?" />
                  </div>
                </div>
                <label class="flex items-center gap-1.5 mt-2 text-[13px] cursor-pointer">
                  <input type="checkbox" v-model="unitForm.auto_email_enabled" />
                  订单邀评创建时自动通过 <code>svc-notify</code> 发送邀评邮件（客户邮箱仅驻留内存，落库即刻 SHA-256）
                </label>
              </div>

              <!-- Neutral Verified Review Reward Engine -->
              <div class="p-3 rounded border">
                <div class="font-semibold text-[13.5px] mb-2">B. 已验证订单评价自动发奖引擎（联动 svc-billing + svc-lottery）</div>
                <label class="flex items-center gap-1.5 mb-2 text-[13px] cursor-pointer font-medium">
                  <input type="checkbox" v-model="unitForm.reward_enabled" />
                  启用订单核验自动发奖（匹配 <code>reference_id == order_no</code> 且单评价全局幂等）
                </label>
                <div class="text-[12px] pf-muted mb-2">
                  合规提示：默认最低星级设为 <strong>1★（奖励任何真实完单评价 1..5★）</strong> 完全符合 Trustpilot 中立激励合规政策；亦支持运营按需调整。
                </div>
                <div class="grid grid-cols-2 gap-2">
                  <div class="pf-field">
                    <label>发奖最低星级 (1~5★，推荐 1)</label>
                    <select v-model.number="unitForm.reward_min_stars">
                      <option :value="1">1★ 及以上（Trustpilot 中立合规推荐）</option>
                      <option :value="2">2★ 及以上</option>
                      <option :value="3">3★ 及以上</option>
                      <option :value="4">4★ 及以上</option>
                      <option :value="5">仅 5★</option>
                    </select>
                  </div>
                  <div class="pf-field">
                    <label>赠送金币/积分数 (svc-billing topup)</label>
                    <input type="number" min="0" v-model.number="unitForm.reward_coins" />
                  </div>
                  <div class="pf-field">
                    <label>赠送抽奖券张数 (svc-lottery draws)</label>
                    <input type="number" min="0" max="1000" v-model.number="unitForm.reward_draws" />
                  </div>
                  <div class="pf-field">
                    <label>抽奖活动编码 (lottery_campaign_code)</label>
                    <input v-model="unitForm.lottery_campaign_code" placeholder="如 trustpilot-review" />
                  </div>
                </div>
              </div>
            </div>

            <div class="mt-3 flex items-center gap-3">
              <label class="flex items-center gap-1.5 text-[13px] cursor-pointer">
                <input type="checkbox" v-model="unitForm.enabled" />
                启用站点前台 Widget 与 Webhook
              </label>
              <pf-button type="submit" variant="primary" size="sm" :disabled="busy">
                {{ editingKey ? "保存配置修改" : "创建站点并签发 Webhook 密钥" }}
              </pf-button>
            </div>
          </form>
        </div>

        <!-- Storefront Widget & Webhook Snippet Preview -->
        <div v-if="snippetUnit" class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h4 class="m-0 text-[14px] font-semibold">
              站点 <code>{{ snippetUnit.site_key }}</code> 零延迟前台接入 & Trustpilot Webhook 配置
            </h4>
            <pf-button size="sm" @click="snippetUnit = null">关闭</pf-button>
          </div>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div>
              <div class="text-[12px] pf-muted mb-1">1. 前台口碑卡片 + Schema.org SEO JSON-LD API（支持 ETag 304）</div>
              <pre class="p-2 rounded bg-black/5 text-[12px] overflow-x-auto">{{ buildWidgetSnippet(snippetUnit) }}</pre>
            </div>
            <div>
              <div class="text-[12px] pf-muted mb-1">2. Trustpilot 实时 Webhook 回调地址（常量时间验签）</div>
              <pre class="p-2 rounded bg-black/5 text-[12px] overflow-x-auto">{{ buildWebhookSnippet(snippetUnit) }}</pre>
            </div>
          </div>
        </div>

        <!-- Units Table -->
        <div class="pf-card">
          <div class="pf-table-scroll">
            <table class="pf-table w-full">
            <thead>
              <tr>
                <th>站点 / 域名</th>
                <th>TrustScore / 分布</th>
                <th>加密凭证状态</th>
                <th>核验发奖策略</th>
                <th>邀评 / 发奖统计</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!units.length">
                <td colspan="6" class="text-center pf-muted py-6">暂未配置站点，请在上方创建（如 clearfell、mmom、gamesites）</td>
              </tr>
              <tr v-for="u in units" :key="u.site_key">
                <td>
                  <div class="font-semibold flex items-center gap-1.5">
                    <span>{{ u.name }}</span>
                    <pf-badge :tone="u.enabled ? 'ok' : 'default'">{{ u.site_key }}</pf-badge>
                  </div>
                  <div class="text-[12px] pf-muted">{{ u.domain }} · BU: {{ u.business_unit_id || "未填" }}</div>
                </td>
                <td>
                  <div class="font-bold text-[15px]">
                    {{ u.trust_score ? u.trust_score.toFixed(1) : "—" }}
                    <span class="text-amber-500 ml-1">{{ starString(u.stars) }}</span>
                  </div>
                  <div class="text-[12px] pf-muted">
                    共 {{ u.total_reviews || 0 }} 条 (5★:{{ u.dist_5 || 0 }} / 4★:{{ u.dist_4 || 0 }} / 1-3★:{{
                      (u.dist_1 || 0) + (u.dist_2 || 0) + (u.dist_3 || 0)
                    }})
                  </div>
                </td>
                <td class="text-[12px]">
                  <div class="flex flex-wrap gap-1">
                    <pf-badge :tone="u.tp_api_key_set ? 'ok' : 'default'">APIKey {{ u.tp_api_key_set ? "✓" : "—" }}</pf-badge>
                    <pf-badge :tone="u.tp_access_token_set || u.tp_api_secret_set ? 'ok' : 'default'">
                      OAuth {{ u.tp_access_token_set || u.tp_api_secret_set ? "✓" : "—" }}
                    </pf-badge>
                    <pf-badge tone="ok">WH {{ u.webhook_secret_prefix || "已设" }}...</pf-badge>
                  </div>
                </td>
                <td class="text-[12px]">
                  <div v-if="u.reward_enabled">
                    <pf-badge tone="ok">≥ {{ u.reward_min_stars }}★ 发奖</pf-badge>
                    <div class="mt-1">
                      金币 <strong>+{{ u.reward_coins }}</strong> · 抽奖券 <strong>+{{ u.reward_draws }}</strong>
                    </div>
                  </div>
                  <span v-else class="pf-muted">未开启发奖</span>
                </td>
                <td class="text-[12px]">
                  <div>邀评：<strong>{{ u.invitation_count || 0 }}</strong> 单</div>
                  <div>已奖：<strong class="text-emerald-600">{{ u.rewarded_count || 0 }}</strong> 笔</div>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1.5">
                    <pf-button size="sm" variant="primary" :disabled="busy" @click="syncUnitNow(u)">同步评价</pf-button>
                    <pf-button size="sm" @click="snippetUnit = u">接入代码</pf-button>
                    <pf-button size="sm" @click="loadUnitForEdit(u)">编辑</pf-button>
                    <pf-button size="sm" @click="rotateWebhook(u)">轮换密钥</pf-button>
                    <pf-button size="sm" variant="danger" @click="deleteUnit(u)">删除</pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- TAB 2: Post-Order Review Invitations -->
      <div v-if="tab === 'invitations'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h3 class="m-0 mb-2 text-[15px] font-semibold">手动发起订单邀评测试 (POST /api/reviews/invitations)</h3>
          <div class="text-[12px] pf-muted mb-3">
            生产环境中由 <code>svc-pay</code> / 订单服务在订单完结时自动调用；<code>customer_email</code> 在内存中立即转为 64 位 SHA-256 哈希，数据库绝不存储明文邮箱。
          </div>
          <form class="pf-form" @submit.prevent="submitInvitation">
            <div class="grid grid-cols-1 md:grid-cols-6 gap-3">
              <div class="pf-field">
                <label>目标站点</label>
                <select v-model="inviteForm.site_key">
                  <option v-for="u in units" :key="u.site_key" :value="u.site_key">{{ u.name }} ({{ u.site_key }})</option>
                </select>
              </div>
              <div class="pf-field">
                <label>订单号 (order_no = referenceId)</label>
                <input v-model="inviteForm.order_no" placeholder="ORD-20261207-001" />
              </div>
              <div class="pf-field">
                <label>买家用户 ID (可选)</label>
                <input type="number" min="0" v-model.number="inviteForm.buyer_user_id" placeholder="如 1001" />
              </div>
              <div class="pf-field">
                <label>客户邮箱 (仅内存发信+哈希)</label>
                <input v-model="inviteForm.customer_email" placeholder="buyer@example.com" />
              </div>
              <div class="pf-field">
                <label>客户称呼</label>
                <input v-model="inviteForm.customer_name" placeholder="Alex" />
              </div>
              <div class="pf-field flex items-end">
                <pf-button type="submit" variant="primary" size="sm" :disabled="busy">生成邀评链接</pf-button>
              </div>
            </div>
          </form>

          <pf-alert v-if="lastInvitationResult" tone="ok" class="mt-3">
            <div class="flex items-center justify-between flex-wrap gap-2 text-[13px]">
              <div>
                <strong>订单 <code>{{ lastInvitationResult.order_no }}</code> 邀评链接 ({{ lastInvitationResult.link_source }})：</strong>
                <a :href="lastInvitationResult.invitation_url" target="_blank" rel="noopener" class="underline ml-1">
                  {{ lastInvitationResult.invitation_url }}
                </a>
              </div>
              <pf-button size="sm" @click="copyText(lastInvitationResult.invitation_url, '邀评链接')">复制链接</pf-button>
            </div>
          </pf-alert>
        </div>

        <div class="pf-card">
          <div class="pf-table-scroll">
            <table class="pf-table w-full">
            <thead>
              <tr>
                <th>订单号 (order_no)</th>
                <th>站点</th>
                <th>买家 UID / 称呼</th>
                <th>邮箱 SHA-256 摘要 (零明文)</th>
                <th>链接来源 / 邮件状态</th>
                <th>评价核验状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!invitationList.length">
                <td colspan="7" class="text-center pf-muted py-6">暂无订单邀评记录</td>
              </tr>
              <tr v-for="inv in invitationList" :key="inv.id">
                <td class="font-mono text-[12.5px]">{{ inv.order_no }}</td>
                <td><pf-badge>{{ inv.site_key }}</pf-badge></td>
                <td class="text-[12.5px]">UID #{{ inv.buyer_user_id || 0 }} · {{ inv.customer_display || "—" }}</td>
                <td class="font-mono text-[11.5px] pf-muted">
                  {{ inv.email_hash ? inv.email_hash.slice(0, 18) + "..." : "—" }}
                </td>
                <td class="text-[12px]">
                  <pf-badge :tone="inv.link_source === 'trustpilot_api' ? 'ok' : 'default'">{{ inv.link_source }}</pf-badge>
                  <pf-badge class="ml-1" :tone="inv.notify_status === 'sent' ? 'ok' : 'default'">
                    mail:{{ inv.notify_status }}
                  </pf-badge>
                </td>
                <td class="text-[12px]">
                  <pf-badge v-if="inv.review_matched" tone="ok">已评价 ({{ inv.matched_review_id }})</pf-badge>
                  <span v-else class="pf-muted">待客户评价</span>
                </td>
                <td>
                  <pf-button size="sm" @click="copyText(inv.invitation_url, '邀评链接')">复制链接</pf-button>
                </td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- TAB 3: Review Items Moderation & Reward Ledger -->
      <div v-if="tab === 'items'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="grid grid-cols-2 md:grid-cols-5 gap-3 items-end">
            <div class="pf-field">
              <label>按站点筛选</label>
              <select v-model="itemFilter.site_key" @change="fetchItems">
                <option value="">全部站点</option>
                <option v-for="u in units" :key="u.site_key" :value="u.site_key">{{ u.site_key }}</option>
              </select>
            </div>
            <div class="pf-field">
              <label>星级</label>
              <select v-model="itemFilter.stars" @change="fetchItems">
                <option value="">全部星级</option>
                <option value="5">5★</option>
                <option value="4">4★</option>
                <option value="3">3★</option>
                <option value="2">2★</option>
                <option value="1">1★</option>
              </select>
            </div>
            <div class="pf-field">
              <label>发奖状态</label>
              <select v-model="itemFilter.reward_status" @change="fetchItems">
                <option value="">全部状态</option>
                <option value="rewarded">已发奖 (rewarded)</option>
                <option value="pending">待重试 (pending)</option>
                <option value="none">无奖励 (none)</option>
              </select>
            </div>
            <div class="pf-field">
              <label>核验标记</label>
              <select v-model="itemFilter.verified" @change="fetchItems">
                <option value="">全部</option>
                <option value="1">仅已核验评价</option>
              </select>
            </div>
            <div>
              <pf-button size="sm" variant="primary" :disabled="busy" @click="fetchItems">查询评价</pf-button>
            </div>
          </div>
        </div>

        <div class="pf-card">
          <div class="pf-table-scroll">
            <table class="pf-table w-full">
            <thead>
              <tr>
                <th>站点 / 星级</th>
                <th>评价内容</th>
                <th>作者 / 语言</th>
                <th>关联订单 (reference_id)</th>
                <th>幂等发奖状态</th>
                <th>精选与展示操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!itemList.length">
                <td colspan="6" class="text-center pf-muted py-6">暂无评价记录</td>
              </tr>
              <tr v-for="it in itemList" :key="it.id">
                <td>
                  <div><pf-badge>{{ it.site_key }}</pf-badge></div>
                  <div class="text-amber-500 font-bold mt-1">{{ starString(it.stars) }}</div>
                  <div class="text-[11px] pf-muted font-mono">{{ it.external_review_id }}</div>
                </td>
                <td class="max-w-md">
                  <div class="font-semibold text-[13px]">
                    {{ it.title || "（无标题）" }}
                    <pf-badge v-if="it.curated" tone="ok" class="ml-1">精选置顶</pf-badge>
                    <pf-badge v-if="!it.visible" tone="danger" class="ml-1">已隐藏</pf-badge>
                  </div>
                  <div class="text-[12.5px] pf-muted mt-0.5">{{ it.content }}</div>
                </td>
                <td class="text-[12.5px]">
                  <div>{{ it.author_name }}</div>
                  <div class="pf-muted text-[11.5px]">
                    {{ it.locale }} · {{ it.is_verified ? "Verified ✓" : "Public" }}
                  </div>
                </td>
                <td class="font-mono text-[12px]">
                  <div>{{ it.reference_id || "—" }}</div>
                  <div v-if="it.buyer_user_id" class="pf-muted text-[11px]">UID #{{ it.buyer_user_id }}</div>
                </td>
                <td class="text-[12px]">
                  <pf-badge :tone="rewardTone(it.reward_status)">{{ it.reward_status }}</pf-badge>
                  <div v-if="it.rewarded_coins || it.rewarded_draws" class="mt-1 text-emerald-600 font-medium">
                    <span v-if="it.rewarded_coins">+{{ it.rewarded_coins }} 金币 </span>
                    <span v-if="it.rewarded_draws">+{{ it.rewarded_draws }} 抽奖券</span>
                  </div>
                  <div v-if="it.reward_note" class="text-[11px] pf-muted mt-0.5">{{ it.reward_note }}</div>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1.5">
                    <pf-button
                      size="sm"
                      :disabled="busy"
                      @click="patchItem(it, { curated: !it.curated }, it.curated ? '已取消精选' : '已设为精选置顶')"
                    >
                      {{ it.curated ? "取消精选" : "设为精选" }}
                    </pf-button>
                    <pf-button
                      size="sm"
                      :disabled="busy"
                      @click="patchItem(it, { visible: !it.visible }, it.visible ? '已隐藏该评价' : '已恢复前台展示')"
                    >
                      {{ it.visible ? "隐藏" : "恢复显示" }}
                    </pf-button>
                    <pf-button
                      v-if="it.reference_id && it.reward_status !== 'rewarded'"
                      size="sm"
                      variant="primary"
                      :disabled="busy"
                      @click="patchItem(it, { retry_reward: true }, '已触发核验补发检查')"
                    >
                      核验补发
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
  </div>
</template>
