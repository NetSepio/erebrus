# Changelog

Dates are the day the work landed on `main`.

## Unreleased — peer isolation and mesh relay

Same-tunnel traffic stays closed. Clients on one node do not reach each other unless an operator sets a fresh legacy decision, and only on a private node. A node with no statement isolates, which is what a gateway that has not been upgraded sends. The statement is applied to the running interface when it arrives, and again after a restart while it is still fresh.

Client-to-client traffic uses the `EREBRUS-PEERS` chain. The jump is first in `FORWARD`. With a custom `WG_POST_UP`, the operator's commands run first and the chain is set up after them. A bare same-tunnel `DROP` left by an earlier build is removed before those commands, because it would sit under the jump and keep an open node closed.

Network grants install one allow rule each and drop everything else. Removing a grant cuts its open connections. The node acknowledges a snapshot with `network_id` and `applied_version`, and refuses an older version, a snapshot for another node, and an address outside its tunnel subnet.

Only names under `erebrus.internal` are answered on the node. A member resolves its own names and names it has a grant for. Every other name in that zone gets the same "no such name" answer, including a malformed one, and is not forwarded. Other names, including `www.localbitcoins.com`, resolve as before.

Mesh relay stays off unless `EREBRUS_MESH_RELAY` is exactly `1` and mesh admission is enabled. A client hello cannot turn admission on. Leave `EREBRUS_MESH_RELAY` unset. No new environment variable is required. Deploy the gateway before this node image.

## Unreleased — two-setting nodes and trust-boundary fixes

A node now needs only `MNEMONIC` and `EREBRUS_NODE_REGISTRATION_TOKEN`. It asks the gateway for its public address and location, picks the NAT uplink from the default route, sizes a tunnel subnet that does not overlap the host's routes, and logs each derived value with its source. `/api/v2/status` lists them under `derived`.

### Upgrading an existing node

- Existing `.env` files keep working. Settings you set still win over derived ones.
- Remove `WG_NAT_IFACE=eth0` if the host's uplink is not `eth0`; the node ignores the old installer's `eth0` when the default route uses another interface, and warns about any other value that is not the default-route interface.
- `WG_POST_UP`/`WG_POST_DOWN` copied from the old template are ignored with a warning and replaced by derived rules that insert FORWARD rules ahead of host firewalls. Custom hooks still win; the node warns when they lack a MASQUERADE rule.
- The node refuses to start when `WG_IPv4_SUBNET` or `WG_IPv6_SUBNET` overlaps a host route. An old `10.0.0.1/16` subnet can hit this on cloud hosts; remove the setting to let the node choose.
- libp2p/DHT is off by default (`P2P_ENABLED=true` turns it on). Compose no longer publishes `9002/tcp`; add it in an override file if you enable it. The PeerID is unchanged.
- Hysteria2 Salamander obfuscation is on by default with a generated password. Clients refetch credentials to pick it up; `HYSTERIA2_OBFS_PASSWORD=off` keeps the old behaviour.
- `/metrics` answers loopback only. `/healthz` returns `503` while WireGuard is down.
- Unset `EREBRUS_ACCESS` lets the registration token decide. Drop public uploads need `EREBRUS_ACCESS=public` and the Drop WebUI needs `EREBRUS_ACCESS=private` set explicitly.
- Boolean settings accept true/false, yes/no, on/off and 1/0; any other value stops the node with an error naming the setting.
- Upgrade with `docker compose pull && docker compose up -d`. Images are multi-arch (amd64, arm64) and carry version tags.

### Changed

- Re-running the installer keeps `.env`: it replaces or appends only the settings given on that run and saves the previous file as `.env.bak`.
- Gateway call tokens must carry an expiry no more than five minutes ahead. `GATEWAY_PUBLIC_KEY` pins the signing key, accepts a comma-separated list, and wins over the stored key; `GATEWAY_NEXT_PUBLIC_KEY` adds a rotation key.
- `resync_peers` requires an explicit `peer_ids` list; an empty list removes all peers only with `confirm_empty: true`. Gateway probe peers (`probe-*`) never count as clients. [Protocol v2.1](ws-protocol.md)
- A reused WireGuard key moves its row to the new peer id; expired addresses are reclaimed when the pool is full; deleted rows are overwritten on disk.
- A drained node stays drained after a restart. Registration and the control channel start in the background, retry with backoff, and no longer delay the API or WireGuard.

## 2026-12-07 — post-quantum-ready WireGuard nodes

Clients can now deliver a WireGuard preshared key that only the selected node can open. Compatible clients keep their own copy. The gateway forwards the encrypted request and the node confirms installation without returning the key. [How post-quantum protection works](post-quantum.md)

### Deployment and compatibility

Upgrade the gateway first. It needs to pin the node API certificate, sign each peer request for its route, and use the pinned route for Drop calls. Nodes with a pin accept TLS 1.3 from outside their loopback interface. A current gateway can also provision older nodes without a pin.

Before downgrading to a binary from before sealed PSK support, remove sealed peers while the current node is still running. Older binaries can return their PSKs as legacy credentials.

### Peer provisioning and installer fixes

- Each peer route requires its own signed gateway purpose and the per-node key.
- A stored peer update stays unconfirmed until WireGuard applies it. Credentials return `503` while pending, and the sealed-peer count excludes it. The running node retries failed changes, including deletions.
- The installer writes its credential file with mode `0600` and replaces it atomically. Its summary identifies the file containing the node key.

### Added

- **Sealed WireGuard PSKs.** `PUT /api/v2/peers/{id}` accepts `wg_psk_sealed`,
  an age file sealed to this node's hybrid recipient (ML-KEM-768 + X25519,
  `filippo.io/age` v1.3.2). The node opens it, checks that it names this
  client's WireGuard key, this node's WireGuard key and node id, and that it
  expires within 10 minutes, then installs the PSK. The bundle for such a peer
  never contains the PSK, in `client_conf`, the sing-box profile or
  `GET /peers/{id}/credentials`, and carries `wireguard.psk_mode: "sealed"`.
  `wg_preshared_key` and peers without a PSK behave as before; sending both
  fields is rejected.
- **`capabilities.pq`** in `hello` and `/api/v2/status`: the age recipient,
  its Ed25519 signature by the node's libp2p identity key, and the API
  certificate pin. The identity lives in `node_settings` and never leaves it.
- **`load.wg_peers_pq`** in `heartbeat`: confirmed, enabled, unexpired peers whose PSK arrived sealed.
- **Weekly recipient rotation.** The previous identity keeps opening PSKs sealed
  to it for 24 hours, then is deleted. The node sends a fresh `hello` on the
  open connection when it rotates.

### Changed

- **Node API TLS (closes F3).** `:9080` serves TLS 1.3 with a self-signed
  certificate (`api_tls_cert_pem` / `api_tls_key_pem`, separate from Hysteria2)
  to every non-loopback caller, on the same socket. Loopback callers, the
  container healthcheck and `erebrus status`, keep plain HTTP. From the host, a
  published Docker port arrives from the bridge address, so use
  the in-container status command or verify the certificate pin. The local
  dashboard is `https://<node>:9080/` and a remote Prometheus scraper needs
  `scheme: https`.
- Startup stops before gateway registration when the API certificate cannot
  be loaded or created. New registrations default to HTTPS. The Docker
  installer checks status from inside the running node container.
- The `peers` table gains `psk_sealed`, added by an idempotent check at
  startup because the SQL migrations re-run on every boot.

## 2026-11-27 — zero-trust environment

### TL;DR

- Shield applies the gateway's firewall snapshots and acknowledges them, and
  seeds default blocklists the first time it comes up.
- The VLESS bootstrap carrier can only reach the configured gateway, and the
  credential it retires at rotation keeps working for a grace window so a
  blocked client can still collect its replacement.
- A node can anchor its identity on chain without paying anything: it signs a
  consent proof and the gateway submits and pays for the write. Off by default.
- Carrier rotation recovers from a restart that could not bind, instead of
  leaving the carrier down while reporting success.
- Dependencies are off the known-vulnerability list except where sing-box pins
  them, and CI fails on a new reachable finding instead of printing it.

### Added

- **Opt-in on-chain registration.** `CHAIN_REGISTRATION=on` lets the node
  publish its identity — peer id, DID, IP hash, region and operator wallet — to
  the registry. The node requests a challenge from the gateway, rebuilds every
  identity field from its own configuration and signs only a proof that
  describes this node; it never signs bytes it was handed, because this key
  anchors its identity on chain. The gateway submits the transaction and pays
  the fee, so the operator wallet needs no balance. A two-letter `REGION` is
  required, and `install.sh` asks once during setup.
- **Signed uptime attestations.** While registration is on, the node signs one
  observation per five-minute bucket over the control channel. The gateway keeps
  one per bucket and commits only an epoch root on chain.
- **Registration memory.** The outcome of the last sponsored registration is
  persisted against a fingerprint of the identity it covered, so a node that
  reconnects does not spend the operator's sponsorship budget again. The
  fingerprint changes with the identity, which is also when re-registering is
  the point.
- **Restricted bootstrap carrier.** The carrier publishes a second VLESS
  credential whose route is pinned to the configured gateway, so a client that
  has nothing but that credential can reach the gateway API and nothing else.
- **Shield default blocklists** are seeded on first setup, so a fresh node
  filters sensibly before an operator configures anything.

### Changed

- `CHAIN_REGISTRATION` is now a plain opt-in switch (`off` by default, or
  `on`/`true`/`1`/`yes`) rather than naming a chain; the chain always follows
  `WALLET_CHAIN`. An existing node that upgrades keeps its current behaviour
  until the operator turns it on. **No new environment variables.**
- Carrier rotation takes a grace period and keeps the retired bootstrap
  descriptor valid for it. A client whose only route to the gateway is that
  carrier cannot fetch a replacement once its own stops being accepted, and the
  audit archive holds hashes only, so it cannot serve one. The descriptor is
  kept whole — the credential *and* the REALITY short-id it was published with —
  routed exactly like the live one, to the gateway rather than WireGuard, and
  only one generation ever overlaps. A short-id rotation on its own now retires
  the outgoing descriptor the same way, so a command meant to change an
  identifier does not lock out the clients the carrier exists for.

### Fixed

- **A rotated bootstrap descriptor was unusable.** Rotation kept the retired
  credential but replaced the REALITY short-id it had been published with, and
  the short-id is checked during the handshake — before VLESS authentication is
  reached at all. So the grace window held a credential that could not connect,
  which is the one case it exists for: the client that has no other way to
  collect the new descriptor.
- **The grace window did not expire on the running listener.** A retired
  descriptor was dropped only the next time something rebuilt the carrier, which
  in practice meant the next rotation — days past the deadline it was retired
  with. The deadline now rebuilds the listener itself.
- **A reconnect asked the gateway to sponsor a second registry write.** The
  nonce of a registration in flight was per connection, so reconnecting started
  over: the gateway sponsored another paid write of the same facts and charged
  it to the operator's allowance of six a day, which a handful of reconnects
  could exhaust — leaving the node unable to register at all. The nonce is now
  kept with the identity it covers, across connections and restarts, and a
  reconnecting node asks after that job instead.
- **A failed rotation dropped the descriptor clients were holding.** A rotation
  writes the new short-id before the listener restarts, so a restart that cannot
  bind leaves a credential the network never saw. Retiring that one on the next
  rotation discarded the descriptor still in clients' hands — inside its own
  grace window — so a successful retry locked out exactly the blocked clients
  the window exists for. What gets a window is now the descriptor the listener
  actually served.
- **A restart after a failed rotation dropped the published descriptor.** Which
  descriptor the listener last bound with lived only in memory, so a process
  that came back after a rotation that could not bind read the unpublished
  credential as the served one — and retired it on the next rotation, dropping
  the descriptor clients were holding inside its grace window. It is recorded in
  the node's own store now, and written on every successful start — and only
  there. A rotation used to record its credentials as served once the restart
  returned, and a restart is a no-op for a carrier that is deliberately down:
  the rotate-carriers tool opens a manager over the node's store without a
  listener of its own, so two rotations through it put a descriptor no listener
  had ever published into the grace window and dropped the one clients were
  really holding.
- **A reconnect after a failed gateway lookup spent another sponsorship.** The
  gateway answered `unavailable` both for a sponsorship it has no record of and
  for a lookup it could not complete, and the node discarded its nonce on
  either. A transient database error therefore had the node ask for a second
  paid write of a registration already queued. A lookup that failed now answers
  `deferred`, which the node keeps polling.
- **A failed restart left the carrier down while rotation reported success.**
  Restarts were keyed on the live sing-box instance, which a start that could not
  bind had already cleared, so every later attempt became a no-op. The manager
  tracks whether the carrier should be listening and the next rotation retries
  it.
- **Shield did not apply or acknowledge gateway firewall snapshots.** The node
  now translates a snapshot into AdGuard rules and rewrites, applies it
  atomically and reports the applied version back, so the gateway can tell drift
  from a policy that is in place.

### Security

- **Dependencies moved off the advisory list without touching the VPN stack.**
  `google.golang.org/grpc` 1.81.1 -> 1.85.0, `go-ethereum` 1.17.5 -> 1.17.10,
  `gin` 1.10.0 -> 1.12.0, `prometheus/client_golang` 1.24.1 -> 1.25.0,
  `golang.org/x/crypto` 0.55.0 -> 0.59.0, `modernc.org/sqlite` 1.52.0 -> 1.63.0,
  `go-libp2p` 0.49.0 -> 0.51.0, `go-multihash` 0.2.3 -> 0.3.0 and
  `klauspost/compress` 1.20.1 -> 1.20.5, the last of which clears a reachable
  panic on the `/metrics` zstd path. `sing-box`, `sing`, `sing-tun`,
  `sing-quic`, `metacubex/utls`, `sagernet/quic-go` and `miekg/dns` are all
  untouched: libp2p 0.52 would have pulled `miekg/dns` past the version
  sing-box pins, so libp2p stops at 0.51. `andybalholm/brotli` also stays where
  sing-box pins it, even though it carries a reachable advisory, because it sits
  under `metacubex/utls` on the REALITY handshake path and the fixed v1.2 line
  adds a new module there; it moves when sing-box moves.
- **CI fails on a new reachable vulnerability instead of reporting it.**
  `govulncheck` ran with `continue-on-error`, so a finding was printed and then
  ignored. The step now reads the JSON output, compares the findings that have a
  call path from our code against an allowlist that records why each known one
  is still open, and fails the build on anything outside it. Three are
  allowlisted today: the kad-dht record-censorship advisory, which has no fixed
  version at any release; the brotli advisory above; and the gorilla/websocket
  mask key, whose only fix is an unreleased commit past v1.5.3 and whose masks
  never leave TLS.
- **The Go toolchain moves to 1.26.11 everywhere that builds a binary.**
  `net/http`'s `MaxBytesReader` sets `Connection: close` without
  synchronization, so an HTTP/1 server that uses it can crash on a race with a
  handler setting its own header (GO-2026-6859), reachable here from
  `gatewayclient.Run`, `firewall.ConfigureAdmin` and `drop.Read`. This was not
  a CI pin but three separate routes to shipping against the unpatched standard
  library: `release.yml` builds the published `erebrus-linux-{amd64,arm64}`
  binaries with whatever toolchain `go.mod` names, which was 1.26.0, and the
  two Dockerfiles behind the GHCR node and sentinel images both pinned
  `golang:1.26.8-alpine3.23`. `go.mod`, those two and the root alias Dockerfile
  now all resolve to 1.26.11. Found by the gate above, which can only see it on
  the toolchain CI installs and never on a developer's newer one.
