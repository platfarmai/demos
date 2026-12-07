# `svc-affiliate` — 推广裂变与分佣邀请中心

`svc-affiliate` (`/api/affiliate`) 是 PlatFarm 官方全栈推广裂变与分佣邀请插件，提供从 **推广点击归因 (`?ref=<code>`) → 新用户注册防刷绑定 → 首单加成与订单比例分佣 (`bps`) → 冷静期冻结与退款追回 (`clawed_back`) → 金币与抽奖券双通道幂等结算** 的完整闭环。

## 核心特性

1. **双通道奖励与松耦合生态协同**：
   - **金币入账**：复用底座 `svc-billing` (`BillingTopup`, 幂等键 `aff-coin-<reward_no>`)。
   - **抽奖券发放**：联动 `svc-lottery` (`POST /api/lottery/tickets/grant`, 幂等键 `aff-draw-<reward_no>`)；未安装 `svc-lottery` 时自动优雅降级，绝不阻塞金币入账或核心归因流程。
2. **零明文 PII 防刷风控**：
   - 拦截自邀绑定 (`400`) 与重复绑定 (`409`，单租户每个受邀用户终身仅可绑定一次)。
   - 客户端 IP 结合租户盐执行内存 `SHA-256` 哈希（`ip_hash`，数据库零明文 IP），超出 24 小时单 IP 注册上限 (`max_daily_signups_per_ip`) 自动标记 `fraud_flagged = true` 与 `rejected_fraud`，零金币、零抽奖券发放。
3. **冷静期冻结与退款零资损追回**：
   - `cooldown_hours = 0` 支持已支付订单即时入账；`cooldown_hours > 0` 自动进入 `pending` 冷静期，期内收到 `POST /api/affiliate/conversions/refund` 自动翻转为 `clawed_back` 阻断佣金套现。
4. **内嵌 `pf-ui` 管理与自助控制台**：
   - `GET /api/affiliate/console`（Vue 3 + `@inertiajs/vue3` + `pf-ui` Web Components，零重型第三方组件库）。
