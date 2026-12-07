# How post-quantum protection works

A recording of a VPN connection can outlive the encryption assumptions that protected it. Erebrus addresses this “harvest now, decrypt later” risk by giving WireGuard an extra random secret. Even if a future attacker could break the classical key exchange in a recorded handshake, they would still need that extra secret to recover the tunnel traffic.

## Follow the key

![During setup the device sends a sealed key through the gateway to the chosen node. During browsing, the device sends traffic through a WireGuard tunnel directly to the node, which forwards it to the website.](.gitbook/assets/erebrus-key-and-traffic.png)

1. **Choose a node.** The node publishes a public encryption key and signs it together with its identity and WireGuard public key. Your compatible app verifies the signature for the node you picked.
2. **Seal a fresh secret.** Your device generates a random 32-byte preshared key (PSK). It encrypts the key to the node using age hybrid encryption, which combines **ML-KEM-768** with **X25519**. The gateway forwards the sealed message and has no decryption key for it. [How age implements hybrid encryption](https://github.com/FiloSottile/age/releases/tag/v1.3.0)
3. **Install it at both ends.** The node opens the message and checks the intended device key, node identity, node key, and expiry. It confirms the change only after WireGuard applies it. Your device already holds the secret, so the node’s reply can confirm installation without returning the key.
4. **Use the tunnel.** WireGuard mixes the secret into its handshake. A successful traffic check through that tunnel lets a compatible app show `pq_psk`. This works with direct WireGuard and when a stealth carrier carries the same tunnel. [WireGuard handshake](https://www.wireguard.com/protocol/) · [Check your connection](connect.md#read-the-quantum-status)

## How to check your post-quantum protection

| Evidence | What it establishes |
| --- | --- |
| The directory advertises a signed PQ recipient for a node | A compatible client can verify where to send a sealed key. This describes a node’s capability. |
| The node returns `wireguard.psk_mode` set to `sealed` | WireGuard on the node has applied that peer’s configuration. The response omits the secret. |
| Your connected app shows `pq_psk` | Your device has sent traffic through the tunnel configured with that sealed key. This describes your session. |

A TLS certificate pin authenticates the gateway’s HTTPS connection to the node API. The pin alone says nothing about the extra key in your VPN tunnel. The node also reports a count of confirmed, enabled, unexpired sealed peers. That count includes configured devices that may currently be offline. [Node and gateway protocol](ws-protocol.md)

## Where protection ends

The post-quantum mechanism protects **key delivery for the tunnel between your device and the node**. WireGuard still uses its classical identity keys. The node signs its encryption key with Ed25519, and you trust the gateway to identify the node you selected.

The node holds the PSK because it is the other end of your tunnel. Someone with control of your device or the node could read secrets there. Beyond the node, HTTPS protects the content you exchange with a website. File encryption for Erebrus Drop is a separate operation. [Who can see what](privacy.md)

## What sets this design apart

You can run the exit yourself, let a gateway arrange access without handing it the tunnel secret, and check whether the protected tunnel actually carried traffic. For example, a team can host its own exit and rely on Erebrus for enrollment. Even a subsequent request to download the VPN configuration leaves out the sealed secret. The node’s public tests cover that case and what happens when installation fails. [Sealed-key tests in the node source](https://github.com/NetSepio/erebrus/blob/98cbdd476cbb93e837fbcb88703b97df256a22e2/internal/node/sealed_test.go)
