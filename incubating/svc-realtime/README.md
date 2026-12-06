# 多租户实时事件推送插件 (`svc-realtime`)

为 PlatFarm 业务应用提供开箱即用的**多租户实时推送通道**，同时支持浏览器原生 **SSE (`EventSource`)** 与**零第三方依赖 RFC 6455 标准 `WebSocket`**，内置持久化消息补偿账本与可选 **Redis RESP Pub/Sub 多副本横向广播总线**。

## 核心特性

1. **双传输协议 & 断线零漏消息续传**
   - `GET /api/realtime/stream?topics=default,orders`：标准 SSE 流，支持 `Last-Event-ID` 请求头或 `?sinceId=` 查询参数自动回放离线期间错过的持久化事件，并内置 `: ping` 保活。
   - `GET /api/realtime/ws?topics=default,orders`：零第三方依赖原生 RFC 6455 WebSocket 升级握手（`http.Hijacker`），支持客户端掩码 `Ping (0x9) -> Pong (0xA)` / `Close (0x8)` 控制帧与服务端低延迟文本帧投递。
2. **严格多租户隔离 & 慢消费者非阻塞保护**
   - 严格按 `tenantId` 隔离路由，支持租户全员主题广播（`userId=0`）或指定单用户定向投递（`userId>0`）。
   - 每个订阅连接采用有界缓冲通道 + 慢消费自动淘汰最旧帧策略，任何慢速或卡死浏览器连接**绝不阻塞发布端微服务**。
3. **单机零依赖 & 多主机平滑扩展 (`PF_REDIS_URL`)**
   - 未配置或 Redis 不可达时自动运行于进程内内存 Hub；配置 `PF_REDIS_URL`（如 `redis://redis:6379/0`）后自动启用原生 TCP RESP `PUBLISH/SUBSCRIBE pf:realtime:bus` 跨副本广播，并携带源节点标识防止本机重复投递。
4. **内置可视化实时调试台 (`/api/realtime/console`)**
   - 基于 `pfinertia` + Vue 3 + `pf-ui` 构建，支持实时查看在线连接、浏览器内 `EventSource` 毫秒级联调测试与投递历史审计。

## 后端微服务一行代码推送 (`sdk/go/pfclient`)

在你的业务插件 `plugin.yaml` 中声明权限：

```yaml
permissions:
  calls:
    - svc-realtime:publish
```

随后在 Go 代码中直接调用：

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
