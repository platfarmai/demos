<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  capabilities: { type: Object, default: () => ({}) },
  program: { type: Object, default: () => ({}) },
  myProfile: { type: Object, default: null },
  promoters: { type: Array, default: () => [] },
  referrals: { type: Array, default: () => [] },
  rewards: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin" || props.auth?.isSuperAdmin);
const tab = ref("my");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const customSlugInput = ref(props.myProfile?.custom_slug || "");
watch(
  () => props.myProfile,
  (val) => {
    customSlugInput.value = val?.custom_slug || "";
  }
);

const programForm = reactive({
  name: "",
  enabled: true,
  signup_reward_coins: 50,
  signup_reward_draws: 1,
  first_order_bonus_coins: 100,
  first_order_bonus_draws: 1,
  order_commission_bps: 500,
  coins_per_currency_unit: 100,
  min_order_micros: 0,
  cooldown_hours: 0,
  max_daily_signups_per_ip: 3,
  lottery_campaign_code: "",
});

function syncProgramForm(p) {
  if (!p) return;
  programForm.name = p.name || "默认推广裂变计划";
  programForm.enabled = p.enabled !== false;
  programForm.signup_reward_coins = Number(p.signup_reward_coins ?? 0);
  programForm.signup_reward_draws = Number(p.signup_reward_draws ?? 0);
  programForm.first_order_bonus_coins = Number(p.first_order_bonus_coins ?? 0);
  programForm.first_order_bonus_draws = Number(p.first_order_bonus_draws ?? 0);
  programForm.order_commission_bps = Number(p.order_commission_bps ?? 500);
  programForm.coins_per_currency_unit = Number(p.coins_per_currency_unit ?? 100);
  programForm.min_order_micros = Number(p.min_order_micros ?? 0);
  programForm.cooldown_hours = Number(p.cooldown_hours ?? 0);
  programForm.max_daily_signups_per_ip = Number(p.max_daily_signups_per_ip ?? 3);
  programForm.lottery_campaign_code = p.lottery_campaign_code || "";
}

watch(() => props.program, syncProgramForm, { immediate: true });

const rewardFilter = reactive({
  status: "",
  trigger_type: "",
});

const rewardList = ref([...(props.rewards || [])]);
watch(
  () => props.rewards,
  (list) => {
    rewardList.value = [...(list || [])];
  }
);

const sandbox = reactive({
  ref_code: props.myProfile?.ref_code || "",
  invitee_user_id: 2001,
  client_ip: "203.0.113.10",
  order_no: `ORD-${Date.now().toString(36).toUpperCase()}`,
  amount_usd: 20,
  currency: "USD",
  lastResult: "",
});

watch(
  () => props.myProfile,
  (val) => {
    if (val?.ref_code && !sandbox.ref_code) {
      sandbox.ref_code = val.ref_code;
    }
  }
);

const filteredRewards = computed(() =>
  rewardList.value.filter((r) => {
    if (rewardFilter.status && r.status !== rewardFilter.status) return false;
    if (rewardFilter.trigger_type && r.trigger_type !== rewardFilter.trigger_type) return false;
    return true;
  })
);

const kpiTotals = computed(() => {
  const list = props.promoters || [];
  return {
    promoters: list.length,
    clicks: list.reduce((a, p) => a + Number(p.clicks_count || 0), 0),
    referrals: list.reduce((a, p) => a + Number(p.referrals_count || 0), 0),
    orders: list.reduce((a, p) => a + Number(p.orders_count || 0), 0),
    coins: list.reduce((a, p) => a + Number(p.total_coins_earned || 0), 0),
    draws: list.reduce((a, p) => a + Number(p.total_draws_earned || 0), 0),
    pendingRewards: (props.rewards || []).filter((r) => r.status === "pending").length,
    fraudCount: (props.referrals || []).filter((r) => r.fraud_flagged).length,
  };
});

const commissionPercent = computed(() =>
  ((Number(programForm.order_commission_bps || 0) / 100) || 0).toFixed(2)
);

const minOrderCurrency = computed(() =>
  ((Number(programForm.min_order_micros || 0) / 1_000_000) || 0).toFixed(2)
);

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 5500);
}

function reloadAll() {
  router.reload({
    only: ["capabilities", "program", "myProfile", "promoters", "referrals", "rewards"],
  });
}

async function apiJSON(url, method = "GET", payload = undefined) {
  const opts = {
    method,
    credentials: "same-origin",
    headers: {},
  };
  if (payload !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(payload);
  }
  const res = await fetch(url, opts);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data.error || `HTTP ${res.status}`);
  }
  return data;
}

async function copyText(text, label = "内容") {
  try {
    await navigator.clipboard.writeText(text);
    flashOk(`已复制${label}：${text}`);
  } catch {
    flashOk(`${label}：${text}`);
  }
}

async function saveMySlug() {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON("/api/affiliate/me/slug", "PATCH", {
      custom_slug: customSlugInput.value.trim(),
    });
    flashOk("专属推广短链标识已保存");
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function saveProgram() {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON("/api/affiliate/program", "PUT", {
      name: programForm.name.trim(),
      enabled: Boolean(programForm.enabled),
      signup_reward_coins: Number(programForm.signup_reward_coins),
      signup_reward_draws: Number(programForm.signup_reward_draws),
      first_order_bonus_coins: Number(programForm.first_order_bonus_coins),
      first_order_bonus_draws: Number(programForm.first_order_bonus_draws),
      order_commission_bps: Number(programForm.order_commission_bps),
      coins_per_currency_unit: Number(programForm.coins_per_currency_unit),
      min_order_micros: Number(programForm.min_order_micros),
      cooldown_hours: Number(programForm.cooldown_hours),
      max_daily_signups_per_ip: Number(programForm.max_daily_signups_per_ip),
      lottery_campaign_code: programForm.lottery_campaign_code.trim(),
    });
    flashOk("推广分佣与防刷规则已更新生效");
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function togglePromoterStatus(p) {
  const next = p.status === "active" ? "suspended" : "active";
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON(`/api/affiliate/promoters/${p.id}/status`, "PATCH", { status: next });
    flashOk(`推广员 #${p.user_id} (${p.ref_code}) 状态已切换为 ${next}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function settleDueRewards() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const out = await apiJSON("/api/affiliate/rewards/settle-due", "POST", {});
    flashOk(`到期批量结算完成：扫描 ${out.processed} 笔，成功入账 ${out.settled} 笔`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function settleOneReward(rwd) {
  busy.value = true;
  errorMsg.value = "";
  try {
    await apiJSON(`/api/affiliate/rewards/${encodeURIComponent(rwd.reward_no)}/settle`, "POST", {});
    flashOk(`奖励单 ${rwd.reward_no} 已结算发放`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function clawbackOrder(rwd) {
  if (!rwd.order_no) return;
  busy.value = true;
  errorMsg.value = "";
  try {
    const out = await apiJSON("/api/affiliate/conversions/refund", "POST", {
      order_no: rwd.order_no,
      reason: "console manual refund clawback",
    });
    if (out.clawed_back) {
      flashOk(`订单 ${rwd.order_no} 待结算佣金已成功追回 (clawed_back)`);
    } else {
      flashOk(`订单 ${rwd.order_no} 状态：already_settled=${out.already_settled}`);
    }
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runSandboxClick() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const out = await apiJSON("/api/affiliate/public/click", "POST", {
      ref_code: sandbox.ref_code.trim(),
      tenant_id: props.auth?.tenantId || 1,
    });
    sandbox.lastResult = JSON.stringify(out, null, 2);
    flashOk(`推广点击上报成功：ref_code=${out.ref_code}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runSandboxBind() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const out = await apiJSON("/api/affiliate/bind", "POST", {
      ref_code: sandbox.ref_code.trim(),
      invitee_user_id: Number(sandbox.invitee_user_id),
      client_ip: sandbox.client_ip.trim(),
    });
    sandbox.lastResult = JSON.stringify(out, null, 2);
    flashOk(
      out.fraud_flagged
        ? `已触发同 IP 防刷拦截 (${out.fraud_reason})`
        : `受邀用户 #${sandbox.invitee_user_id} 注册归因绑定成功`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runSandboxOrder() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const micros = Math.round(Number(sandbox.amount_usd || 0) * 1_000_000);
    const out = await apiJSON("/api/affiliate/conversions/order", "POST", {
      order_no: sandbox.order_no.trim(),
      buyer_user_id: Number(sandbox.invitee_user_id),
      ref_code: sandbox.ref_code.trim(),
      amount_micros: micros,
      currency: sandbox.currency || "USD",
    });
    sandbox.lastResult = JSON.stringify(out, null, 2);
    flashOk(
      out.matched
        ? `订单 ${sandbox.order_no} 分佣计算完成：状态=${out.reward?.status}，金币=${out.reward?.reward_coins}`
        : `订单未命中分佣：${out.reason}`
    );
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

async function runSandboxRefund() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const out = await apiJSON("/api/affiliate/conversions/refund", "POST", {
      order_no: sandbox.order_no.trim(),
      reason: "sandbox refund verification",
    });
    sandbox.lastResult = JSON.stringify(out, null, 2);
    flashOk(`退款钩子执行完成：clawed_back=${out.clawed_back}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message;
  } finally {
    busy.value = false;
  }
}

function formatTimeMs(ms) {
  if (!ms) return "-";
  return new Date(Number(ms)).toLocaleString();
}

function formatISO(iso) {
  if (!iso) return "-";
  return new Date(iso).toLocaleString();
}

function statusTone(st) {
  switch (st) {
    case "settled":
    case "active":
      return "success";
    case "pending":
      return "warning";
    case "clawed_back":
    case "rejected_fraud":
    case "suspended":
      return "danger";
    default:
      return "neutral";
  }
}
</script>

<template>
  <div class="min-h-screen bg-slate-50 text-slate-900">
    <pf-topbar title="推广裂变与分佣邀请中心 · svc-affiliate">
      <div class="flex items-center gap-2 text-xs">
        <pf-badge :tone="capabilities?.billingAvailable ? 'success' : 'neutral'">
          svc-billing: {{ capabilities?.billingAvailable ? "金币直充就绪" : "本地账本降级" }}
        </pf-badge>
        <pf-badge :tone="capabilities?.lotteryAvailable ? 'success' : 'neutral'">
          svc-lottery: {{ capabilities?.lotteryAvailable ? "抽奖券联动就绪" : "未安装·优雅降级" }}
        </pf-badge>
        <pf-badge tone="info">
          租户 #{{ auth?.tenantId || 1 }} · {{ auth?.username || "user" }}
        </pf-badge>
        <pf-button size="sm" variant="secondary" :disabled="busy" @click="reloadAll">
          刷新数据
        </pf-button>
      </div>
    </pf-topbar>

    <main class="max-w-7xl mx-auto px-4 py-6 space-y-5">
      <pf-alert v-if="notice" tone="success">{{ notice }}</pf-alert>
      <pf-alert v-if="errorMsg" tone="danger">{{ errorMsg }}</pf-alert>

      <!-- KPI Overview -->
      <div class="grid grid-cols-2 md:grid-cols-6 gap-3">
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">推广点击量</div>
          <div class="text-2xl font-bold mt-1">{{ kpiTotals.clicks }}</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">有效邀请注册</div>
          <div class="text-2xl font-bold mt-1 text-indigo-600">{{ kpiTotals.referrals }}</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">分佣转化订单</div>
          <div class="text-2xl font-bold mt-1 text-emerald-600">{{ kpiTotals.orders }}</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">已结算总金币</div>
          <div class="text-2xl font-bold mt-1 text-amber-600">{{ kpiTotals.coins }}</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">已发放抽奖次数</div>
          <div class="text-2xl font-bold mt-1 text-purple-600">{{ kpiTotals.draws }}</div>
        </div>
        <div class="pf-card p-4">
          <div class="text-xs text-slate-500">待结算 / 防刷拦截</div>
          <div class="text-2xl font-bold mt-1">
            <span class="text-amber-600">{{ kpiTotals.pendingRewards }}</span>
            <span class="text-slate-300 mx-1">/</span>
            <span class="text-rose-600">{{ kpiTotals.fraudCount }}</span>
          </div>
        </div>
      </div>

      <!-- Navigation Tabs -->
      <div class="flex flex-wrap gap-2 border-b border-slate-200 pb-3">
        <pf-button
          :variant="tab === 'my' ? 'primary' : 'secondary'"
          size="sm"
          @click="tab = 'my'"
        >
          我的推广主页
        </pf-button>
        <pf-button
          :variant="tab === 'program' ? 'primary' : 'secondary'"
          size="sm"
          @click="tab = 'program'"
        >
          分佣与防刷规则
        </pf-button>
        <pf-button
          :variant="tab === 'promoters' ? 'primary' : 'secondary'"
          size="sm"
          @click="tab = 'promoters'"
        >
          推广员与归因审计
        </pf-button>
        <pf-button
          :variant="tab === 'rewards' ? 'primary' : 'secondary'"
          size="sm"
          @click="tab = 'rewards'"
        >
          奖励结算与联调演练
        </pf-button>
      </div>

      <!-- TAB 1: My Promoter Self-Service -->
      <section v-if="tab === 'my'" class="space-y-4">
        <div class="pf-card p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 class="text-base font-semibold">我的专属推广邀请码</h2>
              <p class="text-xs text-slate-500 mt-0.5">
                分享带 <code>?ref=</code> 参数的落地页链接，前端可通过 <code>POST /api/affiliate/public/click</code> 记录点击并持久化 <code>_pf_ref</code>。
              </p>
            </div>
            <pf-badge v-if="myProfile" :tone="statusTone(myProfile.status)">
              {{ myProfile.status }}
            </pf-badge>
          </div>

          <div v-if="myProfile" class="grid grid-cols-1 md:grid-cols-3 gap-4 items-end">
            <div class="p-3 rounded-lg bg-slate-100 border border-slate-200">
              <div class="text-xs text-slate-500">系统邀请码 (ref_code)</div>
              <div class="flex items-center justify-between mt-1">
                <code class="text-lg font-mono font-bold text-indigo-700">{{ myProfile.ref_code }}</code>
                <pf-button
                  size="sm"
                  variant="secondary"
                  @click="copyText(`?ref=${myProfile.ref_code}`, '推广参数')"
                >
                  复制 ?ref={{ myProfile.ref_code }}
                </pf-button>
              </div>
            </div>

            <div class="pf-form">
              <label class="block text-xs font-medium text-slate-600 mb-1">自定义个性标识 (custom_slug，可选)</label>
              <div class="flex gap-2">
                <input
                  v-model="customSlugInput"
                  type="text"
                  placeholder="如 clearfell-vip"
                  class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
                />
                <pf-button size="sm" variant="primary" :disabled="busy" @click="saveMySlug">
                  保存
                </pf-button>
              </div>
            </div>

            <div class="p-3 rounded-lg bg-indigo-50 border border-indigo-100 text-xs text-indigo-900 space-y-1">
              <div class="font-semibold">当前生效奖励摘要</div>
              <div>
                注册即奖：<b>{{ program?.signup_reward_coins || 0 }}</b> 金币 + <b>{{ program?.signup_reward_draws || 0 }}</b> 次抽奖
              </div>
              <div>
                首单额外：<b>{{ program?.first_order_bonus_coins || 0 }}</b> 金币 + <b>{{ program?.first_order_bonus_draws || 0 }}</b> 次抽奖 · 订单分佣 <b>{{ ((program?.order_commission_bps || 0) / 100).toFixed(2) }}%</b>
              </div>
            </div>
          </div>

          <div v-if="myProfile" class="grid grid-cols-2 md:grid-cols-5 gap-3 pt-2">
            <div class="p-3 rounded border border-slate-200 bg-white">
              <div class="text-xs text-slate-500">我的点击</div>
              <div class="text-xl font-semibold mt-0.5">{{ myProfile.clicks_count }}</div>
            </div>
            <div class="p-3 rounded border border-slate-200 bg-white">
              <div class="text-xs text-slate-500">我的受邀人数</div>
              <div class="text-xl font-semibold mt-0.5">{{ myProfile.referrals_count }}</div>
            </div>
            <div class="p-3 rounded border border-slate-200 bg-white">
              <div class="text-xs text-slate-500">转化订单数</div>
              <div class="text-xl font-semibold mt-0.5">{{ myProfile.orders_count }}</div>
            </div>
            <div class="p-3 rounded border border-slate-200 bg-white">
              <div class="text-xs text-slate-500">累计获赠金币</div>
              <div class="text-xl font-semibold mt-0.5 text-amber-600">{{ myProfile.total_coins_earned }}</div>
            </div>
            <div class="p-3 rounded border border-slate-200 bg-white">
              <div class="text-xs text-slate-500">累计获赠抽奖券</div>
              <div class="text-xl font-semibold mt-0.5 text-purple-600">{{ myProfile.total_draws_earned }}</div>
            </div>
          </div>
        </div>
      </section>

      <!-- TAB 2: Program Configuration -->
      <section v-if="tab === 'program'" class="pf-card p-5 space-y-4">
        <div class="flex items-center justify-between">
          <div>
            <h2 class="text-base font-semibold">租户推广裂变与分佣规则 (`affiliate_programs`)</h2>
            <p class="text-xs text-slate-500 mt-0.5">
              支持注册双奖励（金币 + 抽奖券）、首单门槛加成、无浮点整数微单位比例分佣、退款保护冷静期与同 IP 24h 防刷上限。
            </p>
          </div>
          <pf-badge :tone="programForm.enabled ? 'success' : 'neutral'">
            {{ programForm.enabled ? "计划启用中" : "计划已暂停" }}
          </pf-badge>
        </div>

        <div class="pf-form grid grid-cols-1 md:grid-cols-3 gap-4">
          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">计划名称</label>
            <input
              v-model="programForm.name"
              :disabled="!isAdmin"
              type="text"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">联动抽奖活动代码 (`lottery_campaign_code`)</label>
            <input
              v-model="programForm.lottery_campaign_code"
              :disabled="!isAdmin"
              type="text"
              placeholder="留空则发放至租户默认转盘"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div class="flex items-center gap-2 pt-5">
            <input
              id="prog-enabled"
              v-model="programForm.enabled"
              :disabled="!isAdmin"
              type="checkbox"
              class="h-4 w-4"
            />
            <label for="prog-enabled" class="text-sm font-medium">启用推广奖励与订单分佣计算</label>
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">邀请注册奖励金币 (`signup_reward_coins`)</label>
            <input
              v-model.number="programForm.signup_reward_coins"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">邀请注册奖励抽奖次数 (`signup_reward_draws`)</label>
            <input
              v-model.number="programForm.signup_reward_draws"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">
              单 IP 24h 最大有效注册数 (`max_daily_signups_per_ip`)
            </label>
            <input
              v-model.number="programForm.max_daily_signups_per_ip"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">受邀首单额外金币 (`first_order_bonus_coins`)</label>
            <input
              v-model.number="programForm.first_order_bonus_coins"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">受邀首单额外抽奖次数 (`first_order_bonus_draws`)</label>
            <input
              v-model.number="programForm.first_order_bonus_draws"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">
              订单分佣基点 (`order_commission_bps` = {{ commissionPercent }}%)
            </label>
            <input
              v-model.number="programForm.order_commission_bps"
              :disabled="!isAdmin"
              type="number"
              min="0"
              max="10000"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">每 1 法币单位折算金币 (`coins_per_currency_unit`)</label>
            <input
              v-model.number="programForm.coins_per_currency_unit"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">
              最低分佣订单微单位 (`min_order_micros` ≈ ${{ minOrderCurrency }})
            </label>
            <input
              v-model.number="programForm.min_order_micros"
              :disabled="!isAdmin"
              type="number"
              min="0"
              step="1000000"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>

          <div>
            <label class="block text-xs font-medium text-slate-600 mb-1">
              退款保护冷静期小时数 (`cooldown_hours`，0=即时入账)
            </label>
            <input
              v-model.number="programForm.cooldown_hours"
              :disabled="!isAdmin"
              type="number"
              min="0"
              class="w-full rounded border border-slate-300 px-3 py-1.5 text-sm"
            />
          </div>
        </div>

        <div v-if="isAdmin" class="pt-2">
          <pf-button variant="primary" :disabled="busy" @click="saveProgram">
            保存分佣与风控规则
          </pf-button>
        </div>
      </section>

      <!-- TAB 3: Promoters & Anti-Fraud Referrals -->
      <section v-if="tab === 'promoters'" class="space-y-5">
        <div class="pf-card p-5 space-y-3">
          <h2 class="text-base font-semibold">推广员排行榜 (`affiliate_promoters`)</h2>
          <div class="overflow-x-auto">
            <table class="pf-table w-full text-sm">
              <thead>
                <tr>
                  <th class="text-left">用户 ID</th>
                  <th class="text-left">邀请码 / 短链</th>
                  <th class="text-left">状态</th>
                  <th class="text-right">点击</th>
                  <th class="text-right">有效注册</th>
                  <th class="text-right">订单</th>
                  <th class="text-right">累计金币</th>
                  <th class="text-right">累计抽奖券</th>
                  <th v-if="isAdmin" class="text-right">管控</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="p in promoters" :key="p.id">
                  <td class="font-mono">#{{ p.user_id }}</td>
                  <td>
                    <code class="font-mono font-semibold text-indigo-700">{{ p.ref_code }}</code>
                    <span v-if="p.custom_slug" class="ml-1 text-xs text-slate-500">({{ p.custom_slug }})</span>
                  </td>
                  <td>
                    <pf-badge :tone="statusTone(p.status)">{{ p.status }}</pf-badge>
                  </td>
                  <td class="text-right">{{ p.clicks_count }}</td>
                  <td class="text-right">{{ p.referrals_count }}</td>
                  <td class="text-right">{{ p.orders_count }}</td>
                  <td class="text-right font-semibold text-amber-600">{{ p.total_coins_earned }}</td>
                  <td class="text-right font-semibold text-purple-600">{{ p.total_draws_earned }}</td>
                  <td v-if="isAdmin" class="text-right">
                    <pf-button
                      size="sm"
                      :variant="p.status === 'active' ? 'danger' : 'secondary'"
                      :disabled="busy"
                      @click="togglePromoterStatus(p)"
                    >
                      {{ p.status === "active" ? "冻结" : "解冻" }}
                    </pf-button>
                  </td>
                </tr>
                <tr v-if="!promoters?.length">
                  <td colspan="9" class="text-center text-slate-400 py-6">暂无推广员记录</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <div class="pf-card p-5 space-y-3">
          <div class="flex items-center justify-between">
            <div>
              <h2 class="text-base font-semibold">受邀绑定与零 PII 防刷审计 (`affiliate_referrals`)</h2>
              <p class="text-xs text-slate-500">
                仅存储加盐 SHA-256 摘要 `ip_hash`（绝不落库原始 IP），自动标记超出 24h 阈值的异常批量注册。
              </p>
            </div>
          </div>
          <div class="overflow-x-auto">
            <table class="pf-table w-full text-sm">
              <thead>
                <tr>
                  <th class="text-left">受邀用户</th>
                  <th class="text-left">推广员</th>
                  <th class="text-left">邀请码</th>
                  <th class="text-left">IP SHA-256 指纹</th>
                  <th class="text-left">风控状态</th>
                  <th class="text-left">首单达成</th>
                  <th class="text-left">绑定时间</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="r in referrals" :key="r.id">
                  <td class="font-mono">#{{ r.invitee_user_id }}</td>
                  <td class="font-mono">#{{ r.promoter_user_id }}</td>
                  <td><code class="font-mono text-xs">{{ r.ref_code }}</code></td>
                  <td>
                    <code class="font-mono text-xs text-slate-500">
                      {{ r.ip_hash ? r.ip_hash.slice(0, 14) + "…" : "-" }}
                    </code>
                  </td>
                  <td>
                    <pf-badge :tone="r.fraud_flagged ? 'danger' : 'success'">
                      {{ r.fraud_flagged ? `拦截: ${r.fraud_reason}` : "正常" }}
                    </pf-badge>
                  </td>
                  <td>
                    <pf-badge :tone="r.first_order_completed ? 'info' : 'neutral'">
                      {{ r.first_order_completed ? "已完成首单" : "待下单" }}
                    </pf-badge>
                  </td>
                  <td class="text-xs text-slate-500">{{ formatISO(r.created_at) }}</td>
                </tr>
                <tr v-if="!referrals?.length">
                  <td colspan="7" class="text-center text-slate-400 py-6">暂无受邀绑定记录</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </section>

      <!-- TAB 4: Rewards Settlement & Sandbox -->
      <section v-if="tab === 'rewards'" class="space-y-5">
        <div v-if="isAdmin" class="pf-card p-5 space-y-4">
          <div class="flex items-center justify-between">
            <div>
              <h2 class="text-base font-semibold">全链路归因与退款追回联调沙箱</h2>
              <p class="text-xs text-slate-500">
                一键模拟：推广点击 → 新用户注册绑定（含同 IP 限流测试）→ 订单支付分佣 → 冷静期退款追回。
              </p>
            </div>
          </div>

          <div class="pf-form grid grid-cols-1 md:grid-cols-5 gap-3">
            <div>
              <label class="block text-xs text-slate-600 mb-1">邀请码 (`ref_code`)</label>
              <input
                v-model="sandbox.ref_code"
                type="text"
                class="w-full rounded border border-slate-300 px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">受邀买家 ID (`invitee_user_id`)</label>
              <input
                v-model.number="sandbox.invitee_user_id"
                type="number"
                class="w-full rounded border border-slate-300 px-2.5 py-1.5 text-sm"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">模拟客户端 IP（服务端仅存哈希）</label>
              <input
                v-model="sandbox.client_ip"
                type="text"
                class="w-full rounded border border-slate-300 px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">订单号 (`order_no`)</label>
              <input
                v-model="sandbox.order_no"
                type="text"
                class="w-full rounded border border-slate-300 px-2.5 py-1.5 text-sm font-mono"
              />
            </div>
            <div>
              <label class="block text-xs text-slate-600 mb-1">订单金额 ({{ sandbox.currency }})</label>
              <input
                v-model.number="sandbox.amount_usd"
                type="number"
                step="0.01"
                class="w-full rounded border border-slate-300 px-2.5 py-1.5 text-sm"
              />
            </div>
          </div>

          <div class="flex flex-wrap gap-2">
            <pf-button size="sm" variant="secondary" :disabled="busy" @click="runSandboxClick">
              1. 模拟点击 (`/public/click`)
            </pf-button>
            <pf-button size="sm" variant="secondary" :disabled="busy" @click="runSandboxBind">
              2. 模拟注册绑定 (`/bind`)
            </pf-button>
            <pf-button size="sm" variant="primary" :disabled="busy" @click="runSandboxOrder">
              3. 模拟订单支付 (`/conversions/order`)
            </pf-button>
            <pf-button size="sm" variant="danger" :disabled="busy" @click="runSandboxRefund">
              4. 模拟订单退款追回 (`/conversions/refund`)
            </pf-button>
          </div>

          <pre
            v-if="sandbox.lastResult"
            class="bg-slate-900 text-slate-100 text-xs p-3 rounded overflow-x-auto max-h-44"
          >{{ sandbox.lastResult }}</pre>
        </div>

        <div class="pf-card p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div class="flex flex-wrap items-center gap-2">
              <h2 class="text-base font-semibold">奖励与佣金结算账本 (`affiliate_rewards`)</h2>
              <select
                v-model="rewardFilter.status"
                class="rounded border border-slate-300 px-2 py-1 text-xs"
              >
                <option value="">全部状态</option>
                <option value="pending">pending (待结算/冷静期)</option>
                <option value="settled">settled (已结算)</option>
                <option value="clawed_back">clawed_back (退款已追回)</option>
                <option value="rejected_fraud">rejected_fraud (防刷拒付)</option>
              </select>
              <select
                v-model="rewardFilter.trigger_type"
                class="rounded border border-slate-300 px-2 py-1 text-xs"
              >
                <option value="">全部触发源</option>
                <option value="signup">signup (注册奖励)</option>
                <option value="order">order (订单分佣)</option>
              </select>
            </div>

            <pf-button
              v-if="isAdmin"
              size="sm"
              variant="primary"
              :disabled="busy"
              @click="settleDueRewards"
            >
              一键结算全部到期奖励 (`settle-due`)
            </pf-button>
          </div>

          <div class="overflow-x-auto">
            <table class="pf-table w-full text-sm">
              <thead>
                <tr>
                  <th class="text-left">奖励单号</th>
                  <th class="text-left">类型 / 订单</th>
                  <th class="text-left">推广员 → 受邀人</th>
                  <th class="text-right">奖励金币 / 抽奖</th>
                  <th class="text-left">状态</th>
                  <th class="text-left">下游入账状态</th>
                  <th class="text-left">可结算 / 结算时间</th>
                  <th v-if="isAdmin" class="text-right">操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="r in filteredRewards" :key="r.id">
                  <td>
                    <code class="font-mono text-xs">{{ r.reward_no }}</code>
                    <div v-if="r.note" class="text-xs text-slate-400 truncate max-w-xs">{{ r.note }}</div>
                  </td>
                  <td>
                    <pf-badge :tone="r.trigger_type === 'order' ? 'info' : 'neutral'">
                      {{ r.trigger_type }}
                    </pf-badge>
                    <div v-if="r.order_no" class="font-mono text-xs mt-0.5">
                      {{ r.order_no }} ({{ (r.order_amount_micros / 1_000_000).toFixed(2) }} {{ r.currency }})
                    </div>
                  </td>
                  <td class="font-mono text-xs">
                    #{{ r.promoter_user_id }} → #{{ r.invitee_user_id }}
                  </td>
                  <td class="text-right font-mono">
                    <span class="text-amber-600 font-semibold">+{{ r.reward_coins }} 币</span>
                    <span v-if="r.reward_draws > 0" class="ml-1 text-purple-600 font-semibold">
                      +{{ r.reward_draws }} 抽
                    </span>
                  </td>
                  <td>
                    <pf-badge :tone="statusTone(r.status)">{{ r.status }}</pf-badge>
                  </td>
                  <td class="space-x-1 text-xs">
                    <pf-badge :tone="r.billing_synced ? 'success' : 'neutral'">
                      金币:{{ r.billing_synced ? "已入账" : "未同步" }}
                    </pf-badge>
                    <pf-badge v-if="r.reward_draws > 0" :tone="r.lottery_synced ? 'success' : 'neutral'">
                      抽奖:{{ r.lottery_synced ? "已发券" : "未同步" }}
                    </pf-badge>
                  </td>
                  <td class="text-xs text-slate-500">
                    <div>解冻: {{ formatTimeMs(r.available_at) }}</div>
                    <div v-if="r.settled_at">结算: {{ formatTimeMs(r.settled_at) }}</div>
                  </td>
                  <td v-if="isAdmin" class="text-right space-x-1">
                    <pf-button
                      v-if="r.status === 'pending'"
                      size="sm"
                      variant="primary"
                      :disabled="busy"
                      @click="settleOneReward(r)"
                    >
                      立即结算
                    </pf-button>
                    <pf-button
                      v-if="r.status === 'pending' && r.trigger_type === 'order'"
                      size="sm"
                      variant="danger"
                      :disabled="busy"
                      @click="clawbackOrder(r)"
                    >
                      追回
                    </pf-button>
                  </td>
                </tr>
                <tr v-if="!filteredRewards.length">
                  <td colspan="8" class="text-center text-slate-400 py-6">暂无奖励流水</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </section>
    </main>
  </div>
</template>
