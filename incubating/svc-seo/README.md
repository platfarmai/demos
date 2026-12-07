# `svc-seo` — SEO 收录推送 & 多平台服务端转化回传极简中心

`svc-seo` (`/api/seo`) 是 PlatFarm 轻量级全栈插件，聚焦两件事并支持 **Hub 中心直推 × Relay 业务站加密汇聚** 双模式：

1. **SEO URL 收录推送与社媒分享预热 (`kind = "url"`)**
   - **IndexNow (`indexnow`)**：批量推送至 Bing / Yandex / Seznam / Naver，并在 `GET /api/seo/public/indexnow/:keyFile` 自动托管 `<key>.txt` 校验文件。
   - **Google (`google_indexing`)**：基于 Service Account RS256 JWT（内存缓存至过期前 2 分钟）推送 Indexing API v3 (`URL_UPDATED` / `URL_DELETED`) 及 Search Console Sitemap (`SITEMAP_PING`)。
   - **Facebook / Meta (`fb_scrape`)**：调用 Graph API `scrape=true` 即时刷新新商品/新文章 OpenGraph 分享卡片缓存。

2. **多平台服务端转化回传 CAPI & 客户步序停留采集 (`kind = "conversion"`)**
   - **零明文 PII 入库**：`email`（含 Gmail 点号与 `+tag` 归一化）、`phone`（纯数字 E.164）、`user_ref` 在进入内存的第一时间完成 SHA-256 哈希并擦除原值，PostgreSQL/SQLite 与日志零明文。
   - **全渠道 CAPI**：支持 **GA4 Measurement Protocol (`google_mp`)**、**Google Ads Data Manager (`google_ads`)**、**Bing UET CAPI (`bing_capi`)**、**Facebook / Meta CAPI (`fb_capi`，缺失 `_fbc` 时按规范自动由 `fbclid` 合成 `fb.1.<occurred_ms>.<fbclid>`)**。
   - **免屏蔽前端探针 (`/api/seo/public/init.js`)**：自动捕获 `gclid/gbraid/wbraid/msclkid/fbclid/ttclid/_fbp/_fbc/utm_*`，跟踪客户会话单调步序 `step_seq`、SPA 路由跳转与剔除后台挂起时长的真实前台活跃停留 `dwell_ms` (`page_exit`)，暴露 `window.pfSeo.step()` / `window.pfSeo.getAttribution()`。
   - **双模式 (`hub` / `relay`) + 无缝镜像 `svc-ads` (`ads.mmom.com`)**：业务站可设为 `relay` 一键加密转发至中心 Hub；中心 Hub 开启 `ads_mirror` 后自动同步 `/track`（含 `page_view` / `page_exit` `dwell_ms` / 漏斗步骤）与 `/purchase`，并自动剥离 `msclkid`/`fbclid`/`ttclid` 的 `click_id`（映射为 `utm_source = bing/facebook/tiktok`），彻底防止旧版 `svc-ads` 将非 Google 点击误判为 `gclid`。
