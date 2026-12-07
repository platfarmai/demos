<div align="center">

# PlatFarm Demos & Incubator

**PlatFarm 官方业务插件孵化器与已毕业应用展厅**  
*通用底座保持极薄纯净 · 实验业务在此敏捷孵化 · 成熟应用毕业独立建仓并入商城自由流通*

[![CI](https://github.com/platfarmai/demos/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/demos/actions/workflows/ci.yml)
[![Platform](https://img.shields.io/badge/Base-platfarmai%2Fplatfarm-00ADD8)](https://github.com/platfarmai/platfarm)
[![Marketplace](https://img.shields.io/badge/Market-platfarmai%2Fmarket--index-6366F1)](https://github.com/platfarmai/market-index)

[English](README.md) · **简体中文** · [已毕业应用索引](graduated/README.md)

</div>

---

## 1. 仓库定位：三层插件演进生命周期

为了确保 [`platfarmai/platfarm`](https://github.com/platfarmai/platfarm) 通用底座始终保持**纯净、无状态、随时可多机横向扩展**，所有垂直领域应用、行业套件与实验性业务插件均遵循以下三阶段生命周期，**绝不直接塞入通用底座**：

```mermaid
flowchart LR
    A["🧪 阶段一：孵化期 (Incubating)<br/>本仓库 incubating/*<br/>快速验证业务闭环与契约"] -->|"生产就绪 / 独立发版"| B["📦 阶段二：毕业独立建仓 (Graduated)<br/>如 platfarmai/platfarm-cms<br/>独立版本 · 独立镜像 · 独立迭代"]
    B -->|"pctl publish / PR 审查"| C["🏪 阶段三：商城自由流通 (Marketplace)<br/>platfarmai/market-index<br/>Digest 锁定 · 零停机热插拔安装"]
```

---

## 2. 项目全景目录

### 2.1 🧪 孵化中插件（`incubating/` —— 源码在本仓库）

处于原型迭代或内部验证阶段、尚未单独拆分仓库的完整业务插件：

| 插件 ID | 目录 | 网关挂载 | 技术栈 | 功能简介 |
| :--- | :--- | :--- | :--- | :--- |
| **`svc-mesh`** | [`incubating/svc-mesh`](incubating/svc-mesh) | `/api/mesh` | Go + MCP/A2A + `pf-ui` | 零 Sidecar **智能体网格中枢**：自动汇聚全平台 `mcp_tools`、暴露 MCP JSON-RPC 2.0 与 Google A2A 委派协议，内置 OBO 租户隔离、跳数防死循环、预算熔断与高危操作人工审批闸门 |
| **`svc-pay`** | [`incubating/svc-pay`](incubating/svc-pay) | `/api/pay` | Go + Inertia Vue + `pf-ui` | 多渠道收付退查插件：统一封装 Stripe、PayPal、微信支付 v3、支付宝、易支付与零配置沙箱收银台，支持收款、原路退款、打款转账、主动查单与 OpenAPI 接入 |
| **`svc-sub`** | [`incubating/svc-sub`](incubating/svc-sub) | `/api/sub` | Go + Inertia Vue + `pf-ui` | SaaS 商业化套餐订阅与卡密核销插件：内置多档套餐权益、周期续订顺延、批量生成促销兑换码（`PF-XXXX-XXXX`）并联动 `svc-pay` 收单与 `svc-billing` 幂等发点 |
| **`svc-rag`** | [`incubating/svc-rag`](incubating/svc-rag) | `/api/rag` | Go + Inertia Vue + `pf-ui` | 企业多租户知识库与混合检索插件：智能段落切片、双模 Embedding（`svc-ai` + 零依赖本地特征投影）与 BM25 × Vector RRF 混合召回 |
| **`svc-scout`** | [`incubating/svc-scout`](incubating/svc-scout) | `/api/scout` | Go + Readability/RSS + `pf-ui` | 外部情报侦察与资讯提纯插件：HTML 降噪转 Clean Markdown、RSS/Sitemap/八爪鱼式列表→详情流水线、`robots.txt` 与配额合规护栏、可选 SPA 浏览器渲染桥接，自动同步 `svc-rag` 与 `svc-mesh` |
| **`svc-realtime`** | [`incubating/svc-realtime`](incubating/svc-realtime) | `/api/realtime` | Go + SSE/WS/TCP/gRPC/QUIC + `pf-ui` | 统一多协议长连接与实时网关插件：一套多租户 Hub 承载 SSE、全双工 WebSocket、TCP、gRPC 与 QUIC，支持房间 Presence、上行 RPC 与 Redis 跨机广播 |
| **`svc-edge`** | [`incubating/svc-edge`](incubating/svc-edge) | `/api/edge` | Go + WSS Multiplexer + `pf-ui` | 零 VPN 异地边缘算力反向连接器插件：单一标准 HTTPS/WSS 443 出站多路复用流（免虚拟网卡特权、零 UDP 打洞告警、仅代理显式绑定本机端口防横向渗透） |
| **`svc-io`** | [`incubating/svc-io`](incubating/svc-io) | `/api/io` | Go + Native XLSX/CSV + `pf-ui` | 异步批量导入导出插件：两阶段租约后台队列、零 CGO 原生 `.xlsx`/防乱码 CSV/JSONL 编解码，深度联动 `svc-file` 预签名归档与失败行报告下载 |
| **`svc-crypto`** | [`incubating/svc-crypto`](incubating/svc-crypto) | `/api/crypto` | Go + WebCrypto + `pf-ui` | 双向接口加密通信与防重放隧道插件：ECDH P-256 / PSK 动态协商、全密文网关代理（隐藏真实 URL 与参数，目标服务零改代码）与平滑密钥轮换 |
| **`svc-chain`** | [`incubating/svc-chain`](incubating/svc-chain) | `/api/chain` | Go + Multi-RPC + `pf-ui` | 100% 非托管多链 RPC 熔断容灾池（EVM & Solana）、纯 Go ABI `ownerOf`/`balanceOf`/ENS 域名解析与防分叉回滚（Reorg-Safe）合约事件监听器 |
| **`svc-nftmail`** | [`incubating/svc-nftmail`](incubating/svc-nftmail) | `/api/nftmail` | Go + ECDH E2EE + `pf-ui` | NFT 身份动态路由与端到端加密邮箱插件：资产即收件地址（随链上 `ownerOf` 自动移交新持有人）、持仓防垃圾门禁与质押邮资（认可退还 / 垃圾罚没） |
| **`svc-dex`** | [`incubating/svc-dex`](incubating/svc-dex) | `/api/dex` | Go + EIP-712 CLOB + `pf-ui` | 非托管多跳 AMM 最优闪兑聚合路由 + 零 Gas 费 EIP-712 / Solana 链下签名限价单与 NFT 订单簿，输出未签名原子交割 Calldata 并接入 `svc-mesh` 审批闸门 |
| **`svc-domains`** | [`incubating/svc-domains`](incubating/svc-domains) | `/api/domains` | Go + Inertia Vue + `pf-ui` | 多租户自定义域名与站点插件：Cloudflare for SaaS TLS 全自动签发、Host 解析与主题/SEO 配置，凭据动态托管于 `svc-config` |
| **`svc-seo`** | [`incubating/svc-seo`](incubating/svc-seo) | `/api/seo` | Go + Inertia Vue + `pf-ui` | 三合一极简 SEO 收录推送（IndexNow / Google Indexing & Sitemap / FB 卡片预热）、多平台服务端转化 CAPI（GA4 MP / Google Ads / Bing UET / Meta CAPI）与单客逐页真实停留回放 + `svc-ai` 诊断（支持中心 Hub / 业务站 Relay 与 `svc-ads` 智能旁路镜像） |
| **`svc-lottery`** | [`incubating/svc-lottery`](incubating/svc-lottery) | `/api/lottery` | Go + Inertia Vue + `pf-ui` | 每日免费抽奖与奖池次数中心：每日免费额度、跨插件幂等赠券（`/tickets/grant`）、`crypto/rand` 加权概率与限量奖品并发防超发锁，金币收发统一委托 `svc-billing` |
| **`svc-affiliate`** | [`incubating/svc-affiliate`](incubating/svc-affiliate) | `/api/affiliate` | Go + Inertia Vue + `pf-ui` | 推广裂变与分佣中心：邀请短链点击归因、防自邀与同 IP 24h 哈希防刷熔断、注册/首单/订单比例分佣（bps）、退款冷静期追回（Clawback），自动发放 `svc-billing` 金币与 `svc-lottery` 抽奖券 |
| **`svc-bounty`** | [`incubating/svc-bounty`](incubating/svc-bounty) | `/api/bounty` | Go + Inertia Vue + `pf-ui` | UGC 视频宣发悬赏中心：防冒领专属口令（`#PF-XXXXXX`）、多平台视频 ID 唯一去重、合规公开点赞/转发巡检与截图复核、按点赞/转发里程碑差额补发固定金币与抽奖次数 |
| **`svc-reviews`** | [`incubating/svc-reviews`](incubating/svc-reviews) | `/api/reviews` | Go + Inertia Vue + `pf-ui` | Trustpilot 口碑评价中心：同源毫秒级缓存评分与好评墙（带 SEO `AggregateRating` JSON-LD，免慢速外链 iframe）、履约自动邀评（零明文邮箱入库）、API/Webhook 核验真实评价自动发固定金币与抽奖次数 |
| **`svc-catalog`** | [`incubating/svc-catalog`](incubating/svc-catalog) | `/api/catalog` | Go + Inertia Vue + `pf-ui` | 通用商品目录与锁价插件：Micros 零浮点价格、阶梯折扣、HMAC-SHA256 限时报价、防超卖库存预占，并联动 `svc-scout` 采集、`svc-io`/`svc-file` 批量导入导出与 `svc-pay` 结账 |
| **`svc-connect`** | [`incubating/svc-connect`](incubating/svc-connect) | `/api/connect` | Go + Inertia Vue + `pf-ui` | 第三方平台统一连接器（微信公众号 / 企业微信 / 飞书 / Discord）：从 `svc-config` 零落库读取凭证、并发单飞分布式 Token 共享、单入口 Webhook 验签解密与按事件扇出、40001 自动重试代理及菜单/模板推送/飞书卡片等通用动作 |
| **`svc-relay`** | [`incubating/svc-relay`](incubating/svc-relay) | `/api/relay` | Go + Inertia Vue + `pf-ui` | 全渠道消息中转台插件：基于 `svc-connect` 统一接入微信客服、飞书机器人、Discord 机器人与可嵌入 Web LiveChat（`widget.js` + `svc-realtime`），支持去重归档与可配置下游转发规则 |
| **`svc-desk`** | [`incubating/svc-desk`](incubating/svc-desk) | `/api/desk` | Go + Inertia Vue + `pf-ui` | 全渠道客服座席与 SLA 履约工单台：座席状态/技能组自动路由与抢单池、经 `svc-relay` 统一回复、`svc-rag`/`svc-ai` 副驾驶草稿、`svc-file` 凭证门禁、访客令牌追踪与 `svc-pay` 按比例退款（含 `svc-mesh` HITL 审批） |
| **`svc-gitpulse`** | [`incubating/svc-gitpulse`](incubating/svc-gitpulse) | `/api/gitpulse` | Go + Inertia Vue + `pf-ui` | GitHub 仓库提交定时轮询、提交规范检查、Issue 修复周期关联与 AI 中文研发日报/周报 |
| **`svc-vision`** | [`incubating/svc-vision`](incubating/svc-vision) | `/api/vision` | Go + Vue 3 + FFmpeg/ONVIF | 安防视频监控插件：ONVIF/RTSP 摄像机发现与接入、FFmpeg 录像切片、HLS 实时流、告警与 S3 归档 |

### 2.2 🎓 已毕业应用（`graduated/` —— 已拆分独立仓库并登记索引）

已完成孵化并作为独立包在生产生态自由流通的代表应用（详见 [graduated/README.md](graduated/README.md) 与 [graduated/catalog.yaml](graduated/catalog.yaml)）：

| 插件 ID | 独立仓库地址 | 网关挂载 | 状态 | 说明 |
| :--- | :--- | :--- | :---: | :--- |
| **`svc-cms`** | **[github.com/platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)** | `/api/cms` | ✅ 已毕业独立仓 | 成员制内容管理系统（示范 `admin/editor/author` 角色词汇表、审核流与同源管理壳嵌入） |
| **`svc-ads`** | **[github.com/platfarmai/platfarm-ads](https://github.com/platfarmai/platfarm-ads)** | `/api/ads` | ✅ 已毕业独立仓 | 多站点广告位管理、Origin 采集与商业投放独立插件 |

---

## 3. 如何在本地 PlatFarm 底座上挂载孵化插件？

无需把代码拷回底座仓库！`pctl` 原生支持通过 `PF_SERVICES_DIR` 跨目录挂载孵化插件：

```bash
# 假设目录并列存放：
#   work/platfarm/   （通用底座）
#   work/demos/      （本孵化仓）

cd work/platfarm

# 1. 在底座 .env 中追加孵化目录（Linux/macOS 用 : 分隔，Windows 用 ; 分隔）
# PF_SERVICES_DIR=services:../demos/incubating

# 2. 同步路由与编排并热加载网关（无需手动建库：服务启动自动在主库创建独立 Schema svc_pay / svc_gitpulse）
./tools/pctl/pctl sync
docker compose up -d --build svc-pay svc-gitpulse
./tools/pctl/pctl check --e2e
```

---

## 4. 目录结构

```text
incubating/
  svc-mesh/              零 Sidecar 智能体网格中枢（MCP + Google A2A + 四重护栏 + 人工审批闸门）
  svc-pay/               多渠道通用收付退查插件（Stripe / PayPal / 微信 / 支付宝 / 易支付 / 沙箱）
  svc-sub/               SaaS 商业化套餐订阅、周期权益与批量卡密兑换插件
  svc-rag/               企业多租户知识库、智能切片与 BM25 × Vector 混合检索插件
  svc-scout/             合规外部情报侦察、RSS/列表→详情流水线与 Clean Markdown 提纯插件
  svc-realtime/          多协议（SSE/WS/TCP/gRPC/QUIC）长连接与实时推送网关插件
  svc-edge/              零 VPN 异地边缘算力 443 WSS 反向多路复用连接器插件
  svc-io/                异步批量导入导出中心插件（原生 .xlsx/CSV/JSONL + 联动 svc-file 归档）
  svc-crypto/            双向接口加密通信与防重放全密文隧道插件（ECDH P-256 + AES-256-GCM）
  svc-chain/             非托管多链 RPC 容灾池、ABI 资产核验与 Reorg-Safe 事件索引底座
  svc-nftmail/           NFT 身份动态路由、持仓防垃圾门禁与端到端加密邮箱插件
  svc-dex/               非托管多链闪兑聚合路由与 EIP-712 零 Gas 链下签名订单簿插件
  svc-domains/           多租户自定义域名、Cloudflare for SaaS TLS 自动化与 Host 解析插件
  svc-catalog/           通用 SKU 目录、Micros 报价锁价、原子库存预占、采集与批量导入导出插件
  svc-connect/           微信/企微/飞书/Discord 统一连接器（svc-config 凭证共享 + 单飞 Token + Webhook 扇出）
  svc-relay/             全渠道消息中转台（微信客服 / 飞书 / Discord / Web LiveChat 统一收发与转发）
  svc-desk/              全渠道客服座席、AI 副驾驶与 SLA 履约工单台（凭证门禁 + 访客追踪 + 按比例退款）
  svc-gitpulse/          研发效能与提交分析插件（孵化中）
  svc-vision/            ONVIF/RTSP 视频监控插件（孵化中）
graduated/
  catalog.yaml           已毕业独立插件机器可读目录（含 platfarm-cms 等）
  README.md              已毕业插件安装方式与孵化毕业准入标准
.github/workflows/
  ci.yml                 孵化插件自动化编译与单元测试门禁
```
