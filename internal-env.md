# Environment settings

The installer writes its settings to `/opt/erebrus/.env` by default. This file contains the node recovery phrase and registration token. Its owner-only permissions apply before the installer writes the first credential. Keep backups private. Only `MNEMONIC` and `EREBRUS_NODE_REGISTRATION_TOKEN` are required; every other setting has a default or is derived when the node starts.

## Identity and access

| Variable | Purpose |
| --- | --- |
| `MNEMONIC` | Dedicated 12-word node recovery phrase. Reuse it when recovering the same node identity. |
| `EREBRUS_ACCESS` | Optional. `private` limits use to authorized workspace members. `public` makes the node discoverable by eligible users. When unset, the registration token decides. |
| `EREBRUS_NODE_REGISTRATION_TOKEN` | Scoped token used to enroll the node with the gateway. `NODE_REGISTRATION_KEY` is accepted as an alias. |
| `GATEWAY_URL` | Defaults to `https://gateway.erebrus.io`. `off`, or set to an empty value, runs the node without a control plane. |
| `WG_ENDPOINT_HOST` | Public address clients dial. The node asks the gateway for it at startup unless an override is supplied. |
| `NODE_KEY` | Per-node secret the gateway sends in `X-Erebrus-Node-Key`. The gateway issues it at registration and the node stores it. A release peer request also needs a signed PASETO for that operation. |
| `NODE_API_TOKEN` | Legacy name for the per-node secret. |

The node creates and rotates its own post-quantum encryption identity. It advertises the public recipient and signature in `capabilities.pq`. Operators verify them through node status, and users check the protection of a connection in their app. [Verify a node](node.md#verify)

## Optional Drop settings

| Variable | Purpose |
| --- | --- |
| `DROP_ENABLED` | Enable the Kubo storage sidecar integration. |
| `DROP_STORAGE_MAX` | Kubo repository storage threshold. Default is `10GB`. |
| `DROP_SWARM_PORT` | Published TCP and UDP port for IPFS peers. Default is `4001`. |
| `DROP_WEBUI_ENABLED` | Enable the authenticated WebUI proxy on an eligible private node. |

The repository template lists the full set of node settings. [Environment template](https://github.com/NetSepio/erebrus/blob/main/.env.example)
