# `svc-bounty` — UGC 视频宣发悬赏与点赞/转发梯度发奖中心

`svc-bounty`（挂载路径 `/api/bounty`）是 PlatFarm 官方全栈营销增长插件，专为 **“创作者发布宣发视频 → 防冒领与防刷单核验 → 按播放/点赞/转发梯度累计发放固定金币与抽奖次数”** 场景打造。

## 核心能力与安全/合规护栏

1. **防盗链冒领（`#PF-XXXXXX` 加密随机专属签）**：
   - 创作者调用 `POST /api/bounty/campaigns/:code/claim` 领取活动唯一标签（如 `#PF-7X9K2M`），粘贴于视频标题或简介中，防止他人搬运或抢报热门视频链接。
2. **多平台短链/长链唯一视频键归一化防重（`UNIQUE(tenant_id, canonical_video_key)`）**：
   - 自动识别并归一化 `YouTube`（`youtube.com/watch?v=`、`youtu.be/`、`youtube.com/shorts/` → `youtube:<videoId>`）、`TikTok`（`tiktok:<videoId>`）、`X / Twitter`（`x.com` / `twitter.com` → `x:<statusId>`）、`Facebook`（`facebook:<id>` / `fb.watch`）、`Instagram`（`instagram:<shortcode>`）。同一视频无论更换短链还是切换账号提交，数据库级 `409 Conflict` 拦截。
3. **SSRF 防护与 100% 合规公开元数据自检**：
   - 所有外部 URL 强制经过 `pfnet.ValidateExternalURL` 与 `pfnet.NewSafeExternalClient`（拦截回环地址、RFC1918 私网、云元数据 IP、容器内网单标签域名及 DNS Rebinding）。
   - 解析公开 JSON-LD `interactionStatistic`（`WatchAction` / `LikeAction` / `ShareAction`）、OpenGraph 与公开 oEmbed（可选联动 `svc-scout`）。
   - **严格合规停机**：若目标平台返回 `401/403/429`、Cloudflare Turnstile / CAPTCHA 挑战门或未公开分享数，立即停止自动抓取（绝不尝试绕过或破解），自动标记 `metrics_source: "pending"` 并转入人工截图凭证（`proof_file_id`）审核流。
4. **累计里程碑差额幂等发奖（`svc-billing` + `svc-lottery`）**：
   - 视频随热度增长多次复审（如点赞从 `80` 涨至 `600`）时，通过 `bounty_tier_payouts` 的 `UNIQUE(tenant_id, submission_id, tier_id)` 仅补发新解锁档位的差额奖励：
     - 固定金币：`svc-billing` `POST /api/billing/topup`（幂等键 `bounty-coin-<subNo>-<tierID>`）
     - 抽奖次数：`svc-lottery` `POST /api/lottery/tickets/grant`（幂等键 `bounty-draw-<subNo>-<tierID>`，未安装 `svc-lottery` 时自动优雅降级）

## 核心 HTTP 接口

| 方法与路径 | 鉴权 / Scope | 说明 |
| :--- | :--- | :--- |
| `GET /api/bounty/public/campaigns?tenant_id=1` | 公开 (`public_routes`) | 活动大厅、梯度奖励规则与优秀过审创作者视频展示墙 |
| `GET /api/bounty/me` | 登录用户 (`bounty.read`) | 当前创作者已领标签、投稿列表、已解锁档位与金币/抽奖汇总 |
| `GET /api/bounty/campaigns` | `bounty.read` | 查询当前租户悬赏活动及发放统计 |
| `POST /api/bounty/campaigns` | 租户管理员 (`bounty.admin`) | 创建悬赏活动与里程碑奖励梯度 |
| `PUT /api/bounty/campaigns/:code` | 租户管理员 (`bounty.admin`) | 更新悬赏活动与奖励梯度 |
| `POST /api/bounty/campaigns/:code/claim` | 创作者 (`bounty.submit`) | 领取活动专属 `#PF-XXXXXX` 防冒领标签 |
| `POST /api/bounty/submissions` | 创作者 (`bounty.submit`) | 提交公开视频 URL（含 SSRF 校验与 `canonical_video_key` 去重） |
| `POST /api/bounty/submissions/:subNo/inspect` | 创作者 / 审核员 | 触发合规公开元数据与标签自检 |
| `POST /api/bounty/submissions/:subNo/review` | 审核员 / 管理员 (`bounty.review`) | 核定互动数据并按新达标梯度差额发放金币与抽奖次数 |
| `GET /api/bounty/console` | 同源 Cookie SSO | 内嵌 Vue 3 + `pf-ui` 视频宣发悬赏管理与创作者工作台 |
