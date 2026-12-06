# svc-io — 统一数据导入导出与文件流水线中心插件

`svc-io` 是 **PlatFarm** 官方全栈异步数据与文件 I/O 流水线插件（`Source -> Transform/Mask -> Sink`），深度联动 `svc-file`（S3/MinIO 预签名存储）、`svc-realtime`（任务进度与完成实时推送）与 `svc-audit`（合规操作留痕），全程纯 Go 标准库实现（`CGO_ENABLED=0`，零重型第三方办公组件依赖）。

## 核心能力

1. **原生零依赖多格式编解码 (`codecs.go`)**
   - **OpenXML Excel (`.xlsx`)**：基于标准库 `archive/zip` + `encoding/xml` 原生读写工作簿，同时兼容 `sharedStrings.xml`（真实 Excel 保存文件）与 `inlineStr` / 数值单元格，完美保留中文字段与长整型精度。
   - **UTF-8 BOM CSV (`.csv`)**：自动注入 `\xEF\xBB\xBF` BOM 头防止中文 Excel 打开乱码，自动转义单元格首字符 `=`, `+`, `-`, `@` 阻断 CSV 公式注入攻击。
   - **流式行分隔 JSON (`.jsonl`)**：支持高吞吐 NDJSON 导入与导出。

2. **字段级导出动态脱敏 & 导入强类型校验 + 错误报告闭环**
   - **导出脱敏 (`mask`)**：列规则支持 `email`（`alice@example.com` → `a***@example.com`）、`phone`（`13812345678` → `138****5678`）与 `secret`（`sk-12345678` → `sk-****5678`），在生成 `.xlsx/.csv/.jsonl` 前自动完成脱敏。
   - **导入部分失败容错**：逐行校验必填项、`int`、`float`、`email` 及业务 Webhook 响应；若存在异常行，自动编码 `error_report_task_<id>.csv` 上传至 `svc-file`（记录 `errorFileId`），任务标记为 `partial_failed` 或 `failed` 供用户一键下载排查。

3. **多文件 `.zip` 批量打包与防 SSRF 远程 URL 离线转存**
   - **`POST /api/io/archives` (`archive_zip`)**：按调用者 OBO 身份从 `svc-file` 批量拉取多个对象并流式压缩为单个 `.zip` 归档回 `svc-file`。
   - **`POST /api/io/fetch-url` (`fetch_url`)**：内置 DNS 与连接层双层 SSRF 防护（拦截回环、RFC1918 私网、云元数据 `169.254.169.254`），异步拉取公网资源并直传 `svc-file`。

4. **两阶段租约 (`Lease`) 异步 Worker 与严格多租户隔离**
   - Worker 先在短事务中原子抢占 `lease_until` 租约并立即释放数据库连接，再执行 S3/HTTP 流转，杜绝长连接锁表且支持容器重启崩溃自动续跑。
   - 全部任务与暂存记录基于 `pform.TenantRepo` 强制绑定 `tenant_id`，跨租户查询与下载严格阻断（`404`）。

## HTTP API 速览

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /api/io/me` | 身份与契约三件套探针 |
| `GET /api/io/profiles` | 查询内置与当前租户导入导出模板 |
| `PUT /api/io/admin/profiles/:code` | 管理员新增/更新字段校验与脱敏模板 |
| `GET /api/io/profiles/:code/template?format=xlsx\|csv` | 下载空白标准表头模板文件 |
| `POST /api/io/exports` | 提交异步数据导出任务（归档至 `svc-file`） |
| `POST /api/io/imports` | 提交异步批量导入任务（从 `svc-file` 读取并校验） |
| `POST /api/io/archives` | 将多个 `svc-file` 文件异步打包为 `.zip` |
| `POST /api/io/fetch-url` | 防 SSRF 异步拉取远程公网 URL 转存至 `svc-file` |
| `GET /api/io/tasks` / `GET /api/io/tasks/:id` | 查询当前租户异步任务列表与实时进度 |
| `GET /api/io/tasks/:id/download?kind=result\|error` | 获取 `svc-file` 预签名下载链接（结果文件或失败行报告） |
| `GET /api/io/staged` | 预览已导入本租户暂存表的记录 |
| `GET /api/io/console` | Inertia + Vue 3 + `pf-ui` 四栏可视化控制台 |

## 安装与本地测试

```bash
# 安装至 PlatFarm 集群（自动创建 schema、执行契约测试并热更新 Kong 路由）
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-io

# 宿主机零 Docker 单元测试（纯 Go SQLite :memory: + Mock svc-file S3）
CGO_ENABLED=0 go test -v -p 1 -parallel 1 ./...
```
