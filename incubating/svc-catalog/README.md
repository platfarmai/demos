# svc-catalog — 通用多租户商品目录、微元阶梯锁价与原子库存预占插件

`svc-catalog` 是 **PlatFarm** 官方全栈通用商品与锁价中心插件（100% 领域无关，适用于实物商品 `goods`、数字商品 `digital`、增值服务 `service` 与组合套餐 `bundle`）。

## 核心特性

1. **零浮点微元整数定价 & 批量阶梯折扣 (`pricing.go`)**
   - 单价以整数微元（`1 USD = 1,000,000 micros`）存储，支持诸如 `0.285`、`0.00125` 等高精度单价；所有应付金额通过半入整数除法换算为最小货币单位（分），彻底消除浮点误差。
   - 支持单调递增的批量阶梯折扣（`discount_bps`）与「再买 N 件享更优折扣」凑单提示（`nextTier`）。

2. **防篡改 HMAC-SHA256 限时锁价令牌 (`quote.go`)**
   - 签发无状态令牌 `q1.<base64url(claims)>.<base64url(HMAC-SHA256)>`，严格先验签再解析载荷，防改价、防改量、超时自动失效。
   - 通过 `svc-config` 命名空间 `catalog` 动态热加载锁价密钥、TTL（默认 300s）、默认加价率与采集 Webhook 密钥（30s 本地缓存 + 环境变量兜底）。

3. **原子防超卖库存预占 & 直连 `svc-pay` 收银台 (`integrations.go`)**
   - 在数据库事务内原子扣减库存（`UPDATE catalog_variants SET available = available - ? WHERE id = ? AND available >= ?`）并写入唯一约束 `quote_id` 防重放，绝不超卖。
   - 支持 `POST /api/catalog/checkout` 一键预占库存并调用 `pfclient.PayCreateOrder` 创建多渠道收银单；若支付发起失败则自动补偿回补库存，支持手动释放、核销与超时预占巡检回收。

4. **生态原生联动：`svc-scout` & `svc-io` + `svc-file`**
   - **采集入库（`/webhooks/ingest` & `/sync/from-scout`）**：支持 `sourceVersion` 单调递增防乱序覆盖、SHA-256 业务哈希去重、`price_locked` 人工锁价保护、分层加价率计算（SKU > 商品 > 同步规则 > 全局默认），以及可选调用 `svc-io` (`POST /api/io/fetch-url`) 异步归档商品主图至 `svc-file`。
   - **批量导入导出（`/io/import`、`/io/export`、`/io/batch-upsert`）**：无缝联动 `svc-io` 异步 `.xlsx`/`.csv`/`.jsonl` 任务与直接 CSV/JSON 幂等批量写入。

## HTTP API 速览

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /api/catalog/me` | 身份与契约三件套探针 |
| `GET /api/catalog/public/items` / `:slug` | 公开查询在售商品目录、SKU 微元价、可售上限与阶梯折扣 |
| `POST /api/catalog/public/quote` | 计算微元整数总价与阶梯折扣，签发限时防篡改锁价令牌 (`q1.*`) |
| `POST /api/catalog/public/quote/verify` | 核验锁价令牌签名与有效期 |
| `GET/POST /api/catalog/products` / `PATCH /products/:id` | 商品 CRUD 与阶梯锁配置 |
| `POST /api/catalog/products/:id/variants` / `PATCH /variants/:id` | SKU 规格、库存与 `price_locked` 管理 |
| `PUT /api/catalog/products/:id/tiers` | 配置商品批量阶梯折扣 |
| `POST /api/catalog/reservations` / `POST /api/catalog/checkout` | 核验锁价并原子预占库存（可选直连 `svc-pay` 创建收银单） |
| `POST /api/catalog/reservations/:id/release` / `commit` | 原子释放并回补库存 / 确认核销 |
| `GET/PUT /api/catalog/sync-rules` | 配置渠道采集加价率与默认库存规则 |
| `POST /api/catalog/webhooks/ingest` / `POST /api/catalog/sync/from-scout` | 接收标准化批量采集数据或直接从 `svc-scout` 拉取入库 |
| `POST /api/catalog/io/import` / `export` / `batch-upsert` | 触发 `svc-io` 异步导入导出或直接批量 CSV/JSON 写入 |
| `GET /api/catalog/console` | Inertia + Vue 3 + `pf-ui` 四栏可视化管理台 |

## 安装与测试

```bash
# 安装至 PlatFarm 集群
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-catalog

# 宿主机零 Docker 单元测试（纯 Go SQLite :memory: + Mock svc-config/svc-pay/svc-scout/svc-io）
CGO_ENABLED=0 GOMAXPROCS=4 go test -p 2 -parallel 2 -v ./...
```
