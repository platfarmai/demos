# 接口加密通信与防重放隧道插件 (`svc-crypto`)

为 Web、移动 App、小程序与高敏合作方接口提供**双向报文全密文传输（ECDH P-256 / PSK + HKDF-SHA256 + AES-256-GCM）**与**集群级时间戳 + Nonce 防重放**，支持**目标微服务零改代码接入**。

## 两大接入模式

1. **模式一：零侵入全密文网关隧道（`POST /api/crypto/tunnel`）**
   - 客户端通过 `GET /api/crypto/public/handshake` 获取活跃 P-256 公钥（100% 兼容浏览器原生 `window.crypto.subtle`，零第三方 JS 库依赖），将真实的 `{ method, path, headers, body }` 整包加密发送到 `/api/crypto/tunnel`。
   - 抓包工具（Charles / Fiddler / 浏览器 Network）无法看到真实业务 URL、请求参数或响应报文。
   - `svc-crypto` 在完成防重放与路径白名单核验后转发给网关内部目标路由（完整保留 Kong JWT 鉴权、RBAC 与限流），并将响应使用同一会话派生密钥加密回传。
2. **模式二：Go 服务进程内直连中间件（`sdk/go/pfcrypto`）**
   - 对延迟极度敏感的 Go 服务可直接挂载 `r.Use(pfcrypto.Middleware(...))`，自动收发 `X-PF-Encrypted: 1` 双向密文信封。
   - **南北向加密 × 东西向内网明文零损耗（默认内置）**：开启 `RequireExternalEncryption: true` 时，仅针对经过公网网关（携带 `X-Forwarded-*`）的外部客户端强制要求加密并加密响应；**容器内网直连（`core-net` 私网对端）或携带 RS256 验签 `tokenType="service"` 服务令牌的内部微服务调用自动走明文快路径**，零缓冲拷贝、零加解密 CPU 开销。

## 一键安装

```bash
./tools/pctl/pctl install ../demos/incubating/svc-crypto
# 或从插件市场安装：
./tools/pctl/pctl market install svc-crypto
```
