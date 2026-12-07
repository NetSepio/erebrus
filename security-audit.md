# Security & Data-Capture Audit (v2.0)

This internal engineering review covers the Erebrus node and its connections to devices, the gateway, and the host. The original v2 review dates to July 2026. For the implications for someone using the VPN, see [Who can see what](privacy.md).

***

## 1. Architecture & trust boundaries

```
  client ── WireGuard / VLESS+REALITY / Hysteria2 ──▶ NODE ──▶ internet
                                                       │
                          HTTPS + WebSocket (control)  ▼
                                                    GATEWAY

  gateway ── exact-purpose peer and Drop API ──▶ NODE ── private RPC ──▶ KUBO
                                                               │
                                                  IPFS swarm ◀──┘
```

| Boundary                   | Carries                                                                        | Trust                                                                   |
| -------------------------- | ------------------------------------------------------------------------------ | ----------------------------------------------------------------------- |
| client ↔ node (data plane) | the user's traffic                                                             | end-to-end via WireGuard keys; node is the exit                         |
| gateway → node (`/api/v2`) | provisioning, bundles, Drop streams                                            | node key plus a PASETO for that route's purpose                         |
| node → gateway (WS)        | identity, heartbeat, per-client byte deltas                                    | node PASETO                                                             |
| node ↔ host                | SQLite DB, `.env`, WG kernel iface                                         | host root                                                               |
| node ↔ Kubo                | bounded object streams and admin RPC on the Compose network                    | exact-purpose node API; RPC not host-published                          |
| internet → Kubo gateway    | no direct public access; reads by CID go through the authenticated Erebrus API | Kubo gateway `8080` and RPC `5001` are internal to the VPN/node network |

The node is the **exit point**: it necessarily sees the source (client) and can observe destination IPs of forwarded packets at the network layer. The design goal is to **store and transmit as little of that as possible**.

***

## 2. Data-capture inventory (privacy posture)

### Stored on the node (SQLite, `STATE_DIR/erebrus.db`)

* **Per peer:** id, name, wallet address, WG public key, assigned tunnel IP, WG preshared key (legacy or opened from a sealed PSK), whether that PSK arrived sealed, whether the latest change has reached WireGuard (`wg_synced`), generated proxy UUID/password, timestamps, expiry.
* **Node settings:** WireGuard server keys, current and grace-period age identities for sealed PSKs, the node API certificate and private key, REALITY keys and short ID, VLESS UUID, Hysteria2 password, and Hysteria2 certificate and key.

### Stored in optional Drop `kubo_data`

* Kubo libp2p identity, repository metadata, blocks, and pins.
* Object bytes supplied by the gateway. Drop's higher-level encryption policy is gateway/client responsibility; Kubo stores the bytes it receives.

### Traffic and DNS logs

The VPN peer database stores configuration. It does not retain packet contents, a per-flow history, or the destinations of forwarded packets. The optional private DNS service can log queries when its operator enables `DNS_QUERY_LOGS`. A host operator or external resolver can also run independent logging.

### Transmitted to the gateway (authenticated WS)

* Identity (`peer_id`, `did`, `ip_hash`), spec (cpu/mem/region/**raw IP**), capabilities, endpoints (+ public keys).
* Heartbeat: cpu/mem %, **cumulative interface rx/tx**, self-speedtest.
* `usage_report` (60s): **per-client rx/tx byte deltas + last handshake**, keyed by the gateway-issued client UUID.

The gateway can associate a peer ID with an account and its bandwidth usage. A sealed PSK stays out of the gateway’s credential response. Account and usage records still exist.

### Logs (slog JSON → stderr)

* Node identity and operational warnings/errors only. Tokens, client keys, and request bodies are **not** logged. Drop upload bodies, CIDs, and the temporary Kubo private-key handoff are not logged. Internal error strings are no longer echoed to API clients (see F4).

### Third parties

* **DNS** defaults to `1.1.1.1` (Cloudflare) → see F5.

***

## 3. Open findings

Severity: 🔴 high · 🟠 medium · 🟡 low. Only items that still need operator action, roadmap work, or explicit acceptance.

| #   | Severity | Finding                                                             | Action                                                                                                     |
| --- | -------- | ------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| F5  | 🟠       | DNS sent to a third party (Cloudflare) by default                   | Set the resolver and upstream appropriate for the deployment                                                       |
| F6  | 🟠       | Key material at rest unencrypted in SQLite / `.env`                 | Operator: FDE, access control; repo: `0600` perms                                                          |
| F7  | 🟡       | `/metrics` and `/api/v2/stats` are public (coarse aggregates only)  | Operator: firewall scrapers if sensitive                                                                   |
| F8  | 🟠       | No application-level rate limiting                                  | Restrict API access and use provider UDP flood protection                                                  |
| F10 | 🟡       | Shared node-wide carrier credentials              | Rotate carrier credentials and protect distribution                                                              |
| F11 | 🟡       | Hysteria2 self-signed cert + client `insecure`                      | Accepted — inner WG payload stays confidential                                                             |
| F12 | 🔴       | Publishing Kubo admin RPC grants unauthenticated repository control | Compose keeps `5001` internal; raw Kubo `8080` is not host-published; operator must not add a host mapping |

### F5 — DNS resolver visibility

The Standard profile defaults to `WG_DNS=1.1.1.1`. Set `WG_DNS` to a trusted resolver if clients should use a different one. Where a node forwards DNS, also check the upstream resolver and query logging settings.

### F6 — Secrets at rest (PARTIALLY MITIGATED)

The DB holds the WG server private key, REALITY key, Hy2 cert key and per-peer PSKs; `.env` holds the mnemonic and `NODE_KEY`. Host compromise ⇒ node impersonation. WireGuard's forward secrecy protects _past_ sessions (ephemeral session keys), but a stolen static key lets an attacker impersonate the node going forward. **Mitigations in repo:** `STATE_DIR` is `0700`; the DB (+WAL/SHM) is now forced to `0600`; the installer writes `.env` through an owner-only temporary file and moves it into place, and the install summary does not print `NODE_KEY`. **Operator:** use full-disk encryption; restrict host access; rotate the mnemonic ⇒ new node identity. Drop's Kubo identity and stored blocks live in `kubo_data`; use full-disk encryption and restrict Docker/host access to protect them.

### F7 — Public metrics/stats (BY DESIGN)

`/metrics` (Prometheus) and `/api/v2/stats` (the dashboard's coarse aggregates: connected count, cumulative bytes, uptime) are unauthenticated. They expose **no per-client data**. Operators who consider even aggregates sensitive can restrict access to the gateway and trusted monitoring hosts at the firewall.

### F8 — No rate limiting (OPERATOR)

There is no app-level throttle on the API or the data-plane listeners. Risks: token brute-force (bounded by the 401 fail-closed + strong token), address-pool exhaustion via mass provisioning (requires the node token, held only by the gateway), and UDP floods on WG/Hy2. **Mitigations:** provisioning is gateway-gated by entitlement; restrict the management port at the firewall, preserve the node’s pinned TLS connection, and use the provider’s UDP flood protection.

### F10 — Shared carrier credentials

Devices can share a node’s outer carrier credentials. WireGuard still requires a registered device key before it will carry VPN traffic. The operator CLI provides `erebrus rotate carriers` for credential rotation. Restart the node to serve the updated credentials and account for the configured grace period.

### F11 — Hysteria2 self-signed TLS (ACCEPTED)

Hy2 uses a self-signed cert; clients connect with `insecure`. An active MITM on `:443/udp` sees only the **inner WireGuard-encrypted payload** (the client pins the node's WG public key from the bundle), so confidentiality holds. REALITY (the TCP carrier) resists MITM by design.

### F12 — Kubo admin exposure (OPERATOR — never publish)

Kubo RPC `5001` controls pins, configuration, and repository operations. The supplied Compose files keep it on the private network and publish swarm `4001/tcp+udp`. The Kubo gateway and RPC are not exposed publicly; reads go through the authenticated Erebrus API. `Gateway.NoFetch=true`, DNSLink, and the delegated `/routing/v1` API are disabled so the node does not act as a recursive or routing gateway. Do not add a host mapping for `5001` or the raw Kubo gateway `8080`; use the authenticated node proxy for WebUI access.

### Resolved in codebase (no action)

* **F1** — API auth no longer fails open when `NODE_KEY` is unset (release fails closed). `NODE_API_TOKEN` is accepted as the same value.
* **F2** — Token compare uses `crypto/subtle.ConstantTimeCompare`.
* **F3** — The node API on `:9080` is TLS 1.3 for every non-loopback caller, on the same socket; loopback (the container healthcheck and `erebrus status`) stays plain HTTP. The certificate is self-signed, separate from the Hysteria2 one, and stored under `api_tls_cert_pem` / `api_tls_key_pem`. The node advertises its SubjectPublicKeyInfo SHA-256 as `capabilities.pq.api_tls_spki_sha256` over the authenticated gateway WebSocket, and the gateway pins it instead of a CA chain and never follows a redirect. Plain HTTP from a non-loopback address is refused. Firewalling `:9080` to the gateway is still good hygiene. A reverse proxy that terminates TLS in front of the node would present a different key and fail the pin; pass TLS through instead.
* **F4** — API errors are generic; detail logged server-side only.
* **F9** — Stealth `direct` outbound pinned to `127.0.0.1:<wg-port>`; WG auth still required.
* **Drop authorization** — every Drop route requires the node key plus a node-targeted PASETO with the route's exact purpose; debug mode does not bypass it.
* **Peer authorization** — `GET /api/v2/peers`, `PUT /api/v2/peers/{id}`, `DELETE /api/v2/peers/{id}` and `GET /api/v2/peers/{id}/credentials` require the node key plus a PASETO whose purpose is `peer_list`, `peer_upsert`, `peer_delete` or `peer_credentials`. A token for another purpose, or with no purpose, is refused. Debug mode still accepts the node key as a bearer on those peer routes only.
* **Credential withholding** — credentials are not returned until WireGuard has applied the peer. Until then the peer list shows it disabled and `load.wg_peers_pq` omits it.
* **SQL injection / command injection / IP races / peer name injection** — reviewed safe in v2.

***

## 4. Operator hardening checklist

* [ ] Keep `NODE_KEY` in the owner-only installer configuration. The install summary points to `.env`. `NODE_API_TOKEN` is the legacy variable name.
* [ ] Prefer firewalling `:9080` to the gateway. It is TLS 1.3 with a pinned certificate, but has no rate limiting (F8). Do not put a TLS-terminating proxy in front of it; that breaks the gateway's pin.
* [ ] Open only what's needed: `51820/udp`, `443/tcp`, `443/udp`, and Drop `4001/tcp+udp` when enabled.
* [ ] Never publish Kubo admin RPC `5001` or the raw Kubo gateway `8080`; use the exact-purpose node proxy.
* [ ] Keep `Gateway.ExposeRoutingAPI=false` and automatic Kubo GC enabled.
* [ ] Enable full-disk encryption; keep `.env` and `STATE_DIR` `0600/0700`.
* [ ] Treat `kubo_data` as sensitive persistent storage; disable Drop without `down -v` and remove the volume only as an explicit destructive action.
* [ ] Run on a dedicated host/VM; minimise other services.
* [ ] Consider a local DNS resolver (avoid the Cloudflare default).
* [ ] Keep the OS + `wireguard` module patched; rebuild the image for sing-box CVEs.
* [ ] Back up the mnemonic securely; rotating it changes the node identity.

## 5. Release-readiness notes

**Done:** reproducible `-tags with_utls` builds; gitleaks CI; `/healthz`; node self-speedtest on heartbeats (`internal/speedtest`).

**Operator awareness (not blockers):**

* WireGuard teardown on SIGTERM relies on `wg-quick down` / `PostDown` — document for restarts.
* Container needs `NET_ADMIN`; compose uses `cap_add` rather than `privileged`.
