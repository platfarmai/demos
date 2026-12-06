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
