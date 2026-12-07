# Node architecture

An Erebrus node is the exit for VPN traffic. The gateway helps a device find a node and authorizes its connection. Once the tunnel is up, the device sends packets to the node, which forwards them to their destination. [Illustrated guide to key delivery and traffic](post-quantum.md#follow-the-key)

## WireGuard and the stealth carriers

Direct traffic uses WireGuard over UDP. The same WireGuard tunnel can also run inside VLESS + REALITY over TCP or Hysteria2 over QUIC. On the node, sing-box forwards the carrier traffic to the local WireGuard listener. The carrier does not provide a general-purpose internet proxy.

The node maintains carrier credentials separately from per-device WireGuard keys. Adding a VPN peer updates the WireGuard interface while existing carrier listeners continue serving traffic. The bundle includes a client configuration and, when enabled, the carrier information a client needs. For a sealed peer, the client supplies its locally held PSK when assembling the tunnel.

## From a request to a working peer

1. The gateway calls a private peer API with a short-lived, node-targeted PASETO signed for the operation and the per-node key.
2. For a sealed request, the node uses its age identity to open the PSK. It checks the device’s WireGuard key, its own WireGuard key and node identity, and the message expiry.
3. SQLite records the desired peer as unconfirmed. The node writes its WireGuard configuration and applies the peer set to the live interface. While an update is pending, credential fetches return `503`.
4. After WireGuard accepts the configuration, the node can return the bundle and count the enabled, unexpired peer in its sealed-peer heartbeat total. The client checks traffic through the tunnel to confirm its own connection.

The node rotates its age recipient weekly, retains the previous identity for a 24-hour grace period, and advertises the new recipient to the gateway. Existing WireGuard sessions keep their installed PSKs. [Protocol fields](ws-protocol.md)

## Where to look in the source

| Area | Package |
| --- | --- |
| Configuration and process startup | `internal/config`, `internal/nodeapp` |
| Signed PQ capability, recipient rotation, and sealed PSK validation | `internal/pq` |
| TLS on the node API and verification of gateway tokens | `internal/apitls`, `internal/gatewayauth` |
| Node API, credential issuance, persistence, WireGuard reconciliation | `internal/api`, `internal/node`, `internal/store`, `internal/wg` |
| Stealth carriers and client profiles | `internal/stealth` |
| Node identity, discovery, optional on-chain registration | `internal/p2p`, `internal/registrar` |
| Gateway communications and metrics | `internal/gatewayclient`, `internal/telemetry` |
| Optional local IPFS storage via a private Kubo sidecar | `internal/drop` |

## Build from source

Use the Go version declared in `go.mod`. The Makefile includes the `with_utls` build tag required by the REALITY server.

```bash
make build
make vet
make test
```

The build produces `erebrus-node` and the compatible `erebrus` binary. Production containers use `docker/erebrus-node.Dockerfile`.
