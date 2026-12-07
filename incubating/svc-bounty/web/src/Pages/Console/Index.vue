<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  capabilities: { type: Object, default: () => ({}) },
  campaigns: { type: Array, default: () => [] },
  myClaims: { type: Array, default: () => [] },
  submissions: { type: Array, default: () => [] },
});

const tab = ref("submissions");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");
const editingCode = ref("");

const submissionList = ref([...(props.submissions || [])]);
watch(
  () => props.submissions,
  (val) => {
    submissionList.value = [...(val || [])];
  }
);

function defaultTiers() {
  return [
    { tier_id: "t1", label: "青铜宣发", min_views: 0, min_likes: 50, min_shares: 10, reward_coins: 100, reward_draws: 1 },
    { tier_id: "t2", label: "白银破圈", min_views: 1000, min_likes: 300, min_shares: 50, reward_coins: 400, reward_draws: 3 },
    { tier_id: "t3", label: "黄金爆款", min_views: 5000, min_likes: 1000, min_shares: 200, reward_coins: 1500, reward_draws: 10 },
  ];
}

const campaignForm = reactive({
  code: "",
  title: "",
  description: "",
  enabled: true,
  allowed_platforms: "youtube,tiktok,x,facebook,instagram",
  required_keyword: "",
  require_claim_tag: true,
  auto_payout_verified: false,
  lottery_campaign_code: "",
  tiers: defaultTiers(),
});

const submitForm = reactive({
  campaign_code: props.campaigns?.[0]?.code || "",
  video_url: "",
  proof_file_id: "",
  auto_inspect: true,
});

const filter = reactive({
  campaign_code: "",
  status: "",
  platform: "",
});

const activeReview = reactive({
  open: false,
  sub_no: "",
  video_url: "",
  claim_tag: "",
  status: "approved",
  views_count: 0,
  likes_count: 0,
  shares_count: 0,
  tag_verified: true,
  reject_reason: "",
});

watch(
  () => props.campaigns,
  (list) => {
    if (list?.length && !submitForm.campaign_code) {
      submitForm.campaign_code = list[0].code;
    }
  },
  { immediate: true }
);

const totalCoins = computed(() =>
  (props.campaigns || []).reduce((acc, c) => acc + (Number(c.total_coins_awarded) || 0), 0)
);
const totalDraws = computed(() =>
  (props.campaigns || []).reduce((acc, c) => acc + (Number(c.total_draws_awarded) || 0), 0)
);
const pendingCount = computed(() =>
  (submissionList.value || []).filter((s) => s.status === "pending_review").length
);

const claimByCampaign = computed(() => {
  const m = {};
  for (const cl of props.myClaims || []) {
    m[cl.campaign_code] = cl;
  }
  return m;
});

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 6000);
}

function reloadAll() {
  router.reload({ only: ["capabilities", "campaigns", "myClaims", "submissions"] });
}

async function copyText(txt, label = "内容") {
  try {
    await navigator.clipboard.writeText(txt);
    flashOk(`${label} (${txt}) 已复制到剪贴板`);
  } catch {
    errorMsg.value = "复制失败，请手动选中复制";
  }
}

function addTier() {
  const idx = campaignForm.tiers.length + 1;
  campaignForm.tiers.push({
    tier_id: `t${idx}`,
    label: `梯度 ${idx}`,
    min_views: 0,
    min_likes: idx * 100,
    min_shares: idx * 20,
    reward_coins: idx * 100,
    reward_draws: 1,
  });
}

function removeTier(idx) {
  if (campaignForm.tiers.length <= 1) return;
  campaignForm.tiers.splice(idx, 1);
}

function resetCampaignForm() {
  editingCode.value = "";
  campaignForm.code = "";
  campaignForm.title = "";
  campaignForm.description = "";
  campaignForm.enabled = true;
  campaignForm.allowed_platforms = "youtube,tiktok,x,facebook,instagram";
  campaignForm.required_keyword = "";
  campaignForm.require_claim_tag = true;
  campaignForm.auto_payout_verified = false;
  campaignForm.lottery_campaign_code = "";
  campaignForm.tiers = defaultTiers();
}

function editCampaign(c) {
  editingCode.value = c.code;
  campaignForm.code = c.code;
  campaignForm.title = c.title || "";
  campaignForm.description = c.description || "";
  campaignForm.enabled = Boolean(c.enabled);
  campaignForm.allowed_platforms = c.allowed_platforms || "youtube,tiktok,x,facebook,instagram";
  campaignForm.required_keyword = c.required_keyword || "";
  campaignForm.require_claim_tag = Boolean(c.require_claim_tag);
  campaignForm.auto_payout_verified = Boolean(c.auto_payout_verified);
  campaignForm.lottery_campaign_code = c.lottery_campaign_code || "";
  campaignForm.tiers = (c.tiers || []).map((t) => ({ ...t }));
  tab.value = "campaigns";
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function saveCampaign() {
  if (!campaignForm.code.trim() || !campaignForm.title.trim()) {
    errorMsg.value = "请填写活动代号 (code) 与活动标题";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const isEdit = Boolean(editingCode.value);
    const url = isEdit
      ? `/api/bounty/campaigns/${encodeURIComponent(editingCode.value)}`
      : "/api/bounty/campaigns";
    const res = await fetch(url, {
      method: isEdit ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        code: campaignForm.code.trim(),
        title: campaignForm.title.trim(),
        description: campaignForm.description.trim(),
        enabled: campaignForm.enabled,
        allowed_platforms: campaignForm.allowed_platforms,
        required_keyword: campaignForm.required_keyword.trim(),
        require_claim_tag: campaignForm.require_claim_tag,
        auto_payout_verified: campaignForm.auto_payout_verified,
        lottery_campaign_code: campaignForm.lottery_campaign_code.trim(),
        tiers: campaignForm.tiers.map((t) => ({
          tier_id: String(t.tier_id || "").trim(),
          label: String(t.label || "").trim(),
          min_views: Number(t.min_views) || 0,
          min_likes: Number(t.min_likes) || 0,
          min_shares: Number(t.min_shares) || 0,
          reward_coins: Number(t.reward_coins) || 0,
          reward_draws: Number(t.reward_draws) || 0,
        })),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(isEdit ? `悬赏活动 ${editingCode.value} 已更新` : `悬赏活动 ${data.campaign?.code} 已创建`);
    resetCampaignForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function claimTag(code) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/bounty/campaigns/${encodeURIComponent(code)}/claim`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: "{}",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已获取防冒领标签 ${data.claim_tag}：${data.instructions}`);
    submitForm.campaign_code = code;
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function submitVideo() {
  if (!submitForm.campaign_code || !submitForm.video_url.trim()) {
    errorMsg.value = "请选择悬赏活动并填写公开视频链接";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/bounty/submissions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        campaign_code: submitForm.campaign_code,
        video_url: submitForm.video_url.trim(),
        proof_file_id: submitForm.proof_file_id.trim(),
        auto_inspect: submitForm.auto_inspect,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    const out = data.payout_outcome;
    const bonusMsg =
      out && (out.delta_coins > 0 || out.delta_draws > 0)
        ? `（自动核验达标发奖：+${out.delta_coins} 金币，+${out.delta_draws} 抽奖券）`
        : "";
    flashOk(`视频投稿成功：${data.submission?.sub_no} [${data.submission?.canonical_video_key}]${bonusMsg}`);
    submitForm.video_url = "";
    submitForm.proof_file_id = "";
    tab.value = "submissions";
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function fetchSubmissions() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const q = new URLSearchParams();
    if (filter.campaign_code) q.set("campaign_code", filter.campaign_code);
    if (filter.status) q.set("status", filter.status);
    if (filter.platform) q.set("platform", filter.platform);
    q.set("limit", "100");
    const res = await fetch(`/api/bounty/submissions?${q.toString()}`, {
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    submissionList.value = data.submissions || [];
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function inspectSubmission(sub) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/bounty/submissions/${encodeURIComponent(sub.sub_no)}/inspect`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    const note = data.note || data.inspect?.note || "已完成合规元数据自检";
    flashOk(`${sub.sub_no} 自检结果：${note}`);
    await fetchSubmissions();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function openReviewModal(sub) {
  activeReview.open = true;
  activeReview.sub_no = sub.sub_no;
  activeReview.video_url = sub.video_url;
  activeReview.claim_tag = sub.claim_tag;
  activeReview.status = sub.status === "rejected" ? "rejected" : "approved";
  activeReview.views_count = sub.views_count || 0;
  activeReview.likes_count = sub.likes_count || 0;
  activeReview.shares_count = sub.shares_count || 0;
  activeReview.tag_verified = sub.status === "approved" ? true : Boolean(sub.tag_verified || true);
  activeReview.reject_reason = sub.reject_reason || "";
}

async function submitReview() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/bounty/submissions/${encodeURIComponent(activeReview.sub_no)}/review`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        status: activeReview.status,
        views_count: Number(activeReview.views_count) || 0,
        likes_count: Number(activeReview.likes_count) || 0,
        shares_count: Number(activeReview.shares_count) || 0,
        tag_verified: Boolean(activeReview.tag_verified),
        reject_reason: activeReview.reject_reason.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    const out = data.payout_outcome || {};
    flashOk(
      `投稿 ${activeReview.sub_no} 审核已保存 (${data.submission?.status})：本次新增发放 +${out.delta_coins || 0} 金币 / +${out.delta_draws || 0} 抽奖次数（累计 ${out.total_coins_awarded || 0} 金币 / ${out.total_draws_awarded || 0} 抽奖）`
    );
    activeReview.open = false;
    await fetchSubmissions();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function syncPayouts(sub) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/bounty/submissions/${encodeURIComponent(sub.sub_no)}/sync-payouts`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.downstream_warnings?.length) {
      errorMsg.value = `部分下游服务暂未就绪：${data.downstream_warnings.join("；")}`;
    } else {
      flashOk(`${sub.sub_no} 所有里程碑金币与抽奖券已完成下游幂等同步`);
    }
    await fetchSubmissions();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

function hasUnsyncedPayout(sub) {
  return (sub.payouts || []).some((p) => !p.billing_synced || !p.lottery_synced);
}

function statusTone(st) {
  if (st === "approved") return "ok";
  if (st === "rejected") return "danger";
  return "warn";
}

function statusText(st) {
  if (st === "approved") return "已核准发奖";
  if (st === "rejected") return "已驳回";
  return "待核验";
}
</script>

<template>
  <div>
    <pf-topbar title="UGC 视频宣发悬赏与梯度发奖中心 (svc-bounty)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新数据</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Loose-Coupling Capability Status Bar -->
      <div class="pf-card mb-4 flex items-center justify-between flex-wrap gap-2">
        <div class="text-[13px]">
          <strong>租户 #{{ auth.tenantId || 1 }}</strong>
          <span class="pf-muted ml-2">当前身份：{{ auth.username || "访客" }} ({{ auth.role || "-" }})</span>
        </div>
        <div class="flex items-center gap-2 flex-wrap text-[12px]">
          <pf-badge :tone="capabilities.billing ? 'ok' : 'warn'">
            svc-billing 金币钱包: {{ capabilities.billing ? "已连接" : "独立降级" }}
          </pf-badge>
          <pf-badge :tone="capabilities.lottery ? 'ok' : 'warn'">
            svc-lottery 抽奖发券: {{ capabilities.lottery ? "已连接" : "可选未装" }}
          </pf-badge>
          <pf-badge :tone="capabilities.scout ? 'ok' : 'default'">
            svc-scout 合规提纯: {{ capabilities.scout ? "已协同" : "内置探针" }}
          </pf-badge>
          <pf-badge :tone="capabilities.file ? 'ok' : 'default'">
            svc-file 截图凭证: {{ capabilities.file ? "已连接" : "可选" }}
          </pf-badge>
        </div>
      </div>

      <!-- Summary KPI Cards -->
      <div class="grid grid-cols-2 md:grid-cols-4 gap-3 mb-4">
        <div class="pf-card">
          <div class="pf-muted text-[12px]">活跃悬赏活动</div>
          <div class="text-[22px] font-bold">{{ campaigns.length }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">待审核 / 复核视频</div>
          <div class="text-[22px] font-bold text-amber-600">{{ pendingCount }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">累计发放固定金币</div>
          <div class="text-[22px] font-bold text-emerald-600">{{ totalCoins }}</div>
        </div>
        <div class="pf-card">
          <div class="pf-muted text-[12px]">累计发放抽奖次数</div>
          <div class="text-[22px] font-bold text-indigo-600">{{ totalDraws }}</div>
        </div>
      </div>

      <!-- Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button :variant="tab === 'submissions' ? 'primary' : 'default'" size="sm" @click="tab = 'submissions'">
          1. 投稿审核与里程碑补发 ({{ submissionList.length }})
        </pf-button>
        <pf-button :variant="tab === 'campaigns' ? 'primary' : 'default'" size="sm" @click="tab = 'campaigns'">
          2. 悬赏活动与点赞/转发梯度 ({{ campaigns.length }})
        </pf-button>
        <pf-button :variant="tab === 'creator' ? 'primary' : 'default'" size="sm" @click="tab = 'creator'">
          3. 创作者领签与视频投稿台
        </pf-button>
      </div>

      <!-- Review Modal / Inline Drawer -->
      <div v-if="activeReview.open" class="pf-card mb-4 border-2 border-indigo-500">
        <div class="flex items-center justify-between mb-3">
          <h3 class="font-bold text-[15px]">
            核定互动指标与里程碑差额发奖 — <code>{{ activeReview.sub_no }}</code>
          </h3>
          <pf-button size="sm" @click="activeReview.open = false">关闭</pf-button>
        </div>
        <div class="text-[12px] pf-muted mb-3">
          视频链接：<a :href="activeReview.video_url" target="_blank" rel="noopener noreferrer" class="underline">{{ activeReview.video_url }}</a>
          <span v-if="activeReview.claim_tag" class="ml-3">应含防冒领标签：<code>{{ activeReview.claim_tag }}</code></span>
        </div>
        <div class="pf-form grid grid-cols-1 md:grid-cols-4 gap-3 mb-3">
          <label>
            <span class="text-[12px] pf-muted">审核状态</span>
            <select v-model="activeReview.status" class="pf-input w-full">
              <option value="approved">approved (核准并按达标梯度补发差额)</option>
              <option value="pending_review">pending_review (挂起待查)</option>
              <option value="rejected">rejected (驳回)</option>
            </select>
          </label>
          <label>
            <span class="text-[12px] pf-muted">核定播放量 (Views)</span>
            <input v-model.number="activeReview.views_count" type="number" min="0" class="pf-input w-full" />
          </label>
          <label>
            <span class="text-[12px] pf-muted">核定点赞数 (Likes)</span>
            <input v-model.number="activeReview.likes_count" type="number" min="0" class="pf-input w-full" />
          </label>
          <label>
            <span class="text-[12px] pf-muted">核定转发/分享数 (Shares)</span>
            <input v-model.number="activeReview.shares_count" type="number" min="0" class="pf-input w-full" />
          </label>
        </div>
        <div class="flex items-center justify-between flex-wrap gap-3">
          <div class="flex items-center gap-4">
            <label class="flex items-center gap-1 text-[13px]">
              <input v-model="activeReview.tag_verified" type="checkbox" />
              <span>已核实防冒领标签 / 关键词真实归属</span>
            </label>
            <input
              v-if="activeReview.status === 'rejected'"
              v-model="activeReview.reject_reason"
              placeholder="填写驳回原因..."
              class="pf-input text-[13px]"
            />
          </div>
          <pf-button variant="primary" size="sm" :disabled="busy" @click="submitReview">
            确认核定并执行里程碑差额发奖
          </pf-button>
        </div>
      </div>

      <!-- TAB 1: Submissions & Milestone Payouts -->
      <div v-if="tab === 'submissions'" class="pf-card">
        <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
          <div class="flex items-center gap-2 flex-wrap">
            <select v-model="filter.campaign_code" class="pf-input text-[13px]" @change="fetchSubmissions">
              <option value="">全部悬赏活动</option>
              <option v-for="c in campaigns" :key="c.code" :value="c.code">{{ c.title }} ({{ c.code }})</option>
            </select>
            <select v-model="filter.status" class="pf-input text-[13px]" @change="fetchSubmissions">
              <option value="">全部状态</option>
              <option value="pending_review">待核验</option>
              <option value="approved">已核准发奖</option>
              <option value="rejected">已驳回</option>
            </select>
            <select v-model="filter.platform" class="pf-input text-[13px]" @change="fetchSubmissions">
              <option value="">全部平台</option>
              <option value="youtube">YouTube</option>
              <option value="tiktok">TikTok</option>
              <option value="x">X / Twitter</option>
              <option value="facebook">Facebook</option>
              <option value="instagram">Instagram</option>
              <option value="other">Other</option>
            </select>
          </div>
          <pf-button size="sm" @click="fetchSubmissions">筛选刷新</pf-button>
        </div>

        <div class="overflow-x-auto">
          <table class="pf-table w-full text-[13px]">
            <thead>
              <tr>
                <th>投稿单号 / 活动</th>
                <th>创作者 / 防冒领签</th>
                <th>平台与唯一视频键</th>
                <th>互动指标 (播/赞/转)</th>
                <th>已达标梯度与奖励</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!submissionList.length">
                <td colspan="7" class="text-center pf-muted py-6">暂无视频宣发投稿记录</td>
              </tr>
              <tr v-for="sub in submissionList" :key="sub.sub_no">
                <td>
                  <div class="font-mono font-semibold">{{ sub.sub_no }}</div>
                  <div class="text-[12px] pf-muted">{{ sub.campaign_code }}</div>
                </td>
                <td>
                  <div>{{ sub.username || `User#${sub.user_id}` }}</div>
                  <div class="text-[12px]">
                    <code v-if="sub.claim_tag">{{ sub.claim_tag }}</code>
                    <pf-badge class="ml-1" :tone="sub.tag_verified ? 'ok' : 'warn'">
                      {{ sub.tag_verified ? "标签已验" : "待验签" }}
                    </pf-badge>
                  </div>
                </td>
                <td>
                  <div>
                    <pf-badge>{{ sub.platform }}</pf-badge>
                    <code class="ml-1 text-[11px]">{{ sub.canonical_video_key }}</code>
                  </div>
                  <div class="truncate max-w-[240px] text-[12px] mt-0.5">
                    <a :href="sub.video_url" target="_blank" rel="noopener noreferrer" class="underline">
                      {{ sub.video_title || sub.video_url }}
                    </a>
                  </div>
                  <div v-if="sub.proof_file_id" class="text-[11px] pf-muted">凭证文件: {{ sub.proof_file_id }}</div>
                </td>
                <td>
                  <div class="font-mono">
                    👁 {{ sub.views_count }} · 👍 {{ sub.likes_count }} · 🔁 {{ sub.shares_count }}
                  </div>
                  <div class="text-[11px] pf-muted">
                    来源: {{ sub.metrics_source }}
                    <span v-if="sub.inspect_note"> · {{ sub.inspect_note }}</span>
                  </div>
                </td>
                <td>
                  <div class="font-semibold text-emerald-600">
                    +{{ sub.total_coins_awarded }} 金币 / +{{ sub.total_draws_awarded }} 抽奖
                  </div>
                  <div class="flex gap-1 flex-wrap mt-1">
                    <pf-badge
                      v-for="p in sub.payouts || []"
                      :key="p.id"
                      :tone="p.billing_synced && p.lottery_synced ? 'ok' : 'warn'"
                    >
                      {{ p.tier_id }} (+{{ p.reward_coins }}币/+{{ p.reward_draws }}抽)
                    </pf-badge>
                  </div>
                </td>
                <td>
                  <pf-badge :tone="statusTone(sub.status)">{{ statusText(sub.status) }}</pf-badge>
                  <div v-if="sub.reject_reason" class="text-[11px] text-rose-600 mt-0.5">{{ sub.reject_reason }}</div>
                </td>
                <td>
                  <div class="flex gap-1 flex-wrap">
                    <pf-button size="sm" :disabled="busy" @click="inspectSubmission(sub)">合规自检</pf-button>
                    <pf-button v-if="auth.canReview" size="sm" variant="primary" :disabled="busy" @click="openReviewModal(sub)">
                      核定/复审
                    </pf-button>
                    <pf-button
                      v-if="auth.canReview && hasUnsyncedPayout(sub)"
                      size="sm"
                      :disabled="busy"
                      @click="syncPayouts(sub)"
                    >
                      重试发奖同步
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- TAB 2: Campaigns & Tier Configuration -->
      <div v-if="tab === 'campaigns'" class="space-y-4">
        <div v-if="auth.canAdmin" class="pf-card">
          <div class="flex items-center justify-between mb-3">
            <h3 class="font-bold text-[15px]">
              {{ editingCode ? `编辑悬赏活动: ${editingCode}` : "新建视频宣发悬赏活动" }}
            </h3>
            <pf-button v-if="editingCode" size="sm" @click="resetCampaignForm">取消编辑</pf-button>
          </div>

          <div class="pf-form grid grid-cols-1 md:grid-cols-3 gap-3 mb-3">
            <label>
              <span class="text-[12px] pf-muted">活动唯一代号 (code)</span>
              <input v-model="campaignForm.code" :disabled="Boolean(editingCode)" placeholder="如 s1-launch-video" class="pf-input w-full" />
            </label>
            <label>
              <span class="text-[12px] pf-muted">活动标题</span>
              <input v-model="campaignForm.title" placeholder="如 S1 赛季全球创作者宣发悬赏" class="pf-input w-full" />
            </label>
            <label>
              <span class="text-[12px] pf-muted">允许视频平台 (逗号分隔)</span>
              <input v-model="campaignForm.allowed_platforms" placeholder="youtube,tiktok,x,facebook,instagram" class="pf-input w-full" />
            </label>
            <label>
              <span class="text-[12px] pf-muted">必带宣发关键词 (可选)</span>
              <input v-model="campaignForm.required_keyword" placeholder="如 clearfell.gg 或 #mmom" class="pf-input w-full" />
            </label>
            <label>
              <span class="text-[12px] pf-muted">关联转盘抽奖活动代号 (svc-lottery)</span>
              <input v-model="campaignForm.lottery_campaign_code" placeholder="如 s1-lucky-wheel" class="pf-input w-full" />
            </label>
            <label>
              <span class="text-[12px] pf-muted">活动规则说明</span>
              <input v-model="campaignForm.description" placeholder="发布游戏实机或评测视频，按点赞与转发累计解锁金币+抽奖券" class="pf-input w-full" />
            </label>
          </div>

          <div class="flex items-center gap-6 flex-wrap mb-4 text-[13px]">
            <label class="flex items-center gap-1">
              <input v-model="campaignForm.enabled" type="checkbox" />
              <span>启用该活动</span>
            </label>
            <label class="flex items-center gap-1">
              <input v-model="campaignForm.require_claim_tag" type="checkbox" />
              <span>强制校验专属防冒领标签 (#PF-XXXXXX)</span>
            </label>
            <label class="flex items-center gap-1">
              <input v-model="campaignForm.auto_payout_verified" type="checkbox" />
              <span>公开指标与标签双核验通过时自动发奖 (无需人工点击)</span>
            </label>
          </div>

          <div class="mb-3">
            <div class="flex items-center justify-between mb-2">
              <strong class="text-[13px]">点赞 / 转发 / 播放里程碑梯度（每一档填该档解锁时增量发放的固定金币与抽奖次数）</strong>
              <pf-button size="sm" @click="addTier">+ 新增梯度档位</pf-button>
            </div>
            <table class="pf-table w-full text-[12px]">
              <thead>
                <tr>
                  <th>档位 ID</th>
                  <th>档位名称</th>
                  <th>最低播放量</th>
                  <th>最低点赞数</th>
                  <th>最低转发数</th>
                  <th>奖励固定金币</th>
                  <th>奖励抽奖次数</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(t, idx) in campaignForm.tiers" :key="idx">
                  <td><input v-model="t.tier_id" class="pf-input w-20" /></td>
                  <td><input v-model="t.label" class="pf-input w-28" /></td>
                  <td><input v-model.number="t.min_views" type="number" min="0" class="pf-input w-24" /></td>
                  <td><input v-model.number="t.min_likes" type="number" min="0" class="pf-input w-24" /></td>
                  <td><input v-model.number="t.min_shares" type="number" min="0" class="pf-input w-24" /></td>
                  <td><input v-model.number="t.reward_coins" type="number" min="0" class="pf-input w-24" /></td>
                  <td><input v-model.number="t.reward_draws" type="number" min="0" class="pf-input w-20" /></td>
                  <td>
                    <pf-button size="sm" :disabled="campaignForm.tiers.length <= 1" @click="removeTier(idx)">移除</pf-button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <pf-button variant="primary" :disabled="busy" @click="saveCampaign">
            {{ editingCode ? "保存悬赏活动修改" : "发布悬赏活动" }}
          </pf-button>
        </div>

        <div class="pf-card">
          <h3 class="font-bold text-[15px] mb-3">当前悬赏活动列表</h3>
          <div v-if="!campaigns.length" class="pf-muted text-center py-6">暂未创建任何视频宣发悬赏活动</div>
          <div v-for="c in campaigns" :key="c.code" class="border rounded p-3 mb-3">
            <div class="flex items-center justify-between flex-wrap gap-2">
              <div>
                <strong class="text-[15px]">{{ c.title }}</strong>
                <code class="ml-2 text-[12px]">{{ c.code }}</code>
                <pf-badge class="ml-2" :tone="c.enabled ? 'ok' : 'warn'">{{ c.enabled ? "进行中" : "已停用" }}</pf-badge>
                <pf-badge v-if="c.require_claim_tag" class="ml-1">强制防冒领签</pf-badge>
                <pf-badge v-if="c.auto_payout_verified" class="ml-1" tone="ok">公开验真自动发奖</pf-badge>
              </div>
              <div class="flex gap-2">
                <pf-button size="sm" @click="claimTag(c.code)">
                  {{ claimByCampaign[c.code] ? `我的标签: ${claimByCampaign[c.code].claim_tag}` : "领取专属防冒领标签" }}
                </pf-button>
                <pf-button v-if="auth.canAdmin" size="sm" @click="editCampaign(c)">编辑梯度</pf-button>
              </div>
            </div>
            <div class="text-[12px] pf-muted mt-1">
              允许平台：{{ c.allowed_platforms }}
              <span v-if="c.required_keyword"> · 必带关键词：<code>{{ c.required_keyword }}</code></span>
              <span v-if="c.lottery_campaign_code"> · 抽奖轮盘：<code>{{ c.lottery_campaign_code }}</code></span>
              · 已领签 {{ c.claims_count || 0 }} 人 · 投稿 {{ c.submissions_count || 0 }} 条 · 已发 {{ c.total_coins_awarded || 0 }} 金币 / {{ c.total_draws_awarded || 0 }} 抽奖
            </div>
            <div class="flex gap-2 flex-wrap mt-2">
              <pf-badge v-for="t in c.tiers || []" :key="t.tier_id">
                {{ t.label }} ({{ t.tier_id }}): ≥{{ t.min_likes }}赞 / ≥{{ t.min_shares }}转<span v-if="t.min_views > 0"> / ≥{{ t.min_views }}播</span>
                → +{{ t.reward_coins }}金币 +{{ t.reward_draws }}抽奖
              </pf-badge>
            </div>
          </div>
        </div>
      </div>

      <!-- TAB 3: Creator Tag Claim & Submission Workbench -->
      <div v-if="tab === 'creator'" class="grid grid-cols-1 md:grid-cols-2 gap-4">
        <div class="pf-card">
          <h3 class="font-bold text-[15px] mb-2">第一步：领取我的活动防冒领标签</h3>
          <p class="text-[12px] pf-muted mb-3">
            将专属随机标签（如 <code>#PF-7X9K2M</code>）粘贴在您的 YouTube / TikTok / X / Facebook 视频简介中，防止他人盗链冒领您的宣发奖励。
          </p>
          <div v-if="!campaigns.length" class="pf-muted text-[13px]">暂无可参与的悬赏活动</div>
          <div v-for="c in campaigns" :key="c.code" class="border rounded p-2.5 mb-2 flex items-center justify-between gap-2">
            <div>
              <div class="font-semibold text-[13px]">{{ c.title }}</div>
              <div v-if="claimByCampaign[c.code]" class="text-[12px] mt-0.5">
                专属标签：<code class="font-bold">{{ claimByCampaign[c.code].claim_tag }}</code>
                <span v-if="c.required_keyword" class="ml-2">必带词：<code>{{ c.required_keyword }}</code></span>
              </div>
            </div>
            <div class="flex gap-1">
              <pf-button
                v-if="claimByCampaign[c.code]"
                size="sm"
                @click="copyText(claimByCampaign[c.code].claim_tag, '防冒领标签')"
              >
                复制标签
              </pf-button>
              <pf-button v-else size="sm" variant="primary" :disabled="busy || !c.enabled" @click="claimTag(c.code)">
                立即领签
              </pf-button>
            </div>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="font-bold text-[15px] mb-2">第二步：提交已发布宣发视频链接</h3>
          <p class="text-[12px] pf-muted mb-3">
            系统将自动归一化视频 ID（如 <code>youtu.be/abc</code> 与 <code>youtube.com/watch?v=abc</code> 识别为同一视频防重）并执行合规公开元数据自检。若平台限制公开分享数展示，可附带 <code>svc-file</code> 截图文件 ID 交由人工核定。
          </p>
          <div class="pf-form space-y-3">
            <label class="block">
              <span class="text-[12px] pf-muted">选择悬赏活动</span>
              <select v-model="submitForm.campaign_code" class="pf-input w-full">
                <option v-for="c in campaigns" :key="c.code" :value="c.code">{{ c.title }} ({{ c.code }})</option>
              </select>
            </label>
            <label class="block">
              <span class="text-[12px] pf-muted">公开视频 URL (YouTube / TikTok / X / Facebook / Instagram)</span>
              <input
                v-model="submitForm.video_url"
                placeholder="https://www.youtube.com/watch?v=..."
                class="pf-input w-full"
              />
            </label>
            <label class="block">
              <span class="text-[12px] pf-muted">可选数据截图凭证 ID (svc-file proof_file_id)</span>
              <input v-model="submitForm.proof_file_id" placeholder="如 file_9f8e7d6c..." class="pf-input w-full" />
            </label>
            <label class="flex items-center gap-1 text-[13px]">
              <input v-model="submitForm.auto_inspect" type="checkbox" />
              <span>提交后立即执行合规公开元数据与标签自检</span>
            </label>
            <pf-button variant="primary" :disabled="busy" @click="submitVideo">提交宣发视频</pf-button>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
