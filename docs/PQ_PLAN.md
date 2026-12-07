# Erebrus Quantum: node work order (`feat/pq-plan`)

> **Historical design document.** This work order describes the original implementation plan across several repositories. The published [post-quantum guide](../post-quantum.md) explains the node that ships today and how to check a live VPN session.

Repo: `NetSepio/erebrus`. Save this file as `docs/PQ_PLAN.md`.
Companion work orders on the same branch name: `erebrus-gateway`, `erebrus-vpn`, the AI repo, the Drop client repo.

## Goal

A WireGuard tunnel whose preshared key (PSK) was delivered under hybrid post-quantum encryption, so recorded traffic cannot be decrypted later by a quantum computer. The node gains one small package and four additive fields (`capabilities.pq`, `wg_psk_sealed`, `wireguard.psk_mode`, `load.wg_peers_pq`). No new service, listener port, env var or VPN protocol.

## Decisions (not open for redesign)

1. **Sealed PSK, not direct TLS enrollment.** The client encrypts a random PSK to this node's age hybrid recipient (`filippo.io/age` v1.3+, ML-KEM-768 + X25519). The gateway relays the ciphertext and cannot read it. Clients never call the node API directly.
2. **Carriers are untouched.** VLESS+REALITY and Hysteria2 wrap the same WireGuard tunnel (`architecture.md`, "WireGuard is the endpoint"), so the PSK covers every carrier. Do not edit `internal/stealth` beyond the redaction in N3.
3. **The node never returns a sealed PSK.** The client already holds it. Peers created with the legacy `wg_preshared_key` behave as today.
4. **No custom cryptography.** age is used as-is. No KEM, combiner or envelope code written here.
5. **Additive protocol changes only.** `ws-protocol.md` is the source contract. The gateway copy changes first, then `erebrus-gateway/internal/nodehub/messages.go`, then the mirror here.

## Verified facts (commit `24fac84`, 2026-11-27)

- `go 1.26.11` (`go.mod:3`, `Dockerfile:3`). `crypto/tls` offers X25519MLKEM768 by default.
- No `CurvePreferences` or `GODEBUG` override in non-test code. The only one is `internal/stealth/bootstrap_transport_test.go:48` (test). Leave it.
- Outbound gateway calls use a default `http.Client` (`internal/gatewayclient/register.go:134`, `:239`, `heartbeat.go:45`, `credentials.go:34`) and a default `websocket.Dialer` (`client.go:157`). They are already hybrid-capable. Nothing to change.
- The API listener is plain HTTP: `internal/nodeapp/run.go:289-298`. This is open finding F3 in `security-audit.md`.
- PSK plumbing already exists: `PeerRequest.WGPresharedKey` (`internal/api/types.go:40`), validation (`internal/node/service.go:191`), store (`internal/store/store.go:38`), wgctrl sync (`internal/wg/sync.go:90`).
- The PSK is echoed back to the caller today: `buildBundle` (`internal/node/service.go:202`) renders it through `internal/wg/template.go:42` and `stealth.BuildPeer(..., p.WGPresharedKey)` (`service.go:228`, `internal/stealth/profile.go:140`). `GET /api/v2/peers/:id/credentials` (`internal/api/server.go:124`) re-renders it.
- A self-signed certificate generator exists: `internal/stealth/tlscert.go:52`. Settings persistence pattern: `getOrSet` in `internal/stealth/secrets.go`.
- libp2p identity is Ed25519, derived from the mnemonic: `internal/p2p/identity.go:40`; `PeerID()` at `internal/p2p/p2p.go:151`.

Re-check each reference before editing. Line numbers drift.

## Shared contract (identical in all five work orders)

Keys, signatures and sealed blobs are standard base64 with padding unless stated. WireGuard keys use the same encoding as a WireGuard config file.

**C1. Node PQ capability.** Sent as `capabilities.pq` in the node `hello`, served unchanged in the gateway's node record, and shown in node `/api/v2/status`:

```json
"pq": {
  "v": 1,
  "psk_recipient": "age1pq1...",
  "psk_recipient_sig": "<Ed25519 signature>",
  "api_tls_spki_sha256": "<lowercase hex>"
}
```

- The signature is plain Ed25519 by the node's libp2p identity key (the key embedded in `node_id`) over the UTF-8 bytes of `"erebrus-pq-v1\n" + node_id + "\n" + node_wg_public_key + "\n" + psk_recipient`.
- A node is **PQ-capable** when `psk_recipient` is present and `psk_recipient_sig` verifies. The gateway and the client each verify it.
- `api_tls_spki_sha256` is the SHA-256 of the node API certificate's SubjectPublicKeyInfo. It is independent of PQ capability and may appear without the recipient fields.

**C2. Sealed PSK.** One additive field in the existing peer upsert body, relayed unchanged client → gateway → node:

```json
"wg_psk_sealed": "<an age v1 binary file encrypted to psk_recipient only>"
```

The plaintext inside the age file is exactly this JSON:

```json
{"v":1,"psk":"<32 bytes>","client_wg_public_key":"...","node_wg_public_key":"...","node_id":"...","exp":1765584000}
```

- The client generates `psk` from the OS CSPRNG, one per upsert, and sets `exp` to now + 5 minutes (Unix seconds). The node accepts an `exp` that is in the future and at most 10 minutes ahead.
- `wg_psk_sealed` and `wg_preshared_key` are mutually exclusive. `wg_preshared_key` keeps its current behaviour.
- The gateway forwards `wg_psk_sealed` only to a PQ-capable node. Otherwise it returns `PQ_UNAVAILABLE`.
- The node rejects any mismatch or expiry. For a sealed peer it never returns the PSK, and the bundle carries `wireguard.psk_mode: "sealed"`. The field is absent for other peers.
- A completed WireGuard handshake is the confirmation that both ends hold the PSK.
- The node reports its count of sealed peers as `load.wg_peers_pq` in `heartbeat`.

**C3. Workspace policy** (gateway → clients):

```json
{"policy_version":1,"quantum_mode":"preferred","require_sealed_drop":false,"allow_local_plaintext":true}
```

- `quantum_mode` is `preferred` (default) or `required`.
- Under `required`: VPN peers must use a sealed PSK; new Drop sends and uploads must be `hybrid_sealed`; remote AI requests go only over a `pq_tunnel` path. Anything else is blocked, never downgraded.
- `require_sealed_drop` applies the Drop rule on its own, in either mode.
- `allow_local_plaintext` governs unsealed content to an explicitly paired device on the local network: AI requests, and Drop sends that are not sealed. Loopback is always allowed. When false, those are blocked with `LOCAL_PLAINTEXT_DISABLED`.
- A client that cannot refresh policy keeps enforcing its cached copy and reports `POLICY_STALE`. Stale never means weaker.

**C4. Labels.** The only strings used in UIs, logs and exports:

- VPN: `pq_psk`, `classical`, `blocked`
- Drop object: `hybrid_sealed`, `legacy_encrypted`, `plaintext`. Drop uploads declare one of these as `object_protection`.
- Path: `pq_tunnel`, `tunnel` (classical WireGuard), `public_tls`, `local_plaintext`, `blocked`

**C5. Reason codes.**

- `PQ_UNAVAILABLE`: a PQ-protected path is required or requested, and the node, tunnel or platform cannot provide it.
- `SEALED_REQUIRED`: policy requires a sealed PSK or a sealed Drop object, and the request is not sealed.
- `LOCAL_PLAINTEXT_DISABLED`: policy forbids unsealed content to local devices.
- `NOT_PAIRED`: the local device is not explicitly paired, or its pinned key changed.
- `INSECURE_TRANSPORT`: plain HTTP to a non-local destination, or a redirect that downgrades the scheme.
- `POLICY_STALE`: policy could not be refreshed; the cached copy is being enforced.

**C6. Claim boundary.** Key delivery is post-quantum; authentication (WireGuard keys, node identity, TLS certificates) is classical. The gateway is trusted to name the right node. `pq_tunnel` describes this device's hop to the node; the exit node and the inference host see plaintext. File names and sizes of sealed Drop objects stay visible. No FIPS claim.

**C7. Order across repos.**

1. Gateway G1, G2, G3.
2. Node N1, N2, N3.
3. VPN V1, V2. Drop D1 to D3 can start once the V1 bridge exists.
4. Gateway G4, then VPN V3, AI A1 to A3, Drop D4.
5. Gateway G5, node N4, VPN V4.

## Work, in order

### N1. TLS on the API listener (closes F3)

Hygiene that the PQ claim does not depend on, but a plaintext control hop undermines it. Small.

- Generalise `generateSelfSigned` so the API can load-or-create its own certificate under new settings keys (`api_tls_cert_pem`, `api_tls_key_pem`). Do not reuse the Hysteria2 certificate.
- The default bind is `0.0.0.0` (`SERVER`, `internal/config/config.go:118-120`) on one socket, while the Compose healthcheck and `internal/nodeapp/status.go:18` call `http://127.0.0.1`. So split per connection in `internal/nodeapp/run.go`: wrap the listener, hand connections whose remote address is loopback to the plain HTTP server, and wrap every other connection in TLS 1.3. One socket, no content sniffing, no new env var.
- A host-side `curl http://127.0.0.1:9080` against a published Docker port arrives from the bridge address, not loopback, so it now needs `https` with `-k`, or `docker compose exec`. Update the examples in `node.md` and `README.md`.
- Introduce `capabilities.pq` (C1) carrying only `v` and `api_tls_spki_sha256` for now: in `hello` (`internal/gatewayclient/messages.go`, additive field on `Capabilities`) and in `/api/v2/status` capabilities (`internal/api/types.go:103`). Update `ws-protocol.md` after the gateway copy. The gateway pins the hash. N2 adds the recipient fields to the same object.
- Log the negotiated group from `tls.ConnectionState.CurveID` at debug level, once per connection.
- Release order: gateway first (it falls back to HTTP for nodes without a pin), then nodes. State this in `CHANGELOG.md`.

Accept: Go client pinned to the SPKI negotiates `X25519MLKEM768`; a wrong pin fails; the in-container healthcheck and `erebrus status` still pass; plain HTTP from a non-loopback address is refused; `security-audit.md` F3 moved to resolved.

### N2. PQ identity and capability

- New package `internal/pq`: load-or-create an age hybrid identity in `node_settings` using the `getOrSet` pattern. age v1.3.2 exports `GenerateHybridIdentity`, `ParseHybridIdentity`, `ParseHybridRecipient`; recipients start with `age1pq1`. Re-check against the version you pin.
- Sign the C1 string with the libp2p host private key (`PrivKey.Sign`, plain Ed25519).
- Add `psk_recipient` and `psk_recipient_sig` to the `capabilities.pq` object introduced in N1, in both `hello` and `/api/v2/status`.

Accept: status and hello carry the full `pq` object; the signature verifies against the public key extracted from `node_id`; identity survives restart; the secret never appears in logs, status or hello.

### N3. Sealed PSK intake and bundle redaction

- Add `WGPSKSealed` (`wg_psk_sealed`) to `PeerRequest`.
- In `validatePeerInput` (`internal/node/service.go:182`) and `UpsertPeer` (`:103`): reject when both PSK fields are set; base64-decode, `age.Decrypt` with the node identity, cap plaintext at 1 KiB, strict-parse the C2 JSON, then check `client_wg_public_key == req.WGPublicKey`, `node_wg_public_key` and `node_id` equal this node's, `exp` in the future and at most 10 minutes ahead, `psk` is 32 bytes. Store the PSK through the existing path.
- Add a `psk_sealed` boolean column (new file in `internal/store/migrations`).
- Redaction: when `psk_sealed` is true, `buildBundle`, the client-conf template and the sing-box profile omit the PSK, and `WireGuardBundle` gains `psk_mode` set to `sealed` (`wireguard.psk_mode` in C2, omitted for other peers). Applies to `GET /peers/:id/credentials` too. Unsealed peers behave exactly as today.
- Errors stay generic to the caller (existing F4 rule); log the cause without key material.

Accept (table tests in `internal/node`): valid sealed upsert installs the PSK in wgctrl config; wrong recipient, wrong client key, wrong node key, wrong node id, expired, far-future `exp`, oversize, trailing data and both-fields-set are all rejected; no response body or log line contains the PSK; legacy `wg_preshared_key` and no-PSK peers unchanged.

### N4. Reporting and identity rotation

- Additive `wg_peers_pq` in heartbeat `Load` (count of enabled peers with `psk_sealed`).
- Rotate the age identity every 7 days. Keep the previous identity for 24 hours so registrations sealed to it still succeed, then delete it. On rotation, re-sign and send a fresh `hello` so the gateway replaces its stored `pq`; reconnect the WebSocket if the gateway reads `hello` only once per connection.

Accept: count matches the store; a blob sealed to the previous recipient is accepted inside the grace window and rejected after it.

## Out of scope

Rosenpass, a client-facing node endpoint, any KEM or handshake code, changes to carriers or `wg` sync logic, Kubo changes (sealed Drop objects are opaque bytes to the node), PQ signatures, new env vars.

## Report back per PR

Files changed, `make vet` and `make test` output (both set `-tags with_utls`), any contract ambiguity found, and unresolved risks. Stop and ask before changing the shared contract.
