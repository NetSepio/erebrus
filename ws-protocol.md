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

## v2.1 — additive fields and messages

Everything in this section is additive. A v2.0 gateway ignores the new node
fields, and a v2.0 node ignores the new gateway fields and messages. The
gateway is released first, so new nodes do not meet a v2.0 gateway.

### `hello.capabilities.access_mode` may be empty (node → gateway)

A node whose operator did not set `EREBRUS_ACCESS` leaves `access_mode` out of
`hello` and sends `"access_mode": ""` at registration. The gateway then
applies the registration token's access mode. `public` and `private` keep
their v2.0 meaning.

### `services.vpn` states (node → gateway)

`services.vpn` in `hello` and `heartbeat`, and `capabilities.services.vpn` in
both messages, carry the live VPN state:

```text
active | degraded | down
```

- `down`: the WireGuard interface is not up. The node keeps retrying the
  bring-up in the background.
- `degraded`: the interface is up, but the node's egress self-check has not
  passed yet or fails: IP forwarding is off, a FORWARD or MASQUERADE rule is
  missing, or a connection from the node's tunnel address does not reach the
  internet. The check runs after each bring-up and every 5 minutes (every
  minute while it fails).
- `active`: the interface is up and the self-check passes.

The gateway hides a node that reports anything but `active`.

```json
{
  "type": "hello",
  "data": {
    "node_id": "12D3...",
    "version": "2.1.0",
    "capabilities": { "services": { "vpn": "degraded" } },
    "services": { "vpn": "degraded" }
  }
}
```

### `hello_ack` gains `observed_ip`, `country` and `city` (gateway → node)

The address the gateway saw the node connect from and that address's GeoIP
location. Each is omitted when empty. The registration response carries the
same three fields.

```json
{"type":"hello_ack","data":{"heartbeat_interval_sec":30,"observed_ip":"203.0.113.5","country":"IS","city":"Reykjavik"}}
```

A node that worked out its own address (`WG_ENDPOINT_HOST` unset) stores a
different `observed_ip` and advertises it after its next restart. A node with
an explicit `WG_ENDPOINT_HOST` only logs a warning.

### `hello_ack.authoritative_access_mode` (gateway → node)

`hello_ack` may include `authoritative_access_mode` with `mode`, `forwarding`,
`reason`, `as_of`, and `fresh_until`. It decides whether clients of this node
may reach each other through it. The node lets them only while `forwarding`
is `legacy`, `reason` is `ok`, `mode` is `private`, and `fresh_until` is in
the future. A missing object denies, so a node on a gateway that predates
this field isolates its clients. The node does not treat its own
`EREBRUS_ACCESS` as that decision.

The node applies the statement to the running interface as soon as it
arrives, stores it, and applies the stored one after a restart while it is
still fresh. When `fresh_until` passes without a newer statement the node
isolates its clients again within a minute. The node logs one line each time
the policy in force changes.

### `sync_access_mode` command (gateway → node)

`args` is the same object as `hello_ack.authoritative_access_mode`. The
gateway sends it when the statement changes and as a periodic refresh. The
node handles it exactly like the object in `hello_ack` and answers with an
ordinary `command_result`.

### `sync_network` command (gateway → node)

`args` is one private network bound to this node:

```json
{"network_id":"…","node_peer_id":"…","status":"active","version":7,
 "dns_suffix":"lab.erebrus.internal",
 "members":[{"id":"m1","dns_name":"laptop.lab.erebrus.internal","tunnel_address":"100.64.0.2","state":"active"}],
 "services":[{"id":"s1","member_id":"m2","dns_name":"ollama.lab.erebrus.internal","protocol":"tcp","port":11434}],
 "grants":[{"id":"g1","src_member_id":"m1","dst_service_id":"s1","protocol":"tcp","port":11434,"expires_at":"2027-01-01T00:00:00Z"}]}
```

- `version` only increases for a `network_id`. The node re-applies an equal
  version and refuses a lower one. `status: "closed"` removes the network;
  the node remembers that version so an older snapshot cannot bring it back.
- A grant names its source member and exactly one of `dst_member_id` and
  `dst_service_id`. `tcp` or `udp` with a port allows that port. `any` with a
  port allows it on both. `any` with port `0` allows everything and is only
  valid between two members.
- The node refuses the whole snapshot, and keeps what it had, when it is for
  another `node_peer_id`, a member's `tunnel_address` is not a single host
  inside this node's WireGuard subnet, a grant names a member or service that
  is not in the snapshot, or a protocol or port is outside the list above.
- A grant whose member is `disabled` or has no `tunnel_address` yet, and a
  grant past `expires_at`, is left out. Expiry is enforced on the node.
- Everything not granted is dropped. Removing a grant also cuts connections
  that were opened under it.
- Names under `erebrus.internal` are answered by the node's tunnel DNS server
  and never forwarded. A member resolves its own names and the names it holds
  a grant to; every other query in the zone gets NXDOMAIN.

The reply carries the network and, on success, the version now in force:

```json
{"type":"command_result","data":{"request_id":"r1","ok":true,"error":"","network_id":"…","applied_version":7}}
```

A failed apply answers `ok: false` with `network_id` and no
`applied_version`.

### `hello.capabilities.network_sync` (node → gateway)

`true` on a node that implements `sync_access_mode` and `sync_network`. The
gateway sends neither command to a node without it.

### `probe_result` (gateway → node, new message)

The result of the gateway's traffic probe of this node:

```json
{"type":"probe_result","data":{"ok":false,"error":"no_egress","checked_at":"2026-12-17T10:00:00Z","protocols":{"wireguard":"ok","vless-reality":"ok","hysteria2":"unreachable"}}}
```

- `error` is one of `provision_failed`, `no_handshake`, `no_dns`, `no_egress`,
  `wrong_exit_ip`, or empty when `ok` is true.
- `protocols` maps each carrier to `ok` or `unreachable`.
- The node logs a failure at warn with a hint, logs a recovery at info, and
  shows the last result under `probe` in `/api/v2/status`.

### Probe peers

The probe provisions a peer whose id is `probe-` followed by a UUID. The node
leaves `probe-*` peers out of `wg_peers_registered`, `wg_peers_connected`,
`wg_peers_pq` and `usage_report`, and `resync_peers` never deletes them.

### `resync_peers` arguments

`peer_ids` is required. A command with missing, `null` or misspelt arguments
fails with `ok: false` and deletes nothing. An empty list deletes every peer
except probe peers, so it needs explicit confirmation:

```json
{"type":"command","data":{"request_id":"r1","action":"resync_peers","args":{"peer_ids":[],"confirm_empty":true}}}
```

The node deletes all stale peers in one batch and applies WireGuard once.
