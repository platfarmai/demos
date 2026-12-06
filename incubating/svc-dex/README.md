# `svc-dex` — 非托管多链 DEX 聚合路由与 EIP-712 链下签名订单簿插件

`svc-dex` 是构建在 **PlatFarm** 上的生产级、**100% 非托管（Non-Custodial）** 去中心化交易聚合路由与免 Gas 链下签名订单簿插件：

- **绝对非托管安全边界**：`svc-dex` 绝不保存用户私钥、绝不托管用户链上资产、绝不代签任何交易。所有闪兑与撮合仅输出指向白名单结算/路由合约的**未签名交易载荷（Unsigned Calldata）**，最终签名权始终掌握在用户自有钱包（MetaMask / Rabby / Phantom / 硬件钱包）手中。
- **纯 Go 零 CGO 密码学验签引擎（Engine A）**：
  - 原生精确实现 **EIP-712 TypedData (`\x19\x01 || domainSeparator || structHash`)** 编码、`secp256k1` `ecrecover` 公钥恢复、EIP-55 校验和地址校验以及 **EIP-2 低 `s` 防签名延展性**校验。
  - 原生支持 **Solana `Ed25519` Base58** 链下订单验签与 **ERC-20 限价单 / ERC-721 NFT 挂单 / SPL 限价单**。
  - 吃单撮合在数据库事务内执行 `open -> reserved` 原子锁单（10 分钟预留窗口防并发抢单），并实时编码 `fulfillOrder(...)` 未签名 ABI Calldata。
  - 可选联动 `svc-chain` 核验挂单方链上实时余额（`ChainBalanceOf`）与 NFT 持有人权限（`ChainOwnerOf`），联动 `svc-realtime` 实时广播盘口事件，联动 `svc-audit` 记录全链路审计。
- **多链恒定乘积 AMM 聚合路由与风控熔断引擎（Engine B）**：
  - 使用 `math/big` 256 位精确整数算术同时评估单跳池（`TokenIn -> TokenOut`）与两跳跨池路径（如 `WBTC -> USDC -> ETH`），支持接入外部聚合报价源（`DEX_UPSTREAM_QUOTE_URL`，自动复用 `PF_OUTBOUND_PROXY`）。
  - **三级硬风控护栏**：滑点硬封顶（`slippageBps <= 500`，即 5%）、价格冲击熔断器（`priceImpactBps <= 1000`，即 10%）、路由合约严格白名单校验（`allowlisted == true`）。
  - 自动编码标准 EVM Router `swapExactTokensForTokens` (`0x38ed1739...`) 未签名 Calldata。
- **DeFAI 智能体网格就绪（MCP + HITL 人工审批闸门）**：
  - 向 `svc-mesh` 自动暴露 `dex.get_swap_quote`、`dex.query_orderbook`、`dex.build_swap_tx`（`approval_required: true`）、`dex.prepare_order_match`（`approval_required: true`）。

## 快速验证与安装

```powershell
# 本地零 CGO 静态检查与全量测试（含真实 secp256k1 EIP-712 签名验签与多跳寻优测试）
$env:GOTOOLCHAIN="local"; $env:CGO_ENABLED="0"; $env:GOMAXPROCS="4"
go vet ./...
go test -v -p 2 -parallel 2 ./...

# 安装至 PlatFarm 实例并零停机热重载网关路由
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-dex
```
