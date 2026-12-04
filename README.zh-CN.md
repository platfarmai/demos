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
| **`svc-pay`** | [`incubating/svc-pay`](incubating/svc-pay) | `/api/pay` | Go + Inertia Vue + `pf-ui` | 多渠道收付退查插件：统一封装 Stripe、PayPal、微信支付 v3、支付宝、易支付与零配置沙箱收银台，支持收款、原路退款、打款转账、主动查单与 OpenAPI 接入 |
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

# 2. 为需要的孵化插件创建独立数据库（首次一次，也可直接用 ./tools/pctl/pctl install ../demos/incubating/svc-pay 一键热插拔）
docker compose exec postgres psql -U platfarm -d pf_auth -c "CREATE DATABASE pf_svc_pay OWNER platfarm;"
docker compose exec postgres psql -U platfarm -d pf_auth -c "CREATE DATABASE pf_svc_gitpulse OWNER platfarm;"
docker compose exec postgres psql -U platfarm -d pf_auth -c "CREATE DATABASE pf_svc_vision OWNER platfarm;"

# 3. 同步路由与编排并热加载网关
./tools/pctl/pctl sync
docker compose up -d --build svc-pay svc-gitpulse
./tools/pctl/pctl check --e2e
```

---

## 4. 目录结构

```text
incubating/
  svc-pay/               多渠道通用收付退查插件（Stripe / PayPal / 微信 / 支付宝 / 易支付 / 沙箱）
  svc-gitpulse/          研发效能与提交分析插件（孵化中）
  svc-vision/            ONVIF/RTSP 视频监控插件（孵化中）
graduated/
  catalog.yaml           已毕业独立插件机器可读目录（含 platfarm-cms 等）
  README.md              已毕业插件安装方式与孵化毕业准入标准
.github/workflows/
  ci.yml                 孵化插件自动化编译与单元测试门禁
```
