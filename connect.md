# Connect and check your protection

## Connect for the first time

1. Install **Erebrus VPN** using the Android or iPhone link on the [official download page](https://erebrus.io/vpn).
2. Sign in. Pick a public node you have access to, or choose your organization’s private node. The node’s region is where your traffic will exit to the internet.
3. Leave the connection mode on **Auto** and tap **Connect**. Approve your device’s VPN permission if prompted.
4. Wait for the app to show a connection, then open a website. For a check of post-quantum protection, use the **Quantum** reading below.

## Read the Quantum status

On an app build that supports these diagnostics, open **Diagnostics** on the connection screen and find **Quantum**. Read it while connected. Support depends on the app build, device platform, gateway, and node. Use the reading for the session you intend to rely on.

| What you see | What it means for you |
| --- | --- |
| `pq_psk` | Your device installed a key sealed to this node and confirmed that traffic passed through the resulting WireGuard tunnel. |
| `classical` | The app has no confirmed sealed-key tunnel. If the VPN is connected, traffic can still use ordinary WireGuard encryption. |
| `blocked` | The requested connection could not meet its protection requirements. Choose a compatible node or ask your workspace administrator for one. |
| No Quantum reading | This build does not give you confirmation. If you need post-quantum protection, use a build and node your workspace supports and check again. |

A workspace can **prefer** sealed keys and allow a classical connection when sealing is unavailable. A workspace that **requires** sealed keys refuses a new classical connection. If diagnostics report `PQ_UNAVAILABLE`, check that your app build supports sealing and choose a compatible node from the directory. A manually imported WireGuard profile does not establish Erebrus sealed-key delivery.

## Choose a connection mode

| Mode | When to use it |
| --- | --- |
| **Auto** | Start here. The app can try another route when the direct connection fails. |
| **WireGuard** | Use the direct UDP route when your network allows it. |
| **Stealth** | Try this on a network that blocks or slows direct VPN traffic. A carrier transports WireGuard to the node. |

The mode tells you how packets travel. The Quantum reading tells you how the tunnel’s extra key was delivered. For example, both a direct connection and a stealth connection can show `pq_psk`. [Follow the key from your device to your node](post-quantum.md)

## If you still cannot connect

- **No private nodes appear.** Check that you signed in to the right workspace. Ask its administrator whether your account has access and the node is online.
- **It works on mobile data but fails on Wi-Fi.** If the Wi-Fi has a sign-in page, complete it first. Then reconnect with Auto or Stealth.
- **You need help with a blocked session.** Share the app version, device platform, connection mode, and diagnostic reason with your administrator. Keep VPN profiles, QR codes, recovery phrases, and keys private.
