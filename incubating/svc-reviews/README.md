# `svc-reviews` — Trustpilot 口碑评价同步、自动邀评与好评发奖中心

`svc-reviews` (`/api/reviews`) 是面向海外多站点矩阵（`gameSites`、`clearfell`、`mmom` 等）的轻量级全栈 PlatFarm 插件，一站解决 **零首屏 LCP 阻塞的前台口碑展示 + SEO 结构化富结果**、**订单完结零明文 PII 自动邀评** 以及 **中立合规的已核验订单自动发奖**：

1. **零延迟前台口碑卡片 + Schema.org SEO JSON-LD (`GET /api/reviews/public/:siteKey/widget?locale=en`)**
   - 原生支持 **SHA-256 `ETag` (`304 Not Modified`)** 与站点级 **CORS** 白名单，彻底消除第三方 Trustpilot iframe 阻塞前台首屏 LCP。
   - 一次请求输出 `trust_score`（如 `4.9`）、`stars`（`5`）、`total_reviews`、`1..5★` 星级分布、官方评价页链接（`https://www.trustpilot.com/review/<domain>`）、精选/最新已验证评价，以及可直接注入 `<head>` 的 **Schema.org `AggregateRating` + `Review` JSON-LD**。

2. **订单完结自动邀评 (`POST /api/reviews/invitations`)**
   - 供 `svc-pay` / 交易核心服务 / `svc-desk` 或 OpenAPI 在订单完成时调用（按 `(tenant_id, site_key, order_no)` 严格幂等）。
   - **零明文 PII 入库**：`customer_email`（含 Gmail 点号与 `+tag` 归一化）进入内存即刻计算 64 位 SHA-256 `email_hash` 并擦除原字段，业务库与日志绝不落盘明文客户邮箱。
   - 若已在 `svc-config` 加密仓配置 Trustpilot 凭证（`tp_api_key` / `tp_api_secret` / `tp_access_token`），自动调用 `invitations-api.trustpilot.com` 生成绑定 `referenceId = order_no` 的专属邀评链接；未配置或网络异常时平滑降级至 `https://www.trustpilot.com/evaluate/<domain>?ref=<order_no>`，并可选联动 `svc-notify` 发送事务邀评邮件。

3. **评价同步、Webhook 常量时间验签与核验订单幂等发奖**
   - **主动增量同步 (`POST /api/reviews/units/:siteKey/sync`)**：经 `pfnet` 防 SSRF 客户端同步 Trustpilot Business Unit 评分、分布与最新评价。
   - **实时 Webhook (`POST /api/reviews/public/webhook/:siteKey`)**：按站点常量时间校验 `X-TP-Webhook-Token` / `Authorization: Bearer`（密钥密文托管于 `svc-config` + 本地 AES-256-GCM 降级，业务表仅存 SHA-256 哈希与前缀）。
   - **中立合规发奖引擎**：自动将评价 `reference_id` 匹配真实订单 `review_invitations`（亦支持买家登录态 `POST /api/reviews/claim` 校验订单归属认领）；支持配置 `reward_min_stars`（默认 `1★`，即奖励任何真实完单评价 `1..5★` 以符合 Trustpilot 中立激励规范），基于 `UNIQUE(tenant_id, site_key, external_review_id)` 与原子 CAS 状态机幂等联动 `svc-billing`（`tr-coin-<siteKey>-<extID>`）充值金币与 `svc-lottery`（`POST /api/lottery/tickets/grant`，`tr-draw-<siteKey>-<extID>`）发放抽奖券，重复 Webhook / 重复同步绝不双倍发奖。
