# `svc-sub` — SaaS 商业化套餐阶梯、租户订阅权益与卡密核销引擎

`svc-sub` 是 **PlatFarm** 官方商业化变现底座插件，为任何 SaaS 应用、AI 产品或企业多租户平台提供开箱即用的**套餐阶梯管理、订阅收单与幂等履约、动态配额查询、促销卡密批量生成与防超发核销**能力。

---

## 核心特性

1. **多层级商业化套餐引擎 (`sub_plans`)**
   - 启动自动幂等播种 `free`（免费体验版）、`pro`（Pro 专业版月卡）、`team`（Team 团队旗舰版月卡）三档默认阶梯。
   - 支持按月 (`month`)、按季 (`quarter`)、按年 (`year`)、永久买断 (`lifetime`) 周期、团队席位上限 (`seat_limit`) 与任意业务动态配额 JSON (`features_json`，如 `rpm`、`ragDocs`、`priorityQueue`、`sso`)。
2. **收付联动与零双发幂等履约 (`sub_orders` + `sub_subscriptions`)**
   - 下单自动调用 `svc-pay` 创建支付单；当单测或本地未部署 `svc-pay` 时自动优雅降级为内置沙箱链接 (`/api/sub/console?mockPay=<orderNo>`)。
   - 支付异步回调 (`POST /api/sub/webhook/pay`) 与管理台人工确认 (`POST /api/sub/admin/orders/:orderNo/fulfill`) 共享单事务 CAS 状态锁 (`status = 'pending'`)，配合 `svc-billing` 幂等键 `sub-order:<orderNo>`，彻底杜绝网络重试或并发回调导致的重复加款与重复延期。
   - 租户未失效时续费自动在原 `current_period_end` 基础上叠加天数；过期自动平滑回退 `free` 兜底配额。
3. **批量制卡与多租户原子核销 (`sub_redeem_codes` + `sub_redemptions`)**
   - 支持一键批量生成 1～200 枚 `PF-XXXX-XXXX` 格式卡密，灵活组合「赠送套餐天数」与「赠送算力/钱包额度」。
   - 数据库级 `UNIQUE(code, tenant_id)` 唯一约束防止同一租户重复薅羊毛，配合 `used_count < max_uses` 原子更新防并发超发。
4. **4-Tab 轻量级内嵌控制台 (`/api/sub/console`)**
   - 基于 `pfinertia` + Vue 3 (`@inertiajs/vue3`) + `pf-ui` Web Components 构建，涵盖套餐阶梯配置、订阅订单沙箱履约、批量制卡一键复制与在线卡密核销台。

---

## 快速安装与挂载

```bash
# 方式一：通过 pctl 一键安装并热重载 Kong 路由
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-sub

# 方式二：跨目录开发挂载（修改 .env PF_SERVICES_DIR=services;../demos/incubating）
E:\work\platfarm\tools\pctl\pctl.exe sync
E:\work\platfarm\tools\pctl\pctl.exe reload
```

---

## 核心 API 一览

| 方法与路由 | 鉴权 | 说明 |
| :--- | :--- | :--- |
| `GET /api/sub/public/plans` | 公开 | 获取所有上架套餐阶梯（按 `sort_order ASC` 排序） |
| `GET /api/sub/current` | 用户 / 服务 Token | 查询租户当前有效套餐、解析后 `features` 配额与实时 `svc-billing` 余额（支持管理员/服务携带 `?tenantId=`） |
| `POST /api/sub/checkout` | 用户 / 服务 Token | 创建套餐订阅单（0 元套餐即时生效；付费单联动 `svc-pay` 或沙箱） |
| `POST /api/sub/webhook/pay` | 公开 (`X-Sub-Secret`) | 接收支付成功通知并幂等履约 |
| `POST /api/sub/redeem` | 用户 / 服务 Token | 输入卡密原子核销，顺延订阅周期并实时充值钱包额度 |
| `PUT /api/sub/admin/plans/:code` | `admin` | 新增或修改商业化套餐 |
| `DELETE /api/sub/admin/plans/:code` | `admin` | 删除自定义套餐（保留 `free` 兜底套餐） |
| `POST /api/sub/admin/orders/:orderNo/fulfill` | `admin` | 人工确认或沙箱模拟支付到账 |
| `POST /api/sub/admin/redeem-codes/batch` | `admin` | 批量生成 `PF-XXXX-XXXX` 促销兑换码 (`1..200`) |
| `DELETE /api/sub/admin/redeem-codes/:code` | `admin` | 删除/作废指定兑换码 |

---

## 本地零 Docker 单元测试

```powershell
Set-Location E:\work\demos\incubating\svc-sub
$env:GOTOOLCHAIN="local"
$env:GOPROXY="https://goproxy.cn,https://proxy.golang.org,direct"
$env:GOMAXPROCS="2"
$env:CGO_ENABLED="0"
go test -v -p 1 -parallel 1 ./...
```
