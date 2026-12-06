# `svc-chain` — 100% 非托管多链 RPC 容灾网关与 Reorg-Safe 事件索引器插件

`svc-chain` 是 PlatFarm 官方第一方 Web3 基础设施插件（挂载路径 `/api/chain`），严格遵循 **100% 非托管（Non-Custodial）** 安全边界：**绝不生成、存储或导入任何私钥与助记词**，仅提供高可用链上状态读取、多链资产持有权核验、ENS/`.sol` 域名解析、客户端已签名裸交易广播中继，以及防分叉回滚（Reorg-Safe）的合约事件索引。

## 核心特性

1. **健康感知多节点自动容灾（Failover RPC Pool）**
   - 内置预置网络：`ethereum` (1)、`base` (8453)、`arbitrum` (42161)、`optimism` (10)、`polygon` (137)、`bsc` (56)、`solana` (0) 以及零配置确定性沙箱链 `sandbox` (31337)。
   - 按 `(priority ASC, ewma_ms ASC)` 动态路由请求；上游节点超时、HTTP `429` 或 `5xx` 时自动累加 `fail_count`，连续失败 3 次即触发 **30 秒熔断保护** 并零感知切换至下一健康备用节点。
   - 内置防 SSRF 私网/元数据地址拦截，原生兼容 `PF_OUTBOUND_PROXY` 出网代理。
2. **100% 非托管安全红线**
   - `POST /api/chain/rpc/call` 严格执行白名单，仅放行只读 JSON-RPC 方法；对 `eth_sendTransaction`、`personal_sign`、`eth_sign`、`eth_accounts`、`importRawKey` 等任何触碰密钥/托管签名的方法一律返回 `403 Forbidden`。
   - `POST /api/chain/tx/broadcast-raw` 仅转发客户端本地完成签名的裸交易字节流（`eth_sendRawTransaction` / `sendTransaction`），并联动 `svc-audit` 留存合规审计轨迹。
3. **纯 Go 零 CGO ABI 引擎与 `pfclient` 强类型契约**
   - 纯 Go `Keccak-256`、EIP-55 大小写校验和地址格式化、EIP-137 ENS `namehash` 递归解析。
   - 无缝对接 `sdk/go/pfclient` 的 `ChainOwnerOf`、`ChainBalanceOf`、`ChainResolveName`、`ChainReadCall`，内置 15 秒内存读缓存。
   - 向 `svc-mesh` 自动暴露 4 个标准 MCP 工具：`chain.query_owner_of`、`chain.query_balance`、`chain.resolve_name`、`chain.list_events`。
4. **防区块重组（Reorg-Safe）合约事件索引器**
   - 支持配置 `confirmations_required`（默认 6 块安全深度）与 `chain_block_checkpoints` 区块哈希检查点。
   - 同步时自动核验 `last_synced_block` 哈希连续性：一旦检测到链分叉重组（Reorg），立即将受影响区块事件标记为 `reorged`、通过 `svc-realtime` 推送 `chain.event.reorged` 告警，并自动回退游标至分叉点重新索引主链确认事件（`chain.event.confirmed`）。

## 快速安装与验证

```powershell
# 本地零 CGO 单元测试（SQLite :memory: + 容灾故障注入 + Reorg 分叉回滚测试）
$env:CGO_ENABLED="0"
go test -v -p 2 -parallel 2 ./...

# 热安装至 PlatFarm 网关
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-chain
```
