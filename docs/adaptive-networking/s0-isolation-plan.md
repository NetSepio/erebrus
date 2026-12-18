# S0 isolation plan

> This is the plan written before the code. What the node does now is in
> [s0-isolation.md](s0-isolation.md); where the two differ, that file is right.

No code in this change. Implementation waits for the gateway access-mode contract and for section 16 approval. Do not patch `NATRules`, wg-quick hooks, or tests that change product behavior before that.

The behavior below is what the current tree does. Placement is where a future default-deny rule has to sit relative to that path.

## Where the deny sits

Today `netcidr.NATRules` plus `DeriveHooks` install, per family, at the head of filter `FORWARD`:

1. `-o <wg> -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`
2. `-i <wg> -s <tunnel subnet> -j ACCEPT`

IPv4 is `iptables`. IPv6 is the same two rules via `ip6tables` when `WG_IPv6_SUBNET` is configured. `netenv.Apply` leaves IPv6 unset when the operator sets `off` or, in auto mode, when the host has no IPv6 default route. A host that has the route gets `fd00:64:64::1/64` unless the operator set a subnet.

A packet that enters the tunnel interface and leaves it again does not match rule 1 while the flow is new. It matches rule 2, because that rule checks only ingress interface and source subnet. A flow that is already established also matches rule 1, because rule 1 checks only egress interface and conntrack state.

The deny has to be inserted in the same `PostUp` list, after those FORWARD accepts, so `-I` puts it above both. One rule per family: ingress and egress both the tunnel interface, target drop (or reject). It must stay ahead of the established rule. A deny placed only between the two current rules would miss an established same-tunnel flow.

Do not put the deny on the nat rule. Masquerade is already `-s <subnet> -o <uplink>` and does not match traffic that stays on the tunnel interface.

`wg.Manager.apply` / `SyncPeers` updates AllowedIPs with wgctrl and does not reload iptables. The deny is installed only when wg-quick runs `PostUp` (first bring-up, and any later `BringUp`, which is `wg-quick down` then `up`).

## What stays up

Authorized internet egress uses a different interface pair. The packet enters the tunnel and leaves on the uplink, so a tunnel-to-tunnel deny does not match it. Rule 2 still accepts it. The reply enters the uplink and leaves on the tunnel, still established, so rule 1 still accepts it. The masquerade rule is unchanged.

Node DNS and other services addressed to the node are local delivery, not a forward out the tunnel interface. Standard nodes put `WG_DNS=1.1.1.1` in the client config; that lookup follows the egress path above. Shield and Sentinel listen on the tunnel gateway address, UDP/53 (`dns.Forwarder`), and set `WG_DNS` to that address. Private DNS, when `PRIVATE_DNS_ENABLED` is set, listens on the same kind of address. The API listens on `API_BIND_ADDR`/`SERVER` and `HTTP_PORT` (default `0.0.0.0:9080`). None of these need a forward from one member address to another. The future rule must not be an INPUT drop and must not drop packets whose destination is the node's own tunnel address.

`services.ACLChecker` is not on this path. Do not treat it as the isolation control. Which node-local services are intentional is part of the gateway contract; until that contract exists, the packet rule only separates member-to-member forwarding from egress and from delivery to the node.

## Public and unknown mode, including old clients

`EREBRUS_ACCESS` is sent on hello and registration only. Unset becomes an empty `access_mode`, which JSON omits from hello. No firewall function reads it. Old clients have no new field to send, and the node does not need one: the deny is installed by the node for every mode, including `public` and empty.

`public` must not add an allow between member addresses. Empty or unknown must not either. A later contract may define a mode that permits a specific path. That allow, if it is ever added, has to name that path and stay behind the default deny. It is out of scope until the contract and section 16 say so.

## Startup, reload, and a failed install

`nodeapp.Run` calls `netenv.Apply` before `wg.Manager.Init`. `Init` writes the conf and calls `BringUp`. `BringUp` returns the wg-quick error. On that error `up` stays false, VPN state is `down`, and `Run` retries with backoff. Peer credentials stay unconfirmed until a bring-up has succeeded (`SetPeersSynced`).

Current `PostUp` inserts are not followed by `|| true`. A failing `-I` fails the script and therefore `wg-quick up`. The future deny uses the same pattern. If the deny cannot be installed, `BringUp` must fail and `up` must stay false so member traffic is not forwarded. `PostDown` must delete the deny with the existing rules and ignore a rule that is already gone. Because the accepts are inserted before the deny in the script, a failed deny must not leave those accepts in place on a live interface: failed `wg-quick up` must tear the interface back down (wg-quick's own failure path, or an explicit `wg-quick down` before retry) before the next attempt.

Reload of the rule is an interface bounce, not a peer upsert. A disappeared device already sets `up` false and `Run` calls `Init` again.

Custom `WG_POST_UP` still replaces the derived script, and the egress checker does not look for rules in that case. A derived deny would not be present. The contract has to say whether a custom hook must be rejected, or checked for the same deny, before isolation can be claimed for that node. Until then, custom hooks are an unverified path, not an isolation guarantee.

## Tests, later, in disposable fixtures only

No host firewall change on a developer machine, and no production node, gateway, or user device.

- Extend the existing string fixtures in `internal/netcidr` (same style as `TestDeriveHooksInsertsAndDeletesSymmetrically`): for IPv4 and IPv6, the deny is in `PostUp`, its `-I` lands above both current FORWARD accepts, `PostDown` deletes it symmetrically, and the masquerade line is unchanged. Pure unit test. No `iptables` binary.
- A later lab fixture uses its own network namespace or a disposable container, with its own `iptables`/`ip6tables` and a throwaway wireguard interface. Two member addresses in the tunnel subnet must not forward to each other on IPv4 or IPv6. A destination via the fixture's uplink must still masquerade and return. UDP/53 to the fixture's tunnel gateway address must still be delivered. A forced failure of the deny insert must leave the interface down and must not leave the subnet `ACCEPT` active without the deny.
- Assert that `public`, empty, and a client config with no access-mode field all produce the same deny. Do not add a test that opens member-to-member forwarding.

Those tests are not written in this commit.

## Approval

Blocked on the gateway access-mode contract and on section 16. No S0 code until both are approved.
