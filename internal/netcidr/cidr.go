// Package netcidr holds shared IPv4/IPv6 subnet helpers for WireGuard addressing
// and derived NAT rules. Operator-configured prefixes are followed as-is.
package netcidr

import (
	"encoding/binary"
	"fmt"
	"net"
	"regexp"
	"strings"
)

const (
	minIPv4Prefix = 16
	maxIPv4Prefix = 28
	minIPv6Prefix = 64
	maxIPv6Prefix = 112
	defaultNATIF  = "eth0"
)

// ParseIPv4Subnet accepts a host CIDR such as "100.64.0.1/24" and returns the
// network (100.64.0.0/24). Prefix must be /16–/28.
func ParseIPv4Subnet(s string) (*net.IPNet, error) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("WG_IPv4_SUBNET: %w", err)
	}
	if ip.To4() == nil {
		return nil, fmt.Errorf("WG_IPv4_SUBNET must be an IPv4 CIDR")
	}
	ones, bits := n.Mask.Size()
	if bits != 32 || ones < minIPv4Prefix || ones > maxIPv4Prefix {
		return nil, fmt.Errorf("WG_IPv4_SUBNET prefix must be /%d to /%d", minIPv4Prefix, maxIPv4Prefix)
	}
	return n, nil
}

// ParseIPv6Subnet accepts a host CIDR such as "fd00:64:64::1/64" and returns
// the network. Prefix must be /64–/112.
func ParseIPv6Subnet(s string) (*net.IPNet, error) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("WG_IPv6_SUBNET: %w", err)
	}
	if ip.To4() != nil || ip.To16() == nil {
		return nil, fmt.Errorf("WG_IPv6_SUBNET must be an IPv6 CIDR")
	}
	ones, bits := n.Mask.Size()
	if bits != 128 || ones < minIPv6Prefix || ones > maxIPv6Prefix {
		return nil, fmt.Errorf("WG_IPv6_SUBNET prefix must be /%d to /%d", minIPv6Prefix, maxIPv6Prefix)
	}
	return n, nil
}

// HostCIDR formats the host address with the prefix length, e.g. 100.64.0.1/24.
func HostCIDR(s string) string {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil {
		return s
	}
	ones, _ := n.Mask.Size()
	return fmt.Sprintf("%s/%d", ip.String(), ones)
}

// HostOffset is the integer distance from the network address to ip.
func HostOffset(ip net.IP, n *net.IPNet) (uint64, error) {
	ip4 := ip.To4()
	if ip4 == nil || n == nil {
		return 0, fmt.Errorf("not IPv4")
	}
	net4 := n.IP.To4()
	if net4 == nil {
		net4 = n.IP.Mask(n.Mask).To4()
	}
	if net4 == nil {
		return 0, fmt.Errorf("not IPv4 subnet")
	}
	a := binary.BigEndian.Uint32(ip4)
	b := binary.BigEndian.Uint32(net4)
	if a < b {
		return 0, fmt.Errorf("address outside subnet")
	}
	return uint64(a - b), nil
}

// AddOffset returns network+offset as a 16-byte IP (IPv4-mapped or IPv6).
func AddOffset(network net.IP, offset uint64) net.IP {
	out := make(net.IP, 16)
	src := network.To16()
	if src == nil {
		return network
	}
	copy(out, src)
	carry := offset
	for i := 15; i >= 0 && carry > 0; i-- {
		sum := uint64(out[i]) + (carry & 0xff)
		out[i] = byte(sum)
		carry = (carry >> 8) + (sum >> 8)
	}
	return out
}

// SkipIPv4Host reports addresses that confuse some clients (.0 and .255).
func SkipIPv4Host(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && (ip4[3] == 0 || ip4[3] == 255)
}

// Rule is one firewall rule the node installs for client traffic.
type Rule struct {
	IPv6  bool
	Table string   // "" is the filter table
	Chain string   // FORWARD or POSTROUTING
	Spec  []string // match and target, without -A/-I/-D/-C
}

// Binary is the iptables binary for the rule's address family.
func (r Rule) Binary() string {
	if r.IPv6 {
		return "ip6tables"
	}
	return "iptables"
}

// Args returns the iptables arguments for op (-I, -D or -C).
func (r Rule) Args(op string) []string {
	var args []string
	if r.Table != "" {
		args = append(args, "-t", r.Table)
	}
	args = append(args, op, r.Chain)
	return append(args, r.Spec...)
}

// WithInterface returns the rule with the wg-quick %i placeholder replaced.
func (r Rule) WithInterface(iface string) Rule {
	out := r
	out.Spec = make([]string, len(r.Spec))
	for i, v := range r.Spec {
		out.Spec[i] = strings.ReplaceAll(v, "%i", iface)
	}
	return out
}

func (r Rule) command(op string) string {
	return r.Binary() + " " + strings.Join(r.Args(op), " ")
}

// NATRules lists the FORWARD and MASQUERADE rules for the tunnel subnets.
// wgIface may be wg-quick's %i placeholder. outIface is the uplink.
func NATRules(v4Net, v6Net *net.IPNet, wgIface, outIface string) []Rule {
	if outIface == "" {
		outIface = defaultNATIF
	}
	var rules []Rule
	add := func(ipv6 bool, n *net.IPNet) {
		s := n.String()
		rules = append(rules,
			Rule{IPv6: ipv6, Chain: "FORWARD", Spec: []string{"-i", wgIface, "-s", s, "-j", "ACCEPT"}},
			Rule{IPv6: ipv6, Chain: "FORWARD", Spec: []string{"-o", wgIface, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"}},
			Rule{IPv6: ipv6, Table: "nat", Chain: "POSTROUTING", Spec: []string{"-s", s, "-o", outIface, "-j", "MASQUERADE"}},
		)
	}
	if v4Net != nil {
		add(false, v4Net)
	}
	if v6Net != nil {
		add(true, v6Net)
	}
	return rules
}

// DeriveHooks builds wg-quick PostUp/PostDown from the configured subnets.
// outIface is the uplink, normally the default-route interface. %i is the WG
// interface.
//
// The rules are inserted at the top of their chains, so a host firewall that
// ends FORWARD with a REJECT cannot shadow them, and each insert is skipped
// when the rule is already there. PostDown deletes the same rules in reverse
// order and tolerates rules that are already gone, so wg-quick down always
// runs to the end.
func DeriveHooks(v4Net, v6Net *net.IPNet, outIface string) (up, down string) {
	rules := NATRules(v4Net, v6Net, "%i", outIface)
	upParts := make([]string, 0, len(rules))
	downParts := make([]string, 0, len(rules))
	for _, r := range rules {
		upParts = append(upParts, r.command("-C")+" 2>/dev/null || "+r.command("-I"))
	}
	for i := len(rules) - 1; i >= 0; i-- {
		downParts = append(downParts, rules[i].command("-D")+" 2>/dev/null || true")
	}
	return strings.Join(upParts, "; "), strings.Join(downParts, "; ")
}

// The .env template before 2b9d8f3 (2026-09-09), the installer of that time
// and the old Compose defaults wrote these hooks. They hard-code the uplink,
// append behind any host REJECT and NAT either 10.0.0.0/16 or everything.
var (
	legacyPostUp = regexp.MustCompile(`^iptables -A FORWARD -i %i -j ACCEPT; iptables -A FORWARD -o %i -j ACCEPT; ` +
		`iptables -t nat -A POSTROUTING (-s 10\.0\.0\.0/16 )?-o [A-Za-z0-9_.@-]+ -j MASQUERADE;?$`)
	legacyPostDown = regexp.MustCompile(`^iptables -D FORWARD -i %i -j ACCEPT; iptables -D FORWARD -o %i -j ACCEPT; ` +
		`iptables -t nat -D POSTROUTING (-s 10\.0\.0\.0/16 )?-o [A-Za-z0-9_.@-]+ -j MASQUERADE;?$`)
)

// IsLegacyPostUp reports whether s is a PostUp hook from the old templates.
func IsLegacyPostUp(s string) bool { return legacyPostUp.MatchString(normalizeHook(s)) }

// IsLegacyPostDown reports whether s is a PostDown hook from the old templates.
func IsLegacyPostDown(s string) bool { return legacyPostDown.MatchString(normalizeHook(s)) }

func normalizeHook(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	s = strings.Join(strings.Fields(s), " ")
	return strings.ReplaceAll(s, " ;", ";")
}

// MasqueradesSubnet reports whether a custom PostUp appears to NAT the tunnel
// subnet: it has a MASQUERADE rule that is either unrestricted or names the
// subnet. It is a heuristic for an operator warning, not a parser.
func MasqueradesSubnet(postUp string, n *net.IPNet) bool {
	for _, cmd := range strings.Split(postUp, ";") {
		f := strings.Fields(cmd)
		if !containsWord(f, "MASQUERADE") {
			continue
		}
		src := ""
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "-s" || f[i] == "--source" {
				src = f[i+1]
			}
		}
		if src == "" || n == nil {
			return true
		}
		if _, sn, err := net.ParseCIDR(src); err == nil && Overlaps(sn, n) {
			return true
		}
	}
	return false
}

func containsWord(fields []string, w string) bool {
	for _, f := range fields {
		if f == w {
			return true
		}
	}
	return false
}

// Overlaps reports whether two networks share any address.
func Overlaps(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Contains(b.IP) || b.Contains(a.IP)
}
