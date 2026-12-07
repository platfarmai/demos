# svc-relay — 全渠道消息中转台 (Omnichannel Message Relay)

`svc-relay` 是面向 **PlatFarm** 的通用全渠道消息中转插件，将 **微信客服 (WeCom KF)**、**飞书机器人 (Feishu)**、**Discord Bot**、**嵌入式网页客服 (LiveChat)**、**通用 Webhook** 与 **零配置沙箱 (Sandbox)** 统一抽象为规范的 `Channel / Conversation / Message / ForwardRule` 模型。

## 核心设计

- **零重复密钥**：所有第三方平台 AppSecret、EncodingAESKey、Token 共享与回调验签均委托给 **`svc-connect`**，本服务不保存任何第三方凭证。
- **实时消息推送**：自动向 **`svc-realtime`** 推送 `livechat:<convNo>` 与 `relay:tenant:<tenantId>` 实时事件。
- **可插拔下游转发**：通过 `RelayForwardRule`（支持 `*`、`kind:wechat_kf`、渠道编码通配符以及 `service_token` / `hmac` / `none` 鉴权）将规范化入站事件扇出到下游消费者（例如智能客服工单 `svc-desk`：`http://svc-desk:8080/api/desk/internal/inbound`）。
- **轻量可嵌入 LiveChat**：内置无依赖 `GET /api/relay/public/widget.js`，使用绑定 `tenantId + convNo` 的 HMAC-SHA256 能力令牌保护访客会话（密钥优先从 `svc-config` 命名空间 `relay` 读取 `livechat_hmac_secret`，回退环境变量 `RELAY_LIVECHAT_SECRET`）。
- **可选媒体归档与审计**：支持经 `svc-file` 归档媒体载荷、经 `svc-audit` 记录合规审计。

## 核心 API 契约

### 公共 LiveChat（免 PlatFarm JWT，由 `X-LiveChat-Token` HMAC 令牌鉴权）
- `GET /api/relay/public/widget.js` — 嵌入式悬浮客服气泡脚本（支持 `data-channel`、`data-api-base`、`data-title`、`data-color`）
- `POST /api/relay/public/livechat/session` — 创建或恢复访客会话，返回 `{convNo, sessionToken, realtimeTopic, channelCode}`
- `GET /api/relay/public/livechat/messages?convNo=...` — 拉取会话消息（需 `X-LiveChat-Token` 或 `?token=`）
- `POST /api/relay/public/livechat/messages` — 访客发消息（自动推送 `svc-realtime` 并触发转发规则）

### 连接器入站与微信客服同步
- `POST /api/relay/internal/connector-event` — 接收来自 `svc-connect` 的规范化 `ConnectorEvent`（自动处理 `wecom` `kf_msg_or_event` 拉取、`feishu` `im.message.receive_v1`、`discord` `MESSAGE_CREATE`/`interaction` 与 `sandbox`/`webhook`）
- `POST /api/relay/channels/:code/sync-kf` — 经 `svc-connect` 代理调用 `/cgi-bin/kf/sync_msg` 拉取微信客服消息、去重并推进游标
- `POST /api/relay/channels/:code/inbound` — 认证直写入站消息（用于 `webhook`/`sandbox` 或联调测试）

### 规范化管理与出站发送
- `GET/POST/PATCH/DELETE /api/relay/channels`
- `GET /api/relay/conversations` · `GET /api/relay/conversations/:convNo/messages`
- `POST /api/relay/conversations/:convNo/send` — 按渠道类型自动分发至微信客服 `/cgi-bin/kf/send_msg`、飞书 `feishu-message`、Discord `discord-message`、LiveChat `svc-realtime` 或 Webhook 出站地址
- `GET/POST/PATCH/DELETE /api/relay/rules` · `GET /api/relay/forward-logs`
- `GET /api/relay/console` — Inertia Vue 3 + `pf-ui` 内嵌管理台

## 本地构建与验证（宿主机原生）

```powershell
# 1. 构建 Vue 3 + pf-ui 控制台
cd E:\work\demos\incubating\svc-relay\web
npm install --registry=https://registry.npmmirror.com --no-audit --no-fund
npm run build

# 2. Go 校验、单元测试与编译
cd E:\work\demos\incubating\svc-relay
$env:CGO_ENABLED="0"; $env:GOMAXPROCS="4"; $env:GOPROXY="https://goproxy.cn,direct"
go mod tidy
go vet ./...
go test -p 2 -parallel 2 -v ./...
go build -p 2 -o nul .
go build -p 2 -o nul ./tests/contract
```
