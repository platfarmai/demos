# svc-desk — Omnichannel Support Agent & SLA Fulfillment Workbench

100% domain-agnostic PlatFarm plugin providing a unified omnichannel support desk, skill-based agent routing, AI Copilot reply drafting, and SLA fulfillment ticket management with proof gating and proportional refunds.

## Core Capabilities

1. **Agent Presence, Skills, Queues & Auto-Routing**:
   - `DeskAgent` (`online | busy | away | offline`, skills, `max_concurrent`, `active_count`) and `DeskQueue` (`least_loaded | round_robin | manual`, `required_skills`, `sla_first_response_sec`, `sla_fulfill_sec`, `ai_auto_draft`).
   - Automatic skill-aware routing for incoming conversations from `svc-relay`, automatic fallback to the unassigned Claim Pool when capacity is full, and atomic Claim (`409` conflict guard), Transfer, and Resolve load accounting.
2. **Unified Omnichannel Inbox + AI Copilot**:
   - Ingests omnichannel messages via `POST /api/desk/internal/inbound` (idempotent `externalMsgId` deduplication), pushes live updates via `svc-realtime`, dispatches agent replies back through `svc-relay` (`POST /api/relay/conversations/:convNo/send`), and supports internal agent-only notes that never leave the desk.
   - `POST /api/desk/conversations/:convNo/ai-draft` combines `svc-rag` knowledge-base citations with `svc-ai` chat completions (with deterministic fallback when unconfigured).
3. **SLA Fulfillment Tickets, Proof Gate, Guest Tracking & Proportional Refunds**:
   - Full lifecycle (`open -> claimed -> in_progress -> delivered -> closed`, plus `refunding / refunded / cancelled`) with partial unit progress (`delivered_units / total_units`) and SLA deadlines.
   - **Mandatory Proof Gate**: `POST /api/desk/tickets/:ticketNo/deliver` rejects (`400 PROOF_REQUIRED`) unless at least one `svc-file` proof (`fileId` or `fileUrl`) is attached (dynamically controlled via `svc-config` namespace `desk` key `desk.require_proof_on_deliver`, default `true`).
   - **Guest Capability Token Tracking**: Ticket creation returns a one-time bearer token (only SHA-256 hash stored) powering public `GET /api/desk/public/track/:token` and `POST /api/desk/public/track/:token/confirm` without requiring a user account.
   - **Proportional Refund**: `POST /api/desk/tickets/:ticketNo/refund` computes undelivered proportional cents (`round(total_cents * (total_units - delivered_units) / total_units)`) or validates explicit `refundCents`, executes refund via `svc-pay` (`POST /api/pay/refunds`), and records `DeskTicketEvent` + `svc-audit`.

## Key Endpoints (`/api/desk`)

| Group | Endpoints |
| :--- | :--- |
| Health & Identity | `GET /healthz`, `GET /readyz`, `GET /api/desk/me`, `GET /api/desk/config/status` |
| Agents & Queues | `GET/POST /api/desk/agents`, `PATCH /api/desk/agents/:id`, `POST /api/desk/agents/me/presence`, `GET/POST /api/desk/queues`, `PATCH /api/desk/queues/:queueKey` |
| Omnichannel Inbox | `POST /api/desk/internal/inbound`, `GET /api/desk/conversations`, `GET /api/desk/conversations/:convNo/messages`, `POST .../claim`, `POST .../transfer`, `POST .../reply`, `POST .../ai-draft`, `POST .../resolve` |
| Fulfillment Tickets | `GET/POST /api/desk/tickets`, `GET /api/desk/tickets/:ticketNo`, `POST .../claim`, `POST .../progress`, `POST .../proofs`, `POST .../deliver`, `POST .../refund` |
| Public Guest Tracking | `GET /api/desk/public/track/:token`, `POST /api/desk/public/track/:token/confirm` (no JWT required) |
| Admin Console | `GET /api/desk/console` (Vue 3 + `@inertiajs/vue3` + `pf-ui`) |

## Build & Verify (Host)

```bash
cd web && npm install --registry=https://registry.npmmirror.com --no-audit --no-fund && npm run build
cd ..
CGO_ENABLED=0 GOMAXPROCS=4 GOPROXY=https://goproxy.cn,direct go mod tidy
CGO_ENABLED=0 GOMAXPROCS=4 go vet ./...
CGO_ENABLED=0 GOMAXPROCS=4 go test -p 2 -parallel 2 -v ./...
CGO_ENABLED=0 GOMAXPROCS=4 go build -p 2 -o nul .
CGO_ENABLED=0 GOMAXPROCS=4 go build -p 2 -o nul ./tests/contract
```
