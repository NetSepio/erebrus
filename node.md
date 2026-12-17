# Install and verify your node

Run a node when you want to choose the machine where your team’s VPN traffic exits, or offer an exit to other network users. A **private** node is visible to authorized workspace members. A **public** node appears in the directory for eligible network users. Both use the same WireGuard and post-quantum key delivery software.

## Before you install

- Prepare a Linux host with a static, internet-routable IP, WireGuard kernel support, administrative access, and enough bandwidth for your users. Check the host and cloud firewall rules in [Prepare a cloud host](cloud.md).
- Get a scoped node registration token from your workspace owner or administrator. It starts with `ere_reg_`. The gateway endpoint for administrators is `POST /api/v2/orgs/{org_id}/node-registration-tokens`.
- For an existing node, have its **12-word node recovery phrase** ready. For a new node the installer generates one; back it up from `/opt/erebrus/.env`. To create one yourself, run the following in a private terminal and store the result in your password manager.

```bash
docker run --rm ghcr.io/netsepio/erebrus:latest genmnemonic
```

## Install

Download the installer from the node repository. Run it in a private terminal where you can enter the registration token.

```bash
curl -fsSLo erebrus-install.sh https://raw.githubusercontent.com/NetSepio/erebrus/main/install.sh
bash erebrus-install.sh --interactive --profile standard --no-drop
```

The registration token decides whether the node is private or public; `--access private|public` overrides it. The installer checks network reachability, writes `MNEMONIC`, `EREBRUS_NODE_REGISTRATION_TOKEN` and `EREBRUS_IMAGE` to `.env`, and starts the services using Docker Compose. The node works out everything else when it starts: its public address and region from the gateway, a name, the uplink interface for NAT and a tunnel subnet that does not overlap the host's routes. It logs each derived value with its source, and `erebrus status --json` lists them under `derived`. On a host behind NAT, forward the ports as well. Set `WG_ENDPOINT_HOST` if the advertised public address needs an override.

| Profile | What it runs |
| --- | --- |
| `standard` | VPN node with direct and stealth transports |
| `shield` | VPN node with AdGuard Home for DNS filtering |
| `sentinel` | VPN node with the Erebrus Sentinel DNS firewall service |

Add `--drop` in place of `--no-drop` if this host will also store files. For unattended installation, supply `EREBRUS_NODE_REGISTRATION_TOKEN` (and `MNEMONIC` to keep an existing identity) through your secret manager, choose the profile, and use `--yes`. [Drop storage operations](drop.md)

## Verify

From the install directory, run the status command inside the node container. It uses the configured HTTP port and works across profiles. Use `sudo` for Docker commands if your account requires it.

```bash
cd /opt/erebrus
sudo docker compose ps
sudo docker compose exec -T erebrus-node /app/erebrus status
```

Look for a ready WireGuard interface and a registered, connected gateway control channel. To inspect the advertised post-quantum capability, use the JSON form with `jq` installed on the host.

```bash
sudo docker compose exec -T erebrus-node /app/erebrus status --json |
  jq '{ready: .readiness.ok, node: .peer_id, pq: .capabilities.pq}'
```

A node capable of accepting sealed keys advertises a `psk_recipient` beginning with `age1pq1` and a `psk_recipient_sig`. The gateway and a compatible client verify the signature. The separate `api_tls_spki_sha256` field pins the node API certificate. To verify the entire path, connect a device and check its Quantum status. [Confirm a protected session](connect.md#read-the-quantum-status)

## Manage an existing node

- **Configuration and backup.** The installer stores settings in `/opt/erebrus/.env` by default, as a mode-`0600` file. Running it again keeps that file: it only replaces or adds the settings given on that run and saves the previous file as `.env.bak`. Back up the recovery phrase, configuration, and persistent node data securely. The database contains installed peer keys, the node key issued at registration and the node’s private keys.
- **Upgrades.** Run `sudo docker compose pull && sudo docker compose up -d` from the installation directory. To control upgrades, set `EREBRUS_IMAGE` to a version tag such as `ghcr.io/netsepio/erebrus:2.1.0`.
- **Name and location.** Set `NODE_NAME` to a recognizable label, `REGION` to the country or broad location, and `ZONE` to an optional subdivision such as `east`. Without them the node derives a name and region from its public address. After editing the configuration, run `sudo docker compose up -d` from the installation directory so Compose applies it.
- **Logs.** Run `sudo docker compose logs --tail=100 erebrus-node` in the installation directory. For Drop deployments, include both Compose files when managing the full stack. [Drop Compose commands](drop.md#install-and-configure)
- **Gateway upgrades.** Use a gateway that pins the node’s HTTPS certificate and signs each peer request for its specific purpose. Before downgrading a node to software predating sealed PSKs, remove its sealed peers using the PQ-aware version. Older software can expose a stored PSK through a credential response. [Release notes](CHANGELOG.md)

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| WireGuard readiness fails | Check WireGuard kernel support on the host and the container’s `NET_ADMIN` capability. The supplied Compose profiles request it. The node keeps retrying, and `/healthz` returns `503` while the interface is down. |
| The `egress` readiness check fails | Tunnel traffic cannot leave the host. Check `ip_forward`, the NAT rule on the uplink interface named in the logs, and outbound firewall rules. A custom `WG_POST_UP` replaces the derived NAT rules. |
| The node stops with a subnet overlap error | The tunnel subnet overlaps a route on the host. Remove `WG_IPv4_SUBNET` (or `WG_IPv6_SUBNET`) from `.env` to let the node pick one, or choose another range. |
| The gateway can list the node but provisioning returns `401` | Verify the per-node key, gateway signing public key, node identity, and token purpose. Release peer routes require both the node key and the signed token. [Peer API contract](docs/node-api.openapi.yaml) |
| A peer update fails with `500` and fetching credentials returns `503` | The node may have saved the request while WireGuard could not apply it. Check the interface and node logs. The running node retries failed updates on a one-minute interval and withholds credentials until they are applied. |
| The node advertises only a TLS pin | Check the node logs and the WireGuard server public key. A signed PQ recipient is required for sealed-key provisioning. |
| The app connects on one network but times out on another | Check inbound rules for the transport being used. Test direct and stealth connections from outside the host. [Port list](cloud.md#inbound-ports) |
| Drop is unavailable while VPN is ready | Check the Kubo sidecar and its persistent volume. [Drop troubleshooting](drop.md#troubleshooting) |
