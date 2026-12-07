# Erebrus Drop operations

Enable Drop if you want your node to store files for Erebrus users. A separate service called Kubo stores and pins the data on disk. The gateway handles file requests. You can add Drop to a Standard, Shield, or Sentinel deployment.

A sealed VPN key protects the connection to a VPN node. Encryption of a stored file depends on how the Drop client prepared that file. The storage service keeps the bytes it receives. An unavailable storage service affects Drop independently of VPN readiness.

## Install and configure

The interactive installer asks:

```text
Enable Erebrus Drop (Kubo/IPFS storage)? [y/N]
```

Uploads, reads, pin checks, and unpins remain available only through the
authenticated Erebrus gateway-to-node API.

For unattended installs, supply the recovery phrase, access mode and registration token as described in the [node installation guide](node.md). Use the installer for your chosen profile.

```bash
bash erebrus-install.sh --profile standard --drop --yes
bash erebrus-install.sh --profile shield --drop --yes
bash erebrus-install.sh --profile sentinel --drop --yes
```

The only operator-facing settings are:

```dotenv
DROP_ENABLED=false
DROP_STORAGE_MAX=10GB
DROP_SWARM_PORT=4001
DROP_WEBUI_ENABLED=false
```

`DROP_WEBUI_ENABLED=true` is valid only for private nodes. Kubo uses fixed
defaults: service `kubo`, private RPC `http://kubo:5001`, CID gateway
`8080/tcp` inside the private Compose network, repo path `/var/lib/erebrus-kubo`
in the node, and image `ipfs/kubo:v0.42.0`. The raw Kubo `8080` and `5001`
ports are never host-published.

Before creating the Kubo container, the installer opens and externally probes
`DROP_SWARM_PORT/tcp`. A confirmed TCP failure aborts the install unless the
operator explicitly uses `--skip-checks`. UDP cannot be reliably probed, so the
installer requires the operator to verify `DROP_SWARM_PORT/udp` in the host and
cloud firewalls.

For repository development with Drop:

```bash
DROP_ENABLED=true docker compose --profile drop up -d
```

Installer-managed deployments use the optional override:

```bash
docker compose --env-file .env -f docker-compose.yml -f drop.yml up -d
```

## Network and identity safety

- Publish `DROP_SWARM_PORT` as both TCP and UDP.
- Never publish the raw Kubo gateway `8080/tcp` or Kubo admin RPC `5001/tcp`.
- The node is the only caller of Kubo admin RPC.
- Kubo gateway `NoFetch` is enabled so the internal gateway serves locally
  available blocks instead of acting as an unrestricted recursive gateway.
- Kubo gateway DNSLink and `/routing/v1` exposure are disabled. Direct internet
  access to the Kubo gateway is not supported; reads use the authenticated
  Erebrus API.
- Kubo receives a deterministic libp2p identity derived from hardened child
  `m/1'` and domain `erebrus/drop/kubo/v1`.
- The Kubo PeerID is intentionally different from the Erebrus node PeerID.
- The serialized Kubo private key is handed through the shared volume only for
  first-run initialization. It is not written to `.env` or logs and the
  temporary handoff is removed after Kubo installs it.
- Existing Kubo identities are preserved. A mismatch creates
  `.erebrus-identity-conflict`, leaves the existing config unchanged, and keeps
  Drop operations unavailable.
- Kubo anonymous telemetry is disabled in the supplied Compose definitions.

## Persistence, disable, and removal

The Compose volume `kubo_data` contains the Kubo repository, identity, and pins.
Normal upgrades reuse it.

To disable Drop safely, rerun the installer with the same deployment profile:

```bash
bash erebrus-install.sh --profile standard --no-drop --yes
```

This writes `DROP_ENABLED=false` and stops Kubo without removing its container
data. Do not use `docker compose down -v`; that can delete both Erebrus and Kubo
volumes.

Permanent Kubo removal is a separate destructive operation:

1. Disable Drop and back up the repository or a verified copy of every file you need. A CID identifies content and cannot recover the only copy after its blocks are deleted.
2. Find the exact volume:
   ```bash
   docker volume ls --filter label=com.docker.compose.volume=kubo_data
   ```
3. Confirm no Kubo container uses it, then explicitly remove only that volume:
   ```bash
   read -r -p "Exact Kubo volume name to delete: " kubo_volume
   docker volume rm "${kubo_volume:?a Kubo volume name is required}"
   ```

Never delete only `/data/ipfs/config` to resolve an identity conflict. Either
restore the mnemonic associated with the existing volume or deliberately
remove the entire Kubo volume after accepting loss of its identity and pins.

Kubo runs with automatic garbage collection enabled. Every 30 minutes it checks
the repository and reclaims unpinned blocks after usage reaches 80% of
`DROP_STORAGE_MAX`. The limit is a soft Kubo datastore threshold, so operators
must retain disk headroom for repository metadata and container logs. The
supplied sidecar also rotates logs, raises the file-descriptor limit, bounds
process count, and allows two minutes for clean shutdown.

## Status and readiness

Public `GET /api/v2/status` includes:

```json
{
  "capabilities": {
    "drop": {
      "enabled": true,
      "accepts_public_uploads": true,
      "webui_available": false
    },
    "services": {
      "vpn": "active",
      "drop": "active"
    }
  },
  "readiness": {
    "checks": [
      {
        "id": "drop",
        "ok": true,
        "optional": true,
        "detail": "active"
      }
    ]
  }
}
```

Drop states are:

| State | Meaning |
|-------|---------|
| `disabled` | Operator disabled Drop |
| `starting` | Identity is prepared and Kubo health is pending |
| `active` | Kubo RPC and repository stats are healthy |
| `degraded` | Identity initialization or repository statistics failed |
| `full` | Repository usage reached the configured storage maximum |
| `unreachable` | Kubo RPC cannot be reached |

The Drop readiness check is always optional. `degraded`, `full`, or
`unreachable` can change Drop behavior but cannot make VPN readiness false.
New uploads are accepted only while Drop is `active`; reads, pin inspection,
and cleanup remain available in `degraded` or `full` state when Kubo is still
reachable.

Gateway-private `GET /api/v2/drop/status` returns Kubo version, repository size,
storage maximum, object count, and the same state.

## Node-private API

All Drop routes require both:

1. `X-Erebrus-Node-Key` with the node key.
2. A gateway-issued PASETO bearer token targeted to this node and carrying the
   exact purpose listed below.

Drop requires both credentials even in debug mode. Each token grants the operation in the table below. [Full node API contract](docs/node-api.openapi.yaml)

| Method and path | Purpose | Behavior |
|-----------------|---------|----------|
| `GET /api/v2/drop/status` | `drop_status` | Current Drop health and capacity |
| `PUT /api/v2/drop/uploads/{upload_id}` | `drop_upload` | Stream, verify, add, and recursively pin |
| `GET /api/v2/drop/objects/{cid}` | `drop_read` | Stream one object |
| `GET /api/v2/drop/pins/{cid}` | `drop_pin_check` | Check recursive pin state |
| `DELETE /api/v2/drop/pins/{cid}` | `drop_unpin` | Remove a recursive pin idempotently |
| `/api/v2/drop/webui[/…]` | `drop_webui` | Private reverse proxy to Kubo WebUI |

Uploads use `Content-Type: application/octet-stream` and require
`X-Erebrus-Declared-Size`. `X-Erebrus-SHA256` is an optional lowercase or
uppercase hexadecimal SHA-256 digest. Upload and download bodies are streamed,
not buffered, and the v1 single-object maximum is 1,000,000,000 bytes. CIDs are
validated before Kubo calls.

The WebUI proxy removes bearer, node-key, origin, and referrer headers before
forwarding. API errors are generic and do not return raw Kubo internals.

## Metrics

The public Prometheus endpoint `/metrics` adds:

| Metric | Labels | Meaning |
|--------|--------|---------|
| `drop_uploads_total` | `result`, `scope` | Upload attempts by outcome |
| `drop_upload_bytes_total` | `scope` | Bytes successfully uploaded |
| `drop_download_bytes_total` | `scope` | Bytes successfully streamed to callers |
| `drop_node_operations_total` | `operation`, `result` | Upload, read, pin-check, and unpin outcomes |

These metrics contain counts and byte totals only. They do not expose CIDs,
upload IDs, authorization values, private keys, or organization data.

## Troubleshooting

```bash
docker compose --env-file .env -f docker-compose.yml -f drop.yml ps
docker compose --env-file .env -f docker-compose.yml -f drop.yml logs -f kubo
docker compose exec -T erebrus-node /app/erebrus status --json | \
  jq '.capabilities.drop, .capabilities.services.drop, (.readiness.checks[] | select(.id == "drop"))'
```

- `starting`: Kubo may be waiting for the identity handoff or completing repo
  initialization.
- `unreachable`: inspect Kubo health and the shared Compose network.
- `full`: unpin data through the authorized API and allow automatic GC to
  reclaim it, or increase `DROP_STORAGE_MAX` and recreate Kubo.
- `degraded` with an identity conflict: verify the mnemonic and volume pairing;
  the node will not overwrite the existing Kubo identity.
- `webui_available` false on public nodes: Drop WebUI is only allowed for
  private access nodes.
