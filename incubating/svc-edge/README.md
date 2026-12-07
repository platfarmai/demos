# `svc-edge` — PlatFarm 零 VPN 应用层异地边缘算力连接器

`svc-edge` 为 PlatFarm 提供企业级、安全合规的 **应用层混合边缘算力连接器与反向中继中心**（对标 Kubernetes Konnectivity / GitHub Self-Hosted Runner / Azure Hybrid Connection 架构），用于将高校实验室 NAT、企业私有机房或异地工作站上的本地 AI 推理与算力服务（如 `Ollama`、`vLLM`、`ComfyUI`、`Vision`）安全接入云端平台。

---

## 1. 安全与合规架构边界（Zero-VPN）

- **零三层 VPN / 零内网桥接**：不创建 `TUN/TAP` 虚拟网卡，不桥接三层子网，无需 `root`、`--privileged` 或 `CAP_NET_ADMIN` 特权。
- **零 UDP / STUN 端口扫描**：边缘节点仅发起单条标准出站 RFC 6455 WebSocket（`ws://` / `wss://`，走标准 443 网关入口 `/api/edge/public/tunnel`），天然兼容校园网/企业防火墙与正向代理。
- **零横向移动风险（Origin & Prefix Locking）**：
  - 边缘端通过 `--expose ollama=http://127.0.0.1:11434` 显式绑定本机具名服务，禁止任意内网 IP 代理、禁止跟随本地 302 重定向、自动剥离 `..` 路径穿越；
  - 云端管理员显式配置 `allowedCapabilities` 白名单，实际可路由能力取 **`allowedCapabilities ∩ exposedTargets`** 交集。
- **零平台凭据泄露**：云端向边缘隧道下发请求前强制剥离 `Authorization`、`Cookie` 与全部 `X-PF-*` 平台内部头；准入令牌 `pf_edge_<48hex>` 仅在签发/轮换时返回一次，数据库仅持久化 SHA-256 哈希。

---

## 2. 核心接口与能力路由

| 路由 | 权限 / Scope | 说明 |
| :--- | :--- | :--- |
| `GET /api/edge/public/tunnel` | `pf_edge_*` SHA-256 令牌 | 边缘 Agent 单向 WebSocket 多路复用接入端点 |
| `GET /api/edge/nodes` | `operator` / `edge.read` | 查询当前租户边缘节点、在线状态、实时 RTT 与生效能力交集 |
| `POST /api/edge/nodes` | `admin` / `edge.admin` | 注册边缘节点并一次性签发 `pf_edge_*` 令牌与 CLI/Docker 接入命令 |
| `PATCH /api/edge/nodes/:nodeKey` | `admin` / `edge.admin` | 动态调整节点备注或 `allowedCapabilities`（实时同步在线会话） |
| `POST /api/edge/nodes/:nodeKey/revoke` | `admin` / `edge.admin` | 秒级吊销节点令牌并立即强制关闭其活跃 WebSocket 隧道 |
| `POST /api/edge/nodes/:nodeKey/rotate-token` | `admin` / `edge.admin` | 轮换签发新令牌并断开旧连接 |
| `POST /api/edge/pool/:capability/invoke` | `operator` / `edge.invoke` | 按最低 `rtt_ms` 自动路由调用当前租户具备 `:capability` 的在线节点 |
| `ANY /api/edge/pool/:capability/proxy/*subpath` | `operator` / `edge.invoke` | 能力池透明 HTTP 反向代理 |
| `ANY /api/edge/nodes/:nodeKey/proxy/:capability/*subpath` | `operator` / `edge.invoke` | 指定在线节点透明 HTTP 反向代理 |
| `GET /api/edge/invocations` | `operator` / `edge.read` | 查询边缘调用审计与耗时诊断流水 |
| `GET /api/edge/console` | 同源 Cookie SSO | 内嵌 4-Tab 管理与在线联调控制台 (`pfinertia` + Vue 3 + `pf-ui`) |

---

## 3. 边缘端单二进制接入示例（`--agent` 模式）

同一个编译产物同时支持云端 Hub 模式（默认）与轻量边缘连接器模式（`--agent`，支持 `1s -> 30s` 抖动指数退避自动重连）：

```bash
# 宿主机直接运行（零依赖、免 root）
./svc-edge --agent \
  --hub wss://gw.example.com/api/edge/public/tunnel \
  --token pf_edge_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx \
  --expose ollama=http://127.0.0.1:11434 \
  --expose vllm=http://127.0.0.1:8000
```
