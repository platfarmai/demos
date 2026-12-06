# `svc-nftmail` — Non-Custodial NFT Ownership-Routed & E2EE Web3 Mailbox

`svc-nftmail` (`/api/nftmail`) is a 100% non-custodial Web3 & NFT encrypted mailbox plugin for **PlatFarm**.

## Core Highlights

1. **Dynamic On-Chain NFT Ownership Routing (`routing.go`)**
   - Supports flexible Web3 recipient handles:
     - Direct EVM / Solana wallets: `0x71C...`, `0x71c...@nftmail.local`, or Solana Base58
     - Web3 names (ENS / SNS): `vitalik.eth`, `vitalik.eth@nftmail.local`, `alice.sol` (via `svc-chain` `ChainResolveName`)
     - NFT Collection Asset Handles: `bayc-8888@nftmail.local`, `bayc#8888`, or `ethereum:0xBC4CA0...:8888`
   - **Live `ownerOf` Access Control**: NFT asset inboxes are never statically pinned to old holders. Every list/read/accept/spam request queries `svc-chain` `ChainOwnerOf` in real time. When an NFT transfers on-chain from Alice to Bob, Alice immediately loses access (`403`) and Bob immediately gains access (`200`).
2. **Zero-Knowledge E2EE Envelope (`crypto_envelope.go` + Browser WebCrypto)**
   - Standards-compliant **ECDH P-256 + HKDF-SHA256 + AES-256-GCM** (`info = "platfarm-nftmail-e2ee-v1"`), bit-for-bit interoperable between Go stdlib (`crypto/ecdh`) and browser `window.crypto.subtle`.
   - Private keys never touch the server. Payloads > 4 KB automatically offload ciphertext envelopes to `svc-file` (S3/MinIO) with graceful inline fallback.
   - Optional EIP-191 (`secp256k1` ECDSA recovery) & Solana (`Ed25519`) sender signature verification.
3. **Token-Gated Anti-Spam & Micro-Postage Staking (`policy.go`)**
   - Recipients configure per-wallet or per-NFT Token-Gates (`ChainBalanceOf >= gate_min_balance` -> free pass to `inbox`) and Stranger Postage stakes (`svc-billing` `BillingCharge` -> `staked` / `escrowed`, `402 Payment Required` when insufficient).
   - **Accept & Refund** (`POST /api/nftmail/messages/:id/accept`) refunds staked credits to sender via `BillingTopup`; **Mark Spam** (`POST /api/nftmail/messages/:id/spam`) slashes staked postage (`postage_status = "slashed"`).
4. **Agent Mesh (`svc-mesh`) & Embedded Console (`pfinertia` + Vue 3 + `pf-ui`)**
   - Exports 4 governed MCP tools (`nftmail.list_inbox`, `nftmail.read_message`, `nftmail.lookup_public_key`, and HITL-gated `nftmail.send_mail`).
   - Ships an embedded 4-tab Console at `/api/nftmail/console`.

## Installation & Verification

```bash
# Host verification (zero Docker required, pure-Go SQLite :memory:)
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -v -p 2 -parallel 2 ./...

# Install onto PlatFarm
E:\work\platfarm\tools\pctl\pctl.exe install E:\work\demos\incubating\svc-nftmail
```
