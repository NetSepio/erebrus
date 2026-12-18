# Member-to-member traffic on a node

What the node does today. The wire format is in `ws-protocol.md`.

## The chain

wg-quick `PostUp` creates the filter chain `EREBRUS-PEERS` holding one rule,
`DROP`, and puts a jump to it at position 1 of `FORWARD` for packets that
enter and leave the tunnel interface. IPv6 gets the same chain through
`ip6tables` when the node has an IPv6 tunnel subnet. Traffic from a client
to the internet, and traffic to the node's own address (DNS, the API), never
enters the chain.

The jump is deleted and inserted again on every bring-up, after every other
command in `PostUp`. With a custom `WG_POST_UP` the chain commands are added
after the operator's commands, so a rule the operator inserts into `FORWARD`
cannot sit above the jump. `PostDown` removes the jump and the chain.

So an interface always comes up with its clients isolated from each other,
and a `PostUp` that cannot build the chain fails the bring-up.

## What opens it

`internal/peerpolicy` owns the contents of the chain and replaces them in one
`iptables-restore --noflush` commit. It writes after every bring-up, when the
gateway's statement or a network snapshot changes, and once a minute.

| State | Chain |
|---|---|
| No statement, an expired one, `deny`, or a node that is not private | grants, then `DROP` |
| Fresh `legacy` statement for a private node | `RETURN` (clients reach each other as before) |

A grant is two rules: an `ACCEPT` from source to destination, and an `ACCEPT`
for the replies conntrack has matched to it. There is no general
"established" rule in the chain, so removing a grant cuts its connections.

The egress check (`services.vpn`) reports a missing jump on nodes that use
the derived hooks.

## What is stored

`node_settings.peer_forwarding_decision` is the gateway's last statement.
`node_settings.network_grant_applied` is the node's networks, including the
version of each closed one. Both are read at start. A statement that is no
longer fresh, and anything unreadable, leaves clients isolated until the
gateway answers.

## Not covered

- The chain has not been exercised against a real kernel in CI; the tests
  check the commands and the rule text.
- With a custom `WG_POST_UP` the egress check does not verify any rule.
- Private names need one of the node's tunnel DNS servers (Shield, Sentinel
  or `PRIVATE_DNS_ENABLED`). A node that hands out a public resolver does not
  answer `erebrus.internal`.
- A node upgraded before its gateway isolates the clients of a private node,
  because the old gateway sends no statement. Upgrade the gateway first.
