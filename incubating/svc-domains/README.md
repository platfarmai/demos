# `svc-domains` — Multi-Tenant Custom Domains, Cloudflare for SaaS TLS & White-Label Site Host Resolver

A 100% domain-agnostic PlatFarm first-party plugin for any SaaS, documentation portal, storefront, or AI application that needs multi-tenant custom domains, automated Cloudflare for SaaS TLS lifecycle management, and host-based white-label theme/SEO resolution.

## Key Capabilities

- **Multi-Tenant White-Label Sites (`domain_sites`)**: Manage per-tenant `siteKey`, theme preset, brand color with automatic WCAG 2.x relative-luminance `onBrandColor` calculation (`#17120a` or `#ffffff`), locale, currency, and arbitrary `seo` / `meta` JSON documents.
- **Globally Unique Custom Domains (`custom_domains`)**: Normalize hosts (`lowercase`, strip `:port` and trailing `.`), enforce global host uniqueness, primary domain switching, and local/reserved host guards.
- **Cloudflare for SaaS TLS Automation**:
  - Dynamically reads credentials from **`svc-config` namespace `domains`** (30s TTL cache) with seamless environment-variable fallback — **zero plaintext secrets stored in `svc-domains` DB**.
  - Automatic custom hostname creation + `1406` duplicate adoption (`FindHostname`), DNS verification record extraction (routing `CNAME`, ownership `TXT`/`HTTP`, certificate DCV), manual refresh/provision (`POST .../refresh?provision=true`), and background status poller.
- **Fast Host Resolver (`GET /api/domains/resolve?host=<h>`)**: Resolves incoming hosts to site theme, WCAG `onBrandColor`, `primaryHost`, `seo`, `meta`, and TLS status (supports global resolution via internal service tokens and tenant-scoped resolution via user access tokens).
- **Embedded Admin Console (`/api/domains/console`)**: Lightweight Inertia.js + Vue 3 + `pf-ui` Web Components UI embedded directly inside the Go binary.
- **Compliance & Observability**: Asynchronous `svc-audit` logging on mutations, Prometheus `/metrics`, `/healthz`, `/readyz`, OpenAPI & MCP tool declarations (`domains.resolve_host`, `domains.list_sites`, `domains.bind_domain`).

## Dynamic Configuration (`svc-config`)

Configure the `domains` namespace in `svc-config` (or fallback environment variables):

| `svc-config` Key (`namespace=domains`) | Env Fallback | Description |
| :--- | :--- | :--- |
| `cf_api_token` | `CF_API_TOKEN` | Cloudflare API token with Custom Hostnames permission (store encrypted in `svc-config`) |
| `cf_zone_id` | `CF_ZONE_ID` | Cloudflare Zone ID enabled for Cloudflare for SaaS |
| `cf_cname_target` | `CF_CNAME_TARGET` | Fallback origin CNAME target shown to customers (e.g. `edge.example.com`) |
| `cf_ssl_method` | `CF_SSL_METHOD` | DCV method: `http` (default) or `txt` |
| `cf_api_base_url` | `CF_API_BASE_URL` | Optional Cloudflare API base URL override |

When `cf_api_token` or `cf_zone_id` is unset, `svc-domains` operates smoothly in manual TLS mode.

## Installation on PlatFarm

```bash
# Install directly from local directory
pctl install E:\work\demos\incubating\svc-domains

# Verify zero-downtime routes & contract trio
pctl check --e2e
```

## API Quickstart

```bash
# 1. Check Cloudflare integration status (never leaks API token)
curl -H "Authorization: Bearer $TOKEN" http://localhost:18000/api/domains/integrations

# 2. Create a white-label site
curl -X POST http://localhost:18000/api/domains/sites \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{
    "siteKey": "docs-portal",
    "name": "Acme Developer Portal",
    "themePreset": "minimal",
    "brandColor": "#2563eb",
    "locale": "en",
    "currency": "USD",
    "seo": {"title": "Acme Docs", "description": "Developer documentation"}
  }'

# 3. Bind a custom domain (auto-provisions Cloudflare for SaaS TLS when configured)
curl -X POST http://localhost:18000/api/domains/sites/docs-portal/domains \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"host": "docs.acme.com", "isPrimary": true}'

# 4. Refresh TLS validation status (or pass ?provision=true for manual domains)
curl -X POST http://localhost:18000/api/domains/sites/docs-portal/domains/1/refresh \
  -H "Authorization: Bearer $TOKEN"

# 5. Resolve a host (from edge/frontend/BFF using a service token or user token)
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:18000/api/domains/resolve?host=docs.acme.com"
```

## Local Development & Testing

```bash
# Build Admin UI bundle
cd web && npm install --registry=https://registry.npmmirror.com --no-audit --no-fund && npm run build

# Run unit tests (zero-CGO pure-Go :memory: SQLite, no Docker required)
cd .. && CGO_ENABLED=0 GOMAXPROCS=4 go test -p 2 -parallel 2 -v ./...

# Build server & contract test binaries
CGO_ENABLED=0 GOMAXPROCS=4 go build -p 2 -o nul .
CGO_ENABLED=0 GOMAXPROCS=4 go build -p 2 -o nul ./tests/contract
```
