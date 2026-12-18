package netenv

import (
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
)

// legacyNATIface is what the installer and Compose wrote for WG_NAT_IFACE
// before the uplink was derived. It is ignored when the default route uses
// another interface.
const legacyNATIface = "eth0"

// SizedIPv4Subnet is the default tunnel subnet for a node with this much
// memory. Every size keeps 100.64.0.1 as the server address, so a node that
// grows its pool keeps the addresses already handed out.
func SizedIPv4Subnet(memBytes uint64) string {
	switch {
	case memBytes >= 4<<30:
		return "100.64.0.1/20" // about 4,000 peers
	case memBytes >= 1<<30:
		return "100.64.0.1/22" // about 1,000 peers
	default:
		return config.DefaultWGIPv4Subnet // about 250 peers
	}
}

// Apply works out the WireGuard network settings from the host: the tunnel
// subnet size, IPv6, the uplink behind the default route and the NAT rules.
// It replaces the old template hooks and refuses a tunnel subnet that
// overlaps a route the host already has. Each value and its source is noted
// on cfg. Call it once at startup, before WireGuard comes up.
func Apply(cfg *config.Config, sys System) error {
	warn := func(msg string) {
		slog.Warn(msg)
		cfg.Mode.Warnings = append(cfg.Mode.Warnings, "WARNING: "+msg)
	}

	routes, routesErr := sys.Routes()

	if cfg.WGIPv4SubnetAuto {
		memBytes := sys.MemoryBytes()
		cfg.WGIPv4Subnet = SizedIPv4Subnet(memBytes)
		source := fmt.Sprintf("sized to %d MiB of memory", memBytes>>20)
		// A smaller pool may fit where the sized one meets a host route.
		for _, candidate := range []string{cfg.WGIPv4Subnet, "100.64.0.1/22", config.DefaultWGIPv4Subnet} {
			if n, err := netcidr.ParseIPv4Subnet(candidate); err == nil && !overlapsAny(n, routes, cfg.WGInterface) {
				if candidate != cfg.WGIPv4Subnet {
					source += ", narrowed to avoid a host route"
				}
				cfg.WGIPv4Subnet = candidate
				break
			}
		}
		cfg.NoteDerived("WG_IPv4_SUBNET", cfg.WGIPv4Subnet, source)
	} else {
		cfg.NoteDerived("WG_IPv4_SUBNET", cfg.WGIPv4Subnet, "env")
	}

	switch {
	case !cfg.WGIPv6SubnetAuto && cfg.WGIPv6Subnet == "":
		cfg.NoteDerived("WG_IPv6_SUBNET", "off", "env")
	case !cfg.WGIPv6SubnetAuto:
		cfg.NoteDerived("WG_IPv6_SUBNET", cfg.WGIPv6Subnet, "env")
	default:
		ok, err := sys.HasGlobalIPv6Route()
		if ok {
			cfg.WGIPv6Subnet = config.DefaultWGIPv6Subnet
			cfg.NoteDerived("WG_IPv6_SUBNET", cfg.WGIPv6Subnet, "the host has an IPv6 default route")
		} else {
			cfg.WGIPv6Subnet = ""
			source := "the host has no IPv6 default route"
			if err != nil {
				source = "IPv6 routes unreadable: " + err.Error()
			}
			cfg.NoteDerived("WG_IPv6_SUBNET", "off", source)
		}
	}

	hooksDerived := cfg.WGHooksDerived()
	if netcidr.IsLegacyPostUp(cfg.WGPostUp) {
		warn("ignoring WG_POST_UP from the pre-2026-09 .env template (it hard-codes the uplink and appends behind host firewall rules); " +
			"the node derives its NAT rules instead. Delete WG_POST_UP, WG_POST_DOWN and WG_NAT_IFACE from .env to silence this.")
		if cfg.WGPostDown != "" && !netcidr.IsLegacyPostDown(cfg.WGPostDown) {
			warn("ignoring the custom WG_POST_DOWN that came with the old template WG_POST_UP")
		}
		hooksDerived = true
	}

	def, haveDefault := DefaultRoute(routes)
	uplink, source := chooseUplink(cfg, def.Iface, haveDefault, routesErr, warn)
	cfg.WGNATIface = uplink
	cfg.NoteDerived("WG_NAT_IFACE", uplink, source)

	if hooksDerived {
		cfg.WGPostUp, cfg.WGPostDown = "", ""
		cfg.DeriveWGHooks()
		cfg.NoteDerived("WG_POST_UP", "derived", "NAT and FORWARD rules for the tunnel subnet via "+uplink)
	} else {
		cfg.WGPostUp, cfg.WGPostDown = netcidr.EnsureSameTunnelDrop(cfg.WGPostUp, cfg.WGPostDown, cfg.WGIPv6Subnet != "")
		cfg.NoteDerived("WG_POST_UP", "custom", "env")
		if v4, err := netcidr.ParseIPv4Subnet(cfg.WGIPv4Subnet); err == nil && !netcidr.MasqueradesSubnet(cfg.WGPostUp, v4) {
			warn(fmt.Sprintf("the custom WG_POST_UP has no MASQUERADE rule for the tunnel subnet %s; client traffic may not reach the internet. "+
				"Delete WG_POST_UP and WG_POST_DOWN to let the node derive its rules.", v4))
		}
	}

	return checkOverlap(cfg, routes)
}

func chooseUplink(cfg *config.Config, routeIface string, haveDefault bool, routesErr error, warn func(string)) (iface, source string) {
	configured := strings.TrimSpace(cfg.WGNATIface)
	if !cfg.WGNATIfaceSet {
		configured = ""
	}
	switch {
	case configured == "" && haveDefault:
		return routeIface, "default route"
	case configured == "":
		reason := "no IPv4 default route"
		if routesErr != nil {
			reason = "routes unreadable: " + routesErr.Error()
		}
		warn(fmt.Sprintf("cannot find the uplink (%s); NAT falls back to %s. Set WG_NAT_IFACE if client traffic does not get out.", reason, legacyNATIface))
		return legacyNATIface, "fallback (" + reason + ")"
	case !haveDefault || configured == routeIface:
		return configured, "env"
	case configured == legacyNATIface:
		warn(fmt.Sprintf("ignoring WG_NAT_IFACE=%s: the default route uses %s, so NAT on %s would never match. Delete WG_NAT_IFACE from .env to silence this.",
			configured, routeIface, configured))
		return routeIface, "default route (WG_NAT_IFACE=" + configured + " ignored)"
	default:
		warn(fmt.Sprintf("WG_NAT_IFACE=%s is not the default-route interface %s; client traffic only gets out if %s routes to the internet.",
			configured, routeIface, configured))
		return configured, "env (default route uses " + routeIface + ")"
	}
}

// checkOverlap refuses a tunnel subnet that shares addresses with a route the
// host already has, such as Oracle Cloud's 10.0.0.0/16 VCN: replies to
// clients would leave through the wrong interface.
func checkOverlap(cfg *config.Config, routes []Route) error {
	v4, err := netcidr.ParseIPv4Subnet(cfg.WGIPv4Subnet)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if routeCounts(r, cfg.WGInterface) && netcidr.Overlaps(v4, r.Dst) {
			return fmt.Errorf("WG_IPv4_SUBNET=%s overlaps the route %s on %s that this host already uses; "+
				"pick a free range (for example WG_IPv4_SUBNET=100.64.0.1/24) or delete WG_IPv4_SUBNET to use the default",
				cfg.WGIPv4Subnet, r.Dst, r.Iface)
		}
	}
	return nil
}

func overlapsAny(n *net.IPNet, routes []Route, wgIface string) bool {
	for _, r := range routes {
		if routeCounts(r, wgIface) && netcidr.Overlaps(n, r.Dst) {
			return true
		}
	}
	return false
}

// routeCounts skips the default route, which overlaps everything, and the
// tunnel's own route left by an earlier run.
func routeCounts(r Route, wgIface string) bool {
	return r.Dst != nil && !r.IsDefault() && r.Iface != wgIface
}
