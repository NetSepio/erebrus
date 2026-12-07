# Who can see what

Suppose you open your bank’s HTTPS website on hotel Wi-Fi with Erebrus connected. Your device first asks a DNS resolver for the bank’s IP address. That lookup and the connection to the bank travel inside the encrypted tunnel to your chosen node. The hotel and your internet provider need the node’s public IP address to deliver those packets. The bank’s name and IP address are hidden from them inside the tunnel. The bank sees the node’s exit IP and still knows who you are when you sign in.

| Party | What it can see for traffic routed through the VPN |
| --- | --- |
| The local network and internet provider | The public IP address of the VPN endpoint, when packets pass, and how much data moves. Website DNS lookups and destination IPs carried inside the tunnel are encrypted. |
| The Erebrus gateway | Account and node selection, provisioning information, and usage metadata such as per-peer byte counts and handshake times. During sealed provisioning it relays the encrypted key. Ordinary browsing traffic travels from your device to the node. |
| The exit node operator | Your connecting IP address and the destination addresses it forwards traffic to. HTTPS keeps website content encrypted through the exit. Plain HTTP content can be read at the exit. |
| The DNS resolver | The domain names your device asks it to look up, such as the bank’s name. The app sends ordinary browsing lookups through the tunnel to the configured resolver. |
| The website | The node’s exit IP and the data you send to the site. Logins, cookies, and browser identifiers can still identify you. |

Before the tunnel is up, the app may need to look up the VPN endpoint’s own hostname. That setup lookup can use the underlying network.

## Can I trust a public node?

Yes, you can use a community node without running a server. **Public** means eligible users can choose that node from the directory. Each device establishes its own encrypted WireGuard connection. Another user sharing your exit IP does not receive your tunnel keys.

The person you are trusting is the **operator of the exit**. In the banking example above, the operator can see your connecting IP, the bank’s destination IP, and when data moves. With a valid HTTPS connection to the bank, your password and account details stay encrypted all the way to the bank. Choose a public operator whose identity and data practices you trust. Running your own node is useful if you want direct control over the host, DNS, or logging.

You can get the same sealed-key protection on a compatible public or private node. In a supported app, `pq_psk` confirms protection for the device-to-node tunnel. The operator’s handling of traffic metadata is a separate trust decision. [Check your connection](connect.md#read-the-quantum-status)

The node stores peer configuration, including the WireGuard keys it needs to operate, and reports usage to the gateway. Its public status and stats endpoints expose node information and aggregate activity. Operators can add their own monitoring or enable DNS query logging. [Node data inventory](security-audit.md) · [Erebrus privacy policy](https://erebrus.io/privacy)
