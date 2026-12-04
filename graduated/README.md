# 已毕业应用索引（Graduated Standalone Plugins）

在 `platfarmai/demos` 中完成原型验证、契约测试与业务闭环打磨的项目，正式投入生产使用后会**毕业拆分为独立 Git 仓库**，独立维护版本标签、OCI 镜像发布链与 [`platfarmai/market-index`](https://github.com/platfarmai/market-index) 商城索引。

---

## 已毕业独立仓库清单

| 插件 ID | 独立仓库 | 挂载路径 | 技术栈 | 核心能力与毕业意义 |
| :--- | :--- | :--- | :--- | :--- |
| **`svc-cms`** | **[platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)** | `/api/cms` | Go + `pf-ui` | 首个毕业的标准独立业务应用包：示范 `roles.vocabulary`（`admin` / `editor` / `author`）、`exposes.scopes`、内容状态机流转及管理壳同源 SSO 嵌入 |
| **`svc-ads`** | **[platfarmai/platfarm-ads](https://github.com/platfarmai/platfarm-ads)** | `/api/ads` | Go + `pf-ui` | 多站点广告投放与采集分析独立插件，示范 Path B 生产环境外挂第一方/商业插件部署 |

---

## 如何安装已毕业应用？

### 方式一：通过插件商城按 Digest 锁定安装（推荐生产使用）

```bash
pctl market info svc-cms
pctl market install svc-cms
```

### 方式二：克隆独立源码仓本地安装或联合开发

```bash
git clone https://github.com/platfarmai/platfarm-cms.git ../platfarm-cms
# 在 platfarm 底座目录执行安装或通过 PF_SERVICES_DIR 挂载
pctl install ../platfarm-cms
```

---

## 从 `incubating/` 毕业到独立仓库的准入清单（Graduation Checklist）

1. **零底座耦合**：不修改任何 `platfarmai/platfarm` 底座文件，仅通过 `service.yaml` / `plugin.yaml`、JWT 公钥与底座公开 API（`svc-file` / `svc-notify` / `svc-ai` / `svc-config` 等）协作。
2. **多副本无状态合规**：除实时硬件流媒体需分片认领外，常规 API 与后台任务满足多实例并发安全，持久态全部落自有 `pf_*` 数据库或对象存储。
3. **契约测试三件套全绿**：容器内内置 `/contract-test`，通过无 Token `401` / 有效 Token `200` / 篡改 Token `401` 验收。
4. **OCI 镜像自包含发布**：配置独立仓库 GitHub Actions 发布 GHCR 多架构镜像，并在 [`platfarmai/market-index`](https://github.com/platfarmai/market-index) 注册版本 Digest 与权限清单。
