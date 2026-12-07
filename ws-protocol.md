# Erebrus Node ↔ Gateway WebSocket Protocol

The gateway uses the control channel to discover what the node supports and receive health and usage updates. A node advertises its signed post-quantum key in `hello` and counts confirmed sealed peers in `heartbeat`. The VPN data path runs between the device and the node. [How key delivery works](post-quantum.md)

The examples below show selected fields from the v2 protocol. Each WebSocket message has a type and a data object.

```json
{"type":"hello","data":{}}
```

## Node hello

The node sends `hello` whenever the WebSocket connects. Drop-capable nodes add
an optional `capabilities.drop` object and a coarse `services.drop` state:

```json
{
  "type": "hello",
  "data": {
    "node_id": "12D3...",
    "version": "2.0.0",
    "capabilities": {
      "access_mode": "public",
      "drop": {
        "enabled": true,
        "accepts_public_uploads": true,
        "webui_available": false
      }
    },
    "services": {
      "vpn": "active",
      "drop": "active"
    }
  }
}
```

`capabilities.drop` is omitted by nodes that do not implement Drop.
File operations remain available through the authenticated Erebrus gateway.

## Node heartbeat

Drop-capable nodes add an optional `drop` object to `heartbeat`. The Kubo
version is also mirrored in `versions.kubo`, while `services.drop` preserves
the existing coarse service model.

```json
{
  "type": "heartbeat",
  "data": {
    "ts": 1765584000,
    "status": "online",
    "versions": {
      "node": "2.0.0",
      "kubo": "0.42.0"
    },
    "services": {
      "vpn": "active",
      "drop": "active"
    },
    "drop": {
      "state": "active",
      "kubo_version": "0.42.0",
      "repo_size_bytes": 1048576,
      "storage_max_bytes": 10000000000,
      "num_objects": 12
    }
  }
}
```

Drop service states are:

```text
disabled | starting | active | degraded | full | unreachable
```

The gateway uses exact capacity for admission control. Public discovery must
project only eligibility and a coarse `available | low | full` capacity state.
Neither message may contain the Kubo RPC URL, credentials, private keys, or
private organization data.

## Post-quantum PSK delivery — additive fields (v2.0+)

A node can accept a WireGuard preshared key that the client sealed to the
node's age hybrid recipient (ML-KEM-768 + X25519). The gateway relays the sealed
blob and cannot read it. All fields are optional: older nodes omit them and
behave as before. Keys, signatures and sealed blobs are standard base64 with
padding unless stated; WireGuard keys use the WireGuard config encoding.

### `hello.capabilities.pq` (node → gateway)

```json
{
  "capabilities": {
    "access_mode": "public",
    "pq": {
      "v": 1,
      "psk_recipient": "age1pq1...",
      "psk_recipient_sig": "<base64 Ed25519 signature>",
      "api_tls_spki_sha256": "<64 lowercase hex characters>"
    }
  }
}
```

- `v` is `1`.
- `psk_recipient` is an age hybrid recipient (`age1pq1` prefix).
- `psk_recipient_sig` is a plain Ed25519 signature by the node's libp2p
  identity key (the key embedded in `node_id`) over the UTF-8 bytes of
  `"erebrus-pq-v1\n" + node_id + "\n" + endpoints.wireguard.public_key + "\n" + psk_recipient`.
- A node is **PQ-capable** when `psk_recipient` is present and
  `psk_recipient_sig` verifies. The gateway verifies it on every `hello`; on
  failure it drops both recipient fields, keeps `api_tls_spki_sha256`, and logs
  the failure. Clients verify the signature again themselves.
- `api_tls_spki_sha256` is the SHA-256 of the node API certificate's
  SubjectPublicKeyInfo. It is independent of the recipient fields and may be
  sent alone.
- Each `hello` replaces the stored object, so a node rotates its recipient or
  certificate by sending a fresh `hello` on the open connection. The gateway
  serves the stored object unchanged in the node records clients fetch.

When `api_tls_spki_sha256` is present, the gateway calls the node API over
HTTPS (an `http://` registration URL is upgraded to `https://` on the same
host and port) and accepts the connection only when the leaf certificate's
SPKI hash matches. It does not verify a CA chain and never follows a redirect
from the node API. When the field is absent, the gateway keeps plain HTTP.

### `heartbeat.load.wg_peers_pq` (node → gateway)

```json
{ "load": { "wg_peers_registered": 42, "wg_peers_connected": 17, "wg_peers_pq": 9 } }
```

- Count of confirmed, enabled, unexpired peers whose PSK was delivered sealed.
  A peer is confirmed only after WireGuard has applied it. Omitted by older
  nodes; the gateway treats absence as unknown, not zero.

### Node REST: sealed PSK in `PUT /api/v2/peers/{id}`

Not a WebSocket message, recorded here because the gateway relays it:

- Request: optional `wg_psk_sealed`, an age v1 binary file encrypted to
  `psk_recipient` only, base64. Mutually exclusive with `wg_preshared_key`.
  The plaintext is exactly
  `{"v":1,"psk":"<base64 32 bytes>","client_wg_public_key":"...","node_wg_public_key":"...","node_id":"...","exp":<unix seconds>}`.
  The node accepts an `exp` in the future and at most 10 minutes ahead.
- Response: for a sealed peer the bundle never contains the PSK and carries
  `wireguard.psk_mode: "sealed"`. The field is absent for other peers. The
  upsert returns that bundle only after WireGuard has applied the peer.
  `GET /api/v2/peers/{id}/credentials` answers 503 while the peer is still
  unconfirmed, including from process start until the interface is up.
- Each peer route requires `X-Erebrus-Node-Key` and a gateway PASETO for this
  node with that route's purpose: `peer_list`, `peer_upsert`, `peer_delete`
  or `peer_credentials`. A token signed for a different purpose is refused.
- The gateway forwards `wg_psk_sealed` (at most 4 KiB) unchanged and only to a
  PQ-capable node; otherwise it answers `PQ_UNAVAILABLE`. It never logs, stores
  or caches the value.
