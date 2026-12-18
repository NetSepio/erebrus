# S0 node baseline

Recorded from the node repo only. No runtime change. Implementation is not started.

## Tree

- Remote `origin` (`https://github.com/NetSepio/erebrus`), `origin/main` after `git fetch`: `7946a5c659bbcbfaedeb1519a33e68c2ac6a7961`.
- That SHA matches the checkout that was already on `main`. No commits sit between them. `main` was clean and was left on `main`.
- This note is on `feat/adaptive-networking`, created from that `origin/main`. No `feat/adaptive-networking` branch existed before that.
- Inspected tree was clean. These two documents are the only additions.

There is no `AGENTS.md`. CI is `.github/workflows/ci.yml` (format, `go vet`/`build`/`test` with `-tags with_utls`, a narrow race test, govulncheck) and `.github/workflows/docker.yml` (images only after CI, `linux/amd64` and `linux/arm64`).

## Forwarding path

`netcidr.NATRules` (`internal/netcidr/cidr.go`) builds one triple per configured family:

1. filter `FORWARD`: `-i <wg> -s <tunnel subnet> -j ACCEPT`
2. filter `FORWARD`: `-o <wg> -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`
3. nat `POSTROUTING`: `-s <tunnel subnet> -o <uplink> -j MASQUERADE`

`DeriveHooks` turns that list into a wg-quick `PostUp`/`PostDown`. Each `PostUp` command is `iptables|ip6tables -C ... || ... -I ...` (insert at the head, skip if present). `PostDown` deletes the same rules in reverse and ignores a missing rule. IPv4 uses `iptables`. IPv6 uses `ip6tables`, and only when an IPv6 subnet is configured.

Callers:

- `config.Config.DeriveWGHooks` (`internal/config/config.go`) fills `WG_POST_UP` / `WG_POST_DOWN` when `PostUp` is empty.
- `netenv.Apply` (`internal/netenv/derive.go`) calls that for a derived or recognized legacy hook, before WireGuard starts. A custom `WG_POST_UP` is kept. The node warns if that custom hook does not look like it masquerades the tunnel subnet.
- `wg.Manager.writeServerConf` (`internal/wg/wg.go`) copies the hooks into the server wg-quick file. `realController.BringUp` (`internal/wg/controller.go`) runs `wg-quick down` then `wg-quick up`.
- `netenv.Checker.evaluate` (`internal/netenv/egress.go`) checks that each `NATRules` entry exists, but only when `WGHooksDerived()` is true. A custom hook is reported as unchecked.

`DeriveHooks` inserts in list order, so within each family the head of filter `FORWARD` ends as:

1. the `RELATED,ESTABLISHED` rule
2. the ingress `ACCEPT`

nat `POSTROUTING` has the masquerade rule at its head. iptables and ip6tables are separate.

No rule in this repo drops or rejects traffic between tunnel addresses, and none matches both ingress and egress on the tunnel interface. The legacy template that `IsLegacyPostUp` recognizes (`-i %i -j ACCEPT` and `-o %i -j ACCEPT`, plus a masquerade) is wider. When it matches, `netenv.Apply` replaces it with the derived rules.

Other controls on the same host, not on that FORWARD path:

- Each stored peer gets one IPv4 address as a `/32` (`store.txAllocateIP`). `wg.Manager.peerIPv6CIDR` adds the same host offset as a `/128` when IPv6 is on. `wg.peerSyncDiff` installs those as the peer's AllowedIPs. The client template still uses `AllowedIPs = 0.0.0.0/0, ::/0`.
- `services.ACLChecker.AllowConnect` (`internal/services/acl.go`) is not called from startup, the API, DNS, or firewall code. Tests are its only caller. It is not on the packet path.
- `firewall.Client` syncs Shield or Sentinel DNS policy. It does not install FORWARD rules.
- Private DNS (`internal/dns/resolver.go`) is off unless `PRIVATE_DNS_ENABLED` is set. Shield and Sentinel start `internal/dns.Forwarder` on the tunnel gateway address, UDP/53, when the sidecar license check allows it (`internal/nodeapp/run.go`). Standard profile `WG_DNS` stays `1.1.1.1` unless set. Client configs take `cfg.WGDNS` (`wg.Manager.ClientConfig`).
- The node API listens on `API_BIND_ADDR`, or `SERVER`, default `0.0.0.0`, port `HTTP_PORT` default `9080`. Non-loopback connections use TLS (`internal/nodeapp/run.go`, `internal/apitls`).
- Service rows are a registry used by the `erebrus services` CLI and by private DNS name lookup. Publishing a row does not install a firewall rule.

Hello and heartbeat (`node.GatewayBridge.BuildHello`, `BuildHeartbeat` in `internal/node/gateway.go`):

- `capabilities.access_mode` is `config.ModeSettings.GatewayAccessMode`: `public`, `private`, or empty when `EREBRUS_ACCESS` is unset. Empty is omitted from JSON. Registration sends the same empty string and the gateway applies the token (`ws-protocol.md`, `internal/config/mode.go`).
- `services.vpn` is `active`, `degraded`, or `down` from the live interface and the egress self-check. The check reads `net.ipv4.ip_forward` only. It does not read IPv6 forwarding.
- Heartbeat `versions["singbox"]` is the literal `1.11.15`. That string is not read from the module pin below.

## Versions

- Go in `go.mod`: `1.26.12`. Node image build stage: `golang:1.26.12-alpine3.24`. Runtime image: `alpine:3.23.5` (`docker/erebrus-node.Dockerfile`). Default `config.Version` is `2.0.0`; the image build arg defaults to `2.0.0-dev`.
- Pinned engine: `github.com/sagernet/sing-box v1.14.9`. `github.com/sagernet/sing v0.9.7-0.20261206004712-46da6330808e`. `sing-vmess` is replaced with `third_party/sing-vmess` at `f97239c0f17eb5f86b032be7631c423fd543227b` (`go.mod` replace, `third_party/sing-vmess/EREBRUS.md`). Do not upgrade it in this work.
- WireGuard control: `golang.zx2c4.com/wireguard/wgctrl v0.0.0-20241231184526-a9ab2273dd10`. The image installs `wireguard-tools`, `iptables`, and `ip6tables`. It does not install nftables.
- Protocol text in this repo is `ws-protocol.md` (frozen v2.0 plus additive v2.1 fields). Compose Drop sidecar image is `ipfs/kubo:v0.42.0`, separate from the node binary.
- Local test command used `go1.27.5 darwin/arm64`. That is the workstation toolchain, not the image toolchain.

## Flags and rollback

There is no isolation or same-tunnel flag. Access mode does not change firewall rules.

Flags that already exist: `EREBRUS_ACCESS` (`private`, `public`, or unset), `EREBRUS_PROFILE` (`standard`, `shield`, `sentinel`), `EREBRUS_NETWORK_PROFILE` (`bridge`, `host-network`, `native`), `ENABLE_STEALTH` (default on), `ENABLE_TUIC` (default off), `P2P_ENABLED` (default off), `PRIVATE_DNS_ENABLED` (default off), `DROP_ENABLED` / `DROP_WEBUI_ENABLED`, `GATEWAY_URL=off`, `CHAIN_REGISTRATION` (default off), `UNSAFE_PUBLIC_API` (default off). `WG_IPv6_SUBNET=off` omits the IPv6 rule triple. `WG_POST_UP` replaces the derived hooks.

Rollback of this commit is reverting the two documents. Rollback of a running node is the existing image pin: set `EREBRUS_IMAGE` and run `docker compose pull && docker compose up -d` from the install directory (`node.md`). `wg-quick down` runs `PostDown`. There is no isolation switch to turn off, because the rule is not implemented. A failed `wg-quick up` leaves `Manager.up` false; `Manager.Run` retries with backoff and reports VPN `down` until bring-up succeeds.

## Platforms

Images and CI target Linux `amd64` and `arm64`. Compose and `install.sh` set `net.ipv4.ip_forward=1` and `net.ipv6.conf.all.forwarding=1`. This inspection ran on the macOS workstation. iptables was not invoked here. `EREBRUS_NETWORK_PROFILE=native` is marked experimental in `config.ParseModeSettings`.

## Dependencies

Module graph is `go.mod` / `go.sum`. Firewall commands are host `iptables` and `ip6tables`, not a Go library. No SBOM file is in the repo. CI govulncheck allowlist (`ci.yml`) names `GO-2024-3218`, `GO-2026-6888` (brotli via the sing-box REALITY path; comment says it waits on sing-box), and `GO-2026-6278`. That check was not re-run here.

## Tests run

From the clean tree at `7946a5c659bbcbfaedeb1519a33e68c2ac6a7961`:

`go test -count=1 ./internal/netcidr ./internal/netenv ./internal/services ./internal/config`

Result: all four packages `ok` (about 0.4s each). These tests use fakes and string fixtures. They do not install host firewall rules.

Not run, and why:

- `go test ./...`, race tests, `gofmt`, `go vet`, govulncheck, image build: not required to confirm the rule text, and they are the CI job rather than this local check.
- `iptables`, `ip6tables`, `nft`, and `wg-quick` against this machine: not run. They would change or probe the workstation firewall.
- No live node, gateway, or client device.

## Gaps

- The derived FORWARD accept has no destination or output-interface limit. No same-tunnel deny exists ahead of it. See `s0-isolation-plan.md`.
- `ACLChecker` does not enforce anything on the wire.
- Custom `WG_POST_UP` skips both derivation and the egress rule check.
- Heartbeat reports sing-box `1.11.15` while `go.mod` pins `v1.14.9`. Left as a disagreement. Not changed.
- The egress self-check does not read IPv6 forwarding.
