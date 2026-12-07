<div align="center">

# PlatFarm Demos & Incubator

**Official Plugin Incubator & Graduated Application Showcase for PlatFarm**  
*Keep the core platform razor-thin · Incubate vertical apps rapidly here · Graduate mature apps into standalone repos & the Marketplace*

[![CI](https://github.com/platfarmai/demos/actions/workflows/ci.yml/badge.svg)](https://github.com/platfarmai/demos/actions/workflows/ci.yml)
[![Platform](https://img.shields.io/badge/Base-platfarmai%2Fplatfarm-00ADD8)](https://github.com/platfarmai/platfarm)
[![Marketplace](https://img.shields.io/badge/Market-platfarmai%2Fmarket--index-6366F1)](https://github.com/platfarmai/market-index)

**English** · [简体中文](README.zh-CN.md) · [Graduated Apps](graduated/README.md)

</div>

---

## 1. Purpose: Three-Stage Plugin Lifecycle

To keep [`platfarmai/platfarm`](https://github.com/platfarmai/platfarm) clean, stateless, and effortlessly horizontally scalable across multi-host clusters, vertical domain apps and experimental plugins never live in the core base. Instead, they follow a clear three-stage lifecycle:

```mermaid
flowchart LR
    A["🧪 1. Incubating<br/>platfarmai/demos (incubating/*)<br/>Rapid prototyping & contract validation"] -->|"Production-ready"| B["📦 2. Graduated Repo<br/>e.g. platfarmai/platfarm-cms<br/>Standalone repo · Independent releases"]
    B -->|"pctl publish / PR review"| C["🏪 3. Marketplace<br/>platfarmai/market-index<br/>Digest-pinned · Zero-downtime hot-plug"]
```

---

## 2. Portfolio Overview

### 2.1 🧪 Incubating Plugins (`incubating/`)

Vertical applications currently hosted in this monorepo during active incubation:

| Plugin ID | Path | Mount | Stack | Summary |
| :--- | :--- | :--- | :--- | :--- |
| **`svc-mesh`** | [`incubating/svc-mesh`](incubating/svc-mesh) | `/api/mesh` | Go + MCP/A2A + `pf-ui` | Zero-sidecar **Agent Mesh**: auto-discovered `PF_MCP_CATALOG` MCP Server, Google A2A specialist delegation, OBO/Scope/Hop/Budget guardrails, and Human-in-the-Loop approval gate |
| **`svc-pay`** | [`incubating/svc-pay`](incubating/svc-pay) | `/api/pay` | Go + Inertia Vue + `pf-ui` | Multi-channel payment primitives plugin: unified Collect, Refund, Transfer/Payout, and Query across Stripe, PayPal, WeChat Pay v3, Alipay, EPay, and hosted Sandbox checkout |
| **`svc-sub`** | [`incubating/svc-sub`](incubating/svc-sub) | `/api/sub` | Go + Inertia Vue + `pf-ui` | SaaS monetization & entitlement engine: multi-tier subscription plans (`free/pro/team`), period stacking, batch redeem/coupon code generation (`PF-XXXX-XXXX`), and idempotent `svc-pay` ↔ `svc-billing` bridge |
| **`svc-rag`** | [`incubating/svc-rag`](incubating/svc-rag) | `/api/rag` | Go + Inertia Vue + `pf-ui` | Multi-tenant enterprise knowledge base: smart Markdown chunker, dual embedder (`svc-ai`/OpenAI + zero-dep semantic hash fallback), and BM25 × Vector RRF hybrid retrieval |
| **`svc-scout`** | [`incubating/svc-scout`](incubating/svc-scout) | `/api/scout` | Go + Readability/RSS + `pf-ui` | Compliant web & news intelligence plugin: Clean Markdown extractor, RSS/Atom/Sitemap & list-to-detail pipelines, `robots.txt`/quota guards, optional SPA browser render bridge, and auto `svc-rag` sync |
| **`svc-realtime`** | [`incubating/svc-realtime`](incubating/svc-realtime) | `/api/realtime` | Go + SSE/WS/TCP/gRPC/QUIC + `pf-ui` | Multi-protocol push & RPC gateway (SSE `Last-Event-ID`, full-duplex WS, TCP, gRPC, QUIC) with Presence/Rooms and Redis Pub/Sub fanout |
| **`svc-edge`** | [`incubating/svc-edge`](incubating/svc-edge) | `/api/edge` | Go + WSS Multiplexer + `pf-ui` | Zero-VPN Konnectivity-style outbound HTTPS/WSS 443 reverse application connector & capability pool (`--agent --expose ollama=http://127.0.0.1:11434`, zero UDP scanning, zero LAN lateral exposure) |
| **`svc-io`** | [`incubating/svc-io`](incubating/svc-io) | `/api/io` | Go + Native XLSX/CSV + `pf-ui` | Async batch Import & Export engine (`.xlsx` / BOM-CSV / JSONL) integrated with `svc-file` S3 presigned storage, error-row CSV reports, and `svc-realtime` progress push |
| **`svc-crypto`** | [`incubating/svc-crypto`](incubating/svc-crypto) | `/api/crypto` | Go + WebCrypto + `pf-ui` | Bi-directional API encryption & anti-replay tunnel: ECDH P-256 / PSK + AES-256-GCM full-ciphertext gateway proxy (zero target code changes) & zero-downtime key rotation |
| **`svc-chain`** | [`incubating/svc-chain`](incubating/svc-chain) | `/api/chain` | Go + Multi-RPC + `pf-ui` | 100% non-custodial multi-chain RPC failover pool (`EVM` & `Solana`), pure-Go ABI `ownerOf`/`balanceOf`/ENS resolver, and Reorg-safe contract event indexer |
| **`svc-nftmail`** | [`incubating/svc-nftmail`](incubating/svc-nftmail) | `/api/nftmail` | Go + ECDH E2EE + `pf-ui` | Ownership-routed NFT & Web3 E2EE mailbox (`bayc-8888@...` dynamically follows live `ownerOf`), Token-Gated allowlists, and `svc-billing` refundable micro-postage staking |
| **`svc-dex`** | [`incubating/svc-dex`](incubating/svc-dex) | `/api/dex` | Go + EIP-712 CLOB + `pf-ui` | Non-custodial multi-hop Swap router + zero-gas EIP-712 (`secp256k1`) & Solana (`Ed25519`) off-chain signed orderbook outputting unsigned atomic settlement calldata |
| **`svc-domains`** | [`incubating/svc-domains`](incubating/svc-domains) | `/api/domains` | Go + Inertia Vue + `pf-ui` | Multi-tenant custom domains, Cloudflare for SaaS automated TLS lifecycle, and theme/SEO host resolver backed by `svc-config` |
| **`svc-seo`** | [`incubating/svc-seo`](incubating/svc-seo) | `/api/seo` | Go + Inertia Vue + `pf-ui` | 3-in-1 SEO indexing push (IndexNow, Google Indexing/Sitemap, FB OG Scrape), server-side CAPI (GA4 MP, Google Ads, Bing UET, Meta CAPI), and per-customer step/dwell timeline + `svc-ai` CRO diagnosis (`Hub/Relay` + `svc-ads` mirror) |
| **`svc-lottery`** | [`incubating/svc-lottery`](incubating/svc-lottery) | `/api/lottery` | Go + Inertia Vue + `pf-ui` | Daily free lucky draw & weighted prize wheel engine: atomic anti-oversell stock locks, idempotent cross-plugin ticket grants (`/tickets/grant`), and `svc-billing` coin rewards |
| **`svc-affiliate`** | [`incubating/svc-affiliate`](incubating/svc-affiliate) | `/api/affiliate` | Go + Inertia Vue + `pf-ui` | Referral & affiliate commission hub: `?ref=` attribution, self-referral & salted-IP velocity anti-fraud, signup/first-order/bps commissions, refund cooldown clawback, crediting `svc-billing` & `svc-lottery` |
| **`svc-bounty`** | [`incubating/svc-bounty`](incubating/svc-bounty) | `/api/bounty` | Go + Inertia Vue + `pf-ui` | Creator UGC video bounty hub: `#PF-XXXXXX` anti-spoof claim tags, multi-platform canonical video deduplication, compliant public metrics check, and cumulative like/share tier differential coin & draw payouts |
| **`svc-reviews`** | [`incubating/svc-reviews`](incubating/svc-reviews) | `/api/reviews` | Go + Inertia Vue + `pf-ui` | Trustpilot reputation & reward hub: zero-iframe cached review wall with Schema.org `AggregateRating` JSON-LD, zero-PII post-order AFS invitation links, webhook/API sync, and verified review coin & draw rewards |
| **`svc-catalog`** | [`incubating/svc-catalog`](incubating/svc-catalog) | `/api/catalog` | Go + Inertia Vue + `pf-ui` | Domain-agnostic SKU catalog, zero-float micros integer pricing, tiered discounts, HMAC-signed quotes, atomic stock reservation, `svc-scout` ingest, `svc-io` import/export, and `svc-pay` checkout |
| **`svc-connect`** | [`incubating/svc-connect`](incubating/svc-connect) | `/api/connect` | Go + Inertia Vue + `pf-ui` | Unified WeChat MP / WeCom / Feishu / Discord connector: `svc-config` zero-secret credential lookup, single-flight shared token cache, single-URL webhook verify/decrypt/fan-out router, auto-retry proxy, and menu/template/card actions |
| **`svc-relay`** | [`incubating/svc-relay`](incubating/svc-relay) | `/api/relay` | Go + Inertia Vue + `pf-ui` | Omnichannel message relay unifying WeChat KF, Feishu Bot, Discord Bot, embeddable Web LiveChat (`widget.js` + `svc-realtime`), and webhooks via `svc-connect`, with configurable forward rules |
| **`svc-desk`** | [`incubating/svc-desk`](incubating/svc-desk) | `/api/desk` | Go + Inertia Vue + `pf-ui` | Omnichannel support agent & SLA fulfillment workbench: presence/skills auto-routing & claim pool, `svc-relay` inbox, `svc-rag`/`svc-ai` Copilot drafts, `svc-file` proof-gated fulfillment tickets, guest tracking, and `svc-pay` proportional refund |
| **`svc-gitpulse`** | [`incubating/svc-gitpulse`](incubating/svc-gitpulse) | `/api/gitpulse` | Go + Inertia Vue + `pf-ui` | Git commit polling, commit convention checks, issue lead-time correlation, and AI engineering digests |
| **`svc-vision`** | [`incubating/svc-vision`](incubating/svc-vision) | `/api/vision` | Go + Vue 3 + FFmpeg/ONVIF | Video surveillance plugin: ONVIF/RTSP camera management, FFmpeg recording segments, HLS live streams, alerts & S3 archival |

### 2.2 🎓 Graduated Standalone Repositories (`graduated/`)

Mature plugins that have graduated out of incubation into dedicated repositories (see [graduated/README.md](graduated/README.md) and [graduated/catalog.yaml](graduated/catalog.yaml)):

| Plugin ID | Standalone Repository | Mount | Status | Summary |
| :--- | :--- | :--- | :---: | :--- |
| **`svc-cms`** | **[github.com/platfarmai/platfarm-cms](https://github.com/platfarmai/platfarm-cms)** | `/api/cms` | ✅ Graduated | Membership-based CMS demonstrating `roles.vocabulary` (`admin/editor/author`), editorial workflow, and embedded SSO admin UI |
| **`svc-ads`** | **[github.com/platfarmai/platfarm-ads](https://github.com/platfarmai/platfarm-ads)** | `/api/ads` | ✅ Graduated | Multi-site ad slot management, origin telemetry ingestion, and campaign delivery plugin |

---

## 3. Mounting Incubating Plugins onto a Local PlatFarm Base

No file copying is required — `pctl` natively scans external plugin directories via `PF_SERVICES_DIR`:

```bash
cd /path/to/platfarm

# 1. Point PF_SERVICES_DIR in .env to include ../demos/incubating
#    (use ':' on Linux/macOS, ';' on Windows)
# PF_SERVICES_DIR=services:../demos/incubating

# 2. Sync manifests and start target plugins (no manual CREATE DATABASE needed — schemas auto-provision on startup)
./tools/pctl/pctl sync
docker compose up -d --build svc-pay svc-gitpulse
./tools/pctl/pctl check --e2e
```
