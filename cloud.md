# Prepare a cloud host

Reserve a static public IP and attach it to the Linux host that will run your exit node. Check that the provider allows VPN exits and that its bandwidth allowance suits the number of people you plan to serve. The installer recognizes x86-64 and ARM64 Linux. Use a node image built for your host architecture.

## Inbound ports

Apply these rules at both the cloud security group and the host firewall. If there is a router in front of the host, forward the same ports to it.

| Default port | Allow from | Purpose |
| --- | --- | --- |
| `51820/udp` | VPN clients | Direct WireGuard tunnel |
| `443/tcp` and `443/udp` | VPN clients using stealth | VLESS + REALITY over TCP and Hysteria2 over UDP |
| `9080/tcp` | Erebrus gateway and authorized monitoring hosts | Node API, status, and metrics over TLS 1.3 |
| `9002/tcp` | Network peers, only with `P2P_ENABLED=true` | Optional libp2p discovery listener, off by default |
| `4001/tcp` and `4001/udp` | IPFS peers, on Drop nodes only | Kubo swarm |

Keep Kubo’s admin port `5001` and its raw gateway port `8080` on the private Compose network. For the node API, allow TLS to reach the node so the gateway can verify its pinned certificate.

## Before inviting users

1. Install the node and check its readiness. The installer probes selected TCP ports from outside. A firewall rule restricted to the gateway can make an external API probe warn. Check reachability from the gateway itself. [Installation and verification](node.md)
2. Connect a test device from a different network. Open a website over direct WireGuard and, if you offer stealth, test that route too. A local health check cannot establish that inbound UDP works from the internet.
3. If users will rely on post-quantum protection, confirm the node advertises a signed recipient and the connected test device reports `pq_psk`. [How to check your post-quantum protection](post-quantum.md#how-to-check-your-post-quantum-protection)
