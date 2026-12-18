package netenv

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/NetSepio/erebrus/internal/config"
	"github.com/NetSepio/erebrus/internal/netcidr"
)

type fakeSystem struct {
	routes    []Route
	routesErr error
	ipv6      bool
	mem       uint64
	forward   bool
	missing   map[string]bool // rule args that iptables -C does not find
	dialErr   error
	dialed    []string
	dialSrc   net.IP
}

func (f *fakeSystem) Routes() ([]Route, error)          { return f.routes, f.routesErr }
func (f *fakeSystem) HasGlobalIPv6Route() (bool, error) { return f.ipv6, nil }
func (f *fakeSystem) MemoryBytes() uint64               { return f.mem }
func (f *fakeSystem) IPForward() (bool, error)          { return f.forward, nil }
func (f *fakeSystem) RuleExists(r netcidr.Rule) (bool, error) {
	return !f.missing[strings.Join(r.Args("-C"), " ")], nil
}
func (f *fakeSystem) DialFrom(_ context.Context, src net.IP, addr string) error {
	f.dialed = append(f.dialed, addr)
	f.dialSrc = src
	return f.dialErr
}

func route(iface, cidr string, metric int) Route {
	_, n, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return Route{Iface: iface, Dst: n, Metric: metric}
}

// oracleHost is host networking on Oracle Cloud: uplink ens3 on the VCN's
// 10.0.0.0/24, a docker bridge, and a stale wg0 route from the last run.
func oracleHost() *fakeSystem {
	return &fakeSystem{
		routes: []Route{
			route("ens3", "0.0.0.0/0", 100),
			route("ens3", "10.0.0.0/24", 0),
			route("docker0", "172.17.0.0/16", 0),
			route("wg0", "100.64.0.0/24", 0),
		},
		mem:     2 << 30,
		forward: true,
	}
}

func loadConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	for _, k := range []string{"WG_IPv4_SUBNET", "WG_IPv6_SUBNET", "WG_NAT_IFACE", "WG_POST_UP", "WG_POST_DOWN", "EGRESS_CHECK_TARGETS"} {
		t.Setenv(k, "")
	}
	t.Setenv("GATEWAY_URL", "off")
	for k, v := range env {
		t.Setenv(k, v)
	}
	return config.Load()
}

func TestApplyDerivesUplinkFromDefaultRoute(t *testing.T) {
	cfg := loadConfig(t, nil)
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	if cfg.WGNATIface != "ens3" {
		t.Fatalf("uplink = %q, want the default-route interface", cfg.WGNATIface)
	}
	if !strings.Contains(cfg.WGPostUp, "-o ens3 -j MASQUERADE") || strings.Contains(cfg.WGPostUp, "eth0") {
		t.Fatalf("NAT rule must use the uplink: %s", cfg.WGPostUp)
	}
	if cfg.WGIPv4Subnet != "100.64.0.1/22" {
		t.Fatalf("2 GiB node subnet = %s, want /22", cfg.WGIPv4Subnet)
	}
	if cfg.WGIPv6Subnet != "" {
		t.Fatalf("IPv6 tunnel on a host without an IPv6 route: %s", cfg.WGIPv6Subnet)
	}
	if !hasDerived(cfg, "WG_NAT_IFACE", "ens3", "default route") {
		t.Fatalf("derivation not recorded: %+v", cfg.Derived)
	}
}

func TestApplyIgnoresLegacyEth0WhenUplinkDiffers(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"WG_NAT_IFACE": "eth0"})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	if cfg.WGNATIface != "ens3" {
		t.Fatalf("legacy WG_NAT_IFACE=eth0 kept: %q", cfg.WGNATIface)
	}
	if !hasWarning(cfg, "ignoring WG_NAT_IFACE=eth0") {
		t.Fatalf("no warning: %v", cfg.Mode.Warnings)
	}
}

func TestApplyKeepsOverrideButWarns(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"WG_NAT_IFACE": "ens5"})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	if cfg.WGNATIface != "ens5" || !strings.Contains(cfg.WGPostUp, "-o ens5 ") {
		t.Fatalf("override not used: %q %s", cfg.WGNATIface, cfg.WGPostUp)
	}
	if !hasWarning(cfg, "is not the default-route interface ens3") {
		t.Fatalf("no warning: %v", cfg.Mode.Warnings)
	}
	// Matching the default route needs no warning.
	cfg = loadConfig(t, map[string]string{"WG_NAT_IFACE": "ens3"})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	if hasWarning(cfg, "WG_NAT_IFACE") {
		t.Fatalf("unexpected warning: %v", cfg.Mode.Warnings)
	}
}

func TestApplyReplacesLegacyTemplateHooks(t *testing.T) {
	cfg := loadConfig(t, map[string]string{
		"WG_IPv4_SUBNET": "100.64.0.1/24",
		"WG_POST_UP":     "iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; iptables -t nat -A POSTROUTING -o eth0 -j MASQUERADE",
		"WG_POST_DOWN":   "iptables -D FORWARD -i %i -j ACCEPT; iptables -D FORWARD -o %i -j ACCEPT; iptables -t nat -D POSTROUTING -o eth0 -j MASQUERADE",
	})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	if !cfg.WGHooksDerived() || !strings.Contains(cfg.WGPostUp, "-I FORWARD") || !strings.Contains(cfg.WGPostUp, "-s 100.64.0.0/24 -o ens3") ||
		!strings.Contains(cfg.WGPostUp, "-i %i -o %i -j DROP") {
		t.Fatalf("legacy hooks not replaced: %s", cfg.WGPostUp)
	}
	if strings.Contains(cfg.WGPostDown, "-o eth0") {
		t.Fatalf("legacy PostDown kept: %s", cfg.WGPostDown)
	}
	if !hasWarning(cfg, "pre-2026-09 .env template") {
		t.Fatalf("no warning: %v", cfg.Mode.Warnings)
	}
}

func TestApplyKeepsCustomHooksAndWarnsWithoutMasquerade(t *testing.T) {
	cfg := loadConfig(t, map[string]string{
		"WG_IPv4_SUBNET": "100.64.0.1/24",
		"WG_POST_UP":     "iptables -A FORWARD -i %i -j ACCEPT",
		"WG_POST_DOWN":   "iptables -D FORWARD -i %i -j ACCEPT",
	})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatal(err)
	}
	const opUp = "iptables -A FORWARD -i %i -j ACCEPT"
	const opDown = "iptables -D FORWARD -i %i -j ACCEPT"
	wantUp := "iptables -C FORWARD -i %i -o %i -j DROP 2>/dev/null || iptables -I FORWARD -i %i -o %i -j DROP; " + opUp
	wantDown := "iptables -D FORWARD -i %i -o %i -j DROP 2>/dev/null || true; " + opDown
	if cfg.WGPostUp != wantUp || cfg.WGPostDown != wantDown || cfg.WGHooksDerived() {
		t.Fatalf("custom hook replaced:\n up   %s\n down %s", cfg.WGPostUp, cfg.WGPostDown)
	}
	if !hasWarning(cfg, "no MASQUERADE rule for the tunnel subnet") {
		t.Fatalf("no warning: %v", cfg.Mode.Warnings)
	}
}

func TestApplyRefusesOverlappingSubnet(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"WG_IPv4_SUBNET": "10.0.0.1/16"})
	err := Apply(cfg, oracleHost())
	if err == nil || !strings.Contains(err.Error(), "overlaps the route 10.0.0.0/24 on ens3") {
		t.Fatalf("overlap not refused: %v", err)
	}
	// The tunnel's own stale route is not a clash.
	cfg = loadConfig(t, map[string]string{"WG_IPv4_SUBNET": "100.64.0.1/24"})
	if err := Apply(cfg, oracleHost()); err != nil {
		t.Fatalf("own wg0 route counted as overlap: %v", err)
	}
}

func TestApplyNarrowsAutoSubnetAroundHostRoute(t *testing.T) {
	sys := oracleHost()
	sys.mem = 16 << 30
	sys.routes = append(sys.routes, route("tailscale0", "100.64.8.0/24", 0))
	cfg := loadConfig(t, nil)
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	if cfg.WGIPv4Subnet != "100.64.0.1/22" {
		t.Fatalf("subnet = %s, want the /22 that avoids 100.64.8.0/24", cfg.WGIPv4Subnet)
	}
}

func TestApplyIPv6FollowsHostRoute(t *testing.T) {
	sys := oracleHost()
	sys.ipv6 = true
	cfg := loadConfig(t, nil)
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	if cfg.WGIPv6Subnet != config.DefaultWGIPv6Subnet || !strings.Contains(cfg.WGPostUp, "ip6tables") {
		t.Fatalf("IPv6 tunnel not enabled with a host IPv6 route: %q", cfg.WGIPv6Subnet)
	}
	// Explicit off wins.
	cfg = loadConfig(t, map[string]string{"WG_IPv6_SUBNET": "off"})
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	if cfg.WGIPv6Subnet != "" {
		t.Fatalf("WG_IPv6_SUBNET=off overridden: %q", cfg.WGIPv6Subnet)
	}
}

func TestApplyFallsBackWithoutRoutes(t *testing.T) {
	cfg := loadConfig(t, nil)
	if err := Apply(cfg, &fakeSystem{routesErr: errors.New("no /proc")}); err != nil {
		t.Fatal(err)
	}
	if cfg.WGNATIface != "eth0" || !hasWarning(cfg, "cannot find the uplink") {
		t.Fatalf("fallback = %q, warnings %v", cfg.WGNATIface, cfg.Mode.Warnings)
	}
}

func TestEgressCheck(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"WG_IPv4_SUBNET": "100.64.0.1/24"})
	sys := oracleHost()
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	up := true
	c := NewChecker(cfg, sys, func() bool { return up })
	c.SetTargets([]string{"192.0.2.1:443", "192.0.2.2:443"})

	if _, ok := c.Last(); ok {
		t.Fatal("result before any check")
	}
	res := c.Check(t.Context())
	if !res.OK || sys.dialSrc.String() != "100.64.0.1" {
		t.Fatalf("healthy node failed: %+v (dialed from %s)", res, sys.dialSrc)
	}

	sys.forward = false
	if res := c.Check(t.Context()); res.OK || !strings.Contains(res.Detail, "ip_forward") {
		t.Fatalf("ip_forward off: %+v", res)
	}
	sys.forward = true

	sys.missing = map[string]bool{"-t nat -C POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE": true}
	if res := c.Check(t.Context()); res.OK || !strings.Contains(res.Detail, "MASQUERADE") {
		t.Fatalf("missing NAT rule: %+v", res)
	}
	sys.missing = nil

	sys.dialErr = errors.New("connection timed out")
	sys.dialed = nil
	if res := c.Check(t.Context()); res.OK || !strings.Contains(res.Detail, "100.64.0.1") || len(sys.dialed) != 2 {
		t.Fatalf("no egress: %+v, dialed %v", res, sys.dialed)
	}
	sys.dialErr = nil

	up = false
	if res := c.Check(t.Context()); res.OK || !strings.Contains(res.Detail, "not up") {
		t.Fatalf("interface down: %+v", res)
	}
	up = true
	if res := c.Check(t.Context()); !res.OK {
		t.Fatalf("recovery: %+v", res)
	}
	if last, ok := c.Last(); !ok || !last.OK || last.CheckedAt.IsZero() {
		t.Fatalf("last result = %+v", last)
	}
}

func TestEgressCheckRequiresDropOnlyWhenInstalled(t *testing.T) {
	cfg := loadConfig(t, map[string]string{"WG_IPv4_SUBNET": "100.64.0.1/24"})
	sys := oracleHost()
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	sys.missing = map[string]bool{"-C FORWARD -i wg0 -o wg0 -j DROP": true}
	c := NewChecker(cfg, sys, func() bool { return true })
	c.SetTargets([]string{"192.0.2.1:443"})
	if res := c.Check(t.Context()); res.OK || !strings.Contains(res.Detail, "DROP") {
		t.Fatalf("derived DROP not required: %+v", res)
	}

	v4, err := netcidr.ParseIPv4Subnet(cfg.WGIPv4Subnet)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	allow := netcidr.PeerForwarding{Mode: "private", Forwarding: "legacy", Reason: "ok", FreshUntil: now.Add(time.Hour)}
	cfg.WGPostUp, cfg.WGPostDown = netcidr.DeriveHooksWith(v4, nil, cfg.WGNATIface, allow, now)
	if strings.Contains(cfg.WGPostUp, "-j DROP") {
		t.Fatal("test setup still has a DROP")
	}
	if res := c.Check(t.Context()); !res.OK {
		t.Fatalf("omitted DROP still required: %+v", res)
	}
}

func TestEgressCheckSkipsRulesForCustomHooks(t *testing.T) {
	cfg := loadConfig(t, map[string]string{
		"WG_IPv4_SUBNET": "100.64.0.1/24",
		"WG_POST_UP":     "iptables -t nat -A POSTROUTING -o ens3 -j MASQUERADE",
	})
	sys := oracleHost()
	if err := Apply(cfg, sys); err != nil {
		t.Fatal(err)
	}
	sys.missing = map[string]bool{"-t nat -C POSTROUTING -s 100.64.0.0/24 -o ens3 -j MASQUERADE": true}
	c := NewChecker(cfg, sys, func() bool { return true })
	c.SetTargets([]string{"192.0.2.1:443"})
	if res := c.Check(t.Context()); !res.OK || !strings.Contains(res.Detail, "custom") {
		t.Fatalf("custom hooks: %+v", res)
	}
}

func TestParseProcRoute(t *testing.T) {
	const table = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"ens3\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"ens3\t0000000A\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n" +
		"down0\t0000000B\t00000000\t0000\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	routes, err := parseProcRoute(bufio.NewScanner(strings.NewReader(table)))
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 {
		t.Fatalf("routes = %+v (a route that is not up must be skipped)", routes)
	}
	def, ok := DefaultRoute(routes)
	if !ok || def.Iface != "ens3" || def.Metric != 100 {
		t.Fatalf("default route = %+v", def)
	}
	if routes[1].Dst.String() != "10.0.0.0/24" {
		t.Fatalf("subnet route = %s", routes[1].Dst)
	}
}

func TestParseIPv6DefaultRoute(t *testing.T) {
	zero := strings.Repeat("0", 32)
	unreachable := zero + " 00 " + zero + " 00 " + zero + " ffffffff 00000001 00000000 00200200 lo\n"
	ok, _ := parseIPv6DefaultRoute(bufio.NewScanner(strings.NewReader(unreachable)))
	if ok {
		t.Fatal("unreachable loopback default taken for an IPv6 route")
	}
	real := "fe800000000000000000000000000000 40 " + zero + " 00 " + zero + " 00000100 00000001 00000000 00000001 eth0\n" +
		zero + " 00 " + zero + " 00 fe800000000000000000000000000001 00000400 00000001 00000000 00000003 eth0\n"
	ok, _ = parseIPv6DefaultRoute(bufio.NewScanner(strings.NewReader(real)))
	if !ok {
		t.Fatal("IPv6 default route not found")
	}
}

func hasDerived(cfg *config.Config, key, value, source string) bool {
	for _, d := range cfg.Derived {
		if d.Key == key && d.Value == value && strings.Contains(d.Source, source) {
			return true
		}
	}
	return false
}

func hasWarning(cfg *config.Config, s string) bool {
	for _, w := range cfg.Mode.Warnings {
		if strings.Contains(w, s) {
			return true
		}
	}
	return false
}
