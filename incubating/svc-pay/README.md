# svc-pay — 多渠道通用收付退查插件

面向 [PlatFarm](https://github.com/platfarmai/platfarm) 的轻量、无状态、开箱即用收付中心插件。彻底剥离繁重的服务商进件与代理分润包袱，专注 **「收款 · 付款(转账) · 原路退款 · 主动查单」** 四大标准能力。

## 1. 内置 6 大收付渠道

| 渠道代码 (`ifCode`) | 适用场景 | 支持能力 |
| :--- | :--- | :--- |
| **`stripe`** | 全球出海信用卡 / Apple Pay / Google Pay 多币种托管收银 | 收款 + Webhook HMAC 验签 + 原路退款 + Connect/Payout 打款 + 主动查单 |
| **`paypal`** | 全球主流电子钱包（Orders v2 自动 Capture） | 收款 + 原路退款 + Payouts 邮箱打款 + 主动查单 |
| **`wxpay`** | 微信支付 v3 普通直连商户（Native 扫码 / H5 / JSAPI） | 收款 + APIv3 AEAD 回调解密验签 + 原路退款 + 商家转账到零钱 + 主动查单 |
| **`alipay`** | 支付宝开放平台普通直连商户（当面付 / 网页支付） | 收款 + RSA2 验签 + 原路退款 + 单笔转账到支付宝账户 + 主动查单 |
| **`epay`** | 彩虹易支付兼容网关（3 个字段 30 秒接入） | 收款 + MD5 回调验签 + 主动查单 |
| **`sandbox`** | 零配置本地模拟收银台 | 一键模拟支付成功/取消 + 模拟退款 + 模拟秒到打款 |

> 海外渠道（`stripe` / `paypal`）自动复用平台统一出网代理 `PF_OUTBOUND_PROXY`；国内渠道（`wxpay` / `alipay`）自动强制直连不绕路。

## 2. 一键接入 PlatFarm

```bash
# 在 platfarm 根目录直接安装（或通过 PF_SERVICES_DIR=services:../demos/incubating 挂载）：
./tools/pctl/pctl install ../demos/incubating/svc-pay
```

启动后进入 **`http://localhost:18000/platform/console/` →「收付中心」**：
1. 在「收付渠道配置」页填入对应渠道密钥（AES-256-GCM 密文存储，多机共享集群密钥）；
2. 在「收银联调台」一键创建测试单体验闭环；
3. 平台内部其他插件可通过 `service` Token 直接调用 `/api/pay/v1/*`，外部独立网站也可通过 `svc-openapi` 签发的 `AppKey`（Scope: `pay.order.write` / `pay.refund.write` / `pay.transfer.write` / `pay.order.read`）把它当作统一收付网关使用。
