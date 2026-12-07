# Erebrus VPN

Erebrus is an **open-source, post-quantum-ready decentralized VPN**. You choose the computer where your VPN tunnel ends. It can be a community node in a region you choose, or a private node your organization runs. When you browse through it, websites see the node’s IP address.

Someone can record encrypted traffic today and keep it for years. On a compatible connection, your device creates an extra secret for WireGuard and encrypts it so only your chosen node can open it. The Erebrus gateway delivers the encrypted key. It can set up your connection without learning that secret. This helps protect recorded tunnel traffic against future advances in quantum computing.

## Make your first connection

Install Erebrus VPN, sign in, select a node, and connect in **Auto** mode. The official download page links to Google Play and the iPhone beta. You can use a community node without running a server. [Get the app](https://erebrus.io/vpn) · [Connect and check your protection](connect.md)

## What you can choose and verify

- **Who runs your exit.** You can use a community node for everyday browsing, including on public Wi-Fi. Each device has its own WireGuard keys. Hosting a node yourself is an option if you want to control the exit or limit access to your team. [Can I trust a public node?](privacy.md#can-i-trust-a-public-node)
- **How you reach it.** Use direct WireGuard on an open network. On a network that restricts VPN traffic, a stealth carrier can carry the same WireGuard tunnel. A connection provisioned with a sealed key keeps that protection over either route. [Connection modes](connect.md#choose-a-connection-mode)
- **Whether this session uses a post-quantum key.** Node support is only the first step. On a compatible app build, look for `pq_psk` in connection diagnostics after the tunnel has carried traffic. A session marked `classical` has no confirmed post-quantum protection. [How sealed keys work](post-quantum.md)

## Run a node

For operators, this repository contains the node software. A Linux server with a static public IP can host a private workspace node or join the network as a public exit. The same node can optionally provide DNS filtering or store files for Erebrus Drop. [Install your node](node.md) · [Prepare a cloud host](cloud.md) · [Build from source](architecture.md#build-from-source)
