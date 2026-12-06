# `svc-mesh` — 零 Sidecar 企业级智能体网格与治理中心插件

`svc-mesh` 是运行在 **PlatFarm** 上的官方智能体协同与受控工具治理中心，把全平台微服务的 `mcp_tools` / `open_api` 能力汇聚为统一的 **MCP Streamable HTTP 网关** 与 **Google A2A 多智能体协同调度平面**，无需在任何业务容器旁挂载 Sidecar。

## 核心特性

1. **零 Sidecar 全局 MCP 工具网关（`POST /api/mesh/mcp`）**
   - 自动解析 `pctl sync` 注入的 `PF_MCP_CATALOG` 清单（离线开发自动启用内置 `rag.query`、`sub.current_entitlement`、`pay.summary`、`pay.refund` 目录），并支持按租户动态扩展 `mesh_custom_tools`。
   - 原生支持 MCP JSON-RPC 2.0 Streamable HTTP（`initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`），可直接配置进 Claude Desktop、Cursor、Antigravity 等客户端。
2. **Google A2A 标准发现与总控移交（`GET /api/mesh/public/agent-card` & `POST /api/mesh/a2a/tasks`）**
   - 开箱预置 `supervisor`（平台总控路由智能体）、`rag-specialist`（企业知识库专家）、`finops-specialist`（商业订阅与收付专员）。
   - `supervisor` 自动根据意图与技能标签执行网格内 A2A 专职移交，并记录完整 `steps_json` 瀑布流轨迹。
3. **四层生产级安全护栏（4-Layer Mesh Guardrails）**
   - **第一层 · 最小权限 Scope 与 OBO 租户身份透传**：严格校验 `agentAllowsTool(agent.allowed_scopes, tool.scope)`，所有下游工具调用强制注入调用人原始 `X-PF-User-Token`（On-Behalf-Of），确保目标微服务按真实租户行级隔离。
   - **第二层 · 防死循环跳数与环路检测**：自动校验 `X-PF-Mesh-Hop` 与 `X-PF-Mesh-Chain`，超跳或出现调用环路立即以 `429 Too Many Requests` (`halted_loop`) 熔断。
   - **第三层 · 单次算力预算硬封顶**：按步核算额度（可选开启 `MESH_ENFORCE_BILLING=1` 实时扣减 `svc-billing`），超限立即以 `402 Payment Required` (`halted_budget`) 熔断。
   - **第四层 · 高危操作人工审批闸门（HITL）**：命中 `approval_required: true`（如 `pay.refund` 原路退款）时自动挂起为 `awaiting_approval`，实时推送 `svc-realtime` 通知并写入 `svc-audit`，必须经管理员调用 `POST /api/mesh/approvals/:id/decide` 批准后方可执行下游真实接口。
4. **4-Tab 可嵌入管理控制台（`/api/mesh/console`）**
   - 基于 `pfinertia` + Vue 3 + `pf-ui` 构建，包含：智能体编队与 A2A 卡片、受控 MCP 工具目录与 IDE 接入、高危操作人工审批台、多智能体协同演练场与调用瀑布流。

## 快速安装与验证

```bash
# 本地单元与端到端护栏测试（纯 Go 内存 SQLite，零 Docker 依赖）
CGO_ENABLED=0 go test -v -p 1 -parallel 1 ./...

# 安装并热加载至 PlatFarm 网关
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-mesh
```
