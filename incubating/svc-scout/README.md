# `svc-scout` — 合规网页提纯与多源行业资讯情报中心插件

`svc-scout` 是构建在 **PlatFarm** 微服务底座之上的企业级公开网页提纯（Clean Markdown Reader）与多模式行业资讯订阅采集中心插件，原生集成 `pform` 多租户隔离存储、`pfinertia` + Vue 3 + `pf-ui` 四标签管理台，以及 `svc-mesh`、`svc-rag`、`svc-io`、`svc-realtime`、`svc-audit` 全链路生态联动。

---

## 核心特性

1. **四重合规与安全护栏（`compliance.go`）**
   - **防 SSRF 纵深防御**：默认拒绝回环地址、RFC1918 私网网段、链路本地元数据网段（`169.254.0.0/16`）与容器内部单段主机名，并在重定向与建连阶段二次复核。
   - **`robots.txt` 君子协定缓存校验**：自动按源站缓存 `<origin>/robots.txt`（15 分钟 TTL），解析 `User-agent: PlatFarmScout` 与 `User-agent: *` 规则，对受限路径返回 `disallowed_by_robots`。
   - **礼貌速率与租户域名日配额**：基于 `scout_quotas` (`<tenant_id>:<host>:<YYYY-MM-DD>`) 控制单域名每日请求上限，并内置同域名最小抓取间隔。
   - **挑战门即刻停机告警（零绕过原则）**：内置 `detectChallengeGate` 检测器，遇到 Cloudflare Turnstile、`cf-mitigated: challenge`、`<title>Just a moment...</title>`、reCAPTCHA、hCaptcha 等人机验证门禁时，**立即终止抓取且绝不重试或绕过**，记录 `blocked_by_challenge` (`human_or_official_feed_required`) 并通过 `svc-realtime` 推送 `scout.challenge_blocked` 诊断通知，引导改用官方 RSS/Sitemap/API 或人工授权。

2. **双层渲染与高纯度 Clean Markdown 抽取（`reader.go`）**
   - **L1 极速条件 HTTP**：默认零 CGO 运行，支持 `If-None-Match` / `If-Modified-Since` 与 `304 Not Modified` 增量命中。
   - **L2 可选动态渲染沙箱桥接 (`SCOUT_BROWSER_URL`)**：在 `browser` 模式，或 `auto` 模式下检测到 SPA 空壳（如 `<div id="app"></div>` 且正文不足 80 字符）时，自动委托 `<SCOUT_BROWSER_URL>/render` 获取渲染后 DOM 与合法拦截的前端数据包 `capturedPackets`；未配置时平滑回退 L1。
   - **正文去噪与八爪鱼式字段规则**：基于 `golang.org/x/net/html` 剔除 `<script>/<style>/<nav>/<footer>/<aside>/<form>` 等噪音节点，转换标题、列表、代码块、引用、GFM 表格、链接与图片为高纯度 Clean Markdown，并支持声明式 CSS 选择器 + 属性 + 正则捕获组提取结构化 JSON。

3. **三模式增量采集流水线与生态闭环（`pipeline.go`）**
   - **`rss`**：同时兼容 RSS 2.0、Atom 1.0 与 JSON Feed，摘要过短时在配额允许范围内自动补抓全文。
   - **`sitemap`**：解析 `<urlset><url><loc>` 并按可选正则过滤详情页增量入库。
   - **`list_detail`**：八爪鱼式「列表页发现同源链接 → 正则筛选 → 去重拉取详情页 → 字段规则提取」。
   - **自动下游投递**：按源配置一键将新采集的 Clean Markdown 灌入 `svc-rag` 知识库集合（自动标记 `rag_synced = true`），并将正文首图分发至 `svc-io` 离线归档。

---

## v0.2.0 新增

> 全部向后兼容：旧字段、旧响应与旧调用方式保持不变；新增迁移 `migrations/002_feeds.sql`（仅追加列与索引，绝不修改 `001`）。

1. **增量游标 `sinceId` 与过滤器（`GET /api/scout/items`）**
   - `sinceId=<int>`：返回 `id > sinceId` 的条目，按 `id` **升序**，仍按租户隔离、`perPage ≤ 100`，此时忽略 `page`。响应额外包含 `sinceId`、`nextSinceId`（本页最大 id；无数据时原样返回传入的 `sinceId`）与 `hasMore`。消费方循环 `sinceId = nextSinceId` 即可无遗漏拉取。
   - `tag=<string>`：仅返回其来源带有该标签的条目（大小写不敏感，按来源当前标签匹配）。
   - `matched=1`：仅返回命中来源关键词（`matchedKeywords` 非空）的条目。
   - 三者可与原有 `sourceId` / `q` 任意组合；不带 `sinceId` 时仍是原来的 `id DESC` 分页。
   - 每个条目 JSON 新增：`tags`（来源标签）、`lang`、`matchedKeywords`（并保留 `id`、`sourceId`、`title`、`canonicalUrl`、`markdown`、`summary`、`publishedAt` 等原字段）。

2. **源元数据（创建 / 更新 / 列表 JSON）**

   | 字段 | 类型 | 说明 |
   | :--- | :--- | :--- |
   | `tags` | `string[]` | 来源标签，去空白、大小写不敏感去重，最多 32 个 |
   | `keywords` | `string[]` | 关注关键词，最多 64 个，用于入库时命中计算 |
   | `lang` | `string` | 语言代码，如 `en`、`zh`、`zh-cn`（`zh_CN` 自动规范化）；为空时入库条目按正文启发式识别 `zh/ja/ko/en` |
   | `intervalMinutes` | `int` | 内置调度间隔（分钟），`0` = 仅手动触发，上限 43200 |
   | `nextRunAt` | `time`（只读） | 下一次调度时间；设置 `intervalMinutes > 0` 时置为“立即到期”，置 `0` 时清空 |

   `PUT /api/scout/sources/:id` 仅更新请求中出现的上述字段。列表在库中以 JSON 文本存储（`tags_json` / `keywords_json` / `matched_keywords_json`），与 `extract_rules_json`、`images_json` 风格一致。

3. **关键词命中**：来源配置了 `keywords` 时，入库时对「标题 + Clean Markdown」做大小写不敏感匹配，结果写入条目 `matchedKeywords`。未命中的条目照常入库，过滤交给 `matched=1`。

4. **跨源内容哈希去重**：在保留 `(tenant_id, canonical_url)` 唯一约束的基础上，入库前若同租户已存在相同且非空的 `content_hash`（标题 + 正文 SHA-256），则跳过并计入运行结果 `skippedDuplicates`（区别于 URL 已存在的 `skippedExisting`）。正文为空的条目不参与哈希去重。

5. **逐条实时事件 `scout.item.created`**：在原有 `scout.run.completed` 之外，每条新入库条目经 `svc-realtime` 推送到 topic `scout`（单页 `/extract` + `saveItem` 新入库也会推送）。推送为尽力而为（单次 3s 超时，失败绝不影响采集），**每次运行最多推送前 50 条**以防事件洪泛，实际推送数见运行结果 `itemEventsPublished`。载荷：

   ```json
   {
     "id": 128, "sourceId": 7, "sourceName": "Robotics Weekly",
     "title": "Robots Expand", "url": "https://example.com/a", "canonicalUrl": "https://example.com/a",
     "lang": "en", "tags": ["robotics"], "matchedKeywords": ["humanoid"],
     "publishedAt": "Tue, 01 Dec 2026 08:00:00 GMT"
   }
   ```

6. **内置调度器（多副本安全、零新增依赖）**：后台循环每 `SCOUT_SCHEDULER_TICK_SECONDS`（默认 60）秒挑选 `enabled = true`、`interval_minutes > 0` 且 `next_run_at` 为空或已到期的来源，并以乐观条件更新认领：`UPDATE scout_sources SET next_run_at = now + interval WHERE id = ? AND (next_run_at IS NULL OR next_run_at <= now)`，**仅 `RowsAffected == 1` 的副本执行**（PostgreSQL 与 SQLite 通用，多副本不会重复跑同一来源）。调度运行使用**来源自身的 `tenant_id`**（修复经 `svc-jobs` 服务 token 触发时回落到租户 1 的问题），并写入 `scout.source.scheduled_run` 审计。收到 SIGTERM 进入 draining 后停止认领新来源，等待进行中的运行在优雅停机窗口内结束。

7. **写操作 RBAC**：创建 / 更新 / 删除来源、触发运行（`/sources/:id/run`、`/sources/run`）与删除条目需要**平台 `admin` 角色**（`roles.bootstrap: platform-admin=admin` 即插件 admin），或纯服务 token（`svc-mesh` MCP、`svc-jobs` 等）；否则返回 `403 {"error": "admin role required"}`。OBO 调用（服务 token + `X-PF-User-Token`）按被代表用户的角色判定。读接口（`/sources`、`/items`、`/quotas`、`/extract`、`/me`）对租户内任意用户开放；`/me` 与管理台共享属性新增 `canWrite`。

### 运行时环境变量

| 变量 | 默认 | 说明 |
| :--- | :--- | :--- |
| `SCOUT_SCHEDULER` | 开启 | 设为 `off`（或 `0`/`false`/`disabled`）关闭内置调度器，例如仅用 `svc-jobs` 外部触发时 |
| `SCOUT_SCHEDULER_TICK_SECONDS` | `60` | 调度扫描间隔（秒） |
| `SCOUT_MIN_HOST_INTERVAL_MS` | 内置值 | 同域名最小抓取间隔（毫秒） |
| `SCOUT_ALLOW_PRIVATE_FETCH` | 关闭 | **仅限测试**：允许抓取回环 / 私网地址，生产环境切勿开启 |
| `SCOUT_BROWSER_URL` | 空 | 可选 L2 渲染 Worker |

> [!IMPORTANT]
> 服务凭据：`PF_CLIENT_ID` / `PF_CLIENT_SECRET` 未单独配置时会回落到根 `.env` 中的值（即 `svc-oauth` 的凭据）。运维请显式设置作用域变量 `SVC_SCOUT_PF_CLIENT_ID` / `SVC_SCOUT_PF_CLIENT_SECRET`，确保 `svc-scout` 以自身身份调用 `svc-rag` / `svc-realtime` / `svc-audit`。

---

## 快速安装与本地测试

```powershell
# 安装插件至 PlatFarm 集群（自动建表/建 Schema、执行契约测试并热重载 Kong 路由）
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-scout

# 宿主机零 CGO 端到端单元测试（纯内存 SQLite + Mock 目标站/RAG/Browser Worker）
$env:GOTOOLCHAIN="local"
$env:GOPROXY="https://goproxy.cn,https://proxy.golang.org,direct"
$env:GOMAXPROCS="2"
$env:CGO_ENABLED="0"
go vet ./...
go test -v -p 1 -parallel 1 ./...
```
