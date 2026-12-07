# `svc-connect` — PlatFarm 统一第三方平台连接器与 Webhook 扇出中心

`svc-connect` 是 PlatFarm 的通用第三方生态连接器插件，面向 **微信公众号 (`wechat_mp`)、企业微信 / 微信客服 (`wecom`)、飞书 / Lark (`feishu`)、Discord (`discord`)** 与 **Sandbox 沙箱 (`sandbox`)**，集中解决多微服务协作时的三大痛点：

1. **零明文凭证入库（基于 `svc-config`）**：`connect_apps` 仅保存应用元数据、上游地址与 `config_namespace` 指针（如 `connect.wechat_main`）；运行时通过 `pfclient.ConfigNamespace` 按需读取密文，支持 `keyMap` 键名重映射与 `PF_CONNECT_<UPPER_APP_KEY>_<KEY>` 环境变量兜底，**绝不落库、绝不在 API/UI 中回显**。
2. **Single-Flight 分布式共享 Access Token**：通过 PostgreSQL 共享表 `connect_token_cache` + 按 `(tenant_id, app_key)` 内存 Single-Flight 合并，多服务/多副本并发请求只触发 **1 次** 上游换票，TTL < 300s 主动预刷新，彻底消除微信/企微/飞书 Token 互踢失效问题。
3. **单 Callback URL 多下游事件扇出**：统一公开入口 `GET/POST /api/connect/webhooks/:provider/:appKey` 完成验签、挑战握手与 AES-256-CBC / Ed25519 解密，按 `(tenant_id, app_key, external_event_id)` 幂等去重后，依据 `connect_webhook_routes`（支持精确、前缀 `message.*`、通配 `*`）扇出标准化 `ConnectorEvent` JSON，并完整记录投递日志与支持一键重放。
4. **认证代理与高频动作封装**：`POST /api/connect/apps/:appKey/proxy` 自动注入平台凭证，并在遭遇 HTTP `401`、微信/企微 `40001 / 42001 / 40014` 或飞书 `99991663 / 99991661` 时 **自动强刷 Token 并重试一次**；开箱提供微信菜单发布、微信模板消息、飞书 IM 消息与 Discord 频道消息动作接口。

---

## 与 PlatFarm 生态服务的标准协同方式

| 协同服务 | 职责分工 | 联动方式 |
| :--- | :--- | :--- |
| **`svc-config`** | 加密凭证保险库（AES-256-GCM） | 在 `svc-config` 命名空间（如 `connect.wechat_main`）保存 `app_id` / `app_secret` / `token` / `encoding_aes_key` / `encrypt_key` / `public_key` / `bot_token`；`svc-connect` 运行时通过 `svc-config:read` 按需拉取 |
| **`svc-oauth`** | 面向终端用户的 OAuth2/OIDC 社交登录 | `svc-oauth` 负责用户登录态签发（WeChat / Feishu / Discord 登录），`svc-connect` 负责平台级机器 Token、事件回调扇出与服务端 API 主动调用，两者可复用同一 `svc-config` 凭证命名空间 |
| **`svc-relay`** | 业务事件编排、消息中继与自动化工作流 | 在 `svc-connect` 新增 `WebhookRoute`（`eventPattern: "*"` 或 `"message.*"`，`targetUrl: "http://svc-relay:8080/api/relay/internal/connector-event"`，`authMode: "service_token"`），实现单回调多业务复用 |
| **`svc-desk`** | 多渠道在线客服与工单工作台 | 将企微微信客服 `event.kf_msg_or_event`、公众号消息 `message.*` 或飞书会话事件扇出至 `svc-desk`，坐席回复时经 `svc-connect` 代理或动作接口发出，共享同一份稳定 `access_token` |

---

## 推荐 `svc-config` 凭证键规范

| Provider | `svc-config` 常用键名 |
| :--- | :--- |
| `wechat_mp` | `app_id`, `app_secret`, `token`, `encoding_aes_key`（安全模式可选） |
| `wecom` | `corp_id`（或 `app_id`）, `corp_secret`（或 `app_secret`）, `token`, `encoding_aes_key`（43 位 Base64） |
| `feishu` | `app_id`, `app_secret`, `encrypt_key`, `verification_token` |
| `discord` | `public_key`（64 位 hex Ed25519 公钥）, `bot_token` |
| `sandbox` | `webhook_secret`（可选，开启后校验 `X-Connect-Signature: sha256=...`） |

---

## 核心 API 速查

- **应用管理**：`GET/POST /api/connect/apps`、`PUT/PATCH/DELETE /api/connect/apps/:appKey`
- **共享 Token**：`POST /api/connect/apps/:appKey/token`（`{"forceRefresh": false}`）
- **认证代理**：`POST /api/connect/apps/:appKey/proxy`（`{"method","path","query","headers","body","authMode"}`）
- **高频动作**：
  - `POST /api/connect/apps/:appKey/actions/wechat-menu`
  - `POST /api/connect/apps/:appKey/actions/wechat-template`
  - `POST /api/connect/apps/:appKey/actions/feishu-message`
  - `POST /api/connect/apps/:appKey/actions/discord-message`
- **公开 Webhook 入口**：`GET/POST /api/connect/webhooks/:provider/:appKey`
- **扇出路由 / 事件 / 重放**：`GET/POST /api/connect/routes`、`PATCH/DELETE /api/connect/routes/:id`、`GET /api/connect/events`、`GET /api/connect/deliveries`、`POST /api/connect/deliveries/:id/replay`、`POST /api/connect/events/:id/replay`
- **管理控制台**：`/api/connect/console`（Inertia.js + Vue 3 + `pf-ui`）

---

## 安装与本地验证

```bash
# 1. 构建管理台前端
cd web && npm install --registry=https://registry.npmmirror.com && npm run build && cd ..

# 2. 宿主机编译与单元测试（SQLite :memory:，零 Docker 依赖）
CGO_ENABLED=0 GOMAXPROCS=4 GOPROXY=https://goproxy.cn,direct go test -p 2 -parallel 2 -v ./...

# 3. 安装至 PlatFarm 实例（单库自动隔离至 svc_connect Schema + Kong 零停机热更新）
pctl install ../demos/incubating/svc-connect
```
