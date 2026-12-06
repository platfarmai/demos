# PlatFarm 统一多协议实时连接网关 (`svc-realtime` v0.2.0)

为 PlatFarm 业务应用提供开箱即用的**多租户、多协议实时连接网关**，在单一无状态 Hub 与持久化消息账本上统一承载 **SSE、全双工 RFC 6455 WebSocket、原生 TCP（NDJSON & 4 字节长度前缀）、原生 gRPC（Unary & 双向流）、原生 QUIC 双向流**，内置 **Presence 房间在线态与管理员踢人**、**上游事件到 HTTP RPC 路由分发**、**Prometheus `/metrics` 观测**以及可选 **Redis RESP Pub/Sub 多副本横向广播总线**。

## 协议矩阵

| 协议 | 接入端点 / 配置变量 | 传输与帧格式 | 鉴权方式 | 典型场景 |
| :--- | :--- | :--- | :--- | :--- |
| **SSE (`EventSource`)** | `GET /api/realtime/stream?topics=...` | `text/event-stream`，支持 `Last-Event-ID` / `?sinceId=` 断线重放 | `Authorization: Bearer` / `pf_access` Cookie / `?token=` | 浏览器单向推送、任务进度、AI 流式通知 |
| **Bidirectional WebSocket** | `GET /api/realtime/ws?topics=...` | 零依赖 RFC 6455 文本帧 JSON（`subscribe` / `unsubscribe` / `publish` / `rpc` / `ping`） | `Authorization: Bearer` / `pf_access` Cookie / `?token=` | Web IM 聊天室、协作文档、实时交易盘口 |
| **Native TCP** | `REALTIME_TCP_ADDR`（如 `:9090`） | 首字节自动探测：`{` -> **NDJSON**；否则 -> **4 字节大端 uint32 长度前缀**（最大 1 MiB） | 首帧 `op:"auth"`（RS256 JWT 或 `REALTIME_PROTOCOL_SECRET`） | 游戏服/IoT 终端/桌面长连接、低开销二进制网关 |
| **Native gRPC** | `REALTIME_GRPC_ADDR`（如 `:9091`） | `google.golang.org/grpc` 内置 JSON Codec（`platfarm.realtime.v1.RealtimeGateway`） | Metadata `authorization: Bearer` 或 `x-pf-protocol-secret` | 微服务间高性能推送、在线态查询、双向事件流 |
| **Native QUIC** | `REALTIME_QUIC_ADDR`（如 `:9443`） | `quic-go` UDP/TLS 1.3（ALPN `pf-realtime/1`），复用 NDJSON / 4 字节长度前缀帧 | 首帧 `op:"auth"`（RS256 JWT 或 `REALTIME_PROTOCOL_SECRET`） | 弱网移动端/边缘节点零队头阻塞多路复用流 |

> 所有协议共享同一个多租户 `Hub` 与持久化账本 `rt_messages`：任意通过 HTTP `/publish`、gRPC `Publish` 或客户端 `op:"publish"` 发出的事件，都会无缝跨协议投递到匹配的 SSE / WS / TCP / gRPC / QUIC 订阅端。

## 核心能力

### 1. Presence 房间在线态与管理员踢人
- 订阅以 `room:` 为前缀的主题（如 `room:lobby`、`room:order-123`）时，网关会在加入/离开/动态 `subscribe`/`unsubscribe`/踢出时自动向同租户房间广播轻量级 `presence.join` / `presence.leave` 事件。
- `GET /api/realtime/presence?topic=room:lobby`：查询在线去重用户数、总连接数、各协议分布及活跃订阅者详情。
- `POST /api/realtime/kick`（管理员）：按 `userId` 或 `clientId` 强制断开并清理连接（支持 SSE/WS/TCP/gRPC/QUIC）。

### 2. 上游事件到 HTTP RPC 分发 (`rt_routes`)
- 管理员通过路由规则 API 配置事件匹配规则（支持精确匹配 `order.lock` 与前缀通配 `chat.*`、租户级优先于全局 `tenantId=0`）：
  - `GET /api/realtime/routes`
  - `POST /api/realtime/routes` (`{"tenantId": 1, "eventPattern": "chat.*", "targetUrl": "http://svc-chat:8080/rpc", "timeoutMs": 5000, "enabled": true}`)
  - `DELETE /api/realtime/routes/:id`
- WS / TCP / gRPC `Stream` / QUIC 客户端发送 `{"op":"rpc","event":"chat.send","ackId":"a1","data":{...}}` 时，网关自动 `POST targetUrl`（携带 JSON `{tenantId, userId, username, protocol, event, data}` 与 `X-PF-Tenant-Id` / `X-PF-User-Id` / `X-PF-Username` / `X-PF-Protocol` 请求头），并将上游 JSON 响应封装为 `{"event":"__ack","ackId":"a1","data":...}` 回传给客户端。

### 3. 环境变量

| 变量 | 说明 |
| :--- | :--- |
| `REALTIME_DATABASE_URL` / `DATABASE_URL` | PostgreSQL 连接串（单测支持 `:memory:` SQLite） |
| `PF_REDIS_URL` | 可选 Redis RESP Pub/Sub 多副本横向广播地址 |
| `REALTIME_TCP_ADDR` | 可选原生 TCP 网关监听地址（如 `:9090`，未设置则不启动） |
| `REALTIME_GRPC_ADDR` | 可选原生 gRPC 网关监听地址（如 `:9091`，未设置则不启动） |
| `REALTIME_QUIC_ADDR` | 可选原生 QUIC 网关 UDP 地址（如 `:9443`，未设置则不启动） |
| `REALTIME_TLS_CERT` / `REALTIME_TLS_KEY` | QUIC TLS 证书路径（留空时自动生成内存临时 ECDSA P-256 证书） |
| `REALTIME_PROTOCOL_SECRET` | 可选内部协议共享密钥，供 TCP/gRPC/QUIC 内部客户端配合 `tenantId`/`userId` 鉴权 |

---

## 客户端接入示例

### 1. 前端零依赖浏览器 SDK (`client/pf-realtime.js`)

```js
import { createRealtimeClient, createSSEClient } from "./client/pf-realtime.js";

// 全双工 WebSocket（支持 mode: "auto" 或 fallbackToSSE: true 自动降级 SSE）
const client = createRealtimeClient({
  mode: "auto",
  topics: ["default", "room:lobby"],
  heartbeatMs: 25000,
});

client.on("presence.join", (data) => console.log("房间上线:", data));
client.on("order.paid", (data, meta) => console.log("订单事件 #" + meta.id, data));

// 动态订阅 / 退订主题
await client.subscribe(["orders", "room:vip"]);
await client.unsubscribe(["default"]);

// 客户端向本租户主题发布事件
await client.publish("room:lobby", "chat.msg", { text: "大家好" });

// 发起上游 HTTP RPC 调用并等待 __ack Promise
const reply = await client.rpc("chat.send", { roomId: "lobby", text: "hello" });
console.log("上游 RPC 响应:", reply);

// 纯 SSE 模式
const sse = createSSEClient({ topics: ["orders"], mux: true });
sse.onAny((event, data) => console.log("SSE:", event, data));
```

### 2. Native TCP 客户端（NDJSON 与 4 字节长度前缀）

**NDJSON 模式**（首字节为 `{`，每行一条 JSON）：

```json
{"op":"auth","ackId":"a1","token":"<RS256_JWT>","topics":["room:lobby"]}
{"op":"subscribe","ackId":"s1","topics":["orders"]}
{"op":"rpc","event":"order.lock","ackId":"r1","data":{"orderId":"ORD-1"}}
{"op":"ping"}
```

**4 字节大端长度前缀模式**（`[uint32 big-endian length][UTF-8 JSON payload]`，适合二进制协议栈）：
服务端检测到首字节不是 `{` 后，自动切换为长度前缀收发模式，所有推送事件与 `__ack` 均以 `[4-byte length][JSON]` 帧回传。

### 3. Native gRPC 客户端（JSON Codec，零 protoc 代码生成）

```go
conn, _ := grpc.NewClient(
    "svc-realtime:9091",
    grpc.WithTransportCredentials(insecure.NewCredentials()),
    grpc.WithDefaultCallOptions(grpc.CallContentSubtype("json")),
)
ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
    "authorization", "Bearer "+jwtToken,
    "x-pf-topics", "room:lobby",
))
// 1. Unary Publish:   /platfarm.realtime.v1.RealtimeGateway/Publish
// 2. Unary Presence:  /platfarm.realtime.v1.RealtimeGateway/Presence
// 3. Server Stream:   /platfarm.realtime.v1.RealtimeGateway/Subscribe
// 4. Bidi Stream:     /platfarm.realtime.v1.RealtimeGateway/Stream
```

### 4. Native QUIC 客户端（ALPN `pf-realtime/1`）

```go
qConn, _ := quic.DialAddr(ctx, "svc-realtime:9443", &tls.Config{
    NextProtos: []string{"pf-realtime/1"},
    MinVersion: tls.VersionTLS13,
}, nil)
stream, _ := qConn.OpenStreamSync(ctx)
// 直接按 NDJSON 或 4 字节长度前缀发送 auth / subscribe / publish / rpc / ping 帧！
```

### 5. 后端微服务推送 (`sdk/go/pfclient`)

```go
err := pfclient.FromEnv().RealtimePush(ctx, pfclient.RealtimePushRequest{
    TenantID: claims.TenantId,
    UserID:   claims.UserId, // 0 表示向当前租户该主题全员广播
    Topic:    "orders",
    Event:    "order.paid",
    Data:     map[string]any{"orderNo": "ORD-2026-001", "amount": 9900},
})
```

## 一键安装

```bash
./tools/pctl/pctl.exe install ../demos/incubating/svc-realtime
```
