<script setup>
import { computed, onMounted, onUnmounted, reactive, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  profiles: { type: Array, default: () => [] },
  tasks: { type: Array, default: () => [] },
  stagedRecords: { type: Array, default: () => [] },
});

const isAdmin = computed(() => props.auth?.role === "admin");
const tab = ref("tasks");
const busy = ref(false);
const notice = ref("");
const errorMsg = ref("");

const liveTasks = ref(null);
const liveStaged = ref(null);

const effectiveTasks = computed(() => liveTasks.value || props.tasks || []);
const effectiveStaged = computed(() => liveStaged.value || props.stagedRecords || []);

const activeTaskCount = computed(
  () => effectiveTasks.value.filter((t) => t.status === "pending" || t.status === "running").length
);
const succeededTaskCount = computed(
  () => effectiveTasks.value.filter((t) => t.status === "succeeded").length
);
const warnOrFailedCount = computed(
  () =>
    effectiveTasks.value.filter(
      (t) => t.status === "partial_failed" || t.status === "failed"
    ).length
);

let pollTimer = null;

onMounted(() => {
  pollTimer = setInterval(() => {
    if (activeTaskCount.value > 0) {
      fetchTasksQuietly();
    }
  }, 1500);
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

function progressPercent(t) {
  if (!t) return 0;
  if (t.status === "succeeded" || t.status === "partial_failed") return 100;
  const total = Number(t.totalRows || 0);
  const done = Number(t.processedRows || 0);
  if (total <= 0) return t.status === "running" ? 35 : 0;
  return Math.min(100, Math.round((done / total) * 100));
}

function statusTone(status) {
  switch (status) {
    case "succeeded":
      return "ok";
    case "partial_failed":
      return "warn";
    case "failed":
    case "canceled":
      return "danger";
    default:
      return "default";
  }
}

function directionLabel(dir) {
  switch (dir) {
    case "import":
      return "📥 批量导入";
    case "export":
      return "📤 异步导出";
    case "archive_zip":
      return "🗜️ ZIP 归档";
    case "fetch_url":
      return "🌐 URL 转存";
    default:
      return dir;
  }
}

async function fetchTasksQuietly() {
  try {
    const res = await fetch("/api/io/tasks", { credentials: "same-origin" });
    if (res.ok) {
      const data = await res.json();
      liveTasks.value = data.tasks || [];
    }
  } catch {
    // ignore background polling errors
  }
}

async function fetchStagedQuietly(profileFilter = "") {
  try {
    const q = profileFilter ? `?profileCode=${encodeURIComponent(profileFilter)}` : "";
    const res = await fetch(`/api/io/staged${q}`, { credentials: "same-origin" });
    if (res.ok) {
      const data = await res.json();
      liveStaged.value = data.records || [];
    }
  } catch {
    // ignore
  }
}

function reloadAll() {
  liveTasks.value = null;
  liveStaged.value = null;
  router.reload({ only: ["profiles", "tasks", "stagedRecords"] });
}

// ── Tab 1 Actions: Download & Cancel ────────────────────────────────

async function downloadTaskArtifact(task, kind = "result") {
  errorMsg.value = "";
  try {
    const res = await fetch(
      `/api/io/tasks/${task.id}/download?kind=${encodeURIComponent(kind)}`,
      { credentials: "same-origin" }
    );
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);

    const url = data.downloadUrl || data.dataUrl;
    if (!url) throw new Error("未获取到有效下载链接");
    const a = document.createElement("a");
    a.href = url;
    a.download = data.filename || "";
    a.target = "_blank";
    a.rel = "noopener";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    flashOk(
      kind === "error"
        ? `已打开任务 #${task.id} 失败行报告 (${data.filename})`
        : `已获取任务 #${task.id} 成品下载链接 (${data.filename})`
    );
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function cancelTask(task) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/io/tasks/${task.id}/cancel`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`任务 #${task.id} 已取消`);
    await fetchTasksQuietly();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 2: Export / Archive ZIP / Remote URL Fetch ──────────────────

const exportForm = reactive({
  profileCode: "contacts",
  format: "xlsx",
  sourcePath: "",
  filename: "",
  maskEmail: false,
});

async function submitExport() {
  busy.value = true;
  errorMsg.value = "";
  try {
    const maskColumns = {};
    if (exportForm.maskEmail) {
      maskColumns.email = "email";
    }
    const res = await fetch("/api/io/exports", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        profileCode: exportForm.profileCode,
        format: exportForm.format,
        sourcePath: exportForm.sourcePath.trim(),
        filename: exportForm.filename.trim(),
        maskColumns: Object.keys(maskColumns).length ? maskColumns : undefined,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`📤 异步导出任务 #${data.taskId} 已提交，正在生成并归档至 svc-file...`);
    tab.value = "tasks";
    await fetchTasksQuietly();
    setTimeout(fetchTasksQuietly, 600);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

const archiveForm = reactive({
  fileIdsText: "",
  archiveName: "bundle-export.zip",
});

function fillRecentResultFileIds() {
  const ids = effectiveTasks.value
    .map((t) => Number(t.resultFileId || 0))
    .filter((id) => id > 0)
    .slice(0, 5);
  if (!ids.length) {
    errorMsg.value = "暂无已归档至 svc-file 的成品 fileId，请先执行一次导出任务";
    return;
  }
  archiveForm.fileIdsText = Array.from(new Set(ids)).join(", ");
}

async function submitArchiveZip() {
  const ids = archiveForm.fileIdsText
    .split(/[\s,;]+/)
    .map((s) => Number(s.trim()))
    .filter((n) => Number.isInteger(n) && n > 0);
  if (!ids.length) {
    errorMsg.value = "请填写至少一个有效的 svc-file fileId（多个用逗号分隔）";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/io/archives", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        fileIds: ids,
        archiveName: archiveForm.archiveName.trim() || "bundle.zip",
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`🗜️ 批量 ZIP 归档任务 #${data.taskId} 已入队 (${data.archiveName})`);
    tab.value = "tasks";
    await fetchTasksQuietly();
    setTimeout(fetchTasksQuietly, 600);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

const fetchUrlForm = reactive({
  sourceUrl: "",
  filename: "",
});

async function submitFetchUrl() {
  if (!fetchUrlForm.sourceUrl.trim()) {
    errorMsg.value = "请填写公网 http/https 资源地址";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch("/api/io/fetch-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        sourceUrl: fetchUrlForm.sourceUrl.trim(),
        filename: fetchUrlForm.filename.trim(),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`🌐 远程 URL 离线拉取任务 #${data.taskId} 已入队，完成后自动归档至 svc-file`);
    fetchUrlForm.sourceUrl = "";
    tab.value = "tasks";
    await fetchTasksQuietly();
    setTimeout(fetchTasksQuietly, 800);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 3: Batch Import (Presigned S3 Upload or Bridge Upload) ──────

const importForm = reactive({
  profileCode: "contacts",
  sourceFileId: "",
  format: "xlsx",
  targetWebhook: "",
  selectedFile: null,
  selectedName: "",
  directS3: true,
});

function downloadTemplate(code, fmt = "xlsx") {
  const targetCode = code || importForm.profileCode || "contacts";
  window.open(
    `/api/io/profiles/${encodeURIComponent(targetCode)}/template?format=${encodeURIComponent(fmt)}`,
    "_blank"
  );
}

function onSelectFile(ev) {
  const file = ev.target?.files?.[0];
  if (!file) {
    importForm.selectedFile = null;
    importForm.selectedName = "";
    return;
  }
  importForm.selectedFile = file;
  importForm.selectedName = file.name;
  const lower = file.name.toLowerCase();
  if (lower.endsWith(".xlsx")) importForm.format = "xlsx";
  else if (lower.endsWith(".jsonl") || lower.endsWith(".ndjson")) importForm.format = "jsonl";
  else if (lower.endsWith(".csv")) importForm.format = "csv";
}

function fileToBase64(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      const res = String(reader.result || "");
      const idx = res.indexOf(";base64,");
      resolve(idx >= 0 ? res.slice(idx + 8) : res);
    };
    reader.onerror = () => reject(new Error("读取本地文件失败"));
    reader.readAsDataURL(file);
  });
}

async function tryPresignedDirectUpload(file) {
  const ticketRes = await fetch("/api/file/upload-url", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    credentials: "same-origin",
    body: JSON.stringify({
      filename: file.name,
      mime: file.type || "application/octet-stream",
      size: file.size,
      visibility: "private",
    }),
  });
  if (!ticketRes.ok) return 0;
  const ticket = await ticketRes.json();
  if (!ticket?.uploadUrl || !ticket?.fileId) return 0;

  const putRes = await fetch(ticket.uploadUrl, {
    method: "PUT",
    headers: { "Content-Type": file.type || "application/octet-stream" },
    body: file,
  });
  if (!putRes.ok) return 0;
  return Number(ticket.fileId);
}

async function submitImport() {
  busy.value = true;
  errorMsg.value = "";
  try {
    let sourceFileId = Number(importForm.sourceFileId || 0);
    let rawContentB64 = "";

    if (sourceFileId <= 0 && importForm.selectedFile) {
      if (importForm.directS3) {
        try {
          sourceFileId = await tryPresignedDirectUpload(importForm.selectedFile);
        } catch {
          sourceFileId = 0;
        }
      }
      if (sourceFileId <= 0) {
        rawContentB64 = await fileToBase64(importForm.selectedFile);
      }
    }

    if (sourceFileId <= 0 && !rawContentB64) {
      throw new Error("请选择本地 .xlsx / .csv / .jsonl 文件，或直接填写 svc-file 的 fileId");
    }

    const res = await fetch("/api/io/imports", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        profileCode: importForm.profileCode,
        sourceFileId: sourceFileId > 0 ? sourceFileId : undefined,
        format: importForm.format,
        targetWebhook: importForm.targetWebhook.trim(),
        filename: importForm.selectedName || undefined,
        rawContentB64: rawContentB64 || undefined,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);

    flashOk(
      `📥 批量导入任务 #${data.taskId} 已提交（源文件 fileId: ${data.sourceFileId || "内联兜底"}），Worker 正在异步校验...`
    );
    tab.value = "tasks";
    await fetchTasksQuietly();
    setTimeout(() => {
      fetchTasksQuietly();
      fetchStagedQuietly(stagedFilterProfile.value);
    }, 800);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

// ── Tab 4: Profiles & Staged Imported Data ──────────────────────────

const stagedFilterProfile = ref("");

const profileForm = reactive({
  code: "",
  name: "",
  importWebhook: "",
  exportSourcePath: "",
  batchSize: 100,
  editing: false,
  columns: [
    { key: "name", header: "姓名", required: true, type: "string", mask: "" },
    { key: "email", header: "邮箱", required: true, type: "email", mask: "email" },
    { key: "phone", header: "手机号", required: false, type: "string", mask: "phone" },
  ],
});

function resetProfileForm() {
  profileForm.code = "";
  profileForm.name = "";
  profileForm.importWebhook = "";
  profileForm.exportSourcePath = "";
  profileForm.batchSize = 100;
  profileForm.editing = false;
  profileForm.columns = [
    { key: "name", header: "姓名", required: true, type: "string", mask: "" },
    { key: "email", header: "邮箱", required: true, type: "email", mask: "email" },
  ];
}

function editProfile(p) {
  profileForm.code = p.code;
  profileForm.name = p.name;
  profileForm.importWebhook = p.importWebhook || "";
  profileForm.exportSourcePath = p.exportSourcePath || "";
  profileForm.batchSize = Number(p.batchSize || 100);
  profileForm.editing = true;
  profileForm.columns = (p.columns || []).map((c) => ({
    key: c.key || "",
    header: c.header || "",
    required: Boolean(c.required),
    type: c.type || "string",
    mask: c.mask || "",
  }));
  tab.value = "profiles";
}

function addColumnRule() {
  profileForm.columns.push({
    key: "",
    header: "",
    required: false,
    type: "string",
    mask: "",
  });
}

function removeColumnRule(idx) {
  profileForm.columns.splice(idx, 1);
}

async function saveProfile() {
  const code = profileForm.code.trim().toLowerCase();
  if (!code) {
    errorMsg.value = "请填写模板编码（如 customers_masked、leads）";
    return;
  }
  if (!profileForm.columns.length || profileForm.columns.some((c) => !c.key.trim())) {
    errorMsg.value = "请至少配置一个字段且每个字段 key 不能为空";
    return;
  }
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/io/admin/profiles/${encodeURIComponent(code)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: profileForm.name.trim() || code,
        importWebhook: profileForm.importWebhook.trim(),
        exportSourcePath: profileForm.exportSourcePath.trim(),
        batchSize: Number(profileForm.batchSize) || 100,
        columns: profileForm.columns,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存模板 ${code}`);
    resetProfileForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    busy.value = false;
  }
}

async function deleteProfile(code) {
  busy.value = true;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/io/admin/profiles/${encodeURIComponent(code)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除模板 ${code}`);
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
    <pf-topbar title="统一数据导入导出与文件流水线中心 (svc-io)">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新状态</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Top Navigation Tabs -->
      <div class="pf-toolbar mb-4 flex-wrap">
        <pf-button
          :variant="tab === 'tasks' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'tasks'"
        >
          1. 异步任务中心与文件归档 ({{ effectiveTasks.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'export' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'export'"
        >
          2. 新建异步导出 / ZIP 归档
        </pf-button>
        <pf-button
          :variant="tab === 'import' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'import'"
        >
          3. 新建批量导入 (svc-file)
        </pf-button>
        <pf-button
          :variant="tab === 'profiles' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'profiles'"
        >
          4. 模板与已入库数据预览 ({{ effectiveStaged.length }})
        </pf-button>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 1: 异步任务中心与文件归档                                   -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-if="tab === 'tasks'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
          <div class="pf-card">
            <div class="pf-muted text-[12px]">当前租户任务总数</div>
            <div class="text-[22px] font-bold">{{ effectiveTasks.length }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">执行中 / 排队中</div>
            <div class="text-[22px] font-bold">{{ activeTaskCount }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">全部成功 (已归档 svc-file)</div>
            <div class="text-[22px] font-bold text-emerald-600">{{ succeededTaskCount }}</div>
          </div>
          <div class="pf-card">
            <div class="pf-muted text-[12px]">部分失败 / 含错误报告</div>
            <div class="text-[22px] font-bold text-amber-600">{{ warnOrFailedCount }}</div>
          </div>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">异步导入导出与文件流水线队列</h2>
              <div class="pf-muted text-[12.5px]">
                成品文件与失败行错误报告自动通过预签名 URL 归档至 <code>svc-file</code> (S3/MinIO)，按租户严格隔离。
              </div>
            </div>
            <div class="flex gap-2">
              <pf-button size="sm" @click="fetchTasksQuietly">⚡ 立即拉取最新进度</pf-button>
            </div>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>任务 ID</th>
                <th>方向 / 模板</th>
                <th>格式</th>
                <th>处理进度 (已处理/总行)</th>
                <th>成功 / 失败</th>
                <th>svc-file 归档 ID</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveTasks.length">
                <td colspan="8" class="pf-muted text-center">
                  暂无异步任务，可前往「新建异步导出」或「新建批量导入」发起体验
                </td>
              </tr>
              <tr v-for="t in effectiveTasks" :key="t.id">
                <td>
                  <strong>#{{ t.id }}</strong>
                  <div class="pf-muted text-[11.5px]">{{ formatTime(t.createdAt) }}</div>
                </td>
                <td>
                  <div>{{ directionLabel(t.direction) }}</div>
                  <div class="pf-muted text-[12px]">
                    <code>{{ t.profileCode || t.resultFilename || t.sourcePath || "-" }}</code>
                  </div>
                </td>
                <td>
                  <pf-badge>{{ String(t.format || "").toUpperCase() }}</pf-badge>
                </td>
                <td class="min-w-[160px]">
                  <div class="flex items-center justify-between text-[12px] mb-1">
                    <span>{{ t.processedRows }} / {{ t.totalRows }}</span>
                    <span>{{ progressPercent(t) }}%</span>
                  </div>
                  <div class="w-full h-2 rounded bg-slate-200 dark:bg-slate-700 overflow-hidden">
                    <div
                      class="h-full bg-blue-600 transition-all"
                      :style="{ width: `${progressPercent(t)}%` }"
                    ></div>
                  </div>
                </td>
                <td class="text-[12.5px]">
                  <span class="text-emerald-600 font-semibold">✓ {{ t.successRows }}</span>
                  <span class="mx-1">/</span>
                  <span :class="t.failedRows > 0 ? 'text-rose-600 font-semibold' : 'pf-muted'">
                    ✗ {{ t.failedRows }}
                  </span>
                </td>
                <td class="text-[12px]">
                  <div v-if="t.sourceFileId > 0">源: <code>#{{ t.sourceFileId }}</code></div>
                  <div v-if="t.resultFileId > 0">成品: <code>#{{ t.resultFileId }}</code></div>
                  <div v-if="t.errorFileId > 0" class="text-amber-600">
                    错报: <code>#{{ t.errorFileId }}</code>
                  </div>
                  <span
                    v-if="!t.sourceFileId && !t.resultFileId && !t.errorFileId"
                    class="pf-muted"
                  >
                    -
                  </span>
                </td>
                <td>
                  <pf-badge :tone="statusTone(t.status)">{{ t.status }}</pf-badge>
                  <div v-if="t.lastError" class="text-[11.5px] text-rose-600 mt-1 max-w-[220px]">
                    {{ t.lastError }}
                  </div>
                </td>
                <td>
                  <div class="flex gap-1.5 flex-wrap">
                    <pf-button
                      v-if="t.hasResult"
                      size="sm"
                      variant="primary"
                      @click="downloadTaskArtifact(t, 'result')"
                    >
                      ⬇️ 下载结果文件
                    </pf-button>
                    <pf-button
                      v-if="t.hasErrorReport"
                      size="sm"
                      @click="downloadTaskArtifact(t, 'error')"
                    >
                      ⚠️ 下载失败行报告
                    </pf-button>
                    <pf-button
                      v-if="t.status === 'pending' || t.status === 'running'"
                      size="sm"
                      variant="danger"
                      @click="cancelTask(t)"
                    >
                      取消
                    </pf-button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 2: 新建异步导出 / ZIP 批量归档 / URL 离线转存               -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'export'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-1 text-[16px] font-semibold">
            📤 新建异步业务数据导出（自动归档至 svc-file）
          </h2>
          <p class="pf-muted text-[12.5px] mt-0 mb-3">
            支持原生零依赖 OpenXML <code>.xlsx</code>、UTF-8 BOM 防公式注入 <code>.csv</code> 与
            <code>.jsonl</code>，并支持字段级动态脱敏（<code>email / phone / secret</code>）。
          </p>

          <form class="pf-form" @submit.prevent="submitExport">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>导出列模板 (profileCode)</label>
                <select v-model="exportForm.profileCode">
                  <option v-for="p in profiles" :key="p.code" :value="p.code">
                    {{ p.name }} ({{ p.code }})
                  </option>
                  <option value="">不绑定模板（从 JSON 数据自动推导表头）</option>
                </select>
              </div>

              <div class="pf-field">
                <label>输出文件格式</label>
                <select v-model="exportForm.format">
                  <option value="xlsx">原生 Excel 工作簿 (.xlsx)</option>
                  <option value="csv">UTF-8 BOM 表格 (.csv · 防公式注入)</option>
                  <option value="jsonl">流式行分隔 JSON (.jsonl)</option>
                </select>
              </div>

              <div class="pf-field">
                <label>自定义导出文件名（可选）</label>
                <input v-model="exportForm.filename" placeholder="如 contacts_2026Q4.xlsx" />
              </div>
            </div>

            <div class="pf-field">
              <label>
                内网数据源 API 路径（可选，留空默认导出当前租户已导入暂存表数据）
              </label>
              <div class="flex gap-2 flex-wrap">
                <input
                  v-model="exportForm.sourcePath"
                  class="flex-1 min-w-[260px]"
                  placeholder="留空读取本地暂存表，或填如 /api/sub/public/plans、/api/io/profiles"
                />
                <pf-button
                  size="sm"
                  @click="
                    exportForm.profileCode = '';
                    exportForm.sourcePath = '/api/io/profiles';
                  "
                >
                  填入示例 API (/api/io/profiles)
                </pf-button>
                <pf-button
                  size="sm"
                  @click="
                    exportForm.profileCode = '';
                    exportForm.sourcePath = '/api/sub/public/plans';
                  "
                >
                  填入套餐 API (/api/sub/public/plans)
                </pf-button>
              </div>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1.5 text-[13px] cursor-pointer">
                <input v-model="exportForm.maskEmail" type="checkbox" />
                <span>外发自动对 <code>email</code> 列动态脱敏（如 <code>a***@example.com</code>）</span>
              </label>
              <pf-button variant="primary" :loading="busy || undefined" @click="submitExport">
                🚀 提交异步导出并上传 svc-file
              </pf-button>
            </div>
          </form>
        </div>

        <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
          <!-- Batch ZIP Packaging -->
          <div class="pf-card">
            <h3 class="m-0 mb-1 text-[15px] font-semibold">
              🗜️ 批量 svc-file 对象异步打包 .zip (archive_zip)
            </h3>
            <p class="pf-muted text-[12.5px] mt-0 mb-3">
              Worker 按 OBO 身份从 <code>svc-file</code> 拉取多个文件流，合并压缩为单个
              <code>.zip</code> 后重新归档回 <code>svc-file</code>。
            </p>
            <div class="pf-form">
              <div class="pf-field">
                <label>待打包 svc-file 文件 ID 列表（逗号分隔）</label>
                <div class="flex gap-2">
                  <input
                    v-model="archiveForm.fileIdsText"
                    class="flex-1"
                    placeholder="如 101, 102, 105"
                  />
                  <pf-button size="sm" @click="fillRecentResultFileIds">填入近期成品 ID</pf-button>
                </div>
              </div>
              <div class="pf-field">
                <label>目标压缩包名称</label>
                <input v-model="archiveForm.archiveName" placeholder="invoices-2026.zip" />
              </div>
              <div class="pf-toolbar">
                <pf-button variant="primary" :loading="busy || undefined" @click="submitArchiveZip">
                  打包生成 .zip
                </pf-button>
              </div>
            </div>
          </div>

          <!-- Remote URL Offline Transfer -->
          <div class="pf-card">
            <h3 class="m-0 mb-1 text-[15px] font-semibold">
              🌐 远程公网 URL 离线转存至 svc-file (fetch_url)
            </h3>
            <p class="pf-muted text-[12.5px] mt-0 mb-3">
              内置 SSRF 防护（默认拦截回环与 RFC1918 私网地址），后台异步拉取远程文件并持久化到
              <code>svc-file</code>。
            </p>
            <div class="pf-form">
              <div class="pf-field">
                <label>公网资源 URL (http / https)</label>
                <input
                  v-model="fetchUrlForm.sourceUrl"
                  placeholder="https://example.com/dataset.csv"
                />
              </div>
              <div class="pf-field">
                <label>保存文件名（可选）</label>
                <input v-model="fetchUrlForm.filename" placeholder="dataset-2026.csv" />
              </div>
              <div class="pf-toolbar">
                <pf-button variant="primary" :loading="busy || undefined" @click="submitFetchUrl">
                  提交离线拉取
                </pf-button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 3: 新建批量导入 (svc-file)                                  -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'import'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <div>
              <h2 class="m-0 text-[16px] font-semibold">📥 新建异步批量数据导入</h2>
              <div class="pf-muted text-[12.5px]">
                自动识别 <code>.xlsx</code>（含 Excel 共享字符串表）、<code>.csv</code>（自动去 BOM）与
                <code>.jsonl</code>；校验失败行将自动生成错误报告 CSV 上传至 <code>svc-file</code>。
              </div>
            </div>
            <div class="flex gap-2">
              <pf-button size="sm" @click="downloadTemplate(importForm.profileCode, 'xlsx')">
                📄 下载 .xlsx 标准表头模板
              </pf-button>
              <pf-button size="sm" @click="downloadTemplate(importForm.profileCode, 'csv')">
                📄 下载 .csv 标准表头模板
              </pf-button>
            </div>
          </div>

          <form class="pf-form" @submit.prevent="submitImport">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>字段校验模板 (profileCode)</label>
                <select v-model="importForm.profileCode">
                  <option v-for="p in profiles" :key="p.code" :value="p.code">
                    {{ p.name }} ({{ p.code }})
                  </option>
                </select>
              </div>

              <div class="pf-field">
                <label>选择本地数据文件 (.xlsx / .csv / .jsonl)</label>
                <input type="file" accept=".xlsx,.csv,.jsonl,.ndjson" @change="onSelectFile" />
              </div>

              <div class="pf-field">
                <label>或直接输入已上传 svc-file 的 fileId</label>
                <input
                  v-model="importForm.sourceFileId"
                  type="number"
                  min="1"
                  placeholder="如 101（优先于本地文件）"
                />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>
                  目标业务接收 Webhook（可选，留空自动写入本租户内置暂存表，立即可预览和导出）
                </label>
                <input
                  v-model="importForm.targetWebhook"
                  placeholder="留空存入 io_staged_records，或填如 /api/crm/contacts/batch"
                />
              </div>
              <div class="pf-field">
                <label>格式提示（含 PK 头自动识别为 xlsx）</label>
                <select v-model="importForm.format">
                  <option value="xlsx">Excel (.xlsx)</option>
                  <option value="csv">CSV (.csv)</option>
                  <option value="jsonl">NDJSON (.jsonl)</option>
                </select>
              </div>
            </div>

            <div class="pf-toolbar gap-4">
              <label class="flex items-center gap-1.5 text-[13px] cursor-pointer">
                <input v-model="importForm.directS3" type="checkbox" />
                <span>优先使用 <code>/api/file/upload-url</code> 浏览器预签名直传 MinIO（不可达时自动回退服务端桥接）</span>
              </label>
              <pf-button variant="primary" :loading="busy || undefined" @click="submitImport">
                ⚡ 提交异步校验与导入
              </pf-button>
            </div>
          </form>
        </div>
      </div>

      <!-- ══════════════════════════════════════════════════════════════ -->
      <!-- Tab 4: 模板与已入库数据预览                                     -->
      <!-- ══════════════════════════════════════════════════════════════ -->
      <div v-else-if="tab === 'profiles'" class="flex flex-col gap-4">
        <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
          <div
            v-for="p in profiles"
            :key="p.code"
            class="pf-card flex flex-col justify-between gap-3"
          >
            <div>
              <div class="flex items-center justify-between mb-2">
                <span class="font-semibold text-[15.5px]">{{ p.name }}</span>
                <pf-badge tone="ok">{{ p.code }}</pf-badge>
              </div>
              <div class="text-[12.5px] flex flex-col gap-1 mb-2">
                <div v-for="c in p.columns" :key="c.key" class="flex items-center gap-2 flex-wrap">
                  <code>{{ c.key }}</code>
                  <span>→ {{ c.header }}</span>
                  <pf-badge>{{ c.type }}</pf-badge>
                  <pf-badge v-if="c.required" tone="warn">必填</pf-badge>
                  <pf-badge v-if="c.mask" tone="danger">脱敏: {{ c.mask }}</pf-badge>
                </div>
              </div>
              <div class="pf-muted text-[12px]">
                每批推送行数：{{ p.batchSize }}
                <span v-if="p.importWebhook"> · 导入回调：<code>{{ p.importWebhook }}</code></span>
                <span v-if="p.exportSourcePath"> · 导出源：<code>{{ p.exportSourcePath }}</code></span>
              </div>
            </div>

            <div class="flex gap-2 flex-wrap pt-1">
              <pf-button size="sm" @click="downloadTemplate(p.code, 'xlsx')">下载 .xlsx 模板</pf-button>
              <pf-button size="sm" @click="downloadTemplate(p.code, 'csv')">下载 .csv 模板</pf-button>
              <pf-button v-if="isAdmin" size="sm" @click="editProfile(p)">编辑规则</pf-button>
              <pf-button
                v-if="isAdmin && p.code !== 'contacts' && p.code !== 'orders'"
                size="sm"
                variant="danger"
                @click="deleteProfile(p.code)"
              >
                删除
              </pf-button>
            </div>
          </div>
        </div>

        <!-- Admin Profile Editor -->
        <div v-if="isAdmin" class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h3 class="m-0 text-[15.5px] font-semibold">
              {{ profileForm.editing ? `编辑模板：${profileForm.code}` : "新增 / 更新字段校验与脱敏模板" }}
            </h3>
            <pf-button v-if="profileForm.editing" size="sm" @click="resetProfileForm">
              取消编辑
            </pf-button>
          </div>

          <div class="pf-form">
            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>模板编码 (code)</label>
                <input
                  v-model="profileForm.code"
                  :disabled="profileForm.editing"
                  placeholder="如 vip_contacts"
                />
              </div>
              <div class="pf-field">
                <label>模板名称</label>
                <input v-model="profileForm.name" placeholder="如 VIP 客户脱敏名录" />
              </div>
              <div class="pf-field">
                <label>默认导入回调 Webhook（可选）</label>
                <input v-model="profileForm.importWebhook" placeholder="/api/crm/import" />
              </div>
              <div class="pf-field">
                <label>每批大小 (batchSize)</label>
                <input v-model.number="profileForm.batchSize" type="number" min="1" />
              </div>
            </div>

            <div class="pf-field">
              <div class="flex items-center justify-between mb-1">
                <label>列定义（校验类型 + 导出动态脱敏规则）</label>
                <pf-button size="sm" @click="addColumnRule">+ 添加字段</pf-button>
              </div>
              <div
                v-for="(col, idx) in profileForm.columns"
                :key="idx"
                class="grid grid-cols-1 md:grid-cols-6 gap-2 mb-2 items-center"
              >
                <input v-model="col.key" placeholder="字段 key (如 email)" />
                <input v-model="col.header" placeholder="表头中文名 (如 邮箱)" />
                <select v-model="col.type">
                  <option value="string">字符串 (string)</option>
                  <option value="int">整数 (int)</option>
                  <option value="float">浮点数 (float)</option>
                  <option value="email">邮箱校验 (email)</option>
                </select>
                <select v-model="col.mask">
                  <option value="">导出不脱敏</option>
                  <option value="email">邮箱脱敏 (a***@)</option>
                  <option value="phone">手机脱敏 (138****5678)</option>
                  <option value="secret">密钥脱敏 (sk-****5678)</option>
                </select>
                <label class="flex items-center gap-1 text-[12.5px]">
                  <input v-model="col.required" type="checkbox" />
                  <span>必填</span>
                </label>
                <pf-button
                  v-if="profileForm.columns.length > 1"
                  size="sm"
                  variant="danger"
                  @click="removeColumnRule(idx)"
                >
                  移除
                </pf-button>
              </div>
            </div>

            <div class="pf-toolbar">
              <pf-button variant="primary" :loading="busy || undefined" @click="saveProfile">
                保存模板规则
              </pf-button>
            </div>
          </div>
        </div>

        <!-- Staged Imported Records Preview -->
        <div class="pf-card">
          <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
            <div>
              <h3 class="m-0 text-[15.5px] font-semibold">
                已成功导入当前租户的暂存数据 (io_staged_records)
              </h3>
              <div class="pf-muted text-[12px]">
                未配置外部 Webhook 时，校验通过的行自动落入此租户隔离表，可直接用于二次异步导出验证。
              </div>
            </div>
            <div class="flex items-center gap-2">
              <select
                v-model="stagedFilterProfile"
                @change="fetchStagedQuietly(stagedFilterProfile)"
              >
                <option value="">全部模板</option>
                <option v-for="p in profiles" :key="p.code" :value="p.code">
                  {{ p.code }}
                </option>
              </select>
              <pf-button size="sm" @click="fetchStagedQuietly(stagedFilterProfile)">
                刷新列表
              </pf-button>
            </div>
          </div>

          <table class="pf-table">
            <thead>
              <tr>
                <th>记录 ID</th>
                <th>来源任务</th>
                <th>模板</th>
                <th>源表行号</th>
                <th>结构化数据 (JSON)</th>
                <th>入库时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!effectiveStaged.length">
                <td colspan="6" class="pf-muted text-center">暂无已导入的暂存数据记录</td>
              </tr>
              <tr v-for="r in effectiveStaged" :key="r.id">
                <td>#{{ r.id }}</td>
                <td><code>Task #{{ r.taskId }}</code></td>
                <td><pf-badge>{{ r.profileCode || "-" }}</pf-badge></td>
                <td>第 {{ r.rowNum }} 行</td>
                <td class="font-mono text-[12px] break-all">{{ r.dataJson }}</td>
                <td class="pf-muted text-[12px]">{{ formatTime(r.createdAt) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
